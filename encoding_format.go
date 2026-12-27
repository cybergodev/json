package json

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/cybergodev/json/internal"
)

// appendCompactJSON copies src to dst with insignificant whitespace elided.
// String literals (including their escapes) are copied byte-for-byte, so key order,
// number literals ("1e3", "1.10", >2^53 integers), and existing escape sequences are preserved exactly —
// matching encoding/json.Compact, which is a pure whitespace filter. The caller MUST have validated src as JSON first;
// this function makes no syntactic judgments of its own.
func appendCompactJSON(dst, src []byte) []byte {
	inString := false
	escaped := false
	// stringClose remembers this string's closing quote across the escape pairs consumed
	// after it: -1 = not located yet, >=0 = absolute offset of the close, -2 = scanned and
	// the tail has none. SECURITY/PERF (linear scan): the close is found ONCE per string —
	// the first-hit quote cannot be preceded by any quote (escaped or not), so while it is
	// still ahead of i it stays the valid closer and the per-pair backslash scan is bounded
	// by the gap to the next escape, whose lengths sum to the body length: every byte is
	// scanned O(1) times. When a consumed escape pair WAS the remembered quote (an escaped
	// quote), the offset falls behind i and the scan re-runs — again gap-bounded, so still
	// linear. The former quote-first order re-ran the quote-to-close scan per escape pair:
	// correct, but one string of k escapes cost O(k·body), turning a single
	// Compact/Prettify/Indent call on a ~2MB crafted document into tens of CPU-seconds
	// (BenchmarkCompact_EscapeDense pins the shape).
	stringClose := -1
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inString {
			if escaped {
				// The byte consumed by the prior escape: copied verbatim and can
				// never close the string (an escaped quote stays string content).
				dst = append(dst, c)
				escaped = false
				continue
			}
			// PERFORMANCE: bulk-copy the string body up to the remembered closing quote or the
			// next escape (IndexByte memmove-speed scans instead of one append per byte); the
			// close is located once per string (see stringClose), keeping the pass linear.
			rem := src[i:]
			closeOff := -1
			if stringClose >= 0 {
				if stringClose > i {
					closeOff = stringClose - i
				}
			}
			if closeOff < 0 && stringClose >= -1 {
				// Not yet located, or the remembered close was the just-consumed escaped quote.
				closeOff = bytes.IndexByte(rem, '"')
				if closeOff >= 0 {
					stringClose = i + closeOff
				} else {
					stringClose = -2 // unterminated tail: never re-scan for the close
				}
			}
			searchLen := len(rem)
			if closeOff >= 0 {
				searchLen = closeOff
			}
			if bs := bytes.IndexByte(rem[:searchLen], '\\'); bs >= 0 {
				dst = append(dst, rem[:bs+1]...)
				i += bs
				escaped = true
				continue
			}
			if closeOff >= 0 {
				dst = append(dst, rem[:closeOff+1]...)
				i += closeOff
				inString = false
				stringClose = -1
				continue
			}
			// Unterminated tail (caller-must-validate defensive arm): copy the rest.
			dst = append(dst, rem...)
			break
		}
		switch c {
		case ' ', '\t', '\r', '\n':
			// Insignificant whitespace outside strings: dropped.
		case '"':
			dst = append(dst, c)
			inString = true
		default:
			// PERFORMANCE: bulk-copy the run of pass-through bytes (everything but
			// whitespace and quotes — see compactPassThroughTable) with one append
			// memmove instead of one append per byte.
			j := i + 1
			for j < len(src) && compactPassThroughTable[src[j]] {
				j++
			}
			dst = append(dst, src[i:j]...)
			i = j - 1
		}
	}
	return dst
}

// compactPassThroughTable marks the bytes appendCompactJSON copies verbatim outside
// strings: false exactly for whitespace (dropped) and the opening quote (string start),
// so a pass-through run bulk-copies to the next handled byte.
var compactPassThroughTable = func() [256]bool {
	var t [256]bool
	for i := range t {
		t[i] = true
	}
	t[' '] = false
	t['\t'] = false
	t['\r'] = false
	t['\n'] = false
	t['"'] = false
	return t
}()

// nextSignificant returns the index of the next non-whitespace byte at or after i, or -1 when the remainder is all whitespace.
func nextSignificant(src []byte, i int) int {
	for ; i < len(src); i++ {
		switch src[i] {
		case ' ', '\t', '\r', '\n':
		default:
			return i
		}
	}
	return -1
}

// appendIndentJSON copies src to dst re-indented, preserving every non-space byte exactly (values, key order, number literals, escapes) —
// the same whitespace-only contract as encoding/json.Indent. Empty containers stay inline ({} and []),
// a space follows each colon, and each nesting level adds one indent after prefix. Leading whitespace is dropped;
// whitespace after the top-level value is copied verbatim (stdlib preserves a trailing file newline).
// The caller MUST have validated src as JSON first.
func appendIndentJSON(dst, src []byte, prefix, indent string) []byte {
	depth := 0
	inString := false
	escaped := false
	// stringClose: the linear-scan close-tracking described on appendCompactJSON — the same
	// state machine, plus lineHasContent on the close arm.
	stringClose := -1
	// lineHasContent tracks whether anything was emitted since the last newline: a closing
	// bracket only emits its own newline when the container had members.
	lineHasContent := false
	// rootBegun records that the top-level value's first significant byte was emitted:
	// whitespace at depth 0 before it is leading (dropped), after it is trailing (copied).
	rootBegun := false

	for i := 0; i < len(src); i++ {
		c := src[i]
		if inString {
			if escaped {
				// The byte consumed by the prior escape: copied verbatim and can
				// never close the string (an escaped quote stays string content).
				dst = append(dst, c)
				escaped = false
				continue
			}
			// PERFORMANCE: bulk-copy the string body (see appendCompactJSON — same
			// close-tracking linear scan).
			rem := src[i:]
			closeOff := -1
			if stringClose >= 0 {
				if stringClose > i {
					closeOff = stringClose - i
				}
			}
			if closeOff < 0 && stringClose >= -1 {
				// Not yet located, or the remembered close was the just-consumed escaped quote.
				closeOff = bytes.IndexByte(rem, '"')
				if closeOff >= 0 {
					stringClose = i + closeOff
				} else {
					stringClose = -2 // unterminated tail: never re-scan for the close
				}
			}
			searchLen := len(rem)
			if closeOff >= 0 {
				searchLen = closeOff
			}
			if bs := bytes.IndexByte(rem[:searchLen], '\\'); bs >= 0 {
				dst = append(dst, rem[:bs+1]...)
				i += bs
				escaped = true
				continue
			}
			if closeOff >= 0 {
				dst = append(dst, rem[:closeOff+1]...)
				i += closeOff
				inString = false
				stringClose = -1
				lineHasContent = true
				continue
			}
			// Unterminated tail (caller-must-validate defensive arm): copy the rest.
			dst = append(dst, rem...)
			break
		}
		switch c {
		case ' ', '\t', '\r', '\n':
			// Insignificant whitespace: dropped (replaced by structural newlines) — except
			// after the top-level value, where encoding/json.Indent preserves the remaining
			// bytes verbatim (e.g. a file's trailing newline must survive re-indenting).
			if rootBegun && depth == 0 {
				dst = append(dst, src[i:]...)
				return dst
			}
		case '"':
			dst = append(dst, c)
			if depth == 0 {
				rootBegun = true
			}
			inString = true
			lineHasContent = true
		case '{', '[':
			if next := nextSignificant(src, i+1); next != -1 &&
				((c == '{' && src[next] == '}') || (c == '[' && src[next] == ']')) {
				// Empty container: emit inline as {} / [] like encoding/json.
				dst = append(dst, c, src[next])
				i = next
				lineHasContent = true
				if depth == 0 {
					rootBegun = true
				}
				continue
			}
			dst = append(dst, c)
			if depth == 0 {
				rootBegun = true
			}
			depth++
			// dst = appendIndentNewline(dst, prefix, indent, depth) — inlined for the
			// hot loop: the former writeNewline closure captured dst, forcing the slice
			// header to the heap and every append through that variable.
			dst = append(dst, '\n')
			dst = append(dst, prefix...)
			for d := 0; d < depth; d++ {
				dst = append(dst, indent...)
			}
			lineHasContent = false
		case '}', ']':
			depth--
			if lineHasContent {
				dst = append(dst, '\n')
				dst = append(dst, prefix...)
				for d := 0; d < depth; d++ {
					dst = append(dst, indent...)
				}
			}
			dst = append(dst, c)
			lineHasContent = true
		case ',':
			dst = append(dst, c)
			dst = append(dst, '\n')
			dst = append(dst, prefix...)
			for d := 0; d < depth; d++ {
				dst = append(dst, indent...)
			}
			lineHasContent = false
		case ':':
			dst = append(dst, c, ' ')
			lineHasContent = true
		default:
			// PERFORMANCE: bulk-copy the run of pass-through literal bytes (number and
			// keyword characters — everything the default case appends verbatim) with one
			// append memmove instead of one append per byte. The run ends at the first
			// byte with structural meaning (indentPassThroughTable is false exactly for
			// the eight bytes the switch handles); rootBegun is idempotent, so emitting it
			// once for the run matches the per-byte behavior.
			j := i + 1
			for j < len(src) && indentPassThroughTable[src[j]] {
				j++
			}
			dst = append(dst, src[i:j]...)
			if depth == 0 {
				rootBegun = true
			}
			lineHasContent = true
			i = j - 1
		}
	}
	return dst
}

// indentPassThroughTable marks the bytes appendIndentJSON copies verbatim outside strings
// (number/keyword characters): false exactly for the eight structural/whitespace bytes the
// switch handles, so a pass-through run can bulk-copy to the next handled byte.
var indentPassThroughTable = func() [256]bool {
	var t [256]bool
	for i := range t {
		t[i] = true
	}
	t[' '] = false
	t['\t'] = false
	t['\r'] = false
	t['\n'] = false
	t['"'] = false
	t['{'] = false
	t['['] = false
	t['}'] = false
	t[']'] = false
	t[','] = false
	t[':'] = false
	return t
}()

// runStringFormatOp is the shared governance/cache/syntax-gate scaffolding of Prettify and Compact
// (the ~35-line prologue was hand-copied; only the final format pass differs):
// recover net (recoverLabel),
// one governed op, prepared options, validate+key in one scan, cache lookup with type-mismatch eviction,
// the stdlib-scan fast gate with the decoder-identical error surface, then format → cache store → return.
func (p *Processor) runStringFormatOp(opTag, recoverLabel, jsonStr string, cfg []Config, format func(jsonStr string, options *Config) string) (result string, err error) {
	// SAFETY: see Get — internal panics surface as an error, not a crash.
	defer func() {
		if r := recover(); r != nil {
			result = ""
			err = recoverInternalPanic(recoverLabel, r)
		}
	}()

	// Governance: these ops read/write the result cache and the validator.
	// Standalone op (decoder-only body): no governed callee.
	if err := p.beginGovernedOp(); err != nil {
		return "", err
	}
	defer p.endGovernedOp()

	options, err := p.prepareOptions(cfg...)
	if err != nil {
		return "", err
	}
	defer releaseConfig(options)

	// Validate input and build the cache key in one step (one FNV scan
	// of the document instead of two — validation self-hash + key build).
	cacheKey, err := p.validateAndCacheKey(opTag, jsonStr, options)
	if err != nil {
		return "", err
	}

	// Check cache first
	if cached, ok := p.getCachedResult(cacheKey); ok {
		if val, typeOk := cached.(string); typeOk {
			return val, nil
		}
		// Cache type mismatch - evict corrupted entry
		p.invalidateCachedResult(cacheKey)
	}

	// Syntax-check gate (identical error surface): the allocation-free stdlib scan gates the fast
	// path; on its failure the decoder re-runs so the error — including its parse-offset detail —
	// stays byte-identical, and if the decoder accepts what the scan rejected, the format
	// outcome is kept.
	if !json.Valid(internal.StringToBytes(jsonStr)) {
		decoder := newNumberPreservingDecoder(options.PreserveNumbers)
		if _, derr := decoder.decodeToAny(jsonStr); derr != nil {
			return "", &JsonsError{
				Op:      opTag,
				Message: fmt.Sprintf("failed to parse JSON: %v", derr),
				Err:     ErrInvalidJSON,
			}
		}
	}

	result = format(jsonStr, options)

	// Cache result if enabled
	p.setCachedResult(cacheKey, result, options, 0)

	return result, nil
}

// Prettify formats a JSON string with indentation,
// defaulting to 2 spaces and configurable via Config.Indent and Config.Prefix.
// The re-indented OUTPUT is not size-checked and can exceed MaxJSONSize for inputs near the limit (same disclosure as Indent: each newline gains the indent width's bytes).
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - ErrInvalidJSON: jsonStr is not valid JSON
// - ErrSizeLimit: JSON exceeds MaxJSONSize
//
// Example:
//
//	pretty, err := processor.Prettify(`{"name":"Alice","age":30}`)
//	// pretty:
//	// {
//	// "name": "Alice",
//	// "age": 30
//	// }
func (p *Processor) Prettify(jsonStr string, cfg ...Config) (result string, err error) {
	return p.runStringFormatOp("pretty", "Prettify", jsonStr, cfg, func(s string, options *Config) string {
		// Reformat with a byte-preserving pass: only whitespace changes,
		// so key order, number literals (including >2^53 integers), and existing
		// escapes survive exactly as written.
		indent := options.Indent
		if indent == "" {
			indent = "  "
		}
		// PERFORMANCE: BytesToString zero-copy — buf is freshly built here and never
		// written again, so the full-size string clone (and its memmove) is unnecessary.
		buf := make([]byte, 0, len(s)+len(s)/4)
		return internal.BytesToString(appendIndentJSON(buf, internal.StringToBytes(s), options.Prefix, indent))
	})
}

// Compact removes insignificant whitespace from a JSON string, returning a single-line result for minimal transmission or storage size.
// This is the string-in/string-out form (json.CompactString ↔ Compact);
// see CompactBuffer for the encoding/json-compatible buffer form.
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - ErrInvalidJSON: jsonStr is not valid JSON
// - ErrSizeLimit: JSON exceeds MaxJSONSize
//
// Example:
//
//	compact, err := processor.Compact(`{
//	 "name": "Alice",
//	 "age": 30
//	}`)
//	// Output: {"name":"Alice","age":30}
func (p *Processor) Compact(jsonStr string, cfg ...Config) (result string, err error) {
	return p.runStringFormatOp("compact", "Compact", jsonStr, cfg, func(s string, _ *Config) string {
		// Elide insignificant whitespace with a byte-preserving pass: key order, number literals
		// ("1e3", "1.10", >2^53 integers), and existing escapes are kept exactly,
		// matching encoding/json.Compact.
		// PERFORMANCE: zero-copy BytesToString; compact output never exceeds the input
		// (whitespace is only dropped), so cap=len makes buffer regrowth impossible.
		return internal.BytesToString(appendCompactJSON(make([]byte, 0, len(s)), internal.StringToBytes(s)))
	})
}

// CompactBuffer appends to dst the JSON-encoded src with insignificant space characters elided.
// Compatible with encoding/json.Compact with optional Config support. This is the buffer-based counterpart to Compact,
// matching the encoding/json.Compact signature.
//
// Example:
//
//	var buf bytes.Buffer
//	err := processor.CompactBuffer(&buf, []byte(`{"name": "Alice"}`))
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - ErrInvalidJSON: src is not valid JSON
// - ErrSizeLimit: src exceeds MaxJSONSize
// - nil dst buffer: dst must be non-nil
// - any error returned while writing to dst
func (p *Processor) CompactBuffer(dst *bytes.Buffer, src []byte, cfg ...Config) error {
	// SAFETY: a nil dst would panic at WriteString in this frame (Compact's recover cannot
	// intercept it) — return the error here so json.Compact and p.CompactBuffer behave alike.
	if dst == nil {
		return newOperationError("compact_buffer", "nil dst buffer", nil)
	}
	// BytesToString aliases src READ-ONLY (Compact never mutates its input, and WriteString
	// only copies from it), saving the full string(src) copy — the remaining copies are
	// Compact's output buffer and the write into dst.
	// RETENTION DISCLOSURE (same contract as ValidBytes): on a successful validation the
	// validation cache pins the VIEW string as its exact-input collision defense, so src's
	// buffer stays aliased there until entry eviction (bounded by the cache's 32MB byte
	// budget / 8000-entry watermark) — do not reuse the buffer with different content while
	// it can be aliased.
	compacted, err := p.Compact(internal.BytesToString(src), cfg...)
	if err != nil {
		return err
	}
	_, err = dst.WriteString(compacted)
	return err
}

// CompactString removes insignificant whitespace from a JSON string, and returns the compacted result.
// It is the same-named Processor mirror of the package-level json.CompactString (json.CompactString(s, cfg) ↔ p.CompactString(s, cfg)).
//
// Errors: see Compact.
func (p *Processor) CompactString(jsonStr string, cfg ...Config) (string, error) {
	return p.Compact(jsonStr, cfg...)
}

// indentPoolCapBound bounds the intermediate workspace the indent buffer pool retains between calls: buffers grown past it (docs above ~200KB) are dropped at Put and the next call regrows fresh,
// so one huge document cannot pin its output-sized buffer in the pool. Prettify/Compact cannot share this pool —
// their buffers BECOME the result string (zero-copy BytesToString), so returning them would alias returned data.
const indentPoolCapBound = 256 * 1024

var indentBufferPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 4*1024)
		return &b
	},
}

// getIndentBuffer returns a pooled workspace with at least sizeHint capacity.
func getIndentBuffer(sizeHint int) *[]byte {
	bp := indentBufferPool.Get().(*[]byte)
	if cap(*bp) < sizeHint {
		nb := make([]byte, 0, sizeHint)
		*bp = nb
	} else {
		*bp = (*bp)[:0]
	}
	return bp
}

// putIndentBuffer returns a workspace to the pool unless it grew past the retention bound.
func putIndentBuffer(bp *[]byte) {
	if bp == nil || cap(*bp) > indentPoolCapBound {
		return
	}
	*bp = (*bp)[:0]
	indentBufferPool.Put(bp)
}

// Indent appends to dst an indented form of the JSON-encoded src. Compatible with encoding/json.Indent with optional Config support.
//
// Example:
//
//	var buf bytes.Buffer
//	err := processor.Indent(&buf, []byte(`{"name":"Alice"}`), "", " ")
//
// Errors:
//   - ErrProcessorClosed: processor has been closed
//   - ErrInvalidJSON: src is not valid JSON (the re-decode's syntax error)
//   - ErrSecurityViolation: src violates the security validation limits (dangerous patterns, container size caps,
//
// ...)
//   - ErrSizeLimit: input exceeds MaxJSONSize (the re-indented output is not size-checked and can exceed the limit for inputs near it)
//   - any error returned while writing to dst
func (p *Processor) Indent(dst *bytes.Buffer, src []byte, prefix, indent string, cfg ...Config) (err error) {
	// SAFETY: see Get — internal panics surface as an error, not a crash.
	defer func() {
		if r := recover(); r != nil {
			err = recoverInternalPanic("Indent", r)
		}
	}()

	// SECURITY: same gates as p.Unmarshal (closed check, size/depth/pattern limits),
	// then re-indent with a byte-preserving pass: values, key order, number literals, and escapes
	// are untouched — matching encoding/json.Indent.
	//
	// The syntax check is the allocation-free stdlib scan; invalid input
	// falls back to the Unmarshal call so the error surface stays identical.
	if err := p.checkClosed(); err != nil {
		return err
	}

	if len(cfg) == 0 {
		// Mirror Unmarshal's no-cfg validation (deliberately ungoverned —
		// gating the stdlib drop-in on the semaphore would
		// newly reject calls that always succeeded).
		// PERFORMANCE: byte-native validators — src is never converted for validation.
		if p.config.SkipValidation {
			if err := p.validateInputEssentialForBytes(src, nil); err != nil {
				return err
			}
		} else if err := p.validateInputBytes(src); err != nil {
			return err
		}
	} else {
		// Mirror Unmarshal's cfg path (Parse funnel): governed, options-validated.
		if err := p.beginGovernedOp(); err != nil {
			return err
		}
		// Deferred release mirrors Compact and every other governed op.
		// Defers run LIFO: options first, then the slot (Set's release order).
		defer p.endGovernedOp()
		options, err := p.prepareOptions(cfg...)
		if err != nil {
			return err
		}
		defer releaseConfig(options)
		if options.SkipValidation {
			if err := p.validateInputEssentialForBytes(src, options); err != nil {
				return err
			}
		} else if err := p.validateInputForOptionsBytes(src, options); err != nil {
			return err
		}
	}

	// Syntax gate. On failure a plain stdlib re-decode surfaces the syntax error; if the decoder
	// accepts what the strict scan rejected (permissive-decoder edge), proceed to the format pass
	// anyway. The re-decode is deliberately ungoverned and un-revalidated: validation already ran
	// above under these options, and routing through the governed Unmarshal would nest Parse's
	// slot acquire under the one this method holds — a MaxConcurrency=1 processor would
	// then report ErrConcurrencyLimit instead of ErrInvalidJSON. Both the cfg and no-cfg branches
	// produce the same wrapped error for the same failure class.
	if !json.Valid(src) {
		var data any
		if err := json.Unmarshal(src, &data); err != nil {
			return &JsonsError{Op: "indent", Message: err.Error(), Err: ErrInvalidJSON}
		}
	}

	// Same nil-dst contract as CompactBuffer: a nil dst would panic at WriteString in this
	// frame (the recover nets cannot intercept it usefully) — return the error here so
	// json.Indent and p.Indent behave alike instead of surfacing an internal-panic error.
	if dst == nil {
		return newOperationError("indent", "nil dst buffer", nil)
	}
	// PERFORMANCE: the intermediate workspace is poolable (unlike Prettify/Compact, whose
	// buffers become the result string) — it is written to dst and never escapes.
	bp := getIndentBuffer(len(src) + len(src)/4)
	defer putIndentBuffer(bp)
	_, err = dst.Write(appendIndentJSON(*bp, src, prefix, indent))
	return err
}

// HTMLEscape appends to dst the JSON-encoded src with HTML-safe escaping. Performs character-level escaping of <,
// >, &, U+2028, and U+2029 without re-encoding. Compatible with encoding/json.HTMLEscape. NIL SAFETY: a nil dst is a documented no-op —
// the void signature has no error channel for CompactBuffer's nil-dst error,
// so the library-wide nil-tolerance convention (ClearCache, iterators) applies instead of encoding/json's panic.
//
// Example:
//
//	var buf bytes.Buffer
//	processor.HTMLEscape(&buf, []byte(`{"url":"<script>alert(1)</script>"}`))
func (p *Processor) HTMLEscape(dst *bytes.Buffer, src []byte, cfg ...Config) {
	if dst == nil {
		return
	}
	_ = cfg // Config not used; character-level escaping requires no re-encoding
	// Byte path directly — HTMLEscapeTo(string(src)) would copy the whole input first.
	internal.HTMLEscapeBytesTo(dst, src)
}
