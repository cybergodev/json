package json

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// TestFloatEncoding_MatchesStdlib is a golden test for [D-002] C1: this package's
// float formatting must match encoding/json byte-for-byte, including the 1e21
// threshold (scientific notation) and the very-small (<1e-6) scientific form.
// Previously the fast encoder used 'f' unconditionally, emitting a 22-digit
// decimal for 1e21; the custom encoder used 'g' (uppercase E). Both now route
// through internal.AppendJSONFloat which mirrors stdlib's floatEncoder.
func TestFloatEncoding_MatchesStdlib(t *testing.T) {
	values := []float64{
		0, 1, -1, 100, -100,
		0.5, -0.5, 3.141592653589793,
		1e6, 1e15, 1e18, 1e20, // 'f' range
		1e21, 1e22, 6.022e23, // 'e' range (>= 1e21)
		1e-6, 1e-7, 9e-7, 1e-10, 1.5e-300, // 'e' range (< 1e-6)
		123456789.123456789,
		math.Copysign(0, -1), // negative zero -> "-0"
	}
	for _, v := range values {
		got, err := Marshal(v)
		if err != nil {
			t.Errorf("Marshal(%v) error: %v", v, err)
			continue
		}
		want, _ := json.Marshal(v)
		if string(got) != string(want) {
			t.Errorf("Marshal(%v) = %q, stdlib = %q (mismatch)", v, got, want)
		}
	}
	// float32 through the fast path as well.
	for _, v := range []float32{1e6, 1e21, 1e-7, 3.14} {
		got, err := Marshal(v)
		if err != nil {
			t.Errorf("Marshal(float32 %v) error: %v", v, err)
			continue
		}
		want, _ := json.Marshal(v)
		if string(got) != string(want) {
			t.Errorf("Marshal(float32 %v) = %q, stdlib = %q (mismatch)", v, got, want)
		}
	}
}

// TestEncodingAdvanced tests advanced encoding features
func TestEncodingAdvanced(t *testing.T) {
	helper := newTestHelper(t)

	t.Run("EncodeWithConfig", func(t *testing.T) {
		processor, _ := New(DefaultConfig())
		defer processor.Close()

		type User struct {
			Name    string   `json:"name"`
			Age     int      `json:"age"`
			Tags    []string `json:"tags,omitempty"`
			Active  bool     `json:"active"`
			Balance float64  `json:"balance"`
		}

		user := User{
			Name:    "John Doe",
			Age:     30,
			Tags:    []string{"developer", "golang"},
			Active:  true,
			Balance: 1234.56,
		}

		t.Run("PrettyEncoding", func(t *testing.T) {
			config := DefaultConfig()
			config.Pretty = true
			config.Indent = "  "

			result, err := processor.EncodeWithConfig(user, config)
			helper.AssertNoError(err)
			helper.AssertTrue(strings.Contains(result, "\n"))
			helper.AssertTrue(strings.Contains(result, "  "))
		})

		t.Run("CompactEncoding", func(t *testing.T) {
			config := DefaultConfig()
			config.Pretty = false

			result, err := processor.EncodeWithConfig(user, config)
			helper.AssertNoError(err)
			helper.AssertFalse(strings.Contains(result, "\n"))
		})

		t.Run("SortKeys", func(t *testing.T) {
			config := DefaultConfig()
			config.SortKeys = true

			result, err := processor.EncodeWithConfig(user, config)
			helper.AssertNoError(err)

			// Check that keys are in alphabetical order
			namePos := strings.Index(result, "\"name\"")
			agePos := strings.Index(result, "\"age\"")

			helper.AssertTrue(namePos > 0 && agePos > 0)
			// "age" should come before "name" alphabetically
			helper.AssertTrue(agePos < namePos)
		})

		t.Run("OmitEmpty", func(t *testing.T) {
			type Config struct {
				Host     string `json:"host"`
				Port     int    `json:"port"`
				Username string `json:"username,omitempty"`
				Password string `json:"password,omitempty"`
			}

			config := Config{
				Host: "localhost",
				Port: 8080,
			}

			encodeConfig := DefaultConfig()
			encodeConfig.Pretty = true

			result, err := processor.EncodeWithConfig(config, encodeConfig)
			helper.AssertNoError(err)

			// Empty fields with omitempty tag should be omitted
			helper.AssertFalse(strings.Contains(result, "\"username\""))
			helper.AssertFalse(strings.Contains(result, "\"password\""))
			helper.AssertTrue(strings.Contains(result, "\"host\""))
		})

		t.Run("FloatPrecision", func(t *testing.T) {
			type Data struct {
				Value float64 `json:"value"`
			}

			data := Data{Value: 3.141592653589793}

			t.Run("Precision2", func(t *testing.T) {
				config := DefaultConfig()
				config.FloatPrecision = 2

				result, err := processor.EncodeWithConfig(data, config)
				helper.AssertNoError(err)
				// 3.141592653589793 rounds to 3.14 at precision 2.
				helper.AssertEqual(`{"value":3.14}`, result)
			})

			t.Run("Precision4", func(t *testing.T) {
				config := DefaultConfig()
				config.FloatPrecision = 4

				result, err := processor.EncodeWithConfig(data, config)
				helper.AssertNoError(err)
				// 3.141592653589793 rounds to 3.1416 at precision 4 — pinned
				// exactly so a regression to truncation ("3.1415") or to a
				// full-precision pass-through cannot slip through a substring check.
				helper.AssertEqual(`{"value":3.1416}`, result)
			})
		})

		t.Run("FloatTruncate", func(t *testing.T) {
			type Data struct {
				Value float64 `json:"value"`
			}

			tests := []struct {
				name           string
				value          float64
				precision      int
				truncate       bool
				expectedSubstr string
			}{
				{"TruncateVsRound_Pi_Truncate", 3.141592653589793, 4, true, "3.1415"},
				{"TruncateVsRound_Pi_Round", 3.141592653589793, 4, false, "3.1416"},
				{"Truncate_Precision2", 3.149, 2, true, "3.14"},
				{"Truncate_NegativeNumber", -3.141592653589793, 4, true, "-3.1415"},
				{"Truncate_Precision0", 3.999, 0, true, ":3"},
				{"Truncate_SmallNumber", 0.123456789, 3, true, "0.123"},
				{"Truncate_LargePrecision", 1.5, 5, true, "1.50000"},
				{"Truncate_IntegerValue", 42.0, 3, true, "42.000"},
				{"Truncate_VerySmallNumber", 0.00000123456, 8, true, "0.00000123"},
			}

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					data := Data{Value: tt.value}
					config := DefaultConfig()
					config.FloatPrecision = tt.precision
					config.FloatTruncate = tt.truncate

					result, err := processor.EncodeWithConfig(data, config)
					helper.AssertNoError(err)
					helper.AssertTrue(strings.Contains(result, tt.expectedSubstr),
						"Expected %q in result, got %q", tt.expectedSubstr, result)
				})
			}
		})
	})

	t.Run("HTMLEscaping", func(t *testing.T) {
		processor, _ := New(DefaultConfig())
		defer processor.Close()

		type Data struct {
			HTML string `json:"html"`
		}

		data := Data{HTML: `<script>alert("XSS")</script>`}

		t.Run("EscapeHTML", func(t *testing.T) {
			config := DefaultConfig()
			config.EscapeHTML = true

			result, err := processor.EncodeWithConfig(data, config)
			helper.AssertNoError(err)

			// Should be escaped as unicode
			helper.AssertTrue(strings.Contains(result, "\\u003c"))
		})

		t.Run("NoEscapeHTML", func(t *testing.T) {
			config := DefaultConfig()
			config.EscapeHTML = false

			result, err := processor.EncodeWithConfig(data, config)
			helper.AssertNoError(err)
			helper.AssertTrue(strings.Contains(result, "<script>"))
			helper.AssertFalse(strings.Contains(result, "\\u003c"))
		})
	})

	t.Run("UnicodeEscaping", func(t *testing.T) {
		processor, _ := New(DefaultConfig())
		defer processor.Close()

		type Data struct {
			Text string `json:"text"`
		}

		data := Data{Text: "Hello 世界 🌍"}

		t.Run("EscapeUnicode", func(t *testing.T) {
			config := DefaultConfig()
			config.EscapeUnicode = true

			result, err := processor.EncodeWithConfig(data, config)
			helper.AssertNoError(err)
			// Non-ASCII must not survive as raw UTF-8.
			helper.AssertFalse(strings.Contains(result, "世界"))
		})

		t.Run("NoEscapeUnicode", func(t *testing.T) {
			config := DefaultConfig()
			config.EscapeUnicode = false

			result, err := processor.EncodeWithConfig(data, config)
			helper.AssertNoError(err)

			// Unicode should be preserved
			helper.AssertTrue(strings.Contains(result, "世界"))
		})
	})

	t.Run("IncludeNulls", func(t *testing.T) {
		processor, _ := New(DefaultConfig())
		defer processor.Close()

		type Data struct {
			Name  string `json:"name"`
			Email string `json:"email"`
			Extra any    `json:"extra"`
		}

		data := Data{
			Name:  "John",
			Extra: nil,
		}

		t.Run("IncludeNullsTrue", func(t *testing.T) {
			config := DefaultConfig()
			config.IncludeNulls = true
			config.Pretty = true

			result, err := processor.EncodeWithConfig(data, config)
			helper.AssertNoError(err)
			helper.AssertTrue(strings.Contains(result, "\"name\""))
			// Nil any field must be emitted as an explicit null.
			helper.AssertTrue(strings.Contains(result, `"extra": null`))
		})

		t.Run("IncludeNullsFalse", func(t *testing.T) {
			config := DefaultConfig()
			config.IncludeNulls = false
			config.Pretty = true

			result, err := processor.EncodeWithConfig(data, config)
			helper.AssertNoError(err)
			helper.AssertTrue(strings.Contains(result, "\"name\""))
			// Nil any field must be omitted; empty strings are unaffected.
			helper.AssertFalse(strings.Contains(result, "\"extra\""))
			helper.AssertTrue(strings.Contains(result, `"email": ""`))
		})
	})
}

// TestEncodeTime_RFC3339 pins time.Time encoding as an RFC3339 JSON string
// (the former TestEncodingTypes "Time" subtest; the BasicTypes and
// ComplexTypes rows moved into the merged TestEncodeValueTypes table).
func TestEncodeTime_RFC3339(t *testing.T) {
	helper := newTestHelper(t)

	processor, _ := New(DefaultConfig())
	defer processor.Close()

	now := time.Now()

	result, err := processor.EncodeWithConfig(now, DefaultConfig())
	helper.AssertNoError(err)

	// Should be RFC3339 format
	parsed := &time.Time{}
	err = json.Unmarshal([]byte(result), parsed)
	helper.AssertNoError(err)
}

// TestEncodingStreams tests stream encoding
func TestEncodingStreams(t *testing.T) {
	helper := newTestHelper(t)

	processor, _ := New(DefaultConfig())
	defer processor.Close()

	t.Run("EncodeStream", func(t *testing.T) {
		data := []interface{}{
			map[string]interface{}{"id": 1, "name": "Item 1"},
			map[string]interface{}{"id": 2, "name": "Item 2"},
			map[string]interface{}{"id": 3, "name": "Item 3"},
		}

		t.Run("Pretty", func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Pretty = true
			result, err := processor.EncodeStream(data, cfg)
			helper.AssertNoError(err)
			helper.AssertTrue(strings.Contains(result, "\n"))
		})

		t.Run("Compact", func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Pretty = false
			result, err := processor.EncodeStream(data, cfg)
			helper.AssertNoError(err)
			helper.AssertFalse(strings.Contains(result, "\n"))
			// The stream wrapper is a JSON array around the values.
			helper.AssertTrue(strings.HasPrefix(result, "[") && strings.HasSuffix(result, "]"),
				"expected array wrapper, got %q", result)
		})
	})

	t.Run("EncodeBatch", func(t *testing.T) {
		pairs := map[string]interface{}{
			"name":   "Alice",
			"age":    30,
			"email":  "alice@example.com",
			"active": true,
		}

		cfg := DefaultConfig()
		cfg.Pretty = true
		result, err := processor.EncodeBatch(pairs, cfg)
		helper.AssertNoError(err)

		// Should contain all keys
		for key := range pairs {
			helper.AssertTrue(strings.Contains(result, "\""+key+"\""))
		}
	})

	t.Run("EncodeFields", func(t *testing.T) {
		type User struct {
			ID       int    `json:"id"`
			Name     string `json:"name"`
			Email    string `json:"email"`
			Password string `json:"password"`
		}

		user := User{
			ID:       1,
			Name:     "Alice",
			Email:    "alice@example.com",
			Password: "secret",
		}

		// Only encode specific fields
		fields := []string{"id", "name"}

		cfg := DefaultConfig()
		cfg.Pretty = true
		result, err := processor.EncodeFields(user, fields, cfg)
		helper.AssertNoError(err)

		helper.AssertTrue(strings.Contains(result, "\"id\""))
		helper.AssertTrue(strings.Contains(result, "\"name\""))
		helper.AssertFalse(strings.Contains(result, "\"email\""))
		helper.AssertFalse(strings.Contains(result, "\"password\""))
	})
}

// TestEncodingErrors pins encoding error conditions as table rows: each row
// builds its own processor so the closed-processor row cannot poison the
// others with ErrProcessorClosed.
func TestEncodingErrors(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "ClosedProcessor",
			run: func(t *testing.T) {
				p, err := New(DefaultConfig())
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				p.Close()

				if _, err = p.EncodeWithConfig(map[string]string{"key": "value"}, DefaultConfig()); err == nil {
					t.Error("EncodeWithConfig on a closed processor must fail")
				}
			},
		},
		{
			name: "DepthLimit",
			run: func(t *testing.T) {
				p, err := New(DefaultConfig())
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()

				cfg := DefaultConfig()
				cfg.MaxDepth = 2

				deepData := map[string]interface{}{
					"level1": map[string]interface{}{
						"level2": map[string]interface{}{
							"level3": "too deep",
						},
					},
				}

				if _, err = p.EncodeWithConfig(deepData, cfg); err == nil {
					t.Error("EncodeWithConfig beyond MaxDepth must fail")
				}
			},
		},
		{
			name: "InvalidType",
			run: func(t *testing.T) {
				p, err := New(DefaultConfig())
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()

				// A channel is not a JSON-representable type.
				ch := make(chan int)
				defer close(ch)

				if _, err = p.EncodeWithConfig(ch, DefaultConfig()); err == nil {
					t.Error("EncodeWithConfig of a channel must fail")
				}
			},
		},
		{
			name: "DecodeIntoNonPointer",
			run: func(t *testing.T) {
				dec := NewDecoder(strings.NewReader(`{"key": "value"}`))
				var target map[string]any
				// Decode requires a non-nil pointer target; passing the value
				// itself must surface InvalidUnmarshalError, not corrupt memory.
				err := dec.Decode(target)
				if err == nil {
					t.Fatal("Decode into a non-pointer must fail")
				}
				if !strings.Contains(err.Error(), "non-pointer") {
					t.Errorf("expected InvalidUnmarshalError non-pointer message, got %v", err)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

// TestEncodeDecodeIntegration tests encode/decode integration
func TestEncodeDecodeIntegration(t *testing.T) {
	helper := newTestHelper(t)

	processor, _ := New(DefaultConfig())
	defer processor.Close()

	t.Run("FullCycle", func(t *testing.T) {
		type User struct {
			ID        int       `json:"id"`
			Name      string    `json:"name"`
			Email     string    `json:"email"`
			Tags      []string  `json:"tags"`
			Active    bool      `json:"active"`
			Balance   float64   `json:"balance"`
			CreatedAt time.Time `json:"created_at"`
		}

		original := User{
			ID:        1,
			Name:      "John Doe",
			Email:     "john@example.com",
			Tags:      []string{"developer", "golang"},
			Active:    true,
			Balance:   1234.56,
			CreatedAt: time.Now(),
		}

		// Encode
		encoded, err := processor.EncodeWithConfig(original, DefaultConfig())
		helper.AssertNoError(err)

		// Decode
		var decoded User
		err = processor.Unmarshal([]byte(encoded), &decoded)
		helper.AssertNoError(err)

		// Verify
		helper.AssertEqual(original.ID, decoded.ID)
		helper.AssertEqual(original.Name, decoded.Name)
		helper.AssertEqual(original.Email, decoded.Email)
		helper.AssertEqual(original.Active, decoded.Active)
		helper.AssertEqual(original.Balance, decoded.Balance)
		helper.AssertEqual(len(original.Tags), len(decoded.Tags))

		// Compatibility cross-check (folded from TestEncodingCompatibility
		// MarshalUnmarshal): stdlib json.Unmarshal must decode our output
		// into an equivalent value.
		var stdlibDecoded User
		if err := json.Unmarshal([]byte(encoded), &stdlibDecoded); err != nil {
			t.Fatalf("stdlib Unmarshal of our output: %v", err)
		}
		helper.AssertEqual(original.Name, stdlibDecoded.Name)
		helper.AssertEqual(original.Email, stdlibDecoded.Email)
		helper.AssertEqual(original.Active, stdlibDecoded.Active)
	})

	t.Run("MapRoundTrip", func(t *testing.T) {
		// Folded from TestEncodingCompatibility RoundTrip.
		data := map[string]interface{}{
			"string": "value",
			"number": 42,
			"float":  3.14,
			"bool":   true,
			"null":   nil,
			"array":  []interface{}{1, 2, 3},
			"object": map[string]interface{}{"nested": "value"},
		}

		encoded, err := processor.EncodeWithConfig(data, DefaultConfig())
		helper.AssertNoError(err)

		var decoded map[string]interface{}
		err = processor.Unmarshal([]byte(encoded), &decoded)
		helper.AssertNoError(err)

		helper.AssertEqual(data["string"], decoded["string"])
		helper.AssertEqual(data["bool"], decoded["bool"])
		helper.AssertNil(decoded["null"])
	})

	t.Run("BufferOperations", func(t *testing.T) {
		data := map[string]interface{}{
			"message": "Hello, World!",
			"count":   42,
		}

		// Encode to buffer using Marshal
		jsonBytes, err := processor.Marshal(data)
		helper.AssertNoError(err)

		var buf bytes.Buffer
		_, err = buf.Write(jsonBytes)
		helper.AssertNoError(err)

		// Decode from buffer using Unmarshal
		var decoded map[string]interface{}
		err = processor.Unmarshal(buf.Bytes(), &decoded)
		helper.AssertNoError(err)

		helper.AssertEqual(data["message"], decoded["message"])
		// JSON numbers decode to float64 in interface{} maps
		helper.AssertEqual(float64(42), decoded["count"])
	})
}

// ============================================================================
// SCHEMA VALIDATION TESTS
// ============================================================================

// TestProcessorValidateSchema tests Processor.ValidateSchema method
func TestProcessorValidateSchema(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	tests := []struct {
		name        string
		jsonStr     string
		schema      *Schema
		wantCallErr bool // ValidateSchema itself must return a non-nil error (nil schema / invalid JSON)
		wantErrs    bool // validation must report at least one violation
	}{
		{
			name:    "valid object with schema",
			jsonStr: `{"name": "Alice", "age": 30}`,
			schema: &Schema{
				Type:     "object",
				Required: []string{"name"},
				Properties: map[string]*Schema{
					"name": {Type: "string"},
					"age":  {Type: "number"},
				},
			},
		},
		{
			name:     "missing required field",
			jsonStr:  `{"age": 30}`,
			schema:   &Schema{Type: "object", Required: []string{"name"}},
			wantErrs: true,
		},
		{
			name:    "type mismatch",
			jsonStr: `{"name": 123}`,
			schema: &Schema{
				Type:       "object",
				Properties: map[string]*Schema{"name": {Type: "string"}},
			},
			wantErrs: true,
		},
		{
			name:        "nil schema returns error",
			jsonStr:     `{"name": "Alice"}`,
			schema:      nil,
			wantCallErr: true,
		},
		{
			name:        "invalid JSON returns error",
			jsonStr:     `{invalid}`,
			schema:      &Schema{Type: "object"},
			wantCallErr: true,
		},
		{
			name:    "array validation",
			jsonStr: `[1, 2, 3]`,
			schema: &Schema{
				Type:     "array",
				MinItems: 2,
				MaxItems: 5,
				Items:    &Schema{Type: "number"},
			},
		},
		{
			name:     "array min items violation",
			jsonStr:  `[1]`,
			schema:   &Schema{Type: "array", MinItems: 2, hasMinItems: true},
			wantErrs: true,
		},
		{
			name:     "array max items violation",
			jsonStr:  `[1, 2, 3, 4, 5]`,
			schema:   &Schema{Type: "array", MaxItems: 3, hasMaxItems: true},
			wantErrs: true,
		},
		{
			name:    "string validation",
			jsonStr: `"hello"`,
			schema: &Schema{
				Type:      "string",
				MinLength: 1,
				MaxLength: 10,
			},
		},
		{
			name:    "string pattern validation",
			jsonStr: `"test@example.com"`,
			schema: &Schema{
				Type:    "string",
				Pattern: `^[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}$`,
			},
		},
		{
			name:    "number validation",
			jsonStr: `50`,
			schema: &Schema{
				Type:    "number",
				Minimum: 0,
				Maximum: 100,
			},
		},
		{
			name:    "enum validation",
			jsonStr: `"red"`,
			schema: &Schema{
				Type: "string",
				Enum: []any{"red", "green", "blue"},
			},
		},
		{
			name:    "enum validation failure",
			jsonStr: `"yellow"`,
			schema: &Schema{
				Type: "string",
				Enum: []any{"red", "green", "blue"},
			},
			wantErrs: true,
		},
		{
			name:    "const validation",
			jsonStr: `"fixed"`,
			schema: &Schema{
				Type:  "string",
				Const: "fixed",
			},
		},
		{
			name:    "const validation failure",
			jsonStr: `"other"`,
			schema: &Schema{
				Type:  "string",
				Const: "fixed",
			},
			wantErrs: true,
		},
		{
			name:    "boolean type validation",
			jsonStr: `true`,
			schema:  &Schema{Type: "boolean"},
		},
		{
			name:    "null type validation",
			jsonStr: `null`,
			schema:  &Schema{Type: "null"},
		},
		{
			name:    "unique items validation",
			jsonStr: `[1, 2, 3, 4, 5]`,
			schema:  &Schema{Type: "array", UniqueItems: true},
		},
		{
			name:     "unique items validation failure",
			jsonStr:  `[1, 2, 3, 2, 5]`,
			schema:   &Schema{Type: "array", UniqueItems: true},
			wantErrs: true,
		},
		{
			name:    "additional properties not allowed",
			jsonStr: `{"name": "Alice", "extra": "value"}`,
			schema: &Schema{
				Type:                 "object",
				AdditionalProperties: false,
				Properties: map[string]*Schema{
					"name": {Type: "string"},
				},
			},
			wantErrs: true,
		},
		{
			name:    "nested object validation",
			jsonStr: `{"user": {"name": "Alice", "age": 30}}`,
			schema: &Schema{
				Type: "object",
				Properties: map[string]*Schema{
					"user": {
						Type: "object",
						Properties: map[string]*Schema{
							"name": {Type: "string"},
							"age":  {Type: "number"},
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errors, err := processor.ValidateSchema(tt.jsonStr, tt.schema)
			if tt.wantCallErr {
				if err == nil {
					t.Error("ValidateSchema should return an error for this input")
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateSchema error: %v", err)
			}
			if tt.wantErrs && len(errors) == 0 {
				t.Error("ValidateSchema should report violations, got none")
			}
			if !tt.wantErrs && len(errors) != 0 {
				t.Errorf("ValidateSchema should have no errors, got: %v", errors)
			}
		})
	}
}

// ============================================================================
// Additional encoding coverage tests
// ============================================================================

// TestEncoding_ParseBooleanAndNull was removed in the FIX-001 consolidation:
// its boolean/null Token() rows (including the trx/nulx error rows) are folded
// into the merged decoder-literal table kept in coverage_test.go.

// TestEncoding_ParseStringEscapes tests parseString escape sequence handling
func TestEncoding_ParseStringEscapes(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"backspace", `"a\bc"`, "a\bc"},
		{"formfeed", `"a\fc"`, "a\fc"},
		{"newline", `"a\nc"`, "a\nc"},
		{"carriage return", `"a\rc"`, "a\rc"},
		{"tab", `"a\tc"`, "a\tc"},
		{"escaped quote", `"a\"c"`, "a\"c"},
		{"escaped backslash", `"a\\c"`, "a\\c"},
		{"escaped slash", `"a\/c"`, "a/c"},
		{"unicode escape", `"a\u0041c"`, "aAc"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dec := NewDecoder(strings.NewReader(tt.input))
			var result string
			err := dec.Decode(&result)
			if err != nil {
				t.Fatalf("Decode() error: %v", err)
			}
			if result != tt.want {
				t.Errorf("Decode(%q) = %q, want %q", tt.input, result, tt.want)
			}
		})
	}
}

// --- Encoding with config variants ---

func TestEncodeStructConfigVariants(t *testing.T) {
	type dataStruct struct {
		URL    string  `json:"url"`
		Score  float64 `json:"score"`
		Active bool    `json:"active"`
	}

	// The "escape unicode" row was removed in the FIX-001 consolidation:
	// boundary_test.go keeps the CJK EscapeUnicode coverage.

	t.Run("escape slash", func(t *testing.T) {
		s := dataStruct{URL: "http://example.com/path", Score: 1.0, Active: true}
		cfg := DefaultConfig()
		cfg.EscapeSlash = true
		result, err := Encode(s, cfg)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(result, "\\/") {
			t.Errorf("expected slash escaping in result: %s", result)
		}
	})

	t.Run("escape newlines and tabs disabled", func(t *testing.T) {
		type tabStruct struct {
			Text string `json:"text"`
		}
		s := tabStruct{Text: "line1\nline2\ttab"}
		cfg := DefaultConfig()
		cfg.EscapeNewlines = false
		cfg.EscapeTabs = false
		result, err := Encode(s, cfg)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(result, "line1\nline2") {
			t.Errorf("expected literal newline: %q", result)
		}
	})
}

func TestEncodeStructCustomAllFlags(t *testing.T) {
	type fullStruct struct {
		Name   string  `json:"name"`
		Null   *string `json:"null,omitempty"`
		HTML   string  `json:"html"`
		Number float64 `json:"number"`
	}

	s := fullStruct{Name: "test", Null: nil, HTML: "<b>", Number: 1.23456}
	cfg := DefaultConfig()
	cfg.IncludeNulls = false
	cfg.SortKeys = true
	cfg.EscapeHTML = false
	cfg.FloatPrecision = 2
	cfg.EscapeNewlines = false
	cfg.EscapeTabs = false
	result, err := Encode(s, cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result, `"name"`) {
		t.Errorf("expected name field in result: %s", result)
	}
	if strings.Contains(result, "null") {
		t.Errorf("expected null field excluded: %s", result)
	}
}

// TestEncodeValueTypes is the merged scalar/composite value table (FIX-001):
// the former TestEncodingTypes BasicTypes and ComplexTypes subtests fold in
// here as exact-output rows. SortKeys forces the custom encoder so the object
// rows take the deterministic sorted route (encodeMap sorts keys regardless).
func TestEncodeValueTypes(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SortKeys = true

	tests := []struct {
		name string
		val  any
		want string
	}{
		{name: "nil value", val: nil, want: "null"},
		{name: "bool true", val: true, want: "true"},
		{name: "bool false", val: false, want: "false"},
		{name: "int value", val: 42, want: "42"},
		{name: "float value", val: 3.14, want: "3.14"},
		{name: "string value", val: "hello", want: `"hello"`},
		{name: "map with mixed values", val: map[string]any{"name": "Alice", "age": 30, "admin": true},
			want: `{"admin":true,"age":30,"name":"Alice"}`},
		{name: "slice with mixed types", val: []any{1, "two", 3.0, true},
			want: `[1,"two",3,true]`},
		{name: "nested object", val: map[string]any{"user": map[string]any{"name": "Alice", "age": 30}},
			want: `{"user":{"age":30,"name":"Alice"}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Encode(tt.val, cfg)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			assertJSONEqual(t, tt.want, result)
		})
	}
}

// TestEncoding_ParseStringErrors tests parseString error paths
func TestEncoding_ParseStringErrors(t *testing.T) {
	t.Run("invalid escape", func(t *testing.T) {
		dec := NewDecoder(strings.NewReader(`"a\x"`))
		var s string
		err := dec.Decode(&s)
		if err == nil {
			t.Error("expected error for invalid escape sequence")
		}
	})

	t.Run("truncated string", func(t *testing.T) {
		dec := NewDecoder(strings.NewReader(`"unclosed`))
		var s string
		err := dec.Decode(&s)
		if err == nil {
			t.Error("expected error for truncated string")
		}
	})

	t.Run("truncated unicode escape", func(t *testing.T) {
		dec := NewDecoder(strings.NewReader(`"\u00"`))
		var s string
		err := dec.Decode(&s)
		if err == nil {
			t.Error("expected error for truncated unicode escape")
		}
	})
}

// TestEncoding_NewEncoder tests NewEncoder with various configs. The
// constructor subtests absorb the former core_test.go TestEncoderDecoder rows
// (FIX-001 consolidation): non-nil constructor + Encode, SetEscapeHTML, and
// SetIndent are all explicit here.
func TestEncoding_NewEncoder(t *testing.T) {
	t.Run("default config", func(t *testing.T) {
		var buf bytes.Buffer
		enc := NewEncoder(&buf)
		if enc == nil {
			t.Fatal("NewEncoder returned nil")
		}
		if err := enc.Encode(map[string]any{"key": "value"}); err != nil {
			t.Fatalf("Encode error: %v", err)
		}
		if !bytes.Contains(buf.Bytes(), []byte(`"key"`)) {
			t.Errorf("encoded output missing key: %q", buf.String())
		}
	})

	t.Run("pretty config", func(t *testing.T) {
		var buf bytes.Buffer
		cfg := DefaultConfig()
		cfg.Pretty = true
		enc := NewEncoder(&buf, cfg)
		err := enc.Encode(map[string]any{"a": 1})
		if err != nil {
			t.Fatalf("Encode error: %v", err)
		}
		if !bytes.Contains(buf.Bytes(), []byte("\n")) {
			t.Error("pretty output should contain newlines")
		}
	})

	t.Run("SetEscapeHTML false", func(t *testing.T) {
		var buf bytes.Buffer
		enc := NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(map[string]any{"html": "<script>"}); err != nil {
			t.Fatalf("Encode error: %v", err)
		}
		// Raw markup must survive; a u003c escape means HTML was still escaped.
		if !strings.Contains(buf.String(), "<script>") {
			t.Errorf("raw markup should survive with SetEscapeHTML(false): %q", buf.String())
		}
		if strings.Contains(buf.String(), "u003c") {
			t.Errorf("HTML must not be escaped with SetEscapeHTML(false): %q", buf.String())
		}
	})

	t.Run("SetEscapeHTML true", func(t *testing.T) {
		var buf bytes.Buffer
		enc := NewEncoder(&buf)
		enc.SetEscapeHTML(true)
		if err := enc.Encode(map[string]any{"html": "<script>"}); err != nil {
			t.Fatalf("Encode error: %v", err)
		}
		// Escaped output must not carry raw markup.
		if strings.Contains(buf.String(), "<script>") {
			t.Errorf("HTML should be escaped with SetEscapeHTML(true): %q", buf.String())
		}
	})

	t.Run("SetIndent", func(t *testing.T) {
		var buf bytes.Buffer
		enc := NewEncoder(&buf)
		enc.SetIndent("", "  ")
		if err := enc.Encode(map[string]any{"key": "value"}); err != nil {
			t.Fatalf("Encode error: %v", err)
		}
		// Indentation must add continuation lines with leading spaces.
		out := buf.String()
		indentLines := 0
		for _, ln := range strings.Split(out, string(rune(10))) {
			if strings.HasPrefix(ln, "  ") {
				indentLines++
			}
		}
		if indentLines == 0 {
			t.Errorf("SetIndent output should be indented: %q", out)
		}
	})
}

// TestEncoding_EncodeStruct was removed in the FIX-001 consolidation: its
// default/pretty/include-nulls rows duplicate TestEncodeStruct_StdlibFallback
// and TestEncodeStructFields_Coverage; the unique sort-keys row moved into
// TestEncodeStruct_StdlibFallback below.

// ---------------------------------------------------------------------------
// FIX-001: encoding boundary & error-path coverage
// ---------------------------------------------------------------------------

// TestEncode_DeepNesting_MaxDepthLimit exercises the pre-encode depth guard
// (encoding.go validateDepth). Marshal with Config.MaxDepth set must reject map
// data nested beyond the limit rather than encoding it.
func TestEncode_DeepNesting_MaxDepthLimit(t *testing.T) {
	// 5-level deep map[string]any: a -> a -> a -> a -> v
	deepest := map[string]any{"v": 1}
	cur := any(deepest)
	for i := 0; i < 4; i++ {
		cur = map[string]any{"a": cur}
	}
	cfg := DefaultConfig()
	cfg.MaxDepth = 3
	cfg.SortKeys = true // bypass the simple-type fast path so validateDepth runs
	_, err := Marshal(cur, cfg)
	if err == nil {
		t.Fatal("Marshal of data nested beyond MaxDepth must fail")
	}
	if !strings.Contains(err.Error(), "exceeds maximum") {
		t.Errorf("expected depth-limit error, got %v", err)
	}
}

// TestEncode_DeepStructNesting_ErrDepthLimit exercises the incremental depth
// check inside the custom encoder (encoding.go:1319). validateDepth does not
// recurse into structs, so deeply nested structs reach encodeValue's own guard
// and surface ErrDepthLimit.
func TestEncode_DeepStructNesting_ErrDepthLimit(t *testing.T) {
	type node struct {
		V any `json:"v"`
	}
	// node(1) -> node(2) -> node(3) -> node(4) -> 1
	nested := node{V: node{V: node{V: node{V: 1}}}}
	cfg := DefaultConfig()
	cfg.MaxDepth = 3
	cfg.SortKeys = true // force custom encoder so encodeValue's depth guard runs
	_, err := Encode(nested, cfg)
	if !errors.Is(err, ErrDepthLimit) {
		t.Fatalf("expected ErrDepthLimit, got %v", err)
	}
}

// TestEncodeJSONNumber covers encodeJSONNumber's branches in both modes
// (FIX-001: absorbs coverage_test.go's PreserveNumbers rows). With
// PreserveNumbers=false the literal is normalized through Int64/Float64, and
// literals outside the float64 range fall back to the verbatim literal. With
// PreserveNumbers=true the literal is emitted byte-for-byte.
func TestEncodeJSONNumber(t *testing.T) {
	nonPreserve := DefaultConfig() // PreserveNumbers == false
	nonPreserve.SortKeys = true    // force custom encoder -> encodeValue -> encodeJSONNumber

	nonPreserveCases := []struct {
		name string
		in   json.Number
		want string
	}{
		{"integer", json.Number("42"), "42"},
		{"negative int", json.Number("-7"), "-7"},
		{"float", json.Number("3.14"), "3.14"},
		{"scientific", json.Number("1e3"), "1000"},
		// Out of float64 range: Int64/Float64 conversions fail (ErrRange), so
		// encodeJSONNumber's fallback branch writes the literal verbatim.
		{"overflow stays verbatim", json.Number("1e400"), "1e400"},
		{"negative overflow stays verbatim", json.Number("-1e309"), "-1e309"},
	}
	for _, tc := range nonPreserveCases {
		t.Run("non-preserve/"+tc.name, func(t *testing.T) {
			got, err := Encode(tc.in, nonPreserve)
			if err != nil {
				t.Fatalf("Encode(%s): %v", tc.in, err)
			}
			if got != tc.want {
				t.Errorf("Encode(%s) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	preserve := DefaultConfig()
	preserve.PreserveNumbers = true
	preserve.SortKeys = true

	preserveCases := []struct {
		name string
		in   json.Number
		want string
	}{
		{"integer verbatim", json.Number("42"), "42"},
		{"float verbatim", json.Number("3.14"), "3.14"},
		{"scientific verbatim", json.Number("1e3"), "1e3"},
	}
	for _, tc := range preserveCases {
		t.Run("preserve/"+tc.name, func(t *testing.T) {
			got, err := Encode(tc.in, preserve)
			if err != nil {
				t.Fatalf("Encode(%s): %v", tc.in, err)
			}
			if got != tc.want {
				t.Errorf("Encode(%s) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestNumberMethods_Direct pins Number.String and Number.MarshalJSON directly:
// String returns the literal verbatim even when invalid; MarshalJSON emits the
// literal unquoted when valid and rejects invalid literals instead of writing
// corrupt JSON.
func TestNumberMethods_Direct(t *testing.T) {
	tests := []struct {
		name        string
		n           Number
		wantLiteral string
		wantValid   bool
	}{
		{"integer", Number("42"), "42", true},
		{"negative", Number("-7"), "-7", true},
		{"float", Number("3.14"), "3.14", true},
		{"scientific", Number("1e3"), "1e3", true},
		{"invalid letters", Number("abc"), "abc", false},
		{"invalid underscore", Number("1_0"), "1_0", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.n.String(); got != tt.wantLiteral {
				t.Errorf("String() = %q, want %q", got, tt.wantLiteral)
			}

			b, err := tt.n.MarshalJSON()
			if !tt.wantValid {
				if err == nil {
					t.Fatalf("MarshalJSON(%s) = %q, want error for invalid literal", tt.n, b)
				}
				if !strings.Contains(err.Error(), "invalid number literal") {
					t.Errorf("MarshalJSON error = %v, want invalid-number-literal message", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("MarshalJSON(%s): %v", tt.n, err)
			}
			if string(b) != tt.wantLiteral {
				t.Errorf("MarshalJSON(%s) = %q, want unquoted %q", tt.n, b, tt.wantLiteral)
			}
		})
	}
}

// TestEncodeStruct_OmitEmpty_ZeroFields covers isEmpty's type branches
// (encoding.go:1847) via the custom struct encoder: zero-valued bool/int/uint/
// float/slice/string fields tagged omitempty must be dropped from output.
func TestEncodeStruct_OmitEmpty_ZeroFields(t *testing.T) {
	type tagged struct {
		Kept string  `json:"kept"`
		B    bool    `json:"b,omitempty"`
		I    int     `json:"i,omitempty"`
		U    uint    `json:"u,omitempty"`
		F    float64 `json:"f,omitempty"`
		S    string  `json:"s,omitempty"`
		Sl   []int   `json:"sl,omitempty"`
	}
	cfg := DefaultConfig()
	cfg.SortKeys = true // force custom encoder so isEmpty runs

	got, err := Encode(tagged{Kept: "x"}, cfg)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	// Only "kept" should survive; every zero omitempty field must be absent.
	var parsed map[string]any
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("output not valid JSON: %v (out=%q)", err, got)
	}
	if len(parsed) != 1 || parsed["kept"] != "x" {
		t.Errorf("expected only {\"kept\":\"x\"}, got %q", got)
	}
}

// TestEncodeStructFields_Coverage exercises the field-iteration branches of
// encodeStructCustom (encoding.go:1747) that no other test reaches:
//   - json:"-" excludes the field entirely
//   - unexported fields are never emitted
//   - a json tag renames the field, and SortKeys orders by the renamed key
//   - a nil pointer is dropped when IncludeNulls=false and emitted as null when true
func TestEncodeStructFields_Coverage(t *testing.T) {
	type fields struct {
		Public   string  `json:"public"`
		Renamed  string  `json:"custom_name"`
		Hidden   string  `json:"-"`
		internal string  // unexported — must never appear in output
		Maybe    *string `json:"maybe"`
	}

	val := "set"
	populated := fields{
		Public:   "p",
		Renamed:  "r",
		Hidden:   "h",
		internal: "i",
		Maybe:    &val,
	}

	t.Run("rename, dash-tag, unexported excluded and SortKeys by tag", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.SortKeys = true // force custom encoder; also exercises tag-name sort

		got, err := Encode(populated, cfg)
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(got), &parsed); err != nil {
			t.Fatalf("invalid JSON: %v (out=%q)", err, got)
		}
		// json:"-" and the unexported field must be absent; the bare field name
		// "Renamed" must be replaced by its json tag "custom_name".
		for _, banned := range []string{"Hidden", "hidden", "internal", "Renamed"} {
			if _, ok := parsed[banned]; ok {
				t.Errorf("field %q should be excluded, got %q", banned, got)
			}
		}
		if parsed["custom_name"] != "r" {
			t.Errorf("rename to custom_name failed: %q", got)
		}
		if parsed["public"] != "p" {
			t.Errorf("public field lost: %q", got)
		}
		// SortKeys orders by key name: custom_name < maybe < public.
		if !strings.HasPrefix(got, `{"custom_name":`) {
			t.Errorf("expected custom_name first under SortKeys, got %q", got)
		}
	})

	t.Run("nil pointer excluded when IncludeNulls false", func(t *testing.T) {
		empty := fields{Public: "p", Maybe: nil}
		cfg := DefaultConfig()
		cfg.IncludeNulls = false
		cfg.SortKeys = true

		got, err := Encode(empty, cfg)
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		if strings.Contains(got, "maybe") {
			t.Errorf("nil pointer should be dropped with IncludeNulls=false: %q", got)
		}
	})

	t.Run("nil pointer emitted as null when IncludeNulls true", func(t *testing.T) {
		empty := fields{Public: "p", Maybe: nil}
		cfg := DefaultConfig()
		cfg.IncludeNulls = true
		cfg.SortKeys = true

		got, err := Encode(empty, cfg)
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		// With IncludeNulls=true the nil pointer is kept and renders as null.
		if !strings.Contains(got, `"maybe":null`) {
			t.Errorf("nil pointer should render as null with IncludeNulls=true: %q", got)
		}
	})
}

// ============================================================================
// EncodeStruct fallback paths (folded from production_readiness_test.go in the FIX-001 consolidation)
// ============================================================================
// TestEncodeStruct_StdlibFallback covers encodeStruct's stdlib paths (15.4% coverage).
func TestEncodeStruct_StdlibFallback(t *testing.T) {
	type simple struct {
		Name  string `json:"name"`
		Value int    `json:"value"`
	}

	t.Run("default encoding", func(t *testing.T) {
		result, err := Encode(simple{Name: "test", Value: 42})
		if err != nil {
			t.Fatalf("Encode() failed: %v", err)
		}
		assertJSONEqual(t, `{"name":"test","value":42}`, result)
	})

	t.Run("pretty encoding", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Pretty = true
		result, err := EncodeWithConfig(simple{Name: "test", Value: 42}, cfg)
		if err != nil {
			t.Fatalf("EncodeWithConfig() failed: %v", err)
		}
		if !strings.Contains(result, "\n") {
			t.Fatal("expected newlines in pretty output")
		}
		assertJSONEqual(t, `{"name":"test","value":42}`, result)
	})

	// Moved from the deleted TestEncoding_EncodeStruct: sorted output must
	// place "a" before "z".
	t.Run("sort keys", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.SortKeys = true
		result, err := Encode(map[string]any{"z": 1, "a": 2}, cfg)
		if err != nil {
			t.Fatalf("Encode() failed: %v", err)
		}
		if strings.Index(result, `"a"`) > strings.Index(result, `"z"`) {
			t.Errorf("keys not sorted in output: %s", result)
		}
	})
}

// TestEncodeStruct_NilPointers covers encoding structs with nil pointer fields.
func TestEncodeStruct_NilPointers(t *testing.T) {
	type ptr struct {
		Name  *string `json:"name"`
		Value *int    `json:"value"`
	}

	t.Run("nil pointers", func(t *testing.T) {
		result, err := Encode(ptr{Name: nil, Value: nil})
		if err != nil {
			t.Fatalf("Encode() failed: %v", err)
		}
		assertJSONEqual(t, `{"name":null,"value":null}`, result)
	})

	t.Run("non-nil pointers", func(t *testing.T) {
		name := "hello"
		val := 99
		result, err := Encode(ptr{Name: &name, Value: &val})
		if err != nil {
			t.Fatalf("Encode() failed: %v", err)
		}
		assertJSONEqual(t, `{"name":"hello","value":99}`, result)
	})
}

// TestEncodeStruct_Nested covers encoding nested structs.
func TestEncodeStruct_Nested(t *testing.T) {
	type inner struct {
		Val int `json:"val"`
	}
	type outer struct {
		Inner inner `json:"inner"`
	}

	result, err := Encode(outer{Inner: inner{Val: 42}})
	if err != nil {
		t.Fatalf("Encode() failed: %v", err)
	}
	assertJSONEqual(t, `{"inner":{"val":42}}`, result)
}

// ============================================================================
// Decoder/encoder/schema gaps (folded from coverage_gaps_test.go in the FIX-001 consolidation)
// ============================================================================
func TestUnicodeEscapeDecoding(t *testing.T) {
	bs := string(rune(92)) // backslash
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{"plain passthrough", "aAb", "aAb"},
		{"bmp escape", bs + "u0041", "A"},
		{"escape inside text", "z" + bs + "u0041", "zA"},
		{"surrogate pair", bs + "ud83d" + bs + "ude00", string(rune(0x1F600))},
		{"lone high surrogate", bs + "ud800x", string(utf8.RuneError) + "x"},
		{"invalid hex kept verbatim", bs + "uzzzz", bs + "uzzzz"},
		{"truncated escape kept verbatim", "a" + bs + "u12", "a" + bs + "u12"},
		{"backslash without u", bs + "n", bs + "n"},
		// P-003 block-copy path: greedy left-to-right discipline must survive
		// segment-wise copying. AD-002 M12: an escaped backslash is ONE
		// literal backslash — the pair is consumed together, so the following
		// "u0041" is literal TEXT and stays verbatim (the old greedy walk
		// decoded it, rejecting legal JSON like {"h":"\\u003cscript\\u003e"}).
		{"escaped backslash then u-hex stays literal", bs + bs + "u0041", bs + bs + "u0041"},
		// Odd runs: '\\' + real escape — the third backslash starts a genuine
		// escape, so u0041 IS decoded. The pair itself stays as two raw
		// backslashes (consistent with how every non-\u escape is preserved
		// verbatim); the decoded character is what pattern scanning needs.
		{"three backslashes then u-hex decodes", bs + bs + bs + "u0041", bs + bs + "A"},
		// Even runs: two literal backslashes, then literal text.
		{"four backslashes then u-hex stays literal", bs + bs + bs + bs + "u0041", bs + bs + bs + bs + "u0041"},
		// Escaped backslash followed by a non-u escape: pair consumed, rest copied.
		{"escaped backslash then n", bs + bs + "n", bs + bs + "n"},
		{"segments between escapes", "aaa" + bs + "u0041" + "bbb" + bs + "u0042" + "ccc", "aaaAbbbBccc"},
		{"long escape-free tail", strings.Repeat("x", 1000) + bs + "u0041" + strings.Repeat("y", 1000),
			strings.Repeat("x", 1000) + "A" + strings.Repeat("y", 1000)},
		{"trailing backslash", "abc" + bs, "abc" + bs},
		{"only a backslash", bs, bs},
		{"escaped-backslash pair at end", "ab" + bs + bs, "ab" + bs + bs},
	}
	for _, tc := range cases {
		if got := normalizeJSONEscapes(tc.input); got != tc.want {
			t.Errorf("%s: normalizeJSONEscapes(%q) = %q, want %q", tc.name, tc.input, got, tc.want)
		}
	}
}

// -----------------------------------------------------------------------------
// encodeStruct stdlib branches + formatMapKey (encoding.go)
// -----------------------------------------------------------------------------

type gapStdlibStruct struct {
	Name string  `json:"name"`
	N    int     `json:"n"`
	F    float64 `json:"f"`
	Ptr  *int    `json:"ptr"`
}

// TestEncodeStructStdlibBranches reaches customEncoder.encodeStruct's stdlib
// delegation: PreserveNumbers forces the custom encoder (needsCustomEncodingOpts)
// but is NOT one of encodeStruct's own routing conditions, so the struct falls
// through to json.Marshal / MarshalIndent — pinned to byte parity with stdlib.
func TestEncodeStructStdlibBranches(t *testing.T) {
	v := gapStdlibStruct{Name: "x", N: 1, F: 2.5}
	seven := 7
	v.Ptr = &seven

	compactCfg := DefaultConfig()
	compactCfg.PreserveNumbers = true // custom encoder, stdlib struct branch
	pc, err := New(compactCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()

	wantC, stdErr := json.Marshal(v)
	gotC, err := pc.Encode(v)
	if err != nil || stdErr != nil {
		t.Fatalf("compact encode: %v (stdlib: %v)", err, stdErr)
	}
	if gotC != string(wantC) {
		t.Errorf("compact: got %s want %s", gotC, wantC)
	}

	prettyCfg := PrettyConfig()
	prettyCfg.PreserveNumbers = true // custom encoder, stdlib MarshalIndent branch
	pp, err := New(prettyCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pp.Close()

	wantP, _ := json.MarshalIndent(v, prettyCfg.Prefix, prettyCfg.Indent)
	gotP, err := pp.Encode(v)
	if err != nil {
		t.Fatal(err)
	}
	if gotP != string(wantP) {
		t.Errorf("pretty:\ngot  %s\nwant %s", gotP, wantP)
	}

	// Marshal-error branch: a channel field is unmarshalable by encoding/json.
	type badStruct struct {
		C chan int `json:"c"`
	}
	_, err = pc.Encode(badStruct{C: make(chan int)})
	if err == nil {
		t.Error("channel field: expected marshal error to propagate")
	}
}

// gapTextKey implements encoding.TextMarshaler for map-key formatting.
type gapTextKey struct{ V string }

func (k gapTextKey) MarshalText() ([]byte, error) { return []byte(k.V), nil }

// TestFormatMapKey covers the map-key formatter: string, signed, unsigned,
// bool, interface-wrapped, and TextMarshaler keys. Non-string keys are a
// library extension over encoding/json (which rejects them); they are only
// reachable through the custom encoder, so SortKeys pins that route.
func TestFormatMapKey(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SortKeys = true
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	cases := []struct {
		name  string
		value any
		want  string
	}{
		{"int keys", map[int]string{1: "a"}, `{"1":"a"}`},
		{"negative int keys", map[int8]string{-2: "b"}, `{"-2":"b"}`},
		{"uint keys", map[uint]string{3: "c"}, `{"3":"c"}`},
		{"bool keys", map[bool]string{true: "t", false: "f"}, `{"false":"f","true":"t"}`},
		{"text marshaler keys", map[gapTextKey]string{{V: "k1"}: "v"}, `{"k1":"v"}`},
		{"interface-wrapped int key", map[any]string{1: "x"}, `{"1":"x"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := p.Encode(tc.value)
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			if got != tc.want {
				t.Errorf("Encode = %s, want %s", got, tc.want)
			}
		})
	}
}

// -----------------------------------------------------------------------------
// Schema validation: integer semantics + numeric enum matching (encoding_schema.go)
// -----------------------------------------------------------------------------

// TestSchemaIntegerSemantics pins JSON-Schema integer semantics: 1.0 and 1e2
// are integers, 1.5 is not, and Number literals are judged by value.
func TestSchemaIntegerSemantics(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	schema := NewSchema(SchemaConfig{Type: "integer"})

	cases := []struct {
		json    string
		wantErr bool
	}{
		{`1`, false},
		{`1.0`, false},
		{`1e2`, false},
		{`-3`, false},
		{`1.5`, true},
		{`"1"`, true},
		{`true`, true},
		{`null`, true},
		{`[]`, true},
	}
	for _, tc := range cases {
		errs, err := p.ValidateSchema(tc.json, schema)
		if err != nil {
			t.Fatalf("ValidateSchema(%s): %v", tc.json, err)
		}
		if got := len(errs) > 0; got != tc.wantErr {
			t.Errorf("ValidateSchema(%s) errors=%v, wantErr=%v (%v)", tc.json, errs, tc.wantErr, errs)
		}
	}

	// PreserveNumbers: the same literals arrive as Number and must be judged
	// by numeric value, not by literal shape.
	cfg := DefaultConfig()
	cfg.PreserveNumbers = true
	pn, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pn.Close()

	for _, tc := range []struct {
		json    string
		wantErr bool
	}{
		{`2.0`, false},
		{`2e1`, false},
		{`2.5`, true},
	} {
		errs, err := pn.ValidateSchema(tc.json, schema)
		if err != nil {
			t.Fatalf("ValidateSchema(%s): %v", tc.json, err)
		}
		if got := len(errs) > 0; got != tc.wantErr {
			t.Errorf("PreserveNumbers ValidateSchema(%s) errors=%v, wantErr=%v", tc.json, errs, tc.wantErr)
		}
	}
}

// TestSchemaEnumNumericMatching covers valuesEqual/numericAsFloat with
// Go-native enum members (int/uint/float32) matched against JSON numbers.
func TestSchemaEnumNumericMatching(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	schema := NewSchema(SchemaConfig{Enum: []any{
		7, uint(9), float32(2.5), "text", nil, true,
		// Wider Go-native numeric kinds exercise numericAsFloat's full switch.
		int8(1), int16(2), int32(3), int64(4),
		uint8(5), uint16(6), uint32(7), uint64(8),
	}})

	valid := []string{`7`, `9`, `2.5`, `"text"`, `null`, `true`,
		`1`, `2`, `3`, `4`, `5`, `6`, `8`}
	for _, in := range valid {
		errs, err := p.ValidateSchema(in, schema)
		if err != nil {
			t.Fatalf("ValidateSchema(%s): %v", in, err)
		}
		if len(errs) != 0 {
			t.Errorf("ValidateSchema(%s) = %v, want match", in, errs)
		}
	}

	invalid := []string{`2.6`, `"other"`, `false`, `[]`, `{}`}
	for _, in := range invalid {
		errs, err := p.ValidateSchema(in, schema)
		if err != nil {
			t.Fatalf("ValidateSchema(%s): %v", in, err)
		}
		if len(errs) == 0 {
			t.Errorf("ValidateSchema(%s) matched, want mismatch", in)
		}
	}
}

// TestFormatOps_Branches pins Prettify/Compact/Indent/HTMLEscape error and
// cache branches that the round-trip tests skip.
func TestFormatOps_Branches(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	t.Run("prettifyInvalidAndCache", func(t *testing.T) {
		if _, err := p.Prettify(`{invalid}`); err == nil {
			t.Error("Prettify on invalid JSON must error")
		}
		pretty1, err := p.Prettify(`{"a":1}`)
		if err != nil {
			t.Fatalf("Prettify: %v", err)
		}
		pretty2, err := p.Prettify(`{"a":1}`) // second call: result-cache hit
		if err != nil {
			t.Fatalf("Prettify (cached): %v", err)
		}
		if pretty1 != pretty2 {
			t.Errorf("cached Prettify drifted:\n%s\n%s", pretty1, pretty2)
		}
	})

	t.Run("compactVariants", func(t *testing.T) {
		if _, err := p.CompactString("{\n  \"a\": 1\n}"); err != nil {
			t.Errorf("CompactString on pretty input: %v", err)
		}
		var buf bytes.Buffer
		if err := p.CompactBuffer(&buf, []byte("{\n  \"a\": 1\n}")); err != nil {
			t.Errorf("CompactBuffer on valid input: %v", err)
		}
		if buf.String() != `{"a":1}` {
			t.Errorf("CompactBuffer = %q, want compact", buf.String())
		}
		buf.Reset()
		if err := p.CompactBuffer(&buf, []byte(`{invalid}`)); err == nil {
			t.Error("CompactBuffer on invalid JSON must error")
		}
	})

	t.Run("indentBranches", func(t *testing.T) {
		var buf bytes.Buffer
		if err := p.Indent(&buf, []byte(`{"a":1}`), ">>", "  "); err != nil {
			t.Fatalf("Indent: %v", err)
		}
		// Observed contract: the prefix is emitted on continuation lines, not
		// before the first line.
		if !strings.Contains(buf.String(), "\n>>") {
			t.Errorf("Indent prefix missing from output: %q", buf.String())
		}
		buf.Reset()
		if err := p.Indent(&buf, []byte(`{invalid}`), "", "  "); err == nil {
			t.Error("Indent on invalid JSON must error")
		}
	})

	t.Run("htmlEscapeProcessorMethod", func(t *testing.T) {
		var buf bytes.Buffer
		p.HTMLEscape(&buf, []byte(`<b>&"'"`))
		out := buf.String()
		if strings.Contains(out, "<b>") {
			t.Errorf("HTMLEscape left raw markup: %q", out)
		}
		// Observed contract: the processor method escapes <, >, & via \uXXXX
		// (quote escaping is left to the encoder's SetEscapeHTML path).
		if !strings.Contains(out, "\\u003c") || !strings.Contains(out, "\\u0026") {
			t.Errorf("HTMLEscape output missing \\u escapes: %q", out)
		}
	})
}

// ============================================================================
// GAP-002 coverage batch: decoder/encoder branches in encoding.go. All JSON
// escape sequences are built via concatenation, never raw \uXXXX literals.
// ============================================================================

// gapFailingReader returns the prefix bytes then a permanent error, letting
// the decoder's mid-value error returns be exercised deterministically.
type gapFailingReader struct {
	data string
	err  error
}

func (r *gapFailingReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

// TestDecoder_Gap_TokenLiterals pins the Token() literal/number error branches:
// truncated true/false/null, wrong characters in literals, number overflow,
// and mid-number reader failure (encoding.go parseBoolean/parseNull/parseNumber).
func TestDecoder_Gap_TokenLiterals(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr string
	}{
		{name: "trueWrongChar", input: "trx", wantErr: "in literal true"},
		{name: "trueTruncated", input: "tru", wantErr: "unexpected EOF in literal"},
		{name: "falseWrongChar", input: "fxse", wantErr: "in literal false"},
		{name: "falseTruncated", input: "fals", wantErr: "unexpected EOF in literal"},
		{name: "nullTruncated", input: "nul", wantErr: "unexpected EOF in literal"},
		{name: "numberOverflow", input: "1e999", wantErr: "invalid number"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dec := NewDecoder(strings.NewReader(tc.input))
			_, err := dec.Token()
			if err == nil {
				t.Fatalf("expected error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}

	t.Run("numberReaderFailure", func(t *testing.T) {
		// encoding.go parseNumber: Peek error that is not io.EOF propagates.
		dec := NewDecoder(&gapFailingReader{data: "1", err: errors.New("gap injected")})
		if _, err := dec.Token(); err == nil {
			t.Fatal("expected reader error")
		}
	})
}

// TestDecoder_Gap_StringEscapes pins parseString/parseSurrogatePair branches:
// invalid escapes, truncated unicode escapes, and every surrogate-pair arm.
func TestDecoder_Gap_StringEscapes(t *testing.T) {
	bs := func(s string) string { return `"` + s + `"` }

	tests := []struct {
		name    string
		input   string
		wantErr string
	}{
		{name: "invalidEscape", input: bs(`\` + "x"), wantErr: "invalid escape sequence"},
		{name: "invalidHexEscape", input: bs(`\` + "uZZZZ"), wantErr: "invalid \\u escape"},
		{name: "truncatedHexEscape", input: `"` + `\` + "u12", wantErr: "EOF"},
		{name: "highSurrogateThenEOF", input: `"` + `\` + "ud800", wantErr: "expected \\u low surrogate"},
		{name: "highSurrogateThenChar", input: bs(`\` + "ud800" + "x"), wantErr: ""},
		{name: "highSurrogateBackslashEOF", input: `"` + `\` + "ud800" + `\`, wantErr: "expected \\u low surrogate after backslash"},
		{name: "highSurrogateBackslashNotU", input: bs(`\` + "ud800" + `\` + "x"), wantErr: ""},
		{name: "highSurrogateBadHex", input: bs(`\` + "ud800" + `\` + "uZZZZ"), wantErr: "invalid hex in surrogate pair"},
		{name: "highSurrogateNotLow", input: bs(`\` + "ud800" + `\` + "u0041"), wantErr: "invalid low surrogate"},
		{name: "highSurrogateTruncatedHex", input: `"` + `\` + "ud83d" + `\` + "uD", wantErr: "unexpected EOF in JSON escape"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dec := NewDecoder(strings.NewReader(tc.input))
			tok, err := dec.Token()
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got token %v", tc.wantErr, tok)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Token: %v", err)
			}
			if s, ok := tok.(string); !ok || !strings.ContainsRune(s, 0xFFFD) {
				t.Fatalf("expected replacement char in token %#v", tok)
			}
		})
	}

	t.Run("loneLowSurrogate", func(t *testing.T) {
		// encoding.go parseSurrogatePair: unpaired low surrogate substitutes
		// the replacement rune without error.
		dec := NewDecoder(strings.NewReader(bs(`\` + "udc00")))
		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("Token: %v", err)
		}
		if s, ok := tok.(string); !ok || !strings.ContainsRune(s, 0xFFFD) {
			t.Fatalf("expected replacement char, got %#v", tok)
		}
	})

	t.Run("validSurrogatePair", func(t *testing.T) {
		// encoding.go parseSurrogatePair success arm decodes U+1F600.
		dec := NewDecoder(strings.NewReader(bs(`\` + "ud83d" + `\` + "ude00")))
		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("Token: %v", err)
		}
		if s, _ := tok.(string); s != "\U0001F600" {
			t.Fatalf("pair decoded to %q", s)
		}
	})

	t.Run("stringReaderFailure", func(t *testing.T) {
		// encoding.go parseString: non-EOF read error mid-string propagates.
		dec := NewDecoder(&gapFailingReader{data: `"ab`, err: errors.New("gap injected")})
		if _, err := dec.Token(); err == nil {
			t.Fatal("expected reader error")
		}
	})
}

// TestDecoder_Gap_ContainerAndPrimitives pins readValue/readContainerValue/
// readPrimitiveValue/More branches: truncated containers, mismatched
// delimiters, nesting-depth rejection, per-byte size limits, and whitespace
// handling in More().
func TestDecoder_Gap_ContainerAndPrimitives(t *testing.T) {
	t.Run("truncatedContainer", func(t *testing.T) {
		// encoding.go readContainerValue: EOF mid-container is truncation.
		dec := NewDecoder(strings.NewReader(`{"a":[1`))
		var v any
		err := dec.Decode(&v)
		if err == nil || !strings.Contains(err.Error(), "unexpected EOF in JSON container") {
			t.Fatalf("err = %v, want truncation error", err)
		}
	})

	t.Run("containerReaderFailure", func(t *testing.T) {
		// encoding.go readContainerValue: non-EOF read error propagates.
		dec := NewDecoder(&gapFailingReader{data: `{"a":`, err: errors.New("gap injected")})
		var v any
		if err := dec.Decode(&v); err == nil || strings.Contains(err.Error(), "EOF") {
			t.Fatalf("err = %v, want injected error", err)
		}
	})

	t.Run("mismatchedDelimiter", func(t *testing.T) {
		// encoding.go readContainerValue: per-level delimiter matching.
		dec := NewDecoder(strings.NewReader(`{"a":1]`))
		var v any
		if err := dec.Decode(&v); err == nil || !strings.Contains(err.Error(), "mismatched JSON delimiters") {
			t.Fatalf("err = %v, want mismatch error", err)
		}
	})

	t.Run("nestingDepthExceeded", func(t *testing.T) {
		// encoding.go readContainerValue: depth bound is enforced per open.
		dec := NewDecoder(strings.NewReader(`{"a":[[1]]}`), Config{MaxNestingDepthSecurity: 2})
		var v any
		if err := dec.Decode(&v); err == nil || !strings.Contains(err.Error(), "nesting depth") {
			t.Fatalf("err = %v, want depth error", err)
		}
	})

	t.Run("escapedQuoteInsideContainer", func(t *testing.T) {
		// encoding.go readContainerValue: escaped-quote state machine.
		dec := NewDecoder(strings.NewReader(`{"a\"b":[1,"x` + `\"` + `y"]}`))
		var v map[string]any
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if _, ok := v[`a"b`]; !ok {
			t.Fatalf("decoded = %#v", v)
		}
	})

	t.Run("primitiveReaderFailure", func(t *testing.T) {
		// encoding.go readPrimitiveValue: non-EOF read error propagates.
		dec := NewDecoder(&gapFailingReader{data: `123`, err: errors.New("gap injected")})
		var v any
		if err := dec.Decode(&v); err == nil {
			t.Fatal("expected reader error")
		}
	})

	t.Run("primitiveSizeLimit", func(t *testing.T) {
		// encoding.go readPrimitiveValue: per-byte size bound.
		dec := NewDecoder(strings.NewReader(`12345678901234`), Config{MaxJSONSize: 8})
		var v any
		if err := dec.Decode(&v); err == nil || !strings.Contains(err.Error(), "exceeds maximum") {
			t.Fatalf("err = %v, want size error", err)
		}
	})

	t.Run("emptyStreamEOF", func(t *testing.T) {
		// encoding.go readValue: EOF before any value propagates.
		dec := NewDecoder(strings.NewReader(``))
		var v any
		if err := dec.Decode(&v); err == nil {
			t.Fatal("expected EOF error")
		}
	})

	t.Run("moreWhitespaceAndEOF", func(t *testing.T) {
		// encoding.go More(): whitespace skipping advances the offset bookkeeping
		// and exhausted input reports false.
		dec := NewDecoder(strings.NewReader("   "))
		if dec.More() {
			t.Fatal("More on whitespace-only input must be false")
		}
		dec = NewDecoder(strings.NewReader(""))
		if dec.More() {
			t.Fatal("More on empty input must be false")
		}
	})

	t.Run("zeroMaxNestingDepthFallsBack", func(t *testing.T) {
		// encoding.go readContainerValue: a Decoder literal without a configured
		// depth falls back to the package default.
		dec := &Decoder{r: strings.NewReader(`{"a":1}`), buf: bufio.NewReader(strings.NewReader(`{"a":1}`))}
		var v any
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("Decode with unset depth: %v", err)
		}
	})

	t.Run("oversizedBufferNotPooled", func(t *testing.T) {
		// decoding a value well beyond the buffer-pool working set exercises
		// the putEncoderBuffer path for a large buffer.
		big := strings.Repeat("x", 300*1024)
		dec := NewDecoder(strings.NewReader(`"` + big + `"`))
		var v any
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("Decode: %v", err)
		}
	})
}

// gapSmallStruct is a concrete struct target for the UseNumber decode arms.
type gapSmallStruct struct {
	A int `json:"a"`
}

// TestDecoder_Gap_DecodeTargets pins the Decoder.Decode UseNumber arms: null
// into containers, number into mismatched targets, struct targets, and the
// DisallowUnknownFields combinations.
func TestDecoder_Gap_DecodeTargets(t *testing.T) {
	t.Run("useNumberNullIntoMap", func(t *testing.T) {
		// encoding.go Decode: null decodes to the target's zero value.
		dec := NewDecoder(strings.NewReader(`null`))
		dec.UseNumber()
		m := map[string]any{"stale": 1}
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if len(m) != 0 {
			t.Fatalf("map = %#v, want zeroed", m)
		}
	})

	t.Run("useNumberScalarIntoMapTarget", func(t *testing.T) {
		// encoding.go Decode: a scalar into map[string]any must fall through to
		// the stdlib path and surface a type error instead of panicking.
		dec := NewDecoder(strings.NewReader(`5`))
		dec.UseNumber()
		var m map[string]any
		if err := dec.Decode(&m); err == nil {
			t.Fatal("expected type error decoding number into map")
		}
	})

	t.Run("useNumberStructTarget", func(t *testing.T) {
		// encoding.go Decode default arm: concrete struct with UseNumber.
		dec := NewDecoder(strings.NewReader(`{"a":7}`))
		dec.UseNumber()
		var s gapSmallStruct
		if err := dec.Decode(&s); err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if s.A != 7 {
			t.Fatalf("s = %+v", s)
		}
	})

	t.Run("useNumberStructDisallowUnknown", func(t *testing.T) {
		// encoding.go Decode default arm with DisallowUnknownFields.
		dec := NewDecoder(strings.NewReader(`{"a":1,"zzz":2}`))
		dec.UseNumber()
		dec.DisallowUnknownFields()
		var s gapSmallStruct
		if err := dec.Decode(&s); err == nil {
			t.Fatal("expected unknown-field error")
		}
	})

	t.Run("useNumberInterfaceDisallowUnknown", func(t *testing.T) {
		// encoding.go Decode: UseNumber + DisallowUnknownFields on an interface
		// target takes the inner-decoder branch.
		dec := NewDecoder(strings.NewReader(`{"a":1}`))
		dec.UseNumber()
		dec.DisallowUnknownFields()
		var v any
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("Decode: %v", err)
		}
	})
}

// TestEncoder_Gap pins Encoder.Encode/NewEncoder branches: config
// normalization, fast-path size rejection, encode-failure fall-through,
// write failure, and the Number.Float64 error arm.
func TestEncoder_Gap(t *testing.T) {
	t.Run("cfgNormalization", func(t *testing.T) {
		// encoding.go NewEncoder: empty Pretty indent defaults to two spaces;
		// MaxJSONSize<=0 resolves to the default; oversized MaxJSONSize is
		// capped; MaxDepth<=0 resolves to the default.
		var buf bytes.Buffer
		enc := NewEncoder(&buf, Config{Pretty: true, Indent: "", Prefix: ""})
		if err := enc.Encode(map[string]int{"a": 1}); err != nil {
			t.Fatalf("Encode: %v", err)
		}
		if !strings.Contains(buf.String(), "\n  \"a\"") {
			t.Fatalf("default indent not applied: %q", buf.String())
		}

		cfg := DefaultConfig()
		cfg.MaxJSONSize = 0
		cfg.MaxDepth = 0
		enc = NewEncoder(&buf, cfg)
		if err := enc.Encode(map[string]int{"b": 2}); err != nil {
			t.Fatalf("Encode with zero limits: %v", err)
		}

		cfg.MaxJSONSize = 1 << 30 // above the package cap
		enc = NewEncoder(&buf, cfg)
		if err := enc.Encode(map[string]int{"c": 3}); err != nil {
			t.Fatalf("Encode with oversized limit: %v", err)
		}

		cfg.EscapeHTML = false
		enc = NewEncoder(&buf, cfg)
		if err := enc.Encode(map[string]int{"d": 4}); err != nil {
			t.Fatalf("Encode with EscapeHTML=false: %v", err)
		}
	})

	t.Run("fastPathSizeReject", func(t *testing.T) {
		// encoding.go Encode fast path: output beyond the constructor
		// MaxJSONSize is rejected with a size error.
		var buf bytes.Buffer
		enc := NewEncoder(&buf, Config{MaxJSONSize: 10})
		if err := enc.Encode(map[string]int{"aaa": 123456789}); err == nil {
			t.Fatal("expected size-limit error")
		}
	})

	t.Run("unsupportedValueFallsThrough", func(t *testing.T) {
		// encoding.go Encode: the fast encoder rejects channels, so Encode falls
		// through to the full path which reports the unsupported type.
		var buf bytes.Buffer
		enc := NewEncoder(&buf)
		if err := enc.Encode(make(chan int)); err == nil {
			t.Fatal("expected unsupported-type error")
		}
	})

	t.Run("writeFailure", func(t *testing.T) {
		// encoding.go Encode full path: underlying writer failure propagates.
		enc := NewEncoder(errWriter{})
		enc.SetEscapeHTML(false)
		if err := enc.Encode(gapSmallStruct{A: 1}); err == nil {
			t.Fatal("expected write error")
		}
	})

	t.Run("numberFloat64Error", func(t *testing.T) {
		// types.go Number.Float64: non-numeric text surfaces strconv's error.
		if _, err := Number("abc").Float64(); err == nil {
			t.Fatal("expected Float64 error")
		}
	})
}

// gapBadMarshaler returns invalid JSON from MarshalJSON.
type gapBadMarshaler struct{}

func (gapBadMarshaler) MarshalJSON() ([]byte, error) { return []byte(`{"a":`), nil }

// gapHTMLMarshaler emits HTML characters from MarshalJSON.
type gapHTMLMarshaler struct{}

func (gapHTMLMarshaler) MarshalJSON() ([]byte, error) { return []byte(`"<a>"`), nil }

// gapTextPtr has a pointer-receiver MarshalText; the customEncoder materializes
// a pointer for the method call when the value itself is not addressable.
type gapTextPtr struct{ V string }

func (g *gapTextPtr) MarshalText() ([]byte, error) { return []byte("ptr:" + g.V), nil }

// gapErrText returns an error from MarshalText.
type gapErrText struct{}

func (gapErrText) MarshalText() ([]byte, error) { return nil, errors.New("gap text marshal failure") }

// gapStrTagStruct pins the json:",string" tag arm of encodeStructCustom.
type gapStrTagStruct struct {
	// SA5008 is intentional: `string` on a chan field is exactly the invalid
	// combination this arm must reject (see TestCustomEncoder_Gap).
	C chan int `json:"c,string"` //nolint:staticcheck // SA5008: invalid tag pinned on purpose
}

type gapPlainChan struct {
	C chan int `json:"c"`
}

// TestCustomEncoder_Gap drives the customEncoder directly so its reflection
// and escape branches (which only run for custom encoding options) are pinned
// deterministically.
func TestCustomEncoder_Gap(t *testing.T) {
	encode := func(t *testing.T, cfg Config, v any) (string, error) {
		t.Helper()
		e := newCustomEncoder(cfg)
		defer e.close()
		return e.encode(v)
	}

	t.Run("marshalerInvalidJSON", func(t *testing.T) {
		// encoding.go writeMarshalerJSON: MarshalJSON output that is not valid
		// JSON surfaces a MarshalerError.
		if _, err := encode(t, DefaultConfig(), gapBadMarshaler{}); err == nil {
			t.Fatal("expected MarshalerError")
		}
	})

	t.Run("marshalerHTMLEscaped", func(t *testing.T) {
		// encoding.go writeMarshalerJSON: HTML-escaping applies to marshaler
		// output under EscapeHTML.
		out, err := encode(t, DefaultConfig(), gapHTMLMarshaler{})
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if !strings.Contains(out, "\\u003c") {
			t.Fatalf("output %q missing escaped <", out)
		}
	})

	t.Run("textMarshalerError", func(t *testing.T) {
		// encoding.go encodeValue: MarshalText failure surfaces a MarshalerError.
		if _, err := encode(t, DefaultConfig(), gapErrText{}); err == nil {
			t.Fatal("expected MarshalerError")
		}
	})

	t.Run("pointerReceiverTextInSlice", func(t *testing.T) {
		// encoding.go encodeValue: pointer-receiver MarshalText arm.
		out, err := encode(t, DefaultConfig(), []gapTextPtr{{V: "a"}, {V: "b"}})
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if !strings.Contains(out, "ptr:a") {
			t.Fatalf("output %q missing pointer-receiver text", out)
		}
	})

	t.Run("jsonNumberAndNumberRoots", func(t *testing.T) {
		// encoding.go encodeValue: json.Number and Number roots take the
		// number-preservation arms.
		pc := DefaultConfig()
		pc.PreserveNumbers = true
		out, err := encode(t, pc, json.Number("12.5"))
		if err != nil {
			t.Fatalf("encode json.Number: %v", err)
		}
		if strings.TrimSpace(out) != "12.5" {
			t.Fatalf("json.Number encoded to %q", out)
		}
		out, err = encode(t, pc, Number("42"))
		if err != nil {
			t.Fatalf("encode Number: %v", err)
		}
		if strings.TrimSpace(out) != "42" {
			t.Fatalf("Number encoded to %q", out)
		}
	})

	t.Run("containerAndTypedRoots", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.PreserveNumbers = true

		// []any (slice of interface elements). NOTE: fixed-size arrays are NOT
		// exercised here — encodeArray calls IsNil unconditionally and panics
		// on array kinds (production defect, reported separately).
		out, err := encode(t, cfg, []any{1, "x"})
		if err != nil {
			t.Fatalf("encode []any: %v", err)
		}
		if strings.TrimSpace(out) != "[1,\"x\"]" {
			t.Fatalf("[]any encoded to %q", out)
		}

		// Map with a non-string key exercises formatMapKey's integer arm.
		if _, err := encode(t, cfg, map[int]string{7: "x"}); err != nil {
			t.Fatalf("encode map[int]string: %v", err)
		}

		// []byte encodes base64 like encoding/json.
		out, err = encode(t, cfg, []byte("hi"))
		if err != nil {
			t.Fatalf("encode []byte: %v", err)
		}
		if !strings.Contains(out, "aGk=") {
			t.Fatalf("[]byte encoded to %q, want base64", out)
		}
	})

	t.Run("stringTagMarshalFailure", func(t *testing.T) {
		// encoding.go encodeStructCustom: a json:",string" field whose value
		// cannot be marshalled surfaces the error.
		if _, err := encode(t, DefaultConfig(), gapStrTagStruct{C: make(chan int)}); err == nil {
			t.Fatal("expected marshal error for string-tagged channel")
		}
	})

	t.Run("plainFieldMarshalFailure", func(t *testing.T) {
		// encoding.go encodeStructCustom: a plain field whose value cannot be
		// marshalled surfaces the error.
		if _, err := encode(t, DefaultConfig(), gapPlainChan{C: make(chan int)}); err == nil {
			t.Fatal("expected marshal error for channel field")
		}
	})

	t.Run("escapeStringArms", func(t *testing.T) {
		cfg := DefaultConfig()
		noEscape := cfg
		noEscape.DisableEscaping = true
		ls := string([]rune{0x2028})
		ps := string([]rune{0x2029})

		cases := []struct {
			name string
			cfg  Config
			in   string
			want string
		}{
			// encoding.go encodeString DisableEscaping arms: quote stays
			// escaped, control chars stay escaped, invalid UTF-8 becomes the
			// 6-character escape text, U+2028/U+2029 stay escaped.
			{name: "disableEscapeQuote", cfg: noEscape, in: `a"b`, want: `"a\"b"`},
			{name: "disableEscapeControl", cfg: noEscape, in: "a\x01b", want: "\"a\\u0001b\""},
			{name: "disableEscapeBadUTF8", cfg: noEscape, in: "a\xffb", want: "\"a\\ufffdb\""},
			{name: "disableEscapeLS", cfg: noEscape, in: "a" + ls, want: "\"a\\u2028\""},
			{name: "disableEscapePS", cfg: noEscape, in: "a" + ps, want: "\"a\\u2029\""},
			// encoding.go encodeString escaping branch: invalid UTF-8 becomes
			// the 6-character escape text (not the raw U+FFFD bytes).
			{name: "escapeBadUTF8", cfg: cfg, in: "a\xffb", want: "\"a\\ufffdb\""},
			// encoding.go escapeRune arms: backslash, bell, form feed, and
			// carriage return.
			{name: "escapeBackslash", cfg: cfg, in: `a\b`, want: `"a\\b"`},
			{name: "escapeBell", cfg: cfg, in: "a\bb", want: `"a\bb"`},
			{name: "escapeFormFeed", cfg: cfg, in: "a\fb", want: `"a\fb"`},
			{name: "escapeCR", cfg: cfg, in: "a\rb", want: `"a\rb"`},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				e := newCustomEncoder(tc.cfg)
				defer e.close()
				if err := e.encodeString(tc.in); err != nil {
					t.Fatalf("encodeString: %v", err)
				}
				if got := e.buffer.String(); got != tc.want {
					t.Fatalf("encodeString = %q, want %q", got, tc.want)
				}
			})
		}

		t.Run("escapeUnicode", func(t *testing.T) {
			// encoding.go escapeRune: EscapeUnicode escapes every non-ASCII rune.
			eu := DefaultConfig()
			eu.EscapeUnicode = true
			e := newCustomEncoder(eu)
			defer e.close()
			if err := e.encodeString("a" + string([]rune{0xE9}) + "b"); err != nil {
				t.Fatalf("encodeString: %v", err)
			}
			if got := e.buffer.String(); !strings.Contains(got, "\\u00e9") {
				t.Fatalf("escapeUnicode output = %q", got)
			}
		})
	})

	t.Run("truncateFloatPrecision", func(t *testing.T) {
		// encoding.go truncateFloat: precision below the formatted width
		// truncates the decimal digits.
		e := newCustomEncoder(DefaultConfig())
		defer e.close()
		if got := e.truncateFloat(3.14159, 2, 64); got != "3.14" {
			t.Fatalf("truncateFloat = %q, want 3.14", got)
		}
	})

	t.Run("depthLimit", func(t *testing.T) {
		// encoding.go encodeValue: depth beyond the configured limit errors.
		cfg := DefaultConfig()
		cfg.MaxDepth = 2
		deep := any([]any{[]any{[]any{1}}})
		if _, err := encode(t, cfg, deep); err == nil {
			t.Fatal("expected depth-limit error")
		}
	})
}

// gapDeepNode builds a deeply nested struct chain for depth-limit tests.
type gapDeepNode struct {
	Name  string       `json:"name"`
	Child *gapDeepNode `json:"child,omitempty"`
}

func gapDeepChain(n int) *gapDeepNode {
	root := &gapDeepNode{Name: "n0"}
	cur := root
	for i := 1; i < n; i++ {
		cur.Child = &gapDeepNode{Name: fmt.Sprintf("n%d", i)}
		cur = cur.Child
	}
	return root
}

// TestProcessor_Gap_EncodeDepthAndFields pins processor-level encode branches:
// typed-value depth rejection on Marshal and ToJSONL, EncodeFields filtering,
// and Unmarshal's validation arms.
func TestProcessor_Gap_EncodeDepthAndFields(t *testing.T) {
	t.Run("marshalDepthLimit", func(t *testing.T) {
		// encoding.go fastEncodeSimpleToBytes: a typed value deeper than
		// MaxDepth falls back to the full encoder, which reports the depth error.
		cfg := DefaultConfig()
		cfg.MaxDepth = 2
		if _, err := Marshal(gapDeepChain(6), cfg); err == nil {
			t.Fatal("expected depth-limit error")
		}
	})

	t.Run("toJSONLDepthLimit", func(t *testing.T) {
		// encoding.go fastEncodeSimpleToBuffer: same depth rejection per item.
		cfg := DefaultConfig()
		cfg.MaxDepth = 2
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		if _, err := p.ToJSONL([]any{gapDeepChain(6)}, cfg); err == nil {
			t.Fatal("expected depth-limit error")
		}
	})

	t.Run("encodeFieldsNonObject", func(t *testing.T) {
		// encoding.go EncodeFields: non-object values cannot be field-filtered.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		if _, err := p.EncodeFields(42, []string{"a"}); err == nil {
			t.Fatal("expected type-mismatch error")
		}
	})

	t.Run("encodeFieldsMissingField", func(t *testing.T) {
		// encoding.go EncodeFields: requested fields absent from the object are
		// simply not present in the output.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		out, err := p.EncodeFields(map[string]any{"a": 1, "b": 2}, []string{"a", "zz"})
		if err != nil {
			t.Fatalf("EncodeFields: %v", err)
		}
		if !strings.Contains(out, `"a":1`) || strings.Contains(out, `"zz"`) {
			t.Fatalf("EncodeFields = %s", out)
		}
	})

	t.Run("unmarshalInvalidJSON", func(t *testing.T) {
		// encoding.go Unmarshal: input validation runs before the stdlib call.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		if err := p.Unmarshal([]byte("notjson"), &map[string]any{}); err == nil {
			t.Fatal("expected invalid-JSON error")
		}
	})

	t.Run("unmarshalSkipValidationSize", func(t *testing.T) {
		// encoding.go Unmarshal: SkipValidation keeps the essential size check.
		p, err := New(Config{SkipValidation: true, MaxJSONSize: 10})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		if err := p.Unmarshal(bytes.Repeat([]byte("a"), 64), &map[string]any{}); err == nil {
			t.Fatal("expected size error")
		}
	})
}
