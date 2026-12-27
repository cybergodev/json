package json

import (
	"cmp"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/cybergodev/json/internal"
)

// ============================================================================
// VALIDATION CACHE
// The validation-result cache for securityValidator (security.go) — a self-contained concern with its own mutex,
// byte budget, LRU eviction, and lifecycle. The validator composes it;
// Close() releases the cache separately from validator shutdown.
// ============================================================================

// validationCacheEntry holds a cache entry with an insertion-order stamp for eviction.
// Entry existence IS the success marker: store() runs only after a fully successful validation (rejections are never cached),
// so no `validated` flag is needed.
type validationCacheEntry struct {
	insertOrder uint64 // monotonic insertion sequence: eviction orders by INSERTION, not use —
	// lookups never refresh it (the type doc below has the accurate contract).
	// A counter rather than a wall-clock stamp: Unix-second stamps collide under burst
	// insertion, degenerating the oldest-first sort (evictLRU) to arbitrary selection.
	input string // exact validated input; compared on hit to defeat hash collisions
	// generation snapshots globalPatternGeneration at validation time. The global pattern registry is scanned live,
	// but a validation-cache HIT skips scanning entirely — so a pattern registered AFTER a document was cached would never see it.
	// A generation mismatch converts the hit into a miss; the document is rescanned and re-cached.
	generation uint64
}

// validationKey is the map key for the validation cache. It is a fixed-size, comparable value (length + one identity hash),
// so constructing it allocates nothing.
type validationKey struct {
	length int
	h1     uint64
}

// evictEntry is one validation-cache eviction candidate: the map key plus the entry's insertion-order stamp,
// collected for age-order selection.
type evictEntry struct {
	key         validationKey
	insertOrder uint64
}

// validationCacheMaxInputSize caps the size of a SINGLE input retained in the validation cache.
// Inputs above it are not cached; the cost is revalidation on every use.
// Deliberately 1/16 of validationCacheBytesBudget so one large document cannot evict the rest of the cache.
//
// validationCacheBytesBudget caps the TOTAL bytes pinned by cached inputs.
// The cache holds each entry's exact input string as its collision defense,
// which pins that memory for the entry's lifetime: with count-only eviction (securityCacheHighWatermark),
// 8,000 distinct 1MB documents would pin ~8GB per Processor inside the security layer itself —
// a memory amplification the layer exists to prevent. The byte budget bounds that total regardless of input sizes;
// eviction frees oldest entries until it is respected.
//
// The per-entry cap is large enough that mid-sized documents (hundreds of KB to a few MB) reuse validation results;
// re-running the full security scan on EVERY operation otherwise dominates CPU for repeated Get/Set on such inputs.
const (
	validationCacheMaxInputSize = 2 * 1024 * 1024
	validationCacheBytesBudget  = 32 * 1024 * 1024
)

// validationCache caches successful validation results, keyed by document length + identity hash,
// with exact-input collision defense, a pinned-bytes budget, and oldest-first (FIFO-flavored) eviction —
// lookups do not refresh insertOrder, so eviction orders by insertion, not use.
//
// NIL SAFETY: every method is safe on a nil *validationCache — lookup reports a miss and store/disable are no-ops.
// A validator that never caches (or a fresh one before its first qualifying store) therefore allocates nothing,
// and validator-level disabling collapses into the nil state: disabled == nil, or disabled == disable() having been called.
type validationCache struct {
	mu sync.RWMutex
	// entries is created lazily on the first input that qualifies for caching nil means "not yet created" (distinct from disabled,
	// below).
	entries map[validationKey]*validationCacheEntry
	// evictBuf is the reusable candidate buffer for evictLRU. Only read/written while holding mu.
	evictBuf []evictEntry
	// cachedBytes is the sum of len(entry.input) across entries — the caller-string memory pinned by the collision-defense inputs.
	// Guarded by mu (like the map) and bounded by validationCacheBytesBudget via evictLRU.
	cachedBytes int
	// insertCounter is the source of the entries' monotonic insertion sequence.
	// Guarded by mu (only store bumps it), so a plain counter needs no atomics.
	insertCounter uint64
	// disabled permanently stops the cache: set by disable() (validator Close).
	// Distinguished from a merely not-yet-created (nil) map so lazy creation cannot resurrect caching after Close().
	//
	// CONCURRENCY: atomic so validateJSONInput's lock-free fast-path read (security.go) cannot race disable()'s write —
	// ungoverned operations (Unmarshal/Indent fast paths) may still be inside a validator that an evicted-cached-processor Close or ShutdownGlobalProcessor is tearing down.
	disabled atomic.Bool
}

// disable permanently stops the cache and releases its memory. Nil-cache safe.
func (vc *validationCache) disable() {
	if vc == nil {
		return
	}
	vc.mu.Lock()
	defer vc.mu.Unlock()
	vc.disabled.Store(true)
	vc.entries = nil
	vc.cachedBytes = 0
}

// lookup reports whether jsonStr was previously validated successfully under cacheKey.
// The key is computed (or shared from Get's prehash) by the caller. lookup never refreshes
// recency: eviction order is insertion-based (see the type doc), not LRU — there are no
// access-time updates for it to maintain. Nil-cache safe (reports a miss).
func (vc *validationCache) lookup(jsonStr string, cacheKey validationKey) bool {
	if vc == nil {
		return false
	}
	// Use read lock for fast lookup
	vc.mu.RLock()
	// SAFETY: nil entries (not yet created, or after disable)
	if vc.entries == nil {
		vc.mu.RUnlock()
		return false
	}
	entry, cached := vc.entries[cacheKey]
	// Do NOT update entry.insertOrder here with read lock
	// The access time is refreshed only on re-validation — NEVER on lookup and NEVER during
	// eviction (eviction only reads it), so ordering is insertion-based, not LRU.
	vc.mu.RUnlock()

	if !cached {
		return false
	}
	// SECURITY: the cache key is a non-cryptographic hash pair and is therefore
	// collision-constructible. A hash collision must NOT be trusted as "already
	// validated" — compare the exact input before skipping any security checks.
	// (runtime.memequal already short-circuits pointer-identical strings, so the
	// repeated-same-document hot case costs no full scan.)
	if entry.input != jsonStr {
		return false
	}
	// A pattern registered (or removed) after this entry was written changes what a scan must
	// check — treat the entry as stale. The mismatch path costs one atomic load on every hit;
	// the common no-registration case pays nothing beyond it. Compared AFTER the exact-input
	// match. Checking the generation last shrinks the window in which a registration landing
	// mid-hit still returns the pre-registration verdict: any add() that completes
	// before this Load is caught on this very hit instead of the next one.
	return entry.generation == globalPatternGeneration.Load()
}

// lookupBytes is lookup for a []byte document (the Processor.Unmarshal / Decoder.Decode / Indent
// entry points): the exact-input comparison reads the caller's buffer through a temporary
// string VIEW (entry.input != string(data)) — the compiler lowers that comparison to a
// non-allocating memequality, so a validation-cache hit costs zero conversions and zero allocations.
// SECURITY identical to lookup: the (length, h1) key is a non-cryptographic pair and is never
// trusted alone — the exact-input compare runs here too, and h1 MUST equal HashBytesIdentity(data)
// (== HashStringIdentity of the same content, see HashBytesIdentity).
func (vc *validationCache) lookupBytes(data []byte, cacheKey validationKey) bool {
	if vc == nil {
		return false
	}
	vc.mu.RLock()
	if vc.entries == nil {
		vc.mu.RUnlock()
		return false
	}
	entry, cached := vc.entries[cacheKey]
	vc.mu.RUnlock()

	if !cached {
		return false
	}
	// SECURITY: same collision defense as lookup — compare the exact input. The view is
	// read-only and dies with this frame; the stored entry string is never aliased from it.
	if entry.input != string(data) {
		return false
	}
	return entry.generation == globalPatternGeneration.Load()
}

// store marks a JSON string as successfully validated under cacheKey.
// PERFORMANCE: accepts a pre-computed cache key to avoid double hash computation for large JSON.
// Uses age-ordered eviction at 80% capacity to prevent memory spikes;
// stores the exact validated input so lookup can reject hash collisions instead of trusting a non-cryptographic hash key as identity.
// Nil-cache safe (no-op) — transient one-shot validators never allocate.
//
// generation is the pattern-generation snapshot taken BEFORE the scan that produced this verdict.
// Stamping a fresh globalPatternGeneration.Load() here reopens that hole:
// a registration landing between the caller's post-scan check and this write
// (a window that spans this function's lock, CAS, and eviction)
// would stamp the entry with a generation it was never scanned under,
// permanently exempting the input from the new pattern.
func (vc *validationCache) store(cacheKey validationKey, jsonStr string, generation uint64) {
	// MEMORY BOUND: see validationCacheMaxInputSize. Checked before taking the lock — oversized
	// inputs never reach the map.
	if len(jsonStr) > validationCacheMaxInputSize {
		return
	}
	if vc == nil {
		return
	}

	vc.mu.Lock()
	defer vc.mu.Unlock()

	// SAFETY: Skip caching after disable().
	if vc.disabled.Load() {
		return
	}

	// Lazy cache creation: the map is allocated on the first input
	// that qualifies for caching rather than in the constructor, so validators
	// that never cache do not pay for it. nil here means "not yet created".
	if vc.entries == nil {
		vc.entries = make(map[validationKey]*validationCacheEntry, 256)
	}

	// Proactive cleanup at 80% capacity. Also evict when this insert would push pinned bytes past
	// the budget — the entry-count bound alone cannot cap memory when inputs
	// are large (see validationCacheBytesBudget).
	const cacheHighWatermark = securityCacheHighWatermark
	if len(vc.entries) >= cacheHighWatermark || vc.cachedBytes+len(jsonStr) > validationCacheBytesBudget {
		vc.evictLRU(len(jsonStr))
	}

	// A replacement (hash collision storing a different input, or re-caching
	// after an entry-level invalidation) releases the old entry's bytes
	// before the new one is counted, so cachedBytes cannot drift upward.
	if old, ok := vc.entries[cacheKey]; ok {
		vc.cachedBytes -= len(old.input)
	}
	vc.cachedBytes += len(jsonStr)
	vc.insertCounter++
	vc.entries[cacheKey] = &validationCacheEntry{
		insertOrder: vc.insertCounter,
		input:       jsonStr,
		generation:  generation,
	}
}

// evictLRU evicts the oldest entries (by insertion order) to enforce the cache limits.
//
// One age-ordered pass serves both triggers:
//   - entry count at securityCacheHighWatermark:
//     remove the oldest 25% (batch removal reduces re-trigger thrashing — evicting one entry at a time would re-qualify on nearly every insert);
//   - pinned bytes above validationCacheBytesBudget: keep removing the oldest until the budget is respected (stopping earlier would re-qualify on the next insert).
//
// The caller (store) must hold mu, so the reused vc.evictBuf is race-free.
// PERFORMANCE: buffer reuse avoids a fresh ~128KB collect allocation on every qualifying insert past the 8000-entry high watermark.
//
// incomingBytes is the size of the entry store is about to insert.
// Phase 2 stops only once pinned bytes plus this incoming size respect validationCacheBytesBudget,
// so an insert that triggered eviction by size cannot land above the budget.
func (vc *validationCache) evictLRU(incomingBytes int) {
	n := len(vc.entries)
	if n == 0 {
		return
	}

	if cap(vc.evictBuf) < n {
		vc.evictBuf = make([]evictEntry, 0, n+n/4)
	}
	entries := vc.evictBuf[:0]
	for k, v := range vc.entries {
		entries = append(entries, evictEntry{key: k, insertOrder: v.insertOrder})
	}

	// Sort by insertion order (oldest first) — a total order: the monotonic
	// insertCounter stamps are unique, so no tie-breaking is needed.
	slices.SortFunc(entries, func(a, b evictEntry) int {
		return cmp.Compare(a.insertOrder, b.insertOrder)
	})

	// Remove oldest 25% instead of 50% to reduce cache thrashing
	toRemove := max(len(entries)/4, 1)

	// Phase 1 removes the batch above unconditionally; phase 2 keeps removing the oldest
	// while pinned bytes (plus the incoming insert) still exceed the budget.
	for i := 0; i < len(entries); i++ {
		if i >= toRemove && vc.cachedBytes+incomingBytes <= validationCacheBytesBudget {
			break
		}
		if v, ok := vc.entries[entries[i].key]; ok {
			vc.cachedBytes -= len(v.input)
			delete(vc.entries, entries[i].key)
		}
	}
	vc.evictBuf = entries[:0]
}

// validationCacheKeyFor computes the validation-cache key for a JSON string.
// PERFORMANCE: uses the process-local identity hash (runtime memhash, hardware accelerated — see internal.HashStringIdentity) instead of a cryptographic hash.
// The cache is internal-only (not exposed to callers), so a 64-bit non-cryptographic collision resistance is sufficient.
//
// SECURITY: h1 is the same hash value Processor cache keys use (internal.HashStringIdentity, see hashStringToUint64).
// A single hash is enough here because a cache hit is NEVER trusted on the key alone —
// validationCache.lookup compares the exact stored input before skipping any security check,
// so a collision merely causes one redundant revalidation, never a false "already validated".
func validationCacheKeyFor(jsonStr string) validationKey {
	return validationKey{
		length: len(jsonStr),
		h1:     internal.HashStringIdentity(jsonStr),
	}
}
