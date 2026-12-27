package internal

import (
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// cacheConfigValues holds the cache configuration values extracted from Config,
// so the public Config type need not carry exported accessor methods.
type cacheConfigValues struct {
	enableCache bool
	cacheTTL    time.Duration
}

// Cache memory limits - configurable based on system resources
const (
	// DefaultMaxCacheMemory is the default maximum memory for cache (256MB).
	// This is more conservative than 2GB to work well on all systems including containers.
	DefaultMaxCacheMemory = 256 * 1024 * 1024
	// CacheHighWatermarkPercent is the percentage of max memory at which proactive eviction begins.
	CacheHighWatermarkPercent = 80

	// Memory bounds for cache size estimation
	minCacheMemoryBytes   = 64 * 1024 * 1024   // 64MB minimum
	maxCacheMemoryBytes   = 1024 * 1024 * 1024 // 1GB maximum
	cacheSizeMultiplier   = 4                  // Multiplier for overhead estimation
	maxConcurrentCleanups = 4                  // Maximum concurrent cleanup goroutines
)

// Global cleanup semaphore to limit concurrent cleanup goroutines
var (
	cleanupSem     chan struct{}
	cleanupSemOnce sync.Once
)

// getCleanupSem returns the cleanup semaphore (limited concurrent cleanups)
func getCleanupSem() chan struct{} {
	cleanupSemOnce.Do(func() {
		cleanupSem = make(chan struct{}, maxConcurrentCleanups)
	})
	return cleanupSem
}

// calculateMaxCacheMemory returns the maximum cache memory based on configuration If config provides MaxCacheSize,
// we estimate a reasonable memory limit
func calculateMaxCacheMemory(maxCacheSize int) int64 {
	// Base the memory limit on the cache size configuration
	// Assume each cache entry averages 1KB, so max entries * 1KB * multiplier for overhead
	estimated := int64(maxCacheSize) * 1024 * cacheSizeMultiplier
	// Clamp to reasonable bounds
	estimated = max(estimated, minCacheMemoryBytes)
	estimated = min(estimated, maxCacheMemoryBytes)
	return estimated
}

// CacheManager handles all caching operations with performance and memory management
type CacheManager struct {
	shards      []*cacheShard
	cacheConfig cacheConfigValues
	// hitCount/missCount/memoryUsage/evictions/entryCount are 64-bit-atomic-accessed from
	// concurrent Get/Set/evict paths; atomic.Int64 keeps each aligned on 32-bit GOARCH,
	// where a mid-struct bare int64 sits at offset 4 (mod 8) and every unaligned 64-bit atomic op panics at runtime.
	hitCount    atomic.Int64
	missCount   atomic.Int64
	memoryUsage atomic.Int64
	evictions   atomic.Int64
	// entryCount is the total number of live entries across all shards, maintained atomically alongside shard.size.
	// It lets mutation-path invalidation (DeleteByJSONHash, called by Set/Delete) short-circuit when the cache is empty —
	// avoiding a per-shard write-lock scan on every mutation. See EntryCount().
	entryCount atomic.Int64
	shardCount int
	shardMask  uint64
	entryPool  *sync.Pool // Pool for lruEntry structs
	// Memory management
	maxMemory     int64 // Maximum memory for cache
	highWatermark int64 // Memory threshold for proactive eviction (80% of max)
	// Lifecycle management for cleanup goroutines. ctx is an OWNED lifecycle context (created in NewCacheManager,
	// cancelled in Close) used solely to stop this cache's background cleanup workers — not a request context stored in a struct (which would be a leak vector).
	ctx        context.Context
	cancelFunc context.CancelFunc
	wg         sync.WaitGroup
	// lifecycleMu serializes the cleanup-spawn (closed check + wg.Add) against Close's (closed store + wg.Wait):
	// without it, a spawn's wg.Add can race Close's Wait and panic with "WaitGroup misuse".
	lifecycleMu sync.Mutex
	closed      atomic.Bool // prevents wg.Add after Close
}

// CacheKey is the composite key for result-cache entries: which operation produced the entry,
// on which source document (FNV-1a of the raw JSON), at which path, under which configuration.
// OptHash 0 denotes the default configuration.
//
// PERFORMANCE: the comparable struct key is built without allocation and shards off JSONHash;
// no key string is composed on the cache path.
type CacheKey struct {
	// Op is the operation tag that produced the entry (e.g. "get", "parse").
	Op string
	// JSONHash is the document-identity hash of the raw source document (seeded maphash via internal.HashStringIdentity —
	// collision-unfriendly, process-random seed; FNV-1a is used only for shard routing internally).
	JSONHash uint64
	// Path is the path the entry was computed for ("" for whole-document results).
	Path string
	// OptHash is the hash of the options configuration; 0 denotes the default configuration.
	OptHash uint64
}

// cacheShard represents a single cache shard with LRU eviction
type cacheShard struct {
	items map[CacheKey]*lruEntry
	// byJSONHash is a secondary index over this shard's entries keyed by CacheKey.JSONHash,
	// so mutation-path invalidation (DeleteByJSONHash,
	// called on EVERY Set/Delete) is O(matching entries) instead of a full items range under the write lock (profiled at ~9% CPU on a populated-cache mutation workload).
	// INVARIANT: every entry in items appears exactly once in byJSONHash[e.key.JSONHash]; bucket slices hold only live entries;
	// indexRemove/indexRemoveHash must run BEFORE entry.reset() (reset clears e.key). Lazily allocated on first insert;
	// Clear nils it. Sharding mixes JSONHash with OptHash/op, so one document's entries spread across ALL shards —
	// a routing shortcut is not possible.
	byJSONHash map[uint64][]*lruEntry
	// lruHead/lruTail are the ends of the shard's intrusive LRU list (most-recently-used at head, eviction candidates at tail).
	// The intrusive links avoid per-insert element allocations.
	lruHead, lruTail *lruEntry
	mu               sync.RWMutex
	size             int64
	maxSize          int
	// lastCleanup is 64-bit-atomic-accessed (Load/CAS from concurrent Set paths), so it is an atomic.Int64:
	// a bare int64 after the pointer/mutex fields lands at offset 4 (mod 8) on 32-bit GOARCH, where every unaligned 64-bit atomic op panics at runtime.
	lastCleanup atomic.Int64
	// PERFORMANCE: Counter for probabilistic frequency decay Instead of decaying on every eviction,
	// we decay every N evictions
	evictionsSinceDecay int64
}

// lruEntry represents an entry in the LRU cache
type lruEntry struct {
	key   CacheKey
	value any
	// prev/next are the intrusive LRU links;
	// both must be nil whenever the entry is not linked into a shard list (in particular when pooled).
	prev, next *lruEntry
	timestamp  int64
	size       int32
	// hits advances ATOMICALLY on every access (Get under RLock; Set/evict under the write lock — lock modes are mutually exclusive,
	// so the atomic Add never overlaps a plain write). freq is write-lock-only. Any NEW access outside the write lock must stay within the atomic API or it is a data race.
	// atomic.Int64 (not a bare int64) keeps the 64-bit ops aligned on 32-bit GOARCH,
	// where a mid-struct int64 sits at offset 4 (mod 8) and every unaligned 64-bit atomic op panics at runtime.
	hits atomic.Int64
	freq uint8 // Access frequency counter (0-255) for LFU-style eviction
}

// linkFront inserts e at the head of the shard's LRU list.
func (s *cacheShard) linkFront(e *lruEntry) {
	e.prev = nil
	e.next = s.lruHead
	if s.lruHead != nil {
		s.lruHead.prev = e
	}
	s.lruHead = e
	if s.lruTail == nil {
		s.lruTail = e
	}
}

// unlink removes e from the shard's LRU list.
func (s *cacheShard) unlink(e *lruEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		s.lruHead = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		s.lruTail = e.prev
	}
	e.prev, e.next = nil, nil
}

// moveToFront relinks an already-linked entry at the head of the LRU list.
func (s *cacheShard) moveToFront(e *lruEntry) {
	if s.lruHead == e {
		return
	}
	s.unlink(e)
	s.linkFront(e)
}

// resetEntry resets all fields of an lruEntry for pool reuse This centralizes the reset logic to avoid missing fields
func (e *lruEntry) reset() {
	e.key = CacheKey{}
	e.value = nil
	e.prev, e.next = nil, nil
	e.timestamp = 0
	e.size = 0
	e.hits.Store(0)
	e.freq = 0
}

// indexAdd records e under its JSONHash in the shard's secondary index. Caller holds the shard write lock.
func (s *cacheShard) indexAdd(e *lruEntry) {
	if s.byJSONHash == nil {
		s.byJSONHash = make(map[uint64][]*lruEntry)
	}
	h := e.key.JSONHash
	s.byJSONHash[h] = append(s.byJSONHash[h], e)
}

// indexRemove drops e from the secondary index (linear scan + swap-remove; a bucket only ever holds entries of one document, so it stays short).
// Must run while e.key is still set — i.e. before entry.reset(). Caller holds the shard write lock.
func (s *cacheShard) indexRemove(e *lruEntry) {
	h := e.key.JSONHash
	bucket := s.byJSONHash[h]
	for i, cand := range bucket {
		if cand == e {
			last := len(bucket) - 1
			bucket[i] = bucket[last]
			bucket[last] = nil
			bucket = bucket[:last]
			break
		}
	}
	if len(bucket) == 0 {
		delete(s.byJSONHash, h)
	} else {
		s.byJSONHash[h] = bucket
	}
}

// indexRemoveHash detaches and returns every live entry indexed under h, deleting the map key.
// The returned entries are still linked in items/LRU — the caller removes them from those structures and returns them to the pool.
// Caller holds the shard write lock.
func (s *cacheShard) indexRemoveHash(h uint64) []*lruEntry {
	entries := s.byJSONHash[h]
	if entries == nil {
		return nil
	}
	delete(s.byJSONHash, h)
	return entries
}

// hasJSONHashEntries reports whether the shard holds at least one live entry for h.
// Caller must hold NO shard lock (recursive RLock behind a held write lock deadlocks).
// A true answer is a snapshot: entries inserted after the probe are outside it (survivor semantics — see DeleteByJSONHash's race-window note).
func (s *cacheShard) hasJSONHashEntries(h uint64) bool {
	s.mu.RLock()
	bucket := s.byJSONHash[h]
	n := len(bucket)
	s.mu.RUnlock()
	return n > 0
}

// defaultCacheEntrySize is the entry capacity an ENABLED cache resolves an unset (<= 0)
// maxCacheSize to. Mirrors the root package's defaultCacheSize (128) — internal cannot import
// the root, so the two constants must be kept in step. Without the resolution,
// calculateOptimalShardCount(0) builds a 4-shard × 1-entry cache: the hit ratio collapses
// to ~0 while LRU churn, evict sweeps, and TTL cleanup all still run — the opposite of the
// Config contract ("a zero MaxCacheSize with EnableCache on keeps a minimal default-sized cache").
const defaultCacheEntrySize = 128

// NewCacheManager creates a new cache manager with sharding. enableCache controls whether caching is active.
// maxCacheSize sets the maximum number of cache entries (<= 0 resolves to defaultCacheEntrySize).
// cacheTTL sets the time-to-live for cache entries.
func NewCacheManager(enableCache bool, maxCacheSize int, cacheTTL time.Duration) *CacheManager {
	// Create entry pool for reuse
	entryPool := &sync.Pool{
		New: func() any {
			return &lruEntry{}
		},
	}

	// Create context for lifecycle management
	ctx, cancel := context.WithCancel(context.Background())

	if !enableCache {
		// Return disabled cache manager
		return &CacheManager{
			shards:        []*cacheShard{newCacheShard(1)},
			cacheConfig:   cacheConfigValues{enableCache: false, cacheTTL: cacheTTL},
			shardCount:    1,
			shardMask:     0,
			entryPool:     entryPool,
			ctx:           ctx,
			cancelFunc:    cancel,
			maxMemory:     DefaultMaxCacheMemory,
			highWatermark: int64(DefaultMaxCacheMemory * CacheHighWatermarkPercent / 100),
		}
	}

	// Resolve an unset size before sharding: 0 (or negative) on an enabled cache means the
	// minimal default-sized cache, not a degenerate 4-entry one (see defaultCacheEntrySize).
	if maxCacheSize <= 0 {
		maxCacheSize = defaultCacheEntrySize
	}

	shardCount := calculateOptimalShardCount(maxCacheSize)
	// Ensure shard count is power of 2 for efficient masking
	shardCount = nextPowerOf2(shardCount)
	shards := make([]*cacheShard, shardCount)
	shardSize := maxCacheSize / shardCount
	shardSize = max(shardSize, 1)

	for i := range shards {
		shards[i] = newCacheShard(shardSize)
	}

	// Calculate memory limits based on configuration
	maxMem := calculateMaxCacheMemory(maxCacheSize)
	highWater := int64(maxMem * int64(CacheHighWatermarkPercent) / 100)

	return &CacheManager{
		shards:        shards,
		cacheConfig:   cacheConfigValues{enableCache: true, cacheTTL: cacheTTL},
		shardCount:    shardCount,
		shardMask:     uint64(shardCount - 1),
		entryPool:     entryPool,
		ctx:           ctx,
		cancelFunc:    cancel,
		maxMemory:     maxMem,
		highWatermark: highWater,
	}
}

// Close gracefully shuts down the cache manager, waiting for cleanup goroutines to complete
func (cm *CacheManager) Close() {
	// Set closed flag under lifecycleMu so no spawn can be between its own
	// closed check and wg.Add when Wait starts.
	cm.lifecycleMu.Lock()
	cm.closed.Store(true)
	cm.lifecycleMu.Unlock()
	if cm.cancelFunc != nil {
		cm.cancelFunc()
	}
	// Wait for all cleanup goroutines to finish
	cm.wg.Wait()
}

// newCacheShard creates a new cache shard
func newCacheShard(maxSize int) *cacheShard {
	return &cacheShard{
		items:   make(map[CacheKey]*lruEntry, maxSize),
		maxSize: maxSize,
	}
}

// calculateOptimalShardCount determines optimal shard count based on cache size and CPU count PERFORMANCE: CPU-aware sharding reduces lock contention on multi-core systems
func calculateOptimalShardCount(maxSize int) int {
	cpuCount := runtime.GOMAXPROCS(0)
	if maxSize > 10000 {
		// Large cache: scale with CPU count, minimum 32 shards
		return max(cpuCount*4, 32)
	} else if maxSize > 1000 {
		// Medium cache: scale with CPU count, minimum 16 shards
		return max(cpuCount*2, 16)
	} else if maxSize > 100 {
		// Small cache: scale with CPU count, minimum 8 shards
		return max(cpuCount, 8)
	}
	// Very small cache: minimum 4 shards
	return 4
}

// nextPowerOf2 returns the next power of 2 greater than or equal to n
func nextPowerOf2(n int) int {
	if n <= 1 {
		return 1
	}
	// Check if already power of 2
	if n&(n-1) == 0 {
		return n
	}
	// Find next power of 2
	power := 1
	for power < n {
		power <<= 1
	}
	return power
}

// Get retrieves a value from cache with O(1) complexity. PERFORMANCE: Optimized to minimize lock contention
// - Uses RLock for the common fast path
// - Only upgrades to Lock when TTL expiration needs cleanup
// - LRU position update is deferred to reduce write lock frequency
// - Re-validates the entry after the lock upgrade, closing the check-then-act window
func (cm *CacheManager) Get(key CacheKey) (any, bool) {
	if !cm.cacheConfig.enableCache {
		cm.missCount.Add(1)
		return nil, false
	}

	shard := cm.getShard(key)

	// Fast path: read lock only
	shard.mu.RLock()
	entry, exists := shard.items[key]
	if !exists {
		shard.mu.RUnlock()
		cm.missCount.Add(1)
		return nil, false
	}

	// PERFORMANCE: defer time.Now() and the TTL computation until we know the entry exists.
	// On a cache miss (above) the timestamp is never used, so this avoids a time.Now() call
	// (~50-100ns on Windows) per miss. The check already holds the shared RLock, and readers do
	// not block one another, so computing the timestamp here does not reduce read concurrency.
	now := time.Now().UnixNano()
	ttlNanos := int64(0)
	if cm.cacheConfig.cacheTTL > 0 {
		ttlNanos = int64(cm.cacheConfig.cacheTTL.Nanoseconds())
	}

	// Check TTL while holding read lock
	if ttlNanos > 0 && now-entry.timestamp > ttlNanos {
		shard.mu.RUnlock()
		// Entry is expired, need write lock to delete
		shard.mu.Lock()
		// Double-check after acquiring the write lock (the entry may have been updated). The TTL
		// re-check still uses the pre-lock `now` — a slightly stale clock read only makes
		// the verdict conservative, never unsafe.
		entry, exists = shard.items[key]
		if exists {
			// Re-check TTL after acquiring the write lock
			// Another goroutine might have updated this entry
			if now-entry.timestamp > ttlNanos {
				// Still expired - delete it
				cm.removeEntryLocked(shard, entry, true)
				cm.missCount.Add(1)

				shard.mu.Unlock()
				return nil, false
			}
			// The entry was updated by another goroutine and is now valid:
			// return the updated value instead of a miss
			value := entry.value
			entry.hits.Add(1) // Update hit count, return value not needed here
			if entry.freq < 255 {
				entry.freq++
			}
			shard.moveToFront(entry)
			shard.mu.Unlock()

			cm.hitCount.Add(1)
			return value, true
		}
		// Entry was deleted by another goroutine
		shard.mu.Unlock()
		cm.missCount.Add(1)
		return nil, false
	}

	// Entry exists and is valid, copy value before releasing lock
	value := entry.value
	// PERFORMANCE: hit count advances atomically — no WRITE lock; the read lock
	// held above is the only synchronization on this path.
	hits := entry.hits.Add(1)
	shard.mu.RUnlock()

	// PERFORMANCE: Adaptive LRU update intervals based on hit count.
	//
	// Profiling showed the periodic moveToFront write lock was the dominant source of reader
	// stalls under concurrent hot-key access: every RWMutex writer arrival forces
	// in-flight/blocked readers through the kernel semaphore (runtime.lock2/stdlib2 on Windows),
	// which accounted for ~37% of CPU on BenchmarkConcurrent_Get. Raising the interval means
	// a writer arrives far less often, so readers stay on the cheap atomic RLock fast path.
	//
	// This is safe for eviction quality: entry.hits advances atomically
	// (lock-free) on every access, so evictLRU still sees an accurate
	// per-entry frequency even when the list position lags behind. The list
	// position only refines the LFU tie-break among entries with similar hit
	// counts, so a stale position never evicts a genuinely hot entry.
	updateInterval := int64(64)
	switch {
	case hits > 4096:
		updateInterval = 2048
	case hits > 1024:
		updateInterval = 512
	case hits > 256:
		updateInterval = 128
	}

	// Only move to front periodically to reduce write lock frequency
	if hits%updateInterval == 1 {
		shard.mu.Lock()
		// Verify entry still exists (could have been deleted between unlock and lock)
		if entry, exists := shard.items[key]; exists {
			// Increment frequency for LFU-style eviction (cap at 255)
			if entry.freq < 255 {
				entry.freq++
			}
			shard.moveToFront(entry)
		}
		shard.mu.Unlock()
	}

	cm.hitCount.Add(1)
	return value, true
}

// Set stores a value in the cache
func (cm *CacheManager) Set(key CacheKey, value any) {
	cm.SetWithFloor(key, value, 0)
}

// SetWithFloor stores a value with a minimum accounted size (floorBytes, negative treated as 0).
// estimateSize is a bounded walk —
// subtrees beyond its node budget are charged only a flat per-entry overhead,
// so a value whose bulk sits past the budget can be under-accounted by orders of magnitude.
// Callers that know a hard lower bound (the parse cache knows the source document's byte length,
// and a decoded tree costs at least roughly the JSON bytes)
// pass it here so the admission gate's ceiling reflects the value's true scale.
func (cm *CacheManager) SetWithFloor(key CacheKey, value any, floorBytes int) {
	if !cm.cacheConfig.enableCache {
		return
	}

	floorBytes = max(floorBytes, 0)
	// entry.size is int32 — clamp so an extreme floor cannot wrap negative.
	floorBytes = min(floorBytes, math.MaxInt32)

	shard := cm.getShard(key)
	now := time.Now().UnixNano()
	entrySize := max(cm.estimateSize(value), floorBytes)
	entrySize64 := int64(entrySize)

	shard.mu.Lock()
	if cm.admitLocked(shard, key, value, now, entrySize, entrySize64) {
		shard.mu.Unlock()
		return
	}
	// STARVATION FALLBACK (2026-12-25 retro): admitLocked's reclamation is receiving-shard
	// local — the count-LRU and watermark loops only free the receiving shard's entries, so
	// a write landing on an empty shard could be refused FOREVER while older entries stay
	// resident on holding shards (an LRU inversion: holding shards evict+admit and stay
	// holding; empty shards never admit — probe: 50/60 distinct large documents refused on
	// a saturated cache). Release our lock, drop a few globally-oldest entries across ALL
	// shards (ONE shard lock at a time — never nested, so two concurrent fallbacks cannot
	// form a hold-and-wait cycle), then re-attempt the store from fresh state. A second
	// refusal stays final: reclaiming more on every write to a saturated cache would thrash
	// the whole cache for one admission.
	shard.mu.Unlock()
	cm.reclaimGlobalOldest(maxGlobalReclaimVictims)
	shard.mu.Lock()
	cm.admitLocked(shard, key, value, now, entrySize, entrySize64)
	shard.mu.Unlock()
}

// maxGlobalReclaimVictims bounds the starvation fallback's global evictions per refused write —
// the same bounded-tries shape the watermark loop uses for shard-local eviction.
const maxGlobalReclaimVictims = 3

// reclaimGlobalOldest drops up to maxVictims entries from the globally least-recently-used tails across all shards.
// Each victim takes ONE shard lock at a time (scan the tails, then evict the chosen shard's tail) —
// never nested — so concurrent callers cannot deadlock. Called from the SetWithFloor starvation fallback with NO shard lock held.
func (cm *CacheManager) reclaimGlobalOldest(maxVictims int) {
	for range maxVictims {
		var target *cacheShard
		var oldestTS int64
		for _, s := range cm.shards {
			// Read-only tail probe: RLock (every lruTail/timestamp write holds the shard
			// write lock) keeps concurrent readers running — a write lock here would
			// interrupt readers cache-wide for a scan the eviction phase re-checks anyway.
			s.mu.RLock()
			if s.lruTail != nil {
				ts := s.lruTail.timestamp
				if target == nil || ts < oldestTS {
					target = s
					oldestTS = ts
				}
			}
			s.mu.RUnlock()
		}
		if target == nil {
			return
		}
		target.mu.Lock()
		// The tail may have moved since the scan; whatever is the tail NOW is this shard's
		// least-recently-used entry — evict it through the shared helper (which debits
		// memoryUsage/entryCount exactly).
		if target.lruTail != nil {
			cm.evictLRU(target)
		}
		target.mu.Unlock()
	}
}

// admitLocked performs the eviction + reservation + store tail of SetWithFloor under shard.mu (held by the caller).
// Returns true when the entry is stored (insert or in-place update), false when the admission gate refused it.
func (cm *CacheManager) admitLocked(shard *cacheShard, key CacheKey, value any, now int64, entrySize int, entrySize64 int64) bool {
	// Probe the key ONCE — an in-place update does not grow shard.size, so evicting before the
	// probe would drop one live entry (possibly the update target itself) on every update of a
	// full shard.
	oldEntry, existed := shard.items[key]

	// Evict if needed — only NEW keys grow the entry count.
	if !existed && int(shard.size) >= shard.maxSize {
		cm.evictLRU(shard)
	}

	// SECURITY (admission gate): the entry-count LRU bound caps COUNT, not BYTES — without a
	// byte gate, MaxCacheSize entries of near-MaxJSONSize values could accumulate
	// ~MaxCacheSize × MaxJSONSize of resident memory (multi-GB at defaults), because the
	// watermark eviction below only frees the RECEIVING shard's entries. The gate charges the
	// write by the GROWTH it actually needs (`need`: full size for an insert, the delta over
	// the replaced entry's still-held charge for an update) and rolls the reservation back
	// when the ceiling would be exceeded: skipping a cache write is always safe (the next Get
	// simply recomputes), matching the validation cache's "larger inputs revalidate" policy.
	// The exact self-rollback keeps interleaved reservations from corrupting accounting;
	// residual overshoot is bounded by concurrently in-flight reservations, not by entry count.
	// Same-size and shrinking updates need NO headroom — they skip both the watermark eviction
	// (which could evict the very entry being updated) and the ceiling check.
	need := entrySize64
	if existed {
		need = entrySize64 - int64(oldEntry.size)
	}

	if need > 0 {
		// SECURITY: proactive eviction approaching the memory limit (highWatermark is 80% of
		// max) — make headroom for `need`, not for the whole entry size on updates.
		currentMemory := cm.memoryUsage.Load()
		if currentMemory+need > cm.highWatermark {
			for i := 0; i < 3 && cm.memoryUsage.Load()+need > cm.highWatermark; i++ {
				cm.evictLRU(shard)
			}
		}
		// The watermark loop may have evicted the update target — re-resolve before charging,
		// so an in-place update can never land on a pooled (removed) entry.
		if existed {
			if e, still := shard.items[key]; still {
				oldEntry = e // same size (we hold the shard lock), so `need` is unchanged
			} else {
				existed = false
				need = entrySize64
			}
		}

		if reserved := cm.memoryUsage.Add(need); reserved > cm.maxMemory {
			cm.memoryUsage.Add(-need) // exact rollback of this reservation
			// Drop the replaced entry only when the new value can never fit the ceiling even
			// alone — otherwise the existing (still-paid-for, same-content) entry stays valid.
			if existed && entrySize64 > cm.maxMemory {
				cm.removeEntryLocked(shard, oldEntry, true)
			}
			return false
		}
	} else if need < 0 {
		// Shrinking update: release the difference immediately (no ceiling concern).
		cm.memoryUsage.Add(need)
		cm.clampMemoryUsage()
	}
	// need == 0: the charge is already exactly right; nothing above could have moved the entry.

	// Store entry: update in place to avoid pool churn.
	if existed {
		// Accounting is already applied via the need-based charge above — no dec/add here.
		// Invariant: an in-place update does NOT touch byJSONHash —
		// the key (and therefore the JSONHash bucket membership) is unchanged.
		oldEntry.value = value
		oldEntry.timestamp = now
		oldEntry.size = int32(entrySize)
		oldEntry.hits.Store(1)
		oldEntry.freq = 0 // Reset frequency for new entry
		shard.moveToFront(oldEntry)
	} else {
		// Only allocate new entry for new keys. memoryUsage is NOT added here —
		// the admission gate's reservation above already charged this entry.
		entry := cm.entryPool.Get().(*lruEntry)
		entry.key = key
		entry.value = value
		entry.timestamp = now
		entry.size = int32(entrySize)
		entry.hits.Store(1)
		entry.freq = 0

		shard.linkFront(entry)
		shard.items[key] = entry
		shard.indexAdd(entry)
		shard.size++
		cm.entryCount.Add(1)
	}

	// Periodic cleanup - trigger if enough time has passed
	// Only spawn cleanup goroutine if TTL is enabled and cleanup interval has passed
	if cm.cacheConfig.cacheTTL > 0 {
		lastCleanup := shard.lastCleanup.Load()
		cleanupInterval := 30 * time.Second.Nanoseconds()
		if now-lastCleanup > cleanupInterval {
			// Claim the semaphore BEFORE advancing lastCleanup: when the slot pool is
			// exhausted the timestamp stays untouched, so the next Set retries the sweep
			// instead of the CAS having already postponed it a full interval. The CAS is
			// never rolled back (rollback would reopen the ABA window); a loser releases
			// its slot — the winner spawns.
			sem := getCleanupSem()
			select {
			case sem <- struct{}{}:
				if shard.lastCleanup.CompareAndSwap(lastCleanup, now) {
					// Claim the slot under lifecycleMu: if Close() has begun, it cannot pass
					// its own lifecycleMu section until we are done, so Wait can never observe
					// a counter-0 waiter while this Add is in flight.
					cm.lifecycleMu.Lock()
					if cm.closed.Load() {
						cm.lifecycleMu.Unlock()
						<-sem
						return true
					}
					cm.wg.Add(1)
					cm.lifecycleMu.Unlock()
					go func(s *cacheShard) {
						// SAFETY: cleanup runs as a side effect of cache writes;
						// a panic must not crash the caller. Registered first so wg.Done()
						// and the semaphore release still run on panic (defers are LIFO).
						defer func() {
							if r := recover(); r != nil {
								slog.Error("cache cleanup panicked", slog.Any("panic", r))
							}
						}()
						defer cm.wg.Done()
						defer func() { <-sem }()
						// Check context before running cleanup
						select {
						case <-cm.ctx.Done():
							return
						default:
							cm.cleanupShard(s)
						}
					}(shard)
				} else {
					<-sem // lost the spawn race; another writer already advanced lastCleanup
				}
			default:
				// Semaphore full (cap concurrent cleanups): leave lastCleanup untouched so
				// the next Set retries. Correctness is unaffected either way (Get's lazy
				// TTL check still expires stale entries).
			}
		}
	}
	return true
}

// Delete removes a value from the cache
func (cm *CacheManager) Delete(key CacheKey) {
	if !cm.cacheConfig.enableCache {
		return
	}

	shard := cm.getShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()

	if entry, exists := shard.items[key]; exists {
		cm.removeEntryLocked(shard, entry, true)
	}
}

// removeEntryLocked unlinks a live entry from the shard and releases it to the entry pool.
// Caller must hold shard.mu (write). removeFromIndex=false is for DeleteByJSONHash,
// whose indexRemoveHash already swept the byJSONHash bucket for the entry.
// ORDERING INVARIANT (see shard.byJSONHash): the index removal must run BEFORE entry.reset() —
// reset clears e.key — and unlink must run before the pool Put. Keeping the whole sequence in one place is what protects that invariant;
// per-site miss/eviction counters stay at their call sites.
// The ONE sanctioned bypass is Clear(): it bulk-drops byJSONHash wholesale instead of per-entry indexRemove,
// which vacuously satisfies the invariant — keep that property if the sequence here ever changes.
func (cm *CacheManager) removeEntryLocked(shard *cacheShard, entry *lruEntry, removeFromIndex bool) {
	delete(shard.items, entry.key)
	shard.unlink(entry)
	if removeFromIndex {
		shard.indexRemove(entry) // before reset: needs entry.key
	}
	shard.size--
	cm.entryCount.Add(-1)
	cm.decMemoryUsage(int64(entry.size))

	// Return entry to pool if available
	entry.reset()
	if cm.entryPool != nil {
		cm.entryPool.Put(entry)
	}
}

// EntryCount returns the total number of live entries across all shards. It is the fast,
// lock-free probe used by mutation-path cache invalidation to detect the empty case, and skip a full per-shard scan.
func (cm *CacheManager) EntryCount() int64 {
	if !cm.cacheConfig.enableCache {
		return 0
	}
	return cm.entryCount.Load()
}

// DeleteByJSONHash removes every cache entry produced from the document with the given document-identity hash (internal.HashStringIdentity),
// all ops, paths, and configs. Used by mutation operations to invalidate everything derived from a JSON input.
//
// Matching is exact field equality on the struct key: no formatting cost and no false positives.
func (cm *CacheManager) DeleteByJSONHash(jsonHash uint64) {
	if !cm.cacheConfig.enableCache {
		return
	}

	// PERFORMANCE: skip the per-shard scan entirely when the cache holds no entries. Set/Delete
	// call this on EVERY mutation; with an empty (or just-Clear'd) cache there is nothing
	// to invalidate. entryCount is maintained atomically alongside shard.size.
	if cm.entryCount.Load() == 0 {
		return
	}

	for _, shard := range cm.shards {
		// PERFORMANCE: shared-mode probe before write lock. getShard
		// mixes JSONHash with op/path/OptHash, so a mutation without the probe
		// would sweep a write lock across ALL shards per call while only 0-2
		// shards hold matching entries (write-lock arrival stalls concurrent
		// readers). The probe costs two shared-mode atomics
		// per shard and blocks nothing.
		//
		// Race window: a fill landing after this probe but before the sweep survives — the probe
		// is a snapshot. CacheKey.JSONHash is the document's content identity, so any survivor
		// is exact for its key — invalidation under concurrency is memory hygiene, never
		// a correctness mechanism.
		if !shard.hasJSONHashEntries(jsonHash) {
			continue
		}

		shard.mu.Lock()
		// The byJSONHash secondary index makes this O(matching) per shard instead
		// of O(all entries).
		for _, entry := range shard.indexRemoveHash(jsonHash) {
			// Index bucket already swept by indexRemoveHash above.
			cm.removeEntryLocked(shard, entry, false)
		}
		shard.mu.Unlock()
	}
}

// Clear removes all entries from the cache. Returns all lruEntry objects to the pool to prevent memory leaks.
// Disclosure: this ALSO resets the hit/miss/eviction statistics —
// callers that only want entries gone lose their hit-ratio history as a side effect.
// Kept as one operation because every current caller — Processor ClearCache, Close, tests —
// expects the full reset; split into ClearEntries/ResetStats if a caller ever needs them apart.
func (cm *CacheManager) Clear() {
	for _, shard := range cm.shards {
		shard.mu.Lock()
		// Decrement the aggregates for what this shard is dropping
		// while its lock is still held: Add-based decrements under the lock
		// commute with every other path's Adds, so the invariant
		// entryCount == Σ entries holds.
		removed := int64(len(shard.items))
		var removedBytes int64
		for _, entry := range shard.items {
			removedBytes += int64(entry.size)
			// Return all entries to pool before discarding maps
			if cm.entryPool != nil {
				entry.reset()
				cm.entryPool.Put(entry)
			}
		}
		if removed > 0 {
			cm.entryCount.Add(-removed)
			cm.decMemoryUsage(removedBytes)
		}
		shard.items = make(map[CacheKey]*lruEntry, shard.maxSize)
		shard.byJSONHash = nil // lazily re-allocated on next insert
		shard.lruHead, shard.lruTail = nil, nil
		shard.size = 0
		shard.mu.Unlock()
	}
	// Stats counters are best-effort resets: an Add racing these Stores can be lost. Benign
	// for accounting — unlike entryCount/memoryUsage above, no correctness gate reads them.
	cm.hitCount.Store(0)
	cm.missCount.Store(0)
	cm.evictions.Store(0)
}

// CacheStats represents cache statistics
type CacheStats struct {
	// Entries is the total number of live entries across all shards.
	Entries int64
	// TotalMemory is the estimated memory in use by cached values, in bytes.
	TotalMemory int64
	// HitCount is the number of cache hits since the last stats reset.
	HitCount int64
	// MissCount is the number of cache misses since the last stats reset.
	MissCount int64
	// HitRatio is HitCount divided by total accesses (hits plus misses); 0 before any access.
	HitRatio float64
	// MemoryEfficiency is the number of hits per megabyte of estimated cache memory.
	MemoryEfficiency float64
	// Evictions is the number of entries evicted (LRU or memory pressure) since the last reset.
	Evictions int64
	// ShardCount is the number of cache shards.
	ShardCount int
}

// GetStats returns cache statistics
func (cm *CacheManager) GetStats() CacheStats {
	totalEntries := int64(0)
	for _, shard := range cm.shards {
		shard.mu.RLock()
		totalEntries += shard.size
		shard.mu.RUnlock()
	}

	hits := cm.hitCount.Load()
	misses := cm.missCount.Load()
	total := hits + misses

	var hitRatio float64
	if total > 0 {
		hitRatio = float64(hits) / float64(total)
	}

	var memoryEfficiency float64
	memory := cm.memoryUsage.Load()
	if memory > 0 {
		memoryMB := float64(memory) / (1024 * 1024)
		memoryEfficiency = float64(hits) / memoryMB
	}

	return CacheStats{
		Entries:          totalEntries,
		TotalMemory:      memory,
		HitCount:         hits,
		MissCount:        misses,
		HitRatio:         hitRatio,
		MemoryEfficiency: memoryEfficiency,
		Evictions:        cm.evictions.Load(),
		ShardCount:       len(cm.shards),
	}
}

// getShard returns the appropriate shard for a key.
//
// PERFORMANCE: shards off the key's well-distributed JSONHash mixed with the op tag, config hash,
// and path hash. JSONHash is already uniform, so only the short op and path strings are hashed.
//
// Path MUST enter the mix. JSONHash is constant per document and OptHash defaults to 0,
// so without the path term every same-op entry from one document — the canonical Get(sameDoc, manyPaths) workload —
// would land in a SINGLE shard: effective capacity would collapse to the per-shard size and all concurrent access to that document would serialize on one lock while the other shards sat idle.
func (cm *CacheManager) getShard(key CacheKey) *cacheShard {
	h := key.JSONHash
	h ^= key.OptHash * 0x9E3779B97F4A7C15
	h ^= HashStringFNV1a(key.Op)
	h ^= HashStringFNV1a(key.Path)
	return cm.shards[h&cm.shardMask]
}

// evictLRU evicts entries using a frequency-aware LRU strategy: access frequency keeps hot entries cached,
// and a probabilistic frequency decay replaces a full traversal on every eviction.
func (cm *CacheManager) evictLRU(shard *cacheShard) {
	entry := shard.lruTail
	if entry == nil {
		return
	}

	// Find the best candidate for eviction among the last 5 entries
	// This provides LFU-style behavior while keeping overhead low
	candidates := 0
	bestCandidate := entry

	for e := entry; e != nil && candidates < 5; e = e.prev {
		// Prefer evicting entries with lower frequency, or lower hits if frequency is equal
		if e.freq < bestCandidate.freq || (e.freq == bestCandidate.freq && e.hits.Load() < bestCandidate.hits.Load()) {
			bestCandidate = e
		}
		candidates++
	}

	entry = bestCandidate
	cm.removeEntryLocked(shard, entry, true)
	cm.evictions.Add(1)

	// PERFORMANCE: Probabilistic frequency decay
	// Only decay frequencies every 10 evictions to reduce CPU overhead
	// This still prevents old hot entries from dominating while being much faster
	shard.evictionsSinceDecay++
	if shard.evictionsSinceDecay >= 10 {
		shard.evictionsSinceDecay = 0
		for e := shard.lruHead; e != nil; e = e.next {
			if e.freq > 0 {
				e.freq = e.freq - 1
			}
		}
	}
}

// cleanupScanBound bounds the per-pass window cleanupShard walks from the LRU tail.
// The tail is the least-recently USED entry, not the oldest-WRITTEN one,
// so the pass cannot assume "unexpired tail ⇒ everything older is unexpired" —
// it must look past hot entries to expire cold ones. The bound keeps each pass O(window) under the shard lock.
const cleanupScanBound = 64

// cleanupShard removes expired entries from a shard in batched passes.
// Each pass holds the write lock only for a bounded window from the LRU tail, and releases it between passes,
// so concurrent reads are not blocked for the whole traversal.
//
// The LRU order is a recency-of-USE order,
// so an unexpired tail entry does NOT imply that the rest of the list is unexpired: a hot entry read recently sorts before a colder,
// older-written, long-expired one. Each pass therefore scans a bounded window from the tail and removes everything expired in it;
// correctness is unchanged, because entries are only ever removed when strictly past TTL —
// Get's lazy TTL check remains the backstop between passes.
func (cm *CacheManager) cleanupShard(shard *cacheShard) {
	if cm.cacheConfig.cacheTTL <= 0 {
		return
	}

	now := time.Now().UnixNano()
	ttlNanos := int64(cm.cacheConfig.cacheTTL.Nanoseconds())

	for {
		shard.mu.Lock()
		expiredAny := false
		entry := shard.lruTail
		for i := 0; entry != nil && i < cleanupScanBound; i++ {
			// Capture the next-older entry before unlinking mutates the list.
			prev := entry.prev
			if now-entry.timestamp > ttlNanos {
				// Remove expired entry
				cm.removeEntryLocked(shard, entry, true)

				expiredAny = true
			}
			entry = prev
		}
		shard.mu.Unlock()

		// Concurrency is structurally guaranteed between passes by the Unlock above;
		// Get's lazy TTL check is the backstop for entries that expire mid-pass.
		// Keep scanning while the window was full of expired entries (a large
		// backlog needs more than one window); stop at the first unexpired one.
		if !expiredAny {
			return
		}
	}
}

// safeMultiply performs overflow-safe multiplication for size estimation. Returns (maxVal, false) if overflow would occur,
// otherwise (a*b, true).
func safeMultiply(a, b, maxVal int64) (int64, bool) {
	if a == 0 || b == 0 {
		return 0, true
	}
	if a > maxVal/b {
		return maxVal, false
	}
	return a * b, true
}

// safeAdd performs overflow-safe addition for size estimation. Returns (maxVal, false) if result would exceed maxVal,
// otherwise (a+b, true).
func safeAdd(a, b, maxVal int64) (int64, bool) {
	result := a + b
	if result > maxVal || result < a { // second check handles actual overflow
		return maxVal, false
	}
	return result, true
}

// estimateSize estimates the memory size of a value more accurately Uses int64 for intermediate calculations to prevent overflow
//
// Containers are descended with a BOUNDED recursive walk — up to estimateNodeBudget visited nodes —
// so key strings and nested contents are accounted at every depth. Portions past the budget fall back to the flat per-entry charge,
// so worst-case cost is O(budget) per estimate;
// callers holding a hard lower bound must pass it via SetWithFloor (a budget-exhausted tail of large values is otherwise under-accounted).
// MEMORY: the estimate feeds the Set-path admission gate —
// a write whose reservation would push the running estimate past maxMemory is rolled back and skipped,
// so the ceiling holds regardless of entry count (the entry-count LRU bound alone caps COUNT, not bytes);
// the watermark eviction is a soft secondary bound that tries to keep usage below 80% first.
func (cm *CacheManager) estimateSize(value any) int {
	return EstimateValueBytes(value)
}

// EstimateValueBytes returns the bounded byte-size estimate used for cache admission accounting: a bounded walk charges strings by length and containers by per-entry overhead,
// capped at estimateNodeBudget visited nodes.
// Reused by the mutation engine to charge fan-out deep copies against the create-path budget (charge unit: one element per 64 estimated bytes).
func EstimateValueBytes(value any) int {
	budget := estimateNodeBudget
	return int(estimateValueSize(value, &budget))
}

// Bounds for the recursive size estimate. nodeBudget caps total visited nodes so a hostile deep/wide tree cannot turn estimation into a full traversal;
// there is deliberately no depth cutoff — a depth limit let bulk sitting below it (e.g. a 57MB payload 4 levels deep) escape accounting entirely,
// defeating the admission gate.
const (
	estimateNodeBudget = 4096
)

// estimateValueSize is the recursive core of estimateSize. budget is decremented per visited node;
// when it reaches zero, remaining siblings are charged only the flat per-entry overhead.
func estimateValueSize(value any, budget *int) int64 {
	const maxEstimate int64 = 1 << 30 // 1GB max estimate to prevent overflow

	switch v := value.(type) {
	case string:
		// String header (16 bytes) + data
		if result, ok := safeAdd(16, int64(len(v)), maxEstimate); ok {
			return result
		}
		return maxEstimate
	case json.Number:
		// Named string type: a Go type switch does not match it against case string.
		// Header (16 bytes) + full literal — the literal IS the cache payload for a
		// number-preserving result; a flat scalar charge would let a document of huge
		// number literals under-account the admission gate by orders of magnitude.
		if result, ok := safeAdd(16, int64(len(v)), maxEstimate); ok {
			return result
		}
		return maxEstimate
	case []byte:
		// Slice header (24 bytes) + data
		if result, ok := safeAdd(24, int64(len(v)), maxEstimate); ok {
			return result
		}
		return maxEstimate
	case map[string]any:
		// Map header (48 bytes) + per entry: bucket overhead (64 B), key
		// string (16 B header + data), and the value's recursive estimate.
		total := int64(48)
		visited := 0
		for k, val := range v {
			if *budget == 0 {
				break
			}
			*budget--
			visited++
			entry := int64(64 + 16 + len(k))
			entry += estimateValueSize(val, budget)
			entry = min(entry, maxEstimate)
			if result, ok := safeAdd(total, entry, maxEstimate); ok {
				total = result
			} else {
				return maxEstimate
			}
		}
		if remaining := int64(len(v) - visited); remaining > 0 {
			// Budget exhausted: flat per-entry charge for the unvisited rest
			if cost, ok := safeMultiply(remaining, 64, maxEstimate); ok {
				if result, ok := safeAdd(total, cost, maxEstimate); ok {
					return result
				}
			}
			return maxEstimate
		}
		return total
	case []any:
		// Slice header (24 bytes) + per element: interface overhead (16 B)
		// and the element's recursive estimate.
		total := int64(24)
		visited := 0
		for _, elem := range v {
			if *budget == 0 {
				break
			}
			*budget--
			visited++
			entry := int64(16)
			entry += estimateValueSize(elem, budget)
			entry = min(entry, maxEstimate)
			if result, ok := safeAdd(total, entry, maxEstimate); ok {
				total = result
			} else {
				return maxEstimate
			}
		}
		if remaining := int64(len(v) - visited); remaining > 0 {
			if cost, ok := safeMultiply(remaining, 16, maxEstimate); ok {
				if result, ok := safeAdd(total, cost, maxEstimate); ok {
					return result
				}
			}
			return maxEstimate
		}
		return total
	case []PathSegment:
		// Slice header (24 bytes) + per-element struct size (128 bytes each)
		pathLen := int64(len(v))
		if elemCost, ok := safeMultiply(pathLen, 128, maxEstimate); ok {
			if result, ok := safeAdd(24, elemCost, maxEstimate); ok {
				return result
			}
		}
		return maxEstimate
	case map[any]any:
		// Mirror the map[string]any walk: without it a planted any-key tree (deepCopy's
		// Tier-3 any-key copy) would fall into the flat 128-byte default and defeat the
		// admission gate for arbitrarily large cached trees.
		total := int64(48)
		visited := 0
		for k, val := range v {
			if *budget == 0 {
				break
			}
			*budget--
			visited++
			entry := int64(64 + 16)
			if ks, ok := k.(string); ok {
				entry += int64(len(ks))
			}
			entry += estimateValueSize(val, budget)
			entry = min(entry, maxEstimate)
			if result, ok := safeAdd(total, entry, maxEstimate); ok {
				total = result
			} else {
				return maxEstimate
			}
		}
		if remaining := int64(len(v) - visited); remaining > 0 {
			if cost, ok := safeMultiply(remaining, 64, maxEstimate); ok {
				if result, ok := safeAdd(total, cost, maxEstimate); ok {
					return result
				}
			}
			return maxEstimate
		}
		return total
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return 8
	case float32, float64:
		return 8
	case bool:
		return 1
	case nil:
		return 0
	default:
		// Defined string types beyond json.Number (e.g. the root package's Number) carry
		// literal bytes too — charge them like strings instead of the flat scalar floor.
		if rv := reflect.ValueOf(value); rv.Kind() == reflect.String {
			if result, ok := safeAdd(16, int64(rv.Len()), maxEstimate); ok {
				return result
			}
			return maxEstimate
		}
		// Conservative estimate for unknown types
		return 128
	}
}

// decMemoryUsage decrements memoryUsage by delta and clamps to zero to prevent negative values from estimation inaccuracies.
func (cm *CacheManager) decMemoryUsage(delta int64) {
	for {
		old := cm.memoryUsage.Load()
		newVal := old - delta
		if newVal < 0 {
			newVal = 0
		}
		if cm.memoryUsage.CompareAndSwap(old, newVal) {
			return
		}
	}
}

// clampMemoryUsage CAS-clamps memoryUsage to zero when it has gone negative from estimation inaccuracies.
// Unlike a Load-then-Store pair, a concurrent Add that lands between the observation and the clamp is kept.
func (cm *CacheManager) clampMemoryUsage() {
	for {
		v := cm.memoryUsage.Load()
		if v >= 0 {
			return
		}
		if cm.memoryUsage.CompareAndSwap(v, 0) {
			return
		}
	}
}
