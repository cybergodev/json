package internal

import (
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
)

// ============================================================================
// ERROR TYPES FOR COMPILED PATH
// ============================================================================

var (
	// ErrPathNotFound indicates the requested path does not exist. Initialized to match root package sentinel via SetErrorSentinels.
	ErrPathNotFound = errors.New("path not found")
	// ErrTypeMismatch indicates a type mismatch during path navigation.
	// Initialized to match root package sentinel via SetErrorSentinels.
	ErrTypeMismatch = errors.New("type mismatch")
	// ErrInvalidPath indicates an invalid path format. Initialized to match root package sentinel via SetErrorSentinels.
	ErrInvalidPath = errors.New("invalid path format")
)

// errorSentinelsOnce ensures SetErrorSentinels writes values exactly once, preventing data races if called concurrently after init.
var errorSentinelsOnce sync.Once

// SetErrorSentinels sets the error sentinel values used by compiled path operations.
// The root package calls this during initialization, to ensure errors.Is() works correctly across package boundaries.
// Without this, users cannot match internal errors against the public json.ErrPathNotFound, json.ErrTypeMismatch, etc.
//
// Concurrent calls are serialized (only the first takes effect, via sync.Once),
// but a concurrent READ of the sentinel vars racing the FIRST write is still a data race —
// call it before concurrent use begins, as the root package does from its init().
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
	// released narrows double-Release to a no-op while the object has NOT been recycled. It is reset on checkout,
	// so it cannot protect a stale owner across a recycle — see Release's doc for the exact single-call contract.
	released bool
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
// It returns an error when the path fails validation (see ValidatePath).
func CompilePath(path string) (*CompiledPath, error) {
	// Validate path first
	if err := ValidatePath(path); err != nil {
		return nil, err
	}
	return compilePathUnchecked(path)
}

// compilePathUnchecked is CompilePath's shared implementation.
func compilePathUnchecked(path string) (*CompiledPath, error) {
	segments, err := ParsePath(path)
	if err != nil {
		return nil, err
	}
	return newCompiledPathFromSegments(path, segments), nil
}

// NewCompiledPathFromSegments wraps caller-supplied segments in a pooled CompiledPath —
// WITHOUT consulting or populating the global cache. Custom-path-parser processors compile locally —
// the cache is keyed by path string and parses with the built-in parser,
// so a cache hit would silently hand them standard-syntax segments.
// Release() still returns the object to the shared pool (checkout resets every field).
// The error return is always nil (kept for signature compatibility).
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

// Release returns the CompiledPath to the pool. Do not use the CompiledPath after calling Release.
//
// Call Release exactly once — the documented pattern is `defer cp.Release()` OR a manual call,
// never both on the same ownership. The released guard makes an immediate repeat call a no-op,
// but Release is NOT idempotent: after the Put, a subsequent pool checkout can reset the guard,
// and a STALE reference releasing then double-Puts — the same value ends up handed to two owners.
// This is the standard sync.Pool rule ("after a call to Put,
// the caller must not touch the value again") and cannot be fixed from inside the pooled type.
// NIL SAFETY (house convention, see Processor): a nil receiver is a no-op — CompilePath returns (nil,
// err) on invalid paths,
// so the idiomatic `defer cp.Release()` after an unchecked error must not panic.
func (cp *CompiledPath) Release() {
	if cp == nil {
		return
	}
	if cp.released {
		return
	}
	// Clear and mark released in BOTH branches, so a contract violation after Release hands back
	// the same (empty, marked) object on the large-cap and pooled paths alike.
	cp.released = true
	cp.segments = cp.segments[:0]
	cp.path = ""
	if cap(cp.segments) <= 32 { // Don't pool very large segment slices
		compiledPathPool.Put(cp)
	}
}

// Segments returns the parsed path segments. NIL SAFETY: a nil receiver returns nil.
func (cp *CompiledPath) Segments() []PathSegment {
	if cp == nil {
		return nil
	}
	return cp.segments
}

// Path returns the original path string. NIL SAFETY: a nil receiver returns "".
func (cp *CompiledPath) Path() string {
	if cp == nil {
		return ""
	}
	return cp.path
}

// String returns the path string representation. NIL SAFETY: a nil receiver returns "".
func (cp *CompiledPath) String() string {
	if cp == nil {
		return ""
	}
	return cp.path
}

// Len returns the number of segments in the path. NIL SAFETY: a nil receiver returns 0.
func (cp *CompiledPath) Len() int {
	if cp == nil {
		return 0
	}
	return len(cp.segments)
}

// IsEmpty returns true if the path has no segments. NIL SAFETY: a nil receiver returns true.
func (cp *CompiledPath) IsEmpty() bool {
	if cp == nil {
		return true
	}
	return len(cp.segments) == 0
}

// ============================================================================
// COMPILED PATH OPERATIONS
// PERFORMANCE: Direct navigation using pre-parsed segments
// ============================================================================

// Get retrieves a value from parsed JSON data using the compiled path.
//
// PARITY:
// Get and this navigator share one verdict/value contract for every path both engines execute —
// ill-typed access errors with the same verdicts (ErrTypeMismatch for property-on-non-object,
// index-on-non-array, slice-on-non-array, wildcard-on-scalar;
// ErrPathNotFound for descent through null and OOB indexes),
// and wildcard element rules match (nil slots for primitive elements under property/slice/wildcard tails,
// failing tails skip). The remaining differences are syntax, not semantics: extract ({a,b})
// and append ([+]) segments are Get-exclusive —
// this navigator rejects them with ErrInvalidPath at execution time —
// and Get's Set/Delete fan-out write distribution has no navigator counterpart.
func (cp *CompiledPath) Get(data any) (result any, err error) {
	// SAFETY: public navigation entry (users hold *CompiledPath directly,
	// not only via Processor.GetCompiled) — a panic in the recursive segment
	// navigation surfaces as an error, never as a process crash.
	defer func() {
		if r := recover(); r != nil {
			result = nil
			// NewPanicError (not bare fmt.Errorf): the panic value can embed document
			// fragments, and this error reaches users of the exported CompiledPath type
			// directly — classify it so the root's SafeError renders the static redaction
			// (Error() text unchanged).
			err = NewPanicError("compiled path navigation", r)
		}
	}()
	return cp.navigate(data)
}

// Exists checks if a value exists at the compiled path
func (cp *CompiledPath) Exists(data any) (exists bool) {
	// SAFETY: see Get. A boolean API cannot return the panic as an error, so the occurrence
	// is logged — with the value SUPPRESSED (it can embed document fragments; the log-site
	// redaction discipline) — so a library-internal panic is distinguishable from a clean
	// "path not found" false.
	defer func() {
		if r := recover(); r != nil {
			slog.Error("compiled path navigation panicked during Exists (panic value suppressed)")
			exists = false
		}
	}()
	_, err := cp.navigate(data)
	return err == nil
}

// navigate traverses the data structure using pre-parsed segments
func (cp *CompiledPath) navigate(data any) (any, error) {
	return navigateSegments(data, cp.segments)
}

// navigateSegments is navigate over an explicit segment slice; the non-terminal wildcard distribution recurses on the tail this way.
func navigateSegments(data any, segments []PathSegment) (any, error) {
	current := data

	for i := 0; i < len(segments); i++ {
		segment := segments[i]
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
			// Backward-compat fallback mirroring the recursive engine (recursive.go): a map
			// holding a numeric-string key equal to the index resolves as a KEY lookup,
			// so Get({"0":"x"}, "0") behaves identically through either engine. A map
			// WITHOUT the numeric key reports this engine's type-mismatch error on BOTH
			// sides (engine convergence — the recursive engine's former per-value
			// distribution is gone).
			if m, ok := current.(map[string]any); ok {
				if val, exists := m[IntToStringFast(segment.Index)]; exists {
					current = val
					continue
				}
			}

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
			// Collect element values in canonical order first.
			var elems []any
			switch v := current.(type) {
			case []any:
				elems = v
			case map[string]any:
				// Sorted key order: map iteration is randomized per call, so an unsorted copy
				// would make the wildcard result nondeterministic. Matches the Processor wildcard
				// Get (recursive.go), which also returns values in ascending key order.
				values := make([]any, 0, len(v))
				for _, key := range slices.Sorted(maps.Keys(v)) {
					values = append(values, v[key])
				}
				elems = values
			default:
				return nil, NewPathError("", "wildcard requires array or object", ErrTypeMismatch)
			}

			if i < len(segments)-1 {
				// Non-terminal wildcard: distribute the remaining segments over each element
				// like the recursive engine's Get (handleWildcardSegmentUnified). Two element
				// rules, mirrored on BOTH engines since the parity convergence: (1) non-container elements
				// (nulls, scalars) keep a NIL SLOT when the tail starts with a property,
				// slice, or wildcard segment — the recursive engine's wildcard loop
				// materializes the same slot explicitly; (2) container elements whose tail
				// navigation fails (missing key, bad index) are SKIPPED, and successful
				// nils are KEPT (an explicit JSON null is a real value). An index tail over
				// a non-container skips on both engines (the recursive handlers error and
				// the descent rule skips the element).
				tail := segments[i+1:]
				nilSlotForScalar := tail[0].Type == PropertySegment ||
					tail[0].Type == ArraySliceSegment || tail[0].Type == WildcardSegment
				results := make([]any, 0, len(elems))
				for _, el := range elems {
					if nilSlotForScalar && !isNavigationContainer(el) {
						results = append(results, nil)
						continue
					}
					r, err := navigateSegments(el, tail)
					if err != nil {
						// An unsupported-tail error (extract/append after a wildcard) is
						// the documented EXECUTION-TIME rejection, not a per-element miss
						// — propagate it instead of silently skipping every element (the
						// former behavior returned [] for a path the contract says must
						// reject with ErrInvalidPath).
						if errors.Is(err, ErrInvalidPath) {
							return nil, err
						}
						continue
					}
					results = append(results, r)
				}
				return results, nil
			}
			// Terminal wildcard: return all values as an array.
			current = elems

		default:
			// Extract ({a,b}), Append ([+]), and other segment types beyond those handled
			// above are not executable by the compiled-path engine: silently skipping the segment
			// would return the value from before it (e.g. the whole array for "items{name}"),
			// a wrong result with no error. Reject explicitly instead; use the recursive engine
			// (Get) for those segment types.
			return nil, NewPathError(segment.Key, "unsupported segment type for compiled path: "+segment.TypeString(), ErrInvalidPath)
		}
	}

	return current, nil
}

// isNavigationContainer reports whether v is a container the compiled-path navigator can descend into (the two JSON-native container kinds).
func isNavigationContainer(v any) bool {
	switch v.(type) {
	case map[string]any, []any:
		return true
	}
	return false
}

// applySlice applies a slice segment to an array.
//
// Single implementation: delegates to PerformArraySlice (the canonical Python-style slicer the recursive engine routes through) —
// the 20-shape parity matrix in ad002_r7_review_test.go pins the equivalence this delegation replaced.
// The step==0 error stays ahead of the delegation: PerformArraySlice treats a zero step as an empty result,
// while compiled paths reject it as a path-syntax error (matching parse-time validation).
func applySlice(arr []any, segment *PathSegment) ([]any, error) {
	if segment.HasStep() && segment.Step == 0 {
		return nil, NewPathError("", "slice step cannot be zero", ErrInvalidPath)
	}
	var start, end, step *int
	if segment.HasStart() {
		v := segment.Index // raw form; PerformArraySlice normalizes negatives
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
	return PerformArraySlice(arr, start, end, step), nil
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
	// Path is the path element the error occurred at; empty when the error is not tied to a specific path element.
	Path string
	// Message describes the failure (e.g. "key not found", "cannot slice non-array").
	Message string
	// Err is the underlying sentinel error (ErrPathNotFound, ErrTypeMismatch,
	// ErrInvalidPath) that errors.Is and errors.As match against.
	Err error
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
	// order is a ring buffer of insertion order for FIFO eviction: head is the oldest entry's slot,
	// entries occupy [head, head+count) mod max. Ring slots are O(1).
	order []string
	head  int
	count int
	mu    sync.RWMutex
	max   int
}

// globalCompiledPathCache is the global cache for compiled paths
var globalCompiledPathCache = NewCompiledPathCache(1000)

// NewCompiledPathCache creates a new compiled path cache. A negative maxSize is clamped to 0: make's map hint tolerates negatives,
// but the orderTail ring's modulo and the insert-time capacity check would misbehave on a negative max.
func NewCompiledPathCache(maxSize int) *CompiledPathCache {
	if maxSize < 0 {
		maxSize = 0
	}
	return &CompiledPathCache{
		paths: make(map[string]*CompiledPath, maxSize),
		order: make([]string, max(maxSize, 0)),
		max:   maxSize,
	}
}

// orderTail returns the ring slot where the next insertion goes. Caller must hold c.mu (write).
func (c *CompiledPathCache) orderTail() int {
	return (c.head + c.count) % c.max
}

// Get retrieves a compiled path from the cache, compiling it if not found.
// The returned *CompiledPath is an independent copy that cache eviction does not affect;
// callers must call Release() when done to return it to the pool. The error reports a path parse failure (see CompilePath).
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
	// Ring slot advance keeps eviction O(1) (no slice shift).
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
// The caller MUST hold c.mu (read or write): cached entries are immutable once stored,
// and FIFO eviction only removes the map entry — it does not return the object to the pool —
// so the source pointer is never mutated or alias-reused while in the cache.
// EXCEPTION: Clear() RELEASES every cached entry back to the pool, but under the WRITE lock,
// which is exclusive with the cloning read lock — the invariant holds under either lock granularity.
// A read lock is therefore sufficient for concurrent cloning;
// the lock must be held across the clone so the source fields are observed atomically.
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
