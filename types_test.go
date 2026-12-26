package json

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cybergodev/json/internal"
)

// Merged from: types_test.go, json_test.go, error_test.go

func BenchmarkConvertToFloat64(b *testing.B) {
	input := 3.14
	b.ResetTimer()
	for b.Loop() {
		_, _ = convertToFloat64(input)
	}
}

func BenchmarkConvertToInt(b *testing.B) {
	input := 42
	b.ResetTimer()
	for b.Loop() {
		_, _ = convertToInt(input)
	}
}

func BenchmarkConvertToInt64(b *testing.B) {
	input := int64(42)
	b.ResetTimer()
	for b.Loop() {
		_, _ = convertToInt64(input)
	}
}

func BenchmarkPathSegmentSlicePool(b *testing.B) {
	b.Run("reuse-empty", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			seg := internal.GetPathSegmentSlice(8)
			internal.PutPathSegmentSlice(seg)
		}
	})

	b.Run("reuse-with-append", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			seg := internal.GetPathSegmentSlice(8)
			*seg = append(*seg, internal.PathSegment{Type: internal.PropertySegment, Key: "x"})
			internal.PutPathSegmentSlice(seg)
		}
	})
}

func BenchmarkUnifiedTypeConversion(b *testing.B) {
	input := 42
	b.ResetTimer()
	for b.Loop() {
		_, _ = unifiedTypeConversion[int64](input)
	}
}

// TestAdvancedPathOperations tests advanced path features
func TestAdvancedPathOperations(t *testing.T) {
	helper := newTestHelper(t)

	t.Run("WildcardAccess", func(t *testing.T) {
		testData := `{
			"users": [
				{"name": "Alice", "age": 25},
				{"name": "Bob", "age": 30}
			]
		}`

		// Test wildcard path access
		result, err := Get(testData, "users[*].name")
		helper.AssertNoError(err)
		if arr, ok := result.([]any); ok {
			helper.AssertTrue(len(arr) > 0)
		}
	})

	t.Run("ComplexExtraction", func(t *testing.T) {
		testData := `{
			"departments": [
				{
					"name": "Engineering",
					"teams": [
						{"name": "Backend", "members": ["Alice", "Bob"]},
						{"name": "Frontend", "members": ["Charlie"]}
					]
				}
			]
		}`

		// Test deep extraction
		result, err := Get(testData, "departments{teams}{members}")
		helper.AssertNoError(err)
		helper.AssertNotNil(result)
	})

	t.Run("ArraySlicingAdvanced", func(t *testing.T) {
		testData := `{"numbers": [1, 2, 3, 4, 5, 6, 7, 8, 9, 10]}`

		// Test various slice patterns
		tests := []struct {
			path     string
			expected []int
		}{
			{"numbers[0:3]", []int{1, 2, 3}},
			{"numbers[7:]", []int{8, 9, 10}},
			{"numbers[:3]", []int{1, 2, 3}},
			{"numbers[-3:]", []int{8, 9, 10}},
		}

		for _, tt := range tests {
			result, err := Get(testData, tt.path)
			helper.AssertNoError(err, "Path: %s", tt.path)
			if arr, ok := result.([]any); ok {
				helper.AssertEqual(len(tt.expected), len(arr))
			}
		}
	})
}

// TestConfigConstantsComprehensive consolidates configuration and constants tests
// This replaces: config_constants_test.go
func TestConfigConstantsComprehensive(t *testing.T) {
	helper := newTestHelper(t)

	t.Run("ConfigGetters", func(t *testing.T) {
		config := DefaultConfig()

		helper.AssertTrue(config.EnableCache)
		helper.AssertTrue(config.MaxCacheSize > 0)
		helper.AssertTrue(config.CacheTTL > 0)
		helper.AssertTrue(config.MaxJSONSize > 0)
		helper.AssertTrue(config.MaxConcurrency > 0)
		helper.AssertTrue(config.MaxNestingDepthSecurity >= 0)
	})

	t.Run("ConfigPresets", func(t *testing.T) {
		sec := SecurityConfig()
		// The security preset tightens limits and turns on strict scanning.
		helper.AssertTrue(sec.FullSecurityScan)
		helper.AssertTrue(sec.MaxJSONSize <= DefaultConfig().MaxJSONSize)
	})

	t.Run("EncodeConfigPresets", func(t *testing.T) {
		config := DefaultConfig()

		pretty := PrettyConfig()
		helper.AssertTrue(pretty.Pretty)

		// Default config is compact (Pretty = false)
		helper.AssertFalse(config.Pretty)

		cloned := (&config).Clone()
		helper.AssertFalse(cloned.Pretty)
	})

	t.Run("ConfigValidation", func(t *testing.T) {
		config := DefaultConfig()
		err := config.Validate()
		helper.AssertNoError(err)

		// Negative cache size should be clamped to 0 and cache disabled
		configWithNegativeCache := DefaultConfig()
		configWithNegativeCache.MaxCacheSize = -1
		err = configWithNegativeCache.Validate()
		helper.AssertNoError(err)
		helper.AssertEqual(0, configWithNegativeCache.MaxCacheSize)
		helper.AssertFalse(configWithNegativeCache.EnableCache)
	})

	t.Run("Constants", func(t *testing.T) {
		helper.AssertTrue(defaultCacheSize > 0)
		helper.AssertTrue(DefaultMaxJSONSize > 0)
		helper.AssertTrue(DefaultMaxNestingDepth > 0)
		helper.AssertTrue(maxPathLength > 0)
	})

}

// TestconvertToBool tests boolean conversion
func TestConvertToBool(t *testing.T) {
	tests := []struct {
		name          string
		input         any
		expected      bool
		shouldSucceed bool
	}{
		{
			name:          "from bool true",
			input:         true,
			expected:      true,
			shouldSucceed: true,
		},
		{
			name:          "from bool false",
			input:         false,
			expected:      false,
			shouldSucceed: true,
		},
		{
			name:          "from int non-zero",
			input:         42,
			expected:      true,
			shouldSucceed: true,
		},
		{
			name:          "from int zero",
			input:         0,
			expected:      false,
			shouldSucceed: true,
		},
		{
			name:          "from negative int",
			input:         -1,
			expected:      true,
			shouldSucceed: true,
		},
		{
			name:          "from float64 non-zero",
			input:         1.5,
			expected:      true,
			shouldSucceed: true,
		},
		{
			name:          "from float64 zero",
			input:         0.0,
			expected:      false,
			shouldSucceed: true,
		},
		// Rows folded from boundary_test.go TestHelpers_Conversions/convertToBoolArms :
		// the float32 arms (zero/non-zero) are their own conversion switch cases.
		{
			name:          "from float32 non-zero",
			input:         float32(0.5),
			expected:      true,
			shouldSucceed: true,
		},
		{
			name:          "from float32 zero",
			input:         float32(0),
			expected:      false,
			shouldSucceed: true,
		},
		{
			name:          "from string true",
			input:         "true",
			expected:      true,
			shouldSucceed: true,
		},
		{
			name:          "from string TRUE",
			input:         "TRUE",
			expected:      true,
			shouldSucceed: true,
		},
		{
			name:          "from string false",
			input:         "false",
			expected:      false,
			shouldSucceed: true,
		},
		{
			name:          "from string 1",
			input:         "1",
			expected:      true,
			shouldSucceed: true,
		},
		{
			name:          "from string 0",
			input:         "0",
			expected:      false,
			shouldSucceed: true,
		},
		{
			name:          "from string T",
			input:         "T",
			expected:      true,
			shouldSucceed: true,
		},
		{
			name:          "from string F",
			input:         "F",
			expected:      false,
			shouldSucceed: true,
		},
		{
			name:          "from string True",
			input:         "True",
			expected:      true,
			shouldSucceed: true,
		},
		{
			name:          "from string False",
			input:         "False",
			expected:      false,
			shouldSucceed: true,
		},
		{
			name:          "from string yes",
			input:         "yes",
			expected:      true,
			shouldSucceed: true,
		},
		{
			name:          "from string no",
			input:         "no",
			expected:      false,
			shouldSucceed: true,
		},
		{
			name:          "from string on",
			input:         "on",
			expected:      true,
			shouldSucceed: true,
		},
		{
			name:          "from string off",
			input:         "off",
			expected:      false,
			shouldSucceed: true,
		},
		{
			name:          "from string empty",
			input:         "",
			expected:      false,
			shouldSucceed: true,
		},
		{
			name:          "from string invalid",
			input:         "maybe",
			expected:      false,
			shouldSucceed: false,
		},
		{
			name:          "from json.Number non-zero",
			input:         json.Number("42"),
			expected:      true,
			shouldSucceed: true,
		},
		{
			name:          "from json.Number zero",
			input:         json.Number("0"),
			expected:      false,
			shouldSucceed: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, ok := convertToBool(tt.input)
			if ok != tt.shouldSucceed {
				t.Errorf("convertToBool(%v) success = %v; want %v", tt.input, ok, tt.shouldSucceed)
			}
			if ok && result != tt.expected {
				t.Errorf("convertToBool(%v) = %v; want %v", tt.input, result, tt.expected)
			}
		})
	}
}

// TestconvertToFloat64 tests float64 conversion
func TestConvertToFloat64(t *testing.T) {
	tests := []struct {
		name          string
		input         any
		expected      float64
		shouldSucceed bool
		wantNaN       bool // expected result is NaN (NaN != NaN, so compared via math.IsNaN)
	}{
		{
			name:          "from float64",
			input:         3.14159,
			expected:      3.14159,
			shouldSucceed: true,
		},
		{
			name:          "from float32",
			input:         float32(2.5),
			expected:      2.5,
			shouldSucceed: true,
		},
		{
			name:          "from int",
			input:         42,
			expected:      42.0,
			shouldSucceed: true,
		},
		{
			name:          "from int64",
			input:         int64(1234567890),
			expected:      1234567890.0,
			shouldSucceed: true,
		},
		{
			name:          "from uint64",
			input:         uint64(1234567890),
			expected:      1234567890.0,
			shouldSucceed: true,
		},
		{
			name:          "from string valid",
			input:         "3.14",
			expected:      3.14,
			shouldSucceed: true,
		},
		{
			name:          "from string invalid",
			input:         "abc",
			expected:      0.0,
			shouldSucceed: false,
		},
		{
			name:          "from bool true",
			input:         true,
			expected:      1.0,
			shouldSucceed: true,
		},
		{
			name:          "from bool false",
			input:         false,
			expected:      0.0,
			shouldSucceed: true,
		},
		{
			name:          "from json.Number",
			input:         json.Number("2.71828"),
			expected:      2.71828,
			shouldSucceed: true,
		},
		// Boundary rows folded from TestTypeConversionBoundaryConditions.
		{
			name:          "from float64 max",
			input:         math.MaxFloat64,
			expected:      math.MaxFloat64,
			shouldSucceed: true,
		},
		{
			name:          "from float64 infinity",
			input:         math.Inf(1),
			expected:      math.Inf(1),
			shouldSucceed: true,
		},
		{
			name:          "from float64 NaN",
			input:         math.NaN(),
			shouldSucceed: true,
			wantNaN:       true,
		},
		// Rows folded from boundary_test.go TestHelpers_Conversions/convertToFloat64Arms :
		// string NaN/Inf are parse failures (unlike the math.Inf/NaN pass-through rows above),
		// and the library Number type converts like json.Number.
		{
			name:          "from string NaN",
			input:         "NaN",
			expected:      0.0,
			shouldSucceed: false,
		},
		{
			name:          "from string Inf",
			input:         "Inf",
			expected:      0.0,
			shouldSucceed: false,
		},
		{
			name:          "from library Number",
			input:         Number("4.5"),
			expected:      4.5,
			shouldSucceed: true,
		},
		// Folded from TestHelpers_Conversions/convertToFloat64Arms : the bare
		// `uint` case is its own conversion switch arm, distinct from the uint64 row above.
		{
			name:          "from uint",
			input:         uint(8),
			expected:      8.0,
			shouldSucceed: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, ok := convertToFloat64(tt.input)
			if ok != tt.shouldSucceed {
				t.Errorf("convertToFloat64(%v) success = %v; want %v", tt.input, ok, tt.shouldSucceed)
			}
			if !ok {
				return
			}
			if tt.wantNaN {
				if !math.IsNaN(result) {
					t.Errorf("convertToFloat64(%v) = %f; want NaN", tt.input, result)
				}
			} else if result != tt.expected {
				t.Errorf("convertToFloat64(%v) = %f; want %f", tt.input, result, tt.expected)
			}
		})
	}
}

// TestconvertToInt tests integer conversion with various types
func TestConvertToInt(t *testing.T) {
	// The >MaxInt32 probe values exist as int64 VARIABLES: int(...) of a typed constant
	// overflows the 32-bit compile, while a runtime variable conversion is legal there
	// (same pattern as internal/encoding.go's ParseInt64Fast 64-bit gate).
	bigPlatformInt64 := int64(2147483648)
	bigPlatformNegInt64 := int64(-2147483649)
	platformInt64Fits := math.MaxInt == math.MaxInt64

	tests := []struct {
		name          string
		input         any
		expected      int
		shouldSucceed bool
	}{
		{
			name:          "from int",
			input:         42,
			expected:      42,
			shouldSucceed: true,
		},
		{
			name:          "from int8",
			input:         int8(127),
			expected:      127,
			shouldSucceed: true,
		},
		{
			name:          "from int16",
			input:         int16(1000),
			expected:      1000,
			shouldSucceed: true,
		},
		{
			name:          "from int32",
			input:         int32(50000),
			expected:      50000,
			shouldSucceed: true,
		},
		{
			name:          "from int64 in range",
			input:         int64(100000),
			expected:      100000,
			shouldSucceed: true,
		},
		{
			// int64 VARIABLES: int(int64(<const>)) is a constant-folded conversion that
			// overflows the 32-bit compile; through variables the conversion is runtime,
			// and shouldSucceed follows the platform width (the value fits int only on
			// 64-bit — convertToInt bounds-checks and rejects it on 32-bit).
			name:          "from int64 in range positive (platform-dependent)",
			input:         int64(2147483648), //nolint:gosec // deliberate >MaxInt32 probe value
			expected:      int(bigPlatformInt64),
			shouldSucceed: platformInt64Fits,
		},
		{
			name:          "from int64 in range negative (platform-dependent)",
			input:         int64(-2147483649),
			expected:      int(bigPlatformNegInt64),
			shouldSucceed: platformInt64Fits,
		},
		{
			name:          "from uint in range",
			input:         uint(100),
			expected:      100,
			shouldSucceed: true,
		},
		{
			name:          "from uint8",
			input:         uint8(255),
			expected:      255,
			shouldSucceed: true,
		},
		{
			name:          "from uint16",
			input:         uint16(1000),
			expected:      1000,
			shouldSucceed: true,
		},
		{
			name:          "from uint32 in range",
			input:         uint32(1000000),
			expected:      1000000,
			shouldSucceed: true,
		},
		{
			name:          "from float32 exact",
			input:         float32(42.0),
			expected:      42,
			shouldSucceed: true,
		},
		{
			name:          "from float32 not exact",
			input:         float32(42.5),
			expected:      0,
			shouldSucceed: false,
		},
		{
			name:          "from float64 exact",
			input:         float64(100.0),
			expected:      100,
			shouldSucceed: true,
		},
		{
			name:          "from float64 not exact",
			input:         float64(100.7),
			expected:      0,
			shouldSucceed: false,
		},
		{
			name:          "from string valid",
			input:         "123",
			expected:      123,
			shouldSucceed: true,
		},
		{
			name:          "from string invalid",
			input:         "abc",
			expected:      0,
			shouldSucceed: false,
		},
		{
			name:          "from bool true",
			input:         true,
			expected:      1,
			shouldSucceed: true,
		},
		{
			name:          "from bool false",
			input:         false,
			expected:      0,
			shouldSucceed: true,
		},
		{
			name:          "from json.Number valid",
			input:         json.Number("456"),
			expected:      456,
			shouldSucceed: true,
		},
		{
			name:          "from json.Number invalid",
			input:         json.Number("abc"),
			expected:      0,
			shouldSucceed: false,
		},
		{
			name:          "from nil",
			input:         nil,
			expected:      0,
			shouldSucceed: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, ok := convertToInt(tt.input)
			if ok != tt.shouldSucceed {
				t.Errorf("convertToInt(%v) success = %v; want %v", tt.input, ok, tt.shouldSucceed)
			}
			if ok && result != tt.expected {
				t.Errorf("convertToInt(%v) = %d; want %d", tt.input, result, tt.expected)
			}
		})
	}
}

// TestconvertToString tests string conversion
func TestConvertToString(t *testing.T) {
	tests := []struct {
		name     string
		input    any
		expected string
	}{
		{
			name:     "from string",
			input:    "hello",
			expected: "hello",
		},
		{
			name:     "from []byte",
			input:    []byte("world"),
			expected: "world",
		},
		{
			name:     "from json.Number",
			input:    json.Number("123"),
			expected: "123",
		},
		{
			name:     "from int",
			input:    42,
			expected: "42",
		},
		{
			name:     "from bool",
			input:    true,
			expected: "true",
		},
		{
			name:     "from float64",
			input:    3.14,
			expected: "3.14",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := convertToString(tt.input)
			if result != tt.expected {
				t.Errorf("convertToString(%v) = %s; want %s", tt.input, result, tt.expected)
			}
		})
	}
}

// TestconvertToUint64 tests uint64 conversion
func TestConvertToUint64(t *testing.T) {
	tests := []struct {
		name          string
		input         any
		expected      uint64
		shouldSucceed bool
	}{
		{
			name:          "from uint",
			input:         uint(42),
			expected:      42,
			shouldSucceed: true,
		},
		{
			name:          "from uint64 max",
			input:         uint64(18446744073709551615),
			expected:      18446744073709551615,
			shouldSucceed: true,
		},
		{
			name:          "from positive int",
			input:         100,
			expected:      100,
			shouldSucceed: true,
		},
		{
			name:          "from negative int",
			input:         -1,
			expected:      0,
			shouldSucceed: false,
		},
		{
			name:          "from string",
			input:         "123",
			expected:      123,
			shouldSucceed: true,
		},
		{
			name:          "from negative string",
			input:         "-123",
			expected:      0,
			shouldSucceed: false,
		},
		{
			name:          "from float64 positive exact",
			input:         float64(42.0),
			expected:      42,
			shouldSucceed: true,
		},
		{
			name:          "from float64 negative",
			input:         float64(-42.0),
			expected:      0,
			shouldSucceed: false,
		},
		// Rows folded from boundary_test.go TestHelpers_Conversions/convertToUint64Arms :
		// the float32 arms, the 1e30 overflow rejection, the MaxUint64 Number literal, and the
		// negative-Number rejection.
		{
			name:          "from float32 exact",
			input:         float32(7),
			expected:      7,
			shouldSucceed: true,
		},
		{
			name:          "from float32 fraction",
			input:         float32(7.5),
			expected:      0,
			shouldSucceed: false,
		},
		{
			name:          "from float64 overflow",
			input:         1e30,
			expected:      0,
			shouldSucceed: false,
		},
		{
			name:          "from json.Number small",
			input:         json.Number("42"),
			expected:      42,
			shouldSucceed: true,
		},
		{
			name:          "from json.Number max uint64",
			input:         json.Number("18446744073709551615"),
			expected:      ^uint64(0),
			shouldSucceed: true,
		},
		{
			name:          "from json.Number negative",
			input:         json.Number("-1"),
			expected:      0,
			shouldSucceed: false,
		},
		{
			name:          "from bool true",
			input:         true,
			expected:      1,
			shouldSucceed: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, ok := convertToUint64(tt.input)
			if ok != tt.shouldSucceed {
				t.Errorf("convertToUint64(%v) success = %v; want %v", tt.input, ok, tt.shouldSucceed)
			}
			if ok && result != tt.expected {
				t.Errorf("convertToUint64(%v) = %d; want %d", tt.input, result, tt.expected)
			}
		})
	}
}

// TestIsDeletedMarker tests the internal isDeletedMarker function.
// Covers both branches: the sentinel itself (true) and everything else (false).
func TestIsDeletedMarker(t *testing.T) {
	// Positive branch: the package-level sentinel must be recognized.
	if !isDeletedMarker(deletedMarker) {
		t.Error("isDeletedMarker(deletedMarker) should return true")
	}
	// A distinct empty-struct pointer must NOT match (identity, not type).
	if isDeletedMarker(&struct{}{}) {
		t.Error("isDeletedMarker must compare by pointer identity, not type")
	}

	// Negative branch: nil and regular values are not the marker.
	for _, v := range []any{nil, 1, "test", map[string]any{"key": "value"}} {
		if isDeletedMarker(v) {
			t.Errorf("isDeletedMarker(%v) should return false", v)
		}
	}
}

// TestEncodeConfig_Clone tests EncodeConfig.Clone method
func TestEncodeConfig_Clone(t *testing.T) {
	original := &Config{
		Pretty:        true,
		Indent:        "  ",
		EscapeHTML:    true,
		CustomEscapes: map[rune]string{'\n': "\\n"},
	}

	cloned := original.Clone()

	// Verify clone is equal
	if cloned.Pretty != original.Pretty {
		t.Error("Clone should copy Pretty")
	}
	if cloned.Indent != original.Indent {
		t.Error("Clone should copy Indent")
	}

	// Modify clone and verify original is unchanged
	cloned.Pretty = false
	if original.Pretty != true {
		t.Error("Modifying clone should not affect original")
	}

	// Verify CustomEscapes is deep copied
	cloned.CustomEscapes['\t'] = "\\t"
	if _, exists := original.CustomEscapes['\t']; exists {
		t.Error("Modifying clone's CustomEscapes should not affect original")
	}

	// Clone of the zero Config must not panic and must stay zero
	// (folded from TestEncodeConfig_Clone_Zero).
	var zero Config
	zeroClone := (&zero).Clone()
	if zeroClone.Pretty != false {
		t.Error("Clone of zero value should have default values")
	}
}

// TestErrorHandling comprehensive error handling tests
func TestErrorMessages(t *testing.T) {
	helper := newTestHelper(t)

	t.Run("PathNotFoundMessage", func(t *testing.T) {
		testData := `{"user": {"name": "John"}}`
		_, err := Get(testData, "user.email")

		helper.AssertError(err)
		var jsonErr *JsonsError
		if errors.As(err, &jsonErr) {
			helper.AssertEqual("get", jsonErr.Op)
			helper.AssertEqual("user.email", jsonErr.Path)
			helper.AssertTrue(strings.Contains(jsonErr.Message, "not found"))
		}
	})

	t.Run("InvalidPathMessage", func(t *testing.T) {
		_, err := Get(`{"test": "value"}`, "[[[")

		helper.AssertError(err)
		if err != nil {
			helper.AssertTrue(strings.Contains(err.Error(), "path") ||
				strings.Contains(err.Error(), "bracket") ||
				strings.Contains(err.Error(), "invalid"))
		}
	})

	t.Run("TypeMismatchMessage", func(t *testing.T) {
		testData := `{"value": "not a number"}`

		// GetInt returns default value on type mismatch
		result := GetInt(testData, "value", 0)
		helper.AssertEqual(0, result)
	})
}

// The former TestErrorRecovery was removed: it asserted
// an always-true property (sequential independent GetString calls); the default-on-missing
// contract it relied on is pinned by TestTypedGetters_DefaultContract (coverage_test.go).

// TestErrorScenarios tests various error scenarios
func TestErrorScenarios(t *testing.T) {
	helper := newTestHelper(t)

	t.Run("InvalidJSON", func(t *testing.T) {
		invalidJSON := []string{
			`{invalid json}`,
			`{"unclosed": "string}`,
			`{"trailing": "comma",}`,
			`{unquoted: "key"}`,
			`{"number": 123.45.67}`,
			`{"array": [1, 2, 3,]}`,
		}

		for _, jsonStr := range invalidJSON {
			t.Run("JSON_"+jsonStr[:10], func(t *testing.T) {
				_, err := Get(jsonStr, "any")
				helper.AssertError(err)
			})
		}
	})

	t.Run("InvalidPaths", func(t *testing.T) {
		testData := `{"user": {"name": "John"}}`

		// Only test paths that should legitimately fail
		invalidPaths := []string{
			"[[[", // Invalid bracket syntax
			"]]]", // Invalid bracket syntax
		}

		for _, path := range invalidPaths {
			t.Run("Path_"+path, func(t *testing.T) {
				_, err := Get(testData, path)
				helper.AssertError(err)
			})
		}
	})

	t.Run("ArrayErrors", func(t *testing.T) {
		testData := `{"arr": [1, 2, 3]}`

		t.Run("InvalidIndex", func(t *testing.T) {
			_, err := Get(testData, "arr[abc]")
			helper.AssertError(err)
		})

		t.Run("ArrayOnNonArray", func(t *testing.T) {
			_, err := Get(testData, "user[0]")
			helper.AssertError(err)
		})
	})

	t.Run("TypeMismatch", func(t *testing.T) {
		testData := `{"str": "value", "num": 42, "bool": true}`

		t.Run("StringAsInt", func(t *testing.T) {
			// GetInt returns default value on type mismatch
			result := GetInt(testData, "str", 0)
			helper.AssertEqual(0, result)
		})

		t.Run("NumberAsString", func(t *testing.T) {
			// GetString converts a JSON number to its string form
			result := GetString(testData, "num", "")
			if result != "42" {
				t.Errorf("GetString on number = %q, want %q", result, "42")
			}
		})

		t.Run("BoolAsInt", func(t *testing.T) {
			// GetInt converts a JSON boolean to 0/1
			result := GetInt(testData, "bool", 0)
			if result != 1 {
				t.Errorf("GetInt on bool = %d, want 1", result)
			}
		})

		t.Run("ObjectAsArray", func(t *testing.T) {
			// GetArray on a non-array value yields an empty result, not the input
			result := GetArray(testData, "str", nil)
			if len(result) != 0 {
				t.Errorf("GetArray on string = %v, want empty", result)
			}
		})

	})

	t.Run("NullHandling", func(t *testing.T) {
		testData := `{"null_value": null, "string_value": "value"}`

		t.Run("GetNull", func(t *testing.T) {
			result, err := Get(testData, "null_value")
			helper.AssertNoError(err)
			helper.AssertNil(result)
		})

		t.Run("GetAsNull", func(t *testing.T) {
			// GetTyped returns the default for a JSON null
			result := GetTyped(testData, "null_value", "")
			if result != "" {
				t.Errorf("GetTyped on null = %q, want the default", result)
			}
		})

		t.Run("GetMissingField", func(t *testing.T) {
			_, err := Get(testData, "missing")
			helper.AssertError(err)
		})
	})

	t.Run("ProcessorClosed", func(t *testing.T) {
		processor, _ := New(DefaultConfig())
		processor.Close()

		testData := `{"test": "value"}`

		_, err := processor.Get(testData, "test")
		helper.AssertError(err)

		var jsonErr *JsonsError
		helper.AssertTrue(errors.As(err, &jsonErr))
	})

	t.Run("EmptyInput", func(t *testing.T) {
		tests := []struct {
			name  string
			input string
		}{
			{"EmptyString", ""},
			{"WhitespaceOnly", "   \n\t  "},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				_, err := Get(tt.input, "any")
				helper.AssertError(err)
			})
		}
	})

	t.Run("ConcurrentErrors", func(t *testing.T) {
		processor, _ := New(DefaultConfig())
		defer processor.Close()

		// Attempt to access after close from multiple goroutines
		done := make(chan error, 5)

		for i := 0; i < 5; i++ {
			go func() {
				_, err := processor.Get(`{"test": "value"}`, "test")
				done <- err
			}()
		}

		// Close while operations might be in flight
		processor.Close()

		for i := 0; i < 5; i++ {
			err := <-done
			// May succeed if it completed before close; if it errors, the only legitimate reason
			// is the processor being closed.
			if err != nil && !strings.Contains(err.Error(), "closed") {
				t.Errorf("in-flight Get after close: unexpected error %v", err)
			}
		}
	})
}

// TestGetStatsWithResourceManager and TestHealthCheckSystem were folded
// into TestProcessorConcurrencyComprehensive ("Stats" / "HealthStatus" subtests) in the
// consolidation; the cannot-fail HealthCheckWithLoad subtest was dropped.

// TestInvalidUnmarshalError tests the InvalidUnmarshalError type
func TestInvalidUnmarshalError(t *testing.T) {
	// Test nil type
	err1 := &InvalidUnmarshalError{Type: nil}
	if err1.Error() != "json: Unmarshal(nil)" {
		t.Errorf("Error() with nil Type = %q, want %q", err1.Error(), "json: Unmarshal(nil)")
	}

	// Test non-pointer type
	strType := reflect.TypeFor[string]()
	err2 := &InvalidUnmarshalError{Type: strType}
	if err2.Error() != "json: Unmarshal(non-pointer string)" {
		t.Errorf("Error() with non-pointer = %q, want %q", err2.Error(), "json: Unmarshal(non-pointer string)")
	}

	// Test nil pointer
	type MyStruct struct{ Field int }
	ptrType := reflect.TypeFor[*MyStruct]()
	err3 := &InvalidUnmarshalError{Type: ptrType}
	if err3.Error() != "json: Unmarshal(nil *json.MyStruct)" {
		t.Errorf("Error() with nil pointer = %q, want %q", err3.Error(), "json: Unmarshal(nil *json.MyStruct)")
	}
}

// TestMarshalerError pins the MarshalerError message and Unwrap chain.
func TestMarshalerError(t *testing.T) {
	type TestType struct{}
	testType := reflect.TypeFor[TestType]()
	wrappedErr := errors.New("marshal failed")

	err1 := &MarshalerError{
		Type:       testType,
		Err:        wrappedErr,
		sourceFunc: "",
	}

	expectedMsg1 := "json: error calling MarshalJSON for type json.TestType: marshal failed"
	if err1.Error() != expectedMsg1 {
		t.Errorf("Error() with empty sourceFunc = %q, want %q", err1.Error(), expectedMsg1)
	}

	// Test Unwrap
	if err1.Unwrap() != wrappedErr {
		t.Errorf("Unwrap() should return wrapped error")
	}

	// Test with custom sourceFunc
	err2 := &MarshalerError{
		Type:       testType,
		Err:        wrappedErr,
		sourceFunc: "MarshalText",
	}

	expectedMsg2 := "json: error calling MarshalText for type json.TestType: marshal failed"
	if err2.Error() != expectedMsg2 {
		t.Errorf("Error() with custom sourceFunc = %q, want %q", err2.Error(), expectedMsg2)
	}
}

// TestStringers_Table covers every small Stringer in one table.
// consolidation of TestOperation_String (types_test.go),
// TestDelim_TypeMethods (core_test.go), TestPatternLevel (coverage_test.go),
// and TestMergeMode_String (production_readiness_test.go).
func TestStringers_Table(t *testing.T) {
	t.Run("operation", func(t *testing.T) {
		cases := []struct {
			op   operation
			want string
		}{
			{opGet, "get"},
			{opSet, "set"},
			{opDelete, "delete"},
			{operation(3), "unknown"},
			{operation(999), "unknown"},
		}
		for _, c := range cases {
			if got := c.op.String(); got != c.want {
				t.Errorf("operation(%d).String() = %q, want %q", c.op, got, c.want)
			}
		}
	})

	t.Run("delim", func(t *testing.T) {
		for delim, want := range map[Delim]string{
			Delim('['): "[",
			Delim(']'): "]",
			Delim('{'): "{",
			Delim('}'): "}",
		} {
			if got := delim.String(); got != want {
				t.Errorf("Delim(%q).String() = %q, want %q", rune(delim), got, want)
			}
		}
	})

	t.Run("patternLevel", func(t *testing.T) {
		cases := []struct {
			level PatternLevel
			want  string
		}{
			{PatternLevelCritical, "critical"},
			{PatternLevelWarning, "warning"},
			{PatternLevelInfo, "info"},
			{PatternLevel(99), "unknown"},
		}
		for _, c := range cases {
			if got := c.level.String(); got != c.want {
				t.Errorf("PatternLevel(%d).String() = %q, want %q", c.level, got, c.want)
			}
		}
	})

	t.Run("mergeMode", func(t *testing.T) {
		cases := []struct {
			mode MergeMode
			want string
		}{
			{MergeUnion, "union"},
			{MergeIntersection, "intersection"},
			{MergeDifference, "difference"},
			{MergeMode(99), "unknown(99)"},
		}
		for _, c := range cases {
			if got := c.mode.String(); got != c.want {
				t.Errorf("MergeMode(%d).String() = %q, want %q", c.mode, got, c.want)
			}
		}
	})
}

// TestProcessorConcurrencyComprehensive consolidates processor and concurrency tests
// This replaces: processor_concurrency_test.go, concurrency_test.go
func TestProcessorConcurrencyComprehensive(t *testing.T) {
	helper := newTestHelper(t)

	t.Run("Processoroperations", func(t *testing.T) {
		processor, _ := New()
		defer processor.Close()

		testData := `{
			"user": {"name": "John", "age": 30},
			"items": [1, 2, 3, 4, 5],
			"active": true
		}`

		t.Run("GetMultiple", func(t *testing.T) {
			paths := []string{"user.name", "user.age", "active"}
			results, err := processor.GetMultiple(testData, paths)
			helper.AssertNoError(err)
			helper.AssertEqual(3, len(results))
			helper.AssertEqual("John", results["user.name"])
		})

		t.Run("ProcessBatch", func(t *testing.T) {
			operations := []BatchOperation{
				{Type: "get", JSONStr: `{"name": "John"}`, Path: "name", ID: "op1"},
				{Type: "set", JSONStr: `{"age": 30}`, Path: "age", Value: 35, ID: "op2"},
			}

			batchResults, err := processor.ProcessBatch(operations)
			helper.AssertNoError(err)
			helper.AssertEqual(2, len(batchResults))
		})

		t.Run("Stats", func(t *testing.T) {
			_, _ = processor.Get(testData, "user.name")
			stats := processor.GetStats()
			// IsClosed check folded from TestGetStatsWithResourceManager.
			helper.AssertFalse(stats.IsClosed)
			helper.AssertTrue(stats.OperationCount > 0)
		})

		t.Run("HealthStatus", func(t *testing.T) {
			health := processor.GetHealthStatus()
			helper.AssertNotNil(health)
			helper.AssertTrue(len(health.Checks) > 0)
		})

		t.Run("Cacheoperations", func(t *testing.T) {
			got, err := processor.Get(testData, "user.name")
			if err != nil || got != "John" {
				t.Errorf("Get = (%v, %v), want (John, nil)", got, err)
			}
			processor.ClearCache()
			// After clearing, the value must still resolve from a fresh parse.
			got, err = processor.Get(testData, "user.name")
			if err != nil || got != "John" {
				t.Errorf("Get after ClearCache = (%v, %v), want (John, nil)", got, err)
			}

			samplePaths := []string{"user.name", "active"}
			if _, err := processor.WarmupCache(testData, samplePaths); err != nil {
				t.Errorf("WarmupCache error: %v", err)
			}
		})

		t.Run("Lifecycle", func(t *testing.T) {
			p, _ := New()
			helper.AssertFalse(p.IsClosed())
			p.Close()
			helper.AssertTrue(p.IsClosed())

			_, err := p.Get(`{"test": "value"}`, "test")
			helper.AssertError(err)
		})
	})

	t.Run("Concurrentoperations", func(t *testing.T) {
		t.Run("ConcurrentReads", func(t *testing.T) {
			jsonStr := generateComplexJSON()
			concurrencyTester := newConcurrencyTester(t, 20, 100)

			concurrencyTester.run(func(workerID, iteration int) error {
				paths := []string{
					"users[0].name",
					"settings.appName",
					"statistics.totalUsers",
				}
				path := paths[workerID%len(paths)]
				_, err := Get(jsonStr, path)
				return err
			})
		})

		t.Run("ConcurrentWrites", func(t *testing.T) {
			originalJSON := `{"counters": {"a": 0, "b": 0}}`
			var results []string
			var resultsMutex sync.Mutex

			concurrencyTester := newConcurrencyTester(t, 10, 50)
			concurrencyTester.run(func(workerID, iteration int) error {
				counterKey := fmt.Sprintf("counters.%c", 'a'+workerID%2)
				result, err := Set(originalJSON, counterKey, workerID*1000+iteration)
				if err != nil {
					return err
				}
				resultsMutex.Lock()
				results = append(results, result)
				resultsMutex.Unlock()
				return nil
			})

			helper.AssertTrue(len(results) > 0)
		})

		t.Run("Mixedoperations", func(t *testing.T) {
			baseJSON := `{"data": {"counter": 0}, "array": [1, 2, 3]}`
			var operations atomic.Int64

			concurrencyTester := newConcurrencyTester(t, 15, 100)
			concurrencyTester.run(func(workerID, iteration int) error {
				operations.Add(1)
				switch iteration % 3 {
				case 0:
					_, err := Get(baseJSON, "data.counter")
					return err
				case 1:
					_, err := Set(baseJSON, "data.counter", iteration)
					return err
				case 2:
					_, err := Get(baseJSON, "array[1]")
					return err
				}
				return nil
			})

			helper.AssertTrue(operations.Load() > 0)
		})

		t.Run("SharedProcessor", func(t *testing.T) {
			processor, _ := New()
			defer processor.Close()

			jsonStr := generateComplexJSON()
			concurrencyTester := newConcurrencyTester(t, 25, 200)

			concurrencyTester.run(func(workerID, iteration int) error {
				switch iteration % 2 {
				case 0:
					_, err := processor.Get(jsonStr, "users[0].name")
					return err
				case 1:
					_, err := Set(jsonStr, fmt.Sprintf("worker_%d", workerID), iteration)
					return err
				}
				return nil
			})
		})

		t.Run("MultipleProcessors", func(t *testing.T) {
			const numProcessors = 10
			const operationsPerProcessor = 100

			jsonStr := `{"test": "value", "number": 42}`
			var wg sync.WaitGroup
			var totalOps, totalErrors atomic.Int64

			for range numProcessors {
				wg.Go(func() {
					processor, _ := New()
					defer processor.Close()

					for range operationsPerProcessor {
						totalOps.Add(1)
						_, err := processor.Get(jsonStr, "test")
						if err != nil {
							totalErrors.Add(1)
						}
					}
				})
			}

			wg.Wait()
			helper.AssertEqual(int64(numProcessors*operationsPerProcessor), totalOps.Load())
			helper.AssertEqual(int64(0), totalErrors.Load())
		})

		t.Run("CacheThreadSafety", func(t *testing.T) {
			config := DefaultConfig()
			config.EnableCache = true
			config.MaxCacheSize = 100

			processor, _ := New(config)
			defer processor.Close()

			jsonStr := `{"cached": "value", "number": 123}`
			const numWorkers = 15
			const operationsPerWorker = 100

			var wg sync.WaitGroup
			for range numWorkers {
				wg.Go(func() {
					for j := range operationsPerWorker {
						if j%2 == 0 {
							processor.Get(jsonStr, "cached")
						} else {
							processor.Get(jsonStr, fmt.Sprintf("dynamic_%d", j))
						}
					}
				})
			}

			wg.Wait()
			stats := processor.GetStats()
			helper.AssertTrue(stats.HitCount+stats.MissCount > 0)
		})
	})

	// Additional concurrency tests from concurrency_test.go
	t.Run("ConcurrentAccessDetailed", func(t *testing.T) {
		t.Run("ConcurrentReadsWithProcessor", func(t *testing.T) {
			proc, _ := New(DefaultConfig())
			defer proc.Close()

			testData := `{"users": [` + genUserFragments(100) + `]}`

			concurrency := 20
			iterations := 100

			var wg sync.WaitGroup
			errors := make(chan error, concurrency*iterations)

			for range concurrency {
				wg.Go(func() {
					for j := range iterations {
						_, err := proc.Get(testData, fmt.Sprintf("users[%d]", j%100))
						if err != nil {
							errors <- err
						}
					}
				})
			}

			wg.Wait()
			close(errors)

			for err := range errors {
				t.Errorf("Concurrent read error: %v", err)
			}
		})

		t.Run("ConcurrentWritesWithPackageFuncs", func(t *testing.T) {
			testData := `{"counter": 0}`

			concurrency := 10
			iterations := 50

			var wg sync.WaitGroup
			results := make(chan string, concurrency*iterations)

			for i := range concurrency {
				wg.Go(func() {
					for j := range iterations {
						result, err := Set(testData, "counter", i*iterations+j)
						if err == nil {
							results <- result
						}
					}
				})
			}

			wg.Wait()
			close(results)

			count := 0
			for range results {
				count++
			}
			helper.AssertTrue(count > 0)
		})

		t.Run("ConcurrentMixedReadWrite", func(t *testing.T) {
			proc, _ := New(DefaultConfig())
			defer proc.Close()

			testData := `{"data": {"value": 0}}`
			var testDataMu sync.Mutex

			concurrency := 15
			iterations := 50

			var wg sync.WaitGroup

			for i := 0; i < concurrency; i++ {
				wg.Add(1)
				go func(workerID int) {
					defer wg.Done()
					for j := 0; j < iterations; j++ {
						if workerID%2 == 0 {
							testDataMu.Lock()
							localData := testData
							testDataMu.Unlock()
							proc.Get(localData, "data.value")
						} else {
							testDataMu.Lock()
							newData, _ := Set(testData, "data.value", workerID*100+j)
							testData = newData
							testDataMu.Unlock()
						}
					}
				}(i)
			}

			wg.Wait()
		})

		t.Run("ConcurrentProcessorsIndependence", func(t *testing.T) {
			concurrency := 10
			iterations := 20

			testData := `{"test": "value"}`

			var wg sync.WaitGroup

			for i := 0; i < concurrency; i++ {
				wg.Add(1)
				go func(workerID int) {
					defer wg.Done()

					proc, _ := New(DefaultConfig())
					defer proc.Close()

					for j := 0; j < iterations; j++ {
						proc.Get(testData, "test")
					}
				}(i)
			}

			wg.Wait()
		})
	})

	t.Run("ConcurrentCacheoperations", func(t *testing.T) {
		t.Run("CacheConcurrency", func(t *testing.T) {
			config := DefaultConfig()
			config.EnableCache = true
			config.MaxCacheSize = 100

			proc, _ := New(config)
			defer proc.Close()

			testData := `{"user": {"name": "Alice", "age": 30}}`

			concurrency := 20
			iterations := 100

			var wg sync.WaitGroup

			for i := 0; i < 10; i++ {
				proc.Get(testData, "user.name")
			}

			for i := 0; i < concurrency; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for j := 0; j < iterations; j++ {
						proc.Get(testData, "user.name")
						proc.Get(testData, "user.age")
					}
				}()
			}

			wg.Wait()

			stats := proc.GetStats()
			helper.AssertTrue(stats.HitCount > 0)
		})

		t.Run("CacheInvalidation", func(t *testing.T) {
			config := DefaultConfig()
			config.EnableCache = true
			config.CacheTTL = 100 * time.Millisecond

			proc, _ := New(config)
			defer proc.Close()

			testData := `{"value": "test"}`

			first, err := proc.Get(testData, "value")
			if err != nil || first != "test" {
				t.Fatalf("Get before TTL expiry = (%v, %v), want (test, nil)", first, err)
			}

			time.Sleep(150 * time.Millisecond)

			// The expired entry must be re-parsed, not served stale: the value
			// still resolves and stays correct after the TTL window.
			second, err := proc.Get(testData, "value")
			if err != nil || second != "test" {
				t.Errorf("Get after TTL expiry = (%v, %v), want (test, nil)", second, err)
			}
		})
	})

	t.Run("ConcurrentIteratoroperations", func(t *testing.T) {
		t.Run("ConcurrentForeach", func(t *testing.T) {
			testData := `{"items": [` + genItemFragments(50) + `]}`

			concurrency := 10
			iterations := 20

			var wg sync.WaitGroup
			mu := sync.Mutex{}
			totalCount := 0

			for i := 0; i < concurrency; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for j := 0; j < iterations; j++ {
						err := ForeachWithPath(testData, "items", func(key any, item *IterableValue) {
							mu.Lock()
							totalCount++
							mu.Unlock()
						})
						if err != nil {
							t.Errorf("Foreach error: %v", err)
						}
					}
				}()
			}

			wg.Wait()
			helper.AssertEqual(concurrency*iterations*50, totalCount)
		})

		t.Run("ConcurrentForeachNested", func(t *testing.T) {
			testData := `{"data": {"users": [` + genUserFragments(20) + `]}}`

			concurrency := 5
			iterations := 10

			var wg sync.WaitGroup

			for i := 0; i < concurrency; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for j := 0; j < iterations; j++ {
						ForeachNested(testData, func(key any, item *IterableValue) {})
					}
				}()
			}

			wg.Wait()
		})
	})

	t.Run("RaceConditionTests", func(t *testing.T) {
		t.Run("ConcurrentConfigModification", func(t *testing.T) {
			config := DefaultConfig()

			concurrency := 10
			var wg sync.WaitGroup

			for i := 0; i < concurrency; i++ {
				wg.Add(1)
				go func(workerID int) {
					defer wg.Done()

					localConfig := (&config).Clone()
					localConfig.Validate()
				}(i)
			}

			wg.Wait()
		})

		t.Run("SharedProcessorStats", func(t *testing.T) {
			proc, _ := New(DefaultConfig())
			defer proc.Close()

			testData := `{"data": "value"}`

			concurrency := 20
			iterations := 100

			var wg sync.WaitGroup

			for i := 0; i < concurrency; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for j := 0; j < iterations; j++ {
						proc.GetStats()
						proc.Get(testData, "data")
						proc.GetHealthStatus()
					}
				}()
			}

			wg.Wait()

			result, err := proc.Get(testData, "data")
			if err == nil {
				if result != "value" {
					t.Errorf("Expected 'value', got '%v'", result)
				}
			}
		})
	})

	t.Run("ConcurrentStressTest", func(t *testing.T) {
		if testing.Short() {
			t.Skip("Skipping stress test in short mode")
		}

		t.Run("HighConcurrency", func(t *testing.T) {
			proc, _ := New(DefaultConfig())
			defer proc.Close()

			testData := generateComplexJSON()

			concurrency := 50
			operations := 1000

			ct := newConcurrencyTester(t, concurrency, operations)
			ct.run(func(workerID, iteration int) error {
				switch iteration % 4 {
				case 0:
					_, err := proc.Get(testData, "users[0].name")
					return err
				case 1:
					_, err := proc.Get(testData, "settings")
					return err
				case 2:
					_, err := proc.Get(testData, "statistics")
					return err
				default:
					_ = proc.GetStats()
					return nil
				}
			})
		})

		t.Run("RapidClose", func(t *testing.T) {
			for i := 0; i < 20; i++ {
				proc, _ := New(DefaultConfig())
				proc.Get(`{"test": "value"}`, "test")
				proc.Close()
			}
		})
	})

	t.Run("ProcessorLifecycleConcurrency", func(t *testing.T) {
		t.Run("CloseDuringoperations", func(t *testing.T) {
			proc, _ := New(DefaultConfig())

			testData := `{"test": "value"}`

			concurrency := 10
			var wg sync.WaitGroup

			for i := 0; i < concurrency; i++ {
				wg.Add(1)
				go func(workerID int) {
					defer wg.Done()

					for j := 0; j < 100; j++ {
						_, err := proc.Get(testData, "test")
						if err != nil {
							break
						}
						time.Sleep(time.Microsecond)
					}
				}(i)
			}

			time.Sleep(10 * time.Millisecond)
			proc.Close()

			wg.Wait()
		})

		t.Run("GlobalProcessorConcurrency", func(t *testing.T) {
			p, _ := New(DefaultConfig())
			SetGlobalProcessor(p)
			defer ShutdownGlobalProcessor()

			testData := `{"test": "value"}`

			concurrency := 20
			var wg sync.WaitGroup

			for i := 0; i < concurrency; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for j := 0; j < 50; j++ {
						Get(testData, "test")
					}
				}()
			}

			wg.Wait()
		})
	})
}

// TestResourceManager tests resource management functionality
func TestResourceManager(t *testing.T) {
	helper := newTestHelper(t)

	t.Run("ResourcePools", func(t *testing.T) {
		processor, _ := New()
		defer processor.Close()

		// Inlined from testProcessorResourcePools (removed from test_helpers_test.go): get/put
		// round-trip on the processor path-segment pool.
		segments := processor.getPathSegments()
		if segments == nil {
			t.Errorf("Resource pools should be functional: getPathSegments returned nil")
		} else {
			processor.putPathSegments(segments)
		}
	})

	t.Run("MemoryEfficiency", func(t *testing.T) {
		processor, _ := New()
		defer processor.Close()

		testData := `{"data": {"nested": {"deep": "value"}}}`

		// Perform multiple operations to test memory efficiency
		for i := 0; i < 100; i++ {
			_, err := processor.Get(testData, "data.nested.deep")
			helper.AssertNoError(err)
		}

		// The 100 Gets above must be reflected in the operation counter
		// (the former `>= 0` check could never fail).
		stats := processor.GetStats()
		if stats.OperationCount < 100 {
			t.Errorf("OperationCount = %d after 100 successful Gets, want >= 100", stats.OperationCount)
		}
	})
}

// TestSchemaComprehensive pins DefaultSchema's zero-constraint contract.
// The former "constraint fields" / "mutable constraint updates" /
// "exclusive with numeric constraints" subtests asserted Go struct-literal
// semantics (write a field, read it back) and were removed .
func TestSchemaComprehensive(t *testing.T) {
	s := DefaultSchema()
	if s == nil {
		t.Fatal("DefaultSchema() returned nil")
	}
	for _, set := range []bool{s.hasMinLength, s.hasMaxLength, s.hasMinimum, s.hasMaximum, s.hasMinItems, s.hasMaxItems} {
		if set {
			t.Error("DefaultSchema should have no constraints set")
		}
	}
}

// TestSyntaxError tests the SyntaxError type
func TestSyntaxError(t *testing.T) {
	err := &SyntaxError{
		msg:    "invalid character 'a' looking for beginning of value",
		Offset: 42,
	}

	expectedMsg := "invalid character 'a' looking for beginning of value"
	if err.Error() != expectedMsg {
		t.Errorf("Error() = %q, want %q", err.Error(), expectedMsg)
	}

	if err.Offset != 42 {
		t.Errorf("Offset = %d, want 42", err.Offset)
	}
}

// TestAccessResultConversions consolidates the five former per-method tests
// (TestAccessResult_AsBool, TestAccessResult_AsFloat64, TestAccessResult_AsInt,
// TestAccessResult_AsString, TestAccessResult_AsStringConverted) into one
// table with a converter column.
//
// Note the deliberate strictness split this table pins: AccessResult.AsInt and AsFloat64 reject
// bool while the package-level convertToInt/convertToFloat64 accept it (see TestConvertToInt /
// TestConvertToFloat64); both behaviors are intentional and covered explicitly
// below and in those tests.
func TestAccessResultConversions(t *testing.T) {
	// Converter adapters give every row the same (any, error) shape.
	convAsBool := func(r AccessResult) (any, error) { v, err := r.AsBool(); return v, err }
	convAsFloat64 := func(r AccessResult) (any, error) { v, err := r.AsFloat64(); return v, err }
	convAsInt := func(r AccessResult) (any, error) { v, err := r.AsInt(); return v, err }
	convAsString := func(r AccessResult) (any, error) { v, err := r.AsString(); return v, err }
	convAsStringConverted := func(r AccessResult) (any, error) { v, err := r.AsStringConverted(); return v, err }

	tests := []struct {
		name        string
		convert     func(AccessResult) (any, error)
		value       any
		exists      bool
		expected    any
		expectError bool
	}{
		// AsBool: only bool and ParseBool-able strings are accepted.
		{"AsBool bool true", convAsBool, true, true, true, false},
		{"AsBool bool false", convAsBool, false, true, false, false},
		{"AsBool string true", convAsBool, "true", true, true, false},
		{"AsBool string false", convAsBool, "false", true, false, false},
		{"AsBool string 1", convAsBool, "1", true, true, false},
		{"AsBool string 0", convAsBool, "0", true, false, false},
		{"AsBool not exists", convAsBool, nil, false, false, true},
		{"AsBool int rejected", convAsBool, 1, true, false, true},
		{"AsBool string invalid", convAsBool, "maybe", true, false, true},

		// AsFloat64: numeric-like inputs convert; bool is rejected
		// (stricter than convertToFloat64, which accepts bool).
		{"AsFloat64 float64 value", convAsFloat64, 3.14159, true, 3.14159, false},
		{"AsFloat64 float32 value", convAsFloat64, float32(2.5), true, 2.5, false},
		{"AsFloat64 int value", convAsFloat64, 42, true, 42.0, false},
		{"AsFloat64 int64 value", convAsFloat64, int64(1234567890), true, 1234567890.0, false},
		{"AsFloat64 uint64 value", convAsFloat64, uint64(1234567890), true, 1234567890.0, false},
		{"AsFloat64 string number", convAsFloat64, "3.14", true, 3.14, false},
		{"AsFloat64 not exists", convAsFloat64, nil, false, 0, true},
		{"AsFloat64 string invalid", convAsFloat64, "abc", true, 0, true},
		{"AsFloat64 bool rejected", convAsFloat64, true, true, 0, true},

		// AsInt: numeric-like inputs convert; bool is rejected (stricter than convertToInt,
		// which maps bool to 0/1 — see the "from bool" rows in TestConvertToInt).
		{"AsInt int value", convAsInt, 42, true, 42, false},
		{"AsInt int8 value", convAsInt, int8(127), true, 127, false},
		{"AsInt int16 value", convAsInt, int16(1000), true, 1000, false},
		{"AsInt int32 value", convAsInt, int32(50000), true, 50000, false},
		{"AsInt int64 value", convAsInt, int64(100000), true, 100000, false},
		{"AsInt uint value", convAsInt, uint(100), true, 100, false},
		{"AsInt uint8 value", convAsInt, uint8(255), true, 255, false},
		{"AsInt uint16 value", convAsInt, uint16(1000), true, 1000, false},
		{"AsInt uint32 value", convAsInt, uint32(100000), true, 100000, false},
		{"AsInt float32 exact", convAsInt, float32(42.0), true, 42, false},
		{"AsInt float64 exact", convAsInt, float64(100.0), true, 100, false},
		{"AsInt string number", convAsInt, "123", true, 123, false},
		{"AsInt not exists", convAsInt, nil, false, 0, true},
		{"AsInt float non-integer", convAsInt, 42.5, true, 0, true},
		{"AsInt string invalid", convAsInt, "abc", true, 0, true},
		{"AsInt bool rejected", convAsInt, true, true, 0, true},

		// AsString: strict — non-string inputs are an error
		// (contrast AsStringConverted, which formats any value).
		{"AsString valid string", convAsString, "hello", true, "hello", false},
		{"AsString not exists", convAsString, nil, false, "", true},
		{"AsString non-string rejected", convAsString, 123, true, "", true},

		// AsStringConverted: non-string inputs are formatted via fmt.
		{"AsStringConverted valid string", convAsStringConverted, "hello", true, "hello", false},
		{"AsStringConverted int converts", convAsStringConverted, 123, true, "123", false},
		{"AsStringConverted not exists", convAsStringConverted, nil, false, "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.convert(AccessResult{Value: tt.value, Exists: tt.exists})
			if tt.expectError {
				if err == nil {
					t.Errorf("%s(%v) should return an error, got (%v, nil)", tt.name, tt.value, got)
				}
				return
			}
			if err != nil {
				t.Errorf("%s(%v) unexpected error: %v", tt.name, tt.value, err)
				return
			}
			if got != tt.expected {
				t.Errorf("%s(%v) = %v, want %v", tt.name, tt.value, got, tt.expected)
			}
		})
	}
}

// TestResult_Ok / TestResult_Unwrap / TestResult_UnwrapOr were merged
// into TestAccessResultOkUnwrapUnwrapOr (bottom of this file): one
// scenario table drives both result twins, Result[T] and AccessResult.

// TestUnifiedResourceManager tests the internal pool functionality
func TestUnifiedResourceManager(t *testing.T) {
	// Merged from the former PathSegmentPoolReuse + PathSegmentPool subtests:
	// identical get/put/get/put sequence, plus the capacity assertion.
	t.Run("PathSegmentPool", func(t *testing.T) {
		seg1 := internal.GetPathSegmentSlice(8)
		if seg1 == nil {
			t.Fatal("GetPathSegmentSlice returned nil")
		}
		if cap(*seg1) == 0 {
			t.Error("PathSegment should have capacity")
		}
		internal.PutPathSegmentSlice(seg1)

		seg2 := internal.GetPathSegmentSlice(8)
		if seg2 == nil {
			t.Fatal("GetPathSegmentSlice returned nil on second call")
		}
		internal.PutPathSegmentSlice(seg2)
	})

	t.Run("BufferPool", func(t *testing.T) {
		buf1 := internal.GetEncoderBuffer()
		buf1.WriteString("test data")
		internal.PutEncoderBuffer(buf1)
	})

	t.Run("ConcurrentAccess", func(t *testing.T) {
		const goroutines = 100
		const opsPerGoroutine = 100

		var wg sync.WaitGroup
		wg.Add(goroutines * 3)

		for i := 0; i < goroutines; i++ {
			go func() {
				defer wg.Done()
				for j := 0; j < opsPerGoroutine; j++ {
					seg := internal.GetPathSegmentSlice(8)
					*seg = append(*seg, internal.PathSegment{Type: internal.PropertySegment, Key: "y"})
					internal.PutPathSegmentSlice(seg)
				}
			}()
		}

		for i := 0; i < goroutines; i++ {
			go func() {
				defer wg.Done()
				for j := 0; j < opsPerGoroutine; j++ {
					seg := internal.GetPathSegmentSlice(8)
					internal.PutPathSegmentSlice(seg)
				}
			}()
		}

		for i := 0; i < goroutines; i++ {
			go func() {
				defer wg.Done()
				for j := 0; j < opsPerGoroutine; j++ {
					buf := internal.GetEncoderBuffer()
					buf.WriteString("concurrent test")
					internal.PutEncoderBuffer(buf)
				}
			}()
		}

		wg.Wait()
	})

	t.Run("SizeLimits", func(t *testing.T) {
		// Oversized slices are handled without panic (cap > 32 is simply not pooled)
		oversized := make([]internal.PathSegment, 64)
		internal.PutPathSegmentSlice(&oversized)

		normal := make([]internal.PathSegment, 0, 8)
		internal.PutPathSegmentSlice(&normal)
	})

}

// TestUnifiedTypeConversion tests generic type conversion. The former
// TestUnifiedTypeConversion_Boundary was merged here in the
// consolidation (nil/direct-assertion/failure rows were duplicates; the array
// unwrap and pointer-target rows are unique and kept).
func TestUnifiedTypeConversion(t *testing.T) {
	tests := []struct {
		name          string
		input         any
		expected      any
		shouldSucceed bool
	}{
		{
			name:          "same type int",
			input:         42,
			expected:      42,
			shouldSucceed: true,
		},
		{
			name:          "same type string",
			input:         "hello",
			expected:      "hello",
			shouldSucceed: true,
		},
		{
			name:          "int to int64",
			input:         42,
			expected:      int64(42),
			shouldSucceed: true,
		},
		{
			name:          "int to float64",
			input:         42,
			expected:      42.0,
			shouldSucceed: true,
		},
		{
			name:          "string to int",
			input:         "123",
			expected:      123,
			shouldSucceed: true,
		},
		{
			name:          "string to bool",
			input:         "true",
			expected:      true,
			shouldSucceed: true,
		},
		{
			// a JSON null is NOT a conversion success — reporting success let a
			// null wrapped in a single-element array bypass getTypedWithDefault's default
			// while a bare null took it. nil now reports false so the caller's default
			// (or the fallback's type-mismatch error) applies.
			name:          "nil to string",
			input:         nil,
			expected:      "",
			shouldSucceed: false,
		},
		{
			name:          "nil to int",
			input:         nil,
			expected:      0,
			shouldSucceed: false,
		},
		{
			name:          "invalid conversion",
			input:         "not a number",
			expected:      0,
			shouldSucceed: false,
		},
		// Folded from TestUnifiedTypeConversion_Boundary: a single-element array is unwrapped
		// to its value.
		{
			name:          "single element array unwrap",
			input:         []any{42},
			expected:      42,
			shouldSucceed: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			switch tt.expected.(type) {
			case int:
				result, ok := unifiedTypeConversion[int](tt.input)
				if ok != tt.shouldSucceed {
					t.Errorf("unifiedTypeConversion[int](%v) success = %v; want %v", tt.input, ok, tt.shouldSucceed)
				}
				if ok && result != tt.expected.(int) {
					t.Errorf("unifiedTypeConversion[int](%v) = %d; want %d", tt.input, result, tt.expected)
				}
			case int64:
				result, ok := unifiedTypeConversion[int64](tt.input)
				if ok != tt.shouldSucceed {
					t.Errorf("unifiedTypeConversion[int64](%v) success = %v; want %v", tt.input, ok, tt.shouldSucceed)
				}
				if ok && result != tt.expected.(int64) {
					t.Errorf("unifiedTypeConversion[int64](%v) = %d; want %d", tt.input, result, tt.expected)
				}
			case float64:
				result, ok := unifiedTypeConversion[float64](tt.input)
				if ok != tt.shouldSucceed {
					t.Errorf("unifiedTypeConversion[float64](%v) success = %v; want %v", tt.input, ok, tt.shouldSucceed)
				}
				if ok && result != tt.expected.(float64) {
					t.Errorf("unifiedTypeConversion[float64](%v) = %f; want %f", tt.input, result, tt.expected)
				}
			case bool:
				result, ok := unifiedTypeConversion[bool](tt.input)
				if ok != tt.shouldSucceed {
					t.Errorf("unifiedTypeConversion[bool](%v) success = %v; want %v", tt.input, ok, tt.shouldSucceed)
				}
				if ok && result != tt.expected.(bool) {
					t.Errorf("unifiedTypeConversion[bool](%v) = %v; want %v", tt.input, result, tt.expected)
				}
			case string:
				result, ok := unifiedTypeConversion[string](tt.input)
				if ok != tt.shouldSucceed {
					t.Errorf("unifiedTypeConversion[string](%v) success = %v; want %v", tt.input, ok, tt.shouldSucceed)
				}
				if ok && result != tt.expected.(string) {
					t.Errorf("unifiedTypeConversion[string](%v) = %s; want %s", tt.input, result, tt.expected)
				}
			}
		})
	}

	// Folded from TestUnifiedTypeConversion_Boundary: target type *int
	// (Pointer kind) exercises the pointer branch. Whether the conversion
	// reports ok is implementation-defined; a non-nil result must hold 42.
	t.Run("pointer_target", func(t *testing.T) {
		got, ok := unifiedTypeConversion[*int](42)
		if ok {
			if got == nil || *got != 42 {
				t.Errorf("pointer conversion got %v, want *42", got)
			}
		}
	})
}

// The single-element unwrap loop is depth-capped at deepCopyMaxDepth: a self-referential
// []any terminates with a not-ok verdict (the marshal fallback's error path) instead of
// spinning forever, and a chain beyond the tree-depth bound is treated as unreachable
// scalar. A chain within the bound still unwraps.
func TestUnifiedTypeConversion_UnwrapLoopBounded(t *testing.T) {
	self := make([]any, 1)
	self[0] = self
	if _, ok := unifiedTypeConversion[string](self); ok {
		t.Error("cyclic []any: want not-ok, got ok")
	}
	if _, ok := unifiedTypeConversion[int](self); ok {
		t.Error("cyclic []any (int target): want not-ok, got ok")
	}

	deep := any(42)
	for i := 0; i < deepCopyMaxDepth+10; i++ {
		deep = []any{deep}
	}
	if _, ok := unifiedTypeConversion[int](deep); ok {
		t.Error("single-element chain beyond deepCopyMaxDepth: want not-ok, got ok")
	}

	within := any(42)
	for i := 0; i < 10; i++ {
		within = []any{within}
	}
	got, ok := unifiedTypeConversion[int](within)
	if !ok || got != 42 {
		t.Errorf("single-element chain within bound: got (%d, %v), want (42, true)", got, ok)
	}
}

// TestUnmarshalTypeError tests the UnmarshalTypeError type
func TestUnmarshalTypeError(t *testing.T) {
	// Test without Struct/Field
	err1 := &UnmarshalTypeError{
		Value:  "number",
		Type:   reflect.TypeFor[int](),
		Offset: 10,
	}
	expectedMsg1 := "json: cannot unmarshal number into Go value of type int"
	if err1.Error() != expectedMsg1 {
		t.Errorf("Error() without Struct/Field = %q, want %q", err1.Error(), expectedMsg1)
	}

	// Test with Struct and Field
	err2 := &UnmarshalTypeError{
		Value:  "string",
		Type:   reflect.TypeFor[int](),
		Offset: 20,
		Struct: "MyStruct",
		Field:  "Field",
	}
	expectedMsg2 := "json: cannot unmarshal string into Go struct field MyStruct.Field of type int"
	if err2.Error() != expectedMsg2 {
		t.Errorf("Error() with Struct/Field = %q, want %q", err2.Error(), expectedMsg2)
	}

	// Test Unwrap with nil error
	if err1.Unwrap() != nil {
		t.Errorf("Unwrap() with nil Err should return nil")
	}

	// Test Unwrap with error
	wrappedErr := errors.New("wrapped error")
	err3 := &UnmarshalTypeError{
		Value:  "bool",
		Type:   reflect.TypeFor[string](),
		Offset: 5,
		Err:    wrappedErr,
	}
	if err3.Unwrap() != wrappedErr {
		t.Errorf("Unwrap() should return wrapped error")
	}
}

// TestUnsupportedTypeError tests the UnsupportedTypeError type
func TestUnsupportedTypeError(t *testing.T) {
	chType := reflect.TypeOf(make(chan int))
	err := &UnsupportedTypeError{Type: chType}

	expectedMsg := "json: unsupported type: chan int"
	if err.Error() != expectedMsg {
		t.Errorf("Error() = %q, want %q", err.Error(), expectedMsg)
	}
}

// TestUnsupportedValueError tests the UnsupportedValueError type
func TestUnsupportedValueError(t *testing.T) {
	// Create a function value (which is unsupported)
	fn := func() {}
	val := reflect.ValueOf(fn)

	err := &UnsupportedValueError{
		Value: val,
		Str:   "func()",
	}

	expectedMsg := "json: unsupported value: func()"
	if err.Error() != expectedMsg {
		t.Errorf("Error() = %q, want %q", err.Error(), expectedMsg)
	}
}

// TestValidationError tests ValidationError.Error method
func TestValidationError(t *testing.T) {
	t.Run("with path", func(t *testing.T) {
		ve := &ValidationError{Path: "user.name", Message: "is required"}
		expected := "validation error at path 'user.name': is required"
		if got := ve.Error(); got != expected {
			t.Errorf("ValidationError.Error() = %v, want %v", got, expected)
		}
	})

	t.Run("without path", func(t *testing.T) {
		ve := &ValidationError{Path: "", Message: "invalid format"}
		expected := "validation error: invalid format"
		if got := ve.Error(); got != expected {
			t.Errorf("ValidationError.Error() = %v, want %v", got, expected)
		}
	})
}

// ---------------------------------------------------------------------------
// typed map/slice conversion coverage (helpers.go convertToMapWithDepth,
// convertToSliceWithDepth) exercised through the generic GetTyped[T] API.
// ---------------------------------------------------------------------------

// TestGetTyped_TypedMapConversion verifies GetTyped coerces JSON values into a strongly-typed map
// (e.g. numeric strings -> int).
func TestGetTyped_TypedMapConversion(t *testing.T) {
	got := GetTyped[map[string]int](`{"a":"1","b":"2","c":3}`, ".")
	if got["a"] != 1 || got["b"] != 2 || got["c"] != 3 {
		t.Errorf("typed map conversion = %v, want {a:1 b:2 c:3}", got)
	}
}

// TestGetTyped_TypedSliceConversion verifies GetTyped coerces a JSON array into a strongly-typed
// slice, including numeric narrowing.
func TestGetTyped_TypedSliceConversion(t *testing.T) {
	got := GetTyped[[]int](`[1,2,3]`, ".")
	if len(got) != 3 || got[0] != 1 || got[1] != 2 || got[2] != 3 {
		t.Errorf("typed slice conversion = %v, want [1 2 3]", got)
	}
	// float-valued JSON numbers are narrowed to int
	gotF := GetTyped[[]int](`[1.0,2.0]`, ".")
	if len(gotF) != 2 || gotF[0] != 1 || gotF[1] != 2 {
		t.Errorf("float->int slice conversion = %v, want [1 2]", gotF)
	}
}

// ============================================================================
// ERROR TYPE TESTS (merged from errors_test.go)
// ============================================================================

// TestJsonsErrorIs verifies the Is method including nil receiver.
func TestJsonsErrorIs(t *testing.T) {
	tests := []struct {
		name     string
		receiver *JsonsError
		target   error
		want     bool
	}{
		{
			name:     "nil receiver with nil target",
			receiver: nil,
			target:   nil,
			want:     true,
		},
		{
			name:     "nil receiver with non-nil target",
			receiver: nil,
			target:   ErrInvalidJSON,
			want:     false,
		},
		{
			name:     "non-nil receiver with nil target",
			receiver: &JsonsError{Op: "get", Message: "test"},
			target:   nil,
			want:     false,
		},
		{
			name:     "matching Op, Path, Err",
			receiver: &JsonsError{Op: "get", Path: "data", Err: ErrPathNotFound},
			target:   &JsonsError{Op: "get", Path: "data", Err: ErrPathNotFound},
			want:     true,
		},
		{
			name:     "mismatched Op",
			receiver: &JsonsError{Op: "get", Path: "data", Err: ErrPathNotFound},
			target:   &JsonsError{Op: "set", Path: "data", Err: ErrPathNotFound},
			want:     false,
		},
		{
			name:     "mismatched Path",
			receiver: &JsonsError{Op: "get", Path: "data", Err: ErrPathNotFound},
			target:   &JsonsError{Op: "get", Path: "other", Err: ErrPathNotFound},
			want:     false,
		},
		{
			name:     "mismatched Err",
			receiver: &JsonsError{Op: "get", Path: "data", Err: ErrPathNotFound},
			target:   &JsonsError{Op: "get", Path: "data", Err: ErrInvalidJSON},
			want:     false,
		},
		{
			name:     "nil Err fields match",
			receiver: &JsonsError{Op: "get", Path: "data"},
			target:   &JsonsError{Op: "get", Path: "data"},
			want:     true,
		},
		{
			name:     "one nil Err other non-nil Err",
			receiver: &JsonsError{Op: "get", Path: "data"},
			target:   &JsonsError{Op: "get", Path: "data", Err: ErrPathNotFound},
			want:     false,
		},
		{
			name:     "underlying sentinel matches via errors.Is",
			receiver: &JsonsError{Op: "get", Message: "not found", Err: ErrPathNotFound},
			target:   ErrPathNotFound,
			want:     true,
		},
		{
			name:     "underlying sentinel does not match",
			receiver: &JsonsError{Op: "get", Message: "not found", Err: ErrPathNotFound},
			target:   ErrInvalidJSON,
			want:     false,
		},
		{
			name:     "no underlying error, target is sentinel",
			receiver: &JsonsError{Op: "get", Message: "test"},
			target:   ErrInvalidJSON,
			want:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.receiver.Is(tt.target)
			if got != tt.want {
				t.Errorf("JsonsError.Is() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestSafeError verifies SafeError strips internal context from errors.
func TestSafeError(t *testing.T) {
	tests := []struct {
		name  string
		input error
		want  string
	}{
		{"nil returns empty", nil, ""},
		// Rows folded in from security_test.go TestPanicProtectionSafeErrorNilErr.
		{"JsonsError with nil Err falls back to Message", &JsonsError{Op: "test", Message: "something went wrong"}, "something went wrong"},
		{"JsonsError with nil Err and empty Message is not empty", &JsonsError{Op: "test"}, "!empty"},
		{"JsonsError returns sentinel message", &JsonsError{Op: "get", Path: "users.admin.password", Message: "not found", Err: ErrPathNotFound}, "path not found"},
		{"plain error returns full message", errors.New("something went wrong"), "something went wrong"},
		{"security error strips context", newSecurityError("parse", "dangerous input"), "security violation detected"},
		{"size limit error strips context", newSizeLimitError("load", 1<<30, 1<<20), "size limit exceeded"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := SafeError(tt.input)
			if tt.want == "!empty" {
				if got == "" {
					t.Errorf("SafeError() = %q, want non-empty", got)
				}
				return
			}
			if got != tt.want {
				t.Errorf("SafeError() = %q, want %q", got, tt.want)
			}
		})
	}
}

// SafeError must not leak filesystem paths carried by OS-shaped errors (CWE-209):
// *fs.PathError / *os.LinkError — including when a JSONL engine wraps them in a plain
// fmt.Errorf — render as the static "file operation failed", while the full Error()
// channel keeps the operator-facing detail.
func TestSafeError_OSShapedErrorsRedacted(t *testing.T) {
	pathErr := &fs.PathError{Op: "open", Path: filepath.Join("C:", "secret", "data.json"), Err: errors.New("permission denied")}
	linkErr := &os.LinkError{Op: "rename", Old: filepath.Join("C:", "secret", "a"), New: filepath.Join("C:", "secret", "b"), Err: errors.New("file exists")}

	for name, err := range map[string]error{"fs.PathError": pathErr, "os.LinkError": linkErr} {
		if got := SafeError(err); got != "file operation failed" {
			t.Errorf("SafeError(%s) = %q, want the static redaction", name, got)
		}
		wrapped := fmt.Errorf("jsonl line 3: %w", err)
		if got := SafeError(wrapped); got != "file operation failed" {
			t.Errorf("SafeError(wrapped %s) = %q, want the static redaction", name, got)
		}
	}

	// Dual-channel contract: the operator-facing Error() output still carries the path.
	if !strings.Contains(pathErr.Error(), "data.json") {
		t.Fatal("test setup: PathError.Error() should embed the path")
	}
	if got := SafeError(pathErr); strings.Contains(got, "secret") || strings.Contains(got, "data.json") {
		t.Errorf("SafeError leaked the path: %q", got)
	}
}

// TestRedactedPath verifies path redaction for safe logging.
func TestRedactedPath(t *testing.T) {
	tests := []struct {
		name string
		path string
		want string
	}{
		{"empty returns empty", "", ""},
		{"short path returns masked", "users.name", "***"},
		{"exactly 32 returns masked", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "***"},
		{"long path returns fully masked", "this.is.a.very.long.path.that.exceeds.thirty.two.characters", "***"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RedactedPath(tt.path)
			if got != tt.want {
				t.Errorf("RedactedPath(%q) = %q, want %q", tt.path, got, tt.want)
			}
		})
	}
}

// ============================================================================
// HELPERS BOUNDARY TESTS (merged from helpers_boundary_test.go)
// Targets helpers.go: isEmptyOrZero, convertToInt64, containerGetProperty,
// copyResultForCaller + deepCopy family, unifiedTypeConversion.
// ============================================================================

// TestIsEmptyOrZero_Boundary exercises isEmptyOrZero (helpers.go).
func TestIsEmptyOrZero_Boundary(t *testing.T) {
	tests := []struct {
		name string
		v    any
		want bool
	}{
		{"nil", nil, true},
		{"empty_string", "", true},
		{"nonempty_string", "x", false},
		{"int_zero", 0, true},
		{"int_nonzero", 1, false},
		{"int8_zero", int8(0), true},
		{"int16_zero", int16(0), true},
		{"int32_zero", int32(0), true},
		{"int64_zero", int64(0), true},
		{"uint_zero", uint(0), true},
		{"uint8_zero", uint8(0), true},
		{"uint16_zero", uint16(0), true},
		{"uint32_zero", uint32(0), true},
		{"uint64_zero", uint64(0), true},
		{"float32_zero", float32(0), true},
		{"float64_zero", float64(0), true},
		{"float64_nonzero", float64(1.5), false},
		{"bool_false", false, true},
		{"bool_true", true, false},
		{"number_zero", Number("0"), true},
		// Rows folded from boundary_test.go isEmptyOrZeroArms : the fractional-zero
		// literal and the malformed-Number negative.
		{"number_fractional_zero", Number("0.0"), true},
		{"number_nonzero", Number("5"), false},
		{"stdjson_number_zero", json.Number("0"), true},
		{"stdjson_number_junk", json.Number("junk"), false},
		{"empty_any_slice", []any{}, true},
		{"nonempty_any_slice", []any{1}, false},
		{"empty_string_map", map[string]any{}, true},
		{"nonempty_string_map", map[string]any{"a": 1}, false},
		{"empty_any_map", map[any]any{}, true},
		{"nonempty_any_map", map[any]any{"a": 1}, false},
		{"default_struct", struct{}{}, false},
		{"default_chan", make(chan int), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isEmptyOrZero(tt.v); got != tt.want {
				t.Errorf("isEmptyOrZero(%v) = %v, want %v", tt.v, got, tt.want)
			}
		})
	}
}

// TestConvertToInt64 is the int64 conversion test (convertToInt64,
// helpers.go). It merges the former TestConvertToInt64, its _EdgeCases
// variant, and the int64 boundary rows of TestTypeConversionBoundaryConditions.
func TestConvertToInt64(t *testing.T) {
	tests := []struct {
		name   string
		v      any
		want   int64
		wantOk bool
	}{
		{"int", 42, 42, true},
		{"int64", int64(42), 42, true},
		{"int64_max", int64(math.MaxInt64), math.MaxInt64, true},
		{"int64_min", int64(math.MinInt64), math.MinInt64, true},
		{"uint64_in_range", uint64(math.MaxInt64), math.MaxInt64, true},
		{"uint64_out_of_range", uint64(math.MaxUint64), 0, false},
		{"float64_whole", float64(42.0), 42, true},
		{"float64_fractional", float64(3.14), 0, false},
		{"float32_whole", float32(42.0), 42, true},
		{"float32_fractional", float32(3.14), 0, false},
		{"string_valid", "42", 42, true},
		{"string_invalid", "abc", 0, false},
		{"bool_true", true, 1, true},
		{"bool_false", false, 0, true},
		{"stdjson_number_valid", json.Number("42"), 42, true},
		{"stdjson_number_invalid", json.Number("abc"), 0, false},
		{"unsupported_slice", []any{1}, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := convertToInt64(tt.v)
			if ok != tt.wantOk || got != tt.want {
				t.Errorf("convertToInt64(%v) = (%d, %v), want (%d, %v)", tt.v, got, ok, tt.want, tt.wantOk)
			}
		})
	}
}

// TestContainerGetProperty exercises containerGetProperty (helpers.go).
func TestContainerGetProperty(t *testing.T) {
	t.Run("string_map_hit", func(t *testing.T) {
		v, ok := containerGetProperty(map[string]any{"k": "v"}, "k")
		if !ok || v != "v" {
			t.Errorf("got (%v, %v), want (v, true)", v, ok)
		}
	})
	t.Run("string_map_miss", func(t *testing.T) {
		v, ok := containerGetProperty(map[string]any{"k": "v"}, "missing")
		if ok || v != nil {
			t.Errorf("got (%v, %v), want (nil, false)", v, ok)
		}
	})
	t.Run("any_map_hit", func(t *testing.T) {
		v, ok := containerGetProperty(map[any]any{"k": "v"}, "k")
		if !ok || v != "v" {
			t.Errorf("got (%v, %v), want (v, true)", v, ok)
		}
	})
	t.Run("non_map", func(t *testing.T) {
		v, ok := containerGetProperty("not a map", "k")
		if ok || v != nil {
			t.Errorf("got (%v, %v), want (nil, false)", v, ok)
		}
	})
}

// TestDeepCopySubtree exercises deepCopySubtree + the deepCopy family (helpers.go) —
// the copy engine copyResultForCaller (Get/GetCompiled/GetFromParsed's shared tail) routes through.
func TestDeepCopySubtree(t *testing.T) {
	t.Run("primitive_returned_as_is", func(t *testing.T) {
		got, err := deepCopySubtree(float64(42))
		if err != nil || got != float64(42) {
			t.Errorf("primitive not returned as-is: (%v, %v)", got, err)
		}
		got, err = deepCopySubtree(Number("42"))
		if err != nil || got != Number("42") {
			t.Errorf("Number not returned as-is: (%v, %v)", got, err)
		}
	})
	t.Run("container_deep_copied", func(t *testing.T) {
		orig := map[string]any{"a": []any{1, 2, 3}}
		got, err := deepCopySubtree(orig)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		cp, ok := got.(map[string]any)
		if !ok {
			t.Fatalf("expected map, got %T", got)
		}
		// Mutating the copy must not affect the original.
		cp["a"].([]any)[0] = 99
		if orig["a"].([]any)[0] == 99 {
			t.Error("deepCopySubtree returned a shallow reference, not a deep copy")
		}
	})
	t.Run("depth_limit_returns_error", func(t *testing.T) {
		// Build a structure nested deeper than deepCopyMaxDepth (200).
		deep := any(map[string]any{"v": 1})
		for i := 0; i < 210; i++ {
			deep = map[string]any{"n": deep}
		}
		got, err := deepCopySubtree(deep)
		// The error must propagate; the value side is a nil (or typed-nil, which an
		// interface comparison reports as non-nil) container — never a populated copy.
		if err == nil {
			t.Fatal("expected an error on pathologically deep input, got nil")
		}
		if got != nil && !reflect.ValueOf(got).IsNil() {
			t.Errorf("expected a nil container alongside the error, got %v", got)
		}
	})
	t.Run("typed_nil_containers_stay_null", func(t *testing.T) {
		// A typed-nil map/slice is JSON null (containerIsMap): the copy must preserve
		// the typed null, not rewrite it into an empty container.
		got, err := deepCopySubtree(map[string]any(nil))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		m, ok := got.(map[string]any)
		if !ok || m != nil {
			t.Errorf("typed-nil map rewritten: got %#v, want typed-nil map", got)
		}
		got, err = deepCopySubtree([]any(nil))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		s, ok := got.([]any)
		if !ok || s != nil {
			t.Errorf("typed-nil slice rewritten: got %#v, want typed-nil slice", got)
		}
		got, err = deepCopySubtree(map[string]any{"m": map[string]any(nil), "s": []any(nil)})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		top := got.(map[string]any)
		nm, okM := top["m"].(map[string]any)
		ns, okS := top["s"].([]any)
		if !okM || nm != nil || !okS || ns != nil {
			t.Errorf("nested typed-nil containers rewritten: %#v", got)
		}
	})
}

func TestDeepCopySubtreeWithDepth_Boundary(t *testing.T) {
	t.Run("nil", func(t *testing.T) {
		got, err := deepCopySubtreeWithDepth(nil, 0)
		if err != nil || got != nil {
			t.Errorf("got (%v, %v), want (nil, nil)", got, err)
		}
	})
	t.Run("number_preserved", func(t *testing.T) {
		got, err := deepCopySubtreeWithDepth(Number("42"), 0)
		if err != nil || got != Number("42") {
			t.Errorf("Number not preserved: got (%v, %v)", got, err)
		}
	})
	t.Run("nested_map_with_slice", func(t *testing.T) {
		in := map[string]any{"a": []any{1, map[string]any{"b": 2}}}
		got, err := deepCopySubtreeWithDepth(in, 0)
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		out := got.(map[string]any)
		// Mutate to confirm independence.
		out["a"].([]any)[0] = 99
		if in["a"].([]any)[0] == 99 {
			t.Error("deep copy is not independent")
		}
	})
	t.Run("depth_limit", func(t *testing.T) {
		if _, err := deepCopySubtreeWithDepth(map[string]any{"a": 1}, 201); err == nil {
			t.Error("expected depth-limit error")
		}
	})
	t.Run("map_depth_limit", func(t *testing.T) {
		if _, err := deepCopyJSONMapWithDepth(map[string]any{"a": 1}, 201); err == nil {
			t.Error("expected depth-limit error for map")
		}
	})
	t.Run("slice_depth_limit", func(t *testing.T) {
		if _, err := deepCopyJSONSliceWithDepth([]any{1}, 201); err == nil {
			t.Error("expected depth-limit error for slice")
		}
	})
}

// ============================================================================ AccessResult
// Ok/Unwrap/UnwrapOr (folded from coverage_gaps_test.go)
// ============================================================================
// ----------------------------------------------------------------------------- AccessResult.Ok /
// Unwrap / UnwrapOr (types.go)
// -----------------------------------------------------------------------------

// TestAccessResultOkUnwrapUnwrapOr covers the Ok/Unwrap/UnwrapOr accessors of both result twins —
// Result[T] (types.go) and AccessResult — through one scenario table, plus their interaction
// with a real SafeGet result. It absorbed the former TestResult_Ok / TestResult_Unwrap /
// TestResult_UnwrapOr. The twins differ in exactly one place:
// Result.Ok additionally requires Error == nil.
func TestAccessResultOkUnwrapUnwrapOr(t *testing.T) {
	scenarios := []struct {
		name               string
		exists             bool
		withError          bool
		unwrapDefault      int
		wantOkResult       bool
		wantOkAccess       bool
		wantResultUnwrap   int
		wantAccessUnwrap   any
		wantResultUnwrapOr int
		wantAccessUnwrapOr any
	}{
		{
			name:               "valid result",
			exists:             true,
			unwrapDefault:      0,
			wantOkResult:       true,
			wantOkAccess:       true,
			wantResultUnwrap:   42,
			wantAccessUnwrap:   42,
			wantResultUnwrapOr: 42,
			wantAccessUnwrapOr: 42,
		},
		{
			name:               "result with error",
			exists:             true,
			withError:          true,
			unwrapDefault:      100,
			wantOkResult:       false,
			wantOkAccess:       true,
			wantResultUnwrap:   0,
			wantAccessUnwrap:   42,
			wantResultUnwrapOr: 100,
			wantAccessUnwrapOr: 42,
		},
		{
			name:               "result not exists",
			exists:             false,
			unwrapDefault:      200,
			wantOkResult:       false,
			wantOkAccess:       false,
			wantResultUnwrap:   0,
			wantAccessUnwrap:   nil,
			wantResultUnwrapOr: 200,
			wantAccessUnwrapOr: 200,
		},
		{
			name:               "result with error and not exists",
			exists:             false,
			withError:          true,
			unwrapDefault:      100,
			wantOkResult:       false,
			wantOkAccess:       false,
			wantResultUnwrap:   0,
			wantAccessUnwrap:   nil,
			wantResultUnwrapOr: 100,
			wantAccessUnwrapOr: 100,
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			var forcedErr error
			if sc.withError {
				forcedErr = fmt.Errorf("error")
			}
			res := Result[int]{Value: 42, Exists: sc.exists, Error: forcedErr}
			if got := res.Ok(); got != sc.wantOkResult {
				t.Errorf("Result.Ok() = %v, want %v", got, sc.wantOkResult)
			}
			if got := res.Unwrap(); got != sc.wantResultUnwrap {
				t.Errorf("Result.Unwrap() = %v, want %v", got, sc.wantResultUnwrap)
			}
			if got := res.UnwrapOr(sc.unwrapDefault); got != sc.wantResultUnwrapOr {
				t.Errorf("Result.UnwrapOr(%d) = %v, want %v", sc.unwrapDefault, got, sc.wantResultUnwrapOr)
			}

			// AccessResult has no Error field; the error column affects only
			// the Result[T] expectations above.
			acc := AccessResult{Value: 42, Exists: sc.exists}
			if got := acc.Ok(); got != sc.wantOkAccess {
				t.Errorf("AccessResult.Ok() = %v, want %v", got, sc.wantOkAccess)
			}
			if got := acc.Unwrap(); got != sc.wantAccessUnwrap {
				t.Errorf("AccessResult.Unwrap() = %v, want %v", got, sc.wantAccessUnwrap)
			}
			if got := acc.UnwrapOr(sc.unwrapDefault); got != sc.wantAccessUnwrapOr {
				t.Errorf("AccessResult.UnwrapOr(%d) = %v, want %v", sc.unwrapDefault, got, sc.wantAccessUnwrapOr)
			}
		})
	}

	// Interaction with a real SafeGet result.
	t.Run("SafeGetInteraction", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()

		hit := p.SafeGet(`{"a":1}`, "a")
		if !hit.Ok() || hit.Unwrap() != float64(1) || hit.UnwrapOr(9) != float64(1) {
			t.Errorf("hit: Ok=%v Unwrap=%v UnwrapOr=%v", hit.Ok(), hit.Unwrap(), hit.UnwrapOr(9))
		}

		miss := p.SafeGet(`{"a":1}`, "b")
		if miss.Ok() || miss.Unwrap() != nil || miss.UnwrapOr(9) != 9 {
			t.Errorf("miss: Ok=%v Unwrap=%v UnwrapOr=%v", miss.Ok(), miss.Unwrap(), miss.UnwrapOr(9))
		}

		// Zero-value AccessResult behaves as a miss.
		var zero AccessResult
		if zero.Ok() || zero.Unwrap() != nil || zero.UnwrapOr("d") != "d" {
			t.Error("zero AccessResult must behave as a miss")
		}
	})
}

// -----------------------------------------------------------------------------
// sizeLimitedReader probe paths + streamMaxSize (iterator_stream.go)
// -----------------------------------------------------------------------------

// ============================================================================
// deepCopySliceWithDepth bounds (folded from coverage_gaps_test.go)
// ============================================================================
// -----------------------------------------------------------------------------
// deepCopySliceWithDepth (helpers.go)
// -----------------------------------------------------------------------------

// TestDeepCopySliceWithDepth covers isolation (mutating the copy leaves the original untouched)
// and the depth-limit error branch.
func TestDeepCopySliceWithDepth(t *testing.T) {
	original := []any{
		map[string]any{"k": "v"},
		[]any{1.0, 2.0},
		"scalar",
	}
	copied, err := deepCopySliceWithDepth(original, 0)
	if err != nil {
		t.Fatal(err)
	}
	copied[0].(map[string]any)["k"] = "mutated"
	copied[1].([]any)[0] = 99.0
	if original[0].(map[string]any)["k"] != "v" || original[1].([]any)[0] != 1.0 {
		t.Error("mutating the copy leaked into the original")
	}

	if _, err := deepCopySliceWithDepth(original, deepCopyMaxDepth+1); err == nil {
		t.Error("depth beyond deepCopyMaxDepth: expected error")
	}
}

// ============================================================================ deepCopy helper
// tables (folded from boundary_test.go and coverage_test.go)
// ============================================================================

// TestDeepCopyValueWithDepth_Types covers the type-specific fast paths and the marshal/unmarshal
// fallback, including its error branch.
func TestDeepCopyValueWithDepth_Types(t *testing.T) {
	tests := []struct {
		name  string
		value any
	}{
		{"nil", nil},
		{"json.Number", json.Number("1.5")},
		{"Number alias", Number("2.5")},
		{"map[string]string", map[string]string{"k": "v"}},
		{"[]string", []string{"a"}},
		{"[]int", []int{1}},
		{"[]float64", []float64{1.5}},
		{"[]bool", []bool{true}},
		{"struct via fallback", struct{ X int }{7}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := deepCopyValueWithDepth(tt.value, 0)
			if err != nil {
				t.Fatalf("deepCopyValueWithDepth(%v): %v", tt.value, err)
			}
			if tt.value == nil && got != nil {
				t.Errorf("nil should copy to nil, got %v", got)
			}
		})
	}

	// Unmarshalable values must surface the marshal error, not panic.
	if _, err := deepCopyValueWithDepth(make(chan int), 0); err == nil {
		t.Error("channel should fail to deep-copy via the marshal fallback")
	}

	// The depth limit must trigger instead of recursing to stack overflow.
	deep := any(map[string]any{})
	for range deepCopyMaxDepth + 5 {
		deep = map[string]any{"child": deep}
	}
	if _, err := deepCopyValueWithDepth(deep, 0); err == nil {
		t.Error("deeply nested value should exceed the copy depth limit")
	} else if !strings.Contains(err.Error(), "depth limit") {
		t.Errorf("unexpected depth error: %v", err)
	}
}

// TestDeepCopy_FastPathAndFallback covers the deepCopy dispatcher: the JSON-specialized fast path
// and its fallback for non-JSON types.
func TestDeepCopy_FastPathAndFallback(t *testing.T) {
	fast := map[string]any{"list": []any{1, "two", false}, "nested": map[string]any{"x": 1.5}}
	got, err := deepCopy(fast)
	if err != nil {
		t.Fatalf("deepCopy(fast): %v", err)
	}
	gotMap := got.(map[string]any)
	gotMap["mutated"] = true
	if _, exists := fast["mutated"]; exists {
		t.Error("deepCopy result shares state with the source map")
	}

	slow, err := deepCopy(struct{ A []int }{A: []int{1, 2}})
	if err != nil {
		t.Fatalf("deepCopy(fallback): %v", err)
	}
	if b, err := json.Marshal(slow); err != nil || string(b) != `{"A":[1,2]}` {
		t.Errorf("fallback copy marshaled to %s (err %v), want {\"A\":[1,2]}", b, err)
	}
}

// TestDeepCopySliceBranch verifies deepCopy produces deep (not shallow) copies of arrays
// with nested containers. The copy flows through the deepCopySubtree fast path (Get's cache
// isolation uses this). The deepCopySliceWithDepth fallback branch is unreachable for []any —
// the fast path succeeds first — see the the re-gate contract dead-code finding in changes.log.
func TestDeepCopySliceBranch(t *testing.T) {
	original := []any{
		1, "two", 3.5, true, nil,
		[]any{4, map[string]any{"k": "v"}},
		map[string]any{"nested": []any{5}},
	}
	copied, err := deepCopy(original)
	if err != nil {
		t.Fatalf("deepCopy error: %v", err)
	}
	arr, ok := copied.([]any)
	if !ok {
		t.Fatalf("deepCopy([]any) returned %T, want []any", copied)
	}
	if len(arr) != len(original) {
		t.Errorf("copied length = %d, want %d", len(arr), len(original))
	}

	// Mutating the copy must not affect the original — deep, not shallow.
	if inner, ok := arr[5].([]any); ok {
		if m, ok := inner[1].(map[string]any); ok {
			m["k"] = "mutated"
		}
	}
	if inner, ok := original[5].([]any); ok {
		if m, ok := inner[1].(map[string]any); ok {
			if m["k"] != "v" {
				t.Errorf("deepCopy is not deep: mutating the copy changed the original (k=%q)", m["k"])
			}
		}
	}
}

// String renders the operation enum; kept beside the test that pins it — production code
// routes op names through the opName* constants directly.
func (op operation) String() string {
	switch op {
	case opGet:
		return opNameGet
	case opSet:
		return opNameSet
	case opDelete:
		return opNameDelete
	default:
		return "unknown"
	}
}

// TestDefaultSchemaConfig pins the DefaultSchemaConfig constructor: the additional-properties default is a
// pointer to true, and the returned config is accepted by NewSchema unchanged.
func TestDefaultSchemaConfig(t *testing.T) {
	cfg := DefaultSchemaConfig()
	if cfg.AdditionalProperties == nil {
		t.Fatal("AdditionalProperties = nil, want pointer to true")
	}
	if !*cfg.AdditionalProperties {
		t.Errorf("*AdditionalProperties = false, want true")
	}

	// Exercise the schema built from the default config through the public validation funnel.
	schema := NewSchema(cfg)
	p, err := New()
	if err != nil {
		t.Fatalf("New(): %v", err)
	}
	defer p.Close()
	violations, err := p.ValidateSchema(`{"name":"x"}`, schema)
	if err != nil {
		t.Fatalf("ValidateSchema = %v, want success", err)
	}
	if len(violations) != 0 {
		t.Errorf("violations = %v, want none (additionalProperties defaults to allowed)", violations)
	}
}
