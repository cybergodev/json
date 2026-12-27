package json

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cybergodev/json/internal"
)

// Set sets a value in JSON at the specified path. A root path ("", ".", or the JSON Pointer root "/") replaces the entire document with value;
// Delete has no root equivalent.
//
// JSON Pointer negative array indices ("/arr/-1") resolve from the end of the array —
// the same token Get and Delete resolve ("/arr/-1" is the last element on every operation),
// including intermediate segments. An out-of-range negative index still errors.
//
// Write-through-null divergence (route-dependent, AUDIT-003 disclosure):
// writing through an EXISTING key whose value is JSON null fails with a type error on the property/index routes (Set's walker fast path and the engine's property/index arms — the pre-existing null-navigation contract,
// pinned by the C6 regression test). The COLLECTION-tail routes —
// a wildcard fan-out like items[*].b.c or an extract form like a{b}.c —
// MATERIALIZE the null and write through it.
// The former "on EVERY Set route" claim covered only the property/index family.
// The remedial route for null intermediates on the rejecting routes is Delete of the null key first (or SetCreate-style container replacement at the null key itself).
//
// SECURITY — HTML escaping: the mutation output honors the effective EscapeHTML option —
// a supplied cfg's value replaces the setting, otherwise the processor's baked value applies (default true),
// matching the encode funnel — <, >, & are emitted as <-style escapes and pre-existing escapes in the input are preserved.
// Set EscapeHTML=false for raw output. See docs/SECURITY.md.
//
// Returns:
// - On success: modified JSON string and nil error
// - On failure: original unmodified JSON string and error information
func (p *Processor) Set(jsonStr, path string, value any, cfg ...Config) (result string, err error) {
	// SAFETY: an unexpected panic in library internals surfaces as an error
	// carrying the original input (the documented Set error contract), never
	// as a process crash. Registered first so the whole method is covered; the
	// opEpilogue below converts an in-flight panic for hooks/metrics before this
	// net re-converts it (see opEpilogue's panic-accuracy note).
	defer func() {
		if r := recover(); r != nil {
			result = jsonStr
			err = recoverInternalPanic("Set", r)
		}
	}()

	options, jsonHash, err := p.prepareOperation(jsonStr, path, cfg...)
	if err != nil {
		// Match Get's accounting: lifecycle rejections (closed processor, concurrency limit)
		// are not operation errors, but option and input/path validation failures are.
		if !errors.Is(err, ErrProcessorClosed) && !errors.Is(err, ErrConcurrencyLimit) {
			p.incrementErrorCount()
		}
		return jsonStr, err
	}
	// Release in reverse-acquire order: options first, then governance slot.
	// Defers run LIFO, so endGovernedOp (registered first) runs last.
	defer p.endGovernedOp()
	defer releaseConfig(options)

	// Shared governed-op prologue (delegation → rate limit → count → metrics → hooks) —
	// the same funnel Get/GetMultiple/SetMultiple run, replacing the former hand-rolled copy
	// so the steps cannot drift. Before-abort accounting is unchanged: the funnel records the
	// failed metrics sample itself, matching this method's former metrics-defer unwind, and
	// increments the error counter.
	tail, tailErr := p.beginSharedOpTail(opNameSet, jsonStr, path, value, options)
	if tailErr != nil {
		return jsonStr, tailErr
	}
	if tail.delegate != nil {
		defer func() { _ = tail.delegate.Close() }() // best-effort cleanup of the temporary per-call parser
		return tail.delegate.Set(jsonStr, path, value)
	}
	// Shared epilogue (opEpilogue): hooks unwind first and see the raw result (After hooks may
	// observe or transform the (string) result/error — per-call cfg.Hooks merged with the
	// processor's hooks inside the funnel), then metrics record the final error flag. Writes on
	// large documents are the paths most likely to exceed the slow-op threshold, so they get the
	// same Debug/Warn signal reads already emit. Conditional registration — see Get.
	var applyAfter func()
	if len(tail.hooks) > 0 {
		applyAfter = func() { result, err = tail.hooks.executeAfterString(tail.hookCtx, result, err) }
	}
	if tail.metrics != nil || applyAfter != nil {
		defer p.opEpilogue(tail, opNameSet, path, func() bool { return err != nil }, applyAfter)()
	}

	// Determine if we should create paths. A per-call Config (when supplied) fully overrides
	// the processor's setting — including disabling CreatePaths when the processor default has it
	// on. When no Config is supplied, the processor's own setting applies (not the global default
	// singleton, which would silently re-enable CreatePaths on a processor built with it off).
	// Resolution via the shared helper.
	createPaths := resolveBoolOption(len(cfg) > 0, options.CreatePaths, p.config.CreatePaths)

	// Root paths ("", ".", and the JSON Pointer root "/") replace the whole document with value;
	// the parsed tree is discarded, so the O(len) tree-building parse is skipped. The SYNTAX
	// contract is not skipped: the security-validation funnel's structure check is only a
	// first/last-character heuristic (validateJSONStructure), so without the json.Valid gate
	// below a malformed document like "{invalid}" or "{"a" 1}" would be silently replaced on
	// the root path while every other entry point rejects it with ErrInvalidJSON. json.Valid is
	// the stdlib syntax check with zero allocations — no parse tree is built, preserving the
	// optimization's intent for large documents. SkipValidation mode keeps the parse instead:
	// validateInputEssential does no syntax check there, so that parse is the only ErrInvalidJSON
	// source and dropping it would turn "invalid JSON + root replace" from an error into a silent
	// success. Root delete remains unsupported (a document replaced by "nothing" has no JSON
	// representation); set a fresh value instead.
	// ROOT NOTE: unlike Delete (which consults CustomPathParser for "/"), "/" is
	// unconditionally a root replace here — a custom grammar's own "/" semantics are not
	// asked on the Set path. Documented divergence between the two operations.
	isRootPath := path == "" || path == "." || path == "/"
	var data any
	if !isRootPath || p.effectiveSkipValidation(options) {
		data, err = p.parseJSON(jsonStr, "set", path, options)
		if err != nil {
			p.incrementErrorCount()
			return jsonStr, err
		}
	}
	// Note: We directly modify the parsed data without deep copy.
	// Parse() always creates fresh data via json.Unmarshal, so the cached
	// parse results from Get() are never shared with this scope.
	// If the operation fails, the original jsonStr string is returned unchanged.

	if isRootPath {
		if !p.effectiveSkipValidation(options) && !json.Valid(internal.StringToBytes(jsonStr)) {
			p.incrementErrorCount()
			// Rare rejection path: run the tree-building parse once to carry the exact
			// stdlib error text (position + reason) every other entry point reports.
			if _, parseErr := p.parseJSON(jsonStr, "set", path, options); parseErr != nil {
				return jsonStr, parseErr
			}
			// Defensive: json.Valid and Unmarshal disagree — fail closed rather than replace.
			return jsonStr, newOperationPathError("set", path, "invalid JSON syntax", ErrInvalidJSON)
		}
		data = value
	} else {
		// One shared create-path budget per Set call — the same aggregate cap the recursive
		// engine applies per operation (reserveCreateBudget). Per-site maxArrayExtension caps
		// bound one allocation; the budget bounds their SUM across a multi-extension path.
		// maxArrayCreateBudget carries the +1 index→length slack (see its doc).
		budget := int64(maxArrayCreateBudget)
		err = p.setValueAtPathWithOptions(data, path, value, createPaths, &budget)
	}
	if err != nil {
		p.incrementErrorCount()
		// Return original data and detailed error information
		msg := "set operation failed"
		setError := &JsonsError{
			Op:      "set",
			Path:    path,
			Message: fmt.Sprintf("%s: %v", msg, err),
			Err:     err,
		}
		return jsonStr, setError
	}

	// Invalidate cached results for this JSON string since the data changed.
	// Reuses the hash prepareOperation computed for the validation
	// prehash — no second full-document scan here.
	p.invalidateJSONCacheHashed(jsonHash)

	// Convert modified data back to JSON string. The mutation re-encode fuses the HTML escape
	// into the encode pass (encode-funnel parity) and leans on the optimized encoder pools —
	// see mutationResultString.
	result, err = mutationResultString(data, resolveBoolOption(len(cfg) > 0, options.EscapeHTML, p.config.EscapeHTML), p.effectiveMutationEncodeDepthFor(len(cfg) > 0, options))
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

	// Shared mutation output tail: the size gate on the final (already HTML-escaped) bytes
	// plus the critical-pattern result re-gate, each with error accounting.
	if err := p.guardMutationOutput("set", path, result, options, len(cfg) > 0, true); err != nil {
		return jsonStr, err
	}

	return result, nil
}

// SetMultiple sets multiple values in JSON using a map of path-value pairs. Unlike Set,
// a root path ("", ".", "/") is not supported here and still errors — replacing the document is a single-value operation;
// use Set. Every update value is deep-copied into the working tree, so a caller-owned
// map or slice is never mutated by a later update in the same batch, and the same
// value planted at several paths stays independent per path. Returns:
// - On success: modified JSON string and nil error
// - On failure: original unmodified JSON string and error information
// - With ContinueOnError=true and partial failures: the modified JSON string (successes applied) and an errors.Join of every failed path
func (p *Processor) SetMultiple(jsonStr string, updates map[string]any, cfg ...Config) (result string, err error) {
	// SAFETY: see Set — internal panics surface as an error carrying the original input, never
	// as a process crash.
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

	// Prepare options
	options, err := p.prepareOptions(cfg...)
	if err != nil {
		p.incrementErrorCount() // mirrors Get's prepareOptions-failure accounting
		return jsonStr, err
	}
	defer releaseConfig(options)

	// Batch size bound (effectiveMaxBatchSize — the same resolution ProcessBatch/GetMultiple/
	// WarmupCache use): an unbounded updates map is the same memory-exhaustion vector
	// MaxBatchSize exists for. No-cfg honors the processor's baked MaxBatchSize.
	maxBatchSize := p.effectiveMaxBatchSize(options, len(cfg) > 0)
	if len(updates) > maxBatchSize {
		p.incrementErrorCount()
		return jsonStr, &JsonsError{
			Op:      "set_multiple",
			Message: fmt.Sprintf("batch size %d exceeds maximum %d (Config.MaxBatchSize)", len(updates), maxBatchSize),
			Err:     ErrSizeLimit,
		}
	}

	// Hash the document once when the result cache is enabled (mirrors
	// prepareOperation for Set/Delete) — shared with the validation prehash
	// below and reused for cache invalidation at the end of the mutation.
	jsonHash := uint64(0)
	if p.config.EnableCache {
		jsonHash = hashStringToUint64(jsonStr)
	}

	// Validate JSON input BEFORE the shared tail — Set/Delete's funnel order: invalid input
	// is counted as an error but no longer fires hooks, counts an operation, or records a
	// metrics sample. Honor SkipValidation (essential DoS checks only) to stay consistent
	// with Set/Delete, which route through validateOperationInput. effectiveSkipValidation
	// also honors the processor's baked SkipValidation for no-cfg calls. The call goes
	// through validateOperationInputHashed, whose path checks treat path "" as root access
	// and pass it.
	if err := p.validateOperationInputHashed(jsonStr, "", options, jsonHash, p.config.EnableCache); err != nil {
		p.incrementErrorCount()
		return jsonStr, err
	}

	// Shared tail: per-call-parser delegation check → rate limit → operation count →
	// metrics → hooks (see beginSharedOpTail). updates lands in HookContext.Value so
	// set_multiple hooks can see the batch contents like single Set hooks do.
	// NOTE: the label is formatted eagerly (one allocation per call) — accepted for
	// signature simplicity on this batch entry, where per-update work dominates.
	label := fmt.Sprintf("(%d updates)", len(updates))
	tail, err := p.beginSharedOpTail(opNameSetMultiple, jsonStr, label, updates, options)
	if err != nil {
		return jsonStr, err
	}
	if tail.delegate != nil {
		defer func() { _ = tail.delegate.Close() }() // best-effort cleanup of the temporary per-call parser
		return tail.delegate.SetMultiple(jsonStr, updates)
	}
	// Shared epilogue (opEpilogue) — see Set: hooks unwind first (After observes or transforms
	// the (string) result), then metrics record the final error flag. Conditional registration —
	// see Get.
	var applyAfter func()
	if len(tail.hooks) > 0 {
		applyAfter = func() { result, err = tail.hooks.executeAfterString(tail.hookCtx, result, err) }
	}
	if tail.metrics != nil || applyAfter != nil {
		defer p.opEpilogue(tail, opNameSetMultiple, label, func() bool { return err != nil }, applyAfter)()
	}

	// Empty updates are a validated no-op — checked AFTER cfg and input validation so one
	// code path cannot accept invalid JSON or an invalid cfg just because it carries no
	// updates (GetMultiple validates the same way before its empty-paths return). The
	// no-op still counts and hooks like every other call of this method.
	if len(updates) == 0 {
		return jsonStr, nil // No updates to apply
	}

	// Validate all paths before processing. Path SYNTAX is always validated — matching
	// validateOperationInput's policy — so a malformed index can never silently corrupt data even
	// under SkipValidation. Under SkipValidation the cheaper syntax-only internal.ValidatePath
	// is used, as in the single-path path. Iterate paths in sorted order (see sortedMapKeys): map
	// iteration order is randomized per call, so without sorting the FIRST reported invalid path
	// — and therefore the returned error — would be nondeterministic. The sorted path slice
	// is computed once and reused by the application loop below.
	sortedPaths := sortedMapKeys(updates)
	for _, path := range sortedPaths {
		// Resolve SkipValidation like Set's validateOperationInputHashed (validatePathForOptions).
		if pathErr := p.validatePathForOptions(path, options); pathErr != nil {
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
	// parseJSON (not p.Parse): the input was already validated above, so the plain stdlib
	// unmarshal that parseJSON's no-cfg path performs replaces a second, cache-less full
	// validation. p.Parse(*options) also dereferences the prepareOptions sentinel, so every call
	// would build a transient securityValidator (allocating its 256-slot cache map only
	// to discard it) — the same reason Set parses through this helper
	// after its own validateOperationInput.
	data, err := p.parseJSON(jsonStr, "set_multiple", "", options)
	if err != nil {
		p.incrementErrorCount()
		return jsonStr, &JsonsError{
			Op:      "set_multiple",
			Message: fmt.Sprintf("failed to parse JSON: %v", err),
			Err:     err,
		}
	}

	// The parsed data is modified directly, without a deep copy — the same contract Set
	// documents. p.Parse always builds a fresh tree via json.Unmarshal, so no cached parse result
	// (Get's "parse:" entries) is ever shared with this scope, and on failure the original
	// jsonStr is returned unchanged.

	// Determine if we should create paths. A per-call Config (when supplied) fully overrides
	// the processor's setting — including disabling CreatePaths when the processor default has it
	// on. When no Config is supplied, the processor's own setting applies (not the global default
	// singleton, which would silently re-enable CreatePaths on a processor built with it off).
	createPaths := resolveBoolOption(len(cfg) > 0, options.CreatePaths, p.config.CreatePaths)
	// Resolve ContinueOnError by the same rule as createPaths directly above.
	continueOnError := resolveBoolOption(len(cfg) > 0, options.ContinueOnError, p.config.ContinueOnError)
	//
	// failures accumulates per-path errors under ContinueOnError so a partial batch is REPORTED:
	// some updates can fail while others land, and the caller must be able to detect
	// every failed path.
	var failures []error
	var lastError error
	successCount := 0

	// Sorted application order (see sortedMapKeys): updates are applied sequentially to the same
	// tree, so with overlapping keys (e.g. "a" and "a.b") the application order determines
	// the final document. Ascending order is deterministic: "a" is set before "a.b",
	// so the deeper path always lands in the freshly created container.
	//
	// Values are normalized at READ time, not written back into `updates` (normalizing
	// into the caller's map would be a hidden, undocumented side effect on caller-owned data).
	// The property that matters is preserved: a later path can navigate into an earlier value
	// on the shared tree, and a typed-nil map stored by an earlier update would panic
	// that navigation (assignment to entry in nil map). Copy-on-write — nil-free values
	// are stored as passed.
	// One create-path budget shared across the WHOLE batch (SECURITY: per-update
	// maxArrayExtension caps bound a single extension, but without an aggregate cap a batch of
	// N per-site-legal updates — e.g. 2000 × "k[i][999999]" — allocates N × 16MB before the
	// output-size gate fires; measured 2.14GB from a 50-update rejected batch). The budget is
	// charged by reserveCreateBudget at every walker extension/creation site and inside the
	// recursive engine, so the batch cannot allocate more than maxArrayCreateBudget elements
	// total (the +1 slack covers the index→length conversion — see its doc).
	batchBudget := int64(maxArrayCreateBudget)
	for _, path := range sortedPaths {
		value := normalizeJSONNullContainers(updates[path])
		// Batch isolation (SECURITY): each planted value is a budget-charged deep copy
		// (fanOutSlotCopy — primitives pass through free). Storing a caller-owned container
		// by reference would let a LATER update in this batch navigate into it and write
		// there — mutating the caller's map/slice and aliasing one planted object across
		// multiple paths in the returned document. Single Set plants transiently (the tree
		// is encoded and discarded within the call), so only the batch loop can ever write
		// through a planted reference and needs the copy.
		value, copyErr := fanOutSlotCopy(value, &batchBudget)
		if copyErr != nil {
			msg := fmt.Sprintf("failed to set path '%s'", path)
			lastError = &JsonsError{
				Op:      "set_multiple",
				Path:    path,
				Message: fmt.Sprintf("%s: %v", msg, copyErr),
				Err:     copyErr,
			}
			failures = append(failures, lastError)
			if !continueOnError {
				p.incrementErrorCount()
				return jsonStr, lastError
			}
			continue
		}
		err := p.setValueAtPathWithOptions(data, path, value, createPaths, &batchBudget)
		if err != nil {
			msg := fmt.Sprintf("failed to set path '%s'", path)
			lastError = &JsonsError{
				Op:      "set_multiple",
				Path:    path,
				Message: fmt.Sprintf("%s: %v", msg, err),
				Err:     err,
			}
			failures = append(failures, lastError)
			if !continueOnError {
				p.incrementErrorCount()
				return jsonStr, lastError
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
			// errors.Join parity with the partial-failure path below: every failed path stays
			// errors.Is/As-able, not just the last one.
			Err: errors.Join(failures...),
		}
	}

	// Invalidate cached results for this JSON string since the data changed. Mirrors Set():
	// without this, a subsequent Get on the same jsonStr could be served stale parse/get results
	// from cache. Reuses the hash computed above for the validation prehash — no
	// second full-document scan.
	p.invalidateJSONCacheHashed(jsonHash)

	// Convert modified data back to JSON string — see mutationResultString
	// (fused HTML escape, encode-funnel parity).
	result, err = mutationResultString(data, resolveBoolOption(len(cfg) > 0, options.EscapeHTML, p.config.EscapeHTML), p.effectiveMutationEncodeDepthFor(len(cfg) > 0, options))
	if err != nil {
		p.incrementErrorCount()
		// Return original data if marshaling fails
		return jsonStr, &JsonsError{
			Op:      "set_multiple",
			Message: "failed to marshal modified data",
			Err:     err,
		}
	}

	// Shared mutation output tail (guardMutationOutput — the size gate plus the critical-pattern
	// result re-gate, each with error accounting). Placed BEFORE the partial-failure return so a
	// ContinueOnError batch whose landed updates introduced a pattern returns the ORIGINAL
	// document plus the guard error — emitting the modified result would ship the poisoned
	// document and drop the security signal.
	if err := p.guardMutationOutput("set_multiple", "", result, options, len(cfg) > 0, true); err != nil {
		return jsonStr, err
	}

	// Partial failure under ContinueOnError: successes were applied, so the modified document
	// is returned — but the caller must be able to detect that some updates failed (see failures
	// above). errors.Join carries every failed path as a *JsonsError.
	if len(failures) > 0 {
		p.incrementErrorCount()
		return result, errors.Join(failures...)
	}

	return result, nil
}

// SetCreate sets a value at the specified path, creating intermediate paths as needed.
// It is a convenience wrapper: SetCreate(s, p, v, cfg) is exactly Set(s, p, v, cfg'),
// where cfg' is cfg with CreatePaths forced to true.
//
// Example:
//
//	result, err := processor.SetCreate(data, "users[0].profile.name", "Alice")
func (p *Processor) SetCreate(jsonStr, path string, value any, cfg ...Config) (string, error) {
	// SAFETY: the no-cfg branch of mergeOptionsWithOverride derefs p.config; guard the nil
	// receiver here so the wrapper degrades to the delegate's own ErrProcessorClosed. The
	// original jsonStr is returned, matching Set's failure contract (and the package-level
	// SetCreate godoc's "on failure the original jsonStr is returned unmodified").
	if err := p.checkClosed(); err != nil {
		return jsonStr, err
	}
	addOpts := p.mergeOptionsWithOverride(cfg, func(o *Config) {
		o.CreatePaths = true
	})
	return p.Set(jsonStr, path, value, addOpts)
}

// SetMultipleCreate sets multiple values, creating intermediate paths as needed.
// It is a convenience wrapper: SetMultipleCreate(s, u, cfg) is exactly SetMultiple(s, u, cfg'),
// where cfg' is cfg with CreatePaths forced to true.
//
// Example:
//
//	result, err := processor.SetMultipleCreate(data, map[string]any{"user.name": "Alice", "user.age": 30})
func (p *Processor) SetMultipleCreate(jsonStr string, updates map[string]any, cfg ...Config) (string, error) {
	// SAFETY: see SetCreate — guard the nil receiver before mergeOptionsWithOverride;
	// the original jsonStr is returned, matching SetMultiple's failure contract.
	if err := p.checkClosed(); err != nil {
		return jsonStr, err
	}
	addOpts := p.mergeOptionsWithOverride(cfg, func(o *Config) {
		o.CreatePaths = true
	})
	return p.SetMultiple(jsonStr, updates, addOpts)
}
