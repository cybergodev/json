# cybergodev/json

[![Go Version](https://img.shields.io/badge/Go-1.26+-00ADD8.svg)](https://golang.org)
[![GoDoc](https://pkg.go.dev/badge/github.com/cybergodev/json.svg)](https://pkg.go.dev/github.com/cybergodev/json)
[![MIT License](https://img.shields.io/badge/License-MIT-green.svg)](https://opensource.org/licenses/MIT)
![Thread Safe](https://img.shields.io/badge/Thread_Safe-Yes-brightgreen.svg)
[![Security](https://img.shields.io/badge/Security-Hardened-red.svg)](docs/SECURITY.md)

> A thread-safe Go JSON library with `encoding/json`-compatible signatures, path-based
> access, streaming processing, and input validation on by default
> (see [compatibility notes](docs/COMPATIBILITY.md#security-hardening-differences)).

**[中文文档](README_zh-CN.md)** | **[www.cybergo.dev/json](https://www.cybergo.dev/json)**

---

## Table of Contents

- [Why cybergodev/json](#why-cybergodevjson)
- [Features](#features)
- [Installation](#installation)
- [Quick Start](#quick-start)
- [Path Syntax Reference](#path-syntax-reference)
- [Core API](#core-api)
  - [Data Retrieval](#data-retrieval) · [Parsing](#parsing) · [Data Modification](#data-modification)
  - [Encoding and Formatting](#encoding-and-formatting) · [File Operations](#file-operations) · [JSON Utilities](#json-utilities)
- [Configuration](#configuration)
- [Advanced Features](#advanced-features)
- [Common Use Cases](#common-use-cases)
- [Performance Monitoring](#performance-monitoring)
- [Migrating from encoding/json](#migrating-from-encodingjson)
- [Security Configuration](#security-configuration)
- [Example Code](#example-code)
- [Documentation](#documentation)
- [License](#license)

---

## Why cybergodev/json

| Feature | encoding/json | cybergodev/json |
|--------|---------------|-----------------|
| Path-based access | Manual unmarshal | `json.Get(data, "users[0].name")` |
| Negative index | - | `items[-1]` gets last element |
| Flatten nested arrays | - | `users{flat:tags}` |
| JSON Pointer (RFC 6901) | - | `/users/0/name` |
| Type-safe defaults | - | `GetString(data, "path", "default")` |
| Streaming large files | - | Built-in streaming processors |
| Memory pooling | - | `sync.Pool` for hot paths |
| Path/result caching | - | LRU cache with TTL (on by default) |
| Batch operations | - | `ProcessBatch()` for bulk work |
| Drop-in compatibility | Native | Same signatures (optional config extension); [security hardening on by default](docs/COMPATIBILITY.md) |

---

## Features

- **Drop-in compatible** - All `encoding/json` function signatures supported with an optional trailing config parameter; [default security validation](docs/COMPATIBILITY.md#security-hardening-differences) rejects some payloads `encoding/json` accepts (oversize, over-deep, invalid UTF-8, dangerous content patterns)
- **Path operations** - Dot notation, array slicing, field extraction, JSON Pointer (RFC 6901)
- **Type safe** - `GetTyped[T]` generics, typed getters with defaults, `AccessResult` conversions
- **Streaming** - File iteration, stream iterators, JSONL/NDJSON processing, parallel workers
- **Configurable** - 56-field `Config` with presets (`DefaultConfig`, `SecurityConfig`, `PrettyConfig`), schema validation, merge modes, hooks
- **Observable** - Thread-safe processors with stats, health checks, and cache warmup

---

## Installation

```bash
go get github.com/cybergodev/json
```

**Requires**: Go 1.26 or later (see `go.mod`). For workloads processing **untrusted input**, use **Go 1.27.5 or later** — a stdlib toolchain advisory (GO-2026-7038) is reachable from this library on older patches (see [Security Guide](docs/SECURITY.md#stdlib-toolchain-advisory)).

**Import**:

```go
import "github.com/cybergodev/json"
```

---

## Quick Start

```go
package main

import (
    "fmt"
    "github.com/cybergodev/json"
)

func main() {
    data := `{"user": {"name": "Alice", "age": 28, "tags": ["premium", "verified"]}}`

    // Simple field access (returns value directly, no error)
    name := json.GetString(data, "user.name")
    fmt.Println(name) // "Alice"

    // Type-safe retrieval with generics
    age := json.GetTyped[int](data, "user.age", 0)
    fmt.Println(age) // 28

    // With default value (no panic on missing path)
    email := json.GetTyped[string](data, "user.email", "unknown@example.com")
    fmt.Println(email) // "unknown@example.com"

    // Negative indexing (last element)
    lastTag, _ := json.Get(data, "user.tags[-1]")
    fmt.Println(lastTag) // "verified"

    // Modify data
    updated, _ := json.Set(data, "user.age", 29)
    newAge := json.GetInt(updated, "user.age")
    fmt.Println(newAge) // 29

    // encoding/json-compatible signatures
    bytes, _ := json.Marshal(map[string]any{"status": "ok"})
    fmt.Println(string(bytes)) // {"status":"ok"}
}
```

---

## Path Syntax Reference

| Syntax | Description | Example |
|--------|-------------|---------|
| `.property` | Access property | `user.name` -> "Alice" |
| `[n]` | Array index | `items[0]` -> first element |
| `[-n]` | Negative index (from end) | `items[-1]` -> last element |
| `[start:end]` | Array slice | `items[1:3]` -> elements 1-2 |
| `[start:end:step]` | Slice with step | `items[::2]` -> every other element |
| `[+]` | Append to array (**Set only**) | `items[+]` -> append position |
| `{field}` | Extract field from all elements | `users{name}` -> ["Alice", "Bob"] |
| `{flat:field}` | Flatten nested arrays | `users{flat:tags}` -> merge all tags |
| `{f1,f2,...}` | Multi-field extraction (subset object) | `address{city,zip}` -> `{"city":...,"zip":...}` |
| `/pointer` | JSON Pointer (RFC 6901) | `/users/0/name` -> "Alice" |

---

## Core API

Operations exist in two equivalent forms: a package-level function and a `Processor`
method. Most package-level forms accept an optional trailing `Config` for per-call
configuration (typed getters take a default value instead; a few utilities such as
`RegisterDangerousPattern` take none).

### Data Retrieval

```go
// Basic getters - return value directly, accept optional default
// When path is missing or type mismatches: returns zero value, or default if provided
json.Get(data, "user.name")            // (any, error)
json.GetString(data, "user.name")      // string
json.GetInt(data, "user.age")          // int
json.GetFloat(data, "user.score")      // float64
json.GetBool(data, "user.active")      // bool
json.GetArray(data, "user.tags")       // []any
json.GetObject(data, "user.profile")   // map[string]any

// Type-safe generic retrieval
json.GetTyped[string](data, "user.name", "default")
json.GetTyped[[]int](data, "numbers", nil)
json.GetTyped[User](data, "user", User{})  // custom struct

// Typed getters with defaults
json.GetString(data, "user.name", "Anonymous")
json.GetInt(data, "user.age", 0)
json.GetBool(data, "user.active", false)
json.GetFloat(data, "user.score", 0.0)
json.GetTyped[[]any](data, "user.tags", []any{})

// Safe access with result type and type conversion
result := json.SafeGet(data, "user.age")
if result.Ok() {
    age, _ := result.AsInt()
    fmt.Println(age)
}

// Batch retrieval
results, err := json.GetMultiple(data, []string{"user.name", "user.age"})
if err != nil {
    // handle error
}
fmt.Println(results["user.name"])

// Context-aware retrieval (supports timeout/cancellation)
value, err := json.GetWithContext(ctx, data, "user.name")
fmt.Println(value, err)
```

### Parsing

```go
// Parse JSON to any (uses default processor)
data, err := json.ParseAny(jsonStr)
if err != nil {
    // handle error
}

// Parse JSON into typed target
var user User
if err := json.Parse(jsonStr, &user); err != nil {
    // handle error
}
fmt.Println(user, data)

// With configuration
data, _ = json.ParseAny(jsonStr, json.SecurityConfig())
```

### Data Modification

```go
// Basic set - returns modified JSON on success, original data on failure
result, err := json.Set(data, "user.name", "Bob")

// The default config auto-creates missing intermediate paths
// (DefaultConfig sets CreatePaths: true):
result, err = json.Set(data, "user.profile.level", "gold")

// To require existing paths, disable creation for that call:
_, err = json.Set(data, "user.profile.level", "gold", json.Config{CreatePaths: false})
// -> error contains: property 'profile' not found

// SetCreate forces path creation on, regardless of config:
result, err = json.SetCreate(data, "user.profile.level", "gold")

// Append to array
result, err = json.Set(data, "user.tags[+]", "new-tag")

// Batch set
result, err = json.SetMultiple(data, map[string]any{
    "user.name": "Bob",
    "user.age":  30,
})

// Batch set with auto-create
result, err = json.SetMultipleCreate(data, map[string]any{
    "user.profile.level": "gold",
    "user.profile.badge": "star",
})

// Delete
result, err = json.Delete(data, "user.temp")

// Delete with cleanup of leftover nulls and empty arrays
result, err = json.DeleteClean(data, "user.temp")

fmt.Println(result, err)
```

### Encoding and Formatting

```go
// Standard encoding (byte-compatible output for typical values)
b, _ := json.Marshal(data)
err := json.Unmarshal(b, &target) // drop-in signature
if err != nil {
    // handle error
}
prettyBytes, _ := json.MarshalIndent(data, "", "  ")

// Quick formatting of a JSON string
pretty, _ := json.Prettify(jsonStr)

// Compact via the encoding/json-compatible buffer API
var buf bytes.Buffer
if err := json.Compact(&buf, []byte(jsonStr)); err != nil {
    // handle error
}

// Or the string-in/string-out form (compact a JSON string directly)
compact, _ := json.CompactString(jsonStr)

// Encode is the canonical string-returning encoder
cfg := json.DefaultConfig()
cfg.Pretty = true
cfg.SortKeys = true
encoded, _ := json.Encode(data, cfg)

// Preset config / quick pretty encoding
encoded, _ = json.Encode(data, json.PrettyConfig())
encoded, _ = json.EncodePretty(data)

// Validate with configuration
valid, err := json.ValidWithConfig(jsonStr, json.SecurityConfig())
fmt.Println(string(prettyBytes), pretty, compact, encoded, valid, err)
```

### File Operations

```go
// Load and save (package-level functions)
jsonStr, err := json.LoadFromFile("data.json")
if err != nil {
    // handle error
}
if err := json.SaveToFile("output.json", data, json.PrettyConfig()); err != nil {
    // handle error
}

// Load from reader (with size limiting)
jsonStr, err = json.LoadFromReader(reader)

// Struct/Map serialization
err = json.MarshalToFile("user.json", user)
err = json.UnmarshalFromFile("user.json", &user)

// Write to any io.Writer
err = json.SaveToWriter(writer, data, json.DefaultConfig())

// File iteration (the file is loaded whole; for memory-bounded JSONL
// streaming use StreamJSONLFile)
err = json.ForeachFile("data.json", func(key any, item *json.IterableValue) error {
    fmt.Println(item.GetString("name"))
    return nil
})

err = json.ForeachFileChunked("large.json", 100, func(chunk []*json.IterableValue) error {
    // Process 100 items at a time
    return nil
})

// Processor-based file operations with full config support
processor, _ := json.New(json.DefaultConfig())
defer processor.Close()
jsonStr, err = processor.LoadFromFile("data.json")
err = processor.SaveToFile("output.json", data, json.PrettyConfig())
fmt.Println(jsonStr, err)
```

### JSON Utilities

```go
// Compare two JSON strings.
// The package-level no-config form skips security validation (documented fast
// path); pass a cfg - or use the Processor method - for untrusted input.
equal, _ := json.CompareJSON(json1, json2)

// Union merge (default) - combines all keys
merged, _ := json.MergeJSON(json1, json2)

// Intersection merge - only common keys
cfg := json.DefaultConfig()
cfg.MergeMode = json.MergeIntersection
merged, _ = json.MergeJSON(json1, json2, cfg)

// Difference merge - keys in json1 but not json2
cfg.MergeMode = json.MergeDifference
merged, _ = json.MergeJSON(json1, json2, cfg)

// Merge multiple JSON objects
merged, _ = json.MergeMany([]string{json1, json2, json3})
fmt.Println(equal, merged)
```

---

## Configuration

### Custom Configuration

```go
cfg := json.DefaultConfig() // start from the defaults (a fresh copy each call)

// Cache (enabled by default: 128 entries, 5-minute TTL)
cfg.MaxCacheSize = 256
cfg.CacheTTL = 5 * time.Minute

// Concurrency
cfg.MaxConcurrency = 50

// Processing toggles
cfg.CreatePaths = true  // Set creates missing intermediate paths (default)
cfg.CleanupNulls = true // Delete strips nulls document-wide — every null (pre-existing included) plus ""/[]/{} values (default false)

processor, err := json.New(cfg)
if err != nil {
    // handle configuration error
}
defer processor.Close()

// Use processor methods
result, err := processor.Get(jsonStr, "user.name")
stats := processor.GetStats()
health := processor.GetHealthStatus()
processor.ClearCache()
fmt.Println(result, stats.OperationCount, health.Healthy)
```

### JSONL Configuration

```go
cfg := json.DefaultConfig()

// Input limits (Validate clamps to the ranges shown)
cfg.JSONLMaxLineSize = 4 * 1024 * 1024 // max single-line bytes; default 1MB [1KB, 100MB]
cfg.JSONLMaxMemory = 2 << 30           // cumulative byte budget per streaming
                                        // call (per segment for StreamJSONLFileSegmented);
                                        // default 100MB [10MB, 1TiB]
cfg.JSONLBufferSize = 128 * 1024       // scanner buffer; default 64KB [4KB, 1MB]

// Line handling (blank lines are ALWAYS skipped — no knob needed)
cfg.JSONLSkipComments = false          // skip '#' / '//' lines (default false)
cfg.JSONLContinueOnErr = false         // skip bad lines instead of failing (default false)

// Engines
cfg.JSONLWorkers = 4                   // parallel workers [1, 64]
cfg.JSONLChunkSize = 1000              // StreamJSONLChunked batch size when its
                                       // chunkSize arg is <= 0 [100, 10000]

// Security: opt in to per-line dangerous-pattern + strict UTF-8 scanning
// (size/memory/depth gates always apply). Default false.
cfg.JSONLLineSecurityScan = true
```

### Preset Configurations

```go
// Choose a preset based on your use case:
cfg := json.DefaultConfig()      // balanced defaults
// cfg := json.SecurityConfig()  // for untrusted input
// cfg := json.PrettyConfig()    // for pretty output

processor, err := json.New(cfg)
if err != nil {
    // handle configuration error
}
defer processor.Close()
```

---

## Advanced Features

### Multi-field Extraction

Extract a subset of fields from an object (or from every object in an array) using
comma-separated names inside `{}`. Unlisted fields are dropped; fields that don't
exist are silently skipped. Whitespace around the names is tolerated
(`{a, b, c}` is normalized to `{a,b,c}`).

```go
data := `{
    "address": {
        "city": "Metro City",
        "zip": "12345",
        "country": "Sample Country",
        "street": "1 Main Street"
    }
}`

// Extract only "city" and "zip" into a new object (country and street are dropped)
subset, _ := json.Get(data, "address{city,zip}")
fmt.Println(subset) // map[city:Metro City zip:12345]

// GetObject / GetTyped are the typed getters for the resulting map:
addr := json.GetObject(data, "address{city,zip}")
fmt.Println(addr["city"], addr["zip"]) // Metro City 12345
```

It applies to every element when the target is an array:

```go
arr := `{"users":[
    {"id":1,"name":"Alice","email":"a@x.com"},
    {"id":2,"name":"Bob","email":"b@x.com"}
]}`
names, _ := json.Get(arr, "users{id,name}")
fmt.Println(names) // [map[id:1 name:Alice] map[id:2 name:Bob]]
// as JSON: [{"id":1,"name":"Alice"},{"id":2,"name":"Bob"}]
```

> **Note** — multi-field extraction returns an *object* (`map[string]any`), so prefer
> `Get` / `GetObject`. `GetString` cannot convert containers — it returns the default
> value (or `""`) instead, never a rendering of the map. A single field, `{city}`, is
> different — it returns the raw value (`"Metro City"`), not a wrapped object.

### Iteration

```go
// Basic iteration (error-returning form; the void Foreach drops errors by contract —
// both forms are supported, prefer this one when errors matter)
err := json.ForeachWithError(data, ".", func(key any, item *json.IterableValue) error {
    name := item.GetString("name")
    fmt.Printf("Key: %v, Name: %s\n", key, name)
    return nil
})

// With path
err = json.ForeachWithPath(data, "users", func(key any, item *json.IterableValue) {
    name := item.GetString("name")
    fmt.Printf("Key: %v, Name: %s\n", key, name)
})

// Nested iteration (specify nested field path)
err = json.ForeachNestedWithError(data, func(key any, item *json.IterableValue) error {
    item.ForeachNested("items", func(nestedKey any, nestedItem *json.IterableValue) {
        fmt.Printf("Nested: %v\n", nestedItem.Get("id"))
    })
    return nil
})

// Error-returning callback: return a non-nil error to abort iteration early.
// (For a plain callback use ForeachWithPath; for file input use ForeachFile.)
err = json.ForeachWithError(data, "users", func(key any, item *json.IterableValue) error {
    if item.IsNull("id") {
        log.Printf("warning: missing id at key %v", key)
    }
    return nil
})

// Iterator control (break / continue)
err = json.ForeachWithPathAndControl(data, "users", func(key any, value any) json.IteratorControl {
    if key.(int) > 5 {
        return json.IteratorBreak
    }
    return json.IteratorNormal
})

// Iterate and return the resulting JSON. Mutations made through item.GetData() (a reference
// into a working copy) are reflected in the result.
result, err := json.ForeachReturn(data, func(key any, item *json.IterableValue) {
    // inspect or mutate items
})
fmt.Println(result, err)
```

### Batch Operations

```go
data := `{"user": {"name": "Alice", "age": 28, "temp": "value"}}`

operations := []json.BatchOperation{
    {Type: "get", JSONStr: data, Path: "user.name", ID: "op1"},
    {Type: "set", JSONStr: data, Path: "user.age", Value: 25},
    {Type: "delete", JSONStr: data, Path: "user.temp"},
}
results, err := json.ProcessBatch(operations)
if err != nil {
    // handle batch-level error
}
for _, r := range results {
    fmt.Println(r.ID, r.Result, r.Error)
}
```

### Schema Validation

> **Note**: build schemas with `json.NewSchema(json.SchemaConfig{...})`. The six
> range constraints (`MinLength`, `MaxLength`, `Minimum`, `Maximum`, `MinItems`,
> `MaxItems`) are gated by internal flags that only `NewSchema` sets — a
> hand-written `&json.Schema{...}` literal silently ignores them (see
> docs/QUICK_REFERENCE.md).

```go
minLen, maxLen := 1, 100
zero, maxAge := 0.0, 150.0
schema := json.NewSchema(json.SchemaConfig{
    Type:     "object",
    Required: []string{"name", "email"},
    Properties: map[string]*json.Schema{
        "name":  json.NewSchema(json.SchemaConfig{Type: "string", MinLength: &minLen, MaxLength: &maxLen}),
        "email": json.NewSchema(json.SchemaConfig{Type: "string"}),
        "age":   json.NewSchema(json.SchemaConfig{Type: "integer", Minimum: &zero, Maximum: &maxAge}),
    },
})

validationErrors, err := json.ValidateSchema(jsonStr, schema)
fmt.Printf("%d violations: %v\n", len(validationErrors), err)
```

### PreParse and CompiledPath

```go
processor, _ := json.New(json.DefaultConfig())
defer processor.Close()

// Pre-parse once, query many times (avoids re-parsing)
parsed, _ := processor.PreParse(jsonStr)
name, _ := processor.GetFromParsed(parsed, "user.name")
age, _ := processor.GetFromParsed(parsed, "user.age")
updated, _ := processor.SetFromParsed(parsed, "user.age", 30)
_ = updated // new *ParsedJSON; the original is left unchanged

// Compile a path for fast repeated access
compiled, _ := processor.CompilePath("user.profile.settings.theme")
value, _ := processor.GetCompiled(jsonStr, compiled)
fmt.Println(name, age, value)
```

### Encode Utilities

```go
// EncodeStream - encode slice as JSON array
streamJSON, _ := json.EncodeStream(users, json.PrettyConfig())

// EncodeBatch - encode key-value pairs as JSON object
batchJSON, _ := json.EncodeBatch(pairs, json.DefaultConfig())

// EncodeFields - encode only specific fields (filter sensitive data)
fieldsJSON, _ := json.EncodeFields(user, []string{"id", "name", "email"}, json.DefaultConfig())
fmt.Println(streamJSON, batchJSON, fieldsJSON)
```

### JSONL Processing

```go
// Convert between JSON array and JSONL
jsonlData, _ := json.ToJSONL(records)      // []any -> JSONL bytes
records2, _ := json.ParseJSONL(jsonlData)  // JSONL bytes -> []any

// []any -> JSONL string
jsonlString, _ := json.ToJSONLString(records)

// Stream JSONL from reader
processor, _ := json.New(json.DefaultConfig())
defer processor.Close()
err := processor.StreamJSONL(reader, func(lineNum int, item *json.IterableValue) error {
    fmt.Printf("Line %d: %s\n", lineNum, item.GetString("id"))
    return nil
})

// JSONL writer — wrap *os.File targets in bufio.Writer;
// Write emits one syscall per line and bufio batches them (flush before closing the file)
writer := json.NewJSONLWriter(bufWriter)
_ = writer.Write(record1)
_ = writer.Write(record2)
_ = writer.WriteAll(records)
stats := writer.Stats() // LinesProcessed, BytesWritten

// NDJSON file processing
proc, _ := json.New(json.DefaultConfig())
defer proc.Close()
err = proc.StreamJSONLFile("data.ndjson", func(lineNum int, item *json.IterableValue) error {
    fmt.Printf("Line %d: %v\n", lineNum, item.Get("id")) // item.GetData() for the map
    return nil
})

// Files larger than JSONLMaxMemory: line-aligned segments,
// memory budget per segment, continuous physical line numbers, item.Break() stops all.
err = proc.StreamJSONLFileSegmented("huge.jsonl", func(lineNum int, item *json.IterableValue) error {
    return nil
})

// Untrusted JSONL sources: opt in to per-line dangerous-pattern + UTF-8 scanning
// (see docs/COMPATIBILITY.md, Streaming / JSONL Divergences; document APIs scan by default, stream lines do not)
secCfg := json.DefaultConfig()
secCfg.JSONLLineSecurityScan = true

// JSONL filter, map, reduce (Processor methods exist for each). Each helper reads the reader
// to EOF — use a fresh reader per call.
filtered, _ := json.FilterJSONL(reader, func(item *json.IterableValue) bool {
    return item.GetBool("active")
})
mapped, _ := json.MapJSONL(reader, func(lineNum int, item *json.IterableValue) (any, error) {
    return map[string]any{"id": item.GetString("id")}, nil
})
total, _ := json.ReduceJSONL(reader, 0, func(acc any, item *json.IterableValue) any {
    return acc.(int) + item.GetInt("count")
})

// Additional JSONL utilities
items, _ := json.CollectJSONL(reader) // collect all items
first, found, _ := json.FirstJSONL(reader, func(item *json.IterableValue) bool {
    return item.GetBool("target") // find first matching item
})
err = json.ForeachJSONL(reader, func(lineNum int, item *json.IterableValue) error {
    fmt.Printf("Line %d: %s\n", lineNum, item.GetString("id"))
    return nil
})
fmt.Println(records2, jsonlString, stats, filtered, mapped, total, items, first, found, err)
```

> **Item lifetime**: `*IterableValue` handles from `StreamJSONL` /
> `StreamJSONLParallel` / `FilterJSONL` / `CollectJSONL` / `FirstJSONL` are
> caller-owned and safe to retain after the callback. `StreamJSONLChunked`
> (and `ForeachFileChunked`) recycle items into a pool as soon as the chunk
> callback returns — copy out anything you keep.

### Streaming Iterators

```go
// Stream large JSON arrays without loading into memory
reader := strings.NewReader(largeJSONArray)
iter := json.NewStreamIterator(reader)
for iter.Next() {
    _ = iter.Value() // replace with your processing
}
if err := iter.Err(); err != nil {
    // handle iteration error
}

// Stream JSON objects (key-value pairs) — use a fresh reader;
// the previous iterator consumed the stream
objIter := json.NewStreamObjectIterator(strings.NewReader(largeJSONObject))
for objIter.Next() {
    fmt.Printf("%s -> %v\n", objIter.Key(), objIter.Value())
}

// Batch processing with in-memory data
batchIter := json.NewBatchIterator(items, json.DefaultConfig())
for batchIter.HasNext() {
    batch := batchIter.NextBatch()
    fmt.Printf("processing %d items\n", len(batch))
}
```

### Parallel Processing

```go
// ParallelIterator - parallel processing with worker pool
items := []any{"a", "b", "c", "d"}
iter := json.NewParallelIterator(items)
defer iter.Close()

// Process items in parallel
err := iter.ForEach(func(idx int, item any) error {
    // process each item concurrently
    return nil
})

// Process in batches
err = iter.ForEachBatch(2, func(batchIdx int, batch []any) error {
    // process batch of items
    return nil
})

// Parallel JSONL streaming — the feed goroutine scans and gates each line;
// the per-line DECODE and your callback run on the workers, so decode-heavy input
// scales with the worker count. The callback MUST be safe for concurrent use;
// order across lines is unspecified, line numbers stay correct.
processor, _ := json.New(json.DefaultConfig())
defer processor.Close()
err = processor.StreamJSONLParallel(reader, 4, func(lineNum int, item *json.IterableValue) error {
    // Process item with 4 parallel workers
    return nil
})

// Any-size file + parallel decode in one call (memory budget per segment;
// ctx honored within and between segments)
err = processor.StreamJSONLParallelFileSegmented(ctx, "huge.jsonl", 4, func(lineNum int, item *json.IterableValue) error {
    return nil
})
fmt.Println(err)
```

### Hooks

```go
processor, _ := json.New(json.DefaultConfig())
defer processor.Close()

// Logging hook - takes any type with Info(string, ...any) method
processor.AddHook(json.LoggingHook(slog.Default()))

// Timing hook - takes any type with Record(op string, duration time.Duration) method
// Define your recorder:
//
//	type MetricsRecorder struct{}
//	func (m *MetricsRecorder) Record(op string, d time.Duration) { /* record */ }
//
processor.AddHook(json.TimingHook(&MetricsRecorder{}))

// Validation hook - takes func(jsonStr, path string) error
processor.AddHook(json.ValidationHook(func(jsonStr, path string) error {
    if len(path) > 100 {
        return fmt.Errorf("path too long: %s", path)
    }
    return nil
}))

// Error hook - takes func(ctx json.HookContext, err error) error
processor.AddHook(json.ErrorHook(func(ctx json.HookContext, err error) error {
    log.Printf("operation %s on path %s failed: %v", ctx.Operation, ctx.Path, err)
    return err // return original or transformed error
}))

// Custom hook using HookFunc (methods are on the pointer, so take the address)
processor.AddHook(&json.HookFunc{
    BeforeFn: func(ctx json.HookContext) error {
        fmt.Printf("before: %s %s\n", ctx.Operation, ctx.Path)
        return nil
    },
    AfterFn: func(ctx json.HookContext, result any, err error) (any, error) {
        fmt.Printf("after: %s (err=%v)\n", ctx.Operation, err)
        return result, err
    },
})

// Hooks can also be baked into a Config before creating the processor:
cfg := json.DefaultConfig()
cfg.AddHook(json.LoggingHook(slog.Default()))
hookProcessor, _ := json.New(cfg)
defer hookProcessor.Close()
```

---

## Common Use Cases

### API Response Processing

```go
apiResponse := `{
    "status": "success",
    "data": {
        "users": [{"id": 1, "name": "Alice", "permissions": ["read", "write"]}],
        "pagination": {"total": 25, "page": 1}
    }
}`

// Quick extraction
status := json.GetString(apiResponse, "status")
total := json.GetInt(apiResponse, "data.pagination.total")

// Extract all user names
names, _ := json.Get(apiResponse, "data.users{name}")
// Result: ["Alice"]

// Flatten all permissions
permissions, _ := json.Get(apiResponse, "data.users{flat:permissions}")
// Result: ["read", "write"]

// JSON Pointer access
name, _ := json.Get(apiResponse, "/data/users/0/name")
// Result: "Alice"

fmt.Println(status, total, names, permissions, name)
```

### Configuration Management

```go
config := `{
    "database": {"host": "localhost", "port": 5432},
    "cache": {"enabled": true}
}`

// Type-safe with defaults
dbHost := json.GetString(config, "database.host", "localhost")
dbPort := json.GetInt(config, "database.port", 5432)
cacheEnabled := json.GetBool(config, "cache.enabled", false)

// Dynamic update
updated, _ := json.SetMultiple(config, map[string]any{
    "database.host": "prod-db.example.com",
    "cache.ttl":     3600,
})
fmt.Println(dbHost, dbPort, cacheEnabled)
fmt.Println(updated) // {"cache":{"enabled":true,"ttl":3600},"database":{"host":"prod-db.example.com","port":5432}}
```

### Multi-Source Data Merge

```go
// Merge configs from multiple sources
defaults := `{"timeout": 30, "retries": 3, "debug": false}`
file := `{"timeout": 60, "debug": true}`
env := `{"retries": 5}`

// Union merge (default behavior)
merged, _ := json.MergeMany([]string{defaults, file, env})
fmt.Println(merged) // {"debug":true,"retries":5,"timeout":60}
```

---

## Performance Monitoring

```go
// Package-level monitoring
stats := json.GetStats()
fmt.Printf("Operations: %d\n", stats.OperationCount)
fmt.Printf("Cache Hit Rate: %.2f%%\n", stats.HitRatio*100)

health := json.GetHealthStatus()
fmt.Printf("Health Status: %v\n", health.Healthy)

// Cache management
json.ClearCache()

// Cache warmup - preload paths for faster access
paths := []string{"user.name", "user.age", "user.profile"}
warmup, err := json.WarmupCache(jsonStr, paths)
if err != nil {
    // handle error
}
fmt.Printf("warmed %d/%d paths\n", warmup.Successful, warmup.TotalPaths)

// Processor-level monitoring
processor, _ := json.New(json.DefaultConfig())
defer processor.Close()
stats = processor.GetStats()
health = processor.GetHealthStatus()
processor.ClearCache()
```

### Benchmarks

The library ships with a benchmark suite that compares hot paths — the fast
encoder, path-based `Get`, array slicing, and field extraction — against
`encoding/json`. Run it to measure performance on your own hardware:

```bash
# Full benchmark suite with allocation stats
go test -run='^$' -bench=. -benchmem ./...
```

---

## Migrating from encoding/json

Simply change the import:

```go
// Before
import "encoding/json"

// After
import "github.com/cybergodev/json"
```

All standard functions are available with matching signatures (plus an optional trailing `Config`):
- `json.Marshal()` / `json.Unmarshal()`
- `json.MarshalIndent()`
- `json.NewEncoder()` / `json.NewDecoder()`
- `json.Valid()`
- `json.Compact()` / `json.Indent()` / `json.HTMLEscape()`

Compatible types: `Encoder`, `Decoder`, `Number`, `Token`, `Delim`, `SyntaxError`, `UnmarshalTypeError`, `InvalidUnmarshalError`, `UnsupportedTypeError`, `UnsupportedValueError`, `MarshalerError`.

**Note**: `RawMessage` is not currently re-exported. Use `encoding/json.RawMessage` if needed.

**Security by default — one real behavioral difference**: unlike `encoding/json`, the default configuration validates input. `Unmarshal` rejects documents that exceed `MaxJSONSize` / nesting limits, contain invalid UTF-8, or carry built-in dangerous content patterns (`<script`, `javascript:`, `onerror`, `eval(`, …); `Valid` returns `false` for them. If your payloads legitimately embed such content (HTML fragments, code samples), set `SkipValidation: true` (skips the content/UTF-8/path scans — the size and depth baseline limits still apply) or `DisableDefaultPatterns: true` (keep size/depth limits and drop the default content patterns — the critical prototype-pollution trio stays enforced).

See [Compatibility Guide](docs/COMPATIBILITY.md) for full details.

---

## Security Configuration

```go
// For handling untrusted JSON input
secureConfig := json.SecurityConfig()
// Compared to DefaultConfig:
// - MaxJSONSize capped at 10 MB (default: 100 MB)
// - Nesting depth capped at 30 (default: 200)
// - MaxObjectKeys / MaxArrayElements capped at 5,000 (default: 100,000)
// - FullSecurityScan: full-payload pattern scan instead of sampled sections
// - Cache tuned for repeated validation: 256 entries / 3-minute TTL

processor, _ := json.New(secureConfig)
defer processor.Close()
```

### Security Utilities

```go
// Register a custom dangerous pattern. Patterns are matched as case-insensitive substrings (not
// regexes) and take effect globally, including for already-created processors.
json.RegisterDangerousPattern(json.DangerousPattern{
    Pattern: "DROP TABLE",
    Name:    "sql-drop-table",
    Level:   json.PatternLevelCritical,
})

// List registered custom patterns (built-in patterns are not included)
patterns := json.ListDangerousPatterns()

// Safe error reporting (no internal details leaked)
_, err := json.Get(`{"ok":true}`, "missing.path")
safeMsg := json.SafeError(err)

// Redact sensitive paths in logs
redacted := json.RedactedPath("user.password")
fmt.Println(len(patterns), safeMsg, redacted)
```

### Error Handling

```go
_, err := json.Get(`not json`, ".") // any error returned by this package

// Sentinel errors for programmatic checks (full list: docs/API_REFERENCE.md → Error Types)
errors.Is(err, json.ErrInvalidJSON)
errors.Is(err, json.ErrPathNotFound)
errors.Is(err, json.ErrTypeMismatch)
errors.Is(err, json.ErrInvalidPath)
errors.Is(err, json.ErrProcessorClosed)
errors.Is(err, json.ErrSizeLimit)
errors.Is(err, json.ErrDepthLimit)
errors.Is(err, json.ErrConcurrencyLimit)
errors.Is(err, json.ErrRateLimit)
errors.Is(err, json.ErrSecurityViolation)
errors.Is(err, json.ErrDuplicateKey)

// Structured error with context
var jsonErr *json.JsonsError
if errors.As(err, &jsonErr) {
    fmt.Printf("op=%s path=%s: %s\n", jsonErr.Op, jsonErr.Path, jsonErr.Message)
}
```

See the [Error Types](docs/API_REFERENCE.md#error-types) section for the full error-variable reference, and the [Security Guide](docs/SECURITY.md) for detailed security best practices.

---

## Example Code

| File | Description |
|------|-------------|
| [1_basic_usage](examples/1_basic_usage/main.go) | Core operations |
| [2_advanced_features](examples/2_advanced_features/main.go) | Complex paths, nested extraction |
| [3_production_ready](examples/3_production_ready/main.go) | Thread-safe patterns |
| [4_error_handling](examples/4_error_handling/main.go) | Error handling patterns |
| [5_encoding_options](examples/5_encoding_options/main.go) | Encoding configuration |
| [6_validation](examples/6_validation/main.go) | Schema validation |
| [7_type_conversion](examples/7_type_conversion/main.go) | Type conversion, Result[T] |
| [8_helper_functions](examples/8_helper_functions/main.go) | Helper utilities |
| [9_iterator_functions](examples/9_iterator_functions/main.go) | Iteration patterns |
| [10_file_operations](examples/10_file_operations/main.go) | File I/O |
| [11_with_defaults](examples/11_with_defaults/main.go) | Default value handling |
| [12_advanced_delete](examples/12_advanced_delete/main.go) | Delete operations |
| [13_batch_operations](examples/13_batch_operations/main.go) | Batch processing and caching |
| [14_streaming_iterators](examples/14_streaming_iterators/main.go) | Streaming iterators |
| [15_jsonl_processing](examples/15_jsonl_processing/main.go) | JSONL format processing |
| [16_hooks_and_security](examples/16_hooks_and_security/main.go) | Hooks (AddHook + Config.Hooks), security |
| [17_advanced_patterns](examples/17_advanced_patterns/main.go) | PreParse, CompiledPath, package-level helpers |

```bash
# Run individual examples (build tag required)
go run -tags=example ./examples/1_basic_usage
go run -tags=example ./examples/2_advanced_features

# Compile-check all examples at once (same gate CI runs)
go vet -tags example ./examples/...
```

---

## Documentation

- **[API Reference](docs/API_REFERENCE.md)** - Complete API documentation
- **[Security Guide](docs/SECURITY.md)** - Security best practices
- **[Quick Reference](docs/QUICK_REFERENCE.md)** - Common patterns at a glance
- **[Compatibility](docs/COMPATIBILITY.md)** - encoding/json compatibility details
- **[Migration Guide](docs/MIGRATION.md)** - pre-refactor → current API mapping, deprecated symbols, phased plan
- **[pkg.go.dev](https://pkg.go.dev/github.com/cybergodev/json)** - GoDoc

---

## License

MIT License - See [LICENSE](LICENSE) file for details.
