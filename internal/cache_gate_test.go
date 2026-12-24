package internal

// Unit tests for the Set-path memory admission gate (2026-12-24 hardening round): the
// entry-count LRU bound caps COUNT, not BYTES — the gate refuses writes whose reservation
// would push the running size estimate past maxMemory.

import (
	"strings"
	"sync"
	"testing"
	"time"
)

func newGateTestManager(t *testing.T) *CacheManager {
	t.Helper()
	cm := NewCacheManager(true, 128, time.Minute)
	t.Cleanup(func() { cm.Close() })
	return cm
}

// A full flood of distinct near-ceiling values must keep the running estimate under the
// ceiling: the per-shard watermark eviction alone could not do that (it only frees the
// receiving shard's entries).
func TestCacheSet_AdmissionGateBoundsMemory(t *testing.T) {
	cm := newGateTestManager(t)

	value := strings.Repeat("x", 8<<20) // ~8MB estimate per entry
	for i := 0; i < 40; i++ {
		cm.Set(CacheKey{Op: "get", Path: string(rune('a'+i%26)) + string(rune('a'+i/26)), JSONHash: uint64(i)}, value)
		if got := cm.memoryUsage; got > cm.maxMemory {
			t.Fatalf("memory estimate %d exceeds ceiling %d after %d inserts", got, cm.maxMemory, i+1)
		}
	}
	if got := cm.EntryCount(); got > 128 {
		t.Errorf("entry count %d exceeds the LRU bound", got)
	}
}

// A single entry larger than the whole ceiling is never cached (Get must miss).
func TestCacheSet_OversizedEntryRefused(t *testing.T) {
	cm := newGateTestManager(t)
	// Shrink the ceiling so the test allocates megabytes, not gigabytes.
	cm.maxMemory = 1 << 20
	cm.highWatermark = 1 << 19

	huge := strings.Repeat("x", 2<<20)
	key := CacheKey{Op: "get", Path: "huge", JSONHash: 1}
	cm.Set(key, huge)
	if _, ok := cm.Get(key); ok {
		t.Error("an entry larger than the memory ceiling must not be cached")
	}
	if got := cm.memoryUsage; got > cm.maxMemory {
		t.Errorf("memory estimate %d exceeds ceiling %d", got, cm.maxMemory)
	}

	small := "small"
	smallKey := CacheKey{Op: "get", Path: "small", JSONHash: 2}
	cm.Set(smallKey, small)
	if v, ok := cm.Get(smallKey); !ok || v != small {
		t.Error("normal-size entries must still be cached and served")
	}
}

// A refused oversized update drops the existing entry (memory released, no stale value
// served for a write the cache refuses to hold).
func TestCacheSet_OversizedUpdateDropsEntry(t *testing.T) {
	cm := newGateTestManager(t)
	cm.maxMemory = 1 << 20
	cm.highWatermark = 1 << 19

	key := CacheKey{Op: "get", Path: "k", JSONHash: 3}
	cm.Set(key, "tiny")
	if _, ok := cm.Get(key); !ok {
		t.Fatal("initial small value must be cached")
	}

	cm.Set(key, strings.Repeat("x", 2<<20))
	if _, ok := cm.Get(key); ok {
		t.Error("refused oversized update must drop the old entry")
	}
	if got := cm.memoryUsage; got > cm.maxMemory {
		t.Errorf("memory estimate %d exceeds ceiling %d", got, cm.maxMemory)
	}
}

// The gate must not disturb normal accounting: hits/evictions/TTL cleanup keep working.
func TestCacheSet_GateKeepsNormalBehavior(t *testing.T) {
	cm := newGateTestManager(t)

	key := CacheKey{Op: "get", Path: "k", JSONHash: 4}
	cm.Set(key, "value")
	if v, ok := cm.Get(key); !ok || v != "value" {
		t.Fatal("basic set/get broken by the gate")
	}

	// Update-in-place accounting: replace with a larger value, estimate must track it.
	cm.Set(key, strings.Repeat("y", 1<<16))
	if got := cm.memoryUsage; got < 1<<15 {
		t.Errorf("in-place update under-charged memory: %d", got)
	}
	cm.Set(key, "value")
	if got := cm.memoryUsage; got > 1<<13 {
		t.Errorf("in-place update down-grade left stale charge: %d", got)
	}

	// Delete releases the charge exactly.
	cm.Delete(key)
	if got := cm.memoryUsage; got != 0 {
		t.Errorf("Delete must release the entry charge exactly, got %d", got)
	}
	if got := cm.EntryCount(); got != 0 {
		t.Errorf("Delete must release the entry count, got %d", got)
	}
}

// Concurrent oversized floods must stay bounded (reservations race, but each rolls back
// exactly its own contribution).
func TestCacheSet_ConcurrentFloodBounded(t *testing.T) {
	cm := newGateTestManager(t)

	value := strings.Repeat("x", 4<<20)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				cm.Set(CacheKey{Op: "get", Path: "g", JSONHash: uint64(g*1000 + i)}, value)
			}
		}(g)
	}
	wg.Wait()
	if got := cm.memoryUsage; got > cm.maxMemory {
		t.Errorf("concurrent flood left memory estimate %d above ceiling %d", got, cm.maxMemory)
	}
}

// A same-size (or shrinking) update at a near-ceiling cache must be an in-place update, not a
// refusal that drops the valid entry: the gate charges UPDATES by their growth (delta), not by
// the full new size on top of the still-held old charge.
func TestCacheSet_SameSizeUpdateAtCeilingKept(t *testing.T) {
	cm := newGateTestManager(t)
	cm.maxMemory = 1 << 20
	cm.highWatermark = 1 << 19

	key := CacheKey{Op: "get", Path: "k", JSONHash: 5}
	value := strings.Repeat("x", 1<<19) // 512KB
	cm.Set(key, value)

	// Fill the cache to just under the ceiling.
	filler := strings.Repeat("y", (1<<20)-(1<<19)-1<<10)
	cm.Set(CacheKey{Op: "get", Path: "filler", JSONHash: 9}, filler)
	if got := cm.memoryUsage; got > cm.maxMemory {
		t.Fatalf("filler overflowed the ceiling: %d > %d", got, cm.maxMemory)
	}

	// Same-size update of the existing key — must NOT be rejected/dropped.
	cm.Set(key, strings.Repeat("z", 1<<19))
	v, ok := cm.Get(key)
	if !ok {
		t.Fatal("same-size update at the ceiling must keep the entry (delta accounting), got dropped")
	}
	if s, isStr := v.(string); !isStr || s[0] != 'z' {
		t.Errorf("update did not land: got %T", v)
	}
	if got := cm.memoryUsage; got > cm.maxMemory {
		t.Errorf("memory estimate %d exceeds ceiling %d after same-size update", got, cm.maxMemory)
	}

	// Shrinking update releases the difference and keeps the entry.
	cm.Set(key, "tiny")
	if _, ok := cm.Get(key); !ok {
		t.Fatal("shrinking update must keep the entry")
	}
	if got := cm.memoryUsage; got > cm.maxMemory-1<<10 {
		t.Errorf("shrinking update did not release the difference: %d", got)
	}
}

// SetWithFloor is the parse-cache entry point: the bounded size estimate charges only what
// its node budget walks, so a caller-known hard lower bound (the source document's byte
// length) must lift the charge — bulk parked past the budget otherwise defeats the
// admission gate's ceiling by orders of magnitude.
func TestCacheSetWithFloor_ChargesFloor(t *testing.T) {
	cm := newGateTestManager(t)
	key := CacheKey{Op: "parse", JSONHash: 21}

	// Floor above the estimate wins.
	cm.SetWithFloor(key, map[string]any{"a": 1, "b": "x"}, 1<<20)
	if got := cm.memoryUsage; got != 1<<20 {
		t.Fatalf("floored insert charged %d, want exactly the 1MB floor", got)
	}

	// Estimate above the floor wins (in-place update, delta accounting).
	cm.SetWithFloor(key, strings.Repeat("x", 1<<20), 1<<10)
	if got := cm.memoryUsage; got < 1<<20 || got > 1<<21 {
		t.Fatalf("estimate-above-floor update charged %d, want ~1MB", got)
	}

	// A negative floor degrades to a plain Set.
	cm.SetWithFloor(key, "tiny", -5)
	if got := cm.memoryUsage; got > 1<<10 {
		t.Fatalf("negative floor charged %d, want the tiny estimate", got)
	}

	// A floor larger than the ceiling is refused like an oversized estimate.
	cm.maxMemory = 1 << 20
	cm.highWatermark = 1 << 19
	hugeKey := CacheKey{Op: "parse", JSONHash: 22}
	cm.SetWithFloor(hugeKey, "x", 2<<20)
	if _, ok := cm.Get(hugeKey); ok {
		t.Error("a floor larger than the memory ceiling must not be cached")
	}
	if got := cm.memoryUsage; got > 1<<20 {
		t.Errorf("memory %d exceeds ceiling after floored refusal", got)
	}
}

// The starvation regression (2026-12-25 retro): the admission gate's refusal path reclaimed
// only the RECEIVING shard — a write landing on an empty shard was refused FOREVER while
// older entries stayed resident on holding shards (holding shards evict+admit and stay
// holding; empty shards never admit — an LRU inversion measured at 50/60 refusals for
// distinct large documents on a saturated cache). The fallback now drops a few globally
// oldest entries across ALL shards (one shard lock at a time) before a single re-attempt.
// Observable: each new large document must be readable IMMEDIATELY after its write (admitted
// at write time); pre-fix, writes to empty shards never landed at all. Resident count at any
// instant is bounded by the ceiling — later writes rotating out earlier ones is healthy LRU.
func TestCacheSet_GlobalReclaimPreventsStarvation(t *testing.T) {
	cm := NewCacheManager(true, 20000, time.Minute) // 32+ shards: the empty-shard shape
	t.Cleanup(func() { cm.Close() })
	// Shrink the byte ceiling so the gate binds before the count bound.
	cm.maxMemory = 8 << 20
	cm.highWatermark = 6 << 20

	value := strings.Repeat("x", 1<<20) // ~1MB charge per entry
	key := func(i int) CacheKey {
		return CacheKey{Op: "parse", JSONHash: uint64(i) * 0x9E3779B97F4A7C15, Path: "doc"}
	}

	// Wave 1: saturate the ceiling (later writes rotate earlier ones out — healthy LRU).
	for i := 0; i < 40; i++ {
		cm.SetWithFloor(key(i), value, len(value))
		if got := cm.memoryUsage; got > cm.maxMemory {
			t.Fatalf("wave 1 exceeded the ceiling: %d > %d", got, cm.maxMemory)
		}
	}

	// Wave 2: 40 NEW distinct large documents on (mostly) different shards. Pre-fix, writes
	// landing on empty shards were refused forever; post-fix each write is admitted at write
	// time via the global reclaim.
	admittedAtWrite := 0
	for i := 40; i < 80; i++ {
		cm.SetWithFloor(key(i), value, len(value))
		if got := cm.memoryUsage; got > cm.maxMemory {
			t.Fatalf("wave 2 exceeded the ceiling: %d > %d", got, cm.maxMemory)
		}
		if _, ok := cm.Get(key(i)); ok {
			admittedAtWrite++
		}
	}
	if admittedAtWrite < 35 {
		t.Fatalf("only %d/40 distinct large documents were admitted at write time — the starvation fallback is not reclaiming globally", admittedAtWrite)
	}
	if got := cm.memoryUsage; got > cm.maxMemory {
		t.Errorf("final memory %d exceeds ceiling %d", got, cm.maxMemory)
	}
}
