package json

import (
	"strings"
	"sync"

	"github.com/cybergodev/json/internal"
)

// iterableValuePool pools IterableValue objects to reduce allocations PERFORMANCE: Significant reduction in allocations during nested iteration
//
// Single-putter invariant: exactly one goroutine — the iteration loop that took a value from the pool —
// ever Puts it back, and only after its callback returned. The public Release() merely clears the data reference and never touches the pool.
// Values handed to a callback must not be retained past the callback — pooling APIs recycle them immediately after it returns.
var iterableValuePool = sync.Pool{
	New: func() any {
		return &IterableValue{}
	},
}

// getIterableValue takes an IterableValue from the pool with data set.
// Must be called on the goroutine that will later putIterableValue the value (the single-putter invariant above).
func getIterableValue(data any) *IterableValue {
	iv := iterableValuePool.Get().(*IterableValue)
	iv.data = data
	iv.released = false
	return iv
}

// putIterableValue returns an IterableValue to the pool. The released guard makes it idempotent —
// a structural double-put at a call site inserts the pointer only once. Only the owning iteration loop calls this.
func putIterableValue(iv *IterableValue) {
	if iv.released {
		return
	}
	iv.released = true
	iv.data = nil
	iterableValuePool.Put(iv)
}

// releaseIterableValues returns a slice of IterableValue objects to the pool.
// Nil-ing data before the Put avoids pinning the (possibly 1MB) parsed line in the pool.
func releaseIterableValues(items []*IterableValue) {
	for _, iv := range items {
		putIterableValue(iv)
	}
}

// IterableValue wraps a value to provide convenient access methods during iteration.
// Used by the Foreach* family of callback functions to provide structured access.
//
// Example:
//
//	err := processor.ForeachWithError(data, "items", func(key any, item *json.IterableValue) error {
//	 name := item.GetString("name")
//	 age := item.GetInt("age")
//	 fmt.Printf("Name: %s, Age: %d\n", name, age)
//	 return nil
//	})
type IterableValue struct {
	data any
	// released is a same-goroutine double-put guard for putIterableValue: set when the value is returned to the pool,
	// reset when the pool hands the object out again. The public Release does NOT set it — a Released value still belongs to the owning loop,
	// which recycles it (with data already cleared) as usual.
	released bool
}

// newIterableValue creates an IterableValue from data. This is primarily used internally by iteration functions.
// Takes values from the pool when possible to skip the allocation.
func newIterableValue(data any) *IterableValue {
	return getIterableValue(data)
}

// GetData returns the underlying data
func (iv *IterableValue) GetData() any {
	if iv == nil {
		return nil
	}
	return iv.data
}

// Break returns a signal to stop iteration without error. Use it in ForeachFile/ForeachFileChunked callback to exit early.
//
// Example:
//
//	processor.ForeachFile("data.json", func(key any, item *json.IterableValue) error {
//	 if item.GetInt("id") == targetId {
//	 return item.Break() // stop iteration
//	 }
//	 return nil // continue
//	})
func (iv *IterableValue) Break() error {
	return errBreak
}

// Get returns a value by path (supports dot notation and array indices)
func (iv *IterableValue) Get(path string) any {
	val, _ := iv.lookup(path)
	return val
}

// lookup resolves path to (value, found). found distinguishes "path exists with JSON null" from "path does not exist" —
// Get collapses both to nil, so consumers that need the distinction (resolveValue/Exists/IsNull) must use lookup.
// Resolution order and semantics are identical to Get's historical behavior; only the found signal is new.
// GRAMMAR SCOPE: dot notation and array indices, plus the ROOT-ONLY JSON Pointer form "/".
// Multi-segment Pointer paths ("/a/b") are NOT Pointer grammar here — '/' is outside isComplexPathIterator's charset,
// so they resolve as literal keys,
// diverging from Processor.Get's parseJSONPointer verdicts (see isComplexPathIterator's disclosure).
// EMPTY DOT SEGMENTS are skipped ("a..b" resolves as "a.b") — Processor.Get folds them the same
// way; only a COMPLETE ".." segment (e.g. "a/..") trips the traversal gate. Read-only on
// already-parsed trees, so the folding carries no security surface.
func (iv *IterableValue) lookup(path string) (any, bool) {
	// NIL SAFETY (house convention, see Processor): a nil receiver reports a miss —
	// guards here cover Get/Exists/IsNull/IsEmpty and the whole typed-accessor family,
	// which all funnel through lookup/resolveValue.
	//
	// TWIN (deliberate, tested parity): this simple-path loop mirrors Processor.Get's
	// resolution semantics step for step (dot split, canonical index tokens, JSON-Pointer
	// root) instead of delegating to it — an IterableValue must resolve without a processor
	// and without re-parsing. Consolidating the step primitive into internal is a tracked
	// follow-up; until then, ANY resolution-rule change lands in both engines plus their
	// parity pins (see the per-branch parity notes below).
	if iv == nil {
		return nil, false
	}
	if path == "" || path == "." {
		return iv.data, true
	}
	// JSON Pointer root parity with Processor.Get: "/" addresses the ROOT OBJECT'S EMPTY-KEY
	// member (RFC 6901, documented on Get). Without this special case the simple-dot-path loop
	// below would resolve the LITERAL key "/" — so on {"":{"a":1}}, Get("/") returned {"a":1}
	// while item.Get("/") returned nil. Non-object roots behave like Get (not found).
	if path == "/" {
		if obj, ok := iv.data.(map[string]any); ok {
			val, exists := obj[""]
			return val, exists
		}
		return nil, false
	}

	// Use enhanced path navigation for complex paths
	if isComplexPathIterator(path) {
		// Complex-path results are, like the simple-path results below, live references
		// into the wrapped data (CompiledPath.Get navigates the tree without copying) — mutating
		// a returned map/slice writes through to the source. This always uses the BUILT-IN parser
		// — IterableValue is processor-independent, so Config.CustomPathParser does not apply
		// here (the Config.CustomPathParser godoc discloses this exception).
		cp, err := internal.GetGlobalCompiledPathCache().Get(path)
		if err != nil {
			return nil, false
		}
		// The cache hands out an independent clone that must return to its pool — without
		// Release every complex-path query (e.g. item.GetInt("items[0].x") inside a Foreach
		// callback) leaks one CompiledPath+segments allocation per call.
		defer cp.Release()
		result, err := cp.Get(iv.data)
		if err != nil {
			return nil, false
		}
		// Found — including a JSON null leaf: cp.Get returns (nil, nil) for an existing null,
		// and reporting found=false here would make Exists lie about dotted null leaves.
		return result, true
	}

	// Fast path for simple dot paths - avoid strings.Split allocation.
	// Splits on UNESCAPED dots only and unescapes each property part, mirroring the
	// canonical parser's escape model (smartSplitPath + UnescapePathSegment): keys
	// containing \. \\ \[ \] \{ \} resolve identically on both layers. This loop
	// previously split on raw dots and silently missed escaped keys that Get resolves
	// (TestPathEscapeIntegration pins Get's side).
	current := iv.data
	rest := path
	for rest != "" {
		dot := internal.IndexUnescapedSpecial(rest, ".")
		if part := rest[:dot]; part != "" {
			if strings.IndexByte(part, '\\') >= 0 {
				part = internal.UnescapePathSegment(part)
			}
			// A bare numeric dot part is array-index grammar in the canonical parser
			// ("items.0.id" == "items[0].id"), so a map-only descent would silently miss
			// array elements that Get resolves. The grammar matches the compiled path's
			// indexTokenSegment exactly: negative dot indexes count from the end
			// (NormalizeIndex), non-canonical digit tokens ("01") keep property-key
			// semantics and never match array elements — one token, one addressing, on
			// both layers. Numeric parts on MAPS keep key semantics (the recursive
			// engine's documented {"0":"x"} behavior).
			if arr, ok := current.([]any); ok {
				idx, isIdx := internal.ParseArrayIndex(part)
				if !isIdx || !internal.IsCanonicalIndexToken(part) {
					return nil, false
				}
				idx = internal.NormalizeIndex(idx, len(arr))
				if idx < 0 || idx >= len(arr) {
					return nil, false
				}
				current = arr[idx]
			} else {
				obj, ok := current.(map[string]any)
				if !ok {
					return nil, false
				}
				val, exists := obj[part]
				if !exists {
					return nil, false
				}
				current = val
			}
		}
		if dot == len(rest) {
			break
		}
		rest = rest[dot+1:]
	}
	// A found null leaf arrives here as (nil, true) — the distinction resolveValue needs.
	return current, true
}

// resolveValue resolves a key or path for the typed-accessor family.
// Everything routes through iv.lookup(): it is the only resolver that handles map keys, canonical array-index parts,
// and root access under one grammar. Routing "simple" keys to a map-only shortcut silently missed array-root elements Get resolves —
// a bare "0" returned miss from GetInt/Exists/IsNull while Get resolved it (found now also distinguishes "missing" from "existing JSON null": a null leaf reports found=true).
func (iv *IterableValue) resolveValue(key string) (any, bool) {
	if iv == nil {
		return nil, false
	}
	return iv.lookup(key)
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
	return getTypedValueWithDefault(iv, key, convertToInt, 0)
}

// GetFloat64 returns a float64 value by key or path.
func (iv *IterableValue) GetFloat64(key string) float64 {
	return getTypedValueWithDefault(iv, key, convertToFloat64, 0.0)
}

// GetBool returns a bool value by key or path.
func (iv *IterableValue) GetBool(key string) bool {
	return getTypedValueWithDefault(iv, key, convertToBool, false)
}

// GetArray returns an array value by key or path.
func (iv *IterableValue) GetArray(key string) []any {
	return getTypedValueWithDefault(iv, key, func(v any) ([]any, bool) {
		arr, ok := v.([]any)
		return arr, ok
	}, nil)
}

// GetObject returns an object value by key or path.
func (iv *IterableValue) GetObject(key string) map[string]any {
	return getTypedValueWithDefault(iv, key, func(v any) (map[string]any, bool) {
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

// GetStringWithDefault returns a string value by key or path with a default fallback. Conversion is lenient,
// matching GetString: non-string values (numbers, bools) convert to their string form;
// the default only applies to missing/null/unconvertible values.
func (iv *IterableValue) GetStringWithDefault(key string, defaultValue string) string {
	return getTypedValueWithDefault(iv, key, func(v any) (string, bool) {
		return convertToString(v), true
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
	if iv == nil {
		return true
	}
	return iv.data == nil
}

// IsNull checks if a specific key's or path's value is null. A MISSING key also reports true —
// missing and JSON-null are conflated. Distinguish the two with SafeGet/Get + Exists-style checks if it matters.
func (iv *IterableValue) IsNull(key string) bool {
	val, found := iv.resolveValue(key)
	if !found {
		return true
	}
	return val == nil
}

// IsEmptyData checks if the whole value is empty (for backward compatibility).
func (iv *IterableValue) IsEmptyData() bool {
	if iv == nil || iv.data == nil {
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

// ForeachNested iterates over nested JSON structures with a path.
// Resolution uses the same full path grammar as Get (dot keys, numeric dot parts, bracket indices) via lookup;
// an unresolvable path is a silent zero-invocation return (void semantics).
func (iv *IterableValue) ForeachNested(path string, fn func(key any, item *IterableValue)) {
	// NIL SAFETY: a nil receiver is a zero-invocation return, matching the
	// unresolvable-path semantics below.
	if iv == nil {
		return
	}
	var data = iv.data

	if path != "" && path != "." {
		var found bool
		data, found = iv.lookup(path)
		if !found {
			return
		}
	}

	foreachNestedOnValue(data, fn)
}

// Release drops the value's data reference immediately,
// letting large parsed payloads be garbage-collected before the iteration finishes.
//
// WHEN this matters: iterator.go's Foreach family pools every value as soon as its callback returns,
// and the chunked JSONL APIs (StreamJSONLChunked, ForeachFileChunked) pool after each BATCH callback —
// under those APIs the values handed to callbacks are recycled, and must not be retained past the callback.
// The serial JSONL APIs (StreamJSONL and friends) do NOT pool: their values are caller-owned and safe to retain.
//
// Release is mark-only — it does NOT return the object to the pool. Under concurrent iteration,
// a callback's Put could race another goroutine's Get (resetting the pool guard),
// turning the owning loop's own later put into a second Put of an object in active use.
// Instead the owning loop alone recycles the value after the callback returns, with the data already cleared.
// On the non-pooling serial APIs Release is safe too: it clears the caller-owned value's data.
//
// GOROUTINE CONTRACT: Release (like the pools' Put paths) writes iv.data unsynchronized,
// so call it only from the goroutine that owns the iteration or received the value —
// never concurrently from another goroutine while the iteration is live.
func (iv *IterableValue) Release() {
	if iv == nil {
		return
	}
	iv.data = nil
}

// isComplexPathIterator routes IterableValue paths to the compiled engine. It delegates to internal.IsComplexPath —
// the SAME grammar-shape predicate the canonical parser side uses — so both layers agree on which shapes the engine owns.
// It previously recognized only '[' / ']',
// so a bare `*` wildcard (documented Get syntax, parsed as [*]) fell through to the simple-key loop here and silently MISSED where Get distributes.
// Residual divergences (disclosed, an earlier hardening round):
//   - `{field}` extraction paths now reach the engine, which REJECTS extraction on this route —
//     IterableValue.Get keeps its dot-notation/array-index grammar.
//   - JSON Pointer parity is ROOT-ONLY: '/' is not in IsComplexPath's charset,
//     so only the single-slash root form routes to the special case in lookup.
//     Multi-segment Pointer paths ("/a/b", "/a/0", "/a/-1")
//     fall through to the dot loop and resolve as LITERAL keys — lookup looks up the key "/a" —
//     where Processor.Get parses them via parseJSONPointer. Same expression, two verdicts.
//     Documents holding literal "/a/b"-shaped keys rely on this,
//     so converging the grammar is a behavior change deferred to a major version.
func isComplexPathIterator(path string) bool {
	return internal.IsComplexPath(path)
}
