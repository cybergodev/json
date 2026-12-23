package json

import (
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/cybergodev/json/internal"
)

// Configuration constants with optimized defaults for production workloads.
const (
	// Cache Sizes - Balanced for performance and memory (internal)
	defaultCacheSize = 128

	// DefaultMaxJSONSize is the maximum allowed JSON input size (100MB).
	// JSON documents larger than this will be rejected with ErrSizeLimit.
	// Config.MaxJSONSize can TIGHTEN this limit;
	// values above it are down-clamped back to this default during Validate — it is a ceiling,
	// not an adjustable knob.
	DefaultMaxJSONSize = 100 * 1024 * 1024

	// DefaultMaxNestingDepth is the maximum allowed JSON nesting depth (200).
	// Deeply nested JSON may indicate malicious input.
	// Adjust via Config.MaxNestingDepthSecurity if needed.
	// Aliases internal.MaxNestingDepth so the two policies cannot silently diverge.
	DefaultMaxNestingDepth = internal.MaxNestingDepth

	// DefaultMaxPathDepth is the seed value for Config.MaxPathDepth (50).
	//
	// Deprecated: the config field it seeds is dead —
	// path length/depth are enforced by fixed internal limits (MaxPathLength,
	// MaxPathParseDepth), so adjusting Config.MaxPathDepth has no effect.
	DefaultMaxPathDepth = 50

	// DefaultMaxDepth is the default JSON encoding/decoding nesting depth (100).
	// Used by Config.MaxDepth. Aligns with the internal path-parse depth cap
	// (MaxPathParseDepth) so that path-derived allocations stay bounded.
	DefaultMaxDepth = 100

	// maxArrayExtension is the largest array length that Set/CreatePaths may
	// allocate in a single extension (e.g. Set(`{"a":[]}`, "a/99999999", v)).
	// SECURITY/STABILITY: bounds memory amplification from user-supplied indices
	// on paths that bypass full validation (SkipValidation, *FromParsed).
	// Aliases internal.MaxArrayIndex so the two policies cannot silently diverge.
	maxArrayExtension = internal.MaxArrayIndex

	// DefaultMaxConcurrency is the maximum concurrent operations (50).
	// Limits parallel operations to prevent resource exhaustion.
	// Adjust via Config.MaxConcurrency for high-throughput scenarios.
	DefaultMaxConcurrency = 50

	// DefaultMaxSecuritySize is the seed value for Config.MaxSecurityValidationSize (10MB).
	//
	// Deprecated: the config field it seeds is dead —
	// the rolling window scan covers 100% of documents at any size.
	DefaultMaxSecuritySize = 10 * 1024 * 1024

	// DefaultMaxObjectKeys is the maximum number of keys in an object (100000).
	// Objects with more keys will be rejected to prevent memory exhaustion.
	DefaultMaxObjectKeys = 100000

	// DefaultMaxArrayElements is the maximum number of elements in an array (100000).
	// Arrays with more elements will be rejected to prevent memory exhaustion.
	DefaultMaxArrayElements = 100000

	// DefaultMaxBatchSize is the maximum number of operations in a batch (2000).
	// Larger batches will be rejected to prevent memory exhaustion.
	DefaultMaxBatchSize = 2000

	// DefaultParallelThreshold is the threshold for parallel processing (10).
	// Operations below this count use sequential processing.
	DefaultParallelThreshold = 10

	// Timing and Intervals - Optimized for responsiveness (internal)
	slowOperationThreshold = 100 * time.Millisecond

	// Processor lifecycle timeouts (internal)
	closeOperationTimeout = 5 * time.Second // Timeout waiting for active operations during Close()

	// maxPathLength is the maximum allowed path string length.
	// Paths longer than this will be rejected for security reasons.
	maxPathLength = internal.MaxPathLength

	// DefaultCacheTTL is the default cache entry time-to-live (5 minutes).
	// Cached values expire after this duration.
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
		MaxPathDepth: DefaultMaxPathDepth,
		MaxBatchSize: DefaultMaxBatchSize,

		// Security Limits
		MaxNestingDepthSecurity:   DefaultMaxNestingDepth,
		MaxSecurityValidationSize: DefaultMaxSecuritySize,
		MaxObjectKeys:             DefaultMaxObjectKeys,
		MaxArrayElements:          DefaultMaxArrayElements,
		FullSecurityScan:          false,

		// Concurrency
		MaxConcurrency:         DefaultMaxConcurrency,
		ParallelThreshold:      DefaultParallelThreshold,
		MaxOperationsPerSecond: 0, // rate limit disabled by default

		// Processing Options
		EnableValidation: true,
		StrictMode:       false,
		CreatePaths:      true,
		CleanupNulls:     false,
		CompactArrays:    false,
		ContinueOnError:  false,

		// Input/Output Options
		AllowComments:    false,
		PreserveNumbers:  false,
		ValidateInput:    true,
		ValidateFilePath: true,
		SkipValidation:   false,

		// Encoding Options
		Pretty:          false,
		Indent:          "  ",
		Prefix:          "",
		EscapeHTML:      true,
		SortKeys:        false,
		ValidateUTF8:    true,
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
		EnableMetrics:     false,
		EnableHealthCheck: false,

		// Large File Processing
		ChunkSize:       1024 * 1024,       // 1MB chunks
		MaxMemory:       100 * 1024 * 1024, // 100MB max
		BufferSize:      64 * 1024,         // 64KB buffer
		SamplingEnabled: true,
		SampleSize:      1000,

		// JSONL (JSON Lines) Configuration
		JSONLBufferSize:    64 * 1024,         // 64KB buffer
		JSONLMaxLineSize:   1024 * 1024,       // 1MB max line
		JSONLSkipEmpty:     true,              // Deprecated: no effect — blank lines are always skipped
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
// PERFORMANCE: Avoids DefaultConfig() allocation when no config is provided.
// This is a value type; callers receive a copy and should not mutate the original.
var cachedDefaultConfigValue = DefaultConfig()

// getConfigOrDefault extracts configuration from variadic parameter.
// Internal helper to reduce code duplication across the codebase.
// Returns the first config if provided, otherwise returns a cached default.
// PERFORMANCE: Uses cached value to avoid repeated DefaultConfig() allocation.
func getConfigOrDefault(cfg ...Config) Config {
	if len(cfg) > 0 {
		return cfg[0]
	}
	return cachedDefaultConfigValue
}

// Clone creates a copy of the configuration.
// Performs a deep copy of reference types (maps, slices).
// Returns a pointer to avoid unnecessary copying of the large Config struct.
//
// NOTE: Interface fields (CustomEncoder, CustomPathParser) are shallow-copied,
// as they typically contain stateless or singleton implementations.
// CustomTypeEncoders, CustomValidators, AdditionalDangerousPatterns, AllowedFileDirs,
// and Hooks are deep-copied as they may be modified independently.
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

	// Deep copy CustomTypeEncoders map
	if c.CustomTypeEncoders != nil {
		clone.CustomTypeEncoders = make(map[reflect.Type]TypeEncoder, len(c.CustomTypeEncoders))
		maps.Copy(clone.CustomTypeEncoders, c.CustomTypeEncoders)
	}

	// Deep copy CustomValidators slice
	if c.CustomValidators != nil {
		clone.CustomValidators = make([]Validator, len(c.CustomValidators))
		copy(clone.CustomValidators, c.CustomValidators)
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

// Validate validates the configuration and applies corrections.
// IMPORTANT: This method MUTATES the config in place.
// Invalid values are silently clamped to valid ranges.
// Use ValidateWithWarnings to see what changed.
// Returns nil after corrections are applied — use ValidateWithWarnings for visibility.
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
// The acceptance-limit fields (MaxJSONSize, MaxObjectKeys, MaxArrayElements, MaxBatchSize,
// MaxNestingDepthSecurity) treat 0 as "unset → default";
// other size/buffer knobs keep the clamp-to-minimum semantics. See docs/MIGRATION.md §5.
//
// Example:
//
//	cfg := json.DefaultConfig()
//	cfg.MaxJSONSize = -1 // Invalid value
//	warnings := cfg.ValidateWithWarnings()
//	for _, w := range warnings {
//	    fmt.Printf("%s: %s\n", w.Field, w.Reason)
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
	// MaxPathDepth is a dead field — its clamp is retained only for v1 field stability.
	checkDefault(&c.MaxJSONSize, DefaultMaxJSONSize, 100*1024*1024, "MaxJSONSize", record)
	checkClamp(&c.MaxPathDepth, 10, 200, "MaxPathDepth", record)
	checkDefault(&c.MaxNestingDepthSecurity, DefaultMaxNestingDepth, 200, "MaxNestingDepthSecurity", record)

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
	} else if c.MaxConcurrency > 200 {
		warnings = append(warnings, ConfigWarning{
			Field:    "MaxConcurrency",
			OldValue: c.MaxConcurrency,
			NewValue: 200,
			Reason:   "value exceeded maximum",
		})
		c.MaxConcurrency = 200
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

	// Security limits
	checkDefault(&c.MaxObjectKeys, DefaultMaxObjectKeys, 100000, "MaxObjectKeys", record)
	checkDefault(&c.MaxArrayElements, DefaultMaxArrayElements, 100000, "MaxArrayElements", record)
	checkClamp(&c.MaxSecurityValidationSize, 1024*1024, 100*1024*1024, "MaxSecurityValidationSize", record)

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
	checkClamp(&c.ChunkSize, 64*1024, 100*1024*1024, "ChunkSize", record)
	checkClamp(&c.MaxMemory, 10*1024*1024, 1024*1024*1024, "MaxMemory", record)
	checkClamp(&c.BufferSize, 4*1024, 1024*1024, "BufferSize", record)
	checkClamp(&c.SampleSize, 100, 10000, "SampleSize", record)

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

	// CustomEscapes: the escape text is written verbatim into a quoted JSON string, so a mapping
	// whose KEY is '"' or '\' (or a control rune), or whose VALUE contains '"', a raw control
	// rune, or a backslash that does not start a complete JSON escape sequence, would silently
	// produce invalid JSON (escapeRune only consults the mapping for key runes >= 0x20 and
	// writes the replacement unchecked). Drop such entries with a warning (clamp-and-warn, like
	// SaveFileMode above) rather than erroring; escapeRune keeps a second hard guard.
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
			if strings.ContainsRune(replacement, '"') || strings.ContainsFunc(replacement, isControlRune) || !validEscapeText(replacement) {
				warnings = append(warnings, ConfigWarning{
					Field:    "CustomEscapes",
					OldValue: string(r) + " => " + replacement,
					Reason:   `escape text containing '"', a control rune or a stray backslash would produce invalid JSON; entry dropped`,
				})
				continue
			}
			cleaned[r] = replacement
		}
		c.CustomEscapes = cleaned
	}

	return warnings
}

// configCheckKind bounds the shared config-validation helpers to the two integer widths
// Config fields actually use.
type configCheckKind interface {
	int | int64
}

// checkClamp clamps *ptr into [minVal, maxVal], treating <= 0 as invalid (set to minimum) —
// the semantics for buffer knobs where 0 has no meaningful interpretation (sizes, counts,
// limits that must be positive). Shared int/int64 implementation for ValidateWithWarnings;
// every adjustment is reported through record.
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

// checkDefault resolves *ptr <= 0 (unset) to defaultVal — the live ACCEPTANCE LIMIT
// semantics, so a partially-filled Config does not impose surprising minimums — and
// down-clamps above-maximum values. Explicit positive values are kept as-is, including
// tight limits well below the default. Shared int/int64 implementation for
// ValidateWithWarnings; every adjustment is reported through record.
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

// isControlRune reports whether r is a C0 control character (< 0x20). Replacement text
// carrying one would be written verbatim into a quoted JSON string, which RFC 8259 forbids.
func isControlRune(r rune) bool {
	return r < 0x20
}

// validEscapeText reports whether every backslash in s starts one of JSON's escape sequences (\"
// \\ \/ \b \f \n \r \t \uXXXX). CustomEscapes text is written verbatim into a quoted string,
// so any other backslash would produce invalid JSON; sequences like é or \\
// are legitimate and pass.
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

// SecurityConfig returns a configuration with enhanced security settings,
// for processing untrusted input from external sources.
//
// This is the recommended configuration for these scenarios:
//   - Public APIs and web services
//   - User-submitted data
//   - External webhooks
//   - Authentication endpoints
//   - Financial data processing
//
// Key characteristics:
//   - Full security scan enabled for all input
//   - Conservative limits for untrusted payloads (tighter size/depth/key caps)
//   - Caching enabled for repeated operations
//
// This function provides a single entry point for security-focused configuration.
func SecurityConfig() Config {
	config := DefaultConfig()
	// Security settings - conservative limits for untrusted input
	config.MaxNestingDepthSecurity = 30
	config.MaxSecurityValidationSize = 10 * 1024 * 1024 // 10MB — dead setting (see types.go); participates in the config cache key only
	config.MaxObjectKeys = 5000
	config.MaxArrayElements = 5000
	config.MaxJSONSize = 10 * 1024 * 1024 // 10MB max payload
	// MaxPathDepth is deliberately NOT set here: the field is dead
	// (path length/depth are fixed internal limits), so a preset value would
	// only mislead readers into thinking it tightens anything.
	// Security features enabled
	config.FullSecurityScan = true
	config.StrictMode = true       // dead setting (see types.go); cache key only
	config.EnableValidation = true // dead setting (see types.go); cache key only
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
