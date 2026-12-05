package internal

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"iter"
	"math"
	"reflect"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// SortedEntries iterates the entries of m in lexicographic key order.
//
// encoding/json always emits object keys sorted; the fast encoder matches that so its output
// is deterministic and byte-compatible with the standard library (a map[string]any round-trip
// must not depend on Go's random map iteration order).
//
// PERFORMANCE (profile-driven): four size tiers:
//   - maps with at most one entry are ranged directly (no key slice needed);
//   - two-key maps do a single compare + conditional swap in a stack buffer —
//     sort.Strings' pdqsort machinery (closure setup, insertion-sort call
//     chain) costs more than the one comparison a two-key sort performs;
//   - small maps (<= smallKeysBufSize keys) collect into a fixed-size stack
//     array — deterministic zero-allocation and, crucially, zero pool
//     traffic. Nested small objects are the dominant shape of real JSON;
//   - larger maps collect into a pooled buffer (see pools.go) — profiling
//     showed that per-encode keys allocation was ~30% of all allocated
//     objects on the Set/Delete path.
//
// range-over-func compiles the caller's loop body inline, so each tier costs
// the same as a plain loop.
func SortedEntries[V any](m map[string]V) iter.Seq2[string, V] {
	return func(yield func(string, V) bool) {
		if len(m) <= 1 {
			for k, v := range m {
				if !yield(k, v) {
					return
				}
			}
			return
		}
		if len(m) == 2 {
			// No "" sentinel for "first key seen": map keys may legitimately
			// be the empty string, so the fixed buffer collects unconditionally.
			var buf [2]string
			keys := buf[:0]
			for k := range m {
				keys = append(keys, k)
			}
			if keys[0] > keys[1] {
				keys[0], keys[1] = keys[1], keys[0]
			}
			if !yield(keys[0], m[keys[0]]) {
				return
			}
			if !yield(keys[1], m[keys[1]]) {
				return
			}
			return
		}
		if len(m) <= smallKeysBufSize {
			var buf [smallKeysBufSize]string
			keys := buf[:0]
			for k := range m {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if !yield(k, m[k]) {
					return
				}
			}
			return
		}
		keysPtr := GetSortedKeysSlice(len(m))
		defer PutSortedKeysSlice(keysPtr)
		keys := *keysPtr
		for k := range m {
			keys = append(keys, k)
		}
		// append may have reallocated; write the final slice back so PutSortedKeysSlice (and
		// its cap check) sees the buffer we sorted.
		*keysPtr = keys
		sort.Strings(keys)
		for _, k := range keys {
			if !yield(k, m[k]) {
				return
			}
		}
	}
}

// ============================================================================
// LOOKUP TABLES FOR STRING ESCAPING
// PERFORMANCE: Pre-computed lookup table avoids byte-by-byte checks
// ============================================================================

// needsEscapeTable is a pre-computed lookup table for characters that need escaping
// Index is the byte value, value is true if escaping is needed
var needsEscapeTable = [256]bool{
	// Control characters (0x00-0x1F) need escaping per RFC 8259
	0x00: true, 0x01: true, 0x02: true, 0x03: true, 0x04: true, 0x05: true, 0x06: true, 0x07: true,
	0x08: true, 0x09: true, 0x0A: true, 0x0B: true, 0x0C: true, 0x0D: true, 0x0E: true, 0x0F: true,
	0x10: true, 0x11: true, 0x12: true, 0x13: true, 0x14: true, 0x15: true, 0x16: true, 0x17: true,
	0x18: true, 0x19: true, 0x1A: true, 0x1B: true, 0x1C: true, 0x1D: true, 0x1E: true, 0x1F: true,
	// Quote and backslash need escaping
	'"':  true,
	'\\': true,
}

// needsEscapeOrHTMLTable is needsEscapeTable plus the HTML-escape bytes ('<', '>', '&'). It backs
// the fused HTML-escape fast path: a string cleared by this table can be appended verbatim
// because nothing in it needs JSON or HTML escaping (U+2028/U+2029 still route to the escape loop
// via the >=0x80 high-byte check, where they are escaped unconditionally — encoding/json parity).
var needsEscapeOrHTMLTable = func() [256]bool {
	t := needsEscapeTable
	t['<'] = true
	t['>'] = true
	t['&'] = true
	return t
}()

// Note: hexChars and StringToBytes are defined in encoding.go; the byte buffer pools live
// in encoding.go (encoderBufferPool) and below (FastBufferPool).

// ============================================================================
// FAST JSON ENCODER
// Provides encoding without reflection for common types
// PERFORMANCE: 2-5x faster than encoding/json for simple types
// ============================================================================

// FastEncoder provides fast JSON encoding without reflection for common types
type FastEncoder struct {
	buf []byte
	// depth tracks container nesting (set by EncodeMap/EncodeArray) so a self-referential value
	// (m["self"] = m) errors out instead of recursing until the goroutine stack is exhausted -
	// a fatal, unrecoverable crash.
	depth int
	// maxDepthCap overrides maxEncodeDepth when positive. The root package
	// sets it from Config.MaxDepth so the fast path enforces the SAME depth
	// cap as the custom encoder. Zero/negative = package default.
	maxDepthCap int
	// htmlEscape fuses HTML escaping (<, >, & emitted in their six-character hex escape form)
	// into EncodeString, replacing the caller-side NeedsHTMLEscapeBytes scan + HTMLEscapeBytes
	// re-copy post-pass. Off (default), strings carrying these bytes are emitted raw —
	// FastMarshal's contract.
	htmlEscape bool
	// rawHTMLEscapeFixup is set when raw JSON appended during the session (json.RawMessage)
	// carries bytes needing HTML escape — the only output region fused string escaping cannot
	// cover. Callers wanting fully escaped output must run the whole-output post-pass
	// when this is true (HTMLFixupNeeded).
	rawHTMLEscapeFixup bool
}

// SetHTMLEscape toggles fused HTML escaping for this encoder session. It must be set right
// after checkout and before EncodeValue; resetState clears it on both pool checkout and return,
// so it never leaks across sessions.
func (e *FastEncoder) SetHTMLEscape(on bool) {
	e.htmlEscape = on
}

// HTMLFixupNeeded reports whether raw JSON appended during the session (json.RawMessage) carried
// bytes requiring HTML escaping. True means the fused in-string escaping did not cover the whole
// output; byte parity with the old post-pass requires running
// NeedsHTMLEscapeBytes/HTMLEscapeBytes over the entire buffer in that case (rare: only
// RawMessage-carrying sessions with HTML-escape mode on can set it).
func (e *FastEncoder) HTMLFixupNeeded() bool {
	return e.rawHTMLEscapeFixup
}

// rawNumberTypes registers string-kind number-literal holder types for direct verbatim emission
// in EncodeValue's default branch. Keyed by exact reflect.Type: no structural sniffing, so user
// types can never collide into the raw path (a generic json.Marshaler passthrough was rejected
// for exactly that reason — it would skip stdlib compaction of marshaler output and change error
// wrapping for arbitrary user marshalers).
var rawNumberTypes sync.Map // reflect.Type -> func(any) string

// RegisterRawNumberType teaches the fast encoder to emit values of the string-kind literal-holder
// type t verbatim (after IsValidJSONNumber validation), where literal extracts the raw literal
// text from a boxed value. The root package registers its Number type here at init time —
// internal cannot import the root type (import cycle), and unexported marker methods cannot
// satisfy interfaces across packages, so exact-type registration is the only collision-free
// bridge. Without it every holder leaf detours through encodeSlow: stdlib reflection marshaling
// measured at ~2µs + 30 allocations per leaf on number-heavy PreserveNumbers mutation re-encodes.
// Registration is write-once at package init, read-only after. A nil type/extractor
// or a non-string kind is ignored — the type then degrades to the encodeSlow fallback (correct
// output, old cost).
func RegisterRawNumberType(t reflect.Type, literal func(v any) string) {
	if t == nil || literal == nil || t.Kind() != reflect.String {
		return
	}
	rawNumberTypes.Store(t, literal)
}

// SetMaxEncodeDepth sets the per-encoder container-depth cap; n <= 0 resets to the package
// default. Stale caps never leak across pool users: both checkout (GetEncoder/GetEncoderWithSize)
// and return (PutEncoder) run resetState, which clears maxDepthCap and depth.
func (e *FastEncoder) SetMaxEncodeDepth(n int) {
	e.maxDepthCap = n
}

// effectiveMaxDepth returns the active depth cap for this encoder.
func (e *FastEncoder) effectiveMaxDepth() int {
	if e.maxDepthCap > 0 {
		return e.maxDepthCap
	}
	return maxEncodeDepth
}

// maxEncodeDepth bounds container nesting during encoding. MaxNestingDepth is the package-wide
// limit applied to decoding; encoding uses the same bound.
const maxEncodeDepth = MaxNestingDepth

// enterContainer increments the nesting depth and reports an error once it
// exceeds maxEncodeDepth (a possible reference cycle). leaveContainer pairs
// with it on the way out.
func (e *FastEncoder) enterContainer() error {
	e.depth++
	if limit := e.effectiveMaxDepth(); e.depth > limit {
		e.depth--
		return fmt.Errorf("json: unsupported value: nesting exceeds maximum depth %d (possible reference cycle)", limit)
	}
	return nil
}

// leaveContainer decrements the nesting depth set by enterContainer.
func (e *FastEncoder) leaveContainer() {
	e.depth--
}

// writeNull emits a JSON null literal.
func (e *FastEncoder) writeNull() {
	e.buf = append(e.buf, "null"...)
}

// encoderPool pools encoder objects to reduce allocations
var encoderPool = sync.Pool{
	New: func() any {
		return &FastEncoder{
			buf: make([]byte, 0, 512),
		}
	},
}

// mediumEncoderPool for buffers between 1KB and 4KB
// PERFORMANCE: Better size matching for medium-sized encodings
var mediumEncoderPool = sync.Pool{
	New: func() any {
		return &FastEncoder{
			buf: make([]byte, 0, 2048),
		}
	},
}

// largeEncoderPool for buffers between 4KB and 64KB
// Tiered pools prevent memory bloat from large buffers
var largeEncoderPool = sync.Pool{
	New: func() any {
		return &FastEncoder{
			buf: make([]byte, 0, 8192),
		}
	},
}

// encoderPoolRot drives GetEncoder's round-robin across the three tiers.
var encoderPoolRot atomic.Uint32

// GetEncoder retrieves an encoder from the pool, rotating round-robin
// across ALL three tiers — PutEncoder routes buffers grown past their tier
// into medium/large. Rotation drains every tier; checkout-side resetState
// makes cross-tier reuse safe (depth/cap state never crosses pool
// boundaries), and buffers grow to need on demand regardless of which tier
// an encoder came from.
func GetEncoder() *FastEncoder {
	var e *FastEncoder
	switch encoderPoolRot.Add(1) % 3 {
	case 0:
		e = encoderPool.Get().(*FastEncoder)
	case 1:
		e = mediumEncoderPool.Get().(*FastEncoder)
	default:
		e = largeEncoderPool.Get().(*FastEncoder)
	}
	e.resetState()
	return e
}

// GetEncoderWithSize retrieves an encoder with appropriate capacity hint
// PERFORMANCE: Use tiered pools for better memory management and reduced allocations
//
// Currently test-only: GetEncoder drains all three tiers itself, so grown
// buffers circulate regardless.
func GetEncoderWithSize(hint int) *FastEncoder {
	var e *FastEncoder
	switch {
	case hint <= 1024:
		return GetEncoder()
	case hint <= 4096:
		e = mediumEncoderPool.Get().(*FastEncoder)
	case hint <= 65536:
		e = largeEncoderPool.Get().(*FastEncoder)
	default:
		e = largeEncoderPool.Get().(*FastEncoder)
	}
	e.resetState()
	return e
}

// PutEncoder returns an encoder to the appropriate pool
// PERFORMANCE: Use tiered pools - buffers > 64KB are discarded to prevent memory bloat
//
// The encoder's per-session state (depth, maxDepthCap) is cleared BEFORE pooling so pooled
// objects are always clean. Checkout-side resetState makes this belt-and-braces: the invariant
// "no stale caps or depths cross pool boundaries" now holds even if one side regresses.
func PutEncoder(e *FastEncoder) {
	if e == nil {
		return
	}
	e.resetState()
	c := cap(e.buf)
	switch {
	case c <= 1024:
		encoderPool.Put(e)
	case c <= 4096:
		mediumEncoderPool.Put(e)
	case c <= 65536: // 64KB threshold
		largeEncoderPool.Put(e)
	// Buffers larger than 64KB are discarded - let GC handle them
	default:
		// Intentionally not pooled to prevent memory bloat
	}
}

// Bytes returns the encoded bytes
func (e *FastEncoder) Bytes() []byte {
	return e.buf
}

// resetState clears ALL per-session encoder state: buffer, nesting depth, the per-instance depth
// cap, and the fused HTML-escape mode (with its RawMessage fixup flag). It is the single source
// of truth for the pool's no-leak contract, run on both checkout and return.
//
// Depth matters here: an EncodeValue that fails mid-container skips the leaveContainer pairs,
// leaving depth elevated; resetState guarantees that residual never affects a subsequent encode.
func (e *FastEncoder) resetState() {
	e.buf = e.buf[:0]
	e.depth = 0
	e.maxDepthCap = 0
	e.htmlEscape = false
	e.rawHTMLEscapeFixup = false
}

// Reset clears the encoder buffer ONLY — depth and maxDepthCap survive so a caller can reuse
// the encoder mid-session with its configured cap intact. For a from-scratch encoder (or
// after an error) prefer returning this one to the pool and checking out a fresh
// one via GetEncoder.
func (e *FastEncoder) Reset() {
	e.buf = e.buf[:0]
}

// EncodeValue encodes any value to JSON
// Uses fast paths for common types, falls back to stdlib for complex types
func (e *FastEncoder) EncodeValue(v any) error {
	if v == nil {
		e.buf = append(e.buf, "null"...)
		return nil
	}

	switch val := v.(type) {
	case string:
		e.EncodeString(val)
	case int:
		e.EncodeInt(int64(val))
	case int8:
		e.EncodeInt(int64(val))
	case int16:
		e.EncodeInt(int64(val))
	case int32:
		e.EncodeInt(int64(val))
	case int64:
		e.EncodeInt(val)
	case uint:
		e.EncodeUint(uint64(val))
	case uint8:
		e.EncodeUint(uint64(val))
	case uint16:
		e.EncodeUint(uint64(val))
	case uint32:
		e.EncodeUint(uint64(val))
	case uint64:
		e.EncodeUint(val)
	case float32:
		return e.EncodeFloat(float64(val), 32)
	case float64:
		return e.EncodeFloat(val, 64)
	case bool:
		e.EncodeBool(val)
	case time.Time:
		return e.EncodeTime(val)
	case []byte:
		// encoding/json emits null for a nil slice, distinct from "" for an empty non-nil one.
		if val == nil {
			e.writeNull()
			return nil
		}
		e.EncodeBase64(val)
	case map[string]any:
		if val == nil {
			e.writeNull()
			return nil
		}
		return e.EncodeMap(val)
	case map[string]string:
		if val == nil {
			e.writeNull()
			return nil
		}
		return e.EncodeMapStringString(val)
	case map[string]int:
		if val == nil {
			e.writeNull()
			return nil
		}
		return e.EncodeMapStringInt(val)
	case map[string]int64:
		if val == nil {
			e.writeNull()
			return nil
		}
		return e.EncodeMapStringInt64(val)
	case map[string]float64:
		if val == nil {
			e.writeNull()
			return nil
		}
		return e.EncodeMapStringFloat64(val)
	case []any:
		if val == nil {
			e.writeNull()
			return nil
		}
		return e.EncodeArray(val)
	case []string:
		if val == nil {
			e.writeNull()
			return nil
		}
		e.EncodeStringSlice(val)
	case []int:
		if val == nil {
			e.writeNull()
			return nil
		}
		e.EncodeIntSlice(val)
	case []int32:
		if val == nil {
			e.writeNull()
			return nil
		}
		e.EncodeInt32Slice(val)
	case []int64:
		if val == nil {
			e.writeNull()
			return nil
		}
		e.EncodeInt64Slice(val)
	case []uint64:
		if val == nil {
			e.writeNull()
			return nil
		}
		e.EncodeUint64Slice(val)
	case []float32:
		if val == nil {
			e.writeNull()
			return nil
		}
		// Non-finite elements are rejected by EncodeFloat itself; a pre-scan
		// would just duplicate that check on every clean encode.
		return e.EncodeFloat32Slice(val)
	case []float64:
		if val == nil {
			e.writeNull()
			return nil
		}
		// See []float32: EncodeFloat rejects non-finite values.
		return e.EncodeFloatSlice(val)
	case json.Number:
		// SECURITY: Validate json.Number content before appending
		// json.Number should only contain valid JSON number characters
		//
		// The ROOT package's Number type (also a string-kind literal holder, produced
		// by PreserveNumbers parsing) cannot be case-matched here — internal cannot import
		// the root package — so it registers itself via RegisterRawNumberType and hits
		// the default-branch raw-literal path below. Exact-type registration is what makes
		// that safe: a structural json.Marshaler sniff would skip stdlib's compaction
		// of marshaler output and change error wrapping for user types.
		if !IsValidJSONNumber(string(val)) {
			return fmt.Errorf("invalid json.Number: %s", string(val))
		}
		e.buf = append(e.buf, val...)
	case json.RawMessage:
		// SECURITY: Validate RawMessage is valid JSON before appending
		// This prevents malformed JSON from corrupting the output
		//
		// Match encoding/json: a nil RawMessage encodes as null; an empty
		// non-nil one is an error (appending zero bytes would emit invalid
		// JSON such as {"a":}).
		if len(val) == 0 {
			if val == nil {
				e.buf = append(e.buf, "null"...)
				return nil
			}
			return fmt.Errorf("json: error calling MarshalJSON for type json.RawMessage: unexpected end of JSON input")
		}
		if !json.Valid(val) {
			return fmt.Errorf("invalid json.RawMessage: not valid JSON")
		}
		// Raw JSON is appended verbatim — fused string escaping cannot cover it. In HTML mode,
		// flag the session so the caller runs the whole-output post-pass for parity (rare path;
		// see HTMLFixupNeeded).
		if e.htmlEscape && NeedsHTMLEscapeBytes(val) {
			e.rawHTMLEscapeFixup = true
		}
		e.buf = append(e.buf, val...)
	default:
		// Registered raw-literal holder types (root Number — internal cannot import it, see
		// RegisterRawNumberType): emit verbatim after validation. The bare "invalid number
		// literal" error mirrors Number.MarshalJSON's text; the stdlib MarshalerError wrapper
		// is not applied on this path (errors.As(MarshalerError) callers must match by message).
		if toLiteral, ok := rawNumberTypes.Load(reflect.TypeOf(v)); ok {
			lit := toLiteral.(func(any) string)(v)
			if !IsValidJSONNumber(lit) {
				return fmt.Errorf("json: invalid number literal %q", lit)
			}
			e.buf = append(e.buf, lit...)
			return nil
		}
		// Fallback to stdlib for complex types
		return e.encodeSlow(v)
	}
	return nil
}

// encodeSlow uses standard library for complex types
func (e *FastEncoder) encodeSlow(v any) error {
	// Use stdlib marshal (SECURITY: v may carry a panicking user marshaler —
	// stdlib re-panics those on json/v2 toolchains; see MarshalStdSafe)
	data, err := MarshalStdSafe(v)
	if err != nil {
		return err
	}
	e.buf = append(e.buf, data...)
	return nil
}

// EncodeString encodes a JSON string PERFORMANCE: Avoids reflection, uses inline escaping
// with combined UTF-8 validation SECURITY: Validates UTF-8 encoding per RFC 8259. With htmlEscape
// off (default — FastMarshal's raw contract), HTML characters are NOT escaped here and callers
// post-process with HTMLEscapeBytes when needed. With SetHTMLEscape(true), <, >, & are escaped
// in this same single pass and the caller's post-pass scan+copy is unnecessary (json.RawMessage
// sessions excepted — see HTMLFixupNeeded).
func (e *FastEncoder) EncodeString(s string) {
	e.buf = append(e.buf, '"')

	// Fast path: combined check for escape needs and UTF-8 validity
	// SECURITY: RFC 8259 requires JSON strings to be valid UTF-8
	// PERFORMANCE: Single pass validation instead of separate needsEscape + utf8.ValidString
	table := &needsEscapeTable
	if e.htmlEscape {
		table = &needsEscapeOrHTMLTable
	}
	if isSafeString(s, table) {
		e.buf = append(e.buf, s...)
		e.buf = append(e.buf, '"')
		return
	}

	// Slow path: escape special characters and validate/fix UTF-8
	e.escapeString(s)
	e.buf = append(e.buf, '"')
}

// isSafeString checks if a string is safe for direct JSON output (no escaping needed AND valid
// UTF-8) PERFORMANCE: Combined single-pass check with optimized paths for common cases table
// selects the escape-byte set (JSON-only, or JSON+HTML for the fused escape mode). Returns true
// only if the string:
//  1. Contains no characters that need escaping per table (control chars,
//     quotes, backslashes — plus <, >, & in HTML mode)
//  2. Is valid UTF-8 (all high bytes are part of valid multi-byte sequences)
func isSafeString(s string, table *[256]bool) bool {
	n := len(s)
	if n == 0 {
		return true
	}

	// PERFORMANCE: Fast path for short strings (<=8 bytes)
	// Avoids SWAR loop overhead for very common small strings
	if n <= 8 {
		for i := 0; i < n; i++ {
			c := s[i]
			if table[c] || c >= 0x80 {
				return false
			}
		}
		return true
	}

	// Process 8 bytes at a time
	for i := 0; i+8 <= n; i += 8 {
		// Load 8 bytes
		b0, b1, b2, b3 := s[i], s[i+1], s[i+2], s[i+3]
		b4, b5, b6, b7 := s[i+4], s[i+5], s[i+6], s[i+7]

		// Table screen, unconditionally: the table owns the full escape set (control chars,
		// quote, backslash — plus <, >, & in HTML mode) and must be checked for every byte.
		if table[b0] || table[b1] || table[b2] || table[b3] ||
			table[b4] || table[b5] || table[b6] || table[b7] {
			return false
		}

		// UTF-8 validation: check for high bytes (>= 0x80)
		// High bytes indicate multi-byte UTF-8 sequences which need validation
		if (b0 | b1 | b2 | b3 | b4 | b5 | b6 | b7) >= 0x80 {
			// Has high bytes - fall back to full UTF-8 validation
			// This is slower but handles all UTF-8 edge cases correctly
			return false
		}
	}

	// Check remaining bytes (less than 8)
	for i := n &^ 7; i < n; i++ {
		c := s[i]
		if table[c] {
			return false
		}
		// Check for high bytes in remainder
		if c >= 0x80 {
			return false
		}
	}

	return true
}

// escapeString escapes special characters for JSON PERFORMANCE: Ordinary ASCII bytes advance one
// screen-table lookup at a time and clean runs copy as a single batch segment between escapables.
// SECURITY: Validates UTF-8 encoding and replaces invalid sequences. Escapes U+2028/U+2029
// unconditionally (encoding/json parity — they terminate lines in JavaScript). With htmlEscape
// off (default — FastMarshal's raw contract), HTML characters (<, >, &) are NOT escaped here —
// the screen table passes them through as ordinary bytes and the caller's post-pass
// (NeedsHTMLEscapeBytes/HTMLEscapeBytes in html_escape.go) handles them. With SetHTMLEscape(true)
// they are escaped in this same pass.
func (e *FastEncoder) escapeString(s string) {
	// ASCII screen table: the JSON-escape set, extended with <, >, & in HTML
	// mode. One lookup per byte decides "ordinary" vs "needs handling";
	// high bytes always take the rune-decoding path.
	screen := &needsEscapeTable
	if e.htmlEscape {
		screen = &needsEscapeOrHTMLTable
	}

	start := 0
	n := len(s)

	for i := 0; i < n; {
		c := s[i]

		// Fast screen: ordinary ASCII bytes advance one table lookup at a time; escapables
		// and high bytes fall through.
		if c < 0x80 {
			if !screen[c] {
				i++
				continue
			}
			// Escapable ASCII byte falls through to the switch below.
		} else {
			// SECURITY: Check for invalid UTF-8 sequences (high bytes)
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && size == 1 {
				// Invalid UTF-8 sequence - batch append safe portion then replace
				if start < i {
					e.buf = append(e.buf, s[start:i]...)
				}
				e.buf = append(e.buf, "\\ufffd"...)
				i++
				start = i
				continue
			}
			// Stdlib parity: U+2028/U+2029 are valid JSON but terminate lines
			// in JavaScript; encoding/json escapes them UNCONDITIONALLY — even
			// under SetEscapeHTML(false) — and so does escapeRune in the full
			// encoder (see encoding.go), so fast-encoder output consumed
			// without the caller's HTML-escape post-pass (Set/Delete mutation
			// results via FastMarshalToString, Encoder with SetEscapeHTML(false))
			// carries no raw line separators into JS-embedded strings.
			if r == 0x2028 || r == 0x2029 {
				if start < i {
					e.buf = append(e.buf, s[start:i]...)
				}
				if r == 0x2028 {
					e.buf = append(e.buf, "\\u2028"...)
				} else {
					e.buf = append(e.buf, "\\u2029"...)
				}
				i += size
				start = i
				continue
			}
			// Valid multi-byte UTF-8 - skip entire rune
			i += size
			continue
		}

		// Batch append the safe portion before this character
		if start < i {
			e.buf = append(e.buf, s[start:i]...)
		}

		// Escape the special character
		switch c {
		case '"':
			e.buf = append(e.buf, '\\', '"')
		case '\\':
			e.buf = append(e.buf, '\\', '\\')
		case '\b':
			e.buf = append(e.buf, '\\', 'b')
		case '\f':
			e.buf = append(e.buf, '\\', 'f')
		case '\n':
			e.buf = append(e.buf, '\\', 'n')
		case '\r':
			e.buf = append(e.buf, '\\', 'r')
		case '\t':
			e.buf = append(e.buf, '\\', 't')
		case '<', '>', '&':
			// Fused HTML escape (SetHTMLEscape(true)): byte-for-byte the sequences
			// the HTMLEscapeBytes post-pass emits. Only HTML mode routes these bytes here —
			// the screen table passes them through as ordinary printable bytes in raw
			// mode (FastMarshal contract).
			switch c {
			case '<':
				e.buf = append(e.buf, '\\', 'u', '0', '0', '3', 'c')
			case '>':
				e.buf = append(e.buf, '\\', 'u', '0', '0', '3', 'e')
			default: // '&'
				e.buf = append(e.buf, '\\', 'u', '0', '0', '2', '6')
			}
		default:
			// Control characters
			e.buf = append(e.buf, '\\', 'u', '0', '0')
			e.buf = appendHex(e.buf, c)
		}

		i++
		start = i
	}

	// Append remaining safe portion
	if start < n {
		e.buf = append(e.buf, s[start:]...)
	}
}

// appendHex appends a two-digit hex representation
func appendHex(buf []byte, c byte) []byte {
	buf = append(buf, hexChars[c>>4])
	buf = append(buf, hexChars[c&0x0f])
	return buf
}

// EncodeInt encodes an integer
// PERFORMANCE: Uses pre-computed lookup tables for integers -9999 to 9999
func (e *FastEncoder) EncodeInt(n int64) {
	// Fast path for small positive integers (0-99)
	if n >= 0 && n < 100 {
		e.buf = append(e.buf, smallInts[n]...)
		return
	}

	// Fast path for medium positive integers (100-999)
	if n >= 100 && n < 1000 {
		e.buf = append(e.buf, mediumInts[n-100]...)
		return
	}

	// Fast path for large positive integers (1000-9999)
	if n >= 1000 && n < 10000 {
		e.buf = append(e.buf, largeInts[n-1000]...)
		return
	}

	// Fast path for small negative integers (-1 to -99)
	if n < 0 && n > -100 {
		e.buf = append(e.buf, smallIntsNeg[-n]...)
		return
	}

	// Fast path for medium negative integers (-100 to -999)
	if n <= -100 && n > -1000 {
		e.buf = append(e.buf, mediumIntsNeg[-n-100]...)
		return
	}

	// Fast path for large negative integers (-1000 to -9999)
	if n <= -1000 && n > -10000 {
		e.buf = append(e.buf, largeIntsNeg[-n-1000]...)
		return
	}

	// Use strconv for larger values
	e.buf = strconv.AppendInt(e.buf, n, 10)
}

// EncodeUint encodes an unsigned integer
// PERFORMANCE: Uses pre-computed lookup tables for integers 0-9999
func (e *FastEncoder) EncodeUint(n uint64) {
	// Fast path for small integers (0-99)
	if n < 100 {
		e.buf = append(e.buf, smallInts[n]...)
		return
	}

	// Fast path for medium integers (100-999)
	if n < 1000 {
		e.buf = append(e.buf, mediumInts[n-100]...)
		return
	}

	// Fast path for large integers (1000-9999)
	if n < 10000 {
		e.buf = append(e.buf, largeInts[n-1000]...)
		return
	}

	// Use strconv for larger values
	e.buf = strconv.AppendUint(e.buf, n, 10)
}

// Pre-computed string representations of integers 0-99
var smallInts = [100][]byte{
	[]byte("0"), []byte("1"), []byte("2"), []byte("3"), []byte("4"),
	[]byte("5"), []byte("6"), []byte("7"), []byte("8"), []byte("9"),
	[]byte("10"), []byte("11"), []byte("12"), []byte("13"), []byte("14"),
	[]byte("15"), []byte("16"), []byte("17"), []byte("18"), []byte("19"),
	[]byte("20"), []byte("21"), []byte("22"), []byte("23"), []byte("24"),
	[]byte("25"), []byte("26"), []byte("27"), []byte("28"), []byte("29"),
	[]byte("30"), []byte("31"), []byte("32"), []byte("33"), []byte("34"),
	[]byte("35"), []byte("36"), []byte("37"), []byte("38"), []byte("39"),
	[]byte("40"), []byte("41"), []byte("42"), []byte("43"), []byte("44"),
	[]byte("45"), []byte("46"), []byte("47"), []byte("48"), []byte("49"),
	[]byte("50"), []byte("51"), []byte("52"), []byte("53"), []byte("54"),
	[]byte("55"), []byte("56"), []byte("57"), []byte("58"), []byte("59"),
	[]byte("60"), []byte("61"), []byte("62"), []byte("63"), []byte("64"),
	[]byte("65"), []byte("66"), []byte("67"), []byte("68"), []byte("69"),
	[]byte("70"), []byte("71"), []byte("72"), []byte("73"), []byte("74"),
	[]byte("75"), []byte("76"), []byte("77"), []byte("78"), []byte("79"),
	[]byte("80"), []byte("81"), []byte("82"), []byte("83"), []byte("84"),
	[]byte("85"), []byte("86"), []byte("87"), []byte("88"), []byte("89"),
	[]byte("90"), []byte("91"), []byte("92"), []byte("93"), []byte("94"),
	[]byte("95"), []byte("96"), []byte("97"), []byte("98"), []byte("99"),
}

// mediumInts contains pre-computed string representations of integers 100-999
// PERFORMANCE: Avoids strconv.AppendInt for common integer range
var mediumInts [900][]byte

// largeInts contains pre-computed string representations of integers 1000-9999
// PERFORMANCE: Avoids strconv.AppendInt for common 4-digit integer range
var largeInts [9000][]byte

// smallIntsNeg contains pre-computed string representations of negative integers -1 to -99
var smallIntsNeg [100][]byte

// mediumIntsNeg contains pre-computed string representations of negative integers -100 to -999
// PERFORMANCE: Avoids strconv.AppendInt for common negative 3-digit integer range
var mediumIntsNeg [900][]byte

// largeIntsNeg contains pre-computed string representations of negative integers -1000 to -9999
// PERFORMANCE: Avoids strconv.AppendInt for common negative 4-digit integer range
var largeIntsNeg [9000][]byte

// init initializes the medium and negative integer lookup tables and common floats
// PERFORMANCE: Optimized initialization using direct byte array construction
// avoids string concatenation allocations
func init() {
	// Pre-allocate a single buffer for building numbers
	var buf [4]byte

	// Initialize medium integers (100-999) - direct byte construction
	for i := range 900 {
		n := i + 100
		buf[0] = byte('0' + n/100)
		buf[1] = byte('0' + (n/10)%10)
		buf[2] = byte('0' + n%10)
		// Create a copy since buf will be reused
		mediumInts[i] = []byte{buf[0], buf[1], buf[2]}
	}

	// Initialize large integers (1000-9999) - direct byte construction
	var buf4 [4]byte
	for i := range 9000 {
		n := i + 1000
		buf4[0] = byte('0' + n/1000)
		buf4[1] = byte('0' + (n/100)%10)
		buf4[2] = byte('0' + (n/10)%10)
		buf4[3] = byte('0' + n%10)
		largeInts[i] = []byte{buf4[0], buf4[1], buf4[2], buf4[3]}
	}

	// Initialize negative integers (-1 to -99)
	smallIntsNeg[0] = []byte{} // unused (index 0)
	for i := 1; i < 100; i++ {
		positive := smallInts[i]
		smallIntsNeg[i] = []byte{'-', positive[0]}
		if len(positive) > 1 {
			smallIntsNeg[i] = append(smallIntsNeg[i], positive[1:]...)
		}
	}

	// Initialize medium negative integers (-100 to -999)
	for i := range 900 {
		mediumIntsNeg[i] = []byte{'-', mediumInts[i][0], mediumInts[i][1], mediumInts[i][2]}
	}

	// Initialize large negative integers (-1000 to -9999)
	for i := range 9000 {
		largeIntsNeg[i] = []byte{'-', largeInts[i][0], largeInts[i][1], largeInts[i][2], largeInts[i][3]}
	}

	// Initialize common floats table. Keys and byte values are DERIVED from the value list
	// via AppendJSONFloat — never hand-write IEEE 754 bit patterns here. A roundtrip test
	// (TestCommonFloatsTableIntegrity) guards every entry.
	commonFloats = make(map[uint64][]byte, len(commonFloatValues))
	for _, v := range commonFloatValues {
		commonFloats[math.Float64bits(v)] = AppendJSONFloat(nil, v, 64)
	}
}

// commonFloatValues lists the float literals pre-encoded in commonFloats: integers 0..10 range,
// n.x decimals, common fractions/percentages and round power-of-ten magnitudes (see init above).
var commonFloatValues = []float64{
	1, 2, 3, 4, 5, 6, 7, 8, 9, 10,
	0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.9,
	1.1, 1.2, 1.3, 1.4, 1.5, 1.6, 1.7, 1.8, 1.9,
	2.1, 2.2, 2.3, 2.4, 2.5, 2.6, 2.7, 2.8, 2.9,
	3.1, 3.2, 3.3, 3.4, 3.5, 3.6, 3.7, 3.8, 3.9,
	4.1, 4.2, 4.3, 4.4, 4.5, 4.6, 4.7, 4.8, 4.9,
	5.1, 5.2, 5.3, 5.4, 5.5, 5.6, 5.7, 5.8, 5.9,
	0.25, 0.75, 0.125, 0.375,
	0.01, 0.05, 0.15,
	0.001,
	30, 50, 100, 1000, 10000,
	-1, -2, -3, -4, -5, -0.5, -0.1, -10, -100, -1000,
}

// commonFloats contains pre-computed string representations of common float values
// PERFORMANCE: Avoids strconv.AppendFloat for frequently used floats
var commonFloats map[uint64][]byte

// float64ToBits converts float64 to its IEEE 754 binary representation
// PERFORMANCE: Uses math.Float64bits for zero-allocation conversion
func float64ToBits(f float64) uint64 {
	return math.Float64bits(f)
}

// isIntegerFloat checks if a float64 is an integer value
// PERFORMANCE: Fast check for integer-like floats that can use integer encoding
func isIntegerFloat(f float64) bool {
	// Fast path: check if the float is an integer
	// A float is an integer if f == float64(int64(f))
	// But we need to handle large values that don't fit in int64
	if f < 0 {
		return f == float64(int64(f)) && f >= -9007199254740992
	}
	return f == float64(int64(f)) && f <= 9007199254740992
}

// errUnsupportedFloat mirrors encoding/json's UnsupportedValueError message
// for NaN/±Inf, which cannot be represented in JSON.
func errUnsupportedFloat(f float64, bits int) error {
	return fmt.Errorf("json: unsupported value: %s", strconv.FormatFloat(f, 'g', -1, bits))
}

// EncodeFloat encodes a floating point number.
// PERFORMANCE: Uses pre-computed common values and fast integer conversion.
//
// NaN and ±Inf are not representable in JSON (RFC 8259), and encoding/json returns
// UnsupportedValueError for them. EncodeFloat rejects them the same way, matching
// the reject-everywhere policy enforced around every production caller (scalar/slice/map
// pre-checks): EncodeFloat returns the error itself; the per-caller pre-check loops only fail
// before any partial output is written.
func (e *FastEncoder) EncodeFloat(n float64, bits int) error {
	// Fast path for zero. Negative zero keeps its sign ("-0") for encoding/json parity (stdlib's
	// floatEncoder emits the sign); positive zero stays on the fast path to avoid a strconv call
	// for this very common value.
	if n == 0 {
		if math.Signbit(n) {
			e.buf = append(e.buf, '-', '0')
		} else {
			e.buf = append(e.buf, '0')
		}
		return nil
	}

	// Non-finite values are not representable in JSON — reject like encoding/json (see
	// the method comment).
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return errUnsupportedFloat(n, bits)
	}

	// PERFORMANCE: Fast path for common float values
	bits64 := float64ToBits(n)
	if cached, ok := commonFloats[bits64]; ok {
		e.buf = append(e.buf, cached...)
		return nil
	}

	// PERFORMANCE: Fast path for small integer floats (0-99)
	// These can be encoded using the smallInts lookup table. Bound must stay
	// n < len(smallInts): 100.0 is served by the commonFloats table above.
	if n >= 0 && n < 100 {
		intVal := int64(n)
		if n == float64(intVal) {
			e.buf = append(e.buf, smallInts[intVal]...)
			return nil
		}
	}

	// PERFORMANCE: Fast path for integer-like floats — 64-bit values only. A 32-bit value widened
	// to float64 can be an exact integer whose shortest float32 representation differs
	// (float32(384445856) prints as "384445860" in stdlib), so 32-bit inputs must fall
	// through to AppendJSONFloat, which formats with the caller's bit size.
	if bits == 64 && isIntegerFloat(n) {
		if n < 0 {
			e.EncodeInt(int64(n))
		} else {
			e.EncodeUint(uint64(n))
		}
		return nil
	}

	// General case: match encoding/json's floatEncoder so output stays
	// compatible (e.g. 1e21 -> "1e+21", not a 22-digit decimal; very small
	// magnitudes use scientific notation). AppendJSONFloat is the single source
	// of truth shared with the root-package customEncoder.
	e.buf = AppendJSONFloat(e.buf, n, bits)
	return nil
}

// AppendJSONFloat appends f to dst using the same formatting rules as encoding/json's
// floatEncoder (Go stdlib): shortest representation, 'f' for moderate magnitudes, 'e' (lowercase,
// signed exponent) when abs < 1e-6 or abs >= 1e21, plus the stdlib "e-09" -> "e-9" cleanup. bits
// is 32 or 64.
//
// This is the single source of truth for stdlib-compatible float formatting in this package;
// FastEncoder.EncodeFloat and the root customEncoder both route through it so their output stays
// identical and byte-compatible with encoding/json for finite values.
//
// Callers must handle NaN/Inf BEFORE calling this — stdlib returns an *UnsupportedValueError
// for those; this function assumes f is finite.
func AppendJSONFloat(dst []byte, f float64, bits int) []byte {
	abs := f
	if f < 0 {
		abs = -f
	}
	fmtByte := byte('f')
	if abs != 0 {
		if bits == 32 {
			a := float32(abs)
			if a < 1e-6 || a >= 1e21 {
				fmtByte = 'e'
			}
		} else {
			if abs < 1e-6 || abs >= 1e21 {
				fmtByte = 'e'
			}
		}
	}
	dst = strconv.AppendFloat(dst, f, fmtByte, -1, bits)
	if fmtByte == 'e' {
		// clean up e-09 to e-9 (mirror encoding/json floatEncoder)
		n := len(dst)
		if n >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
			dst[n-2] = dst[n-1]
			dst = dst[:n-1]
		}
	}
	return dst
}

// EncodeBool encodes a boolean
func (e *FastEncoder) EncodeBool(b bool) {
	if b {
		e.buf = append(e.buf, "true"...)
	} else {
		e.buf = append(e.buf, "false"...)
	}
}

// EncodeMap encodes a map[string]any
// PERFORMANCE: Pre-allocates buffer capacity based on map size estimate
func (e *FastEncoder) EncodeMap(m map[string]any) error {
	if err := e.enterContainer(); err != nil {
		return err
	}
	defer e.leaveContainer()

	// PERFORMANCE: Pre-grow buffer to reduce reallocations
	// Estimate: each entry needs ~32 bytes on average (key + value + quotes + colon + comma)
	needed := len(m) * 32
	if cap(e.buf)-len(e.buf) < needed {
		e.buf = append(e.buf[:cap(e.buf)], make([]byte, needed)...)[:len(e.buf)]
	}

	e.buf = append(e.buf, '{')
	first := true

	// Sorted iteration keeps output deterministic and encoding/json-compatible.
	for k, v := range SortedEntries(m) {
		if !first {
			e.buf = append(e.buf, ',')
		}
		first = false

		e.EncodeString(k)
		e.buf = append(e.buf, ':')

		if err := e.EncodeValue(v); err != nil {
			return err
		}
	}

	e.buf = append(e.buf, '}')
	return nil
}

// EncodeMapStringString encodes a map[string]string
func (e *FastEncoder) EncodeMapStringString(m map[string]string) error {
	// PERFORMANCE: Pre-grow buffer to reduce reallocations
	needed := len(m) * 32
	if cap(e.buf)-len(e.buf) < needed {
		e.buf = append(e.buf[:cap(e.buf)], make([]byte, needed)...)[:len(e.buf)]
	}

	e.buf = append(e.buf, '{')
	first := true

	for k, v := range SortedEntries(m) {
		if !first {
			e.buf = append(e.buf, ',')
		}
		first = false

		e.EncodeString(k)
		e.buf = append(e.buf, ':')
		e.EncodeString(v)
	}

	e.buf = append(e.buf, '}')
	return nil
}

// EncodeMapStringInt encodes a map[string]int
func (e *FastEncoder) EncodeMapStringInt(m map[string]int) error {
	// PERFORMANCE: Pre-grow buffer to reduce reallocations
	needed := len(m) * 24
	if cap(e.buf)-len(e.buf) < needed {
		e.buf = append(e.buf[:cap(e.buf)], make([]byte, needed)...)[:len(e.buf)]
	}

	e.buf = append(e.buf, '{')
	first := true

	for k, v := range SortedEntries(m) {
		if !first {
			e.buf = append(e.buf, ',')
		}
		first = false

		e.EncodeString(k)
		e.buf = append(e.buf, ':')
		e.EncodeInt(int64(v))
	}

	e.buf = append(e.buf, '}')
	return nil
}

// EncodeArray encodes a []any
// PERFORMANCE: Pre-allocates buffer capacity based on array size estimate
func (e *FastEncoder) EncodeArray(arr []any) error {
	if err := e.enterContainer(); err != nil {
		return err
	}
	defer e.leaveContainer()

	// PERFORMANCE: Pre-grow buffer to reduce reallocations for large arrays
	n := len(arr)
	if n > 8 {
		// Estimate: each element needs ~16 bytes on average
		needed := n * 16
		if cap(e.buf)-len(e.buf) < needed {
			e.buf = append(e.buf[:cap(e.buf)], make([]byte, needed)...)[:len(e.buf)]
		}
	}

	e.buf = append(e.buf, '[')

	for i, v := range arr {
		if i > 0 {
			e.buf = append(e.buf, ',')
		}
		if err := e.EncodeValue(v); err != nil {
			return err
		}
	}

	e.buf = append(e.buf, ']')
	return nil
}

// EncodeStringSlice encodes a []string
// PERFORMANCE: Pre-allocates buffer for large slices
func (e *FastEncoder) EncodeStringSlice(arr []string) {
	// Pre-allocate for large slices
	if n := len(arr); n > 8 {
		totalLen := n * 2 // brackets and commas
		for _, s := range arr {
			totalLen += len(s) + 4 // quotes + potential escape overhead
		}
		if cap(e.buf)-len(e.buf) < totalLen {
			e.buf = append(e.buf[:cap(e.buf)], make([]byte, totalLen)...)[:len(e.buf)]
		}
	}

	e.buf = append(e.buf, '[')

	for i, v := range arr {
		if i > 0 {
			e.buf = append(e.buf, ',')
		}
		e.EncodeString(v)
	}

	e.buf = append(e.buf, ']')
}

// EncodeIntSlice encodes a []int
// PERFORMANCE: Pre-allocates buffer for large slices
func (e *FastEncoder) EncodeIntSlice(arr []int) {
	// Each int needs at most 20 bytes (max int64 digits + comma)
	if n := len(arr); n > 8 {
		needed := n * 12 // average estimate
		if cap(e.buf)-len(e.buf) < needed {
			e.buf = append(e.buf[:cap(e.buf)], make([]byte, needed)...)[:len(e.buf)]
		}
	}

	e.buf = append(e.buf, '[')

	for i, v := range arr {
		if i > 0 {
			e.buf = append(e.buf, ',')
		}
		e.EncodeInt(int64(v))
	}

	e.buf = append(e.buf, ']')
}

// EncodeFloatSlice encodes a []float64
// PERFORMANCE: Pre-allocates buffer for large slices
// Propagates EncodeFloat's non-finite rejection.
func (e *FastEncoder) EncodeFloatSlice(arr []float64) error {
	// Each float needs at most 24 bytes
	if n := len(arr); n > 8 {
		needed := n * 16 // average estimate
		if cap(e.buf)-len(e.buf) < needed {
			e.buf = append(e.buf[:cap(e.buf)], make([]byte, needed)...)[:len(e.buf)]
		}
	}

	e.buf = append(e.buf, '[')

	for i, v := range arr {
		if i > 0 {
			e.buf = append(e.buf, ',')
		}
		if err := e.EncodeFloat(v, 64); err != nil {
			return err
		}
	}

	e.buf = append(e.buf, ']')
	return nil
}

// EncodeInt32Slice encodes a []int32
// PERFORMANCE: Specialized encoder avoids interface conversion overhead
func (e *FastEncoder) EncodeInt32Slice(arr []int32) {
	e.buf = append(e.buf, '[')

	for i, v := range arr {
		if i > 0 {
			e.buf = append(e.buf, ',')
		}
		e.EncodeInt(int64(v))
	}

	e.buf = append(e.buf, ']')
}

// EncodeFloat32Slice encodes a []float32
// PERFORMANCE: Specialized encoder avoids interface conversion overhead
// Propagates EncodeFloat's non-finite rejection.
func (e *FastEncoder) EncodeFloat32Slice(arr []float32) error {
	e.buf = append(e.buf, '[')

	for i, v := range arr {
		if i > 0 {
			e.buf = append(e.buf, ',')
		}
		if err := e.EncodeFloat(float64(v), 32); err != nil {
			return err
		}
	}

	e.buf = append(e.buf, ']')
	return nil
}

// ============================================================================
// EXTENDED TYPE ENCODERS
// PERFORMANCE: Specialized encoders avoid reflection overhead
// ============================================================================

// EncodeTime encodes a time.Time in RFC3339Nano format, matching encoding/json
// (which preserves sub-second precision via time.Time.MarshalJSON).
//
// RFC3339 timestamps cannot represent years outside [0,9999]; encoding/json
// returns an error for those, and this fast path rejects them with the same
// stdlib message rather than silently producing invalid JSON.
func (e *FastEncoder) EncodeTime(t time.Time) error {
	if y := t.Year(); y < 0 || y > 9999 {
		return fmt.Errorf("json: error calling MarshalJSON for type time.Time: Time.MarshalJSON: year outside of range [0,9999]")
	}
	e.buf = append(e.buf, '"')
	// AppendFormat writes straight into e.buf — t.Format would allocate a throwaway string
	// per encoded timestamp.
	e.buf = t.AppendFormat(e.buf, time.RFC3339Nano)
	e.buf = append(e.buf, '"')
	return nil
}

// EncodeBase64 encodes a []byte as base64 string
// PERFORMANCE: Encodes directly into buffer to avoid intermediate string allocation
func (e *FastEncoder) EncodeBase64(b []byte) {
	encLen := base64.StdEncoding.EncodedLen(len(b))
	// Ensure capacity: 1 (quote) + encLen + 1 (quote)
	if cap(e.buf)-len(e.buf) < encLen+2 {
		newBuf := make([]byte, len(e.buf), len(e.buf)+encLen+2)
		copy(newBuf, e.buf)
		e.buf = newBuf
	}
	e.buf = append(e.buf, '"')
	start := len(e.buf)
	e.buf = e.buf[:start+encLen]
	base64.StdEncoding.Encode(e.buf[start:], b)
	e.buf = append(e.buf, '"')
}

// EncodeMapStringInt64 encodes a map[string]int64
func (e *FastEncoder) EncodeMapStringInt64(m map[string]int64) error {
	// PERFORMANCE: Pre-grow buffer to reduce reallocations
	needed := len(m) * 24
	if cap(e.buf)-len(e.buf) < needed {
		e.buf = append(e.buf[:cap(e.buf)], make([]byte, needed)...)[:len(e.buf)]
	}

	e.buf = append(e.buf, '{')
	first := true

	for k, v := range SortedEntries(m) {
		if !first {
			e.buf = append(e.buf, ',')
		}
		first = false

		e.EncodeString(k)
		e.buf = append(e.buf, ':')
		e.EncodeInt(v)
	}

	e.buf = append(e.buf, '}')
	return nil
}

// EncodeMapStringFloat64 encodes a map[string]float64
func (e *FastEncoder) EncodeMapStringFloat64(m map[string]float64) error {
	// PERFORMANCE: Pre-grow buffer to reduce reallocations
	needed := len(m) * 28
	if cap(e.buf)-len(e.buf) < needed {
		e.buf = append(e.buf[:cap(e.buf)], make([]byte, needed)...)[:len(e.buf)]
	}

	e.buf = append(e.buf, '{')
	first := true

	for k, v := range SortedEntries(m) {
		if !first {
			e.buf = append(e.buf, ',')
		}
		first = false

		e.EncodeString(k)
		e.buf = append(e.buf, ':')
		// EncodeFloat rejects non-finite values itself — a pre-scan of the map
		// would duplicate that check on every clean encode.
		if err := e.EncodeFloat(v, 64); err != nil {
			return err
		}
	}

	e.buf = append(e.buf, '}')
	return nil
}

// EncodeInt64Slice encodes a []int64
func (e *FastEncoder) EncodeInt64Slice(arr []int64) {
	e.buf = append(e.buf, '[')

	for i, v := range arr {
		if i > 0 {
			e.buf = append(e.buf, ',')
		}
		e.EncodeInt(v)
	}

	e.buf = append(e.buf, ']')
}

// EncodeUint64Slice encodes a []uint64
func (e *FastEncoder) EncodeUint64Slice(arr []uint64) {
	e.buf = append(e.buf, '[')

	for i, v := range arr {
		if i > 0 {
			e.buf = append(e.buf, ',')
		}
		e.EncodeUint(v)
	}

	e.buf = append(e.buf, ']')
}

// ============================================================================
// FAST DECODING UTILITIES
// ============================================================================

// FastParseInt parses an integer from a byte slice
// PERFORMANCE: Avoids string allocation by parsing directly from bytes
//
// Currently test-only: production path parsing uses ParseIntFast.
func FastParseInt(b []byte) (int64, error) {
	if len(b) == 0 {
		return 0, strconv.ErrSyntax
	}

	// Handle sign
	neg := false
	start := 0
	if b[0] == '-' {
		neg = true
		start = 1
		if len(b) == 1 {
			return 0, strconv.ErrSyntax
		}
	}

	// Parse digits with proper overflow detection
	var n int64
	for i := start; i < len(b); i++ {
		c := b[i]
		if c < '0' || c > '9' {
			return 0, strconv.ErrSyntax
		}
		digit := int64(c - '0')

		// Overflow detection:
		// For positive: n*10 + digit <= MaxInt64 (9223372036854775807)
		// For negative: -(n*10 + digit) >= MinInt64 (-9223372036854775808)
		// MinInt64 = -9223372036854775808, so we need n*10 + digit <= 9223372036854775808
		// MaxInt64 = 9223372036854775807, so we need n*10 + digit <= 9223372036854775807
		if neg {
			// For negative numbers, the absolute value can be up to 9223372036854775808
			// Check: n*10 + digit <= 9223372036854775808
			// Safe threshold: n < 922337203685477580 OR (n == 922337203685477580 AND digit <= 8)
			//
			// SECURITY NOTE: The boundary case "-9223372036854775808" (MinInt64) is valid:
			//   - After parsing "922337203685477580", n = 922337203685477580
			//   - The final digit is 8
			//   - Condition: n == maxVal/10 (922337203685477580) AND digit == 8
			//   - This passes the check (digit > 8 would fail), so we allow it
			//   - After negation: n = -9223372036854775808, which is exactly MinInt64
			//
			// CRITICAL: The check "digit > 8" (not "digit >= 8") is intentional and correct.
			// Changing to ">=" would incorrectly reject the valid MinInt64 value.
			const maxVal = 1 << 63 // 9223372036854775808
			if n > maxVal/10 || (n == maxVal/10 && digit > 8) {
				return 0, strconv.ErrRange
			}
		} else {
			// For positive numbers, the value can be up to 9223372036854775807
			// Check: n*10 + digit <= 9223372036854775807
			// Safe threshold: n < 922337203685477580 OR (n == 922337203685477580 AND digit <= 7)
			//
			// SECURITY NOTE: MaxInt64 is 9223372036854775807, last digit is 7
			//   - After parsing "922337203685477580", n = 922337203685477580
			//   - The final digit must be <= 7
			//   - Condition: digit > 7 would overflow, correctly rejected
			const maxVal = 1<<63 - 1 // 9223372036854775807
			if n > maxVal/10 || (n == maxVal/10 && digit > 7) {
				return 0, strconv.ErrRange
			}
		}
		n = n*10 + digit
	}

	if neg {
		n = -n
	}

	return n, nil
}

// ============================================================================
// FAST MARSHAL/UNMARSHAL FUNCTIONS
// ============================================================================

// FastMarshal marshals a value to JSON using the fast encoder
//
// Currently test-only: FastMarshalToString is the live path.
func FastMarshal(v any) ([]byte, error) {
	e := GetEncoder()
	defer PutEncoder(e)

	err := e.EncodeValue(v)
	if err != nil {
		return nil, err
	}

	// Make a copy since encoder buffer is reused
	result := make([]byte, len(e.buf))
	copy(result, e.buf)
	return result, nil
}

// FastMarshalToString marshals a value to a JSON string
func FastMarshalToString(v any) (result string, err error) {
	// SAFETY: shared single point behind the mutation re-encode paths
	// (Set/SetMultiple/Delete/ForeachReturn) — a panic in the fast encoder
	// surfaces as an error, never as a process crash. Mirrors MarshalStdSafe.
	defer func() {
		if r := recover(); r != nil {
			result = ""
			err = fmt.Errorf("fast marshal panicked: %v", r)
		}
	}()

	e := GetEncoder()
	defer PutEncoder(e)

	err = e.EncodeValue(v)
	if err != nil {
		return "", err
	}

	return string(e.buf), nil
}

// FastMarshalToStringHTMLEscaped is FastMarshalToString with HTML escaping fused into the encode
// pass: <, >, & are emitted in their six-character lowercase hex escape form (the same sequences
// the HTMLEscapeBytes post-pass emits) in the same single pass that JSON-escapes strings,
// replacing the caller-side NeedsHTMLEscapeBytes scan + HTMLEscapeBytes re-copy. Output
// is byte-identical to FastMarshalToString followed by that post-pass; only sessions carrying
// a json.RawMessage with raw HTML bytes (HTMLFixupNeeded) fall back
// to the whole-output post-pass.
func FastMarshalToStringHTMLEscaped(v any) (result string, err error) {
	// SAFETY: mirrors FastMarshalToString's panic net (same caller family).
	defer func() {
		if r := recover(); r != nil {
			result = ""
			err = fmt.Errorf("fast marshal panicked: %v", r)
		}
	}()

	e := GetEncoder()
	defer PutEncoder(e)

	e.SetHTMLEscape(true)
	err = e.EncodeValue(v)
	if err != nil {
		return "", err
	}

	// Rare fixup: RawMessage content arrived raw — escape the whole output exactly as the old
	// post-pass did. The buffer copy owns its memory, so the returned string is independent
	// of the pooled encoder buffer.
	if e.HTMLFixupNeeded() {
		var buf bytes.Buffer
		buf.Grow(len(e.buf) + 16)
		HTMLEscapeBytesTo(&buf, e.buf)
		return buf.String(), nil
	}

	return string(e.buf), nil
}

// ============================================================================
// SECURITY VALIDATION HELPERS
// ============================================================================

// ============================================================================
// STRUCT ENCODER CACHE
// Caches struct field information for faster encoding
// PERFORMANCE: Type-specific encoding functions avoid reflection overhead
// ============================================================================

// StructFieldInfo contains cached information about a struct field
type StructFieldInfo struct {
	Index     int
	Name      string
	OmitEmpty bool
	EncodeFn  func(*FastEncoder, reflect.Value) error // Type-specific encoder
	Offset    uintptr                                 // Field offset for direct access
	Type      reflect.Type                            // Cached type information
	IsPointer bool                                    // Whether the field is a pointer type
}

// structEncoderCache caches struct encoding information
var structEncoderCache sync.Map

// GetStructEncoder gets cached struct field info
// PERFORMANCE: Generates type-specific encoding functions for known types
//
// Currently test-only: encodeSlow routes complex types through stdlib json.Marshal, so this chain
// (GetStructEncoder/getEncodeFn) is exercised only by tests. ClearStructEncoderCache
// IS production code (called by the root package's ShutdownGlobalProcessor).
func GetStructEncoder(t reflect.Type) []StructFieldInfo {
	if v, ok := structEncoderCache.Load(t); ok {
		return v.([]StructFieldInfo)
	}

	// Build field info
	fields := make([]StructFieldInfo, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}

		jsonTag := f.Tag.Get("json")
		name := f.Name
		omitEmpty := false

		if jsonTag != "" {
			parts := splitTag(jsonTag)
			// Deviation pin: `json:"-"` (skip the whole field in stdlib) is NOT honored here —
			// the name falls back to f.Name and the field is encoded. Divergent from stdlib;
			// correct this BEFORE ever wiring the struct-encoder chain (a bare "-" must skip
			// the field; "-" with options like "-,omitempty" must not). splitTag drops empty
			// segments, so the option-only tag `","` yields a nil slice — guard the index (the
			// same tag-grammar boundary as the "-" deviation above).
			if len(parts) > 0 {
				if parts[0] != "" && parts[0] != "-" {
					name = parts[0]
				}
				for _, p := range parts[1:] { // parts[1:] panics on the empty slice — see guard note above
					if p == "omitempty" {
						omitEmpty = true
					}
				}
			}
		}

		info := StructFieldInfo{
			Index:     i,
			Name:      name,
			OmitEmpty: omitEmpty,
			Offset:    f.Offset,
			Type:      f.Type,
			IsPointer: f.Type.Kind() == reflect.Pointer,
			EncodeFn:  getEncodeFn(f.Type),
		}

		fields = append(fields, info)
	}

	// Cache it
	actual, _ := structEncoderCache.LoadOrStore(t, fields)
	return actual.([]StructFieldInfo)
}

// ClearStructEncoderCache removes all entries from the struct encoder cache.
// Call this to reclaim memory when the set of encoded struct types changes
// (e.g., after unloading plugins or in long-running services with dynamic types).
func ClearStructEncoderCache() {
	structEncoderCache.Range(func(key, _ any) bool {
		structEncoderCache.Delete(key)
		return true
	})
}

// getEncodeFn returns a type-specific encoding function for the given type
// PERFORMANCE: Avoids reflection for common types by generating specialized encoders
//
// Currently test-only: see GetStructEncoder.
func getEncodeFn(t reflect.Type) func(*FastEncoder, reflect.Value) error {
	// Handle pointer types
	if t.Kind() == reflect.Pointer {
		elemType := t.Elem()
		// A pointer-to-struct element encoder is resolved at ENCODE time, not here. Resolving
		// eagerly recurses into GetStructEncoder for self-referential types (type Node struct{
		// Next *Node }) before their own cache entry exists — infinite recursion, fatal stack
		// overflow. By first encode the struct's field list is always in the cache (or built
		// then, with the recursion broken by this same deferral).
		if elemType.Kind() == reflect.Struct {
			return func(e *FastEncoder, v reflect.Value) error {
				if v.IsNil() {
					e.buf = append(e.buf, "null"...)
					return nil
				}
				return getEncodeFn(elemType)(e, v.Elem())
			}
		}
		elemEncoder := getEncodeFn(elemType)
		return func(e *FastEncoder, v reflect.Value) error {
			if v.IsNil() {
				e.buf = append(e.buf, "null"...)
				return nil
			}
			return elemEncoder(e, v.Elem())
		}
	}

	// Generate type-specific encoders for primitive types
	switch t.Kind() {
	case reflect.String:
		return func(e *FastEncoder, v reflect.Value) error {
			e.EncodeString(v.String())
			return nil
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return func(e *FastEncoder, v reflect.Value) error {
			e.EncodeInt(v.Int())
			return nil
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return func(e *FastEncoder, v reflect.Value) error {
			e.EncodeUint(v.Uint())
			return nil
		}
	case reflect.Float32:
		return func(e *FastEncoder, v reflect.Value) error {
			return e.EncodeFloat(v.Float(), 32)
		}
	case reflect.Float64:
		return func(e *FastEncoder, v reflect.Value) error {
			return e.EncodeFloat(v.Float(), 64)
		}
	case reflect.Bool:
		return func(e *FastEncoder, v reflect.Value) error {
			e.EncodeBool(v.Bool())
			return nil
		}
	case reflect.Slice:
		// Check for byte slice
		if t.Elem().Kind() == reflect.Uint8 {
			return func(e *FastEncoder, v reflect.Value) error {
				if v.IsNil() {
					e.buf = append(e.buf, "null"...)
					return nil
				}
				e.EncodeBase64(v.Bytes())
				return nil
			}
		}
		// Fall through to generic handling
	case reflect.Map:
		// Check for common map types
		if t.Key().Kind() == reflect.String {
			switch t.Elem().Kind() {
			case reflect.String:
				return func(e *FastEncoder, v reflect.Value) error {
					if v.IsNil() {
						e.buf = append(e.buf, "null"...)
						return nil
					}
					return e.EncodeMapStringString(v.Interface().(map[string]string))
				}
			case reflect.Int:
				return func(e *FastEncoder, v reflect.Value) error {
					if v.IsNil() {
						e.buf = append(e.buf, "null"...)
						return nil
					}
					return e.EncodeMapStringInt(v.Interface().(map[string]int))
				}
			case reflect.Int64:
				return func(e *FastEncoder, v reflect.Value) error {
					if v.IsNil() {
						e.buf = append(e.buf, "null"...)
						return nil
					}
					return e.EncodeMapStringInt64(v.Interface().(map[string]int64))
				}
			case reflect.Float64:
				return func(e *FastEncoder, v reflect.Value) error {
					if v.IsNil() {
						e.buf = append(e.buf, "null"...)
						return nil
					}
					return e.EncodeMapStringFloat64(v.Interface().(map[string]float64))
				}
			}
		}
		// Fall through to generic handling
	case reflect.Struct:
		// Resolve the field list lazily at first encode, not here — an eager call recurses
		// for self-referential structs (see the pointer branch above). GetStructEncoder memoizes,
		// so the per-encode cost is one sync.Map hit after warm-up.
		return func(e *FastEncoder, v reflect.Value) error {
			nestedFields := GetStructEncoder(t)
			e.buf = append(e.buf, '{')
			first := true
			for _, f := range nestedFields {
				fieldVal := v.Field(f.Index)
				if f.OmitEmpty && isEmptyValue(fieldVal) {
					continue
				}
				if !first {
					e.buf = append(e.buf, ',')
				}
				first = false
				e.EncodeString(f.Name)
				e.buf = append(e.buf, ':')
				if f.EncodeFn != nil {
					if err := f.EncodeFn(e, fieldVal); err != nil {
						return err
					}
				} else {
					if err := e.EncodeValue(fieldVal.Interface()); err != nil {
						return err
					}
				}
			}
			e.buf = append(e.buf, '}')
			return nil
		}
	}

	// Return nil for types that need generic handling
	// The caller will use EncodeValue for these
	return nil
}

// isEmptyValue checks if a value should be considered empty for omitempty
func isEmptyValue(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Array, reflect.Map, reflect.Slice, reflect.String:
		return v.Len() == 0
	case reflect.Bool:
		return !v.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int() == 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return v.Uint() == 0
	case reflect.Float32, reflect.Float64:
		return v.Float() == 0
	case reflect.Interface, reflect.Pointer:
		return v.IsNil()
	}
	return false
}

// splitTag splits a struct tag into parts
func splitTag(tag string) []string {
	var parts []string
	start := 0
	for i := 0; i <= len(tag); i++ {
		if i == len(tag) || tag[i] == ',' {
			if i > start {
				parts = append(parts, tag[start:i])
			}
			start = i + 1
		}
	}
	return parts
}

// ============================================================================
// ZERO-COPY STRING OPERATIONS
// ============================================================================

// ============================================================================
// ADDITIONAL BUFFER POOLS FOR ENCODING
// ============================================================================

// FastBufferPool is a pool of byte buffers for fast encoding
var FastBufferPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 512))
	},
}

// GetFastBuffer gets a buffer from the pool
//
// Currently test-only: the encoder/HTML-escape pools above are the live ones.
func GetFastBuffer() *bytes.Buffer {
	buf := FastBufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

// PutFastBuffer returns a buffer to the pool
func PutFastBuffer(buf *bytes.Buffer) {
	// Nil guard matching every other Put* in this package — a nil buffer
	// would panic on Cap() instead of being ignored.
	if buf == nil {
		return
	}
	if buf.Cap() <= MaxPoolBufferSize/4 { // Don't pool very large buffers
		FastBufferPool.Put(buf)
	}
}
