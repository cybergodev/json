package json

import (
	"fmt"

	"github.com/cybergodev/json/internal"
)

// iterRoot resolves the iteration root for the Foreach* family: closed-check, then Get at path.
// Get already guarantees an independent tree for mutation callbacks — a defensive deep copy on cache hits,
// a freshly parsed tree when the cache is off —
// so an extra copy is needed only when Get may have handed back the SHARED cached tree itself (EnableCache + CacheSharedResults).
// In that one mode a copy failure returns an error instead of the original data: handing the cached tree to mutation callbacks would poison it for concurrent readers,
// mirroring copyResultForCaller's error-propagating discipline (never alias the cached tree).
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
			// *JsonsError like every other error leaving the Foreach* family (
			// the one bare fmt.Errorf in the family broke errors.As classification).
			return nil, &JsonsError{
				Op:      "foreach",
				Message: "failed to isolate iteration root from cached data",
				Err:     copyErr,
			}
		}
		return dataCopy, nil
	}
	return data, nil
}

// Foreach iterates over JSON arrays or objects using this processor
//
// Foreach is the void convenience form: an invalid document, a failed path resolution,
// or a closed processor silently skips the callback entirely. ForeachWithError is the error-returning counterpart —
// identical traversal, but setup failures surface as an error and the callback controls iteration via its return value:
//
//	err := p.ForeachWithError(jsonStr, ".", func(key any, item *json.IterableValue) error {
//	 // ...
//	 return nil
//	})
//
// PANIC BEHAVIOR: a panicking fn callback is recovered and logged;
// iteration stops and Foreach returns normally with NO error (the WithError twins surface it as an error).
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
// A target that is neither array nor object is a silent zero-invocation success here (0 callbacks, nil error) —
// the same split ForeachWithError's godoc pins.
// ForeachWithPathAndControl is the variant that reports it (ErrTypeMismatch, "value is not iterable").
//
// PANIC BEHAVIOR: a panicking fn callback is recovered and logged; iteration stops and ForeachWithPath returns nil —
// indistinguishable from a completed run.
func (p *Processor) ForeachWithPath(jsonStr, path string, fn func(key any, item *IterableValue), cfg ...Config) error {
	data, err := p.iterRoot(jsonStr, path, cfg...)
	if err != nil {
		return err
	}
	foreachWithIterableValue(data, fn)
	return nil
}

// ForeachWithPathAndIterator iterates over JSON at a path with path information.
// err reports the governed read of jsonStr at path (the Get error surface); the callback signals flow via IteratorControl,
// not errors.
func (p *Processor) ForeachWithPathAndIterator(jsonStr, path string, fn func(key any, item *IterableValue, currentPath string) IteratorControl, cfg ...Config) error {
	data, err := p.iterRoot(jsonStr, path, cfg...)
	if err != nil {
		return err
	}
	return foreachWithPathIterableValue(data, "", fn)
}

// ForeachWithPathAndControl iterates with control over iteration flow.
// err reports the governed read of jsonStr at path (the Get error surface); the callback signals flow via IteratorControl,
// not errors.
func (p *Processor) ForeachWithPathAndControl(jsonStr, path string, fn func(key any, value any) IteratorControl, cfg ...Config) error {
	data, err := p.iterRoot(jsonStr, path, cfg...)
	if err != nil {
		return err
	}
	return foreachOnValue(data, fn)
}

// ForeachReturn iterates over JSON arrays or objects and returns the modified JSON string.
// The callback can mutate the iterated containers via the value returned by item.GetData() (a reference into the working copy): changes to maps/slices are reflected in the marshaled result.
// Replacing scalars in place is not possible through the IterableValue itself. Like Set,
// the returned document honors the effective EscapeHTML option (default true — see Set's SECURITY note).
//
// PANIC BEHAVIOR: a panicking fn callback aborts the run with an error ("iteration callback panicked") and the document is NOT re-encoded —
// the returned string is the original input. The void Foreach variants keep the recover-and-log contract instead (indistinguishable from a completed run);
// use ForeachReturn or ForeachWithError when a partial run must be visible.
//
// GOVERNANCE NOTE: only the parse (iterRoot → Get) holds the governed slot.
// The re-encode and output-guard tail runs after that slot is released —
// an intentional exception to Close()'s drain model. The tail is safe against a
// concurrent Close for an IMPLEMENTATION reason, not "immutable pools": guardMutationOutput
// resolves the processor's own securityValidator, whose Close only CAS-swaps in a disabled
// sentinel and never frees the immutable pattern tables — so a post-release Close can
// disable the validation CACHE but cannot invalidate the tables the tail reads. Keep that
// invariant (Close never releases pattern tables) true when extending the tail.
func (p *Processor) ForeachReturn(jsonStr string, fn func(key any, item *IterableValue), cfg ...Config) (result string, err error) {
	// SAFETY: this is the mutation family's only (string, error) entry WITHOUT an entry
	// recover net — Set/SetMultiple/Delete register one as their first statement, converting
	// an unexpected internal panic into the family's error contract (original document +
	// error) instead of crashing the caller's process. Same net, same label convention;
	// the callback kernel has its own net above, so this one covers the re-encode and
	// output-guard tail (mutationResultString / guardMutationOutput).
	defer func() {
		if r := recover(); r != nil {
			result = jsonStr
			err = recoverInternalPanic("ForeachReturn", r)
		}
	}()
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
	// SECURITY/CONSISTENCY: the (string, error) signature implies the result reflects a
	// COMPLETE run. The void kernel recovers a panicking callback into a log line and stops,
	// so re-encoding afterwards would return the half-mutated tree with nil error — a caller
	// persisting the output would silently record a partially-applied batch. Surface the
	// panic as an error instead and skip the re-encode entirely.
	if walkErr := foreachWithIterableValueChecked(data, fn); walkErr != nil {
		return jsonStr, &JsonsError{
			Op:      "foreach_return",
			Message: "iteration callback panicked; document not re-encoded",
			Err:     walkErr,
		}
	}
	// Per-call override convention for the fused HTML escape: a supplied cfg
	// wins, else the processor's setting (resolveBoolOption — the same rule
	// Set applies). The escape is fused into the re-encode pass — see mutationResultString.
	escapeHTML := resolveBoolOption(hasCfg, options.EscapeHTML, p.config.EscapeHTML)
	result, err = mutationResultString(data, escapeHTML, p.effectiveMutationEncodeDepthFor(hasCfg, options))
	if err != nil {
		// Wrapped like every other mutation path's encode failure
		// (Set/Delete/SetMultiple), so callers can errors.As a JsonsError.
		return jsonStr, &JsonsError{
			Op:      "foreach_return",
			Message: "failed to marshal modified data",
			Err:     err,
		}
	}
	// Shared family output gates (see guardMutationOutput): size gate + the re-gate contract result
	// guard. countErrors=false preserves this entry's no-count contract — the one
	// divergence the consolidated copies carried. SkipValidation resolution inside the
	// helper (effectiveSkipValidation) is behavior-identical to the explicit
	// resolveBoolOption form this site used: a supplied cfg REPLACES the processor's
	// baked flag, no cfg uses the baked flag.
	if err := p.guardMutationOutput("foreach_return", "", result, options, hasCfg, false); err != nil {
		return jsonStr, err
	}
	return result, nil
}

// ForeachNested recursively iterates over all nested JSON structures.
//
// DEPTH LIMIT: iteration STOPS at the first subtree deeper than foreachNestedMaxDepth (200) —
// the walk aborts, so shallow siblings AFTER the deep subtree are not visited either.
// The void variant reports no error; ForeachNestedWithError surfaces the limit as an error instead.
//
// ForeachNested is the void convenience form that drops errors — a failed parse or a closed processor silently skips the callback.
// ForeachNestedWithError is the error-returning counterpart with identical traversal (its callback must return nil to continue).
//
// PANIC BEHAVIOR: a panicking fn callback is recovered and logged;
// iteration stops and ForeachNested returns normally with NO error (ForeachNestedWithError surfaces it).
func (p *Processor) ForeachNested(jsonStr string, fn func(key any, item *IterableValue), cfg ...Config) {
	data, err := p.iterRoot(jsonStr, ".", cfg...)
	if err != nil {
		return
	}
	foreachNestedOnValue(data, fn)
}

// ForeachWithError iterates over JSON arrays or objects with error-returning callback.
// The callback returns an error to signal iteration control:
// - nil: continue iteration
// - errBreak (via item.Break()): stop iteration without error
// - other error: stop iteration and return the error
//
// Scalar-root behavior: a SCALAR root document silently no-ops (nil, zero callback invocations);
// ForeachWithPathAndIterator / ForeachWithPathAndControl return ErrTypeMismatch for that input —
// pick the Path variants when a scalar root must be an error.
//
// Example:
//
//	err := processor.ForeachWithError(jsonStr, ".", func(key any, item *json.IterableValue) error {
//	 if item.GetInt("id") == targetId {
//	  return item.Break() // stop iteration
//	 }
//	 return nil // continue
//	})
func (p *Processor) ForeachWithError(jsonStr, path string, fn func(key any, item *IterableValue) error, cfg ...Config) error {
	data, err := p.iterRoot(jsonStr, path, cfg...)
	if err != nil {
		return err
	}
	return foreachWithIterableValueError(data, fn)
}

// ForeachNestedWithError recursively iterates over all nested JSON structures, with error-returning callback.
//
// Example:
//
//	err := processor.ForeachNestedWithError(jsonStr, func(key any, item *json.IterableValue) error {
//	 fmt.Printf("Key: %v\n", key)
//	 return nil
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
// The returned CompiledPath can be reused for multiple GetCompiled operations (Set/Delete variants do not exist yet).
// Call Release() on the returned CompiledPath when done to return it to the pool.
// Paths are validated before compilation: the built-in branch runs the same security scan as Get/Set/Delete,
// and parse or validation failures return the same path errors Get reports for that path.
// the custom-parser branch the shared length bound only. A processor with Config.CustomPathParser compiles LOCALLY with its configured parser —
// the global cache is keyed by path string and parses with the built-in parser,
// so a hit would silently hand back standard-syntax segments; GetCompiled would navigate differently from every Get/Set on the same processor.
// Custom-compiled paths bypass the compile cache (parser identity is not a cache key);
// Release() still returns them to the shared object pool.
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

// GetCompiled retrieves a value from JSON using a pre-compiled path. PERFORMANCE: Skips path parsing,
// and with EnableCache the document parse is shared with Get/PreParse through the parse cache —
// the second and later calls on one document pay a validation-cache lookup and one map lookup instead of a full validate+unmarshal.
// SECURITY: the JSON input passes all configured validation (size, depth, patterns) in the validateAndCacheKey funnel.
// The path string was checked when CompilePath built it — full security scan for built-in syntax,
// length bound only for custom parsers — and GetCompiled itself takes a *CompiledPath, so no path string is re-checked here.
//
// SCOPE: compiled navigation does not replicate Get's distributed reads — Get-only distribution
// lives on the explicit wildcard forms (e.g. "arr[*].key", "m[*][0]"). For the non-wildcard shapes
// both engines agree since the AUDIT-003 gate: a property path over an array errors on both
// (ErrTypeMismatch), and a leading index over nested arrays reads the first inner array plainly on
// both. Migrate such paths to GetCompiled only after checking their shape (see CompiledPath.Get).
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

	// Parse-cache reuse, mirroring Get's funnel. Parse re-validated and re-unmarshaled the
	// WHOLE document on every call — the dominant repeated-access cost (a cached Get of the
	// same document measured ~7x faster). ONE funnel for both cache states: with EnableCache
	// off, validateAndCacheKey returns the zero key and every cache op below is inert, so
	// the decode runs through the same parseJSON call — one error shape per failure class
	// per method (a Parse-shaped decode error leaked from the cache-off branch in the
	// funnel's first revision).
	//
	// Governance: Parse's beginGovernedOp covered validation+parse before; this window
	// carries its own slot (validateAndCacheKey and parseJSON are ungoverned helpers, and
	// cp.Get is unguarded, so the acquire is never nested).
	if err := p.beginGovernedOp(); err != nil {
		return nil, err
	}
	defer p.endGovernedOp()

	// No per-call cfg surface: the options are always the no-cfg representative
	// (OptHash-0 parse-cache keys shared with Get's no-cfg entries, baked
	// PreserveNumbers/SkipValidation semantics). Under SkipValidation
	// validateAndCacheKey returns the zero key — the cache lookups below stay inert
	// and every call re-parses. Deliberately NOT Get's contract: Get resolves
	// skip-mode to a REAL cache key and serves/stores entries (skip silences the
	// SECURITY scan, not the cache); the PreParse/Valid/GetCompiled/GetFromParsed
	// family keeps the inert-key re-parse behavior.
	parseCacheKey, err := p.validateAndCacheKey("parse", jsonStr, &defaultConfigSingleton)
	if err != nil {
		return nil, err
	}

	// Shared document-cache funnel (parseWithDocumentCache); GetCompiled does not count
	// parse errors (countParseErrors=false) — family parity with PreParse.
	data, err := p.parseWithDocumentCache(jsonStr, "get_compiled", "", &defaultConfigSingleton, parseCacheKey, false)
	if err != nil {
		return nil, err
	}

	navigated, navErr := cp.Get(data)
	if navErr != nil {
		return nil, navErr
	}
	// The parsed tree is SHARED with every other cache consumer: without the copy a caller
	// mutation of the returned subtree would poison the parse cache for every later
	// Get/GetCompiled on this document (Get's copyResultForCaller policy, both paths).
	return p.copyResultForCaller(navigated, "", "get_compiled", "cache")
}
