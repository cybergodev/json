package json

import (
	"fmt"
	"reflect"
	"strconv"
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

// resolveParentArrayIndex normalizes a segment's raw index against the parent
// array it will be written back into. AD-002 P2: the three container
// write-back sites in operation_set.go (append / extend-index / extend-slice)
// previously each judged bounds with the raw segment index while the
// navigation side normalized negatives — the CR4 defect class. Every
// write-back now funnels through this single helper, which also carries the
// RAW index in the error (the normalized value alone read as "传 -5 报 -2").
func resolveParentArrayIndex(raw, parentLen int) (int, error) {
	idx, err := normalizeNegativeIndex(raw, parentLen)
	if err != nil {
		return 0, fmt.Errorf("array index %d: %w", raw, err)
	}
	return idx, nil
}

// normalizeNegativeIndexAllowExtend converts a negative array index to a positive one.
// Unlike normalizeNegativeIndex, it allows index >= length (for array extension scenarios).
// AD-002 P3: the error carries the RAW index alongside the normalized value —
// the previous message showed only the converted number, so a user passing
// -5 read an error about "-2".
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

func (p *Processor) handleArrayAccess(data any, segment internal.PathSegment) propertyAccessResult {
	var arrayData = data
	if segment.Key != "" {
		propResult := p.handlePropertyAccess(data, segment.Key)
		if !propResult.exists {
			return propertyAccessResult{value: nil, exists: false}
		}
		arrayData = propResult.value
	}

	if arr, ok := arrayData.([]any); ok {
		index, err := normalizeNegativeIndex(segment.Index, len(arr))
		if err != nil {
			return propertyAccessResult{value: nil, exists: false}
		}
		return propertyAccessResult{value: arr[index], exists: true}
	}

	return propertyAccessResult{value: nil, exists: false}
}

func (p *Processor) parseArrayIndex(indexStr string) int {
	if idx, ok := internal.ParseArrayIndex(indexStr); ok {
		return idx
	}
	return -1
}

func (p *Processor) handleArraySlice(data any, segment internal.PathSegment) propertyAccessResult {
	arr, ok := data.([]any)
	if !ok {
		return propertyAccessResult{value: nil, exists: false}
	}

	// Extract slice parameters from segment
	var start, end, step *int
	var startVal, endVal, stepVal int

	if segment.HasStart() {
		startVal = segment.Index // Index stores start for slices
		start = &startVal
	}
	if segment.HasEnd() {
		endVal = segment.End
		end = &endVal
	}
	if segment.HasStep() {
		stepVal = segment.Step
		step = &stepVal
	}

	// Use unified implementation from internal package
	result := internal.PerformArraySlice(arr, start, end, step)
	return propertyAccessResult{value: result, exists: true}
}

func (p *Processor) isArrayIndex(segment string) bool {
	// Remove brackets if present
	if strings.HasPrefix(segment, "[") && strings.HasSuffix(segment, "]") {
		segment = segment[1 : len(segment)-1]
	}

	// Check if it's a valid integer
	_, err := strconv.Atoi(segment)
	return err == nil
}

// navigateToArrayIndexWithNegative resolves one array-index segment during
// path traversal. R6: the former createPaths parameter was vestigial — every
// caller reached the M9 branch, which rejects mid-path extension
// unconditionally (no parent write-back exists in a navigation helper).
func (p *Processor) navigateToArrayIndexWithNegative(current any, index int) (any, error) {
	switch v := current.(type) {
	case []any:
		idx, err := normalizeNegativeIndexAllowExtend(index, len(v))
		if err != nil {
			return nil, err
		}

		if idx >= len(v) {
			// AD-002 M9: the old branch returned (nil, nil) labeled "extend
			// array by one element" without extending anything — callers then
			// failed on <nil> with a misleading type error. Mid-path index
			// extension has no parent write-back in this navigation helper;
			// fail explicitly, mirroring the JSON-Pointer navigation path.
			return nil, fmt.Errorf("array index %d out of bounds (length %d): mid-path extension is not supported; append with [+] instead", idx, len(v))
		}
		return v[idx], nil
	default:
		return nil, fmt.Errorf("cannot access array index %d on type %T", index, current)
	}
}

func (p *Processor) assignValueToSlice(arr []any, start, end, step int, value any) error {
	if start < 0 || end > len(arr) || start >= end {
		return fmt.Errorf("invalid slice range: [%d:%d] for array length %d", start, end, len(arr))
	}

	if step <= 0 {
		return fmt.Errorf("step must be positive: %d", step)
	}

	// SECURITY: clamp before `i += step` — a near-MaxInt step wraps past
	// MinInt and indexes the array out of range (AD-002 C4). A step >= the
	// range width writes only position start, so the clamp is semantically
	// identical.
	if step > end-start {
		step = end - start
	}

	// Assign value to each position in the slice
	for i := start; i < end; i += step {
		arr[i] = value
	}

	return nil
}

func (p *Processor) cleanupNullValuesWithReconstruction(data any, compactArrays bool) any {
	return internal.CleanupNullValues(data, compactArrays)
}

// containsDeletedMarker reports whether the tree holds any deletedMarker,
// via an allocation-free, depth-capped walk. It gates cleanupDeletedMarkers
// (which rebuilds every container it visits), so marker cleanup costs one
// read-only pass and zero allocations when no array element was deleted.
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
			if item == deletedMarker || containsDeletedMarkerDepth(item, depth+1) {
				return true
			}
		}
	case map[string]any:
		for _, value := range v {
			if value == deletedMarker || containsDeletedMarkerDepth(value, depth+1) {
				return true
			}
		}
	}
	return false
}

func (p *Processor) cleanupDeletedMarkers(data any) any {
	switch v := data.(type) {
	case []any:
		// PERFORMANCE: Count non-deleted elements for precise pre-allocation
		n := 0
		for _, item := range v {
			if item != deletedMarker {
				n++
			}
		}
		result := make([]any, 0, n)
		for _, item := range v {
			if item != deletedMarker {
				result = append(result, p.cleanupDeletedMarkers(item))
			}
		}
		return result

	case map[string]any:
		result := make(map[string]any, len(v))
		for key, value := range v {
			if value != deletedMarker {
				result[key] = p.cleanupDeletedMarkers(value)
			}
		}
		return result

	default:
		return data
	}
}

func (p *Processor) handleExtraction(data any, segment internal.PathSegment) (any, error) {
	field := segment.Key
	if field == "" {
		return nil, fmt.Errorf("invalid extraction syntax: %s", segment.String())
	}

	// Check for multi-field extraction (comma-separated fields)
	if strings.Contains(field, ",") {
		return p.handleMultiFieldExtraction(data, field, segment.IsFlatExtract())
	}

	// Handle array extraction with pre-allocated results slice and flattening
	if arr, ok := data.([]any); ok {
		results := make([]any, 0, len(arr)) // Pre-allocate with array length

		for _, item := range arr {
			// Use the existing handlePropertyAccessValue function for consistent field extraction
			if value := p.handlePropertyAccessValue(item, field); value != nil {
				if segment.IsFlatExtract() {
					// For flat extraction, always flatten arrays recursively
					p.flattenValue(value, &results)
				} else {
					// For regular extraction, add the field value directly
					results = append(results, value)
				}
			}
		}
		return results, nil
	}

	// Handle single object extraction
	if obj, ok := data.(map[string]any); ok {
		if value := p.handlePropertyAccessValue(obj, field); value != nil {
			return value, nil
		}
	}

	// For non-extractable types (strings, numbers, etc.), return nil without error
	// This matches the expected behavior in tests
	return nil, nil
}

// handleMultiFieldExtraction handles extraction of multiple fields from an object or array
// Returns a new object (or array of objects) containing only the specified fields
func (p *Processor) handleMultiFieldExtraction(data any, fieldsStr string, isFlat bool) (any, error) {
	fields := strings.Split(fieldsStr, ",")

	// Handle array extraction
	if arr, ok := data.([]any); ok {
		results := make([]any, 0, len(arr))
		for _, item := range arr {
			extracted := p.extractFieldsFromObject(item, fields)
			if extracted != nil {
				if isFlat {
					// For flat extraction, flatten nested arrays
					p.flattenValue(extracted, &results)
				} else {
					results = append(results, extracted)
				}
			}
		}
		return results, nil
	}

	// Handle single object extraction
	return p.extractFieldsFromObject(data, fields), nil
}

// extractFieldsFromObject extracts specified fields from a single object
// Returns a new map containing only the specified fields that exist in the source
func (p *Processor) extractFieldsFromObject(data any, fields []string) map[string]any {
	obj, ok := data.(map[string]any)
	if !ok {
		return nil
	}

	result := make(map[string]any, len(fields))
	for _, field := range fields {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		if value, exists := obj[field]; exists {
			result[field] = value
		}
	}

	if len(result) == 0 {
		return nil
	}
	return result
}

func (p *Processor) flattenValue(value any, results *[]any) {
	if arr, ok := value.([]any); ok {
		// If it's an array, recursively flatten each element
		for _, item := range arr {
			p.flattenValue(item, results)
		}
	} else {
		// If it's not an array, add it directly to results
		*results = append(*results, value)
	}
}

func (p *Processor) handleStructAccess(data any, fieldName string) any {
	if data == nil {
		return nil
	}

	v := reflect.ValueOf(data)
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil
		}
		v = v.Elem()
	}

	if v.Kind() != reflect.Struct {
		return nil
	}

	// Try direct field access first
	field := v.FieldByName(fieldName)
	if field.IsValid() && field.CanInterface() {
		return field.Interface()
	}

	// Try case-insensitive field access
	t := v.Type()
	for i := 0; i < v.NumField(); i++ {
		structField := t.Field(i)
		if strings.EqualFold(structField.Name, fieldName) {
			field := v.Field(i)
			if field.CanInterface() {
				return field.Interface()
			}
		}
	}

	return nil
}

func (p *Processor) isComplexPath(path string) bool {
	return internal.IsComplexPath(path)
}
