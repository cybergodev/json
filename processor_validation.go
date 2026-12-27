package json

import (
	"fmt"
	"slices"
	"strings"

	"github.com/cybergodev/json/internal"
)

// Processor validation funnel: the per-operation input/path validation entry points and the path-segment pool.
// Split out of processor_stats.go — validation is the Processor's core gate, not stats.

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

// validateInputBytes is validateInput for []byte input (the byte entry points): the
// byte-native validator avoids the string(data) conversion the string entry would force —
// a validation-cache hit serves the call allocation-free, a miss converts once inside
// validateJSONInputBytes. Verdicts identical (see securityValidator.validateJSONInputBytes).
func (p *Processor) validateInputBytes(data []byte) error {
	return p.securityValidator.validateJSONInputBytes(data)
}

// additionalPatternsEqual reports whether two AdditionalDangerousPatterns slices carry the same patterns: nil and empty compare equal,
// otherwise element-wise == (order-sensitive). The value semantics api.go's configFieldList entry applies —
// that entry calls this helper so the two surfaces cannot drift.
func additionalPatternsEqual(a, b []DangerousPattern) bool {
	return slices.Equal(a, b)
}

// allowedDirsEqual reports whether two AllowedFileDirs slices carry the same entries: nil and empty compare equal,
// otherwise element-wise == (order-sensitive).
// api.go's configFieldList entry calls this helper so the comparison surface stays single.
func allowedDirsEqual(a, b []string) bool {
	return slices.Equal(a, b)
}

// validatorSpec carries the config fields that shape a securityValidator (maxPathLength is a package const on both sides — not carried).
// Single source for the three hand-synced call sites: New's baked validator, buildTransientValidator,
// and securityFieldsMatch's equality verdict — adding a validator-shaping config field touches this struct and nothing else.
type validatorSpec struct {
	maxJSONSize             int64
	maxNestingDepthSecurity int
	fullSecurityScan        bool
	disableDefaultPatterns  bool
	detectDuplicateKeys     bool
	maxObjectKeys           int
	maxArrayElements        int
	additionalPatterns      []DangerousPattern
}

// validatorSpecFromConfig extracts the validator-shaping fields from a configuration.
// Both compared configs are post-Validate() clamped copies at every call site,
// so the comparison reads clamped values with no staleness window.
func validatorSpecFromConfig(cfg *Config) validatorSpec {
	return validatorSpec{
		maxJSONSize:             cfg.MaxJSONSize,
		maxNestingDepthSecurity: cfg.MaxNestingDepthSecurity,
		fullSecurityScan:        cfg.FullSecurityScan,
		disableDefaultPatterns:  cfg.DisableDefaultPatterns,
		detectDuplicateKeys:     cfg.DetectDuplicateKeys,
		maxObjectKeys:           cfg.MaxObjectKeys,
		maxArrayElements:        cfg.MaxArrayElements,
		additionalPatterns:      cfg.AdditionalDangerousPatterns,
	}
}

// equal reports whether two specs produce identical validators.
func (s validatorSpec) equal(other validatorSpec) bool {
	return s.maxJSONSize == other.maxJSONSize &&
		s.maxNestingDepthSecurity == other.maxNestingDepthSecurity &&
		s.fullSecurityScan == other.fullSecurityScan &&
		s.disableDefaultPatterns == other.disableDefaultPatterns &&
		s.detectDuplicateKeys == other.detectDuplicateKeys &&
		s.maxObjectKeys == other.maxObjectKeys &&
		s.maxArrayElements == other.maxArrayElements &&
		additionalPatternsEqual(s.additionalPatterns, other.additionalPatterns)
}

// newValidator builds the securityValidator the spec describes.
func (s validatorSpec) newValidator() *securityValidator {
	return newSecurityValidator(
		s.maxJSONSize,
		maxPathLength,
		s.maxNestingDepthSecurity,
		s.fullSecurityScan,
		s.disableDefaultPatterns,
		s.detectDuplicateKeys,
		toInternalPatterns(s.additionalPatterns),
		s.maxObjectKeys,
		s.maxArrayElements,
	)
}

// securityFieldsMatch reports whether cfg's validator-shaping fields equal the processor's baked configuration,
// i.e. whether p.securityValidator is EXACTLY the validator a transient per-call build would produce (maxPathLength is a package const on both sides — not compared).
// Options are post-Validate() clamped copies at every call site (prepareOperation validates after prepareOptions),
// so the comparison reads clamped values with no staleness window.
func (p *Processor) securityFieldsMatch(cfg *Config) bool {
	return validatorSpecFromConfig(cfg).equal(validatorSpecFromConfig(&p.config))
}

// validateInputForOptions validates jsonStr against the effective security limits: per-call options when the caller supplied a Config,
// otherwise the processor's baked-in config.
//
// This makes per-call MaxJSONSize / MaxNestingDepthSecurity / FullSecurityScan / DisableDefaultPatterns actually take effect across all cfg-accepting operations: Get,
// Set, Delete, Valid, Parse, GetMultiple, SetMultiple, Prettify, Compact, ValidateSchema, PreParse,
// and WarmupCache.
// It preserves prior behavior for no-cfg calls: a processor built with SecurityConfig still enforces its own limits when its methods are called without a per-call Config.
//
// The branching keys off the shared &defaultConfigSingleton sentinel — exactly the value prepareOptions returns when len(cfg)==0 —
// so the common no-cfg hot path stays on the cached p.securityValidator with no allocation.
// A per-call cfg whose eight validator-shaping fields equal the baked ones (securityFieldsMatch)
// routes to the same cached validator: sharing its validation cache is exactly equivalent
// because MaxJSONSize is re-checked before the cache lookup
// and the global pattern-generation counter covers registry changes
// (a cfg with DIFFERENT patterns must not share — the generation counter does not track
// per-config patterns).
// Any other cfg builds a transient, cache-less validator.
func (p *Processor) validateInputForOptions(jsonStr string, options *Config) error {
	// nil-options guard for parity with the bytes variant below (current callers always
	// pass prepareOptions products; the guard keeps the three entries' contracts aligned).
	if options == nil || options == &defaultConfigSingleton || p.securityFieldsMatch(options) {
		return p.validateInput(jsonStr)
	}
	return buildTransientValidator(options).validateJSONInput(jsonStr)
}

// validateInputForOptionsHashed is validateInputForOptions for callers that already hold
// the document's identity hash (internal.HashStringIdentity — runtime maphash, NOT FNV-1a):
// the hash feeds the validation-cache lookup on BOTH branches —
// the processor's cached validator and the per-call-cfg transient validator (whose cache is disabled anyway, so the shared hash only replaces its internal computation).
// jsonHash MUST equal hashStringToUint64(jsonStr).
func (p *Processor) validateInputForOptionsHashed(jsonStr string, options *Config, jsonHash uint64) error {
	// nil-options guard for parity with the bytes variant below.
	if options == nil || options == &defaultConfigSingleton || p.securityFieldsMatch(options) {
		return p.securityValidator.validateJSONInputPrehashed(jsonStr, jsonHash)
	}
	return buildTransientValidator(options).validateJSONInputPrehashed(jsonStr, jsonHash)
}

// validateInputForOptionsBytes is validateInputForOptions for []byte input (Processor.Unmarshal / Decoder.Decode / Indent):
// the no-cfg (and baked-equal cfg) branch routes to the byte-native validator — a validation-cache
// hit serves the call with zero conversions, and a miss converts once inside validateJSONInputBytes;
// a differing cfg builds the transient validator and converts once, mirroring the string entry's cost.
func (p *Processor) validateInputForOptionsBytes(data []byte, options *Config) error {
	if options == nil || options == &defaultConfigSingleton || p.securityFieldsMatch(options) {
		return p.securityValidator.validateJSONInputBytes(data)
	}
	return buildTransientValidator(options).validateJSONInputBytes(data)
}

// validateInputEssentialForBytes is validateInputEssentialFor for []byte input:
// the size floor rejects before any conversion and the structural scan reads the caller's buffer
// directly — the SkipValidation byte paths (Unmarshal/Decode/Indent) run allocation-free.
func (p *Processor) validateInputEssentialForBytes(data []byte, options *Config) error {
	limits := options
	if options == nil || options == &defaultConfigSingleton {
		limits = &p.config
	}
	return validateEssentialLimitsBytes(data, limits.MaxJSONSize, limits.MaxNestingDepthSecurity,
		limits.MaxObjectKeys, limits.MaxArrayElements, limits.DetectDuplicateKeys)
}

// validateInputEssentialFor performs only the essential DoS-floor checks (size, nesting depth, per-container caps, opt-in duplicate keys) against the limits EFFECTIVE for this call.
// SECURITY: these checks protect the process from DoS and are always enforced,
// even when SkipValidation is true for trusted input. options is a prepareOptions product: the shared singleton —
// or nil, on the ungoverned no-cfg Unmarshal/Prettify/Parse fast paths —
// means "no cfg supplied" and resolves to the processor's baked config.
// Resolving per call keeps SkipValidation consistent with the merge/Compare funnels,
// where a per-call cfg tightening MaxJSONSize/depth/container caps is honored (the baked-only variant silently ignored it).
func (p *Processor) validateInputEssentialFor(jsonStr string, options *Config) error {
	limits := options
	if options == nil || options == &defaultConfigSingleton {
		limits = &p.config
	}
	return validateEssentialLimits(jsonStr, limits.MaxJSONSize, limits.MaxNestingDepthSecurity,
		limits.MaxObjectKeys, limits.MaxArrayElements, limits.DetectDuplicateKeys)
}

// securityValidatorFor resolves the validator a security scan must run under for this call:
// the cached p.securityValidator for no-cfg calls
// (or a cfg whose validator-shaping fields equal the baked ones)
// and a cache-less transient otherwise —
// the same resolution validateInputForOptions applies to input scans,
// so a mutation-result or planted-tree guard verdicts under the caller's ACTIVE pattern set (per-call AdditionalDangerousPatterns / DisableDefaultPatterns take effect on results too).
func (p *Processor) securityValidatorFor(options *Config) *securityValidator {
	if options == nil || options == &defaultConfigSingleton || p.securityFieldsMatch(options) {
		return p.securityValidator
	}
	return buildTransientValidator(options)
}

// validatePath validates a JSON path string with enhanced security and efficiency
func (p *Processor) validatePath(path string) error {
	// Use the cached security validator instead of creating a new one each time
	return p.securityValidator.validatePathInput(path)
}

// validatePathForOptions resolves path validation for an operation's SkipValidation state: the full security scan normally,
// the cheaper syntax-only internal.ValidatePath under skip,
// so one cfg cannot accept a path in one operation and reject the same path in another.
// CustomParser parity: a custom-path-parser processor accepts paths the built-in grammar's security scan legitimately rejects (e.g. JSONPath's ".." recursive descent) —
// CompilePath already does (length bound only), so path-based Get/Set/Delete must not reject the same paths,
// or CompilePath-accepted paths are unnavigable on the same processor. With a parser in effect,
// only the parser-agnostic checks remain; grammar concerns belong to the parser. The raw error is returned unwrapped —
// callers shape it into their own operation error (validateOperationInputHashed adds the newPathError wrap on its skip branch).
func (p *Processor) validatePathForOptions(path string, options *Config) error {
	if p.hasCustomPathParser(options) {
		return validateCustomParserPath(path, p.securityValidator.maxPathLength)
	}
	if p.effectiveSkipValidation(options) {
		return internal.ValidatePath(path)
	}
	return p.validatePath(path)
}

// hasCustomPathParser reports whether a custom parser is in effect for this call: a per-call cfg parser delegates the op (delegateForPerCallParser semantics),
// and a baked parser wins otherwise — either source routes the path to the custom-grammar check.
func (p *Processor) hasCustomPathParser(options *Config) bool {
	if options != nil && options != &defaultConfigSingleton && options.CustomPathParser != nil {
		return true
	}
	return p.config.CustomPathParser != nil
}

// validateCustomParserPath applies the parser-agnostic path checks shared with CompilePath's custom-parser branch: the length bound (same error shape) and NUL-byte rejection.
// Grammar- level concerns (traversal patterns, percent encodings, zero-width characters) are the custom syntax's domain —
// the built-in scan's rejections there are exactly what a custom grammar may legitimately use (see CompilePath).
func validateCustomParserPath(path string, maxLen int) error {
	if len(path) > maxLen {
		return newPathError(path, fmt.Sprintf("path length %d exceeds maximum %d", len(path), maxLen), ErrInvalidPath)
	}
	if strings.IndexByte(path, 0) != -1 {
		return newPathError(path, "null byte injection detected", ErrSecurityViolation)
	}
	return nil
}

// buildTransientValidator constructs the one-shot validator for a per-call cfg whose validator-shaping fields differ from the baked ones,
// with result caching disabled: a single-use lifetime makes caching pure waste
// (the lazy CAS would allocate a validationCache + entry on first success,
// ~14KB per cfg'd call, pinning large inputs until GC).
// newJSONLLineValidator is the deliberately different-caps variant of this shape.
func buildTransientValidator(options *Config) *securityValidator {
	sv := validatorSpecFromConfig(options).newValidator()
	sv.disableValidationCache()
	return sv
}
