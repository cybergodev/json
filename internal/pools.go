package internal

import (
	"sync"
)

// ============================================================================
// PERFORMANCE OPTIMIZATION POOLS
// These pools reduce heap allocations in hot paths
// ============================================================================

const (
	// Pool size thresholds largeSliceSize is the hint above which path-segment slices are allocated directly instead of from a pool.
	largeSliceSize = 128
)

// ----------------------------------------------------------------------------
// SORTED KEYS POOL - For encodeSortedMap's wide-map collect-and-sort path
// ----------------------------------------------------------------------------

// smallKeysBufSize is the map width below which encodeSortedMap collects (key,value) pairs
// into a fixed-size stack array instead of the pool: small maps dominate real JSON
// (nested two/three-key objects),
// a stack array is deterministically allocation-free,
// and pool Get/defer/Put traffic per nested map costs more than the allocation it avoids (see encodeSortedMap).
const smallKeysBufSize = 8

// maxPooledKeysCap bounds the key-slice capacity retained by the pool. Wider maps allocate directly and are dropped after use,
// so one huge map cannot pin a huge buffer in the pool. At 256 keys a retained buffer costs at most ~4KB,
// which keeps even the wide-map steady state (reused exact-cap buffer) inside the pool while bounding pinned memory.
const maxPooledKeysCap = 256

// sortedKeysPool pools []string buffers used to collect map keys before sorting (encodeSortedMap's wide-map tier).
// Profiling showed that allocation was ~30% of ALL allocated objects on the Set/Delete path,
// where every result encode sorts the keys of a multi-key map.
//
// New hands out a small buffer deliberately: GetSortedKeysSlice swaps in an exact-capacity buffer whenever the pooled one is smaller than the caller's hint,
// so buffers in circulation are gradually sized to actual workloads instead of every first-time Get pinning a max-size (4KB) buffer per P.
var sortedKeysPool = sync.Pool{
	New: func() any {
		s := make([]string, 0, 16)
		return &s
	},
}

// GetSortedKeysSlice retrieves a pooled []string buffer for key collection. hint is the expected number of keys;
// hints above maxPooledKeysCap allocate directly instead of from the pool.
func GetSortedKeysSlice(hint int) *[]string {
	if hint > maxPooledKeysCap {
		s := make([]string, 0, hint)
		return &s
	}
	s := sortedKeysPool.Get().(*[]string)
	if cap(*s) < hint {
		// The pooled buffer is smaller than needed: appending would regrow it through several
		// copy rounds, and after every GC pool clear that churn repeats (it measurably slows
		// 100-key map encodes). Swap in one exact-sized buffer instead.
		ns := make([]string, 0, hint)
		s = &ns
	} else {
		*s = (*s)[:0]
	}
	return s
}

// PutSortedKeysSlice returns a key buffer to the pool. Buffers that grew past maxPooledKeysCap are discarded.
func PutSortedKeysSlice(s *[]string) {
	if s == nil {
		return
	}
	if cap(*s) > maxPooledKeysCap {
		return // Don't pool very large key buffers
	}
	*s = (*s)[:0]
	sortedKeysPool.Put(s)
}

// ----------------------------------------------------------------------------
// PATH SEGMENT SLICE POOL - For path parsing results
// ----------------------------------------------------------------------------

var (
	// smallPathPool pools small []PathSegment slices (cap 4)
	smallPathPool = sync.Pool{
		New: func() any {
			s := make([]PathSegment, 0, 4)
			return &s
		},
	}

	// mediumPathPool pools medium []PathSegment slices (cap 8)
	mediumPathPool = sync.Pool{
		New: func() any {
			s := make([]PathSegment, 0, 8)
			return &s
		},
	}

	// largePathPool pools large []PathSegment slices (cap 16)
	largePathPool = sync.Pool{
		New: func() any {
			s := make([]PathSegment, 0, 16)
			return &s
		},
	}
)

// GetPathSegmentSlice retrieves a pooled []PathSegment slice
func GetPathSegmentSlice(hint int) *[]PathSegment {
	// SECURITY: For hints larger than pool capacity, allocate directly — a pooled cap-16 slice
	// would immediately regrow and be dropped at Put (cap > 32 is not pooled), churning
	// allocations for deep paths. Hints in (16, largeSliceSize] still take the cap-16 large pool
	// and may regrow by append; the threshold trades that churn against extra pooling (the
	// Processor-level getPathSegments wrapper passes 8).
	if hint > largeSliceSize {
		s := make([]PathSegment, 0, hint)
		return &s
	}
	var s *[]PathSegment
	switch {
	case hint <= 4:
		s = smallPathPool.Get().(*[]PathSegment)
	case hint <= 8:
		s = mediumPathPool.Get().(*[]PathSegment)
	default:
		s = largePathPool.Get().(*[]PathSegment)
	}
	*s = (*s)[:0]
	return s
}

// PutPathSegmentSlice returns a []PathSegment slice to the pool
func PutPathSegmentSlice(s *[]PathSegment) {
	if s == nil {
		return
	}
	c := cap(*s)
	if c > 32 {
		return // Don't pool very large slices
	}
	*s = (*s)[:0]
	switch {
	case c <= 4:
		smallPathPool.Put(s)
	case c <= 8:
		mediumPathPool.Put(s)
	default:
		largePathPool.Put(s)
	}
}

// ----------------------------------------------------------------------------
// FAST LINE PARSER POOL - For whole-document number-preserving decodes
// ----------------------------------------------------------------------------

// fastLineParserCacheClearBound bounds the key cache a pooled FastLineParser may retain between checkouts.
// JSONL streams keep their own long-lived parser (the cache stays warm across lines);
// whole-document checkouts serve ONE value per Get,
// so a cache grown past the bound by a previous wide document would pin stale keys for the pool's lifetime — cleared on Put instead.
const fastLineParserCacheClearBound = 256

// fastLineParserScratchCapBound bounds the escape-decode workspace a pooled FastLineParser retains between checkouts.
// scratch grows to the largest escaped string chunk of the widest line seen (up to JSONLMaxLineSize, default 1MB);
// without a bound one wide line pins that capacity in the pool until a GC pool clear.
// Above the bound the workspace is dropped — the next checkout regrows it lazily from nil (nil[:0] is a valid empty slice).
const fastLineParserScratchCapBound = 32768 // MaxPoolBufferSize

// fastLineParserPool pools FastLineParser instances for whole-document decode callers (decodeToAnyBytes' preserve fast path): one parser struct + warmed key map per checkout instead of per call.
// Parsers are single-goroutine artifacts; each Get hands out an exclusive instance until Put.
var fastLineParserPool = sync.Pool{
	New: func() any {
		return NewFastLineParser()
	},
}

// GetFastLineParser retrieves a pooled parser for exclusive single-goroutine use.
// The caller MUST PutFastLineParser it when done (defer is fine).
func GetFastLineParser() *FastLineParser {
	return fastLineParserPool.Get().(*FastLineParser)
}

// PutFastLineParser returns a parser to the pool.
// Parsers with an oversized key cache are cleared first (see fastLineParserCacheClearBound).
// The numberLeaf hook is cleared HERE,
// rather than relying on ParseLineAnyPreserving's post-call reset:
// a future caller pooling from a defer while a panic unwinds through the preserving parse would otherwise leave the hook installed,
// and the next checkout would inherit a stale hook targeting the previous caller's closure.
func PutFastLineParser(p *FastLineParser) {
	if p == nil {
		return
	}
	if len(p.keyCache) > fastLineParserCacheClearBound {
		clear(p.keyCache)
	}
	// Bounded retention: a >32KB scratch (one wide line's escape workspace) is dropped
	// instead of pinned in the pool; nil[:0] stays a valid empty slice on next checkout.
	if cap(p.scratch) > fastLineParserScratchCapBound {
		p.scratch = nil
	} else {
		p.scratch = p.scratch[:0]
	}
	p.numberLeaf = nil
	// Gate hygiene: pooled parsers never carry JSONL gates (their owners set them per
	// stream on non-pooled instances), but a stale trip verdict must never survive a
	// return — the next checkout starts clean.
	p.gateTrip = JSONLGateNone
	fastLineParserPool.Put(p)
}
