package json

import (
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/cybergodev/json/internal"
)

// ProcessBatch processes multiple operations in a single batch
//
// Lifecycle: the batch holds no governed slot across its operations — each Get/Set/Delete registers its own slot,
// so a concurrent Close interleaving between two operations surfaces as per-operation ErrProcessorClosed entries inside BatchResult.Error,
// not as a batch-level error.
// Long-lived callers that park a batch mid-run should inspect per-op errors to distinguish a teardown from data failures.
func (p *Processor) ProcessBatch(operations []BatchOperation, cfg ...Config) (results []BatchResult, err error) {
	// SAFETY: see Get — internal panics surface as an error, not a crash.
	defer func() {
		if r := recover(); r != nil {
			results = nil
			err = recoverInternalPanic("ProcessBatch", r)
		}
	}()

	if err := p.checkClosed(); err != nil {
		return nil, err
	}

	options, err := p.prepareOptions(cfg...)
	if err != nil {
		p.incrementErrorCount() // mirrors Set/SetMultiple's prepareOptions-failure accounting
		return nil, err
	}
	defer releaseConfig(options)

	// Batch size bound. Per-call cfg overrides; otherwise the processor's
	// baked MaxBatchSize applies — the same no-cfg rule as Set's CreatePaths
	// and the security limits.
	maxBatchSize := p.effectiveMaxBatchSize(options, len(cfg) > 0)
	if len(operations) > maxBatchSize {
		p.incrementErrorCount() // batch-level rejections surface in GetStats().ErrorCount — SetMultiple's byte-identical check counts
		return nil, newBatchSizeLimitError("process_batch", len(operations), maxBatchSize)
	}

	results = make([]BatchResult, len(operations))

	for i, op := range operations {
		result := BatchResult{ID: op.ID}

		switch op.Type {
		case opNameGet:
			result.Result, result.Error = p.Get(op.JSONStr, op.Path, cfg...)
		case opNameSet:
			result.Result, result.Error = p.Set(op.JSONStr, op.Path, op.Value, cfg...)
		case opNameDelete:
			result.Result, result.Error = p.Delete(op.JSONStr, op.Path, cfg...)
		case opNameValidate:
			valid, err := p.Valid(op.JSONStr, cfg...)
			if err != nil {
				// Valid does not self-count; without this the batch's validate failures are
				// invisible to GetStats().ErrorCount while every other branch counts. The
				// sibling branches' methods exempt lifecycle rejections (ErrProcessorClosed /
				// ErrConcurrencyLimit) from error counting in their own funnels — apply the
				// same filter here so one batch closed mid-run does not split the semantics:
				// Get entries' closed-errors uncounted, validate entries' counted.
				if !errors.Is(err, ErrProcessorClosed) && !errors.Is(err, ErrConcurrencyLimit) {
					p.incrementErrorCount()
				}
			}
			result.Result = map[string]any{"valid": valid}
			result.Error = err
		default:
			p.incrementErrorCount() // same accounting as the size bound above
			// *JsonsError parity: every other library failure path is errors.As-able with Op/Path;
			// the bare fmt.Errorf here was the one exception.
			result.Error = &JsonsError{
				Op:      "process_batch",
				Message: fmt.Sprintf("unknown operation type: %s", op.Type),
				Err:     fmt.Errorf("unknown operation type: %s", op.Type),
			}
		}

		results[i] = result
	}

	return results, nil
}

// WarmupCache pre-loads commonly used paths into cache to improve first-access performance.
// err reports processor-level failures (closed processor, invalid input);
// per-path outcomes are counted in the returned WarmupResult.
func (p *Processor) WarmupCache(jsonStr string, paths []string, cfg ...Config) (result *WarmupResult, err error) {
	// SAFETY: see Get — internal panics surface as an error, not a crash.
	defer func() {
		if r := recover(); r != nil {
			result = nil
			err = recoverInternalPanic("WarmupCache", r)
		}
	}()

	if err := p.checkClosed(); err != nil {
		return nil, err
	}

	if !p.config.EnableCache {
		return nil, &JsonsError{
			Op:      "warmup_cache",
			Message: "cache is disabled, cannot warmup cache",
			Err:     errCacheDisabled,
		}
	}

	// Prepare options
	options, err := p.prepareOptions(cfg...)
	if err != nil {
		p.incrementErrorCount() // mirrors Set/SetMultiple's prepareOptions-failure accounting
		return nil, &JsonsError{
			Op:      "warmup_cache",
			Message: "invalid options for cache warmup",
			Err:     err,
		}
	}
	defer releaseConfig(options)

	// Batch size bound, matching SetMultiple/ProcessBatch: an unbounded path list is the
	// same memory-exhaustion vector (each path pays a validation scan plus a Get).
	maxBatchSize := p.effectiveMaxBatchSize(options, len(cfg) > 0)
	if len(paths) > maxBatchSize {
		p.incrementErrorCount()
		return nil, newBatchSizeLimitError("warmup_cache", len(paths), maxBatchSize)
	}

	// Track warmup statistics
	successCount := 0
	errorCount := 0
	var lastError error
	var failedPaths []string

	// GOVERNANCE: the validation funnel below — the input security scan and the per-path
	// validatePath — reads the shared securityValidator, which Close() releases once registered
	// operations drain. The window is therefore registered as an in-flight op so the validator
	// cannot be torn down mid-scan. Released before the Get loop — each Get governs itself,
	// and holding this slot across the loop would nest two acquisitions per call,
	// so a MaxConcurrency=1 processor would reject every inner Get with ErrConcurrencyLimit.
	// The release runs via defer inside the closure. Governance errors return raw and uncounted,
	// matching Set/Delete's prepareOperation policy. validPaths is allocated BEFORE the acquire
	// so nothing can panic between begin and the closure's defer registration.
	validPaths := make([]string, 0, len(paths))
	if err := p.beginGovernedOp(); err != nil {
		return nil, err
	}
	var jsonErr error
	func() {
		defer p.endGovernedOp()

		// Validate JSON input. Honor SkipValidation like the other input funnels (essential
		// size/depth checks only) via validateOperationInputHashed (path "" is root access,
		// passes trivially).
		jsonErr = p.validateOperationInputHashed(jsonStr, "", options, 0, false)
		if jsonErr != nil {
			// Counted like every other operation's validation failure (see the
			// invalid-path accounting below and GetMultiple's identical call).
			p.incrementErrorCount()
			return
		}

		// Validate every path up front, inside the same governed window.
		// Resolve SkipValidation like GetMultiple/SetMultiple's path loops (syntax-only
		// internal.ValidatePath under SkipValidation). Invalid paths are accounted exactly
		// as before (failedPaths + lastError) and never reach the Get loop.
		for _, path := range paths {
			// Resolve SkipValidation like GetMultiple/SetMultiple's path loops
			// (validatePathForOptions).
			if pathErr := p.validatePathForOptions(path, options); pathErr != nil {
				errorCount++
				// Surface in GetStats().ErrorCount like every
				// other operation's failures.
				p.incrementErrorCount()
				failedPaths = append(failedPaths, path)
				// Bind pathErr, not the outer err: the outer variable is the
				// prepareOptions error (nil here), and binding it would strip
				// the cause from the errors.Is/As chain.
				lastError = &JsonsError{
					Op:      "warmup_cache",
					Path:    path,
					Message: fmt.Sprintf("invalid path '%s' for cache warmup: %v", path, pathErr),
					Err:     pathErr,
				}
				continue
			}
			validPaths = append(validPaths, path)
		}
	}()

	if jsonErr != nil {
		return nil, &JsonsError{
			Op:      "warmup_cache",
			Message: "invalid JSON input for cache warmup",
			Err:     jsonErr,
		}
	}

	// Empty path list: nothing to warm up. Checked AFTER cfg and input validation so this
	// path cannot accept invalid JSON or an invalid cfg just because it carries no paths —
	// the same ordering rule GetMultiple/SetMultiple document for their no-op lists.
	if len(paths) == 0 {
		return &WarmupResult{
			TotalPaths:  0,
			Successful:  0,
			Failed:      0,
			SuccessRate: 100.0,
			FailedPaths: nil,
		}, nil // Nothing to warmup
	}

	// Preload each path into cache
	for _, path := range validPaths {
		// Try to get the value (this will cache it if successful). Forward the caller's cfg ONLY
		// when one was supplied. Dereferencing the no-cfg singleton into Get parses
		// under DefaultConfig values, warming the shared parse cache with float64 data
		// on a PreserveNumbers processor (the cache key cannot distinguish a default-valued cfg
		// from "no cfg").
		var getErr error
		if len(cfg) > 0 {
			_, getErr = p.Get(jsonStr, path, *options)
		} else {
			_, getErr = p.Get(jsonStr, path)
		}
		if getErr != nil {
			errorCount++
			// No p.incrementErrorCount() here — the delegated p.Get already counted its own
			// VALIDATION/parse/navigation failure internally, so this site's increment would
			// double-count those. Only the validation-loop site above (validatePath does not
			// self-count) needs the explicit increment. Lifecycle rejections of the inner Get
			// (ErrConcurrencyLimit / ErrProcessorClosed) are NOT counted by Get, so they appear
			// in WarmupResult.Failed but not in GetStats().ErrorCount — a disclosed gap, not a
			// double-count.
			failedPaths = append(failedPaths, path)
			lastError = &JsonsError{
				Op:      "warmup_cache",
				Path:    path,
				Message: fmt.Sprintf("failed to warmup path '%s': %v", path, getErr),
				Err:     getErr,
			}
		} else {
			successCount++
		}
	}

	// Create warmup result
	successRate := 100.0
	if len(paths) > 0 {
		successRate = float64(successCount) / float64(len(paths)) * 100
	}

	result = &WarmupResult{
		TotalPaths:  len(paths),
		Successful:  successCount,
		Failed:      errorCount,
		SuccessRate: successRate,
		FailedPaths: failedPaths,
	}

	// Return error if all paths failed
	if successCount == 0 && errorCount > 0 {
		return result, &JsonsError{
			Op:      "warmup_cache",
			Message: fmt.Sprintf("cache warmup failed for all %d paths, last error: %v", len(paths), lastError),
			Err:     lastError,
		}
	}

	return result, nil
}

// GetStats returns processor performance statistics.
//
// Coverage note: OperationCount/ErrorCount cover the governed path operations (Get, GetMultiple,
// Set, SetMultiple, Delete, the StreamJSONL family).
// The Foreach variants count only via the inner Get that iterRoot routes through (their own iteration work adds nothing;
// ForeachReturn's re-encode/guard tail likewise runs OUTSIDE the governed drain window — safe by construction,
// see its GOVERNANCE NOTE), and StreamJSONL counts per stream, not per line. EXCEPTION:
// StreamLinesInto/StreamLinesIntoWithProcessor is governed (it takes a drain slot)
// but NOT counted —
// it predates the family's per-stream bookkeeping and its error exits pair neither counter;
// treat it like the parsed-document family for billing. The parsed-document family —
// PreParse/ GetFromParsed/SetFromParsed/GetCompiled — is governed (they take a drain slot)
// but NOT counted:
// they deliberately skip the operation bookkeeping (see GetFromParsed's governance exemption;
// GetCompiled's parse runs through the Get/PreParse funnel — Parse itself on the cache-disabled fallback — none of which does bookkeeping either).
// Do not use OperationCount for billing on workloads that lean on the parsed-document shortcuts.
// Context cancellation (context.Canceled/DeadlineExceeded)
// is not counted as an operation error by any counted family — it is a lifecycle rejection.
func (p *Processor) GetStats() Stats {
	if p == nil {
		return Stats{}
	}

	var cacheStats internal.CacheStats
	if p.cache != nil {
		cacheStats = p.cache.GetStats()
	}

	var opCount, errCount int64
	if p.metrics != nil {
		opCount = atomic.LoadInt64(&p.metrics.operationCount)
		errCount = atomic.LoadInt64(&p.metrics.errorCount)
	}

	return Stats{
		CacheSize:        cacheStats.Entries,
		CacheMemory:      cacheStats.TotalMemory,
		MaxCacheSize:     p.config.MaxCacheSize,
		HitCount:         cacheStats.HitCount,
		MissCount:        cacheStats.MissCount,
		HitRatio:         cacheStats.HitRatio,
		CacheTTL:         p.config.CacheTTL,
		CacheEnabled:     p.config.EnableCache,
		IsClosed:         p.IsClosed(),
		MemoryEfficiency: cacheStats.MemoryEfficiency,
		OperationCount:   opCount,
		ErrorCount:       errCount,
	}
}

// GetHealthStatus returns the current health status
func (p *Processor) GetHealthStatus() HealthStatus {
	if p == nil {
		return HealthStatus{
			Timestamp: time.Now(),
			Healthy:   false,
			Checks: map[string]CheckResult{
				"processor": {
					Healthy: false,
					Message: "processor is nil",
				},
			},
		}
	}
	if p.metrics == nil {
		return HealthStatus{
			Timestamp: time.Now(),
			Healthy:   false,
			Checks: map[string]CheckResult{
				"metrics": {
					Healthy: false,
					Message: "Metrics collector not initialized",
				},
			},
		}
	}

	healthChecker := internal.NewHealthChecker(p.metrics.collector, nil)
	internalStatus := healthChecker.CheckHealth()

	// Convert internal.HealthStatus to HealthStatus
	checks := make(map[string]CheckResult, len(internalStatus.Checks))
	for name, result := range internalStatus.Checks {
		checks[name] = CheckResult{
			Healthy: result.Healthy,
			Message: result.Message,
		}
	}

	// With EnableMetrics=false (the default) the collector is nil and the internal checker
	// reports metrics/error_rate as unhealthy — a default-config processor would report
	// Healthy=false, which reads as a fault to monitoring endpoints. Metrics being disabled
	// is a configuration choice, not a fault: report those two checks as skipped-healthy and let
	// the live memory check decide overall health. With metrics enabled the internal verdict
	// passes through unchanged.
	overall := internalStatus.Healthy
	if p.metrics.collector == nil {
		const skipped = "skipped: metrics collection disabled (Config.EnableMetrics=false)"
		checks["metrics"] = CheckResult{Healthy: true, Message: skipped}
		checks["error_rate"] = CheckResult{Healthy: true, Message: skipped}
		overall = checks["memory"].Healthy
	}

	return HealthStatus{
		Timestamp: internalStatus.Timestamp,
		Healthy:   overall,
		Checks:    checks,
	}
}

// incrementOperationCount atomically increments the operation counter (rate limiting
// lives in checkRateLimit — see the sibling incrementErrorCount).
func (p *Processor) incrementOperationCount() {
	atomic.AddInt64(&p.metrics.operationCount, 1)
}

// checkRateLimit checks if the operation rate is within acceptable limits.
// Uses CAS loop to prevent TOCTOU race where concurrent goroutines both pass the rate check before either updates the timestamp.
func (p *Processor) checkRateLimit() error {
	if p.metrics.operationWindow <= 0 {
		return nil
	}

	const maxCASRetries = 3
	now := time.Now().UnixNano()

	for range maxCASRetries {
		lastOp := atomic.LoadInt64(&p.metrics.lastOperationTime)
		// CLOCK-STEP GUARD: a wall-clock step backward (NTP correction, VM host resume)
		// would make now-lastOp negative — always < window — and reject every governed
		// operation until wall time re-passes lastOp+window, a potentially minutes-long
		// outage. A backward step past the stamped time means the window has no meaningful
		// history: reset it (admit) instead of rejecting.
		if lastOp > 0 && now >= lastOp && now-lastOp < int64(time.Second)/p.metrics.operationWindow {
			return &JsonsError{
				Op:      "rate_limit",
				Message: "operation rate limit exceeded",
				Err:     ErrRateLimit,
			}
		}
		// STAMP-FORWARD GUARD: only CAS when this call's `now` is FRESHER than the current
		// stamp. A descheduled goroutine holding a stale `now` would otherwise win the CAS
		// against a fresher stamp and move it BACKWARD, admitting the next window's callers
		// early (the throttle loosens by the queueing delay). A stale-`now` caller (now
		// behind the current stamp) can neither reject nor restamp: it exhausts its retries
		// and is admitted by the documented fallthrough below — one bounded extra admission,
		// the same policy as the backward-clock arm, and strictly tighter than the old
		// backward-writing CAS.
		if now > lastOp && atomic.CompareAndSwapInt64(&p.metrics.lastOperationTime, lastOp, now) {
			return nil
		}
	}
	// After maxCASRetries, another goroutine won the update — allow this operation
	return nil
}

// incrementErrorCount atomically increments the error counter. Rate limiting lives in checkRateLimit.
func (p *Processor) incrementErrorCount() {
	atomic.AddInt64(&p.metrics.errorCount, 1)
}
