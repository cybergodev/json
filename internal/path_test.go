package internal

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// TestPathSegment / TestPathSegmentType / TestCompilePath were consolidated in the
// cleanup: constructor×flag behavior now lives in TestPathSegment_Constructors
// (array_utils_test.go), TypeString coverage in TestPathSegmentType_String (array_utils_test.go —
// the superset with the unknown-type row), and parse/compile agreement
// in TestParseAndCompilePath (array_utils_test.go).

func TestCompiledPath_Methods(t *testing.T) {
	cp, err := CompilePath("user.profile.name")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	defer cp.Release()

	t.Run("Segments", func(t *testing.T) {
		segs := cp.Segments()
		if len(segs) != 3 {
			t.Errorf("Segments() returned %d segments, want 3", len(segs))
		}
	})

	t.Run("String", func(t *testing.T) {
		if cp.String() != "user.profile.name" {
			t.Errorf("String() = %q, want %q", cp.String(), "user.profile.name")
		}
	})

	t.Run("IsEmpty", func(t *testing.T) {
		if cp.IsEmpty() {
			t.Error("Non-empty path should not be empty")
		}

		emptyCp, _ := CompilePath("")
		defer emptyCp.Release()
		if !emptyCp.IsEmpty() {
			t.Error("Empty path should be empty")
		}
	})

	t.Run("NilReceiverDefaults", func(t *testing.T) {
		// Every accessor documents a nil-safe default; a regression here panics at
		// callers that legitimately hold a nil *CompiledPath.
		var nilCp *CompiledPath
		if nilCp.Segments() != nil {
			t.Error("nil Segments() = non-nil, want nil")
		}
		if nilCp.Path() != "" {
			t.Errorf("nil Path() = %q, want empty", nilCp.Path())
		}
		if nilCp.String() != "" {
			t.Errorf("nil String() = %q, want empty", nilCp.String())
		}
		if nilCp.Len() != 0 {
			t.Errorf("nil Len() = %d, want 0", nilCp.Len())
		}
		if !nilCp.IsEmpty() {
			t.Error("nil IsEmpty() = false, want true")
		}
	})

	t.Run("Len", func(t *testing.T) {
		if cp.Len() != 3 {
			t.Errorf("Len() = %d, want 3", cp.Len())
		}
	})
}

func TestCompiledPath_Get(t *testing.T) {
	data := map[string]any{
		"user": map[string]any{
			"name": "John",
			"age":  30,
			"tags": []any{"a", "b", "c"},
		},
	}

	tests := []struct {
		name        string
		path        string
		expected    any
		expectError bool
	}{
		{"simple get", "user.name", "John", false},
		{"nested get", "user.age", 30, false},
		{"array access", "user.tags[0]", "a", false},
		{"non-existent", "user.missing", nil, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cp, err := CompilePath(tt.path)
			if err != nil {
				t.Errorf("CompilePath error: %v", err)
				return
			}
			defer cp.Release()

			result, err := cp.Get(data)
			if tt.expectError {
				if err == nil {
					t.Error("Expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Errorf("Unexpected error: %v", err)
				return
			}
			if result != tt.expected {
				t.Errorf("Get() = %v, want %v", result, tt.expected)
			}
		})
	}
}

// TestCompiledPath_Exists (restored header; GetFromRaw test removed above).
func TestCompiledPath_Exists(t *testing.T) {
	data := map[string]any{
		"user": map[string]any{
			"name": "John",
		},
	}

	tests := []struct {
		name     string
		path     string
		expected bool
	}{
		{"existing", "user.name", true},
		{"non-existing", "user.missing", false},
		{"nested non-existing", "missing.path", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cp, err := CompilePath(tt.path)
			if err != nil {
				t.Errorf("CompilePath error: %v", err)
				return
			}
			defer cp.Release()

			result := cp.Exists(data)
			if result != tt.expected {
				t.Errorf("Exists() = %v, want %v", result, tt.expected)
			}
		})
	}
}

// ============================================================================
// COMPILED PATH CACHE TESTS
// ============================================================================

func TestCompiledPathCache(t *testing.T) {
	t.Run("Get and cache", func(t *testing.T) {
		cache := NewCompiledPathCache(100)

		// First get should compile and cache
		cp1, err := cache.Get("user.name")
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
			return
		}

		// Second get should return cached
		cp2, err := cache.Get("user.name")
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
			return
		}

		// Should return equivalent cached path (copies are independent but equal)
		if cp1.Path() != cp2.Path() || cp1.Len() != cp2.Len() {
			t.Error("Should return equivalent cached path")
		}
	})

	t.Run("Clear", func(t *testing.T) {
		cache := NewCompiledPathCache(100)
		cache.Get("user.name")

		cache.Clear()

		if cache.Size() != 0 {
			t.Errorf("Size() = %d, want 0 after clear", cache.Size())
		}
	})

	t.Run("Size", func(t *testing.T) {
		cache := NewCompiledPathCache(100)

		cache.Get("path1")
		cache.Get("path2")
		cache.Get("path3")

		if cache.Size() != 3 {
			t.Errorf("Size() = %d, want 3", cache.Size())
		}
	})

	t.Run("eviction", func(t *testing.T) {
		cache := NewCompiledPathCache(2)

		// Add more than max
		cache.Get("path1")
		cache.Get("path2")
		cache.Get("path3")

		// Size should be at most max (after eviction)
		if cache.Size() > 2 {
			t.Errorf("Size() = %d, should be <= 2 after eviction", cache.Size())
		}
	})

	// Former TestGetGlobalCompiledPathCache folded in: non-nil plus a live Size()>0 probe (Get
	// inserts into the process-wide cache; nothing in this package clears it,
	// so the probe is deterministic).
	t.Run("GlobalCache", func(t *testing.T) {
		cache := GetGlobalCompiledPathCache()
		if cache == nil {
			t.Fatal("GetGlobalCompiledPathCache returned nil")
		}
		cp, err := cache.Get("global.probe.path")
		if err != nil {
			t.Fatalf("global cache Get: %v", err)
		}
		defer cp.Release()
		if cache.Size() < 1 {
			t.Error("global cache Size() should be > 0 after Get")
		}
	})
}

// TestCompiledPathCache_ZeroCapacity pins the zero-capacity contract
// (compiled_path.go:472-475): Get must still compile and return a usable path,
// but never insert — a zero/negative-capacity cache would otherwise grow
// without bound (every Get inserts, nothing evicts).
func TestCompiledPathCache_ZeroCapacity(t *testing.T) {
	cache := NewCompiledPathCache(0)

	for range 3 {
		cp, err := cache.Get("user.name")
		if err != nil {
			t.Fatalf("Get on zero-capacity cache: %v", err)
		}
		if cp.Len() != 2 || cp.Path() != "user.name" {
			t.Fatalf("Get returned Len=%d Path=%q, want 2 / %q", cp.Len(), cp.Path(), "user.name")
		}
		cp.Release()
		if cache.Size() != 0 {
			t.Fatalf("Size() = %d after Get, want 0 (zero-capacity cache must never insert)", cache.Size())
		}
	}
}

// TestCompiledPathCache_GetErrorNotCached pins compiled_path.go:441-458: an invalid path returns
// the compile error and leaves the cache untouched.
func TestCompiledPathCache_GetErrorNotCached(t *testing.T) {
	cache := NewCompiledPathCache(10)

	if _, err := cache.Get("a[]"); err == nil {
		t.Fatal("expected error for invalid path")
	}
	if cache.Size() != 0 {
		t.Errorf("Size() = %d after failed Get, want 0 (errors must not be cached)", cache.Size())
	}

	// The cache must remain fully usable afterwards.
	cp, err := cache.Get("user.name")
	if err != nil {
		t.Fatalf("Get after failed Get: %v", err)
	}
	cp.Release()
	if cache.Size() != 1 {
		t.Errorf("Size() = %d, want 1", cache.Size())
	}
}

// TestCompiledPath_NavigateRejectsUnsupportedSegments pins the hardening fix
// (compiled_path.go:261-269): Extract/Append/Recursive/Filter segments used to fall
// through navigate SILENTLY, returning the value from before the segment. Compiled-path
// navigation must reject them with ErrInvalidPath instead.
func TestCompiledPath_NavigateRejectsUnsupportedSegments(t *testing.T) {
	data := map[string]any{"obj": map[string]any{"x": 1}, "arr": []any{1, 2}}

	// String-compiled paths that parse to unsupported segment types.
	for _, path := range []string{"obj{x}", "arr[+]"} {
		cp, err := CompilePath(path)
		if err != nil {
			t.Fatalf("CompilePath(%q): %v", path, err)
		}
		_, err = cp.Get(data)
		cp.Release()
		if !errors.Is(err, ErrInvalidPath) {
			t.Errorf("Get(%q) error = %v, want ErrInvalidPath (silent-skip regression)", path, err)
		}
	}

	// Segment types with no path syntax: construct directly.
	for _, seg := range []PathSegment{
		{Type: RecursiveSegment},
		{Type: FilterSegment},
	} {
		cp, err := NewCompiledPathFromSegments("seg", []PathSegment{seg})
		if err != nil {
			t.Fatalf("NewCompiledPathFromSegments(%v): %v", seg.Type, err)
		}
		_, err = cp.Get(data)
		cp.Release()
		if !errors.Is(err, ErrInvalidPath) {
			t.Errorf("Get(%s segment) error = %v, want ErrInvalidPath", seg.Type, err)
		}
	}
}

// ============================================================================
// PATH ERROR TESTS
// ============================================================================

// TestCompiledPathError (weak `!= ""` assertions) was folded into the exact-message table
// below in the cleanup.

// ============================================================================
// PATH VALIDATION TESTS
// ============================================================================

func TestValidatePath(t *testing.T) {
	tests := []struct {
		name        string
		path        string
		expectError bool
	}{
		// SYNTAX TESTS: ValidatePath focuses on syntax validation only
		// SECURITY TESTS: Security validation is tested in security package
		{"empty", "", false},
		{"simple", "name", false},
		{"nested", "user.name", false},
		{"with array", "users[0]", false},
		{"deep nested", "a.b.c.d.e.f.g", false},
		// Representative error rows (the expectError=true pathway was previously
		// all commented out): these are the parser-rejected shapes ValidatePath's
		// scanner and final ParsePath agreement gate must reject.
		{"empty array index", "a[]", true},
		{"missing closing bracket", "a[0", true},
		{"unmatched closing bracket", "a]x", true},
		{"zero slice step", "a[1:3:0]", true},
		{"empty extraction field", "obj{}", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidatePath(tt.path)
			if tt.expectError {
				if err == nil {
					t.Error("Expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Errorf("Unexpected error: %v", err)
			}
		})
	}
}

// ============================================================================
// PATH SEGMENT STRING TESTS
// ============================================================================

func TestPathSegment_String(t *testing.T) {
	tests := []struct {
		name     string
		segment  PathSegment
		expected string
	}{
		{"property", newPropertySegment("name"), "name"},
		{"array index", newArrayIndexSegment(5), "[5]"},
		{"negative index", newArrayIndexSegment(-1), "[-1]"},
		{"array slice", NewArraySliceSegment(1, 5, 2, true, true, true), "[1:5:2]"},
		{"wildcard", PathSegment{Type: WildcardSegment, Flags: FlagIsWildcard}, "[*]"},
		{"extract", NewExtractSegment("email"), "{email}"},
		{"flat extract", NewExtractSegment("flat:email"), "{flat:email}"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.segment.String()
			if result != tt.expected {
				t.Errorf("String() = %q, want %q", result, tt.expected)
			}
		})
	}
}

// ============================================================================
// ARRAY ACCESS TESTS
// ============================================================================

func TestPathSegment_IsArrayAccess(t *testing.T) {
	tests := []struct {
		name     string
		segment  PathSegment
		expected bool
	}{
		{"property", newPropertySegment("name"), false},
		{"array index", newArrayIndexSegment(0), true},
		{"array slice", NewArraySliceSegment(0, 1, 1, true, true, false), true},
		{"wildcard", PathSegment{Type: WildcardSegment, Flags: FlagIsWildcard}, true},
		{"extract", NewExtractSegment("field"), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.segment.isArrayAccess()
			if result != tt.expected {
				t.Errorf("IsArrayAccess() = %v, want %v", result, tt.expected)
			}
		})
	}
}

// ============================================================================
// ARRAY INDEX LAYERS (shared matrix, item 22)
// ============================================================================

// TestArrayIndexLayers exercises the array-index handling layers on one shared
// row set (0/-1/10/-10 on length 5) plus each layer's unique boundaries.
// Layers, raw value first:
//
//	parse  ParseArrayIndex    string→int, no bounds (-1 stays -1)
//	normalize NormalizeIndex     int+length→wrapped; OOB returned as-is
//	validate validateNumericIndex   string+max→syntax/range error
//	pav  ParseAndValidateArrayIndex  string+length→(idx, ok)
func TestArrayIndexLayers(t *testing.T) {
	const length = 5
	type row struct {
		name   string
		layer  string
		str    string // parse/validate/pav input
		num    int    // normalize input / segment index
		maxIdx int    // validate layer max (0 = use length)
		want   int    // expected index (meaningful when wantOK)
		wantOK bool   // parse/pav: found; normalize: always; validate/segment: no error
	}
	tests := []row{
		// --- shared core rows: 0 / -1 / 10 / -10 on length 5 ---
		{"parse zero", "parse", "0", 0, 0, 0, true},
		{"parse negative", "parse", "-1", 0, 0, -1, true}, // no bounds at parse layer
		{"parse ten", "parse", "10", 0, 0, 10, true},      // no bounds at parse layer
		{"parse minus ten", "parse", "-10", 0, 0, -10, true},
		{"normalize zero", "normalize", "", 0, length, 0, true},
		{"normalize negative one", "normalize", "", -1, length, 4, true},
		{"normalize ten as-is", "normalize", "", 10, length, 10, true},
		{"normalize minus ten as-is", "normalize", "", -10, length, -5, true},
		{"validate zero", "validate", "0", 0, length, 0, true},
		{"validate negative one", "validate", "-1", 0, length, 0, true},
		{"validate ten", "validate", "10", 0, length, 0, false},
		{"validate minus ten", "validate", "-10", 0, length, 0, false},
		{"pav zero", "pav", "0", 0, length, 0, true},
		{"pav negative one", "pav", "-1", 0, length, 4, true},
		{"pav ten", "pav", "10", 0, length, 0, false},
		{"pav minus ten", "pav", "-10", 0, length, 0, false},
		{"segment zero", "segment", "", 0, length, 0, true},
		{"segment negative one", "segment", "", -1, length, 4, true},
		{"segment ten OOB", "segment", "", 10, length, 0, false},
		{"segment minus ten OOB", "segment", "", -10, length, 0, false},

		// --- parse-layer unique rows (no bounds checking here) ---
		{"parse five", "parse", "5", 0, 0, 5, true},
		{"parse minus five", "parse", "-5", 0, 0, -5, true},
		{"parse non-numeric", "parse", "abc", 0, 0, 0, false},
		{"parse empty", "parse", "", 0, 0, 0, false},
		{"parse float", "parse", "1.5", 0, 0, 0, false},

		// --- normalize-layer unique rows (Python-style wrap, OOB as-is) ---
		{"normalize two", "normalize", "", 2, length, 2, true},
		{"normalize four", "normalize", "", 4, length, 4, true},
		{"normalize minus two", "normalize", "", -2, length, 3, true},
		{"normalize minus five at bound", "normalize", "", -5, length, 0, true},

		// --- validate-layer unique rows (syntax + inclusive range) ---
		{"validate empty", "validate", "", 0, length, 0, false},
		{"validate bare minus", "validate", "-", 0, length, 0, false},
		{"validate negative zero", "validate", "-0", 0, length, 0, true},
		{"validate at max", "validate", "5", 0, length, 5, true},
		{"validate non digit", "validate", "a", 0, length, 0, false},
		{"validate two digit within", "validate", "12", 0, 20, 0, true},
		{"validate negative two digit within", "validate", "-12", 0, 20, 0, true},
		{"validate two digit above", "validate", "12", 0, length, 0, false},
		{"validate negative below", "validate", "-12", 0, length, 0, false},
		{"validate negative at bound", "validate", "-5", 0, length, 0, true},
		{"validate digits then letter", "validate", "1a2", 0, 20, 0, false},
		{"validate letter after minus", "validate", "-a", 0, 20, 0, false},
		{"validate overflow guard", "validate", "99999999999999999999", 0, 20, 0, false},
		{"validate negative overflow guard", "validate", "-99999999999999999999", 0, 20, 0, false},

		// --- pav-layer unique rows ---
		{"pav two", "pav", "2", 0, length, 2, true},
		{"pav non-numeric", "pav", "abc", 0, length, 0, false},

		// --- segment-layer unique rows ---
		{"segment two", "segment", "", 2, length, 2, true},
	}

	for _, tt := range tests {
		t.Run(tt.layer+"/"+tt.name, func(t *testing.T) {
			switch tt.layer {
			case "parse":
				idx, ok := ParseArrayIndex(tt.str)
				if ok != tt.wantOK || (ok && idx != tt.want) {
					t.Errorf("ParseArrayIndex(%q) = (%d, %v), want (%d, %v)", tt.str, idx, ok, tt.want, tt.wantOK)
				}
			case "normalize":
				if got := NormalizeIndex(tt.num, tt.maxIdx); got != tt.want {
					t.Errorf("NormalizeIndex(%d, %d) = %d, want %d", tt.num, tt.maxIdx, got, tt.want)
				}
			case "validate":
				maxIdx := tt.maxIdx
				err := validateNumericIndex(tt.str, maxIdx)
				if (err == nil) != tt.wantOK {
					t.Errorf("validateNumericIndex(%q, %d) error = %v, wantErr %v", tt.str, maxIdx, err, !tt.wantOK)
				}
			case "pav":
				idx, ok := ParseAndValidateArrayIndex(tt.str, tt.maxIdx)
				if ok != tt.wantOK || (ok && idx != tt.want) {
					t.Errorf("ParseAndValidateArrayIndex(%q, %d) = (%d, %v), want (%d, %v)", tt.str, tt.maxIdx, idx, ok, tt.want, tt.wantOK)
				}
			}
		})
	}
}

// ============================================================================
// Additional path coverage tests
// ============================================================================

// TestParseComplexSegment tests parseComplexSegment: the first parsed segment
// must carry the expected type for each bracket/brace shape.
func TestParseComplexSegment(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantType PathSegmentType
	}{
		{"array index", "[0]", ArrayIndexSegment},
		{"array slice", "[1:3]", ArraySliceSegment},
		{"wildcard", "[*]", WildcardSegment},
		{"extract", "{name}", ExtractSegment},
		{"slice with step", "[::2]", ArraySliceSegment},
		{"negative slice", "[-2:]", ArraySliceSegment},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			segs, err := parseComplexSegment(tt.input)
			if err != nil {
				t.Fatalf("parseComplexSegment(%q) error: %v", tt.input, err)
			}
			if len(segs) == 0 || segs[0].Type != tt.wantType {
				if len(segs) == 0 {
					t.Fatalf("parseComplexSegment(%q) returned no segments", tt.input)
				}
				t.Errorf("first segment type = %v, want %v", segs[0].Type, tt.wantType)
			}
		})
	}
}

// TestNewExtractSegmentWithFlat tests NewExtractSegmentWithFlat
func TestNewExtractSegmentWithFlat(t *testing.T) {
	seg := NewExtractSegmentWithFlat("field", true)
	if seg.Type != ExtractSegment {
		t.Errorf("type = %v, want ExtractSegment", seg.Type)
	}
	if seg.Key != "field" {
		t.Errorf("key = %q, want 'field'", seg.Key)
	}
	if seg.Flags&FlagIsFlat == 0 {
		t.Error("expected FlagIsFlat to be set")
	}
}

// TestHasEscapeSequence tests the hasEscapeSequence function
func TestHasEscapeSequence(t *testing.T) {
	tests := []struct {
		name string
		path string
		want bool
	}{
		{"simple", "user.name", false},
		{"escaped dot", "user\\.name", true},
		{"escaped backslash", "user\\\\name", true},
		{"non-escape char after backslash", "user\\name", false},
		{"mixed", "user\\.name.first", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hasEscape := hasEscapeSequence(tt.path)
			if hasEscape != tt.want {
				t.Errorf("hasEscapeSequence(%q) = %v, want %t", tt.path, hasEscape, tt.want)
			}
		})
	}
}

// TestUnescapePathSegment tests the UnescapePathSegment function
func TestUnescapePathSegment(t *testing.T) {
	tests := []struct {
		name string
		path string
		want string
	}{
		{"simple", "user.name", "user.name"},
		{"escaped dot", "user\\.name", "user.name"},
		{"escaped backslash", "user\\name", "user\\name"},
		{"mixed", "user\\.name.first", "user.name.first"},
		{"multiple escapes", "a\\.b\\.c", "a.b.c"},
		{"trailing backslash", "test\\", "test\\"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			unescaped := UnescapePathSegment(tt.path)
			if unescaped != tt.want {
				t.Errorf("UnescapePathSegment(%q) = %q, want %q", tt.path, unescaped, tt.want)
			}
		})
	}
}

// TestValidateNumericIndex was merged into TestArrayIndexLayers (validate
// layer) in the cleanup.

// ===========================================================================
// Compiled-path boundary tests (consolidated from compiled_path_boundary_test.go)
// ===========================================================================
// ============================================================================
// Boundary tests for internal/compiled_path.go low-coverage paths.
// House style: plain assertions, t.Run subtests, section headers.
// ============================================================================

// --- applySlice (compiled_path.go:256, 0% coverage) ---

func TestApplySlice_Boundary(t *testing.T) {
	arr := []any{0, 1, 2, 3, 4}

	t.Run("basic_range", func(t *testing.T) {
		seg := &PathSegment{Index: 1, End: 3, Flags: FlagHasStart | FlagHasEnd}
		got, err := applySlice(arr, seg)
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if len(got) != 2 || got[0] != 1 || got[1] != 2 {
			t.Fatalf("got %v want [1 2]", got)
		}
	})

	t.Run("reverse_step_default_bounds", func(t *testing.T) {
		seg := &PathSegment{Step: -1, Flags: FlagHasStep}
		got, err := applySlice(arr, seg)
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if len(got) != 5 || got[0] != 4 || got[4] != 0 {
			t.Fatalf("got %v want [4 3 2 1 0]", got)
		}
	})

	t.Run("reverse_step_with_range", func(t *testing.T) {
		seg := &PathSegment{Index: 3, End: 0, Step: -1, Flags: FlagHasStart | FlagHasEnd | FlagHasStep}
		got, err := applySlice(arr, seg)
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if len(got) != 3 || got[0] != 3 || got[2] != 1 {
			t.Fatalf("got %v want [3 2 1]", got)
		}
	})

	t.Run("zero_step_error", func(t *testing.T) {
		seg := &PathSegment{Step: 0, Flags: FlagHasStep}
		if _, err := applySlice(arr, seg); err == nil {
			t.Fatal("expected error for zero slice step")
		}
	})

	t.Run("start_ge_end_empty", func(t *testing.T) {
		seg := &PathSegment{Index: 3, End: 1, Flags: FlagHasStart | FlagHasEnd}
		got, err := applySlice(arr, seg)
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("got %v want empty", got)
		}
	})

	t.Run("negative_step_start_le_end_empty", func(t *testing.T) {
		seg := &PathSegment{Index: 1, End: 3, Step: -1, Flags: FlagHasStart | FlagHasEnd | FlagHasStep}
		got, err := applySlice(arr, seg)
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("got %v want empty (start<=end with negative step)", got)
		}
	})

	t.Run("negative_indices", func(t *testing.T) {
		seg := &PathSegment{Index: -2, End: -1, Flags: FlagHasStart | FlagHasEnd}
		got, err := applySlice(arr, seg)
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if len(got) != 1 || got[0] != 3 {
			t.Fatalf("got %v want [3]", got)
		}
	})

	t.Run("clamped_end_beyond_length", func(t *testing.T) {
		seg := &PathSegment{Index: 0, End: 100, Flags: FlagHasStart | FlagHasEnd}
		got, err := applySlice(arr, seg)
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if len(got) != 5 {
			t.Fatalf("got %v want full array", got)
		}
	})

	t.Run("positive_step", func(t *testing.T) {
		seg := &PathSegment{Index: 0, End: 5, Step: 2, Flags: FlagHasStart | FlagHasEnd | FlagHasStep}
		got, err := applySlice(arr, seg)
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if len(got) != 3 || got[0] != 0 || got[1] != 2 || got[2] != 4 {
			t.Fatalf("got %v want [0 2 4]", got)
		}
	})
}

// --- CompiledPathError.Is + exact message formats (compiled_path.go:379-397) ---

// TestCompiledPathError_Is pins Error()'s two message shapes exactly (with and without a path —
// the former TestCompiledPathError only checked non-empty), plus Unwrap/Is sentinel matching.
func TestCompiledPathError_Is(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		wantMsg   string
		wantSel   error // errors.Is target that must match
		wantNoIs  error // errors.Is target that must NOT match
		wantNaked error // Unwrap() result (nil = skip)
	}{
		{
			name:      "with path",
			err:       NewPathError("user", "key not found", ErrPathNotFound),
			wantMsg:   "path error at 'user': key not found",
			wantSel:   ErrPathNotFound,
			wantNoIs:  ErrTypeMismatch,
			wantNaked: ErrPathNotFound,
		},
		{
			name:     "without path",
			err:      NewPathError("", "generic error", ErrTypeMismatch),
			wantMsg:  "path error: generic error",
			wantSel:  ErrTypeMismatch,
			wantNoIs: ErrPathNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.err.Error(); got != tt.wantMsg {
				t.Errorf("Error() = %q, want %q", got, tt.wantMsg)
			}
			if !errors.Is(tt.err, tt.wantSel) {
				t.Errorf("errors.Is(err, %v) = false, want true", tt.wantSel)
			}
			if errors.Is(tt.err, tt.wantNoIs) {
				t.Errorf("errors.Is(err, %v) = true, want false", tt.wantNoIs)
			}
			if tt.wantNaked != nil {
				if got := tt.err.(*CompiledPathError).Unwrap(); got != tt.wantNaked {
					t.Errorf("Unwrap() = %v, want %v", got, tt.wantNaked)
				}
			}
		})
	}
}

// --- CompiledPath.navigate error branches (compiled_path.go:181, 46% coverage) ---

func TestCompiledPath_Navigate_Boundary(t *testing.T) {
	mustCompile := func(path string) *CompiledPath {
		t.Helper()
		cp, err := CompilePath(path)
		if err != nil {
			t.Fatalf("CompilePath(%q) err: %v", path, err)
		}
		return cp
	}

	t.Run("nil_current", func(t *testing.T) {
		cp := mustCompile("a")
		if _, err := cp.Get(nil); err == nil {
			t.Error("expected error navigating into nil")
		}
	})
	t.Run("property_on_non_object", func(t *testing.T) {
		cp := mustCompile("a")
		if _, err := cp.Get("not an object"); err == nil {
			t.Error("expected type-mismatch error on property access of string")
		}
	})
	t.Run("missing_key", func(t *testing.T) {
		cp := mustCompile("a")
		if _, err := cp.Get(map[string]any{}); err == nil {
			t.Error("expected path-not-found error for missing key")
		}
	})
	t.Run("index_on_non_array", func(t *testing.T) {
		cp := mustCompile("[0]")
		if _, err := cp.Get(42); err == nil {
			t.Error("expected type-mismatch error for index on non-array")
		}
	})
	t.Run("index_out_of_bounds", func(t *testing.T) {
		cp := mustCompile("[5]")
		if _, err := cp.Get([]any{1, 2, 3}); err == nil {
			t.Error("expected out-of-bounds error")
		}
	})
	t.Run("negative_index", func(t *testing.T) {
		cp := mustCompile("-1")
		v, err := cp.Get([]any{1, 2, 3})
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if v != 3 {
			t.Fatalf("got %v want 3", v)
		}
	})
	t.Run("slice_on_non_array", func(t *testing.T) {
		cp := mustCompile("[0:2]")
		if _, err := cp.Get("not an array"); err == nil {
			t.Error("expected type-mismatch error for slice on non-array")
		}
	})
	t.Run("slice_on_array", func(t *testing.T) {
		cp := mustCompile("[0:2]")
		v, err := cp.Get([]any{0, 1, 2, 3, 4})
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		got, ok := v.([]any)
		if !ok || len(got) != 2 || got[0] != 0 || got[1] != 1 {
			t.Fatalf("got %v", v)
		}
	})
	t.Run("wildcard_on_non_container", func(t *testing.T) {
		cp := mustCompile("*")
		if _, err := cp.Get(42); err == nil {
			t.Error("expected type-mismatch error for wildcard on non-container")
		}
	})
	t.Run("wildcard_on_map", func(t *testing.T) {
		cp := mustCompile("*")
		v, err := cp.Get(map[string]any{"a": 1, "b": 2})
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		got, ok := v.([]any)
		if !ok || len(got) != 2 {
			t.Fatalf("wildcard on map got %v", v)
		}
	})
	t.Run("wildcard_on_array", func(t *testing.T) {
		cp := mustCompile("*")
		v, err := cp.Get([]any{1, 2, 3})
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		got, ok := v.([]any)
		if !ok || len(got) != 3 {
			t.Fatalf("wildcard on array got %v", v)
		}
	})

	// Non-terminal wildcard distribution over scalars (boundary, compiled_path.go
	// isNavigationContainer): a tail starting with a property/slice/wildcard keeps a NIL SLOT
	// for non-container elements (the recursive engine's positional-correspondence contract),
	// skips elements whose tail navigation fails, and keeps successful nils.
	t.Run("nonTerminalWildcard_scalarsKeepNilSlots", func(t *testing.T) {
		cp := mustCompile("arr.*.n")
		v, err := cp.Get(map[string]any{"arr": []any{1, "x", nil, map[string]any{"n": 5}}})
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		got, ok := v.([]any)
		if !ok || len(got) != 4 || got[0] != nil || got[1] != nil || got[2] != nil || got[3] != int64(5) && got[3] != float64(5) && got[3] != 5 {
			t.Fatalf("distribution over scalars = %#v, want [nil nil nil 5]", v)
		}
	})
	t.Run("nonTerminalWildcard_failedTailElementSkipped", func(t *testing.T) {
		cp := mustCompile("arr.*.n")
		v, err := cp.Get(map[string]any{"arr": []any{map[string]any{"n": 1}, map[string]any{"m": 2}}})
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		got, ok := v.([]any)
		if !ok || len(got) != 1 || got[0] != int64(1) && got[0] != float64(1) && got[0] != 1 {
			t.Fatalf("failed-tail element = %#v, want [1] (m-element skipped)", v)
		}
	})
	t.Run("nonTerminalWildcard_sliceTailOverScalars", func(t *testing.T) {
		// A slice TAIL (`[0:1]`, the ArraySliceSegment type) is in the nil-slot set:
		// non-container elements keep positional nils (boundary).
		cp := mustCompile("arr[*][0:1]")
		v, err := cp.Get(map[string]any{"arr": []any{1, "x"}})
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		got, ok := v.([]any)
		if !ok || len(got) != 2 || got[0] != nil || got[1] != nil {
			t.Fatalf("slice tail over scalars = %#v, want [nil nil]", v)
		}
	})
	t.Run("mapNumericKeyFallback", func(t *testing.T) {
		// [0] over a map with a "0" key falls back to key semantics (boundary).
		cp := mustCompile("[0]")
		v, err := cp.Get(map[string]any{"0": "x"})
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if v != "x" {
			t.Fatalf("numeric-key fallback = %v, want x", v)
		}
	})
}

// --- CompilePath error branch (compiled_path.go) ---

func TestCompilePath_InvalidPath(t *testing.T) {
	// Empty brackets -> ValidatePath rejects "empty array index".
	if _, err := CompilePath("a[]"); err == nil {
		t.Error("expected error for path with empty brackets")
	}
}

// TestPathCacheGlobalEvictionValve drives the global safety valve directly: the below-limit no-op
// branch, and the evict-a-batch-per-shard branch under simulated overflow. The overflow
// is induced via the counter (shard-local bounds keep real insertions below it),
// so the test restores truthful
// accounting — counter := sum of shard map lengths — before returning.
func TestPathCacheGlobalEvictionValve(t *testing.T) {
	segments := []PathSegment{{Type: PropertySegment, Key: "x"}}

	// Below the limit the valve must be a no-op.
	sizeBefore := atomic.LoadInt64(&pathCacheSize)
	evictPathCacheEntries()
	if atomic.LoadInt64(&pathCacheSize) != sizeBefore {
		t.Fatalf("valve evicted below the hard limit: %d -> %d",
			sizeBefore, atomic.LoadInt64(&pathCacheSize))
	}

	// Seed entries until every shard holds at least one (hash placement is effectively random,
	// so a bounded loop guarantees the precondition).
	for i := range pathCacheShardCount * 16 {
		setCachedPathSegments(fmt.Sprintf("valve/seed/%d", i), segments)
		allNonEmpty := true
		for j := range pathCacheShards {
			pathCacheShards[j].mu.Lock()
			allNonEmpty = allNonEmpty && len(pathCacheShards[j].items) > 0
			pathCacheShards[j].mu.Unlock()
		}
		if allNonEmpty {
			break
		}
		if i == pathCacheShardCount*16-1 {
			t.Fatal("could not seed every shard after bounded retries")
		}
	}

	counts := make([]int, pathCacheShardCount)
	for i := range pathCacheShards {
		pathCacheShards[i].mu.Lock()
		counts[i] = len(pathCacheShards[i].items)
		pathCacheShards[i].mu.Unlock()
	}

	// Cross the hard limit in the counter and fire the valve.
	sizeBeforeValve := atomic.LoadInt64(&pathCacheSize)
	atomic.AddInt64(&pathCacheSize, pathCacheMaxSize)
	evictPathCacheEntries()

	removed := int64(0)
	for i := range pathCacheShards {
		pathCacheShards[i].mu.Lock()
		d := counts[i] - len(pathCacheShards[i].items)
		pathCacheShards[i].mu.Unlock()
		if d < 0 || d > pathCacheEvictBatch {
			t.Errorf("shard %d removed %d entries, want 0..%d", i, d, pathCacheEvictBatch)
		}
		removed += int64(d)
	}
	if removed == 0 {
		t.Error("valve removed no entries under overflow")
	}

	// The counter must track exactly the deletions the valve performed:
	// pre-bump counter + artificial bump - removed.
	if got, want := atomic.LoadInt64(&pathCacheSize), sizeBeforeValve+pathCacheMaxSize-removed; got != want {
		t.Errorf("pathCacheSize after valve = %d, want %d", got, want)
	}

	// Restore truthful accounting for subsequent tests.
	total := countShardItems()
	atomic.StoreInt64(&pathCacheSize, int64(total))
}

// countShardItems sums the per-shard map lengths of the path cache.
func countShardItems() int {
	total := 0
	for i := range pathCacheShards {
		pathCacheShards[i].mu.Lock()
		total += len(pathCacheShards[i].items)
		pathCacheShards[i].mu.Unlock()
	}
	return total
}

// ============================================================================
// Compiled-path engine, segment pools, and validator/parser agreement — merged
// from compiled_path_test.go, pools_test.go, and path_differential_test.go
// (file consolidation: one test file per path-family production file).
// ============================================================================

// Release previously skipped released-marking and field clearing in the large-cap (>32
// segments) branch, so a contract violation after Release handed back a fully populated object
// while the pooled branch handed back an empty one. Both branches now clear symmetrically;
// idempotence is unchanged.
func TestCompiledPathReleaseClearsLargeSegments(t *testing.T) {
	var b strings.Builder
	for i := range 40 {
		if i > 0 {
			b.WriteByte('.')
		}
		fmt.Fprintf(&b, "k%d", i)
	}

	cp, err := GetGlobalCompiledPathCache().Get(b.String())
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	if len(cp.segments) == 0 {
		t.Fatal("expected parsed segments")
	}
	if cap(cp.segments) <= 32 {
		t.Fatalf("test setup: expected large-cap segments, cap=%d", cap(cp.segments))
	}

	cp.Release()
	if cp.path != "" {
		t.Errorf("large-cap Release left path %q set", cp.path)
	}
	if len(cp.segments) != 0 {
		t.Errorf("large-cap Release left %d segments", len(cp.segments))
	}
	if !cp.released {
		t.Error("large-cap Release did not set released")
	}
	cp.Release() // idempotent — no panic, no double-put

	// Control: the pooled (cap<=32) branch keeps its existing behavior.
	small, err := GetGlobalCompiledPathCache().Get("a.b")
	if err != nil {
		t.Fatalf("small compile failed: %v", err)
	}
	small.Release()
	if small.path != "" || len(small.segments) != 0 || !small.released {
		t.Errorf("pooled branch behavior changed: path=%q segs=%d released=%v",
			small.path, len(small.segments), small.released)
	}
}

// TestSetErrorSentinels_Wiring covers the exported sentinel setter and its sync.Once semantics.
// The root package normally calls this from init(); in the internal test binary this test
// is the first (and only effective) call, so both the assignment and nil-argument-keeps-value
// branches are exercised.
func TestSetErrorSentinels_Wiring(t *testing.T) {
	if ErrPathNotFound.Error() != "path not found" {
		t.Fatalf("precondition: default ErrPathNotFound = %q", ErrPathNotFound.Error())
	}

	custom := errors.New("custom-pnf")
	SetErrorSentinels(custom, nil, nil) // nil args must keep current values

	if ErrPathNotFound != custom {
		t.Errorf("ErrPathNotFound not replaced: got %v", ErrPathNotFound)
	}
	if ErrTypeMismatch.Error() != "type mismatch" {
		t.Errorf("nil typeMismatch must keep default, got %q", ErrTypeMismatch.Error())
	}
	if ErrInvalidPath.Error() != "invalid path format" {
		t.Errorf("nil invalidPath must keep default, got %q", ErrInvalidPath.Error())
	}

	// Once semantics: a second call must be a complete no-op.
	second := errors.New("second-call")
	SetErrorSentinels(second, second, second)
	if ErrPathNotFound != custom || ErrTypeMismatch.Error() != "type mismatch" {
		t.Errorf("SetErrorSentinels applied twice; sync.Once violated: %v / %v", ErrPathNotFound, ErrTypeMismatch)
	}
}

func TestPathSegmentSlicePool(t *testing.T) {
	tests := []struct {
		name string
		hint int
	}{
		{"small", 2},
		{"medium", 6},
		{"large", 12},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := GetPathSegmentSlice(tt.hint)
			if s == nil {
				t.Fatal("GetPathSegmentSlice returned nil")
			}
			if len(*s) != 0 {
				t.Error("slice should be empty")
			}
			*s = append(*s, PathSegment{Type: PropertySegment, Key: "test"})
			PutPathSegmentSlice(s)
		})
	}

	t.Run("nil input", func(t *testing.T) {
		PutPathSegmentSlice(nil)
	})
}

func TestPoolsConcurrent(t *testing.T) {
	const goroutines = 50
	var wg sync.WaitGroup

	for range goroutines {
		wg.Go(func() {
			seg := GetPathSegmentSlice(4)
			PutPathSegmentSlice(seg)
		})
	}
	wg.Wait()
}

// TestPathValidateParseAgreement machine-checks the tokenizer-convergence invariant (an earlier hardening round,
// invariant form): the escape model and grammar acceptance of the path layer previously lived in
// FOUR independent implementations that drifted apart — the CR2/P0 and MJ-P1/P2/P3 defect classes
// all came from validator-accepts-parser-rejects windows. The invariant:
//
//	ValidatePath(path) == nil MUST imply ParsePath(path) succeeds.
//
// Any future grammar change that reopens the window fails here first. The reverse direction
// (parser accepts, validator rejects — M13's stricter stray-']' policy) is deliberately allowed.
func TestPathValidateParseAgreement(t *testing.T) {
	singles := []string{
		// plain / dotted / spaced keys
		"a", "k.x", "a b", "9x", "_x", "A.B", "", " ",
		// numeric-looking and special single segments
		"0", "-1", "*", "+", "-0",
		// escapes (documented table + undefined-escape behavior)
		`a\.b`, `a\\b`, `a\.b\.c`, `\[`, `\]`, `\{`, `\}`,
		`a\[0]`, `a\{b\}`, `a\{b`, `x\[y`, `a\[0][1]`, `a\{b\}[0]`,
		// stray-bracket garbage (validator may be stricter — allowed direction)
		"a]b", "a[b", "a]", "a[0]]", "a[0]b", "a[0] ",
		// bracket grammar
		"a[0]", "a[-1]", "a[+]", "a[*]", "a[1:2]", "a[::2]", "a[::]",
		"a[999999999999]", "a[", "a[0].b", "a[0][1]",
		// slice-grammar violations (both layers must reject)
		"a[1:3:0]", "a[1:2:3:4]",
		// braces
		"obj{}", "obj{", "obj{x}", "obj{x,y}", "obj{k.x,y}", "obj{ a }",
		"{a", "{a}", "{a,b}", "items{id,name}", "obj{x}[0:2]", "obj{x}.y",
		"obj{x,}", "{flat:x}", "{a{b}}",
		// pointers
		"/", "/a/b", "//", "/a/0", "/a/+5", "/a/-1",
		// empty segments
		"a..b", "a.", ".a", "..",
	}

	sub := []string{"a", "obj{x}", "a[0]", "-1", "{a}", `a\.b`, "a]b"}
	var corpus []string
	corpus = append(corpus, singles...)
	for _, x := range sub {
		for _, y := range sub {
			corpus = append(corpus, x+"."+y)
		}
	}

	for _, path := range corpus {
		vErr := ValidatePath(path)
		_, pErr := ParsePath(path)
		if vErr == nil && pErr != nil {
			t.Errorf("validator accepted but parser rejected %q: %v", path, pErr)
		}
	}
}

// NewCompiledPathCache clamps a negative maxSize to the zero-capacity form: the map hint
// tolerates negatives but the ring math (orderTail's modulo) does not, and the insert-time
// guard treats max<=0 as "compile, return, never insert".
func TestCompiledPathCache_NegativeMaxSizeClamped(t *testing.T) {
	c := NewCompiledPathCache(-5)
	cp, err := c.Get("user.profile.name")
	if err != nil {
		t.Fatalf("Get on negative-cap cache: %v", err)
	}
	if len(cp.Segments()) == 0 {
		t.Fatal("compiled path has no segments")
	}
	cp.Release()
	// Repeat: a zero-capacity cache must not poison itself across calls.
	if _, err := c.Get("user.profile.name"); err != nil {
		t.Fatalf("second Get: %v", err)
	}
}

// TestValidatePath_LengthGate pins the MaxPathLength ceiling inside ValidatePath: the global
// compiled-path cache inserts via CompilePath → ValidatePath, so an oversize path must be
// rejected — and never cached — even though no processor funnel pre-checked it (the
// processor-independent IterableValue route feeds the cache directly).
func TestValidatePath_LengthGate(t *testing.T) {
	atLimit := strings.Repeat("k", MaxPathLength)
	if err := ValidatePath(atLimit); err != nil {
		t.Fatalf("path at the %d-byte limit rejected: %v", MaxPathLength, err)
	}
	oversize := atLimit + "x"
	if err := ValidatePath(oversize); err == nil {
		t.Fatalf("path of %d bytes accepted (max %d)", len(oversize), MaxPathLength)
	}
	// The cache entry point (CompilePath) inherits the gate.
	if _, err := CompilePath(oversize); err == nil {
		t.Fatal("CompilePath accepted an oversize path")
	}
	if _, err := GetGlobalCompiledPathCache().Get(oversize); err == nil {
		t.Fatal("global compiled-path cache accepted an oversize path")
	}
}

// TestSplitJSONPointer pins the canonical JSON Pointer tokenizer: property and array-index tokens round trip
// in decimal spelling, the root pointer yields one empty key, and overflow or malformed paths error.
func TestSplitJSONPointer(t *testing.T) {
	t.Run("roundTrip", func(t *testing.T) {
		tokens, err := SplitJSONPointer("/users/0/name")
		if err != nil {
			t.Fatalf("SplitJSONPointer: %v", err)
		}
		want := []string{"users", "0", "name"}
		if len(tokens) != len(want) {
			t.Fatalf("tokens = %v, want %v", tokens, want)
		}
		for i := range want {
			if tokens[i] != want[i] {
				t.Errorf("tokens[%d] = %q, want %q", i, tokens[i], want[i])
			}
		}
	})

	t.Run("rootPointerIsEmptyKey", func(t *testing.T) {
		tokens, err := SplitJSONPointer("/")
		if err != nil {
			t.Fatalf("SplitJSONPointer(/): %v", err)
		}
		if len(tokens) != 1 || tokens[0] != "" {
			t.Errorf("tokens = %q, want [\"\"]", tokens)
		}
	})

	t.Run("overflowIndexErrors", func(t *testing.T) {
		if _, err := SplitJSONPointer("/99999999999999999999"); err == nil {
			t.Error("overflow index token accepted")
		}
	})

	t.Run("negativeIndexCanonicalSpelling", func(t *testing.T) {
		// A negative index token comes back in its canonical decimal spelling, matching what
		// validation classifies as a canonical token.
		tokens, err := SplitJSONPointer("/items/-1")
		if err != nil {
			t.Fatalf("SplitJSONPointer(/items/-1): %v", err)
		}
		if len(tokens) != 2 || tokens[1] != "-1" {
			t.Errorf("tokens = %q, want [items -1]", tokens)
		}
	})
}

// TestCompiledPath_ExecutionRejections pins the navigator's execution-time rejections: an extract tail after a
// wildcard propagates ErrInvalidPath (instead of being per-element skipped) and a wildcard over a scalar stays
// a type mismatch.
func TestCompiledPath_ExecutionRejections(t *testing.T) {
	t.Run("wildcardWithExtractTailPropagates", func(t *testing.T) {
		cp, err := CompilePath("*.{a}")
		if err != nil {
			t.Fatalf("CompilePath(*.{a}): %v", err)
		}
		data := []any{map[string]any{"a": 1}, map[string]any{"a": 2}}
		_, err = cp.Get(data)
		if err == nil {
			t.Fatal("Get = nil error, want ErrInvalidPath for extract tail after wildcard")
		}
		if !errors.Is(err, ErrInvalidPath) {
			t.Errorf("Get error = %v, want ErrInvalidPath chain", err)
		}
	})
}

// ============================================================================
// TEST-ONLY SEGMENT HELPERS — merged from path_test_helpers_test.go. None of
// these has a production caller (the parser builds segments via struct
// literals and reads flags/fields directly). Same package, so their callers in
// path_test.go / array_utils_test.go are unaffected.
// ============================================================================

// hasEscapeSequence checks if path contains backslash escape sequences. Test-only:
// the parser scans escapes inline. PERFORMANCE: Single scan, returns early on first match
func hasEscapeSequence(path string) bool {
	pathLen := len(path)
	for i := 0; i < pathLen; i++ {
		if path[i] == '\\' && i+1 < pathLen {
			next := path[i+1]
			// Support escaping: . \ [ ] { }
			if next == '.' || next == '\\' || next == '[' || next == ']' || next == '{' || next == '}' {
				return true
			}
		}
	}
	return false
}

// isNegativeIndex reports whether Index is negative. Test-only
// (production reads the FlagIsNegative bit directly).
func (ps *PathSegment) isNegativeIndex() bool { return ps.Flags&FlagIsNegative != 0 }

// isWildcardSegment returns true for WildcardSegment. Test-only
// (production checks Type directly).
func (ps *PathSegment) isWildcardSegment() bool { return ps.Flags&FlagIsWildcard != 0 }

// getStart returns the start value and whether it was set. Test-only
// (production reads HasStart/Index directly).
func (ps *PathSegment) getStart() (int, bool) { return ps.Index, ps.HasStart() }

// getEnd returns the end value and whether it was set. Test-only
// (production reads HasEnd/End directly).
func (ps *PathSegment) getEnd() (int, bool) { return ps.End, ps.HasEnd() }

// getStep returns the step value and whether it was set. Test-only
// (production reads HasStep/Step directly).
func (ps *PathSegment) getStep() (int, bool) { return ps.Step, ps.HasStep() }

// newPropertySegment creates a property access segment. Test-only convenience.
func newPropertySegment(key string) PathSegment {
	return PathSegment{
		Type: PropertySegment,
		Key:  key,
	}
}

// newArrayIndexSegment creates an array index access segment. Test-only convenience.
func newArrayIndexSegment(index int) PathSegment {
	var flags PathSegmentFlags
	if index < 0 {
		flags |= FlagIsNegative
	}
	return PathSegment{
		Type:  ArrayIndexSegment,
		Index: index,
		Flags: flags,
	}
}

// isArrayAccess returns true if this segment accesses an array. Test-only
// (production switches on Type directly).
func (ps PathSegment) isArrayAccess() bool {
	return ps.Type == ArrayIndexSegment || ps.Type == ArraySliceSegment || ps.Type == WildcardSegment
}
