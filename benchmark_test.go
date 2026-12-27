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
// (the former generateLargeJSONArray/generateLargeJSONObject one-line aliases of the
// test_helpers_test.go generators were inlined)
// ----------------------------------------------------------------------------

// BenchmarkLargeJSON_Get consolidates the four same-body large-JSON Get
// benchmarks (2 generators x {default, CacheSharedResults}) into sub-benches:
//
//	BenchmarkLargeJSON_Get/array1000_default
//	BenchmarkLargeJSON_Get/array1000_cache
//	BenchmarkLargeJSON_Get/object1000_default
//	BenchmarkLargeJSON_Get/object1000_cache
//
// The `cache` variants enable Config.CacheSharedResults: on cache hits the defensive deep copy
// (the dominant cost of the default benchmarks) is skipped, so repeated root Gets return
// shared references directly.
func BenchmarkLargeJSON_Get(b *testing.B) {
	cases := []struct {
		name   string
		body   func(size int) string
		shared bool
	}{
		{"array1000_default", genJSONArrayRaw, false},
		{"array1000_cache", genJSONArrayRaw, true},
		{"object1000_default", genJSONObject, false},
		{"object1000_cache", genJSONObject, true},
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
	jsonStr := genJSONArrayRaw(10000)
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
	jsonData := genJSONArrayRaw(1000)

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
	jsonData := genJSONArrayRaw(10000)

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

// BenchmarkValidatePathNormal and BenchmarkValidatePathComplex (moved from security_test.go
// ) measure the file-path security pipeline (validateFilePath)
// on a plain and a multi-segment path.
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

func BenchmarkDeepNesting_Parse_10(b *testing.B) {
	jsonStr := genNestedJSONDynamicKeys(10)
	processor, _ := New()
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = processor.Get(jsonStr, ".")
	}
}

func BenchmarkDeepNesting_Parse_50(b *testing.B) {
	jsonStr := genNestedJSONDynamicKeys(50)
	processor, _ := New()
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = processor.Get(jsonStr, ".")
	}
}

func BenchmarkDeepNesting_Navigate_10(b *testing.B) {
	jsonStr := genNestedJSONDynamicKeys(10)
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

// BenchmarkSet_Simple measures the production Set path
func BenchmarkSet_Simple(b *testing.B) {
	processor, _ := New()
	defer processor.Close()

	jsonStr := `{"name":"test","age":30,"active":true}`
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_, _ = processor.Set(jsonStr, "name", "updated")
	}
}

// BenchmarkDelete_Simple measures the production Delete path
func BenchmarkDelete_Simple(b *testing.B) {
	processor, _ := New()
	defer processor.Close()

	jsonStr := `{"name":"test","age":30,"active":true}`
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_, _ = processor.Delete(jsonStr, "name")
	}
}

// BenchmarkRegularSliceIteration and BenchmarkRegularMapIteration (plain Go range loops
// "for comparison with pooled iterator") were deleted in the cleanup: no pooled-iterator
// benchmark exists to compare against, so they measured only the Go runtime.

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
// These paths exercise the per-handler []error and []any slice allocations in recursive.go —
// the controllable allocation surface identified by pprof (the dominant cost, encoding/json
// parsing, is not controllable).
// ============================================================================

// BenchmarkGet_PropertyOverArray exercises handlePropertySegmentUnified's []any
// (distributed) branch: Get("name") over a root array of objects collects one
// result per element and allocates a local []error buffer per call.
func BenchmarkGet_PropertyOverArray_100(b *testing.B) {
	jsonStr := genJSONArrayRaw(100)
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
	jsonStr := genJSONArrayRaw(100)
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
	jsonStr := genJSONArrayRaw(100)
	processor, _ := New()
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = processor.Get(jsonStr, "[0:50]")
	}
}

// ============================================================================ P-001 OPTIMIZATION
// BENCHMARKS These exercise paths that the benchmarks above cannot see: distinct inputs (the
// validation cache is bypassed, so the security scan actually runs) and the encode paths changed
// by the P-001 round (single-pass bytes fast path, single-key map encoding, SetMultiple
// without defensive deep copy).
// ============================================================================

// genDistinctInputs builds n distinct small JSON objects. More than securityCacheHighWatermark
// (8000) entries are produced so a cycling benchmark reader misses the validation cache
// on (nearly) every iteration — the steady state of real-world workloads that never
// repeat an input.
func genDistinctInputs(n int) []string {
	inputs := make([]string, n)
	for i := 0; i < n; i++ {
		inputs[i] = fmt.Sprintf(`{"id":%d,"name":"user%d","note":"plain data %d","active":true}`, i, i, i)
	}
	return inputs
}

// BenchmarkGet_DistinctInputs measures Get over never-repeated inputs: the validation scan,
// hashing, parse, and navigation all run on every iteration (the validation
// cache cannot short-circuit).
func BenchmarkGet_DistinctInputs(b *testing.B) {
	inputs := genDistinctInputs(securityCacheHighWatermark + 200)
	processor, _ := New()
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = processor.Get(inputs[i%len(inputs)], "name")
	}
}

// BenchmarkValidateInput_Distinct isolates the input validation pipeline (UTF-8, security pattern
// scan, structure, depth, container counts) on distinct inputs,
// without parse/cache/navigation costs.
func BenchmarkValidateInput_Distinct(b *testing.B) {
	inputs := genDistinctInputs(securityCacheHighWatermark + 200)
	processor, _ := New()
	defer processor.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = processor.validateInput(inputs[i%len(inputs)])
	}
}

// BenchmarkValidateInput_LargeDoc_NoCache isolates the security scan pipeline on a ~100KB
// document with the validation cache disabled (the transient validator shape
// validateInputForOptions uses for per-call configs) — the only regime
// in which the rolling-window scan and the armed-gate masking net (security.go, >2×window
// documents) actually run. The existing ValidateInput_Distinct uses ~80-byte documents,
// which return at the small-document early-out and never reach the large-document machinery
// this benchmark guards.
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

// BenchmarkEncode_SimpleMap covers the encodeWithConfigToBytes fast
// path (governance + config handling + FastEncoder single-pass bytes output).
func BenchmarkEncode_SimpleMap(b *testing.B) {
	processor, _ := New()
	defer processor.Close()

	data := map[string]any{
		"name":   "test",
		"age":    30,
		"active": true,
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = processor.Encode(data)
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

// ---------------------------------------------------------------------------- Cache-keyed
// operation benchmarks (P-001 round 2) These exercise the validate → cache-key → cache-hit steady
// state of the non-Get cache consumers (PreParse/Prettify/Compact/Valid) on a large document,
// where the per-operation FNV scan of the input is a visible share of the total cost.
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
// replacing the parse with an allocation-free syntax scan.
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

// BenchmarkPrettify_Large_NoCache is Prettify with result caching disabled, so the measurement
// covers the real work (validation + syntax gate + reformat) rather than a cache hit.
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

// BenchmarkCompiledPathCache_Churn drives the global-shape compiled-path cache past its capacity
// with never-repeating paths: every insert at capacity pays the FIFO eviction. pooling candidate:
// the eviction is an O(n) shift per insert (copy(order, order[1:])).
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

// BenchmarkParallelIterator_ForEach_10k measures the dispatch cost of the goroutine-per-item
// design with a trivial callback (pure scheduling overhead, no user work): 10k items, 8 workers.
// persistent worker pool would amortize per-item goroutine spawn.
func BenchmarkParallelIterator_ForEach_10k(b *testing.B) {
	data := make([]any, 10000)
	for i := range data {
		data[i] = i
	}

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

// --- audit benchmarks ---

// ============================================================================
// fast-line round-2 benchmarks
//
// These cover paths the existing suite cannot see: mutation-path cache
// invalidation on a POPULATED cache (the existing Concurrent_Set never
// populates the cache, so it only exercises the empty-cache fast exit),
// the HTML-dirty encode branch, and the flat-extract two-phase navigation.
// Each benchmark guards one optimization group of this round.
// ============================================================================

// populateResultCache fills the result cache with docs×paths entries using distinct small
// documents (genDistinctInputs keeps the validation cache from absorbing the Get cost)
// and returns one representative document.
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

// BenchmarkDelete_PopulatedCache mirrors BenchmarkSet_PopulatedCache
// for the Delete mutation path.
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

// BenchmarkConcurrent_GetSetMixed drives the realistic read-modify-write cache churn: concurrent
// Get repopulates what concurrent Set invalidates, so the invalidation sweep runs
// against a non-empty cache throughout.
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

// genFlatExtractDoc builds {"orders":[{"id":i,"items":[0..9]},...]} — a container array whose
// flat-extracted field is itself an array.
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
// fast-line round-3 benchmarks
//
// Each benchmark guards a path the round targets:
//
// BenchmarkValidateInput_ArmedGate  — armed-gate validation workload
// (Group A: window over-scan regime)
// BenchmarkJSONLWriter_Write   — JSONL writer copy chain (Group D)
// BenchmarkJSONLWriter_Write_HTMLDirty — writer HTML-escape branch (Group D)
// BenchmarkToJSONLString_100   — ToJSONLString final copy (Group D2)
// BenchmarkSafeGet      — SafeGet %T type name (Group E)
// ============================================================================

// genRealisticTriggerDoc builds a ~170KB flat object of benign English prose. Its size exceeds
// the armed window's small-document early-out (2*(maxCustomPatternLen+8+securityScanWindowSize)),
// forcing the rolling-window path. With the gate armed (newArmedGateValidator's 33KB registered
// pattern), windows grow to ~2x the default and stride 32KB, so every byte lands in ~2.27
// windows — the over-scan volume this benchmark guards. The prose's threat-shaped words
// ("description", "evaluate", "monkey", ...) exercise the probe/recording fast paths: none
// contains a full enforced pattern, so no occurrence walks engage.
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

// armedGatePattern returns a custom pattern long enough to force the window-growth branch
// (overlapSize >= securityScanWindowSize arms the gate's masking net on every rolling validation).
func armedGatePattern() string {
	return strings.Repeat("A", securityScanWindowSize+232) // 33000 bytes
}

// newArmedGateValidator mirrors the BenchmarkValidateInput_LargeDoc_NoCache
// validator shape plus one oversized registered pattern (33KB) that forces window growth and
// arms the gate (overlapSize >= securityScanWindowSize) in scanWithRollingWindow.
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

// BenchmarkValidateInput_ArmedGate measures large-document validation with the gate armed:
// the dominant cost is window over-scan (~2.27x doc bytes — the price of straddle coverage for
// the 33KB registered pattern; overlap math is not reducible without changing coverage), plus
// the armed full-document probe. Since the probe was fused into the rolling pass's first-hit
// flags, the probe pass is free and the benchmark guards the remaining over-scan.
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

// BenchmarkJSONLWriter_Write measures the per-line JSONL writer path on HTML-clean values:
// fast-encode, optional escape probe, buffer assembly, single Write. io.Discard keeps
// the measured work on encode/assembly.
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

// BenchmarkJSONLWriter_Write_HTMLDirty measures the writer's HTML-escape branch: values carrying
// raw <, >, & exercise the fused in-encode HTML escaping — pre-fusion these forced
// the NeedsHTMLEscapeBytes scan + HTMLEscapeBytes re-copy round trip.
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

// ----------------------------------------------------------------------------
// JSONL STREAMING BENCHMARKS
// The streaming-read engines (StreamJSONL family, StreamLinesInto) had no
// benchmark coverage before the JSONL audit; these anchor the F5a copy-elimination
// and F3 parallel-decode A/B comparisons (paired alternating-binary protocol,
// see changes.log fast-line).
// ----------------------------------------------------------------------------

// generateJSONLInput builds a deterministic JSONL document of n lines
// (~90 bytes/line) for the streaming benchmarks.
func generateJSONLInput(n int) string {
	var sb strings.Builder
	sb.Grow(n * 96)
	for i := 0; i < n; i++ {
		fmt.Fprintf(&sb, `{"id":%d,"name":"user-%d","tags":["a","b"],"score":12.75,"active":true}`+"\n", i, i)
	}
	return sb.String()
}

func BenchmarkStreamJSONL_100k(b *testing.B) {
	input := generateJSONLInput(100000)
	processor, _ := New()
	defer processor.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		err := processor.StreamJSONL(strings.NewReader(input), func(_ int, _ *IterableValue) error {
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStreamJSONL_100k_PreserveNumbers(b *testing.B) {
	input := generateJSONLInput(100000)
	cfg := DefaultConfig()
	cfg.PreserveNumbers = true
	processor, _ := New(cfg)
	defer processor.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		err := processor.StreamJSONL(strings.NewReader(input), func(_ int, _ *IterableValue) error {
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStreamJSONLParallel_100k(b *testing.B) {
	input := generateJSONLInput(100000)
	processor, _ := New()
	defer processor.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		err := processor.StreamJSONLParallel(strings.NewReader(input), 4, func(_ int, _ *IterableValue) error {
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStreamJSONLParallel_100k_PreserveNumbers(b *testing.B) {
	input := generateJSONLInput(100000)
	cfg := DefaultConfig()
	cfg.PreserveNumbers = true
	processor, _ := New(cfg)
	defer processor.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		err := processor.StreamJSONLParallel(strings.NewReader(input), 4, func(_ int, _ *IterableValue) error {
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStreamJSONLParallel8_100k(b *testing.B) {
	input := generateJSONLInput(100000)
	processor, _ := New()
	defer processor.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		err := processor.StreamJSONLParallel(strings.NewReader(input), 8, func(_ int, _ *IterableValue) error {
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStreamLinesInto_100k_PreserveNumbers(b *testing.B) {
	input := generateJSONLInput(100000)
	cfg := DefaultConfig()
	cfg.PreserveNumbers = true

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := StreamLinesInto[map[string]any](strings.NewReader(input), nil, cfg); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkStreamLinesInto_100k_Default exercises the non-preserve typed decode
// (map[string]any target → the tryFastLineDecode branch; struct targets would keep
// the stdlib route).
func BenchmarkStreamLinesInto_100k_Default(b *testing.B) {
	input := generateJSONLInput(100000)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := StreamLinesInto[map[string]any](strings.NewReader(input), nil); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkDecodePreservingTypedStages isolates decodePreservingTypedBytes'
// two stages for non-*any targets: stage A = decode-to-any (Number
// preserving), stage B = re-encode + preservingUnmarshal into the typed
// target. The full path's cost minus stage A's cost is the double-encode
// overhead — the measurement deciding whether a single-pass typed
// decoder is worth building.
func BenchmarkDecodePreservingTypedStages(b *testing.B) {
	line := []byte(`{"id":123,"name":"user-123","tags":["a","b"],"score":12.75,"active":true}`)
	dec := newNumberPreservingDecoder(true)

	b.Run("A_decodeToAny", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := dec.decodeToAnyBytes(line); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("B_full_typed_map", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			var m map[string]any
			if err := decodePreservingTypedBytes(line, &m, false); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("C_stdlib_unmarshal_map", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			var m map[string]any
			if err := json.Unmarshal(line, &m); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// ---------------------------------------------------------------------------- NUMBER-LITERAL
// ENCODE BENCHMARKS The root Number (string-kind literal holder) historically detoured
// through encodeSlow/stdlib per leaf on the fast encoder (internal cannot import the root type).
// RootNumber vs StdNumber isolates that detour's cost — identical tree shape, only the leaf type
// differs.
// ----------------------------------------------------------------------------

func genNumberLeafMap[V any](n int, f func(i int) V) map[string]any {
	m := make(map[string]any, n)
	for i := 0; i < n; i++ {
		m[fmt.Sprintf("k%04d", i)] = f(i)
	}
	return m
}

func BenchmarkNumberTree_RootNumber(b *testing.B) {
	tree := genNumberLeafMap(1000, func(i int) Number { return Number(fmt.Sprintf("%d.5", i)) })

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e := internal.GetEncoder()
		if err := e.EncodeValue(tree); err != nil {
			b.Fatal(err)
		}
		internal.PutEncoder(e)
	}
}

func BenchmarkNumberTree_StdNumber(b *testing.B) {
	tree := genNumberLeafMap(1000, func(i int) json.Number { return json.Number(fmt.Sprintf("%d.5", i)) })

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e := internal.GetEncoder()
		if err := e.EncodeValue(tree); err != nil {
			b.Fatal(err)
		}
		internal.PutEncoder(e)
	}
}

func BenchmarkNumberTree_Float64(b *testing.B) {
	tree := genNumberLeafMap(1000, func(i int) float64 { return float64(i) + 0.5 })

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e := internal.GetEncoder()
		if err := e.EncodeValue(tree); err != nil {
			b.Fatal(err)
		}
		internal.PutEncoder(e)
	}
}

// genNumberHeavyDoc builds {"k0000":0.5,...} — a flat, number-only document
// for the PreserveNumbers Set end-to-end comparison (parse produces Number
// leaves; the mutation re-encode walks every one of them).
func genNumberHeavyDoc(n int) string {
	doc := make([]byte, 0, n*16)
	doc = append(doc, '{')
	for i := 0; i < n; i++ {
		if i > 0 {
			doc = append(doc, ',')
		}
		doc = append(doc, fmt.Sprintf(`"k%04d":%d.5`, i, i)...)
	}
	doc = append(doc, '}')
	return string(doc)
}

func BenchmarkSet_PreserveNumbers_NumberHeavy(b *testing.B) {
	doc := genNumberHeavyDoc(500)
	cfg := DefaultConfig()
	cfg.PreserveNumbers = true
	processor, _ := New(cfg)
	defer processor.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := processor.Set(doc, "k0001", 42); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSet_NoPreserve_NumberHeavy(b *testing.B) {
	doc := genNumberHeavyDoc(500)
	processor, _ := New()
	defer processor.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := processor.Set(doc, "k0001", 42); err != nil {
			b.Fatal(err)
		}
	}
}

// --- Benchmarks moved from core_test.go (benchmarks live in benchmark_test.go) ---

func BenchmarkHandlePropertyAccess(b *testing.B) {
	processor, _ := New()
	defer processor.Close()

	data := map[string]any{
		"name":  "Alice",
		"age":   30,
		"email": "alice@example.com",
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = processor.handlePropertyAccess(data, "name")
	}
}

func BenchmarkJSONPointerEscape(b *testing.B) {
	input := "user~/name/with~special/chars"
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = internal.EscapeJSONPointer(input)
	}
}

// BenchmarkGetCompiled_RepeatedAccess measures repeated GetCompiled on one fixed document
// and one compiled path — the shape GetCompiled exists for. The parse-cache reuse gate
// (2026-12-25) makes the second and later calls consult the shared parse cache instead of
// re-validating and re-unmarshaling the document per call.
func BenchmarkGetCompiled_RepeatedAccess(b *testing.B) {
	p, err := New()
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	cp, err := p.CompilePath("user.name")
	if err != nil {
		b.Fatal(err)
	}
	defer cp.Release()

	doc := `{"user":{"name":"Alice","age":30},"items":[1,2,3]}`
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := p.GetCompiled(doc, cp); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkCompact_EscapeDense measures Compact on a document whose string body is one long
// escaped-backslash run: the adversarial input class for the string bulk-copy scan (each escape
// must not force a rescan of the string tail — the pass must stay linear in the input size).
func BenchmarkCompact_EscapeDense(b *testing.B) {
	processor, _ := New()
	defer processor.Close()

	doc := `{"a":"` + strings.Repeat(`\\`, 100000) + `"}`
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_, _ = processor.Compact(doc)
	}
}

// BenchmarkCompact_CleanString is the control row: same body size, no escapes.
func BenchmarkCompact_CleanString(b *testing.B) {
	processor, _ := New()
	defer processor.Close()

	doc := `{"a":"` + strings.Repeat("x", 200000) + `"}`
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_, _ = processor.Compact(doc)
	}
}
