package json

import (
	"errors"
	"maps"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cybergodev/json/internal"
)

// Configuration constants with optimized defaults for production workloads.
const (
	// Cache Sizes - Balanced for performance and memory (internal)
	defaultCacheSize = 128

	// DefaultMaxJSONSize is the maximum allowed JSON input size (100MB). JSON documents larger than this are rejected with ErrSizeLimit.
	// Config.MaxJSONSize can TIGHTEN this limit; values above it are down-clamped back to this default during Validate —
	// it is a ceiling, not an adjustable knob.
	DefaultMaxJSONSize = 100 * 1024 * 1024

	// DefaultMaxNestingDepth is the maximum allowed JSON nesting depth (200). Deeply nested JSON may indicate malicious input.
	// Adjust via Config.MaxNestingDepthSecurity if needed. Aliases internal.MaxNestingDepth so the two policies cannot silently diverge.
	DefaultMaxNestingDepth = internal.MaxNestingDepth

	// DefaultMaxDepth is the default ENCODING nesting depth (100); the decoding/validation cap is DefaultMaxNestingDepth (200) —
	// see Config.MaxDepth's round-trip asymmetry note. Aligns with the internal path-parse depth cap (MaxPathParseDepth) so that path-derived allocations stay bounded.
	DefaultMaxDepth = 100

	// maxArrayExtension is the largest array length that Set/CreatePaths may allocate in a single extension (e.g. Set(`{"a":[]}`,
	// "a/99999999", v)). SECURITY/STABILITY: bounds memory amplification from user-supplied indices on paths that bypass full validation (SkipValidation,
	// *FromParsed). Aliases internal.MaxArrayIndex so the two policies cannot silently diverge.
	maxArrayExtension = internal.MaxArrayIndex

	// maxArrayCreateBudget is the shared per-operation create-path budget: maxArrayExtension
	// plus ONE element of slack for the index→length conversion (requiredLen = index+1 —
	// extending to index maxArrayExtension on an EMPTY array charges maxArrayExtension+1 new
	// elements and is per-site legal, so sizing the budget at exactly maxArrayExtension made
	// the verdict length-dependent: a[1000000] failed on `{"a":[]}` but succeeded on `{"a":[1]}`).
	// The aggregate fan-out protection is unchanged: a second maxArrayExtension-sized charge
	// still exceeds this budget, so wildcard/multi-extension operations remain rejected.
	maxArrayCreateBudget = maxArrayExtension + 1

	// DefaultMaxConcurrency is the maximum concurrent operations (50). Limits parallel operations to prevent resource exhaustion.
	// Adjust via Config.MaxConcurrency for high-throughput scenarios.
	DefaultMaxConcurrency = 50

	// maxConcurrencyCeiling is the upper clamp Validate applies to MaxConcurrency.
	// Config-taking constructors that bypass Validate (e.g. NewParallelIterator) must apply the same clamp —
	// an unclamped ceiling would let a large MaxConcurrency spawn unbounded goroutines.
	maxConcurrencyCeiling = 200

	// DefaultMaxObjectKeys is the maximum number of keys in an object (100000).
	// Objects with more keys are rejected to prevent memory exhaustion.
	DefaultMaxObjectKeys = 100000

	// DefaultMaxArrayElements is the maximum number of elements in an array (100000).
	// Arrays with more elements are rejected to prevent memory exhaustion.
	DefaultMaxArrayElements = 100000

	// DefaultMaxBatchSize is the DEFAULT batch-size cap (2000) applied when MaxBatchSize is
	// unset; Validate accepts explicit values up to 10000 (larger clamp down to 10000), so
	// 2000 is a default, not a hard maximum.
	DefaultMaxBatchSize = 2000

	// DefaultParallelThreshold is the threshold for parallel processing (10). Operations below this count use sequential processing.
	DefaultParallelThreshold = 10

	// Timing and Intervals - Optimized for responsiveness (internal)
	slowOperationThreshold = 100 * time.Millisecond

	// Processor lifecycle timeouts (internal)
	closeOperationTimeout = 5 * time.Second // Timeout waiting for active operations during Close()

	// maxPathLength is the maximum allowed path string length. Paths longer than this are rejected for security reasons.
	maxPathLength = internal.MaxPathLength

	// DefaultCacheTTL is the default cache entry time-to-live (5 minutes). Cached values expire after this duration.
	// Adjust via Config.CacheTTL if needed.
	DefaultCacheTTL = 5 * time.Minute

	// Validation constants (internal)
	validationBOMPrefix = "\uFEFF" // UTF-8 BOM prefix whose presence is rejected (not stripped)
)

// DefaultConfig returns the default configuration.
// Creates a new instance each time to allow modifications without affecting other callers.
func DefaultConfig() Config {
	return Config{
		// Cache Settings
		MaxCacheSize: defaultCacheSize,
		CacheTTL:     DefaultCacheTTL,
		EnableCache:  true,
		CacheResults: true,

		// CacheSharedResults defaults to false: cache-hit reads return an independent deep copy
		// so callers can freely mutate results.
		CacheSharedResults: false,

		// Size Limits
		MaxJSONSize:  DefaultMaxJSONSize,
		MaxBatchSize: DefaultMaxBatchSize,

		// Security Limits
		MaxNestingDepthSecurity: DefaultMaxNestingDepth,
		MaxObjectKeys:           DefaultMaxObjectKeys,
		MaxArrayElements:        DefaultMaxArrayElements,
		FullSecurityScan:        false,

		// Concurrency
		MaxConcurrency:         DefaultMaxConcurrency,
		ParallelThreshold:      DefaultParallelThreshold,
		MaxOperationsPerSecond: 0, // rate limit disabled by default

		// Processing Options
		CreatePaths:     true,
		CleanupNulls:    false,
		CompactArrays:   false,
		ContinueOnError: false,

		// Input/Output Options
		PreserveNumbers: false,
		SkipValidation:  false,

		// Encoding Options
		Pretty:          false,
		Indent:          "  ",
		Prefix:          "",
		EscapeHTML:      true,
		SortKeys:        false,
		MaxDepth:        DefaultMaxDepth,
		DisallowUnknown: false,
		FloatPrecision:  -1,
		FloatTruncate:   false,
		DisableEscaping: false,
		EscapeUnicode:   false,
		EscapeSlash:     false,
		EscapeNewlines:  true,
		EscapeTabs:      true,
		IncludeNulls:    true,
		CustomEscapes:   nil,

		// Observability
		EnableMetrics: false,

		// Large File Processing
		MaxMemory:  100 * 1024 * 1024, // 100MB max
		BufferSize: 64 * 1024,         // 64KB buffer

		// JSONL (JSON Lines) Configuration
		JSONLBufferSize:    64 * 1024,         // 64KB buffer
		JSONLMaxLineSize:   1024 * 1024,       // 1MB max line
		JSONLSkipComments:  false,             // Don't skip comments by default
		JSONLContinueOnErr: false,             // Stop on errors by default
		JSONLWorkers:       4,                 // 4 parallel workers
		JSONLChunkSize:     1000,              // 1000 lines per chunk
		JSONLMaxMemory:     100 * 1024 * 1024, // 100MB max memory

		// Merge Options
		MergeMode: MergeUnion, // Default: union merge
	}
}

// cachedDefaultConfigValue is a package-level cached default config value.
// PERFORMANCE: Avoids DefaultConfig() allocation when no config is provided. This is a value type;
// callers receive a copy and should not mutate the original.
var cachedDefaultConfigValue = DefaultConfig()

// getConfigOrDefault extracts configuration from variadic parameter. Internal helper to reduce code duplication across the codebase.
// Returns the first config if provided, otherwise returns a cached default.
// PERFORMANCE: Uses cached value to avoid repeated DefaultConfig() allocation.
func getConfigOrDefault(cfg ...Config) Config {
	if len(cfg) > 0 {
		return cfg[0]
	}
	return cachedDefaultConfigValue
}

// Clone creates a copy of the configuration. Performs a deep copy of reference types (maps, slices).
// Returns a pointer to avoid unnecessary copying of the large Config struct.
//
// NOTE: Interface fields (CustomPathParser) are shallow-copied, as they typically contain stateless or singleton implementations.
// AdditionalDangerousPatterns, AllowedFileDirs, and Hooks are deep-copied as they may be modified independently.
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	clone := *c

	// Deep copy CustomEscapes map
	if c.CustomEscapes != nil {
		clone.CustomEscapes = make(map[rune]string, len(c.CustomEscapes))
		maps.Copy(clone.CustomEscapes, c.CustomEscapes)
	}

	// Deep copy AdditionalDangerousPatterns slice
	if c.AdditionalDangerousPatterns != nil {
		clone.AdditionalDangerousPatterns = make([]DangerousPattern, len(c.AdditionalDangerousPatterns))
		copy(clone.AdditionalDangerousPatterns, c.AdditionalDangerousPatterns)
	}

	// Deep copy AllowedFileDirs slice (this field gates file access, so the clone must not share
	// the original's backing array).
	if c.AllowedFileDirs != nil {
		clone.AllowedFileDirs = make([]string, len(c.AllowedFileDirs))
		copy(clone.AllowedFileDirs, c.AllowedFileDirs)
	}

	// Deep copy Hooks slice
	if c.Hooks != nil {
		clone.Hooks = make([]Hook, len(c.Hooks))
		copy(clone.Hooks, c.Hooks)
	}

	return &clone
}

// Validate validates the configuration and applies corrections in place —
// the receiver is mutated: invalid values are silently clamped to valid ranges. Returns nil after corrections are applied;
// use ValidateWithWarnings for visibility into what changed. The only error return is a nil receiver.
func (c *Config) Validate() error {
	if c == nil {
		return errors.New("config cannot be nil")
	}

	c.ValidateWithWarnings()
	return nil
}

// ConfigWarning represents a configuration modification made during validation.
type ConfigWarning struct {
	// Field is the name of the config field that was adjusted.
	Field string
	// OldValue is the value before adjustment (may be nil for invalid values).
	OldValue any
	// NewValue is the adjusted value now in effect.
	NewValue any
	// Reason explains why the value was adjusted.
	Reason string
}

// ValidateWithWarnings validates the configuration and returns warnings for any modifications made.
// This is useful for debugging configuration issues or informing users about automatic adjustments.
//
// The acceptance-limit fields (MaxJSONSize, MaxObjectKeys, MaxArrayElements, MaxBatchSize, MaxNestingDepthSecurity) treat 0 as "unset → default";
// other size/buffer knobs keep the clamp-to-minimum semantics. See docs/MIGRATION.md §5.
//
// Example:
//
//	cfg := json.DefaultConfig()
//	cfg.MaxJSONSize = -1 // Invalid value
//	warnings := cfg.ValidateWithWarnings()
//	for _, w := range warnings {
//	 fmt.Printf("%s: %s\n", w.Field, w.Reason)
//	}
func (c *Config) ValidateWithWarnings() []ConfigWarning {
	if c == nil {
		return []ConfigWarning{{Field: "Config", Reason: "config cannot be nil"}}
	}

	var warnings []ConfigWarning
	// record feeds the shared checkClamp/checkDefault helpers below (one closure instead
	// of four type-paired copies of the same append logic).
	record := func(w ConfigWarning) { warnings = append(warnings, w) }

	// Size and depth limits. The five LIVE acceptance limits treat 0 (unset) as "use
	// the default"; buffer knobs below keep the minimum-clamp (smaller is safer for resources).
	// Ceiling = the Default* constant itself (not a re-typed literal): the constants alias
	// internal policy (DefaultMaxNestingDepth aliases internal.MaxNestingDepth), so a policy
	// change moves the acceptance ceiling with it instead of leaving a silently stale literal.
	checkDefault(&c.MaxJSONSize, DefaultMaxJSONSize, DefaultMaxJSONSize, "MaxJSONSize", record)
	checkDefault(&c.MaxNestingDepthSecurity, DefaultMaxNestingDepth, DefaultMaxNestingDepth, "MaxNestingDepthSecurity", record)

	// MaxConcurrency <= 0 means "use the default (50)", not the minimum (1). Zero is the struct
	// zero value, so the default is the friendly interpretation; explicit [1,200] values
	// and the >200 clamp apply as-is.
	if c.MaxConcurrency <= 0 {
		warnings = append(warnings, ConfigWarning{
			Field:    "MaxConcurrency",
			OldValue: c.MaxConcurrency,
			NewValue: DefaultMaxConcurrency,
			Reason:   "value was invalid, set to default",
		})
		c.MaxConcurrency = DefaultMaxConcurrency
	} else if c.MaxConcurrency > maxConcurrencyCeiling {
		warnings = append(warnings, ConfigWarning{
			Field:    "MaxConcurrency",
			OldValue: c.MaxConcurrency,
			NewValue: maxConcurrencyCeiling,
			Reason:   "value exceeded maximum",
		})
		c.MaxConcurrency = maxConcurrencyCeiling
	}

	checkClamp(&c.ParallelThreshold, 1, 50, "ParallelThreshold", record)

	// Rate-limit wiring. 0 (the default) stays 0 = disabled;
	// negative is invalid → disabled; the 1,000,000 cap keeps checkRateLimit's
	// int64(time.Second)/window divisor comfortably away from zero.
	if c.MaxOperationsPerSecond < 0 || c.MaxOperationsPerSecond > 1000000 {
		original := c.MaxOperationsPerSecond
		if original < 0 {
			c.MaxOperationsPerSecond = 0
		} else {
			c.MaxOperationsPerSecond = 1000000
		}
		warnings = append(warnings, ConfigWarning{
			Field:    "MaxOperationsPerSecond",
			OldValue: original,
			NewValue: c.MaxOperationsPerSecond,
			Reason:   "value out of valid range [0, 1000000]",
		})
	}

	// Security limits (ceiling = the Default* constant, same single-source rule as above)
	checkDefault(&c.MaxObjectKeys, DefaultMaxObjectKeys, DefaultMaxObjectKeys, "MaxObjectKeys", record)
	checkDefault(&c.MaxArrayElements, DefaultMaxArrayElements, DefaultMaxArrayElements, "MaxArrayElements", record)

	// Cache settings SEMANTIC: MaxCacheSize uses a < 0 check because 0 is valid: EnableCache
	// is the on/off switch, and with it on a zero MaxCacheSize keeps a minimal default-sized
	// cache (hand-built Configs like Config{EnableCache: true} rely on this). Only a negative
	// value forces EnableCache=false.
	if c.MaxCacheSize < 0 {
		warnings = append(warnings, ConfigWarning{
			Field:    "MaxCacheSize",
			OldValue: c.MaxCacheSize,
			NewValue: 0,
			Reason:   "negative cache size is invalid, disabled caching",
		})
		c.MaxCacheSize = 0
		c.EnableCache = false
	} else if c.MaxCacheSize > 2000 {
		warnings = append(warnings, ConfigWarning{
			Field:    "MaxCacheSize",
			OldValue: c.MaxCacheSize,
			NewValue: 2000,
			Reason:   "cache size exceeded maximum",
		})
		c.MaxCacheSize = 2000
	}

	// SEMANTIC: CacheTTL uses <= 0 check because 0 duration has no meaning
	// A zero TTL would mean "immediately expire" which is not useful
	if c.CacheTTL <= 0 {
		warnings = append(warnings, ConfigWarning{
			Field:    "CacheTTL",
			OldValue: c.CacheTTL,
			NewValue: DefaultCacheTTL,
			Reason:   "invalid TTL, set to default",
		})
		c.CacheTTL = DefaultCacheTTL
	}

	// Encoding options MaxDepth=0 falls back to the package encoding cap (MaxNestingDepth, 200)
	// like the fast encoder; positive values set a hard cap; negative is invalid
	if c.MaxDepth < 0 || c.MaxDepth > 1000 {
		warnings = append(warnings, ConfigWarning{
			Field:    "MaxDepth",
			OldValue: c.MaxDepth,
			NewValue: DefaultMaxDepth,
			Reason:   "value out of valid range [0, 1000]",
		})
		c.MaxDepth = DefaultMaxDepth
	}
	// SEMANTIC: FloatPrecision uses -1 as sentinel for "default precision"
	// Range [-1, 15] where -1=auto, 0-15=explicit precision
	if c.FloatPrecision < -1 || c.FloatPrecision > 15 {
		warnings = append(warnings, ConfigWarning{
			Field:    "FloatPrecision",
			OldValue: c.FloatPrecision,
			NewValue: -1,
			Reason:   "value out of valid range [-1, 15]",
		})
		c.FloatPrecision = -1
	}

	// Batch size limits
	checkDefault(&c.MaxBatchSize, DefaultMaxBatchSize, 10000, "MaxBatchSize", record)

	// Large file processing limits
	checkClamp(&c.MaxMemory, 10*1024*1024, 1024*1024*1024, "MaxMemory", record)
	checkClamp(&c.BufferSize, 4*1024, 1024*1024, "BufferSize", record)

	// JSONL configuration limits
	checkClamp(&c.JSONLBufferSize, 4*1024, 1024*1024, "JSONLBufferSize", record)
	checkClamp(&c.JSONLMaxLineSize, 1024, 100*1024*1024, "JSONLMaxLineSize", record)
	checkClamp(&c.JSONLWorkers, 1, 64, "JSONLWorkers", record)
	checkClamp(&c.JSONLChunkSize, 100, 10000, "JSONLChunkSize", record)
	checkClamp(&c.JSONLMaxMemory, 10*1024*1024, 1<<40, "JSONLMaxMemory", record)

	// File access allowlist: entries must be absolute so the restriction cannot silently shift
	// with the working directory. Relative entries are resolved to absolute (with a warning)
	// rather than dropped — dropping would widen the allowlist. Empty entries are removed.
	if len(c.AllowedFileDirs) > 0 {
		cleaned := make([]string, 0, len(c.AllowedFileDirs))
		for _, dir := range c.AllowedFileDirs {
			if dir == "" {
				warnings = append(warnings, ConfigWarning{
					Field:  "AllowedFileDirs",
					Reason: "empty entry dropped",
				})
				continue
			}
			abs, err := filepath.Abs(filepath.Clean(dir))
			if err != nil {
				warnings = append(warnings, ConfigWarning{
					Field:  "AllowedFileDirs",
					Reason: "unresolvable entry dropped",
				})
				continue
			}
			if abs != filepath.Clean(dir) {
				warnings = append(warnings, ConfigWarning{
					Field:    "AllowedFileDirs",
					OldValue: dir,
					NewValue: abs,
					Reason:   "relative entry resolved to absolute path",
				})
			}
			cleaned = append(cleaned, abs)
		}
		if len(cleaned) == 0 {
			// SECURITY: the caller configured a restriction, so "every entry normalized away"
			// must not silently disable it (fail-open). Keep the original list: its entries
			// cannot match a resolved physical path (pathWithinDir rejects non-absolute dirs),
			// so every file operation fails closed with the allowlist still in force — the
			// aggregate-level mirror of the per-call guard in validateFileDirAllowlist.
			warnings = append(warnings, ConfigWarning{
				Field:  "AllowedFileDirs",
				Reason: "all entries normalized away; restriction kept (fail-closed)",
			})
		} else {
			c.AllowedFileDirs = cleaned
		}
	}

	// SaveFileMode: permission bits only. Masking (rather than rejecting) matches
	// the clamp-and-warn semantics of this method; a stray os.ModeDir etc. in the value cannot
	// alter file creation.
	if c.SaveFileMode&^0777 != 0 {
		warnings = append(warnings, ConfigWarning{
			Field:    "SaveFileMode",
			OldValue: c.SaveFileMode,
			NewValue: c.SaveFileMode & 0777,
			Reason:   "masked to permission bits (<= 0777)",
		})
		c.SaveFileMode &= 0777
	}

	// MergeMode: only the three defined modes exist. An out-of-range value (e.g. decoded from
	// an unvalidated config struct) is not a mode — internal.mergeObjects/mergeArrays return
	// EMPTY containers for it (silent whole-document data loss in MergeJSON/MergeMany) — so
	// clamp-and-warn to MergeUnion, the default, instead of letting the merge fail open.
	if c.MergeMode != internal.MergeUnion && c.MergeMode != internal.MergeIntersection && c.MergeMode != internal.MergeDifference {
		warnings = append(warnings, ConfigWarning{
			Field:    "MergeMode",
			OldValue: int(c.MergeMode),
			NewValue: int(internal.MergeUnion),
			Reason:   "unknown merge mode; set to MergeUnion (out-of-range modes make merges return empty containers)",
		})
		c.MergeMode = internal.MergeUnion
	}

	// AdditionalDangerousPatterns: an empty or whitespace-only Pattern can never match —
	// internal.IndexIgnoreCase returns -1 for an empty needle — so the entry is silently
	// inert and the caller's intended detection never runs (fail-open on the opt-in security
	// extension surface). Drop such entries with a warning, mirroring the CustomEscapes
	// drop-with-warning handling above. Entries with content pass through: pattern scanning
	// is byte-level case-insensitive, so any non-empty ASCII/UTF-8 string is usable.
	if len(c.AdditionalDangerousPatterns) > 0 {
		cleaned := make([]DangerousPattern, 0, len(c.AdditionalDangerousPatterns))
		for _, dp := range c.AdditionalDangerousPatterns {
			if len(strings.TrimSpace(dp.Pattern)) == 0 {
				warnings = append(warnings, ConfigWarning{
					Field:    "AdditionalDangerousPatterns",
					OldValue: dp.Name,
					Reason:   "empty pattern can never match (silently inert); entry dropped",
				})
				continue
			}
			cleaned = append(cleaned, dp)
		}
		c.AdditionalDangerousPatterns = cleaned
	}

	// CustomEscapes: the escape text is written verbatim into a quoted JSON string, so a mapping
	// whose KEY is '"' or '\' (or a control rune), or whose VALUE contains '"', a raw control
	// rune, or a backslash that does not start a complete JSON escape sequence, would silently
	// produce invalid JSON (escapeRune only consults the mapping for key runes >= 0x20 and
	// writes the replacement unchecked). The same verbatim write would bypass the output
	// safety contract for HTML-significant bytes (raw '<', '>' or '&' inside a JSON string is
	// exactly what EscapeHTML exists to prevent), raw U+2028/U+2029 (the line-separator
	// invariant is unconditional on every path), and invalid UTF-8 (invalid JSON output).
	// Drop such entries with a warning (clamp-and-warn, like SaveFileMode above) rather than
	// erroring; escapeRune keeps a second hard guard. \uXXXX escapes stay allowed — they are
	// valid JSON and decode AFTER parsing, so they cannot break an embedding document.
	if len(c.CustomEscapes) > 0 {
		cleaned := make(map[rune]string, len(c.CustomEscapes))
		for r, replacement := range c.CustomEscapes {
			if r < 0x20 || r == '"' || r == '\\' {
				warnings = append(warnings, ConfigWarning{
					Field:    "CustomEscapes",
					OldValue: string(r),
					Reason:   "escaping the quote, backslash or a control rune would break JSON string structure; entry dropped",
				})
				continue
			}
			if !validEscapeReplacement(replacement) {
				warnings = append(warnings, ConfigWarning{
					Field:    "CustomEscapes",
					OldValue: string(r) + " => " + replacement,
					Reason:   `escape text containing '"', a control rune, a stray backslash, HTML-significant '<'/'>'/'&', a raw U+2028/U+2029 or invalid UTF-8 would break JSON validity or the HTML/line-separator output contract; entry dropped`,
				})
				continue
			}
			cleaned[r] = replacement
		}
		c.CustomEscapes = cleaned
	}

	return warnings
}

// configCheckKind bounds the shared config-validation helpers to the two integer widths Config fields actually use.
type configCheckKind interface {
	int | int64
}

// checkClamp clamps *ptr into [minVal, maxVal], treating <= 0 as invalid (set to minimum) —
// the semantics for buffer knobs where 0 has no meaningful interpretation (sizes, counts, limits that must be positive).
// Shared int/int64 implementation for ValidateWithWarnings; every adjustment is reported through record.
func checkClamp[T configCheckKind](ptr *T, minVal, maxVal T, fieldName string, record func(ConfigWarning)) {
	original := *ptr
	if original <= 0 {
		*ptr = minVal
		record(ConfigWarning{
			Field:    fieldName,
			OldValue: original,
			NewValue: minVal,
			Reason:   "value was invalid, set to minimum",
		})
	} else if original > maxVal {
		*ptr = maxVal
		record(ConfigWarning{
			Field:    fieldName,
			OldValue: original,
			NewValue: maxVal,
			Reason:   "value exceeded maximum",
		})
	}
}

// checkDefault resolves *ptr <= 0 (unset) to defaultVal — the live ACCEPTANCE LIMIT semantics,
// so a partially-filled Config does not impose surprising minimums — and down-clamps above-maximum values.
// Explicit positive values are kept as-is, including tight limits well below the default.
// Shared int/int64 implementation for ValidateWithWarnings; every adjustment is reported through record.
func checkDefault[T configCheckKind](ptr *T, defaultVal, maxVal T, fieldName string, record func(ConfigWarning)) {
	original := *ptr
	switch {
	case original <= 0:
		*ptr = defaultVal
		record(ConfigWarning{
			Field:    fieldName,
			OldValue: original,
			NewValue: defaultVal,
			Reason:   "value was unset or invalid, set to default",
		})
	case original > maxVal:
		*ptr = maxVal
		record(ConfigWarning{
			Field:    fieldName,
			OldValue: original,
			NewValue: maxVal,
			Reason:   "value exceeded maximum",
		})
	}
}

// isControlRune reports whether r is a C0 control character (< 0x20).
// Replacement text carrying one would be written verbatim into a quoted JSON string, which RFC 8259 forbids.
func isControlRune(r rune) bool {
	return r < 0x20
}

// validEscapeReplacement is the SINGLE write-time predicate for CustomEscapes replacement text,
// shared by Config.ValidateWithWarnings's drop list and the encoder's session-level filter (newCustomEncoder).
// A replacement failing it would either produce invalid JSON
// (quote, control rune, stray backslash, invalid UTF-8) or bypass the output safety contract
// (HTML-significant '<', '>' or '&' defeats EscapeHTML's embedding guarantee;
// raw U+2028/U+2029 defeats the unconditional line-separator escaping).
// \uXXXX escape text is allowed: it is valid JSON whose payload only materializes after parsing.
// The final scan rejects replacement text carrying a critical prototype-pollution pattern: a mapping like 'é'→"__proto__" would MINT pattern occurrences from benign data at encode time,
// letting a later Encode produce a document the read gate refuses —
// a route around every write gate (the tree guard encodes under the default config and cannot anticipate per-call escape configs).
// Normalization and case rules match the read gate exactly.
func validEscapeReplacement(s string) bool {
	if strings.ContainsRune(s, '"') || strings.ContainsFunc(s, isControlRune) || !validEscapeText(s) ||
		strings.ContainsAny(s, "<>&") || strings.ContainsRune(s, '\u2028') || strings.ContainsRune(s, '\u2029') ||
		!utf8.ValidString(s) {
		return false
	}
	scanned := s
	if strings.Contains(scanned, "\\u") || strings.Contains(scanned, `\/`) {
		scanned = normalizeJSONEscapes(scanned)
	}
	for _, cp := range criticalPatterns {
		if internal.IndexIgnoreCase(scanned, cp.pattern) >= 0 {
			return false
		}
	}
	return true
}

// validEscapeText reports whether every backslash in s starts one of JSON's escape sequences (\" \\ \/ \b \f \n \r \t \uXXXX).
// CustomEscapes text is written verbatim into a quoted string, so any other backslash would produce invalid JSON;
// sequences like é or \\ are legitimate and pass.
func validEscapeText(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			continue
		}
		if i+1 >= len(s) {
			return false // trailing lone backslash
		}
		switch s[i+1] {
		case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			i++
		case 'u':
			if i+5 >= len(s) {
				return false // \u without four hex digits
			}
			for j := i + 2; j <= i+5; j++ {
				if hexVal(s[j]) < 0 {
					return false
				}
			}
			i += 5
		default:
			return false
		}
	}
	return true
}

// =============================================================================
// API Unification - Config presets for common scenarios
// =============================================================================

// SecurityConfig returns a configuration with enhanced security settings, for processing untrusted input from external sources.
//
// This is the recommended configuration for these scenarios:
// - Public APIs and web services
// - User-submitted data
// - External webhooks
// - Authentication endpoints
// - Financial data processing
//
// Key characteristics:
// - Full security scan enabled for all input
// - Conservative limits for untrusted payloads (tighter size/depth/key caps)
// - Caching enabled for repeated operations
func SecurityConfig() Config {
	config := DefaultConfig()
	// Security settings - conservative limits for untrusted input
	config.MaxNestingDepthSecurity = 30
	config.MaxObjectKeys = 5000
	config.MaxArrayElements = 5000
	config.MaxJSONSize = 10 * 1024 * 1024 // 10MB max payload
	// Security features enabled
	config.FullSecurityScan = true
	// Performance settings
	config.EnableCache = true
	config.MaxCacheSize = 256
	config.CacheTTL = 3 * time.Minute
	return config
}

// =============================================================================
// Unified Config Presets - Use these for common scenarios
// =============================================================================

// PrettyConfig returns a Config for pretty-printed JSON output.
//
// Example:
//
//	result, err := json.Encode(data, json.PrettyConfig())
func PrettyConfig() Config {
	cfg := DefaultConfig()
	cfg.Pretty = true
	cfg.Indent = "  "
	return cfg
}
