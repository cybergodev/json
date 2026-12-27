package json

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/cybergodev/json/internal"
)

// SafeGet performs a type-safe get operation. Accepts optional Config for controlling validation,
// security, and caching behavior. An empty path is root access, mirroring Get — the result wraps the whole document.
func (p *Processor) SafeGet(jsonStr, path string, cfg ...Config) AccessResult {
	// Validate inputs
	if jsonStr == "" {
		return AccessResult{Exists: false}
	}

	// Perform the get operation
	value, err := p.Get(jsonStr, path, cfg...)
	if err != nil {
		return AccessResult{Exists: false}
	}

	// Determine the type. typeName mirrors fmt.Sprintf("%T") for the JSON value universe (nil ->
	// "null" per the AccessResult contract) without the per-call reflection (profiling showed
	// fmt.Sprintf dominated SafeGet's benchmark allocations).
	valueType := typeName(value)

	return AccessResult{
		Value:  value,
		Exists: true,
		Type:   valueType,
	}
}

// typeName returns the type label AccessResult.Type carries: byte-identical to fmt.Sprintf("%T", v) for every JSON value shape (including json.Number from preserve-numbers decoding),
// with nil mapped to "null" per the SafeGet contract. Exotic types fall back to Sprintf.
func typeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "bool"
	case float64:
		return "float64"
	case string:
		return "string"
	case Number:
		return "json.Number"
	case json.Number:
		return "json.Number"
	case map[string]any:
		return "map[string]interface {}"
	case []any:
		return "[]interface {}"
	case int64:
		return "int64"
	case int:
		return "int"
	default:
		return fmt.Sprintf("%T", v)
	}
}

// Get retrieves a value from JSON at the specified path. Returns the value as any and requires type assertion.
// On success with a cache-enabled processor the returned maps/slices are defensive copies,
// so caller mutation does not poison the cache (Config.CacheSharedResults opts into shared, do-not-mutate results).
//
// JSON Pointer note: the "/" path reads the ROOT OBJECT's empty-key member per RFC 6901.
// The mutation operations disagree about "/" itself (pinned v1 behavior): Set replaces the
// WHOLE document (root spelling), while Delete treats "/" as the root and rejects it — and
// neither can address the empty-key member ("//" navigates INTO its own empty key, two
// segments; there is no mutation spelling for it). Aligning all operations would be a
// breaking change and is out of scope for v1.
//
// EXTRACT TOLERANCE: extract syntax ("{field}") is batch-shaped —
// a MISSING single extract field returns (nil, nil), not ErrPathNotFound,
// matching the multi-field arm (synthesizes an empty map)
// and the array-of-objects arm (skips elements missing the field).
// SafeGet therefore reports Exists=true, Type="null" for a missing extract field —
// indistinguishable from a real JSON null leaf;
// check the source document's shape when that distinction matters.
//
// Errors:
//   - ErrInvalidJSON: jsonStr is not valid JSON
//   - ErrPathNotFound: path does not exist in the JSON structure
//   - ErrTypeMismatch: a segment's access does not fit the container type (property on a scalar/array,
//     index over a map without the numeric-string key, slice over a non-array, wildcard over a scalar) —
//     parity with GetCompiled
//   - ErrSizeLimit / ErrDepthLimit / ErrSecurityViolation: jsonStr fails the validation gates
//   - ErrConcurrencyLimit / ErrRateLimit: governance rejection (MaxConcurrency reached / MaxOperationsPerSecond exceeded, when configured)
//   - ErrProcessorClosed: processor has been closed
//
// Parity: Get and GetCompiled agree on verdict AND value for every path both engines execute;
// the distributed reads the former tolerances served live on the wildcard forms (see docs/COMPATIBILITY.md, Engine Verdict Convergence).
//
// Example:
//
//	value, err := processor.Get(`{"user":{"name":"Alice"}}`, "user.name")
//	name := value.(string)
func (p *Processor) Get(jsonStr, path string, cfg ...Config) (result any, err error) {
	// SAFETY: an unexpected panic in library internals (path resolution, security scanning, cache
	// handling) surfaces as an error, never as a process crash. Registered first so the whole
	// method is covered; the opEpilogue below converts an in-flight panic for hooks/metrics
	// before this net re-converts it (see opEpilogue's panic-accuracy note).
	defer func() {
		if r := recover(); r != nil {
			result = nil
			err = recoverInternalPanic("Get", r)
		}
	}()

	// Concurrency governance: register the in-flight op (so Close() can drain it
	// via waitForActiveOps) and acquire the semaphore. Released by endGovernedOp.
	if err := p.beginGovernedOp(); err != nil {
		return nil, err
	}
	defer p.endGovernedOp()

	options, err := p.prepareOptions(cfg...)
	if err != nil {
		p.incrementErrorCount()
		return nil, err
	}
	defer releaseConfig(options)

	// PERFORMANCE: hash the document ONCE when the result cache is enabled and share it
	// with the validation cache and both cache keys below. With the cache disabled Get never
	// needs a hash, so validation computes its own.
	jsonHash := uint64(0)
	if p.config.EnableCache {
		jsonHash = hashStringToUint64(jsonStr)
	}
	// Validate input BEFORE the shared tail — Set/Delete's funnel order (validate, then
	// delegate/limit/count/hook): invalid input is counted as an error but no longer fires
	// hooks, counts an operation, or records a metrics sample.
	if err := p.validateOperationInputHashed(jsonStr, path, options, jsonHash, p.config.EnableCache); err != nil {
		p.incrementErrorCount()
		return nil, err
	}

	// Shared tail: per-call-parser delegation check → rate limit → operation count →
	// metrics → hooks (see beginSharedOpTail for the registration contract and unwind order).
	tail, err := p.beginSharedOpTail(opNameGet, jsonStr, path, nil, options)
	if err != nil {
		return nil, err
	}
	if tail.delegate != nil {
		defer func() { _ = tail.delegate.Close() }() // best-effort cleanup of the temporary per-call parser
		return tail.delegate.Get(jsonStr, path)
	}
	// Metrics closure registered only when metrics are enabled; err is captured so the success
	// flag reflects the final return value. tail.metrics also carries the collector for the
	// cache hit/miss counters below.
	m := tail.metrics
	// Shared epilogue (opEpilogue): hooks unwind first and see the raw result, then metrics
	// record the final error flag — the historical order, in one place so the label/flag
	// handling cannot drift again. Registered ONLY when metrics or hooks are
	// present: on the default configuration the epilogue is a no-op, and an unconditional
	// registration paid two closure allocations + a non-open-coded defer per operation.
	var applyAfter func()
	if len(tail.hooks) > 0 {
		applyAfter = func() { result, err = tail.hooks.executeAfter(tail.hookCtx, result, err) }
	}
	if m != nil || applyAfter != nil {
		defer p.opEpilogue(tail, opNameGet, path, func() bool { return err != nil }, applyAfter)()
	}

	// PERFORMANCE: Fast path for simple property access without cache overhead.
	// Bypasses hash computation, cache key creation, and recursive processor
	// for the most common case: single-key lookup on a JSON object.
	//
	// PreserveNumbers must be off for this path: unmarshalRootObject uses stdlib
	// json.Unmarshal which always yields float64, so a big-integer property would
	// lose precision here. When PreserveNumbers is on, fall through to parseJSON
	// (which routes to p.Parse and preserves json.Number).
	if isSimplePropertyAccess(path) && !p.config.EnableCache && !p.config.PreserveNumbers && len(cfg) == 0 &&
		p.config.CustomPathParser == nil { // custom syntax: never simple
		obj, isObj, parseErr := unmarshalRootObject(jsonStr)
		if parseErr != nil {
			p.incrementErrorCount()
			// Same Message prefix as the recursive route's parseJSON wrap — one Message
			// shape per failure class per method (mirrors Delete's fast-path fix).
			return nil, &JsonsError{
				Op:      "get",
				Path:    path,
				Message: fmt.Sprintf("failed to parse JSON: %v", parseErr),
				Err:     ErrInvalidJSON,
			}
		}
		if isObj {
			if val, exists := obj[path]; exists {
				return val, nil
			}
			// Counted like every other error exit — the recursive path
			// below counts the same failure, so the fast path must too.
			p.incrementErrorCount()
			// Same error SHAPE as the recursive route's wrap below (Message = the sentinel's
			// text, Err = the sentinel): one failure class, one shape on every route. The bare
			// sentinel was the only unwrapped error return in the governed family, and
			// errors.As(*JsonsError) consumers saw two shapes inside one method; errors.Is
			// matches both through the wrap.
			return nil, &JsonsError{
				Op:      "get",
				Path:    path,
				Message: ErrPathNotFound.Error(),
				Err:     ErrPathNotFound,
			}
		}
		// Not an object — fall through to full recursive processor
	}

	// PERFORMANCE: Skip hash and cache operations when cache is disabled
	if !p.config.EnableCache {
		data, parseErr := p.parseJSON(jsonStr, "get", path, options)
		if parseErr != nil {
			p.incrementErrorCount()
			return nil, parseErr
		}

		result, err = p.recursiveProcessor.processRecursively(data, path, opGet, nil)
		if err != nil {
			p.incrementErrorCount()
			return nil, &JsonsError{
				Op:      "get",
				Path:    path,
				Message: err.Error(),
				Err:     err,
			}
		}
		return result, nil
	}

	// Check cache after validation. jsonHash was computed once above and shared
	// with the validation-cache lookup.
	cacheKey := p.createCacheKeyWithHash("get", jsonHash, path, options)
	if cached, ok := p.getCachedResult(cacheKey); ok {
		// Record cache hit operation
		if m != nil {
			m.collector.RecordCacheHit()
		}
		// Defensive-copy policy shared with the miss path below (copyResultForCaller):
		// immutable primitives pass through (~60% of Get results), CacheSharedResults
		// opts into the do-not-mutate contract, everything else is deep-copied so a
		// caller mutation cannot poison the caches.
		copied, copyErr := p.copyResultForCaller(cached, path, "get", "cache")
		if copyErr != nil {
			p.incrementErrorCount()
			return nil, copyErr
		}
		return copied, nil
	}

	// Record cache miss
	if m != nil {
		m.collector.RecordCacheMiss()
	}

	// Parse through the shared document-cache funnel (parseWithDocumentCache) — reuse the
	// pre-computed hash for the key; countParseErrors matches Get's counted funnel.
	parseCacheKey := p.createCacheKeyWithHash("parse", jsonHash, "", options)
	data, err := p.parseWithDocumentCache(jsonStr, "get", path, options, parseCacheKey, true)
	if err != nil {
		return nil, err
	}

	// Use unified recursive processor for all paths (cached instance)
	result, err = p.recursiveProcessor.processRecursively(data, path, opGet, nil)
	if err != nil {
		p.incrementErrorCount()
		return nil, &JsonsError{
			Op:      "get",
			Path:    path,
			Message: err.Error(),
			Err:     err,
		}
	}

	// Cache result if enabled. The result aliases the shared parse tree (or the cached parse
	// entry), so the caller must receive an independent copy — without this, the FIRST caller
	// would hold the very map/slice stored in the get: cache (and aliased into the parse:
	// cache), and any mutation would poison every subsequent hit. Same defensive-copy policy
	// as the hit path above (copyResultForCaller).
	//
	// ADMISSION FLOOR: a container result is a subtree of the parsed document — its true
	// footprint can far exceed estimateSize's node-budget-capped walk (a 1M-element subtree
	// of 100-byte strings estimates ~16MB while pinning ~100MB, defeating the admission
	// gate's memory ceiling ~6x). Floor container results at the source document length:
	// conservative accounting is the safe direction for a memory ceiling (over-accounting
	// evicts early; under-accounting pins unbounded), exact for whole-document Gets, and a
	// no-op for primitives whose estimate is already exact.
	floor := 0
	switch result.(type) {
	case map[string]any, []any:
		floor = len(jsonStr)
	}
	p.setCachedResult(cacheKey, result, options, floor)
	copied, copyErr := p.copyResultForCaller(result, path, "get", "cache")
	if copyErr != nil {
		p.incrementErrorCount()
		return nil, copyErr
	}
	return copied, nil
}

// copyResultForCaller returns the value a cache-consuming caller may safely hold: immutable JSON primitives pass through (isImmutablePrimitive),
// CacheSharedResults opts into sharing the cached reference (the do-not-mutate contract, see Config.CacheSharedResults),
// anything else is deep-copied so a mutation cannot poison the result/parse caches.
// Shared by Get's cache-hit and cache-miss paths, GetCompiled, and GetFromParsed (op names the caller's operation in the copy-failure error;
// msgPrefix supplies the Message's copy subject — "cache" on cache-consuming callers, "result" on GetFromParsed, whose copy protects the
// caller's parsed tree with no cache involved) — previously three hand-maintained mirrors. Counting NOTE: this helper does NOT touch the error count —
// GetCompiled shares it and the parsed-document family is count-free by contract (see GetFromParsed's governance exemption);
// Get's call sites count their own copy failures.
func (p *Processor) copyResultForCaller(value any, path, op, msgPrefix string) (any, error) {
	if isImmutablePrimitive(value) {
		return value, nil
	}
	if p.config.CacheSharedResults {
		return value, nil
	}
	copied, copyErr := deepCopySubtree(value)
	if copyErr != nil {
		// ErrDepthLimit is the machine-readable class for the deep-copy limit — every
		// layer wraps the sentinel explicitly (one condition, one errors.Is
		// classification on all layers; the detail stays in Message).
		return nil, &JsonsError{
			Op:      op,
			Path:    path,
			Message: fmt.Sprintf("%s copy failed: %v", msgPrefix, copyErr),
			Err:     ErrDepthLimit,
		}
	}
	return copied, nil
}

// GetWithContext retrieves a value from JSON with boundary-level context checks.
// Context is checked before and after the operation, NOT during parsing/navigation. For large JSON documents,
// the operation may not respond to cancellation mid-parse.
// This is the context-aware version of Get() that supports timeout deadlines.
//
// Example:
//
//	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
//	defer cancel()
//	value, err := processor.GetWithContext(ctx, jsonStr, "user.name")
func (p *Processor) GetWithContext(ctx context.Context, jsonStr, path string, cfg ...Config) (any, error) {
	if err := p.checkClosed(); err != nil {
		return nil, err
	}

	// A nil ctx panics at every ctx.Done() evaluation below; normalize once at entry so
	// GetWithContext(nil, …) degrades to untracked behavior (mirrors forEachParallel).
	if ctx == nil {
		ctx = context.Background()
	}

	// Check for context cancellation before starting. Not counted as an operation error —
	// a cancelled context is a lifecycle rejection (the same policy as Set's pre-op rejections),
	// and the post-op branch below never counts its identical cancellation either.
	select {
	case <-ctx.Done():
		p.logErrorExcluded(ctx, "get_with_context", path, ctx.Err())
		return nil, ctx.Err()
	default:
	}

	// Delegate to Get and check context after operation
	result, err := p.Get(jsonStr, path, cfg...)
	if err != nil {
		return nil, err
	}

	// Check context after operation
	select {
	case <-ctx.Done():
		p.logErrorExcluded(ctx, "get_with_context", path, ctx.Err())
		return nil, ctx.Err()
	default:
		return result, nil
	}
}

// PreParse parses a JSON string and returns a ParsedJSON reusable for multiple Get operations —
// a performance optimization for scenarios where the same JSON is queried multiple times.
//
// SHARED DATA: the tree behind Data() is the parse-cache entry itself (zero-copy);
// it may be read concurrently by other PreParse/GetFromParsed callers on the same processor;
// it MUST NOT be mutated — mutation poisons the cache for every reader.
// GetFromParsed remains safe for value extraction by default: results are copied unless Config.CacheSharedResults is set;
// for mutating workflows use Get (which deep-copies results), or copy what Data() returns before changing it.
//
// Call Release() on the returned ParsedJSON when finished,
// so the parsed tree can be garbage-collected even while the ParsedJSON itself stays referenced;
// ParsedJSON holds data only — no processor reference.
//
// Example:
//
//	parsed, err := processor.PreParse(jsonStr)
//	if err != nil { return err }
//	defer parsed.Release()
//	value1, _ := processor.GetFromParsed(parsed, "path1")
//	value2, _ := processor.GetFromParsed(parsed, "path2")
func (p *Processor) PreParse(jsonStr string, cfg ...Config) (parsed *ParsedJSON, err error) {
	// SAFETY: see Get — internal panics surface as an error, not a crash.
	defer func() {
		if r := recover(); r != nil {
			parsed = nil
			err = recoverInternalPanic("PreParse", r)
		}
	}()

	// Governance — PreParse reads/writes the parse cache and validator. parseJSON (its heavy
	// path) is ungoverned, so no nesting.
	if err := p.beginGovernedOp(); err != nil {
		return nil, err
	}
	defer p.endGovernedOp()

	options, err := p.prepareOptions(cfg...)
	if err != nil {
		return nil, err
	}
	defer releaseConfig(options)

	// Validate input and build the parse-cache key in one step (one FNV
	// scan of the document instead of two — validation self-hash + key build).
	parseCacheKey, err := p.validateAndCacheKey("parse", jsonStr, options)
	if err != nil {
		return nil, err
	}
	// Shared document-cache funnel (parseWithDocumentCache); PreParse does not count parse
	// errors (countParseErrors=false), matching every entry in this family but Get.
	data, err := p.parseWithDocumentCache(jsonStr, "pre_parse", "", options, parseCacheKey, false)
	if err != nil {
		return nil, err
	}

	// The tree is returned AS-IS (zero-copy) — this is what makes PreParse a performance
	// optimization. It is shared with the parse cache and concurrent GetFromParsed readers; see
	// the Data() contract. Copying here was measured at ~47x the hit-path cost on a 100KB
	// document (BenchmarkPreParse_Large 1.3ms vs 28µs), an unacceptable regression
	// for the API's stated purpose.
	return &ParsedJSON{
		data: data,
	}, nil
}

// GetFromParsed retrieves a value from a pre-parsed JSON document at the specified path.
// The document is parsed once (by PreParse) and held in ParsedJSON; every call navigates that already-parsed tree directly,
// skipping JSON parsing, so repeated queries on the same ParsedJSON cost only path traversal.
//
// The optional cfg is validation-only here (an invalid Config errors as usual): navigation reads no encoding/security options,
// and the defensive-copy decision follows the processor's baked CacheSharedResults —
// matching Get's use of the baked value for cache trees.
//
// GOVERNANCE EXEMPTION: this path skips the shared op tail (rate limit, operation count, metrics samples, hooks) that Get applies —
// it registers only the Close-drain slot. Loops that must respect MaxOperationsPerSecond or fire hooks should use Get;
// this family trades governance for parse-free traversal.
//
// Errors:
// - ErrPathNotFound / ErrTypeMismatch: navigation fails in the parsed tree (the engine's standard verdicts)
// - JsonsError: parsed is nil
func (p *Processor) GetFromParsed(parsed *ParsedJSON, path string, cfg ...Config) (result any, err error) {
	// SAFETY: see Get — internal panics surface as an error, not a crash.
	defer func() {
		if r := recover(); r != nil {
			result = nil
			err = recoverInternalPanic("GetFromParsed", r)
		}
	}()

	if parsed == nil {
		return nil, &JsonsError{
			Op:      "get_from_parsed",
			Message: "parsed JSON is nil",
			Err:     errOperationFailed,
		}
	}

	// Governance — navigation-only, but registered so Close()
	// drains it like every other op (recursiveProcessor and the validator it
	// reads are processor state). processRecursively is ungoverned: no nesting.
	if err := p.beginGovernedOp(); err != nil {
		return nil, err
	}
	defer p.endGovernedOp()

	options, err := p.prepareOptions(cfg...)
	if err != nil {
		return nil, err
	}
	defer releaseConfig(options)

	// Per-call CustomPathParser delegation: the path funnels validate with the per-call parser
	// (hasCustomPathParser), but recursive navigation reads the PROCESSOR-level parser only
	// (getCachedPathSegments). Without delegation a per-call parser would be validated leniently
	// and then silently ignored — custom-syntax paths would surface as spurious ErrPathNotFound
	// here, and as silent wrong-tree writes in SetFromParsed (CreatePaths plants a literal "$"
	// key for "$.orders[0]"). Delegating to a one-shot processor with the parser baked honors
	// Config's "ALL path-based operations" contract, mirroring Get/Set's tail.delegate pattern.
	if dp, derr := p.delegateForPerCallParser(options); derr != nil {
		return nil, derr
	} else if dp != nil {
		defer func() { _ = dp.Close() }() // best-effort cleanup of the temporary per-call-parser processor
		return dp.GetFromParsed(parsed, path)
	}

	if err := p.validatePathForOptions(path, options); err != nil {
		return nil, err
	}

	// Use unified recursive processor for path navigation
	result, err = p.recursiveProcessor.processRecursively(parsed.data, path, opGet, nil)
	if err != nil {
		return nil, &JsonsError{
			Op:      "get_from_parsed",
			Path:    path,
			Message: err.Error(),
			Err:     err,
		}
	}

	// Protect cached parsed data from caller mutation — the copyResultForCaller policy
	// shared with Get's cache-hit/cache-miss tails and GetCompiled (immutable primitives
	// pass through, CacheSharedResults opts into the do-not-mutate contract, everything
	// else is deep-copied). msgPrefix stays "result": nothing is cached in this method
	// (see the NOTE below), the copy protects the caller's parsed tree.
	// A copy failure fails closed — surfacing it as (nil, nil) would make a real subtree
	// indistinguishable from a JSON null / missing path; Err wraps ErrDepthLimit per the
	// family contract — one errors.Is classification on every layer. No
	// incrementErrorCount here: every other error path in this governance-exempt method
	// is count-free (see the GOVERNANCE EXEMPTION note on GetFromParsed), so counting
	// only this class would skew ErrorRate.
	copied, copyErr := p.copyResultForCaller(result, path, "get_from_parsed", "result")
	if copyErr != nil {
		return nil, copyErr
	}
	result = copied

	// NOTE: no cache write here. Processor.Get looks up CacheKey{Op: "get", ...} keys built
	// from the document hash, but ParsedJSON carries no content hash, so any key built
	// here could never be read back — it would only pollute the cache and evict live entries.

	return result, nil
}

// SetFromParsed modifies a pre-parsed JSON document at the specified path.
// Returns a new ParsedJSON with the modified data (original is not modified).
// ALIASING CONTRACT: the planted value is stored BY REFERENCE (Set's single-slot
// convention; the engine's first fan-out slot keeps it live). A later mutation of the
// caller's own map/slice rewrites the returned document — copy before planting, or use
// SetMultiple, whose contract deep-copies every update value.
//
// SEMANTIC NOTE: writing THROUGH a JSON null (an existing key whose value is null) succeeds WITHOUT CreatePaths on this route —
// the recursive engine materializes the container at the parent while reads still see null.
// Set's dot-notation route rejects the same shape with a type error EVEN WITH CreatePaths
// (the pre-existing null-navigation contract: navigateToProperty returns early on an
// existing key, and a nil value cannot become a container). To write through the null on
// Set's route, Delete the null key first or replace the key's whole value with a container.
//
// SetFromParsed skips JSON parsing and works directly on parsed data.
//
// SKIPVALIDATION EXCEPTION: the critical-pattern gates (path scan + planted-tree scan) run UNCONDITIONALLY —
// unlike Set's result guard, they do not honor SkipValidation.
// Planting Go values straight into a navigable tree has no encode/re-scan step to catch a planted prototype-pollution pattern later,
// so the gate stays on.
func (p *Processor) SetFromParsed(parsed *ParsedJSON, path string, value any, cfg ...Config) (out *ParsedJSON, err error) {
	// SAFETY: see Get — internal panics surface as an error, not a crash.
	defer func() {
		if r := recover(); r != nil {
			out = nil
			err = recoverInternalPanic("SetFromParsed", r)
		}
	}()

	if parsed == nil {
		return nil, &JsonsError{
			Op:      "set_from_parsed",
			Message: "parsed JSON is nil",
			Err:     errOperationFailed,
		}
	}

	// Governance — see GetFromParsed (mutation variant).
	if err := p.beginGovernedOp(); err != nil {
		return nil, err
	}
	defer p.endGovernedOp()

	options, err := p.prepareOptions(cfg...)
	if err != nil {
		return nil, err
	}
	defer releaseConfig(options)

	// Per-call CustomPathParser delegation — see GetFromParsed: without it the per-call parser
	// is validated leniently and then ignored by the baked-parser navigation, so a valid
	// custom-syntax path silently mutates the WRONG tree (CreatePaths plants the raw path
	// segments as literal keys).
	if dp, derr := p.delegateForPerCallParser(options); derr != nil {
		return nil, derr
	} else if dp != nil {
		defer func() { _ = dp.Close() }() // best-effort cleanup of the temporary per-call-parser processor
		return dp.SetFromParsed(parsed, path, value)
	}

	if err := p.validatePathForOptions(path, options); err != nil {
		return nil, err
	}

	// SECURITY: the planted value is scanned here and every later
	// GetFromParsed/SetFromParsed/DeleteFromParsed navigates it with the recursive engine,
	// whose segment-driven bounds cannot cap same-segment distribution through a reference
	// cycle — a planted cycle (e.g. map[string]any containing itself, or a pure-pointer
	// `type L *L` chain) would otherwise crash the process with a fatal, unrecoverable stack
	// overflow on a later read. validateDepth rejects cycles and over-cap data with
	// ErrDepthLimit up front, matching Set/SetMultiple's planted-value contract: the cap is
	// the same scan-cap-derived encode depth Set's re-encode enforces via
	// effectiveMutationEncodeDepthFor (a tightened MaxNestingDepthSecurity — baked or
	// per-call — bounds BOTH paths), not a fixed package constant that let SetFromParsed
	// accept values Set would reject. Such values cannot be encoded to JSON either, so
	// nothing representable is lost. The walk is O(value size) on an already-cold API.
	if err := p.validateDepth(value, p.effectiveMutationEncodeDepthFor(len(cfg) > 0, options), 0); err != nil {
		return nil, &JsonsError{Op: "set_from_parsed", Path: path, Message: "planted value rejected (depth limit or reference cycle)", Err: err}
	}
	// Defense-in-depth matching Set's result gate: the FromParsed family has no encode step,
	// so the read funnel's enforced patterns must be rejected at the tree level or a planted
	// `__proto__` key (critical tier) or `onerror` key/value (context-checked enforced tier)
	// could escape via Data() into a document the library refuses to read back. The PATH is
	// scanned too: path segments become map keys in the planted tree
	// (user.__proto__.isAdmin), which the value-side walk below cannot see. Both scans run
	// the read funnel's own two-phase verdict (guardMutationResultCritical parity) under the
	// caller's active validator.
	gsv := p.securityValidatorFor(options)
	for _, cp := range criticalPatterns {
		if internal.IndexIgnoreCase(path, cp.pattern) >= 0 {
			return nil, newOperationPathError("set_from_parsed", RedactedPath(path),
				fmt.Sprintf("path contains dangerous pattern: %s", cp.name), ErrSecurityViolation)
		}
	}
	if _, err := gsv.scanWindowForPatterns(path, liveGlobalPatterns()); err != nil {
		return nil, newOperationPathError("set_from_parsed", RedactedPath(path),
			fmt.Sprintf("path contains dangerous pattern: %s", securityPatternDetail(err)), ErrSecurityViolation)
	}
	if err := gsv.guardParsedTreeCritical(value, 0, nil); err != nil {
		return nil, err
	}

	// CONTRACT (verbatim plant, deliberate — do not "fix" to a copy): the caller's value is
	// planted BY REFERENCE, matching Set's single-slot convention and the engine's fan-out
	// slot contract (the first fan-out slot stores the caller's value live — pinned by
	// TestAudit002_TerminalWildcardSetSlotDeterminism). Aliasing consequence: a later
	// mutation of the caller's own map/slice rewrites the returned document. Callers that
	// need isolation must copy before planting (or use SetMultiple, whose documented
	// contract deep-copies every value). The validateDepth cycle gate above still cleared
	// the planted shape at plant time.

	// Root paths mirror Processor.Set's handling. The engine's opSet-on-empty-path returns
	// the REPLACEMENT VALUE, which this method discards (it returns the modified document) —
	// so ""/"." would be silent no-ops, and "/" (JSON Pointer root parses as an empty-key
	// property segment) would write a "" key into the document. Replace the document outright
	// instead. The root branch never reads dataCopy, so root replacement does not copy a
	// multi-MB tree just to drop it for GC.
	if path == "" || path == "." || path == "/" {
		return &ParsedJSON{data: value}, nil
	}

	// Deep copy the data before modification
	dataCopy, err := deepCopy(parsed.data)
	if err != nil {
		// Message carries the actual cause; a Message-less JsonsError would fall through
		// SafeError to the raw operator text (path + internal chain leak). Err wraps
		// ErrDepthLimit per the copyResultForCaller family contract (the Get twins pin it).
		return nil, &JsonsError{
			Op:      "set_from_parsed",
			Path:    path,
			Message: fmt.Sprintf("deep copy failed: %v", err),
			Err:     ErrDepthLimit,
		}
	}

	// opSet mutates dataCopy in place (the same contract Set relies on); the value returned
	// by processRecursivelyWithOptions is the assigned value, not the modified document.
	// Returning `result` here was a bug: it made the new ParsedJSON hold only the set value,
	// so a follow-up GetFromParsed could not read any other path. The modified root
	// lives in dataCopy.
	//
	// No-cfg resolves CreatePaths from the baked config (mirrors Set).
	createPaths := resolveBoolOption(len(cfg) > 0, options.CreatePaths, p.config.CreatePaths)

	_, err = p.recursiveProcessor.processRecursivelyWithOptions(dataCopy, path, opSet, value, createPaths)
	if err != nil {
		return nil, &JsonsError{
			Op:      "set_from_parsed",
			Path:    path,
			Message: err.Error(),
			Err:     err,
		}
	}

	return &ParsedJSON{
		data: dataCopy,
	}, nil
}

// GetString retrieves a string value from JSON at the specified path. Returns defaultValue if provided,
// otherwise "" when: path not found, value is null, type conversion fails, or the operation errors (invalid JSON etc. — errors intentionally collapse into the default).
func (p *Processor) GetString(jsonStr, path string, defaultValue ...string) string {
	return getTypedWithDefault(p, jsonStr, path, defaultValue...)
}

// GetInt retrieves an int value from JSON at the specified path. Returns defaultValue if provided,
// otherwise 0 when: path not found, value is null, type conversion fails, or the operation errors (invalid JSON etc. — errors intentionally collapse into the default).
func (p *Processor) GetInt(jsonStr, path string, defaultValue ...int) int {
	return getTypedWithDefault(p, jsonStr, path, defaultValue...)
}

// GetFloat retrieves a float64 value from JSON at the specified path. Returns defaultValue if provided,
// otherwise 0.0 when: path not found, value is null, type conversion fails, or the operation errors (invalid JSON etc. — errors intentionally collapse into the default).
func (p *Processor) GetFloat(jsonStr, path string, defaultValue ...float64) float64 {
	return getTypedWithDefault(p, jsonStr, path, defaultValue...)
}

// GetBool retrieves a bool value from JSON at the specified path. Returns defaultValue if provided,
// otherwise false when: path not found, value is null, type conversion fails, or the operation errors (invalid JSON etc. — errors intentionally collapse into the default).
func (p *Processor) GetBool(jsonStr, path string, defaultValue ...bool) bool {
	return getTypedWithDefault(p, jsonStr, path, defaultValue...)
}

// GetArray retrieves an array value from JSON at the specified path. Returns defaultValue if provided,
// otherwise nil when: path not found, value is null, type conversion fails, or the operation errors (invalid JSON etc. — errors intentionally collapse into the default).
func (p *Processor) GetArray(jsonStr, path string, defaultValue ...[]any) []any {
	return getTypedWithDefault(p, jsonStr, path, defaultValue...)
}

// GetObject retrieves an object value from JSON at the specified path. Returns defaultValue if provided,
// otherwise nil when: path not found, value is null, type conversion fails, or the operation errors (invalid JSON etc. — errors intentionally collapse into the default).
func (p *Processor) GetObject(jsonStr, path string, defaultValue ...map[string]any) map[string]any {
	return getTypedWithDefault(p, jsonStr, path, defaultValue...)
}

// GetTypedWithProcessor retrieves a typed value from JSON at the specified path, using the given processor —
// the Processor-layer form of json.GetTyped. Go methods cannot declare type parameters,
// so the receiver is an explicit first parameter. Returns defaultValue if provided,
// otherwise the zero value of T when: path not found, value is null, type conversion fails, or the operation errors (invalid JSON etc. — errors intentionally collapse into the default). A nil processor returns the default.
func GetTypedWithProcessor[T any](processor *Processor, jsonStr, path string, defaultValue ...T) (result T) {
	if processor == nil {
		var def T
		if len(defaultValue) > 0 {
			def = defaultValue[0]
		}
		return def
	}
	// SAFETY: the conversion tail of getTypedWithDefault runs in THIS frame (Get's recover
	// covers only its parse subtree), so a reflect.Set mismatch for a caller-named element
	// type must degrade to the default like the package-level withTypedGetter, not crash.
	defer func() {
		if r := recover(); r != nil {
			var zero T
			result = zero
			if len(defaultValue) > 0 {
				result = defaultValue[0]
			}
			if err := recoverInternalPanic("GetTypedWithProcessor", r); err != nil {
				// Route the degradation through the library's slog channel (SetLogger-
				// redirectable) instead of a bare stderr write a GUI/service process may
				// never surface (an earlier audit round; the shared wording lives in
				// logTypedGetterDegradation — the package-level withTypedGetter twin logs
				// through the same helper).
				logTypedGetterDegradation(err)
			}
		}
	}()
	return getTypedWithDefault(processor, jsonStr, path, defaultValue...)
}

// GetMultiple retrieves multiple values from JSON using multiple path expressions.
//
// PARTIAL-FAILURE CONTRACT: on failure the returned map is still usable — failed paths hold a nil entry,
// succeeded paths hold their value, and err is non-nil (the first failure).
// A caller that treats err != nil as "discard everything" loses the partial results; one that ignores err must nil-check each entry.
//
// ALIASING: the returned values alias the internally parsed tree (zero-copy) —
// mutating a container result in place can change another entry sharing the same subtree (e.g. paths "a" and "a.b"),
// unlike Get's deep-copied result. Treat entries as read-only.
func (p *Processor) GetMultiple(jsonStr string, paths []string, cfg ...Config) (results map[string]any, err error) {
	// SAFETY: see Get — internal panics surface as an error, not a crash.
	defer func() {
		if r := recover(); r != nil {
			results = nil
			err = recoverInternalPanic("GetMultiple", r)
		}
	}()

	// Concurrency governance — register the batch read as an in-flight op so Close() drains it
	// like every other read and MaxConcurrency applies. parseJSON, validateInputForOptions,
	// and the recursive engine are ungoverned callees, so this acquire never nests.
	if err := p.beginGovernedOp(); err != nil {
		return nil, err
	}
	defer p.endGovernedOp()

	options, err := p.prepareOptions(cfg...)
	if err != nil {
		p.incrementErrorCount() // mirrors Get's prepareOptions-failure accounting
		return nil, err
	}
	defer releaseConfig(options)

	// Batch size bound, matching SetMultiple/ProcessBatch: an unbounded path list is the
	// same memory-exhaustion vector (each path pays a validation scan plus a full Get).
	maxBatchSize := p.effectiveMaxBatchSize(options, len(cfg) > 0)
	if len(paths) > maxBatchSize {
		p.incrementErrorCount()
		return nil, newBatchSizeLimitError("get_multiple", len(paths), maxBatchSize)
	}

	// Validate input BEFORE the shared tail — Set/Delete's funnel order (see Get): invalid
	// input is counted as an error but no longer fires hooks, counts an operation, or records
	// a metrics sample. SkipValidation is honored like Get/Set/Parse (essential size/depth
	// checks only) via validateOperationInputHashed (path "" is root access — one
	// implementation of the SkipValidation branch serves every operation).
	if err := p.validateOperationInputHashed(jsonStr, "", options, 0, false); err != nil {
		p.incrementErrorCount()
		return nil, err
	}

	// Shared tail: per-call-parser delegation check → rate limit → operation count →
	// metrics → hooks (see beginSharedOpTail). The paths here go through p.validatePath /
	// the recursive engine, which read only the processor-level parser, so the delegation is
	// what honors a cfg-carried parser — mirroring Get/Set/SetMultiple/Delete.
	// NOTE: the label is formatted eagerly (one allocation per call) — accepted for
	// signature simplicity on this batch entry, where per-path work dominates.
	label := fmt.Sprintf("(%d paths)", len(paths))
	tail, err := p.beginSharedOpTail(opNameGetMultiple, jsonStr, label, nil, options)
	if err != nil {
		return nil, err
	}
	if tail.delegate != nil {
		defer func() { _ = tail.delegate.Close() }() // best-effort cleanup of the temporary per-call parser
		return tail.delegate.GetMultiple(jsonStr, paths)
	}
	// Shared epilogue (opEpilogue) — see Get: hooks unwind first (coerce like executeAfterString:
	// a non-map After result is a no-op on the result, original kept; the error still propagates),
	// then metrics record the final error flag. Conditional registration — see Get.
	var applyAfter func()
	if len(tail.hooks) > 0 {
		applyAfter = func() {
			r, e := tail.hooks.executeAfter(tail.hookCtx, results, err)
			if m, ok := r.(map[string]any); ok {
				results = m
			}
			err = e
		}
	}
	if tail.metrics != nil || applyAfter != nil {
		defer p.opEpilogue(tail, opNameGetMultiple, label, func() bool { return err != nil }, applyAfter)()
	}

	if len(paths) == 0 {
		return make(map[string]any), nil
	}

	// Parse JSON once for all operations. parseJSON (not p.Parse): the input
	// was validated above; p.Parse would re-validate through a transient
	// securityValidator per call. CACHE NOTE: unlike Get, GetMultiple deliberately
	// bypasses the parse/result cache in BOTH directions — it never serves a cached
	// parse and never seeds one (results alias this local tree, so a cache hit would
	// need defensive copies of every returned value). Repeated GetMultiple calls on
	// the same document always re-parse.
	data, err := p.parseJSON(jsonStr, "get_multiple", "", options)
	if err != nil {
		p.incrementErrorCount()
		return nil, err
	}

	// Sequential processing
	results = make(map[string]any, len(paths))
	var firstError error
	for _, path := range paths {
		// Resolve SkipValidation like SetMultiple's path loop (validatePathForOptions).
		if pathErr := p.validatePathForOptions(path, options); pathErr != nil {
			// PARTIAL-FAILURE CONTRACT: a path that fails validation is a failed path —
			// record a nil entry, keep the first error, keep the succeeded paths (same
			// accounting as a navigation failure below: one incrementErrorCount at the
			// epilogue, not per failing path) instead of discarding the partial map.
			results[path] = nil
			if firstError == nil {
				firstError = &JsonsError{
					Op:      "get_multiple",
					Path:    path,
					Message: pathErr.Error(),
					Err:     pathErr,
				}
			}
			continue
		}

		// Use cached recursive processor
		result, err := p.recursiveProcessor.processRecursively(data, path, opGet, nil)

		if err != nil {
			results[path] = nil
			if firstError == nil {
				firstError = &JsonsError{
					Op:      "get_multiple",
					Path:    path,
					Message: err.Error(),
					Err:     err,
				}
			}
		} else {
			results[path] = result
		}
	}

	if firstError != nil {
		p.incrementErrorCount()
	}
	return results, firstError
}
