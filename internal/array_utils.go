package internal

import (
	"math"
)

// NormalizeIndex converts a negative index to a positive one using Python-style wrapping.
// Returns the normalized index, which may be negative if the negative index exceeds the length.
// Callers MUST validate the result is within [0, length) before using it as an array index.
func NormalizeIndex(index, length int) int {
	if index < 0 {
		return length + index
	}
	return index
}

// ParseArrayIndex parses a string as an array index integer. Returns the index and true if valid, or 0 and false otherwise.
func ParseArrayIndex(property string) (int, bool) {
	return ParseIntFast(property)
}

// SliceSegmentPtrs extracts the [start:end:step] pointer triple from a parsed slice
// segment: a pointer is set only when the segment explicitly carries the field, and each
// value gets its own copy (Index stores START for slices — the raw form; the PerformArraySlice
// family normalizes negatives). The pure-field extraction sites (compiled applySlice,
// ParseSliceComponents) previously hand-copied this pattern. STEP-0 AND DEFAULT POLICIES
// STAY AT THE CALL SITES: compiled paths reject step 0 outright, recursive.go's
// sliceSegmentIndices normalizes 0→1 with a default of 1, and its buildSlicePtrs passes 0
// through — those two bind caller-RESOLVED baselines, not segment fields, so they
// deliberately do not route through here.
func SliceSegmentPtrs(segment PathSegment) (start, end, step *int) {
	if segment.HasStart() {
		v := segment.Index // Index stores start for slices
		start = &v
	}
	if segment.HasEnd() {
		v := segment.End
		end = &v
	}
	if segment.HasStep() {
		v := segment.Step
		step = &v
	}
	return start, end, step
}

// ParseSliceComponents parses a slice expression like "1:5:2" into start, end, step pointers.
// Missing components are returned as nil.
//
// This delegates to parseSliceAccess — the single parser for the [start:end:step] syntax.
// Error wording comes from the shared parser.
func ParseSliceComponents(slicePart string) (start, end, step *int, err error) {
	seg, err := parseSliceAccess(slicePart)
	if err != nil {
		return nil, nil, nil, err
	}
	start, end, step = SliceSegmentPtrs(seg)
	return start, end, step, nil
}

// PerformArraySlice performs Python-style array slicing with optimized capacity calculation
func PerformArraySlice(arr []any, start, end, step *int) []any {
	length := len(arr)

	// Fast path: unit step (step == nil or *step == 1). This is the common case (e.g. [0:50],
	// [:10], [5:]) and avoids allocating a temporary []int index slice — a contiguous subslice
	// is copied directly via copy (memmove). Behavior is identical to the general path for unit
	// step; verified against PerformArraySliceIndices (same normalization, same
	// non-nil empty result).
	if step == nil || *step == 1 {
		startIdx, endIdx := 0, length
		if start != nil {
			startIdx = *start
			if startIdx < 0 {
				startIdx += length
			}
		}
		if end != nil {
			endIdx = *end
			if endIdx < 0 {
				endIdx += length
			}
		}
		if startIdx < 0 {
			startIdx = 0
		}
		if endIdx > length {
			endIdx = length
		}
		// Non-nil empty slice (not nil) for empty results so that a zero-element
		// slice serializes to JSON `[]` rather than `null`. Distinguishes "slice
		// matched nothing" from "path not found" — mirrors the general path.
		if startIdx >= endIdx {
			return make([]any, 0)
		}
		result := make([]any, endIdx-startIdx)
		copy(result, arr[startIdx:endIdx])
		return result
	}

	// General path: non-unit step (e.g. [0:10:2], [::-1]) must walk indices to honor
	// stride and direction.
	indices := PerformArraySliceIndices(length, start, end, step)
	// Return a non-nil empty slice (not nil) for empty results so that a zero-element slice
	// serializes to JSON `[]` (matching Python and the forward dot-notation path) rather
	// than `null` . Distinguishes "slice matched nothing" from "path not found".
	result := make([]any, 0, len(indices))
	for _, i := range indices {
		result = append(result, arr[i])
	}
	return result
}

// PerformArraySliceIndices returns the ordered list of indices that PerformArraySlice would visit,
// honoring both positive and negative step (Python-style reverse slicing, e.g. [::-1]).
//
// It exists so that opSet/opDelete can apply a value to — or mark for deletion —
// every element a slice touches without hand-rolling a step-direction-dependent loop. A naive `for i := start;
// i < end; i += step` panics on negative step — i decrements below 0 and indexes container[-1];
// routing through this helper keeps reverse slices safe.
//
// All returned indices are guaranteed to be within [0, length).
func PerformArraySliceIndices(length int, start, end, step *int) []int {
	if length == 0 {
		return nil
	}

	startIdx, endIdx, stepVal := 0, length, 1

	if step != nil {
		stepVal = *step
		if stepVal == 0 {
			return nil
		}
	}

	if stepVal < 0 {
		if start == nil {
			startIdx = length - 1
		}
		if end == nil {
			endIdx = -1
		}
	}

	if start != nil {
		startIdx = *start
		if startIdx < 0 {
			startIdx += length
		}
	}

	if end != nil {
		endIdx = *end
		if endIdx < 0 {
			endIdx += length
		}
	}

	if stepVal > 0 {
		if startIdx < 0 {
			startIdx = 0
		}
		if endIdx > length {
			endIdx = length
		}
		if startIdx >= endIdx {
			return nil
		}

		rangeSize := endIdx - startIdx
		// SECURITY: clamp an oversized step before `i += stepVal` — a near-MaxInt step wraps past
		// MinInt on the first addition and the loop then yields out-of-range indices that panic
		// consumers. A step >= rangeSize visits only startIdx, so clamping to rangeSize
		// is semantically identical; the parse-time clamp in parseSliceAccess is the first line
		// of defense, this is the second.
		if stepVal > rangeSize {
			stepVal = rangeSize
		}
		capacity := calculateSliceCapacity(rangeSize, stepVal)

		result := make([]int, 0, capacity)
		for i := startIdx; i < endIdx; i += stepVal {
			result = append(result, i)
		}
		return result
	}

	// Negative step
	if startIdx >= length {
		startIdx = length - 1
	}
	if startIdx < 0 {
		// A start that wraps to before the array (e.g. [-10::-1] on length 5)
		// yields nothing under Python semantics — not index 0. Clamping to 0
		// would instead return [arr[0]], diverging from Python.
		return nil
	}
	if endIdx < -1 {
		// An end that wraps past the array start (e.g. [4:-10:-1] on length 5 resolves to -5)
		// means "stop at the beginning" — the same clamp applySlice (compiled_path.go) applies.
		// Without it the loop below runs past 0 and callers index with negative values (panic).
		endIdx = -1
	}

	rangeSize := startIdx - endIdx
	capacity := calculateSliceCapacity(rangeSize, -stepVal)

	result := make([]int, 0, capacity)
	for i := startIdx; i > endIdx; i += stepVal {
		result = append(result, i)
	}
	return result
}

func calculateSliceCapacity(rangeSize, step int) int {
	if rangeSize <= 0 || step <= 0 {
		return 0
	}
	if rangeSize > math.MaxInt32 {
		return 0
	}
	return (rangeSize-1)/step + 1
}
