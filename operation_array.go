package json

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/cybergodev/json/internal"
)

// normalizeNegativeIndex converts a negative array index to a positive one.
// Returns an error if the resulting index is out of bounds.
func normalizeNegativeIndex(index, length int) (int, error) {
	if index < 0 {
		index = length + index
	}
	if index < 0 || index >= length {
		return 0, fmt.Errorf("index %d out of range [0, %d)", index, length)
	}
	return index, nil
}

// resolveParentArrayIndex normalizes a segment's raw index against the parent array it will be written back into.
// The three container write-back sites in operation_set.go (append / extend-index / extend-slice) all funnel through this single helper,
// which also carries the RAW index in the error (reporting only the normalized value would read as "pass -5, got -2").
func resolveParentArrayIndex(raw, parentLen int) (int, error) {
	idx, err := normalizeNegativeIndex(raw, parentLen)
	if err != nil {
		return 0, fmt.Errorf("array index %d: %w", raw, err)
	}
	return idx, nil
}

// normalizeNegativeIndexAllowExtend converts a negative array index to a positive one. Unlike normalizeNegativeIndex,
// it allows index >= length (for array extension scenarios). The error carries the RAW index alongside the normalized value —
// a user passing -5 gets an error about -5, not just the converted "-2".
func normalizeNegativeIndexAllowExtend(index, length int) (int, error) {
	raw := index
	if index < 0 {
		index = length + index
	}
	if index < 0 {
		return 0, fmt.Errorf("array index %d (normalized %d) out of range for length %d", raw, index, length)
	}
	return index, nil
}

func (p *Processor) parseArrayIndex(indexStr string) int {
	if idx, ok := internal.ParseArrayIndex(indexStr); ok {
		return idx
	}
	return -1
}

func (p *Processor) isArrayIndex(segment string) bool {
	// Remove brackets if present
	if strings.HasPrefix(segment, "[") && strings.HasSuffix(segment, "]") {
		segment = segment[1 : len(segment)-1]
	}

	// Parse via ParseArrayIndex, not strconv.Atoi — Atoi accepts "+5", but a "+N" segment
	// is a property key everywhere (RFC 6901 indices are digits without sign), so treating it
	// as an index here would build an array container that the following navigation
	// step then rejects. IsCanonicalIndexToken extends the same rule to leading zeros:
	// "01" is the object key "01", so a created intermediate container for it is a map.
	_, ok := internal.ParseArrayIndex(segment)
	return ok && internal.IsCanonicalIndexToken(segment)
}

// navigateToArrayIndexWithNegative resolves one array-index segment during path traversal.
// It rejects mid-path extension unconditionally (no parent write-back exists in a navigation helper).
func (p *Processor) navigateToArrayIndexWithNegative(current any, index int) (any, error) {
	switch v := current.(type) {
	case []any:
		idx, err := normalizeNegativeIndexAllowExtend(index, len(v))
		if err != nil {
			return nil, err
		}

		if idx >= len(v) {
			// Mid-path index
			// extension has no parent write-back in this navigation helper;
			// fail explicitly, mirroring the JSON-Pointer navigation path.
			return nil, fmt.Errorf("array index %d out of bounds (length %d): mid-path extension is not supported; append with [+] instead", idx, len(v))
		}
		return v[idx], nil
	case map[string]any:
		// Digit-string key fallback (round-trip parity with Get's engine fallback): a map
		// holding the numeric-string key is navigated INTO it, so "a[0].b" reaches
		// {"a":{"0":{"b":1}}} the same way Get("a[0].b") does. Missing key keeps the
		// distributed-navigation error below.
		if child, exists := v[internal.IntToStringFast(index)]; exists {
			return child, nil
		}
		return nil, fmt.Errorf("cannot access array index %d on type %T", index, current)
	default:
		return nil, fmt.Errorf("cannot access array index %d on type %T", index, current)
	}
}

func (p *Processor) assignValueToSlice(arr []any, start, end, step int, value any, budget *int64) error {
	if start < 0 || end > len(arr) || start >= end {
		return fmt.Errorf("invalid slice range: [%d:%d] for array length %d", start, end, len(arr))
	}

	if step <= 0 {
		return fmt.Errorf("step must be positive: %d", step)
	}

	// SECURITY: clamp before `i += step` — a near-MaxInt step wraps past MinInt and indexes
	// the array out of range. A step >= the range width writes only position start, so the clamp
	// is semantically identical. getSliceParameters applies the same clamp for the
	// auto-extension path; this repeat is defensive and idempotent.
	if step > end-start {
		step = end - start
	}

	// Assign value to each position in the slice. Slot independence: the first written
	// slot stores the caller's value by reference, every later slot a budget-charged deep
	// copy (fanOutSlot) — a slice fill is a fan-out like the wildcard terminal. Copy
	// failure fails fast (budget exhausted; every remaining slot repeats the error).
	slotIdx := 0
	for i := start; i < end; i += step {
		slot, serr := fanOutSlot(slotIdx, value, budget)
		if serr != nil {
			return serr
		}
		slotIdx++
		arr[i] = slot
	}

	return nil
}

func (p *Processor) cleanupNullValuesWithReconstruction(data any, compactArrays bool) any {
	return internal.CleanupNullValues(data, compactArrays)
}

// containsDeletedMarker reports whether the tree holds any deletedMarker, via an allocation-free,
// depth-capped walk. It gates cleanupDeletedMarkers (which rebuilds every container it visits),
// so marker cleanup costs one read-only pass and zero allocations when no array element was deleted.
func containsDeletedMarker(data any) bool {
	return containsDeletedMarkerDepth(data, 0)
}

func containsDeletedMarkerDepth(data any, depth int) bool {
	if depth > deepCopyMaxDepth {
		return false
	}
	switch v := data.(type) {
	case []any:
		for _, item := range v {
			if isDeletedMarker(item) || containsDeletedMarkerDepth(item, depth+1) {
				return true
			}
		}
	case map[string]any:
		for _, value := range v {
			if isDeletedMarker(value) || containsDeletedMarkerDepth(value, depth+1) {
				return true
			}
		}
	}
	return false
}

// cleanupDeletedMarkers rebuilds the tree without deletedMarker placeholders.
// DEPTH-BOUND like its probe sibling containsDeletedMarkerDepth (deepCopyMaxDepth): beyond the cap the subtree is returned unchanged —
// the probe reports "no markers" there too,
// so both walks share the same bound and the documented caveat (a >200-level planted tree keeps its markers) applies to both.
func (p *Processor) cleanupDeletedMarkers(data any) any {
	return p.cleanupDeletedMarkersDepth(data, 0)
}

func (p *Processor) cleanupDeletedMarkersDepth(data any, depth int) any {
	if depth > deepCopyMaxDepth {
		return data // matches containsDeletedMarkerDepth's bound
	}
	switch v := data.(type) {
	case []any:
		// PERFORMANCE: Count non-deleted elements for precise pre-allocation
		n := 0
		for _, item := range v {
			if !isDeletedMarker(item) {
				n++
			}
		}
		result := make([]any, 0, n)
		for _, item := range v {
			if !isDeletedMarker(item) {
				result = append(result, p.cleanupDeletedMarkersDepth(item, depth+1))
			}
		}
		return result

	case map[string]any:
		result := make(map[string]any, len(v))
		for key, value := range v {
			if !isDeletedMarker(value) {
				result[key] = p.cleanupDeletedMarkersDepth(value, depth+1)
			}
		}
		return result

	default:
		return data
	}
}

// handleStructAccess resolves fieldName on a struct (direct, then case-insensitive) and reports whether the FIELD exists —
// decoupled from the field's VALUE so a nil-valued field (nil pointer/slice/interface) reads as exists-with-null instead of "not found".
// The old nil-means-missing conflation made CreatePaths-style navigation silently REPLACE an existing nil field with a new container.
func (p *Processor) handleStructAccess(data any, fieldName string) (any, bool) {
	if data == nil {
		return nil, false
	}

	v := reflect.ValueOf(data)
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil, false
		}
		v = v.Elem()
	}

	if v.Kind() != reflect.Struct {
		return nil, false
	}

	// Try direct field access first. SAFETY: v.FieldByName PANICS ("indirection through nil
	// pointer to embedded struct") when its resolved index path crosses a nil *embedded*
	// pointer — type Outer struct{ *Inner }; Outer{} + an Inner field name. The equivalent
	// below resolves the path on the TYPE (no panic possible), then walks it by hand
	// (fieldByIndexSafe), so a nil crossing degrades to plain not-found while every
	// reachable field — including promotions through NON-nil pointer chains, which a
	// has-nil-anywhere guard would wrongly suppress — resolves exactly as FieldByName does.
	// The production caller hands in map[string]any (struct branch unreachable today), but
	// SetFromParsed accepts arbitrary Go values, so the branch is reachable in principle.
	t := v.Type()
	if sf, found := t.FieldByName(fieldName); found {
		if field, ok := fieldByIndexSafe(v, sf.Index); ok && field.CanInterface() {
			return field.Interface(), true
		}
	}

	// Try case-insensitive field access
	for i := 0; i < v.NumField(); i++ {
		structField := t.Field(i)
		if strings.EqualFold(structField.Name, fieldName) {
			field := v.Field(i)
			if field.CanInterface() {
				return field.Interface(), true
			}
		}
	}

	return nil, false
}

func (p *Processor) isComplexPath(path string) bool {
	return internal.IsComplexPath(path)
}

// fieldByIndexSafe is reflect.Value.FieldByIndex minus the panic: nil-pointer steps on the
// resolved index path report not-found instead of "indirection through nil pointer to
// embedded struct". The walk mirrors FieldByIndex exactly — deref pointer steps before
// indexing the next level.
func fieldByIndexSafe(v reflect.Value, index []int) (reflect.Value, bool) {
	for i, x := range index {
		if i > 0 && v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return reflect.Value{}, false
			}
			v = v.Elem()
		}
		v = v.Field(x)
	}
	return v, true
}
