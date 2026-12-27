package internal

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"strconv"
	"strings"
	"sync"
)

// MergeMode defines the merge strategy for combining JSON objects and arrays
type MergeMode int

const (
	// MergeUnion performs union merge - combines all keys/elements (default)
	MergeUnion MergeMode = iota
	// MergeIntersection performs intersection merge - only common keys/elements
	MergeIntersection
	// MergeDifference performs difference merge - keys/elements only in base
	MergeDifference
)

// String returns a human-readable name for the MergeMode.
func (m MergeMode) String() string {
	switch m {
	case MergeUnion:
		return "union"
	case MergeIntersection:
		return "intersection"
	case MergeDifference:
		return "difference"
	default:
		return fmt.Sprintf("unknown(%d)", m)
	}
}

// deepMerge recursively merges two JSON values using union merge strategy (default). Currently test-only.
// Delegates to DeepMergeWithMode.
func deepMerge(base, override any) any {
	return DeepMergeWithMode(base, override, MergeUnion)
}

// visitedMapPool reduces allocations in DeepMerge by reusing visited maps
var visitedMapPool = sync.Pool{
	New: func() any {
		m := make(map[uintptr]bool, 16)
		return &m
	},
}

func getVisitedMap() *map[uintptr]bool {
	return visitedMapPool.Get().(*map[uintptr]bool)
}

func putVisitedMap(m *map[uintptr]bool) {
	for k := range *m {
		delete(*m, k)
	}
	visitedMapPool.Put(m)
}

// DeepMergeWithMode recursively merges two JSON values with specified mode
func DeepMergeWithMode(base, override any, mode MergeMode) any {
	visited := getVisitedMap()
	defer putVisitedMap(visited)
	return deepMergeWithMode(base, override, mode, 0, *visited)
}

func deepMergeWithMode(base, override any, mode MergeMode, depth int, visited map[uintptr]bool) any {
	if depth > MaxDeepMergeDepth {
		// Defensive only: the cap is aligned with MaxNestingDepth, so validated input
		// (bounded by MaxNestingDepthSecurity) can no longer reach this branch.
		return override
	}

	baseMap, baseIsMap := base.(map[string]any)
	overrideMap, overrideIsMap := override.(map[string]any)

	if baseIsMap && overrideIsMap {
		return mergeObjects(baseMap, overrideMap, mode, depth, visited)
	}

	baseArray, baseIsArray := base.([]any)
	overrideArray, overrideIsArray := override.([]any)

	if baseIsArray && overrideIsArray {
		return mergeArrays(baseArray, overrideArray, mode, visited)
	}

	// For non-map, non-array types
	switch mode {
	case MergeDifference:
		// Difference mode: if values are different, exclude (return nil)
		// If values are the same, they're not "different" so also exclude
		return nil
	case MergeIntersection:
		// Intersection mode: include if values are equal (use override)
		// For primitives, we can't easily compare, so use override
		return override
	default: // MergeUnion
		return override
	}
}

// mapPtr extracts the map header pointer for use as a cycle-detection identity key.
// It goes through reflect.ValueOf(...).Pointer(), which returns the runtime hmap pointer as a uintptr;
// the transient reflect.Value wrapper is a small stack allocation, traded for staying off unsafe here.
// As with any uintptr derived from a pointer, the value must not outlive the map it identifies —
// safe for the visited-set usage in mergeObjects, whose maps are held live by the caller for the duration of the merge.
func mapPtr(m map[string]any) uintptr {
	return reflect.ValueOf(m).Pointer()
}

// mergeObjects handles object merging based on mode
func mergeObjects(baseMap, overrideMap map[string]any, mode MergeMode, depth int, visited map[uintptr]bool) map[string]any {
	// Depth gate (defense-in-depth): union/intersection re-enter deepMergeWithMode every
	// level (which caps at MaxDeepMergeDepth), but the difference branch recurses
	// mergeObjects→mergeObjectsDifference directly and previously skipped the cap entirely —
	// the same deep input truncated under two modes and sailed through under a third. The
	// fail-open verdict matches deepMergeWithMode's.
	if depth > MaxDeepMergeDepth {
		return overrideMap
	}
	// Cycle detection — mapPtr yields the map header pointer as identity
	// (see its comment for the allocation trade-off)
	basePtr := mapPtr(baseMap)
	if visited[basePtr] {
		return overrideMap
	}
	visited[basePtr] = true
	defer delete(visited, basePtr)

	switch mode {
	case MergeUnion:
		return mergeObjectsUnion(baseMap, overrideMap, mode, depth, visited)
	case MergeIntersection:
		return mergeObjectsIntersection(baseMap, overrideMap, mode, depth, visited)
	case MergeDifference:
		return mergeObjectsDifference(baseMap, overrideMap, mode, depth, visited)
	}
	return make(map[string]any)
}

// mergeObjectsUnion performs union merge - combines all keys from both objects PERFORMANCE: Pre-allocates result map with capacity hint
func mergeObjectsUnion(baseMap, overrideMap map[string]any, mode MergeMode, depth int, visited map[uintptr]bool) map[string]any {
	// PERFORMANCE: Pre-allocate with combined size hint
	result := make(map[string]any, len(baseMap)+len(overrideMap))

	// Copy all keys from base
	maps.Copy(result, baseMap)

	// Merge override keys
	for key, overrideValue := range overrideMap {
		if baseValue, exists := baseMap[key]; exists {
			// Both exist - recursively merge
			result[key] = deepMergeWithMode(baseValue, overrideValue, mode, depth+1, visited)
		} else {
			// Only in override - add directly
			result[key] = overrideValue
		}
	}

	return result
}

// mergeObjectsIntersection performs intersection merge - only keys present in both PERFORMANCE: Pre-allocates result map with capacity hint
func mergeObjectsIntersection(baseMap, overrideMap map[string]any, mode MergeMode, depth int, visited map[uintptr]bool) map[string]any {
	// PERFORMANCE: Pre-allocate with min size hint
	minLen := min(len(baseMap), len(overrideMap))
	result := make(map[string]any, minLen)

	// Only include keys that exist in both. In intersection mode deepMergeWithMode returns
	// the override verbatim for leaf pairs, so JSON nulls are included: {"a":null} ∩ {"a":null}
	// yields {"a":null}. The nil exclusion sentinel belongs to MergeDifference (which signals
	// exclusion by returning nil); intersection includes by key existence, so whatever
	// deepMergeWithMode returns is stored as-is.
	for key, baseValue := range baseMap {
		if overrideValue, exists := overrideMap[key]; exists {
			result[key] = deepMergeWithMode(baseValue, overrideValue, mode, depth+1, visited)
		}
	}

	return result
}

// mergeObjectsDifference performs difference merge - keys only in base (A - B) PERFORMANCE: Pre-allocates result map with capacity hint
func mergeObjectsDifference(baseMap, overrideMap map[string]any, mode MergeMode, depth int, visited map[uintptr]bool) map[string]any {
	// PERFORMANCE: Pre-allocate with base size hint
	result := make(map[string]any, len(baseMap))

	// Only include keys that exist in base but NOT in override
	for key, baseValue := range baseMap {
		if overrideValue, exists := overrideMap[key]; exists {
			// Key exists in both - need to check if values are different
			// If both are objects, recursively compute difference
			baseNested, baseIsNested := baseValue.(map[string]any)
			overrideNested, overrideIsNested := overrideValue.(map[string]any)

			if baseIsNested && overrideIsNested {
				// Dispatch through mergeObjects, not direct self-recursion, so nested merges get
				// the visited-set cycle guard: a self-referential map under MergeDifference would
				// otherwise overflow the stack. Union/intersection nested merges route
				// through mergeObjects too — same computation, plus the cycle guard every
				// other mode has.
				diff := mergeObjects(baseNested, overrideNested, mode, depth+1, visited)
				// Only include if difference is not empty
				if len(diff) > 0 {
					result[key] = diff
				}
			}

			// If both are arrays, compute array difference
			baseArray, baseIsArray := baseValue.([]any)
			overrideArray, overrideIsArray := overrideValue.([]any)

			if baseIsArray && overrideIsArray {
				// Both are arrays - compute array difference
				diff := mergeArraysDifference(baseArray, overrideArray)
				// Include even if empty (to preserve the key)
				result[key] = diff
			}
			// If values are different types or primitives, the key exists in both so it's not
			// part of the difference - skip it
		} else {
			// Key only in base - include it
			result[key] = baseValue
		}
	}

	return result
}

// slicePtr extracts the pointer from a slice without reflect.ValueOf allocation.
func slicePtr(s []any) uintptr {
	return reflect.ValueOf(s).Pointer()
}

// mergeArrays handles array merging based on mode
func mergeArrays(baseArray, overrideArray []any, mode MergeMode, visited map[uintptr]bool) []any {
	// This array-side cycle bookkeeping is currently DEAD defense —
	// mergeArrays* are flat (deepMergeWithMode recurses only
	// through mergeObjects), so no array is ever re-entered while its entry
	// is live. It stays as forward-looking protection: if array merging ever
	// becomes element-recursive, the map-side cycle detection alone will not
	// cover array loops. (The uintptr-0 nil-header collision is unreachable:
	// a nil-base merge iterates nothing and never descends.)
	basePtr := slicePtr(baseArray)
	overridePtr := slicePtr(overrideArray)

	if visited[basePtr] || visited[overridePtr] {
		return overrideArray
	}

	visited[basePtr] = true
	if basePtr != overridePtr {
		visited[overridePtr] = true
	}
	defer func() {
		delete(visited, basePtr)
		if basePtr != overridePtr {
			delete(visited, overridePtr)
		}
	}()

	switch mode {
	case MergeUnion:
		return mergeArraysUnion(baseArray, overrideArray)
	case MergeIntersection:
		return mergeArraysIntersection(baseArray, overrideArray)
	case MergeDifference:
		return mergeArraysDifference(baseArray, overrideArray)
	}
	return []any{}
}

// arrayMergeContext holds shared state for array merge operations
type arrayMergeContext struct {
	overrideSet map[string]bool
	seen        map[string]bool
	totalLen    int
}

// prepareArrayMergeContext creates a shared context for array merge operations
//
// A shared-merge-encoder variant (one encoder per merge, prefix-in-buffer keys)
// is deliberately not used: the eliminable per-element overhead
// (pool round trip + one string concat, ~30-50ns)
// is noise next to the semantically-required per-element encode,
// and a shared encoder measured +3 allocs/op from pool dynamics.
func prepareArrayMergeContext(baseArray, overrideArray []any) *arrayMergeContext {
	overrideSet := make(map[string]bool, len(overrideArray))
	for _, item := range overrideArray {
		overrideSet[ArrayItemKey(item)] = true
	}
	return &arrayMergeContext{
		overrideSet: overrideSet,
		seen:        make(map[string]bool, min(len(baseArray), len(overrideArray))),
		totalLen:    len(baseArray) + len(overrideArray),
	}
}

// mergeArraysUnion performs union merge - combines all elements with deduplication PERFORMANCE: Pre-allocates result and seen map with capacity hints
func mergeArraysUnion(baseArray, overrideArray []any) []any {
	ctx := prepareArrayMergeContext(baseArray, overrideArray)
	result := make([]any, 0, ctx.totalLen)

	// Add elements from base array
	for _, item := range baseArray {
		key := ArrayItemKey(item)
		if !ctx.seen[key] {
			ctx.seen[key] = true
			result = append(result, item)
		}
	}

	// Add elements from override array
	for _, item := range overrideArray {
		key := ArrayItemKey(item)
		if !ctx.seen[key] {
			ctx.seen[key] = true
			result = append(result, item)
		}
	}

	return result
}

// mergeArraysIntersection performs intersection merge - only elements in both arrays PERFORMANCE: Pre-allocates result and sets with capacity hints
func mergeArraysIntersection(baseArray, overrideArray []any) []any {
	ctx := prepareArrayMergeContext(baseArray, overrideArray)
	result := make([]any, 0, min(len(baseArray), len(overrideArray)))

	for _, item := range baseArray {
		key := ArrayItemKey(item)
		if ctx.overrideSet[key] && !ctx.seen[key] {
			ctx.seen[key] = true
			result = append(result, item)
		}
	}

	return result
}

// mergeArraysDifference performs difference merge - elements only in base (A - B) PERFORMANCE: Pre-allocates result and sets with capacity hints
func mergeArraysDifference(baseArray, overrideArray []any) []any {
	ctx := prepareArrayMergeContext(baseArray, overrideArray)
	result := make([]any, 0, len(baseArray))

	for _, item := range baseArray {
		key := ArrayItemKey(item)
		if !ctx.overrideSet[key] && !ctx.seen[key] {
			ctx.seen[key] = true
			result = append(result, item)
		}
	}

	return result
}

// ArrayItemKey generates a unique key for array item deduplication. PERFORMANCE: Use strconv for integer formatting,
// avoid fmt.Sprintf for common types.
func ArrayItemKey(item any) string {
	switch v := item.(type) {
	case string:
		return "s:" + v
	case float64:
		// JSON numbers are parsed as float64
		return "n:" + FormatNumberForDedup(v)
	case int:
		return "n:" + strconv.Itoa(v)
	case int64:
		return "n:" + strconv.FormatInt(v, 10)
	case bool:
		if v {
			return "b:true"
		}
		return "b:false"
	case nil:
		return "null"
	case map[string]any:
		encoder := GetEncoder()
		defer PutEncoder(encoder)
		if err := encoder.EncodeMap(v); err == nil {
			return "o:" + string(encoder.Bytes())
		}
		// Pointer-identity fallback: %p keeps distinct values distinct for the life of one merge
		// — two DISTINCT unencodable maps must not dedupe to one element (silent loss
		// in mergeArraysUnion). Reachable only via DeepMerge's `any` inputs (func/chan fields),
		// never via pure encoding/json output.
		return fmt.Sprintf("o:%p", v)
	case []any:
		encoder := GetEncoder()
		defer PutEncoder(encoder)
		if err := encoder.EncodeArray(v); err == nil {
			return "a:" + string(encoder.Bytes())
		}
		return fmt.Sprintf("a:%p", v)
	default:
		// Registered raw-number holders (the root package's Number — internal cannot import
		// it, it self-registers via RegisterRawNumberType) dedupe NUMERICALLY like the
		// float64 branch: a union over [1, 1.0] collapses equal values regardless of literal
		// spelling, instead of splitting them into distinct "other:<literal>" text keys.
		if toLiteral, ok := rawNumberTypes.Load(reflect.TypeOf(v)); ok {
			lit := toLiteral.(func(any) string)(v)
			if f, perr := strconv.ParseFloat(lit, 64); perr == nil {
				return "n:" + FormatNumberForDedup(f)
			}
			return "n:" + lit
		}
		return fmt.Sprintf("other:%v", v)
	}
}

// FormatNumberForDedup formats a number for deduplication key generation. Handles edge cases: NaN, Inf,
// and values outside int64 range. PERFORMANCE: Uses strconv instead of fmt.Sprintf for integer path.
func FormatNumberForDedup(f float64) string {
	if !math.IsInf(f, 0) && !math.IsNaN(f) && f >= math.MinInt64 && f <= math.MaxInt64 && f == float64(int64(f)) {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// IndexIgnoreCase finds a pattern in s case-insensitively without allocation.
// This is a shared utility function used by multiple packages for security pattern matching.
// PERFORMANCE: candidate positions are located by strings.IndexByte, whose SIMD scan runs at memmove speed,
// instead of one folded compare per byte. A case-insensitive first byte can only match its own upper/lower ASCII variants,
// so the earliest IndexByte hit of either variant is always at or before the next true candidate; no match can be skipped.
func IndexIgnoreCase(s, pattern string) int {
	plen := len(pattern)
	if plen == 0 {
		return -1
	}
	slen := len(s)
	if plen > slen {
		return -1
	}

	// Pre-compute first character bounds for faster comparison
	firstChar := pattern[0]
	firstCharLower := firstChar | 0x20 // Convert to lowercase in one operation
	isAlpha := firstCharLower >= 'a' && firstCharLower <= 'z'

	// Search window
	maxStart := slen - plen

	for i := 0; i <= maxStart; {
		var next int
		if isAlpha {
			// Earliest occurrence of the lower or upper variant of the first byte.
			lo := strings.IndexByte(s[i:], firstCharLower)
			hi := strings.IndexByte(s[i:], firstCharLower&0x5F)
			switch {
			case lo < 0:
				next = hi
			case hi < 0:
				next = lo
			case lo < hi:
				next = lo
			default:
				next = hi
			}
		} else {
			// Non-letter first byte: exact match only.
			next = strings.IndexByte(s[i:], firstChar)
		}
		if next < 0 {
			return -1
		}
		pos := i + next
		if pos > maxStart {
			return -1
		}
		// First char matches, check rest
		if matchPatternIgnoreCaseFast(s[pos:pos+plen], pattern) {
			return pos
		}
		i = pos + 1
	}
	return -1
}

// matchPatternIgnoreCaseFast checks if s matches pattern case-insensitively PERFORMANCE: Unrolled loop for common pattern lengths
func matchPatternIgnoreCaseFast(s, pattern string) bool {
	n := len(pattern)
	if len(s) != n {
		return false
	}

	// Unroll for small patterns (most common case)
	switch {
	case n >= 8:
		// Process 8 bytes at a time
		for i := 0; i < n-7; i += 8 {
			if !matchBytesIgnoreCase(s[i:i+8], pattern[i:i+8]) {
				return false
			}
		}
		// Handle remaining bytes. Fold BOTH sides: the pattern is caller- supplied
		// (Config.AdditionalDangerousPatterns, global registry) and may contain uppercase letters
		// — folding only the subject would leave every uppercase pattern byte unmatchable,
		// silently skipping such patterns.
		for i := (n / 8) * 8; i < n; i++ {
			if FoldLowerASCII(s[i]) != FoldLowerASCII(pattern[i]) {
				return false
			}
		}
	default:
		// Simple loop for short patterns. Fold both sides — see above.
		for i := 0; i < n; i++ {
			if FoldLowerASCII(s[i]) != FoldLowerASCII(pattern[i]) {
				return false
			}
		}
	}
	return true
}

// FoldLowerASCII lowercases a byte if it is an ASCII letter, and returns it unchanged otherwise.
// OR-ing 0x20 unconditionally is NOT a case fold: it rewrites other bytes ('[' matches '{', '@' matches '`'), producing false matches for non-letter patterns.
func FoldLowerASCII(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c | 0x20
	}
	return c
}

// matchBytesIgnoreCase checks if 8 bytes match case-insensitively.
// Both sides are folded: caller-supplied patterns may contain uppercase letters,
// and folding only the subject would make them unmatchable.
func matchBytesIgnoreCase(s, pattern string) bool {
	// Process each byte
	for i := 0; i < 8; i++ {
		if FoldLowerASCII(s[i]) != FoldLowerASCII(pattern[i]) {
			return false
		}
	}
	return true
}

// IsMatchPatternIgnoreCase is the exported version for use by other packages
func IsMatchPatternIgnoreCase(s, pattern string) bool {
	return matchPatternIgnoreCaseFast(s, pattern)
}

// CleanupNullValues recursively removes null values and empty containers from JSON data.
// When compactArrays is true, null elements are also removed from arrays. Empty STRING values are removed too —
// the IsNilOrEmpty filter treats "" as empty. User-visible via Processor.Delete's CleanupNulls option.
//
// CONTRACT (copy-on-write): subtrees with nothing to clean are returned as-is,
// so the result MAY ALIAS input subtrees (and, for a fully clean input, the input itself).
// Callers must not mutate the result in place. The only production caller (Processor.Delete) freshly parses the tree per operation,
// and immediately re-encodes it, which the aliasing is safe for; any future caller that mutates the result must deep-copy first.
func CleanupNullValues(data any, compactArrays bool) any {
	cleaned, _ := cleanupNullValuesCOW(data, compactArrays, 0)
	return cleaned
}

// cleanupNullValuesMaxDepth bounds the COW walk's recursion (defense-in-depth parity with the package's other data-driven walkers, all capped at 200).
// Production input is bounded by Processor validation (MaxNestingDepthSecurity clamps at 200),
// so the cap can only fire for a future caller handing CleanupNullValues an unvalidated or self-referential tree —
// walking stops there (fail-open: deeper levels stay uncleaned) instead of exhausting the stack.
const cleanupNullValuesMaxDepth = 200

// cleanupNullValuesCOW returns (cleanedData, changed). When nothing needed cleaning,
// cleanedData == data and changed is false — untouched containers are returned as-is instead of being rebuilt.
// Divergence is tracked by the bool,
// never by interface-to-interface comparison (comparing two non-nil interfaces with non-comparable dynamic types panics).
//
// Map copy-on-first-divergence is correct despite randomized map iteration: every entry visited BEFORE the first divergence had cleanedValue == value (else it would have been the divergence),
// so a plain copy of v is exactly right for them, and entries after it are rewritten/deleted in place below.
func cleanupNullValuesCOW(data any, compactArrays bool, depth int) (any, bool) {
	if depth > cleanupNullValuesMaxDepth {
		return data, false
	}
	switch v := data.(type) {
	case map[string]any:
		var result map[string]any // nil until the first divergence
		for key, value := range v {
			cleanedValue, childChanged := cleanupNullValuesCOW(value, compactArrays, depth+1)
			drop := value == nil || cleanedValue == nil || IsNilOrEmpty(cleanedValue)
			if !drop && !childChanged {
				continue
			}
			if result == nil {
				result = make(map[string]any, len(v))
				for k2, v2 := range v {
					result[k2] = v2
				}
			}
			if drop {
				delete(result, key)
			} else {
				result[key] = cleanedValue
			}
		}
		if result == nil {
			return data, false // original interface (no re-box)
		}
		return result, true

	case []any:
		if compactArrays {
			cleanedArr, changed := cleanupArrayCompactCOW(v, compactArrays, depth)
			if !changed {
				// Return the ORIGINAL interface: re-boxing the unboxed slice
				// header costs a 24B heap allocation per unchanged array.
				return data, false
			}
			return cleanedArr, true
		}
		var result []any
		for i, item := range v {
			cleanedItem, childChanged := cleanupNullValuesCOW(item, compactArrays, depth+1)
			// !childChanged alone is the skip condition — the callee returns the input unchanged
			// by construction when it reports no change. Non-compact mode keeps nulls by design,
			// and cleanupNullValuesCOW(nil) reports (nil, false), so kept null slots do not force
			// a copy of this array or its ancestors — the COW contract's aliasing promise holds
			// for "array containing a null".
			if !childChanged {
				continue // slot keeps the original (identical to cleaned)
			}
			if result == nil {
				result = make([]any, len(v))
				copy(result, v)
			}
			result[i] = cleanedItem
		}
		if result == nil {
			// Original interface, per the boxing note above.
			return data, false
		}
		return result, true

	default:
		return data, false
	}
}

// cleanupArrayCompactCOW removes null elements from an array while recursively cleaning nested values.
// On the first divergence it copies the PREFIX as-is (correct by the same argument as the map case: earlier entries were all kept unchanged),
// then continues appending from there. Returns a typed slice so the unchanged case never boxes a fresh interface header —
// the caller returns the original `data` instead (see the boxing note above).
func cleanupArrayCompactCOW(arr []any, compactArrays bool, depth int) ([]any, bool) {
	var result []any
	for i, item := range arr {
		cleanedItem, childChanged := cleanupNullValuesCOW(item, compactArrays, depth+1)
		keep := item != nil && cleanedItem != nil && !IsNilOrEmpty(cleanedItem)
		if keep && !childChanged {
			if result != nil {
				result = append(result, cleanedItem)
			}
			continue
		}
		if result == nil {
			result = make([]any, 0, len(arr))
			result = append(result, arr[:i]...)
		}
		if keep {
			result = append(result, cleanedItem)
		}
	}
	if result == nil {
		return arr, false
	}
	return result, true
}

// ErrInternalPanic marks an error produced by an internal recover net:
// the wrapped panic value can embed arbitrary internal state (document fragments,
// encoder buffers, type graphs),
// so the root package's SafeError redaction renders the class statically.
// internal cannot import the root (import cycle),
// so the root recognizes THIS marker alongside its own errInternalPanic.
var ErrInternalPanic = errors.New("internal panic")

// panicError is internal's classified recover-net error: a historical message text with
// ErrInternalPanic in the unwrap chain — the internal mirror of the root package's
// callbackPanicError (Error() text is unchanged for every converted net).
type panicError struct {
	msg string
}

// Error renders the net's historical message text verbatim.
func (e *panicError) Error() string { return e.msg }

// Unwrap exposes ErrInternalPanic so errors.Is classifies these panics like the root's nets.
func (e *panicError) Unwrap() error { return ErrInternalPanic }

// NewPanicError builds the classified error for the "<label> panicked: <value>" family shape.
func NewPanicError(label string, r any) error {
	return &panicError{msg: fmt.Sprintf("%s panicked: %v", label, r)}
}

// NewClassifiedPanicError builds the classified error for a net whose historical text is not the family shape (MarshalStdSafe)
// — same marker chain, custom message.
func NewClassifiedPanicError(msg string) error {
	return &panicError{msg: msg}
}
