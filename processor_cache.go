package json

import (
	"github.com/cybergodev/json/internal"
)

// ClearCache clears all cached data. No-op on a nil Processor.
func (p *Processor) ClearCache() {
	if p == nil {
		return
	}
	if p.cache != nil {
		p.cache.Clear()
	}
}

// invalidateJSONCacheHashed removes all cached results associated with a JSON document,
// preventing stale cache hits after mutations (Set, Delete, SetMultiple).
// Callers that already hold the document's identity hash pass it directly: Set/Delete receive it from prepareOperation and SetMultiple computes it once alongside its validation prehash —
// one full-document scan per mutation instead of two (validation self-hash + invalidation re-hash).
// jsonHash MUST equal hashStringToUint64(jsonStr) for the document being invalidated;
// the 0 sentinel (cache disabled) short-circuits below before use.
func (p *Processor) invalidateJSONCacheHashed(jsonHash uint64) {
	if !p.config.EnableCache || p.cache == nil {
		return
	}

	// PERFORMANCE: Set/Delete call this on every mutation. When the cache holds no entries there
	// is nothing to invalidate, so skip the per-shard scan entirely. Profiling showed
	// that with the default config (cache enabled) this path dominated Set/Delete CPU even though
	// Set never populates the cache — the scan ran write-locked across every shard for no work.
	if p.cache.EntryCount() == 0 {
		return
	}

	// Cache entries are keyed by the document's identity hash, so invalidation passes the hash
	// directly — no hex-string formatting and no substring matching against composed
	// keys (see DeleteByJSONHash).
	p.cache.DeleteByJSONHash(jsonHash)
}

// hashStringToUint64 generates a 64-bit identity hash used as cache identity for result/parse caches and cache invalidation.
//
// CORRECTNESS: Always hashes the FULL string. It is the cache identity for computed results (Get/parse/encode) keyed by JSON content —
// a collision returns a WRONG cached result.
// A sampled variant (examining only first/middle/last bytes of large inputs) was removed for exactly this reason: two equal-length documents that differ outside the sample windows collide.
// The full scan is negligible compared to the JSON parse it guards, so correctness wins over the micro-optimization.
//
// PERFORMANCE: routes through the runtime memhash (AES-NI accelerated) instead of FNV-1a's serial per-block multiply chain —
// pprof measured that chain at ~30% of Get CPU, while the full-document memhash scan is an order of magnitude faster.
// The value is an in-process key only: it pairs with validationCacheKeyFor's h1 (see its comment) — switch both sides together.
func hashStringToUint64(s string) uint64 {
	return internal.HashStringIdentity(s)
}

// createCacheKeyWithHash creates a cache key using a pre-computed document hash.
// PERFORMANCE: returns a comparable internal.CacheKey struct instead of building an "op:hash16:path:opts" string —
// key construction allocates nothing, and the cache shards off JSONHash without re-hashing the key.
// Uses pointer identity check for default config to avoid 40+ field comparisons.
func (p *Processor) createCacheKeyWithHash(operation string, jsonHash uint64, path string, options *Config) internal.CacheKey {
	// Determine if options are default. Pointer-identity covers the overwhelmingly
	// common case (prepareOptions hands out the shared default singleton), avoiding
	// a 40+ field configFieldsEqual scan on every cache-key build.
	//
	// A value-supplied Config that happens to equal DefaultConfig() must NOT fold onto the no-cfg
	// key: option RESOLUTION keys "was a cfg supplied" off the same pointer-identity test (see
	// parseJSON's hasCfg), so on a processor whose baked config differs from the default the two
	// modes decode differently (e.g. PreserveNumbers) and need distinct keys. Sharing OptHash 0
	// let whichever mode ran first poison the other's cached results.
	if options == nil || options == &defaultConfigSingleton {
		return internal.CacheKey{Op: operation, JSONHash: jsonHash, Path: path}
	}
	// hashConfig maps a default-valued cfg to the reserved hash 1 — distinct from the no-cfg
	// OptHash 0 above. The field hash is 2^-64-unlikely to collide with 0 — remap defensively.
	optHash := hashConfig(*options)
	if optHash == 0 {
		optHash = 1
	}
	return internal.CacheKey{Op: operation, JSONHash: jsonHash, Path: path, OptHash: optHash}
}

// validateAndCacheKey validates jsonStr against options and returns the document-keyed CacheKey for op (empty path) in one step.
//
// It exists for the non-Get cache consumers (PreParse/Prettify/Compact/Valid),
// which all follow the same validate → build-key sequence: the document hash needed for the key is computed once HERE and threaded into the validation cache lookup,
// so the input is identity-hashed once per operation instead of twice (validation self-hash + createCacheKey).
//
// With the result cache disabled there is no key to build — validation runs alone (self-hashing) and the zero CacheKey is returned.
// Callers' subsequent getCachedResult/setCachedResult calls on the zero key are no-ops: their EnableCache guards short-circuit before touching the cache.
func (p *Processor) validateAndCacheKey(op, jsonStr string, options *Config) (internal.CacheKey, error) {
	// Honor SkipValidation (essential DoS checks only) in Get's validation funnel. Under skip
	// the zero CacheKey is returned: the result cache is bypassed, mirroring
	// the validation-skipping intent (the identity hash for a real key would re-scan
	// the document anyway).
	if p.effectiveSkipValidation(options) {
		return internal.CacheKey{}, p.validateInputEssentialFor(jsonStr, options)
	}
	if !p.config.EnableCache {
		return internal.CacheKey{}, p.validateInputForOptions(jsonStr, options)
	}
	jsonHash := hashStringToUint64(jsonStr)
	if err := p.validateInputForOptionsHashed(jsonStr, options, jsonHash); err != nil {
		return internal.CacheKey{}, err
	}
	return p.createCacheKeyWithHash(op, jsonHash, "", options), nil
}

// getCachedPathSegments gets parsed path segments for the recursive processor.
//
// PERFORMANCE: delegates to internal.ParsePath,
// whose process-wide shared segment cache serves every caller (its own fast paths, iterators, path validation).
// Navigation (recursive.go) treats segments as read-only, the same contract all other ParsePath callers already rely on.
func (p *Processor) getCachedPathSegments(path string) ([]internal.PathSegment, error) {
	// Honor Config.CustomPathParser. Custom parsers bypass the global segment cache — it is keyed
	// by path string alone and cannot distinguish parser implementations.
	if p.config.CustomPathParser != nil {
		return parsePathGuarded(p.config.CustomPathParser, path)
	}
	return internal.ParsePath(path)
}

// getCachedResult retrieves a cached result if available
func (p *Processor) getCachedResult(key internal.CacheKey) (any, bool) {
	if !p.config.EnableCache || key == (internal.CacheKey{}) {
		return nil, false
	}
	return p.cache.Get(key)
}

// setCachedResult stores a result in cache with security validation. options may be nil.
// Takes a plain *Config parameter instead of a variadic form — exactly one option is ever passed,
// and a variadic invites silent multi-argument misuse.
//
// floorBytes forwards a caller-known lower bound on the value's accounted size
// (see CacheManager.SetWithFloor): estimateSize is a node-budget-capped walk, so a value
// whose bulk sits past the budget can be under-accounted by orders of magnitude and slip
// past the admission gate's memory ceiling. Callers without a cheap lower bound pass 0.
//
// Struct keys are built from internal op tags and the already-validated document hash, so there is no composed string key to inject.
func (p *Processor) setCachedResult(key internal.CacheKey, result any, options *Config, floorBytes int) {
	// Zero key stays inert (see setCachedResultInternal).
	if !p.config.EnableCache || key == (internal.CacheKey{}) {
		return
	}

	// Check if caching is enabled for this operation. With no cfg
	// (the shared singleton), the processor's baked CacheResults applies.
	cacheResults := p.config.CacheResults
	if options != nil && options != &defaultConfigSingleton {
		cacheResults = options.CacheResults
	}
	if !cacheResults {
		return
	}

	// Security validation: don't cache potentially sensitive data
	if p.containsSensitiveData(result) {
		return
	}

	p.cache.SetWithFloor(key, result, floorBytes)
}

// setCachedResultInternal stores a result in the cache without a sensitive-data check,
// for trusted internal results (parsed JSON, navigation results) where security validation already happened at input,
// skipping the sensitive-data scan. floorBytes forwards a caller-known lower bound on the value's size (see CacheManager.SetWithFloor);
// the parse-cache sites pass the source document's byte length so the admission gate cannot be defeated by bulk parked below the estimator's node budget.
func (p *Processor) setCachedResultInternal(key internal.CacheKey, result any, floorBytes int) {
	// The zero CacheKey must stay inert here. Under SkipValidation validateAndCacheKey returns
	// the zero key while EnableCache may still be true — caching under it would collide every
	// skip-mode document onto one entry and serve wrong results.
	if !p.config.EnableCache || key == (internal.CacheKey{}) {
		return
	}

	p.cache.SetWithFloor(key, result, floorBytes)
}

// invalidateCachedResult removes a cache entry by key. Used when a cached value has a type mismatch (corrupted entry).
func (p *Processor) invalidateCachedResult(key internal.CacheKey) {
	if !p.config.EnableCache || key == (internal.CacheKey{}) {
		return
	}
	p.cache.Delete(key)
}

// containsSensitiveData checks if the result contains sensitive information SECURITY: Delegates to securityValidator for consistent detection logic
func (p *Processor) containsSensitiveData(result any) bool {
	return p.securityValidator.containsSensitiveData(result)
}
