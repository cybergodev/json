package json

import (
	"bytes"
	"encoding/json"
	"errors"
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
	// securitySmallJSONThreshold is the size threshold for full security scanning (4KB) JSON strings smaller than this are always fully scanned
	securitySmallJSONThreshold = 4096

	// securityScanWindowSize is the window size for rolling security scans (32KB) Fits well in CPU cache for efficient scanning
	securityScanWindowSize = 32768

	// securitySampleSize is the size of samples taken from different regions (4KB) Used for suspicious character density checks
	securitySampleSize = 4096

	// securityNestingValidationThreshold is the size threshold for detailed nesting validation (64KB) Smaller JSON relies on standard library's built-in validation
	securityNestingValidationThreshold = 65536

	// securityMaxTotalBrackets is the maximum total bracket count allowed (1 million) Prevents DoS attacks with massive bracket structures
	securityMaxTotalBrackets = 1000000

	// securityMaxConsecutiveOpens is the maximum consecutive opening brackets (100) Detects anomaly patterns that could indicate attacks.
	//
	// NOTE: this is an independent ANOMALY limit, not the nesting cap —
	// a document larger than 64KB with more than 100 UNBROKEN opening brackets is rejected even when MaxNestingDepthSecurity (default 200,
	// configurable) would permit that depth. Whitespace between brackets resets the counter, so the same structure pretty-printed passes;
	// tightening MaxNestingDepthSecurity below 100 does NOT tighten this limit.
	securityMaxConsecutiveOpens = 100

	// securityCacheHighWatermark is the entry-count high watermark for age-ordered eviction of the validation cache.
	// Inserting at/above it evicts the oldest 25% first, so the steady-state size oscillates in [6001,
	// 8000] rather than sitting at the watermark.
	securityCacheHighWatermark = 8000

	// securityLocalDensityThreshold is the maximum allowed suspicious character density in sample regions (0.5%) Used for beginning,
	// middle, and end samples of JSON strings
	securityLocalDensityThreshold = 0.005

	// securityOverallDensityThreshold is the maximum allowed suspicious character density across entire string (0.3%) Lower threshold catches attacks that spread malicious content thinly
	securityOverallDensityThreshold = 0.003
)

// dangerousPattern represents a single dangerous pattern for security validation
type dangerousPattern struct {
	pattern string
	name    string
}

// dangerousPatterns contains all dangerous patterns for security validation This is defined at package level to avoid allocation on each validation call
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
	{"import(", "dynamic import execution"},
	// DOM access patterns
	{"document.cookie", "cookie access"},
	{"document.write", "document write injection"},
	{"window.location", "redirect manipulation"},
	{"innerhtml", "DOM manipulation"},
	// Data-URI XSS vector (sibling of the javascript:/vbscript: protocol patterns)
	{"data:text/html", "data URI html injection"},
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
	{"constructor.", "constructor access"}, // dot form: a.constructor.constructor(...) is the eval-equivalent chain (the bracket form is critical-tier)
}

// criticalPatternCount is the size of the always-reject critical prefix of dangerousPatterns:
// the prototype-pollution trio, matched case-insensitively
// with no word-boundary exemption by checkCriticalPatterns.
const criticalPatternCount = 3

// expectedCriticalPatterns pins the identity of that prefix; init fails fast if the head of dangerousPatterns drifts,
// so the derived criticalPatterns below can never silently become the wrong trio.
var expectedCriticalPatterns = [...]string{"__proto__", "constructor[", "prototype."}

// criticalPatterns are always fully scanned regardless of JSON size — these patterns are too dangerous to miss due to sampling.
// Derived from the head of dangerousPatterns, not hand-copied, so the two lists cannot drift (init asserts the prefix identity).
var criticalPatterns = dangerousPatterns[:criticalPatternCount]

// prefilteredPattern pairs a dangerous pattern with its case-folded second byte.
// The single-pass scanner uses it to reject first-byte coincidences with one compare,
// before paying for the slice construction and the full case-insensitive comparison.
// patternIndex maps back into dangerousPatterns so the recording mode of scanWindowPatterns can file matches by pattern.
type prefilteredPattern struct {
	pattern      string
	secondByte   byte // case-folded pattern[1]
	patternIndex int  // index into dangerousPatterns
}

// dangerousPatternGroups buckets dangerousPatterns by their case-folded first byte.
// Computed once at init: dangerousPatterns is never mutated after declaration. Drives scanWindowPatterns' single pass.
var dangerousPatternGroups [256][]prefilteredPattern

func init() {
	for i, dp := range dangerousPatterns {
		// Patterns shorter than 2 bytes cannot use the second-byte check and have no slot
		// in this prefilter (none exist in the built-in set).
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
	// First-byte buckets for the sensitive-pattern single-pass scan.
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
	for _, c := range []byte("<>();=&") {
		suspiciousDensityTable[c] = 1
	}
	// Pin the critical prefix (see criticalPatterns): fail fast at startup rather than
	// silently changing what checkCriticalPatterns treats as always-reject.
	if len(dangerousPatterns) < len(expectedCriticalPatterns) {
		panic("json: dangerousPatterns lost its critical prefix")
	}
	for i, want := range expectedCriticalPatterns {
		if dangerousPatterns[i].pattern != want {
			panic("json: dangerousPatterns critical prefix drifted at " + want)
		}
	}
}

// suspiciousDensityTable marks the bytes counted by hasSuspiciousCharacterDensity (the XSS/injection payload characters) so its counting loop is one table load per byte instead of seven comparisons.
var suspiciousDensityTable [256]uint8

// scanWindowPatterns is the single-pass built-in-pattern scanner behind scanWindowForPatterns, in two modes:
//
//   - first == nil: pure EXISTENCE check that returns true at the first hit;
//   - first != nil (len == len(dangerousPatterns), every entry initialized to -1):
//     scans the whole window recording, for each pattern,
//     the index of its FIRST case-insensitive occurrence,
//     and reports whether any pattern occurred at all.
//
// Recording only the first occurrence per pattern is equivalent to calling fastIndexIgnoreCase once per pattern: the group bucket (folded first byte),
// the inline second-byte check, and IsMatchPatternIgnoreCase together accept exactly the positions a case-insensitive substring search would report,
// and ascending iteration keeps the smallest one. scanWindowForPatterns' ordered reporting loop context-checks every occurrence from the recorded first one (indexInDangerousContext),
// so a benign word-internal first occurrence does not shield a later standalone one.
//
// The inline second-byte compare (common letters head several patterns each) rejects most candidates before the exact comparison,
// so the accepted set is exact.
//
// Custom and globally-registered patterns are NOT covered here; they keep their own per-window scan.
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

// globalPatternGeneration bumps on every registry mutation.
// Validation-cache entries snapshot it (validationCacheEntry.generation) so a cached "clean" verdict cannot outlive the pattern set it was validated against —
// the live scan promise of RegisterDangerousPattern holds for already-cached documents too.
var globalPatternGeneration atomic.Uint64

// patternRegistry manages dangerous patterns with thread-safe operations.
type patternRegistry struct {
	mu       sync.RWMutex
	patterns map[string]DangerousPattern
}

// add registers a new dangerous pattern. Empty/whitespace-only patterns are dropped:
// internal.IndexIgnoreCase returns -1 for an empty needle, so such an entry would sit in
// the registry silently inert — ListDangerousPatterns would report a control that never
// matches anything (the same fail-open the Config.Validate drop-with-warning closes on the
// per-config AdditionalDangerousPatterns surface).
func (r *patternRegistry) add(pattern DangerousPattern) {
	if len(strings.TrimSpace(pattern.Pattern)) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.patterns[pattern.Pattern] = pattern
	// Invalidate cachedMaxPatternLen while holding the write lock. recomputeMaxPatternLen reads
	// the registry and publishes its result under RLock, so the lock pair prevents recompute
	// from overwriting a newer invalidation with a stale length (otherwise a last-writer-wins
	// race can briefly leave the rolling-window overlap too small
	// for globally-registered patterns).
	atomic.StoreInt64(&cachedMaxPatternLen, 0)
	globalPatternGeneration.Add(1) // stale validation-cache entries
}

// remove unregisters a pattern by its pattern string.
func (r *patternRegistry) remove(pattern string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.patterns, pattern)
	atomic.StoreInt64(&cachedMaxPatternLen, 0) // invalidate under the write lock (see add)
	globalPatternGeneration.Add(1)             // stale validation-cache entries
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

// size returns the number of registered patterns. Used by the security-scan shortcut gates: a non-empty registry must disable them,
// or custom/global patterns composed of non-indicator bytes are silently never scanned.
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
	globalPatternGeneration.Add(1)             // stale validation-cache entries
}

// RegisterDangerousPattern adds a pattern to the global registry. Patterns registered here are checked in addition to default patterns,
// and the registration takes effect for documents already in any processor's validation cache —
// their entries are re-scanned on next use.
// An empty or whitespace-only Pattern can never match and is DROPPED silently —
// ListDangerousPatterns reflects what is actually enforced.
//
// Example:
//
//	json.RegisterDangerousPattern(json.DangerousPattern{
//	 Pattern: "malicious_keyword",
//	 Name: "Custom dangerous pattern",
//	 Level: json.PatternLevelCritical,
//	})
//
// LIMITATION: patterns at least securityScanWindowSize (32KB) long are scanned with a byte-stride window sweep;
// keep patterns well below that length — dangerous-pattern signatures are short substrings by nature.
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

// clearDangerousPatterns, getDefaultPatterns, and getCriticalPatterns live only in security_test.go as test conveniences;
// they have no production callers.

// indicatorChars is a pre-computed lookup table for indicator characters.
// PERFORMANCE: O(1) lookup per character during security scanning.
//
// INVARIANT: pattern matching is case-insensitive (fastIndexIgnoreCase),
// so the scan-skip shortcut in validateJSONSecurityOptimized may only skip an input whose byte set could not contain any built-in pattern in ANY casing.
// What this table actually guarantees — and what TestIndicatorCaseInvariant (security_test.go) pins over dangerousPatterns/criticalPatterns —
// is the weaker, SUFFICIENT property: every built-in pattern contains at least one byte whose either casing is an indicator char.
// (The table deliberately does NOT cover the full pattern alphabet: e.g. the t of __proto__,
// the u of constructor[, and the g of __defineGetter__ are not indicator bytes —
// harmless, because each of those patterns still contains one like '_'/'c'/'d'/'r'.)
// Rewriting this comment to claim full-alphabet coverage invites "fixing" the table
// or trusting the wrong rule. Custom patterns are covered separately:
// any configured pattern (per-call or global) disables the shortcut entirely.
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
// The registry read and the result Store happen under the same RLock, and Add/Remove/Clear invalidate under the write lock.
// RLock excludes the write lock, so a concurrent registration cannot interleave between this read and this Store —
// otherwise recompute can overwrite a newer invalidation with a stale (smaller) length,
// shrinking the rolling-window overlap until the next registration event.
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

// sensitivePatterns contains patterns for detecting sensitive data in cache values PERFORMANCE: Defined at package level to avoid allocation on each containsSensitivePatterns() call.
//
// MATCHING CAVEAT: entries match as SUBSTRINGS with no word boundaries,
// so short high-collision entries ("auth", "pin") also match "author", "shipping", "authorized" —
// a false positive only SKIPS the result cache for that value (performance, never correctness: this gate is not a security decision, see containsSensitiveData).
// Entries stay short on purpose: a missed sensitive key is the costlier failure mode.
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
// computed at init so containsSensitivePatterns can skip strings too short to contain any pattern without duplicating the list's minimum here.
var minSensitivePatternLen int

// sensitivePrefiltered pairs a sensitive pattern with its second byte for the first-byte-bucketed single-pass scan in containsSensitivePatterns.
type sensitivePrefiltered struct {
	pattern    string
	secondByte byte // pattern[1]; patterns are lowercase ASCII
}

// sensitivePatternGroups buckets sensitivePatterns by first byte, the same prefilter shape as dangerousPatternGroups.
// Patterns are all lowercase ASCII (an uppercase pattern could never match the lowercased input anyway),
// and containsSensitivePatterns lowercases its input before scanning, so bucket lookups need no case folding.
// Computed once at init: sensitivePatterns is never mutated.
var sensitivePatternGroups [256][]sensitivePrefiltered

// =============================================================================
// Security Validator Components These types separate concerns for better maintainability and testability
// =============================================================================

// securityValidator provides comprehensive security validation for JSON processing.
type securityValidator struct {
	maxJSONSize     int64
	maxPathLength   int
	maxNestingDepth int
	// maxObjectKeys / maxArrayElements cap the number of direct children of any single object or array.
	// <=0 means unlimited.
	// Enforced by validateStructureLimits to stop flat-but-wide structures (e.g. an object with millions of keys at depth 1) that bypass the nesting-depth and total-bracket checks.
	// SECURITY: protects against memory-exhaustion DoS.
	maxObjectKeys          int
	maxArrayElements       int
	fullSecurityScan       bool
	disableDefaultPatterns bool
	// additionalPatterns are config-supplied dangerous patterns (converted from Config.AdditionalDangerousPatterns).
	// They are scanned in addition to the built-in defaults and remain in effect even when disableDefaultPatterns is set,
	// since they are explicitly opted in by the caller. Globally registered patterns (globalPatternRegistry) are scanned live as well.
	additionalPatterns []dangerousPattern
	// maxCustomPatternLen is the length of the longest additional pattern. The rolling-window overlap must cover it:
	// a custom pattern longer than the built-in overlap could otherwise straddle a scan-window boundary,
	// be contained in no window, and evade detection entirely (regression test: TestD002Round6_CustomPatternStraddlesWindowBoundary).
	maxCustomPatternLen int
	// detectDuplicateKeys enables duplicate-object-key detection in validateStructureLimits (Config.DetectDuplicateKeys).
	// Opt-in: the default preserves encoding/json last-wins semantics. Rejection surfaces as ErrDuplicateKey.
	detectDuplicateKeys bool
	// cache holds the validation-result cache (security_cache.go), composed rather than embedded.
	// Nil means "never created":
	// the cache object is CAS-allocated by the first validation call that passes the early size/empty guards (validateJSONInput reads the disabled flag before pattern scanning,
	// regardless of the validation outcome), while the entry map is created on the first successful store (see cacheForStore/store).
	// Transient one-shot validators opt out via disableValidationCache — without the opt-out the lazy CAS would allocate a cache + entry per call,
	// contradicting the zero-allocation contract and pinning large inputs until GC. Close() swaps in the disabled sentinel,
	// so caching can never be resurrected after Close, and disables any created cache.
	cache atomic.Pointer[validationCache]
}

// disableValidationCache permanently disables result caching on this validator.
// Transient per-call validators must call it right after construction: their single-use lifetime makes caching pure waste,
// and without the opt-out the first successful validation would allocate the lazy cache + entry (and pin the input string until GC).
func (sv *securityValidator) disableValidationCache() {
	sv.cache.Store(disabledValidationCache)
}

// disabledValidationCache is the Close() sentinel: a cache whose disabled flag is already set.
// Swapping it in (rather than leaving nil) guarantees a concurrent cacheForStore cannot create a fresh,
// caching-capable instance after Close.
var disabledValidationCache = func() *validationCache {
	vc := &validationCache{}
	vc.disabled.Store(true)
	return vc
}()

// cacheForStore returns the validation cache, creating it on first use (lazy allocation; CAS so concurrent first-stores agree on one instance).
// The returned cache may be the disabled sentinel — store() no-ops on it — so callers need no separate closed check.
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
// additionalPatterns are config-supplied patterns scanned in addition to the built-in defaults
// (see Config.AdditionalDangerousPatterns).
// detectDuplicateKeys enables duplicate-object-key rejection (see Config.DetectDuplicateKeys).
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

// toInternalPatterns converts public DangerousPattern values to the internal dangerousPattern representation used by the security validator.
// Returns nil for empty input so the validator stores no slice in the common case.
// DangerousPattern.Level is deliberately dropped here: the scanner does not consult it (any match blocks unconditionally — see PatternLevel).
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
	// Permanently disable caching and release the cache's memory, then swap in the disabled
	// sentinel so a concurrent cacheForStore cannot resurrect caching after Close.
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

// checkSizeAndEmpty is the shared oversize/empty floor of the input validators —
// one implementation keeps verdicts and error values identical across the essential, cached,
// and keyed entry points (previously three hand-copied guards that could drift).
func checkSizeAndEmpty(jsonStr string, maxJSONSize int64) error {
	return checkSizeAndEmptyLen(len(jsonStr), maxJSONSize)
}

// checkSizeAndEmptyLen is checkSizeAndEmpty for callers that hold only the length (the byte-slice
// entry points check size before any conversion, so an oversize buffer is rejected without copying it).
func checkSizeAndEmptyLen(n int, maxJSONSize int64) error {
	// Always enforce size limit — prevents memory exhaustion
	if maxJSONSize > 0 && int64(n) > maxJSONSize {
		return newSizeLimitError("validate_json_input", int64(n), maxJSONSize)
	}
	if n == 0 {
		return newOperationError("validate_json_input", "JSON string cannot be empty", ErrInvalidJSON)
	}
	return nil
}

// DoS-floor checks (size, nesting depth, per-container caps, opt-in duplicate keys) for callers that hold effective limits but no securityValidator instance.
// maxJSONSize <= 0 disables the size check.
func validateEssentialLimits(jsonStr string, maxJSONSize int64, maxNestingDepth, maxObjectKeys, maxArrayElements int, detectDuplicateKeys bool) error {
	return validateEssentialLimitsBytes(internal.StringToBytes(jsonStr), maxJSONSize, maxNestingDepth, maxObjectKeys, maxArrayElements, detectDuplicateKeys)
}

// validateEssentialLimitsBytes is validateEssentialLimits for []byte input (the Unmarshal/Decode/Indent
// byte entry points): the checkSizeAndEmptyLen floor runs on the length BEFORE any conversion, so an
// oversize or empty buffer is rejected with zero copying, and the structural scan reads the caller's
// buffer directly (the scan treats its input as read-only bytes — the only strings it retains are
// per-key copies under opt-in duplicate-key detection, released with the scan).
func validateEssentialLimitsBytes(data []byte, maxJSONSize int64, maxNestingDepth, maxObjectKeys, maxArrayElements int, detectDuplicateKeys bool) error {
	if err := checkSizeAndEmptyLen(len(data), maxJSONSize); err != nil {
		return err
	}

	// Always enforce nesting depth and per-container size in one pass — depth prevents stack
	// overflow during parsing, container caps prevent memory-exhaustion DoS from flat-but-wide
	// structures (e.g. an object with millions of keys at depth 1) that bypass
	// the depth/total-bracket checks.
	return scanStructureLimits(data, maxNestingDepth, maxObjectKeys, maxArrayElements, detectDuplicateKeys)
}

// validateJSONInput performs comprehensive JSON input validation with enhanced security.
// PERFORMANCE: Uses caching to avoid repeated validation of the same JSON string.
func (sv *securityValidator) validateJSONInput(jsonStr string) error {
	// Early guards shared with validateJSONInputWithKey (idempotent): reject oversize
	// and empty input BEFORE paying the full-document identity hash — oversize-rejected
	// inputs and disabled-cache validators never consult or store the key, so hashing
	// them is a wasted full scan on every cfg'd operation.
	if err := checkSizeAndEmpty(jsonStr, sv.maxJSONSize); err != nil {
		return err
	}
	if sv.cacheForStore().disabled.Load() {
		// Disabled cache: the key is never consulted — skip the hash. The length-only
		// key is inert on a disabled cache (lookup and store both no-op).
		return sv.validateJSONInputWithKey(jsonStr, validationKey{length: len(jsonStr)})
	}
	return sv.validateJSONInputWithKey(jsonStr, validationCacheKeyFor(jsonStr))
}

// validateJSONInputPrehashed is validateJSONInput for callers that already computed the document's identity hash: Get needs the identical hash for its result-cache keys,
// so sharing it here saves one full scan of the input per operation. h1 MUST equal internal.HashStringIdentity(jsonStr).
func (sv *securityValidator) validateJSONInputPrehashed(jsonStr string, h1 uint64) error {
	return sv.validateJSONInputWithKey(jsonStr, validationKey{length: len(jsonStr), h1: h1})
}

// validateJSONInputBytes is validateJSONInput for []byte documents (the Processor.Unmarshal / Decoder.Decode / Indent entry points):
// on a validation-cache hit the caller's buffer is never converted — the size floor and the
// (length, identity-hash) key run on the bytes, and lookupBytes compares the exact input through a
// non-allocating view — so repeated Unmarshal of the same payload costs zero validation allocations.
// On a miss the bytes are converted ONCE and the string pipeline (validateJSONInputWithKey) runs:
// the cache pins the converted string as its collision defense, so the view itself is never retained.
// Verdicts and error values are byte-identical to the string entry.
func (sv *securityValidator) validateJSONInputBytes(data []byte) error {
	// Early floor before any hash or conversion — oversize/empty inputs are rejected without copying.
	if err := checkSizeAndEmptyLen(len(data), sv.maxJSONSize); err != nil {
		return err
	}
	cache := sv.cacheForStore()
	if cache.disabled.Load() {
		// Disabled cache: the key is never consulted — skip the hash and reuse the string
		// pipeline on a one-time conversion (identical verdicts; the length-only key is inert).
		return sv.validateJSONInputWithKey(string(data), validationKey{length: len(data)})
	}
	key := validationKey{length: len(data), h1: internal.HashBytesIdentity(data)}
	if cache.lookupBytes(data, key) {
		return nil
	}
	// First-time validation: one conversion, then the full string pipeline (which re-checks
	// size — a no-op here — and stores the converted string in the cache).
	return sv.validateJSONInputWithKey(string(data), key)
}

// validateJSONInputWithKey is the validateJSONInput body with a caller-supplied cache key (either freshly computed or shared from Get's prehash).
func (sv *securityValidator) validateJSONInputWithKey(jsonStr string, cacheKey validationKey) error {
	// maxJSONSize <= 0 disables the size check, matching validateEssentialLimits — unreachable
	// with Validate()-clamped constructors, but a raw zero-valued validator must not reject
	// all input with a nonsense "exceeds maximum 0 bytes".
	if err := checkSizeAndEmpty(jsonStr, sv.maxJSONSize); err != nil {
		return err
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

	// Snapshot the pattern generation BEFORE scanning: an entry stamped with a generation
	// the scan did not check would claim coverage it never performed, permanently exempting
	// the document from a pattern registered mid-scan until the next registration event.
	// A mismatch at store time (below) discards the cache result instead.
	genStart := globalPatternGeneration.Load()

	// Detect BOM (rejected, not stripped — the scan below runs on the original jsonStr).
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

	// Validate nesting depth and per-container sizes (MaxObjectKeys / MaxArrayElements) in one
	// byte-level pass (walking the text once halves the structural-scan cost; error selection
	// is identical to the nesting-then-container sequence). Runs before caching so the result —
	// including these checks — is reused.
	if err := sv.validateStructureLimits(jsonStr); err != nil {
		return err
	}

	// Cache the successful validation - PERFORMANCE: Use pre-computed cache key.
	// A pattern registration that raced this scan invalidates
	// the snapshot — skip caching so the next lookup re-scans with the new set.
	if globalPatternGeneration.Load() != genStart {
		return nil
	}
	// Stamp the scan-time snapshot — see validationCache.store. A registration racing this call
	// then leaves entry.generation != current, so the next lookup degrades to a miss and rescans
	// with the new set.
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

// normalizeJSONEscapes returns s with JSON \uXXXX escape sequences (including surrogate pairs) and \/ escapes decoded to their literal characters.
// Every other byte — including other backslash escapes like \n or \" and malformed/truncated \u sequences —
// is copied verbatim.
// \/ is decoded because it is the only short escape besides \uXXXX that maps a PRINTABLE character to a different spelling: the parser decodes "a\/b" and "a/b" to one key (last-wins),
// so a comparison or scan that keeps the raw spelling sees two objects where the caller sees one.
// The result feeds pattern scanning and key comparison only and is never returned to callers or used as parsed data.
//
// SECURITY: dangerous-pattern matching runs on the raw JSON text, but JSON permits any character to be written as \uXXXX,
// as a short escape (\n \t \r \b \f \" \/) — every spelling the parser folds to one character must normalize to that same character.
// Without normalization a payload like "<script>" or "__proto__" contains none of the literal pattern bytes and evades every check,
// even though the decoded value handed to the caller is dangerous.
// Notably the library's own encoder emits < for '<' by default (EscapeHTML),
// so without this its own output would evade its own scanner on re-validation.
func normalizeJSONEscapes(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		// Bulk-copy the run before the next backslash: between escape sites the document
		// is copied in whole segments — one vectorized IndexByte scan plus one WriteString
		// memmove per segment — instead of one WriteByte call per byte. Scan discipline
		// is unchanged: the same left-to-right greedy walk, so an escaped backslash
		// before a uXXXX run behaves exactly as it would in a per-byte walk.
		next := strings.IndexByte(s[i:], '\\')
		if next < 0 {
			b.WriteString(s[i:])
			return b.String()
		}
		next += i
		b.WriteString(s[i:next])
		// At the backslash: decode a \uXXXX escape, else copy the byte and step past it (the
		// following byte is then re-examined on its own merits).
		if next+5 < len(s) && s[next+1] == 'u' {
			if r, width, ok := decodeJSONUnicodeEscape(s[next:]); ok {
				b.WriteRune(r)
				i = next + width
				continue
			}
		}
		// An escaped backslash (\\) is one literal backslash —
		// consume the pair together so a following "uXXXX" is NOT decoded:
		// the string value "<script>" is literal TEXT, not "<script>",
		// and decoding it would make the scanner reject perfectly legal JSON. Odd
		// runs stay correct: "\\<" = literal '\' + real escape → decoded;
		// "\\u003c" = literal '\' + literal "u003c" → preserved verbatim.
		if next+1 < len(s) && s[next+1] == '\\' {
			b.WriteByte(s[next])
			b.WriteByte(s[next+1])
			i = next + 2
			continue
		}
		// An escaped slash (\/) is one literal slash — the only other short escape that maps
		// a PRINTABLE character to a different spelling, so every consumer of the normalized
		// view must see the decoded form: the parser decodes "a\/b" and "a/b" to the same key
		// (last-wins), and a `/`-bearing pattern spelled "<\/script>" must match the scanner
		// that sees "<\/script>" raw bytes.
		if next+1 < len(s) && s[next+1] == '/' {
			b.WriteByte('/')
			i = next + 2
			continue
		}
		// The remaining short escapes decode to the same characters the parser produces:
		// a key spelled "a\nb" and one spelled "a\u000ab" are the SAME key after unescaping,
		// so the duplicate-key comparison must fold them identically — preserving the
		// short-escape spelling here let that pair evade detection (the comparison saw two
		// different byte strings while the parser applied last-wins to one key). For pattern
		// scanning the decoded characters are inert: no dangerous pattern contains a control
		// character or a bare quote, so the decoded view cannot fabricate a match.
		if next+1 < len(s) {
			var decoded byte
			switch s[next+1] {
			case '"':
				decoded = '"'
			case 'n':
				decoded = '\n'
			case 't':
				decoded = '\t'
			case 'r':
				decoded = '\r'
			case 'b':
				decoded = '\b'
			case 'f':
				decoded = '\f'
			}
			if decoded != 0 {
				b.WriteByte(decoded)
				i = next + 2
				continue
			}
		}
		b.WriteByte(s[next])
		i = next + 1
	}
	return b.String()
}

// decodeJSONUnicodeEscape decodes one \uXXXX escape at the start of s, combining a high+low surrogate pair into a single rune.
// It returns the rune, the number of bytes consumed (6, or 12 for a surrogate pair),
// and whether the sequence was a well-formed JSON unicode escape.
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
	// Lone surrogate: decode to utf8.RuneError so it still occupies a rune in the normalized view
	// instead of being silently dropped or passed through.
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
	// Fast path: check for null bytes first (most critical). This runs on the RAW text,
	// before escape normalization: a literal NUL byte is invalid JSON and an injection marker,
	// while an escaped \u0000 inside a string literal is valid JSON that encoding/json accepts —
	// and that this library's own encoder emits — so it must not be conflated with a raw NUL.
	if strings.IndexByte(jsonStr, 0) != -1 {
		return newSecurityError("validate_json_security", "null byte injection detected")
	}

	// SECURITY: normalize \uXXXX and \/ escapes BEFORE the pattern gates and scans so
	// escape-encoded payloads are inspected in their decoded form — otherwise they bypass the
	// pattern check entirely (see normalizeJSONEscapes). The Contains gates keep documents
	// without either escape on a zero-cost path.
	if strings.Contains(jsonStr, `\u`) || strings.Contains(jsonStr, `\/`) {
		jsonStr = normalizeJSONEscapes(jsonStr)
	}

	// Fast path: for small JSON strings, use the original approach
	// For large JSON strings (>4KB), use the rolling-window path — which still
	// covers 100% of bytes (windows overlap; there is no sampling)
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
	// The shortcut is safe only when no caller-registered patterns exist:
	// a numeric-only custom pattern (card numbers, SSNs) contains no letters
	// and would otherwise never be scanned.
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
// The critical-pattern gate runs here too (case-insensitive, no context exemption),
// so small/full-scan documents get the same strict critical verdict as the optimized path
// instead of the window scan's word-boundary exemption.
func (sv *securityValidator) validateJSONSecurityFull(jsonStr string) error {
	if err := sv.checkCriticalPatterns(jsonStr); err != nil {
		return err
	}
	_, err := sv.scanWindowForPatterns(jsonStr, liveGlobalPatterns())
	return err
}

// validateJSONSecurityAfterCritical is validateJSONSecurityFull for the optimized path's
// density-triggered escalation: the critical-pattern gate already ran on this exact document
// at the top of the optimized path,
// so this variant skips the redundant second full-document case-insensitive sweep
// and goes straight to the window scan.
// The small-document and FullSecurityScan entries keep the gate.
func (sv *securityValidator) validateJSONSecurityAfterCritical(jsonStr string) error {
	_, err := sv.scanWindowForPatterns(jsonStr, liveGlobalPatterns())
	return err
}

// validateJSONSecurityOptimized performs optimized security validation for large JSON strings.
//
// Multi-layered approach:
// 1. Full scan of critical patterns (__proto__, constructor, prototype) — always performed
// 2. Indicator character check — skips expensive scanning if no dangerous characters exist
// 3. Suspicious character density check — forces a full scan when high density is detected
// 4. Rolling window scanning with complete coverage — window overlap equals the longest pattern length,
// so there are NO GAPS between windows
// 5. Armed-gate masking net — when a registered pattern is at least one default window long,
// the fused first-hit flags arm one whole-document rescan as belt-and-braces (skipped when disableDefaultPatterns records nothing; that mode keeps a standalone probe pass)
//
// SECURITY NOTE: the DEFAULT (FullSecurityScan=false) already guarantees 100% coverage via the rolling window and is typically FASTER on clean input,
// since the indicator checks can skip scanning entirely. FullSecurityScan=true selects the simpler deterministic single-pass scan of every byte,
// usually slower. For trusted internal data prefer SkipValidation (which still enforces size/depth limits), not this flag.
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
	// The shortcut condition must also cover the GLOBAL registry —
	// a registered pattern built only from non-indicator bytes
	// (e.g. "mu-777") would otherwise be skipped entirely.
	if !sv.hasIndicatorChars(jsonStr) && len(sv.additionalPatterns) == 0 && globalPatternRegistry.size() == 0 {
		return nil
	}

	// SECURITY: Check for suspicious character density - if density is high, force full scan
	// This prevents attackers from hiding malicious code in dense payload sections. The
	// critical gate already ran above on this document, so the escalation skips it (see
	// validateJSONSecurityAfterCritical) instead of re-sweeping the whole text.
	if sv.hasSuspiciousCharacterDensity(jsonStr) {
		return sv.validateJSONSecurityAfterCritical(jsonStr)
	}

	// Rolling window scan with guaranteed 100% coverage
	return sv.scanWithRollingWindow(jsonStr)
}

// checkCriticalPatterns scans for the most dangerous patterns that must never be missed.
// Critical patterns are matched CASE-INSENSITIVELY and accept NO word-boundary exemption —
// a raw occurrence anywhere in the document rejects. Both entry points run this gate first (see validateJSONSecurityFull),
// making the strict verdict size-independent.
func (sv *securityValidator) checkCriticalPatterns(jsonStr string) error {
	for _, cp := range criticalPatterns {
		// IndexIgnoreCase (NOT IsMatchPatternIgnoreCase — that is an equal-length comparator, not
		// a substring search).
		if internal.IndexIgnoreCase(jsonStr, cp.pattern) >= 0 {
			return newSecurityError("validate_json_security", fmt.Sprintf("dangerous pattern: %s", cp.name))
		}
	}
	return nil
}

// enforceReadVerdict is the shared two-phase read-funnel verdict:
// the strict critical gate (case-insensitive, no word-boundary exemption)
// plus the enforced-pattern window scan
// (context-checked occurrences, custom/global patterns included).
// Callers apply their own escape-normalization precondition and relabel the raw scan error for their operation —
// the composition lives HERE so the mutation-result guard, the planted-text checks,
// and the encoded-text scan cannot drift apart (exactly the read-funnel write-path inversion this trio guards against).
func (sv *securityValidator) enforceReadVerdict(text string) error {
	if err := sv.checkCriticalPatterns(text); err != nil {
		return err
	}
	if _, err := sv.scanWindowForPatterns(text, liveGlobalPatterns()); err != nil {
		return err
	}
	return nil
}

// guardMutationResultCritical re-gates a Set-family RESULT document on the read funnel's FULL enforced-pattern verdict —
// the strict critical gate (case-insensitive, no word-boundary exemption)
// plus the enforced-pattern window scan
// (context-checked occurrences, custom/global patterns included, DisableDefaultPatterns honored).
// SECURITY: input validation already rejects any INPUT carrying these patterns,
// so the only way a mutation result can contain one is via the write side — the path, the value,
// or a root replace. Without this gate Set could emit a document the library itself refuses to read back,
// moving the injection vector from the read path (blocked) to the write path (open).
// Scanning the full table closes the residual
// where a value like `<img src=x onerror=...>` passed Set and was then permanently unreadable:
// the verdict here is the read funnel's own two-phase composition
// applied to the same normalized text,
// so parity holds by construction rather than by a hand-mirrored pattern subset.
// Callers honoring SkipValidation must not invoke this guard — SkipValidation is the documented stdlib-exact opt-out —
// while DisableDefaultPatterns keeps critical patterns enforced, matching the input funnel.
//
// The scan runs on escape-NORMALIZED text: the re-encoder passes json.RawMessage payloads and custom Marshaler output through verbatim (syntax-checked only),
// so a value carrying `\u003cscript\u003e` would otherwise slip past this raw-byte scan and then be REJECTED by the read funnel,
// which normalizes first (validateJSONSecurity). Normalizing here gives byte-exact parity with the read gate;
// normalization only decodes, so it can never remove a match the raw scan would have caught.
func (sv *securityValidator) guardMutationResultCritical(op, path, result string) error {
	if strings.Contains(result, "\\u") || strings.Contains(result, `\/`) {
		result = normalizeJSONEscapes(result)
	}
	if err := sv.enforceReadVerdict(result); err != nil {
		return newOperationPathError(op, path, fmt.Sprintf("mutation result contains dangerous pattern: %s", securityPatternDetail(err)), ErrSecurityViolation)
	}
	return nil
}

// securityPatternDetail extracts the "dangerous pattern: <name>" detail
// a pattern-scan error carries, so re-labeling guards (mutation results, planted trees, paths)
// keep naming the matched pattern in their own operation context.
// Non-scan errors fall back to their full text.
func securityPatternDetail(err error) string {
	var je *JsonsError
	if errors.As(err, &je) && strings.HasPrefix(je.Message, "dangerous pattern: ") {
		return je.Message[len("dangerous pattern: "):]
	}
	return err.Error()
}

// maxParsedTreeScanDepth bounds guardParsedTreeCritical's walk. Callers run the planted value through validateDepth first,
// so trees deeper than this are already rejected; the bound keeps the guard safe for any future caller that skips that pre-check.
const maxParsedTreeScanDepth = DefaultMaxNestingDepth

// guardParsedTreeCritical is the tree-level counterpart of guardMutationResultCritical for the FromParsed family: SetFromParsed plants raw Go values into a parsed tree WITHOUT any encode step,
// so the string-result gate never sees them.
// It rejects the read funnel's FULL enforced-pattern set (via checkPlantedText: strict critical gate + context-checked window scan) appearing in map keys or string values —
// the same verdict the result guard applies to re-encoded documents,
// so a tree this API plants can never be marshaled into a document the library refuses to read back.
// Depth-bounded; safe on cyclic-free trees (validateDepth has already rejected cycles at the SetFromParsed boundary).
//
// validateDepth (the boundary gate) accepts ARBITRARY Go shapes via reflection — structs with json tags,
// Marshaler/TextMarshaler implementations, json.RawMessage, non-string-key maps —
// and every one of those emits its text only at ENCODE time, invisible to a map/slice/string walk.
// The default branch therefore encodes such subtrees with the library's own encoder and scans the encoded text,
// keeping the contract holding by construction for every shape the encoder accepts (validateDepthReflect parity).
func (sv *securityValidator) guardParsedTreeCritical(value any, depth int, validated map[nativeContainerID]struct{}) error {
	if depth > maxParsedTreeScanDepth {
		return nil // bounded above by the caller's validateDepth gate
	}
	// Shared (DAG) references: a fully scanned subtree yields the same verdict from any
	// path, so skip the re-walk — without the black set a planted shared value enumerated
	// 2^k DFS paths and hung the FromParsed family on legal, depth-bounded input. A cycle
	// (which validateDepth already rejects at the boundary) would simply re-enter until
	// this depth bound, exactly as before the set existed.
	var id nativeContainerID
	isContainer := false
	switch value.(type) {
	case map[string]any, []any:
		id = nativeContainerIDOf(value)
		isContainer = true
		if _, seen := validated[id]; seen {
			return nil
		}
		if validated == nil {
			// Create BEFORE the child walk: the children must share this set for sibling
			// dedup to work (a set created after the loop would stay local to this frame).
			validated = make(map[nativeContainerID]struct{}, 8)
		}
	}
	switch v := value.(type) {
	case map[string]any:
		for k, val := range v {
			if err := sv.checkPlantedText(k, "planted map key"); err != nil {
				return err
			}
			if err := sv.guardParsedTreeCritical(val, depth+1, validated); err != nil {
				return err
			}
		}
	case []any:
		for _, val := range v {
			if err := sv.guardParsedTreeCritical(val, depth+1, validated); err != nil {
				return err
			}
		}
	case string:
		return sv.checkPlantedText(v, "planted string value")
	case json.Number:
		// Literals are written verbatim at encode time; scan them directly (with the same
		// escape normalization) instead of paying the encode fallback per scalar.
		return sv.scanPlantedEncodedCritical("planted json.Number literal", string(v))
	case Number:
		return sv.scanPlantedEncodedCritical("planted Number literal", string(v))
	case nil, bool,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64:
		// JSON scalars encode to pattern-free text (numbers, bools, null).
	default:
		// Encode-time-text shapes: structs with json tags, Marshaler/TextMarshaler output,
		// json.RawMessage, non-string-key maps. An encode FAILURE is fail-open — the value
		// produces no document through this library either: the fallback encoder below runs
		// at the encoder's MAXIMUM legal MaxDepth (1000), so everything 1..1000 encodes and
		// is scanned here, and only a value that errors under EVERY legal Config fails open
		// (a caller could not emit it via Encode at any depth either).
		// MAINTENANCE INVARIANT: this fail-open is a property of ENCODER behavior, not
		// enforced by construction — the fail-open set widens silently if a future encoder
		// change makes new shapes error here while remaining encodable through the caller
		// funnels. Any encoder change touching error classes must re-verify this branch
		// (TestSetFromParsed_PlantedTreeGuard pins today's marshaler-error/panic arms).
		data, err := encodePlantedSubtree(v)
		if err != nil {
			return nil
		}
		return sv.scanPlantedEncodedCritical("planted encoded value", string(data))
	}
	if isContainer {
		validated[id] = struct{}{}
	}
	return nil
}

// checkPlantedText applies the read funnel's two-phase verdict to a planted map key or string value —
// the tree-level read-funnel parity with guardMutationResultCritical: the strict critical gate (no word-boundary exemption) plus the context-checked enforced-pattern scan,
// so a key or value that passes here can never marshal into a document a later read rejects.
func (sv *securityValidator) checkPlantedText(text, scope string) error {
	if err := sv.enforceReadVerdict(text); err != nil {
		return newSecurityError("set_from_parsed", fmt.Sprintf("%s contains dangerous pattern: %s", scope, securityPatternDetail(err)))
	}
	return nil
}

// scanPlantedEncodedCritical applies the read funnel's two-phase verdict to encoder-produced
// or verbatim-literal text, with the escape normalization the read funnel applies
// (guardMutationResultCritical parity): \uXXXX and \/ escapes are decoded first,
// so a payload hidden behind escapes is caught exactly where a later read would catch it.
// Normalization only decodes, so it can never remove a match the raw scan would have caught.
func (sv *securityValidator) scanPlantedEncodedCritical(scope, text string) error {
	if strings.Contains(text, "\\u") || strings.Contains(text, `\/`) {
		text = normalizeJSONEscapes(text)
	}
	if err := sv.enforceReadVerdict(text); err != nil {
		return newSecurityError("set_from_parsed", fmt.Sprintf("%s contains dangerous pattern: %s", scope, securityPatternDetail(err)))
	}
	return nil
}

// encodePlantedSubtree encodes one non-fast-path planted value with the library's own custom encoder (the same semantics a later Encode applies to it).
// The pool's encoders run at the maximum legal encode depth (1000 — Config.Validate's cap),
// NOT DefaultConfig's 100: a planted struct/Marshaler/RawMessage tree that nests past 100
// but under 1000 is legal for a caller's Encode(Config{MaxDepth: N}) and MUST be scanned —
// a default-depth encoder would fail it and silently skip the pattern scan (fail-open where
// the caller can still produce the document). Only a value failing at 1000 fails open, and
// no legal caller Config can encode that either.
// Panic-safe: a misbehaving Marshaler/TextMarshaler (or any encoder panic) converts to an error,
// which the guard treats as fail-open per the default-branch contract above.
func encodePlantedSubtree(value any) (data []byte, err error) {
	encoder := plantedEncoderPool.Get().(*customEncoder)
	recycle := true
	// Recycle handling runs AFTER the recover net (LIFO): a panicking encode leaves the
	// encoder's buffer in an untrusted state, so it is closed out of the pool instead of
	// recycled; encodeToBytes resets buffer/depth per call, so the clean paths reuse it.
	defer func() {
		if recycle {
			plantedEncoderPool.Put(encoder)
		} else {
			encoder.close()
		}
	}()
	defer func() {
		if r := recover(); r != nil {
			recycle = false
			data, err = nil, fmt.Errorf("json: planted value encoding panic: %v", r)
		}
	}()
	return encoder.encodeToBytes(value)
}

// plantedEncoderPool recycles the per-value encoders of encodePlantedSubtree.
// SetFromParsed walks one default-branch value at a time;
// rebuilding the encoder per value paid a buffer fetch and an allocation
// on every planted struct/RawMessage. MaxDepth is pinned to the encoder cap (1000) —
// see encodePlantedSubtree: the guard must scan everything any legal caller Config
// could encode, and DefaultConfig's 100 would fail-open the 101..1000 band.
var plantedEncoderPool = sync.Pool{
	New: func() any {
		cfg := DefaultConfig()
		cfg.MaxDepth = 1000
		return newCustomEncoder(cfg)
	},
}

// hasIndicatorChars checks if the JSON contains any characters commonly found in dangerous patterns PERFORMANCE: Uses pre-built map for O(1) lookup per character
func (sv *securityValidator) hasIndicatorChars(jsonStr string) bool {
	for i := 0; i < len(jsonStr); i++ {
		if indicatorChars[jsonStr[i]] {
			return true
		}
	}
	return false
}

// scanWithRollingWindow performs a rolling window scan with overlap for guaranteed coverage Ensures no pattern can straddle window boundaries and be missed
func (sv *securityValidator) scanWithRollingWindow(jsonStr string) error {
	jsonLen := len(jsonStr)

	// Add safety margin to the pre-computed max pattern length. SECURITY: the overlap must also
	// cover config-supplied custom patterns (maxCustomPatternLen) — maxDangerousPatternLen only
	// knows the built-in and globally-registered patterns, so a longer custom pattern could
	// otherwise straddle a window boundary and never be fully contained in any window.
	overlapSize := maxDangerousPatternLen() + 8
	if sv.maxCustomPatternLen+8 > overlapSize {
		overlapSize = sv.maxCustomPatternLen + 8
	}

	// Window size tuned for cache efficiency
	windowSize := securityScanWindowSize
	// A registered pattern at least as long as the default window can never fit inside any window
	// (the byte-stride fallback below guarantees coverage only up to window length). Grow
	// the window past the longest pattern by a full default window so the stride
	// (windowSize-overlapSize) stays near the normal ~32KB instead of degenerating
	// to a byte-by-byte sweep.
	if overlapSize >= windowSize {
		windowSize = overlapSize + securityScanWindowSize
	}

	// For smaller JSON, just scan it all
	if jsonLen <= windowSize*2 {
		_, err := sv.scanWindowForPatterns(jsonStr, liveGlobalPatterns())
		return err
	}

	// Snapshot the global registry ONCE per validation pass instead of paying an RLock plus two
	// slice allocations on every window iteration of a large document. A registration landing
	// mid-scan takes effect from the next validation — the pass is not cached, and the store-time
	// generation check already accounts for mid-scan registrations (the next validation rescans
	// with the new set). A per-pass snapshot is contract-equivalent.
	globalPats := liveGlobalPatterns()

	// Rolling window scan with overlap - guarantees 100% coverage.
	// usedByteStride tracks whether the byte-advance fallback below ever
	// fired — the coverage argument for the gate's masking net
	// relies on the normal stride math.
	usedByteStride := false
	// enforcedSeen ORs the per-window first-hit flags of the default branch: windows tile the
	// document and a window flag means some built-in pattern occurs inside it, so the OR is
	// exactly hasEnforcedPatternOccurrence(jsonStr) — the armed gate consumes it instead of a
	// separate full-document probe pass (window errors short-circuit before the gate anyway).
	enforcedSeen := false
	for offset := 0; offset < jsonLen; {
		end := min(offset+windowSize, jsonLen)

		window := jsonStr[offset:end]
		found, err := sv.scanWindowForPatterns(window, globalPats)
		if err != nil {
			return err
		}
		enforcedSeen = enforcedSeen || found

		// Move to next window, but overlap by the max pattern length
		nextOffset := offset + windowSize - overlapSize
		if nextOffset <= offset {
			// Overlap >= window size (a registered pattern of at least securityScanWindowSize).
			// Advance one byte: windows then overlap by windowSize-1, covering every pattern up
			// to securityScanWindowSize. The O(n*window) cost only applies
			// to such pathological patterns.
			nextOffset = offset + 1
			usedByteStride = true
		}
		offset = nextOffset
	}

	// Coverage invariant: with overlapSize = maxPatternLen+8, every pattern occurrence is fully
	// contained in at least one window (a window start s satisfies s > p-windowSize+overlapSize
	// for the largest s <= p, so s+windowSize covers p+overlapSize >= p+patternLen),
	// and window-boundary context checks (idx==0 / end-of-window count as dangerous —
	// isDangerousContextIgnoreCase) are strictly MORE aggressive than the full-string scan.
	// The pass therefore can only re-find what the window pass already found; it survives
	// as a masking net and is armed when a pattern is at least as long as the default window (the
	// window-growth path — the only reachable arming condition: the growth rule above keeps
	// windowSize > overlapSize, so the byte-stride fallback cannot trigger; its branch stays
	// as belt-and-braces if that invariant is ever relaxed). Coverage caveat: the probe covers
	// enforced (built-in) patterns only — custom/global patterns are not probed here
	// and rely on the overlap math alone.
	//
	// PERF (P1-2): the probe is FUSED into the loop above — enforcedSeen is the OR of the same
	// matcher/table's per-window first-hit flags, so it equals hasEnforcedPatternOccurrence
	// without a second full-document sweep. disableDefaultPatterns records no first-hits, so
	// that mode falls back to the standalone probe.
	if usedByteStride || overlapSize >= securityScanWindowSize {
		seen := enforcedSeen
		if sv.disableDefaultPatterns {
			seen = hasEnforcedPatternOccurrence(jsonStr)
		}
		if seen {
			if _, err := sv.scanWindowForPatterns(jsonStr, globalPats); err != nil {
				return err
			}
		}
	}

	return nil
}

// patternHitBufPool recycles the per-window first-hit buffers of the rolling scan.
// Allocating make([]int32, len(dangerousPatterns)) for every window would put
// thousands of allocations on a single large-document validation.
// The built-in pattern table is fixed at init, so pooled lengths always match;
// a mismatched entry (impossible today) falls back to a one-off allocation and is not re-pooled.
var patternHitBufPool = sync.Pool{
	New: func() any {
		s := make([]int32, len(dangerousPatterns))
		return &s
	},
}

// liveGlobalPatterns snapshots the globally-registered dangerous patterns in internal form.
// Read live so RegisterDangerousPattern takes effect for existing processors;
// callers that scan many windows snapshot ONCE per validation pass (see scanWithRollingWindow).
func liveGlobalPatterns() []dangerousPattern {
	globals := globalPatternRegistry.list()
	if len(globals) == 0 {
		return nil
	}
	return toInternalPatterns(globals)
}

// scanWindowForPatterns scans a single window for dangerous patterns and reports whether any BUILT-IN (enforced) pattern recorded a first-hit in the window —
// the same signal hasEnforcedPatternOccurrence computes document-wide,
// fused here so scanWithRollingWindow's armed gate needs no separate full-document probe pass.
// When disableDefaultPatterns is true,
// only critical patterns are scanned (the non-critical HTML/event-handler patterns are skipped) and the reported flag is always false —
// that mode records no first-hits. Critical patterns (__proto__, constructor, prototype) are always enforced.
// The enforcing gate for them is checkCriticalPatterns —
// every caller of this function runs it first over the WHOLE string with no word-boundary exemption,
// so the critical entries in the loops below are unreachable defense-in-depth (a context-DANGEROUS subset of occurrences checkCriticalPatterns already rejected);
// they must stay in case a future change drops the gate.
// globalPats is the caller's snapshot of globally-registered patterns (see liveGlobalPatterns).
func (sv *securityValidator) scanWindowForPatterns(window string, globalPats []dangerousPattern) (enforcedFound bool, err error) {
	if sv.disableDefaultPatterns {
		// Only scan critical patterns when defaults are disabled.
		// All occurrences context-checked (see the reporting
		// loop below) — a benign first hit must not shield a later one.
		for _, cp := range criticalPatterns {
			if idx := fastIndexIgnoreCase(window, cp.pattern); idx != -1 {
				if sv.indexInDangerousContext(window, cp.pattern, idx) >= 0 {
					return false, newSecurityError("validate_json_security", fmt.Sprintf("dangerous pattern: %s", cp.name))
				}
			}
		}
		return false, sv.scanCustomPatterns(window, globalPats)
	}

	// Single-pass scan: record each pattern's FIRST case-insensitive occurrence in one pass over
	// the window (scanWindowPatterns), then run the ordered reporting loop over the recorded
	// positions — same pattern order, same context checks — but the window is scanned once
	// instead of once per pattern.
	//
	// The context check covers EVERY occurrence of the pattern, not only the recorded first one:
	// a benign word-internal first occurrence (the "onerror" inside "myonerrorx") must not shield
	// a later standalone occurrence in the same window. indexInDangerousContext starts
	// at the recorded first position and walks the remaining occurrences; the extra pass is paid
	// only for patterns whose first hit was context-declined, so clean windows keep
	// the single-pass fast path.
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
	found := scanWindowPatterns(window, first)
	for i, dp := range dangerousPatterns {
		idx := int(first[i])
		if idx < 0 {
			continue
		}
		if sv.indexInDangerousContext(window, dp.pattern, idx) >= 0 {
			return true, newSecurityError("validate_json_security", fmt.Sprintf("dangerous pattern: %s", dp.name))
		}
	}
	return found, sv.scanCustomPatterns(window, globalPats)
}

// scanCustomPatterns scans a window for config-supplied and globally-registered dangerous patterns.
// These are enforced in addition to the built-in defaults and remain in effect even when disableDefaultPatterns is set,
// because they are explicitly opted in by the caller.
// Globally registered patterns are read live so RegisterDangerousPattern takes effect for existing processors.
//
// SECURITY: caller-registered patterns block on ANY occurrence — no word-boundary exemption.
// The exemption exists for the built-in KEYWORD patterns
// ("setTimeout(" inside "mySetTimeout(" must not fire);
// a caller pattern like a PAN or SSN digit string preceded by one padding character
// would be silently declined by the same check, defeating the documented
// "blocks on any match regardless of level" contract (interfaces.go).
func (sv *securityValidator) scanCustomPatterns(window string, globalPats []dangerousPattern) error {
	if err := scanPatternSliceAnyMatch(window, sv.additionalPatterns); err != nil {
		return err
	}
	// Global patterns arrive as the caller's snapshot (liveGlobalPatterns);
	// nil means the registry was empty at snapshot time.
	return scanPatternSliceAnyMatch(window, globalPats)
}

// scanPatternSliceAnyMatch scans a window for the given caller-registered patterns,
// blocking on the FIRST case-insensitive occurrence (no context exemption — see scanCustomPatterns).
func scanPatternSliceAnyMatch(window string, patterns []dangerousPattern) error {
	for _, dp := range patterns {
		if fastIndexIgnoreCase(window, dp.pattern) != -1 {
			return newSecurityError("validate_json_security", fmt.Sprintf("dangerous pattern: %s", dp.name))
		}
	}
	return nil
}

// hasSuspiciousCharacterDensity checks if the JSON has abnormally high density of characters commonly used in attack payloads.
// The regional passes enable early-exit detection of attacks concentrated at the start/middle/end;
// a final unconditional whole-document pass (below the regional checks) covers thinly-spread payloads,
// so clean large documents pay all four scans.
func (sv *securityValidator) hasSuspiciousCharacterDensity(jsonStr string) bool {
	jsonLen := len(jsonStr)
	if jsonLen == 0 {
		return false
	}

	// Sample from multiple regions: beginning, middle, and end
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
			// Characters commonly found in XSS/injection payloads — table lookup
			// (see suspiciousDensityTable) instead of seven comparisons per byte.
			count += int(suspiciousDensityTable[jsonStr[i]])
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

	// Also check for distributed suspicious characters across entire string
	// This catches attacks that spread malicious content thinly across the payload
	totalSuspicious, _ := countSuspicious(0, jsonLen)
	overallDensity := float64(totalSuspicious) / float64(jsonLen)

	// Use a lower threshold for overall density since attacks might be spread out
	return overallDensity > securityOverallDensityThreshold
}

// hasEnforcedPatternOccurrence reports whether any enforced dangerous pattern occurs anywhere in jsonStr (case-insensitive).
// It gates the armed second pass of scanWithRollingWindow and runs as one fused,
// first-byte-prefiltered existence pass (scanWindowPatterns with first == nil).
// A plain function: the body never touches validator state.
func hasEnforcedPatternOccurrence(jsonStr string) bool {
	return scanWindowPatterns(jsonStr, nil)
}

// fastIndexIgnoreCase is an optimized case-insensitive search Delegates to shared implementation in internal package
func fastIndexIgnoreCase(s, pattern string) int {
	return internal.IndexIgnoreCase(s, pattern)
}

// isDangerousContextIgnoreCase checks if a pattern match is in a dangerous context (case-insensitive) Handles patterns that start/end with special characters
func (sv *securityValidator) isDangerousContextIgnoreCase(s string, idx, patternLen int) bool {
	// Get the pattern being checked from the window
	if idx+patternLen > len(s) {
		return false
	}

	// Check if the pattern starts with a special delimiter character
	// Patterns like <script, <iframe, etc. start with '<' which is already a delimiter
	// In this case, we don't need to check the character before
	firstChar := s[idx]
	startsWithDelimiter := firstChar == '<' || firstChar == '{' || firstChar == '[' || firstChar == '('

	// Check if the pattern ends with a special delimiter character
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

// indexInDangerousContext returns the index of the first occurrence of pattern in s at or after `from` that sits in a dangerous context,
// or -1.
//
// The pattern gates context-check every occurrence,
// not only the first: a benign word-internal first occurrence (the "onerror" inside "myonerrorx") must not shield later standalone occurrences in the same window.
// This helper walks the occurrences from `from` until one is context-dangerous (or none is).
// It is only reached for patterns that already occurred, so the extra pass costs one window sweep per benignly-occurring pattern,
// not per pattern.
func (sv *securityValidator) indexInDangerousContext(s, pattern string, from int) int {
	n := len(pattern)
	if n == 0 {
		return -1 // unreachable today (callers only pass patterns with a recorded hit); old loop panicked here
	}
	// PERFORMANCE: jump between occurrences via fastIndexIgnoreCase (IndexByte-driven) instead of
	// calling IsMatchPatternIgnoreCase at every byte — the same folded comparator, so the
	// occurrence set is identical; on the armed round-2 whole-document sweep this turned a
	// ~15x-baseline pass into a single existence pass per occurrence run.
	for i := from; i+n <= len(s); {
		idx := fastIndexIgnoreCase(s[i:], pattern)
		if idx < 0 {
			return -1
		}
		pos := i + idx
		if sv.isDangerousContextIgnoreCase(s, pos, n) {
			return pos
		}
		i = pos + 1
	}
	return -1
}

// containsDotDotSegment reports whether any separator-delimited segment of s is exactly "..".
// Segments split on '/' and '\\' — the two spellings traversal-looking JSON paths use. A key
// merely CONTAINING dots ("a..b", a valid RFC 6901 pointer token the parser accepts) is not
// traversal-shaped: JSON paths have no parent addressing, so ".." only matters as a
// looks-like-traversal gate, and segment-exact matching keeps every traversal spelling
// ("../x", "x/..", the bare "..") rejected while un-rejecting dotted literal keys.
func containsDotDotSegment(s string) bool {
	segStart := 0
	for i := 0; i <= len(s); i++ {
		if i < len(s) && s[i] != '/' && s[i] != '\\' {
			continue
		}
		if i-segStart == 2 && s[segStart] == '.' && s[segStart+1] == '.' {
			return true
		}
		segStart = i + 1
	}
	return false
}

// validatePathSecurity validates JSON paths for security issues.
// For file-path validation see containsPathTraversal (file_path_security.go),
// which adds recursive URL decoding and Unicode lookalikes.
func (sv *securityValidator) validatePathSecurity(path string) error {
	// NFC-fold canonically equivalent spellings so the byte-level checks below stay
	// stable across composed/decomposed forms; distinct code points (homoglyphs) are NOT merged.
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

	// Check path traversal patterns on normalized path (segment-exact — see containsDotDotSegment)
	if containsDotDotSegment(normalizedPath) {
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

// isAllASCII checks if a string contains only ASCII characters (< 0x80) PERFORMANCE: Used to skip expensive Unicode normalization for common ASCII-only paths
func isAllASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// containsPercentEncodingBypass checks for URL-encoded path traversal patterns PERFORMANCE: Uses direct string search with case folding instead of generic containsAnyIgnoreCase loop,
// avoiding function call overhead per pattern.
func containsPercentEncodingBypass(s string) bool {
	// Percent-encoded patterns: %2e, %2f, %5c, %00, %252e, %252f
	// Check for '%' presence first as a fast rejection
	idx := strings.IndexByte(s, '%')
	if idx == -1 {
		return false
	}
	// %25 re-encodes '%', so ANY multi-layer encoding goes through it. Decode one round
	// and re-scan: this catches the per-character chains the compact-form check below misses
	// (%25%32%65 decodes to "%2e" → '.'), not just %252e/%252f. Decoding strictly shortens
	// the string, so the recursion terminates; deeper stacks stay covered by the file-path
	// walker's own layered decode (containsPathTraversal). Cost: zero when no %25 is present.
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

// decodeOnePercentRound decodes every %XX escape in s once. Used by containsPercentEncodingBypass's multi-layer re-scan.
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

// containsOverlongEncoding checks for UTF-8 overlong encoding patterns PERFORMANCE: Single-pass scan for %c0/%c1 patterns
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

// validateStructureLimits enforces, in ONE byte-level pass,
// both the nesting-depth invariants and the per-container limits (MaxObjectKeys / MaxArrayElements, duplicate keys).
//
// EQUIVALENCE CONTRACT: behavior is exactly that of running the nesting scan to completion and,
// only when that returned nil, the container scan:
//   - a nesting violation ALWAYS wins, even when a container violation occurs earlier in the text:
//     the walk records the first error of each class and resolves nesting-first at the end,
//     aborting early only on a nesting violation,
//     since after one the container scan would never have run;
//   - within each class the FIRST textual violation wins;
//   - the end-of-scan unbalanced-bracket check belongs to the nesting class and precedes any container error;
//   - inputs below securityNestingValidationThreshold use the lighter nesting discipline (no total-bracket / consecutive-open anomaly checks),
//     and container counting is skipped entirely when no container limit is configured and duplicate-key detection is off.
//
// One deliberate exemption to "exactly like": duplicate-key detection here compares keys AFTER \uXXXX escape normalization (normalizeJSONEscapes),
// so {"a":1,"a":2} is rejected — production is intentionally stricter than a raw-byte comparison,
// which would treat the keys as distinct.
//
// SECURITY: together the two check families close the memory-exhaustion DoS gap —
// depth/bracket anomalies for nested bombs, container caps for flat-but-wide structures ({"k1":1,...,"kN":1} at depth 1 sails past every bracket check).
// Always enforced (including under SkipValidation) because they protect the process itself.
//
// PERFORMANCE: one pass instead of two over the input;
// the string/escape discipline and container bookkeeping are byte-for-byte those of the two-scan reference.
func (sv *securityValidator) validateStructureLimits(jsonStr string) error {
	return scanStructureLimits(internal.StringToBytes(jsonStr), sv.maxNestingDepth, sv.maxObjectKeys, sv.maxArrayElements, sv.detectDuplicateKeys)
}

// scanStructureLimits is the validator-free body of validateStructureLimits,
// shared with the merge entry points' essential floor (validateEssentialLimits).
// The scan reads its input as read-only bytes: string callers hand a zero-copy view
// (internal.StringToBytes), byte callers (validateEssentialLimitsBytes) pass their buffer directly.
//
// TWIN: file.go's checkLineStructureLimits (the JSONL line gate) drives the same
// internal.JSONScanState machine and shares the string-body bulk-skip
// (JSONScanLocateStringBodyEnd), but keeps its own packed-stack container bookkeeping —
// and a KNOWN error-priority divergence: a container violation earlier in the text wins
// THERE, while here a later nesting violation always wins (see the priority contract
// above). An escape/counter fix here must be mirrored there (and vice versa).
func scanStructureLimits(jsonStr []byte, maxNestingDepth, maxObjectKeys, maxArrayElements int, detectDuplicateKeys bool) error {
	maxCheckDepth := maxNestingDepth
	if maxCheckDepth <= 0 {
		// DELIBERATELY 100, not DefaultMaxNestingDepth (200): this is the merge funnels'
		// essential DoS floor for a caller that passed an unset depth, an independent contract
		// pinned by TestStructureLimits ("zero-depth-defaults-to-100") — do not unify it
		// with the decode default.
		maxCheckDepth = 100
	}
	large := len(jsonStr) >= securityNestingValidationThreshold
	checkContainers := maxObjectKeys > 0 || maxArrayElements > 0 || detectDuplicateKeys
	detectDup := detectDuplicateKeys

	totalBrackets := 0
	consecutiveOpens := 0
	var stack []containerFrame
	if checkContainers {
		stack = make([]containerFrame, 0, 32)
	}
	// First container-class violation (kept when no nesting violation shadows it). Nesting-class
	// violations return immediately (abort semantics).
	var containerErr error

	// The string/escape/depth state machine lives in internal.JSONScanState, shared
	// with file.go's checkLineStructureLimits; this loop drives its TABLE form
	// (internal.JSONScanStepTable — build-time equivalence to Step is pinned by
	// internal.TestJSONScanTablesMatchStep) and keeps only its own accounting, keyed off
	// the scanner's events. depth mirrors sc.Depth(): incremented/decremented on the
	// ContainerOpen/Close events exactly where Step would have done it.
	phase := internal.JSONScanPhaseInitial
	depth := 0
	for i := 0; i < len(jsonStr); i++ {
		c := jsonStr[i]
		ev, next := internal.JSONScanStepTable(phase, c)
		phase = next

		switch ev {
		case internal.JSONScanStringSkip:
			// Consumed by a prior in-string escape, or the in-string backslash:
			// no accounting — string content, not structure.

		case internal.JSONScanInString:
			if large {
				consecutiveOpens = 0 // deliberate divergence from the nesting-scan reference: any in-string byte resets the run (a string bracket run is not structural nesting);
				// the EQUIVALENCE contract above still holds for the hard caps
			}

		case internal.JSONScanStringClose:
			// Duplicate-key check: a string just closed in key position of an object frame.
			// Containers cannot open inside a string, so the frame seen here is the one
			// that was on top when the key opened. Keys containing escape sequences
			// are normalized before comparison — raw-byte comparison would let {"a":1,"a":2} sail
			// through detection while the parse still applies last-wins, bypassing this opt-in
			// check with the cheapest obfuscation available. Escape-free keys (the common case)
			// skip the normalizer entirely.
			if detectDup && len(stack) > 0 {
				top := &stack[len(stack)-1]
				if !top.isArray && top.keyStart >= 0 {
					key := jsonStr[top.keyStart:i]
					top.keyStart = -1
					if bytes.IndexByte(key, '\\') >= 0 {
						// Escaped key: decode to the parser's spelling (a fresh string copy —
						// the only retained bytes in the scan, and escape keys are the minority).
						key = internal.StringToBytes(normalizeJSONEscapes(string(key)))
					}
					if top.keySet == nil {
						top.keySet = make(map[string]struct{}, 8)
					}
					// PERF: string(key) in a map LOOKUP is compiler-lowered to a non-allocating
					// comparison; the insert below copies once per unique key (the pre-bytes port
					// shared the validated document string instead — this per-key copy is the
					// bytes-native cost of the opt-in duplicate-key check).
					if _, dup := top.keySet[string(key)]; dup {
						if containerErr == nil {
							// Display cap only — detection compares the full
							// key, not this truncation.
							containerErr = newOperationError("validate_container_counts",
								fmt.Sprintf("duplicate object key %q", truncateString(string(key), errDisplayMaxLen)), ErrDuplicateKey)
						}
					} else if !top.countExceeded {
						// M-4: skip inserts once the frame breached its cap — keySet stays
						// bounded by ~maxObjectKeys during the scan instead of growing with
						// the document. The LOOKUP above still runs, so duplicates of
						// pre-breach keys keep being detected; only a duplicate of a
						// post-breach key (never inserted) degrades to the close-time count
						// error — still a rejection, fail-closed.
						top.keySet[string(key)] = struct{}{}
					}
				}
			}

		case internal.JSONScanQuoteOpen:
			if checkContainers {
				if n := len(stack); n > 0 {
					top := &stack[n-1]
					// In an object, a string opening while expecting a child is a KEY (a value
					// string only follows ':', which clears expectingChild). Array strings
					// are values — not tracked.
					if detectDup && !top.isArray && top.expectingChild {
						top.keyStart = i + 1
					}
					if top.expectingChild {
						noteValueStartBounded(stack, maxObjectKeys, maxArrayElements)
					}
				}
			}
			// PERFORMANCE: bulk-skip the string body — most bytes of real JSON are string content
			// with no structural role, and stepping the state machine per byte dominated
			// large-document validation. IndexByte locates the closing quote (or the first
			// escape) at memmove speed. Equivalence: the skipped bytes only produce
			// JSONScanInString events, whose sole effect here is the large-mode consecutiveOpens
			// reset — applied once per skipped run of >= 1 in-string byte. A backslash
			// before the closing quote re-enters the per-byte walk on the backslash itself,
			// so escape pairs and escaped quotes keep their exact semantics; no closing quote
			// keeps the per-byte walk.
			// PERFORMANCE: the first 16 body bytes are probed inline first — typical JSON
			// keys/values are short, and two memchr CALLS per 5-byte string cost more than
			// the per-byte table walk they replace. Only longer bodies pay the IndexByte path.
			body := jsonStr[i+1:]
			if land, handled := probeShortStringBody(internal.BytesToString(body)); handled {
				if large && land >= 1 {
					consecutiveOpens = 0
				}
				i += land // loop's i++ lands on the closing quote (hitQuote) or the escape backslash
			} else if land := internal.JSONScanLocateStringBodyEnd(body); land >= 0 {
				if large && land >= 1 {
					consecutiveOpens = 0
				}
				i += land // loop's i++ lands on the backslash or the closing quote
			}

		case internal.JSONScanContainerOpen:
			depth++ // mirrors Step's depth increment before the event returns
			if large {
				totalBrackets++
				consecutiveOpens++
				// SECURITY: too many consecutive opens (potential attack) —
				// checked before depth, matching the nesting-scan order.
				if consecutiveOpens > securityMaxConsecutiveOpens {
					return newOperationError("validate_nesting_depth",
						fmt.Sprintf("too many consecutive opening brackets at position %d", i), ErrDepthLimit)
				}
			}
			if depth > maxCheckDepth {
				return newOperationError("validate_nesting_depth",
					fmt.Sprintf("nesting depth %d exceeds maximum %d", depth, maxCheckDepth), ErrDepthLimit)
			}
			if large && totalBrackets > securityMaxTotalBrackets {
				return newOperationError("validate_nesting_depth",
					fmt.Sprintf("total bracket count %d exceeds maximum %d", totalBrackets, securityMaxTotalBrackets), ErrDepthLimit)
			}
			if checkContainers {
				// A container open is itself a value start in its parent...
				if n := len(stack); n > 0 && stack[n-1].expectingChild {
					noteValueStartBounded(stack, maxObjectKeys, maxArrayElements)
				}
				// ...then descend into the new container.
				stack = append(stack, containerFrame{
					isArray:        c == '[',
					expectingChild: true,
					keyStart:       -1,
				})
			}

		case internal.JSONScanContainerClose:
			depth-- // mirrors Step's depth decrement before the event returns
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
			// Outside a string a backslash is meaningless to the nesting scan (and never resets
			// consecutiveOpens — the nesting scan handles it as a matched case, not the default),
			// but the container scan counts it as the leading byte of a primitive value.
			if checkContainers {
				if n := len(stack); n > 0 && stack[n-1].expectingChild {
					noteValueStartBounded(stack, maxObjectKeys, maxArrayElements)
				}
			}

		case internal.JSONScanComma:
			if large {
				consecutiveOpens = 0 // default case of the nesting scan
			}
			if checkContainers && len(stack) > 0 {
				stack[len(stack)-1].expectingChild = true
			}

		case internal.JSONScanColon:
			// Object key/value separator. The key was already counted as a value start; nothing
			// to do. (A ':' outside an object is malformed JSON and is rejected
			// by the parser downstream.)
			if large {
				consecutiveOpens = 0 // default case of the nesting scan
			}

		default: // internal.JSONScanOther
			if large {
				consecutiveOpens = 0 // Reset on non-bracket character
			}
			// Whitespace is structural; any other byte is the leading byte of a primitive value
			// (digit, '-', 't'/'f'/'n', etc.).
			if checkContainers && !isSpace(c) {
				if n := len(stack); n > 0 && stack[n-1].expectingChild {
					noteValueStartBounded(stack, maxObjectKeys, maxArrayElements)
				}
			}
		}
	}

	// SECURITY: unbalanced brackets — end-of-scan check of the nesting class; precedes
	// any container error (the container scan never ran when nesting failed).
	if depth != 0 {
		return newOperationError("validate_nesting_depth",
			"unbalanced brackets in JSON structure", ErrInvalidJSON)
	}
	return containerErr
}

// shortStringBodyProbeLen is the inline probe span of probeShortStringBody: string bodies at or under this length never pay the memchr call pair,
// and the leftmost quote/backslash inside the span decides the landing.
const shortStringBodyProbeLen = 16

// probeShortStringBody scans the first shortStringBodyProbeLen bytes of a string body (the bytes after an opening quote) for the walker's next landing point.
// Returns (land, handled):
//   - a quote with no earlier backslash in the span: (q, true) — the caller lands on the closing quote (the next table step is a StringClose event);
//   - a backslash earlier than any quote: (bs, true) —
//     the caller lands on the backslash so the escape discipline stays per-byte (the next table step is a Skip event into the escaped phase);
//   - neither byte within the span: (0, false) — the caller falls back to the bulk IndexByte path (the quote may lie beyond the span).
//
// Equivalence with the bulk path's (quote-then-backslash-within-prefix) search: the probe scans left to right,
// so the leftmost of the two special bytes wins — the same byte the bulk path lands on;
// quote and escape landings advance i identically and the table step classifies the landed byte,
// so the caller needs no quote/escape flag. Landing offsets are body-relative;
// the caller's loop increment consumes one more byte, exactly as with the bulk path.
func probeShortStringBody(body string) (land int, handled bool) {
	lim := len(body)
	if lim > shortStringBodyProbeLen {
		lim = shortStringBodyProbeLen
	}
	for k := 0; k < lim; k++ {
		switch body[k] {
		case '"', '\\':
			return k, true
		}
	}
	return 0, false
}

// containerFrame tracks one open container (object or array) during the structural scan performed by scanStructureLimits.
type containerFrame struct {
	isArray        bool
	count          int  // direct children (keys or elements) seen so far
	expectingChild bool // true after '{', '[', or ',': the next value is a new child
	// countExceeded is set when count first exceeds the frame's per-container cap (noteValueStartBounded).
	// It gates keySet inserts only —
	// the duplicate-key LOOKUP keeps running (duplicates of pre-breach keys are still found) and the verdict itself stays at container close,
	// so error identity and message are unchanged. Capping inserts bounds scan-time memory for flat-but-wide objects instead of letting keySet grow with the document.
	countExceeded bool
	// Duplicate-key detection (Config.DetectDuplicateKeys): for an object frame,
	// keyStart >= 0 marks a key string currently being scanned (set when '"' opens a string in key position,
	// i.e. while expectingChild) and keySet holds the keys already closed in this object. Unused for array frames and when detection is off.
	keyStart int
	keySet   map[string]struct{}
}

// noteValueStartBounded is noteValueStart plus per-container breach marking: when the increment first exceeds the frame's cap,
// the frame's countExceeded flag latches and stops further keySet inserts (scan-time memory cap for DetectDuplicateKeys).
// Verdicts are untouched — the container-close check still produces the error with the final count,
// keeping verdict and message identical to the unbounded scan.
func noteValueStartBounded(stack []containerFrame, maxObjectKeys, maxArrayElements int) {
	if len(stack) == 0 {
		return
	}
	top := &stack[len(stack)-1]
	if !top.expectingChild {
		return
	}
	top.count++
	top.expectingChild = false
	if top.countExceeded {
		return
	}
	if top.isArray {
		if maxArrayElements > 0 && top.count > maxArrayElements {
			top.countExceeded = true
		}
	} else if maxObjectKeys > 0 && top.count > maxObjectKeys {
		top.countExceeded = true
	}
}

func isValidJSONPrimitive(s string) bool {
	return internal.IsValidJSONPrimitive(s)
}

// ============================================================================
// SENSITIVE DATA DETECTION
// Methods for detecting sensitive information in cache values
// ============================================================================

// containsSensitiveData checks if the result contains sensitive information SECURITY: Uses recursive detection with depth limit to prevent DoS Uses internal.MaxSensitiveDataDepth for unified limits.
// Depth beyond MaxSensitiveDataDepth and large-array sampling blind spots both read as "not sensitive" —
// the consequence is only that a sensitive result may enter the Processor result cache (no information leaves the process),
// never a false "safe" verdict on input validation.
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

	// For slices, recursively check elements using head/tail/sampling strategy. SECURITY: Checks
	// first 100, last 50, and uniform samples in between. Full scan for arrays up to 500 elements
	// to minimize blind spots. Performance is bounded: arrays > 500 sample at most 100 + 20 + 50
	// = 170 elements.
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

// containsSensitivePatterns checks if a string contains sensitive patterns from the extended sensitive-data pattern list.
// PERFORMANCE: uses the package-level sensitivePatterns slice to avoid per-call allocation.
//
// Skips the strings.ToLower copy — and its heap allocation —
// when the input is already all-lowercase ASCII (the dominant shape of JSON keys and values).
// Any uppercase or non-ASCII byte takes the ToLower path; the match set stays identical,
// byte for byte, to an unconditional ToLower (ToLower maps a few non-ASCII runes to ASCII letters,
// so non-ASCII cannot use the fast path).
func (sv *securityValidator) containsSensitivePatterns(s string) bool {
	// No pattern shorter than minSensitivePatternLen can occur in a shorter
	// string — skip the whole scan for tiny keys/values.
	if len(s) < minSensitivePatternLen {
		return false
	}
	if !isLowercaseASCII(s) {
		s = strings.ToLower(s)
	}
	// Single pass with first-byte buckets: one walk over s replaces one strings.Contains scan
	// per pattern (~55 on the default set). The inline second-byte compare rejects first-byte
	// coincidences before the exact comparison; candidates surviving both checks are compared
	// verbatim against the (already lowercase) input, so the accepted set is exactly
	// that of a per-pattern Contains loop.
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

// isLowercaseASCII reports whether every byte of s is ASCII and none is an uppercase letter —
// exactly the inputs for which ToLower(s) == s, letting containsSensitivePatterns search s directly without the lowercased copy.
func isLowercaseASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 0x80 {
			return false
		}
	}
	return true
}
