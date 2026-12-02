package internal

import (
	"strings"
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
		{"property", NewPropertySegment("name"), PropertySegment, "name", 0, 0, "property"},
		{"array index", NewArrayIndexSegment(5), ArrayIndexSegment, "", 5, 0, "array"},
		{"negative array index", NewArrayIndexSegment(-1), ArrayIndexSegment, "", -1, FlagIsNegative, "array"},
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

			// The Get* accessors must mirror (value, Has*) exactly — this
			// preserves the former TestPathSegment_GetMethods coverage.
			if start, ok := tt.seg.GetStart(); ok != tt.seg.HasStart() || (ok && start != tt.seg.Index) {
				t.Errorf("GetStart() = (%d, %v) disagrees with Index/HasStart", start, ok)
			}
			if end, ok := tt.seg.GetEnd(); ok != tt.seg.HasEnd() || (ok && end != tt.seg.End) {
				t.Errorf("GetEnd() = (%d, %v) disagrees with End/HasEnd", end, ok)
			}
			if step, ok := tt.seg.GetStep(); ok != tt.seg.HasStep() || (ok && step != tt.seg.Step) {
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
// and TestCompilePath (path_test.go) into one agreement table: for each path,
// ParsePath must yield the expected segment count AND CompilePath must report
// the same Len() with the original path preserved. (The former TestCompilePath
// expectError column was dead — every row was all-false; error paths are
// covered by TestCompilePath_InvalidPath in path_test.go.)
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

// TestParsePathBareNumericAndWildcard verifies that a single-segment numeric
// path ("0", "-1") parses to ArrayIndexSegment and a bare "*" parses to
// WildcardSegment — the core of the bare-index feature where "0" == "[0]"
// and "*" == "[*]".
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
				if s.IsNegativeIndex() != tt.wantNeg {
					t.Errorf("negative flag = %v, want %v", s.IsNegativeIndex(), tt.wantNeg)
				}
			case WildcardSegment:
				if !s.IsWildcardSegment() {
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

func TestIsValidCacheKey(t *testing.T) {
	tests := []struct {
		name string
		key  string
		want bool
	}{
		{"valid", "user.name", true},
		{"empty", "", false},
		{"too long", strings.Repeat("a", MaxCacheKeyLength+1), false},
		{"at limit", strings.Repeat("a", MaxCacheKeyLength), true},
		{"control char", "key\x00name", false},
		{"tab", "key\tname", false},
		{"unicode", "user.名前", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsValidCacheKey(tt.key); got != tt.want {
				t.Errorf("IsValidCacheKey() = %v, want %v", got, tt.want)
			}
		})
	}
}
