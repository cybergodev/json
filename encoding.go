package json

import (
	"bufio"
	"bytes"
	"encoding"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/cybergodev/json/internal"
)

// Token holds a value of one of these types:
//
//	Delim, for the four JSON delimiters [ ] { }
//	bool, for JSON booleans
//	float64, for JSON numbers
//	Number, for JSON numbers
//	string, for JSON string literals
//	nil, for JSON null
type Token any

// Delim is a JSON delimiter.
type Delim rune

// String returns the string representation of the delimiter.
func (d Delim) String() string {
	return string(d)
}

// Number represents a JSON number literal.
type Number string

// String returns the literal text of the number.
func (n Number) String() string { return string(n) }

// Float64 returns the number as a float64. It returns an error when the literal is not a valid number.
func (n Number) Float64() (float64, error) {
	return strconv.ParseFloat(string(n), 64)
}

// Int64 returns the number as an int64. It returns an error when the literal is not a valid integer.
func (n Number) Int64() (int64, error) {
	return strconv.ParseInt(string(n), 10, 64)
}

// MarshalJSON emits the number literal unchanged (unquoted), matching how encoding/json treats its own json.Number.
//
// Config-less paths honor the literal verbatim; the custom encoder (which has config context) still normalizes when PreserveNumbers=false —
// the same fast-vs-custom split stdlib json.Number already exhibits (json.Number("1e3") encodes as 1e3 on the fast path, 1000 via the custom encoder).
// An invalid literal is rejected with an error rather than written verbatim.
func (n Number) MarshalJSON() ([]byte, error) {
	if !internal.IsValidJSONNumber(string(n)) {
		// Echo cap: a PreserveNumbers literal can be arbitrarily long; only a preview
		// belongs in the error text (see errTokenEchoMaxLen).
		return nil, fmt.Errorf("json: invalid number literal %q", truncateString(string(n), errTokenEchoMaxLen))
	}
	return []byte(n), nil
}

// UnmarshalJSON stores the raw number literal,
// matching encoding/json's special-casing of its own json.Number: decoding `42` into a *Number succeeds without any UseNumber-style setup,
// so the standard `var n json.Number; dec.Decode(&n)` pattern works unchanged. JSON null is a no-op (zero Number),
// per the Unmarshaler contract. An invalid literal returns an error.
func (n *Number) UnmarshalJSON(b []byte) error {
	s := string(b)
	if s == "null" {
		*n = ""
		return nil
	}
	if !internal.IsValidJSONNumber(s) {
		return fmt.Errorf("json: cannot unmarshal %s into Go value of type json.Number", jsonKindOfLiteral(b))
	}
	*n = Number(s)
	return nil
}

// init registers Number with the fast encoder's raw-literal path (see internal.RegisterRawNumberType). Without it,
// every Number leaf inside a PreserveNumbers tree detoured through encodeSlow on the mutation re-encode (Set/SetMultiple/Delete/ForeachReturn) —
// stdlib reflection marshaling at ~2µs + 30 allocations per leaf. Runs before any user call into the package,
// so the registration always precedes the first encode.
func init() {
	internal.RegisterRawNumberType(reflect.TypeFor[Number](), func(v any) string {
		return string(v.(Number))
	})
}

// jsonKindOfLiteral names the JSON kind of a raw literal for error messages, mirroring encoding/json's UnmarshalTypeError wording.
func jsonKindOfLiteral(b []byte) string {
	if len(b) == 0 {
		return "value"
	}
	switch b[0] {
	case '"':
		return "string"
	case '{':
		return "object"
	case '[':
		return "array"
	case 't', 'f':
		return "bool"
	case 'n':
		return "null"
	default:
		return "number"
	}
}

// isSpace reports whether the character is a JSON whitespace character.
func isSpace(c byte) bool {
	return internal.IsSpace(c)
}

// isDigit reports whether the character is a digit.
func isDigit(c byte) bool {
	return internal.IsDigit(c)
}

func getEncoderBuffer() *bytes.Buffer {
	return internal.GetEncoderBuffer()
}

func putEncoderBuffer(buf *bytes.Buffer) {
	internal.PutEncoderBuffer(buf)
}

// Encoder writes JSON values to an output stream. Equivalent to encoding/json.Encoder,
// with an added output size cap (ErrSizeLimit) governed by MaxJSONSize.
type Encoder struct {
	w          io.Writer
	escapeHTML bool
	indent     string
	prefix     string
	// indentDisabled records an explicit SetIndent("", "") —
	// the initial state and the disabled state are indistinguishable on enc.indent/prefix alone,
	// and without the flag a Pretty=true inherited from the constructor cfg or the processor's baked config would silently keep indenting (the documented "SetIndent(\"\",
	// \"\") disables indentation" contract).
	indentDisabled bool
	// maxJSONSize/maxDepth are the encoding limits resolved at construction: from the constructor cfg when supplied —
	// clamped exactly like Config.Validate — else the defaults the shared processor uses (DefaultMaxJSONSize / DefaultMaxDepth).
	maxJSONSize int64
	maxDepth    int
	// cfg is the constructor cfg when supplied (nil for the no-cfg form). The slow path applies it wholesale —
	// the same replace semantics as a per-call cfg — so its encoding options (FloatPrecision, CustomEscapes,
	// ...) take effect, not just the limits.
	cfg *Config
}

// NewEncoder returns a new encoder that writes to w. Equivalent to encoding/json.NewEncoder.
//
// The optional cfg parameter allows customization of encoding behavior. If no configuration is provided, default settings are used.
//
// Example:
//
//	// Default encoder
//	enc := json.NewEncoder(writer)
//
//	// With configuration
//	cfg := json.DefaultConfig()
//	cfg.Pretty = true
//	enc = json.NewEncoder(writer, cfg)
func NewEncoder(w io.Writer, cfg ...Config) *Encoder {
	enc := &Encoder{
		w:           w,
		escapeHTML:  true, // Default behavior matches encoding/json
		maxJSONSize: int64(DefaultMaxJSONSize),
		maxDepth:    DefaultMaxDepth,
	}

	// Apply configuration if provided
	if len(cfg) > 0 {
		// Validate a COPY: Config.Validate is the single normalization
		// authority (the same clamps the processor path applies), and holding
		// our own snapshot avoids aliasing the caller's variadic slice.
		// Warnings are informational (clamp-and-warn) and discarded here.
		validated := cfg[0]
		_ = validated.Validate()
		enc.cfg = &validated
		enc.escapeHTML = validated.EscapeHTML
		if validated.Pretty {
			enc.prefix = validated.Prefix
			enc.indent = validated.Indent
			if enc.indent == "" {
				enc.indent = "  " // Default indent
			}
		}
		enc.maxJSONSize = int64(validated.MaxJSONSize)
		// MaxDepth 0 stays 0 here: it is resolved to the package encoding cap at the use sites
		// (effectiveEncodeDepth — encodeFastDepthOK pre-walks typed roots at the cap even for 0),
		// mirroring the full-path funnels.
		enc.maxDepth = validated.MaxDepth
	}

	return enc
}

// encodeFastDepthOK reports whether the Encoder.Encode fast path may encode v within the effective MaxDepth baseline (constructor cfg wins; otherwise the current global processor's baked config).
// Typed (non-JSON-native) roots are pre-walked here so the rejection surfaces the full
// path's ErrDepthLimit taxonomy (the fast encoder's encodeSlow pre-walk bounds typed values
// one layer down, inside JSON-native roots, with the remaining native-depth budget).
// Non-positive baselines resolve to the package cap (effectiveEncodeDepth) so a typed root cannot bypass the pre-walk.
// Mirrors fastEncodeSimpleToBytes' typed-root gate.
func encodeFastDepthOK(processor *Processor, enc *Encoder, v any) bool {
	maxDepth := enc.maxDepth
	if enc.cfg == nil {
		maxDepth = processor.config.MaxDepth
	}
	maxDepth = effectiveEncodeDepth(maxDepth)
	if isJSONNativeValue(v) {
		return true
	}
	return processor.validateDepth(v, maxDepth, 0) == nil
}

// Encode writes the JSON encoding of v to the stream, followed by a newline character.
//
// See the documentation for Marshal for details about the conversion of Go values to JSON.
//
// Errors:
// - UnsupportedTypeError: v contains a value of an unsupported type
// - UnsupportedValueError: v contains a value that cannot be represented in JSON
// - MarshalerError: a MarshalJSON/MarshalText method returned an error
// - ErrSizeLimit: the encoded output exceeds MaxJSONSize
// - any error returned while writing to the underlying stream
func (enc *Encoder) Encode(v any) (err error) {
	// SAFETY: an unexpected panic in the fast encoder or escape internals
	// surfaces as an error, never as a process crash.
	defer func() {
		if r := recover(); r != nil {
			err = recoverInternalPanic("Encoder.Encode", r)
		}
	}()

	// Reuse the shared package-level newline slice instead of allocating
	// []byte{'\n'} on every Encode call (it is passed to io.Writer.Write).
	newline := jsonNewline
	// Get the current processor on each Encode call to avoid stale references
	// after SetGlobalProcessor or ShutdownGlobalProcessor.
	processor := getDefaultProcessor()
	if processor == nil {
		return errInternalError
	}

	// PERFORMANCE: Fast path for simple types with no custom encoding Avoids Config creation
	// and Encode overhead for common cases. The fast encoder honors NONE of the processor's
	// encoding options (FloatPrecision, CustomEscapes, EscapeUnicode, ...), so it may only run
	// when the processor's config leaves every such option at its default — otherwise
	// a FloatPrecision=2 processor would emit full precision for simple values and rounded values
	// for complex ones.
	if enc.indent == "" && enc.prefix == "" &&
		encodingFastPathEligible(&processor.config) &&
		(enc.cfg == nil || encodingFastPathEligible(enc.cfg)) && // Constructor cfg's encoding options must disqualify the fast path too
		// SetEscapeHTML(false) must disqualify the fast path for non-JSON-native values:
		// their encoding routes through the fast encoder's stdlib fallback, which ALWAYS
		// HTML-escapes — the option's effect would depend on the Go type (structs escaped, maps
		// not). JSON-native values never hit that fallback and the fast encoder itself does not
		// escape, so they stay eligible.
		(enc.escapeHTML || isJSONNativeValue(v)) &&
		// Last (short-circuited): typed roots must pass the depth pre-walk — the fast
		// encoder's stdlib fallback for them has no depth cap of its own. A failure
		// disqualifies the fast path; the full path below re-runs validateDepth and
		// surfaces the proper ErrDepthLimit.
		encodeFastDepthOK(processor, enc, v) {
		// With no constructor cfg the limit baseline follows the CURRENT global processor's baked
		// config (resolved per call — SetGlobalProcessor can swap processors between Encode
		// calls), not the package defaults. A constructor cfg still wins — its clamped
		// enc.maxJSONSize/enc.maxDepth are used as-is.
		fastMaxSize, fastMaxDepth := enc.maxJSONSize, enc.maxDepth
		if enc.cfg == nil {
			fastMaxSize = processor.config.MaxJSONSize
			if fastMaxSize <= 0 {
				fastMaxSize = int64(DefaultMaxJSONSize)
			}
			fastMaxDepth = processor.config.MaxDepth
		}
		// Try fast encoder directly
		encoder := internal.GetEncoder()
		if fastMaxDepth > 0 {
			encoder.SetMaxEncodeDepth(fastMaxDepth)
		}
		// Fused HTML escape — see fastEncodeSimpleToBytes. SetEscapeHTML(false) reaches this fast
		// path only for JSON-native values (gate above) and must stay raw,
		// so the flag tracks enc.escapeHTML.
		if enc.escapeHTML {
			encoder.SetHTMLEscape(true)
		}
		err := encoder.EncodeValue(v)
		// SetEscapeHTML(false) with a TYPED leaf inside a JSON-native root: the eligibility
		// gate above checks only the root, but the leaf routes through the fast encoder's
		// stdlib fallback, which always HTML-escapes — writing the fast output would mix raw
		// native segments with escaped typed segments in one document. Discard it and take
		// the full path below, which applies EscapeHTML=false uniformly. (escapeHTML-on
		// sessions ignore the flag — stdlib's escaping matches the fused mode there.)
		mixedEscapeOutput := err == nil && !enc.escapeHTML && encoder.SlowPathUsed()
		if err == nil && !mixedEscapeOutput {
			data := encoder.Bytes()
			// Rare fixup: a json.RawMessage carried raw HTML bytes — fused
			// string escaping cannot cover it, so post-pass the whole output.
			escaped := data
			didEscape := false
			if enc.escapeHTML && encoder.HTMLFixupNeeded() {
				escaped = internal.HTMLEscapeBytes(data)
				didEscape = true
			}
			// SECURITY: Check output size against configured limit — on the ESCAPED bytes
			// when escaping applies (it inflates output up to 6x, '<' becomes "<"); checking
			// pre-escape bytes let a just-under-limit payload of escapable characters
			// exceed the cap.
			if int64(len(escaped)) > fastMaxSize {
				if didEscape {
					internal.PutHTMLEscapeBytes(escaped)
				}
				internal.PutEncoder(encoder)
				// Report the limit ACTUALLY enforced (the resolved baseline —
				// constructor cfg or the current processor's baked config), not
				// a shared default — they diverge when a tighter limit is live.
				// Op matches the full path's encodeSizeLimitError: one public entry
				// (Encoder.Encode) must not label the same violation "encode" or
				// "encode_with_config" depending on which route hit the cap.
				return newSizeLimitError("encode_with_config", int64(len(escaped)), fastMaxSize)
			}
			if didEscape {
				_, err = enc.w.Write(escaped)
				internal.PutHTMLEscapeBytes(escaped)
			} else {
				_, err = enc.w.Write(data)
			}
			if err == nil {
				_, err = enc.w.Write(newline)
			}
			internal.PutEncoder(encoder)
			return err
		}
		// Fast path failed (or produced a mixed-escape document under
		// SetEscapeHTML(false)), fall through to full encoding
		internal.PutEncoder(encoder)
	}

	// Full encoding path for complex cases with indentation or config Use processor's config
	// as base to inherit settings like PreserveNumbers, FloatPrecision, etc. Only override
	// EscapeHTML when Encoder was explicitly set to false via SetEscapeHTML(false).
	// When the constructor received a cfg it REPLACES the base wholesale — the same replace
	// semantics as a per-call cfg — so the constructor cfg's limits and encoding options
	// actually take effect.
	config := processor.GetConfig()
	if enc.cfg != nil {
		config = *enc.cfg
	}
	if !enc.escapeHTML {
		config.EscapeHTML = false
	}

	if enc.indentDisabled {
		// SetIndent("", "") disables indentation (stdlib parity) — it must also override a
		// Pretty=true inherited from the constructor cfg or the processor's baked config,
		// or the documented contract silently fails.
		config.Pretty = false
	} else if enc.indent != "" || enc.prefix != "" {
		config.Pretty = true
		config.Indent = enc.indent
		config.Prefix = enc.prefix
	}

	// Encode the value using internal method that accepts pre-built config
	jsonStr, err := processor.Encode(v, config)
	if err != nil {
		return err
	}

	// Write to the output stream with a newline
	if _, err := enc.w.Write(internal.StringToBytes(jsonStr)); err != nil {
		return err
	}
	_, err = enc.w.Write(newline)
	return err
}

// SetEscapeHTML specifies whether HTML characters should be escaped inside JSON quoted strings.
// The default behavior is to escape &, <, and > to \u0026, \u003c, and \u003e,
// to avoid certain safety problems that can arise when embedding JSON in HTML.
//
// In non-HTML settings where the escaping interferes with the readability of the output,
// SetEscapeHTML(false) disables this behavior.
func (enc *Encoder) SetEscapeHTML(on bool) {
	enc.escapeHTML = on
}

// SetIndent instructs the encoder to format each subsequent encoded value,
// as if indented by the package-level function Indent(dst, src, prefix, indent). Calling SetIndent("",
// "") disables indentation —
// including indentation inherited from a constructor cfg or the processor's baked config with Pretty=true (an explicit flag tracks the disabled state,
// since it is indistinguishable from the initial state on enc.indent/prefix alone).
func (enc *Encoder) SetIndent(prefix, indent string) {
	enc.prefix = prefix
	enc.indent = indent
	enc.indentDisabled = prefix == "" && indent == ""
}

// Decoder reads and decodes JSON values from an input stream,
// mirroring encoding/json.Decoder's constructor/Decode/More/Token surface. Token()
// validates separator placement like stdlib:
// a misplaced ':' or ',' (e.g. "[1,,2]", "[1:]", "{,}")
// or a value without a separating comma returns a SyntaxError instead of streaming through.
// The documented leniencies are preserved:
// closing delimiters are still reported at any position where stdlib would return a SyntaxError (no container/nesting validation of closers),
// and any literal is accepted in object-key position.
// Token-level nesting is capped at maxNestingDepth.
// A literal truncated by EOF reports io.ErrUnexpectedEOF like the Decode path.
// Offsets and Decode error forms match.
type Decoder struct {
	r                     io.Reader
	buf                   *bufio.Reader
	useNumber             bool
	disallowUnknownFields bool
	offset                int64 // total bytes read from input
	maxNestingDepth       int   // maximum allowed nesting depth for containers
	maxBytes              int64 // per-value byte cap; never zero in practice — NewDecoder defaults it to DefaultMaxJSONSize and the cfg override applies only above zero
	// tokGate carries Token()'s separator-legality state (see tokenGate). Zero value is the
	// valid empty state: no open containers, any top-level value legal.
	tokGate tokenGate
}

// erroringReader is NewDecoder's nil-stream stand-in: every Read surfaces the documented
// "reader cannot be nil" JsonsError instead of a bufio nil-interface panic. Decoder.More
// and Decoder.Buffered are field-level peek methods with no recover net, so a nil reader
// reaching bufio would escape to the caller as a runtime panic. Decode/Token keep their own
// nets; this stand-in gives every method the same clean error surface. Mirrors
// sizeLimitedReader's nil guard (iterator_stream.go).
type erroringReader struct {
	op string
}

func (r erroringReader) Read(p []byte) (int, error) {
	return 0, &JsonsError{Op: r.op, Message: "reader cannot be nil", Err: errOperationFailed}
}

// NewDecoder returns a new decoder that reads from r. Equivalent to encoding/json.NewDecoder.
//
// The optional cfg parameter allows customization of decoding behavior. If no configuration is provided, default settings are used.
//
// Example:
//
//	// Default decoder
//	dec := json.NewDecoder(reader)
//
//	// With custom configuration
//	cfg := json.DefaultConfig()
//	cfg.DisallowUnknown = true
//	dec = json.NewDecoder(reader, cfg)
func NewDecoder(r io.Reader, cfg ...Config) *Decoder {
	// Nil-stream normalization (SEC-003): the un-netted More/Buffered peeks would panic
	// inside bufio on a nil interface; swap in an erroring reader so every Decoder method
	// degrades to the documented error instead.
	if r == nil {
		r = erroringReader{op: "decoder"}
	}
	maxDepth := DefaultMaxNestingDepth
	dec := &Decoder{
		r:               r,
		buf:             bufio.NewReader(r),
		maxNestingDepth: maxDepth,
		// Default the per-value byte cap to DefaultMaxJSONSize so the incremental checks
		// in readStringValue/readContainerValue bound buffering. Without it a hostile stream
		// grows the buffer without limit before the post-read size validation ever runs.
		maxBytes: DefaultMaxJSONSize,
	}
	// Apply config if provided — through Config.Validate, the single normalization authority
	// (parity with NewEncoder): reading the raw values let MaxNestingDepthSecurity/MaxJSONSize
	// bypass the clamps that bound the decoder's nesting-depth defense and size gates.
	// Warnings are informational (clamp-and-warn) and discarded here.
	if len(cfg) > 0 {
		validated := cfg[0]
		_ = validated.Validate()
		dec.disallowUnknownFields = validated.DisallowUnknown
		if validated.MaxNestingDepthSecurity > 0 {
			dec.maxNestingDepth = validated.MaxNestingDepthSecurity
		}
		if validated.MaxJSONSize > 0 {
			dec.maxBytes = validated.MaxJSONSize
		}
	}
	return dec
}

// Decode reads the next JSON-encoded value from its input and stores it in v.
//
// Errors:
// - InvalidUnmarshalError: v is nil or not a non-nil pointer
// - ErrInvalidJSON: the input is not valid JSON
// - UnmarshalTypeError: a JSON value does not match the target Go type
// - ErrProcessorClosed: the default processor has been closed
// - io.EOF: when there are no more values at the end of the stream
// - any error returned while reading the stream, or if a single value exceeds the configured MaxJSONSize or nesting-depth limit
func (dec *Decoder) Decode(v any) (err error) {
	// SAFETY: an unexpected panic in the hand-rolled token/UTF-16 parsing
	// internals surfaces as an error, never as a process crash.
	defer func() {
		if r := recover(); r != nil {
			err = recoverInternalPanic("Decoder.Decode", r)
		}
	}()

	// Get the current processor on each Decode call to avoid stale references.
	processor := getDefaultProcessor()
	if processor == nil {
		return errInternalError
	}

	if v == nil {
		return &InvalidUnmarshalError{Type: nil}
	}

	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return &InvalidUnmarshalError{Type: reflect.TypeOf(v)}
	}

	// Read the next JSON value from the stream. Decode re-anchors the separator gate:
	// a Token() sequence left it mid-container, and without the reset the next Token()
	// call after this Decode would grade its input against that stale stack.
	dec.tokGate = tokenGate{}
	data, err := dec.readValue()
	if err != nil {
		return err
	}

	// SECURITY: the UseNumber branches below decode through the number-preserving decoder or
	// raw stdlib decoders, bypassing Processor.Unmarshal's validate funnel — without this gate
	// the SAME payload is rejected without UseNumber (dangerous patterns, invalid UTF-8) but
	// accepted with it, contradicting the package's default-validation contract (doc.go).
	// Gate exactly like Unmarshal's no-cfg branch: full validation, or essential size/depth
	// checks only when the processor's baked config opts out.
	if dec.useNumber {
		// Byte-native validation — see Processor.Unmarshal's no-cfg branch: the document is
		// never converted for validation (zero-allocation cache hits; essential floor runs
		// on the length before any copy).
		if processor.config.SkipValidation {
			if err := processor.validateInputEssentialForBytes(data, nil); err != nil {
				return err
			}
		} else if err := processor.validateInputBytes(data); err != nil {
			return err
		}
	}

	// Handle UseNumber directly for compatibility
	if dec.useNumber {
		rv = rv.Elem()
		switch rv.Kind() {
		case reflect.Interface, reflect.Map, reflect.Slice:
			// For interface{}, map[string]any, and []any targets,
			// use NumberPreservingDecoder to convert json.Number → Number.
			decoder := newNumberPreservingDecoder(true)
			// PERFORMANCE: decodeToAnyBytes — the decoder reads the bytes directly;
			// the string(data) conversion it replaced copied the whole value.
			result, err := decoder.decodeToAnyBytes(data)
			if err != nil {
				return err
			}
			// "null" decodes to a nil any; reflect.ValueOf(nil) is the zero
			// Value and Value.Set would panic, so store the target's zero.
			if result == nil {
				rv.Set(reflect.Zero(rv.Type()))
				return nil
			}
			// Only fast-path the assignment when the decoded value actually
			// fits the target. A JSON number decoded into map[string]any must
			// fall through to the stdlib path below, which reports a proper
			// *UnmarshalTypeError instead of panicking in Value.Set.
			//
			// Map targets MERGE (stdlib Decode parity): a wholesale Set replaced the caller's
			// accumulator — decoding {"amt":5} into a map pre-seeded with "seq" silently
			// dropped "seq", and decoding {} wiped it entirely (data loss for
			// incremental-decode workloads). Slice targets need no merge: stdlib truncates or
			// extends a slice to exactly the decoded array, which IS a replace (verified
			// against encoding/json). Merging is gated to map[string]any targets — the shape
			// this fast path serves; other element types keep the original flow.
			if rv.Kind() == reflect.Map {
				if m, ok := result.(map[string]any); ok && rv.Type().Elem().Kind() == reflect.Interface {
					mergeUseNumberMap(rv, m)
					return nil
				}
			}
			if rv.Kind() == reflect.Interface || reflect.TypeOf(result).AssignableTo(rv.Type()) {
				rv.Set(reflect.ValueOf(result))
				return nil
			}
			inner := json.NewDecoder(bytes.NewReader(data))
			inner.UseNumber()
			if dec.disallowUnknownFields {
				inner.DisallowUnknownFields()
			}
			// v may implement UnmarshalJSON (see decodeStdSafe)
			return decodeStdSafe(inner, v)
		default:
			// For concrete struct types, decode directly using UseNumber
			// to avoid the intermediate any → marshal/unmarshal round-trip.
			inner := json.NewDecoder(bytes.NewReader(data))
			inner.UseNumber()
			if dec.disallowUnknownFields {
				inner.DisallowUnknownFields()
			}
			// v may implement UnmarshalJSON (see decodeStdSafe)
			return decodeStdSafe(inner, v)
		}
	}

	// Use the processor's Unmarshal method for normal cases
	if dec.disallowUnknownFields {
		// Seed from the processor's baked config — NOT a bare DefaultConfig: a bare default
		// would replace the processor's limits (MaxJSONSize, MaxDepth, …) for this call, so
		// the same decoder would flip its effective size/depth verdict based on an unrelated
		// DisallowUnknownFields() toggle. Only the intended option changes.
		cfg := processor.GetConfig()
		cfg.DisallowUnknown = true
		return processor.Unmarshal(data, v, cfg)
	}
	return processor.Unmarshal(data, v)
}

// mergeUseNumberMap merges the freshly decoded object into the target map with stdlib Decode semantics (verified against encoding/json): input keys overwrite,
// pre-existing keys survive ({} keeps them). A nil target is replaced (stdlib allocates for a nil map).
// Both maps are map[string]any carrying Number values — the number-preserving decoder's output shape —
// so no per-value conversion happens here.
func mergeUseNumberMap(dst reflect.Value, decoded map[string]any) {
	if dst.IsNil() {
		dst.Set(reflect.ValueOf(decoded))
		return
	}
	zeroVal := reflect.Zero(dst.Type().Elem())
	for k, val := range decoded {
		rv := reflect.ValueOf(val)
		if !rv.IsValid() {
			rv = zeroVal // JSON null stores a typed nil, not a key deletion
		}
		dst.SetMapIndex(reflect.ValueOf(k), rv)
	}
}

// UseNumber causes the Decoder to unmarshal a number into an interface{} as a Number, instead of as a float64.
func (dec *Decoder) UseNumber() {
	dec.useNumber = true
}

// DisallowUnknownFields causes the Decoder to return an error when the destination is a struct,
// and the input contains object keys which do not match any non-ignored, exported fields in the destination.
func (dec *Decoder) DisallowUnknownFields() {
	dec.disallowUnknownFields = true
}

// Buffered returns a reader of the data remaining in the Decoder's buffer. The reader is valid until the next call to Decode.
// The returned reader is a SNAPSHOT — consuming it never disturbs the decoder's buffer state,
// matching encoding/json.Decoder.Buffered (a live reader would let a caller of Buffered steal the bytes a later Decode still needs).
func (dec *Decoder) Buffered() io.Reader {
	b, _ := dec.buf.Peek(dec.buf.Buffered())
	return bytes.NewReader(append([]byte(nil), b...))
}

// InputOffset returns the input stream byte offset of the current decoder position.
// The offset gives the location of the end of the most recently returned token, and the beginning of the next token.
func (dec *Decoder) InputOffset() int64 {
	return dec.offset
}

// More reports whether there is another element in the current array or object being parsed.
func (dec *Decoder) More() bool {
	// Peek at the next byte to see if there's more data
	b, err := dec.buf.Peek(1)
	if err != nil {
		return false
	}

	// Skip whitespace
	for len(b) > 0 && isSpace(b[0]) {
		if _, err := dec.buf.ReadByte(); err != nil {
			return false
		}
		// Consume bookkeeping: every other read path advances dec.offset per byte; skipping it
		// here under-reports InputOffset and skews later SyntaxError offsets by the number
		// of bytes More() swallows.
		dec.offset++
		b, err = dec.buf.Peek(1)
		if err != nil {
			return false
		}
	}

	if len(b) == 0 {
		return false
	}

	// Check if we're at the end of an array or object
	return b[0] != ']' && b[0] != '}'
}

// Token returns the next JSON token in the input stream. At the end of the input stream, Token returns nil,
// io.EOF. Malformed input returns stdlib-shaped errors: a *SyntaxError on misplaced separators,
// io.ErrUnexpectedEOF for a literal truncated by EOF.
func (dec *Decoder) Token() (tok Token, err error) {
	// SAFETY: see Decode — the hand-rolled token parsing internals surface
	// panics as errors, never as a process crash.
	defer func() {
		if r := recover(); r != nil {
			tok = nil
			err = recoverInternalPanic("Decoder.Token", r)
		}
	}()

	// Skip whitespace; ':' and ',' go through the separator gate (tokenGate) — only legal
	// placements are consumed, everything else is a SyntaxError like stdlib's scanner.
	for {
		b, err := dec.buf.ReadByte()
		if err != nil {
			return nil, err
		}
		dec.offset++

		if isSpace(b) {
			continue
		}
		if b == ':' || b == ',' {
			if err := dec.tokGate.separator(b, dec.offset-1); err != nil {
				return nil, err
			}
			continue
		}
		tok, err := dec.parseToken(b)
		if err != nil {
			return nil, err
		}
		if err := dec.tokGate.token(tok, b, dec.offset-1, dec.maxNestingDepth); err != nil {
			return nil, err
		}
		return tok, nil
	}
}

// tokenGate tracks the minimal separator-legality state behind Decoder.Token. Previously ':' and ','
// were skipped blindly, so streams stdlib rejects — "[1,,2]", "[1:]", "{,}", a second value without a separating comma —
// streamed through with nil errors, beyond the documented leniencies.
// The gate preserves exactly the documented ones: closing delimiters are reported at any position (the stack pops only on a match),
// and any literal is accepted in object-key position.
// Everything else moves to stdlib's verdict class: misplaced separators and value-after-value (missing comma) return a *SyntaxError at the offending byte.
type tokenGate struct {
	stack       []byte // open containers, innermost last
	expectValue bool   // next token must start a value (after '[', ':' or ',')
	expectColon bool   // next byte must be ':' (object key just consumed)
	awaitKey    bool   // the next value-position token is an object key (after '{' or object ',')
}

// gateSyntaxError builds the misplaced-input *SyntaxError at byte offset off.
func gateSyntaxError(off int64, format string, args ...any) error {
	return &SyntaxError{msg: fmt.Sprintf(format, args...), Offset: off}
}

// afterContext names the grammar position a violation occurred in, stdlib style.
func (g *tokenGate) afterContext() string {
	if len(g.stack) == 0 {
		return "after top-level value"
	}
	if g.stack[len(g.stack)-1] == '[' {
		return "after array element"
	}
	return "after object key:value pair"
}

// separator consumes a ':' or ',' byte at off when the container grammar allows it.
func (g *tokenGate) separator(b byte, off int64) error {
	if b == ':' {
		if !g.expectColon {
			return gateSyntaxError(off, "invalid character ':' %s", g.afterContext())
		}
		g.expectColon = false
		g.expectValue = true
		return nil
	}
	// ','
	switch {
	case g.expectValue:
		if len(g.stack) > 0 && g.stack[len(g.stack)-1] == '{' && g.awaitKey {
			return gateSyntaxError(off, "invalid character ',' looking for beginning of object key string")
		}
		return gateSyntaxError(off, "invalid character ',' looking for beginning of value")
	case g.expectColon:
		return gateSyntaxError(off, "invalid character ',' after object key")
	case len(g.stack) == 0:
		return gateSyntaxError(off, "invalid character ',' after top-level value")
	}
	g.expectValue = true
	if g.stack[len(g.stack)-1] == '{' {
		g.awaitKey = true
	}
	return nil
}

// token admits a just-parsed tok (started by byte b at off) when the grammar allows it. maxDepth caps token-level nesting;
// <= 0 means unlimited (never produced by NewDecoder).
func (g *tokenGate) token(tok Token, b byte, off int64, maxDepth int) error {
	if c, isDelim := tok.(Delim); isDelim {
		switch c {
		case '[', '{':
			if !g.expectValue && len(g.stack) > 0 && !g.awaitKey {
				return gateSyntaxError(off, "invalid character '%c' %s", b, g.afterContext())
			}
			if maxDepth > 0 && len(g.stack) >= maxDepth {
				return gateSyntaxError(off, "exceeded max nesting depth (%d) at token '%c'", maxDepth, b)
			}
			g.stack = append(g.stack, byte(c))
			g.expectValue = true
			g.expectColon = false
			g.awaitKey = c == '{'
			return nil
		default: // ']' '}': documented leniency — reported at any position; pop only on a match
			open := byte('{')
			if c == ']' {
				open = '['
			}
			if n := len(g.stack); n > 0 && g.stack[n-1] == open {
				g.stack = g.stack[:n-1]
			}
			g.expectValue, g.expectColon, g.awaitKey = false, false, false
			return nil
		}
	}
	// Literal (string, number, bool, null).
	if g.awaitKey { // any literal accepted as object key (documented leniency)
		g.awaitKey = false
		g.expectColon = true
		g.expectValue = false
		return nil
	}
	if g.expectColon {
		return gateSyntaxError(off, "invalid character '%c' after object key", b)
	}
	if len(g.stack) > 0 && !g.expectValue {
		return gateSyntaxError(off, "invalid character '%c' %s", b, g.afterContext())
	}
	g.expectValue = false
	return nil
}

// readValue reads a complete JSON value from the input stream. It handles objects, arrays, strings, numbers, booleans, and null.
func (dec *Decoder) readValue() ([]byte, error) {
	buf := getEncoderBuffer()
	defer putEncoderBuffer(buf)

	// Step 1: Find the first non-whitespace character to determine value type
	var firstChar byte
	for {
		b, err := dec.buf.ReadByte()
		if err != nil {
			return nil, err
		}
		dec.offset++

		if !isSpace(b) {
			firstChar = b
			buf.WriteByte(b)
			break
		}
	}

	// Step 2: Handle based on value type
	switch firstChar {
	case '"':
		// String value - read until closing quote
		return dec.readStringValue(buf)
	case '{', '[':
		// Object or array - track depth to find matching close
		return dec.readContainerValue(buf, firstChar)
	default:
		// Primitive value (number, boolean, null) - read until delimiter
		return dec.readPrimitiveValue(buf)
	}
}

// readStringValue reads a complete JSON string value
func (dec *Decoder) readStringValue(buf *bytes.Buffer) ([]byte, error) {
	escaped := false

	for {
		b, err := dec.buf.ReadByte()
		if err != nil {
			if err == io.EOF {
				// The opening quote was already consumed (readValue step 1), so EOF here means
				// the string is truncated mid-value — NOT a clean end-of-stream. Returning bare
				// io.EOF would be indistinguishable from "no more values" and make streaming
				// callers silently drop the final value; stdlib returns io.ErrUnexpectedEOF here.
				return nil, fmt.Errorf("unexpected EOF in JSON string: %w", io.ErrUnexpectedEOF)
			}
			return nil, err
		}
		dec.offset++
		buf.WriteByte(b)
		// Enforce the stream size limit on every byte so an unterminated string
		// cannot grow the buffer without bound (mirrors readContainerValue).
		if dec.maxBytes > 0 && int64(buf.Len()) > dec.maxBytes {
			return nil, fmt.Errorf("streaming value size %d exceeds maximum allowed %d bytes: %w", buf.Len(), dec.maxBytes, ErrSizeLimit)
		}

		if escaped {
			escaped = false
			continue
		}

		switch b {
		case '\\':
			escaped = true
		case '"':
			// String complete
			result := make([]byte, buf.Len())
			copy(result, buf.Bytes())
			return result, nil
		}
	}
}

// closeDelimiter returns the closing delimiter matching an opening one.
func closeDelimiter(open byte) byte {
	if open == '[' {
		return ']'
	}
	return '}'
}

// readContainerValue reads a complete JSON object or array.
// openChar is the opening delimiter ('{' or '[') used to validate matching close delimiters. Enforces maxNestingDepth to prevent stack exhaustion from deeply nested input.
func (dec *Decoder) readContainerValue(buf *bytes.Buffer, openChar byte) ([]byte, error) {
	maxDepth := dec.maxNestingDepth
	if maxDepth <= 0 {
		maxDepth = DefaultMaxNestingDepth
	}
	inString := false
	escaped := false

	// closers holds the expected closing delimiter for each open container, innermost last.
	// Matching must be per level: deriving a single expectedClose from the root openChar rejects
	// valid mixed nesting such as {"a":[1]}. len(closers) doubles as the current nesting depth.
	closers := make([]byte, 0, 16)
	closers = append(closers, closeDelimiter(openChar))

	for {
		b, err := dec.buf.ReadByte()
		if err != nil {
			if err == io.EOF && buf.Len() > 0 {
				// Wrap with %w so errors.Is(err, io.ErrUnexpectedEOF) matches,
				// consistent with readStringValue's truncation error.
				return nil, fmt.Errorf("unexpected EOF in JSON container: %w", io.ErrUnexpectedEOF)
			}
			return nil, err
		}
		dec.offset++
		buf.WriteByte(b)
		if dec.maxBytes > 0 && int64(buf.Len()) > dec.maxBytes {
			return nil, fmt.Errorf("streaming value size %d exceeds maximum allowed %d bytes: %w", buf.Len(), dec.maxBytes, ErrSizeLimit)
		}

		if escaped {
			escaped = false
			continue
		}

		if inString {
			switch b {
			case '\\':
				escaped = true
			case '"':
				inString = false
			}
			continue
		}

		switch b {
		case '"':
			inString = true
		case '{', '[':
			closers = append(closers, closeDelimiter(b))
			if len(closers) > maxDepth {
				return nil, fmt.Errorf("JSON nesting depth %d exceeds maximum allowed depth %d: %w", len(closers), maxDepth, ErrDepthLimit)
			}
		case '}', ']':
			expected := byte('}')
			if len(closers) > 0 {
				expected = closers[len(closers)-1]
			}
			if b != expected {
				return nil, fmt.Errorf("mismatched JSON delimiters: expected '%c' but got '%c'", expected, b)
			}
			closers = closers[:len(closers)-1]
			if len(closers) == 0 {
				result := make([]byte, buf.Len())
				copy(result, buf.Bytes())
				return result, nil
			}
		}
	}
}

// readPrimitiveValue reads a JSON primitive (number, boolean, null)
func (dec *Decoder) readPrimitiveValue(buf *bytes.Buffer) ([]byte, error) {
	eofEnded := false
	for {
		b, err := dec.buf.ReadByte()
		if err != nil {
			if err == io.EOF {
				eofEnded = true
				break
			}
			return nil, err
		}
		dec.offset++

		// Check for value terminators
		if isSpace(b) || b == ',' || b == '}' || b == ']' {
			if err := dec.buf.UnreadByte(); err != nil {
				return nil, fmt.Errorf("unread failed: %w", err)
			}
			dec.offset--
			break
		}

		buf.WriteByte(b)
		// Enforce the stream size limit so a giant unquoted primitive cannot grow
		// the buffer without bound (mirrors readContainerValue / readStringValue).
		if dec.maxBytes > 0 && int64(buf.Len()) > dec.maxBytes {
			return nil, fmt.Errorf("streaming value size %d exceeds maximum allowed %d bytes: %w", buf.Len(), dec.maxBytes, ErrSizeLimit)
		}
	}

	// An EOF-ended token is valid only when the accumulated bytes are a COMPLETE literal
	// ("true"/"false"/"null") or number — a strict literal prefix ("tr", "nul") was cut mid-value
	// and reports io.ErrUnexpectedEOF like every other truncated value; a complete-but-invalid
	// token ("trueX", "garbage") was NOT truncated and reports a syntax error instead (stdlib:
	// "invalid character ..." at the same position).
	if eofEnded {
		tok := buf.String()
		switch tok {
		case "true", "false", "null":
			// Complete literal.
		default:
			if isStrictLiteralPrefix(tok) {
				return nil, fmt.Errorf("unexpected EOF in JSON literal: %w", io.ErrUnexpectedEOF)
			}
			if !internal.IsValidJSONNumber(tok) {
				// SECURITY (echo cap): tok accumulated until the next delimiter — a malformed
				// megabyte primitive must not be copied whole into the error text (and through
				// it into log sinks and the SafeError fallback). Offset keeps the FULL length.
				return nil, &SyntaxError{
					msg:    fmt.Sprintf("invalid JSON literal %q", truncateString(tok, errTokenEchoMaxLen)),
					Offset: dec.offset - int64(len(tok)),
				}
			}
		}
	}

	result := make([]byte, buf.Len())
	copy(result, buf.Bytes())
	return result, nil
}

// isStrictLiteralPrefix reports whether tok is a strict prefix of a JSON literal (true/false/null) —
// i.e. genuinely cut mid-value by EOF. An empty or complete token is not a strict prefix.
func isStrictLiteralPrefix(tok string) bool {
	switch tok {
	case "", "true", "false", "null":
		return false
	}
	return strings.HasPrefix("true", tok) || strings.HasPrefix("false", tok) || strings.HasPrefix("null", tok)
}

// parseToken parses a single JSON token starting with the given byte
func (dec *Decoder) parseToken(b byte) (Token, error) {
	switch b {
	case '{':
		return Delim('{'), nil
	case '}':
		return Delim('}'), nil
	case '[':
		return Delim('['), nil
	case ']':
		return Delim(']'), nil
	case '"':
		return dec.parseString()
	case 't', 'f':
		return dec.parseBoolean(b)
	case 'n':
		return dec.parseNull()
	default:
		if isDigit(b) || b == '-' {
			return dec.parseNumber(b)
		}
		return nil, &SyntaxError{
			msg:    fmt.Sprintf("invalid character '%c' looking for beginning of value", b),
			Offset: dec.offset - 1,
		}
	}
}

func (dec *Decoder) parseString() (string, error) {
	buf := getEncoderBuffer()
	defer putEncoderBuffer(buf)

	for {
		b, err := dec.buf.ReadByte()
		if err != nil {
			// EOF mid-string is truncation, not a clean end — a bare
			// io.EOF here would make streaming Token loops swallow the rest
			// of the document (matching the Decode path).
			if err == io.EOF {
				err = fmt.Errorf("unexpected EOF in JSON string: %w", io.ErrUnexpectedEOF)
			}
			return "", err
		}
		dec.offset++
		// Enforce the stream size limit on every byte so an unterminated string
		// from a never-ending reader cannot grow the pooled buffer without bound (mirrors
		// readStringValue; every other read path in this decoder already checks
		// maxBytes per byte).
		if dec.maxBytes > 0 && int64(buf.Len()) > dec.maxBytes {
			return "", fmt.Errorf("streaming value size %d exceeds maximum allowed %d bytes: %w", buf.Len(), dec.maxBytes, ErrSizeLimit)
		}

		if b == '"' {
			return buf.String(), nil
		}

		if b == '\\' {
			next, err := dec.buf.ReadByte()
			if err != nil {
				// EOF after a backslash is truncation, not a clean end — a bare io.EOF would make
				// streaming Token loops swallow the rest of the document (same convention
				// as the outer loop).
				if err == io.EOF {
					err = fmt.Errorf("unexpected EOF in JSON escape: %w", io.ErrUnexpectedEOF)
				}
				return "", err
			}
			dec.offset++

			switch next {
			case '"', '\\', '/':
				buf.WriteByte(next)
			case 'b':
				buf.WriteByte('\b')
			case 'f':
				buf.WriteByte('\f')
			case 'n':
				buf.WriteByte('\n')
			case 'r':
				buf.WriteByte('\r')
			case 't':
				buf.WriteByte('\t')
			case 'u':
				var hex [4]byte
				for i := range 4 {
					hex[i], err = dec.buf.ReadByte()
					if err != nil {
						// A truncated \u escape is truncation, not a clean
						// end (same convention as the outer loop).
						if err == io.EOF {
							err = fmt.Errorf("unexpected EOF in JSON escape: %w", io.ErrUnexpectedEOF)
						}
						return "", err
					}
					dec.offset++
				}

				code, err := strconv.ParseUint(string(hex[:]), 16, 16)
				if err != nil {
					// Wrap as SyntaxError like every other parse failure here
					// (the raw *strconv.NumError leaks strconv internals).
					return "", &SyntaxError{
						msg:    fmt.Sprintf("invalid \\u escape %q", string(hex[:])),
						Offset: dec.offset - 4,
					}
				}
				r := rune(code)
				// Handle UTF-16 surrogate pairs per RFC 8259 §7
				if utf16.IsSurrogate(r) {
					r, err = dec.parseSurrogatePair(r)
					if err != nil {
						return "", err
					}
				}
				buf.WriteRune(r)
			default:
				return "", &SyntaxError{
					msg:    fmt.Sprintf("invalid escape sequence '\\%c'", next),
					Offset: dec.offset - 2,
				}
			}
		} else if b < 0x20 {
			// RFC 8259 §7: raw control characters are forbidden inside a string literal.
			// stdlib Token rejects them and this library's own Unmarshal rejects the same
			// bytes — the former lenient copy made a Token-based relay emit documents every
			// other surface refuses (AUDIT-003 stdlib-parity hardening, same class as the
			// separator-gate convergence).
			return "", &SyntaxError{
				msg:    fmt.Sprintf("invalid character %q in string literal", b),
				Offset: dec.offset - 1,
			}
		} else if b < utf8.RuneSelf {
			buf.WriteByte(b)
		} else {
			// AUDIT-003 stdlib-parity: decode the multi-byte rune instead of copying raw
			// bytes — invalid UTF-8 coerces to U+FFFD one byte at a time, exactly
			// encoding/json's unquote, so decode→encode across surfaces stays consistent
			// (the encode side emits the literal \ufffd text for the same bytes).
			if uerr := dec.buf.UnreadByte(); uerr != nil {
				return "", fmt.Errorf("unread failed: %w", uerr)
			}
			// The lead byte was already counted at the loop's offset++ above; UnreadByte
			// returns it to the buffer, so undo that count — the re-read below then counts
			// every consumed byte exactly once (without this, each multi-byte rune drifted
			// InputOffset and every later SyntaxError.Offset by +1).
			dec.offset--
			peek, _ := dec.buf.Peek(utf8.UTFMax)
			r, size := utf8.DecodeRune(peek)
			if r == utf8.RuneError && size == 1 {
				// Invalid lead (or a tail cut short by EOF-in-string): consume ONE byte,
				// emit U+FFFD, let the loop re-parse the remainder byte-wise (stdlib's
				// per-byte coercion; a validly-encoded U+FFFD decodes with size 3 and
				// takes the branch below unchanged).
				if _, rerr := dec.buf.ReadByte(); rerr != nil {
					return "", rerr
				}
				dec.offset++
				buf.WriteRune(utf8.RuneError)
				continue
			}
			for i := 0; i < size; i++ {
				if _, rerr := dec.buf.ReadByte(); rerr != nil {
					// Unreachable while Peek returned `size` bytes; keep the EOF convention.
					if rerr == io.EOF {
						rerr = fmt.Errorf("unexpected EOF in JSON string: %w", io.ErrUnexpectedEOF)
					}
					return "", rerr
				}
				dec.offset++
			}
			buf.WriteRune(r)
			continue
		}
	}
}

// parseSurrogatePair handles UTF-16 surrogate pair decoding per RFC 8259 section 7.
// When a high surrogate (U+D800-U+DBFF) is encountered,
// it reads the expected low surrogate (\uDC00-\uDFFF) and returns the decoded Unicode code point.
// Every non-pair outcome substitutes U+FFFD WITHOUT consuming input —
// the caller's loop re-parses the following bytes as fresh escape/text,
// keeping the output byte-identical to encoding/json (e.g. "\ud800A" → "�" + 'A'; a lone high surrogate before the closing quote is accepted).
func (dec *Decoder) parseSurrogatePair(high rune) (rune, error) {
	if high >= 0xDC00 && high <= 0xDFFF {
		// An unpaired LOW surrogate: the \uXXXX sequence is already fully consumed, so substitute
		// U+FFFD and continue — matching encoding/json, which accepts lone surrogates of either
		// half with a replacement char.
		return unicode.ReplacementChar, nil
	}

	// Expect \u followed by a low surrogate. Peek (don't consume) so a non-pair second escape
	// stays in the buffer for normal re-parsing. The previous consume-then-error flow made Token
	// reject documents this library's own Unmarshal (stdlib-backed) accepts —
	// a self-contradiction on the same input across two public surfaces.
	peek, _ := dec.buf.Peek(6)
	if len(peek) == 6 && peek[0] == '\\' && peek[1] == 'u' {
		if code, err := strconv.ParseUint(string(peek[2:6]), 16, 16); err == nil {
			low := rune(code)
			if low >= 0xDC00 && low <= 0xDFFF {
				// Genuine pair: consume the second escape and combine.
				for range 6 {
					if _, err := dec.buf.ReadByte(); err != nil {
						// EOF mid-escape is truncation, not a clean end.
						if err == io.EOF {
							err = fmt.Errorf("unexpected EOF in JSON escape: %w", io.ErrUnexpectedEOF)
						}
						return unicode.ReplacementChar, err
					}
					dec.offset++
				}
				return utf16.DecodeRune(high, low), nil
			}
		}
	}

	// Not a pair (wrong shape, non-low surrogate, malformed hex, or EOF):
	// lone high surrogate → U+FFFD; everything after it is re-parsed
	// byte-identically to encoding/json.
	return unicode.ReplacementChar, nil
}

func (dec *Decoder) parseBoolean(first byte) (bool, error) {
	if first == 't' {
		expected := "rue"
		for _, expectedChar := range expected {
			b, err := dec.buf.ReadByte()
			if err != nil {
				// A truncated literal is not a clean end.
				if err == io.EOF {
					err = fmt.Errorf("unexpected EOF in literal: %w", io.ErrUnexpectedEOF)
				}
				return false, err
			}
			dec.offset++
			if b != byte(expectedChar) {
				return false, &SyntaxError{
					msg: fmt.Sprintf("invalid character '%c' in literal true (expecting '%c')", b, expectedChar),
					// Offset includes the offending byte, matching encoding/json.
					Offset: dec.offset,
				}
			}
		}
		return true, nil
	}

	expected := "alse"
	for _, expectedChar := range expected {
		b, err := dec.buf.ReadByte()
		if err != nil {
			// A truncated literal is not a clean end.
			if err == io.EOF {
				err = fmt.Errorf("unexpected EOF in literal: %w", io.ErrUnexpectedEOF)
			}
			return false, err
		}
		dec.offset++
		if b != byte(expectedChar) {
			return false, &SyntaxError{
				msg: fmt.Sprintf("invalid character '%c' in literal false (expecting '%c')", b, expectedChar),
				// Offset includes the offending byte, matching encoding/json.
				Offset: dec.offset,
			}
		}
	}
	return false, nil
}

func (dec *Decoder) parseNull() (any, error) {
	expected := "ull"
	for _, expectedChar := range expected {
		b, err := dec.buf.ReadByte()
		if err != nil {
			// A truncated literal is not a clean end.
			if err == io.EOF {
				err = fmt.Errorf("unexpected EOF in literal: %w", io.ErrUnexpectedEOF)
			}
			return nil, err
		}
		dec.offset++
		if b != byte(expectedChar) {
			return nil, &SyntaxError{
				msg: fmt.Sprintf("invalid character '%c' in literal null (expecting '%c')", b, expectedChar),
				// Offset includes the offending byte, matching encoding/json.
				Offset: dec.offset,
			}
		}
	}
	return nil, nil
}

func (dec *Decoder) parseNumber(first byte) (any, error) {
	buf := getEncoderBuffer()
	defer putEncoderBuffer(buf)
	buf.WriteByte(first)

	for {
		b, err := dec.buf.Peek(1)
		if err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}

		if !isDigit(b[0]) && b[0] != '.' && b[0] != 'e' && b[0] != 'E' && b[0] != '+' && b[0] != '-' {
			break
		}

		// Check the error from ReadByte to prevent data corruption
		actual, readErr := dec.buf.ReadByte()
		if readErr != nil {
			return nil, fmt.Errorf("failed to read number character: %w", readErr)
		}
		dec.offset++
		buf.WriteByte(actual)
		// Enforce the stream size limit on every byte so a hostile reader streaming digits
		// forever cannot grow the buffer without bound (mirrors readStringValue/parseString).
		if dec.maxBytes > 0 && int64(buf.Len()) > dec.maxBytes {
			return nil, fmt.Errorf("streaming value size %d exceeds maximum allowed %d bytes: %w", buf.Len(), dec.maxBytes, ErrSizeLimit)
		}
	}

	numStr := buf.String()

	// Gate BOTH modes with the shared RFC 8259 grammar.
	if !internal.IsValidJSONNumber(numStr) {
		return nil, &SyntaxError{
			// SECURITY (echo cap): numStr is bounded only by the maxBytes stream gate
			// (up to MaxJSONSize) — a malformed megabyte-digit literal must not be copied
			// whole into the error text (same policy as readPrimitiveValue).
			msg:    fmt.Sprintf("invalid number: %s", truncateString(numStr, errTokenEchoMaxLen)),
			Offset: dec.offset - int64(len(numStr)),
		}
	}

	if dec.useNumber {
		return Number(numStr), nil
	}

	// encoding/json decodes every JSON number into interface{} as float64
	// (and Token() likewise returns float64).
	val, err := strconv.ParseFloat(numStr, 64)
	if err != nil {
		return nil, &SyntaxError{
			msg:    fmt.Sprintf("invalid number: %s", truncateString(numStr, errTokenEchoMaxLen)),
			Offset: dec.offset - int64(len(numStr)),
		}
	}

	return val, nil
}

// validateDepth checks if the data structure exceeds maximum depth.
// DEPTH CONVENTION: containers occupy a level themselves (root = 1) and leaves occupy none —
// the same accounting as the fast encoder's enterContainer.
// Checking depth at LEAF entry instead let a chain of exactly maxDepth+1 containers with an EMPTY innermost slip through here while the fast encoder rejected it.
func (p *Processor) validateDepth(value any, maxDepth, currentDepth int) error {
	return validateDepthAny(value, maxDepth, currentDepth, nil, nil)
}

// validateDepthAny dispatches one node to its walker: JSON-native containers share the
// gray/black sets (validateDepthNative), leaves short-circuit on the hot path, and typed
// containers fall to validateDepthReflect with its own fresh visited state — the same
// per-boundary handoff the pre-DAG-fix walk had.
func validateDepthAny(value any, maxDepth, currentDepth int, onStack, validated map[nativeContainerID]struct{}) error {
	switch value.(type) {
	case map[string]any, []any, map[any]any:
		return validateDepthNative(value, maxDepth, currentDepth, onStack, validated)
	case nil, bool, float64, string, json.Number, Number,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64, float32:
		// JSON leaf values: no container recursion, skip the reflective walk
		// below (hot path — every leaf of every document passes here).
		return nil
	}

	// Typed containers (structs, typed slices/maps, pointers):
	// walk them reflectively, with a gray/black pointer-identity set so shared subtrees are
	// not re-walked and PURE-POINTER cycles are rejected (recursion is additionally bounded
	// by maxDepth and maxPointerHops).
	return validateDepthReflect(value, maxDepth, currentDepth, nil, nil)
}

// nativeContainerID identifies a JSON-native container for the gray/black sets: the runtime
// header pointer plus the element count, so two slices aliasing one backing array at
// different lengths stay distinct identities while a genuine re-entry (reference cycle) maps
// to the same id.
type nativeContainerID struct {
	ptr uintptr
	n   int
}

func nativeContainerIDOf(value any) nativeContainerID {
	switch v := value.(type) {
	case map[string]any:
		return nativeContainerID{reflect.ValueOf(v).Pointer(), len(v)}
	case []any:
		return nativeContainerID{reflect.ValueOf(v).Pointer(), len(v)}
	case map[any]any:
		return nativeContainerID{reflect.ValueOf(v).Pointer(), len(v)}
	}
	return nativeContainerID{}
}

// validateDepthNative walks JSON-native containers with gray/black pointer-identity sets,
// the same sharing semantics validateDepthReflect already applies to typed containers:
// gray (onStack) = nodes on the CURRENT DFS path — a revisit there is a reference cycle and
// keeps the ErrDepthLimit verdict; black (validated) = fully validated subtrees — a shared
// (DAG) reference skips the re-walk so the walk stays O(nodes) instead of O(paths). Without
// the sets a planted value whose every level holds two references to the same child
// enumerated 2^k DFS paths and hung SetFromParsed/Marshal on legal, depth-bounded input.
// BLACK-SET NUANCE (same approximation as validateDepthReflect): a subtree first validated
// at a SHALLOWER prefix stays validated when a second, deeper reference would have exceeded
// the cap — the encoder's own depth gate still rejects the over-deep encode downstream.
func validateDepthNative(value any, maxDepth, currentDepth int, onStack, validated map[nativeContainerID]struct{}) error {
	id := nativeContainerIDOf(value)
	if _, cycle := onStack[id]; cycle {
		// Same ErrDepthLimit verdict the depth cap previously produced once a planted cycle
		// burned its levels; surfaced earlier and cheaper now.
		return checkContainerDepth(maxDepth+1, maxDepth)
	}
	if _, seen := validated[id]; seen {
		return nil
	}
	if err := checkContainerDepth(currentDepth+1, maxDepth); err != nil {
		return err
	}
	if onStack == nil {
		onStack = make(map[nativeContainerID]struct{}, 8)
		validated = make(map[nativeContainerID]struct{}, 8)
	}
	onStack[id] = struct{}{}
	var err error
	switch v := value.(type) {
	case map[string]any:
		for _, val := range v {
			if err = validateDepthAny(val, maxDepth, currentDepth+1, onStack, validated); err != nil {
				break
			}
		}
	case []any:
		for _, val := range v {
			if err = validateDepthAny(val, maxDepth, currentDepth+1, onStack, validated); err != nil {
				break
			}
		}
	case map[any]any:
		for _, val := range v {
			if err = validateDepthAny(val, maxDepth, currentDepth+1, onStack, validated); err != nil {
				break
			}
		}
	}
	delete(onStack, id)
	if err == nil {
		validated[id] = struct{}{}
	}
	return err
}

// checkContainerDepth rejects a container occupying depth level (root = 1) beyond maxDepth —
// the shared container-counting gate of validateDepth and validateDepthReflect.
func checkContainerDepth(level, maxDepth int) error {
	if level > maxDepth {
		return &JsonsError{
			Op:      "validate_depth",
			Message: fmt.Sprintf("data structure depth %d exceeds maximum %d", level, maxDepth),
			Err:     ErrDepthLimit,
		}
	}
	return nil
}

// maxPointerHops bounds consecutive pointer/interface dereferences in validateDepthReflect.
// Pointer hops occupy no container level (a pure pointer chain encodes to a single JSON value),
// so the container-depth counter cannot bound them;
// without a hop budget a deep finite chain would exhaust the validator's own stack (fatal, unrecoverable).
// 1000 consecutive hops is far beyond any real-world layout and cheap to walk.
const maxPointerHops = 1000

// validateDepthReflect walks non-JSON-native container kinds for validateDepth.
// visited tracks pointer identities (gray = in progress, black = validated) so shared (DAG) subtrees skip the re-walk;
// chain holds the pointer identities on the CURRENT consecutive-pointer run (reset at every container crossing),
// so a revisit from within the same run is a PURE-POINTER cycle —
// the shape rejected up front here: stdlib detects it only after startDetectingCyclesAfter (1000) hops and reports UnsupportedValueError,
// and the custom encoder's deref loop would livelock, so the fail-fast, cap-gated rejection keeps every route uniform.
// Cycles that cross a container (embedded-struct self-reference, struct-field pointer cycles) are handled downstream —
// embedded/typed field dedup terminates them, stdlib reports "encountered a cycle",
// and the custom encoder's enterEncodeDepth caps the recursion — so they only skip here,
// preserving encoding/json byte parity for those shapes (TestFlattenStructFieldsCycle_C5).
// Depth convention matches validateDepth: containers occupy a level (root = 1), leaves none.
func validateDepthReflect(value any, maxDepth, currentDepth int, visited map[any]bool, chain []any) error {
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return nil
		}
		if len(chain) >= maxPointerHops {
			return &JsonsError{
				Op:      "validate_depth",
				Message: fmt.Sprintf("pointer chain exceeds %d consecutive dereferences (possible reference cycle)", maxPointerHops),
				Err:     ErrDepthLimit,
			}
		}
		// Cycle guard: only pointer identities are tracked (interfaces re-box
		// and would never match).
		var key any
		isPointer := v.Kind() == reflect.Pointer
		if isPointer {
			key = v.Interface()
			// Pure-pointer cycle: the key is already on the current consecutive-pointer run.
			if slices.Contains(chain, key) {
				return &JsonsError{
					Op:      "validate_depth",
					Message: "reference cycle detected in input data (JSON cannot represent cyclic structures)",
					Err:     ErrDepthLimit,
				}
			}
			if visited[key] {
				// Already visited (gray = in progress via another route, black = fully
				// validated): skip the re-walk. A pure-pointer cycle is caught ABOVE by the
				// chain check; every other revisit crosses a container, which the encoders
				// handle downstream (embedded/typed field dedup, stdlib cycle detection, or
				// the depth cap), so skipping keeps the walk bounded — and keeps the
				// encoding/json-terminating embedded shapes encoding/json-parity (C5).
				return nil
			}
			if visited == nil {
				visited = make(map[any]bool, 8)
			}
			visited[key] = true
			chain = append(chain, key)
		}
		err := validateDepthReflect(v.Elem().Interface(), maxDepth, currentDepth, visited, chain)
		// The walk is aborting; the per-call visited map is discarded with it. Propagate for
		// BOTH kinds: the interface arm is unreachable via today's entry points (every
		// recursion passes through .Interface(), which strips the interface layer), but the
		// former isPointer-gated swallow would become a silent deep-error pass the moment a
		// non-stripping entry point appeared.
		if err != nil {
			return err
		}
		// On success: stay in the visited set (shared subtrees keep skipping). The chain
		// needs no explicit pop — each frame owns its slice header, so the caller's
		// consecutive-pointer run context is intact when the callee returns.
		return nil
	case reflect.Struct:
		if err := checkContainerDepth(currentDepth+1, maxDepth); err != nil {
			return err
		}
		for i := 0; i < v.NumField(); i++ {
			if err := validateDepthReflect(fieldValue(v, i), maxDepth, currentDepth+1, visited, nil); err != nil {
				return err
			}
		}
	case reflect.Slice, reflect.Array:
		if err := checkContainerDepth(currentDepth+1, maxDepth); err != nil {
			return err
		}
		for i := 0; i < v.Len(); i++ {
			if err := validateDepthReflect(v.Index(i).Interface(), maxDepth, currentDepth+1, visited, nil); err != nil {
				return err
			}
		}
	case reflect.Map:
		if err := checkContainerDepth(currentDepth+1, maxDepth); err != nil {
			return err
		}
		// Map KEYS cannot be containers in JSON-producing trees; walk values.
		iter := v.MapRange()
		for iter.Next() {
			if err := validateDepthReflect(iter.Value().Interface(), maxDepth, currentDepth+1, visited, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// fieldValue returns struct field i as an any,
// tolerating unexported fields (they are skipped: they cannot carry JSON-marshaled data without an exported accessor, and Interface() would panic on them).
func fieldValue(v reflect.Value, i int) any {
	f := v.Field(i)
	if !f.CanInterface() {
		return nil
	}
	return f.Interface()
}

// needsCustomEncodingOpts checks if the encoding options require custom encoding logic.
// The authoritative term list is encodingNeedsCustomBase below (plus the PreserveNumbers term here) —
// NOT a single knob: ten config terms route to the custom encoder, so adding an encoding knob
// means adding it there, not reasoning from EscapeHTML alone.
func needsCustomEncodingOpts(cfg Config) bool {
	// PreserveNumbers yields the library's Number type (a string-kind named type). The routing
	// term itself still matters: the fast path and the custom encoder's encodeJSONNumber branch
	// disagree on the documented json.Number("1e3") normalization split, so PreserveNumbers keeps
	// this routing explicit.
	return encodingNeedsCustomBase(cfg) || cfg.PreserveNumbers
}

// encodingNeedsCustomBase reports whether cfg requires the custom encoder for any feature OTHER than PreserveNumbers —
// the shared term set of the routing predicate (needsCustomEncodingOpts) and the struct-dispatch fallback (customEncoder.encodeStruct). New encoding-affecting config knobs belong here,
// not in a private copy at either call site.
// Struct dispatch intentionally excludes PreserveNumbers: the stdlib path serializes the library's Number via its MarshalJSON with equivalent semantics,
// so routing structs on it would only add cost.
func encodingNeedsCustomBase(cfg Config) bool {
	return cfg.DisableEscaping ||
		cfg.EscapeUnicode ||
		cfg.EscapeSlash ||
		!cfg.EscapeNewlines || // When false, need custom encoding to NOT escape
		!cfg.EscapeTabs || // When false, need custom encoding to NOT escape
		cfg.CustomEscapes != nil ||
		cfg.SortKeys ||
		!cfg.EscapeHTML || // When false, need custom encoding to NOT escape (std lib escapes by default)
		cfg.FloatPrecision >= 0 ||
		!cfg.IncludeNulls
}

// isNilForIncludeNulls reports whether a value is a nil that the IncludeNulls=false filter must drop.
// Interface/Pointer/Slice/Map IsNil covers every JSON-null carrier.
// INTERFACE VALUES ARE UNWRAPPED FIRST: map-range values and interface-typed struct fields carry typed nils ((*int)(nil), []string(nil)) whose interface IsNil() is false —
// without the unwrap only untyped nils were dropped,
// contradicting the documented "IncludeNulls=false drops every JSON-null carrier uniformly" contract.
func isNilForIncludeNulls(v reflect.Value) bool {
	if v.Kind() == reflect.Interface {
		if v.IsNil() {
			return true
		}
		v = v.Elem()
		if !v.IsValid() {
			return true
		}
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Map:
		return v.IsNil()
	}
	return false
}

// Marshal converts any Go value to JSON bytes (similar to json.Marshal). PERFORMANCE: Uses FastEncoder for simple types to avoid reflection overhead.
// Uses encodeWithConfigToBytes for complex types to avoid string round-trip.
//
// NOTE: like encoding/json.Marshal, the output is always HTML-escaped: a supplied cfg.EscapeHTML = false is overridden on this path,
// and DisableEscaping still escapes the well-formedness minimum (control chars, U+2028/U+2029).
// Use Encode when caller-controlled escaping is required.
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - UnsupportedTypeError / UnsupportedValueError / MarshalerError: value cannot be encoded
// - ErrSizeLimit: encoded output exceeds MaxJSONSize
// - ErrDepthLimit: encoding exceeds the maximum nesting depth
func (p *Processor) Marshal(value any, cfg ...Config) (data []byte, err error) {
	// SAFETY: see encodeWithConfigToBytes — the simple-type fast path runs
	// before that funnel, so the guard belongs at the entry too.
	defer func() {
		if r := recover(); r != nil {
			data = nil
			err = recoverInternalPanic("Marshal", r)
		}
	}()

	if err := p.checkClosed(); err != nil {
		return nil, err
	}

	// PERFORMANCE: Fast path for simple types - avoid config processing overhead Uses HTML
	// escaping to match encoding/json behavior Encodes directly to []byte to avoid string
	// round-trip Gate on the processor's baked encoding options exactly
	// like encodeConfiguredToBytes does — the fast encoder emits compact, default-escaped JSON
	// only, so running it unconditionally silently ignores baked
	// Pretty/FloatPrecision/SortKeys/IncludeNulls/CustomEscapes on no-cfg calls (a processor's
	// own options apply when no cfg is supplied).
	if len(cfg) == 0 && !p.config.Pretty && !needsCustomEncodingOpts(p.config) {
		if result, ok := p.fastEncodeSimpleToBytes(value, p.config.MaxDepth); ok {
			// Same MaxJSONSize enforcement as encodeWithConfigToBytes' fast path — without it,
			// Marshal without cfg would accept output the with-cfg form rejects.
			if int64(len(result)) > p.config.MaxJSONSize {
				return nil, &JsonsError{
					Op:      "marshal",
					Message: sizeLimitMessage(int64(len(result)), p.config.MaxJSONSize),
					Err:     ErrSizeLimit,
				}
			}
			return result, nil
		}
	}

	// Fallback: encode directly to []byte, avoiding []byte->string->[]byte round-trip. A
	// caller cfg is validated on a clone (encodeConfigFromVariadic — keeps per-call MaxDepth
	// inside the encoder cap); no-cfg starts from the processor's baked configuration.
	// EscapeHTML is still forced below (the documented Marshal contract: output is always
	// HTML-escaped).
	base := encodeConfigFromVariadic(p.config, cfg)
	base.EscapeHTML = true
	return p.encodeWithConfigToBytes(value, base)
}

// MarshalIndent converts any Go value to indented JSON bytes (similar to json.MarshalIndent).
//
// NOTE: like encoding/json.MarshalIndent, the output is always HTML-escaped: a supplied cfg.EscapeHTML = false is overridden on this path.
// Use Encode when caller-controlled escaping is required.
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - UnsupportedTypeError / UnsupportedValueError / MarshalerError: value cannot be encoded
// - ErrSizeLimit: encoded output exceeds MaxJSONSize
// - ErrDepthLimit: encoding exceeds the maximum nesting depth
func (p *Processor) MarshalIndent(value any, prefix, indent string, cfg ...Config) (data []byte, err error) {
	// SAFETY: see Marshal — MarshalIndent runs the same encode machinery (custom encoder,
	// depth walk, escape internals) but encodes directly to []byte, so it needs its own net:
	// an internal panic surfaces as an error, never as a process crash.
	defer func() {
		if r := recover(); r != nil {
			data = nil
			err = recoverInternalPanic("MarshalIndent", r)
		}
	}()
	// Nil/closed guard BEFORE reading p.config below: checkClosed keeps the nil-receiver contract
	// every public method honors.
	if err := p.checkClosed(); err != nil {
		return nil, err
	}
	// A caller cfg is validated on a clone (encodeConfigFromVariadic); no-cfg starts from the
	// processor's baked configuration. The prefix and indent arguments still override the
	// Config fields.
	encOpts := encodeConfigFromVariadic(p.config, cfg)
	encOpts.Pretty = true
	encOpts.Prefix = prefix
	encOpts.Indent = indent
	// Like encoding/json.MarshalIndent (and p.Marshal above), the output is always
	// HTML-escaped: a supplied cfg.EscapeHTML = false is overridden on this path. Use
	// Encode when caller-controlled escaping is required.
	encOpts.EscapeHTML = true

	// PERFORMANCE: Encode directly to []byte, avoiding []byte->string->[]byte round-trip
	return p.encodeWithConfigToBytes(value, encOpts)
}

// Unmarshal parses the JSON-encoded data and stores the result in the value pointed to by v.
// Signature-compatible with encoding/json.Unmarshal,
// with this library's security hardening (size cap, dangerous patterns, UTF-8) applied per configuration.
// PERFORMANCE: Fast path for simple cases to avoid string conversion overhead.
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - InvalidUnmarshalError: value is nil or not a non-nil pointer
// - ErrInvalidJSON: data is not valid JSON
// - ErrSizeLimit / ErrDepthLimit / ErrSecurityViolation: data fails the validation gates
// - UnmarshalTypeError: a JSON value does not match the target Go type
func (p *Processor) Unmarshal(data []byte, value any, cfg ...Config) (err error) {
	// SAFETY: an unexpected panic in library internals surfaces as an error,
	// never as a process crash. Registered first so the whole method is covered.
	defer func() {
		if r := recover(); r != nil {
			err = recoverInternalPanic("Unmarshal", r)
		}
	}()

	if err := p.checkClosed(); err != nil {
		return err
	}

	if value == nil {
		return &InvalidUnmarshalError{Type: nil}
	}

	// Fast path when no options are provided. Validate against the processor's baked-in security
	// limits (size, nesting depth, dangerous patterns) for consistency with Parse — which always
	// validates — then delegate to encoding/json to avoid string conversion overhead.
	// Without this check the drop-in Unmarshal signature bypassed all security validation.
	//
	// NOTE: this branch is deliberately NOT wired into beginGovernedOp (the cfg branch
	// below is, via governed Parse). It touches no mutable processor state beyond
	// the mutex-guarded securityValidator, and gating the encoding/json drop-in
	// on the MaxConcurrency semaphore would newly reject calls that have always succeeded —
	// an accepted, documented divergence rather than a behavioral change.
	if len(cfg) == 0 {
		// Honor the processor's baked SkipValidation (essential size/depth checks only), matching
		// Parse's cfg path and the Get/Set/ Delete funnels. PERFORMANCE: both validators have
		// byte-native entries — the document is never converted for validation (a validation-cache
		// hit serves the call with zero allocations; the essential floor rejects oversize input
		// before any copy).
		if p.config.SkipValidation {
			if err := p.validateInputEssentialForBytes(data, nil); err != nil {
				return err
			}
		} else if err := p.validateInputBytes(data); err != nil {
			return err
		}
		// PERFORMANCE: reflection-free decode for *any/*map[string]any/*[]any roots (same
		// one-directional parity contract as Parse's fast path); every other target — including
		// types with UnmarshalJSON, which stdlib re-panics on json/v2 toolchains
		// (see unmarshalStdSafe) — keeps the stdlib decode below.
		if !p.config.PreserveNumbers && tryFastLineDecode(data, value) {
			return nil
		}
		return unmarshalStdSafe(data, value)
	}

	// Slow path for options: convert to string for internal processing
	jsonStr := string(data)

	// Use the existing Parse method which handles all the validation and parsing logic
	return p.Parse(jsonStr, value, cfg...)
}

// EncodeStream encodes multiple values as a JSON array stream.
//
// Example:
//
//	result, err := processor.EncodeStream(values, json.PrettyConfig())
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - UnsupportedTypeError / UnsupportedValueError / MarshalerError: values cannot be encoded
// - ErrSizeLimit: encoded output exceeds MaxJSONSize
// - ErrDepthLimit: encoding exceeds the maximum nesting depth
func (p *Processor) EncodeStream(values any, cfg ...Config) (string, error) {
	if err := p.checkClosed(); err != nil {
		return "", err
	}
	// Variadic passthrough: with no cfg, Encode resolves the processor's baked configuration.
	return p.Encode(values, cfg...)
}

// EncodeBatch encodes multiple key-value pairs as a JSON object.
//
// Example:
//
//	result, err := processor.EncodeBatch(pairs, json.PrettyConfig())
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - UnsupportedTypeError / UnsupportedValueError / MarshalerError: pairs cannot be encoded
// - ErrSizeLimit: encoded output exceeds MaxJSONSize
// - ErrDepthLimit: encoding exceeds the maximum nesting depth
func (p *Processor) EncodeBatch(pairs map[string]any, cfg ...Config) (string, error) {
	if err := p.checkClosed(); err != nil {
		return "", err
	}
	// Variadic passthrough: with no cfg, Encode resolves the processor's baked configuration.
	return p.Encode(pairs, cfg...)
}

// EncodeFields encodes struct fields selectively based on field names.
//
// NUMBER LITERAL caveat: the number-preserving decode keeps original literals,
// and the final Encode emits them verbatim ONLY when that encode does NOT take the custom encoder —
// a final encode whose cfg satisfies needsCustomEncodingOpts (SortKeys, FloatPrecision >= 0,
// EscapeHTML=false, CustomEscapes, EscapeUnicode, PreserveNumbers, ...)
// normalizes literals through encodeJSONNumber ("1e3" → 1000, "1.10" → 1.1).
// Pretty ALONE does NOT normalize: it is not part of encodingNeedsCustomBase,
// so a Pretty-only final encode dispatches to stdlib Marshal,
// whose MarshalJSON passthrough keeps the literal verbatim.
//
// Example:
//
//	result, err := processor.EncodeFields(value, []string{"name", "email"}, json.PrettyConfig())
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - ErrInvalidJSON: value cannot be parsed into an object
// - ErrTypeMismatch: value is not a JSON object, so its fields cannot be filtered
// - UnsupportedTypeError / UnsupportedValueError / MarshalerError: value cannot be encoded
// - ErrSizeLimit: encoded output exceeds MaxJSONSize
func (p *Processor) EncodeFields(value any, fields []string, cfg ...Config) (result string, err error) {
	// SAFETY: see Encode — the caller's value enters through netted p.Encode calls, but the
	// intermediate decode below re-parses the produced bytes and must surface any parser panic
	// as an error like every other entry point.
	defer func() {
		if r := recover(); r != nil {
			result = ""
			err = recoverInternalPanic("encode_fields", r)
		}
	}()
	if err := p.checkClosed(); err != nil {
		return "", err
	}

	// First convert to JSON and parse back to get map representation
	config := DefaultConfig()
	config.Pretty = false
	tempJSON, err := p.Encode(value, config)
	if err != nil {
		return "", err
	}

	// Parse to any and convert to map. The number-preserving decode keeps the original literals;
	// the final Encode below emits them verbatim.
	decoder := newNumberPreservingDecoder(true)
	anyData, parseErr := decoder.decodeToAny(tempJSON)
	if parseErr != nil {
		return "", &JsonsError{
			Op:      "encode_fields",
			Message: fmt.Sprintf("failed to parse intermediate JSON: %v", parseErr),
			Err:     ErrInvalidJSON,
		}
	}

	// Check if the result is actually a map
	data, ok := anyData.(map[string]any)
	if !ok {
		return "", &JsonsError{
			Op:      "encode_fields",
			Message: "value is not an object, cannot filter fields",
			Err:     ErrTypeMismatch,
		}
	}

	// Filter fields
	filtered := make(map[string]any, len(fields))
	for _, field := range fields {
		if val, exists := data[field]; exists {
			filtered[field] = val
		}
	}

	// Variadic passthrough — the final encode honors cfg when supplied, otherwise the processor's
	// baked encoding options. Only the intermediate encode above still uses DefaultConfig: it
	// serializes the user value to text without touching the caller's cfg.
	return p.Encode(filtered, cfg...)
}

// Encode converts any Go value to a JSON string. The optional trailing Config selects the encoding behavior for this call —
// Pretty, Indent, EscapeHTML, SortKeys, FloatPrecision, CustomEscapes, and the depth/size limits; omitted,
// the processor's baked configuration applies (DefaultConfig for a processor from New()).
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - UnsupportedTypeError / UnsupportedValueError / MarshalerError: value cannot be encoded
// - ErrSizeLimit: encoded output exceeds MaxJSONSize
// - ErrDepthLimit: encoding exceeds the maximum nesting depth
//
// Example:
//
//	result, err := processor.Encode(data) // default configuration
//
//	cfg := json.DefaultConfig()
//	cfg.Pretty = true
//	result, err = processor.Encode(data, cfg)
func (p *Processor) Encode(value any, cfg ...Config) (string, error) {
	// NIL/CLOSED SAFETY: p.config is read in THIS frame (argument evaluation) before the
	// netted funnel is entered, so checkClosed must run first — matching Marshal/EncodeFields
	// — or a nil receiver panics with no recover in between.
	if err := p.checkClosed(); err != nil {
		return "", err
	}
	b, err := p.encodeWithConfigToBytes(value, encodeConfigFromVariadic(p.config, cfg))
	if err != nil {
		return "", err
	}
	// PERFORMANCE: zero-copy bytes->string (BytesToString, not string(b)) — the funnel guarantees
	// a freshly owned buffer on every path (fast-path clone, custom-encoder copy, stdlib
	// marshal), and Encode never writes to it again, so sharing the backing array is safe. Saves
	// one full allocation + memmove per Encode call.
	return internal.BytesToString(b), nil
}

// encodeConfigFromVariadic resolves the per-call Config for the encode surfaces (Encode / Marshal / MarshalIndent): a caller cfg is validated on a CLONE —
// Config.Validate is the single normalization authority,
// and skipping it let an unclamped per-call MaxDepth drive unbounded encoder recursion (goroutine-stack fatal) that every other funnel clamps away.
// Warnings are informational (clamp-and-warn) and discarded, like NewEncoder. With no cfg,
// the processor's baked configuration applies (doc.go contract) UNVALIDATED — it was already validated at New,
// and keeping the raw baked value on this branch preserves the zero-value processor's pinned degenerate-state error instead of healing it into a working encode.
func encodeConfigFromVariadic(baked Config, cfg []Config) Config {
	if len(cfg) == 0 {
		return baked
	}
	validated := *cfg[0].Clone()
	// Validate is the single normalization authority (clamp-and-warn); it never errors on a
	// value config, so the return is discarded deliberately — see NewEncoder (:443) for the
	// same discard with rationale.
	_ = validated.Validate()
	return validated
}

// encodeWithConfigToBytes encodes value to []byte directly, avoiding string round-trip.
// PERFORMANCE: Used by Marshal/MarshalIndent to eliminate []byte->string->[]byte conversion.
func (p *Processor) encodeWithConfigToBytes(value any, cfg ...Config) (data []byte, err error) {
	// SAFETY: the single funnel for every encode entry point (Marshal/ MarshalIndent/Encode
	// and, via those, EncodeStream/EncodeBatch) — a panic in custom-encoder or fast-path
	// internals surfaces as an error, never as a process crash.
	defer func() {
		if r := recover(); r != nil {
			data = nil
			err = recoverInternalPanic("encode", r)
		}
	}()

	// Concurrency governance: register as an in-flight op so a concurrent Close() (e.g. cache
	// eviction of a config-cached processor) drains via waitForActiveOps rather than tearing down
	// resources mid-encode. This is the single funnel for all encode entry points
	// (Marshal/MarshalIndent/Encode, and via those EncodeStream/EncodeBatch), none
	// of which are reached from within an already- governed op, so acquiring here is never
	// nested. The default configuration caps MaxConcurrency at 50 (Validate resolves <=0 to 50),
	// so the acquire is a live semaphore check — the cost is two atomic ops.
	if err := p.beginGovernedOp(); err != nil {
		return nil, err
	}
	defer p.endGovernedOp()

	var config Config
	if len(cfg) > 0 {
		config = cfg[0]
	} else {
		// No-cfg: the processor's baked configuration applies (doc.go contract).
		config = p.config
	}

	return p.encodeConfiguredToBytes(value, config)
}

// effectiveEncodeMaxSize returns the output-size cap for an encode operation: a positive per-call config value wins;
// otherwise the processor's baked limit applies. Mirrors effectiveReadMaxSize in file.go.
func (p *Processor) effectiveEncodeMaxSize(config Config) int64 {
	if config.MaxJSONSize > 0 {
		return config.MaxJSONSize
	}
	return p.config.MaxJSONSize
}

// checkMutationOutputSize enforces the effective MaxJSONSize cap on a mutation operation's re-encoded output (Set/SetMultiple/Delete/ForeachReturn).
// Only the SIZE is enforced: output bytes are not HTML-escaped,
// and depth is deliberately not re-checked (the parse already bounded the tree at MaxNestingDepthSecurity).
func (p *Processor) checkMutationOutputSize(result string, maxJSONSize int64, op, path string) error {
	if int64(len(result)) > maxJSONSize {
		return &JsonsError{
			Op:      op,
			Path:    path,
			Message: sizeLimitMessage(int64(len(result)), maxJSONSize),
			Err:     ErrSizeLimit,
		}
	}
	return nil
}

// mutationOutputMaxSize resolves the output cap for a mutation operation.
// It mirrors the no-cfg rule the mutation paths already use for CreatePaths: with no cfg the processor's baked limit applies;
// a supplied cfg REPLACES it. options is the prepareOptions-validated per-call config,
// so its value is always positive (Config.Validate resolves non-positive values to DefaultMaxJSONSize and down-clamps above-maximum values).
// effectiveEncodeMaxSize cannot be reused here —
// in the no-cfg case it would pick the shared default singleton's 100MB instead of the processor's baked limit.
func (p *Processor) mutationOutputMaxSize(options *Config, hasCfg bool) int64 {
	if hasCfg {
		return options.MaxJSONSize
	}
	return p.config.MaxJSONSize
}

// effectiveEncodeDepth resolves the Config.MaxDepth sentinel: non-positive values mean the package encoding cap (internal.MaxNestingDepth),
// matching the documented Validate rule. Every encode funnel routes MaxDepth through this helper BEFORE gating a typed-root depth pre-walk on it —
// the fast encoder's stdlib fallback for typed roots has no depth cap of its own,
// so a raw 0 reaching the gate silently disables the documented pre-walk.
// The pre-walk is not redundant belt-and-braces: it rejects up front the pure-pointer-cycle shape
// (stdlib detects it only after 1000 pointer hops with an UnsupportedValueError, and the custom
// encoder's deref loop would livelock — see validateDepthReflect)
// AND enforces the CONFIGURED MaxDepth fail-fast for the shapes
// stdlib bounds only after partial work (container-crossing cycles, deep nesting).
func effectiveEncodeDepth(maxDepth int) int {
	if maxDepth <= 0 {
		return internal.MaxNestingDepth
	}
	return maxDepth
}

// encodeConfiguredToBytes is the non-governed core of encodeWithConfigToBytes: config is already resolved (per-call cfg or the processor's baked config) and the caller holds the governed-op slot.
// Extracted so buffer-writing callers (see encodeConfiguredToBuffer) can share the exact same encode funnel.
// encodeConfiguredFull is the non-fast-path core shared by
// encodeConfiguredToBytes and encodeConfiguredToBuffer: the depth pre-walk
// (effectiveEncodeDepth — it rejects the pure-pointer-cycle shape the encoders cannot handle
// AND enforces the CONFIGURED cap fail-fast, before partial work; see validateDepthReflect)
// and the custom-encoder / stdlib dispatch.
// config is already resolved and the caller holds the governed-op slot.
// The encode error carries the funnels' shared JsonsError shape;
// the depth error passes through raw (both funnels surface it unchanged).
func (p *Processor) encodeConfiguredFull(value any, config Config, customOpts bool) ([]byte, error) {
	if err := p.validateDepth(value, effectiveEncodeDepth(config.MaxDepth), 0); err != nil {
		return nil, err
	}

	var result []byte
	var err error

	if customOpts {
		encoder := newCustomEncoder(config)
		defer encoder.close()
		result, err = encoder.encodeToBytes(value)
	} else {
		result, err = internal.MarshalJSONToBytes(value, config.Pretty, config.Prefix, config.Indent)
	}

	if err != nil {
		return nil, &JsonsError{
			Op:      "encode_with_config",
			Message: "failed to encode value",
			// Map the stdlib fallback's *json.UnsupportedValueError to the documented
			// library type — see unsupportedValueErrorFrom (route parity for errors.As).
			Err: unsupportedValueErrorFrom(err),
		}
	}
	return result, nil
}

// unsupportedValueErrorFrom rewrites the two NaN/±Inf rejections that cannot construct the library type at their source —
// the internal fast encoder's marker (import cycle) and the stdlib fallback's *json.UnsupportedValueError —
// into the documented *UnsupportedValueError, so errors.As(&UnsupportedValueError{}) succeeds on every encode route.
// The full-funnel custom-encoder route builds the type directly (encodeFloat). Message text is unchanged on all routes;
// non-matching errors (including nil) pass through untouched.
// Chain-HEAD assertions only: a *json.MarshalerError WRAPPING a stdlib UnsupportedValueError (a user MarshalJSON returning one) keeps its own class and "error calling MarshalJSON" prefix —
// only the funnels' own head-produced rejections are rewritten. Cold path: only runs when err != nil.
func unsupportedValueErrorFrom(err error) error {
	if uf, ok := err.(*internal.UnsupportedFloatError); ok {
		return &UnsupportedValueError{
			Value: reflect.ValueOf(uf.Float),
			Str:   strconv.FormatFloat(uf.Float, 'g', -1, uf.Bits),
		}
	}
	if ju, ok := err.(*json.UnsupportedValueError); ok {
		return &UnsupportedValueError{Value: ju.Value, Str: ju.Str}
	}
	return err
}

// encodeSizeLimitError is the shared MaxJSONSize-exceeded error of the encode funnels.
func encodeSizeLimitError(len, maxJSONSize int) error {
	return &JsonsError{
		Op:      "encode_with_config",
		Message: sizeLimitMessage(int64(len), int64(maxJSONSize)),
		Err:     ErrSizeLimit,
	}
}

func (p *Processor) encodeConfiguredToBytes(value any, config Config) ([]byte, error) {
	// needsCustomEncodingOpts is pure; compute once and reuse on the full-encode
	// branch below to avoid a second evaluation of the same config.
	customOpts := needsCustomEncodingOpts(config)

	// Fast path for simple types. The EscapeHTML==false case never reaches here:
	// needsCustomEncodingOpts returns true for it, so the fast path is always
	// the HTML-escaped encoding (which FastEncoder applies by post-processing).
	if !config.Pretty && !customOpts {
		if result, ok := p.fastEncodeSimpleToBytes(value, config.MaxDepth); ok {
			if maxJSONSize := p.effectiveEncodeMaxSize(config); int64(len(result)) > maxJSONSize {
				return nil, encodeSizeLimitError(len(result), int(maxJSONSize))
			}
			return result, nil
		}
	}

	result, err := p.encodeConfiguredFull(value, config, customOpts)
	if err != nil {
		return nil, err
	}

	if maxJSONSize := p.effectiveEncodeMaxSize(config); int64(len(result)) > maxJSONSize {
		return nil, encodeSizeLimitError(len(result), int(maxJSONSize))
	}

	return result, nil
}

// encodingFastPathEligible reports whether every processor encoding option that the fast encoder does NOT honor is at its default.
// SINGLE SOURCE OF TRUTH: the term set is the negation of encodingNeedsCustomBase (the shared list the encode funnels route on),
// so a new encoding-affecting config knob is added in ONE place —
// the former hand-synced copy drifted once already (the MaxDepth=0 fast-path gate, an earlier hardening round).
// Pretty/Indent/Prefix are handled by the caller's enc.indent/enc.prefix check plus !Pretty here.
// FloatTruncate deliberately ABSENT below: it is a modifier of FloatPrecision and does nothing when that is at its default —
// every configuration where it has an effect already fails the FloatPrecision < 0 term inside encodingNeedsCustomBase.
// PreserveNumbers deliberately ABSENT: it shapes DECODE routing (needsCustomEncodingOpts adds it for the encode funnels' Number-normalization split);
// the Encoder.Encode fast path predates that routing and its pinned behavior does not re-route on PreserveNumbers.
func encodingFastPathEligible(cfg *Config) bool {
	return !cfg.Pretty && !encodingNeedsCustomBase(*cfg)
}

// isJSONNativeValue reports whether the value is a type the fast encoder handles without full custom-encoder routing.
// Note json.Number / Number do NOT hit a dedicated fast-encoder case —
// Number takes the registered raw-literal path in EncodeValue's default branch (raw-literal registration),
// json.Number its own verbatim case; neither applies the depth cap.
//
// MAINTENANCE: keep this leaf TYPE set in lockstep with encodeValue's leaf KIND switch (below in this file) — see the note there.
func isJSONNativeValue(value any) bool {
	switch value.(type) {
	case nil, bool, float64, string, json.Number, Number,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64, float32,
		map[string]any, []any:
		return true
	}
	return false
}

// fastEncodeSimpleToBytes encodes simple types directly to []byte,
// avoiding a []byte -> string -> []byte round-trip when the caller needs bytes (encodeConfiguredToBytes fast path, Marshal).
// Output is always HTML-escaped, matching encoding/json. Returns (nil, false) if the value needs the full encoder.
//
// fastEncodeSimpleCore runs the pooled fast encoder for a fast-path-eligible value and hands the caller the ENCODER (its output view is valid only until PutEncoder) plus the HTML-fixup flag —
// the two wrappers own the destination and the pool return: one clones (append(nil, data...) compiles to a single memmove),
// the other writes straight into the caller's buffer, so the per-item clone the buffer variant avoids is not paid twice.
//
// Depth contract: maxDepth is Config.MaxDepth;
// non-positive values are normalized to the package default by effectiveEncodeDepth
// BEFORE the typed-root gate (a raw 0 would skip the pre-walk
// and reach the encoder's stdlib fallback below its own depth budget — the fast-path twin of the CR1 regression).
// Typed (non-JSON-native) roots are depth-pre-walked here so the rejection surfaces the full
// path's ErrDepthLimit taxonomy; typed values NESTED inside a JSON-native root
// (e.g. map[string]any{"x": deepStructChain}) are bounded one layer down, by the fast
// encoder's own encodeSlow pre-walk against the remaining native-depth budget.
func (p *Processor) fastEncodeSimpleCore(value any, maxDepth int) (encoder *internal.FastEncoder, fixupNeeded bool, ok bool) {
	maxDepth = effectiveEncodeDepth(maxDepth)
	if !isJSONNativeValue(value) {
		if err := p.validateDepth(value, maxDepth, 0); err != nil {
			// Return false: the full path re-runs validateDepth and surfaces
			// the proper typed error.
			return nil, false, false
		}
	}

	encoder = internal.GetEncoder()
	encoder.SetMaxEncodeDepth(maxDepth)
	// The fast path only runs when EscapeHTML is on (needsCustomEncodingOpts
	// gate): fuse the HTML escape into the encode pass — the caller-side
	// NeedsHTMLEscapeBytes scan + HTMLEscapeBytes re-copy disappear.
	encoder.SetHTMLEscape(true)

	if err := encoder.EncodeValue(value); err != nil {
		internal.PutEncoder(encoder)
		return nil, false, false
	}
	return encoder, encoder.HTMLFixupNeeded(), true
}

// fastEncodeSimpleToBytes is fastEncodeSimpleCore cloning the output into a fresh []byte.
// PERFORMANCE: Uses append(nil, data...) which is optimized by the compiler into a single allocation (runtime.memmove) without the explicit make+copy.
func (p *Processor) fastEncodeSimpleToBytes(value any, maxDepth int) ([]byte, bool) {
	encoder, fixupNeeded, ok := p.fastEncodeSimpleCore(value, maxDepth)
	if !ok {
		return nil, false
	}
	defer internal.PutEncoder(encoder)

	data := encoder.Bytes()
	// Rare fixup: a json.RawMessage carried raw HTML bytes — fused string escaping cannot cover
	// it, so run the whole-output post-pass. The buffer copy owns its memory (fresh allocation),
	// keeping the result safe to zero-copy convert upstream.
	if fixupNeeded {
		var buf bytes.Buffer
		buf.Grow(len(data) + 16)
		internal.HTMLEscapeBytesTo(&buf, data)
		return buf.Bytes(), true
	}

	return append([]byte(nil), data...), true
}

// fastEncodeSimpleToBuffer is fastEncodeSimpleToBytes writing into dst instead of returning a fresh []byte: the pooled encoder's output is copied straight into the caller's accumulation buffer,
// so the per-item clone allocation (and its memmove) disappears. Eligibility, depth handling,
// and the (nil, false)-style fallback contract are identical to fastEncodeSimpleToBytes.
func (p *Processor) fastEncodeSimpleToBuffer(value any, maxDepth int, dst *bytes.Buffer) bool {
	encoder, fixupNeeded, ok := p.fastEncodeSimpleCore(value, maxDepth)
	if !ok {
		return false
	}
	defer internal.PutEncoder(encoder)

	data := encoder.Bytes()
	// Rare fixup: a json.RawMessage carried raw HTML bytes — see fastEncodeSimpleToBytes.
	if fixupNeeded {
		internal.HTMLEscapeBytesTo(dst, data)
		return true
	}
	dst.Write(data)
	return true
}

// encodeConfiguredToBuffer appends the JSON encoding of value to dst — the buffer-writing counterpart of encodeConfiguredToBytes,
// used by ToJSONL so a batch of items is encoded into one shared output buffer instead of one transient []byte per item.
// Funnel parity with encodeConfiguredToBytes: same fast-path eligibility, same depth validation,
// same custom-opts fallback, and the same per-item MaxJSONSize enforcement (measured on the bytes appended for this item).
// Callers must already hold the governed-op slot — this helper never acquires governance itself.
func (p *Processor) encodeConfiguredToBuffer(value any, config Config, dst *bytes.Buffer) error {
	start := dst.Len()
	// Resolve the effective per-item cap once (per-call cfg
	// wins, else the processor's baked limit).
	maxJSONSize := p.effectiveEncodeMaxSize(config)

	// needsCustomEncodingOpts is pure; compute once and reuse on the full-encode
	// branch below to avoid a second evaluation of the same config.
	customOpts := needsCustomEncodingOpts(config)

	// Fast path for simple types (see encodeConfiguredToBytes; the EscapeHTML==false case never
	// reaches here for the same reasons).
	if !config.Pretty && !customOpts {
		if p.fastEncodeSimpleToBuffer(value, config.MaxDepth, dst) {
			return p.checkEncodedBufferSize(dst, start, maxJSONSize)
		}
	}

	result, err := p.encodeConfiguredFull(value, config, customOpts)
	if err != nil {
		return err
	}

	dst.Write(result)
	return p.checkEncodedBufferSize(dst, start, maxJSONSize)
}

// checkEncodedBufferSize enforces the per-item MaxJSONSize bound for buffer-accumulated encodings: written is the number of bytes appended to dst since start.
// maxJSONSize is the caller-resolved effective cap (effectiveEncodeMaxSize),
// mirroring the size check encodeConfiguredToBytes applies to its returned []byte, including the error shape.
func (p *Processor) checkEncodedBufferSize(dst *bytes.Buffer, start int, maxJSONSize int64) error {
	if n := int64(dst.Len() - start); n > maxJSONSize {
		return &JsonsError{
			Op:      "encode_with_config",
			Message: sizeLimitMessage(n, maxJSONSize),
			Err:     ErrSizeLimit,
		}
	}
	return nil
}

// EncodePretty converts any Go value to pretty-formatted JSON string.
// This is a convenience method that matches the package-level EncodePretty signature.
//
// Errors: see Encode.
func (p *Processor) EncodePretty(value any, cfg ...Config) (string, error) {
	// NIL/CLOSED SAFETY: the no-cfg branch reads p.config in this frame — checkClosed
	// first, or a nil receiver panics before p.Encode's own guard is reached.
	if err := p.checkClosed(); err != nil {
		return "", err
	}
	var config Config
	if len(cfg) > 0 {
		// Caller-supplied cfg passes through unchanged (EncodePretty does not
		// force Pretty on an explicit cfg).
		config = cfg[0]
	} else {
		// No-cfg: the processor's baked configuration with Pretty forced.
		// For a default processor this is byte-identical to PrettyConfig():
		// DefaultConfig sets Indent "  ".
		config = p.config
		config.Pretty = true
	}
	return p.Encode(value, config)
}

// customEncoder provides advanced JSON encoding with configurable options
type customEncoder struct {
	config *Config
	// validatedEscapes is config.CustomEscapes filtered through the write-time safety predicate ONCE per encoder session (newCustomEncoder → validEscapeReplacement):
	// entries that would break JSON validity or the HTML/line-separator output contract are omitted,
	// so escapeRune consults a pre-approved map with zero per-call re-validation. nil when CustomEscapes is nil/empty or every entry was filtered.
	validatedEscapes map[rune]string
	buffer           *bytes.Buffer
	// scratch holds MarshalJSON compaction (writeMarshalerJSON);
	// a value field so the marshaler path allocates once per encoder instead of per value.
	scratch bytes.Buffer
	depth   int
}

// newCustomEncoder creates a new custom encoder with the given configuration
func newCustomEncoder(config Config) *customEncoder {
	e := &customEncoder{
		config: &config,
		buffer: getEncoderBuffer(),
		depth:  0,
	}
	if len(config.CustomEscapes) > 0 {
		valid := make(map[rune]string, len(config.CustomEscapes))
		for r, replacement := range config.CustomEscapes {
			// Same key-side floor as Config.Validate: a mapping for '"', '\' or a control
			// rune would emit a string that is not valid JSON.
			if r < 0x20 || r == '"' || r == '\\' {
				continue
			}
			if validEscapeReplacement(replacement) {
				valid[r] = replacement
			}
		}
		if len(valid) > 0 {
			e.validatedEscapes = valid
		}
	}
	return e
}

// close releases the encoder's buffers back to the pool
func (e *customEncoder) close() {
	if e.buffer != nil {
		putEncoderBuffer(e.buffer)
		e.buffer = nil
	}
	e.scratch.Reset()
}

// encode encodes the given value to JSON string using custom options.
// Called live by Processor.Parse's PreserveNumbers re-encode step (path.go);
// encodeToBytes is the []byte form used by the encode funnel.
func (e *customEncoder) encode(value any) (string, error) {
	e.buffer.Reset()
	e.depth = 0

	if err := e.encodeValue(value); err != nil {
		return "", err
	}

	return e.buffer.String(), nil
}

// encodeToBytes encodes the given value to JSON bytes using custom options.
// PERFORMANCE: Returns []byte directly to avoid string round-trip when caller needs bytes.
func (e *customEncoder) encodeToBytes(value any) ([]byte, error) {
	e.buffer.Reset()
	e.depth = 0

	if err := e.encodeValue(value); err != nil {
		return nil, err
	}

	// Copy buffer contents to avoid aliasing with pooled buffer
	result := make([]byte, e.buffer.Len())
	copy(result, e.buffer.Bytes())
	return result, nil
}

// marshalerType / textMarshalerType are the reflect Types of the marshaler and encoding.TextMarshaler interfaces,
// used to detect pointer-receiver methods.
var (
	marshalerType     = reflect.TypeFor[marshaler]()
	textMarshalerType = reflect.TypeFor[encoding.TextMarshaler]()
)

// addressablePointer returns a pointer to an addressable form of v: v's own address when it is addressable,
// otherwise a pointer to a fresh copy. This lets customEncoder call pointer-receiver MarshalJSON/MarshalText methods,
// matching encoding/json (which marshals the addressable form).
// The boxed-any round-trip through encodeValue otherwise loses addressability.
func addressablePointer(v reflect.Value) reflect.Value {
	if v.CanAddr() {
		return v.Addr()
	}
	ptr := reflect.New(v.Type())
	ptr.Elem().Set(v)
	return ptr
}

// callMarshalerSafe invokes a user-implemented MarshalJSON/MarshalText method,
// converting a panic inside the implementation into the returned error. The customEncoder funnel calls these methods directly,
// so without this guard a panicking implementation crashes the caller through every customOpts encode entry (Marshal/Encode/EncodePretty) —
// below stdlib parity, where json.Marshal surfaces marshaler panics as a MarshalerError.
// Mirrors the library's other user-extension-point guards (hooks, CustomPathParser, iteration callbacks), which catch all panics.
func callMarshalerSafe(call func() ([]byte, error)) (data []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			data = nil
			// newClassifiedPanicError (not bare fmt.Errorf): the panic value can embed caller
			// data — classify so SafeError renders statically (Error() text unchanged).
			err = newClassifiedPanicError(fmt.Sprintf("panic: %v", r))
		}
	}()
	return call()
}

// marshalStdSafe / marshalIndentStdSafe / unmarshalStdSafe wrap the stdlib Marshal/Unmarshal calls whose argument graph can contain user-implemented (Un)MarshalJSON/(Un)MarshalText methods.
// On json/v2-backed toolchains stdlib RE-PANICS a panic raised inside such a method (v1 converted it to a MarshalerError),
// so without these guards a misbehaving implementation crashes the caller through the public API.
// Only call paths that can carry user types are routed through them;
// decoding into *any (parse products only) stays on the raw stdlib calls. The non-panic path is untouched.
//
// The encode pair lives in internal (MarshalStdSafe/MarshalIndentStdSafe, also used by internal.MarshalJSONToBytes);
// only the decode counterpart has no internal caller, so it stays here. A json/v2-toolchain fix must keep both sides in sync.
func marshalStdSafe(v any) (data []byte, err error) {
	return internal.MarshalStdSafe(v)
}

// marshalIndentStdSafe is marshalStdSafe for the indented form (see above).
func marshalIndentStdSafe(v any, prefix, indent string) (data []byte, err error) {
	return internal.MarshalIndentStdSafe(v, prefix, indent)
}

// unmarshalStdSafe is the decode-side counterpart of marshalStdSafe: a panic inside a user UnmarshalJSON/UnmarshalText is converted to an error.
func unmarshalStdSafe(data []byte, v any) (err error) {
	defer func() {
		if r := recover(); r != nil {
			// newClassifiedPanicError: same classification as the encode pair — a user
			// UnmarshalJSON panic value can embed caller data (Error() text unchanged).
			err = newClassifiedPanicError(fmt.Sprintf("json: error decoding into %T: panic: %v", v, r))
		}
	}()
	return json.Unmarshal(data, v)
}

// writeMarshalerJSON embeds a MarshalJSON payload the way encoding/json does: stdlib pipes marshaler output through compact(),
// so pre-formatted/indented marshaler output is flattened, <>& and U+2028/29 are escaped when EscapeHTML is on,
// and invalid JSON fails with a MarshalerError instead of silently corrupting the surrounding document.
// In Pretty mode the compacted payload is then re-indented to the CURRENT position (contents at
// depth+1, closing brace at depth) — stdlib Encoder's final Indent pass re-indents marshaler
// payloads to the document shape, so emitting them compact broke that documented-parity contract.
func (e *customEncoder) writeMarshalerJSON(data []byte, typ reflect.Type, sourceFunc string) error {
	e.scratch.Reset()
	if err := json.Compact(&e.scratch, data); err != nil {
		return &MarshalerError{
			Type:       typ,
			Err:        err,
			sourceFunc: sourceFunc,
		}
	}
	out := e.scratch.Bytes()
	if e.config.Pretty && e.config.Indent != "" {
		// json.Indent inserts the prefix after each newline and the indent unit after the
		// prefix: with linePrefix = Prefix + Indent×depth the payload's contents land on
		// depth+1 lines and its closing brace on a depth line — byte-shape identical to
		// what writeIndent produces for sibling lines. e.depth is the contents depth of
		// the container the value sits in (0 at the root), matching every call site.
		var indented bytes.Buffer
		linePrefix := e.config.Prefix + strings.Repeat(e.config.Indent, e.depth)
		if err := json.Indent(&indented, out, linePrefix, e.config.Indent); err != nil {
			return &MarshalerError{
				Type:       typ,
				Err:        err,
				sourceFunc: sourceFunc,
			}
		}
		out = indented.Bytes()
	}
	if e.config.EscapeHTML && internal.NeedsHTMLEscapeBytes(out) {
		// Write-then-Put: the Write copies before the buffer is returned to the pool.
		// NeedsHTMLEscapeBytes implies len(out) > 0, so HTMLEscapeBytes cannot return the
		// empty-input caller alias that PutHTMLEscapeBytes must reject — every result here
		// is a poolable fresh buffer (HTMLEscapeBytes contract).
		escaped := internal.HTMLEscapeBytes(out)
		e.buffer.Write(escaped)
		internal.PutHTMLEscapeBytes(escaped)
		return nil
	}
	e.buffer.Write(out)
	return nil
}

// encodeValue encodes any value recursively
func (e *customEncoder) encodeValue(value any) error {
	if value == nil {
		e.buffer.WriteString("null")
		return nil
	}

	v := reflect.ValueOf(value)

	// Handle pointers. The deref loop is bounded by maxPointerHops: a cyclic pure-pointer
	// chain (type L *L; *a = &b; *b = &a) never becomes nil and would otherwise spin here
	// forever at full CPU (a livelock no recover() can intercept). validateDepth rejects
	// cycles before encoding, but this loop is the last line of defense for paths that
	// bypass the pre-walk.
	hops := 0
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			e.buffer.WriteString("null")
			return nil
		}
		hops++
		if hops > maxPointerHops {
			return &JsonsError{
				Op:      "custom_encode",
				Message: fmt.Sprintf("pointer chain exceeds %d consecutive dereferences (possible reference cycle)", maxPointerHops),
				Err:     ErrDepthLimit,
			}
		}
		v = v.Elem()
	}

	// Handle json.Number and the library's Number BEFORE the Marshaler checks: Number.MarshalJSON
	// makes the value satisfy the marshaler interface, which would bypass
	// the PreserveNumbers=false normalization below and change this encoder's behavior
	// for mixed-config round-trips. Assert on the DEREFERENCED v as well — the deref loop
	// above unwraps *json.Number, so the pointer form must be tested here too or it falls
	// to the string-kind branch.
	if jsonNum, ok := value.(json.Number); ok {
		return e.encodeJSONNumber(jsonNum)
	}
	if num, ok := value.(Number); ok {
		return e.encodeJSONNumber(json.Number(num))
	}
	// Defensive (not dead): v is invalid exactly when value is nil, which returned above —
	// but the deref loop between them makes the invariant non-local, so the guard stays.
	if v.IsValid() {
		if jsonNum, ok := v.Interface().(json.Number); ok {
			return e.encodeJSONNumber(jsonNum)
		}
		if num, ok := v.Interface().(Number); ok {
			return e.encodeJSONNumber(json.Number(num))
		}
	}

	// Check if the value implements json.Marshaler (value-receiver) first.
	if marshaler, ok := value.(marshaler); ok {
		data, err := callMarshalerSafe(marshaler.MarshalJSON)
		if err != nil {
			return &MarshalerError{
				Type:       reflect.TypeOf(value),
				Err:        err,
				sourceFunc: "MarshalJSON",
			}
		}
		return e.writeMarshalerJSON(data, reflect.TypeOf(value), "MarshalJSON")
	}
	// Pointer-receiver MarshalJSON on an addressable value (encoding/json calls it
	// on the addressable form). v is non-addressable here, so detect the method via the pointer
	// type and invoke on an addressable copy.
	//
	// KNOWN LIMITATION: for a NON-addressable root value whose
	// type implements MarshalJSON only on the POINTER receiver, encoding/json
	// does NOT call the method at all — newTypeEncoder selects the addressable
	// form only for struct fields/slice elements, and a boxed root value falls
	// through to plain struct encoding. This encoder calls it on a fresh copy,
	// so such values encode differently here than under stdlib (and any state
	// the method mutates does not persist). Matching stdlib exactly would drop
	// what is usually the user's intent, so the divergence is documented rather
	// than changed; it only applies to values that reach this custom encoder.
	if v.IsValid() && v.CanInterface() && reflect.PointerTo(v.Type()).Implements(marshalerType) {
		if m, ok := addressablePointer(v).Interface().(marshaler); ok {
			data, err := callMarshalerSafe(m.MarshalJSON)
			if err != nil {
				return &MarshalerError{
					Type:       reflect.TypeOf(value),
					Err:        err,
					sourceFunc: "MarshalJSON",
				}
			}
			return e.writeMarshalerJSON(data, reflect.TypeOf(value), "MarshalJSON")
		}
	}

	// Check if the value implements encoding.TextMarshaler (value-receiver)
	if textMarshaler, ok := value.(encoding.TextMarshaler); ok {
		text, err := callMarshalerSafe(textMarshaler.MarshalText)
		if err != nil {
			return &MarshalerError{
				Type:       reflect.TypeOf(value),
				Err:        err,
				sourceFunc: "MarshalText",
			}
		}
		return e.encodeString(string(text))
	}
	// Pointer-receiver MarshalText on an addressable value (same rationale).
	if v.IsValid() && v.CanInterface() && reflect.PointerTo(v.Type()).Implements(textMarshalerType) {
		if m, ok := addressablePointer(v).Interface().(encoding.TextMarshaler); ok {
			text, err := callMarshalerSafe(m.MarshalText)
			if err != nil {
				return &MarshalerError{
					Type:       reflect.TypeOf(value),
					Err:        err,
					sourceFunc: "MarshalText",
				}
			}
			return e.encodeString(string(text))
		}
	}

	// (No time.Time special case: time.Time implements MarshalJSON with a value receiver,
	// so the marshaler checks above always handle it first.)

	switch v.Kind() {
	// MAINTENANCE: the leaf KIND set here must stay a superset of the leaf TYPE set in
	// isJSONNativeValue (above in this file) — a type the fast path claims native but this
	// switch cannot encode would route to an unhandled kind. Add new leaf types to both.
	case reflect.Bool:
		if v.Bool() {
			e.buffer.WriteString("true")
		} else {
			e.buffer.WriteString("false")
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		e.buffer.WriteString(strconv.FormatInt(v.Int(), 10))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		e.buffer.WriteString(strconv.FormatUint(v.Uint(), 10))
	case reflect.Float32, reflect.Float64:
		return e.encodeFloat(v.Float(), v.Type().Bits())
	case reflect.String:
		return e.encodeString(v.String())
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			// encoding/json emits null for a nil []byte ("" only for a non-nil empty slice) —
			// parity with encodeArray's nil guard below and the fast encoder's pinned behavior,
			// so both encode routes agree regardless of which config options select them.
			if v.IsNil() {
				e.buffer.WriteString("null")
				return nil
			}
			// encoding/json encodes []byte as a base64 string. Arrays ([N]byte) are intentionally
			// NOT base64'd — stdlib only special-cases slices.
			return e.encodeString(base64.StdEncoding.EncodeToString(v.Bytes()))
		}
		return e.encodeArray(v)
	case reflect.Array:
		return e.encodeArray(v)
	case reflect.Map:
		return e.encodeMap(v)
	case reflect.Struct:
		return e.encodeStruct(v)
	default:
		// Fallback to standard JSON encoding (value may carry a panicking user marshaler —
		// see marshalStdSafe)
		data, err := marshalStdSafe(value)
		if err != nil {
			return err
		}
		e.buffer.Write(data)
	}

	return nil
}

// encodeJSONNumber encodes json.Number while preserving original format
func (e *customEncoder) encodeJSONNumber(num json.Number) error {
	numStr := string(num)

	// SECURITY: same guard as the fast encoder — an invalid literal (e.g.
	// "1_0") must not be written verbatim, which would emit invalid JSON
	// with a nil error.
	if !internal.IsValidJSONNumber(numStr) {
		return fmt.Errorf("invalid json.Number: %s", numStr)
	}

	// If PreserveNumbers is enabled, keep the original string representation
	if e.config.PreserveNumbers {
		e.buffer.WriteString(numStr)
		return nil
	}

	// Otherwise, try to convert to appropriate Go type
	// Check if it's an integer (no decimal point and no scientific notation)
	if !strings.Contains(numStr, ".") && !strings.ContainsAny(numStr, "eE") {
		if i, err := num.Int64(); err == nil {
			e.buffer.WriteString(strconv.FormatInt(i, 10))
			return nil
		}
		// Integral-form literal that overflows int64: emit it verbatim. Rounding through
		// float64 would silently CHANGE THE VALUE (99999999999999999999 becomes
		// 100000000000000000000) — a data-integrity defect for finance payloads. The literal
		// already passed IsValidJSONNumber above, so it is valid JSON, and the fast path
		// emits it verbatim too (see doc.go's number-form note).
		e.buffer.WriteString(numStr)
		return nil
	}

	// Float format
	if f, err := num.Float64(); err == nil {
		// SECURITY (data integrity): strconv.ParseFloat reports UNDERFLOW as (±0, nil) —
		// no ErrRange — so the error fallback below never fires and a non-zero literal
		// ("1e-700") would silently encode as "0". Collapse-to-zero is a VALUE change the
		// decode side cannot undo; emit the literal verbatim (the fast path and the
		// int64-overflow arm above do the same). Literals whose double conversion is
		// value-faithful keep the documented custom-route normalization.
		if f == 0 && literalHasNonZeroDigit(numStr) {
			e.buffer.WriteString(numStr)
			return nil
		}
		return e.encodeFloat(f, 64)
	}

	// Fallback: use original string
	e.buffer.WriteString(numStr)
	return nil
}

// literalHasNonZeroDigit reports whether the numeric literal contains any digit 1-9 —
// whether it denotes a non-zero value ("0", "0.0", "-0e100" are zero; "1e-700" is not).
// Callers run IsValidJSONNumber first, so only digits and . e E + - appear.
func literalHasNonZeroDigit(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= '1' && s[i] <= '9' {
			return true
		}
	}
	return false
}

func (e *customEncoder) encodeFloat(f float64, bits int) error {
	// Reject non-finite values: NaN/Inf are not representable in JSON. encoding/json
	// returns UnsupportedValueError for these; emit the DOCUMENTED library type directly
	// so errors.As(&UnsupportedValueError{}) is stable on this route like every other —
	// and never write an invalid "NaN"/"+Inf" token (truncateFloat in particular would
	// otherwise produce garbage like "NaN.000000").
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return &UnsupportedValueError{
			Value: reflect.ValueOf(f),
			Str:   strconv.FormatFloat(f, 'g', -1, bits),
		}
	}
	if e.config.FloatPrecision >= 0 {
		if e.config.FloatTruncate {
			// Truncate mode: format with higher precision then truncate
			formatted := e.truncateFloat(f, e.config.FloatPrecision, bits)
			e.buffer.WriteString(formatted)
			return nil
		}
		// Default: round using standard FormatFloat
		formatted := strconv.FormatFloat(f, 'f', e.config.FloatPrecision, bits)
		e.buffer.WriteString(formatted)
		return nil
	}

	// Default precision: route through AppendJSONFloat, which matches
	// encoding/json's floatEncoder exactly for all magnitudes — it uses 'e'
	// format for |f| < 1e-6 or |f| >= 1e21 and 'f' otherwise.
	b := internal.AppendJSONFloat(nil, f, bits)
	e.buffer.Write(b)
	return nil
}

// truncateFloat truncates a float to the specified precision without rounding
func (e *customEncoder) truncateFloat(f float64, precision int, bits int) string {
	// Format with high precision to get all digits
	formatted := strconv.FormatFloat(f, 'f', 20, bits)

	// Find decimal point
	dotIdx := strings.Index(formatted, ".")
	if dotIdx == -1 {
		// No decimal point, add trailing zeros if precision > 0
		if precision > 0 {
			return formatted + "." + strings.Repeat("0", precision)
		}
		return formatted
	}

	// Calculate how many digits after decimal
	afterDot := len(formatted) - dotIdx - 1

	if precision == 0 {
		// Return only integer part
		return formatted[:dotIdx]
	}

	if afterDot <= precision {
		// Need to pad with zeros
		return formatted + strings.Repeat("0", precision-afterDot)
	}

	// Truncate to desired precision (simply cut off extra digits)
	return formatted[:dotIdx+1+precision]
}

func (e *customEncoder) encodeString(s string) error {
	e.buffer.WriteByte('"')

	if e.config.DisableEscaping {
		for i := 0; i < len(s); i++ {
			b := s[i]
			switch b {
			case '"':
				e.buffer.WriteString(`\"`)
			case '\\':
				e.buffer.WriteString(`\\`)
			default:
				if b < 0x20 {
					// Control characters stay escaped even under DisableEscaping — a raw <0x20
					// byte inside a string literal makes the output invalid JSON (RFC 8259 §7)
					// while Encode still returned nil. DisableEscaping opts out of OPTIONAL
					// escapes, not out of well-formedness.
					e.writeUnicodeEscape(rune(b))
					continue
				}
				if b < 0x80 {
					e.buffer.WriteByte(b)
				} else {
					r, size := utf8.DecodeRuneInString(s[i:])
					if r == utf8.RuneError && size == 1 {
						// Invalid UTF-8 emits the literal escape text � on every route of
						// this library. TOOLCHAIN NOTE: on json/v2-backed toolchains stdlib
						// instead emits the raw UTF-8 encoding of U+FFFD, so a struct root
						// marshaled through the stdlib fallback diverges byte-wise from
						// library-native routes (decoded VALUE is identical either way).
						// The escape text is kept for v1 output stability.
						e.buffer.WriteString(internal.EscReplacement)
						i += size - 1
						continue
					}
					// U+2028/U+2029 stay escaped even under DisableEscaping — both the escaping
					// branch, the fast encoder, and stdlib (even with SetEscapeHTML(false))
					// escape them unconditionally (line separators break JavaScript evaluation),
					// and the CHANGES.md contract says "every output path". Check
					// BEFORE WriteRune — emitting both the rune
					// and the escape would double-write.
					if r == 0x2028 {
						e.buffer.WriteString(internal.EscLineSep)
						i += size - 1
						continue
					}
					if r == 0x2029 {
						e.buffer.WriteString(internal.EscParaSep)
						i += size - 1
						continue
					}
					e.buffer.WriteRune(r)
					i += size - 1
				}
			}
		}
	} else {
		// Byte-level iteration: ranging over the string would decode invalid
		// UTF-8 bytes to U+FFFD before we can see them, so input validation
		// could never fire and the raw EF BF BD encoding would be written where
		// encoding/json writes the 6-character escape text (backslash u f f f d).
		for i := 0; i < len(s); i++ {
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && size == 1 {
				// Invalid UTF-8 byte. Note: encoding intentionally does
				// not reject here (documented behavior — see the invalid-UTF-8
				// coverage test); emit stdlib's 6-character escape text
				// instead of the raw U+FFFD encoding. TOOLCHAIN NOTE: this
				// parity holds on json/v1 toolchains — json/v2-backed stdlib
				// emits the raw bytes (see the sibling note above).
				e.buffer.WriteString(internal.EscReplacement)
				continue
			}
			if err := e.escapeRune(r); err != nil {
				return err
			}
			i += size - 1
		}
	}

	e.buffer.WriteByte('"')
	return nil
}

// writeUnicodeEscape writes \uXXXX directly to buffer, avoiding fmt.Fprintf overhead.
// PERFORMANCE: ~10-50x faster than fmt.Fprintf for Unicode escapes.
func (e *customEncoder) writeUnicodeEscape(r rune) {
	// Non-BMP code points (r > 0xFFFF, e.g. emoji) cannot fit in a single
	// \uXXXX escape. Emit a UTF-16 surrogate pair instead — matching
	// encoding/json and RFC 8259 §7.
	if r > 0xFFFF {
		r1, r2 := utf16.EncodeRune(r)
		e.writeUnicodeEscape(r1)
		e.writeUnicodeEscape(r2)
		return
	}
	var buf [6]byte
	buf[0] = '\\'
	buf[1] = 'u'
	buf[2] = internal.HexDigits[(r>>12)&0xF]
	buf[3] = internal.HexDigits[(r>>8)&0xF]
	buf[4] = internal.HexDigits[(r>>4)&0xF]
	buf[5] = internal.HexDigits[r&0xF]
	e.buffer.Write(buf[:])
}

func (e *customEncoder) escapeRune(r rune) error {
	// validatedEscapes carries only entries that passed the write-time safety predicate at
	// newCustomEncoder (validEscapeReplacement — JSON-validity floor plus the HTML-significant,
	// raw-U+2028/U+2029 and invalid-UTF-8 output-contract filters). A hand-built Config that
	// skipped Validate is filtered there, so this branch needs no per-call re-validation: any
	// rune absent from the map falls back to the standard escape below.
	if r >= 0x20 && r != '"' && r != '\\' && e.validatedEscapes != nil {
		if escape, exists := e.validatedEscapes[r]; exists {
			e.buffer.WriteString(escape)
			return nil
		}
	}

	switch r {
	case '"':
		e.buffer.WriteString(`\"`)
	case '\\':
		e.buffer.WriteString(`\\`)
	case '\b':
		e.buffer.WriteString(`\b`)
	case '\f':
		e.buffer.WriteString(`\f`)
	case '\n':
		if e.config.EscapeNewlines {
			e.buffer.WriteString(`\n`)
		} else {
			e.buffer.WriteRune(r)
		}
	case '\r':
		e.buffer.WriteString(`\r`)
	case '\t':
		if e.config.EscapeTabs {
			e.buffer.WriteString(`\t`)
		} else {
			e.buffer.WriteRune(r)
		}
	case '/':
		if e.config.EscapeSlash {
			e.buffer.WriteString(`\/`)
		} else {
			e.buffer.WriteRune(r)
		}
	case 0x2028, 0x2029:
		// U+2028/U+2029 are valid JSON but terminate lines in JavaScript; encoding/json escapes
		// them UNCONDITIONALLY — even under SetEscapeHTML(false) — because emitting them raw
		// reintroduces the JSONP line-termination risk (see encoding/json encode.go: "It is valid
		// JSON to escape them, so we do so unconditionally").
		e.writeUnicodeEscape(r)
	default:
		if r < 0x20 {
			e.writeUnicodeEscape(r)
		} else if e.config.EscapeHTML && (r == '<' || r == '>' || r == '&') {
			e.writeUnicodeEscape(r)
		} else if e.config.EscapeUnicode && r > 0x7F {
			e.writeUnicodeEscape(r)
		} else {
			e.buffer.WriteRune(r)
		}
	}

	return nil
}

// enterEncodeDepth increments the custom encoder's nesting depth and rejects values past the configured cap —
// the counterpart of the fast encoder's enterContainer, and the same container-counting convention as validateDepth: root = 1,
// leaves occupy no level.
// MaxDepth=0 falls back to the package cap (without a bound a self-referencing value would crash the process with an unrecoverable stack overflow).
func (e *customEncoder) enterEncodeDepth() error {
	e.depth++
	limit := e.config.MaxDepth
	if limit <= 0 {
		limit = internal.MaxNestingDepth
	}
	if level := e.depth; level > limit {
		e.depth--
		return &JsonsError{
			Op:      "custom_encode",
			Message: fmt.Sprintf("encoding depth %d exceeds maximum %d", level, limit),
			Err:     ErrDepthLimit,
		}
	}
	return nil
}

func (e *customEncoder) encodeArray(v reflect.Value) error {
	// encoding/json emits null for a nil slice (distinct from [] for an empty
	// non-nil slice). Match that so callers can distinguish "absent" from "empty".
	// IsNil is only legal for slice-carrying kinds; both Slice and fixed-size
	// Array route here, and calling IsNil on an Array kind panics.
	if v.Kind() == reflect.Slice && v.IsNil() {
		e.buffer.WriteString("null")
		return nil
	}
	e.buffer.WriteByte('[')
	if err := e.enterEncodeDepth(); err != nil {
		return err
	}

	length := v.Len()
	for i := range length {
		if i > 0 {
			e.buffer.WriteByte(',')
		}

		if e.config.Pretty {
			e.writeIndent()
		}

		if err := e.encodeValue(v.Index(i).Interface()); err != nil {
			return err
		}
	}

	e.depth--
	if e.config.Pretty && length > 0 {
		e.writeIndent()
	}
	e.buffer.WriteByte(']')

	return nil
}

// formatMapKey renders a map key as the JSON property name encoding/json would use: string-kind keys verbatim,
// integer kinds in decimal, interface keys by their element, and TextMarshaler via its text form.
// DOCUMENTED DIVERGENCE from encoding/json: bool keys render as true/false (the stdlib map-key
// encoder accepts only string/int/uint/TextMarshaler kinds and errors a bool-keyed map with
// UnsupportedTypeError — this library's acceptance is a pinned extension); resolved-key
// duplicates are rejected on the same post-sort collision the stdlib detects.
// reflect.Value.String() cannot be used — for any non-String kind it returns the "<T Value>" placeholder,
// which destroys every non-string key (map[int]string{1,2} → two identical "<int Value>" keys).
// Key kinds both encoders reject (floats, complex, ...) surface as UnsupportedTypeError instead of a placeholder name.
func formatMapKey(k reflect.Value) (string, error) {
	origType := k.Type() // captured before Elem: a nil interface key has no element type
	if k.Kind() == reflect.Interface {
		k = k.Elem()
	}
	if !k.IsValid() {
		// nil interface key (e.g. map[any]any{nil: ...}): Elem() yields the zero Value and
		// the CanInterface call below would panic into the internal-panic fallback. stdlib
		// rejects non-string member names with UnsupportedTypeError — route there instead.
		return "", &UnsupportedTypeError{Type: origType}
	}
	switch k.Kind() {
	case reflect.String:
		return k.String(), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(k.Int(), 10), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(k.Uint(), 10), nil
	case reflect.Bool:
		if k.Bool() {
			return "true", nil
		}
		return "false", nil
	}
	if k.CanInterface() {
		if tm, ok := k.Interface().(encoding.TextMarshaler); ok {
			// Same panic guard as the encodeValue marshaler sites — and the same error
			// contract: a failing MarshalText surfaces as a MarshalerError, it does not
			// degrade into a placeholder key that would silently enter downstream data.
			text, err := callMarshalerSafe(tm.MarshalText)
			if err != nil {
				return "", &MarshalerError{Type: k.Type(), Err: err, sourceFunc: "MarshalText"}
			}
			return string(text), nil
		}
	}
	// Exotic key kinds (floats, complex...) — encoding/json rejects the map outright with
	// UnsupportedTypeError; match that instead of emitting a placeholder key that would
	// silently enter downstream data.
	return "", &UnsupportedTypeError{Type: k.Type()}
}

// stringTagApplies mirrors encoding/json's ",string" scope: the option applies only to fields of string,
// integer, unsigned, floating-point, or boolean kinds. Other kinds (maps, slices, arrays, structs, interfaces) IGNORE the tag and encode normally —
// stdlib's documented behavior, and the only reading under which the "matching encoding/json" claim holds on the custom path.
func stringTagApplies(k reflect.Kind) bool {
	switch k {
	case reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Bool:
		return true
	}
	return false
}

func (e *customEncoder) encodeMap(v reflect.Value) error {
	// encoding/json emits null for a nil map (distinct from {} for an empty
	// non-nil map). Match that so callers can distinguish "absent" from "empty".
	if v.IsNil() {
		e.buffer.WriteString("null")
		return nil
	}
	e.buffer.WriteByte('{')
	if err := e.enterEncodeDepth(); err != nil {
		return err
	}

	keys := v.MapKeys()
	// Pre-render property names once (formatMapKey is not free) and sort the key/name pairs
	// by name. encoding/json always sorts object keys; match it regardless of SortKeys — Go maps
	// have no insertion order, so unsorted output is nondeterministic and never useful.
	type kvPair struct {
		key  reflect.Value
		name string
	}
	pairs := make([]kvPair, len(keys))
	for i, key := range keys {
		name, kerr := formatMapKey(key)
		if kerr != nil {
			return kerr
		}
		pairs[i] = kvPair{key: key, name: name}
	}
	slices.SortFunc(pairs, func(a, b kvPair) int { return strings.Compare(a.name, b.name) })

	// Interface-keyed maps can collapse distinct keys onto one rendered name
	// (map[any]string{1: "a", "1": "b"} both render "1"): emitting both would produce
	// duplicate members, last-wins on re-parse. encoding/json rejects any-keyed maps
	// outright (UnsupportedTypeError), so rejecting at the same class boundary keeps the
	// extension surface stdlib-shaped; the sorted order makes collisions adjacent.
	for i := 1; i < len(pairs); i++ {
		if pairs[i].name == pairs[i-1].name {
			return &UnsupportedTypeError{Type: v.Type()}
		}
	}

	first := true
	for _, pair := range pairs {
		value := v.MapIndex(pair.key)

		if !e.config.IncludeNulls && isNilForIncludeNulls(value) {
			continue
		}

		if !first {
			e.buffer.WriteByte(',')
		}
		first = false

		if e.config.Pretty {
			e.writeIndent()
		}

		if err := e.encodeString(pair.name); err != nil {
			return err
		}

		e.buffer.WriteByte(':')
		if e.config.Pretty {
			e.buffer.WriteByte(' ')
		}

		if err := e.encodeValue(value.Interface()); err != nil {
			return err
		}
	}

	e.depth--
	// `first` (post-filter), not len(keys): when IncludeNulls=false removes
	// every value, the pre-filter length would still write a dangling
	// indent-only line inside the braces ({\n  \n} instead of {}).
	if e.config.Pretty && !first {
		e.writeIndent()
	}
	e.buffer.WriteByte('}')

	return nil
}

func (e *customEncoder) encodeStruct(v reflect.Value) error {
	// Use custom encoding when any advanced feature is enabled — same term
	// set as the routing predicate minus PreserveNumbers (see
	// encodingNeedsCustomBase). CustomEscapes and DisableEscaping are covered
	// there: both force the custom encoder at the routing level, and falling
	// through to json.Marshal here would apply stdlib escaping to struct
	// string fields while map values honor the config.
	if encodingNeedsCustomBase(*e.config) {
		return e.encodeStructCustom(v)
	}

	if e.config.Pretty {
		if e.depth == 0 {
			// Root-level struct: stdlib MarshalIndent output is already correct at depth 0
			// and this branch is the pinned byte-parity route (TestEncodeStructStdlibBranches).
			// Struct fields may carry panicking user marshalers
			data, err := marshalIndentStdSafe(v.Interface(), e.config.Prefix, e.config.Indent)
			if err != nil {
				return err
			}
			e.buffer.Write(data)
			return nil
		}
		// Nested struct under a container: stdlib indents from column 0, so embedding its
		// output verbatim at the current depth corrupts the indentation ({"s": {\n  "a": 1\n}
		// at depth 1}). Route to the custom encoder, which tracks e.depth.
		return e.encodeStructCustom(v)
	}

	data, err := marshalStdSafe(v.Interface())
	if err != nil {
		return err
	}
	e.buffer.Write(data)
	return nil
}

// cField is a resolved JSON struct field: its encoded name, the reflect.Value to encode, and the omitempty / ,string tag options.
type cField struct {
	name      string
	value     reflect.Value
	omitempty bool
	stringTag bool
}

// flattenStructFields walks the struct v and returns its JSON fields, promoting anonymous (embedded) struct fields into the parent —
// matching encoding/json. Rules applied:
//   - unexported fields and `json:"-"` fields are skipped;
//   - an anonymous struct field with NO explicit json name has its exported fields promoted (recursively,
//     through pointer embedding);
//   - an anonymous field WITH a json name, or an anonymous non-struct (e.g.
//     an embedded named integer type), is treated as an ordinary named field;
//   - name conflicts resolve first-wins (a pragmatic approximation of encoding/json's shallowest-depth dominance rule).
func (e *customEncoder) flattenStructFields(v reflect.Value) []cField {
	var out []cField
	seen := make(map[string]bool)
	// SECURITY: anonymous (embedded) promotion recurses through types — a self-referential
	// embedded pointer (type T struct{ *T }; n.T = n) would loop forever and exhaust
	// the goroutine stack before the encoder's depth gate is ever reached. stdlib typeFields
	// terminates on the same input via type-queue dedup; seenTypes mirrors that.
	seenTypes := make(map[reflect.Type]bool)
	var visit func(sv reflect.Value)
	visit = func(sv reflect.Value) {
		t := sv.Type()
		if seenTypes[t] {
			return
		}
		seenTypes[t] = true
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if !field.IsExported() {
				// stdlib keeps unexported EMBEDDED struct fields (it reads
				// them via unsafe offsets); reflect cannot Interface() them,
				// so this walker drops them — a documented approximation.
				continue
			}
			jsonTag := field.Tag.Get("json")
			if jsonTag == "-" {
				continue
			}
			tagParts := strings.Split(jsonTag, ",")
			fv := sv.Field(i)

			// Anonymous promotion: dereference pointer embedding, then recurse
			// into the embedded struct when it has no explicit json name.
			if field.Anonymous {
				hasName := jsonTag != "" && tagParts[0] != ""
				afv := fv
				if afv.Kind() == reflect.Pointer && !afv.IsNil() {
					afv = afv.Elem()
				}
				if afv.Kind() == reflect.Pointer && afv.IsNil() && !hasName {
					// Untagged nil embedded pointer: nothing to promote ({} output, matching
					// stdlib). A TAGGED nil embedded pointer is a named field and must fall
					// through so it encodes as null, like stdlib's {"name":null}.
					continue
				}
				if afv.Kind() == reflect.Struct && !hasName {
					visit(afv)
					continue
				}
				// tagged-anonymous or anonymous non-struct: fall through and treat
				// as an ordinary named field.
				fv = afv
			}

			name := field.Name
			if jsonTag != "" && tagParts[0] != "" {
				name = tagParts[0]
			}
			if seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, cField{
				name:      name,
				value:     fv,
				omitempty: slices.Contains(tagParts[1:], "omitempty"),
				stringTag: slices.Contains(tagParts[1:], "string"),
			})
		}
	}
	visit(v)
	return out
}

func (e *customEncoder) encodeStructCustom(v reflect.Value) error {
	e.buffer.WriteByte('{')
	if err := e.enterEncodeDepth(); err != nil {
		return err
	}

	// Resolve fields with anonymous-field promotion, then apply omitempty / IncludeNulls
	// filtering. flattenStructFields already extracted names and the ,string / omitempty options.
	allFields := e.flattenStructFields(v)
	fields := make([]cField, 0, len(allFields))
	for _, f := range allFields {
		if f.omitempty && e.isEmpty(f.value) {
			continue
		}
		if !e.config.IncludeNulls && isNilForIncludeNulls(f.value) {
			continue
		}
		fields = append(fields, f)
	}

	// Struct member order matches encoding/json: DECLARATION order (stdlib sorts map keys,
	// not struct fields); SortKeys opts into sorted order like encodeMap's unconditional sort
	// does for maps. The custom route's parity with stdlib here is pinned by
	// TestStringTag_PointerFieldParity — an unconditional sort would BREAK that parity.
	if e.config.SortKeys {
		slices.SortFunc(fields, func(a, b cField) int { return strings.Compare(a.name, b.name) })
	}

	for i, f := range fields {
		if i > 0 {
			e.buffer.WriteByte(',')
		}

		if e.config.Pretty {
			e.writeIndent()
		}

		if err := e.encodeString(f.name); err != nil {
			return err
		}

		e.buffer.WriteByte(':')
		if e.config.Pretty {
			e.buffer.WriteByte(' ')
		}

		tagValue := f.value
		stringTagScoped := f.stringTag
		if stringTagScoped {
			if tagValue.Kind() == reflect.Pointer {
				// encoding/json applies ",string" through ONE pointer indirection (ptrEncoder
				// forwards opts.quoted to the element encoder): *int quotes as "42" while **T
				// and pointers to non-basic kinds stay unquoted. A NIL pointer never enters
				// this arm and encodes as plain null below, matching stdlib's nil handling.
				if !tagValue.IsNil() && stringTagApplies(tagValue.Elem().Kind()) {
					tagValue = tagValue.Elem()
				} else {
					stringTagScoped = false
				}
			} else {
				stringTagScoped = stringTagApplies(tagValue.Kind())
			}
		}
		if stringTagScoped {
			// json:",string" wraps the field's JSON encoding as a JSON string
			// (e.g. an int 42 -> "42"), matching encoding/json — which applies the tag ONLY
			// to string/integer/float/bool kinds (stringTagApplies below, one pointer level
			// deep); other kinds fall through and encode normally, tag ignored. A NIL
			// pointer/interface field encodes as plain null — stdlib's nil handling precedes
			// the string-wrap, so wrapping the "null" literal (-> "null" quoted) would diverge.
			if isNilForIncludeNulls(tagValue) {
				if err := e.encodeValue(tagValue.Interface()); err != nil {
					return err
				}
				continue
			}
			if err := e.encodeTaggedString(tagValue); err != nil {
				return err
			}
		} else {
			if err := e.encodeValue(f.value.Interface()); err != nil {
				return err
			}
		}
	}

	e.depth--
	if e.config.Pretty && len(fields) > 0 {
		e.writeIndent()
	}
	e.buffer.WriteByte('}')

	return nil
}

// encodeTaggedString encodes tagValue into a scratch buffer and emits the result as a JSON
// string (the json:",string" wrap). The buffer swap is panic-safe: a panic inside encodeValue
// (a marshaler panic is netted upstream, but a library defect could still panic) unwinds
// through the defer, which restores the encoder's own buffer and returns the scratch buffer
// to the pool exactly once — the funnel's close() then sees a consistent encoder state
// instead of stranding one of the two buffers.
func (e *customEncoder) encodeTaggedString(tagValue reflect.Value) error {
	tmp := getEncoderBuffer()
	saved := e.buffer
	e.buffer = tmp
	defer func() {
		e.buffer = saved
		putEncoderBuffer(tmp)
	}()
	verr := e.encodeValue(tagValue.Interface())
	e.buffer = saved
	if verr != nil {
		return verr
	}
	return e.encodeString(tmp.String())
}

func (e *customEncoder) writeIndent() {
	e.buffer.WriteByte('\n')
	e.buffer.WriteString(e.config.Prefix)
	for i := 0; i < e.depth; i++ {
		e.buffer.WriteString(e.config.Indent)
	}
}

func (e *customEncoder) isEmpty(v reflect.Value) bool {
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
	// Chan/Func/UnsafePointer deliberately NOT treated as empty: stdlib's isEmptyValue has no
	// such case, so a nil chan/func field with omitempty must reach the kind rejection and
	// error ("unsupported type") — omitting it silently would diverge from stdlib (and from
	// the fast path, which kind-rejects before the emptiness check).
	return false
}
