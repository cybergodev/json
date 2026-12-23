package json

import (
	"errors"
	"fmt"
	"strings"

	"github.com/cybergodev/json/internal"
)

// pathSegmentProvider is the minimal interface RecursiveProcessor needs.
// This interface breaks the circular dependency between Processor and RecursiveProcessor.
type pathSegmentProvider interface {
	getCachedPathSegments(path string) ([]internal.PathSegment, error)
}

// recursiveProcessor implements true recursive processing for all ops
type recursiveProcessor struct {
	provider pathSegmentProvider
}

// newRecursiveProcessor creates a new unified recursive processor.
// The provider must implement pathSegmentProvider interface.
// Note: *Processor implicitly implements this interface.
func newRecursiveProcessor(provider pathSegmentProvider) *recursiveProcessor {
	return &recursiveProcessor{
		provider: provider,
	}
}

// processRecursively performs recursive processing for any op
func (urp *recursiveProcessor) processRecursively(data any, path string, op operation, value any) (any, error) {
	return urp.processRecursivelyWithOptions(data, path, op, value, false)
}

// processRecursivelyWithOptions performs recursive processing with path creation options
func (urp *recursiveProcessor) processRecursivelyWithOptions(data any, path string, op operation, value any, createPaths bool) (any, error) {
	// Parse path into segments using cached parsing
	segments, err := urp.provider.getCachedPathSegments(path)
	if err != nil {
		return nil, fmt.Errorf("failed to parse path '%s': %w", path, err)
	}

	if len(segments) == 0 {
		switch op {
		case opGet:
			return data, nil
		case opSet:
			// An empty path replaces the whole document with value. Processor.Set handles root
			// replacement before reaching this engine; kept consistent here for direct callers
			// of the recursive engine.
			return value, nil
		case opDelete:
			return nil, fmt.Errorf("cannot delete root value")
		}
	}

	// Start recursive processing from root. budget caps the TOTAL elements this operation may
	// allocate across all create-path branches: the per-call maxArrayExtension check at each make
	// bounds one allocation, but a distributed path ( `items[*].x[999999]` ) repeats it
	// per element — without an aggregate cap a small document drives terabytes of allocation.
	// The budget is shared by pointer down the whole recursion; the recursiveProcessor stays
	// stateless so concurrent operations each carry their own.
	budget := int64(maxArrayExtension)

	// Detect the flat-extract-with-post-ops shape BEFORE the main traversal. In that shape
	// the full traversal's result is discarded and the two-phase flow re-runs phase 1
	// from the root, so running the main traversal first would only burn shared create-path
	// budget on work that is thrown away (skipping it preserves the intended total cap).
	// The merged scan costs one O(segments) pass, Get only.
	if op == opGet {
		flatSegmentIndex := -1
		for i, segment := range segments {
			if segment.Type == internal.ExtractSegment && segment.IsFlatExtract() {
				flatSegmentIndex = i // keep scanning: the LAST flat segment wins
			}
		}
		if flatSegmentIndex >= 0 && flatSegmentIndex+1 < len(segments) {
			return urp.runFlatExtractTwoPhase(data, segments, flatSegmentIndex, value, createPaths, &budget)
		}
		// All other shapes keep the single traversal: flat without post ops
		// is handled during normal processing (its result is the traversal's
		// own), and non-flat extracts need no special handling at this level.
	}

	result, err := urp.processRecursivelyAtSegmentsWithOptions(data, segments, 0, op, value, createPaths, &budget)
	if err != nil {
		return nil, err
	}
	return result, nil
}

// processRecursivelyAtSegmentsWithOptionsBudget is processRecursivelyWithOptions with a
// CALLER-SUPPLIED create-path budget: the SetMultiple loop passes one shared budget across all
// updates so a batch of per-site-legal extensions (each ≤ maxArrayExtension) cannot multiply
// into a gigabyte-scale allocation before the output-size gate fires. A nil budget means
// "charge nothing" (the per-site maxArrayExtension caps still apply) — the single-Set default.
func (urp *recursiveProcessor) processRecursivelyAtSegmentsWithOptionsBudget(data any, path string, op operation, value any, createPaths bool, budget *int64) (any, error) {
	segments, err := urp.provider.getCachedPathSegments(path)
	if err != nil {
		return nil, fmt.Errorf("failed to parse path '%s': %w", path, err)
	}
	if len(segments) == 0 {
		switch op {
		case opSet:
			// An empty path replaces the whole document with value (see
			// processRecursivelyWithOptions; Set callers reject the root earlier).
			return value, nil
		}
	}
	return urp.processRecursivelyAtSegmentsWithOptions(data, segments, 0, op, value, createPaths, budget)
}

// runFlatExtractTwoPhase executes the two-phase flow for Get paths whose last flat extract
// is followed by more segments: phase 1 processes up to and including the flat segment,
// the collected results are flattened, and phase 2 applies the remaining segments
// to the flattened input.
func (urp *recursiveProcessor) runFlatExtractTwoPhase(data any, segments []internal.PathSegment, flatSegmentIndex int, value any, createPaths bool, budget *int64) (any, error) {
	// Phase 1: process up to and including the flat segment.
	preFlatSegments := segments[:flatSegmentIndex+1]
	preFlatResult, err := urp.processRecursivelyAtSegmentsWithOptions(data, preFlatSegments, 0, opGet, value, createPaths, budget)
	if err != nil {
		return nil, err
	}

	// Phase 2 prep: flatten the pre-flat results.
	var flattened []any
	if resultArray, ok := preFlatResult.([]any); ok {
		urp.deepFlattenResults(resultArray, &flattened, 0)
	} else {
		flattened = []any{preFlatResult}
	}

	// Phase 2: process remaining segments on the flattened result.
	postFlatSegments := segments[flatSegmentIndex+1:]
	if len(postFlatSegments) > 0 {
		return urp.processRecursivelyAtSegmentsWithOptions(flattened, postFlatSegments, 0, opGet, value, createPaths, budget)
	}
	return flattened, nil
}

// processRecursivelyAtSegmentsWithOptions recursively processes path segments with path creation
// options budget is the operation-wide create-path allocation budget in elements, shared
// by pointer across the whole recursion (see processRecursivelyWithOptions).
func (urp *recursiveProcessor) processRecursivelyAtSegmentsWithOptions(data any, segments []internal.PathSegment, segmentIndex int, op operation, value any, createPaths bool, budget *int64) (any, error) {
	// Base case: no more segments to process
	if segmentIndex >= len(segments) {
		switch op {
		case opGet:
			return data, nil
		case opSet:
			return nil, fmt.Errorf("cannot set value: no target segment")
		case opDelete:
			return nil, fmt.Errorf("cannot delete value: no target segment")
		}
	}

	// Check for extract-then-slice pattern
	if segmentIndex < len(segments)-1 {
		currentSegment := segments[segmentIndex]
		nextSegment := segments[segmentIndex+1]

		// Special handling for {extract}[slice] pattern
		if currentSegment.Type == internal.ExtractSegment && nextSegment.Type == internal.ArraySliceSegment {
			return urp.handleExtractThenSlice(data, currentSegment, nextSegment, segments, segmentIndex, op, value, budget)
		}
	}

	currentSegment := segments[segmentIndex]
	isLastSegment := segmentIndex == len(segments)-1

	switch currentSegment.Type {
	case internal.PropertySegment:
		return urp.handlePropertySegmentUnified(data, currentSegment, segments, segmentIndex, isLastSegment, op, value, createPaths, budget, 0)

	case internal.ArrayIndexSegment:
		return urp.handleArrayIndexSegmentUnified(data, currentSegment, segments, segmentIndex, isLastSegment, op, value, createPaths, budget, 0)

	case internal.ArraySliceSegment:
		return urp.handleArraySliceSegmentUnified(data, currentSegment, segments, segmentIndex, isLastSegment, op, value, createPaths, budget, 0)

	case internal.ExtractSegment:
		return urp.handleExtractSegmentUnified(data, currentSegment, segments, segmentIndex, isLastSegment, op, value, createPaths, budget)

	case internal.WildcardSegment:
		return urp.handleWildcardSegmentUnified(data, currentSegment, segments, segmentIndex, isLastSegment, op, value, createPaths, budget)

	default:
		// The raw %v error would surface the internal enum name ("unsupported
		// segment type: append") for the one reachable case — [+], which only
		// Set supports (README lists it under general path syntax).
		if currentSegment.Type == internal.AppendSegment && op != opSet {
			return nil, fmt.Errorf("append segment ([+]) is only supported by Set; Get/Delete cannot address an append marker")
		}
		return nil, fmt.Errorf("unsupported segment type: %v", currentSegment.Type)
	}
}

// maxDistributionDepth caps the same-segment distribution recursion: a container distributing
// ONE path segment across its children (map values / array elements) recurses per child with an
// unchanged segmentIndex, so segment-driven path-depth bounds cannot cap it. JSON documents are
// bounded by the security nesting caps, so legitimate data stays far below this limit; the cap
// turns a planted reference cycle (SetFromParsed accepts arbitrary Go values) into an error
// instead of a fatal, unrecoverable stack overflow.
const maxDistributionDepth = 200

// handleArrayIndexSegmentUnified handles array index access segments for all ops.
// distDepth counts same-segment distribution hops (see maxDistributionDepth).
func (urp *recursiveProcessor) handleArrayIndexSegmentUnified(data any, segment internal.PathSegment, segments []internal.PathSegment, segmentIndex int, isLastSegment bool, op operation, value any, createPaths bool, budget *int64, distDepth int) (any, error) {
	if distDepth > maxDistributionDepth {
		return nil, fmt.Errorf("distributed segment recursion exceeds maximum depth %d (possible reference cycle in input data): %w", maxDistributionDepth, ErrDepthLimit)
	}
	switch container := data.(type) {
	case []any:
		// Determine if this should be a distributed op based on actual data structure
		// A distributed op is needed when we have nested arrays that need individual processing
		shouldUseDistributed := urp.shouldUseDistributedArrayOp(container)

		if shouldUseDistributed {
			// For distributed ops, apply the index to each element in the container
			// PERFORMANCE: Pre-allocate slices with capacity hints
			results := make([]any, 0, len(container))
			var errs []error

			for _, item := range container {
				// Find the actual target array for distributed op
				targetArray := urp.findTargetArrayForDistributedOp(item, 0)
				if targetArray != nil {
					// Apply index op to this array
					index := internal.NormalizeIndex(segment.Index, len(targetArray))
					if index < 0 || index >= len(targetArray) {
						if op == opGet {
							continue // Skip out of bounds items
						}
						errs = append(errs, fmt.Errorf("array index %d out of bounds (length %d)", segment.Index, len(targetArray)))
						continue
					}

					if isLastSegment {
						switch op {
						case opGet:
							result := targetArray[index]
							results = append(results, result)
						case opSet:
							targetArray[index] = value
						case opDelete:
							targetArray[index] = deletedMarker
						}
					} else {
						// Recursively process next segment
						result, err := urp.processRecursivelyAtSegmentsWithOptions(targetArray[index], segments, segmentIndex+1, op, value, createPaths, budget)
						if err != nil {
							errs = append(errs, err)
							continue
						}
						if op == opGet {
							// Keep nil results: an explicit JSON null is a real value.
							results = append(results, result)
						}
					}
				}
			}

			if op == opGet {
				// Distributed array index ops return the collected results directly.
				return results, nil
			}
			return nil, urp.combineErrors(errs)
		}

		// Non-distributed op - standard array index access
		index := internal.NormalizeIndex(segment.Index, len(container))
		if index < 0 || index >= len(container) {
			if op == opGet {
				// Out of bounds is a missing path, not a silent (nil, nil) — a nil return would
				// be indistinguishable from a real JSON null and contradict ErrPathNotFound's
				// contract ("using array indices out of bounds", errors.go). The compiled fast
				// path (internal/compiled_path.go) also returns ErrPathNotFound here.
				return nil, fmt.Errorf("array index %d out of bounds (length %d): %w", segment.Index, len(container), ErrPathNotFound)
			}
			if op == opSet && createPaths && index >= 0 {
				// Mid-path extension is unsupported everywhere (dot-walker
				// policy) — one shared message, pointing at [+].
				return nil, fmt.Errorf("array index %d out of bounds (length %d): mid-path extension is not supported; append with [+] instead", segment.Index, len(container))
			}
			return nil, fmt.Errorf("array index %d out of bounds (length %d)", segment.Index, len(container))
		}

		if isLastSegment {
			switch op {
			case opGet:
				return container[index], nil
			case opSet:
				container[index] = value
				return value, nil
			case opDelete:
				// Mark for deletion (will be cleaned up later)
				container[index] = deletedMarker
				return nil, nil
			}
		}

		// Recursively process next segment
		return urp.processRecursivelyAtSegmentsWithOptions(container[index], segments, segmentIndex+1, op, value, createPaths, budget)

	case map[string]any:
		// Backward-compat fallback: if the map contains a numeric-string key
		// equal to the segment index, treat the access as a key lookup.
		// This preserves Get({"0":"x"}, "0") == "x" and makes
		// Get({"0":"x"}, "[0]") also return "x".
		// opGet-only so Set/Delete distributed semantics are unchanged.
		if op == opGet {
			if val, exists := container[internal.IntToStringFast(segment.Index)]; exists {
				if isLastSegment {
					return val, nil
				}
				return urp.processRecursivelyAtSegmentsWithOptions(val, segments, segmentIndex+1, op, value, createPaths, budget)
			}
		}

		// Apply array index to each map value recursively
		// PERFORMANCE: Pre-allocate slices with capacity hints
		results := make([]any, 0, len(container))
		var errs []error

		// Deterministic order: map iteration order is randomized per iteration,
		// so collect values in sorted key order (see sortedMapKeys).
		for _, key := range sortedMapKeys(container) {
			mapValue := container[key]
			result, err := urp.handleArrayIndexSegmentUnified(mapValue, segment, segments, segmentIndex, isLastSegment, op, value, createPaths, budget, distDepth+1)
			if err != nil {
				errs = append(errs, err)
				continue
			}

			if op == opGet {
				// Keep nil results: an explicit JSON null is a real value.
				// Missing/not-applicable elements are skipped above via err.
				results = append(results, result)
			}
			// opSet/opDelete mutate mapValue (a map/slice header) in place through the shared
			// pointer, so no write-back to container[key] is needed.
		}

		if op == opGet {
			if len(results) == 0 {
				// Every sub-access failed (e.g. a distributed index over scalar values):
				// surface the combined errors instead of a silent (nil, nil) — the same
				// contract the non-distributed branch enforces above ("out of bounds is a
				// missing path, not a silent (nil, nil)") and the same aggregation the
				// Set/Delete branches below apply. An EMPTY container (nothing to distribute
				// over, no errors) returns the non-nil empty slice, matching the []any
				// distribution branch's shape.
				if len(errs) > 0 {
					return nil, urp.combineErrors(errs)
				}
				return results, nil
			}
			return results, nil
		}

		return nil, urp.combineErrors(errs)

	default:
		// Cannot perform array index access on non-array types
		return nil, fmt.Errorf("cannot access array index [%d] on type %T", segment.Index, data)
	}
}

// handlePropertySegmentUnified handles property access segments for all ops.
// distDepth counts same-segment distribution hops (see maxDistributionDepth).
func (urp *recursiveProcessor) handlePropertySegmentUnified(data any, segment internal.PathSegment, segments []internal.PathSegment, segmentIndex int, isLastSegment bool, op operation, value any, createPaths bool, budget *int64, distDepth int) (any, error) {
	if distDepth > maxDistributionDepth {
		return nil, fmt.Errorf("distributed segment recursion exceeds maximum depth %d (possible reference cycle in input data): %w", maxDistributionDepth, ErrDepthLimit)
	}
	switch container := data.(type) {
	case map[string]any:
		if isLastSegment {
			switch op {
			case opGet:
				if val, exists := container[segment.Key]; exists {
					return val, nil
				}
				// Property doesn't exist - return ErrPathNotFound as documented
				return nil, ErrPathNotFound
			case opSet:
				container[segment.Key] = value
				return value, nil
			case opDelete:
				delete(container, segment.Key)
				return nil, nil
			}
		}

		// Recursively process next segment
		if nextValue, exists := container[segment.Key]; exists {
			return urp.processRecursivelyAtSegmentsWithOptions(nextValue, segments, segmentIndex+1, op, value, createPaths, budget)
		}

		// Handle path creation for Set ops
		if op == opSet && createPaths {
			// Create missing path segment
			nextSegment := segments[segmentIndex+1]
			var newContainer any

			switch nextSegment.Type {
			case internal.ArrayIndexSegment:
				// Final-segment index: pre-size so the store lands at [Index] directly. Mid-path
				// index: create an EMPTY array and let the index navigation reject extension
				// with the shared mid-path message — pre-sizing here would fill nil holes
				// that surface one segment later as "cannot access property 'x' on type <nil>",
				// while the dot-walker policy (same CreatePaths request) errors at the index
				// itself with the actionable "append with [+] instead" text.
				if segmentIndex+2 == len(segments) {
					requiredSize := nextSegment.Index + 1
					if requiredSize < 0 {
						requiredSize = 1
					}
					// SECURITY: bound memory amplification from a user-supplied index.
					if requiredSize > maxArrayExtension {
						return nil, errExtensionExceeded("create_path", "array index", nextSegment.Index, "")
					}
					// SECURITY: charge the operation-wide budget — the per-call cap above bounds
					// ONE allocation; distributed paths repeat it per element.
					if err := reserveCreateBudget(budget, int64(requiredSize)); err != nil {
						return nil, err
					}
					newContainer = make([]any, requiredSize)
				} else {
					newContainer = make([]any, 0)
				}
			case internal.ArraySliceSegment:
				// For array slice, create array with sufficient size based on slice end
				requiredSize := 0
				if nextSegment.HasEnd() {
					requiredSize = nextSegment.End
				}
				if requiredSize <= 0 {
					requiredSize = 1
				}
				// SECURITY: bound memory amplification from a user-supplied slice end.
				if requiredSize > maxArrayExtension {
					return nil, errExtensionExceeded("create_path", "array slice end", requiredSize, "")
				}
				// SECURITY: charge the operation-wide budget.
				if err := reserveCreateBudget(budget, int64(requiredSize)); err != nil {
					return nil, err
				}
				newContainer = make([]any, requiredSize)
			default:
				if nextSegment.Type == internal.WildcardSegment {
					// A wildcard iterates an EXISTING container; synthesizing one here yielded
					// an empty map, dropped the value, and reported success ("a.b[*]"
					// against a missing b). Same explicit-rejection policy
					// as the multi-field tail guard.
					return nil, fmt.Errorf("cannot create missing path for wildcard segment '*': the target container must already exist")
				}
				newContainer = make(map[string]any)
			}

			container[segment.Key] = newContainer
			return urp.processRecursivelyAtSegmentsWithOptions(newContainer, segments, segmentIndex+1, op, value, createPaths, budget)
		}

		// Path doesn't exist and we're not creating paths
		if op == opSet {
			return nil, fmt.Errorf("path not found: %s: %w", segment.Key, ErrPathNotFound)
		}

		// For Get op, return ErrPathNotFound as documented
		if op == opGet {
			return nil, ErrPathNotFound
		}

		return nil, nil // Property doesn't exist for Delete

	case []any:
		// Apply property access to each array element recursively
		// PERFORMANCE: Pre-allocate slices with capacity hints
		results := make([]any, 0, len(container))
		var errs []error

		for _, item := range container {
			result, err := urp.handlePropertySegmentUnified(item, segment, segments, segmentIndex, isLastSegment, op, value, createPaths, budget, distDepth+1)
			if err != nil {
				errs = append(errs, err)
				continue
			}

			if op == opGet {
				// Keep nil results: an explicit JSON null is a real value.
				// Missing/not-applicable elements are skipped above via err.
				results = append(results, result)
			}
			// opSet/opDelete mutate item's nested containers in place via shared
			// pointers; the range copy already aliases container[i], so no write-back.
		}

		if op == opGet {
			if len(results) == 0 {
				return nil, nil
			}
			if len(results) == 1 {
				return results[0], nil
			}
			return results, nil
		}

		return nil, urp.combineErrors(errs)

	default:
		if op == opGet {
			// NOTE: property access on a non-object/array returns (nil, nil) by contract (see
			// TestRecursiveProcessor_ErrorPaths / TestRecursiveProcessor_SegmentOnNonContainer):
			// top-level/mid-path gets on a primitive yield nil with no error. Distributed Get
			// keeps explicit nulls via the loops below; non-object elements there also surface
			// as (nil, nil) and are preserved as nil slots to maintain positional correspondence
			// with the source array.
			return nil, nil
		}
		return nil, fmt.Errorf("cannot access property '%s' on type %T", segment.Key, data)
	}
}

// reserveCreateBudget charges n elements against the operation's create-path
// allocation budget and returns ErrSizeLimit once exhausted. budget is shared
// by pointer across one operation's entire recursion (each concurrent
// operation carries its own), so plain dereference is race-free.
func reserveCreateBudget(budget *int64, n int64) error {
	if budget == nil || n <= 0 {
		return nil
	}
	*budget -= n
	if *budget < 0 {
		return &JsonsError{
			Op:      "create_path",
			Message: fmt.Sprintf("aggregated create-path allocation exceeds the operation budget (%d elements)", maxArrayExtension),
			Err:     ErrSizeLimit,
		}
	}
	return nil
}

// sliceSegmentIndices returns the array indices that the given slice segment
// resolves to on container, honoring start/end/step — including negative step
// (reverse slices such as [::-1]). Shared by the opSet and opDelete
// last-segment handlers in handleArraySliceSegmentUnified so neither hand-rolls
// a step-direction-dependent loop: a plain `for i := start; i < end; i += step`
// only handles positive step and panics on negative step (i decrements below 0
// and indexes container[-1]). startVal/endVal are used only when the segment
// explicitly carries start/end; omitted fields stay nil and
// PerformArraySliceIndices' direction-aware defaults take over.
func sliceSegmentIndices(container []any, segment internal.PathSegment, startVal, endVal int) []int {
	var startPtr, endPtr, stepPtr *int
	if segment.HasStart() {
		startPtr = &startVal
	}
	if segment.HasEnd() {
		endPtr = &endVal
	}
	step := 1
	if segment.HasStep() && segment.Step != 0 {
		step = segment.Step
	}
	stepPtr = &step
	return internal.PerformArraySliceIndices(len(container), startPtr, endPtr, stepPtr)
}

// buildSlicePtrs assembles the start/end/step pointer triple for the PerformArraySlice
// family from a caller-resolved start/end baseline: a pointer is set only when the segment
// explicitly carries the field, and step gets its own copy of segment.Step when present.
// Unlike sliceSegmentIndices, step 0 is NOT normalized here — the Get-side slice paths pass
// it through and the slice helpers yield an empty result (the parser rejects [a:b:0] anyway).
// sliceBounds resolves the absolute [start, end) baseline for a slice segment: HasStart/HasEnd
// fall back to [0, containerLen]. The three call sites (distributed slices, non-distributed
// slices, extract-then-slice) previously hand-copied this pattern (AD-002 R2 minor).
func sliceBounds(segment internal.PathSegment, containerLen int) (startVal, endVal int) {
	if segment.HasStart() {
		startVal = segment.Index // Index stores start for slices
	} else {
		startVal = 0
	}
	if segment.HasEnd() {
		endVal = segment.End
	} else {
		endVal = containerLen
	}
	return startVal, endVal
}

func buildSlicePtrs(segment internal.PathSegment, startVal, endVal int) (startPtr, endPtr, stepPtr *int) {
	if segment.HasStart() {
		startPtr = &startVal
	}
	if segment.HasEnd() {
		endPtr = &endVal
	}
	if segment.HasStep() {
		stepVal := segment.Step
		stepPtr = &stepVal
	}
	return
}

// handleArraySliceSegmentUnified handles array slice segments for all ops.
// distDepth counts same-segment distribution hops (see maxDistributionDepth).
func (urp *recursiveProcessor) handleArraySliceSegmentUnified(data any, segment internal.PathSegment, segments []internal.PathSegment, segmentIndex int, isLastSegment bool, op operation, value any, createPaths bool, budget *int64, distDepth int) (any, error) {
	if distDepth > maxDistributionDepth {
		return nil, fmt.Errorf("distributed segment recursion exceeds maximum depth %d (possible reference cycle in input data): %w", maxDistributionDepth, ErrDepthLimit)
	}
	switch container := data.(type) {
	case []any:
		// Check if this should be a distributed op
		shouldUseDistributed := urp.shouldUseDistributedArrayOp(container)

		if shouldUseDistributed {
			// Distributed slice op - apply slice to each array element
			// PERFORMANCE: Pre-allocate slices with capacity hints
			results := make([]any, 0, len(container))
			var errs []error

			for _, item := range container {
				targetArray := urp.findTargetArrayForDistributedOp(item, 0)
				if targetArray == nil {
					continue // Skip non-array items
				}

				startVal, endVal := sliceBounds(segment, len(targetArray))

				if isLastSegment {
					switch op {
					case opGet:
						// Use the array utils for proper slicing with step support
						startPtr, endPtr, stepPtr := buildSlicePtrs(segment, startVal, endVal)
						sliceResult := internal.PerformArraySlice(targetArray, startPtr, endPtr, stepPtr)
						results = append(results, sliceResult)
					case opSet:
						// For distributed set ops on slices, we need special handling
						return nil, fmt.Errorf("distributed set ops on slices not yet supported")
					case opDelete:
						// For distributed delete ops on slices, we need special handling
						return nil, fmt.Errorf("distributed delete ops on slices not yet supported")
					}
				} else {
					// Set/Delete tails after a distributed slice run
					// against the PerformArraySlice copy below, so any tail write that replaces
					// a slot of that copy (index set, slice set, create-path insert) would
					// be silently dropped. Reject explicitly, mirroring the last-segment
					// rejection above and the {extract}[slice] precedent; Get keeps
					// its full tail recursion.
					if op == opSet || op == opDelete {
						return nil, fmt.Errorf("path segments after a distributed slice are not supported for set/delete")
					}
					// Recursively process next segment on sliced result
					startPtr, endPtr, stepPtr := buildSlicePtrs(segment, startVal, endVal)
					sliceResult := internal.PerformArraySlice(targetArray, startPtr, endPtr, stepPtr)

					result, err := urp.processRecursivelyAtSegmentsWithOptions(sliceResult, segments, segmentIndex+1, op, value, createPaths, budget)
					if err != nil {
						errs = append(errs, err)
						continue
					}
					if op == opGet {
						// Keep nil results: an explicit JSON null is a real value.
						results = append(results, result)
					}
				}
			}

			// Return partial Get results before surfacing per-element errors,
			// matching the non-distributed branch and the map-value sibling
			// below: a single failed element must not discard the Get results
			// that were already collected.
			if op == opGet {
				return results, nil
			}

			return nil, urp.combineErrors(errs)
		}

		// Non-distributed slice op
		startVal, endVal := sliceBounds(segment, len(container))

		// The generic slice path clamps end to len(container), so the extension check must run
		// on the RAW requested end — with the clamped value the opSet branch
		// below could never fire.
		needsSliceExtension := segment.HasEnd() && endVal > len(container)

		if isLastSegment {
			switch op {
			case opGet:
				// Use the array utils for proper slicing with step support
				startPtr, endPtr, stepPtr := buildSlicePtrs(segment, startVal, endVal)
				return internal.PerformArraySlice(container, startPtr, endPtr, stepPtr), nil
			case opSet:
				// Out-of-range slice write. The recursive engine cannot
				// extend the array (it never replaces the parent's
				// reference); simple-path slice extension (e.g. "arr[3:6]")
				// is handled by Set's fast path before this engine runs.
				// Error explicitly rather than writing partially.
				if needsSliceExtension {
					return nil, fmt.Errorf("array slice [%d:%d] exceeds array length %d: slice extension is only supported on simple paths", startVal, endVal, len(container))
				}

				// Set value to all elements in slice, honoring the step (e.g.,
				// [0:5:2] sets indices 0,2,4). Step defaults to 1.
				//
				// Route through PerformArraySliceIndices rather than a hand-rolled
				// `for i := start; i < end; i += step`: that loop only handles
				// positive step and panics on a reverse slice ([::-1] decrements i below 0
				// and indexes container[-1]). The helper computes the exact index set — including
				// reverse order — with every index clamped to [0, len(container)), matching
				// the opGet path that already uses PerformArraySlice.
				for _, i := range sliceSegmentIndices(container, segment, startVal, endVal) {
					container[i] = value
				}
				return value, nil
			case opDelete:
				// Mark elements in slice for deletion, honoring the step (e.g., [0:5:2] deletes
				// indices 0,2,4). Step defaults to 1. See opSet above for why the index set
				// is computed via PerformArraySliceIndices (negative-step
				// / reverse-slice safety).
				for _, i := range sliceSegmentIndices(container, segment, startVal, endVal) {
					container[i] = deletedMarker
				}
				return nil, nil
			}
		}

		// For non-last segments, we need to decide whether to: 1. Apply slice first, then process
		// remaining segments on each sliced element 2. Process remaining segments
		// on each element, then apply slice to results

		// The correct behavior depends on the context:
		// If this slice comes after an extraction, we should slice the extracted results
		// If this slice comes before further processing, we should slice first then process

		// Apply slice first, then process remaining segments. Honor step (including reverse
		// via negative step) by routing through PerformArraySlice, matching the last-segment
		// opGet path above. A plain container[start:end] would silently drop step, so a[0:6:2].b
		// would descend into elements 0..5 instead of 0,2,4.
		startPtr, endPtr, stepPtr := buildSlicePtrs(segment, startVal, endVal)
		slicedContainer := internal.PerformArraySlice(container, startPtr, endPtr, stepPtr)

		if len(slicedContainer) == 0 {
			return []any{}, nil
		}

		// Process remaining segments on each sliced element
		// PERFORMANCE: Pre-allocate slices with capacity hints
		results := make([]any, 0, len(slicedContainer))
		var errs []error

		for _, item := range slicedContainer {
			result, err := urp.processRecursivelyAtSegmentsWithOptions(item, segments, segmentIndex+1, op, value, createPaths, budget)
			if err != nil {
				errs = append(errs, err)
				continue
			}

			if op == opGet {
				// Keep nil results: an explicit JSON null is a real value.
				// Missing/not-applicable elements are skipped above via err.
				results = append(results, result)
			}
			// slicedContainer shares container's backing array; in-place mutation
			// via item's pointers is already visible, so no write-back is needed.
		}

		if op == opGet {
			return results, nil
		}

		return nil, urp.combineErrors(errs)

	case map[string]any:
		// Apply array slice to each map value recursively
		// PERFORMANCE: Pre-allocate slices with capacity hints
		results := make([]any, 0, len(container))
		var errs []error

		// Deterministic order: collect values in sorted key order (see sortedMapKeys).
		for _, key := range sortedMapKeys(container) {
			mapValue := container[key]
			result, err := urp.handleArraySliceSegmentUnified(mapValue, segment, segments, segmentIndex, isLastSegment, op, value, createPaths, budget, distDepth+1)
			if err != nil {
				errs = append(errs, err)
				continue
			}

			if op == opGet {
				// Keep nil results: an explicit JSON null is a real value.
				// Preserve structure for map values - don't flatten
				results = append(results, result)
			}
			// opSet/opDelete mutate mapValue's nested containers in place via shared pointers; no
			// write-back to container[key] is needed.
		}

		if op == opGet {
			return results, nil
		}

		return nil, urp.combineErrors(errs)

	default:
		if op == opGet {
			return nil, nil // Cannot slice non-array
		}
		return nil, fmt.Errorf("cannot slice type %T", data)
	}
}

// handleExtractSegmentUnified handles extraction segments for all ops
func (urp *recursiveProcessor) handleExtractSegmentUnified(data any, segment internal.PathSegment, segments []internal.PathSegment, segmentIndex int, isLastSegment bool, op operation, value any, createPaths bool, budget *int64) (any, error) {
	// Check for special flat extraction syntax - use the IsFlat flag from parsing
	isFlat := segment.IsFlatExtract()
	actualKey := segment.Key
	if isFlat {
		// The key should already be cleaned by the parser, but double-check
		actualKey = strings.TrimPrefix(actualKey, "flat:")
	}

	// Check for multi-field extraction (comma-separated fields)
	if strings.Contains(actualKey, ",") {
		return urp.handleMultiFieldExtractSegment(data, actualKey, isFlat, segments, segmentIndex, isLastSegment, op, value, createPaths, budget)
	}

	switch container := data.(type) {
	case []any:
		// Extract from each array element
		// PERFORMANCE: Pre-allocate slices with capacity hints
		results := make([]any, 0, len(container))
		var errs []error

		for _, item := range container {
			if itemMap, ok := item.(map[string]any); ok {
				if isLastSegment {
					switch op {
					case opGet:
						if val, exists := itemMap[actualKey]; exists {
							if isFlat {
								// Flatten the result if it's an array
								if valArray, ok := val.([]any); ok {
									results = append(results, valArray...)
								} else {
									results = append(results, val)
								}
							} else {
								results = append(results, val)
							}
						}
					case opSet:
						itemMap[actualKey] = value
					case opDelete:
						delete(itemMap, actualKey)
					}
				} else {
					// For non-last segments, we need to handle array ops specially
					if extractedValue, exists := itemMap[actualKey]; exists {
						if op == opGet {
							// Check if the next segment is an array op
							nextSegmentIndex := segmentIndex + 1
							if nextSegmentIndex < len(segments) && segments[nextSegmentIndex].Type == internal.ArrayIndexSegment {
								// For array ops following extraction, collect values first
								results = append(results, extractedValue)
							} else {
								// For non-array ops, process recursively
								result, err := urp.processRecursivelyAtSegmentsWithOptions(extractedValue, segments, segmentIndex+1, op, value, createPaths, budget)
								if err != nil {
									errs = append(errs, err)
									continue
								}
								// Keep the result even when nil: an explicit JSON null
								// at the extracted path is a real value and must round-trip.
								results = append(results, result)
							}
						} else if op == opDelete {
							// For Delete ops on extraction paths, check if this is the last
							// extraction followed by array/slice op
							nextSegmentIndex := segmentIndex + 1
							isLastExtraction := true

							// Check if there are more extraction segments after this one
							for i := nextSegmentIndex; i < len(segments); i++ {
								if segments[i].Type == internal.ExtractSegment {
									isLastExtraction = false
									break
								}
							}

							if isLastExtraction && nextSegmentIndex < len(segments) {
								nextSegment := segments[nextSegmentIndex]
								if nextSegment.Type == internal.ArrayIndexSegment || nextSegment.Type == internal.ArraySliceSegment {
									// For delete ops like {tasks}[0], we need to check
									// if the extracted value is an array If it's an array, delete
									// from the array; if it's a scalar, delete the field
									if _, isArray := extractedValue.([]any); isArray {
										// The extracted value is an array, apply the array
										// op to it
										_, err := urp.processRecursivelyAtSegmentsWithOptions(extractedValue, segments, segmentIndex+1, op, value, createPaths, budget)
										if err != nil {
											errs = append(errs, err)
											continue
										}
									} else {
										// The extracted value is a scalar, delete the field
										// itself This matches the expected behavior for scalar
										// fields like {name}[0]
										delete(itemMap, actualKey)
									}
								} else {
									// For other delete ops, process recursively
									_, err := urp.processRecursivelyAtSegmentsWithOptions(extractedValue, segments, segmentIndex+1, op, value, createPaths, budget)
									if err != nil {
										errs = append(errs, err)
										continue
									}
								}
							} else {
								// For other delete ops, process recursively
								_, err := urp.processRecursivelyAtSegmentsWithOptions(extractedValue, segments, segmentIndex+1, op, value, createPaths, budget)
								if err != nil {
									errs = append(errs, err)
									continue
								}
							}
						} else {
							// For Set ops, always process recursively
							_, err := urp.processRecursivelyAtSegmentsWithOptions(extractedValue, segments, segmentIndex+1, op, value, createPaths, budget)
							if err != nil {
								errs = append(errs, err)
								continue
							}
							// opSet mutates itemMap (item) in place via the shared
							// map pointer, so no write-back to container[i] is needed.
						}
					}
				}
			}
		}

		if op == opGet {
			// If this is not the last segment and we have collected results for array ops
			if !isLastSegment && len(results) > 0 {
				nextSegmentIndex := segmentIndex + 1
				if nextSegmentIndex < len(segments) && segments[nextSegmentIndex].Type == internal.ArrayIndexSegment {
					// Process the collected results with the remaining segments
					result, err := urp.processRecursivelyAtSegmentsWithOptions(results, segments, nextSegmentIndex, op, value, createPaths, budget)
					if err != nil {
						return nil, err
					}

					// For distributed array ops, apply deep flattening to match expected behavior
					// This flattens nested arrays from distributed ops like {name}[0]
					if resultArray, ok := result.([]any); ok {
						// Check if the next segment is an array index op (not slice)
						nextSegment := segments[nextSegmentIndex]
						if nextSegment.Type == internal.ArrayIndexSegment {
							// For array index ops, apply deep flattening
							flattened := urp.deepFlattenDistributedResults(resultArray)
							return flattened, nil
						}
					}
					return result, nil
				}
			}

			// Apply flattening if this was a flat extraction
			if isFlat && len(results) > 0 {
				var flattened []any
				urp.deepFlattenResults(results, &flattened, 0)
				return flattened, nil
			}

			// For distributed ops that end with array index ops, apply deep flattening
			// This handles cases like {name}[0] where we want ["Alice", "David", "Frank"] not
			// [["Alice", "David"], ["Frank"]] Only apply this for paths that have multiple
			// extraction segments followed by array ops
			if len(results) > 0 && len(segments) > 0 {
				lastSegment := segments[len(segments)-1]
				if lastSegment.Type == internal.ArrayIndexSegment {
					// Count extraction segments to determine if deep flattening is needed
					extractionCount := 0
					for _, seg := range segments {
						if seg.Type == internal.ExtractSegment {
							extractionCount++
						}
					}

					// SHAPE HEURISTIC (documented, AD-002 R2): deep flattening applies ONLY when
					// the path carries >= 3 Extract segments (e.g. {teams}{members}{name}[0] →
					// flat list), regardless of where THIS extract sits; 1-2 Extract segments
					// preserve the nested structure ({name}[0] → grouped lists). The threshold is
					// a shape contract pinned by tests — changing it reshapes results for existing
					// paths and needs a major-version decision.
					if extractionCount >= 3 {
						flattened := urp.deepFlattenDistributedResults(results)
						return flattened, nil
					}
				}
			}

			return results, nil
		}

		return nil, urp.combineErrors(errs)

	case map[string]any:
		if isLastSegment {
			switch op {
			case opGet:
				if val, exists := container[actualKey]; exists {
					if isFlat {
						// Flatten the result if it's an array
						if valArray, ok := val.([]any); ok {
							return valArray, nil // Return flattened array
						}
					}
					return val, nil
				}
				return nil, nil
			case opSet:
				container[actualKey] = value
				return value, nil
			case opDelete:
				delete(container, actualKey)
				return nil, nil
			}
		}

		// Recursively process extracted value
		if extractedValue, exists := container[actualKey]; exists {
			return urp.processRecursivelyAtSegmentsWithOptions(extractedValue, segments, segmentIndex+1, op, value, createPaths, budget)
		}

		return nil, nil

	default:
		if op == opGet {
			return nil, nil // Cannot extract from non-object/array
		}
		return nil, fmt.Errorf("cannot extract from type %T", data)
	}
}

// handleMultiFieldExtractSegment handles multi-field extraction (e.g., {id,name}) Returns a new
// object (or array of objects) containing only the specified fields. Note: isFlat is unused
// for multi-field extraction as flattening doesn't apply when extracting multiple fields
// into an object (only applicable to single-field extraction).
func (urp *recursiveProcessor) handleMultiFieldExtractSegment(data any, fieldsStr string, _ bool, segments []internal.PathSegment, segmentIndex int, isLastSegment bool, op operation, value any, createPaths bool, budget *int64) (any, error) {
	fields := strings.Split(fieldsStr, ",")

	// Trim whitespace from field names
	for i, f := range fields {
		fields[i] = strings.TrimSpace(f)
	}

	// The Set/Delete branches below apply the field list to the extraction
	// targets and return, ignoring segments[segmentIndex+1:]. A trailing
	// segment there would be silently dropped (e.g. items{a,b}.c would delete
	// a and b while never touching .c) and still report success. Mirror
	// handleExtractThenSlice: reject the combination explicitly; Get keeps
	// its full tail recursion below.
	if (op == opSet || op == opDelete) && segmentIndex+1 < len(segments) {
		return nil, fmt.Errorf("path segments after multi-field extraction are not supported for set/delete")
	}

	// Delete branch: remove every listed field from each target object in place.
	// Unlike the Get path below (which builds new maps via extractMultipleFieldsFromMap),
	// this mutates the source using Go's delete() builtin. Missing fields are no-ops
	// (idempotent), consistent with single-field extract delete (recursive.go:763,876).
	if op == opDelete {
		switch container := data.(type) {
		case []any:
			for _, item := range container {
				if itemMap, ok := item.(map[string]any); ok {
					for _, f := range fields {
						delete(itemMap, f)
					}
				}
			}
			return nil, nil
		case map[string]any:
			for _, f := range fields {
				delete(container, f)
			}
			return nil, nil
		default:
			return nil, nil // nothing to delete from a non-object/array
		}
	}

	// Set branch: assign values into every listed field of each target object. value must
	// be a map[string]any keyed by field name; only fields present in BOTH the extract list
	// and the value map are written, so missing keys are left unchanged (never nulled out).
	// Mutates in place, mirroring opDelete. This makes Set([*].{a,b}, map)
	// the inverse of Get([*].{a,b}).
	if op == opSet {
		valueMap, ok := value.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("multi-field extract set requires a map[string]any value, got %T", value)
		}
		switch container := data.(type) {
		case []any:
			for _, item := range container {
				if itemMap, ok := item.(map[string]any); ok {
					for _, f := range fields {
						if v, exists := valueMap[f]; exists {
							itemMap[f] = v
						}
					}
				}
			}
			return nil, nil
		case map[string]any:
			for _, f := range fields {
				if v, exists := valueMap[f]; exists {
					container[f] = v
				}
			}
			return nil, nil
		default:
			return nil, fmt.Errorf("cannot set multi-field extract on type %T", data)
		}
	}

	switch container := data.(type) {
	case []any:
		// Extract from each array element
		results := make([]any, 0, len(container))

		for _, item := range container {
			if itemMap, ok := item.(map[string]any); ok {
				extracted := urp.extractMultipleFieldsFromMap(itemMap, fields)
				if extracted != nil {
					results = append(results, extracted)
				}
			}
		}

		// If not last segment, continue processing
		if !isLastSegment && len(results) > 0 {
			return urp.processRecursivelyAtSegmentsWithOptions(results, segments, segmentIndex+1, op, value, createPaths, budget)
		}

		return results, nil

	case map[string]any:
		extracted := urp.extractMultipleFieldsFromMap(container, fields)
		if extracted == nil {
			// All fields missing (or nothing to extract): return an EMPTY extraction result —
			// the []any branch above yields a non-nil empty slice for the equivalent shape, and
			// a silent (nil, nil) here is indistinguishable from a real JSON null downstream
			// (AD-002 R2).
			return map[string]any{}, nil
		}

		// If not last segment, continue processing
		if !isLastSegment {
			return urp.processRecursivelyAtSegmentsWithOptions(extracted, segments, segmentIndex+1, op, value, createPaths, budget)
		}

		return extracted, nil

	default:
		if op == opGet {
			return nil, nil // Cannot extract from non-object/array
		}
		return nil, fmt.Errorf("cannot extract from type %T", data)
	}
}

// extractMultipleFieldsFromMap extracts specified fields from a map
// Returns a new map containing only the specified fields that exist in the source
func (urp *recursiveProcessor) extractMultipleFieldsFromMap(source map[string]any, fields []string) map[string]any {
	result := make(map[string]any, len(fields))

	for _, field := range fields {
		if field == "" {
			continue
		}
		if value, exists := source[field]; exists {
			result[field] = value
		}
	}

	if len(result) == 0 {
		return nil
	}
	return result
}

// handleExtractThenSlice handles the special case of {extract}[slice] pattern
func (urp *recursiveProcessor) handleExtractThenSlice(data any, extractSegment, sliceSegment internal.PathSegment, segments []internal.PathSegment, segmentIndex int, op operation, value any, budget *int64) (any, error) {
	// Reject multi-field extraction ({id,name}) followed by a slice: the comma key would
	// be looked up literally ("id,name" matches no real key), and the per-element-array slice
	// semantics of single-field extract do not transfer to the subset-object
	// list multi-field produces.
	if strings.Contains(extractSegment.Key, ",") {
		return nil, fmt.Errorf("multi-field extraction cannot be combined with a slice segment")
	}
	// Set/Delete have no tail-segment support below (the Set handler signature carries no
	// segments/segmentIndex at all), so a trailing segment after {extract}[slice] would
	// be silently dropped and the write/deletion would land on the slice target itself. Reject
	// the combination explicitly; Get keeps its full tail recursion below.
	if (op == opSet || op == opDelete) && segmentIndex+2 < len(segments) {
		return nil, fmt.Errorf("path segments after {extract}[slice] are not supported for set/delete")
	}
	// For Delete ops on {extract}[slice] patterns, we need to apply the slice op
	// to each extracted array individually, not to the collection of extracted results
	if op == opDelete {
		return urp.handleExtractThenSliceDelete(data, extractSegment, sliceSegment, segments, segmentIndex, value)
	}
	// For Set ops, apply the slice assignment to each extracted array
	// individually (mirroring Delete): processRecursively ignores the return
	// value for Set, so reusing the Get-style extract+slice logic would
	// write nothing and leave the document unchanged.
	if op == opSet {
		return urp.handleExtractThenSliceSet(data, extractSegment, sliceSegment, value)
	}

	// For Get ops, use the original logic — SLICING THE EXTRACTION LIST, not each extracted
	// array. This is a documented, TEST-PINNED asymmetry (operation_test.go "extract then
	// slice"): Get treats {extract}[slice] as collection semantics ("take rows [0:2] of the
	// extracted values"), which is the only reading that also serves scalar extractions
	// (users{name}[0] → the first name). Set/Delete instead apply the slice to EACH extracted
	// array (mutation semantics — see handleExtractThenSliceSet/Delete): same path, different
	// operand. Do not "fix" Get to per-array slicing without a major-version decision and a
	// migration note; the shapes are pinned by tests on both sides.
	var extractedResults []any

	switch container := data.(type) {
	case []any:
		// Extract from each array element
		for _, item := range container {
			if itemMap, ok := item.(map[string]any); ok {
				if val, exists := itemMap[extractSegment.Key]; exists {
					extractedResults = append(extractedResults, val)
				}
			}
		}
	case map[string]any:
		// Extract from single object
		if val, exists := container[extractSegment.Key]; exists {
			extractedResults = append(extractedResults, val)
		}
	default:
		return nil, fmt.Errorf("cannot extract from type %T", data)
	}

	// Now apply the slice to the extracted results
	if len(extractedResults) > 0 {
		startVal, endVal := sliceBounds(sliceSegment, len(extractedResults))

		// Honor step (including reverse via negative step) by routing through PerformArraySlice
		// instead of a plain extractedResults[start:end], which would silently drop step (e.g.
		// items{tags}[0:5:2]) and never reverse (e.g. items{tags}[::-1]). PerformArraySlice
		// normalizes bounds itself, so no explicit range/empty guards are needed here.
		startPtr, endPtr, stepPtr := buildSlicePtrs(sliceSegment, startVal, endVal)
		slicedData := internal.PerformArraySlice(extractedResults, startPtr, endPtr, stepPtr)

		// Check if this is the last op (extract + slice)
		isLastOp := segmentIndex+2 >= len(segments)

		if isLastOp {
			// Final result: slice the extracted data
			if len(slicedData) == 0 {
				return []any{}, nil
			}
			return slicedData, nil
		}
		// More segments to process: slice first, then continue processing
		if len(slicedData) == 0 {
			return []any{}, nil
		}

		// Process remaining segments on each sliced element
		var results []any
		var errs []error

		for _, item := range slicedData {
			result, err := urp.processRecursivelyAtSegmentsWithOptions(item, segments, segmentIndex+2, op, value, false, budget)
			if err != nil {
				errs = append(errs, err)
				continue
			}

			if op == opGet {
				// Keep nil results: an explicit JSON null is a real value.
				results = append(results, result)
			}
		}

		if op == opGet {
			return results, nil
		}

		return nil, urp.combineErrors(errs)
	}

	// No extraction results
	return []any{}, nil
}

// handleExtractThenSliceSet handles Set ops for {extract}[slice] patterns by applying the slice
// assignment to each extracted array individually (mirroring handleExtractThenSliceDelete).
// The value is written to every index the slice resolves to, honoring step direction
// including reverse ([::-1]).
func (urp *recursiveProcessor) handleExtractThenSliceSet(data any, extractSegment, sliceSegment internal.PathSegment, value any) (any, error) {
	applyTo := func(arr []any) {
		startVal := sliceSegment.Index // valid only when HasStart
		endVal := sliceSegment.End     // valid only when HasEnd
		for _, i := range sliceSegmentIndices(arr, sliceSegment, startVal, endVal) {
			arr[i] = value
		}
	}
	switch container := data.(type) {
	case []any:
		for _, item := range container {
			if itemMap, ok := item.(map[string]any); ok {
				if extractedValue, exists := itemMap[extractSegment.Key]; exists {
					if extractedArray, isArray := extractedValue.([]any); isArray {
						applyTo(extractedArray)
						itemMap[extractSegment.Key] = extractedArray
					}
				}
			}
		}
		return nil, nil
	case map[string]any:
		if extractedValue, exists := container[extractSegment.Key]; exists {
			if extractedArray, isArray := extractedValue.([]any); isArray {
				applyTo(extractedArray)
				container[extractSegment.Key] = extractedArray
			}
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("cannot extract from type %T", data)
	}
}

// handleExtractThenSliceDelete handles Delete ops for {extract}[slice] patterns Note: segments,
// segmentIndex, and value are unused but kept for API consistency with other handlers.
func (urp *recursiveProcessor) handleExtractThenSliceDelete(data any, extractSegment, sliceSegment internal.PathSegment, _ []internal.PathSegment, _ int, _ any) (any, error) {
	switch container := data.(type) {
	case []any:
		// Apply slice deletion to each extracted array
		for _, item := range container {
			if itemMap, ok := item.(map[string]any); ok {
				if extractedValue, exists := itemMap[extractSegment.Key]; exists {
					if extractedArray, isArray := extractedValue.([]any); isArray {
						// Apply slice deletion to this array
						urp.applySliceDeletion(extractedArray, sliceSegment)
						// Update the array in the map
						itemMap[extractSegment.Key] = extractedArray
					}
				}
			}
		}
		return nil, nil
	case map[string]any:
		// Apply slice deletion to single extracted array
		if extractedValue, exists := container[extractSegment.Key]; exists {
			if extractedArray, isArray := extractedValue.([]any); isArray {
				urp.applySliceDeletion(extractedArray, sliceSegment)
				container[extractSegment.Key] = extractedArray
			}
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("cannot extract from type %T", data)
	}
}

// applySliceDeletion applies slice deletion to an array
func (urp *recursiveProcessor) applySliceDeletion(arr []any, sliceSegment internal.PathSegment) {
	// Mark elements in slice for deletion, honoring the step (e.g. [0:5:2]
	// deletes indices 0,2,4) including negative step / reverse ([::-1]).
	// Routes through sliceSegmentIndices (and thus PerformArraySliceIndices)
	// for the same reason handleArraySliceSegmentUnified's opDelete does: a
	// hand-rolled `for i := start; i < end; i += step` panics on negative step
	// and silently no-ops on reverse bounds (negative bounds force an ascending-only loop).
	startVal := sliceSegment.Index // valid only when HasStart
	endVal := sliceSegment.End     // valid only when HasEnd
	for _, i := range sliceSegmentIndices(arr, sliceSegment, startVal, endVal) {
		arr[i] = deletedMarker
	}
}

// handleWildcardSegmentUnified handles wildcard segments for all ops.
// Note: segment parameter is unused as wildcard operations don't need segment-specific data.
func (urp *recursiveProcessor) handleWildcardSegmentUnified(data any, _ internal.PathSegment, segments []internal.PathSegment, segmentIndex int, isLastSegment bool, op operation, value any, createPaths bool, budget *int64) (any, error) {
	switch container := data.(type) {
	case []any:
		if isLastSegment {
			switch op {
			case opGet:
				return container, nil
			case opSet:
				// Set value to all array elements
				for i := range container {
					container[i] = value
				}
				return value, nil
			case opDelete:
				// Mark all array elements for deletion
				for i := range container {
					container[i] = deletedMarker
				}
				return nil, nil
			}
		}

		// Recursively process all array elements
		// PERFORMANCE: Pre-allocate slices with capacity hints
		results := make([]any, 0, len(container))
		var errs []error

		for _, item := range container {
			result, err := urp.processRecursivelyAtSegmentsWithOptions(item, segments, segmentIndex+1, op, value, createPaths, budget)
			if err != nil {
				errs = append(errs, err)
				continue
			}

			if op == opGet {
				// Keep nil results: an explicit JSON null is a real value.
				// Preserve structure - don't flatten unless explicitly requested
				results = append(results, result)
			}
			// opSet/opDelete mutate item's nested containers in place via shared
			// pointers; the range copy already aliases container[i], so no write-back.
		}

		if op == opGet {
			return results, nil
		}

		return nil, urp.combineErrors(errs)

	case map[string]any:
		if isLastSegment {
			switch op {
			case opGet:
				// PERFORMANCE: Pre-allocate slice with capacity hint
				results := make([]any, 0, len(container))
				// Deterministic order: collect values in sorted key order
				// (see sortedMapKeys) instead of randomized map order.
				for _, key := range sortedMapKeys(container) {
					results = append(results, container[key])
				}
				return results, nil
			case opSet:
				// Set value to all map entries
				for key := range container {
					container[key] = value
				}
				return value, nil
			case opDelete:
				// Delete all map entries
				for key := range container {
					delete(container, key)
				}
				return nil, nil
			}
		}

		// Recursively process all map values
		// PERFORMANCE: Pre-allocate slices with capacity hints
		results := make([]any, 0, len(container))
		var errs []error

		// Deterministic order: collect values in sorted key order (see sortedMapKeys).
		for _, key := range sortedMapKeys(container) {
			mapValue := container[key]
			result, err := urp.processRecursivelyAtSegmentsWithOptions(mapValue, segments, segmentIndex+1, op, value, createPaths, budget)
			if err != nil {
				errs = append(errs, err)
				continue
			}

			if op == opGet {
				// Keep nil results: an explicit JSON null is a real value.
				// Preserve structure - don't flatten unless explicitly requested
				results = append(results, result)
			}
			// opSet/opDelete mutate mapValue's nested containers in place via shared pointers; no
			// write-back to container[key] is needed.
		}

		if op == opGet {
			return results, nil
		}

		return nil, urp.combineErrors(errs)

	default:
		if op == opGet {
			return nil, nil // Cannot wildcard non-container
		}
		return nil, fmt.Errorf("cannot apply wildcard to type %T", data)
	}
}

// combineErrors combines multiple errors into a single error via errors.Join
// (wrapped errors remain individually matchable with errors.Is/As).
func (urp *recursiveProcessor) combineErrors(errs []error) error {
	if len(errs) == 0 {
		return nil
	}

	// Filter out nil errors
	var validErrors []error
	for _, err := range errs {
		if err != nil {
			validErrors = append(validErrors, err)
		}
	}

	if len(validErrors) == 0 {
		return nil
	}

	// Use errors.Join() for modern error composition (Go 1.20+)
	return errors.Join(validErrors...)
}

// findTargetArrayForDistributedOp finds the actual target array for distributed ops
// This handles nested array structures that may result from extraction ops.
// SECURITY: depth-guarded like every other data-driven walk (deepCopyMaxDepth) — a
// self-referential []any tree would otherwise recurse unbounded (unreachable through normal
// API flow, which only passes parse trees; past the cap the walk fail-opens to nil and the
// caller skips the element, matching the nil-not-a-target contract).
func (urp *recursiveProcessor) findTargetArrayForDistributedOp(item any, depth int) []any {
	if depth > deepCopyMaxDepth {
		return nil
	}
	// If item is directly an array, return it
	if arr, ok := item.([]any); ok {
		// Check if this array contains only one element that is also an array
		// This handles the case where extraction creates nested structures like [[[members]]]
		if len(arr) == 1 {
			if nestedArr, ok := arr[0].([]any); ok {
				// Check if the nested array contains objects (actual data)
				// vs another level of nesting
				if len(nestedArr) > 0 {
					if _, ok := nestedArr[0].(map[string]any); ok {
						// This is the target array containing objects
						return nestedArr
					}
					if _, ok := nestedArr[0].([]any); ok {
						// Another level of nesting, recurse
						return urp.findTargetArrayForDistributedOp(nestedArr, depth+1)
					}
					// This is the target array containing primitive values (like strings)
					return nestedArr
				}
				// Return the nested array even if empty
				return nestedArr
			}
		}
		// Return the array as-is if it doesn't match the nested pattern
		return arr
	}

	// If item is not an array, return nil
	return nil
}

// deepFlattenDistributedResults flattens distributed op results. This flattens EXACTLY TWO levels
// — an element of `results` that is an array contributes its elements, and an element-of-element
// that is itself an array contributes ITS elements spliced in; deeper nesting is preserved
// ("[[[[x]]]]" yields "[[x]]"). Contrast deepFlattenResults below, which recurses fully.
// The distinction matters for the extractionCount >= 3 heuristic, whose output shape depends
// on which flattener runs.
func (urp *recursiveProcessor) deepFlattenDistributedResults(results []any) []any {
	var flattened []any

	for _, item := range results {
		if itemArray, ok := item.([]any); ok {
			for _, nestedItem := range itemArray {
				if nestedArray, ok := nestedItem.([]any); ok {
					flattened = append(flattened, nestedArray...)
				} else {
					flattened = append(flattened, nestedItem)
				}
			}
		} else {
			// This is a leaf value, add it directly
			flattened = append(flattened, item)
		}
	}

	return flattened
}

// deepFlattenResults recursively flattens nested arrays into a single flat array
// This is used for flat: extraction syntax to completely flatten all nested structures.
// SECURITY: depth-guarded like every other data-driven walk (deepCopyMaxDepth) — past the
// cap deeper levels stay unflattened (fail-open truncation; parse trees cannot reach it
// without violating ParsedJSON.Data()'s no-mutation contract).
func (urp *recursiveProcessor) deepFlattenResults(results []any, flattened *[]any, depth int) {
	if depth > deepCopyMaxDepth {
		return
	}
	for _, result := range results {
		if resultArray, ok := result.([]any); ok {
			// Recursively flatten nested arrays
			urp.deepFlattenResults(resultArray, flattened, depth+1)
		} else {
			// Add non-array items directly
			*flattened = append(*flattened, result)
		}
	}
}

// shouldUseDistributedArrayOp determines if an array op should be distributed
// based on the actual data structure. Optimized with early exit and sampling.
//
// SEMANTIC DISCLOSURE: the heuristic decides by DATA SHAPE, not by path context — a plain
// document whose arrays of arrays all contain objects ([[{"r":1}],[{"r":3}]])
// is indistinguishable here from an extraction result, so a plain index into it is DISTRIBUTED
// (Get("[0]") yields each inner array's element 0, not the first row). This is pinned behavior
// with tests; changing it to context-driven semantics is a v2 consideration.
func (urp *recursiveProcessor) shouldUseDistributedArrayOp(container []any) bool {
	// Distributed ops should ONLY be used for extraction results, not regular nested arrays
	// Regular nested arrays like [[1,2,3], [4,5,6]] should use normal array indexing
	// Extraction results have specific patterns that distinguish them from regular nested arrays

	n := len(container)

	// If the container is empty, no distributed op needed
	if n == 0 {
		return false
	}

	// Fast path: Check for triple-nested pattern (extraction result wrapper)
	// This is the most common extraction result pattern
	if n == 1 {
		if arr, ok := container[0].([]any); ok && len(arr) == 1 {
			if _, ok := arr[0].([]any); ok {
				// This is [[[...]]] pattern - extraction result
				return true
			}
		}
	}

	// Optimization: Only check up to maxCheckElements to avoid O(n) traversal for large arrays
	// Statistical sampling is sufficient for pattern detection. The 20-element window means
	// the distributed-vs-error verdict for arrays >20 elements depends on the FIRST 20 elements'
	// shape — a scalar appearing only after position 19 flips Set's outcome from per-element skip
	// to whole-path error, deterministically per document but position-sensitive. Full O(n)
	// scanning would remove the position sensitivity at trivial cost per element; the sampling
	// window is retained deliberately.
	maxCheckElements := n
	if n > 20 {
		maxCheckElements = 20 // Check at most 20 elements
	}

	// Check if ALL sampled elements are arrays AND ALL contain objects.
	// Every sampled inner array must contain at least one object.
	// This prevents treating [[1,2,3], [4,5,6]] as an extraction result.
	allArrays := true
	allContainObjects := true

	for i := 0; i < maxCheckElements; i++ {
		item := container[i]
		arr, ok := item.([]any)
		if !ok {
			allArrays = false
			break
		}

		// Check if this inner array contains at least one object
		foundObject := false
		maxInnerCheck := len(arr)
		if maxInnerCheck > 10 {
			maxInnerCheck = 10
		}
		for j := 0; j < maxInnerCheck; j++ {
			if _, isObj := arr[j].(map[string]any); isObj {
				foundObject = true
				break
			}
		}
		if !foundObject {
			allContainObjects = false
		}
	}

	// Only use distributed op if ALL elements are arrays AND all contain objects
	return allArrays && allContainObjects
}
