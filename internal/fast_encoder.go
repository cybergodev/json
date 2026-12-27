package internal

import (
	"bytes"
	"encoding"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// sortedEntry is the (key,value) pair encodeSortedMap's stack tier collects during the range pass,
// so the sorted walk needs no per-key map lookup (each lookup re-hashes the key).
type sortedEntry[V any] struct {
	k string
	v V
}

// ============================================================================
// LOOKUP TABLES FOR STRING ESCAPING
// PERFORMANCE: Pre-computed lookup table avoids byte-by-byte checks
// ============================================================================

// needsEscapeTable is a pre-computed lookup table for characters that need escaping Index is the byte value,
// value is true if escaping is needed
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

// needsEscapeOrHTMLTable is needsEscapeTable plus the HTML-escape bytes ('<', '>', '&').
// It backs the fused HTML-escape fast path: a string cleared by this table
// can be appended verbatim because nothing in it needs JSON or HTML escaping
// (U+2028/U+2029 still route to the escape loop via the >=0x80 high-byte check,
// where they are escaped unconditionally — encoding/json parity).
var needsEscapeOrHTMLTable = func() [256]bool {
	t := needsEscapeTable
	t['<'] = true
	t['>'] = true
	t['&'] = true
	return t
}()

// Note: HexDigits and StringToBytes are defined in encoding.go; the live byte buffer pool (encoderBufferPool) lives in encoding.go.

// ============================================================================
// FAST JSON ENCODER
// Encoding without reflection for common types
// ============================================================================

// FastEncoder provides fast JSON encoding without reflection for common types
type FastEncoder struct {
	buf []byte
	// depth tracks container nesting (set by EncodeMap/EncodeArray) so a self-referential value (m["self"] = m) errors out instead of recursing until the goroutine stack is exhausted - a fatal,
	// unrecoverable crash.
	depth int
	// maxDepthCap overrides maxEncodeDepth when positive.
	// The root package sets it from Config.MaxDepth so the fast path enforces the SAME depth cap as the custom encoder.
	// Zero/negative = package default.
	maxDepthCap int
	// htmlEscape fuses HTML escaping (<, >, & emitted in their six-character hex escape form) into EncodeString,
	// replacing the caller-side NeedsHTMLEscapeBytes scan + HTMLEscapeBytes re-copy post-pass.
	// Off (default), strings carrying these bytes are emitted raw — FastMarshal's contract.
	htmlEscape bool
	// rawHTMLEscapeFixup is set when raw JSON appended during the session (json.RawMessage) carries bytes needing HTML escape —
	// the only output region fused string escaping cannot cover. Callers wanting fully escaped output must run the whole-output post-pass when this is true (HTMLFixupNeeded).
	rawHTMLEscapeFixup bool
	// slowPathUsed is set when the session fell back to stdlib marshal (encodeSlow) for any typed value.
	// stdlib ALWAYS HTML-escapes, so a session with htmlEscape off and this flag on has produced a mixed document:
	// raw native segments next to escaped typed segments. Callers honoring SetEscapeHTML(false) must re-encode on the full path (SlowPathUsed).
	slowPathUsed bool
}

// SetHTMLEscape toggles fused HTML escaping for this encoder session. It must be set right after checkout and before EncodeValue;
// resetState clears it on both pool checkout and return, so it never leaks across sessions.
func (e *FastEncoder) SetHTMLEscape(on bool) {
	e.htmlEscape = on
}

// HTMLFixupNeeded reports whether raw JSON appended during the session — json.RawMessage —
// carried bytes requiring HTML escaping. True means the fused in-string escaping did not cover the whole output;
// byte parity with the old post-pass requires running — NeedsHTMLEscapeBytes/HTMLEscapeBytes over the entire buffer in that case.
// (Rare: only RawMessage-carrying sessions with HTML-escape mode on can set it.)
func (e *FastEncoder) HTMLFixupNeeded() bool {
	return e.rawHTMLEscapeFixup
}

// SlowPathUsed reports whether the session fell back to stdlib marshal (encodeSlow) for any typed value.
// With SetHTMLEscape off, such output mixes raw native segments with stdlib's always-escaped typed segments —
// callers honoring SetEscapeHTML(false) must re-encode on the full path instead of writing these bytes.
// (Rare: only non-native roots bypass the caller gate outright; this flag catches typed LEAVES inside a native root.)
func (e *FastEncoder) SlowPathUsed() bool {
	return e.slowPathUsed
}

// rawNumberTypes registers string-kind number-literal holder types for direct verbatim emission in EncodeValue's default branch.
// Keyed by exact reflect.Type: no structural sniffing,
// so user types can never collide into the raw path
// (a generic json.Marshaler passthrough was rejected for exactly that reason —
// it would skip stdlib compaction of marshaler output
// and change error wrapping for arbitrary user marshalers).
var rawNumberTypes sync.Map // reflect.Type -> func(any) string

// RegisterRawNumberType teaches the fast encoder to emit, verbatim,
// values of the string-kind literal-holder type t (after IsValidJSONNumber validation),
// where literal extracts the raw literal text from a boxed value. The root package registers its Number type here at init time —
// internal cannot import the root type (import cycle), and unexported marker methods cannot satisfy interfaces across packages,
// so exact-type registration is the only collision-free bridge.
// Without it every holder leaf detours through encodeSlow: stdlib reflection marshaling measured at ~2µs + 30 allocations per leaf,
// on number-heavy PreserveNumbers mutation re-encodes. Registration is write-once at package init,
// read-only after. A nil type/extractor or a non-string kind is ignored —
// the type then degrades to the encodeSlow fallback (correct output, old cost).
func RegisterRawNumberType(t reflect.Type, literal func(v any) string) {
	if t == nil || literal == nil || t.Kind() != reflect.String {
		return
	}
	rawNumberTypes.Store(t, literal)
}

// SetMaxEncodeDepth sets the per-encoder container-depth cap; n <= 0 resets to the package default.
// Stale caps never leak across pool users: both checkout (GetEncoder/GetEncoderWithSize) and return (PutEncoder) run resetState,
// which clears maxDepthCap and depth.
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

// maxEncodeDepth bounds container nesting during encoding. MaxNestingDepth is the package-wide limit applied to decoding;
// encoding uses the same bound.
const maxEncodeDepth = MaxNestingDepth

// enterContainer increments the nesting depth and reports an error once it exceeds maxEncodeDepth (a possible reference cycle).
// leaveContainer pairs with it on the way out.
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

// mediumEncoderPool for buffers between 1KB and 4KB PERFORMANCE: Better size matching for medium-sized encodings
var mediumEncoderPool = sync.Pool{
	New: func() any {
		return &FastEncoder{
			buf: make([]byte, 0, 2048),
		}
	},
}

// largeEncoderPool for buffers between 4KB and 64KB Tiered pools prevent memory bloat from large buffers
var largeEncoderPool = sync.Pool{
	New: func() any {
		return &FastEncoder{
			buf: make([]byte, 0, 8192),
		}
	},
}

// encoderPoolRot drives GetEncoder's round-robin across the three tiers.
var encoderPoolRot atomic.Uint32

// GetEncoder retrieves an encoder from the pool, rotating round-robin across ALL three tiers —
// PutEncoder routes buffers grown past their tier into medium/large. Rotation drains every tier;
// checkout-side resetState makes cross-tier reuse safe — depth/cap state never crosses pool boundaries —
// and buffers grow to need on demand regardless of which tier an encoder came from.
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

// GetEncoderWithSize retrieves an encoder with appropriate capacity hint.
// PERFORMANCE: Use tiered pools for better memory management and reduced allocations
//
// Currently test-only: GetEncoder drains all three tiers itself, so grown buffers circulate regardless.
func getEncoderWithSize(hint int) *FastEncoder {
	if hint <= 1024 {
		return GetEncoder()
	}
	var e *FastEncoder
	if hint <= 4096 {
		e = mediumEncoderPool.Get().(*FastEncoder)
	} else {
		// Everything above 4096 shares the large pool — the former separate >65536 arm
		// was byte-identical to this one.
		e = largeEncoderPool.Get().(*FastEncoder)
	}
	e.resetState()
	return e
}

// PutEncoder returns an encoder to the appropriate pool.
// PERFORMANCE: Use tiered pools - buffers > 64KB are discarded to prevent memory bloat
//
// The encoder's per-session state — depth, maxDepthCap — is cleared BEFORE pooling so pooled objects are always clean.
// Checkout-side resetState makes this belt-and-braces: the invariant — "no stale caps or depths cross pool boundaries" —
// now holds even if one side regresses.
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

// resetState clears ALL per-session encoder state: buffer, nesting depth, the per-instance depth cap,
// and the fused HTML-escape mode (with its RawMessage fixup flag). It is the single source of truth for the pool's no-leak contract,
// run on both checkout and return.
//
// Depth matters here: an EncodeValue that fails mid-container skips the leaveContainer pairs,
// leaving depth elevated; resetState guarantees that residual never affects a subsequent encode.
func (e *FastEncoder) resetState() {
	e.buf = e.buf[:0]
	e.depth = 0
	e.maxDepthCap = 0
	e.htmlEscape = false
	e.rawHTMLEscapeFixup = false
	e.slowPathUsed = false
}

// Reset clears the encoder buffer ONLY — depth and maxDepthCap survive so a caller can reuse the encoder mid-session,
// with its configured cap intact. For a from-scratch encoder (or after an error),
// prefer returning this one to the pool and checking out a fresh one via GetEncoder.
func (e *FastEncoder) Reset() {
	e.buf = e.buf[:0]
}

// EncodeValue encodes any value to JSON. Uses fast paths for common types, falls back to stdlib for complex types.
// Returns an error when the container nesting exceeds the depth cap or the stdlib fallback fails.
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
		// DIVERGENCE vs encoding/json: the EMPTY json.Number("") errors here, while stdlib
		// (v1 and current) emits the literal 0 — the historical "In Go1.5 the empty string
		// encodes to 0" special case. The mutation re-encode funnels have no fallback, so
		// Set(path, json.Number("")) fails where a stdlib round-trip would succeed; the
		// root Number type already rejects invalid literals the same way, so strictness is
		// the library's chosen posture — recorded here rather than silently divergent.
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
		// DIVERGENCE vs encoding/json: stdlib compacts marshaler output (whitespace inside a
		// RawMessage is stripped), this verbatim append preserves it — `{"raw":{"a": 1}}` here
		// vs stdlib `{"raw":{"a":1}}`. Byte-compat claims elsewhere hold for whitespace-free
		// RawMessages only; the bytes are kept verbatim for v1 output stability.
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

// stdFallbackMaxPointerHops bounds consecutive pointer/interface dereferences in the
// encodeSlow pre-walk (mirrors the root package's maxPointerHops): pointer hops occupy no
// container level, so the depth counter alone cannot bound a deep finite chain.
const stdFallbackMaxPointerHops = 1000

// encodeSlow uses standard library for complex types
func (e *FastEncoder) encodeSlow(v any) error {
	// SECURITY (depth cap): stdlib marshal has NO depth cap of its own — without this gate a
	// typed value nested inside a JSON-native root (map[string]any{"x": deepStructChain})
	// recursed through stdlib until fatal goroutine-stack exhaustion, a crash no recover net
	// can intercept. Pre-walk the typed subtree against the REMAINING native-depth budget:
	// this aligns the fast path's total-depth verdict with the full custom-encoder path and
	// makes stack exhaustion unreachable. All-native trees never reach here — the hot path
	// pays nothing.
	remaining := e.effectiveMaxDepth() - e.depth
	if !stdFallbackDepthOK(v, remaining) {
		return fmt.Errorf("json: unsupported value: nesting exceeds maximum depth %d (possible reference cycle)", e.effectiveMaxDepth())
	}
	// Use stdlib marshal (SECURITY: v may carry a panicking user marshaler —
	// stdlib re-panics those on json/v2 toolchains; see MarshalStdSafe)
	data, err := MarshalStdSafe(v)
	if err != nil {
		return err
	}
	// stdlib output is always HTML-escaped; flag the session so callers honoring
	// SetEscapeHTML(false) can detect the mixed raw/escaped output and re-encode
	// on the full path (SlowPathUsed). htmlEscape-on sessions ignore the flag —
	// stdlib's escaping matches the fused mode there.
	e.slowPathUsed = true
	e.buf = append(e.buf, data...)
	return nil
}

// stdFallbackDepthOK reports whether value, about to be handed to the stdlib marshal
// fallback, can encode within remaining container levels. Depth convention mirrors the
// root package's validateDepth: containers (struct/slice/array/map) occupy a level, leaves
// none. Marshaler/TextMarshaler implementers are leaves (stdlib invokes the method instead
// of reflecting into fields — same selection rules: value method, or pointer method on an
// addressable value). Visited pointer identities keep shared (DAG) subtrees from re-walking
// exponentially and terminate pointer cycles (stdlib still reports those downstream,
// verdict unchanged); consecutive pointer hops are bounded separately. Within the budget it
// only rejects shapes whose ENCODED FORM would recurse past it — a type that emits a leaf
// through its own Marshaler is exempt from the field walk.
func stdFallbackDepthOK(value any, remaining int) bool {
	return stdFallbackDepthWalk(reflect.ValueOf(value), remaining, 0, nil)
}

// stdMarshalerTypes are the encode-shortcut interfaces, resolved once: a type implementing
// either emits its JSON through the method — no field recursion to bound.
var (
	stdJSONMarshalerType = reflect.TypeFor[json.Marshaler]()
	stdTextMarshalerType = reflect.TypeFor[encoding.TextMarshaler]()
)

// stdFallbackEncodesAsLeaf reports whether stdlib would encode v through a Marshaler /
// TextMarshaler method instead of reflecting into its fields — mirroring the stdlib
// encoder's selection: the VALUE type's method, or the POINTER type's method when the
// value is addressable.
func stdFallbackEncodesAsLeaf(v reflect.Value) bool {
	t := v.Type()
	if t.Implements(stdJSONMarshalerType) || t.Implements(stdTextMarshalerType) {
		return true
	}
	if v.CanAddr() {
		pt := v.Addr().Type()
		return pt.Implements(stdJSONMarshalerType) || pt.Implements(stdTextMarshalerType)
	}
	return false
}

func stdFallbackDepthWalk(v reflect.Value, remaining, hops int, visited map[any]bool) bool {
	if v.IsValid() && stdFallbackEncodesAsLeaf(v) {
		return true
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return true
		}
		if hops >= stdFallbackMaxPointerHops {
			return false
		}
		if v.Kind() == reflect.Pointer {
			key := v.Interface()
			if visited[key] {
				return true
			}
			if visited == nil {
				visited = make(map[any]bool, 8)
			}
			visited[key] = true
		}
		return stdFallbackDepthWalk(v.Elem(), remaining, hops+1, visited)
	case reflect.Struct:
		if remaining <= 0 {
			return false
		}
		t := v.Type()
		for i := 0; i < v.NumField(); i++ {
			field := t.Field(i)
			// Unexported fields are invisible to stdlib encoding — EXCEPT the unexported
			// EMBEDDED struct kind: stdlib keeps such a field's exported members (promoted,
			// read via unsafe offsets — see flattenStructFields' note in the root package).
			// Skipping those undercounted such subtrees by a container level, so an
			// encodeSlow route could exceed the MaxDepth verdict this walk pre-computes.
			// Plain unexported fields and unexported embedded non-structs stay skipped
			// (stdlib drops both).
			if field.PkgPath != "" && !(field.Anonymous && field.Type.Kind() == reflect.Struct) {
				continue
			}
			if !stdFallbackDepthWalk(v.Field(i), remaining-1, 0, visited) {
				return false
			}
		}
		return true
	case reflect.Slice, reflect.Array:
		if remaining <= 0 {
			return false
		}
		// Flat leaf-element containers ([]int, []string, []byte …) add one level and no
		// deeper recursion — skip the per-element walk on potentially huge containers.
		if stdFallbackLeafElem(v.Type().Elem().Kind()) {
			return true
		}
		for i := 0; i < v.Len(); i++ {
			if !stdFallbackDepthWalk(v.Index(i), remaining-1, 0, visited) {
				return false
			}
		}
		return true
	case reflect.Map:
		if remaining <= 0 {
			return false
		}
		// Map keys cannot carry JSON container recursion (stdlib key kinds are scalars or
		// TextMarshalers) — walk values only, mirroring the root validator.
		if stdFallbackLeafElem(v.Type().Elem().Kind()) {
			return true
		}
		iter := v.MapRange()
		for iter.Next() {
			if !stdFallbackDepthWalk(iter.Value(), remaining-1, 0, visited) {
				return false
			}
		}
		return true
	}
	return true // leaf kinds — no recursion
}

// stdFallbackLeafElem reports whether a container of element kind k holds only JSON leaves,
// so its elements contribute no container depth (bool/string/numbers).
func stdFallbackLeafElem(k reflect.Kind) bool {
	switch k {
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Uintptr, reflect.Float32, reflect.Float64:
		return true
	}
	return false
}

// EncodeString encodes a JSON string. PERFORMANCE: Avoids reflection, uses inline escaping with combined UTF-8 validation.
// SECURITY: Validates UTF-8 encoding per RFC 8259. With htmlEscape off (default — FastMarshal's raw contract),
// HTML characters are NOT escaped here and callers post-process with HTMLEscapeBytes when needed.
// With SetHTMLEscape(true), <, >, & are escaped in this same single pass,
// and the caller's post-pass scan+copy is unnecessary (json.RawMessage sessions excepted — see HTMLFixupNeeded).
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

// isSafeString checks if a string is safe for direct JSON output (no escaping needed AND valid UTF-8) in a single pass,
// with fast paths for common cases; table selects the escape-byte set (JSON-only, or JSON+HTML for the fused escape mode).
// Returns true only if the string:
// 1. Contains no characters that need escaping per table (control chars, quotes, backslashes — plus <, >, & in HTML mode)
// 2. Is valid UTF-8 (all high bytes are part of valid multi-byte sequences)
func isSafeString(s string, table *[256]bool) bool {
	n := len(s)
	if n == 0 {
		return true
	}

	// PERFORMANCE: Fast path for short strings (<=8 bytes)
	// Avoids SWAR loop overhead for very common small strings
	if n <= 8 {
		for i := range n {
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

// escapeString escapes special characters for JSON PERFORMANCE: Ordinary ASCII bytes advance one screen-table lookup at a time and clean runs copy as a single batch segment between escapables.
// SECURITY: Validates UTF-8 encoding and replaces invalid sequences.
// Escapes U+2028/U+2029 unconditionally (encoding/json parity — they terminate lines in JavaScript).
// With htmlEscape off (default — FastMarshal's raw contract), HTML characters (<, >, &) are NOT escaped here —
// the screen table passes them through as ordinary bytes and the caller's post-pass (NeedsHTMLEscapeBytes/HTMLEscapeBytes in html_escape.go) handles them.
// With SetHTMLEscape(true) they are escaped in this same pass.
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
				// Invalid UTF-8 sequence - batch append safe portion then replace with the
				// literal escape text � (same on every library route). TOOLCHAIN NOTE:
				// json/v2-backed stdlib instead emits raw U+FFFD bytes, so a struct root
				// routed through the stdlib fallback diverges byte-wise; kept for v1 output
				// stability (see the ROOT package's customEncoder.escapeRune — encoding.go, not
				// internal/encoding.go). Consequence this note must carry: on a MIXED
				// document under EscapeHTML=true — a fast-encodable root with a typed leaf
				// (struct field) falling to the stdlib fallback — the same invalid byte
				// appears in ONE document two ways: "\ufffd" escape from this arm, raw
				// U+FFFD bytes from the stdlib segment. The SlowPathUsed discard only
				// guards EscapeHTML=false (escapeHTML-on sessions treat stdlib escaping
				// as equivalent), so mixed-form output is the accepted v1-stability
				// posture; re-encoding such a document (parse → encode) normalizes both
				// forms to the escape.
				if start < i {
					e.buf = append(e.buf, s[start:i]...)
				}
				e.buf = append(e.buf, EscReplacement...)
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
					e.buf = append(e.buf, EscLineSep...)
				} else {
					e.buf = append(e.buf, EscParaSep...)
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
				e.buf = append(e.buf, EscLT...)
			case '>':
				e.buf = append(e.buf, EscGT...)
			default: // '&'
				e.buf = append(e.buf, EscAMP...)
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
	buf = append(buf, HexDigits[c>>4])
	buf = append(buf, HexDigits[c&0x0f])
	return buf
}

// EncodeInt encodes an integer. PERFORMANCE: Uses pre-computed lookup tables for integers -9999 to 9999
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

// EncodeUint encodes an unsigned integer. PERFORMANCE: Uses pre-computed lookup tables for integers 0-9999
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

// mediumInts contains pre-computed string representations of integers 100-999 PERFORMANCE: Avoids strconv.AppendInt for common integer range
var mediumInts [900][]byte

// largeInts contains pre-computed string representations of integers 1000-9999 PERFORMANCE: Avoids strconv.AppendInt for common 4-digit integer range
var largeInts [9000][]byte

// smallIntsNeg contains pre-computed string representations of negative integers -1 to -99
var smallIntsNeg [100][]byte

// mediumIntsNeg contains pre-computed string representations of negative integers -100 to -999 PERFORMANCE: Avoids strconv.AppendInt for common negative 3-digit integer range
var mediumIntsNeg [900][]byte

// largeIntsNeg contains pre-computed string representations of negative integers -1000 to -9999 PERFORMANCE: Avoids strconv.AppendInt for common negative 4-digit integer range
var largeIntsNeg [9000][]byte

// init initializes the medium and negative integer lookup tables and common floats PERFORMANCE: Optimized initialization using direct byte array construction avoids string concatenation allocations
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

// commonFloats contains pre-computed string representations of common float values PERFORMANCE: Avoids strconv.AppendFloat for frequently used floats
var commonFloats map[uint64][]byte

// isIntegerFloat checks if a float64 is an integer value PERFORMANCE: Fast check for integer-like floats that can use integer encoding
func isIntegerFloat(f float64) bool {
	// Fast path: check if the float is an integer
	// A float is an integer if f == float64(int64(f))
	// But we need to handle large values that don't fit in int64
	if f < 0 {
		return f == float64(int64(f)) && f >= -9007199254740992
	}
	return f == float64(int64(f)) && f <= 9007199254740992
}

// UnsupportedFloatError reports a float64 value the fast encoder cannot represent (NaN / ±Inf).
// The message mirrors encoding/json's UnsupportedValueError.
// The root package maps it to its exported UnsupportedValueError at the encode boundaries that bypass the full funnel —
// internal cannot construct the root type directly (import cycle).
type UnsupportedFloatError struct {
	// Float is the unrepresentable value.
	Float float64
	// Bits is the source float's width (32 or 64), kept for faithful re-formatting.
	Bits int
}

// Error returns the same text encoding/json uses for unrepresentable floats.
func (e *UnsupportedFloatError) Error() string {
	return "json: unsupported value: " + strconv.FormatFloat(e.Float, 'g', -1, e.Bits)
}

// errUnsupportedFloat mirrors encoding/json's UnsupportedValueError message for NaN/±Inf, which cannot be represented in JSON.
func errUnsupportedFloat(f float64, bits int) error {
	return &UnsupportedFloatError{Float: f, Bits: bits}
}

// EncodeFloat encodes a floating point number. PERFORMANCE: Uses pre-computed common values and fast integer conversion.
//
// NaN and ±Inf are not representable in JSON (RFC 8259), and encoding/json returns UnsupportedValueError for them.
// EncodeFloat rejects them the same way, matching the reject-everywhere policy,
// enforced around every production caller (scalar/slice/map pre-checks): EncodeFloat returns the error itself;
// the per-caller pre-check loops only fail before any partial output is written.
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
	bits64 := math.Float64bits(n)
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
	// to float64 can be a non-representable integer whose shortest float32 representation differs
	// (float32(16777217) prints as "16777216" in stdlib — 2^24+1 has no exact float32 form), so
	// 32-bit inputs must fall through to AppendJSONFloat, which formats with the caller's bit size.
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

// AppendJSONFloat appends f to dst, using the same formatting rules as encoding/json's floatEncoder (Go stdlib): shortest representation,
// 'f' for moderate magnitudes, 'e' (lowercase, signed exponent) when abs < 1e-6 or abs >= 1e21,
// plus the stdlib "e-09" -> "e-9" cleanup. bits is 32 or 64.
//
// This is the single source of truth for stdlib-compatible float formatting in this package;
// FastEncoder.EncodeFloat and the root customEncoder both route through it,
// so their output stays identical and byte-compatible with encoding/json for finite values.
//
// Callers must handle NaN/Inf BEFORE calling this — stdlib returns an *UnsupportedValueError for those;
// AppendJSONFloat assumes f is finite.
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

// EncodeMap encodes a map[string]any. PERFORMANCE: Pre-allocates buffer capacity based on map size estimate.
// Returns an error when the container nesting exceeds the depth cap.
func (e *FastEncoder) EncodeMap(m map[string]any) error {
	if err := e.enterContainer(); err != nil {
		return err
	}
	defer e.leaveContainer()

	// Estimate: each entry needs ~32 bytes on average (key + value + quotes + colon + comma)
	return encodeSortedMap(e, m, 32, e.EncodeValue)
}

// preGrow ensures the buffer can absorb ~needed more bytes without a mid-encode
// reallocation (the encoder's shared append-into-spare-capacity idiom — previously
// hand-copied at nine call sites).
func (e *FastEncoder) preGrow(needed int) {
	if needed > 0 && cap(e.buf)-len(e.buf) < needed {
		e.buf = append(e.buf[:cap(e.buf)], make([]byte, needed)...)[:len(e.buf)]
	}
}

// encodeFlatSlice is the shared skeleton of the flat slice encoders: buffer pre-grow,
// '[', comma-joined elements via the caller's per-element codec, then ']'. The integer
// slice encoders were byte-identical apart from their element codec and grow estimate —
// encodeSortedMap's slice sibling.
func encodeFlatSlice[T any](e *FastEncoder, arr []T, perElemBytes int, encodeElem func(v T) error) error {
	if n := len(arr); n > 8 {
		e.preGrow(n * perElemBytes)
	}

	e.buf = append(e.buf, '[')

	for i, v := range arr {
		if i > 0 {
			e.buf = append(e.buf, ',')
		}
		if err := encodeElem(v); err != nil {
			return err
		}
	}

	e.buf = append(e.buf, ']')
	return nil
}

// encodeSortedMap is the shared skeleton of the EncodeMap* family: buffer pre-grow, '{',
// sorted key iteration (output stays deterministic and encoding/json-compatible), an EncodeString'd key,
// ':' and the caller's per-value encoder, then '}'.
//
// PERFORMANCE (profile-driven): the sorted walk is four DIRECT tier loops, not a range over a
// sorted iterator: on go1.27 the range-over-func yield chain ran every pair through two
// indirect closure calls, and the wide-map tier re-looked-up every key after sorting — the
// closure machinery measured at ~40% of encode-path CPU. Tier structure and byte output are
// unchanged: <=1 ranges directly (a single member needs no separator), two-key maps do a
// compare + swap, the stack tier sorts (key,value) pairs (no per-key re-hash), and the wide
// tier sorts pooled keys. The per-entry body is repeated across tiers on purpose: a shared
// helper would put a call boundary in the encoder's hottest loop.
func encodeSortedMap[V any](e *FastEncoder, m map[string]V, bytesPerEntry int, encodeVal func(V) error) error {
	// PERFORMANCE: Pre-grow buffer to reduce reallocations
	e.preGrow(len(m) * bytesPerEntry)

	e.buf = append(e.buf, '{')

	switch {
	case len(m) <= 1:
		for k, v := range m {
			e.EncodeString(k)
			e.buf = append(e.buf, ':')
			if err := encodeVal(v); err != nil {
				return err
			}
		}
	case len(m) == 2:
		// Two-key maps are the dominant real shape (nested objects); a single
		// compare + swap beats a SortFunc call chain.
		var buf [2]sortedEntry[V]
		entries := buf[:0]
		for k, v := range m {
			entries = append(entries, sortedEntry[V]{k: k, v: v})
		}
		if entries[0].k > entries[1].k {
			entries[0], entries[1] = entries[1], entries[0]
		}
		for i, en := range entries {
			if i > 0 {
				e.buf = append(e.buf, ',')
			}
			e.EncodeString(en.k)
			e.buf = append(e.buf, ':')
			if err := encodeVal(en.v); err != nil {
				return err
			}
		}
	case len(m) <= smallKeysBufSize:
		var buf [smallKeysBufSize]sortedEntry[V]
		entries := buf[:0]
		for k, v := range m {
			entries = append(entries, sortedEntry[V]{k: k, v: v})
		}
		slices.SortFunc(entries, func(a, b sortedEntry[V]) int {
			return strings.Compare(a.k, b.k)
		})
		for i, en := range entries {
			if i > 0 {
				e.buf = append(e.buf, ',')
			}
			e.EncodeString(en.k)
			e.buf = append(e.buf, ':')
			if err := encodeVal(en.v); err != nil {
				return err
			}
		}
	default:
		keysPtr := GetSortedKeysSlice(len(m))
		defer PutSortedKeysSlice(keysPtr)
		keys := *keysPtr
		for k := range m {
			keys = append(keys, k)
		}
		// append may have reallocated; write the final slice back so PutSortedKeysSlice (and
		// its cap check) sees the buffer we sorted.
		*keysPtr = keys
		slices.Sort(keys)
		for i, k := range keys {
			if i > 0 {
				e.buf = append(e.buf, ',')
			}
			e.EncodeString(k)
			e.buf = append(e.buf, ':')
			if err := encodeVal(m[k]); err != nil {
				return err
			}
		}
	}

	e.buf = append(e.buf, '}')
	return nil
}

// EncodeMapStringString encodes a map[string]string. The error return is always nil.
func (e *FastEncoder) EncodeMapStringString(m map[string]string) error {
	return encodeSortedMap(e, m, 32, func(v string) error {
		e.EncodeString(v)
		return nil
	})
}

// EncodeMapStringInt encodes a map[string]int. The error return is always nil.
func (e *FastEncoder) EncodeMapStringInt(m map[string]int) error {
	return encodeSortedMap(e, m, 24, func(v int) error {
		e.EncodeInt(int64(v))
		return nil
	})
}

// EncodeArray encodes a []any. PERFORMANCE: Pre-allocates buffer capacity based on array size estimate.
// Returns an error when the container nesting exceeds the depth cap.
func (e *FastEncoder) EncodeArray(arr []any) error {
	if err := e.enterContainer(); err != nil {
		return err
	}
	defer e.leaveContainer()

	// PERFORMANCE: Pre-grow buffer to reduce reallocations for large arrays
	if n := len(arr); n > 8 {
		e.preGrow(n * 16) // estimate: each element needs ~16 bytes on average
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

// EncodeStringSlice encodes a []string. PERFORMANCE: Pre-allocates buffer for large slices
func (e *FastEncoder) EncodeStringSlice(arr []string) {
	// Pre-allocate for large slices
	if n := len(arr); n > 8 {
		totalLen := n * 2 // brackets and commas
		for _, s := range arr {
			totalLen += len(s) + 4 // quotes + potential escape overhead
		}
		e.preGrow(totalLen)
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

// EncodeIntSlice encodes a []int. PERFORMANCE: Pre-allocates buffer for large slices.
// Thin wrapper over the shared flat-slice skeleton (encodeFlatSlice) — the integer slice
// encoders were byte-identical apart from their element codec and grow estimate.
func (e *FastEncoder) EncodeIntSlice(arr []int) {
	// Intentional discard: digit encoding cannot fail (EncodeInt writes text unconditionally).
	_ = encodeFlatSlice(e, arr, 12, func(v int) error {
		e.EncodeInt(int64(v))
		return nil
	})
}

// EncodeFloatSlice encodes a []float64. PERFORMANCE: Pre-allocates buffer for large slices.
// Propagates EncodeFloat's non-finite rejection.
func (e *FastEncoder) EncodeFloatSlice(arr []float64) error {
	return encodeFlatSlice(e, arr, 16, func(v float64) error {
		return e.EncodeFloat(v, 64)
	})
}

// EncodeInt32Slice encodes a []int32. PERFORMANCE: Specialized encoder avoids interface conversion overhead;
// pre-allocates buffer for large slices (same pattern as EncodeIntSlice).
func (e *FastEncoder) EncodeInt32Slice(arr []int32) {
	// Intentional discard: digit encoding cannot fail (EncodeInt writes text unconditionally).
	_ = encodeFlatSlice(e, arr, 8, func(v int32) error {
		e.EncodeInt(int64(v))
		return nil
	})
}

// EncodeFloat32Slice encodes a []float32. PERFORMANCE: Specialized encoder avoids interface conversion overhead;
// pre-allocates buffer for large slices (same pattern as EncodeFloatSlice).
// Propagates EncodeFloat's non-finite rejection.
func (e *FastEncoder) EncodeFloat32Slice(arr []float32) error {
	return encodeFlatSlice(e, arr, 16, func(v float32) error {
		return e.EncodeFloat(float64(v), 32)
	})
}

// ============================================================================
// EXTENDED TYPE ENCODERS
// PERFORMANCE: Specialized encoders avoid reflection overhead
// ============================================================================

// EncodeTime encodes a time.Time in RFC3339Nano format,
// matching encoding/json (which preserves sub-second precision via time.Time.MarshalJSON).
//
// RFC3339 timestamps cannot represent years outside [0,9999]; encoding/json returns an error for those,
// and this fast path rejects them with the same verdict rather than silently producing invalid JSON.
// TOOLCHAIN NOTE: the message text below is the classic-v1 wording;
// the active stdlib's jsonv2-backed encoder drops the "Time.MarshalJSON:" prefix and reports *time.Time —
// verdict matches, text is v1-stable (see the other TOOLCHAIN NOTEs in this file).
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

// EncodeBase64 encodes a []byte as base64 string. PERFORMANCE: Encodes directly into buffer to avoid intermediate string allocation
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

// EncodeMapStringInt64 encodes a map[string]int64. The error return is always nil.
func (e *FastEncoder) EncodeMapStringInt64(m map[string]int64) error {
	return encodeSortedMap(e, m, 24, func(v int64) error {
		e.EncodeInt(v)
		return nil
	})
}

// EncodeMapStringFloat64 encodes a map[string]float64
func (e *FastEncoder) EncodeMapStringFloat64(m map[string]float64) error {
	// EncodeFloat rejects non-finite values itself — a pre-scan of the map
	// would duplicate that check on every clean encode.
	return encodeSortedMap(e, m, 28, func(v float64) error {
		return e.EncodeFloat(v, 64)
	})
}

// EncodeInt64Slice encodes a []int64. PERFORMANCE:
// Pre-allocates buffer for large slices (same pattern as EncodeIntSlice).
func (e *FastEncoder) EncodeInt64Slice(arr []int64) {
	// Intentional discard: digit encoding cannot fail (EncodeInt writes text unconditionally).
	_ = encodeFlatSlice(e, arr, 12, func(v int64) error {
		e.EncodeInt(v)
		return nil
	})
}

// EncodeUint64Slice encodes a []uint64. PERFORMANCE:
// Pre-allocates buffer for large slices (same pattern as EncodeIntSlice).
func (e *FastEncoder) EncodeUint64Slice(arr []uint64) {
	// Intentional discard: digit encoding cannot fail (EncodeUint writes text unconditionally).
	_ = encodeFlatSlice(e, arr, 12, func(v uint64) error {
		e.EncodeUint(v)
		return nil
	})
}

// ============================================================================
// FAST DECODING UTILITIES
// ============================================================================

// FastParseInt parses an integer from a byte slice. PERFORMANCE: Avoids string allocation by parsing directly from bytes
//
// Benchmark-and-test-only (BenchmarkFastParseInt_*); production path parsing uses ParseIntFast.
// Returns an error when b is not a valid integer literal.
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
			// - After parsing "922337203685477580", n = 922337203685477580
			// - The final digit is 8
			// - Condition: n == maxVal/10 (922337203685477580) AND digit == 8
			// - This passes the check (digit > 8 would fail), so we allow it
			// - After negation: n = -9223372036854775808, which is exactly MinInt64
			//
			// CRITICAL: The check "digit > 8" (not "digit >= 8") is intentional and correct.
			// Changing to ">=" would incorrectly reject the valid MinInt64 value.
			//
			// RANGE FIX: digit 8 at the cutoff is representable ONLY as the FINAL digit —
			// mid-literal it wraps n negative (922337203685477580*10+8 overflows int64), every
			// later overflow check goes inert on the now-negative n, and out-of-range input
			// silently produced garbage with a nil error. Same last-digit gate ParseIntFast
			// applies to its negative arm.
			const maxVal = 1 << 63 // 9223372036854775808
			if n > maxVal/10 || (n == maxVal/10 && (digit > 8 || i != len(b)-1)) {
				return 0, strconv.ErrRange
			}
		} else {
			// For positive numbers, the value can be up to 9223372036854775807
			// Check: n*10 + digit <= 9223372036854775807
			// Safe threshold: n < 922337203685477580 OR (n == 922337203685477580 AND digit <= 7)
			//
			// SECURITY NOTE: MaxInt64 is 9223372036854775807, last digit is 7
			// - After parsing "922337203685477580", n = 922337203685477580
			// - The final digit must be <= 7
			// - Condition: digit > 7 would overflow, correctly rejected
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

// FastMarshal marshals a value to JSON using the fast encoder.
// Test/benchmark-only helper: production re-encode uses the Capped variants
// (FastMarshalToStringCapped / FastMarshalToStringHTMLEscapedCapped, processor.go), which
// carry the caller's depth cap and own HTML post-processing.
func fastMarshal(v any) ([]byte, error) {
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

// fastMarshalRecover is the shared panic net of the FastMarshal* family (four byte-identical defers consolidated): a panic in the fast encoder surfaces as an error,
// never as a process crash. Text preserved verbatim ("fast marshal panicked: %v");
// NewPanicError adds the internal-panic classification so the root's SafeError redacts
// the panic value (which can embed caller data) from the client-safe channel.
func fastMarshalRecover(result *string, err *error) {
	if r := recover(); r != nil {
		*result = ""
		*err = NewPanicError("fast marshal", r)
	}
}

// fastMarshalHTMLFixup renders the rare RawMessage-carried output
// through the whole-output HTML post-pass (shared by the two escaping variants;
// the copy owns its memory, so the returned string is independent of the pooled encoder buffer).
func fastMarshalHTMLFixup(e *FastEncoder) string {
	var buf bytes.Buffer
	buf.Grow(len(e.buf) + 16)
	HTMLEscapeBytesTo(&buf, e.buf)
	return buf.String()
}

// fastMarshalToString is the shared core of the four exported variants: encoder draw,
// the variant's escaping/cap setup, the encode, and the escaping variant's fixup post-pass.
func fastMarshalToString(v any, maxDepth int, htmlEscape bool) (result string, err error) {
	defer fastMarshalRecover(&result, &err)

	e := GetEncoder()
	defer PutEncoder(e)

	if htmlEscape {
		e.SetHTMLEscape(true)
	}
	if maxDepth > 0 {
		e.SetMaxEncodeDepth(maxDepth)
	}
	if err := e.EncodeValue(v); err != nil {
		return "", err
	}
	if htmlEscape && e.HTMLFixupNeeded() {
		return fastMarshalHTMLFixup(e), nil
	}
	return string(e.buf), nil
}

// FastMarshalToString marshals a value to a JSON string.
// SAFETY: shared single point behind the mutation re-encode paths (Set/SetMultiple/Delete/ForeachReturn) —
// a panic in the fast encoder surfaces as an error, never as a process crash. Mirrors MarshalStdSafe.
func FastMarshalToString(v any) (result string, err error) {
	return fastMarshalToString(v, 0, false)
}

// FastMarshalToStringHTMLEscaped is FastMarshalToString, with HTML escaping fused into the encode pass: <,
// >, & are emitted in their six-character lowercase hex escape form — the same sequences the HTMLEscapeBytes post-pass emits —
// in the same single pass that JSON-escapes strings, replacing the caller-side NeedsHTMLEscapeBytes scan + HTMLEscapeBytes re-copy.
// Output is byte-identical to FastMarshalToString followed by that post-pass;
// only sessions carrying a json.RawMessage with raw HTML bytes — HTMLFixupNeeded — fall back to the whole-output post-pass.
func FastMarshalToStringHTMLEscaped(v any) (result string, err error) {
	// SAFETY: mirrors FastMarshalToString's panic net (same caller family).
	return fastMarshalToString(v, 0, true)
}

// FastMarshalToStringCapped is FastMarshalToString with a per-call container-depth cap: n <= 0 uses the package default.
// Error surface: FastMarshalToString's — the depth-cap error or a converted encoder panic.
// The mutation re-encode path uses it so a result document can never be deeper than the caller's MaxNestingDepthSecurity scan cap —
// otherwise a tightened scan cap could emit a document the library itself refuses to read back.
// PutEncoder resets the cap, so the pool contract is unchanged.
func FastMarshalToStringCapped(v any, maxDepth int) (result string, err error) {
	return fastMarshalToString(v, maxDepth, false)
}

// FastMarshalToStringHTMLEscapedCapped is FastMarshalToStringHTMLEscaped with the per-call container-depth cap of FastMarshalToStringCapped.
func FastMarshalToStringHTMLEscapedCapped(v any, maxDepth int) (result string, err error) {
	return fastMarshalToString(v, maxDepth, true)
}
