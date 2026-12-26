package internal

import (
	"math"
	"reflect"
	"testing"
)

func TestIsComplexPath(t *testing.T) {
	tests := []struct {
		path     string
		expected bool
	}{
		{"name", false},
		{"user.name", false},
		{"user[0]", true},
		{"data{key}", true},
		{"slice[1:5]", true},
		{"filter{.price > 10}", true},
		{"a:b", true},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			result := IsComplexPath(tt.path)
			if result != tt.expected {
				t.Errorf("IsComplexPath(%q) = %v, want %v", tt.path, result, tt.expected)
			}
		})
	}
}

// ============================================================================
// ARRAY OPERATIONS TESTS
// ============================================================================

// TestGetPooledSlice tests slice pooling
func TestIsNilOrEmpty(t *testing.T) {
	tests := []struct {
		name     string
		input    any
		expected bool
	}{
		{"nil", nil, true},
		{"empty string", "", true},
		{"non-empty string", "test", false},
		{"empty slice", []any{}, true},
		{"non-empty slice", []any{1}, false},
		{"empty map", map[string]any{}, true},
		{"non-empty map", map[string]any{"key": "val"}, false},
		{"int", 42, false},
		{"bool", true, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsNilOrEmpty(tt.input)
			if result != tt.expected {
				t.Errorf("IsNilOrEmpty(%v) = %v, want %v", tt.input, result, tt.expected)
			}
		})
	}
}

// ============================================================================
// PATH SEGMENT TESTS
// ============================================================================

// TestPathSegment_Constructors merges the former TestPathSegment constructor
// subtests (path_test.go) and the per-method TestPathSegment_HasStart/HasEnd/
// HasStep/GetMethods/IsFlatExtract into one constructor×flags table. String()
// rendering is covered separately by TestPathSegment_String (path_test.go).
func TestPathSegment_Constructors(t *testing.T) {
	tests := []struct {
		name        string
		seg         PathSegment
		wantType    PathSegmentType
		wantKey     string
		wantIdx     int
		wantFlags   PathSegmentFlags // exact flag set
		wantTypeStr string
	}{
		{"property", newPropertySegment("name"), PropertySegment, "name", 0, 0, "property"},
		{"array index", newArrayIndexSegment(5), ArrayIndexSegment, "", 5, 0, "array"},
		{"negative array index", newArrayIndexSegment(-1), ArrayIndexSegment, "", -1, FlagIsNegative, "array"},
		{"slice all set", NewArraySliceSegment(1, 10, 2, true, true, true), ArraySliceSegment, "", 1, FlagHasStart | FlagHasEnd | FlagHasStep, "slice"},
		{"slice no start", NewArraySliceSegment(0, 5, 1, false, true, false), ArraySliceSegment, "", 0, FlagHasEnd, "slice"},
		{"slice no end", NewArraySliceSegment(1, 0, 1, true, false, false), ArraySliceSegment, "", 1, FlagHasStart, "slice"},
		{"slice no step", NewArraySliceSegment(1, 5, 0, true, true, false), ArraySliceSegment, "", 1, FlagHasStart | FlagHasEnd, "slice"},
		{"slice all unset", NewArraySliceSegment(0, 0, 0, false, false, false), ArraySliceSegment, "", 0, 0, "slice"},
		{"extract", NewExtractSegment("email"), ExtractSegment, "email", 0, 0, "extract"},
		{"flat extract", NewExtractSegment("flat:email"), ExtractSegment, "email", 0, FlagIsFlat, "extract"},
		{"extract with flat ctor", NewExtractSegmentWithFlat("field", true), ExtractSegment, "field", 0, FlagIsFlat, "extract"},
		{"extract with non-flat ctor", NewExtractSegmentWithFlat("field", false), ExtractSegment, "field", 0, 0, "extract"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.seg.Type != tt.wantType {
				t.Errorf("Type = %v, want %v", tt.seg.Type, tt.wantType)
			}
			if tt.seg.Key != tt.wantKey {
				t.Errorf("Key = %q, want %q", tt.seg.Key, tt.wantKey)
			}
			if tt.seg.Index != tt.wantIdx {
				t.Errorf("Index = %d, want %d", tt.seg.Index, tt.wantIdx)
			}
			if tt.seg.Flags != tt.wantFlags {
				t.Errorf("Flags = %d, want %d", tt.seg.Flags, tt.wantFlags)
			}
			if got := tt.seg.TypeString(); got != tt.wantTypeStr {
				t.Errorf("TypeString() = %q, want %q", got, tt.wantTypeStr)
			}

			// The Get* accessors must mirror (value, Has*) exactly — this preserves
			// the former TestPathSegment_GetMethods coverage.
			if start, ok := tt.seg.getStart(); ok != tt.seg.HasStart() || (ok && start != tt.seg.Index) {
				t.Errorf("GetStart() = (%d, %v) disagrees with Index/HasStart", start, ok)
			}
			if end, ok := tt.seg.getEnd(); ok != tt.seg.HasEnd() || (ok && end != tt.seg.End) {
				t.Errorf("GetEnd() = (%d, %v) disagrees with End/HasEnd", end, ok)
			}
			if step, ok := tt.seg.getStep(); ok != tt.seg.HasStep() || (ok && step != tt.seg.Step) {
				t.Errorf("GetStep() = (%d, %v) disagrees with Step/HasStep", step, ok)
			}
			if got := tt.seg.IsFlatExtract(); got != (tt.seg.Flags&FlagIsFlat != 0) {
				t.Errorf("IsFlatExtract() = %v disagrees with FlagIsFlat", got)
			}
		})
	}
}

// TestPathSegmentType_String tests the String method for all segment types
func TestPathSegmentType_String(t *testing.T) {
	tests := []struct {
		segType  PathSegmentType
		expected string
	}{
		{PropertySegment, "property"},
		{ArrayIndexSegment, "array"},
		{ArraySliceSegment, "slice"},
		{WildcardSegment, "wildcard"},
		{RecursiveSegment, "recursive"},
		{FilterSegment, "filter"},
		{ExtractSegment, "extract"},
		{PathSegmentType(99), "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.expected, func(t *testing.T) {
			if got := tt.segType.String(); got != tt.expected {
				t.Errorf("String() = %q, want %q", got, tt.expected)
			}
		})
	}
}

func TestEscapeJSONPointer(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"simple", "simple"},
		{"with~tilde", "with~0tilde"},
		{"with/slash", "with~1slash"},
		{"~test/path~", "~0test~1path~0"},
		{"", ""},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := EscapeJSONPointer(tt.input)
			if result != tt.expected {
				t.Errorf("EscapeJSONPointer(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

// TestUnescapeJSONPointer tests UnescapeJSONPointer function
func TestUnescapeJSONPointer(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"simple", "simple"},
		{"with~0tilde", "with~tilde"},
		{"with~1slash", "with/slash"},
		{"~0test~1path~0", "~test/path~"},
		{"", ""},
		{"~2", "~2"}, // Invalid escape, should remain unchanged
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := UnescapeJSONPointer(tt.input)
			if result != tt.expected {
				t.Errorf("UnescapeJSONPointer(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

// ============================================================================
// PARSE PATH TESTS
// ============================================================================

// TestParseAndCompilePath merges the former TestParsePath (array_utils_test.go)
// and TestCompilePath (path_test.go) into one agreement table: for each path, ParsePath must
// yield the expected segment count AND CompilePath must report the same Len() with the original
// path preserved. (The former TestCompilePath expectError column was dead — every row
// was all-false; error paths are covered by TestCompilePath_InvalidPath in path_test.go.)
func TestParseAndCompilePath(t *testing.T) {
	tests := []struct {
		name        string
		path        string
		expectCount int
	}{
		{"empty path", "", 0},
		{"simple property", "name", 1},
		{"nested path", "user.name", 2},
		{"array access", "users[0]", 2},
		{"json pointer", "/users/0/name", 3},
		{"dot notation", "data.field", 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			segments, err := ParsePath(tt.path)
			if err != nil {
				t.Fatalf("ParsePath(%q) unexpected error: %v", tt.path, err)
			}
			if len(segments) != tt.expectCount {
				t.Errorf("ParsePath(%q): got %d segments, want %d", tt.path, len(segments), tt.expectCount)
			}

			cp, err := CompilePath(tt.path)
			if err != nil {
				t.Fatalf("CompilePath(%q) unexpected error: %v", tt.path, err)
			}
			defer cp.Release()

			if cp.Len() != tt.expectCount {
				t.Errorf("CompilePath(%q).Len() = %d, want %d", tt.path, cp.Len(), tt.expectCount)
			}
			if cp.Path() != tt.path {
				t.Errorf("CompilePath(%q).Path() = %q", tt.path, cp.Path())
			}
		})
	}
}

// TestParsePathBareNumericAndWildcard verifies that a single-segment numeric path ("0", "-1")
// parses to ArrayIndexSegment and a bare "*" parses to WildcardSegment — the core
// of the bare-index feature where "0" == "[0]" and "*" == "[*]".
func TestParsePathBareNumericAndWildcard(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		wantType PathSegmentType
		wantKey  string // for PropertySegment
		wantIdx  int    // for ArrayIndexSegment
		wantNeg  bool   // for ArrayIndexSegment negative flag
	}{
		{"bare zero", "0", ArrayIndexSegment, "", 0, false},
		{"bare positive", "42", ArrayIndexSegment, "", 42, false},
		{"bare negative", "-1", ArrayIndexSegment, "", -1, true},
		{"bare wildcard", "*", WildcardSegment, "", 0, false},
		{"property name", "name", PropertySegment, "name", 0, false},
		{"alphanumeric not int", "a1", PropertySegment, "a1", 0, false},
		{"underscore key", "_id", PropertySegment, "_id", 0, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			segments, err := ParsePath(tt.path)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if len(segments) != 1 {
				t.Fatalf("Got %d segments, want 1", len(segments))
			}
			s := segments[0]
			if s.Type != tt.wantType {
				t.Errorf("segment type = %v, want %v", s.Type, tt.wantType)
			}
			switch tt.wantType {
			case ArrayIndexSegment:
				if s.Index != tt.wantIdx {
					t.Errorf("index = %d, want %d", s.Index, tt.wantIdx)
				}
				if s.isNegativeIndex() != tt.wantNeg {
					t.Errorf("negative flag = %v, want %v", s.isNegativeIndex(), tt.wantNeg)
				}
			case WildcardSegment:
				if !s.isWildcardSegment() {
					t.Errorf("expected wildcard flag set")
				}
			case PropertySegment:
				if s.Key != tt.wantKey {
					t.Errorf("key = %q, want %q", s.Key, tt.wantKey)
				}
			}
		})
	}
}

// --- Slice boundary semantics --- Pins the negative-index wrapping and clamp arms of the slicing
// helpers on both the unit-step fast path and the general stride path (Python-style semantics).
// Root-package tests exercise the same helpers through the public API; these unit rows pin
// the helper-local arms — including the nil-indices contract and the oversized-step clamp
// that bounds index overflow.

// intPtr is a local helper for slice-bound rows.
func intPtr(v int) *int { return &v }

func TestPerformArraySlice_NegativeAndClampBounds(t *testing.T) {
	arr := []any{0, 1, 2, 3, 4}

	tests := []struct {
		name  string
		start *int
		end   *int
		step  *int
		want  []any
	}{
		// Unit-step fast path (step nil).
		{"fast path start wraps from the end", intPtr(-2), intPtr(-1), nil, []any{3}},
		{"fast path end wraps from the end", intPtr(0), intPtr(-1), nil, []any{0, 1, 2, 3}},
		{"fast path start clamps at zero after wrap", intPtr(-100), intPtr(2), nil, []any{0, 1}},
		{"fast path end clamps at length", intPtr(2), intPtr(100), nil, []any{2, 3, 4}},
		// General stride path (step != 1).
		{"stride path start wraps", intPtr(-1), intPtr(5), intPtr(2), []any{4}},
		{"stride path start clamps at zero after wrap", intPtr(-100), nil, intPtr(2), []any{0, 2, 4}},
		{"stride path end clamps at length", intPtr(1), intPtr(100), intPtr(2), []any{1, 3}},
		{"stride path empty range yields non-nil empty", intPtr(2), intPtr(2), intPtr(2), []any{}},
		{"stride >= range visits only the start index", intPtr(0), intPtr(3), intPtr(10), []any{0}},
		{"reverse start clamps to the last index", intPtr(100), nil, intPtr(-1), []any{4, 3, 2, 1, 0}},
		{"reverse start wrapped below zero yields nothing", intPtr(-100), nil, intPtr(-1), []any{}},
		{"reverse end wrapped past the start stops at the beginning", intPtr(4), intPtr(-100), intPtr(-1), []any{4, 3, 2, 1, 0}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := PerformArraySlice(arr, tt.start, tt.end, tt.step)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("PerformArraySlice(start=%v, end=%v, step=%v) = %v; want %v",
					tt.start, tt.end, tt.step, got, tt.want)
			}
		})
	}
}

// TestPerformArraySliceIndices_Boundaries pins the index-list contract
// PerformArraySlice routes through for stride slices: zero length and zero
// step yield nil (never an empty non-nil slice), and a negative start wraps
// against the length.
func TestPerformArraySliceIndices_Boundaries(t *testing.T) {
	if got := PerformArraySliceIndices(0, nil, nil, intPtr(1)); got != nil {
		t.Errorf("PerformArraySliceIndices(len=0) = %v, want nil", got)
	}
	if got := PerformArraySliceIndices(3, nil, nil, intPtr(0)); got != nil {
		t.Errorf("PerformArraySliceIndices(step=0) = %v, want nil", got)
	}
	if got := PerformArraySliceIndices(3, intPtr(-1), nil, intPtr(2)); !reflect.DeepEqual(got, []int{2}) {
		t.Errorf("PerformArraySliceIndices(start=-1) = %v, want [2]", got)
	}
}

func TestCalculateSliceCapacity_Bounds(t *testing.T) {
	// 32-bit GOARCH has a 32-bit int: MaxInt32+1 as an untyped (or constant-folded)
	// value overflows int there, so it flows through an int64 VARIABLE — the int
	// conversion wraps deterministically to the wrapped value, and both that and the
	// oversized 64-bit value hit the same want=0 row (same pattern as
	// internal/encoding.go's ParseInt64Fast 64-bit gate).
	maxInt32Plus1 := int64(math.MaxInt32) + 1
	tests := []struct {
		name      string
		rangeSize int
		step      int
		want      int
	}{
		{"zero range", 0, 1, 0},
		{"negative range", -3, 1, 0},
		{"zero step", 5, 0, 0},
		{"negative step", 5, -2, 0},
		{"normal stride", 5, 2, 3},
		{"single element range", 1, 5, 1},
		{"range over MaxInt32 yields zero", int(maxInt32Plus1), 1, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := calculateSliceCapacity(tt.rangeSize, tt.step); got != tt.want {
				t.Errorf("calculateSliceCapacity(%d, %d) = %d, want %d",
					tt.rangeSize, tt.step, got, tt.want)
			}
		})
	}
}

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
		{"abc", 0, 0, 0, false, false, false, true},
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

// FuzzPerformArraySliceUnitStepParity is the differential guard the audit asked for: the
// unit-step fast path in PerformArraySlice (contiguous copy) hand-normalizes start/end
// separately from PerformArraySliceIndices (the general walk it claims parity with). Any
// future Python-semantics correction applied to one copy but not the other must fail here:
// for every (length, start, end) with step nil or 1, the fast path's output must equal the
// general path's index-set assembly, element for element, and stay non-nil even when empty
// (the "[] not null" contract).
func FuzzPerformArraySliceUnitStepParity(f *testing.F) {
	for _, seed := range []struct {
		length, start, end, mode int
	}{{0, 0, 0, 0}, {1, 0, 1, 1}, {5, -1, 4, 2}, {5, -6, -7, 3}, {3, 2, 1, 4},
		{10, 0, 100, 5}, {10, -3, -1, 6}, {4, 1, 3, 7}, {100, -105, -95, 0}, {7, 3, 3, 1},
		{2, -2, -1, 4}, {6, 0, -1, 5}} {
		f.Add(seed.length, seed.start, seed.end, seed.mode)
	}
	f.Fuzz(func(t *testing.T, length, start, end, mode int) {
		if length < 0 || length > 10000 {
			t.Skip()
		}
		arr := make([]any, length)
		for i := range arr {
			arr[i] = i // comparable markers: element-wise equality is exact
		}
		var sp, ep *int
		if mode&1 == 0 {
			sp = &start
		}
		if mode&2 == 0 {
			ep = &end
		}
		var stp *int
		if mode&4 == 0 {
			one := 1
			stp = &one
		} // else nil — both forms take the fast path

		fast := PerformArraySlice(arr, sp, ep, stp)
		if fast == nil {
			t.Fatal("fast path returned nil; empty results must be a non-nil empty slice")
		}
		indices := PerformArraySliceIndices(length, sp, ep, stp)
		general := make([]any, 0, len(indices))
		for _, i := range indices {
			general = append(general, arr[i])
		}
		if !reflect.DeepEqual(fast, general) {
			t.Fatalf("unit-step drift: fast=%v general=%v (len=%d start=%v end=%v step=%v)",
				fast, general, length, sp, ep, stp)
		}
	})
}
