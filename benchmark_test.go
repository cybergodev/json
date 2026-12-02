package json

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/cybergodev/json/internal"
)

// ============================================================================
// COMPREHENSIVE PERFORMANCE BENCHMARKS
// Tests for all optimization areas
// ============================================================================

// ----------------------------------------------------------------------------
// FAST ENCODER BENCHMARKS
// ----------------------------------------------------------------------------

func BenchmarkFastEncoder_String(b *testing.B) {
	encoder := internal.GetEncoder()
	defer internal.PutEncoder(encoder)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		encoder.Reset()
		encoder.EncodeString("hello world")
	}
}

func BenchmarkStdLib_String(b *testing.B) {
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		json.Marshal("hello world")
	}
}

func BenchmarkFastEncoder_Int(b *testing.B) {
	encoder := internal.GetEncoder()
	defer internal.PutEncoder(encoder)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		encoder.Reset()
		encoder.EncodeInt(12345)
	}
}

func BenchmarkStdLib_Int(b *testing.B) {
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		json.Marshal(12345)
	}
}

func BenchmarkFastEncoder_SimpleMap(b *testing.B) {
	data := map[string]any{
		"name":   "test",
		"age":    30,
		"active": true,
	}

	encoder := internal.GetEncoder()
	defer internal.PutEncoder(encoder)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		encoder.Reset()
		encoder.EncodeMap(data)
	}
}

func BenchmarkStdLib_SimpleMap(b *testing.B) {
	data := map[string]any{
		"name":   "test",
		"age":    30,
		"active": true,
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		json.Marshal(data)
	}
}

func BenchmarkFastEncoder_SimpleArray(b *testing.B) {
	data := []any{1, 2, 3, 4, 5, "test", true}

	encoder := internal.GetEncoder()
	defer internal.PutEncoder(encoder)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		encoder.Reset()
		encoder.EncodeArray(data)
	}
}

func BenchmarkStdLib_SimpleArray(b *testing.B) {
	data := []any{1, 2, 3, 4, 5, "test", true}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		json.Marshal(data)
	}
}

// ----------------------------------------------------------------------------
// LARGE JSON BENCHMARKS
// ----------------------------------------------------------------------------

func generateLargeJSONArray(size int) string {
	return genJSONArrayRaw(size)
}

func generateLargeJSONObject(size int) string {
	return genJSONObject(size)
}

// BenchmarkLargeJSON_Get consolidates the four same-body large-JSON Get
// benchmarks (2 generators x {default, CacheSharedResults}) into sub-benches:
//
//	BenchmarkLargeJSON_Get/array1000_default
//	BenchmarkLargeJSON_Get/array1000_cache
//	BenchmarkLargeJSON_Get/object1000_default
//	BenchmarkLargeJSON_Get/object1000_cache
//
// The `cache` variants enable Config.CacheSharedResults: on cache hits the
// defensive deep copy (the dominant cost of the default benchmarks) is
// skipped, so repeated root Gets return shared references directly.
func BenchmarkLargeJSON_Get(b *testing.B) {
	cases := []struct {
		name   string
		body   func(size int) string
		shared bool
	}{
		{"array1000_default", generateLargeJSONArray, false},
		{"array1000_cache", generateLargeJSONArray, true},
		{"object1000_default", generateLargeJSONObject, false},
		{"object1000_cache", generateLargeJSONObject, true},
	}

	for _, bc := range cases {
		b.Run(bc.name, func(b *testing.B) {
			jsonStr := bc.body(1000)
			var processor *Processor
			if bc.shared {
				cfg := DefaultConfig()
				cfg.CacheSharedResults = true
				processor, _ = New(cfg)
			} else {
				processor, _ = New()
			}
			defer processor.Close()

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_, _ = processor.Get(jsonStr, ".")
			}
		})
	}
}

func BenchmarkLargeJSONArray_Parse_10000(b *testing.B) {
	jsonStr := generateLargeJSONArray(10000)
	processor, _ := New()
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = processor.Get(jsonStr, ".")
	}
}

// ----------------------------------------------------------------------------
// ITERATOR BENCHMARKS
// ----------------------------------------------------------------------------

func BenchmarkStreamIterator_1000(b *testing.B) {
	jsonData := generateLargeJSONArray(1000)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reader := strings.NewReader(jsonData)
		it := NewStreamIterator(reader)
		for it.Next() {
			_ = it.Value()
		}
	}
}

func BenchmarkStreamIterator_10000(b *testing.B) {
	jsonData := generateLargeJSONArray(10000)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reader := strings.NewReader(jsonData)
		it := NewStreamIterator(reader)
		for it.Next() {
			_ = it.Value()
		}
	}
}

// ----------------------------------------------------------------------------
// PATH PARSING BENCHMARKS
// ----------------------------------------------------------------------------

func BenchmarkPathParsing_Simple(b *testing.B) {
	path := "user.name"

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = internal.ParsePath(path)
	}
}

func BenchmarkPathParsing_Complex(b *testing.B) {
	path := "users[0].profile.settings.theme"

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = internal.ParsePath(path)
	}
}

func BenchmarkPathParsing_Slice(b *testing.B) {
	path := "data.items[10:20:2].value"

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = internal.ParsePath(path)
	}
}

func BenchmarkPathParsing_Extract(b *testing.B) {
	path := "users{name}.emails{flat:address}"

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = internal.ParsePath(path)
	}
}

// BenchmarkValidatePathNormal and BenchmarkValidatePathComplex (moved from
// security_test.go in the FIX-001 consolidation) measure the file-path
// security pipeline (validateFilePath) on a plain and a multi-segment path.
func BenchmarkValidatePathNormal(b *testing.B) {
	processor, _ := New()
	defer processor.Close()

	path := "data/users/profile.json"
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = processor.validateFilePath(path)
	}
}

func BenchmarkValidatePathComplex(b *testing.B) {
	processor, _ := New()
	defer processor.Close()

	path := "data/users/admin/config/settings.production.json"
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = processor.validateFilePath(path)
	}
}

// ----------------------------------------------------------------------------
// NUMBER PARSING BENCHMARKS
// ----------------------------------------------------------------------------

func BenchmarkFastParseInt_Single(b *testing.B) {
	str := "42"

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = internal.FastParseInt([]byte(str))
	}
}

func BenchmarkFastParseInt_Large(b *testing.B) {
	str := "1234567890"

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = internal.FastParseInt([]byte(str))
	}
}

func BenchmarkIntToStringFast_Small(b *testing.B) {
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = internal.IntToStringFast(i % 100)
	}
}

func BenchmarkIntToStringFast_Large(b *testing.B) {
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = internal.IntToStringFast(1234567890)
	}
}

// ----------------------------------------------------------------------------
// CONCURRENT ACCESS BENCHMARKS
// ----------------------------------------------------------------------------

func BenchmarkConcurrent_Get(b *testing.B) {
	processor, _ := New()
	defer processor.Close()

	jsonStr := `{"a":1,"b":2,"c":3,"d":4,"e":5}`

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = processor.Get(jsonStr, "a")
		}
	})
}

func BenchmarkConcurrent_Set(b *testing.B) {
	processor, _ := New()
	defer processor.Close()

	jsonStr := `{"a":1,"b":2,"c":3,"d":4,"e":5}`

	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			_, _ = processor.Set(jsonStr, "a", i)
			i++
		}
	})
}

func BenchmarkConcurrent_Marshal(b *testing.B) {
	processor, _ := New()
	defer processor.Close()

	data := map[string]any{
		"name":   "test",
		"age":    30,
		"active": true,
	}

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = processor.Marshal(data)
		}
	})
}

// ----------------------------------------------------------------------------
// DEEP NESTING BENCHMARKS
// ----------------------------------------------------------------------------

func generateDeepNestedJSON(depth int) string {
	return genNestedJSONDynamicKeys(depth)
}

func BenchmarkDeepNesting_Parse_10(b *testing.B) {
	jsonStr := generateDeepNestedJSON(10)
	processor, _ := New()
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = processor.Get(jsonStr, ".")
	}
}

func BenchmarkDeepNesting_Parse_50(b *testing.B) {
	jsonStr := generateDeepNestedJSON(50)
	processor, _ := New()
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = processor.Get(jsonStr, ".")
	}
}

func BenchmarkDeepNesting_Navigate_10(b *testing.B) {
	jsonStr := generateDeepNestedJSON(10)
	processor, _ := New()
	defer processor.Close()

	path := "level0.level1.level2.level3.level4.level5.level6.level7.level8.level9"

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = processor.Get(jsonStr, path)
	}
}

// ----------------------------------------------------------------------------
// BATCH OPERATION BENCHMARKS
// ----------------------------------------------------------------------------

// ----------------------------------------------------------------------------
// BUFFER POOL BENCHMARKS
// ----------------------------------------------------------------------------

func BenchmarkBufferPool_GetPut(b *testing.B) {
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buf := internal.GetEncoderBuffer()
		buf.WriteString("test")
		internal.PutEncoderBuffer(buf)
	}
}

func BenchmarkBufferPool_Parallel(b *testing.B) {
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			buf := internal.GetEncoderBuffer()
			buf.WriteString("test")
			internal.PutEncoderBuffer(buf)
		}
	})
}

// ----------------------------------------------------------------------------
// COMPARISON BENCHMARKS (vs encoding/json)
// ----------------------------------------------------------------------------

func BenchmarkComparison_Marshal_Simple(b *testing.B) {
	data := map[string]any{
		"name":   "test",
		"age":    30,
		"active": true,
	}

	b.Run("cybergodev/json", func(b *testing.B) {
		processor, _ := New()
		defer processor.Close()

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, _ = processor.Marshal(data)
		}
	})

	b.Run("encoding/json", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, _ = json.Marshal(data)
		}
	})
}

func BenchmarkComparison_Unmarshal_Simple(b *testing.B) {
	jsonStr := `{"name":"test","age":30,"active":true}`

	b.Run("cybergodev/json", func(b *testing.B) {
		processor, _ := New()
		defer processor.Close()

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			var result map[string]any
			_ = processor.Parse(jsonStr, &result)
		}
	})

	b.Run("encoding/json", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			var result map[string]any
			_ = json.Unmarshal([]byte(jsonStr), &result)
		}
	})
}

func BenchmarkComparison_Marshal_Large(b *testing.B) {
	data := make(map[string]any, 100)
	for i := 0; i < 100; i++ {
		data[fmt.Sprintf("key%d", i)] = map[string]any{
			"value": i,
			"label": fmt.Sprintf("Label %d", i),
		}
	}

	b.Run("cybergodev/json", func(b *testing.B) {
		processor, _ := New()
		defer processor.Close()

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, _ = processor.Marshal(data)
		}
	})

	b.Run("encoding/json", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, _ = json.Marshal(data)
		}
	})
}

// ----------------------------------------------------------------------------
// ITERABLE VALUE BENCHMARKS
// ----------------------------------------------------------------------------

func BenchmarkIterableValue_Get(b *testing.B) {
	data := map[string]any{
		"name": "test",
		"age":  30,
		"nested": map[string]any{
			"value": 42,
		},
	}
	iv := newIterableValue(data)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = iv.Get("name")
	}
}

func BenchmarkIterableValue_GetNested(b *testing.B) {
	data := map[string]any{
		"level1": map[string]any{
			"level2": map[string]any{
				"level3": map[string]any{
					"value": 42,
				},
			},
		},
	}
	iv := newIterableValue(data)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = iv.Get("level1.level2.level3.value")
	}
}

func BenchmarkIterableValue_GetTyped(b *testing.B) {
	data := map[string]any{
		"name":   "test",
		"age":    30,
		"price":  99.99,
		"active": true,
	}
	iv := newIterableValue(data)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = iv.GetString("name")
		_ = iv.GetInt("age")
		_ = iv.GetFloat64("price")
		_ = iv.GetBool("active")
	}
}

// ----------------------------------------------------------------------------
// ADDITIONAL PERFORMANCE BENCHMARKS
// ----------------------------------------------------------------------------

// BenchmarkSet_Simple for comparison with FastSet
func BenchmarkSet_Simple(b *testing.B) {
	processor, _ := New()
	defer processor.Close()

	jsonStr := `{"name":"test","age":30,"active":true}`
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_, _ = processor.Set(jsonStr, "name", "updated")
	}
}

// BenchmarkDelete_Simple for comparison with FastDelete
func BenchmarkDelete_Simple(b *testing.B) {
	processor, _ := New()
	defer processor.Close()

	jsonStr := `{"name":"test","age":30,"active":true}`
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_, _ = processor.Delete(jsonStr, "name")
	}
}

// BenchmarkRegularSliceIteration for comparison with pooled iterator
func BenchmarkRegularSliceIteration(b *testing.B) {
	data := make([]any, 1000)
	for i := range data {
		data[i] = i
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, v := range data {
			_ = v
		}
	}
}

// BenchmarkRegularMapIteration for comparison with pooled iterator
func BenchmarkRegularMapIteration(b *testing.B) {
	data := make(map[string]any, 100)
	for i := 0; i < 100; i++ {
		data[string(rune('a'+i%26))+string(rune('a'+i/26))] = i
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for k, v := range data {
			_, _ = k, v
		}
	}
}

// BenchmarkIsSimplePropertyAccess benchmarks simple property detection
func BenchmarkIsSimplePropertyAccess(b *testing.B) {
	paths := []string{
		"name",
		"user",
		"profile",
		"settings",
		"data123",
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, p := range paths {
			_ = isSimplePropertyAccess(p)
		}
	}
}

// ============================================================================
// BENCHMARKS FOR THE RECURSIVE PROCESSOR (wildcard / extract / array ops)
//
// These paths exercise the per-handler []error and []any slice allocations in
// recursive.go — the controllable allocation surface identified by pprof
// (the dominant cost, encoding/json parsing, is not controllable).
// ============================================================================

// BenchmarkGet_PropertyOverArray exercises handlePropertySegmentUnified's []any
// (distributed) branch: Get("name") over a root array of objects collects one
// result per element and allocates a local []error buffer per call.
func BenchmarkGet_PropertyOverArray_100(b *testing.B) {
	jsonStr := generateLargeJSONArray(100)
	processor, _ := New()
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = processor.Get(jsonStr, "name")
	}
}

// BenchmarkGet_ExtractArray exercises handleExtractSegmentUnified's []any branch
// via the {field} extraction syntax over a root array of objects.
func BenchmarkGet_ExtractArray_100(b *testing.B) {
	jsonStr := generateLargeJSONArray(100)
	processor, _ := New()
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = processor.Get(jsonStr, "{name}")
	}
}

// BenchmarkGet_ArraySlice exercises handleArraySliceSegmentUnified's non-distributed
// []any branch, which slices the array and then iterates the remaining (none) segments.
func BenchmarkGet_ArraySlice_100(b *testing.B) {
	jsonStr := generateLargeJSONArray(100)
	processor, _ := New()
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = processor.Get(jsonStr, "[0:50]")
	}
}

// ----------------------------------------------------------------------------
// PerformArraySlice A/B micro-benchmark (legacy vs optimized unit-step path)
// ----------------------------------------------------------------------------

// performArraySliceLegacy is the pre-optimization implementation: it always
// builds a temporary []int index slice via PerformArraySliceIndices, then
// appends element-by-element. Kept here only to A/B against the optimized
// internal.PerformArraySlice (unit-step fast path uses make+copy, no []int).
func performArraySliceLegacy(arr []any, start, end, step *int) []any {
	indices := internal.PerformArraySliceIndices(len(arr), start, end, step)
	result := make([]any, 0, len(indices))
	for _, i := range indices {
		result = append(result, arr[i])
	}
	return result
}

// BenchmarkPerformArraySlice_AB compares the legacy (temp []int + append loop)
// implementation against the optimized unit-step path (make + copy) on a
// 1000-element []any sliced [0:500]. Isolates the slice function from parsing
// and deep-copy so the allocation/CPU delta is visible.
func BenchmarkPerformArraySlice_AB(b *testing.B) {
	arr := make([]any, 1000)
	for i := range arr {
		arr[i] = i
	}
	start, end := 0, 500
	var step *int // nil step → unit step (fast path)

	b.Run("legacy", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = performArraySliceLegacy(arr, &start, &end, step)
		}
	})

	b.Run("optimized", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = internal.PerformArraySlice(arr, &start, &end, step)
		}
	})
}

// ----------------------------------------------------------------------------
// Foreach path-build A/B micro-benchmark (per-element buffer vs reused buffer)
// ----------------------------------------------------------------------------

// buildPathLegacy mirrors the pre-optimization per-element path construction
// that foreachWithPathIterableValue used: a fresh []byte is appended from nil
// each element, then copied to a string — 2 allocations per element.
func buildPathLegacy(currentPath string, i int) string {
	var buf []byte
	buf = append(buf, currentPath...)
	buf = append(buf, '[')
	buf = strconv.AppendInt(buf, int64(i), 10)
	buf = append(buf, ']')
	return string(buf)
}

// benchmarkPathSink prevents dead-code elimination of string(buf) so the
// per-element string allocation (which the real callback consumes) is measured.
var benchmarkPathSink string

// BenchmarkForeachPathBuild_AB isolates the per-element path-string construction
// in foreachWithPathIterableValue (iterator.go). "legacy" allocates a fresh
// []byte per element (the old code); "reused" reuses one buffer across all
// elements (the optimization now in place). Only the string(buf) conversion
// allocates per element in the reused path.
func BenchmarkForeachPathBuild_AB(b *testing.B) {
	const n = 1000
	currentPath := "users"

	b.Run("legacy", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			for j := 0; j < n; j++ {
				benchmarkPathSink = buildPathLegacy(currentPath, j)
			}
		}
	})

	b.Run("reused", func(b *testing.B) {
		b.ReportAllocs()
		buf := make([]byte, 0, 64)
		for i := 0; i < b.N; i++ {
			for j := 0; j < n; j++ {
				buf = buf[:0]
				buf = append(buf, currentPath...)
				buf = append(buf, '[')
				buf = strconv.AppendInt(buf, int64(j), 10)
				buf = append(buf, ']')
				benchmarkPathSink = string(buf)
			}
		}
	})
}

// ============================================================================
// P-001 OPTIMIZATION BENCHMARKS
// These exercise paths that the benchmarks above cannot see: distinct inputs
// (the validation cache is bypassed, so the security scan actually runs) and
// the encode paths changed by the P-001 round (single-pass bytes fast path,
// single-key map encoding, SetMultiple without defensive deep copy).
// ============================================================================

// genDistinctInputs builds n distinct small JSON objects. More than
// securityCacheHighWatermark (8000) entries are produced so a cycling
// benchmark reader misses the validation cache on (nearly) every iteration —
// the steady state of real-world workloads that never repeat an input.
func genDistinctInputs(n int) []string {
	inputs := make([]string, n)
	for i := 0; i < n; i++ {
		inputs[i] = fmt.Sprintf(`{"id":%d,"name":"user%d","note":"plain data %d","active":true}`, i, i, i)
	}
	return inputs
}

// BenchmarkGet_DistinctInputs measures Get over never-repeated inputs: the
// validation scan, hashing, parse, and navigation all run on every iteration
// (the validation cache cannot short-circuit).
func BenchmarkGet_DistinctInputs(b *testing.B) {
	inputs := genDistinctInputs(securityCacheHighWatermark + 200)
	processor, _ := New()
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = processor.Get(inputs[i%len(inputs)], "name")
	}
}

// BenchmarkValidateInput_Distinct isolates the input validation pipeline
// (UTF-8, security pattern scan, structure, depth, container counts) on
// distinct inputs, without parse/cache/navigation costs.
func BenchmarkValidateInput_Distinct(b *testing.B) {
	inputs := genDistinctInputs(securityCacheHighWatermark + 200)
	processor, _ := New()
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = processor.validateInput(inputs[i%len(inputs)])
	}
}

// BenchmarkValidateInput_LargeDoc_NoCache isolates the security scan pipeline
// on a ~100KB document with the validation cache disabled (the transient
// validator shape validateInputForOptions uses for per-call configs) — the
// only regime in which the rolling-window scan and the fragment second pass
// (security.go, >2×window documents) actually run. The existing
// ValidateInput_Distinct uses ~80-byte documents, which return at the
// small-document early-out and never reach the large-document machinery
// this benchmark guards (SP-001r2 E1 gate workload).
func BenchmarkValidateInput_LargeDoc_NoCache(b *testing.B) {
	doc := genLargeDoc()
	cfg := DefaultConfig()
	sv := newSecurityValidator(
		cfg.MaxJSONSize, maxPathLength, cfg.MaxNestingDepthSecurity,
		cfg.FullSecurityScan, cfg.DisableDefaultPatterns, cfg.DetectDuplicateKeys,
		nil, cfg.MaxObjectKeys, cfg.MaxArrayElements,
	)
	sv.disableValidationCache()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := sv.validateJSONInput(doc); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSetMultiple_MultiKey covers SetMultiple with several updates:
// path validation, single parse, in-place application, and re-encoding.
func BenchmarkSetMultiple_MultiKey(b *testing.B) {
	processor, _ := New()
	defer processor.Close()

	jsonStr := `{"a":1,"b":2,"c":3,"nested":{"x":10,"y":20}}`
	updates := map[string]any{
		"a":        100,
		"c":        false,
		"nested.x": 42,
		"nested.z": "new",
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = processor.SetMultiple(jsonStr, updates)
	}
}

// BenchmarkEncodeWithConfig_SimpleMap covers the encodeWithConfigToBytes fast
// path (governance + config handling + FastEncoder single-pass bytes output).
func BenchmarkEncodeWithConfig_SimpleMap(b *testing.B) {
	processor, _ := New()
	defer processor.Close()

	data := map[string]any{
		"name":   "test",
		"age":    30,
		"active": true,
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = processor.EncodeWithConfig(data)
	}
}

// BenchmarkToJSONL_100 covers batch JSONL assembly: 100 items encoded
// straight into the shared output buffer.
func BenchmarkToJSONL_100(b *testing.B) {
	data := make([]any, 100)
	for i := range data {
		data[i] = map[string]any{"id": i, "name": fmt.Sprintf("user%d", i)}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = ToJSONL(data)
	}
}

// BenchmarkFastEncoder_SingleKeyMap isolates the single-key map encode case
// (the most common result shape after Set/Delete): forEachSortedEntry must
// take the allocation-free direct range path.
func BenchmarkFastEncoder_SingleKeyMap(b *testing.B) {
	data := map[string]any{"name": "updated"}

	encoder := internal.GetEncoder()
	defer internal.PutEncoder(encoder)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		encoder.Reset()
		_ = encoder.EncodeValue(data)
	}
}

// ----------------------------------------------------------------------------
// Security scan A/B micro-benchmark (legacy per-pattern scan vs prefilter)
// ----------------------------------------------------------------------------

// scanWindowLegacy mirrors the pre-P-001 scan shape: one full
// fastIndexIgnoreCase pass per pattern over the window, ~29 scans total on a
// clean window. Kept here only to A/B against scanWindowPatterns.
func scanWindowLegacy(window string) bool {
	for _, dp := range dangerousPatterns {
		if fastIndexIgnoreCase(window, dp.pattern) != -1 {
			return true
		}
	}
	return false
}

// scanWindowLegacyFull mirrors the pre-P-003 scanWindowForPatterns shape: the
// existence prefilter, then one fastIndexIgnoreCase rescan per pattern once it
// hits. Kept here only to A/B against the single-pass recording mode.
func scanWindowLegacyFull(window string) bool {
	if !scanWindowPatterns(window, nil) {
		return false
	}
	for _, dp := range dangerousPatterns {
		if fastIndexIgnoreCase(window, dp.pattern) != -1 {
			return true
		}
	}
	return false
}

// BenchmarkScanWindow_AB isolates the built-in-pattern scan stage of input
// validation on a clean window (the common case): legacy scans the window
// once per pattern; the single pass scans once and finds nothing.
func BenchmarkScanWindow_AB(b *testing.B) {
	window := `{"id":12345,"name":"user42","email":"user42@example.com","note":"plain descriptive text","active":true,"score":12.5,"tags":["a","b","c"]}`

	b.Run("legacy", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if scanWindowLegacy(window) {
				b.Fatal("clean window must not match")
			}
		}
	})

	b.Run("prefilter", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if scanWindowPatterns(window, nil) {
				b.Fatal("clean window must not match")
			}
		}
	})
}

// BenchmarkScanWindow_Dirty_AB (P-003) covers the prefilter-hit case: the
// window contains pattern occurrences (but none in dangerous word context),
// so the old shape rescanned once per pattern while the recording mode
// collects every first occurrence in the same single pass that detected them.
func BenchmarkScanWindow_Dirty_AB(b *testing.B) {
	window := `{"desc":"mentioning atob and onerror casually: 'myatobx myonerrorx'","note":"evaluate options on time"}`

	b.Run("legacy-rescan", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if !scanWindowLegacyFull(window) {
				b.Fatal("dirty window must match the existence check")
			}
		}
	})

	b.Run("record-first", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			first := make([]int32, len(dangerousPatterns))
			for j := range first {
				first[j] = -1
			}
			if !scanWindowPatterns(window, first) {
				b.Fatal("dirty window must record at least one occurrence")
			}
		}
	})
}

// ----------------------------------------------------------------------------
// Cache-keyed operation benchmarks (P-001 round 2)
// These exercise the validate → cache-key → cache-hit steady state of the
// non-Get cache consumers (PreParse/Prettify/Compact/Valid) on a large
// document, where the per-operation FNV scan of the input is a visible share
// of the total cost.
// ----------------------------------------------------------------------------

// genLargeDoc builds a ~100KB flat JSON object (4000 keys of ~40 bytes).
func genLargeDoc() string {
	var sb strings.Builder
	sb.Grow(4000*42 + 8)
	sb.WriteByte('{')
	for i := 0; i < 4000; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `"key%d":{"value":%d,"label":"Label %d"}`, i, i, i)
	}
	sb.WriteByte('}')
	return sb.String()
}

func BenchmarkPreParse_Large(b *testing.B) {
	doc := genLargeDoc()
	processor, _ := New()
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		parsed, err := processor.PreParse(doc)
		if err != nil {
			b.Fatal(err)
		}
		parsed.Release()
	}
}

// BenchmarkPreParse_LargeShared runs BenchmarkPreParse_Large with
// CacheSharedResults=true. P-002: PreParse's hit path is zero-copy in BOTH
// modes (the Data() tree is shared and documented do-not-mutate; copying it
// was measured at ~47x the hit-path cost), so the two benchmarks differ only
// in GetFromParsed's result copying, not in PreParse itself. Kept as the
// labeled zero-copy comparison point for that contract.
func BenchmarkPreParse_LargeShared(b *testing.B) {
	doc := genLargeDoc()
	cfg := DefaultConfig()
	cfg.CacheSharedResults = true
	processor, _ := New(cfg)
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		parsed, err := processor.PreParse(doc)
		if err != nil {
			b.Fatal(err)
		}
		parsed.Release()
	}
}

func BenchmarkPrettify_Large(b *testing.B) {
	doc := genLargeDoc()
	processor, _ := New()
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := processor.Prettify(doc); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCompact_Large(b *testing.B) {
	doc := genLargeDoc()
	processor, _ := New()
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := processor.Compact(doc); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkValid_Large(b *testing.B) {
	doc := genLargeDoc()
	processor, _ := New()
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if ok, err := processor.Valid(doc); err != nil || !ok {
			b.Fatal("expected valid")
		}
	}
}

// BenchmarkIndent_Large measures p.Indent, whose gate historically ran a FULL
// parse into any purely for syntax checking (the parse result was discarded;
// the re-indent is a byte-preserving pass that never needs the tree).
// SP-001 candidate: replacing the parse with an allocation-free syntax scan.
func BenchmarkIndent_Large(b *testing.B) {
	doc := genLargeDoc()
	processor, _ := New()
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var buf bytes.Buffer
		if err := processor.Indent(&buf, []byte(doc), "", "  "); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPrettify_Large_NoCache is Prettify with result caching disabled, so
// the measurement covers the real work (validation + syntax gate + reformat)
// rather than a cache hit.
func BenchmarkPrettify_Large_NoCache(b *testing.B) {
	doc := genLargeDoc()
	cfg := DefaultConfig()
	cfg.CacheResults = false
	processor, _ := New(cfg)
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := processor.Prettify(doc); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkCompiledPathCache_Churn drives the global-shape compiled-path cache
// past its capacity with never-repeating paths: every insert at capacity pays
// the FIFO eviction. SP-001 candidate: the eviction is an O(n) shift per
// insert (copy(order, order[1:])).
func BenchmarkCompiledPathCache_Churn(b *testing.B) {
	cache := internal.NewCompiledPathCache(1000)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		path := "a.b.c.list[" + strconv.Itoa(i) + "].value"
		cp, err := cache.Get(path)
		if err != nil {
			b.Fatal(err)
		}
		cp.Release()
	}
}

// BenchmarkParallelIterator_ForEach_10k measures the dispatch cost of the
// goroutine-per-item design with a trivial callback (pure scheduling overhead,
// no user work): 10k items, 8 workers. SP-001 candidate: persistent worker
// pool would amortize per-item goroutine spawn.
func BenchmarkParallelIterator_ForEach_10k(b *testing.B) {
	data := make([]any, 10000)
	for i := range data {
		data[i] = i
	}
	pi := NewParallelIterator(data)
	defer pi.Close()

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 8
	small := NewParallelIterator(data, cfg)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := small.ForEach(func(idx int, val any) error { return nil }); err != nil {
			b.Fatal(err)
		}
	}
}

// --- SP-001-R2/R3 audit benchmarks ---

// ============================================================================
// SP-001 round 2 benchmarks
//
// These cover paths the existing suite cannot see: mutation-path cache
// invalidation on a POPULATED cache (the existing Concurrent_Set never
// populates the cache, so it only exercises the empty-cache fast exit),
// the HTML-dirty encode branch, and the flat-extract two-phase navigation.
// Each benchmark guards one optimization group of this round.
// ============================================================================

// populateResultCache fills the result cache with docs×paths entries using
// distinct small documents (genDistinctInputs keeps the validation cache from
// absorbing the Get cost) and returns one representative document.
func populateResultCache(b *testing.B, processor *Processor, docs, paths int) string {
	inputs := genDistinctInputs(docs)
	allPaths := []string{"id", "name", "active"}
	if paths > len(allPaths) {
		paths = len(allPaths)
	}
	for _, doc := range inputs {
		for _, p := range allPaths[:paths] {
			if _, err := processor.Get(doc, p); err != nil {
				b.Fatal(err)
			}
		}
	}
	return inputs[0]
}

// BenchmarkSet_PopulatedCache isolates Set's mutation-path cache invalidation
// against a populated result cache: every Set walks the cache for the one
// document's entries while ~600 unrelated entries stay put.
func BenchmarkSet_PopulatedCache(b *testing.B) {
	processor, _ := New()
	defer processor.Close()

	doc := populateResultCache(b, processor, 200, 3)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := processor.Set(doc, "id", i); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkDelete_PopulatedCache mirrors BenchmarkSet_PopulatedCache for the
// Delete mutation path.
func BenchmarkDelete_PopulatedCache(b *testing.B) {
	processor, _ := New()
	defer processor.Close()

	doc := populateResultCache(b, processor, 200, 3)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := processor.Delete(doc, "name"); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkConcurrent_GetSetMixed drives the realistic read-modify-write cache
// churn: concurrent Get repopulates what concurrent Set invalidates, so the
// invalidation sweep runs against a non-empty cache throughout.
func BenchmarkConcurrent_GetSetMixed(b *testing.B) {
	processor, _ := New()
	defer processor.Close()

	jsonStr := `{"a":1,"b":2,"c":3,"d":4,"e":5}`

	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			if i%2 == 0 {
				_, _ = processor.Get(jsonStr, "a")
			} else {
				_, _ = processor.Set(jsonStr, "a", i)
			}
			i++
		}
	})
}

// BenchmarkMarshal_Large_HTMLDirty covers the encode fast path's HTML-escape
// branch: string values containing <, >, & force the post-encode escape pass.
func BenchmarkMarshal_Large_HTMLDirty(b *testing.B) {
	data := make(map[string]any, 100)
	for i := 0; i < 100; i++ {
		data[fmt.Sprintf("key%d", i)] = fmt.Sprintf("<b>value & %d</b> &gt; label %d", i, i)
	}
	processor, _ := New()
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = processor.Marshal(data)
	}
}

// genFlatExtractDoc builds {"orders":[{"id":i,"items":[0..9]},...]} — a
// container array whose flat-extracted field is itself an array.
func genFlatExtractDoc(orders int) string {
	var sb strings.Builder
	sb.WriteString(`{"orders":[`)
	for i := 0; i < orders; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `{"id":%d,"items":[0,1,2,3,4,5,6,7,8,9]}`, i)
	}
	sb.WriteString(`]}`)
	return sb.String()
}

// BenchmarkGet_FlatExtract_ThenSlice exercises the two-phase flat-extract path
// (orders{flat:items}[0:4]): a flat segment with post-ops makes the main
// navigation run's result get discarded and phases 1+2 re-run from the root.
// Result caching is disabled so the benchmark measures the double navigation
// traversal rather than a cache hit + deep copy.
func BenchmarkGet_FlatExtract_ThenSlice(b *testing.B) {
	jsonStr := genFlatExtractDoc(20)
	cfg := DefaultConfig()
	cfg.CacheResults = false
	processor, _ := New(cfg)
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = processor.Get(jsonStr, "orders{flat:items}[0:4]")
	}
}

// ============================================================================
// SP-001 round 3 benchmarks
//
// Each benchmark guards a path the round targets:
//
//   BenchmarkValidateInput_ArmedGate     — armed fragment-gate validation
//                                          workload (Group A: fragment table)
//   BenchmarkJSONLWriter_Write           — JSONL writer copy chain (Group D)
//   BenchmarkJSONLWriter_Write_HTMLDirty — writer HTML-escape branch (Group D)
//   BenchmarkToJSONLString_100           — ToJSONLString final copy (Group D2)
//   BenchmarkSafeGet                     — SafeGet %T type name (Group E)
// ============================================================================

// genRealisticTriggerDoc builds a ~170KB flat object whose string values
// contain benign English words the round-2 fragment table treats as threat
// fragments ("description"→script, "protocol"→proto, "evaluate"→eval,
// "functionality"→function, "documented"→document, "window"/"token" as plain
// words, "monkey"→onkey). The size exceeds the armed window's small-document
// early-out (2*(maxCustomPatternLen+8+securityScanWindowSize)), forcing the
// rolling-window path where the fragment gate lives.
func genRealisticTriggerDoc() string {
	triggers := []string{
		"a detailed description of the event flow",
		"the authentication protocol reference",
		"evaluate the configuration policy",
		"core functionality overview",
		"a documented best practice note",
		"browser window resize handler notes",
		"session token rotation schedule",
		"the monkey jumped over the fence",
		"keyboard shortcuts documentation",
		"media playback metadata",
	}
	var sb strings.Builder
	sb.Grow(3000 * 62)
	sb.WriteByte('{')
	for i := 0; i < 2800; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `"key%d":{"value":%q,"n":%d}`, i, triggers[i%len(triggers)], i)
	}
	sb.WriteByte('}')
	return sb.String()
}

// armedGatePattern returns a custom pattern long enough to force the D-002
// window-growth branch (overlapSize >= securityScanWindowSize arms the
// fragment gate on every rolling validation).
func armedGatePattern() string {
	return strings.Repeat("A", securityScanWindowSize+232) // 33000 bytes
}

// newArmedGateValidator mirrors the BenchmarkValidateInput_LargeDoc_NoCache
// validator shape plus one oversized registered pattern that arms the gate.
func newArmedGateValidator(cfg Config) *securityValidator {
	sv := newSecurityValidator(
		cfg.MaxJSONSize, maxPathLength, cfg.MaxNestingDepthSecurity,
		cfg.FullSecurityScan, cfg.DisableDefaultPatterns, cfg.DetectDuplicateKeys,
		[]dangerousPattern{{pattern: armedGatePattern(), name: "bench-armed-gate"}},
		cfg.MaxObjectKeys, cfg.MaxArrayElements,
	)
	sv.disableValidationCache()
	return sv
}

// BenchmarkValidateInput_ArmedGate measures large-document validation with
// the fragment gate armed: every rolling validation runs hasPatternFragments
// over the full document, and with the round-2 table the benign trigger words
// above force a second full-document pattern scan. Group A tightens the
// fragment table so this workload stops paying the second scan.
func BenchmarkValidateInput_ArmedGate(b *testing.B) {
	doc := genRealisticTriggerDoc()
	sv := newArmedGateValidator(DefaultConfig())

	// Sanity: the trigger doc must validate clean (no enforced pattern hit),
	// otherwise the workload measures an error path, not the gate.
	if err := sv.validateJSONInput(doc); err != nil {
		b.Fatalf("trigger doc must validate clean: %v", err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := sv.validateJSONInput(doc); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkJSONLWriter_Write measures the per-line JSONL writer path on
// HTML-clean values: fast-encode, optional escape probe, buffer assembly,
// single Write. io.Discard keeps the measured work on encode/assembly.
func BenchmarkJSONLWriter_Write(b *testing.B) {
	line := map[string]any{
		"event":  "login",
		"user":   "alice-42",
		"host":   "10.0.0.7",
		"ms":     123,
		"active": true,
	}
	w := NewJSONLWriter(io.Discard)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := w.Write(line); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkJSONLWriter_Write_HTMLDirty measures the writer's HTML-escape
// branch: values that NeedHTMLEscapeBytes forces through the escape round
// trip (pooled escape buffer + string copy + line-buffer copy at baseline).
func BenchmarkJSONLWriter_Write_HTMLDirty(b *testing.B) {
	line := make(map[string]any, 100)
	for i := 0; i < 100; i++ {
		line[fmt.Sprintf("key%d", i)] = fmt.Sprintf("<b>value & %d</b> &gt; label %d", i, i)
	}
	w := NewJSONLWriter(io.Discard)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := w.Write(line); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkToJSONLString_100 measures ToJSONLString's assemble + final copy
// on a 100-element value slice.
func BenchmarkToJSONLString_100(b *testing.B) {
	data := make([]any, 100)
	for i := range data {
		data[i] = map[string]any{"id": i, "name": fmt.Sprintf("item-%d", i), "ok": true}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ToJSONLString(data); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSafeGet measures SafeGet on the cached hit path — the per-call
// fmt.Sprintf("%T", value) type-name construction sits inside this loop.
func BenchmarkSafeGet(b *testing.B) {
	doc := `{"user":{"profile":{"email":"alice@example.com","age":30}}}`
	processor, _ := New()
	defer processor.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := processor.SafeGet(doc, "user.profile.email")
		if !res.Exists {
			b.Fatal("expected hit")
		}
	}
}

// BenchmarkFlatExtractPhase_AB measures the skip in one process: "legacy"
// drives the retired full-pass-then-two-phase shape (legacyFlatExtractShape,
// sp001_perf_parity_test.go); "skip-first-pass" drives production. Same doc,
// same path, shared machine state.
func BenchmarkFlatExtractPhase_AB(b *testing.B) {
	processor, err := New()
	if err != nil {
		b.Fatal(err)
	}
	defer processor.Close()
	rp := newRecursiveProcessor(processor)

	doc := genFlatExtractDoc(20)
	data, err := processor.ParseAny(doc)
	if err != nil {
		b.Fatal(err)
	}
	const path = "orders{flat:items}[0:4]"

	b.Run("legacy-full-pass", func(b *testing.B) {
		b.ReportAllocs()
		var sink any
		for i := 0; i < b.N; i++ {
			r, err := legacyFlatExtractShape(rp, data, path)
			if err != nil {
				b.Fatal(err)
			}
			sink = r
		}
		if sink == nil {
			b.Fatal("unreachable sink")
		}
	})

	b.Run("skip-first-pass", func(b *testing.B) {
		b.ReportAllocs()
		var sink any
		for i := 0; i < b.N; i++ {
			r, err := rp.processRecursivelyWithOptions(data, path, opGet, nil, false)
			if err != nil {
				b.Fatal(err)
			}
			sink = r
		}
		if sink == nil {
			b.Fatal("unreachable sink")
		}
	})
}

// BenchmarkFlatExtractPhase_AB_Reverse is the same pair with the legs
// swapped. b.Run legs execute sequentially, so the second leg inherits the
// machine's thermal drift; running both orders cancels the ordering bias
// when the two files are read together (bench/sp001r3/NOTES.md).
func BenchmarkFlatExtractPhase_AB_Reverse(b *testing.B) {
	processor, err := New()
	if err != nil {
		b.Fatal(err)
	}
	defer processor.Close()
	rp := newRecursiveProcessor(processor)

	doc := genFlatExtractDoc(20)
	data, err := processor.ParseAny(doc)
	if err != nil {
		b.Fatal(err)
	}
	const path = "orders{flat:items}[0:4]"

	b.Run("skip-first-pass", func(b *testing.B) {
		b.ReportAllocs()
		var sink any
		for i := 0; i < b.N; i++ {
			r, err := rp.processRecursivelyWithOptions(data, path, opGet, nil, false)
			if err != nil {
				b.Fatal(err)
			}
			sink = r
		}
		if sink == nil {
			b.Fatal("unreachable sink")
		}
	})

	b.Run("legacy-full-pass", func(b *testing.B) {
		b.ReportAllocs()
		var sink any
		for i := 0; i < b.N; i++ {
			r, err := legacyFlatExtractShape(rp, data, path)
			if err != nil {
				b.Fatal(err)
			}
			sink = r
		}
		if sink == nil {
			b.Fatal("unreachable sink")
		}
	})
}

// BenchmarkJSONLWriter_Write_AB isolates Group D in one process:
// "legacy-string-roundtrip" drives the retired body (legacyJSONLWriteLine,
// sp001_perf_parity_test.go); "single-buffer" drives production. Run with
// both HTML-clean and HTML-dirty lines.
func BenchmarkJSONLWriter_Write_AB(b *testing.B) {
	clean := map[string]any{"event": "login", "user": "alice-42", "ms": 123, "ok": true}
	dirty := make(map[string]any, 100)
	for i := 0; i < 100; i++ {
		dirty[fmt.Sprintf("key%d", i)] = fmt.Sprintf("<b>value & %d</b> &gt; %d", i, i)
	}

	cases := []struct {
		name  string
		value any
	}{
		{"clean", clean},
		{"html-dirty", dirty},
	}

	for _, tc := range cases {
		b.Run("legacy-string-roundtrip/"+tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := legacyJSONLWriteLine(tc.value, true); err != nil {
					b.Fatal(err)
				}
			}
		})

		b.Run("single-buffer/"+tc.name, func(b *testing.B) {
			w := NewJSONLWriter(io.Discard)
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if err := w.Write(tc.value); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkFragmentGate_Armed_AB isolates the changed region: the trigger
// probe plus the conditional second scan, on the realistic trigger document.
// "legacy-fragment-probe" drives the retired table (legacyHasPatternFragments,
// sp001_perf_parity_test.go); "existence-scan" drives production. Detection
// parity on a real-pattern doc is asserted up front — both gates MUST find it.
func BenchmarkFragmentGate_Armed_AB(b *testing.B) {
	sv := newArmedGateValidatorForTest()

	doc := genRealisticTriggerDoc()
	if err := sv.validateJSONInput(doc); err != nil {
		b.Fatalf("trigger doc must validate clean: %v", err)
	}

	// Detection parity: a doc carrying a real pattern must trip BOTH gates.
	attackDoc := genRealisticTriggerDoc()
	attack := attackDoc[:96] + "<script>alert(1)</script>" + attackDoc[96:]
	if !legacyHasPatternFragments(attack) || !sv.hasEnforcedPatternOccurrence(attack) {
		b.Fatal("gate parity broken: real pattern must trip both trigger probes")
	}

	b.Run("legacy-fragment-probe", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if legacyHasPatternFragments(doc) {
				_ = sv.scanWindowForPatterns(doc, nil) // nil = empty global snapshot
			}
		}
	})

	b.Run("existence-scan", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if sv.hasEnforcedPatternOccurrence(doc) {
				_ = sv.scanWindowForPatterns(doc, nil) // nil = empty global snapshot
			}
		}
	})
}
