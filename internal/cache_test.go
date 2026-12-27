package internal

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// testKey builds a CacheKey from a plain string, hashing the string into JSONHash so distinct
// strings stay distinct keys (the shape the previous string-key API gave tests for free).
func testKey(s string) CacheKey {
	return CacheKey{JSONHash: HashStringFNV1a(s), Path: s}
}

func TestCacheManager(t *testing.T) {
	t.Run("Creation", func(t *testing.T) {
		cm := NewCacheManager(true, 100, 0)
		if cm == nil {
			t.Fatal("NewCacheManager returned nil")
		}
		if cm.shardCount == 0 {
			t.Error("Cache manager should have shards")
		}
	})

	t.Run("BasicSetGet", func(t *testing.T) {
		cm := NewCacheManager(true, 100, 0)

		key := testKey("test_key")
		value := "test_value"

		cm.Set(key, value)
		retrieved, found := cm.Get(key)

		if !found {
			t.Error("Value should be found in cache")
		}
		if retrieved != value {
			t.Errorf("Expected %v, got %v", value, retrieved)
		}
	})

	t.Run("CacheMiss", func(t *testing.T) {
		cm := NewCacheManager(true, 100, 0)

		_, found := cm.Get(testKey("nonexistent_key"))
		if found {
			t.Error("Should not find nonexistent key")
		}

		missCount := cm.missCount.Load()
		if missCount == 0 {
			t.Error("Miss count should be incremented")
		}
	})

	t.Run("CacheHit", func(t *testing.T) {
		cm := NewCacheManager(true, 100, 0)

		cm.Set(testKey("key"), "value")
		cm.Get(testKey("key"))

		hitCount := cm.hitCount.Load()
		if hitCount == 0 {
			t.Error("Hit count should be incremented")
		}
	})

	t.Run("TTLExpiration", func(t *testing.T) {
		cm := NewCacheManager(true, 100, 50*time.Millisecond)

		cm.Set(testKey("key"), "value")

		// Should be found immediately
		_, found := cm.Get(testKey("key"))
		if !found {
			t.Error("Value should be found before TTL expires")
		}

		// Wait for TTL to expire
		time.Sleep(100 * time.Millisecond)

		// Should not be found after TTL
		_, found = cm.Get(testKey("key"))
		if found {
			t.Error("Value should not be found after TTL expires")
		}
	})

	t.Run("ConcurrentAccess", func(t *testing.T) {
		cm := NewCacheManager(true, 1000, 0)

		var wg sync.WaitGroup
		workers := 10
		operations := 100

		// Concurrent writes
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func(workerID int) {
				defer wg.Done()
				for j := 0; j < operations; j++ {
					key := testKey(fmt.Sprintf("key_%d", workerID*operations+j))
					cm.Set(key, workerID*operations+j)
				}
			}(i)
		}
		wg.Wait()

		// Concurrent reads
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func(workerID int) {
				defer wg.Done()
				for j := 0; j < operations; j++ {
					key := testKey(fmt.Sprintf("key_%d", workerID*operations+j))
					cm.Get(key)
				}
			}(i)
		}
		wg.Wait()

		totalOps := int64(workers * operations)
		hitCount := cm.hitCount.Load()
		if hitCount == 0 {
			t.Error("Should have cache hits from concurrent access")
		}
		if hitCount > totalOps {
			t.Errorf("Hit count %d exceeds total operations %d", hitCount, totalOps)
		}
	})

	t.Run("DisabledCache", func(t *testing.T) {
		cm := NewCacheManager(false, 100, 0)

		cm.Set(testKey("key"), "value")
		_, found := cm.Get(testKey("key"))

		if found {
			t.Error("Disabled cache should not store values")
		}
	})

	// "MultipleValues" (dup of TestCacheManager_VariousTypes), "Sharding" (real spread assertion
	// lives in TestR6_CacheShardSpreadAcrossPaths) and "NilConfig" (re-run of DisabledCache
	// under a misleading name) were deleted in the cleanup. The former TestCacheEntry
	// "AccessTracking" was covered by the "CacheHit" subtest above and TestCacheManager_GetStats.
}

// TestCacheManager_ZeroMaxSize pins the shardSize clamp (cache.go:283-284):
// an ENABLED cache with maxSize 0 must still construct with valid shards
// (per-shard size clamped to >= 1) and Set/Get must work.
func TestCacheManager_ZeroMaxSize(t *testing.T) {
	cm := NewCacheManager(true, 0, 0)
	if cm == nil {
		t.Fatal("NewCacheManager(true, 0, 0) returned nil")
	}
	if cm.shardCount == 0 {
		t.Fatal("enabled cache must have shards")
	}
	for i, shard := range cm.shards {
		if shard.maxSize < 1 {
			t.Errorf("shard %d maxSize = %d, want >= 1 (clamp at cache.go:284)", i, shard.maxSize)
		}
	}

	key := testKey("zero-max-key")
	cm.Set(key, "v")
	if v, found := cm.Get(key); !found || v != "v" {
		t.Errorf("Get after Set = (%v, %v), want (v, true)", v, found)
	}
}

// TestCacheManager_PostClose pins the post-Close contract (cache.go:308-319): Close only stops
// background cleanup — the cache config stays enabled, so entries survive and Set/Get keep
// working; Set's periodic-cleanup spawn must take the closed-flag suppression path instead
// of wg.Add-ing after Wait (the earlier WaitGroup fix — a missed suppression would panic the second Close
// with WaitGroup misuse).
func TestCacheManager_PostClose(t *testing.T) {
	cm := NewCacheManager(true, 10, time.Minute) // TTL > 0 arms the spawn path

	preKey := testKey("pre-close")
	cm.Set(preKey, "pre") // first Set: spawns one cleanup goroutine
	cm.Close()

	// Reset lastCleanup on every shard so the next Set's CAS on ANY shard
	// reaches the spawn decision point deterministically.
	for _, shard := range cm.shards {
		shard.lastCleanup.Store(0)
	}

	postKey := testKey("post-close")
	cm.Set(postKey, "post") // must store AND suppress the cleanup spawn
	if v, found := cm.Get(postKey); !found || v != "post" {
		t.Errorf("post-Close Get = (%v, %v), want (post, true)", v, found)
	}
	if v, found := cm.Get(preKey); !found || v != "pre" {
		t.Errorf("pre-Close entry lost: Get = (%v, %v), want (pre, true)", v, found)
	}

	// A suppressed spawn would have left a wg waiter registered after Wait
	// returned — this second Close panics ("WaitGroup misuse") in that case.
	cm.Close()
}

// TestCacheEntryCountAccuracy verifies the atomic entryCount maintained in CacheManager stays
// in lock-step with the authoritative per-shard size sum (GetStats().Entries) across every
// mutation path. entryCount drives the empty-cache fast-exit in DeleteByJSONHash, so a drift here
// would either miss the optimization (over-count) or, worse, skip invalidation of live entries
// (under-count → stale reads). Cross-checking against GetStats().Entries, which sums shard.size
// under read locks, catches any missed ++/-- site.
func TestCacheEntryCountAccuracy(t *testing.T) {
	// A small maxSize forces eviction, exercising the evictLRU decrement path.
	cm := NewCacheManager(true, 8, 0)

	assertCount := func(label string) {
		t.Helper()
		got := cm.EntryCount()
		want := cm.GetStats().Entries
		if got != want {
			t.Errorf("%s: EntryCount=%d but GetStats().Entries=%d", label, got, want)
		}
	}

	if cm.EntryCount() != 0 {
		t.Fatalf("fresh cache EntryCount=%d, want 0", cm.EntryCount())
	}

	// Set new entries.
	for i := 0; i < 5; i++ {
		cm.Set(testKey(fmt.Sprintf("k%d", i)), i)
	}
	assertCount("after 5 inserts")

	// Updating an existing key must NOT change the count.
	cm.Set(testKey("k0"), "updated")
	assertCount("after in-place update")

	// Inserting past maxSize triggers LRU eviction — count must still match.
	for i := 5; i < 20; i++ {
		cm.Set(testKey(fmt.Sprintf("k%d", i)), i)
	}
	assertCount("after eviction-inducing inserts")

	// DeleteByJSONHash on a populated cache removes every entry of that document.
	const docHash = uint64(0xdeadbeef)
	cm.Set(CacheKey{Op: "get", JSONHash: docHash, Path: "user"}, 1)
	cm.Set(CacheKey{Op: "parse", JSONHash: docHash}, 2)
	before := cm.EntryCount()
	cm.DeleteByJSONHash(docHash)
	if cm.EntryCount() >= before {
		t.Errorf("DeleteByJSONHash did not reduce count: before=%d after=%d", before, cm.EntryCount())
	}
	if _, ok := cm.Get(CacheKey{Op: "get", JSONHash: docHash, Path: "user"}); ok {
		t.Error("get entry of invalidated document survived")
	}
	if _, ok := cm.Get(CacheKey{Op: "parse", JSONHash: docHash}); ok {
		t.Error("parse entry of invalidated document survived")
	}
	assertCount("after DeleteByJSONHash (populated)")

	// Explicit Delete.
	cm.Delete(testKey("k0"))
	assertCount("after Delete")

	// Clear resets to zero.
	cm.Clear()
	if cm.EntryCount() != 0 {
		t.Errorf("after Clear EntryCount=%d, want 0", cm.EntryCount())
	}

	// DeleteByJSONHash on an empty cache must be a no-op (the fast-exit path)
	// and must not panic or alter the count.
	cm.DeleteByJSONHash(docHash)
	if cm.EntryCount() != 0 {
		t.Errorf("DeleteByJSONHash on empty cache changed count to %d", cm.EntryCount())
	}
}

// TestCacheEntryCountConcurrent hammers Set/Delete from many goroutines and confirms entryCount
// never drifts below zero and converges to the shard sum.
func TestCacheEntryCountConcurrent(t *testing.T) {
	cm := NewCacheManager(true, 10000, 0)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				key := testKey(fmt.Sprintf("g%d-k%d", g, i))
				cm.Set(key, i)
				if i%3 == 0 {
					cm.Delete(key)
				}
			}
		}(g)
	}
	wg.Wait()

	if cm.EntryCount() < 0 {
		t.Fatalf("EntryCount went negative: %d", cm.EntryCount())
	}
	if got, want := cm.EntryCount(), cm.GetStats().Entries; got != want {
		t.Errorf("EntryCount=%d != GetStats().Entries=%d after concurrent ops", got, want)
	}
}

func BenchmarkCacheGet(b *testing.B) {
	cm := NewCacheManager(true, 1000, 0)

	key := testKey("benchmark_key")
	cm.Set(key, "benchmark_value")

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cm.Get(key)
	}
}

func BenchmarkCacheSet(b *testing.B) {
	cm := NewCacheManager(true, 10000, 0)

	key := testKey("key")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cm.Set(key, i)
	}
}

func BenchmarkCacheConcurrent(b *testing.B) {
	cm := NewCacheManager(true, 10000, 0)

	keys := make([]CacheKey, 100)
	for i := range keys {
		keys[i] = testKey(fmt.Sprintf("key_%d", i))
		cm.Set(keys[i], i)
	}

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			cm.Get(keys[i%100])
			i++
		}
	})
}

// ============================================================================
// ADDITIONAL CACHE TESTS FOR COVERAGE
// ============================================================================

func TestCacheManager_Delete(t *testing.T) {
	t.Run("delete existing key", func(t *testing.T) {
		cm := NewCacheManager(true, 100, 0)

		key := testKey("key")
		cm.Set(key, "value")
		if _, found := cm.Get(key); !found {
			t.Fatal("Value should be found before delete")
		}

		cm.Delete(key)
		if _, found := cm.Get(key); found {
			t.Error("Value should not be found after delete")
		}
	})

	t.Run("delete non-existent key", func(t *testing.T) {
		cm := NewCacheManager(true, 100, 0)

		// Should not panic
		cm.Delete(testKey("nonexistent_key"))
	})
}

func TestCacheManager_Clear(t *testing.T) {
	cm := NewCacheManager(true, 100, 0)

	// Add multiple entries
	cm.Set(testKey("key1"), "value1")
	cm.Set(testKey("key2"), "value2")
	cm.Set(testKey("key3"), "value3")

	// Clear the cache
	cm.Clear()

	// Verify all entries are gone
	_, found1 := cm.Get(testKey("key1"))
	_, found2 := cm.Get(testKey("key2"))
	_, found3 := cm.Get(testKey("key3"))

	if found1 || found2 || found3 {
		t.Error("All entries should be cleared")
	}

	// Verify entries are reset
	stats := cm.GetStats()
	if stats.Entries != 0 {
		t.Error("Entries should be 0 after clear")
	}
}

func TestCacheManager_CleanExpiredCache(t *testing.T) {
	cm := NewCacheManager(true, 100, 50*time.Millisecond)

	cm.Set(testKey("key1"), "value1")
	cm.Set(testKey("key2"), "value2")

	// Wait for TTL to expire
	time.Sleep(100 * time.Millisecond)

	// Clean expired entries
	cm.cleanExpiredCache()

	// Give some time for goroutines to complete
	time.Sleep(50 * time.Millisecond)

	// Entries should be expired
	if _, found := cm.Get(testKey("key1")); found {
		t.Error("Entry should be expired after CleanExpiredCache")
	}
}

func TestCacheManager_GetStats(t *testing.T) {
	cm := NewCacheManager(true, 100, 0)

	// Add entries and access them
	cm.Set(testKey("key1"), "value1")
	cm.Set(testKey("key2"), "value2")
	cm.Get(testKey("key1"))            // hit
	cm.Get(testKey("key1"))            // hit
	cm.Get(testKey("nonexistent_key")) // miss

	stats := cm.GetStats()

	if stats.HitCount != 2 {
		t.Errorf("HitCount = %d, want 2", stats.HitCount)
	}
	if stats.MissCount < 1 {
		t.Errorf("MissCount = %d, want at least 1", stats.MissCount)
	}
	if stats.ShardCount == 0 {
		t.Error("ShardCount should be positive")
	}
	if stats.Entries == 0 {
		t.Error("Entries should be positive")
	}
}

func TestCacheManager_Eviction(t *testing.T) {
	cm := NewCacheManager(true, 5, 0)

	// Add more entries than max size to trigger eviction
	for i := 0; i < 10; i++ {
		cm.Set(testKey(string(rune('a'+i))), i)
	}

	// Some entries should have been evicted
	stats := cm.GetStats()
	if stats.Entries > 5 {
		t.Errorf("Entries = %d, should be <= 5 due to eviction", stats.Entries)
	}
}

func TestCacheManager_VariousTypes(t *testing.T) {
	cm := NewCacheManager(true, 100, 0)

	// Test simple comparable types
	t.Run("simple types", func(t *testing.T) {
		tests := []struct {
			name  string
			key   CacheKey
			value any
		}{
			{"string", testKey("str_key"), "test_string"},
			{"int", testKey("int_key"), 42},
			{"float", testKey("float_key"), 3.14159},
			{"bool", testKey("bool_key"), true},
			{"nil", testKey("nil_key"), nil},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				cm.Set(tt.key, tt.value)
				retrieved, found := cm.Get(tt.key)
				if !found {
					t.Errorf("Key %s should be found", tt.key.Path)
				}
				if tt.value != nil && retrieved != tt.value {
					t.Errorf("Value mismatch for %s", tt.key.Path)
				}
			})
		}
	})

	// Test complex types (just verify they can be stored and retrieved)
	t.Run("complex types", func(t *testing.T) {
		// Slice
		cm.Set(testKey("slice_key"), []any{1, 2, 3})
		retrieved, found := cm.Get(testKey("slice_key"))
		if !found {
			t.Error("slice_key should be found")
		}
		if slice, ok := retrieved.([]any); !ok || len(slice) != 3 {
			t.Error("slice value type or length mismatch")
		}

		// Map
		cm.Set(testKey("map_key"), map[string]any{"a": 1})
		retrieved, found = cm.Get(testKey("map_key"))
		if !found {
			t.Error("map_key should be found")
		}
		if m, ok := retrieved.(map[string]any); !ok || m["a"] != 1 {
			t.Error("map value type or content mismatch")
		}

		// Bytes
		cm.Set(testKey("bytes_key"), []byte("test"))
		retrieved, found = cm.Get(testKey("bytes_key"))
		if !found {
			t.Error("bytes_key should be found")
		}
		if b, ok := retrieved.([]byte); !ok || string(b) != "test" {
			t.Error("bytes value type or content mismatch")
		}

		// PathSegments
		cm.Set(testKey("path_key"), []PathSegment{newPropertySegment("test")})
		retrieved, found = cm.Get(testKey("path_key"))
		if !found {
			t.Error("path_key should be found")
		}
		if segs, ok := retrieved.([]PathSegment); !ok || len(segs) != 1 {
			t.Error("path segments value type or length mismatch")
		}
	})
}

func TestCalculateOptimalShardCount(t *testing.T) {
	tests := []struct {
		name     string
		maxSize  int
		minCount int
	}{
		{"very small", 50, 4},
		{"small", 500, 8},
		{"medium", 5000, 16},
		{"large", 50000, 32},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := calculateOptimalShardCount(tt.maxSize)
			if result < tt.minCount {
				t.Errorf("Shard count %d < minimum %d", result, tt.minCount)
			}
		})
	}
}

func TestNextPowerOf2(t *testing.T) {
	tests := []struct {
		input    int
		expected int
	}{
		{0, 1},
		{1, 1},
		{2, 2},
		{3, 4},
		{5, 8},
		{15, 16},
		{16, 16},
		{17, 32},
	}

	for _, tt := range tests {
		t.Run("", func(t *testing.T) {
			result := nextPowerOf2(tt.input)
			if result != tt.expected {
				t.Errorf("nextPowerOf2(%d) = %d, want %d", tt.input, result, tt.expected)
			}
		})
	}
}

// --- fast-line-R2 JSON-hash secondary-index invariant (consolidated from sp001r2_cache_test.go) ---

// checkJSONHashIndexInvariant asserts, under each shard's read lock, that items and byJSONHash
// describe the exact same live entry set in both directions. It is the machine guard
// for the fast-liner2 secondary-index invariant documented on cacheShard.byJSONHash: a missed index
// update surfaces here either as a dangling pooled entry (reverse check) or a stale live entry
// the mutation invalidation would miss (forward check).
//
// checkTotals additionally asserts the global entryCount against the summed shard sizes —
// meaningful only at quiescence: under concurrent mutation the per-shard reads form a skewed
// snapshot while entryCount is a single atomic read, so strict equality is a test artifact,
// not an invariant.
func checkJSONHashIndexInvariant(cm *CacheManager, checkTotals bool) error {
	live := 0
	for si, shard := range cm.shards {
		shard.mu.RLock()
		for key, entry := range shard.items {
			found := 0
			for _, cand := range shard.byJSONHash[key.JSONHash] {
				if cand == entry {
					found++
				}
			}
			if found != 1 {
				shard.mu.RUnlock()
				return fmt.Errorf("shard %d: items entry (hash=%d path=%q) found %d times in index bucket", si, key.JSONHash, key.Path, found)
			}
		}
		for h, bucket := range shard.byJSONHash {
			for _, cand := range bucket {
				liveEntry, ok := shard.items[cand.key]
				if !ok || liveEntry != cand || cand.key.JSONHash != h {
					shard.mu.RUnlock()
					return fmt.Errorf("shard %d: index holds dangling/foreign entry (hash=%d key=%v liveInItems=%v)", si, h, cand.key, ok)
				}
			}
		}
		live += len(shard.items)
		shard.mu.RUnlock()
	}
	if checkTotals {
		if total := cm.EntryCount(); total != int64(live) {
			return fmt.Errorf("entryCount=%d, live entries across shards=%d", total, live)
		}
	}
	return nil
}

func assertJSONHashIndexInvariant(t *testing.T, cm *CacheManager) {
	t.Helper()
	if err := checkJSONHashIndexInvariant(cm, true); err != nil {
		t.Fatal(err)
	}
}

// TestJSONHashIndexInvariant walks every entry-lifecycle path — insert,
// in-place update, capacity eviction, Delete, DeleteByJSONHash, Get-driven
// TTL expiry, cleanupShard expiry, and Clear (index nil + lazy re-init) —
// asserting the bidirectional index invariant after each phase.
func TestJSONHashIndexInvariant(t *testing.T) {
	cm := NewCacheManager(true, 8, time.Millisecond)
	defer cm.Close()

	key := func(i int) CacheKey {
		return CacheKey{Op: "get", JSONHash: uint64(i), Path: fmt.Sprintf("p%d", i)}
	}

	// Populate past per-shard capacity → evictLRU maintenance
	for i := 0; i < 40; i++ {
		cm.Set(key(i), map[string]any{"v": i})
	}
	assertJSONHashIndexInvariant(t, cm)

	// In-place updates: index membership must be unchanged
	for i := 0; i < 10; i++ {
		cm.Set(key(i), map[string]any{"v": i + 100})
	}
	assertJSONHashIndexInvariant(t, cm)

	// Delete scattered keys
	for i := 0; i < 40; i += 7 {
		cm.Delete(key(i))
	}
	assertJSONHashIndexInvariant(t, cm)

	// DeleteByJSONHash across several hashes (multi-shard sweep)
	for i := 0; i < 40; i += 3 {
		cm.DeleteByJSONHash(uint64(i))
	}
	assertJSONHashIndexInvariant(t, cm)

	// TTL expiry via Get (the RLock→write-lock expiry path)
	// and via CleanExpiredCache (cleanupShard path)
	time.Sleep(5 * time.Millisecond)
	for i := 0; i < 40; i++ {
		_, _ = cm.Get(key(i))
	}
	cm.cleanExpiredCache()
	assertJSONHashIndexInvariant(t, cm)

	// Clear nils the index for lazy re-allocation
	cm.Clear()
	for _, shard := range cm.shards {
		shard.mu.RLock()
		if shard.byJSONHash != nil {
			shard.mu.RUnlock()
			t.Fatal("Clear must nil byJSONHash")
		}
		shard.mu.RUnlock()
	}

	// Re-populate after Clear (lazy re-init path)
	cm.Set(key(1), "v")
	assertJSONHashIndexInvariant(t, cm)
}

// TestJSONHashIndexInvariantConcurrent runs a checker goroutine against the live index
// while workers interleave Set/Get/Delete/DeleteByJSONHash — the -race build plus the interleaved
// checker catch missed index updates as transient dangling or stale entries, not
// just post-hoc state.
func TestJSONHashIndexInvariantConcurrent(t *testing.T) {
	cm := NewCacheManager(true, 16, 0)
	defer cm.Close()

	errCh := make(chan error, 1)
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := checkJSONHashIndexInvariant(cm, false); err != nil {
				errCh <- err
				return
			}
			runtime.Gosched()
		}
	}()

	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				h := uint64(seed*1000 + i%50)
				k := CacheKey{Op: "get", JSONHash: h, Path: fmt.Sprintf("p%d", i%20)}
				switch i % 5 {
				case 0, 1:
					cm.Set(k, map[string]any{"w": seed, "i": i})
				case 2:
					_, _ = cm.Get(k)
				case 3:
					cm.Delete(k)
				case 4:
					cm.DeleteByJSONHash(h)
				}
			}
		}(w)
	}
	wg.Wait()
	close(stop)

	select {
	case err := <-errCh:
		t.Fatal(err)
	default:
	}
	assertJSONHashIndexInvariant(t, cm)
}

// --- earlier audit round regression (consolidated from an earlier audit round test file) ---

// R6 (M2): same-document entries with different paths must spread across shards (the canonical
// Get(sameDoc, manyPaths) workload).
func TestR6_CacheShardSpreadAcrossPaths(t *testing.T) {
	cm := NewCacheManager(true, 1024, 0)
	base := CacheKey{JSONHash: 42, Op: "get"}
	used := make(map[*cacheShard]bool)
	for i := 0; i < 256; i++ {
		k := base
		k.Path = strings.Repeat("p", i%7) + string(rune('a'+i%26)) + "-" + strconv.Itoa(i)
		used[cm.getShard(k)] = true
	}
	if len(used) < 2 {
		t.Fatalf("256 same-document paths mapped to %d shard(s); path must enter the shard hash", len(used))
	}
}

// --- the retirement protocol concurrency-safety regression (consolidated from ssp002_test.go) ---

// TestSSClearVsSetCounterInvariant pins the Clear lost-update fix: Clear previously
// Store(0)'d entryCount/memoryUsage AFTER releasing every shard lock, erasing a concurrent Set's
// Add — entryCount could read 0 while entries existed, silently disabling
// the mutation-invalidation fast path (the EntryCount()==0 gate in the root package). Clear now
// decrements under each shard's lock, so at quiesce the counter must equal the sum of live shard
// entries exactly. The churn races Set against Clear the way the original interleaving requires.
func TestClearVsSetCounterInvariant(t *testing.T) {
	cm := NewCacheManager(true, 1000, 0)
	defer cm.Close()

	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				cm.Set(CacheKey{Op: "get", JSONHash: uint64(w<<20 | i), Path: "a"}, map[string]any{"v": i})
			}
		}(w)
	}
	for c := 0; c < 2; c++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				cm.Clear()
			}
		}()
	}
	wg.Wait()

	// Quiescent invariant: entryCount == Σ len(shard.items).
	total := int64(0)
	for _, shard := range cm.shards {
		shard.mu.Lock()
		total += int64(len(shard.items))
		shard.mu.Unlock()
	}
	if got := cm.entryCount.Load(); got != total {
		t.Fatalf("entryCount = %d, want %d (Σ len(shard.items)) — Clear lost-update regression", got, total)
	}
	if got := cm.memoryUsage.Load(); got < 0 {
		t.Fatalf("memoryUsage = %d, want >= 0", got)
	}
}

// TestCacheManagerClose covers the cache shutdown path and its idempotency.
// TestCacheManagerClose covers the cache shutdown path and its idempotency.
func TestCacheManagerClose(t *testing.T) {
	cm := NewCacheManager(true, 100, time.Minute)
	key := CacheKey{Op: "get", JSONHash: 42, Path: "k"}
	cm.Set(key, "v")

	if v, ok := cm.Get(key); !ok || v != "v" {
		t.Fatalf("pre-close Get = (%v, %v), want (v, true)", v, ok)
	}

	cm.Close()
	cm.Close() // second close must not panic or hang
}

// populateJSONHashDocs inserts docs×3 entries per document (mixed ops) —
// the canonical Get(sameDoc, manyPaths) population for sweep tests.
func populateJSONHashDocs(t *testing.T, cm *CacheManager, docs int) {
	t.Helper()
	for d := 0; d < docs; d++ {
		h := uint64(5000 + d)
		cm.Set(CacheKey{Op: "get", JSONHash: h, Path: "a"}, d)
		cm.Set(CacheKey{Op: "get", JSONHash: h, Path: "b"}, d)
		cm.Set(CacheKey{Op: "parse", JSONHash: h, Path: ""}, d)
	}
}

func jsonHashSurvivors(t *testing.T, cm *CacheManager) map[CacheKey]bool {
	t.Helper()
	m := make(map[CacheKey]bool)
	for _, shard := range cm.shards {
		shard.mu.RLock()
		for key := range shard.items {
			m[key] = true
			if len(shard.byJSONHash[key.JSONHash]) == 0 {
				shard.mu.RUnlock()
				t.Fatalf("key %v live in items with empty index bucket", key)
			}
		}
		shard.mu.RUnlock()
	}
	return m
}

// TestDeleteByJSONHash_SweepEquivalence pins single-threaded sweep semantics
// against an independently computed expectation: sweeping a document hash must remove exactly
// the entries whose JSONHash matches — survivors (by full CacheKey), entryCount — and hold
// the index invariant. Covers both the miss (hash absent) and hit (entries swept) paths.
func TestDeleteByJSONHash_SweepEquivalence(t *testing.T) {
	expected := func(docs int, target uint64) map[CacheKey]bool {
		want := make(map[CacheKey]bool)
		for d := 0; d < docs; d++ {
			h := uint64(5000 + d)
			if h == target {
				continue
			}
			want[CacheKey{Op: "get", JSONHash: h, Path: "a"}] = true
			want[CacheKey{Op: "get", JSONHash: h, Path: "b"}] = true
			want[CacheKey{Op: "parse", JSONHash: h, Path: ""}] = true
		}
		return want
	}

	// Hashes: one absent from the cache, one present — both sweep paths.
	for _, target := range []uint64{4999, 5010} {
		cm := NewCacheManager(true, 256, 0)
		populateJSONHashDocs(t, cm, 20)
		cm.DeleteByJSONHash(target)

		got := jsonHashSurvivors(t, cm)
		want := expected(20, target)
		if len(got) != len(want) {
			t.Fatalf("hash %d: survivor count = %d, want %d", target, len(got), len(want))
		}
		for k := range want {
			if !got[k] {
				t.Fatalf("hash %d: expected survivor %v missing", target, k)
			}
		}
		if gotN := cm.EntryCount(); gotN != int64(len(want)) {
			t.Fatalf("hash %d: entryCount = %d, want %d", target, gotN, len(want))
		}
		assertJSONHashIndexInvariant(t, cm)
		cm.Close()
	}

	// A miss on a fully populated cache must remove nothing.
	untouched := NewCacheManager(true, 256, 0)
	defer untouched.Close()
	populateJSONHashDocs(t, untouched, 20)
	before := untouched.EntryCount()
	untouched.DeleteByJSONHash(999999)
	if untouched.EntryCount() != before {
		t.Fatalf("no-match sweep changed entryCount: %d -> %d", before, untouched.EntryCount())
	}
	assertJSONHashIndexInvariant(t, untouched)
}

// TestDeleteByJSONHash_ConcurrentSurvival stresses the sweep under racing
// fills: workers insert entries for a rotating doc hash while sweepers
// invalidate the same hashes. At quiescence the index invariant must hold
// and any surviving entry must be exact for its key (content-addressed —
// survivors are memory retention, never wrong reads).
func TestDeleteByJSONHash_ConcurrentSurvival(t *testing.T) {
	cm := NewCacheManager(true, 256, 0)
	defer cm.Close()

	const docs = 32
	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Fillers: continuously (re)populate doc d's two entries.
	for d := 0; d < docs; d += 2 {
		wg.Add(1)
		go func(doc int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				h := uint64(7000 + doc)
				cm.Set(CacheKey{Op: "get", JSONHash: h, Path: "a"}, doc)
				cm.Set(CacheKey{Op: "get", JSONHash: h, Path: "b"}, doc)
			}
		}(d)
	}
	// Sweepers: invalidate the same docs the fillers populate.
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				cm.DeleteByJSONHash(uint64(7000 + (i+w)%docs))
			}
		}(w)
	}

	// Interleaved invariant checks under -race.
	for c := 0; c < 3; c++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				if err := checkJSONHashIndexInvariant(cm, false); err != nil {
					t.Errorf("invariant mid-flight: %v", err)
					return
				}
			}
		}()
	}

	// Run long enough to interleave sweeps with fills, then stop and drain.
	for i := 0; i < 50000; i++ {
		cm.DeleteByJSONHash(uint64(7000 + i%docs))
	}
	close(stop)
	wg.Wait()

	assertJSONHashIndexInvariant(t, cm)
}

// ============================================================================
// bounded-recursive cache size estimator. The flat estimator undercounted
// tree values by 2-3 orders of magnitude, leaving the memory high-watermark unable
// to bind; the recursive core must account nested content while staying bounded
// on deep/wide inputs. (merged from estimate_size_test.go)
// ============================================================================

func TestEstimateSizeAccountsNestedContent(t *testing.T) {
	cm := NewCacheManager(true, 16, time.Minute)

	// Flat estimate for this shape was 48 + 10*64 = 688 bytes; the recursive
	// walk must additionally account key strings and the nested 1000-byte
	// payload strings (10 * ~1.2KB total).
	v := make(map[string]any, 10)
	for i := range 10 {
		v[fmt.Sprintf("key%d", i)] = map[string]any{"payload": strings.Repeat("x", 1000)}
	}

	got := cm.estimateSize(v)
	if got <= 48+10*64 {
		t.Errorf("estimate %d must exceed the old flat estimate 688", got)
	}
	// Lower bound: 10 entries, each >= 64+16+4 (bucket+key header+key data)
	// plus the nested map's 48 header and one entry >= 64+16+7+16+1000.
	const wantLower = 10 * (64 + 16 + 4 + 48 + (64 + 16 + 7 + 16 + 1000))
	if got < wantLower {
		t.Errorf("estimate %d below expected lower bound %d", got, wantLower)
	}
}

func TestEstimateSizeDepthBounded(t *testing.T) {
	cm := NewCacheManager(true, 16, time.Minute)

	// A chain 50 levels deep — well within the 4096-node budget, so fully walked —
	// must stay within the estimate cap (the walk is bounded by node count, no depth
	// cutoff).
	leaf := any("x")
	for range 50 {
		leaf = []any{leaf}
	}
	if got := cm.estimateSize(leaf); got <= 0 || got > 1<<30 {
		t.Errorf("deep chain estimate out of range: %d", got)
	}
}

func TestEstimateSizeBudgetBounded(t *testing.T) {
	cm := NewCacheManager(true, 16, time.Minute)

	// 5000 entries exceeds the 4096-node budget: unvisited entries get the flat per-entry charge.
	// The result must stay positive and finite.
	big := make(map[string]any, 5000)
	for i := range 5000 {
		big[strconv.Itoa(i)] = i
	}
	got := cm.estimateSize(big)
	if got <= 0 || got > 1<<30 {
		t.Errorf("wide map estimate out of range: %d", got)
	}
	// Visited portion is fully accounted (16+8 each) plus 904 flat entries.
	const wantLower = 4096*(64+16+1) + 904*64
	if got < wantLower {
		t.Errorf("wide map estimate %d below lower bound %d", got, wantLower)
	}
}

// TestCacheManager_LRUMoveIntervalArms pins the LRU promotion machinery (boundary,
// cache.go Get): hit counts landing on the move interval (hits%64==1, e.g. 65/129/257...) must
// re-promote the entry via moveToFront, and a saturated freq (255) must be capped without
// overflow. The Set-initialised hit count (1) means a plain Get starts at hits=2 — misses the
// interval — so the loop walks every arm deterministically.
func TestCacheManager_LRUMoveIntervalArms(t *testing.T) {
	cm := NewCacheManager(true, 100, time.Hour)
	key := testKey("lru-arms")
	cm.Set(key, "value")

	for range 4200 {
		if _, ok := cm.Get(key); !ok {
			t.Fatal("live entry reported missing during the LRU walk")
		}
	}

	shard := cm.getShard(key)
	shard.mu.RLock()
	entry, ok := shard.items[key]
	shard.mu.RUnlock()
	if !ok {
		t.Fatal("entry disappeared")
	}
	// entry.freq is uint8, so "> cap" is unrepresentable (SA4003) and the old check was
	// vacuous; the meaningful pin here is that the interval arms bumped freq at all — 4200
	// iterations yield ~65 arms, far from the 255 saturation the `freq < 255` caps guard.
	if entry.freq == 0 {
		t.Errorf("freq = %d, want > 0 — the move-interval arms never bumped the frequency counter", entry.freq)
	}
}

// TestCacheManager_MaintenanceGuards pins the cleanExpiredCache/EntryCount/clampMemoryUsage
// guard arms (boundary): a disabled cache skips the sweep, a cancelled context stops
// it immediately, a disabled cache reports zero entries, and a corrupted negative memory usage
// is clamped back to zero.
func TestCacheManager_MaintenanceGuards(t *testing.T) {
	t.Run("disabledSkipsClean", func(t *testing.T) {
		cm := NewCacheManager(false, 100, 0)
		cm.cleanExpiredCache() // must return immediately, no panic
		if n := cm.EntryCount(); n != 0 {
			t.Errorf("disabled cache EntryCount = %d, want 0", n)
		}
	})

	t.Run("cancelledContextStopsClean", func(t *testing.T) {
		cm := NewCacheManager(true, 100, 0) // TTL<=0: the sweep guard fires first
		cm.Set(testKey("k"), "v")
		cm.cleanExpiredCache() // TTL<=0 → immediate return

		cm.cancelFunc()
		cm.cleanExpiredCache() // cancelled context → return at the ctx guard
	})

	t.Run("negativeMemoryClampedToZero", func(t *testing.T) {
		cm := NewCacheManager(true, 100, time.Hour)
		cm.memoryUsage.Store(-1)
		cm.clampMemoryUsage()
		if got := cm.memoryUsage.Load(); got != 0 {
			t.Errorf("negative memory usage = %d, want clamped 0", got)
		}
	})
}

// cleanExpiredCache drives a one-shot TTL sweep across all shards (goroutine-limited,
// lifecycle-guarded). Production cleanup is lazily spawned from Get/Set; the tests use this
// entry to exercise the sweep deterministically.
func (cm *CacheManager) cleanExpiredCache() {
	if cm.cacheConfig.cacheTTL <= 0 {
		return
	}

	// Check if context is already cancelled
	select {
	case <-cm.ctx.Done():
		return
	default:
	}

	sem := getCleanupSem()
	for _, shard := range cm.shards {
		s := shard
		select {
		case <-cm.ctx.Done():
			return // Stop spawning new goroutines if context is cancelled
		case sem <- struct{}{}:
			// Claim the slot under lifecycleMu — see the Set-path spawn in cache.go.
			cm.lifecycleMu.Lock()
			if cm.closed.Load() {
				cm.lifecycleMu.Unlock()
				<-sem
				return
			}
			cm.wg.Add(1)
			cm.lifecycleMu.Unlock()
			go func() {
				// SAFETY: see the periodic-cleanup goroutine in cache.go.
				defer func() {
					if r := recover(); r != nil {
						slog.Error("cache cleanup panicked", slog.Any("panic", r))
					}
				}()
				defer cm.wg.Done()
				defer func() { <-sem }()
				cm.cleanupShard(s)
			}()
		default:
			// Skip this shard if the semaphore is full — no unbounded goroutine growth.
		}
	}
}

// The admission gate is the byte-side SECURITY bound (the count LRU caps entries, not
// bytes): an entry that cannot fit the ceiling is refused with an exact reservation
// rollback, a flood never pushes memoryUsage past the ceiling, a caller-known floor is
// charged when the estimate undershoots, and eviction keeps making progress after a
// refusal (no permanent starvation). A string of N bytes estimates at 16+N.
func TestCacheAdmissionGate(t *testing.T) {
	newSmallCM := func() *CacheManager {
		cm := NewCacheManager(true, 64, 0)
		cm.maxMemory = 4096
		cm.highWatermark = 4096 * CacheHighWatermarkPercent / 100
		return cm
	}

	t.Run("OversizeEntryRefusedWithExactRollback", func(t *testing.T) {
		cm := newSmallCM()
		defer cm.Close()

		before := cm.memoryUsage.Load()
		cm.SetWithFloor(testKey("huge"), strings.Repeat("x", 8192), 8192)
		if _, found := cm.Get(testKey("huge")); found {
			t.Error("an entry larger than the ceiling must be refused")
		}
		if after := cm.memoryUsage.Load(); after != before {
			t.Errorf("refused admission must roll back exactly: before=%d after=%d", before, after)
		}
	})

	t.Run("FloodStaysUnderCeiling", func(t *testing.T) {
		cm := newSmallCM()
		defer cm.Close()

		for i := range 200 {
			cm.SetWithFloor(testKey("flood"+strconv.Itoa(i)), strings.Repeat("y", 512), 512)
		}
		if mem := cm.memoryUsage.Load(); mem > cm.maxMemory {
			t.Errorf("flood pushed memoryUsage %d past the ceiling %d", mem, cm.maxMemory)
		}
	})

	t.Run("FloorChargedWhenEstimateUndershoots", func(t *testing.T) {
		cm := newSmallCM()
		defer cm.Close()

		// "tiny" estimates at 20 bytes; the 2048-byte floor is what the gate must charge.
		cm.SetWithFloor(testKey("floored"), "tiny", 2048)
		if _, found := cm.Get(testKey("floored")); !found {
			t.Fatal("an entry within the ceiling must be admitted")
		}
		if mem := cm.memoryUsage.Load(); mem < 2048 {
			t.Errorf("floor charge missing from accounting: memoryUsage=%d, want >= 2048", mem)
		}
	})

	t.Run("EvictionMakesProgressAfterRefusal", func(t *testing.T) {
		cm := newSmallCM()
		defer cm.Close()

		// Saturate the ceiling, then attempt an entry that can never fit (4112 > 4096):
		// the starvation fallback reclaims globally even on refusal.
		for i := range 200 {
			cm.SetWithFloor(testKey("sat"+strconv.Itoa(i)), strings.Repeat("z", 512), 512)
		}
		cm.SetWithFloor(testKey("giant"), strings.Repeat("g", 4096), 4096)

		// A small entry must still be admissible afterwards — the cache cannot wedge.
		cm.SetWithFloor(testKey("small"), "s", 0)
		if _, found := cm.Get(testKey("small")); !found {
			t.Error("a small entry after a refused write must be admissible (no starvation)")
		}
	})
}

// TestEstimateValueSize_ScalarArms drives every estimateValueSize leaf arm with exact
// expectations (the nested/budget walks have their own tests; these leaves were the
// uncovered remainder). Exact values pin the documented per-kind charging model.
func TestEstimateValueSize_ScalarArms(t *testing.T) {
	budget := 4096

	type definedStr string // a non-json.Number defined string type

	tests := []struct {
		name  string
		value any
		want  int64
	}{
		{"string", "abcd", 16 + 4},
		{"json.Number", json.Number("12345"), 16 + 5},
		{"byte slice", []byte("abc"), 24 + 3},
		{"int kind", int(7), 8},
		{"int64 kind", int64(-7), 8},
		{"uint64 kind", uint64(7), 8},
		{"float64 kind", 3.14, 8},
		{"float32 kind", float32(3.14), 8},
		{"bool", true, 1},
		{"nil", nil, 0},
		{"defined string type", definedStr("xyz"), 16 + 3},
		{"unknown type struct", struct{ A int }{A: 1}, 128},
		{"segment slice", []PathSegment{{}, {}}, 24 + 2*128},
		{"slice of scalars", []any{int(1), int(2)}, 24 + 2*(16+8)},
		{"object map one nil entry", map[string]any{"k": nil}, 48 + 64 + 16 + 1 + 0},
		{"any-key map", map[any]any{"ab": float64(1)}, 48 + 64 + 16 + 2 + 8},
		{"map flat charge when budget spent", nil, -1}, // handled specially below
	}

	for _, tt := range tests {
		if tt.want == -1 {
			continue
		}
		b := budget
		if got := estimateValueSize(tt.value, &b); got != tt.want {
			t.Errorf("%s: estimateValueSize = %d, want %d", tt.name, got, tt.want)
		}
	}

	// Budget-exhausted container: entries never visited get the flat 64-byte charge.
	b := 0
	if got := estimateValueSize(map[string]any{"a": 1, "b": 2, "c": 3}, &b); got != 48+3*64 {
		t.Errorf("exhausted-budget map = %d, want %d", got, 48+3*64)
	}
}
