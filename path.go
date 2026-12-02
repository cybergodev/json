package json

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/cybergodev/json/internal"
)

// Parse parses a JSON string into the provided target with improved error handling.
// This is the core parsing method that supports both standard and number-preserving modes.
//
// Parameters:
//   - jsonStr: the JSON string to parse
//   - target: pointer to the target variable where parsed data will be stored
//   - opts: optional Config for parsing options (e.g., PreserveNumbers)
//
// Errors:
//   - ErrProcessorClosed: processor has been closed
//   - ErrInvalidJSON: jsonStr is not valid JSON
//   - ErrSizeLimit: JSON exceeds MaxJSONSize
//   - ErrTypeMismatch: JSON structure doesn't match target type
//
// Example:
//
//	// Parse into map
//	var obj map[string]any
//	err := processor.Parse(`{"name":"Alice"}`, &obj)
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
//	err := processor.Parse(`{"price":19.99}`, &data, cfg)
func (p *Processor) Parse(jsonStr string, target any, cfg ...Config) error {
	// D-002/R9 (m3): concurrency governance for the whole parse — in-flight
	// registration (so Close() drains via waitForActiveOps) plus the
	// MaxConcurrency slot. Parse touches the security validator and is the
	// entry funnel for Unmarshal's cfg path, GetCompiled, and the file/reader
	// loaders. No governed callee: the fast paths below call stdlib/decoder
	// directly (parseJSON never routes back into a governed op), so the
	// acquire is never nested.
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
			// patterns). GEN-001 P1: honor the processor's baked SkipValidation —
			// previously only the cfg path below respected it, so a processor
			// built with SkipValidation still pattern-scanned every no-cfg call.
			if p.config.SkipValidation {
				if err := p.validateInputEssential(jsonStr); err != nil {
					return err
				}
			} else if err := p.validateInput(jsonStr); err != nil {
				return err
			}
			if err := json.Unmarshal(stringToBytes(jsonStr), target); err != nil {
				return &JsonsError{
					Op: "parse",
					// R6 (m10): identical wrapper to the options-resolved fast
					// path below — the same failure class must not produce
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

	// GEN-001 P0-3: honor SkipValidation exactly like the operation funnel
	// (validateOperationInputHashed) — with it set, only the essential
	// size/depth/container limits run. Without this, the documented
	// "SkipValidation: true for stdlib-exact behavior" escape hatch
	// (COMPATIBILITY.md) was dead for Unmarshal/Parse with a per-call cfg:
	// content patterns were still rejected.
	if options.SkipValidation {
		if err := p.validateInputEssential(jsonStr); err != nil {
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

	// D-002/R8 (C1): no-cfg calls resolve PreserveNumbers from the processor's
	// baked configuration — the shared singleton carries false and previously
	// won every no-cfg call, so Parse/ParseAny silently parsed with stdlib
	// float64 semantics on a PreserveNumbers processor. A supplied cfg still
	// REPLACES the setting (D-006). See parseJSON for the sibling fix.
	// R5回查: resolved via the shared D-006 helper like every other boolean
	// option read (the hand-rolled singleton comparison bypassed it).
	preserveNumbers := resolveBoolOption(len(cfg) > 0, options.PreserveNumbers, p.config.PreserveNumbers)

	// PERFORMANCE: Fast path for the most common case — parsing into *any
	// without number preservation. Avoids the fmt.Sprintf allocation for error wrapping
	// and skips the preservingUnmarshal indirection.
	if _, ok := target.(*any); ok && !preserveNumbers {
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
		// Use numberPreservingDecoder to keep json.Number as-is
		decoder := newNumberPreservingDecoder(true)
		data, err := decoder.decodeToAny(jsonStr)
		if err != nil {
			return &JsonsError{
				Op:      "parse",
				Message: fmt.Sprintf("invalid JSON for target type %T: %v", target, err),
				Err:     ErrInvalidJSON,
			}
		}

		// For *any type, directly assign the result
		if anyPtr, ok := target.(*any); ok {
			*anyPtr = data
			return nil
		}

		// For other types, use custom encoder/decoder to preserve numbers
		config := PrettyConfig()
		config.PreserveNumbers = true

		encoder := newCustomEncoder(config)
		defer encoder.close()

		encodedJSON, err := encoder.encode(data)
		if err != nil {
			return &JsonsError{
				Op:      "parse",
				Message: fmt.Sprintf("failed to encode data for target type %T", target),
				Err:     err,
			}
		}

		// Use number-preserving unmarshal for final conversion
		if err := preservingUnmarshal(stringToBytes(encodedJSON), target, true, options.DisallowUnknown); err != nil {
			return &JsonsError{
				Op:      "parse",
				Message: fmt.Sprintf("invalid JSON for target type %T: %v", target, err),
				Err:     ErrInvalidJSON,
			}
		}
	} else {
		// Standard parsing without number preservation
		if err := preservingUnmarshal(stringToBytes(jsonStr), target, false, options.DisallowUnknown); err != nil {
			return &JsonsError{
				Op:      "parse",
				Message: fmt.Sprintf("invalid JSON for target type %T: %v", target, err),
				Err:     ErrInvalidJSON,
			}
		}
	}

	return nil
}

// ParseAny parses a JSON string and returns the result as any.
// This method provides the same behavior as the package-level Parse function.
// Use Parse when you need to unmarshal into a specific target type.
//
// Errors:
//   - ErrProcessorClosed: processor has been closed
//   - ErrInvalidJSON: jsonStr is not valid JSON
//   - ErrSizeLimit: JSON exceeds MaxJSONSize
//
// Example:
//
//	data, err := processor.ParseAny(`{"name": "Alice"}`)
//	if err != nil {
//	    // Handle error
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

// Valid validates JSON format. Despite the historical wording below, this
// FULLY parses and materializes the document tree (via the number-preserving
// decoder), so it is far heavier than encoding/json.Valid's pure syntax scan;
// the cost buys the security-limit and error-detail behavior of this package.
// Returns (true, nil) if valid, (false, error) if invalid.
// The error contains details about what makes the JSON invalid.
//
// Errors:
//   - ErrProcessorClosed: processor has been closed
//   - ErrInvalidJSON: jsonStr is not valid JSON (returned with false)
//   - ErrSizeLimit: JSON exceeds MaxJSONSize
//
// Example:
//
//	valid, err := processor.Valid(`{"name":"Alice"}`)
//	if err != nil {
//	    // Handle validation error
//	}
//	if valid {
//	    // JSON is valid
//	}
func (p *Processor) Valid(jsonStr string, cfg ...Config) (bool, error) {
	// D-002/R9 (m3): governance (Close-drain + MaxConcurrency) — Valid reads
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

	// Validate input and build the cache key in one step (P-001: one FNV scan
	// of the document instead of two — validation self-hash + key build).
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

	// Cache result if enabled
	p.setCachedResult(cacheKey, true, options)

	return true, nil
}

// ValidBytes validates JSON format from byte slice (matches encoding/json.Valid signature)
// This method provides compatibility with the standard library's json.Valid function.
// The conversion is zero-copy (unsafe string view — Valid only reads).
// SEMANTICS (AD-002 disclosure): unlike encoding/json.Valid, this runs the
// processor's full validation funnel (security limits + governance), so it is
// considerably heavier than a pure syntax scan.
func (p *Processor) ValidBytes(data []byte) bool {
	valid, err := p.Valid(internal.BytesToString(data))
	return err == nil && valid
}

// stringToBytes converts string to []byte without copying. It delegates to
// internal.StringToBytes, which reinterprets the string's backing array via
// unsafe — see that function for the TOCTOU contract. SAFETY: the returned
// slice MUST NOT be mutated; all callers in this package pass it to read-only
// consumers (io.Writer.Write, json.Unmarshal, escape scanners). Prefer
// []byte(s) when mutation is required.
func stringToBytes(s string) []byte {
	return internal.StringToBytes(s)
}

// parsePathGuarded invokes a user-installed CustomPathParser, converting a
// panic inside the user implementation into an error. ParsePath runs inside
// every path-taking operation (Get, Set, Delete, iteration), so without this
// guard a misbehaving parser would crash the caller through any public API.
func parsePathGuarded(parser PathParser, path string) (segments []internal.PathSegment, err error) {
	// SAFETY (SEC-003): user-implemented extension point — mirrors the hook
	// guards in interfaces.go (hookChain.executeBefore/executeAfter).
	defer func() {
		if r := recover(); r != nil {
			segments = nil
			err = fmt.Errorf("custom path parser panicked: %v", r)
		}
	}()
	return parser.ParsePath(path)
}

// splitPath splits a path into segments for the segment-based walkers
// (Set's operation path, Delete's dot notation). M20 (AD-002): the standard
// branch delegates to the single canonical parser (internal.ParsePath) — the
// former SplitPathIntoSegments chain was a second, diverging parser: it
// silently accepted step-0 slices and empty extraction keys where ParsePath
// errors, and mis-parsed "[*]" as index 0. Those two accepted-shape inputs
// now error exactly like Get on the same path; every other validated shape
// parsed identically (verified by the M20 differential harness).
// D-002 (M33): when Config.CustomPathParser is installed it replaces the
// standard splitter entirely — its dot/bracket assumptions do not hold for
// custom syntaxes, and the caller-provided scratch slice is not reused
// (custom parsers return their own storage).
func (p *Processor) splitPath(path string, segments []internal.PathSegment) ([]internal.PathSegment, error) {
	if p.config.CustomPathParser != nil {
		return parsePathGuarded(p.config.CustomPathParser, path)
	}

	// ParsePath returns SHARED cached segments on hit — clone into the
	// caller's scratch buffer so the pooled storage is reused and the parse
	// cache is never aliased by walker-visible slices. The caller assigns the
	// returned slice back into its pooled pointer.
	parsed, err := internal.ParsePath(path)
	if err != nil {
		return nil, err
	}
	out := segments[:0]
	out = append(out, parsed...)
	return out, nil
}

// parsePath splits a path into string segments. Non-complex (pure dot
// notation) paths — the only kind Delete's dot-notation walker routes here —
// are split escape-aware with empty parts dropped, so "a\.b" resolves to the
// literal key "a.b" like Get and Set do (D-002: the previous raw
// strings.Split produced ["a\", "b"] and Delete failed with "path not found:
// a\" while Get succeeded). Complex paths keep the historical
// segment.String() rendering for direct callers.
func (p *Processor) parsePath(path string) ([]string, error) {
	if path == "" {
		return []string{}, nil
	}

	// AD-002 P1 (C4): same ownership rule as setValueDotNotationWithCreation —
	// custom-parser results (their own storage) must never be assigned into
	// the pooled pointer, or putPathSegments pools the parser's slice.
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

// renderPathSegments converts parsed segments to their walker string form —
// complex paths use the segment String() rendering, dot-notation paths keep
// numeric indexes as numeric strings. Shared by the pooled and custom-parser
// branches of parsePath (AD-002 P1 C4).
func renderPathSegments(segments []internal.PathSegment, complexPath bool, path string) ([]string, error) {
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
			// them against []any parents (previously strings.Split produced
			// "0" as a plain part).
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
		if index := p.parseArrayIndex(property); index >= 0 && index < len(v) {
			return propertyAccessResult{value: v[index], exists: true}
		}
		return propertyAccessResult{exists: false}

	default:
		if structValue := p.handleStructAccess(data, property); structValue != nil {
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
// Use decoderNoPreserve (preserveNumbers=false) for standard decoding and
// decoderPreserve (preserveNumbers=true) for number-preserving decoding.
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

// decodeSingleValue decodes exactly one JSON value from decoder into v and
// rejects trailing content. json.Decoder.Decode consumes only the FIRST value
// and silently ignores the rest, so a decoder-based branch without this probe
// accepts `{"a":1}{"b":2}` where json.Unmarshal (used by every branch that can)
// rejects it with "invalid character after top-level value" (D-002/R11 C1 —
// CompareJSON reported false-equal on garbage-tailed input through exactly
// this hole). A remainder of pure whitespace still succeeds — Token skips it
// and returns io.EOF — matching stdlib whole-document semantics.
func decodeSingleValue(decoder *json.Decoder, v any) (err error) {
	// SEC-003: v may be a user type whose UnmarshalJSON panics — stdlib
	// re-panics those on json/v2 toolchains; convert to an error.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("json: error decoding into %T: panic: %v", v, r)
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
	if !d.preserveNumbers {
		// Fast path: use standard JSON decoding without number preservation
		var result any
		if err := json.Unmarshal(stringToBytes(jsonStr), &result); err != nil {
			return nil, err
		}
		return result, nil
	}

	// Create a new decoder for each call (json.Decoder cannot be reused with different inputs)
	decoder := json.NewDecoder(strings.NewReader(jsonStr))
	decoder.UseNumber()

	var result any
	// D-002/R11 (C1): decodeSingleValue enforces the same trailing-content
	// rejection the stdlib branch above gets from json.Unmarshal.
	if err := decodeSingleValue(decoder, &result); err != nil {
		return nil, err
	}

	// Convert json.Number to our Number type for encoding/json.UseNumber compatibility
	result = d.convertStdJSONNumbers(result)
	return result, nil
}

// convertStdJSONNumbers converts standard library json.Number to our Number type.
// This preserves the original number representation for UseNumber() compatibility.
func (d *numberPreservingDecoder) convertStdJSONNumbers(value any) any {
	switch v := value.(type) {
	case json.Number:
		return Number(string(v))
	case map[string]any:
		result := make(map[string]any, len(v))
		for key, val := range v {
			result[key] = d.convertStdJSONNumbers(val)
		}
		return result
	case []any:
		result := make([]any, len(v))
		for i, val := range v {
			result[i] = d.convertStdJSONNumbers(val)
		}
		return result
	default:
		return v
	}
}

// convertNumbers recursively converts json.Number to native types (int, float64) when possible,
// falling back to Number type for very large numbers. Used by preservingUnmarshal.
func (d *numberPreservingDecoder) convertNumbers(value any) any {
	switch v := value.(type) {
	case json.Number:
		return d.convertJSONNumber(v)
	case map[string]any:
		// Pre-allocate map with known size for better performance
		result := make(map[string]any, len(v))
		for key, val := range v {
			result[key] = d.convertNumbers(val)
		}
		return result
	case []any:
		// Pre-allocate slice with known size
		result := make([]any, len(v))
		for i, val := range v {
			result[i] = d.convertNumbers(val)
		}
		return result
	default:
		return v
	}
}

// convertJSONNumber converts json.Number with precision handling
// PERFORMANCE: Optimized to minimize allocations and use manual parsing where possible
func (d *numberPreservingDecoder) convertJSONNumber(num json.Number) any {
	numStr := string(num)
	numLen := len(numStr)

	// Ultra-fast path for single digits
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

// preservingUnmarshal unmarshals JSON with number preservation
// OPTIMIZED: Uses single-pass decoding with json.Number, then direct type conversion
// to avoid the overhead of marshal/unmarshal cycle for target types that support it.
// When disallowUnknown is set, struct destinations reject unknown input keys,
// matching encoding/json Decoder.DisallowUnknownFields semantics.
func preservingUnmarshal(data []byte, v any, preserveNumbers bool, disallowUnknown bool) error {
	if !preserveNumbers {
		if disallowUnknown {
			decoder := json.NewDecoder(bytes.NewReader(data))
			decoder.DisallowUnknownFields()
			// D-002/R11 (C1): decoder-based branch — enforce single-value
			// semantics like the json.Unmarshal branches (see decodeSingleValue).
			return decodeSingleValue(decoder, v)
		}
		// SEC-003: v may implement UnmarshalJSON — stdlib re-panics those on
		// json/v2 toolchains (see unmarshalStdSafe).
		return unmarshalStdSafe(data, v)
	}

	// Use json.Number for preservation
	// PERFORMANCE: Use bytes.NewReader to avoid string(data) allocation
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()

	// OPTIMIZED: Try direct decoding for *any type to avoid double conversion
	if anyPtr, ok := v.(*any); ok {
		var temp any
		// D-002/R11 (C1): see decodeSingleValue — reject trailing content.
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
	// D-002/R11 (C1): see decodeSingleValue — reject trailing content.
	if err := decodeSingleValue(decoder, &temp); err != nil {
		return err
	}

	// Convert numbers and then marshal/unmarshal to target type
	converted := decoderPreserve.convertNumbers(temp)

	// OPTIMIZED: For map[string]any and []any targets, use direct type assertion
	// to avoid the marshal/unmarshal overhead
	switch target := v.(type) {
	case *map[string]any:
		if m, ok := converted.(map[string]any); ok {
			*target = m
			return nil
		}
	case *[]any:
		if s, ok := converted.([]any); ok {
			*target = s
			return nil
		}
	}

	// Fallback: marshal and unmarshal for complex types (structs, custom types)
	convertedBytes, err := json.Marshal(converted)
	if err != nil {
		return err
	}
	if disallowUnknown {
		// SEC-003: v may implement UnmarshalJSON — a panic inside it is
		// re-panicked by stdlib on json/v2 toolchains; convert to an error.
		decoder := json.NewDecoder(bytes.NewReader(convertedBytes))
		decoder.DisallowUnknownFields()
		return decodeStdSafe(decoder, v)
	}

	return unmarshalStdSafe(convertedBytes, v)
}

// decodeStdSafe is unmarshalStdSafe for a json.Decoder stream: a panic inside
// a user UnmarshalJSON/UnmarshalText is converted to an error (SEC-003).
func decodeStdSafe(decoder *json.Decoder, v any) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("json: error decoding into %T: panic: %v", v, r)
		}
	}()
	return decoder.Decode(v)
}
