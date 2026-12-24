package internal

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// ============================================================================
// NewHealthChecker TESTS
// ============================================================================

// TestNewHealthChecker merges the former TestNewHealthChecker_{DefaultConfig, CustomConfig,
// NilMetrics, PartialConfig, BoundaryValues} into one constructor table. Invalid thresholds
// are silently replaced by the defaults (AD-002 P3, disclosed on NewHealthChecker):
// MaxMemoryBytes <= 0 and MaxErrorRatePercent outside (0, 100] both fall back.
func TestNewHealthChecker(t *testing.T) {
	mb := func(m uint64) uint64 { return m * 1024 * 1024 } // MiB

	tests := []struct {
		name              string
		useMetrics        bool
		config            *HealthCheckerConfig
		expectedMemory    uint64
		expectedErrorRate float64
	}{
		{"nil config uses defaults", true, nil, defaultMaxMemoryBytes, defaultMaxErrorRatePercent},
		{"custom both fields", true, &HealthCheckerConfig{MaxMemoryBytes: mb(512), MaxErrorRatePercent: 5.0}, mb(512), 5.0},
		{"nil metrics", false, nil, defaultMaxMemoryBytes, defaultMaxErrorRatePercent},
		{"only MaxMemoryBytes", true, &HealthCheckerConfig{MaxMemoryBytes: mb(256)}, mb(256), defaultMaxErrorRatePercent},
		{"only MaxErrorRatePercent", true, &HealthCheckerConfig{MaxErrorRatePercent: 20.0}, defaultMaxMemoryBytes, 20.0},
		{"zero MaxMemoryBytes uses default", true, &HealthCheckerConfig{MaxErrorRatePercent: 15.0}, defaultMaxMemoryBytes, 15.0},
		{"zero MaxErrorRatePercent uses default", true, &HealthCheckerConfig{MaxMemoryBytes: mb(100)}, mb(100), defaultMaxErrorRatePercent},
		{"MaxErrorRatePercent over 100 uses default", true, &HealthCheckerConfig{MaxErrorRatePercent: 150.0}, defaultMaxMemoryBytes, defaultMaxErrorRatePercent},
		{"negative MaxErrorRatePercent uses default", true, &HealthCheckerConfig{MaxErrorRatePercent: -5.0}, defaultMaxMemoryBytes, defaultMaxErrorRatePercent},
		{"MaxErrorRatePercent exactly 100 kept", true, &HealthCheckerConfig{MaxErrorRatePercent: 100.0}, defaultMaxMemoryBytes, 100.0},
		{"MaxErrorRatePercent slightly above 100 uses default", true, &HealthCheckerConfig{MaxErrorRatePercent: 100.1}, defaultMaxMemoryBytes, defaultMaxErrorRatePercent},
		{"very large MaxMemoryBytes kept", true, &HealthCheckerConfig{MaxMemoryBytes: 1 << 62}, 1 << 62, defaultMaxErrorRatePercent},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var metrics *MetricsCollector
			if tt.useMetrics {
				metrics = NewMetricsCollector()
			}
			hc := NewHealthChecker(metrics, tt.config)
			if hc == nil {
				t.Fatal("NewHealthChecker returned nil")
			}
			if hc.metrics != metrics {
				t.Error("metrics not set correctly")
			}
			if hc.maxMemoryBytes != tt.expectedMemory {
				t.Errorf("expected maxMemoryBytes %d, got %d", tt.expectedMemory, hc.maxMemoryBytes)
			}
			if hc.maxErrorRatePercent != tt.expectedErrorRate {
				t.Errorf("expected maxErrorRatePercent %.1f, got %.1f", tt.expectedErrorRate, hc.maxErrorRatePercent)
			}
		})
	}
}

// ============================================================================
// CheckHealth TESTS
// ============================================================================

func TestCheckHealth_AllHealthy(t *testing.T) {
	metrics := NewMetricsCollector()
	// Record some successful operations
	metrics.RecordOperation(100*time.Millisecond, true, 1024)
	metrics.RecordOperation(50*time.Millisecond, true, 512)

	hc := NewHealthChecker(metrics, nil)
	status := hc.CheckHealth()

	if !status.Healthy {
		t.Error("expected overall health to be true")
	}
	if status.Timestamp.IsZero() {
		t.Error("timestamp should not be zero")
	}
	if len(status.Checks) != 3 {
		t.Errorf("expected 3 checks, got %d", len(status.Checks))
	}

	for name, check := range status.Checks {
		if !check.Healthy {
			t.Errorf("check %q should be healthy: %s", name, check.Message)
		}
	}
}

func TestCheckHealth_NilMetrics(t *testing.T) {
	hc := NewHealthChecker(nil, nil)
	status := hc.CheckHealth()

	// Should be unhealthy because metrics is nil
	if status.Healthy {
		t.Error("expected overall health to be false with nil metrics")
	}

	// metrics and error_rate checks should fail
	if status.Checks["metrics"].Healthy {
		t.Error("metrics check should fail with nil metrics")
	}
	if status.Checks["error_rate"].Healthy {
		t.Error("error_rate check should fail with nil metrics")
	}
}

func TestCheckHealth_HighErrorRate(t *testing.T) {
	metrics := NewMetricsCollector()
	// Record operations with high failure rate (>10%)
	for i := 0; i < 20; i++ {
		metrics.RecordOperation(10*time.Millisecond, false, 0) // failures
	}
	for i := 0; i < 10; i++ {
		metrics.RecordOperation(10*time.Millisecond, true, 0) // successes
	}

	config := &HealthCheckerConfig{MaxErrorRatePercent: 10.0}
	hc := NewHealthChecker(metrics, config)
	status := hc.CheckHealth()

	// Should be unhealthy due to high error rate (66.67%)
	if status.Healthy {
		t.Error("expected overall health to be false with high error rate")
	}
	if status.Checks["error_rate"].Healthy {
		t.Error("error_rate check should fail with high error rate")
	}
}

// ============================================================================
// checkMetrics TESTS
// ============================================================================

func TestCheckMetrics_NilMetrics(t *testing.T) {
	hc := NewHealthChecker(nil, nil)
	result := hc.checkMetrics(Metrics{})

	if result.Healthy {
		t.Error("expected unhealthy with nil metrics")
	}
	if !strings.Contains(result.Message, "not initialized") {
		t.Errorf("unexpected message: %s", result.Message)
	}
}

func TestCheckMetrics_ValidMetrics(t *testing.T) {
	metrics := NewMetricsCollector()
	metrics.RecordOperation(100*time.Millisecond, true, 1024)

	hc := NewHealthChecker(metrics, nil)
	result := hc.checkMetrics(metrics.GetMetrics())

	if !result.Healthy {
		t.Errorf("expected healthy with valid metrics: %s", result.Message)
	}
	if !strings.Contains(result.Message, "operations processed") {
		t.Errorf("unexpected message: %s", result.Message)
	}
}

// TestCheckMetrics_NegativeSnapshot pins the corrupt-snapshot guard
// (health.go:96-101): a negative TotalOperations means invalid metrics data
// and must fail the check even though the collector itself is wired up.
func TestCheckMetrics_NegativeSnapshot(t *testing.T) {
	metrics := NewMetricsCollector()
	hc := NewHealthChecker(metrics, nil)
	result := hc.checkMetrics(Metrics{TotalOperations: -1})

	if result.Healthy {
		t.Errorf("expected unhealthy with negative TotalOperations: %s", result.Message)
	}
	if !strings.Contains(result.Message, "Invalid metrics data") {
		t.Errorf("unexpected message: %s", result.Message)
	}
}

// ============================================================================
// checkMemoryUsage TESTS
// ============================================================================

func TestCheckMemoryUsage_WithinLimit(t *testing.T) {
	metrics := NewMetricsCollector()
	config := &HealthCheckerConfig{
		MaxMemoryBytes: 10 * 1024 * 1024 * 1024, // 10GB - very high limit
	}
	hc := NewHealthChecker(metrics, config)
	result := hc.checkMemoryUsage(metrics.GetMetrics())

	if !result.Healthy {
		t.Errorf("expected healthy memory check: %s", result.Message)
	}
	// Message-format checks folded in from the former TestCheckMemoryUsage_MessageFormat:
	// both the "Memory:" prefix and the MB unit must appear.
	if !strings.Contains(result.Message, "Memory:") {
		t.Errorf("unexpected message format: %s", result.Message)
	}
	if !strings.Contains(result.Message, "MB") {
		t.Errorf("message should contain MB: %s", result.Message)
	}
}

// TestCheckMemoryUsage_OverLimit pins the unhealthy branch (health.go:131-136):
// with a 1-byte limit every live allocation exceeds it, so the check must
// report "High memory usage" and Healthy=false.
func TestCheckMemoryUsage_OverLimit(t *testing.T) {
	metrics := NewMetricsCollector()
	hc := NewHealthChecker(metrics, &HealthCheckerConfig{MaxMemoryBytes: 1})
	result := hc.checkMemoryUsage(metrics.GetMetrics())

	if result.Healthy {
		t.Errorf("expected unhealthy memory check with 1-byte limit: %s", result.Message)
	}
	if !strings.Contains(result.Message, "High memory usage") {
		t.Errorf("unexpected message: %s", result.Message)
	}
}

// ============================================================================
// checkErrorRates TESTS
// ============================================================================

func TestCheckErrorRates_NilMetrics(t *testing.T) {
	hc := NewHealthChecker(nil, nil)
	result := hc.checkErrorRates(Metrics{})

	if result.Healthy {
		t.Error("expected unhealthy with nil metrics")
	}
	if !strings.Contains(result.Message, "metrics not available") {
		t.Errorf("unexpected message: %s", result.Message)
	}
}

// TestCheckErrorRates merges the former per-rate tests (NoOperations, LowErrorRate,
// HighErrorRate, ExactThreshold, AllSuccesses, AllFailures) into one {successes, failures,
// maxRate, wantHealthy} threshold table. The comparison is strictly `errorRate > maxRate`
// (health.go:165), so the exact threshold and both 0%/100% boundaries are pinned.
func TestCheckErrorRates(t *testing.T) {
	tests := []struct {
		name           string
		successes      int
		failures       int
		maxRatePercent float64
		wantHealthy    bool
		wantMsgSubstr  string
	}{
		{"no operations", 0, 0, 10.0, true, "No operations"},
		{"zero percent error", 100, 0, 10.0, true, "healthy"},
		{"low error rate 5%", 95, 5, 10.0, true, "healthy"},
		{"exact threshold 10%", 90, 10, 10.0, true, "healthy"}, // not > threshold
		{"high error rate 50%", 50, 50, 10.0, false, "High error rate"},
		{"all failures 100%", 0, 100, 10.0, false, "High error rate"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metrics := NewMetricsCollector()
			for i := 0; i < tt.successes; i++ {
				metrics.RecordOperation(10*time.Millisecond, true, 0)
			}
			for i := 0; i < tt.failures; i++ {
				metrics.RecordOperation(10*time.Millisecond, false, 0)
			}

			hc := NewHealthChecker(metrics, &HealthCheckerConfig{MaxErrorRatePercent: tt.maxRatePercent})
			result := hc.checkErrorRates(metrics.GetMetrics())

			if result.Healthy != tt.wantHealthy {
				t.Errorf("Healthy = %v, want %v: %s", result.Healthy, tt.wantHealthy, result.Message)
			}
			if !strings.Contains(result.Message, tt.wantMsgSubstr) {
				t.Errorf("message %q does not contain %q", result.Message, tt.wantMsgSubstr)
			}
		})
	}
}

// ============================================================================
// HealthStatus.GetSummary TESTS
// ============================================================================

func TestHealthStatus_GetSummary_Healthy(t *testing.T) {
	status := HealthStatus{
		Timestamp: time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC),
		Healthy:   true,
		Checks: map[string]CheckResult{
			"metrics":    {Healthy: true, Message: "All good"},
			"memory":     {Healthy: true, Message: "50 MB used"},
			"error_rate": {Healthy: true, Message: "0.5%"},
		},
	}

	summary := status.getSummary()

	if !strings.Contains(summary, "HEALTHY") {
		t.Error("summary should contain HEALTHY")
	}
	if !strings.Contains(summary, "2024-01-15T10:30:00Z") {
		t.Error("summary should contain timestamp")
	}
	if !strings.Contains(summary, "✓") {
		t.Error("summary should contain checkmark for healthy checks")
	}
	if !strings.Contains(summary, "metrics") {
		t.Error("summary should contain check name 'metrics'")
	}
	if !strings.Contains(summary, "All good") {
		t.Error("summary should contain check message")
	}
}

func TestHealthStatus_GetSummary_Unhealthy(t *testing.T) {
	status := HealthStatus{
		Timestamp: time.Now(),
		Healthy:   false,
		Checks: map[string]CheckResult{
			"metrics":    {Healthy: true, Message: "OK"},
			"memory":     {Healthy: false, Message: "High memory"},
			"error_rate": {Healthy: true, Message: "Low"},
		},
	}

	summary := status.getSummary()

	if !strings.Contains(summary, "UNHEALTHY") {
		t.Error("summary should contain UNHEALTHY")
	}
	if !strings.Contains(summary, "✗") {
		t.Error("summary should contain X mark for unhealthy checks")
	}
	if !strings.Contains(summary, "High memory") {
		t.Error("summary should contain failure message")
	}
}

func TestHealthStatus_GetSummary_EmptyChecks(t *testing.T) {
	status := HealthStatus{
		Timestamp: time.Now(),
		Healthy:   true,
		Checks:    map[string]CheckResult{},
	}

	summary := status.getSummary()

	if !strings.Contains(summary, "HEALTHY") {
		t.Error("summary should contain HEALTHY even with no checks")
	}
}

// ============================================================================
// HealthStatus.GetFailedChecks TESTS
// ============================================================================

func TestHealthStatus_GetFailedChecks_AllHealthy(t *testing.T) {
	status := HealthStatus{
		Healthy: true,
		Checks: map[string]CheckResult{
			"metrics":    {Healthy: true, Message: "OK"},
			"memory":     {Healthy: true, Message: "OK"},
			"error_rate": {Healthy: true, Message: "OK"},
		},
	}

	failed := status.getFailedChecks()

	if len(failed) != 0 {
		t.Errorf("expected no failed checks, got %v", failed)
	}
}

func TestHealthStatus_GetFailedChecks_SomeFailed(t *testing.T) {
	status := HealthStatus{
		Healthy: false,
		Checks: map[string]CheckResult{
			"metrics":    {Healthy: true, Message: "OK"},
			"memory":     {Healthy: false, Message: "High"},
			"error_rate": {Healthy: false, Message: "High"},
		},
	}

	failed := status.getFailedChecks()

	if len(failed) != 2 {
		t.Errorf("expected 2 failed checks, got %d: %v", len(failed), failed)
	}

	// Check that the expected names are in the list
	failedMap := make(map[string]bool)
	for _, name := range failed {
		failedMap[name] = true
	}
	if !failedMap["memory"] {
		t.Error("expected 'memory' in failed checks")
	}
	if !failedMap["error_rate"] {
		t.Error("expected 'error_rate' in failed checks")
	}
}

func TestHealthStatus_GetFailedChecks_AllFailed(t *testing.T) {
	status := HealthStatus{
		Healthy: false,
		Checks: map[string]CheckResult{
			"metrics":    {Healthy: false, Message: "Bad"},
			"memory":     {Healthy: false, Message: "Bad"},
			"error_rate": {Healthy: false, Message: "Bad"},
		},
	}

	failed := status.getFailedChecks()

	if len(failed) != 3 {
		t.Errorf("expected 3 failed checks, got %d", len(failed))
	}
}

// ============================================================================
// Integration TESTS
// ============================================================================

// TestHealthCheck_Integration: compact smoke test — a realistic workload must
// come back healthy with all three checks present and no failures. (The
// former t.Logf summary dump was dropped in the FIX-001 cleanup; deeper
// per-check behavior is covered by the dedicated check tests above.)
func TestHealthCheck_Integration(t *testing.T) {
	metrics := NewMetricsCollector()
	for i := 0; i < 100; i++ {
		metrics.RecordOperation(time.Duration(i+1)*time.Millisecond, true, 1024)
	}
	for i := 0; i < 5; i++ {
		metrics.RecordOperation(5*time.Millisecond, false, 0)
	}
	metrics.RecordCacheHit()
	metrics.RecordCacheHit()
	metrics.RecordCacheMiss()

	hc := NewHealthChecker(metrics, &HealthCheckerConfig{
		MaxMemoryBytes:      2 * 1024 * 1024 * 1024, // 2GB
		MaxErrorRatePercent: 10.0,
	})

	status := hc.CheckHealth()
	if !status.Healthy {
		t.Errorf("expected system to be healthy, failed checks: %v", status.getFailedChecks())
	}
	for _, check := range []string{"metrics", "memory", "error_rate"} {
		if c, ok := status.Checks[check]; !ok {
			t.Errorf("missing check: %s", check)
		} else if !c.Healthy {
			t.Errorf("check %q should be healthy: %s", check, c.Message)
		}
	}
}

func TestHealthCheck_Integration_FailingSystem(t *testing.T) {
	// Create metrics collector
	metrics := NewMetricsCollector()

	// Simulate failing workload (80% error rate)
	for i := 0; i < 20; i++ {
		metrics.RecordOperation(10*time.Millisecond, true, 0)
	}
	for i := 0; i < 80; i++ {
		metrics.RecordOperation(10*time.Millisecond, false, 0)
	}

	// Create health checker with strict error rate
	config := &HealthCheckerConfig{
		MaxErrorRatePercent: 5.0, // Only 5% allowed
	}
	hc := NewHealthChecker(metrics, config)

	// Perform health check
	status := hc.CheckHealth()

	// Should be unhealthy
	if status.Healthy {
		t.Error("expected system to be unhealthy with high error rate")
	}

	failed := status.getFailedChecks()
	if len(failed) == 0 {
		t.Error("expected some failed checks")
	}

	// error_rate should be in failed list
	found := false
	for _, name := range failed {
		if name == "error_rate" {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected 'error_rate' in failed checks")
	}

	summary := status.getSummary()
	t.Logf("Health Summary (Unhealthy):\n%s", summary)
}

// ============================================================================ Edge Cases TESTS
// ============================================================================
// TestCheckErrorRates_{AllFailures,AllSuccesses} were merged into the TestCheckErrorRates
// threshold table (FIX-001).

func TestHealthStatus_Timestamp(t *testing.T) {
	before := time.Now()
	metrics := NewMetricsCollector()
	hc := NewHealthChecker(metrics, nil)
	status := hc.CheckHealth()
	after := time.Now()

	if status.Timestamp.Before(before) || status.Timestamp.After(after) {
		t.Error("timestamp should be within test execution time")
	}
}

// TestNewHealthChecker_BoundaryValues was merged into TestNewHealthChecker (FIX-001).

// ============================================================================
// Concurrent TESTS
// ============================================================================

func TestHealthCheck_ConcurrentChecks(t *testing.T) {
	metrics := NewMetricsCollector()
	hc := NewHealthChecker(metrics, nil)

	// Start some operations
	for i := 0; i < 50; i++ {
		metrics.RecordOperation(10*time.Millisecond, true, 0)
	}

	// Run multiple health checks concurrently
	done := make(chan HealthStatus, 10)
	for i := 0; i < 10; i++ {
		go func() {
			done <- hc.CheckHealth()
		}()
	}

	// Collect results
	for i := 0; i < 10; i++ {
		status := <-done
		if !status.Healthy {
			t.Error("concurrent health check returned unhealthy")
		}
	}
}

// ============================================================================
// Benchmark TESTS
// ============================================================================

func BenchmarkHealthCheck(b *testing.B) {
	metrics := NewMetricsCollector()
	for i := 0; i < 1000; i++ {
		metrics.RecordOperation(time.Millisecond, true, 1024)
	}
	hc := NewHealthChecker(metrics, nil)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = hc.CheckHealth()
	}
}

func BenchmarkGetSummary(b *testing.B) {
	status := HealthStatus{
		Timestamp: time.Now(),
		Healthy:   true,
		Checks: map[string]CheckResult{
			"metrics":    {Healthy: true, Message: "All good"},
			"memory":     {Healthy: true, Message: "50 MB used"},
			"error_rate": {Healthy: true, Message: "0.5%"},
		},
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = status.getSummary()
	}
}

func BenchmarkGetFailedChecks(b *testing.B) {
	status := HealthStatus{
		Healthy: false,
		Checks: map[string]CheckResult{
			"metrics":    {Healthy: true, Message: "OK"},
			"memory":     {Healthy: false, Message: "High"},
			"error_rate": {Healthy: false, Message: "High"},
		},
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = status.getFailedChecks()
	}
}

// getSummary / getFailedChecks moved here from health.go (AD-002 P2): they are test-only
// helpers — the root package converts internal.HealthStatus to its own type — so they live
// beside their only callers instead of in production code.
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

func (hs *HealthStatus) getFailedChecks() []string {
	var failed []string
	for name, result := range hs.Checks {
		if !result.Healthy {
			failed = append(failed, name)
		}
	}
	return failed
}

// getSummary renders the collector's metrics as a multi-line summary string. Test-only: the
// root package renders its own Stats; these tests pin the rendered fields.
func (mc *MetricsCollector) getSummary() string {
	metrics := mc.GetMetrics()

	return fmt.Sprintf(`Metrics Summary:
  Operations: %d total (%d successful, %d failed)
  Cache: %d hits, %d misses (%.2f%% hit rate)
  Performance: avg %v, max %v, min %v
  Memory: %d bytes allocated, %d peak usage
  Concurrency: %d active, %d max concurrent
  Uptime: %v`,
		metrics.TotalOperations,
		metrics.SuccessfulOps,
		metrics.FailedOps,
		metrics.CacheHits,
		metrics.CacheMisses,
		getCacheHitRate(metrics.CacheHits, metrics.CacheMisses),
		metrics.AvgProcessingTime,
		metrics.MaxProcessingTime,
		metrics.MinProcessingTime,
		metrics.TotalMemoryAllocated,
		metrics.PeakMemoryUsage,
		metrics.ActiveConcurrentOps,
		metrics.MaxConcurrentOps,
		metrics.Uptime,
	)
}

// getCacheHitRate calculates the cache hit rate as a percentage (moved with getSummary).
func getCacheHitRate(hits, misses int64) float64 {
	total := hits + misses
	if total == 0 {
		return 0.0
	}
	return float64(hits) / float64(total) * 100.0
}
