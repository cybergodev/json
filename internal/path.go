package internal

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// ============================================================================ GLOBAL PATH SEGMENT CACHE PERFORMANCE: sharded RWMutex maps —
// one raw-string hash + RLock'd lookup per hit: no clock read, no interface boxing on the hot path.
// SECURITY: size is bounded to prevent unbounded cache growth; all mutation serializes on shard write locks,
// so the accounting cannot drift. ============================================================================

// Path cache configuration
const (
	pathCacheMaxPathLength = 256   // Maximum path length to cache
	pathCacheMaxSize       = 10000 // Maximum cached paths
	pathCacheEvictCount    = 1000  // Number of entries to evict when limit reached

	// Shard count must be a power of two (index = hash & mask). Per-shard bounds keep the shard-sum at or below the global bound,
	// so a single hot shard cannot crowd out the rest.
	pathCacheShardBits   = 4
	pathCacheShardCount  = 1 << pathCacheShardBits
	pathCacheMaxPerShard = pathCacheMaxSize / pathCacheShardCount
	pathCacheEvictBatch  = pathCacheEvictCount / pathCacheShardCount
)

// pathCacheEntry wraps cached path segments. Entries carry no recency bookkeeping: eviction is a random batch per shard —
// Go map range order is randomized per iteration, so victims are an unordered sample with no extra bookkeeping.
// A hot path that is evicted self-heals: the next lookup re-parses and re-inserts it.
type pathCacheEntry struct {
	segments []PathSegment
}

// pathCacheShard is one shard of the path segment cache. The write lock makes size accounting exact: inserts,
// overwrites and evictions serialize on the same lock, so the counter cannot drift from the map length.
type pathCacheShard struct {
	mu    sync.RWMutex
	items map[string]*pathCacheEntry
}

var (
	// pathCacheShards holds the cache shards; initialized in init().
	pathCacheShards [pathCacheShardCount]pathCacheShard

	// pathCacheSize tracks the total number of cached paths across shards. Reads are atomic;
	// increments/decrements happen under shard write locks.
	pathCacheSize int64

	// pathCacheMu serializes the global eviction valve.
	pathCacheMu sync.Mutex
)

func init() {
	for i := range pathCacheShards {
		pathCacheShards[i].items = make(map[string]*pathCacheEntry, pathCacheMaxPerShard)
	}
}

// pathCacheShardFor selects the shard owning path (FNV-1a, masked to the shard count).
func pathCacheShardFor(path string) *pathCacheShard {
	return &pathCacheShards[uint32(HashStringFNV1a(path))&(pathCacheShardCount-1)]
}

// lookupCachedPathSegments retrieves cached path segments if available. PERFORMANCE: one FNV hash + RLock'd map lookup —
// no clock read, no interface boxing, no allocation on the hit path.
func lookupCachedPathSegments(path string) ([]PathSegment, bool) {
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

// setCachedPathSegments stores path segments in cache with size limit. Only paths up to pathCacheMaxPathLength are cached.
// The stored slice is an exact-capacity copy: callers may append to their own slice without touching the shared backing array (see the ParsePath contract below).
func setCachedPathSegments(path string, segments []PathSegment) {
	if len(path) > pathCacheMaxPathLength || len(path) == 0 || len(segments) == 0 {
		return
	}

	// Global valve first: under heavy insertion pressure it keeps the total well
	// below pathCacheMaxSize before the shard-local bound is even reached.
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

	// Overwrites replace the entry in place; only NEW keys bump the counter. Both run
	// under the same write lock, so the counter matches the sum of shard map lengths exactly.
	if _, exists := shard.items[path]; !exists {
		atomic.AddInt64(&pathCacheSize, 1)
	}

	copied := make([]PathSegment, len(segments))
	copy(copied, segments)
	shard.items[path] = &pathCacheEntry{segments: copied}
	shard.mu.Unlock()
}

// evictShardBatch removes pathCacheEvictBatch arbitrary entries from shard. Caller must hold shard.mu (write).
// Go map range order is randomized per iteration, so the victims are an unordered sample —
// deliberate: insertion or recency ordering would reintroduce the per-hit bookkeeping cost this design removed.
// The counter adjustment runs under the same lock as the deletes, so it is exact.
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

// evictPathCacheEntries is the global safety valve used when the total cache size reaches pathCacheMaxSize: it drops one batch per shard.
// Shard-local bounds already cap growth; this only reduces pressure sooner.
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

// EscapeJSONPointer escapes special characters for JSON Pointer. Uses single-pass algorithm to avoid multiple allocations
//
// Currently test-only: production pointer handling only DECODES (UnescapeJSONPointer in the parse path); nothing composes pointers.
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

// UnescapeJSONPointer unescapes JSON Pointer special characters. Uses single-pass algorithm to avoid multiple allocations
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

// UnescapePathSegment unescapes special characters in a path segment. Handles: \. \\ \[ \] \{ \}.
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

// EscapedPathChars are the bytes a single backslash escapes in path syntax — the documented escape table \.
// \\ \[ \] \{ \}. Exported so the root package's routing predicates apply the same escape model when scanning paths.
// (The former unexported alias was merged into this single name, an earlier hardening round.)
const EscapedPathChars = ".\\[]{}"

// IndexUnescapedSpecial returns the byte index of the first UNESCAPED occurrence of any byte in targets within s.
// A backslash escapes the byte following it only when that byte is in EscapedPathChars —
// the same escape model as smartSplitPath and UnescapePathSegment,
// so every layer (parser, IterableValue.lookup, callers of this helper) answers "which characters are syntax" identically.
// Returns len(s) when no unescaped target exists.
func IndexUnescapedSpecial(s, targets string) int {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && i+1 < len(s) && strings.IndexByte(EscapedPathChars, s[i+1]) >= 0 {
			i++ // escaped char is data — skip it
			continue
		}
		if strings.IndexByte(targets, c) >= 0 {
			return i
		}
	}
	return len(s)
}

// PathSegmentFlags are bit flags for path segment options, exported for the public API layer.
type PathSegmentFlags uint8

// Bit flags for PathSegment fields to avoid pointer allocations
const (
	// FlagIsNegative marks an ArrayIndexSegment whose index counts from the end of the array.
	FlagIsNegative PathSegmentFlags = 1 << iota
	// FlagIsWildcard marks a wildcard segment.
	FlagIsWildcard
	// FlagIsFlat marks an ExtractSegment as a flat extraction.
	FlagIsFlat
	// FlagHasStart marks an ArraySliceSegment with an explicit start value in Index.
	FlagHasStart
	// FlagHasEnd marks an ArraySliceSegment with an explicit end value in End.
	FlagHasEnd
	// FlagHasStep marks an ArraySliceSegment with an explicit step value in Step.
	FlagHasStep
)

// PathSegment represents a single segment in a JSON path.
// Optimized to avoid pointer allocations by using direct values and bit flags
type PathSegment struct {
	// Type is the segment kind (a PathSegmentType constant).
	Type PathSegmentType
	// Key is the property name, used for PropertySegment and ExtractSegment.
	Key string
	// Index is the array index, used for ArrayIndexSegment and as the slice start value.
	Index int
	// End is the direct slice end value for ArraySliceSegment.
	End int
	// Step is the direct slice step value for ArraySliceSegment.
	Step int
	// Flags are the bit-packed PathSegmentFlags carrying slice presence and segment options.
	Flags PathSegmentFlags
}

// HasStart returns true if slice has a start value
func (ps *PathSegment) HasStart() bool { return ps.Flags&FlagHasStart != 0 }

// HasEnd returns true if slice has an end value
func (ps *PathSegment) HasEnd() bool { return ps.Flags&FlagHasEnd != 0 }

// HasStep returns true if slice has a step value
func (ps *PathSegment) HasStep() bool { return ps.Flags&FlagHasStep != 0 }

// IsFlatExtract returns true for flat extraction
func (ps *PathSegment) IsFlatExtract() bool { return ps.Flags&FlagIsFlat != 0 }

// PathSegmentType represents the type of path segment
type PathSegmentType int

// Path segment type constants for the kind field of PathSegment.
const (
	// PropertySegment accesses a map key by property name.
	PropertySegment PathSegmentType = iota
	// ArrayIndexSegment accesses an array element by index; a negative index counts from the end.
	ArrayIndexSegment
	// ArraySliceSegment applies a Python-style start:end:step slice to an array.
	ArraySliceSegment
	// WildcardSegment matches every element of an array or every value of an object.
	WildcardSegment
	// RecursiveSegment is the recursive-descent segment type.
	RecursiveSegment
	// FilterSegment is the filter-expression segment type.
	FilterSegment
	// ExtractSegment performs an extract operation ({key} syntax).
	ExtractSegment
	// AppendSegment appends a value to an array ([+] syntax).
	AppendSegment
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

// NewArraySliceSegment creates an array slice access segment. Accepts direct values instead of pointers to avoid heap allocations.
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

// emptyPathSegments is a cached empty slice for empty/root paths PERFORMANCE: Avoids repeated allocations for common empty path case.
// SAFETY: cap MUST remain 0 — this slice is shared process-wide and callers append to returned segments;
// cap==0 forces every append to reallocate, which is what makes the sharing race-free.
// Do not "optimize" this to a nonzero capacity (see the ParsePath contract below).
var emptyPathSegments = make([]PathSegment, 0)

// ParsePath parses a JSON path string into segments. PERFORMANCE: fast path for simple single-property access.
// Returns an error when the path syntax is invalid.
//
// CONCURRENCY: results are cached process-wide. The returned slice may be shared across goroutines via that cache —
// callers MUST NOT modify its elements. Appending is safe: cached slices are stored with cap == len,
// so an append reallocates instead of writing into the shared backing array.
func ParsePath(path string) ([]PathSegment, error) {
	if path == "" {
		return emptyPathSegments, nil
	}

	// Handle root path special case
	if path == "." {
		return emptyPathSegments, nil
	}

	// PERFORMANCE: Check cache first (lock-free)
	if segments, ok := lookupCachedPathSegments(path); ok {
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
				// '\\' must detour to parseDotNotation too: that is where the documented \. \\ \[
				// \] \{ \} escapes are unescaped, and storing the key verbatim here made the SAME
				// escaped spelling resolve differently at the root ("a\\b") vs one
				// level nested ("x.a\\b").
				if c == '.' || c == '[' || c == ']' || c == '{' || c == '}' || c == '\\' {
					hasSpecial = true
					break
				}
			}
			if !hasSpecial {
				// Single segment with no special chars. Branch on numeric/wildcard
				// to match multi-segment dot-notation (parseDotNotation) and JSON
				// Pointer behavior: a bare "0" equals "[0]", a bare "*" equals "[*]".
				seg, tokStatus := indexTokenSegment(path)
				switch tokStatus {
				case indexTokenOK:
					segments = []PathSegment{seg}
				case indexTokenOverflow:
					return nil, fmt.Errorf("invalid array index '%s'", path)
				default: // indexTokenNone
					if path == "*" {
						segments = []PathSegment{{
							Type:  WildcardSegment,
							Flags: FlagIsWildcard,
						}}
					} else {
						segments = []PathSegment{{Type: PropertySegment, Key: path}}
					}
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

// parseDotNotation parses dot notation paths like "user.name" or "users[0].name". PERFORMANCE: segment count is pre-calculated to avoid slice growth,
// and fast paths cover common simple cases (1-2 segments, no brackets). ESCAPE: handles \.
// \\ \[ \] \{ \} escape sequences. SECURITY: enforces MaxPathParseDepth to prevent stack-overflow paths.
func parseDotNotation(path string) ([]PathSegment, error) {
	pathLen := len(path)

	// FAST PATH: Check for simple dot-separated properties (no brackets/braces/escapes)
	// This handles cases like "user.name" or "a.b.c" efficiently
	// SECURITY/CONSISTENCY: a stray ']' routes to the slow path exactly like '}' — without it,
	// a bracket-free path containing ']' parsed differently depending on dot count (≤8 dots
	// split on every dot here; >8 dots hit smartSplitPath's negative-depth accounting and
	// merged), so the same syntax shape changed meaning with segment count.
	hasBrackets := false
	hasEscape := false
	dotCount := 0
	for i := 0; i < pathLen; i++ {
		c := path[i]
		if c == '[' || c == '{' || c == '}' || c == ']' {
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
		// Belt-and-suspenders only: dotCount <= 8 above means this check can never fire
		// (MaxPathParseDepth = 100). Kept as a depth invariant statement, NOT as a live
		// defense — the real depth gates run in the slow path and in the escape/bracket
		// handling.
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
					// agrees with the slow path below, which skips them.
					continue
				}
				// Numeric index, bare wildcard ("*"), or property name — one token,
				// one addressing, on every syntax form (indexTokenSegment).
				seg, tokStatus := indexTokenSegment(part)
				switch tokStatus {
				case indexTokenOK:
					segments[idx] = seg
				case indexTokenOverflow:
					return nil, fmt.Errorf("invalid array index '%s'", part)
				default: // indexTokenNone
					if part == "*" {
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
				}
				idx++
			}
		}
		return segments[:idx], nil
	}

	// Pre-calculate segment count for better allocation Count dots outside brackets and add 1
	// for the initial segment SECURITY: dotCount is reset before this pass — the fast-path scan
	// above already counted every dot of a bracket-free path, and re-using the value would
	// double-count and falsely reject legal paths.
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
	// This is consistent with ValidatePath's depth check. The early REJECTION is skipped
	// for escape-containing paths — dotCount there also counts ESCAPED dots, which are not
	// separators, so a legal path with ≥MaxPathParseDepth escaped dots (one literal key with many
	// dots) would be falsely rejected although its real segment count is tiny. The per-segment
	// checks in the parse loop below enforce the true limit; the estimate remains only
	// the capacity hint (an inflated estimate merely over-allocates once).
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
			// Numeric index or property name (indexTokenSegment — canonical-token
			// rule shared with the pointer parser: "01" is the object key "01").
			seg, tokStatus := indexTokenSegment(part)
			switch tokStatus {
			case indexTokenOK:
				segments = append(segments, seg)
			case indexTokenOverflow:
				return nil, fmt.Errorf("invalid array index '%s'", part)
			default: // indexTokenNone
				if part == "*" {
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
	}

	return segments, nil
}

// smartSplitPath splits path by dots while respecting extraction and array operation boundaries.
// PERFORMANCE: byte-index tracking replaces strings.Builder, single pass with pre-estimated capacity.
// ESCAPE: handles \. \\ \[ \] \{ \} escape sequences.
func smartSplitPath(path string) []string {
	pathLen := len(path)
	if pathLen == 0 {
		return nil
	}

	// Pre-estimate capacity: count dots outside brackets in single pass
	// Also detect escape sequences and brackets/braces.
	//
	// ESCAPE MODEL (must agree with the split pass below, ValidatePath, and the segment parsers):
	// an escaped special char is DATA and never counts toward depth; a closer seen at depth 0
	// is also data when an escaped opener occurred earlier in the current segment (it cannot
	// close an opener that was escaped). Without this, `a\[0].a` swallowed the dot and resolved
	// to the single literal key "a[0].a" while ValidatePath counted two segments — a silent
	// read/write divergence fixed to the documented escape table ( `\[` literalizes only
	// the bracket; the dot still splits).
	dotCount := 0
	braceDepth := 0
	bracketDepth := 0
	hasBrackets := false
	hasBraces := false
	hasEscape := false
	escapedBracket := false // \[ or \] seen since the last dot
	escapedBrace := false   // \{ or \} seen since the last dot

	// Traditional loop so escaped pairs can be skipped in one step.
	for i := 0; i < pathLen; i++ {
		c := path[i]
		switch c {
		case '\\':
			// Check for escape sequence
			if i+1 < pathLen {
				next := path[i+1]
				if next == '.' || next == '\\' || next == '[' || next == ']' || next == '{' || next == '}' {
					hasEscape = true
					switch next {
					case '[', ']':
						escapedBracket = true
					case '{', '}':
						escapedBrace = true
					}
					i++ // escaped char is data — skip the pair
				}
			}
		case '{':
			braceDepth++
			hasBraces = true
		case '}':
			if braceDepth > 0 {
				braceDepth--
			} else if !escapedBrace {
				braceDepth-- // no escape context: preserve legacy stray-'}' accounting
			}
		case '[':
			bracketDepth++
			hasBrackets = true
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			} else if !escapedBracket {
				bracketDepth-- // no escape context: preserve legacy stray-']' accounting
			}
		case '.':
			if braceDepth == 0 && bracketDepth == 0 {
				dotCount++
			}
			escapedBracket = false
			escapedBrace = false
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
	escapedBracket = false
	escapedBrace = false

	// Use traditional for loop so i++ can skip escaped characters
	for i := 0; i < pathLen; i++ {
		c := path[i]
		switch c {
		case '\\':
			// Skip escaped character (don't treat as special)
			if i+1 < pathLen {
				next := path[i+1]
				if next == '.' || next == '\\' || next == '[' || next == ']' || next == '{' || next == '}' {
					switch next {
					case '[', ']':
						escapedBracket = true
					case '{', '}':
						escapedBrace = true
					}
					i++ // Skip next character - works in traditional for loop
					continue
				}
			}
		case '{':
			braceDepth++
		case '}':
			if braceDepth > 0 {
				braceDepth--
			} else if !escapedBrace {
				braceDepth-- // no escape context: preserve legacy stray-'}' accounting
			}
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			} else if !escapedBracket {
				bracketDepth-- // no escape context: preserve legacy stray-']' accounting
			}
		case '.':
			// Only split on dots when we're not inside braces or brackets
			if braceDepth == 0 && bracketDepth == 0 {
				if i > start {
					parts = append(parts, path[start:i])
				}
				start = i + 1
				escapedBracket = false
				escapedBrace = false
			}
		}
	}

	// Add the last part
	if start < pathLen {
		parts = append(parts, path[start:])
	}

	return parts
}

// parsePropertyWithArray parses property access with array notation like "users[0]" or "data[1:3]" Bracket scans are escape-aware —
// an ESCAPED '[' is data, so a part like `a\[0]` resolves to the single literal key "a[0]" (the escape table documents `\[` ) instead of property "a\" plus array index 0.
func parsePropertyWithArray(part string) ([]PathSegment, error) {
	var segments []PathSegment

	bracketIndex := IndexUnescapedSpecial(part, "[")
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
		closeBracket := IndexUnescapedSpecial(remaining, "]")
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
			// An escaped \} inside is data — the closer is the first
			// UNESCAPED '}' (remaining[0] is '{', not a target).
			braceEnd := IndexUnescapedSpecial(remaining, "}")
			if braceEnd == len(remaining) {
				return nil, fmt.Errorf("missing closing brace in '%s'", remaining)
			}

			extractPart := remaining[1:braceEnd]

			// ONE owner for the flat-prefix/flag/Key construction: NewExtractSegment (the
			// inline copy here was its drift twin). The trimmed Key drives the validation
			// below; a multi-field rebuild writes back into seg.Key before append.
			seg := NewExtractSegment(extractPart)
			actualExtract := seg.Key

			// Validate extraction field name(s)
			if actualExtract == "" {
				return nil, fmt.Errorf("empty extraction field in '%s'", remaining[:braceEnd+1])
			}

			// EXTRACTION FIELD GRAMMAR (disclosed divergences, minors #10/#11):
			// - Whitespace: multi-field lists are comma-split with TRIMMED entries
			// ("{a, b}" → "a","b"); a SINGLE field keeps its bytes verbatim — obj{ a }
			// looks up the key " a ", not "a". Trimming the single-field form would be a
			// behavior change for keys with leading/trailing spaces.
			// - Escapes: field names are stored WITHOUT UnescapePathSegment (the sibling
			// property branches unescape) — obj{a\.b} looks up the literal "a\.b". Escape
			// handling here would change matches only for keys currently unmatchable;
			// '.' inside {k.x} is a nested-key separator, so the escape-free grammar is
			// deliberate.
			if strings.Contains(actualExtract, ",") {
				fields := strings.Split(actualExtract, ",")
				validatedFields := make([]string, 0, len(fields))
				for _, field := range fields {
					field = strings.TrimSpace(field)
					if field == "" {
						return nil, fmt.Errorf("empty field name in extraction '%s'", remaining[:braceEnd+1])
					}
					// No identifier-shaped gate here: both branches accept any non-empty field
					// name (empty fields are still rejected above), so the same literal key
					// is reachable as obj{k.x} and as obj{k.x,y}.
					validatedFields = append(validatedFields, field)
				}
				// Rebuild with trimmed and validated fields
				actualExtract = strings.Join(validatedFields, ",")
			}

			// Carry the (possibly rebuilt) trimmed field list on the already-constructed
			// segment — rebuilding via NewExtractSegment here would re-run the flat-prefix
			// check on text it was stripped from and lose the flag.
			seg.Key = actualExtract
			segments = append(segments, seg)

			remaining = remaining[braceEnd+1:]
			continue
		}

		// Check for array access
		if strings.HasPrefix(remaining, "[") {
			// Escape-aware closer scan (same rationale as the brace
			// scan above; remaining[0] is the unescaped '[').
			bracketEnd := IndexUnescapedSpecial(remaining, "]")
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

		// If we reach here, it's a property name at the beginning Find the next special character
		// — escaped \[ / \{ are data, so a part like `a\{b\}` finds NO special character
		// and stays one literal property instead of splitting at the escaped brace.
		nextSpecial := IndexUnescapedSpecial(remaining, "[{")

		// Reaching here means remaining does not start with '[' or '{' (both
		// handled above), so nextSpecial is always > 0: consume the property
		// name up to the next special character and loop.
		propertyName := remaining[:nextSpecial]
		// Unescape like the sibling branches (parsePropertyWithArray and parseDotNotation):
		// `a\.b{x}` must look up the literal key "a.b", not "a\.b".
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

	// Simple index access - use fast parser to avoid strconv error allocations.
	// Canonical-token gate first: "01" is not an element index under the RFC 6901 rule
	// (see IsCanonicalIndexToken), and bracket syntax carries no property form, so a
	// non-canonical digit token fails loudly instead of silently addressing element 1.
	if !IsCanonicalIndexToken(arrayPart) {
		return PathSegment{}, fmt.Errorf("invalid array index '%s'", arrayPart)
	}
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

// parseSliceAccess parses slice notation like "1:3", "::2", "::-1" Optimized to avoid strings.Split allocation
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
	// colon2-colon1 == 1 means adjacent colons (::step), handled below by parsing
	// between colons as empty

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
			// SECURITY: clamp to MaxArrayIndex — a near-MaxInt step overflows the consumers'
			// `i += step` loops into negative indices. |step| >= segment width visits only
			// the first element, so the clamp never changes observable semantics.
			if stepVal > MaxArrayIndex {
				stepVal = MaxArrayIndex
			} else if stepVal < -MaxArrayIndex {
				stepVal = -MaxArrayIndex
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

// indexTokenStatus classifies a numeric-looking token for the element-addressing parsers.
type indexTokenStatus int

const (
	// indexTokenNone: not a canonical index token ("01", "1a", "") —
	// the caller falls through to its wildcard/property branches (RFC 6901 §3 leading-zero rule).
	indexTokenNone indexTokenStatus = iota
	// indexTokenOverflow: canonical but unrepresentable (int overflow) — addressing fails loudly on every syntax form,
	// never a silent property fallback.
	indexTokenOverflow
	// indexTokenOK: canonical and representable — seg holds the ArrayIndexSegment.
	indexTokenOK
)

// indexTokenSegment builds the ArrayIndexSegment for a canonical index token ("0", "7", "-3" — no leading zeros, per IsCanonicalIndexToken).
// indexTokenNone when the token is not a canonical index; the caller then falls through to its wildcard/property branches.
// indexTokenOverflow when the token is canonical but its magnitude overflows int —
// bracket syntax already errors on that (parseArrayAccess), so dot and Pointer callers must too.
// The canonical-token rule is funneled through here so one token addresses one way on every syntax form (fast single-segment path, parseDotNotation fast/slow, parseJSONPointer).
func indexTokenSegment(token string) (PathSegment, indexTokenStatus) {
	if !IsCanonicalIndexToken(token) {
		return PathSegment{}, indexTokenNone
	}
	index, ok := ParseIntFast(token)
	if !ok {
		return PathSegment{}, indexTokenOverflow
	}
	// NOTE (accepted limitation): unlike bracket tokens (validateNumericIndex caps
	// ±MaxArrayIndex), dot/Pointer canonical tokens keep NO magnitude bound. A bound here would
	// reject near-MaxInt64 magnitude tokens at PARSE time, breaking documents keyed by large
	// digit strings (e.g. unix-timestamp keys) that the opGet numeric-key map fallback resolves.
	// The inconsistency is validator-vs-parser only (ValidatePath's bracket arm enforces the
	// bound); the runtime outcome for an accepted huge token is a loud OOB/extension error on
	// arrays and a normal key lookup on maps — never silent corruption.
	var flags PathSegmentFlags
	if index < 0 {
		flags |= FlagIsNegative
	}
	return PathSegment{Type: ArrayIndexSegment, Index: index, Flags: flags}, indexTokenOK
}

// IsCanonicalIndexToken reports whether s is a canonical array-index token,
// under the RFC 6901 §3 rule parseJSONPointer enforces: digit-only, no leading zero ("0" stays index 0; "01" is the object key "01").
// Negative tokens ("-1", "-01") keep the library's documented from-the-end extension.
// Every element-addressing parser (dot fast/slow paths, single-segment shortcut, bracket indices) and the Set/Delete walkers route through this predicate,
// so one token addresses one target on every operation.
func IsCanonicalIndexToken(s string) bool {
	if s == "" {
		return false
	}
	digits := s
	if s[0] == '-' {
		digits = s[1:]
		if digits == "" {
			return false
		}
	} else if len(digits) > 1 && digits[0] == '0' {
		return false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	return true
}

// SplitJSONPointer returns the raw, unescaped tokens of an RFC 6901 path for the Set/Delete navigation walkers.
// It is the canonical tokenizer — the same parseJSONPointer Get uses —
// so overflow digit tokens ("/99999999999999999999") error instead of silently becoming object keys,
// and the segment count keeps the MaxPathParseDepth cap. The walkers previously hand-rolled strings.Split + UnescapeJSONPointer here,
// whose edge-token verdicts could diverge from the parser behind the ValidatePath gate.
// Canonical and negative index tokens come back as their decimal spelling,
// so the walkers' ParseArrayIndex+IsCanonicalIndexToken classification is unchanged: every path that passes validation tokenizes identically.
func SplitJSONPointer(path string) ([]string, error) {
	segments, err := parseJSONPointer(path)
	if err != nil {
		return nil, err
	}
	tokens := make([]string, len(segments))
	for i, seg := range segments {
		switch seg.Type {
		case ArrayIndexSegment:
			tokens[i] = strconv.Itoa(seg.Index)
		case PropertySegment:
			tokens[i] = seg.Key
		default:
			return nil, fmt.Errorf("unsupported JSON Pointer segment type %d", seg.Type)
		}
	}
	return tokens, nil
}

// parseJSONPointer parses JSON Pointer format paths like "/users/0/name"
func parseJSONPointer(path string) ([]PathSegment, error) {
	if path == "/" {
		return []PathSegment{{Type: PropertySegment, Key: ""}}, nil
	}

	path = strings.TrimPrefix(path, "/")
	parts := strings.Split(path, "/")

	// Pointer segments are subject to the same MaxPathParseDepth limit as dotted paths — one
	// stack-overflow defense, enforced uniformly. Mirror parseDotNotation's limit here.
	if len(parts) > MaxPathParseDepth {
		return nil, fmt.Errorf("path too deep: %d segments (max %d)", len(parts), MaxPathParseDepth)
	}

	segments := make([]PathSegment, 0, len(parts))
	for _, part := range parts {
		// Unescape JSON Pointer special characters using helper
		part = UnescapeJSONPointer(part)

		// Numeric index or property access. RFC 6901 §3 reserves index interpretation
		// for canonical digit-only tokens — "01" is the object key "01", never index 1
		// (leading zeros rejected; "0" alone stays index 0). Negative tokens keep the
		// library's documented from-the-end extension.
		seg, tokStatus := indexTokenSegment(part)
		switch tokStatus {
		case indexTokenOK:
			segments = append(segments, seg)
			continue
		case indexTokenOverflow:
			// RFC 6901: a canonical all-digit token MUST address an array index — an
			// unrepresentable magnitude errors instead of silently becoming an object key
			// (parity with bracket syntax, which rejects the same token).
			return nil, fmt.Errorf("invalid array index '%s'", part)
		}

		// Property access
		segments = append(segments, PathSegment{
			Type: PropertySegment,
			Key:  part,
		})
	}

	return segments, nil
}

// ValidatePath validates a path string for syntax correctness. FOCUSED: Only validates syntax (brackets, depth, array indices).
// Returns nil for a valid path, otherwise an error describing the first violation.
// SECURITY: Security validation (injection, traversal) should be done by caller.
// PERFORMANCE: Uses single-pass validation with fast path for simple paths.
func ValidatePath(path string) error {
	pathLen := len(path)

	// Length gate: MaxPathLength is the library-wide path ceiling every processor funnel
	// already enforces before reaching this parser (single source of truth in constants.go).
	// Enforcing it HERE as well keeps the ValidatePath-accepts ⇒ ParsePath-accepts agreement
	// holding for the one processor-independent entry point — the global compiled-path cache
	// (fed by IterableValue), whose insert runs CompilePath → ValidatePath — so an oversize
	// path can never be compiled or cached.
	if pathLen > MaxPathLength {
		return fmt.Errorf("path length %d exceeds maximum %d", pathLen, MaxPathLength)
	}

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
		// Agreement gate, same as the slow path below: even a simple-shaped path can carry a
		// segment the parser rejects — a digit-only dot-segment parses as an ARRAY index token,
		// and an overflow magnitude ("a.99999999999999999999") errors there while this scan
		// accepts it. Delegating the verdict keeps ValidatePath-accepts ⇒ ParsePath-accepts
		// holding BY CONSTRUCTION on the fast path too. Cost: one cache-hit lookup.
		if _, err := ParsePath(path); err != nil {
			return err
		}
		return nil
	}

	// SLOW PATH: Complex path with brackets, braces, etc.
	// Single-pass validation for syntax only. The seed depth of 1 represents the leading
	// property segment ("a[0].b" has 3 segments) — but a path that BEGINS with '[' or '/'
	// has NO leading property: its first segment comes from the '[' / '/' increment itself,
	// so seeding 1 there counted one phantom segment and falsely rejected a maximal-depth
	// Pointer / bracket-leading path the parser accepts (effective limit was 99 for those
	// shapes). Brace-leading extractions keep the seed: '{' does not increment depth, so the
	// seed IS the extraction segment's count.
	depth = 1
	if pathLen > 0 && (path[0] == '[' || path[0] == '/') {
		depth = 0
	}
	inBracket := false
	bracketStart := 0
	inBrace := false
	braceStart := 0
	justClosedBracket := false
	escaped := false
	escapedBracketSeen := false // an escaped \[ or \] in the current dot-segment
	escapedBraceSeen := false   // an escaped \{ or \} in the current dot-segment

	for i := 0; i < pathLen; i++ {
		c := path[i]

		// Mirror the parser's post-bracket grammar —
		// parsePropertyWithArray/parseComplexSegment only accept '.','[','{'
		// (or end) after a bracket group; anything else is rejected here
		// instead of surfacing as a parse-time error (e.g. "a.b[0]b").
		if justClosedBracket && c != '.' && c != '[' && c != '{' {
			return fmt.Errorf("unexpected '%c' after ']' at position %d", c, i)
		}
		justClosedBracket = false

		// Escape awareness — a backslash makes
		// the NEXT character data, not syntax. Without this, a literal key
		// containing many ESCAPED dots ("a\.b\.c…" as one key) would inflate
		// depth by every escaped dot and be falsely rejected at half the real
		// limit; an escaped '[' or ']' would also be mis-parsed as syntax here
		// while the parser treats it as data.
		if escaped {
			escaped = false
			if c == '[' || c == ']' {
				escapedBracketSeen = true
			}
			if c == '{' || c == '}' {
				escapedBraceSeen = true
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
				escapedBraceSeen = false
			}
		case '/':
			// Mirror the parser's per-slash segment count — each '/' outside
			// braces/brackets starts a pointer segment (brace/bracket
			// content is data and stays uncounted).
			if !inBracket && !inBrace {
				depth++
			}
		case '[':
			// Bracket syntax inside an extraction field is data ({a[0]} looks up the literal key
			// "a[0]") — the parser's brace branch never parses brackets in the field name.
			if !inBracket && !inBrace {
				inBracket = true
				bracketStart = i
				depth++
			}
		case ']':
			if inBracket {
				// Validate array index/slice content inside brackets
				content := path[bracketStart+1 : i]
				if err := validateArrayIndexContent(content, MaxArrayIndex); err != nil {
					return err
				}
				inBracket = false
				justClosedBracket = true
			} else if inBrace {
				// Data inside an extraction field ({a[0]} — see '[' above).
			} else if !escapedBracketSeen {
				// A stray ']' with no open bracket is rejected so it cannot pass validation
				// while the parser treats it as a literal key — an acceptance gap that would land
				// writes on the wrong key.
				return fmt.Errorf("unmatched ']' at position %d", i)
			}
			// An escaped \[ earlier in this segment puts the parser
			// into literal-key mode for the property head (parsePropertyWithArray
			// scans for the first UNESCAPED '['), so this stray ']' is data —
			// "a\[0]" is the literal key "a[0]" (a documented escape spelling).
		case '{':
			// Track brace pairing and non-empty content to match the parser's
			// acceptance window (an unterminated '{' is parse-rejected).
			if !inBracket && !inBrace {
				inBrace = true
				braceStart = i
			}
		case '}':
			if inBrace && !inBracket {
				content := path[braceStart+1 : i]
				// Mirror parseComplexSegment's extraction-field rules: empty
				// content, an empty flat spec ("flat:"), and any blank
				// comma-separated piece are all parser-rejected.
				if content == "" || content == "flat:" {
					return fmt.Errorf("empty extraction field at position %d", braceStart)
				}
				if strings.Contains(content, ",") {
					for piece := range strings.SplitSeq(content, ",") {
						if strings.TrimSpace(piece) == "" {
							return fmt.Errorf("empty field name in extraction at position %d", braceStart)
						}
					}
				}
				inBrace = false
			} else if !inBracket && !escapedBraceSeen {
				// A stray '}' with no open brace is rejected — parseComplexSegment rejects it
				// too, mirroring the stray-']' policy above (the same
				// validator-accepts-parser-rejects class). An escaped \{ earlier in this segment
				// exempts it, mirroring escapedBracketSeen: the closer cannot pair
				// with an escaped opener, so both validator and parser treat it as data ("a\{b}"
				// is the literal key "a{b}").
				return fmt.Errorf("unmatched '}' at position %d", i)
			}
		}
	}

	// An unterminated '[X' must fail validation: the parser rejects it too,
	// and letting it through would diverge reads from writes — exactly what
	// the SkipValidation path relies on this function to prevent.
	if inBracket {
		return fmt.Errorf("missing closing ']' for '[' at position %d", bracketStart)
	}

	// Same closure guarantee for extraction braces —
	// parseComplexSegment rejects an unterminated '{', so validation does too.
	if inBrace {
		return fmt.Errorf("missing closing brace for '{' at position %d", braceStart)
	}

	if depth > MaxPathParseDepth {
		return fmt.Errorf("path too deep: %d segments (max %d)", depth, MaxPathParseDepth)
	}

	// Agreement gate: the scans above are a fast pre-filter, but the parser's grammar
	// is the authority. Delegating the final verdict makes the one-directional invariant hold
	// by construction: ValidatePath-accepts implies ParsePath-accepts. The converse is NOT
	// claimed: the pre-delegation scans are deliberately stricter than the parser — e.g. a stray
	// ']' or '}' is rejected here while ParsePath treats it as a literal key,
	// and validateNumericIndex enforces the MaxArrayIndex overflow bound —
	// so ValidatePath-rejects does NOT imply ParsePath-rejects. Cost: one path lookup,
	// and on success the segments are cached, so the caller's subsequent real parse
	// is a cache hit.
	if _, err := ParsePath(path); err != nil {
		return err
	}

	return nil
}

// validateArrayIndexContent validates array index or slice content PERFORMANCE: Optimized to avoid strings.Contains and strings.Split allocations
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
		// Mirror parseSliceAccess's grammar — at most two colons ([start:end:step])
		// and a non-zero step — so validation and parsing accept the same slice forms and callers
		// never see parser-phase errors for paths that passed validation.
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

// validateNumericIndex validates a single numeric index PERFORMANCE: Manual parsing avoids strconv.Atoi allocation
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
		// Append markers render as "[+]".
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

// ParseAndValidateArrayIndex parses a string as an array index, and validates it against array length.
// Returns the index and true if successful, 0 and false otherwise.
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
