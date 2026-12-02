package json

import (
	"fmt"
	"strings"
	"sync"

	"github.com/cybergodev/json/internal"
)

// iterableValuePool pools IterableValue objects to reduce allocations
// PERFORMANCE: Significant reduction in allocations during nested iteration
//
// GEN-001 P0-1 single-putter invariant: exactly one goroutine — the iteration
// loop that took a value from the pool — ever Puts it back, and only after
// its callback returned. The public Release() merely clears the data
// reference and never touches the pool. This invariant closes the pool
// corruption the previous design allowed (Release and putIterableValue both
// Put, potentially from different goroutines: after a re-Get reset the
// released flag, a late Put that should have lost its guard instead won it
// and recycled an object another goroutine was actively using). Values handed
// to a callback must not be retained past the callback — pooling APIs
// recycle them immediately after it returns.
var iterableValuePool = sync.Pool{
	New: func() any {
		return &IterableValue{}
	},
}

// getIterableValue takes an IterableValue from the pool with data set.
// Must be called on the goroutine that will later putIterableValue the value
// (the single-putter invariant above).
func getIterableValue(data any) *IterableValue {
	iv := iterableValuePool.Get().(*IterableValue)
	iv.data = data
	iv.released = false
	return iv
}

// putIterableValue returns an IterableValue to the pool. The released guard
// makes it idempotent — a structural double-put at a call site inserts the
// pointer only once. Only the owning iteration loop calls this.
func putIterableValue(iv *IterableValue) {
	if iv.released {
		return
	}
	iv.released = true
	iv.data = nil
	iterableValuePool.Put(iv)
}

// releaseIterableValues returns a slice of IterableValue objects to the pool.
// Nil-ing data before the Put avoids pinning the (possibly 1MB) parsed line
// in the pool.
func releaseIterableValues(items []*IterableValue) {
	for _, iv := range items {
		putIterableValue(iv)
	}
}

// IterableValue wraps a value to provide convenient access methods during iteration.
// Used by the Foreach* family of callback functions to provide structured access.
// Note: Simplified to avoid resource leaks from holding processor/iterator references.
//
// Example:
//
//	err := processor.ForeachWithError(data, "items", func(key any, item *json.IterableValue) error {
//	    name := item.GetString("name")
//	    age := item.GetInt("age")
//	    fmt.Printf("Name: %s, Age: %d\n", name, age)
//	    return nil
//	})
type IterableValue struct {
	data any
	// released is a same-goroutine double-put guard for putIterableValue:
	// set when the value is returned to the pool, reset when the pool hands
	// the object out again. GEN-001 P0-1: the public Release does NOT set it
	// — a Released value still belongs to the owning loop, which recycles it
	// (with data already cleared) as usual.
	released bool
}

// newIterableValue creates an IterableValue from data.
// This is primarily used internally by iteration functions.
// Takes values from the pool when possible to skip the allocation.
func newIterableValue(data any) *IterableValue {
	return getIterableValue(data)
}

// GetData returns the underlying data
func (iv *IterableValue) GetData() any {
	return iv.data
}

// Break returns a signal to stop iteration without error.
// Use it in ForeachFile/ForeachFileChunked callback to exit early.
//
// Example:
//
//	processor.ForeachFile("data.json", func(key any, item *json.IterableValue) error {
//	    if item.GetInt("id") == targetId {
//	        return item.Break() // stop iteration
//	    }
//	    return nil // continue
//	})
func (iv *IterableValue) Break() error {
	return errBreak
}

// Get returns a value by path (supports dot notation and array indices)
func (iv *IterableValue) Get(path string) any {
	if path == "" || path == "." {
		return iv.data
	}

	// Use enhanced path navigation for complex paths
	if isComplexPathIterator(path) {
		// Use compiled path cache for complex paths. Get returns an
		// INDEPENDENT CLONE (compiled_path.go) — callers may Release() it for
		// pool reuse; skipping the Release is harmless (GC). (AD-002 m9: the
		// old "do NOT Release cached paths" note described the pre-clone
		// design and contradicted the cache's contract.)
		// AD-002 P1 (C3): this always uses the BUILT-IN parser — IterableValue
		// is processor-independent, so Config.CustomPathParser does not apply
		// here (the Config.CustomPathParser godoc discloses this exception).
		cp, err := internal.GetGlobalCompiledPathCache().Get(path)
		if err != nil {
			return nil
		}
		result, err := cp.Get(iv.data)
		if err != nil {
			return nil
		}
		return result
	}

	// Fast path for simple paths - avoid strings.Split allocation
	current := iv.data
	start := 0
	for i := 0; i <= len(path); i++ {
		if i == len(path) || path[i] == '.' {
			if i > start {
				part := path[start:i]
				// R6 (M4): a bare numeric dot part is array-index grammar in
				// the canonical parser ("items.0.id" == "items[0].id"), so the
				// map-only descent below returned nil the moment current was
				// an array — Get resolved the path while IterableValue.Get
				// silently missed. Index arrays on numeric parts; numeric
				// parts on MAPS keep key semantics (the recursive engine's
				// documented {"0":"x"} behavior).
				if arr, ok := current.([]any); ok {
					idx, isIdx := internal.ParseArrayIndex(part)
					if !isIdx || idx < 0 || idx >= len(arr) {
						return nil
					}
					current = arr[idx]
					start = i + 1
					continue
				}
				obj, ok := current.(map[string]any)
				if !ok {
					return nil
				}
				current, ok = obj[part]
				if !ok {
					return nil
				}
			}
			start = i + 1
		}
	}
	return current
}

// getSimpleValue retrieves a raw value from the underlying data by simple key lookup.
// Returns (value, true) if found, (nil, false) otherwise.
func (iv *IterableValue) getSimpleValue(key string) (any, bool) {
	obj, ok := iv.data.(map[string]any)
	if !ok {
		return nil, false
	}
	val, exists := obj[key]
	return val, exists
}

// resolveValue retrieves a value by key or path, handling both simple and complex paths.
// For complex paths, delegates to iv.Get(). For simple paths, does a direct map lookup.
func (iv *IterableValue) resolveValue(key string) (any, bool) {
	switch getPathType(key) {
	case pathTypeComplex:
		val := iv.Get(key)
		return val, val != nil
	case pathTypeSimple:
		return iv.getSimpleValue(key)
	}
	return nil, false
}

// getTypedValue resolves a value and applies a type conversion function.
// Returns the converted value on success, or the provided zero value on
// failure. AD-002 (m4): the zero-value special case of
// getTypedValueWithDefault — one implementation, two names.
func getTypedValue[T any](iv *IterableValue, key string, convert func(any) (T, bool), zero T) T {
	return getTypedValueWithDefault(iv, key, convert, zero)
}

// getTypedValueWithDefault resolves a value and applies a type conversion function.
// Returns the converted value on success, or the provided default on failure.
func getTypedValueWithDefault[T any](iv *IterableValue, key string, convert func(any) (T, bool), defaultVal T) T {
	val, found := iv.resolveValue(key)
	if !found || val == nil {
		return defaultVal
	}
	if result, ok := convert(val); ok {
		return result
	}
	return defaultVal
}

// GetString returns a string value by key or path.
func (iv *IterableValue) GetString(key string) string {
	val, found := iv.resolveValue(key)
	if !found || val == nil {
		return ""
	}
	if str, ok := val.(string); ok {
		return str
	}
	return convertToString(val)
}

// GetInt returns an int value by key or path.
func (iv *IterableValue) GetInt(key string) int {
	return getTypedValue(iv, key, convertToInt, 0)
}

// GetFloat64 returns a float64 value by key or path.
func (iv *IterableValue) GetFloat64(key string) float64 {
	return getTypedValue(iv, key, convertToFloat64, 0.0)
}

// GetBool returns a bool value by key or path.
func (iv *IterableValue) GetBool(key string) bool {
	return getTypedValue(iv, key, convertToBool, false)
}

// GetArray returns an array value by key or path.
func (iv *IterableValue) GetArray(key string) []any {
	return getTypedValue(iv, key, func(v any) ([]any, bool) {
		arr, ok := v.([]any)
		return arr, ok
	}, nil)
}

// GetObject returns an object value by key or path.
func (iv *IterableValue) GetObject(key string) map[string]any {
	return getTypedValue(iv, key, func(v any) (map[string]any, bool) {
		m, ok := v.(map[string]any)
		return m, ok
	}, nil)
}

// GetWithDefault returns a value by key or path with a default fallback.
func (iv *IterableValue) GetWithDefault(key string, defaultValue any) any {
	val, found := iv.resolveValue(key)
	if !found || val == nil {
		return defaultValue
	}
	return val
}

// GetStringWithDefault returns a string value by key or path with a default fallback.
func (iv *IterableValue) GetStringWithDefault(key string, defaultValue string) string {
	return getTypedValueWithDefault(iv, key, func(v any) (string, bool) {
		str, ok := v.(string)
		return str, ok
	}, defaultValue)
}

// GetIntWithDefault returns an int value by key or path with a default fallback.
func (iv *IterableValue) GetIntWithDefault(key string, defaultValue int) int {
	return getTypedValueWithDefault(iv, key, convertToInt, defaultValue)
}

// GetFloat64WithDefault returns a float64 value by key or path with a default fallback.
func (iv *IterableValue) GetFloat64WithDefault(key string, defaultValue float64) float64 {
	return getTypedValueWithDefault(iv, key, convertToFloat64, defaultValue)
}

// GetBoolWithDefault returns a bool value by key or path with a default fallback.
func (iv *IterableValue) GetBoolWithDefault(key string, defaultValue bool) bool {
	return getTypedValueWithDefault(iv, key, convertToBool, defaultValue)
}

// Exists checks if a key or path exists in the object.
func (iv *IterableValue) Exists(key string) bool {
	_, found := iv.resolveValue(key)
	return found
}

// IsNullData checks if the whole value is null (for backward compatibility).
func (iv *IterableValue) IsNullData() bool {
	return iv.data == nil
}

// IsNull checks if a specific key's or path's value is null.
// AD-002 (m4, disclosure): a MISSING key also reports true — missing and
// JSON-null are conflated by this historical behavior. Distinguish the two
// with SafeGet/Get + Exists-style checks if it matters.
func (iv *IterableValue) IsNull(key string) bool {
	val, found := iv.resolveValue(key)
	if !found {
		return true
	}
	return val == nil
}

// IsEmptyData checks if the whole value is empty (for backward compatibility).
func (iv *IterableValue) IsEmptyData() bool {
	if iv.data == nil {
		return true
	}
	switch v := iv.data.(type) {
	case []any:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	case string:
		return v == ""
	default:
		return false
	}
}

// IsEmpty checks if a specific key's or path's value is empty.
func (iv *IterableValue) IsEmpty(key string) bool {
	val, found := iv.resolveValue(key)
	if !found || val == nil {
		return true
	}
	return isEmptyOrZero(val)
}

// ForeachNested iterates over nested JSON structures with a path
func (iv *IterableValue) ForeachNested(path string, fn func(key any, item *IterableValue)) {
	var data = iv.data

	if path != "" && path != "." {
		var err error
		data, err = navigateToPathSimple(iv.data, path)
		if err != nil {
			return
		}
	}

	foreachNestedOnValue(data, fn)
}

// Release drops the value's data reference immediately, letting large parsed
// payloads be garbage-collected before the iteration finishes.
//
// WHEN this matters: iterator.go's Foreach family pools every value as soon
// as its callback returns, and the chunked JSONL APIs (StreamJSONLChunked,
// ForeachFileChunked) pool after each BATCH callback — under those APIs the
// values handed to callbacks are recycled and must not be retained past the
// callback. The serial JSONL APIs (StreamJSONL and friends) do NOT pool:
// their values are caller-owned and safe to retain. (D-002 doc correction:
// the old text claimed ALL iteration functions pool.)
//
// GEN-001 P0-1: Release is mark-only — it does NOT return the object to the
// pool. Under concurrent iteration a callback's Put could race another
// goroutine's Get (resetting the pool guard), turning the owning loop's own
// later put into a second Put of an object in active use. Instead the owning
// loop alone recycles the value after the callback returns, with the data
// already cleared. On the non-pooling serial APIs Release is safe too: it
// simply clears the caller-owned value's data.
func (iv *IterableValue) Release() {
	iv.data = nil
}

// navigateToPathSimple provides simple path navigation for IterableValue
func navigateToPathSimple(data any, path string) (any, error) {
	current := data
	parts := strings.Split(path, ".")

	for _, part := range parts {
		if part == "" {
			continue
		}

		switch v := current.(type) {
		case map[string]any:
			var ok bool
			current, ok = v[part]
			if !ok {
				return nil, newPathError(part, fmt.Sprintf("key not found: %s", part), ErrPathNotFound)
			}
		default:
			return nil, newPathError(part, fmt.Sprintf("cannot access property '%s' on type %T", part, current), ErrTypeMismatch)
		}
	}

	return current, nil
}

// isComplexPathIterator checks if the path contains array indices or other
// complex syntax. AD-002 (m5, disclosure): this classifier recognizes only
// '[' / ']' — NARROWER than internal.IsComplexPath (which also counts '{',
// '}', '*', ':'). IterableValue.Get routes on it, so an IterableValue path
// like "{flat:field}" or "users[*]" is NOT treated as complex here and
// degrades to a literal-key lookup; the full path language lives on
// Processor.Get. Keep the two classifiers' scopes in mind when adding syntax.
func isComplexPathIterator(path string) bool {
	return strings.ContainsAny(path, "[]")
}
