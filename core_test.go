package json

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cybergodev/json/internal"
)

// Merged from: api_test.go, core_test.go, operation_test.go, comprehensive_test.go, path_test.go

// ============================================================================
// Test Helper Functions
// ============================================================================

// getProp gets a property from a map
func getProp(data any, key string) any {
	if m, ok := data.(map[string]any); ok {
		return m[key]
	}
	return nil
}

// slicesEqual compares two slices for equality
func slicesEqual(a, b []any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ============================================================================
// SafeGet API Tests (migrated from api_access_test.go)
// ============================================================================

func TestSafeGetAPI(t *testing.T) {
	tests := []struct {
		name      string
		jsonStr   string
		path      string
		wantExist bool
		wantType  string
	}{
		{"string value", `{"name":"Alice"}`, "name", true, "string"},
		{"number value", `{"age":30}`, "age", true, "float64"},
		{"bool value", `{"active":true}`, "active", true, "bool"},
		{"null value", `{"val":null}`, "val", true, "null"},
		{"nested path", `{"a":{"b":1}}`, "a.b", true, "float64"},
		{"array index", `{"a":[1,2]}`, "a[0]", true, "float64"},
		{"missing path", `{"a":1}`, "missing", false, ""},
		{"empty json", "", "path", false, ""},
		{"empty path", `{"a":1}`, "", false, ""},
		{"invalid json", "invalid", "x", false, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := SafeGet(tt.jsonStr, tt.path)
			if result.Exists != tt.wantExist {
				t.Errorf("SafeGet(%q, %q).Exists = %v, want %v", tt.jsonStr, tt.path, result.Exists, tt.wantExist)
			}
			if tt.wantExist && result.Type != tt.wantType {
				t.Errorf("SafeGet(%q, %q).Type = %q, want %q", tt.jsonStr, tt.path, result.Type, tt.wantType)
			}
		})
	}
}

// ============================================================================
// Benchmark Tests
// ============================================================================

func BenchmarkHandleArrayAccess(b *testing.B) {
	processor, _ := New()
	defer processor.Close()

	arr := make([]any, 1000)
	for i := 0; i < 1000; i++ {
		arr[i] = i
	}

	segment := internal.PathSegment{
		Type:  internal.ArrayIndexSegment,
		Index: 500,
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = processor.handleArrayAccess(arr, segment)
	}
}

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

// BenchmarkMarshal is covered by comprehensive versions in benchmark_test.go

// BenchmarkSet is covered by comprehensive versions in benchmark_test.go

// TestArrayExtensionSignal was removed with the arrayExtensionSignal type
// (D-002: the signal path was unreachable from Set).

// TestArraySliceEdgeCases tests edge cases for array slicing
func TestArraySliceEdgeCases(t *testing.T) {
	jsonStr := `{
		"items": [0, 1, 2, 3, 4, 5, 6, 7, 8, 9]
	}`

	processor, _ := New()
	defer processor.Close()

	tests := []struct {
		name     string
		path     string
		expected []any
	}{
		// Value rows not pinned by operation_test.go TestArraySliceGet
		// (FIX-001: the [:5]/[5:]/[-3:] rows duplicated that table).
		{
			name:     "full slice",
			path:     "items[:]",
			expected: []any{0.0, 1.0, 2.0, 3.0, 4.0, 5.0, 6.0, 7.0, 8.0, 9.0},
		},
		{
			name:     "step slice",
			path:     "items[0:10:2]",
			expected: []any{0.0, 2.0, 4.0, 6.0, 8.0},
		},
		{
			name:     "middle slice",
			path:     "items[1:3]",
			expected: []any{1.0, 2.0},
		},
		{
			name:     "empty result",
			path:     "items[10:15]",
			expected: []any{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := processor.Get(jsonStr, tt.path)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			arr, ok := result.([]any)
			if !ok {
				t.Fatalf("Expected []any, got %T", result)
			}
			if !slicesEqual(arr, tt.expected) {
				t.Errorf("Get(%s) = %v; want %v", tt.path, arr, tt.expected)
			}
		})
	}
}

// TestArraySliceOperations pins the Set-slice mutation contract (the Get
// half lives in the TestArraySliceEdgeCases table above).
func TestArraySliceSetOperations(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("set array slice", func(t *testing.T) {
		jsonStr := `{"items": [1, 2, 3, 4, 5]}`
		result, err := processor.Set(jsonStr, "items[0:2]", []any{10, 20})
		if err != nil {
			t.Fatalf("Set slice error: %v", err)
		}
		// Verify the slice was updated
		var parsed map[string]any
		if err := json.Unmarshal([]byte(result), &parsed); err != nil {
			t.Fatalf("Failed to parse result: %v", err)
		}
		items, ok := parsed["items"].([]any)
		if !ok {
			t.Fatal("items should be an array")
		}
		// Check first two items were replaced
		if len(items) != 5 {
			t.Errorf("Expected 5 items, got %d", len(items))
		}
	})
}

// TestBoundaryConditions tests edge cases and boundary conditions
func TestBoundaryConditions(t *testing.T) {
	helper := newTestHelper(t)

	t.Run("EmptyValues", func(t *testing.T) {
		t.Run("EmptyString", func(t *testing.T) {
			testData := `{"empty": "", "normal": "value"}`

			result, err := Get(testData, "empty")
			helper.AssertNoError(err)
			helper.AssertEqual("", result)

			withDefault := GetTyped[string](testData, "missing", "default")
			helper.AssertEqual("default", withDefault)
		})

		t.Run("EmptyArray", func(t *testing.T) {
			testData := `{"empty": [], "normal": [1, 2, 3]}`

			result := GetArray(testData, "empty", nil)
			helper.AssertEqual(0, len(result))
		})

		t.Run("EmptyObject", func(t *testing.T) {
			testData := `{"empty": {}, "normal": {"key": "value"}}`

			result := GetObject(testData, "empty", nil)
			helper.AssertEqual(0, len(result))
		})

		t.Run("NullValue", func(t *testing.T) {
			testData := `{"null_value": null, "string": "value"}`

			result, err := Get(testData, "null_value")
			helper.AssertNoError(err)
			helper.AssertNil(result)
		})
	})

	t.Run("NumericBoundaries", func(t *testing.T) {
		processor, _ := New(DefaultConfig())
		defer processor.Close()

		t.Run("MaxInt64", func(t *testing.T) {
			testData := `{"max": 9223372036854775807}`

			result, err := processor.Get(testData, "max")
			helper.AssertNoError(err)

			num, ok := result.(float64)
			if !ok {
				t.Fatalf("expected float64, got %T (%v)", result, result)
			}
			// 2^63-1 is not representable in float64: it rounds up to exactly 2^63.
			helper.AssertEqual(float64(math.MaxInt64), num)
		})

		t.Run("MinInt64", func(t *testing.T) {
			testData := `{"min": -9223372036854775808}`

			result, err := processor.Get(testData, "min")
			helper.AssertNoError(err)

			num, ok := result.(float64)
			if !ok {
				t.Fatalf("expected float64, got %T (%v)", result, result)
			}
			helper.AssertTrue(num <= float64(math.MinInt64))
		})

		t.Run("MaxFloat", func(t *testing.T) {
			testData := `{"max_float": 1.7976931348623157e+308}`

			result, err := processor.Get(testData, "max_float")
			helper.AssertNoError(err)

			num, ok := result.(float64)
			if !ok {
				t.Fatalf("expected float64, got %T (%v)", result, result)
			}
			helper.AssertTrue(num > 1.79e308 || num == math.MaxFloat64)
		})

		t.Run("VerySmallFloat", func(t *testing.T) {
			testData := `{"small": 1e-323}`

			result, err := processor.Get(testData, "small")
			helper.AssertNoError(err)

			num, ok := result.(float64)
			if !ok {
				t.Fatalf("expected float64, got %T (%v)", result, result)
			}
			helper.AssertTrue(num >= 0 && num < 1e-300)
		})

		t.Run("ZeroValues", func(t *testing.T) {
			testData := `{"int_zero": 0, "float_zero": 0.0, "bool_false": false}`

			intZero := GetInt(testData, "int_zero", 0)
			helper.AssertEqual(0, intZero)

			floatZero := GetFloat(testData, "float_zero", 0.0)
			helper.AssertEqual(0.0, floatZero)

			boolFalse := GetBool(testData, "bool_false", false)
			helper.AssertFalse(boolFalse)
		})
	})

	t.Run("StringBoundaries", func(t *testing.T) {
		t.Run("VeryLongString", func(t *testing.T) {
			longString := strings.Repeat("a", 100000)
			testData := `{"long": "` + longString + `"}`

			result, err := Get(testData, "long")
			helper.AssertNoError(err)

			if str, ok := result.(string); ok {
				helper.AssertEqual(100000, len(str))
			}
		})

		t.Run("SpecialCharacters", func(t *testing.T) {
			specialChars := `\"\n\r\t\b\f\/\\`
			testData := `{"special": "` + specialChars + `"}`

			result, err := Get(testData, "special")
			helper.AssertNoError(err)

			str, ok := result.(string)
			if !ok {
				t.Fatalf("expected string, got %T (%v)", result, result)
			}
			// Exact decoded value: every JSON escape sequence must resolve.
			helper.AssertEqual("\"\n\r\t\b\f/\\", str)
		})

		t.Run("UnicodeEscape", func(t *testing.T) {
			testData := `{"unicode": "\u0048\u0065\u006c\u006c\u006f"}`

			result, err := Get(testData, "unicode")
			helper.AssertNoError(err)

			if str, ok := result.(string); ok {
				helper.AssertEqual("Hello", str)
			}
		})

		t.Run("Emoji", func(t *testing.T) {
			testData := `{"emoji": "🎉🚀💻"}`

			result, err := Get(testData, "emoji")
			helper.AssertNoError(err)

			str, ok := result.(string)
			if !ok {
				t.Fatalf("expected string, got %T (%v)", result, result)
			}
			helper.AssertEqual("🎉🚀💻", str)
		})
	})

	t.Run("ArrayBoundaries", func(t *testing.T) {
		t.Run("SingleElement", func(t *testing.T) {
			testData := `{"single": [1]}`

			first, _ := Get(testData, "single[0]")
			helper.AssertEqual(float64(1), first)

			last, _ := Get(testData, "single[-1]")
			helper.AssertEqual(float64(1), last)
		})

		t.Run("LargeArray", func(t *testing.T) {
			elements := make([]string, 1000)
			for i := 0; i < 1000; i++ {
				elements[i] = fmt.Sprint(i)
			}
			testData := `{"large": [` + strings.Join(elements, ",") + `]}`

			result := GetArray(testData, "large", nil)
			helper.AssertEqual(1000, len(result))
		})

		t.Run("ArraySlicing", func(t *testing.T) {
			testData := `{"arr": [0, 1, 2, 3, 4, 5, 6, 7, 8, 9]}`

			// Value rows only: the [5:]/[-3:] rows duplicated
			// operation_test.go TestArraySliceGet (FIX-001).
			tests := []struct {
				path     string
				expected []interface{}
			}{
				{"arr[0:3]", []interface{}{float64(0), float64(1), float64(2)}},
				{"arr[:3]", []interface{}{float64(0), float64(1), float64(2)}},
			}

			for _, tt := range tests {
				t.Run(tt.path, func(t *testing.T) {
					result, err := Get(testData, tt.path)
					helper.AssertNoError(err)

					arr, ok := result.([]interface{})
					if !ok {
						t.Fatalf("expected []interface{}, got %T (%v)", result, result)
					}
					for i, exp := range tt.expected {
						helper.AssertEqual(exp, arr[i])
					}
				})
			}
		})
	})

	t.Run("ObjectBoundaries", func(t *testing.T) {
		t.Run("ManyKeys", func(t *testing.T) {
			pairs := make([]string, 100)
			for i := 0; i < 100; i++ {
				pairs[i] = `"key` + fmt.Sprint(i) + `": ` + fmt.Sprint(i)
			}
			testData := `{"many": {` + strings.Join(pairs, ",") + `}}`

			result := GetObject(testData, "many", nil)
			helper.AssertEqual(100, len(result))
		})

		t.Run("DeeplyNested", func(t *testing.T) {
			testData := `{"root": {"level1": {"level2": {"level3": {"level4": {"deep": "value"}}}}}}`

			result, err := Get(testData, "root.level1.level2.level3.level4.deep")
			helper.AssertNoError(err)
			helper.AssertEqual("value", result)
		})

		t.Run("MixedTypes", func(t *testing.T) {
			testData := `{
				"string": "text",
				"number": 42,
				"float": 3.14,
				"bool": true,
				"null": null,
				"array": [1, 2, 3],
				"object": {"nested": "value"}
			}`

			_, err := Get(testData, "string")
			helper.AssertNoError(err)

			_, err = Get(testData, "number")
			helper.AssertNoError(err)

			_, err = Get(testData, "float")
			helper.AssertNoError(err)

			_, err = Get(testData, "bool")
			helper.AssertNoError(err)

			_, err = Get(testData, "null")
			helper.AssertNoError(err)

			_, err = Get(testData, "array")
			helper.AssertNoError(err)

			_, err = Get(testData, "object")
			helper.AssertNoError(err)
		})
	})

	t.Run("WhitespaceHandling", func(t *testing.T) {
		t.Run("LotsOfWhitespace", func(t *testing.T) {
			whitespaceJSON := `{` + strings.Repeat(" \t\n", 1000) + `"key"` + strings.Repeat(" \t\n", 1000) + `:` + strings.Repeat(" \t\n", 1000) + `"value"` + strings.Repeat(" \t\n", 1000) + `}`

			result, err := Get(whitespaceJSON, "key")
			helper.AssertNoError(err)
			helper.AssertEqual("value", result)
		})

		t.Run("NoWhitespace", func(t *testing.T) {
			noSpaceJSON := `{"key":"value"}`
			result, err := Get(noSpaceJSON, "key")
			helper.AssertNoError(err)
			helper.AssertEqual("value", result)
		})
	})

	t.Run("BooleanBoundaries", func(t *testing.T) {
		testData := `{"true": true, "false": false}`

		trueVal := GetBool(testData, "true", false)
		helper.AssertTrue(trueVal)

		falseVal := GetBool(testData, "false", true)
		helper.AssertFalse(falseVal)

		// convertToBool's truthiness matrix lives in types_test.go
		// TestConvertToBool (FIX-001).
	})

	t.Run("TimestampEdgeCases", func(t *testing.T) {
		testData := `{"timestamp": "2024-01-15T10:30:00Z", "epoch": 1705319400}`

		timestamp := GetString(testData, "timestamp", "")
		helper.AssertEqual("2024-01-15T10:30:00Z", timestamp)

		epoch := GetInt(testData, "epoch", 0)
		helper.AssertEqual(1705319400, epoch)
	})
}

// TestCompactBuffer tests compactBuffer function
func TestCompactBuffer(t *testing.T) {
	prettyJSON := `{
		"name": "Alice",
		"age": 30
	}`

	var buf bytes.Buffer
	err := Compact(&buf, []byte(prettyJSON))
	if err != nil {
		t.Fatalf("CompactBuffer error: %v", err)
	}

	result := buf.String()
	if strings.Contains(result, "\n") || strings.Contains(result, "  ") {
		t.Errorf("CompactBuffer should remove whitespace, got: %s", result)
	}
	if !strings.Contains(result, `"name"`) || !strings.Contains(result, `"Alice"`) {
		t.Errorf("CompactBuffer lost data, got: %s", result)
	}
}

// TestComplexPathWithBracesAndBrackets tests paths with both braces and brackets
func TestComplexPathWithBracesAndBrackets(t *testing.T) {
	jsonStr := `{
		"users": [
			{"name": "Alice", "tags": ["a", "b", "c"]},
			{"name": "Bob", "tags": ["d", "e", "f"]}
		]
	}`

	processor, _ := New()
	defer processor.Close()

	tests := []struct {
		name        string
		path        string
		expectError bool
	}{
		{
			name:        "extraction then array",
			path:        "users{tags}[0]",
			expectError: false,
		},
		{
			name:        "array then extraction",
			path:        "users[0]{name}",
			expectError: false,
		},
		{
			name:        "slice then extraction",
			path:        "users[0:1]{name}",
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := processor.Get(jsonStr, tt.path)
			if tt.expectError && err == nil {
				t.Errorf("Expected error for path '%s', but got none", tt.path)
			}
			if !tt.expectError && err != nil {
				t.Errorf("Unexpected error for path '%s': %v", tt.path, err)
			}
		})
	}
}

// TestConfiguration tests configuration creation, validation, and cloning
func TestConfiguration(t *testing.T) {
	helper := newTestHelper(t)

	t.Run("DefaultConfig", func(t *testing.T) {
		config := DefaultConfig()

		helper.AssertNotNil(config)
		helper.AssertTrue(config.EnableCache)
		helper.AssertEqual(defaultCacheSize, config.MaxCacheSize)
		helper.AssertEqual(DefaultCacheTTL, config.CacheTTL)
		helper.AssertEqual(int64(DefaultMaxJSONSize), config.MaxJSONSize)
		helper.AssertEqual(DefaultMaxPathDepth, config.MaxPathDepth)
		helper.AssertFalse(config.StrictMode)
		helper.AssertFalse(config.EnableMetrics)
		helper.AssertFalse(config.EnableHealthCheck)
	})

	t.Run("SecurityConfig", func(t *testing.T) {
		config := SecurityConfig()

		helper.AssertNotNil(config)
		helper.AssertTrue(config.FullSecurityScan)
		helper.AssertTrue(config.EnableValidation)
	})

	t.Run("ConfigClone", func(t *testing.T) {
		original := DefaultConfig()
		original.EnableCache = false
		original.StrictMode = true

		cloned := (&original).Clone()

		helper.AssertNotNil(cloned)
		helper.AssertEqual(original.EnableCache, cloned.EnableCache)
		helper.AssertEqual(original.StrictMode, cloned.StrictMode)

		// Modify clone should not affect original
		cloned.EnableCache = true
		helper.AssertFalse(original.EnableCache)
	})

	t.Run("ConfigValidate", func(t *testing.T) {
		// Clamp scenarios live in TestConfigValidate_Clamps below.
		t.Run("ValidConfig", func(t *testing.T) {
			config := DefaultConfig()
			err := config.Validate()
			helper.AssertNoError(err)
		})

		t.Run("NilConfig", func(t *testing.T) {
			var config *Config
			err := config.Validate()
			helper.AssertError(err)
		})

		t.Run("ZeroValuesGetOrs", func(t *testing.T) {
			config := &Config{}
			err := config.Validate()
			helper.AssertNoError(err)

			// Should have defaults applied
			helper.AssertTrue(config.MaxJSONSize > 0)
			helper.AssertTrue(config.MaxPathDepth > 0)
			helper.AssertTrue(config.MaxConcurrency > 0)
		})
	})

}

// TestConfigValidate_Clamps consolidates the Validate() clamp scenarios from
// the former TestConfiguration/NegativeCacheSize, ClampValues and
// TestConfigurationEdgeCases into one input-to-expected table.
func TestConfigValidate_Clamps(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		check  func(*testing.T, *Config)
	}{
		{
			name:   "negative cache size clamps to 0 and disables cache",
			mutate: func(c *Config) { c.MaxCacheSize = -1 },
			check: func(t *testing.T, c *Config) {
				if c.MaxCacheSize != 0 {
					t.Errorf("MaxCacheSize = %d, want 0", c.MaxCacheSize)
				}
				if c.EnableCache {
					t.Error("EnableCache = true, want false after negative clamp")
				}
			},
		},
		{
			name:   "zero cache size is preserved verbatim",
			mutate: func(c *Config) { c.MaxCacheSize = 0 },
			check: func(t *testing.T, c *Config) {
				if c.MaxCacheSize != 0 {
					t.Errorf("MaxCacheSize = %d, want 0 (no clamp)", c.MaxCacheSize)
				}
			},
		},
		{
			name:   "oversized cache size clamps to the bound",
			mutate: func(c *Config) { c.MaxCacheSize = 10000 },
			check: func(t *testing.T, c *Config) {
				if c.MaxCacheSize > 2000 {
					t.Errorf("MaxCacheSize = %d, want <= 2000", c.MaxCacheSize)
				}
			},
		},
		{
			name:   "oversized JSON size clamps to the bound",
			mutate: func(c *Config) { c.MaxJSONSize = 200 * 1024 * 1024 },
			check: func(t *testing.T, c *Config) {
				if c.MaxJSONSize > 100*1024*1024 {
					t.Errorf("MaxJSONSize = %d, want <= 100MB", c.MaxJSONSize)
				}
			},
		},
		{
			name:   "oversized path depth clamps to the bound",
			mutate: func(c *Config) { c.MaxPathDepth = 300 },
			check: func(t *testing.T, c *Config) {
				if c.MaxPathDepth > 200 {
					t.Errorf("MaxPathDepth = %d, want <= 200", c.MaxPathDepth)
				}
			},
		},
		{
			name:   "zero concurrency falls back to the default",
			mutate: func(c *Config) { c.MaxConcurrency = 0 },
			check: func(t *testing.T, c *Config) {
				if c.MaxConcurrency <= 0 {
					t.Errorf("MaxConcurrency = %d, want > 0", c.MaxConcurrency)
				}
			},
		},
		{
			name:   "excessive concurrency clamps to the bound",
			mutate: func(c *Config) { c.MaxConcurrency = 500 },
			check: func(t *testing.T, c *Config) {
				if c.MaxConcurrency > 200 {
					t.Errorf("MaxConcurrency = %d, want <= 200", c.MaxConcurrency)
				}
			},
		},
		{
			name:   "zero TTL falls back to the default",
			mutate: func(c *Config) { c.CacheTTL = 0 },
			check: func(t *testing.T, c *Config) {
				if c.CacheTTL <= 0 {
					t.Errorf("CacheTTL = %v, want > 0", c.CacheTTL)
				}
			},
		},
		{
			name:   "extreme TTLs are accepted without error",
			mutate: func(c *Config) { c.CacheTTL = time.Hour },
			check: func(t *testing.T, c *Config) {
				if c.CacheTTL != time.Hour {
					t.Errorf("CacheTTL = %v, want unchanged", c.CacheTTL)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := DefaultConfig()
			tt.mutate(&config)
			if err := config.Validate(); err != nil {
				t.Fatalf("Validate() error: %v", err)
			}
			tt.check(t, &config)
		})
	}
}

// TestConfigurationIntegration tests configuration with processor
func TestConfigurationIntegration(t *testing.T) {
	helper := newTestHelper(t)

	t.Run("ProcessorWithConfig", func(t *testing.T) {
		config := DefaultConfig()
		config.EnableCache = true
		config.EnableMetrics = true

		processor, _ := New(config)
		defer processor.Close()

		testData := `{"test": "value"}`

		result, err := processor.Get(testData, "test")
		helper.AssertNoError(err)
		helper.AssertEqual("value", result)

		stats := processor.GetStats()
		helper.AssertTrue(stats.CacheEnabled)
		helper.AssertEqual(config.MaxCacheSize, stats.MaxCacheSize)
	})

	t.Run("SecurityProcessor", func(t *testing.T) {
		processor, _ := New(SecurityConfig())
		defer processor.Close()

		// SecurityConfig caps nesting at 30, so a 50-level document must be
		// rejected (a 30-level document stays within the limit and must not).
		_, err := processor.Get(genNestedJSON(50, "deep"), "a")
		helper.AssertError(err)
		var jsonErr *JsonsError
		if errors.As(err, &jsonErr) {
			helper.AssertEqual(ErrDepthLimit, jsonErr.Err)
		}
	})

	t.Run("LargeDataProcessor", func(t *testing.T) {
		// Use SecurityConfig with adjusted limits for large data
		config := SecurityConfig()
		config.MaxJSONSize = 100 * 1024 * 1024 // 100MB
		config.MaxNestingDepthSecurity = 100
		config.MaxSecurityValidationSize = 500 * 1024 * 1024
		config.MaxObjectKeys = 50000
		config.MaxArrayElements = 50000
		config.MaxPathDepth = 200
		processor, _ := New(config)
		defer processor.Close()

		// Test with large array
		largeArrayData := genJSONArraySize(10000)

		result := GetArray(largeArrayData, "items", nil)
		helper.AssertTrue(len(result) > 0)
	})

	t.Run("SecurityProcessor_WebAPI", func(t *testing.T) {
		processor, _ := New(SecurityConfig())
		defer processor.Close()

		testData := `{"user": "test", "data": {"id": 123}}`

		// Should work with normal data
		result, err := processor.Get(testData, "user")
		helper.AssertNoError(err)
		helper.AssertEqual("test", result)

		// Verify cache is enabled
		stats := processor.GetStats()
		helper.AssertTrue(stats.CacheEnabled)
	})

	t.Run("DefaultProcessor_Fast", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.FullSecurityScan = false
		processor, _ := New(cfg)
		defer processor.Close()

		testData := `{"items": [1, 2, 3, 4, 5]}`

		result := processor.GetArray(testData, "items", nil)
		helper.AssertEqual(5, len(result))
	})

	t.Run("DefaultProcessor_Minimal", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.EnableCache = false
		processor, _ := New(cfg)
		defer processor.Close()

		testData := `{"test": "value"}`

		// Should work without validation overhead
		result, err := processor.Get(testData, "test")
		helper.AssertNoError(err)
		helper.AssertEqual("value", result)

		// Verify cache is disabled
		stats := processor.GetStats()
		helper.AssertFalse(stats.CacheEnabled)
	})
}

// TestDeleteWithCleanupNullsOption tests deletion with null cleanup using Config
func TestDeleteWithCleanupNullsOption(t *testing.T) {
	jsonStr := `{
		"user": {
			"name": "Alice",
			"age": 30,
			"email": null
		},
		"posts": [
			{"title": "Post 1", "content": null},
			{"title": "Post 2", "content": "Content"}
		]
	}`

	tests := []struct {
		name     string
		path     string
		contains []string
		excludes []string
	}{
		{
			name:     "delete and clean nulls",
			path:     "user.email",
			contains: []string{"name", "age"},
			excludes: []string{"email", "null"},
		},
		{
			name:     "delete entire array",
			path:     "posts",
			contains: []string{"user", "name"},                // Should still have user data
			excludes: []string{"Post 1", "Post 2", "content"}, // All posts content should be gone
		},
	}

	cfg := DefaultConfig()
	cfg.CleanupNulls = true

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Delete(jsonStr, tt.path, cfg)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}

			for _, str := range tt.contains {
				if !strings.Contains(result, str) {
					t.Errorf("Expected result to contain '%s'", str)
				}
			}
			for _, str := range tt.excludes {
				if strings.Contains(result, str) {
					t.Errorf("Expected result to not contain '%s'", str)
				}
			}
		})
	}
}

// The former TestDelim_TypeMethods was removed in the FIX-001 consolidation:
// its rows live in TestStringers_Table (types_test.go).

// TestEncodeBatch tests batch encoding
func TestEncodeBatch(t *testing.T) {
	pairs := map[string]any{
		"user1": map[string]any{"name": "Alice"},
		"user2": map[string]any{"name": "Bob"},
	}

	result, err := EncodeBatch(pairs, DefaultConfig())
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	// Check that it's a JSON object
	if !strings.Contains(result, "{") || !strings.Contains(result, "}") {
		t.Error("Expected object wrapper")
	}
	if !strings.Contains(result, "user1") || !strings.Contains(result, "user2") {
		t.Error("Expected keys to be present")
	}
}

// TestEncodeFields tests selective field encoding
func TestEncodeFields(t *testing.T) {
	type User struct {
		Name     string `json:"name"`
		Age      int    `json:"age"`
		Email    string `json:"email"`
		Password string `json:"password"`
	}

	user := User{
		Name:     "Alice",
		Age:      30,
		Email:    "alice@example.com",
		Password: "secret123",
	}

	fields := []string{"name", "email"}

	result, err := EncodeFields(user, fields, DefaultConfig())
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	// Check that only specified fields are present
	if !strings.Contains(result, "name") || !strings.Contains(result, "email") {
		t.Error("Expected specified fields to be present")
	}
	if strings.Contains(result, "password") {
		t.Error("Expected password to be excluded")
	}
	if strings.Contains(result, "age") {
		t.Error("Expected age to be excluded")
	}
}

// TestEncodeStream tests stream encoding
func TestEncodeStream(t *testing.T) {
	values := []any{
		map[string]any{"name": "Alice"},
		map[string]any{"name": "Bob"},
		map[string]any{"name": "Charlie"},
	}

	tests := []struct {
		name        string
		pretty      bool
		expectError bool
		validate    func(t *testing.T, result string)
	}{
		{
			name:        "compact stream",
			pretty:      false,
			expectError: false,
			validate: func(t *testing.T, result string) {
				if !strings.Contains(result, "[") || !strings.Contains(result, "]") {
					t.Error("Expected array wrapper")
				}
			},
		},
		{
			name:        "pretty stream",
			pretty:      true,
			expectError: false,
			validate: func(t *testing.T, result string) {
				if !strings.Contains(result, "\n") {
					t.Error("Expected pretty output with newlines")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := DefaultConfig()
			opts.Pretty = tt.pretty
			result, err := EncodeStream(values, opts)
			if tt.expectError && err == nil {
				t.Errorf("Expected error, but got none")
			}
			if !tt.expectError && err != nil {
				t.Errorf("Unexpected error: %v", err)
			}
			if tt.validate != nil {
				tt.validate(t, result)
			}
		})
	}
}

func TestEncoderDecoder(t *testing.T) {
	t.Run("NewEncoder", func(t *testing.T) {
		var buf bytes.Buffer
		enc := NewEncoder(&buf)
		if enc == nil {
			t.Error("NewEncoder returned nil")
		}
	})

	t.Run("Encoder.Encode", func(t *testing.T) {
		var buf bytes.Buffer
		enc := NewEncoder(&buf)
		err := enc.Encode(map[string]any{"key": "value"})
		if err != nil {
			t.Errorf("Encode error: %v", err)
		}
		if !strings.Contains(buf.String(), "key") {
			t.Error("Encoded output should contain 'key'")
		}
	})

	t.Run("Encoder.SetEscapeHTML", func(t *testing.T) {
		var buf bytes.Buffer
		enc := NewEncoder(&buf)
		enc.SetEscapeHTML(true)
		err := enc.Encode(map[string]any{"html": "<script>"})
		if err != nil {
			t.Errorf("Encode error: %v", err)
		}
		if !strings.Contains(buf.String(), "\\u003c") {
			t.Error("HTML should be escaped")
		}
	})

	t.Run("Encoder.SetIndent", func(t *testing.T) {
		var buf bytes.Buffer
		enc := NewEncoder(&buf)
		enc.SetIndent("", "  ")
		err := enc.Encode(map[string]any{"key": "value"})
		if err != nil {
			t.Errorf("Encode error: %v", err)
		}
		if !strings.Contains(buf.String(), "  ") {
			t.Error("Output should be indented")
		}
	})

	t.Run("NewDecoder", func(t *testing.T) {
		r := strings.NewReader(`{"key": "value"}`)
		dec := NewDecoder(r)
		if dec == nil {
			t.Error("NewDecoder returned nil")
		}
	})

	// The former "Decoder.Decode" subtest (object into map) was removed in the
	// FIX-001 consolidation: identical input and assertions are covered by
	// TestDecodeEdgeCases/DecodeIntoInterface in coverage_test.go.

	t.Run("Decoder.DisallowUnknownFields", func(t *testing.T) {
		r := strings.NewReader(`{"unknown": "field"}`)
		dec := NewDecoder(r)
		dec.DisallowUnknownFields()
		var result struct {
			Known string `json:"known"`
		}
		if err := dec.Decode(&result); err == nil {
			t.Error("Decode with DisallowUnknownFields should reject unknown fields")
		}
	})

	t.Run("Decoder.Buffered", func(t *testing.T) {
		r := strings.NewReader(`{"key": "value"}`)
		dec := NewDecoder(r)
		var result map[string]any
		dec.Decode(&result)
		buffered := dec.Buffered()
		if buffered == nil {
			t.Error("Buffered should not return nil")
		}
	})

	t.Run("Decoder.InputOffset", func(t *testing.T) {
		r := strings.NewReader(`{"key": "value"}`)
		dec := NewDecoder(r)
		var result map[string]any
		if err := dec.Decode(&result); err != nil {
			t.Fatalf("Decode error: %v", err)
		}
		if got := dec.InputOffset(); got == 0 {
			t.Error("InputOffset should advance after decoding a full document")
		}
	})

	t.Run("Decoder.More", func(t *testing.T) {
		r := strings.NewReader(`{"a":1}{"b":2}`)
		dec := NewDecoder(r)

		var result map[string]any
		dec.Decode(&result)
		if !dec.More() {
			t.Error("More should return true for second JSON")
		}
		dec.Decode(&result)
		if dec.More() {
			t.Error("More should return false after all JSON consumed")
		}
	})

	t.Run("Decoder.Decode nil", func(t *testing.T) {
		r := strings.NewReader(`{"key": "value"}`)
		dec := NewDecoder(r)
		err := dec.Decode(nil)
		if err == nil {
			t.Error("Decode(nil) should return error")
		}
	})

	t.Run("Decoder.Decode non-pointer", func(t *testing.T) {
		r := strings.NewReader(`{"key": "value"}`)
		dec := NewDecoder(r)
		var result map[string]any
		err := dec.Decode(result) // Not a pointer
		if err == nil {
			t.Error("Decode(non-pointer) should return error")
		}
	})
}

// TestEncodingConfiguration tests encoding configuration
func TestEncodingConfiguration(t *testing.T) {
	helper := newTestHelper(t)

	t.Run("DefaultEncodeConfig", func(t *testing.T) {
		config := DefaultConfig()

		helper.AssertNotNil(config)
		helper.AssertFalse(config.Pretty)
		helper.AssertEqual("  ", config.Indent)
		helper.AssertEqual("", config.Prefix)
		helper.AssertTrue(config.EscapeHTML)
		helper.AssertFalse(config.SortKeys)
		helper.AssertTrue(config.ValidateUTF8)
		helper.AssertEqual(100, config.MaxDepth)
		helper.AssertFalse(config.DisallowUnknown)
		helper.AssertFalse(config.PreserveNumbers)
		helper.AssertEqual(-1, config.FloatPrecision)
		helper.AssertFalse(config.DisableEscaping)
		helper.AssertFalse(config.EscapeUnicode)
		helper.AssertFalse(config.EscapeSlash)
		helper.AssertTrue(config.EscapeNewlines)
		helper.AssertTrue(config.EscapeTabs)
		helper.AssertTrue(config.IncludeNulls)
	})

	t.Run("PrettyEncodeConfig", func(t *testing.T) {
		config := PrettyConfig()

		helper.AssertTrue(config.Pretty)
		helper.AssertEqual("  ", config.Indent)
	})
}

// TestExtractSyntaxComplex tests complex extraction syntax scenarios
func TestExtractSyntaxComplex(t *testing.T) {
	jsonStr := `{
		"users": [
			{"name": "Alice", "age": 30, "address": {"city": "NYC"}},
			{"name": "Bob", "age": 25, "address": {"city": "LA"}},
			{"name": "Charlie", "age": 35, "address": {"city": "SF"}}
		],
		"departments": [
			{"name": "Engineering", "head": "Alice"},
			{"name": "Sales", "head": "Bob"}
		]
	}`

	processor, _ := New()
	defer processor.Close()

	tests := []struct {
		name     string
		path     string
		validate func(t *testing.T, result any, err error)
	}{
		{
			name: "simple extraction",
			path: "users{name}",
			validate: func(t *testing.T, result any, err error) {
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}
				arr, ok := result.([]any)
				if !ok || len(arr) != 3 {
					t.Errorf("Expected array of 3 names, got: %v", result)
				}
			},
		},
		{
			name: "flat extraction",
			path: "users{flat:address.city}",
			validate: func(t *testing.T, result any, err error) {
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}
				// Flat extraction should flatten nested arrays
				if result == nil {
					t.Error("Expected result, got nil")
				}
			},
		},
		{
			name: "extraction with array access",
			path: "users{name}[0]",
			validate: func(t *testing.T, result any, err error) {
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}
				// Should return first name
				if result == nil {
					t.Error("Expected result, got nil")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := processor.Get(jsonStr, tt.path)
			tt.validate(t, result, err)
		})
	}
}

// TestMultiFieldExtraction tests multi-field extraction syntax {field1,field2}
func TestMultiFieldExtraction(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("extract multiple fields from single object", func(t *testing.T) {
		jsonStr := `{"user": {"id": 1001, "name": "Alice", "email": "alice@example.com", "password": "secret"}}`
		result, err := processor.Get(jsonStr, "user{id,name}")
		if err != nil {
			t.Fatalf("Get error: %v", err)
		}

		obj, ok := result.(map[string]any)
		if !ok {
			t.Fatalf("Expected map[string]any, got %T", result)
		}

		// Should have exactly 2 fields
		if len(obj) != 2 {
			t.Errorf("Expected 2 fields, got %d", len(obj))
		}

		// Verify id field
		if id, exists := obj["id"]; !exists {
			t.Error("Missing 'id' field")
		} else if id.(float64) != 1001 {
			t.Errorf("Expected id=1001, got %v", id)
		}

		// Verify name field
		if name, exists := obj["name"]; !exists {
			t.Error("Missing 'name' field")
		} else if name != "Alice" {
			t.Errorf("Expected name='Alice', got %v", name)
		}

		// Should NOT have email or password
		if _, exists := obj["email"]; exists {
			t.Error("Should not have 'email' field")
		}
		if _, exists := obj["password"]; exists {
			t.Error("Should not have 'password' field")
		}
	})

	t.Run("extract multiple fields with whitespace", func(t *testing.T) {
		jsonStr := `{"data": {"a": 1, "b": 2, "c": 3}}`
		result, err := processor.Get(jsonStr, "data{a, b, c}")
		if err != nil {
			t.Fatalf("Get error: %v", err)
		}

		obj, ok := result.(map[string]any)
		if !ok {
			t.Fatalf("Expected map[string]any, got %T", result)
		}

		if len(obj) != 3 {
			t.Errorf("Expected 3 fields, got %d", len(obj))
		}
	})

	t.Run("extract multiple fields from array of objects", func(t *testing.T) {
		jsonStr := `{"users": [
			{"id": 1, "name": "Alice", "email": "a@example.com"},
			{"id": 2, "name": "Bob", "email": "b@example.com"}
		]}`
		result, err := processor.Get(jsonStr, "users{id,name}")
		if err != nil {
			t.Fatalf("Get error: %v", err)
		}

		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("Expected []any, got %T", result)
		}

		if len(arr) != 2 {
			t.Fatalf("Expected 2 items, got %d", len(arr))
		}

		// Verify first item
		obj1, ok := arr[0].(map[string]any)
		if !ok {
			t.Fatalf("Expected map, got %T", arr[0])
		}
		if len(obj1) != 2 {
			t.Errorf("Expected 2 fields in first item, got %d", len(obj1))
		}

		// Verify second item
		obj2, ok := arr[1].(map[string]any)
		if !ok {
			t.Fatalf("Expected map, got %T", arr[1])
		}
		if len(obj2) != 2 {
			t.Errorf("Expected 2 fields in second item, got %d", len(obj2))
		}
	})

	t.Run("extract with non-existent field", func(t *testing.T) {
		jsonStr := `{"data": {"a": 1, "b": 2}}`
		result, err := processor.Get(jsonStr, "data{a,nonexistent}")
		if err != nil {
			t.Fatalf("Get error: %v", err)
		}

		obj, ok := result.(map[string]any)
		if !ok {
			t.Fatalf("Expected map[string]any, got %T", result)
		}

		// Should only have 'a' field
		if len(obj) != 1 {
			t.Errorf("Expected 1 field, got %d", len(obj))
		}
		if _, exists := obj["a"]; !exists {
			t.Error("Missing 'a' field")
		}
	})

	t.Run("single field extraction returns value (backward compatible)", func(t *testing.T) {
		jsonStr := `{"user": {"id": 1001, "name": "Alice"}}`
		result, err := processor.Get(jsonStr, "user{id}")
		if err != nil {
			t.Fatalf("Get error: %v", err)
		}

		// Single field should return the value, not a map
		id, ok := result.(float64)
		if !ok {
			t.Fatalf("Expected numeric value, got %T", result)
		}
		if id != 1001 {
			t.Errorf("Expected id=1001, got %v", id)
		}
	})

	t.Run("extract three fields", func(t *testing.T) {
		jsonStr := `{"user": {"id": 1, "name": "Test", "email": "test@example.com", "age": 30}}`
		result, err := processor.Get(jsonStr, "user{id,name,email}")
		if err != nil {
			t.Fatalf("Get error: %v", err)
		}

		obj, ok := result.(map[string]any)
		if !ok {
			t.Fatalf("Expected map[string]any, got %T", result)
		}

		if len(obj) != 3 {
			t.Errorf("Expected 3 fields, got %d: %v", len(obj), obj)
		}

		// Verify all fields present
		if _, exists := obj["id"]; !exists {
			t.Error("Missing 'id' field")
		}
		if _, exists := obj["name"]; !exists {
			t.Error("Missing 'name' field")
		}
		if _, exists := obj["email"]; !exists {
			t.Error("Missing 'email' field")
		}
		if _, exists := obj["age"]; exists {
			t.Error("Should not have 'age' field")
		}
	})
}

// TestPerformArraySlice pins internal.PerformArraySlice forward and reverse
// slicing on the same 5-element array (FIX-001 merge of TestForwardSlice and
// TestReverseSlice).
func TestPerformArraySlice(t *testing.T) {
	arr := []any{0.0, 1.0, 2.0, 3.0, 4.0}

	tests := []struct {
		name     string
		start    int
		end      int
		step     int
		expected []any
	}{
		// Forward
		{
			name:     "forward normal slice",
			start:    1,
			end:      4,
			step:     1,
			expected: []any{1.0, 2.0, 3.0},
		},
		{
			name:     "forward with step",
			start:    0,
			end:      5,
			step:     2,
			expected: []any{0.0, 2.0, 4.0},
		},
		{
			name:     "forward start negative (Python-style: -1 means last element)",
			start:    -1,
			end:      5,
			step:     1,
			expected: []any{4.0},
		},
		{
			name:     "forward start negative from beginning",
			start:    -5,
			end:      4,
			step:     1,
			expected: []any{0.0, 1.0, 2.0, 3.0},
		},
		{
			name:     "forward end beyond length",
			start:    2,
			end:      10,
			step:     1,
			expected: []any{2.0, 3.0, 4.0},
		},
		{
			name:     "forward empty result",
			start:    3,
			end:      1,
			step:     1,
			expected: []any{},
		},
		// Reverse
		{
			name:     "reverse slice",
			start:    4,
			end:      0,
			step:     -1,
			expected: []any{4.0, 3.0, 2.0, 1.0},
		},
		{
			name:     "reverse with step (end=-1 normalizes to last index, so empty)",
			start:    4,
			end:      -1,
			step:     -2,
			expected: []any{},
		},
		{
			name:     "reverse to before beginning (end=-6 normalizes to -1, before index 0)",
			start:    4,
			end:      -6,
			step:     -2,
			expected: []any{4.0, 2.0, 0.0},
		},
		{
			name:     "reverse start beyond length",
			start:    10,
			end:      0,
			step:     -1,
			expected: []any{4.0, 3.0, 2.0, 1.0},
		},
		{
			name:     "reverse empty result",
			start:    0,
			end:      4,
			step:     -1,
			expected: []any{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := internal.PerformArraySlice(arr, &tt.start, &tt.end, &tt.step)
			if !slicesEqual(result, tt.expected) {
				t.Errorf("PerformArraySlice(start=%d, end=%d, step=%d) = %v; want %v", tt.start, tt.end, tt.step, result, tt.expected)
			}
		})
	}
}

// TestGetOrSlice tests GetTyped[[]any] function
// TestGetTypedDefaults consolidates the former GetOr/GetOrGeneric/GetOrSlice/
// GetOrBool/GetOrFloat64/GetOrMap tests. GetTyped[T] returns the stored value
// when found (with best-effort numeric conversion) and the default when the
// path is missing or the value is type-incompatible.
func TestGetTypedDefaults(t *testing.T) {
	cases := []struct {
		name     string
		jsonStr  string
		path     string
		def      any
		expected any
	}{
		// string
		{"string existing", `{"user":{"name":"Alice","age":30}}`, "user.name", "Unknown", "Alice"},
		{"string missing returns default", `{"user":{"name":"Alice"}}`, "user.email", "no@email.com", "no@email.com"},
		// int
		{"int existing", `{"user":{"age":30}}`, "user.age", 0, 30},
		{"int missing returns default", `{"user":{}}`, "user.score", 100, 100},
		// float64
		{"float existing", `{"price":19.99}`, "price", 0.0, 19.99},
		{"int converted to float", `{"count":5}`, "count", 0.0, 5.0},
		{"float missing returns default", `{}`, "missing", 99.99, 99.99},
		// bool
		{"bool existing true", `{"enabled":true}`, "enabled", false, true},
		{"bool existing false over default", `{"disabled":false}`, "disabled", true, false},
		{"bool missing returns default", `{}`, "missing", true, true},
		// []any
		{"slice existing", `{"items":[1,2,3]}`, "items", []any{"default"}, []any{1.0, 2.0, 3.0}},
		{"slice missing returns default", `{}`, "missing", []any{"default"}, []any{"default"}},
		// map[string]any
		{"map existing", `{"config":{"theme":"dark"}}`, "config", map[string]any{"default": true}, map[string]any{"theme": "dark"}},
		{"map missing returns default", `{}`, "missing", map[string]any{"default": true}, map[string]any{"default": true}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			switch def := tc.def.(type) {
			case string:
				got := GetTyped[string](tc.jsonStr, tc.path, def)
				if want := tc.expected.(string); got != want {
					t.Errorf("GetTyped[string](%s) = %q, want %q", tc.path, got, want)
				}
			case int:
				got := GetTyped[int](tc.jsonStr, tc.path, def)
				if want := tc.expected.(int); got != want {
					t.Errorf("GetTyped[int](%s) = %d, want %d", tc.path, got, want)
				}
			case float64:
				got := GetTyped[float64](tc.jsonStr, tc.path, def)
				if want := tc.expected.(float64); got != want {
					t.Errorf("GetTyped[float64](%s) = %v, want %v", tc.path, got, want)
				}
			case bool:
				got := GetTyped[bool](tc.jsonStr, tc.path, def)
				if want := tc.expected.(bool); got != want {
					t.Errorf("GetTyped[bool](%s) = %v, want %v", tc.path, got, want)
				}
			case []any:
				got := GetTyped[[]any](tc.jsonStr, tc.path, def)
				want := tc.expected.([]any)
				if len(got) != len(want) {
					t.Fatalf("slice length = %d, want %d (got=%v)", len(got), len(want), got)
				}
				for i := range want {
					if got[i] != want[i] {
						t.Errorf("slice[%d] = %v, want %v", i, got[i], want[i])
					}
				}
			case map[string]any:
				got := GetTyped[map[string]any](tc.jsonStr, tc.path, def)
				want := tc.expected.(map[string]any)
				if len(got) != len(want) {
					t.Fatalf("map size = %d, want %d (got=%v)", len(got), len(want), got)
				}
				for k, v := range want {
					if got[k] != v {
						t.Errorf("map[%q] = %v, want %v", k, got[k], v)
					}
				}
			default:
				t.Fatalf("unsupported default type %T", tc.def)
			}
		})
	}
}

// TestGetMultiple tests retrieving multiple values at once
func TestGetMultiple(t *testing.T) {
	jsonStr := `{
		"user": {
			"name": "Alice",
			"age": 30,
			"email": "alice@example.com"
		},
		"settings": {
			"theme": "dark",
			"language": "en"
		}
	}`

	tests := []struct {
		name        string
		paths       []string
		expectedLen int
		expectError bool
	}{
		{
			name:        "multiple paths",
			paths:       []string{"user.name", "user.age", "settings.theme"},
			expectedLen: 3,
			expectError: false,
		},
		{
			name:        "single path",
			paths:       []string{"user.name"},
			expectedLen: 1,
			expectError: false,
		},
		{
			name:        "empty paths",
			paths:       []string{},
			expectedLen: 0,
			expectError: false,
		},
		{
			name:        "mixed valid and invalid",
			paths:       []string{"user.name", "invalid.path", "settings.theme"},
			expectedLen: 3, // GetMultiple returns entries for all paths, including nil for invalid ones
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := GetMultiple(jsonStr, tt.paths)
			if tt.expectError && err == nil {
				t.Errorf("Expected error, but got none")
			}
			if !tt.expectError && err != nil {
				t.Errorf("Unexpected error: %v", err)
			}
			if !tt.expectError && len(result) != tt.expectedLen {
				t.Errorf("Result length = %d; want %d", len(result), tt.expectedLen)
			}
		})
	}
}

// TestGetStats pins a known OperationCount delta across N known operations on
// the default (global) processor: each Get increments the counter exactly once.
func TestGetStats(t *testing.T) {
	// Reset so the delta below is measured from a fresh default processor.
	ShutdownGlobalProcessor()

	jsonStr := `{"test":"value"}`
	const ops = 5
	before := GetStats()
	for i := 0; i < ops; i++ {
		if _, err := Get(jsonStr, "test"); err != nil {
			t.Fatalf("Get %d failed: %v", i, err)
		}
	}
	after := GetStats()

	if after.IsClosed {
		t.Error("Global processor should not be closed")
	}
	if delta := after.OperationCount - before.OperationCount; delta != ops {
		t.Errorf("OperationCount delta = %d, want exactly %d", delta, ops)
	}
}

// TestGlobalProcessor_BasicFunctionality tests basic global processor operations
func TestGlobalProcessor_BasicFunctionality(t *testing.T) {
	// Reset global processor state
	ShutdownGlobalProcessor()

	t.Run("GetOrProcessorCreatesProcessor", func(t *testing.T) {
		p := getDefaultProcessor()
		if p == nil {
			t.Fatal("getDefaultProcessor returned nil")
		}
		if p.IsClosed() {
			t.Error("Default processor should not be closed")
		}
	})

	t.Run("GetOrProcessorReturnsSameInstance", func(t *testing.T) {
		p1 := getDefaultProcessor()
		p2 := getDefaultProcessor()

		if p1 != p2 {
			t.Error("getDefaultProcessor should return the same instance")
		}
	})

	// Cleanup
	ShutdownGlobalProcessor()
}

// TestGlobalProcessor_ConcurrentAccess tests concurrent access to global processor
func TestGlobalProcessor_ConcurrentAccess(t *testing.T) {
	// Reset state
	ShutdownGlobalProcessor()

	t.Run("ConcurrentGetOrProcessor", func(t *testing.T) {
		const goroutines = 100
		var wg sync.WaitGroup
		processors := make(chan *Processor, goroutines)

		for i := 0; i < goroutines; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				p := getDefaultProcessor()
				processors <- p
			}()
		}

		wg.Wait()
		close(processors)

		// All goroutines should get the same processor instance
		var firstProcessor *Processor
		count := 0
		for p := range processors {
			count++
			if firstProcessor == nil {
				firstProcessor = p
			} else if firstProcessor != p {
				t.Error("All goroutines should get the same processor instance")
				break
			}
		}

		if count != goroutines {
			t.Errorf("Received %d processors, want %d", count, goroutines)
		}
	})

	t.Run("ConcurrentSetAndGet", func(t *testing.T) {
		ShutdownGlobalProcessor()

		const goroutines = 50
		var wg sync.WaitGroup
		var getErr error
		var mu sync.Mutex

		for i := 0; i < goroutines; i++ {
			wg.Add(2)

			// Goroutine that sets processor
			go func(id int) {
				defer wg.Done()
				config := DefaultConfig()
				config.MaxCacheSize = 100 + id
				p, err := New(config)
				if err != nil {
					return
				}
				SetGlobalProcessor(p)
			}(i)

			// Goroutine that gets processor — must always observe a non-nil
			// instance. ErrProcessorClosed is the documented transient outcome
			// when SetGlobalProcessor swaps the instance mid-call; any other
			// error is a real failure.
			go func() {
				defer wg.Done()
				p := getDefaultProcessor()
				if p == nil {
					mu.Lock()
					getErr = errors.New("getDefaultProcessor returned nil during churn")
					mu.Unlock()
					return
				}
				if _, err := p.Get(`{"k":"v"}`, "k"); err != nil && !errors.Is(err, ErrProcessorClosed) {
					mu.Lock()
					if getErr == nil {
						getErr = err
					}
					mu.Unlock()
				}
			}()
		}

		wg.Wait()
		if getErr != nil {
			t.Errorf("concurrent getDefaultProcessor observed failure: %v", getErr)
		}
	})

	// Cleanup
	ShutdownGlobalProcessor()
}

// TestGlobalProcessor_Lifecycle tests the complete lifecycle of global processor
func TestGlobalProcessor_Lifecycle(t *testing.T) {
	t.Run("CompleteLifecycle", func(t *testing.T) {
		// Start fresh
		ShutdownGlobalProcessor()

		// 1. Get default processor (creates new)
		p1 := getDefaultProcessor()
		if p1 == nil {
			t.Fatal("Expected non-nil processor")
		}

		// 2. Use the processor
		jsonStr := `{"key":"value"}`
		result, err := Get(jsonStr, "key")
		if err != nil {
			t.Errorf("Get failed: %v", err)
		}
		if result != "value" {
			t.Errorf("result = %v, want value", result)
		}

		// 3. Set a custom processor
		customConfig := DefaultConfig()
		customConfig.MaxCacheSize = 256
		p2, _ := New(customConfig)
		SetGlobalProcessor(p2)

		// 4. Verify custom processor is used
		if getDefaultProcessor() != p2 {
			t.Error("Custom processor should be active")
		}

		// 5. Shutdown
		ShutdownGlobalProcessor()

		// 6. Verify new processor is created after shutdown
		p3 := getDefaultProcessor()
		if p3 == p2 {
			t.Error("New processor should be created after shutdown")
		}

		// Final cleanup
		ShutdownGlobalProcessor()
	})
}

// TestGlobalProcessor_ReplaceClosesOld tests that replacing global processor closes the old one
func TestGlobalProcessor_ReplaceClosesOld(t *testing.T) {
	// Reset state
	ShutdownGlobalProcessor()

	// Create first processor
	p1, _ := New(DefaultConfig())
	SetGlobalProcessor(p1)

	// Create second processor
	p2, _ := New(DefaultConfig())
	SetGlobalProcessor(p2)

	// Give it time to close
	time.Sleep(10 * time.Millisecond)

	// Old processor should be closed
	if !p1.IsClosed() {
		t.Error("Old processor should be closed when replaced")
	}

	// New processor should be the global processor
	if getDefaultProcessor() != p2 {
		t.Error("New processor should be the global processor")
	}

	// Cleanup
	ShutdownGlobalProcessor()
}

// TestGlobalProcessor_ThreadSafety tests thread safety of global processor operations
func TestGlobalProcessor_ThreadSafety(t *testing.T) {
	// Reset state
	ShutdownGlobalProcessor()

	const iterations = 100
	const goroutines = 20

	var wg sync.WaitGroup
	errors := make(chan error, goroutines*iterations)

	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(goroutineID int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				// Mix of operations
				switch i % 5 {
				case 0:
					_ = getDefaultProcessor()
				case 1:
					_, err := Get(`{"test":"value"}`, "test")
					if err != nil {
						errors <- err
					}
				case 2:
					_, err := Set(`{"test":"old"}`, "test", "new")
					if err != nil {
						errors <- err
					}
				case 3:
					// Occasionally set a new processor
					if i%20 == 0 {
						config := DefaultConfig()
						config.MaxCacheSize = 100 + goroutineID
						p, _ := New(config)
						SetGlobalProcessor(p)
					}
				case 4:
					// Occasionally check stats
					_ = GetStats()
				}
			}
		}(g)
	}

	wg.Wait()
	close(errors)

	for err := range errors {
		t.Errorf("Concurrent operation error: %v", err)
	}

	// Cleanup
	ShutdownGlobalProcessor()
}

// TestGlobalProcessor_WithPackageFunctions tests that package functions work with global processor
func TestGlobalProcessor_WithPackageFunctions(t *testing.T) {
	// Reset state
	ShutdownGlobalProcessor()

	t.Run("PackageGetUsesGlobalProcessor", func(t *testing.T) {
		testData := `{"name":"test","value":123}`

		result, err := Get(testData, "name")
		if err != nil {
			t.Errorf("Get failed: %v", err)
		}
		if result != "test" {
			t.Errorf("result = %v, want test", result)
		}
	})

	t.Run("PackageSetUsesGlobalProcessor", func(t *testing.T) {
		testData := `{"name":"old"}`

		result, err := Set(testData, "name", "new")
		if err != nil {
			t.Errorf("Set failed: %v", err)
		}
		if result != `{"name":"new"}` {
			t.Errorf("result = %s, want {\"name\":\"new\"}", result)
		}
	})

	t.Run("PackageDeleteUsesGlobalProcessor", func(t *testing.T) {
		testData := `{"name":"test","value":123}`

		result, err := Delete(testData, "name")
		if err != nil {
			t.Errorf("Delete failed: %v", err)
		}
		if result != `{"value":123}` {
			t.Errorf("result = %s, want {\"value\":123}", result)
		}
	})

	// Cleanup
	ShutdownGlobalProcessor()
}

// TestHTMLEscape tests HTMLEscape function
func TestHTMLEscape(t *testing.T) {
	htmlContent := `{"html":"<script>alert('xss')</script>","amp":"a & b"}`

	var buf bytes.Buffer
	HTMLEscape(&buf, []byte(htmlContent))

	result := buf.String()
	// Check that HTML characters are escaped
	if strings.Contains(result, "<script>") {
		t.Errorf("HTMLEscape should escape HTML, got: %s", result)
	}

	// BufferCompatibility (folded in from TestBufferCompatibility, whose
	// conditional expected-path asserted nothing): the escaper emits the
	// </>/& markers for every <, >, & in the input.
	t.Run("BufferCompatibility", func(t *testing.T) {
		var escapeBuf bytes.Buffer
		HTMLEscape(&escapeBuf, []byte(`{"html": "<div>Content & more</div>"}`))
		escaped := escapeBuf.String()
		if !strings.Contains(escaped, "\\u003c") {
			t.Errorf("HTMLEscape should escape < to \\u003c, got: %s", escaped)
		}
		if !strings.Contains(escaped, "\\u003e") {
			t.Errorf("HTMLEscape should escape > to \\u003e, got: %s", escaped)
		}
		if !strings.Contains(escaped, "\\u0026") {
			t.Errorf("HTMLEscape should escape & to \\u0026, got: %s", escaped)
		}
	})
}

// TestHandleArrayAccess tests array access handling
func TestHandleArrayAccess(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	jsonStr := `{
		"items": [10, 20, 30, 40, 50],
		"nested": {
			"arr": [1, 2, 3]
		}
	}`

	var data any
	if err := processor.Parse(jsonStr, &data); err != nil {
		t.Fatalf("Failed to parse test data: %v", err)
	}

	tests := []struct {
		name        string
		data        any
		segment     internal.PathSegment
		expectedVal any
		shouldExist bool
	}{
		{
			name: "valid positive index",
			data: getProp(data, "items"),
			segment: internal.PathSegment{
				Type:  internal.ArrayIndexSegment,
				Index: 2,
			},
			expectedVal: 30.0,
			shouldExist: true,
		},
		{
			name: "negative index",
			data: getProp(data, "items"),
			segment: internal.PathSegment{
				Type:  internal.ArrayIndexSegment,
				Index: -1,
			},
			expectedVal: 50.0,
			shouldExist: true,
		},
		{
			name: "out of bounds positive",
			data: getProp(data, "items"),
			segment: internal.PathSegment{
				Type:  internal.ArrayIndexSegment,
				Index: 10,
			},
			expectedVal: nil,
			shouldExist: false,
		},
		{
			name: "out of bounds negative",
			data: getProp(data, "items"),
			segment: internal.PathSegment{
				Type:  internal.ArrayIndexSegment,
				Index: -10,
			},
			expectedVal: nil,
			shouldExist: false,
		},
		{
			name: "with property key",
			data: getProp(getProp(data, "nested"), "arr"),
			segment: internal.PathSegment{
				Type:  internal.ArrayIndexSegment,
				Index: 1,
				Key:   "",
			},
			expectedVal: 2.0,
			shouldExist: true,
		},
		{
			name: "invalid data type",
			data: "not an array",
			segment: internal.PathSegment{
				Type:  internal.ArrayIndexSegment,
				Index: 0,
			},
			expectedVal: nil,
			shouldExist: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := processor.handleArrayAccess(tt.data, tt.segment)
			if result.exists != tt.shouldExist {
				t.Errorf("handleArrayAccess() existence = %v; want %v", result.exists, tt.shouldExist)
			}
			if tt.shouldExist && result.value != tt.expectedVal {
				t.Errorf("handleArrayAccess() value = %v; want %v", result.value, tt.expectedVal)
			}
		})
	}
}

// TestHandleExtraction tests field extraction from objects/arrays
func TestHandleExtraction(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	tests := []struct {
		name        string
		data        any
		segment     internal.PathSegment
		expectedLen int
		expectError bool
	}{
		{
			name: "extract from array",
			data: []any{
				map[string]any{"name": "Alice", "age": 30},
				map[string]any{"name": "Bob", "age": 25},
				map[string]any{"name": "Charlie", "age": 35},
			},
			segment: internal.PathSegment{
				Type: internal.ExtractSegment,
				Key:  "name",
			},
			expectedLen: 3,
			expectError: false,
		},
		{
			name: "extract from single object",
			data: map[string]any{
				"name": "Alice",
				"age":  30,
			},
			segment: internal.PathSegment{
				Type: internal.ExtractSegment,
				Key:  "name",
			},
			expectedLen: 0, // Single value, not an array
			expectError: false,
		},
		{
			name: "extract missing field",
			data: []any{
				map[string]any{"age": 30},
				map[string]any{"age": 25},
			},
			segment: internal.PathSegment{
				Type: internal.ExtractSegment,
				Key:  "name",
			},
			expectedLen: 0,
			expectError: false,
		},
		{
			name: "flat extraction",
			data: []any{
				map[string]any{"items": []any{1, 2}},
				map[string]any{"items": []any{3, 4}},
			},
			segment: internal.PathSegment{
				Type:  internal.ExtractSegment,
				Key:   "items",
				Flags: internal.FlagIsFlat,
			},
			expectedLen: 4, // Flattened: [1, 2, 3, 4]
			expectError: false,
		},
		{
			name:        "invalid data type",
			data:        "not extractable",
			segment:     internal.PathSegment{Type: internal.ExtractSegment, Key: "name"},
			expectedLen: 0,
			expectError: false,
		},
		{
			name: "empty key",
			data: []any{
				map[string]any{"name": "Alice"},
			},
			segment: internal.PathSegment{
				Type: internal.ExtractSegment,
				Key:  "",
			},
			expectedLen: 0,
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := processor.handleExtraction(tt.data, tt.segment)
			if tt.expectError && err == nil {
				t.Errorf("Expected error, but got none")
			}
			if !tt.expectError && err != nil {
				t.Errorf("Unexpected error: %v", err)
			}
			if tt.expectedLen > 0 {
				arr, ok := result.([]any)
				if !ok {
					t.Errorf("Expected []any result, got %T", result)
				} else if len(arr) != tt.expectedLen {
					t.Errorf("Result length = %d; want %d", len(arr), tt.expectedLen)
				}
			}
		})
	}
}

// TestHandlePropertyAccess tests property access handling
func TestHandleStructAccess(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	type TestStruct struct {
		Name string `json:"name"`
		Age  int    `json:"age"`
	}

	t.Run("access struct field", func(t *testing.T) {
		data := TestStruct{Name: "test", Age: 30}
		jsonBytes, err := processor.Marshal(data)
		if err != nil {
			t.Fatalf("Marshal error: %v", err)
		}

		result, err := processor.Get(string(jsonBytes), "name")
		if err != nil {
			t.Fatalf("Get error: %v", err)
		}
		if result != "test" {
			t.Errorf("Get struct field = %v, want test", result)
		}
	})

	t.Run("access nested struct", func(t *testing.T) {
		type Nested struct {
			Value string `json:"value"`
		}
		type Outer struct {
			Nested Nested `json:"nested"`
		}

		data := Outer{Nested: Nested{Value: "nested_value"}}
		jsonBytes, err := processor.Marshal(data)
		if err != nil {
			t.Fatalf("Marshal error: %v", err)
		}

		result, err := processor.Get(string(jsonBytes), "nested.value")
		if err != nil {
			t.Fatalf("Get error: %v", err)
		}
		if result != "nested_value" {
			t.Errorf("Get nested field = %v, want nested_value", result)
		}
	})
}

// TestIndent tests Indent function
func TestIndent(t *testing.T) {
	compactJSON := `{"name":"Alice","age":30}`

	var buf bytes.Buffer
	err := Indent(&buf, []byte(compactJSON), "", "  ")
	if err != nil {
		t.Fatalf("Indent error: %v", err)
	}

	result := buf.String()
	if !strings.Contains(result, "\n") {
		t.Errorf("Indent should add newlines, got: %s", result)
	}
	if !strings.Contains(result, "  ") {
		t.Errorf("Indent should add indentation, got: %s", result)
	}
}

// TestIsEmptyOrZero is covered by TestIsEmptyOrZeroExtended in test_helpers_new_test.go

func TestNullAndMissingFields(t *testing.T) {
	helper := newTestHelper(t)

	testData := `{
		"null_field": null,
		"string_field": "value",
		"nested": {
			"null_nested": null,
			"valid_nested": "data"
		},
		"array_with_nulls": [1, null, 3, null, 5]
	}`

	t.Run("NestedNullAccess", func(t *testing.T) {
		result, err := Get(testData, "nested.null_nested")
		helper.AssertNoError(err)
		helper.AssertNil(result)
	})

	t.Run("ArrayNullAccess", func(t *testing.T) {
		result, err := Get(testData, "array_with_nulls[1]")
		helper.AssertNoError(err)
		helper.AssertNil(result)
	})

	t.Run("NullWithDefault", func(t *testing.T) {
		result := GetTyped[string](testData, "null_field", "default")
		helper.AssertEqual("default", result)

		result = GetTyped[string](testData, "missing_field", "default")
		helper.AssertEqual("default", result)

		result = GetTyped[string](testData, "string_field", "default")
		helper.AssertEqual("value", result)
	})

	t.Run("IsNullMethod", func(t *testing.T) {
		Foreach(testData, func(key any, item *IterableValue) {
			if key == "null_field" {
				helper.AssertTrue(item.IsNull(""))
			}
		})
	})
}

// The former TestParseArrayIndex was removed in the FIX-001 consolidation:
// its 3-row table is a strict subset of TestParseArrayIndex_Internal
// (internal/more_test.go), which tests the same internal.ParseArrayIndex.

// TestIsValidJSON pins the unexported fast validity check behind
// Valid/ValidBytes (helpers.go).
func TestIsValidJSON(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"object", `{"key":"value"}`, true},
		{"array", `[1,2,3]`, true},
		{"string scalar", `"str"`, true},
		{"number scalar", `1.5e10`, true},
		{"empty input", ``, false},
		{"invalid", `{invalid}`, false},
	}
	for _, c := range cases {
		if got := isValidJSON(c.in); got != c.want {
			t.Errorf("isValidJSON(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

// TestPathParsing pins parsePath acceptance across simple and boundary path
// forms (FIX-001 merge of TestPathParsingBasic and
// TestPathParsingBoundaryConditions; the never-asserted description column is
// dropped). Production code uses the richer internal path parser.
func TestPathParsing(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	tests := []struct {
		name        string
		path        string
		expectError bool
	}{
		{"simple property", "user.name", false},
		{"array index", "users[0]", false},
		{"nested array", "data.users[0].name", false},
		{"array slice", "items[0:5]", false},
		{"extraction", "users{name}", false},
		{"empty path", "", false},
		{"root path", ".", false},
		{"JSON pointer", "/users/0/name", false},
		{"very deep nesting", "a.b.c.d.e.f.g.h.i.j.k.l.m.n.o.p", false},
		{"negative array index", "items[-1]", false},
		{"slice with step", "items[0:10:2]", false},
		{"flat extraction", "users{flat:items}", false},
		{"consecutive extractions", "data{users}{name}", false},
		{"complex nested slice", "data.items[0:5].subarray[1:3]", false},
		{"mixed operations", "users[0:5]{name}.first", false},
		{"special characters in property", "user_profile.name", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			segments, err := processor.parsePath(tt.path)
			if tt.expectError && err == nil {
				t.Errorf("Expected error for path '%s', but got none", tt.path)
			}
			if !tt.expectError && err != nil {
				t.Errorf("Unexpected error for path '%s': %v", tt.path, err)
			}
			if !tt.expectError && len(segments) == 0 && tt.path != "" && tt.path != "." {
				t.Errorf("Expected segments for path '%s', got none", tt.path)
			}
		})
	}
}

// TestPathReconstruction tests reconstructing paths from segments
func TestPathReconstruction(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	// This tests the reconstructPath helper
	tests := []struct {
		name     string
		path     string
		contains string
	}{
		{
			name:     "simple path",
			path:     "user.name",
			contains: "user",
		},
		{
			name:     "with array",
			path:     "users[0].name",
			contains: "[0]",
		},
		{
			name:     "with extraction",
			path:     "users{name}",
			contains: "{name}",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			segments := processor.getPathSegments()
			defer processor.putPathSegments(segments)

			var splitErr error
			*segments, splitErr = processor.splitPath(tt.path, *segments)
			if splitErr != nil {
				t.Fatalf("splitPath: %v", splitErr)
			}
			// Inline reconstruction (ReconstructPath was removed as dead code, AD-002):
			var sb strings.Builder
			for i, seg := range *segments {
				if i > 0 {
					sb.WriteByte('.')
				}
				sb.WriteString(seg.String())
			}
			reconstructed := sb.String()

			if !strings.Contains(reconstructed, tt.contains) {
				t.Errorf("Reconstructed path '%s' does not contain '%s'", reconstructed, tt.contains)
			}
		})
	}
}

// TestPathSegmentTypes tests different path segment type identification
// TestPathSegmentation tests splitting paths into segments
func TestPathWithSpecialCharacters(t *testing.T) {
	jsonStr := `{
		"user_name": "value1",
		"user-name": "value2",
		"userName": "value3",
		"user name": "value4",
		"user@name": "value5"
	}`

	processor, _ := New()
	defer processor.Close()

	tests := []struct {
		name     string
		path     string
		expected string
	}{
		{
			name:     "underscore",
			path:     "user_name",
			expected: "value1",
		},
		{
			name:     "hyphen",
			path:     "user-name",
			expected: "value2",
		},
		{
			name:     "camelCase",
			path:     "userName",
			expected: "value3",
		},
		{
			name:     "JSON pointer with space",
			path:     "/user name",
			expected: "value4",
		},
		{
			name:     "JSON pointer with @",
			path:     "/user@name",
			expected: "value5",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := processor.Get(jsonStr, tt.path)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if result != tt.expected {
				t.Errorf("Get(%s) = %v; want %s", tt.path, result, tt.expected)
			}
		})
	}
}

// TestProcessBatch tests batch processing
func TestProcessBatch(t *testing.T) {
	doc := `{"user":{"name":"Alice","age":30}}`
	operations := []BatchOperation{
		{Type: "get", JSONStr: doc, Path: "user.name"},
		{Type: "get", JSONStr: doc, Path: "user.age"},
		{Type: "set", JSONStr: doc, Path: "user.email", Value: "alice@example.com"},
	}

	results, err := ProcessBatch(operations)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if len(results) != len(operations) {
		t.Errorf("Expected %d results, got %d", len(operations), len(results))
	}

	// The set op must succeed and carry the mutated document.
	if results[2].Error != nil {
		t.Fatalf("set operation returned error: %v", results[2].Error)
	}
	setResult, ok := results[2].Result.(string)
	if !ok {
		t.Fatalf("set result is %T (%v), want JSON string", results[2].Result, results[2].Result)
	}
	if !strings.Contains(setResult, `"email":"alice@example.com"`) {
		t.Errorf("set result = %s, want user.email set to alice@example.com", setResult)
	}
}

// The former TestProcessor_BatchOperations was removed in the FIX-001
// consolidation: SetMultiple is superseded by TestSetMultiple, GetMultiple by
// TestGetMultiple, and SetMultipleWithCreatePaths by operation_test.go's
// TestSetMultipleAndCreate.

func TestProcessor_CompiledPath(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("CompilePath", func(t *testing.T) {
		cp, err := processor.CompilePath("user.name")
		if err != nil {
			t.Errorf("CompilePath error: %v", err)
		}
		if cp == nil {
			t.Fatal("CompilePath returned nil")
		}
	})

	t.Run("GetCompiled", func(t *testing.T) {
		cp, _ := processor.CompilePath("user.name")
		jsonStr := `{"user": {"name": "John"}}`
		result, err := processor.GetCompiled(jsonStr, cp)
		if err != nil {
			t.Errorf("GetCompiled error: %v", err)
		}
		if result != "John" {
			t.Errorf("GetCompiled = %v, want 'John'", result)
		}
	})
}

func TestProcessor_EncodeWithOptions(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	// The EncodeBatch/EncodeFields/EncodeStream/EncodeStreamWithOptions
	// subtests were removed in the FIX-001 consolidation: standalone
	// TestEncodeBatch, TestEncodeFields, and TestEncodeStream survive.

	t.Run("EncodeWithOptions", func(t *testing.T) {
		data := map[string]any{"key": "value"}
		encOpts := DefaultConfig()
		encOpts.Pretty = true
		result, err := processor.EncodeWithConfig(data, encOpts)
		if err != nil {
			t.Fatalf("EncodeWithConfig error: %v", err)
		}
		if !strings.Contains(result, "value") {
			t.Errorf("result should contain the value, got %q", result)
		}
		if !strings.Contains(result, "\n") {
			t.Errorf("Pretty encoding should produce newlines, got %q", result)
		}
	})
}

func TestProcessor_ErrorHandling(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("Get invalid path", func(t *testing.T) {
		jsonStr := `{"key": "value"}`
		_, err := processor.Get(jsonStr, "nonexistent.path")
		if err == nil {
			t.Error("Get should return error for invalid path")
		}
	})

	t.Run("Set on non-object", func(t *testing.T) {
		jsonStr := `{"key": "string_value"}`
		_, err := processor.Set(jsonStr, "key.nested", "value")
		if err == nil {
			t.Error("Set should return error when parent is not an object")
		}
	})

	t.Run("Parse invalid JSON", func(t *testing.T) {
		invalidJSON := `{invalid json}`
		_, err := processor.Get(invalidJSON, "key")
		if err == nil {
			t.Error("Get should return error for invalid JSON")
		}
	})

}

// TestProcessor_ForeachMethods tests Processor's Foreach methods
func TestProcessor_ForeachMethods(t *testing.T) {
	jsonStr := `{
		"users": [
			{"name": "Alice", "age": 25},
			{"name": "Bob", "age": 30},
			{"name": "Charlie", "age": 35}
		]
	}`

	t.Run("Foreach", func(t *testing.T) {
		processor, _ := New(DefaultConfig())
		defer processor.Close()

		count := 0
		processor.Foreach(jsonStr, func(key any, item *IterableValue) {
			count++
		})

		// Foreach on root should iterate over "users" key
		if count == 0 {
			t.Error("Foreach should have iterated over at least one item")
		}
	})

	t.Run("ForeachWithPath", func(t *testing.T) {
		processor, _ := New(DefaultConfig())
		defer processor.Close()

		count := 0
		names := []string{}

		err := processor.ForeachWithPath(jsonStr, "users", func(key any, item *IterableValue) {
			count++
			name := item.GetString("name")
			names = append(names, name)
		})

		if err != nil {
			t.Errorf("ForeachWithPath error: %v", err)
		}

		if count != 3 {
			t.Errorf("ForeachWithPath count = %d, want 3", count)
		}

		expectedNames := []string{"Alice", "Bob", "Charlie"}
		if len(names) != 3 {
			t.Errorf("Names count = %d, want 3", len(names))
		} else {
			for i, name := range names {
				if name != expectedNames[i] {
					t.Errorf("names[%d] = %q, want %q", i, name, expectedNames[i])
				}
			}
		}
	})

	t.Run("ForeachWithPathDeepNesting", func(t *testing.T) {
		// Create a processor with custom nesting depth limit
		config := DefaultConfig()
		config.MaxNestingDepthSecurity = 50

		processor, _ := New(config)
		defer processor.Close()

		// Deeply nested JSON structure with array at the end
		deepJSON := `{
			"level1": {
				"level2": {
					"level3": {
						"level4": {
							"items": [
								{"value": "deep1"},
								{"value": "deep2"}
							]
						}
					}
				}
			}
		}`

		found := false
		err := processor.ForeachWithPath(deepJSON, "level1.level2.level3.level4.items", func(key any, item *IterableValue) {
			value := item.GetString("value")
			if value == "deep1" || value == "deep2" {
				found = true
			}
		})

		if err != nil {
			t.Errorf("ForeachWithPath on deep structure error: %v", err)
		}

		if !found {
			t.Error("Expected to find deep values")
		}
	})

	t.Run("ForeachWithPathAndControl", func(t *testing.T) {
		processor, _ := New(DefaultConfig())
		defer processor.Close()

		count := 0
		err := processor.ForeachWithPathAndControl(jsonStr, "users", func(key any, value any) IteratorControl {
			count++
			// Continue iteration
			return IteratorContinue
		})

		if err != nil {
			t.Errorf("ForeachWithPathAndControl error: %v", err)
		}

		if count != 3 {
			t.Errorf("ForeachWithPathAndControl count = %d, want 3", count)
		}
	})

	t.Run("ForeachWithPathBreakEarly", func(t *testing.T) {
		processor, _ := New(DefaultConfig())
		defer processor.Close()

		count := 0
		err := processor.ForeachWithPathAndControl(jsonStr, "users", func(key any, value any) IteratorControl {
			count++
			// Break after first item
			if count == 1 {
				return IteratorBreak
			}
			return IteratorContinue
		})

		if err != nil {
			t.Errorf("ForeachWithPathAndControl error: %v", err)
		}

		if count != 1 {
			t.Errorf("ForeachWithPathAndControl with break count = %d, want 1", count)
		}
	})

	t.Run("ForeachWithPathAndIterator", func(t *testing.T) {
		processor, _ := New(DefaultConfig())
		defer processor.Close()

		paths := []string{}
		err := processor.ForeachWithPathAndIterator(jsonStr, "users", func(key any, item *IterableValue, currentPath string) IteratorControl {
			paths = append(paths, currentPath)
			return IteratorContinue
		})

		if err != nil {
			t.Errorf("ForeachWithPathAndIterator error: %v", err)
		}

		if len(paths) != 3 {
			t.Errorf("ForeachWithPathAndIterator paths count = %d, want 3", len(paths))
		}
	})
}

// TestProcessor_ForeachNested tests the ForeachNested method
func TestProcessor_ForeachNested(t *testing.T) {
	jsonStr := `{
		"user": {
			"name": "Alice",
			"age": 25,
			"address": {
				"city": "NYC"
			}
		}
	}`

	processor, _ := New(DefaultConfig())
	defer processor.Close()

	count := 0
	processor.ForeachNested(jsonStr, func(key any, item *IterableValue) {
		count++
	})

	// ForeachNested recursively iterates, so count should be > 5
	if count < 5 {
		t.Errorf("ForeachNested count = %d, want at least 5 (it's recursive)", count)
	}
}

// TestProcessor_ForeachReturn tests the ForeachReturn method
func TestProcessor_ForeachReturn(t *testing.T) {
	jsonStr := `{"items": [1, 2, 3]}`

	processor, _ := New(DefaultConfig())
	defer processor.Close()

	count := 0
	result, err := processor.ForeachReturn(jsonStr, func(key any, item *IterableValue) {
		count++
	})

	if err != nil {
		t.Errorf("ForeachReturn error: %v", err)
	}

	if count != 1 {
		t.Errorf("ForeachReturn count = %d, want 1 (just 'items' key)", count)
	}

	if result == "" {
		t.Error("ForeachReturn should return a non-empty JSON string")
	}

	// Result should be valid JSON representing the same data
	var parsedResult, parsedOriginal any
	if err := json.Unmarshal([]byte(result), &parsedResult); err != nil {
		t.Errorf("ForeachReturn result is not valid JSON: %v", err)
	}
	if err := json.Unmarshal([]byte(jsonStr), &parsedOriginal); err != nil {
		t.Fatalf("Test input is not valid JSON: %v", err)
	}
}

// TestProcessor_ForeachVsPackageLevel tests that Processor methods work independently
func TestProcessor_ForeachVsPackageLevel(t *testing.T) {
	jsonStr := `{"items": [1, 2, 3]}`

	t.Run("ProcessorMethod", func(t *testing.T) {
		processor, _ := New(DefaultConfig())
		defer processor.Close()

		count := 0
		err := processor.ForeachWithPath(jsonStr, "items", func(key any, item *IterableValue) {
			count++
		})

		if err != nil {
			t.Errorf("Processor.ForeachWithPath error: %v", err)
		}

		if count != 3 {
			t.Errorf("Processor.ForeachWithPath count = %d, want 3", count)
		}
	})

	t.Run("PackageLevelFunction", func(t *testing.T) {
		count := 0
		err := ForeachWithPath(jsonStr, "items", func(key any, item *IterableValue) {
			count++
		})

		if err != nil {
			t.Errorf("ForeachWithPath error: %v", err)
		}

		if count != 3 {
			t.Errorf("ForeachWithPath count = %d, want 3", count)
		}
	})
}

func TestProcessor_ParseAndValidate(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("Parse", func(t *testing.T) {
		jsonStr := `{"key": "value"}`
		var result map[string]any
		err := processor.Parse(jsonStr, &result)
		if err != nil {
			t.Errorf("Parse error: %v", err)
		}
		if result["key"] != "value" {
			t.Errorf("result[key] = %v, want 'value'", result["key"])
		}
	})

	t.Run("Valid", func(t *testing.T) {
		jsonStr := `{"key": "value"}`
		valid, err := processor.Valid(jsonStr)
		if err != nil {
			t.Errorf("Valid error: %v", err)
		}
		if !valid {
			t.Error("Valid should return true for valid JSON")
		}
	})

	t.Run("ValidBytes", func(t *testing.T) {
		data := []byte(`{"key": "value"}`)
		if !processor.ValidBytes(data) {
			t.Error("ValidBytes should return true for valid JSON")
		}
	})
}

func TestProcessor_PreParse(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("PreParse", func(t *testing.T) {
		jsonStr := `{"key": "value"}`
		parsed, err := processor.PreParse(jsonStr)
		if err != nil {
			t.Errorf("PreParse error: %v", err)
		}
		if parsed == nil {
			t.Fatal("PreParse returned nil")
		}
	})

	t.Run("SetFromParsed", func(t *testing.T) {
		jsonStr := `{"key": "value"}`
		parsed, _ := processor.PreParse(jsonStr)
		newParsed, err := processor.SetFromParsed(parsed, "key", "new_value")
		if err != nil {
			t.Errorf("SetFromParsed error: %v", err)
		}
		if newParsed == nil {
			t.Fatal("SetFromParsed returned nil")
		}
	})

	// Double release after normal use must not panic (from the former
	// TestPreParseAndRelease, coverage_test.go).
	t.Run("DoubleRelease", func(t *testing.T) {
		jsonStr := `{"key": "value"}`
		parsed, err := processor.PreParse(jsonStr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := processor.GetFromParsed(parsed, "key"); err != nil {
			t.Fatal(err)
		}
		parsed.Release()
		parsed.Release() // double release should not panic
	})
}

// The former TestProcessor_SafeGet was removed in the FIX-001 consolidation:
// TestSafeGetAPI is a 10-row superset, and the closed-processor case is pinned
// in TestProcessor_ClosedGuard_Table.

func TestProcessor_State(t *testing.T) {
	t.Run("GetConfig", func(t *testing.T) {
		processor, _ := New()
		defer processor.Close()

		cfg := processor.GetConfig()
		// Check that config has valid values
		if cfg.MaxJSONSize == 0 {
			t.Fatal("GetConfig returned zero config")
		}
	})

	t.Run("IsClosed not closed", func(t *testing.T) {
		processor, _ := New()
		if processor.IsClosed() {
			t.Error("Processor should not be closed")
		}
		processor.Close()
	})

	t.Run("IsClosed closed", func(t *testing.T) {
		processor, _ := New()
		processor.Close()
		if !processor.IsClosed() {
			t.Error("Processor should be closed")
		}
	})
}

func TestProcessor_StatsAndHealth(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	// Drive at least one operation so the operation counter is non-zero.
	if _, err := processor.Get(`{"k":"v"}`, "k"); err != nil {
		t.Fatalf("setup Get failed: %v", err)
	}

	t.Run("GetStats", func(t *testing.T) {
		stats := processor.GetStats()
		if stats.OperationCount < 1 {
			t.Errorf("OperationCount = %d, want >= 1 after a Get", stats.OperationCount)
		}
		if stats.IsClosed {
			t.Error("IsClosed = true, want false on an open processor")
		}
	})

	t.Run("GetHealthStatus", func(t *testing.T) {
		health := processor.GetHealthStatus()
		if len(health.Checks) == 0 {
			t.Fatal("expected populated health checks, got none")
		}
		// The aggregate Healthy flag depends on metrics-collector warmup and may
		// be false on a fresh processor; verify the pipeline returns structured
		// per-check results with at least one healthy dimension.
		var anyHealthy bool
		for _, c := range health.Checks {
			if c.Healthy {
				anyHealthy = true
				break
			}
		}
		if !anyHealthy {
			t.Errorf("expected at least one healthy check, got %v", health.Checks)
		}
	})

	t.Run("ClearCache", func(t *testing.T) {
		// ClearCache must not panic and must leave the processor usable.
		processor.ClearCache()
		if _, err := processor.Get(`{"k":"v"}`, "k"); err != nil {
			t.Errorf("Get after ClearCache failed: %v", err)
		}
	})
}

func TestProcessor_WildcardAndExtraction(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("Get with wildcard", func(t *testing.T) {
		jsonStr := `{"users": [{"name": "John"}, {"name": "Jane"}]}`
		result, err := processor.Get(jsonStr, "users[*].name")
		if err != nil {
			t.Errorf("Get error: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("Result is not an array")
		}
		if len(arr) != 2 {
			t.Errorf("Wildcard result length = %d, want 2", len(arr))
		}
	})
}

// The former TestReverseSlice was merged into TestPerformArraySlice (FIX-001).

// TestSetGlobalProcessor tests SetGlobalProcessor function
func TestSetGlobalProcessor(t *testing.T) {
	// Reset state
	ShutdownGlobalProcessor()

	t.Run("SetCustomProcessor", func(t *testing.T) {
		customConfig := DefaultConfig()
		customConfig.MaxCacheSize = 500
		customProcessor, _ := New(customConfig)

		SetGlobalProcessor(customProcessor)

		p := getDefaultProcessor()
		if p != customProcessor {
			t.Error("getDefaultProcessor should return the custom processor")
		}
	})

	t.Run("SetNilProcessorDoesNothing", func(t *testing.T) {
		originalProcessor := getDefaultProcessor()

		SetGlobalProcessor(nil)

		p := getDefaultProcessor()
		if p != originalProcessor {
			t.Error("Setting nil should not change the global processor")
		}
	})

	// Cleanup
	ShutdownGlobalProcessor()
}

// TestSetMultiple tests setting multiple values at once
func TestSetMultiple(t *testing.T) {
	jsonStr := `{"user": {"name": "Alice", "age": 30}}`

	tests := []struct {
		name        string
		updates     map[string]any
		expectError bool
		validate    func(t *testing.T, result string)
	}{
		{
			name: "multiple updates",
			updates: map[string]any{
				"user.name":  "Bob",
				"user.age":   35,
				"user.email": "bob@example.com",
			},
			expectError: false,
			validate: func(t *testing.T, result string) {
				if !strings.Contains(result, "Bob") {
					t.Error("Expected name to be updated to Bob")
				}
			},
		},
		{
			name:        "empty updates",
			updates:     map[string]any{},
			expectError: false,
			validate: func(t *testing.T, result string) {
				if !strings.Contains(result, "Alice") {
					t.Error("Expected original data to remain")
				}
			},
		},
		{
			name: "single update",
			updates: map[string]any{
				"user.name": "Charlie",
			},
			expectError: false,
			validate: func(t *testing.T, result string) {
				if !strings.Contains(result, "Charlie") {
					t.Error("Expected name to be updated to Charlie")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := SetMultiple(jsonStr, tt.updates)
			if tt.expectError && err == nil {
				t.Errorf("Expected error, but got none")
			}
			if !tt.expectError && err != nil {
				t.Errorf("Unexpected error: %v", err)
			}
			if tt.validate != nil {
				tt.validate(t, result)
			}
		})
	}
}

// TestShutdownGlobalProcessor tests ShutdownGlobalProcessor function
func TestShutdownGlobalProcessor(t *testing.T) {
	t.Run("ShutdownClosesProcessor", func(t *testing.T) {
		p := getDefaultProcessor()

		ShutdownGlobalProcessor()

		// Give it time to close
		time.Sleep(10 * time.Millisecond)

		if !p.IsClosed() {
			t.Error("Processor should be closed after shutdown")
		}
	})

	t.Run("MultipleShutdownsAreSafe", func(t *testing.T) {
		// Create a new processor
		_ = getDefaultProcessor()

		// Multiple shutdowns must be safe AND leave the package usable.
		ShutdownGlobalProcessor()
		ShutdownGlobalProcessor()
		ShutdownGlobalProcessor()

		if _, err := Get(`{"k":"v"}`, "k"); err != nil {
			t.Errorf("package Get after repeated shutdowns failed: %v", err)
		}
	})

	t.Run("GetAfterShutdownCreatesNewProcessor", func(t *testing.T) {
		ShutdownGlobalProcessor()

		p1 := getDefaultProcessor()
		ShutdownGlobalProcessor()
		p2 := getDefaultProcessor()

		if p1 == p2 {
			t.Error("New processor should be created after shutdown")
		}

		// Cleanup
		ShutdownGlobalProcessor()
	})
}

// TestStandardLibraryCompatibility tests encoding/json compatibility
func TestStandardLibraryCompatibility(t *testing.T) {
	// Test Marshal
	data := map[string]any{"name": "Alice", "age": 30}
	jsonBytes, err := Marshal(data)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	if len(jsonBytes) == 0 {
		t.Error("Expected non-empty JSON output")
	}

	// Test Unmarshal
	var result map[string]any
	err = Unmarshal(jsonBytes, &result)
	if err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	if result["name"] != "Alice" {
		t.Errorf("Expected name 'Alice', got '%v'", result["name"])
	}

	// Test MarshalIndent
	indented, err := MarshalIndent(data, "", "  ")
	if err != nil {
		t.Fatalf("MarshalIndent failed: %v", err)
	}
	if !strings.Contains(string(indented), "\n") {
		t.Error("Expected indented output to contain newlines")
	}

	// The Valid rows were removed in the FIX-001 consolidation: TestIsValidJSON
	// and TestProcessor_ParseAndValidate/Valid cover that surface.
}

// TestWarmupCache tests cache warmup functionality
func TestWarmupCache(t *testing.T) {
	jsonStr := `{
		"users": [
			{"name": "Alice", "age": 30},
			{"name": "Bob", "age": 25}
		],
		"settings": {
			"theme": "dark",
			"language": "en"
		}
	}`

	paths := []string{
		"users[0].name",
		"users[1].name",
		"settings.theme",
	}

	result, err := WarmupCache(jsonStr, paths)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if result == nil {
		t.Error("Expected warmup result, got nil")
	}
}

// TestMultiFieldPathParsing tests parsing of multi-field extraction paths
func TestMultiFieldPathParsing(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	tests := []struct {
		name       string
		path       string
		expectLen  int
		expectType string
		expectKey  string
	}{
		{
			name:       "single_field_extract",
			path:       "user{id}",
			expectLen:  2,
			expectType: "extract",
			expectKey:  "id",
		},
		{
			name:       "multi_field_extract",
			path:       "user{id,name}",
			expectLen:  2,
			expectType: "extract",
			expectKey:  "id,name",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			segments := processor.getPathSegments()
			defer processor.putPathSegments(segments)

			var splitErr error
			*segments, splitErr = processor.splitPath(tt.path, *segments)
			if splitErr != nil {
				t.Fatalf("splitPath: %v", splitErr)
			}

			if len(*segments) != tt.expectLen {
				t.Errorf("Expected %d segments, got %d", tt.expectLen, len(*segments))
				for i, s := range *segments {
					t.Logf("  Segment %d: Type=%v Key=%q", i, s.Type, s.Key)
				}
				return
			}

			lastSeg := (*segments)[len(*segments)-1]
			if lastSeg.TypeString() != tt.expectType {
				t.Errorf("Expected type %s, got %s", tt.expectType, lastSeg.TypeString())
			}
			if lastSeg.Key != tt.expectKey {
				t.Errorf("Expected key %q, got %q", tt.expectKey, lastSeg.Key)
			}
		})
	}
}

// TestMultiFieldExtractionDebug drives handleExtraction directly with a
// pre-parsed map and an extract segment. This map-input path reaches
// array-extraction branches in operation_array.go that the Get("...{...}")
// JSON-string path does not exercise, so it is retained for coverage.
func TestMultiFieldExtractionDebug(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	data := map[string]any{
		"id":   float64(1001),
		"name": "Alice",
	}

	segment := internal.PathSegment{
		Type: internal.ExtractSegment,
		Key:  "id,name",
	}

	result, err := processor.handleExtraction(data, segment)
	if err != nil {
		t.Fatalf("handleExtraction error: %v", err)
	}

	obj, ok := result.(map[string]any)
	if !ok {
		t.Fatalf("expected map[string]any, got %T (%v)", result, result)
	}
	if len(obj) != 2 {
		t.Errorf("expected 2 fields, got %d: %v", len(obj), obj)
	}
	if v, exists := obj["id"]; !exists || v != float64(1001) {
		t.Errorf(`obj["id"] = %v (exists=%v), want 1001`, v, exists)
	}
	if v, exists := obj["name"]; !exists || v != "Alice" {
		t.Errorf(`obj["name"] = %v (exists=%v), want Alice`, v, exists)
	}
}

// TestPathEscapeIntegration tests the escape functionality with real JSON data
func TestPathEscapeIntegration(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("escaped dot in property name", func(t *testing.T) {
		// JSON with a property name containing a literal dot
		jsonStr := `{"user.name": "Alice"}`

		// Access using escaped dot notation (backslash-dot)
		result := GetString(jsonStr, `user\.name`, "")
		if result != "Alice" {
			t.Errorf("GetString(%q) = %q, want Alice", `user\.name`, result)
		}
	})

	t.Run("multiple escaped dots", func(t *testing.T) {
		jsonStr := `{"a.b.c": "nested"}`

		// Access with multiple escaped dots
		result := GetString(jsonStr, `a\.b\.c`, "")
		if result != "nested" {
			t.Errorf("GetString(%q) = %q, want nested", `a\.b\.c`, result)
		}
	})

	t.Run("mixed escaped and normal", func(t *testing.T) {
		jsonStr := `{"user.name": {"first": "John", "last": "Doe"}}`

		// Access with escaped dot then normal property
		result := GetString(jsonStr, `user\.name.first`, "")
		if result != "John" {
			t.Errorf("GetString(%q) = %q, want John", `user\.name.first`, result)
		}
	})

	t.Run("set with escaped property", func(t *testing.T) {
		jsonStr := `{"user.name": "Bob"}`

		// Set value with escaped property
		result, err := Set(jsonStr, `user\.name`, "Alice")
		if err != nil {
			t.Fatalf("Set error: %v", err)
		}

		// Verify the set worked
		name := GetString(result, `user\.name`, "")
		if name != "Alice" {
			t.Errorf("Set did not update value correctly, got %q, want Alice", name)
		}
	})

	t.Run("JSON Pointer alternative", func(t *testing.T) {
		// Same test using JSON Pointer format (alternative approach)
		jsonStr := `{"user.name": "Alice"}`

		// Access using JSON Pointer format
		result := GetString(jsonStr, "/user.name", "")
		if result != "Alice" {
			t.Errorf("GetString(%q) = %q, want Alice", "/user.name", result)
		}
	})
}

// ============================================================================
// BARE-NUMERIC INDEX TESTS (merged from bare_numeric_test.go)
// ============================================================================

// TestBareIndexMatchesBracket is the core invariant of the bare-index feature:
// for every supported array path, the bare form ("0", "-1", "*", "*.prop")
// returns the same result as the bracket form ("[0]", "[-1]", "[*]", "[*].prop").
func TestBareIndexMatchesBracket(t *testing.T) {
	intArr := `[10,20,30]`
	objArr := `[{"name_cn":"万国数据","symbol":"GDS.US"},{"name_cn":"极氪","symbol":"ZK.US"}]`

	cases := []struct {
		name string
		json string
		bare string
		brkt string
	}{
		{"int 0", intArr, "0", "[0]"},
		{"int -1", intArr, "-1", "[-1]"},
		{"int *", intArr, "*", "[*]"},
		{"object 0", objArr, "0", "[0]"},
		{"object 0.symbol", objArr, "0.symbol", "[0].symbol"},
		{"object -1.symbol", objArr, "-1.symbol", "[-1].symbol"},
		{"object *.symbol", objArr, "*.symbol", "[*].symbol"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bare, errB := Get(c.json, c.bare)
			brkt, errK := Get(c.json, c.brkt)
			if (errB != nil) != (errK != nil) {
				t.Errorf("errors differ: bare %q err=%v, bracket %q err=%v", c.bare, errB, c.brkt, errK)
			}
			if !reflect.DeepEqual(bare, brkt) {
				t.Errorf("bare %q = %#v, bracket %q = %#v", c.bare, bare, c.brkt, brkt)
			}
		})
	}
}

// TestBareIndexObjectKeyCompat verifies backward compatibility for objects
// that use numeric-string keys (user chose "array-first, object numeric-key
// compat"): the value is reachable via the bare numeric path AND via "[N]".
func TestBareIndexObjectKeyCompat(t *testing.T) {
	cases := []struct {
		name string
		json string
		path string
		want any
	}{
		{`bare "0" on {"0":"x"}`, `{"0":"x"}`, "0", "x"},
		{`bracket "[0]" on {"0":"x"}`, `{"0":"x"}`, "[0]", "x"},
		{`recurse "0.a"`, `{"0":{"a":1}}`, "0.a", float64(1)},
		{`bare "-1" on {"-1":"neg"}`, `{"-1":"neg"}`, "-1", "neg"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Get(c.json, c.path)
			if err != nil {
				t.Fatalf("Get(%q) error: %v", c.path, err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("Get(%q) = %#v, want %#v", c.path, got, c.want)
			}
		})
	}
}

// TestBareIndexSetGuard verifies Set with a bare numeric path is unchanged.
func TestBareIndexSetGuard(t *testing.T) {
	out, err := Set(`[10,20,30]`, "0", 99)
	if err != nil {
		t.Fatalf("Set error: %v", err)
	}
	if out != `[99,20,30]` {
		t.Errorf(`Set([10,20,30], "0", 99) = %s, want [99,20,30]`, out)
	}
}

// TestBareIndexUserScenario is the exact case from the bug report: getting an
// array element via a bare numeric index.
func TestBareIndexUserScenario(t *testing.T) {
	jsonStr := `[` +
		`{"name_cn":"万国数据","name_en":"GDS Holdings Limited","name_hk":"万国数据","symbol":"GDS.US"},` +
		`{"name_cn":"极氪","name_en":"ZEEKR Intelligent Technology Holding Limited","name_hk":"極氪","symbol":"ZK.US"}` +
		`]`

	if got := GetString(jsonStr, "0.symbol"); got != "GDS.US" {
		t.Errorf(`GetString(_, "0.symbol") = %q, want "GDS.US"`, got)
	}
	if got := GetString(jsonStr, "1.symbol"); got != "ZK.US" {
		t.Errorf(`GetString(_, "1.symbol") = %q, want "ZK.US"`, got)
	}
	if got := GetArray(jsonStr, "*.symbol"); !reflect.DeepEqual(got, []any{"GDS.US", "ZK.US"}) {
		t.Errorf(`GetArray(_, "*.symbol") = %#v, want ["GDS.US","ZK.US"]`, got)
	}
}

// ============================================================================
// SHARED-RESULT CACHE TESTS (merged from shared_cache_test.go)
// ============================================================================

// TestGet_DefaultCacheCopiesOnHit verifies the default (safe) behavior: two
// cache-hit Gets return independent deep copies, so mutating one cannot affect
// the other. This guards against regressing the default safety guarantee.
func TestGet_DefaultCacheCopiesOnHit(t *testing.T) {
	p, _ := New()
	defer p.Close()

	jsonStr := `{"items":[1,2,3]}`

	// Prime the result cache (first call is a cache miss).
	_, _ = p.Get(jsonStr, "items")

	// Two cache-hit Gets must each deep-copy the cached slice.
	a, err := p.Get(jsonStr, "items")
	if err != nil {
		t.Fatalf("Get #1: %v", err)
	}
	b, err := p.Get(jsonStr, "items")
	if err != nil {
		t.Fatalf("Get #2: %v", err)
	}

	aArr, aOK := a.([]any)
	bArr, bOK := b.([]any)
	if !aOK || !bOK {
		t.Fatalf("expected []any, got %T and %T", a, b)
	}
	if reflect.ValueOf(aArr).Pointer() == reflect.ValueOf(bArr).Pointer() {
		t.Error("default cache: two cache-hit Gets share a backing array; expected independent deep copies")
	}
}

// TestGet_SharedCacheReturnsSameReference verifies that with
// CacheSharedResults enabled, cache-hit Gets skip the defensive deep copy and
// return the shared cached value directly (pointer identity).
func TestGet_SharedCacheReturnsSameReference(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CacheSharedResults = true
	p, _ := New(cfg)
	defer p.Close()

	jsonStr := `{"items":[1,2,3]}`

	// Prime the result cache.
	_, _ = p.Get(jsonStr, "items")

	a, err := p.Get(jsonStr, "items")
	if err != nil {
		t.Fatalf("Get #1: %v", err)
	}
	b, err := p.Get(jsonStr, "items")
	if err != nil {
		t.Fatalf("Get #2: %v", err)
	}

	aArr, aOK := a.([]any)
	bArr, bOK := b.([]any)
	if !aOK || !bOK {
		t.Fatalf("expected []any, got %T and %T", a, b)
	}
	if reflect.ValueOf(aArr).Pointer() != reflect.ValueOf(bArr).Pointer() {
		t.Error("CacheSharedResults: two cache-hit Gets returned distinct backing arrays; expected a shared reference")
	}
}

// TestGet_SharedCacheStillReturnsCorrectValue ensures the opt-in fast path
// returns the right value, not just any reference.
func TestGet_SharedCacheStillReturnsCorrectValue(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CacheSharedResults = true
	p, _ := New(cfg)
	defer p.Close()

	jsonStr := `{"user":{"name":"Alice","roles":["admin","user"]}}`

	roles, err := p.Get(jsonStr, "user.roles")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	arr := roles.([]any)
	if len(arr) != 2 || arr[0] != "admin" || arr[1] != "user" {
		t.Errorf("unexpected roles: %v", arr)
	}

	name, err := p.Get(jsonStr, "user.name")
	if err != nil {
		t.Fatalf("Get name: %v", err)
	}
	if name != "Alice" {
		t.Errorf("unexpected name: %v", name)
	}
}

// TestGetFromParsed_SharedCacheSkipsCopy mirrors the Get behavior for the
// pre-parsed read path.
func TestGetFromParsed_SharedCacheSkipsCopy(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CacheSharedResults = true
	p, _ := New(cfg)
	defer p.Close()

	jsonStr := `{"items":[1,2,3]}`
	parsed, err := p.PreParse(jsonStr)
	if err != nil {
		t.Fatalf("PreParse: %v", err)
	}
	defer parsed.Release()

	a, err := p.GetFromParsed(parsed, "items")
	if err != nil {
		t.Fatalf("GetFromParsed #1: %v", err)
	}
	b, err := p.GetFromParsed(parsed, "items")
	if err != nil {
		t.Fatalf("GetFromParsed #2: %v", err)
	}
	aArr := a.([]any)
	bArr := b.([]any)
	if reflect.ValueOf(aArr).Pointer() != reflect.ValueOf(bArr).Pointer() {
		t.Error("CacheSharedResults: GetFromParsed returned distinct backing arrays; expected a shared reference")
	}
}

// TestCacheSharedResults_InConfigFieldRegistry guards against the
// maintainability hazard of forgetting to register a new Config field in
// configFieldList: two configs differing only in CacheSharedResults must
// compare unequal and hash differently, so their cache keys never collide.
func TestCacheSharedResults_InConfigFieldRegistry(t *testing.T) {
	a := DefaultConfig()
	b := DefaultConfig()
	b.CacheSharedResults = true

	if configFieldsEqual(a, b) {
		t.Error("configFieldsEqual must distinguish CacheSharedResults (field missing from configFieldList?)")
	}
	if hashConfig(a) == hashConfig(b) {
		t.Error("hashConfig must differ for CacheSharedResults (field missing from configFieldList?)")
	}

	// isDefaultConfig must reject the shared-results config as non-default.
	if isDefaultConfig(b) {
		t.Error("isDefaultConfig must return false when CacheSharedResults is true")
	}
}

// ============================================================================
// PATH BOUNDARY TESTS (merged from path_boundary_test.go)
// ============================================================================

// TestPreservingUnmarshal_Boundary exercises preservingUnmarshal (path.go)
// across target types: any, map, slice, struct, and invalid JSON.
func TestPreservingUnmarshal_Boundary(t *testing.T) {
	t.Run("non_preserve_into_any", func(t *testing.T) {
		var v any
		if err := preservingUnmarshal([]byte(`{"a":1}`), &v, false, false); err != nil {
			t.Fatalf("err: %v", err)
		}
	})
	t.Run("preserve_into_any", func(t *testing.T) {
		var v any
		if err := preservingUnmarshal([]byte(`{"a":42}`), &v, true, false); err != nil {
			t.Fatalf("err: %v", err)
		}
	})
	t.Run("preserve_into_map", func(t *testing.T) {
		var m map[string]any
		if err := preservingUnmarshal([]byte(`{"a":42}`), &m, true, false); err != nil {
			t.Fatalf("err: %v", err)
		}
	})
	t.Run("preserve_into_slice", func(t *testing.T) {
		var s []any
		if err := preservingUnmarshal([]byte(`[1,2,3]`), &s, true, false); err != nil {
			t.Fatalf("err: %v", err)
		}
	})
	t.Run("preserve_into_struct", func(t *testing.T) {
		type S struct {
			A int `json:"a"`
		}
		var s S
		if err := preservingUnmarshal([]byte(`{"a":42}`), &s, true, false); err != nil {
			t.Fatalf("err: %v", err)
		}
		if s.A != 42 {
			t.Errorf("A = %d, want 42", s.A)
		}
	})
	t.Run("invalid_json", func(t *testing.T) {
		var v any
		if err := preservingUnmarshal([]byte("not json"), &v, true, false); err == nil {
			t.Error("expected error for invalid JSON")
		}
	})
}

// ============================================================================
// PROCESSOR CLOSED-STATE BOUNDARY (merged from processor_boundary_test.go)
// ============================================================================

// TestProcessor_ClosedGuard_Table is the single closed-processor contract
// table (FIX-001 merge of TestProcessorClosedState and the former
// TestProcessor_ClosedState_Boundary): every checkClosed-guarded public
// method must reject a closed processor with ErrProcessorClosed.
//
// Unguarded BY DESIGN — do not "fix" blindly:
//   - Foreach / ForeachNested (void, deprecated: documented to drop errors)
//   - HTMLEscape (pure character-level escaping, no re-encoding)
//   - ValidBytes (funnels to Valid, surfaces as false, not an error)
//   - typed getters / SafeGet (swallow the error and return the default)
//   - GetStats / GetHealthStatus (read-only diagnostics)
func TestProcessor_ClosedGuard_Table(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Build the ParsedJSON fixture while active: GetFromParsed/SetFromParsed
	// check the parsed argument BEFORE the closed guard, so nil would surface
	// errOperationFailed ("parsed JSON is nil") instead of ErrProcessorClosed —
	// precedence pinned by the rows below.
	parsed, err := p.PreParse(`{"a":1}`)
	if err != nil {
		t.Fatalf("PreParse: %v", err)
	}
	defer parsed.Release()
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Lifecycle edges: nil receiver, double Close (idempotent), and the
	// swallow-error surfaces.
	t.Run("nil", func(t *testing.T) {
		var np *Processor
		if err := np.Close(); err != nil {
			t.Errorf("nil Close = %v, want nil", err)
		}
		if !np.IsClosed() {
			t.Error("nil IsClosed = false, want true")
		}
	})
	if err := p.Close(); err != nil {
		t.Errorf("second Close = %v, want nil (idempotent)", err)
	}
	if !p.IsClosed() {
		t.Error("IsClosed after Close = false, want true")
	}
	if got := p.GetString(`{"a":"x"}`, "a", "def"); got != "def" {
		t.Errorf("GetString on closed processor = %q, want default", got)
	}
	if p.SafeGet(`{"a":"x"}`, "a").Ok() {
		t.Error("SafeGet on closed processor = ok, want not-ok")
	}
	if p.ValidBytes([]byte(`{"a":1}`)) {
		t.Error("ValidBytes on closed processor = true, want false")
	}

	noop := func(any, *IterableValue) {}
	noopLine := func(int, *IterableValue) error { return nil }
	reduceFn := func(acc any, _ *IterableValue) any { return acc }
	iterFn := func(any, *IterableValue, string) IteratorControl { return IteratorNormal }
	ctrlFn := func(any, any) IteratorControl { return IteratorNormal }
	errFn := func(any, *IterableValue) error { return nil }
	predFn := func(*IterableValue) bool { return true }
	mapFn := func(int, *IterableValue) (any, error) { return nil, nil }
	chunkFn := func([]*IterableValue) error { return nil }
	doc := `{"a":1}`
	buf := &bytes.Buffer{}
	tmp := filepath.Join(t.TempDir(), "closed-guard.json")

	cases := []struct {
		name string
		call func() error
	}{
		{"Get", func() error { _, err := p.Get(doc, "a"); return err }},
		{"GetWithContext", func() error { _, err := p.GetWithContext(context.Background(), doc, "a"); return err }},
		{"PreParse", func() error { _, err := p.PreParse(doc); return err }},
		{"GetFromParsed", func() error { _, err := p.GetFromParsed(parsed, "a"); return err }},
		{"SetFromParsed", func() error { _, err := p.SetFromParsed(parsed, "a", 2); return err }},
		{"GetMultiple", func() error { _, err := p.GetMultiple(doc, []string{"a"}); return err }},
		{"Set", func() error { _, err := p.Set(doc, "a", 2); return err }},
		{"SetMultiple", func() error { _, err := p.SetMultiple(doc, map[string]any{"a": 2}); return err }},
		{"SetCreate", func() error { _, err := p.SetCreate(doc, "x.y", 2); return err }},
		{"SetMultipleCreate", func() error { _, err := p.SetMultipleCreate(doc, map[string]any{"x.y": 2}); return err }},
		{"Delete", func() error { _, err := p.Delete(doc, "a"); return err }},
		{"DeleteClean", func() error { _, err := p.DeleteClean(doc, "a"); return err }},
		{"ForeachWithPath", func() error { return p.ForeachWithPath(doc, "a", noop) }},
		{"ForeachReturn", func() error { _, err := p.ForeachReturn(doc, noop); return err }},
		{"ForeachWithPathAndIterator", func() error { return p.ForeachWithPathAndIterator(doc, "a", iterFn) }},
		{"ForeachWithPathAndControl", func() error { return p.ForeachWithPathAndControl(doc, "a", ctrlFn) }},
		{"ForeachWithError", func() error { return p.ForeachWithError(doc, "a", errFn) }},
		{"ForeachNestedWithError", func() error { return p.ForeachNestedWithError(doc, errFn) }},
		{"CompilePath", func() error { _, err := p.CompilePath("a"); return err }},
		{"GetCompiled", func() error { _, err := p.GetCompiled(doc, nil); return err }},
		{"Marshal", func() error { _, err := p.Marshal(map[string]any{"k": "v"}); return err }},
		{"MarshalIndent", func() error { _, err := p.MarshalIndent(map[string]any{"k": "v"}, "", "  "); return err }},
		{"Unmarshal", func() error { return p.Unmarshal([]byte(doc), &map[string]any{}) }},
		{"Encode", func() error { _, err := p.Encode(map[string]any{"k": "v"}); return err }},
		{"EncodePretty", func() error { _, err := p.EncodePretty(map[string]any{"k": "v"}); return err }},
		{"EncodeStream", func() error { _, err := p.EncodeStream([]any{1, 2}); return err }},
		{"EncodeBatch", func() error { _, err := p.EncodeBatch(map[string]any{"k": "v"}); return err }},
		{"EncodeFields", func() error { _, err := p.EncodeFields(map[string]any{"k": "v", "j": 1}, []string{"k"}); return err }},
		{"Prettify", func() error { _, err := p.Prettify(doc); return err }},
		{"Compact", func() error { _, err := p.Compact(doc); return err }},
		{"CompactString", func() error { _, err := p.CompactString(doc); return err }},
		{"CompactBuffer", func() error { return p.CompactBuffer(buf, []byte(doc)) }},
		{"Indent", func() error { return p.Indent(buf, []byte(doc), "", "  ") }},
		{"Valid", func() error { _, err := p.Valid(doc); return err }},
		{"CompareJSON", func() error { _, err := p.CompareJSON(doc, doc); return err }},
		{"MergeJSON", func() error { _, err := p.MergeJSON(doc, doc); return err }},
		{"MergeMany", func() error { _, err := p.MergeMany([]string{doc}); return err }},
		{"ValidateSchema", func() error { _, err := p.ValidateSchema(doc, nil); return err }},
		{"ProcessBatch", func() error {
			_, err := p.ProcessBatch([]BatchOperation{{Type: "get", JSONStr: doc, Path: "a"}})
			return err
		}},
		{"WarmupCache", func() error { _, err := p.WarmupCache(doc, []string{"a"}); return err }},
		{"LoadFromFile", func() error { _, err := p.LoadFromFile(tmp); return err }},
		{"LoadFromReader", func() error { _, err := p.LoadFromReader(strings.NewReader(doc)); return err }},
		{"SaveToFile", func() error { return p.SaveToFile(tmp, map[string]any{"k": "v"}) }},
		{"SaveToWriter", func() error { return p.SaveToWriter(buf, map[string]any{"k": "v"}) }},
		{"MarshalToFile", func() error { return p.MarshalToFile(tmp, map[string]any{"k": "v"}) }},
		{"UnmarshalFromFile", func() error { return p.UnmarshalFromFile(tmp, &map[string]any{}) }},
		{"StreamJSONL", func() error { return p.StreamJSONL(strings.NewReader(doc), noopLine) }},
		{"StreamJSONLParallel", func() error { return p.StreamJSONLParallel(strings.NewReader(doc), 1, noopLine) }},
		{"StreamJSONLParallelWithContext", func() error {
			return p.StreamJSONLParallelWithContext(context.Background(), strings.NewReader(doc), 1, noopLine)
		}},
		{"StreamJSONLChunked", func() error { return p.StreamJSONLChunked(strings.NewReader(doc), 1, chunkFn) }},
		{"ForeachJSONL", func() error { return p.ForeachJSONL(strings.NewReader(doc), noopLine) }},
		{"MapJSONL", func() error { _, err := p.MapJSONL(strings.NewReader(doc), mapFn); return err }},
		{"ReduceJSONL", func() error { _, err := p.ReduceJSONL(strings.NewReader(doc), nil, reduceFn); return err }},
		{"FilterJSONL", func() error { _, err := p.FilterJSONL(strings.NewReader(doc), predFn); return err }},
		{"StreamJSONLFile", func() error { return p.StreamJSONLFile(tmp, noopLine) }},
		{"CollectJSONL", func() error { _, err := p.CollectJSONL(strings.NewReader(doc)); return err }},
		{"FirstJSONL", func() error { _, _, err := p.FirstJSONL(strings.NewReader(doc), predFn); return err }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			if !errors.Is(err, ErrProcessorClosed) {
				t.Errorf("%s on closed processor: err = %v, want ErrProcessorClosed", tc.name, err)
			}
		})
	}
}

// ============================================================================
// CONTEXT / WARMUP / HEALTH / PARSED-JSON BOUNDARY (FIX-001 gap fill)
// ============================================================================

// TestGetWithContext_CtxPhases pins GetWithContext's context discipline:
// an already-expired deadline fails before any work (DeadlineExceeded), an
// already-cancelled context fails with Canceled, and a live context passes
// the result through. (A nil ctx panics on ctx.Done() — same as passing nil
// to stdlib context consumers; programming error, not a guarded contract.)
func TestGetWithContext_CtxPhases(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	t.Run("cancelledBeforeCall", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := p.GetWithContext(ctx, `{"a":1}`, "a"); !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	})

	t.Run("deadlineExceededBeforeCall", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 0)
		defer cancel()
		<-ctx.Done()
		if _, err := p.GetWithContext(ctx, `{"a":1}`, "a"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v, want context.DeadlineExceeded", err)
		}
	})

	t.Run("liveContextPassesThrough", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		got, err := p.GetWithContext(ctx, `{"a":42}`, "a")
		if err != nil {
			t.Fatalf("GetWithContext: %v", err)
		}
		if got != float64(42) {
			t.Errorf("got %v (%T), want 42", got, got)
		}
	})

	// Package layer (absorbed from boundary_test.go's former
	// TestGetWithContext_Boundary): the same cancellation contract holds
	// through the package function.
	t.Run("cancelledPackageLevel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := GetWithContext(ctx, `{"a":1}`, "a"); !errors.Is(err, context.Canceled) {
			t.Errorf("package GetWithContext err = %v, want context.Canceled", err)
		}
	})
}

// TestWarmupCache_BoundaryPaths pins WarmupCache's non-happy paths: a
// cache-disabled processor rejects the warmup, an empty path list is a
// successful no-op with a 100% success rate, invalid JSON is rejected, and an
// invalid path inside the list lands in FailedPaths without failing the call.
func TestWarmupCache_BoundaryPaths(t *testing.T) {
	t.Run("cacheDisabled", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.EnableCache = false
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		res, err := p.WarmupCache(`{"a":1}`, []string{"a"})
		if err == nil {
			t.Fatal("WarmupCache with EnableCache=false must error, got result")
		}
		if res != nil {
			t.Errorf("result = %v, want nil on error", res)
		}
	})

	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	t.Run("emptyPathsNoOp", func(t *testing.T) {
		res, err := p.WarmupCache(`{"a":1}`, nil)
		if err != nil {
			t.Fatalf("WarmupCache(nil paths): %v", err)
		}
		if res.TotalPaths != 0 || res.Successful != 0 || res.Failed != 0 || res.SuccessRate != 100.0 {
			t.Errorf("empty warmup result = %+v, want zero counts and 100%% rate", res)
		}
	})

	t.Run("invalidJSONRejected", func(t *testing.T) {
		if _, err := p.WarmupCache(`{invalid}`, []string{"a"}); err == nil {
			t.Error("WarmupCache with invalid JSON must error")
		}
	})

	t.Run("invalidAndMissingPathsCountedFailed", func(t *testing.T) {
		// Warmup semantics: any per-path Get error counts as failed — both the
		// invalid path ("a[0") and the not-found path ("b") land in FailedPaths
		// while the call itself succeeds.
		res, err := p.WarmupCache(`{"a":1}`, []string{"a", "a[0", "b"})
		if err != nil {
			t.Fatalf("WarmupCache: %v", err)
		}
		if res.TotalPaths != 3 {
			t.Errorf("TotalPaths = %d, want 3", res.TotalPaths)
		}
		if res.Failed != 2 || len(res.FailedPaths) != 2 {
			t.Errorf("failed side = %d %v, want 2 ([a[0 b])", res.Failed, res.FailedPaths)
		}
		if res.Successful != 1 {
			t.Errorf("Successful = %d, want 1", res.Successful)
		}
	})
}

// TestGetHealthStatus_UnconfiguredProcessor pins the diagnostic branches:
// a nil processor reports an unhealthy "processor" check, and a zero-value
// Processor (no metrics collector) reports an unhealthy "metrics" check —
// both without panicking.
func TestGetHealthStatus_UnconfiguredProcessor(t *testing.T) {
	t.Run("nilProcessor", func(t *testing.T) {
		var p *Processor
		status := p.GetHealthStatus()
		if status.Healthy {
			t.Error("nil processor reported healthy")
		}
		if cr, ok := status.Checks["processor"]; !ok || cr.Healthy {
			t.Errorf("Checks[processor] = %+v, want unhealthy entry", cr)
		}
	})

	t.Run("zeroValueProcessor", func(t *testing.T) {
		p := &Processor{}
		status := p.GetHealthStatus()
		if status.Healthy {
			t.Error("metrics-less processor reported healthy")
		}
		if cr, ok := status.Checks["metrics"]; !ok || cr.Healthy {
			t.Errorf("Checks[metrics] = %+v, want unhealthy entry", cr)
		}
	})
}

// TestGetFromParsed_NilParsed pins the argument precedence on an ACTIVE
// processor: a nil ParsedJSON is rejected with a structured "parsed JSON is
// nil" error before the path is touched (no panic, no ErrPathNotFound).
func TestGetFromParsed_NilParsed(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	if _, err := p.GetFromParsed(nil, "a"); err == nil {
		t.Fatal("GetFromParsed(nil) must error, got nil")
	} else if !strings.Contains(err.Error(), "parsed JSON is nil") {
		t.Errorf("err = %v, want 'parsed JSON is nil' message", err)
	}
}

// TestUnmarshal_DisallowUnknownFields pins the strict-decode contract: with
// Config.DisallowUnknown set, an unknown struct field is an error; without it,
// the same input decodes (drop-in encoding/json behavior).
func TestUnmarshal_DisallowUnknownFields(t *testing.T) {
	type target struct {
		A int `json:"a"`
	}

	cfg := DefaultConfig()
	cfg.DisallowUnknown = true
	var strict target
	if err := Unmarshal([]byte(`{"a":1,"unknown":2}`), &strict, cfg); err == nil {
		t.Error("DisallowUnknown=true must reject unknown fields, got nil error")
	}

	var lax target
	if err := Unmarshal([]byte(`{"a":1,"unknown":2}`), &lax); err != nil {
		t.Errorf("default Unmarshal must accept unknown fields: %v", err)
	}
	if lax.A != 1 {
		t.Errorf("lax decode got a=%d, want 1", lax.A)
	}
}

// ============================================================================
// MUTATION/BATCH PROLOGUE BRANCHES (FIX-001 gap fill: Set/SetMultiple/Delete/
// GetMultiple delegation, rate limit, hooks, metrics, root rows)
// ============================================================================

// passthroughPathParser delegates to the canonical parser; it exists so the
// per-call CustomPathParser delegation branches have a real parser to run.
type passthroughPathParser struct{}

func (passthroughPathParser) ParsePath(path string) ([]PathSegment, error) {
	return internal.ParsePath(path)
}

// TestMutationPrologue_Branches covers the shared Set/SetMultiple/Delete/
// GetMultiple prologue branches the happy paths skip: per-call parser
// delegation (AD-002 M16), the write-side rate limiter, hooks around
// mutations and batch reads, metrics accounting on writes, the per-call
// CreatePaths override, and Set's root-replacement forms.
func TestMutationPrologue_Branches(t *testing.T) {
	doc := `{"a":1}`

	t.Run("perCallParserDelegation", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.CustomPathParser = passthroughPathParser{}
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()

		if _, err := p.Set(doc, "a", 2, cfg); err != nil {
			t.Errorf("Set via delegated parser: %v", err)
		}
		if _, err := p.Delete(doc, "a", cfg); err != nil {
			t.Errorf("Delete via delegated parser: %v", err)
		}
		if _, err := p.GetMultiple(doc, []string{"a"}, cfg); err != nil {
			t.Errorf("GetMultiple via delegated parser: %v", err)
		}
		if _, err := p.SetMultiple(doc, map[string]any{"a": 3}, cfg); err != nil {
			t.Errorf("SetMultiple via delegated parser: %v", err)
		}
	})

	t.Run("writeRateLimit", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxOperationsPerSecond = 1
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()

		if _, err := p.Set(doc, "a", 2); err != nil {
			t.Fatalf("first Set: %v", err)
		}
		if _, err := p.Set(doc, "a", 3); err == nil {
			t.Error("second immediate Set must be rate-limited")
		}
		if _, err := p.Delete(doc, "a"); err == nil {
			t.Error("immediate Delete must be rate-limited too")
		}
	})

	t.Run("hooksAroundMutations", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		p.AddHook(&abortBeforeHook{op: "set"})
		if _, err := p.Set(doc, "a", 2); err == nil {
			t.Error("Set must surface the Before-hook abort")
		}
	})

	t.Run("hooksAroundReads", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		// The plain "get" funnel (processor_get.go) aborts on its Before hook
		// like the mutation and batch funnels.
		p.AddHook(&abortBeforeHook{op: "get"})
		if _, err := p.Get(doc, "a"); err == nil {
			t.Error("Get must surface the Before-hook abort")
		}
	})

	t.Run("hooksAroundBatchReads", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		p.AddHook(&abortBeforeHook{op: "get_multiple"})
		if _, err := p.GetMultiple(doc, []string{"a"}); err == nil {
			t.Error("GetMultiple must surface the Before-hook abort")
		}
	})

	t.Run("metricsAccounting", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.EnableMetrics = true
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()

		if _, err := p.Set(doc, "a", 2); err != nil {
			t.Fatalf("Set: %v", err)
		}
		if _, err := p.GetMultiple(doc, []string{"a"}); err != nil {
			t.Fatalf("GetMultiple: %v", err)
		}
		if _, err := p.Set(`{invalid}`, "a", 2); err == nil {
			t.Fatal("Set on invalid JSON must fail")
		}
		stats := p.GetStats()
		if stats.OperationCount < 2 {
			t.Errorf("OperationCount = %d, want >= 2 (Set + GetMultiple counted)", stats.OperationCount)
		}
		if stats.ErrorCount < 1 {
			t.Errorf("ErrorCount = %d, want >= 1 (invalid-JSON Set counted)", stats.ErrorCount)
		}
	})

	t.Run("perCallCreatePathsOverride", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()

		// Baked CreatePaths is on by default: a per-call false must disable it.
		if _, err := p.Set(doc, "x.y", 1, Config{CreatePaths: false}); err == nil {
			t.Error("per-call CreatePaths=false must disable path creation")
		}
		// And a per-call true on a baked-off processor must enable it.
		cfg := DefaultConfig()
		cfg.CreatePaths = false
		p2, err := New(cfg)
		if err != nil {
			t.Fatalf("New(cfg): %v", err)
		}
		defer p2.Close()
		if _, err := p2.Set(`{}`, "x.y", 1, Config{CreatePaths: true}); err != nil {
			t.Errorf("per-call CreatePaths=true must enable creation: %v", err)
		}
	})

	t.Run("rootReplacementForms", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()

		for _, root := range []string{"", ".", "/"} {
			got, err := p.Set(doc, root, 42)
			if err != nil {
				t.Errorf("Set(doc, %q): %v", root, err)
				continue
			}
			if got != "42" {
				t.Errorf("Set(doc, %q) = %s, want document replaced with 42", root, got)
			}
		}
	})

	t.Run("getMultipleEmptyAndDuplicatePaths", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()

		res, err := p.GetMultiple(doc, nil)
		if err != nil {
			t.Fatalf("GetMultiple(nil): %v", err)
		}
		if len(res) != 0 {
			t.Errorf("nil paths: results = %v, want empty map", res)
		}

		res, err = p.GetMultiple(doc, []string{"a", "a"})
		if err != nil {
			t.Fatalf("GetMultiple(duplicates): %v", err)
		}
		if len(res) != 1 || res["a"] == nil {
			t.Errorf("duplicate paths: results = %v, want single 'a' entry", res)
		}
	})
}

// abortBeforeHook aborts every operation whose name matches op, proving the
// hooks actually run on that operation.
type abortBeforeHook struct{ op string }

func (h *abortBeforeHook) Before(ctx HookContext) error {
	if ctx.Operation == h.op {
		return errors.New("aborted by " + h.op + " hook")
	}
	return nil
}

func (h *abortBeforeHook) After(ctx HookContext, result any, err error) (any, error) {
	return result, err
}

// ============================================================================
// DELETE / SET-MULTIPLE / LIFECYCLE PINS (FIX-001 gap fill)
// ============================================================================

// TestDelete_BranchPins covers Delete's fast-path miss, hook abort, and
// metrics accounting.
func TestDelete_BranchPins(t *testing.T) {
	t.Run("fastPathMissingKey", func(t *testing.T) {
		p, _ := New()
		defer p.Close()
		_, err := p.Delete(`{"a":1}`, "missing")
		if !errors.Is(err, ErrPathNotFound) {
			t.Errorf("err = %v, want ErrPathNotFound", err)
		}
	})

	t.Run("hookAbort", func(t *testing.T) {
		p, _ := New()
		defer p.Close()
		p.AddHook(&abortBeforeHook{op: "delete"})
		if _, err := p.Delete(`{"a":1}`, "a"); err == nil {
			t.Error("Delete must surface the Before-hook abort")
		}
	})

	t.Run("metricsAccounting", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.EnableMetrics = true
		p, _ := New(cfg)
		defer p.Close()
		if _, err := p.Delete(`{"a":1,"b":2}`, "a"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if p.GetStats().OperationCount < 1 {
			t.Error("Delete must be counted in operation metrics")
		}
	})
}

// TestSetMultiple_BranchPins covers SetMultiple's batch bound, rate limit,
// hook abort, and metrics accounting, plus SetMultipleCreate's array-update
// and invalid-JSON paths.
func TestSetMultiple_BranchPins(t *testing.T) {
	t.Run("maxBatchSizeBreach", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxBatchSize = 1
		p, _ := New(cfg)
		defer p.Close()
		_, err := p.SetMultiple(`{}`, map[string]any{"a": 1, "b": 2})
		if !errors.Is(err, ErrSizeLimit) {
			t.Errorf("err = %v, want ErrSizeLimit", err)
		}
		// A per-call Config overrides the baked bound.
		if _, err := p.SetMultiple(`{}`, map[string]any{"a": 1, "b": 2}, Config{MaxBatchSize: 10}); err != nil {
			t.Errorf("per-call MaxBatchSize override: %v", err)
		}
	})

	t.Run("rateLimit", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxOperationsPerSecond = 1
		p, _ := New(cfg)
		defer p.Close()
		if _, err := p.SetMultiple(`{}`, map[string]any{"a": 1}); err != nil {
			t.Fatalf("first SetMultiple: %v", err)
		}
		if _, err := p.SetMultiple(`{}`, map[string]any{"a": 2}); err == nil {
			t.Error("second immediate SetMultiple must be rate-limited")
		}
	})

	t.Run("hookAbort", func(t *testing.T) {
		p, _ := New()
		defer p.Close()
		p.AddHook(&abortBeforeHook{op: "set_multiple"})
		if _, err := p.SetMultiple(`{}`, map[string]any{"a": 1}); err == nil {
			t.Error("SetMultiple must surface the Before-hook abort")
		}
	})

	t.Run("createWithArrayUpdateAndInvalidJSON", func(t *testing.T) {
		p, _ := New()
		defer p.Close()
		got, err := p.SetMultipleCreate(`{"a":[]}`, map[string]any{"a[0]": 1})
		if err != nil {
			t.Fatalf("SetMultipleCreate array update: %v", err)
		}
		if got != `{"a":[1]}` {
			t.Errorf("got %s, want array extension applied", got)
		}
		if _, err := p.SetMultipleCreate(`not json`, map[string]any{"a": 1}); err == nil {
			t.Error("SetMultipleCreate on invalid JSON must error")
		}
	})
}

// TestLifecycle_HelperPins covers the nil-safe lifecycle helpers directly:
// SetLogger(nil) falls back to the default logger, getLogger never returns
// nil (including on a nil receiver), GetConfig on a nil receiver returns the
// zero Config, and delegateForPerCallParser's no-delegation branches.
func TestLifecycle_HelperPins(t *testing.T) {
	t.Run("loggerFallbacks", func(t *testing.T) {
		p, _ := New()
		defer p.Close()
		p.SetLogger(nil) // must not panic; installs the default logger
		if p.getLogger() == nil {
			t.Error("getLogger = nil, want the default logger")
		}
		var np *Processor
		if np.getLogger() == nil {
			t.Error("nil getLogger = nil, want the default logger")
		}
		if got := np.GetConfig(); got.MaxJSONSize != 0 {
			t.Errorf("nil GetConfig = %+v, want zero Config", got)
		}
	})

	t.Run("delegationNoOps", func(t *testing.T) {
		p, _ := New()
		defer p.Close()
		if q, err := p.delegateForPerCallParser(nil); q != nil || err != nil {
			t.Errorf("delegate(nil) = (%v, %v), want (nil, nil)", q, err)
		}
		baked := DefaultConfig()
		baked.CustomPathParser = passthroughPathParser{}
		p2, _ := New(baked)
		defer p2.Close()
		perCall := Config{CustomPathParser: passthroughPathParser{}}
		if q, err := p2.delegateForPerCallParser(&perCall); q != nil || err != nil {
			t.Errorf("delegate with baked parser = (%v, %v), want (nil, nil) — processor parser wins", q, err)
		}
	})
}

// ============================================================================
// Absorbed from coverage_test.go (FIX-001 dissolution)
// ============================================================================

// TestGetProcessorWithConfig tests the config-based processor retrieval
func TestGetProcessorWithConfig(t *testing.T) {
	t.Run("ReturnsCachedProcessor", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxCacheSize = 5000 // Unique config

		p1, err := getProcessorWithConfig(cfg)
		if err != nil {
			t.Fatalf("First call error: %v", err)
		}

		p2, err := getProcessorWithConfig(cfg)
		if err != nil {
			t.Fatalf("Second call error: %v", err)
		}

		if p1 != p2 {
			t.Error("Expected cached processor to be returned")
		}
	})

	t.Run("DifferentConfigReturnsDifferentProcessor", func(t *testing.T) {
		cfg1 := DefaultConfig()
		cfg1.MaxCacheSize = 6001

		cfg2 := DefaultConfig()
		cfg2.MaxCacheSize = 6002

		p1, err := getProcessorWithConfig(cfg1)
		if err != nil {
			t.Fatalf("First call error: %v", err)
		}

		p2, err := getProcessorWithConfig(cfg2)
		if err != nil {
			t.Fatalf("Second call error: %v", err)
		}

		if p1 == p2 {
			t.Error("Expected different processors for different configs")
		}
	})

	t.Run("ConcurrentAccess", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxCacheSize = 8001

		var wg sync.WaitGroup
		var processors []*Processor
		var mu sync.Mutex

		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				p, err := getProcessorWithConfig(cfg)
				if err != nil {
					t.Errorf("Concurrent call error: %v", err)
					return
				}
				mu.Lock()
				processors = append(processors, p)
				mu.Unlock()
			}()
		}
		wg.Wait()

		for i := 1; i < len(processors); i++ {
			if processors[i] != processors[0] {
				t.Error("Expected all concurrent calls to return same cached processor")
				break
			}
		}
	})
}

// TestMaybeEvictConfigCache tests the cache eviction logic
func TestMaybeEvictConfigCache(t *testing.T) {
	// Clear cache before testing
	configProcessorCacheMu.Lock()
	configProcessorCache.Range(func(key, value any) bool {
		configProcessorCache.Delete(key)
		return true
	})
	configProcessorCacheMu.Unlock()

	t.Run("NoEvictionWhenBelowLimit", func(t *testing.T) {
		// Create a few processors (below limit)
		for i := 0; i < 3; i++ {
			cfg := DefaultConfig()
			cfg.MaxCacheSize = 50 + i // Unique config
			_, err := getProcessorWithConfig(cfg)
			if err != nil {
				t.Fatalf("getProcessorWithConfig error: %v", err)
			}
		}
		// Verify cache has entries
		var count int
		configProcessorCache.Range(func(_, _ any) bool {
			count++
			return true
		})
		if count < 3 {
			t.Errorf("Expected at least 3 cache entries, got %d", count)
		}
	})

	t.Run("EvictionWhenOverLimit", func(t *testing.T) {
		// Fill cache to trigger eviction
		for i := 0; i < 110; i++ {
			cfg := DefaultConfig()
			cfg.MaxCacheSize = 1000 + i // Unique config
			_, err := getProcessorWithConfig(cfg)
			if err != nil {
				t.Fatalf("getProcessorWithConfig error at %d: %v", i, err)
			}
		}

		// Verify cache was evicted (should be below limit now)
		var count int
		configProcessorCache.Range(func(_, _ any) bool {
			count++
			return true
		})

		if count > configProcessorCacheLimit {
			t.Errorf("Cache count %d exceeds limit %d after eviction", count, configProcessorCacheLimit)
		}
	})

	t.Run("EvictClosedProcessors", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxCacheSize = 9999 // Unique
		p, err := getProcessorWithConfig(cfg)
		if err != nil {
			t.Fatalf("getProcessorWithConfig error: %v", err)
		}
		p.Close()

		// Fill cache more to trigger eviction which should remove closed processors
		for i := 0; i < 100; i++ {
			cfg := DefaultConfig()
			cfg.MaxCacheSize = 2000 + i // Unique
			_, err := getProcessorWithConfig(cfg)
			if err != nil {
				t.Fatalf("getProcessorWithConfig error at %d: %v", i, err)
			}
		}

		// A closed processor must never be served again: re-requesting the
		// closed config yields a different, live instance.
		p2, err := getProcessorWithConfig(cfg)
		if err != nil {
			t.Fatalf("getProcessorWithConfig re-request error: %v", err)
		}
		if p2 == p {
			t.Error("closed processor was re-served from the config cache")
		}
		if p2.IsClosed() {
			t.Error("re-requested processor is closed")
		}
	})
}

// TestParseEdgeCases tests Parse function edge cases
func TestParseEdgeCases(t *testing.T) {
	t.Run("ParseWithConfig", func(t *testing.T) {
		cfg := Config{MaxJSONSize: -1}
		result, err := ParseAny(`{"key":"value"}`, cfg)
		if err != nil {
			t.Fatalf("ParseAny with auto-corrected config failed: %v", err)
		}
		if result == nil {
			t.Error("ParseAny should return a parsed value")
		}
	})

	t.Run("ParseEmptyString", func(t *testing.T) {
		result, err := ParseAny(``)
		if err == nil {
			t.Errorf("Parse empty string should fail: %v", err)
		}
		_ = result
	})

	t.Run("ValidNilBytes", func(t *testing.T) {
		if Valid(nil) {
			t.Error("Valid(nil) should return false")
		}
	})
}

// ============================================================================
// HELPER FUNCTION TESTS
// ============================================================================
// The former TestHelperFunctions was removed in the FIX-001 consolidation:
// its isValidJSON rows live in TestIsValidJSON (core_test.go), its
// ValidatePath row is covered by internal/path_test.go, and its CompareJSON
// happy path by merge_test.go.

// The former TestPatternLevel was removed in the FIX-001 consolidation:
// its rows live in TestStringers_Table (types_test.go).

// ============================================================================
// FILE LOW-COVERAGE TESTS
// Target: validateUnixPath, containsConsecutiveDots,
//         validatePathSymlinks, validatePathPlatform
// ============================================================================
// The former TestHasPrefixIgnoreCase was moved to security_test.go in the
// FIX-001 consolidation (hasPrefixIgnoreCase backs the path-traversal checks).

// TestAPI_UnmarshalFromFile tests the top-level UnmarshalFromFile function
// Note: LoadFromFile, SaveToFile, MarshalToFile are tested in file_test.go
func TestAPI_UnmarshalFromFile(t *testing.T) {
	tests := []struct {
		name        string
		setupFile   bool
		fileContent string
		target      any
		wantErr     bool
		checkResult func(t *testing.T, result any)
	}{
		{
			name:        "UnmarshalFromFileValid",
			setupFile:   true,
			fileContent: `{"name":"test","value":123}`,
			target: &struct {
				Name  string
				Value int
			}{},
			wantErr: false,
			checkResult: func(t *testing.T, result any) {
				r := result.(*struct {
					Name  string
					Value int
				})
				if r.Name != "test" || r.Value != 123 {
					t.Errorf("Result = %+v, want {Name:test, Value:123}", r)
				}
			},
		},
		{
			name:      "UnmarshalFromFileNonExistent",
			setupFile: false,
			target:    &map[string]any{},
			wantErr:   true,
		},
		{
			name:        "UnmarshalFromFileNilTarget",
			setupFile:   true,
			fileContent: `{}`,
			target:      nil,
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var filePath string
			if tt.setupFile {
				tempDir := t.TempDir()
				filePath = filepath.Join(tempDir, "test.json")
				os.WriteFile(filePath, []byte(tt.fileContent), 0644)
			} else {
				filePath = "/non/existent/file.json"
			}

			err := UnmarshalFromFile(filePath, tt.target)
			if (err != nil) != tt.wantErr {
				t.Errorf("UnmarshalFromFile() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && tt.checkResult != nil {
				tt.checkResult(t, tt.target)
			}
		})
	}
}

// ============================================================================
// CONFIG TESTS - Coverage for Clone, Validate edge cases
// ============================================================================

// TestConfigCloneZero tests Config.Clone on zero value

// ============================================================================
// ENCODING TESTS - Coverage for printData branches
// ============================================================================

// TestCompactError tests Compact function error case
func TestCompactError(t *testing.T) {
	var dst bytes.Buffer
	err := Compact(&dst, []byte(`{invalid}`))
	if err == nil {
		t.Error("Compact should return error for invalid JSON")
	}
}

// TestIndentError tests Indent function error case
func TestIndentError(t *testing.T) {
	var dst bytes.Buffer
	err := Indent(&dst, []byte(`{invalid}`), "", "  ")
	if err == nil {
		t.Error("Indent should return error for invalid JSON")
	}
}

// TestProcessorParse tests Parse method
func TestProcessorParse(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	var (
		mapTarget       map[string]any
		sliceTarget     []any
		preserveTargets map[string]any
		invalidTarget   map[string]any
	)

	tests := []struct {
		name    string
		input   string
		opts    []Config
		target  any
		wantErr bool
		check   func(t *testing.T)
	}{
		{
			name:   "ParseToMap",
			input:  `{"key":"value"}`,
			target: &mapTarget,
			check: func(t *testing.T) {
				if mapTarget["key"] != "value" {
					t.Errorf("Result[key] = %v, want value", mapTarget["key"])
				}
			},
		},
		{
			name:   "ParseToSlice",
			input:  `[1, 2, 3]`,
			target: &sliceTarget,
			check: func(t *testing.T) {
				if len(sliceTarget) != 3 {
					t.Errorf("Result length = %d, want 3", len(sliceTarget))
				}
			},
		},
		{
			name:    "ParseNilTarget",
			input:   `{"key":"value"}`,
			target:  nil,
			wantErr: true,
		},
		{
			name:    "ParseInvalidJSON",
			input:   `{invalid}`,
			target:  &invalidTarget,
			wantErr: true,
		},
		{
			name:   "ParseWithPreserveNumbers",
			input:  `{"num":123}`,
			opts:   []Config{{PreserveNumbers: true}},
			target: &preserveTargets,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := processor.Parse(tt.input, tt.target, tt.opts...)
			if tt.wantErr {
				if err == nil {
					t.Error("Parse should return error")
				}
				return
			}
			if err != nil {
				t.Errorf("Parse failed: %v", err)
				return
			}
			if tt.check != nil {
				tt.check(t)
			}
		})
	}
}

// TestAPIDeleteClean tests the package-level DeleteClean function
func TestAPIDeleteClean(t *testing.T) {
	t.Run("delete and clean array", func(t *testing.T) {
		result, err := DeleteClean(`{"items":[1,2,3]}`, "items[1]")
		if err != nil {
			t.Fatalf("DeleteClean error: %v", err)
		}
		if result == "" {
			t.Error("result should not be empty")
		}
	})

	t.Run("delete and clean object", func(t *testing.T) {
		result, err := DeleteClean(`{"a":1,"b":null}`, "b")
		if err != nil {
			t.Fatalf("DeleteClean error: %v", err)
		}
		assertJSONEqual(t, `{"a":1}`, result)
	})
}

// TestAPIClearCache tests the package-level ClearCache function
func TestAPIClearCache(t *testing.T) {
	// Should not panic
	ClearCache()

	// Verify operations still work after cache clear
	_, err := Get(`{"a":1}`, "a")
	if err != nil {
		t.Errorf("Get after ClearCache error: %v", err)
	}
}

// ============================================================================
// LOW-COVERAGE ENCODING TESTS - Additional coverage
// Target: Number.Int64, Number.Float64, Decoder.More/Buffered/InputOffset,
//         parseString, parseNumber, escapeRune, truncateFloat, valuesEqual
// ============================================================================

// TestTypedGetters_DefaultContract pins the typed-getter default contract:
// found / not-found / invalid-JSON / type-mismatch inputs return the default.
func TestTypedGetters_DefaultContract(t *testing.T) {
	t.Run("string", func(t *testing.T) {
		cases := []struct{ name, in, path, def, want string }{
			{"Found", `{"name":"Alice"}`, "name", "default", "Alice"},
			{"NotFound", `{"name":"Alice"}`, "missing", "default", "default"},
			{"InvalidJSON", `{invalid}`, "name", "default", "default"},
		}
		for _, c := range cases {
			if got := GetString(c.in, c.path, c.def); got != c.want {
				t.Errorf("%s: GetString = %q, want %q", c.name, got, c.want)
			}
		}
	})

	t.Run("int", func(t *testing.T) {
		cases := []struct {
			name, in, path string
			def, want      int
		}{
			{"Found", `{"count":42}`, "count", -1, 42},
			{"NotFound", `{"count":42}`, "missing", -1, -1},
			{"TypeMismatch", `{"count":"not_int"}`, "count", -1, -1},
		}
		for _, c := range cases {
			if got := GetInt(c.in, c.path, c.def); got != c.want {
				t.Errorf("%s: GetInt = %d, want %d", c.name, got, c.want)
			}
		}
	})

	t.Run("float", func(t *testing.T) {
		cases := []struct {
			name, in, path string
			def, want      float64
		}{
			{"Found", `{"value":3.14}`, "value", -1.0, 3.14},
			{"NotFound", `{"value":3.14}`, "missing", -1.0, -1.0},
			{"IntToFloat", `{"count":42}`, "count", -1.0, 42.0},
		}
		for _, c := range cases {
			if got := GetFloat(c.in, c.path, c.def); got != c.want {
				t.Errorf("%s: GetFloat = %v, want %v", c.name, got, c.want)
			}
		}
	})

	t.Run("bool", func(t *testing.T) {
		cases := []struct {
			name, in, path string
			def, want      bool
		}{
			{"FoundTrue", `{"active":true}`, "active", false, true},
			{"FoundFalse", `{"active":false}`, "active", true, false},
			{"NotFound", `{"active":true}`, "missing", false, false},
		}
		for _, c := range cases {
			if got := GetBool(c.in, c.path, c.def); got != c.want {
				t.Errorf("%s: GetBool = %v, want %v", c.name, got, c.want)
			}
		}
	})
}

func TestRecursiveArrayIndexDelete(t *testing.T) {
	tests := []struct {
		name    string
		json    string
		path    string
		want    string
		wantErr bool
	}{
		{name: "delete middle element", json: `{"arr":[1,2,3]}`, path: "arr[1]", want: `{"arr":[1,3]}`},
		{name: "delete first element", json: `{"arr":[10,20,30]}`, path: "arr[0]", want: `{"arr":[20,30]}`},
		{name: "delete last by negative index", json: `{"arr":[1,2,3]}`, path: "arr[-1]", want: `{"arr":[1,2]}`},
		{name: "delete nested array element", json: `{"a":{"b":[1,2,3]}}`, path: "a.b[1]", want: `{"a":{"b":[1,3]}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Delete(tt.json, tt.path)
			if tt.wantErr {
				if err == nil {
					t.Error("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			assertJSONEqual(t, tt.want, result)
		})
	}
}

// --- Recursive processor: array slice with delete ---

func TestRecursiveArraySliceDelete(t *testing.T) {
	tests := []struct {
		name    string
		json    string
		path    string
		want    string
		wantErr bool
	}{
		{name: "delete slice range", json: `{"arr":[1,2,3,4,5]}`, path: "arr[1:3]", want: `{"arr":[1,4,5]}`},
		{name: "delete slice with step", json: `{"arr":[1,2,3,4,5]}`, path: "arr[0:5:2]", want: `{"arr":[2,4]}`},
		{name: "delete all elements via slice", json: `{"arr":[1,2,3]}`, path: "arr[0:3]", want: `{"arr":[]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Delete(tt.json, tt.path)
			if tt.wantErr {
				if err == nil {
					t.Error("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			assertJSONEqual(t, tt.want, result)
		})
	}
}

// --- Wildcard/extract/slice: tested in recursive_test.go and operation_test.go ---

// --- PreParse and Release: covered by TestProcessor_PreParse (core_test.go);
// its double-Release() no-panic guard is being folded there by the core_test
// owner in the FIX-001 consolidation. ---

// ============================================================================
// operation_set.go: extraction-set paths (low coverage)
// Confirmed behaviors probed via the public Set API; the array auto-extension
// rows are covered in operation_test.go.
// ============================================================================

// TestSetExtraction exercises the extraction-Set code paths
// (setValueForExtract, setValueForArrayExtract, setValueForArrayExtractFlat,
// navigateToExtraction) via {field} extraction syntax on objects and arrays.
func TestSetExtraction(t *testing.T) {
	t.Run("extract set on single object", func(t *testing.T) {
		result, err := Set(`{"u":{}}`, "u{name}", "x")
		if err != nil {
			t.Fatalf("Set failed: %v", err)
		}
		assertJSONEqual(t, `{"u":{"name":"x"}}`, result)
	})

	t.Run("extract set on array of objects", func(t *testing.T) {
		result, err := Set(`{"us":[{"a":1},{"a":2}]}`, "us{a}", 99)
		if err != nil {
			t.Fatalf("Set failed: %v", err)
		}
		assertJSONEqual(t, `{"us":[{"a":99},{"a":99}]}`, result)
	})

	t.Run("flat extract set", func(t *testing.T) {
		result, err := Set(`{"us":[{"t":[1]},{"t":[2]}]}`, "us{flat:t}", 99)
		if err != nil {
			t.Fatalf("Set failed: %v", err)
		}
		assertJSONEqual(t, `{"us":[{"t":99},{"t":99}]}`, result)
	})
}

// ============================================================================
// operation_array.go: multi-field / post-extraction Get paths (low coverage)
// ============================================================================

func TestGetExtraction(t *testing.T) {
	t.Run("extract then slice", func(t *testing.T) {
		got, err := Get(`{"us":[{"id":1},{"id":2},{"id":3}]}`, "us{id}[0:2]")
		if err != nil {
			t.Fatalf("Get failed: %v", err)
		}
		arr, ok := got.([]any)
		if !ok {
			t.Fatalf("expected []any, got %T (%v)", got, got)
		}
		if len(arr) != 2 || arr[0] != 1.0 || arr[1] != 2.0 {
			t.Errorf("extract-then-slice = %v, want [1 2]", got)
		}
	})

	t.Run("multi-field extract on object", func(t *testing.T) {
		got, err := Get(`{"u":{"id":1,"name":"n","email":"e"}}`, "u{id,name,email}")
		if err != nil {
			t.Fatalf("Get failed: %v", err)
		}
		m, ok := got.(map[string]any)
		if !ok {
			t.Fatalf("expected map, got %T (%v)", got, got)
		}
		if m["id"] != 1.0 || m["name"] != "n" || m["email"] != "e" {
			t.Errorf("multi-field extract = %v, want id/name/email", got)
		}
	})

	t.Run("extract on array yields array of maps", func(t *testing.T) {
		got, err := Get(`{"us":[{"id":1,"name":"a"},{"id":2,"name":"b"}]}`, "us{id,name}")
		if err != nil {
			t.Fatalf("Get failed: %v", err)
		}
		arr, ok := got.([]any)
		if !ok || len(arr) != 2 {
			t.Fatalf("expected 2-element []any, got %T (%v)", got, got)
		}
		first, ok := arr[0].(map[string]any)
		if !ok || first["id"] != 1.0 || first["name"] != "a" {
			t.Errorf("first extracted map = %v, want id=1 name=a", arr[0])
		}
	})
}

// ============================================================================
// White-box coverage of operation_set.go / operation_array.go handlers that
// the PUBLIC Get/Set API bypasses.
//
// The library ships TWO parallel path engines: path.go + operation_*.go, and
// recursive.go. The public Get/Set default to recursive.go, so the
// extraction handlers in operation_set.go (setValueForExtract family) and
// operation_array.go (handleMultiFieldExtraction, handleStructAccess) are
// never reached through the public API. They are pure handler functions, so
// calling them directly — exactly as core_test.go does for handleExtraction —
// is the only way to cover them.
// ============================================================================

func TestSetExtractHandlers(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	t.Run("setValueForExtract on object", func(t *testing.T) {
		obj := map[string]any{"a": 1}
		seg := internal.PathSegment{Type: internal.ExtractSegment, Key: "name"}
		if err := p.setValueForExtract(obj, seg, "x", true); err != nil {
			t.Fatalf("setValueForExtract: %v", err)
		}
		if obj["name"] != "x" {
			t.Errorf("field not set: %v", obj)
		}
	})

	t.Run("setValueForExtract on array (non-flat)", func(t *testing.T) {
		arr := []any{map[string]any{"a": 1}, "notmap"}
		seg := internal.PathSegment{Type: internal.ExtractSegment, Key: "k"}
		if err := p.setValueForExtract(arr, seg, 9, true); err != nil {
			t.Fatalf("setValueForExtract: %v", err)
		}
		// both elements now carry k=9; the non-map element is promoted to a map
		first, ok := arr[0].(map[string]any)
		if !ok || first["k"] != 9 {
			t.Errorf("first element not set: %v", arr[0])
		}
		second, ok := arr[1].(map[string]any)
		if !ok || second["k"] != 9 {
			t.Errorf("second element not promoted: %v", arr[1])
		}
	})

	t.Run("setValueForExtract on array (flat)", func(t *testing.T) {
		arr := []any{map[string]any{"tags": []any{"a"}}}
		seg := internal.PathSegment{Type: internal.ExtractSegment, Key: "tags", Flags: internal.FlagIsFlat}
		if err := p.setValueForExtract(arr, seg, "b", true); err != nil {
			t.Fatalf("setValueForExtract flat: %v", err)
		}
		got := arr[0].(map[string]any)["tags"].([]any)
		if len(got) != 2 || got[0] != "a" || got[1] != "b" {
			t.Errorf("flat extract set failed: %v", got)
		}
	})

	t.Run("setValueForExtract rejects non-container", func(t *testing.T) {
		seg := internal.PathSegment{Type: internal.ExtractSegment, Key: "name"}
		if err := p.setValueForExtract(42, seg, "x", true); err == nil {
			t.Error("expected error for extraction set on a number")
		}
	})

	t.Run("setValueForExtract rejects empty key", func(t *testing.T) {
		seg := internal.PathSegment{Type: internal.ExtractSegment, Key: ""}
		if err := p.setValueForExtract(map[string]any{}, seg, "x", true); err == nil {
			t.Error("expected error for empty extraction key")
		}
	})

	t.Run("navigateToExtraction on array returns current", func(t *testing.T) {
		arr := []any{1, 2}
		seg := internal.PathSegment{Type: internal.ExtractSegment, Key: "a"}
		got, err := p.navigateToExtraction(arr, seg, true, nil, 0)
		if err != nil {
			t.Fatalf("navigateToExtraction: %v", err)
		}
		// Array extraction is delegated to distributed operations: the current
		// array is returned unchanged (slices are not comparable, so check by
		// identity of contents).
		out, ok := got.([]any)
		if !ok || len(out) != 2 || out[0] != 1 || out[1] != 2 {
			t.Errorf("array navigation should return current unchanged, got %v", got)
		}
	})

	t.Run("navigateToExtraction on missing field with createPaths", func(t *testing.T) {
		obj := map[string]any{}
		segs := []internal.PathSegment{{Type: internal.ExtractSegment, Key: "name"}}
		// currentIndex is the last segment => createContainerForNextSegment
		// returns nil (the slot will be filled by the caller's value).
		got, err := p.navigateToExtraction(obj, segs[0], true, segs, 0)
		if err != nil {
			t.Fatalf("navigateToExtraction: %v", err)
		}
		if got != nil {
			t.Errorf("last-segment container should be nil, got %v", got)
		}
		if _, ok := obj["name"]; !ok {
			t.Errorf("missing field should be created: %v", obj)
		}
	})

	t.Run("navigateToExtraction missing field without createPaths errors", func(t *testing.T) {
		seg := internal.PathSegment{Type: internal.ExtractSegment, Key: "nope"}
		if _, err := p.navigateToExtraction(map[string]any{}, seg, false, nil, 0); err == nil {
			t.Error("expected error for missing field without createPaths")
		}
	})
}

// TestArrayExtractHandlers directly exercises operation_array.go's
// multi-field extraction and struct-access handlers (bypassed by the public
// recursive engine).
func TestArrayExtractHandlers(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	t.Run("handleMultiFieldExtraction on object", func(t *testing.T) {
		data := map[string]any{"id": 1, "name": "n", "extra": "x"}
		got, err := p.handleMultiFieldExtraction(data, "id,name", false)
		if err != nil {
			t.Fatalf("handleMultiFieldExtraction: %v", err)
		}
		m, ok := got.(map[string]any)
		if !ok {
			t.Fatalf("expected map, got %T (%v)", got, got)
		}
		if m["id"] != 1 || m["name"] != "n" {
			t.Errorf("multi-field object extract = %v", got)
		}
		if _, ok := m["extra"]; ok {
			t.Errorf("unrequested field leaked into result: %v", m)
		}
	})

	t.Run("handleMultiFieldExtraction on array (flat and non-flat)", func(t *testing.T) {
		data := []any{
			map[string]any{"id": 1, "name": "a"},
			map[string]any{"id": 2, "name": "b"},
		}
		// Non-flat: each item becomes a sub-map.
		got, err := p.handleMultiFieldExtraction(data, "id,name", false)
		if err != nil {
			t.Fatalf("handleMultiFieldExtraction: %v", err)
		}
		if arr, ok := got.([]any); !ok || len(arr) != 2 {
			t.Errorf("non-flat array extract = %v", got)
		}
		// Flat flag exercises the flattenValue branch for completeness.
		if _, err := p.handleMultiFieldExtraction(data, "id,name", true); err != nil {
			t.Fatalf("handleMultiFieldExtraction flat: %v", err)
		}
	})

	t.Run("handleStructAccess direct, case-insensitive, nil, pointer", func(t *testing.T) {
		type sample struct {
			Name string
			Age  int
		}
		s := sample{Name: "x", Age: 5}

		if v := p.handleStructAccess(s, "Name"); v != "x" {
			t.Errorf("direct field = %v, want x", v)
		}
		if v := p.handleStructAccess(s, "age"); v != 5 {
			t.Errorf("case-insensitive field = %v, want 5", v)
		}
		if v := p.handleStructAccess(s, "missing"); v != nil {
			t.Errorf("missing field = %v, want nil", v)
		}
		if v := p.handleStructAccess(nil, "x"); v != nil {
			t.Errorf("nil data = %v, want nil", v)
		}
		if v := p.handleStructAccess(42, "x"); v != nil {
			t.Errorf("non-struct = %v, want nil", v)
		}
		if v := p.handleStructAccess((*sample)(nil), "x"); v != nil {
			t.Errorf("nil pointer = %v, want nil", v)
		}
		if v := p.handleStructAccess(&sample{Name: "p"}, "Name"); v != "p" {
			t.Errorf("non-nil pointer field = %v, want p", v)
		}
	})
}

// ============================================================================
// Number.UnmarshalJSON kind errors (folded from coverage_gaps_test.go in the FIX-001 consolidation)
// ============================================================================
// -----------------------------------------------------------------------------
// Number.UnmarshalJSON / jsonKindOfLiteral (encoding.go)
// -----------------------------------------------------------------------------

// TestDeleteFastPathErrorBranches covers the fast-path error branches of
// Delete (invalid JSON, missing key), reached only when caching is disabled —
// the default config enables the cache, so these branches (and the
// newOperationPathError context they build) were never exercised.
func TestDeleteFastPathErrorBranches(t *testing.T) {
	cfg := DefaultConfig()
	cfg.EnableCache = false
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New(cfg) error: %v", err)
	}
	defer p.Close()

	if _, err := p.Delete(`{invalid`, "key"); err == nil {
		t.Error("Delete on invalid JSON should fail")
	} else if !errors.Is(err, ErrInvalidJSON) {
		t.Errorf("Delete on invalid JSON: want ErrInvalidJSON, got %v", err)
	}

	if _, err := p.Delete(`{"a":1}`, "missing"); err == nil {
		t.Error("Delete of a missing key should fail")
	} else if !errors.Is(err, ErrPathNotFound) {
		t.Errorf("Delete of a missing key: want ErrPathNotFound, got %v", err)
	}
}

// ============================================================================
// Table-driven coverage tests for core functions with 0% or low coverage.
// Target: core ≥ 90%, utils ≥ 80%
// ============================================================================

// --- parseSurrogatePair (encoding.go:656, 0% coverage) ---
// Tested indirectly via Decode with strings containing surrogate pairs.

// TestTruncateString covers all three branches of the ellipsis truncater.
func TestTruncateString(t *testing.T) {
	cases := []struct {
		s      string
		maxLen int
		want   string
	}{
		{"hello", 10, "hello"}, // under limit
		{"hello", 5, "hello"},  // exactly at limit
		{"abcdef", 3, "abc"},   // maxLen <= 3: hard cut
		{"abcdef", 2, "ab"},
		{"abcdefgh", 6, "abc..."}, // room for ellipsis
		{"abcdefgh", 0, ""},
	}
	for _, tc := range cases {
		if got := truncateString(tc.s, tc.maxLen); got != tc.want {
			t.Errorf("truncateString(%q, %d) = %q, want %q", tc.s, tc.maxLen, got, tc.want)
		}
	}
}

// TestProcessorValuesEqual tests valuesEqual via Processor schema validation
func TestProcessorValuesEqual(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	defer processor.Close()

	tests := []struct {
		name string
		a, b any
		want bool
	}{
		{"BothNil", nil, nil, true},
		{"NilVsNonNil", nil, 42, false},
		{"NonNilVsNil", 42, nil, false},
		{"SameInt", 42, 42, true},
		{"DifferentInt", 42, 43, false},
		{"SameString", "hello", "hello", true},
		{"DifferentString", "hello", "world", false},
		{"IntVsInt64", 42, int64(42), true},
		{"IntVsFloat64", 42, float64(42), true},
		{"Float64VsInt", float64(42), 42, true},
		{"IntVsFloat32", 42, float32(42), true},
		{"IntVsInt32", 42, int32(42), true},
		{"Float64VsFloat32", float64(3), float32(3), true},
		{"DifferentFloat", 3.14, 2.71, false},
		{"SameBool", true, true, true},
		{"DifferentBool", true, false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := processor.valuesEqual(tt.a, tt.b)
			if got != tt.want {
				t.Errorf("valuesEqual(%v (%T), %v (%T)) = %v, want %v",
					tt.a, tt.a, tt.b, tt.b, got, tt.want)
			}
		})
	}
}
