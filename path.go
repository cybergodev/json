package json

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"strconv"

	"github.com/cybergodev/json/internal"
)

// Parse parses a JSON string into the target variable,
// supporting both standard and number-preserving modes (Config.PreserveNumbers). target must be a non-nil pointer to the destination;
// the optional trailing Config supplies parsing options.
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - ErrInvalidJSON: jsonStr is not valid JSON
// - ErrSizeLimit: JSON exceeds MaxJSONSize
// - ErrTypeMismatch: JSON structure doesn't match target type
//
// Example:
//
//	// Parse into struct
//	type User struct { Name string }
//	var user User
//	err := processor.Parse(`{"name":"Alice"}`, &user)
//
//	// Parse with number preservation
//	cfg := json.DefaultConfig()
//	cfg.PreserveNumbers = true
//	var data any
//	err = processor.Parse(`{"price":19.99}`, &data, cfg)
func (p *Processor) Parse(jsonStr string, target any, cfg ...Config) (err error) {
	// SAFETY: an unexpected panic in library internals (decoder, validation,
	// security scanning) surfaces as an error, never as a process crash.
	// Registered first so the whole method is covered.
	defer func() {
		if r := recover(); r != nil {
			err = recoverInternalPanic("Parse", r)
		}
	}()

	// Concurrency governance for the whole parse — in-flight registration (so Close() drains
	// via waitForActiveOps) plus the MaxConcurrency slot. Parse touches the security validator
	// and is the entry funnel for Unmarshal's cfg path, GetCompiled, and the file/reader loaders.
	// No governed callee: the fast paths below call stdlib/decoder directly (parseJSON never
	// routes back into a governed op), so the acquire is never nested.
	if err := p.beginGovernedOp(); err != nil {
		return err
	}
	defer p.endGovernedOp()

	// PERFORMANCE: Fast path for the most common case — no config,
	// target is *any, not preserving numbers. Avoids config allocation
	// and uses streamlined error wrapping.
	if len(cfg) == 0 {
		if _, ok := target.(*any); ok && !p.config.PreserveNumbers {
			// SECURITY: Full input validation is required (size, depth, security
			// patterns). Honor the processor's baked SkipValidation.
			if p.config.SkipValidation {
				if err := p.validateInputEssentialFor(jsonStr, nil); err != nil {
					return err
				}
			} else if err := p.validateInput(jsonStr); err != nil {
				return err
			}
			// PERFORMANCE: reflection-free decode first — the parser guarantees exact
			// stdlib parity in one direction (tryFastLineDecode), and any doubt falls
			// through to the stdlib decode below with the historical verdict.
			if tryFastLineDecode(stringToBytes(jsonStr), target) {
				return nil
			}
			if err := json.Unmarshal(stringToBytes(jsonStr), target); err != nil {
				return &JsonsError{
					Op: "parse",
					// Identical wrapper to the options-resolved fast path
					// below — the same failure class must not produce
					// different error text depending on cfg presence.
					Message: fmt.Sprintf("invalid JSON for target type %T: %v", target, err),
					Err:     ErrInvalidJSON,
				}
			}
			return nil
		}
	}

	if err := p.checkClosed(); err != nil {
		return err
	}

	options, err := p.prepareOptions(cfg...)
	if err != nil {
		return err
	}
	defer releaseConfig(options)

	// Honor SkipValidation exactly like the operation funnel (validateOperationInputHashed) —
	// with it set, only the essential size/depth/container limits run. The documented
	// "SkipValidation: true for stdlib-exact behavior" escape hatch (COMPATIBILITY.md) applies
	// to Unmarshal/Parse with a per-call cfg as well.
	if options.SkipValidation {
		if err := p.validateInputEssentialFor(jsonStr, options); err != nil {
			return err
		}
	} else if err := p.validateInputForOptions(jsonStr, options); err != nil {
		return err
	}

	if target == nil {
		return &JsonsError{
			Op:      "parse",
			Message: "target cannot be nil, use ParseAny for an any result",
			Err:     errOperationFailed,
		}
	}

	// No-cfg calls resolve PreserveNumbers from the processor's baked configuration. A supplied
	// cfg REPLACES the setting. See parseJSON for the sibling case. Resolved via the shared
	// helper like every other boolean option read.
	preserveNumbers := resolveBoolOption(len(cfg) > 0, options.PreserveNumbers, p.config.PreserveNumbers)

	// PERFORMANCE: Fast path for the most common case — parsing into *any
	// without number preservation. Avoids the fmt.Sprintf allocation for error wrapping
	// and skips the preservingUnmarshal indirection.
	if _, ok := target.(*any); ok && !preserveNumbers {
		if tryFastLineDecode(stringToBytes(jsonStr), target) {
			return nil
		}
		if err := json.Unmarshal(stringToBytes(jsonStr), target); err != nil {
			return &JsonsError{
				Op:      "parse",
				Message: fmt.Sprintf("invalid JSON for target type %T: %v", target, err),
				Err:     ErrInvalidJSON,
			}
		}
		return nil
	}

	// Parse with number preservation to maintain original format
	if preserveNumbers {
		if err := decodePreservingTyped(jsonStr, target, options.DisallowUnknown); err != nil {
			return err
		}
		return nil
	}

	// Standard parsing without number preservation. PERFORMANCE: *any and typed map/slice roots
	// go through the reflection-free parser first — the same one-directional parity contract as
	// parseJSON's fast path (any doubt, or a root shape that does not match the target, falls
	// through to the stdlib decode below, which reproduces the historical verdict). A
	// DisallowUnknown cfg keeps the stdlib route: the fast parser cannot enforce it.
	if !options.DisallowUnknown && tryFastLineDecode(stringToBytes(jsonStr), target) {
		return nil
	}
	if err := preservingUnmarshal(stringToBytes(jsonStr), target, false, options.DisallowUnknown); err != nil {
		return &JsonsError{
			Op:      "parse",
			Message: fmt.Sprintf("invalid JSON for target type %T: %v", target, err),
			Err:     ErrInvalidJSON,
		}
	}

	return nil
}

// decodePreservingTyped decodes jsonStr into target with number preservation (json.Number survives),
// UNGOVERNED: no beginGovernedOp and no input validation —
// callers run their own governance and validation funnels before reaching this
// (Parse validates ahead of the call; the JSONL stream engines hold a stream-level slot
// and apply the shared per-line gates).
// This is the shared body of Parse's preserve branch and StreamLinesIntoWithProcessor's per-line decode;
// splitting it out keeps the stream engine from nesting Parse's governed acquire under the slot it already holds (a MaxConcurrency=1 processor would reject every line).
func decodePreservingTyped(jsonStr string, target any, disallowUnknown bool) error {
	return decodePreservingTypedBytes(stringToBytes(jsonStr), target, disallowUnknown)
}

// decodePreservingTypedBytes is decodePreservingTyped for byte-slice input (same ungoverned contract — see decodePreservingTyped's comment above).
func decodePreservingTypedBytes(data []byte, target any, disallowUnknown bool) error {
	// Use numberPreservingDecoder to keep json.Number as-is
	decoded, err := newNumberPreservingDecoder(true).decodeToAnyBytes(data)
	if err != nil {
		return &JsonsError{
			Op:      "parse",
			Message: fmt.Sprintf("invalid JSON for target type %T: %v", target, err),
			Err:     ErrInvalidJSON,
		}
	}

	// For *any type, directly assign the result
	if anyPtr, ok := target.(*any); ok {
		*anyPtr = decoded
		return nil
	}

	// decoded-tree shortcut: for map/slice targets the tree above already has the
	// exact shape the encode→preservingUnmarshal round trip reconstructs for
	// them (preservingUnmarshal's *map[string]any/*[]any branches hand their
	// convertNumbers-converted decode tree to the same assign helpers). Converting
	// the Number leaves in place (same converter, same literals) and assigning skips
	// the full re-encode + stdlib re-decode + second conversion walk — profiling
	// showed that round trip at ~60% of typed preserve decode time. Shape
	// mismatches (a JSON string for a map target, scalar roots) fall through to
	// the historical path below, so every error text stays byte-identical.
	// decoderPreserve is the shared stateless preserve-mode singleton.
	switch t := target.(type) {
	case *map[string]any:
		if m, isMap := decoded.(map[string]any); isMap {
			assignMapTargetPreserve(t, decoderPreserve.convertNumbersInPlace(m).(map[string]any))
			return nil
		}
	case *[]any:
		if s, isSlice := decoded.([]any); isSlice {
			assignSliceTargetPreserve(t, decoderPreserve.convertNumbersInPlace(s).([]any))
			return nil
		}
	}

	// For other types, use custom encoder/decoder to preserve numbers. COMPACT intermediate:
	// this encode feeds preservingUnmarshal, never a reader — pretty-printing it only multiplied
	// bytes and encode time.
	config := DefaultConfig()
	config.PreserveNumbers = true

	encoder := newCustomEncoder(config)
	defer encoder.close()

	encodedJSON, err := encoder.encode(decoded)
	if err != nil {
		return &JsonsError{
			Op:      "parse",
			Message: fmt.Sprintf("failed to encode data for target type %T", target),
			Err:     err,
		}
	}

	// Use number-preserving unmarshal for final conversion
	if err := preservingUnmarshal(stringToBytes(encodedJSON), target, true, disallowUnknown); err != nil {
		return &JsonsError{
			Op:      "parse",
			Message: fmt.Sprintf("invalid JSON for target type %T: %v", target, err),
			Err:     ErrInvalidJSON,
		}
	}
	return nil
}

// ParseAny parses a JSON string and returns the result as any — the Processor mirror of the package-level ParseAny.
// Use Parse to unmarshal into a specific target type.
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - ErrInvalidJSON: jsonStr is not valid JSON
// - ErrSizeLimit: JSON exceeds MaxJSONSize
//
// Example:
//
//	data, err := processor.ParseAny(`{"name": "Alice"}`)
//	if err != nil {
//	 // Handle error
//	}
//	obj := data.(map[string]any)
func (p *Processor) ParseAny(jsonStr string, cfg ...Config) (any, error) {
	if err := p.checkClosed(); err != nil {
		return nil, err
	}

	var data any
	if err := p.Parse(jsonStr, &data, cfg...); err != nil {
		return nil, err
	}
	return data, nil
}

// Valid fully parses and materializes the document tree via the number-preserving decoder,
// so it is far heavier than encoding/json.Valid's pure syntax scan;
// the cost buys this package's security-limit and error-detail behavior. Returns (true, nil) if valid,
// (false, error) if invalid, with the error describing what makes the JSON invalid.
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - ErrInvalidJSON: jsonStr is not valid JSON (returned with false)
// - ErrSizeLimit: JSON exceeds MaxJSONSize
//
// Example:
//
//	valid, err := processor.Valid(`{"name":"Alice"}`)
//	if !valid && err != nil {
//	 // Handle validation failure
//	}
func (p *Processor) Valid(jsonStr string, cfg ...Config) (valid bool, err error) {
	// SAFETY: see Parse — internal panics surface as an error, not a crash.
	defer func() {
		if r := recover(); r != nil {
			valid = false
			err = recoverInternalPanic("Valid", r)
		}
	}()

	// Governance (Close-drain + MaxConcurrency) — Valid reads
	// and writes the result cache and the security validator. Standalone op:
	// no governed callee, so the acquire is never nested.
	if err := p.beginGovernedOp(); err != nil {
		return false, err
	}
	defer p.endGovernedOp()

	// Prepare options, then validate against them so a caller-supplied Config
	// (MaxJSONSize / FullSecurityScan / etc.) is actually enforced. When no
	// Config is supplied, validateInputForOptions falls back to the processor's
	// own baked-in limits.
	options, err := p.prepareOptions(cfg...)
	if err != nil {
		return false, err
	}
	defer releaseConfig(options)

	// Validate input and build the cache key in one step — one FNV scan
	// of the document instead of two (validation self-hash + key build).
	cacheKey, err := p.validateAndCacheKey("validate", jsonStr, options)
	if err != nil {
		return false, err
	}

	// Check cache first
	if cached, ok := p.getCachedResult(cacheKey); ok {
		if val, typeOk := cached.(bool); typeOk {
			return val, nil
		}
		// Cache type mismatch — evict corrupted entry
		p.invalidateCachedResult(cacheKey)
	}

	// PERFORMANCE: the allocation-free stdlib syntax scan answers "valid" for
	// every well-formed document without building the parse tree (Valid_Large's
	// cost was the discarded decode, not the verdict). The decoder stays the
	// final authority: on a scan rejection it re-runs and owns the verdict AND
	// the error text, and a decode that accepts a scan-rejected input still
	// returns true — the same one-directional gate as runStringFormatOp.
	if json.Valid(internal.StringToBytes(jsonStr)) {
		// Cache result if enabled
		p.setCachedResult(cacheKey, true, options, 0)
		return true, nil
	}

	// Valid JSON by attempting to parse
	decoder := newNumberPreservingDecoder(options.PreserveNumbers)
	_, err = decoder.decodeToAny(jsonStr)

	if err != nil {
		// Return error for invalid JSON
		return false, &JsonsError{
			Op:      "validate",
			Message: fmt.Sprintf("invalid JSON: %v", err),
			Err:     ErrInvalidJSON,
		}
	}

	// Cache result if enabled (the decoder accepted what the scan rejected —
	// the parse verdict wins)
	p.setCachedResult(cacheKey, true, options, 0)

	return true, nil
}

// ValidBytes validates JSON format from byte slice (matches encoding/json.Valid signature).
// The conversion is zero-copy (unsafe string view — Valid only reads). SEMANTICS: unlike encoding/json.Valid,
// this runs the processor's full validation funnel (security limits + governance),
// so it is considerably heavier than a pure syntax scan.
//
// RETENTION DISCLOSURE:
// a successful validation stores the input in the shared validation cache as the exact-input collision defense —
// for this entry the stored string is the zero-copy VIEW,
// so the CALLER's buffer stays pinned (aliased)
// inside the cache until entry eviction (bounded by the cache's 32MB byte budget / 8000-entry watermark)
// and the buffer must not be reused with different content while it can be aliased there.
// Callers recycling buffers immediately after the call should pass a string copy (json.Valid(string(data)))
// or accept the disclosure;
// for the common buffer-per-call workload the buffer is unreachable garbage from the caller's perspective and the pin is invisible —
// the cache keeps it alive longer than the caller's own reference would.
func (p *Processor) ValidBytes(data []byte) bool {
	valid, err := p.Valid(internal.BytesToString(data))
	return err == nil && valid
}

// stringToBytes converts string to []byte without copying. It delegates to internal.StringToBytes,
// which reinterprets the string's backing array via unsafe — see that function for the TOCTOU contract.
// SAFETY: the returned slice MUST NOT be mutated;
// all callers in this package pass it to read-only consumers (io.Writer.Write, json.Unmarshal, escape scanners).
// Prefer []byte(s) when mutation is required.
func stringToBytes(s string) []byte {
	return internal.StringToBytes(s)
}

// parsePathGuarded invokes a user-installed CustomPathParser, converting a panic inside the user implementation into an error.
// ParsePath runs inside every path-taking operation (Get, Set, Delete, iteration),
// so without this guard a misbehaving parser would crash the caller through any public API.
func parsePathGuarded(parser PathParser, path string) (segments []internal.PathSegment, err error) {
	// SAFETY: user-implemented extension point — mirrors the hook
	// guards in interfaces.go (hookChain.executeBefore/executeAfter).
	defer func() {
		if r := recover(); r != nil {
			segments = nil
			// callbackPanic classifies like every other recover net (errInternalPanic) so
			// SafeError renders the static "internal error" instead of the raw panic value,
			// which can embed the path under parsing. Error text is unchanged.
			err = callbackPanic("custom path parser", r)
		}
	}()
	return parser.ParsePath(path)
}

// splitPath splits a path into segments for the segment-based walkers (Set's operation path, Delete's dot notation).
// The standard branch delegates to the single canonical parser (internal.ParsePath). When Config.CustomPathParser is installed it replaces the standard splitter entirely —
// its dot/bracket assumptions do not hold for custom syntaxes,
// and the caller-provided scratch slice is not reused (custom parsers return their own storage).
func (p *Processor) splitPath(path string, segments []internal.PathSegment) ([]internal.PathSegment, error) {
	if p.config.CustomPathParser != nil {
		segments, err := parsePathGuarded(p.config.CustomPathParser, path)
		if err != nil {
			return nil, err
		}
		// Clone into fresh storage: callers assign the result into their pooled scratch
		// pointer, so returning the parser's own slice here would put parser-owned
		// storage into the segment pool on release.
		out := make([]internal.PathSegment, len(segments))
		copy(out, segments)
		return out, nil
	}

	// ParsePath returns SHARED cached segments on hit — clone into the caller's scratch buffer
	// so the pooled storage is reused and the parse cache is never aliased by walker-visible
	// slices. The caller assigns the returned slice back into its pooled pointer.
	parsed, err := internal.ParsePath(path)
	if err != nil {
		return nil, err
	}
	out := segments[:0]
	out = append(out, parsed...)
	return out, nil
}

// parsePath splits a path into string segments. Non-complex (pure dot notation) paths —
// the only kind Delete's dot-notation walker routes here — are split escape-aware with empty parts dropped,
// so "a\.b" resolves to the literal key "a.b" like Get and Set do.
// Complex paths use the segment.String() rendering for direct callers.
func (p *Processor) parsePath(path string) ([]string, error) {
	if path == "" {
		return []string{}, nil
	}

	// Same ownership rule as setValueDotNotationWithCreation — custom-parser results (their own
	// storage) must never be assigned into the pooled pointer, or putPathSegments pools
	// the parser's slice.
	if p.config.CustomPathParser != nil {
		segments, err := parsePathGuarded(p.config.CustomPathParser, path)
		if err != nil {
			return nil, err
		}
		return renderPathSegments(segments, p.isComplexPath(path), path)
	}

	segments := p.getPathSegments()
	defer p.putPathSegments(segments)

	var splitErr error
	*segments, splitErr = p.splitPath(path, *segments)
	if splitErr != nil {
		return nil, splitErr
	}

	return renderPathSegments(*segments, p.isComplexPath(path), path)
}

// renderPathSegments converts parsed segments to their walker string form — complex paths use the segment String() rendering,
// dot-notation paths keep numeric indexes as numeric strings. Shared by the pooled and custom-parser branches of parsePath.
func renderPathSegments(segments []internal.PathSegment, complexPath bool, path string) ([]string, error) {
	// complexPath branch is DEFENSIVE/TEST-ONLY: the sole production caller
	// (deleteValueDotNotation) runs behind an isComplexPath(path)==false gate, so complexPath
	// is always false there; the branch is exercised by core_test.go and errors loudly
	// (default case below) if a complex segment ever leaked in.
	if complexPath {
		result := make([]string, len(segments))
		for i, segment := range segments {
			result[i] = segment.String()
		}
		return result, nil
	}

	result := make([]string, 0, len(segments))
	for _, segment := range segments {
		switch segment.Type {
		case internal.PropertySegment:
			result = append(result, segment.Key)
		case internal.ArrayIndexSegment:
			// Dot-separated numerics ("a.0") parse as index segments but must
			// stay numeric strings here: the dot-notation walker resolves
			// them against []any parents.
			result = append(result, strconv.Itoa(segment.Index))
		default:
			return nil, fmt.Errorf("unexpected segment type %v in dot-notation path %q", segment.Type, path)
		}
	}

	return result, nil
}

func (p *Processor) handlePropertyAccess(data any, property string) propertyAccessResult {
	switch v := data.(type) {
	case map[string]any:
		if val, exists := v[property]; exists {
			return propertyAccessResult{value: val, exists: true}
		}
		return propertyAccessResult{exists: false}

	case map[any]any:
		if val, exists := v[property]; exists {
			return propertyAccessResult{value: val, exists: true}
		}
		return propertyAccessResult{exists: false}

	case []any:
		// Canonical-token rule (IsCanonicalIndexToken): a non-canonical digit token
		// ("01") is the object key "01", not element 1 — the same rule every other
		// numeric re-parse site applies (parseJSONPointer, the Set/Delete walkers).
		// GRAMMAR SCOPE: this helper accepts NON-NEGATIVE indexes only —
		// "-1" misses here where Get's canonical parser resolves it from the end via
		// NormalizeIndex. Sole consumer is the multi-field-extract Set helper; route
		// through internal.NormalizeIndex if that helper ever needs negative indexing.
		if index := p.parseArrayIndex(property); index >= 0 && index < len(v) && internal.IsCanonicalIndexToken(property) {
			return propertyAccessResult{value: v[index], exists: true}
		}
		return propertyAccessResult{exists: false}

	default:
		if structValue, found := p.handleStructAccess(data, property); found {
			return propertyAccessResult{value: structValue, exists: true}
		}
		return propertyAccessResult{exists: false}
	}
}

// handlePropertyAccessValue returns the value of a property access, or nil if not found.
// Convenience wrapper around handlePropertyAccess for callers that don't need the exists flag.
func (p *Processor) handlePropertyAccessValue(data any, property string) any {
	result := p.handlePropertyAccess(data, property)
	if result.exists {
		return result.value
	}
	return nil
}

// numberPreservingDecoder provides JSON decoding with optimized number format preservation.
// OPTIMIZATION: Two pre-allocated instances avoid heap allocation for the common cases.
// Use decoderNoPreserve (preserveNumbers=false) for standard decoding and decoderPreserve (preserveNumbers=true) for number-preserving decoding.
type numberPreservingDecoder struct {
	preserveNumbers bool
}

var (
	// Pre-allocated decoders for zero-allocation hot paths
	decoderNoPreserve = &numberPreservingDecoder{preserveNumbers: false}
	decoderPreserve   = &numberPreservingDecoder{preserveNumbers: true}
)

// newNumberPreservingDecoder returns a decoder for the given number preservation setting.
// Returns pre-allocated instances for the two common cases to avoid heap allocation.
func newNumberPreservingDecoder(preserveNumbers bool) *numberPreservingDecoder {
	if preserveNumbers {
		return decoderPreserve
	}
	return decoderNoPreserve
}

// decodeSingleValue decodes exactly one JSON value from decoder into v and rejects trailing content.
// json.Decoder.Decode consumes only the FIRST value and silently ignores the rest,
// so a decoder-based branch without this probe accepts `{"a":1}{"b":2}` where json.Unmarshal (used by every branch that can) rejects it with "invalid character after top-level value".
// A remainder of pure whitespace still succeeds — Token skips it and returns io.EOF — matching stdlib whole-document semantics.
func decodeSingleValue(decoder *json.Decoder, v any) (err error) {
	// v may be a user type whose UnmarshalJSON panics — stdlib
	// re-panics those on json/v2 toolchains; convert to an error.
	defer func() {
		if r := recover(); r != nil {
			// newClassifiedPanicError: same classification as the encode pair — a user
			// UnmarshalJSON panic value can embed caller data (Error() text unchanged).
			err = newClassifiedPanicError(fmt.Sprintf("json: error decoding into %T: panic: %v", v, r))
		}
	}()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return fmt.Errorf("invalid character after top-level value")
	}
	return nil
}

// decodeToAny decodes JSON string to any type with performance and number preservation
func (d *numberPreservingDecoder) decodeToAny(jsonStr string) (any, error) {
	return d.decodeToAnyBytes(stringToBytes(jsonStr))
}

// decodeToAnyBytes is decodeToAny for byte-slice input. bytes.NewReader reads the caller's slice without copying;
// nothing retains it after return (the JSONL engines pass scanner lines whose buffer the next Scan reuses).
func (d *numberPreservingDecoder) decodeToAnyBytes(data []byte) (any, error) {
	if !d.preserveNumbers {
		// fast-line decode: the reflection-free line parser decodes the document when it can
		// guarantee exact json.Unmarshal-into-any parity (pinned by FuzzFastLineParity) — the
		// parser copies every string/number it emits, so nothing aliases data (JSONL callers
		// pass reused scanner buffers). Any bail falls to the stdlib decode below, which keeps
		// the exact historical verdict and error text — one-directional parity, like the
		// preserving fast path beside it.
		fp := internal.GetFastLineParser()
		v, ok := fp.ParseLineAny(data)
		internal.PutFastLineParser(fp)
		if ok {
			return v, nil
		}
		// Fast path: use standard JSON decoding without number preservation
		var result any
		if err := json.Unmarshal(data, &result); err != nil {
			return nil, err
		}
		return result, nil
	}

	// fast-line decode: the reflection-free parser in preserving mode produces
	// the identical tree — Number(literal) leaves with the verbatim bytes, the
	// stdlib-UseNumber contract — without the per-call stdlib decoder or the
	// full-tree stdlib→Number conversion walk (pprof: that pair dominated the
	// PreserveNumbers decode benchmarks, ~2x the end-to-end cost of the
	// non-preserve decode on the same document). The parser copies every string
	// and number it emits, so nothing aliases data (callers pass caller-owned
	// strings and reused scanner buffers). Any bail — trailing content,
	// invalid escapes, nesting beyond its 500-level cap — falls to the stdlib
	// path below, which then produces the exact historical verdict and error
	// text; parity therefore holds in one direction, like the JSONL fast path.
	fp := internal.GetFastLineParser()
	v, ok := fp.ParseLineAnyPreserving(data, preserveNumberLeaf)
	internal.PutFastLineParser(fp)
	if ok {
		return v, nil
	}

	// Create a new decoder for each call (json.Decoder cannot be reused with different inputs)
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()

	var result any
	// decodeSingleValue enforces the same trailing-content
	// rejection the stdlib branch above gets from json.Unmarshal.
	if err := decodeSingleValue(decoder, &result); err != nil {
		return nil, err
	}

	// Convert json.Number to our Number type for encoding/json.UseNumber compatibility
	result = d.convertStdJSONNumbers(result)
	return result, nil
}

// convertNumbersWithLeaf is the shared recursive skeleton of the two number converters:
// the map/slice walk is identical and only the json.Number leaf differs
// (std JSON → Number type vs numeric conversion with precision handling).
// One skeleton keeps the type cases in sync.
func (d *numberPreservingDecoder) convertNumbersWithLeaf(value any, leaf func(json.Number) any) any {
	switch v := value.(type) {
	case json.Number:
		return leaf(v)
	case map[string]any:
		// Pre-allocate map with known size for better performance
		result := make(map[string]any, len(v))
		for key, val := range v {
			result[key] = d.convertNumbersWithLeaf(val, leaf)
		}
		return result
	case []any:
		// Pre-allocate slice with known size
		result := make([]any, len(v))
		for i, val := range v {
			result[i] = d.convertNumbersWithLeaf(val, leaf)
		}
		return result
	default:
		return v
	}
}

// convertStdJSONNumbers converts standard library json.Number to our Number type.
// This preserves the original number representation for UseNumber() compatibility.
func (d *numberPreservingDecoder) convertStdJSONNumbers(value any) any {
	return d.convertNumbersWithLeaf(value, func(n json.Number) any { return Number(string(n)) })
}

// convertNumbers recursively converts json.Number to native types (int, float64) when possible,
// falling back to Number type for very large numbers. Used by preservingUnmarshal.
func (d *numberPreservingDecoder) convertNumbers(value any) any {
	return d.convertNumbersWithLeaf(value, d.convertJSONNumber)
}

// convertNumbersInPlace is convertNumbers for trees THIS package just decoded (freshly built, shared with nobody): number leaves are replaced in place and containers are kept instead of rebuilt,
// so one walk serves the map/slice shortcut of decodePreservingTypedBytes without the encode+re-decode round trip it replaces.
// Accepts both number leaf flavors — root Number from the fast decode path, json.Number from stdlib UseNumber.
func (d *numberPreservingDecoder) convertNumbersInPlace(value any) any {
	switch v := value.(type) {
	case Number:
		return d.convertJSONNumber(json.Number(v))
	case json.Number:
		return d.convertJSONNumber(v)
	case map[string]any:
		for key, val := range v {
			v[key] = d.convertNumbersInPlace(val)
		}
		return v
	case []any:
		for i, val := range v {
			v[i] = d.convertNumbersInPlace(val)
		}
		return v
	default:
		return v
	}
}

// convertJSONNumber converts json.Number with precision handling PERFORMANCE: Optimized to minimize allocations and use manual parsing where possible
func (d *numberPreservingDecoder) convertJSONNumber(num json.Number) any {
	numStr := string(num)
	numLen := len(numStr)

	// Fast path for single digits
	if numLen == 1 {
		c := numStr[0]
		if c >= '0' && c <= '9' {
			return int(c - '0')
		}
	}

	// PERFORMANCE: Single scan to detect number format
	hasDecimal := false
	hasScientific := false
	for i := range numLen {
		c := numStr[i]
		switch c {
		case '.':
			hasDecimal = true
		case 'e', 'E':
			hasScientific = true
		}
	}

	// Fast path for small integers without decimal or scientific notation
	if !hasDecimal && !hasScientific && numLen <= 10 {
		// Try manual parsing for small integers
		negative := false
		start := 0
		if numStr[0] == '-' {
			negative = true
			start = 1
		}

		if numLen-start > 0 && numLen-start <= 10 {
			var result int64
			valid := true
			for i := start; i < numLen; i++ {
				c := numStr[i]
				if c < '0' || c > '9' {
					valid = false
					break
				}
				result = result*10 + int64(c-'0')
			}
			if valid {
				if negative {
					result = -result
				}
				// Check if it fits in int32
				if result >= -2147483648 && result <= 2147483647 {
					return int(result)
				}
				return result
			}
		}
	}

	// Integer parsing with optimized range checking
	if !hasDecimal && !hasScientific {
		if i, err := strconv.ParseInt(numStr, 10, 64); err == nil {
			// Use bit operations for faster range checking
			if i >= -2147483648 && i <= 2147483647 { // int32 range
				return int(i)
			}
			return i
		}

		// Try uint64 for large positive numbers
		if u, err := strconv.ParseUint(numStr, 10, 64); err == nil {
			return u
		}

		// Number too large for standard types, preserve as Number for type safety
		return Number(numStr)
	}

	// Handle "clean" floats (ending with .0)
	if hasDecimal && numLen > 2 && numStr[numLen-2] == '.' && numStr[numLen-1] == '0' {
		intStr := numStr[:numLen-2]
		if i, err := strconv.ParseInt(intStr, 10, 64); err == nil {
			if i >= -2147483648 && i <= 2147483647 {
				return int(i)
			}
			return i
		}
		// If integer conversion fails, try to parse as float
		if f, err := strconv.ParseFloat(numStr, 64); err == nil {
			return f
		}
		// Last resort: return as Number to maintain numeric type identity
		return Number(numStr)
	}

	// Handle decimal numbers with precision checking
	if hasDecimal && !hasScientific {
		if f, err := strconv.ParseFloat(numStr, 64); err == nil {
			// Always return the float64 value to maintain numeric type consistency
			// Precision checking is less important than type consistency
			return f
		}
		// If parsing fails, return as Number to maintain numeric type identity
		return Number(numStr)
	}

	// Handle scientific notation
	if hasScientific {
		if f, err := strconv.ParseFloat(numStr, 64); err == nil {
			return f
		}
	}

	// Fallback: return as Number to maintain numeric type identity
	return Number(numStr)
}

// preservingUnmarshal unmarshals JSON with number preservation,
// single-pass decoding into json.Number followed by direct type conversion for target types that support it (skipping a marshal/unmarshal round trip).
// When disallowUnknown is set, struct destinations reject unknown input keys,
// matching encoding/json Decoder.DisallowUnknownFields semantics.
// assignMapTargetPreserve lands a freshly decoded-and-converted map tree in the caller's
// map[string]any target with stdlib UseNumber-decode semantics: a nil target is established
// fresh ("Unmarshal first establishes a map"); a non-nil target MERGES — input keys overwrite,
// pre-existing keys survive, an explicit null value stores nil (the same contract
// mergeUseNumberMap replicates for Decoder.Decode's UseNumber branch and
// TestDecoder_UseNumberObjectIntoMap/prefilledMapMerges pins). SP-001 R2 unified the preserve
// route to these semantics: it previously replaced wholesale, silently dropping
// caller-accumulated keys and diverging from both the no-preserve route and the documented
// UseNumber-parity intent. Null roots never reach this helper — the callers' map assertion
// fails on them and the fallback produces stdlib's set-to-nil verdict.
func assignMapTargetPreserve(t *map[string]any, m map[string]any) {
	if *t == nil {
		*t = m
		return
	}
	maps.Copy(*t, m)
}

// assignSliceTargetPreserve is assignMapTargetPreserve for []any targets: a nil target gets
// the fresh tree; a non-nil target gets stdlib's reset semantics ("resets the slice length to
// zero and then appends") — length set to the decode's length with the backing array reused
// when it fits (aliasing callers observe in-place overwrites), reallocated when the decode
// outgrows it; an empty decode leaves a non-nil empty slice (stdlib's empty-array special case).
func assignSliceTargetPreserve(t *[]any, s []any) {
	if *t == nil {
		*t = s
		return
	}
	cur := *t
	if n := len(s); n <= cap(cur) {
		out := cur[:n]
		copy(out, s)
		*t = out
		return
	}
	*t = append(cur[:0], s...)
}

func preservingUnmarshal(data []byte, v any, preserveNumbers bool, disallowUnknown bool) error {
	if !preserveNumbers {
		if disallowUnknown {
			decoder := json.NewDecoder(bytes.NewReader(data))
			decoder.DisallowUnknownFields()
			// Decoder-based branch — enforce single-value
			// semantics like the json.Unmarshal branches (see decodeSingleValue).
			return decodeSingleValue(decoder, v)
		}
		// v may implement UnmarshalJSON — stdlib re-panics those on json/v2
		// toolchains (see unmarshalStdSafe).
		return unmarshalStdSafe(data, v)
	}

	// Use json.Number for preservation
	// PERFORMANCE: Use bytes.NewReader to avoid string(data) allocation
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()

	// Direct decoding for *any avoids a double conversion
	if anyPtr, ok := v.(*any); ok {
		var temp any
		// See decodeSingleValue — reject trailing content.
		if err := decodeSingleValue(decoder, &temp); err != nil {
			return err
		}
		// Convert json.Number to our Number type for consistency
		*anyPtr = decoderPreserve.convertNumbers(temp)
		return nil
	}

	// For other target types, we still need the conversion step
	// but we optimize by reusing the decoder's buffer
	var temp any
	// See decodeSingleValue — reject trailing content.
	if err := decodeSingleValue(decoder, &temp); err != nil {
		return err
	}

	// Convert numbers and then marshal/unmarshal to target type
	converted := decoderPreserve.convertNumbers(temp)

	// For map[string]any and []any targets, direct type assertion avoids the marshal/unmarshal
	// overhead. Same assign-or-merge semantics as decodePreservingTypedBytes' shortcut
	// (assignMapTargetPreserve/assignSliceTargetPreserve): nil targets established fresh,
	// non-nil targets merged/reset per the stdlib UseNumber contract — the preserve route's
	// former wholesale replace dropped pre-existing caller keys.
	switch target := v.(type) {
	case *map[string]any:
		if m, ok := converted.(map[string]any); ok {
			assignMapTargetPreserve(target, m)
			return nil
		}
	case *[]any:
		if s, ok := converted.([]any); ok {
			assignSliceTargetPreserve(target, s)
			return nil
		}
	}

	// Fallback: marshal and unmarshal for complex types (structs, custom types)
	convertedBytes, err := json.Marshal(converted)
	if err != nil {
		return err
	}
	if disallowUnknown {
		// v may implement UnmarshalJSON — a panic inside it is re-panicked by stdlib on json/v2
		// toolchains; convert to an error.
		decoder := json.NewDecoder(bytes.NewReader(convertedBytes))
		decoder.DisallowUnknownFields()
		return decodeStdSafe(decoder, v)
	}

	return unmarshalStdSafe(convertedBytes, v)
}

// decodeStdSafe is unmarshalStdSafe for a json.Decoder stream: a panic inside a user UnmarshalJSON/UnmarshalText is converted to an error.
func decodeStdSafe(decoder *json.Decoder, v any) (err error) {
	defer func() {
		if r := recover(); r != nil {
			// newClassifiedPanicError: same classification as the encode pair — a user
			// UnmarshalJSON panic value can embed caller data (Error() text unchanged).
			err = newClassifiedPanicError(fmt.Sprintf("json: error decoding into %T: panic: %v", v, r))
		}
	}()
	return decoder.Decode(v)
}
