package json

// Processor lifecycle internals: active-op draining, deferred teardown, hook snapshotting
// and logger wiring. Created (section from coverage_gaps_test.go;
// concurrency_test.go and resource_leak_test.go fold in next).

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cybergodev/json/internal"
)

// ============================================================================
// Lifecycle internals (folded from coverage_gaps_test.go)
// ============================================================================
// -----------------------------------------------------------------------------
// Processor lifecycle gaps (processor_lifecycle.go)
// -----------------------------------------------------------------------------

// TestWaitForActiveOpsPaths covers both waitForActiveOps exits directly:
// immediate success with no active ops, and the timeout elapse.
func TestWaitForActiveOpsPaths(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	if !p.waitForActiveOps(time.Second) {
		t.Error("no active ops: expected immediate true")
	}

	atomic.AddInt64(&p.activeOps, 1)
	start := time.Now()
	if p.waitForActiveOps(20 * time.Millisecond) {
		t.Error("active op held: expected timeout false")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("waitForActiveOps ignored its timeout (took %v)", elapsed)
	}
	atomic.AddInt64(&p.activeOps, -1)
	if !p.waitForActiveOps(time.Second) {
		t.Error("after release: expected true")
	}
}

// TestFinishDeferredTeardownOnceGuard verifies the deferred-teardown path is guarded
// by sync.Once: calling it after a normal Close is a safe no-op.
func TestFinishDeferredTeardownOnceGuard(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	p.finishDeferredTeardown() // must not panic or double-release
	p.finishDeferredTeardown()
	if !p.IsClosed() {
		t.Error("processor must remain closed after deferred teardown")
	}
}

// TestSnapshotHooksLifecycle covers snapshotHooks across the nil-receiver, no-hooks, hooked,
// and post-Close states, hooksForOptions merging of per-call cfg.Hooks with installed hooks,
// and — folded from TestHooksClearedOnClose (consolidation) — the Close-time contract
// that nils the hooks slice so hook closure references become collectable.
func TestSnapshotHooksLifecycle(t *testing.T) {
	var nilP *Processor
	if nilP.snapshotHooks() != nil {
		t.Error("nil receiver snapshotHooks must return nil")
	}

	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close() // idempotent: the test closes explicitly below

	if p.snapshotHooks() != nil {
		t.Error("no hooks installed: snapshot must be nil")
	}

	// Hooks capturing a large closure: AddHook must accumulate all of them and the snapshot must
	// see the full chain.
	const closureHooks = 10
	largeData := make([]byte, 1024*1024) // 1MB per closure capture
	for i := 0; i < closureHooks; i++ {
		p.AddHook(&testClosureHook{data: largeData})
	}
	p.hooksMu.Lock()
	hookCount := len(p.hooks)
	p.hooksMu.Unlock()
	if hookCount != closureHooks {
		t.Fatalf("AddHook accumulation: got %d hooks, want %d", hookCount, closureHooks)
	}

	hc := p.snapshotHooks()
	if len(hc) != closureHooks {
		t.Fatalf("snapshot len = %d, want %d", len(hc), closureHooks)
	}

	// hooksForOptions: nil options → processor chain only.
	if got := len(p.hooksForOptions(nil)); got != closureHooks {
		t.Errorf("hooksForOptions(nil) len = %d, want %d", got, closureHooks)
	}
	// Per-call hooks are appended after processor hooks.
	perCall := &Config{Hooks: []Hook{&HookFunc{}}}
	merged := p.hooksForOptions(perCall)
	if len(merged) != closureHooks+1 {
		t.Errorf("hooksForOptions(perCall) len = %d, want %d", len(merged), closureHooks+1)
	}

	// Close must nil the hooks (not just empty them): the slice header itself
	// is the last reference to the captured 1MB buffers, so nil'ing it is what
	// releases the closures for GC (Fix #4 / former TestHooksClearedOnClose).
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	p.hooksMu.Lock()
	hooksAfter := p.hooks
	p.hooksMu.Unlock()
	if hooksAfter != nil {
		t.Errorf("post-Close p.hooks must be nil (release closure references), got %d hooks", len(hooksAfter))
	}
	if p.snapshotHooks() != nil {
		t.Error("post-Close snapshot must be nil")
	}
}

// TestSetLoggerWiring covers both SetLogger branches (nil → default, custom →
// stored) by capturing output through a text handler.
func TestSetLoggerWiring(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	var buf bytes.Buffer
	p.SetLogger(slog.New(slog.NewTextHandler(&buf, nil)))
	p.getLogger().Info("greeting")
	if out := buf.String(); !strings.Contains(out, "greeting") || !strings.Contains(out, "json-processor") {
		t.Errorf("custom logger output missing msg/component: %q", out)
	}

	buf.Reset()
	p.SetLogger(nil) // nil restores the default logger
	p.getLogger().Info("dropped")
	if buf.Len() != 0 {
		t.Errorf("nil SetLogger must detach the custom logger, but buffer got %q", buf.String())
	}
}

// ============================================================================
// P-002 churn / the re-gate contract pool tests (folded from concurrency_test.go)
// ============================================================================
// P-002 concurrency-audit regression tests.
//
// F1 under review: cachedMaxPatternLen (security.go) is a lock-free cached maximum pattern length
// that the rolling-window scanner uses for its overlap (scanWithRollingWindow: overlapSize =
// maxDangerousPatternLen() + 8). The pre-fix code invalidated the cache with a bare atomic.Store
// in the public register/unregister wrappers while recomputeMaxPatternLen read the registry
// and published its result WITHOUT the registry lock — a last-writer-wins race where a recompute
// that read a pre-registration snapshot could overwrite a newer invalidation with a stale,
// smaller length. Until the next registry event, the overlap was too small
// for a globally-registered long pattern, reopening the window-boundary straddle gap fixed
// in hardening round 6.
//
// The fix serializes both sides through the registry RWMutex: Add/Remove/Clear invalidate
// while holding the write lock, and recompute reads + stores under the read lock.

// TestRecomputeSerializedWithRegistryWrites deterministically verifies the fix mechanism:
// recomputeMaxPatternLen must acquire the registry read lock, so while a writer holds
// globalPatternRegistry.mu (exactly what add does during RegisterDangerousPattern), a concurrent
// recompute cannot run to completion and publish a result computed from a snapshot taken
// before the write.
//
// The pre-fix recompute took no lock, completed immediately, and failed this test —
// which is precisely the interleaving that let a stale length overwrite a fresh invalidation.
func TestRecomputeSerializedWithRegistryWrites(t *testing.T) {
	const patLen = 200
	longPattern := DangerousPattern{
		Pattern: "p002_serialize" + strings.Repeat("x", patLen),
		Name:    "P-002 serialization probe",
		Level:   PatternLevelCritical,
	}
	RegisterDangerousPattern(longPattern)
	defer UnregisterDangerousPattern(longPattern.Pattern)

	// Reset the cache so the concurrent recompute below cannot be satisfied
	// by a previously cached value.
	atomic.StoreInt64(&cachedMaxPatternLen, 0)

	done := make(chan int, 1)

	// Simulate Add() mid-mutation: hold the registry write lock.
	globalPatternRegistry.mu.Lock()
	go func() { done <- recomputeMaxPatternLen() }()

	select {
	case <-done:
		// Release the write lock BEFORE failing so later tests in the package
		// are not deadlocked behind this one's fatal path.
		globalPatternRegistry.mu.Unlock()
		t.Fatal("recomputeMaxPatternLen completed while the registry write lock was held — " +
			"its result is not serialized against registration, so a stale length can " +
			"overwrite a newer invalidation (P-002 F1)")
	case <-time.After(50 * time.Millisecond):
		// Blocked on the read lock, as required.
	}

	globalPatternRegistry.mu.Unlock()

	select {
	case got := <-done:
		if got < len(longPattern.Pattern) {
			t.Fatalf("recomputed max pattern length = %d, want >= %d (registered pattern visible after lock release)",
				got, len(longPattern.Pattern))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("recomputeMaxPatternLen did not finish after the write lock was released")
	}
}

// TestPatternLenCacheConcurrentChurn exercises the invalidation/recompute pair
// under concurrent load. The race detector (run with -race) validates the lock discipline;
// the post-churn assertion pins the observable contract: once registration activity has settled,
// the cached length must cover the registered pattern.
func TestPatternLenCacheConcurrentChurn(t *testing.T) {
	const patLen = 150
	pattern := DangerousPattern{
		Pattern: "p002_churn" + strings.Repeat("y", patLen),
		Name:    "P-002 churn probe",
		Level:   PatternLevelCritical,
	}
	RegisterDangerousPattern(pattern)
	defer UnregisterDangerousPattern(pattern.Pattern)

	const readers = 4
	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Readers keep maxDangerousPatternLen() hot, forcing recomputes after each invalidation.
	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = maxDangerousPatternLen()
			}
		}()
	}

	// Churner invalidates via repeated register/unregister cycles.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 2000 {
			UnregisterDangerousPattern(pattern.Pattern)
			RegisterDangerousPattern(pattern)
		}
		// Leave the pattern registered.
		RegisterDangerousPattern(pattern)
	}()

	// Wait specifically for the churner by letting all goroutines observe stop
	// only after churn completes: close stop, then wg.Wait covers everyone.
	// The churner's final Register is its last statement, so after wg.Wait()
	// the registry holds the pattern and the cache holds either 0 (invalidated)
	// or a value >= patLen.
	close(stop)
	wg.Wait()

	if got := maxDangerousPatternLen(); got < len(pattern.Pattern) {
		t.Fatalf("post-churn maxDangerousPatternLen() = %d, want >= %d", got, len(pattern.Pattern))
	}
}

// ----------------------------------------------------------------------------- P-002 round 2:
// concurrency stress for shared surfaces whose safety was established by code review but lacked
// dedicated concurrent coverage. The race detector is the primary oracle; functional assertions
// only pin contracts that must hold under any interleaving.
// -----------------------------------------------------------------------------

// TestConfigProcessorCacheChurn drives getProcessorWithConfig across MORE
// distinct configs than the cache limit (64), so concurrent calls interleave
// LoadOrStore insertion, stale-entry CompareAndSwap/CompareAndDelete,
// maybeEvictConfigCache, and asyncCloseProcessor of evicted instances.
//
// An evicted-and-closed processor may legitimately surface in a caller's hand
// (eviction protects only the caller's own key — see maybeEvictConfigCache);
// ErrProcessorClosed on the functional probe is therefore tolerated and simply
// proves eviction ran.
func TestConfigProcessorCacheChurn(t *testing.T) {
	const distinctConfigs = 80 // > configProcessorCacheLimit (64) to force eviction
	const callsPerGoroutine = 20

	cfgs := make([]Config, distinctConfigs)
	for i := range cfgs {
		cfgs[i] = DefaultConfig()
		cfgs[i].MaxCacheSize = 9000 + i
	}

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := range callsPerGoroutine {
				idx := (g*callsPerGoroutine + i) % distinctConfigs
				p, err := getProcessorWithConfig(cfgs[idx])
				if err != nil {
					t.Errorf("getProcessorWithConfig(config %d): %v", idx, err)
					return
				}
				releaseProcessorLease(p)
				if _, err := p.Get(`{"ok":true}`, "ok"); err != nil && !errors.Is(err, ErrProcessorClosed) {
					t.Errorf("Get via cached processor %d: %v", idx, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

// TestGlobalProcessorLifecycleChurn races package-level operations
// against SetGlobalProcessor and ShutdownGlobalProcessor. Individual calls may
// fail transiently (ErrProcessorClosed / ErrConcurrencyLimit / nil-processor
// fallback) — that is the documented churn behavior; the assertions are: no
// panic, and package-level calls recover once churn settles.
func TestGlobalProcessorLifecycleChurn(t *testing.T) {
	done := make(chan struct{})
	var wg sync.WaitGroup

	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				_, _ = Get(`{"a":1}`, "a")
				_, _ = Set(`{"a":1}`, "a", 2)
			}
		}()
	}

	for range 6 {
		p, err := New(DefaultConfig())
		if err != nil {
			close(done)
			wg.Wait()
			t.Fatalf("New(DefaultConfig()): %v", err)
		}
		SetGlobalProcessor(p)
	}
	close(done)
	wg.Wait()

	ShutdownGlobalProcessor()

	// Post-churn contract: a fresh default processor is created on demand.
	v, err := Get(`{"k":"v"}`, "k")
	if err != nil || v != "v" {
		t.Fatalf("post-churn Get = %v, %v; want \"v\", <nil>", v, err)
	}
}

// TestValidateCacheCloseChurn hammers a single processor's validation
// cache (lookup read path, store lazy creation, LRU eviction) while Close()
// runs concurrently: securityValidator.Close() calls validationCache.disable()
// under the write lock against in-flight validations, and Processor.Close
// drains governed ops under the same churn.
func TestValidateCacheCloseChurn(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatalf("New(DefaultConfig()): %v", err)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	for w := range 6 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; !stop.Load(); i++ {
				doc := fmt.Sprintf(`{"w%d":%d,"pad":"%s"}`, w, i%50, strings.Repeat("p", 16))
				if _, err := p.Get(doc, fmt.Sprintf("w%d", w)); err != nil &&
					!errors.Is(err, ErrProcessorClosed) {
					t.Errorf("worker %d Get: %v", w, err)
					return
				}
			}
		}(w)
	}

	// Let the workers warm the validation cache, then close mid-flight.
	time.Sleep(2 * time.Millisecond)
	_ = p.Close()
	stop.Store(true)
	wg.Wait()
}

// stays race-clean under -race.
func TestPreParseSharedTreeContract(t *testing.T) {
	const src = `{"user":{"name":"Alice","roles":["a","b"]},"n":1}`

	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	parsed, err := p.PreParse(src)
	if err != nil {
		t.Fatalf("PreParse: %v", err)
	}

	// 1. Mutating an EXTRACTED result must not poison the shared tree.
	extracted, err := p.GetFromParsed(parsed, "user")
	if err != nil {
		t.Fatalf("GetFromParsed(user): %v", err)
	}
	user := extracted.(map[string]any)
	user["name"] = "MALLORY"
	user["roles"].([]any)[0] = "pwned"

	name, err := p.GetFromParsed(parsed, "user.name")
	if err != nil {
		t.Fatalf("GetFromParsed(name): %v", err)
	}
	if name != "Alice" {
		t.Errorf("cache poisoned via mutated GetFromParsed result: got %v, want Alice", name)
	}
	role, err := p.GetFromParsed(parsed, "user.roles[0]")
	if err != nil {
		t.Fatalf("GetFromParsed(roles[0]): %v", err)
	}
	if role != "a" {
		t.Errorf("nested slice poisoned via mutated result: got %v, want a", role)
	}

	// 2. Concurrent READ-ONLY use of the same shared tree is race-clean.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				pj, err := p.PreParse(src)
				if err != nil {
					t.Errorf("concurrent PreParse: %v", err)
					return
				}
				v, err := p.GetFromParsed(pj, "user.name")
				if err != nil {
					t.Errorf("concurrent GetFromParsed: %v", err)
					return
				}
				if v != "Alice" {
					t.Errorf("concurrent read saw poisoned value: got %v, want Alice", v)
					return
				}
				_ = pj.Data() // read-only Data() access is part of the contract
			}
		}()
	}
	wg.Wait()

	// CacheSharedResults=true opts into sharing of extracted RESULTS as well;
	// the mode must keep working (correct values).
	cfg := DefaultConfig()
	cfg.CacheSharedResults = true
	ps, err := New(cfg)
	if err != nil {
		t.Fatalf("New(shared): %v", err)
	}
	defer ps.Close()
	sp, err := ps.PreParse(src)
	if err != nil {
		t.Fatalf("shared PreParse: %v", err)
	}
	sname, err := ps.GetFromParsed(sp, "user.name")
	if err != nil {
		t.Fatalf("shared GetFromParsed: %v", err)
	}
	if sname != "Alice" {
		t.Errorf("shared mode returned %v, want Alice", sname)
	}
}

// TestJSONLParallelEarlyReturnsJoinWorkers guards the defer-based close(jobs)+wg.Wait()
// restructure in StreamJSONLParallelWithContext (P-002 MEDIUM): every early-return path (memory
// limit, nesting error, parse error) must close the jobs channel and join the workers. Pre-fix,
// a panic in the feed loop skipped close(jobs) and leaked every worker permanently; the explicit
// close+wait pairs were also a double-close hazard waiting to happen on any future refactor.
// A regression hangs (workers never joined → blocked send) or panics (double close), failing
// the test either way.
func TestJSONLParallelEarlyReturnsJoinWorkers(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	lines := strings.Repeat("{\"a\":1}\n", 50)
	noop := func(int, *IterableValue) error { return nil }

	// Memory-limit early return (workers spawned, fed at least one job).
	cfg := DefaultConfig()
	cfg.JSONLMaxMemory = 8
	err = p.StreamJSONLParallel(strings.NewReader(lines), 4, noop, cfg)
	if !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("mem-limit path: got %v, want ErrSizeLimit", err)
	}

	// Parse-error early return with JSONLContinueOnErr disabled.
	bad := "{\"a\":1}\n{not json at all}\n"
	err = p.StreamJSONLParallel(strings.NewReader(bad), 4, noop)
	if err == nil {
		t.Fatal("parse-error path: expected an error, got nil")
	}

	// Nesting-error early return (one deep line beyond the default cap of 200).
	deep := "{\"a\":1}\n" + strings.Repeat("[", 300) + strings.Repeat("]", 300) + "\n"
	err = p.StreamJSONLParallel(strings.NewReader(deep), 4, noop)
	if err == nil {
		t.Fatal("nesting path: expected an error, got nil")
	}

	// Normal completion still joins and returns nil.
	if err := p.StreamJSONLParallel(strings.NewReader(lines), 4, noop); err != nil {
		t.Fatalf("normal path: %v", err)
	}
}

// TestGEN001_IterableValuePoolConcurrentRelease is a regression test for the re-gate P0-1 audit
// finding: a callback calling Release() Put the value back to the shared pool, another
// goroutine's Get() re-initialized it, and the original iteration loop's putIterableValue
// then nulled the foreign data and Put the same pointer a second time — one object handed to two
// goroutines, plus a data race on data/released (plain bool check-then-act; an atomic CAS variant
// re-raced via ABA after the re-Get reset the flag). The fix is the single-putter invariant:
// Release only clears data, and only the owning loop Puts. Run with -race.
func TestGEN001_IterableValuePoolConcurrentRelease(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	const docs = 8
	const items = 200
	jsonStr := `{"items":[` + strings.Repeat(`{"id":7},`, items-1) + `{"id":7}]}`

	var wg sync.WaitGroup
	errs := make(chan error, docs)
	for g := 0; g < docs; g++ {
		wg.Add(1)
		go func(releaseEvery int) {
			defer wg.Done()
			i := 0
			err := p.ForeachWithError(jsonStr, "items", func(key any, item *IterableValue) error {
				if got := item.GetInt("id"); got != 7 {
					return fmt.Errorf("item %v: id = %d, want 7", key, got)
				}
				if releaseEvery > 0 && i%releaseEvery == 0 {
					item.Release()
					item.Release() // double Release must be a no-op, not a double Put
				}
				i++
				return nil
			})
			if err != nil {
				errs <- err
			}
		}(g) // g == 0: never release; the others release every g-th item
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// TestGEN001Review_SkipValidationZeroCacheKeyInert is a regression test for a defect the P1
// review caught in the SkipValidation wiring: under SkipValidation, validateAndCacheKey returns
// the zero CacheKey while EnableCache may still be true — PreParse's cache read/write
// on that zero key would collide every skip-mode document onto one entry and serve the wrong
// document's parse tree. The zero key is now inert in every cache accessor, so skip-mode
// documents simply bypass the cache.
func TestGEN001Review_SkipValidationZeroCacheKeyInert(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SkipValidation = true
	cfg.EnableCache = true
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() }) // best-effort cleanup of the test processor

	docA := `{"v":"A","evil":"<script>a</script>"}`
	docB := `{"v":"B","evil":"<script>b</script>"}`

	for round := 0; round < 3; round++ {
		// PreParse + GetFromParsed must never cross-contaminate documents.
		pa, err := p.PreParse(docA)
		if err != nil {
			t.Fatalf("round %d PreParse(A): %v", round, err)
		}
		pb, err := p.PreParse(docB)
		if err != nil {
			t.Fatalf("round %d PreParse(B): %v", round, err)
		}
		if v, err := p.GetFromParsed(pa, "v"); err != nil || v != "A" {
			t.Fatalf("round %d GetFromParsed(A): v=%v err=%v, want A", round, v, err)
		}
		if v, err := p.GetFromParsed(pb, "v"); err != nil || v != "B" {
			t.Fatalf("round %d GetFromParsed(B): v=%v err=%v, want B", round, v, err)
		}

		// Direct Get and GetMultiple under skip must stay correct too.
		if v, err := p.Get(docA, "v"); err != nil || v != "A" {
			t.Fatalf("round %d Get(A): v=%v err=%v", round, v, err)
		}
		res, err := p.GetMultiple(docB, []string{"v"})
		if err != nil || res["v"] != "B" {
			t.Fatalf("round %d GetMultiple(B): res=%v err=%v", round, res, err)
		}
	}
}

// ============================================================================
// Resource-leak / goroutine-cleanup / governance tests (folded from resource_leak_test.go
//)
// ============================================================================
// ============================================================================
// RESOURCE LEAK VERIFICATION TESTS These tests verify that resources (goroutines, channels,
// memory) are properly cleaned up and not leaked.
// ============================================================================

// countGoroutines moved to test_helpers_test.go (shared hub; also used by audit_regression_test.go).

// ============================================================================
// PROCESSOR CLOSE TESTS
// ============================================================================

// TestGoroutineLeakHygiene table-drives the four goroutine-hygiene tests: each row runs
// a workload, lets goroutines settle, and bounds the goroutine delta
// via the shared countGoroutines helper.
func TestGoroutineLeakHygiene(t *testing.T) {
	tests := []struct {
		name      string
		skipShort bool
		workload  func(t *testing.T)
		settle    time.Duration
		tolerance int // allowed goroutine variance for test infrastructure
	}{
		{
			// Processor.Close must clean up all goroutines including the drain
			// goroutine after operations populated the semaphore.
			name: "ProcessorCloseGoroutineCleanup",
			workload: func(t *testing.T) {
				cfg := DefaultConfig()
				cfg.MaxConcurrency = 10
				processor, err := New(cfg)
				if err != nil {
					t.Fatalf("Failed to create processor: %v", err)
				}

				var wg sync.WaitGroup
				for i := 0; i < 5; i++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						_, _ = processor.Get(`{"test": "value"}`, ".")
					}()
				}
				wg.Wait()

				if err := processor.Close(); err != nil {
					t.Errorf("Processor.Close() returned error: %v", err)
				}
			},
			settle:    100 * time.Millisecond,
			tolerance: 2,
		},
		{
			// ForEach must not leak worker goroutines even across repeated successful iterations.
			name: "ParallelIteratorForEachNoLeak",
			workload: func(t *testing.T) {
				data := make([]any, 50)
				for i := range data {
					data[i] = i
				}
				for i := 0; i < 10; i++ {
					cfg := DefaultConfig()
					cfg.MaxConcurrency = 4
					iterator := NewParallelIterator(data, cfg)
					if err := iterator.ForEach(func(idx int, val any) error { return nil }); err != nil {
						t.Errorf("ForEach returned error: %v", err)
					}
				}
			},
			settle:    100 * time.Millisecond,
			tolerance: 2,
		},
		{
			name: "ConcurrentProcessorOperations", skipShort: true,
			workload: func(t *testing.T) {
				cfg := DefaultConfig()
				cfg.MaxConcurrency = 10
				cfg.EnableCache = true
				processor, err := New(cfg)
				if err != nil {
					t.Fatalf("Failed to create processor: %v", err)
				}

				var wg sync.WaitGroup
				for i := 0; i < 50; i++ {
					wg.Add(1)
					go func(id int) {
						defer wg.Done()
						for j := 0; j < 20; j++ {
							_, _ = processor.Get(`{"test": "value"}`, ".")
							_, _ = processor.Get(`{"nested": {"key": `+string(rune('0'+j%10))+`}}`, ".nested")
						}
					}(i)
				}
				wg.Wait()

				if err := processor.Close(); err != nil {
					t.Errorf("Processor.Close() returned error: %v", err)
				}
			},
			settle:    200 * time.Millisecond,
			tolerance: 5,
		},
		{
			// Eviction close goroutines must not accumulate beyond the cache
			// eviction batch (Fix #5).
			name: "EvictionGoroutinesBounded", skipShort: true,
			workload: func(t *testing.T) {
				for round := 0; round < 5; round++ {
					for i := 0; i < configProcessorCacheLimit+configProcessorCacheEvictNum; i++ {
						cfg := DefaultConfig()
						cfg.MaxConcurrency = round*1000 + i // unique config
						if p, err := getProcessorWithConfig(cfg); err == nil {
							releaseProcessorLease(p)
						}
					}
					time.Sleep(100 * time.Millisecond)
				}
			},
			settle:    500 * time.Millisecond,
			tolerance: 5,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.skipShort && testing.Short() {
				t.Skip("Skipping stress test in short mode")
			}

			initial := countGoroutines()
			tt.workload(t)
			time.Sleep(tt.settle) // allow goroutines to settle

			final := countGoroutines()
			if leaked := final - initial; leaked > tt.tolerance {
				t.Errorf("Potential goroutine leak in %s: started with %d, ended with %d (leaked: %d)",
					tt.name, initial, final, leaked)
			}
		})
	}
}

// TestProcessorCloseCompletes consolidates the four "Close must finish within a timeout" tests —
// plain close, cache-populated close, close racing in-flight semaphore operations, and ten
// concurrent closes — into one table-driven test. Each row's closeFn blocks
// until every close finished.
func TestProcessorCloseCompletes(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping in short mode")
	}

	tests := []struct {
		name    string
		timeout time.Duration
		closeFn func() error
	}{
		{
			name:    "plain close",
			timeout: 5 * time.Second,
			closeFn: func() error {
				cfg := DefaultConfig()
				cfg.MaxConcurrency = 5
				p, err := New(cfg)
				if err != nil {
					return err
				}
				return p.Close()
			},
		},
		{
			name:    "cache-populated close",
			timeout: 5 * time.Second,
			closeFn: func() error {
				cfg := DefaultConfig()
				cfg.EnableCache = true
				cfg.MaxCacheSize = 1000
				cfg.CacheTTL = 1 * time.Minute
				p, err := New(cfg)
				if err != nil {
					return err
				}
				for i := 0; i < 100; i++ {
					_, _ = p.Get(`{"key": "value"}`, ".")
				}
				return p.Close()
			},
		},
		{
			name:    "close racing in-flight semaphore operations",
			timeout: 10 * time.Second,
			closeFn: func() error {
				cfg := DefaultConfig()
				cfg.MaxConcurrency = 3
				p, err := New(cfg)
				if err != nil {
					return err
				}
				var wg sync.WaitGroup
				for i := 0; i < 10; i++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						// These might block waiting for the semaphore.
						_, _ = p.Get(`{"test": "value"}`, ".")
					}()
				}
				time.Sleep(20 * time.Millisecond)
				err = p.Close()
				wg.Wait()
				return err
			},
		},
		{
			name:    "ten concurrent closes",
			timeout: 10 * time.Second,
			closeFn: func() error {
				processors := make([]*Processor, 10)
				for i := range processors {
					cfg := DefaultConfig()
					cfg.EnableCache = true
					p, err := New(cfg)
					if err != nil {
						return err
					}
					processors[i] = p
				}
				var wg sync.WaitGroup
				var firstErr error
				var once sync.Once
				for _, p := range processors {
					wg.Add(1)
					go func(proc *Processor) {
						defer wg.Done()
						if err := proc.Close(); err != nil {
							once.Do(func() { firstErr = err })
						}
					}(p)
				}
				wg.Wait()
				return firstErr
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() {
				done <- tt.closeFn()
			}()

			select {
			case err := <-done:
				if err != nil {
					t.Errorf("Close returned error: %v", err)
				}
			case <-time.After(tt.timeout):
				t.Error("Close blocked for too long - potential goroutine leak")
			}
		})
	}
}

// ============================================================================
// PARALLEL ITERATOR CONTEXT TESTS
// ============================================================================

// TestParallelIteratorContextContract table-drives the four context tests
// (the former TestParallelIteratorForEachWithContextCancellation,
// TestParallelIteratorForEachBatchWithContextCancellation,
// TestSemaphoreAcquireRespectsContext and TestBatchSemaphoreAcquireRespectsContext
// — consolidation): item|batch × manual-cancel|deadline skeletons.
// Shared skeleton drives the right method; per-row checks keep the specifics
// (error identity, elapsed bound, partial progress).
func TestParallelIteratorContextContract(t *testing.T) {
	tests := []struct {
		name        string
		batch       bool
		batchSize   int
		dataLen     int
		workers     int
		workPerItem time.Duration
		cancel      bool // manual cancel-after-sleep vs WithTimeout deadline
		cancelAfter time.Duration
		timeout     time.Duration
		check       func(t *testing.T, err error, processed int32, elapsed time.Duration, ctxErr error)
	}{
		{
			// Cancellation must stop item processing and surface context.Canceled:
			// forEachParallel adjudicates cancellation after the join (post-join priority: ctx >
			// Close > recorded error), so the exact error is guaranteed — hence Errorf, not Logf
			// (item 11).
			name: "ForEachWithContext/cancel", dataLen: 100, workers: 4,
			workPerItem: 50 * time.Millisecond, cancel: true, cancelAfter: 30 * time.Millisecond,
			check: func(t *testing.T, err error, processed int32, _ time.Duration, _ error) {
				if err != context.Canceled {
					t.Errorf("ForEachWithContext err = %v, want context.Canceled", err)
				}
				if processed >= 100 {
					t.Errorf("Expected cancellation to stop processing, but %d items were processed", processed)
				}
			},
		},
		{
			name: "ForEachBatchWithContext/cancel", batch: true, batchSize: 10, dataLen: 200, workers: 4,
			workPerItem: 30 * time.Millisecond, cancel: true, cancelAfter: 50 * time.Millisecond,
			check: func(t *testing.T, err error, processed int32, _ time.Duration, _ error) {
				if err != context.Canceled {
					t.Errorf("ForEachBatchWithContext err = %v, want context.Canceled", err)
				}
				if processed >= 20 { // 200 items / batchSize 10 = 20 batches
					t.Errorf("Expected cancellation to stop batch processing, but %d batches were processed", processed)
				}
			},
		},
		{
			// Semaphore acquire must not block past the context deadline
			// (regression test for fix C-3): the deadline always expires mid-run here
			// (20×50ms / 2 workers ≫ 100ms), and forEachParallel adjudicates cancellation
			// after the join (post-join priority: ctx > Close > recorded error), so the
			// exact error is deterministic.
			name: "ForEachWithContext/deadline", dataLen: 20, workers: 2,
			workPerItem: 50 * time.Millisecond, timeout: 100 * time.Millisecond,
			check: func(t *testing.T, err error, processed int32, elapsed time.Duration, ctxErr error) {
				if err != context.DeadlineExceeded {
					t.Errorf("ForEachWithContext err = %v, want context.DeadlineExceeded", err)
				}
				if processed >= 20 {
					t.Errorf("Expected timeout to limit processing, but %d items were processed", processed)
				}
				if elapsed > 2*time.Second {
					t.Errorf("ForEachWithContext took %v — semaphore acquire may not respect context", elapsed)
				}
			},
		},
		{
			// Batch variant of the C-3 regression.
			name: "ForEachBatchWithContext/deadline", batch: true, batchSize: 5, dataLen: 50, workers: 2,
			workPerItem: 50 * time.Millisecond, timeout: 100 * time.Millisecond,
			check: func(t *testing.T, err error, _ int32, elapsed time.Duration, ctxErr error) {
				if ctxErr != nil && err == nil {
					t.Error("expected error when context expired during batch processing")
				}
				if elapsed > 2*time.Second {
					t.Errorf("ForEachBatchWithContext took %v — semaphore acquire may not respect context", elapsed)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := make([]any, tt.dataLen)
			for i := range data {
				data[i] = i
			}

			cfg := DefaultConfig()
			cfg.MaxConcurrency = tt.workers
			iterator := NewParallelIterator(data, cfg)

			var ctx context.Context
			var cancel context.CancelFunc
			if tt.cancel {
				ctx, cancel = context.WithCancel(context.Background())
			} else {
				ctx, cancel = context.WithTimeout(context.Background(), tt.timeout)
			}
			defer cancel()

			var processed int32
			itemFn := func(idx int, val any) error {
				atomic.AddInt32(&processed, 1)
				time.Sleep(tt.workPerItem)
				return nil
			}
			batchFn := func(idx int, batch []any) error {
				atomic.AddInt32(&processed, 1)
				time.Sleep(tt.workPerItem)
				return nil
			}

			start := time.Now()
			done := make(chan error, 1)
			go func() {
				if tt.batch {
					done <- iterator.ForEachBatchWithContext(ctx, tt.batchSize, batchFn)
				} else {
					done <- iterator.ForEachWithContext(ctx, itemFn)
				}
			}()
			if tt.cancel {
				time.Sleep(tt.cancelAfter)
				cancel()
			}
			err := <-done
			elapsed := time.Since(start)

			tt.check(t, err, atomic.LoadInt32(&processed), elapsed, ctx.Err())
		})
	}
}

// TestResourceLeak_AsyncCloseChurnGoroutinesSettle bounds the goroutine population after
// config-processor-cache churn — the one production path that spawns DETACHED goroutines
// (asyncCloseProcessor, one per retired processor) and one-shot backstop timers
// (evictionLeaseFallbackDelay) as a side effect of public API calls. Neither may leak:
// every async close terminates within closeOperationTimeout and every backstop fires
// within evictionLeaseFallbackDelay, so after churn the population must return to baseline.
//
// SSP-003 resource-leak verification; pairs with the table-driven TestGoroutineLeakHygiene
// rows (which cover Close/ForEach/JSONL/cleanup-worker paths) by pinning the churn path
// they do not exercise.
func TestResourceLeak_AsyncCloseChurnGoroutinesSettle(t *testing.T) {
	if testing.Short() {
		t.Skip("settle-based leak bounds need wall-clock waits")
	}
	// Shorten the retiree backstop for a fast settle (precedent: api_test.go's
	// FallbackTimerClosesLeakedLease). Safe here: the churn holds each lease only for
	// the handout instant, so retirees are drained and close immediately — the timer
	// only covers a lease whose release has not run yet, and none outlive wg.Wait().
	origDelay := evictionLeaseFallbackDelay
	evictionLeaseFallbackDelay = 200 * time.Millisecond
	defer func() { evictionLeaseFallbackDelay = origDelay }()

	before := countGoroutines()

	// Churn the config cache past its limit (distinct configs > configProcessorCacheLimit,
	// 64): every eviction retires a processor whose close runs detached. Same shape as
	// TestConfigProcessorCacheChurn, without the per-call Get (liveness is pinned there).
	const distinctConfigs = 80
	const callsPerGoroutine = 20
	cfgs := make([]Config, distinctConfigs)
	for i := range cfgs {
		cfgs[i] = DefaultConfig()
		cfgs[i].MaxCacheSize = 9000 + i
	}

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := range callsPerGoroutine {
				idx := (g*callsPerGoroutine + i) % distinctConfigs
				p, err := getProcessorWithConfig(cfgs[idx])
				if err != nil {
					t.Errorf("getProcessorWithConfig(config %d): %v", idx, err)
					return
				}
				releaseProcessorLease(p)
			}
		}(g)
	}
	wg.Wait()

	// Settle bound: each retired processor contributes at most one async-close goroutine
	// plus at most one backstop timer WHILE in flight; both are one-shot. A per-call
	// goroutine leak would grow the population proportionally to the 160 handout calls and
	// never return to baseline. Poll until the population returns to baseline (+tolerance
	// for test infrastructure) or fail after the deadline.
	deadline := time.Now().Add(5 * time.Second)
	for {
		now := countGoroutines()
		if now <= before+2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutines did not settle after config-cache churn: baseline %d, still %d after 5s (asyncCloseProcessor or backstop timer leak)", before, now)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// ============================================================================
// PARALLEL ITERATOR CLOSE TESTS
// ============================================================================

// TestParallelIteratorClose verifies Close's observable contract, not just the absence
// of a panic: after Close, a fresh ForEach delivers zero callbacks and returns nil (the
// iterator's done channel wins the post-join adjudication, "Close wins over a recorded error"),
// and double Close stays safe via CAS.
func TestParallelIteratorClose(t *testing.T) {
	data := make([]any, 20)
	for i := range data {
		data[i] = i
	}

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 4
	iterator := NewParallelIterator(data, cfg)

	// Process some data
	_ = iterator.ForEach(func(idx int, val any) error {
		return nil
	})

	// Close should not panic; multiple Close calls are safe (CAS guard).
	iterator.Close()
	iterator.Close()

	// Observable is-closed check: every element must be dropped post-Close.
	var delivered atomic.Int32
	if err := iterator.ForEach(func(idx int, val any) error {
		delivered.Add(1)
		return nil
	}); err != nil {
		t.Errorf("ForEach after Close returned error: %v", err)
	}
	if got := delivered.Load(); got != 0 {
		t.Errorf("ForEach after Close delivered %d items, want 0", got)
	}
}

// TestParallelIteratorMidFlightCloseJoinsWorkers_SS pins the mid-flight Close
// contract: a Close landing while ForEach is running
// ends the run with nil (Close wins over recorded errors — forEachParallel's join
// defer), never deadlocks, and strands no worker goroutines (goroutine-delta assertion;
// the in-flight ForEach joins its own workers via wg.Wait before returning).
func TestParallelIteratorMidFlightCloseJoinsWorkers(t *testing.T) {
	data := make([]any, 20000)
	for i := range data {
		data[i] = i
	}

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 4
	it := NewParallelIterator(data, cfg)

	before := countGoroutines()

	var processed atomic.Int64
	errCh := make(chan error, 1)
	go func() {
		errCh <- it.ForEach(func(_ int, _ any) error {
			processed.Add(1)
			time.Sleep(50 * time.Microsecond) // widen the observable mid-flight window
			return nil
		})
	}()

	// Wait until workers are demonstrably mid-flight, then Close.
	deadline := time.Now().Add(5 * time.Second)
	for processed.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Microsecond)
	}
	if processed.Load() == 0 {
		t.Fatal("ForEach never started processing; cannot exercise a mid-flight Close")
	}
	it.Close()

	// Close wins: no error, no deadlock (errCh receive doubles as the join wait).
	if err := <-errCh; err != nil {
		t.Fatalf("ForEach interrupted by mid-flight Close = %v; want nil (Close wins)", err)
	}
	if got := processed.Load(); got >= int64(len(data)) {
		t.Fatalf("processed %d items; want < %d (Close must have stopped the run early)", got, len(data))
	}

	// Workers joined, not stranded: the goroutine count returns to the baseline
	// (small tolerance for runtime background noise).
	deadline = time.Now().Add(5 * time.Second)
	for got := countGoroutines(); got > before+2; got = countGoroutines() {
		if !time.Now().Before(deadline) {
			t.Fatalf("goroutines after mid-flight Close = %d; want <= %d+2 (workers must be joined)",
				got, before)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestCacheCleanupGoroutinesJoinedOnClose_SS pins the CacheManager lifecycle
// protocol: each shard's first TTL write spawns a cleanup goroutine
// (maxConcurrentCleanups semaphore path), and Close must join every spawn via the
// lifecycleMu/closed/WaitGroup handshake — no cleanup goroutine survives Close.
func TestCacheCleanupGoroutinesJoinedOnClose(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// 200 distinct documents route across every result-cache shard, so each shard's
	// first TTL write takes the cleanup-spawn branch (shard.lastCleanup starts at 0,
	// so now-0 > the 30s interval CAS-succeeds on first write).
	for i := range 200 {
		if _, err := p.Get(fmt.Sprintf(`{"k":%d}`, i), "k"); err != nil {
			t.Fatalf("Get(doc %d): %v", i, err)
		}
	}

	before := countGoroutines()

	p.Close() // must join every spawned cleanup goroutine before returning

	deadline := time.Now().Add(5 * time.Second)
	for got := countGoroutines(); got > before+2; got = countGoroutines() {
		if !time.Now().Before(deadline) {
			t.Fatalf("goroutines after Close = %d; want <= %d+2 (cleanup goroutines must be joined)",
				got, before)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ============================================================================ FIX VERIFICATION
// TESTS (2026-04-11 resource leak audit)
// ============================================================================ The former
// TestStaleProcessorCloseHasTimeout was removed: its eviction-churn
// goroutine-delta assertion is subsumed by TestEvictionGoroutinesBounded below (5 eviction
// rounds, same tolerance).

// The former root TestClearStructEncoderCache was removed:
// internal/fast_encoder_test.go owns the same-name test for the global struct-encoder cache (with

// testClosureHook is a test hook that captures a reference to external data. (Its consumer,
// the Close-releases-closures assertion, lives inside TestSnapshotHooksLifecycle —
// folded from TestHooksClearedOnClose.)
type testClosureHook struct {
	data []byte
}

func (h *testClosureHook) Before(ctx HookContext) error { return nil }
func (h *testClosureHook) After(ctx HookContext, result any, err error) (any, error) {
	return result, err
}

// TestEvictionGoroutinesBounded was folded into TestGoroutineLeakHygiene
// (row "EvictionGoroutinesBounded").

// ============================================================================
// FIX VERIFICATION TESTS (2026-04-12 resource leak audit — round 2)
// ============================================================================

// TestSemaphoreAcquireRespectsContext and TestBatchSemaphoreAcquireRespectsContext
// (fix C-3 regressions) were folded into TestParallelIteratorContextContract
// (rows "ForEachWithContext/deadline" and "ForEachBatchWithContext/deadline")
//.

// TestStreamJSONLParallelWithContextCancellation verifies that StreamJSONLParallelWithContext
// properly cancels workers and scanner.
func TestStreamJSONLParallelWithContextCancellation(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("Failed to create processor: %v", err)
	}
	defer processor.Close()

	// Build a slow reader that feeds data gradually
	r, w := io.Pipe()
	go func() {
		defer w.Close()
		for i := 0; i < 100; i++ {
			fmt.Fprintf(w, `{"line":%d}`+"\n", i)
			time.Sleep(20 * time.Millisecond)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	var processed int32
	start := time.Now()
	err = processor.StreamJSONLParallelWithContext(ctx, r, 2, func(lineNum int, item *IterableValue) error {
		atomic.AddInt32(&processed, 1)
		return nil
	})
	elapsed := time.Since(start)

	if elapsed > 3*time.Second {
		t.Errorf("StreamJSONLParallelWithContext took %v — context not respected", elapsed)
	}

	// The deadline always expires mid-run (100 lines × 20ms feed ≫ the 150ms timeout) and
	// the engine's post-join adjudication returns ctx.Err() verbatim when no worker or
	// scanner error preempts it — this check CAN fail (item 11: was a
	// cannot-fail `err != nil && ctx.Err() != nil` t.Logf).
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("StreamJSONLParallelWithContext err = %v, want context.DeadlineExceeded", err)
	}
	if got := atomic.LoadInt32(&processed); got >= 100 {
		t.Errorf("Expected cancellation to limit processing, but %d lines were delivered", got)
	}
}

// TestShutdownGlobalProcessorClearsConfigCache verifies that ShutdownGlobalProcessor closes
// all cached config processors.
func TestShutdownGlobalProcessorClearsConfigCache(t *testing.T) {
	// Populate the config cache with several processors
	for i := 0; i < 5; i++ {
		cfg := DefaultConfig()
		cfg.MaxConcurrency = 100 + i // unique config key
		if p, err := getProcessorWithConfig(cfg); err == nil {
			releaseProcessorLease(p)
		}
	}

	// Count cached entries before shutdown
	var countBefore int
	configProcessorCache.Range(func(_, _ any) bool {
		countBefore++
		return true
	})

	if countBefore == 0 {
		t.Skip("No config cache entries to test")
	}

	// Shutdown should clear the cache
	ShutdownGlobalProcessor()

	var countAfter int
	configProcessorCache.Range(func(_, _ any) bool {
		countAfter++
		return true
	})

	if countAfter != 0 {
		t.Errorf("configProcessorCache not cleared after shutdown: before=%d after=%d",
			countBefore, countAfter)
	}

	// Restore default processor for other tests
	p, err := New()
	if err != nil {
		t.Fatalf("Failed to restore processor: %v", err)
	}
	SetGlobalProcessor(p)
}

// ============================================================================
// CONCURRENT-CACHE SAFETY (merged from concurrency_test.go)
// ============================================================================

// TestConcurrentCacheSafety tests concurrent access to various caches and shared state.
// All caches follow the same access pattern, so they are consolidated
// into a single table-driven test.
func TestConcurrentCacheSafety(t *testing.T) {
	cache := internal.GetGlobalCompiledPathCache()

	tests := []struct {
		name        string
		concurrency int
		iterations  int
		workload    func(workerID, iteration int) error
	}{
		{
			name:        "DefaultProcessor",
			concurrency: 20,
			iterations:  1,
			workload: func(_, _ int) error {
				p := getDefaultProcessor()
				if p == nil {
					return errPtr("expected non-nil processor")
				}
				_, err := p.Get(`{"test": 1}`, "test")
				return err
			},
		},
		{
			name:        "PathSegmentCache",
			concurrency: 20,
			iterations:  50,
			workload: func(_, _ int) error {
				// exercises the real path-segment cache via ParsePath
				// (the old body used the removed GlobalPathIntern directly).
				for _, path := range []string{"simple", "nested.path", "array[0].item"} {
					if _, err := internal.ParsePath(path); err != nil {
						return errPtr("parse path " + path + ": " + err.Error())
					}
				}
				return nil
			},
		},
		{
			name:        "CompiledPathCache",
			concurrency: 20,
			iterations:  50,
			workload: func(_, _ int) error {
				for _, path := range []string{"simple", "nested.path", "array[0]"} {
					cp, err := cache.Get(path)
					if err != nil {
						return err
					}
					if cp == nil {
						return errPtr("nil CompiledPath for " + path)
					}
					cp.Release()
				}
				return nil
			},
		},
		{
			name:        "ValidationCache",
			concurrency: 10,
			iterations:  50,
			workload: func(_, _ int) error {
				p, err := New()
				if err != nil {
					return err
				}
				defer p.Close()
				for _, jsonStr := range []string{`{"test": 1}`, `{"nested": {"key": "value"}}`, `{"array": [1, 2, 3]}`} {
					_, err := p.Get(jsonStr, "test")
					if err != nil && !strings.Contains(err.Error(), "not found") {
						return err
					}
				}
				return nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var wg sync.WaitGroup
			errCh := make(chan error, tt.concurrency)

			for i := 0; i < tt.concurrency; i++ {
				wg.Add(1)
				go func(workerID int) {
					defer wg.Done()
					for j := 0; j < tt.iterations; j++ {
						if err := tt.workload(workerID, j); err != nil {
							select {
							case errCh <- err:
							default:
							}
							return
						}
					}
				}(i)
			}

			wg.Wait()
			close(errCh)
			for err := range errCh {
				t.Errorf("concurrent %s failed: %v", tt.name, err)
			}
		})
	}
}

// errPtr is a helper to create an error from a string for use in table-driven tests.
func errPtr(msg string) error { return &testErr{msg: msg} }

type testErr struct{ msg string }

func (e *testErr) Error() string { return e.msg }

// ============================================================================
// CONCURRENCY-GOVERNANCE INVARIANTS (merged from governance_test.go)
// ============================================================================

// TestGovernance_EncodeFunnelNoNestedAcquire locks in that governing the encode funnel
// (encodeWithConfigToBytes) does NOT cause nested semaphore acquisition in limited-concurrency
// mode. Marshal/MarshalIndent/Encode/EncodeStream/EncodeBatch all funnel
// through exactly one governed call; none of them govern themselves. Under MaxConcurrency=1
// a nested acquire would self-reject with ErrConcurrencyLimit, so a spurious failure here
// is the canary for a nesting bug.
func TestGovernance_EncodeFunnelNoNestedAcquire(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxConcurrency = 1 // tightest legal limit: a nested acquire would fail at once
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	data := map[string]any{"k": []int{1, 2, 3}}

	if _, err := p.Marshal(data); err != nil {
		t.Fatalf("Marshal under MaxConcurrency=1: %v", err)
	}
	if _, err := p.MarshalIndent(data, "", "  "); err != nil {
		t.Fatalf("MarshalIndent under MaxConcurrency=1: %v", err)
	}
	if _, err := p.Encode(data); err != nil {
		t.Fatalf("Encode under MaxConcurrency=1: %v", err)
	}
	// EncodeStream funnels through Encode -> encodeWithConfigToBytes.
	if _, err := p.EncodeStream([]any{data, data, data}); err != nil {
		t.Fatalf("EncodeStream under MaxConcurrency=1: %v", err)
	}
	if _, err := p.EncodeBatch(map[string]any{"a": 1, "b": 2}); err != nil {
		t.Fatalf("EncodeBatch under MaxConcurrency=1: %v", err)
	}
}

// TestGovernance_StreamJSONLFamily table-drives the three governance-stream variants: acquiring
// governance once for the whole stream must not break streaming and must not self-reject
// under a tight MaxConcurrency, while delivering every line.
// TestGovernance_EncodeFunnelNoNestedAcquire above stays separate — it guards a different
// invariant (no nested acquire in the encode funnel).
func TestGovernance_StreamJSONLFamily(t *testing.T) {
	tests := []struct {
		name           string
		maxConcurrency int
		lines          int
		// stream drives one variant, returning how many JSONL items it visited.
		stream func(p *Processor, in string) (int, error)
	}{
		{
			name:           "StreamJSONL/sequential",
			maxConcurrency: 2,
			lines:          3,
			stream: func(p *Processor, in string) (int, error) {
				count := 0
				err := p.StreamJSONL(strings.NewReader(in), func(lineNum int, item *IterableValue) error {
					count++
					return nil
				})
				return count, err
			},
		},
		{
			// The scanner goroutine holds the single in-flight slot for the whole
			// run while worker goroutines run unregistered: under MaxConcurrency=1
			// workers must not contend the limit, only the outer call registers.
			name:           "StreamJSONLParallelWithContext",
			maxConcurrency: 1,
			lines:          20,
			stream: func(p *Processor, in string) (int, error) {
				// The callback runs concurrently on the worker pool, so the counter must
				// be atomic (a plain int raced and lost updates under -race).
				var count atomic.Int64
				err := p.StreamJSONLParallelWithContext(
					context.Background(),
					strings.NewReader(in),
					4,
					func(lineNum int, item *IterableValue) error {
						count.Add(1)
						return nil
					},
				)
				return int(count.Load()), err
			},
		},
		{
			name:           "StreamJSONLChunked",
			maxConcurrency: 1,
			lines:          25,
			stream: func(p *Processor, in string) (int, error) {
				processed := 0
				err := p.StreamJSONLChunked(strings.NewReader(in), 10, func(chunk []*IterableValue) error {
					processed += len(chunk)
					return nil
				})
				return processed, err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.MaxConcurrency = tt.maxConcurrency
			p, err := New(cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer p.Close()

			var sb strings.Builder
			for i := 1; i <= tt.lines; i++ {
				sb.WriteString(`{"i":`)
				sb.WriteString(strconv.Itoa(i))
				sb.WriteString("}\n")
			}

			got, err := tt.stream(p, sb.String())
			if err != nil {
				t.Fatalf("%s under MaxConcurrency=%d: %v", tt.name, tt.maxConcurrency, err)
			}
			if got != tt.lines {
				t.Fatalf("%s visited %d items, want %d", tt.name, got, tt.lines)
			}
		})
	}
}

// TestProcessorCloseDrainTimeout pins the CloseTimedOut protocol (processor_lifecycle.go):
// an operation still in flight past closeOperationTimeout makes Close leave resources
// untouched, flip the state to CloseTimedOut (rejecting every new operation), and return
// without error. Slow by design (one closeOperationTimeout drain) — skipped in -short.
func TestProcessorCloseDrainTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("5s closeOperationTimeout drain — skipped in -short")
	}

	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Simulate an in-flight governed op: hold the activeOps counter above zero
	// (synchronously, so Close cannot race an unstarted goroutine) for longer
	// than closeOperationTimeout, then release it after Close gave up.
	atomic.AddInt64(&p.activeOps, 1)
	time.AfterFunc(closeOperationTimeout+500*time.Millisecond, func() {
		atomic.AddInt64(&p.activeOps, -1)
	})

	start := time.Now()
	if err := p.Close(); err != nil {
		t.Errorf("Close() on drain timeout must return nil (deferred teardown), got %v", err)
	}
	if elapsed := time.Since(start); elapsed < closeOperationTimeout {
		t.Fatalf("Close returned after %v — the drain did not wait for the in-flight op", elapsed)
	}
	if !p.IsClosed() {
		t.Error("processor must report closed after a timed-out drain")
	}
	if got := atomic.LoadInt32(&p.state); got != processorStateCloseTimedOut {
		t.Errorf("state = %d, want processorStateCloseTimedOut (in-flight ops must not be torn down mid-flight)", got)
	}

	// After the op drains, the deferred teardown releases the resources — run it
	// here so the test does not leak the processor's cleanup goroutines.
	p.finishDeferredTeardown()
	if got := atomic.LoadInt32(&p.state); got != processorStateClosed {
		t.Errorf("state after deferred teardown = %d, want processorStateClosed", got)
	}
}

// ============================================================================
// the resource-leak audit round-2 resource-hygiene pins (full resource-leak sweep). Each test pins
// a termination/release guarantee verified by the sweep, using the shared
// countGoroutines helper where the guarantee is goroutine-join discipline.
// ============================================================================

// TestSSForeachParallelCallbackPanicJoinsWorkers pins that a panicking ForEach
// callback leaves zero worker goroutines behind: the per-worker recover converts the
// panic to an error and the join defer runs wg.Wait on every exit path, including the
// hasError early stop.
func TestForeachParallelCallbackPanicJoinsWorkers(t *testing.T) {
	data := make([]any, 5000)
	for i := range data {
		data[i] = i
	}
	cfg := DefaultConfig()
	cfg.MaxConcurrency = 4
	it := NewParallelIterator(data, cfg)
	defer it.Close()

	before := countGoroutines()
	err := it.ForEach(func(_ int, _ any) error { panic("boom from ssp003") })
	if err == nil {
		t.Fatal("ForEach must surface the recovered callback panic as an error")
	}
	after := countGoroutines()
	if after-before > 2 {
		t.Fatalf("worker goroutines leaked after callback panic: started %d, ended %d", before, after)
	}
}

// TestSSStreamJSONLParallelMidStreamErrorJoinsWorkers pins that a user-callback
// error mid-stream joins the feed and all workers before the error returns — the join
// defer runs on the error path too, and close(jobs) precedes wg.Wait there.
func TestStreamJSONLParallelMidStreamErrorJoinsWorkers(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	var input strings.Builder
	for i := 0; i < 500; i++ {
		fmt.Fprintf(&input, `{"n":%d}`+"\n", i)
	}

	before := countGoroutines()
	// atomic: the callback runs concurrently on all workers — a plain counter races.
	var calls atomic.Int64
	err = p.StreamJSONLParallel(strings.NewReader(input.String()), 4, func(_ int, _ *IterableValue) error {
		if calls.Add(1) == 10 {
			return errors.New("stop here")
		}
		return nil
	})
	if err == nil {
		t.Fatal("expected the mid-stream callback error to surface")
	}
	after := countGoroutines()
	if after-before > 2 {
		t.Fatalf("feed/worker goroutines leaked after mid-stream error: started %d, ended %d", before, after)
	}
}

// TestSSStreamJSONLFileCallbackErrorReleasesFile pins that StreamJSONLFile's input
// handle is released on a mid-stream callback error. On Windows an open handle blocks
// the os.Remove below, so this doubles as the file-descriptor release check.
func TestStreamJSONLFileCallbackErrorReleasesFile(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	path := filepath.Join(t.TempDir(), "ssp003.jsonl")
	if err := os.WriteFile(path, []byte("{\"a\":1}\n{\"a\":2}\n{\"a\":3}\n"), 0644); err != nil {
		t.Fatal(err)
	}

	err = p.StreamJSONLFile(path, func(_ int, _ *IterableValue) error {
		return errors.New("boom")
	})
	if err == nil {
		t.Fatal("expected the callback error to surface")
	}
	if rmErr := os.Remove(path); rmErr != nil {
		t.Fatalf("input file handle not released after callback error: %v", rmErr)
	}
}

// TestSSSaveToFileTargetHeldOpenLeavesNoTempFiles pins the disk side of the atomic
// write failure path: when the rename fails (Windows sharing violation — Go's os.Open
// does not grant FILE_SHARE_DELETE), the retry loop exhausts, SaveToFile errors, and
// the temp file must not survive.
func TestSaveToFileTargetHeldOpenLeavesNoTempFiles(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("sharing-violation rename failure is Windows-specific")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "data.json")
	if err := os.WriteFile(target, []byte(`{"old":true}`), 0644); err != nil {
		t.Fatal(err)
	}
	blocker, err := os.Open(target) // holds the target: the rename hits a sharing violation
	if err != nil {
		t.Fatal(err)
	}

	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	err = p.SaveToFile(target, map[string]any{"new": true})
	_ = blocker.Close()
	if err == nil {
		t.Fatal("expected sharing-violation rename failure while the target was held open")
	}

	leftovers, gerr := filepath.Glob(filepath.Join(dir, ".json-tmp-*"))
	if gerr != nil {
		t.Fatal(gerr)
	}
	if len(leftovers) != 0 {
		t.Fatalf("temp files left behind after failed atomic write: %v", leftovers)
	}
}
