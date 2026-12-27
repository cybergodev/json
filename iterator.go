package json

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"sync"
)

// IteratorControl represents control flags for iteration operations. Used by Foreach* functions to control iteration flow.
type IteratorControl int

const (
	// IteratorNormal continues iteration normally (the default control value).
	IteratorNormal IteratorControl = iota
	// IteratorContinue is a DISTINCT constant (not value-equal to IteratorNormal), treated identically by every dispatch point,
	// which only compare against IteratorBreak. Kept for API symmetry — skipping an item is implicit:
	// iteration continues regardless. Do not persist or exhaustively match control values: IteratorContinue != IteratorNormal.
	IteratorContinue
	// IteratorBreak stops iteration entirely
	IteratorBreak
)

// Iterator represents an iterator over JSON data for sequential access, supporting both arrays and objects.
// It is safe for use by a single goroutine; create separate iterators for concurrent access.
//
// Example:
//
//	data, _ := json.ParseAny(`{"a": 1, "b": 2}`)
//	iter := json.NewIterator(data)
//	for iter.HasNext() {
//	 value, _ := iter.Next()
//	 fmt.Println(value)
//	}
type Iterator struct {
	data     any
	position int
	keys     []string // Cached keys for map iteration
	keysOnce sync.Once
}

// NewIterator creates a new Iterator over the provided data. Creates an iterator for traversing arrays and objects.
//
// The optional cfg parameter is reserved for future configuration options, and maintains API consistency with other constructors.
// Currently no configuration options affect Iterator behavior.
//
// Example:
//
//	data, _ := json.ParseAny(`{"name": "Alice", "age": 30}`)
//	iter := json.NewIterator(data)
//	for iter.HasNext() {
//	 value, ok := iter.Next()
//	 if !ok {
//	 break
//	 }
//	 fmt.Println(value)
//	}
func NewIterator(data any, _ ...Config) *Iterator {
	// Note: cfg parameter is reserved for future use.
	// Currently Iterator does not use any configuration options.
	// The parameter is kept for API consistency.
	return &Iterator{
		data:     data,
		position: 0,
	}
}

// initKeysOnce lazily initializes cached keys for map iteration. Thread-safe via sync.Once;
// avoids allocating a new slice on every Next() call.
// Keys are sorted so iteration order is deterministic: Go randomizes map iteration order per iteration,
// so an unsorted copy made Next() yield key/value pairs in a different order on every Iterator construction.
func (it *Iterator) initKeysOnce() {
	it.keysOnce.Do(func() {
		if obj, ok := it.data.(map[string]any); ok {
			it.keys = make([]string, 0, len(obj))
			// Do not intern: these keys are transient (one-shot iteration), and interning would
			// retain them in a process-global cache and take its write lock per key for keys
			// that will never repeat.
			for k := range obj {
				it.keys = append(it.keys, k)
			}
			slices.Sort(it.keys)
		}
	})
}

// HasNext checks if there are more elements to iterate. Returns true if the iterator has not reached the end of the data.
// For arrays, checks if position < array length. For objects, checks if position < number of keys.
// NIL SAFETY (house convention, see Processor): a nil iterator reports no elements.
func (it *Iterator) HasNext() bool {
	if it == nil {
		return false
	}
	if arr, ok := it.data.([]any); ok {
		return it.position < len(arr)
	}
	if _, ok := it.data.(map[string]any); ok {
		// PERFORMANCE: the cached key slice avoids re-running reflect's MapKeys (an
		// allocation per call), not a len() — len is O(1) either way.
		it.initKeysOnce()
		return it.position < len(it.keys)
	}
	return false
}

// Next returns the next element and advances the iterator. Returns (value, true) if an element is available,
// or (nil, false) at the end. For arrays, returns the array element at the current position. For objects,
// returns the value at the current key position. NIL SAFETY: a nil iterator reports no elements.
func (it *Iterator) Next() (any, bool) {
	if !it.HasNext() {
		return nil, false
	}

	if arr, ok := it.data.([]any); ok {
		result := arr[it.position]
		it.position++
		return result, true
	}

	if obj, ok := it.data.(map[string]any); ok {
		// PERFORMANCE: Use cached keys instead of reflect.ValueOf(obj).MapKeys()
		// which allocates a new slice on every call
		it.initKeysOnce()
		if it.position < len(it.keys) {
			key := it.keys[it.position]
			it.position++
			return obj[key], true
		}
	}

	return nil, false
}

// Reset clears the iterator state and releases cached resources. After calling Reset,
// the iterator can be reused with new data via ResetWith.
// This is useful for reducing allocations when iterating over multiple JSON structures.
//
// NOTE: Not concurrency-safe. Do not call while another goroutine is iterating via HasNext()/Next(),
// or while ResetWith is called concurrently.
//
// Example:
//
//	iter := json.NewIterator(data1)
//	for iter.HasNext() {
//	 iter.Next()
//	}
//	iter.Reset() // Clear cached keys
//	iter.ResetWith(data2) // Reuse iterator with new data
func (it *Iterator) Reset() {
	if it == nil {
		return
	}
	it.data = nil
	it.position = 0
	// Clear cached keys to release memory
	it.keys = nil
	// Reset sync.Once to allow re-initialization with new data
	it.keysOnce = sync.Once{}
}

// ResetWith clears the iterator state and initializes it with new data. This allows reusing the iterator to avoid allocations.
//
// NOTE: Not concurrency-safe. Do not call while another goroutine is iterating via HasNext()/Next(),
// or while Reset is called concurrently.
//
// Example:
//
//	iter := json.NewIterator(data1)
//	// ... iterate over data1 ...
//	iter.ResetWith(data2) // Reuse iterator with new data
//	// ... iterate over data2 ...
func (it *Iterator) ResetWith(data any) {
	if it == nil {
		return
	}
	it.data = data
	it.position = 0
	// Clear cached keys to release memory
	it.keys = nil
	// Reset sync.Once to allow re-initialization with new data
	it.keysOnce = sync.Once{}
}

// ForeachWithPathAndControl iterates over JSON arrays or objects and applies a function.
// This is the 3-parameter version used by most code.
// Accepts optional Config for consistency with Processor.ForeachWithPathAndControl.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - errors from resolving path (ErrInvalidJSON, ErrPathNotFound, ErrSizeLimit, ErrDepthLimit, ErrSecurityViolation)
func ForeachWithPathAndControl(jsonStr, path string, fn func(key any, value any) IteratorControl, cfg ...Config) error {
	// Delegate to the Processor method so the callback runs on a deep copy of the resolved value,
	// preventing mutation callbacks from corrupting cached parse data (mirror principle:
	// json.ForeachWithPathAndControl ↔ p.ForeachWithPathAndControl).
	return withProcessorError(func(p *Processor) error {
		return p.ForeachWithPathAndControl(jsonStr, path, fn, cfg...)
	})
}

// Foreach iterates over JSON arrays or objects with simplified signature.
// Accepts optional Config for consistency with Processor.Foreach.
//
// Foreach is the void convenience form: an invalid document, a failed path resolution,
// or a closed processor silently skips the callback entirely. ForeachWithError is the error-returning counterpart —
// identical traversal, but setup failures surface as an error and the callback controls iteration via its return value:
//
//	err := json.ForeachWithError(jsonStr, ".", func(key any, item *json.IterableValue) error {
//	 // ...
//	 return nil
//	})
//
// PANIC BEHAVIOR: a panicking fn callback is recovered and logged ("foreach callback panicked");
// iteration stops and Foreach returns normally with NO error — indistinguishable from a completed run.
// The WithError twins surface a panicking callback as an error instead.
func Foreach(jsonStr string, fn func(key any, item *IterableValue), cfg ...Config) {
	// Delegate to the Processor method so the callback runs on a deep copy of the resolved value,
	// preventing mutation callbacks from corrupting cached parse data. Void wrapper: processor
	// setup errors are intentionally ignored to match the void signature; the closed-processor
	// check happens inside p.Foreach.
	p, err := getProcessorOrFail()
	if err != nil {
		return
	}
	p.Foreach(jsonStr, fn, cfg...)
}

// walkIterableElements resolves data's array elements (by index) or map entries
// (sorted-key order, see sortedMapKeys) and calls visit per element
// with a pooled IterableValue (reused across elements to avoid per-element allocations),
// releasing it after visit returns (putIterableValue clears the data field — callers never pre-clear).
// Returning IteratorBreak from visit stops the walk.
// The walker owns no recover and no non-iterable branch: panic policy and non-iterable semantics
// stay with the calling kernel (the void kernel stays silent on a non-container,
// the error kernel surfaces it upstream).
func walkIterableElements(data any, visit func(key any, item *IterableValue) IteratorControl) {
	switch v := data.(type) {
	case []any:
		for i, item := range v {
			iv := getIterableValue(item)
			ctrl := visit(i, iv)
			putIterableValue(iv)
			if ctrl == IteratorBreak {
				return
			}
		}
	case map[string]any:
		// Deterministic callback order: sorted keys, not randomized map order.
		for _, key := range sortedMapKeys(v) {
			iv := getIterableValue(v[key])
			ctrl := visit(key, iv)
			putIterableValue(iv)
			if ctrl == IteratorBreak {
				return
			}
		}
	}
}

func foreachWithIterableValue(data any, fn func(key any, item *IterableValue)) {
	// SAFETY: a panicking user callback must not crash the program. The void signature has no
	// error return, so recover, log, and stop iteration. A pooled IterableValue held
	// during the panic is simply not returned — sync.Pool tolerates that (it
	// is best-effort by design).
	defer func() {
		if r := recover(); r != nil {
			// REDACTION (CWE-532): a panic value can embed document fragments (PANs/PII) —
			// sanitize exactly like hookChain.executeAfter; never log it verbatim.
			slog.Error("foreach callback panicked", slog.String("panic", sanitizeError(fmt.Errorf("%v", r))))
		}
	}()
	walkIterableElements(data, func(key any, item *IterableValue) IteratorControl {
		fn(key, item)
		return IteratorNormal
	})
}

// foreachWithIterableValueChecked is the panic-surfacing variant of foreachWithIterableValue
// for callers whose result depends on a COMPLETED walk (ForeachReturn): a panicking callback
// would otherwise leave the working tree half-mutated and be re-encoded as a successful result.
// The void variants keep the recover-and-log contract; this kernel converts the panic into an error.
// A pooled IterableValue held during the panic is not returned (sync.Pool tolerates that).
func foreachWithIterableValueChecked(data any, fn func(key any, item *IterableValue)) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = callbackPanic("foreach callback", r)
		}
	}()
	walkIterableElements(data, func(key any, item *IterableValue) IteratorControl {
		fn(key, item)
		return IteratorNormal
	})
	return nil
}

// ForeachWithPath iterates over JSON arrays or objects with simplified signature, for test compatibility.
// Accepts optional Config for consistency with Processor.ForeachWithPath.
//
// PANIC BEHAVIOR: a panicking fn callback is recovered and logged ("foreach callback panicked");
// iteration stops and ForeachWithPath returns nil — indistinguishable from a completed run.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - errors from resolving path (ErrInvalidJSON, ErrPathNotFound, ErrSizeLimit, ErrDepthLimit, ErrSecurityViolation)
func ForeachWithPath(jsonStr, path string, fn func(key any, item *IterableValue), cfg ...Config) error {
	// Delegate to the Processor method so the callback runs on a deep copy of the resolved value,
	// preventing mutation callbacks from corrupting cached parse data (mirror principle:
	// json.ForeachWithPath ↔ p.ForeachWithPath).
	return withProcessorError(func(p *Processor) error {
		return p.ForeachWithPath(jsonStr, path, fn, cfg...)
	})
}

// foreachWithPathIterableValue iterates with IterableValue and path information.
// PERFORMANCE: Uses pooled IterableValue to reduce allocations.
func foreachWithPathIterableValue(data any, currentPath string, fn func(key any, item *IterableValue, currentPath string) IteratorControl) (err error) {
	// SAFETY: recover a panicking user callback and surface it as an error.
	defer func() {
		if r := recover(); r != nil {
			err = callbackPanic("foreach callback", r)
		}
	}()
	// PERFORMANCE: reuse one path buffer across all elements instead of allocating a fresh []byte
	// per element. Only the string(buf) conversion (the path handed to the callback) allocates
	// per element now.
	buf := make([]byte, 0, 64)
	switch v := data.(type) {
	case []any:
		for i, item := range v {
			buf = buf[:0]
			buf = append(buf, currentPath...)
			buf = append(buf, '[')
			buf = strconv.AppendInt(buf, int64(i), 10)
			buf = append(buf, ']')
			path := string(buf)
			iv := getIterableValue(item)
			ctrl := fn(i, iv, path)
			// No pre-clear: putIterableValue clears data (single clearing point —
			// walkIterableElements' contract applies here too).
			putIterableValue(iv)
			if ctrl == IteratorBreak {
				return nil
			}
		}
	case map[string]any:
		// Deterministic callback order: iterate keys in sorted order rather
		// than randomized map order (see sortedMapKeys).
		for _, key := range sortedMapKeys(v) {
			val := v[key]
			buf = buf[:0]
			buf = append(buf, currentPath...)
			buf = append(buf, '.')
			buf = append(buf, key...)
			path := string(buf)
			iv := getIterableValue(val)
			ctrl := fn(key, iv, path)
			// No pre-clear: putIterableValue clears data (single clearing point).
			putIterableValue(iv)
			if ctrl == IteratorBreak {
				return nil
			}
		}
	default:
		return newOperationPathError("foreach", currentPath, fmt.Sprintf("value is not iterable: %T", data), ErrTypeMismatch)
	}

	return nil
}

// ForeachReturn is a variant that returns error (for compatibility with test expectations).
// Accepts optional Config for consistency with Processor.ForeachReturn.
//
// PANIC BEHAVIOR: a panicking fn callback aborts the run with an error and the document is not re-encoded (see Processor.ForeachReturn).
//
// Errors:
//   - ErrProcessorClosed: the default processor has been closed
//   - errors from parsing the root (ErrInvalidJSON, ErrSizeLimit, ErrDepthLimit, ErrSecurityViolation)
//   - encode errors from re-marshaling the (possibly callback-mutated)
//     value ("failed to marshal modified data"),
//     and ErrSizeLimit / ErrSecurityViolation from the output gates on the re-encoded result
//   - a panicking fn callback ("iteration callback panicked")
func ForeachReturn(jsonStr string, fn func(key any, item *IterableValue), cfg ...Config) (string, error) {
	// Delegate to the Processor method, which deep-copies the resolved value before iteration
	// and re-marshals it afterwards, so callback mutations via IterableValue are reflected
	// in the returned string and cached parse data is not corrupted.
	p, err := getProcessorOrFail()
	if err != nil {
		return "", err
	}
	return p.ForeachReturn(jsonStr, fn, cfg...)
}

// foreachOnValue iterates over a value and applies a function.
// SYNC NOTE: this kernel walks RAW values (no pooled IterableValue wrap, values passed to fn directly) and reports non-iterable input as ErrTypeMismatch;
// walkIterableElements wraps values in pooled IterableValues and stays silent on non-containers.
// Delegating this kernel to that walk would add one pooled wrap per element on the hot Foreach path and change the error contract —
// keep the two kernels' traversal (array order / sorted keys / Break semantics) in sync BY HAND instead.
func foreachOnValue(data any, fn func(key any, value any) IteratorControl) (err error) {
	// SAFETY: recover a panicking user callback and surface it as an error.
	defer func() {
		if r := recover(); r != nil {
			err = callbackPanic("foreach callback", r)
		}
	}()
	switch v := data.(type) {
	case []any:
		for i, item := range v {
			if ctrl := fn(i, item); ctrl == IteratorBreak {
				return nil
			}
		}
	case map[string]any:
		// Deterministic callback order: sorted keys, not randomized map order.
		for _, key := range sortedMapKeys(v) {
			if ctrl := fn(key, v[key]); ctrl == IteratorBreak {
				return nil
			}
		}
	default:
		return newOperationError("foreach", fmt.Sprintf("value is not iterable: %T", data), ErrTypeMismatch)
	}

	return nil
}

// ForeachNested iterates over nested JSON structures. Accepts optional Config for consistency with Processor.ForeachNested.
//
// DEPTH LIMIT: iteration STOPS at the first subtree deeper than foreachNestedMaxDepth (200) — the walk aborts,
// so shallow siblings after it are not visited; the void variant ends silently,
// ForeachNestedWithError surfaces the limit as an error.
// The branch is defensive: library-resolved inputs are bounded by the parse-time nesting caps first.
//
// ForeachNested is the void convenience form that drops errors — a failed parse or a closed processor silently skips the callback.
// ForeachNestedWithError is the error-returning counterpart with identical traversal (its callback must return nil to continue).
//
// PANIC BEHAVIOR: a panicking fn callback is recovered and logged; iteration stops and ForeachNested returns normally with NO error;
// ForeachNestedWithError surfaces it.
func ForeachNested(jsonStr string, fn func(key any, item *IterableValue), cfg ...Config) {
	// Delegate to the Processor method so the callback runs on a deep copy of the resolved value,
	// preventing mutation callbacks from corrupting cached parse data (mirror principle:
	// json.ForeachNested ↔ p.ForeachNested).
	p, err := getProcessorOrFail()
	if err != nil {
		return
	}
	p.ForeachNested(jsonStr, fn, cfg...)
}

// foreachNestedMaxDepth limits recursion depth for nested iteration to prevent stack overflow.
const foreachNestedMaxDepth = 200

// foreachNestedOnValue recursively iterates over nested values.
// PERFORMANCE: Uses pooled IterableValue to reduce allocations.
// SECURITY: Depth-limited to prevent stack overflow from deeply nested structures.
func foreachNestedOnValue(data any, fn func(key any, item *IterableValue)) {
	// SAFETY: recover is placed here (the entry), NOT in the recursive
	// *Depth variant, so a panic at any depth unwinds fully out of nested iteration
	// (full stop) rather than resuming sibling subtrees. Void signature → log + stop.
	defer func() {
		if r := recover(); r != nil {
			// REDACTION (CWE-532): see foreachWithIterableValue — the panic value may embed
			// document fragments and must not reach logs verbatim.
			slog.Error("foreach nested callback panicked", slog.String("panic", sanitizeError(fmt.Errorf("%v", r))))
		}
	}()
	foreachNestedOnValueDepth(data, fn, 0)
}

// walkNestedIterableElements visits every direct element of data (arrays by index, maps in sorted-key order),
// then RECURSES into each element before moving on — the nested-iteration traversal shared by the void and error ForeachNested kernels,
// which previously hand-copied the same 40-line body.
// visit returns (stop, err): stop=true halts the whole walk cleanly (Break — clean stop, no error);
// a non-nil err — from visit or the recursion — aborts the walk and propagates upstream.
// A pooled IterableValue is taken per element and recycled after visit AND the recursion complete (putIterableValue clears data — callers never pre-clear).
// Depth past foreachNestedMaxDepth aborts with an anonymous depth-limit error: library-resolved inputs cannot reach it (parse-time nesting caps bind first),
// so the check is defensive; the void kernel discards the error at the top level, the error kernel propagates.
func walkNestedIterableElements(data any, depth int, visit func(key any, item *IterableValue) (stop bool, err error)) error {
	if depth > foreachNestedMaxDepth {
		return fmt.Errorf("foreach nested depth limit exceeded: maximum depth is %d", foreachNestedMaxDepth)
	}
	switch v := data.(type) {
	case []any:
		for i, item := range v {
			iv := getIterableValue(item)
			stop, err := visit(i, iv)
			if err == nil && !stop {
				err = walkNestedIterableElements(item, depth+1, visit)
			}
			putIterableValue(iv)
			if stop || err != nil {
				return err
			}
		}
	case map[string]any:
		// Deterministic callback order: sorted keys, not randomized map order.
		for _, key := range sortedMapKeys(v) {
			val := v[key]
			iv := getIterableValue(val)
			stop, err := visit(key, iv)
			if err == nil && !stop {
				err = walkNestedIterableElements(val, depth+1, visit)
			}
			putIterableValue(iv)
			if stop || err != nil {
				return err
			}
		}
	}
	return nil
}

// foreachNestedOnValueDepth is the depth-tracked implementation of foreachNestedOnValue.
func foreachNestedOnValueDepth(data any, fn func(key any, item *IterableValue), depth int) {
	// Discard is deliberate: the callback below can never fail (void contract — it returns
	// false, nil unconditionally), so the walk's error is always nil here.
	_ = walkNestedIterableElements(data, depth, func(key any, item *IterableValue) (bool, error) {
		fn(key, item)
		return false, nil // void signature: no break, no error — visit everything
	})
}

// foreachWithIterableValueError iterates with error-returning callback.
// PERFORMANCE: Uses pooled IterableValue to reduce allocations.
func foreachWithIterableValueError(data any, fn func(key any, item *IterableValue) error) (err error) {
	// SAFETY: recover a panicking user callback and surface it as an error.
	defer func() {
		if r := recover(); r != nil {
			err = callbackPanic("foreach callback", r)
		}
	}()
	walkIterableElements(data, func(key any, item *IterableValue) IteratorControl {
		if ferr := fn(key, item); ferr != nil {
			if errors.Is(ferr, errBreak) {
				return IteratorBreak // Break is not an error — clean stop
			}
			err = ferr
			return IteratorBreak
		}
		return IteratorNormal
	})
	return err
}

// foreachNestedOnValueError recursively iterates with error-returning callback.
// PERFORMANCE: Uses pooled IterableValue to reduce allocations.
// SECURITY: Depth-limited to prevent stack overflow from deeply nested structures.
func foreachNestedOnValueError(data any, fn func(key any, item *IterableValue) error) (err error) {
	// SAFETY: recover is placed here (the entry), NOT in the recursive
	// *Depth variant, so a panic at any depth unwinds fully out of nested iteration.
	defer func() {
		if r := recover(); r != nil {
			err = callbackPanic("foreach nested callback", r)
		}
	}()
	return foreachNestedOnValueErrorDepth(data, fn, 0)
}

// foreachNestedOnValueErrorDepth is the depth-tracked implementation of foreachNestedOnValueError.
func foreachNestedOnValueErrorDepth(data any, fn func(key any, item *IterableValue) error, depth int) error {
	return walkNestedIterableElements(data, depth, func(key any, item *IterableValue) (bool, error) {
		err := fn(key, item)
		if err == nil {
			return false, nil
		}
		if errors.Is(err, errBreak) {
			return true, nil // Break is not an error — clean stop
		}
		return true, err
	})
}

// ============================================================================
// BATCH ITERATOR - Efficient batch processing for large arrays.
// PERFORMANCE: Processes arrays in batches to reduce per-element overhead
// ============================================================================

// BatchIterator processes arrays in batches for efficient bulk operations
type BatchIterator struct {
	data      []any
	batchSize int
	current   int
}

// NewBatchIterator creates a new batch iterator. The optional cfg parameter allows customization using the unified Config pattern.
// When config is provided, cfg.MaxBatchSize is used as the batch size.
// With NO cfg the DefaultConfig batch size applies (MaxBatchSize = 2000);
// only an explicitly non-positive MaxBatchSize clamps to the 100 fallback below.
//
// Example:
//
//	// Default settings (batch size = DefaultConfig.MaxBatchSize, 2000)
//	iter := json.NewBatchIterator(data)
//
//	// With custom batch size
//	cfg := json.DefaultConfig()
//	cfg.MaxBatchSize = 50
//	iter = json.NewBatchIterator(data, cfg)
func NewBatchIterator(data []any, cfg ...Config) *BatchIterator {
	// Same resolution rule as the other cfg-taking constructors (getConfigOrDefault): the
	// shared cached default when no cfg is supplied, the caller's value otherwise.
	batchSize := getConfigOrDefault(cfg...).MaxBatchSize
	if batchSize <= 0 {
		batchSize = 100 // Default batch size
	}

	return &BatchIterator{
		data:      data,
		batchSize: batchSize,
		current:   0,
	}
}

// NextBatch returns the next batch of elements. Returns nil when no more batches are available.
// NIL SAFETY (house convention, see Processor): a nil iterator has no batches.
func (it *BatchIterator) NextBatch() []any {
	if it == nil {
		return nil
	}
	if it.current >= len(it.data) {
		return nil
	}

	end := min(it.current+it.batchSize, len(it.data))

	batch := it.data[it.current:end]
	it.current = end
	return batch
}

// HasNext returns true if there are more batches to process
func (it *BatchIterator) HasNext() bool {
	if it == nil {
		return false
	}
	return it.current < len(it.data)
}

// Reset resets the iterator to the beginning
func (it *BatchIterator) Reset() {
	if it == nil {
		return
	}
	it.current = 0
}

// TotalBatches returns the total number of batches.
// Returns 0 if batch size is not positive: same-package constructors may build the struct directly with a zero/negative batchSize (NewBatchIterator clamps only its own path).
func (it *BatchIterator) TotalBatches() int {
	if it == nil {
		return 0
	}
	if it.batchSize <= 0 {
		return 0
	}
	n := len(it.data)
	if n == 0 {
		return 0
	}
	// Overflow-free ceiling division: the textbook (n + size - 1) / size wraps to a
	// negative result when size is near MaxInt (NewBatchIterator takes cfg raw,
	// without Validate's MaxBatchSize clamp), e.g. n=2, size=MaxInt -> -1.
	q := n / it.batchSize
	if n%it.batchSize != 0 {
		q++
	}
	return q
}

// CurrentIndex returns the current position in the array
func (it *BatchIterator) CurrentIndex() int {
	if it == nil {
		return 0
	}
	return it.current
}

// Remaining returns the number of remaining elements
func (it *BatchIterator) Remaining() int {
	if it == nil {
		return 0
	}
	if it.current >= len(it.data) {
		return 0
	}
	return len(it.data) - it.current
}

// ============================================================================
// Package-level Foreach* wrappers for Processor methods (dual-layer design)
// ============================================================================

// ForeachWithError iterates over JSON arrays or objects with error-returning callback.
// The callback returns an error to signal iteration control:
// - nil: continue iteration
// - item.Break(): stop iteration without error
// - other error: stop iteration and return the error
//
// Accepts an optional trailing Config (cfg), which is forwarded to the underlying Get for per-call validation/security limits,
// consistent with the rest of the iterate family,
// and the mirror principle (json.ForeachWithError(..., cfg) ↔ p.ForeachWithError(..., cfg)).
//
// Example:
//
//	err := json.ForeachWithError(jsonStr, ".", func(key any, item *json.IterableValue) error {
//	 if item.GetInt("id") == targetId {
//	 return item.Break() // stop iteration
//	 }
//	 return nil // continue
//	})
func ForeachWithError(jsonStr, path string, fn func(key any, item *IterableValue) error, cfg ...Config) error {
	return withProcessorError(func(p *Processor) error {
		return p.ForeachWithError(jsonStr, path, fn, cfg...)
	})
}

// ForeachNestedWithError recursively iterates over all nested JSON structures, with error-returning callback.
//
// Accepts an optional trailing Config (cfg),
// forwarded to the underlying Get for per-call validation/security limits: (json.ForeachNestedWithError(..., cfg) ↔ p.ForeachNestedWithError(..., cfg)).
//
// Example:
//
//	err := json.ForeachNestedWithError(jsonStr, func(key any, item *json.IterableValue) error {
//	 fmt.Printf("Key: %v\n", key)
//	 return nil
//	})
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - any error returned by fn, or ErrInvalidJSON if jsonStr is not valid JSON
func ForeachNestedWithError(jsonStr string, fn func(key any, item *IterableValue) error, cfg ...Config) error {
	return withProcessorError(func(p *Processor) error {
		return p.ForeachNestedWithError(jsonStr, fn, cfg...)
	})
}

// ForeachWithPathAndIterator iterates over JSON at a path with path information in the callback.
// The callback receives the current path and returns IteratorControl to control iteration flow.
//
// Accepts an optional trailing Config (cfg),
// forwarded to the underlying Get for per-call validation/security limits: (json.ForeachWithPathAndIterator(..., cfg) ↔ p.ForeachWithPathAndIterator(..., cfg)).
//
// Example:
//
//	err := json.ForeachWithPathAndIterator(jsonStr, ".users", func(key any, item *json.IterableValue, currentPath string) json.IteratorControl {
//	 fmt.Printf("Path: %s, Key: %v\n", currentPath, key)
//	 return json.IteratorNormal // continue
//	})
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - errors from resolving path (ErrInvalidJSON, ErrPathNotFound, ErrSizeLimit, ErrDepthLimit, ErrSecurityViolation)
func ForeachWithPathAndIterator(jsonStr, path string, fn func(key any, item *IterableValue, currentPath string) IteratorControl, cfg ...Config) error {
	return withProcessorError(func(p *Processor) error {
		return p.ForeachWithPathAndIterator(jsonStr, path, fn, cfg...)
	})
}
