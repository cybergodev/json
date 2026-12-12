package internal

import (
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// P-002 concurrency stress for internal shared structures. The race detector is the primary
// oracle; assertions only pin invariants that must hold under any interleaving.
// churn notes for the removed global interners are gone with them; these tests
// target the remaining write-hot internal paths.)

// TestP002_CacheManagerTTLExpiryChurn exercises Get's RLock→Lock upgrade path (TTL-expired
// entries are re-validated after the upgrade — the TOCTOU double check), Set's periodic-cleanup
// spawn (wg.Add under the closed flag), and CleanExpiredCache, all concurrently under a 2ms TTL.
func TestP002_CacheManagerTTLExpiryChurn(t *testing.T) {
	cm := NewCacheManager(true, 512, 2*time.Millisecond)
	defer cm.Close()

	keys := make([]CacheKey, 64)
	for i := range keys {
		keys[i] = CacheKey{Op: "get", JSONHash: uint64(i), Path: "k" + strconv.Itoa(i)}
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup

	wg.Add(1)
	go func() { // writer: refreshes entries and triggers periodic cleanup
		defer wg.Done()
		for {
			for _, k := range keys {
				select {
				case <-stop:
					return
				default:
				}
				cm.Set(k, k.Path)
			}
		}
	}()

	wg.Add(1)
	go func() { // reader: hits, expiries, and the lock-upgrade double-check
		defer wg.Done()
		for {
			for _, k := range keys {
				select {
				case <-stop:
					return
				default:
				}
				if v, ok := cm.Get(k); ok && v.(string) != k.Path {
					t.Errorf("Get(%q) = %v; want %q", k.Path, v, k.Path)
					return
				}
			}
		}
	}()

	wg.Add(1)
	go func() { // deleter + explicit shard cleanups
		defer wg.Done()
		i := 0
		for {
			select {
			case <-stop:
				return
			default:
			}
			cm.Delete(keys[i%len(keys)])
			cm.cleanExpiredCache()
			i++
		}
	}()

	time.Sleep(40 * time.Millisecond)
	close(stop)
	wg.Wait()
}

// TestP002_ParsePathEvictChurn drives the process-wide path-segment cache past pathCacheMaxSize
// (10,000) from concurrent goroutines, racing setCachedPathSegments, evictPathCacheEntries,
// and hot-key reads. Afterwards the size counter must be non-negative and within one eviction
// slack of the limit, and a hot path must still parse correctly.
func TestP002_ParsePathEvictChurn(t *testing.T) {
	hot := "user.profile.name"
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := range 1400 {
				path := fmt.Sprintf("g%d.n%d.arr[%d].tail", g, i, i%7)
				if _, err := ParsePath(path); err != nil {
					t.Errorf("ParsePath(%q): %v", path, err)
					return
				}
				if _, err := ParsePath(hot); err != nil {
					t.Errorf("ParsePath(hot): %v", err)
					return
				}
			}
		}(g)
	}
	wg.Wait()

	size := atomic.LoadInt64(&pathCacheSize)
	if size < 0 || size > pathCacheMaxSize+64 {
		t.Fatalf("pathCacheSize = %d after churn; want [0, %d]", size, pathCacheMaxSize+64)
	}
	segs, err := ParsePath(hot)
	if err != nil || len(segs) != 3 {
		t.Fatalf("ParsePath(hot) = %v, %v; want 3 segments, <nil>", segs, err)
	}
}

// TestP002_MetricsCollectorResetChurn races RecordOperation/RecordError/ GetMetrics
// against Reset: Reset replaces errorsByType (a sync.Map field) and startTime under errorsMu,
// while RecordError holds RLock and GetMetrics reads the multi-word time.Time under RLock —
// the torn-read fix's exact interleaving.
func TestP002_MetricsCollectorResetChurn(t *testing.T) {
	mc := NewMetricsCollector()
	stop := make(chan struct{})
	var wg sync.WaitGroup

	for w := range 3 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				mc.RecordOperation(time.Duration(i%100)*time.Microsecond, i%4 != 0, 64)
				mc.RecordError("e" + strconv.Itoa(w))
			}
		}(w)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = mc.GetMetrics()
			mc.Reset()
		}
	}()

	time.Sleep(30 * time.Millisecond)
	close(stop)
	wg.Wait()
	_ = mc.GetMetrics() // final read must not panic
}

// TestP002_CompiledPathCacheChurn races CompiledPathCache.Get (compile + FIFO insert +
// clone-on-return, driving eviction past the 64-entry cap) against Clear (full map replacement +
// ring reset). Plain-run-safe: fixed loop counts, no sleeps. The race detector is the oracle;
// at quiescence the FIFO cap must hold exactly and the cache must still serve.
func TestP002_CompiledPathCacheChurn(t *testing.T) {
	cache := NewCompiledPathCache(64)

	paths := make([]string, 0, 96)
	for i := range 96 {
		paths = append(paths, fmt.Sprintf("user.profile.items[%d].name", i))
	}

	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := range 200 {
				p := paths[(w*7+i)%len(paths)]
				cp, err := cache.Get(p)
				if err != nil {
					t.Errorf("Get(%q): %v", p, err)
					return
				}
				if cp.Len() != 5 { // user / profile / items / [i] / name
					t.Errorf("Get(%q).Len() = %d, want 5", p, cp.Len())
					cp.Release()
					return
				}
				cp.Release()
			}
		}(w)
	}
	for range 2 { // clearers race the getters (map replacement + ring reset)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				cache.Clear()
			}
		}()
	}
	wg.Wait()

	if got := cache.Size(); got > 64 {
		t.Fatalf("Size() = %d after churn, want <= 64 (FIFO cap)", got)
	}
	cp, err := cache.Get(paths[0])
	if err != nil {
		t.Fatalf("post-churn Get: %v", err)
	}
	cp.Release()
}
