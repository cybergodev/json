package json

import (
	"errors"
	"fmt"
	"time"

	"github.com/cybergodev/json/internal"
)

// Set sets a value in JSON at the specified path.
// A root path ("", ".", or the JSON Pointer root "/") replaces the entire
// document with value; Delete has no root equivalent.
// Returns:
//   - On success: modified JSON string and nil error
//   - On failure: original unmodified JSON string and error information
func (p *Processor) Set(jsonStr, path string, value any, cfg ...Config) (result string, err error) {
	// SAFETY: an unexpected panic in library internals surfaces as an error
	// carrying the original input (the documented Set error contract), never
	// as a process crash. Registered first so the whole method is covered.
	defer func() {
		if r := recover(); r != nil {
			result = jsonStr
			err = recoverInternalPanic("Set", r)
		}
	}()

	options, jsonHash, err := p.prepareOperation(jsonStr, path, cfg...)
	if err != nil {
		// Match Get's accounting: lifecycle rejections (closed processor,
		// concurrency limit) are not operation errors, but option and
		// input/path validation failures are.
		if !errors.Is(err, ErrProcessorClosed) && !errors.Is(err, ErrConcurrencyLimit) {
			p.incrementErrorCount()
		}
		return jsonStr, err
	}
	// Release in reverse-acquire order: options first, then governance slot.
	// Defers run LIFO, so endGovernedOp (registered first) runs last.
	defer p.endGovernedOp()
	defer releaseConfig(options)

	// Per-call custom parser: delegate (see delegateForPerCallParser).
	if q, derr := p.delegateForPerCallParser(options); derr != nil || q != nil {
		if derr != nil {
			p.incrementErrorCount()
			return jsonStr, derr
		}
		defer func() { _ = q.Close() }() // best-effort cleanup of the temporary per-call parser
		return q.Set(jsonStr, path, value)
	}

	// Rate limiting, matching Get, so writes are rate-limited like reads.
	// No-op unless operationWindow > 0
	// (disabled by default).
	if p.metrics.operationWindow > 0 {
		if err := p.checkRateLimit(); err != nil {
			return jsonStr, err
		}
	}

	// Count the operation for stats, so writes are reported in GetStats like
	// reads. Failure paths below increment the error counter, as Get does.
	p.incrementOperationCount()

	// Metrics timing, matching Get, so write latency/errors are reported in
	// RecordOperation. No-op unless EnableMetrics is set.
	var metricsCollector *internal.MetricsCollector
	var startTime time.Time
	if p.metrics != nil && p.metrics.enabled {
		metricsCollector = p.metrics.collector
		if metricsCollector != nil {
			startTime = time.Now()
			metricsCollector.StartConcurrentOperation()
		}
	}
	defer func() {
		if metricsCollector != nil {
			metricsCollector.EndConcurrentOperation()
			if !startTime.IsZero() {
				metricsCollector.RecordOperation(time.Since(startTime), err == nil, 0)
			}
		}
	}()

	// Run registered hooks around the operation. A Before hook may abort; an
	// After hook may observe or transform the result/error. Registered last so
	// it unwinds first (hooks see the raw result). Per-call cfg.Hooks are
	// merged with the processor's hooks (hooksForOptions).
	hc := p.hooksForOptions(options)
	if len(hc) > 0 {
		hookCtx := HookContext{
			Operation: opNameSet,
			JSONStr:   jsonStr,
			Path:      path,
			Value:     value,
			Config:    options,
			StartTime: time.Now(),
		}
		if hookErr := hc.executeBefore(hookCtx); hookErr != nil {
			p.incrementErrorCount()
			return jsonStr, hookErr
		}
		defer func() {
			result, err = hc.executeAfterString(hookCtx, result, err)
		}()
	}

	data, err := p.parseJSON(jsonStr, "set", path, options)
	if err != nil {
		p.incrementErrorCount()
		return jsonStr, err
	}

	// Note: We directly modify the parsed data without deep copy.
	// Parse() always creates fresh data via json.Unmarshal, so the cached
	// parse results from Get() are never shared with this scope.
	// If the operation fails, the original jsonStr string is returned unchanged.

	// Determine if we should create paths. A per-call Config (when supplied)
	// fully overrides the processor's setting — including disabling CreatePaths
	// when the processor default has it on. When no Config is supplied, the
	// processor's own setting applies (not the global default singleton, which
	// would silently re-enable CreatePaths on a processor built with it off).
	// Resolution via the shared helper.
	createPaths := resolveBoolOption(len(cfg) > 0, options.CreatePaths, p.config.CreatePaths)

	// Root paths ("", ".", and the JSON Pointer root "/") replace the
	// whole document with value. Root
	// delete remains unsupported (a document replaced by "nothing" has no JSON
	// representation); set a fresh value instead.
	if path == "" || path == "." || path == "/" {
		data = value
	} else {
		err = p.setValueAtPathWithOptions(data, path, value, createPaths)
	}
	if err != nil {
		p.incrementErrorCount()
		// Return original data and detailed error information
		var setError *JsonsError
		if _, ok := err.(*rootDataTypeConversionError); ok && createPaths {
			setError = &JsonsError{
				Op:      "set",
				Path:    path,
				Message: fmt.Sprintf("root data type conversion failed: %v", err),
				Err:     err,
			}
		} else {
			setError = &JsonsError{
				Op:      "set",
				Path:    path,
				Message: fmt.Sprintf("set operation failed: %v", err),
				Err:     err,
			}
		}
		return jsonStr, setError
	}

	// Invalidate cached results for this JSON string since the data changed.
	// Reuses the hash prepareOperation computed for the validation
	// prehash — no second full-document scan here.
	p.invalidateJSONCacheHashed(jsonHash)

	// Convert modified data back to JSON string
	// PERFORMANCE: Use FastMarshalToString instead of json.Marshal to avoid
	// double allocation (bytes -> string) and leverage optimized encoder pools
	result, err = internal.FastMarshalToString(data)
	if err != nil {
		p.incrementErrorCount()
		// Return original data if marshaling fails
		return jsonStr, &JsonsError{
			Op:      "set",
			Path:    path,
			Message: "failed to marshal modified data",
			Err:     err,
		}
	}

	// The re-encoded output honors the effective
	// MaxJSONSize, matching the encode funnel. The output bytes
	// themselves are unchanged (FastMarshalToString, no HTML escaping).
	if err := p.checkMutationOutputSize(result, p.mutationOutputMaxSize(options, len(cfg) > 0), "set", path); err != nil {
		p.incrementErrorCount()
		return jsonStr, err
	}

	return result, nil
}

// SetMultiple sets multiple values in JSON using a map of path-value pairs.
// Unlike Set, a root path ("", ".", "/") is not supported here and still
// errors — replacing the document is a single-value operation; use Set.
// Returns:
//   - On success: modified JSON string and nil error
//   - On failure: original unmodified JSON string and error information
//   - With ContinueOnError=true and partial failures: the modified JSON
//     string (successes applied) and an errors.Join of every failed path
func (p *Processor) SetMultiple(jsonStr string, updates map[string]any, cfg ...Config) (result string, err error) {
	// SAFETY: see Set — internal panics surface as an error carrying the
	// original input, never as a process crash.
	defer func() {
		if r := recover(); r != nil {
			result = jsonStr
			err = recoverInternalPanic("SetMultiple", r)
		}
	}()

	// Concurrency governance first (includes the closed-check via beginGovernedOp),
	// matching Set/Delete ordering.
	if err := p.beginGovernedOp(); err != nil {
		return jsonStr, err
	}
	defer p.endGovernedOp()

	// Validate input
	if len(updates) == 0 {
		return jsonStr, nil // No updates to apply
	}

	// Prepare options
	options, err := p.prepareOptions(cfg...)
	if err != nil {
		p.incrementErrorCount() // mirrors Get's prepareOptions-failure accounting
		return jsonStr, err
	}
	defer releaseConfig(options)

	// Batch size bound, matching ProcessBatch: an unbounded updates
	// map is the same memory-exhaustion vector MaxBatchSize exists for.
	// No-cfg honors the processor's baked
	// MaxBatchSize, matching ProcessBatch.
	maxBatchSize := p.config.MaxBatchSize
	if len(cfg) > 0 {
		maxBatchSize = options.MaxBatchSize
	}
	if len(updates) > maxBatchSize {
		p.incrementErrorCount()
		return jsonStr, &JsonsError{
			Op:      "set_multiple",
			Message: fmt.Sprintf("batch size %d exceeds maximum %d (Config.MaxBatchSize)", len(updates), maxBatchSize),
			Err:     ErrSizeLimit,
		}
	}

	// Rate limiting, matching Get/Set/Delete. No-op unless
	// MaxOperationsPerSecond > 0 (disabled by default).
	if p.metrics.operationWindow > 0 {
		if err := p.checkRateLimit(); err != nil {
			return jsonStr, err
		}
	}

	// Per-call custom parser: delegate (see delegateForPerCallParser).
	if q, derr := p.delegateForPerCallParser(options); derr != nil || q != nil {
		if derr != nil {
			p.incrementErrorCount()
			return jsonStr, derr
		}
		defer func() { _ = q.Close() }() // best-effort cleanup of the temporary per-call parser
		return q.SetMultiple(jsonStr, updates)
	}

	// Count the operation for stats — see Set for the rationale. Error returns below
	// increment the error counter, as Get does. Positioned AFTER delegation
	// so p does not count an op it handed off to q.
	p.incrementOperationCount()

	// Metrics timing, matching Get/Set, so batch mutations are covered by
	// RecordOperation/concurrent-op accounting. No-op unless EnableMetrics is set.
	var metricsCollector *internal.MetricsCollector
	var startTime time.Time
	if p.metrics != nil && p.metrics.enabled {
		metricsCollector = p.metrics.collector
		if metricsCollector != nil {
			startTime = time.Now()
			metricsCollector.StartConcurrentOperation()
		}
	}
	defer func() {
		if metricsCollector != nil {
			metricsCollector.EndConcurrentOperation()
			if !startTime.IsZero() {
				metricsCollector.RecordOperation(time.Since(startTime), err == nil, 0)
			}
		}
	}()

	// Run registered hooks around the batch operation. Before may abort;
	// After observes or transforms the (string) result.
	hc := p.hooksForOptions(options)
	if len(hc) > 0 {
		hookCtx := HookContext{
			Operation: "set_multiple",
			JSONStr:   jsonStr,
			Path:      fmt.Sprintf("(%d updates)", len(updates)),
			Config:    options,
			StartTime: time.Now(),
		}
		if hookErr := hc.executeBefore(hookCtx); hookErr != nil {
			p.incrementErrorCount()
			return jsonStr, hookErr
		}
		defer func() {
			result, err = hc.executeAfterString(hookCtx, result, err)
		}()
	}

	// Hash the document once when the result cache is enabled (mirrors
	// prepareOperation for Set/Delete) — shared with the validation prehash
	// below and reused for cache invalidation at the end of the mutation.
	jsonHash := uint64(0)
	if p.config.EnableCache {
		jsonHash = hashStringToUint64(jsonStr)
	}

	// Validate JSON input. Honor SkipValidation (essential DoS checks only) to
	// stay consistent with Set/Delete, which route through validateOperationInput.
	// effectiveSkipValidation also honors the processor's baked SkipValidation
	// for no-cfg calls. The call goes through validateOperationInputHashed,
	// whose path checks treat path "" as root access and pass it.
	if err := p.validateOperationInputHashed(jsonStr, "", options, jsonHash, p.config.EnableCache); err != nil {
		p.incrementErrorCount()
		return jsonStr, err
	}

	// Validate all paths before processing. Path SYNTAX is always validated —
	// matching validateOperationInput's policy — so a malformed index can never
	// silently corrupt data even under SkipValidation. Under SkipValidation the
	// cheaper syntax-only internal.ValidatePath is used, as in the single-path path.
	// Iterate paths in sorted order (see sortedMapKeys): map iteration order
	// is randomized per call, so without sorting the FIRST reported invalid
	// path — and therefore the returned error — would be nondeterministic.
	// The sorted path slice is computed once and reused by the application
	// loop below.
	sortedPaths := sortedMapKeys(updates)
	for _, path := range sortedPaths {
		var pathErr error
		// Resolve SkipValidation like Set's
		// validateOperationInputHashed.
		if p.effectiveSkipValidation(options) {
			pathErr = internal.ValidatePath(path)
		} else {
			pathErr = p.validatePath(path)
		}
		if pathErr != nil {
			p.incrementErrorCount()
			// Message display-caps the path; the Path field keeps
			// the full value for errors.Is matching.
			return jsonStr, &JsonsError{
				Op:      "set_multiple",
				Path:    path,
				Message: fmt.Sprintf("invalid path '%s': %v", truncateString(path, errDisplayMaxLen), pathErr),
				Err:     pathErr,
			}
		}
	}

	// Parse JSON
	//
	// parseJSON (not p.Parse): the input was already validated above, so the
	// plain stdlib unmarshal that parseJSON's no-cfg path performs replaces a
	// second, cache-less full validation. p.Parse(*options) also dereferences
	// the prepareOptions sentinel, so every call would build a transient
	// securityValidator (allocating its 256-slot cache map only to discard it)
	// — the same reason Set parses through this helper after its own
	// validateOperationInput.
	data, err := p.parseJSON(jsonStr, "set_multiple", "", options)
	if err != nil {
		p.incrementErrorCount()
		return jsonStr, &JsonsError{
			Op:      "set_multiple",
			Message: fmt.Sprintf("failed to parse JSON: %v", err),
			Err:     err,
		}
	}

	// The parsed data is modified directly, without a deep copy — the same
	// contract Set documents. p.Parse always builds a fresh tree via
	// json.Unmarshal, so no cached parse result (Get's "parse:" entries) is
	// ever shared with this scope, and on failure the original jsonStr is
	// returned unchanged.

	// Determine if we should create paths. A per-call Config (when supplied)
	// fully overrides the processor's setting — including disabling CreatePaths
	// when the processor default has it on. When no Config is supplied, the
	// processor's own setting applies (not the global default singleton, which
	// would silently re-enable CreatePaths on a processor built with it off).
	createPaths := resolveBoolOption(len(cfg) > 0, options.CreatePaths, p.config.CreatePaths)
	// Resolve ContinueOnError by the same rule as createPaths directly above.
	continueOnError := resolveBoolOption(len(cfg) > 0, options.ContinueOnError, p.config.ContinueOnError)
	//
	// failures accumulates per-path errors under ContinueOnError so a partial
	// batch is REPORTED: some updates can fail while others land, and the
	// caller must be able to detect every failed path.
	var failures []error
	var lastError error
	successCount := 0

	// Sorted application order (see sortedMapKeys): updates are applied
	// sequentially to the same tree, so with overlapping keys (e.g. "a" and
	// "a.b") the application order determines the final document.
	// Ascending order is deterministic: "a" is set before "a.b", so the
	// deeper path always lands in the freshly created container.
	//
	// Values are normalized at READ time, not written back into `updates`
	// (normalizing into the caller's map would be a hidden, undocumented
	// side effect on caller-owned data). The property that matters is preserved:
	// a later path can navigate into an earlier value on the shared tree, and a
	// typed-nil map stored by an earlier update would panic that navigation
	// (assignment to entry in nil map). Copy-on-write — nil-free
	// values are stored as passed.
	for _, path := range sortedPaths {
		value := normalizeJSONNullContainers(updates[path])
		err := p.setValueAtPathWithOptions(data, path, value, createPaths)
		if err != nil {
			// Handle root data type conversion errors
			if _, ok := err.(*rootDataTypeConversionError); ok && createPaths {
				lastError = &JsonsError{
					Op:      "set_multiple",
					Path:    path,
					Message: fmt.Sprintf("root data type conversion failed for path '%s': %v", path, err),
					Err:     err,
				}
				failures = append(failures, lastError)
				if !continueOnError {
					p.incrementErrorCount()
					return jsonStr, lastError
				}
			} else {
				lastError = &JsonsError{
					Op:      "set_multiple",
					Path:    path,
					Message: fmt.Sprintf("failed to set path '%s': %v", path, err),
					Err:     err,
				}
				failures = append(failures, lastError)
				if !continueOnError {
					p.incrementErrorCount()
					return jsonStr, lastError
				}
			}
		} else {
			successCount++
		}
	}

	// If no updates were successful and we have errors, return original data and error
	if successCount == 0 && lastError != nil {
		p.incrementErrorCount()
		return jsonStr, &JsonsError{
			Op:      "set_multiple",
			Message: fmt.Sprintf("all %d updates failed, last error: %v", len(updates), lastError),
			Err:     lastError,
		}
	}

	// Invalidate cached results for this JSON string since the data changed.
	// Mirrors Set(): without this, a subsequent Get on the same jsonStr could be
	// served stale parse/get results from cache. Reuses the hash
	// computed above for the validation prehash — no second full-document scan.
	p.invalidateJSONCacheHashed(jsonHash)

	// Convert modified data back to JSON string
	// PERFORMANCE: Use FastMarshalToString instead of json.Marshal
	result, err = internal.FastMarshalToString(data)
	if err != nil {
		p.incrementErrorCount()
		// Return original data if marshaling fails
		return jsonStr, &JsonsError{
			Op:      "set_multiple",
			Message: "failed to marshal modified data",
			Err:     err,
		}
	}

	// See Set — output honors the effective
	// MaxJSONSize (encode-funnel parity); output bytes are unchanged.
	if err := p.checkMutationOutputSize(result, p.mutationOutputMaxSize(options, len(cfg) > 0), "set_multiple", ""); err != nil {
		p.incrementErrorCount()
		return jsonStr, err
	}

	// Partial failure under ContinueOnError: successes were applied, so the
	// modified document is returned — but the caller must be able to detect
	// that some updates failed (see failures above). errors.Join carries
	// every failed path as a *JsonsError.
	if len(failures) > 0 {
		p.incrementErrorCount()
		return result, errors.Join(failures...)
	}

	return result, nil
}

// SetCreate sets a value at the specified path, creating intermediate paths as
// needed. It is a convenience wrapper: SetCreate(s, p, v, cfg) is exactly
// Set(s, p, v, cfg') where cfg' is cfg with CreatePaths forced to true.
//
// Example:
//
//	result, err := processor.SetCreate(data, "users[0].profile.name", "Alice")
func (p *Processor) SetCreate(jsonStr, path string, value any, cfg ...Config) (string, error) {
	addOpts := p.mergeOptionsWithOverride(cfg, func(o *Config) {
		o.CreatePaths = true
	})
	return p.Set(jsonStr, path, value, addOpts)
}

// SetMultipleCreate sets multiple values, creating intermediate paths as needed.
// It is a convenience wrapper: SetMultipleCreate(s, u, cfg) is exactly
// SetMultiple(s, u, cfg') where cfg' is cfg with CreatePaths forced to true.
//
// Example:
//
//	result, err := processor.SetMultipleCreate(data, map[string]any{"user.name": "Alice", "user.age": 30})
func (p *Processor) SetMultipleCreate(jsonStr string, updates map[string]any, cfg ...Config) (string, error) {
	addOpts := p.mergeOptionsWithOverride(cfg, func(o *Config) {
		o.CreatePaths = true
	})
	return p.SetMultiple(jsonStr, updates, addOpts)
}
