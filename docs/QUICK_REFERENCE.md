# Quick Reference Guide

> Quick reference guide for cybergodev/json library - Common features at a glance

---

## 📦 Installation

```bash
go get github.com/cybergodev/json
```

---

## 🚀 Basic Usage

### Import Library

```go
import "github.com/cybergodev/json"
```

---

## 📖 Data Retrieval (Get)

### Basic Type Retrieval

```go
// Get any type
value, err := json.Get(data, "path")

// Get string (with default value)
str := json.GetString(data, "user.name", "unknown")

// Get integer (with default value)
num := json.GetInt(data, "user.age", 0)

// Get boolean (with default value)
flag := json.GetBool(data, "user.active", false)

// Get float (with default value)
price := json.GetFloat(data, "product.price", 0.0)

// Get array (with default value)
arr := json.GetArray(data, "items", nil)

// Get object
obj := json.GetObject(data, "user.profile")
```

### Retrieval with Default Values

```go
// Recommended: Use GetTyped[T] for type-safe defaults
name := json.GetTyped[string](data, "user.name", "Anonymous")
age := json.GetTyped[int](data, "user.age", 0)
active := json.GetTyped[bool](data, "user.active", false)
price := json.GetTyped[float64](data, "product.price", 0.0)
tags := json.GetTyped[[]any](data, "user.tags", []any{})
settings := json.GetTyped[map[string]any](data, "settings", map[string]any{})
```

### Type-Safe Retrieval (Generics)

```go
// Get string (with optional default)
name := json.GetTyped[string](data, "user.name")

// Get integer slice
numbers := json.GetTyped[[]int](data, "scores")

// Get custom type (with default)
users := json.GetTyped[[]User](data, "users", []User{})
```

### Batch Retrieval

```go
paths := []string{"user.name", "user.age", "user.email"}
results, err := json.GetMultiple(data, paths)
// Note: if ANY path is missing, err is non-nil (ErrPathNotFound) but the map
// still contains the values for the paths that succeeded.

// Access results
name := results["user.name"]
age := results["user.age"]
```

---

## ✏️ Data Modification (Set)

### Basic Setting

```go
// Set single value
result, err := json.Set(data, "user.name", "Alice")

// Auto-create paths using Config (CreatePaths is already true by default;
// SetCreate/SetMultipleCreate are convenience variants that force it on —
// they still accept an optional Config)
cfg := json.DefaultConfig()
cfg.CreatePaths = true
result, err = json.Set(data, "user.profile.city", "NYC", cfg)
```

### Batch Setting

```go
updates := map[string]any{
    "user.name": "Bob",
    "user.age":  30,
    "user.active": true,
}
result, err := json.SetMultiple(data, updates)

// Batch setting with auto-create paths
cfg := json.DefaultConfig()
cfg.CreatePaths = true
result, err = json.SetMultiple(data, updates, cfg)
```

### Set with Explicit Create

```go
// SetCreate auto-creates missing intermediate OBJECT paths (ErrPathNotFound never occurs)
result, err := json.SetCreate(data, "app.settings.theme", "dark")

// Missing intermediate ARRAYS with an out-of-range index are NOT auto-created
// (mid-path array extension is rejected). Append elements with Set + [+]:
result, err = json.Set(data, "users[+]", map[string]any{"profile": map[string]any{"name": "Alice"}})
```

---

## 🗑️ Data Deletion (Delete)

```go
// Delete field
result, err := json.Delete(data, "user.temp")

// Delete and strip null/empty values from the resulting document
// (note: plain Delete already removes the target cleanly; CleanupNulls
// additionally removes EVERY null in the document (pre-existing included)
// plus empty strings "" and empty containers [] / {}, including
// values unrelated to the deleted path)
cfg := json.DefaultConfig()
cfg.CleanupNulls = true
result, err = json.Delete(data, "user.temp", cfg)

// DeleteClean = Delete + CleanupNulls + CompactArrays
// (null values and empty arrays removed from the result)
result, err = json.DeleteClean(data, "user.temp")
```

---

## 📦 Encoding & Parsing

```go
// Marshal / Unmarshal — encoding/json-compatible entry points
b, err := json.Marshal(value)

var obj map[string]any
err = json.Unmarshal(b, &obj)

// Indented output
b, err = json.MarshalIndent(value, "", "  ")

// Encode returns a string
s, err := json.Encode(value)

// Parse decodes into a target
err = json.Parse(jsonString, &obj)

// Pretty-print / compact
pretty, err := json.Prettify(jsonString)
compact, err := json.CompactString(jsonString)

// Compare / merge
equal, err := json.CompareJSON(json1, json2)
merged, err := json.MergeJSON(json1, json2)
```

---

## 🔄 Data Iteration (Foreach)

### Basic Iteration (Read-only)

```go
// ForeachWithError surfaces errors (the void Foreach drops them by contract —
// both forms are supported; "." iterates the root, matching Foreach's behavior)
err := json.ForeachWithError(data, ".", func(key any, item *json.IterableValue) error {
    name := item.GetString("name")
    age := item.GetInt("age")
    fmt.Printf("Key: %v, Name: %s, Age: %d\n", key, name, age)
    return nil
})
```

### Path Iteration (Read-only)

```go
json.ForeachWithPath(data, "users", func(key any, user *json.IterableValue) {
    name := user.GetString("name")
    fmt.Printf("User %v: %s\n", key, name)
})
```

### Iterate and Modify

```go
// Note: ForeachReturn returns a re-encoded string that reflects mutations made via the callback's
// *IterableValue (e.g. modifying a map/slice obtained from item.GetData()). For explicit
// path-based edits, json.Set() is also available. Collect paths that need
// modification during iteration
var pathsToUpdate []string
json.ForeachWithPath(data, "users", func(key any, item *json.IterableValue) {
    if item.GetString("status") == "inactive" {
        pathsToUpdate = append(pathsToUpdate, fmt.Sprintf("users[%d].status", key))
    }
})

// Apply modifications using json.Set
result := data
cfg := json.DefaultConfig()
for _, path := range pathsToUpdate {
    result, _ = json.Set(result, path, "active", cfg)
}
```

### Nested Iteration (Read-only)

```go
// Recursively iterate through all nested levels (ForeachNestedWithError —
// the void ForeachNested drops errors by contract; both forms are supported)
err := json.ForeachNestedWithError(data, func(key any, item *json.IterableValue) error {
    fmt.Printf("Key: %v, Value: %v\n", key, item.Get(""))
    return nil
})
```

### Iteration with Flow Control

```go
// For early termination, return item.Break() from any error-returning callback —
// memory-based (ForeachWithError / ForeachNestedWithError), file-based, and JSONL
// streams all support clean stopping
processor, err := json.New()
if err != nil {
    log.Fatal(err)
}
defer processor.Close()

err = processor.ForeachFile("data.json", func(key any, item *json.IterableValue) error {
    if item.GetInt("id") == targetId {
        return item.Break() // Stop iteration
    }
    return nil // Continue
})
```

### Iteration with Path Tracking

```go
// Use ForeachWithPathAndIterator for automatic path tracking
err := json.ForeachWithPathAndIterator(data, "users", func(key any, item *json.IterableValue, currentPath string) json.IteratorControl {
    name := item.GetString("name")
    fmt.Printf("User at %s: %s\n", currentPath, name)
    return json.IteratorContinue // continue (a distinct constant, dispatched like IteratorNormal)
    // return json.IteratorBreak   // stop iteration early
})

// Or use manual path tracking with ForeachWithPath
basePath := "data.users"
json.ForeachWithPath(data, basePath, func(key any, item *json.IterableValue) {
    currentPath := fmt.Sprintf("%s[%v]", basePath, key)
    name := item.GetString("name")
    fmt.Printf("User at %s: %s\n", currentPath, name)
})
```

### Complete Foreach Functions List

| Function | Description | Use Case |
|----------|-------------|----------|
| `Foreach(data, callback)` | Basic iteration *(drops errors by contract; use `ForeachWithError` to surface them)* | Simple read-only traversal |
| `ForeachNested(data, callback)` | Recursive iteration *(drops errors by contract; use `ForeachNestedWithError` to surface them)* | All nested levels |
| `ForeachWithPath(data, path, callback)` | Path-specific iteration | Specific JSON subset |
| `ForeachWithPathAndControl(data, path, callback)` | With flow control | Early termination |
| `ForeachWithPathAndIterator(data, path, callback)` | With path tracking | Path-aware iteration |
| `ForeachReturn(data, callback)` | Returns re-encoded string reflecting mutations | Iteration with in-place edits |
| `ForeachWithError(data, path, callback)` | Error-returning callback | Error-aware iteration |
| `ForeachNestedWithError(data, callback)` | Recursive with errors | Nested error-aware iteration |
| `ForeachFile(path, callback)` | File-based iteration | Large file processing |
| `ForeachFileWithPath(path, jsonPath, callback)` | File + path iteration | File subset processing |
| `ForeachFileChunked(path, chunkSize, callback)` | Chunked file iteration | Memory-efficient file processing |
| `ForeachFileNested(path, callback)` | Nested file iteration | Nested file traversal |
| `ForeachJSONL(reader, callback)` | JSONL stream iteration | JSONL/NDJSON processing |

**Note:** ForeachReturn deep-copies the data, runs the callback, and returns a re-encoded string that reflects any mutations made through the callback's *IterableValue. For explicit path-based modifications, use `json.Set()`.

---

## 🎯 Path Expressions

### Basic Syntax

| Syntax         | Description     | Example              | Result              |
|----------------|-----------------|----------------------|---------------------|
| `.`            | Property access | `user.name`          | Get user's name     |
| `[n]`          | Array index     | `users[0]`           | First user          |
| `[-n]`         | Negative index  | `users[-1]`          | Last user           |
| `[start:end]`  | Array slice     | `users[1:3]`         | Users at index 1-2  |
| `[::step]`     | Step slice      | `numbers[::2]`       | Every other element |
| `*` / `[*]`    | Wildcard        | `users[*].name`      | All user names      |
| `{field}`      | Batch extract   | `users{name}`        | All user names      |
| `{f1,f2}`      | Multi-field extract | `users{id,name}` | Array of `{id, name}` maps |
| `{flat:field}` | Flatten extract | `users{flat:skills}` | All skills (flat)   |

Also supported: JSON Pointer style (`/user/name`), escaped literals (`user\.name`), and `[+]` append segments on `Set` (see the API Reference for details). **Not supported:** recursive descent (`..` is rejected as a path-traversal attempt) and quoted keys (`user["name"]` — use `user.name`).

### Path Examples

Note: `Get` returns the decoded Go value (`map[string]any`, `[]any`, `string`, `float64`, ...) — not JSON text. The `Result:` comments below show the conceptual selected value.

```go
data := `{
  "users": [
    {"name": "Alice", "skills": ["Go", "Python"]},
    {"name": "Bob", "skills": ["Java", "React"]}
  ]
}`

// Get first user
json.Get(data, "users[0]")
// Result: {"name": "Alice", "skills": ["Go", "Python"]}

// Get last user
json.Get(data, "users[-1]")
// Result: {"name": "Bob", "skills": ["Java", "React"]}

// Get all user names
json.Get(data, "users{name}")
// Result: ["Alice", "Bob"]

// Get all skills (flattened)
json.Get(data, "users{flat:skills}")
// Result: ["Go", "Python", "Java", "React"]
```

---

## 📁 File Operations

### Read Files

```go
// Load from file
data, err := json.LoadFromFile("config.json")

// Load from Reader (package-level function, no processor needed)
file, _ := os.Open("data.json")
defer file.Close()
data, err = json.LoadFromReader(file) // note: reads the reader to EOF — readers are single-use

// Or via Processor (open a FRESH reader — the one above is already drained)
file2, _ := os.Open("data.json")
defer file2.Close()
processor, err := json.New()
if err != nil {
    log.Fatal(err)
}
defer processor.Close()
data, err = processor.LoadFromReader(file2)
```

### Write Files

```go
// Save to file (pretty format)
cfg := json.DefaultConfig()
cfg.Pretty = true
err := json.SaveToFile("output.json", data, cfg)

// Save to file (compact format)
err = json.SaveToFile("output.json", data, json.DefaultConfig())

// Save to Writer (package-level function, no processor needed)
var buffer bytes.Buffer
cfg = json.DefaultConfig()
cfg.Pretty = true
err = json.SaveToWriter(&buffer, data, cfg)

// Or via Processor
err = processor.SaveToWriter(&buffer, data, cfg)
```

---

## ⚙️ Configuration

### Create Processor

```go
// Use default configuration
processor, err := json.New()
if err != nil {
    log.Fatal(err)
}
defer processor.Close()

// Use predefined configurations
processor, err = json.New(json.DefaultConfig())    // Same as json.New()
processor, err = json.New(json.SecurityConfig())   // For untrusted input
processor, err = json.New(json.PrettyConfig())     // For pretty output
```

### Custom Configuration

```go
// Start with defaults and modify as needed
config := json.DefaultConfig()
config.EnableCache = true              // Already true by default; shown for clarity
config.MaxCacheSize = 256              // Default is 128; raise for read-heavy workloads
config.CacheTTL = 10 * time.Minute     // Default is 5 minutes
config.MaxJSONSize = 50 * 1024 * 1024  // Default is 100MB; tighten to your payload size
// NOTE: path length/depth are enforced by fixed internal limits
// (5,000 chars / 100 segments) — no Config knob adjusts them.
config.CreatePaths = true              // Already true by default; lets Set create missing keys
config.CleanupNulls = true             // Default is false; when true, Delete output contains no nulls at all — every null (pre-existing included) plus ""/[]/{} values are removed document-wide
processor, err := json.New(config)
if err != nil {
    log.Fatal(err)
}
defer processor.Close()

// Security configuration for untrusted input
secureCfg := json.SecurityConfig()  // Pre-configured for security
var result map[string]any
err = json.Parse(untrustedInput, &result, secureCfg)

// For operation-specific settings (without creating processor)
cfg := json.DefaultConfig()
cfg.CreatePaths = true
updated, err := json.Set(data, "new.nested.path", "value", cfg)
```

### Common Configuration Patterns

```go
// Pattern 1: Auto-create paths for Set operations
cfg := json.DefaultConfig()
cfg.CreatePaths = true
result, err := json.Set(data, "new.path", value, cfg)

// Pattern 2: Delete and strip all nulls from the document
cfg = json.DefaultConfig()
cfg.CleanupNulls = true
result, err = json.Delete(data, "path", cfg)

// Pattern 3: Pretty output for encoding
cfg = json.DefaultConfig()
cfg.Pretty = true
cfg.Indent = "  "
result, err = json.Encode(data, cfg)

// Pattern 4: Compact output (top-level null fields dropped; nulls inside
// nested arrays are kept)
cfg = json.DefaultConfig()
cfg.IncludeNulls = false
result, err = json.Encode(data, cfg)
```

### Performance Monitoring

```go
// Get statistics
stats := processor.GetStats()
fmt.Printf("Operations: %d\n", stats.OperationCount)
fmt.Printf("Cache hit ratio: %.2f%%\n", stats.HitRatio*100)

// Get health status
health := processor.GetHealthStatus()
fmt.Printf("Health status: %v\n", health.Healthy)
```

---

## 🛡️ Data Validation

### JSON Schema Validation

```go
// NOTE: length/range constraints (MinLength, MaxLength, Minimum, Maximum,
// MinItems, MaxItems, MultipleOf) are enforced only when the schema is built
// with NewSchema — a struct literal cannot set the internal
// "constraint present" flags, so such constraints are silently skipped.
minLen, maxLen := 1, 100
zero, maxAge := 0.0, 150.0
schema := json.NewSchema(json.SchemaConfig{
    Type: "object",
    Properties: map[string]*json.Schema{
        "name":  json.NewSchema(json.SchemaConfig{Type: "string", MinLength: &minLen, MaxLength: &maxLen}),
        "age":   json.NewSchema(json.SchemaConfig{Type: "number", Minimum: &zero, Maximum: &maxAge}),
        "email": json.NewSchema(json.SchemaConfig{Type: "string", Format: "email"}),
    },
    Required: []string{"name", "age"},
})

processor, err := json.New(json.DefaultConfig())
if err != nil {
    log.Fatal(err)
}
defer processor.Close()

validationErrors, err := processor.ValidateSchema(data, schema)

// Check validation errors
for _, verr := range validationErrors {
    fmt.Printf("Error at %s: %s\n", verr.Path, verr.Message)
}
```

### Basic Validation

```go
// Validate JSON
if json.Valid([]byte(jsonStr)) {
    fmt.Println("Valid JSON")
}

// Note: isValidJSON is unexported (internal).
// Use json.Valid([]byte(jsonStr)) for public JSON validation.
// Path operations validate paths internally before execution.
// To pre-check a path without executing it, use json.CompilePath(path):
// malformed paths report ErrInvalidPath. (CompilePath parses a superset of
// Get's syntax, so some accepted paths can still fail at execution time.)
```

---

## ❌ Error Handling

### Recommended Patterns

```go
// 1. Use Get for error handling
result, err := json.Get(data, "user.name")
if err != nil {
    log.Printf("Get failed: %v", err)
    return err
}
name := result.(string)

// 2. Use default values (recommended: GetTyped[T])
name = json.GetTyped[string](data, "user.name", "Anonymous")
age := json.GetTyped[int](data, "user.age", 0)

// 3. Type checking
if errors.Is(err, json.ErrTypeMismatch) {
    // Handle type mismatch
}

// 4. Check specific error types
var jsonsErr *json.JsonsError
if errors.As(err, &jsonsErr) {
    fmt.Printf("Operation: %s, Path: %s\n", jsonsErr.Op, jsonsErr.Path)
}

// 5. Type-safe result handling (construct manually with Value and Exists)
res := json.Result[string]{Value: "hello", Exists: true}
if res.Ok() {
    fmt.Println(res.Value)
}
value := res.UnwrapOr("default")
```

### Set Operations Safety Guarantee

```go
// Success: Returns modified data
result, err := json.Set(data, "user.name", "Alice")
if err == nil {
    // result is modified JSON
}

// Failure: Returns original data (data never corrupted)
result, err = json.Set(data, "invalid[path", "value")
if err != nil {
    // result still contains valid original data
}
```

---

## 💡 Tips

### Performance Optimization
- ✅ Use caching for repeated queries (enabled by default)
- ✅ Batch operations are better than multiple single operations
- ✅ Configure size limits appropriately for your use case
- ✅ Use streaming processors for large JSON files
- ✅ Use `SkipValidation` option for trusted input only

### Best Practices
- ✅ Use type-safe GetTyped methods for compile-time checking
- ✅ Use default values for potentially missing fields
- ✅ Enable validation in production (enabled by default)
- ✅ Use defer processor.Close() to release resources
- ✅ Use SecurityConfig() for untrusted input

### Common Pitfalls
- ⚠️ Note the difference between null and missing fields
- ⚠️ Array indices start at 0
- ⚠️ Negative indices start at -1 (last element)
- ⚠️ ForeachWithPath is read-only, cannot modify data
- ⚠️ Set operations return original data on failure

### Type Conversion Utilities

> **Note:** These type conversion functions are unexported (internal). Use `GetTyped[T]`, `GetString`, `GetInt`, etc. for type-safe access.

```go
// Use typed Get functions instead:
str := json.GetString(data, "user.name", "default")
num := json.GetInt(data, "user.age", 0)
flag := json.GetBool(data, "user.active", false)
price := json.GetFloat(data, "product.price", 0.0)

// Or use SafeGet with AccessResult methods:
result := json.SafeGet(data, "user.age")
age, err := result.AsInt()
```

---

## 🔄 JSONL (JSON Lines) Support

```go
// Parse JSONL data
jsonlData := `{"name":"Alice","age":25}
{"name":"Bob","age":30}
{"name":"Carol","age":28}`
results, err := json.ParseJSONL([]byte(jsonlData))

// Type-safe streaming
type User struct {
    Name string `json:"name"`
    Age  int    `json:"age"`
}
users, err := json.StreamLinesInto[User](reader, func(lineNum int, user User) error {
    fmt.Printf("User: %s, Age: %d\n", user.Name, user.Age)
    return nil
})

// Files larger than JSONLMaxMemory: line-aligned segments, budget per segment
err = json.StreamJSONLFileSegmented("huge.jsonl", func(lineNum int, item *json.IterableValue) error {
    return nil
})

// Same, with parallel per-line decoding (callback must be concurrency-safe)
err = json.StreamJSONLParallelFileSegmented(ctx, "huge.jsonl", 4, func(lineNum int, item *json.IterableValue) error {
    return nil
})

// Untrusted streams: UTF-8 is rejected per line by default (SkipValidation opts out);
// opt in to the per-line dangerous-pattern scan
cfg := json.DefaultConfig()
cfg.JSONLLineSecurityScan = true
err = json.StreamJSONL(reader, func(lineNum int, item *json.IterableValue) error {
    return nil
}, cfg)

// Write JSONL output (wrap *os.File targets in bufio.Writer to batch syscalls)
writer := json.NewJSONLWriter(outputWriter)
err = writer.Write(map[string]any{"event": "login", "user": "alice"})
if err != nil {
    log.Fatal(err)
}

// Convert slice to JSONL
data := []any{
    map[string]any{"id": 1, "name": "Alice"},
    map[string]any{"id": 2, "name": "Bob"},
}
jsonlBytes, err := json.ToJSONL(data)
```

---

**Quick start, efficient development!** 🚀

