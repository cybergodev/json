# cybergodev/json

[![Go Version](https://img.shields.io/badge/Go-1.26+-00ADD8.svg)](https://golang.org)
[![GoDoc](https://pkg.go.dev/badge/github.com/cybergodev/json.svg)](https://pkg.go.dev/github.com/cybergodev/json)
[![MIT License](https://img.shields.io/badge/License-MIT-green.svg)](https://opensource.org/licenses/MIT)
![Thread Safe](https://img.shields.io/badge/Thread_Safe-Yes-brightgreen.svg)
[![Security](https://img.shields.io/badge/Security-Hardened-red.svg)](docs/SECURITY.md)

> 一个线程安全的 Go JSON 库：`encoding/json` 兼容签名、基于路径的访问、流式处理，
> 默认开启输入校验（见[兼容性说明](docs/COMPATIBILITY.md#security-hardening-differences)）。

**[English Documentation](README.md)** | **[www.cybergo.dev/json](https://www.cybergo.dev/json)**

---

## 目录

- [为什么选择 cybergodev/json](#为什么选择-cybergodevjson)
- [特性](#特性)
- [安装](#安装)
- [快速开始](#快速开始)
- [路径语法参考](#路径语法参考)
- [核心 API](#核心-api)
  - [数据获取](#数据获取) · [解析](#解析) · [数据修改](#数据修改)
  - [编码与格式化](#编码与格式化) · [文件操作](#文件操作) · [JSON 工具](#json-工具)
- [配置](#配置)
- [高级功能](#高级功能)
- [常见用例](#常见用例)
- [性能监控](#性能监控)
- [从 encoding/json 迁移](#从-encodingjson-迁移)
- [安全配置](#安全配置)
- [示例代码](#示例代码)
- [文档](#文档)
- [许可证](#许可证)

---

## 为什么选择 cybergodev/json

| 功能 | encoding/json | cybergodev/json |
|------|---------------|-----------------|
| 路径访问 | 手动解析 | `json.Get(data, "users[0].name")` |
| 负索引 | - | `items[-1]` 获取最后一个元素 |
| 扁平化嵌套数组 | - | `users{flat:tags}` |
| JSON Pointer (RFC 6901) | - | `/users/0/name` |
| 类型安全默认值 | - | `GetString(data, "path", "default")` |
| 大文件流式处理 | - | 内置流式处理器 |
| 内存池 | - | 热路径使用 `sync.Pool` |
| 路径/结果缓存 | - | 带 TTL 的 LRU 缓存（默认开启） |
| 批量操作 | - | `ProcessBatch()` 批量处理 |
| 直接替换兼容 | 原生 | 相同签名（可选配置扩展）；[默认安全加固](docs/COMPATIBILITY.md) |

---

## 特性

- **直接替换兼容** - 所有 `encoding/json` 函数签名支持，可选的末尾配置参数；[默认安全校验](docs/COMPATIBILITY.md#security-hardening-differences) 会拒绝 `encoding/json` 接受的部分文档（超大、超深、非法 UTF-8、含危险内容模式）
- **路径操作** - 点号语法、数组切片、字段提取、JSON Pointer (RFC 6901)
- **类型安全** - `GetTyped[T]` 泛型、带默认值的类型化获取器、`AccessResult` 类型转换
- **流式处理** - 文件迭代、流式迭代器、JSONL/NDJSON 处理、并行 worker
- **可配置** - 56 个字段的 `Config`，附预设（`DefaultConfig`、`SecurityConfig`、`PrettyConfig`）、Schema 验证、合并模式、钩子
- **可观测** - 线程安全的处理器，附带统计、健康检查与缓存预热

---

## 安装

```bash
go get github.com/cybergodev/json
```

**要求**: Go 1.26 或更高版本（以 `go.mod` 为准）。处理**不受信输入**的场景请使用 **Go 1.27.5 或更高版本**——旧补丁版本上可经由本库触达一个标准库工具链公告（GO-2026-7038，见[安全指南](docs/SECURITY.md#stdlib-toolchain-advisory)）。

**导入**:

```go
import "github.com/cybergodev/json"
```

---

## 快速开始

```go
package main

import (
    "fmt"
    "github.com/cybergodev/json"
)

func main() {
    data := `{"user": {"name": "Alice", "age": 28, "tags": ["premium", "verified"]}}`

    // 简单字段访问（直接返回值，无 error）
    name := json.GetString(data, "user.name")
    fmt.Println(name) // "Alice"

    // 类型安全获取（泛型）
    age := json.GetTyped[int](data, "user.age", 0)
    fmt.Println(age) // 28

    // 带默认值（路径不存在时不会 panic）
    email := json.GetTyped[string](data, "user.email", "unknown@example.com")
    fmt.Println(email) // "unknown@example.com"

    // 负索引（最后一个元素）
    lastTag, _ := json.Get(data, "user.tags[-1]")
    fmt.Println(lastTag) // "verified"

    // 修改数据
    updated, _ := json.Set(data, "user.age", 29)
    newAge := json.GetInt(updated, "user.age")
    fmt.Println(newAge) // 29

    // encoding/json 兼容签名
    bytes, _ := json.Marshal(map[string]any{"status": "ok"})
    fmt.Println(string(bytes)) // {"status":"ok"}
}
```

---

## 路径语法参考

| 语法 | 描述 | 示例 |
|------|------|------|
| `.property` | 访问属性 | `user.name` -> "Alice" |
| `[n]` | 数组索引 | `items[0]` -> 第一个元素 |
| `[-n]` | 负索引（从末尾） | `items[-1]` -> 最后一个元素 |
| `[start:end]` | 数组切片 | `items[1:3]` -> 第1-2个元素 |
| `[start:end:step]` | 带步长的切片 | `items[::2]` -> 每隔一个元素 |
| `[+]` | 追加到数组（**仅 Set**） | `items[+]` -> 追加位置 |
| `{field}` | 提取所有元素的字段 | `users{name}` -> ["Alice", "Bob"] |
| `{flat:field}` | 扁平化嵌套数组 | `users{flat:tags}` -> 合并所有标签 |
| `{f1,f2,...}` | 多字段提取（子集对象） | `address{city,zip}` -> `{"city":...,"zip":...}` |
| `/pointer` | JSON Pointer (RFC 6901) | `/users/0/name` -> "Alice" |

---

## 核心 API

操作有两种等价形式：包级别函数和 `Processor` 方法。多数包级别形式接受可选的
末尾 `Config` 参数用于单次调用配置（类型化获取器改为接受默认值；
`RegisterDangerousPattern` 等少数工具函数不接受）。

### 数据获取

```go
// 基础获取器 — 直接返回值，支持可选默认值。
// 路径不存在或类型不匹配时：返回零值，或使用提供的默认值
json.Get(data, "user.name")            // (any, error)
json.GetString(data, "user.name")      // string
json.GetInt(data, "user.age")          // int
json.GetFloat(data, "user.score")      // float64
json.GetBool(data, "user.active")      // bool
json.GetArray(data, "user.tags")       // []any
json.GetObject(data, "user.profile")   // map[string]any

// 类型安全的泛型获取
json.GetTyped[string](data, "user.name", "default")
json.GetTyped[[]int](data, "numbers", nil)
json.GetTyped[User](data, "user", User{})      // 自定义结构体

// 带默认值
json.GetString(data, "user.name", "Anonymous")
json.GetInt(data, "user.age", 0)
json.GetBool(data, "user.active", false)
json.GetFloat(data, "user.score", 0.0)
json.GetTyped[[]any](data, "user.tags", []any{})

// 安全访问，返回结果类型（带类型转换）
result := json.SafeGet(data, "user.age")
if result.Ok() {
    age, _ := result.AsInt()
    fmt.Println(age)
}

// 批量获取
results, err := json.GetMultiple(data, []string{"user.name", "user.age"})
if err != nil {
    // 处理错误
}
fmt.Println(results["user.name"])

// 带上下文的获取（支持超时/取消）
value, err := json.GetWithContext(ctx, data, "user.name")
fmt.Println(value, err)
```

### 解析

```go
// 解析 JSON 为 any（使用默认处理器）
data, err := json.ParseAny(jsonStr)
if err != nil {
    // 处理错误
}

// 解析 JSON 到类型化目标
var user User
if err := json.Parse(jsonStr, &user); err != nil {
    // 处理错误
}
fmt.Println(user, data)

// 使用配置
data, _ = json.ParseAny(jsonStr, json.SecurityConfig())
```

### 数据修改

```go
// 基础设置 — 成功返回修改后的JSON，失败返回原始数据和错误
result, err := json.Set(data, "user.name", "Bob")

// 默认配置会自动创建缺失的中间路径（DefaultConfig 设置了 CreatePaths: true）：
result, err = json.Set(data, "user.profile.level", "gold")

// 若要求路径必须已存在，可在该次调用中关闭自动创建：
_, err = json.Set(data, "user.profile.level", "gold", json.Config{CreatePaths: false})
// -> 报错包含：property 'profile' not found

// SetCreate 强制开启路径创建，不受配置影响：
result, err = json.SetCreate(data, "user.profile.level", "gold")

// 追加到数组
result, err = json.Set(data, "user.tags[+]", "new-tag")

// 批量设置
result, err = json.SetMultiple(data, map[string]any{
    "user.name": "Bob",
    "user.age":  30,
})

// 批量设置并自动创建路径
result, err = json.SetMultipleCreate(data, map[string]any{
    "user.profile.level": "gold",
    "user.profile.badge": "star",
})

// 删除
result, err = json.Delete(data, "user.temp")

// 删除并清理残留的 null 与空数组
result, err = json.DeleteClean(data, "user.temp")

fmt.Println(result, err)
```

### 编码与格式化

```go
// 标准编码（典型值输出字节兼容）
b, _ := json.Marshal(data)
err := json.Unmarshal(b, &target) // 直接替换签名
if err != nil {
    // 处理错误
}
prettyBytes, _ := json.MarshalIndent(data, "", "  ")

// 快速格式化 JSON 字符串
pretty, _ := json.Prettify(jsonStr)

// 使用 encoding/json 兼容的 Buffer API 压缩
var buf bytes.Buffer
if err := json.Compact(&buf, []byte(jsonStr)); err != nil {
    // 处理错误
}

// 或使用 string-in/string-out 形式（直接压缩 JSON 字符串）
compact, _ := json.CompactString(jsonStr)

// Encode 是规范的字符串编码函数
cfg := json.DefaultConfig()
cfg.Pretty = true
cfg.SortKeys = true
encoded, _ := json.Encode(data, cfg)

// 预设配置 / 快速美化编码
encoded, _ = json.Encode(data, json.PrettyConfig())
encoded, _ = json.EncodePretty(data)

// 带配置验证
valid, err := json.ValidWithConfig(jsonStr, json.SecurityConfig())
fmt.Println(string(prettyBytes), pretty, compact, encoded, valid, err)
```

### 文件操作

```go
// 加载和保存（包级别函数）
jsonStr, err := json.LoadFromFile("data.json")
if err != nil {
    // 处理错误
}
if err := json.SaveToFile("output.json", data, json.PrettyConfig()); err != nil {
    // 处理错误
}

// 从 Reader 加载（带大小限制）
jsonStr, err = json.LoadFromReader(reader)

// 结构体/Map 序列化
err = json.MarshalToFile("user.json", user)
err = json.UnmarshalFromFile("user.json", &user)

// 写入任意 io.Writer
err = json.SaveToWriter(writer, data, json.DefaultConfig())

// 文件迭代（文件整体加载后遍历；内存受限的 JSONL 流式处理请用 StreamJSONLFile）
err = json.ForeachFile("data.json", func(key any, item *json.IterableValue) error {
    fmt.Println(item.GetString("name"))
    return nil
})

err = json.ForeachFileChunked("large.json", 100, func(chunk []*json.IterableValue) error {
    // 每次处理 100 个元素
    return nil
})

// 基于 Processor 的文件操作，支持完整配置
processor, _ := json.New(json.DefaultConfig())
defer processor.Close()
jsonStr, err = processor.LoadFromFile("data.json")
err = processor.SaveToFile("output.json", data, json.PrettyConfig())
fmt.Println(jsonStr, err)
```

### JSON 工具

```go
// 比较两个 JSON 字符串。
// 包级别无配置形式会跳过安全校验（文档化的快速路径）；
// 处理不受信任的输入时，请传入 cfg 或改用 Processor 方法。
equal, _ := json.CompareJSON(json1, json2)

// 并集合并（默认）— 合并所有键
merged, _ := json.MergeJSON(json1, json2)

// 交集合并 — 仅保留共有键
cfg := json.DefaultConfig()
cfg.MergeMode = json.MergeIntersection
merged, _ = json.MergeJSON(json1, json2, cfg)

// 差集合并 — 仅保留 json1 中有而 json2 中没有的键
cfg.MergeMode = json.MergeDifference
merged, _ = json.MergeJSON(json1, json2, cfg)

// 合并多个 JSON 对象
merged, _ = json.MergeMany([]string{json1, json2, json3})
fmt.Println(equal, merged)
```

---

## 配置

### 自定义配置

```go
cfg := json.DefaultConfig() // 从默认值开始（每次调用返回新副本）

// 缓存（默认开启：128 个条目、5 分钟 TTL）
cfg.MaxCacheSize = 256
cfg.CacheTTL = 5 * time.Minute

// 并发
cfg.MaxConcurrency = 50

// 处理开关
cfg.CreatePaths = true  // Set 自动创建缺失中间路径（默认开启）
cfg.CleanupNulls = true // Delete 后全文档清理 null——包括既有 null 与 ""/[]/{} 值（默认关闭）

processor, err := json.New(cfg)
if err != nil {
    // 处理配置错误
}
defer processor.Close()

// 使用处理器方法
result, err := processor.Get(jsonStr, "user.name")
stats := processor.GetStats()
health := processor.GetHealthStatus()
processor.ClearCache()
fmt.Println(result, stats.OperationCount, health.Healthy)
```

### JSONL 配置

```go
cfg := json.DefaultConfig()

// 输入限制（Validate 按所示区间钳制）
cfg.JSONLMaxLineSize = 4 * 1024 * 1024 // 单行最大字节；默认 1MB [1KB, 100MB]
cfg.JSONLMaxMemory = 2 << 30           // 单次流式调用的累积字节预算
                                        // （StreamJSONLFileSegmented 按段计）；
                                        // 默认 100MB [10MB, 1TiB]
cfg.JSONLBufferSize = 128 * 1024       // 扫描器缓冲；默认 64KB [4KB, 1MB]

// 行处理（纯空白行恒被跳过，无需配置）
cfg.JSONLSkipComments = false          // 跳过 '#' / '//' 行（默认关）
cfg.JSONLContinueOnErr = false         // 坏行跳过而非失败（默认关）

// 引擎
cfg.JSONLWorkers = 4                   // 并行 worker 数 [1, 64]
cfg.JSONLChunkSize = 1000              // StreamJSONLChunked 的 chunkSize 实参
                                       // <= 0 时的批大小 [100, 10000]

// 安全：为逐行危险模式 + 严格 UTF-8 扫描显式开启（尺寸/内存/深度门恒生效）。
// 默认关。
cfg.JSONLLineSecurityScan = true
```

### 预设配置

```go
// 根据使用场景选择预设：
cfg := json.DefaultConfig()      // 平衡的默认配置
// cfg := json.SecurityConfig()  // 用于不受信任的输入
// cfg := json.PrettyConfig()    // 用于美化输出

processor, err := json.New(cfg)
if err != nil {
    // 处理配置错误
}
defer processor.Close()
```

---

## 高级功能

### 多字段提取

使用 `{}` 内的逗号分隔字段名，从对象（或数组中的每个对象）中提取字段子集。
未列出的字段会被丢弃，不存在的字段会被静默跳过；字段名两侧的空格会被容忍
（`{a, b, c}` 会被规范化为 `{a,b,c}`）。

```go
data := `{
    "address": {
        "city": "Metro City",
        "zip": "12345",
        "country": "Sample Country",
        "street": "1 Main Street"
    }
}`

// 仅提取 "city" 和 "zip" 生成新对象（country 和 street 被丢弃）
subset, _ := json.Get(data, "address{city,zip}")
fmt.Println(subset) // map[city:Metro City zip:12345]

// GetObject / GetTyped 是结果 map 对应的类型化获取器：
addr := json.GetObject(data, "address{city,zip}")
fmt.Println(addr["city"], addr["zip"]) // Metro City 12345
```

当目标为数组时，会对每个元素应用提取：

```go
arr := `{"users":[
    {"id":1,"name":"Alice","email":"a@x.com"},
    {"id":2,"name":"Bob","email":"b@x.com"}
]}`
names, _ := json.Get(arr, "users{id,name}")
fmt.Println(names) // [map[id:1 name:Alice] map[id:2 name:Bob]]
// 对应 JSON：[{"id":1,"name":"Alice"},{"id":2,"name":"Bob"}]
```

> **注意** —— 多字段提取返回的是*对象*（`map[string]any`），因此请优先使用
> `Get` / `GetObject`。`GetString` 无法转换容器 —— 它返回默认值（或 `""`），
> 绝不会返回映射的格式化渲染。单字段 `{city}` 则不同 —— 它返回原始值
> （`"Metro City"`），而非包装后的对象。

### 数据迭代

```go
// 基础迭代（返回 error 的形式；void 的 Foreach 按契约丢弃错误——两种形式均受支持，
// 需要错误时优先使用此形式）
err := json.ForeachWithError(data, ".", func(key any, item *json.IterableValue) error {
    name := item.GetString("name")
    fmt.Printf("键: %v, 名称: %s\n", key, name)
    return nil
})

// 带路径迭代
err = json.ForeachWithPath(data, "users", func(key any, item *json.IterableValue) {
    name := item.GetString("name")
    fmt.Printf("键: %v, 名称: %s\n", key, name)
})

// 嵌套迭代（指定嵌套字段路径）
err = json.ForeachNestedWithError(data, func(key any, item *json.IterableValue) error {
    item.ForeachNested("items", func(nestedKey any, nestedItem *json.IterableValue) {
        fmt.Printf("嵌套: %v\n", nestedItem.Get("id"))
    })
    return nil
})

// 返回 error 的回调：返回非 nil 的 error 可提前终止迭代。
// （普通回调请用 ForeachWithPath；基于文件输入请用 ForeachFile。）
err = json.ForeachWithError(data, "users", func(key any, item *json.IterableValue) error {
    if item.IsNull("id") {
        log.Printf("警告: 键 %v 缺少 id", key)
    }
    return nil
})

// 迭代器控制（break / continue）
err = json.ForeachWithPathAndControl(data, "users", func(key any, value any) json.IteratorControl {
    if key.(int) > 5 {
        return json.IteratorBreak
    }
    return json.IteratorNormal
})

// 迭代并返回结果 JSON。通过 item.GetData()（工作副本的引用）所做的修改会反映在返回结果中。
result, err := json.ForeachReturn(data, func(key any, item *json.IterableValue) {
    // 检查或修改元素
})
fmt.Println(result, err)
```

### 批量操作

```go
data := `{"user": {"name": "Alice", "age": 28, "temp": "value"}}`

operations := []json.BatchOperation{
    {Type: "get", JSONStr: data, Path: "user.name", ID: "op1"},
    {Type: "set", JSONStr: data, Path: "user.age", Value: 25},
    {Type: "delete", JSONStr: data, Path: "user.temp"},
}
results, err := json.ProcessBatch(operations)
if err != nil {
    // 处理批次级错误
}
for _, r := range results {
    fmt.Println(r.ID, r.Result, r.Error)
}
```

### Schema 验证

> **注意**：请使用 `json.NewSchema(json.SchemaConfig{...})` 构建 Schema。
> 六个范围约束（`MinLength`、`MaxLength`、`Minimum`、`Maximum`、`MinItems`、
> `MaxItems`）由只有 `NewSchema` 会设置的内部标志控制 —— 手写字面量
> `&json.Schema{...}` 会静默忽略它们（见 docs/QUICK_REFERENCE.md）。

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
fmt.Printf("%d 处违规: %v\n", len(validationErrors), err)
```

### PreParse 与 CompiledPath

```go
processor, _ := json.New(json.DefaultConfig())
defer processor.Close()

// 一次解析，多次查询（避免重复解析）
parsed, _ := processor.PreParse(jsonStr)
name, _ := processor.GetFromParsed(parsed, "user.name")
age, _ := processor.GetFromParsed(parsed, "user.age")
updated, _ := processor.SetFromParsed(parsed, "user.age", 30)
_ = updated // 新的 *ParsedJSON；原对象保持不变

// 编译路径，用于快速重复访问
compiled, _ := processor.CompilePath("user.profile.settings.theme")
value, _ := processor.GetCompiled(jsonStr, compiled)
fmt.Println(name, age, value)
```

### 编码工具

```go
// EncodeStream - 将切片编码为 JSON 数组
streamJSON, _ := json.EncodeStream(users, json.PrettyConfig())

// EncodeBatch - 将键值对编码为 JSON 对象
batchJSON, _ := json.EncodeBatch(pairs, json.DefaultConfig())

// EncodeFields - 只编码指定字段（过滤敏感数据）
fieldsJSON, _ := json.EncodeFields(user, []string{"id", "name", "email"}, json.DefaultConfig())
fmt.Println(streamJSON, batchJSON, fieldsJSON)
```

### JSONL 处理

```go
// JSON 数组与 JSONL 格式互转
jsonlData, _ := json.ToJSONL(records)      // []any -> JSONL 字节
records2, _ := json.ParseJSONL(jsonlData)  // JSONL 字节 -> []any

// []any -> JSONL 字符串
jsonlString, _ := json.ToJSONLString(records)

// 从 Reader 流式处理 JSONL
processor, _ := json.New(json.DefaultConfig())
defer processor.Close()
err := processor.StreamJSONL(reader, func(lineNum int, item *json.IterableValue) error {
    fmt.Printf("第 %d 行: %s\n", lineNum, item.GetString("id"))
    return nil
})

// JSONL 写入器 —— 目标为 *os.File 时请外包 bufio.Writer；
// Write 每行一次 syscall，bufio 可合并（关闭文件前 flush）
writer := json.NewJSONLWriter(bufWriter)
_ = writer.Write(record1)
_ = writer.Write(record2)
_ = writer.WriteAll(records)
stats := writer.Stats() // LinesProcessed, BytesWritten

// NDJSON 文件处理（StreamJSONLFile）
proc, _ := json.New(json.DefaultConfig())
defer proc.Close()
err = proc.StreamJSONLFile("data.ndjson", func(lineNum int, item *json.IterableValue) error {
    fmt.Printf("第 %d 行: %v\n", lineNum, item.Get("id")) // item.GetData() 取整个 map
    return nil
})

// 超过 JSONLMaxMemory 的文件：按行对齐分段，内存预算按段生效，
// 行号为连续物理行号，item.Break() 终止整个流
err = proc.StreamJSONLFileSegmented("huge.jsonl", func(lineNum int, item *json.IterableValue) error {
    return nil
})

// 不受信任的 JSONL 源：显式开启逐行危险模式 + UTF-8 扫描。
// （见 docs/COMPATIBILITY.md 的 Streaming / JSONL Divergences 一节；文档入口默认扫描，流式行默认不扫）
secCfg := json.DefaultConfig()
secCfg.JSONLLineSecurityScan = true

// JSONL 过滤、映射、归约（也作为包级别函数提供，Processor 方法同样存在）。
// 每个函数都会把 reader 读到 EOF — 每次调用请使用新的 reader。
filtered, _ := json.FilterJSONL(reader, func(item *json.IterableValue) bool {
    return item.GetBool("active")
})
mapped, _ := json.MapJSONL(reader, func(lineNum int, item *json.IterableValue) (any, error) {
    return map[string]any{"id": item.GetString("id")}, nil
})
total, _ := json.ReduceJSONL(reader, 0, func(acc any, item *json.IterableValue) any {
    return acc.(int) + item.GetInt("count")
})

// 更多 JSONL 工具函数
items, _ := json.CollectJSONL(reader) // 收集所有元素
first, found, _ := json.FirstJSONL(reader, func(item *json.IterableValue) bool {
    return item.GetBool("target") // 查找第一个匹配的元素
})
err = json.ForeachJSONL(reader, func(lineNum int, item *json.IterableValue) error {
    fmt.Printf("第 %d 行: %s\n", lineNum, item.GetString("id"))
    return nil
})
fmt.Println(records2, jsonlString, stats, filtered, mapped, total, items, first, found, err)
```

> **item 生命周期**：`StreamJSONL` / `StreamJSONLParallel` / `FilterJSONL` /
> `CollectJSONL` / `FirstJSONL` 交给回调的 `*IterableValue` 归调用者所有，
> 回调返回后保留是安全的。`StreamJSONLChunked`（及 `ForeachFileChunked`）
> 会在块回调返回后立即将 item 回收进池——需要保留的数据请在回调内拷出。

### 流式迭代器

```go
// 流式处理大型 JSON 数组（无需全部加载到内存）
reader := strings.NewReader(largeJSONArray)
iter := json.NewStreamIterator(reader)
for iter.Next() {
    _ = iter.Value() // 替换为你的处理逻辑
}
if err := iter.Err(); err != nil {
    // 处理迭代错误
}

// 流式处理 JSON 对象（键值对）—— 请使用新的 reader；上一个迭代器已耗尽流
objIter := json.NewStreamObjectIterator(strings.NewReader(largeJSONObject))
for objIter.Next() {
    fmt.Printf("%s -> %v\n", objIter.Key(), objIter.Value())
}

// 批量处理（使用内存中的数据）
batchIter := json.NewBatchIterator(items, json.DefaultConfig())
for batchIter.HasNext() {
    batch := batchIter.NextBatch()
    fmt.Printf("处理 %d 个元素\n", len(batch))
}
```

### 并行处理

```go
// ParallelIterator - 使用 worker 池并行处理
items := []any{"a", "b", "c", "d"}
iter := json.NewParallelIterator(items)
defer iter.Close()

// 并行处理每个元素
err := iter.ForEach(func(idx int, item any) error {
    // 并发处理每个元素
    return nil
})

// 批量并行处理
err = iter.ForEachBatch(2, func(batchIdx int, batch []any) error {
    // 处理一批元素
    return nil
})

// 并行 JSONL 流处理 —— feed 协程负责扫描与门控；每行解码与回调在 worker 上执行，
// 解码密集型输入随 worker 数扩展。回调必须并发安全；跨行顺序未指定，行号保持正确
processor, _ := json.New(json.DefaultConfig())
defer processor.Close()
err = processor.StreamJSONLParallel(reader, 4, func(lineNum int, item *json.IterableValue) error {
    // 使用 4 个并行 worker 处理
    return nil
})

// 任意大小文件 + 并行解码一次调用完成（内存预算按段；ctx 在段内与段间均被尊重）
err = processor.StreamJSONLParallelFileSegmented(ctx, "huge.jsonl", 4, func(lineNum int, item *json.IterableValue) error {
    return nil
})
fmt.Println(err)
```

### 钩子（Hooks）

```go
processor, _ := json.New(json.DefaultConfig())
defer processor.Close()

// 日志钩子 — 接受带有 Info(string, ...any) 方法的任意类型
processor.AddHook(json.LoggingHook(slog.Default()))

// 计时钩子 — 接受带有 Record(op string, duration time.Duration) 方法的类型。
// 定义你的记录器：
//
//	type MetricsRecorder struct{}
//	func (m *MetricsRecorder) Record(op string, d time.Duration) { /* 记录 */ }
//
processor.AddHook(json.TimingHook(&MetricsRecorder{}))

// 验证钩子 — 接受 func(jsonStr, path string) error
processor.AddHook(json.ValidationHook(func(jsonStr, path string) error {
    if len(path) > 100 {
        return fmt.Errorf("路径过长: %s", path)
    }
    return nil
}))

// 错误钩子 — 接受 func(ctx json.HookContext, err error) error
processor.AddHook(json.ErrorHook(func(ctx json.HookContext, err error) error {
    log.Printf("操作 %s 在路径 %s 失败: %v", ctx.Operation, ctx.Path, err)
    return err // 返回原始或转换后的错误
}))

// 使用 HookFunc 自定义钩子（方法定义在指针上，需取地址）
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

// 钩子也可以在创建处理器之前写入 Config：
cfg := json.DefaultConfig()
cfg.AddHook(json.LoggingHook(slog.Default()))
hookProcessor, _ := json.New(cfg)
defer hookProcessor.Close()
```

---

## 常见用例

### API 响应处理

```go
apiResponse := `{
    "status": "success",
    "data": {
        "users": [{"id": 1, "name": "Alice", "permissions": ["read", "write"]}],
        "pagination": {"total": 25, "page": 1}
    }
}`

// 快速提取
status := json.GetString(apiResponse, "status")
total := json.GetInt(apiResponse, "data.pagination.total")

// 提取所有用户名
names, _ := json.Get(apiResponse, "data.users{name}")
// 结果：["Alice"]

// 扁平化所有权限
permissions, _ := json.Get(apiResponse, "data.users{flat:permissions}")
// 结果：["read", "write"]

// JSON Pointer 访问
name, _ := json.Get(apiResponse, "/data/users/0/name")
// 结果："Alice"

fmt.Println(status, total, names, permissions, name)
```

### 配置管理

```go
config := `{
    "database": {"host": "localhost", "port": 5432},
    "cache": {"enabled": true}
}`

// 类型安全带默认值
dbHost := json.GetString(config, "database.host", "localhost")
dbPort := json.GetInt(config, "database.port", 5432)
cacheEnabled := json.GetBool(config, "cache.enabled", false)

// 动态更新
updated, _ := json.SetMultiple(config, map[string]any{
    "database.host": "prod-db.example.com",
    "cache.ttl":     3600,
})
fmt.Println(dbHost, dbPort, cacheEnabled)
fmt.Println(updated) // {"cache":{"enabled":true,"ttl":3600},"database":{"host":"prod-db.example.com","port":5432}}
```

### 多源数据合并

```go
// 合并来自多个来源的配置
defaults := `{"timeout": 30, "retries": 3, "debug": false}`
file := `{"timeout": 60, "debug": true}`
env := `{"retries": 5}`

// 并集合并（默认行为）
merged, _ := json.MergeMany([]string{defaults, file, env})
fmt.Println(merged) // {"debug":true,"retries":5,"timeout":60}
```

---

## 性能监控

```go
// 包级别监控
stats := json.GetStats()
fmt.Printf("操作数: %d\n", stats.OperationCount)
fmt.Printf("缓存命中率: %.2f%%\n", stats.HitRatio*100)

health := json.GetHealthStatus()
fmt.Printf("健康状态: %v\n", health.Healthy)

// 缓存管理
json.ClearCache()

// 缓存预热 — 预加载路径以加速后续访问
paths := []string{"user.name", "user.age", "user.profile"}
warmup, err := json.WarmupCache(jsonStr, paths)
if err != nil {
    // 处理错误
}
fmt.Printf("已预热 %d/%d 个路径\n", warmup.Successful, warmup.TotalPaths)

// Processor 级别监控
processor, _ := json.New(json.DefaultConfig())
defer processor.Close()
stats = processor.GetStats()
health = processor.GetHealthStatus()
processor.ClearCache()
```

### 基准测试

本库内置了一套基准测试套件，将热路径（快速编码器、基于路径的 `Get`、
数组切片、字段提取）与 `encoding/json` 进行对比。运行它可在你的硬件上
实测性能：

```bash
# 完整基准测试套件（含内存分配统计）
go test -run='^$' -bench=. -benchmem ./...
```

---

## 从 encoding/json 迁移

只需修改导入：

```go
// 之前
import "encoding/json"

// 之后
import "github.com/cybergodev/json"
```

所有标准函数签名一致（多一个可选的末尾 `Config` 参数）：
- `json.Marshal()` / `json.Unmarshal()`
- `json.MarshalIndent()`
- `json.NewEncoder()` / `json.NewDecoder()`
- `json.Valid()`
- `json.Compact()` / `json.Indent()` / `json.HTMLEscape()`

兼容类型：`Encoder`、`Decoder`、`Number`、`Token`、`Delim`、`SyntaxError`、`UnmarshalTypeError`、`InvalidUnmarshalError`、`UnsupportedTypeError`、`UnsupportedValueError`、`MarshalerError`。

**注意**：`RawMessage` 目前未重新导出。如需使用，请直接使用 `encoding/json.RawMessage`。

**默认安全加固——一处真实行为差异**：与 `encoding/json` 不同，默认配置会对输入做校验。`Unmarshal` 会拒绝超过 `MaxJSONSize` / 嵌套深度限制、包含非法 UTF-8 或携带内置危险内容模式（`<script`、`javascript:`、`onerror`、`eval(` 等）的文档；`Valid` 对它们返回 `false`。若你的数据合法地包含此类内容（HTML 片段、代码示例），请设置 `SkipValidation: true`（跳过内容/UTF-8/路径扫描——尺寸与深度的底线限制仍然生效）或 `DisableDefaultPatterns: true`（保留大小/深度限制、关闭默认内容模式——临界原型污染三元组仍然强制执行）。

详见 [兼容性指南](docs/COMPATIBILITY.md)。

---

## 安全配置

```go
// 用于处理不受信任的 JSON 输入
secureConfig := json.SecurityConfig()
// 相比 DefaultConfig：
// - MaxJSONSize 上限 10 MB（默认 100 MB）
// - 嵌套深度上限 30（默认 200）
// - MaxObjectKeys / MaxArrayElements 上限 5,000（默认 100,000）
// - FullSecurityScan: 对完整载荷做模式扫描，而非分段采样
// - 缓存为重复校验调优：256 条目 / 3 分钟 TTL

processor, _ := json.New(secureConfig)
defer processor.Close()
```

### 安全工具

```go
// 注册自定义危险模式。
// 模式按大小写不敏感的子串匹配（不是正则），全局生效，
// 对已创建的处理器同样有效。
json.RegisterDangerousPattern(json.DangerousPattern{
    Pattern: "DROP TABLE",
    Name:    "sql-drop-table",
    Level:   json.PatternLevelCritical,
})

// 列出已注册的自定义模式（不含内置模式）
patterns := json.ListDangerousPatterns()

// 安全错误报告（不泄露内部细节）
_, err := json.Get(`{"ok":true}`, "missing.path")
safeMsg := json.SafeError(err)

// 日志中脱敏敏感路径
redacted := json.RedactedPath("user.password")
fmt.Println(len(patterns), safeMsg, redacted)
```

### 错误处理

```go
_, err := json.Get(`not json`, ".") // 本库返回的任意错误

// 哨兵错误，用于程序化判断（完整清单见 docs/API_REFERENCE.md → Error Types）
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

// 带上下文的结构化错误
var jsonErr *json.JsonsError
if errors.As(err, &jsonErr) {
    fmt.Printf("操作=%s 路径=%s: %s\n", jsonErr.Op, jsonErr.Path, jsonErr.Message)
}
```

完整的错误变量参考见 [Error Types](docs/API_REFERENCE.md#error-types) 一节，安全最佳实践见[安全指南](docs/SECURITY.md)。

---

## 示例代码

| 文件 | 描述 |
|------|------|
| [1_basic_usage](examples/1_basic_usage/main.go) | 核心操作 |
| [2_advanced_features](examples/2_advanced_features/main.go) | 复杂路径、嵌套提取 |
| [3_production_ready](examples/3_production_ready/main.go) | 线程安全模式 |
| [4_error_handling](examples/4_error_handling/main.go) | 错误处理模式 |
| [5_encoding_options](examples/5_encoding_options/main.go) | 编码配置 |
| [6_validation](examples/6_validation/main.go) | Schema 验证 |
| [7_type_conversion](examples/7_type_conversion/main.go) | 类型转换、Result[T] |
| [8_helper_functions](examples/8_helper_functions/main.go) | 辅助工具 |
| [9_iterator_functions](examples/9_iterator_functions/main.go) | 迭代模式 |
| [10_file_operations](examples/10_file_operations/main.go) | 文件 I/O |
| [11_with_defaults](examples/11_with_defaults/main.go) | 默认值处理 |
| [12_advanced_delete](examples/12_advanced_delete/main.go) | 删除操作 |
| [13_batch_operations](examples/13_batch_operations/main.go) | 批量处理与缓存 |
| [14_streaming_iterators](examples/14_streaming_iterators/main.go) | 流式迭代器 |
| [15_jsonl_processing](examples/15_jsonl_processing/main.go) | JSONL 格式处理 |
| [16_hooks_and_security](examples/16_hooks_and_security/main.go) | 钩子（AddHook + Config.Hooks）与安全模式 |
| [17_advanced_patterns](examples/17_advanced_patterns/main.go) | PreParse、CompiledPath、包级别辅助函数 |

```bash
# 运行单个示例（需要 build tag）
go run -tags=example ./examples/1_basic_usage
go run -tags=example ./examples/2_advanced_features

# 一次性编译检查全部示例（与 CI 门禁一致）
go vet -tags example ./examples/...
```

---

## 文档

- **[API 参考](docs/API_REFERENCE.md)** - 完整 API 文档
- **[安全指南](docs/SECURITY.md)** - 安全最佳实践
- **[快速参考](docs/QUICK_REFERENCE.md)** - 常用模式速查
- **[兼容性](docs/COMPATIBILITY.md)** - encoding/json 兼容性详情
- **[迁移指南](docs/MIGRATION.md)** - 重构前 → 当前 API 映射、废弃符号、分阶段计划
- **[pkg.go.dev](https://pkg.go.dev/github.com/cybergodev/json)** - GoDoc

---

## 许可证

MIT License - 详见 [LICENSE](LICENSE) 文件。
