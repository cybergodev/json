package internal

import "time"

// Unified constants for the JSON library These constants are used across multiple files to ensure consistency IMPORTANT: These are the single source of truth - do not duplicate in other packages

const (
	// Depth limits for various operations.

	// MaxDeepMergeDepth caps merge recursion, ALIGNED with MaxNestingDepth:
	// every input the validation funnel accepts (bounded by MaxNestingDepthSecurity ≤ the same cap) now merges fully —
	// the previous 100 silently fail-opened (returned the override subtree verbatim) for 101-200-deep accepted inputs.
	// The cap remains defensive only.
	MaxDeepMergeDepth = MaxNestingDepth
	// MaxPathParseDepth is the maximum depth for path parsing.
	MaxPathParseDepth = 100
	// MaxNestingDepth is the maximum JSON nesting depth for security validation.
	MaxNestingDepth = 200
	// MaxSensitiveDataDepth is the maximum depth for sensitive data detection.
	MaxSensitiveDataDepth = 10

	// Path and cache limits.

	// MaxPathLength is the maximum path length for security (single source of truth).
	MaxPathLength = 5000

	// MaxArrayIndex bounds array indices AND slice steps parsed from paths —
	// it is the memory-amplification budget for a single path segment.
	// A near-MaxInt slice step overflows the consumers' `i += step` loops into negative indices,
	// so steps are clamped to this value at parse time; |step| >= segment width is semantically identical to the clamped value everywhere.
	// Exported so the root package's maxArrayExtension aliases this value, instead of re-declaring the number.
	MaxArrayIndex = 1000000

	// ============================================================================
	// POOL SIZE LIMITS - Single source of truth for all resource pools
	// These limits prevent memory bloat while maintaining good pool hit rates
	// ============================================================================

	// Buffer pool limits (for []byte).

	// MinPoolBufferSize is the minimum capacity to pool (smaller buffers not worth pooling).
	MinPoolBufferSize = 256
	// MaxPoolBufferSize is the upper bound on pooled byte-slice capacity.
	// The encoder and HTML-escape pools retain only up to MaxPoolBufferSize/4 (8KB) —
	// escaping/encoding outputs of the full 32KB are discarded. Tune the per-pool divisors where the pools are defined,
	// not here.
	MaxPoolBufferSize = 32768

	// memStatsThrottleInterval is the shared minimum interval between runtime.ReadMemStats calls —
	// single source for health.Health's fallback sampler (fallbackMemStatsInterval) and GetMetrics'
	// per-collector CAS gate (memStatsRefreshInterval), so the two staleness windows cannot drift apart.
	memStatsThrottleInterval = 5 * time.Second
)
