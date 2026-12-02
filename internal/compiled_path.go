package internal

import (
	"errors"
	"maps"
	"slices"
	"sync"
)

// ============================================================================
// ERROR TYPES FOR COMPILED PATH
// ============================================================================

var (
	// ErrPathNotFound indicates the requested path does not exist.
	// Initialized to match root package sentinel via SetErrorSentinels.
	ErrPathNotFound = errors.New("path not found")
	// ErrTypeMismatch indicates a type mismatch during path navigation.
	// Initialized to match root package sentinel via SetErrorSentinels.
	ErrTypeMismatch = errors.New("type mismatch")
	// ErrInvalidPath indicates an invalid path format.
	// Initialized to match root package sentinel via SetErrorSentinels.
	ErrInvalidPath = errors.New("invalid path format")
)

// errorSentinelsOnce ensures SetErrorSentinels writes values exactly once,
// preventing data races if called concurrently after init.
var errorSentinelsOnce sync.Once

// SetErrorSentinels sets the error sentinel values used by compiled path operations.
// The root package calls this during initialization to ensure errors.Is() works
// correctly across package boundaries. Without this, users cannot match internal
// errors against the public json.ErrPathNotFound, json.ErrTypeMismatch, etc.
//
// Concurrent calls are serialized (only the first takes effect, via sync.Once),
// but a concurrent READ of the sentinel vars racing the FIRST write is still a
// data race — call it before concurrent use begins, as the root package does
// from its init() (P-002 note).
func SetErrorSentinels(pathNotFound, typeMismatch, invalidPath error) {
	errorSentinelsOnce.Do(func() {
		if pathNotFound != nil {
			ErrPathNotFound = pathNotFound
		}
		if typeMismatch != nil {
			ErrTypeMismatch = typeMismatch
		}
		if invalidPath != nil {
			ErrInvalidPath = invalidPath
		}
	})
}

// ============================================================================
// COMPILED PATH
// PERFORMANCE: Pre-parsed paths eliminate parsing overhead for repeated operations
// ============================================================================

// CompiledPath represents a pre-parsed JSON path ready for fast operations
type CompiledPath struct {
	segments []PathSegment
	path     string // Original path for debugging
	// released narrows double-Release to a no-op while the object has NOT been
	// recycled (AD-002 C2). It is reset on checkout, so it cannot protect a
	// stale owner across a recycle — see Release's doc for the exact single-
	// call contract (R6 correction of the former "idempotent" claim).
	released bool
	// AD-002 (m6): the former hash field was write-only (set at compile,
	// zeroed in Release, copied on clone — never read anywhere); removed.
}

// compiledPathPool pools CompiledPath objects to reduce allocations
var compiledPathPool = sync.Pool{
	New: func() any {
		return &CompiledPath{
			segments: make([]PathSegment, 0, 8),
		}
	},
}

// CompilePath parses and compiles a JSON path string into a CompiledPath.
// The returned CompiledPath can be reused for multiple operations.
func CompilePath(path string) (*CompiledPath, error) {
	// Validate path first
	if err := ValidatePath(path); err != nil {
		return nil, err
	}
	return compilePathUnchecked(path)
}

// compilePathUnchecked is CompilePath's shared implementation (the historical
// CompilePathUnsafe entry point no longer exists).
func compilePathUnchecked(path string) (*CompiledPath, error) {
	segments, err := ParsePath(path)
	if err != nil {
		return nil, err
	}
	return newCompiledPathFromSegments(path, segments), nil
}

// NewCompiledPathFromSegments wraps caller-supplied segments in a pooled
// CompiledPath WITHOUT consulting or populating the global cache. AD-002 P1:
// custom-path-parser processors compile locally — the cache is keyed by path
// string and parses with the built-in parser, so a cache hit would silently
// hand them standard-syntax segments. Release() still returns the object to
// the shared pool (checkout resets every field).
func NewCompiledPathFromSegments(path string, segments []PathSegment) (*CompiledPath, error) {
	return newCompiledPathFromSegments(path, segments), nil
}

func newCompiledPathFromSegments(path string, segments []PathSegment) *CompiledPath {
	cp := compiledPathPool.Get().(*CompiledPath)
	cp.segments = cp.segments[:0]
	if cap(cp.segments) < len(segments) {
		cp.segments = make([]PathSegment, len(segments))
	} else {
		cp.segments = cp.segments[:len(segments)]
	}
	copy(cp.segments, segments)
	cp.path = path
	cp.released = false
	return cp
}

// Release returns the CompiledPath to the pool.
// Do not use the CompiledPath after calling Release.
//
// Call Release exactly once — the documented pattern is `defer cp.Release()`
// OR a manual call, never both on the same ownership. The released guard
// makes an immediate repeat call a no-op (AD-002 C2), but R6 corrects the
// earlier "Release is idempotent" over-claim: after the Put, a subsequent
// pool checkout can reset the guard, and a STALE reference releasing then
// double-Puts — the same value ends up handed to two owners. This is the
// standard sync.Pool rule ("after a call to Put, the caller must not touch
// the value again") and cannot be fixed from inside the pooled type.
func (cp *CompiledPath) Release() {
	if cp.released {
		return
	}
	// AD-002 P0: clear and mark released in BOTH branches — previously the
	// large-cap branch skipped all three steps, so a contract violation after
	// Release handed back a fully populated object while the pooled branch
	// handed back an empty one (asymmetric misuse behavior).
	cp.released = true
	cp.segments = cp.segments[:0]
	cp.path = ""
	if cap(cp.segments) <= 32 { // Don't pool very large segment slices
		compiledPathPool.Put(cp)
	}
}

// Segments returns the parsed path segments
func (cp *CompiledPath) Segments() []PathSegment {
	return cp.segments
}

// Path returns the original path string
func (cp *CompiledPath) Path() string {
	return cp.path
}

// String returns the path string representation
func (cp *CompiledPath) String() string {
	return cp.path
}

// Len returns the number of segments in the path
func (cp *CompiledPath) Len() int {
	return len(cp.segments)
}

// IsEmpty returns true if the path has no segments
func (cp *CompiledPath) IsEmpty() bool {
	return len(cp.segments) == 0
}

// ============================================================================
// COMPILED PATH OPERATIONS
// PERFORMANCE: Direct navigation using pre-parsed segments
// ============================================================================

// Get retrieves a value from parsed JSON data using the compiled path
func (cp *CompiledPath) Get(data any) (any, error) {
	return cp.navigate(data)
}

// Exists checks if a value exists at the compiled path
func (cp *CompiledPath) Exists(data any) bool {
	_, err := cp.navigate(data)
	return err == nil
}

// navigate traverses the data structure using pre-parsed segments
func (cp *CompiledPath) navigate(data any) (any, error) {
	current := data

	for _, segment := range cp.segments {
		if current == nil {
			return nil, NewPathError(segment.Key, "nil value in path", ErrPathNotFound)
		}

		switch segment.Type {
		case PropertySegment:
			obj, ok := current.(map[string]any)
			if !ok {
				return nil, NewPathError(segment.Key, "cannot access property on non-object", ErrTypeMismatch)
			}

			var exists bool
			current, exists = obj[segment.Key]
			if !exists {
				return nil, NewPathError(segment.Key, "key not found", ErrPathNotFound)
			}

		case ArrayIndexSegment:
			arr, ok := current.([]any)
			if !ok {
				return nil, NewPathError("", "cannot access index on non-array", ErrTypeMismatch)
			}

			index := segment.Index
			if index < 0 {
				index = len(arr) + index
			}

			if index < 0 || index >= len(arr) {
				return nil, NewPathError("", "array index out of bounds", ErrPathNotFound)
			}
			current = arr[index]

		case ArraySliceSegment:
			arr, ok := current.([]any)
			if !ok {
				return nil, NewPathError("", "cannot slice non-array", ErrTypeMismatch)
			}

			slice, err := applySlice(arr, &segment)
			if err != nil {
				return nil, err
			}
			current = slice

		case WildcardSegment:
			// For wildcards, return all values as an array
			switch v := current.(type) {
			case []any:
				current = v
			case map[string]any:
				// Sorted key order: map iteration is randomized per call, so
				// an unsorted copy made the wildcard result nondeterministic.
				// Matches the Processor wildcard Get (recursive.go), which
				// also returns values in ascending key order.
				values := make([]any, 0, len(v))
				for _, key := range slices.Sorted(maps.Keys(v)) {
					values = append(values, v[key])
				}
				current = values
			default:
				return nil, NewPathError("", "wildcard requires array or object", ErrTypeMismatch)
			}

		default:
			// D-002: Extract ({a,b}), Append ([+]), and other segment types
			// previously fell through SILENTLY — the segment was skipped and
			// GetCompiled returned the value from before it (e.g. the whole
			// array for "items{name}"), a wrong result with no error. Reject
			// explicitly instead; use the recursive engine (Get) for those
			// segment types.
			return nil, NewPathError(segment.Key, "unsupported segment type for compiled path: "+segment.TypeString(), ErrInvalidPath)
		}
	}

	return current, nil
}

// applySlice applies a slice segment to an array
func applySlice(arr []any, segment *PathSegment) ([]any, error) {
	n := len(arr)

	start := 0
	if segment.HasStart() {
		start = segment.Index
		if start < 0 {
			start = n + start
		}
	}

	end := n
	if segment.HasEnd() {
		end = segment.End
		if end < 0 {
			end = n + end
		}
	}

	step := 1
	if segment.HasStep() {
		step = segment.Step
		if step == 0 {
			return nil, NewPathError("", "slice step cannot be zero", ErrInvalidPath)
		}
	}

	// Handle negative step: Python-style slicing semantics
	// For step < 0, start should be >= end (iterating downward)
	if step < 0 {
		// Python semantics: when start/end are omitted for a negative step,
		// default to n-1 and -1 (iterate from the end backward). The
		// positive-step defaults (0, n) set above would otherwise make
		// start(0) <= end(n) and silently yield an empty result for [::-1].
		if !segment.HasStart() {
			start = n - 1
		}
		if !segment.HasEnd() {
			end = -1
		}
		// Clamp bounds
		if start < 0 {
			start = -1
		}
		if start >= n {
			start = n - 1
		}
		if end < -1 {
			end = -1
		}
		if end > n {
			end = n
		}
		// Empty result if start <= end (nothing to iterate downward through)
		if start <= end {
			return []any{}, nil
		}
		// Build result with negative step
		result := make([]any, 0, (start-end-1)/(-step)+1)
		for i := start; i > end; i += step {
			result = append(result, arr[i])
		}
		return result, nil
	}

	// Positive step: standard forward slicing
	// Clamp bounds
	if start < 0 {
		start = 0
	}
	if end > n {
		end = n
	}
	if start >= end {
		return []any{}, nil
	}

	// Build result
	result := make([]any, 0, (end-start+step-1)/step)
	for i := start; i < end; i += step {
		result = append(result, arr[i])
	}

	return result, nil
}

// NewPathError creates a new path error
func NewPathError(path, message string, err error) error {
	return &CompiledPathError{
		Path:    path,
		Message: message,
		Err:     err,
	}
}

// CompiledPathError represents an error during compiled path operations
type CompiledPathError struct {
	Path    string
	Message string
	Err     error
}

// Error implements the error interface
func (e *CompiledPathError) Error() string {
	if e.Path != "" {
		return "path error at '" + e.Path + "': " + e.Message
	}
	return "path error: " + e.Message
}

// Unwrap returns the underlying error
func (e *CompiledPathError) Unwrap() error {
	return e.Err
}

// Is supports errors.Is matching against the underlying sentinel error.
// This enables users to check errors from compiled path operations with:
//
//	errors.Is(err, json.ErrPathNotFound)
func (e *CompiledPathError) Is(target error) bool {
	return errors.Is(e.Err, target)
}

// ============================================================================
// COMPILED PATH CACHE
// PERFORMANCE: Cache frequently used compiled paths
// ============================================================================

// CompiledPathCache caches compiled paths for reuse
type CompiledPathCache struct {
	paths map[string]*CompiledPath
	// order is a ring buffer of insertion order for FIFO eviction: head is
	// the oldest entry's slot, entries occupy [head, head+count) mod max.
	// SP-001: the previous slice FIFO copied the whole order slice on every
	// insert-at-capacity (copy(order, order[1:]), ~16KB memmove at max=1000)
	// — ~13% of cache-churn insertion cost. Ring slots are O(1).
	order []string
	head  int
	count int
	mu    sync.RWMutex
	max   int
}

// globalCompiledPathCache is the global cache for compiled paths
var globalCompiledPathCache = NewCompiledPathCache(1000)

// NewCompiledPathCache creates a new compiled path cache
func NewCompiledPathCache(maxSize int) *CompiledPathCache {
	return &CompiledPathCache{
		paths: make(map[string]*CompiledPath, maxSize),
		order: make([]string, max(maxSize, 0)),
		max:   maxSize,
	}
}

// orderTail returns the ring slot where the next insertion goes.
// Caller must hold c.mu (write).
func (c *CompiledPathCache) orderTail() int {
	return (c.head + c.count) % c.max
}

// Get retrieves a compiled path from the cache, compiling it if not found.
// The returned *CompiledPath is an independent copy; callers must call Release()
// when done to return it to the pool. Eviction of a cached entry does not affect
// previously returned copies.
func (c *CompiledPathCache) Get(path string) (*CompiledPath, error) {
	// PERFORMANCE: Use RLock for initial read-only cache lookup
	c.mu.RLock()

	// Check cache first
	if cp, ok := c.paths[path]; ok {
		result := cloneCompiledPathLocked(cp)
		c.mu.RUnlock()
		return result, nil
	}

	c.mu.RUnlock()

	// Compile the path outside the lock (parsing is expensive)
	cp, err := CompilePath(path)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	// Check if another goroutine already cached it
	// Clone within the same lock scope to prevent TOCTOU race with concurrent eviction
	if existing, ok := c.paths[path]; ok {
		cp.Release()
		result := cloneCompiledPathLocked(existing)
		c.mu.Unlock()
		return result, nil
	}

	// A zero/negative-capacity cache caches nothing: skip insertion so it
	// cannot grow without bound (every Get would insert and never evict).
	if c.max <= 0 {
		c.mu.Unlock()
		return cp, nil
	}

	// Evict if at capacity using FIFO. The max>0 guard above keeps the ring
	// math safe for zero-capacity caches (no inserts ever land there).
	// SP-001: ring slot advance replaces the O(n) slice shift per eviction.
	if c.count >= c.max {
		evictKey := c.order[c.head]
		c.head = (c.head + 1) % c.max
		c.count--
		// Let GC handle evicted entry to prevent TOCTOU race
		delete(c.paths, evictKey)
	}

	c.paths[path] = cp
	c.order[c.orderTail()] = path
	c.count++

	// Return an independent copy so the caller's Release() doesn't affect the cache
	result := cloneCompiledPathLocked(cp)
	c.mu.Unlock()

	return result, nil
}

// cloneCompiledPathLocked creates an independent copy of a CompiledPath.
// The caller MUST hold c.mu (read or write): cached entries are immutable once
// stored, and eviction only removes the map entry — it does not return the object
// to the pool — so the source pointer is never mutated or alias-reused while in
// the cache. A read lock is therefore sufficient for concurrent cloning; the lock
// must be held across the clone so the source fields are observed atomically.
func cloneCompiledPathLocked(src *CompiledPath) *CompiledPath {
	dst := compiledPathPool.Get().(*CompiledPath)
	dst.segments = dst.segments[:0]
	dst.path = src.path
	dst.released = false // pooled objects come back with released=true (see Release)

	if cap(dst.segments) < len(src.segments) {
		dst.segments = make([]PathSegment, len(src.segments))
	} else {
		dst.segments = dst.segments[:len(src.segments)]
	}
	copy(dst.segments, src.segments)
	return dst
}

// GetGlobalCompiledPathCache returns the global compiled path cache
func GetGlobalCompiledPathCache() *CompiledPathCache {
	return globalCompiledPathCache
}

// Clear clears the cache and releases all cached CompiledPath objects to the pool.
func (c *CompiledPathCache) Clear() {
	c.mu.Lock()
	for _, cp := range c.paths {
		cp.Release()
	}
	c.paths = make(map[string]*CompiledPath, c.max)
	c.head, c.count = 0, 0 // ring reset; slots are overwritten on re-insert
	c.mu.Unlock()
}

// Size returns the number of cached paths
func (c *CompiledPathCache) Size() int {
	c.mu.RLock()
	n := len(c.paths)
	c.mu.RUnlock()
	return n
}
