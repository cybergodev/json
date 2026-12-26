# Migration Guide & API Unification Status

> AD-005 deliverable: old/new API comparison, migration guide, and phased plan.
> Companion docs: [API_REFERENCE.md](API_REFERENCE.md) · [COMPATIBILITY.md](COMPATIBILITY.md) · [SECURITY.md](SECURITY.md)

## 1. Audit Conclusion (AD-005 status)

The unification direction specified by AD-005 is **already implemented** in the
current code (D-005 Phase 1–2, with D-006/D-007 follow-ups, locked by the
`TestUnify_*` family in `api_test.go`):

| AD-005 direction item | Status | Evidence |
|---|---|---|
| `Config` struct replaces functional options | ✅ Done | `New(cfg ...Config)` takes a value `Config`; there are no `With*` option functions anywhere. The legacy `*ProcessorOptions` / `*EncodeConfig` / `*StreamIteratorConfig` / `*JSONLConfig` / `*CacheConfig` / `*ParallelConfig` structs were merged into the single `Config` at the pre-refactor boundary. |
| `DefaultConfig()` entry point | ✅ Done | `DefaultConfig()` + `Config.Clone()` + `Config.Validate()` / `ValidateWithWarnings()`; presets `SecurityConfig()`, `PrettyConfig()`, `DefaultSchemaConfig()`. |
| Every option has a sensible default | ✅ Done | `DefaultConfig()` assigns every field. Since Phase 3 (2026-11-30) the five live acceptance limits (`MaxJSONSize`, `MaxObjectKeys`, `MaxArrayElements`, `MaxBatchSize`, `MaxNestingDepthSecurity`) treat 0 as "unset → default"; buffer knobs keep the clamp-to-minimum semantics (smaller is safer for resources). See §5. |

What AD-005 still contributes: the migration tables below (§2–§5), migration
examples (§6), and the phased plan for the remaining work (§7).

---

## 2. Old → New: Operation APIs (pre-refactor → current)

The legacy surface is the `pre-refactor` tag (2026-03-03). Options moved from
`opts ...*ProcessorOptions` (pointer struct, per-call) to `cfg ...Config`
(value struct, optional trailing parameter) on **both** the package level and
`Processor` methods.

### 2.1 Retrieval

| Old (pre-refactor) | New (current) | Change |
|---|---|---|
| `Get(s, path, opts...) (any, error)` | `Get(s, path, cfg ...Config) (any, error)` | Options type only |
| `GetString/GetInt/GetFloat64/GetBool/GetArray/GetObject(...) (T, error)` | `GetString(s,path, def ...string) string` etc.; `GetFloat64` → **`GetFloat`** | Error-bearing → default-value typed getters; rename |
| `GetXxxWithDefault(s, path, def T, opts...) T` | Folded into `GetXxx` variadic default | Signature merge |
| `GetTyped[T](..., opts...) (T, error)` | `GetTyped[T](s, path, def ...T) T` | Error → variadic default |
| `GetTypedWithDefault[T](..., def T, opts...) T` | Folded into `GetTyped[T]` | Signature merge |
| `GetTypedWithProcessor[T](p, s, path, opts...) (T, error)` / `SafeGetTypedWithProcessor[T](p, s, path)` | `GetTypedWithProcessor[T](p, s, path, def ...T) T` — reintroduced by Phase 3.1 (Go methods cannot declare type parameters, so the Processor-layer form of the generic `GetTyped` is a free function; the pre-refactor name was reused) | Signature modernized: opts → variadic default, error dropped. `SafeGetTypedWithProcessor[T]` stays removed (use `SafeGet`) |
| `GetWithDefault(s, path, def any, opts...) any` | `Get` + type assertion, or `GetTyped[T]` | Removed |
| `GetMultiple(s, paths, opts...)` | `GetMultiple(s, paths, cfg...)` | Options type only |
| `p.SafeGet(s, path) TypeSafeAccessResult` (Processor only) | `SafeGet(s, path, cfg ...Config) AccessResult` (package + Processor) | Package-level form added; result type renamed `TypeSafeAccessResult` → `AccessResult` |

### 2.2 Modification

| Old | New | Change |
|---|---|---|
| `Set(s, path, value, opts...)` | `Set(s, path, value, cfg ...Config)` | Options type only |
| `SetWithAdd(s, path, value)` | `Set(s, path+"[+]", value, cfg...)` | Removed; append is now path syntax `[+]` |
| `SetMultipleWithAdd(s, updates, opts...)` | `SetMultiple(s, updates, cfg...)` with `[+]` paths | Removed |
| `SetMultiple / SetCreate / SetMultipleCreate` | Same names + trailing `cfg ...Config` | Options type only |
| `Delete(s, path, opts...)` | `Delete(s, path, cfg ...Config)` | Options type only |
| `DeleteWithCleanNull(s, path, opts...)` | `DeleteClean(s, path, cfg ...Config)` | Renamed |

### 2.3 Encoding / formatting

| Old | New | Change |
|---|---|---|
| `Encode(v, config ...*EncodeConfig)` | `Encode(v, cfg ...Config)` | `EncodeConfig` merged into `Config` |
| `EncodePretty(v, config ...*EncodeConfig)` | `EncodePretty(v, cfg ...Config)` | Same |
| `NewPrettyConfig()` | `PrettyConfig()` | Renamed preset (returns value `Config`) |
| `NewReadableConfig()` / `NewWebSafeConfig()` / `NewCleanConfig()` | — | Removed; build from `DefaultConfig()` (example in §6.1) |
| `FormatPretty(s, opts...)` | `Prettify(s, cfg ...Config)` | Renamed |
| `FormatCompact(s, opts...)` | `CompactString(s, cfg ...Config)` | Renamed |
| `CompactBuffer(dst, src, opts...)` | `Compact(dst, src, cfg ...Config)` | Renamed to the encoding/json-compatible name |
| `IndentBuffer(dst, src, prefix, indent, opts...)` | `Indent(dst, src, prefix, indent, cfg...)` | Renamed |
| `HTMLEscapeBuffer(dst, src, opts...)` | `HTMLEscape(dst, src, cfg ...Config)` | Renamed |
| `Marshal(v)` / `Unmarshal(data, v)` / `MarshalIndent(v, p, i)` / `Valid(data)` | Same signatures + optional trailing `cfg ...Config` | Signature-compatible encoding/json drop-ins; byte-compat holds with the divergences documented in doc.go / COMPATIBILITY.md (RawMessage whitespace, Number normalization, embedded-struct edge cases) |
| `NewSchemaWithConfig(cfg SchemaConfig)` | `NewSchema(cfg SchemaConfig)` | Deprecated alias removed — use `NewSchema(cfg)`; not part of the `pre-refactor` tag (added post-tag, deprecated in v1.5.0) |

### 2.4 Files / batch / JSONL / streaming

| Old | New | Change |
|---|---|---|
| `SaveToFile(path, data, pretty ...bool)` | `SaveToFile(path, data, cfg ...Config)` | `pretty bool` → `Config` |
| `MarshalToFile(path, data, pretty ...bool)` | `MarshalToFile(path, data, cfg ...Config)` | Same |
| `UnmarshalFromFile(path, v)` | `UnmarshalFromFile(path, v, cfg ...Config)` | + optional cfg |
| `LoadFromFile(path, opts...)` / `LoadFromReader(r, opts...)` | `LoadFromFile(path, cfg...)` / `LoadFromReader(r, cfg...)` | Options type only |
| `EncodeStream(values, pretty bool, opts...)` | `EncodeStream(values, cfg ...Config)` | `pretty bool` → `Config` |
| `EncodeBatch(pairs, pretty bool, opts...)` | `EncodeBatch(pairs, cfg ...Config)` | Same |
| `EncodeFields(v, fields, pretty bool, opts...)` | `EncodeFields(v, fields, cfg ...Config)` | Same |
| `ProcessBatch(ops, opts...)` / `WarmupCache(s, paths, opts...)` | Same + `cfg ...Config` | Options type only |
| `NewNDJSONProcessor(bufferSize int)` | **Removed**; use `New(cfg)` + `StreamJSONL` / `StreamJSONLFile` (§4) | Buffer size → `Config.JSONLBufferSize`; superseded |
| `NewJSONLProcessor(reader)` / `NewJSONLProcessorWithConfig(reader, JSONLConfig)` | `StreamJSONL` / `StreamJSONLParallel` / `StreamJSONLParallelWithContext` / `StreamJSONLChunked` / `StreamJSONLFile` / `StreamJSONLFileSegmented` / `StreamJSONLParallelFileSegmented` / `MapJSONL` / `ReduceJSONL` / `FilterJSONL` / `CollectJSONL` / `FirstJSONL` / `ForeachJSONL` (package-level + `Processor` methods; `ParseJSONL` / `ToJSONL` / `ToJSONLString` listed separately below) | Type removed; function family with `cfg ...Config` |
| `StreamLinesInto[T](reader, fn)` | `StreamLinesInto[T](reader, fn, cfg ...Config)` | + optional cfg |
| `StreamLinesIntoWithConfig[T](reader, JSONLConfig, fn)` | folded into `StreamLinesInto[T](..., cfg)` | Removed; `JSONLConfig` → `Config` JSONL fields |
| `ParseJSONL(data)` / `ToJSONL(data)` / `ToJSONLString(data)` | Same names + optional `cfg ...Config` | + optional cfg |
| `p.Parse(s, &target, opts...)` (Processor only) | `Parse(s, &target, cfg ...Config)` + package-level form added; `ParseAny` added on both layers | Package-level parsing forms net-new |
| `p.SaveToWriter(writer, data, pretty bool, opts...)` (Processor only) | `SaveToWriter(writer, data, cfg ...Config)` (package + Processor) | Package-level form added; `pretty bool` → `Config` |

### 2.5 Constructors, iterators, encoder/decoder

| Old | New | Change |
|---|---|---|
| `New(config ...*Config) *Processor` | `New(cfg ...Config) (*Processor, error)` | Value `Config`; **returns error** (validation) |
| `NewIterator(processor, data, opts)` | `NewIterator(data, cfg ...Config)` | Processor coupling removed; cfg currently reserved (no field affects it) |
| `NewStreamIterator(reader)` / `NewStreamIteratorWithConfig(reader, StreamIteratorConfig)` | `NewStreamIterator(reader, cfg ...Config)` | `Config.BufferSize` / `Config.MaxJSONSize` |
| `NewStreamObjectIterator(reader)` | `NewStreamObjectIterator(reader, cfg ...Config)` | Same |
| `NewBatchIterator(data, batchSize int)` | `NewBatchIterator(data, cfg ...Config)` | Batch size ← `Config.MaxBatchSize` |
| `NewParallelIterator(data, workers int)` | `NewParallelIterator(data, cfg ...Config)` | Workers ← `Config.MaxConcurrency` |
| `NewJSONLWriter(writer)` | `NewJSONLWriter(writer, cfg ...Config)` | Only `Config.EscapeHTML` is honored (documented) |
| `NewEncoder(w)` / `NewDecoder(r)` | `NewEncoder(w, cfg ...Config)` / `NewDecoder(r, cfg ...Config)` | + optional cfg; stdlib setter methods kept |

### 2.6 Added since pre-refactor (no old counterpart)

These did not exist at `pre-refactor` on the listed layer — net-new
capabilities, not renames:

| Family | Package | Processor |
|---|---|---|
| Compare / Merge (`CompareJSON`, `MergeJSON`, `MergeMany`) | ✅ new | ✅ new |
| StreamJSONL family (12 funcs: 7 stream engines — `StreamJSONL` / `Parallel` / `ParallelWithContext` / `Chunked` / `File` / `FileSegmented` / `ParallelFileSegmented` — plus `MapJSONL` / `ReduceJSONL` / `FilterJSONL` / `CollectJSONL` / `FirstJSONL`; `ForeachJSONL`, `ParseJSONL`, `ToJSONL`, `ToJSONLString` are separate entries) | ✅ new | ✅ new |
| ForeachFile family (4 funcs) | ✅ new | ✅ new |
| `GetWithContext` | ✅ new | ✅ new |
| `ParseAny` | ✅ new | ✅ new |
| `ValidWithConfig` (returns `(bool, error)`) | ✅ new | — (use `p.Valid`) |
| `PreParse` / `GetFromParsed` / `SetFromParsed` / `CompilePath` / `GetCompiled` | ✅ package-level mirrors added (Phase 3.2, 2026-11-30); `GetCompiled(jsonStr, cp)` follows the method's no-per-call-cfg contract | existed, `opts ...*ProcessorOptions` → `cfg ...Config` |

Removed since pre-refactor at Processor level: `GetCompiledFromParsed(data, cp)`
and `GetCompiledExists(data, cp)` — fold into `GetCompiled` plus an existence
check. (Their removal predates this audit; recorded for completeness.)

### 2.7 Config structs consolidated into `Config`

| Old struct | Folded into |
|---|---|
| `ProcessorOptions` (11 fields, per-op pointer) | `Config` processing/input sections |
| `EncodeConfig` (17 fields) + `NewPrettyConfig` etc. | `Config` encoding section + presets |
| `StreamIteratorConfig` / `JSONLConfig` / `LargeFileConfig`; `CacheConfig` / `ParallelConfig` / `HealthCheckerConfig` (internal types) | `Config` (BufferSize / JSONL* / MaxCacheSize / MaxConcurrency / observability / MaxMemory sections) |

Infrastructure constructors (`NewSecurityValidator`, `NewHealthChecker`,
`NewMetricsCollector`, `NewCacheManager`, worker pools, lazy parsers, chunkers,
sampling readers, `Print*` helpers, test utilities, …) were moved into
`internal/` or deleted — they are no longer part of the public API. The full
legacy census lives in git history under the `pre-refactor` tag.

---

## 3. Old → New: Deprecated symbols

The deprecated aliases below marked **Removed** were retired on 2026-12-25 by
maintainer decision; the void `Foreach` / `ForeachNested` forms were
un-deprecated and stay as supported convenience wrappers.

| Deprecated (works in v1.x) | Canonical replacement | Note |
|---|---|---|
| `EncodeWithConfig(v, cfg...)` (package + `Processor` method) | `Encode(v, cfg...)` | **Removed**; was identical output (D1) |
| `NewSchemaWithConfig(cfg)` | `NewSchema(cfg)` | **Removed**; was identical |
| `Foreach(s, fn, cfg...)` (void, drops errors) | `ForeachWithError(s, ".", fn, cfg...)` | No longer deprecated — both forms supported; errors surface only via the WithError form (D2) |
| `ForeachNested(s, fn, cfg...)` (void) | `ForeachNestedWithError(s, fn, cfg...)` | No longer deprecated — both forms supported (D2) |
| `NDJSONProcessor` type, `NewNDJSONProcessor`, `(*NDJSONProcessor).ProcessFile / .ProcessReader` | `StreamJSONLFile` / `StreamJSONL` (+ the StreamJSONL family) | **Removed**; was the legacy layer (fixed `map[string]any` decode) |
| `Config.AddValidator(v)` | `Config.AddHook(ValidationHook(fn))` | **Removed**; `CustomValidators` were never executed |
| Dead `Config` fields: `MaxPathDepth`, `MaxSecurityValidationSize`, `EnableValidation`, `StrictMode`, `AllowComments`, `ValidateInput`, `ValidateFilePath`, `ValidateUTF8`, `EnableHealthCheck`, `ChunkSize`, `SamplingEnabled`, `SampleSize`, `JSONLSkipEmpty` | Delete the assignment | **Removed**; no code path ever read them; see §6.3 for the validated replacements |
| Dead extension points: `Config.CustomEncoder`, `Config.CustomTypeEncoders`, `Config.CustomValidators`; interfaces `CustomEncoder`, `TypeEncoder`, `Validator` | `json.Marshaler` / `encoding.TextMarshaler` on your types; `Config.AddHook` for pre-op checks | **Removed**; never wired into the pipeline |
| Constants `DefaultMaxPathDepth`, `DefaultMaxSecuritySize` | — | **Removed**; seeds of dead fields |

Not deprecated but historically named: `ValidWithConfig(s, cfg...) (bool, error)`
differs from `Valid(data []byte, cfg...) bool` by return type and input type
(`string` vs `[]byte`), not by behavior — both accept cfg.

---

## 4. Dual-layer mirror map (package level ↔ `Processor`)

Every operation exists in two equivalent forms; `json.Foo(args, cfg)` behaves
like `p.Foo(args, cfg)` (D-006: the no-cfg form honors the processor's baked
config; D-007: a per-call cfg overrides it).

| Family | Package | Processor | cfg ...Config on both |
|---|---|---|---|
| Get / typed get / SafeGet / GetMultiple / GetWithContext | ✅ | ✅ | ✅ except typed getters (variadic default, by design) |
| Set / SetMultiple / SetCreate / SetMultipleCreate / Delete / DeleteClean | ✅ | ✅ | ✅ |
| Marshal / Unmarshal / MarshalIndent / Valid / Compact / CompactString / Indent / HTMLEscape / Prettify | ✅ | ✅ | ✅ (`ValidWithConfig` is package-only — the Processor exposes it as `Valid`, see asymmetries below) |
| Encode / EncodePretty / EncodeBatch / EncodeFields / EncodeStream | ✅ | ✅ | ✅ |
| Schema: ValidateSchema | ✅ | ✅ | ✅ |
| Files: LoadFromFile / LoadFromReader / SaveToFile / MarshalToFile / SaveToWriter / UnmarshalFromFile | ✅ | ✅ | ✅ |
| Batch: ProcessBatch / WarmupCache | ✅ | ✅ | ✅ |
| Compare / Merge: CompareJSON / MergeJSON / MergeMany | ✅ | ✅ | ✅ |
| Foreach family (8 funcs: `Foreach` / `Nested` / `WithPath` / `WithPathAndControl` / `WithPathAndIterator` / `Return` / `WithError` / `NestedWithError`) | ✅ | ✅ | ✅ |
| ForeachFile family (4 funcs: `ForeachFile` / `FileChunked` / `FileNested` / `FileWithPath`) | ✅ | ✅ | ✅ |
| JSONL family (16 funcs: `ForeachJSONL` / `MapJSONL` / `ReduceJSONL` / `FilterJSONL` / `CollectJSONL` / `FirstJSONL` / `ParseJSONL` / `ToJSONL` / `ToJSONLString` / `StreamJSONL` / `StreamJSONLChunked` / `StreamJSONLFile` / `StreamJSONLFileSegmented` / `StreamJSONLParallel` / `StreamJSONLParallelWithContext` / `StreamJSONLParallelFileSegmented`) | ✅ | ✅ | ✅ |
| Cache/stats: ClearCache / GetStats / GetHealthStatus | ✅ (default processor) | ✅ (instance) | n/a |
| ParseAny / Parse | ✅ | ✅ | ✅ |

Known asymmetries (deliberate or pending — see Phase 3):

| Symbol | Layer | Status |
|---|---|---|
| `GetTyped[T]` / `StreamLinesInto[T]` | package + `*WithProcessor` free functions | Resolved (Phase 3.1, 2026-11-30): `GetTypedWithProcessor[T]`, `StreamLinesIntoWithProcessor[T]` — Go methods cannot declare type parameters, so the receiver is an explicit first parameter (pre-refactor naming convention) |
| `PreParse` / `GetFromParsed` / `SetFromParsed` / `CompilePath` / `GetCompiled` | both | Resolved (Phase 3.2, 2026-11-30): package-level mirrors added; `GetCompiled(jsonStr, cp)` mirrors the method's no-per-call-cfg contract (validation follows the processor's own configuration) |
| Compact family: `json.CompactString(s)` ↔ `p.CompactString(s)` (same-named mirror since D-005 Phase 2); `json.Compact(dst,src)` ↔ `p.CompactBuffer(dst,src)` | both | Residual crossover — `p.Compact(s)` (string impl) vs `json.Compact` (buffer form): structural — stdlib name lock + Go's no-overloading; documented, not rename-fixable |
| Valid family: `json.Valid([]byte)` ↔ `p.ValidBytes([]byte)`; `json.ValidWithConfig(string)` ↔ `p.Valid(string)` | both | Name/type split inherited from the encoding/json drop-in; no `ValidWithConfig` method on Processor |
| IterableValue getters keep pre-refactor naming: `GetFloat64`, `GetXxxWithDefault(key, def)`, `GetWithDefault` | IterableValue | Diverges from root `GetFloat` + variadic-default style (a rename would be breaking; none planned for v1) |
| `SetGlobalProcessor` / `ShutdownGlobalProcessor` | package only | By design (global lifecycle) |
| Lifecycle/utility helpers — Processor methods: `AddHook` / `SetLogger` / `IsClosed` / `GetConfig` / `Close` (no package-level functions; `AddHook` also exists on `Config`); package-only: `RedactedPath` / `SafeError` / `RegisterDangerousPattern` / `UnregisterDangerousPattern` / `ListDangerousPatterns` and the 4 hook constructors (`LoggingHook` / `TimingHook` / `ErrorHook` / `ValidationHook`) | single layer | By design (not data operations) |
| `JSONLWriter` | standalone | By design; honors only `EscapeHTML` (documented) |
| `NewIterator` cfg | ignored | Documented "reserved"; no field affects Iterator |
| `Encoder.SetEscapeHTML` / `SetIndent` | mutator methods | encoding/json-compatible API kept alongside cfg |

---

## 5. Config zero-value semantics (the remaining "sensible defaults" gap)

`DefaultConfig()` gives every field a sensible value, and `New()` with no
argument uses it. But `New()` also accepts a **partially filled** `Config`, and
`Validate()` treats zero values inconsistently:

| Policy | Fields | Effect of `0` (or invalid) |
|---|---|---|
| 0 → **default** (D-005 Phase 3, option A) | The five live acceptance limits — `MaxJSONSize`, `MaxObjectKeys`, `MaxArrayElements`, `MaxBatchSize`, `MaxNestingDepthSecurity` — plus `MaxConcurrency`, `CacheTTL` (≤0), `SaveFileMode` (→0644 at write site) | Friendly: matches `DefaultConfig()` |
| 0 → **package fallback cap** (fast-encoder default) | `MaxDepth` (→ `MaxNestingDepth`, 200 — matches what the fast encoder already applied to unset caps) | Consistent across fast/custom encode paths |
| 0 → **valid disabled/limit-off** | `MaxOperationsPerSecond` (disabled), `MaxCacheSize` (minimal default-sized cache when `EnableCache` is on — `EnableCache=false` is the off switch; a *negative* size forces it off), `FloatPrecision` (-1 = auto) | Documented opt-outs |
| 0 → **clamped to minimum** | Resource/buffer knobs only: `ParallelThreshold`→1, `BufferSize`→4KB, `MaxMemory`→10MB, all `JSONL*` sizes/workers/chunk | Smaller-is-safer for resource knobs; documented |

Two invariants hold for all fields under this policy: **explicit positive
values are always honored** (including tight limits like `MaxJSONSize = 64` —
the output-size tests rely on this), and **above-maximum values
still down-clamp**. Only the zero-value semantics changed.

---

## 6. Migration examples

### 6.1 From pre-refactor to current

```go
// ---- Typed retrieval: error-returning → default-value ----

// Old
v, err := json.GetInt(data, "user.age")            // (int, error)
if err != nil { v = 0 }

// New (choose per need)
age := json.GetInt(data, "user.age")               // 0 on any failure
// or: age := json.GetInt(data, "user.age", 18)    // 18 on any failure
res := json.SafeGet(data, "user.age")              // need the error/Ok detail
if res.Ok() {
    age, _ := res.AsInt()
}
```

```go
// ---- Options struct → trailing Config ----

// Old
opts := &json.ProcessorOptions{CreatePaths: true, PreserveNumbers: true}
s, err := json.Set(data, "user.name", "Alice", opts)

// New
cfg := json.DefaultConfig()
cfg.CreatePaths = true       // already true by default; shown for clarity
cfg.PreserveNumbers = true
s, err := json.Set(data, "user.name", "Alice", cfg)

// Or per call, inline:
s, err = json.Set(data, "user.name", "Alice", json.SecurityConfig())
```

```go
// ---- Encode presets ----

// Old
s, err := json.Encode(v, json.NewPrettyConfig())

// New
s, err := json.Encode(v, json.PrettyConfig())

// Old presets with no direct successor:
cfg := json.DefaultConfig()
cfg.Pretty = true
cfg.Indent = "    "     // former NewReadableConfig-style formatting
cfg.EscapeHTML = false  // former NewWebSafeConfig-style (only if trusted input)
s, err = json.Encode(v, cfg)
```

```go
// ---- pretty bool flags → Config ----

// Old
err := json.SaveToFile("out.json", v, true)
s, err := json.EncodeBatch(pairs, true)

// New
err := json.SaveToFile("out.json", v, json.PrettyConfig())
s, err = json.EncodeBatch(pairs, json.PrettyConfig())
```

```go
// ---- Formatting renames ----

// Old
pretty, err := json.FormatPretty(s)
var buf bytes.Buffer
err = json.CompactBuffer(&buf, src)

// New
pretty, err = json.Prettify(s)
err = json.Compact(&buf, src)            // encoding/json-compatible buffer form
compact, err := json.CompactString(s)    // string form
```

```go
// ---- Constructor: *Config, no error → Config value + error ----

// Old
p := json.New(&json.Config{CacheResults: true})

// New
cfg := json.DefaultConfig()
cfg.CacheResults = true
p, err := json.New(cfg)
if err != nil { /* config rejected */ }
defer p.Close()
```

```go
// ---- Iterator constructors ----

// Old
it := json.NewBatchIterator(data, 100)
pit := json.NewParallelIterator(data, 8)

// New (sizes ride on Config)
cfg := json.DefaultConfig()
cfg.MaxBatchSize = 100
it := json.NewBatchIterator(data, cfg)

pcfg := json.DefaultConfig()
pcfg.MaxConcurrency = 8
pit := json.NewParallelIterator(data, pcfg)
```

```go
// ---- Array append: SetWithAdd → [+] path syntax ----

// Old
s, err := json.SetWithAdd(data, "users", newUser)

// New
s, err = json.Set(data, "users[+]", newUser)
```

```go
// ---- JSONL: processor type → stream function family ----

// Old
np := json.NewNDJSONProcessor(64 * 1024)
err := np.ProcessFile("events.jsonl", func(lineNum int, obj map[string]any) error {
    return handle(obj)
})

// New (buffer size via Config; *IterableValue instead of map[string]any)
cfg := json.DefaultConfig()
cfg.JSONLBufferSize = 64 * 1024
err = json.StreamJSONLFile("events.jsonl", func(lineNum int, item *json.IterableValue) error {
    return handle(item.GetData())
}, cfg)
```

### 6.2 Former deprecated symbols (removed — use the canonical forms)

```go
// EncodeWithConfig → Encode (EncodeWithConfig removed)
s, err := json.Encode(v, cfg)             // canonical, byte-identical

// NewSchemaWithConfig → NewSchema (NewSchemaWithConfig removed)
schema := json.NewSchema(sc)              // canonical

// Foreach (void) and ForeachWithError are both supported; use the WithError
// form when failures must be visible (path "." iterates the root container).
json.Foreach(data, func(k any, v *json.IterableValue) { visit(v) })          // void form
err := json.ForeachWithError(data, ".", func(k any, v *json.IterableValue) error {
    visit(v)
    return nil
})

// NDJSONProcessor → StreamJSONL family (see 6.1)
```

### 6.3 Dead config fields → validated replacements

```go
// The dead Config fields listed in §3 have been REMOVED — assignments to
// them no longer compile. What each used to (not) do:
//   validation always runs unless SkipValidation;
//   no parser consults strict mode or comments;
//   file-path checks always run (platform blocklists + AllowedFileDirs);
//   UTF-8 validation always runs as part of input validation;
//   GetStats/GetHealthStatus work regardless of flags;
//   streaming reads BufferSize (no chunked reader exists);
//   scanning switches to rolling-window automatically;
//   path depth uses fixed internal limits;
//   blank lines are unconditionally skipped.

// Former custom validators never ran; use a Before hook:
cfg.AddHook(json.ValidationHook(func(jsonStr, path string) error {
    if len(jsonStr) > 1_000_000 {
        return errors.New("payload too large for this endpoint")
    }
    return nil
}))

// Custom encoders never ran; implement encoding on your types instead:
type Timestamptz struct{ time.Time }
func (t Timestamptz) MarshalJSON() ([]byte, error) { ... }
```

### 6.4 Partially-filled Config behavior (since Phase 3, 2026-11-30)

The five acceptance-limit fields treat 0 as "use the default" — a partially
filled Config no longer imposes surprising minimums:

```go
// Since D-005 Phase 3 (option A):
p, _ := json.New(json.Config{Pretty: true})
// MaxJSONSize 0 → 100MB default (was: clamped to the 1MB minimum)
// MaxObjectKeys 0 → 100000 default, MaxBatchSize 0 → 2000 default
// MaxNestingDepthSecurity 0 → 200 default (was: clamped to 10)
// A 2MB document is accepted; ordinary nesting depth works.

// Explicit values are always honored, including tight limits for tests:
cfg := json.DefaultConfig()
cfg.MaxJSONSize = 64 // kept as-is

// Remaining zero-value knobs are resource/buffer fields, which clamp unset
// values to safe minimums (smaller is safer): BufferSize→4KB, MaxMemory→10MB,
// ParallelThreshold→1, JSONL* sizes. Start from DefaultConfig() when you want
// the documented defaults everywhere.
```

---

## 7. Phased plan (completing AD-005 without breaking core behavior)

### Phase 3 — v1.x, non-breaking

| # | Item | Type | Risk |
|---|---|---|---|
| 3.1 | ✅ Done (2026-11-30): `GetTypedWithProcessor[T]` and `StreamLinesIntoWithProcessor[T]` added as free functions — Go methods cannot declare type parameters, so the receiver is an explicit first parameter (pre-refactor naming convention). Package `StreamLinesInto` is now a thin mirror; closed-processor and nil-receiver surfaces pinned | API addition | Low |
| 3.2 | ✅ Done (2026-11-30): package-level `PreParse` / `GetFromParsed` / `SetFromParsed` / `CompilePath` / `GetCompiled` added as thin wrappers over the default processor; `GetCompiled(jsonStr, cp)` mirrors the method's no-per-call-cfg contract | API addition | Low |
| 3.3 | ✅ Done (2026-11-30, option A): the five live acceptance limits (`MaxJSONSize`, `MaxObjectKeys`, `MaxArrayElements`, `MaxBatchSize`, `MaxNestingDepthSecurity`) treat 0 as "unset → default". `MaxNestingDepthSecurity` was added beyond the originally-listed four — its old clamp-to-10 would reject ordinary nesting. Explicit positive values are kept as-is (incl. tight limits); above-maximum still down-clamps; buffer knobs keep the minimum clamp. Locked by `TestD005Phase3_LimitFieldsZeroUsesDefault` | Behavior change | Medium |
| 3.4 | Keep this MIGRATION.md in sync. Verified during audit: [API_REFERENCE.md](API_REFERENCE.md) and README already label every deprecated symbol correctly — the README MIGRATION.md link landed with this doc; remaining work is periodic drift checks only | Docs | None |
| 3.5 | ✅ Done (2026-12-25): in-repo callers of the removed deprecated names migrated to canonical names (`Encode` in benchmarks/tests; the NDJSON lock tests deleted with their API) | Internal | None |
| 3.6 | Ship release notes: publish this doc's §2/§3 tables in `CHANGES.md` at the next release (per release process) | Docs | None |

### Phase 4 — parked (would require a major version; none currently planned)

v1 remains the actively maintained line and no v2 major release is planned.
The items below are recorded for completeness only — every one is a breaking
change and none is scheduled.

| # | Item | Rationale |
|---|---|---|
| 4.1 | ✅ Partially done early (2026-12-25, deliberate breaking change within v1.x): removed `EncodeWithConfig` (package + method), `NewSchemaWithConfig`, the `NDJSONProcessor` family, and `Config.AddValidator`; the void `Foreach` / `ForeachNested` forms were un-deprecated and stay as supported wrappers (§3) | Early API slimming, maintainer decision (v1 remains the maintained line) |
| 4.2 | ✅ Done (2026-12-25, deliberate breaking change within v1.x): removed the dead `Config` fields (13), the dead extension fields (3) and the `CustomEncoder` / `TypeEncoder` / `Validator` interfaces, plus constants `DefaultMaxPathDepth` / `DefaultMaxSecuritySize` (§3) | Never wired; slims the Config struct, maintainer decision |
| 4.3 | — (dropped: the 3.3(A) zero-value alignment landed in v1.x on 2026-11-30) | — |
| 4.4 | Naming alignment: remove `Processor.Compact` (string form — `Processor.CompactString`, the same-named mirror of `json.CompactString`, currently delegates to it) — the residual `json.Compact` ↔ `p.CompactBuffer` buffer crossover is structural (stdlib name lock + Go's no-overloading) and stays documented; no rename can eliminate it | Simplifies the Compact surface; crossover permanent by design |
| 4.5 | Re-review the iterator cfg contract (`NewIterator` reserved param): either wire a relevant option or drop the parameter (breaking; parked) | API honesty |
| 4.6 | Align `IterableValue` getters with root naming: `GetFloat64` → `GetFloat`, `GetXxxWithDefault(key, def)` → variadic-default `GetXxx(key, def ...T)`, drop `GetWithDefault(key, def any)` | Consistency with the §2.1 migration pattern; breaking; parked |

Constraints honored throughout: package-level
and Processor behavior stay mirrored (D-006/D-007 tests are the gate); every
API addition lands with godoc, tests, and README/[API_REFERENCE.md](API_REFERENCE.md)
sync per the repository documentation rules. Exception: the 2026-12-25 removal
of §3's **Removed** rows is a deliberate breaking change within v1.x
(maintainer decision) — downstream callers must migrate to the canonical
names listed in §6.2.
