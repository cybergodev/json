package json

import (
	"errors"
	"fmt"
)

// Delete removes a value from JSON at the specified path.
// Like Set, the mutation output honors the effective EscapeHTML option
// (default true — see Set's SECURITY note).
func (p *Processor) Delete(jsonStr, path string, cfg ...Config) (result string, err error) {
	// SAFETY: an unexpected panic in library internals surfaces as an error
	// carrying the original input (the documented Delete error contract),
	// never as a process crash. Registered first so the whole method is covered.
	defer func() {
		if r := recover(); r != nil {
			result = jsonStr
			err = recoverInternalPanic("Delete", r)
		}
	}()

	options, jsonHash, err := p.prepareOperation(jsonStr, path, cfg...)
	if err != nil {
		// Return the original input on failure, matching every other error path in this method
		// and the contract documented by Set/SetMultiple. Match Get's accounting: lifecycle
		// rejections (closed processor, concurrency limit) are not operation errors, but option
		// and input/path validation failures are.
		if !errors.Is(err, ErrProcessorClosed) && !errors.Is(err, ErrConcurrencyLimit) {
			p.incrementErrorCount()
		}
		return jsonStr, err
	}
	// Release in reverse-acquire order: options first, then governance slot.
	defer p.endGovernedOp()
	defer releaseConfig(options)

	// Shared governed-op prologue (delegation → rate limit → count → metrics → hooks) —
	// the same funnel Get/GetMultiple/SetMultiple run, replacing the former hand-rolled copy
	// so the steps cannot drift. Before-abort accounting is unchanged: the funnel records the
	// failed metrics sample itself, matching this method's former metrics-defer unwind, and
	// increments the error counter. Delete has no operation value — the funnel's Value is nil,
	// the same zero value the former HookContext carried.
	tail, tailErr := p.beginSharedOpTail(opNameDelete, jsonStr, path, nil, options)
	if tailErr != nil {
		return jsonStr, tailErr
	}
	if tail.delegate != nil {
		defer func() { _ = tail.delegate.Close() }() // best-effort cleanup of the temporary per-call parser
		return tail.delegate.Delete(jsonStr, path)
	}
	// Shared epilogue (opEpilogue): hooks unwind first and see the raw result (After hooks may
	// observe or transform the (string) result/error — per-call cfg.Hooks merged with the
	// processor's hooks inside the funnel), then metrics record the final error flag.
	// Conditional registration — see Get.
	var applyAfter func()
	if len(tail.hooks) > 0 {
		applyAfter = func() { result, err = tail.hooks.executeAfterString(tail.hookCtx, result, err) }
	}
	if tail.metrics != nil || applyAfter != nil {
		defer p.opEpilogue(tail, opNameDelete, path, func() bool { return err != nil }, applyAfter)()
	}

	// Determine cleanup options — replacement semantics: a supplied cfg
	// REPLACES the setting (including explicitly disabling it); with no cfg
	// the processor's baked configuration applies (Set documents the same
	// rule). Resolution via the shared helper.
	cleanupNulls := resolveBoolOption(len(cfg) > 0, options.CleanupNulls, p.config.CleanupNulls)
	compactArrays := resolveBoolOption(len(cfg) > 0, options.CompactArrays, p.config.CompactArrays)

	// PERFORMANCE: Fast path for simple property delete without cache or cleanup. compactArrays
	// implies cleanupNulls below (empty arrays are compacted during reconstruction), so it must
	// also opt out of this fast path. PreserveNumbers opts out too, mirroring Get's fast path —
	// unmarshalRootObject parses via stdlib (float64) and the document is re-marshalled
	// wholesale, which would rewrite every untouched big integer
	// as a float under EnableCache=false.
	if isSimplePropertyAccess(path) && !p.config.EnableCache && !p.config.PreserveNumbers && len(cfg) == 0 && !cleanupNulls && !compactArrays &&
		p.config.CustomPathParser == nil { // custom syntax: never simple
		m, isObj, err := unmarshalRootObject(jsonStr)
		if err != nil {
			p.incrementErrorCount()
			// Same "failed to parse JSON:" prefix as parseJSON's wrap — one parse failure,
			// one Message shape on every route of this method.
			return jsonStr, newOperationPathError("delete", path, fmt.Sprintf("failed to parse JSON: %v", err), ErrInvalidJSON)
		}
		if isObj {
			if _, exists := m[path]; !exists {
				p.incrementErrorCount()
				return jsonStr, newOperationPathError("delete", path, "path not found", ErrPathNotFound)
			}
			delete(m, path)
			// Fused HTML escape — contract parity with the main delete path
			// below: mutation output honors the effective EscapeHTML option.
			// The fast path requires len(cfg)==0, so the effective value is
			// the processor's baked setting (not the default singleton's).
			result, err := mutationResultString(m, p.config.EscapeHTML, p.effectiveMutationEncodeDepth())
			if err != nil {
				p.incrementErrorCount()
				return jsonStr, newOperationPathError("delete", path, "failed to marshal result", err)
			}
			// Defense-in-depth only — deletion usually shrinks the document, but the
			// EscapeHTML re-encode can GROW it (each raw <, >, & re-emits as a six-byte
			// \u00XX escape), so near the limit this gate can genuinely fire; it stays
			// because the limit must see the final bytes (encode-funnel parity with Set).
			if err := p.checkMutationOutputSize(result, p.config.MaxJSONSize, "delete", path); err != nil {
				p.incrementErrorCount()
				return jsonStr, err
			}
			// GEN-001: same critical-pattern result guard as Set (guardMutationResultCritical),
			// keeping the mutation family uniform per doc.go's re-gate contract. The gate cannot
			// fire for Delete today — the input funnel rejects the critical trio on
			// escape-normalized text and deletion inserts nothing — but it stays as
			// defense-in-depth for future Delete routes that may gain insertion semantics.
			if !p.effectiveSkipValidation(options) {
				if guardErr := guardMutationResultCritical("delete", path, result); guardErr != nil {
					p.incrementErrorCount()
					return jsonStr, guardErr
				}
			}
			return result, nil
		}
		// Not an object — fall through to full recursive processor
	}

	// Parse JSON using unified helper
	data, err := p.parseJSON(jsonStr, "delete", path, options)
	if err != nil {
		p.incrementErrorCount()
		return jsonStr, err
	}

	// If compactArrays is enabled, automatically enable cleanupNulls
	if compactArrays {
		cleanupNulls = true
	}

	// Delete the value at the specified path
	err = p.deleteValueAtPath(data, path)
	if err != nil {
		p.incrementErrorCount()
		return jsonStr, &JsonsError{
			Op:      "delete",
			Path:    path,
			Message: err.Error(),
			Err:     err,
		}
	}

	// Remove deleted markers left by array-element deletes. Both delete paths (dot notation
	// and the recursive engine) mark array elements with deletedMarker instead of splicing,
	// so ANY delete targeting an array element can leave markers — including bracket-less paths
	// ("a.0", "a.*"). Detection is by marker presence (allocation-free walk), not path shape:
	// cleanupDeletedMarkers rebuilds every container it visits, so it only runs
	// when a marker exists.
	if containsDeletedMarker(data) {
		data = p.cleanupDeletedMarkers(data)
	}

	// Invalidate cached results for this JSON string since the data changed.
	// Reuses the hash prepareOperation computed for the validation prehash —
	// no second full-document scan here.
	p.invalidateJSONCacheHashed(jsonHash)

	// Cleanup nulls if requested
	if cleanupNulls {
		data = p.cleanupNullValuesWithReconstruction(data, compactArrays)
	}

	// Convert back to JSON string — see mutationResultString (fused HTML
	// escape, encode-funnel parity).
	result, err = mutationResultString(data, resolveBoolOption(len(cfg) > 0, options.EscapeHTML, p.config.EscapeHTML), p.effectiveMutationEncodeDepth())
	if err != nil {
		p.incrementErrorCount()
		return jsonStr, &JsonsError{
			Op:      "delete",
			Path:    path,
			Message: "failed to marshal result",
			Err:     err,
		}
	}

	// See Set — output honors the effective MaxJSONSize, gated on the final
	// (already HTML-escaped) bytes. Deletion usually shrinks the document, but the
	// EscapeHTML re-encode can grow it (raw <>& re-emit as six-byte escapes); the
	// check keeps every mutation path uniform.
	if err := p.checkMutationOutputSize(result, p.mutationOutputMaxSize(options, len(cfg) > 0), "delete", path); err != nil {
		p.incrementErrorCount()
		return jsonStr, err
	}

	// GEN-001: same critical-pattern result guard as Set (guardMutationResultCritical),
	// keeping the mutation family uniform per doc.go's re-gate contract. The gate cannot
	// fire for Delete today — the input funnel rejects the critical trio on
	// escape-normalized text and deletion inserts nothing — but it stays as
	// defense-in-depth for future Delete routes that may gain insertion semantics.
	// SkipValidation skips it exactly like the input-side critical scan.
	if !p.effectiveSkipValidation(options) {
		if guardErr := guardMutationResultCritical("delete", path, result); guardErr != nil {
			p.incrementErrorCount()
			return jsonStr, guardErr
		}
	}

	return result, nil
}

// DeleteClean removes a value from JSON.
// It also cleans up the resulting null placeholders and empty array slots.
// It is a convenience wrapper:
// DeleteClean(s, p, cfg) is exactly Delete(s, p, cfg'),
// where cfg' is cfg with CleanupNulls and CompactArrays forced to true.
func (p *Processor) DeleteClean(jsonStr, path string, cfg ...Config) (string, error) {
	// SAFETY: see SetCreate — guard the nil receiver before mergeOptionsWithOverride;
	// the original jsonStr is returned, matching Delete's failure contract.
	if err := p.checkClosed(); err != nil {
		return jsonStr, err
	}
	cleanupOpts := p.mergeOptionsWithOverride(cfg, func(o *Config) {
		o.CleanupNulls = true
		o.CompactArrays = true
	})
	return p.Delete(jsonStr, path, cleanupOpts)
}
