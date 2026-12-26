package internal

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// MetricsCollector collects and provides performance metrics for the JSON processor
type MetricsCollector struct {
	totalOperations      int64
	successfulOps        int64
	failedOps            int64
	cacheHits            int64
	cacheMisses          int64
	totalProcessingTime  int64
	maxProcessingTime    int64
	minProcessingTime    int64
	totalMemoryAllocated int64
	peakMemoryUsage      int64
	// cumulativeMemoryUsage tracks total memory allocated (never decreases).
	// Exposed as CurrentMemoryUsage in the Metrics struct for API compatibility.
	cumulativeMemoryUsage int64
	activeConcurrentOps   int64
	maxConcurrentOps      int64
	errorsByType          sync.Map
	startTime             time.Time
	// errorsMu protects errorsByType during Reset to prevent data race Uses RWMutex so RecordError (RLock) and Reset (Lock) are properly synchronized
	errorsMu sync.RWMutex
	// Cached runtime memory stats to avoid STW on every GetMetrics call.
	// Refreshed lazily in maybeRefreshMemStats with a minimum interval.
	lastMemStats   atomic.Int64 // unix nano of last refresh
	cachedMemStats atomic.Pointer[runtime.MemStats]
}

// NewMetricsCollector creates a new metrics collector
func NewMetricsCollector() *MetricsCollector {
	return &MetricsCollector{
		errorsByType:      sync.Map{},
		startTime:         time.Now(),
		minProcessingTime: -1, // -1 means not yet recorded
	}
}

// memStatsRefreshInterval is the minimum interval between runtime.ReadMemStats calls.
// This avoids frequent STW pauses while still providing reasonably fresh data.
// Aliases the shared throttle (constants.go) — staleness parity with health.go's fallback sampler is structural.
const memStatsRefreshInterval = int64(memStatsThrottleInterval)

// RecordOperation records a completed operation
func (mc *MetricsCollector) RecordOperation(duration time.Duration, success bool, memoryUsed int64) {
	atomic.AddInt64(&mc.totalOperations, 1)

	if success {
		atomic.AddInt64(&mc.successfulOps, 1)
	} else {
		atomic.AddInt64(&mc.failedOps, 1)
	}

	durationNs := duration.Nanoseconds()
	if durationNs > 0 {
		atomic.AddInt64(&mc.totalProcessingTime, durationNs)
		updateMax(&mc.maxProcessingTime, durationNs)
	}
	// Always update min (including zero-duration ops) since the sentinel is -1
	updateMin(&mc.minProcessingTime, durationNs)

	if memoryUsed > 0 {
		atomic.AddInt64(&mc.totalMemoryAllocated, memoryUsed)
		atomic.AddInt64(&mc.cumulativeMemoryUsage, memoryUsed)
		// Peak tracks the per-operation memoryUsed high-water mark, NOT the monotone CUMULATIVE
		// counter — a cumulative maximum always equals its current value, so "Peak" would carry
		// no independent signal and would always equal CurrentMemoryUsage.
		updateMax(&mc.peakMemoryUsage, memoryUsed)
	}

	// Lazily refresh cached memory stats to avoid STW in GetMetrics
	mc.maybeRefreshMemStats()
}

// maybeRefreshMemStats refreshes the cached runtime.MemStats if enough time has elapsed since the last refresh.
// Uses CAS to ensure only one goroutine performs the refresh, avoiding duplicate STW pauses.
func (mc *MetricsCollector) maybeRefreshMemStats() {
	now := time.Now().UnixNano()
	last := mc.lastMemStats.Load()
	if now-last < memStatsRefreshInterval {
		return
	}
	if !mc.lastMemStats.CompareAndSwap(last, now) {
		return // another goroutine is already refreshing
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	// Serialize the publish with Reset(): a Reset that runs during ReadMemStats clears
	// lastMemStats to 0 and nils the cache under errorsMu. Re-checking our own CAS
	// timestamp under that same lock drops a snapshot that predates the reset —
	// without this, Reset could be followed indefinitely by a pre-Reset
	// process-memory figure (the refresh only re-arms on the next RecordOperation).
	mc.errorsMu.Lock()
	if mc.lastMemStats.Load() == now {
		mc.cachedMemStats.Store(&ms)
	}
	mc.errorsMu.Unlock()
}

// RecordCacheHit records a cache hit
func (mc *MetricsCollector) RecordCacheHit() {
	atomic.AddInt64(&mc.cacheHits, 1)
}

// RecordCacheMiss records a cache miss
func (mc *MetricsCollector) RecordCacheMiss() {
	atomic.AddInt64(&mc.cacheMisses, 1)
}

// StartConcurrentOperation records the start of a concurrent operation
func (mc *MetricsCollector) StartConcurrentOperation() {
	current := atomic.AddInt64(&mc.activeConcurrentOps, 1)
	updateMax(&mc.maxConcurrentOps, current)
}

// EndConcurrentOperation records the end of a concurrent operation
func (mc *MetricsCollector) EndConcurrentOperation() {
	atomic.AddInt64(&mc.activeConcurrentOps, -1)
}

// RecordError records an error by type. Uses RLock to synchronize with Reset() which replaces the entire map.
// Currently TEST-ONLY: no production path calls a recording variant (see processor_logging.go's disclosure),
// so Metrics.ErrorsByType is empty in production; wire incrementErrorCount here if that ever changes.
func (mc *MetricsCollector) RecordError(errorType string) {
	mc.errorsMu.RLock()
	defer mc.errorsMu.RUnlock()
	actual, _ := mc.errorsByType.LoadOrStore(errorType, new(int64))
	counter := actual.(*int64)
	atomic.AddInt64(counter, 1)
}

// GetMetrics returns current metrics with runtime stats
func (mc *MetricsCollector) GetMetrics() Metrics {
	totalOps := atomic.LoadInt64(&mc.totalOperations)
	totalTime := atomic.LoadInt64(&mc.totalProcessingTime)

	var avgProcessingTime time.Duration
	if totalOps > 0 {
		avgProcessingTime = time.Duration(totalTime / totalOps)
	}

	// Acquire read lock for consistent snapshot of errorsByType. Reset() replaces the entire
	// sync.Map under write lock, so without this we could iterate over a stale/partial map
	// during a reset.
	mc.errorsMu.RLock()
	errorsByType := make(map[string]int64)
	mc.errorsByType.Range(func(key, value any) bool {
		if k, ok := key.(string); ok {
			if v, ok := value.(*int64); ok {
				errorsByType[k] = atomic.LoadInt64(v)
			}
		}
		return true
	})
	// Read startTime under the same RLock that guards Reset()'s write to it.
	// time.Time is a multi-word struct; reading it without synchronization races
	// with Reset()'s assignment and can produce a torn read (DATA RACE).
	uptime := time.Since(mc.startTime)
	mc.errorsMu.RUnlock()

	metrics := Metrics{
		TotalOperations:      totalOps,
		SuccessfulOps:        atomic.LoadInt64(&mc.successfulOps),
		FailedOps:            atomic.LoadInt64(&mc.failedOps),
		CacheHits:            atomic.LoadInt64(&mc.cacheHits),
		CacheMisses:          atomic.LoadInt64(&mc.cacheMisses),
		TotalProcessingTime:  time.Duration(totalTime),
		AvgProcessingTime:    avgProcessingTime,
		MaxProcessingTime:    time.Duration(atomic.LoadInt64(&mc.maxProcessingTime)),
		MinProcessingTime:    minProcessingTimeToDuration(atomic.LoadInt64(&mc.minProcessingTime)),
		TotalMemoryAllocated: atomic.LoadInt64(&mc.totalMemoryAllocated),
		PeakMemoryUsage:      atomic.LoadInt64(&mc.peakMemoryUsage),
		CurrentMemoryUsage:   atomic.LoadInt64(&mc.cumulativeMemoryUsage),
		ActiveConcurrentOps:  atomic.LoadInt64(&mc.activeConcurrentOps),
		MaxConcurrentOps:     atomic.LoadInt64(&mc.maxConcurrentOps),
		Uptime:               uptime,
		ErrorsByType:         errorsByType,
	}

	// Use cached memory stats instead of triggering STW with runtime.ReadMemStats.
	// Stats are refreshed lazily in RecordOperation at most once every 5 seconds.
	if p := mc.cachedMemStats.Load(); p != nil {
		metrics.RuntimeMemStats = *p
	}
	return metrics
}

// Reset resets all metrics
func (mc *MetricsCollector) Reset() {
	atomic.StoreInt64(&mc.totalOperations, 0)
	atomic.StoreInt64(&mc.successfulOps, 0)
	atomic.StoreInt64(&mc.failedOps, 0)
	atomic.StoreInt64(&mc.cacheHits, 0)
	atomic.StoreInt64(&mc.cacheMisses, 0)
	atomic.StoreInt64(&mc.totalProcessingTime, 0)
	atomic.StoreInt64(&mc.maxProcessingTime, 0)
	atomic.StoreInt64(&mc.minProcessingTime, -1) // Reset to not-yet-recorded
	atomic.StoreInt64(&mc.totalMemoryAllocated, 0)
	atomic.StoreInt64(&mc.peakMemoryUsage, 0)
	atomic.StoreInt64(&mc.cumulativeMemoryUsage, 0)
	// activeConcurrentOps is deliberately NOT reset: it tracks LIVE in-flight operations, not
	// a cumulative total. Resetting it to 0 while operations are still running would push
	// the counter negative on every subsequent EndConcurrentOperation.
	atomic.StoreInt64(&mc.maxConcurrentOps, 0)
	// Drop the cached runtime.MemStats snapshot and its refresh timestamp, replace
	// errorsByType and startTime — all in ONE critical section (two adjacent Lock
	// windows let a concurrent GetMetrics observe the new startTime with the old
	// errorsByType). The memstats drop pairs with maybeRefreshMemStats's publish-side
	// re-check: a refresh whose ReadMemStats was in flight during this Reset re-checks the
	// timestamp under the same lock and drops its pre-Reset snapshot instead of republishing
	// it. GetMetrics otherwise keeps reporting the pre-Reset process memory indefinitely —
	// the refresh is driven by RecordOperation's interval check, so with no post-Reset
	// operations the stale snapshot is never replaced. Storing 0 lets the next
	// maybeRefreshMemStats CAS succeed immediately. GetMetrics() reads errorsByType and
	// startTime under errorsMu.RLock(), so the writes must occur under the matching Lock to
	// avoid a torn read of the multi-word time.Time (DATA RACE).
	mc.errorsMu.Lock()
	mc.lastMemStats.Store(0)
	mc.cachedMemStats.Store(nil)
	mc.errorsByType = sync.Map{}
	mc.startTime = time.Now()
	mc.errorsMu.Unlock()
}

// Metrics represents collected performance metrics
type Metrics struct {
	// Operation metrics
	TotalOperations int64 `json:"total_operations"`
	// SuccessfulOps counts operations recorded with success=true.
	SuccessfulOps int64 `json:"successful_ops"`
	// FailedOps counts operations recorded with success=false.
	FailedOps int64 `json:"failed_ops"`
	// CacheHits counts cache hits reported via RecordCacheHit.
	CacheHits int64 `json:"cache_hits"`
	// CacheMisses counts cache misses reported via RecordCacheMiss.
	CacheMisses int64 `json:"cache_misses"`

	// Performance metrics
	TotalProcessingTime time.Duration `json:"total_processing_time"`
	// AvgProcessingTime is the mean processing time per operation; 0 before the first operation.
	AvgProcessingTime time.Duration `json:"avg_processing_time"`
	// MaxProcessingTime is the longest recorded operation duration.
	MaxProcessingTime time.Duration `json:"max_processing_time"`
	// MinProcessingTime is the shortest recorded operation duration; 0 before the first record.
	MinProcessingTime time.Duration `json:"min_processing_time"`

	// Memory metrics
	TotalMemoryAllocated int64 `json:"total_memory_allocated"`
	// PeakMemoryUsage is the per-operation memory high-water mark, not the cumulative total.
	PeakMemoryUsage int64 `json:"peak_memory_usage"`
	// CurrentMemoryUsage is cumulative memory allocated across operations; it never decreases.
	CurrentMemoryUsage int64 `json:"current_memory_usage"`

	// Concurrency metrics
	ActiveConcurrentOps int64 `json:"active_concurrent_ops"`
	// MaxConcurrentOps is the peak number of in-flight operations observed.
	MaxConcurrentOps int64 `json:"max_concurrent_ops"`

	// Runtime metrics
	RuntimeMemStats runtime.MemStats `json:"runtime_mem_stats"`
	// Uptime is the time since collector creation or the last Reset.
	Uptime time.Duration `json:"uptime"`
	// ErrorsByType counts recorded errors, keyed by error type.
	ErrorsByType map[string]int64 `json:"errors_by_type"`
}

// minProcessingTimeToDuration converts the stored min value to time.Duration. Returns 0 if no operations have been recorded yet (sentinel: -1).
func minProcessingTimeToDuration(val int64) time.Duration {
	if val < 0 {
		return 0
	}
	return time.Duration(val)
}

// updateMax atomically updates target to value if value is greater
func updateMax(target *int64, value int64) {
	for {
		current := atomic.LoadInt64(target)
		if value <= current || atomic.CompareAndSwapInt64(target, current, value) {
			return
		}
	}
}

// updateMin atomically updates target to value if value is smaller.
// Handles sentinel value -1 (meaning "not yet recorded") by always updating.
func updateMin(target *int64, value int64) {
	for {
		current := atomic.LoadInt64(target)
		// Update when the sentinel (-1, "not yet recorded") is present OR when value is a new
		// minimum. Short-circuiting on `current < 0` without updating would leave the sentinel
		// in place and report MinProcessingTime as 0 forever.
		if current >= 0 && value >= current {
			return
		}
		if atomic.CompareAndSwapInt64(target, current, value) {
			return
		}
	}
}
