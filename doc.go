// Package json provides a thread-safe JSON processing library with encoding/json-compatible
// signatures and JSON path operations. Unlike encoding/json, input validation
// (size/depth/UTF-8/content patterns) is on by default — see Default Security Validation below.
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
//	    // handle error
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
//	    // handle error
//	}
//	defer processor.Close()
//
// Partially filled Configs are safe for the acceptance-limit fields: 0
// (unset) resolves to the default for MaxJSONSize, MaxObjectKeys,
// MaxArrayElements, MaxBatchSize and MaxNestingDepthSecurity;
// buffer knobs clamp unset values to safe minimums.
//
// # Package-level API and Processor Mirror
//
// Every operation exists in two equivalent forms: a package-level function and a Processor
// method. The package-level form is a thin mirror of the Processor form — json.Foo(args, cfg)
// behaves like p.Foo(args, cfg) on a processor with the matching configuration:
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
// Both accept an optional trailing Config (cfg ...Config) so the encoding/json drop-in signatures
// (Marshal, Unmarshal, MarshalIndent, Valid) stay byte-compatible while still allowing
// configuration. When cfg is supplied, its security limits (MaxJSONSize, MaxNestingDepthSecurity,
// FullSecurityScan) and encoding options take effect on that call; when omitted, the processor's
// own configuration applies. The JSONL/stream family (StreamJSONL, MapJSONL, ReduceJSONL,
// StreamJSONLFile/StreamJSONLFileSegmented, ...) follows the same convention on both layers:
// the package-level form selects a config-cached processor, the Processor methods take
// the per-call Config directly.
//
// Canonical names: Encode is the canonical string-returning encoder —
// EncodeWithConfig is a deprecated alias retained for compatibility. Likewise
// NewSchema replaces NewSchemaWithConfig, the error-returning ForeachWithError
// / ForeachNestedWithError replace the void Foreach / ForeachNested (which drop
// errors), and the StreamJSONL family replaces NDJSONProcessor. Deprecated
// symbols are kept for the lifetime of v1.
//
// Four intentional exceptions to the trailing-cfg convention:
//
//   - Typed getters (GetTyped, GetString, GetInt, ...) take a variadic default value instead
//     of cfg (Go allows only one variadic parameter). Use SafeGet or New(cfg).GetXxx
//     for Config-controlled typed reads.
//   - Convenience variants (SetCreate, SetMultipleCreate, DeleteClean) are shorthand that force
//     a flag (CreatePaths, or CleanupNulls+CompactArrays).
//   - Valid returns a single bool (encoding/json drop-in); ValidWithConfig returns (bool, error)
//     for callers that need the failure reason. Both take cfg.
//   - CompareJSON's package-level no-cfg path skips security validation and compares
//     via the standard-library encoder (a documented fast path); the Processor method always
//     validates. Pass a cfg — or call the method — to validate untrusted input.
//
// # Default Security Validation
//
// Unlike encoding/json, the default configuration validates input: documents beyond MaxJSONSize,
// deeper than the nesting cap, with invalid UTF-8, or carrying built-in dangerous content
// patterns (<script, javascript:, onerror, eval(, ...) anywhere in their text are rejected —
// Valid returns false for them. This is deliberate hardening for untrusted input, at the cost
// of rejecting some payloads encoding/json accepts (e.g. JSON that legitimately embeds HTML
// fragments or code samples). Use Config.SkipValidation for stdlib-exact behavior,
// or Config.DisableDefaultPatterns to keep the size/depth/UTF-8 limits while dropping the content
// patterns (prototype-pollution patterns remain). See docs/COMPATIBILITY.md
// for the full difference list.
package json
