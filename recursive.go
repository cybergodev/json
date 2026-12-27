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
	// arrayExtensionCeiling is the operator's MaxArrayElements policy bound for
	// create-path array extensions (see Processor.arrayExtensionCeiling).
	arrayExtensionCeiling() int
}

// recursiveProcessor implements true recursive processing for all ops
type recursiveProcessor struct {
	provider pathSegmentProvider
	// Fan-out dispatch accounting — carried ONLY by per-operation instances
	// (withDispatchBudget); the shared processor-level instance keeps managed=false and
	// stays concurrency-stateless as before.
	managed        bool
	dispatchBudget int64
}

// maxDispatchCount bounds one operation's TOTAL fan-out dispatches across all segments.
// maxDistributionDepth caps same-segment recursion DEPTH only, so a planted shared-DAG
// value (a legal Go shape under the BY-REFERENCE plant contract) multiplied slot dispatches
// exponentially at legal depth once the boundary walks gained their visited sets. Legitimate
// documents dispatch at most ~tree-size slots — the size/element caps hold that far below
// this line; the cap converts the exponential blast into a bounded ErrDepthLimit error.
const maxDispatchCount = 10_000_000

// newRecursiveProcessor creates a new unified recursive processor. The provider must implement pathSegmentProvider interface.
// Note: *Processor implicitly implements this interface.
func newRecursiveProcessor(provider pathSegmentProvider) *recursiveProcessor {
	return &recursiveProcessor{
		provider: provider,
	}
}

// withDispatchBudget returns a per-operation instance carrying a fresh dispatch budget.
// Call it ONLY at the engine's operation entry funnels (processRecursivelyWithOptions /
// processRecursivelyAtSegmentsWithOptionsBudget): mid-recursion calls must keep the same
// instance, or sibling slots would reset each other's accounting, and concurrent operations
// sharing the processor-level instance would drain each other's budgets.
func (urp *recursiveProcessor) withDispatchBudget() *recursiveProcessor {
	return &recursiveProcessor{provider: urp.provider, managed: true, dispatchBudget: maxDispatchCount}
}

// chargeDispatch accounts one fan-out slot dispatch against the operation budget
// (see maxDispatchCount).
func (urp *recursiveProcessor) chargeDispatch() error {
	if !urp.managed {
		// Zero-value / direct-method instances predate per-op accounting: uncapped.
		return nil
	}
	if urp.dispatchBudget <= 0 {
		return fmt.Errorf("distributed dispatch exceeds maximum count %d (possible shared-reference fan-out in input data): %w", maxDispatchCount, ErrDepthLimit)
	}
	urp.dispatchBudget--
	return nil
}

// processRecursively performs recursive processing for any op
func (urp *recursiveProcessor) processRecursively(data any, path string, op operation, value any) (any, error) {
	return urp.processRecursivelyWithOptions(data, path, op, value, false)
}

// processRecursivelyWithOptions performs recursive processing with path creation options
func (urp *recursiveProcessor) processRecursivelyWithOptions(data any, path string, op operation, value any, createPaths bool) (any, error) {
	// Per-operation instance: the dispatch budget is per-op state (see withDispatchBudget).
	urp = urp.withDispatchBudget()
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
	// maxArrayCreateBudget carries the +1 index→length slack (see its doc).
	budget := int64(maxArrayCreateBudget)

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

// processRecursivelyAtSegmentsWithOptionsBudget is processRecursivelyWithOptions
// with a CALLER-SUPPLIED create-path budget: the SetMultiple loop passes one shared budget
// across all updates so a batch of per-site-legal extensions (each ≤ maxArrayExtension)
// cannot multiply into a gigabyte-scale allocation before the output-size gate fires.
// A nil budget means "charge nothing" (the per-site maxArrayExtension caps still apply) — the single-Set default.
func (urp *recursiveProcessor) processRecursivelyAtSegmentsWithOptionsBudget(data any, path string, op operation, value any, createPaths bool, budget *int64) (any, error) {
	// Per-operation instance: the dispatch budget is per-op state (see withDispatchBudget).
	urp = urp.withDispatchBudget()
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

// runFlatExtractTwoPhase executes the two-phase flow for Get paths whose last flat extract is followed by more segments: phase 1 processes up to and including the flat segment,
// the collected results are flattened, and phase 2 applies the remaining segments to the flattened input.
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
	// The sole caller gates on flatSegmentIndex+1 < len(segments), so postFlatSegments is
	// never empty here; the guard stays defensive (an empty slice falls through to the
	// flattened result below) rather than as a reachable branch.
	postFlatSegments := segments[flatSegmentIndex+1:]
	if len(postFlatSegments) > 0 {
		return urp.processRecursivelyAtSegmentsWithOptions(flattened, postFlatSegments, 0, opGet, value, createPaths, budget)
	}
	return flattened, nil
}

// processRecursivelyAtSegmentsWithOptions recursively processes path segments with path creation options budget is the operation-wide create-path allocation budget in elements,
// shared by pointer across the whole recursion (see processRecursivelyWithOptions).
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
			return urp.handleExtractThenSlice(data, currentSegment, nextSegment, segments, segmentIndex, op, value, createPaths, budget)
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
		// [+]: Set/SetMultiple route through operation_set.go's walker and never reach this
		// arm, but SetFromParsed (the second opSet route into this engine) does — so the
		// friendly branch must cover opSet too, with route-accurate text. The raw %v error
		// would surface the internal enum name ("unsupported segment type: append").
		if currentSegment.Type == internal.AppendSegment {
			if op != opSet {
				return nil, fmt.Errorf("append segment ([+]) is only supported by Set; Get/Delete cannot address an append marker")
			}
			// opSet on this route IS SetFromParsed (the branch exists for it): name the route,
			// not the operation the caller is already using.
			return nil, fmt.Errorf("append segment ([+]) is not supported on the walker route (SetFromParsed); use Set or SetMultiple")
		}
		return nil, fmt.Errorf("unsupported segment type: %v", currentSegment.Type)
	}
}

// maxDistributionDepth caps the same-segment distribution recursion:
// a container distributing ONE path segment across its children
// (map values / array elements) recurses per child with an unchanged segmentIndex,
// so segment-driven path-depth bounds cannot cap it. JSON documents are bounded by the security nesting caps,
// so legitimate data stays far below this limit;
// the cap turns a planted reference cycle (SetFromParsed accepts arbitrary Go values) into an error instead of a fatal,
// unrecoverable stack overflow.
const maxDistributionDepth = 200

// handleArrayIndexSegmentUnified handles array index access segments for all ops. distDepth counts same-segment distribution hops (see maxDistributionDepth).
func (urp *recursiveProcessor) handleArrayIndexSegmentUnified(data any, segment internal.PathSegment, segments []internal.PathSegment, segmentIndex int, isLastSegment bool, op operation, value any, createPaths bool, budget *int64, distDepth int) (any, error) {
	if distDepth > maxDistributionDepth {
		return nil, fmt.Errorf("distributed segment recursion exceeds maximum depth %d (possible reference cycle in input data): %w", maxDistributionDepth, ErrDepthLimit)
	}
	switch container := data.(type) {
	case []any:
		// Determine if this should be a distributed op based on actual data structure
		// A distributed op is needed when we have nested arrays that need individual processing
		shouldUseDistributed := urp.shouldUseDistributedArrayOp(container)

		// PARITY (path-shape gate): distribution serves the COLLECTION routes — a
		// wildcard/extract/slice/recursive/filter segment elsewhere in the path synthesizes
		// the row collection this segment fans across (the compiled navigator distributes
		// such tails itself at its wildcard arm). A PURE property/index path has no such
		// producer, and the former shape-only heuristic fired on plain nested documents
		// (array-of-arrays data): Get returned distributed rows where GetCompiled returned
		// the plain element (g[0] over [[{x:1}],[{x:2}]] → [{x:1},{x:2}] vs [{x:1}]; OOB
		// read → silently [] vs ErrPathNotFound), and SetFromParsed fanned a simple index
		// write across every inner array where Set replaced the outer slot ([[9],[9]] vs
		// [9,…]). Pure paths therefore never distribute — reads follow the navigator (the
		// pinned read-composition contract, TestSliceChain_SetDeleteBracketTailFanOut),
		// writes follow the walker's simple-index semantics (pinned,
		// TestRecursiveProcessor_DistributedArrayIndex). Collection paths keep the
		// distribution below unchanged.
		if shouldUseDistributed && (op != opGet || segmentIndex > 0) && pathHasCollectionSegment(segments) {
			// For distributed ops, apply the index to each element in the container.
			// opGet-only pre-allocation: opSet/opDelete never read `results` (in-place mutation).
			var results []any
			if op == opGet {
				results = make([]any, 0, len(container))
			}
			var errs []error

			// opSet fans one value out to N slots (one per element array): pass the caller's
			// value to the first, a budget-charged deep copy to every later one — see
			// fanOutSlot. Copy failure fails fast.
			for i, item := range container {
				slotValue, serr := fanOutSlot(i, value, budget)
				if serr != nil {
					return nil, serr // fail fast: the budget is exhausted, every remaining slot repeats the error
				}
				// Find the actual target array for distributed op
				targetArray := urp.findTargetArrayForDistributedOp(item, 0)
				if targetArray != nil {
					// Apply index op to this array
					index := internal.NormalizeIndex(segment.Index, len(targetArray))
					if index < 0 || index >= len(targetArray) {
						if op == opGet {
							// DISTRIBUTED DIVERGENCE: OOB reads are SKIPPED here (no error,
							// unlike the non-distributed arm's missing-path error) — which
							// arm runs depends on the data shape via
							// shouldUseDistributedArrayOp.
							continue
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
							targetArray[index] = slotValue
						case opDelete:
							targetArray[index] = deletedMarker
						}
					} else {
						// Recursively process next segment
						result, err := urp.processRecursivelyAtSegmentsWithOptions(targetArray[index], segments, segmentIndex+1, op, slotValue, createPaths, budget)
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
				// Distributed array index ops return the collected results directly. NOTE:
				// errs are DROPPED on this arm (empty-result-with-errors stays quiet), unlike
				// the map-distributed arm's combineErrors below.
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
				// Mid-path extension is unsupported everywhere (dot-walker policy). A TRAILING
				// index gets its own wording: "append with [+] instead" would be false advice —
				// it works on single-array engine paths (a[0][+]) but the distributed wildcard
				// combination is unsupported, and filling-to-index like the single-bracket
				// dot-walker route is impossible here (no parent write-back exists).
				if isLastSegment {
					return nil, fmt.Errorf("array index %d out of bounds (length %d): array extension beyond its current length is not supported on this route", segment.Index, len(container))
				}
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
		// Backward-compat fallback: when the map CONTAINS a numeric-string key equal to the
		// segment index, index syntax addresses that key for EVERY operation — Get reads it,
		// Set writes it, Delete removes it (round-trip parity with the dot-walker route, where
		// the same shape is fully writable). Gated on existence so the DISTRIBUTED semantics
		// below stay untouched for maps without the key (e.g. Set on {"k1":[..],"k2":[..]}
		// still writes index 0 of each array value). Previously the fallback was opGet-only:
		// Set/Delete routed bracket/pointer forms to the distributed arm, so a digit key
		// written via the walker route could not be read back or deleted via the same syntax.
		if val, exists := container[internal.IntToStringFast(segment.Index)]; exists {
			if isLastSegment {
				switch op {
				case opGet:
					return val, nil
				case opSet:
					container[internal.IntToStringFast(segment.Index)] = value
					return value, nil
				case opDelete:
					delete(container, internal.IntToStringFast(segment.Index))
					return nil, nil
				}
			}
			return urp.processRecursivelyAtSegmentsWithOptions(val, segments, segmentIndex+1, op, value, createPaths, budget)
		}

		// Compiled-engine parity: a bracket index over a map WITHOUT the matching
		// numeric-string key no longer distributes the read over the map's values (the
		// former [1]-style artifact) — Get reports the compiled engine's type mismatch.
		// Set/Delete KEEP the per-value fan-out below (a documented write feature: an
		// index write lands in every array-valued entry).
		if op == opGet {
			return nil, internal.NewPathError("", "cannot access index on non-array", internal.ErrTypeMismatch)
		}

		// Apply array index to each map value recursively (Set/Delete fan-out writes).
		// An empty or typed-nil map iterates zero times, which would report SUCCESS while
		// writing NOTHING — the silent-loss class this engine rejects everywhere else
		// (wildcard [*] on an empty object, out-of-range slices, typed-nil property arms).
		// Set must say so explicitly; Delete keeps its idempotent no-op (nothing to remove
		// is success). The typed-nil variant borrows the property arm's "on JSON null"
		// wording so planted-null and empty-container shapes share one error family.
		if op == opSet && len(container) == 0 {
			if isNullJSONContainer(container) {
				return nil, fmt.Errorf("cannot set index [%d] on JSON null", segment.Index)
			}
			return nil, fmt.Errorf("array index [%d] matches no entries in empty object", segment.Index)
		}
		var errs []error

		// Deterministic order: map iteration order is randomized per iteration,
		// so collect values in sorted key order (see sortedMapKeys).
		// opSet fans one value out to N slots (one per map value): pass the caller's
		// value to the first, a budget-charged deep copy to every later one — see
		// fanOutSlot. Copy failure fails fast.
		for i, key := range sortedMapKeys(container) {
			mapValue := container[key]
			slotValue, serr := fanOutSlot(i, value, budget)
			if serr != nil {
				return nil, serr
			}
			// Anti-blast accounting: one dispatch unit per slot (see maxDispatchCount).
			if serr := urp.chargeDispatch(); serr != nil {
				return nil, serr
			}
			if _, err := urp.handleArrayIndexSegmentUnified(mapValue, segment, segments, segmentIndex, isLastSegment, op, slotValue, createPaths, budget, distDepth+1); err != nil {
				// Set/Delete distribution keeps error aggregation: a write that silently
				// lands nowhere is the silent-loss class.
				errs = append(errs, err)
			}
			// opSet/opDelete mutate mapValue (a map/slice header) in place through the shared
			// pointer, so no write-back to container[key] is needed.
		}

		return nil, urp.combineErrors(errs)

	default:
		// Cannot perform array index access on non-array types
		return nil, fmt.Errorf("cannot access array index [%d] on type %T", segment.Index, data)
	}
}

// createContainerForNextSegment synthesizes the container the NEXT segment navigates when createPaths fills a missing key mid-path.
// Shared by the property and extract handlers so wildcard rejection, the memory bound, the
// operator's MaxArrayElements policy ceiling, and budget charging stay single-source.
func (urp *recursiveProcessor) createContainerForNextSegment(nextSegment internal.PathSegment, nextIsLast bool, budget *int64) (any, error) {
	switch nextSegment.Type {
	case internal.ArrayIndexSegment:
		// Final-segment index: pre-size so the store lands at [Index] directly. Mid-path
		// index: create an EMPTY array and let the index navigation reject extension
		// with the shared mid-path message — pre-sizing here would fill nil holes
		// that surface one segment later as "cannot access property 'x' on type <nil>",
		// while the dot-walker policy (same CreatePaths request) errors at the index
		// itself with the actionable "append with [+] instead" text.
		if nextIsLast {
			// SECURITY: bound the RAW index BEFORE Index+1 — the canonical token
			// 2147483647 parses on 32-bit, where the addition wraps to MinInt32 and the
			// <0 rewrite below masks it to size 1, silently dodging the bound. Negative
			// indices keep the from-end rewrite; the requiredSize check below is
			// defense-in-depth for the 64-bit boundary.
			if nextSegment.Index > maxArrayExtension {
				return nil, errExtensionExceeded("create_path", "array index", nextSegment.Index, "")
			}
			requiredSize := nextSegment.Index + 1
			if requiredSize < 0 {
				requiredSize = 1
			}
			// SECURITY: bound memory amplification from a user-supplied index. BOUND is
			// maxArrayExtension+1 — the index→length conversion (requiredLen = Index+1)
			// makes index maxArrayExtension a length of maxArrayExtension+1, the same
			// per-site cap the walker's extendParentArrayContainer applies; binding at
			// maxArrayExtension here made the verdict route-dependent (a[1000000] passed
			// on the walker while items[0].x[1000000] failed on the engine).
			if requiredSize > maxArrayExtension+1 {
				return nil, errExtensionExceeded("create_path", "array index", nextSegment.Index, "")
			}
			// POLICY BOUND: the walker twin (extendParentArrayContainer) rejects extensions
			// beyond the operator's MaxArrayElements; apply the same ceiling here so neither
			// route synthesizes an array the input-validation gate would refuse to read back.
			if ceiling := urp.provider.arrayExtensionCeiling(); requiredSize > ceiling {
				return nil, errExtensionOverConfig("create_path", "array extension to", requiredSize, ceiling)
			}
			// SECURITY: charge the operation-wide budget — the per-call cap above bounds
			// ONE allocation; distributed paths repeat it per element.
			if err := reserveCreateBudget(budget, int64(requiredSize)); err != nil {
				return nil, err
			}
			return make([]any, requiredSize), nil
		}
		return make([]any, 0), nil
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
		// POLICY BOUND: see the ArrayIndexSegment arm above.
		if ceiling := urp.provider.arrayExtensionCeiling(); requiredSize > ceiling {
			return nil, errExtensionOverConfig("create_path", "array slice extension to", requiredSize, ceiling)
		}
		// SECURITY: charge the operation-wide budget.
		if err := reserveCreateBudget(budget, int64(requiredSize)); err != nil {
			return nil, err
		}
		return make([]any, requiredSize), nil
	case internal.AppendSegment:
		// [+]'s next-segment container: mirror the walker twin (operation_set.go), which
		// creates []any for the same case. Unreachable today — the engine rejects an
		// AppendSegment one hop later (processRecursivelyWithOptions's default arm) — but
		// the explicit array keeps a future route change from synthesizing a map where
		// an array is meant.
		return make([]any, 0), nil
	default:
		if nextSegment.Type == internal.WildcardSegment {
			// A wildcard iterates an EXISTING container; synthesizing one here yielded
			// an empty map, dropped the value, and reported success ("a.b[*]"
			// against a missing b). Same explicit-rejection policy
			// as the multi-field tail guard.
			return nil, fmt.Errorf("cannot create missing path for wildcard segment '*': the target container must already exist")
		}
		return make(map[string]any), nil
	}
}

// handlePropertySegmentUnified handles property access segments for all ops. distDepth counts same-segment distribution hops (see maxDistributionDepth).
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
				// A typed-nil map reaching this arm (e.g. a null-ROOT tree handed to
				// SetFromParsed) has no writable parent to materialize into — reject with
				// the walker route's wording instead of panicking on the nil-map assignment.
				if container == nil {
					return nil, fmt.Errorf("cannot set property '%s' on JSON null: %w", segment.Key, ErrTypeMismatch)
				}
				container[segment.Key] = value
				return value, nil
			case opDelete:
				delete(container, segment.Key)
				return nil, nil
			}
		}

		// Recursively process next segment
		if nextValue, exists := container[segment.Key]; exists {
			// exists-but-null (JSON null / typed-nil container) materializes for opSet:
			// the FromParsed deep copy used to rewrite planted nulls into empty containers,
			// so writes through them succeeded; the copy now preserves null (typed-nil is
			// JSON null by the containerIsMap contract), so the engine materializes the
			// container at the PARENT instead — same external write contract, while reads
			// (opGet) still see null. No createPaths gate: the key exists, matching the
			// existing-container set contract below.
			if op == opSet && isNullJSONContainer(nextValue) {
				newContainer, err := urp.createContainerForNextSegment(segments[segmentIndex+1], segmentIndex+2 == len(segments), budget)
				if err != nil {
					return nil, err
				}
				container[segment.Key] = newContainer
				return urp.processRecursivelyAtSegmentsWithOptions(newContainer, segments, segmentIndex+1, op, value, createPaths, budget)
			}
			return urp.processRecursivelyAtSegmentsWithOptions(nextValue, segments, segmentIndex+1, op, value, createPaths, budget)
		}

		// Handle path creation for Set ops
		if op == opSet && createPaths {
			// A typed-nil map can reach this frame through the non-map descents (array index,
			// digit key, wildcard, slice — none run the exists-branch materialization above),
			// e.g. a planted []any{map[string]any(nil)}. Writing the created container into a
			// nil map panics; reject with the terminal arm's wording (same write-through-null
			// contract: reads still see null, sets through null error).
			if container == nil {
				return nil, fmt.Errorf("cannot set property '%s' on JSON null: %w", segment.Key, ErrTypeMismatch)
			}
			newContainer, err := urp.createContainerForNextSegment(segments[segmentIndex+1], segmentIndex+2 == len(segments), budget)
			if err != nil {
				return nil, err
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
		// A typed-nil slice is JSON null, not an empty container: a Set through it would
		// iterate zero elements and report silent success (the silent-loss class). Reject
		// with the map-null wording; Delete stays the idempotent no-op both null shapes
		// share.
		if container == nil && op == opSet {
			return nil, fmt.Errorf("cannot set property '%s' on JSON null: %w", segment.Key, ErrTypeMismatch)
		}
		// A non-nil EMPTY array iterates zero elements — same silent-loss class as the
		// index-over-empty-map guard: Set must say so explicitly, Delete keeps its
		// idempotent no-op.
		if op == opSet && len(container) == 0 {
			return nil, fmt.Errorf("property '%s' matches no elements in empty array", segment.Key)
		}
		// Compiled-engine parity: a property segment over an ARRAY no longer distributes
		// the read across elements (the former broadcast/collect — positional collection
		// for object elements, [null,null,null] for scalars) — Get reports the compiled
		// engine's type mismatch, and under a wildcard the failing array element is then
		// SKIPPED by the descent rule instead of broadcasting. Set/Delete KEEP the
		// fan-out write distribution below (a documented write feature: arr.key = value
		// lands in every element).
		if op == opGet {
			return nil, internal.NewPathError(segment.Key, "cannot access property on non-object", internal.ErrTypeMismatch)
		}
		// Apply property write access to each array element recursively.
		// opSet fans one value out to N slots (one per element): pass the caller's value
		// to the first, a budget-charged deep copy to every later one — see fanOutSlot.
		// Copy failure fails fast.
		var errs []error
		for i, item := range container {
			slotValue, serr := fanOutSlot(i, value, budget)
			if serr != nil {
				return nil, serr
			}
			// Anti-blast accounting: one dispatch unit per slot (see maxDispatchCount).
			if serr := urp.chargeDispatch(); serr != nil {
				return nil, serr
			}
			if _, err := urp.handlePropertySegmentUnified(item, segment, segments, segmentIndex, isLastSegment, op, slotValue, createPaths, budget, distDepth+1); err != nil {
				errs = append(errs, err)
			}
			// opSet/opDelete mutate item's nested containers in place via shared
			// pointers; the range copy already aliases container[i], so no write-back.
		}

		return nil, urp.combineErrors(errs)

	default:
		if op == opGet {
			// Compiled-engine parity: a property segment over a non-container descends
			// nowhere — descent through JSON null reports ErrPathNotFound ("nil value in
			// path"), any other non-container reports ErrTypeMismatch, both with the
			// compiled engine's exact verdicts. The former (nil, nil) tolerance is gone;
			// the wildcard loops materialize positional NIL SLOTS for primitive elements
			// themselves (nilSlotForScalar parity), so distribution no longer leans on
			// this tolerance.
			if data == nil {
				return nil, internal.NewPathError(segment.Key, "nil value in path", internal.ErrPathNotFound)
			}
			return nil, internal.NewPathError(segment.Key, "cannot access property on non-object", internal.ErrTypeMismatch)
		}
		return nil, fmt.Errorf("cannot access property '%s' on type %T", segment.Key, data)
	}
}

// reserveCreateBudget charges n elements against the operation's create-path allocation budget and returns ErrSizeLimit once exhausted.
// budget is shared by pointer across one operation's entire recursion (each concurrent operation carries its own),
// so plain dereference is race-free.
func reserveCreateBudget(budget *int64, n int64) error {
	if budget == nil || n <= 0 {
		return nil
	}
	*budget -= n
	if *budget < 0 {
		return &JsonsError{
			Op:      "create_path",
			Message: fmt.Sprintf("aggregated create-path allocation exceeds the operation budget (%d elements)", maxArrayCreateBudget),
			Err:     ErrSizeLimit,
		}
	}
	return nil
}

// fanOutSlotCopy deep-copies value for one additional fan-out slot,
// charging the copy's estimated size against the operation's create-path budget (one element per 64 estimated bytes, from the same bounded walk the cache admission gate uses).
// A fan-out that stored ONE caller container reference in every slot would let a later targeted write (e.g. the next SetMultiple entry) mutate every other slot through the shared backing.
// Immutable primitives are their own deep copy — returned as-is with no allocation and no charge,
// so a scalar fill at the maxArrayExtension boundary stays within the budget it always had.
// The first slot of a fan-out stores the caller's value by reference (single-slot Set convention).
func fanOutSlotCopy(value any, budget *int64) (any, error) {
	if isImmutablePrimitive(value) {
		return value, nil
	}
	if budget != nil {
		if err := reserveCreateBudget(budget, int64(internal.EstimateValueBytes(value)/64+1)); err != nil {
			return nil, err
		}
	}
	return deepCopyValueWithDepth(value, 0)
}

// fanOutSlot returns the value for slot slotIdx of a fan-out write: slot 0 is the caller's
// live reference (the single-slot Set convention), every later slot a budget-charged deep
// copy (fanOutSlotCopy). The slot-index form replaces the per-site flag idioms (firstWrite
// / chargeComputed / i > 0) whose hand copies drifted once already — one function owns the
// WHICH-SLOT-GETS-WHAT semantics while each site keeps its own loop and write shape.
// A copy failure fails fast (the budget is exhausted; every remaining slot would repeat
// the same error).
// INVARIANT the sites rely on: only opSet arms pass a non-nil value — Get/Delete descent
// arms pass value=nil, and fanOutSlot(nil) is a no-charge passthrough
// (isImmutablePrimitive), which is why the per-site op==opSet guards could be dropped.
func fanOutSlot(slotIdx int, value any, budget *int64) (any, error) {
	if slotIdx == 0 {
		return value, nil
	}
	return fanOutSlotCopy(value, budget)
}

// sliceSegmentIndices returns the array indices that the given slice segment resolves to on container,
// honoring start/end/step — including negative step (reverse slices such as [::-1]).
// Shared by the opSet and opDelete last-segment handlers in handleArraySliceSegmentUnified so neither hand-rolls a step-direction-dependent loop: a plain `for i := start;
// i < end; i += step` only handles positive step and panics on negative step (i decrements below 0 and indexes container[-1]).
// startVal/endVal are used only when the segment explicitly carries start/end;
// omitted fields stay nil and PerformArraySliceIndices' direction-aware defaults take over.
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

// buildSlicePtrs assembles the start/end/step pointer triple for the PerformArraySlice family
// from a caller-resolved start/end baseline:
// a pointer is set only when the segment explicitly carries the field,
// and step gets its own copy of segment.Step when present. Unlike sliceSegmentIndices,
// step 0 is NOT normalized here — the Get-side slice paths pass it through and the slice helpers yield an empty result (the parser rejects [a:b:0] anyway).
// sliceBounds resolves the absolute [start, end) baseline for a slice segment: HasStart/HasEnd fall back to [0, containerLen].
// The three call sites (distributed slices, non-distributed slices, extract-then-slice) previously hand-copied this pattern.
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

// handleArraySliceSegmentUnified handles array slice segments for all ops. distDepth counts same-segment distribution hops (see maxDistributionDepth).
func (urp *recursiveProcessor) handleArraySliceSegmentUnified(data any, segment internal.PathSegment, segments []internal.PathSegment, segmentIndex int, isLastSegment bool, op operation, value any, createPaths bool, budget *int64, distDepth int) (any, error) {
	if distDepth > maxDistributionDepth {
		return nil, fmt.Errorf("distributed segment recursion exceeds maximum depth %d (possible reference cycle in input data): %w", maxDistributionDepth, ErrDepthLimit)
	}
	switch container := data.(type) {
	case []any:
		// Check if this should be a distributed op
		shouldUseDistributed := urp.shouldUseDistributedArrayOp(container)

		if shouldUseDistributed {
			// Distributed slice op - apply slice to each array element.
			// opGet-only pre-allocation: opSet/opDelete never read `results` (in-place mutation).
			var results []any
			if op == opGet {
				results = make([]any, 0, len(container))
			}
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

			// COLLECTED-RESULTS contract — the canonical statement for the distributed-Get
			// family (this arm, the wildcard descent loops, and the slice arm's extract
			// tails): per-element misses/OOB/type failures are skipped (the data that
			// matched is the result), so an all-fail distribution returns the EMPTY
			// collection with nil error — NOT the single-path ErrPathNotFound contract.
			// An empty container (nothing to distribute over) returns the same non-nil
			// empty slice. Set/Delete distribution keeps error aggregation: a write that
			// silently lands nowhere is the silent-loss class, a read is not. (The
			// wildcard tolerance is load-bearing for Delete's batch pre-check.)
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
				// An empty index set (start beyond the array, or a range that clamps to
				// nothing) would otherwise return success while writing NOTHING — silent
				// data loss on the SetFromParsed path, which always reaches this engine.
				// Error explicitly instead, matching the out-of-range slice arm above.
				indices := sliceSegmentIndices(container, segment, startVal, endVal)
				if len(indices) == 0 {
					return nil, fmt.Errorf("array slice [%d:%d] matches no elements in array of length %d", startVal, endVal, len(container))
				}
				// Slot independence: the first written slot stores the caller's value by
				// reference, every later slot a budget-charged deep copy (fanOutSlot).
				for n, i := range indices {
					slot, serr := fanOutSlot(n, value, budget)
					if serr != nil {
						return nil, serr
					}
					container[i] = slot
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
			// opSet through a slice matching no elements would otherwise report success
			// while writing NOTHING — same silent-loss contract as the terminal slice arm.
			if op == opSet {
				return nil, fmt.Errorf("array slice [%d:%d] matches no elements in array of length %d", startVal, endVal, len(container))
			}
			// opGet early-returns the empty slice only when nothing navigates it: the
			// terminal slice itself, or an extract tail (the per-element distribution
			// below matches no elements either way). A bracket/wildcard/property tail
			// NAVIGATES the empty slice (compiled parity) — an OOB index reports
			// ErrPathNotFound, a wildcard/property yields its own empty/type verdict.
			if len(segments) <= segmentIndex+1 || segments[segmentIndex+1].Type == internal.ExtractSegment {
				return []any{}, nil
			}
		}

		// Segment composition after a slice. Get: an index, slice, wildcard, or property
		// tail navigates the SLICED ARRAY itself — the Python/compiled-engine reading
		// (list[:][0] = first element of the slice, list[:][*] = the slice's elements,
		// list[0:2].name on the slice = the compiled engine's type mismatch; the
		// per-element read lives on list[0:2][*].name). Extract tails keep the
		// per-element distribution (Get-exclusive syntax, no compiled counterpart), and
		// the distributed arm above keeps its own extraction-shaped composition.
		// Set/Delete: every tail that descends (property, extract, index, slice,
		// wildcard) fans out over the SLICED ELEMENTS below — each element shares the
		// container's backing array, so an in-bounds index/slice/wildcard write lands
		// in place in the original document (the documented fan-out write feature,
		// e.g. arr[0:2].name = value lands in each element). An out-of-bounds tail
		// index is rejected by the index arm — extension has no parent write-back on
		// this route — so no write is ever silently dropped.
		if len(segments) > segmentIndex+1 {
			if op == opGet {
				switch segments[segmentIndex+1].Type {
				case internal.ArrayIndexSegment, internal.ArraySliceSegment, internal.WildcardSegment, internal.PropertySegment:
					return urp.processRecursivelyAtSegmentsWithOptions(slicedContainer, segments, segmentIndex+1, op, value, createPaths, budget)
				}
			}
		}

		// Process remaining segments on each sliced element.
		// opGet-only pre-allocation: opSet/opDelete never read `results` (in-place mutation).
		var results []any
		if op == opGet {
			results = make([]any, 0, len(slicedContainer))
		}
		var errs []error

		// opSet fans one value out to N slots (one per sliced element): pass the caller's
		// value to the first, a budget-charged deep copy to every later one — see
		// fanOutSlot. Copy failure fails fast (the budget is exhausted; every remaining
		// slot would repeat the same error).
		for i, item := range slicedContainer {
			slotValue, serr := fanOutSlot(i, value, budget)
			if serr != nil {
				return nil, serr
			}
			result, err := urp.processRecursivelyAtSegmentsWithOptions(item, segments, segmentIndex+1, op, slotValue, createPaths, budget)
			if err != nil {
				errs = append(errs, err)
				continue
			}

			if op == opGet {
				// Keep nil results: an explicit JSON null is a real value.
				// Missing/not-applicable elements are skipped above via err.
				results = append(results, result)
			}
			// slicedContainer is a FRESH backing (PerformArraySlice always make+copies), so slot
			// replacement would be lost without write-back — no write-back is needed only because
			// every tail op mutates pointer-typed elements (maps / inner-slice backings, which
			// the header copy shares) and no tail op replaces a slicedContainer slot.
		}

		// COLLECTED-RESULTS contract (family rule — canonical statement on the distributed
		// index arm above): partial-fail keeps the collected results, all-fail returns the empty
		// collection with nil error — distributed reads are collection semantics,
		// NOT the single-path ErrPathNotFound contract.
		if op == opGet {
			return results, nil
		}

		return nil, urp.combineErrors(errs)

	case map[string]any:
		// Compiled-engine parity: a slice over a MAP no longer distributes the read
		// across the map's values — Get reports the compiled engine's type mismatch.
		// Set/Delete KEEP the per-value fan-out below (documented write distribution).
		if op == opGet {
			return nil, internal.NewPathError("", "cannot slice non-array", internal.ErrTypeMismatch)
		}

		// Apply array slice to each map value recursively.
		// opGet-only pre-allocation: opSet/opDelete never read `results` (in-place mutation).
		var results []any
		if op == opGet {
			results = make([]any, 0, len(container))
		}
		var errs []error

		// An EMPTY map iterates zero entries: same silent-loss class as the
		// index-over-empty-map guard — Set must say so explicitly, Delete keeps its
		// idempotent no-op. sliceBounds normalizes the raw segment fields (a bare [:]
		// carries zero values) so the text matches the sibling []any arm's shape.
		if op == opSet && len(container) == 0 {
			startVal, endVal := sliceBounds(segment, 0)
			return nil, fmt.Errorf("array slice [%d:%d] matches no entries in empty object", startVal, endVal)
		}

		// Deterministic order: collect values in sorted key order (see sortedMapKeys).
		// opSet fans one value out to N slots (one per map value): pass the caller's
		// value to the first, a budget-charged deep copy to every later one — see
		// fanOutSlot. Copy failure fails fast.
		for i, key := range sortedMapKeys(container) {
			mapValue := container[key]
			slotValue, serr := fanOutSlot(i, value, budget)
			if serr != nil {
				return nil, serr
			}
			// Anti-blast accounting: one dispatch unit per slot (see maxDispatchCount).
			if serr := urp.chargeDispatch(); serr != nil {
				return nil, serr
			}
			result, err := urp.handleArraySliceSegmentUnified(mapValue, segment, segments, segmentIndex, isLastSegment, op, slotValue, createPaths, budget, distDepth+1)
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

		// COLLECTED-RESULTS contract (family rule — canonical statement on the distributed
		// index arm above): partial-fail keeps the collected results, all-fail returns the empty
		// collection with nil error — distributed reads are collection semantics,
		// NOT the single-path ErrPathNotFound contract.
		if op == opGet {
			return results, nil
		}

		return nil, urp.combineErrors(errs)

	default:
		if op == opGet {
			// Compiled-engine parity: descent through JSON null reports ErrPathNotFound,
			// any other non-container reports ErrTypeMismatch (exact compiled verdicts;
			// the former (nil, nil) slice tolerance is gone).
			if data == nil {
				return nil, internal.NewPathError("", "nil value in path", internal.ErrPathNotFound)
			}
			return nil, internal.NewPathError("", "cannot slice non-array", internal.ErrTypeMismatch)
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
		// A typed-nil slice is JSON null, not an empty container: a Set through it would
		// iterate zero elements and report silent success (the silent-loss class). Reject
		// with the shared null wording; Delete stays the idempotent no-op, Get keeps the
		// empty-collection family contract.
		if container == nil && op == opSet {
			return nil, fmt.Errorf("cannot set property '%s' on JSON null: %w", actualKey, ErrTypeMismatch)
		}
		// A non-nil EMPTY array iterates zero elements — same silent-loss class as the
		// index-over-empty-map guard: Set must say so explicitly, Delete keeps its
		// idempotent no-op.
		if op == opSet && len(container) == 0 {
			return nil, fmt.Errorf("property '%s' matches no elements in empty array", actualKey)
		}
		// Extract from each array element.
		// opGet-only pre-allocation: opSet/opDelete never read `results` (in-place mutation).
		var results []any
		if op == opGet {
			results = make([]any, 0, len(container))
		}
		var errs []error

		// opSet fans one value out to N slots (one per element map): pass the caller's value
		// to the first, a budget-charged deep copy to every later one — the terminal write
		// AND the non-last recursion below both use slotValue. See fanOutSlot. Copy failure
		// fails fast (the budget is exhausted; every remaining slot would repeat the same
		// error).
		for i, item := range container {
			slotValue, serr := fanOutSlot(i, value, budget)
			if serr != nil {
				return nil, serr
			}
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
						// A typed-nil map element (planted JSON null) has no writable frame —
						// reject into errs like every other per-element failure instead of
						// panicking on the nil-map assignment.
						if itemMap == nil {
							errs = append(errs, fmt.Errorf("cannot set property '%s' on JSON null: %w", actualKey, ErrTypeMismatch))
							break
						}
						itemMap[actualKey] = slotValue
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

							// Check if there are more extraction segments after this one.
							// segIdx, not i: the name would shadow the outer range variable
							// (this container's element index), and a future reference to
							// container[i] after this block would silently read the wrong one.
							for segIdx := nextSegmentIndex; segIdx < len(segments); segIdx++ {
								if segments[segIdx].Type == internal.ExtractSegment {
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
							_, err := urp.processRecursivelyAtSegmentsWithOptions(extractedValue, segments, segmentIndex+1, op, slotValue, createPaths, budget)
							if err != nil {
								errs = append(errs, err)
								continue
							}
							// opSet mutates itemMap (item) in place via the shared
							// map pointer, so no write-back to container[i] is needed.
						}
					} else if op == opSet {
						// Missing extract field on a Set: create (with createPaths) or fail
						// loudly — the same silent-loss policy as the map branch below. itemMap
						// is the live map inside container, so no write-back is needed.
						if !createPaths {
							errs = append(errs, fmt.Errorf("path not found: %s: %w", actualKey, ErrPathNotFound))
							continue
						}
						newContainer, cerr := urp.createContainerForNextSegment(segments[segmentIndex+1], segmentIndex+2 == len(segments), budget)
						if cerr != nil {
							errs = append(errs, cerr)
							continue
						}
						// Same typed-nil guard as the terminal arm above: a planted JSON null
						// element has no writable frame; reject instead of panicking.
						if itemMap == nil {
							errs = append(errs, fmt.Errorf("cannot set property '%s' on JSON null: %w", actualKey, ErrTypeMismatch))
							continue
						}
						itemMap[actualKey] = newContainer
						if _, err := urp.processRecursivelyAtSegmentsWithOptions(newContainer, segments, segmentIndex+1, op, slotValue, createPaths, budget); err != nil {
							errs = append(errs, err)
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
					// (the branch above already proved the next segment is an array index —
					// the former re-check here was tautological)
					if resultArray, ok := result.([]any); ok {
						return urp.deepFlattenDistributedResults(resultArray), nil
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
			// len(segments) > 0 is guaranteed — the engine rejects empty segment lists
			// earlier.
			if len(results) > 0 {
				lastSegment := segments[len(segments)-1]
				if lastSegment.Type == internal.ArrayIndexSegment {
					// Count extraction segments to determine if deep flattening is needed
					extractionCount := 0
					for _, seg := range segments {
						if seg.Type == internal.ExtractSegment {
							extractionCount++
						}
					}

					// SHAPE HEURISTIC (documented): deep flattening applies ONLY when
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
				// Same typed-nil guard as the property arm's terminal: a planted JSON null
				// map has no writable frame — reject with the shared wording instead of
				// panicking on the nil-map assignment.
				if container == nil {
					return nil, fmt.Errorf("cannot set property '%s' on JSON null: %w", actualKey, ErrTypeMismatch)
				}
				container[actualKey] = value
				return value, nil
			case opDelete:
				delete(container, actualKey)
				return nil, nil
			}
		}

		// Recursively process extracted value
		if extractedValue, exists := container[actualKey]; exists {
			// exists-but-null materializes for opSet on this extract-tail route: SetFromParsed's
			// write-through-null SEMANTIC NOTE covers the extract syntax. AUDIT-003 disclosure:
			// this is a ROUTE SPLIT, not a uniform contract — the WALKER property/index routes
			// REJECT the identical exists-but-null shape with a type error (see Set's
			// write-through-null divergence note), while the ENGINE (FromParsed route)
			// materializes at BOTH the property arm (see handlePropertySegmentUnified's
			// mid-path create branch) and the collection-tail routes (wildcard fan-out,
			// this extract form).
			if op == opSet && isNullJSONContainer(extractedValue) {
				newContainer, cerr := urp.createContainerForNextSegment(segments[segmentIndex+1], segmentIndex+2 == len(segments), budget)
				if cerr != nil {
					return nil, cerr
				}
				container[actualKey] = newContainer
				return urp.processRecursivelyAtSegmentsWithOptions(newContainer, segments, segmentIndex+1, op, value, createPaths, budget)
			}
			return urp.processRecursivelyAtSegmentsWithOptions(extractedValue, segments, segmentIndex+1, op, value, createPaths, budget)
		}

		// Missing extract field on a Set: create (with createPaths) or fail loudly — the same
		// silent-loss policy as the property handler (a silent success here would report a
		// write that never landed, e.g. "a{b}[0]" against {"a":{}}). Delete stays idempotent
		// and Get stays tolerant, matching the terminal-extract arms above.
		// AUDIT-003 DISCLOSURE (Get arm below): the tolerant Get miss returns (nil, nil)
		// WITHOUT running the remaining segments — a{nope}[0] answers nil with no error,
		// indistinguishable from a real JSON null at that path, while the property arm's
		// equivalent miss (a.nope[0]) errors and the array-input extract form yields an
		// empty collection. This is the deliberate Get-tolerant posture for the extract
		// form, not an executed tail on a defined empty result.
		if op == opSet {
			if !createPaths {
				return nil, fmt.Errorf("path not found: %s: %w", actualKey, ErrPathNotFound)
			}
			// Same typed-nil guard as the property arm's mid-path createPaths branch: the
			// missing-key frame on a planted JSON null map has nothing to write into.
			if container == nil {
				return nil, fmt.Errorf("cannot set property '%s' on JSON null: %w", actualKey, ErrTypeMismatch)
			}
			newContainer, err := urp.createContainerForNextSegment(segments[segmentIndex+1], segmentIndex+2 == len(segments), budget)
			if err != nil {
				return nil, err
			}
			container[actualKey] = newContainer
			return urp.processRecursivelyAtSegmentsWithOptions(newContainer, segments, segmentIndex+1, op, value, createPaths, budget)
		}

		return nil, nil

	default:
		if op == opGet {
			return nil, nil // Cannot extract from non-object/array
		}
		return nil, fmt.Errorf("cannot extract from type %T", data)
	}
}

// handleMultiFieldExtractSegment handles multi-field extraction (e.g., {id,name}) Returns a new object (or array of objects) containing only the specified fields.
// Note: isFlat is unused for multi-field extraction as flattening doesn't apply when extracting multiple fields into an object (only applicable to single-field extraction).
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
	// (idempotent), consistent with single-field extract delete in handleExtractSegmentUnified's
	// opDelete branch.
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
			// A typed-nil slice container is JSON null: a Set through it would iterate zero
			// elements and report silent success — reject with the shared null wording.
			if container == nil {
				return nil, fmt.Errorf("cannot set fields on JSON null: %w", ErrTypeMismatch)
			}
			// A non-nil EMPTY array iterates zero elements — same silent-loss class; Set
			// must say so explicitly (the Delete branch keeps its idempotent no-op above).
			if len(container) == 0 {
				return nil, fmt.Errorf("multi-field extract matches no elements in empty array")
			}
			// Slot independence: the first element stores the caller's field values by
			// reference, later elements get budget-charged deep copies (fanOutSlot — the
			// slot ordinal is the ELEMENT index, so the first element's every field keeps
			// its live reference).
			// A typed-nil map element (planted JSON null) has no writable frame — reject
			// into errs like every other per-element failure; non-object elements keep
			// their silent skip (distribution parity).
			var errs []error
			for j, item := range container {
				itemMap, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if itemMap == nil {
					errs = append(errs, fmt.Errorf("cannot set fields on JSON null element: %w", ErrTypeMismatch))
					continue
				}
				for _, f := range fields {
					if v, exists := valueMap[f]; exists {
						slot, serr := fanOutSlot(j, v, budget)
						if serr != nil {
							return nil, serr
						}
						itemMap[f] = slot
					}
				}
			}
			return nil, urp.combineErrors(errs)
		case map[string]any:
			// Same typed-nil guard as the single-field extract map arms: a planted JSON
			// null map has no writable frame.
			if container == nil {
				return nil, fmt.Errorf("cannot set fields on JSON null: %w", ErrTypeMismatch)
			}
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

		// If not last segment, continue processing — ALWAYS, including on an empty
		// extraction: the map branch below runs the tail on its empty extraction (a trailing
		// segment still surfaces its verdict), and the former len(results) > 0 guard dropped
		// the tail only on array input — same shape, container-dependent tail semantics
		// (AUDIT-003 alignment). The tail's collection semantics define the result: an
		// executed tail over an empty extraction yields the tail's own empty verdict instead
		// of the silent pre-tail [].
		if !isLastSegment {
			return urp.processRecursivelyAtSegmentsWithOptions(results, segments, segmentIndex+1, op, value, createPaths, budget)
		}

		return results, nil

	case map[string]any:
		extracted := urp.extractMultipleFieldsFromMap(container, fields)
		if extracted == nil {
			// All fields missing (or nothing to extract): return an EMPTY extraction result —
			// the []any branch above yields a non-nil empty slice for the equivalent shape, and
			// a silent (nil, nil) here is indistinguishable from a real JSON null downstream.
			// A trailing segment still runs, so "obj{y,z}.x" surfaces the tail's
			// ErrPathNotFound instead of silently dropping it (mirrors the non-empty recursion
			// below; Set/Delete reject the tail shape outright).
			extracted = map[string]any{}
			if !isLastSegment {
				return urp.processRecursivelyAtSegmentsWithOptions(extracted, segments, segmentIndex+1, op, value, createPaths, budget)
			}
			return extracted, nil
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

// extractMultipleFieldsFromMap extracts specified fields from a map Returns a new map containing only the specified fields that exist in the source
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
func (urp *recursiveProcessor) handleExtractThenSlice(data any, extractSegment, sliceSegment internal.PathSegment, segments []internal.PathSegment, segmentIndex int, op operation, value any, createPaths bool, budget *int64) (any, error) {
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
		return urp.handleExtractThenSliceDelete(data, extractSegment, sliceSegment)
	}
	// For Set ops, apply the slice assignment to each extracted array
	// individually (mirroring Delete): processRecursively ignores the return
	// value for Set, so reusing the Get-style extract+slice logic would
	// write nothing and leave the document unchanged.
	if op == opSet {
		return urp.handleExtractThenSliceSet(data, extractSegment, sliceSegment, value, createPaths, budget)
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

// handleExtractThenSliceApply walks the {extract} targets and applies applyTo to each extracted []any,
// writing the array back to its map. Shared by the Set and Delete wrappers so container walking,
// the exists/non-array gating, and write-back stay single-source. onMissing (Set only) handles a MISSING extract field;
// nil keeps Delete idempotent.
func (urp *recursiveProcessor) handleExtractThenSliceApply(data any, extractSegment internal.PathSegment, applyTo func(arr []any), onMissing func(itemMap map[string]any) error) (any, error) {
	switch container := data.(type) {
	case []any:
		var errs []error
		for _, item := range container {
			if itemMap, ok := item.(map[string]any); ok {
				if extractedValue, exists := itemMap[extractSegment.Key]; exists {
					if extractedArray, isArray := extractedValue.([]any); isArray {
						applyTo(extractedArray)
						itemMap[extractSegment.Key] = extractedArray
					}
				} else if onMissing != nil {
					if err := onMissing(itemMap); err != nil {
						errs = append(errs, err)
					}
				}
			}
		}
		if len(errs) > 0 {
			return nil, urp.combineErrors(errs)
		}
		return nil, nil
	case map[string]any:
		if extractedValue, exists := container[extractSegment.Key]; exists {
			if extractedArray, isArray := extractedValue.([]any); isArray {
				applyTo(extractedArray)
				container[extractSegment.Key] = extractedArray
			}
		} else if onMissing != nil {
			return nil, onMissing(container)
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("cannot extract from type %T", data)
	}
}

// handleExtractThenSliceSet handles Set ops for {extract}[slice] patterns by applying the slice assignment to each extracted array individually.
// The value is written to every index the slice resolves to, honoring step direction including reverse ([::-1]).
// A MISSING extract field is created (with createPaths, mirroring the property handler's slice pre-sizing) or fails loudly;
// an existing NON-ARRAY field stays skipped (pinned tolerance).
func (urp *recursiveProcessor) handleExtractThenSliceSet(data any, extractSegment, sliceSegment internal.PathSegment, value any, createPaths bool, budget *int64) (any, error) {
	// Slot independence across the whole fan-out: applyTo runs once per extracted array and
	// once per slice index within it — the FIRST write overall stores the caller's value by
	// reference, every later write a budget-charged deep copy (fanOutSlot). The slot index
	// is a counter across applyTo invocations. applyTo has no error channel, so a copy
	// failure is captured and surfaced after the apply pass; writes stop at the first
	// failure (the tree is discarded on error anyway).
	copyErr := error(nil)
	slotIdx := 0
	// Silent-loss guards (Set wrapper only — Delete keeps its idempotent no-op below):
	// (1) an EMPTY container array gives the apply pass zero targets and would report
	// success while writing NOTHING — the class the engine rejects on every other Set
	// fan-out (extract-over-empty-array guard among them);
	// (2) an element whose extracted array is empty, or a slice range that clamps to
	// nothing, writes nothing for that element — mirror the terminal slice-Set arm's
	// "matches no elements" contract instead of skipping silently.
	if arr, ok := data.([]any); ok && len(arr) == 0 {
		return nil, fmt.Errorf("extract '%s' matches no elements in empty array", extractSegment.Key)
	}
	applyTo := func(arr []any) {
		if copyErr != nil {
			return
		}
		startVal := sliceSegment.Index // valid only when HasStart
		endVal := sliceSegment.End     // valid only when HasEnd
		indices := sliceSegmentIndices(arr, sliceSegment, startVal, endVal)
		if len(indices) == 0 {
			copyErr = fmt.Errorf("array slice [%d:%d] matches no elements in array of length %d", startVal, endVal, len(arr))
			return
		}
		for _, i := range indices {
			slot, serr := fanOutSlot(slotIdx, value, budget)
			if serr != nil {
				copyErr = serr
				return
			}
			slotIdx++
			arr[i] = slot
		}
	}
	onMissing := func(itemMap map[string]any) error {
		// A typed-nil map asserts successfully as map[string]any and never contains the
		// extract key, so every nil-map item lands here — writing into it would panic
		// (assignment to entry in nil map) and surface as the recover net's generic
		// internal-panic error. The extract family's sibling write points guard this shape
		// explicitly (e.g. the opSet arm above); keep the shared apply path consistent.
		if itemMap == nil {
			return fmt.Errorf("cannot set property '%s' on JSON null: %w", extractSegment.Key, ErrTypeMismatch)
		}
		if !createPaths {
			return fmt.Errorf("path not found: %s: %w", extractSegment.Key, ErrPathNotFound)
		}
		newContainer, err := urp.createContainerForNextSegment(sliceSegment, true, budget)
		if err != nil {
			return err
		}
		// Dispatch guarantees sliceSegment is an ArraySliceSegment (handleExtractThenSlice's
		// routing), whose arm is always []any — the explicit check keeps a future routing
		// change from turning the bare assertion into a user-reachable panic (the house
		// explicit-guard-arm convention, cf. createContainerForNextSegment's AppendSegment arm).
		arr, ok := newContainer.([]any)
		if !ok {
			return fmt.Errorf("internal: slice create-path produced %T, want []any", newContainer)
		}
		itemMap[extractSegment.Key] = arr
		applyTo(arr)
		return nil
	}
	result, applyErr := urp.handleExtractThenSliceApply(data, extractSegment, applyTo, onMissing)
	if applyErr != nil {
		return nil, applyErr
	}
	if copyErr != nil {
		return nil, copyErr
	}
	return result, nil
}

// handleExtractThenSliceDelete handles Delete ops for {extract}[slice] patterns: the slice deletion is applied to each extracted array in place;
// missing fields are idempotent no-ops.
func (urp *recursiveProcessor) handleExtractThenSliceDelete(data any, extractSegment, sliceSegment internal.PathSegment) (any, error) {
	applyTo := func(arr []any) {
		urp.applySliceDeletion(arr, sliceSegment)
	}
	return urp.handleExtractThenSliceApply(data, extractSegment, applyTo, nil)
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
				// Set value to all array elements. An empty array would otherwise return
				// success while writing NOTHING — silent data loss on batch updates; error
				// explicitly, matching the slice-Set arm's "matches no elements" contract.
				// Slot 0 stores the caller's value by reference; every additional slot gets a
				// budget-charged deep copy (fanOutSlot) so the slots stay independent.
				if len(container) == 0 {
					return nil, fmt.Errorf("wildcard [*] matches no elements in empty array")
				}
				for i := range container {
					slot, serr := fanOutSlot(i, value, budget)
					if serr != nil {
						return nil, serr
					}
					container[i] = slot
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

		// Recursively process all array elements.
		// opGet-only pre-allocation: opSet/opDelete never read `results` (in-place mutation).
		var results []any
		if op == opGet {
			results = make([]any, 0, len(container))
		}
		var errs []error

		// opSet fans one value out to N slots: pass the caller's value to the first element,
		// a budget-charged deep copy to every later one (fanOutSlot), so slots stay
		// independent under SetMultiple's sequential batch application.
		for i, item := range container {
			// Compiled-engine parity (the navigator's nilSlotForScalar rule): a
			// non-container element keeps a positional NIL SLOT when the tail starts with
			// a property/slice/wildcard segment. The recursive handlers now error on
			// non-container access, so the slot is materialized HERE instead of leaning
			// on the former (nil, nil) tolerance; an index tail over a non-container
			// skips on both engines (the element's tail errors and is skipped below).
			if op == opGet {
				switch item.(type) {
				case map[string]any, []any:
				default:
					switch segments[segmentIndex+1].Type {
					case internal.PropertySegment, internal.ArraySliceSegment, internal.WildcardSegment:
						results = append(results, nil)
						continue
					}
				}
			}
			slotValue, serr := fanOutSlot(i, value, budget)
			if serr != nil {
				return nil, serr // fail fast: the budget is exhausted, every remaining slot repeats the error
			}
			// Anti-blast accounting: one dispatch unit per element (see maxDispatchCount) —
			// shared (DAG) elements multiply across wildcard segments just like the
			// same-segment arms.
			if serr := urp.chargeDispatch(); serr != nil {
				return nil, serr
			}
			result, err := urp.processRecursivelyAtSegmentsWithOptions(item, segments, segmentIndex+1, op, slotValue, createPaths, budget)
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

		// opSet through [*] on an empty array writes nothing — error explicitly instead of
		// reporting success (same contract as the terminal arm above).
		if op == opSet && len(container) == 0 {
			return nil, fmt.Errorf("wildcard [*] matches no elements in empty array")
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
				// Set value to all map entries. An empty object would otherwise return
				// success while writing NOTHING — error explicitly like the array arm.
				// Slot 0 stores the caller's value by reference; every additional slot gets a
				// budget-charged deep copy (fanOutSlot) so the slots stay independent.
				if len(container) == 0 {
					return nil, fmt.Errorf("wildcard [*] matches no entries in empty object")
				}
				// Deterministic order: iterate in sorted key order (see sortedMapKeys) so WHICH
				// entry keeps the caller's live reference vs a deep copy is stable across runs.
				for i, key := range sortedMapKeys(container) {
					slot, serr := fanOutSlot(i, value, budget)
					if serr != nil {
						return nil, serr
					}
					container[key] = slot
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

		// Recursively process all map values.
		// opGet-only pre-allocation: opSet/opDelete never read `results` (in-place mutation).
		var results []any
		if op == opGet {
			results = make([]any, 0, len(container))
		}
		var errs []error

		// Deterministic order: collect values in sorted key order (see sortedMapKeys).
		// opSet fans one value out to N slots: pass the caller's value to the first entry,
		// a budget-charged deep copy to every later one (fanOutSlot) — see the array arm.
		for i, key := range sortedMapKeys(container) {
			mapValue := container[key]
			// Compiled-engine parity: the same non-container NIL SLOT rule as the array
			// wildcard arm above (nilSlotForScalar — property/slice/wildcard tails keep
			// the positional slot, index tails skip).
			if op == opGet {
				switch mapValue.(type) {
				case map[string]any, []any:
				default:
					switch segments[segmentIndex+1].Type {
					case internal.PropertySegment, internal.ArraySliceSegment, internal.WildcardSegment:
						results = append(results, nil)
						continue
					}
				}
			}
			slotValue, serr := fanOutSlot(i, value, budget)
			if serr != nil {
				return nil, serr // fail fast: the budget is exhausted, every remaining slot repeats the error
			}
			// Anti-blast accounting: one dispatch unit per entry (see maxDispatchCount).
			if serr := urp.chargeDispatch(); serr != nil {
				return nil, serr
			}
			result, err := urp.processRecursivelyAtSegmentsWithOptions(mapValue, segments, segmentIndex+1, op, slotValue, createPaths, budget)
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

		// opSet through [*] on an empty object writes nothing — error explicitly instead of
		// reporting success (same contract as the terminal arm above).
		if op == opSet && len(container) == 0 {
			return nil, fmt.Errorf("wildcard [*] matches no entries in empty object")
		}

		return nil, urp.combineErrors(errs)

	default:
		if op == opGet {
			// Compiled-engine parity: a wildcard over a non-container reports the
			// compiled engine's type mismatch (the former (nil, nil) tolerance is gone);
			// JSON null reports the null-descent path-not-found verdict.
			if data == nil {
				return nil, internal.NewPathError("", "nil value in path", internal.ErrPathNotFound)
			}
			return nil, internal.NewPathError("", "wildcard requires array or object", internal.ErrTypeMismatch)
		}
		return nil, fmt.Errorf("cannot apply wildcard to type %T", data)
	}
}

// combineErrors combines multiple errors into a single error via errors.Join (wrapped errors remain individually matchable with errors.Is/As).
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

// findTargetArrayForDistributedOp finds the actual target array for distributed ops This handles nested array structures that may result from extraction ops.
// SECURITY: depth-guarded like every other data-driven walk (deepCopyMaxDepth) —
// a self-referential []any tree would otherwise recurse unbounded
// (unreachable through normal API flow, which only passes parse trees;
// past the cap the walk fail-opens to nil and the caller skips the element,
// matching the nil-not-a-target contract).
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

// deepFlattenDistributedResults flattens distributed op results. This flattens EXACTLY TWO levels —
// an element of `results` that is an array contributes its elements,
// and an element-of-element that is itself an array contributes ITS elements spliced in;
// deeper nesting is preserved ("[[[[x]]]]" yields "[[x]]"). Contrast deepFlattenResults below,
// which recurses fully. The distinction matters for the extractionCount >= 3 heuristic,
// whose output shape depends on which flattener runs.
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

// deepFlattenResults recursively flattens nested arrays into a single flat array This is used for flat: extraction syntax to completely flatten all nested structures.
// SECURITY: depth-guarded like every other data-driven walk (deepCopyMaxDepth) —
// past the cap deeper levels stay unflattened (fail-open truncation; parse trees cannot reach it without violating ParsedJSON.Data()'s no-mutation contract).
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

// shouldUseDistributedArrayOp determines if an array op should be distributed based on the actual data structure.
// Optimized with early exit and sampling.
//
// SEMANTIC DISCLOSURE: the heuristic decides by DATA SHAPE, not by path context —
// a plain document whose arrays of arrays all contain objects ([[{"r":1}],[{"r":3}]]) is indistinguishable here from an extraction result,
// so a plain index into it is DISTRIBUTED (Get("[0]") yields each inner array's element 0, not the first row).
// This is pinned behavior with tests; changing it to context-driven semantics would be a breaking change and is out of scope for v1.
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
	maxCheckElements := min(n, 20) // Check at most 20 elements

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
		maxInnerCheck := min(len(arr), 10)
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

// pathHasCollectionSegment reports whether any segment in the path is a collection producer —
// wildcard, extract ({…}, both plain and flat), slice, recursive descent (..) or filter —
// whose per-row semantics the distributed index arm serves. A path of only property/index
// segments never synthesizes a row collection, so its index reads/writes must stay plain
// (the gate that consumes this is handleArrayIndexSegmentUnified's PARITY comment).
// O(path depth) per call, reached only when the container-shape heuristic has already fired.
func pathHasCollectionSegment(segments []internal.PathSegment) bool {
	for i := range segments {
		switch segments[i].Type {
		case internal.WildcardSegment, internal.ExtractSegment, internal.ArraySliceSegment,
			internal.RecursiveSegment, internal.FilterSegment:
			return true
		}
	}
	return false
}
