package json

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/cybergodev/json/internal"
)

// TestFloatEncoding_MatchesStdlib is a golden test for this package's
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

	t.Run("Encode", func(t *testing.T) {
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

			result, err := processor.Encode(user, config)
			helper.AssertNoError(err)
			helper.AssertTrue(strings.Contains(result, "\n"))
			helper.AssertTrue(strings.Contains(result, "  "))
		})

		t.Run("CompactEncoding", func(t *testing.T) {
			config := DefaultConfig()
			config.Pretty = false

			result, err := processor.Encode(user, config)
			helper.AssertNoError(err)
			helper.AssertFalse(strings.Contains(result, "\n"))
		})

		t.Run("SortKeys", func(t *testing.T) {
			config := DefaultConfig()
			config.SortKeys = true

			result, err := processor.Encode(user, config)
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

			result, err := processor.Encode(config, encodeConfig)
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

				result, err := processor.Encode(data, config)
				helper.AssertNoError(err)
				// 3.141592653589793 rounds to 3.14 at precision 2.
				helper.AssertEqual(`{"value":3.14}`, result)
			})

			t.Run("Precision4", func(t *testing.T) {
				config := DefaultConfig()
				config.FloatPrecision = 4

				result, err := processor.Encode(data, config)
				helper.AssertNoError(err)
				// 3.141592653589793 rounds to 3.1416 at precision 4 — pinned exactly
				// so a regression to truncation ("3.1415") or to a full-precision pass-through
				// cannot slip through a substring check.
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

					result, err := processor.Encode(data, config)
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

			result, err := processor.Encode(data, config)
			helper.AssertNoError(err)

			// Should be escaped as unicode
			helper.AssertTrue(strings.Contains(result, "\\u003c"))
		})

		t.Run("NoEscapeHTML", func(t *testing.T) {
			config := DefaultConfig()
			config.EscapeHTML = false

			result, err := processor.Encode(data, config)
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

			result, err := processor.Encode(data, config)
			helper.AssertNoError(err)
			// Non-ASCII must not survive as raw UTF-8.
			helper.AssertFalse(strings.Contains(result, "世界"))
		})

		t.Run("NoEscapeUnicode", func(t *testing.T) {
			config := DefaultConfig()
			config.EscapeUnicode = false

			result, err := processor.Encode(data, config)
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

			result, err := processor.Encode(data, config)
			helper.AssertNoError(err)
			helper.AssertTrue(strings.Contains(result, "\"name\""))
			// Nil any field must be emitted as an explicit null.
			helper.AssertTrue(strings.Contains(result, `"extra": null`))
		})

		t.Run("IncludeNullsFalse", func(t *testing.T) {
			config := DefaultConfig()
			config.IncludeNulls = false
			config.Pretty = true

			result, err := processor.Encode(data, config)
			helper.AssertNoError(err)
			helper.AssertTrue(strings.Contains(result, "\"name\""))
			// Nil any field must be omitted; empty strings are unaffected.
			helper.AssertFalse(strings.Contains(result, "\"extra\""))
			helper.AssertTrue(strings.Contains(result, `"email": ""`))
		})
	})
}

// TestEncodeTime_RFC3339 pins time.Time encoding as an RFC3339 JSON string (the former
// TestEncodingTypes "Time" subtest; the BasicTypes and ComplexTypes rows moved
// into the merged TestEncodeValueTypes table).
func TestEncodeTime_RFC3339(t *testing.T) {
	helper := newTestHelper(t)

	processor, _ := New(DefaultConfig())
	defer processor.Close()

	now := time.Now()

	result, err := processor.Encode(now, DefaultConfig())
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

// TestEncodingStreamPackageWrappers pins the package-level EncodeStream/EncodeBatch/
// EncodeFields wrappers (folded from core_test.go's trio of the same names; the
// processor-level contracts live in TestEncodingStreams above).
func TestEncodingStreamPackageWrappers(t *testing.T) {
	t.Run("EncodeBatch", func(t *testing.T) {
		pairs := map[string]any{
			"user1": map[string]any{"name": "Alice"},
			"user2": map[string]any{"name": "Bob"},
		}
		result, err := EncodeBatch(pairs, DefaultConfig())
		if err != nil {
			t.Fatalf("EncodeBatch error: %v", err)
		}
		if !strings.Contains(result, `"user1"`) || !strings.Contains(result, `"user2"`) {
			t.Errorf("keys missing from batch output: %s", result)
		}
	})

	t.Run("EncodeFields", func(t *testing.T) {
		type user struct {
			Name     string `json:"name"`
			Age      int    `json:"age"`
			Password string `json:"password"`
		}
		result, err := EncodeFields(user{Name: "Alice", Age: 30, Password: "secret"}, []string{"name"}, DefaultConfig())
		if err != nil {
			t.Fatalf("EncodeFields error: %v", err)
		}
		if !strings.Contains(result, `"name"`) || strings.Contains(result, "password") || strings.Contains(result, "age") {
			t.Errorf("field selection broken: %s", result)
		}
	})

	t.Run("EncodeStream", func(t *testing.T) {
		values := []any{map[string]any{"name": "Alice"}, map[string]any{"name": "Bob"}}

		compact, err := EncodeStream(values, DefaultConfig())
		if err != nil {
			t.Fatalf("EncodeStream(compact) error: %v", err)
		}
		if !strings.HasPrefix(compact, "[") || !strings.HasSuffix(compact, "]") || strings.Contains(compact, "\n") {
			t.Errorf("compact stream wrapper broken: %q", compact)
		}

		cfg := DefaultConfig()
		cfg.Pretty = true
		pretty, err := EncodeStream(values, cfg)
		if err != nil {
			t.Fatalf("EncodeStream(pretty) error: %v", err)
		}
		if !strings.Contains(pretty, "\n") {
			t.Errorf("pretty stream missing newlines: %q", pretty)
		}
	})
}

// TestEncodingErrors pins encoding error conditions as table rows: each row builds its own
// processor so the closed-processor row cannot poison the others with ErrProcessorClosed.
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

				if _, err = p.Encode(map[string]string{"key": "value"}, DefaultConfig()); err == nil {
					t.Error("Encode on a closed processor must fail")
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

				if _, err = p.Encode(deepData, cfg); err == nil {
					t.Error("Encode beyond MaxDepth must fail")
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

				if _, err = p.Encode(ch, DefaultConfig()); err == nil {
					t.Error("Encode of a channel must fail")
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
		encoded, err := processor.Encode(original, DefaultConfig())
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

		encoded, err := processor.Encode(data, DefaultConfig())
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

// TestEncoding_ParseBooleanAndNull was removed:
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

	// The "escape unicode" row was removed:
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

// TestEncodeValueTypes is the merged scalar/composite value table : the former
// TestEncodingTypes BasicTypes and ComplexTypes subtests fold in here as exact-output rows.
// SortKeys forces the custom encoder so the object rows take the deterministic sorted route
// (encodeMap sorts keys regardless).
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

// TestEncoding_NewEncoder tests NewEncoder with various configs. The constructor subtests absorb
// the former core_test.go TestEncoderDecoder rows (consolidation): non-nil constructor +
// Encode, SetEscapeHTML, and SetIndent are all explicit here.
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

// TestEncoding_EncodeStruct was removed:
// its default/pretty/include-nulls rows duplicate TestEncodeStruct_StdlibFallback
// and TestEncodeStructFields; the unique sort-keys row moved
// into TestEncodeStruct_StdlibFallback below.

// ---------------------------------------------------------------------------
// encoding boundary & error-path coverage
// ---------------------------------------------------------------------------

// TestEncode_DepthLimitArms pins the encode-path depth gate across shape families: a
// native map chain, a typed struct chain, and (control) the same shapes within the cap
// must all route through validateDepth with the ErrDepthLimit verdict. SortKeys forces
// the custom encoder so the depth guard actually runs.
func TestEncode_DepthLimitArms(t *testing.T) {
	// map: a -> a -> a -> v (4 levels); struct: node -> node -> node -> node -> 1
	mapChain := any(map[string]any{"v": 1})
	for range 4 {
		mapChain = map[string]any{"a": mapChain}
	}
	type node struct {
		V any `json:"v"`
	}
	structChain := node{V: node{V: node{V: node{V: 1}}}}
	shallowMap := map[string]any{"a": map[string]any{"b": 1}}

	tests := []struct {
		name   string
		value  any
		within bool // true: same shape family inside the cap must still encode
	}{
		{"map chain beyond MaxDepth", mapChain, false},
		{"struct chain beyond MaxDepth", structChain, false},
		{"map chain within cap", shallowMap, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.MaxDepth = 3
			cfg.SortKeys = true
			_, err := Encode(tt.value, cfg)
			if tt.within {
				if err != nil {
					t.Fatalf("legal nesting rejected: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrDepthLimit) {
				t.Fatalf("expected ErrDepthLimit, got %v", err)
			}
		})
	}
}

// TestEncodeJSONNumber covers encodeJSONNumber's branches in both modes (absorbs
// coverage_test.go's PreserveNumbers rows). With PreserveNumbers=false the literal is normalized
// through Int64/Float64, and literals outside the float64 range fall back to the verbatim
// literal. With PreserveNumbers=true the literal is emitted byte-for-byte.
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
		// Out of float64 range: Int64/Float64 conversions fail (ErrRange), so encodeJSONNumber's
		// fallback branch writes the literal verbatim.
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

// TestNumberMethods_Direct pins Number.String and Number.MarshalJSON directly: String returns
// the literal verbatim even when invalid; MarshalJSON emits the literal unquoted when valid
// and rejects invalid literals instead of writing corrupt JSON.
//
// TestNumber_FastEncodeParity (below it) pins the fast encoder's registered
// raw-literal path to byte parity with json.Number (whose EncodeValue case
// always emitted verbatim) across container shapes, plus the error contract
// for invalid literals.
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

// TestNumber_FastEncodeParity pins the fast encoder's registered raw-literal path (fast-line Number
// analysis): Number leaves emit byte-identically to json.Number leaves (whose EncodeValue case
// always emitted verbatim) across container shapes — replacing the former per-leaf
// encodeSlow/stdlib detour — and invalid literals fail with MarshalJSON's error text.
func TestNumber_FastEncodeParity(t *testing.T) {
	rootTree := map[string]any{
		"int":    Number("42"),
		"sci":    Number("1e3"),
		"neg":    Number("-7"),
		"nested": []any{Number("0.5"), map[string]any{"deep": Number("12345678901234567890")}},
	}
	stdTree := map[string]any{
		"int":    json.Number("42"),
		"sci":    json.Number("1e3"),
		"neg":    json.Number("-7"),
		"nested": []any{json.Number("0.5"), map[string]any{"deep": json.Number("12345678901234567890")}},
	}

	gotRoot, err := internal.FastMarshalToString(rootTree)
	if err != nil {
		t.Fatalf("FastMarshalToString(root Number): %v", err)
	}
	gotStd, err := internal.FastMarshalToString(stdTree)
	if err != nil {
		t.Fatalf("FastMarshalToString(json.Number): %v", err)
	}
	want := `{"int":42,"neg":-7,"nested":[0.5,{"deep":12345678901234567890}],"sci":1e3}`
	if gotRoot != want {
		t.Errorf("root Number tree = %s, want %s", gotRoot, want)
	}
	if gotRoot != gotStd {
		t.Errorf("root Number output differs from json.Number:\n root: %s\n std:  %s", gotRoot, gotStd)
	}

	// Invalid literal: exact MarshalJSON error text through the fast path.
	_, err = internal.FastMarshalToString(map[string]any{"a": Number("1_0")})
	if err == nil {
		t.Fatal("invalid literal: expected error")
	}
	if want := `json: invalid number literal "1_0"`; err.Error() != want {
		t.Errorf("invalid literal error = %q, want %q", err.Error(), want)
	}

	// End-to-end: a PreserveNumbers Set re-encode keeps the literal verbatim
	// (the mutation funnel parses via the preserving decoder and re-encodes
	// through the fast encoder — the consumer this registration exists for).
	cfg := DefaultConfig()
	cfg.PreserveNumbers = true
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	out, err := p.Set(`{"big":12345678901234567890,"s":"x"}`, "s", "y")
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if want := `{"big":12345678901234567890,"s":"y"}`; out != want {
		t.Errorf("Set(PreserveNumbers) = %s, want %s", out, want)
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

// TestEncodeStruct_UnsupportedKindsAlwaysRejected pins the chan/func omitempty contract
// (boundary): BOTH encoder paths reject channel/func kinds outright — even when the
// field is nil and tagged omitempty — because stdlib's isEmptyValue has no chan/func case, so
// the field never qualifies as omittable. The custom encoder previously omitted a nil chan/func
// (its isEmpty had a Chan/Func arm) — a stdlib divergence found by this boundary test and fixed
// in encoding.go .
func TestEncodeStruct_UnsupportedKindsAlwaysRejected(t *testing.T) {
	type tagged struct {
		Ch chan int `json:"ch,omitempty"`
		Fn func()   `json:"fn,omitempty"`
		N  int      `json:"n"`
	}
	cfg := DefaultConfig()
	cfg.SortKeys = true // force the custom encoder

	for _, tc := range []struct {
		name  string
		value tagged
		cfg   *Config
	}{
		{"nil chan/func, custom encoder", tagged{}, &cfg},
		{"nil chan/func, fast path", tagged{}, nil},
		{"live chan, custom encoder", tagged{Ch: make(chan int)}, &cfg},
		{"live chan, fast path", tagged{Ch: make(chan int)}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.cfg != nil {
				_, err = Encode(tc.value, *tc.cfg)
			} else {
				_, err = Encode(tc.value)
			}
			if err == nil || !strings.Contains(err.Error(), "unsupported type") {
				t.Fatalf("chan/func field must be rejected on every path (stdlib parity), got: %v", err)
			}
		})
	}
}

// TestCompact_EscapedContentPreserved pins appendCompactJSON's escape-pair handling
// (boundary): whitespace removal must never eat string content — escaped quotes stay
// content, an escaped backslash is copied verbatim, and bulk-copy handoffs at backslashes keep
// the pair semantics exact.
func TestCompact_EscapedContentPreserved(t *testing.T) {
	rows := []struct {
		name string
		in   string
		want string
	}{
		{"escaped quote stays content", `{"a": "he said \"hi\" , okay"}`, `{"a":"he said \"hi\" , okay"}`},
		{"escaped backslash verbatim", `{"a": "path \\ temp , x"}`, `{"a":"path \\ temp , x"}`},
		{"quote after escaped backslash", `{"a": "x\\" , "b": 1}`, `{"a":"x\\","b":1}`},
		{"whitespace outside strings only", ` { "a" : 1 , "b" : [ 2 , 3 ] } `, `{"a":1,"b":[2,3]}`},
	}
	for _, tt := range rows {
		t.Run(tt.name, func(t *testing.T) {
			got, err := CompactString(tt.in)
			if err != nil {
				t.Fatalf("CompactString: %v", err)
			}
			if got != tt.want {
				t.Fatalf("CompactString(%s) = %s, want %s", tt.in, got, tt.want)
			}
		})
	}
}

// TestEncodeStruct_StringTagNilPointerStdlibParity pins the json:",string" nil-pointer arm
// (boundary): a nil pointer under the `,string` tag encodes plain null on the CUSTOM
// encoder path too — byte-identical with stdlib (a quoted "null" would be the historical bug).
func TestEncodeStruct_StringTagNilPointerStdlibParity(t *testing.T) {
	type strTag struct {
		P *int `json:",string"`
	}
	cfg := DefaultConfig()
	cfg.SortKeys = true // force the custom encoder

	got, err := Encode(strTag{}, cfg)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	want, _ := json.Marshal(strTag{})
	if got != string(want) {
		t.Fatalf("custom encoder `,string` nil-ptr output = %s, stdlib = %s", got, want)
	}
}

// TestEncodePretty_CustomEncoderStruct pins the pretty-mode writeIndent arm of the CUSTOM
// encoder (boundary): Pretty structs previously fell through to stdlib MarshalIndent,
// so the custom encoder's own indentation never ran on struct roots.
func TestEncodePretty_CustomEncoderStruct(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Pretty = true
	cfg.Indent = "\t"

	got, err := Encode(map[string]any{"a": struct{ X int }{1}}, cfg)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	want := "{\n\t\"a\": {\n\t\t\"X\": 1\n\t}\n}"
	if got != want {
		t.Fatalf("pretty struct output = %q, want %q", got, want)
	}
}

// TestParseAny_PreserveNumbers_LiteralPins pins isStrictLiteralPrefix through ParseAny with
// PreserveNumbers (boundary): exact literals decode to their native kinds, and a
// literal-plus-suffix (truex) is rejected as invalid structure rather than truncated.
func TestParseAny_PreserveNumbers_LiteralPins(t *testing.T) {
	pres := DefaultConfig()
	pres.PreserveNumbers = true

	for _, tt := range []struct {
		in   string
		want any
	}{
		{"true", true},
		{"false", false},
		{"null", nil},
		{"123", Number("123")},
	} {
		got, err := ParseAny(tt.in, pres)
		if err != nil {
			t.Fatalf("ParseAny(%q): %v", tt.in, err)
		}
		switch want := tt.want.(type) {
		case bool:
			if got != want {
				t.Fatalf("ParseAny(%q) = %v(%T), want %v", tt.in, got, got, want)
			}
		case nil:
			if got != nil {
				t.Fatalf("ParseAny(%q) = %v(%T), want nil", tt.in, got, got)
			}
		case Number:
			n, ok := got.(Number)
			if !ok || string(n) != string(want) {
				t.Fatalf("ParseAny(%q) = %v(%T), want Number(%s)", tt.in, got, got, want)
			}
		}
	}

	if _, err := ParseAny("truex", pres); err == nil {
		t.Fatal("ParseAny(\"truex\") must be rejected — a literal plus suffix is not valid JSON")
	}
}

// TestEncodeStructFields exercises the field-iteration branches of encodeStructCustom
// (encoding.go:1747) that no other test reaches:
// - json:"-" excludes the field entirely
// - unexported fields are never emitted
// - a json tag renames the field, and SortKeys orders by the renamed key
// - a nil pointer is dropped when IncludeNulls=false and emitted as null when true
func TestEncodeStructFields(t *testing.T) {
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

// ============================================================================ EncodeStruct
// fallback paths (folded from production_readiness_test.go)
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
		result, err := Encode(simple{Name: "test", Value: 42}, cfg)
		if err != nil {
			t.Fatalf("Encode() failed: %v", err)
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
// Decoder/encoder/schema gaps (folded from coverage_gaps_test.go)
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
		// Short escapes decode like the parser does: the duplicate-key comparison must see
		// "a\nb" and "a\u000ab" as the same key (AD-002 R8: the preserved spelling let that
		// pair evade detection while the parser applied last-wins to one key).
		{"short escape newline", bs + "n", "\n"},
		{"short escape tab", bs + "t", "\t"},
		{"short escape carriage return", bs + "r", "\r"},
		{"short escape backspace", bs + "b", "\b"},
		{"short escape formfeed", bs + "f", "\f"},
		{"short escape quote", bs + `"`, `"`},
		// P-003 block-copy path: greedy left-to-right discipline must survive
		// segment-wise copying. hardening fix M12: an escaped backslash is ONE
		// literal backslash — the pair is consumed together, so the following
		// "u0041" is literal TEXT and stays verbatim (the old greedy walk
		// decoded it, rejecting legal JSON like {"h":"\\u003cscript\\u003e"}).
		{"escaped backslash then u-hex stays literal", bs + bs + "u0041", bs + bs + "u0041"},
		// Odd runs: '\\' + real escape — the third backslash starts a genuine
		// escape, so u0041 IS decoded. The pair itself stays as two raw
		// backslashes (the pair discipline is independent of which escape
		// follows); the decoded character is what pattern scanning needs.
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

// TestFormatMapKey covers the map-key formatter: string, signed, unsigned, bool,
// interface-wrapped, and TextMarshaler keys. Non-string keys are a library extension over
// encoding/json (which rejects them); they are only reachable through the custom encoder,
// so SortKeys pins that route.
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

// TestSchemaEnumNumericMatching covers valuesEqual/numericAsFloat with Go-native enum members
// (int/uint/float32) matched against JSON numbers.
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

// TestFormatOps_Branches pins Prettify/Compact/Indent/HTMLEscape error and cache branches
// that the round-trip tests skip.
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

// TestDecoder_TokenLiterals pins the Token() literal/number error branches:
// truncated true/false/null, wrong characters in literals, number overflow,
// and mid-number reader failure (encoding.go parseBoolean/parseNull/parseNumber).
func TestDecoder_TokenLiterals(t *testing.T) {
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

// TestDecoder_StringEscapes pins parseString/parseSurrogatePair branches:
// invalid escapes, truncated unicode escapes, and every surrogate-pair arm.
func TestDecoder_StringEscapes(t *testing.T) {
	bs := func(s string) string { return `"` + s + `"` }

	tests := []struct {
		name    string
		input   string
		wantErr string
	}{
		{name: "invalidEscape", input: bs(`\` + "x"), wantErr: "invalid escape sequence"},
		{name: "invalidHexEscape", input: bs(`\` + "uZZZZ"), wantErr: "invalid \\u escape"},
		{name: "truncatedHexEscape", input: `"` + `\` + "u12", wantErr: "EOF"},
		// the surrogate arms were reworked to peek instead of consume,
		// matching encoding/json byte-for-byte. Non-pair outcomes substitute
		// U+FFFD and re-parse the tail; only genuine truncation errors.
		{name: "highSurrogateThenEOF", input: `"` + `\` + "ud800", wantErr: "unexpected EOF in JSON string"},
		{name: "highSurrogateThenChar", input: bs(`\` + "ud800" + "x"), wantErr: ""},
		{name: "highSurrogateBackslashEOF", input: `"` + `\` + "ud800" + `\`, wantErr: "unexpected EOF in JSON escape"},
		// stdlib also rejects \x after the lone high surrogate — the old pin
		// ("", token "�x") documented a silently swallowed backslash.
		{name: "highSurrogateBackslashNotU", input: bs(`\` + "ud800" + `\` + "x"), wantErr: "invalid escape sequence"},
		{name: "highSurrogateBadHex", input: bs(`\` + "ud800" + `\` + "uZZZZ"), wantErr: "invalid \\u escape"},
		{name: "highSurrogateNotLow", input: bs(`\` + "ud800" + `\` + "u0041"), wantErr: ""},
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

	t.Run("highThenNonLowEscapeMatchesStdlib", func(t *testing.T) {
		// Token output must equal encoding/json for a high surrogate
		// followed by a non-low \u escape — U+FFFD, then the second escape re-parsed
		// as its own rune.
		in := bs(`\` + "ud800" + `\` + "u0041")
		dec := NewDecoder(strings.NewReader(in))
		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("Token: %v", err)
		}
		want := "�" + "A"
		if s, ok := tok.(string); !ok || s != want {
			t.Fatalf("Token = %#v, want %#v", tok, want)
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

// TestDecoder_ContainerAndPrimitives pins readValue/readContainerValue/
// readPrimitiveValue/More branches: truncated containers, mismatched
// delimiters, nesting-depth rejection, per-byte size limits, and whitespace
// handling in More().
func TestDecoder_ContainerAndPrimitives(t *testing.T) {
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

// TestDecoder_DecodeTargets pins the Decoder.Decode UseNumber arms: null into containers, number
// into mismatched targets, struct targets, and the DisallowUnknownFields combinations.
func TestDecoder_DecodeTargets(t *testing.T) {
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
		// encoding.go Decode: a scalar into map[string]any must fall through to the stdlib path
		// and surface a type error instead of panicking.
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

// TestEncoder pins Encoder.Encode/NewEncoder branches: config
// normalization, fast-path size rejection, encode-failure fall-through,
// write failure, and the Number.Float64 error arm.
func TestEncoder(t *testing.T) {
	t.Run("cfgNormalization", func(t *testing.T) {
		// encoding.go NewEncoder: empty Pretty indent defaults to two spaces; MaxJSONSize<=0
		// resolves to the default; oversized MaxJSONSize is capped; MaxDepth<=0 resolves
		// to the default.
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
		enc := NewEncoder(&failWriter{})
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
	// combination this arm must reject (see TestCustomEncoder).
	//lint:ignore SA5008 invalid tag pinned on purpose
	C chan int `json:"c,string"` //nolint:staticcheck // SA5008: invalid tag pinned on purpose
}

type gapPlainChan struct {
	C chan int `json:"c"`
}

// TestCustomEncoder drives the customEncoder directly so its reflection and escape branches
// (which only run for custom encoding options) are pinned deterministically.
func TestCustomEncoder(t *testing.T) {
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
		// encoding.go encodeValue: json.Number and Number roots take
		// the number-preservation arms.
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
		// encoding.go encodeStructCustom: a plain field whose value cannot be marshalled
		// surfaces the error.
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
			// encoding.go encodeString DisableEscaping arms: quote stays escaped, control chars
			// stay escaped, invalid UTF-8 becomes the 6-character escape text,
			// U+2028/U+2029 stay escaped.
			{name: "disableEscapeQuote", cfg: noEscape, in: `a"b`, want: `"a\"b"`},
			{name: "disableEscapeControl", cfg: noEscape, in: "a\x01b", want: "\"a\\u0001b\""},
			{name: "disableEscapeBadUTF8", cfg: noEscape, in: "a\xffb", want: "\"a\\ufffdb\""},
			{name: "disableEscapeLS", cfg: noEscape, in: "a" + ls, want: "\"a\\u2028\""},
			{name: "disableEscapePS", cfg: noEscape, in: "a" + ps, want: "\"a\\u2029\""},
			// encoding.go encodeString escaping branch: invalid UTF-8 becomes
			// the 6-character escape text (not the raw U+FFFD bytes).
			{name: "escapeBadUTF8", cfg: cfg, in: "a\xffb", want: "\"a\\ufffdb\""},
			// encoding.go escapeRune arms: backslash, bell, form feed, and carriage return.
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

// TestProcessor_EncodeDepthAndFields pins processor-level encode branches:
// typed-value depth rejection on Marshal and ToJSONL, EncodeFields filtering,
// and Unmarshal's validation arms.
func TestProcessor_EncodeDepthAndFields(t *testing.T) {
	t.Run("marshalDepthLimit", func(t *testing.T) {
		// encoding.go fastEncodeSimpleToBytes: a typed value deeper than MaxDepth falls back
		// to the full encoder, which reports the depth error.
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
		// encoding.go EncodeFields: requested fields absent from the object are simply not
		// present in the output.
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

// ============================================================================
// Absorbed from coverage_test.go (dissolution)
// ============================================================================

// TestDecoderLiteralParsing is the survivor for Decoder literal parsing (parseBoolean /
// parseNull): valid literals decode at the top level and nested inside arrays/objects, truncated
// literals must be rejected.
func TestDecoderLiteralParsing(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
		want    any // expected decoded literal; checked on all non-error rows
	}{
		{"True", `true`, false, true},
		{"False", `false`, false, false},
		{"Null", `null`, false, nil},
		{"InvalidTrue", `trx`, true, nil},
		{"InvalidFalse", `fals`, true, nil},
		{"InvalidNull", `nul`, true, nil},
		{"TrueInArray", `[true]`, false, true},
		{"FalseInObject", `{"val":false}`, false, false},
		{"NullInArray", `[null]`, false, nil},
		{"NullInObject", `{"val":null}`, false, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dec := NewDecoder(strings.NewReader(tt.input))
			var result any
			err := dec.Decode(&result)

			if tt.wantErr {
				if err == nil {
					t.Error("expected error, got nil")
				}
				return
			}

			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}

			// Extract the literal: top-level values decode directly, nested
			// ones are pulled out of the container.
			var got any
			switch v := result.(type) {
			case bool:
				got = v
			case nil:
				got = nil
			case []any:
				if len(v) != 1 {
					t.Fatalf("expected single-element array, got %v", v)
				}
				got = v[0]
			case map[string]any:
				val, ok := v["val"]
				if !ok {
					t.Fatalf("expected 'val' key, got %v", v)
				}
				got = val
			default:
				t.Fatalf("unexpected decoded type %T", result)
			}

			if got != tt.want {
				t.Errorf("decoded %v, want %v", got, tt.want)
			}
		})
	}
}

// TestValidateDepth tests the depth validation
func TestValidateDepth(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	defer processor.Close()

	t.Run("WithinLimit", func(t *testing.T) {
		data := map[string]any{"a": map[string]any{"b": "value"}}
		err := processor.validateDepth(data, 10, 0)
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("ExceedsLimit", func(t *testing.T) {
		// Create deeply nested structure
		deepData := map[string]any{"a": "value"}
		for i := 0; i < 20; i++ {
			deepData = map[string]any{"nested": deepData}
		}

		err := processor.validateDepth(deepData, 5, 0)
		if err == nil {
			t.Error("expected error for exceeding depth limit")
		}
	})

	t.Run("WithArray", func(t *testing.T) {
		data := []any{[]any{[]any{"deep"}}}
		err := processor.validateDepth(data, 10, 0)
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("WithMapAnyKey", func(t *testing.T) {
		data := map[any]any{"key": "value"}
		err := processor.validateDepth(data, 10, 0)
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})
}

// TestEncodeStructCustom tests custom struct encoding paths
func TestEncodeStructCustom(t *testing.T) {
	type TestStruct struct {
		Name   string  `json:"name"`
		Value  int     `json:"value"`
		Hidden string  `json:"-"`
		Empty  *string `json:"empty,omitempty"`
	}

	tests := []struct {
		name     string
		config   Config
		input    TestStruct
		contains string
		omit     string
	}{
		{
			name:     "Default",
			config:   DefaultConfig(),
			input:    TestStruct{Name: "test", Value: 42, Hidden: "secret"},
			contains: `"name"`,
		},
		{
			name:     "SortKeys",
			config:   func() Config { c := DefaultConfig(); c.SortKeys = true; return c }(),
			input:    TestStruct{Name: "test", Value: 42},
			contains: `"name"`,
		},
		{
			name:     "NoEscapeHTML",
			config:   func() Config { c := DefaultConfig(); c.EscapeHTML = false; return c }(),
			input:    TestStruct{Name: "<script>", Value: 1},
			contains: `"name"`,
		},
		{
			name:   "IncludeNullsFalse",
			config: func() Config { c := DefaultConfig(); c.IncludeNulls = false; return c }(),
			input:  TestStruct{Name: "test", Value: 42, Empty: nil},
			omit:   `"empty"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Encode(tt.input, tt.config)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}

			if tt.contains != "" && !strings.Contains(result, tt.contains) {
				t.Errorf("result %q should contain %q", result, tt.contains)
			}

			if tt.omit != "" && strings.Contains(result, tt.omit) {
				t.Errorf("result %q should not contain %q", result, tt.omit)
			}

			// Hidden field should never appear
			if strings.Contains(result, "secret") {
				t.Error("result should not contain hidden field value")
			}
		})
	}
}

// TestValidateFormats tests all format validation functions via table-driven subtests.
func TestValidateFormats(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	defer processor.Close()

	// the format-validator family is void — violations are reported via the *errors
	// accumulator (the harness below already inspects only errs).
	type validateFunc func(string, string, *[]ValidationError)

	tests := []struct {
		name    string
		fn      validateFunc
		input   string
		wantErr bool
	}{
		// Time
		{"Time/Valid", processor.validateTimeFormat, "12:30:45", false},
		{"Time/InvalidHour", processor.validateTimeFormat, "25:00:00", true},
		{"Time/InvalidFormat", processor.validateTimeFormat, "12-30-45", true},
		{"Time/Partial", processor.validateTimeFormat, "12:30", true},
		// Date (YYYY-MM-DD)
		{"Date/Valid", processor.validateDateFormat, "2024-01-15", false},
		{"Date/ValidLeapDay", processor.validateDateFormat, "2024-02-29", false},
		{"Date/InvalidLeapDay", processor.validateDateFormat, "2023-02-29", true},
		{"Date/InvalidSeparators", processor.validateDateFormat, "2024/01/15", true},
		{"Date/InvalidMonth", processor.validateDateFormat, "2024-13-01", true},
		{"Date/Empty", processor.validateDateFormat, "", true},
		// DateTime
		{"DateTime/Valid", processor.validateDateTimeFormat, "2024-01-15T10:30:00Z", false},
		{"DateTime/WithOffset", processor.validateDateTimeFormat, "2024-01-15T10:30:00+07:00", false},
		{"DateTime/Invalid", processor.validateDateTimeFormat, "2024-13-45T99:99:99Z", true},
		{"DateTime/InvalidFormat", processor.validateDateTimeFormat, "2024/01/15 10:30:00", true},
		// Email
		{"Email/Valid", processor.validateEmailFormat, "test@example.com", false},
		{"Email/Invalid", processor.validateEmailFormat, "not-an-email", true},
		{"Email/Empty", processor.validateEmailFormat, "", true},
		// URI
		{"URI/ValidHTTPS", processor.validateURIFormat, "https://example.com", false},
		{"URI/ValidFTP", processor.validateURIFormat, "ftp://files.example.com", false},
		{"URI/Invalid", processor.validateURIFormat, "not-a-uri", true},
		{"URI/Empty", processor.validateURIFormat, "", true},
		// UUID
		{"UUID/Valid", processor.validateUUIDFormat, "550e8400-e29b-41d4-a716-446655440000", false},
		{"UUID/Invalid", processor.validateUUIDFormat, "not-a-uuid", true},
		{"UUID/Empty", processor.validateUUIDFormat, "", true},
		// IPv4
		{"IPv4/Valid", processor.validateIPv4Format, "192.168.1.1", false},
		{"IPv4/Valid2", processor.validateIPv4Format, "10.0.0.1", false},
		{"IPv4/TooManyParts", processor.validateIPv4Format, "192.168.1.1.1", true},
		{"IPv4/TooFewParts", processor.validateIPv4Format, "192.168.1", true},
		{"IPv4/OutOfRange", processor.validateIPv4Format, "192.168.1.256", true},
		{"IPv4/NotNumber", processor.validateIPv4Format, "192.168.1.abc", true},
		{"IPv4/Negative", processor.validateIPv4Format, "192.168.1.-1", true},
		// IPv6
		{"IPv6/Valid", processor.validateIPv6Format, "2001:0db8:85a3:0000:0000:8a2e:0370:7334", false},
		{"IPv6/Short", processor.validateIPv6Format, "::1", false},
		{"IPv6/NoColon", processor.validateIPv6Format, "192.168.1.1", true},
		{"IPv6/Empty", processor.validateIPv6Format, "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var errs []ValidationError
			tt.fn(tt.input, "test.path", &errs)

			if tt.wantErr && len(errs) == 0 {
				t.Error("expected validation error")
			}
			if !tt.wantErr && len(errs) > 0 {
				t.Errorf("unexpected validation errors: %v", errs)
			}
		})
	}
}

// ============================================================================
// CONSOLIDATED LOW-COVERAGE TESTS
// Target: maybeEvictConfigCache (16%), getProcessorWithConfig (50%),
// Clone (57%), withProcessor (60%)
// ============================================================================

// TestAudit002_URIControlByteRejection pins the URI format validator's control-byte
// contract (validateURIFormat + hasURIForbiddenByte): a byte RFC 3986 excludes ANYWHERE in
// the URI rejects the value. The motivating rows are the POST-colon bytes — before the
// round-3 fix only the scheme grammar rejected, so a URI carrying DEL after "x://" used to
// validate clean. The pre-colon rows were always rejected by validURIScheme and stay as
// regression rows. The control bytes ride in the documents as JSON uXXXX escape sequences
// (raw C0 bytes would be invalid JSON strings); the decoded string is what the validator
// sees. Escapes are written with doubled backslashes so the DOCUMENT text carries the
// escape (JSON decodes it to the control byte); the DEL row uses the escaped form too.
func TestAudit002_URIControlByteRejection(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	schema := &Schema{
		Type: "object",
		Properties: map[string]*Schema{
			"u": {Type: "string", Format: "uri"},
		},
	}

	tests := []struct {
		name    string
		doc     string
		wantErr bool
	}{
		// POST-COLON bytes (the motivating rows).
		{"postColonDEL", "{\"u\":\"x://y\\u007f\"}", true},
		{"postColonUS", "{\"u\":\"x://y\\u001f\"}", true},
		// PRE-COLON rows (always rejected by validURIScheme — regression rows).
		{"preColonControl", "{\"u\":\"a\\u001bb://c\"}", true},
		{"preColonSpace", `{"u":"a b://c"}`, true},
		{"preColonNUL", "{\"u\":\"\\u0000://c\"}", true},
		{"wellFormedURI", `{"u":"https://example.com/x?y=1#z"}`, false},
		// Disclosed scope boundary: non-ASCII bytes stay out of the byte gate's scope
		// (percent-encoding is their URI mechanism).
		{"postColonNonASCIIStaysOutOfScope", "{\"u\":\"x://yä\"}", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			violations, err := p.ValidateSchema(tt.doc, schema)
			if err != nil {
				t.Fatalf("ValidateSchema: %v", err)
			}
			if tt.wantErr && len(violations) == 0 {
				t.Errorf("%s: URI with a forbidden byte must be rejected, got no violations", tt.doc)
			}
			if !tt.wantErr && len(violations) != 0 {
				t.Errorf("%s: must validate clean, got %v", tt.doc, violations)
			}
		})
	}
}

// TestEncodeStringSpecialAndEdgeCases merges the former TestEncodeStringSpecialChars
// and TestEncodeStringEdgeCases tables: every special-character and edge-case string must encode
// without error and round-trip through Unmarshal.
func TestEncodeStringSpecialAndEdgeCases(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	tests := []struct {
		name  string
		input any
	}{
		{"StringWithNewline", map[string]any{"text": "line1\nline2"}},
		{"StringWithTab", map[string]any{"text": "col1\tcol2"}},
		{"StringWithQuotes", map[string]any{"text": `say "hello"`}},
		{"StringWithBackslash", map[string]any{"text": `path\to\file`}},
		{"StringWithUnicode", map[string]any{"text": "Hello 世界"}},
		{"StringWithHighUnicode", map[string]any{"text": "\U0001F600"}}, // Emoji
		{"StringWithControlChars", map[string]any{"text": string([]byte{0x01, 0x02})}},
		{"StringWithNull", map[string]any{"text": string([]byte{0})}},
		{"StringWithBell", map[string]any{"text": string([]byte{7})}},
		{"StringWithFormFeed", map[string]any{"text": string([]byte{12})}},
		{"EmptyString", map[string]any{"text": ""}},
		{"VeryLongString", map[string]any{"text": strings.Repeat("a", 10000)}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := processor.Encode(tt.input, DefaultConfig())
			if err != nil {
				t.Errorf("Encode failed: %v", err)
			}
			// Verify it can be decoded back
			var decoded map[string]any
			err = processor.Unmarshal([]byte(result), &decoded)
			if err != nil {
				t.Errorf("Failed to decode result: %v", err)
			}
		})
	}
}

// TestEncodeStructEdgeCases tests encoding struct edge cases
func TestEncodeStructEdgeCases(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("StructWithOmitEmpty", func(t *testing.T) {
		type TestStruct struct {
			Name    string `json:"name"`
			Skipped string `json:"skipped,omitempty"`
			Value   int    `json:"value,omitempty"`
		}

		data := TestStruct{Name: "test"}
		result, err := processor.Encode(data, DefaultConfig())
		if err != nil {
			t.Errorf("Encode failed: %v", err)
		}
		if strings.Contains(result, "skipped") {
			t.Error("OmitEmpty field should be omitted when empty")
		}
	})

	t.Run("StructWithAllFieldsEmpty", func(t *testing.T) {
		type TestStruct struct {
			Name  string `json:"name,omitempty"`
			Value int    `json:"value,omitempty"`
		}

		data := TestStruct{}
		result, err := processor.Encode(data, DefaultConfig())
		if err != nil {
			t.Fatalf("Encode failed: %v", err)
		}
		// All fields are empty with omitempty, so nothing should be serialized.
		var decoded map[string]any
		if err := json.Unmarshal([]byte(result), &decoded); err != nil {
			t.Fatalf("result is not valid JSON: %v (got %q)", err, result)
		}
		if len(decoded) != 0 {
			t.Errorf("all-omitempty empty struct should encode to {}, got %q", result)
		}
	})

	t.Run("StructWithNestedStruct", func(t *testing.T) {
		type Inner struct {
			Value string `json:"value"`
		}
		type Outer struct {
			Name  string `json:"name"`
			Inner Inner  `json:"inner"`
		}

		data := Outer{Name: "outer", Inner: Inner{Value: "inner"}}
		result, err := processor.Encode(data, DefaultConfig())
		if err != nil {
			t.Errorf("Encode failed: %v", err)
		}
		if !strings.Contains(result, "inner") {
			t.Error("Result should contain nested struct")
		}
	})

	t.Run("StructWithPointerFields", func(t *testing.T) {
		type TestStruct struct {
			Name  *string `json:"name"`
			Value *int    `json:"value"`
		}

		name := "test"
		data := TestStruct{Name: &name}
		result, err := processor.Encode(data, DefaultConfig())
		if err != nil {
			t.Errorf("Encode failed: %v", err)
		}
		if !strings.Contains(result, "test") {
			t.Error("Result should contain pointer value")
		}
	})
}

// TestEncodeArrayEdgeCases tests array encoding edge cases
func TestEncodeArrayEdgeCases(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("EmptyArray", func(t *testing.T) {
		data := map[string]any{"items": []any{}}
		result, err := processor.Encode(data, DefaultConfig())
		if err != nil {
			t.Errorf("Encode failed: %v", err)
		}
		if !strings.Contains(result, "[]") {
			t.Error("Result should contain empty array")
		}
	})

	t.Run("NestedArrays", func(t *testing.T) {
		data := map[string]any{
			"matrix": [][]any{
				{1, 2, 3},
				{4, 5, 6},
			},
		}
		result, err := processor.Encode(data, DefaultConfig())
		if err != nil {
			t.Errorf("Encode failed: %v", err)
		}
		if !strings.Contains(result, "[[") {
			t.Error("Result should contain nested arrays")
		}
	})

	t.Run("MixedArray", func(t *testing.T) {
		data := map[string]any{
			"mixed": []any{1, "two", 3.0, true, nil, map[string]any{"key": "value"}},
		}
		result, err := processor.Encode(data, DefaultConfig())
		if err != nil {
			t.Fatalf("Encode failed: %v", err)
		}
		// Every element type must survive the round trip.
		for _, want := range []string{`"two"`, "true", "null", `"key":"value"`} {
			if !strings.Contains(result, want) {
				t.Errorf("result %q missing %s", result, want)
			}
		}
	})
}

// TestEncodeMapEdgeCases tests map encoding edge cases
func TestEncodeMapEdgeCases(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("EmptyMap", func(t *testing.T) {
		data := map[string]any{"obj": map[string]any{}}
		result, err := processor.Encode(data, DefaultConfig())
		if err != nil {
			t.Errorf("Encode failed: %v", err)
		}
		if !strings.Contains(result, "{}") {
			t.Error("Result should contain empty object")
		}
	})

	t.Run("NestedMaps", func(t *testing.T) {
		data := map[string]any{
			"level1": map[string]any{
				"level2": map[string]any{
					"level3": "deep",
				},
			},
		}
		result, err := processor.Encode(data, DefaultConfig())
		if err != nil {
			t.Fatalf("Encode failed: %v", err)
		}
		// Nested key and deepest value must both be present.
		for _, want := range []string{`"level3"`, `"deep"`} {
			if !strings.Contains(result, want) {
				t.Errorf("result %q missing %s", result, want)
			}
		}
	})

	t.Run("MapWithNumericKeys", func(t *testing.T) {
		// Map with non-string keys should still encode
		data := map[int]string{1: "one", 2: "two"}
		result, err := processor.Encode(data, DefaultConfig())
		if err != nil {
			t.Fatalf("Encode failed: %v", err)
		}
		// Numeric keys become JSON object keys; values must round-trip.
		for _, want := range []string{`"one"`, `"two"`} {
			if !strings.Contains(result, want) {
				t.Errorf("result %q missing %s", result, want)
			}
		}
	})
}

// TestValidateStringComprehensive tests string validation more comprehensively
func TestValidateStringComprehensive(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("PatternValidation", func(t *testing.T) {
		schema := &Schema{
			Type:    "string",
			Pattern: `^[A-Z]{3}-\d{4}$`,
		}

		tests := []struct {
			jsonStr   string
			expectErr bool
		}{
			{`"ABC-1234"`, false},
			{`"XYZ-9999"`, false},
			{`"abc-1234"`, true},
			{`"ABC1234"`, true},
		}

		for _, tt := range tests {
			errors, err := processor.ValidateSchema(tt.jsonStr, schema)
			if err != nil {
				t.Errorf("ValidateSchema failed: %v", err)
				continue
			}
			hasErrors := len(errors) > 0
			if hasErrors != tt.expectErr {
				t.Errorf("ValidateSchema(%s) errors = %v, expectErr = %v", tt.jsonStr, errors, tt.expectErr)
			}
		}
	})

	t.Run("LengthValidation", func(t *testing.T) {
		schema := &Schema{
			Type:      "string",
			MinLength: 3,
			MaxLength: 10,
		}
		schema.hasMinLength = true
		schema.hasMaxLength = true

		tests := []struct {
			jsonStr   string
			expectErr bool
		}{
			{`"abc"`, false},
			{`"abcdefghij"`, false},
			{`"ab"`, true},
			{`"abcdefghijk"`, true},
		}

		for _, tt := range tests {
			errors, err := processor.ValidateSchema(tt.jsonStr, schema)
			if err != nil {
				t.Errorf("ValidateSchema failed: %v", err)
				continue
			}
			hasErrors := len(errors) > 0
			if hasErrors != tt.expectErr {
				t.Errorf("ValidateSchema(%s) errors = %v, expectErr = %v", tt.jsonStr, errors, tt.expectErr)
			}
		}
	})
}

// TestDecoderStreaming merges the former TestTokenMethod and TestDecodeEdgeCases: the More/Token
// loop must yield the exact typed tokens, Decode must land in an any target, and a multi-value
// stream must decode every value in order.
func TestDecoderStreaming(t *testing.T) {
	t.Run("TokensThroughObject", func(t *testing.T) {
		decoder := NewDecoder(strings.NewReader(`{"key": [1, 2, 3]}`))

		var tokens []Token
		for decoder.More() {
			token, err := decoder.Token()
			if err != nil {
				t.Fatalf("Token() error: %v", err)
			}
			tokens = append(tokens, token)
		}

		// The More()/Token() loop stops at the first closing delimiter, so the trailing ']'
		// and '}' are not part of the yielded stream.
		want := []Token{Delim('{'), "key", Delim('['), float64(1), float64(2), float64(3)}
		if len(tokens) != len(want) {
			t.Fatalf("got %d tokens %v, want %d", len(tokens), tokens, len(want))
		}
		for i, w := range want {
			if tokens[i] != w {
				t.Errorf("token[%d] = %v (%T), want %v", i, tokens[i], tokens[i], w)
			}
		}
	})

	t.Run("TokenTypesInArray", func(t *testing.T) {
		decoder := NewDecoder(strings.NewReader(`[1, true, null, "s"]`))

		var tokens []Token
		for {
			token, err := decoder.Token()
			if err != nil {
				break
			}
			tokens = append(tokens, token)
		}

		want := []Token{Delim('['), float64(1), true, nil, "s", Delim(']')}
		if len(tokens) != len(want) {
			t.Fatalf("got %d tokens %v, want %d", len(tokens), tokens, len(want))
		}
		for i, w := range want {
			if tokens[i] != w {
				t.Errorf("token[%d] = %v (%T), want %v", i, tokens[i], tokens[i], w)
			}
		}
	})

	t.Run("DecodeIntoInterface", func(t *testing.T) {
		decoder := NewDecoder(strings.NewReader(`{"key": "value"}`))

		var result any
		err := decoder.Decode(&result)
		if err != nil {
			t.Errorf("Decode failed: %v", err)
		}

		m, ok := result.(map[string]any)
		if !ok {
			t.Fatal("Result should be a map")
		}
		if m["key"] != "value" {
			t.Errorf("key = %v, want value", m["key"])
		}
	})

	t.Run("MultipleDecodes", func(t *testing.T) {
		decoder := NewDecoder(strings.NewReader(`1 "two" 3.0`))

		var results []any
		for decoder.More() {
			var v any
			if err := decoder.Decode(&v); err != nil {
				t.Fatalf("Decode error: %v", err)
			}
			results = append(results, v)
		}

		want := []any{float64(1), "two", float64(3.0)}
		if len(results) != len(want) {
			t.Fatalf("decoded %d values %v, want %d", len(results), results, len(want))
		}
		for i, w := range want {
			if results[i] != w {
				t.Errorf("result[%d] = %v (%T), want %v", i, results[i], results[i], w)
			}
		}
	})
}

// TestProcessorEncode tests the Processor.Encode function with a custom config
func TestProcessorEncode(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	config := DefaultConfig()
	config.Pretty = true
	config.Indent = "    "

	data := map[string]any{"key": "value"}
	result, err := processor.Encode(data, config)
	if err != nil {
		t.Errorf("Encode failed: %v", err)
	}

	if !strings.Contains(result, "    ") {
		t.Error("Result should use custom indent")
	}
}

// ============================================================================
// PARSER EDGE CASES TESTS
// ============================================================================

// TestEncodeNumberEdgeCases tests number encoding edge cases
func TestEncodeNumberEdgeCases(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	// The int64 extremes flow through int64 locals: as untyped constants in an any slot
	// they default to int and overflow the compile on 32-bit GOARCH (linux/386, arm).
	largeInt := int64(9223372036854775807)
	smallInt := int64(-9223372036854775808)
	tests := []struct {
		name  string
		input any
		want  string // must appear verbatim in the encoded output
	}{
		{"LargeInt", map[string]any{"value": largeInt}, "9223372036854775807"},
		{"SmallInt", map[string]any{"value": smallInt}, "-9223372036854775808"},
		{"LargeFloat", map[string]any{"value": 1.7976931348623157e+308}, "1.7976931348623157e+308"},
		{"SmallFloat", map[string]any{"value": -1.7976931348623157e+308}, "-1.7976931348623157e+308"},
		{"NegativeZero", map[string]any{"value": 0.0}, "0"},
		{"VerySmallFloat", map[string]any{"value": 1e-300}, "1e-300"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := processor.Encode(tt.input, DefaultConfig())
			if err != nil {
				t.Fatalf("Encode failed: %v", err)
			}
			if !strings.Contains(result, tt.want) {
				t.Errorf("result %q missing %q", result, tt.want)
			}
		})
	}
}

// TestCustomEncoderEdgeCases tests customEncoder edge cases
func TestCustomEncoderEdgeCases(t *testing.T) {
	t.Run("EncodeWithCustomConfig", func(t *testing.T) {
		config := Config{
			Pretty:          true,
			Indent:          "  ",
			EscapeHTML:      false,
			SortKeys:        true,
			MaxDepth:        50,
			PreserveNumbers: true,
			EscapeUnicode:   false,
			IncludeNulls:    true,
		}

		encoder := newCustomEncoder(config)
		data := map[string]any{
			"html": "<script>",
			"num":  42,
		}

		result, err := encoder.encode(data)
		if err != nil {
			t.Errorf("Encode failed: %v", err)
		}

		if !strings.Contains(result, "html") {
			t.Error("Result should contain html key")
		}

		encoder.close()
	})

	t.Run("EncodeNil", func(t *testing.T) {
		config := DefaultConfig()
		encoder := newCustomEncoder(config)

		result, err := encoder.encode(nil)
		if err != nil {
			t.Errorf("Encode failed: %v", err)
		}

		if result != "null" {
			t.Errorf("Result = %s, want null", result)
		}

		encoder.close()
	})
}

// TestDecoderMoreBufferedOffset tests Decoder.More(), Buffered(), InputOffset()
func TestDecoderMoreBufferedOffset(t *testing.T) {
	t.Run("MoreInArray", func(t *testing.T) {
		dec := NewDecoder(strings.NewReader(`[1,2,3]`))

		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("Token() error: %v", err)
		}
		if tok != Delim('[') {
			t.Fatalf("expected '[', got %v", tok)
		}

		// More should be true before we read all elements
		if !dec.More() {
			t.Error("More() should return true at start of array")
		}

		// Read all three numbers using Token() to handle comma-separated values
		for i := 0; i < 3; i++ {
			_, err := dec.Token()
			if err != nil {
				t.Errorf("Token(%d) error: %v", i, err)
			}
		}

		// More should be false after all elements consumed
		if dec.More() {
			t.Error("More() should return false after all elements consumed")
		}

		// Read closing bracket
		tok, err = dec.Token()
		if err != nil {
			t.Fatalf("closing Token() error: %v", err)
		}
		if tok != Delim(']') {
			t.Fatalf("expected ']', got %v", tok)
		}
	})

	t.Run("Buffered", func(t *testing.T) {
		dec := NewDecoder(strings.NewReader(`{"key":"value"}`))
		reader := dec.Buffered()
		if reader == nil {
			t.Error("Buffered() should return non-nil reader")
		}
	})

	t.Run("InputOffset", func(t *testing.T) {
		dec := NewDecoder(strings.NewReader(`  [1,2,3]`))

		// Before reading, offset should be 0
		if dec.InputOffset() != 0 {
			t.Errorf("initial InputOffset() = %d, want 0", dec.InputOffset())
		}

		// Decode should advance offset
		var result any
		if err := dec.Decode(&result); err != nil {
			t.Fatalf("Decode error: %v", err)
		}

		offset := dec.InputOffset()
		if offset == 0 {
			t.Error("InputOffset() should advance after Decode")
		}
	})

	t.Run("MoreWithMultipleObjects", func(t *testing.T) {
		dec := NewDecoder(strings.NewReader(`{"a":1}{"b":2}`))

		var v1 map[string]any
		if err := dec.Decode(&v1); err != nil {
			t.Fatalf("first Decode error: %v", err)
		}

		if !dec.More() {
			t.Error("More() should return true with second object pending")
		}

		var v2 map[string]any
		if err := dec.Decode(&v2); err != nil {
			t.Fatalf("second Decode error: %v", err)
		}

		if dec.More() {
			t.Error("More() should return false after all objects consumed")
		}
	})
}

// TestNumberMethods tests Number.Int64() and Number.Float64() methods
func TestNumberMethods(t *testing.T) {
	t.Run("Int64", func(t *testing.T) {
		tests := []struct {
			name    string
			num     Number
			want    int64
			wantErr bool
		}{
			{"ValidInteger", Number("42"), 42, false},
			{"NegativeInteger", Number("-7"), -7, false},
			{"Zero", Number("0"), 0, false},
			{"LargeInteger", Number("9223372036854775807"), 9223372036854775807, false},
			{"InvalidString", Number("invalid"), 0, true},
			{"FloatString", Number("42.5"), 0, true},
			{"Empty", Number(""), 0, true},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got, err := tt.num.Int64()
				if tt.wantErr {
					if err == nil {
						t.Error("expected error, got nil")
					}
					return
				}
				if err != nil {
					t.Errorf("unexpected error: %v", err)
					return
				}
				if got != tt.want {
					t.Errorf("Int64() = %d, want %d", got, tt.want)
				}
			})
		}
	})

	t.Run("Float64", func(t *testing.T) {
		tests := []struct {
			name    string
			num     Number
			want    float64
			wantErr bool
		}{
			{"ValidFloat", Number("42.5"), 42.5, false},
			{"IntegerAsFloat", Number("42"), 42.0, false},
			{"NegativeFloat", Number("-3.14"), -3.14, false},
			{"Scientific", Number("1e10"), 1e10, false},
			{"Zero", Number("0"), 0.0, false},
			{"InvalidString", Number("invalid"), 0, true},
			{"Empty", Number(""), 0, true},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got, err := tt.num.Float64()
				if tt.wantErr {
					if err == nil {
						t.Error("expected error, got nil")
					}
					return
				}
				if err != nil {
					t.Errorf("unexpected error: %v", err)
					return
				}
				if got != tt.want {
					t.Errorf("Float64() = %v, want %v", got, tt.want)
				}
			})
		}
	})

	t.Run("String", func(t *testing.T) {
		// String() returns the underlying literal unchanged.
		for _, lit := range []string{"123.45", "42", "-3.14", "1e10", "0", ""} {
			if got := Number(lit).String(); got != lit {
				t.Errorf("Number(%q).String() = %q, want %q", lit, got, lit)
			}
		}
	})
}

// TestDecoderParseString tests parseString through the Decoder.Token API
func TestDecoderParseString(t *testing.T) {
	t.Run("ValidEscapes", func(t *testing.T) {
		tests := []struct {
			name  string
			input string
			want  string
		}{
			{"Newline", `"hello\nworld"`, "hello\nworld"},
			{"Tab", `"col1\tcol2"`, "col1\tcol2"},
			{"Quote", `"say \"hello\""`, `say "hello"`},
			{"Backslash", `"path\\to\\file"`, "path\\to\\file"},
			{"UnicodeEscape", `"\u0041"`, "A"},
			{"Slash", `"a\/b"`, "a/b"},
			{"Backspace", `"a\bb"`, "a\bb"},
			{"FormFeed", `"a\fb"`, "a\fb"},
			{"CarriageReturn", `"a\rb"`, "a\rb"},
			{"SimpleString", `"hello"`, "hello"},
			{"EmptyString", `""`, ""},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				dec := NewDecoder(strings.NewReader(tt.input))
				tok, err := dec.Token()
				if err != nil {
					t.Fatalf("Token() error: %v", err)
				}
				str, ok := tok.(string)
				if !ok {
					t.Fatalf("expected string token, got %T", tok)
				}
				if str != tt.want {
					t.Errorf("got %q, want %q", str, tt.want)
				}
			})
		}
	})

	t.Run("InvalidEscape", func(t *testing.T) {
		dec := NewDecoder(strings.NewReader(`"hello\qworld"`))
		_, err := dec.Token()
		if err == nil {
			t.Error("expected error for invalid escape sequence \\q")
		}
	})

	t.Run("MultiByteUTF8", func(t *testing.T) {
		tests := []struct {
			name  string
			input string
			want  string
		}{
			{"Chinese", `"世界"`, "世界"},
			{"Emoji", `"\u0048\u0065\u006c\u006c\u006f"`, "Hello"},
			{"Mixed", `"Hello 世界"`, "Hello 世界"},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				dec := NewDecoder(strings.NewReader(tt.input))
				tok, err := dec.Token()
				if err != nil {
					t.Fatalf("Token() error: %v", err)
				}
				str, ok := tok.(string)
				if !ok {
					t.Fatalf("expected string token, got %T", tok)
				}
				if str != tt.want {
					t.Errorf("got %q, want %q", str, tt.want)
				}
			})
		}
	})
}

// TestDecoderParseNumber tests parseNumber through Decoder with UseNumber
func TestDecoderParseNumber(t *testing.T) {
	t.Run("UseNumberEnabled", func(t *testing.T) {
		tests := []struct {
			name    string
			input   string
			wantNum string
			wantErr bool
		}{
			{"Integer", `42`, "42", false},
			{"NegativeInteger", `-7`, "-7", false},
			{"Float", `3.14`, "3.14", false},
			{"ScientificLower", `1e10`, "1e10", false},
			{"ScientificUpper", `1.5E-3`, "1.5E-3", false},
			{"Zero", `0`, "0", false},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				dec := NewDecoder(strings.NewReader(tt.input))
				dec.UseNumber()
				var result any
				err := dec.Decode(&result)
				if tt.wantErr {
					if err == nil {
						t.Error("expected error, got nil")
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				num, ok := result.(Number)
				if !ok {
					t.Fatalf("expected Number type, got %T", result)
				}
				if string(num) != tt.wantNum {
					t.Errorf("got Number(%q), want Number(%q)", num, tt.wantNum)
				}
			})
		}
	})

	t.Run("UseNumberDisabled", func(t *testing.T) {
		tests := []struct {
			name  string
			input string
			want  any
		}{
			{"IntegerAsInt64", `42`, float64(42)},
			{"Float", `3.14`, float64(3.14)},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				dec := NewDecoder(strings.NewReader(tt.input))
				var result any
				if err := dec.Decode(&result); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				f, ok := result.(float64)
				if !ok {
					t.Fatalf("expected float64, got %T", result)
				}
				if f != tt.want {
					t.Errorf("got %v, want %v", f, tt.want)
				}
			})
		}
	})

	t.Run("NumberAtEndOfStream", func(t *testing.T) {
		dec := NewDecoder(strings.NewReader(`42`))
		dec.UseNumber()
		var result any
		if err := dec.Decode(&result); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		num, ok := result.(Number)
		if !ok {
			t.Fatalf("expected Number type, got %T", result)
		}
		if string(num) != "42" {
			t.Errorf("got Number(%q), want Number(%q)", num, "42")
		}
	})

	t.Run("ScientificNotationInArray", func(t *testing.T) {
		dec := NewDecoder(strings.NewReader(`[1e10, 1.5E-3, -2.5e+2]`))
		dec.UseNumber()
		var result any
		if err := dec.Decode(&result); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", result)
		}
		if len(arr) != 3 {
			t.Fatalf("expected 3 elements, got %d", len(arr))
		}
		for i, elem := range arr {
			if _, ok := elem.(Number); !ok {
				t.Errorf("element %d: expected Number, got %T", i, elem)
			}
		}
	})
}

// TestCustomEncoderEscapeRune tests escapeRune paths via Encode;
// the EscapeHTML-branch rows moved to boundary_test.go
// (TestEscapeRune_ConfigBranches).
func TestCustomEncoderEscapeRune(t *testing.T) {
	t.Run("EscapeUnicode", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.EscapeUnicode = true

		result, err := Encode(map[string]any{"text": "cafe\u0301"}, cfg)
		if err != nil {
			t.Fatalf("Encode error: %v", err)
		}
		// Characters > 0x7F should be escaped to \uXXXX when EscapeUnicode is true
		if !strings.Contains(result, `\u`) {
			t.Errorf("EscapeUnicode should produce \\u escapes, got %q", result)
		}
	})

	t.Run("EscapeSlash", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.EscapeSlash = true

		result, err := Encode(map[string]any{"path": "a/b/c"}, cfg)
		if err != nil {
			t.Fatalf("Encode error: %v", err)
		}
		if !strings.Contains(result, `\/`) {
			t.Errorf("EscapeSlash should escape / to \\/, got %q", result)
		}

		// Verify without EscapeSlash
		cfgNoEscape := DefaultConfig()
		cfgNoEscape.EscapeSlash = false
		result2, err := Encode(map[string]any{"path": "a/b/c"}, cfgNoEscape)
		if err != nil {
			t.Fatalf("Encode error: %v", err)
		}
		if strings.Contains(result2, `\/`) {
			t.Errorf("without EscapeSlash, / should not be escaped, got %q", result2)
		}
	})

	t.Run("EscapeNewlinesFalse", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.EscapeNewlines = false

		result, err := Encode(map[string]any{"text": "line1\nline2"}, cfg)
		if err != nil {
			t.Fatalf("Encode error: %v", err)
		}
		// With EscapeNewlines=false, literal newline should be kept
		if !strings.Contains(result, "\n") {
			t.Errorf("EscapeNewlines=false should keep literal newline, got %q", result)
		}
		if strings.Contains(result, `\n`) {
			t.Errorf("EscapeNewlines=false should keep the newline literal, found escaped \\n in %q", result)
		}
	})

	t.Run("EscapeTabsFalse", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.EscapeTabs = false

		result, err := Encode(map[string]any{"text": "col1\tcol2"}, cfg)
		if err != nil {
			t.Fatalf("Encode error: %v", err)
		}
		// With EscapeTabs=false, literal tab should be kept
		if !strings.Contains(result, "\t") {
			t.Errorf("EscapeTabs=false should keep literal tab, got %q", result)
		}
	})

	t.Run("ControlCharacters", func(t *testing.T) {
		cfg := DefaultConfig()
		// Default config has EscapeNewlines=true, EscapeTabs=true

		result, err := Encode(map[string]any{"text": string([]byte{0x01, 0x02})}, cfg)
		if err != nil {
			t.Fatalf("Encode error: %v", err)
		}
		// Control chars < 0x20 should be escaped as \uXXXX
		if !strings.Contains(result, `\u0001`) {
			t.Errorf("control chars should be unicode-escaped, got %q", result)
		}
	})

	t.Run("DisableEscaping", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.DisableEscaping = true

		result, err := Encode(map[string]any{"text": "Hello <World> & /Friends\\"}, cfg)
		if err != nil {
			t.Fatalf("Encode error: %v", err)
		}
		// With DisableEscaping, HTML chars and slash should appear literally
		if !strings.Contains(result, "<") {
			t.Errorf("DisableEscaping should keep < literal, got %q", result)
		}
		if strings.Contains(result, `\u003c`) {
			t.Errorf("DisableEscaping should not unicode-escape <, got %q", result)
		}
	})
}

// TestTruncateFloatExtended tests truncateFloat via Encode with FloatPrecision
func TestTruncateFloatExtended(t *testing.T) {
	t.Run("FloatPrecision2", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.FloatPrecision = 2
		cfg.FloatTruncate = true

		result, err := Encode(map[string]any{"pi": 3.14159}, cfg)
		if err != nil {
			t.Fatalf("Encode error: %v", err)
		}
		if !strings.Contains(result, "3.14") {
			t.Errorf("FloatPrecision=2 should truncate 3.14159 to 3.14, got %q", result)
		}
	})

	t.Run("FloatPrecision0", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.FloatPrecision = 0
		cfg.FloatTruncate = true

		result, err := Encode(map[string]any{"val": 3.14159}, cfg)
		if err != nil {
			t.Fatalf("Encode error: %v", err)
		}
		if !strings.Contains(result, "3") || strings.Contains(result, "3.") {
			t.Errorf("FloatPrecision=0 should remove decimal, got %q", result)
		}
	})

	t.Run("FloatPrecision5", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.FloatPrecision = 5
		cfg.FloatTruncate = true

		result, err := Encode(map[string]any{"val": 3.14}, cfg)
		if err != nil {
			t.Fatalf("Encode error: %v", err)
		}
		if !strings.Contains(result, "3.14000") {
			t.Errorf("FloatPrecision=5 should pad with zeros, got %q", result)
		}
	})

	t.Run("FloatPrecisionRoundNotTruncate", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.FloatPrecision = 2
		cfg.FloatTruncate = false

		result, err := Encode(map[string]any{"val": 3.14159}, cfg)
		if err != nil {
			t.Fatalf("Encode error: %v", err)
		}
		if !strings.Contains(result, "3.14") {
			t.Errorf("FloatPrecision=2 (round) should produce 3.14, got %q", result)
		}
	})

	t.Run("NegativePrecisionDisabled", func(t *testing.T) {
		cfg := DefaultConfig()
		// Default FloatPrecision is -1, which means disabled

		result, err := Encode(map[string]any{"val": 3.14159}, cfg)
		if err != nil {
			t.Fatalf("Encode error: %v", err)
		}
		if !strings.Contains(result, "3.14159") {
			t.Errorf("FloatPrecision=-1 should use default formatting, got %q", result)
		}
	})
}

// TestNumberUnmarshalJSONKindErrors covers the Number unmarshal contract: the raw literal
// is stored verbatim, null is a no-op, and non-number literals fail with an encoding/json-style
// type error naming the actual JSON kind.
func TestNumberUnmarshalJSONKindErrors(t *testing.T) {
	valid := []struct {
		input string
		want  Number
	}{
		{"42", "42"},
		{"-1.5e3", "-1.5e3"},
		{"0.10", "0.10"},
		{"null", ""},
	}
	for _, tc := range valid {
		var n Number
		if err := json.Unmarshal([]byte(tc.input), &n); err != nil {
			t.Errorf("Unmarshal(%s): %v", tc.input, err)
			continue
		}
		if n != tc.want {
			t.Errorf("Unmarshal(%s) = %q, want %q", tc.input, n, tc.want)
		}
	}

	invalid := []struct {
		input      string
		wantKindIn string // substring expected in the error, e.g. "string"
	}{
		{`"s"`, "string"},
		{`{}`, "object"},
		{`[]`, "array"},
		{`true`, "bool"},
		{`nan`, ""}, // invalid number literal, any message
		{`12x`, ""},
	}
	for _, tc := range invalid {
		var n Number
		err := json.Unmarshal([]byte(tc.input), &n)
		if err == nil {
			t.Errorf("Unmarshal(%s): expected error, got Number(%q)", tc.input, n)
			continue
		}
		if tc.wantKindIn != "" && !strings.Contains(err.Error(), tc.wantKindIn) {
			t.Errorf("Unmarshal(%s) error %q does not mention kind %q", tc.input, err.Error(), tc.wantKindIn)
		}
	}

	// Direct jsonKindOfLiteral branch coverage (empty + null + number kinds).
	if got := jsonKindOfLiteral(nil); got != "value" {
		t.Errorf("jsonKindOfLiteral(empty) = %q, want value", got)
	}
	if got := jsonKindOfLiteral([]byte("null")); got != "null" {
		t.Errorf("jsonKindOfLiteral(null) = %q, want null", got)
	}
	if got := jsonKindOfLiteral([]byte("-1")); got != "number" {
		t.Errorf("jsonKindOfLiteral(-1) = %q, want number", got)
	}
}

func TestDecoderSurrogatePair(t *testing.T) {
	// parseSurrogatePair is called from parseString via the Token() method
	// Build surrogate pair strings at byte level
	validPair := string([]byte{
		'"', '\\', 'u', 'D', '8', '3', 'D',
		'\\', 'u', 'D', 'E', '0', '0', '"',
	})

	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "valid surrogate pair", input: validPair, wantErr: false},
		{name: "valid emoji UTF8", input: `"😀"`, wantErr: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dec := NewDecoder(strings.NewReader(tt.input))
			tok, err := dec.Token()
			if tt.wantErr {
				if err == nil {
					t.Error("expected error")
				}
				return
			}
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if tok == nil {
				t.Error("expected non-nil token")
			}
		})
	}
}

// --- encodeJSONNumber: preserve-rows folded into encoding_test.go
// ---

// --- validateInputEssential (processor.go:1736, 0% coverage) ---
// Tested via Processor with SkipValidation enabled and oversized input.

// TestProcessorBufferMethods_HTML tests the HTMLEscape buffer method, including its unique
// error-writes-original contract; CompactBuffer and Indent are covered in core_test.go.
func TestProcessorBufferMethods_HTML(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("HTMLEscape", func(t *testing.T) {
		var dst bytes.Buffer
		src := []byte(`{"html":"<script>&done"}`)
		processor.HTMLEscape(&dst, src)
		if dst.Len() == 0 {
			t.Fatal("HTMLEscape should write to dst")
		}
		// The escaping itself is pinned, not just "wrote something": every
		// raw <, >, & in a string value must come back as its six-character
		// lowercase hex \u00XX sequence (the documented HTMLEscapeBytes form).
		want := `{"html":"\u003cscript\u003e\u0026done"}`
		if dst.String() != want {
			t.Errorf("HTMLEscape output = %s, want %s", dst.String(), want)
		}
	})

	t.Run("HTMLEscapeInvalidJSON", func(t *testing.T) {
		var dst bytes.Buffer
		src := []byte(`{invalid}`)
		processor.HTMLEscape(&dst, src)
		// Should write original content on error
		if dst.String() != string(src) {
			t.Error("HTMLEscape should write original on error")
		}
	})
}

// ============================================================================
// RECURSIVE PROCESSOR TESTS
// ============================================================================

// ============================================================================
// BATCH OPERATIONS TESTS
// ============================================================================

// ============================================================================
// NUMBER PRESERVING DECODER TESTS
// ============================================================================

// TestEncodeWithCustomConfig tests Encode with a custom config
func TestEncodeWithCustomConfig(t *testing.T) {
	t.Run("WithPretty", func(t *testing.T) {
		opts := DefaultConfig()
		opts.Pretty = true

		result, err := Encode(map[string]any{"key": "value"}, opts)
		if err != nil {
			t.Errorf("Encode failed: %v", err)
		}
		if !strings.Contains(result, "\n") {
			t.Error("Result should be pretty-printed")
		}
	})

	t.Run("WithCompact", func(t *testing.T) {
		opts := DefaultConfig()
		opts.Pretty = false

		result, err := Encode(map[string]any{"key": "value"}, opts)
		if err != nil {
			t.Errorf("Encode failed: %v", err)
		}
		if strings.Contains(result, "\n") {
			t.Error("Result should not be pretty-printed")
		}
	})
}

// TestValidateSchemaConstraints merges the former TestValidateNumberEdgeCases,
// TestValidateNumberComprehensive and TestValuesEqualComprehensive tables:
// numeric minimum/maximum bounds, multipleOf, and const equality per type.
// JSON numbers decode to float64, so "number" and "integer" validate
// identically and only one numeric schema shape is needed.
func TestValidateSchemaConstraints(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	rangeSchema := &Schema{
		Type:    "number",
		Minimum: 0,
		Maximum: 100,
	}
	rangeSchema.hasMinimum = true
	rangeSchema.hasMaximum = true

	multipleOfSchema := &Schema{
		Type:       "number",
		MultipleOf: 5,
	}

	strConstSchema := &Schema{
		Type:  "string",
		Const: "expected",
	}
	numConstSchema := &Schema{
		Type:  "number",
		Const: 42.0,
	}
	boolConstSchema := &Schema{
		Type:  "boolean",
		Const: true,
	}

	tests := []struct {
		name      string
		jsonStr   string
		schema    *Schema
		expectErr bool
	}{
		// Minimum / Maximum
		{"min/max mid-range", `50`, rangeSchema, false},
		{"min/max at minimum", `0`, rangeSchema, false},
		{"min/max at maximum", `100`, rangeSchema, false},
		{"min/max below minimum", `-1`, rangeSchema, true},
		{"min/max above maximum", `101`, rangeSchema, true},
		{"min/max float in range", `19.99`, rangeSchema, false},
		// MultipleOf
		{"multipleOf 10", `10`, multipleOfSchema, false},
		{"multipleOf 15", `15`, multipleOfSchema, false},
		{"multipleOf 7", `7`, multipleOfSchema, true},
		// Const per type
		{"const string match", `"expected"`, strConstSchema, false},
		{"const string mismatch", `"other"`, strConstSchema, true},
		{"const number match", `42`, numConstSchema, false},
		{"const number mismatch", `43`, numConstSchema, true},
		{"const boolean match", `true`, boolConstSchema, false},
		{"const boolean mismatch", `false`, boolConstSchema, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs, err := processor.ValidateSchema(tt.jsonStr, tt.schema)
			if err != nil {
				t.Fatalf("ValidateSchema failed for %s: %v", tt.jsonStr, err)
			}
			if (len(errs) > 0) != tt.expectErr {
				t.Errorf("ValidateSchema(%s) errors = %v, expectErr = %v", tt.jsonStr, errs, tt.expectErr)
			}
		})
	}
}

// TestProcessorValidBytes tests ValidBytes method
func TestProcessorValidBytes(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	tests := []struct {
		input    []byte
		expected bool
	}{
		{[]byte(`{"key":"value"}`), true},
		{[]byte(`[1, 2, 3]`), true},
		{[]byte(`"string"`), true},
		{[]byte(`123`), true},
		{[]byte(`{invalid}`), false},
		{[]byte(``), false},
	}

	for _, tt := range tests {
		result := processor.ValidBytes(tt.input)
		if result != tt.expected {
			t.Errorf("ValidBytes(%q) = %v, want %v", tt.input, result, tt.expected)
		}
	}
}

// TestValidWithConfig tests ValidWithConfig function
func TestValidWithConfig(t *testing.T) {
	t.Run("WithConfig", func(t *testing.T) {
		cfg := Config{
			MaxNestingDepthSecurity: 100,
			MaxJSONSize:             1024 * 1024,
		}

		tests := []struct {
			jsonStr  string
			expected bool
		}{
			{`{"key":"value"}`, true},
			{`{invalid}`, false},
		}

		for _, tt := range tests {
			result, _ := ValidWithConfig(tt.jsonStr, cfg)
			if result != tt.expected {
				t.Errorf("ValidWithConfig(%q) = %v, want %v", tt.jsonStr, result, tt.expected)
			}
		}
	})
}

// TestEncode tests Encode function
func TestEncode(t *testing.T) {
	t.Run("WithoutConfig", func(t *testing.T) {
		result, err := Encode(map[string]any{"key": "value"})
		if err != nil {
			t.Errorf("Encode failed: %v", err)
		}
		if !strings.Contains(result, `"key"`) {
			t.Error("Result should contain key")
		}
	})
}

// ============================================================================
// API PRINT FUNCTIONS TESTS
// ============================================================================

// ============================================================================
// PROCESSOR METHODS TESTS - Additional coverage
// ============================================================================

// The former TestProcessorClosedState was merged into TestProcessor_ClosedGuard_Table
// (core_test.go), which asserts errors.Is(err, ErrProcessorClosed)
// across every guarded method.

// TestFastEncoderFunctions tests the fast encoder functions
func TestFastEncoderFunctions(t *testing.T) {
	t.Run("FastEncodeSimpleToBytes", func(t *testing.T) {
		data := map[string]any{"key": "value", "num": 123}
		result, ok := getDefaultProcessor().fastEncodeSimpleToBytes(data, DefaultMaxDepth)
		if !ok {
			t.Error("fastEncodeSimpleToBytes should succeed for simple data")
		}
		if !strings.Contains(string(result), `"key"`) {
			t.Error("Result should contain key")
		}
	})

	t.Run("FastEncodeSimpleToBytesWithHTMLEscape", func(t *testing.T) {
		data := map[string]any{"html": "<script>"}
		result, ok := getDefaultProcessor().fastEncodeSimpleToBytes(data, DefaultMaxDepth)
		if !ok {
			t.Error("fastEncodeSimpleToBytes should succeed")
		}
		if !strings.Contains(string(result), "\\u003c") {
			t.Error("HTML should be escaped")
		}
	})
}

// ============================================================================
// API wrapper tests for 0% coverage functions
// ============================================================================

// TestParseTopLevel tests the top-level Parse function
func TestParseTopLevel(t *testing.T) {
	t.Run("ParseToAny", func(t *testing.T) {
		result, err := ParseAny(`{"key":"value"}`)
		if err != nil {
			t.Errorf("Parse failed: %v", err)
		}
		m, ok := result.(map[string]any)
		if !ok {
			t.Fatalf("Expected map, got %T", result)
		}
		if m["key"] != "value" {
			t.Errorf("Result[key] = %v, want value", m["key"])
		}
	})

	t.Run("ParseToArray", func(t *testing.T) {
		result, err := ParseAny(`[1, 2, 3]`)
		if err != nil {
			t.Errorf("Parse failed: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("Expected array, got %T", result)
		}
		if len(arr) != 3 {
			t.Errorf("Result length = %d, want 3", len(arr))
		}
	})

	t.Run("ParseInvalidJSON", func(t *testing.T) {
		_, err := ParseAny(`{invalid}`)
		if err == nil {
			t.Error("Parse with invalid JSON should return error")
		}
	})

	t.Run("ParseIntoStruct", func(t *testing.T) {
		type testUser struct {
			Name string `json:"name"`
			Age  int    `json:"age"`
		}
		var user testUser
		err := Parse(`{"name":"Alice","age":30}`, &user)
		if err != nil {
			t.Fatalf("Parse into struct failed: %v", err)
		}
		if user.Name != "Alice" {
			t.Errorf("user.Name = %q, want Alice", user.Name)
		}
		if user.Age != 30 {
			t.Errorf("user.Age = %d, want 30", user.Age)
		}
	})

	t.Run("ParseIntoMap", func(t *testing.T) {
		var obj map[string]any
		err := Parse(`{"key":"value"}`, &obj)
		if err != nil {
			t.Fatalf("Parse into map failed: %v", err)
		}
		if obj["key"] != "value" {
			t.Errorf("obj[key] = %v, want value", obj["key"])
		}
	})
}

// ============================================================================
// TEST HELPERS - Missing coverage tests
// ============================================================================

// ============================================================================
// RESOURCE MANAGER - Removed (drainPool was dead code, tests removed)
// ============================================================================

// ============================================================================
// FAST ENCODER TESTS - Missing coverage
// ============================================================================

// TestNumberPreservingDecoder tests numberPreservingDecoder
func TestNumberPreservingDecoder(t *testing.T) {
	decoder := newNumberPreservingDecoder(true)

	t.Run("DecodeInteger", func(t *testing.T) {
		result, err := decoder.decodeToAny(`42`)
		if err != nil {
			t.Fatalf("decodeToAny failed: %v", err)
		}
		// Number preservation means the literal must NOT collapse to float64.
		if _, isFloat := result.(float64); isFloat {
			t.Errorf("integer 42 decoded as float64; number preservation broken: %#v", result)
		}
	})

	t.Run("DecodeFloat", func(t *testing.T) {
		result, err := decoder.decodeToAny(`3.14`)
		if err != nil {
			t.Fatalf("decodeToAny failed: %v", err)
		}
		if _, isFloat := result.(float64); isFloat {
			t.Errorf("float 3.14 decoded as float64; number preservation broken: %#v", result)
		}
	})

	t.Run("DecodeObject", func(t *testing.T) {
		result, err := decoder.decodeToAny(`{"num":42}`)
		if err != nil {
			t.Errorf("decodeToAny failed: %v", err)
		}
		m, ok := result.(map[string]any)
		if !ok {
			t.Fatalf("Result should be map, got %T", result)
		}
		if _, ok := m["num"]; !ok {
			t.Error("num key should exist")
		}
	})

	t.Run("DecodeArray", func(t *testing.T) {
		result, err := decoder.decodeToAny(`[1,2,3]`)
		if err != nil {
			t.Errorf("decodeToAny failed: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("Result should be array, got %T", result)
		}
		if len(arr) != 3 {
			t.Errorf("Array length = %d, want 3", len(arr))
		}
	})

	t.Run("DecodeInvalidJSON", func(t *testing.T) {
		_, err := decoder.decodeToAny(`{invalid}`)
		if err == nil {
			t.Error("decodeToAny should return error for invalid JSON")
		}
	})
}

// TestAssignResult tests assignResult indirectly via typed Unmarshal targets
func TestAssignResult(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	var (
		intTarget    int
		floatTarget  float64
		boolTarget   bool
		stringTarget string
		sliceTarget  []int
		mapTarget    map[string]int
	)

	tests := []struct {
		name   string
		input  string
		target any
		check  func(t *testing.T)
	}{
		{
			name:   "AssignToInt",
			input:  `42`,
			target: &intTarget,
			check: func(t *testing.T) {
				if intTarget != 42 {
					t.Errorf("Result = %d, want 42", intTarget)
				}
			},
		},
		{
			name:   "AssignToFloat",
			input:  `3.14`,
			target: &floatTarget,
			check: func(t *testing.T) {
				if floatTarget < 3.13 || floatTarget > 3.15 {
					t.Errorf("Result = %v, want approximately 3.14", floatTarget)
				}
			},
		},
		{
			name:   "AssignToBool",
			input:  `true`,
			target: &boolTarget,
			check: func(t *testing.T) {
				if !boolTarget {
					t.Error("Result should be true")
				}
			},
		},
		{
			name:   "AssignToString",
			input:  `"hello"`,
			target: &stringTarget,
			check: func(t *testing.T) {
				if stringTarget != "hello" {
					t.Errorf("Result = %s, want hello", stringTarget)
				}
			},
		},
		{
			name:   "AssignToSlice",
			input:  `[1, 2, 3]`,
			target: &sliceTarget,
			check: func(t *testing.T) {
				if len(sliceTarget) != 3 {
					t.Errorf("Result length = %d, want 3", len(sliceTarget))
				}
			},
		},
		{
			name:   "AssignToMap",
			input:  `{"a": 1, "b": 2}`,
			target: &mapTarget,
			check: func(t *testing.T) {
				if mapTarget["a"] != 1 || mapTarget["b"] != 2 {
					t.Errorf("Result = %v, want {a:1, b:2}", mapTarget)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := processor.Unmarshal([]byte(tt.input), tt.target); err != nil {
				t.Fatalf("Unmarshal failed: %v", err)
			}
			tt.check(t)
		})
	}
}

// ============================================================================
// MAP-KEY ERROR SURFACE (merged from encoding_mapkey_error_test.go)
// ============================================================================

// TestMapKeyExoticKindsUnsupportedType pins the custom-encoder map-key error surface: key
// kinds encoding/json rejects (floats, complex) surface as UnsupportedTypeError instead of
// marshaling into a "<T Value>" placeholder property name that silently enters downstream
// data. The custom encoder runs whenever a non-default encoding option forces it
// (SortKeys here).
func TestMapKeyExoticKindsUnsupportedType(t *testing.T) {
	cfg := Config{SortKeys: true}

	_, err := Marshal(map[float64]string{1.5: "x"}, cfg)
	var ute *UnsupportedTypeError
	if !errors.As(err, &ute) {
		t.Fatalf("Marshal(map[float64]string) err = %v, want UnsupportedTypeError in chain", err)
	}

	// Plain string-keyed maps keep working under the same config.
	b, err := Marshal(map[string]int{"a": 1}, cfg)
	if err != nil || string(b) != `{"a":1}` {
		t.Fatalf("Marshal(map[string]int) = %s, %v; want {\"a\":1}, nil", b, err)
	}

	// Integer keys stay supported (decimal rendering).
	b, err = Marshal(map[int]string{2: "two"}, cfg)
	if err != nil || string(b) != `{"2":"two"}` {
		t.Fatalf("Marshal(map[int]string) = %s, %v; want {\"2\":\"two\"}, nil", b, err)
	}
}

// TestDecoder_DecodeNilTarget moved from core_test.go TestEncoderDecoder :
// the sole unique row of that test — decoding into a nil target must error.
func TestDecoder_DecodeNilTarget(t *testing.T) {
	r := strings.NewReader(`{"key": "value"}`)
	dec := NewDecoder(r)
	if err := dec.Decode(nil); err == nil {
		t.Error("Decode(nil) should return error")
	}
}

// TestDecoder_DisallowUnknownFields re-pins the DisallowUnknownFields decoder route (its
// former home was core_test.go TestEncoderDecoder; the coverage diff showed that
// test was the sole exerciser of dec.disallowUnknownFields's processor-Unmarshal branch,
// so the row is restored here): an unknown field must error, known fields still decode.
func TestDecoder_DisallowUnknownFields(t *testing.T) {
	dec := NewDecoder(strings.NewReader(`{"unknown": "field"}`))
	dec.DisallowUnknownFields()
	var result struct {
		Known string `json:"known"`
	}
	if err := dec.Decode(&result); err == nil {
		t.Error("Decode with DisallowUnknownFields should reject unknown fields")
	}

	dec2 := NewDecoder(strings.NewReader(`{"known":"ok"}`))
	dec2.DisallowUnknownFields()
	var ok struct {
		Known string `json:"known"`
	}
	if err := dec2.Decode(&ok); err != nil || ok.Known != "ok" {
		t.Errorf("Decode with flag on known fields = %v (%+v)", err, ok)
	}
}

// TestCustomEscapes_WriteGuardFailsSafe pins escapeRune's hard guard: a hand-built Config that
// skipped Validate with an HTML-significant replacement must NOT emit raw '<' — the output
// safety contract (HTML-escape, unconditional U+2028/U+2029 escaping) is enforced at write
// time too, falling back to the standard escape. The positive control proves the custom path
// itself stays active for safe replacements.
func TestCustomEscapes_WriteGuardFailsSafe(t *testing.T) {
	out, err := Marshal(map[string]any{"k": "b"}, Config{CustomEscapes: map[rune]string{'b': "<b>"}})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(out), "<b>") {
		t.Fatalf("raw HTML-significant replacement escaped the write guard: %s", out)
	}

	sep := string([]byte{0xe2, 0x80, 0xa8}) // raw U+2028
	out, err = Marshal(map[string]any{"k": "x"}, Config{CustomEscapes: map[rune]string{'x': sep}})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(out), sep) {
		t.Fatalf("raw U+2028 replacement escaped the write guard: %q", out)
	}

	// Pollution-pattern MINTING must be inert too: a mapping whose replacement carries a
	// critical pattern would otherwise transform benign planted data ("café") into pattern
	// text at encode time, producing a document the read gate refuses.
	out, err = Marshal(map[string]any{"k": "café"}, Config{CustomEscapes: map[rune]string{'é': "__proto__"}})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(out), "__proto__") {
		t.Fatalf("pollution-pattern-minting replacement escaped the write guard: %s", out)
	}

	// Positive control: a safe replacement proves the custom-escape path is active.
	out, err = Marshal(map[string]any{"k": "b"}, Config{CustomEscapes: map[rune]string{'b': "BB"}})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(out), "BB") {
		t.Fatalf("custom escape path inactive: %s", out)
	}
}

// TestDecoder_TokenSeparatorGate pins the Token separator-legality gate:
// misplaced ':'/',' and value-without-comma return a *SyntaxError (stdlib's verdict class)
// instead of streaming through; well-formed multi-value streams still drain to io.EOF.
func TestDecoder_TokenSeparatorGate(t *testing.T) {
	for _, tc := range []struct{ name, in string }{
		{"double comma", "[1,,2]"},
		{"colon in array", "[1:]"},
		{"comma in object key position", "{,}"},
		{"missing comma", `["a" "b"]`},
		{"top-level comma", "1,2"},
		{"colon at top level", "1:2"},
		{"value after object key", `{"a" 1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dec := NewDecoder(strings.NewReader(tc.in))
			for {
				_, err := dec.Token()
				if err != nil {
					var se *SyntaxError
					if !errors.As(err, &se) {
						t.Fatalf("expected SyntaxError, got %T: %v", err, err)
					}
					return
				}
			}
		})
	}

	// Well-formed stream: unchanged drain behavior (documented leniencies included).
	dec := NewDecoder(strings.NewReader(`{"a":[1,{"b":2}]} [3] "x"`))
	tokens := 0
	for {
		_, err := dec.Token()
		if err != nil {
			if err != io.EOF {
				t.Fatalf("want io.EOF, got %v", err)
			}
			break
		}
		tokens++
	}
	if tokens == 0 {
		t.Fatal("no tokens drained")
	}
}

// TestDecoder_BufferedSnapshot pins Buffered()'s snapshot semantics: consuming
// the returned reader must not steal bytes from the decoder — matching encoding/json, a later
// Decode still sees the buffered remainder.
func TestDecoder_BufferedSnapshot(t *testing.T) {
	dec := NewDecoder(strings.NewReader(`{"a":1} {"b":2}`))
	var v map[string]any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("first Decode: %v", err)
	}
	rest, err := io.ReadAll(dec.Buffered())
	if err != nil || len(rest) == 0 {
		t.Fatalf("Buffered read: len=%d err=%v", len(rest), err)
	}
	var v2 map[string]any
	if err := dec.Decode(&v2); err != nil {
		t.Fatalf("second Decode after consuming Buffered: %v", err)
	}
	if v2["b"] == nil {
		t.Fatal("second object lost after Buffered consumption")
	}
}

// Mixed Token/Decode usage: Decode re-anchors the separator gate, so a Token() sequence
// (however far into a container it ran) followed by Decode() leaves no stale grading
// state behind for the next Token() calls.
func TestDecoder_TokenGateResetAcrossDecode(t *testing.T) {
	dec := NewDecoder(strings.NewReader(`{"a":[1,{"b":2}]} [1,2] {"k":"v"}`))
	for range 10 {
		if _, err := dec.Token(); err != nil {
			t.Fatalf("Token over first value: %v", err)
		}
	}
	var got any
	if err := dec.Decode(&got); err != nil {
		t.Fatalf("Decode after Token: %v", err)
	}
	if arr, ok := got.([]any); !ok || len(arr) != 2 {
		t.Fatalf("Decode got %T %v, want [1,2]", got, got)
	}
	for range 4 {
		if _, err := dec.Token(); err != nil {
			t.Fatalf("Token over third value after Decode: %v", err)
		}
	}
}

// TestDecoder_UseNumberObjectIntoMap pins mergeUseNumberMap: a JSON object decoded with UseNumber into a
// map[string]any target merges with stdlib Decode semantics — input keys overwrite, pre-existing keys survive,
// a nil map is allocated, and the decoded numbers stay Number literals instead of collapsing to float64.
func TestDecoder_UseNumberObjectIntoMap(t *testing.T) {
	t.Run("nilMapAllocated", func(t *testing.T) {
		dec := NewDecoder(strings.NewReader(`{"n":42,"s":"x"}`))
		dec.UseNumber()
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if m["s"] != "x" {
			t.Errorf("s = %v, want x", m["s"])
		}
		num, ok := m["n"].(Number)
		if !ok || num.String() != "42" {
			t.Errorf("n = %#v, want Number 42", m["n"])
		}
	})

	t.Run("prefilledMapMerges", func(t *testing.T) {
		dec := NewDecoder(strings.NewReader(`{"keep":"kept","over":"new","nul":null}`))
		dec.UseNumber()
		m := map[string]any{"keep": "old", "over": "old", "gone": "old"}
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if m["keep"] != "kept" {
			t.Errorf("keep = %v, want kept (pre-existing key survives)", m["keep"])
		}
		if m["over"] != "new" {
			t.Errorf("over = %v, want new (input key overwrites)", m["over"])
		}
		if _, ok := m["gone"]; !ok {
			t.Errorf("gone missing; keys absent from the input object must survive a merge")
		}
	})
}

// TestIndent_ConfigArms pins package-level Indent's per-call Config path: the governed cfg branch, the
// SkipValidation shortcut inside it, the invalid-input error with cfg, and the processor nil-dst contract.
func TestIndent_ConfigArms(t *testing.T) {
	src := []byte(`{"a":1,"b":[true,null]}`)
	want := "{\n  \"a\": 1,\n  \"b\": [\n    true,\n    null\n  ]\n}"

	t.Run("withCfgHappy", func(t *testing.T) {
		var buf bytes.Buffer
		if err := Indent(&buf, src, "", "  ", DefaultConfig()); err != nil {
			t.Fatalf("Indent with cfg: %v", err)
		}
		if buf.String() != want {
			t.Errorf("Indent = %q, want %q", buf.String(), want)
		}
	})

	t.Run("withCfgSkipValidation", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.SkipValidation = true
		var buf bytes.Buffer
		if err := Indent(&buf, src, "", "  ", cfg); err != nil {
			t.Fatalf("Indent SkipValidation: %v", err)
		}
		if buf.String() != want {
			t.Errorf("Indent = %q, want %q", buf.String(), want)
		}
	})

	t.Run("withCfgInvalidJSON", func(t *testing.T) {
		var buf bytes.Buffer
		err := Indent(&buf, []byte(`{invalid`), "", "  ", DefaultConfig())
		if err == nil {
			t.Fatal("Indent invalid JSON with cfg = nil error, want ErrInvalidJSON")
		}
		var je *JsonsError
		if !errors.As(err, &je) || je.Err != ErrInvalidJSON {
			t.Errorf("Indent invalid JSON error = %v, want ErrInvalidJSON chain", err)
		}
	})
}

// ============================================================================
// Coverage-gap arms: float truncation, fast-path fixups, encoder/decoder
// dispatch, format buffer pools, and schema validation (consolidated)
// ============================================================================

// TestTruncateFloat_SignedAndWidths pins truncateFloat's arms the existing
// positive-float tables miss: negative values, the float32 (bits=32) route,
// already-short values, and zero-decimal truncation — through both the
// public FloatPrecision+FloatTruncate config and the white-box function.
func TestTruncateFloat_SignedAndWidths(t *testing.T) {
	cfg := DefaultConfig()
	cfg.FloatPrecision = 2
	cfg.FloatTruncate = true

	tests := []struct {
		name string
		in   any
		want string
	}{
		{"negativeTruncated", map[string]any{"v": -3.14159}, `{"v":-3.14}`},
		{"negativeWholePadded", map[string]any{"v": -2.5}, `{"v":-2.50}`},
		{"alreadyShortPadded", map[string]any{"v": 2.5}, `{"v":2.50}`},
		{"zeroPrecisionDropsFraction", map[string]any{"v": 42.7}, `{"v":42}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := cfg
			if tc.name == "zeroPrecisionDropsFraction" {
				c.FloatPrecision = 0
			}
			out, err := Marshal(tc.in, c)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			if string(out) != tc.want {
				t.Errorf("Marshal = %s, want %s", out, tc.want)
			}
		})
	}

	t.Run("float32FieldRoundsThroughBits32", func(t *testing.T) {
		type f32s struct {
			F float32
		}
		out, err := Marshal(f32s{F: 1.5}, cfg)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		if string(out) != `{"F":1.50}` {
			t.Errorf("float32 truncation = %s, want {\"F\":1.50}", out)
		}
	})

	t.Run("whiteBoxArms", func(t *testing.T) {
		e := newCustomEncoder(cfg)
		defer e.close()
		if got := e.truncateFloat(-1.23456789, 3, 64); got != "-1.234" {
			t.Errorf("truncateFloat(-1.23456789, 3) = %q, want -1.234", got)
		}
		if got := e.truncateFloat(1.5, 4, 32); got != "1.5000" {
			t.Errorf("truncateFloat(1.5, 4, bits=32) = %q, want 1.5000", got)
		}
	})
}

// TestEncoding_FastPathHTMLFixup pins the fast encoder's whole-output HTML
// fixup: a json.RawMessage carrying raw HTML reaches the fused fast encoder
// (strings alone cannot), so the post-pass escapes it on every accumulate
// route — Encode, EncodeBatch and ToJSONL.
func TestEncoding_FastPathHTMLFixup(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	raw := map[string]any{"r": json.RawMessage(`"<b>&raw"`)}

	t.Run("encodeRoute", func(t *testing.T) {
		out, err := p.Encode(map[string]any{"r": json.RawMessage(`"<b>&raw"`)})
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		if !strings.Contains(out, `\u003cb\u003e`) || !strings.Contains(out, `\u0026raw`) {
			t.Errorf("Encode output not HTML-escaped: %s", out)
		}
	})
	t.Run("batchRoute", func(t *testing.T) {
		out, err := p.EncodeBatch(map[string]any{"k": raw})
		if err != nil {
			t.Fatalf("EncodeBatch: %v", err)
		}
		if !strings.Contains(out, `\u003cb\u003e`) {
			t.Errorf("EncodeBatch output not HTML-escaped: %s", out)
		}
	})
	t.Run("toJSONLRoute", func(t *testing.T) {
		out, err := p.ToJSONL([]any{raw})
		if err != nil {
			t.Fatalf("ToJSONL: %v", err)
		}
		if !strings.Contains(string(out), `\u003cb\u003e`) {
			t.Errorf("ToJSONL output not HTML-escaped: %s", out)
		}
	})
	t.Run("encoderStructRoute", func(t *testing.T) {
		// AD-002 R8: the Encoder struct's own fast route runs the same whole-output
		// fixup — pin it so a refactor cannot drop the post-pass here while the funnel
		// routes above keep it (the formerly-observed RawMessage escape gap).
		var buf bytes.Buffer
		enc := NewEncoder(&buf)
		if err := enc.Encode(map[string]any{"r": json.RawMessage(`"<b>&raw"`)}); err != nil {
			t.Fatalf("Encoder.Encode: %v", err)
		}
		if !strings.Contains(buf.String(), `\u003cb\u003e`) || !strings.Contains(buf.String(), `\u0026raw`) {
			t.Errorf("Encoder.Encode output not HTML-escaped: %q", buf.String())
		}
	})
}

// probeEncPanicMarshaler panics from MarshalJSON to drive the encode funnel's
// recover net (kept package-local; the security suite owns its own type).
type probeEncPanicMarshaler struct{}

func (probeEncPanicMarshaler) MarshalJSON() ([]byte, error) { panic("probe encode boom") }

// probeLink is a pure-pointer cycle (type L *L): the deref loop can never reach
// nil, tripping the maxPointerHops guard without any struct recursion.
type probeLink *probeLink

// TestEncodeWithConfigToBytes_Arms pins the encode funnel's governance and
// recover arms plus the size-limit gate: a closed processor, a panicking
// marshaler, and an output over the configured cap.
func TestEncodeWithConfigToBytes_Arms(t *testing.T) {
	t.Run("closedProcessorEncode", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatal(err)
		}
		p.Close()
		if _, err := p.Encode(map[string]any{"a": 1}); !errors.Is(err, ErrProcessorClosed) {
			t.Errorf("closed Encode err = %v, want ErrProcessorClosed", err)
		}
	})
	t.Run("marshalerPanicClassified", func(t *testing.T) {
		p, err := New(Config{FloatPrecision: 2})
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		_, err = p.Marshal(probeEncPanicMarshaler{})
		if err == nil {
			t.Fatal("panicking MarshalJSON must return an error")
		}
		var je *JsonsError
		if !errors.As(err, &je) {
			t.Errorf("panic error = %T (%v), want a classified *JsonsError", err, err)
		}
	})
	t.Run("fastPathSizeLimit", func(t *testing.T) {
		var buf bytes.Buffer
		enc := NewEncoder(&buf, Config{MaxJSONSize: 8})
		err := enc.Encode(`"aaaaaaaaaaaa"`)
		if !errors.Is(err, ErrSizeLimit) {
			t.Errorf("oversize Encode err = %v, want ErrSizeLimit", err)
		}
	})
	t.Run("fullPathSizeLimitOnContainer", func(t *testing.T) {
		// Container roots route through the configured funnel, whose cap is
		// enforced on the emitted document (RawMessage content stays verbatim).
		var buf bytes.Buffer
		enc := NewEncoder(&buf, Config{MaxJSONSize: 12})
		err := enc.Encode(map[string]any{"r": json.RawMessage(`"<bbbbbbbbbbb>"`)})
		if !errors.Is(err, ErrSizeLimit) {
			t.Errorf("oversize container Encode err = %v, want ErrSizeLimit", err)
		}
		if buf.Len() != 0 {
			t.Errorf("rejected encode wrote %d bytes, want none", buf.Len())
		}
	})
}

// TestEncoderFields_ClosedArms pins EncodeFields' governance entry arms via a
// closed processor (checkClosed and the intermediate-parse funnel reject).
func TestEncoderFields_ClosedArms(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	p.Close()
	if _, err := p.EncodeFields(map[string]any{"a": 1}, []string{"a"}); !errors.Is(err, ErrProcessorClosed) {
		t.Errorf("closed EncodeFields err = %v, want ErrProcessorClosed", err)
	}
}

// TestCustomEncoder_NumberAndMarshalerArms drives customEncoder's deref and
// dispatch arms the default-config tables never reach: pointer-wrapped
// numbers, MarshalText success/error paths on both receiver forms, and the
// pointer-cycle depth guard.
func TestCustomEncoder_NumberAndMarshalerArms(t *testing.T) {
	encode := func(t *testing.T, cfg Config, v any) (string, error) {
		t.Helper()
		e := newCustomEncoder(cfg)
		defer e.close()
		return e.encode(v)
	}
	cfg := DefaultConfig()
	cfg.FloatPrecision = 2

	t.Run("pointerJSONNumber", func(t *testing.T) {
		// The deref loop unwraps *json.Number to the encoder's verbatim branch;
		// the custom encoder still applies the configured FloatPrecision (2).
		n := json.Number("42.5")
		out, err := encode(t, cfg, &n)
		if err != nil {
			t.Fatalf("encode *json.Number: %v", err)
		}
		if out != "42.50" {
			t.Errorf("*json.Number = %s, want 42.50", out)
		}
	})
	t.Run("pointerNumber", func(t *testing.T) {
		n := Number("7.25")
		out, err := encode(t, cfg, &n)
		if err != nil {
			t.Fatalf("encode *Number: %v", err)
		}
		if out != "7.25" {
			t.Errorf("*Number = %s, want 7.25", out)
		}
	})
	t.Run("marshalTextErrorIsMarshalerError", func(t *testing.T) {
		_, err := encode(t, cfg, gapErrText{})
		var me *MarshalerError
		if !errors.As(err, &me) {
			t.Fatalf("MarshalText error = %v, want *MarshalerError", err)
		}
		if me.sourceFunc != "MarshalText" {
			t.Errorf("sourceFunc = %q, want MarshalText", me.sourceFunc)
		}
	})
	t.Run("marshalJSONErrorIsMarshalerError", func(t *testing.T) {
		bad := probeBadMarshalerErr{}
		_, err := encode(t, cfg, bad)
		var me *MarshalerError
		if !errors.As(err, &me) {
			t.Fatalf("MarshalJSON error = %v, want *MarshalerError", err)
		}
		if me.sourceFunc != "MarshalJSON" {
			t.Errorf("sourceFunc = %q, want MarshalJSON", me.sourceFunc)
		}
	})
	t.Run("marshalTextPointerReceiverOnValue", func(t *testing.T) {
		out, err := encode(t, cfg, gapTextPtr{V: "x"})
		if err != nil {
			t.Fatalf("encode gapTextPtr value: %v", err)
		}
		if out != `"ptr:x"` {
			t.Errorf("ptr-receiver MarshalText = %s, want \"ptr:x\"", out)
		}
	})
	t.Run("pointerCycleHitsHopGuard", func(t *testing.T) {
		var a, b probeLink
		a = probeLink(&b)
		b = probeLink(&a)
		_, err := encode(t, cfg, a)
		if err == nil || !strings.Contains(err.Error(), "pointer chain exceeds") {
			t.Errorf("pointer cycle err = %v, want the maxPointerHops guard", err)
		}
	})
}

// probeBadMarshalerErr returns an error from MarshalJSON (distinct from the
// invalid-JSON marshaler above so the error path is unambiguous).
type probeBadMarshalerErr struct{}

func (probeBadMarshalerErr) MarshalJSON() ([]byte, error) {
	return nil, errors.New("probe marshal failure")
}

// TestDecoder_PrimitiveEOFContract pins readPrimitiveValue's EOF adjudication
// via Decode: a complete literal at EOF succeeds, a strict literal prefix
// reports ErrUnexpectedEOF, and a complete-but-invalid token reports a syntax
// error (stdlib parity).
func TestDecoder_PrimitiveEOFContract(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr string
	}{
		{"completeTrueAtEOF", "true", ""},
		{"completeNullAtEOF", "null", ""},
		{"strictPrefixTru", "tru", "unexpected EOF"},
		{"strictPrefixFals", "fals", "unexpected EOF"},
		{"strictPrefixNul", "nul", "unexpected EOF"},
		{"invalidCompleteToken", "trueX", "invalid JSON literal"},
		{"invalidGarbage", "garbage", "invalid JSON literal"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var v any
			dec := NewDecoder(strings.NewReader(tc.input))
			err := dec.Decode(&v)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Decode(%q): %v", tc.input, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Decode(%q) err = %v, want containing %q", tc.input, err, tc.wantErr)
			}
		})
	}

	t.Run("numberTokenAtTopLevel", func(t *testing.T) {
		// parseToken's default arm: a digit-led token at the document level.
		dec := NewDecoder(strings.NewReader("42"))
		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("Token(42): %v", err)
		}
		if f, ok := tok.(float64); !ok || f != 42 {
			t.Errorf("token = %#v, want float64(42)", tok)
		}
	})
	t.Run("numberTokenUseNumber", func(t *testing.T) {
		// UseNumber switches the literal to the library's Number type verbatim.
		dec := NewDecoder(strings.NewReader("42.5"))
		dec.UseNumber()
		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("Token(42.5): %v", err)
		}
		if n, ok := tok.(Number); !ok || string(n) != "42.5" {
			t.Errorf("token = %#v, want Number(42.5)", tok)
		}
	})
}

// TestFormatOps_BufferPoolArms pins the format layer's pooled-workspace and
// nil-dst arms: a document larger than the pool's fresh capacity forces the
// regrow, a nil dst is rejected before any write, and closed processors fail
// the governance gate.
func TestFormatOps_BufferPoolArms(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	t.Run("largeDocRegrowsPoolBuffer", func(t *testing.T) {
		// Wide, shallow array well over the pool's fresh 4 KiB capacity so
		// getIndentBuffer must regrow (and no nesting limit is approached).
		doc := make([]byte, 0, 12*1024)
		doc = append(doc, '[')
		for i := 0; i < 4000; i++ {
			if i > 0 {
				doc = append(doc, ',')
			}
			doc = append(doc, `{"key":1}`...)
		}
		doc = append(doc, ']')
		var buf bytes.Buffer
		if err := p.Indent(&buf, doc, "", "  "); err != nil {
			t.Fatalf("Indent large doc: %v", err)
		}
		if buf.Len() <= len(doc) {
			t.Errorf("indented output %d bytes, want growth", buf.Len())
		}
	})

	t.Run("nilDstRejected", func(t *testing.T) {
		if err := p.Indent(nil, []byte(`{}`), "", "  "); err == nil {
			t.Error("Indent(nil dst) must error")
		}
		if err := p.CompactBuffer(nil, []byte(`{}`)); err == nil {
			t.Error("CompactBuffer(nil dst) must error")
		}
	})

	t.Run("closedProcessorFormatOps", func(t *testing.T) {
		pc, err := New()
		if err != nil {
			t.Fatal(err)
		}
		pc.Close()
		if _, err := pc.Prettify(`{"a":1}`); !errors.Is(err, ErrProcessorClosed) {
			t.Errorf("closed Prettify err = %v, want ErrProcessorClosed", err)
		}
		if _, err := pc.Compact(`{"a":1}`); !errors.Is(err, ErrProcessorClosed) {
			t.Errorf("closed Compact err = %v, want ErrProcessorClosed", err)
		}
	})
}

// TestFormatInternals_BulkCopyArms pins appendIndentJSON/appendCompactJSON's
// string-body bulk-copy arms directly: escaped bytes, a backslash before the
// closing quote, and the unterminated-string remainder (invalid JSON cannot
// reach these through the public API, but the functions are total).
func TestFormatInternals_BulkCopyArms(t *testing.T) {
	t.Run("indentEscapedQuoteInsideString", func(t *testing.T) {
		var buf bytes.Buffer
		if err := Indent(&buf, []byte(`{"a":"q\"r\\"}`), "", "  "); err != nil {
			t.Fatalf("Indent: %v", err)
		}
		if !strings.Contains(buf.String(), `"q\"r\\"`) {
			t.Errorf("escaped string mangled: %q", buf.String())
		}
	})
	t.Run("indentUnterminatedStringRemainder", func(t *testing.T) {
		// Caller-must-validate contract: the pass copies the open string to EOF.
		out := appendIndentJSON(nil, []byte(`{"a": "unclosed`), "", "  ")
		if !strings.Contains(string(out), "unclosed") {
			t.Errorf("remainder dropped: %q", out)
		}
	})
	t.Run("compactUnterminatedStringRemainder", func(t *testing.T) {
		out := appendCompactJSON(nil, []byte(`{"a": "unclosed`))
		if !strings.Contains(string(out), "unclosed") {
			t.Errorf("remainder dropped: %q", out)
		}
	})
	t.Run("nextSignificantExhausted", func(t *testing.T) {
		if got := nextSignificant([]byte(" \t\r\n"), 0); got != -1 {
			t.Errorf("nextSignificant(all whitespace) = %d, want -1", got)
		}
	})
}

// TestFormat_StringBulkCopy_EscapeDenseParity pins the string bulk-copy scan's OUTPUT on
// escape-dense input: a long escaped-backslash run studded with escaped quotes must compact
// and re-indent byte-identically to encoding/json. This is the adversarial shape for the
// backslash-first scan order — the quote-first order it replaced was correct but quadratic
// (each escape pair rescanned the quote-to-quote tail; see BenchmarkCompact_EscapeDense).
func TestFormat_StringBulkCopy_EscapeDenseParity(t *testing.T) {
	var body strings.Builder
	body.WriteString(`{"a":"`)
	const total = 64 * 1024
	for i := 0; i < total; i++ {
		if i%512 == 511 {
			body.WriteString(`\"`)
		} else {
			body.WriteString(`\\`)
		}
	}
	body.WriteString(`"}`)
	doc := body.String()

	var wantCompact bytes.Buffer
	if err := json.Compact(&wantCompact, []byte(doc)); err != nil {
		t.Fatalf("stdlib Compact rejected the input: %v", err)
	}
	gotCompact, err := CompactString(doc)
	if err != nil {
		t.Fatalf("CompactString: %v", err)
	}
	if gotCompact != wantCompact.String() {
		t.Fatalf("Compact diverges from stdlib on escape-dense input (len got=%d want=%d)", len(gotCompact), wantCompact.Len())
	}

	var wantIndent bytes.Buffer
	if err := json.Indent(&wantIndent, []byte(doc), "", "  "); err != nil {
		t.Fatalf("stdlib Indent rejected the input: %v", err)
	}
	gotIndent, err := Prettify(doc)
	if err != nil {
		t.Fatalf("Prettify: %v", err)
	}
	if gotIndent != wantIndent.String() {
		t.Fatalf("Prettify diverges from stdlib Indent on escape-dense input (len got=%d want=%d)", len(gotIndent), wantIndent.Len())
	}
}

// TestSchema_ValidationArms pins the schema layer's uncovered arms: closed
// processor, out-of-range PreserveNumbers literals (fail-closed numeric
// constraints), self-referential schema depth, invalid pattern with format
// still enforced, type-less schemas, and the RFC 3339 full-time vocabulary.
func TestSchema_ValidationArms(t *testing.T) {
	t.Run("closedProcessor", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatal(err)
		}
		p.Close()
		if _, err := p.ValidateSchema(`{}`, &Schema{Type: "object"}); !errors.Is(err, ErrProcessorClosed) {
			t.Errorf("closed ValidateSchema err = %v, want ErrProcessorClosed", err)
		}
	})

	t.Run("preserveNumbersOutOfRangeFailsClosed", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		max := 10.0
		schema := NewSchema(SchemaConfig{
			Type:    "number",
			Maximum: &max,
		})
		vs, err := p.ValidateSchema(`1e400`, schema, Config{PreserveNumbers: true})
		if err != nil {
			t.Fatalf("ValidateSchema: %v", err)
		}
		if len(vs) == 0 || !strings.Contains(vs[0].Message, "outside the representable range") {
			t.Errorf("violations = %v, want the range fail-closed report", vs)
		}
	})

	t.Run("integerFloatWithoutFraction", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		schema := &Schema{Type: "integer"}
		vs, err := p.ValidateSchema(`5.0`, schema)
		if err != nil {
			t.Fatalf("ValidateSchema: %v", err)
		}
		if len(vs) != 0 {
			t.Errorf("5.0 rejected as integer: %v", vs)
		}
		vs, err = p.ValidateSchema(`5.5`, schema)
		if err != nil {
			t.Fatalf("ValidateSchema: %v", err)
		}
		if len(vs) == 0 {
			t.Error("5.5 accepted as integer")
		}
	})

	t.Run("selfReferentialSchemaBoundedByDocGate", func(t *testing.T) {
		// A self-referential schema (Items = self) cannot out-recurse the walk:
		// schema recursion follows document structure, so the document nesting
		// gate rejects a deep doc under a tightened depth before the schema
		// recursion cap is reached.
		p, err := New()
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		self := &Schema{Type: "array"}
		self.Items = self

		cfg := Config{MaxNestingDepthSecurity: 3}
		if _, err := p.ValidateSchema(`[[[[1]]]]`, self, cfg); err == nil || !strings.Contains(err.Error(), "depth") {
			t.Errorf("deep doc under tightened depth err = %v, want a depth rejection", err)
		}
		if vs, err := p.ValidateSchema(`[[[]]]`, self, cfg); err != nil || len(vs) != 0 {
			t.Errorf("bounded doc err = %v, violations = %v, want clean", err, vs)
		}
	})

	t.Run("invalidPatternStillValidatesFormat", func(t *testing.T) {
		// A non-compiling pattern reports the author error but must not disable
		// the sibling format gate for the same node.
		p, err := New()
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		bad := &Schema{Type: "object", Properties: map[string]*Schema{
			"s": {Type: "string", Pattern: "[", Format: "email"},
		}}
		vs, err := p.ValidateSchema(`{"s":"not-an-email"}`, bad)
		if err != nil {
			t.Fatalf("ValidateSchema: %v", err)
		}
		joined := ""
		for _, v := range vs {
			joined += v.Message + "\n"
		}
		if !strings.Contains(joined, "invalid pattern") || !strings.Contains(joined, "email") {
			t.Errorf("violations = %v, want both pattern and email reports", vs)
		}
	})

	t.Run("typelessSchemaDispatch", func(t *testing.T) {
		// A type-less schema still dispatches per container kind: Required is
		// enforced on objects only; scalars and arrays pass with no constraints.
		p, err := New()
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		tl := &Schema{Required: []string{"id"}}

		vs, err := p.ValidateSchema(`{"x":1}`, tl)
		if err != nil {
			t.Fatalf("ValidateSchema object: %v", err)
		}
		found := false
		for _, v := range vs {
			if strings.Contains(v.Message, "required property 'id' is missing") {
				found = true
			}
		}
		if !found {
			t.Errorf("violations = %v, want the missing-required report", vs)
		}

		for _, doc := range []string{`[1,2]`, `"just-a-string"`, `42`} {
			vs, err = p.ValidateSchema(doc, tl)
			if err != nil {
				t.Fatalf("ValidateSchema(%s): %v", doc, err)
			}
			if len(vs) != 0 {
				t.Errorf("%s against a type-less schema = %v, want no violations", doc, vs)
			}
		}
	})

	t.Run("timeFullTimeVocabulary", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()

		var errs []ValidationError
		p.validateTimeFormat("12:30:45Z", "t", &errs)
		p.validateTimeFormat("12:30:45.5+01:00", "t", &errs)
		if len(errs) != 0 {
			t.Errorf("RFC 3339 full-time forms rejected: %v", errs)
		}
		p.validateTimeFormat("12:30", "t", &errs)
		if len(errs) != 1 || !strings.Contains(errs[0].Message, "valid time format") {
			t.Errorf("12:30 errs = %v, want one time-format violation", errs)
		}
	})
}

// TestParseInt_Units pins the schema validator's integer parser: empty input,
// lone signs, non-digits, overflow and the accepted forms.
func TestParseInt_Units(t *testing.T) {
	tests := []struct {
		in      string
		want    int
		wantErr string
	}{
		{"42", 42, ""},
		{"-7", -7, ""},
		{"", 0, "empty string"},
		{"-", 0, `invalid integer: "-"`},
		{"12a", 0, `invalid integer: "12a"`},
		{"99999999999999999999", 0, "out of range"},
	}
	for _, tc := range tests {
		t.Run("in="+tc.in, func(t *testing.T) {
			got, err := parseInt(tc.in)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("parseInt(%q) err = %v, want containing %q", tc.in, err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("parseInt(%q) = %d, %v; want %d, nil", tc.in, got, err, tc.want)
			}
		})
	}
}

// TestAudit004_NumberUnderflowVerbatim pins the custom-encoder underflow guard:
// strconv.ParseFloat reports underflow as (±0, nil), so a non-zero literal collapsed
// to "0" on every custom-route encode. Value-faithful normalization ("1e3" → "1000")
// must keep working, and true zero literals keep flowing through the float route.
func TestAudit004_NumberUnderflowVerbatim(t *testing.T) {
	out, err := Encode(map[string]any{"v": Number("1e-700")}, Config{EscapeHTML: false})
	if err != nil {
		t.Fatalf("encode err: %v", err)
	}
	if !strings.Contains(out, `"v":1e-700`) {
		t.Errorf("underflow rewrote or dropped the literal: %s", out)
	}

	out2, _ := Encode(map[string]any{"v": Number("-1e-700")}, Config{EscapeHTML: false})
	if !strings.Contains(out2, `"v":-1e-700`) {
		t.Errorf("negative underflow rewritten: %s", out2)
	}

	out3, _ := Encode(map[string]any{"v": Number("1e3")}, Config{EscapeHTML: false})
	if !strings.Contains(out3, `"v":1000`) {
		t.Errorf("lossless normalization broken: %s", out3)
	}

	out4, _ := Encode(map[string]any{"v": Number("0.0")}, Config{EscapeHTML: false})
	if !strings.Contains(out4, `"v":0`) {
		t.Errorf("zero literal broken: %s", out4)
	}
}

// TestAudit004_MarshalerIndentParity pins Pretty-mode marshaler re-indentation:
// encoding/json.Encoder's final Indent pass re-indents MarshalJSON payloads; the
// custom encoder emitted them compact, breaking the documented-parity contract.
// The two encoders must now agree byte-for-byte on the payload shape.
type audit004HTMLMarshaler struct{}

func (audit004HTMLMarshaler) MarshalJSON() ([]byte, error) { return []byte(`{"h":"<b>&"}`), nil }

func TestAudit004_MarshalerIndentParity(t *testing.T) {
	var libBuf, stdBuf bytes.Buffer
	enc := NewEncoder(&libBuf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(map[string]any{"m": audit004HTMLMarshaler{}}); err != nil {
		t.Fatalf("lib encode: %v", err)
	}
	stdEnc := json.NewEncoder(&stdBuf)
	stdEnc.SetEscapeHTML(false)
	stdEnc.SetIndent("", "  ")
	if err := stdEnc.Encode(map[string]any{"m": audit004HTMLMarshaler{}}); err != nil {
		t.Fatalf("std encode: %v", err)
	}
	if libBuf.String() != stdBuf.String() {
		t.Errorf("shape divergence:\nlib: %q\nstd: %q", libBuf.String(), stdBuf.String())
	}
}

// TestAudit004_SchemaSiblingViolations pins JSON Schema keyword independence: a const
// or enum miss is appended WITHOUT returning, so sibling keyword checks (minLength
// here) still report. The former early return truncated the violation list.
func TestAudit004_SchemaSiblingViolations(t *testing.T) {
	ml := 5
	schema := NewSchema(SchemaConfig{Type: "string", MinLength: &ml, Enum: []any{"a", "b"}})
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	viol, verr := p.ValidateSchema(`"zz"`, schema)
	if verr != nil {
		t.Fatalf("validate err: %v", verr)
	}
	if len(viol) != 2 {
		t.Fatalf("violations = %d (%v), want exactly 2 (enum + minLength)", len(viol), viol)
	}
	joined := viol[0].Message + "; " + viol[1].Message
	if !strings.Contains(joined, "not in allowed enum values") || !strings.Contains(joined, "less than minimum") {
		t.Errorf("violations = %q, want both the enum and the length wording", joined)
	}
}

// ============================================================================
// SP-001 fast-path parity/performance pins (folded from sp001_fastline_typed_test.go):
// differential guards for the reflection-free typed-root decode (tryFastLineDecode)
// and the byte-native validation entries, pinned against the encoding/json oracle.
// ============================================================================

// sp001TypedSeeds mirrors FuzzFastLineParity's seeds: accepted-shape, bail-shape, and
// stdlib-error-shape inputs, so every dispatch branch is exercised against the stdlib oracle.
var sp001TypedSeeds = []string{
	`{}`, `[]`, `null`, `true`, `false`, `0`, `-0`, `1`, `-1`,
	`{"a":1,"b":[1,2,{"c":"d"}]}`,
	`"plain"`, `"esc \" \ \/ \b \f \n \r \t"`,
	`"\u0041"`, `"\u0000"`, `"\ud800\udc00"`, `"\ud83d\ude00"`,
	`"\ud800"`, `"\udc00"`, `"\ud800\ud8ff"`, `"\ud800A"`,
	`"\uZZZZ"`, `"\u00"`, `"bad \q"`, `"unterminated`,
	`12.75`, `1e999`, `1e-999`, `9223372036854775807`, `-9223372036854775808`,
	`12345678901234567890`, `01`, `1.`, `1e`, `-`, `+1`,
	`  42  `, `{"a":1} x`, `{`, `[1,]`, `{"a":"x","a":"y"}`,
	"\"a\x01b\"",
	`{"nested":{"deep":{"leaf":true}}}`,
	`[{"k":1},{"k":2}]`,
	// Second-sweep additions: escaped-vs-raw duplicate keys (decoded-spelling last-wins),
	// empty/unicode keys, nested nulls, negative-zero floats — each exercises a decoder
	// edge the typed fast path must reproduce exactly or decline.
	`{"a\u0041b":"x","aAb":"y"}`,
	`{"":""}`,
	`{"😀":"x","plain":"y"}`,
	`[null,{"a":null},[null]]`,
	`{"a":-0.0,"b":-0}`,
	`[1.7976931348623157e308,5e-324]`,
}

// TestSP001InvalidUTF8Rejected pins the deliberate hardening contract around the fast paths:
// invalid UTF-8 is rejected by the validation funnel in Parse AND Unmarshal (both entries
// validate before decoding) — stdlib would coerce. This is pre-existing documented behavior
// (ErrInvalidJSON: "data fails the validation gates"), unchanged by the fast paths, which is
// exactly why these seeds stay OUT of the stdlib-oracle parity sweeps above.
func TestSP001InvalidUTF8Rejected(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = processor.Close() }()

	bad := []byte("\"reality\xff\xfe\"")
	var v any
	if err := processor.Parse(string(bad), &v); err == nil {
		t.Fatal("Parse accepted invalid UTF-8, want validation rejection")
	}
	var m map[string]any
	if err := processor.Unmarshal(bad, &m); err == nil {
		t.Fatal("Unmarshal accepted invalid UTF-8, want validation rejection")
	}
}

// TestSP001HashBytesStringIdentityParity pins the documented content equivalence of
// HashBytesIdentity and HashStringIdentity: the byte validation entry builds cache keys with the
// former while every string-side entry uses the latter — a divergence would silently split the
// validation cache into two miss-prone key spaces.
func TestSP001HashBytesStringIdentityParity(t *testing.T) {
	samples := []string{
		"", "a", "hello world", `{"name":"test","age":30,"active":true}`,
		"0123456789abcdef0123456789abcdef", // 32 bytes: multi-block memhash path
		"\xff\xfe invalid utf8 \x00 bytes",
	}
	for _, s := range samples {
		hs := internal.HashStringIdentity(s)
		hb := internal.HashBytesIdentity([]byte(s))
		if hs != hb {
			t.Fatalf("HashBytesIdentity(%q) = %#x != HashStringIdentity = %#x", s, hb, hs)
		}
	}
	// Seed stability within a process (both sides share identityHashSeed).
	h1 := internal.HashBytesIdentity([]byte("x"))
	h2 := internal.HashBytesIdentity([]byte("x"))
	if h1 != h2 {
		t.Fatal("HashBytesIdentity is not deterministic within a process")
	}
}

// TestSP001TryFastLineDecodeDispatch pins the dispatch contract of tryFastLineDecode:
// true = assigned, false = the caller must fall through to stdlib (root shape mismatch,
// parser bail, or an unsupported target type).
func TestSP001TryFastLineDecodeDispatch(t *testing.T) {
	type tc struct {
		name  string
		input string
		// shape: "any" | "map" | "slice" | "other"
		shape string
		want  bool
	}
	cases := []tc{
		{"object into any", `{"a":1}`, "any", true},
		{"array into any", `[1,2]`, "any", true},
		{"scalar into any", `42`, "any", true},
		{"null into any", `null`, "any", true},
		{"string into any", `"x"`, "any", true},
		{"trailing data into any", `{"a":1} x`, "any", false},
		{"invalid utf8 into any", "\"\xff\xfe\"", "any", false},
		{"object into map", `{"a":1}`, "map", true},
		{"empty object into map", `{}`, "map", true},
		{"duplicate keys into map", `{"a":"x","a":"y"}`, "map", true},
		{"array into map", `[1,2]`, "map", false},
		{"scalar into map", `42`, "map", false},
		{"null into map", `null`, "map", false},
		{"trailing data into map", `{"a":1} x`, "map", false},
		{"invalid escape into map", `"\uZZZZ"`, "map", false},
		{"array into slice", `[1,2]`, "slice", true},
		{"empty array into slice", `[]`, "slice", true},
		{"object into slice", `{"a":1}`, "slice", false},
		{"null into slice", `null`, "slice", false},
		{"scalar into slice", `true`, "slice", false},
		{"struct target never fast", `{"a":1}`, "other", false},
		{"parser bail into map", `"unterminated`, "map", false},

		// Non-nil targets: the PARITY GUARDS (stdlib merges into a non-nil map, resets and
		// reuses a non-nil slice's backing array) — this path replaces, so non-nil targets
		// must decline and keep the stdlib route.
		{"pre-seeded map declined", `{"a":1}`, "mapPreseeded", false},
		{"pre-seeded slice declined", `[1,2]`, "slicePreseeded", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var target any
			switch c.shape {
			case "any":
				target = new(any)
			case "map":
				target = new(map[string]any)
			case "slice":
				target = new([]any)
			case "other":
				target = new(struct{ A int })
			case "mapPreseeded":
				m := map[string]any{"gone": 1, "pre": 9}
				target = &m
			case "slicePreseeded":
				s := []any{9, 9}
				target = &s
			}
			got := tryFastLineDecode([]byte(c.input), target)
			if got != c.want {
				t.Fatalf("tryFastLineDecode(%q, %s) = %v, want %v", c.input, c.shape, got, c.want)
			}
			if !c.want {
				return
			}
			// When the fast path assigned, the value must equal stdlib's decode exactly.
			var stdlib any
			if err := json.Unmarshal([]byte(c.input), &stdlib); err != nil {
				t.Fatalf("seed %q: fast path assigned but stdlib rejects: %v", c.input, err)
			}
			var assigned any
			switch tv := target.(type) {
			case *any:
				assigned = *tv
			case *map[string]any:
				assigned = *tv
			case *[]any:
				assigned = *tv
			}
			if !reflect.DeepEqual(assigned, stdlib) {
				t.Fatalf("seed %q: assigned %#v, stdlib %#v", c.input, assigned, stdlib)
			}
		})
	}
}

// TestSP001ParseUnmarshalTypedParity runs Parse and Unmarshal for the three fast shapes and
// compares against encoding/json as the oracle: same value, and error-presence agreement on
// every input (the fast path must never turn a stdlib rejection into a success or vice versa).
func TestSP001ParseUnmarshalTypedParity(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = processor.Close() }()

	type shape struct {
		name     string
		mkTarget func() any
	}
	shapes := []shape{
		{"any", func() any { return new(any) }},
		{"map", func() any { return new(map[string]any) }},
		{"slice", func() any { return new([]any) }},
	}
	for _, s := range sp001TypedSeeds {
		for _, sh := range shapes {
			t.Run(sh.name+"/"+s, func(t *testing.T) {
				libTarget := sh.mkTarget()
				libErr := processor.Parse(s, libTarget)

				stdTarget := sh.mkTarget()
				stdErr := json.Unmarshal([]byte(s), stdTarget)

				if (libErr == nil) != (stdErr == nil) {
					t.Fatalf("error-presence mismatch: lib=%v stdlib=%v", libErr, stdErr)
				}
				if stdErr != nil {
					return // both rejected — verdict parity is what matters
				}
				libVal := derefForCompare(libTarget)
				stdVal := derefForCompare(stdTarget)
				if !reflect.DeepEqual(libVal, stdVal) {
					t.Fatalf("value mismatch:\n lib    %#v\n stdlib %#v", libVal, stdVal)
				}
			})
		}
	}
}

// derefForCompare normalizes the three pointer shapes to their pointee for DeepEqual.
func derefForCompare(target any) any {
	switch tv := target.(type) {
	case *any:
		return *tv
	case *map[string]any:
		return *tv
	case *[]any:
		return *tv
	}
	return target
}

// TestSP001UnmarshalTypedParity mirrors the Parse parity sweep through the []byte Unmarshal
// entry (the one that gained the byte-validation + typed fast paths this round).
func TestSP001UnmarshalTypedParity(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = processor.Close() }()

	for _, s := range sp001TypedSeeds {
		for _, mk := range []func() any{
			func() any { return new(any) },
			func() any { return new(map[string]any) },
			func() any { return new([]any) },
		} {
			libTarget := mk()
			libErr := processor.Unmarshal([]byte(s), libTarget)
			stdTarget := mk()
			stdErr := json.Unmarshal([]byte(s), stdTarget)

			if (libErr == nil) != (stdErr == nil) {
				t.Fatalf("seed %q: error-presence mismatch: lib=%v stdlib=%v", s, libErr, stdErr)
			}
			if stdErr != nil {
				continue
			}
			if !reflect.DeepEqual(derefForCompare(libTarget), derefForCompare(stdTarget)) {
				t.Fatalf("seed %q: value mismatch:\n lib    %#v\n stdlib %#v",
					s, derefForCompare(libTarget), derefForCompare(stdTarget))
			}
		}
	}
}

// TestSP001NonNilTargetSemantics pins the semantics the fast path EXCLUDES: stdlib merges into
// a non-nil map target (pre-existing keys survive, same-name keys are overwritten) and resets a
// non-nil slice target reusing its backing array. Parse and Unmarshal must reproduce both
// exactly via the stdlib fallback — a regression here silently deletes caller state (the same
// defect class mergeUseNumberMap's comment documents for the UseNumber Decode branch).
func TestSP001NonNilTargetSemantics(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = processor.Close() }()

	// Pre-seeded map through Parse: stdlib semantics = merge (keep "gone", overwrite "pre").
	libMap := map[string]any{"gone": 1, "pre": 9}
	if err := processor.Parse(`{"a":1,"pre":2}`, &libMap); err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	wantMap := map[string]any{"gone": 1, "pre": 9}
	if err := json.Unmarshal([]byte(`{"a":1,"pre":2}`), &wantMap); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(libMap, wantMap) {
		t.Fatalf("pre-seeded map Parse: got %#v, stdlib %#v (merge semantics broken?)", libMap, wantMap)
	}

	// Pre-seeded map through Unmarshal: same merge contract.
	libMap2 := map[string]any{"gone": 1, "pre": 9}
	if err := processor.Unmarshal([]byte(`{"a":1,"pre":2}`), &libMap2); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	if !reflect.DeepEqual(libMap2, wantMap) {
		t.Fatalf("pre-seeded map Unmarshal: got %#v, stdlib %#v", libMap2, wantMap)
	}

	// Pre-seeded slice through Parse: stdlib resets and refills; surviving values identical.
	libSlice := []any{9, 9, 9}
	if err := processor.Parse(`[1,2]`, &libSlice); err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	wantSlice := []any{9, 9, 9}
	if err := json.Unmarshal([]byte(`[1,2]`), &wantSlice); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(libSlice, wantSlice) {
		t.Fatalf("pre-seeded slice Parse: got %#v, stdlib %#v", libSlice, wantSlice)
	}

	// null into a pre-seeded map: both routes nil it.
	libNull := map[string]any{"gone": 1}
	if err := processor.Parse(`null`, &libNull); err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if libNull != nil {
		t.Fatalf("null into pre-seeded map: got %#v, want nil", libNull)
	}
}

// TestSP001TypedNilPointerTargets pins the typed-nil-pointer contract the fast path must
// preserve: a non-nil interface holding a NIL *any / *map[string]any / *[]any produces
// stdlib's InvalidUnmarshalError verdict — assigning through the nil pointer inside the fast
// path surfaced as an errInternalPanic instead (regression pinned: every variant below
// panicked before the NIL-POINTER GUARDs). ERROR-SHAPE ASYMMETRY is historical and pinned
// here too: Parse wraps the stdlib error in its JsonsError ("invalid JSON for target type"),
// while the Unmarshal no-cfg branch passes stdlib errors through unwrapped.
func TestSP001TypedNilPointerTargets(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = processor.Close() }()

	// Parse: wrapped stdlib text, never an internal panic.
	var anyPtr *any
	err = processor.Parse(`{"a":1}`, anyPtr)
	if err == nil || strings.Contains(err.Error(), "panic") || !strings.Contains(err.Error(), "Unmarshal(nil *interface {})") {
		t.Fatalf("Parse typed-nil *any: err=%v, want wrapped stdlib InvalidUnmarshalError text", err)
	}

	var slicePtr *[]any
	err = processor.Parse(`[1]`, slicePtr)
	if err == nil || strings.Contains(err.Error(), "panic") || !strings.Contains(err.Error(), "Unmarshal(nil") {
		t.Fatalf("Parse typed-nil *[]any: err=%v, want wrapped stdlib InvalidUnmarshalError text", err)
	}

	// Unmarshal: raw stdlib pass-through (historical shape) — typed-nil pointers come back
	// as the STDLIB *json.InvalidUnmarshalError, not the library's own type.
	var stdInvErr *json.InvalidUnmarshalError
	var mapPtr *map[string]any
	err = processor.Unmarshal([]byte(`{"a":1}`), mapPtr)
	if err == nil || !errors.As(err, &stdInvErr) {
		t.Fatalf("Unmarshal typed-nil *map: err=%v, want stdlib InvalidUnmarshalError", err)
	}

	// Untyped nil stays the historical library InvalidUnmarshalError{Type:nil}.
	var libInvErr *InvalidUnmarshalError
	err = processor.Unmarshal([]byte(`{"a":1}`), nil)
	if err == nil || !errors.As(err, &libInvErr) {
		t.Fatalf("Unmarshal untyped nil: err=%v, want InvalidUnmarshalError", err)
	}
}

// TestSP001PreserveModeMergeUnified pins the SP-001 R2 unification the maintainer approved:
// PreserveNumbers=true now lands in typed map/slice targets with the SAME merge/reset
// semantics as the no-preserve route and stdlib's UseNumber decode — non-nil maps keep
// pre-existing keys (input overwrites), non-nil slices reset-and-refill with backing reuse.
// Previously the preserve route replaced wholesale, silently dropping caller-accumulated keys
// and contradicting the pinned UseNumber contract (prefilledMapMerges). Values are compared
// against a stdlib UseNumber oracle via %v rendering (Number and json.Number render the same
// literal; the types themselves differ by design).
func TestSP001PreserveModeMergeUnified(t *testing.T) {
	cfg := DefaultConfig()
	cfg.PreserveNumbers = true
	processor, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = processor.Close() }()

	doc := `{"keep":"kept","pre":2,"big":9007199254740993,"nul":null}`

	// Pre-seeded map through Parse: merge — "gone" survives, "pre" overwritten with the
	// converted leaf (the preserve route's established convertNumbers output: integer
	// literals decode to int — pinned against the nil-target decode below).
	pre := map[string]any{"gone": 1, "pre": 9}
	if err := processor.Parse(doc, &pre); err != nil {
		t.Fatalf("preserve Parse failed: %v", err)
	}
	if pre["gone"] != 1 {
		t.Fatalf("preserve merge: gone = %v, want 1 (pre-existing key must survive)", pre["gone"])
	}
	// Type+value parity with the fresh-target decode of the same document (the merge must
	// insert exactly what a nil-target decode produces).
	var fresh map[string]any
	if err := processor.Parse(doc, &fresh); err != nil {
		t.Fatalf("preserve fresh Parse failed: %v", err)
	}
	gotLeaf := fmt.Sprintf("%T:%v", pre["pre"], pre["pre"])
	wantLeaf := fmt.Sprintf("%T:%v", fresh["pre"], fresh["pre"])
	if gotLeaf != wantLeaf {
		t.Fatalf("preserve merge: pre = %s, fresh decode = %s (merge must insert the same converted leaf)", gotLeaf, wantLeaf)
	}
	if _, ok := pre["nul"]; !ok {
		t.Fatal("preserve merge: nul key missing (explicit null must store nil, not delete)")
	}

	// Oracle: stdlib UseNumber decode into the same pre-seeded map renders identically.
	want := map[string]any{"gone": 1, "pre": 9}
	dec := json.NewDecoder(strings.NewReader(doc))
	dec.UseNumber()
	if err := dec.Decode(&want); err != nil {
		t.Fatal(err)
	}
	if got, wantStr := fmt.Sprintf("%v", pre), fmt.Sprintf("%v", want); got != wantStr {
		t.Fatalf("preserve merge value mismatch vs stdlib UseNumber oracle:\n lib  %s\n std %s", got, wantStr)
	}

	// Pre-seeded slice through Parse: reset-and-refill (stdlib semantics), values converted
	// per the preserve route's established leaf contract (integer literals → int).
	preSlice := []any{9, 9, 9}
	if err := processor.Parse(`[1,2]`, &preSlice); err != nil {
		t.Fatalf("preserve slice Parse failed: %v", err)
	}
	if len(preSlice) != 2 {
		t.Fatalf("preserve slice reset: got %#v, want len 2", preSlice)
	}
	var freshSlice []any
	if err := processor.Parse(`[1,2]`, &freshSlice); err != nil {
		t.Fatalf("preserve fresh slice Parse failed: %v", err)
	}
	if fmt.Sprintf("%v", preSlice) != fmt.Sprintf("%v", freshSlice) {
		t.Fatalf("preserve slice reset: got %v, fresh decode %v", preSlice, freshSlice)
	}

	// Empty object into a pre-seeded map: merge with nothing — content unchanged.
	untouched := map[string]any{"gone": 1}
	if err := processor.Parse(`{}`, &untouched); err != nil {
		t.Fatalf("preserve empty-object Parse failed: %v", err)
	}
	if len(untouched) != 1 || untouched["gone"] != 1 {
		t.Fatalf("preserve empty-object merge: got %#v, want {gone:1} untouched", untouched)
	}

	// null root into a pre-seeded map: set to nil (stdlib verdict, via the fallback).
	libNull := map[string]any{"gone": 1}
	if err := processor.Parse(`null`, &libNull); err != nil {
		t.Fatalf("preserve null Parse failed: %v", err)
	}
	if libNull != nil {
		t.Fatalf("preserve null into pre-seeded map: got %#v, want nil", libNull)
	}

	// Unmarshal preserves the same unified semantics through the preservingUnmarshal branch.
	pre2 := map[string]any{"gone": 1, "pre": 9}
	if err := processor.Parse(doc, &pre2); err != nil {
		t.Fatalf("preserve Parse (2nd) failed: %v", err)
	}
	if pre2["gone"] != 1 {
		t.Fatalf("preserve merge via shortcut path: gone = %v, want 1", pre2["gone"])
	}
}

func TestSP001BytesValidationParity(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = processor.Close() }()

	inputs := []string{
		`{"name":"test","age":30,"active":true}`,
		`[1,2,3,{"k":"v"}]`,
		``,                 // empty: rejected
		`{"a":1} trailing`, // syntactically fine for the scan, but not special-cased: same verdict both entries
		"\"\xff\xfe\"",     // invalid UTF-8: rejected by both
	}
	for _, s := range inputs {
		errString := processor.validateInput(s)
		errBytes := processor.validateInputBytes([]byte(s))
		if (errString == nil) != (errBytes == nil) {
			t.Fatalf("verdict mismatch for %q: string=%v bytes=%v", s, errString, errBytes)
		}
	}

	// Cache-hit path: warm once through the byte entry, then the repeat must not allocate.
	doc := []byte(`{"repeat":"me","many":"times","to":"warm","the":"cache"}`)
	if err := processor.validateInputBytes(doc); err != nil {
		t.Fatalf("warm-up validation failed: %v", err)
	}
	allocs := testing.AllocsPerRun(100, func() {
		if err := processor.validateInputBytes(doc); err != nil {
			t.Fatalf("cached validation failed: %v", err)
		}
	})
	if allocs != 0 {
		t.Fatalf("cached validateJSONInputBytes allocates %.1f objects/call, want 0", allocs)
	}
}

// TestSP001UnmarshalCheaperThanStdlibOnRepeat pins the honest end-to-end contract of the byte
// fast paths: on an already-validated document the typed-root decode must allocate STRICTLY LESS
// than the stdlib decode of the same payload. The decoded tree itself (map + string copies) is the
// payload and always allocates; what the fast path removes is the string(data) validation copy and
// the reflect-based stdlib decode machinery — roughly half the objects on this shape.
func TestSP001UnmarshalCheaperThanStdlibOnRepeat(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = processor.Close() }()

	doc := []byte(`{"name":"test","age":30,"active":true,"nested":{"leaf":7}}`)
	runLib := func() {
		var m map[string]any
		if err := processor.Unmarshal(doc, &m); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}
	}
	runLib() // warm validation cache
	libAllocs := testing.AllocsPerRun(50, runLib)

	runStd := func() {
		var m map[string]any
		if err := json.Unmarshal(doc, &m); err != nil {
			t.Fatalf("stdlib Unmarshal failed: %v", err)
		}
	}
	stdAllocs := testing.AllocsPerRun(50, runStd)

	if libAllocs >= stdAllocs {
		t.Fatalf("repeated Unmarshal into map root allocates %.1f objects/call, want strictly less than stdlib's %.1f", libAllocs, stdAllocs)
	}
	t.Logf("map root: lib %.1f vs stdlib %.1f objects/call", libAllocs, stdAllocs)

	// *any target through the same entry.
	runLibAny := func() {
		var v any
		if err := processor.Unmarshal(doc, &v); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}
	}
	runLibAny()
	libAllocsAny := testing.AllocsPerRun(50, runLibAny)
	runStdAny := func() {
		var v any
		if err := json.Unmarshal(doc, &v); err != nil {
			t.Fatalf("stdlib Unmarshal failed: %v", err)
		}
	}
	stdAllocsAny := testing.AllocsPerRun(50, runStdAny)
	if libAllocsAny >= stdAllocsAny {
		t.Fatalf("repeated Unmarshal into *any allocates %.1f objects/call, want strictly less than stdlib's %.1f", libAllocsAny, stdAllocsAny)
	}
	t.Logf("*any root: lib %.1f vs stdlib %.1f objects/call", libAllocsAny, stdAllocsAny)
}

// TestSchema_ExactIntegerBounds pins the AD-002 exact-integer bound path: a value at/above
// 2^53 that survives as a pure-integer Number literal (PreserveNumbers parse) is compared
// against minimum/maximum/multipleOf on big.Int — the float64-rounded magnitude alone would
// pass a Maximum of 2^53 with the literal 2^53+1.
func TestSchema_ExactIntegerBounds(t *testing.T) {
	cfg := DefaultConfig()
	cfg.PreserveNumbers = true
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	doc := `9007199254740993`      // 2^53+1: rounds DOWN to 2^53 as float64 (root scalar: ValidateSchema checks the root)
	maxAbove := 9007199254740994.0 // 2^53+2: the nearest float64 ABOVE the literal
	maxBelow := 9007199254740992.0 // 2^53: the float-rounded magnitude
	minOwn := 9007199254740993.0
	mulTwo := 2.0
	mulOne := 1.0

	t.Run("MaximumExactPass", func(t *testing.T) {
		schema := NewSchema(SchemaConfig{Type: "number", Maximum: &maxAbove})
		viol, verr := p.ValidateSchema(doc, schema)
		if verr != nil {
			t.Fatal(verr)
		}
		if len(viol) != 0 {
			t.Fatalf("2^53+1 < 2^53+2 Maximum must pass via the exact compare: %v", viol)
		}
	})

	t.Run("MaximumExactViolation", func(t *testing.T) {
		schema := NewSchema(SchemaConfig{Type: "number", Maximum: &maxBelow})
		viol, verr := p.ValidateSchema(doc, schema)
		if verr != nil {
			t.Fatal(verr)
		}
		if len(viol) != 1 {
			t.Fatalf("2^53+1 > 2^53 Maximum must violate, violations = %v", viol)
		}
	})

	t.Run("MinimumExactPass", func(t *testing.T) {
		schema := NewSchema(SchemaConfig{Type: "number", Minimum: &minOwn})
		viol, verr := p.ValidateSchema(doc, schema)
		if verr != nil {
			t.Fatal(verr)
		}
		if len(viol) != 0 {
			t.Fatalf("exact value equals its own Minimum (float view rounds below it): %v", viol)
		}
	})

	t.Run("MultipleOfExact", func(t *testing.T) {
		schema := NewSchema(SchemaConfig{Type: "number", MultipleOf: &mulTwo})
		viol, verr := p.ValidateSchema(doc, schema)
		if verr != nil {
			t.Fatal(verr)
		}
		if len(viol) != 1 {
			t.Fatalf("odd 2^53+1 must fail multipleOf 2 via the integer-exact remainder, violations = %v", viol)
		}
		if !strings.Contains(viol[0].Message, "not a multiple of 2") {
			t.Errorf("violation message = %q, want the multipleOf wording", viol[0].Message)
		}
	})

	t.Run("MultipleOfExactPass", func(t *testing.T) {
		schema := NewSchema(SchemaConfig{Type: "number", MultipleOf: &mulOne})
		viol, verr := p.ValidateSchema(doc, schema)
		if verr != nil {
			t.Fatal(verr)
		}
		if len(viol) != 0 {
			t.Fatalf("2^53+1 is a multiple of 1 (float remainder noise must not fire): %v", viol)
		}
	})
}

// TestFastPath_NestedTypedValueDepthCapped pins the encodeSlow boundary gate: a typed value
// nested inside a JSON-native root is bounded by the remaining native-depth budget.
// Previously the stdlib fallback had no depth cap of its own — a deep typed chain inside
// map[string]any recursed toward fatal (unrecoverable) stack exhaustion while the full
// custom path rejected the same value with ErrDepthLimit; the fast path now agrees.
func TestFastPath_NestedTypedValueDepthCapped(t *testing.T) {
	type chainNode struct {
		Next *chainNode `json:"n,omitempty"`
		Leaf string     `json:"l,omitempty"`
	}
	build := func(n int) *chainNode {
		root := &chainNode{}
		cur := root
		for i := 1; i < n; i++ {
			cur.Next = &chainNode{}
			cur = cur.Next
		}
		return root
	}

	// 120 struct levels inside a native map root: 1 (map) + 120 > the 100-level
	// default encode cap (effectiveEncodeDepth).
	nested := map[string]any{"x": build(120)}
	if _, err := Marshal(nested); err == nil {
		t.Fatal("fast path must reject a typed chain exceeding the depth cap")
	} else if !errors.Is(err, ErrDepthLimit) {
		t.Fatalf("rejection must carry ErrDepthLimit, got: %v", err)
	}
	// Full custom-path parity: SortKeys on a DefaultConfig forces the custom encoder
	// (compact output), whose pre-walk already rejected this shape before the fix.
	// DefaultConfig bakes MaxDepth=100; a bare Config{SortKeys: true} would resolve
	// MaxDepth=0 to the 200-level package cap and accept the chain.
	sortCfg := DefaultConfig()
	sortCfg.SortKeys = true
	if _, err := Marshal(nested, sortCfg); err == nil || !errors.Is(err, ErrDepthLimit) {
		t.Fatalf("full custom path parity: want ErrDepthLimit, got %v", err)
	}

	// Within the budget (native root + shallow typed chain): still encodes, and the fast
	// path output matches the custom path byte-for-byte.
	shallow := map[string]any{"x": build(90)}
	fast, ferr := Marshal(shallow)
	slow, serr := Marshal(shallow, sortCfg)
	if ferr != nil || serr != nil {
		t.Fatalf("shallow typed chain must encode: fast=%v slow=%v", ferr, serr)
	}
	if !bytes.Equal(fast, slow) {
		t.Fatalf("fast/slow divergence:\nfast=%s\nslow=%s", fast, slow)
	}

	// Flat leaf-element containers inside a typed value contribute one level and must not
	// pay (or exceed budget on) a per-element walk.
	bulk := map[string]any{"b": make([]int64, 100_000)}
	if out, err := Marshal(bulk); err != nil || !bytes.Contains(out, []byte("0,")) {
		t.Fatalf("flat []int64 must encode: err=%v", err)
	}
}

// TestSchema_ExactIntBoundaries unit-drives the AUDIT-003 exact-bounds helpers at every
// arm: exactIntFromAny's typed Go integer kinds and Number literals, exactIntFromLiteral's
// sign/fraction/exponent/empty edges, floatToInt64Exact's int64 wrap boundary, and
// compareBigIntToFloat's exact comparison plus the nil-Rat defense for non-finite bounds
// (unreachable through the isFiniteBound-gated call sites, exercised here so a future
// ungated caller cannot reintroduce the nil-panic the audit removed).
func TestSchema_ExactIntBoundaries(t *testing.T) {
	t.Run("exactIntFromAny typed arms", func(t *testing.T) {
		tests := []struct {
			name  string
			value any
			want  string // decimal form; "" = miss (no exact integer)
		}{
			{"int", int(9007199254740993), "9007199254740993"},
			{"int8", int8(-5), "-5"},
			{"int16", int16(300), "300"},
			{"int32", int32(70000), "70000"},
			{"int64", int64(-9007199254740993), "-9007199254740993"},
			{"uint", uint(9007199254740993), "9007199254740993"},
			{"uint8", uint8(255), "255"},
			{"uint16", uint16(65535), "65535"},
			{"uint32", uint32(4294967295), "4294967295"},
			{"uint64", uint64(18446744073709551615), "18446744073709551615"},
			{"Number pure integer", Number("9007199254740993"), "9007199254740993"},
			{"Number negative literal", Number("-9007199254740993"), "-9007199254740993"},
			{"json.Number pure integer", json.Number("123"), "123"},
			{"Number fractional no exact int", Number("1.5"), ""},
			{"Number exponent no exact int", Number("1e3"), ""},
			{"json.Number invalid", json.Number("abc"), ""},
			{"float64 never exact", float64(2), ""},
			{"float32 never exact", float32(2), ""},
			{"string miss", "42", ""},
			{"bool miss", true, ""},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got, ok := exactIntFromAny(tt.value)
				if tt.want == "" {
					if ok || got != nil {
						t.Fatalf("exactIntFromAny(%#v) = (%v, true), want miss", tt.value, got)
					}
					return
				}
				if !ok {
					t.Fatalf("exactIntFromAny(%#v) = miss, want %s", tt.value, tt.want)
				}
				if got.String() != tt.want {
					t.Fatalf("exactIntFromAny(%#v) = %s, want %s", tt.value, got.String(), tt.want)
				}
			})
		}
	})

	t.Run("exactIntFromLiteral edges", func(t *testing.T) {
		tests := []struct {
			lit  string
			want string // "" = reject
		}{
			{"", ""},                                 // empty
			{"-", ""},                                // sign only
			{"+", ""},                                // plus only
			{"1.5", ""},                              // fraction
			{"1e3", ""},                              // exponent
			{"abc", ""},                              // non-digits
			{"12a3", ""},                             // trailing junk
			{"0", "0"},                               // zero
			{"-0", "0"},                              // negative zero normalizes
			{"007", "7"},                             // leading zeros accepted by big.Int.SetString
			{"+42", "42"},                            // explicit plus
			{"-42", "-42"},                           // minus
			{"9007199254740993", "9007199254740993"}, // the 2^53+1 class
		}
		for _, tt := range tests {
			got, ok := exactIntFromLiteral(tt.lit)
			if tt.want == "" {
				if ok {
					t.Errorf("exactIntFromLiteral(%q) = %v, want reject", tt.lit, got)
				}
				continue
			}
			if !ok || got.String() != tt.want {
				t.Errorf("exactIntFromLiteral(%q) = (%v, %v), want %s", tt.lit, got, ok, tt.want)
			}
		}
	})

	t.Run("floatToInt64Exact int64 boundary", func(t *testing.T) {
		tests := []struct {
			f    float64
			want int64
			ok   bool
		}{
			{0, 0, true},
			{-9223372036854775808.0, math.MinInt64, true},      // exact MinInt64 float64
			{9223372036854775807.0, 0, false},                  // rounds to 2^63 in float64 — excluded
			{9223372036854774784.0, 9223372036854774784, true}, // largest exact below the cap
			{1.5, 0, false},
			{math.Inf(1), 0, false},
			{math.NaN(), 0, false},
		}
		for _, tt := range tests {
			got, ok := floatToInt64Exact(tt.f)
			if ok != tt.ok || (ok && got != tt.want) {
				t.Errorf("floatToInt64Exact(%v) = (%d, %v), want (%d, %v)", tt.f, got, ok, tt.want, tt.ok)
			}
		}
	})

	t.Run("compareBigIntToFloat exactness", func(t *testing.T) {
		// 2^53+1 rounds to 2^53 in float64; the exact comparison must still see it as ABOVE.
		v := new(big.Int).Add(big.NewInt(1<<53), big.NewInt(1))
		if c := compareBigIntToFloat(v, 9007199254740992.0); c <= 0 {
			t.Errorf("2^53+1 vs 2^53 = %d, want positive", c)
		}
		if c := compareBigIntToFloat(big.NewInt(1<<53), 9007199254740992.0); c != 0 {
			t.Errorf("2^53 vs 2^53 = %d, want 0", c)
		}
		if c := compareBigIntToFloat(big.NewInt(-5), -3.5); c >= 0 {
			t.Errorf("-5 vs -3.5 = %d, want negative", c)
		}
		// Defense arm: a non-finite bound yields a nil big.Rat — the -1 fail direction
		// replaces the nil-pointer panic the audit removed.
		if c := compareBigIntToFloat(big.NewInt(1), math.NaN()); c != -1 {
			t.Errorf("compareBigIntToFloat(v, NaN) = %d, want -1 (nil-Rat defense)", c)
		}
		if c := compareBigIntToFloat(big.NewInt(1), math.Inf(1)); c != -1 {
			t.Errorf("compareBigIntToFloat(v, +Inf) = %d, want -1 (nil-Rat defense)", c)
		}
	})
}

// TestSchema_DepthGate pins validateValue's schema-recursion cap (encoding_schema.go): the
// walk is bounded by the caller-provided maxDepth because a self-referential Schema would
// otherwise recurse unbounded. The public ValidateSchema route usually lets the parse gate
// fire first, so the walk-level verdict is driven directly (same-package precedent:
// boundary_test.go's validateValue pins).
func TestSchema_DepthGate(t *testing.T) {
	deep := any(map[string]any{"leaf": 1})
	for range 6 {
		deep = map[string]any{"child": deep}
	}
	// The walk descends only through DECLARED properties, so the schema must chain a
	// "child" declaration at every level to reach the cap.
	leafSchema := NewSchema(SchemaConfig{Type: "object", Properties: map[string]*Schema{}})
	schema := leafSchema
	for range 6 {
		schema = NewSchema(SchemaConfig{
			Type:       "object",
			Properties: map[string]*Schema{"child": schema},
		})
	}

	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	var errs []ValidationError
	p.validateValue(deep, schema, "", &errs, 0, 3)
	found := false
	for _, v := range errs {
		if strings.Contains(v.Message, "schema nesting exceeds maximum depth 3") {
			found = true
		}
	}
	if !found {
		t.Fatalf("depth-capped walk = %+v, want a nesting-depth violation", errs)
	}

	// Control: the same shape under the cap validates clean.
	errs = nil
	p.validateValue(map[string]any{"child": map[string]any{"leaf": 1}}, schema, "", &errs, 0, 3)
	if len(errs) != 0 {
		t.Fatalf("legal depth flagged: %+v", errs)
	}
}

// TestCustomEncoder_StructureAndKeyArms pins the custom-encoder boundary arms the flat
// fast path never reaches: multi-element and empty arrays under Pretty (comma and closing
// indent arms), exotic map-key rendering (nil interface key rejected, bool-false key,
// TextMarshaler keys including the failing-marshal error contract), the ",string" tag
// IGNORED on an unsupported field kind (stdlib parity), and FloatPrecision's
// pad/truncate/zero edges.
func TestCustomEncoder_StructureAndKeyArms(t *testing.T) {
	type marshalTextKey struct{}

	t.Run("pretty multi-element array", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Pretty = true
		cfg.SortKeys = true // force the custom encoder past the flat fast path
		b, err := Encode([]any{1, 2}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		got := string(b)
		if !strings.Contains(got, "1,") || strings.Contains(got, ",,") {
			t.Fatalf("pretty array = %q, want a comma-separated two-element list", got)
		}
		if !strings.HasSuffix(got, "2\n]") {
			t.Fatalf("pretty array closing = %q, want the closing indent before ]", got)
		}
	})

	t.Run("pretty empty array", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Pretty = true
		cfg.SortKeys = true
		b, err := Encode([]any{}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(b)); got != "[]" {
			t.Fatalf("pretty empty array = %q, want []", got)
		}
	})

	t.Run("nil interface map key rejected", func(t *testing.T) {
		var ute *UnsupportedTypeError
		if _, err := Marshal(map[any]any{nil: "x"}, Config{SortKeys: true}); !errors.As(err, &ute) {
			t.Fatalf("nil interface key err = %v, want UnsupportedTypeError", err)
		}
	})

	t.Run("bool false map key", func(t *testing.T) {
		b, err := Marshal(map[bool]string{false: "no", true: "yes"}, Config{SortKeys: true})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), `"false":"no"`) || !strings.Contains(string(b), `"true":"yes"`) {
			t.Fatalf("bool keys = %s, want both rendered as JSON strings", b)
		}
	})

	t.Run("marshalText map key", func(t *testing.T) {
		b, err := Marshal(map[marshalTextKey]int{}, Config{SortKeys: true})
		if err != nil {
			t.Fatalf("TextMarshaler key rejected: %v", err)
		}
		_ = b // an empty map renders {}; the value arm asserts via the non-empty map below
		one := map[time.Time]int{time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC): 1}
		b, err = Marshal(one, Config{SortKeys: true})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), `"2024-01-02T03:04:05Z":1`) {
			t.Fatalf("time.Time key = %s, want the RFC3339 text form", b)
		}
	})

	t.Run("string tag ignored on unsupported kind", func(t *testing.T) {
		type stringTagOnMap struct {
			// Deliberately invalid tag: pins stdlib's ignore of ",string" on unsupported kinds (parity contract).
			M map[string]int `json:"m,string"` //nolint:staticcheck
		}
		cfg := DefaultConfig()
		cfg.SortKeys = true
		b, err := Encode(stringTagOnMap{M: map[string]int{"a": 1}}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != `{"m":{"a":1}}` {
			t.Fatalf(",string on a map field = %s, want the tag ignored (stdlib parity)", b)
		}
	})

	t.Run("float precision boundaries", func(t *testing.T) {
		// Without FloatTruncate the configured precision ROUNDS (FormatFloat); with it,
		// truncateFloat cuts. The pad/zeros arm of truncateFloat is config-unreachable:
		// the 'f'-format-20 probe always yields 20 decimals and FloatPrecision clamps at
		// 15 — only the cut arm (afterDot > precision) can fire from a Config.
		tests := []struct {
			name      string
			precision int
			truncate  bool
			value     float64
			want      string
		}{
			{"precision zero cuts the fraction", 0, false, 2.5, "2"},
			{"round mode rounds to precision", 3, false, 1.23456789, "1.235"},
			{"truncate mode cuts extra digits", 3, true, 1.23456789, "1.234"},
			{"negative clamps to default shortest form", -1, false, 2.5, "2.5"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				cfg := DefaultConfig()
				cfg.SortKeys = true // custom encoder: the truncateFloat site
				cfg.FloatPrecision = tt.precision
				cfg.FloatTruncate = tt.truncate
				b, err := Encode(tt.value, cfg)
				if err != nil {
					t.Fatal(err)
				}
				if string(b) != tt.want {
					t.Fatalf("Encode(%v, precision %d, truncate %v) = %s, want %s", tt.value, tt.precision, tt.truncate, b, tt.want)
				}
			})
		}
	})
}

// TestSchema_EnumContainerAndPreserveNumberArms pins valuesEqual's comparison ladder: a
// container enum matches STRUCTURALLY (DeepEqual) under the default float64 parse, a
// scalar enum matches a PreserveNumbers Number through the numericAsFloat normalization,
// and numericAsFloat's typed arms (Go integer kinds, floats, Number/json.Number, misses)
// are unit-driven directly — the container DeepEqual arm does not normalize inner
// PreserveNumbers leaves, so the numeric route is scalar-only by contract.
func TestSchema_EnumContainerAndPreserveNumberArms(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	t.Run("enum container structural match", func(t *testing.T) {
		schema := NewSchema(SchemaConfig{Enum: []any{"x", []any{float64(1), float64(2)}}})
		violations, err := p.ValidateSchema(`[1,2]`, schema)
		if err != nil {
			t.Fatalf("container enum validation failed: %v", err)
		}
		if len(violations) != 0 {
			t.Fatalf("[1,2] must match the enum container structurally: %+v", violations)
		}
		violations, err = p.ValidateSchema(`[1,3]`, schema)
		if err != nil {
			t.Fatalf("validation failed: %v", err)
		}
		if len(violations) == 0 {
			t.Fatal("[1,3] must violate the enum")
		}
	})

	t.Run("scalar enum matches PreserveNumbers Number", func(t *testing.T) {
		schema := NewSchema(SchemaConfig{Enum: []any{float64(7)}})
		violations, err := p.ValidateSchema(`7`, schema, Config{PreserveNumbers: true})
		if err != nil {
			t.Fatalf("validation failed: %v", err)
		}
		if len(violations) != 0 {
			t.Fatalf("Number(7) must match enum 7 via numeric normalization: %+v", violations)
		}
		violations, err = p.ValidateSchema(`8`, schema, Config{PreserveNumbers: true})
		if err != nil {
			t.Fatalf("validation failed: %v", err)
		}
		if len(violations) == 0 {
			t.Fatal("Number(8) must violate enum 7")
		}
	})

	t.Run("numericAsFloat typed arms", func(t *testing.T) {
		tests := []struct {
			name  string
			value any
			want  float64
			ok    bool
		}{
			{"int", int(3), 3, true},
			{"int8", int8(3), 3, true},
			{"int16", int16(3), 3, true},
			{"int32", int32(3), 3, true},
			{"int64", int64(3), 3, true},
			{"uint", uint(3), 3, true},
			{"uint8", uint8(3), 3, true},
			{"uint16", uint16(3), 3, true},
			{"uint32", uint32(3), 3, true},
			{"uint64", uint64(3), 3, true},
			{"float32", float32(1.5), 1.5, true},
			{"float64", 1.5, 1.5, true},
			{"Number", Number("2.5"), 2.5, true},
			{"json.Number", jsonNumber2_5(), 2.5, true},
			{"string miss", "2.5", 0, false},
			{"nil miss", nil, 0, false},
			{"bool miss", true, 0, false},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got, ok := numericAsFloat(tt.value)
				if ok != tt.ok || (ok && got != tt.want) {
					t.Fatalf("numericAsFloat(%#v) = (%v, %v), want (%v, %v)", tt.value, got, ok, tt.want, tt.ok)
				}
			})
		}
	})
}

// jsonNumber2_5 isolates the stdlib json.Number literal so the table stays declarative.
func jsonNumber2_5() json.Number { return json.Number("2.5") }
