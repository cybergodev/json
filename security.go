package json

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/cybergodev/json/internal"
	"golang.org/x/text/unicode/norm"
)

// Security validation thresholds - named constants for clarity
const (
	// securitySmallJSONThreshold is the size threshold for full security scanning (4KB)
	// JSON strings smaller than this are always fully scanned
	securitySmallJSONThreshold = 4096

	// securityScanWindowSize is the window size for rolling security scans (32KB)
	// Fits well in CPU cache for efficient scanning
	securityScanWindowSize = 32768

	// securitySampleSize is the size of samples taken from different regions (4KB)
	// Used for suspicious character density checks
	securitySampleSize = 4096

	// securityNestingValidationThreshold is the size threshold for detailed nesting validation (64KB)
	// Smaller JSON relies on standard library's built-in validation
	securityNestingValidationThreshold = 65536

	// securityMaxTotalBrackets is the maximum total bracket count allowed (1 million)
	// Prevents DoS attacks with massive bracket structures
	securityMaxTotalBrackets = 1000000

	// securityMaxConsecutiveOpens is the maximum consecutive opening brackets (100)
	// Detects anomaly patterns that could indicate attacks
	securityMaxConsecutiveOpens = 100

	// securityCacheHighWatermark is the entry-count high watermark for
	// age-ordered eviction of the validation cache. Inserting at/above it
	// evicts the oldest 25% first, so the steady-state size oscillates in
	// [6001, 8000] rather than sitting at the watermark.
	securityCacheHighWatermark = 8000

	// securityLocalDensityThreshold is the maximum allowed suspicious character density in sample regions (0.5%)
	// Used for beginning, middle, and end samples of JSON strings
	securityLocalDensityThreshold = 0.005

	// securityOverallDensityThreshold is the maximum allowed suspicious character density across entire string (0.3%)
	// Lower threshold catches attacks that spread malicious content thinly
	securityOverallDensityThreshold = 0.003
)

// dangerousPattern represents a single dangerous pattern for security validation
type dangerousPattern struct {
	pattern string
	name    string
}

// dangerousPatterns contains all dangerous patterns for security validation
// This is defined at package level to avoid allocation on each validation call
var dangerousPatterns = []dangerousPattern{
	// Critical patterns (always checked first)
	{"__proto__", "prototype pollution"},
	{"constructor[", "constructor access"},
	{"prototype.", "prototype manipulation"},
	// HTML/XML injection patterns
	{"<script", "script tag injection"},
	{"<iframe", "iframe injection"},
	{"<object", "object injection"},
	{"<embed", "embed injection"},
	{"<svg", "svg injection"},
	// Protocol patterns
	{"javascript:", "javascript protocol"},
	{"vbscript:", "vbscript protocol"},
	// Code execution patterns
	{"eval(", "dynamic code execution"},
	{"setTimeout(", "timer manipulation"},
	{"setInterval(", "interval manipulation"},
	{"require(", "code injection"},
	{"new function(", "dynamic function creation"},
	// DOM access patterns
	{"document.cookie", "cookie access"},
	{"window.location", "redirect manipulation"},
	{"innerhtml", "DOM manipulation"},
	// Encoding bypass patterns
	{"fromcharcode(", "character encoding bypass"},
	{"atob(", "base64 decoding"},
	{"expression(", "CSS expression injection"},
	// Event handlers (common injection vectors)
	{"onerror", "event handler injection"},
	{"onload", "event handler injection"},
	{"onclick", "event handler injection"},
	{"onmouseover", "event handler injection"},
	{"onfocus", "event handler injection"},
	// Prototype pollution patterns
	{"__defineGetter__", "getter definition"},
	{"__defineSetter__", "setter definition"},
}

// criticalPatterns are always fully scanned regardless of JSON size
// These patterns are too dangerous to miss due to sampling
var criticalPatterns = []dangerousPattern{
	{"__proto__", "prototype pollution"},
	{"constructor[", "constructor access"},
	{"prototype.", "prototype manipulation"},
}

// prefilteredPattern pairs a dangerous pattern with its case-folded second
// byte so the single-pass scanner can reject first-byte coincidences with a
// single compare before paying for the slice construction and the full
// case-insensitive comparison. patternIndex maps back into dangerousPatterns
// so the recording mode of scanWindowPatterns can file matches by pattern
// (P-003).
type prefilteredPattern struct {
	pattern      string
	secondByte   byte // case-folded pattern[1]
	patternIndex int  // index into dangerousPatterns
}

// dangerousPatternGroups buckets dangerousPatterns by their case-folded first
// byte. Computed once at init: dangerousPatterns is never mutated after
// declaration. Drives scanWindowPatterns' single pass.
var dangerousPatternGroups [256][]prefilteredPattern

func init() {
	for i, dp := range dangerousPatterns {
		// Patterns shorter than 2 bytes cannot use the second-byte check and
		// have no slot in this prefilter (none exist in the built-in set).
		if len(dp.pattern) < 2 {
			continue
		}
		c := internal.FoldLowerASCII(dp.pattern[0])
		dangerousPatternGroups[c] = append(dangerousPatternGroups[c], prefilteredPattern{
			pattern:      dp.pattern,
			secondByte:   internal.FoldLowerASCII(dp.pattern[1]),
			patternIndex: i,
		})
	}
	if len(sensitivePatterns) > 0 {
		minSensitivePatternLen = len(sensitivePatterns[0])
		for _, p := range sensitivePatterns[1:] {
			if len(p) < minSensitivePatternLen {
				minSensitivePatternLen = len(p)
			}
		}
	}
	// P-003: first-byte buckets for the sensitive-pattern single-pass scan.
	// Patterns shorter than 2 bytes cannot use the second-byte check and have
	// no slot here (none exist in the built-in set; the shortest is 3).
	for _, p := range sensitivePatterns {
		if len(p) < 2 {
			continue
		}
		sensitivePatternGroups[p[0]] = append(sensitivePatternGroups[p[0]], sensitivePrefiltered{
			pattern:    p,
			secondByte: p[1],
		})
	}
}

// scanWindowPatterns is the single-pass built-in-pattern scanner behind
// scanWindowForPatterns, in two modes:
//
//   - first == nil: pure EXISTENCE check that returns true at the first hit
//     (the shape of the former windowContainsDangerousMatch prefilter);
//   - first != nil (len == len(dangerousPatterns), every entry initialized
//     to -1): scans the whole window recording, for each pattern, the index
//     of its FIRST case-insensitive occurrence, and reports whether any
//     pattern occurred at all.
//
// Recording the first occurrence per pattern is equivalent to calling
// fastIndexIgnoreCase once per pattern: the group bucket (folded first byte),
// the inline second-byte check, and IsMatchPatternIgnoreCase together accept
// exactly the positions a case-insensitive substring search would report,
// and ascending iteration keeps the smallest one. The ordered reporting loop
// in scanWindowForPatterns then fires from those positions — same pattern
// order, same word-context checks — while scanning the window once instead of
// once per pattern (P-003; profiling attributed ~41% of cold-validation CPU
// to those rescans). GEN-001 P0-3: the reporting loop now context-checks
// every occurrence from the recorded first one (indexInDangerousContext), so
// the error differs from the pre-P-003 shape in exactly one case — a benign
// word-internal first occurrence no longer shields a later standalone one.
//
// P-001: common letters ('e', 'o', 's', ...) head several patterns each, so
// most candidates die inside IsMatchPatternIgnoreCase on the second byte.
// The inline second-byte compare rejects them without the call and slice;
// candidates surviving both bytes fall through to the exact comparison, so
// the accepted set is exact.
//
// Custom and globally-registered patterns are NOT covered here; they keep
// their own per-window scan.
func scanWindowPatterns(window string, first []int32) bool {
	found := false
	for i := 0; i < len(window); i++ {
		group := dangerousPatternGroups[internal.FoldLowerASCII(window[i])]
		for j := range group {
			pp := &group[j]
			end := i + len(pp.pattern)
			if end > len(window) {
				continue
			}
			if internal.FoldLowerASCII(window[i+1]) != pp.secondByte {
				continue
			}
			if internal.IsMatchPatternIgnoreCase(window[i:end], pp.pattern) {
				if first == nil {
					return true
				}
				if first[pp.patternIndex] < 0 {
					first[pp.patternIndex] = int32(i)
					found = true
				}
			}
		}
	}
	return found
}

// =============================================================================
// Global Pattern Registry
// =============================================================================

// globalPatternRegistry provides thread-safe registration of dangerous patterns.
// Patterns registered here are used in addition to the default patterns.
var globalPatternRegistry = &patternRegistry{
	patterns: make(map[string]DangerousPattern),
}

// globalPatternGeneration bumps on every registry mutation. Validation-cache
// entries snapshot it (validationCacheEntry.generation) so a cached "clean"
// verdict cannot outlive the pattern set it was validated against — the live
// scan promise of RegisterDangerousPattern holds for already-cached documents
// too (AD-002 M3).
var globalPatternGeneration atomic.Uint64

// patternRegistry manages dangerous patterns with thread-safe operations.
type patternRegistry struct {
	mu       sync.RWMutex
	patterns map[string]DangerousPattern
}

// add registers a new dangerous pattern.
func (r *patternRegistry) add(pattern DangerousPattern) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.patterns[pattern.Pattern] = pattern
	// P-002 RACE FIX: invalidate cachedMaxPatternLen while holding the write
	// lock. recomputeMaxPatternLen reads the registry and publishes its result
	// under RLock, so the lock pair prevents recompute from overwriting a newer
	// invalidation with a stale length (last-writer-wins race that briefly left
	// the rolling-window overlap too small for globally-registered patterns).
	atomic.StoreInt64(&cachedMaxPatternLen, 0)
	globalPatternGeneration.Add(1) // AD-002 M3: stale validation-cache entries
}

// remove unregisters a pattern by its pattern string.
func (r *patternRegistry) remove(pattern string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.patterns, pattern)
	atomic.StoreInt64(&cachedMaxPatternLen, 0) // invalidate under the write lock (see add)
	globalPatternGeneration.Add(1)             // AD-002 M3
}

// list returns all registered patterns.
func (r *patternRegistry) list() []DangerousPattern {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make([]DangerousPattern, 0, len(r.patterns))
	for _, p := range r.patterns {
		result = append(result, p)
	}
	return result
}

// ListByLevel was removed in the D-002 cleanup: it had no callers in
// production or tests.

// size returns the number of registered patterns. Used by the security-scan
// shortcut gates: a non-empty registry must disable them, or custom/global
// patterns composed of non-indicator bytes are silently never scanned.
func (r *patternRegistry) size() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.patterns)
}

// clear removes all registered patterns.
func (r *patternRegistry) clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.patterns = make(map[string]DangerousPattern)
	atomic.StoreInt64(&cachedMaxPatternLen, 0) // invalidate under the write lock (see add)
	globalPatternGeneration.Add(1)             // AD-002 M3
}

// RegisterDangerousPattern adds a pattern to the global registry.
// Patterns registered here are checked in addition to default patterns, and
// the registration takes effect for documents already held in any processor's
// validation cache — their entries are re-scanned on next use (AD-002 M3).
//
// Example:
//
//	json.RegisterDangerousPattern(json.DangerousPattern{
//	    Pattern: "malicious_keyword",
//	    Name:    "Custom dangerous pattern",
//	    Level:   json.PatternLevelCritical,
//	})
//
// LIMITATION (D-002): patterns at least securityScanWindowSize (32KB) long
// are scanned with a byte-stride window sweep; keep patterns well below that
// length — dangerous-pattern signatures are short substrings by nature.
func RegisterDangerousPattern(pattern DangerousPattern) {
	globalPatternRegistry.add(pattern)
}

// UnregisterDangerousPattern removes a pattern from the global registry.
func UnregisterDangerousPattern(pattern string) {
	globalPatternRegistry.remove(pattern)
}

// ListDangerousPatterns returns all registered custom patterns.
func ListDangerousPatterns() []DangerousPattern {
	return globalPatternRegistry.list()
}

// clearDangerousPatterns, getDefaultPatterns, and getCriticalPatterns were
// moved to security_test.go in the D-002 cleanup: they had no production
// callers and exist only as test conveniences.

// indicatorChars is a pre-computed lookup table for indicator characters.
// PERFORMANCE: O(1) lookup per character during security scanning.
//
// INVARIANT (GEN-001; restated AD-002 m1): pattern matching is
// case-insensitive (fastIndexIgnoreCase), so the scan-skip shortcut in
// validateJSONSecurityOptimized may only skip an input whose byte set could
// not contain any built-in pattern in ANY casing. What this table actually
// guarantees — and what TestIndicatorCaseInvariant (hardening_test.go) pins
// over dangerousPatterns/criticalPatterns — is the weaker, SUFFICIENT
// property: every built-in pattern contains at least one byte whose either
// casing is an indicator char. (The table deliberately does NOT cover the
// full pattern alphabet: e.g. the t of __proto__, the u of constructor[, and
// the g of __defineGetter__ are not indicator bytes — harmless, because each
// of those patterns still contains one like '_'/'c'/'d'/'r'.) Rewriting this
// comment to claim full-alphabet coverage — as a previous version did —
// invites "fixing" the table or trusting the wrong rule. Custom patterns are
// covered separately: any configured pattern (per-call or global) disables
// the shortcut entirely.
var indicatorChars = [256]bool{
	'<': true, '(': true, ':': true, '.': true, '_': true,
	'A': true, 'B': true, 'C': true, 'D': true, 'E': true, 'F': true,
	'I': true, 'J': true, 'N': true, 'O': true, 'P': true, 'R': true,
	'S': true, 'V': true, 'W': true,
	'a': true, 'b': true, 'c': true, 'd': true, 'e': true, 'f': true,
	'i': true, 'j': true, 'n': true, 'o': true, 'p': true, 'r': true,
	's': true, 'v': true, 'w': true,
}

// maxDangerousPatternLen returns the length of the longest dangerous pattern.
// PERFORMANCE: Cached with atomic for lock-free reads; invalidated on pattern registration.
func maxDangerousPatternLen() int {
	cached := atomic.LoadInt64(&cachedMaxPatternLen)
	if cached > 0 {
		return int(cached)
	}
	return recomputeMaxPatternLen()
}

// cachedMaxPatternLen caches the result of maxDangerousPatternLen
var cachedMaxPatternLen int64

// recomputeMaxPatternLen recalculates and caches the max pattern length.
//
// P-002 RACE FIX: the registry read and the result Store happen under the same
// RLock, and Add/Remove/Clear invalidate under the write lock. RLock excludes
// the write lock, so a concurrent registration cannot interleave between this
// read and this Store — the previous unlocked form let recompute overwrite a
// newer invalidation with a stale (smaller) length, shrinking the rolling-window
// overlap until the next registration event.
func recomputeMaxPatternLen() int {
	maxLen := 0
	for _, dp := range dangerousPatterns {
		if len(dp.pattern) > maxLen {
			maxLen = len(dp.pattern)
		}
	}
	globalPatternRegistry.mu.RLock()
	for _, p := range globalPatternRegistry.patterns {
		if len(p.Pattern) > maxLen {
			maxLen = len(p.Pattern)
		}
	}
	atomic.StoreInt64(&cachedMaxPatternLen, int64(maxLen))
	globalPatternRegistry.mu.RUnlock()
	return maxLen
}

// sensitivePatterns contains patterns for detecting sensitive data in cache values
// PERFORMANCE: Defined at package level to avoid allocation on each containsSensitivePatterns() call
var sensitivePatterns = []string{
	// Authentication and authorization
	"password", "passwd", "pwd",
	"token", "bearer", "jwt", "access_token", "refresh_token", "auth_token",
	"secret", "secret_key", "client_secret",
	"apikey", "api_key", "api-key", "x-api-key",
	"auth", "authorization", "authenticate",
	"credential", "credentials",
	"private",

	// Personal Identifiable Information (PII)
	"ssn", "social_security", "social_security_number",
	"credit_card", "creditcard", "card_number", "cvv", "cvc",
	"passport", "passport_number",
	"driver_license", "license_number",

	// Financial sensitive data
	"account_number", "bank_account", "routing_number",
	"pin", "pin_number",

	// Cryptographic keys
	"private_key", "public_key", "encryption_key", "signing_key",
	"certificate", "private_certificate",

	// Session and cookies
	"session", "session_id", "session_key",
	"cookie", "csrf", "xsrf",

	// Database and infrastructure
	"database_url", "db_password", "db_user", "db_pass",
	"connection_string", "connectionstring",

	// Cloud provider keys
	"aws_access_key", "aws_secret", "aws_key",
	"azure_key", "gcp_key", "gcp_credentials",
}

// minSensitivePatternLen is the length of the shortest sensitivePattern,
// computed at init so containsSensitivePatterns can skip strings too short to
// contain any pattern without duplicating the list's minimum here.
var minSensitivePatternLen int

// sensitivePrefiltered pairs a sensitive pattern with its second byte for the
// first-byte-bucketed single-pass scan in containsSensitivePatterns (P-003).
type sensitivePrefiltered struct {
	pattern    string
	secondByte byte // pattern[1]; patterns are lowercase ASCII
}

// sensitivePatternGroups buckets sensitivePatterns by first byte, the same
// prefilter shape as dangerousPatternGroups. Patterns are all lowercase ASCII
// (an uppercase pattern could never match the lowercased input under the
// previous per-pattern Contains loop either), and containsSensitivePatterns
// lowercases its input before scanning, so bucket lookups need no case
// folding. Computed once at init: sensitivePatterns is never mutated.
var sensitivePatternGroups [256][]sensitivePrefiltered

// =============================================================================
// Security Validator Components
// These types separate concerns for better maintainability and testability
// =============================================================================

// securityValidator provides comprehensive security validation for JSON processing.
type securityValidator struct {
	maxJSONSize     int64
	maxPathLength   int
	maxNestingDepth int
	// maxObjectKeys / maxArrayElements cap the number of direct children of any
	// single object or array. <=0 means unlimited. Enforced by
	// validateContainerCounts to stop flat-but-wide structures (e.g. an object
	// with millions of keys at depth 1) that bypass the nesting-depth and
	// total-bracket checks. SECURITY: protects against memory-exhaustion DoS.
	maxObjectKeys          int
	maxArrayElements       int
	fullSecurityScan       bool
	disableDefaultPatterns bool
	// additionalPatterns are config-supplied dangerous patterns (converted from
	// Config.AdditionalDangerousPatterns). They are scanned in addition to the
	// built-in defaults and remain in effect even when disableDefaultPatterns
	// is set, since they are explicitly opted in by the caller. Globally
	// registered patterns (globalPatternRegistry) are scanned live as well.
	additionalPatterns []dangerousPattern
	// maxCustomPatternLen is the length of the longest additional pattern.
	// The rolling-window overlap must cover it: a custom pattern longer than
	// the built-in overlap could otherwise straddle a scan-window boundary,
	// be contained in no window, and evade detection entirely (regression
	// test: TestD002Round6_CustomPatternStraddlesWindowBoundary).
	maxCustomPatternLen int
	// detectDuplicateKeys enables duplicate-object-key detection in
	// validateContainerCounts (Config.DetectDuplicateKeys, GEN-001). Opt-in:
	// the default preserves encoding/json last-wins semantics. Rejection
	// surfaces as ErrDuplicateKey.
	detectDuplicateKeys bool
	// cache holds the validation-result cache (security_cache.go), composed
	// rather than embedded (AD-002 M10). Nil means "never created": the cache
	// object itself and its map are both allocated lazily on the first
	// successfully validated input (P-001 — see cacheForStore). Transient
	// one-shot validators opt out via disableValidationCache (AD-002 P1 —
	// without it the lazy CAS still allocated a cache + entry per call,
	// contradicting the zero-allocation contract and pinning large inputs
	// until GC). Close() swaps in the disabled sentinel, so caching can never
	// be resurrected after Close, and disables any created cache.
	cache atomic.Pointer[validationCache]
}

// disableValidationCache permanently disables result caching on this
// validator (AD-002 P1). Transient per-call validators must call it right
// after construction: their single-use lifetime makes caching pure waste,
// and without the opt-out the first successful validation still allocated
// the lazy cache + entry (and pinned the input string until GC).
func (sv *securityValidator) disableValidationCache() {
	sv.cache.Store(disabledValidationCache)
}

// disabledValidationCache is the Close() sentinel: a cache whose disabled flag
// is already set. Swapping it in (rather than leaving nil) guarantees a
// concurrent cacheForStore cannot create a fresh, caching-capable instance
// after Close — the property the former cacheDisabled flag provided under the
// write lock.
var disabledValidationCache = &validationCache{disabled: true}

// cacheForStore returns the validation cache, creating it on first use
// (P-001 lazy allocation; CAS so concurrent first-stores agree on one
// instance). The returned cache may be the disabled sentinel — store() no-ops
// on it — so callers need no separate closed check.
func (sv *securityValidator) cacheForStore() *validationCache {
	for {
		if cur := sv.cache.Load(); cur != nil {
			return cur
		}
		c := &validationCache{}
		if sv.cache.CompareAndSwap(nil, c) {
			return c
		}
	}
}

// newSecurityValidator creates a new security validator with the given limits.
// additionalPatterns are config-supplied patterns scanned in addition to the
// built-in defaults (see Config.AdditionalDangerousPatterns). detectDuplicateKeys
// enables duplicate-object-key rejection (see Config.DetectDuplicateKeys).
func newSecurityValidator(maxJSONSize int64, maxPathLength, maxNestingDepth int, fullSecurityScan, disableDefaultPatterns, detectDuplicateKeys bool, additionalPatterns []dangerousPattern, maxObjectKeys, maxArrayElements int) *securityValidator {
	sv := &securityValidator{
		maxJSONSize:            maxJSONSize,
		maxPathLength:          maxPathLength,
		maxNestingDepth:        maxNestingDepth,
		maxObjectKeys:          maxObjectKeys,
		maxArrayElements:       maxArrayElements,
		fullSecurityScan:       fullSecurityScan,
		disableDefaultPatterns: disableDefaultPatterns,
		detectDuplicateKeys:    detectDuplicateKeys,
		additionalPatterns:     additionalPatterns,
	}
	for _, dp := range additionalPatterns {
		if len(dp.pattern) > sv.maxCustomPatternLen {
			sv.maxCustomPatternLen = len(dp.pattern)
		}
	}
	return sv
}

// toInternalPatterns converts public DangerousPattern values to the internal
// dangerousPattern representation used by the security validator. Returns nil
// for empty input so the validator stores no slice in the common case.
func toInternalPatterns(patterns []DangerousPattern) []dangerousPattern {
	if len(patterns) == 0 {
		return nil
	}
	result := make([]dangerousPattern, len(patterns))
	for i, p := range patterns {
		result[i] = dangerousPattern{pattern: p.Pattern, name: p.Name}
	}
	return result
}

// Close releases resources held by the security validator.
// This should be called when the validator is no longer needed to prevent memory leaks.
func (sv *securityValidator) Close() {
	// Permanently disable caching and release the cache's memory, then swap in
	// the disabled sentinel so a concurrent cacheForStore cannot resurrect
	// caching after Close (the property the former cacheDisabled flag provided).
	for {
		cur := sv.cache.Load()
		if cur == disabledValidationCache {
			return
		}
		if cur != nil {
			cur.disable()
		}
		if sv.cache.CompareAndSwap(cur, disabledValidationCache) {
			return
		}
	}
}

// validateJSONInputEssential performs only essential safety checks that must
// always be enforced, even when SkipValidation is true.
// SECURITY: Size limits and nesting depth protect the process itself from DoS.
func (sv *securityValidator) validateJSONInputEssential(jsonStr string) error {
	return validateEssentialLimits(jsonStr, sv.maxJSONSize, sv.maxNestingDepth,
		sv.maxObjectKeys, sv.maxArrayElements, sv.detectDuplicateKeys)
}

// validateEssentialLimits is the validator-free form of the essential
// DoS-floor checks (size, nesting depth, per-container caps, opt-in duplicate
// keys) for callers that hold effective limits but no securityValidator
// instance — the merge entry points previously bypassed this floor entirely.
// maxJSONSize <= 0 disables the size check.
func validateEssentialLimits(jsonStr string, maxJSONSize int64, maxNestingDepth, maxObjectKeys, maxArrayElements int, detectDuplicateKeys bool) error {
	// Always enforce size limit — prevents memory exhaustion
	if maxJSONSize > 0 && int64(len(jsonStr)) > maxJSONSize {
		return newSizeLimitError("validate_json_input", int64(len(jsonStr)), maxJSONSize)
	}

	if len(jsonStr) == 0 {
		return newOperationError("validate_json_input", "JSON string cannot be empty", ErrInvalidJSON)
	}

	// Always enforce nesting depth and per-container size in one pass — depth
	// prevents stack overflow during parsing, container caps prevent
	// memory-exhaustion DoS from flat-but-wide structures (e.g. an object with
	// millions of keys at depth 1) that bypass the depth/total-bracket checks.
	return scanStructureLimits(jsonStr, maxNestingDepth, maxObjectKeys, maxArrayElements, detectDuplicateKeys)
}

// validateJSONInput performs comprehensive JSON input validation with enhanced security.
// PERFORMANCE: Uses caching to avoid repeated validation of the same JSON string.
func (sv *securityValidator) validateJSONInput(jsonStr string) error {
	return sv.validateJSONInputWithKey(jsonStr, validationCacheKeyFor(jsonStr))
}

// validateJSONInputPrehashed is validateJSONInput for callers that already
// computed the document's identity hash (P-001): Get needs the identical hash
// for its result-cache keys, so sharing it here saves one full scan of the
// input per operation. h1 MUST equal internal.HashStringIdentity(jsonStr).
func (sv *securityValidator) validateJSONInputPrehashed(jsonStr string, h1 uint64) error {
	return sv.validateJSONInputWithKey(jsonStr, validationKey{length: len(jsonStr), h1: h1})
}

// validateJSONInputWithKey is the validateJSONInput body with a caller-supplied
// cache key (either freshly computed or shared from Get's prehash).
func (sv *securityValidator) validateJSONInputWithKey(jsonStr string, cacheKey validationKey) error {
	if int64(len(jsonStr)) > sv.maxJSONSize {
		return newSizeLimitError("validate_json_input", int64(len(jsonStr)), sv.maxJSONSize)
	}

	if len(jsonStr) == 0 {
		return newOperationError("validate_json_input", "JSON string cannot be empty", ErrInvalidJSON)
	}

	// PERFORMANCE: Check cache for previously validated JSON strings
	// This is especially effective for repeated Get operations on the same JSON
	// Skip all expensive validations for cached strings
	if sv.cache.Load().lookup(jsonStr, cacheKey) {
		return nil
	}

	// First time validation - do all checks
	if !utf8.ValidString(jsonStr) {
		return newOperationError("validate_json_input", "JSON contains invalid UTF-8 sequences", ErrInvalidJSON)
	}

	// AD-002 P1 (S4): snapshot the pattern generation BEFORE scanning. The
	// former store-time snapshot let a pattern registered while the scan was
	// in flight be cached under the POST-registration generation — the entry
	// then claimed coverage it never performed, permanently exempting the
	// document from the new pattern until the next registration event. A
	// mismatch at store time (below) discards the cache result instead.
	genStart := globalPatternGeneration.Load()

	// Detect BOM (rejected, not stripped — the scan below runs on the
	// original jsonStr). R6: renamed from cleanJSON, which implied removal.
	trimmed := strings.TrimPrefix(jsonStr, validationBOMPrefix)
	if len(trimmed) != len(jsonStr) {
		return newOperationError("validate_json_input", "JSON contains BOM which is not allowed", ErrInvalidJSON)
	}

	// Do full security scan
	if err := sv.validateJSONSecurity(jsonStr); err != nil {
		return err
	}

	// Validate structure
	if err := sv.validateJSONStructure(jsonStr); err != nil {
		return err
	}

	// Validate nesting depth and per-container sizes (MaxObjectKeys /
	// MaxArrayElements) in one byte-level pass (P-003: the two scans shared
	// the same string/escape discipline, so walking the text once halves the
	// structural-scan cost; error selection is identical to the former
	// nesting-then-container sequence). Runs before caching so the result —
	// including these checks — is reused.
	if err := sv.validateStructureLimits(jsonStr); err != nil {
		return err
	}

	// Cache the successful validation - PERFORMANCE: Use pre-computed cache key.
	// AD-002 P1 (S4): a pattern registration that raced this scan invalidates
	// the snapshot — skip caching so the next lookup re-scans with the new set.
	if globalPatternGeneration.Load() != genStart {
		return nil
	}
	// R6 (C2): stamp the scan-time snapshot — see validationCache.store. A
	// registration racing this call then leaves entry.generation != current,
	// so the next lookup degrades to a miss and rescans with the new set.
	sv.cacheForStore().store(cacheKey, jsonStr, genStart)

	return nil
}

// validatePathInput performs comprehensive path validation with enhanced security.
// SECURITY: Combines security checks with syntax validation from internal package.
func (sv *securityValidator) validatePathInput(path string) error {
	// Early length check
	if len(path) > sv.maxPathLength {
		return newPathError(path, fmt.Sprintf("path length %d exceeds maximum %d", len(path), sv.maxPathLength), ErrInvalidPath)
	}

	// Empty path is valid (root access)
	if path == "" || path == "." {
		return nil
	}

	// Security validation (injection patterns, traversal, etc.)
	if err := sv.validatePathSecurity(path); err != nil {
		return err
	}

	// Delegate syntax validation to internal package for consistent behavior
	// This includes bracket matching, depth checks, and array index validation
	if err := internal.ValidatePath(path); err != nil {
		return newPathError(path, err.Error(), ErrInvalidPath)
	}

	return nil
}

// normalizeJSONEscapes returns s with JSON \uXXXX escape sequences (including
// surrogate pairs) decoded to their literal characters. Every other byte —
// including other backslash escapes like \n or \" and malformed/truncated \u
// sequences — is copied verbatim. The result feeds pattern scanning only and
// is never returned to callers or used as parsed data.
//
// SECURITY: dangerous-pattern matching runs on the raw JSON text, but JSON
// permits any character to be written as \uXXXX. Without normalization a
// payload like "<script>" or "__proto__" contains none of the
// literal pattern bytes and evades every check, even though the decoded value
// handed to the caller is dangerous. Notably the library's own encoder emits
// < for '<' by default (EscapeHTML), so without this its own output
// would evade its own scanner on re-validation. (D-002)
func normalizeJSONEscapes(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		// Bulk-copy the run before the next backslash (P-003): between escape
		// sites the document is copied in whole segments — one vectorized
		// IndexByte scan plus one WriteString memmove per segment — instead of
		// one WriteByte call per byte. Scan discipline is unchanged: the same
		// left-to-right greedy walk, so an escaped backslash before a uXXXX
		// run still behaves exactly as the per-byte loop did.
		next := strings.IndexByte(s[i:], '\\')
		if next < 0 {
			b.WriteString(s[i:])
			return b.String()
		}
		next += i
		b.WriteString(s[i:next])
		// At the backslash: decode a \uXXXX escape, else copy the byte and
		// step past it (the following byte is then re-examined on its own
		// merits, as in the original loop).
		if next+5 < len(s) && s[next+1] == 'u' {
			if r, width, ok := decodeJSONUnicodeEscape(s[next:]); ok {
				b.WriteRune(r)
				i = next + width
				continue
			}
		}
		// AD-002 M12: an escaped backslash (\\) is one literal backslash —
		// consume the pair together so a following "uXXXX" is NOT decoded:
		// the string value "<script>" is literal TEXT, not "<script>",
		// and decoding it made the scanner reject perfectly legal JSON. Odd
		// runs stay correct: "\\<" = literal '\' + real escape → decoded;
		// "\\u003c" = literal '\' + literal "u003c" → preserved verbatim.
		if next+1 < len(s) && s[next+1] == '\\' {
			b.WriteByte(s[next])
			b.WriteByte(s[next+1])
			i = next + 2
			continue
		}
		b.WriteByte(s[next])
		i = next + 1
	}
	return b.String()
}

// decodeJSONUnicodeEscape decodes one \uXXXX escape at the start of s,
// combining a high+low surrogate pair into a single rune. It returns the
// rune, the number of bytes consumed (6, or 12 for a surrogate pair), and
// whether the sequence was a well-formed JSON unicode escape.
func decodeJSONUnicodeEscape(s string) (rune, int, bool) {
	r1, ok := parseHex4(s[2:6])
	if !ok {
		return 0, 0, false
	}
	if r1 >= 0xD800 && r1 <= 0xDBFF && len(s) >= 12 && s[6] == '\\' && s[7] == 'u' {
		if r2, ok2 := parseHex4(s[8:12]); ok2 && r2 >= 0xDC00 && r2 <= 0xDFFF {
			r := 0x10000 + (r1-0xD800)<<10 + (r2 - 0xDC00)
			return rune(r), 12, true
		}
	}
	// Lone surrogate: decode to utf8.RuneError so it still occupies a rune in
	// the normalized view instead of being silently dropped or passed through.
	if r1 >= 0xD800 && r1 <= 0xDFFF {
		return utf8.RuneError, 6, true
	}
	return rune(r1), 6, true
}

// parseHex4 parses exactly 4 lowercase-or-uppercase hex digits into a rune.
func parseHex4(s string) (rune, bool) {
	var v rune
	for i := 0; i < 4; i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			v = v<<4 | rune(c-'0')
		case c >= 'a' && c <= 'f':
			v = v<<4 | rune(c-'a'+10)
		case c >= 'A' && c <= 'F':
			v = v<<4 | rune(c-'A'+10)
		default:
			return 0, false
		}
	}
	return v, true
}

func (sv *securityValidator) validateJSONSecurity(jsonStr string) error {
	// Fast path: check for null bytes first (most critical). This runs on the
	// RAW text, before escape normalization: a literal NUL byte is invalid
	// JSON and an injection marker, while an escaped \u0000 inside a string
	// literal is valid JSON that encoding/json accepts — and that this
	// library's own encoder emits — so it must not be conflated with a raw
	// NUL (D-002).
	if strings.IndexByte(jsonStr, 0) != -1 {
		return newSecurityError("validate_json_security", "null byte injection detected")
	}

	// SECURITY (D-002): normalize \uXXXX escapes BEFORE the pattern gates and
	// scans so escape-encoded payloads are inspected in their decoded form —
	// otherwise they bypass the pattern check entirely (see
	// normalizeJSONEscapes). The Contains gate keeps documents without \u
	// escapes on a zero-cost path.
	if strings.Contains(jsonStr, `\u`) {
		jsonStr = normalizeJSONEscapes(jsonStr)
	}

	// Fast path: for small JSON strings, use the original approach
	// For large JSON strings (>4KB), use the rolling-window path — which still
	// covers 100% of bytes (the historical "sampling" wording overstated the
	// gap; windows overlap, there is no sampling)
	if len(jsonStr) < securitySmallJSONThreshold {
		return sv.validateJSONSecurityFull(jsonStr)
	}

	// For large JSON, use optimized scanning with early termination
	// Most legitimate JSON data doesn't contain dangerous patterns
	// We check for common indicators first

	// Fast check: if the JSON contains no letters (only numbers/symbols), skip pattern check
	// This catches numeric arrays and simple data
	hasLetters := false
	for i := 0; i < len(jsonStr); i++ {
		c := jsonStr[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			hasLetters = true
			break
		}
	}
	// D-002 (gate fix): the shortcut previously ignored caller-registered
	// patterns entirely — a numeric-only custom pattern (card numbers, SSNs)
	// on a >4KB numeric payload was never scanned.
	if !hasLetters && len(sv.additionalPatterns) == 0 && globalPatternRegistry.size() == 0 {
		return nil
	}

	// Use efficient combined scanning for dangerous patterns
	// Check multiple patterns in a single pass where possible
	return sv.validateJSONSecurityOptimized(jsonStr)
}

// validateJSONSecurityFull performs full security validation for small JSON strings.
// Uses unified scanWindowForPatterns to ensure consistency with the optimized path.
// All dangerous patterns are checked from the single source of truth: dangerousPatterns + criticalPatterns.
// AD-002 P1 (S1): the critical-pattern gate runs here too (case-insensitive,
// no context exemption) so small/full-scan documents get the same strict
// critical verdict as the optimized path instead of the window scan's
// word-boundary exemption.
func (sv *securityValidator) validateJSONSecurityFull(jsonStr string) error {
	if err := sv.checkCriticalPatterns(jsonStr); err != nil {
		return err
	}
	return sv.scanWindowForPatterns(jsonStr, liveGlobalPatterns())
}

// validateJSONSecurityOptimized performs optimized security validation for large JSON strings
//
// SECURITY APPROACH:
// This function uses a multi-layered security approach:
//  1. Full scan of critical patterns (__proto__, constructor, prototype) - always performed
//  2. Indicator character check - skips expensive scanning if no dangerous characters exist
//  3. Suspicious character density check - forces full scan if high density detected
//  4. Rolling window scanning with complete coverage - NO GAPS between scan windows
//  5. Pattern fragment detection - a suspicious fragment triggers a FULL-document
//     rescan (every fragment occurrence costs one O(n) sweep, not a targeted one)
//
// SECURITY FIX: The previous sampling-based approach had gaps that could be exploited.
// This implementation uses a rolling window approach that guarantees 100% coverage
// by ensuring every byte is scanned, while still optimizing for performance by using
// a sliding window with overlap equal to the longest pattern length.
//
// SECURITY NOTE (GEN-001 P1, corrected): the DEFAULT (FullSecurityScan=false)
// already guarantees 100% coverage via the rolling window and is typically
// FASTER on clean input — the indicator checks can skip scanning entirely.
// FullSecurityScan=true selects the simpler single-pass scan of every byte:
// deterministic, but usually slower. For trusted internal data prefer
// SkipValidation (which still enforces size/depth limits), not this flag.
func (sv *securityValidator) validateJSONSecurityOptimized(jsonStr string) error {
	// If full security scan is enabled, use the simpler full scan approach
	if sv.fullSecurityScan {
		return sv.validateJSONSecurityFull(jsonStr)
	}

	// SECURITY: Always scan critical patterns in full regardless of JSON size
	// These patterns are too dangerous to miss due to sampling
	if err := sv.checkCriticalPatterns(jsonStr); err != nil {
		return err
	}

	// PERFORMANCE: Check for indicator characters using the pre-built map
	// If none of these exist, we can skip the expensive pattern matching.
	// Config-supplied custom patterns may use characters outside the built-in
	// indicator set, so bypass the shortcut when any are configured; globally
	// registered patterns are still subject to the shortcut but are scanned
	// live in scanWindowForPatterns once the rolling window runs.
	// D-002 (gate fix): include the GLOBAL registry in the shortcut
	// condition — a registered pattern built only from non-indicator bytes
	// (e.g. "mu-777") was skipped here, contradicting the comment below.
	if !sv.hasIndicatorChars(jsonStr) && len(sv.additionalPatterns) == 0 && globalPatternRegistry.size() == 0 {
		return nil
	}

	// SECURITY: Check for suspicious character density - if density is high, force full scan
	// This prevents attackers from hiding malicious code in dense payload sections
	if sv.hasSuspiciousCharacterDensity(jsonStr) {
		return sv.validateJSONSecurityFull(jsonStr)
	}

	// SECURITY FIX: Rolling window scan with guaranteed 100% coverage
	return sv.scanWithRollingWindow(jsonStr)
}

// checkCriticalPatterns scans for the most dangerous patterns that must never be missed.
// AD-002 P1 (S1, strict unification): critical patterns are matched
// CASE-INSENSITIVELY and accept NO word-boundary exemption — a raw occurrence
// anywhere in the document rejects. Previously this scan was case-sensitive
// raw Contains while the window path context-exempted the same patterns, so
// the verdict for "zz__PROTO__zz" depended on document size and spelling:
// small docs passed (context-exempt), large lowercase docs rejected (Contains
// hit), large uppercase docs passed (Contains missed). Both entry points now
// run this gate first (see validateJSONSecurityFull), making the strict
// verdict size-independent.
func (sv *securityValidator) checkCriticalPatterns(jsonStr string) error {
	for _, cp := range criticalPatterns {
		// IndexIgnoreCase (NOT IsMatchPatternIgnoreCase — that is an
		// equal-length comparator, not a substring search).
		if internal.IndexIgnoreCase(jsonStr, cp.pattern) >= 0 {
			return newSecurityError("validate_json_security", fmt.Sprintf("dangerous pattern: %s", cp.name))
		}
	}
	return nil
}

// hasIndicatorChars checks if the JSON contains any characters commonly found in dangerous patterns
// PERFORMANCE: Uses pre-built map for O(1) lookup per character
func (sv *securityValidator) hasIndicatorChars(jsonStr string) bool {
	for i := 0; i < len(jsonStr); i++ {
		if indicatorChars[jsonStr[i]] {
			return true
		}
	}
	return false
}

// scanWithRollingWindow performs a rolling window scan with overlap for guaranteed coverage
// SECURITY FIX: Ensures no pattern can straddle window boundaries and be missed
func (sv *securityValidator) scanWithRollingWindow(jsonStr string) error {
	jsonLen := len(jsonStr)

	// Add safety margin to the pre-computed max pattern length.
	// SECURITY: the overlap must also cover config-supplied custom patterns
	// (maxCustomPatternLen) — maxDangerousPatternLen only knows the built-in
	// and globally-registered patterns, so a longer custom pattern could
	// otherwise straddle a window boundary and never be fully contained in
	// any window.
	overlapSize := maxDangerousPatternLen() + 8
	if sv.maxCustomPatternLen+8 > overlapSize {
		overlapSize = sv.maxCustomPatternLen + 8
	}

	// Window size tuned for cache efficiency
	windowSize := securityScanWindowSize
	// D-002: a registered pattern at least as long as the default window can
	// never fit inside any window (the byte-stride fallback below guarantees
	// coverage only up to window length). Grow the window past the longest
	// pattern by a full default window so the stride
	// (windowSize-overlapSize) stays near the normal ~32KB instead of
	// degenerating to a byte-by-byte sweep.
	if overlapSize >= windowSize {
		windowSize = overlapSize + securityScanWindowSize
	}

	// For smaller JSON, just scan it all
	if jsonLen <= windowSize*2 {
		return sv.scanWindowForPatterns(jsonStr, liveGlobalPatterns())
	}

	// R6 (M6): snapshot the global registry ONCE per validation pass. The
	// former per-window live re-read (scanCustomPatterns) paid an RLock plus
	// two slice allocations on every window iteration of a large document,
	// and a registration landing mid-scan was only ever picked up by LATER
	// windows — best-effort pickup the store-time generation check already
	// accounts for (the pass is not cached; the next validation rescans with
	// the new set). A per-pass snapshot is contract-equivalent.
	globalPats := liveGlobalPatterns()

	// Rolling window scan with overlap - guarantees 100% coverage.
	// usedByteStride tracks whether the byte-advance fallback below ever
	// fired — the coverage argument for skipping the fragment second pass
	// relies on the normal stride math (SP-001r2 E1).
	usedByteStride := false
	for offset := 0; offset < jsonLen; {
		end := min(offset+windowSize, jsonLen)

		window := jsonStr[offset:end]
		if err := sv.scanWindowForPatterns(window, globalPats); err != nil {
			return err
		}

		// Move to next window, but overlap by the max pattern length
		nextOffset := offset + windowSize - overlapSize
		if nextOffset <= offset {
			// Overlap >= window size (a registered pattern of at least
			// securityScanWindowSize). The old fallback jumped straight to
			// `end`, leaving a zero-overlap seam a boundary-straddling
			// occurrence could fall through despite the "guarantees 100%
			// coverage" claim. Advance one byte instead: windows then overlap
			// by windowSize-1, covering every pattern up to
			// securityScanWindowSize. The O(n*window) cost only applies to
			// such pathological patterns (D-002).
			nextOffset = offset + 1
			usedByteStride = true
		}
		offset = nextOffset
	}

	// SP-001r2 gate on the second pass, SP-001r3 cost model. Coverage
	// invariant: with overlapSize = maxPatternLen+8, every pattern occurrence
	// is fully contained in at least one window (a window start s satisfies
	// s > p-windowSize+overlapSize for the largest s <= p, so s+windowSize
	// covers p+overlapSize >= p+patternLen), and window-boundary context
	// checks (idx==0 / end-of-window count as dangerous —
	// isDangerousContextIgnoreCase) are strictly MORE aggressive than the
	// full-string scan. The pass therefore can only re-find what the window
	// pass already found; it survives as a masking net for exotic stride math
	// and is armed exactly there: byte-stride fallback active, or a pattern
	// at least as long as the default window (the window-growth path).
	// Measured share of large-doc validation CPU before the gate: ~78%
	// (bench/sp001r2/cpu-L.prof). SP-001r3 changed only the trigger probe:
	// per-fragment needle rescans over a benign-word table (which matched
	// realistic documents almost always) became the single fused enforced-
	// pattern existence scan — see hasEnforcedPatternOccurrence.
	if usedByteStride || overlapSize >= securityScanWindowSize {
		if sv.hasEnforcedPatternOccurrence(jsonStr) {
			return sv.scanWindowForPatterns(jsonStr, globalPats)
		}
	}

	return nil
}

// patternHitBufPool recycles the per-window first-hit buffers of the rolling
// scan (AD-002 m2): allocating make([]int32, len(dangerousPatterns)) for every
// window put thousands of allocations on a single large-document validation.
// The built-in pattern table is fixed at init, so pooled lengths always match;
// a mismatched entry (impossible today) falls back to a one-off allocation
// and is not re-pooled.
var patternHitBufPool = sync.Pool{
	New: func() any {
		s := make([]int32, len(dangerousPatterns))
		return &s
	},
}

// liveGlobalPatterns snapshots the globally-registered dangerous patterns in
// internal form. Read live so RegisterDangerousPattern takes effect for
// existing processors; callers that scan many windows snapshot ONCE per
// validation pass (R6 M6 — see scanWithRollingWindow).
func liveGlobalPatterns() []dangerousPattern {
	globals := globalPatternRegistry.list()
	if len(globals) == 0 {
		return nil
	}
	return toInternalPatterns(globals)
}

// scanWindowForPatterns scans a single window for dangerous patterns.
// When disableDefaultPatterns is true, only critical patterns are scanned
// (the non-critical HTML/event-handler patterns are skipped).
// Critical patterns (__proto__, constructor, prototype) are always enforced.
// globalPats is the caller's snapshot of globally-registered patterns (see
// liveGlobalPatterns).
func (sv *securityValidator) scanWindowForPatterns(window string, globalPats []dangerousPattern) error {
	if sv.disableDefaultPatterns {
		// Only scan critical patterns when defaults are disabled.
		// GEN-001 P0-3: all occurrences context-checked (see the reporting
		// loop below) — a benign first hit must not shield a later one.
		for _, cp := range criticalPatterns {
			if idx := fastIndexIgnoreCase(window, cp.pattern); idx != -1 {
				if sv.indexInDangerousContext(window, cp.pattern, idx) >= 0 {
					return newSecurityError("validate_json_security", fmt.Sprintf("dangerous pattern: %s", cp.name))
				}
			}
		}
		return sv.scanCustomPatterns(window, globalPats)
	}

	// Single-pass scan (P-003): record each pattern's FIRST case-insensitive
	// occurrence in one pass over the window (scanWindowPatterns), then run
	// the ordered reporting loop over the recorded positions — same pattern
	// order, same context checks — but the window is scanned once instead of
	// once per pattern (~29 rescans whenever the old prefilter hit).
	//
	// GEN-001 P0-3: the context check now covers EVERY occurrence of the
	// pattern, not only the recorded first one. Previously a benign
	// word-internal first occurrence (the "onerror" inside "myonerrorx")
	// shielded a later standalone occurrence in the same window — a trivially
	// exploitable detection bypass pinned by an old test. indexInDangerousContext
	// starts at the recorded first position and walks the remaining
	// occurrences; the extra pass is paid only for patterns whose first hit
	// was context-declined, so clean windows keep the single-pass fast path.
	bufPP := patternHitBufPool.Get().(*[]int32)
	first := *bufPP
	pooled := len(first) == len(dangerousPatterns)
	if !pooled {
		first = make([]int32, len(dangerousPatterns))
	}
	defer func() {
		if pooled {
			patternHitBufPool.Put(bufPP)
		}
	}()
	for i := range first {
		first[i] = -1
	}
	scanWindowPatterns(window, first)
	for i, dp := range dangerousPatterns {
		idx := int(first[i])
		if idx < 0 {
			continue
		}
		if sv.indexInDangerousContext(window, dp.pattern, idx) >= 0 {
			return newSecurityError("validate_json_security", fmt.Sprintf("dangerous pattern: %s", dp.name))
		}
	}
	return sv.scanCustomPatterns(window, globalPats)
}

// scanCustomPatterns scans a window for config-supplied and globally-registered
// dangerous patterns. These are enforced in addition to the built-in defaults
// and remain in effect even when disableDefaultPatterns is set, because they
// are explicitly opted in by the caller. Globally registered patterns are read
// live so RegisterDangerousPattern takes effect for existing processors.
func (sv *securityValidator) scanCustomPatterns(window string, globalPats []dangerousPattern) error {
	if err := sv.scanPatternSlice(window, sv.additionalPatterns); err != nil {
		return err
	}
	// Global patterns arrive as the caller's snapshot (liveGlobalPatterns);
	// nil means the registry was empty at snapshot time.
	return sv.scanPatternSlice(window, globalPats)
}

// scanPatternSlice scans a window for the given patterns using the same
// case-insensitive context check as the built-in pattern scan.
// GEN-001 P0-3: all occurrences context-checked — a benign word-internal
// first hit must not shield a later standalone one.
func (sv *securityValidator) scanPatternSlice(window string, patterns []dangerousPattern) error {
	for _, dp := range patterns {
		if idx := fastIndexIgnoreCase(window, dp.pattern); idx != -1 {
			if sv.indexInDangerousContext(window, dp.pattern, idx) >= 0 {
				return newSecurityError("validate_json_security", fmt.Sprintf("dangerous pattern: %s", dp.name))
			}
		}
	}
	return nil
}

// hasSuspiciousCharacterDensity checks if the JSON has abnormally high density of
// characters commonly used in attack payloads
// SECURITY FIX: Now samples from multiple regions of the JSON to detect attacks
// hidden in the middle or end of the payload, not just the beginning
func (sv *securityValidator) hasSuspiciousCharacterDensity(jsonStr string) bool {
	jsonLen := len(jsonStr)
	if jsonLen == 0 {
		return false
	}

	// SECURITY FIX: Sample from multiple regions: beginning, middle, and end
	// This prevents attackers from hiding malicious code in any single region
	sampleSize := securitySampleSize

	countSuspicious := func(start, end int) (count int, density float64) {
		if start < 0 {
			start = 0
		}
		if end > jsonLen {
			end = jsonLen
		}
		if start >= end {
			return 0, 0
		}

		for i := start; i < end; i++ {
			c := jsonStr[i]
			// Characters commonly found in XSS/injection payloads
			if c == '<' || c == '>' || c == '(' || c == ')' || c == ';' || c == '=' || c == '&' {
				count++
			}
		}
		return count, float64(count) / float64(end-start)
	}

	// Check beginning
	_, density1 := countSuspicious(0, sampleSize)
	if density1 > securityLocalDensityThreshold {
		return true
	}

	// Check middle region
	if jsonLen > sampleSize*2 {
		midStart := (jsonLen - sampleSize) / 2
		_, density2 := countSuspicious(midStart, midStart+sampleSize)
		if density2 > securityLocalDensityThreshold {
			return true
		}
	}

	// Check end
	if jsonLen > sampleSize {
		_, density3 := countSuspicious(jsonLen-sampleSize, jsonLen)
		if density3 > securityLocalDensityThreshold {
			return true
		}
	}

	// SECURITY FIX: Also check for distributed suspicious characters across entire string
	// This catches attacks that spread malicious content thinly across the payload
	totalSuspicious, _ := countSuspicious(0, jsonLen)
	overallDensity := float64(totalSuspicious) / float64(jsonLen)

	// Use a lower threshold for overall density since attacks might be spread out
	return overallDensity > securityOverallDensityThreshold
}

// hasEnforcedPatternOccurrence reports whether any enforced dangerous pattern
// occurs anywhere in jsonStr (case-insensitive).
//
// SP-001r3: this check was formerly a ~44-entry fragment table ("script",
// "eval", "proto", "document", "token", ...) scanned one needle at a time,
// used to decide whether the armed second pass was worth running. The bare
// words matched benign English on virtually every realistic document
// ("description", "protocol", "evaluate", "monkey", "token"), arming the
// second full-document scan for no detection benefit: the second pass runs
// exactly the enforced pattern set with the same context checks, so it can
// only re-find (or boundary-accept) what a pattern occurrence implies. The
// fragment list is therefore collapsed to the enforced set itself, and the
// per-needle rescan to scanWindowPatterns' existence mode — one fused,
// first-byte-prefiltered pass (SP-001r2/P-003 scanner), which on clean
// documents costs less than the old single fragment probe that hit.
//
// Recall certification: TestFragmentGateKeepsRecall (2796 pattern×offset
// placements) re-certified post-change; TestFragmentGateArmedRecall covers
// realistic trigger documents that must still be rejected.
func (sv *securityValidator) hasEnforcedPatternOccurrence(jsonStr string) bool {
	return scanWindowPatterns(jsonStr, nil)
}

// fastIndexIgnoreCase is an optimized case-insensitive search
// Delegates to shared implementation in internal package
func fastIndexIgnoreCase(s, pattern string) int {
	return internal.IndexIgnoreCase(s, pattern)
}

// isDangerousContextIgnoreCase checks if a pattern match is in a dangerous context (case-insensitive)
// SECURITY FIX: Improved to handle patterns that start/end with special characters
func (sv *securityValidator) isDangerousContextIgnoreCase(s string, idx, patternLen int) bool {
	// Get the pattern being checked from the window
	if idx+patternLen > len(s) {
		return false
	}

	// SECURITY FIX: Check if the pattern starts with a special delimiter character
	// Patterns like <script, <iframe, etc. start with '<' which is already a delimiter
	// In this case, we don't need to check the character before
	firstChar := s[idx]
	startsWithDelimiter := firstChar == '<' || firstChar == '{' || firstChar == '[' || firstChar == '('

	// SECURITY FIX: Check if the pattern ends with a special delimiter character
	// Patterns like eval(, function(, etc. end with '(' which is already a delimiter
	// In this case, we don't need to check the character after
	lastChar := s[idx+patternLen-1]
	endsWithDelimiter := lastChar == '(' || lastChar == '[' || lastChar == '{' || lastChar == ':' || lastChar == '.'

	// Check before context
	before := startsWithDelimiter || idx == 0 || !internal.IsWordChar(s[idx-1])

	// Check after context
	after := endsWithDelimiter || idx+patternLen >= len(s) || !internal.IsWordChar(s[idx+patternLen])

	return before && after
}

// indexInDangerousContext returns the index of the first occurrence of
// pattern in s at or after `from` that sits in a dangerous context, or -1.
//
// GEN-001 P0-3: the pattern gates used to context-check only each pattern's
// FIRST occurrence, so a benign word-internal first occurrence (the "onerror"
// inside "myonerrorx") shielded every later standalone occurrence in the same
// window — a trivially exploitable detection bypass. This helper walks the
// occurrences from `from` until one is context-dangerous (or none is). It is
// only reached for patterns that already occurred, so the extra pass costs
// one window sweep per benignly-occurring pattern, not per pattern.
func (sv *securityValidator) indexInDangerousContext(s, pattern string, from int) int {
	n := len(pattern)
	for i := from; i+n <= len(s); i++ {
		if internal.IsMatchPatternIgnoreCase(s[i:i+n], pattern) &&
			sv.isDangerousContextIgnoreCase(s, i, n) {
			return i
		}
	}
	return -1
}

// validatePathSecurity validates JSON paths for security issues.
// NOTE: For file path validation, see file.go:containsPathTraversal which provides
// more comprehensive checks including recursive URL decoding and Unicode lookalikes.
// This function focuses on JSON path-specific security concerns.
func (sv *securityValidator) validatePathSecurity(path string) error {
	// Normalize the path using Unicode NFC to detect homograph attacks
	// This ensures that visually similar characters are normalized
	// PERFORMANCE: Skip NFC normalization for pure ASCII paths (common case)
	normalizedPath := path
	if !isAllASCII(path) {
		normalizedPath = norm.NFC.String(path)
	}

	if strings.IndexByte(normalizedPath, 0) != -1 {
		return newPathError(path, "null byte injection detected", ErrSecurityViolation)
	}

	// Check for zero-width characters that could be used to bypass pattern matching
	if containsZeroWidthChars(normalizedPath) {
		return newPathError(path, "zero-width characters detected", ErrSecurityViolation)
	}

	// Check path traversal patterns on normalized path
	if strings.Contains(normalizedPath, "..") {
		return newPathError(path, "path traversal detected", ErrSecurityViolation)
	}

	// Check URL encoding bypass (including double encoding) - case-insensitive
	// PERFORMANCE: Use strings.Contains with case folding for short percent-encoded patterns
	// instead of the generic containsAnyIgnoreCase loop
	if containsPercentEncodingBypass(normalizedPath) {
		return newPathError(path, "path traversal via URL encoding detected", ErrSecurityViolation)
	}

	// Check UTF-8 overlong encoding - case-insensitive
	if containsOverlongEncoding(normalizedPath) {
		return newPathError(path, "path traversal via UTF-8 overlong encoding detected", ErrSecurityViolation)
	}

	// Check excessive special characters
	if strings.Contains(normalizedPath, ":::") || strings.Contains(normalizedPath, "[[[") || strings.Contains(normalizedPath, "}}}") {
		return newPathError(path, "excessive special characters", ErrSecurityViolation)
	}

	return nil
}

// isAllASCII checks if a string contains only ASCII characters (< 0x80)
// PERFORMANCE: Used to skip expensive Unicode normalization for common ASCII-only paths
func isAllASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// containsPercentEncodingBypass checks for URL-encoded path traversal patterns
// PERFORMANCE: Uses direct string search with case folding instead of generic
// containsAnyIgnoreCase loop, avoiding function call overhead per pattern.
func containsPercentEncodingBypass(s string) bool {
	// Percent-encoded patterns: %2e, %2f, %5c, %00, %252e, %252f
	// Check for '%' presence first as a fast rejection
	idx := strings.IndexByte(s, '%')
	if idx == -1 {
		return false
	}
	// AD-002 P3: %25 re-encodes '%', so ANY multi-layer encoding goes through
	// it. Decode one round and re-scan: this catches the per-character chains
	// the compact-form check below misses (%25%32%65 decodes to "%2e" →
	// '.'), not just %252e/%252f. Decoding strictly shortens the string, so
	// the recursion terminates; deeper stacks stay covered by the file-path
	// walker's own layered decode (containsPathTraversal). Cost: zero when
	// no %25 is present.
	if strings.Contains(s, "%25") {
		if containsPercentEncodingBypass(decodeOnePercentRound(s)) {
			return true
		}
	}
	// Now check each pattern using case-insensitive comparison
	// Use the single-pass approach: scan for '%' and check following bytes
	remaining := s[idx:]
	for {
		i := strings.IndexByte(remaining, '%')
		if i == -1 {
			return false
		}
		after := remaining[i+1:]
		// Check each pattern against the bytes following '%'
		if len(after) >= 2 {
			twoBytes := after[:2]
			// %2e (%2E) — dot
			if twoBytes[0] == '2' && (twoBytes[1] == 'e' || twoBytes[1] == 'E') {
				return true
			}
			// %2f (%2F) — slash
			if twoBytes[0] == '2' && (twoBytes[1] == 'f' || twoBytes[1] == 'F') {
				return true
			}
			// %5c (%5C) — backslash
			if twoBytes[0] == '5' && (twoBytes[1] == 'c' || twoBytes[1] == 'C') {
				return true
			}
			// %00 — null byte
			if twoBytes[0] == '0' && twoBytes[1] == '0' {
				return true
			}
			// %25 — double encoding start (%252e, %252f)
			if twoBytes[0] == '2' && twoBytes[1] == '5' && len(after) >= 4 {
				fourBytes := after[:4]
				// %252e or %252E
				if (fourBytes[2] == '2') && (fourBytes[3] == 'e' || fourBytes[3] == 'E') {
					return true
				}
				// %252f or %252F
				if (fourBytes[2] == '2') && (fourBytes[3] == 'f' || fourBytes[3] == 'F') {
					return true
				}
			}
		}
		remaining = after
	}
}

// decodeOnePercentRound decodes every %XX escape in s once. Used by
// containsPercentEncodingBypass's multi-layer re-scan (AD-002 P3).
func decodeOnePercentRound(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			h1, h2 := hexVal(s[i+1]), hexVal(s[i+2])
			if h1 >= 0 && h2 >= 0 {
				b.WriteByte(byte(h1<<4 | h2))
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// hexVal returns the 0-15 value of a hex digit byte, or -1.
func hexVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

// containsOverlongEncoding checks for UTF-8 overlong encoding patterns
// PERFORMANCE: Single-pass scan for %c0/%c1 patterns
func containsOverlongEncoding(s string) bool {
	idx := strings.IndexByte(s, '%')
	if idx == -1 {
		return false
	}
	remaining := s[idx:]
	for {
		i := strings.IndexByte(remaining, '%')
		if i == -1 {
			return false
		}
		after := remaining[i+1:]
		if len(after) >= 5 {
			// %c0%af or %C0%AF
			a, b := after[0], after[1]
			if (a == 'c' || a == 'C') && (b == '0') {
				if after[2] == '%' && len(after) >= 5 {
					c, d := after[3], after[4]
					if (c == 'a' || c == 'A') && (d == 'f' || d == 'F') {
						return true
					}
				}
			}
			// %c1%9c or %C1%9C
			if (a == 'c' || a == 'C') && (b == '1') {
				if after[2] == '%' && len(after) >= 5 {
					c, d := after[3], after[4]
					if (c == '9') && (d == 'c' || d == 'C') {
						return true
					}
				}
			}
		}
		remaining = after
	}
}

// containsZeroWidthChars checks for zero-width and other invisible Unicode characters
func containsZeroWidthChars(s string) bool {
	for _, r := range s {
		// Zero-width characters and other invisible chars that could bypass security checks
		switch r {
		case '\u200B', // Zero-width space
			'\u200C', // Zero-width non-joiner
			'\u200D', // Zero-width joiner
			'\u200E', // Left-to-right mark
			'\u200F', // Right-to-left mark
			'\uFEFF', // Byte order mark (zero-width no-break space)
			'\u2060', // Word joiner
			'\u2061', // Function application
			'\u2062', // Invisible times
			'\u2063', // Invisible separator
			'\u2064', // Invisible plus
			'\u206A', // Inhibit symmetric swapping
			'\u206B', // Activate symmetric swapping
			'\u206C', // Inhibit Arabic form shaping
			'\u206D', // Activate Arabic form shaping
			'\u206E', // National digit shapes
			'\u206F', // Nominal digit shapes
			// Additional invisible characters for comprehensive security
			'\u00AD', // Soft hyphen
			'\u034F', // Combining grapheme joiner
			'\u061C', // Arabic letter mark
			'\u115F', // Korean jamo filler (choseong)
			'\u1160', // Korean jamo filler (jungseong)
			'\u180E', // Mongolian vowel separator
			'\u2066', // Left-to-right isolate
			'\u2067', // Right-to-left isolate
			'\u2068', // First strong isolate
			'\u2069', // Pop directional isolate
			'\uFFFD': // Replacement character
			return true
		}
	}
	return false
}

func (sv *securityValidator) validateJSONStructure(jsonStr string) error {
	// Fast path: trim whitespace without allocation
	start := 0
	end := len(jsonStr)

	// Skip leading whitespace
	for start < end && isSpace(jsonStr[start]) {
		start++
	}
	// Skip trailing whitespace
	for end > start && isSpace(jsonStr[end-1]) {
		end--
	}

	if start >= end {
		return newOperationError("validate_json_structure", "JSON string is empty after trimming", ErrInvalidJSON)
	}

	firstChar := jsonStr[start]
	lastChar := jsonStr[end-1]

	if !((firstChar == '{' && lastChar == '}') || (firstChar == '[' && lastChar == ']') ||
		(firstChar == '"' && lastChar == '"') || isValidJSONPrimitive(jsonStr[start:end])) {
		return newOperationError("validate_json_structure", "invalid JSON structure", ErrInvalidJSON)
	}

	return nil
}

// validateStructureLimits (P-003) enforces, in ONE byte-level pass, both the
// nesting-depth invariants of the former validateNestingDepth and the
// per-container limits (MaxObjectKeys / MaxArrayElements, duplicate keys) of
// the former validateContainerCounts.
//
// EQUIVALENCE CONTRACT: it must behave exactly like running the former
// nesting scan to completion and, only when that returned nil, the former
// container scan:
//   - a nesting violation ALWAYS wins, even when a container violation
//     occurs earlier in the text (the walk records the first error of each
//     class and resolves nesting-first at the end; it aborts early only on a
//     nesting violation, since after one the container scan would never have
//     run);
//   - within each class the FIRST textual violation wins;
//   - the end-of-scan unbalanced-bracket check belongs to the nesting class
//     and precedes any container error;
//   - inputs below securityNestingValidationThreshold keep the historical
//     lighter nesting discipline (no total-bracket / consecutive-open anomaly
//     checks), and container counting is skipped entirely when no container
//     limit is configured and duplicate-key detection is off.
//
// The two former functions live on in security_test.go as the reference
// implementation this contract is tested against (TestP003StructureLimits).
//
// SECURITY: Together the two check families close the gap on
// memory-exhaustion DoS — depth/bracket anomalies for nested bombs,
// container caps for flat-but-wide structures ({"k1":1,...,"kN":1} at depth 1
// sails past every bracket check). Always enforced (including under
// SkipValidation) because they protect the process itself.
//
// PERFORMANCE: one pass instead of two over the input (P-003 profiling: the
// two scans were ~13% of cold-validation CPU on large documents); the string/
// escape discipline and container bookkeeping are byte-for-byte those of the
// former scans.
func (sv *securityValidator) validateStructureLimits(jsonStr string) error {
	return scanStructureLimits(jsonStr, sv.maxNestingDepth, sv.maxObjectKeys, sv.maxArrayElements, sv.detectDuplicateKeys)
}

// scanStructureLimits is the validator-free body of validateStructureLimits,
// shared with the merge entry points' essential floor (validateEssentialLimits).
func scanStructureLimits(jsonStr string, maxNestingDepth, maxObjectKeys, maxArrayElements int, detectDuplicateKeys bool) error {
	maxCheckDepth := maxNestingDepth
	if maxCheckDepth <= 0 {
		maxCheckDepth = 100
	}
	large := len(jsonStr) >= securityNestingValidationThreshold
	checkContainers := maxObjectKeys > 0 || maxArrayElements > 0 || detectDuplicateKeys
	detectDup := detectDuplicateKeys

	var sc internal.JSONScanState
	totalBrackets := 0
	consecutiveOpens := 0
	var stack []containerFrame
	if checkContainers {
		stack = make([]containerFrame, 0, 32)
	}
	// First container-class violation (kept when no nesting violation
	// shadows it). Nesting-class violations return immediately, mirroring the
	// former nesting scan's abort.
	var containerErr error

	// AD-002 (M11): the string/escape/depth state machine lives in
	// internal.JSONScanState, shared with file.go's checkNestingDepth; this
	// loop keeps only its own accounting, keyed off the scanner's events.
	for i := 0; i < len(jsonStr); i++ {
		c := jsonStr[i]

		switch sc.Step(c) {
		case internal.JSONScanStringSkip:
			// Consumed by a prior in-string escape, or the in-string backslash:
			// no accounting (mirrors the former scan's escaped / '\\' branches).

		case internal.JSONScanInString:
			if large {
				consecutiveOpens = 0 // mirrors the nesting scan's default case
			}

		case internal.JSONScanStringClose:
			// Duplicate-key check (GEN-001): a string just closed in key
			// position of an object frame. Containers cannot open inside
			// a string, so the frame seen here is the one that was on top
			// when the key opened. AD-002 P1 (S2): keys containing escape
			// sequences are normalized before comparison — raw-byte
			// comparison let {"a":1,"a":2} sail through detection while
			// the parse still applied last-wins, bypassing this opt-in
			// check with the cheapest obfuscation available. Escape-free
			// keys (the common case) skip the normalizer entirely.
			if detectDup && len(stack) > 0 {
				top := &stack[len(stack)-1]
				if !top.isArray && top.keyStart >= 0 {
					key := jsonStr[top.keyStart:i]
					top.keyStart = -1
					if strings.IndexByte(key, '\\') >= 0 {
						key = normalizeJSONEscapes(key)
					}
					if top.keySet == nil {
						top.keySet = make(map[string]struct{}, 8)
					}
					if _, dup := top.keySet[key]; dup {
						if containerErr == nil {
							// Display cap only — detection compared the full
							// key; a multi-megabyte key previously landed in
							// the error text verbatim.
							containerErr = newOperationError("validate_container_counts",
								fmt.Sprintf("duplicate object key %q", truncateString(key, errDisplayMaxLen)), ErrDuplicateKey)
						}
					} else {
						top.keySet[key] = struct{}{}
					}
				}
			}

		case internal.JSONScanQuoteOpen:
			if checkContainers {
				if detectDup && len(stack) > 0 {
					top := &stack[len(stack)-1]
					// In an object, a string opening while expecting a child is a
					// KEY (a value string only follows ':', which clears
					// expectingChild). Array strings are values — not tracked.
					if !top.isArray && top.expectingChild {
						top.keyStart = i + 1
					}
				}
				noteValueStart(stack)
			}

		case internal.JSONScanContainerOpen:
			if large {
				totalBrackets++
				consecutiveOpens++
				// SECURITY: too many consecutive opens (potential attack) —
				// checked before depth, matching the former scan's order.
				if consecutiveOpens > securityMaxConsecutiveOpens {
					return newOperationError("validate_nesting_depth",
						fmt.Sprintf("too many consecutive opening brackets at position %d", i), ErrDepthLimit)
				}
			}
			if sc.Depth() > maxCheckDepth {
				return newOperationError("validate_nesting_depth",
					fmt.Sprintf("nesting depth %d exceeds maximum %d", sc.Depth(), maxCheckDepth), ErrDepthLimit)
			}
			if large && totalBrackets > securityMaxTotalBrackets {
				return newOperationError("validate_nesting_depth",
					fmt.Sprintf("total bracket count %d exceeds maximum %d", totalBrackets, securityMaxTotalBrackets), ErrDepthLimit)
			}
			if checkContainers {
				// A container open is itself a value start in its parent...
				noteValueStart(stack)
				// ...then descend into the new container.
				stack = append(stack, containerFrame{
					isArray:        c == '[',
					expectingChild: true,
					keyStart:       -1,
				})
			}

		case internal.JSONScanContainerClose:
			if large {
				totalBrackets++
				consecutiveOpens = 0 // Reset on closing bracket
			}
			if checkContainers && len(stack) > 0 {
				frame := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if containerErr == nil {
					if frame.isArray {
						if maxArrayElements > 0 && frame.count > maxArrayElements {
							containerErr = newOperationError("validate_container_counts",
								fmt.Sprintf("array has %d elements, exceeds maximum %d", frame.count, maxArrayElements),
								ErrSizeLimit)
						}
					} else if maxObjectKeys > 0 && frame.count > maxObjectKeys {
						containerErr = newOperationError("validate_container_counts",
							fmt.Sprintf("object has %d keys, exceeds maximum %d", frame.count, maxObjectKeys),
							ErrSizeLimit)
					}
				}
			}

		case internal.JSONScanEscapeOutside:
			// Outside a string a backslash is meaningless to the nesting scan
			// (and never resets consecutiveOpens — it was a matched case there,
			// not the default), but the container scan counts it as the leading
			// byte of a primitive value.
			if checkContainers {
				noteValueStart(stack)
			}

		case internal.JSONScanComma:
			if large {
				consecutiveOpens = 0 // default case of the former nesting scan
			}
			if checkContainers && len(stack) > 0 {
				stack[len(stack)-1].expectingChild = true
			}

		case internal.JSONScanColon:
			// Object key/value separator. The key was already counted as a
			// value start; nothing to do. (A ':' outside an object is malformed
			// JSON and is rejected by the parser downstream.)
			if large {
				consecutiveOpens = 0 // default case of the former nesting scan
			}

		default: // internal.JSONScanOther
			if large {
				consecutiveOpens = 0 // Reset on non-bracket character
			}
			// Whitespace is structural; any other byte is the leading byte of
			// a primitive value (digit, '-', 't'/'f'/'n', etc.).
			if checkContainers && !isSpace(c) {
				noteValueStart(stack)
			}
		}
	}

	// SECURITY: unbalanced brackets — end-of-scan check of the nesting class;
	// precedes any container error (the container scan never ran when nesting
	// failed).
	if sc.Depth() != 0 {
		return newOperationError("validate_nesting_depth",
			"unbalanced brackets in JSON structure", ErrInvalidJSON)
	}
	return containerErr
}

// containerFrame tracks one open container (object or array) during the
// structural scan performed by validateContainerCounts.
type containerFrame struct {
	isArray        bool
	count          int  // direct children (keys or elements) seen so far
	expectingChild bool // true after '{', '[', or ',': the next value is a new child
	// Duplicate-key detection (Config.DetectDuplicateKeys, GEN-001): for an
	// object frame, keyStart >= 0 marks a key string currently being scanned
	// (set when '"' opens a string in key position, i.e. while expectingChild)
	// and keySet holds the keys already closed in this object. Unused for
	// array frames and when detection is off.
	keyStart int
	keySet   map[string]struct{}
}

// noteValueStart records a direct child in the innermost open container when it
// is expecting one. It mutates the top frame of the stack in place.
func noteValueStart(stack []containerFrame) {
	if len(stack) == 0 {
		return
	}
	top := &stack[len(stack)-1]
	if top.expectingChild {
		top.count++
		top.expectingChild = false
	}
}

func isValidJSONPrimitive(s string) bool {
	return internal.IsValidJSONPrimitive(s)
}

// ============================================================================
// SENSITIVE DATA DETECTION
// Methods for detecting sensitive information in cache values
// ============================================================================

// containsSensitiveData checks if the result contains sensitive information
// SECURITY: Uses recursive detection with depth limit to prevent DoS
// CONSISTENCY FIX: Uses internal.MaxSensitiveDataDepth constant for unified limits
// AD-002 P3 (fail-open disclosure): depth beyond MaxSensitiveDataDepth and
// large-array sampling blind spots both read as "not sensitive" — the
// consequence is only that a sensitive result may enter the Processor result
// cache (no information leaves the process), never a false "safe" verdict on
// input validation.
func (sv *securityValidator) containsSensitiveData(data any) bool {
	return sv.containsSensitiveDataRecursive(data, 0, internal.MaxSensitiveDataDepth)
}

// containsSensitiveDataRecursive recursively checks for sensitive data with depth limit
func (sv *securityValidator) containsSensitiveDataRecursive(data any, depth, maxDepth int) bool {
	// SECURITY: Enforce depth limit to prevent DoS
	if depth > maxDepth {
		return false
	}

	if data == nil {
		return false
	}

	// Fast path for primitive types - they cannot contain sensitive field names
	switch data.(type) {
	case int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64, bool:
		return false
	}

	// Check string values for sensitive patterns
	if str, ok := data.(string); ok {
		return sv.containsSensitivePatterns(str)
	}

	// For maps, check keys and recursively check values
	if m, ok := data.(map[string]any); ok {
		for key, value := range m {
			// Check key for sensitive patterns
			if sv.containsSensitivePatterns(key) {
				return true
			}
			// Recursively check value
			if sv.containsSensitiveDataRecursive(value, depth+1, maxDepth) {
				return true
			}
		}
		return false
	}

	// For slices, recursively check elements using head/tail/sampling strategy.
	// SECURITY: Checks first 100, last 50, and uniform samples in between.
	// Full scan for arrays up to 500 elements to minimize blind spots.
	// Performance is bounded: arrays > 500 sample at most 100 + 20 + 50 = 170 elements.
	if arr, ok := data.([]any); ok {
		n := len(arr)
		if n <= 500 {
			// Small/medium array: check all elements
			for i := 0; i < n; i++ {
				if sv.containsSensitiveDataRecursive(arr[i], depth+1, maxDepth) {
					return true
				}
			}
			return false
		}
		// Large array: check head (first 100), tail (last 50), and sample middle
		for i := 0; i < 100; i++ {
			if sv.containsSensitiveDataRecursive(arr[i], depth+1, maxDepth) {
				return true
			}
		}
		// Check tail (last 50)
		for i := n - 50; i < n; i++ {
			if sv.containsSensitiveDataRecursive(arr[i], depth+1, maxDepth) {
				return true
			}
		}
		// Sample up to 20 elements uniformly from the middle
		step := max(1, (n-150)/20)
		for i := 100; i < n-50; i += step {
			if sv.containsSensitiveDataRecursive(arr[i], depth+1, maxDepth) {
				return true
			}
		}
		return false
	}

	return false
}

// containsSensitivePatterns checks if a string contains sensitive patterns
// SECURITY: Extended pattern list for comprehensive sensitive data detection
// PERFORMANCE: Uses package-level sensitivePatterns slice to avoid allocation
//
// P-001: skips the strings.ToLower copy — and its heap allocation — when the
// input is already all-lowercase ASCII (the dominant shape of JSON keys and
// values). Any uppercase or non-ASCII byte takes the ToLower path so the
// match set is byte-identical to the previous implementation (ToLower maps a
// few non-ASCII runes to ASCII letters, so non-ASCII cannot use the fast path).
func (sv *securityValidator) containsSensitivePatterns(s string) bool {
	// No pattern shorter than minSensitivePatternLen can occur in a shorter
	// string — skip the whole scan for tiny keys/values.
	if len(s) < minSensitivePatternLen {
		return false
	}
	if !isLowercaseASCII(s) {
		s = strings.ToLower(s)
	}
	// Single pass with first-byte buckets (P-003): one walk over s replaces
	// one strings.Contains scan per pattern (~55 on the default set). The
	// inline second-byte compare rejects first-byte coincidences before the
	// exact comparison; candidates surviving both checks are compared
	// verbatim against the (already lowercase) input, so the accepted set is
	// exactly that of the previous per-pattern loop.
	for i := 0; i < len(s); i++ {
		group := sensitivePatternGroups[s[i]]
		for j := range group {
			sp := &group[j]
			end := i + len(sp.pattern)
			if end > len(s) {
				continue
			}
			if s[i+1] != sp.secondByte {
				continue
			}
			if s[i:end] == sp.pattern {
				return true
			}
		}
	}
	return false
}

// isLowercaseASCII reports whether every byte of s is ASCII and none is an
// uppercase letter — exactly the inputs for which ToLower(s) == s, letting
// containsSensitivePatterns search s directly without the lowercased copy.
func isLowercaseASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 0x80 {
			return false
		}
	}
	return true
}
