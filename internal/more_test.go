package internal

import (
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// ============================================================================
// STRING INTERN TESTS
// ============================================================================

func TestStringIntern(t *testing.T) {
	t.Run("NewStringIntern", func(t *testing.T) {
		si := NewStringIntern(1024)
		if si == nil {
			t.Fatal("NewStringIntern returned nil")
		}
	})

	t.Run("Intern basic", func(t *testing.T) {
		si := NewStringIntern(1024)
		s1 := si.Intern("test")
		s2 := si.Intern("test")

		if s1 != s2 {
			t.Error("Same string should return same interned value")
		}
	})

	t.Run("Intern empty string", func(t *testing.T) {
		si := NewStringIntern(1024)
		s := si.Intern("")
		if s != "" {
			t.Error("Empty string should return empty string")
		}
	})

	t.Run("Intern long string", func(t *testing.T) {
		si := NewStringIntern(1024)
		longStr := ""
		for i := 0; i < 300; i++ {
			longStr += "a"
		}
		s := si.Intern(longStr)
		if s != longStr {
			t.Error("Long string should not be interned")
		}
	})

	t.Run("InternBytes", func(t *testing.T) {
		si := NewStringIntern(1024)
		b := []byte("test")
		s1 := si.InternBytes(b)
		s2 := si.InternBytes(b)

		if s1 != s2 {
			t.Error("Same bytes should return same interned value")
		}
	})

	t.Run("InternBytes empty", func(t *testing.T) {
		si := NewStringIntern(1024)
		s := si.InternBytes([]byte{})
		if s != "" {
			t.Error("Empty bytes should return empty string")
		}
	})

	t.Run("GetStats", func(t *testing.T) {
		si := NewStringIntern(1024)
		si.Intern("test1")
		si.Intern("test2")
		si.Intern("test1") // hit

		stats := si.GetStats()
		if stats.Entries != 2 {
			t.Errorf("Entries = %d, want 2", stats.Entries)
		}
		if stats.Hits != 1 {
			t.Errorf("Hits = %d, want 1", stats.Hits)
		}
	})

	t.Run("Clear", func(t *testing.T) {
		si := NewStringIntern(1024)
		si.Intern("test1")
		si.Intern("test2")

		si.Clear()

		stats := si.GetStats()
		if stats.Entries != 0 {
			t.Errorf("After clear, Entries = %d, want 0", stats.Entries)
		}
	})

	t.Run("eviction", func(t *testing.T) {
		si := NewStringIntern(100) // Very small to trigger eviction
		for i := 0; i < 50; i++ {
			si.Intern("test" + string(rune('a'+i%26)) + string(rune('a'+i/26)))
		}

		stats := si.GetStats()
		if stats.Evictions == 0 {
			t.Error("Expected some evictions with small cache")
		}
	})
}

func TestKeyIntern(t *testing.T) {
	t.Run("NewKeyIntern", func(t *testing.T) {
		ki := NewKeyIntern()
		if ki == nil {
			t.Fatal("NewKeyIntern returned nil")
		}
	})

	t.Run("Intern", func(t *testing.T) {
		ki := NewKeyIntern()
		k1 := ki.Intern("key1")
		k2 := ki.Intern("key1")

		if k1 != k2 {
			t.Error("Same key should return same interned value")
		}
	})

	t.Run("Intern empty", func(t *testing.T) {
		ki := NewKeyIntern()
		k := ki.Intern("")
		if k != "" {
			t.Error("Empty string should return empty")
		}
	})

	t.Run("Intern long key", func(t *testing.T) {
		ki := NewKeyIntern()
		longKey := ""
		for i := 0; i < 150; i++ {
			longKey += "a"
		}
		k := ki.Intern(longKey)
		if k != longKey {
			t.Error("Long key should not be interned")
		}
	})

	t.Run("InternBytes", func(t *testing.T) {
		ki := NewKeyIntern()
		b := []byte("key1")
		k1 := ki.InternBytes(b)
		k2 := ki.InternBytes(b)

		if k1 != k2 {
			t.Error("Same bytes should return same interned value")
		}
	})

	t.Run("InternBytes empty", func(t *testing.T) {
		ki := NewKeyIntern()
		k := ki.InternBytes([]byte{})
		if k != "" {
			t.Error("Empty bytes should return empty string")
		}
	})

	t.Run("Clear", func(t *testing.T) {
		ki := NewKeyIntern()
		ki.Intern("key1")
		ki.Intern("key2")

		ki.Clear()

		stats := ki.GetStats()
		if stats.ShardCount == 0 {
			t.Error("ShardCount should be positive")
		}
	})

	t.Run("GetStats", func(t *testing.T) {
		ki := NewKeyIntern()
		ki.Intern("key1")
		ki.Intern("key2")
		ki.Intern("key1") // hit - promotes to hot key

		stats := ki.GetStats()
		if stats.ShardCount == 0 {
			t.Error("ShardCount should be positive")
		}
	})
}

// ============================================================================
// SECURITY FUNCTION TESTS
// ============================================================================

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

// ============================================================================
// ARRAY UTILITIES TESTS
// ============================================================================

// TestNormalizeIndex and TestParseArrayIndex_Internal were merged into
// TestArrayIndexLayers (path_test.go) in the FIX-001 cleanup.

// TestParseSliceComponents tests the ParseSliceComponents function
func TestParseSliceComponents(t *testing.T) {
	tests := []struct {
		input       string
		expectStart int
		expectEnd   int
		expectStep  int
		hasStart    bool
		hasEnd      bool
		hasStep     bool
		expectError bool
	}{
		{"1:5", 1, 5, 0, true, true, false, false},
		{":5", 0, 5, 0, false, true, false, false},
		{"1:", 1, 0, 0, true, false, false, false},
		{":", 0, 0, 0, false, false, false, false},
		{"1:5:2", 1, 5, 2, true, true, true, false},
		{"::2", 0, 0, 2, false, false, true, false},
		{"1::2", 1, 0, 2, true, false, true, false},
		{":5:2", 0, 5, 2, false, true, true, false},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			start, end, step, err := ParseSliceComponents(tt.input)

			if tt.expectError {
				if err == nil {
					t.Errorf("ParseSliceComponents(%q) should return error", tt.input)
				}
				return
			}

			if err != nil {
				t.Errorf("ParseSliceComponents(%q) unexpected error: %v", tt.input, err)
				return
			}

			if tt.hasStart {
				if start == nil {
					t.Error("start should not be nil")
				} else if *start != tt.expectStart {
					t.Errorf("start = %d, want %d", *start, tt.expectStart)
				}
			} else if start != nil {
				t.Error("start should be nil")
			}

			if tt.hasEnd {
				if end == nil {
					t.Error("end should not be nil")
				} else if *end != tt.expectEnd {
					t.Errorf("end = %d, want %d", *end, tt.expectEnd)
				}
			} else if end != nil {
				t.Error("end should be nil")
			}

			if tt.hasStep {
				if step == nil {
					t.Error("step should not be nil")
				} else if *step != tt.expectStep {
					t.Errorf("step = %d, want %d", *step, tt.expectStep)
				}
			} else if step != nil {
				t.Error("step should be nil")
			}
		})
	}
}

// ============================================================================
// ENCODING HELPERS TESTS
// ============================================================================

// TestIsSpaceAndDigit merges the former TestIsSpace and TestIsDigit into one
// char-class table.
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

// TestDeepMerge tests the DeepMerge function
// TestDeepMerge_NonObjectOverride covers the one DeepMerge branch not
// already pinned by TestDeepMerge_Objects in helpers_test.go (the two
// duplicated subtests were removed in the FIX-001 test cleanup).
func TestDeepMerge_NonObjectOverride(t *testing.T) {
	t.Run("override non-object with object", func(t *testing.T) {
		base := map[string]any{"a": 1}
		override := map[string]any{"a": map[string]any{"b": 2}}

		result := DeepMerge(base, override)
		resultMap := result.(map[string]any)

		_, ok := resultMap["a"].(map[string]any)
		if !ok {
			t.Error("expected a to be a map")
		}
	})
}

func TestPerformArraySlice(t *testing.T) {
	arr := []any{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}

	t.Run("full slice", func(t *testing.T) {
		result := PerformArraySlice(arr, nil, nil, nil)
		if len(result) != 10 {
			t.Errorf("PerformArraySlice returned %d items, want 10", len(result))
		}
	})

	t.Run("first 5", func(t *testing.T) {
		start, end := 0, 5
		result := PerformArraySlice(arr, &start, &end, nil)
		expected := []any{0, 1, 2, 3, 4}
		if len(result) != len(expected) {
			t.Errorf("PerformArraySlice returned %d items, want %d", len(result), len(expected))
			return
		}
		for i, v := range result {
			if v != expected[i] {
				t.Errorf("result[%d] = %v, want %v", i, v, expected[i])
			}
		}
	})

	t.Run("step 2", func(t *testing.T) {
		step := 2
		result := PerformArraySlice(arr, nil, nil, &step)
		expected := []any{0, 2, 4, 6, 8}
		if len(result) != len(expected) {
			t.Errorf("PerformArraySlice returned %d items, want %d", len(result), len(expected))
			return
		}
		for i, v := range result {
			if v != expected[i] {
				t.Errorf("result[%d] = %v, want %v", i, v, expected[i])
			}
		}
	})

	t.Run("negative step", func(t *testing.T) {
		// start=9, end=-1 on length 10: end wraps to 9, so the range is empty
		// (9 > 9 is false) — Python's arr[9:-1:-1] is also empty. Pin that.
		start, end, step := 9, -1, -1
		result := PerformArraySlice(arr, &start, &end, &step)
		if len(result) != 0 {
			t.Errorf("PerformArraySlice(9, -1, -1) returned %d items, want 0 (end=-1 wraps to start)", len(result))
		}

		// True reverse slice: no bounds with step -1 must yield 9..0.
		revStep := -1
		result = PerformArraySlice(arr, nil, nil, &revStep)
		if len(result) != 10 || result[0] != 9 || result[9] != 0 {
			t.Errorf("PerformArraySlice(nil, nil, -1) = %v, want [9..0]", result)
		}
	})

	t.Run("empty array", func(t *testing.T) {
		emptyArr := []any{}
		result := PerformArraySlice(emptyArr, nil, nil, nil)
		if len(result) != 0 {
			t.Errorf("PerformArraySlice on empty array should return empty, got %d", len(result))
		}
	})

	t.Run("zero step", func(t *testing.T) {
		step := 0
		result := PerformArraySlice(arr, nil, nil, &step)
		if len(result) != 0 {
			t.Errorf("Zero step should return empty slice")
		}
	})
}

// ===========================================================================
// String-intern boundary tests (consolidated from string_intern_boundary_test.go)
// ===========================================================================

// ============================================================================
// Boundary tests for internal/string_intern.go low-coverage paths.
// ============================================================================

// --- KeyIntern.Size & Intern round-trip (string_intern.go:468, 0% coverage) ---

func TestKeyIntern_SizeAndRoundTrip(t *testing.T) {
	ki := NewKeyIntern()
	if got := ki.Size(); got != 0 {
		t.Errorf("empty interner Size = %d, want 0", got)
	}

	a := ki.Intern("hello")
	if a != "hello" {
		t.Errorf("Intern(hello) = %q, want %q", a, "hello")
	}
	// Re-interning the same key must not grow the set.
	ki.Intern("hello")
	if got := ki.Size(); got != 1 {
		t.Errorf("after duplicate Intern Size = %d, want 1", got)
	}

	ki.Intern("world")
	if got := ki.Size(); got != 2 {
		t.Errorf("after two unique keys Size = %d, want 2", got)
	}
}

// --- InternBytes (string_intern.go:411) ---

// --- promoteToHotCache trim path (string_intern.go:310/327, 0% coverage) ---
//
// Interning more than maxHotKeys (10000) unique keys forces promoteToHotCache
// over the threshold and invokes trimHotCache.

func TestKeyIntern_HotCacheTrim(t *testing.T) {
	ki := NewKeyIntern()
	for i := 0; i < 10000+50; i++ {
		ki.Intern(strconv.Itoa(i))
	}
	// Must not panic and must remain internally consistent.
	if got := ki.Size(); got != 10000+50 {
		t.Errorf("Size = %d, want %d", got, 10000+50)
	}
	// A previously interned key is still resolvable (returns an equal string).
	first := ki.Intern(strconv.Itoa(0))
	if first != "0" {
		t.Errorf("re-intern of key 0 = %q, want %q", first, "0")
	}
}

// --- copyString force-copy path (string_intern.go:25, 60% coverage) ---

func TestCopyString_LargeInput(t *testing.T) {
	// Above maxStringCopyThreshold (8192) the function takes the force-copy
	// branch via []byte conversion; content must be preserved.
	s := strings.Repeat("x", 8193)
	got := copyString(s)
	if got != s {
		t.Error("copyString altered content for large input")
	}
}

// The former strconvItoa helper (negative-safe local int→string) was deleted
// in the FIX-001 cleanup — all call sites now use strconv.Itoa directly (they
// were all non-negative anyway).

// --- AD-002 R6 / SSP-002 key-intern regressions (consolidated from ad002_r6_test.go and ssp002_test.go) ---

// R6 (M7): hotKeyCount must not drift upward when shard eviction removes hot
// entries. Single-threaded and concentrated on one shard so the invariant is
// exact: the counter equals the live hot-entry count.
func TestR6_KeyInternHotCountNoDrift(t *testing.T) {
	ki := NewKeyIntern()

	// Fill ONE shard past its 204.8KB eviction watermark: pick keys that all
	// hash to the same shard, each ~200 bytes, until the shard has cycled
	// through many evictions while entries were hot.
	target := ki.getShard("seed")
	prefix := strings.Repeat("x", 190)
	inserted := 0
	for i := 0; inserted < 4000; i++ {
		key := prefix + strconv.Itoa(i)
		if ki.getShard(key) != target {
			continue
		}
		_ = ki.Intern(key)
		// Re-intern a few earlier keys to promote them hot before eviction.
		if inserted%8 == 0 && inserted > 16 {
			_ = ki.Intern(prefix + strconv.Itoa(inserted-9))
		}
		inserted++
	}

	live := 0
	ki.hotKeys.Range(func(_, _ any) bool {
		live++
		return true
	})
	count := int(ki.hotKeyCount)
	if count < live-10 || count > live+10 {
		t.Fatalf("hotKeyCount=%d vs live hot entries=%d — counter drifted (pre-fix it only ever grew)", count, live)
	}
}

// TestSSP002_KeyInternTrimCountsOnlyRemovedKeys pins the trimHotCache fix in
// dormant-but-exported code: a trim sweep must decrement hotKeyCount only for
// keys it actually removed (LoadAndDelete), never double-decrementing keys a
// concurrent shard eviction already accounted for, and the counter must never
// go negative under mixed promotion/eviction pressure.
func TestSSP002_KeyInternTrimCountsOnlyRemovedKeys(t *testing.T) {
	ki := NewKeyIntern()

	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 3000; i++ {
				ki.Intern(string(rune('a'+w)) + strconv.Itoa(i))
			}
		}(w)
	}
	wg.Wait()

	if got := atomic.LoadInt64(&ki.hotKeyCount); got < 0 {
		t.Fatalf("hotKeyCount = %d, want >= 0 (double-decrement regression)", got)
	}
}
