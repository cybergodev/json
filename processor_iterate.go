package json

import (
	"fmt"

	"github.com/cybergodev/json/internal"
)

// iterRoot resolves the iteration root for the Foreach* family: closed-check, then Get at path.
// Get already guarantees an independent tree for mutation callbacks — a defensive deep copy
// on cache hits, a freshly parsed tree when the cache is off — so an extra copy is needed only
// when Get may have handed back the SHARED cached tree itself (EnableCache + CacheSharedResults).
// In that one mode a copy failure returns an error instead of the original data: handing
// the cached tree to mutation callbacks would poison it for concurrent readers, mirroring
// safeCopyResult's "return nil rather than alias" discipline.
func (p *Processor) iterRoot(jsonStr, path string, cfg ...Config) (data any, err error) {
	// SAFETY: the Foreach* family's shared entry — a panic here would escape
	// every iterator method; surface it as the family's normal error path
	// (void-signature variants already skip callbacks on a nil data).
	defer func() {
		if r := recover(); r != nil {
			data = nil
			err = recoverInternalPanic("iteration", r)
		}
	}()

	if err := p.checkClosed(); err != nil {
		return nil, err
	}
	data, err = p.Get(jsonStr, path, cfg...)
	if err != nil {
		return nil, err
	}
	if p.config.EnableCache && p.config.CacheSharedResults {
		dataCopy, copyErr := deepCopySubtree(data)
		if copyErr != nil {
			return nil, fmt.Errorf("foreach: failed to isolate iteration root from cached data: %w", copyErr)
		}
		return dataCopy, nil
	}
	return data, nil
}

// Foreach iterates over JSON arrays or objects using this processor
//
// Deprecated: Foreach drops errors — an invalid document, a failed path resolution,
// or a closed processor silently skips the callback entirely.
// Use ForeachWithError, which returns the error (its callback must return nil to continue):
//
//	err := p.ForeachWithError(jsonStr, ".", func(key any, item *json.IterableValue) error {
//	    // ...
//	    return nil
//	})
//
// PANIC BEHAVIOR: a panicking fn callback is recovered and logged;
// iteration stops and Foreach returns normally with NO error
// (the WithError twins surface it as an error).
//
// Foreach will not be removed within v1.
func (p *Processor) Foreach(jsonStr string, fn func(key any, item *IterableValue), cfg ...Config) {
	data, err := p.iterRoot(jsonStr, ".", cfg...)
	if err != nil {
		return
	}
	foreachWithIterableValue(data, fn)
}

// ForeachWithPath iterates over JSON arrays or objects at a specific path using this processor.
// This allows using custom processor configurations (security limits, nesting depth, etc.)
//
// A target that is neither array nor object is a silent zero-invocation success here (0 callbacks,
// nil error) — the same split ForeachWithError's godoc pins.
// ForeachWithPathAndControl is the variant that reports it (ErrTypeMismatch,
// "value is not iterable").
//
// PANIC BEHAVIOR: a panicking fn callback is recovered and logged;
// iteration stops and ForeachWithPath returns nil — indistinguishable from a completed run.
func (p *Processor) ForeachWithPath(jsonStr, path string, fn func(key any, item *IterableValue), cfg ...Config) error {
	data, err := p.iterRoot(jsonStr, path, cfg...)
	if err != nil {
		return err
	}
	foreachWithIterableValue(data, fn)
	return nil
}

// ForeachWithPathAndIterator iterates over JSON at a path with path information
func (p *Processor) ForeachWithPathAndIterator(jsonStr, path string, fn func(key any, item *IterableValue, currentPath string) IteratorControl, cfg ...Config) error {
	data, err := p.iterRoot(jsonStr, path, cfg...)
	if err != nil {
		return err
	}
	return foreachWithPathIterableValue(data, "", fn)
}

// ForeachWithPathAndControl iterates with control over iteration flow
func (p *Processor) ForeachWithPathAndControl(jsonStr, path string, fn func(key any, value any) IteratorControl, cfg ...Config) error {
	data, err := p.iterRoot(jsonStr, path, cfg...)
	if err != nil {
		return err
	}
	return foreachOnValue(data, fn)
}

// ForeachReturn iterates over JSON arrays or objects and returns the modified JSON string.
// The callback can mutate the iterated containers via the value returned by item.GetData()
// (a reference into the working copy):
// changes to maps/slices are reflected in the marshaled result.
// Replacing scalars in place is not possible through the IterableValue itself. Like Set,
// the returned document honors the effective EscapeHTML option (default true —
// see Set's SECURITY note).
func (p *Processor) ForeachReturn(jsonStr string, fn func(key any, item *IterableValue), cfg ...Config) (string, error) {
	// prepareOptions resolves the per-call cfg through Config.Validate — the same funnel
	// Set/SetMultiple/Delete use. The previous hand-parsed reads diverged from the mutation
	// family: with a zero cfg{} the output cap shrank to the processor's baked limit where
	// Set resolves 0 to the DefaultMaxJSONSize ceiling (mutationOutputMaxSize), and an
	// oversized per-call cap was hand-clamped here instead of validated once.
	options, err := p.prepareOptions(cfg...)
	if err != nil {
		return "", err
	}
	defer releaseConfig(options)
	hasCfg := len(cfg) > 0

	data, err := p.iterRoot(jsonStr, ".", cfg...)
	if err != nil {
		return "", err
	}
	foreachWithIterableValue(data, fn)
	// Per-call override convention for the fused HTML escape: a supplied cfg
	// wins, else the processor's setting (resolveBoolOption — the same rule
	// Set applies). The escape is fused into the re-encode pass — see mutationResultString.
	escapeHTML := resolveBoolOption(hasCfg, options.EscapeHTML, p.config.EscapeHTML)
	result, err := mutationResultString(data, escapeHTML, p.effectiveMutationEncodeDepth())
	if err != nil {
		// Wrapped like every other mutation path's encode failure
		// (Set/Delete/SetMultiple), so callers can errors.As a JsonsError.
		return jsonStr, &JsonsError{
			Op:      "foreach_return",
			Message: "failed to marshal modified data",
			Err:     err,
		}
	}
	// Like Set/Delete, the re-encoded output honors MaxJSONSize (a mutation callback can grow
	// the document past the limit) — mutationOutputMaxSize reads the validated options, so a
	// per-call 0 resolves to the DefaultMaxJSONSize default exactly as it does for Set.
	maxSize := p.mutationOutputMaxSize(options, hasCfg)
	if err := p.checkMutationOutputSize(result, maxSize, "foreach_return", ""); err != nil {
		return jsonStr, err
	}
	// GEN-001 critical-pattern gate, same as Set: input validation already rejected the
	// document, so only this call's callback can introduce a pattern into the re-encoded
	// output — without the gate ForeachReturn could emit a document the library itself
	// refuses to read back. SkipValidation mirrors Set's per-call resolution: a supplied
	// cfg REPLACES the processor's baked flag, no cfg uses the baked flag.
	// DisableDefaultPatterns keeps critical patterns enforced (input-funnel parity).
	skipValidation := resolveBoolOption(hasCfg, options.SkipValidation, p.config.SkipValidation)
	if !skipValidation {
		if guardErr := guardMutationResultCritical("foreach_return", "", result); guardErr != nil {
			return jsonStr, guardErr
		}
	}
	return result, nil
}

// ForeachNested recursively iterates over all nested JSON structures.
// This method traverses through all nested objects and arrays.
//
// DEPTH LIMIT: subtrees deeper than foreachNestedMaxDepth (200) are silently skipped —
// the void variant reports no error; ForeachNestedWithError surfaces the limit
// as an error instead.
//
// Deprecated: ForeachNested drops errors the same way Foreach does —
// a failed parse or closed processor silently skips the callback.
// Use ForeachNestedWithError, which returns the error (its callback must return nil to continue).
// ForeachNested will not be removed within v1.
//
// PANIC BEHAVIOR: a panicking fn callback is recovered and logged;
// iteration stops and ForeachNested returns normally with NO error
// (ForeachNestedWithError surfaces it).
func (p *Processor) ForeachNested(jsonStr string, fn func(key any, item *IterableValue), cfg ...Config) {
	data, err := p.iterRoot(jsonStr, ".", cfg...)
	if err != nil {
		return
	}
	foreachNestedOnValue(data, fn)
}

// ForeachWithError iterates over JSON arrays or objects with error-returning callback.
// The callback returns an error to signal iteration control:
//   - nil: continue iteration
//   - errBreak (via item.Break()): stop iteration without error
//   - other error: stop iteration and return the error
//
// Scalar-root behavior: a SCALAR root document silently no-ops (nil, zero callback invocations);
// ForeachWithPathAndIterator / ForeachWithPathAndControl return ErrTypeMismatch for that input —
// pick the Path variants when a scalar root must be an error.
//
// Example:
//
//	err := processor.ForeachWithError(jsonStr, ".", func(key any, item *json.IterableValue) error {
//	    if item.GetInt("id") == targetId {
//	        return item.Break() // stop iteration
//	    }
//	    return nil // continue
//	})
func (p *Processor) ForeachWithError(jsonStr, path string, fn func(key any, item *IterableValue) error, cfg ...Config) error {
	data, err := p.iterRoot(jsonStr, path, cfg...)
	if err != nil {
		return err
	}
	return foreachWithIterableValueError(data, fn)
}

// ForeachNestedWithError recursively iterates over all nested JSON structures,
// with error-returning callback.
//
// Example:
//
//	err := processor.ForeachNestedWithError(jsonStr, func(key any, item *json.IterableValue) error {
//	    fmt.Printf("Key: %v\n", key)
//	    return nil
//	})
func (p *Processor) ForeachNestedWithError(jsonStr string, fn func(key any, item *IterableValue) error, cfg ...Config) error {
	data, err := p.iterRoot(jsonStr, ".", cfg...)
	if err != nil {
		return err
	}
	return foreachNestedOnValueError(data, fn)
}

// ============================================================================
// COMPILED PATH METHODS
// PERFORMANCE: Pre-parsed paths for repeated operations with zero-parse overhead
// ============================================================================

// CompilePath compiles a JSON path string into a CompiledPath for fast repeated operations.
// The returned CompiledPath can be reused for multiple GetCompiled operations
// (Set/Delete variants do not exist yet).
// Call Release() on the returned CompiledPath when done to return it to the pool.
// Paths are validated before compilation: the built-in branch runs the same security
// scan as Get/Set/Delete, the custom-parser branch the shared length bound only.
// A processor with Config.CustomPathParser compiles LOCALLY with its configured parser —
// the global cache is keyed by path string and parses with the built-in parser,
// so a hit would silently hand back standard-syntax segments;
// GetCompiled would navigate differently from every Get/Set on the same processor.
// Custom-compiled paths bypass the compile cache
// (parser identity is not a cache key); Release() still returns them to the shared object pool.
func (p *Processor) CompilePath(path string) (cp *CompiledPath, err error) {
	// SAFETY: see Get — internal panics surface as an error, not a crash.
	defer func() {
		if r := recover(); r != nil {
			cp = nil
			err = recoverInternalPanic("CompilePath", r)
		}
	}()

	if err := p.checkClosed(); err != nil {
		return nil, err
	}

	if p.config.CustomPathParser != nil {
		// Custom syntaxes may legitimately carry characters the built-in security scan
		// rejects (e.g. JSONPath-style ".." recursive descent), so custom parsing enforces
		// only the shared length bound; syntax correctness is the custom parser's contract.
		if maxLen := p.securityValidator.maxPathLength; len(path) > maxLen {
			return nil, newPathError(path, fmt.Sprintf("path length %d exceeds maximum %d", len(path), maxLen), ErrInvalidPath)
		}
		segments, err := parsePathGuarded(p.config.CustomPathParser, path)
		if err != nil {
			return nil, err
		}
		return internal.NewCompiledPathFromSegments(path, segments)
	}

	// Same security funnel as Get/Set/Delete: a path Get would reject with
	// ErrSecurityViolation must not slip in via CompilePath+GetCompiled
	// (length bound, injection/traversal shapes, then syntax).
	if err := p.validatePath(path); err != nil {
		return nil, err
	}
	// Use the global compiled path cache for frequently used paths
	return internal.GetGlobalCompiledPathCache().Get(path)
}

// GetCompiled retrieves a value from JSON using a pre-compiled path.
// PERFORMANCE: Skips path parsing for faster repeated operations.
// SECURITY: the JSON input passes all configured validation (size, depth, patterns)
// inside Parse. The path string was checked when CompilePath built it — full security
// scan for built-in syntax, length bound only for custom parsers — and GetCompiled
// itself takes a *CompiledPath, so no path string is re-checked here.
//
// SCOPE: compiled navigation does not replicate Get's distributed reads,
// and the two distributed shapes diverge differently:
// a property path over an array of objects fails loudly (ErrTypeMismatch),
// while an index over nested arrays-of-objects SILENTLY returns the first inner array's element,
// where Get returns the distributed result — a quiet wrong answer.
// Migrate such paths to GetCompiled only after checking their shape (see CompiledPath.Get).
func (p *Processor) GetCompiled(jsonStr string, cp *CompiledPath) (result any, err error) {
	// SAFETY: see Get — internal panics surface as an error, not a crash.
	defer func() {
		if r := recover(); r != nil {
			result = nil
			err = recoverInternalPanic("GetCompiled", r)
		}
	}()

	if err := p.checkClosed(); err != nil {
		return nil, err
	}

	// Guard the parameter before navigation: a nil *CompiledPath would panic
	// inside cp.Get (nil receiver dereferences cp.segments). The closed-
	// processor check above returned early for this case, masking the panic
	// in tests — on an active processor it crashed.
	if cp == nil {
		return nil, &JsonsError{
			Op:      "get_compiled",
			Message: "compiled path is nil",
			Err:     errOperationFailed,
		}
	}

	// Validation happens inside Parse, which is governed via beginGovernedOp.
	var data any
	if err := p.Parse(jsonStr, &data); err != nil {
		return nil, err
	}

	return cp.Get(data)
}
