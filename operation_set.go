package json

import (
	"fmt"
	"strings"

	"github.com/cybergodev/json/internal"
)

func (p *Processor) setValueAtPathWithOptions(data any, path string, value any, createPaths bool, budget *int64) error {
	if path == "" || path == "." {
		return fmt.Errorf("cannot set root value")
	}

	// Use advanced path parsing for full feature support
	return p.setValueAdvancedPath(data, path, value, createPaths, budget)
}

func (p *Processor) setValueAdvancedPath(data any, path string, value any, createPaths bool, budget *int64) error {
	// The built-in JSON Pointer branch assumes '/' is Pointer syntax. With a processor-level
	// CustomPathParser the parser owns '/' interpretation, so the branch is skipped and the path
	// runs the SAME dispatch cascade a non-'/' path takes — the dot-notation walker for simple
	// shapes, the recursive engine (which reads the parser through getCachedPathSegments)
	// for complex ones like "/x[*]".
	if strings.HasPrefix(path, "/") && p.config.CustomPathParser == nil {
		return p.setValueJSONPointerWithCreation(data, path, value, createPaths)
	}

	// Check for append syntax [+] - this takes priority
	if strings.Contains(path, "[+]") {
		return p.setValueDotNotationWithCreation(data, path, value, createPaths, budget)
	}

	// Check if this is a simple array index access that might need extension. Custom path parsers
	// route below — their syntax is never "simple" by the built-in rules.
	if createPaths && p.config.CustomPathParser == nil && p.isSimpleArrayIndexPath(path) {
		// Use dot notation handler for simple array index access with extension support
		return p.setValueDotNotationWithCreation(data, path, value, createPaths, budget)
	}

	// Check if this is a complex path that should use RecursiveProcessor
	// But exclude simple array slice paths that need array extension support
	if p.isComplexPath(path) && !p.isSimpleArraySlicePath(path) {
		// Use cached RecursiveProcessor for complex paths like flat extraction.
		// budget is threaded into the engine's own shared-budget parameter so the
		// caller's batch-wide accounting covers complex shapes too.
		_, err := p.recursiveProcessor.processRecursivelyAtSegmentsWithOptionsBudget(data, path, opSet, value, createPaths, budget)
		return err
	}

	// Use dot notation with segments for simple paths
	return p.setValueDotNotationWithCreation(data, path, value, createPaths, budget)
}

// simpleBracketSpan locates the single unescaped bracket pair a simple slice/index path
// must have: it counts UNESCAPED brackets (an escaped \[ is key DATA — the canonical parser
// unescapes it, so raw counting misroutes keys like `a\[b][0]` away from the walker and its
// slice/array-extension support; same escape model as isPreciseComplexPath), requires
// exactly one pair, and returns the span of the bracketed part. ok=false when the pair
// count or the span ordering fails. Shared by isSimpleArraySlicePath and
// isSimpleArrayIndexPath, which previously hand-copied this block; each keeps its own
// pre-filters (colon/brace/wildcard) ahead of the call.
func simpleBracketSpan(path string) (bracketStart, bracketEnd int, ok bool) {
	if countUnescaped(path, '[') != 1 || countUnescaped(path, ']') != 1 {
		return 0, 0, false
	}
	bracketStart = internal.IndexUnescapedSpecial(path, "[")
	bracketEnd = internal.IndexUnescapedSpecial(path, "]")
	if bracketStart == len(path) || bracketEnd == len(path) || bracketEnd <= bracketStart {
		return 0, 0, false
	}
	return bracketStart, bracketEnd, true
}

func (p *Processor) isSimpleArraySlicePath(path string) bool {
	// Check for simple patterns like "property[start:end]" or "property.subprop[start:end]"
	// These should use legacy handling for array extension support

	// Must contain slice syntax
	if !strings.Contains(path, ":") {
		return false
	}

	// Must not contain extraction syntax (which needs RecursiveProcessor)
	if strings.Contains(path, "{") || strings.Contains(path, "}") {
		return false
	}

	// Check if it's a simple property.array[slice] pattern (see simpleBracketSpan for the
	// escape model)
	bracketStart, bracketEnd, ok := simpleBracketSpan(path)
	if !ok {
		return false
	}

	// Extract the slice part
	slicePart := path[bracketStart+1 : bracketEnd]

	// Check if it's a valid slice syntax (contains colon)
	if !strings.Contains(slicePart, ":") {
		return false
	}

	// Check if the part before brackets is a simple property path (no complex operations)
	beforeBrackets := path[:bracketStart]
	if strings.Contains(beforeBrackets, "{") || strings.Contains(beforeBrackets, "}") {
		return false
	}

	// A slice followed by further segments (e.g. "[0:2].name" or "a[0:2].b") is an intermediate
	// slice. The dot-notation path cannot navigate THROUGH a slice, so route intermediate slices
	// to the RecursiveProcessor, which distributes the Set across every element in the range.
	// Only a terminal slice (nothing after ']', e.g. "arr[0:2]") stays here so that array
	// extension (createPaths past the current length) keeps working via the dot-notation path.
	if bracketEnd < len(path)-1 {
		return false
	}

	// A negative-step (reverse) slice such as [::-1] or [::-2] is handled
	// by the RecursiveProcessor, which iterates the index set correctly in either direction.
	// The dot-notation path assumes a positive step (its array extension logic
	// and assignValueToSlice loop only go forward), so a reverse slice would silently have
	// its step flipped to +1 here. Reverse slices do not extend the array, so routing them
	// to the recursive path loses nothing.
	if _, _, stepPtr, perr := internal.ParseSliceComponents(slicePart); perr == nil {
		if stepPtr != nil && *stepPtr < 0 {
			return false
		}
	}

	return true
}

func (p *Processor) isSimpleArrayIndexPath(path string) bool {
	// Must contain array index syntax
	if !strings.Contains(path, "[") || !strings.Contains(path, "]") {
		return false
	}

	// Must not contain slice syntax (colons)
	if strings.Contains(path, ":") {
		return false
	}

	// Must not contain extraction syntax
	if strings.Contains(path, "{") || strings.Contains(path, "}") {
		return false
	}

	// Wildcard segments ([*] or a bare *) must go through the RecursiveProcessor,
	// which distributes the Set across every matching element. This is SEMANTIC dispatch
	// (single-value vs all-elements semantics): splitPath delegates to the canonical parser
	// and represents [*] correctly as WildcardSegment — but the dot-notation walker has no
	// wildcard handler, so the route stays.
	if strings.Contains(path, "*") {
		return false
	}

	// Check if it's a simple pattern like "property[index]" or "property.subprop[index]"
	// (see simpleBracketSpan for the escape model)
	_, _, ok := simpleBracketSpan(path)
	return ok
}

// countUnescaped counts occurrences of target that are not escaped by a preceding backslash
// (the documented \. \\ \[ \] \{ \} escape model —
// a backslash escapes the next byte only when that byte is itself escapable syntax).
func countUnescaped(path string, target byte) int {
	count := 0
	for i := 0; i < len(path); i++ {
		if path[i] == '\\' && i+1 < len(path) && strings.IndexByte(internal.EscapedPathChars, path[i+1]) >= 0 {
			i++ // escaped char is data — skip the pair
			continue
		}
		if path[i] == target {
			count++
		}
	}
	return count
}

// errExtensionOutOfRange reports a user-supplied index/slice end outside [0, maxArrayExtension] —
// the extend helpers' bound. kind is the bounded quantity's label;
// the message bytes are the single source for every site so the wording cannot drift.
func errExtensionOutOfRange(kind string, v int) error {
	return &JsonsError{
		Op:      "array_extension",
		Message: fmt.Sprintf("%s %d out of allowed range [0, %d]", kind, v, maxArrayExtension),
		Err:     ErrSizeLimit,
	}
}

// errExtensionOverConfig reports a create-path array extension beyond the operator's
// configured MaxArrayElements ceiling. The input-validation gate rejects any accepted
// document whose arrays exceed that count; this error keeps the CREATE path under the
// same policy so a write cannot synthesize an array the library's own read gate refuses.
// op follows the documented LABEL SPLIT of errExtensionExceeded ("array_extension" walker
// route / "create_path" engine route) — classify with errors.Is(err, ErrSizeLimit).
// Classified with ErrSizeLimit like the other extension bounds.
func errExtensionOverConfig(op, kind string, v, ceiling int) error {
	return &JsonsError{
		Op:      op,
		Message: fmt.Sprintf("%s %d exceeds configured array limit %d (Config.MaxArrayElements)", kind, v, ceiling),
		Err:     ErrSizeLimit,
	}
}

// arrayExtensionCeiling resolves the write-path array-extension ceiling: the processor's
// configured MaxArrayElements (post-Validate it is never 0 and never above DefaultMaxArrayElements).
// MaxArrayElements is the same bound the input-validation funnel enforces on parsed documents;
// binding CREATE-side extensions to it keeps the two consistent (a 16-byte path can no longer
// allocate a 1M-element array that Get/Valid would refuse to read back).
func (p *Processor) arrayExtensionCeiling() int {
	m := p.config.MaxArrayElements
	if m <= 0 {
		m = DefaultMaxArrayElements
	}
	if m > DefaultMaxArrayElements {
		m = DefaultMaxArrayElements
	}
	return m
}

// errExtensionExceeded reports a value beyond maxArrayExtension on the create-path funnels.
// path carries the failing segment when the branch knows it ("" omits the field).
// Op LABEL SPLIT (documented): callers pass "create_path" (the FromParsed route) or "array_extension" (the walker route) for the same underlying bound —
// classify by errors.Is(err, ErrSizeLimit), never by Op, if both routes must match one handler.
func errExtensionExceeded(op, kind string, v int, path string) error {
	return &JsonsError{
		Op:      op,
		Path:    path,
		Message: fmt.Sprintf("%s %d exceeds maximum %d", kind, v, maxArrayExtension),
		Err:     ErrSizeLimit,
	}
}

func (p *Processor) setValueWithSegments(data any, segments []internal.PathSegment, value any, createPaths bool, budget *int64) error {
	if len(segments) == 0 {
		return fmt.Errorf("no segments provided")
	}

	// Check if the last segment is an append operation
	finalSegment := segments[len(segments)-1]
	if finalSegment.Type == internal.AppendSegment {
		return p.handleAppendOperation(data, segments, value, createPaths, budget)
	}

	// Navigate to the parent of the target
	current := data
	for i := 0; i < len(segments)-1; i++ {
		next, err := p.navigateToSegment(current, segments[i], createPaths, segments, i, budget)
		if err != nil {
			return err
		}
		current = next
	}

	// Special handling for array index or slice access that might need extension
	if createPaths && (finalSegment.Type == internal.ArrayIndexSegment || finalSegment.Type == internal.ArraySliceSegment) {
		return p.setValueForArrayIndexWithExtension(current, finalSegment, value, data, segments, budget)
	}

	// Every createPaths index/slice final segment is intercepted by the WithExtension call
	// above; without createPaths, index/slice segments fall through to setValueForSegment below.

	return p.setValueForSegment(current, finalSegment, value, createPaths, budget)
}

// handleAppendOperation handles the [+] append syntax It navigates to the parent container and appends the value to the array
func (p *Processor) handleAppendOperation(data any, segments []internal.PathSegment, value any, createPaths bool, budget *int64) error {
	if len(segments) < 2 {
		return fmt.Errorf("append operation requires a parent path before [+]")
	}

	// Navigate to the target array, tracking its parent container along the way. The parent
	// is the container reached after len(segments)-2 steps.
	current := data
	parent := data
	for i := 0; i < len(segments)-1; i++ {
		next, err := p.navigateToSegment(current, segments[i], createPaths, segments, i, budget)
		if err != nil {
			return err
		}
		parent = current
		current = next
	}

	// Now current should be the array we want to append to
	arr, ok := current.([]any)
	if !ok {
		return fmt.Errorf("cannot append to non-array type %T", current)
	}

	// The last segment that identifies the array in its parent
	arraySegment := segments[len(segments)-2]

	// Perform the append and update the parent container
	return p.appendAndSetParent(parent, arraySegment, arr, value, budget)
}

// mapParentArrayKey resolves the map key a container segment addresses in a map parent: an ArrayIndexSegment addresses the digit-string key —
// exactly the fallback navigation (operation_array's digit-key read) uses — while a property/extract segment addresses its Key.
// The canonical parser leaves ArrayIndexSegment.Key empty,
// so a raw Key write here silently created a phantom "" key instead of updating the addressed element (any other segment type cannot address a map slot: fail loudly like the array-parent branch).
func mapParentArrayKey(segment internal.PathSegment, op string) (string, error) {
	switch segment.Type {
	case internal.ArrayIndexSegment:
		return internal.IntToStringFast(segment.Index), nil
	case internal.PropertySegment, internal.ExtractSegment:
		return segment.Key, nil
	default:
		return "", fmt.Errorf("invalid segment type %s for map parent in %s operation", segment.Type.String(), op)
	}
}

// appendAndSetParent appends value to arr and updates the parent container.
// A []any append COPIES caller-owned elements (no amplification — the caller already holds
// that memory), so it charges the batch create-path budget with fanOutSlotCopy's
// estimate-based copy convention (one element per 64 estimated bytes), NOT raw len(v):
// a raw charge made a single legal Set("a[+]", millionSlice) fail while the same value
// planted at a property path succeeded, and double-charged the SetMultiple route (the
// fan-out copy already paid the estimate). Absurd sizes still trip the budget loudly.
func (p *Processor) appendAndSetParent(parent any, arraySegment internal.PathSegment, arr []any, value any, budget *int64) error {
	// Append the value(s) to the array
	switch v := value.(type) {
	case []any:
		if err := reserveCreateBudget(budget, int64(internal.EstimateValueBytes(v)/64+1)); err != nil {
			return err
		}
		// Expand slice and append all elements
		arr = append(arr, v...)
	default:
		// Append single value
		arr = append(arr, v)
	}

	// Now set the updated array back to the parent
	switch parent := parent.(type) {
	case map[string]any:
		key, kerr := mapParentArrayKey(arraySegment, "append")
		if kerr != nil {
			return kerr
		}
		parent[key] = arr
		return nil
	case map[any]any:
		key, kerr := mapParentArrayKey(arraySegment, "append")
		if kerr != nil {
			return kerr
		}
		parent[key] = arr
		return nil
	case []any:
		// Parent is an array, so arraySegment should be an index
		if arraySegment.Type == internal.ArrayIndexSegment {
			// Normalize negative indices via the shared write-back helper.
			idx, nerr := resolveParentArrayIndex(arraySegment.Index, len(parent))
			if nerr != nil {
				return nerr
			}
			parent[idx] = arr
			return nil
		}
		// This walker branch is the only handler for {field}[+] paths (the [+] route
		// short-circuits into dot-notation before the recursive engine), and it supports a single
		// parent object only — an array-of-objects parent has no distribution here. Use explicit
		// element paths (a[0]{b}[+]) for per-element appends.
		return fmt.Errorf("invalid segment type for array parent in append operation (walker {field}[+] append supports a single parent object; use explicit element indexes for array parents)")
	default:
		return fmt.Errorf("cannot update array in parent type %T", parent)
	}
}

func (p *Processor) setValueDotNotationWithCreation(data any, path string, value any, createPaths bool, budget *int64) error {
	// A custom parser returns ITS OWN storage — assigning it
	// into this pooled pointer would make putPathSegments pool the parser's
	// slice, so a later standard-processor borrower would append into (and
	// corrupt) storage the parser may still hold. Custom-parser results never
	// enter the segment pool.
	if p.config.CustomPathParser != nil {
		segments, err := parsePathGuarded(p.config.CustomPathParser, path)
		if err != nil {
			return err
		}
		return p.setValueWithSegments(data, segments, value, createPaths, budget)
	}

	// Parse path into segments
	segments := p.getPathSegments()
	defer p.putPathSegments(segments)

	var err error
	*segments, err = p.splitPath(path, *segments)
	if err != nil {
		return err
	}

	return p.setValueWithSegments(data, *segments, value, createPaths, budget)
}

func (p *Processor) setValueForSegment(current any, segment internal.PathSegment, value any, createPaths bool, budget *int64) error {
	switch segment.Type {
	case internal.PropertySegment:
		return p.setValueForProperty(current, segment.Key, value, createPaths)
	case internal.ArrayIndexSegment:
		index := segment.Index
		return p.setValueForArrayIndex(current, index, value, createPaths)
	case internal.ArraySliceSegment:
		return p.setValueForArraySlice(current, segment, value, budget)
	case internal.ExtractSegment:
		return p.setValueForExtract(current, segment, value, createPaths, budget)
	default:
		return fmt.Errorf("unsupported segment type for set: %v", segment.Type.String())
	}
}

func (p *Processor) setValueForProperty(current any, property string, value any, createPaths bool) error {
	if containerSetProperty(current, property, value) {
		return nil
	}
	if createPaths {
		// Cannot convert non-map types to map for property setting This is a fundamental
		// limitation. Get resolves a property on an ARRAY parent with distributed semantics
		// ("g.a" reads .a from every element); this walker does not —
		// spell writes element-explicitly.
		return fmt.Errorf("cannot convert %T to map for property setting (Get distributes property reads across array elements; for writes use explicit element paths like g[0].a or g[*].a)", current)
	}
	return fmt.Errorf("cannot set property '%s' on type %T", property, current)
}

// Array extension and index/slice operations

func (p *Processor) setValueForArrayIndexWithExtension(current any, segment internal.PathSegment, value any, rootData any, segments []internal.PathSegment, budget *int64) error {
	switch segment.Type {
	case internal.ArrayIndexSegment:
		return p.setValueForArrayIndexWithAutoExtension(current, segment, value, rootData, segments, budget)
	case internal.ArraySliceSegment:
		return p.setValueForArraySliceWithAutoExtension(current, segment, value, rootData, segments, budget)
	default:
		return fmt.Errorf("unsupported segment type for array extension: %s", segment.Type.String())
	}
}

func (p *Processor) setValueForArrayIndexWithAutoExtension(current any, segment internal.PathSegment, value any, rootData any, segments []internal.PathSegment, budget *int64) error {
	index := segment.Index

	switch v := current.(type) {
	case []any:
		idx, err := normalizeNegativeIndexAllowExtend(index, len(v))
		if err != nil {
			return err
		}

		if idx >= len(v) {
			// Need to extend the array - find the parent and replace the array
			return p.extendArrayAndSetValue(rootData, segments, idx, value, budget)
		}

		// Set value within bounds
		v[idx] = value
		return nil

	case map[string]any:
		// Digit-string key fallback — see setValueForArrayIndex (maps never need extension).
		v[internal.IntToStringFast(index)] = value
		return nil

	default:
		return fmt.Errorf("cannot set array index %d on type %T", index, current)
	}
}

func (p *Processor) setValueForArraySliceWithAutoExtension(current any, segment internal.PathSegment, value any, rootData any, segments []internal.PathSegment, budget *int64) error {
	arr, ok := current.([]any)
	if !ok {
		return fmt.Errorf("cannot set slice on type %T", current)
	}

	// Get slice parameters
	start, end, step, err := p.getSliceParameters(segment, len(arr))
	if err != nil {
		return err
	}

	// An empty range must not silently grow the array — reject it with the same "invalid slice
	// range" error the CreatePaths=false sibling (assignValueToSlice) uses.
	if start >= end {
		return fmt.Errorf("invalid slice range: [%d:%d] for array length %d", start, end, len(arr))
	}

	// Check if we need to extend the array
	maxIndex := end - 1
	if maxIndex >= len(arr) {
		// Need to extend the array
		return p.extendArrayAndSetSliceValue(rootData, segments, start, end, step, value, budget)
	}

	// Set values within bounds. Slot independence: the first written slot stores the
	// caller's value by reference, every later slot a budget-charged deep copy
	// (fanOutSlot) — a slice fill is a fan-out like the wildcard terminal.
	slotIdx := 0
	for i := start; i < end; i += step {
		if i >= 0 && i < len(arr) {
			slot, serr := fanOutSlot(slotIdx, value, budget)
			if serr != nil {
				return serr // fail fast: the budget is exhausted, every remaining slot repeats the error
			}
			slotIdx++
			arr[i] = slot
		}
	}

	return nil
}

// deriveSliceParams resolves the [start:end:step] defaults and segment fields against
// arrayLength: negative indices normalize from the end, then a still-negative start clamps
// to 0. The slice-parameter derivations hand-copied this block and drifted once already —
// see extendParentArrayContainer's note. STEP POLICY STAYS WITH THE CALLERS:
// getSliceParameters errors on step<=0 and clamps an over-wide step (auto-extension path);
// setValueForArraySlice defers both to assignValueToSlice's identical checks (in-bounds path).
func (p *Processor) deriveSliceParams(segment internal.PathSegment, arrayLength int) (start, end, step int) {
	start = 0
	end = arrayLength
	step = 1

	// Get start
	if segment.HasStart() {
		start = segment.Index // Index stores start for slices
		if start < 0 {
			start = arrayLength + start
		}
	}

	// Get end
	if segment.HasEnd() {
		end = segment.End
		if end < 0 {
			end = arrayLength + end
		}
	}

	// Get step
	if segment.HasStep() {
		step = segment.Step
	}

	// Ensure start is non-negative
	if start < 0 {
		start = 0
	}

	return start, end, step
}

func (p *Processor) getSliceParameters(segment internal.PathSegment, arrayLength int) (start, end, step int, err error) {
	// Disclosure: this walker walks slices FORWARD only — a negative step would be silently read
	// as +1 here. Built-in negative-step syntax is routed to the recursive engine
	// before this point (isSimpleArraySlicePath), but a CustomPathParser segment with Step < 0
	// that "looks like" a simple slice can still arrive: its reverse semantics are not honored.
	// Mirror the routing guard if that combination matters for a custom grammar. A non-positive
	// step ERRORS instead of silently clamping to 1 — the CreatePaths=false sibling
	// (assignValueToSlice) rejects the same segment with "step must be positive", so the two
	// slice-parameter derivations agree on the identical input.
	start, end, step = p.deriveSliceParams(segment, arrayLength)

	if step <= 0 {
		return 0, 0, 0, fmt.Errorf("step must be positive: %d", step)
	}

	// SECURITY: clamp before the callers' i += step loops — a CustomPathParser supplies segments
	// directly, so a near-MaxInt step bypasses the built-in parse-time MaxArrayIndex cap and
	// wraps past MinInt, writing outside [start, end). A step >= the range width writes only
	// position start, so the clamp is semantically identical (mirror of assignValueToSlice).
	if step > end-start {
		step = end - start
	}

	return start, end, step, nil
}

// extendParentArrayContainer is the shared engine of extendArrayAndSetValue / extendArrayAndSetSliceValue: one root-navigation,
// one parent-container switch, one budget charge, and one make/copy per branch,
// with the index-vs-slice difference converged into requiredLen + the fill callback.
// The three previously hand-copied blocks drifted once already — the step-wrap clamp existed in only one of the three fill loops.
// requiredLen must be pre-validated by the caller (the caller's error text names the raw index/slice end);
// the bound below is defense-in-depth only.
func (p *Processor) extendParentArrayContainer(rootData any, segments []internal.PathSegment, requiredLen int, fill func(arr []any), budget *int64) error {
	if len(segments) == 0 {
		return fmt.Errorf("no segments provided")
	}
	// SECURITY: bound memory amplification from a user-supplied index/slice end — without this,
	// Set(`{"a":[]}`, "a[9999999999]", v) would allocate a multi-GB slice via make([]any, end).
	// BOUND is maxArrayExtension+1: the INDEX caller's historical length cap (index
	// maxArrayExtension valid ⟹ length maxArrayExtension+1, HEAD behavior — a check against
	// maxArrayExtension here regressed the a[1000000] boundary, an earlier hardening follow-up); the SLICE
	// caller pre-rejects end > maxArrayExtension, so its effective cap is unchanged.
	if requiredLen < 0 || requiredLen > maxArrayExtension+1 {
		return errExtensionOutOfRange("array index", requiredLen)
	}

	// A single-segment path targets the ROOT container itself — there is no parent reference to
	// swap an extended array into. Fail explicitly, matching handleAppendOperation's
	// root-append rejection. (Checked before navigation: the loop below is a no-op for a single
	// segment, so ordering only affects which error a caller bug produces.)
	if len(segments) < 2 {
		return &JsonsError{
			Op:      "array_extension",
			Message: "cannot extend the root array: slice/index extension requires a parent path",
			Err:     errOperationFailed,
		}
	}

	// POLICY BOUND: the operator's MaxArrayElements also governs write-created arrays —
	// the same count the input gate enforces on parsed documents. Without this the hard
	// cap above allowed a 16-byte path ("a[999999]") to allocate a 1M-element array the
	// library's own read gate would reject (>MaxArrayElements). SINGLE CHECKPOINT for both
	// extend twins (the index caller passes Index+1, the slice caller passes end). Placed
	// AFTER the root guard so the unsupported-root shape keeps its historical
	// ErrOperationFailed classification regardless of size.
	if ceiling := p.arrayExtensionCeiling(); requiredLen > ceiling {
		return errExtensionOverConfig("array_extension", "array extension to", requiredLen, ceiling)
	}

	// Navigate to the PARENT of the array container: len(segments)-2, not len(segments)-1.
	current := rootData
	for i := 0; i < len(segments)-2; i++ {
		next, err := p.navigateToSegment(current, segments[i], true, segments, i, budget)
		if err != nil {
			return fmt.Errorf("failed to navigate to segment %d: %w", i, err)
		}
		current = next
	}

	// Get the array container segment (the access segment itself has no role here)
	arrayContainerSegment := segments[len(segments)-2]

	// Handle different parent types
	switch v := current.(type) {
	case map[string]any:
		// Resolve the property name from the array container segment (digit-string key for
		// an index segment — matching navigation — not the always-empty Key).
		propertyName, kerr := mapParentArrayKey(arrayContainerSegment, "extend")
		if kerr != nil {
			return kerr
		}

		// Get or create the array. A non-array value at the property is deliberately
		// REPLACED by the extended array — the documented extend-helpers contract
		// (TestSet_ExtendHelpersContainers pins the replacement); this is an array-type
		// coercion, not a silent discard.
		currentArr := []any{}
		if existingArr, ok := v[propertyName].([]any); ok {
			currentArr = existingArr
		}

		// Charge the NEW elements against the caller's create-path budget before allocating
		// (SetMultiple shares one budget across the batch: per-site-legal extensions must not
		// multiply into a gigabyte-scale allocation inside one call).
		if err := reserveCreateBudget(budget, int64(requiredLen-len(currentArr))); err != nil {
			return err
		}

		// Create extended array and let the caller's fill write its positions.
		extendedArr := make([]any, requiredLen)
		copy(extendedArr, currentArr)
		fill(extendedArr)

		// Replace the array in parent
		v[propertyName] = extendedArr
		return nil

	case []any:
		// Mirror appendAndSetParent: only an explicit index segment addresses an element of an
		// array parent — a property (or slice/extract) segment here is a routing bug, and its
		// zero-value Index would silently extend element 0 of the wrong container. Unreachable
		// via the built-in routing (a property segment against an array parent errors in the
		// walker's navigation; multi-bracket paths route to the recursive engine), but a
		// CustomPathParser supplies segments directly.
		if arrayContainerSegment.Type != internal.ArrayIndexSegment {
			return fmt.Errorf("invalid segment type %s for array parent in extend operation (use explicit element indexes for array parents)",
				arrayContainerSegment.Type.String())
		}
		// Normalize negative parent indices via the shared write-back helper.
		parentIndex := arrayContainerSegment.Index
		normalized, nerr := resolveParentArrayIndex(parentIndex, len(v))
		if nerr != nil {
			return fmt.Errorf("cannot extend nested array: %w", nerr)
		}
		nestedArr, ok := v[normalized].([]any)
		if !ok {
			return fmt.Errorf("cannot extend nested array at index %d", parentIndex)
		}
		// Charge the NEW elements against the caller's create-path budget (see above).
		if err := reserveCreateBudget(budget, int64(requiredLen-len(nestedArr))); err != nil {
			return err
		}
		extendedArr := make([]any, requiredLen)
		copy(extendedArr, nestedArr)
		fill(extendedArr)

		// Replace the nested array
		v[normalized] = extendedArr
		return nil

	default:
		return fmt.Errorf("cannot extend array in parent of type %T", current)
	}
}

func (p *Processor) extendArrayAndSetSliceValue(rootData any, segments []internal.PathSegment, start, end, step int, value any, budget *int64) error {
	// SECURITY: bound memory amplification from a user-supplied slice end (raw end kept in the
	// error text). Without this, Set(`{"a":[]}`, "a[0:999999999]", v) would allocate a multi-GB
	// slice via make([]any, end) with end taken directly from the path.
	if end < 0 || end > maxArrayExtension {
		return errExtensionOutOfRange("slice end", end)
	}
	// Never grow an array for an empty range — the write loop below would run zero iterations
	// and report success on a silently-modified document (e.g. [] became [null,null,null]
	// for a[5:3]).
	if start >= end {
		return fmt.Errorf("invalid slice range: [%d:%d]", start, end)
	}

	// Slot independence: the first written slot stores the caller's value by reference,
	// every later slot a budget-charged deep copy (fanOutSlot). The fill closure has no
	// error channel, so a copy failure is captured and surfaced after the extend returns;
	// writes stop at the first failure (the tree is discarded on error anyway).
	copyErr := error(nil)
	slotIdx := 0
	extendErr := p.extendParentArrayContainer(rootData, segments, end, func(arr []any) {
		if copyErr != nil {
			return
		}
		for i := start; i < end; i += step {
			if i >= 0 && i < len(arr) {
				slot, serr := fanOutSlot(slotIdx, value, budget)
				if serr != nil {
					copyErr = serr
					return
				}
				slotIdx++
				arr[i] = slot
			}
		}
	}, budget)
	if extendErr != nil {
		return extendErr
	}
	return copyErr
}

func (p *Processor) extendArrayAndSetValue(rootData any, segments []internal.PathSegment, targetIndex int, value any, budget *int64) error {
	// SECURITY: bound memory amplification from a user-supplied index (the RAW index kept in the
	// error text — the shared engine sees the required LENGTH). Without this, Set(
	// `{"a":[]}`, "a/9999999999", v) would allocate a multi-GB slice.
	if targetIndex < 0 || targetIndex > maxArrayExtension {
		return errExtensionOutOfRange("array index", targetIndex)
	}

	// Index extension: required length is targetIndex+1; exactly one position is written.
	return p.extendParentArrayContainer(rootData, segments, targetIndex+1,
		func(arr []any) { arr[targetIndex] = value }, budget)
}

func (p *Processor) setValueForArrayIndex(current any, index int, value any, _ bool) error {
	switch v := current.(type) {
	case []any:
		idx, err := normalizeNegativeIndexAllowExtend(index, len(v))
		if err != nil {
			return err
		}

		if idx >= len(v) {
			// Extension is intercepted by setValueForArrayIndexWithExtension before this runs,
			// so a residual out-of-bounds index gets a plain error.
			return fmt.Errorf("array index %d out of bounds (length %d)", idx, len(v))
		}

		v[idx] = value
		return nil
	case map[string]any:
		// Backward-compat with Get/Delete: a digit-string object key is addressed by index
		// syntax too (Get({"a":{"0":"x"}}, "a.0") reads it, Delete clears it). Without this
		// fallback Set was the only operation that could not write such a key, surfacing a
		// misleading type error instead. Index syntax on a map can only mean the key, so the
		// write is unconditional (maps grow like property writes; only arrays need extension).
		v[internal.IntToStringFast(index)] = value
		return nil
	default:
		return fmt.Errorf("cannot set array index %d on type %T", index, current)
	}
}

func (p *Processor) setValueForArraySlice(current any, segment internal.PathSegment, value any, budget *int64) error {
	arr, ok := current.([]any)
	if !ok {
		return fmt.Errorf("cannot perform slice operation on type %T", current)
	}

	// Shared derivation (see deriveSliceParams) — this site previously re-rolled it inline,
	// the exact drift-prone copy extendParentArrayContainer's note warns about.
	start, end, step := p.deriveSliceParams(segment, len(arr))

	// Check if we need to extend the array
	if end > len(arr) {
		// Extension is intercepted by setValueForArrayIndexWithExtension before this runs,
		// so a residual out-of-range end gets a plain error.
		return fmt.Errorf("slice end %d out of bounds for array length %d", end, len(arr))
	}

	if start >= end {
		return fmt.Errorf("invalid slice range [%d:%d]", start, end)
	}

	// Assign value to slice (within current bounds); step<=0 rejection and the over-wide
	// step clamp live in assignValueToSlice — this path defers to them rather than keeping
	// its own copy.
	return p.assignValueToSlice(arr, start, end, step, value, budget)
}

// Navigation methods for path traversal

func (p *Processor) navigateToSegment(current any, segment internal.PathSegment, createPaths bool, allSegments []internal.PathSegment, currentIndex int, budget *int64) (any, error) {
	switch segment.Type {
	case internal.PropertySegment:
		return p.navigateToProperty(current, segment.Key, createPaths, allSegments, currentIndex, budget)
	case internal.ArrayIndexSegment:
		// Get array index from segment
		index := segment.Index
		return p.navigateToArrayIndexWithNegative(current, index)
	case internal.ArraySliceSegment:
		// Check if this is the last segment before an extract operation
		if currentIndex+1 < len(allSegments) && allSegments[currentIndex+1].Type == internal.ExtractSegment {
			// This is a slice followed by extract - return the current array for slice processing
			return current, nil
		}
		// For other cases, array slices are not supported as intermediate paths
		return nil, fmt.Errorf("array slice not supported as intermediate path segment")
	case internal.ExtractSegment:
		// Handle extract operations as intermediate path segments
		return p.navigateToExtraction(current, segment, createPaths, allSegments, currentIndex, budget)
	default:
		return nil, fmt.Errorf("unsupported segment type: %v", segment.Type.String())
	}
}

func (p *Processor) navigateToExtraction(current any, segment internal.PathSegment, createPaths bool, allSegments []internal.PathSegment, currentIndex int, budget *int64) (any, error) {
	field := segment.Key
	if field == "" {
		return nil, fmt.Errorf("invalid extraction syntax: %s", segment.String())
	}

	// For set operations on extractions, we need to handle this differently
	// This is a complex case that might require distributed operations
	if _, ok := current.([]any); ok {
		// For arrays, we need to set values in each extracted field
		// This is handled by distributed operations
		return current, nil
	}

	// For single objects, extract the field
	if obj, ok := current.(map[string]any); ok {
		if value := p.handlePropertyAccessValue(obj, field); value != nil {
			return value, nil
		}
		if createPaths {
			newContainer, err := p.createContainerForNextSegment(allSegments, currentIndex, budget)
			if err != nil {
				return nil, err
			}
			obj[field] = newContainer
			return newContainer, nil
		}
	}

	// NOTE: a field that EXISTS with a JSON null value is also reported here as "not found"
	// (the extraction lookup discards the exists flag); with CreatePaths the null is then
	// silently replaced by the new container.
	return nil, fmt.Errorf("extraction field '%s' not found", field)
}

func (p *Processor) navigateToProperty(current any, property string, createPaths bool, allSegments []internal.PathSegment, currentIndex int, budget *int64) (any, error) {
	if val, ok := containerGetProperty(current, property); ok {
		return val, nil
	}
	if !containerIsMap(current) {
		return nil, fmt.Errorf("cannot access property '%s' on type %T", property, current)
	}
	if createPaths {
		newContainer, err := p.createContainerForNextSegment(allSegments, currentIndex, budget)
		if err != nil {
			return nil, err
		}
		containerSetProperty(current, property, newContainer)
		return newContainer, nil
	}
	return nil, fmt.Errorf("property '%s' not found", property)
}

func (p *Processor) createContainerForNextSegment(allSegments []internal.PathSegment, currentIndex int, budget *int64) (any, error) {
	if currentIndex+1 >= len(allSegments) {
		// LOAD-BEARING nil (not dead defensive code): navigateToExtraction consumes this
		// nil for the TERMINAL extract shape (the extract segment is the last segment and
		// createPaths is set) — the nil container means "no next container to synthesize;
		// the caller fills the slot with its own value", pinned by
		// TestSetExtractHandlers/navigateToExtraction_on_missing_field_with_createPaths.
		// navigateToProperty never enters here (it only creates for a REAL next segment).
		return nil, nil
	}

	nextSegment := allSegments[currentIndex+1]
	switch nextSegment.Type {
	case internal.PropertySegment, internal.ExtractSegment:
		return make(map[string]any), nil
	case internal.ArrayIndexSegment:
		// For array access, create an empty array that can be extended
		return make([]any, 0), nil
	case internal.AppendSegment:
		// [+] past a missing path needs an array container: a map here would make
		// appendAndSetParent reject the append ("cannot append to non-array type map"), pointing
		// the error at the wrong cause.
		return make([]any, 0), nil
	case internal.ArraySliceSegment:
		// For slice access, we need to create an array large enough for the slice
		end := 0
		if nextSegment.HasEnd() {
			end = nextSegment.End
		}
		if end > 0 {
			// SECURITY: same memory-amplification bound as the two extension sites
			// (extendArrayAndSetSliceValue / extendArrayAndSetValue), bounded
			// by maxArrayExtension rather than internal's MaxArrayIndex.
			if end > maxArrayExtension {
				return nil, errExtensionExceeded("array_extension", "slice end", end, "")
			}
			// Charge the sized allocation against the caller's create-path budget: a fresh
			// container allocates all `end` elements.
			if err := reserveCreateBudget(budget, int64(end)); err != nil {
				return nil, err
			}
			return make([]any, end), nil
		}
		return make([]any, 0), nil
	default:
		if nextSegment.Type == internal.WildcardSegment {
			// Mirror the recursive engine: a wildcard needs an existing container — synthesizing
			// an empty map dropped the value and reported success.
			return nil, fmt.Errorf("cannot create missing path for wildcard segment '*': the target container must already exist")
		}
		return make(map[string]any), nil // Default to object
	}
}

// Extraction-related set operations

func (p *Processor) setValueForExtract(current any, segment internal.PathSegment, value any, _ bool, budget *int64) error {
	field := segment.Key
	if field == "" {
		return fmt.Errorf("invalid extraction syntax: %s", segment.String())
	}

	// Handle array extraction
	if arr, ok := current.([]any); ok {
		if segment.IsFlatExtract() {
			return p.setValueForArrayExtractFlat(arr, field, value, budget)
		}
		return p.setValueForArrayExtract(arr, field, value, budget)
	}

	// Handle single object
	if obj, ok := current.(map[string]any); ok {
		obj[field] = value
		return nil
	}

	return fmt.Errorf("cannot perform extraction set on type %T", current)
}

func (p *Processor) setValueForArrayExtract(arr []any, extractKey string, value any, budget *int64) error {
	// Slot independence (the fan-out contract used by every other multi-slot write): the
	// first written slot keeps the caller's reference, every later slot a budget-charged
	// deep copy (fanOutSlot). Reachable only through a CustomPathParser emitting a terminal
	// extract segment over an array — the built-in grammar routes extraction sets to the
	// recursive engine's fan-out.
	for i, item := range arr {
		slot, serr := fanOutSlot(i, value, budget)
		if serr != nil {
			return serr // fail fast: the budget is exhausted, every remaining slot repeats the error
		}
		if obj, ok := item.(map[string]any); ok {
			obj[extractKey] = slot
		} else {
			// Create new object if item is not a map
			newObj := map[string]any{extractKey: slot}
			arr[i] = newObj
		}
	}
	return nil
}

func (p *Processor) setValueForArrayExtractFlat(arr []any, extractKey string, value any, budget *int64) error {
	// For flat extraction, we need to handle nested arrays.
	// Slot independence: same fan-out contract as setValueForArrayExtract — every arr
	// element after the first works on a per-slot deep copy of the caller's value, so the
	// appended/stored references never alias across slots (fanOutSlot).
	for i, item := range arr {
		slot, serr := fanOutSlot(i, value, budget)
		if serr != nil {
			return serr // fail fast: the budget is exhausted, every remaining slot repeats the error
		}
		if obj, ok := item.(map[string]any); ok {
			// Check if the field contains an array that should be flattened
			if existingValue, exists := obj[extractKey]; exists {
				if existingArr, ok := existingValue.([]any); ok {
					// Flatten the value into the existing array
					if valueArr, ok := slot.([]any); ok {
						// Merge arrays
						existingArr = append(existingArr, valueArr...)
						obj[extractKey] = existingArr
					} else {
						// Add single value to array
						existingArr = append(existingArr, slot)
						obj[extractKey] = existingArr
					}
				} else {
					// Convert existing value to array and add new value
					newArr := []any{existingValue}
					if valueArr, ok := slot.([]any); ok {
						newArr = append(newArr, valueArr...)
					} else {
						newArr = append(newArr, slot)
					}
					obj[extractKey] = newArr
				}
			} else {
				// Create new field
				if valueArr, ok := slot.([]any); ok {
					obj[extractKey] = valueArr
				} else {
					obj[extractKey] = []any{slot}
				}
			}
		} else {
			// Create new object with array field
			var newValue any
			if valueArr, ok := slot.([]any); ok {
				newValue = valueArr
			} else {
				newValue = []any{slot}
			}
			newObj := map[string]any{extractKey: newValue}
			arr[i] = newObj
		}
	}
	return nil
}

func (p *Processor) setValueJSONPointerWithCreation(data any, path string, value any, createPaths bool) error {
	if path == "/" {
		return fmt.Errorf("cannot set root value")
	}

	// Canonical tokenizer (see internal.SplitJSONPointer): the same parseJSONPointer Get uses.
	// Tokens arrive unescaped ("~0"/"~1" already decoded), so the per-segment "~" unescape the
	// hand-rolled split needed is gone, and overflow digit tokens now error like Get's pointer
	// parser instead of silently becoming object keys.
	segments, err := internal.SplitJSONPointer(path)
	if err != nil {
		return err
	}

	// Handle array extension for JSON Pointer
	return p.setValueJSONPointerWithArrayExtension(data, segments, value, createPaths)
}

func (p *Processor) setValueJSONPointerWithArrayExtension(data any, segments []string, value any, createPaths bool) error {
	if len(segments) == 0 {
		return fmt.Errorf("no segments provided")
	}

	// Navigate to parent segments. Tokens arrive unescaped from internal.SplitJSONPointer.
	current := data
	for i := 0; i < len(segments)-1; i++ {
		segment := segments[i]

		next, err := p.createPathSegmentForJSONPointerWithExtension(current, segment, segments, i, createPaths)
		if err != nil {
			return err
		}
		current = next
	}

	// Set final value
	finalSegment := segments[len(segments)-1]

	return p.setJSONPointerFinalValue(current, finalSegment, value)
}

func (p *Processor) createPathSegmentForJSONPointerWithExtension(current any, segment string, allSegments []string, currentIndex int, createPaths bool) (any, error) {
	switch v := current.(type) {
	case map[string]any:
		if val, exists := v[segment]; exists {
			return val, nil
		}
		// Missing intermediates are created only with CreatePaths: with it unset, refuse here —
		// matching navigateToProperty's contract and message; a NEW FINAL key on an existing map
		// stays settable regardless (setJSONPointerFinalValue, same
		// as the dot walker's setValueForProperty).
		if !createPaths {
			return nil, fmt.Errorf("property '%s' not found", segment)
		}
		// Create missing property
		var newContainer any
		if currentIndex+1 < len(allSegments) {
			nextSegment := allSegments[currentIndex+1]
			if p.isArrayIndex(nextSegment) {
				newContainer = make([]any, 0)
			} else {
				newContainer = make(map[string]any)
			}
		} else {
			newContainer = make(map[string]any)
		}
		v[segment] = newContainer
		return newContainer, nil

	case []any:
		// Parse via ParseArrayIndex, not strconv.Atoi — Atoi accepts "+5" (RFC 6901 indices
		// are digits without sign), so a "+N" segment is a property key everywhere, never
		// an array index. IsCanonicalIndexToken applies the same rule to leading zeros:
		// "01" is the object key "01", never index 1 — matching the Get pointer parser
		// (internal.parseJSONPointer) so one token addresses one target on every operation.
		if index, ok := internal.ParseArrayIndex(segment); ok && internal.IsCanonicalIndexToken(segment) {
			// Negative pointer indices resolve from the end — the same token must mean
			// the same element in Get, Delete and Set (e.g. "/m/-1/0" reads the first
			// element of the last sub-array on every operation).
			if index < 0 {
				normalized, nerr := normalizeNegativeIndex(index, len(v))
				if nerr != nil {
					return nil, fmt.Errorf("invalid array index for JSON Pointer: %s (%v)", segment, nerr)
				}
				return v[normalized], nil
			}
			if index < len(v) {
				return v[index], nil
			}
			if index >= len(v) {
				// SECURITY: bound memory amplification from a user-supplied index.
				if index > maxArrayExtension {
					return nil, errExtensionExceeded("array_extension", "array index", index, "")
				}
				// Out-of-bounds intermediate array extension via JSON Pointer is unsupported:
				// this function navigates into the array but has no reference to its parent,
				// so it cannot propagate a newly allocated (longer) slice back into the document.
				// Fail loudly instead of allocating an extended slice and discarding it. Array
				// extension IS supported on the dot-notation path (extendArrayAndSetValue),
				// which navigates to the parent first.
				return nil, &JsonsError{
					Op:      "array_extension",
					Message: "cannot extend array via JSON Pointer: parent reference unavailable; use dot-notation path for extension",
					Err:     errOperationFailed,
				}
			}
		}
		return nil, fmt.Errorf("invalid array index for JSON Pointer: %s", segment)

	default:
		return nil, fmt.Errorf("cannot navigate through %T with segment %s", current, segment)
	}
}

func (p *Processor) setJSONPointerFinalValue(current any, segment string, value any) error {
	switch v := current.(type) {
	case map[string]any:
		v[segment] = value
		return nil
	case []any:
		// ParseArrayIndex, not strconv.Atoi — see the navigation
		// site above ("+5" is a property key, not an RFC 6901 array index);
		// IsCanonicalIndexToken extends the rule to leading zeros ("01" is a key).
		if index, ok := internal.ParseArrayIndex(segment); ok && internal.IsCanonicalIndexToken(segment) {
			// Negative pointer indices resolve from the end, mirroring the navigation
			// site above and Get/Delete on the same syntax ("/arr/-1" is the last
			// element on every operation; previously Set alone rejected the token).
			if index < 0 {
				normalized, nerr := normalizeNegativeIndex(index, len(v))
				if nerr != nil {
					return fmt.Errorf("invalid array index: %s (%v)", segment, nerr)
				}
				v[normalized] = value
				return nil
			}
			if index < len(v) {
				v[index] = value
				return nil
			}
			// SECURITY: bound memory amplification from a user-supplied index.
			if index > maxArrayExtension {
				return errExtensionExceeded("array_extension", "array index", index, segment)
			}
			// Out-of-bounds extension via JSON Pointer is unsupported. This function receives
			// the target container, not its parent, so it cannot propagate a newly allocated
			// (longer) slice back into the document. Extending in place would mutate only a local
			// slice header — the parent retains the original length and the new element
			// is silently lost (data-loss bug). Fail loudly instead. Array extension IS supported
			// on the dot-notation path (extendArrayAndSetValue), which navigates
			// to the parent first.
			return &JsonsError{
				Op:      "array_extension",
				Path:    segment,
				Message: fmt.Sprintf("cannot extend array via JSON Pointer past length %d (index %d); use dot-notation path for extension", len(v), index),
				Err:     errOperationFailed,
			}
		}
		return fmt.Errorf("invalid array index: %s", segment)
	default:
		return fmt.Errorf("cannot set value on type %T", current)
	}
}
