# GEN-003-1 GoDoc 注释规范化审查报告

- 日期：2026-12-02
- 对象：`github.com/cybergodev/json`（root 包）+ `internal` 包全部导出符号
- 范围界定：非测试 `.go` 文件（`examples/`、`dev_test/` 为 main 包，无导出符号，不在库文档范围）
- 范围修正（2026-12-02）：**注释配备类改进项仅针对公开导出符号**（root 包）。`internal/` 对外不可导入、pkg.go.dev 不展示，其缺失注释仅作记录，不列入改进清单
- 方法：AST 全量扫描（覆盖率/首词前缀/错误条件/长度/代号/CJK 量化）+ 全部导出符号注释逐条人工阅读
- 本报告为审查交付物；未改动任何代码

---

## 一、核查项结论

| # | 核查项 | 结论 | 摘要 |
|---|--------|------|------|
| 1 | 全部导出符号均配备注释 | ⚠️ 部分 | 公开导出符号（root 637 个）中 **16 个无注释**（全部为结构体字段）；internal 另有 68 个无注释字段/常量——非公共 API，按范围修正仅作记录，不列入改进清单 |
| 2 | 注释格式符合 GoDoc 标准 | ⚠️ 部分 | 两包均有合规包注释（`Package json` / `Package internal` 开头）；符号注释首词合规率 ~97%（23 处偏差均为常量组共享组注释，符合惯例）；发现 **1 处示例块缩进损坏**（`FilterJSONL`） |
| 3 | 示例可编译、清晰、易上手 | ⚠️ 部分 | root 包 777 行缩进式示例，主体正确；1 处损坏、9 处吞错示范（`processor, _ := json.New()`）；全库 **0 个编译期校验的 `Example_test.go` 函数**（示例均不受工具链检查） |
| 4 | 措辞简洁专业、剔除冗余 | ❌ 未达标 | **~800 行公共注释携带内部审计代号**（D-002/AD-002/P-001/GEN-001/R8/M5…），153 个符号注释 ≥60 词（最长 175 词），大量历史变更叙事残留 |
| 5 | 清理历史遗留问题记录 | ❌ 未达标 | 见第四节 A/B/C 类：审计代号、变更叙事、FIX 标签、中文残留、"no production caller" 记录 |
| 6 | 优化臃肿注释 | ⚠️ 部分 | `doc.go` 168 行中约 60 行为文件级组织映射（维护成本高、必然腐化）；`Errors: same conditions as X` 后又完整重列的冗余模式多处 |

## 二、量化概览

### 2.1 符号覆盖

| 包 | 导出符号 | 无注释 | 备注 |
|----|---------|--------|------|
| json (root) | 637 | 16 | 全部为字段：`ConfigWarning`×4、`JsonsError`×4、`Config.CacheResults`、`SyntaxError.Offset`、`UnmarshalTypeError`×6 |
| internal | 320 | 68 | 字段 54 + 常量 14（`CacheKey`、`CacheStats`、`Metrics`、`PathSegment`、`InternStats`、`constants.go`、`hash.go`、`path.go` 段类型常量等） |
| 合计 | 886 | 84 | 种类分布：func 196 / method 278 / type 77 / field 247 / const 59 / var 19 / ifacemethod 10 |

> 口径说明：配备注释的改进对象为 **root 包 637 个公开导出符号**（缺 16 个字段注释）。internal 包的 320 个符号不可被外部导入，godoc 仅维护者可见，其 68 个缺失注释不属于本轮改进范围。

### 2.2 历史审计代号污染（核心问题）

注释行中携带内部审计任务代号（对库使用者无意义，pkg.go.dev 全部公开可见）：

| 范围 | 携带代号的注释行 |
|------|-----------------|
| root 包（公共文档） | **~800 行**（D-00x 家族 416 行 + AD/P/SP/GEN/SEC/SSP 家族 386 行，少量同行重复计数） |
| internal 包 | 140 行 |

代号家族：`D-002`（451 次）、`D-005`（43）、`D-006`（31）、`AD-002`、`P-001`、`P-002`、`SP-001r2`、`GEN-001`（61）、`SEC-003`（35）、`SSP-002`、`R6`/`R8`/`R11`、`M/m`/`C`/`E` 数字子项。

root 包重度文件（携带 D-002 的行数）：`encoding.go` 41、`security.go` 30、`processor_streamjsonl.go` 29、`types.go` 24、`operation_set.go` 22、`file.go` 19、`processor_get.go` 18、`processor_set.go` 16、`helpers.go` 16、`path.go` 14。

### 2.3 注释语言不一致（CJK 残留）

非测试文件共 **21 行**含中文，位于 12 个文件：

- `internal/hash.go`（10 行）：`HashStringIdentity` 整段中文文档
- `internal/helpers.go`（1 行）
- root 包 10 行 / 10 文件：`json.go` 2、`operation_array.go`、`path.go`、`processor_cache.go` 3、`processor_delete.go`、`processor_get.go` 2、`processor_iterate.go`、`processor_set.go`、`processor_stats.go` 4、`processor_streamjsonl.go` 5（多为 "AD-002 P3 回查" 标签）

### 2.4 其他量化

- 注释 ≥60 词的符号：**153 个**（root + internal）；最长：`internal SortedEntries` 175 词、`IterableValue.Release` 172 词、`Processor.PreParse` 168 词
- 变更叙事残留（Previously/historically/formerly/no longer/kept for…）标记的符号：49 个
- "no production caller — retained for tests/future use" 类披露：约 20 个符号（internal 为主）
- `Deprecated:` 标注：格式统一良好，但普遍夹带审计代号（"per D-005 the module stays on v1.x"、"（AD-002 M15）"、"（D-002/R8 M2）"）

## 三、做得好的部分（保持不动）

1. **root 包文档骨架质量高**：函数/方法注释统一"名称开头 + 一句话职责 + Errors 节（哨兵错误枚举）+ Example 缩进块"，这套范式应作为改写模板，而不是推倒重来。
2. **错误条件文档化完整**：`Get`/`Set`/`Marshal`/`Compact` 等对 `ErrInvalidJSON`/`ErrPathNotFound`/`ErrSizeLimit`… 的枚举准确且带触发条件。
3. **废弃 API 处理规范**：`Deprecated:` 独立段落 + 替代方案 + 迁移示例（`NDJSONProcessor` → `StreamJSONL` 全示例）。
4. **关键契约披露有价值**：`Config.CacheSharedResults` 的 do-not-mutate 契约、`StreamJSONLChunked` 的 item 生命周期、`HookContext.Config` 的指针有效期——内容必须保留，只需剥离代号标签。
5. **包注释格式合规**，`# 标题` 分节用法正确。

## 四、问题详解与改写示例

### A. 审计代号剥离（改动量最大，机械性强）

代号一律删除，保留其后的**当前契约描述**。

```go
// Before (api.go, Set):
A root path ("", ".", or the JSON Pointer root "/") replaces the entire
document with value (GEN-001).

// After:
A root path ("", ".", or the JSON Pointer root "/") replaces the entire
document with value.
```

```go
// Before (types.go, Schema.MinLength):
CAUTION (AD-002 M14): NOT enforced when the Schema is built as a struct
literal — the enforcement is gated by an internal has* flag that only
NewSchema sets. Use NewSchema(SchemaConfig{... MinLength: &n ...}).

// After:
CAUTION: NOT enforced when the Schema value is built as a struct literal —
enforcement is gated by an internal flag that only NewSchema sets. Build
with NewSchema(SchemaConfig{... MinLength: &n ...}).
```

```go
// Before (encoding.go, Processor.ClearCache):
ClearCache clears all cached data. No-op on a nil Processor (SEC-003: every
exported method must be nil-receiver safe — the checkClosed funnel covers the
rest of the API, this method bypasses it).

// After:
ClearCache clears all cached data. No-op on a nil Processor.
```

```go
// Before (Deprecated 条目通用模式, encoding.go EncodeWithConfig 等):
Deprecated: EncodeWithConfig is functionally identical to Encode — the name
predates Encode accepting an optional trailing Config. Use Encode(value, cfg)
(or PrettyConfig()/SecurityConfig() presets). EncodeWithConfig will not be
removed within v1 (per D-005 the module stays on v1.x).

// After:
Deprecated: EncodeWithConfig is functionally identical to Encode; use
Encode(value, cfg) (or the PrettyConfig()/SecurityConfig() presets).
It will not be removed within v1.
```

```go
// Before (iterator_stream.go, StreamIterator.Err):
Err returns any error encountered during iteration.
AD-002 P3 (contract disclosure): an EMPTY stream ends cleanly — Err() is
nil after exhausting an empty array. The sister StreamObjectIterator
reports io.EOF for the same condition (both behaviors are pinned by tests
and by the D-002 rounds that produced them); check per-type, not
cross-engine. ...

// After:
Err returns any error encountered during iteration.
Contract: an empty stream ends cleanly — Err is nil after exhausting an
empty array. StreamObjectIterator reports io.EOF for the same condition;
check per type, not across engines. A UTF-8 BOM at the stream start is
not specially detected here; it surfaces as a bare encoding/json decode
error.
```

### B. 历史变更叙事 → 现在时契约

"Previously… failed"、"historically only … was read"、"no longer exists" 这类旧版行为对比属于 changelog，不属于 godoc。

```go
// Before (encoding.go, Number.UnmarshalJSON):
UnmarshalJSON stores the raw number literal, matching encoding/json's
special-casing of its own json.Number: decoding `42` into a *Number
succeeds without any UseNumber-style setup. Previously both
Unmarshal(data, &n) and Decoder.Decode(&n) failed with "cannot unmarshal
number into Go value of type json.Number", breaking the drop-in
replacement for the standard `var n json.Number; dec.Decode(&n)` pattern
(D-002). JSON null is a no-op (zero Number), per the Unmarshaler contract.

// After:
UnmarshalJSON stores the raw number literal, matching encoding/json's
special-casing of its own json.Number: decoding `42` into a *Number
succeeds without any UseNumber-style setup, so the standard
`var n json.Number; dec.Decode(&n)` pattern works unchanged.
JSON null is a no-op (zero Number), per the Unmarshaler contract.
```

```go
// Before (errors.go, RedactedPath，删除整段旧实现对比):
Every non-empty path is fully masked to "***" so no segment — including the
boundary characters of long paths — can leak. A previous implementation exposed
the first and last 8 bytes of paths longer than 32, which leaked more from long
paths than from short ones: the opposite of the security intent.

// After:
Every non-empty path is fully masked to "***" so that no segment —
including the boundary characters of long paths — can leak into logs or
error responses.
```

```go
// Before (path.go, Processor.Valid):
Valid validates JSON format. Despite the historical wording below, this
FULLY parses and materializes the document tree (via the number-preserving
decoder), so it is far heavier than encoding/json.Valid's pure syntax scan; ...

// After:
Valid fully parses and materializes the document tree (via the
number-preserving decoder), so it is far heavier than encoding/json.Valid's
pure syntax scan; the cost buys this package's security limits and error
detail. Returns (true, nil) if valid, (false, error) if invalid.
```

同类改写对象（保留信息、删除历史对照）：`Number.MarshalJSON`、`Processor.MarshalToFile`（"historically only the Pretty flag…"）、`Processor.CompactString`（"before D-005 Phase 2…"）、`NewParallelIterator`（"the previous code split this into two defaults…"）、`Config.MaxOperationsPerSecond`（"wires up the previously unreachable…"）、`Config.CustomPathParser`（"previously this field was documented but never invoked…"）、`Config.EnableMetrics`（"formerly those checks reported a permanent false alarm"）、`Config.FloatTruncate`（"it formerly no-op'd silently…"）、`IterableValue.Release`（"the old text claimed…"）、`IterableValue.IsNull`（"this historical behavior"）。

### C. 中文残留 → 英文（统一语言）

```go
// Before (internal/hash.go, HashStringIdentity，整段中文):
HashStringIdentity 计算进程内身份哈希（缓存键/校验键）。……

// After（英文重写，信息等价）:
HashStringIdentity computes the in-process identity hash used for cache
and validation keys. PERFORMANCE: uses the runtime memhash (AES-NI
accelerated on amd64, word-at-a-time) instead of FNV-1a's serial per-byte
multiply chain, cutting full-document hashing under EnableCache from ~30%
of CPU to single digits (pprof-measured). A 64-bit non-cryptographic hash
with FNV-comparable collision semantics: a result-cache key collision
serves a wrong in-process result; a validation-cache key collision costs
one redundant re-validation (validationCache.lookup always re-checks with
the exact string). The value is never serialized across processes; if the
algorithm changes, switch every identity call site
(hashStringToUint64 / validationCacheKeyFor / validateJSONInputPrehashed)
in the same change.
```

"回查"（7 个文件 17 行，形如 `AD-002 P3 回查 (scalar-root disclosure):`）→ 删除代号后保留披露内容即可（英文语境无需对应词）。

### D. 示例修复（P0 唯一硬伤）

```go
// Before (processor_streamjsonl.go:1183，缩进损坏，渲染进 Errors 列表):
// Example:
//
//     adults, err := json.FilterJSONL(reader, func(item *json.IterableValue) bool {
//     return item.GetInt("age") >= 18
//     })

// After（tab 缩进 + 与 Errors 节正确分离）:
// Example:
//
//	adults, err := json.FilterJSONL(reader, func(item *json.IterableValue) bool {
//		return item.GetInt("age") >= 18
//	})
//
// Errors: same conditions as StreamJSONL
//   - ErrProcessorClosed: the default processor has been closed
//   - ErrInvalidJSON: a line is not valid JSON
//   - ErrSizeLimit: a line exceeds JSONLMaxLineSize, or total input exceeds
//     the size cap
```

示例风格问题：`processor_streamjsonl.go` 中 9 个方法级示例使用 `processor, _ := json.New()` 吞错，与 `doc.go`/`New` 文档中检查错误的范式不一致，且向用户示范了坏习惯。建议统一为：

```go
p, err := json.New()
if err != nil {
    return err
}
defer p.Close()
```

### E. 缺失注释补齐（root 包 16 个，P0）

| 符号 | 位置 | 建议文案（落地时以实现为准校对） |
|------|------|------|
| `Config.CacheResults` | types.go:43 | 现为行尾注释 "Per-operation caching"。已确认被消费（`processor_cache.go` 的逐调用缓存开关，`DefaultConfig` 为 true，共享全局处理器为 false，且依赖 `EnableCache`）。建议补段落式文档说明三者关系 |
| `SyntaxError.Offset` | types.go:703 | `Offset is the byte offset in the input where the syntax error was detected.`（对齐 encoding/json 措辞） |
| `UnmarshalTypeError.Value/Type/Offset/Struct/Field/Err` | types.go:717-722 | 直接采用 encoding/json 同名字段文档（本类型即其镜像） |
| `JsonsError.Op/Path/Message/Err` | errors.go:103-106 | `Op is the operation that failed.` / `Path is the path the operation targeted (may be empty).` / `Message describes the failure.` / `Err is the underlying cause, if any.` |
| `ConfigWarning.Field/OldValue/NewValue/Reason` | config.go:278-281 | `Field is the name of the adjusted config field.` / `OldValue is the value before adjustment.` / `NewValue is the value after adjustment.` / `Reason explains why the value was adjusted.` |

internal 包 68 个缺失（`CacheKey`/`CacheStats`/`Metrics`/`PathSegment`/`InternStats` 等字段与 `constants.go`/`hash.go`/`path.go` 常量组）：非公共 API，**按范围修正不列入改进清单**；如后续内部维护顺手，可按四-F 模式补齐，不作要求。

### F. 常量组注释规范（仅 internal，已降级为可选）

现状：组注释套用到每个成员（`constants.go` 的 "Depth limits for various operations"、`path.go` Flag* 的六条相同 "Bit flags for…"）。虽符合惯例，但符号级信息量为零。建议：

```go
// PathSegmentFlags are bit flags for path segment options.
// This type is exported for use by the public API.
const (
    FlagIsNegative // Index holds a negative index (Python-style wrap pending)
    ...
)
```

即：组注释保留总述，成员补一行差异化说明（六个 Flag、八个 PathSegmentType 常量、五个 Max* 限值常量）。

### G. internal 包 "no production caller" 披露统一化

约 20 个符号的 `NOTE (D-002/R8 M5): no production caller — retained for tests/future use.` 统一为标准句式，示例：

```go
// Before (internal/fast_encoder.go, FastParseInt):
NOTE (D-002/R8 M5): no production caller — path parsing uses the string
form (ParseIntFast); retained for tests/future use.

// After:
Currently test-only: path parsing uses ParseIntFast.
```

### H. `Errors: same conditions as X` 冗余模式

`SetCreate`、`SetMultipleCreate`、`EncodePretty`、`SaveToFile`、`MarshalToFile`、`ToJSONLString`、`ForeachFile` 系列等采用"声明 same conditions 后又完整重列"的双重写法。统一规则：**有增量信息才重列；无增量则一句 `Errors: see X.` 收尾**（`ToJSONLString` 已是正确范例）。

### I. doc.go 包注释瘦身（168 行 → 建议约 70-80 行）

- 删除 "Core Types Organization" 的 36 行文件→用途映射表（维护成本最高、必然腐化；CLAUDE.md 注释规范明确反对复制结构信息），保留一层"功能域"概述
- 删除 "Package Structure" 与 "The package uses an internal package…" 节（internal 对用户不可见）
- 剥离全部 D-002/D-005/D-006 代号与 "the name difference is historical" 等历史注记
- 保留：Basic Usage / Configuration / Package-level API and Processor Mirror / Default Security Validation（这四节是高质量的用户文档，微调即可）

## 五、可落地改进清单（按优先级）

### P0 — 正确性与完整性（建议先行，改动小、无争议）

| # | 动作 | 位置 | 预估改动 |
|---|------|------|---------|
| 1 | 修复 `FilterJSONL` 示例缩进损坏 | processor_streamjsonl.go:1183 | 3 行 |
| 2 | 补齐 root 包 16 个缺失字段注释（见四-E 表） | types.go / errors.go / config.go | ~40 行 |
| 3 | 翻译 `HashStringIdentity` 中文文档为英文（四-C 示范） | internal/hash.go:10-28 | 20 行 |
| 4 | 消除 root 包 "回查" 残留（随 P1 代号剥离一并完成） | 7 文件 17 行 | 17 行 |
| 5 | 修正 `ToJSONLString` 首行不准确描述（"Uses … Config.Pretty" 实为委托 `ToJSONL`，与 `ToJSONL` 文档口径不一致） | json.go:808 | 1 行 |

### P1 — root 包公共文档净化（面向 pkg.go.dev 的对外质量）

| # | 动作 | 范围 | 预估改动 |
|---|------|------|---------|
| 6 | 剥离全部审计代号（四-A 模式：`(GEN-001)`、`(D-005 Phase 3.2)`、`NOTE (D-002 …)`、`SECURITY DIVERGENCE (GEN-001 P1)`、`(SEC-003 …)`、`CAUTION (AD-002 M14)`…），保留当前契约文本 | root 全部非测试文件，~800 行 | 批量 + 抽查 |
| 7 | 历史叙事改写为现在时契约（四-B 列出的 13+ 处） | 见四-B 清单 | ~120 行 |
| 8 | Deprecated 条目去代号统一句式（四-A 第 4 例） | ~14 处 | ~60 行 |
| 9 | 修复 9 处 `processor, _ := json.New()` 吞错示例 | processor_streamjsonl.go 等 | ~20 行 |
| 10 | 统一 `Errors: same conditions as X` 模式（四-H） | ~12 处 | ~80 行 |

### P2 — internal 包治理（不含注释配备；代号/叙事清理影响维护者阅读，保留）

| # | 动作 | 范围 |
|---|------|------|
| 11 | 剥离审计代号与变更叙事（P-001/P-002/AD-002/SP-001r2/R6/R8/R11…），保留当前契约（池化规则、别名警告、并发边界）| 140 行 |
| 12 | "no production caller" 统一句式（四-G，~20 处）| internal 全部 |
| 13 | `FIX:`/`SECURITY FIX:` 变更标签改写为现在时（`CacheManager.Get` 的 TOCTOU、`KeyIntern.Intern` 的 eviction）| internal |

> 范围修正：原清单中"补齐 internal 68 个缺失字段/常量注释"一项已移除——internal 非公开 API，不强制配备注释。

### P3 — 结构优化

| # | 动作 | 说明 |
|---|------|------|
| 15 | doc.go 瘦身（四-I：删文件映射表、internal 介绍节、全部代号） | 168 行 → ~70-80 行 |
| 16 | 为高频入口补 `Example_test.go` 编译期校验示例 | 建议首批 8 个：`Get`、`Set`、`Delete`、`Parse`、`Marshal`、`Unmarshal`、`Encode`、`StreamJSONL`（pkg.go.dev 可直接展示，示例从此进入 CI 检查范围） |
| 17 | 长注释 >100 词符号复核瘦身（23 个：`PreParse`、`StreamJSONLChunked`、`NewStreamIterator`、`MergeJSON` 双胞胎等）——契约内容保留，仅删历史叙事后自然缩短，不设硬性词数上限 | root 为主 |
| 18 | 测试文件中的 GEN-001/D-002 注释 | 不在 godoc 范围，可顺手清理或保留（测试可读性价值） |

## 六、风险与验证

**安全性**：全部改动均为注释文本，不触碰代码逻辑；已确认**没有任何测试断言注释内容**（`GEN-001`/`D-002` 在测试中仅出现在测试自身的注释与错误消息里），注释修改不会破坏测试。保留两类内容不删：`Deprecated:` 语义与迁移指引；各项 CONTRACT/CAUTION/SECURITY 披露的实质内容。

**落地后验证（PowerShell，逐行执行）**：

```powershell
goimports -w .
go vet ./...
go test -race ./...
go doc -all .   # 人工抽查渲染结果（尤其 FilterJSONL、doc.go）
```

残留检查（应趋于 0）：

```powershell
grep -rEn '//.*(D-00[0-9]|AD-00[0-9]|P-00[0-9]|SP-001|GEN-00[0-9]|SEC-00[0-9]|SSP-00[0-9]|回查)' --include='*.go' --exclude-dir=dev_test --exclude-dir=examples --exclude='*_test.go' .
```

**CLAUDE.md 合规**：实施阶段涉及 `.go` 文件修改，须按变更分级在 `changes.log` 记录一条 `### Changed` 条目（注释规范化属对外可见的 godoc 变化，MUST log 档）。

---

## 七、实施记录

### P0 已完成（2026-12-02，纯注释改动，已记入 changes.log）

| # | 状态 | 说明 |
|---|------|------|
| 1 | ✅ | FilterJSONL 示例修复；gofmt / go build / go vet 通过，go doc 渲染已抽查 |
| 2 | ✅ | root 16 个公开字段注释补齐；`Config.CacheResults` 语义经 `setCachedResult` 实现核实后撰写 |
| 3 | ✅ | `HashStringIdentity` 及 `identityHashSeed` 注释翻译为英文（信息等价） |
| 4 | ✅（范围修正后） | **数据修正**：17 处"回查"中仅 **2 处位于公共 godoc**（已清除）；其余 15 处为函数体内代码注释，pkg.go.dev 不可见，随 P1 代号剥离批量处理。`operation_array.go:30`、`processor_cache.go:60-62` 的零散中文同样归入 P1 |
| 5 | ✅ | `ToJSONLString` "Config.Pretty" 不实表述已更正 |

后续批次（P1/P2/P3）待实施；P1 新增输入：15 处"回查"代码注释 + 4 行零散中文（operation_array.go / processor_cache.go）。

### P1 已完成（2026-12-02，33 个文件，~1400 行注释净化，纯注释改动）

实施方式：规则固化为共享规则文件（审计代号家族表 + 7 类改写模式 + before/after 范例），6 个并行代理按文件分区执行（~600 处编辑点）；processor_delete.go 为分区遗漏由协调方补齐（9 处编辑）；doc.go 由协调方直接处理（5 处）。

| # | 状态 | 说明 |
|---|------|------|
| 6 | ✅ | 审计代号剥离：全库 grep 清零（D-00x/AD/P/SP/GEN/SEC/SSP/R5-R11/回查）；CONTRACT/CAUTION/SECURITY/NOTE 披露实质内容全数保留 |
| 7 | ✅ | 历史叙事改写现在时（Previously/historically/formerly/the old .../RESOURCE FIX 等）；纯历史句删除 |
| 8 | ✅ | Deprecated 条目去代号统一句式（"It will not be removed within v1."） |
| 9 | ✅ | 9 处 `processor, _ := json.New()` 吞错示例修复（processor_streamjsonl.go；dev_test/ 中 3 处为开发工具，不在库文档范围） |
| 10 | ✅ | Errors 模式统一：5 处冗余重列收敛为 `Errors: see X.`；4 处 JSONL 包装函数保留自有列表（列表含 StreamJSONL 未枚举的增量条件） |

附带修正（代理执行中发现）：security.go 过期测试引用更正（hardening_test.go 已删除 → security_test.go）；删除引用不存在测试的失效段落（`TestFragmentGateKeepsRecall`/`TestFragmentGateArmedRecall` 全库无定义，grep 验证）；encoding_schema.go `valuesEqual` 过期注释按现状改写。

验收结果：审计代号/CJK/回查/吞错示例 grep 全库清零；diff 校验所有改动行均为注释行（约 10 处行尾注释编辑，代码 token 字节不变）；gofmt -l 干净；go build / go vet 通过；go test -race 通过（见 changes.log 2026-12-02 条目）。

P2 新增输入（P1 执行中保守保留的无代号变更式措辞，量少）：iterator.go 的 `SECURITY: Added size limit…` / `FIX: Added double-check pattern…`、encoding.go:1051 的 `// FIX: Check error from ReadByte…`、processor.go 的 "previous buffered-channel semaphore" 等少量裸 FIX/Added 标签。

### P2 已完成（2026-12-02，internal 17 文件 ~530 行 + root 遗留 7 处，纯注释改动）

| # | 状态 | 说明 |
|---|------|------|
| 11 | ✅ | internal 审计代号与变更叙事剥离：代号/回查/CJK grep 清零；池化契约、别名警告、并发不变量全数保留 |
| 12 | ✅ | 17 处 "no production caller" 统一为 "Currently test-only (…)" 句式（保留替代路径信息） |
| 13 | ✅ | 12 处 FIX:/SECURITY FIX:/Added 标签改写现在时；3 处 FIX-001 tombstone 纯历史注释删除 |
| — | ✅ | P1 遗留 root 裸 FIX/Added 标签 7 处（encoding.go / helpers.go / iterator.go / processor.go） |

验收结果：internal 四类 grep 清零；root 拓宽扫描清零；8 处 narrative 残留命中逐一复核均为合法现在时/目的状语（"used to validate"=用于、"previously validated"=缓存语义）；diff 校验仅 2 处行尾注释编辑（代码 token 字节不变）；gofmt / build / vet / go test -race 全过（见 changes.log）。

附带修正：cache.go 注释失效函数名（DeleteByPrefix → DeleteByJSONHash）；path.go ParsePath 过期描述（现实现为分片 RWMutex）；parseJSONPointer 深度注释过期引用。

### P3 已完成（2026-12-02，doc.go + 新增 example_test.go）

| # | 状态 | 说明 |
|---|------|------|
| 15 | ✅ | doc.go 169 → 109 行（-35%）：删除 "Package Structure" 节、"Core Types Organization" 文件映射表（34 行）、internal 介绍节、import 示例块。原估 ~70-80 行未强求——进一步压缩需删减 Basic Usage / Mirror / Exceptions / Security Validation 等用户契约段落，得不偿失 |
| 16 | ✅ | `example_test.go` 新增 8 个编译期校验示例（Get/Set/Delete/Parse/Marshal/Unmarshal/Encode/StreamJSONL），`package json_test`，精确 Output 比对，`go test` 8/8 PASS；示例自此进入 CI 执行范围并在 pkg.go.dev 渲染 |
| 17 | ✅ | 长注释复核：≥60 词 153 → 134 个符号、最长 175 → 167 词；余量均为契约内容（不设硬性词数上限，通过复核） |
| 18 | ✅（决策：保留） | 测试文件 GEN-001/D-002 注释保留——测试不发布为 godoc，代号在测试注释中承担回归锚点职能；且测试文件存在工作区既有未提交改动，避免混杂 |

验收：gofmt / vet / `go test -run Example`（8/8） / `go test -race` 全套通过。

### GEN-003-1 任务完成

四批（P0-P3）全部落地。最终状态对照审查基线：

| 核查项 | 审查时 | 完成 |
|--------|--------|------|
| 公开导出符号注释覆盖 | 16 缺失 | **0 缺失**（root 全覆盖；internal 68 缺失为非公共字段/常量，按范围修正不属改进项） |
| 审计代号注释行 | root ~800 / internal ~166 | **0** |
| CJK 注释行 | 21 | **0** |
| 吞错示例 | 12 | **0**（库文档范围） |
| 变更式 FIX/Added 标签 | ~25 | **0** |
| "no production caller" 记录 | 17 处 | **0**（统一 "Currently test-only" 句式） |
| 编译期 Example 函数 | 0 | **8** |
| doc.go | 169 行（含文件映射表+代号） | **109 行（纯用户文档）** |

全部改动为注释与新增测试文件，无代码逻辑变化；每批均通过 gofmt / go build / go vet / go test -race 并记入 changes.log。建议提交前执行：`goimports -w .`、`golangci-lint run`。

### 回查审计已完成（2026-12-02，全量 diff 复审）

方法：5 个评审代理按分区逐 hunk 复审全部改动（root 33 文件 + internal 17 文件），每处改写对照实现核验；协调方独立执行宽网机械扫描（渲染级 go doc -all、交叉引用存在性、拓展残留模式）。

**结论：原四批改动方向与方法合理适用；本轮发现均为局部精度问题，无技术实质丢失。** 共修复 21 处：

| 类别 | 数量 | 代表案例 |
|------|------|---------|
| 悬空引用（引用不存在的符号/函数/测试） | 7 | api.go 6 处 "replaces XWithOpts"（函数已删除）；iterator.go "see evict" |
| 过期事实声明（描述与现实现不符） | 6 | EnableCache "FNV-1a 可构造碰撞"（现为随机种子 memhash）；ForeachReturn "1MB minimum"；残留 "sync.Map" |
| 无支撑声明 | 1 | operation_set.go 分派路径与实际 case 不符 |
| 失效符号名/格式 | 4 | SplitPathIntoSegments（已删函数）；"—" mojibake；close/resolveJSONLOptions 大小写 |
| 时态/格式 | 3 | 过去时叙事、引号断行、never matched → never matches |

重要修正：`EnableCache` SECURITY NOTE 的安全建议已按现实现改写——原 "FNV-1a 可被攻击者构造碰撞" 基于**已更换的**哈希算法，现键为随机种子 memhash（碰撞不可预计算），保留碰撞残差风险警示。`CacheResults` 默认值描述同步修正（默认处理器为 true）。

核验通过的关键声明（抽样对照实现）：SECURITY DIVERGENCE（流式迭代器绕过内容扫描）、哈希分支互不兼容披露、JSONL 项生命周期（chunked 回收 vs 串行保留）、Copy-on-write MAY-ALIAS、缓存键机制、MarshalToFile "cfg honored in full"、`Errors: see X` 全部目标、25 处 "Currently test-only" 替代路径。

**剩余可优化空间（均非 GoDoc 范围，未改动）**：

1. `docs/*.md` 中的审计代号引用（API_REFERENCE 15、MIGRATION 16、COMPATIBILITY 5、SECURITY 1 处）——用户文档文件，建议另立任务处理
2. 测试名（`TestD002Round6_*`）与测试注释中的代号——P3 第 18 项已决策保留（回归锚点职能），可选清理
3. internal 68 个非公共字段/常量注释缺失——范围修正后不属改进项，内部维护需要时可按四-F 模式补齐
4. 2 个函数的 Errors 节与 Example 先后顺序不一致——渲染均正常，纯样式问题
5. 包级 `ForeachWithPath`/`ForeachWithError` 未镜像 Processor 方法的 scalar-root 行为披露——先于本任务存在的缺口，补充属新增性质非规范化

---

*统计口径备注：代号行数按 `//` 注释行 grep 计数（含少量一行多代号重复计数）；导出符号与首词合规由 AST 扫描得出；CJK 按 UTF-8 字节级扫描（E4-E9 起始三字节序列）。*
