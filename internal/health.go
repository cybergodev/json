package internal

import (
	"fmt"
	"runtime"
	"strings"
	"time"
)

const (
	defaultMaxMemoryBytes      = 1024 * 1024 * 1024 // 1GB
	defaultMaxErrorRatePercent = 10.0               // 10%
)

// HealthChecker provides health checking functionality for the JSON processor
type HealthChecker struct {
	metrics             *MetricsCollector
	maxMemoryBytes      uint64
	maxErrorRatePercent float64
}

// HealthCheckerConfig holds configuration for health checker
type HealthCheckerConfig struct {
	// MaxMemoryBytes is the memory usage limit for the memory check; <= 0 uses the default (1GB).
	MaxMemoryBytes uint64
	// MaxErrorRatePercent is the error rate limit in percent;
	// outside (0, 100] the default (10%) applies.
	MaxErrorRatePercent float64
}

// NewHealthChecker creates a new health checker with optional custom thresholds.
// Invalid thresholds are silently replaced by the defaults —
// MaxMemoryBytes <= 0 falls back to defaultMaxMemoryBytes,
// and MaxErrorRatePercent outside (0, 100] falls back to defaultMaxErrorRatePercent.
// The caller cannot distinguish "configured" from "ignored"; there is no error return.
func NewHealthChecker(metrics *MetricsCollector, config *HealthCheckerConfig) *HealthChecker {
	maxMemory := uint64(defaultMaxMemoryBytes)
	maxErrorRate := defaultMaxErrorRatePercent

	if config != nil {
		if config.MaxMemoryBytes > 0 {
			maxMemory = config.MaxMemoryBytes
		}
		if config.MaxErrorRatePercent > 0 && config.MaxErrorRatePercent <= 100 {
			maxErrorRate = config.MaxErrorRatePercent
		}
	}

	return &HealthChecker{
		metrics:             metrics,
		maxMemoryBytes:      maxMemory,
		maxErrorRatePercent: maxErrorRate,
	}
}

// CheckHealth performs health checks and returns overall status
func (hc *HealthChecker) CheckHealth() HealthStatus {
	// One shared snapshot: all three checks read the same GetMetrics result
	// and cannot disagree within a single verdict. Each independent snapshot
	// would allocate a fresh errorsByType map + copy a full runtime.MemStats.
	var snapshot Metrics
	if hc.metrics != nil {
		snapshot = hc.metrics.GetMetrics()
	}

	checks := map[string]CheckResult{
		"metrics":    hc.checkMetrics(snapshot),
		"memory":     hc.checkMemoryUsage(snapshot),
		"error_rate": hc.checkErrorRates(snapshot),
	}

	// Calculate overall health
	overall := true
	for _, result := range checks {
		if !result.Healthy {
			overall = false
			break
		}
	}

	return HealthStatus{
		Timestamp: time.Now(),
		Healthy:   overall,
		Checks:    checks,
	}
}

// checkMetrics verifies metrics collection is working
func (hc *HealthChecker) checkMetrics(snapshot Metrics) CheckResult {
	if hc.metrics == nil {
		return CheckResult{
			Healthy: false,
			Message: "Metrics collector not initialized",
		}
	}

	if snapshot.TotalOperations < 0 {
		return CheckResult{
			Healthy: false,
			Message: "Invalid metrics data detected",
		}
	}

	return CheckResult{
		Healthy: true,
		Message: fmt.Sprintf("Metrics healthy: %d operations processed", snapshot.TotalOperations),
	}
}

// checkMemoryUsage checks if memory usage is within acceptable limits
func (hc *HealthChecker) checkMemoryUsage(snapshot Metrics) CheckResult {
	// Use cached memory stats from MetricsCollector to avoid STW pause.
	// Stats are refreshed lazily at most once every 5 seconds.
	var alloc uint64
	if hc.metrics != nil {
		alloc = snapshot.RuntimeMemStats.Alloc
	}
	if alloc == 0 {
		// Fallback: direct read when no metrics collector is available, or when the collector
		// exists but has not recorded an operation yet (RuntimeMemStats is only refreshed
		// inside RecordOperation) — the cached zero would otherwise report Healthy regardless
		// of actual usage.
		var memStats runtime.MemStats
		runtime.ReadMemStats(&memStats)
		alloc = memStats.Alloc
	}

	const mbDivisor = 1024 * 1024
	allocMB := float64(alloc) / mbDivisor
	limitMB := float64(hc.maxMemoryBytes) / mbDivisor

	if alloc > hc.maxMemoryBytes {
		return CheckResult{
			Healthy: false,
			Message: fmt.Sprintf("High memory usage: %.2f MB (limit: %.2f MB)", allocMB, limitMB),
		}
	}

	return CheckResult{
		Healthy: true,
		Message: fmt.Sprintf("Memory: %.2f MB (%.1f%% of limit)", allocMB, (allocMB/limitMB)*100),
	}
}

// checkErrorRates checks if error rates are within acceptable limits
func (hc *HealthChecker) checkErrorRates(snapshot Metrics) CheckResult {
	if hc.metrics == nil {
		return CheckResult{
			Healthy: false,
			Message: "Cannot check error rates: metrics not available",
		}
	}

	total := snapshot.TotalOperations
	failed := snapshot.FailedOps

	if total == 0 {
		return CheckResult{
			Healthy: true,
			Message: "No operations processed yet",
		}
	}

	errorRate := float64(failed) / float64(total) * 100.0

	if errorRate > hc.maxErrorRatePercent {
		return CheckResult{
			Healthy: false,
			Message: fmt.Sprintf("High error rate: %.2f%% (limit: %.1f%%)", errorRate, hc.maxErrorRatePercent),
		}
	}

	return CheckResult{
		Healthy: true,
		Message: fmt.Sprintf("Error rate healthy: %.2f%% (%d/%d)", errorRate, failed, total),
	}
}

// HealthStatus represents the health status of the processor
type HealthStatus struct {
	// Timestamp is the time the status was computed.
	Timestamp time.Time `json:"timestamp"`
	// Healthy is the overall verdict: true when every check in Checks passed.
	Healthy bool `json:"healthy"`
	// Checks holds the per-check results keyed by check name ("metrics", "memory", "error_rate").
	Checks map[string]CheckResult `json:"checks"`
}

// CheckResult represents the result of a single health check
type CheckResult struct {
	// Healthy reports whether this check passed.
	Healthy bool `json:"healthy"`
	// Message is a human-readable description of the check outcome.
	Message string `json:"message"`
}

// getSummary returns a formatted summary of the health status
//
// Currently test-only: the root package converts internal.HealthStatus to its own type.
func (hs *HealthStatus) getSummary() string {
	status := "HEALTHY"
	if !hs.Healthy {
		status = "UNHEALTHY"
	}

	// Pre-calculate size for better performance
	estimatedSize := 100 + len(hs.Checks)*80
	var b strings.Builder
	b.Grow(estimatedSize)

	b.WriteString("Health Status: ")
	b.WriteString(status)
	b.WriteString(" (checked at ")
	b.WriteString(hs.Timestamp.Format(time.RFC3339))
	b.WriteString(")\n")

	for checkName, result := range hs.Checks {
		if result.Healthy {
			b.WriteString("  ✓ ")
		} else {
			b.WriteString("  ✗ ")
		}
		b.WriteString(checkName)
		b.WriteString(": ")
		b.WriteString(result.Message)
		b.WriteByte('\n')
	}

	return b.String()
}

// getFailedChecks returns a list of failed health check names
//
// Currently test-only.
func (hs *HealthStatus) getFailedChecks() []string {
	var failed []string
	for name, result := range hs.Checks {
		if !result.Healthy {
			failed = append(failed, name)
		}
	}
	return failed
}
