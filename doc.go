// Package json provides a thread-safe JSON processing library, with encoding/json-compatible signatures and JSON path operations.
// Unlike encoding/json, input validation (size/depth/UTF-8/content patterns) is on by default —
// see Default Security Validation below.
//
// # Basic Usage
//
// Simple operations (encoding/json-compatible signatures):
//
//	data, err := json.Marshal(value)
//	err = json.Unmarshal(data, &target)
//
// Path operations:
//
//	value, err := json.Get(`{"user":{"name":"John"}}`, "user.name")
//	result, err := json.Set(`{"user":{}}`, "user.age", 30)
//
// Type-safe operations:
//
//	name := json.GetString(jsonStr, "user.name", "")
//	age := json.GetInt(jsonStr, "user.age", 0)
//
// Processor for complex operations:
//
//	processor, err := json.New() // Use default config
//	if err != nil {
//	 // handle error
//	}
//	defer processor.Close()
//	out, err := processor.Get(jsonStr, "complex.path[0].field")
//
// # Configuration
//
// Use DefaultConfig and optional trailing Config arguments for custom configuration:
//
//	cfg := json.DefaultConfig()
//	cfg.EnableCache = true
//	processor, err := json.New(cfg)
//	if err != nil {
//	 // handle error
//	}
//	defer processor.Close()
//
// Partially filled Configs are safe for the acceptance-limit fields: 0 (unset) resolves to the default for MaxJSONSize,
// MaxObjectKeys, MaxArrayElements, MaxBatchSize and MaxNestingDepthSecurity; buffer knobs clamp unset values to safe minimums.
//
// # Package-level API and Processor Mirror
//
// Every operation exists in two equivalent forms: a package-level function and a Processor method.
// The package-level form is a thin mirror of the Processor form — json.Foo(args, cfg) behaves like p.Foo(args, cfg),
// on a processor with the matching configuration:
//
//	// Package-level (routes through a shared default processor; the JSONL
//	// family and CompareJSON additionally select a config-cached processor)
//	v, err := json.Get(data, "user.name", json.SecurityConfig())
//
//	// Processor-level (explicit processor you own)
//	p, err := json.New(json.SecurityConfig())
//	defer p.Close()
//	v, err = p.Get(data, "user.name")
//
// Both accept an optional trailing Config (cfg ...Config),
// so the encoding/json drop-in signatures (Marshal, Unmarshal, MarshalIndent, Valid)
// stay byte-compatible while still allowing configuration. When cfg is supplied,
// its security limits (MaxJSONSize, MaxNestingDepthSecurity, FullSecurityScan)
// and encoding options take effect on that call; when omitted,
// the processor's own configuration applies. The JSONL/stream family (StreamJSONL, MapJSONL,
// ReduceJSONL, StreamJSONLFile/StreamJSONLFileSegmented, ...)
// follows the same convention on both layers:
// the package-level form selects a config-cached processor,
// the Processor methods take the per-call Config directly.
//
// Processor-level configuration fields (MaxConcurrency, MaxOperationsPerSecond, EnableCache,
// MaxCacheSize, CacheTTL, ParallelThreshold, ...)
// take effect from a trailing per-call cfg only where that cfg selects its own processor —
// today the JSONL/stream family and CompareJSON.
// The document-family package functions (Get, Set, Delete, Parse, ...)
// route per-call cfgs through the shared default processor:
// fields that shape THAT call (security limits, encoding options, behavior flags) apply,
// while processor-level fields are ignored. Use New(cfg)
// when a processor-level field must govern document operations.
//
// Canonical names: Encode is the canonical string-returning encoder, NewSchema the schema constructor,
// and the StreamJSONL family the JSONL streaming layer —
// the retired EncodeWithConfig / NewSchemaWithConfig / NDJSONProcessor aliases have been removed.
// ForeachWithError / ForeachNestedWithError are the error-returning counterparts of the void Foreach / ForeachNested (which drop errors);
// both forms are supported.
//
// Five intentional exceptions to the trailing-cfg convention:
//
//   - Typed getters (GetTyped, GetString, GetInt, ...) take a variadic default value
//     instead of cfg (Go allows only one variadic parameter).
//     Use SafeGet or New(cfg).GetXxx for Config-controlled typed reads.
//   - Convenience variants (SetCreate, SetMultipleCreate, DeleteClean) are shorthand that
//     force a flag (CreatePaths, or CleanupNulls+CompactArrays).
//   - Valid returns a single bool (encoding/json drop-in); ValidWithConfig returns
//     (bool, error) for callers that need the failure reason. Both take cfg.
//   - CompareJSON's package-level no-cfg path skips security validation and compares via the
//     standard-library encoder (a documented fast path); the Processor method always validates.
//     Pass a cfg — or call the method — to validate untrusted input.
//   - HTMLEscape accepts cfg for signature symmetry but ignores it entirely:
//     character-level escaping needs no re-encoding, so no security gate runs
//     (disclosed at its own godoc).
//
// # Byte-Level Compatibility Notes
//
// Marshal targets byte compatibility with encoding/json for JSON-native Go data, with three documented divergences:
//
//   - Number literal form: the default (fast)
//     path writes a library Number / json.Number literal VERBATIM (Number("1e3") stays "1e3",
//     matching stdlib). A non-default encoding option (SortKeys, FloatPrecision >= 0,
//     IncludeNulls=false, the escaping options, ...)
//     routes the same value through the custom encoder, which normalizes it ("1e3" becomes "1000").
//     This mirrors stdlib's own fast-vs-custom split for json.Number —
//     but the flip follows unrelated options,
//     so pin the form you depend on (see Number.MarshalJSON).
//   - json.RawMessage internal whitespace: the fast path appends RawMessage bytes verbatim
//     (`{"a": 1}` keeps its space); the custom encoder path compacts like stdlib (`{"a":1}`).
//     Byte-compat claims hold for whitespace-free RawMessages;
//     decoding the output always yields equal values.
//   - Custom-path struct approximations: embedded-name conflicts resolve first-wins
//     (stdlib: shallowest depth wins) and unexported embedded structs are dropped
//     (stdlib promotes their exported fields). Both matter only for exotic embed shapes.
//
// # Default Security Validation
//
// Unlike encoding/json, the default configuration validates input: documents beyond MaxJSONSize,
// deeper than the nesting cap, with invalid UTF-8,
// or carrying built-in dangerous content patterns (<script, javascript:, onerror, eval(,
// ...) anywhere in their text are rejected — Valid returns false for them. This is deliberate hardening for untrusted input,
// at the cost of rejecting some payloads encoding/json accepts (e.g. JSON that legitimately embeds HTML fragments or code samples). Use Config.SkipValidation for stdlib-exact behavior,
// or Config.DisableDefaultPatterns to keep the size/depth/UTF-8 limits,
// while dropping the content patterns (prototype-pollution patterns remain). The mutation family re-gates Set / SetMultiple / Delete / ForeachReturn RESULTS (and values planted via SetFromParsed) with the read funnel's FULL enforced-pattern verdict — the same gate the read path applies. Input validation already rejects any input carrying these patterns,
// so the write path (path, value,
// or root replace) is the only way a mutation result could carry one;
// the result gate keeps write-then-read consistent — a mutation can no longer emit a document the library's own read gate refuses. Values the read filter would reject (e.g. event-handler content) are rejected at write time with ErrSecurityViolation;
// SkipValidation opts out of this gate along with the input scan,
// while DisableDefaultPatterns keeps critical patterns enforced, matching the input funnel.
//
// The Compare/Merge family is a deliberate exception to the blanket statement above:
// MergeJSON/MergeMany validate their inputs with the essential DoS-floor checks only (size/depth/containers —
// no dangerous-pattern scan, no critical-pattern result gate),
// so merged text can carry content the library's own read gate refuses.
// Treat merge results like untrusted input on the read side, or validate them explicitly.
// See docs/COMPATIBILITY.md for the full difference list.
package json
