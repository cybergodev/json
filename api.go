package json

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/cybergodev/json/internal"
)

// Cache size limits for configProcessorCache
const (
	configProcessorCacheLimit    = 64 // Maximum cached processors
	configProcessorCacheEvictNum = 16 // Number to evict when limit reached
	maxConcurrentCloses          = 8  // Soft concurrency budget for async closes (NOT a cap — see asyncCloseProcessor)
)

// Processor cache for config-based processor reuse
var (
	configProcessorCache   sync.Map   // map[uint64]*Processor
	configProcessorCacheMu sync.Mutex // Mutex for eviction serialization
	// configProcessorLeaseMu guards the handout-to-lease pairing: cache handouts take the read lock across Load->leaseCount.Add,
	// and a retired processor's close decision takes the write lock before reading leaseCount.
	// Because Load happens UNDER the read lock, any handout that observed a cache entry has completed its Add before the write lock can be taken —
	// so a zero count at decision time proves no caller holds (or can still obtain) the processor.
	// Never held across New/Close; nested only briefly (read side nanoseconds, write side one atomic load).
	configProcessorLeaseMu sync.RWMutex
)

// evictionLeaseFallbackDelay bounds how long a retired processor may stay unclosed while waiting for its leases to drain.
// The normal release path closes it as soon as the count hits zero;
// this one-shot timer is the backstop for a missed release (a future call site forgetting the defer),
// so a lease leak degrades to a delayed close instead of a permanently pinned processor. Var, not const,
// so tests can shorten it. Must stay >= closeOperationTimeout: an in-flight op on the retired processor may legitimately run that long,
// and closing under it is exactly what the fallback must not do prematurely (Close's own drain then covers the remainder).
// A holder that received a handout but has not registered an operation yet (e.g. a Before hook blocking longer than this delay) can observe a spurious ErrProcessorClosed when the timer fires —
// the backstop's designed degradation under pathological hold times, not a leak; registered ops stay drain-protected.
var evictionLeaseFallbackDelay = 5 * time.Second

// leaseCacheProcessor registers a cache handout. Caller must hold configProcessorLeaseMu (read) and pass the lease mu release as the unlock func —
// kept here only so the Add and its lock bracket stay visibly paired.
func leaseCacheProcessor(p *Processor, unlock func()) {
	p.leaseCount.Add(1)
	unlock()
}

// releaseProcessorLease drops one cache handout.
// No-op for anything that is not a cache-resident processor (default processor, user-created processors, uncached one-shot fallbacks) —
// they never acquired a lease. When the last lease on a retired processor drops,
// the release performs the close that retirement deferred.
func releaseProcessorLease(p *Processor) {
	if p == nil || !p.cacheLeased {
		return
	}
	if p.leaseCount.Add(-1) == 0 && p.retiredByEviction.Load() {
		asyncCloseProcessor(p)
	}
}

// retireOrCloseCacheProcessor detaches a still-referenced cache processor from the cache (the caller must have already deleted its entry) and either closes it immediately —
// provably no holder exists — or retires it,
// deferring the close to the last lease release (or the evictionLeaseFallbackDelay backstop timer, whichever comes first).
// Retiring instead of closing closes the residual retirement window: a caller between handout and its first registered operation can no longer observe a spurious ErrProcessorClosed,
// because the processor stays fully alive until every handout that observed it has either registered (drain-protected via activeOps) or released.
//
// SOUNDNESS: configProcessorLeaseMu's write lock waits for all in-flight read-lock handouts;
// with the RLock-before-Load protocol, count is exact at decision time.
func retireOrCloseCacheProcessor(p *Processor) {
	configProcessorLeaseMu.Lock()
	drained := p.leaseCount.Load() == 0
	if !drained {
		p.retiredByEviction.Store(true)
	}
	configProcessorLeaseMu.Unlock()

	if drained {
		asyncCloseProcessor(p)
		return
	}
	// Holders exist: the release path closes on the last release. The timer is the
	// leak-proof backstop (idempotent: Close is cleanupOnce-guarded, and a retired
	// processor is unreachable by new handouts, so late closes race nothing).
	time.AfterFunc(evictionLeaseFallbackDelay, func() {
		if !p.IsClosed() {
			asyncCloseProcessor(p)
		}
	})
}

// getProcessorOrFail returns the default processor or an error if unavailable. SAFETY: Use this for public APIs that return errors.
func getProcessorOrFail() (*Processor, error) {
	p := getDefaultProcessor()
	if p == nil {
		return nil, errInternalError
	}
	return p, nil
}

// processorForCfg returns the default processor when cfg is omitted,
// or a config-cached processor whose baked-in settings match the supplied cfg.
//
// It lets package-level functions that delegate to Processor methods honor an optional trailing Config by selecting the right processor,
// rather than threading cfg through every method signature.
// The JSONL/stream Processor methods ALSO resolve a per-call Config themselves (resolveJSONLOptions re-validates the same cfg on each call) —
// so a supplied cfg is processed on two paths: baked into the selected cached processor,
// and re-resolved per call where the per-call value wins. With no cfg it is identical to getProcessorOrFail.
// CompareJSON's cfg branch routes through this function too.
//
// SAFETY: this is the panic boundary for the whole processorForCfg family
// (the JSONL/stream package wrappers and ParseJSONL/StreamLinesInto/ToJSONL call it instead of
// withProcessor, and their own recover nets only start AFTER this acquisition returns) —
// a panic in processor construction surfaces as an error, never crashes the caller.
// No lease can leak on the panic path: the handout happens at getProcessorWithConfig's return,
// so a panic leaves nothing to release. Exposure is theoretical today — construction runs no user code —
// the net keeps the family contract ("never crash the caller") uniform with withProcessor.
func processorForCfg(cfg ...Config) (p *Processor, err error) {
	defer func() {
		if r := recover(); r != nil {
			p = nil
			err = recoverInternalPanic("processor acquisition", r)
		}
	}()
	if len(cfg) == 0 {
		return getProcessorOrFail()
	}
	return getProcessorWithConfig(cfg[0])
}

// =============================================================================
// Generic Processor Helpers - Reduces repetitive error handling patterns
// =============================================================================

// recoverInternalPanic formats an unexpected panic recovered from library internals
// as an error wrapping errInternalPanic (errors.Is-classifiable).
// It MUST be called only from a deferred closure registered in the public entry point's own frame
// (recover() works nowhere else).
// op names the entry point for diagnosis.
func recoverInternalPanic(op string, r any) error {
	return fmt.Errorf("json: %w in %s: %v", errInternalPanic, op, r)
}

// logTypedGetterDegradation is the shared slog channel for typed-getter panic degradation
// (SetLogger-redirectable). The package-level withTypedGetter and GetTypedWithProcessor
// recover nets previously maintained this log call twice — the slog-ification was a
// two-site edit; this helper makes it single-site so the telemetry wording cannot fork.
func logTypedGetterDegradation(err error) {
	slog.Warn("json: typed getter panic degraded to default value", slog.Any("error", err))
}

// withProcessor is a generic helper that handles processor retrieval and error checking.
// This eliminates repetitive getProcessorOrFail() patterns across API functions.
func withProcessor[T any](fn func(*Processor) (T, error)) (result T, err error) {
	// SAFETY: package-level entry boundary — a panic escaping the processor
	// call chain must surface as an error, never crash the caller's process.
	defer func() {
		if r := recover(); r != nil {
			var zero T
			result = zero
			err = recoverInternalPanic("package-level API", r)
		}
	}()
	p, err := getProcessorOrFail()
	if err != nil {
		var zero T
		return zero, err
	}
	return fn(p)
}

// withProcessorStringResult handles operations that return string and should preserve the original jsonStr on error.
func withProcessorStringResult(fn func(*Processor) (string, error), jsonStr string) (result string, err error) {
	// SAFETY: package-level entry boundary — see withProcessor.
	defer func() {
		if r := recover(); r != nil {
			result = jsonStr
			err = recoverInternalPanic("package-level API", r)
		}
	}()
	p, err := getProcessorOrFail()
	if err != nil {
		return jsonStr, err
	}
	return fn(p)
}

// withProcessorError handles operations that only return an error.
func withProcessorError(fn func(*Processor) error) (err error) {
	// SAFETY: package-level entry boundary — see withProcessor.
	defer func() {
		if r := recover(); r != nil {
			err = recoverInternalPanic("package-level API", r)
		}
	}()
	p, err := getProcessorOrFail()
	if err != nil {
		return err
	}
	return fn(p)
}

// withTypedGetter handles the processor-or-default pattern for typed getters. Eliminates boilerplate in GetString,
// GetInt, GetFloat, GetBool, GetArray, GetObject.
func withTypedGetter[T any](fn func(*Processor, string, string, ...T) T, jsonStr, path string, defaultValue ...T) (result T) {
	// SAFETY: package-level entry boundary — typed getters have no error
	// return, so a panic degrades to the documented default value.
	defer func() {
		if r := recover(); r != nil {
			var zero T
			result = zero
			if len(defaultValue) > 0 {
				result = defaultValue[0]
			}
			// No error channel exists, but an internal panic must not be fully silent:
			// the default value it degrades to is a plausible result, so a regression would
			// be indistinguishable from real data. Warn through the library's slog channel
			// like the GetTypedWithProcessor twin (returns are unchanged — the degradation
			// itself stays documented behavior).
			if err := recoverInternalPanic("package-level API", r); err != nil {
				logTypedGetterDegradation(err)
			}
		}
	}()
	p, err := getProcessorOrFail()
	if err != nil {
		if len(defaultValue) > 0 {
			return defaultValue[0]
		}
		var zero T
		return zero
	}
	return fn(p, jsonStr, path, defaultValue...)
}

// hashConfig generates a cache key for Config for processor caching.
//
// ROBUSTNESS: Uses field-by-field hashing to include ALL Config fields, making collisions between realistic configs ~2^-64-unlikely.
// A 64-bit hash cannot PREVENT collisions; like the result cache's OptHash (a documented accepted trade-off),
// a collision would hand out a processor with another config's baked settings —
// the configProcessorCache accepts that class rather than paying a configFieldsEqual verify on every hit.
//
// PERFORMANCE: For the common case of default configs,
// uses a fast path that compares the candidate against the cached default via
// configFieldsEqual (the configFieldList accessors — a hand-maintained table, not reflection).
func hashConfig(cfg Config) uint64 {
	// Fast path: check if this is a default config (most common case)
	if isDefaultConfig(cfg) {
		return 1 // Reserved hash for default config
	}

	// Slow path: hash all fields explicitly
	return hashConfigFields(cfg)
}

// isDefaultConfig checks if the config matches the default configuration.
// Performs complete comparison across every Config field via configFieldsEqual.
// PERFORMANCE: Uses short-circuit evaluation for common mismatches first.
func isDefaultConfig(cfg Config) bool {
	// Fast checks for common non-default values
	// These are ordered by likelihood of being modified
	if cfg.Pretty ||
		!cfg.CreatePaths ||
		!cfg.EnableCache ||
		cfg.CacheSharedResults {
		return false
	}

	// Check all fields against cached default
	return configFieldsEqual(cfg, cachedDefaultConfigValue)
}

// configFieldAccessor defines how to access and compare/hash a Config field.
// MAINTENANCE: Add new Config fields to this slice to ensure they are included in both comparison and hashing operations.
// This single source of truth prevents the functions from getting out of sync.
type configFieldAccessor struct {
	name  string
	equal func(a, b Config) bool
	hash  func(h uint64, cfg Config) uint64
}

// configFieldList defines all Config fields that should be compared/hashed. IMPORTANT: When adding new fields to Config,
// add them to this list.
var configFieldList = []configFieldAccessor{
	// Cache settings
	{"MaxCacheSize",
		func(a, b Config) bool { return a.MaxCacheSize == b.MaxCacheSize },
		func(h uint64, c Config) uint64 { return internal.HashInt(h, c.MaxCacheSize) }},
	{"CacheTTL",
		func(a, b Config) bool { return a.CacheTTL == b.CacheTTL },
		func(h uint64, c Config) uint64 { return internal.HashInt64(h, int64(c.CacheTTL)) }},
	{"EnableCache",
		func(a, b Config) bool { return a.EnableCache == b.EnableCache },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.EnableCache) }},
	{"CacheResults",
		func(a, b Config) bool { return a.CacheResults == b.CacheResults },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.CacheResults) }},
	{"CacheSharedResults",
		func(a, b Config) bool { return a.CacheSharedResults == b.CacheSharedResults },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.CacheSharedResults) }},
	// Size limits
	{"MaxJSONSize",
		func(a, b Config) bool { return a.MaxJSONSize == b.MaxJSONSize },
		func(h uint64, c Config) uint64 { return internal.HashInt64(h, c.MaxJSONSize) }},
	{"MaxBatchSize",
		func(a, b Config) bool { return a.MaxBatchSize == b.MaxBatchSize },
		func(h uint64, c Config) uint64 { return internal.HashInt(h, c.MaxBatchSize) }},
	// Security limits
	{"MaxNestingDepthSecurity",
		func(a, b Config) bool { return a.MaxNestingDepthSecurity == b.MaxNestingDepthSecurity },
		func(h uint64, c Config) uint64 { return internal.HashInt(h, c.MaxNestingDepthSecurity) }},
	{"MaxObjectKeys",
		func(a, b Config) bool { return a.MaxObjectKeys == b.MaxObjectKeys },
		func(h uint64, c Config) uint64 { return internal.HashInt(h, c.MaxObjectKeys) }},
	{"MaxArrayElements",
		func(a, b Config) bool { return a.MaxArrayElements == b.MaxArrayElements },
		func(h uint64, c Config) uint64 { return internal.HashInt(h, c.MaxArrayElements) }},
	{"FullSecurityScan",
		func(a, b Config) bool { return a.FullSecurityScan == b.FullSecurityScan },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.FullSecurityScan) }},
	// Concurrency
	{"MaxConcurrency",
		func(a, b Config) bool { return a.MaxConcurrency == b.MaxConcurrency },
		func(h uint64, c Config) uint64 { return internal.HashInt(h, c.MaxConcurrency) }},
	{"MaxOperationsPerSecond",
		func(a, b Config) bool { return a.MaxOperationsPerSecond == b.MaxOperationsPerSecond },
		func(h uint64, c Config) uint64 { return internal.HashInt(h, c.MaxOperationsPerSecond) }},
	{"ParallelThreshold",
		func(a, b Config) bool { return a.ParallelThreshold == b.ParallelThreshold },
		func(h uint64, c Config) uint64 { return internal.HashInt(h, c.ParallelThreshold) }},
	// Processing options
	{"CreatePaths",
		func(a, b Config) bool { return a.CreatePaths == b.CreatePaths },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.CreatePaths) }},
	{"CleanupNulls",
		func(a, b Config) bool { return a.CleanupNulls == b.CleanupNulls },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.CleanupNulls) }},
	{"CompactArrays",
		func(a, b Config) bool { return a.CompactArrays == b.CompactArrays },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.CompactArrays) }},
	{"ContinueOnError",
		func(a, b Config) bool { return a.ContinueOnError == b.ContinueOnError },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.ContinueOnError) }},
	// Input/Output options
	{"PreserveNumbers",
		func(a, b Config) bool { return a.PreserveNumbers == b.PreserveNumbers },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.PreserveNumbers) }},
	{"SkipValidation",
		func(a, b Config) bool { return a.SkipValidation == b.SkipValidation },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.SkipValidation) }},
	// Encoding options
	{"Pretty",
		func(a, b Config) bool { return a.Pretty == b.Pretty },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.Pretty) }},
	{"Indent",
		func(a, b Config) bool { return a.Indent == b.Indent },
		func(h uint64, c Config) uint64 { return internal.HashString(h, c.Indent) }},
	{"Prefix",
		func(a, b Config) bool { return a.Prefix == b.Prefix },
		func(h uint64, c Config) uint64 { return internal.HashString(h, c.Prefix) }},
	{"EscapeHTML",
		func(a, b Config) bool { return a.EscapeHTML == b.EscapeHTML },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.EscapeHTML) }},
	{"SortKeys",
		func(a, b Config) bool { return a.SortKeys == b.SortKeys },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.SortKeys) }},
	{"MaxDepth",
		func(a, b Config) bool { return a.MaxDepth == b.MaxDepth },
		func(h uint64, c Config) uint64 { return internal.HashInt(h, c.MaxDepth) }},
	{"DisallowUnknown",
		func(a, b Config) bool { return a.DisallowUnknown == b.DisallowUnknown },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.DisallowUnknown) }},
	{"FloatPrecision",
		func(a, b Config) bool { return a.FloatPrecision == b.FloatPrecision },
		func(h uint64, c Config) uint64 { return internal.HashInt(h, c.FloatPrecision) }},
	{"FloatTruncate",
		func(a, b Config) bool { return a.FloatTruncate == b.FloatTruncate },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.FloatTruncate) }},
	{"DisableEscaping",
		func(a, b Config) bool { return a.DisableEscaping == b.DisableEscaping },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.DisableEscaping) }},
	{"EscapeUnicode",
		func(a, b Config) bool { return a.EscapeUnicode == b.EscapeUnicode },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.EscapeUnicode) }},
	{"EscapeSlash",
		func(a, b Config) bool { return a.EscapeSlash == b.EscapeSlash },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.EscapeSlash) }},
	{"EscapeNewlines",
		func(a, b Config) bool { return a.EscapeNewlines == b.EscapeNewlines },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.EscapeNewlines) }},
	{"EscapeTabs",
		func(a, b Config) bool { return a.EscapeTabs == b.EscapeTabs },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.EscapeTabs) }},
	{"IncludeNulls",
		func(a, b Config) bool { return a.IncludeNulls == b.IncludeNulls },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.IncludeNulls) }},
	// Observability
	{"EnableMetrics",
		func(a, b Config) bool { return a.EnableMetrics == b.EnableMetrics },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.EnableMetrics) }},
	// Merge Options
	{"MergeMode",
		func(a, b Config) bool { return a.MergeMode == b.MergeMode },
		func(h uint64, c Config) uint64 { return internal.HashInt(h, int(c.MergeMode)) }},
	// Large File Processing
	{"MaxMemory",
		func(a, b Config) bool { return a.MaxMemory == b.MaxMemory },
		func(h uint64, c Config) uint64 { return internal.HashInt64(h, c.MaxMemory) }},
	{"BufferSize",
		func(a, b Config) bool { return a.BufferSize == b.BufferSize },
		func(h uint64, c Config) uint64 { return internal.HashInt(h, c.BufferSize) }},
	// JSONL Configuration
	{"JSONLBufferSize",
		func(a, b Config) bool { return a.JSONLBufferSize == b.JSONLBufferSize },
		func(h uint64, c Config) uint64 { return internal.HashInt(h, c.JSONLBufferSize) }},
	{"JSONLMaxLineSize",
		func(a, b Config) bool { return a.JSONLMaxLineSize == b.JSONLMaxLineSize },
		func(h uint64, c Config) uint64 { return internal.HashInt(h, c.JSONLMaxLineSize) }},
	{"JSONLSkipComments",
		func(a, b Config) bool { return a.JSONLSkipComments == b.JSONLSkipComments },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.JSONLSkipComments) }},
	{"JSONLContinueOnErr",
		func(a, b Config) bool { return a.JSONLContinueOnErr == b.JSONLContinueOnErr },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.JSONLContinueOnErr) }},
	{"JSONLWorkers",
		func(a, b Config) bool { return a.JSONLWorkers == b.JSONLWorkers },
		func(h uint64, c Config) uint64 { return internal.HashInt(h, c.JSONLWorkers) }},
	{"JSONLChunkSize",
		func(a, b Config) bool { return a.JSONLChunkSize == b.JSONLChunkSize },
		func(h uint64, c Config) uint64 { return internal.HashInt(h, c.JSONLChunkSize) }},
	{"JSONLMaxMemory",
		func(a, b Config) bool { return a.JSONLMaxMemory == b.JSONLMaxMemory },
		func(h uint64, c Config) uint64 { return internal.HashInt64(h, c.JSONLMaxMemory) }},
	{"JSONLLineSecurityScan",
		func(a, b Config) bool { return a.JSONLLineSecurityScan == b.JSONLLineSecurityScan },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.JSONLLineSecurityScan) }},
	// Extension fields
	{"CustomEscapes",
		func(a, b Config) bool { return customEscapesEqual(a.CustomEscapes, b.CustomEscapes) },
		func(h uint64, c Config) uint64 { return hashCustomEscapes(h, c.CustomEscapes) }},
	{"AdditionalDangerousPatterns",
		func(a, b Config) bool {
			return additionalPatternsEqual(a.AdditionalDangerousPatterns, b.AdditionalDangerousPatterns)
		},
		func(h uint64, c Config) uint64 {
			h = internal.HashInt(h, len(c.AdditionalDangerousPatterns))
			for _, p := range c.AdditionalDangerousPatterns {
				// Hash EVERY field additionalPatternsEqual compares — an asymmetric pair
				// lets two distinct configs share one cache key (Name is compared there).
				h = internal.HashString(h, p.Pattern)
				h = internal.HashString(h, p.Name)
				h = internal.HashInt(h, int(p.Level))
			}
			return h
		}},
	{"DisableDefaultPatterns",
		func(a, b Config) bool { return a.DisableDefaultPatterns == b.DisableDefaultPatterns },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.DisableDefaultPatterns) }},
	{"DetectDuplicateKeys",
		func(a, b Config) bool { return a.DetectDuplicateKeys == b.DetectDuplicateKeys },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.DetectDuplicateKeys) }},
	{"SaveFileMode",
		func(a, b Config) bool { return a.SaveFileMode == b.SaveFileMode },
		func(h uint64, c Config) uint64 { return internal.HashInt(h, int(c.SaveFileMode)) }},
	{"SaveFileSync",
		func(a, b Config) bool { return a.SaveFileSync == b.SaveFileSync },
		func(h uint64, c Config) uint64 { return internal.HashBool(h, c.SaveFileSync) }},
	{"AllowedFileDirs",
		func(a, b Config) bool {
			return allowedDirsEqual(a.AllowedFileDirs, b.AllowedFileDirs)
		},
		func(h uint64, c Config) uint64 {
			h = internal.HashInt(h, len(c.AllowedFileDirs))
			for _, d := range c.AllowedFileDirs {
				h = internal.HashString(h, d)
			}
			return h
		}},
	{"Hooks",
		func(a, b Config) bool {
			if len(a.Hooks) != len(b.Hooks) {
				return false
			}
			for i := range a.Hooks {
				// Type-only comparison, matching the hash: a Hook implemented
				// as a func type is not comparable with == (panics at runtime).
				if reflect.TypeOf(a.Hooks[i]) != reflect.TypeOf(b.Hooks[i]) {
					return false
				}
			}
			return true
		},
		func(h uint64, c Config) uint64 {
			h = internal.HashInt(h, len(c.Hooks))
			for _, hook := range c.Hooks {
				h = internal.HashString(h, fmt.Sprintf("%T", hook))
			}
			return h
		}},
	{"CustomPathParser",
		// Identity by nil-ness only (a func value is not comparable). SAFE today because
		// cache keys never cross parser identities: parser-carrying configs are excluded from
		// the config-processor registry, and a per-call parser delegates to a fresh throwaway
		// processor before any cache key is built — so one processor's caches only ever see
		// one parser. If either exclusion ever relaxes, this hash must include the parser's
		// identity (the same applies to the Hooks type-list hashing above).
		func(a, b Config) bool { return (a.CustomPathParser == nil) == (b.CustomPathParser == nil) },
		func(h uint64, c Config) uint64 {
			if c.CustomPathParser != nil {
				return internal.HashBool(h, true)
			}
			return h
		}},
}

// configFieldsEqual compares all fields of two Config structs via configFieldList. MAINTENANCE: to add new Config fields,
// add entries to configFieldList only.
func configFieldsEqual(a, b Config) bool {
	for _, field := range configFieldList {
		if !field.equal(a, b) {
			return false
		}
	}
	return true
}

// customEscapesEqual compares two CustomEscapes maps
func customEscapesEqual(a, b map[rune]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// hashConfigFields hashes all Config fields using the unified field list. MAINTENANCE: to add new Config fields,
// add entries to configFieldList only.
func hashConfigFields(cfg Config) uint64 {
	h := internal.FNVOffsetBasis
	for _, field := range configFieldList {
		h = field.hash(h, cfg)
	}
	return h
}

// hashCustomEscapes hashes a CustomEscapes map
func hashCustomEscapes(h uint64, m map[rune]string) uint64 {
	// No nil early-return: customEscapesEqual treats nil and empty as equal, so both must
	// hash identically (HashInt(h, 0)) — an asymmetric pair here would only fragment cache
	// keys for equivalent configs, but it is the one asymmetry in an otherwise symmetric
	// equal/hash surface.
	h = internal.HashInt(h, len(m))
	// Sort keys to ensure consistent hash regardless of map iteration order
	keys := make([]rune, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		h = internal.HashInt(h, int(k))
		h = internal.HashString(h, m[k])
	}
	return h
}

// =============================================================================
// Core Get Operations - Unified API
// =============================================================================

// Get retrieves a value from JSON at the specified path. Returns the value as any and requires type assertion.
//
// Errors:
// - ErrInvalidJSON: jsonStr is not valid JSON
// - ErrPathNotFound: path does not exist in the JSON structure
// - ErrTypeMismatch: a segment's access does not fit the container type (property on a scalar/array, index over a map without the numeric-string key, slice over a non-array, wildcard over a scalar)
// - ErrSizeLimit / ErrDepthLimit / ErrSecurityViolation: jsonStr fails the validation gates
// - ErrConcurrencyLimit / ErrRateLimit: governance rejection (MaxConcurrency reached / MaxOperationsPerSecond exceeded, when configured)
// - ErrProcessorClosed: processor has been closed
//
// Example:
//
//	value, err := json.Get(`{"user":{"name":"Alice"}}`, "user.name")
//	if err != nil {
//	 // Handle error
//	}
//	name := value.(string)
func Get(jsonStr, path string, cfg ...Config) (any, error) {
	return withProcessor(func(p *Processor) (any, error) {
		return p.Get(jsonStr, path, cfg...)
	})
}

// GetWithContext retrieves a value from JSON with boundary-level context checks.
// Context is checked before and after the operation, NOT during parsing/navigation. For large JSON documents,
// the operation may not respond to cancellation mid-parse.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ctx.Err() (e.g. context.DeadlineExceeded): the context is done before or after the operation
// - the errors of Get: ErrInvalidJSON, ErrPathNotFound, ErrTypeMismatch, the validation-gate errors (ErrSizeLimit / ErrDepthLimit / ErrSecurityViolation), the governance errors (ErrConcurrencyLimit / ErrRateLimit)
//
// Example:
//
//	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
//	defer cancel()
//	value, err := json.GetWithContext(ctx, `{"user":{"name":"Alice"}}`, "user.name")
func GetWithContext(ctx context.Context, jsonStr, path string, cfg ...Config) (any, error) {
	return withProcessor(func(p *Processor) (any, error) {
		return p.GetWithContext(ctx, jsonStr, path, cfg...)
	})
}

// =============================================================================
// Typed Get Operations
//
// The typed getters below (GetTyped, GetString, GetInt, ...) do NOT accept a Config argument:
// their variadic parameter is already consumed by the default value
// (Go permits only one variadic parameter per function).
// They use the default processor. For Config-controlled validation/security on a typed read,
// use SafeGet(str, path, cfg) (returns an AccessResult with AsString/AsInt/...),
// or construct a processor with the desired config: New(cfg).GetString(...).
// =============================================================================

// GetTyped retrieves a typed value from JSON at the specified path. Returns defaultValue if provided,
// otherwise the zero value of T when: path not found, value is null, type conversion fails, or the operation errors (invalid JSON etc. — errors intentionally collapse into the default).
//
// Example:
//
//	name := json.GetTyped[string](data, "user.name", "unknown")
//	age := json.GetTyped[int](data, "user.age", 0)
//	fallback := json.GetTyped[string](data, "user.name") // "" when not found
func GetTyped[T any](jsonStr, path string, defaultValue ...T) T {
	return withTypedGetter(getTypedWithDefault[T], jsonStr, path, defaultValue...)
}

// GetString retrieves a string value from JSON at the specified path. Returns defaultValue if provided,
// otherwise "" when: path not found, value is null, type conversion fails, or the operation errors (invalid JSON etc. — errors intentionally collapse into the default).
func GetString(jsonStr, path string, defaultValue ...string) string {
	return withTypedGetter((*Processor).GetString, jsonStr, path, defaultValue...)
}

// GetInt retrieves an int value from JSON at the specified path. Returns defaultValue if provided,
// otherwise 0 when: path not found, value is null, type conversion fails, or the operation errors (invalid JSON etc. — errors intentionally collapse into the default).
func GetInt(jsonStr, path string, defaultValue ...int) int {
	return withTypedGetter((*Processor).GetInt, jsonStr, path, defaultValue...)
}

// GetFloat retrieves a float64 value from JSON at the specified path. Returns defaultValue if provided,
// otherwise 0.0 when: path not found, value is null, type conversion fails, or the operation errors (invalid JSON etc. — errors intentionally collapse into the default).
func GetFloat(jsonStr, path string, defaultValue ...float64) float64 {
	return withTypedGetter((*Processor).GetFloat, jsonStr, path, defaultValue...)
}

// GetBool retrieves a bool value from JSON at the specified path. Returns defaultValue if provided,
// otherwise false when: path not found, value is null, type conversion fails, or the operation errors (invalid JSON etc. — errors intentionally collapse into the default).
func GetBool(jsonStr, path string, defaultValue ...bool) bool {
	return withTypedGetter((*Processor).GetBool, jsonStr, path, defaultValue...)
}

// GetArray retrieves an array value from JSON at the specified path. Returns defaultValue if provided,
// otherwise nil when: path not found, value is null, type conversion fails, or the operation errors (invalid JSON etc. — errors intentionally collapse into the default).
func GetArray(jsonStr, path string, defaultValue ...[]any) []any {
	return withTypedGetter((*Processor).GetArray, jsonStr, path, defaultValue...)
}

// GetObject retrieves an object value from JSON at the specified path. Returns defaultValue if provided,
// otherwise nil when: path not found, value is null, type conversion fails, or the operation errors (invalid JSON etc. — errors intentionally collapse into the default).
func GetObject(jsonStr, path string, defaultValue ...map[string]any) map[string]any {
	return withTypedGetter((*Processor).GetObject, jsonStr, path, defaultValue...)
}

// GetMultiple retrieves multiple values from JSON at the specified paths.
// Returns a map of path to value for each successfully retrieved path.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrInvalidJSON: jsonStr is not valid JSON
// - ErrSizeLimit / ErrDepthLimit / ErrSecurityViolation: jsonStr fails the validation gates
// - ErrConcurrencyLimit / ErrRateLimit: governance rejection (MaxConcurrency reached / MaxOperationsPerSecond exceeded, when configured)
// - ErrPathNotFound: a path does not exist (reported once the document itself parsed successfully; missing paths do not abort the batch)
func GetMultiple(jsonStr string, paths []string, cfg ...Config) (map[string]any, error) {
	return withProcessor(func(p *Processor) (map[string]any, error) {
		return p.GetMultiple(jsonStr, paths, cfg...)
	})
}

// SafeGet performs a type-safe get operation, returning an AccessResult with type conversion methods (AsString, AsInt, AsFloat64, AsBool).
// Accepts optional Config for controlling validation, security, and caching behavior.
//
// DEGRADED-MODE DISCLOSURE: when the processor is unavailable (getProcessorOrFail fails),
// SafeGet returns Exists:false — indistinguishable from a missing path.
// The typed getters degrade to the default value SILENTLY in that same mode;
// their stderr warning fires only on the other degradation path (an internal panic).
//
// Example:
//
//	result := json.SafeGet(data, "user.age")
//	if result.Ok() {
//	 age, _ := result.AsInt()
//	}
func SafeGet(jsonStr, path string, cfg ...Config) AccessResult {
	p, err := getProcessorOrFail()
	if err != nil {
		return AccessResult{Exists: false}
	}
	return p.SafeGet(jsonStr, path, cfg...)
}

// Set sets a value in JSON at the specified path. Creates intermediate paths if Config.CreatePaths is true.
// A root path ("", ".", or the JSON Pointer root "/") replaces the entire document with value.
//
// Returns:
// - On success: modified JSON string and nil error
// - On failure: original unmodified JSON string and error information
//
// Errors:
// - ErrInvalidJSON: jsonStr is not valid JSON
// - ErrInvalidPath: path syntax is invalid
// - ErrPathNotFound: path does not exist and CreatePaths is false
// - ErrSizeLimit / ErrDepthLimit / ErrSecurityViolation: jsonStr fails the validation gates, or the re-encoded result fails the mutation output gates
// - ErrProcessorClosed: processor has been closed
// - a descriptive (non-sentinel) error when a type conflict prevents setting, e.g. setting a property on an array
func Set(jsonStr, path string, value any, cfg ...Config) (string, error) {
	return withProcessorStringResult(func(p *Processor) (string, error) {
		return p.Set(jsonStr, path, value, cfg...)
	}, jsonStr)
}

// SetMultiple sets multiple values using a map of path-value pairs. Creates intermediate paths if Config.CreatePaths is true.
//
// Errors:
// - ErrInvalidJSON: jsonStr is not valid JSON
// - ErrInvalidPath: any path syntax is invalid
// - ErrPathNotFound: path does not exist and CreatePaths is false
// - ErrSizeLimit / ErrDepthLimit / ErrSecurityViolation: jsonStr fails the validation gates, or the re-encoded result fails the mutation output gates
// - ErrProcessorClosed: processor has been closed
func SetMultiple(jsonStr string, updates map[string]any, cfg ...Config) (string, error) {
	return withProcessorStringResult(func(p *Processor) (string, error) {
		return p.SetMultiple(jsonStr, updates, cfg...)
	}, jsonStr)
}

// SetCreate sets a value in JSON at the specified path, creating intermediate paths as needed.
// This is equivalent to calling Set with CreatePaths enabled.
//
// Errors:
// - ErrInvalidJSON: jsonStr is not valid JSON
// - ErrInvalidPath: path syntax is invalid
// - ErrSizeLimit / ErrDepthLimit / ErrSecurityViolation: jsonStr fails the validation gates, or the re-encoded result fails the mutation output gates
// - ErrProcessorClosed: processor has been closed
// - a descriptive (non-sentinel) error when a type conflict prevents setting
//
// ErrPathNotFound does not occur here: missing paths are created. On failure the original jsonStr is returned unmodified.
//
// Example:
//
//	result, err := json.SetCreate(data, "users[0].profile.name", "Alice")
func SetCreate(jsonStr, path string, value any, cfg ...Config) (string, error) {
	return withProcessorStringResult(func(p *Processor) (string, error) {
		return p.SetCreate(jsonStr, path, value, cfg...)
	}, jsonStr)
}

// SetMultipleCreate sets multiple values, creating intermediate paths as needed.
// This is equivalent to calling SetMultiple with CreatePaths enabled.
//
// Errors:
// - ErrInvalidJSON: jsonStr is not valid JSON
// - ErrInvalidPath: any path syntax is invalid
// - ErrSizeLimit / ErrDepthLimit / ErrSecurityViolation: jsonStr fails the validation gates, or the re-encoded result fails the mutation output gates
// - ErrProcessorClosed: processor has been closed
// - a descriptive (non-sentinel) error when a type conflict prevents setting
//
// ErrPathNotFound does not occur here: missing paths are created. On failure the original jsonStr is returned unmodified.
//
// Example:
//
//	result, err := json.SetMultipleCreate(data, map[string]any{"user.name": "Alice", "user.age": 30})
func SetMultipleCreate(jsonStr string, updates map[string]any, cfg ...Config) (string, error) {
	return withProcessorStringResult(func(p *Processor) (string, error) {
		return p.SetMultipleCreate(jsonStr, updates, cfg...)
	}, jsonStr)
}

// Delete deletes a value from JSON at the specified path.
//
// Errors:
// - ErrInvalidJSON: jsonStr is not valid JSON
// - ErrPathNotFound: path does not exist
// - ErrInvalidPath: path syntax is invalid
// - ErrSizeLimit / ErrDepthLimit / ErrSecurityViolation: jsonStr fails the validation gates, or the re-encoded result fails the mutation output gates
// - ErrProcessorClosed: processor has been closed
func Delete(jsonStr, path string, cfg ...Config) (string, error) {
	return withProcessorStringResult(func(p *Processor) (string, error) {
		return p.Delete(jsonStr, path, cfg...)
	}, jsonStr)
}

// DeleteClean deletes a value from JSON and cleans up null values and empty arrays.
// This is equivalent to calling Delete with CleanupNulls and CompactArrays enabled.
//
// Errors: see Delete.
//
// Example:
//
//	result, err := json.DeleteClean(data, "users[0].profile")
func DeleteClean(jsonStr, path string, cfg ...Config) (string, error) {
	return withProcessorStringResult(func(p *Processor) (string, error) {
		return p.DeleteClean(jsonStr, path, cfg...)
	}, jsonStr)
}

// Marshal returns the JSON encoding of v.
// Signature-compatible with encoding/json.Marshal and byte-compatible for typical values,
// with two deliberate differences: the encoded output is capped at Config.MaxJSONSize (default 100MB),
// and returns ErrSizeLimit instead of succeeding — stdlib has no such cap —
// and on the default fast encode route,
// a json.RawMessage is emitted verbatim (whitespace inside it is preserved,
// where stdlib compacts marshaler output to `{"a":1}` form; marshaler-routed re-encoding —
// a RawMessage inside a struct root or under Pretty — compacts like encoding/json).
//
// For configuration options (indentation, number handling, etc.), pass an optional Config.
// This mirrors Processor.Marshal, making the package-level and processor-level APIs true mirrors of each other.
//
// Example:
//
//	// Drop-in compatible with encoding/json (no config)
//	b, err := json.Marshal(value)
//
//	// With configuration (non-breaking, optional trailing Config)
//	b, err = json.Marshal(value, json.PrettyConfig())
func Marshal(value any, cfg ...Config) ([]byte, error) {
	return withProcessor(func(p *Processor) ([]byte, error) {
		return p.Marshal(value, cfg...)
	})
}

// Unmarshal parses the JSON-encoded data and stores the result in v.
// Signature-compatible with encoding/json.Unmarshal and mirroring Processor.Unmarshal,
// but the no-config call applies this library's default security hardening — deliberate differences from the standard library:
// - input larger than Config.MaxJSONSize (default 100MB) → ErrSizeLimit
// - dangerous-pattern substrings in string values (e.g. "__proto__", "<script") → security violation;
// stdlib accepts them as plain data
// - invalid UTF-8 in string values → rejected; stdlib replaces it
//
// Pass SkipValidation: true in a Config for stdlib-exact lenient behavior on trusted input;
// other Config fields tighten or loosen the limits.
//
// Example:
//
//	// Drop-in compatible with encoding/json (no config)
//	err := json.Unmarshal(data, &v)
//
//	// With configuration (non-breaking, optional trailing Config)
//	err = json.Unmarshal(data, &v, json.SecurityConfig())
func Unmarshal(data []byte, value any, cfg ...Config) error {
	return withProcessorError(func(p *Processor) error {
		return p.Unmarshal(data, value, cfg...)
	})
}

// MarshalIndent is like Marshal but applies indentation to format the output.
// The no-config call is drop-in compatible with encoding/json,
// with the same ErrSizeLimit cap as Marshal (the json.RawMessage whitespace note from Marshal applies to the fast route).
// The optional trailing Config mirrors Processor.MarshalIndent,
// and the prefix and indent arguments override the corresponding Config fields.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - UnsupportedTypeError / UnsupportedValueError / MarshalerError: value cannot be encoded
// - ErrSizeLimit: encoded output exceeds MaxJSONSize
// - ErrDepthLimit: encoding exceeds the maximum nesting depth
//
// Example:
//
//	// Drop-in compatible with encoding/json (no config)
//	b, err := json.MarshalIndent(v, "", " ")
//
//	// With configuration (non-breaking, optional trailing Config)
//	b, err = json.MarshalIndent(v, "", " ", json.SecurityConfig())
func MarshalIndent(v any, prefix, indent string, cfg ...Config) ([]byte, error) {
	return withProcessor(func(p *Processor) ([]byte, error) {
		return p.MarshalIndent(v, prefix, indent, cfg...)
	})
}

// Compact appends to dst the JSON-encoded src with insignificant space characters elided.
// Equivalent to encoding/json.Compact: a pure whitespace filter, so key order, number literals,
// and existing escapes are preserved byte-for-byte. The optional Config governs the validation gates (size/depth/pattern limits),
// and does not alter the compacted output. This is the buffer form, mirroring Processor.CompactBuffer;
// see CompactString for the string-in/string-out form.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrInvalidJSON: src is not valid JSON
// - ErrSizeLimit / ErrDepthLimit / ErrSecurityViolation: src fails the validation gates
// - any error returned while writing to dst
//
// Example:
//
//	// encoding/json compatible usage (no Config)
//	var buf bytes.Buffer
//	err := json.Compact(&buf, []byte(`{"name": "Alice"}`))
//
//	// With tightened validation gates (output unchanged)
//	err = json.Compact(&buf, []byte(jsonStr), json.SecurityConfig())
func Compact(dst *bytes.Buffer, src []byte, cfg ...Config) error {
	return withProcessorError(func(p *Processor) error {
		return p.CompactBuffer(dst, src, cfg...)
	})
}

// CompactString removes insignificant whitespace from a JSON string, and returns the compacted result,
// mirroring Processor.Compact; see Compact for the encoding/json-compatible buffer form,
// and for the preservation guarantees (compaction is a pure whitespace filter).
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrInvalidJSON: jsonStr is not valid JSON
// - ErrSizeLimit / ErrDepthLimit / ErrSecurityViolation: jsonStr fails the validation gates
//
// Example:
//
//	compact, err := json.CompactString(`{
//	 "name": "Alice",
//	 "age": 30
//	}`)
//	// compact == `{"name":"Alice","age":30}`
//
//	// With configuration — the cfg governs the validation gates only.
//	cfg := json.DefaultConfig()
//	cfg.MaxJSONSize = 5 * 1024 * 1024
//	compact, err = json.CompactString(jsonStr, cfg)
func CompactString(jsonStr string, cfg ...Config) (string, error) {
	return withProcessor(func(p *Processor) (string, error) {
		return p.Compact(jsonStr, cfg...)
	})
}

// Indent appends to dst an indented form of the JSON-encoded src.
// Equivalent to encoding/json.Indent: indentation comes solely from the prefix and indent arguments,
// and values, key order, number literals, and escapes are preserved byte-for-byte.
// The optional Config governs the validation gates (size/depth/pattern limits), not the output layout.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrInvalidJSON: src is not valid JSON
// - ErrSizeLimit / ErrDepthLimit / ErrSecurityViolation: src fails the validation gates (the re-indented output is not size-checked and can exceed the limit for inputs near it)
// - any error returned while writing to dst
//
// Example:
//
//	var buf bytes.Buffer
//	err := json.Indent(&buf, []byte(`{"name":"Alice"}`), "", "  ")
func Indent(dst *bytes.Buffer, src []byte, prefix, indent string, cfg ...Config) error {
	return withProcessorError(func(p *Processor) error {
		return p.Indent(dst, src, prefix, indent, cfg...)
	})
}

// HTMLEscape appends to dst the JSON-encoded src with <, >, &, U+2028, and U+2029 characters escaped.
// Equivalent to encoding/json.HTMLEscape.
//
// The optional cfg parameters are currently ignored: escaping is a pure byte-level rewrite with no validation gates,
// so no Config affects it. The parameters exist for signature symmetry with the rest of the package-level API.
//
// NIL SAFETY: a nil dst is a documented no-op — the void signature has no error channel,
// so the library-wide nil-tolerance convention applies instead of encoding/json's panic (see Processor.HTMLEscape).
//
// Example:
//
//	var buf bytes.Buffer
//	json.HTMLEscape(&buf, []byte(`{"url":"<script>alert(1)</script>"}`))
func HTMLEscape(dst *bytes.Buffer, src []byte, cfg ...Config) {
	if dst == nil {
		return
	}
	p := getDefaultProcessor()
	if p == nil {
		internal.HTMLEscapeTo(dst, string(src))
		return
	}
	p.HTMLEscape(dst, src, cfg...)
}

// Encode converts any Go value to a JSON string. This is the canonical string-returning encoder;
// Marshal is the []byte-returning encoding/json drop-in.
// The optional trailing Config selects the encoding behavior for this call (Pretty, EscapeHTML, SortKeys, FloatPrecision, ...);
// omitted, the default configuration applies.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - UnsupportedTypeError / UnsupportedValueError / MarshalerError: value cannot be encoded
// - ErrSizeLimit: encoded output exceeds MaxJSONSize
// - ErrDepthLimit: encoding exceeds the maximum nesting depth
//
// Example:
//
//	result, err := json.Encode(data) // default configuration
//
//	cfg := json.DefaultConfig()
//	cfg.SortKeys = true
//	result, err = json.Encode(data, cfg)
func Encode(value any, cfg ...Config) (string, error) {
	return withProcessor(func(p *Processor) (string, error) {
		return p.Encode(value, cfg...)
	})
}

// EncodePretty converts any Go value to pretty-printed JSON string.
// This is the package-level equivalent of Processor.EncodePretty().
//
// Errors: see Encode.
//
// Example:
//
//	result, err := json.EncodePretty(data)
//
//	// With custom configuration
//	cfg := json.DefaultConfig()
//	cfg.Indent = " "
//	cfg.Pretty = true // EncodePretty does NOT force Pretty when a cfg is
//	   // supplied — set it explicitly.
//	result, err = json.EncodePretty(data, cfg)
func EncodePretty(value any, cfg ...Config) (string, error) {
	return withProcessor(func(p *Processor) (string, error) {
		return p.EncodePretty(value, cfg...)
	})
}

// Prettify is the package-level mirror of Processor.Prettify: json.Prettify(s, cfg...) behaves like p.Prettify(s, cfg...) on the matching processor.
// See the Processor method for the error list and the output-size disclosure. See CompactString for the inverse operation.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrInvalidJSON: jsonStr is not valid JSON
// - ErrSizeLimit / ErrDepthLimit / ErrSecurityViolation: jsonStr fails the validation gates
//
// Example:
//
//	pretty, err := json.Prettify(`{"name":"Alice","age":30}`)
//	// Output:
//	// {
//	// "name": "Alice",
//	// "age": 30
//	// }
func Prettify(jsonStr string, cfg ...Config) (string, error) {
	return withProcessor(func(p *Processor) (string, error) {
		return p.Prettify(jsonStr, cfg...)
	})
}

// Valid reports whether data is valid JSON. Signature-compatible with encoding/json.Valid,
// returning a plain bool. Unlike the standard library, the no-config call is NOT purely syntactic —
// it routes through the default processor's security validation,
// so syntactically valid input still returns false when it exceeds MaxJSONSize, contains invalid UTF-8,
// or carries a dangerous pattern (e.g. "__proto__", "<script") in a string value. Use encoding/json.Valid —
// or a Config with SkipValidation: true via ValidWithConfig — for stdlib-exact syntax-only checks;
// ValidWithConfig returns (bool, error) for callers that need to inspect the validation error,
// while Valid intentionally collapses errors to a bool.
//
// DEGRADED-MODE DISCLOSURE: when the processor is unavailable, Valid falls back to the purely syntactic isValidJSON —
// security limits (size, depth, patterns) are NOT applied in that window,
// unlike the documented no-cfg route through the default processor. Example:
//
//	// Drop-in compatible with encoding/json (no config)
//	if json.Valid(data) { /* ... */ }
//
//	// With configuration (non-breaking, optional trailing Config)
//	if json.Valid(data, json.SecurityConfig()) { /* ... */ }
func Valid(data []byte, cfg ...Config) bool {
	p := getDefaultProcessor()
	if p == nil {
		// Fallback: use simple validation when processor is unavailable
		return isValidJSON(internal.BytesToString(data)) // read-only view, no copy
	}
	if len(cfg) == 0 {
		return p.ValidBytes(data)
	}
	// Config-aware path: forward to Processor.Valid and collapse error to false.
	// Zero-copy []byte→string view — the sibling no-cfg branch already
	// validates bytes without a copy (ValidBytes), and Valid treats its string
	// as read-only, so a MaxJSONSize input does not pay a full copy solely
	// because a cfg is attached.
	// See p.ValidBytes' RETENTION DISCLOSURE: the view aliases the caller's
	// buffer inside the validation cache until eviction (bounded budgets).
	ok, err := p.Valid(internal.BytesToString(data), cfg...)
	return err == nil && ok
}

// ValidWithConfig reports whether jsonStr is valid JSON, returning the parse error when it is not.
//
// Unlike Valid, ValidWithConfig returns (bool, error) so callers can inspect why validation failed.
// Both take cfg; in both functions the cfg governs security limits and number handling.
//
// Example:
//
//	cfg := json.SecurityConfig()
//	valid, err := json.ValidWithConfig(jsonStr, cfg)
//	if err != nil {
//	 // inspect the validation failure
//	}
func ValidWithConfig(jsonStr string, cfg ...Config) (bool, error) {
	return withProcessor(func(p *Processor) (bool, error) {
		return p.Valid(jsonStr, cfg...)
	})
}

// ValidateSchema validates JSON data against a schema. Schema violations are reported as the returned []ValidationError slice;
// the error return value is non-nil only for parse or setup failures.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrInvalidJSON: jsonStr is not valid JSON
// - ErrSizeLimit: jsonStr exceeds MaxJSONSize
// - JsonsError: schema is nil
func ValidateSchema(jsonStr string, schema *Schema, cfg ...Config) ([]ValidationError, error) {
	return withProcessor(func(p *Processor) ([]ValidationError, error) {
		return p.ValidateSchema(jsonStr, schema, cfg...)
	})
}

// LoadFromFile loads JSON data from a file with optional configuration. Uses the default processor;
// the path is validated before reading.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrSecurityViolation: filePath fails file-path security checks
// - ErrSizeLimit: file exceeds MaxJSONSize
// - JsonsError: file system errors (wrapped)
func LoadFromFile(filePath string, cfg ...Config) (string, error) {
	return withProcessor(func(p *Processor) (string, error) {
		return p.LoadFromFile(filePath, cfg...)
	})
}

// LoadFromReader loads JSON data from an io.Reader with size limiting.
// The reader is limited to MaxJSONSize to prevent excessive memory usage.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - JsonsError: reader is nil
// - ErrSizeLimit: content exceeds MaxJSONSize
// - JsonsError: read failures (wrapped)
//
// Example:
//
//	file, _ := os.Open("data.json")
//	defer file.Close()
//	jsonStr, err := json.LoadFromReader(file)
func LoadFromReader(reader io.Reader, cfg ...Config) (string, error) {
	return withProcessor(func(p *Processor) (string, error) {
		return p.LoadFromReader(reader, cfg...)
	})
}

// UnmarshalFromFile reads JSON from a file and unmarshals it into v.
// Uses the default processor for security validation and decoding.
//
// Parameters:
// - path: JSON file to read
// - v: pointer to the unmarshal target
// - cfg: optional Config for security validation and processing
//
// Returns error if file reading fails or JSON cannot be unmarshaled.
func UnmarshalFromFile(filePath string, v any, cfg ...Config) error {
	return withProcessorError(func(p *Processor) error {
		return p.UnmarshalFromFile(filePath, v, cfg...)
	})
}

// ProcessBatch processes multiple JSON operations in a single batch.
// This is more efficient than processing each operation individually.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrSizeLimit: len(operations) exceeds Config.MaxBatchSize
//
// Per-operation failures are reported in the corresponding BatchResult.Error, not in the returned error.
func ProcessBatch(operations []BatchOperation, cfg ...Config) ([]BatchResult, error) {
	return withProcessor(func(p *Processor) ([]BatchResult, error) {
		return p.ProcessBatch(operations, cfg...)
	})
}

// WarmupCache pre-warms the cache for frequently accessed paths.
// This can improve performance for subsequent operations on the same JSON.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - JsonsError: caching is disabled (Config.EnableCache is false)
//
// Per-path failures are recorded in WarmupResult.FailedPaths, not returned as an error.
func WarmupCache(jsonStr string, paths []string, cfg ...Config) (*WarmupResult, error) {
	return withProcessor(func(p *Processor) (*WarmupResult, error) {
		return p.WarmupCache(jsonStr, paths, cfg...)
	})
}

// ClearCache clears the processor's internal cache.
func ClearCache() {
	p := getDefaultProcessor()
	if p != nil {
		p.ClearCache()
	}
}

// GetStats returns statistics about the default processor.
func GetStats() Stats {
	p := getDefaultProcessor()
	if p == nil {
		return Stats{}
	}
	return p.GetStats()
}

// GetHealthStatus returns the health status of the default processor.
func GetHealthStatus() HealthStatus {
	p := getDefaultProcessor()
	if p == nil {
		return HealthStatus{Healthy: false}
	}
	return p.GetHealthStatus()
}

// =============================================================================
// Unified API - Use these functions for common scenarios
// =============================================================================

// ParseAny parses a JSON string and returns the root value as any. This is the unified name matching Processor.ParseAny().
//
// For unmarshaling into a specific target type, use Parse() instead.
//
// Example:
//
//	// Parse to any (uses default processor)
//	data, err := json.ParseAny(jsonStr)
//
//	// With configuration (uses config-cached processor)
//	cfg := json.SecurityConfig()
//	data, err = json.ParseAny(jsonStr, cfg)
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrInvalidJSON: jsonStr is not valid JSON for the target
// - ErrSizeLimit / ErrDepthLimit / ErrSecurityViolation: jsonStr fails the validation gates
func ParseAny(jsonStr string, cfg ...Config) (any, error) {
	return withProcessor(func(p *Processor) (any, error) {
		return p.ParseAny(jsonStr, cfg...)
	})
}

// Parse parses a JSON string into the target variable, mirroring Processor.Parse. target must be a non-nil pointer;
// use ParseAny to decode into an any.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrInvalidJSON: jsonStr is not valid JSON, or does not match target
// - ErrSizeLimit / ErrDepthLimit / ErrSecurityViolation: jsonStr fails the validation gates
// - JsonsError: target is nil (use ParseAny for an any result)
//
// Example:
//
//	var obj map[string]any
//	err := json.Parse(jsonStr, &obj)
//
//	// With configuration (optional trailing Config)
//	cfg := json.DefaultConfig()
//	cfg.PreserveNumbers = true
//	err = json.Parse(jsonStr, &obj, cfg)
func Parse(jsonStr string, target any, cfg ...Config) error {
	return withProcessorError(func(p *Processor) error {
		return p.Parse(jsonStr, target, cfg...)
	})
}

// SaveToFile saves JSON data to a file with optional configuration.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrSecurityViolation: filePath fails file-path security checks
// - the encoding errors of Encode: UnsupportedTypeError / UnsupportedValueError / MarshalerError, ErrSizeLimit, ErrDepthLimit
// - JsonsError: directory creation or file write failures (wrapped)
//
// Example:
//
//	// Simple save
//	err := json.SaveToFile("data.json", data)
//
//	// With pretty printing
//	cfg := json.PrettyConfig()
//	err = json.SaveToFile("data.json", data, cfg)
func SaveToFile(filePath string, data any, cfg ...Config) error {
	return withProcessorError(func(p *Processor) error {
		return p.SaveToFile(filePath, data, cfg...)
	})
}

// MarshalToFile marshals data to JSON and writes to a file.
//
// Errors: see SaveToFile.
//
// Example:
//
//	err := json.MarshalToFile("data.json", myStruct, json.PrettyConfig())
func MarshalToFile(filePath string, data any, cfg ...Config) error {
	return withProcessorError(func(p *Processor) error {
		return p.MarshalToFile(filePath, data, cfg...)
	})
}

// SaveToWriter writes JSON data to an io.Writer.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - JsonsError: writer is nil
// - the encoding errors of Encode: UnsupportedTypeError / UnsupportedValueError / MarshalerError, ErrSizeLimit, ErrDepthLimit
// - JsonsError: write failures (wrapped)
//
// Example:
//
//	var buf bytes.Buffer
//	err := json.SaveToWriter(&buf, data, json.PrettyConfig())
func SaveToWriter(writer io.Writer, data any, cfg ...Config) error {
	return withProcessorError(func(p *Processor) error {
		return p.SaveToWriter(writer, data, cfg...)
	})
}

// EncodeBatch encodes multiple key-value pairs as a JSON object.
//
// Errors: see Encode.
//
// Example:
//
//	result, err := json.EncodeBatch(map[string]any{"name": "Alice", "age": 30})
func EncodeBatch(pairs map[string]any, cfg ...Config) (string, error) {
	return withProcessor(func(p *Processor) (string, error) {
		return p.EncodeBatch(pairs, cfg...)
	})
}

// EncodeFields encodes specific fields from a struct or map.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrInvalidJSON: value cannot be parsed into an object
// - ErrTypeMismatch: value is not a JSON object, so its fields cannot be filtered
// - UnsupportedTypeError / UnsupportedValueError / MarshalerError: value cannot be encoded
// - ErrSizeLimit: encoded output exceeds MaxJSONSize
//
// Example:
//
//	result, err := json.EncodeFields(user, []string{"name", "email"})
func EncodeFields(value any, fields []string, cfg ...Config) (string, error) {
	return withProcessor(func(p *Processor) (string, error) {
		return p.EncodeFields(value, fields, cfg...)
	})
}

// EncodeStream encodes multiple values as a JSON array.
//
// Errors: see Encode.
//
// Example:
//
//	result, err := json.EncodeStream([]any{1, 2, 3}, json.PrettyConfig())
func EncodeStream(values any, cfg ...Config) (string, error) {
	return withProcessor(func(p *Processor) (string, error) {
		return p.EncodeStream(values, cfg...)
	})
}

// =============================================================================
// PreParse / CompiledPath - Unified API mirrors
// =============================================================================

// PreParse parses a JSON document once and returns a reusable ParsedJSON.
// This is the package-level mirror of Processor.PreParse: json.PreParse(s, cfg) behaves like p.PreParse(s, cfg) on the matching processor.
// Repeated GetFromParsed calls on the result avoid re-parsing.
//
// Example:
//
//	parsed, err := json.PreParse(jsonStr)
//	if err != nil {
//	 // Handle error
//	}
//	v, err := json.GetFromParsed(parsed, "user.name")
func PreParse(jsonStr string, cfg ...Config) (*ParsedJSON, error) {
	return withProcessor(func(p *Processor) (*ParsedJSON, error) {
		return p.PreParse(jsonStr, cfg...)
	})
}

// GetFromParsed retrieves a value from a pre-parsed document at the specified path.
// This is the package-level mirror of Processor.GetFromParsed.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrPathNotFound: path does not exist in the parsed tree
// - ErrTypeMismatch: a segment's access does not fit the container type (the same engine verdicts Get returns)
// - JsonsError: parsed is nil
//
// CONTRACT: the parsed tree is shared with the processor's parse cache and must not be mutated (see ParsedJSON.Data). The optional cfg is validation-only (see the Processor method's note).
// HOOKS: registered Before/After hooks do NOT run on this entry point —
// the parsed-document shortcuts navigate an existing tree without the operation funnel Get uses.
func GetFromParsed(parsed *ParsedJSON, path string, cfg ...Config) (any, error) {
	return withProcessor(func(p *Processor) (any, error) {
		return p.GetFromParsed(parsed, path, cfg...)
	})
}

// SetFromParsed sets a value in a pre-parsed document at the specified path, returning the updated ParsedJSON.
// This is the package-level mirror of Processor.SetFromParsed. HOOKS: registered Before/After hooks do NOT run on this entry point (see GetFromParsed).
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrInvalidPath: path syntax is invalid
// - ErrPathNotFound: path does not exist and CreatePaths is false
// - a descriptive (non-sentinel) error when a type conflict prevents setting
// - JsonsError: parsed is nil
func SetFromParsed(parsed *ParsedJSON, path string, value any, cfg ...Config) (*ParsedJSON, error) {
	return withProcessor(func(p *Processor) (*ParsedJSON, error) {
		return p.SetFromParsed(parsed, path, value, cfg...)
	})
}

// CompilePath compiles a path string for reuse with GetCompiled. This is the package-level mirror of Processor.CompilePath;
// the compiled-path cache is process-global, so both layers share entries. Call Release() on the result when done.
//
// SCOPE: compiled navigation is simple-shape only — GetCompiled does not replicate Get's distributed reads (see GetCompiled).
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrInvalidPath: path syntax is invalid
func CompilePath(path string) (*CompiledPath, error) {
	return withProcessor(func(p *Processor) (*CompiledPath, error) {
		return p.CompilePath(path)
	})
}

// GetCompiled retrieves a value from JSON using a pre-compiled path.
// This is the package-level mirror of Processor.GetCompiled. Validation follows the processor's own configuration —
// the method takes no per-call Config, so construct json.New(cfg) for Config-controlled validation.
//
// SCOPE: compiled navigation does not replicate Get's distributed reads — Get-only distribution
// lives on the explicit wildcard forms (e.g. "arr[*].key", "m[*][0]"). For the non-wildcard shapes
// both engines agree since the AUDIT-003 collection-producer gate: a property path over an array of
// objects errors on both (ErrTypeMismatch), and a leading index over nested arrays — e.g. "m[0]" on
// {"m":[[{"id":1}],[{"id":2}]]} — reads the first inner array plainly on both. Verify the target
// shape before migrating a hot Get to CompilePath/GetCompiled.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrInvalidJSON: jsonStr is not valid JSON, or fails the validation gates (ErrSizeLimit / ErrDepthLimit / ErrSecurityViolation)
// - ErrPathNotFound / ErrTypeMismatch: navigation fails on the compiled path
// - ErrInvalidPath: the compiled path carries Get-only segments (extract {…} / append [+]) the navigator rejects at execution time
// - JsonsError: cp is nil
func GetCompiled(jsonStr string, cp *CompiledPath) (any, error) {
	return withProcessor(func(p *Processor) (any, error) {
		return p.GetCompiled(jsonStr, cp)
	})
}

// asyncCloseSem is a SOFT budget,
// not a cap: a close goroutine holds a slot when one is free and runs Close() unbudgeted when the budget is full (never blocks the eviction caller) —
// goroutine growth is bounded by cache churn, not by this semaphore; see asyncCloseProcessor for the tradeoff disclosure.
var asyncCloseSem = make(chan struct{}, maxConcurrentCloses)

// asyncCloseProcessor closes a processor asynchronously (in a detached goroutine) with soft-bounded concurrency.
//
// Close() is internally bounded by waitForActiveOps(closeOperationTimeout), so the goroutine cannot hang indefinitely.
// maybeEvictConfigCache calls this on every pressure event; the goroutine performs exactly one Close() with no nested timeout,
// and the semaphore is soft (see below).
func asyncCloseProcessor(p *Processor) {
	go func() {
		// SAFETY: this goroutine runs library cleanup as a side effect of public cache-eviction
		// calls; a panic in Close() must not crash the caller. Registered first
		// so the semaphore-release defer still runs on panic (LIFO).
		defer func() {
			if r := recover(); r != nil {
				// sanitizeError: the raw panic value can embed document fragments — the same
				// log-site redaction discipline every other production panic log applies.
				fmt.Fprintf(os.Stderr, "json: warning: async processor close panicked: %s\n", sanitizeError(fmt.Errorf("%v", r)))
			}
		}()
		// Non-blocking acquire: never stall the eviction caller. getProcessorWithConfig (and thus
		// maybeEvictConfigCache) runs on the user's goroutine, so a blocking send here —
		// under cache-churn eviction with maxConcurrentCloses already in flight, each held for up
		// to closeOperationTimeout — would block a user calling a package-level function
		// with a fresh config. When the close-concurrency budget is full we run Close()
		// without a slot rather than block: Close() is internally bounded
		// by closeOperationTimeout, so this goroutine still cannot hang. The stale processor
		// is already detached from the cache, so the worst case under extreme churn is a few
		// extra transient goroutines, each terminating within the close timeout.
		select {
		case asyncCloseSem <- struct{}{}:
			defer func() { <-asyncCloseSem }()
		default:
		}
		_ = p.Close() // best-effort; bounded internally by closeOperationTimeout
	}()
}

// getProcessorWithConfig returns a processor configured with the given config.
// Uses caching for identical configurations to improve performance.
func getProcessorWithConfig(cfg Config) (*Processor, error) {
	// The cache key (hashConfig) cannot distinguish two different CustomPathParser functions —
	// the field contributes a single "is set" bit (see configFieldList). A cached processor built
	// with parser A would silently serve every call made with parser B, so configs carrying
	// a custom parser are never served from the registry. (Hooks have the same
	// instance-vs-type collision — see below.)
	if cfg.CustomPathParser != nil {
		return New(cfg)
	}
	// Same instance-vs-type collision for Hooks: hashConfig cannot tell two hook sets apart
	// (the field contributes a single "is set" bit), so the second caller's hooks would be
	// silently dropped and the first caller's hook chain would run on the second caller's
	// data. Never serve hook-carrying configs from the registry — mirror CustomPathParser.
	if len(cfg.Hooks) > 0 {
		return New(cfg)
	}

	// Compute cache key from config
	cacheKey := hashConfig(cfg)

	// Fast path: return a live cached processor if present. A stale entry (closed or wrong type)
	// is best-effort removed via CompareAndDelete, which deletes the slot only if it still holds
	// that same stale value — so we never drop a valid processor another goroutine just stored,
	// and the load-check-delete is atomic (no TOCTOU window between Load and Delete). On a miss —
	// including the rare race where a concurrent store lands right after our delete — we fall
	// through to the slow path, whose LoadOrStore resolves the winner correctly
	// (closing the loser).
	//
	// LEASE (retirement-window fix): the Load runs under configProcessorLeaseMu's read lock and
	// the handout increments the processor's leaseCount before releasing it. A retired processor's
	// close decision takes the write lock, so it cannot observe a zero count while a handout is
	// between Load and Add — the eviction can no longer close a processor a caller has received
	// but not yet used. Callers release via releaseProcessorLease when their operation completes
	// (every processorForCfg/getProcessorWithConfig call site defers it).
	configProcessorLeaseMu.RLock()
	if cached, ok := configProcessorCache.Load(cacheKey); ok {
		if p, ok := cached.(*Processor); ok && !p.IsClosed() {
			leaseCacheProcessor(p, configProcessorLeaseMu.RUnlock)
			return p, nil
		}
		configProcessorCache.CompareAndDelete(cacheKey, cached)
	}
	configProcessorLeaseMu.RUnlock()

	// Slow path: create new processor
	p, err := New(cfg)
	if err != nil {
		return nil, err
	}

	// Try to store in cache with retry for stale entries
	for range 3 {
		// Mark cache-resident BEFORE the store publishes the processor: a concurrent handout
		// could Load it the instant the store lands, and its releaseProcessorLease must see
		// the flag (plain bool is safe — happens-before via the sync.Map store). Marking a
		// processor that ends up NOT stored (LoadOrStore loser, exhausted-retry return below)
		// is harmless: its lease count is never read because no evictor can select an
		// uncached processor, and releaseProcessorLease's retired check keeps the stray
		// decrement inert.
		p.cacheLeased = true

		configProcessorLeaseMu.RLock()
		if existing, loaded := configProcessorCache.LoadOrStore(cacheKey, p); loaded {
			// Another goroutine stored first
			if ep, ok := existing.(*Processor); ok && !ep.IsClosed() {
				// Theirs is valid, lease it, close ours and use theirs
				leaseCacheProcessor(ep, configProcessorLeaseMu.RUnlock)
				_ = p.Close() // best-effort cleanup; error ignored as we're returning a valid processor
				return ep, nil
			}
			// Existing entry is stale; try to replace it atomically. The CAS stays inside the
			// read lock so our lease on the replacement is registered before any concurrent
			// retire decision (which needs the write lock) can observe the entry.
			if configProcessorCache.CompareAndSwap(cacheKey, existing, p) {
				leaseCacheProcessor(p, configProcessorLeaseMu.RUnlock)
				// Successfully replaced stale entry
				// Close the old stale processor asynchronously with timeout
				if staleProc, ok := existing.(*Processor); ok {
					asyncCloseProcessor(staleProc)
				}
				// Check cache size and evict if necessary, protecting the key
				// we just stored (see maybeEvictConfigCache)
				maybeEvictConfigCache(cacheKey)
				return p, nil
			}
			configProcessorLeaseMu.RUnlock()
			// CAS failed - close our processor and create a fresh one for retry
			_ = p.Close() // best-effort cleanup; orphaned processor on CAS failure
			p, err = New(cfg)
			if err != nil {
				return nil, err
			}
			continue
		}
		// Successfully stored new entry
		leaseCacheProcessor(p, configProcessorLeaseMu.RUnlock)
		// Check cache size and evict if necessary, protecting the key we just
		// stored (see maybeEvictConfigCache)
		maybeEvictConfigCache(cacheKey)
		return p, nil
	}

	// All attempts exhausted under heavy contention. The processor cache is only a performance
	// optimization — it must never fail the caller's operation. Return the freshly-built
	// processor uncached instead of erroring out. It is GC-collected once the caller drops
	// the reference (its cache cleanup goroutines are transient), so this does not leak
	// under the extreme churn required to actually reach this branch.
	// This last attempt never stored the processor, so no lease was acquired: clear the flag
	// so the caller's deferred releaseProcessorLease is an exact no-op instead of driving
	// leaseCount to −1 (inert today — no evictor can select an uncached processor — but kept
	// exact so the count stays meaningful if lease reasoning ever becomes load-bearing).
	p.cacheLeased = false
	return p, nil
}

// maybeEvictConfigCache evicts cache entries when the processor cache exceeds its size limit,
// serialized by configProcessorCacheMu. Evictees are retired via retireOrCloseCacheProcessor —
// closed immediately when no lease holder exists,
// otherwise left fully alive until the last holder's releaseProcessorLease (or the evictionLeaseFallbackDelay backstop) closes them;
// eviction order is hash-based, so behavior is consistent across runs.
//
// SAFETY: entries are deleted from the cache BEFORE their processor is closed,
// so a concurrent store racing the delete falls through to getProcessorWithConfig's slow path,
// whose LoadOrStore resolves the winner; configs carrying a custom parser are never served from the cache at all.
//
// RETIREMENT WINDOW (CLOSED): handouts carry a lease (see getProcessorWithConfig's fast path),
// so eviction can no longer close a processor a caller has received but not yet registered an operation on —
// the former "one spurious ErrProcessorClosed under ≥64 concurrent distinct configs" residual window is gone.
// Retired processors stay fully operational until the lease drains;
// operations that registered in time are drain-protected by Close's activeOps wait as before.
//
// protect is the cache key the CALLER is about to return a processor for: it is excluded from eviction candidates so a fresh store cannot evict-and-close its own processor,
// which would hand the caller one that asyncCloseProcessor is concurrently tearing down (spurious ErrProcessorClosed).
func maybeEvictConfigCache(protect uint64) {
	configProcessorCacheMu.Lock()

	var count int
	configProcessorCache.Range(func(_, _ any) bool {
		count++
		return true
	})

	if count < configProcessorCacheLimit {
		configProcessorCacheMu.Unlock()
		return
	}

	var keysToDelete []uint64
	var validEntries []struct {
		key  uint64
		proc *Processor
	}

	// Scan and categorize processors
	configProcessorCache.Range(func(key, value any) bool {
		cacheKey, keyOk := key.(uint64)
		if !keyOk {
			return true // skip invalid cache key type
		}
		// Never evict the caller's freshly stored key (see func comment).
		if cacheKey == protect {
			return true
		}
		if p, ok := value.(*Processor); ok {
			if p.IsClosed() {
				keysToDelete = append(keysToDelete, cacheKey)
			} else {
				validEntries = append(validEntries, struct {
					key  uint64
					proc *Processor
				}{cacheKey, p})
			}
		} else {
			keysToDelete = append(keysToDelete, cacheKey)
		}
		return true
	})

	// Delete closed/invalid processors first
	for _, key := range keysToDelete {
		configProcessorCache.Delete(key)
	}

	// If still over limit, evict entries using deterministic hash-based order
	// This ensures consistent eviction behavior across runs
	var toClose []*Processor
	if len(validEntries) >= configProcessorCacheLimit {
		// Sort by key hash to get deterministic eviction order
		// Keys with lower hash values are evicted first
		slices.SortFunc(validEntries, func(a, b struct {
			key  uint64
			proc *Processor
		}) int {
			if a.key < b.key {
				return -1
			}
			if a.key > b.key {
				return 1
			}
			return 0
		})

		evictCount := min(configProcessorCacheEvictNum, len(validEntries))

		for i := range evictCount {
			configProcessorCache.Delete(validEntries[i].key)
			toClose = append(toClose, validEntries[i].proc)
		}
	}

	// Release the cache mutex BEFORE the async close sends on asyncCloseSem. The sends are
	// NON-BLOCKING (asyncCloseProcessor's select falls through to a direct Close when the
	// 8-slot semaphore is saturated), so holding configProcessorCacheMu across them would not
	// stall — but releasing first keeps the close path entirely off the cache lock, matching
	// ShutdownGlobalProcessor's unlock-before-close ordering.
	configProcessorCacheMu.Unlock()

	// Retire (or close, when no lease holder remains) evicted processors with bounded
	// concurrency
	for _, proc := range toClose {
		retireOrCloseCacheProcessor(proc)
	}
}
