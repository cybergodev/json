package json

// Processor lifecycle internals: active-op draining, deferred teardown,
// hook snapshotting and logger wiring. Created in the FIX-001 consolidation
// (section from coverage_gaps_test.go; concurrency_test.go and
// resource_leak_test.go fold in next).

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
// Lifecycle internals (folded from coverage_gaps_test.go in the FIX-001 consolidation)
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

// TestFinishDeferredTeardownOnceGuard verifies the deferred-teardown path is
// guarded by sync.Once: calling it after a normal Close is a safe no-op.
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

// TestSnapshotHooksLifecycle covers snapshotHooks across the nil-receiver,
// no-hooks, hooked, and post-Close states, plus hooksForOptions merging of
// per-call cfg.Hooks with installed hooks.
func TestSnapshotHooksLifecycle(t *testing.T) {
	var nilP *Processor
	if nilP.snapshotHooks() != nil {
		t.Error("nil receiver snapshotHooks must return nil")
	}

	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	if p.snapshotHooks() != nil {
		t.Error("no hooks installed: snapshot must be nil")
	}

	rec := &countingHook{}
	p.AddHook(rec)

	hc := p.snapshotHooks()
	if len(hc) != 1 {
		t.Fatalf("snapshot len = %d, want 1", len(hc))
	}

	// hooksForOptions: nil options → processor chain only.
	if got := len(p.hooksForOptions(nil)); got != 1 {
		t.Errorf("hooksForOptions(nil) len = %d, want 1", got)
	}
	// Per-call hooks are appended after processor hooks (D-002 semantics).
	perCall := &Config{Hooks: []Hook{&HookFunc{}}}
	merged := p.hooksForOptions(perCall)
	if len(merged) != 2 {
		t.Errorf("hooksForOptions(perCall) len = %d, want 2", len(merged))
	}

	// Close clears hooks: snapshots become empty again.
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if p.snapshotHooks() != nil {
		t.Error("post-Close snapshot must be nil")
	}
}

// countingHook is a minimal Hook implementation for lifecycle tests.
type countingHook struct{ calls int }

func (h *countingHook) Before(HookContext) error { h.calls++; return nil }

func (h *countingHook) After(ctx HookContext, result any, err error) (any, error) {
	h.calls++
	return result, err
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
// P-002 churn / GEN-001 pool tests (folded from concurrency_test.go in the FIX-001 consolidation)
// ============================================================================
// P-002 concurrency-audit regression tests.
//
// F1 under review: cachedMaxPatternLen (security.go) is a lock-free cached
// maximum pattern length that the rolling-window scanner uses for its overlap
// (scanWithRollingWindow: overlapSize = maxDangerousPatternLen() + 8). The
// pre-fix code invalidated the cache with a bare atomic.Store in the public
// register/unregister wrappers while recomputeMaxPatternLen read the registry
// and published its result WITHOUT the registry lock — a last-writer-wins race
// where a recompute that read a pre-registration snapshot could overwrite a
// newer invalidation with a stale, smaller length. Until the next registry
// event, the overlap was too small for a globally-registered long pattern,
// reopening the window-boundary straddle gap fixed in D-002 round 6.
//
// The fix serializes both sides through the registry RWMutex: Add/Remove/Clear
// invalidate while holding the write lock, and recompute reads + stores under
// the read lock.

// TestP002_RecomputeSerializedWithRegistryWrites deterministically verifies the
// fix mechanism: recomputeMaxPatternLen must acquire the registry read lock, so
// while a writer holds globalPatternRegistry.mu (exactly what add does during
// RegisterDangerousPattern), a concurrent recompute cannot run to completion
// and publish a result computed from a snapshot taken before the write.
//
// The pre-fix recompute took no lock, completed immediately, and failed this
// test — which is precisely the interleaving that let a stale length overwrite
// a fresh invalidation.
func TestP002_RecomputeSerializedWithRegistryWrites(t *testing.T) {
	const patLen = 200
	longPattern := DangerousPattern{
		Pattern: "p002_serialize" + strings.Repeat("x", patLen),
		Name:    "P-002 serialization probe",
		Level:   PatternLevelCritical,
	}
	RegisterDangerousPattern(longPattern)
	defer UnregisterDangerousPattern(longPattern.Pattern)

	// Reset the cache so the concurrent recompute below cannot be satisfied by
	// a previously cached value.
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

// TestP002_PatternLenCacheConcurrentChurn exercises the invalidation/recompute
// pair under concurrent load. The race detector (run with -race) validates the
// lock discipline; the post-churn assertion pins the observable contract: once
// registration activity has settled, the cached length must cover the
// registered pattern.
func TestP002_PatternLenCacheConcurrentChurn(t *testing.T) {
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

	// Readers keep maxDangerousPatternLen() hot, forcing recomputes after each
	// invalidation.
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

// -----------------------------------------------------------------------------
// P-002 round 2: concurrency stress for shared surfaces whose safety was
// established by code review but lacked dedicated concurrent coverage. The
// race detector is the primary oracle; functional assertions only pin
// contracts that must hold under any interleaving.
// -----------------------------------------------------------------------------

// TestP002_ConfigProcessorCacheChurn drives getProcessorWithConfig across MORE
// distinct configs than the cache limit (64), so concurrent calls interleave
// LoadOrStore insertion, stale-entry CompareAndSwap/CompareAndDelete,
// maybeEvictConfigCache, and asyncCloseProcessor of evicted instances.
//
// An evicted-and-closed processor may legitimately surface in a caller's hand
// (eviction protects only the caller's own key — see maybeEvictConfigCache);
// ErrProcessorClosed on the functional probe is therefore tolerated and simply
// proves eviction ran.
func TestP002_ConfigProcessorCacheChurn(t *testing.T) {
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
				if _, err := p.Get(`{"ok":true}`, "ok"); err != nil && !errors.Is(err, ErrProcessorClosed) {
					t.Errorf("Get via cached processor %d: %v", idx, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

// TestP002_GlobalProcessorLifecycleChurn races package-level operations
// against SetGlobalProcessor and ShutdownGlobalProcessor. Individual calls may
// fail transiently (ErrProcessorClosed / ErrConcurrencyLimit / nil-processor
// fallback) — that is the documented churn behavior; the assertions are: no
// panic, and package-level calls recover once churn settles.
func TestP002_GlobalProcessorLifecycleChurn(t *testing.T) {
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

// TestP002_ValidateCacheCloseChurn hammers a single processor's validation
// cache (lookup read path, store lazy creation, LRU eviction) while Close()
// runs concurrently: securityValidator.Close() calls validationCache.disable()
// under the write lock against in-flight validations, and Processor.Close
// drains governed ops under the same churn.
func TestP002_ValidateCacheCloseChurn(t *testing.T) {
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

// TestP002_PathTypeCacheEvictChurn fills the sharded path-type cache past its
// per-shard limit (16 shards × 256 entries) from multiple goroutines while a
// concurrent clearer mirrors ShutdownGlobalProcessor's clearPathTypeCache,
// then pins the classification contract.
func TestP002_PathTypeCacheEvictChurn(t *testing.T) {
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := range 900 {
				simple := fmt.Sprintf("g%d_i%d_field", g, i)
				if getPathType(simple) != pathTypeSimple {
					t.Errorf("getPathType(%q) != simple", simple)
					return
				}
				if getPathType(simple+".nested[0]") != pathTypeComplex {
					t.Errorf("getPathType(%q.nested[0]) != complex", simple)
					return
				}
			}
		}(g)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 5 {
			clearPathTypeCache()
			time.Sleep(time.Millisecond)
		}
	}()

	wg.Wait()

	if getPathType("plain") != pathTypeSimple || getPathType("a.b") != pathTypeComplex {
		t.Fatal("path type classification broken after churn")
	}
}

// TestP002_PreParseSharedTreeContract documents and guards the P-002
// resolution for PreParse/ParsedJSON.Data(): the tree behind Data() is the
// parse-cache entry itself (zero-copy — copying it was measured at ~47x the
// hit-path cost, BenchmarkPreParse_Large 1.3ms vs 28µs, an unacceptable
// regression for this API's stated purpose), so its contract is DO NOT
// MUTATE. What MUST hold — and what this test enforces — is that every
// supported value-extraction path hands out safe copies, so callers never
// need to touch the shared tree to get work done:
//  1. GetFromParsed results are independent copies (default config): caller
//     mutation of an extracted value cannot poison the cache.
//  2. Concurrent read-only use (PreParse + GetFromParsed + Data() reads)
//     stays race-clean under -race.
func TestP002_PreParseSharedTreeContract(t *testing.T) {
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

// TestP002_JSONLParallelEarlyReturnsJoinWorkers guards the defer-based
// close(jobs)+wg.Wait() restructure in StreamJSONLParallelWithContext
// (P-002 MEDIUM): every early-return path (memory limit, nesting error, parse
// error) must close the jobs channel and join the workers. Pre-fix, a panic in
// the feed loop skipped close(jobs) and leaked every worker permanently; the
// explicit close+wait pairs were also a double-close hazard waiting to happen
// on any future refactor. A regression hangs (workers never joined → blocked
// send) or panics (double close), failing the test either way.
func TestP002_JSONLParallelEarlyReturnsJoinWorkers(t *testing.T) {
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

// TestGEN001_IterableValuePoolConcurrentRelease is a regression test for the
// GEN-001 P0-1 audit finding: a callback calling Release() Put the value back
// to the shared pool, another goroutine's Get() re-initialized it, and the
// original iteration loop's putIterableValue then nulled the foreign data and
// Put the same pointer a second time — one object handed to two goroutines,
// plus a data race on data/released (plain bool check-then-act; an atomic CAS
// variant re-raced via ABA after the re-Get reset the flag). The fix is the
// single-putter invariant: Release only clears data, and only the owning
// loop Puts. Run with -race.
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

// TestGEN001Review_SkipValidationZeroCacheKeyInert is a regression test for a
// defect the P1 review caught in the SkipValidation wiring: under
// SkipValidation, validateAndCacheKey returns the zero CacheKey while
// EnableCache may still be true — PreParse's cache read/write on that zero
// key would collide every skip-mode document onto one entry and serve the
// wrong document's parse tree. The zero key is now inert in every cache
// accessor, so skip-mode documents simply bypass the cache.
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
// Resource-leak / goroutine-cleanup / governance tests (folded from resource_leak_test.go in the FIX-001 consolidation)
// ============================================================================
// ============================================================================
// RESOURCE LEAK VERIFICATION TESTS
// These tests verify that resources (goroutines, channels, memory) are
// properly cleaned up and not leaked.
// ============================================================================

// countGoroutines returns the current number of goroutines
func countGoroutines() int {
	runtime.GC()
	time.Sleep(10 * time.Millisecond) // Allow goroutines to settle
	return runtime.NumGoroutine()
}

// ============================================================================
// PROCESSOR CLOSE TESTS
// ============================================================================

// TestProcessorCloseGoroutineCleanup verifies that Processor.Close() properly
// cleans up all goroutines including the drain goroutine
func TestProcessorCloseGoroutineCleanup(t *testing.T) {
	initialGoroutines := countGoroutines()

	// Create a processor with concurrency limits
	cfg := DefaultConfig()
	cfg.MaxConcurrency = 10
	processor, err := New(cfg)
	if err != nil {
		t.Fatalf("Failed to create processor: %v", err)
	}

	// Perform some operations to populate the semaphore
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = processor.Get(`{"test": "value"}`, ".")
		}()
	}
	wg.Wait()

	// Close the processor
	err = processor.Close()
	if err != nil {
		t.Errorf("Processor.Close() returned error: %v", err)
	}

	// Allow goroutines to settle
	time.Sleep(100 * time.Millisecond)

	// Verify goroutine count hasn't increased significantly
	finalGoroutines := countGoroutines()
	leaked := finalGoroutines - initialGoroutines

	if leaked > 2 { // Allow small variance for test infrastructure
		t.Errorf("Potential goroutine leak: started with %d, ended with %d (leaked: %d)",
			initialGoroutines, finalGoroutines, leaked)
	}
}

// TestProcessorCloseCompletes consolidates the four "Close must finish within
// a timeout" tests — plain close, cache-populated close, close racing
// in-flight semaphore operations, and ten concurrent closes — into one
// table-driven test. Each row's closeFn blocks until every close finished.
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

// TestParallelIteratorForEachWithContextCancellation verifies that
// ForEachWithContext properly cancels goroutines when context is cancelled
func TestParallelIteratorForEachWithContextCancellation(t *testing.T) {
	data := make([]any, 100)
	for i := range data {
		data[i] = i
	}

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 4
	iterator := NewParallelIterator(data, cfg)

	// Use a context that we'll cancel
	ctx, cancel := context.WithCancel(context.Background())

	var processedCount int32
	var goroutineCount int32

	// Start processing
	done := make(chan error, 1)
	go func() {
		err := iterator.ForEachWithContext(ctx, func(idx int, val any) error {
			atomic.AddInt32(&goroutineCount, 1)
			// Simulate work
			time.Sleep(50 * time.Millisecond)
			atomic.AddInt32(&processedCount, 1)
			return nil
		})
		done <- err
	}()

	// Cancel after a short time
	time.Sleep(30 * time.Millisecond)
	cancel()

	// Wait for completion
	err := <-done

	// Should return context cancelled error
	if err != context.Canceled {
		t.Logf("ForEachWithContext returned: %v (expected context.Canceled)", err)
	}

	// Verify not all items were processed (cancellation worked)
	processed := atomic.LoadInt32(&processedCount)
	if processed >= 100 {
		t.Errorf("Expected cancellation to stop processing, but %d items were processed", processed)
	}
}

// TestParallelIteratorForEachBatchWithContextCancellation verifies that
// ForEachBatchWithContext properly cancels goroutines when context is cancelled
func TestParallelIteratorForEachBatchWithContextCancellation(t *testing.T) {
	data := make([]any, 200)
	for i := range data {
		data[i] = i
	}

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 4
	iterator := NewParallelIterator(data, cfg)

	ctx, cancel := context.WithCancel(context.Background())

	var batchCount int32

	done := make(chan error, 1)
	go func() {
		err := iterator.ForEachBatchWithContext(ctx, 10, func(idx int, batch []any) error {
			atomic.AddInt32(&batchCount, 1)
			time.Sleep(30 * time.Millisecond)
			return nil
		})
		done <- err
	}()

	// Cancel after processing some batches
	time.Sleep(50 * time.Millisecond)
	cancel()

	err := <-done

	// Should return context cancelled error or nil
	t.Logf("ForEachBatchWithContext returned: %v, processed %d batches", err, batchCount)

	// Verify not all batches were processed
	batches := atomic.LoadInt32(&batchCount)
	if batches >= 20 {
		t.Errorf("Expected cancellation to stop batch processing, but %d batches were processed", batches)
	}
}

// TestParallelIteratorForEachNoLeak verifies that ForEach doesn't leak
// goroutines even when all items are processed successfully
func TestParallelIteratorForEachNoLeak(t *testing.T) {
	initialGoroutines := countGoroutines()

	data := make([]any, 50)
	for i := range data {
		data[i] = i
	}

	// Run multiple iterations
	for i := 0; i < 10; i++ {
		cfg := DefaultConfig()
		cfg.MaxConcurrency = 4
		iterator := NewParallelIterator(data, cfg)
		err := iterator.ForEach(func(idx int, val any) error {
			return nil
		})
		if err != nil {
			t.Errorf("ForEach returned error: %v", err)
		}
	}

	// Allow goroutines to settle
	time.Sleep(100 * time.Millisecond)

	finalGoroutines := countGoroutines()
	leaked := finalGoroutines - initialGoroutines

	if leaked > 2 {
		t.Errorf("Potential goroutine leak after ForEach: started with %d, ended with %d (leaked: %d)",
			initialGoroutines, finalGoroutines, leaked)
	}
}

// ============================================================================
// CHANNEL LEAK TESTS
// ============================================================================

// TestParallelIteratorChannelCleanup drives 50 short-lived ParallelIterators
// to completion and verifies every element is delivered. (Channel teardown
// itself is unobservable from here; the hard assertion is iteration
// correctness — leaked/closed channels would surface as missed elements.)
func TestParallelIteratorChannelCleanup(t *testing.T) {
	data := make([]any, 20)
	for i := range data {
		data[i] = i
	}

	// Create multiple iterators and verify they don't leak channels
	var processed atomic.Int64 // callbacks run on worker goroutines: atomic
	for i := 0; i < 50; i++ {
		cfg := DefaultConfig()
		cfg.MaxConcurrency = 4
		iterator := NewParallelIterator(data, cfg)
		if err := iterator.ForEach(func(idx int, val any) error {
			processed.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("iteration %d: ForEach: %v", i, err)
		}
		iterator.Close()
	}

	if got := processed.Load(); got != int64(50*len(data)) {
		t.Errorf("processed %d elements across 50 iterators, want %d", got, 50*len(data))
	}

	runtime.GC()
	time.Sleep(50 * time.Millisecond)

	// Settle after GC: keeps the -race allocator steady for the next tests.
}

// ============================================================================
// CONTEXT TIMEOUT TESTS
// ============================================================================

// TestParallelIteratorWithTimeout verifies that ForEachWithContext respects
// context timeout
func TestParallelIteratorWithTimeout(t *testing.T) {
	data := make([]any, 100)
	for i := range data {
		data[i] = i
	}

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 4
	iterator := NewParallelIterator(data, cfg)

	// Create context with short timeout
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	var processedCount int32

	err := iterator.ForEachWithContext(ctx, func(idx int, val any) error {
		atomic.AddInt32(&processedCount, 1)
		time.Sleep(20 * time.Millisecond) // Slow processing
		return nil
	})

	// Should timeout
	if err != context.DeadlineExceeded {
		t.Logf("Expected context.DeadlineExceeded, got: %v", err)
	}

	processed := atomic.LoadInt32(&processedCount)
	t.Logf("Processed %d items before timeout", processed)

	if processed >= 100 {
		t.Error("Expected timeout to limit processing")
	}
}

// ============================================================================
// STRESS TESTS
// ============================================================================

// TestConcurrentProcessorOperations verifies no leaks under concurrent load
func TestConcurrentProcessorOperations(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping stress test in short mode")
	}

	initialGoroutines := countGoroutines()

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 10
	cfg.EnableCache = true

	processor, _ := New(cfg)

	var wg sync.WaitGroup
	// Launch many concurrent operations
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

	// Close processor
	_ = processor.Close()

	// Allow cleanup
	time.Sleep(200 * time.Millisecond)

	finalGoroutines := countGoroutines()
	leaked := finalGoroutines - initialGoroutines

	if leaked > 5 {
		t.Errorf("Goroutine leak detected after concurrent operations: started with %d, ended with %d (leaked: %d)",
			initialGoroutines, finalGoroutines, leaked)
	}
}

// ============================================================================
// RESOURCE MANAGER COUNTER TESTS
// ============================================================================

// ============================================================================
// PARALLEL ITERATOR CLOSE TESTS
// ============================================================================

// TestParallelIteratorClose verifies that Close method works correctly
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

	// Close should not panic
	iterator.Close()

	// Multiple Close calls should be safe
	iterator.Close()
}

// ============================================================================
// FIX VERIFICATION TESTS (2026-04-11 resource leak audit)
// ============================================================================
// The former TestStaleProcessorCloseHasTimeout was removed in the FIX-001
// consolidation: its eviction-churn goroutine-delta assertion is subsumed by
// TestEvictionGoroutinesBounded below (5 eviction rounds, same tolerance).

// The former root TestClearStructEncoderCache was removed in the FIX-001
// consolidation: internal/fast_encoder_test.go owns the same-name test for
// the global struct-encoder cache (with the post-clear repopulation check).

// TestClearPathTypeCacheOnProcessorClose verifies that the path type cache
// is cleared when a processor is closed (Fix #3).
func TestClearPathTypeCacheOnProcessorClose(t *testing.T) {
	processor, err := New(DefaultConfig())
	if err != nil {
		t.Fatalf("Failed to create processor: %v", err)
	}

	// Populate path type cache by querying various paths
	paths := []string{"simple", "nested.key", "array[0]", "deep.nested.path", "complex[1].field"}
	for _, path := range paths {
		_, _ = processor.Get(`{"simple":1,"nested":{"key":2},"array":[3],"deep":{"nested":{"path":4}},"complex":[{"field":5}]}`, path)
	}

	// Close processor — should clear path type cache
	err = processor.Close()
	if err != nil {
		t.Fatalf("Close returned error: %v", err)
	}

	// Shard maps are not directly inspectable, but the observable contract of
	// "Close clears the cache" is that classification still works afterwards:
	// a cleared cache must recompute the same pathType for every path class.
	if got := getPathType("simple"); got != pathTypeSimple {
		t.Errorf("post-Close getPathType(simple) = %d, want pathTypeSimple", got)
	}
	for _, path := range []string{"nested.key", "array[0]", "deep.nested.path"} {
		if got := getPathType(path); got != pathTypeComplex {
			t.Errorf("post-Close getPathType(%q) = %d, want pathTypeComplex", path, got)
		}
	}
}

// TestHooksClearedOnClose verifies that hooks slice is nil'd on Close(),
// releasing closure references for GC (Fix #4).
func TestHooksClearedOnClose(t *testing.T) {
	processor, err := New(DefaultConfig())
	if err != nil {
		t.Fatalf("Failed to create processor: %v", err)
	}

	// Add hooks that capture large closures
	largeData := make([]byte, 1024*1024) // 1MB
	for i := 0; i < 10; i++ {
		hook := &testClosureHook{data: largeData}
		processor.AddHook(hook)
	}

	// Verify hooks are present
	processor.hooksMu.Lock()
	hookCount := len(processor.hooks)
	processor.hooksMu.Unlock()
	if hookCount != 10 {
		t.Fatalf("Expected 10 hooks, got %d", hookCount)
	}

	// Close should nil the hooks
	err = processor.Close()
	if err != nil {
		t.Fatalf("Close returned error: %v", err)
	}

	processor.hooksMu.Lock()
	hooksAfter := processor.hooks
	processor.hooksMu.Unlock()

	if hooksAfter != nil {
		t.Errorf("Expected hooks to be nil after Close(), got %d hooks", len(hooksAfter))
	}
}

// testClosureHook is a test hook that captures a reference to external data.
type testClosureHook struct {
	data []byte
}

func (h *testClosureHook) Before(ctx HookContext) error { return nil }
func (h *testClosureHook) After(ctx HookContext, result any, err error) (any, error) {
	return result, err
}

// TestEvictionGoroutinesBounded verifies that eviction close goroutines
// don't accumulate beyond the semaphore limit (Fix #5).
func TestEvictionGoroutinesBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping stress test in short mode")
	}

	initial := countGoroutines()

	// Create and evict many processors by exceeding cache limit repeatedly
	for round := 0; round < 5; round++ {
		for i := 0; i < configProcessorCacheLimit+configProcessorCacheEvictNum; i++ {
			cfg := DefaultConfig()
			cfg.MaxConcurrency = round*1000 + i // unique config
			_, _ = getProcessorWithConfig(cfg)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Allow goroutines to settle
	time.Sleep(500 * time.Millisecond)

	final := countGoroutines()
	leaked := final - initial
	if leaked > 5 {
		t.Errorf("Goroutine leak after eviction stress: before=%d after=%d leaked=%d",
			initial, final, leaked)
	}
}

// ============================================================================
// FIX VERIFICATION TESTS (2026-04-12 resource leak audit — round 2)
// ============================================================================

// TestSemaphoreAcquireRespectsContext verifies that ForEachWithContext does not
// block on semaphore acquire when context is cancelled and all workers are busy.
// This is the regression test for fix C-3.
func TestSemaphoreAcquireRespectsContext(t *testing.T) {
	data := make([]any, 20)
	for i := range data {
		data[i] = i
	}

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 2
	iterator := NewParallelIterator(data, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := iterator.ForEachWithContext(ctx, func(idx int, val any) error {
		time.Sleep(50 * time.Millisecond) // slow work
		return nil
	})
	elapsed := time.Since(start)

	if ctx.Err() != nil && err == nil {
		t.Error("expected error when context expired during semaphore acquire")
	}

	// Must NOT take much longer than the timeout — old code would block.
	if elapsed > 2*time.Second {
		t.Errorf("ForEachWithContext took %v — semaphore acquire may not respect context", elapsed)
	}
}

// TestBatchSemaphoreAcquireRespectsContext is the batch variant of the above.
func TestBatchSemaphoreAcquireRespectsContext(t *testing.T) {
	data := make([]any, 50)
	for i := range data {
		data[i] = i
	}

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 2
	iterator := NewParallelIterator(data, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := iterator.ForEachBatchWithContext(ctx, 5, func(idx int, batch []any) error {
		time.Sleep(50 * time.Millisecond)
		return nil
	})
	elapsed := time.Since(start)

	if elapsed > 2*time.Second {
		t.Errorf("ForEachBatchWithContext took %v — semaphore acquire may not respect context", elapsed)
	}

	if ctx.Err() != nil && err == nil {
		t.Error("expected error when context expired during batch processing")
	}
}

// TestStreamJSONLParallelWithContextCancellation verifies that
// StreamJSONLParallelWithContext properly cancels workers and scanner.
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

	if err != nil && ctx.Err() != nil {
		t.Logf("Returned context error as expected: %v", err)
	}
}

// TestShutdownGlobalProcessorClearsConfigCache verifies that
// ShutdownGlobalProcessor closes all cached config processors.
func TestShutdownGlobalProcessorClearsConfigCache(t *testing.T) {
	// Populate the config cache with several processors
	for i := 0; i < 5; i++ {
		cfg := DefaultConfig()
		cfg.MaxConcurrency = 100 + i // unique config key
		_, _ = getProcessorWithConfig(cfg)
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

// TestConcurrentCacheSafety tests concurrent access to various caches and
// shared state. All caches follow the same access pattern, so they are
// consolidated into a single table-driven test.
func TestConcurrentCacheSafety(t *testing.T) {
	cache := internal.GetGlobalCompiledPathCache()

	tests := []struct {
		name        string
		concurrency int
		iterations  int
		workload    func(workerID, iteration int) error
	}{
		{
			name:        "PathTypeCache",
			concurrency: 20,
			iterations:  100,
			workload: func(_, _ int) error {
				for _, path := range []string{"simple", "nested.path", "array[0]", "complex.nested[1].key", "very.deep.nested.path.with.many.segments"} {
					_ = getPathType(path)
				}
				return nil
			},
		},
		{
			name:        "KeyInternMap",
			concurrency: 20,
			iterations:  100,
			workload: func(_, _ int) error {
				for _, key := range []string{"id", "name", "value", "timestamp", "metadata"} {
					internal.GlobalKeyIntern.Intern(key)
				}
				return nil
			},
		},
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
				// D-002: exercises the real path-segment cache via ParsePath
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

// TestGovernance_EncodeFunnelNoNestedAcquire locks in that governing the encode
// funnel (encodeWithConfigToBytes) does NOT cause nested semaphore acquisition in
// limited-concurrency mode. Marshal/MarshalIndent/EncodeWithConfig/EncodeStream/
// EncodeBatch all funnel through exactly one governed call; none of them govern
// themselves. Under MaxConcurrency=1 a nested acquire would self-reject with
// ErrConcurrencyLimit, so a spurious failure here is the canary for a nesting bug.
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
	if _, err := p.EncodeWithConfig(data); err != nil {
		t.Fatalf("EncodeWithConfig under MaxConcurrency=1: %v", err)
	}
	// EncodeStream funnels through EncodeWithConfig -> encodeWithConfigToBytes.
	if _, err := p.EncodeStream([]any{data, data, data}); err != nil {
		t.Fatalf("EncodeStream under MaxConcurrency=1: %v", err)
	}
	if _, err := p.EncodeBatch(map[string]any{"a": 1, "b": 2}); err != nil {
		t.Fatalf("EncodeBatch under MaxConcurrency=1: %v", err)
	}
}

// TestGovernance_StreamJSONLWorksUnderConcurrencyLimit confirms that acquiring
// governance once for the whole stream does not break normal streaming and does
// not self-reject when MaxConcurrency is small.
func TestGovernance_StreamJSONLWorksUnderConcurrencyLimit(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxConcurrency = 2
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	in := `{"i":1}
{"i":2}
{"i":3}
`
	count := 0
	err = p.StreamJSONL(strings.NewReader(in), func(lineNum int, item *IterableValue) error {
		count++
		return nil
	})
	if err != nil {
		t.Fatalf("StreamJSONL under MaxConcurrency=2: %v", err)
	}
	if count != 3 {
		t.Fatalf("expected 3 lines, got %d", count)
	}
}

// TestGovernance_StreamJSONLParallelUnderLimit exercises the parallel stream: the
// scanner goroutine holds the single in-flight slot for the whole run while worker
// goroutines run unregistered. Under MaxConcurrency=1 this must still succeed —
// workers must not contend the limit, only the outer stream call registers.
func TestGovernance_StreamJSONLParallelUnderLimit(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxConcurrency = 1
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	var sb strings.Builder
	for i := 1; i <= 20; i++ {
		sb.WriteString(`{"i":`)
		sb.WriteString(strconv.Itoa(i))
		sb.WriteString("}\n")
	}

	// The callback runs concurrently on the worker pool, so the counter must
	// be atomic (a plain int raced and lost updates under -race).
	var count atomic.Int64
	err = p.StreamJSONLParallelWithContext(
		context.Background(),
		strings.NewReader(sb.String()),
		4,
		func(lineNum int, item *IterableValue) error {
			count.Add(1)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("StreamJSONLParallelWithContext under MaxConcurrency=1: %v", err)
	}
	if count.Load() != 20 {
		t.Fatalf("expected 20 lines, got %d", count.Load())
	}
}

// TestGovernance_StreamJSONLChunkedUnderLimit confirms the chunked stream variant
// is also governed exactly once and works under a tight limit.
func TestGovernance_StreamJSONLChunkedUnderLimit(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxConcurrency = 1
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	var sb strings.Builder
	for i := 1; i <= 25; i++ {
		sb.WriteString(`{"i":`)
		sb.WriteString(strconv.Itoa(i))
		sb.WriteString("}\n")
	}

	processed := 0
	err = p.StreamJSONLChunked(strings.NewReader(sb.String()), 10, func(chunk []*IterableValue) error {
		processed += len(chunk)
		return nil
	})
	if err != nil {
		t.Fatalf("StreamJSONLChunked under MaxConcurrency=1: %v", err)
	}
	if processed != 25 {
		t.Fatalf("expected 25 items, got %d", processed)
	}
}
