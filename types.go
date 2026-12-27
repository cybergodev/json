package json

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/cybergodev/json/internal"
)

// Config holds all configuration for the JSON processor. Start with DefaultConfig() and modify as needed.
//
// Example:
//
//	cfg := json.DefaultConfig()
//	cfg.CreatePaths = true
//	cfg.Pretty = true
//	result, err := json.Set(data, "path", value, cfg)
type Config struct {
	// MaxCacheSize caps the number of cached entries (parsed paths and results). EnableCache is the on/off switch:
	// with it on, zero keeps a minimal default-sized cache (the unset field of a hand-built Config{EnableCache:
	// true}); a negative value resolves to zero and forces EnableCache off; values above 2000 clamp to 2000.
	MaxCacheSize int `json:"max_cache_size"`

	// CacheTTL is how long cached entries stay valid. Zero or negative resolves to DefaultCacheTTL (5m).
	CacheTTL time.Duration `json:"cache_ttl"`

	// EnableCache turns on the result/parse caches.
	// SECURITY NOTE: cache identity is a 64-bit hash of the input document keyed by a per-process random seed,
	// so collisions cannot be precomputed by an attacker. A collision would still serve one document's cached result for another;
	// accidental collisions remain astronomically unlikely. The result cache additionally keys on a 64-bit FNV hash of the effective Config (plus path and operation);
	// that hash is non-cryptographic and carries the same collision class, so treat cached results as best-effort rather than an exact-input memo —
	// callers that need exactness for cross-user keys should disable CacheResults.
	EnableCache bool `json:"enable_cache"`

	// CacheResults enables the operation-result cache: results of Get, Valid, Prettify, and Compact are stored under a key of operation,
	// document, path, and config, and reused on identical calls. Has an effect only when EnableCache is true;
	// a per-call Config overrides the processor's value, and results containing sensitive data are never cached.
	// DefaultConfig sets it true.
	CacheResults bool `json:"cache_results"`

	// CacheSharedResults, when true, lets cache-hit Get/GetFromParsed return the cached value directly WITHOUT a defensive deep copy.
	// This eliminates the dominant allocation and CPU cost of repeated Gets on large results.
	//
	// CONTRACT: the caller MUST NOT mutate any returned container (map[string]any / []any). Mutation corrupts the shared cache for subsequent readers.
	// Primitives (bool, float64, string, json.Number, nil) are immutable and therefore always safe.
	//
	// SECURITY: the default is false, which preserves the safe behavior of returning an independent deep copy on every cache hit.
	// Only enable this when callers treat results as read-only — e.g. read-heavy workloads that Get the same large subtrees repeatedly.
	// The tradeoff is explicit and opt-in; default behavior is unchanged.
	//
	// This flag is read from the PROCESSOR's baked configuration only —
	// a per-call Config cannot override it in either direction (the shared-vs-copy decision happens on the cache-hit path before per-call options are consulted).
	// Configure it via New(cfg).
	CacheSharedResults bool `json:"cache_shared_results"`

	// MaxJSONSize caps the input document size (bytes). Zero (unset) resolves to DefaultMaxJSONSize during validation.
	MaxJSONSize int64 `json:"max_json_size"`
	// MaxBatchSize caps batch operation count. Zero (unset) resolves to DefaultMaxBatchSize during validation.
	MaxBatchSize int `json:"max_batch_size"`

	// MaxNestingDepthSecurity caps parse-time nesting depth. Zero (unset) resolves to DefaultMaxNestingDepth during validation.
	MaxNestingDepthSecurity int `json:"max_nesting_depth"`

	// MaxObjectKeys caps object member count. Zero (unset) resolves to DefaultMaxObjectKeys during validation.
	// It is enforced on parsed documents (input validation) and on streaming lines (the
	// JSONL engines' per-line structure gate); array writes are bounded by MaxArrayElements.
	MaxObjectKeys int `json:"max_object_keys"`

	// MaxArrayElements caps array element count. Zero (unset) resolves to DefaultMaxArrayElements during validation.
	// It is enforced on parsed documents (input validation), on streaming lines (JSONL engines),
	// and on write-created arrays: Set/SetMultiple auto-extension (index or slice form) and
	// SetFromParsed create-path pre-sizing reject lengths beyond this count with ErrSizeLimit,
	// so a write can no longer synthesize an array the read gate would refuse.
	MaxArrayElements int `json:"max_array_elements"`
	// FullSecurityScan enables full (non-sampling) security validation for all JSON input.
	//
	// When false (default): Large JSON (>4KB) uses optimized scanning:
	// - Rolling window scan (32KB windows) over the entire JSON content
	// - Suspicious character density sampling (4KB beginning, middle, and end regions)
	// - Critical patterns (__proto__, constructor, prototype) always fully scanned
	// - High suspicious density triggers automatic full scan
	//
	// When true: All JSON is fully scanned regardless of size.
	//
	// SECURITY RECOMMENDATION: Enable FullSecurityScan in these situations:
	// - Processing untrusted input from external sources
	// - Handling sensitive data (authentication, financial, personal)
	// - Building public-facing APIs or web services
	// - Compliance requirements mandate full content inspection
	//
	// PERFORMANCE NOTE: Full scanning adds ~10-30% overhead for JSON >100KB. For trusted internal services with large JSON payloads,
	// sampling mode is acceptable.
	FullSecurityScan bool `json:"full_security_scan"`

	// MaxConcurrency caps concurrent governed operations on the processor. Zero or negative resolves to DefaultMaxConcurrency (50);
	// values above 200 clamp to 200.
	MaxConcurrency int `json:"max_concurrency"`

	// ParallelThreshold is the minimum element count before iteration switches to parallel processing.
	// Validate clamps it to [1, 50]; DefaultConfig sets 10.
	ParallelThreshold int `json:"parallel_threshold"`

	// MaxOperationsPerSecond caps the rate of governed operations (Get/Set/ Delete) on this processor:
	// an operation starting less than 1/MaxOperationsPerSecond seconds after the previous one is rejected with a rate-limit error.
	// Zero (the default) disables the cap. Clamped to [0, 1000000] by Validate.
	MaxOperationsPerSecond int `json:"max_operations_per_second"`

	// CreatePaths lets Set/SetMultiple create missing intermediate paths (DefaultConfig enables it; SetCreate forces it on).
	CreatePaths bool `json:"create_paths"`

	// CleanupNulls, when true, removes null placeholders left behind by deletion instead of keeping them (DeleteClean forces it on).
	// SCOPE: the cleanup walks the WHOLE document, not just the deleted path — every null is dropped (including pre-existing ones),
	// and empty strings "" and empty containers [] / {} are dropped as well. Values that must survive a Delete-with-CleanupNulls have to be non-empty.
	CleanupNulls bool `json:"cleanup_nulls"`

	// CompactArrays, when true,
	// closes the gaps that deleted elements leave in arrays instead of keeping null placeholders (DeleteClean forces it on).
	CompactArrays bool `json:"compact_arrays"`

	// ContinueOnError lets SetMultiple keep applying the remaining path-value pairs after one path fails;
	// without it the first failure aborts.
	ContinueOnError bool `json:"continue_on_error"`

	// PreserveNumbers keeps numeric literals instead of collapsing them to float64. The two parse funnels realize this differently —
	// the Get/Set/Delete funnel (parseJSON) keeps the literal EXACTLY as the library's Number string type ("1.0",
	// "1.50" round-trip verbatim), while Parse/ParseAny/Unmarshal and the JSONL readers convert to native Go numbers (1.0 → int 1,
	// 1.50 → 1.5 via float64; only values outside int64/uint64/float64 range keep the Number string).
	// Numeric VALUES are identical across both funnels; only the Go type — and the literal text under re-encode —
	// differs by entry point.
	//
	// CAUTION (ledger workloads): the DEFAULT (false) mode decodes every number through
	// float64 — literals above 2^53 lose integer precision (12345678901234567890 →
	// 12345678901234567000) and decimal form is canonicalized on any mutation
	// round-trip (2.0 → 2). Set PreserveNumbers on any processor whose documents carry
	// monetary amounts, ledger identifiers, or other exact-decimal values.
	PreserveNumbers bool `json:"preserve_numbers"`

	// SkipValidation turns off input validation (size/depth/UTF-8/content patterns) for trusted input,
	// restoring encoding/json-lenient behavior. DetectDuplicateKeys still applies: it is an explicitly requested semantic check.
	SkipValidation bool `json:"skip_validation"`

	// DetectDuplicateKeys rejects JSON input in which any object contains a repeated key, returning an error wrapping ErrDuplicateKey.
	// The default (false) preserves encoding/json semantics: duplicates are silently resolved last-wins.
	// Applies wherever input validation runs — including per-call Configs — but note it also fires under SkipValidation,
	// since it is an explicitly requested semantic check. Keys are compared after \uXXXX escape normalization,
	// so a key and the same key written with a unicode escape spelling compare equal — stricter than raw-byte comparison.
	DetectDuplicateKeys bool `json:"detect_duplicate_keys"`

	// Pretty enables indented output for the Encode-family functions.
	Pretty bool `json:"pretty"`

	// Indent is the indentation string used when Pretty is on (DefaultConfig sets two spaces).
	Indent string `json:"indent"`

	// Prefix is prepended to every output line when Pretty is on (the encoding/json MarshalIndent prefix).
	Prefix string `json:"prefix"`

	// EscapeHTML escapes <, >, and & in encoded string output.
	EscapeHTML bool `json:"escape_html"`

	// SortKeys sorts object keys alphabetically in encoded output.
	SortKeys bool `json:"sort_keys"`

	// MaxDepth bounds nesting depth while encoding. 0 falls back to the package encoding cap (MaxNestingDepth,
	// 200) — matching the fast encoder. NOTE the round-trip asymmetry:
	// the read gates accept up to MaxNestingDepthSecurity (200 by default),
	// so with both at defaults a document nested 101-200 levels parses and validates but fails Marshal/Encode with ErrDepthLimit until MaxDepth is raised.
	MaxDepth int `json:"max_depth"`

	// DisallowUnknown makes decoding report an error when the input contains object keys with no matching field in the destination (Decoder and the Unmarshal decode paths).
	DisallowUnknown bool `json:"disallow_unknown"`

	// FloatPrecision bounds formatted floats to N decimal digits; negative (the default, -1) keeps full precision.
	FloatPrecision int `json:"float_precision"`
	// FloatTruncate truncates (instead of rounds) formatted floats to FloatPrecision decimal digits.
	// It is a MODIFIER of FloatPrecision: with FloatPrecision at its default (-1) it has no effect on any encoding path.
	FloatTruncate bool `json:"float_truncate"`

	// DisableEscaping minimizes string escaping (control characters are still always escaped).
	// Interaction notes: this branch does NOT consult CustomEscapes — with both set, custom escapes are silently inert (no warning) —
	// and it OVERRIDES EscapeHTML: <, >, and & are emitted raw even at the EscapeHTML default,
	// so embedding such output into an HTML context loses the XSS defense. Set one or the other.
	DisableEscaping bool `json:"disable_escaping"`

	// EscapeUnicode emits non-ASCII characters as \uXXXX escapes.
	EscapeUnicode bool `json:"escape_unicode"`

	// EscapeSlash escapes / in string output.
	EscapeSlash bool `json:"escape_slash"`
	// EscapeNewlines, when false, keeps literal newline bytes inside string values instead of the short backslash-n escape.
	// CAUTION: a raw control character makes the output NON-STANDARD JSON — RFC 8259 §7 requires U+0000–U+001F to be escaped,
	// and strict parsers reject the result. Only for lenient/non-JSON consumers; this is a deliberate,
	// test-pinned divergence (unlike DisableEscaping, which always escapes control characters).
	EscapeNewlines bool `json:"escape_newlines"`
	// EscapeTabs, when false, keeps literal tab bytes inside string values — same RFC 8259 §7 caution as EscapeNewlines:
	// the output is non-standard and does not re-parse under strict parsers. Deliberate, test-pinned.
	EscapeTabs bool `json:"escape_tabs"`
	// IncludeNulls, when true (default), encodes nil slices/maps/pointers and nil interfaces as JSON null.
	// When false, every JSON-null carrier is dropped uniformly: "no nulls" output does not depend on which Go type held the nil.
	IncludeNulls bool `json:"include_nulls"`

	// CustomEscapes maps runes to literal replacement strings applied when escaping string values.
	// Validate drops entries whose KEY is '"', '\' or a control rune, or whose replacement VALUE contains '"',
	// a raw control rune, a stray backslash, HTML-significant '<', '>' or '&', a raw U+2028/U+2029,
	// invalid UTF-8, or text matching a critical prototype-pollution pattern (case-insensitive, escape-normalized —
	// a replacement that mints pattern text from benign data is rejected like the HTML rule) —
	// any of these would emit invalid JSON or bypass the HTML-escape/line-separator/pollution output contract —
	// with a ConfigWarning per dropped entry. \uXXXX escape text stays allowed (valid JSON that decodes after parsing).
	// The encoder keeps a second hard guard: a hand-built Config that skipped Validate is filtered at encoder construction (session-level,
	// zero per-call cost), falling back to the standard escape for any mapping that fails the same predicate.
	CustomEscapes map[rune]string `json:"custom_escapes,omitempty"`

	// EnableMetrics turns on the internal MetricsCollector (latency/concurrency sampling surfaced via GetHealthStatus).
	// OperationCount/ErrorCount increment unconditionally and are exposed via GetStats regardless of this flag.
	// With it false (the default),
	// the metrics and error-rate health checks are reported as skipped (healthy) and the overall verdict is driven by the memory check alone —
	// a processor without metrics is not "unhealthy".
	// COUPLING DISCLOSURE: per-operation logging (SetLogger — operation traces and the
	// >100ms slow-operation Warn) is emitted from the metrics epilogue, so with this flag
	// false a custom logger receives NO per-operation output; error-path logging
	// (logErrorExcluded) is unaffected. Enable this flag when operation logging is wanted.
	EnableMetrics bool `json:"enable_metrics"`

	// MaxMemory is the maximum memory to use for large file processing. Default: 100MB (100 * 1024 * 1024 bytes)
	MaxMemory int64 `json:"max_memory"`

	// BufferSize is the buffer size for reading large files. Default: 64KB (64 * 1024 bytes)
	BufferSize int `json:"buffer_size"`

	// SaveFileMode is the permission bits used when SaveToFile / MarshalToFile create a NEW file;
	// existing files keep their current permissions (matching os.WriteFile, which does not change them on overwrite).
	// Zero falls back to 0644. Use 0600 when the data is sensitive and the file should not be group/world-readable.
	// Validated to permission bits only (<= 0777).
	//
	// DIRECTORY NOTE (AUDIT-003 disclosure): missing parent directories are always created
	// 0755 (before umask) — this value governs FILES only. On a multi-user host, a 0600 file
	// under 0755 directories still exposes its NAME and existence to other local accounts;
	// create sensitive directory trees yourself (0700) or keep the payload out of shared paths.
	//
	// Per-call override rule (DIFFERS from SaveFileSync): a supplied cfg REPLACES this value only
	// when its own SaveFileMode is non-zero; a zero-valued per-call cfg inherits the processor's
	// baked setting.
	//
	// Per-call cfg note for read caps: unlike SaveFileSync, a supplied cfg's MaxJSONSize takes
	// effect for THIS call and can LOOSEN a deliberately tightened processor cap up to the
	// DefaultMaxJSONSize ceiling — model per-call cfgs as call-scoped settings, not
	// tighten-only overlays.
	//
	// Platform notes: on Windows only the owner-write bit maps to the readonly attribute (0222 complement) —
	// ACLs always inherit from the parent directory regardless of this value; on POSIX the mode is applied through the process umask,
	// matching os.WriteFile.
	SaveFileMode os.FileMode `json:"save_file_mode,omitempty"`

	// SaveFileSync makes SaveToFile / MarshalToFile durable across power loss: the temp file is fsynced before the atomic rename,
	// and (on POSIX) the parent directory is synced after the rename so the new directory entry itself survives a crash.
	// Default false matches os.WriteFile semantics (no fsync); enable for finance/medical records where a crash must never surface a stale or zero-length file.
	// Each enabled save pays two fsyncs of latency.
	//
	// Per-call override rule (DIFFERS from SaveFileMode): a supplied cfg REPLACES this value
	// UNCONDITIONALLY — a cfg whose SaveFileSync is zero-value false silently disables durability
	// even when the processor was built with SaveFileSync: true. Pass SaveFileSync: true on every
	// per-call cfg that must stay durable (see resolveBoolOption for the package-wide bool rule).
	SaveFileSync bool `json:"save_file_sync,omitempty"`

	// ===== JSONL (JSON Lines) Configuration =====
	// These settings control JSONL/NDJSON file processing

	// JSONLBufferSize is the buffer size for reading JSONL files. Default: 64KB (64 * 1024 bytes)
	JSONLBufferSize int `json:"jsonl_buffer_size"`

	// JSONLMaxLineSize is the maximum allowed line size for JSONL files. Default: 1MB (1024 * 1024 bytes)
	JSONLMaxLineSize int `json:"jsonl_max_line_size"`

	// JSONLSkipComments skips lines starting with # or //. Default: false
	JSONLSkipComments bool `json:"jsonl_skip_comments"`

	// JSONLContinueOnErr continues processing on parse errors. Default: false
	JSONLContinueOnErr bool `json:"jsonl_continue_on_err"`

	// JSONLWorkers is the number of parallel workers for JSONL processing. Default: 4
	JSONLWorkers int `json:"jsonl_workers"`

	// JSONLChunkSize is the chunk size (lines per chunk) used by StreamJSONLChunked when its explicit chunkSize argument is <= 0.
	// Default: 1000; Validate clamps explicit values to [100, 10000].
	JSONLChunkSize int `json:"jsonl_chunk_size"`

	// JSONLMaxMemory is the maximum memory for JSONL file processing in bytes. Default: 100MB;
	// Validate clamps to [10MB, 1TiB] (only values <= 0 or above 1TiB are adjusted).
	// This caps the cumulative bytes charged by ONE streaming call (per segment for StreamJSONLFileSegmented) —
	// use that method for files larger than the limit.
	JSONLMaxMemory int64 `json:"jsonl_max_memory"`

	// JSONLLineSecurityScan enables per-line security validation for the JSONL streaming engines (StreamJSONL / Parallel / Chunked,
	// StreamJSONLFile and StreamJSONLFileSegmented, StreamLinesInto). Default false: streaming lines are stream elements,
	// not documents — the size, memory, nesting-depth, and strict-UTF-8 gates always apply
	// (the UTF-8 check matches the document entry points' default; SkipValidation opts out),
	// but the dangerous-pattern scan that document entry points run
	// is opt-in here, because it costs a full scan of every line
	// (see docs/COMPATIBILITY.md, Streaming / JSONL Divergences).
	// When true, each non-skipped line is pattern-scanned (failure:
	// ErrSecurityViolation) after the BOM/memory/depth/UTF-8 gates and before decode, honoring DisableDefaultPatterns,
	// AdditionalDangerousPatterns, and FullSecurityScan from the same Config. SkipValidation=true wins (the scan is off).
	// JSONLContinueOnErr downgrades UTF-8 and scan failures to skips, matching the depth gate. Errors carry the physical line number.
	JSONLLineSecurityScan bool `json:"jsonl_line_security_scan"`

	// MergeMode controls how JSON documents are merged by MergeJSON and MergeMany. Default: MergeUnion (combine all keys/elements)
	MergeMode MergeMode `json:"merge_mode"`

	// AllowedFileDirs restricts file operations to the listed directories. When non-empty,
	// every path passed to the path-based file APIs —
	// LoadFromFile, UnmarshalFromFile, SaveToFile, MarshalToFile, the ForeachFile* family, and StreamJSONLFile —
	// must resolve (after symlink resolution) inside one of these directories; anything else is rejected with ErrSecurityViolation.
	// This allowlist is stricter than (and applied in addition to) the built-in platform blocklists.
	// Entries must be absolute (relative entries are resolved against the working directory by Validate, with a warning);
	// matching is by path prefix on the cleaned path — a filesystem-root entry ("/" or "C:\") admits every path on that root.
	// Default: empty (blocklist checks only). A per-call Config with a non-empty list overrides the processor's list.
	AllowedFileDirs []string `json:"allowed_file_dirs,omitempty"`

	// ===== Extension Points =====

	// AdditionalDangerousPatterns adds security patterns beyond defaults. These are checked in addition to built-in patterns.
	// SECURITY: Critical patterns (__proto__, "constructor[", "prototype.") are always enforced and cannot be disabled.
	AdditionalDangerousPatterns []DangerousPattern

	// DisableDefaultPatterns disables built-in warning-level security patterns (HTML tags, event handlers,
	// etc.) but has no effect on critical patterns. SECURITY: Critical patterns (__proto__, "constructor[",
	// "prototype.") are always enforced regardless of this setting. These patterns are too dangerous to disable.
	DisableDefaultPatterns bool

	// Hooks provide before/after interception for operations.
	//
	// Configs carrying hooks are excluded from the config-processor cache (see getProcessorWithConfig):
	// the cache key cannot distinguish two hook instances of the same type, so serving a cached processor would run one caller's hook chain on another caller's data.
	// Hook-carrying configs therefore build a fresh processor per package-level call — prefer New(cfg) once for hot paths,
	// exactly as with CustomPathParser.
	Hooks []Hook

	// CustomPathParser replaces the default path parser for ALL path-based operations (Get/Set/Delete/iterate).
	// If set, ParsePath is invoked instead of the built-in splitter on every operation path,
	// and its results bypass the global path-segment cache (the cache is keyed by path string and cannot distinguish parser implementations).
	//
	// STORAGE CONTRACT: the returned segments are consumed read-only, but a segment's Key may be retained for the duration of the operation (copied into planted trees,
	// compared across concurrent operations on other goroutines).
	// A parser must therefore return segments whose backing storage is not mutated or reused until the operation returns —
	// the built-in splitter clones into caller-owned scratch for exactly this reason.
	//
	// CompilePath/GetCompiled also honor this parser (local uncached compilation). EXCEPTION:
	// IterableValue.Get (Foreach callbacks) is processor-independent and still uses the built-in parser.
	//
	// Configs carrying a custom parser are also excluded from the config-processor cache (see getProcessorWithConfig).
	//
	// Precedence: a processor built WITH its own CustomPathParser ignores a per-call Config's parser —
	// the baked parser wins and the per-call value is silently unused (no error, no delegation to the per-call parser).
	CustomPathParser PathParser
}

// AddHook adds an operation hook to the configuration. Hooks are executed in order for Before and in reverse order for After.
func (c *Config) AddHook(hook Hook) {
	if c == nil {
		return
	}
	c.Hooks = append(c.Hooks, hook)
}

// AddDangerousPattern adds a security pattern to the configuration.
func (c *Config) AddDangerousPattern(pattern DangerousPattern) {
	if c == nil {
		return
	}
	c.AdditionalDangerousPatterns = append(c.AdditionalDangerousPatterns, pattern)
}

// ParsedJSON represents a pre-parsed JSON document that can be reused for multiple operations.
// This is a performance optimization for scenarios where the same JSON is queried multiple times.
type ParsedJSON struct {
	data any
}

// Data returns the underlying parsed data.
//
// CONTRACT: the returned tree is shared with the processor's parse cache,
// and may be read concurrently by other PreParse/GetFromParsed callers. It MUST NOT be mutated —
// doing so poisons the cache for every reader (a data race under -race, silent corruption otherwise).
// Copy the parts you need to change, or use GetFromParsed/Get, which return safe copies of extracted values by default.
func (p *ParsedJSON) Data() any {
	if p == nil {
		return nil
	}
	return p.data
}

// Release releases resources held by ParsedJSON. After calling Release, Data() returns nil.
// Call this when finished with a pre-parsed JSON document,
// so the parsed tree can be garbage-collected even while the ParsedJSON itself is still referenced.
// Release is not synchronized against a concurrent GetFromParsed on the SAME handle —
// the CONTRACT on Data covers concurrent readers of the tree, not Release racing a read on the handle itself.
// Ensure no in-flight GetFromParsed on this *ParsedJSON when Release runs.
func (p *ParsedJSON) Release() {
	if p == nil {
		return
	}
	p.data = nil
}

// Stats provides processor performance statistics
type Stats struct {
	// CacheSize is the current number of cached entries.
	CacheSize int64 `json:"cache_size"`

	// CacheMemory is the approximate memory held by the cache, in bytes.
	CacheMemory int64 `json:"cache_memory"`

	// MaxCacheSize is the configured entry cap (Config.MaxCacheSize).
	MaxCacheSize int `json:"max_cache_size"`

	// HitCount is the number of cache hits since processor creation.
	HitCount int64 `json:"hit_count"`

	// MissCount is the number of cache misses since processor creation.
	MissCount int64 `json:"miss_count"`

	// HitRatio is HitCount / (HitCount + MissCount); 0 when no lookups yet.
	HitRatio float64 `json:"hit_ratio"`

	// CacheTTL is the configured cache entry time-to-live.
	CacheTTL time.Duration `json:"cache_ttl"`

	// CacheEnabled reports whether caching is on for this processor.
	CacheEnabled bool `json:"cache_enabled"`

	// IsClosed reports whether the processor has been closed.
	IsClosed bool `json:"is_closed"`

	// MemoryEfficiency is cache hits per MB of cache memory (hits/MB); 0 while the cache holds no memory.
	MemoryEfficiency float64 `json:"memory_efficiency"`

	// OperationCount is the number of operations performed.
	OperationCount int64 `json:"operation_count"`

	// ErrorCount is the number of operation errors encountered.
	ErrorCount int64 `json:"error_count"`
}

// HealthStatus represents the health status of the processor
type HealthStatus struct {
	// Timestamp is when the health check ran.
	Timestamp time.Time `json:"timestamp"`

	// Healthy is the overall verdict across the individual checks.
	Healthy bool `json:"healthy"`

	// Checks holds per-check results keyed by check name.
	Checks map[string]CheckResult `json:"checks"`
}

// CheckResult represents the result of a single health check
type CheckResult struct {
	// Healthy reports whether this individual check passed.
	Healthy bool `json:"healthy"`

	// Message describes the check outcome (empty when healthy).
	Message string `json:"message"`
}

// WarmupResult represents the result of a cache warmup operation
type WarmupResult struct {
	// TotalPaths is the number of paths submitted for warmup.
	TotalPaths int `json:"total_paths"`

	// Successful is the number of paths warmed successfully.
	Successful int `json:"successful"`

	// Failed is the number of paths that failed to warm.
	Failed int `json:"failed"`

	// SuccessRate is Successful / TotalPaths, as a percentage (0-100).
	SuccessRate float64 `json:"success_rate"`

	// FailedPaths lists the paths that failed to warm.
	FailedPaths []string `json:"failed_paths,omitempty"`
}

// BatchOperation represents a single operation in a batch
type BatchOperation struct {
	// Type is the operation kind: "get", "set", "delete", or "validate".
	Type string `json:"type"`

	// JSONStr is the input document the operation applies to.
	JSONStr string `json:"json_str"`

	// Path is the JSON path the operation targets.
	Path string `json:"path"`

	// Value is the value to set (used by "set" operations only).
	Value any `json:"value"`

	// ID is a caller-defined identifier echoed back in BatchResult.ID.
	ID string `json:"id"`
}

// BatchResult represents the result of a batch operation
type BatchResult struct {
	// ID echoes BatchOperation.ID.
	ID string `json:"id"`

	// Result holds the operation result on success.
	Result any `json:"result"`

	// Error holds the operation failure, if any.
	Error error `json:"error"`
}

// Marshaler is the interface implemented by types that can marshal themselves into valid JSON.
// Compatible with encoding/json.Marshaler.
type Marshaler interface {
	// MarshalJSON returns the JSON encoding of the receiver.
	MarshalJSON() ([]byte, error)
}

// Unmarshaler is the interface implemented by types that can unmarshal a JSON description of themselves.
// Compatible with encoding/json.Unmarshaler.
type Unmarshaler interface {
	// UnmarshalJSON decodes the JSON encoding of the receiver from data.
	UnmarshalJSON(data []byte) error
}

// TextMarshaler is the interface implemented by types that can marshal themselves to a textual form.
// Compatible with encoding.TextMarshaler.
type TextMarshaler interface {
	// MarshalText returns the textual form of the receiver, encoded as JSON string content.
	MarshalText() ([]byte, error)
}

// TextUnmarshaler is the interface implemented by types that can unmarshal a textual representation of themselves.
// Compatible with encoding.TextUnmarshaler.
type TextUnmarshaler interface {
	// UnmarshalText decodes the receiver from JSON string content.
	UnmarshalText(text []byte) error
}

// marshaler is the internal interface for JSON marshaling.
type marshaler interface {
	MarshalJSON() ([]byte, error)
}

// InvalidUnmarshalError describes an invalid argument passed to Unmarshal. (The argument to Unmarshal must be a non-nil pointer.)
type InvalidUnmarshalError struct {
	// Type is the type of the invalid argument (nil when the argument itself was nil).
	Type reflect.Type
}

// Error returns a human-readable description of the invalid Unmarshal argument.
func (e *InvalidUnmarshalError) Error() string {
	if e == nil {
		return "json: Unmarshal(nil)"
	}
	if e.Type == nil {
		return "json: Unmarshal(nil)"
	}

	if e.Type.Kind() != reflect.Pointer {
		return "json: Unmarshal(non-pointer " + e.Type.String() + ")"
	}
	return "json: Unmarshal(nil " + e.Type.String() + ")"
}

// SyntaxError is a description of a JSON syntax error. Unmarshal returns a SyntaxError when the JSON cannot be parsed.
type SyntaxError struct {
	msg string // description of error
	// Offset is the input position: the error occurred after reading Offset bytes.
	Offset int64
}

// Error returns the syntax-error description.
func (e *SyntaxError) Error() string {
	if e == nil {
		return "json: nil syntax error"
	}
	return e.msg
}

// UnmarshalTypeError describes a JSON value that was not appropriate for a value of a specific Go type.
type UnmarshalTypeError struct {
	// Value describes the JSON value: "bool", "array", "number -5", etc.
	Value string
	// Type is the type of the Go value the JSON value could not be assigned to.
	Type reflect.Type
	// Offset is the input position: the error occurred after reading Offset bytes.
	Offset int64
	// Struct is the name of the root type containing the field.
	Struct string
	// Field is the full path from the root node to the value.
	Field string
	// Err is the underlying cause, which may be nil.
	Err error
}

// Error returns a human-readable description of the type mismatch.
// Safe on a nil receiver and on a nil Type field (user-constructed values).
func (e *UnmarshalTypeError) Error() string {
	if e == nil {
		return "json: cannot unmarshal into nil target"
	}
	// SAFETY: e.Type.String() on a nil reflect.Type panics; guard like the nil receiver.
	if e.Type == nil {
		return "json: cannot unmarshal " + e.Value + " into Go value of type <nil>"
	}
	if e.Struct != "" || e.Field != "" {
		return "json: cannot unmarshal " + e.Value + " into Go struct field " + e.Struct + "." + e.Field + " of type " + e.Type.String()
	}
	return "json: cannot unmarshal " + e.Value + " into Go value of type " + e.Type.String()
}

// Unwrap returns the underlying error, if any.
func (e *UnmarshalTypeError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// UnsupportedTypeError is returned by Marshal when attempting to encode an unsupported value type.
type UnsupportedTypeError struct {
	// Type is the unsupported Go type.
	Type reflect.Type
}

// Error returns a human-readable description of the unsupported type.
// Safe on a nil receiver and on a nil Type field (user-constructed values).
func (e *UnsupportedTypeError) Error() string {
	if e == nil {
		return "json: unsupported type: nil"
	}
	// SAFETY: e.Type.String() on a nil reflect.Type panics; guard like the nil receiver.
	if e.Type == nil {
		return "json: unsupported type: <nil>"
	}
	return "json: unsupported type: " + e.Type.String()
}

// UnsupportedValueError is returned by Marshal when attempting to encode an unsupported value.
type UnsupportedValueError struct {
	// Value is the unsupported Go value.
	Value reflect.Value
	// Str is a printable form of the unsupported value.
	Str string
}

// Error returns a human-readable description of the unsupported value.
func (e *UnsupportedValueError) Error() string {
	if e == nil {
		return "json: unsupported value: nil"
	}
	return "json: unsupported value: " + e.Str
}

// MarshalerError represents an error from calling a MarshalJSON or MarshalText method.
type MarshalerError struct {
	// Type is the Go type whose MarshalJSON or MarshalText method failed.
	Type reflect.Type
	// Err is the error returned by the marshaler method.
	Err        error
	sourceFunc string
}

// Error returns a human-readable description of the marshaler failure.
// Safe on a nil receiver and on nil Type/Err fields (user-constructed values).
func (e *MarshalerError) Error() string {
	if e == nil {
		return "json: nil marshaler error"
	}
	// SAFETY: e.Type.String()/e.Err.Error() panic on nil fields; guard like the nil receiver.
	typeStr := "<nil>"
	if e.Type != nil {
		typeStr = e.Type.String()
	}
	errStr := "<nil>"
	if e.Err != nil {
		errStr = e.Err.Error()
	}
	srcFunc := e.sourceFunc
	if srcFunc == "" {
		srcFunc = "MarshalJSON"
	}
	return "json: error calling " + srcFunc + " for type " + typeStr + ": " + errStr
}

// Unwrap returns the error returned by the marshaler method.
func (e *MarshalerError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// deletedMarkerType is deliberately NON-zero-size: Go maps every heap-allocated zero-size value to the same address (runtime.zerobase),
// so a &struct{}{} sentinel would compare equal to any user *struct{} planted in a tree via Set/SetFromParsed and pointer identity would silently fail.
type deletedMarkerType struct{ _ [1]byte }

// deletedMarker is a special sentinel value used to mark array elements for deletion. It is compared by pointer identity (using ==).
//
// SECURITY: This is an unexported struct pointer to prevent external modification.
//
// Naming Convention: Uses camelCase (unexported) to prevent external packages from accessing this internal implementation detail.
// The "Marker" suffix indicates this is a sentinel value for marking items, not a data container.
//
// IMPORTANT: Do not reassign this variable. Use isDeletedMarker() for comparisons.
var deletedMarker = &deletedMarkerType{} // deleted marker - unique pointer identity

// isDeletedMarker checks if a value is the deleted marker sentinel. This is the internal function for checking deleted markers.
func isDeletedMarker(v any) bool {
	return v == deletedMarker
}

// propertyAccessResult represents the result of a property access operation
type propertyAccessResult struct {
	value  any
	exists bool
}

// ============================================================================
// INTERNAL ERROR TYPES
// These are unexported types used internally for control flow during operations. They should not be used directly by external code.
// ============================================================================

// Schema represents a JSON schema for validation. Supports a subset of JSON Schema Draft 7 for validating JSON structures.
//
// Build schemas with NewSchema(SchemaConfig{...}): the six range constraints (MinLength, MaxLength, Minimum, Maximum, MinItems, MaxItems) are gated by internal has* flags that ONLY NewSchema sets —
// a hand-written struct literal silently ignores those six fields (its other fields DO apply, which makes the gap easy to miss).
// The example below teaches the working form:
//
//	schema := json.NewSchema(json.SchemaConfig{
//	 Type:  "object",
//	 Required: []string{"name", "email"},
//	 Properties: map[string]*json.Schema{
//	  "name": json.NewSchema(json.SchemaConfig{Type: "string", MinLength: &one}),
//	  "email": json.NewSchema(json.SchemaConfig{Type: "string"}),
//	  "age": json.NewSchema(json.SchemaConfig{Type: "integer", Minimum: &zero}),
//	 },
//	})
//	err := processor.ValidateSchema(jsonStr, schema)
//
// # NOT SUPPORTED — standard JSON Schema combinators
//
// The struct's json tags exist for encoding convenience, not as a JSON Schema document
// parser: the combator keywords $ref, allOf, anyOf, oneOf, not, and patternProperties are
// NOT implemented and are SILENTLY IGNORED — Unmarshal-ing a standard JSON Schema document
// into Schema validates as if those constraints were absent (fail-open). ValidateSchema
// enforces only the fields declared below; do not point it at external schema documents
// that rely on combinators.
type Schema struct {
	// Type specifies the JSON type: "object", "array", "string", "number", "integer", "boolean",
	// "null".
	Type string `json:"type,omitempty"`

	// Properties defines the schema for each property when Type is "object".
	Properties map[string]*Schema `json:"properties,omitempty"`

	// Items defines the schema for array elements when Type is "array".
	Items *Schema `json:"items,omitempty"`

	// Required lists property names that must be present (for objects).
	Required []string `json:"required,omitempty"`

	// MinLength is the minimum string length (for strings).
	//
	// CAUTION: NOT enforced when the Schema is built as a struct literal — the enforcement is gated by an internal has* flag that only NewSchema sets.
	// Use NewSchema(SchemaConfig{... MinLength: &n ...}).
	MinLength int `json:"minLength,omitempty"`

	// MaxLength is the maximum string length (for strings).
	//
	// CAUTION: see MinLength — literal-built schemas ignore this.
	MaxLength int `json:"maxLength,omitempty"`

	// Minimum is the minimum numeric value (for numbers/integers).
	//
	// CAUTION: see MinLength — literal-built schemas ignore this.
	Minimum float64 `json:"minimum,omitempty"`

	// Maximum is the maximum numeric value (for numbers/integers).
	//
	// CAUTION: see MinLength — literal-built schemas ignore this.
	Maximum float64 `json:"maximum,omitempty"`

	// Pattern is a regex pattern that the string must match (for strings).
	Pattern string `json:"pattern,omitempty"`

	// Format specifies a semantic format: "email", "uri", "date", "date-time", etc.
	Format string `json:"format,omitempty"`

	// AdditionalProperties controls whether extra properties are allowed (for objects).
	//
	// CAUTION: the zero value REJECTS additional properties — the inverse of JSON Schema's default (additionalProperties defaults to true there).
	// A hand-written schema literal like &Schema{Type: "object"} therefore rejects every property;
	// use DefaultSchema() or NewSchema() (which set this to true) for standard JSON Schema semantics,
	// or set the field explicitly. Changing the zero-value semantics would require a *bool field —
	// a breaking change, not planned for v1.
	AdditionalProperties bool `json:"additionalProperties,omitempty"`

	// MinItems is the minimum number of items (for arrays).
	//
	// CAUTION: see MinLength — literal-built schemas ignore this.
	MinItems int `json:"minItems,omitempty"`

	// MaxItems is the maximum number of items (for arrays).
	//
	// CAUTION: see MinLength — literal-built schemas ignore this.
	MaxItems int `json:"maxItems,omitempty"`

	// UniqueItems requires all array elements to be unique (for arrays).
	UniqueItems bool `json:"uniqueItems,omitempty"`

	// Enum restricts the value to one of the specified values.
	Enum []any `json:"enum,omitempty"`

	// Const requires the value to equal this exact value.
	Const any `json:"const,omitempty"`

	// MultipleOf requires the value to be a multiple of this number.
	MultipleOf float64 `json:"multipleOf,omitempty"`

	// ExclusiveMinimum excludes the minimum value itself (for numbers).
	ExclusiveMinimum bool `json:"exclusiveMinimum,omitempty"`

	// ExclusiveMaximum excludes the maximum value itself (for numbers).
	ExclusiveMaximum bool `json:"exclusiveMaximum,omitempty"`

	// Title is a human-readable title for the schema.
	Title string `json:"title,omitempty"`

	// Description is a human-readable description of the schema.
	Description string `json:"description,omitempty"`

	// Default is the default value for the property.
	Default any `json:"default,omitempty"`

	// Examples provides example values for documentation.
	Examples []any `json:"examples,omitempty"`

	// Internal flags for tracking which constraints are explicitly set
	hasMinLength bool
	hasMaxLength bool
	hasMinimum   bool
	hasMaximum   bool
	hasMinItems  bool
	hasMaxItems  bool
	// hasConst marks a const constraint that nil Const cannot self-declare (AUDIT-003: the
	// nil sentinel made const:null unexpressible). Set by SchemaConfig.HasConst via
	// NewSchema; a struct-literal non-nil Const keeps enforcing without it.
	hasConst bool

	// compiledPattern is the lazily pre-compiled regex for Pattern.
	// patternOnce serializes the one-time compile so a shared *Schema is safe for concurrent validation;
	// patternErr caches a compile failure so it can be re-reported on every validation. (*regexp.Regexp).MatchString is itself goroutine-safe,
	// so only the compile step needs guarding.
	compiledPattern *regexp.Regexp
	patternOnce     sync.Once
	patternErr      error
}

// ValidationError represents a schema validation error. It includes the path where the error occurred and a descriptive message.
//
// ValidateSchema reports violations as its returned []ValidationError slice;
// its error return carries only parse/setup failures. Inspect the slice, not the error:
//
//	violations, err := processor.ValidateSchema(jsonStr, schema)
//	if err != nil {
//	 // parse or setup failure — handle as an error
//	}
//	for _, v := range violations {
//	 fmt.Printf("Error at %s: %s\n", v.Path, v.Message)
//	}
type ValidationError struct {
	// Path is the JSON path where the validation error occurred.
	Path string `json:"path"`
	// Message describes the validation failure.
	Message string `json:"message"`
}

// Error returns a human-readable description of the validation failure, including the JSON path when known.
// A nil receiver renders as a placeholder instead of panicking —
// matching JsonsError.Error's nil guard (a nil *ValidationError stored in an error interface must stay printable).
func (ve *ValidationError) Error() string {
	if ve == nil {
		return "validation error: nil"
	}
	if ve.Path != "" {
		return fmt.Sprintf("validation error at path '%s': %s", ve.Path, ve.Message)
	}
	return fmt.Sprintf("validation error: %s", ve.Message)
}

// =============================================================================
// Unified Result Type - Result[T]
// =============================================================================

// Result represents a type-safe operation result.
// It is a general-purpose result type: callers construct it from any operation to get Ok / Unwrap / UnwrapOr ergonomics.
//
// Example:
//
//	r := json.Result[string]{Value: "Alice", Exists: true}
//	if r.Ok() {
//	 name := r.Unwrap()
//	}
//	// With default
//	name = r.UnwrapOr("unknown")
//
// For the library's built-in typed getter — which returns T directly with a default-value fallback — see GetTyped:
//
//	name := json.GetTyped[string](data, "user.name", "unknown")
type Result[T any] struct {
	// Value is the result value (exported for backward compatibility).
	Value T
	// Exists reports whether the path exists.
	Exists bool
	// Error holds the operation failure, if any.
	Error error
}

// Ok returns true if the result is valid (no error and exists).
// NOTE: AccessResult.Ok uses a DIFFERENT predicate (Exists only — it carries no Error field);
// when migrating between the two result types, re-check Ok call sites.
func (r Result[T]) Ok() bool { return r.Error == nil && r.Exists }

// Unwrap returns the value or zero value if there's an error or value doesn't exist.
// It never panics: on error or missing path it returns the zero value of T.
// To distinguish a genuine zero value from a missing/error case, inspect the Error and Exists fields directly,
// or use UnwrapOr to supply a default.
func (r Result[T]) Unwrap() T {
	if r.Error != nil || !r.Exists {
		var zero T
		return zero
	}
	return r.Value
}

// UnwrapOr returns the value or the provided default if there's an error or value doesn't exist.
func (r Result[T]) UnwrapOr(defaultValue T) T {
	if r.Error != nil || !r.Exists {
		return defaultValue
	}
	return r.Value
}

// =============================================================================
// AccessResult - For dynamic type access with conversion methods
// =============================================================================

// AccessResult represents the result of a dynamic access operation.
// It extends Result[any] with type conversion methods for safe type handling.
//
// Example:
//
//	result := processor.SafeGet(data, "user.age")
//	age, err := result.AsInt()
//	name, err := result.AsString()
type AccessResult struct {
	// Value is the result value (exported for backward compatibility).
	Value any
	// Exists reports whether the path exists.
	Exists bool
	// Type is the runtime type name of Value (for debugging).
	Type string
}

// Ok returns true if the value exists. NOTE: unlike Result[T].Ok, there is no Error field here — this predicate is Exists alone.
func (r AccessResult) Ok() bool { return r.Exists }

// Unwrap returns the value or nil if it doesn't exist.
func (r AccessResult) Unwrap() any {
	if !r.Exists {
		return nil
	}
	return r.Value
}

// UnwrapOr returns the value or the provided default if it doesn't exist.
func (r AccessResult) UnwrapOr(defaultValue any) any {
	if !r.Exists {
		return defaultValue
	}
	return r.Value
}

// AsString safely converts the result to string. Returns ErrTypeMismatch if the value is not a string type.
// Use AsStringConverted() for explicit type conversion with formatting.
func (r AccessResult) AsString() (string, error) {
	if !r.Exists {
		return "", ErrPathNotFound
	}
	if str, ok := r.Value.(string); ok {
		return str, nil
	}
	// SECURITY: Return error for non-string types instead of silent conversion.
	// Wraps the ErrTypeMismatch sentinel (as documented) so errors.Is works.
	return "", fmt.Errorf("%w: cannot convert %T to string", ErrTypeMismatch, r.Value)
}

// AsStringConverted converts the result to string using fmt.Sprintf formatting.
// Use this when you explicitly want string representation of any type. For strict type checking,
// use AsString() instead. Returns ErrPathNotFound when the result is missing; non-string
// values are formatted via fmt.Sprintf (never ErrTypeMismatch — that error is AsString's contract).
func (r AccessResult) AsStringConverted() (string, error) {
	if !r.Exists {
		return "", ErrPathNotFound
	}
	if str, ok := r.Value.(string); ok {
		return str, nil
	}
	// Explicit conversion requested - use formatting
	return fmt.Sprintf("%v", r.Value), nil
}

// AsInt safely converts the result to int with overflow and precision checks. Unlike convertToInt,
// this method is stricter and does NOT convert bool to int. Use convertToInt directly if you need more permissive conversion.
// Type failures wrap ErrTypeMismatch so errors.Is works (matching AsString).
func (r AccessResult) AsInt() (int, error) {
	if !r.Exists {
		return 0, ErrPathNotFound
	}

	// Strict type check: bool should not convert to int
	switch r.Value.(type) {
	case bool:
		return 0, fmt.Errorf("%w: cannot convert bool to int", ErrTypeMismatch)
	}

	result, ok := convertToInt(r.Value)
	if !ok {
		return 0, fmt.Errorf("%w: cannot convert %T to int", ErrTypeMismatch, r.Value)
	}
	return result, nil
}

// AsFloat64 safely converts the result to float64 with precision checks. Unlike convertToFloat64,
// this method is stricter and does NOT convert bool to float64. Use convertToFloat64 directly if you need more permissive conversion.
// Type failures wrap ErrTypeMismatch so errors.Is works (matching AsString).
func (r AccessResult) AsFloat64() (float64, error) {
	if !r.Exists {
		return 0, ErrPathNotFound
	}

	// Strict type check: bool should not convert to float64
	switch r.Value.(type) {
	case bool:
		return 0, fmt.Errorf("%w: cannot convert bool to float64", ErrTypeMismatch)
	}

	result, ok := convertToFloat64(r.Value)
	if !ok {
		return 0, fmt.Errorf("%w: cannot convert %T to float64", ErrTypeMismatch, r.Value)
	}
	return result, nil
}

// AsBool safely converts the result to bool. Unlike the package-level conversion helpers,
// this method is stricter and only accepts bool and string values; numeric "truthiness" is not coerced here.
// For more permissive conversion (e.g., int to bool), use GetTyped[bool] on the source document,
// or parse the string form of the value yourself (strconv.ParseBool). Conversion failures wrap ErrTypeMismatch so errors.Is works (matching AsString).
func (r AccessResult) AsBool() (bool, error) {
	if !r.Exists {
		return false, ErrPathNotFound
	}

	switch v := r.Value.(type) {
	case bool:
		return v, nil
	case string:
		result, err := strconv.ParseBool(v)
		if err != nil {
			// Like the sibling As* methods, the message embeds no raw value — only the (capped)
			// offending text and strconv's short reason — so a megabyte-scale string field cannot
			// bloat logs or create a log-injection surface (errors.go errDisplayMaxLen policy).
			reason := ""
			var numErr *strconv.NumError
			if errors.As(err, &numErr) {
				reason = numErr.Err.Error()
			}
			return false, fmt.Errorf("%w: cannot convert %s to bool: %s",
				ErrTypeMismatch, truncateString(v, errDisplayMaxLen), reason)
		}
		return result, nil
	default:
		return false, fmt.Errorf("%w: cannot convert %T to bool", ErrTypeMismatch, r.Value)
	}
}

// DefaultSchema returns a default schema configuration. All zero values are omitted for brevity; only non-zero defaults are set.
func DefaultSchema() *Schema {
	return &Schema{
		Properties:           make(map[string]*Schema),
		Required:             []string{},
		AdditionalProperties: true,
	}
}

// SchemaConfig provides configuration options for creating a Schema.
//
// Constraint fields use pointers: nil means "not set" and the constraint is ignored.
// (The equivalent Schema fields are gated by internal has* flags that only NewSchema sets — see Schema.)
type SchemaConfig struct {
	// Type is the expected JSON type: "object", "array", "string", "number", "integer", "boolean",
	// or "null".
	Type string

	// Properties defines the schema for each property (for objects).
	Properties map[string]*Schema

	// Items defines the schema for array elements (for arrays).
	Items *Schema

	// Required lists property names that must be present (for objects).
	Required []string

	// MinLength is the minimum string length (for strings).
	MinLength *int

	// MaxLength is the maximum string length (for strings).
	MaxLength *int

	// Minimum is the minimum numeric value (for numbers/integers).
	Minimum *float64

	// Maximum is the maximum numeric value (for numbers/integers).
	Maximum *float64

	// Pattern is a regex the string must match (for strings).
	Pattern string

	// Format is a semantic format: "email", "uri", "date", "date-time", etc.
	Format string

	// AdditionalProperties allows extra properties when true (for objects). nil resolves to true (allowed) via NewSchema.
	AdditionalProperties *bool

	// MinItems is the minimum number of items (for arrays).
	MinItems *int

	// MaxItems is the maximum number of items (for arrays).
	MaxItems *int

	// UniqueItems requires all array elements to be unique (for arrays).
	UniqueItems bool

	// Enum restricts the value to one of the listed values.
	Enum []any

	// Const requires the value to equal this exact value.
	// nil is ambiguous between "unset" and JSON null, so const:null needs the HasConst flag
	// below (a non-nil Const enforces on its own).
	Const any

	// HasConst declares the const constraint present even when Const is nil — the only way
	// to express {"const": null} (accepts only JSON null). NewSchema copies it; a struct
	// literal with a non-nil Const enforces without it. Build schemas with NewSchema so
	// pointer constraints (MinLength, Maximum, …) are enforced — see docs/SECURITY.md.
	HasConst bool

	// MultipleOf requires the value to be a multiple of this number.
	MultipleOf *float64

	// ExclusiveMinimum excludes the minimum boundary itself (for numbers).
	ExclusiveMinimum *bool

	// ExclusiveMaximum excludes the maximum boundary itself (for numbers).
	ExclusiveMaximum *bool

	// Title is a human-readable title for the schema.
	Title string

	// Description is a human-readable description of the schema.
	Description string

	// Default is the default value for the property.
	Default any

	// Examples provides example values for documentation.
	Examples []any
}

// DefaultSchemaConfig returns the default configuration for creating a Schema.
// This follows the unified Config pattern as required by the design guidelines.
//
// Example:
//
//	cfg := json.DefaultSchemaConfig()
//	cfg.Type = "object"
//	cfg.Required = []string{"name", "email"}
//	schema := json.NewSchema(cfg)
func DefaultSchemaConfig() SchemaConfig {
	return SchemaConfig{
		AdditionalProperties: ptrBool(true),
	}
}

// ptrBool returns a pointer to a bool value. This is a helper function for SchemaConfig optional fields.
func ptrBool(v bool) *bool { return &v }

// NewSchema creates a new Schema with the provided configuration. This is the recommended way to create configured Schema instances.
//
// Example:
//
//	cfg := json.DefaultSchemaConfig()
//	cfg.Type = "object"
//	cfg.Required = []string{"name", "email"}
//	schema := json.NewSchema(cfg)
func NewSchema(cfg SchemaConfig) *Schema {
	s := &Schema{
		Type:        cfg.Type,
		Properties:  cfg.Properties,
		Items:       cfg.Items,
		Required:    cfg.Required,
		Pattern:     cfg.Pattern,
		Format:      cfg.Format,
		UniqueItems: cfg.UniqueItems,
		Enum:        cfg.Enum,
		Const:       cfg.Const,
		Title:       cfg.Title,
		Description: cfg.Description,
		Default:     cfg.Default,
		Examples:    cfg.Examples,
	}

	if cfg.Properties == nil {
		s.Properties = make(map[string]*Schema)
	}
	if cfg.Required == nil {
		s.Required = []string{}
	}

	// Set optional fields with their has* flags
	if cfg.MinLength != nil {
		s.MinLength = *cfg.MinLength
		s.hasMinLength = true
	}
	if cfg.MaxLength != nil {
		s.MaxLength = *cfg.MaxLength
		s.hasMaxLength = true
	}
	if cfg.Minimum != nil {
		s.Minimum = *cfg.Minimum
		s.hasMinimum = true
	}
	if cfg.Maximum != nil {
		s.Maximum = *cfg.Maximum
		s.hasMaximum = true
	}
	// hasConst is flagged, not inferred: nil Const is ambiguous (unset vs JSON null), so the
	// presence signal is the caller's HasConst bit (AUDIT-003 — the nil sentinel made
	// {"const": null} unexpressible and silently inert).
	s.hasConst = cfg.HasConst || cfg.Const != nil
	if cfg.AdditionalProperties != nil {
		s.AdditionalProperties = *cfg.AdditionalProperties
	} else {
		s.AdditionalProperties = true
	}
	if cfg.MinItems != nil {
		s.MinItems = *cfg.MinItems
		s.hasMinItems = true
	}
	if cfg.MaxItems != nil {
		s.MaxItems = *cfg.MaxItems
		s.hasMaxItems = true
	}
	if cfg.MultipleOf != nil {
		s.MultipleOf = *cfg.MultipleOf
	}
	if cfg.ExclusiveMinimum != nil {
		s.ExclusiveMinimum = *cfg.ExclusiveMinimum
	}
	if cfg.ExclusiveMaximum != nil {
		s.ExclusiveMaximum = *cfg.ExclusiveMaximum
	}

	return s
}

// ============================================================================
// COMPILED PATH
// Pre-parsed JSON path for fast repeated operations.
// ============================================================================

// CompiledPath represents a pre-parsed JSON path for fast repeated operations. Use Processor.CompilePath() to create instances.
//
// Example:
//
//	cp, err := processor.CompilePath("users[0].name")
//	defer cp.Release()
//	value, err := processor.GetCompiled(jsonStr, cp)
type CompiledPath = internal.CompiledPath

// ============================================================================
// MERGE CONFIGURATION
// Configuration types for JSON merge operations with union/intersection/difference modes.
// ============================================================================

// MergeMode defines the merge strategy for combining JSON objects and arrays.
// This is a type alias to internal.MergeMode to ensure consistency across the codebase.
type MergeMode = internal.MergeMode

// Merge mode constants - re-exported from internal package for public API
const (
	// MergeUnion performs union merge - combines all keys/elements (default). For objects: all keys from both,
	// conflicts resolved by override value. For arrays: all elements from both with deduplication.
	MergeUnion = internal.MergeUnion

	// MergeIntersection performs intersection merge - only common keys/elements. For objects: only keys present in both,
	// values from override. For arrays: only elements present in both arrays.
	MergeIntersection = internal.MergeIntersection

	// MergeDifference performs difference merge - keys/elements only in base. For objects: keys in base but not in override.
	// For arrays: elements in base but not in override.
	MergeDifference = internal.MergeDifference
)
