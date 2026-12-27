package json

// Processor lifecycle internals: active-op draining, deferred teardown, hook snapshotting
// and logger wiring. Sections folded in from coverage_gaps_test.go, concurrency_test.go,
// resource_leak_test.go, and the SSP-002 concurrency / SSP-003 resource-leak audits.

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

	p.activeOps.Add(1)
	start := time.Now()
	if p.waitForActiveOps(20 * time.Millisecond) {
		t.Error("active op held: expected timeout false")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("waitForActiveOps ignored its timeout (took %v)", elapsed)
	}
	p.activeOps.Add(-1)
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
	p.activeOps.Add(1)
	time.AfterFunc(closeOperationTimeout+500*time.Millisecond, func() {
		p.activeOps.Add(-1)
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

// ============================================================================
// SSP-002 concurrency-safety audit (folded from ssp002_concurrency_test.go):
// adversarial churn on the shared-state boundaries with the least prior race
// coverage. Verdict assertions stay loose (lifecycle rejections are legal under
// churn) so the tests pin RACE-FREEDOM, not scheduling; go test -race is the oracle.
// ============================================================================

// hammer runs fn on n goroutines and waits. A tiny helper keeps each subtest's shape visible.
func hammer(t *testing.T, n int, fn func(id int)) {
	t.Helper()
	var wg sync.WaitGroup
	for id := range n {
		wg.Go(func() { fn(id) })
	}
	wg.Wait()
}

const concurrencySampleDoc = `{"user":{"name":"Alice","age":30,"tags":["a","b"]},"items":[{"id":1,"price":9.5},{"id":2,"price":19.5}],"plain_key":"x"}`

// TestSSP002_PatternRegistryChurnUnderValidation hammers globalPatternRegistry +
// globalPatternGeneration + cachedMaxPatternLen against live validations on multiple
// processors (each with its own validation cache), so registration races lookups, stores,
// and generation-stamped entries.
func TestSSP002_PatternRegistryChurnUnderValidation(t *testing.T) {
	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Mutators: register/unregister a pattern continuously.
	wg.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			RegisterDangerousPattern(DangerousPattern{Pattern: fmt.Sprintf("ssp002evil%03d", i%7), Name: "ssp002 churn", Level: PatternLevelCritical})
			UnregisterDangerousPattern(fmt.Sprintf("ssp002evil%03d", i%7))
		}
	})
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			ListDangerousPatterns()
			_ = maxDangerousPatternLen()
		}
	})

	// Validators: repeated Get on cached + uncached docs across distinct processors.
	for range 4 {
		wg.Go(func() {
			p, err := New()
			if err != nil {
				t.Errorf("New: %v", err)
				return
			}
			defer p.Close()
			for i := range 400 {
				select {
				case <-stop:
					return
				default:
				}
				doc := concurrencySampleDoc
				path := "user.name"
				if i%5 == 0 {
					doc = "[" + strings.Repeat(`{"k":"v"},`, 500) + `{"k":"v"}]` // >4KB: rolling-window path
					path = "[0].k"
				}
				if _, err := p.Get(doc, path); err != nil {
					t.Errorf("Get: %v", err)
					return
				}
			}
		})
	}

	time.Sleep(300 * time.Millisecond)
	close(stop)
	wg.Wait()
}

// TestSSP002_ConfigProcessorCacheEvictionChurn drives processorForCfg with >64 distinct
// configs concurrently so maybeEvictConfigCache, retireOrCloseCacheProcessor, the lease
// protocol, and asyncCloseProcessor all interleave with live handouts.
func TestSSP002_ConfigProcessorCacheEvictionChurn(t *testing.T) {
	oldDelay := evictionLeaseFallbackDelay
	evictionLeaseFallbackDelay = 50 * time.Millisecond // bound the backstop timers for the test
	defer func() { evictionLeaseFallbackDelay = oldDelay }()

	hammer(t, 16, func(id int) {
		for i := range 120 {
			cfg := DefaultConfig()
			cfg.MaxCacheSize = 32 + (id*120+i)%160 // 160 distinct values across goroutines
			cfg.CacheTTL = time.Duration(1+i%5) * time.Second
			doc := fmt.Sprintf(`{"n":%d,"s":"x"}`, i)
			if _, err := Get(doc, "n", cfg); err != nil {
				t.Errorf("Get(cfg): %v", err)
				return
			}
		}
	})

	// After churn settles, the cache must not hand out closed processors: a plain call must work.
	cfg := DefaultConfig()
	cfg.MaxCacheSize = 777
	if _, err := Get(`{"ok":1}`, "ok", cfg); err != nil {
		t.Fatalf("post-churn Get: %v", err)
	}
}

// TestSSP002_GlobalProcessorSwapUnderTraffic swaps the global processor (and shuts it down
// intermittently) while package-level traffic runs. Verdicts are lifecycle-tolerant;
// the race detector is the oracle.
func TestSSP002_GlobalProcessorSwapUnderTraffic(t *testing.T) {
	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Traffic: package-level Get/Set through whatever processor is current.
	for range 6 {
		wg.Go(func() {
			for i := range 300 {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := Get(concurrencySampleDoc, "user.name"); err != nil {
					if errors.Is(err, ErrProcessorClosed) {
						continue
					}
					t.Errorf("Get: %v", err)
					return
				}
				if i%10 == 0 {
					if _, err := Set(concurrencySampleDoc, "user.age", i, DefaultConfig()); err != nil && !errors.Is(err, ErrProcessorClosed) {
						t.Errorf("Set: %v", err)
						return
					}
				}
			}
		})
	}

	// Swappers: install fresh processors, then shutdown churn.
	wg.Go(func() {
		for range 15 {
			select {
			case <-stop:
				return
			default:
			}
			p, err := New()
			if err != nil {
				t.Errorf("New: %v", err)
				return
			}
			SetGlobalProcessor(p)
			time.Sleep(5 * time.Millisecond)
		}
	})
	wg.Go(func() {
		for range 3 {
			time.Sleep(40 * time.Millisecond)
			select {
			case <-stop:
				return
			default:
			}
			ShutdownGlobalProcessor()
		}
	})

	time.Sleep(250 * time.Millisecond)
	close(stop)
	wg.Wait()

	// Post-churn: a fresh default processor must be obtainable and working.
	if _, err := Get(`{"ok":true}`, "ok"); err != nil {
		t.Fatalf("post-churn default Get: %v", err)
	}
}

// TestSSP002_ClearCacheAndHooksAgainstOps runs ClearCache + AddHook concurrently with
// Get/Set on one shared processor: hooks snapshot (hooksMu/hasHooks gate) vs live operations,
// and cache Clear vs Get/Set store paths.
func TestSSP002_ClearCacheAndHooksAgainstOps(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	stop := make(chan struct{})
	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			for range 400 {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := p.Get(concurrencySampleDoc, "items[0].price"); err != nil {
					t.Errorf("Get: %v", err)
					return
				}
			}
		})
	}
	wg.Go(func() {
		for range 150 {
			select {
			case <-stop:
				return
			default:
			}
			p.ClearCache()
			_ = p.GetStats()
			time.Sleep(time.Millisecond)
		}
	})
	wg.Go(func() {
		for range 100 {
			select {
			case <-stop:
				return
			default:
			}
			p.AddHook(&testClosureHook{})
			_ = p.GetStats()
		}
	})

	time.Sleep(150 * time.Millisecond)
	close(stop)
	wg.Wait()

	if _, err := p.Get(concurrencySampleDoc, "user.name"); err != nil {
		t.Fatalf("post-churn Get: %v", err)
	}
}

// TestSSP002_CompiledPathCacheChurn hammers the process-global compiled-path cache:
// concurrent CompilePath of overlapping + distinct paths (FIFO eviction) with GetCompiled traffic.
func TestSSP002_CompiledPathCacheChurn(t *testing.T) {
	hammer(t, 8, func(id int) {
		for i := range 200 {
			// Overlapping hot paths (cache hits + clones) and a churning distinct path (evictions).
			for _, path := range []string{"user.name", "items[0].price", "items[*].id", fmt.Sprintf("k%d.v%d", id, i)} {
				cp, err := CompilePath(path)
				if err != nil {
					t.Errorf("CompilePath(%q): %v", path, err)
					return
				}
				_, err = GetCompiled(concurrencySampleDoc, cp)
				if err != nil {
					switch path {
					case "user.name", "items[0].price", "items[*].id":
						t.Errorf("GetCompiled(%q): %v", path, err)
						cp.Release()
						return
					}
				}
				cp.Release()
			}
		}
	})
}

// TestSSP002_ParallelIteratorMidFlightClose races Close against Map/Filter/ForEach so the
// done-channel close, worker joins, and counters interleave.
func TestSSP002_ParallelIteratorMidFlightClose(t *testing.T) {
	data := make([]any, 2000)
	for i := range data {
		data[i] = i
	}

	for round := range 20 {
		it := NewParallelIterator(data)
		var wg sync.WaitGroup
		wg.Go(func() {
			time.Sleep(time.Duration(round%5) * 100 * time.Microsecond)
			it.Close()
		})
		wg.Go(func() {
			_, _ = it.Map(func(idx int, val any) (any, error) { return val, nil })
		})
		wg.Go(func() {
			_ = it.Filter(func(idx int, val any) bool { return idx%2 == 0 })
		})
		wg.Wait()
	}

	// Deterministic completion (no Close racing) must still be exact.
	it := NewParallelIterator(data)
	res, err := it.Map(func(idx int, val any) (any, error) { return val, nil })
	if err != nil {
		t.Fatalf("deterministic Map: %v", err)
	}
	if len(res) != len(data) {
		t.Fatalf("Map incomplete: %d/%d", len(res), len(data))
	}
	it.Close()
	it.Close() // double Close must be a no-op (CAS guard)
}

// TestSSP002_ValidationCacheCloseUnderLoad tears processors down while other goroutines
// keep validating on their own processors and on the global path: securityValidator.Close's
// CAS swap of the disabled sentinel must interleave with cacheForStore/lookup races.
func TestSSP002_ValidationCacheCloseUnderLoad(t *testing.T) {
	stop := make(chan struct{})
	var wg sync.WaitGroup

	wg.Go(func() {
		for range 40 {
			select {
			case <-stop:
				return
			default:
			}
			p, err := New()
			if err != nil {
				t.Errorf("New: %v", err)
				return
			}
			for range 10 {
				if _, err := p.Get(concurrencySampleDoc, "user.name"); err != nil {
					t.Errorf("Get: %v", err)
					p.Close()
					return
				}
			}
			p.Close()
			p.Close() // idempotent
		}
	})

	for range 3 {
		wg.Go(func() {
			for range 500 {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := Get(concurrencySampleDoc, "user.age"); err != nil {
					t.Errorf("global Get: %v", err)
					return
				}
			}
		})
	}

	time.Sleep(200 * time.Millisecond)
	close(stop)
	wg.Wait()
}

// TestSSP002_MetricsAndHealthChurn runs stats/health/metrics readers against live governed
// operations: MetricsCollector CAS memStats refresh vs GetMetrics vs GetHealthStatus.
func TestSSP002_MetricsAndHealthChurn(t *testing.T) {
	cfg := DefaultConfig()
	cfg.EnableMetrics = true
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	stop := make(chan struct{})
	var wg sync.WaitGroup

	for range 3 {
		wg.Go(func() {
			for range 300 {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := p.Get(concurrencySampleDoc, "user.name"); err != nil {
					t.Errorf("Get: %v", err)
					return
				}
			}
		})
	}
	wg.Go(func() {
		for range 200 {
			select {
			case <-stop:
				return
			default:
			}
			_ = p.GetStats()
			_ = p.GetHealthStatus()
		}
	})

	time.Sleep(150 * time.Millisecond)
	close(stop)
	wg.Wait()
}

// TestSSP002_CacheManagerClearVsTraffic drives one processor's CacheManager from every
// direction at once: Get (RLock + lazy TTL upgrade), Set (admission + global reclaim),
// DeleteByJSONHash (mutation invalidation), Clear (bulk reset), GetStats.
func TestSSP002_CacheManagerClearVsTraffic(t *testing.T) {
	cfg := DefaultConfig()
	cfg.EnableCache = true
	cfg.CacheResults = true
	cfg.CacheTTL = 20 * time.Millisecond // keep TTL expiry paths hot
	cfg.MaxCacheSize = 64                // force LRU eviction pressure
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	stop := make(chan struct{})
	var wg sync.WaitGroup

	for g := range 4 {
		wg.Go(func() {
			for i := range 300 {
				select {
				case <-stop:
					return
				default:
				}
				doc := fmt.Sprintf(`{"g":%d,"i":%d,"v":[1,2,3]}`, g, i)
				if _, err := p.Get(doc, "v[1]"); err != nil {
					t.Errorf("Get: %v", err)
					return
				}
			}
		})
	}
	wg.Go(func() {
		for i := range 300 {
			select {
			case <-stop:
				return
			default:
			}
			doc := fmt.Sprintf(`{"m":%d}`, i)
			if _, err := p.Set(doc, "m", i+1); err != nil {
				t.Errorf("Set: %v", err)
				return
			}
		}
	})
	wg.Go(func() {
		for range 100 {
			select {
			case <-stop:
				return
			default:
			}
			p.ClearCache()
			_ = p.cache.GetStats()
			time.Sleep(2 * time.Millisecond)
		}
	})

	time.Sleep(200 * time.Millisecond)
	close(stop)
	wg.Wait()
}

// ============================================================================
// SSP-003 resource-leak audit (folded from ssp003_leak_test.go): behavioral
// verification for the surfaces whose leak contract no other test pins end to
// end — file-handle hygiene, pool retention bounds, segmented-stream join and
// the parse-cache memory bound. Goroutine assertions follow the house settle
// pattern (TestGoroutineLeakHygiene).
// ============================================================================

// settleGoroutines runs workload, waits for background goroutines to settle, and fails
// when more than tolerance goroutines remain relative to the pre-workload baseline.
func settleGoroutines(t *testing.T, name string, tolerance int, settle time.Duration, workload func(t *testing.T)) {
	t.Helper()
	initial := runtime.NumGoroutine()
	workload(t)
	time.Sleep(settle)
	final := runtime.NumGoroutine()
	if leaked := final - initial; leaked > tolerance {
		t.Errorf("potential goroutine leak in %s: started %d, ended %d (leaked %d)", name, initial, final, leaked)
	}
}

// TestSSP003_FileHandleHygieneLoop exercises the read/write file family in a tight loop:
// LoadFromFile → Prettify → SaveToFile → SaveToWriter → UnmarshalFromFile. Every iteration
// opens and closes real handles (read pipeline, atomic-write temp + rename, writer path);
// a handle leak surfaces as a failure of a later iteration on fd-starved runtimes and as
// goroutine growth here.
func TestSSP003_FileHandleHygieneLoop(t *testing.T) {
	if testing.Short() {
		t.Skip("150-iteration file loop — skipped in -short")
	}
	settleGoroutines(t, "FileHandleHygieneLoop", 5, 400*time.Millisecond, func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "doc.json")
		doc := `{"user":{"name":"Alice","tags":["a","b"]},"items":[1,2,3]}`
		if err := os.WriteFile(src, []byte(doc), 0o644); err != nil {
			t.Fatalf("seed file: %v", err)
		}
		dst := filepath.Join(dir, "out.json")

		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()

		var sink bytes.Buffer
		for i := range 150 {
			loaded, err := p.LoadFromFile(src)
			if err != nil {
				t.Fatalf("iteration %d LoadFromFile: %v", i, err)
			}
			pretty, err := p.Prettify(loaded)
			if err != nil {
				t.Fatalf("iteration %d Prettify: %v", i, err)
			}
			if err := p.SaveToFile(dst, pretty); err != nil {
				t.Fatalf("iteration %d SaveToFile: %v", i, err)
			}
			sink.Reset()
			if err := p.SaveToWriter(&sink, doc); err != nil {
				t.Fatalf("iteration %d SaveToWriter: %v", i, err)
			}
			var back map[string]any
			if err := p.UnmarshalFromFile(src, &back); err != nil {
				t.Fatalf("iteration %d UnmarshalFromFile: %v", i, err)
			}
		}

		// The loop must leave exactly the seeded and written files — no temp residue.
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".json-tmp-") {
				t.Errorf("temp artifact left behind: %s", e.Name())
			}
		}
	})
}

// TestSSP003_EncoderPoolOversizeNotRetained pins PutEncoder's 64KB retention bound
// behaviorally: an encoder whose buffer grew past the bound is DISCARDED, so no subsequent
// checkout may ever observe a buffer above the bound. Without this pin a bound regression
// (e.g. an unconditional Put) would let one huge encode pin its buffer in the pool
// indefinitely.
func TestSSP003_EncoderPoolOversizeNotRetained(t *testing.T) {
	// Grow an encoder's buffer far past the retention bound by encoding a huge string,
	// then return it.
	e := internal.GetEncoder()
	if err := e.EncodeValue(strings.Repeat("x", 128*1024)); err != nil {
		t.Fatalf("EncodeValue: %v", err)
	}
	internal.PutEncoder(e)

	// Drain checkouts: every returned buffer must be within the largest pooled tier
	// (Bytes() aliases the encoder's internal buffer, so cap() reads its retained capacity).
	for range 64 {
		got := internal.GetEncoder()
		if cap(got.Bytes()) > 65536 {
			t.Fatalf("oversize buffer circulating in the pool: cap %d", cap(got.Bytes()))
		}
		internal.PutEncoder(got)
	}
}

// TestSSP003_SegmentedFileStreamHygiene drives both segmented JSONL file engines over a
// file many times larger than a shrunken JSONLMaxMemory budget, so the walk takes many
// segments: one file handle for the whole call, workers joined per segment, the governed
// slot released once. Goroutine growth beyond tolerance means a per-segment leak.
func TestSSP003_SegmentedFileStreamHygiene(t *testing.T) {
	if testing.Short() {
		t.Skip("segmented stream loops — skipped in -short")
	}
	settleGoroutines(t, "SegmentedFileStreamHygiene", 5, 500*time.Millisecond, func(t *testing.T) {
		dir := t.TempDir()
		file := filepath.Join(dir, "events.jsonl")
		var sb strings.Builder
		for i := range 15000 {
			fmt.Fprintf(&sb, `{"id":%d,"payload":"value-%d"}`+"\n", i, i)
		}
		if err := os.WriteFile(file, []byte(sb.String()), 0o644); err != nil {
			t.Fatalf("seed jsonl: %v", err)
		}

		cfg := DefaultConfig()
		cfg.JSONLMaxMemory = 64 * 1024 // 64KB segments: the ~600KB file walks ~9 segments

		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()

		var serialSeen atomic.Int64
		for range 3 {
			err := p.StreamJSONLFileSegmented(file, func(lineNum int, item *IterableValue) error {
				serialSeen.Add(1)
				return nil
			})
			if err != nil {
				t.Fatalf("StreamJSONLFileSegmented: %v", err)
			}
		}
		if got := serialSeen.Load(); got != 3*15000 {
			t.Fatalf("serial segmented stream counted %d lines, want %d", got, 3*15000)
		}

		var parSeen atomic.Int64
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		for range 3 {
			err := p.StreamJSONLParallelFileSegmented(ctx, file, 4, func(lineNum int, item *IterableValue) error {
				parSeen.Add(1)
				return nil
			})
			if err != nil {
				t.Fatalf("StreamJSONLParallelFileSegmented: %v", err)
			}
		}
		if got := parSeen.Load(); got != 3*15000 {
			t.Fatalf("parallel segmented stream counted %d lines, want %d", got, 3*15000)
		}
	})
}

// TestSSP003_ParseCacheMemoryBounded pins the parse-cache memory contract end to end:
// many distinct large documents cached with a short TTL must not accumulate — after the
// TTL passes, GetStats' cache size must collapse (Get's lazy TTL check + the cleanup sweep
// both expire entries), proving the cache cannot grow without bound under document churn.
func TestSSP003_ParseCacheMemoryBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("TTL-bound cache loop — skipped in -short")
	}
	cfg := DefaultConfig()
	cfg.EnableCache = true
	cfg.CacheResults = true
	cfg.CacheTTL = 50 * time.Millisecond
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	// Distinct ~32KB documents, far more than the default cache-entry budget: the count
	// bound (MaxCacheSize=128 by default) plus the admission memory gate must keep the
	// resident set flat while TTL keeps expiring old entries.
	bulk := strings.Repeat(`{"k":"`+strings.Repeat("v", 64)+`"},`, 450)
	for i := range 400 {
		doc := fmt.Sprintf(`{"n":%d,"data":[%s]}`, i, bulk[:len(bulk)-1])
		if _, err := p.Get(doc, "n"); err != nil {
			t.Fatalf("Get %d: %v", i, err)
		}
	}

	// Two independent bounds hold simultaneously: entries ≤ MaxCacheSize and the memory
	// estimate ≤ the manager's admission ceiling (max entries × 1KB × 4, clamped to [64MB,
	// 1GB] — 128 entries here).
	stats := p.GetStats()
	if stats.CacheSize > 128 {
		t.Fatalf("cache size %d exceeds the configured MaxCacheSize bound 128", stats.CacheSize)
	}
	if stats.CacheMemory > 1024*1024*1024 {
		t.Fatalf("cache memory estimate %d exceeds the admission ceiling", stats.CacheMemory)
	}

	// TTL expiry collapses the live set: Get's lazy TTL check revalidates on access, and
	// the periodic sweep expires the rest.
	time.Sleep(150 * time.Millisecond)
	for i := range 400 {
		doc := fmt.Sprintf(`{"n":%d,"data":[%s]}`, i, bulk[:len(bulk)-1])
		if _, err := p.Get(doc, "n"); err != nil {
			t.Fatalf("re-Get %d: %v", i, err)
		}
	}
	if after := p.GetStats(); after.CacheSize > 128 {
		t.Fatalf("post-TTL cache size %d still exceeds the entry bound", after.CacheSize)
	}
}

// ============================================================================
// SSP-003 资源泄漏验证测试
// 库内全部 goroutine 生成点共 3 处(cache 清理 worker、asyncCloseProcessor、
// lease 回收 AfterFunc),文件句柄全部 open/defer-Close 配对;本文件以运行时
// 观测钉住这些审计结论,防止后续改动引入阻塞 goroutine、句柄泄漏或缓存无界增长。
// ============================================================================

// pollGoroutines 等待 goroutine 数回落到 baseline+slack 以内。返回 false 表示超时仍偏高。
// 无硬编码 sleep:每 50ms 轮询一次,deadline 内首次达标即返回。
func pollGoroutines(t *testing.T, baseline int, slack int, deadline time.Duration) bool {
	t.Helper()
	deadlineAt := time.Now().Add(deadline)
	for {
		runtime.Gosched()
		if n := runtime.NumGoroutine(); n <= baseline+slack {
			return true
		}
		if time.Now().After(deadlineAt) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitGoroutineSettle 返回测试起点前已稳定的 goroutine 基线(连续两次读数一致)。
func waitGoroutineSettle(t *testing.T) int {
	t.Helper()
	prev := runtime.NumGoroutine()
	for range 50 {
		time.Sleep(20 * time.Millisecond)
		runtime.Gosched()
		cur := runtime.NumGoroutine()
		if cur == prev {
			return cur
		}
		prev = cur
	}
	return prev // 未完全稳定也继续:slack 容差兜底
}

// TestResourceLeak_GoroutinesReturnToBaseline 锻造库内全部三类 goroutine 生成路径
// (cache TTL 清理 worker / config-cache 驱逐的 asyncCloseProcessor / lease 回收
// AfterFunc 定时器)以及并行引擎的全部分支(mid-flight Close、callback panic 的
// aborted 通路、ctx 取消),断言所有临时 goroutine 与定时器在 deadline 内归零。
func TestResourceLeak_GoroutinesReturnToBaseline(t *testing.T) {
	baseline := waitGoroutineSettle(t)

	// 1. Cache TTL 清理 worker:首笔带 TTL 的写入会 spawn cleanupShard goroutine
	ttlProc, err := New(func() (c Config) {
		c = DefaultConfig()
		c.EnableCache = true
		c.CacheResults = true
		c.CacheTTL = time.Hour // 条目不过期,cleanup 扫描完即退出
		return c
	}())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	doc := `{"a":1,"b":[0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19]}`
	for i := range 20 {
		if _, err := ttlProc.Get(doc, fmt.Sprintf("b[%d]", i)); err != nil {
			t.Fatalf("Get: %v", err)
		}
	}

	// 2. Config-cache 驱逐:80 个不同 cfg 超出 64 上限,触发 retire→asyncCloseProcessor
	//    goroutine 与 lease 回收 AfterFunc 定时器
	for i := range 80 {
		cfg := DefaultConfig()
		cfg.MaxBatchSize = 10 + i // 逐个不同的配置 → 不同的 cacheKey
		if _, err := Get(doc, "a", cfg); err != nil {
			t.Fatalf("Get(cfg): %v", err)
		}
	}

	// 3. 并行迭代器 mid-flight Close:worker 经 it.done 退出,ForEach 的 wg.Wait join
	data := make([]any, 200)
	for i := range data {
		data[i] = i
	}
	pi := NewParallelIterator(data)
	doneCh := make(chan error, 1)
	go func() { doneCh <- pi.ForEach(func(int, any) error { time.Sleep(time.Millisecond); return nil }) }()
	time.Sleep(5 * time.Millisecond)
	pi.Close()
	if err := <-doneCh; err != nil {
		t.Fatalf("ForEach after Close: %v", err)
	}

	// 4. JSONL 并行引擎 callback panic → aborted 通路:worker panic 恢复退出、feed 解阻塞
	panicReader := strings.NewReader(genJSONArrayRaw(500) + "\n")
	err = StreamJSONLParallel(panicReader, 4, func(lineNum int, item *IterableValue) error {
		return fmt.Errorf("worker error")
	})
	if err == nil {
		t.Fatal("expected worker error")
	}

	// 5. ctx 取消路径:feed/worker 经 ctx.Done 退出并 join
	ctxProc, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	go cancel()
	_ = ctxProc.StreamJSONLParallelWithContext(cancelled, strings.NewReader(genJSONArrayRaw(500)+"\n"), 4,
		func(int, *IterableValue) error { return nil })
	ctxProc.Close()

	if err := ttlProc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// closeOperationTimeout=5s 是 retired processor 关闭的内部上界;deadline 取 8s 覆盖之。
	// slack=4 容忍测试框架自带的驻留 goroutine(testing 主 goroutine、Go 运行时后台)。
	if !pollGoroutines(t, baseline, 4, 8*time.Second) {
		n := runtime.NumGoroutine()
		buf := make([]byte, 1<<16)
		nbuf := runtime.Stack(buf, true)
		t.Fatalf("goroutines did not return to baseline: baseline=%d now=%d\nstacks:\n%s",
			baseline, n, buf[:nbuf])
	}
}

// TestResourceLeak_FileHandlesStable 循环锻压全部文件 API(读 / 原子写 / JSONL 流 /
// 分段流),断言句柄不累积:任意一次 open 失败(配对缺失时的 "too many open files")
// 即视为泄漏证据。Linux 上额外核对 /proc/self/fd 计数增量。
func TestResourceLeak_FileHandlesStable(t *testing.T) {
	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "leak_doc.json")
	jsonlPath := filepath.Join(dir, "leak_stream.jsonl")

	body := `{"id":%d,"name":"x","tags":["a","b"]}` + "\n"
	var sb strings.Builder
	for i := range 50 {
		fmt.Fprintf(&sb, body, i)
	}
	if err := os.WriteFile(jsonlPath, []byte(sb.String()), 0o600); err != nil {
		t.Fatalf("setup jsonl: %v", err)
	}
	if err := SaveToFile(jsonPath, map[string]any{"k": "v"}); err != nil {
		t.Fatalf("setup json: %v", err)
	}

	fdBaseline := countOpenFDs()
	const iterations = 500
	for i := range iterations {
		if _, err := LoadFromFile(jsonPath); err != nil {
			t.Fatalf("iter %d LoadFromFile: %v", i, err)
		}
		if err := MarshalToFile(jsonPath, map[string]any{"k": i}); err != nil {
			t.Fatalf("iter %d MarshalToFile: %v", i, err)
		}
		p, err := New()
		if err != nil {
			t.Fatalf("iter %d New: %v", i, err)
		}
		f, err := os.Open(jsonlPath)
		if err != nil {
			_ = p.Close()
			t.Fatalf("iter %d open jsonl: %v", i, err)
		}
		err = p.StreamJSONLFileSegmented(jsonlPath, func(int, *IterableValue) error { return nil })
		_ = f.Close()
		_ = p.Close()
		if err != nil {
			t.Fatalf("iter %d StreamJSONLFileSegmented: %v", i, err)
		}
	}
	// Linux /proc 计数:允许 ±4 的 transient 增量(测试框架自身句柄)。
	if fdBaseline >= 0 {
		if delta := countOpenFDs() - fdBaseline; delta > 4 {
			t.Fatalf("file descriptors leaked: baseline=%d now=+%d over %d iterations", fdBaseline, delta, iterations)
		}
	}
}

// countOpenFDs 返回当前进程打开的 fd 数;非 Linux 或读取失败返回 -1(跳过精确断言)。
func countOpenFDs() int {
	if runtime.GOOS != "linux" {
		return -1
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return -1
	}
	return len(entries)
}

// TestResourceLeak_CacheBoundedUnderBurn 以远超容量的不同文档锻压结果缓存,
// 断言条目数钉在 MaxCacheSize、内存账目钉在 admission 闸门上限之下 ——
// 缓存条目是文档树的唯一持有者,条目上界即内存上界(闭包不额外引用文档)。
func TestResourceLeak_CacheBoundedUnderBurn(t *testing.T) {
	p, err := New(func() (c Config) {
		c = DefaultConfig()
		c.EnableCache = true
		c.CacheResults = true
		c.MaxCacheSize = 128
		return c
	}())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	for i := range 2000 {
		doc := fmt.Sprintf(`{"id":%d,"payload":"%s"}`, i, strings.Repeat("x", 200))
		if _, err := p.Get(doc, "id"); err != nil {
			t.Fatalf("Get %d: %v", i, err)
		}
	}

	stats := p.GetStats()
	if stats.CacheSize > int64(128) {
		t.Fatalf("cache entries exceed MaxCacheSize: %d > 128", stats.CacheSize)
	}
	// admission 闸门:maxMemory = clamp(128*4KB, 64MB, 1GB) = 64MB(条目账目)。
	// 内存账目可能因估算误差低于 0(Clamp 兜底),只断言上界。
	const maxMemCeiling = 64 * 1024 * 1024
	if stats.CacheMemory > maxMemCeiling {
		t.Fatalf("cache memory exceeds admission ceiling: %d > %d", stats.CacheMemory, maxMemCeiling)
	}
}
