package json

import (
	"cmp"
	"slices"
	"sync"
	"time"

	"github.com/cybergodev/json/internal"
)

// ============================================================================
// VALIDATION CACHE
// AD-002 (M10): the validation-result cache extracted from securityValidator
// (security.go) — a self-contained concern with its own mutex, byte budget,
// LRU eviction, and lifecycle. The validator composes it; Close() no longer
// conflates "release cache" with validator shutdown.
// ============================================================================

// validationCacheEntry holds a cache entry with access time for eviction.
// SECURITY FIX: Track access time for better cache management
// Entry existence IS the success marker: store() runs only after a fully
// successful validation (rejections are never cached), so no `validated` flag
// is needed — R6 removed the vestigial always-true field.
type validationCacheEntry struct {
	lastAccess int64  // Unix timestamp for LRU eviction
	input      string // exact validated input; compared on hit to defeat hash collisions
	// generation snapshots globalPatternGeneration at validation time. The
	// global pattern registry is scanned live, but a validation-cache HIT
	// skips scanning entirely — so a pattern registered AFTER a document was
	// cached would never see it (AD-002 M3). A generation mismatch converts
	// the hit into a miss; the document is rescanned and re-cached.
	generation uint64
}

// validationKey is the map key for the validation cache. It is a fixed-size,
// comparable value (length + one FNV-1a hash), so constructing it allocates
// nothing — unlike the previous "len:h1:h2" string key, which allocated ~50
// bytes on every operation.
type validationKey struct {
	length int
	h1     uint64
}

// evictEntry is one validation-cache eviction candidate: the map key plus the
// entry's lastAccess stamp, collected for age-order selection.
type evictEntry struct {
	key        validationKey
	lastAccess int64
}

// validationCacheMaxInputSize caps the size of a SINGLE input retained in the
// validation cache. Inputs above it are not cached; the cost is revalidation
// on every use. Deliberately 1/16 of validationCacheBytesBudget so one large
// document cannot evict the rest of the cache.
//
// validationCacheBytesBudget caps the TOTAL bytes pinned by cached inputs.
// The cache holds each entry's exact input string as its collision defense,
// which pins that memory for the entry's lifetime: with count-only eviction
// (securityCacheHighWatermark), 8,000 distinct 1MB documents would pin ~8GB
// per Processor inside the security layer itself — a memory amplification
// the layer exists to prevent (D-002). The byte budget bounds that total
// regardless of input sizes; eviction frees oldest entries until it is
// respected (8,000 entries × 256KB also pinned ~2GB under the old cutoff, so
// the budget is a strictly tighter bound).
//
// P-003: the per-entry cap rose from 256KB so mid-sized documents (hundreds
// of KB to a few MB) reuse validation results. Under the old cutoff they
// re-ran the full security scan on EVERY operation, which dominated CPU for
// repeated Get/Set on such inputs (profiling on 300-690KB documents: ~74% of
// CPU in validation, 5x overall speedup once cached).
const (
	validationCacheMaxInputSize = 2 * 1024 * 1024
	validationCacheBytesBudget  = 32 * 1024 * 1024
)

// validationCache caches successful validation results, keyed by document
// length + FNV-1a hash, with exact-input collision defense, a pinned-bytes
// budget, and oldest-first (FIFO-flavored) eviction — lookups do not refresh
// lastAccess (RACE-FIX), so eviction orders by insertion, not use.
//
// NIL SAFETY: every method is safe on a nil *validationCache — lookup reports
// a miss and store/disable are no-ops. A validator that never caches (or a
// fresh one before its first qualifying store) therefore allocates nothing,
// and the former cacheDisabled flag on the validator collapses into the nil
// state: disabled == nil, or disabled == disable() having been called.
type validationCache struct {
	mu sync.RWMutex
	// entries is created lazily on the first input that qualifies for caching
	// (P-001); nil means "not yet created" (distinct from disabled, below).
	entries map[validationKey]*validationCacheEntry
	// evictBuf is the reusable candidate buffer for evictLRU. Only
	// read/written while holding mu.
	evictBuf []evictEntry
	// cachedBytes is the sum of len(entry.input) across entries — the
	// caller-string memory pinned by the collision-defense inputs. Guarded by
	// mu (like the map) and bounded by validationCacheBytesBudget via evictLRU
	// (P-003).
	cachedBytes int
	// disabled permanently stops the cache: set by disable() (validator Close).
	// Distinguished from a merely not-yet-created (nil) map so lazy creation
	// cannot resurrect caching after Close().
	disabled bool
}

// disable permanently stops the cache and releases its memory. Nil-cache safe.
func (vc *validationCache) disable() {
	if vc == nil {
		return
	}
	vc.mu.Lock()
	defer vc.mu.Unlock()
	vc.disabled = true
	vc.entries = nil
	vc.cachedBytes = 0
}

// lookup reports whether jsonStr was previously validated successfully under
// cacheKey. The key is computed (or shared from Get's prehash, P-001) by the
// caller. RACE-FIX: access time is not updated under the read lock; the eviction
// still works with occasional access-time updates during store.
// Nil-cache safe (reports a miss).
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
	// RACE-FIX: Do NOT update entry.lastAccess here with read lock
	// The access time will be updated when the entry is re-validated or during eviction
	vc.mu.RUnlock()

	if !cached {
		return false
	}
	// SECURITY: the cache key is a non-cryptographic FNV hash pair and is therefore
	// collision-constructible. A hash collision must NOT be trusted as "already
	// validated" — compare the exact input before skipping any security checks.
	if entry.input != jsonStr {
		return false
	}
	// AD-002 M3: a pattern registered (or removed) after this entry was
	// written changes what a scan must check — treat the entry as stale. The
	// mismatch path costs one atomic load on every hit; the common
	// no-registration case pays nothing beyond it.
	// SSP-002: compared AFTER the exact-input match (was before). Checking the
	// generation last shrinks the window in which a registration landing
	// mid-hit still returns the pre-registration verdict: any add() that
	// completes before this Load is caught on this very hit instead of the
	// next one.
	return entry.generation == globalPatternGeneration.Load()
}

// store marks a JSON string as successfully validated under cacheKey.
// PERFORMANCE: accepts a pre-computed cache key to avoid double hash
// computation for large JSON.
// SECURITY FIX: uses age-ordered eviction at 80% capacity to prevent memory
// spikes; stores the exact validated input so lookup can reject hash
// collisions instead of trusting a non-cryptographic FNV key as identity.
// Nil-cache safe (no-op) — transient one-shot validators never allocate.
//
// generation is the pattern-generation snapshot taken BEFORE the scan that
// produced this verdict (S4). Stamping a fresh globalPatternGeneration.Load()
// here reopens the hole S4 closed: a registration landing between the caller's
// post-scan check and this write (a window that spans this function's lock,
// CAS, and eviction) would stamp the entry with a generation it was never
// scanned under, permanently exempting the input from the new pattern.
func (vc *validationCache) store(cacheKey validationKey, jsonStr string, generation uint64) {
	// MEMORY BOUND (D-002): see validationCacheMaxInputSize. Checked before
	// taking the lock — oversized inputs never reach the map.
	if len(jsonStr) > validationCacheMaxInputSize {
		return
	}
	if vc == nil {
		return
	}

	vc.mu.Lock()
	defer vc.mu.Unlock()

	// SAFETY: Skip caching after disable().
	if vc.disabled {
		return
	}

	// Lazy cache creation (P-001): the map is allocated on the first input
	// that qualifies for caching rather than in the constructor, so validators
	// that never cache do not pay for it. nil here means "not yet created".
	if vc.entries == nil {
		vc.entries = make(map[validationKey]*validationCacheEntry, 256)
	}

	// SECURITY FIX: Proactive cleanup at 80% capacity instead of 100%.
	// Also evict when this insert would push pinned bytes past the budget —
	// the entry-count bound alone cannot cap memory when inputs are large
	// (see validationCacheBytesBudget, P-003).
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
	vc.entries[cacheKey] = &validationCacheEntry{
		lastAccess: time.Now().Unix(),
		input:      jsonStr,
		generation: generation,
	}
}

// evictLRU removes oldest entries using LRU strategy.
// SECURITY: Intelligent LRU eviction for validation cache
//
// One age-ordered pass serves both triggers (P-003):
//   - entry count at securityCacheHighWatermark: remove the oldest 25%
//     (batch removal reduces re-trigger thrashing — evicting one entry at a
//     time would re-qualify on nearly every insert);
//   - pinned bytes above validationCacheBytesBudget: keep removing the oldest
//     until the budget is respected (stopping earlier would re-qualify on
//     the next insert).
//
// PERFORMANCE (P-001): reuses vc.evictBuf across evictions. Past the 8000-entry
// high watermark the collect step allocated a ~128KB slice on every qualifying
// insert; the buffer is only touched while mu (held by the caller, store) is
// locked, so reuse is race-free. sort.Slice is replaced by the
// reflection-free slices.SortFunc.
//
// incomingBytes is the size of the entry store() is about to insert. R6: the
// phase-2 stop previously tested only the pre-insert cachedBytes, so an insert
// that triggered eviction by size could still land with pinned bytes above
// validationCacheBytesBudget (bounded overshoot ≤ one max-size input,
// self-correcting on the next insert — but a budget violation regardless).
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
		entries = append(entries, evictEntry{key: k, lastAccess: v.lastAccess})
	}

	// Sort by access time (oldest first)
	slices.SortFunc(entries, func(a, b evictEntry) int {
		return cmp.Compare(a.lastAccess, b.lastAccess)
	})

	// Remove oldest 25% instead of 50% to reduce cache thrashing
	toRemove := max(len(entries)/4, 1)

	// Phase 1 removes the batch above unconditionally; phase 2 keeps removing
	// the oldest while pinned bytes (plus the incoming insert) still exceed
	// the budget.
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
// PERFORMANCE: uses the process-local identity hash (runtime memhash, hardware
// accelerated — see internal.HashStringIdentity) instead of a cryptographic
// hash; the earlier FNV-1a choice had the same rationale. The cache is
// internal-only (not exposed to callers), so a 64-bit non-cryptographic
// collision resistance is sufficient.
//
// SECURITY: h1 is the same hash value Processor cache keys use
// (internal.HashStringIdentity, see hashStringToUint64). A single hash is enough
// here because a cache hit is NEVER trusted on the key alone —
// validationCache.lookup compares the exact stored input before skipping
// any security check, so a collision merely causes one redundant revalidation,
// never a false "already validated". The former second independent hash
// (HashBytesFNV1aOffset) only reduced the frequency of that harmless event,
// at the cost of a second full scan of every input on every operation
// (~4% of Get CPU on large inputs; see P-001 pprof).
func validationCacheKeyFor(jsonStr string) validationKey {
	return validationKey{
		length: len(jsonStr),
		h1:     internal.HashStringIdentity(jsonStr),
	}
}
