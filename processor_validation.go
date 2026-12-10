package json

import "github.com/cybergodev/json/internal"

// Processor validation funnel: the per-operation input/path validation
// entry points and the path-segment pool. Split out of processor_stats.go
// (AD-002 M#2) — validation is the Processor's core gate, not stats.

// getPathSegments gets a path segments slice from the pool.
// Returns a pointer to preserve pool identity for correct return via putPathSegments.
func (p *Processor) getPathSegments() *[]internal.PathSegment {
	return internal.GetPathSegmentSlice(8)
}

// putPathSegments returns a path segments slice to the pool.
func (p *Processor) putPathSegments(segments *[]internal.PathSegment) {
	if segments == nil {
		return
	}
	internal.PutPathSegmentSlice(segments)
}

// validateInput validates JSON input string with optimized security checks
func (p *Processor) validateInput(jsonString string) error {
	return p.securityValidator.validateJSONInput(jsonString)
}

// additionalPatternsEqual reports whether two AdditionalDangerousPatterns slices carry the same
// patterns: nil and empty compare equal, otherwise element-wise == (order-sensitive), mirroring
// the value semantics of api.go's configFieldList entry.
func additionalPatternsEqual(a, b []DangerousPattern) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// securityFieldsMatch reports whether cfg's validator-shaping fields equal the processor's baked
// configuration, i.e. whether p.securityValidator is EXACTLY the validator a transient
// per-call build would produce (maxPathLength is a package const on both sides — not compared).
// Options are post-Validate() clamped copies at every call site (prepareOperation validates
// after prepareOptions), so the comparison reads clamped values with no staleness window.
func (p *Processor) securityFieldsMatch(cfg *Config) bool {
	return cfg.MaxJSONSize == p.config.MaxJSONSize &&
		cfg.MaxNestingDepthSecurity == p.config.MaxNestingDepthSecurity &&
		cfg.FullSecurityScan == p.config.FullSecurityScan &&
		cfg.DisableDefaultPatterns == p.config.DisableDefaultPatterns &&
		cfg.DetectDuplicateKeys == p.config.DetectDuplicateKeys &&
		cfg.MaxObjectKeys == p.config.MaxObjectKeys &&
		cfg.MaxArrayElements == p.config.MaxArrayElements &&
		additionalPatternsEqual(cfg.AdditionalDangerousPatterns, p.config.AdditionalDangerousPatterns)
}

// validateInputForOptions validates jsonStr against the effective security limits: per-call
// options when the caller supplied a Config, otherwise the processor's baked-in config.
//
// This makes per-call MaxJSONSize / MaxNestingDepthSecurity / FullSecurityScan /
// DisableDefaultPatterns actually take effect across all cfg-accepting operations: Get, Set,
// Delete, Valid, Parse, GetMultiple, SetMultiple, Prettify, Compact, ValidateSchema, PreParse,
// and WarmupCache. It preserves prior behavior for no-cfg calls: a processor built
// with SecurityConfig still enforces its own limits when its methods are called
// without a per-call Config.
//
// The branching keys off the shared &defaultConfigSingleton sentinel — exactly
// the value prepareOptions returns when len(cfg)==0 — so the common no-cfg hot
// path stays on the cached p.securityValidator with no allocation. A per-call cfg whose eight
// validator-shaping fields equal the baked ones (securityFieldsMatch) routes to the same cached
// validator: sharing its validation cache is exactly equivalent because MaxJSONSize is
// re-checked before the cache lookup and the global pattern-generation counter covers registry
// changes (a cfg with DIFFERENT patterns must not share — the generation counter does not track
// per-config patterns). Any other cfg builds a transient, cache-less validator.
func (p *Processor) validateInputForOptions(jsonStr string, options *Config) error {
	if options == &defaultConfigSingleton || p.securityFieldsMatch(options) {
		return p.validateInput(jsonStr)
	}
	sv := newSecurityValidator(
		options.MaxJSONSize,
		maxPathLength,
		options.MaxNestingDepthSecurity,
		options.FullSecurityScan,
		options.DisableDefaultPatterns,
		options.DetectDuplicateKeys,
		toInternalPatterns(options.AdditionalDangerousPatterns),
		options.MaxObjectKeys,
		options.MaxArrayElements,
	)
	// Transient one-shot validator: caching is opted out (the
	// lazy CAS otherwise allocates a validationCache + entry on first
	// success, ~14KB per cfg'd call, pinning large inputs until GC).
	// Nothing is ever allocated or cached here.
	sv.disableValidationCache()
	return sv.validateJSONInput(jsonStr)
}

// validateInputForOptionsHashed is validateInputForOptions for callers that already hold
// the document's identity hash (internal.HashStringIdentity — runtime maphash, NOT FNV-1a):
// the hash feeds the validation-cache lookup on BOTH branches — the processor's cached validator
// and the per-call-cfg transient validator (whose cache is disabled anyway, so the shared hash
// only replaces its internal computation). jsonHash MUST equal hashStringToUint64(jsonStr).
func (p *Processor) validateInputForOptionsHashed(jsonStr string, options *Config, jsonHash uint64) error {
	if options == &defaultConfigSingleton || p.securityFieldsMatch(options) {
		return p.securityValidator.validateJSONInputPrehashed(jsonStr, jsonHash)
	}
	sv := newSecurityValidator(
		options.MaxJSONSize,
		maxPathLength,
		options.MaxNestingDepthSecurity,
		options.FullSecurityScan,
		options.DisableDefaultPatterns,
		options.DetectDuplicateKeys,
		toInternalPatterns(options.AdditionalDangerousPatterns),
		options.MaxObjectKeys,
		options.MaxArrayElements,
	)
	// Transient one-shot validator: caching is opted out (see
	// validateInputForOptions). Nothing is ever allocated or cached here.
	sv.disableValidationCache()
	return sv.validateJSONInputPrehashed(jsonStr, jsonHash)
}

// validateInputEssential performs only essential safety checks (size + depth).
// SECURITY: These checks protect the process from DoS and must always be enforced,
// even when SkipValidation is true for trusted input.
func (p *Processor) validateInputEssential(jsonString string) error {
	return p.securityValidator.validateJSONInputEssential(jsonString)
}

// validatePath validates a JSON path string with enhanced security and efficiency
func (p *Processor) validatePath(path string) error {
	// Use the cached security validator instead of creating a new one each time
	return p.securityValidator.validatePathInput(path)
}
