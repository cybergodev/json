package json

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"math/big"
	"net"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Lazy-initialized regex patterns for schema validation PERFORMANCE: Using sync.OnceValue to defer compilation until first use This avoids init-time overhead when schema validation isn't needed
var (
	// emailLocalRegex validates local part of email addresses
	emailLocalRegex = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`^[a-zA-Z0-9._%+-]+$`)
	})
	// emailDomainRegex validates domain part of email addresses
	emailDomainRegex = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`^[a-zA-Z0-9.-]+$`)
	})
	// uuidRegex validates UUID format (v4 pattern)
	uuidRegex = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	})
)

// ValidateSchema validates JSON data against a schema.
//
// Schema violations are reported as the returned []ValidationError slice;
// the error return value is non-nil only for parse or setup failures.
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - ErrInvalidJSON: jsonStr is not valid JSON
// - ErrSizeLimit: jsonStr exceeds MaxJSONSize
// - a JsonsError (errOperationFailed) when schema is nil
func (p *Processor) ValidateSchema(jsonStr string, schema *Schema, cfg ...Config) (violations []ValidationError, err error) {
	// SAFETY: see Get — internal panics surface as an error, not a crash.
	defer func() {
		if r := recover(); r != nil {
			violations = nil
			err = recoverInternalPanic("ValidateSchema", r)
		}
	}()

	// Governance — validator + parseJSON (ungoverned callee),
	// so no nesting.
	if err := p.beginGovernedOp(); err != nil {
		return nil, err
	}
	defer p.endGovernedOp()

	options, err := p.prepareOptions(cfg...)
	if err != nil {
		return nil, err
	}
	defer releaseConfig(options)

	// Honor SkipValidation like the other input funnels.
	if p.effectiveSkipValidation(options) {
		if err := p.validateInputEssentialFor(jsonStr, options); err != nil {
			return nil, err
		}
	} else if err := p.validateInputForOptions(jsonStr, options); err != nil {
		return nil, err
	}

	if schema == nil {
		return nil, &JsonsError{
			Op:      "validate_schema",
			Message: "schema cannot be nil",
			Err:     errOperationFailed,
		}
	}

	// Parse JSON. parseJSON (not p.Parse): the input was validated
	// above, so the sentinel-dereferencing p.Parse call would re-validate through a transient
	// securityValidator on every schema check.
	data, err := p.parseJSON(jsonStr, "validate_schema", "", options)
	if err != nil {
		return nil, err
	}

	// Valid against schema. The recursion cap follows the per-call config
	// (options.MaxNestingDepthSecurity, resolved+clamped by prepareOptions)
	// instead of a hardcoded constant — the document decoder already rejects
	// nesting beyond the same limit, so a fixed 200 here made the schema walk
	// silently more permissive than the parse gate under a tightened cfg.
	maxDepth := options.MaxNestingDepthSecurity
	if maxDepth <= 0 {
		maxDepth = DefaultMaxNestingDepth
	}
	var errors []ValidationError
	p.validateValue(data, schema, "", &errors, 0, maxDepth)

	return errors, nil
}

// validateValue validates a value against a schema with improved performance.
// depth bounds the schema recursion: Schema is a recursive type,
// so a self-referential schema (s.Items = s) would otherwise recurse until the goroutine stack is exhausted —
// a fatal, unrecoverable crash. maxDepth is the effective per-call cap (see ValidateSchema).
func (p *Processor) validateValue(value any, schema *Schema, path string, errors *[]ValidationError, depth int, maxDepth int) {
	if schema == nil {
		return
	}

	if depth > maxDepth {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("schema nesting exceeds maximum depth %d", maxDepth),
		})
		return
	}

	// Constant value validation
	// Const: hasConst carries the presence signal (nil Const is ambiguous — AUDIT-003 made
	// {"const": null} expressible via SchemaConfig.HasConst); a struct-literal non-nil Const
	// enforces exactly as before.
	// JSON Schema keyword independence: a const/enum MISS is appended WITHOUT returning —
	// the early return suppressed the sibling keyword checks (type, minLength, minimum, ...),
	// so consumers gating on the violation list saw a truncated set.
	if schema.Const != nil || schema.hasConst {
		if !p.valuesEqual(value, schema.Const) {
			*errors = append(*errors, ValidationError{
				Path:    path,
				Message: fmt.Sprintf("value must be constant: %s", truncateString(fmt.Sprintf("%v", schema.Const), errDisplayMaxLen)),
			})
		}
	}

	// Enum validation
	if len(schema.Enum) > 0 {
		found := false
		for _, enumValue := range schema.Enum {
			if p.valuesEqual(value, enumValue) {
				found = true
				break
			}
		}
		if !found {
			// VALUE REDACTION (errDisplayMaxLen policy, CWE-209 parity with JsonsError.Error()):
			// the document value can carry secrets or raw newlines — cap both the value and the
			// enum list render so ValidationError.Message stays log-safe when callers print it.
			*errors = append(*errors, ValidationError{
				Path: path,
				Message: fmt.Sprintf("value '%s' is not in allowed enum values: %s",
					truncateString(fmt.Sprintf("%v", value), errDisplayMaxLen),
					truncateString(fmt.Sprintf("%v", schema.Enum), errDisplayMaxLen)),
			})
		}
	}

	// Type validation
	if schema.Type != "" {
		if !p.validateType(value, schema.Type) {
			*errors = append(*errors, ValidationError{
				Path:    path,
				Message: fmt.Sprintf("expected type %s, got %T", schema.Type, value),
			})
			return
		}
	}

	// Type-specific validations using switch for better performance
	switch schema.Type {
	case "object":
		if obj, ok := value.(map[string]any); ok {
			p.validateObject(obj, schema, path, errors, depth, maxDepth)
		}
	case "array":
		if arr, ok := value.([]any); ok {
			p.validateArray(arr, schema, path, errors, depth, maxDepth)
		}
	case "string":
		if str, ok := value.(string); ok {
			p.validateString(str, schema, path, errors)
		}
	case "number", "integer":
		// "integer" values passed validateType above (integral only); their numeric range
		// constraints share validateNumber with "number".
		p.validateNumber(value, schema, path, errors)
	case "":
		// JSON Schema keyword applicability: constraint keywords (required, properties,
		// minItems, pattern, minimum, ...) apply by the VALUE's runtime type even when the
		// schema declares no `type` keyword — a type-less schema (`{"required": ["id"]}` is
		// a complete, common schema) previously enforced none of them (fail-open).
		// validateNumber rejects non-numeric values internally, mirroring the "number" case.
		switch v := value.(type) {
		case map[string]any:
			p.validateObject(v, schema, path, errors, depth, maxDepth)
		case []any:
			p.validateArray(v, schema, path, errors, depth, maxDepth)
		case string:
			p.validateString(v, schema, path, errors)
		default:
			p.validateNumber(value, schema, path, errors)
		}
	}
}

// validateType checks if a value matches the expected type
func (p *Processor) validateType(value any, expectedType string) bool {
	switch expectedType {
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "number":
		switch value.(type) {
		case int, int8, int16, int32, int64,
			uint, uint8, uint16, uint32, uint64,
			float32, float64,
			Number, json.Number:
			// Number/json.Number appear when the document is parsed with PreserveNumbers;
			// without these cases every number under that config fails type checks ("expected
			// type number, got json.Number").
			return true
		}
		return false
	case "integer":
		// JSON Schema semantics: any mathematically integral value qualifies (1, 1.0, and 1e2
		// are all valid integers), so floats are accepted when they carry no fractional part.
		// Number literals are checked by value via Float64, mirroring
		// validateNumber's PreserveNumbers handling.
		switch v := value.(type) {
		case int, int8, int16, int32, int64,
			uint, uint8, uint16, uint32, uint64:
			return true
		case float32:
			f := float64(v)
			return !math.IsNaN(f) && !math.IsInf(f, 0) && f == math.Trunc(f)
		case float64:
			return !math.IsNaN(v) && !math.IsInf(v, 0) && v == math.Trunc(v)
		case Number:
			f, err := v.Float64()
			return err == nil && f == math.Trunc(f)
		case json.Number:
			f, err := v.Float64()
			return err == nil && f == math.Trunc(f)
		}
		return false
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "null":
		return value == nil
	}
	return false
}

// validateObject validates an object against a schema with type safety
func (p *Processor) validateObject(obj map[string]any, schema *Schema, path string, errors *[]ValidationError, depth int, maxDepth int) {
	// Required properties validation
	for _, required := range schema.Required {
		if _, exists := obj[required]; !exists {
			*errors = append(*errors, ValidationError{
				Path:    p.joinPath(path, required),
				Message: fmt.Sprintf("required property '%s' is missing", required),
			})
		}
	}

	// Valid properties — in sorted key order so the reported error list is deterministic (map
	// iteration order is randomized per call, which would shuffle the order of "additional
	// property" and nested errors).
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		val := obj[key]
		if propSchema, exists := schema.Properties[key]; exists {
			p.validateValue(val, propSchema, p.joinPath(path, key), errors, depth+1, maxDepth)
		} else if !schema.AdditionalProperties {
			*errors = append(*errors, ValidationError{
				Path:    p.joinPath(path, key),
				Message: fmt.Sprintf("additional property '%s' is not allowed", key),
			})
		}
	}
}

// validateArray validates an array against a schema with type safety
func (p *Processor) validateArray(arr []any, schema *Schema, path string, errors *[]ValidationError, depth int, maxDepth int) {
	arrLen := len(arr)

	// Array length validation
	if schema.hasMinItems && arrLen < schema.MinItems {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("array length %d is less than minimum %d", arrLen, schema.MinItems),
		})
	}

	if schema.hasMaxItems && arrLen > schema.MaxItems {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("array length %d exceeds maximum %d", arrLen, schema.MaxItems),
		})
	}

	// Unique items validation. NUMERIC uniqueness is value-based (1 == 1.0 == Number("1")),
	// normalized through the same numericAsFloat the enum check (valuesEqual) uses — the
	// former %T-keyed map treated Number("1") and float64(1) as distinct under PreserveNumbers,
	// contradicting that check in the same file. Non-numbers keep the type-qualified
	// %T:%v key: %v alone collides across JSON types ([1, "1"] both render "1"); Go's sorted %v
	// rendering keeps container keys deterministic.
	// LIMIT (see the AUDIT-003 note in validateNumberConstraints): numeric dedup keys off
	// the float64 view, so two distinct integer literals ≥ 2^53 that round identically
	// compare EQUAL — UniqueItems has no exact-integer mechanism.
	if schema.UniqueItems {
		seen := make(map[string]bool)
		seenNums := make(map[float64]bool)
		for i, item := range arr {
			dup := false
			if f, ok := numericAsFloat(item); ok {
				dup = seenNums[f]
				seenNums[f] = true
			} else {
				itemStr := fmt.Sprintf("%T:%v", item, item)
				dup = seen[itemStr]
				seen[itemStr] = true
			}
			if dup {
				*errors = append(*errors, ValidationError{
					Path:    fmt.Sprintf("%s[%d]", path, i),
					Message: fmt.Sprintf("duplicate item found: %s", truncateString(fmt.Sprintf("%v", item), errDisplayMaxLen)),
				})
			}
		}
	}

	// Validate items
	if schema.Items != nil {
		for i, item := range arr {
			itemPath := fmt.Sprintf("%s[%d]", path, i)
			p.validateValue(item, schema.Items, itemPath, errors, depth+1, maxDepth)
		}
	}
}

// validateString validates a string against a schema with type safety
func (p *Processor) validateString(str string, schema *Schema, path string, errors *[]ValidationError) {
	// Length validation
	strLen := utf8.RuneCountInString(str)
	if schema.hasMinLength && strLen < schema.MinLength {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("string length %d is less than minimum %d", strLen, schema.MinLength),
		})
	}

	if schema.hasMaxLength && strLen > schema.MaxLength {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("string length %d exceeds maximum %d", strLen, schema.MaxLength),
		})
	}

	// Pattern validation (regular expression) Lazily compile and cache the regex via sync.Once
	// so a shared *Schema is safe for concurrent validation. (*regexp.Regexp).MatchString
	// is itself goroutine-safe, so only the one-time compile needs guarding. A compile error
	// is cached and re-reported on every validation rather than silently passing.
	if schema.Pattern != "" {
		schema.patternOnce.Do(func() {
			schema.compiledPattern, schema.patternErr = regexp.Compile(schema.Pattern)
		})
		if schema.patternErr != nil {
			// Report the schema-author error but do NOT return: the early return also
			// skipped Format validation, so a non-compiling pattern silently disabled
			// the format gate for every string under this schema node.
			*errors = append(*errors, ValidationError{
				Path:    path,
				Message: fmt.Sprintf("invalid pattern '%s': %v", truncateString(schema.Pattern, errDisplayMaxLen), schema.patternErr),
			})
		} else if !schema.compiledPattern.MatchString(str) {
			// VALUE REDACTION: the failing string may be a secret — cap the embed at the
			// library-wide display limit (see the enum message above).
			*errors = append(*errors, ValidationError{
				Path:    path,
				Message: fmt.Sprintf("string '%s' does not match pattern '%s'", truncateString(str, errDisplayMaxLen), truncateString(schema.Pattern, errDisplayMaxLen)),
			})
		}
	}

	// Format validation
	if schema.Format != "" {
		p.validateStringFormat(str, schema.Format, path, errors)
	}
}

// validateNumber validates a number against a schema
func (p *Processor) validateNumber(value any, schema *Schema, path string, errors *[]ValidationError) {
	var num float64
	// Cover every numeric kind validateType accepts for "number"; skipping a kind here would
	// silently skip the range constraints for that type.
	switch v := value.(type) {
	case int:
		num = float64(v)
	case int8:
		num = float64(v)
	case int16:
		num = float64(v)
	case int32:
		num = float64(v)
	case int64:
		num = float64(v)
	case uint:
		num = float64(v)
	case uint8:
		num = float64(v)
	case uint16:
		num = float64(v)
	case uint32:
		num = float64(v)
	case uint64:
		num = float64(v)
	case float32:
		num = float64(v)
	case float64:
		num = v
	case Number:
		// PreserveNumbers parses yield the library's Number; without these cases validateNumber
		// falls through to `default: return` and silently skips minimum/maximum/multipleOf
		// for every number in the document.
		f, err := v.Float64()
		if err != nil {
			// Out-of-float64-range literal (e.g. 1e400): Float64 yields ±Inf + ErrRange.
			// Silently skipping made every numeric constraint fail-open — the sibling
			// "integer" type check already reports such values, and the non-PreserveNumbers
			// parse funnel rejects the same document outright. Fail closed.
			*errors = append(*errors, ValidationError{
				Path:    path,
				Message: fmt.Sprintf("number '%s' is outside the representable range; numeric constraints cannot be evaluated", v.String()),
			})
			return
		}
		num = f
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			*errors = append(*errors, ValidationError{
				Path:    path,
				Message: fmt.Sprintf("number '%s' is outside the representable range; numeric constraints cannot be evaluated", v.String()),
			})
			return
		}
		num = f
	default:
		return
	}

	// Range validation - only validate if constraints are explicitly set.
	//
	// AUDIT-003 EXACT BOUNDS: at |value| ≥ 2^53 the float64 coercion of an int64/uint64 or a
	// PreserveNumbers integer literal ROUNDS (the literal 9007199254740993 materializes as
	// 2^53), so the plain float comparison admitted values above a declared hard cap —
	// Maximum: 9007199254740992 accepting the literal 9007199254740993. Where the exact
	// integer is recoverable (every Go integer kind; a pure-integer Number literal — i.e.
	// Go-supplied values and PreserveNumbers parses), the comparison runs on big.Int against
	// the bound's exact big.Rat. AD-002 R8 LIMIT DISCLOSURE: the DEFAULT parse (no
	// PreserveNumbers) collapses every numeric literal to float64 BEFORE validation, so a
	// document literal ≥ 2^53 arrives already rounded and the exact path cannot fire — a
	// literal 9007199254740993 validates as 2^53 and passes a Maximum of 2^53. The same
	// float64 collapse applies to enum/const membership (valuesEqual) and UniqueItems
	// dedup, which have no exact mechanism at all: two distinct ≥2^53 literals that round
	// identically compare EQUAL. Closing that requires number-preserving parsing at the
	// schema entry (a semantic change, tracked as a follow-up); until then the float64
	// granularity at |n| ≥ 2^53 is the accepted, tested limitation on every default-parse
	// route — disclosed here rather than silently imprecise. float64/float32 Go values and
	// fractional literals have no exact form past the parse (the coercion IS the value) and
	// share the same granularity on ALL routes.
	const floatExactMax = 9007199254740992.0 // 2^53: the last exact integer float64 holds
	needsExact := num >= floatExactMax || num <= -floatExactMax
	var exact *big.Int
	if needsExact {
		exact, _ = exactIntFromAny(value)
	}

	if schema.hasMinimum {
		below, atBoundary := num < schema.Minimum, num == schema.Minimum
		if exact != nil && isFiniteBound(schema.Minimum) {
			c := compareBigIntToFloat(exact, schema.Minimum)
			below, atBoundary = c < 0, c == 0
		}
		if schema.ExclusiveMinimum {
			if below || atBoundary {
				*errors = append(*errors, ValidationError{
					Path:    path,
					Message: fmt.Sprintf("number %g must be greater than %g (exclusive)", num, schema.Minimum),
				})
			}
		} else {
			if below {
				*errors = append(*errors, ValidationError{
					Path:    path,
					Message: fmt.Sprintf("number %g is less than minimum %g", num, schema.Minimum),
				})
			}
		}
	}

	if schema.hasMaximum {
		above, atBoundary := num > schema.Maximum, num == schema.Maximum
		if exact != nil && isFiniteBound(schema.Maximum) {
			c := compareBigIntToFloat(exact, schema.Maximum)
			above, atBoundary = c > 0, c == 0
		}
		if schema.ExclusiveMaximum {
			if above || atBoundary {
				*errors = append(*errors, ValidationError{
					Path:    path,
					Message: fmt.Sprintf("number %g must be less than %g (exclusive)", num, schema.Maximum),
				})
			}
		} else {
			if above {
				*errors = append(*errors, ValidationError{
					Path:    path,
					Message: fmt.Sprintf("number %g exceeds maximum %g", num, schema.Maximum),
				})
			}
		}
	}

	// Multiple of validation
	if schema.MultipleOf > 0 {
		// AUDIT-003 exact path: with an exact integer value and an integral step, the
		// remainder is integer-exact — the tolerance machinery below absorbs float noise
		// for the fractional/lossy cases only.
		if exact != nil {
			if m, ok := floatToInt64Exact(schema.MultipleOf); ok && m > 0 {
				rem := new(big.Int).Mod(exact, big.NewInt(m))
				if rem.Sign() != 0 {
					*errors = append(*errors, ValidationError{
						Path:    path,
						Message: fmt.Sprintf("number %g is not a multiple of %g", num, schema.MultipleOf),
					})
				}
				return
			}
		}
		// Use tolerance-based comparison to handle IEEE 754 floating-point imprecision.
		// math.Round (not int(q+0.5)) avoids the implementation-defined int(±Inf)
		// conversion — e.g. num=1e300, MultipleOf=1e-300 produces garbage results —
		// and rounds negative quotients symmetrically.
		quotient := num / schema.MultipleOf
		roundedQuotient := math.Round(quotient)
		remainder := num - schema.MultipleOf*roundedQuotient
		// Scale the tolerance with the operand magnitude — the fixed 1e-9 absolute epsilon
		// mis-rejects mathematically exact multiples at |num| ≳ 1e7 (the float64 representation
		// error of 1.11e7 alone is ~2e-9). 1e-12 relative stays far below any meaningful step
		// while absorbing representation error at any scale.
		epsilon := math.Max(1e-9, math.Abs(num)*1e-12)
		if remainder < -epsilon || remainder > epsilon {
			*errors = append(*errors, ValidationError{
				Path:    path,
				Message: fmt.Sprintf("number %g is not a multiple of %g", num, schema.MultipleOf),
			})
		}
	}
}

// floatToInt64Exact returns f as int64 when f is an integer exactly representable in int64 —
// the boundary test keeps 2^63 (which rounds up in float64) out.
func floatToInt64Exact(f float64) (int64, bool) {
	if f == math.Trunc(f) && f >= -9223372036854775808.0 && f < 9223372036854775808.0 {
		return int64(f), true
	}
	return 0, false
}

// compareBigIntToFloat compares v exactly against the float64 bound f: big.Rat's float64
// conversion is exact, and the denominator multiply keeps the comparison in integer
// arithmetic. Returns -1/0/+1 like big.Int.Cmp.
// Callers MUST gate on isFiniteBound: SetFloat64 returns nil for non-finite bounds.
func compareBigIntToFloat(v *big.Int, f float64) int {
	r := new(big.Rat).SetFloat64(f)
	if r == nil {
		// Unreachable via the gated call sites (both guard with isFiniteBound); kept so a
		// future ungated caller cannot nil-panic (the failure mode this fix removes). No
		// single return can mean "violates the bound" for both directions (minimum wants
		// below, maximum wants above), so this returns -1 — minimum-violating — and the
		// callers' gates remain the real defense.
		return -1
	}
	return new(big.Int).Mul(v, r.Denom()).Cmp(r.Num())
}

// isFiniteBound reports whether an exact big.Rat comparison is meaningful for a numeric
// schema bound. SchemaConfig stores any float64, and SetFloat64 returns nil for ±Inf/NaN
// (documented); non-finite bounds keep the caller's pre-computed float64 verdict instead —
// mathematically exact for ±Inf, IEEE-semantics for NaN.
func isFiniteBound(f float64) bool {
	return !math.IsInf(f, 0) && !math.IsNaN(f)
}

// exactIntFromAny recovers the exact integer behind value for the numeric kinds
// validateNumber accepts, when one exists: Go integer kinds are exact by construction; a
// Number/json.Number is exact only when its literal is a pure integer (optional sign, digits
// only — any fraction or exponent has no exact integer form). A float64/float32 never yields
// one: its coercion already happened upstream.
func exactIntFromAny(value any) (*big.Int, bool) {
	switch v := value.(type) {
	case int:
		return big.NewInt(int64(v)), true
	case int8:
		return big.NewInt(int64(v)), true
	case int16:
		return big.NewInt(int64(v)), true
	case int32:
		return big.NewInt(int64(v)), true
	case int64:
		return big.NewInt(v), true
	case uint:
		n := new(big.Int)
		n.SetUint64(uint64(v))
		return n, true
	case uint8:
		return big.NewInt(int64(v)), true
	case uint16:
		return big.NewInt(int64(v)), true
	case uint32:
		n := new(big.Int)
		n.SetUint64(uint64(v))
		return n, true
	case uint64:
		n := new(big.Int)
		n.SetUint64(v)
		return n, true
	case Number:
		return exactIntFromLiteral(v.String())
	case json.Number:
		return exactIntFromLiteral(v.String())
	}
	return nil, false
}

// exactIntFromLiteral parses a pure-integer JSON number literal exactly (the 2^53+1 class
// the float64 parse rounds). Non-integer literals report false.
func exactIntFromLiteral(lit string) (*big.Int, bool) {
	if lit == "" {
		return nil, false
	}
	body := lit
	neg := false
	if body[0] == '-' || body[0] == '+' {
		neg = body[0] == '-'
		body = body[1:]
	}
	if body == "" {
		return nil, false
	}
	for i := 0; i < len(body); i++ {
		if body[i] < '0' || body[i] > '9' {
			return nil, false
		}
	}
	n, ok := new(big.Int).SetString(body, 10)
	if !ok {
		return nil, false
	}
	if neg {
		n.Neg(n)
	}
	return n, true
}

// validateStringFormat validates string format (email, date, etc.). Void signature —
// the whole family reports violations by appending to *errors.
func (p *Processor) validateStringFormat(str, format, path string, errors *[]ValidationError) {
	switch format {
	case "email":
		p.validateEmailFormat(str, path, errors)
	case "date":
		p.validateDateFormat(str, path, errors)
	case "date-time":
		p.validateDateTimeFormat(str, path, errors)
	case "time":
		p.validateTimeFormat(str, path, errors)
	case "uri":
		p.validateURIFormat(str, path, errors)
	case "uuid":
		p.validateUUIDFormat(str, path, errors)
	case "ipv4":
		p.validateIPv4Format(str, path, errors)
	case "ipv6":
		p.validateIPv6Format(str, path, errors)
	default:
		// Unknown format: not validated, not an error — the schema's format
		// vocabulary is open-ended by JSON Schema spec.
	}
}

// validateEmailFormat validates email format with improved security Prevents consecutive dots, limits length,
// and validates proper structure
func (p *Processor) validateEmailFormat(email, path string, errors *[]ValidationError) {
	// Length validation to prevent DoS
	if len(email) > 254 { // RFC 5321 limit
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("'%s' exceeds maximum email length of 254 characters", truncateString(email, errDisplayMaxLen)),
		})
		return
	}

	// Split into local and domain parts
	atIndex := strings.LastIndex(email, "@")
	if atIndex <= 0 || atIndex == len(email)-1 {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("'%s' is not a valid email format", email),
		})
		return
	}

	localPart := email[:atIndex]
	domainPart := email[atIndex+1:]

	// Validate local part (max 64 chars as per RFC 5321)
	if len(localPart) > 64 || len(localPart) == 0 {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("'%s' has invalid local part in email address", email),
		})
		return
	}

	// Check for consecutive dots or invalid characters
	// (localPart is the text BEFORE the last '@' and cannot contain one).
	if strings.Contains(localPart, "..") ||
		strings.HasPrefix(localPart, ".") || strings.HasSuffix(localPart, ".") {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("'%s' has invalid local part in email address", email),
		})
		return
	}

	// Validate domain part
	if len(domainPart) > 253 || len(domainPart) == 0 {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("'%s' has invalid domain in email address", email),
		})
		return
	}

	// Check for consecutive dots in domain
	if strings.Contains(domainPart, "..") || strings.HasPrefix(domainPart, ".") ||
		strings.HasSuffix(domainPart, ".") {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("'%s' has invalid domain in email address", email),
		})
		return
	}

	// Validate domain has at least one dot and TLD is at least 2 chars
	dotCount := strings.Count(domainPart, ".")
	if dotCount < 1 {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("'%s' has invalid domain in email address", email),
		})
		return
	}

	// Check TLD length
	lastDot := strings.LastIndex(domainPart, ".")
	tld := domainPart[lastDot+1:]
	if len(tld) < 2 || len(tld) > 63 {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("'%s' has invalid TLD in email address", email),
		})
		return
	}

	// Basic character validation for local and domain parts
	if !emailLocalRegex().MatchString(localPart) || !emailDomainRegex().MatchString(domainPart) {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("'%s' contains invalid characters in email address", email),
		})
		return
	}

}

// validateDateFormat validates date format (YYYY-MM-DD)
func (p *Processor) validateDateFormat(date, path string, errors *[]ValidationError) {
	_, err := time.Parse("2006-01-02", date)
	if err != nil {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("'%s' is not a valid date format (expected YYYY-MM-DD)", truncateString(date, errDisplayMaxLen)),
		})
	}
}

// validateDateTimeFormat validates date-time format (RFC3339)
func (p *Processor) validateDateTimeFormat(datetime, path string, errors *[]ValidationError) {
	_, err := time.Parse(time.RFC3339, datetime)
	if err != nil {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("'%s' is not a valid date-time format (expected RFC3339)", truncateString(datetime, errDisplayMaxLen)),
		})
	}
}

// validateTimeFormat validates time format: a bare HH:MM:SS or an RFC 3339 full-time ("12:00:00Z", "12:00:00.5+01:00") —
// the JSON Schema "time" vocabulary. The bare form is kept for backward compatibility with the original HH:MM:SS-only contract;
// the full-time form closes the gap where a spec-valid full time was rejected while the sibling date-time validator accepted its RFC 3339 layout.
func (p *Processor) validateTimeFormat(timeStr, path string, errors *[]ValidationError) {
	if _, err := time.Parse("15:04:05Z07:00", timeStr); err == nil {
		return
	}
	if _, err := time.Parse("15:04:05", timeStr); err != nil {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("'%s' is not a valid time format (expected HH:MM:SS or an RFC 3339 full-time like 12:00:00Z)", truncateString(timeStr, errDisplayMaxLen)),
		})
	}
}

// validateURIFormat validates URI format: an RFC 3986 scheme (ALPHA *( ALPHA / DIGIT / "+" / "-" / "." )),
// a non-empty remainder after the scheme colon, and no whitespace or control characters anywhere in the URI
// (space, C0 controls, DEL — RFC 3986 excludes them all).
// Splitting at the FIRST COLON (not "://") keeps scheme-bearing non-hierarchical forms ("mailto:user@host") and paths containing "://" ("a:b://c" — scheme a, path b://c) conformant,
// which the old Contains("://") check and its first-"://" rewrite both rejected;
// the scheme grammar still rejects junk like "a b://c" and "1abc://x".
func (p *Processor) validateURIFormat(uri, path string, errors *[]ValidationError) {
	colon := strings.Index(uri, ":")
	if colon <= 0 || !validURIScheme(uri[:colon]) || colon == len(uri)-1 || hasURIForbiddenByte(uri) {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("'%s' is not a valid URI format", truncateString(uri, errDisplayMaxLen)),
		})
	}
}

// hasURIForbiddenByte reports whether uri carries a byte RFC 3986 excludes from URIs:
// space (0x20), any C0 control (0x00-0x1F), or DEL (0x7F). The byte loop replaces the
// former ContainsAny set that listed only 7 of the 33 excluded bytes while the doc
// promised all of them; non-ASCII bytes remain out of scope (percent-encoding is their URI mechanism).
func hasURIForbiddenByte(uri string) bool {
	for i := 0; i < len(uri); i++ {
		if uri[i] <= 0x20 || uri[i] == 0x7F {
			return true
		}
	}
	return false
}

// validURIScheme reports whether s matches the RFC 3986 scheme grammar: ALPHA *( ALPHA / DIGIT / "+" / "-" / "." )
func validURIScheme(s string) bool {
	if s == "" || !isASCIIAlpha(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !isASCIIAlpha(c) && (c < '0' || c > '9') && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

// isASCIIAlpha reports whether c is an ASCII letter.
func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// validateUUIDFormat validates UUID format
func (p *Processor) validateUUIDFormat(uuid, path string, errors *[]ValidationError) {
	if !uuidRegex().MatchString(uuid) {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("'%s' is not a valid UUID format", truncateString(uuid, errDisplayMaxLen)),
		})
	}
}

// validateIPv4Format validates IPv4 format
func (p *Processor) validateIPv4Format(ip, path string, errors *[]ValidationError) {
	parts := strings.Split(ip, ".")
	if len(parts) != 4 {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("'%s' is not a valid IPv4 format", truncateString(ip, errDisplayMaxLen)),
		})
		return
	}

	for _, part := range parts {
		// Reject leading zeros ("1.2.3.010") — ambiguous with octal interpretation elsewhere
		// and inconsistent with the IPv6 path's net.ParseIP strictness (Go's parser
		// rejects them too). Also reject a leading sign: parseInt strips '-' and accepts
		// "-0" as 0, which net.ParseIP (the IPv6-path reference) rejects outright.
		if len(part) > 1 && (part[0] == '0' || part[0] == '-' || part[0] == '+') {
			*errors = append(*errors, ValidationError{
				Path:    path,
				Message: fmt.Sprintf("'%s' is not a valid IPv4 format", truncateString(ip, errDisplayMaxLen)),
			})
			return
		}
		num, err := parseInt(part)
		if err != nil || num < 0 || num > 255 {
			*errors = append(*errors, ValidationError{
				Path:    path,
				Message: fmt.Sprintf("'%s' is not a valid IPv4 format", truncateString(ip, errDisplayMaxLen)),
			})
			return
		}
	}
}

// validateIPv6Format validates IPv6 format. Delegates to the standard library so every legal form —
// including zero-compression ("::"), e.g. "fe80::1" or "2001:db8::1" — is accepted,
// while IPv4 and non-IP strings are rejected. IPv4-mapped forms ("::ffff:1.2.3.4", RFC 4291 §2.5.5) are accepted too.
// The colon requirement keeps pure IPv4 strings in the IPv4 format's domain.
func (p *Processor) validateIPv6Format(ip, path string, errors *[]ValidationError) {
	parsed := net.ParseIP(ip)
	if parsed == nil || !strings.Contains(ip, ":") {
		*errors = append(*errors, ValidationError{
			Path:    path,
			Message: fmt.Sprintf("'%s' is not a valid IPv6 format", truncateString(ip, errDisplayMaxLen)),
		})
	}
}

// valuesEqual compares two values for equality.
//
// Const/Enum constraints are `any` and routinely hold objects or arrays,
// so a bare `a == b` is unsafe: comparing two interface values with identical non-comparable dynamic types (e.g. two map[string]any) panics at runtime.
// Primitives are compared with == only when both sides are comparably typed;
// everything else falls through to a structural comparison.
//
// LIMIT (see the AUDIT-003 note in validateNumberConstraints): numeric membership folds
// both sides to float64 — there is no exact-integer mechanism, so distinct integer
// literals ≥ 2^53 that round identically compare EQUAL on every parse route.
func (p *Processor) valuesEqual(a, b any) bool {
	// Handle nil cases
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}

	// Direct comparison for basic types
	if isComparableValue(a) && isComparableValue(b) && a == b {
		return true
	}

	// Structural comparison for container constraints (objects/arrays)
	if reflect.DeepEqual(a, b) {
		return true
	}

	// Handle numeric type conversions: an enum constant held as int64/uint/ float32 must compare
	// equal to the parsed float64 document value, so normalize both sides to float64 first.
	fa, aok := numericAsFloat(a)
	fb, bok := numericAsFloat(b)
	if aok && bok {
		return fa == fb
	}

	return false
}

// numericAsFloat converts any numeric value (including the Number/json.Number forms produced by PreserveNumbers parsing) to float64.
func numericAsFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int8:
		return float64(n), true
	case int16:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint8:
		return float64(n), true
	case uint16:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	case float32:
		return float64(n), true
	case float64:
		return n, true
	case Number:
		f, err := n.Float64()
		return f, err == nil
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// isComparableValue reports whether v's dynamic type supports == without a runtime panic (maps, slices, and funcs are not comparable).
func isComparableValue(v any) bool {
	switch v.(type) {
	case map[string]any, []any:
		return false
	}
	return reflect.TypeOf(v).Comparable()
}

// joinPath joins path segments
func (p *Processor) joinPath(parent, child string) string {
	if parent == "" {
		return child
	}
	return parent + "." + child
}

// parseInt is a simple integer parser for validation. Rejects empty strings, lone signs, non-digit characters,
// and values that overflow int.
func parseInt(s string) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("invalid integer: empty string")
	}
	body := s
	if body[0] == '-' {
		body = body[1:]
	}
	if body == "" {
		return 0, fmt.Errorf("invalid integer: %q", s)
	}
	for i := 0; i < len(body); i++ {
		if body[i] < '0' || body[i] > '9' {
			return 0, fmt.Errorf("invalid integer: %q", s)
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("integer out of range: %q", s)
	}
	return n, nil
}
