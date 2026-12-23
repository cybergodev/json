package json

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Benchmarks for the config-processor-cache handout path (SSP-002 residual window #1 fix).
// Baseline must be captured BEFORE the lease change and re-run after it; the constraint is
// performance degradation <= 5%.

// BenchmarkProcessorForCfgHandout measures the raw getProcessorWithConfig fast path
// (cache hit, no operation). NOTE: after the lease change each iteration holds a lease
// for the loop's lifetime (released only at benchmark end is NOT done here — the cached
// processor's lease count grows with b.N, which is harmless: the processor is never
// retired and int64 does not overflow). It isolates handout-side cost.
func BenchmarkProcessorForCfgHandout(b *testing.B) {
	cfg := DefaultConfig()
	cfg.EnableCache = false
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p, err := getProcessorWithConfig(cfg)
		if err != nil {
			b.Fatal(err)
		}
		_ = p
	}
}

// BenchmarkCompareJSONWithCfg measures a full user-visible operation that flows through
// the cfg handout path (getProcessorWithConfig -> op -> release). This is the honest
// end-to-end cost comparison point before/after the lease change.
func BenchmarkCompareJSONWithCfg(b *testing.B) {
	cfg := DefaultConfig()
	cfg.MaxJSONSize = 1 << 20
	doc := `{"name":"alice","age":30,"tags":["a","b"],"nested":{"x":1}}`
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := CompareJSON(doc, doc, cfg); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkStreamJSONLWithCfg measures the JSONL cfg path (processorForCfg -> StreamJSONL),
// the largest family of lease call sites.
func BenchmarkStreamJSONLWithCfg(b *testing.B) {
	cfg := DefaultConfig()
	cfg.JSONLContinueOnErr = false
	line := `{"id":1,"name":"x"}`
	data := strings.Repeat(line+"\n", 100)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reader := strings.NewReader(data)
		if err := StreamJSONL(reader, func(_ int, _ *IterableValue) error { return nil }, cfg); err != nil {
			b.Fatal(err)
		}
	}
}

// ============================================================================
// CONFIG-CACHE LEASE TESTS (SSP-002 residual window #1 fix)
// ============================================================================

// TestLeaseHandoutAcquiresAndReleasesLease verifies the fast-path handout registers a
// lease (visible to retire decisions) and the release drops it to zero.
func TestLeaseHandoutAcquiresAndReleasesLease(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxCacheSize = 41001 // unique config for this test

	p, err := getProcessorWithConfig(cfg)
	if err != nil {
		t.Fatalf("getProcessorWithConfig: %v", err)
	}
	if !p.cacheLeased {
		t.Error("cache handout must mark the processor cacheLeased")
	}
	if n := p.leaseCount.Load(); n != 1 {
		t.Errorf("leaseCount after handout = %d, want 1", n)
	}

	releaseProcessorLease(p)
	if n := p.leaseCount.Load(); n != 0 {
		t.Errorf("leaseCount after release = %d, want 0", n)
	}

	// Clean the cache entry so other suites start fresh.
	configProcessorCache.Delete(hashConfig(cfg))
	_ = p.Close()
}

// TestLeaseBlocksRetirementClose verifies the fix itself: retiring a processor with a
// live lease must NOT close it; the release then performs the deferred close.
func TestLeaseBlocksRetirementClose(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxCacheSize = 41002 // unique config for this test

	p, err := getProcessorWithConfig(cfg)
	if err != nil {
		t.Fatalf("getProcessorWithConfig: %v", err)
	}

	// Simulate eviction: delete from cache, then retire (the real eviction order).
	cacheKey := hashConfig(cfg)
	configProcessorCache.Delete(cacheKey)
	retireOrCloseCacheProcessor(p)

	if !p.retiredByEviction.Load() {
		t.Error("retire with live lease must set retiredByEviction")
	}
	if p.IsClosed() {
		t.Fatal("retired processor with a live lease must stay operational")
	}

	// The processor remains fully usable while retired (this is the window-#1 fix).
	if v, err := p.Get(`{"a":123}`, "a"); err != nil || v != float64(123) {
		t.Errorf("Get on retired processor: v=%v err=%v", v, err)
	}

	releaseProcessorLease(p)
	waitForClosed(t, p, 2*time.Second)
}

// TestRetireWithoutLeaseClosesImmediately verifies a retired processor with zero
// leases closes right away (the common no-churn path keeps prompt release).
func TestRetireWithoutLeaseClosesImmediately(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxCacheSize = 41003 // unique config for this test

	p, err := getProcessorWithConfig(cfg)
	if err != nil {
		t.Fatalf("getProcessorWithConfig: %v", err)
	}
	releaseProcessorLease(p)

	cacheKey := hashConfig(cfg)
	configProcessorCache.Delete(cacheKey)
	retireOrCloseCacheProcessor(p)

	if p.retiredByEviction.Load() {
		t.Error("retire with zero leases must close immediately, not retire")
	}
	waitForClosed(t, p, 2*time.Second)
}

// TestReleaseProcessorLeaseNoopOnNonCacheProcessor verifies releases are inert for
// processors that never came from the config cache (default / user-created).
func TestReleaseProcessorLeaseNoopOnNonCacheProcessor(t *testing.T) {
	userP, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = userP.Close() }()
	if userP.cacheLeased {
		t.Error("user-created processor must not be marked cacheLeased")
	}
	releaseProcessorLease(userP) // must not panic or change counters
	if n := userP.leaseCount.Load(); n != 0 {
		t.Errorf("user processor leaseCount = %d, want 0 (release must be a no-op)", n)
	}

	if def := getDefaultProcessor(); def != nil {
		releaseProcessorLease(def)
		if n := def.leaseCount.Load(); n != 0 {
			t.Errorf("default processor leaseCount = %d, want 0 (release must be a no-op)", n)
		}
	}
}

// TestLeaseFallbackClosesAfterDelay verifies the leak-proof backstop: a retired
// processor whose lease is never released still closes after evictionLeaseFallbackDelay.
func TestLeaseFallbackClosesAfterDelay(t *testing.T) {
	origDelay := evictionLeaseFallbackDelay
	evictionLeaseFallbackDelay = 100 * time.Millisecond
	t.Cleanup(func() { evictionLeaseFallbackDelay = origDelay })

	cfg := DefaultConfig()
	cfg.MaxCacheSize = 41004 // unique config for this test

	p, err := getProcessorWithConfig(cfg)
	if err != nil {
		t.Fatalf("getProcessorWithConfig: %v", err)
	}
	// NOTE: deliberately no release — the fallback timer must cover the "missed
	// release" failure mode of a future call site.
	cacheKey := hashConfig(cfg)
	configProcessorCache.Delete(cacheKey)
	retireOrCloseCacheProcessor(p)

	if p.IsClosed() {
		t.Fatal("retired processor with a live lease must not close before the fallback fires")
	}
	waitForClosed(t, p, 3*time.Second)
}

// TestConfigCacheLeaseNoSpuriousClosedStorm hammers the exact window the fix closes:
// churners force constant eviction (200 distinct configs > the 64-entry cache limit)
// while callers run real operations through the leased handout sites. The contract
// under test: NO call observes ErrProcessorClosed.
func TestConfigCacheLeaseNoSpuriousClosedStorm(t *testing.T) {
	if testing.Short() {
		t.Skip("stress test skipped in short mode")
	}

	const (
		distinctConfigs = 200 // > configProcessorCacheLimit: forces constant eviction
		churners        = 4
		callers         = 6
		runDuration     = 3 * time.Second
	)

	cfgs := make([]Config, distinctConfigs)
	for i := range cfgs {
		cfgs[i] = DefaultConfig()
		cfgs[i].MaxCacheSize = 20000 + i // distinct cache keys
	}

	var sawSpuriousClosed atomic.Bool
	var wg sync.WaitGroup
	done := make(chan struct{})

	// Churners: fill and evict the cache continuously.
	for range churners {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				for i := range cfgs {
					p, err := getProcessorWithConfig(cfgs[i])
					if err != nil {
						continue
					}
					releaseProcessorLease(p)
				}
			}
		}()
	}

	// Callers: run real ops through leased handout sites.
	doc := `{"name":"alice","age":30,"tags":["a","b"]}`
	jsonl := strings.Repeat(`{"id":1,"v":2}`+"\n", 20)
	deadline := time.Now().Add(runDuration)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(deadline) {
				if _, err := CompareJSON(doc, doc, cfgs[0]); err != nil && errors.Is(err, ErrProcessorClosed) {
					sawSpuriousClosed.Store(true)
					return
				}
				if _, err := ParseJSONL([]byte(jsonl), cfgs[1]); err != nil && errors.Is(err, ErrProcessorClosed) {
					sawSpuriousClosed.Store(true)
					return
				}
				if err := StreamJSONL(strings.NewReader(jsonl), func(_ int, _ *IterableValue) error {
					return nil
				}, cfgs[2]); err != nil && errors.Is(err, ErrProcessorClosed) {
					sawSpuriousClosed.Store(true)
					return
				}
			}
		}()
	}

	time.Sleep(runDuration + 500*time.Millisecond)
	close(done)
	wg.Wait()

	if sawSpuriousClosed.Load() {
		t.Error("spurious ErrProcessorClosed observed under eviction storm (SSP-002 window #1 regression)")
	}
}

// BenchmarkLeasePrimitiveCost isolates the exact operations the lease protocol adds to
// a cfg-path handout + release: one uncontended RWMutex RLock/RUnlock and two atomic
// counter ops (handout Add + release Add), against the bare-load loop the pre-lease
// handout performed. Additive cost estimate for the <=5% regression constraint.
func BenchmarkLeasePrimitiveCost(b *testing.B) {
	var mu sync.RWMutex
	var counter atomic.Int64
	b.Run("BareLoad", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _ = configProcessorCache.Load(uint64(i))
		}
	})
	b.Run("LoadPlusLease", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			mu.RLock()
			if cached, ok := configProcessorCache.Load(uint64(i)); ok {
				counter.Add(1)
				_ = cached
			}
			mu.RUnlock()
			counter.Add(-1)
		}
	})
}

// waitForClosed polls until p reports closed or the timeout elapses (async closes are
// goroutine-driven, so closure is eventually-consistent from the test's view).
func waitForClosed(t *testing.T, p *Processor, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if p.IsClosed() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("processor not closed within %v", timeout)
}
