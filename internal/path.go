package internal

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// ============================================================================
// GLOBAL PATH SEGMENT CACHE
// PERFORMANCE: sharded RWMutex maps — one raw-string hash + RLock'd lookup per
// hit. The former sync.Map hashed an interface-boxed key (nilinterhash path)
// and read time.Now() on every hit; both dominated the lookup cost (SP-001).
// SECURITY: size is bounded to prevent unbounded cache growth; all mutation
// serializes on shard write locks, so the accounting cannot drift.
// ============================================================================

// Path cache configuration
const (
	pathCacheMaxPathLength = 256   // Maximum path length to cache
	pathCacheMaxSize       = 10000 // Maximum cached paths
	pathCacheEvictCount    = 1000  // Number of entries to evict when limit reached

	// SP-001: shard count must be a power of two (index = hash & mask).
	// Per-shard bounds keep the shard-sum at or below the global bound, so a
	// single hot shard cannot crowd out the rest.
	pathCacheShardBits   = 4
	pathCacheShardCount  = 1 << pathCacheShardBits
	pathCacheMaxPerShard = pathCacheMaxSize / pathCacheShardCount
	pathCacheEvictBatch  = pathCacheEvictCount / pathCacheShardCount
)

// pathCacheEntry wraps cached path segments. The former lastAccess LRU field
// is gone: reading a clock on every hit cost ~13% of the lookup, and the old
// code already documented that approximate recency is sufficient. Eviction is
// now a random batch per shard — Go map range order is randomized per
// iteration, so victims are an unordered sample with no extra bookkeeping. A
// hot path that is evicted self-heals: the next lookup re-parses and
// re-inserts it.
type pathCacheEntry struct {
	segments []PathSegment
}

// pathCacheShard is one shard of the path segment cache. The write lock makes
// size accounting exact — the counter-drift race class the sync.Map design had
// to patch with CAS dances (D-002) cannot occur when inserts, overwrites and
// evictions serialize on the same lock.
type pathCacheShard struct {
	mu    sync.RWMutex
	items map[string]*pathCacheEntry
}

var (
	// pathCacheShards holds the cache shards; initialized in init().
	pathCacheShards [pathCacheShardCount]pathCacheShard

	// pathCacheSize tracks the total number of cached paths across shards.
	// Reads are atomic; increments/decrements happen under shard write locks.
	pathCacheSize int64

	// pathCacheMu serializes the global eviction valve.
	pathCacheMu sync.Mutex
)

func init() {
	for i := range pathCacheShards {
		pathCacheShards[i].items = make(map[string]*pathCacheEntry, pathCacheMaxPerShard)
	}
}

// pathCacheShardFor selects the shard owning path (FNV-1a, masked to the
// shard count).
func pathCacheShardFor(path string) *pathCacheShard {
	return &pathCacheShards[uint32(HashStringFNV1a(path))&(pathCacheShardCount-1)]
}

// getCachedPathSegments retrieves cached path segments if available.
// PERFORMANCE: one FNV hash + RLock'd map lookup — no clock read, no interface
// boxing, no allocation on the hit path.
func getCachedPathSegments(path string) ([]PathSegment, bool) {
	if len(path) > pathCacheMaxPathLength || len(path) == 0 {
		return nil, false
	}
	shard := pathCacheShardFor(path)
	shard.mu.RLock()
	entry, ok := shard.items[path]
	shard.mu.RUnlock()
	if !ok {
		return nil, false
	}
	return entry.segments, true
}

// setCachedPathSegments stores path segments in cache with size limit.
// Only paths up to pathCacheMaxPathLength are cached. The stored slice is an
// exact-capacity copy: callers may append to their own slice without touching
// the shared backing array (P-002 contract, see ParsePath).
func setCachedPathSegments(path string, segments []PathSegment) {
	if len(path) > pathCacheMaxPathLength || len(path) == 0 || len(segments) == 0 {
		return
	}

	// Global valve first (mirrors the old structure): under heavy insertion
	// pressure it keeps the total well below pathCacheMaxSize before the
	// shard-local bound is even reached.
	if atomic.LoadInt64(&pathCacheSize) >= pathCacheMaxSize {
		evictPathCacheEntries()
	}

	shard := pathCacheShardFor(path)
	shard.mu.Lock()

	// Enforce the shard-local bound so len(items) never exceeds
	// pathCacheMaxPerShard, which bounds the sum across shards.
	if len(shard.items) >= pathCacheMaxPerShard {
		evictShardBatch(shard)
	}

	// Overwrites replace the entry in place; only NEW keys bump the counter.
	// Both run under the same write lock, so the counter matches the sum of
	// shard map lengths exactly.
	if _, exists := shard.items[path]; !exists {
		atomic.AddInt64(&pathCacheSize, 1)
	}

	copied := make([]PathSegment, len(segments))
	copy(copied, segments)
	shard.items[path] = &pathCacheEntry{segments: copied}
	shard.mu.Unlock()
}

// evictShardBatch removes pathCacheEvictBatch arbitrary entries from shard.
// Caller must hold shard.mu (write). Go map range order is randomized per
// iteration, so the victims are an unordered sample — deliberate: insertion
// or recency ordering would reintroduce the per-hit bookkeeping cost this
// design removed. The counter adjustment runs under the same lock as the
// deletes, so it is exact.
func evictShardBatch(shard *pathCacheShard) {
	deleted := 0
	for key := range shard.items {
		if deleted >= pathCacheEvictBatch {
			break
		}
		delete(shard.items, key)
		deleted++
	}
	atomic.AddInt64(&pathCacheSize, -int64(deleted))
}

// evictPathCacheEntries is the global safety valve used when the total cache
// size reaches pathCacheMaxSize: it drops one batch per shard. Shard-local
// bounds already cap growth; this only reduces pressure sooner.
func evictPathCacheEntries() {
	pathCacheMu.Lock()
	defer pathCacheMu.Unlock()

	// Check again after acquiring lock
	if atomic.LoadInt64(&pathCacheSize) < pathCacheMaxSize {
		return
	}

	for i := range pathCacheShards {
		shard := &pathCacheShards[i]
		shard.mu.Lock()
		evictShardBatch(shard)
		shard.mu.Unlock()
	}
}

// EscapeJSONPointer escapes special characters for JSON Pointer
// Uses single-pass algorithm to avoid multiple allocations
func EscapeJSONPointer(s string) string {
	// Fast path: check if escaping is needed
	hasTilde := false
	hasSlash := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '~':
			hasTilde = true
		case '/':
			hasSlash = true
		}
	}
	if !hasTilde && !hasSlash {
		return s // No allocation for simple strings
	}

	// Single-pass escaping with strings.Builder
	var sb strings.Builder
	sb.Grow(len(s) + 4) // Pre-allocate with some extra space for escapes

	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '~':
			sb.WriteString("~0")
		case '/':
			sb.WriteString("~1")
		default:
			sb.WriteByte(s[i])
		}
	}
	return sb.String()
}

// UnescapeJSONPointer unescapes JSON Pointer special characters
// Uses single-pass algorithm to avoid multiple allocations
func UnescapeJSONPointer(s string) string {
	// Fast path: check if unescaping is needed
	hasEscape := false
	for i := 0; i < len(s); i++ {
		if s[i] == '~' && i+1 < len(s) && (s[i+1] == '0' || s[i+1] == '1') {
			hasEscape = true
			break
		}
	}
	if !hasEscape {
		return s // No allocation for simple strings
	}

	// Single-pass unescaping with strings.Builder
	var sb strings.Builder
	sb.Grow(len(s))

	for i := 0; i < len(s); i++ {
		if s[i] == '~' && i+1 < len(s) {
			switch s[i+1] {
			case '0':
				sb.WriteByte('~')
				i++
			case '1':
				sb.WriteByte('/')
				i++
			default:
				sb.WriteByte(s[i])
			}
		} else {
			sb.WriteByte(s[i])
		}
	}
	return sb.String()
}

// HasEscapeSequence checks if path contains backslash escape sequences.
// Test-only (no production caller; the parser scans escapes inline) — AD-002 m10.
// PERFORMANCE: Single scan, returns early on first match
func HasEscapeSequence(path string) bool {
	pathLen := len(path)
	for i := 0; i < pathLen; i++ {
		if path[i] == '\\' && i+1 < pathLen {
			next := path[i+1]
			// Support escaping: . \ [ ] { }
			if next == '.' || next == '\\' || next == '[' || next == ']' || next == '{' || next == '}' {
				return true
			}
		}
	}
	return false
}

// UnescapePathSegment unescapes special characters in a path segment
// Handles: \. \\ \[ \] \{ \}
// PERFORMANCE: Fast path for segments without backslash
func UnescapePathSegment(segment string) string {
	segmentLen := len(segment)
	// Fast path: scan for backslash first
	hasBackslash := false
	for i := 0; i < segmentLen; i++ {
		if segment[i] == '\\' {
			hasBackslash = true
			break
		}
	}
	if !hasBackslash {
		return segment
	}

	// Slow path: unescape
	var sb strings.Builder
	sb.Grow(segmentLen)

	for i := 0; i < segmentLen; i++ {
		if segment[i] == '\\' && i+1 < segmentLen {
			next := segment[i+1]
			switch next {
			case '.', '\\', '[', ']', '{', '}':
				sb.WriteByte(next)
				i++
				continue
			}
		}
		sb.WriteByte(segment[i])
	}

	return sb.String()
}

// escapedPathChars are the bytes a single backslash escapes in path syntax —
// the documented escape table \. \\ \[ \] \{ \}.
const escapedPathChars = ".\\[]{}"

// indexUnescapedSpecial returns the byte index of the first UNESCAPED
// occurrence of any byte in targets within s. A backslash escapes the byte
// following it only when that byte is in escapedPathChars — the same escape
// model as smartSplitPath and UnescapePathSegment, so every layer answers
// "which characters are syntax" identically. AD-002 P0: the segment parsers
// previously scanned raw bytes here and treated ESCAPED [ ] { } as syntax,
// splitting escaped-bracket keys apart (Get("a\\{b\\}") reported not-found;
// Set wrote a garbage "a\" key while reporting success). Returns len(s) when
// no unescaped target exists.
func indexUnescapedSpecial(s, targets string) int {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && i+1 < len(s) && strings.IndexByte(escapedPathChars, s[i+1]) >= 0 {
			i++ // escaped char is data — skip it
			continue
		}
		if strings.IndexByte(targets, c) >= 0 {
			return i
		}
	}
	return len(s)
}

// PathSegmentFlags are bit flags for path segment options.
// This type is exported for use by the public API.
type PathSegmentFlags uint8

// Bit flags for PathSegment fields to avoid pointer allocations
const (
	FlagIsNegative PathSegmentFlags = 1 << iota
	FlagIsWildcard
	FlagIsFlat
	FlagHasStart
	FlagHasEnd
	FlagHasStep
)

// PathSegment represents a single segment in a JSON path
// Optimized to avoid pointer allocations by using direct values and bit flags
type PathSegment struct {
	Type  PathSegmentType
	Key   string           // Used for PropertySegment and ExtractSegment
	Index int              // Used for ArrayIndexSegment and slice start
	End   int              // Direct value (was *int) for ArraySliceSegment
	Step  int              // Direct value (was *int) for ArraySliceSegment
	Flags PathSegmentFlags // Bit-packed flags
}

// HasStart returns true if slice has a start value
func (ps *PathSegment) HasStart() bool { return ps.Flags&FlagHasStart != 0 }

// HasEnd returns true if slice has an end value
func (ps *PathSegment) HasEnd() bool { return ps.Flags&FlagHasEnd != 0 }

// HasStep returns true if slice has a step value
func (ps *PathSegment) HasStep() bool { return ps.Flags&FlagHasStep != 0 }

// IsNegativeIndex returns true if Index is negative.
// Test-only convenience (production reads the FlagIsNegative bit directly).
func (ps *PathSegment) IsNegativeIndex() bool { return ps.Flags&FlagIsNegative != 0 }

// IsWildcardSegment returns true for WildcardSegment.
// Test-only convenience (production checks Type directly).
func (ps *PathSegment) IsWildcardSegment() bool { return ps.Flags&FlagIsWildcard != 0 }

// IsFlatExtract returns true for flat extraction
func (ps *PathSegment) IsFlatExtract() bool { return ps.Flags&FlagIsFlat != 0 }

// GetStart returns the start value and whether it was set.
// Test-only convenience (production reads HasStart/Index directly).
func (ps *PathSegment) GetStart() (int, bool) { return ps.Index, ps.HasStart() }

// GetEnd returns the end value and whether it was set.
// Test-only convenience (production reads HasEnd/End directly).
func (ps *PathSegment) GetEnd() (int, bool) { return ps.End, ps.HasEnd() }

// GetStep returns the step value and whether it was set.
// Test-only convenience (production reads HasStep/Step directly).
func (ps *PathSegment) GetStep() (int, bool) { return ps.Step, ps.HasStep() }

// PathSegmentType represents the type of path segment
type PathSegmentType int

const (
	PropertySegment PathSegmentType = iota
	ArrayIndexSegment
	ArraySliceSegment
	WildcardSegment
	RecursiveSegment
	FilterSegment
	ExtractSegment // For extract operations
	AppendSegment  // For append operations [+] syntax
)

// String returns the string representation of PathSegmentType
func (pst PathSegmentType) String() string {
	switch pst {
	case PropertySegment:
		return "property"
	case ArrayIndexSegment:
		return "array"
	case ArraySliceSegment:
		return "slice"
	case WildcardSegment:
		return "wildcard"
	case RecursiveSegment:
		return "recursive"
	case FilterSegment:
		return "filter"
	case ExtractSegment:
		return "extract"
	case AppendSegment:
		return "append"
	default:
		return "unknown"
	}
}

// TypeString returns the string type for the segment
func (ps PathSegment) TypeString() string {
	// Use the Type enum for consistent behavior
	return ps.Type.String()
}

// Helper functions to create PathSegments with proper types.
// AD-002 (m10): the constructors below are TEST-ONLY conveniences — the
// parser builds segments via struct literals. Retained for the internal test
// suite; do not call from production code.

// NewPropertySegment creates a property access segment
func NewPropertySegment(key string) PathSegment {
	return PathSegment{
		Type: PropertySegment,
		Key:  key,
	}
}

// NewArrayIndexSegment creates an array index access segment
func NewArrayIndexSegment(index int) PathSegment {
	var flags PathSegmentFlags
	if index < 0 {
		flags |= FlagIsNegative
	}
	return PathSegment{
		Type:  ArrayIndexSegment,
		Index: index,
		Flags: flags,
	}
}

// NewArraySliceSegment creates an array slice access segment
// Now accepts direct values instead of pointers to avoid heap allocations
func NewArraySliceSegment(start, end, step int, hasStart, hasEnd, hasStep bool) PathSegment {
	var flags PathSegmentFlags
	if hasStart {
		flags |= FlagHasStart
	}
	if hasEnd {
		flags |= FlagHasEnd
	}
	if hasStep {
		flags |= FlagHasStep
	}
	return PathSegment{
		Type:  ArraySliceSegment,
		Index: start, // Use Index field for start value
		End:   end,
		Step:  step,
		Flags: flags,
	}
}

// NewExtractSegment creates an extraction segment
func NewExtractSegment(extract string) PathSegment {
	// Check if this is a flat extraction
	isFlat := strings.HasPrefix(extract, "flat:")
	actualExtract := extract
	if isFlat {
		actualExtract = strings.TrimPrefix(extract, "flat:")
	}

	var flags PathSegmentFlags
	if isFlat {
		flags |= FlagIsFlat
	}
	return PathSegment{
		Type:  ExtractSegment,
		Key:   actualExtract,
		Flags: flags,
	}
}

// NewExtractSegmentWithFlat creates an extraction segment with explicit flat flag
func NewExtractSegmentWithFlat(key string, flat bool) PathSegment {
	var flags PathSegmentFlags
	if flat {
		flags |= FlagIsFlat
	}
	return PathSegment{
		Type:  ExtractSegment,
		Key:   key,
		Flags: flags,
	}
}

// emptyPathSegments is a cached empty slice for empty/root paths
// PERFORMANCE: Avoids repeated allocations for common empty path case.
// SAFETY (SSP-002): cap MUST remain 0 — this slice is shared process-wide and
// callers append to returned segments; cap==0 forces every append to
// reallocate, which is what makes the sharing race-free. Do not "optimize"
// this to a nonzero capacity (see the P-002 contract on ParsePath below).
var emptyPathSegments = make([]PathSegment, 0)

// ParsePath parses a JSON path string into segments
// PERFORMANCE: Added sync.Map-based cache for lock-free reads
// PERFORMANCE: Added fast path for simple single-property access
//
// CONCURRENCY (P-002): results are cached process-wide. The returned slice may
// be shared across goroutines via that cache — callers MUST NOT modify its
// elements. Appending is safe: cached slices are stored with cap == len, so an
// append reallocates instead of writing into the shared backing array.
func ParsePath(path string) ([]PathSegment, error) {
	if path == "" {
		return emptyPathSegments, nil
	}

	// Handle root path special case
	if path == "." {
		return emptyPathSegments, nil
	}

	// PERFORMANCE: Check cache first (lock-free)
	if segments, ok := getCachedPathSegments(path); ok {
		return segments, nil
	}

	var segments []PathSegment
	var err error

	// Handle different path formats
	if path[0] == '/' {
		segments, err = parseJSONPointer(path)
	} else {
		// FAST PATH: Simple single property access (no dots, no brackets)
		// This is the most common case - ~30% of all path lookups
		if len(path) <= 64 {
			hasSpecial := false
			for i := 0; i < len(path); i++ {
				c := path[i]
				if c == '.' || c == '[' || c == ']' || c == '{' || c == '}' {
					hasSpecial = true
					break
				}
			}
			if !hasSpecial {
				// Single segment with no special chars. Branch on numeric/wildcard
				// to match multi-segment dot-notation (parseDotNotation) and JSON
				// Pointer behavior: a bare "0" equals "[0]", a bare "*" equals "[*]".
				if index, ok := ParseIntFast(path); ok {
					var flags PathSegmentFlags
					if index < 0 {
						flags |= FlagIsNegative
					}
					segments = []PathSegment{{
						Type:  ArrayIndexSegment,
						Index: index,
						Flags: flags,
					}}
				} else if path == "*" {
					segments = []PathSegment{{
						Type:  WildcardSegment,
						Flags: FlagIsWildcard,
					}}
				} else {
					segments = []PathSegment{{Type: PropertySegment, Key: path}}
				}
				setCachedPathSegments(path, segments)
				return segments, nil
			}
		}
		segments, err = parseDotNotation(path)
	}

	if err != nil {
		return nil, err
	}

	// Cache the result
	setCachedPathSegments(path, segments)
	return segments, nil
}

// ParseComplexSegment parses a complex segment that may contain mixed syntax.
// Test-only wrapper (production calls parseComplexSegment directly) — AD-002 m10.
func ParseComplexSegment(part string) ([]PathSegment, error) {
	return parseComplexSegment(part)
}

// parseDotNotation parses dot notation paths like "user.name" or "users[0].name"
// PERFORMANCE: Pre-calculates segment count to avoid slice growth allocations
// PERFORMANCE: Added fast paths for common simple cases (1-2 segments, no brackets)
// ESCAPE: Handles \. \\ \[ \] \{ \} escape sequences
// SECURITY: Enforces MaxPathParseDepth limit to prevent stack overflow attacks
func parseDotNotation(path string) ([]PathSegment, error) {
	pathLen := len(path)

	// FAST PATH: Check for simple dot-separated properties (no brackets/braces/escapes)
	// This handles cases like "user.name" or "a.b.c" efficiently
	hasBrackets := false
	hasEscape := false
	dotCount := 0
	for i := 0; i < pathLen; i++ {
		c := path[i]
		if c == '[' || c == '{' || c == '}' {
			hasBrackets = true
			break
		}
		if c == '\\' && i+1 < pathLen {
			next := path[i+1]
			if next == '.' || next == '\\' || next == '[' || next == ']' || next == '{' || next == '}' {
				hasEscape = true
			}
		}
		if c == '.' {
			dotCount++
		}
	}

	// FAST PATH: Simple dot-separated path without brackets/braces/escapes
	if !hasBrackets && !hasEscape && dotCount > 0 && dotCount <= 8 {
		// SECURITY: Check depth
		if dotCount+1 > MaxPathParseDepth {
			return nil, fmt.Errorf("path too deep: %d segments (max %d)", dotCount+1, MaxPathParseDepth)
		}

		segments := make([]PathSegment, dotCount+1)
		start := 0
		idx := 0
		for i := 0; i <= pathLen; i++ {
			if i == pathLen || path[i] == '.' {
				part := path[start:i]
				start = i + 1
				if part == "" {
					// Drop empty parts (".a", "a.", "a..b") so this fast path
					// agrees with SplitPathIntoSegments, which skips them —
					// previously Get(".a") emitted PropertySegment("") and
					// returned nil while Set(".a") wrote "a" (D-002).
					continue
				}
				// Numeric index, bare wildcard ("*"), or property name.
				if index, ok := ParseIntFast(part); ok {
					var flags PathSegmentFlags
					if index < 0 {
						flags |= FlagIsNegative
					}
					segments[idx] = PathSegment{
						Type:  ArrayIndexSegment,
						Index: index,
						Flags: flags,
					}
				} else if part == "*" {
					segments[idx] = PathSegment{
						Type:  WildcardSegment,
						Flags: FlagIsWildcard,
					}
				} else {
					segments[idx] = PathSegment{
						Type: PropertySegment,
						Key:  part,
					}
				}
				idx++
			}
		}
		return segments[:idx], nil
	}

	// Pre-calculate segment count for better allocation
	// Count dots outside brackets and add 1 for the initial segment
	// SECURITY (AD-002 C1): dotCount is reset before this pass — the fast-path
	// scan above already counted every dot of a bracket-free path, and re-using
	// the value double-counted (estimatedSegments = 2×dots+1), falsely rejecting
	// legal paths at half of MaxPathParseDepth (a 51-segment dot path was
	// reported as "estimated 101 segments (max 100)" while ValidatePath,
	// which counts correctly, accepted it).
	if !hasBrackets {
		dotCount = 0
		bracketDepth := 0
		for i := 0; i < pathLen; i++ {
			switch path[i] {
			case '[':
				bracketDepth++
			case ']':
				bracketDepth--
			case '.':
				if bracketDepth == 0 {
					dotCount++
				}
			}
		}
	}

	// SECURITY: Early depth check - if estimated segments exceed limit, fail fast
	// This is consistent with ValidatePath's depth check.
	// AD-002 (retrospective review): the early REJECTION is skipped for
	// escape-containing paths — dotCount there also counts ESCAPED dots, which
	// are not separators, so a legal path with ≥MaxPathParseDepth escaped dots
	// (one literal key with many dots) would be falsely rejected although its
	// real segment count is tiny. The per-segment checks in the parse loop
	// below enforce the true limit; the estimate remains only the capacity
	// hint (an inflated estimate merely over-allocates once).
	estimatedSegments := dotCount + 1
	if !hasEscape && estimatedSegments > MaxPathParseDepth {
		return nil, fmt.Errorf("path too deep: estimated %d segments (max %d)", estimatedSegments, MaxPathParseDepth)
	}

	segments := make([]PathSegment, 0, estimatedSegments)

	// Smart split that respects extraction and array operation boundaries
	parts := smartSplitPath(path)

	for _, part := range parts {
		if part == "" {
			continue
		}

		// SECURITY: Check segment count during parsing to prevent exceeding depth limit
		if len(segments) >= MaxPathParseDepth {
			return nil, fmt.Errorf("path too deep: exceeds %d segments", MaxPathParseDepth)
		}

		// Check for complex mixed syntax like {field}[slice] or property[index]{extract}
		if (strings.Contains(part, "[") && strings.Contains(part, "{")) ||
			(strings.Contains(part, "{") && strings.Contains(part, "}")) {
			propSegments, err := parseComplexSegment(part)
			if err != nil {
				return nil, fmt.Errorf("invalid complex segment '%s': %w", part, err)
			}
			// SECURITY: Check after adding multiple segments
			if len(segments)+len(propSegments) > MaxPathParseDepth {
				return nil, fmt.Errorf("path too deep: exceeds %d segments", MaxPathParseDepth)
			}
			segments = append(segments, propSegments...)
		} else if strings.Contains(part, "[") {
			// Traditional array access patterns
			propSegments, err := parsePropertyWithArray(part)
			if err != nil {
				return nil, fmt.Errorf("invalid array access in '%s': %w", part, err)
			}
			if len(segments)+len(propSegments) > MaxPathParseDepth {
				return nil, fmt.Errorf("path too deep: exceeds %d segments", MaxPathParseDepth)
			}
			segments = append(segments, propSegments...)
		} else if strings.Contains(part, "{") {
			// Pure extraction syntax
			propSegments, err := parseComplexSegment(part)
			if err != nil {
				return nil, fmt.Errorf("invalid extraction syntax in '%s': %w", part, err)
			}
			if len(segments)+len(propSegments) > MaxPathParseDepth {
				return nil, fmt.Errorf("path too deep: exceeds %d segments", MaxPathParseDepth)
			}
			segments = append(segments, propSegments...)
		} else {
			// Use fast parser to avoid strconv.Atoi error allocations
			if index, ok := ParseIntFast(part); ok {
				var flags PathSegmentFlags
				if index < 0 {
					flags |= FlagIsNegative
				}
				segments = append(segments, PathSegment{
					Type:  ArrayIndexSegment,
					Index: index,
					Flags: flags,
				})
			} else if part == "*" {
				segments = append(segments, PathSegment{
					Type:  WildcardSegment,
					Flags: FlagIsWildcard,
				})
			} else {
				segments = append(segments, PathSegment{
					Type: PropertySegment,
					Key:  UnescapePathSegment(part),
				})
			}
		}
	}

	return segments, nil
}

// smartSplitPath splits path by dots while respecting extraction and array operation boundaries
// Optimized version: uses byte index tracking instead of strings.Builder to reduce allocations
// PERFORMANCE: Single-pass algorithm with pre-estimated capacity
// ESCAPE: Handles \. \\ \[ \] \{ \} escape sequences
func smartSplitPath(path string) []string {
	pathLen := len(path)
	if pathLen == 0 {
		return nil
	}

	// Pre-estimate capacity: count dots outside brackets in single pass
	// Also detect escape sequences and brackets/braces
	dotCount := 0
	braceDepth := 0
	bracketDepth := 0
	hasBrackets := false
	hasBraces := false
	hasEscape := false

	for i := range pathLen {
		c := path[i]
		switch c {
		case '\\':
			// Check for escape sequence
			if i+1 < pathLen {
				next := path[i+1]
				if next == '.' || next == '\\' || next == '[' || next == ']' || next == '{' || next == '}' {
					hasEscape = true
				}
			}
		case '{':
			braceDepth++
			hasBraces = true
		case '}':
			braceDepth--
		case '[':
			bracketDepth++
			hasBrackets = true
		case ']':
			bracketDepth--
		case '.':
			if braceDepth == 0 && bracketDepth == 0 {
				dotCount++
			}
		}
	}

	// Fast path for simple paths (no brackets, braces, or escapes) - use strings.Split
	// PERFORMANCE: strings.Split is highly optimized for simple cases
	if !hasBrackets && !hasBraces && !hasEscape && dotCount > 0 {
		return strings.Split(path, ".")
	}

	// Fast path for single segment (no dots outside brackets)
	if dotCount == 0 {
		return []string{path}
	}

	// Estimate capacity from dot count
	parts := make([]string, 0, dotCount+1)
	start := 0
	braceDepth = 0
	bracketDepth = 0

	// Use traditional for loop so i++ can skip escaped characters
	for i := 0; i < pathLen; i++ {
		c := path[i]
		switch c {
		case '\\':
			// Skip escaped character (don't treat as special)
			if i+1 < pathLen {
				next := path[i+1]
				if next == '.' || next == '\\' || next == '[' || next == ']' || next == '{' || next == '}' {
					i++ // Skip next character - works in traditional for loop
					continue
				}
			}
		case '{':
			braceDepth++
		case '}':
			braceDepth--
		case '[':
			bracketDepth++
		case ']':
			bracketDepth--
		case '.':
			// Only split on dots when we're not inside braces or brackets
			if braceDepth == 0 && bracketDepth == 0 {
				if i > start {
					parts = append(parts, path[start:i])
				}
				start = i + 1
			}
		}
	}

	// Add the last part
	if start < pathLen {
		parts = append(parts, path[start:])
	}

	return parts
}

// parsePropertyWithArray parses property access with array notation like "users[0]" or "data[1:3]"
// AD-002 P0: bracket scans are escape-aware — an ESCAPED '[' is data, so a
// part like `a\[0]` resolves to the single literal key "a[0]" (the escape
// table documents `\[`) instead of property "a\" plus array index 0.
func parsePropertyWithArray(part string) ([]PathSegment, error) {
	var segments []PathSegment

	bracketIndex := indexUnescapedSpecial(part, "[")
	if bracketIndex > 0 {
		propertyName := part[:bracketIndex]
		segments = append(segments, PathSegment{
			Type: PropertySegment,
			Key:  UnescapePathSegment(propertyName),
		})
	}

	// Parse all array access patterns
	remaining := part[bracketIndex:]
	for len(remaining) > 0 {
		if !strings.HasPrefix(remaining, "[") {
			return nil, fmt.Errorf("expected '[' but found '%s'", remaining)
		}

		// remaining[0] is the unescaped '[' (guaranteed above), so the first
		// unescaped ']' is this group's closer; an escaped \] inside is data.
		closeBracket := indexUnescapedSpecial(remaining, "]")
		if closeBracket == len(remaining) {
			return nil, fmt.Errorf("missing closing bracket in '%s'", remaining)
		}

		arrayPart := remaining[1:closeBracket]
		segment, err := parseArrayAccess(arrayPart)
		if err != nil {
			return nil, fmt.Errorf("invalid array access '%s': %w", arrayPart, err)
		}

		segments = append(segments, segment)
		remaining = remaining[closeBracket+1:]
	}

	return segments, nil
}

// parseComplexSegment parses complex segments that may contain mixed syntax like {field}[slice]
func parseComplexSegment(part string) ([]PathSegment, error) {
	var segments []PathSegment
	remaining := part

	for len(remaining) > 0 {
		// Check for extraction syntax first
		if strings.HasPrefix(remaining, "{") {
			// AD-002 P0: escaped \} inside is data — the closer is the first
			// UNESCAPED '}' (remaining[0] is '{', not a target).
			braceEnd := indexUnescapedSpecial(remaining, "}")
			if braceEnd == len(remaining) {
				return nil, fmt.Errorf("missing closing brace in '%s'", remaining)
			}

			extractPart := remaining[1:braceEnd]

			// Check if this is a flat extraction
			isFlat := strings.HasPrefix(extractPart, "flat:")
			actualExtract := extractPart
			if isFlat {
				actualExtract = strings.TrimPrefix(extractPart, "flat:")
			}

			// Validate extraction field name(s)
			if actualExtract == "" {
				return nil, fmt.Errorf("empty extraction field in '%s'", remaining[:braceEnd+1])
			}

			// Validate and normalize multi-field extraction (e.g., {id,name,email})
			if strings.Contains(actualExtract, ",") {
				fields := strings.Split(actualExtract, ",")
				validatedFields := make([]string, 0, len(fields))
				for _, field := range fields {
					field = strings.TrimSpace(field)
					if field == "" {
						return nil, fmt.Errorf("empty field name in extraction '%s'", remaining[:braceEnd+1])
					}
					// AD-002 P1 (MJ-P4): no identifier-shaped gate here — the
					// single-field branch never applied one, so the same
					// literal key was reachable as obj{k.x} but not
					// obj{k.x,y}. Both branches now accept any non-empty
					// field name (empty fields are still rejected above).
					validatedFields = append(validatedFields, field)
				}
				// Rebuild with trimmed and validated fields
				actualExtract = strings.Join(validatedFields, ",")
			}

			var flags PathSegmentFlags
			if isFlat {
				flags |= FlagIsFlat
			}
			segments = append(segments, PathSegment{
				Type:  ExtractSegment,
				Key:   actualExtract,
				Flags: flags,
			})

			remaining = remaining[braceEnd+1:]
			continue
		}

		// Check for array access
		if strings.HasPrefix(remaining, "[") {
			// AD-002 P0: escape-aware closer scan (same rationale as the brace
			// scan above; remaining[0] is the unescaped '[').
			bracketEnd := indexUnescapedSpecial(remaining, "]")
			if bracketEnd == len(remaining) {
				return nil, fmt.Errorf("missing closing bracket in '%s'", remaining)
			}

			arrayPart := remaining[1:bracketEnd]

			// Validate array access syntax
			if arrayPart == "" {
				return nil, fmt.Errorf("empty array access in '%s'", remaining[:bracketEnd+1])
			}

			segment, err := parseArrayAccess(arrayPart)
			if err != nil {
				return nil, fmt.Errorf("invalid array access '%s': %w", arrayPart, err)
			}

			segments = append(segments, segment)
			remaining = remaining[bracketEnd+1:]
			continue
		}

		// If we reach here, it's a property name at the beginning
		// Find the next special character — AD-002 P0: escaped \[ / \{ are
		// data, so a part like `a\{b\}` finds NO special character and stays
		// one literal property instead of splitting at the escaped brace.
		nextSpecial := indexUnescapedSpecial(remaining, "[{")

		// Reaching here means remaining does not start with '[' or '{' (both
		// handled above), so nextSpecial is always > 0: consume the property
		// name up to the next special character and loop.
		propertyName := remaining[:nextSpecial]
		// Unescape like the sibling branches (parsePropertyWithArray and
		// parseDotNotation): `a\.b{x}` must look up the literal key "a.b",
		// not "a\.b" (D-002).
		segments = append(segments, PathSegment{
			Type: PropertySegment,
			Key:  UnescapePathSegment(propertyName),
		})
		remaining = remaining[nextSpecial:]
	}

	return segments, nil
}

// parseArrayAccess parses array access patterns like "0", "-1", "1:3", "::2", "+"
func parseArrayAccess(arrayPart string) (PathSegment, error) {
	// Check for append syntax [+] - append to array
	if arrayPart == "+" {
		return PathSegment{
			Type: AppendSegment,
		}, nil
	}

	// Check for slice notation using direct byte scan (no allocation)
	hasColon := false
	for i := 0; i < len(arrayPart); i++ {
		if arrayPart[i] == ':' {
			hasColon = true
			break
		}
	}
	if hasColon {
		return parseSliceAccess(arrayPart)
	}

	// Check for wildcard
	if arrayPart == "*" {
		return PathSegment{
			Type:  WildcardSegment,
			Flags: FlagIsWildcard,
		}, nil
	}

	// Fast path for single digit indices (0-9)
	if len(arrayPart) == 1 && arrayPart[0] >= '0' && arrayPart[0] <= '9' {
		index := int(arrayPart[0] - '0')
		return PathSegment{
			Type:  ArrayIndexSegment,
			Index: index,
		}, nil
	}

	// Fast path for negative single digit (-9 to -0)
	if len(arrayPart) == 2 && arrayPart[0] == '-' && arrayPart[1] >= '0' && arrayPart[1] <= '9' {
		index := -int(arrayPart[1] - '0')
		return PathSegment{
			Type:  ArrayIndexSegment,
			Index: index,
			Flags: FlagIsNegative,
		}, nil
	}

	// Simple index access - use fast parser to avoid strconv error allocations
	index, ok := ParseIntFast(arrayPart)
	if !ok {
		return PathSegment{}, fmt.Errorf("invalid array index '%s'", arrayPart)
	}

	var flags PathSegmentFlags
	if index < 0 {
		flags |= FlagIsNegative
	}
	return PathSegment{
		Type:  ArrayIndexSegment,
		Index: index,
		Flags: flags,
	}, nil
}

// parseSliceAccess parses slice notation like "1:3", "::2", "::-1"
// Optimized to avoid strings.Split allocation
func parseSliceAccess(slicePart string) (PathSegment, error) {
	// Find colon positions without allocation
	colon1 := -1
	colon2 := -1
	for i := 0; i < len(slicePart); i++ {
		if slicePart[i] == ':' {
			if colon1 == -1 {
				colon1 = i
			} else {
				colon2 = i
				break
			}
		}
	}

	// Validate colon positions
	if colon1 == -1 {
		return PathSegment{}, fmt.Errorf("invalid slice syntax '%s': no colon found", slicePart)
	}
	if colon2 == -1 {
		// Two-part slice (start:end)
		colon2 = len(slicePart) // Mark as no second colon
	}
	// colon2-colon1 == 1 means adjacent colons (::step), handled below by parsing between colons as empty

	var start, end, step int
	var flags PathSegmentFlags

	// Parse start (before first colon) - use fast parser to avoid strconv error allocations
	if colon1 > 0 {
		startVal, ok := ParseIntFast(slicePart[:colon1])
		if !ok {
			return PathSegment{}, fmt.Errorf("invalid slice start '%s'", slicePart[:colon1])
		}
		start = startVal
		flags |= FlagHasStart
	}

	// Parse end (between colons) - use fast parser
	if colon2 > colon1+1 {
		// There's content between colons
		endStr := slicePart[colon1+1 : colon2]
		endVal, ok := ParseIntFast(endStr)
		if !ok {
			return PathSegment{}, fmt.Errorf("invalid slice end '%s'", endStr)
		}
		end = endVal
		flags |= FlagHasEnd
	}

	// Parse step (after second colon, if exists) - use fast parser
	if colon2 < len(slicePart) && colon2 > colon1 {
		// We have a second colon, check for step
		stepStr := slicePart[colon2+1:]
		if stepStr != "" {
			stepVal, ok := ParseIntFast(stepStr)
			if !ok {
				return PathSegment{}, fmt.Errorf("invalid slice step '%s'", stepStr)
			}
			if stepVal == 0 {
				return PathSegment{}, fmt.Errorf("slice step cannot be zero")
			}
			// SECURITY: clamp to maxArrayIndex — a near-MaxInt step overflows
			// the consumers' `i += step` loops into negative indices (AD-002
			// C4). |step| >= segment width visits only the first element, so
			// the clamp never changes observable semantics.
			if stepVal > maxArrayIndex {
				stepVal = maxArrayIndex
			} else if stepVal < -maxArrayIndex {
				stepVal = -maxArrayIndex
			}
			step = stepVal
			flags |= FlagHasStep
		}
	}

	return PathSegment{
		Type:  ArraySliceSegment,
		Index: start, // Use Index field for start value
		End:   end,
		Step:  step,
		Flags: flags,
	}, nil
}

// parseJSONPointer parses JSON Pointer format paths like "/users/0/name"
func parseJSONPointer(path string) ([]PathSegment, error) {
	if path == "/" {
		return []PathSegment{{Type: PropertySegment, Key: ""}}, nil
	}

	path = strings.TrimPrefix(path, "/")
	parts := strings.Split(path, "/")

	// AD-002 P1 (P3): pointer segments previously bypassed MaxPathParseDepth —
	// ValidatePath counts '/' as data, so a 102-segment pointer path passed
	// validation while the equivalent dotted path was rejected (the same
	// stack-overflow defense, selectively enforced). Mirror parseDotNotation's
	// limit here.
	if len(parts) > MaxPathParseDepth {
		return nil, fmt.Errorf("path too deep: %d segments (max %d)", len(parts), MaxPathParseDepth)
	}

	segments := make([]PathSegment, 0, len(parts))
	for _, part := range parts {
		// Unescape JSON Pointer special characters using helper
		part = UnescapeJSONPointer(part)

		// Try to parse as numeric index using fast parser
		if index, ok := ParseIntFast(part); ok {
			var flags PathSegmentFlags
			if index < 0 {
				flags |= FlagIsNegative
			}
			segments = append(segments, PathSegment{
				Type:  ArrayIndexSegment,
				Index: index,
				Flags: flags,
			})
			continue
		}

		// Property access
		segments = append(segments, PathSegment{
			Type: PropertySegment,
			Key:  part,
		})
	}

	return segments, nil
}

// ValidatePath validates a path string for syntax correctness.
// FOCUSED: Only validates syntax (brackets, depth, array indices).
// SECURITY: Security validation (injection, traversal) should be done by caller.
// PERFORMANCE: Uses single-pass validation with fast path for simple paths.
func ValidatePath(path string) error {
	pathLen := len(path)

	// FAST PATH: Simple property path (alphanumeric + dots + underscores only)
	// This handles the vast majority of cases without complex validation
	isSimple := true
	depth := 1 // Start with 1 for the first segment
	for i := range pathLen {
		c := path[i]
		// Check for simple characters only
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') &&
			(c < '0' || c > '9') && c != '_' && c != '.' {
			isSimple = false
			break
		}
		if c == '.' {
			depth++
		}
	}

	if isSimple {
		// Simple validation passed - just check depth
		if depth > MaxPathParseDepth {
			return fmt.Errorf("path too deep: %d segments (max %d)", depth, MaxPathParseDepth)
		}
		return nil
	}

	// SLOW PATH: Complex path with brackets, braces, etc.
	// Single-pass validation for syntax only. depth starts at 1 for the first
	// segment (AD-002 m7: starting at 0 under-counted bracket paths by one —
	// "a[0].b" counted 2 vs its 3 real segments — so the reported depth and
	// this limit disagreed with both the simple-path counter and the parser).
	depth = 1
	inBracket := false
	bracketStart := 0
	inBrace := false
	braceStart := 0
	justClosedBracket := false
	escaped := false
	escapedBracketSeen := false // an escaped \[ or \] in the current dot-segment

	for i := 0; i < pathLen; i++ {
		c := path[i]

		// AD-002 P1 (MJ-P2): mirror the parser's post-bracket grammar —
		// parsePropertyWithArray/parseComplexSegment only accept '.','[','{'
		// (or end) after a bracket group, so anything else here reaches the
		// parser and fails there ("a.b[0]b" previously validated clean and
		// errored at parse time).
		if justClosedBracket && c != '.' && c != '[' && c != '{' {
			return fmt.Errorf("unexpected '%c' after ']' at position %d", c, i)
		}
		justClosedBracket = false

		// AD-002 (retrospective review): escape awareness — a backslash makes
		// the NEXT character data, not syntax. Without this, a literal key
		// containing many ESCAPED dots ("a\.b\.c…" as one key) inflated depth
		// by every escaped dot and was falsely rejected at half the real
		// limit; an escaped '[' or ']' was also mis-parsed as syntax here while
		// the parser treats it as data.
		if escaped {
			escaped = false
			if c == '[' || c == ']' {
				escapedBracketSeen = true
			}
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}

		// Track depth and validate brackets/array indices
		switch c {
		case '.':
			if !inBracket {
				depth++
				escapedBracketSeen = false
			}
		case '/':
			// SP-001r3 fuzz differential (c4acaa47…): pointer segments were
			// uncounted — a 101-slash path validated clean while the parser
			// counted 101 empty pointer segments and hit the depth limit.
			// Mirror the parser's per-slash segment count (brace/bracket
			// content is data and stays uncounted).
			if !inBracket && !inBrace {
				depth++
			}
		case '[':
			// AD-002 P1 (MJ-P2): bracket syntax inside an extraction field is
			// data ({a[0]} looks up the literal key "a[0]") — the parser's
			// brace branch never parses brackets in the field name.
			if !inBracket && !inBrace {
				inBracket = true
				bracketStart = i
				depth++
			}
		case ']':
			if inBracket {
				// Validate array index/slice content inside brackets
				content := path[bracketStart+1 : i]
				if err := validateArrayIndexContent(content, maxArrayIndex); err != nil {
					return err
				}
				inBracket = false
				justClosedBracket = true
			} else if inBrace {
				// Data inside an extraction field ({a[0]} — see '[' above).
			} else if !escapedBracketSeen {
				// AD-002 M13: a stray ']' with no open bracket passed the old
				// loop, so Set("a]x") sailed through syntax validation while
				// the parser treated it as a literal key — writes silently
				// landed on the wrong key.
				return fmt.Errorf("unmatched ']' at position %d", i)
			}
			// AD-002 P0: an escaped \[ earlier in this segment puts the parser
			// into literal-key mode for the property head (parsePropertyWithArray
			// scans for the first UNESCAPED '['), so this stray ']' is data —
			// "a\[0]" is the literal key "a[0]". Rejecting it here (the previous
			// behavior) made a documented escape spelling unusable end to end.
		case '{':
			// AD-002 P1 (MJ-P2): braces were previously untracked — "obj{"
			// validated clean and only failed at parse time ("missing closing
			// brace"). Track pairing and non-empty content to match the
			// parser's acceptance window.
			if !inBracket && !inBrace {
				inBrace = true
				braceStart = i
			}
		case '}':
			if inBrace && !inBracket {
				content := path[braceStart+1 : i]
				// Mirror parseComplexSegment's extraction-field rules (AD-002
				// P2 differential finding on "obj{x,}"): empty content, an
				// empty flat spec ("flat:"), and any blank comma-separated
				// piece are all parser-rejected.
				if content == "" || content == "flat:" {
					return fmt.Errorf("empty extraction field at position %d", braceStart)
				}
				if strings.Contains(content, ",") {
					for _, piece := range strings.Split(content, ",") {
						if strings.TrimSpace(piece) == "" {
							return fmt.Errorf("empty field name in extraction at position %d", braceStart)
						}
					}
				}
				inBrace = false
			} else if !inBracket {
				// SP-001r3 fuzz differential (b7e700d8…): a stray '}' with no
				// open brace passed validation while parseComplexSegment
				// rejected it ("}{." crasher) — the same validator-accepts-
				// parser-rejects class as the M13 stray-']' policy above,
				// which this mirrors.
				return fmt.Errorf("unmatched '}' at position %d", i)
			}
		}
	}

	// AD-002 M13: an unterminated '[X' passed the old loop (inBracket stayed
	// true with no closing check), so Set(json, "a[0", v) silently wrote the
	// literal key "[0" while Get on the same path errored — the read/write
	// divergence the SkipValidation path relies on this function to prevent.
	if inBracket {
		return fmt.Errorf("missing closing ']' for '[' at position %d", bracketStart)
	}

	// AD-002 P1 (MJ-P2): same closure guarantee for extraction braces —
	// parseComplexSegment rejects an unterminated '{', so validation does too.
	if inBrace {
		return fmt.Errorf("missing closing brace for '{' at position %d", braceStart)
	}

	if depth > MaxPathParseDepth {
		return fmt.Errorf("path too deep: %d segments (max %d)", depth, MaxPathParseDepth)
	}

	// SP-001r3 agreement gate: the scans above are a fast pre-filter, but the
	// parser's grammar is the authority — fuzzing found three holes in one
	// minute (stray '}', uncounted pointer depth, escaped-head + bracket +
	// trailing-dot interaction) where this scan accepted what ParsePath
	// rejects, and each patch invites the next drift (the AD-002 tokenizer
	// note's exact concern). Delegating the final verdict makes the
	// one-directional invariant hold by construction: ValidatePath-accepts
	// implies ParsePath-accepts. The converse is NOT claimed (R6 wording
	// fix): the pre-delegation scans are deliberately stricter than the
	// parser — e.g. a stray ']' or '}' is rejected here while ParsePath
	// treats it as a literal key, and validateNumericIndex enforces the
	// maxArrayIndex overflow bound — so ValidatePath-rejects does NOT imply
	// ParsePath-rejects. Cost: one path lookup, and on success the segments
	// are cached, so the caller's subsequent real parse is a cache hit.
	if _, err := ParsePath(path); err != nil {
		return err
	}

	return nil
}

// validateArrayIndexContent validates array index or slice content
// PERFORMANCE: Optimized to avoid strings.Contains and strings.Split allocations
func validateArrayIndexContent(content string, maxIndex int) error {
	if content == "" {
		return fmt.Errorf("empty array index")
	}

	// Handle wildcard - single character check
	if content == "*" {
		return nil
	}

	// Handle append syntax [+] - append to array
	if content == "+" {
		return nil
	}

	// Fast path: scan for colon without allocation
	hasColon := false
	for i := 0; i < len(content); i++ {
		if content[i] == ':' {
			hasColon = true
			break
		}
	}

	if hasColon {
		// AD-002 P1 (MJ-P1): mirror parseSliceAccess's grammar — at most two
		// colons ([start:end:step]) and a non-zero step. The validator
		// previously accepted "[1:3:0]" and "[1:2:3:4]" that the parser then
		// rejected, so callers surfaced parser-phase errors for paths that
		// passed validation (validate/parse acceptance diverged).
		colonCount := strings.Count(content, ":")
		first := strings.Index(content, ":")
		second := -1
		if rest := content[first+1:]; strings.Contains(rest, ":") {
			second = first + 1 + strings.Index(rest, ":")
		}
		if colonCount > 2 {
			return fmt.Errorf("invalid slice step '%s'", content[second+1:])
		}
		// Parse slice notation without strings.Split allocation
		start := 0
		for i := 0; i <= len(content); i++ {
			if i == len(content) || content[i] == ':' {
				if i > start {
					part := content[start:i]
					if err := validateNumericIndex(part, maxIndex); err != nil {
						return err
					}
				}
				start = i + 1
			}
		}
		if second >= 0 {
			// Third segment is the step (empty = default 1)
			if stepPart := content[second+1:]; stepPart != "" {
				if step, ok := ParseIntFast(stepPart); ok && step == 0 {
					return fmt.Errorf("slice step cannot be zero")
				}
			}
		}
		return nil
	}

	// Simple index
	return validateNumericIndex(content, maxIndex)
}

// validateNumericIndex validates a single numeric index
// PERFORMANCE: Manual parsing avoids strconv.Atoi allocation
func validateNumericIndex(s string, maxIndex int) error {
	// Allow negative sign
	sLen := len(s)
	if sLen == 0 {
		return fmt.Errorf("empty index")
	}

	negative := false
	start := 0
	if s[0] == '-' {
		negative = true
		start = 1
		if sLen == 1 {
			return fmt.Errorf("invalid index: %s", s)
		}
	}

	// Fast path for single digit
	if sLen-start == 1 {
		c := s[start]
		if c < '0' || c > '9' {
			return fmt.Errorf("invalid array index: %s", s)
		}
		return nil
	}

	// Check all characters are digits and parse value
	index := 0
	for i := start; i < sLen; i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return fmt.Errorf("invalid array index: %s", s)
		}
		// Check for overflow before multiplying
		if index > (maxIndex / 10) {
			return fmt.Errorf("array index out of reasonable range")
		}
		index = index*10 + int(c-'0')
	}

	if negative {
		index = -index
	}

	if index < -maxIndex || index > maxIndex {
		return fmt.Errorf("array index out of reasonable range: %d (range: %d to %d)",
			index, -maxIndex, maxIndex)
	}

	return nil
}

// String returns a string representation of the path segment
func (ps PathSegment) String() string {
	switch ps.Type {
	case PropertySegment:
		return ps.Key
	case ArrayIndexSegment:
		return fmt.Sprintf("[%d]", ps.Index)
	case ArraySliceSegment:
		start := ""
		end := ""
		step := ""

		if ps.HasStart() {
			start = strconv.Itoa(ps.Index) // Index stores start value for slices
		}
		if ps.HasEnd() {
			end = strconv.Itoa(ps.End)
		}
		if ps.HasStep() {
			step = ":" + strconv.Itoa(ps.Step)
		}

		return fmt.Sprintf("[%s:%s%s]", start, end, step)
	case WildcardSegment:
		return "[*]"
	case AppendSegment:
		// AD-002 P3: the only parser-producible type missing here — append
		// markers rendered as "[unknown:7]" in debug output.
		return "[+]"
	case ExtractSegment:
		if ps.IsFlatExtract() {
			return fmt.Sprintf("{flat:%s}", ps.Key)
		}
		return fmt.Sprintf("{%s}", ps.Key)
	default:
		return fmt.Sprintf("[unknown:%v]", ps.Type)
	}
}

// IsArrayAccess returns true if this segment accesses an array.
// Test-only convenience (production switches on Type directly) — AD-002 m10.
func (ps PathSegment) IsArrayAccess() bool {
	return ps.Type == ArrayIndexSegment || ps.Type == ArraySliceSegment || ps.Type == WildcardSegment
}

// GetArrayIndex returns the array index, handling negative indices.
// Test-only convenience (production normalizes via normalizeNegativeIndex-style
// helpers) — AD-002 m10.
func (ps PathSegment) GetArrayIndex(arrayLength int) (int, error) {
	if ps.Type != ArrayIndexSegment {
		return 0, fmt.Errorf("not an array index segment")
	}

	index := ps.Index
	if index < 0 {
		index = arrayLength + index
	}

	if index < 0 || index >= arrayLength {
		return 0, fmt.Errorf("array index %d out of bounds (length %d)", ps.Index, arrayLength)
	}

	return index, nil
}

// ParseAndValidateArrayIndex parses a string as an array index and validates it against array length
// Returns the index and true if successful, 0 and false otherwise
func ParseAndValidateArrayIndex(s string, arrayLength int) (int, bool) {
	index, ok := ParseArrayIndex(s)
	if !ok {
		return 0, false
	}

	// Handle negative indices
	if index < 0 {
		index = arrayLength + index
	}

	// Validate bounds
	if index < 0 || index >= arrayLength {
		return 0, false
	}

	return index, true
}
