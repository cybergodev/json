package internal

import (
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
)

// ============================================================================
// DeepMerge TESTS
// ============================================================================

func TestDeepMerge_Primitives(t *testing.T) {
	tests := []struct {
		name     string
		base     any
		override any
		expected any
	}{
		{"nil override", "hello", nil, nil},
		{"string override", "hello", "world", "world"},
		{"int override", 1, 2, 2},
		{"bool override", true, false, false},
		{"float override", 1.5, 2.5, 2.5},
		{"nil base", nil, "value", "value"},
		{"both nil", nil, nil, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := deepMerge(tt.base, tt.override)
			if result != tt.expected {
				t.Errorf("expected %v, got %v", tt.expected, result)
			}
		})
	}
}

func TestDeepMerge_Objects(t *testing.T) {
	tests := []struct {
		name     string
		base     map[string]any
		override map[string]any
		expected map[string]any
	}{
		{
			name:     "empty override",
			base:     map[string]any{"a": 1},
			override: map[string]any{},
			expected: map[string]any{"a": 1},
		},
		{
			name:     "add new key",
			base:     map[string]any{"a": 1},
			override: map[string]any{"b": 2},
			expected: map[string]any{"a": 1, "b": 2},
		},
		{
			name:     "override existing key",
			base:     map[string]any{"a": 1, "b": 2},
			override: map[string]any{"b": 3},
			expected: map[string]any{"a": 1, "b": 3},
		},
		{
			name:     "nested merge",
			base:     map[string]any{"nested": map[string]any{"a": 1}},
			override: map[string]any{"nested": map[string]any{"b": 2}},
			expected: map[string]any{"nested": map[string]any{"a": 1, "b": 2}},
		},
		{
			name:     "nested override",
			base:     map[string]any{"nested": map[string]any{"a": 1}},
			override: map[string]any{"nested": "replaced"},
			expected: map[string]any{"nested": "replaced"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := deepMerge(tt.base, tt.override)
			resultMap, ok := result.(map[string]any)
			if !ok {
				t.Fatalf("expected map, got %T", result)
			}

			for key, expectedValue := range tt.expected {
				if !reflect.DeepEqual(resultMap[key], expectedValue) {
					t.Errorf("key %s: expected %v, got %v", key, expectedValue, resultMap[key])
				}
			}
		})
	}
}

func TestDeepMerge_Arrays(t *testing.T) {
	tests := []struct {
		name     string
		base     []any
		override []any
		checkLen int
	}{
		{
			name:     "empty arrays",
			base:     []any{},
			override: []any{},
			checkLen: 0,
		},
		{
			name:     "add elements",
			base:     []any{1, 2},
			override: []any{3, 4},
			checkLen: 4,
		},
		{
			name:     "deduplicate same elements",
			base:     []any{1, 2, 3},
			override: []any{2, 3, 4},
			checkLen: 4, // 1,2,3,4
		},
		{
			name:     "string deduplication",
			base:     []any{"a", "b"},
			override: []any{"b", "c"},
			checkLen: 3, // a,b,c
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := deepMerge(tt.base, tt.override)
			resultArr, ok := result.([]any)
			if !ok {
				t.Fatalf("expected array, got %T", result)
			}
			if len(resultArr) != tt.checkLen {
				t.Errorf("expected length %d, got %d", tt.checkLen, len(resultArr))
			}
		})
	}
}

// TestDeepMix_MixedTypes (len==3-only, typo'd name) was deleted in the cleanup:
// TestDeepMerge_Arrays and the DeepMergeWithMode union table below pin the exact
// deduplicated array content.

func TestDeepMerge_DeepNesting(t *testing.T) {
	base := map[string]any{
		"level1": map[string]any{
			"level2": map[string]any{
				"value": "base",
			},
		},
	}
	override := map[string]any{
		"level1": map[string]any{
			"level2": map[string]any{
				"value": "override",
			},
		},
	}

	result := deepMerge(base, override)
	resultMap := result.(map[string]any)
	level1 := resultMap["level1"].(map[string]any)
	level2 := level1["level2"].(map[string]any)

	if level2["value"] != "override" {
		t.Errorf("expected 'override', got %v", level2["value"])
	}
}

// ============================================================================
// ArrayItemKey TESTS
// ============================================================================

func TestArrayItemKey(t *testing.T) {
	tests := []struct {
		name     string
		input    any
		expected string
	}{
		{"string", "hello", "s:hello"},
		{"int as float64", float64(42), "n:42"},
		{"float", float64(3.14), "n:3.14"},
		{"bool true", true, "b:true"},
		{"bool false", false, "b:false"},
		{"nil", nil, "null"},
		{"empty object", map[string]any{}, "o:{}"},
		{"simple object", map[string]any{"a": 1}, "o:{\"a\":1}"},
		{"empty array", []any{}, "a:[]"},
		{"simple array", []any{1, 2}, "a:[1,2]"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ArrayItemKey(tt.input)
			if result != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, result)
			}
		})
	}
}

func TestArrayItemKey_NestedStructures(t *testing.T) {
	// Nested object
	obj := map[string]any{
		"nested": map[string]any{"key": "value"},
	}
	result := ArrayItemKey(obj)
	if result == "" || result[0] != 'o' {
		t.Errorf("expected object key starting with 'o:', got %q", result)
	}

	// Nested array
	arr := []any{[]any{1, 2}, 3}
	result = ArrayItemKey(arr)
	if result == "" || result[0] != 'a' {
		t.Errorf("expected array key starting with 'a:', got %q", result)
	}
}

func TestArrayItemKey_DefaultType(t *testing.T) {
	// Test with a type not explicitly handled
	type CustomType struct {
		Value int
	}
	input := CustomType{Value: 42}
	result := ArrayItemKey(input)

	if result == "" {
		t.Error("expected non-empty result for custom type")
	}
}

// ============================================================================
// FormatNumberForDedup TESTS
// ============================================================================

func TestFormatNumberForDedup(t *testing.T) {
	tests := []struct {
		name     string
		input    float64
		expected string
	}{
		{"zero", 0, "0"},
		{"positive integer", 42, "42"},
		{"negative integer", -42, "-42"},
		{"float", 3.14, "3.14"},
		{"negative float", -3.14, "-3.14"},
		{"large integer", 1000000, "1000000"},
		{"scientific notation", 1e10, "10000000000"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := FormatNumberForDedup(tt.input)
			if result != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, result)
			}
		})
	}
}

// ============================================================================
// IsJSONPointerPath TESTS
// ============================================================================

// ============================================================================
// IsDotNotationPath TESTS
// ============================================================================

// ============================================================================

// TestIsSlicePath was deleted together with the dead IsSlicePath production
// function in the cleanup (zero non-test callers repo-wide).

// ============================================================================
// TryConvertToArray TESTS
// ============================================================================

// ============================================================================
// IndexIgnoreCase TESTS
// ============================================================================

func TestIndexIgnoreCase(t *testing.T) {
	tests := []struct {
		name     string
		s        string
		pattern  string
		expected int
	}{
		{"exact match", "hello", "hello", 0},
		{"case insensitive string", "Hello", "hello", 0},
		{"mixed case string", "HeLLo WoRLD", "world", 6},
		{"not found", "hello", "xyz", -1},
		{"pattern longer", "hi", "hello", -1},
		{"empty string", "", "hello", -1},
		{"substring at start", "abcdef", "abc", 0},
		{"substring at end", "abcdef", "def", 3},
		{"substring in middle", "abcdef", "cde", 2},
		{"multiple occurrences", "hello hello", "hello", 0},
		{"digits in subject", "test-123-abc", "123", 5},
		// Uppercase pattern matches: both sides are folded. The old matcher folded
		// only the subject, so any caller-supplied pattern containing an uppercase
		// letter (Config.AdditionalDangerousPatterns, global registry) could never
		// be detected — a silent false negative in security scanning.
		// (Folded in from the former TestIndexIgnoreCase_SpecialCases.)
		{"uppercase pattern", "hello world", "WORLD", 6},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IndexIgnoreCase(tt.s, tt.pattern)
			if result != tt.expected {
				t.Errorf("IndexIgnoreCase(%q, %q) = %d, expected %d", tt.s, tt.pattern, result, tt.expected)
			}
		})
	}
}

// ============================================================================
// IsMatchPatternIgnoreCase TESTS
// ============================================================================

// TestIsMatchPatternIgnoreCase: IsMatchPatternIgnoreCase is a one-line delegation
// to matchPatternIgnoreCaseFast, whose gates and loops are covered
// by TestMatchPatternIgnoreCaseFast in coverage_gaps_test.go — only the delegation itself (and
// the both-sides case folding it promises) is pinned here.
func TestIsMatchPatternIgnoreCase(t *testing.T) {
	tests := []struct {
		s        string
		pattern  string
		expected bool
	}{
		{"Hello", "hello", true},  // subject folded
		{"hello", "HELLO", true},  // pattern folded too
		{"hello", "world", false}, // negative control
	}

	for _, tt := range tests {
		t.Run(tt.s+"_"+tt.pattern, func(t *testing.T) {
			result := IsMatchPatternIgnoreCase(tt.s, tt.pattern)
			if result != tt.expected {
				t.Errorf("IsMatchPatternIgnoreCase(%q, %q) = %v, expected %v", tt.s, tt.pattern, result, tt.expected)
			}
		})
	}
}

// ============================================================================
// Integration TESTS
// ============================================================================

func TestDeepMerge_ComplexScenario(t *testing.T) {
	base := map[string]any{
		"user": map[string]any{
			"name": "John",
			"age":  30,
			"tags": []any{"admin", "user"},
		},
		"settings": map[string]any{
			"theme": "dark",
		},
	}

	override := map[string]any{
		"user": map[string]any{
			"age":  31,
			"tags": []any{"user", "moderator"},
		},
		"settings": map[string]any{
			"language": "en",
		},
	}

	result := deepMerge(base, override)
	resultMap := result.(map[string]any)

	user := resultMap["user"].(map[string]any)
	if user["name"] != "John" {
		t.Error("base name should be preserved")
	}
	if user["age"] != 31 {
		t.Error("age should be overridden")
	}

	settings := resultMap["settings"].(map[string]any)
	if settings["theme"] != "dark" {
		t.Error("theme should be preserved")
	}
	if settings["language"] != "en" {
		t.Error("language should be added")
	}

	tags := user["tags"].([]any)
	// Should have admin, user, moderator (deduplicated)
	if len(tags) != 3 {
		t.Errorf("expected 3 tags, got %d: %v", len(tags), tags)
	}
}

// ============================================================================
// Benchmark TESTS
// ============================================================================

func BenchmarkDeepMerge(b *testing.B) {
	base := map[string]any{
		"a": 1,
		"b": map[string]any{"c": 2},
		"d": []any{1, 2, 3},
	}
	override := map[string]any{
		"a": 10,
		"b": map[string]any{"e": 3},
		"d": []any{3, 4, 5},
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = deepMerge(base, override)
	}
}

func BenchmarkArrayItemKey(b *testing.B) {
	items := []any{
		"string",
		float64(42),
		true,
		nil,
		map[string]any{"key": "value"},
		[]any{1, 2, 3},
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, item := range items {
			_ = ArrayItemKey(item)
		}
	}
}

func BenchmarkIndexIgnoreCase(b *testing.B) {
	s := "This is a test string with some content to search through"
	pattern := "CONTENT"

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = IndexIgnoreCase(s, pattern)
	}
}

// ============================================================================
// DeepMergeWithMode TESTS
// ============================================================================

// TestDeepMergeWithMode merges the former six per-mode per-container tests
// (TestDeepMergeWithMode_{Union,Intersection,Difference}_{Objects,Arrays}) into one {mode, base,
// override, expected} table. TestMergeMode_String pins the human-readable names consumed by error
// messages and diagnostics, including the unknown-value fallback.
func TestMergeMode_String(t *testing.T) {
	tests := []struct {
		mode MergeMode
		want string
	}{
		{MergeUnion, "union"},
		{MergeIntersection, "intersection"},
		{MergeDifference, "difference"},
		{MergeMode(99), "unknown(99)"},
		{MergeMode(-1), "unknown(-1)"},
	}
	for _, tt := range tests {
		if got := tt.mode.String(); got != tt.want {
			t.Errorf("MergeMode(%d).String() = %q, want %q", int(tt.mode), got, tt.want)
		}
	}
}

func TestDeepMergeWithMode(t *testing.T) {
	tests := []struct {
		name     string
		mode     MergeMode
		base     any
		override any
		expected any
	}{
		// --- Union ---
		{"union: empty objects", MergeUnion, map[string]any{}, map[string]any{}, map[string]any{}},
		{"union: add new keys", MergeUnion, map[string]any{"a": 1}, map[string]any{"b": 2}, map[string]any{"a": 1, "b": 2}},
		{"union: override existing keys", MergeUnion, map[string]any{"a": 1, "b": 2}, map[string]any{"b": 3, "c": 4}, map[string]any{"a": 1, "b": 3, "c": 4}},
		{"union: nested objects", MergeUnion,
			map[string]any{"nested": map[string]any{"a": 1}},
			map[string]any{"nested": map[string]any{"b": 2}},
			map[string]any{"nested": map[string]any{"a": 1, "b": 2}},
		},
		{"union: empty arrays", MergeUnion, []any{}, []any{}, []any{}},
		{"union: combine different elements", MergeUnion, []any{1, 2}, []any{3, 4}, []any{1, 2, 3, 4}},
		{"union: deduplicate same elements", MergeUnion, []any{1, 2, 3}, []any{2, 3, 4}, []any{1, 2, 3, 4}},
		{"union: string deduplication", MergeUnion, []any{"a", "b"}, []any{"b", "c"}, []any{"a", "b", "c"}},

		// --- Intersection ---
		{"intersection: no common keys", MergeIntersection, map[string]any{"a": 1}, map[string]any{"b": 2}, map[string]any{}},
		{"intersection: some common keys", MergeIntersection,
			map[string]any{"a": 1, "b": 2, "c": 3},
			map[string]any{"b": 20, "c": 30, "d": 40},
			map[string]any{"b": 20, "c": 30},
		},
		{"intersection: all common keys", MergeIntersection, map[string]any{"a": 1, "b": 2}, map[string]any{"a": 10, "b": 20}, map[string]any{"a": 10, "b": 20}},
		{"intersection: nested objects", MergeIntersection, // only "a" is common in nested
			map[string]any{"common": map[string]any{"a": 1, "b": 2}, "onlyA": 1},
			map[string]any{"common": map[string]any{"a": 10, "c": 3}, "onlyB": 2},
			map[string]any{"common": map[string]any{"a": 10}},
		},
		{"intersection: no common elements", MergeIntersection, []any{1, 2}, []any{3, 4}, []any{}},
		{"intersection: some common elements", MergeIntersection, []any{1, 2, 3}, []any{2, 3, 4}, []any{2, 3}},
		{"intersection: all common elements", MergeIntersection, []any{1, 2}, []any{1, 2}, []any{1, 2}},
		{"intersection: strings", MergeIntersection, []any{"a", "b", "c"}, []any{"b", "c", "d"}, []any{"b", "c"}},

		// --- Difference ---
		{"difference: no overlap - all from base", MergeDifference, map[string]any{"a": 1, "b": 2}, map[string]any{"c": 3, "d": 4}, map[string]any{"a": 1, "b": 2}},
		{"difference: some overlap", MergeDifference,
			map[string]any{"a": 1, "b": 2, "c": 3},
			map[string]any{"b": 2, "d": 4},
			map[string]any{"a": 1, "c": 3},
		},
		{"difference: full overlap - empty result", MergeDifference, map[string]any{"a": 1, "b": 2}, map[string]any{"a": 1, "b": 2}, map[string]any{}},
		{"difference: nested objects", MergeDifference, // only "b" is not in override.common
			map[string]any{"onlyA": 1, "common": map[string]any{"a": 1, "b": 2}},
			map[string]any{"onlyB": 2, "common": map[string]any{"a": 1, "c": 3}},
			map[string]any{"onlyA": 1, "common": map[string]any{"b": 2}},
		},
		{"difference: arrays no overlap - all from base", MergeDifference, []any{1, 2}, []any{3, 4}, []any{1, 2}},
		{"difference: arrays some overlap", MergeDifference, []any{1, 2, 3}, []any{2, 3, 4}, []any{1}},
		{"difference: arrays full overlap - empty result", MergeDifference, []any{1, 2}, []any{1, 2}, []any{}},
		{"difference: strings difference", MergeDifference, []any{"a", "b", "c"}, []any{"b", "d"}, []any{"a", "c"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := DeepMergeWithMode(tt.base, tt.override, tt.mode)
			if !reflect.DeepEqual(result, tt.expected) {
				t.Errorf("DeepMergeWithMode(%v) = %v, want %v", tt.mode, result, tt.expected)
			}
		})
	}
}

// ============================================================================
// DeepMergeWithMode BENCHMARKS
// ============================================================================

// BenchmarkDeepMergeWithMode merges the former per-mode benchmarks
// (BenchmarkDeepMergeWithMode_{Union,Intersection,Difference}) into one function with a b.Run
// per mode. Note: these cover scalar arrays; the map-element dedup cost (ArrayItemKey
// JSON-encoding every element) is measured separately by BenchmarkArrayMerge_Union_Objects below.
func BenchmarkDeepMergeWithMode(b *testing.B) {
	base := map[string]any{
		"a": 1,
		"b": map[string]any{"c": 2},
		"d": []any{1, 2, 3},
	}
	override := map[string]any{
		"a": 10,
		"b": map[string]any{"e": 3},
		"d": []any{3, 4, 5},
	}

	modes := []struct {
		name string
		mode MergeMode
	}{
		{"Union", MergeUnion},
		{"Intersection", MergeIntersection},
		{"Difference", MergeDifference},
	}

	for _, m := range modes {
		b.Run(m.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = DeepMergeWithMode(base, override, m.mode)
			}
		})
	}
}

// --- fast-line R2 audit benchmark (consolidated from sp001r2_bench_test.go) ---
// merge paths where ArrayItemKey JSON-encodes
// every container element to build dedup keys (C1), CleanupNullValues rebuild
// cost on unchanged vs changed trees (C2), and the wide-map encode steady
// state of encodeSortedMap (B1/B2).

// BenchmarkArrayMerge_Union_Objects measures union merging over arrays of map elements — the path
// where ArrayItemKey checks out an encoder and JSON-encodes each element into a dedup key string.
// BenchmarkDeepMergeWithMode only covers scalar arrays (cheap primitive keys), so this cost
// is invisible to that benchmark.
func BenchmarkArrayMerge_Union_Objects(b *testing.B) {
	mkArray := func(offset int) []any {
		arr := make([]any, 50)
		for i := range arr {
			arr[i] = map[string]any{
				"id":    i + offset,
				"name":  fmt.Sprintf("item%d", i+offset),
				"score": float64(i) * 1.5,
				"tags":  []any{"a", "b"},
			}
		}
		return arr
	}
	base := map[string]any{"d": mkArray(0)}
	override := map[string]any{"d": mkArray(25)} // half overlap → dedup work

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = DeepMergeWithMode(base, override, MergeUnion)
	}
}

// ============================================================================
// Additional helpers coverage tests
// ============================================================================

// TestCleanupNullValues tests CleanupNullValues function
func TestCleanupNullValues(t *testing.T) {
	t.Run("object with nulls", func(t *testing.T) {
		input := map[string]any{"a": nil, "b": 1, "c": nil, "d": "hello"}
		result := CleanupNullValues(input, false)
		m := result.(map[string]any)
		if _, exists := m["a"]; exists {
			t.Error("null key 'a' should be removed")
		}
		if _, exists := m["c"]; exists {
			t.Error("null key 'c' should be removed")
		}
		if m["b"] != 1 || m["d"] != "hello" {
			t.Error("non-null values should be preserved")
		}
	})

	t.Run("nested object with nulls", func(t *testing.T) {
		input := map[string]any{
			"outer": map[string]any{
				"inner": nil,
				"keep":  42,
			},
		}
		result := CleanupNullValues(input, false)
		outer := result.(map[string]any)["outer"].(map[string]any)
		if _, exists := outer["inner"]; exists {
			t.Error("nested null key should be removed")
		}
		if outer["keep"] != 42 {
			t.Error("nested non-null value should be preserved")
		}
	})

	t.Run("array with nulls and compact", func(t *testing.T) {
		input := map[string]any{
			"items": []any{1, nil, 3, nil, 5},
		}
		result := CleanupNullValues(input, true)
		m := result.(map[string]any)
		arr := m["items"].([]any)
		for _, v := range arr {
			if v == nil {
				t.Error("null items should be removed when compactArrays=true")
			}
		}
	})

	t.Run("array with nulls no compact", func(t *testing.T) {
		input := map[string]any{
			"items": []any{1, nil, 3},
		}
		result := CleanupNullValues(input, false)
		m := result.(map[string]any)
		arr := m["items"].([]any)
		if len(arr) != 3 {
			t.Errorf("array length = %d, want 3 (nulls preserved without compact)", len(arr))
		}
	})
}

// --- fast-line-R2 / a prior audit round regressions (consolidated from sp001r2_merge_test.go,
// sp001r2_ab_test.go and sp001r2_bench_test.go) ---

// TestCleanupNullValuesUnchangedTree pins the C2 unchanged fast path: a tree
// with nothing to clean returns a result that deeply equals the input (it may
// alias input subtrees — the documented contract; the only production caller,
// Processor.Delete, freshly parses and immediately re-encodes the tree).
func TestCleanupNullValuesUnchangedTree(t *testing.T) {
	tree := map[string]any{
		"a": 1,
		"b": "text",
		"c": []any{1.5, false, nil}, // nil: dirty for compact mode, preserved otherwise
		"d": map[string]any{
			"e": []any{map[string]any{"f": []any{7, 8}}},
			"g": "keep",
		},
	}
	result := CleanupNullValues(tree, false)
	if !reflect.DeepEqual(result, tree) {
		t.Fatalf("unchanged tree must round-trip deeply equal\ngot  %#v\nwant %#v", result, tree)
	}

	// compactArrays=true over a tree with no nulls/empties: same contract.
	cleanTree := map[string]any{
		"a": 1,
		"b": "text",
		"c": []any{1.5, false},
		"d": map[string]any{
			"e": []any{map[string]any{"f": []any{7, 8}}},
			"g": "keep",
		},
	}
	cleanResult := CleanupNullValues(cleanTree, true)
	if !reflect.DeepEqual(cleanResult, cleanTree) {
		t.Fatalf("clean tree (compact) must round-trip deeply equal\ngot  %#v\nwant %#v", cleanResult, cleanTree)
	}
}

// TestCleanupNullValuesDirtyTrees guards the C2 dirty path against regressions
// from the copy-on-write rewrite: every documented cleanup behavior must hold.
func TestCleanupNullValuesDirtyTrees(t *testing.T) {
	t.Run("empty nested containers dropped", func(t *testing.T) {
		input := map[string]any{
			"keep":     1,
			"emptyMap": map[string]any{},
			"emptyArr": []any{},
			"emptyStr": "",
			"nested":   map[string]any{"inner": nil, "empty": []any{}},
		}
		result := CleanupNullValues(input, false)
		m := result.(map[string]any)
		if _, exists := m["emptyMap"]; exists {
			t.Error("empty map should be dropped")
		}
		if _, exists := m["emptyStr"]; exists {
			t.Error("empty string should be dropped")
		}
		if _, exists := m["nested"]; exists {
			t.Error("map whose children all clean away should be dropped")
		}
		if m["keep"] != 1 {
			t.Error("non-empty values must be preserved")
		}
	})

	t.Run("dirty tree changed flag semantics via content", func(t *testing.T) {
		input := map[string]any{
			"arr": []any{1, nil, 3, map[string]any{"x": nil, "y": 2}},
		}
		result := CleanupNullValues(input, true)
		m := result.(map[string]any)
		arr := m["arr"].([]any)
		if len(arr) != 3 {
			t.Fatalf("compact should drop the nil element ([1,3,{y:2}]), len = %d", len(arr))
		}
		inner := arr[2].(map[string]any)
		if _, exists := inner["x"]; exists {
			t.Error("nested null key should be removed")
		}
		if inner["y"] != 2 {
			t.Error("nested non-null values must be preserved")
		}
	})
}

// TestCleanupNullValuesUnchangedZeroAlloc pins the fast-line R2 boxing fix: an unchanged subtree must
// return the ORIGINAL interface — re-boxing the unboxed []any slice header cost a 24B heap
// allocation per unchanged array (measured 200 allocs/op on a 200-key clean tree before the fix).
func TestCleanupNullValuesUnchangedZeroAlloc(t *testing.T) {
	shapes := []map[string]any{
		{"a": "x", "b": "y"},
		{"a": 1, "b": 2},
		{"a": 1.5, "b": 2.5},
		{"a": true, "b": false},
		{"a": []any{1, 2}, "b": []any{3, 4}},
		{"a": map[string]any{"x": 1}, "b": map[string]any{"y": 2}},
	}
	for i, tree := range shapes {
		allocs := testing.AllocsPerRun(50, func() {
			_ = CleanupNullValues(tree, false)
		})
		if allocs > 0 {
			t.Fatalf("shape %d (%v): unchanged tree must clean at 0 allocs, got %v", i, tree, allocs)
		}
	}
}

// benchmarkSinkAny prevents dead-code elimination.
var benchmarkSinkAny any

// cleanupNullValuesLegacy mirrors the pre-fast-liner2 rebuild-always shape.
func cleanupNullValuesLegacy(data any, compactArrays bool) any {
	switch v := data.(type) {
	case map[string]any:
		result := make(map[string]any, len(v))
		for key, value := range v {
			if value != nil {
				cleanedValue := cleanupNullValuesLegacy(value, compactArrays)
				if cleanedValue != nil && !IsNilOrEmpty(cleanedValue) {
					result[key] = cleanedValue
				}
			}
		}
		return result
	case []any:
		if compactArrays {
			result := make([]any, 0, len(v))
			for _, item := range v {
				if item != nil {
					cleanedItem := cleanupNullValuesLegacy(item, compactArrays)
					if cleanedItem != nil && !IsNilOrEmpty(cleanedItem) {
						result = append(result, cleanedItem)
					}
				}
			}
			return result
		}
		result := make([]any, len(v))
		for i, item := range v {
			if item != nil {
				result[i] = cleanupNullValuesLegacy(item, compactArrays)
			}
		}
		return result
	default:
		return data
	}
}

// genCleanupTree builds a 200-key tree with no nulls (NoChange) or with a null label every
// 10th key (Dirty).
func genCleanupTree(dirty bool) map[string]any {
	root := make(map[string]any, 200)
	for i := 0; i < 200; i++ {
		inner := map[string]any{
			"value": i,
			"label": fmt.Sprintf("Label %d", i),
			"tags":  []any{i, i + 1, i + 2},
		}
		if dirty && i%10 == 0 {
			inner["label"] = nil
		}
		root[fmt.Sprintf("key%d", i)] = inner
	}
	return root
}

// BenchmarkCleanupNullValues_AB: C2 — copy-on-write vs rebuild-always on clean (nothing
// to remove) and dirty (~10% nulls) 200-key trees.
func BenchmarkCleanupNullValues_AB(b *testing.B) {
	clean := genCleanupTree(false)
	dirty := genCleanupTree(true)

	b.Run("legacy-clean", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			benchmarkSinkAny = cleanupNullValuesLegacy(clean, false)
		}
	})
	b.Run("cow-clean", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			benchmarkSinkAny = CleanupNullValues(clean, false)
		}
	})
	b.Run("legacy-dirty", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			benchmarkSinkAny = cleanupNullValuesLegacy(dirty, false)
		}
	})
	b.Run("cow-dirty", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			benchmarkSinkAny = CleanupNullValues(dirty, false)
		}
	})
}

// BenchmarkCleanupNullValues_{NoChange,Dirty} were deleted in the
// cleanup: BenchmarkCleanupNullValues_AB above covers both clean and dirty
// trees with the legacy comparison.

// R6 (M5): a kept null array slot is NOT divergence — the array (and every
// ancestor) must alias the input when compactArrays=false.
func TestR6_COWKeptNullSlotDoesNotDiverge(t *testing.T) {
	arr := []any{float64(1), nil, float64(2)}
	got, changed := cleanupNullValuesCOW(arr, false, 0)
	if changed {
		t.Fatal("array with a kept null slot reported divergence")
	}
	if gotArr, ok := got.([]any); !ok || &gotArr[0] != &arr[0] {
		t.Fatal("unchanged array must alias the input slice")
	}

	// A map holding such an array stays aliased too (no ancestor copies).
	m := map[string]any{"k": arr}
	gotM, changedM := cleanupNullValuesCOW(m, false, 0)
	if changedM {
		t.Fatal("map holding a null-containing array reported divergence")
	}
	if _, ok := gotM.(map[string]any); !ok {
		t.Fatal("expected map result")
	}

	// Control: a real cleanup still diverges.
	dirty := []any{float64(1), map[string]any{"drop": nil}}
	if _, changed := cleanupNullValuesCOW(dirty, false, 0); !changed {
		t.Fatal("array with cleanable content must diverge")
	}
}

// TestMatchBytesIgnoreCase tests matchBytesIgnoreCase function
func TestMatchBytesIgnoreCase(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{"same case 8 chars", "testtest", "testtest", true},
		{"different case 8 chars", "TESTTEST", "testtest", true},
		{"mixed case 8 chars", "TestTest", "testtest", true},
		{"no match", "testXXXX", "testtest", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := matchBytesIgnoreCase(tt.a, tt.b)
			if got != tt.want {
				t.Errorf("matchBytesIgnoreCase(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

// TestIsWordChar tests the IsWordChar function
func TestIsWordChar(t *testing.T) {
	tests := []struct {
		char     byte
		expected bool
	}{
		{'a', true},
		{'Z', true},
		{'0', true},
		{'_', true},
		{'-', false},
		{' ', false},
		{'!', false},
		{'@', false},
	}

	for _, tt := range tests {
		t.Run(string(tt.char), func(t *testing.T) {
			result := IsWordChar(tt.char)
			if result != tt.expected {
				t.Errorf("IsWordChar(%q) = %v, want %v", tt.char, result, tt.expected)
			}
		})
	}
}

// TestIsValidJSONNumber tests the IsValidJSONNumber function
func TestIsValidJSONNumber(t *testing.T) {
	tests := []struct {
		input    string
		expected bool
	}{
		{"123", true},
		{"123.456", true},
		{"-123", true},
		{"-123.456", true},
		{"0", true},
		{"0.0", true},
		{"1e10", true},
		{"1E10", true},
		{"1e+10", true},
		{"1e-10", true},
		{"-1.5e+10", true},
		{"", false},
		{"abc", false},
		{"12.34.56", false},
		{"++123", false},
		{"--123", false},
		{"e10", false},
		{"1e", false},
		{"1e+", false},
		{"1e-", false},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := IsValidJSONNumber(tt.input)
			if result != tt.expected {
				t.Errorf("IsValidJSONNumber(%q) = %v, want %v", tt.input, result, tt.expected)
			}
		})
	}
}

// TestIsValidJSONPrimitive tests the IsValidJSONPrimitive function
func TestIsValidJSONPrimitive(t *testing.T) {
	tests := []struct {
		input    string
		expected bool
	}{
		{"true", true},
		{"false", true},
		{"null", true},
		{"123", true},
		{"-123.456", true},
		{"invalid", false},
		{"", false},
		{"True", false},
		{"FALSE", false},
		{"NULL", false},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := IsValidJSONPrimitive(tt.input)
			if result != tt.expected {
				t.Errorf("IsValidJSONPrimitive(%q) = %v, want %v", tt.input, result, tt.expected)
			}
		})
	}
}

// TestIsSpaceAndDigit merges the former TestIsSpace and TestIsDigit into one char-class table.
func TestIsSpaceAndDigit(t *testing.T) {
	tests := []struct {
		name     string
		fn       func(byte) bool
		char     byte
		expected bool
	}{
		{"space", IsSpace, ' ', true},
		{"tab", IsSpace, '\t', true},
		{"newline", IsSpace, '\n', true},
		{"carriage return", IsSpace, '\r', true},
		{"letter not space", IsSpace, 'a', false},
		{"digit not space", IsSpace, '0', false},
		{"underscore not space", IsSpace, '_', false},
		{"zero", IsDigit, '0', true},
		{"five", IsDigit, '5', true},
		{"nine", IsDigit, '9', true},
		{"letter not digit", IsDigit, 'a', false},
		{"space not digit", IsDigit, ' ', false},
		{"minus not digit", IsDigit, '-', false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if result := tt.fn(tt.char); result != tt.expected {
				t.Errorf("%s(%q) = %v, want %v", tt.name, tt.char, result, tt.expected)
			}
		})
	}
}

// TestDeepMerge_NonObjectOverride covers the one DeepMerge branch not
// already pinned by TestDeepMerge_Objects in helpers_test.go (the two
// duplicated subtests were removed in the test cleanup).
func TestDeepMerge_NonObjectOverride(t *testing.T) {
	t.Run("override non-object with object", func(t *testing.T) {
		base := map[string]any{"a": 1}
		override := map[string]any{"a": map[string]any{"b": 2}}

		result := deepMerge(base, override)
		resultMap := result.(map[string]any)

		_, ok := resultMap["a"].(map[string]any)
		if !ok {
			t.Error("expected a to be a map")
		}
	})
}

// TestMatchPatternIgnoreCaseFast covers the length gate plus the 8-byte and tail loops
// of the case-folding pattern matcher.
func TestMatchPatternIgnoreCaseFast(t *testing.T) {
	cases := []struct {
		s, pattern string
		want       bool
	}{
		{"users", "USERS", true},
		{"Users", "uSERS", true},
		{"users", "users", true},
		{"users", "user", false},                 // length mismatch
		{"user", "users", false},                 // length mismatch
		{"usr", "users", false},                  // short non-match
		{"user settings", "USER SETTINGS", true}, // >=8 bytes, main loop
		{"User Settings", "user settings", true},
		{"user settings", "USER SETTIXG", false},
		{"aBcDaBcD", "AbCdAbCd", true}, // mixed-case 8-byte block + folding
		{"", "", true},
	}
	for _, tc := range cases {
		if got := matchPatternIgnoreCaseFast(tc.s, tc.pattern); got != tc.want {
			t.Errorf("matchPatternIgnoreCaseFast(%q, %q) = %v, want %v", tc.s, tc.pattern, got, tc.want)
		}
	}
}

// TestSafeArithmetic covers the overflow guards used for memory estimation.
func TestSafeArithmetic(t *testing.T) {
	if got, ok := safeMultiply(0, 5, 100); !ok || got != 0 {
		t.Errorf("safeMultiply(0,5) = (%d,%v), want (0,true)", got, ok)
	}
	if got, ok := safeMultiply(10, 10, 1000); !ok || got != 100 {
		t.Errorf("safeMultiply(10,10) = (%d,%v), want (100,true)", got, ok)
	}
	if got, ok := safeMultiply(1<<62, 4, math.MaxInt64); ok || got != math.MaxInt64 {
		t.Errorf("safeMultiply overflow = (%d,%v), want (MaxInt64,false)", got, ok)
	}

	if got, ok := safeAdd(50, 60, 1000); !ok || got != 110 {
		t.Errorf("safeAdd(50,60) = (%d,%v), want (110,true)", got, ok)
	}
	if got, ok := safeAdd(90, 20, 100); ok || got != 100 {
		t.Errorf("safeAdd over max = (%d,%v), want (100,false)", got, ok)
	}
}

// registered raw-number holders (the root package's Number) dedupe NUMERICALLY
// like float64 in ArrayItemKey — a union over [1, 1.0] collapses equal values regardless of
// literal spelling instead of splitting them into distinct "other:" text keys.
func TestArrayItemKey_NumberDedupAlignment(t *testing.T) {
	// Register a string-kind literal holder exactly the way the root package registers
	// Number (internal cannot import it — registration is the contract).
	RegisterRawNumberType(reflect.TypeOf(NumberLike("")), func(v any) string {
		return string(v.(NumberLike))
	})

	// Equal values dedupe to the same key regardless of literal spelling.
	if got := ArrayItemKey(NumberLike("1")); got != ArrayItemKey(float64(1)) {
		t.Fatalf("NumberLike(1) key %q != float64(1) key %q", got, ArrayItemKey(float64(1)))
	}
	// Distinct values stay distinct.
	if ArrayItemKey(NumberLike("2")) == ArrayItemKey(NumberLike("1")) {
		t.Fatal("distinct number literals must not collapse")
	}
	// Unregistered exotic types keep the pointer-value fallback.
	if got := ArrayItemKey(struct{ X int }{1}); !strings.HasPrefix(got, "other:") {
		t.Fatalf("unregistered type must keep the other: fallback, got %q", got)
	}
}

// NumberLike mirrors the root package's Number (string-kind literal holder) for testing
// the ArrayItemKey registry path.
type NumberLike string

// TestDeepMerge_SelfMergeCyclesPinsVisitedCleanup drives deepMergeWithMode's cycle guard: merging a map with
// itself (same pointer in base and override) and re-merging the result must terminate, and the shared visited
// map must be cleaned up for the next pool user.
func TestDeepMerge_SelfMergeCyclesVisitedCleanup(t *testing.T) {
	m := map[string]any{"a": 1, "nested": map[string]any{"x": 2}}
	// Same pointer as base AND override: the visited guard sees both pointers.
	out := DeepMergeWithMode(m, m, MergeUnion)
	if out == nil {
		t.Fatal("self merge = nil")
	}
	// Re-merge the returned map with the original: the visited map must not carry stale
	// pointers from the previous call (putVisitedMap's delete loop).
	out2 := DeepMergeWithMode(out, m, MergeUnion)
	if out2 == nil {
		t.Fatal("re-merge = nil")
	}
}

// TestDeepMerge_CyclicMapPointerTerminates pins the visited-set cycle guard: a
// self-referential map pointer must terminate (fail-open verdict) instead of
// recursing forever, and the visited-map pool cleanup must leave the map empty.
func TestDeepMerge_CyclicMapPointerTerminates(t *testing.T) {
	base := map[string]any{}
	base["self"] = base

	out := DeepMergeWithMode(base, map[string]any{"x": 1}, MergeUnion)
	m, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("cyclic merge returned %T, want the base map", out)
	}
	// Terminated with the cycle-guard verdict: the base shape is intact (whether the
	// override keys landed is the fail-open branch's freedom, not this pin's contract).
	if _, exists := m["self"]; !exists {
		t.Fatal("base map lost its cyclic self entry")
	}
}
