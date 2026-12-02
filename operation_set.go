package json

import (
	"fmt"
	"strings"

	"github.com/cybergodev/json/internal"
)

func (p *Processor) setValueAtPathWithOptions(data any, path string, value any, createPaths bool) error {
	if path == "" || path == "." {
		return fmt.Errorf("cannot set root value")
	}

	// Use advanced path parsing for full feature support
	return p.setValueAdvancedPath(data, path, value, createPaths)
}

func (p *Processor) setValueAdvancedPath(data any, path string, value any, createPaths bool) error {
	// R5 (M33 parity with Delete): the built-in JSON Pointer branch assumes
	// '/' is Pointer syntax. With a processor-level CustomPathParser the
	// parser owns '/' interpretation, so the branch is skipped and the path
	// runs the SAME dispatch cascade a non-'/' path takes — the dot-notation
	// walker for simple shapes, the recursive engine (which reads the parser
	// through getCachedPathSegments) for complex ones like "/x[*]".
	if strings.HasPrefix(path, "/") && p.config.CustomPathParser == nil {
		return p.setValueJSONPointerWithCreation(data, path, value, createPaths)
	}

	// Check for append syntax [+] - this takes priority
	if strings.Contains(path, "[+]") {
		return p.setValueDotNotationWithCreation(data, path, value, createPaths)
	}

	// Check if this is a simple array index access that might need extension.
	// Custom path parsers route below — their syntax is never "simple" by
	// the built-in rules (D-002/M33).
	if createPaths && p.config.CustomPathParser == nil && p.isSimpleArrayIndexPath(path) {
		// Use dot notation handler for simple array index access with extension support
		return p.setValueDotNotationWithCreation(data, path, value, createPaths)
	}

	// Check if this is a complex path that should use RecursiveProcessor
	// But exclude simple array slice paths that need array extension support
	if p.isComplexPath(path) && !p.isSimpleArraySlicePath(path) {
		// Use cached RecursiveProcessor for complex paths like flat extraction
		_, err := p.recursiveProcessor.processRecursivelyWithOptions(data, path, opSet, value, createPaths)
		return err
	}

	// Use dot notation with segments for simple paths
	return p.setValueDotNotationWithCreation(data, path, value, createPaths)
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

	// Check if it's a simple property.array[slice] pattern
	// Count the number of bracket pairs
	openBrackets := strings.Count(path, "[")
	closeBrackets := strings.Count(path, "]")

	// Should have exactly one bracket pair for simple slice
	if openBrackets != 1 || closeBrackets != 1 {
		return false
	}

	// Find the bracket positions
	bracketStart := strings.Index(path, "[")
	bracketEnd := strings.Index(path, "]")

	if bracketStart == -1 || bracketEnd == -1 || bracketEnd <= bracketStart {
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

	// A slice followed by further segments (e.g. "[0:2].name" or "a[0:2].b") is an
	// intermediate slice. The dot-notation path cannot navigate THROUGH a slice, so
	// route intermediate slices to the RecursiveProcessor, which distributes the
	// Set across every element in the range. Only a terminal slice (nothing after
	// ']', e.g. "arr[0:2]") stays here so that array extension (createPaths past
	// the current length) keeps working via the dot-notation path.
	if bracketEnd < len(path)-1 {
		return false
	}

	// A negative-step (reverse) slice such as [::-1] or [::-2] is handled by the
	// RecursiveProcessor, which iterates the index set correctly in either
	// direction. The dot-notation path assumes a positive step (its array
	// extension logic and assignValueToSlice loop only go forward), so a reverse
	// slice would silently have its step flipped to +1 here. Reverse slices do
	// not extend the array, so routing them to the recursive path loses nothing.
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
	// which distributes the Set across every matching element. This is SEMANTIC
	// dispatch (single-value vs all-elements semantics), no longer a parser
	// compensation: since M20 (AD-002) splitPath delegates to the canonical
	// parser and represents [*] correctly as WildcardSegment — but the
	// dot-notation walker has no wildcard handler, so the route stays.
	if strings.Contains(path, "*") {
		return false
	}

	// Check if it's a simple pattern like "property[index]" or "property.subprop[index]"
	// Count the number of bracket pairs
	openBrackets := strings.Count(path, "[")
	closeBrackets := strings.Count(path, "]")

	// Should have exactly one bracket pair for simple index access
	if openBrackets != 1 || closeBrackets != 1 {
		return false
	}

	// Find the bracket positions
	bracketStart := strings.Index(path, "[")
	bracketEnd := strings.Index(path, "]")

	if bracketStart == -1 || bracketEnd == -1 || bracketEnd <= bracketStart {
		return false
	}

	return true
}

func (p *Processor) setValueWithSegments(data any, segments []internal.PathSegment, value any, createPaths bool) error {
	if len(segments) == 0 {
		return fmt.Errorf("no segments provided")
	}

	// Check if the last segment is an append operation
	finalSegment := segments[len(segments)-1]
	if finalSegment.Type == internal.AppendSegment {
		return p.handleAppendOperation(data, segments, value, createPaths)
	}

	// Navigate to the parent of the target
	current := data
	for i := 0; i < len(segments)-1; i++ {
		next, err := p.navigateToSegment(current, segments[i], createPaths, segments, i)
		if err != nil {
			return err
		}
		current = next
	}

	// Special handling for array index or slice access that might need extension
	if createPaths && (finalSegment.Type == internal.ArrayIndexSegment || finalSegment.Type == internal.ArraySliceSegment) {
		return p.setValueForArrayIndexWithExtension(current, finalSegment, value, data, segments)
	}

	// D-002: the arrayExtensionSignal dispatch that used to live here was
	// unreachable — every createPaths index/slice final segment is
	// intercepted by the WithExtension call above, and the signal producers
	// below only fire when createPaths is true. The signal type and its
	// three handlers were removed; the producers now return plain errors.

	return p.setValueForSegment(current, finalSegment, value, createPaths)
}

// handleAppendOperation handles the [+] append syntax
// It navigates to the parent container and appends the value to the array
func (p *Processor) handleAppendOperation(data any, segments []internal.PathSegment, value any, createPaths bool) error {
	if len(segments) < 2 {
		return fmt.Errorf("append operation requires a parent path before [+]")
	}

	// Navigate to the target array, tracking its parent container along the
	// way. The parent is the container reached after len(segments)-2 steps —
	// the same value the previous implementation re-navigated from scratch in
	// a second, duplicate pass.
	current := data
	parent := data
	for i := 0; i < len(segments)-1; i++ {
		next, err := p.navigateToSegment(current, segments[i], createPaths, segments, i)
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
	return p.appendAndSetParent(parent, arraySegment, arr, value)
}

// appendAndSetParent appends value to arr and updates the parent container
func (p *Processor) appendAndSetParent(parent any, arraySegment internal.PathSegment, arr []any, value any) error {
	// Append the value(s) to the array
	switch v := value.(type) {
	case []any:
		// Expand slice and append all elements
		arr = append(arr, v...)
	default:
		// Append single value
		arr = append(arr, v)
	}

	// Now set the updated array back to the parent
	switch parent := parent.(type) {
	case map[string]any:
		parent[arraySegment.Key] = arr
		return nil
	case map[any]any:
		parent[arraySegment.Key] = arr
		return nil
	case []any:
		// Parent is an array, so arraySegment should be an index
		if arraySegment.Type == internal.ArrayIndexSegment {
			// AD-002 P0/P2: normalize negative indices via the shared
			// write-back helper — the raw segment index previously reached
			// this point unnormalized (arr[-1][+] rejected while arr[1][+]
			// succeeded on the same document).
			idx, nerr := resolveParentArrayIndex(arraySegment.Index, len(parent))
			if nerr != nil {
				return nerr
			}
			parent[idx] = arr
			return nil
		}
		// AD-002 P1 (R4): this walker branch is the only handler for
		// {field}[+] paths (the [+] route short-circuits into dot-notation
		// before the recursive engine), and it supports a single parent
		// object only — an array-of-objects parent has no distribution here.
		// Use explicit element paths (a[0]{b}[+]) for per-element appends.
		return fmt.Errorf("invalid segment type for array parent in append operation (walker {field}[+] append supports a single parent object; use explicit element indexes for array parents)")
	default:
		return fmt.Errorf("cannot update array in parent type %T", parent)
	}
}

func (p *Processor) setValueDotNotationWithCreation(data any, path string, value any, createPaths bool) error {
	// AD-002 P1 (C4): a custom parser returns ITS OWN storage — assigning it
	// into this pooled pointer made putPathSegments pool the parser's slice,
	// so a later standard-processor borrower would append into (and corrupt)
	// storage the parser may still hold. Custom-parser results never enter
	// the segment pool.
	if p.config.CustomPathParser != nil {
		segments, err := parsePathGuarded(p.config.CustomPathParser, path)
		if err != nil {
			return err
		}
		return p.setValueWithSegments(data, segments, value, createPaths)
	}

	// Parse path into segments
	segments := p.getPathSegments()
	defer p.putPathSegments(segments)

	var err error
	*segments, err = p.splitPath(path, *segments)
	if err != nil {
		return err
	}

	return p.setValueWithSegments(data, *segments, value, createPaths)
}

func (p *Processor) setValueForSegment(current any, segment internal.PathSegment, value any, createPaths bool) error {
	switch segment.Type {
	case internal.PropertySegment:
		return p.setValueForProperty(current, segment.Key, value, createPaths)
	case internal.ArrayIndexSegment:
		index := segment.Index
		return p.setValueForArrayIndex(current, index, value, createPaths)
	case internal.ArraySliceSegment:
		return p.setValueForArraySlice(current, segment, value, createPaths)
	case internal.ExtractSegment:
		return p.setValueForExtract(current, segment, value, createPaths)
	default:
		return fmt.Errorf("unsupported segment type for set: %v", segment.Type.String())
	}
}

func (p *Processor) setValueForProperty(current any, property string, value any, createPaths bool) error {
	if containerSetProperty(current, property, value) {
		return nil
	}
	if createPaths {
		// Cannot convert non-map types to map for property setting
		// This is a fundamental limitation.
		// AD-002 P1 (R3): Get resolves a property on an ARRAY parent with
		// distributed semantics ("g.a" reads .a from every element); this
		// walker does not — spell writes element-explicitly.
		return fmt.Errorf("cannot convert %T to map for property setting (Get distributes property reads across array elements; for writes use explicit element paths like g[0].a or g[*].a)", current)
	}
	return fmt.Errorf("cannot set property '%s' on type %T", property, current)
}

// Array extension and index/slice operations

func (p *Processor) setValueForArrayIndexWithExtension(current any, segment internal.PathSegment, value any, rootData any, segments []internal.PathSegment) error {
	switch segment.Type {
	case internal.ArrayIndexSegment:
		return p.setValueForArrayIndexWithAutoExtension(current, segment, value, rootData, segments)
	case internal.ArraySliceSegment:
		return p.setValueForArraySliceWithAutoExtension(current, segment, value, rootData, segments)
	default:
		return fmt.Errorf("unsupported segment type for array extension: %s", segment.Type.String())
	}
}

func (p *Processor) setValueForArrayIndexWithAutoExtension(current any, segment internal.PathSegment, value any, rootData any, segments []internal.PathSegment) error {
	// Get the array index from the segment
	index := segment.Index

	switch v := current.(type) {
	case []any:
		idx, err := normalizeNegativeIndexAllowExtend(index, len(v))
		if err != nil {
			return err
		}

		if idx >= len(v) {
			// Need to extend the array - find the parent and replace the array
			return p.extendArrayAndSetValue(rootData, segments, idx, value)
		}

		// Set value within bounds
		v[idx] = value
		return nil

	default:
		return fmt.Errorf("cannot set array index %d on type %T", index, current)
	}
}

func (p *Processor) setValueForArraySliceWithAutoExtension(current any, segment internal.PathSegment, value any, rootData any, segments []internal.PathSegment) error {
	arr, ok := current.([]any)
	if !ok {
		return fmt.Errorf("cannot set slice on type %T", current)
	}

	// Get slice parameters
	start, end, step, err := p.getSliceParameters(segment, len(arr))
	if err != nil {
		return err
	}

	// AD-002 M8: an empty range must not silently grow the array — the old
	// path either no-op'd (in bounds) or made([]any, end) and wrote nothing
	// (extension), both reporting success while the CreatePaths=false sibling
	// rejects the same input with "invalid slice range".
	if start >= end {
		return fmt.Errorf("invalid slice range: [%d:%d] for array length %d", start, end, len(arr))
	}

	// Check if we need to extend the array
	maxIndex := end - 1
	if maxIndex >= len(arr) {
		// Need to extend the array
		return p.extendArrayAndSetSliceValue(rootData, segments, start, end, step, value)
	}

	// Set values within bounds
	for i := start; i < end; i += step {
		if i >= 0 && i < len(arr) {
			arr[i] = value
		}
	}

	return nil
}

func (p *Processor) getSliceParameters(segment internal.PathSegment, arrayLength int) (start, end, step int, err error) {
	// Default values
	start = 0
	end = arrayLength
	step = 1
	// AD-002 P3 (disclosure): this walker walks slices FORWARD only — a
	// negative step would be silently read as +1 here. Built-in negative-step
	// syntax is routed to the recursive engine before this point
	// (isSimpleArraySlicePath), but a CustomPathParser segment with
	// Step < 0 that "looks like" a simple slice can still arrive: its reverse
	// semantics are not honored. Mirror the routing guard if that combination
	// matters for a custom grammar.
	// R6 (M5): a non-positive step now ERRORS instead of silently clamping to
	// 1 — the CreatePaths=false sibling (assignValueToSlice) rejects the same
	// segment with "step must be positive", so the two slice-parameter
	// derivations no longer disagree on the identical input.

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

	if step <= 0 {
		return 0, 0, 0, fmt.Errorf("step must be positive: %d", step)
	}

	// Ensure start is non-negative
	if start < 0 {
		start = 0
	}

	return start, end, step, nil
}

func (p *Processor) extendArrayAndSetSliceValue(rootData any, segments []internal.PathSegment, start, end, step int, value any) error {
	if len(segments) == 0 {
		return fmt.Errorf("no segments provided")
	}

	// SECURITY: bound memory amplification from a user-supplied slice end, mirroring
	// extendArrayAndSetValue below. Without this, Set(`{"a":[]}`, "a[0:999999999]", v)
	// would allocate a multi-GB slice via make([]any, end) with end taken directly
	// from the path.
	if end < 0 || end > maxArrayExtension {
		return &JsonsError{
			Op:      "array_extension",
			Message: fmt.Sprintf("slice end %d out of allowed range [0, %d]", end, maxArrayExtension),
			Err:     ErrSizeLimit,
		}
	}

	// AD-002 M8: never grow an array for an empty range — the write loop below
	// would run zero iterations and report success on a silently-modified
	// document (e.g. [] became [null,null,null] for a[5:3]).
	if start >= end {
		return fmt.Errorf("invalid slice range: [%d:%d]", start, end)
	}

	// D-002/R9 (m12): a single-segment slice path targets the ROOT container
	// itself — there is no parent reference to swap an extended array into.
	// The previous zero-value arrayContainerSegment silently targeted
	// root[0] (extending the WRONG array whenever it happened to be []any) or
	// errored with a misleading "nested array" message. Fail explicitly,
	// matching handleAppendOperation's root-append rejection.
	if len(segments) < 2 {
		return &JsonsError{
			Op:      "array_extension",
			Message: "cannot extend the root array: slice/index extension requires a parent path",
			Err:     errOperationFailed,
		}
	}

	// For array extension, we need to navigate to the parent of the array container
	current := rootData
	for i := 0; i < len(segments)-2; i++ {
		next, err := p.navigateToSegment(current, segments[i], true, segments, i)
		if err != nil {
			return fmt.Errorf("failed to navigate to segment %d: %w", i, err)
		}
		current = next
	}

	// Get the array container segment (the slice access segment has no role
	// once the single-segment fallback above was removed — D-002/R9 m12)
	arrayContainerSegment := segments[len(segments)-2]

	// Handle different parent types
	switch v := current.(type) {
	case map[string]any:
		// Get the property name from the array container segment
		propertyName := arrayContainerSegment.Key

		// Get or create the array
		var currentArr []any
		if existingArr, ok := v[propertyName].([]any); ok {
			currentArr = existingArr
		} else {
			currentArr = []any{}
		}

		// Create extended array
		extendedArr := make([]any, end)
		copy(extendedArr, currentArr)

		// Set values in the slice range
		for i := start; i < end; i += step {
			if i >= 0 && i < len(extendedArr) {
				extendedArr[i] = value
			}
		}

		// Replace the array in parent
		v[propertyName] = extendedArr
		return nil

	case []any:
		// Parent is array - this would be for nested array access
		// AD-002 P0/P2: normalize negative parent indices via the shared
		// write-back helper (a.-1.<ext> previously failed with the raw -1).
		parentIndex := arrayContainerSegment.Index
		normalized, nerr := resolveParentArrayIndex(parentIndex, len(v))
		if nerr != nil {
			return fmt.Errorf("cannot extend nested array: %w", nerr)
		}
		if nestedArr, ok := v[normalized].([]any); ok {
			// Create extended nested array
			extendedArr := make([]any, end)
			copy(extendedArr, nestedArr)

			// Set values in the slice range
			for i := start; i < end; i += step {
				if i >= 0 && i < len(extendedArr) {
					extendedArr[i] = value
				}
			}

			// Replace the nested array
			v[normalized] = extendedArr
			return nil
		}
		return fmt.Errorf("cannot extend nested array at index %d", parentIndex)

	default:
		return fmt.Errorf("cannot extend array in parent of type %T", current)
	}
}

func (p *Processor) extendArrayAndSetValue(rootData any, segments []internal.PathSegment, targetIndex int, value any) error {
	if len(segments) == 0 {
		return fmt.Errorf("no segments provided")
	}

	// SECURITY: bound memory amplification from a user-supplied index. Without
	// this, Set(`{"a":[]}`, "a/9999999999", v) would allocate a multi-GB slice.
	if targetIndex < 0 || targetIndex > maxArrayExtension {
		return &JsonsError{
			Op:      "array_extension",
			Message: fmt.Sprintf("array index %d out of allowed range [0, %d]", targetIndex, maxArrayExtension),
			Err:     ErrSizeLimit,
		}
	}

	// For array extension, we need to navigate to the parent of the array container
	// not the array itself. So we navigate to len(segments)-2 instead of len(segments)-1
	current := rootData
	for i := 0; i < len(segments)-2; i++ {
		next, err := p.navigateToSegment(current, segments[i], true, segments, i)
		if err != nil {
			return fmt.Errorf("failed to navigate to segment %d: %w", i, err)
		}
		current = next
	}

	// D-002/R9 (m12): single-segment index paths target the ROOT container —
	// no parent reference to swap an extended array into. Error explicitly
	// (the previous zero-value arrayContainerSegment silently targeted
	// root[0]); see extendArrayAndSetSliceValue for the full rationale.
	if len(segments) < 2 {
		return &JsonsError{
			Op:      "array_extension",
			Message: "cannot extend the root array: slice/index extension requires a parent path",
			Err:     errOperationFailed,
		}
	}

	// Get the array container segment (the access segment has no role once the
	// single-segment fallback above was removed — D-002/R9 m12)
	arrayContainerSegment := segments[len(segments)-2]

	// Handle different parent types
	switch v := current.(type) {
	case map[string]any:
		// Get the property name from the array container segment
		propertyName := arrayContainerSegment.Key

		// Get or create the array
		var currentArr []any
		if existingArr, ok := v[propertyName].([]any); ok {
			currentArr = existingArr
		} else {
			currentArr = []any{}
		}

		// Create extended array
		extendedArr := make([]any, targetIndex+1)
		copy(extendedArr, currentArr)
		extendedArr[targetIndex] = value

		// Replace the array in parent
		v[propertyName] = extendedArr
		return nil

	case []any:
		// Parent is array - this would be for nested array access
		// The arrayContainerSegment.Index should give us the parent array index
		// AD-002 P0/P2: normalize negative parent indices via the shared helper.
		parentIndex := arrayContainerSegment.Index
		normalized, nerr := resolveParentArrayIndex(parentIndex, len(v))
		if nerr != nil {
			return fmt.Errorf("cannot extend nested array: %w", nerr)
		}
		if nestedArr, ok := v[normalized].([]any); ok {
			// Create extended nested array
			extendedArr := make([]any, targetIndex+1)
			copy(extendedArr, nestedArr)
			extendedArr[targetIndex] = value

			// Replace the nested array
			v[normalized] = extendedArr
			return nil
		}
		return fmt.Errorf("cannot extend nested array at index %d", parentIndex)

	default:
		return fmt.Errorf("cannot extend array in parent of type %T", current)
	}
}

func (p *Processor) setValueForArrayIndex(current any, index int, value any, _ bool) error {
	switch v := current.(type) {
	case []any:
		idx, err := normalizeNegativeIndexAllowExtend(index, len(v))
		if err != nil {
			return err
		}

		if idx >= len(v) {
			// D-002: the createPaths branch used to return an
			// arrayExtensionSignal for the parent to handle — unreachable,
			// because Set intercepts every createPaths index/slice final
			// segment via setValueForArrayIndexWithExtension before this
			// runs. A plain error is returned for any residual path.
			return fmt.Errorf("array index %d out of bounds (length %d)", idx, len(v))
		}

		v[idx] = value
		return nil
	default:
		return fmt.Errorf("cannot set array index %d on type %T", index, current)
	}
}

func (p *Processor) setValueForArraySlice(current any, segment internal.PathSegment, value any, _ bool) error {
	// This method is called on the array itself, so we need to handle array extension differently
	// The problem is that we can't modify the parent reference from here
	// We need to return an error that indicates array extension is needed

	arr, ok := current.([]any)
	if !ok {
		return fmt.Errorf("cannot perform slice operation on type %T", current)
	}

	// Use slice parameters from segment
	start := 0
	end := len(arr)
	step := 1

	if segment.HasStart() {
		start = segment.Index // Index stores start for slices
	}
	if segment.HasEnd() {
		end = segment.End
	}
	if segment.HasStep() {
		step = segment.Step
	}

	// Handle negative indices
	if start < 0 {
		start = len(arr) + start
	}
	if end < 0 {
		end = len(arr) + end
	}

	// Bounds checking
	if start < 0 {
		start = 0
	}

	// Check if we need to extend the array
	if end > len(arr) {
		// D-002: the createPaths branch used to return an
		// arrayExtensionSignal for the parent to handle — unreachable,
		// because Set intercepts every createPaths index/slice final segment
		// via setValueForArrayIndexWithExtension before this runs.
		return fmt.Errorf("slice end %d out of bounds for array length %d", end, len(arr))
	}

	if start >= end {
		return fmt.Errorf("invalid slice range [%d:%d]", start, end)
	}

	// Assign value to slice (within current bounds)
	return p.assignValueToSlice(arr, start, end, step, value)
}

// Navigation methods for path traversal

func (p *Processor) navigateToSegment(current any, segment internal.PathSegment, createPaths bool, allSegments []internal.PathSegment, currentIndex int) (any, error) {
	switch segment.Type {
	case internal.PropertySegment:
		return p.navigateToProperty(current, segment.Key, createPaths, allSegments, currentIndex)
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
		return p.navigateToExtraction(current, segment, createPaths, allSegments, currentIndex)
	default:
		return nil, fmt.Errorf("unsupported segment type: %v", segment.Type.String())
	}
}

func (p *Processor) navigateToExtraction(current any, segment internal.PathSegment, createPaths bool, allSegments []internal.PathSegment, currentIndex int) (any, error) {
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
			// Create the field if it doesn't exist
			newContainer, err := p.createContainerForNextSegment(allSegments, currentIndex)
			if err != nil {
				return nil, err
			}
			obj[field] = newContainer
			return newContainer, nil
		}
	}

	return nil, fmt.Errorf("extraction field '%s' not found", field)
}

func (p *Processor) navigateToProperty(current any, property string, createPaths bool, allSegments []internal.PathSegment, currentIndex int) (any, error) {
	if val, ok := containerGetProperty(current, property); ok {
		return val, nil
	}
	if !containerIsMap(current) {
		return nil, fmt.Errorf("cannot access property '%s' on type %T", property, current)
	}
	if createPaths {
		newContainer, err := p.createContainerForNextSegment(allSegments, currentIndex)
		if err != nil {
			return nil, err
		}
		containerSetProperty(current, property, newContainer)
		return newContainer, nil
	}
	return nil, fmt.Errorf("property '%s' not found", property)
}

func (p *Processor) createContainerForNextSegment(allSegments []internal.PathSegment, currentIndex int) (any, error) {
	if currentIndex+1 >= len(allSegments) {
		// AD-002 P3: defensive — unreachable via the current callers (both
		// navigation loops enter with currentIndex <= len-2), but kept so a
		// future caller cannot silently create for a NON-existent next
		// segment; the old comment described this as a routine path.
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
		// AD-002 P1 (O1): [+] past a missing path previously fell to the
		// default map container, so DefaultConfig (CreatePaths=true) built a
		// map and appendAndSetParent then rejected it ("cannot append to
		// non-array type map") — the combination could never succeed and the
		// error pointed at the wrong cause.
		return make([]any, 0), nil
	case internal.ArraySliceSegment:
		// For slice access, we need to create an array large enough for the slice
		end := 0
		if nextSegment.HasEnd() {
			end = nextSegment.End
		}
		if end > 0 {
			// SECURITY: same memory-amplification bound as the two extension
			// sites (extendArrayAndSetSliceValue / extendArrayAndSetValue).
			// R6 (m5): this third allocation site previously had no check —
			// its bound was only the accidental equality of internal's
			// maxArrayIndex with this package's maxArrayExtension.
			if end > maxArrayExtension {
				return nil, &JsonsError{
					Op:      "array_extension",
					Message: fmt.Sprintf("slice end %d exceeds maximum %d", end, maxArrayExtension),
					Err:     ErrSizeLimit,
				}
			}
			return make([]any, end), nil
		}
		return make([]any, 0), nil
	default:
		return make(map[string]any), nil // Default to object
	}
}

// Extraction-related set operations

func (p *Processor) setValueForExtract(current any, segment internal.PathSegment, value any, _ bool) error {
	field := segment.Key
	if field == "" {
		return fmt.Errorf("invalid extraction syntax: %s", segment.String())
	}

	// Handle array extraction
	if arr, ok := current.([]any); ok {
		if segment.IsFlatExtract() {
			return p.setValueForArrayExtractFlat(arr, field, value)
		}
		return p.setValueForArrayExtract(arr, field, value)
	}

	// Handle single object
	if obj, ok := current.(map[string]any); ok {
		obj[field] = value
		return nil
	}

	return fmt.Errorf("cannot perform extraction set on type %T", current)
}

func (p *Processor) setValueForArrayExtract(arr []any, extractKey string, value any) error {
	for i, item := range arr {
		if obj, ok := item.(map[string]any); ok {
			obj[extractKey] = value
		} else {
			// Create new object if item is not a map
			newObj := map[string]any{extractKey: value}
			arr[i] = newObj
		}
	}
	return nil
}

func (p *Processor) setValueForArrayExtractFlat(arr []any, extractKey string, value any) error {
	// For flat extraction, we need to handle nested arrays
	for i, item := range arr {
		if obj, ok := item.(map[string]any); ok {
			// Check if the field contains an array that should be flattened
			if existingValue, exists := obj[extractKey]; exists {
				if existingArr, ok := existingValue.([]any); ok {
					// Flatten the value into the existing array
					if valueArr, ok := value.([]any); ok {
						// Merge arrays
						existingArr = append(existingArr, valueArr...)
						obj[extractKey] = existingArr
					} else {
						// Add single value to array
						existingArr = append(existingArr, value)
						obj[extractKey] = existingArr
					}
				} else {
					// Convert existing value to array and add new value
					newArr := []any{existingValue}
					if valueArr, ok := value.([]any); ok {
						newArr = append(newArr, valueArr...)
					} else {
						newArr = append(newArr, value)
					}
					obj[extractKey] = newArr
				}
			} else {
				// Create new field
				if valueArr, ok := value.([]any); ok {
					obj[extractKey] = valueArr
				} else {
					obj[extractKey] = []any{value}
				}
			}
		} else {
			// Create new object with array field
			var newValue any
			if valueArr, ok := value.([]any); ok {
				newValue = valueArr
			} else {
				newValue = []any{value}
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

	// Remove leading slash and split
	pathWithoutSlash := path[1:]
	segments := strings.Split(pathWithoutSlash, "/")

	// Handle array extension for JSON Pointer
	return p.setValueJSONPointerWithArrayExtension(data, segments, value, createPaths)
}

func (p *Processor) setValueJSONPointerWithArrayExtension(data any, segments []string, value any, createPaths bool) error {
	if len(segments) == 0 {
		return fmt.Errorf("no segments provided")
	}

	// Navigate to parent segments
	current := data
	for i := 0; i < len(segments)-1; i++ {
		segment := segments[i]

		// Unescape JSON Pointer characters
		if strings.Contains(segment, "~") {
			segment = internal.UnescapeJSONPointer(segment)
		}

		next, err := p.createPathSegmentForJSONPointerWithExtension(current, segment, segments, i, createPaths)
		if err != nil {
			return err
		}
		current = next
	}

	// Set final value
	finalSegment := segments[len(segments)-1]
	if strings.Contains(finalSegment, "~") {
		finalSegment = internal.UnescapeJSONPointer(finalSegment)
	}

	return p.setJSONPointerFinalValue(current, finalSegment, value)
}

func (p *Processor) createPathSegmentForJSONPointerWithExtension(current any, segment string, allSegments []string, currentIndex int, createPaths bool) (any, error) {
	switch v := current.(type) {
	case map[string]any:
		if val, exists := v[segment]; exists {
			return val, nil
		}
		// R6 (C3): the Pointer branch historically created missing
		// intermediates unconditionally — Set("{}", "/x/y") on a
		// CreatePaths=false processor grew the document with a nil error,
		// while the identical dot spelling correctly refused. Match
		// navigateToProperty's contract and message; a NEW FINAL key on an
		// existing map stays settable regardless (setJSONPointerFinalValue,
		// same as the dot walker's setValueForProperty).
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
		// AD-002 P2: parse via ParseArrayIndex, not strconv.Atoi — Atoi
		// accepted "+5" (RFC 6901 indices are digits without sign), so Set
		// wrote array slot 5 while Get on the same pointer treated "+5" as a
		// property key and could never read it back. Both layers now share
		// one grammar: a "+N" segment is a property key everywhere.
		if index, ok := internal.ParseArrayIndex(segment); ok {
			if index >= 0 && index < len(v) {
				return v[index], nil
			}
			if index >= len(v) {
				// SECURITY: bound memory amplification from a user-supplied index.
				if index > maxArrayExtension {
					return nil, &JsonsError{
						Op:      "array_extension",
						Message: fmt.Sprintf("array index %d exceeds maximum %d", index, maxArrayExtension),
						Err:     ErrSizeLimit,
					}
				}
				// Out-of-bounds intermediate array extension via JSON Pointer is
				// unsupported: this function navigates into the array but has no
				// reference to its parent, so it cannot propagate a newly allocated
				// (longer) slice back into the document. Fail loudly instead of
				// allocating an extended slice and discarding it. Array extension IS
				// supported on the dot-notation path (extendArrayAndSetValue), which
				// navigates to the parent first.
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
		// AD-002 P2: ParseArrayIndex, not strconv.Atoi — see the navigation
		// site above ("+5" is a property key, not an RFC 6901 array index).
		if index, ok := internal.ParseArrayIndex(segment); ok {
			if index < 0 {
				return fmt.Errorf("invalid array index: %s", segment)
			}
			if index < len(v) {
				v[index] = value
				return nil
			}
			// SECURITY: bound memory amplification from a user-supplied index.
			if index > maxArrayExtension {
				return &JsonsError{
					Op:      "array_extension",
					Path:    segment,
					Message: fmt.Sprintf("array index %d exceeds maximum %d", index, maxArrayExtension),
					Err:     ErrSizeLimit,
				}
			}
			// Out-of-bounds extension via JSON Pointer is unsupported. This
			// function receives the target container, not its parent, so it
			// cannot propagate a newly allocated (longer) slice back into the
			// document. Extending in place would mutate only a local slice
			// header — the parent retains the original length and the new
			// element is silently lost (data-loss bug). Fail loudly instead.
			// Array extension IS supported on the dot-notation path
			// (extendArrayAndSetValue), which navigates to the parent first.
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
