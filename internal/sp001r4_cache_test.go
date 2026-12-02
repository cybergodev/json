package internal

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

// SP-001 round 4 (Group W): DeleteByJSONHash shared-mode probe.
//
// The mutation invalidation sweep write-locked every shard per call while a
// document's entries occupy 0-2 of the 32 default shards
// (bench/sp001r3/mutex-F3.prof: 55.9% of Concurrent_GetSetMixed mutex delay).
// The probe replaces the unconditional write lock with an RLock bucket check;
// these benchmarks/tests rule keep-vs-revert per the round protocol:
// in-process A/B pairs (legacy leg = retired shape) and a survivor-set
// equivalence test.

// deleteByJSONHashLegacy mirrors the retired production shape byte-for-byte
// (write lock on every shard, indexRemoveHash inside). A/B legacy leg only —
// NOT a production code path.
func deleteByJSONHashLegacy(cm *CacheManager, jsonHash uint64) {
	if !cm.cacheConfig.enableCache {
		return
	}
	if atomic.LoadInt64(&cm.entryCount) == 0 {
		return
	}
	for _, shard := range cm.shards {
		shard.mu.Lock()
		for _, entry := range shard.indexRemoveHash(jsonHash) {
			cm.decMemoryUsage(int64(entry.size))
			delete(shard.items, entry.key)
			shard.unlink(entry)
			shard.size--
			atomic.AddInt64(&cm.entryCount, -1)
			if cm.entryPool != nil {
				entry.reset()
				cm.entryPool.Put(entry)
			}
		}
		shard.mu.Unlock()
	}
}

// populateSP001R4 inserts docs×perDoc entries (hash = docIndex+1000, paths
// p0..pN), the canonical Get(sameDoc, manyPaths) population.
func populateSP001R4(cm *CacheManager, docs, perDoc int) {
	for d := 0; d < docs; d++ {
		for i := 0; i < perDoc; i++ {
			key := CacheKey{Op: "get", JSONHash: uint64(d + 1000), Path: fmt.Sprintf("p%d", i)}
			cm.Set(key, d)
		}
	}
}

// BenchmarkDeleteByJSONHash_NoMatch_AB — the dominant churn shape: a fully
// populated cache, sweep target holds NO entries (the mutating document's
// entries were removed by the previous sweep). Legacy leg write-locks every
// shard; production leg probes shared-mode and write-locks none.
func BenchmarkDeleteByJSONHash_NoMatch_AB(b *testing.B) {
	benchmarkDeleteByJSONHashSweep(b, "legacy", func(cm *CacheManager, h uint64) {
		deleteByJSONHashLegacy(cm, h)
	})
	benchmarkDeleteByJSONHashSweep(b, "probe", func(cm *CacheManager, h uint64) {
		cm.DeleteByJSONHash(h)
	})
}

// BenchmarkDeleteByJSONHash_Match_AB — sweep target holds 2 entries (Get ran
// between mutations); each iteration removes them and restores the population
// (identical restoration cost in both legs).
func BenchmarkDeleteByJSONHash_Match_AB(b *testing.B) {
	benchmarkDeleteByJSONHashRestore(b, "legacy", func(cm *CacheManager, h uint64) {
		deleteByJSONHashLegacy(cm, h)
	})
	benchmarkDeleteByJSONHashRestore(b, "probe", func(cm *CacheManager, h uint64) {
		cm.DeleteByJSONHash(h)
	})
}

func benchmarkDeleteByJSONHashSweep(b *testing.B, name string, sweep func(*CacheManager, uint64)) {
	b.Run(name, func(b *testing.B) {
		cm := NewCacheManager(true, 256, 0)
		defer cm.Close()
		populateSP001R4(cm, 32, 2)

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			// Rotating hash never collides with the population (1000..1031)
			sweep(cm, uint64(i%1000))
		}
		b.StopTimer()

		if got := cm.EntryCount(); got != int64(64) {
			b.Fatalf("steady state broken: entryCount=%d, want 64", got)
		}
	})
}

func benchmarkDeleteByJSONHashRestore(b *testing.B, name string, sweep func(*CacheManager, uint64)) {
	b.Run(name, func(b *testing.B) {
		cm := NewCacheManager(true, 256, 0)
		defer cm.Close()
		populateSP001R4(cm, 32, 2)

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			h := uint64(i % 32)
			sweep(cm, h+1000)
			// Restore the swept doc's 2 entries (identical in both legs)
			for p := 0; p < 2; p++ {
				cm.Set(CacheKey{Op: "get", JSONHash: h + 1000, Path: fmt.Sprintf("p%d", p)}, int(h))
			}
		}
		b.StopTimer()

		// Every swept doc was restored inline, so the population must be whole.
		if got := cm.EntryCount(); got != int64(64) {
			b.Fatalf("steady state broken: entryCount=%d, want 64", got)
		}
	})
}

// TestSP001R4_ProbeEquivalence pins single-threaded semantics: with identical
// populations, the probe sweep and the legacy sweep must leave byte-equal
// survivor sets — survivors (by full CacheKey), entryCount, memoryUsage — and
// hold the index invariant. Covers both the probe-miss (no entries) and
// probe-hit (entries swept) paths.
func TestSP001R4_ProbeEquivalence(t *testing.T) {
	populate := func() *CacheManager {
		cm := NewCacheManager(true, 256, 0)
		t.Cleanup(func() { cm.Close() })
		// 20 docs × 3 entries (mixed ops exercise the op-mixing shard spread)
		for d := 0; d < 20; d++ {
			h := uint64(5000 + d)
			cm.Set(CacheKey{Op: "get", JSONHash: h, Path: "a"}, d)
			cm.Set(CacheKey{Op: "get", JSONHash: h, Path: "b"}, d)
			cm.Set(CacheKey{Op: "parse", JSONHash: h, Path: ""}, d)
		}
		return cm
	}

	survivors := func(cm *CacheManager) map[CacheKey]bool {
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

	// Hashes: one absent from the cache, one present — both probe paths.
	for _, target := range []uint64{4999, 5010} {
		legacyCM := populate()
		probeCM := populate()

		deleteByJSONHashLegacy(legacyCM, target)
		probeCM.DeleteByJSONHash(target)

		ls, ps := survivors(legacyCM), survivors(probeCM)
		if len(ls) != len(ps) {
			t.Fatalf("hash %d: survivor count legacy=%d probe=%d", target, len(ls), len(ps))
		}
		for k := range ls {
			if _, ok := ps[k]; !ok {
				t.Fatalf("hash %d: key %v survived legacy but not probe", target, k)
			}
		}
		if legacyCM.EntryCount() != probeCM.EntryCount() {
			t.Fatalf("hash %d: entryCount legacy=%d probe=%d", target, legacyCM.EntryCount(), probeCM.EntryCount())
		}
		if atomic.LoadInt64(&legacyCM.memoryUsage) != atomic.LoadInt64(&probeCM.memoryUsage) {
			t.Fatalf("hash %d: memoryUsage legacy=%d probe=%d", target, legacyCM.memoryUsage, probeCM.memoryUsage)
		}
		assertJSONHashIndexInvariant(t, legacyCM)
		assertJSONHashIndexInvariant(t, probeCM)
	}

	// Probe-miss on a fully populated cache must remove nothing.
	untouched := populate()
	before := untouched.EntryCount()
	untouched.DeleteByJSONHash(999999)
	if untouched.EntryCount() != before {
		t.Fatalf("no-match sweep changed entryCount: %d -> %d", before, untouched.EntryCount())
	}
	assertJSONHashIndexInvariant(t, untouched)
}

// TestSP001R4_ProbeConcurrentSurvival stresses the probe under racing fills:
// workers insert entries for a rotating doc hash while sweepers invalidate the
// same hashes. At quiescence the index invariant must hold and any surviving
// entry must be exact for its key (content-addressed — survivors are memory
// retention, never wrong reads).
func TestSP001R4_ProbeConcurrentSurvival(t *testing.T) {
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

	// Run long enough to interleave probes with fills, then stop and drain.
	for i := 0; i < 50000; i++ {
		cm.DeleteByJSONHash(uint64(7000 + i%docs))
	}
	close(stop)
	wg.Wait()

	assertJSONHashIndexInvariant(t, cm)
}
