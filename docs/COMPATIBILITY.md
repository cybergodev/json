# encoding/json Compatibility Guide

This document outlines the complete compatibility between `github.com/cybergodev/json` and Go's standard `encoding/json` package.

## Drop-in Replacement

Our library is designed as a **drop-in replacement** for `encoding/json`. Simply change your import statement:

```go
// Before
import "encoding/json"

// After
import "github.com/cybergodev/json"
```

**Most code requires no changes.** A few deliberate security-hardening differences apply when processing untrusted input — see [Security-Hardening Differences](#security-hardening-differences) below.

### Security-Hardening Differences

The no-config calls to `Unmarshal` and `Valid` (and the output cap in `Marshal` / `MarshalIndent`) intentionally differ from `encoding/json` when the input is untrusted:

- Input larger than `Config.MaxJSONSize` (default 100MB) → `ErrSizeLimit` (`Marshal` output is capped the same way).
- Dangerous-pattern substrings anywhere in the input text — string values and object keys alike (e.g. `"__proto__"`, `"<script"`) → security violation; `encoding/json` accepts them as plain data.
- Invalid UTF-8 in string values → rejected; `encoding/json` replaces it with U+FFFD.
- Encoding a Go value nested deeper than `Config.MaxDepth` (default 100; configurable up to 1000) → `ErrDepthLimit` on `Marshal` / `MarshalIndent` / `Encoder.Encode` / `ToJSONL`; `encoding/json` encodes arbitrarily deep values.

The same gates apply to the no-config `Compact` / `Indent` / `Prettify` / `CompactString` forms: syntactically valid input that trips a gate (oversize, dangerous pattern, invalid UTF-8) returns the corresponding error where `encoding/json` succeeds. Their byte output is identical to the standard library for accepted inputs. `HTMLEscape` applies no gates (its `cfg` parameter is currently ignored).

Pass `SkipValidation: true` in a `Config` to skip the content/path security scans for trusted input. The DoS baseline limits (`MaxJSONSize`, nesting depth, container caps) remain enforced even with `SkipValidation: true` — inputs exceeding them are still rejected (see [SECURITY.md](SECURITY.md)).

### Streaming / JSONL Divergences

The JSONL streaming engines (`StreamJSONL` / `StreamJSONLParallel` / `StreamJSONLChunked` / `StreamJSONLFile`, `StreamLinesInto`, and `StreamJSONLFileSegmented`) — and the line-oriented helpers `ParseJSONL` / `ForeachJSONL` / `MapJSONL` / `ReduceJSONL` — treat each line as a stream element, not a document:

- Always enforced per line: syntax parse, nesting-depth cap (`MaxNestingDepthSecurity`), per-container key/element-count caps (`MaxObjectKeys`/`MaxArrayElements` — failure: `ErrSizeLimit`, the same caps the document funnel applies to parsed containers), the strict UTF-8 check (failure: `ErrInvalidJSON`, matching the document entry points' default — previously the standard library silently replaced invalid UTF-8 with U+FFFD), line-size cap (`JSONLMaxLineSize` — note: a hand-written zero-value `Config{}` clamps unset `JSONL*` buffer knobs to safe minimums, so `JSONLMaxLineSize` becomes 1KB rather than the `DefaultConfig()` 1MB; build configs from `DefaultConfig()`), and the cumulative memory budget (`JSONLMaxMemory`, per segment for `StreamJSONLFileSegmented`; falls back to `MaxMemory` when `JSONLMaxMemory` is unset). `SkipValidation: true` opts out of the UTF-8 check (the stdlib-exact mode: U+FFFD substitution returns).
- NOT applied by default: the dangerous-pattern scan. Opt-in: set `Config.JSONLLineSecurityScan = true` to pattern-scan (failure: `ErrSecurityViolation`) every non-skipped line, honoring `DisableDefaultPatterns` / `AdditionalDangerousPatterns` / `FullSecurityScan`. `SkipValidation: true` wins over the opt-in. Under `JSONLContinueOnErr` UTF-8, container-cap, and scan failures downgrade to skips, matching the depth gate. `DetectDuplicateKeys` remains inert on the JSONL path (document-funnel-only).
- `StreamJSONLFileSegmented` applies the `JSONLMaxMemory` budget PER SEGMENT, not to the whole file — that is its purpose (files larger than the limit); a single line longer than the budget still fails with `ErrSizeLimit`, matching the serial engine. `JSONLMaxMemory` is validated to [10MB, 1TiB]; only values <= 0 or above 1TiB are clamped.
- Neither file-stream entry (`StreamJSONLFile` nor `StreamJSONLFileSegmented`) applies the document APIs' whole-file `MaxJSONSize` gate — the input bound for file streaming is `JSONLMaxMemory` alone.

### Path-Operation Differences

- `Set` with a root path (`""`, `"."`, or the JSON Pointer root `"/"`) replaces the entire document with the value. It previously failed with "cannot set root value". Code that relied on the error should check the path before calling. Root `Delete` is still rejected — replace the document via `Set` instead.
- `Config.DetectDuplicateKeys` (opt-in, default off) rejects input objects with repeated keys via `ErrDuplicateKey`. Keys are compared after escape normalization, so escape-encoding variants of the same key (e.g. `"a/b"` vs `"a\/b"`, `"\u0061"` vs `"a"`) are also rejected — stricter than `encoding/json`, where the last occurrence silently wins. With the option off, stdlib semantics apply unchanged.
- The mutation family (`Set` / `SetMultiple` / `Delete` / `ForeachReturn`) re-gates its RESULT document with the read funnel's full enforced-pattern verdict (previously the critical prototype-pollution trio only). Values the content filter would reject on read — `<script`, event handlers, `javascript:` protocols, etc. (word-internal occurrences stay exempt) — are now rejected at write time with `ErrSecurityViolation`, so a mutation can no longer produce a document the library refuses to read back. Code that legitimately stored such strings must pass `SkipValidation: true`; `SetFromParsed` applies the same verdict to planted values, map keys, and paths.

### Engine Verdict Convergence

`Get` and `GetCompiled` now share one verdict/value contract for every path both engines execute (GetCompiled baseline), with extraction-shaped slice-tail compositions as the one disclosed exception (see the slice bullet below). Behavior changes in `Get`:

- A property segment over a scalar or an array (`s.x`, `list.x`, the former `arr.key` broadcast/collect) errors with `ErrTypeMismatch` instead of returning `(nil, nil)` or per-element collections. The distributed read lives on the wildcard form: `arr.key` → `arr[*].key`.
- A bracket index over a map WITHOUT the matching numeric-string key errors with `ErrTypeMismatch` instead of distributing the index over the map's values.
- A slice over a non-array (maps included) errors with `ErrTypeMismatch` instead of distributing.
- A path-leading index over nested arrays reads the FIRST inner array plainly (`m[0]`) instead of collecting one element per inner array. The per-row read lives on the wildcard form: `m[*][0]`.
- Descent through JSON null (`{"a":null}` → `a.b`) errors with `ErrPathNotFound` ("nil value in path") instead of `(nil, nil)`.
- After a slice segment, index/slice/wildcard/property tails navigate the SLICED ARRAY itself (`list[:][0]` = its first element; `list[0:2].name` errors on regular nested arrays — use `list[0:2][*].name`; on extraction-shaped input like `[[{...}],[...]]` the tail collects per element instead, skipping per-element failures and possibly returning an empty result).
- Wildcard reads keep positional nil slots for primitive/null elements under property/slice/wildcard tails and skip failing container tails — identical to `GetCompiled` except for extraction-shaped slice-tail compositions, where `Get` collects per element (possibly an empty result with nil error) while `GetCompiled` errors (see the slice bullet above).

Unchanged: missing-path tolerance for well-typed navigation, and the mutation family's fan-out write distribution — with one routing split to be aware of. Through the recursive engine (`SetFromParsed`), `arr.name = v` writes every element. Through the public `Set`/`Delete` walkers, a property broadcast over array elements errors with a hint to use explicit element paths (`arr[0].name` / `arr[*].name`). Slice-tail fan-out is unchanged on regular nested arrays (`m[0:2][0] = v` writes slot 0 of each sliced row; an out-of-bounds tail index errors instead of extending); on extraction-shaped input a tail after the distributed slice is rejected. The Get-exclusive extract/append syntax family is likewise unchanged.

### Extended Signatures (Backward-Compatible)


The following functions accept an optional `cfg ...Config` trailing parameter in addition to the standard `encoding/json` signatures. Calls without the extra argument compile identically; at runtime the no-config forms follow the security-hardening behavior where noted below.

- `Marshal(value any, cfg ...Config) ([]byte, error)`
- `Unmarshal(data []byte, value any, cfg ...Config) error`
- `MarshalIndent(v any, prefix, indent string, cfg ...Config) ([]byte, error)`
- `Valid(data []byte, cfg ...Config) bool`
- `Compact(dst *bytes.Buffer, src []byte, cfg ...Config) error`
- `Indent(dst *bytes.Buffer, src []byte, prefix, indent string, cfg ...Config) error`
- `HTMLEscape(dst *bytes.Buffer, src []byte, cfg ...Config)`
- `NewEncoder(w io.Writer, cfg ...Config) *Encoder`
- `NewDecoder(r io.Reader, cfg ...Config) *Decoder`

These are backward-compatible: existing call sites compile without changes. However, **function pointer assignments** (e.g., `var fn = json.Compact`) will differ because the signature includes the optional parameter. If you assign these functions to variables, use an explicit adapter.

## Fully Compatible Functions

| Function                                                             | Status | Notes                                 |
|----------------------------------------------------------------------|--------|---------------------------------------|
| `Marshal(value any, cfg ...Config) ([]byte, error)`                                     | ✅*     | Byte-compatible output for typical values; two deliberate differences: output capped at `Config.MaxJSONSize` (default 100MB) → `ErrSizeLimit`, and Go-value nesting deeper than `Config.MaxDepth` (default 100) → `ErrDepthLimit` — both succeed on `encoding/json` |
| `Unmarshal(data []byte, value any, cfg ...Config) error`                                | ✅*     | Signature-compatible; the no-config call adds security hardening — see [Security-Hardening Differences](#security-hardening-differences). `SkipValidation: true` for stdlib-exact behavior |
| `MarshalIndent(v any, prefix, indent string, cfg ...Config) ([]byte, error)`        | ✅*     | Same formatting rules (extended with optional `Config`); output capped like `Marshal` (`MaxJSONSize` → `ErrSizeLimit`)                 |
| `Valid(data []byte, cfg ...Config) bool`                                            | ✅*     | Not purely syntactic: syntactically valid JSON that exceeds `MaxJSONSize`, contains invalid UTF-8, or carries a dangerous pattern returns `false`; use `encoding/json.Valid` for syntax-only checks |
| `Compact(dst *bytes.Buffer, src []byte, cfg ...Config) error`                       | ✅*     | Identical whitespace removal for accepted inputs (byte-verified); no-config form applies the security-hardening input gates, and a `nil` dst returns an error where stdlib panics |
| `Indent(dst *bytes.Buffer, src []byte, prefix, indent string, cfg ...Config) error` | ✅*     | Same indentation behavior for accepted inputs; no-config form applies the security-hardening input gates, and a `nil` dst returns an error where stdlib panics |
| `HTMLEscape(dst *bytes.Buffer, src []byte, cfg ...Config)`                          | ✅*     | Same HTML escaping rules (extended with optional `Config`); a `nil` dst is a no-op where the stdlib panics |

\* ✅\* = signature-compatible with documented differences (security-hardening gates or behavior divergences; see [Security-Hardening Differences](#security-hardening-differences) and the row notes).

## Fully Compatible Types

### Streaming Types
| Type/Method                                   | Status | Notes                      |
|-----------------------------------------------|--------|----------------------------|
| `Encoder`                                     | ✅      | Complete implementation    |
| `Decoder`                                     | ✅      | Complete implementation    |
| `NewEncoder(w io.Writer, cfg ...Config) *Encoder` | ✅ | Extended with optional `Config` |
| `NewDecoder(r io.Reader, cfg ...Config) *Decoder` | ✅  | Extended with optional `Config` |
| `(*Encoder).Encode(v any) error`              | ✅*     | Same encoding output; adds a size gate — output exceeding `Config.MaxJSONSize` (default 100MB) fails with `ErrSizeLimit` |
| `(*Encoder).SetEscapeHTML(on bool)`           | ✅      | Same HTML escaping control |
| `(*Encoder).SetIndent(prefix, indent string)` | ✅      | Same indentation control   |
| `(*Decoder).Decode(v any) error`              | ✅*     | Same decoding semantics; adds the default content gates — size (`MaxJSONSize`), depth (`MaxNestingDepthSecurity`), the dangerous-pattern scan, and the strict UTF-8 check (`SkipValidation: true` skips the content scans; the size/depth baseline stays enforced). `ErrProcessorClosed` is not a deterministic outcome: the package-level decoder obtains the global processor lazily and a closed one is rebuilt, so the error can only surface in a race where the processor closes between acquisition and use |
| `(*Decoder).UseNumber()`                      | ✅      | Same number handling       |
| `(*Decoder).DisallowUnknownFields()`          | ✅      | Same unknown-field rejection — enforced on both the `UseNumber()` and default decode paths (struct targets, like `encoding/json`; `Config.DisallowUnknown` flows through `Processor.Unmarshal` → `Parse`) |
| `(*Decoder).More() bool`                      | ✅      | Same stream state checking |
| `(*Decoder).Token() (Token, error)`           | ✅*     | Same token vocabulary (`Token`/`Delim`/`Number`), but not stdlib-strict: `]`/`}` are accepted at any position (returned as a `Delim` without container-state validation), any literal is accepted as an object key, misplaced `,`/`:` or value-after-value inside a container return this package's `*SyntaxError` (top-level value-after-value is intentionally allowed — the next Token returns `io.EOF`), and a `,` immediately before a closer (e.g. `{"a":1,}`) is accepted where the stdlib reports a `*SyntaxError` — see the Warning under [Error Handling](#error-handling) |
| `(*Decoder).Buffered() io.Reader`             | ✅      | Returns an independent snapshot reader — consuming it does not steal bytes from the decoder (stdlib parity) |
| `(*Decoder).InputOffset() int64`              | ✅      | Same offset tracking       |

### Token Types
| Type                                | Status | Notes                      |
|-------------------------------------|--------|----------------------------|
| `Token`                             | ✅      | Same interface             |
| `Delim`                             | ✅      | Same delimiter handling    |
| `Number`                            | ✅      | Same number representation |
| `Number.String() string`            | ✅      | Same string conversion     |
| `Number.Float64() (float64, error)` | ✅      | Same float conversion      |
| `Number.Int64() (int64, error)`     | ✅      | Same int conversion        |

## Fully Compatible Error Types

| Error Type              | Status | Notes                                   |
|-------------------------|--------|-----------------------------------------|
| `SyntaxError`           | ✅*     | Same `Offset int64` field, but token-stream syntax errors may report offsets that differ from the stdlib by ±1. Both sides keep their `SyntaxError` message unexported (the stdlib no longer has an exported `Msg` field), so only `Offset` is programmatically accessible. Produced by `Decoder.Token()` (see the Warning under [Error Handling](#error-handling)) |
| `UnmarshalTypeError`    | ✅*     | Same type mismatch reporting; decoding always returns the STDLIB's `*UnmarshalTypeError` — `errors.As` with this package's same-named type fails (see the Warning under [Error Handling](#error-handling)) |
| `InvalidUnmarshalError` | ✅*     | Same invalid target detection; the returned type splits by case — a nil target returns this package's type, a non-pointer target returns the stdlib's |
| `UnsupportedTypeError`  | ✅      | Same unsupported type handling          |
| `UnsupportedValueError` | ✅      | Same unsupported value handling         |
| `MarshalerError`        | ✅      | Same marshaler error wrapping           |

### Extended Error Types

In addition to standard library errors, the library provides:

| Error Type       | Description                                |
|------------------|--------------------------------------------|
| `JsonsError`     | Custom error with operation context (`Op`, `Path`, `Message`, `Err`) |
| `ValidationError`| Schema validation error (`Path`, `Message`) |

**Extended Error Variables:**

| Variable | Description |
|----------|-------------|
| `ErrSizeLimit` | JSON size exceeds configured limit |
| `ErrDepthLimit` | Nesting depth exceeds configured limit |
| `ErrSecurityViolation` | Potentially dangerous content detected |
| `ErrProcessorClosed` | Operation on closed processor |
| `ErrConcurrencyLimit` | Concurrent operation count exceeds limit |
| `ErrRateLimit` | Operations arrive faster than `MaxOperationsPerSecond` allows |
| `ErrDuplicateKey` | Input object contains a repeated key (only when `DetectDuplicateKeys` is enabled) |
| `ErrInvalidJSON` | Input is not valid JSON |
| `ErrInvalidPath` | Path has an invalid format |
| `ErrPathNotFound` | Requested path does not exist |
| `ErrTypeMismatch` | Value does not match the target type |

## Fully Compatible Interfaces

| Interface         | Status | Notes                                |
|-------------------|--------|--------------------------------------|
| `Marshaler`       | ✅      | Same `MarshalJSON() ([]byte, error)` |
| `Unmarshaler`     | ✅      | Same `UnmarshalJSON([]byte) error`   |
| `TextMarshaler`   | ✅      | Same `MarshalText() ([]byte, error)` |
| `TextUnmarshaler` | ✅      | Same `UnmarshalText([]byte) error`   |

> **Note:** These interfaces are method-compatible with their `encoding/json` and `encoding` counterparts. Types implementing `encoding/json.Marshaler` will satisfy this package's `Marshaler`, and vice versa, because the method signatures are identical. They are not type aliases in the Go `type X = Y` sense, but are structurally equivalent interfaces.


## Migration Examples

### Basic Usage
```go
// Works exactly the same as encoding/json
data := map[string]any{"name": "John", "age": 30}
jsonBytes, err := json.Marshal(data)
if err != nil {
    log.Fatal(err)
}

var result map[string]any
err = json.Unmarshal(jsonBytes, &result)
if err != nil {
    log.Fatal(err)
}
```

### Streaming Usage
```go
// Works exactly the same as encoding/json
var buf bytes.Buffer
encoder := json.NewEncoder(&buf)
encoder.SetIndent("", "  ")
encoder.Encode(data)

decoder := json.NewDecoder(&buf)
decoder.UseNumber()
decoder.Decode(&result)
```

### Error Handling

The error type returned by the top-level `Unmarshal` depends on where parsing fails:

- **Structure/security precheck failures** (e.g. input `` `invalid` ``) return this package's `*JsonsError`.
- **Syntax errors in input that passes the precheck** (e.g. `` `{"a":1,}` ``) are delegated to `encoding/json` and return the standard library's `*encoding/json.SyntaxError`.

```go
// Match the standard library type for portable syntax-error handling
// (import stdjson "encoding/json"):
err := json.Unmarshal([]byte(`{"a":1,}`), &result)
if err != nil {
    var syntaxErr *stdjson.SyntaxError
    if errors.As(err, &syntaxErr) {
        fmt.Printf("Syntax error at offset %d: %v", syntaxErr.Offset, syntaxErr)
    }
    // errors.As against this package's own *json.SyntaxError returns
    // false here: the top-level fast path returns the stdlib type.
}
```

> **Warning:** Matching decode errors differs by entry point. `Unmarshal` / `Processor.Unmarshal` / `Parse` never return this package's `*SyntaxError` — they return `*JsonsError` (precheck failures, and all syntax failures on `Parse`) or the standard library's `*encoding/json.SyntaxError` (syntax errors in input that passes the precheck), so `errors.As` with this package's `*SyntaxError` fails for them. `Decoder.Decode` behaves the same for regular syntax failures, with one gap: its stream-reading layer returns this package's `*SyntaxError` when a literal is truncated at EOF (e.g. trailing `garbage`). **`Decoder.Token()` is the broader exception:** its syntax failures return this package's `*SyntaxError`, so `errors.As` with the standard library's `*encoding/json.SyntaxError` fails there — match this package's `*SyntaxError` (or inspect `Offset`) for stream error handling. Decode type-mismatch failures always return the standard library's `*UnmarshalTypeError` (never this package's type), and `InvalidUnmarshalError` splits by case: a nil target returns this package's type while a non-pointer target returns the stdlib's.

## Bonus Features

Beyond standard compatibility, our library also provides:

- **Advanced Path Operations**: `json.Get()`, `json.Set()`, `json.Delete()`
- **Type-Safe Generics**: `json.GetTyped[T]()`, `json.SafeGet()`
- **Performance Optimizations**: Caching, memory pools
- **Thread Safety**: Concurrent-safe operations with atomic operations
- **Rich Query Syntax**: Dot notation, array slicing, batch extraction
- **JSONL Support**: `json.ParseJSONL()`, `json.ToJSONL()`, `json.StreamLinesInto[T]()`
- **Advanced Encoding**: `json.EncodeStream()`, `json.EncodeBatch()`, `json.EncodeFields()`
- **File Operations**: `json.LoadFromFile()`, `json.SaveToFile()`, `json.MarshalToFile()`
- **Schema Validation**: `json.ValidateSchema()` with comprehensive schema support
- **Data Utilities**: `json.CompareJSON()`, `json.MergeJSON()` (note: `deepCopy` is unexported; deep copy is performed internally by operations like `Get` (cache isolation) and the `Foreach*` family — `Set` mutates the parsed tree in place and `MergeJSON` builds a new tree)

## Compatibility Guarantee

We guarantee:

1. **API Compatibility**: All standard `encoding/json` public APIs are present and behave equivalently, with one known gap: **`RawMessage` is not exported by this package** — reference `encoding/json.RawMessage` explicitly where needed (values of that type are still accepted by `Marshal`/`Encode`). Some functions accept an optional `cfg ...Config` trailing parameter (see Extended Signatures above).
2. **Behavioral Compatibility**: Semantically equivalent output for same input (map keys are serialized in the same sorted order as `encoding/json` on all encode routes; struct fields follow declaration order), except for the documented security-hardening differences (see [Security-Hardening Differences](#security-hardening-differences))
3. **Error Compatibility**: Same error types; messages are semantically equivalent (minor formatting details may differ). Note that top-level `Unmarshal` returns this package's `*JsonsError` when the structure/security precheck fails, and the standard library's `*encoding/json.SyntaxError` for syntax errors in input that passes the precheck — use `errors.As` with the stdlib types for portable matching. `Marshal` does not produce `SyntaxError` (syntax errors are a decode concern). For encode failures: `errors.As` with the standard library's `*UnsupportedTypeError` succeeds on every route; `*MarshalerError` matches the stdlib type only on the default (fast) encode route — custom-encoder routes (e.g. `SortKeys`) return this package's `*MarshalerError`, so match by route or try both types; **`UnsupportedValueError` (NaN/±Inf) is intentionally rewritten so `errors.As` matches this package's `*UnsupportedValueError` on every encode route** — stdlib-type matching fails for those values.
4. **Performance Compatibility**: Same or better performance
5. **Version Compatibility**: Requires Go 1.26.0+ (as specified in `go.mod`). Processing untrusted input additionally wants a **patched toolchain, Go 1.27.5+**: GO-2026-7038 (excessive memory consumption from unused JSON errors in `encoding/json` decoding) is fixed there — see [SECURITY.md](SECURITY.md#stdlib-toolchain-advisory)

**Important Notes**:
- **Key Ordering**: Map keys are serialized in the same sorted order as `encoding/json` (both encode routes sort identically); struct fields follow declaration order. JSON object key ordering itself is not guaranteed by the JSON specification (RFC 7159), so any ordering remains compliant.
- **Performance**: Our library includes additional features like caching and memory pooling, which may result in slightly different performance characteristics compared to the standard library.
- **Error Messages**: While error types are identical, some error message details may vary slightly while maintaining the same semantic meaning.

## Troubleshooting

### Common Differences (All Semantically Equivalent)

1. **Map Key Ordering**: Map keys are serialized in the same sorted order as `encoding/json`; struct fields follow declaration order. Key ordering is not guaranteed by the JSON specification, so outputs remain fully compliant regardless.

2. **Whitespace Handling**: `Compact` and `Indent` are byte-identical with `encoding/json` for accepted inputs, including the top-level boundary (leading whitespace dropped; `Indent` preserves trailing whitespace after the root value — a file's final newline survives re-indenting — while `Compact` drops it; both sides agree within each function). A `nil` dst returns an error instead of panicking; `HTMLEscape` treats a nil dst as a documented no-op. Marshal routes are byte-identical for typical values, with three documented divergences (see the package documentation, "Byte-Level Compatibility Notes"): a `Number` literal is written verbatim on the fast path but normalized when a non-default encoding option (e.g. `SortKeys`) routes it through the custom encoder; `RawMessage` internal whitespace is preserved on the fast path instead of compacted; custom-path struct embeddings resolve name conflicts first-wins and drop unexported embedded structs.

3. **Number Precision**: Our library includes number handling that may preserve precision differently in edge cases.

### Verification Steps

If you suspect compatibility issues:

1. **Semantic Comparison**: Parse both outputs with `json.Unmarshal` and compare the resulting Go values using `reflect.DeepEqual`
2. **Functional Testing**: Verify that your application logic works the same with both libraries
3. **Performance Testing**: Measure performance differences in your specific use case

## Support

We are committed to maintaining **semantic** compatibility with `encoding/json`.
