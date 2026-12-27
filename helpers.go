package json

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/cybergodev/json/internal"
)

// ============================================================================
// TYPE CONVERSION HELPERS
// Internal helpers to reduce code duplication while maintaining zero-allocation type switches for performance-critical paths.
// ============================================================================

// Platform-adaptive int range constants for correct convertToInt behavior
const (
	minInt = -1 << (strconv.IntSize - 1)
	maxInt = 1<<(strconv.IntSize-1) - 1
)

// int64Result holds the result of integer conversion to avoid multiple returns
type int64Result struct {
	value int64
	ok    bool
}

// convertToInt64Core is the internal core function for integer conversion.
// Uses a single type switch with all integer types to minimize branching.
// MAINTENANCE: Keep type cases in sync with convertToFloatCore for consistency.
func convertToInt64Core(value any) int64Result {
	switch v := value.(type) {
	case int:
		return int64Result{int64(v), true}
	case int8:
		return int64Result{int64(v), true}
	case int16:
		return int64Result{int64(v), true}
	case int32:
		return int64Result{int64(v), true}
	case int64:
		return int64Result{v, true}
	case uint:
		u64 := uint64(v)
		if u64 > uint64(math.MaxInt64) {
			return int64Result{0, false}
		}
		return int64Result{int64(u64), true}
	case uint8:
		return int64Result{int64(v), true}
	case uint16:
		return int64Result{int64(v), true}
	case uint32:
		return int64Result{int64(v), true}
	case uint64:
		if v <= uint64(math.MaxInt64) {
			return int64Result{int64(v), true}
		}
		return int64Result{0, false}
	}
	return int64Result{0, false}
}

// convertToFloatCore handles float-specific type conversion.
// MAINTENANCE: Keep type cases in sync with convertToInt64Core for consistency.
func convertToFloatCore(value any) (float64, bool) {
	switch v := value.(type) {
	case float32:
		return float64(v), true
	case float64:
		return v, true
	}
	return 0, false
}

// convertToInt converts any value to int with comprehensive type support. Returns (value, true) on success, (0, false) on failure.
//
// Supported types: int*, uint*, float*, string, bool, json.Number Float values are truncated (not rounded) if they have no fractional part.
// Bool converts: true -> 1, false -> 0. String values are parsed as base-10 integers.
//
// Example:
//
//	i, ok := convertToInt("42") // i=42, ok=true
//	i, ok := convertToInt(3.0)  // i=3, ok=true
//	i, ok := convertToInt(3.14) // i=0, ok=false (has fractional part)
//	i, ok := convertToInt(true) // i=1, ok=true
//	i, ok := convertToInt("abc") // i=0, ok=false
func convertToInt(value any) (int, bool) {
	// Fast path: use core integer conversion
	if result := convertToInt64Core(value); result.ok {
		if result.value >= int64(minInt) && result.value <= int64(maxInt) {
			return int(result.value), true
		}
		return 0, false
	}

	// Handle non-integer types
	switch v := value.(type) {
	case float32:
		// Bounds BEFORE the conversion: int(v) is implementation-defined for out-of-range/NaN/Inf
		// inputs (see convertToInt64). float64(maxInt)+1 is exactly 2^63 (2^31 on 32-bit int),
		// giving a strict upper bound.
		f := float64(v)
		if f >= float64(minInt) && f < float64(maxInt)+1 && v == float32(int(v)) {
			return int(v), true
		}
	case float64:
		if v >= float64(minInt) && v < float64(maxInt)+1 && v == float64(int(v)) {
			return int(v), true
		}
	case string:
		if i, err := strconv.Atoi(v); err == nil {
			return i, true
		}
	case bool:
		if v {
			return 1, true
		}
		return 0, true
	case json.Number:
		if i, err := v.Int64(); err == nil && i >= int64(minInt) && i <= int64(maxInt) {
			return int(i), true
		}
		// Int64() rejects exponent/decimal spellings ("1e2", "1.0") that denote
		// integral values the default (float64) funnel converts — retry through
		// this converter's own float64 rule (which owns the exact-integer +
		// int-sized bounds logic) so typed reads don't depend on the parse
		// funnel. Out-of-float64-range literals (±Inf + ErrRange) fail here
		// and take the default.
		if f, err := v.Float64(); err == nil {
			return convertToInt(f)
		}
	case Number:
		// The library's Number (PreserveNumbers parsing and the JSONL engines)
		// must convert like json.Number — without this case preserved numbers
		// would not convert at all.
		if i, err := v.Int64(); err == nil && i >= int64(minInt) && i <= int64(maxInt) {
			return int(i), true
		}
		if f, err := v.Float64(); err == nil {
			return convertToInt(f)
		}
	}
	return 0, false
}

// convertToInt64 converts any value to int64 with comprehensive type support. Returns (value, true) on success,
// (0, false) on failure.
//
// Supported types: int*, uint*, float*, string, bool, json.Number Float values are truncated if they have no fractional part.
// Bool converts: true -> 1, false -> 0.
//
// Example:
//
//	i, ok := json.convertToInt64("9223372036854775807") // i=9223372036854775807, ok=true
//	i, ok := json.convertToInt64(int32(100))    // i=100, ok=true
func convertToInt64(value any) (int64, bool) {
	// Fast path: use core integer conversion
	if result := convertToInt64Core(value); result.ok {
		return result.value, true
	}

	// Handle non-integer types
	switch v := value.(type) {
	case float32:
		// Explicit bounds first: int64(v) is implementation-defined for out-of-range/NaN/Inf
		// inputs, and on saturating platforms (arm64) a round-trip check alone lets 2^63 pass
		// as MaxInt64. NaN and ±Inf fail the range comparison and are rejected.
		f := float64(v)
		if f >= -9223372036854775808.0 && f < 9223372036854775808.0 && v == float32(int64(v)) {
			return int64(v), true
		}
	case float64:
		if v >= -9223372036854775808.0 && v < 9223372036854775808.0 && v == float64(int64(v)) {
			return int64(v), true
		}
	case string:
		if i, err := strconv.ParseInt(v, 10, 64); err == nil {
			return i, true
		}
	case bool:
		if v {
			return 1, true
		}
		return 0, true
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return i, true
		}
		// Retry through the float64 rule for exponent/decimal spellings of integral
		// values ("1e2", "1.0") — see convertToInt's json.Number case. ±Inf range
		// failures fail the bounds and take the default.
		if f, err := v.Float64(); err == nil {
			return convertToInt64(f)
		}
	case Number:
		// Mirror the json.Number case (see convertToInt).
		if i, err := v.Int64(); err == nil {
			return i, true
		}
		if f, err := v.Float64(); err == nil {
			return convertToInt64(f)
		}
	}
	return 0, false
}

// convertToUint64 converts any value to uint64 with comprehensive type support. Returns (value, true) on success,
// (0, false) on failure. Negative values always fail conversion.
//
// Supported types: int*, uint*, float*, string, bool, json.Number Float values are converted if >= 0 and have no fractional part.
//
// Example:
//
//	u, ok := json.convertToUint64("18446744073709551615") // max uint64, ok=true
//	u, ok := json.convertToUint64(-1)      // u=0, ok=false (negative)
//	u, ok := json.convertToUint64(uint(42))    // u=42, ok=true
func convertToUint64(value any) (uint64, bool) {
	// Special case: uint64 needs direct handling for values > int64 max
	switch v := value.(type) {
	case uint64:
		return v, true
	case uint:
		return uint64(v), true
	}

	// Fast path: use core integer conversion for other signed types
	if result := convertToInt64Core(value); result.ok && result.value >= 0 {
		return uint64(result.value), true
	}

	// Handle non-integer types
	switch v := value.(type) {
	case float32:
		// Explicit upper bound: uint64(v) is implementation-defined for out-of-range/NaN/Inf
		// inputs; on saturating platforms a round-trip check alone lets 2^64 pass as MaxUint64.
		f := float64(v)
		if f >= 0 && f < 18446744073709551616.0 && v == float32(uint64(v)) {
			return uint64(v), true
		}
	case float64:
		if v >= 0 && v < 18446744073709551616.0 && v == float64(uint64(v)) {
			return uint64(v), true
		}
	case string:
		if i, err := strconv.ParseUint(v, 10, 64); err == nil {
			return i, true
		}
	case bool:
		if v {
			return 1, true
		}
		return 0, true
	case json.Number:
		if i, err := v.Int64(); err == nil && i >= 0 {
			return uint64(i), true
		}
		// Values in (MaxInt64, MaxUint64] fit uint64 but overflow Int64; fall
		// back to ParseUint so this branch agrees with the string branch above.
		if u, err := strconv.ParseUint(string(v), 10, 64); err == nil {
			return u, true
		}
		// Retry through the float64 rule for exponent/decimal spellings of integral
		// values ("1e2", "1.0") — see convertToInt's json.Number case. Precision loss
		// above 2^53 is bounded by the round-trip check; pure digit strings already
		// took the exact ParseUint path above.
		if f, err := v.Float64(); err == nil {
			return convertToUint64(f)
		}
	case Number:
		// Mirror the json.Number case (see convertToInt).
		if i, err := v.Int64(); err == nil && i >= 0 {
			return uint64(i), true
		}
		if u, err := strconv.ParseUint(string(v), 10, 64); err == nil {
			return u, true
		}
		if f, err := v.Float64(); err == nil {
			return convertToUint64(f)
		}
	}
	return 0, false
}

// convertToFloat64 converts any value to float64 with comprehensive type support. Returns (value, true) on success,
// (0.0, false) on failure.
//
// Supported types: int*, uint*, float*, string, bool, json.Number Bool converts: true -> 1.0,
// false -> 0.0. String values are parsed as floating-point numbers.
//
// Example:
//
//	f, ok := json.convertToFloat64("3.14") // f=3.14, ok=true
//	f, ok := json.convertToFloat64(42)  // f=42.0, ok=true
//	f, ok := json.convertToFloat64(true)  // f=1.0, ok=true
//	f, ok := json.convertToFloat64("abc") // f=0.0, ok=false
//
// PRECISION: integer values above 2^53 (int64/uint64/json.Number integer forms) lose precision silently in the float64 result and still report ok=true —
// the supported-types contract has no error channel for this;
// callers needing exactness should keep the original literal (json.Number) instead.
func convertToFloat64(value any) (float64, bool) {
	// uint64/uint values above MaxInt64 cannot route through the int64 core
	// but are trivially representable as float64.
	switch v := value.(type) {
	case uint64:
		return float64(v), true
	case uint:
		return float64(v), true
	}

	// Fast path 1: use core integer conversion
	if result := convertToInt64Core(value); result.ok {
		return float64(result.value), true
	}

	// Fast path 2: use core float conversion
	if f, ok := convertToFloatCore(value); ok {
		return f, true
	}

	// Handle non-numeric types
	switch v := value.(type) {
	case string:
		// Grammar parity with the integer string route: strconv.ParseFloat also accepts
		// Go-literal forms no JSON producer can emit — hex floats ("0x1p4", "-0x1p-2") and
		// underscore separators ("1_000") — while convertToInt's ParseInt(base 10) rejects
		// both. Accepting them here made GetFloat(v) and GetInt(v) disagree on the same
		// string. Reject any '_' anywhere, and any hex/binary/octal prefix after an
		// optional sign, before the ParseFloat call.
		if strings.ContainsAny(v, "_") {
			return 0.0, false
		}
		num := v
		if len(num) > 0 && (num[0] == '+' || num[0] == '-') {
			num = num[1:]
		}
		if len(num) >= 2 && num[0] == '0' &&
			(num[1] == 'x' || num[1] == 'X' || num[1] == 'b' || num[1] == 'B' || num[1] == 'o' || num[1] == 'O') {
			return 0.0, false
		}
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			// strconv accepts "NaN"/"Inf"/"Infinity" tokens; JSON cannot
			// represent them, so treat them as failed conversions and let
			// callers fall back to their documented default value.
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return 0.0, false
			}
			return f, true
		}
	case bool:
		if v {
			return 1.0, true
		}
		return 0.0, true
	case json.Number:
		if f, err := v.Float64(); err == nil {
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return 0.0, false
			}
			return f, true
		}
	case Number:
		// Mirror the json.Number case (see convertToInt).
		if f, err := v.Float64(); err == nil {
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return 0.0, false
			}
			return f, true
		}
	}
	return 0.0, false
}

// convertToBool converts any value to bool. Returns (value, true) on success, (false, false) on failure.
//
// Supported types and conversions:
// - bool: returned as-is
// - int*, uint*, float*: 0 -> false, non-zero -> true
// - string: parses using strconv.ParseBool plus extended formats
// - json.Number: 0 -> false, non-zero -> true
//
// Extended string formats:
// - "yes", "on" -> true
// - "no", "off", "" -> false
// - Standard: "1", "t", "T", "TRUE", "true", "True", "0", "f", "F", "FALSE", "false", "False"
//
// Example:
//
//	b, ok := json.convertToBool("true") // b=true, ok=true
//	b, ok := json.convertToBool("yes") // b=true, ok=true
//	b, ok := json.convertToBool(1)  // b=true, ok=true
//	b, ok := json.convertToBool(0)  // b=false, ok=true
//	b, ok := json.convertToBool("maybe") // b=false, ok=false
func convertToBool(value any) (bool, bool) {
	// Fast path: use core integer conversion for numeric types
	if result := convertToInt64Core(value); result.ok {
		return result.value != 0, true
	}

	// Handle non-integer types
	switch v := value.(type) {
	case bool:
		return v, true
	case float32:
		return v != 0.0, true
	case float64:
		return v != 0.0, true
	case string:
		// First try standard library format
		if result, err := strconv.ParseBool(v); err == nil {
			return result, true
		}
		// Then try extended user-friendly formats
		switch strings.ToLower(v) {
		case "yes", "on":
			return true, true
		case "no", "off", "":
			return false, true
		}
	case json.Number:
		if f, err := v.Float64(); err == nil {
			return f != 0.0, true
		}
	case Number:
		// Mirror the json.Number case (see convertToInt).
		if f, err := v.Float64(); err == nil {
			return f != 0.0, true
		}
	}
	return false, false
}

// getTypedWithDefault retrieves a typed value from JSON using a specific processor.
// Returns defaultValue if: path not found, value is null, type conversion fails, or the
// operation errors (invalid JSON etc. — errors intentionally collapse into the default).
func getTypedWithDefault[T any](processor *Processor, jsonStr, path string, defaultValue ...T) T {
	var def T
	if len(defaultValue) > 0 {
		def = defaultValue[0]
	}
	rawValue, err := processor.Get(jsonStr, path)
	if err != nil {
		return def
	}
	if rawValue == nil {
		return def
	}
	result, err := convertToTypedCore[T](rawValue, path)
	if err != nil {
		return def
	}
	return result
}

// unifiedTypeConversion provides optimized type conversion with comprehensive support
func unifiedTypeConversion[T any](value any) (T, bool) {
	var zero T
	targetType := reflect.TypeOf(zero)

	// Unwrap single-element arrays when converting to non-slice target types.
	// This handles distributed property access (e.g., "choices.message.content")
	// where an array with one element produces a single-element []any result
	// that should be unwrapped for typed getters like GetString/GetInt/etc.
	// BOUNDED LOOP, not recursion: the former per-unwrap self-call re-entered
	// the whole conversion, so a caller-supplied self-referential []any{self} recursed
	// without bound. Inputs from the validation funnel are bounded parse trees, but
	// types_test.go calls this directly with arbitrary values. Each iteration replays the
	// recursion's exact checks (nil → not-a-success; direct assertion → success), so
	// semantics are unchanged — including {"a":[null]} taking the default. The depth cap
	// mirrors deepCopyMaxDepth: a cycle (or a chain beyond the tree-depth bound) is treated
	// as unreachable-scalar and falls through to the marshal fallback's error/default.
	for depth := 0; ; depth++ {
		// Handle nil values: nil (a JSON null) is NOT a conversion success. Reporting true here let
		// a null wrapped in a single-element array ({"a":[null]}, reached via the unwrap below)
		// bypass getTypedWithDefault's default — a bare null takes the default upstream, so the
		// wrapped shape must agree. The false fallthrough reaches the marshal/unmarshal fallback,
		// which errors on "[null]" → scalar and lets the caller's default apply.
		if value == nil {
			return zero, false
		}

		// Direct type assertion (fastest path)
		if typedValue, ok := value.(T); ok {
			return typedValue, true
		}

		arr, ok1 := value.([]any)
		if !ok1 || len(arr) != 1 || targetType == nil || targetType.Kind() == reflect.Slice {
			break
		}
		if depth >= deepCopyMaxDepth {
			break
		}
		value = arr[0]
	}

	// Get target type information
	if targetType == nil {
		return zero, false
	}

	// Pointer targets are intentionally not handled here: convertValueWithDepth has no
	// reflect.Pointer case, so it always reports failure for pointer targets. Pointer-typed
	// targets are served by convertToTypedCore's marshal/unmarshal fallback.

	// Convert to target type
	if converted, ok := convertValue(value, zero); ok {
		if result, ok := converted.(T); ok {
			return result, true
		}
	}

	return zero, false
}

// convertValue handles the actual conversion logic
func convertValue(value any, target any) (any, bool) {
	return convertValueWithDepth(value, target, 0)
}

// convertValueWithDepth handles conversion with depth tracking to prevent stack overflow.
func convertValueWithDepth(value any, target any, depth int) (any, bool) {
	if depth > deepCopyMaxDepth {
		return nil, false
	}

	targetType := reflect.TypeOf(target)
	if targetType == nil {
		// A nil target interface has no type to convert to — accept the value as-is
		// rather than panicking on Kind() (reflect.TypeOf(nil) is nil).
		return value, true
	}

	switch targetType.Kind() {
	case reflect.String:
		// A JSON null inside a container must fail the element conversion (falling
		// through to the caller's marshal/unmarshal fallback, which zeroes it like stdlib)
		// instead of producing the literal "<nil>". The IterableValue reader already guards
		// this at its call site; this is the shared implementation, so the guard belongs here.
		if value == nil {
			return nil, false
		}
		// SECURITY/CONSISTENCY: container values must FAIL the conversion (so the documented
		// "conversion failed → defaultValue" applies) instead of succeeding with a fmt
		// rendering ("map[a:1]", "[a b]") — a schema-drifted container silently landing as
		// its fmt text is data corruption in payment/medical records. Scalars only;
		// IterableValue readers call convertToString directly and keep their own contract.
		if isStringConvertibleScalar(value) {
			// Single implementation shared with IterableValue (order matters:
			// json.Number before fmt.Stringer).
			return convertToString(value), true
		}
		return nil, false
	case reflect.Int:
		if i, ok := convertToInt(value); ok {
			return i, true
		}
	case reflect.Int64:
		if i, ok := convertToInt64(value); ok {
			return i, true
		}
	case reflect.Uint64:
		if i, ok := convertToUint64(value); ok {
			return i, true
		}
	case reflect.Float64:
		if f, ok := convertToFloat64(value); ok {
			return f, true
		}
	case reflect.Bool:
		if b, ok := convertToBool(value); ok {
			return b, true
		}
	case reflect.Slice:
		if s, ok := convertToSliceWithDepth(value, targetType, depth); ok {
			return s, true
		}
	case reflect.Map:
		if m, ok := convertToMapWithDepth(value, targetType, depth); ok {
			return m, true
		}
	}

	return nil, false
}

func convertToSliceWithDepth(value any, targetType reflect.Type, depth int) (any, bool) {
	rv := reflect.ValueOf(value)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return nil, false
	}

	elemType := targetType.Elem()
	result := reflect.MakeSlice(targetType, rv.Len(), rv.Len())

	for i := 0; i < rv.Len(); i++ {
		elem := rv.Index(i).Interface()
		if converted, ok := convertValueWithDepth(elem, reflect.Zero(elemType).Interface(), depth+1); ok {
			convertedRef := reflect.ValueOf(converted)
			if !convertedRef.IsValid() {
				// JSON null with an interface element type: ValueOf(nil) is the zero Value and
				// Set would panic (the recover net then degraded the WHOLE result to the
				// default). Store the element zero (nil interface) — stdlib unmarshal semantics.
				result.Index(i).Set(reflect.Zero(elemType))
			} else {
				result.Index(i).Set(convertedRef)
			}
		} else {
			return nil, false
		}
	}

	return result.Interface(), true
}

func convertToMapWithDepth(value any, targetType reflect.Type, depth int) (any, bool) {
	rv := reflect.ValueOf(value)
	if rv.Kind() != reflect.Map {
		return nil, false
	}

	keyType := targetType.Key()
	elemType := targetType.Elem()
	result := reflect.MakeMap(targetType)

	for _, key := range rv.MapKeys() {
		keyInterface := key.Interface()
		valueInterface := rv.MapIndex(key).Interface()

		convertedKey, keyOk := convertValueWithDepth(keyInterface, reflect.Zero(keyType).Interface(), depth+1)
		convertedValue, valueOk := convertValueWithDepth(valueInterface, reflect.Zero(elemType).Interface(), depth+1)

		if keyOk && valueOk {
			convertedKeyRef := reflect.ValueOf(convertedKey)
			// Deterministic collision handling: two source keys converting to the same target
			// key (e.g. int 1 and string "1" under string keys) previously resolved by map
			// iteration order — a random last-writer. Refuse the conversion instead: the input
			// is ambiguous and no winner is defensible.
			if result.MapIndex(convertedKeyRef).IsValid() {
				return nil, false
			}
			convertedValueRef := reflect.ValueOf(convertedValue)
			if !convertedValueRef.IsValid() {
				// SetMapIndex with the zero Value DELETES the key: a JSON null must store the
				// element zero (nil interface) instead, or the key silently vanishes.
				convertedValueRef = reflect.Zero(elemType)
			}
			result.SetMapIndex(convertedKeyRef, convertedValueRef)
		} else {
			return nil, false
		}
	}

	return result.Interface(), true
}

// convertToString converts any value to its string representation. Handles string, []byte, json.Number,
// Number, fmt.Stringer, and falls back to fmt.Sprintf.
func convertToString(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case []byte:
		return string(v)
	case json.Number:
		return string(v)
	case Number:
		// The literal, matching json.Number (Number also satisfies
		// fmt.Stringer, so this is explicitness rather than a behavior change).
		return string(v)
	case fmt.Stringer:
		return v.String()
	default:
		return fmt.Sprintf("%v", v)
	}
}

// isStringConvertibleScalar reports whether value is a scalar whose string conversion is meaningful —
// convertToString's explicit type set plus the numeric kinds its fmt fallback covered.
// Containers (maps, slices, non-Stringer structs) are excluded so a string-typed conversion fails and the caller's documented default applies.
func isStringConvertibleScalar(value any) bool {
	switch value.(type) {
	case string, []byte, json.Number, Number, bool:
		return true
	}
	if _, ok := value.(fmt.Stringer); ok {
		return true
	}
	switch reflect.TypeOf(value).Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	}
	return false
}

// isValidJSON quickly checks if a string is valid JSON without a Processor. For detailed error information,
// use Processor.Valid() instead.
func isValidJSON(jsonStr string) bool {
	decoder := newNumberPreservingDecoder(false)
	_, err := decoder.decodeToAny(jsonStr)
	return err == nil
}

// containerGetProperty retrieves a property from a map container (map[string]any or map[any]any).
// Returns the value and true if found, nil and false otherwise.
func containerGetProperty(container any, key string) (any, bool) {
	switch m := container.(type) {
	case map[string]any:
		v, ok := m[key]
		return v, ok
	case map[any]any:
		v, ok := m[key]
		return v, ok
	}
	return nil, false
}

// containerDeleteProperty deletes a property from a map container (map[string]any or map[any]any).
// Returns true if the property was found and deleted.
func containerDeleteProperty(container any, key string) bool {
	switch m := container.(type) {
	case map[string]any:
		if _, ok := m[key]; ok {
			delete(m, key)
			return true
		}
	case map[any]any:
		if _, ok := m[key]; ok {
			delete(m, key)
			return true
		}
	}
	return false
}

// containerSetProperty sets a property on a map container (map[string]any or map[any]any).
// Returns true if the container type was recognized AND is writable — a typed-nil map is JSON null by contract,
// so it reports false instead of panicking on assignment.
func containerSetProperty(container any, key string, value any) bool {
	switch m := container.(type) {
	case map[string]any:
		if m == nil {
			return false
		}
		m[key] = value
		return true
	case map[any]any:
		if m == nil {
			return false
		}
		m[key] = value
		return true
	}
	return false
}

// containerIsMap checks if a value is a NON-nil map[string]any or map[any]any. A typed-nil map is JSON null —
// treating it as a navigable map lets callers reach write paths that would panic.
func containerIsMap(v any) bool {
	switch m := v.(type) {
	case map[string]any:
		return m != nil
	case map[any]any:
		return m != nil
	}
	return false
}

// isNullJSONContainer reports whether v is null-as-a-container: untyped nil, a typed-nil map,
// or a typed-nil slice —
// the shapes the deep-copy family preserves verbatim and the mutation engine must materialize (or reject) instead of assigning into.
func isNullJSONContainer(v any) bool {
	if v == nil {
		return true
	}
	switch c := v.(type) {
	case map[string]any:
		return c == nil
	case []any:
		return c == nil
	}
	return false
}

// normalizeJSONNullContainers rewrites typed-nil maps/slices inside a user-supplied value to untyped nil so they are indistinguishable from JSON null downstream.
// SetMultiple applies updates sequentially to one tree, so a later path can navigate into an earlier value —
// and writing into a typed-nil map panics. Copy-on-write: values free of typed-nils are stored exactly as passed,
// preserving the library's store-the-caller's-value aliasing semantics;
// only a value that actually contains a typed-nil container is copied.
func normalizeJSONNullContainers(v any) any {
	normalized, changed := normalizeNilContainers(v)
	if !changed {
		return v
	}
	return normalized
}

func normalizeNilContainers(v any) (any, bool) {
	return normalizeNilContainersAtDepth(v, 0)
}

// normalizeNilContainersAtDepth is the depth-tracked worker for normalizeNilContainers.
// The depth gate mirrors the DeepCopy family's deepCopyMaxDepth bound.
// Beyond the cap the value is kept as-is (fail-open, same semantics as DeepCopy's limit),
// which yields a downstream depth error when the tree is later encoded.
func normalizeNilContainersAtDepth(v any, depth int) (any, bool) {
	if depth > deepCopyMaxDepth {
		return v, false
	}
	switch t := v.(type) {
	case map[string]any:
		if t == nil {
			return nil, true
		}
		var out map[string]any
		for k, e := range t {
			ne, changed := normalizeNilContainersAtDepth(e, depth+1)
			if changed {
				if out == nil {
					out = make(map[string]any, len(t))
					maps.Copy(out, t)
				}
				out[k] = ne
			}
		}
		if out != nil {
			return out, true
		}
		return t, false
	case []any:
		if t == nil {
			return nil, true
		}
		var out []any
		for i, e := range t {
			ne, changed := normalizeNilContainersAtDepth(e, depth+1)
			if changed {
				if out == nil {
					out = make([]any, len(t))
					copy(out, t)
				}
				out[i] = ne
			}
		}
		if out != nil {
			return out, true
		}
		return t, false
	case map[any]any:
		if t == nil {
			return nil, true
		}
		var out map[any]any
		for k, e := range t {
			ne, changed := normalizeNilContainersAtDepth(e, depth+1)
			if changed {
				if out == nil {
					out = make(map[any]any, len(t))
					maps.Copy(out, t)
				}
				out[k] = ne
			}
		}
		if out != nil {
			return out, true
		}
		return t, false
	default:
		return v, false
	}
}

// deepCopyMaxDepth is the maximum recursion depth for DeepCopy operations.
// SECURITY: Prevents stack overflow from deeply nested structures.
const deepCopyMaxDepth = 200

// DeepCopy creates a deep copy of JSON-compatible data Uses direct recursive copying for better performance (avoids marshal/unmarshal overhead) SECURITY: the depth limit prevents stack overflow
func deepCopy(data any) (any, error) {
	// deepCopySubtree handles JSON trees (Tiers 0-2) and falls back to deepCopyValueWithDepth
	// for non-JSON types (Tier 3) itself; both legs only fail past the depth limit, where
	// the fallback below would fail identically. Kept as a guard so a future Tier-3 regression
	// still produces a copy attempt rather than propagating the depth error.
	if result, err := deepCopySubtree(data); err == nil {
		return result, nil
	}
	return deepCopyValueWithDepth(data, 0)
}

// deepCopyValueWithDepth performs recursive deep copy with depth tracking SECURITY: Depth parameter prevents stack overflow from deeply nested structures
func deepCopyValueWithDepth(data any, depth int) (any, error) {
	// SECURITY: Check depth limit to prevent stack overflow
	if depth > deepCopyMaxDepth {
		return nil, fmt.Errorf("deep copy depth limit exceeded: maximum depth is %d", deepCopyMaxDepth)
	}

	if data == nil {
		return nil, nil
	}

	// Fast path for primitive types (no allocation needed)
	switch v := data.(type) {
	case bool:
		return v, nil
	case int:
		return v, nil
	case int8:
		return v, nil
	case int16:
		return v, nil
	case int32:
		return v, nil
	case int64:
		return v, nil
	case uint:
		return v, nil
	case uint8:
		return v, nil
	case uint16:
		return v, nil
	case uint32:
		return v, nil
	case uint64:
		return v, nil
	case float32:
		return v, nil
	case float64:
		return v, nil
	case string:
		return v, nil
	case json.Number:
		// json.Number is immutable, return as-is
		return v, nil
	case Number:
		// Number (type Number string) is immutable, return as-is
		return v, nil
	}

	// Handle complex types with type-specific optimizations
	switch v := data.(type) {
	case map[string]any:
		return deepCopyMapWithDepth(v, depth)
	case []any:
		return deepCopySliceWithDepth(v, depth)
	case map[any]any:
		// Same container set validateDepth accepts (encoding.go) — see
		// deepCopySubtreeWithDepth's Tier-2 note.
		return deepCopyAnyKeyMapWithDepth(v, depth)
	case map[string]string:
		// Fast path for map[string]string - no recursion needed
		result := make(map[string]string, len(v))
		maps.Copy(result, v)
		return result, nil
	case []string:
		// Fast path for []string - no recursion needed
		result := make([]string, len(v))
		copy(result, v)
		return result, nil
	case []int:
		// Fast path for []int - no recursion needed
		result := make([]int, len(v))
		copy(result, v)
		return result, nil
	case []float64:
		// Fast path for []float64 - no recursion needed
		result := make([]float64, len(v))
		copy(result, v)
		return result, nil
	case []bool:
		// Fast path for []bool - no recursion needed
		result := make([]bool, len(v))
		copy(result, v)
		return result, nil
	default:
		// Fallback to marshal/unmarshal for unknown types (structs, custom
		// types, etc.). Data may carry user marshalers — stdlib
		// re-panics those on json/v2 toolchains (see marshalStdSafe).
		jsonBytes, err := marshalStdSafe(data)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal data for deep copy: %w", err)
		}
		var result any
		if err := json.Unmarshal(jsonBytes, &result); err != nil {
			return nil, fmt.Errorf("failed to unmarshal data for deep copy: %w", err)
		}
		return result, nil
	}
}

// deepCopyMapWithDepth creates a deep copy of a map with depth tracking SECURITY: Pass depth to recursive calls for stack overflow protection.
// The copy LOGIC is the shared JSON core (deepCopySubtreeWithDepth → deepCopyJSONMapWithDepth);
// this wrapper exists for its PER-KEY ERROR WRAPPING —
// the fanOutSlotCopy/deepCopyValueWithDepth entry points expose "error copying key '%s'" context while the hot Get path takes the unwrapped JSON variant.
// Keep the wrapping here and the walk in the core: the two tracks previously drifted on the leaf set (see isImmutablePrimitive's drift note),
// and merging the wrapper away would change observable error text.
func deepCopyMapWithDepth(m map[string]any, depth int) (map[string]any, error) {
	// A typed-nil map is JSON null (see containerIsMap): returning the nil map unchanged
	// preserves the typed-nil identity through the copy (the caller re-boxes it as
	// map[string]any(nil)) — make() below would rewrite the planted null into an empty
	// container on read-back.
	if m == nil {
		return nil, nil
	}
	result := make(map[string]any, len(m))
	for key, val := range m {
		copied, err := deepCopySubtreeWithDepth(val, depth+1)
		if err != nil {
			return nil, fmt.Errorf("error copying key '%s': %w", key, err)
		}
		result[key] = copied
	}
	return result, nil
}

// sortedMapKeys returns the keys of m in ascending order.
// Whenever results or callback order are collected from a map[string]any (Get wildcard/distributed results, ForEach/Iterate over objects),
// iteration must be deterministic: Go randomizes map iteration order per iteration,
// so without sorting the same operation on the same input would produce a different element order on every call.
// Copy-building loops (deep copy, merge) don't need this — their output is a map, whose order is immaterial.
func sortedMapKeys(m map[string]any) []string {
	return slices.Sorted(maps.Keys(m))
}

// deepCopySliceWithDepth creates a deep copy of a slice with depth tracking SECURITY: Pass depth to recursive calls for stack overflow protection.
// The copy LOGIC is the shared JSON core (see deepCopyMapWithDepth's note);
// this wrapper exists for its per-index error wrapping ("error copying index %d").
func deepCopySliceWithDepth(s []any, depth int) ([]any, error) {
	// A typed-nil slice is JSON null — returned unchanged, preserving the typed-nil identity (see deepCopyMapWithDepth).
	if s == nil {
		return nil, nil
	}
	result := make([]any, len(s))
	for i, val := range s {
		copied, err := deepCopySubtreeWithDepth(val, depth+1)
		if err != nil {
			return nil, fmt.Errorf("error copying index %d: %w", i, err)
		}
		result[i] = copied
	}
	return result, nil
}

// deepCopySubtree performs an optimized deep copy of only the returned subtree.
// It copies just the returned value instead of the entire cached document,
// so it avoids the full-document copy cost whenever Get returns a small portion of a large document.
// PERFORMANCE: JSON-specialized fast path avoids broad type switches.
// - Tier 0: nil → immediate return
// - Tier 1: JSON primitives (bool, float64, string, json.Number) → zero allocation
// - Tier 2: map[string]any / []any → specialized inline copy without error wrapping
// - Tier 3: Fallback for non-JSON types
//
// isImmutablePrimitive reports whether v is an immutable JSON leaf that never needs a defensive copy.
// Single source of truth for Get's copy paths (copyResultForCaller) —
// the sets previously drifted (this set carried Go integers, Get's switches did not),
// staying equivalent only while parse trees produce no Go ints; carrying the widest set everywhere removes that silent precondition.
func isImmutablePrimitive(v any) bool {
	switch v.(type) {
	case nil, bool, float64, string, int, int64, uint, uint64, json.Number, Number:
		return true
	}
	return false
}

func deepCopySubtree(data any) (any, error) {
	return deepCopySubtreeWithDepth(data, 0)
}

func deepCopySubtreeWithDepth(data any, depth int) (any, error) {
	if depth > deepCopyMaxDepth {
		return nil, fmt.Errorf("deep copy depth limit exceeded: maximum depth is %d", deepCopyMaxDepth)
	}

	// Tier 1: JSON primitives — immutable, return as-is.
	switch v := data.(type) {
	case nil:
		return nil, nil
	case bool:
		return v, nil
	case float64:
		return v, nil
	case string:
		return v, nil
	case json.Number:
		return v, nil
	case Number:
		// Number (type Number string) is a distinct named type not matched by `case string` ;
		// without this it falls through to the marshal fallback and is corrupted to a quoted JSON
		// string. Immutable — return as-is.
		return v, nil
	}

	// Tier 2: JSON containers — specialized inline copy
	switch v := data.(type) {
	case map[string]any:
		return deepCopyJSONMapWithDepth(v, depth+1)
	case []any:
		return deepCopyJSONSliceWithDepth(v, depth+1)
	case map[any]any:
		// Same container set validateDepth accepts (encoding.go): without this case a planted
		// map[any]any fell to the Tier-3 marshal fallback, which cannot serialize non-string
		// keys — a SetFromParsed-accepted tree then failed the GetFromParsed result copy with
		// an ErrDepthLimit-classified marshal error. Keys copy verbatim.
		return deepCopyAnyKeyMapWithDepth(v, depth+1)
	}

	// Tier 3: Fallback for non-JSON types (int slices, custom types, etc.) NOTE: Calls
	// deepCopyValueWithDepth directly (not deepCopy) to break the circular call chain: deepCopy →
	// deepCopySubtree → deepCopy.
	return deepCopyValueWithDepth(data, depth)
}

// deepCopyAnyKeyMapWithDepth copies a map[any]any — the container validateDepth accepts (encoding.go) —
// with keys copied verbatim (interface word-pair, immutable for copy purposes when value-shared) and values routed through the JSON copiers so error and depth semantics match the rest of the family.
// A typed-nil map is returned unchanged (JSON null), like the string-keyed copiers.
func deepCopyAnyKeyMapWithDepth(m map[any]any, depth int) (map[any]any, error) {
	if depth > deepCopyMaxDepth {
		return nil, fmt.Errorf("deep copy depth limit exceeded: maximum depth is %d", deepCopyMaxDepth)
	}
	if m == nil {
		return nil, nil
	}
	result := make(map[any]any, len(m))
	for k, v := range m {
		copied, err := deepCopySubtreeWithDepth(v, depth+1)
		if err != nil {
			return nil, fmt.Errorf("error copying key %v: %w", k, err)
		}
		result[k] = copied
	}
	return result, nil
}

// deepCopyJSONMapWithDepth copies a map[string]any that contains only JSON-compatible values,
// bounded by the depth limit.
// PERFORMANCE: Inlined leaf-value copy avoids function call overhead for the common case where most values are JSON primitives (bool, float64, string).
// No fmt.Errorf wrapping — errors propagate directly.
func deepCopyJSONMapWithDepth(m map[string]any, depth int) (map[string]any, error) {
	if depth > deepCopyMaxDepth {
		return nil, fmt.Errorf("deep copy depth limit exceeded: maximum depth is %d", deepCopyMaxDepth)
	}
	// A typed-nil map is JSON null — returned unchanged, preserving the typed-nil identity (see deepCopyMapWithDepth).
	if m == nil {
		return nil, nil
	}
	result := make(map[string]any, len(m))
	for k, v := range m {
		// Inline leaf-value handling to avoid deepCopyJSONValueWithDepth call overhead
		// for the common case (~80% of values are primitives in typical JSON).
		switch val := v.(type) {
		case nil, bool, float64, string, json.Number, Number:
			// Immutable leaf: copy the interface word-pair directly. Routing
			// these through a local `any` ( `copied = val` ) would unbox and then re-box
			// the value on the heap once per element; copying the existing interface value avoids
			// that allocation and remains correct because immutable data is safe to share
			// between the cached original and the copy.
			result[k] = v
		case map[string]any:
			c, err := deepCopyJSONMapWithDepth(val, depth+1)
			if err != nil {
				return nil, err
			}
			result[k] = c
		case []any:
			c, err := deepCopyJSONSliceWithDepth(val, depth+1)
			if err != nil {
				return nil, err
			}
			result[k] = c
		default:
			c, err := deepCopyValueWithDepth(v, depth+1)
			if err != nil {
				return nil, err
			}
			result[k] = c
		}
	}
	return result, nil
}

// deepCopyJSONSliceWithDepth copies a []any that contains only JSON-compatible values, bounded by the depth limit.
// PERFORMANCE: Same inline leaf-value optimization as deepCopyJSONMapWithDepth.
func deepCopyJSONSliceWithDepth(s []any, depth int) ([]any, error) {
	if depth > deepCopyMaxDepth {
		return nil, fmt.Errorf("deep copy depth limit exceeded: maximum depth is %d", deepCopyMaxDepth)
	}
	// A typed-nil slice is JSON null — returned unchanged, preserving the typed-nil identity (see deepCopyMapWithDepth).
	if s == nil {
		return nil, nil
	}
	result := make([]any, len(s))
	for i, v := range s {
		switch val := v.(type) {
		case nil, bool, float64, string, json.Number, Number:
			// Immutable leaf: copy the interface word-pair directly to avoid the unbox→rebox heap
			// allocation (see deepCopyJSONMapWithDepth for rationale).
			result[i] = v
		case map[string]any:
			c, err := deepCopyJSONMapWithDepth(val, depth+1)
			if err != nil {
				return nil, err
			}
			result[i] = c
		case []any:
			c, err := deepCopyJSONSliceWithDepth(val, depth+1)
			if err != nil {
				return nil, err
			}
			result[i] = c
		default:
			c, err := deepCopyValueWithDepth(v, depth+1)
			if err != nil {
				return nil, err
			}
			result[i] = c
		}
	}
	return result, nil
}

// CompareJSON compares two JSON strings for equality by parsing and normalizing them,
// handling numeric precision differences and key ordering.
//
// With no cfg, no security validation is applied, and both sides are marshaled with the stdlib encoder.
// An optional cfg applies security validation (size/depth/dangerous-pattern limits) to both inputs.
// It controls the encoding used for the symmetric comparison (e.g. EscapeHTML).
//
// Example:
//
//	// Default behavior (no config)
//	equal, err := json.CompareJSON(`{"a":1}`, `{"a":1.0}`)
//	// equal == true
//
//	// With configuration
//	equal, err = json.CompareJSON(a, b, json.SecurityConfig())
//
// Errors:
// - an error wrapping the parse failure if either argument is not valid JSON
// - an error if number normalization or marshaling fails
// - when config is supplied, an error if either argument fails security validation
func CompareJSON(json1, json2 string, cfg ...Config) (equal bool, err error) {
	// FAMILY PANIC NET: the no-cfg branch below was the one package-level entry
	// without a recover net — every other entry (withProcessor/withTypedGetter/processorForCfg/
	// the Processor method) degrades to an error instead of crashing the caller.
	defer func() {
		if r := recover(); r != nil {
			equal = false
			err = recoverInternalPanic("CompareJSON", r)
		}
	}()
	// Without config, behavior is unchanged: no security validation and encoding/json marshaling
	// on both sides. With config, delegate to Processor.CompareJSON (built from cfg)
	// so size/depth/dangerous-pattern limits and the configured encoding apply symmetrically.
	if len(cfg) == 0 {
		return compareJSONCore(json1, json2, func(v any) ([]byte, error) {
			return json.Marshal(v)
		})
	}
	// Route through processorForCfg — its cfg branch is exactly the former direct
	// getProcessorWithConfig call, and the function carries the family's panic net
	// (every other package-level entry degrades to an error instead of crashing).
	p, err := processorForCfg(cfg...)
	if err != nil {
		return false, err
	}
	defer releaseProcessorLease(p) // drop the config-cache handout lease after the comparison completes
	return p.CompareJSON(json1, json2, cfg...)
}

// CompareJSON is the Processor method equivalent of the package-level CompareJSON.
// Unlike the package function's no-config path, the method always runs security validation —
// against the supplied cfg when given, otherwise against the processor's own configuration —
// and marshals both sides with the same library encoder,
// so the comparison is symmetric regardless of key order (map keys are sorted on both sides; Marshal always HTML-escapes).
//
// Example:
//
//	equal, err := processor.CompareJSON(a, b)
//	equal, err = processor.CompareJSON(a, b, json.SecurityConfig())
//
// Errors:
// - an error wrapping the parse failure if either argument is not valid JSON
// - an error if number normalization or marshaling fails
// - an error if either argument fails security validation
func (p *Processor) CompareJSON(json1, json2 string, cfg ...Config) (equal bool, err error) {
	// SAFETY: see Get — internal panics surface as an error, not a crash.
	defer func() {
		if r := recover(); r != nil {
			equal = false
			err = recoverInternalPanic("CompareJSON", r)
		}
	}()

	if err := p.checkClosed(); err != nil {
		return false, err
	}

	options, err := p.prepareOptions(cfg...)
	if err != nil {
		return false, err
	}
	defer releaseConfig(options)

	// Honor SkipValidation like the other input funnels.
	if p.effectiveSkipValidation(options) {
		if err := p.validateInputEssentialFor(json1, options); err != nil {
			return false, fmt.Errorf("invalid JSON in first argument: %w", err)
		}
		if err := p.validateInputEssentialFor(json2, options); err != nil {
			return false, fmt.Errorf("invalid JSON in second argument: %w", err)
		}
	} else {
		if err := p.validateInputForOptions(json1, options); err != nil {
			return false, fmt.Errorf("invalid JSON in first argument: %w", err)
		}
		if err := p.validateInputForOptions(json2, options); err != nil {
			return false, fmt.Errorf("invalid JSON in second argument: %w", err)
		}
	}

	// Marshal via THIS processor, not the package-level default — the method must honor p's own
	// limits (MaxJSONSize/MaxDepth) instead of whichever processor getDefaultProcessor() happens
	// to return, and gains encode-funnel governance (beginGovernedOp in encodeWithConfigToBytes)
	// for free. Byte-identical output: Marshal forces EscapeHTML on both routes.
	return compareJSONCore(json1, json2, func(v any) ([]byte, error) {
		// No-cfg must NOT dereference the singleton into Marshal — a DefaultConfig-valued cfg
		// would override the baked MaxJSONSize with the 100MB default.
		if options == &defaultConfigSingleton {
			return p.Marshal(v)
		}
		return p.Marshal(v, *options)
	})
}

// compareJSONCore decodes both inputs with number preservation,
// normalizes numeric leaves (float-form literals fold to float64 so 1 and 1.0 compare equal; integer-form literals stay exact so distinct big integers never collide through the 2^53 mantissa),
// marshals both sides with the same marshal function, and reports byte-identity. It performs no security validation;
// callers validate inputs as needed.
// Using one marshal function for both sides keeps the comparison symmetric regardless of which encoder is chosen.
func compareJSONCore(json1, json2 string, marshal func(any) ([]byte, error)) (bool, error) {
	decoder := newNumberPreservingDecoder(true)

	data1, err := decoder.decodeToAny(json1)
	if err != nil {
		return false, fmt.Errorf("invalid JSON in first argument: %w", err)
	}

	data2, err := decoder.decodeToAny(json2)
	if err != nil {
		return false, fmt.Errorf("invalid JSON in second argument: %w", err)
	}

	// Normalize numbers for comparison (1 == 1.0, but distinct big integers stay distinct)
	data1, err = normalizeNumbersForCompare(data1)
	if err != nil {
		return false, fmt.Errorf("number conversion failed in first argument: %w", err)
	}
	data2, err = normalizeNumbersForCompare(data2)
	if err != nil {
		return false, fmt.Errorf("number conversion failed in second argument: %w", err)
	}

	bytes1, err := marshal(data1)
	if err != nil {
		return false, err
	}

	bytes2, err := marshal(data2)
	if err != nil {
		return false, err
	}

	return bytes.Equal(bytes1, bytes2), nil
}

// MergeJSON merges two JSON objects using deep merge strategy: nested objects are recursively merged according to Config.MergeMode;
// primitive values take json2's value on conflict; ARRAYS union-merge with deduplication under MergeUnion (the default) —
// NOT json2-takes-precedence,
// which only applies to primitives (see the MergeMode docs on Config and the MergeUnion note in types.go).
//
// Merge modes (Config.MergeMode, defaults to MergeUnion):
// - MergeUnion: combines all keys from both objects (default)
// - MergeIntersection: only keys present in both objects
// - MergeDifference: keys in json1 but not in json2
//
// SECURITY SCOPE (documented asymmetry, deliberate): essential DoS limits apply to the INPUTS,
// and the dangerous-pattern scan applies to NEITHER the inputs nor the merged result —
// unlike Set/SetMultiple/Delete,
// the merge output does not run guardMutationResultCritical (merge is a structural utility;
// enforcing the mutation result gate here would be a behavior change for existing callers).
// A value carrying e.g. <script> can therefore pass through to the returned document;
// run the result through Get/Valid when the read funnel's verdict must govern it.
//
// Example:
//
//	// Union merge (default)
//	result, err := json.MergeJSON(a, b)
//
//	// Intersection merge
//	cfg := json.DefaultConfig()
//	cfg.MergeMode = json.MergeIntersection
//	result, err = json.MergeJSON(a, b, cfg)
//
//	// Difference merge
//	cfg.MergeMode = json.MergeDifference
//	result, err = json.MergeJSON(a, b, cfg)
//
// Errors:
// - an error if either argument exceeds the essential size/depth/container limits
// - an error if either argument is not valid JSON
// - an error if either argument is not a JSON object
// - an error if number conversion or final encoding fails
func MergeJSON(json1, json2 string, cfg ...Config) (string, error) {
	return withProcessor(func(p *Processor) (string, error) {
		return p.MergeJSON(json1, json2, cfg...)
	})
}

// MergeJSON is the Processor method equivalent of the package-level MergeJSON; see that function for merge semantics,
// merge modes, and error conditions.
//
// It resolves options from cfg (or the processor's own configuration when cfg is omitted),
// and re-encodes the result with this processor.
// Essential DoS-floor limits (MaxJSONSize, nesting depth, per-container caps)
// apply to every input before decoding; the dangerous-pattern scan is not applied,
// since merge remains a structural utility.
// That input-side-only scope extends to the OUTPUT (see the package-level MergeJSON SECURITY SCOPE):
// the encoded result is not re-scanned by guardMutationResultCritical the way mutation results are,
// so a pattern-carrying value can pass through to the returned document.
//
// Example:
//
//	result, err := processor.MergeJSON(a, b)
//	result, err = processor.MergeJSON(a, b, cfg)
func (p *Processor) MergeJSON(json1, json2 string, cfg ...Config) (result string, err error) {
	// SAFETY: see Get — internal panics surface as an error, not a crash.
	defer func() {
		if r := recover(); r != nil {
			result = ""
			err = recoverInternalPanic("MergeJSON", r)
		}
	}()

	if err := p.checkClosed(); err != nil {
		return "", err
	}

	options, err := p.prepareOptions(cfg...)
	if err != nil {
		return "", err
	}
	defer releaseConfig(options)

	// Essential DoS-floor limits on every input: on no-cfg calls the baked
	// configuration governs (prepareOptions returns the DEFAULT singleton,
	// which would ignore New(cfg)-baked limits).
	limits := options
	if len(cfg) == 0 {
		limits = &p.config
	}
	if err := mergeInputEssential(limits, json1); err != nil {
		return "", fmt.Errorf("first argument: %w", err)
	}
	if err := mergeInputEssential(limits, json2); err != nil {
		return "", fmt.Errorf("second argument: %w", err)
	}

	// No-cfg: the processor's baked configuration applies (doc contract). The epilogue encodes
	// with NO cfg — re-passing p.config as an explicit cfg would route it through the encode
	// surfaces' caller-cfg validation and heal a zero-value processor's degenerate state
	// instead of a healthy no-op.
	if len(cfg) == 0 {
		return mergeJSONWithMode(json1, json2, p.config.MergeMode, func(v any) (string, error) {
			return p.Encode(v)
		})
	}
	return mergeJSONWithMode(json1, json2, options.MergeMode, func(v any) (string, error) {
		return p.Encode(v, *options)
	})
}

// mergeInputEssential runs the essential DoS-floor checks (size, nesting depth, per-container caps, opt-in duplicate keys) on one merge input document,
// under the limits resolved for the call.
func mergeInputEssential(limits *Config, doc string) error {
	return validateEssentialLimits(doc, limits.MaxJSONSize, limits.MaxNestingDepthSecurity,
		limits.MaxObjectKeys, limits.MaxArrayElements, limits.DetectDuplicateKeys)
}

// mergeJSONWithMode decodes both inputs, requires both to be JSON objects, deep-merges them under the given mode,
// normalizes the library's Number type to float64, and encodes the result with the provided marshal function.
// Essential DoS-floor limits are enforced by the callers before decode; this helper itself performs no validation.
func mergeJSONWithMode(json1, json2 string, mode MergeMode, marshal func(any) (string, error)) (string, error) {
	decoder := newNumberPreservingDecoder(true)

	data1, err := decoder.decodeToAny(json1)
	if err != nil {
		return "", fmt.Errorf("invalid JSON in first argument: %w", err)
	}

	data2, err := decoder.decodeToAny(json2)
	if err != nil {
		return "", fmt.Errorf("invalid JSON in second argument: %w", err)
	}

	obj1, ok1 := data1.(map[string]any)
	obj2, ok2 := data2.(map[string]any)

	if !ok1 {
		return "", fmt.Errorf("first JSON is not an object")
	}
	if !ok2 {
		return "", fmt.Errorf("second JSON is not an object")
	}

	merged := internal.DeepMergeWithMode(obj1, obj2, internal.MergeMode(mode))

	// Convert library Number types to float64 for proper encoding
	converted, convErr := convertLibraryNumbers(merged)
	if convErr != nil {
		return "", fmt.Errorf("number conversion failed: %w", convErr)
	}

	return marshal(converted)
}

// convertLibraryNumbers recursively converts the library's Number type to float64.
// This is needed because the library's NumberPreservingDecoder returns Number (not json.Number).
func convertLibraryNumbers(data any) (any, error) {
	return convertLibraryNumbersWithDepth(data, 0)
}

// convertLibraryNumbersWithDepth performs recursive Number conversion with depth tracking.
// SECURITY: Depth limit prevents stack overflow from deeply nested structures.
func convertLibraryNumbersWithDepth(data any, depth int) (any, error) {
	// Leaf rule: library Number → float64 (json.Number intentionally NOT handled — it passes
	// through verbatim, matching the pre-consolidation switch which had no such case).
	return rebuildNumbersTreeDepth(data, depth, func(v any) (any, error) {
		if t, ok := v.(Number); ok {
			f, err := t.Float64()
			if err != nil {
				return t, nil // Keep original if conversion fails
			}
			return f, nil
		}
		return v, nil
	})
}

// normalizeNumbersForCompare is compareJSONCore's number normalization pass.
// Float-form literals fold to float64 so "1" and "1.0" marshal identically and compare equal,
// but integer-form literals stay exact on the DEFAULT encode route (fast path, stdlib fallback):
// folding them through float64 would erase the difference between integers beyond the 2^53 mantissa
// (100000000000000001 and 100000000000000002 both round to 1e17).
// ROUTE CAVEAT: a cfg that routes the marshal through the custom encoder (e.g. SortKeys) re-folds json.Number integer literals beyond int64 via encodeJSONNumber,
// so exactness on that route holds only within int64 — prefer the no-cfg CompareJSON form for big-integer comparisons.
//
// Divergence note vs the old all-float64 behavior: a huge integer literal and a float literal
// of the same magnitude no longer compare equal when the float cannot represent the integer
// exactly (100000000000000001 vs 100000000000000001.0 are now distinct) —
// they are, in fact, different values.
func normalizeNumbersForCompare(data any) (any, error) {
	return normalizeNumbersForCompareDepth(data, 0)
}

// normalizeNumbersForCompareDepth walks like convertLibraryNumbersWithDepth (same depth cap and structure rebuilding) with the integer-form exemption described on normalizeNumbersForCompare.
// rebuildNumbersTreeDepth is the shared bounded rebuild walk behind the three
// number-normalization passes (convertLibraryNumbersWithDepth, normalizeNumbersForCompareDepth,
// normalizeMergedNumbersAtDepth — the parity round M13).
// Their scaffolding was byte-identical: the deepCopyMaxDepth cap, rebuild-always map/slice containers,
// terminal default — only the leaf rule differed, so it is the callback. Depth exhaustion reports the shared depth error;
// the void merge variant maps it back to its unchanged-input contract.
func rebuildNumbersTreeDepth(data any, depth int, leaf func(any) (any, error)) (any, error) {
	if depth > deepCopyMaxDepth {
		return nil, fmt.Errorf("number conversion depth limit exceeded: maximum depth is %d", deepCopyMaxDepth)
	}

	switch v := data.(type) {
	case map[string]any:
		result := make(map[string]any, len(v))
		for key, value := range v {
			converted, err := rebuildNumbersTreeDepth(value, depth+1, leaf)
			if err != nil {
				return nil, err
			}
			result[key] = converted
		}
		return result, nil
	case []any:
		result := make([]any, len(v))
		for i, item := range v {
			converted, err := rebuildNumbersTreeDepth(item, depth+1, leaf)
			if err != nil {
				return nil, err
			}
			result[i] = converted
		}
		return result, nil
	default:
		return leaf(data)
	}
}

func normalizeNumbersForCompareDepth(data any, depth int) (any, error) {
	return rebuildNumbersTreeDepth(data, depth, func(v any) (any, error) {
		switch t := v.(type) {
		case Number:
			if isIntegerFormNumberLiteral(string(t)) {
				return t, nil
			}
			if f, err := t.Float64(); err == nil {
				return f, nil
			}
			return t, nil // Keep original if conversion fails
		case json.Number:
			if isIntegerFormNumberLiteral(string(t)) {
				return t, nil
			}
			if f, err := t.Float64(); err == nil {
				return f, nil
			}
			return t, nil // Keep original if conversion fails
		}
		return v, nil
	})
}

// isIntegerFormNumberLiteral reports whether s is an integer-form JSON number literal —
// an optional '-' followed by digits only (no '.', 'e', or 'E'). Valid JSON has no leading zeros or '+' sign,
// so the literal itself is its canonical form and byte comparison of two such literals is exact numeric equality —
// with ONE exception: "-0" and "0" are distinct literals but equal values
// (pinned as intentional: CompareJSON({"v":-0}, {"v":0}) is false,
// mirroring the fast path's verbatim literal comparison; float-form "-0.0" folds to 0).
func isIntegerFormNumberLiteral(s string) bool {
	if s == "" {
		return false
	}
	if s[0] == '-' {
		s = s[1:]
	}
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// MergeMany merges multiple JSON objects using the unified Config pattern.
// Uses Config.MergeMode to determine the merge strategy (default: MergeUnion).
// Returns error if less than 2 JSON strings are provided.
//
// Example:
//
//	// Union merge (default)
//	result, err := json.MergeMany([]string{config1, config2, config3})
//
//	// Intersection merge
//	cfg := json.DefaultConfig()
//	cfg.MergeMode = json.MergeIntersection
//	result, err = json.MergeMany([]string{config1, config2, config3}, cfg)
//
// SECURITY SCOPE:
// the dangerous-pattern scan applies to neither the inputs nor the folded result (see MergeJSON's SECURITY SCOPE — deliberate,
// documented); pipe the result through Get/Valid when the read funnel's verdict must govern it.
//
// Errors:
// - an error if fewer than 2 JSON strings are provided
// - an error if any input exceeds the essential size/depth/container limits
// - an error if any merge step fails (wrapped with the failing index)
func MergeMany(jsons []string, cfg ...Config) (string, error) {
	return withProcessor(func(p *Processor) (string, error) {
		return p.MergeMany(jsons, cfg...)
	})
}

// MergeMany is the Processor method equivalent of the package-level MergeMany.
// It folds the slice left-to-right IN MEMORY (pairwise DeepMergeWithMode under Config.MergeMode,
// with per-step Number→float64 normalization) and encodes the result once. SECURITY SCOPE:
// the dangerous-pattern scan applies to neither the inputs nor the folded result (see MergeJSON's SECURITY SCOPE — deliberate,
// documented).
//
// Example:
//
//	// Union merge (default)
//	result, err := processor.MergeMany([]string{config1, config2, config3})
//
//	// Intersection merge
//	cfg := json.DefaultConfig()
//	cfg.MergeMode = json.MergeIntersection
//	result, err = processor.MergeMany([]string{config1, config2, config3}, cfg)
//
// Errors:
// - an error if fewer than 2 JSON strings are provided
// - an error if any input exceeds the essential size/depth/container limits
// - an error if any merge step fails (wrapped with the failing index)
func (p *Processor) MergeMany(jsons []string, cfg ...Config) (result string, err error) {
	// SAFETY: see Get — internal panics surface as an error, not a crash.
	defer func() {
		if r := recover(); r != nil {
			result = ""
			err = recoverInternalPanic("MergeMany", r)
		}
	}()

	if err := p.checkClosed(); err != nil {
		return "", err
	}

	if len(jsons) < 2 {
		return "", fmt.Errorf("MergeMany requires at least 2 JSON strings, got %d", len(jsons))
	}

	options, err := p.prepareOptions(cfg...)
	if err != nil {
		return "", err
	}
	defer releaseConfig(options)

	// The trees are folded in memory with the same left-to-right pairwise
	// order, the same MergeMode, and the same object-only requirement.
	mergeMode := options.MergeMode
	if options == &defaultConfigSingleton {
		mergeMode = p.config.MergeMode
	}

	// Essential DoS-floor limits on every input (see MergeJSON). Baked configuration governs
	// no-cfg calls. No total folded-size cap: MergeMany holds all inputs in memory by contract,
	// the per-input cap bounds each decode.
	limits := options
	if options == &defaultConfigSingleton {
		limits = &p.config
	}
	for i, doc := range jsons {
		if err := mergeInputEssential(limits, doc); err != nil {
			return "", fmt.Errorf("merge failed at index %d: %w", i+1, err)
		}
	}

	decoder := newNumberPreservingDecoder(true)

	// The first input is decoded like MergeJSON's first argument;
	// its error text is kept for contract stability.
	mergedAny, decErr := decoder.decodeToAny(jsons[0])
	if decErr != nil {
		return "", fmt.Errorf("merge failed at index 1: invalid JSON in first argument: %w", decErr)
	}
	merged, ok := mergedAny.(map[string]any)
	if !ok {
		return "", fmt.Errorf("merge failed at index 1: first JSON is not an object")
	}

	// The fold reports the failing document by its 1-BASED position (i+1), matching the
	// required-fields precheck above and the first-document errors ("second argument" =
	// jsons[i]); a 0-based i here made the same document report two different indices across
	// failure classes and collided with the first document's "index 1" text.
	for i := 1; i < len(jsons); i++ {
		nextAny, decErr := decoder.decodeToAny(jsons[i])
		if decErr != nil {
			return "", fmt.Errorf("merge failed at index %d: invalid JSON in second argument: %w", i+1, decErr)
		}
		next, ok := nextAny.(map[string]any)
		if !ok {
			return "", fmt.Errorf("merge failed at index %d: second JSON is not an object", i+1)
		}
		folded := internal.DeepMergeWithMode(merged, next, internal.MergeMode(mergeMode))
		nextMerged, ok := folded.(map[string]any)
		if !ok {
			// Unreachable for two map inputs (every merge mode returns a map),
			// kept defensive so the fold can never panic on a map.
			return "", fmt.Errorf("merge failed at index %d: merge result is not an object", i+1)
		}

		// Normalize numbers exactly like MergeJSON's per-step encode/decode round trip: every
		// numeric leaf becomes the library's Number holding the SHORTEST encoding of its float64
		// value, and array-dedup keys are computed from THAT type/text. Keeping raw literals
		// (Number("1.0")) or bare float64s in the accumulator would change
		// union/intersection dedup results.
		normalized := normalizeMergedNumbers(nextMerged)
		merged, ok = normalized.(map[string]any)
		if !ok {
			return "", fmt.Errorf("merge failed at index %d: normalized merge result is not an object", i+1)
		}
	}

	// Encode the float64-converted tree (numbers formatted per the effective config, e.g.
	// FloatPrecision) through the same funnel MergeJSON uses: no cfg encodes with the processor's
	// baked configuration, a supplied cfg REPLACES it.
	converted, convErr := convertLibraryNumbers(merged)
	if convErr != nil {
		return "", fmt.Errorf("number conversion failed: %w", convErr)
	}
	if options == &defaultConfigSingleton {
		// No-cfg sentinel: encode with NO cfg — re-passing p.config as an explicit cfg would
		// route it through caller-cfg validation and heal a zero-value processor.
		return p.Encode(converted)
	}
	return p.Encode(converted, *options)
}

// normalizeMergedNumbers rewrites every numeric leaf to Number(shortest float64 encoding) —
// the in-memory equivalent of a per-step encode→decode round trip. Number("1.0") → Number("1"),
// float64(1.5) → Number("1.5"); values Float64 cannot represent stay as-is, matching convertLibraryNumbers' keep-original rule.
// Pure: builds new containers, never mutates the merge inputs.
func normalizeMergedNumbers(v any) any {
	return normalizeMergedNumbersAtDepth(v, 0)
}

// normalizeMergedNumbersAtDepth is normalizeMergedNumbers with an explicit recursion bound: merge inputs are validated for nesting,
// but the cap no longer RELIES on that precondition — a pathological >deepCopyMaxDepth tree returns unchanged instead of risking unbounded recursion.
// The walk is the shared rebuildNumbersTreeDepth; this variant's depth exhaustion keeps its historical unchanged-input contract (no error channel),
// which for an over-cap tree means the whole input returns unnormalized rather than partially rebuilt —
// same defensive tier, and unreachable for depth-validated merge inputs.
func normalizeMergedNumbersAtDepth(v any, depth int) any {
	out, err := rebuildNumbersTreeDepth(v, depth, func(x any) (any, error) {
		switch t := x.(type) {
		case Number:
			return numberLikeRoundTrip(t), nil
		case json.Number:
			return numberLikeRoundTrip(Number(t)), nil
		case float64:
			return numberFromFloat(t), nil
		}
		return x, nil
	})
	if err != nil {
		return v
	}
	return out
}

// numberLikeRoundTrip reproduces the library's Number lifecycle: parse (exact literal) → float64 → encode (shortest text) → Number.
// Non-numeric literals are kept verbatim, like a decode/convert round trip.
func numberLikeRoundTrip(n Number) Number {
	f, err := n.Float64()
	if err != nil {
		return n
	}
	return numberFromFloat(f)
}

func numberFromFloat(f float64) Number {
	return Number(internal.AppendJSONFloat(make([]byte, 0, 24), f, 64))
}

// convertToTypedCore is the shared core logic for converting a value to type T.
func convertToTypedCore[T any](value any, path string) (T, error) {
	var zero T

	if converted, ok := unifiedTypeConversion[T](value); ok {
		return converted, nil
	}

	// Fallback: re-marshal and unmarshal for complex types. T may implement UnmarshalJSON —
	// stdlib re-panics those on json/v2 toolchains (see unmarshalStdSafe). The marshal side
	// guards for symmetry: value may be a caller-supplied Go value, not only a parse product,
	// depending on the entry point.
	jsonBytes, err := marshalStdSafe(value)
	if err != nil {
		return zero, &JsonsError{
			Op:      "get_typed",
			Path:    path,
			Message: fmt.Sprintf("failed to marshal value for type conversion: %v", err),
			Err:     ErrTypeMismatch,
		}
	}

	var finalResult T
	if err := unmarshalStdSafe(jsonBytes, &finalResult); err != nil {
		return zero, &JsonsError{
			Op:      "get_typed",
			Path:    path,
			Message: fmt.Sprintf("failed to convert value to type %T: %v", finalResult, err),
			Err:     ErrTypeMismatch,
		}
	}

	return finalResult, nil
}

// ============================================================================
// VALUE UTILITIES
// ============================================================================

// isEmptyOrZero checks if a value is empty or its zero value. Supports all standard numeric types, bool,
// string, slices, maps, Number, and json.Number. For slices and maps, returns true if nil or empty (len == 0).
func isEmptyOrZero(v any) bool {
	if v == nil {
		return true
	}
	switch val := v.(type) {
	case string:
		return val == ""
	case int:
		return val == 0
	case int8:
		return val == 0
	case int16:
		return val == 0
	case int32:
		return val == 0
	case int64:
		return val == 0
	case uint:
		return val == 0
	case uint8:
		return val == 0
	case uint16:
		return val == 0
	case uint32:
		return val == 0
	case uint64:
		return val == 0
	case float32:
		return val == 0
	case float64:
		return val == 0
	case bool:
		return !val
	case Number:
		// "0.0" and "0e0" are numeric zeros but not integer literals, so fall back to Float64
		// when Int64 refuses the format.
		if n, err := val.Int64(); err == nil {
			return n == 0
		}
		f, err := val.Float64()
		return err == nil && f == 0
	case json.Number:
		if n, err := val.Int64(); err == nil {
			return n == 0
		}
		f, err := val.Float64()
		return err == nil && f == 0
	case []any:
		return len(val) == 0
	case map[string]any:
		return len(val) == 0
	case map[any]any:
		return len(val) == 0
	default:
		// Honor the documented "slices, maps" contract for TYPED containers too ([]string{},
		// map[string]string{}). Strings stay excluded: the contract is container types.
		switch reflect.ValueOf(v).Kind() {
		case reflect.Slice, reflect.Map, reflect.Array:
			return reflect.ValueOf(v).Len() == 0
		}
		return false
	}
}
