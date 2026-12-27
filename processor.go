package json

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cybergodev/json/internal"
)

// Processor state constants for lifecycle management
const (
	processorStateActive        int32 = iota // 0: Processor is active and accepting operations
	processorStateClosing                    // 1: Processor is closing, no new operations
	processorStateClosed                     // 2: Processor is fully closed
	processorStateCloseTimedOut              // 3: Processor close timed out, resources not fully released
)

// Processor is the main JSON processing engine with thread safety and performance optimization
type Processor struct {
	config Config
	cache  *internal.CacheManager
	state  int32
	// activeOps uses atomic.Int64 (not a bare int64 + atomic funcs) so 8-byte alignment holds
	// on 32-bit platforms for any surrounding field layout — a bare int64 panics on GOARCH=386
	// when its offset lands on a non-8-byte boundary (internal/cache.go precedent).
	activeOps            atomic.Int64 // in-flight op count, lets Close() drain gracefully
	cleanupOnce          sync.Once
	deferredTeardownOnce sync.Once // one-shot post-CloseTimedOut resource release
	metrics              *processorMetrics
	// cacheLeased marks processors created (and stored) by getProcessorWithConfig as cache-resident.
	// Written by the creator before the sync.Map store publishes the processor (plain bool is safe: happens-before via the store),
	// read by releaseProcessorLease to make the release a no-op for default/user processors.
	cacheLeased bool
	// leaseCount counts cache handouts currently held by package-level callers (acquired at handout under configProcessorLeaseMu's read lock,
	// released when the call completes). Retired-processor close decisions read it under the lease mutex write lock:
	// the RLock-before-Load protocol guarantees any handout that observed a cache entry has completed its Add before the decision reads the count.
	leaseCount atomic.Int64
	// retiredByEviction is set when eviction/shutdown retires a still-leased processor (delete-from-cache done,
	// close deferred). The lease release path closes the processor when it observes retired && count==0;
	// the evictionLeaseFallbackDelay one-shot timer is the leak-proof backstop for a missed release.
	retiredByEviction atomic.Bool
	logger            atomic.Value // *slog.Logger - thread-safe logger storage
	securityValidator *securityValidator
	// Cached recursiveProcessor for reuse across operations (performance optimization)
	recursiveProcessor *recursiveProcessor
	// Extension points for hooks
	hooks   []Hook
	hooksMu sync.Mutex // protects hooks slice for concurrent AddHook
	// hasHooks is a lock-free fast-path gate for snapshotHooks: when false (the overwhelmingly common case —
	// a processor with no hooks registered), the per-operation snapshotHooks call returns nil without touching hooksMu.
	// Profiling showed that acquiring hooksMu on every Get/Set/Delete dominated CPU under concurrent load (~50% on BenchmarkConcurrent_Get),
	// even though the mutex protected nothing in the no-hook case. AddHook/Close update this flag under hooksMu,
	// so any reader that observes true also observes the populated slice (happens-before via the lock).
	hasHooks atomic.Bool
	// Cached processor ID to avoid fmt.Sprintf on every log call
	processorID string
}

type processorMetrics struct {
	operationCount    int64
	errorCount        int64
	lastOperationTime int64
	// operationWindow is the ops-per-second rate cap from Config.MaxOperationsPerSecond; 0 = disabled.
	operationWindow int64
	// concurrencyLimit/concurrentOps form an atomic counting semaphore that caps in-flight operations at MaxConcurrency.
	// Replacing the previous buffered-channel semaphore removes the channel's internal mutex from the hot path —
	// under high parallelism that lock dominated CPU. This is a SOFT limit: acquire rejects when full (never blocks),
	// matching the channel's non-blocking select semantics.
	concurrencyLimit int64 // immutable after construction;
	// 0 = unlimited (defensive only — Config validation maps non-positive MaxConcurrency to the default, so New never produces 0)
	concurrentOps int64 // atomic: current in-flight (semaphore-acquired) ops
	collector     *internal.MetricsCollector
	enabled       bool // Flag to enable/disable metrics collection
}

// New creates a JSON processor from the given configuration, or from DefaultConfig() when none is supplied.
// Invalid values are silently clamped to valid ranges (see Config.Validate — the validate-and-clamp authority; it never errors on a value config),
// so the returned error is a forward-compatibility guard: always check it. Always call Close() when done to release resources.
//
// Example:
//
//	// Using default configuration
//	processor, err := json.New()
//	if err != nil {
//	 // Handle configuration error
//	}
//	defer processor.Close()
//
//	// With custom configuration
//	cfg := json.DefaultConfig()
//	cfg.CreatePaths = true
//	cfg.EnableCache = true
//	processor, err = json.New(cfg)
//
//	// Using preset configuration
//	processor, err = json.New(json.SecurityConfig())
func New(cfg ...Config) (*Processor, error) {
	var config Config
	if len(cfg) > 0 {
		// CONCURRENCY: deep-copy the caller's config (Clone) so the processor never aliases
		// caller-owned maps/slices (CustomEscapes, AdditionalDangerousPatterns, AllowedFileDirs) —
		// a post-New caller-side mutation would otherwise race concurrent
		// reads, and Validate's in-place clamping would rewrite the caller's map.
		// New is a cold path; Clone allocates only for non-nil reference fields.
		config = *cfg[0].Clone()
	} else {
		config = DefaultConfig()
	}

	// Validate configuration and apply corrections for invalid values
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}

	// Resolve an unset cache size on the BAKED copy so stats/derived readers report the
	// size actually in effect (GetStats().MaxCacheSize): a zero MaxCacheSize with
	// EnableCache on builds a default-sized cache (internal defaultCacheEntrySize, 128),
	// and reporting 0 against a 128-entry cache misleads capacity planning. Validate
	// deliberately keeps the zero (the "minimal default-sized cache" contract — no
	// warning); this normalization is post-Validate, processor-private. The 128 mirrors
	// defaultCacheSize and internal.defaultCacheEntrySize — keep the three in step.
	if config.EnableCache && config.MaxCacheSize <= 0 {
		config.MaxCacheSize = defaultCacheSize
	}

	p := &Processor{
		config:            config,
		cache:             internal.NewCacheManager(config.EnableCache, config.MaxCacheSize, config.CacheTTL),
		securityValidator: validatorSpecFromConfig(&config).newValidator(),
		metrics: &processorMetrics{
			operationWindow:  int64(config.MaxOperationsPerSecond), // 0 = disabled
			concurrencyLimit: int64(config.MaxConcurrency),
			enabled:          config.EnableMetrics,
		},
	}

	// Initialize logger atomically for thread safety
	p.logger.Store(slog.Default().With("component", "json-processor"))

	// Install hooks supplied through Config.Hooks. AddHook replaces p.hooks with a fresh slice
	// on every call, so a defensive copy keeps the processor's hook list independent
	// of the caller's Config slice after construction (and immune to a later AddHook
	// on the same Config value).
	if len(config.Hooks) > 0 {
		p.hooks = make([]Hook, len(config.Hooks))
		copy(p.hooks, config.Hooks)
	}
	// Seed the lock-free hook gate so the first operation does not need to acquire hooksMu
	// to discover hooks are present.
	p.hasHooks.Store(len(p.hooks) > 0)

	// Only create metrics collector if metrics are enabled
	if config.EnableMetrics {
		p.metrics.collector = internal.NewMetricsCollector()
	}

	// Initialize cached recursiveProcessor for reuse
	p.recursiveProcessor = newRecursiveProcessor(p)

	// Cache processor ID to avoid fmt.Sprintf per log call
	p.processorID = fmt.Sprintf("proc_%p", p)

	return p, nil
}

// configPool reuses Config objects across prepareOptions/releaseConfig cycles;
// releaseConfig must clear every reference field before Put so a pooled Config never leaks prior-call data.
var configPool = sync.Pool{
	New: func() any {
		return new(Config)
	},
}

// defaultConfigSingleton is the shared, immutable default Config handed out by prepareOptions when no options are supplied.
// Returning this single address lets callers detect the default config with a pointer comparison instead of a 40+ field scan (see createCacheKeyWithHash).
// It MUST stay immutable: releaseConfig skips it, and no operation-path code mutates the returned options.
var defaultConfigSingleton = cachedDefaultConfigValue

// releaseConfig returns a pooled Config, clearing all reference-type fields first to prevent data leaks back into the pool.
// SECURITY: Must clear all map/slice/interface fields to avoid cross-request contamination.
// PERFORMANCE: Only nil out reference-type fields instead of full DefaultConfig() copy.
func releaseConfig(cfg *Config) {
	if cfg == nil || cfg == &defaultConfigSingleton {
		// nil, or the shared immutable default — never pool/mutate the singleton.
		return
	}
	// Clear reference-type fields to prevent data leaks, plus the string
	// fields Indent/Prefix so their backing data is released too. Other value
	// fields (bool, int, time.Duration) don't need clearing.
	cfg.CustomEscapes = nil
	cfg.AdditionalDangerousPatterns = nil
	cfg.AllowedFileDirs = nil
	cfg.Hooks = nil
	cfg.CustomPathParser = nil
	cfg.Indent = ""
	cfg.Prefix = ""
	configPool.Put(cfg)
}

// prepareOptions prepares and validates processor options. Accepts Config values and returns a pointer for internal use.
// PERFORMANCE: When no options are provided, returns the shared, immutable default-config singleton —
// no allocation, no validation, and a pointer that downstream hot paths can test against &defaultConfigSingleton in O(1).
// SECURITY: Clears reference fields from pooled objects to prevent leaks.
func (p *Processor) prepareOptions(cfg ...Config) (*Config, error) {
	if len(cfg) == 0 {
		return &defaultConfigSingleton, nil
	}
	c := configPool.Get().(*Config)
	*c = cfg[0]
	if err := c.Validate(); err != nil {
		releaseConfig(c)
		return nil, err
	}
	return c, nil
}

// mergeOptionsWithOverride creates a new Config with overrides applied. When opts is supplied it clones opts[0];
// otherwise it starts from the processor's own configuration,
// so the convenience wrappers (SetCreate, SetMultipleCreate, DeleteClean) preserve the processor's baked-in limits and security settings instead of silently replacing them with DefaultConfig.
func (p *Processor) mergeOptionsWithOverride(opts []Config, override func(*Config)) Config {
	var result Config
	if len(opts) > 0 {
		result = *(&opts[0]).Clone()
	} else {
		result = *p.config.Clone()
	}
	override(&result)
	return result
}

// resolveBoolOption applies the field-resolution rule to a boolean config switch: a per-call Config REPLACES the setting;
// with no cfg the processor's baked value applies. Every boolean option read must go through this helper.
func resolveBoolOption(hasCfg bool, perCall, baked bool) bool {
	if hasCfg {
		return perCall
	}
	return baked
}

// acquireSemaphore reserves a concurrency slot. Returns nil on success.
// Returns ErrConcurrencyLimit when MaxConcurrency concurrent operations are running.
//
// PERFORMANCE: implemented as an atomic counter rather than a buffered channel.
// The channel's internal lock contended heavily under parallel load; atomics avoid it.
// This is a non-blocking (soft) limit: reject immediately when at capacity.
func (p *Processor) acquireSemaphore() error {
	if p == nil || p.metrics == nil {
		return nil
	}
	m := p.metrics
	if m.concurrencyLimit <= 0 {
		return nil // unlimited
	}
	// AddInt64 returns the new count. If it exceeds the limit, back out and reject.
	if atomic.AddInt64(&m.concurrentOps, 1) > m.concurrencyLimit {
		atomic.AddInt64(&m.concurrentOps, -1)
		return &JsonsError{
			Op:      "concurrency",
			Message: fmt.Sprintf("max concurrent operations (%d) reached", m.concurrencyLimit),
			Err:     ErrConcurrencyLimit,
		}
	}
	return nil
}

// releaseSemaphore releases a previously acquired concurrency slot.
func (p *Processor) releaseSemaphore() {
	if p == nil || p.metrics == nil {
		return
	}
	if p.metrics.concurrencyLimit > 0 {
		atomic.AddInt64(&p.metrics.concurrentOps, -1)
	}
}

// beginGovernedOp is the shared concurrency-governance prologue for operations.
// It registers the in-flight op (so Close() can drain it via waitForActiveOps) and acquires the concurrency semaphore.
// On success the caller MUST defer endGovernedOp() to release both.
//
// Get/Set/Delete route through it (Set/Delete via prepareOperation);
// SetMultiple uses it directly because it validates multiple paths and cannot reuse prepareOperation's single-path validation.
//
// Registration is race-free without a mutex: the closed state is verified AFTER incrementing activeOps,
// and any failure path after the increment backs the counter out.
// This lets Close() never observe a false "zero in-flight" while an operation that will still proceed is mid-registration.
// The former pre-increment checkClosed was redundant with this post-increment check on every
// operation path (an open processor is the hot case, and the closed processor it rejected early
// now pays two extra counter RMWs on a cold error path instead) — one shared-line atomic load
// less per operation.
//
// PERFORMANCE: split into a begin/end pair rather than returning a closure.
// A returned func() escapes on every call (one heap allocation per governed op);
// deferring the bound method p.endGovernedOp() instead is open-coded by the compiler — allocation-free on the hot path.
func (p *Processor) beginGovernedOp() error {
	// NIL-RECEIVER GUARD: sibling nil-tolerant methods (checkClosed/Close/GetStats/
	// acquireSemaphore) turn a nil *Processor into ErrProcessorClosed; without this the
	// activeOps deref panicked and the entry recover nets mis-classified the failure as
	// errInternalPanic. Mirror checkClosed's contract so errors.Is(ErrProcessorClosed)
	// classifies uniformly on every entry point.
	if p == nil {
		return &JsonsError{Op: "check_closed", Message: "processor is nil", Err: ErrProcessorClosed}
	}
	p.activeOps.Add(1)
	// Check after incrementing: back out if Close() has begun (or already finished) in the window.
	if err := p.checkClosed(); err != nil {
		p.abandonGovernedOp()
		return err
	}
	if err := p.acquireSemaphore(); err != nil {
		p.abandonGovernedOp()
		return err
	}
	return nil
}

// endGovernedOp releases the in-flight-op registration and concurrency slot acquired by beginGovernedOp.
// Kept small so it inlines and the defer in callers stays open-coded (allocation-free).
//
// When a Close() timed out waiting for this op (state CloseTimedOut) and this is the LAST in-flight op,
// run the deferred resource teardown that Close had to skip. The state check runs only after the decrement reaches zero,
// so the common path pays one atomic load.
func (p *Processor) endGovernedOp() {
	p.releaseSemaphore()
	if p.activeOps.Add(-1) == 0 && atomic.LoadInt32(&p.state) == processorStateCloseTimedOut {
		p.finishDeferredTeardown()
	}
}

// abandonGovernedOp backs out an in-flight-op registration that failed inside beginGovernedOp before reaching its defer endGovernedOp point.
// The teardown tail mirrors endGovernedOp: a bare -1 here could strand the LAST phantom count while state is already CloseTimedOut —
// Close's single post-timeout recheck would then never observe the zero crossing,
// and releaseProcessorResources (cache cleanup goroutine, validation cache) would stay alive until process exit.
// deferredTeardownOnce keeps the extra trigger idempotent.
func (p *Processor) abandonGovernedOp() {
	if p.activeOps.Add(-1) == 0 && atomic.LoadInt32(&p.state) == processorStateCloseTimedOut {
		p.finishDeferredTeardown()
	}
}

// prepareOperation prepares, governs, and validates a single-path operation.
// It acquires concurrency governance (in-flight registration + semaphore via beginGovernedOp),
// prepares and validates options, then validates input and path via the shared helper (handles SkipValidation).
//
// On success it returns the prepared options and the document's identity hash
// when the result cache is enabled (computed ONCE here, shared with the validation prehash —
// validation skips its internal full-document scan —
// and reused by the mutation callers for cache invalidation instead of re-hashing there).
// The hash is 0 when EnableCache is off; callers must not use it in that case.
// The caller MUST defer p.endGovernedOp() and releaseConfig(options) — in that registration order,
// so they unwind in the correct reverse-acquire sequence (the LAST registered defer runs FIRST: options are released before the governance slot).
// On failure every acquired resource is released here and a non-nil error is returned.
// Replaces the previous closure-returning form so no cleanup closure escapes to the heap.
func (p *Processor) prepareOperation(jsonStr, path string, cfg ...Config) (*Config, uint64, error) {
	if err := p.beginGovernedOp(); err != nil {
		return nil, 0, err
	}

	options, err := p.prepareOptions(cfg...)
	if err != nil {
		p.endGovernedOp()
		return nil, 0, err
	}

	// Hash the document once when the result cache is enabled and feed
	// it to validation (mirrors Get's pattern). The mutation callers
	// (Set/Delete) reuse the same hash for invalidateJSONCacheHashed — one
	// full-document scan per mutation instead of two (validation + invalidation).
	jsonHash := uint64(0)
	if p.config.EnableCache {
		jsonHash = hashStringToUint64(jsonStr)
	}

	// Validate input and path via the shared helper (handles SkipValidation).
	// This is the same logic Get uses, keeping all operations consistent.
	if err := p.validateOperationInputHashed(jsonStr, path, options, jsonHash, p.config.EnableCache); err != nil {
		releaseConfig(options)
		p.endGovernedOp()
		return nil, 0, err
	}

	return options, jsonHash, nil
}

// effectiveSkipValidation reports whether validation should be skipped for an operation running under options: either the per-call cfg asked for it,
// or no cfg was supplied and the processor's own baked configuration did.
func (p *Processor) effectiveSkipValidation(options *Config) bool {
	return options.SkipValidation ||
		(options == &defaultConfigSingleton && p.config.SkipValidation)
}

// opMetrics carries the per-operation metrics state shared by the governed path operations (Get/GetMultiple/Set/SetMultiple/Delete) —
// collector handle and start time. A nil *opMetrics means metrics are disabled; every consumer must tolerate nil.
type opMetrics struct {
	collector *internal.MetricsCollector
	startTime time.Time
}

// beginOpMetrics snapshots the collector and opens a concurrent operation.
// Returns nil (allocation-free) when metrics are disabled; the epilogue closure should be registered only on a non-nil result.
func (p *Processor) beginOpMetrics() *opMetrics {
	if p.metrics == nil || !p.metrics.enabled {
		return nil
	}
	c := p.metrics.collector
	if c == nil {
		return nil
	}
	c.StartConcurrentOperation()
	return &opMetrics{collector: c, startTime: time.Now()}
}

// endOpMetrics closes the concurrent operation, records latency/outcome,
// and emits the slow-operation log (Debug normally, Warn past slowOperationThreshold) —
// the shared epilogue of the five governed path operations. failed reports whether the operation returned an error.
// Callers pass err through a closure (defer arguments evaluate at registration).
// The log intentionally runs after RecordOperation: it reads only the elapsed duration.
func (m *opMetrics) endOpMetrics(p *Processor, op, path string, failed bool) {
	if m == nil {
		return
	}
	m.collector.EndConcurrentOperation()
	duration := time.Since(m.startTime)
	m.collector.RecordOperation(duration, !failed, 0)
	p.logOperation(context.Background(), op, path, duration)
}

// mutationResultString is the shared re-encode tail of the mutation operations (Set/SetMultiple/Delete/ForeachReturn): FastMarshal the modified tree honoring the effective EscapeHTML option.
// With escaping on (the default) the HTML escape is FUSED into the encode pass (FastMarshalToStringHTMLEscaped) rather than a separate scan-and-escape post-pass;
// with escaping off, raw output. <style escapes already present in the input stay escaped (parse → tree → encode re-emits them as \u00XX).
// Size gating stays with the callers so the limit sees the final bytes, matching the encode funnel.
//
// maxDepth is the effective MaxNestingDepthSecurity scan cap: the re-encode must not emit a document deeper than the library's own read-back gate would accept,
// so the encoder cap is clamped to the caller's configured scan cap (they coincide at the default 200; a tightened cap without this clamp let Set emit documents Get then rejects with ErrDepthLimit).
func mutationResultString(data any, escapeHTML bool, maxDepth int) (string, error) {
	// Both internal calls surface the fast encoder's NaN/±Inf marker directly (no funnel
	// fallback) — map it to the documented library type, see unsupportedValueErrorFrom.
	if escapeHTML {
		s, err := internal.FastMarshalToStringHTMLEscapedCapped(data, maxDepth)
		return s, unsupportedValueErrorFrom(err)
	}
	s, err := internal.FastMarshalToStringCapped(data, maxDepth)
	return s, unsupportedValueErrorFrom(err)
}

// effectiveMutationEncodeDepth reports the scan-cap-derived encode depth for mutation results: the validated MaxNestingDepthSecurity when set,
// otherwise the package default.
func (p *Processor) effectiveMutationEncodeDepth() int {
	if p.config.MaxNestingDepthSecurity > 0 {
		return p.config.MaxNestingDepthSecurity
	}
	return DefaultMaxNestingDepth
}

// effectiveMutationEncodeDepthFor is the cfg-aware variant for calls that accept a per-call
// Config: a supplied MaxNestingDepthSecurity wins, else the baked value applies. The
// input-side validation already enforced the per-call cap (buildTransientValidator), so the
// output re-encode must use the SAME effective value — the baked-only variant made a
// per-call-loosened cap pass validation and then fail at the re-encode stage, while Get on
// the same document with the same cfg succeeded.
func (p *Processor) effectiveMutationEncodeDepthFor(hasCfg bool, options *Config) int {
	if hasCfg && options.MaxNestingDepthSecurity > 0 {
		return options.MaxNestingDepthSecurity
	}
	return p.effectiveMutationEncodeDepth()
}

// effectiveMaxBatchSize resolves the batch ceiling: a per-call cfg REPLACES the processor's baked MaxBatchSize,
// no cfg keeps the baked value —
// the same resolution the four guarded operations (ProcessBatch/GetMultiple/SetMultiple/WarmupCache) previously hand-copied.
func (p *Processor) effectiveMaxBatchSize(options *Config, hasCfg bool) int {
	if hasCfg {
		return options.MaxBatchSize
	}
	return p.config.MaxBatchSize
}

// guardMutationOutput is the shared output tail of the mutation family: the encode-funnel size gate plus the critical-pattern result guard,
// each with the error count the hand-copied tails kept.
// Consolidated from five copies (Set/SetMultiple/Delete×2/ ForeachReturn) whose divergence was already visible: the Delete fast path bypassed mutationOutputMaxSize with p.config.MaxJSONSize —
// equivalent only while that path requires len(cfg)==0, an invariant the helper makes irrelevant.
// countErrors carries the one real divergence the copies had: ForeachReturn deliberately does NOT count these failures.
func (p *Processor) guardMutationOutput(op, path, result string, options *Config, hasCfg bool, countErrors bool) error {
	if err := p.checkMutationOutputSize(result, p.mutationOutputMaxSize(options, hasCfg), op, path); err != nil {
		if countErrors {
			p.incrementErrorCount()
		}
		return err
	}
	// re-gate the mutation RESULT on the read funnel's full enforced-pattern verdict
	// (guardMutationResultCritical). Input validation already rejected the document, so only
	// this call's path/value/root-replace (or callback) can introduce a pattern into the
	// output; without the gate the mutation could emit a document the library itself refuses
	// to read back. SkipValidation skips the guard exactly like the input-side scan;
	// DisableDefaultPatterns keeps the critical tier enforced (input-funnel parity).
	if !p.effectiveSkipValidation(options) {
		if gerr := p.securityValidatorFor(options).guardMutationResultCritical(op, path, result); gerr != nil {
			if countErrors {
				p.incrementErrorCount()
			}
			return gerr
		}
	}
	return nil
}

// sharedOpTail carries the handles the shared governed-op tail (delegation check → operation count → metrics → hooks) produces for Get/GetMultiple/Set/SetMultiple/Delete,
// so the four steps cannot drift apart across the hand-rolled prologues.
type sharedOpTail struct {
	// delegate is non-nil when the operation must be handed to the per-call CustomPathParser processor:
	// register the Close defer, return tail.delegate.<Method>(...), and skip the metrics/hook defers —
	// delegated ops are never counted, measured, or hooked here (historical contract: p must not count an op it hands off,
	// and q does its own counting).
	delegate *Processor
	// metrics is nil when metrics are disabled; register endOpMetrics only on non-nil.
	metrics *opMetrics
	// hooks is empty when no hooks apply; register the After defer only then.
	hooks   hookChain
	hookCtx HookContext
}

// beginSharedOpTail runs the post-options prologue shared by Get/GetMultiple/SetMultiple: per-call CustomPathParser delegation check,
// rate limiting, operation count, metrics begin, and hooks collection + executeBefore.
// Call it AFTER governance and prepareOptions with releaseConfig already deferred — rate limiting runs INSIDE,
// right after the delegation check (a delegated op consumes neither this processor's rate window nor its stats).
// Error paths increment the error counter EXCEPT the rate-limit rejection,
// which is a governance rejection and stays uncounted (like ErrConcurrencyLimit);
// the caller returns immediately without registering further defers.
//
// On success the caller registers, in order: the delegate return+Close when delegate is non-nil (skipping the two defers below),
// then the metrics defer when metrics is non-nil, then the hooks After defer when hooks is non-empty —
// preserving the historical unwind order (hooks → metrics → releaseConfig → endGovernedOp).
// zeroSharedOpTail is the shared read-only empty tail handed out when metrics are disabled and no hooks apply —
// the default configuration. Every caller only READS the returned tail's fields (all nil/empty here),
// so sharing one zero value removes the per-operation heap allocation beginSharedOpTail otherwise pays on the Get/GetMultiple/SetMultiple hot path.
// It must never be written through: any caller needing to populate fields gets a fresh &sharedOpTail{} below.
var zeroSharedOpTail sharedOpTail

func (p *Processor) beginSharedOpTail(operation, jsonStr, pathLabel string, value any, options *Config) (*sharedOpTail, error) {
	// Per-call custom parser: delegate (see delegateForPerCallParser). The delegation-aware
	// order used by Delete/Set is the reference — nothing below runs on this path.
	if q, derr := p.delegateForPerCallParser(options); derr != nil || q != nil {
		if derr != nil {
			p.incrementErrorCount()
			return nil, derr
		}
		return &sharedOpTail{delegate: q}, nil
	}

	// Rate limiting AFTER the delegation check, BEFORE counting — the Set/Delete order: a
	// delegated op hands off to q and consumes neither this processor's rate window nor its
	// stats. No-op unless operationWindow > 0 (disabled by default).
	if p.metrics.operationWindow > 0 {
		if err := p.checkRateLimit(); err != nil {
			return nil, err
		}
	}

	// Increment operation counter for statistics — AFTER delegation and rate limiting, so p
	// does not count an op it hands off to q (and q counts the same op itself).
	p.incrementOperationCount()

	// Metrics + slow-operation-log epilogue handles — the caller registers the defer
	// (defers must live in the caller's frame for the named-return error flag).
	// PERFORMANCE: with metrics disabled and no hooks (the default), reuse the shared
	// zero-value tail instead of allocating one per operation.
	metrics := p.beginOpMetrics()
	hooks := p.hooksForOptions(options)
	if metrics == nil && len(hooks) == 0 {
		return &zeroSharedOpTail, nil
	}
	tail := &sharedOpTail{metrics: metrics, hooks: hooks}

	// Run registered hooks around the operation. A Before hook may abort the operation
	// by returning an error; an After hook may observe or transform the result/error.
	// Per-call cfg.Hooks are merged with the processor's hooks (hooksForOptions).
	if len(tail.hooks) > 0 {
		tail.hookCtx = HookContext{
			Operation: operation,
			JSONStr:   jsonStr,
			Path:      pathLabel,
			Value:     value,
			Config:    options,
			StartTime: time.Now(),
		}
		if hookErr := tail.hooks.executeBefore(tail.hookCtx); hookErr != nil {
			p.incrementErrorCount()
			// Balance the metrics slot begun above: the caller never registers the
			// endOpMetrics defer on this abort path. Recording here with failed=true
			// reproduces the pre-consolidation behavior exactly — the hand-rolled
			// prologues registered the metrics defer BEFORE hooks, so Before-aborts
			// released the concurrent-op slot and recorded a failed sample.
			if tail.metrics != nil {
				tail.metrics.endOpMetrics(p, operation, pathLabel, true)
			}
			return nil, hookErr
		}
	}
	return tail, nil
}

// opEpilogue returns the single epilogue closure for the caller to defer,
// replacing the five hand-registered metrics/hook defer pairs (M17 — the copies had already drifted: a label literal vs the opName* constant, and a batch label formatted twice).
// Inside the closure, hooks apply FIRST and see the raw result (applyAfter mutates the caller's named returns; nil when hooks are absent),
// then metrics record the FINAL error flag — reproducing the historical unwind order (hooks → metrics) exactly.
//
// PANIC ACCURACY: this closure registers AFTER the caller's recover net, so on a panic
// unwind it runs FIRST — at that moment the named returns still hold their pre-panic
// values (err == nil), and without conversion the epilogue would record a SUCCESS
// metrics sample for a failed operation and After hooks would observe a clean run.
// The closure therefore converts the in-flight panic with recover() FIRST (failedNow),
// so METRICS record a failure sample; After hooks still observe the caller's raw returns
// (applyAfter runs before any conversion, so hooks see a clean run on the panic path — a
// known, deliberate accuracy limit), and the closure RE-PANICS the same value so the
// caller's recover net still converts it to the documented error unchanged. On the
// normal path recover() returns nil and the closure behaves exactly as before.
func (p *Processor) opEpilogue(tail *sharedOpTail, operation, label string, failed func() bool, applyAfter func()) func() {
	return func() {
		// recover() is effective here: during unwind this closure IS a deferred function
		// of the panicking frame. panic(nil) is a *runtime.PanicNilError since Go 1.21,
		// so a non-nil recover unambiguously means an in-flight panic.
		panicVal := recover()
		failedNow := panicVal != nil
		if applyAfter != nil {
			applyAfter()
		}
		if tail.metrics != nil {
			tail.metrics.endOpMetrics(p, operation, label, failed() || failedNow)
		}
		if failedNow {
			// Restore the unwind: the caller's recover net (registered first, runs last)
			// converts the same value to recoverInternalPanic — the caller-visible error
			// is byte-identical to the no-epilogue path.
			panic(panicVal)
		}
	}
}

// parseWithDocumentCache is the single lookup→parse→sensitive-gate→store funnel shared by Get,
// PreParse and GetCompiled — previously hand-copied at three sites whose comments cross-referenced "the Get funnel",
// the exact drift-prone pattern this closes. The copies had already diverged in three inobservable-but-real ways, resolved here:
//   - the sensitive-data scan is gated on EnableCache (PreParse's shape):
//     with the cache off the store would no-op anyway,
//     so Get's old always-scan form paid a tree walk for nothing;
//   - countParseErrors reproduces Get's incrementErrorCount on the parse failure —
//     PreParse and GetCompiled never counted;
//   - parsePath feeds parseJSON's error Path (Get passes the read path; the others "").
func (p *Processor) parseWithDocumentCache(jsonStr, parseOp, parsePath string, options *Config, key internal.CacheKey, countParseErrors bool) (any, error) {
	if cachedData, ok := p.getCachedResult(key); ok {
		return cachedData, nil
	}
	// parseJSON (not p.Parse): the input was already validated by the caller's funnel, and
	// dereferencing options into p.Parse would build a transient securityValidator and re-run
	// the full uncached validation on every parse-cache miss.
	data, err := p.parseJSON(jsonStr, parseOp, parsePath, options)
	if err != nil {
		if countParseErrors {
			p.incrementErrorCount()
		}
		return nil, err
	}
	// Cache parsed data — sensitive-data gated: the parse entry holds the ENTIRE decoded
	// document (PANs, credentials, PII included) for the entry's TTL, so the result-cache rule
	// ("don't cache potentially sensitive data") must reach it too; a refused entry simply
	// re-parses per call. The len(jsonStr) floor charges the entry at least the source size —
	// a decoded tree costs at least roughly the JSON bytes, so the admission gate's ceiling
	// holds even when the document's bulk sits below the estimator's node budget. Inert on a
	// zero key (SkipValidation) or a disabled cache.
	if p.config.EnableCache && !p.containsSensitiveData(data) {
		p.setCachedResultInternal(key, data, len(jsonStr))
	}
	return data, nil
}

// validateOperationInputHashed validates JSON input and path for an operation. Handles the SkipValidation flag: when true,
// only essential size/depth checks run.
// It reuses a caller-held document hash: callers that already computed hashStringToUint64(jsonStr) for cache keys hand it here so the input is identity-hashed once instead of twice per operation.
// hasHash reports whether jsonHash was computed — with false the validation paths hash internally.
func (p *Processor) validateOperationInputHashed(jsonStr, path string, options *Config, jsonHash uint64, hasHash bool) error {
	if !p.effectiveSkipValidation(options) {
		var err error
		if hasHash {
			err = p.validateInputForOptionsHashed(jsonStr, options, jsonHash)
		} else {
			err = p.validateInputForOptions(jsonStr, options)
		}
		if err != nil {
			return err
		}
		if !isSimplePropertyAccess(path) {
			// Parser-aware: a custom-path-parser processor must accept the same paths here
			// that CompilePath accepts (see validatePathForOptions).
			if err := p.validatePathForOptions(path, options); err != nil {
				return err
			}
		}
	} else {
		if err := p.validateInputEssentialFor(jsonStr, options); err != nil {
			return err
		}
		// SkipValidation skips input size/depth/security checks for performance,
		// but path SYNTAX is still validated. Syntax validation is a cheap single
		// pass and prevents silent data corruption: without it a non-numeric array
		// index like "arr[xyz]" is coerced to index 0 and overwrites existing
		// data, and an out-of-range index can trigger multi-GB allocations.
		if !isSimplePropertyAccess(path) {
			if err := p.validatePathForOptions(path, options); err != nil {
				return newPathError(path, err.Error(), ErrInvalidPath)
			}
		}
	}
	return nil
}

// parseJSON parses a JSON string into a Go value using the appropriate path.
// The fast json.Unmarshal path keys off pointer-identity with the shared default singleton:
// when `options == &defaultConfigSingleton` the caller passed no per-call config
// (prepareOptions/prepareOperation return the singleton exactly when len(cfg)==0).
//
// Number preservation follows the field-resolution rule — a per-call cfg REPLACES the setting,
// and with no cfg the processor's baked configuration applies. All callers validate input first (validateOperationInput),
// so the preserving branch decodes directly instead of re-validating through p.Parse (which would also route every call through a transient securityValidator).
func (p *Processor) parseJSON(jsonStr, op, path string, options *Config) (any, error) {
	// Via the shared resolver: a per-call cfg REPLACES the setting; with no cfg the processor's
	// baked configuration applies. The default singleton's pointer identity
	// is the has-cfg signal.
	hasCfg := options != nil && options != &defaultConfigSingleton
	perCall := false
	if hasCfg {
		perCall = options.PreserveNumbers
	}
	preserveNumbers := resolveBoolOption(hasCfg, perCall, p.config.PreserveNumbers)

	if !preserveNumbers {
		// fast-line decode: the reflection-free line parser decodes the document when it can
		// guarantee exact json.Unmarshal-into-any parity (pinned by FuzzFastLineParity), at a
		// fraction of the stdlib decoder's per-document allocations. The parser only READS the
		// bytes (every string/number it emits is copied), so the zero-copy StringToBytes view is
		// safe; any bail falls to the stdlib decode below, which then produces the exact
		// historical verdict and error text — parity holds in one direction, like the JSONL and
		// preserve fast paths.
		v, ok := parseFastLineAny(jsonStr)
		if ok {
			return v, nil
		}
		// The fallback's interface variable is declared HERE (not hoisted above the fast path):
		// an escape-bound `any` declared before the branch heap-allocates on entry even when the
		// fast path returns without it.
		var data any
		if err := json.Unmarshal(internal.StringToBytes(jsonStr), &data); err != nil {
			return nil, &JsonsError{
				Op:      op,
				Path:    path,
				Message: fmt.Sprintf("failed to parse JSON: %v", err),
				Err:     ErrInvalidJSON,
			}
		}
		return data, nil
	}
	data, err := newNumberPreservingDecoder(true).decodeToAny(jsonStr)
	if err != nil {
		return nil, &JsonsError{
			Op:      op,
			Path:    path,
			Message: fmt.Sprintf("failed to parse JSON: %v", err),
			Err:     ErrInvalidJSON,
		}
	}
	return data, nil
}

// parseFastLineAny is the fast-line decode shared by parseJSON and unmarshalRootObject : the reflection-free line parser when it can guarantee exact stdlib parity (pinned by FuzzFastLineParity);
// ok=false reports a bail to the caller's stdlib fallback, which then produces the exact historical verdict and error text.
func parseFastLineAny(jsonStr string) (v any, ok bool) {
	fp := internal.GetFastLineParser()
	data, parsed := fp.ParseLineAny(internal.StringToBytes(jsonStr))
	internal.PutFastLineParser(fp)
	return data, parsed
}

// tryFastLineDecode assigns the fast-line decode tree straight into the three root shapes the
// parser can serve with exact stdlib parity (*any, *map[string]any, *[]any): typed map/slice roots
// skip the reflect-based stdlib decode entirely (the tree the parser built IS the stdlib result shape).
// CONTRACT (same one-directional parity as parseFastLineAny): false means "not attempted, or the
// root shape does not match the target" — the caller MUST fall through to the stdlib decode, which
// then reproduces the historical verdict and error text (scalar-root type errors, trailing data,
// invalid UTF-8, DisallowUnknownFields, PreserveNumbers, and the non-nil-target map-merge /
// slice-reuse semantics the guards below exclude). true means *target was assigned the exact value
// stdlib would have produced. Caller must have validated the input and resolved
// PreserveNumbers=false; DisallowUnknown is the caller's gate (this helper cannot enforce it).
func tryFastLineDecode(data []byte, target any) bool {
	v, ok := parseFastLineAnyBytes(data)
	if !ok {
		return false
	}
	switch t := target.(type) {
	case *any:
		// NIL-POINTER GUARD: a typed-nil *any (Unmarshal(data, (*any)(nil))) must fall
		// through to stdlib, which reports InvalidUnmarshalError — assigning through the
		// nil pointer here would panic (caught by the callers' recover nets, but as an
		// errInternalPanic, not the historical verdict).
		if t == nil {
			return false
		}
		*t = v
		return true
	case *map[string]any:
		// NIL-POINTER GUARD: see the *any case.
		if t == nil {
			return false
		}
		// PARITY GUARD: stdlib MERGES into a non-nil map target, keeping pre-existing
		// keys ({"pre":9,"gone":1} + {"a":1,"pre":2} → a:1, gone:1, pre:2 — verified
		// empirically; the same semantics mergeUseNumberMap replicates for the UseNumber
		// Decode branch). This path REPLACES, so a non-nil target must keep the stdlib
		// route or a caller's accumulator silently loses keys.
		if *t != nil {
			return false
		}
		m, isMap := v.(map[string]any)
		if !isMap {
			return false // scalar/array/null root: stdlib reports its own type error
		}
		// Nil target: stdlib "first establishes a map" — the fresh parser map is exact.
		*t = m
		return true
	case *[]any:
		// NIL-POINTER GUARD: see the *any case.
		if t == nil {
			return false
		}
		// PARITY GUARD: stdlib RESETS a non-nil slice and reuses its backing array
		// (callers aliasing that array observe in-place overwrites). Replacement is
		// observable there too — non-nil targets keep the stdlib route. A nil target
		// gets a fresh slice either way, and an empty JSON array yields a non-nil
		// empty slice on both routes (stdlib "sets the slice to an empty slice").
		if *t != nil {
			return false
		}
		s, isSlice := v.([]any)
		if !isSlice {
			return false
		}
		*t = s
		return true
	}
	return false
}

// parseFastLineAnyBytes is parseFastLineAny for []byte input (the Unmarshal/Decode byte paths):
// the parser only READS the bytes — every string and number it emits is freshly copied — so the
// zero-copy view is safe (see parseJSON's contract).
func parseFastLineAnyBytes(data []byte) (v any, ok bool) {
	fp := internal.GetFastLineParser()
	data2, parsed := fp.ParseLineAny(data)
	internal.PutFastLineParser(fp)
	return data2, parsed
}

// unmarshalRootObject parses a JSON string and returns its root as a map[string]any when the root is a JSON object.
// It returns (nil, false, nil) when the root is a non-object value, so callers can fall back to the full recursive processor.
// Shared by the Get/Delete simple-property fast paths to avoid duplicating the parse + type-assert sequence (and its error wrapping).
func unmarshalRootObject(jsonStr string) (m map[string]any, isObject bool, err error) {
	// fast-line decode via the shared parseFastLineAny; the stdlib decode below produces the
	// verdict callers have always seen whenever the parser declines.
	data, ok := parseFastLineAny(jsonStr)
	if !ok {
		if uerr := json.Unmarshal(internal.StringToBytes(jsonStr), &data); uerr != nil {
			return nil, false, uerr
		}
	}
	m, isObject = data.(map[string]any)
	return m, isObject, nil
}
