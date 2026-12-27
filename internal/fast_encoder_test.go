package internal

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ============================================================================
// ENCODER POOL TESTS
// ============================================================================

func TestGetEncoder(t *testing.T) {
	e := GetEncoder()
	if e == nil {
		t.Fatal("GetEncoder returned nil")
	}
	if e.buf == nil {
		t.Fatal("encoder buffer is nil")
	}
	if len(e.buf) != 0 {
		t.Errorf("expected empty buffer, got length %d", len(e.buf))
	}
	PutEncoder(e)
}

func TestGetEncoderWithSize(t *testing.T) {
	tests := []struct {
		name        string
		hint        int
		expectSmall bool
	}{
		{"small hint", 100, true},
		{"small hint boundary", 1024, true},
		{"medium hint", 2000, false},
		{"medium hint boundary", 4096, false},
		{"large hint", 10000, false},
		{"large hint boundary", 65536, false},
		{"very large hint", 100000, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := getEncoderWithSize(tt.hint)
			if e == nil {
				t.Fatal("GetEncoderWithSize returned nil")
			}
			if len(e.buf) != 0 {
				t.Errorf("expected empty buffer, got length %d", len(e.buf))
			}
			PutEncoder(e)
		})
	}
}

func TestPutEncoder(t *testing.T) {
	// Test with nil encoder (should not panic)
	PutEncoder(nil)

	// Test with small buffer
	e := GetEncoder()
	e.buf = append(e.buf, "test"...)
	PutEncoder(e)

	// Test with medium buffer
	e2 := GetEncoder()
	e2.buf = make([]byte, 0, 2048)
	e2.buf = append(e2.buf, make([]byte, 1500)...)
	PutEncoder(e2)

	// Test with large buffer
	e3 := GetEncoder()
	e3.buf = make([]byte, 0, 8192)
	e3.buf = append(e3.buf, make([]byte, 7000)...)
	PutEncoder(e3)

	// Test with very large buffer (should be discarded)
	e4 := GetEncoder()
	e4.buf = make([]byte, 0, 100000)
	e4.buf = append(e4.buf, make([]byte, 80000)...)
	PutEncoder(e4)
}

// ============================================================================
// ENCODER BASIC METHODS TESTS
// ============================================================================

func TestFastEncoder_Bytes(t *testing.T) {
	e := GetEncoder()
	defer PutEncoder(e)

	e.buf = append(e.buf, "hello world"...)
	bytes := e.Bytes()
	if string(bytes) != "hello world" {
		t.Errorf("expected 'hello world', got %s", string(bytes))
	}
}

func TestFastEncoder_Reset(t *testing.T) {
	e := GetEncoder()
	defer PutEncoder(e)

	e.buf = append(e.buf, []byte("test data")...)
	e.Reset()

	if len(e.buf) != 0 {
		t.Errorf("expected empty buffer after reset, got length %d", len(e.buf))
	}
}

// ============================================================================
// EncodeValue TESTS
// ============================================================================

func TestFastEncoder_EncodeValue_String(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"empty string", "", `""`},
		{"simple string", "hello", `"hello"`},
		{"string with space", "hello world", `"hello world"`},
		{"string with special chars", "hello\"world", `"hello\"world"`},
		{"unicode string", "hello 世界", `"hello 世界"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := GetEncoder()
			defer PutEncoder(e)

			err := e.EncodeValue(tt.input)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if string(e.buf) != tt.expected {
				t.Errorf("expected %s, got %s", tt.expected, string(e.buf))
			}
		})
	}
}

func TestFastEncoder_EncodeValue_Integers(t *testing.T) {
	tests := []struct {
		name     string
		input    any
		expected string
	}{
		{"int", int(42), "42"},
		{"int8", int8(127), "127"},
		{"int16", int16(1000), "1000"},
		{"int32", int32(100000), "100000"},
		{"int64", int64(1234567890), "1234567890"},
		{"uint", uint(42), "42"},
		{"uint8", uint8(255), "255"},
		{"uint16", uint16(1000), "1000"},
		{"uint32", uint32(100000), "100000"},
		{"uint64", uint64(1234567890), "1234567890"},
		{"negative int", int(-42), "-42"},
		{"zero", int(0), "0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := GetEncoder()
			defer PutEncoder(e)

			err := e.EncodeValue(tt.input)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if string(e.buf) != tt.expected {
				t.Errorf("expected %s, got %s", tt.expected, string(e.buf))
			}
		})
	}
}

func TestFastEncoder_EncodeValue_Floats(t *testing.T) {
	tests := []struct {
		name     string
		input    any
		expected string
	}{
		{"float32", float32(3.14), "3.14"},
		{"float64", float64(3.14159), "3.14159"},
		{"zero float", float64(0), "0"},
		{"negative float", float64(-3.14), "-3.14"},
		{"integer float", float64(42.0), "42"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := GetEncoder()
			defer PutEncoder(e)

			err := e.EncodeValue(tt.input)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if string(e.buf) != tt.expected {
				t.Errorf("expected %s, got %s", tt.expected, string(e.buf))
			}
		})
	}
}

func TestFastEncoder_EncodeValue_Bool(t *testing.T) {
	e := GetEncoder()
	defer PutEncoder(e)

	err := e.EncodeValue(true)
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if string(e.buf) != "true" {
		t.Errorf("expected 'true', got %s", string(e.buf))
	}

	e.Reset()
	err = e.EncodeValue(false)
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if string(e.buf) != "false" {
		t.Errorf("expected 'false', got %s", string(e.buf))
	}
}

func TestFastEncoder_EncodeValue_JsonTypes(t *testing.T) {
	t.Run("json.Number", func(t *testing.T) {
		e := GetEncoder()
		defer PutEncoder(e)

		err := e.EncodeValue(json.Number("123.45"))
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		if string(e.buf) != "123.45" {
			t.Errorf("expected '123.45', got %s", string(e.buf))
		}
	})

	t.Run("json.RawMessage", func(t *testing.T) {
		e := GetEncoder()
		defer PutEncoder(e)

		raw := json.RawMessage(`{"key":"value"}`)
		err := e.EncodeValue(raw)
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
		if string(e.buf) != `{"key":"value"}` {
			t.Errorf("expected '{\"key\":\"value\"}', got %s", string(e.buf))
		}
	})
}

func TestFastEncoder_EncodeValue_ComplexType(t *testing.T) {
	// Test fallback to stdlib for complex types
	type Person struct {
		Name string `json:"name"`
		Age  int    `json:"age"`
	}

	e := GetEncoder()
	defer PutEncoder(e)

	p := Person{Name: "Alice", Age: 30}
	err := e.EncodeValue(p)
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}

	// Verify it's valid JSON
	var result Person
	err = json.Unmarshal(e.buf, &result)
	if err != nil {
		t.Errorf("failed to unmarshal: %v", err)
	}
	if result.Name != "Alice" || result.Age != 30 {
		t.Errorf("unexpected result: %+v", result)
	}
}

// ============================================================================
// EncodeString TESTS
// ============================================================================

func TestFastEncoder_EncodeString(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"empty", "", `""`},
		{"simple", "hello", `"hello"`},
		{"with quote", `hello"world`, `"hello\"world"`},
		{"with backslash", `hello\world`, `"hello\\world"`},
		{"with newline", "hello\nworld", `"hello\nworld"`},
		{"with tab", "hello\tworld", `"hello\tworld"`},
		{"with carriage return", "hello\rworld", `"hello\rworld"`},
		{"with backspace", "hello\bworld", `"hello\bworld"`},
		{"with form feed", "hello\fworld", `"hello\fworld"`},
		{"with control char", "hello\x01world", `"hello\u0001world"`},
		{"unicode", "hello 世界", `"hello 世界"`},
		{"long string without escape", "abcdefghijklmnopqrstuvwxyz", `"abcdefghijklmnopqrstuvwxyz"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := GetEncoder()
			defer PutEncoder(e)

			e.EncodeString(tt.input)
			result := string(e.buf)

			// Verify it's valid JSON by unmarshaling
			var unmarshaled string
			err := json.Unmarshal([]byte(result), &unmarshaled)
			if err != nil {
				t.Errorf("invalid JSON: %s, error: %v", result, err)
			}
			if unmarshaled != tt.input {
				t.Errorf("expected %q after roundtrip, got %q", tt.input, unmarshaled)
			}
		})
	}
}

// TestFastEncoder_EncodeString_LineSeparatorsAndBadUTF8 pins the two
// escapeString arms the round-trip table above cannot express: invalid UTF-8
// bytes become literal \ufffd escapes (round-trip is intentionally lossy),
// and U+2028/U+2029 are unconditionally escaped for JS-embedded safety
// ).
func TestFastEncoder_EncodeString_LineSeparatorsAndBadUTF8(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"invalid utf8 byte", "bad\xffbyte", "bad\\ufffdbyte"},
		{"invalid utf8 after safe prefix", "abc\xfe", "abc\\ufffd"},
		{"U+2028 line separator", "a b", "a\\u2028b"},
		{"U+2029 paragraph separator", "a b", "a\\u2029b"},
		{"U+2028 alongside safe text", "x y z", "x\\u2028y\\u2029z"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := GetEncoder()
			defer PutEncoder(e)

			e.EncodeString(tt.input)
			// e.buf carries the surrounding quotes of the JSON string literal.
			want := "\"" + tt.expected + "\""
			if got := string(e.buf); got != want {
				t.Errorf("EncodeString(%q) = %q, want %q", tt.input, got, want)
			}
		})
	}
}

// TestNeedsEscape was deleted together with the dead needsEscape production function
// in the cleanup (zero non-test callers; isSafeString is the live
// combined escape+UTF-8 check).

// testRawNumber is a test stand-in for the root package's Number (internal cannot import it):
// a string-kind literal holder registered via RegisterRawNumberType.
type testRawNumber string

// TestFastEncoder_RegisterRawNumberType pins the raw-literal registration contract: valid
// literals emit verbatim (unquoted), invalid literals fail with Number.MarshalJSON's exact error
// text, and a non-string-kind (or nil) registration is ignored — the type degrades
// to the encodeSlow fallback and the extractor must never run.
func TestFastEncoder_RegisterRawNumberType(t *testing.T) {
	RegisterRawNumberType(reflect.TypeFor[testRawNumber](), func(v any) string {
		return string(v.(testRawNumber))
	})

	// Valid literals: verbatim, unquoted, inside containers and at root.
	e := GetEncoder()
	if err := e.EncodeValue(map[string]any{"a": testRawNumber("1e3"), "b": testRawNumber("-0.5")}); err != nil {
		t.Fatalf("EncodeValue: %v", err)
	}
	if got := string(e.buf); got != `{"a":1e3,"b":-0.5}` {
		t.Errorf("valid literals = %s, want {\"a\":1e3,\"b\":-0.5}", got)
	}
	PutEncoder(e)

	// Invalid literal: Number.MarshalJSON's exact error text.
	e2 := GetEncoder()
	err := e2.EncodeValue([]any{testRawNumber("1_0")})
	PutEncoder(e2)
	if err == nil {
		t.Fatal("invalid literal: expected error")
	}
	if want := `json: invalid number literal "1_0"`; err.Error() != want {
		t.Errorf("invalid literal error = %q, want %q", err.Error(), want)
	}

	// Non-string-kind registration is ignored: the extractor must never run
	// (a panicking extractor converts a bug into a test failure).
	type notAString struct{}
	RegisterRawNumberType(reflect.TypeOf(notAString{}), func(v any) string {
		panic("raw path must not run for non-string-kind registrations")
	})
	RegisterRawNumberType(nil, func(v any) string { panic("nil type must be ignored") })

	e3 := GetEncoder()
	if err := e3.EncodeValue(notAString{}); err != nil {
		t.Fatalf("ignored registration fallback: %v", err)
	}
	if got := string(e3.buf); got != "{}" {
		t.Errorf("ignored registration encodeSlow output = %s, want {}", got)
	}
	PutEncoder(e3)
}

// TestFastEncoder_FusedHTMLEscapeParity pins the fused HTML-escape contract:
// EncodeString under SetHTMLEscape(true) must be byte-identical to the raw
// encode followed by the NeedsHTMLEscapeBytes/HTMLEscapeBytes post-pass it
// replaces. Covers plain, HTML-carrying, quote/backslash,
// control-char, U+2028/29, invalid-UTF-8, and mixed shapes, plus the pool
// contract (checkout-side resetState clears the flag).
func TestFastEncoder_FusedHTMLEscapeParity(t *testing.T) {
	inputs := []string{
		"",
		"plain ascii text",
		"<b>bold</b>",
		"a & b > c < d",
		`quote " and backslash \ here`,
		"control \x00\x1f mixed",
		"ab",
		"ab",
		"tab\tnew\nline",
		"bad\xffutf8",
		"<tag> & \x01 �",
		"overflow &amp; entity text with a longer body to exercise the batch path",
	}

	for _, in := range inputs {
		// Fused: single pass, HTML escape on.
		e := GetEncoder()
		e.SetHTMLEscape(true)
		e.EncodeString(in)
		fused := string(e.buf)
		PutEncoder(e)

		// Reference: raw encode + the post-pass the callers used to run.
		e2 := GetEncoder()
		e2.EncodeString(in)
		raw := append([]byte(nil), e2.buf...)
		PutEncoder(e2)
		var want []byte
		if NeedsHTMLEscapeBytes(raw) {
			var buf bytes.Buffer
			HTMLEscapeBytesTo(&buf, raw)
			want = buf.Bytes()
		} else {
			want = raw
		}

		if fused != string(want) {
			t.Errorf("fused EncodeString(%q) = %q, want post-pass parity %q", in, fused, want)
		}
	}

	// Pool contract: checkout-side reset must clear the fused flag.
	e := GetEncoder()
	e.SetHTMLEscape(true)
	PutEncoder(e)
	e2 := GetEncoder()
	if e2.htmlEscape {
		t.Error("htmlEscape flag leaked across PutEncoder/GetEncoder")
	}
	e2.EncodeString("<raw>")
	if got := string(e2.buf); got != `"<raw>"` {
		t.Errorf("default (flag off) = %q, want raw < preserved", got)
	}
	PutEncoder(e2)
}

// TestFastEncoder_HTMLFixupNeeded pins the RawMessage fixup flag: a session
// that appends a json.RawMessage carrying raw HTML bytes must report
// HTMLFixupNeeded so the caller can run the whole-output post-pass; clean
// sessions must not.
func TestFastEncoder_HTMLFixupNeeded(t *testing.T) {
	e := GetEncoder()
	e.SetHTMLEscape(true)
	if e.HTMLFixupNeeded() {
		t.Fatal("clean session must not need fixup")
	}
	if err := e.EncodeValue(map[string]any{"k": json.RawMessage(`{"x":"<b>"}`)}); err != nil {
		t.Fatalf("EncodeValue: %v", err)
	}
	if !e.HTMLFixupNeeded() {
		t.Error("RawMessage with raw < must set the fixup flag")
	}
	PutEncoder(e)

	e2 := GetEncoder()
	e2.SetHTMLEscape(true)
	if err := e2.EncodeValue(map[string]any{"k": json.RawMessage(`{"x":"safe"}`)}); err != nil {
		t.Fatalf("EncodeValue: %v", err)
	}
	if e2.HTMLFixupNeeded() {
		t.Error("clean RawMessage must not set the fixup flag")
	}
	PutEncoder(e2)
}

// ============================================================================
// EncodeInt TESTS
// ============================================================================

func TestFastEncoder_EncodeInt(t *testing.T) {
	tests := []struct {
		name     string
		input    int64
		expected string
	}{
		// Small positive integers (0-99)
		{"zero", 0, "0"},
		{"one", 1, "1"},
		{"nine", 9, "9"},
		{"ten", 10, "10"},
		{"ninety nine", 99, "99"},

		// Medium positive integers (100-999)
		{"one hundred", 100, "100"},
		{"five hundred", 500, "500"},
		{"nine ninety nine", 999, "999"},

		// Large positive integers (1000-9999)
		{"one thousand", 1000, "1000"},
		{"five thousand", 5000, "5000"},
		{"nine thousand nine ninety nine", 9999, "9999"},

		// Very large positive integers (use strconv)
		{"ten thousand", 10000, "10000"},
		{"million", 1000000, "1000000"},
		{"max int64", int64(1<<63 - 1), strconv.FormatInt(1<<63-1, 10)},

		// Small negative integers (-1 to -99)
		{"negative one", -1, "-1"},
		{"negative nine", -9, "-9"},
		{"negative ten", -10, "-10"},
		{"negative ninety nine", -99, "-99"},

		// Medium negative integers (-100 to -999)
		{"negative one hundred", -100, "-100"},
		{"negative five hundred", -500, "-500"},
		{"negative nine ninety nine", -999, "-999"},

		// Large negative integers (use strconv)
		{"negative ten thousand", -10000, "-10000"},
		{"negative million", -1000000, "-1000000"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := GetEncoder()
			defer PutEncoder(e)

			e.EncodeInt(tt.input)
			if string(e.buf) != tt.expected {
				t.Errorf("expected %s, got %s", tt.expected, string(e.buf))
			}
		})
	}
}

// ============================================================================
// EncodeUint TESTS
// ============================================================================

func TestFastEncoder_EncodeUint(t *testing.T) {
	tests := []struct {
		name     string
		input    uint64
		expected string
	}{
		// Small integers (0-99)
		{"zero", 0, "0"},
		{"one", 1, "1"},
		{"ninety nine", 99, "99"},

		// Medium integers (100-999)
		{"one hundred", 100, "100"},
		{"nine ninety nine", 999, "999"},

		// Large integers (1000-9999)
		{"one thousand", 1000, "1000"},
		{"nine thousand nine ninety nine", 9999, "9999"},

		// Very large integers (use strconv)
		{"ten thousand", 10000, "10000"},
		{"million", 1000000, "1000000"},
		{"max uint64", uint64(1<<64 - 1), strconv.FormatUint(1<<64-1, 10)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := GetEncoder()
			defer PutEncoder(e)

			e.EncodeUint(tt.input)
			if string(e.buf) != tt.expected {
				t.Errorf("expected %s, got %s", tt.expected, string(e.buf))
			}
		})
	}
}

// ============================================================================
// EncodeFloat TESTS
// ============================================================================

func TestFastEncoder_EncodeFloat(t *testing.T) {
	tests := []struct {
		name      string
		input     float64
		bits      int
		expected  string
		checkOnly bool // if true, only verify roundtrip, not exact string
	}{
		// Zero
		{"zero", 0, 64, "0", false},

		// Common cached values
		{"one", 1.0, 64, "1", false},
		{"two", 2.0, 64, "2", false},
		{"ten", 10.0, 64, "10", false},
		{"point five", 0.5, 64, "0.5", false},
		{"point one", 0.1, 64, "0.1", false},

		// Negative cached values
		{"negative one", -1.0, 64, "-1", false},
		{"negative two", -2.0, 64, "-2", false},
		{"negative point five", -0.5, 64, "-0.5", false},

		// Integer-like floats (0-100)
		{"forty two", 42.0, 64, "42", false},

		// Non-cached floats
		{"pi", 3.14159, 64, "3.14159", false},
		{"e", 2.71828, 64, "2.71828", false},

		// Float32 (roundtrip check only due to precision differences)
		{"float32 pi", float64(float32(3.14)), 32, "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := GetEncoder()
			defer PutEncoder(e)

			if err := e.EncodeFloat(tt.input, tt.bits); err != nil {
				t.Fatalf("EncodeFloat(%v) errored: %v", tt.input, err)
			}

			// For regular floats, just verify it's a valid number representation
			result := string(e.buf)
			parsed, err := strconv.ParseFloat(result, 64)
			if err != nil {
				t.Errorf("failed to parse result %q: %v", result, err)
			}
			// For checkOnly cases (like float32), just verify the parsing worked
			// For others, verify exact roundtrip
			if !tt.checkOnly {
				if parsed != tt.input {
					t.Errorf("roundtrip failed: expected %v, got %v", tt.input, parsed)
				}
			} else {
				// For float32 cases, allow small precision difference
				diff := math.Abs(parsed - tt.input)
				if diff > 1e-6 {
					t.Errorf("roundtrip failed with too much difference: expected %v, got %v (diff: %v)", tt.input, parsed, diff)
				}
			}
		})
	}
}

// TestCommonFloatsTableIntegrity pins every commonFloats entry to its exact IEEE 754 roundtrip:
// the table previously shipped hand-written 2.x/3.x blocks whose keys were built with a wrong
// exponent, silently encoding 2.2 as 2.4 on the default encode path. The table is now
// generated from commonFloatValues via AppendJSONFloat; this test keeps any regression
// to hand-written keys impossible to miss, including against stdlib.
func TestCommonFloatsTableIntegrity(t *testing.T) {
	if len(commonFloats) != len(commonFloatValues) {
		t.Fatalf("commonFloats has %d entries, commonFloatValues lists %d", len(commonFloats), len(commonFloatValues))
	}
	for bits, encoded := range commonFloats {
		f := math.Float64frombits(bits)
		want := string(AppendJSONFloat(nil, f, 64))
		if string(encoded) != want {
			t.Errorf("commonFloats[0x%x] = %q, but %v formats as %q", bits, encoded, f, want)
		}
		std, err := json.Marshal(f)
		if err != nil {
			t.Fatalf("encoding/json failed on %v: %v", f, err)
		}
		if string(std) != want {
			t.Errorf("table entry %q diverges from encoding/json %q for %v", want, std, f)
		}
	}

	// Exact encodings for the values that were corrupted before the fix.
	for _, v := range []float64{2.1, 2.2, 2.25, 2.4, 3.1, 3.25, 3.3} {
		e := GetEncoder()
		if err := e.EncodeFloat(v, 64); err != nil {
			PutEncoder(e)
			t.Fatalf("EncodeFloat(%v) errored: %v", v, err)
		}
		got := string(e.buf)
		PutEncoder(e)
		if want := strconv.FormatFloat(v, 'f', -1, 64); got != want {
			t.Errorf("EncodeFloat(%v) = %q, want %q", v, got, want)
		}
	}
}

// TestFastEncoder_FloatCrossCheckStdlib cross-checks EncodeFloat against encoding/json over
// seeded pseudo-random magnitudes, float32-widened values and every table value. Roundtrip-only
// tests cannot see silent numeric corruption (a historical silent-corruption failure mode: "2.4" parses back
// to a valid float).
func TestFastEncoder_FloatCrossCheckStdlib(t *testing.T) {
	rng := rand.New(rand.NewSource(1)) // deterministic
	values := make([]float64, 0, 2000)
	for range 1500 {
		magnitude := math.Pow(10, float64(rng.Intn(24)-12))
		values = append(values, rng.Float64()*magnitude)
	}
	for _, f32 := range []float32{2.2, 2.1, 3.3, 0.1, 1.5, 1234.5678, 98765.4321} {
		values = append(values, float64(f32))
	}
	values = append(values, commonFloatValues...)

	for _, v := range values {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		e := GetEncoder()
		err := e.EncodeFloat(v, 64)
		got := string(e.buf)
		PutEncoder(e)
		if err != nil {
			t.Fatalf("EncodeFloat(%v) errored: %v", v, err)
		}
		want, merr := json.Marshal(v)
		if merr != nil {
			t.Fatalf("encoding/json failed on %v: %v", v, merr)
		}
		if got != string(want) {
			t.Fatalf("EncodeFloat(%v) = %q, encoding/json = %q", v, got, want)
		}
	}
}

func TestFastEncoder_EncodeFloat_SpecialValues(t *testing.T) {
	// NaN/Inf are not representable in JSON (RFC 8259);
	// EncodeFloat rejects them like encoding/json's UnsupportedValueError
	// instead of emitting "null" (the pre-R11 behavior).
	t.Run("NaN", func(t *testing.T) {
		e := GetEncoder()
		defer PutEncoder(e)

		if err := e.EncodeFloat(math.NaN(), 64); err == nil {
			t.Error("expected error for NaN, got nil")
		}
	})

	t.Run("PositiveInf", func(t *testing.T) {
		e := GetEncoder()
		defer PutEncoder(e)

		if err := e.EncodeFloat(math.Inf(1), 64); err == nil {
			t.Error("expected error for +Inf, got nil")
		}
	})

	t.Run("NegativeInf", func(t *testing.T) {
		e := GetEncoder()
		defer PutEncoder(e)

		if err := e.EncodeFloat(math.Inf(-1), 64); err == nil {
			t.Error("expected error for -Inf, got nil")
		}
	})

	t.Run("Float32NaN", func(t *testing.T) {
		e := GetEncoder()
		defer PutEncoder(e)

		if err := e.EncodeFloat(float64(float32(math.NaN())), 32); err == nil {
			t.Error("expected error for float32 NaN, got nil")
		}
	})

	t.Run("Float32NegativeInf", func(t *testing.T) {
		e := GetEncoder()
		defer PutEncoder(e)

		if err := e.EncodeFloat(float64(float32(math.Inf(-1))), 32); err == nil {
			t.Error("expected error for float32 -Inf, got nil")
		}
	})
}

// ============================================================================
// EncodeBool TESTS
// ============================================================================

func TestFastEncoder_EncodeBool(t *testing.T) {
	t.Run("true", func(t *testing.T) {
		e := GetEncoder()
		defer PutEncoder(e)

		e.EncodeBool(true)
		if string(e.buf) != "true" {
			t.Errorf("expected 'true', got %s", string(e.buf))
		}
	})

	t.Run("false", func(t *testing.T) {
		e := GetEncoder()
		defer PutEncoder(e)

		e.EncodeBool(false)
		if string(e.buf) != "false" {
			t.Errorf("expected 'false', got %s", string(e.buf))
		}
	})
}

// ============================================================================
// EncodeMap TESTS
// ============================================================================

func TestFastEncoder_EncodeMap(t *testing.T) {
	tests := []struct {
		name  string
		input map[string]any
	}{
		{"empty map", map[string]any{}},
		{"simple map", map[string]any{"key": "value"}},
		{"multiple keys", map[string]any{"a": 1, "b": 2, "c": 3}},
		{"nested map", map[string]any{"outer": map[string]any{"inner": "value"}}},
		{"mixed types", map[string]any{"string": "value", "int": 42, "bool": true, "null": nil}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := GetEncoder()
			defer PutEncoder(e)

			err := e.EncodeMap(tt.input)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}

			// Verify it's valid JSON
			var result map[string]any
			err = json.Unmarshal(e.buf, &result)
			if err != nil {
				t.Errorf("failed to unmarshal: %v, JSON: %s", err, string(e.buf))
			}
		})
	}
}

// TestFastEncoder_EncodeTypedMaps consolidates the former per-type map tests
// (EncodeMapStringString / EncodeMapStringInt / EncodeMapStringInt64 /
// EncodeMapStringFloat64): every typed map entry point must round-trip through
// stdlib with identical keys and values.
func TestFastEncoder_EncodeTypedMaps(t *testing.T) {
	tests := []struct {
		name   string
		encode func(e *FastEncoder) error
		want   map[string]any
	}{
		{"string", func(e *FastEncoder) error {
			return e.EncodeMapStringString(map[string]string{"a": "1", "b": "2"})
		}, map[string]any{"a": "1", "b": "2"}},
		{"int", func(e *FastEncoder) error {
			return e.EncodeMapStringInt(map[string]int{"a": 1, "b": 2})
		}, map[string]any{"a": float64(1), "b": float64(2)}},
		{"int64", func(e *FastEncoder) error {
			return e.EncodeMapStringInt64(map[string]int64{"a": 1, "b": 2})
		}, map[string]any{"a": float64(1), "b": float64(2)}},
		{"float64", func(e *FastEncoder) error {
			return e.EncodeMapStringFloat64(map[string]float64{"a": 1.5, "b": 2.5})
		}, map[string]any{"a": 1.5, "b": 2.5}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := GetEncoder()
			defer PutEncoder(e)

			if err := tt.encode(e); err != nil {
				t.Fatalf("encode errored: %v", err)
			}
			var result map[string]any
			if err := json.Unmarshal(e.buf, &result); err != nil {
				t.Fatalf("failed to unmarshal %q: %v", e.buf, err)
			}
			if !reflect.DeepEqual(result, tt.want) {
				t.Errorf("round-trip = %#v, want %#v", result, tt.want)
			}
		})
	}
}

// ============================================================================
// EncodeArray TESTS
// ============================================================================

func TestFastEncoder_EncodeArray(t *testing.T) {
	tests := []struct {
		name  string
		input []any
	}{
		{"empty array", []any{}},
		{"single element", []any{1}},
		{"multiple elements", []any{1, "two", true, nil}},
		{"nested array", []any{[]any{1, 2}, []any{3, 4}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := GetEncoder()
			defer PutEncoder(e)

			err := e.EncodeArray(tt.input)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}

			var result []any
			err = json.Unmarshal(e.buf, &result)
			if err != nil {
				t.Errorf("failed to unmarshal: %v, JSON: %s", err, string(e.buf))
			}
		})
	}
}

// TestFastEncoder_EncodeTypedSlices consolidates the former per-type slice tests
// (EncodeStringSlice / EncodeIntSlice / EncodeInt32Slice / EncodeInt64Slice /
// EncodeUint64Slice / EncodeFloatSlice / EncodeFloat32Slice): every typed slice
// entry point must round-trip through stdlib with identical elements and length.
func TestFastEncoder_EncodeTypedSlices(t *testing.T) {
	tests := []struct {
		name   string
		encode func(e *FastEncoder) error
		want   []any
	}{
		{"string", func(e *FastEncoder) error { e.EncodeStringSlice([]string{"a", "b", "c"}); return nil },
			[]any{"a", "b", "c"}},
		{"int", func(e *FastEncoder) error { e.EncodeIntSlice([]int{1, 2, 3}); return nil },
			[]any{float64(1), float64(2), float64(3)}},
		{"int32", func(e *FastEncoder) error { e.EncodeInt32Slice([]int32{1, 2, 3}); return nil },
			[]any{float64(1), float64(2), float64(3)}},
		{"int64", func(e *FastEncoder) error { e.EncodeInt64Slice([]int64{1, 2, 3}); return nil },
			[]any{float64(1), float64(2), float64(3)}},
		{"uint64", func(e *FastEncoder) error { e.EncodeUint64Slice([]uint64{1, 2, 3}); return nil },
			[]any{float64(1), float64(2), float64(3)}},
		{"float64", func(e *FastEncoder) error { return e.EncodeFloatSlice([]float64{1.5, 2.5, 3.5}) },
			[]any{1.5, 2.5, 3.5}},
		{"float32", func(e *FastEncoder) error { return e.EncodeFloat32Slice([]float32{1.5, 2.5, 3.5}) },
			[]any{1.5, 2.5, 3.5}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := GetEncoder()
			defer PutEncoder(e)

			if err := tt.encode(e); err != nil {
				t.Fatalf("encode errored: %v", err)
			}
			var result []any
			if err := json.Unmarshal(e.buf, &result); err != nil {
				t.Fatalf("failed to unmarshal %q: %v", e.buf, err)
			}
			if !reflect.DeepEqual(result, tt.want) {
				t.Errorf("round-trip = %#v, want %#v", result, tt.want)
			}
		})
	}
}

// ============================================================================
// EncodeTime TESTS
// ============================================================================

func TestFastEncoder_EncodeTime(t *testing.T) {
	e := GetEncoder()
	defer PutEncoder(e)

	// Use a fixed time for reproducible tests
	tm := time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC)
	if err := e.EncodeTime(tm); err != nil {
		t.Fatalf("EncodeTime errored: %v", err)
	}

	expected := `"2024-01-15T10:30:00Z"`
	if string(e.buf) != expected {
		t.Errorf("expected %s, got %s", expected, string(e.buf))
	}
}

func TestFastEncoder_EncodeTime_YearOutOfRange(t *testing.T) {
	// RFC3339 cannot represent years outside [0,9999]; encoding/json errors
	// for them, so the fast path must too instead of emitting an invalid 5-digit-year timestamp
	// with a nil error.
	for _, tc := range []struct {
		name string
		tm   time.Time
	}{
		{"year 10000", time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)},
		{"negative year", time.Date(-1, 1, 1, 0, 0, 0, 0, time.UTC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := GetEncoder()
			defer PutEncoder(e)
			if err := e.EncodeTime(tc.tm); err == nil {
				t.Error("expected year-out-of-range error, got nil")
			}
		})
	}
	t.Run("boundary years ok", func(t *testing.T) {
		e := GetEncoder()
		defer PutEncoder(e)
		if err := e.EncodeTime(time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)); err != nil {
			t.Errorf("year 9999 should encode: %v", err)
		}
	})
}

// ============================================================================
// EncodeBase64 TESTS
// ============================================================================

func TestFastEncoder_EncodeBase64(t *testing.T) {
	e := GetEncoder()
	defer PutEncoder(e)

	input := []byte("hello world")
	e.EncodeBase64(input)

	// Verify it's valid JSON string
	var result string
	err := json.Unmarshal(e.buf, &result)
	if err != nil {
		t.Errorf("failed to unmarshal: %v", err)
	}

	// Verify base64 decoding gives original data
	decoded, err := json.Marshal(input) // This will give us the expected base64
	if err != nil {
		t.Fatalf("failed to marshal: %v", err)
	}
	if string(e.buf) != string(decoded) {
		t.Errorf("expected %s, got %s", string(decoded), string(e.buf))
	}
}

// ============================================================================
// FastParseInt TESTS
// ============================================================================

// TestFastParseInt consolidates the former TestFastParseInt, _Overflow, and
// _BoundaryValues: parse results, exact error identity (ErrSyntax vs ErrRange),
// and the int64 overflow boundaries in one table.
func TestFastParseInt(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    int64
		wantErr error
	}{
		// Basic parse results
		{"zero", "0", 0, nil},
		{"positive", "123", 123, nil},
		{"negative", "-456", -456, nil},
		{"large positive", "9223372036854775807", math.MaxInt64, nil},
		{"large negative", "-9223372036854775808", math.MinInt64, nil},

		// Syntax errors (no value returned)
		{"empty", "", 0, strconv.ErrSyntax},
		{"just minus", "-", 0, strconv.ErrSyntax},
		{"invalid char", "12a3", 0, strconv.ErrSyntax},
		{"with space", "12 3", 0, strconv.ErrSyntax},
		{"with plus", "+123", 0, strconv.ErrSyntax}, // doesn't handle +

		// Magnitude overflow (SECURITY FIX: exact boundary detection)
		{"huge positive", "99999999999999999999999999999999999999999999", 0, strconv.ErrRange},
		{"huge negative", "-99999999999999999999999999999999999999999999", 0, strconv.ErrRange},

		// MaxInt64 boundary
		{"MaxInt64+1", "9223372036854775808", 0, strconv.ErrRange},
		{"MaxInt64+10", "9223372036854775817", 0, strconv.ErrRange},

		// MinInt64 boundary (the critical case that was broken)
		{"MinInt64-1", "-9223372036854775809", 0, strconv.ErrRange},
		{"MinInt64-10", "-9223372036854775818", 0, strconv.ErrRange},

		// Near boundary values
		{"near MaxInt64", "9223372036854775806", math.MaxInt64 - 1, nil},
		{"near MinInt64", "-9223372036854775807", math.MinInt64 + 1, nil},

		// Edge case: 10-digit numbers near overflow threshold
		{"threshold positive", "922337203685477580", 922337203685477580, nil},
		{"threshold negative", "-922337203685477580", -922337203685477580, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := FastParseInt([]byte(tt.input))
			if err != tt.wantErr {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			if err == nil && result != tt.want {
				t.Errorf("result = %d, want %d", result, tt.want)
			}
		})
	}
}

// TestFastParseFloat and TestFastParseFloat_SpecialValues were deleted
// together with the dead FastParseFloat production function in the
// cleanup (zero non-test callers).

// ============================================================================
// FastMarshal TESTS
// ============================================================================

func TestFastMarshal(t *testing.T) {
	tests := []struct {
		name  string
		input any
	}{
		{"nil", nil},
		{"string", "hello"},
		{"int", 42},
		{"float", 3.14},
		{"bool", true},
		{"slice", []int{1, 2, 3}},
		{"map", map[string]int{"a": 1}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := fastMarshal(tt.input)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}

			// Verify it's valid JSON
			var unmarshaled any
			err = json.Unmarshal(result, &unmarshaled)
			if err != nil {
				t.Errorf("failed to unmarshal: %v, JSON: %s", err, string(result))
			}
		})
	}
}

func TestFastMarshalToString(t *testing.T) {
	result, err := FastMarshalToString(map[string]int{"a": 1, "b": 2})
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}

	var m map[string]int
	err = json.Unmarshal([]byte(result), &m)
	if err != nil {
		t.Errorf("failed to unmarshal: %v", err)
	}
	if m["a"] != 1 || m["b"] != 2 {
		t.Errorf("unexpected result: %v", m)
	}
}

// ============================================================================
// FAST MARSHAL VARIANTS — HTML-ESCAPED AND DEPTH-CAPPED (mutation re-encode funnel)
// ============================================================================

// boomLiteral is a string-kind literal-holder type registered with a panicking
// extractor for the panic-net tests; nothing else constructs it, so the global
// registration cannot affect other tests. (panicMarshaler lives in encoding_test.go
// now — it exercises MarshalStdSafe's recover net there, .)
type boomLiteral string

func nestedMaps(depth int) map[string]any {
	leaf := map[string]any{"d": depth}
	for range depth - 1 {
		leaf = map[string]any{"n": leaf}
	}
	return leaf
}

// TestFastMarshalToStringHTMLEscapedParity pins the fused-escape contract:
// output byte-identical to FastMarshalToString followed by the whole-output
// HTMLEscapeBytes post-pass — including the HTMLFixupNeeded branch (a
// json.RawMessage carrying raw escapables the fused string escaping cannot cover).
func TestFastMarshalToStringHTMLEscapedParity(t *testing.T) {
	v := map[string]any{
		"s":   `<a> & "b" >`,
		"n":   1,
		"raw": json.RawMessage(`{"r":"<x>"}`),
	}
	fused, err := FastMarshalToStringHTMLEscaped(v)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(fused, `\u003c`) {
		t.Fatalf("fused output missing escaped '<': %s", fused)
	}
	raw, err := FastMarshalToString(v)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := string(HTMLEscapeBytes([]byte(raw))); fused != want {
		t.Fatalf("fused output not byte-identical to the post-pass:\n got: %s\nwant: %s", fused, want)
	}
}

// TestFastMarshal_PanicNetFamily pins the shared panic net on ALL FOUR package-level marshal
// variants (table-merged from the per-variant tests): a panic escaping EncodeValue
// surfaces as the "fast marshal panicked" error, never a crash. A panicking MarshalJSON cannot
// trigger it (encodeSlow's MarshalStdSafe recovers those into errors — see
// TestMarshalStdSafe_PanicNetAndError in encoding_test.go), so the reachable trigger is a
// registered raw-literal extractor that panics — the user-facing extension point
// (RegisterRawNumberType) with no panic net of its own.
func TestFastMarshal_PanicNetFamily(t *testing.T) {
	RegisterRawNumberType(reflect.TypeFor[boomLiteral](), func(any) string { panic("boom: literal extract") })
	input := boomLiteral("1")

	tests := []struct {
		name string
		fn   func(any) (string, error)
	}{
		{"FastMarshalToString", func(v any) (string, error) { return FastMarshalToString(v) }},
		{"FastMarshalToStringHTMLEscaped", func(v any) (string, error) { return FastMarshalToStringHTMLEscaped(v) }},
		{"FastMarshalToStringCapped", func(v any) (string, error) { return FastMarshalToStringCapped(v, 10) }},
		{"FastMarshalToStringHTMLEscapedCapped", func(v any) (string, error) { return FastMarshalToStringHTMLEscapedCapped(v, 10) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.fn(input)
			if err == nil || !strings.Contains(err.Error(), "fast marshal panicked") {
				t.Fatalf("expected panic-net error, got: %v", err)
			}
		})
	}
}

// TestFastMarshal_ErrorPaths pins the error-return arms of the same family: an unencodable
// value (NaN) errors with the funnel's own wrapping instead of emitting invalid JSON.
func TestFastMarshal_ErrorPaths(t *testing.T) {
	if _, err := fastMarshal(math.NaN()); err == nil {
		t.Error("fastMarshal(NaN) must error")
	}
	if _, err := FastMarshalToString(math.NaN()); err == nil {
		t.Error("FastMarshalToString(NaN) must error")
	}
	if _, err := FastMarshalToStringHTMLEscaped(math.NaN()); err == nil {
		t.Error("FastMarshalToStringHTMLEscaped(NaN) must error")
	}
}

// TestFastMarshalToStringHTMLEscaped_Plain pins the plain-success arm (no RawMessage in the
// session): the fused output equals FastMarshalToString's raw bytes post-passed.
func TestFastMarshalToStringHTMLEscaped_Plain(t *testing.T) {
	v := map[string]any{"plain": "x", "s": "<a>&"}
	fused, err := FastMarshalToStringHTMLEscaped(v)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	raw, err := FastMarshalToString(v)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := string(HTMLEscapeBytes([]byte(raw))); fused != want {
		t.Fatalf("fused = %s, want post-passed %s", fused, want)
	}
}

// TestFastMarshalToStringCapped pins the per-call depth cap of the mutation
// re-encode funnel: a deeper tree errors with the effective cap named, a
// shallower one matches the uncapped output byte-for-byte, and maxDepth <= 0
// keeps the package default instead of imposing a zero cap.
func TestFastMarshalToStringCapped(t *testing.T) {
	deep := nestedMaps(5)

	if _, err := FastMarshalToStringCapped(deep, 2); err == nil || !strings.Contains(err.Error(), "nesting exceeds maximum depth 2") {
		t.Fatalf("expected depth-2 cap error, got: %v", err)
	}

	shallow := map[string]any{"a": 1}
	capped, err := FastMarshalToStringCapped(shallow, 2)
	if err != nil {
		t.Fatalf("unexpected error under the cap: %v", err)
	}
	uncapped, err := FastMarshalToString(shallow)
	if err != nil {
		t.Fatalf("unexpected error uncapped: %v", err)
	}
	if capped != uncapped {
		t.Fatalf("capped output diverges from uncapped: %s vs %s", capped, uncapped)
	}

	// maxDepth <= 0 must reset to the package default, not cap at zero.
	if _, err := FastMarshalToStringCapped(nestedMaps(20), 0); err != nil {
		t.Fatalf("maxDepth 0 must keep the package default, got: %v", err)
	}
	if _, err := FastMarshalToStringCapped(nestedMaps(20), -1); err != nil {
		t.Fatalf("negative maxDepth must keep the package default, got: %v", err)
	}
}

// TestFastMarshalToStringHTMLEscapedCapped — both modes fused: escaping applies
// on success and the cap errors before any bytes are produced.
func TestFastMarshalToStringHTMLEscapedCapped(t *testing.T) {
	if _, err := FastMarshalToStringHTMLEscapedCapped(nestedMaps(5), 2); err == nil || !strings.Contains(err.Error(), "nesting exceeds maximum depth 2") {
		t.Fatalf("expected depth-2 cap error, got: %v", err)
	}
	got, err := FastMarshalToStringHTMLEscapedCapped(map[string]any{"s": "<b>"}, 2)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := `{"s":"\u003cb\u003e"}`; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// TestFastEncoderSlowPathUsed pins the mixed-escape detector: a JSON-native-only
// session never marks it; one typed leaf inside a native root does (its stdlib
// fallback always HTML-escapes, so SetEscapeHTML(false) callers must re-encode).
// PutEncoder's resetState must clear the flag before the next checkout.
func TestFastEncoderSlowPathUsed(t *testing.T) {
	e := GetEncoder()
	e.SetHTMLEscape(false)

	if err := e.EncodeValue(map[string]any{"a": 1, "s": "x"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if e.SlowPathUsed() {
		t.Error("native-only session must not mark the slow path")
	}

	if err := e.EncodeValue(map[string]any{"a": struct{ X int }{1}}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !e.SlowPathUsed() {
		t.Error("typed leaf inside a native root must mark the slow path")
	}
	PutEncoder(e)

	e = GetEncoder()
	if e.SlowPathUsed() {
		t.Error("slowPathUsed flag leaked across a pool checkout")
	}
	PutEncoder(e)
}

// ============================================================================
// ============================================================================
// TestIsValidUTF8 was deleted together with the dead IsValidUTF8 production
// function in the cleanup (zero non-test callers).

// ============================================================================
// ============================================================================
// isIntegerFloat TESTS
// ============================================================================

func TestIsIntegerFloat(t *testing.T) {
	tests := []struct {
		input    float64
		expected bool
	}{
		{0, true},
		{1, true},
		{-1, true},
		{42, true},
		{-42, true},
		{1.5, false},
		{-1.5, false},
		{3.14159, false},
		{9007199254740992, true},  // 2^53, max safe integer
		{-9007199254740992, true}, // -2^53
		// Note: 2^53+1 cannot be tested because it rounds to 2^53 in float64
		// Large values that overflow int64 (int64(f) overflows)
		{1e20, false},
		{-1e20, false},
	}

	for _, tt := range tests {
		t.Run(strconv.FormatFloat(tt.input, 'f', -1, 64), func(t *testing.T) {
			result := isIntegerFloat(tt.input)
			if result != tt.expected {
				t.Errorf("isIntegerFloat(%v) = %v, expected %v", tt.input, result, tt.expected)
			}
		})
	}
}

// ============================================================================
// encodeSlow TESTS (via EncodeValue with complex types)
// ============================================================================

func TestFastEncoder_encodeSlow(t *testing.T) {
	// Test that encodeSlow correctly handles complex types via stdlib
	type ComplexStruct struct {
		Name   string
		Values []int
		Nested struct {
			Enabled bool
		}
	}

	e := GetEncoder()
	defer PutEncoder(e)

	input := ComplexStruct{
		Name:   "test",
		Values: []int{1, 2, 3},
	}
	input.Nested.Enabled = true

	err := e.EncodeValue(input)
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}

	var result ComplexStruct
	err = json.Unmarshal(e.buf, &result)
	if err != nil {
		t.Errorf("failed to unmarshal: %v", err)
	}
	if result.Name != "test" || len(result.Values) != 3 || !result.Nested.Enabled {
		t.Errorf("unexpected result: %+v", result)
	}
}

func TestFastEncoder_encodeSlow_Error(t *testing.T) {
	// Test that encodeSlow returns errors for unmarshalable types
	e := GetEncoder()
	defer PutEncoder(e)

	// Channels cannot be marshaled to JSON
	err := e.EncodeValue(make(chan int))
	if err == nil {
		t.Error("expected error for channel type")
	}
}

// ============================================================================
// appendHex TESTS (indirectly tested via escapeString)
// ============================================================================

func TestEscapeString_ControlCharacters(t *testing.T) {
	// Test all control characters (0x00-0x1F)
	for i := 0; i < 0x20; i++ {
		e := GetEncoder()
		input := string([]byte{byte(i)})
		e.EncodeString(input)

		var result string
		err := json.Unmarshal(e.buf, &result)
		PutEncoder(e)

		if err != nil {
			t.Errorf("failed to unmarshal control char 0x%02x: %v", i, err)
		}
		if result != input {
			t.Errorf("roundtrip failed for 0x%02x: expected %q, got %q", i, input, result)
		}
	}
}

// ============================================================================
// BENCHMARK TESTS
// ============================================================================

func BenchmarkFastEncoder_EncodeString_Simple(b *testing.B) {
	e := GetEncoder()
	defer PutEncoder(e)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.Reset()
		e.EncodeString("hello world")
	}
}

func BenchmarkFastEncoder_EncodeString_NeedsEscape(b *testing.B) {
	e := GetEncoder()
	defer PutEncoder(e)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.Reset()
		e.EncodeString("hello\"world\nwith\tescape")
	}
}

func BenchmarkFastEncoder_EncodeInt_Small(b *testing.B) {
	e := GetEncoder()
	defer PutEncoder(e)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.Reset()
		e.EncodeInt(int64(i % 100))
	}
}

func BenchmarkFastEncoder_EncodeInt_Large(b *testing.B) {
	e := GetEncoder()
	defer PutEncoder(e)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.Reset()
		e.EncodeInt(12345678901234)
	}
}

func BenchmarkFastEncoder_EncodeMap(b *testing.B) {
	e := GetEncoder()
	defer PutEncoder(e)

	m := map[string]any{
		"name":  "Alice",
		"age":   30,
		"email": "alice@example.com",
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.Reset()
		_ = e.EncodeMap(m)
	}
}

func BenchmarkFastMarshal(b *testing.B) {
	data := map[string]any{
		"name":   "Alice",
		"age":    30,
		"active": true,
		"tags":   []string{"user", "admin"},
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = fastMarshal(data)
	}
}

func BenchmarkStdlibMarshal(b *testing.B) {
	data := map[string]any{
		"name":   "Alice",
		"age":    30,
		"active": true,
		"tags":   []string{"user", "admin"},
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = json.Marshal(data)
	}
}

// ============================================================================
// POOL STATE-LEAK REGRESSION
// ============================================================================

// TestFastEncoderPoolStateNeverLeaks locks the pool's no-leak invariant: neither a per-instance
// depth cap nor a residual nesting depth (elevated when an encode fails mid-container and skips
// its leaveContainer pairs) may survive a pool round-trip. Checkout
// (GetEncoder/GetEncoderWithSize) and return (PutEncoder) both run resetState; this test fails
// if either side regresses.
//
// The assertions inspect the pointer AFTER PutEncoder returns it to the pool, so they do not
// depend on sync.Pool's LIFO identity guarantees.
func TestFastEncoderPoolStateNeverLeaks(t *testing.T) {
	t.Run("return clears cap and depth", func(t *testing.T) {
		e := GetEncoder()
		e.SetMaxEncodeDepth(3)
		e.depth = 2 // simulate residual nesting from a failed encode
		PutEncoder(e)
		if e.depth != 0 || e.maxDepthCap != 0 {
			t.Errorf("returned encoder still dirty: depth=%d maxDepthCap=%d", e.depth, e.maxDepthCap)
		}
	})

	t.Run("checkout yields clean state", func(t *testing.T) {
		// Seed a dirty encoder into the pool first; the single-goroutine
		// LIFO pool hands the same object back on the next Get.
		dirty := GetEncoder()
		dirty.SetMaxEncodeDepth(3)
		dirty.depth = 2
		PutEncoder(dirty)

		for range 3 {
			e := GetEncoder()
			if e.depth != 0 {
				t.Errorf("checkout depth = %d, want 0", e.depth)
			}
			if got := e.effectiveMaxDepth(); got != MaxNestingDepth {
				t.Errorf("checkout effectiveMaxDepth = %d, want %d (stale cap leaked)", got, MaxNestingDepth)
			}
			PutEncoder(e)
		}
	})

	t.Run("depth residual after mid-container error is cleaned", func(t *testing.T) {
		e := GetEncoder()
		err := e.EncodeValue(map[string]any{"k": make(chan int)}) // unencodable value inside a container
		if err == nil {
			t.Fatal("expected encode error for chan value")
		}
		// e.depth may legitimately be elevated here (the error skips the leaveContainer pairs).
		// The pool round-trip must clear it.
		PutEncoder(e)
		if e.depth != 0 {
			t.Errorf("depth = %d after PutEncoder, want 0", e.depth)
		}
	})

	t.Run("size-tiered checkouts are clean", func(t *testing.T) {
		for _, hint := range []int{2048, 8192, 100_000} {
			e := getEncoderWithSize(hint)
			e.SetMaxEncodeDepth(5)
			e.depth = 1
			PutEncoder(e)
			if e.depth != 0 || e.maxDepthCap != 0 {
				t.Errorf("hint %d: returned encoder dirty (depth=%d cap=%d)", hint, e.depth, e.maxDepthCap)
			}
			fresh := getEncoderWithSize(hint)
			if fresh.depth != 0 || fresh.effectiveMaxDepth() != MaxNestingDepth {
				t.Errorf("hint %d: checkout dirty (depth=%d maxDepth=%d)", hint, fresh.depth, fresh.effectiveMaxDepth())
			}
			PutEncoder(fresh)
		}
	})
}

// ===========================================================================
// Fast-encoder boundary tests (consolidated from fast_encoder_boundary_test.go)
// ===========================================================================
// ============================================================================
// Boundary tests for internal/fast_encoder.go low-coverage paths.
// ============================================================================

// --- diverse field types (stdlib fallback path) ---

func TestFastEncoder_DiverseFieldTypes(t *testing.T) {
	type diverse struct {
		I8  int8    `json:"i8"`
		I16 int16   `json:"i16"`
		I32 int32   `json:"i32"`
		I64 int64   `json:"i64"`
		U8  uint8   `json:"u8"`
		U16 uint16  `json:"u16"`
		U32 uint32  `json:"u32"`
		U64 uint64  `json:"u64"`
		F32 float32 `json:"f32"`
		F64 float64 `json:"f64"`
		B   bool    `json:"b"`
		S   string  `json:"s"`
	}
	v := diverse{
		I8: -8, I16: -16, I32: -32, I64: -64,
		U8: 8, U16: 16, U32: 32, U64: 64,
		F32: 1.5, F64: 2.5, B: true, S: "hi",
	}
	got, err := fastMarshal(v)
	if err != nil {
		t.Fatalf("FastMarshal err: %v", err)
	}
	want, _ := json.Marshal(v)
	if string(got) != string(want) {
		t.Errorf("diverse types mismatch:\n got %s\nwant %s", got, want)
	}
}

// --- EncodeArray error propagation ---

func TestFastEncoder_EncodeArray_ErrorPropagation(t *testing.T) {
	e := GetEncoder()
	defer PutEncoder(e)
	// An invalid json.Number inside an array forces EncodeValue to error,
	// which EncodeArray must propagate.
	err := e.EncodeArray([]any{json.Number("not-a-number")})
	if err == nil {
		t.Error("expected EncodeArray to propagate error for invalid json.Number")
	}
}

// --- EncodeValue top-level type branches (fast_encoder.go:155, 71% coverage) ---

func TestFastEncoder_TopLevelValues(t *testing.T) {
	now := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		v    any
	}{
		{"int8", int8(8)},
		{"int16", int16(16)},
		{"int32", int32(32)},
		{"uint8", uint8(8)},
		{"uint16", uint16(16)},
		{"uint32", uint32(32)},
		{"float32", float32(1.5)},
		{"[]int", []int{1, 2, 3}},
		{"[]int64", []int64{1, 2}},
		{"[]float64", []float64{1.5, 2.5}},
		{"[]byte", []byte("hello")},
		{"map[string]int64", map[string]int64{"a": 1}},
		{"map[string]float64", map[string]float64{"a": 1.5}},
		{"time", now},
		{"json.Number", json.Number("42")},
		{"json.RawMessage", json.RawMessage(`{"k":1}`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := fastMarshal(tt.v)
			if err != nil {
				t.Fatalf("fastMarshal(%s) err: %v", tt.name, err)
			}
			want, werr := json.Marshal(tt.v)
			if werr != nil {
				t.Fatalf("stdlib marshal(%s) err: %v", tt.name, werr)
			}
			if string(got) != string(want) {
				t.Errorf("%s mismatch:\n got %s\nwant %s", tt.name, got, want)
			}
		})
	}
}

// --- EncodeStringSlice large pre-allocation (fast_encoder.go:1008, 58%) ---

func TestFastEncoder_EncodeStringSlice_Large(t *testing.T) {
	e := GetEncoder()
	defer PutEncoder(e)
	// >8 elements exercises the large-slice pre-allocation path.
	big := make([]string, 20)
	for i := range big {
		big[i] = "x"
	}
	e.EncodeStringSlice(big)
	want, _ := json.Marshal(big)
	if string(e.buf) != string(want) {
		t.Errorf("EncodeStringSlice mismatch:\n got %s\nwant %s", e.buf, want)
	}
}

// --- EncodeBase64 buffer growth (fast_encoder.go:1123, 70%) ---

func TestFastEncoder_EncodeBase64_Large(t *testing.T) {
	e := GetEncoder()
	defer PutEncoder(e)
	// Larger than the encoder's initial 512-byte buffer forces capacity growth.
	big := make([]byte, 1024)
	for i := range big {
		big[i] = byte(i)
	}
	e.EncodeBase64(big)
	want, _ := json.Marshal(big)
	if string(e.buf) != string(want) {
		t.Errorf("EncodeBase64 mismatch:\n got %s\nwant %s", e.buf, want)
	}

	// A payload whose base64 form exceeds any pooled buffer capacity forces
	// the explicit grow-and-copy branch (cap check fails after Reset).
	e.Reset()
	huge := make([]byte, 128*1024)
	for i := range huge {
		huge[i] = byte(i * 7)
	}
	e.EncodeBase64(huge)
	want2, _ := json.Marshal(huge)
	if string(e.buf) != string(want2) {
		t.Errorf("EncodeBase64 large mismatch: got %d bytes, want %d bytes", len(e.buf), len(want2))
	}
}

// the reflect.Struct consumer.

// --- earlier hardening round regression (consolidated from an earlier hardening round test file) ---

// GetEncoder rotates across all three pool tiers, so buffers that PutEncoder routed
// into medium/large are reachable again — previously those pools had no production exit and grown
// encoders accumulated there unreusable while every GetEncoder allocated a fresh small object.
func TestGetEncoderRotatesAcrossTiers(t *testing.T) {
	big := &FastEncoder{buf: make([]byte, 0, 8192)}
	PutEncoder(big) // cap 8192 → largeEncoderPool

	var reachedLarge bool
	for range 9 { // rotation hits the large tier on every 3rd call
		e := GetEncoder()
		if cap(e.buf) >= 8192 {
			reachedLarge = true
		}
		// Deliberately do NOT Put back: keep the probe independent of pool churn.
	}
	if !reachedLarge {
		t.Fatal("GetEncoder never surfaced a large-tier encoder; the tier is unreachable")
	}
}

// --- earlier audit round regression (consolidated from an earlier audit round test file) ---

// --- fast-line-R2 audit benchmarks (consolidated from sp001r2_ab_test.go and sp001r2_bench_test.go)
// ---

// ============================================================================
// fast-line round 2 in-process A/B benchmarks.
//
// Cross-run ns/op comparisons are unreliable on this box (sustained-load
// thermal throttling, ±10-60% drift between runs — see bench/sp001r2/NOTES);
// these A/B pairs interleave both variants in ONE process so the comparison
// shares machine state, mirroring the BenchmarkScanWindow_AB precedent.
// ============================================================================

// BenchmarkEncodeTime_AB isolates B3: t.Format (one throwaway string per timestamp) vs
// t.AppendFormat straight into the encoder buffer.
func BenchmarkEncodeTime_AB(b *testing.B) {
	t := time.Date(2026, 11, 30, 12, 34, 56, 789000000, time.UTC)

	b.Run("legacy-format", func(b *testing.B) {
		e := GetEncoder()
		defer PutEncoder(e)
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			e.Reset()
			e.buf = append(e.buf, '"')
			e.buf = append(e.buf, t.Format(time.RFC3339Nano)...)
			e.buf = append(e.buf, '"')
		}
	})

	b.Run("append-format", func(b *testing.B) {
		e := GetEncoder()
		defer PutEncoder(e)
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			e.Reset()
			e.buf = append(e.buf, '"')
			e.buf = t.AppendFormat(e.buf, time.RFC3339Nano)
			e.buf = append(e.buf, '"')
		}
	})
}

// TestEncodeTimeAppendFormatParity pins byte-identical output between the retired t.Format shape
// and the AppendFormat shape across zone/precision variants (the layout constant is shared,
// but the contract is machine-checked).
func TestEncodeTimeAppendFormatParity(t *testing.T) {
	times := []time.Time{
		time.Date(2026, 11, 30, 12, 34, 56, 0, time.UTC),
		time.Date(2026, 11, 30, 12, 34, 56, 789000000, time.UTC),
		time.Date(2026, 11, 30, 12, 34, 56, 123456789, time.UTC),
		time.Date(2026, 1, 2, 3, 4, 5, 600000000, time.FixedZone("CET", 3600)),
		time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("EST", -5*3600)),
	}
	for _, ts := range times {
		legacy := `"` + ts.Format(time.RFC3339Nano) + `"`
		e := GetEncoder()
		e.Reset()
		e.buf = append(e.buf, '"')
		e.buf = ts.AppendFormat(e.buf, time.RFC3339Nano)
		e.buf = append(e.buf, '"')
		appended := string(e.buf)
		PutEncoder(e)
		if legacy != appended {
			t.Fatalf("AppendFormat output drift: legacy %s vs appended %s", legacy, appended)
		}
	}
}

// BenchmarkFastEncoder_WideMap100 covers the >8-key wide-map tier of encodeSortedMap with a
// 100-key map: pooled key buffer + slices.Sort on every encode.
func BenchmarkFastEncoder_WideMap100(b *testing.B) {
	e := GetEncoder()
	defer PutEncoder(e)

	m := make(map[string]any, 100)
	for i := 0; i < 100; i++ {
		m[fmt.Sprintf("key%03d", i)] = i
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.Reset()
		_ = e.EncodeMap(m)
	}
}

// borrowEncoder returns a pooled encoder whose depth cap is guaranteed clean
// on return, so a test-local SetMaxEncodeDepth cannot leak to later pool users.
func borrowEncoder(t *testing.T) *FastEncoder {
	t.Helper()
	return GetEncoder()
}

func returnEncoder(e *FastEncoder) {
	e.SetMaxEncodeDepth(0) // pool reset contract: stale caps must not leak
	PutEncoder(e)
}

// nestedMap builds a map nested to the given depth: {"a": {"a": ... {"a": 1}}}.
func nestedMap(depth int) map[string]any {
	root := map[string]any{"a": 1.0}
	for range depth - 1 {
		root = map[string]any{"a": root}
	}
	return root
}

// TestFastEncoderSetMaxEncodeDepth covers the per-encoder depth cap: explicit
// enforcement, the n<=0 reset back to the package default, and effectiveMaxDepth.
func TestFastEncoderSetMaxEncodeDepth(t *testing.T) {
	enc := borrowEncoder(t)
	defer returnEncoder(enc)

	if got := enc.effectiveMaxDepth(); got != MaxNestingDepth {
		t.Errorf("default effectiveMaxDepth = %d, want %d", got, MaxNestingDepth)
	}

	enc.SetMaxEncodeDepth(3)
	if got := enc.effectiveMaxDepth(); got != 3 {
		t.Errorf("cap 3: effectiveMaxDepth = %d, want 3", got)
	}

	cases := []struct {
		name  string
		depth int
		ok    bool
	}{
		{"at cap", 3, true},
		{"one beyond cap", 4, false},
		{"far beyond cap", 50, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enc.Reset()
			err := enc.EncodeValue(nestedMap(tc.depth))
			if tc.ok && err != nil {
				t.Fatalf("depth %d within cap: unexpected error %v", tc.depth, err)
			}
			if !tc.ok && err == nil {
				t.Fatalf("depth %d exceeds cap: expected error, got %s", tc.depth, enc.Bytes())
			}
		})
	}

	// Reset path: n <= 0 restores the package default.
	enc.SetMaxEncodeDepth(0)
	if got := enc.effectiveMaxDepth(); got != MaxNestingDepth {
		t.Errorf("after reset: effectiveMaxDepth = %d, want %d", got, MaxNestingDepth)
	}
	enc.Reset()
	if err := enc.EncodeValue(nestedMap(MaxNestingDepth + 5)); err == nil {
		t.Error("depth beyond package default: expected error after reset")
	}
}

// TestFastEncoderNilContainers covers the writeNull branches: typed nil maps
// and slices encode as JSON null (distinct from their empty non-nil forms).
func TestFastEncoderNilContainers(t *testing.T) {
	cases := []struct {
		name  string
		value any
		want  string
	}{
		{"nil any", nil, "null"},
		{"nil []byte", []byte(nil), "null"},
		{"empty []byte", []byte{}, `""`},
		{"nil map[string]any", map[string]any(nil), "null"},
		{"empty map[string]any", map[string]any{}, `{}`},
		{"nil map[string]string", map[string]string(nil), "null"},
		{"nil map[string]int", map[string]int(nil), "null"},
		{"nil map[string]int64", map[string]int64(nil), "null"},
		{"nil map[string]float64", map[string]float64(nil), "null"},
		{"nil map[string]bool", map[string]bool(nil), "null"},
		{"nil []any", []any(nil), "null"},
		{"empty []any", []any{}, `[]`},
		{"nil []string", []string(nil), "null"},
		{"nil []int", []int(nil), "null"},
		{"nil []int64", []int64(nil), "null"},
		{"nil []uint64", []uint64(nil), "null"},
		{"nil []float64", []float64(nil), "null"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enc := borrowEncoder(t)
			defer returnEncoder(enc)
			if err := enc.EncodeValue(tc.value); err != nil {
				t.Fatalf("EncodeValue(%v): %v", tc.value, err)
			}
			if got := string(enc.Bytes()); got != tc.want {
				t.Errorf("EncodeValue(%v) = %s, want %s", tc.value, got, tc.want)
			}
		})
	}
}

// TestFastEncoderUnsupportedFloat covers errUnsupportedFloat: non-finite
// float32/64 values are rejected on the fast path, matching encoding/json.
func TestFastEncoderUnsupportedFloat(t *testing.T) {
	cases := []struct {
		name  string
		value any
	}{
		{"float64 NaN", math.NaN()},
		{"float64 +Inf", math.Inf(1)},
		{"float64 -Inf", math.Inf(-1)},
		{"float32 NaN", float32(math.NaN())},
		{"float32 +Inf", float32(math.Inf(1))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, stdErr := json.Marshal(tc.value); stdErr == nil {
				t.Fatalf("encoding/json unexpectedly accepted %v; parity check invalid", tc.value)
			}
			enc := borrowEncoder(t)
			defer returnEncoder(enc)
			err := enc.EncodeValue(tc.value)
			if err == nil {
				t.Fatalf("EncodeValue(%v): expected unsupported-value error", tc.value)
			}
		})
	}

	// Slice variants carry the same guard as the scalar cases above.
	enc := borrowEncoder(t)
	defer returnEncoder(enc)
	if err := enc.EncodeValue([]float64{1, math.Inf(1)}); err == nil {
		t.Error("EncodeValue([1, +Inf]): expected error")
	}
	if err := enc.EncodeValue([]float32{1, float32(math.NaN())}); err == nil {
		t.Error("EncodeValue([1, NaN]): expected error")
	}
}

// TestFastEncoderReflectKinds drives encodeSlow through named
// (non-fast-switch) types, comparing output byte-for-byte with encoding/json.
func TestFastEncoderReflectKinds(t *testing.T) {
	type tStr string
	type tInt int
	type tUint uint16
	type tF32 float32
	type tF64 float64
	type tBool bool
	type tByteSlice []byte
	type tIntPtr *int

	five := 5
	type gapInner struct {
		X int `json:"x"`
	}
	// gapKitchen routes one field through every encodeSlow branch: scalar
	// kinds, pointer (nil + non-nil), byte slice, generic slice, the four
	// specialized map types plus a generic map, nested struct, omitempty.
	type gapKitchen struct {
		S      string             `json:"s"`
		I      int                `json:"i"`
		I8     int8               `json:"i8"`
		U      uint               `json:"u"`
		U16    uint16             `json:"u16"`
		F32    float32            `json:"f32"`
		F64    float64            `json:"f64"`
		B      bool               `json:"b"`
		Ptr    *int               `json:"ptr"`
		NilPtr *int               `json:"nilptr"`
		By     []byte             `json:"by"`
		NilBy  []byte             `json:"nilby"`
		Sl     []int              `json:"sl"`
		NilSl  []int              `json:"nilsl"`
		MSS    map[string]string  `json:"mss"`
		MSI    map[string]int     `json:"msi"`
		MS64   map[string]int64   `json:"ms64"`
		MSF    map[string]float64 `json:"msf"`
		MSB    map[string]bool    `json:"msb"`
		N      gapInner           `json:"n"`
		Opt    string             `json:"opt,omitempty"`
	}
	cases := []struct {
		name  string
		value any
	}{
		{"named string", tStr("hello")},
		{"named int", tInt(-42)},
		{"named uint", tUint(7)},
		{"named float32", tF32(1.5)},
		{"named float64", tF64(0.25)},
		{"named bool", tBool(true)},
		{"named byte slice", tByteSlice{1, 2, 3}},
		{"array", [3]int{1, 2, 3}},
		{"non-nil pointer", tIntPtr(&five)},
		{"struct", struct {
			A int    `json:"a"`
			B string `json:"b"`
		}{A: 1, B: "x"}},
		{"nested named types", map[string]any{"k": []any{tInt(9), tStr("v")}}},
		{"kitchen sink struct", gapKitchen{
			S: "v", I: -1, I8: 2, U: 3, U16: 4, F32: 0.5, F64: 1.5, B: true,
			Ptr: &five, NilPtr: nil,
			By: []byte{9, 9}, NilBy: nil,
			Sl: []int{7}, NilSl: nil,
			MSS:  map[string]string{"k": "v"},
			MSI:  map[string]int{"k": 1},
			MS64: map[string]int64{"k": 2},
			MSF:  map[string]float64{"k": 3.5},
			MSB:  map[string]bool{"k": true},
			N:    gapInner{X: 8},
			Opt:  "present",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, stdErr := json.Marshal(tc.value)
			enc := borrowEncoder(t)
			defer returnEncoder(enc)
			err := enc.EncodeValue(tc.value)
			if (err == nil) != (stdErr == nil) {
				t.Fatalf("error mismatch: fast=%v stdlib=%v", err, stdErr)
			}
			if err != nil {
				return
			}
			if got := string(enc.Bytes()); got != string(want) {
				t.Errorf("fast=%s want(stdlib)=%s", got, want)
			}
		})
	}

	// nil pointer encodes as null.
	enc := borrowEncoder(t)
	defer returnEncoder(enc)
	var nilPtr tIntPtr
	if err := enc.EncodeValue(nilPtr); err != nil {
		t.Fatalf("nil pointer: %v", err)
	}
	if got := string(enc.Bytes()); got != "null" {
		t.Errorf("nil pointer = %s, want null", got)
	}
}

// TestFastEncoder_FloatAndRawArms pins the non-finite rejection, sign and integer-float arms of EncodeFloat,
// the raw-literal validation of json.Number and json.RawMessage, and the Error surface of UnsupportedFloatError.
func TestFastEncoder_FloatAndRawArms(t *testing.T) {
	newEnc := func() *FastEncoder { return &FastEncoder{buf: make([]byte, 0, 256)} }

	t.Run("floatSignAndRejectArms", func(t *testing.T) {
		cases := []struct {
			name   string
			n      float64
			bits   int
			want   string
			wantEr bool
		}{
			{"positiveZero", 0, 64, "0", false},
			{"negativeZero", math.Copysign(0, -1), 64, "-0", false},
			{"negativeIntegerFloat", -42, 64, "-42", false},
			{"smallIntFloat", 7, 64, "7", false},
			{"float32PrecisionEdge", float64(float32(16777217)), 32, "16777216", false},
			{"nan", math.NaN(), 64, "", true},
			{"inf", math.Inf(1), 64, "", true},
			{"negInf", math.Inf(-1), 64, "", true},
		}
		for _, tt := range cases {
			e := newEnc()
			err := e.EncodeFloat(tt.n, tt.bits)
			if tt.wantEr {
				if err == nil {
					t.Errorf("%s: EncodeFloat(%v) = nil error, want unsupported", tt.name, tt.n)
				} else if !strings.Contains(err.Error(), "unsupported value") {
					t.Errorf("%s: error = %v, want unsupported-value message", tt.name, err)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s: EncodeFloat(%v): %v", tt.name, tt.n, err)
				continue
			}
			if got := string(e.Bytes()); got != tt.want {
				t.Errorf("%s: EncodeFloat(%v) = %q, want %q", tt.name, tt.n, got, tt.want)
			}
		}
	})

	t.Run("unsupportedFloatErrorMessage", func(t *testing.T) {
		err := errUnsupportedFloat(math.Inf(1), 64)
		if !strings.Contains(err.Error(), "+Inf") {
			t.Errorf("Error() = %q, want +Inf text", err.Error())
		}
	})

	t.Run("invalidJSONNumberRejected", func(t *testing.T) {
		e := newEnc()
		if err := e.EncodeValue(json.Number("1.2.3")); err == nil {
			t.Error("invalid json.Number accepted")
		}
	})

	t.Run("rawMessageArms", func(t *testing.T) {
		e := newEnc()
		if err := e.EncodeValue(json.RawMessage(`{"ok":1}`)); err != nil {
			t.Errorf("valid RawMessage: %v", err)
		}
		if err := e.EncodeValue(json.RawMessage(nil)); err != nil {
			t.Errorf("nil RawMessage: %v", err)
		}
		if err := e.EncodeValue(json.RawMessage(`{bad`)); err == nil {
			t.Error("invalid RawMessage accepted")
		}
		if err := e.EncodeValue(json.RawMessage{}); err == nil {
			t.Error("empty non-nil RawMessage accepted")
		}
	})

	t.Run("sliceArms", func(t *testing.T) {
		e := newEnc()
		if err := e.EncodeValue([]any(nil)); err != nil {
			t.Errorf("nil []any: %v", err)
		}
		e2 := newEnc()
		if err := e2.EncodeValue([]int(nil)); err != nil {
			t.Errorf("nil []int: %v", err)
		}
		// The pre-grow arms (>8 elements) and the error propagation of non-finite floats.
		big := make([]int, 20)
		for i := range big {
			big[i] = i
		}
		e3 := newEnc()
		e3.EncodeIntSlice(big)
		if got := string(e3.Bytes()); !strings.HasPrefix(got, "[0,1,2") || !strings.HasSuffix(got, ",19]") {
			t.Errorf("EncodeIntSlice big = %q", got)
		}

		bigF := make([]float64, 20)
		for i := range bigF {
			bigF[i] = float64(i)
		}
		e4 := newEnc()
		if err := e4.EncodeFloatSlice(bigF); err != nil {
			t.Errorf("EncodeFloatSlice big: %v", err)
		}
		if got := string(e4.Bytes()); !strings.HasPrefix(got, "[0,1,2") {
			t.Errorf("EncodeFloatSlice big = %q", got)
		}

		e5 := newEnc()
		if err := e5.EncodeFloatSlice([]float64{1, math.NaN()}); err == nil {
			t.Error("EncodeFloatSlice NaN accepted")
		}

		bigS := make([]string, 12)
		for i := range bigS {
			bigS[i] = "v"
		}
		e6 := newEnc()
		e6.EncodeStringSlice(bigS)
		if got := string(e6.Bytes()); !strings.HasPrefix(got, `["v","v"`) {
			t.Errorf("EncodeStringSlice big = %q", got)
		}

		bigAny := make([]any, 12)
		for i := range bigAny {
			bigAny[i] = i
		}
		e7 := newEnc()
		if err := e7.EncodeArray(bigAny); err != nil {
			t.Errorf("EncodeArray big: %v", err)
		}
		e8 := newEnc()
		if err := e8.EncodeArray([]any{1, math.Inf(-1)}); err == nil {
			t.Error("EncodeArray Inf element accepted")
		}
	})
}

// TestEncodeSortedMap_Tiers pins the sorted-output tiers of encodeSortedMap through EncodeMap:
// len<=1 direct range (no separator), the 8-key stack buffer, and the pooled large tier. The
// tiers replaced the SortedEntries iterator; key order (sorted, encoding/json-compatible) is
// the contract every tier must keep.
func TestEncodeSortedMap_Tiers(t *testing.T) {
	encodeKeys := func(m map[string]int) string {
		e := GetEncoder()
		defer PutEncoder(e)
		if err := e.EncodeMap(toAnyMap(m)); err != nil {
			t.Fatalf("EncodeMap: %v", err)
		}
		return string(e.Bytes())
	}

	t.Run("emptyAndSingle", func(t *testing.T) {
		if got := encodeKeys(map[string]int{}); got != "{}" {
			t.Errorf("empty map = %q, want {}", got)
		}
		if got := encodeKeys(map[string]int{"a": 1}); got != `{"a":1}` {
			t.Errorf("single key = %q, want {\"a\":1}", got)
		}
	})

	t.Run("stackTierSorted", func(t *testing.T) {
		got := encodeKeys(map[string]int{"b": 1, "a": 2})
		if got != `{"a":2,"b":1}` {
			t.Errorf("two keys = %q, want {\"a\":2,\"b\":1}", got)
		}
		if got := encodeKeys(map[string]int{"d": 1, "b": 2, "a": 3, "c": 4}); got != `{"a":3,"b":2,"c":4,"d":1}` {
			t.Errorf("four keys = %q", got)
		}
	})

	t.Run("largePooledSorted", func(t *testing.T) {
		m := make(map[string]int, 40)
		for i := range 40 {
			m[fmt.Sprintf("k%02d", 39-i)] = i
		}
		want := `{`
		for i := range 40 {
			if i > 0 {
				want += ","
			}
			want += fmt.Sprintf(`"k%02d":%d`, i, 39-i)
		}
		want += `}`
		if got := encodeKeys(m); got != want {
			t.Errorf("pooled tier = %q, want sorted k00..k39", got)
		}
	})
}

// toAnyMap widens map[string]int to map[string]any for EncodeMap.
func toAnyMap(m map[string]int) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// leafNode/leafNodePtr emit their JSON through methods (value / pointer receivers
// respectively), so stdlib encodes them as leaves without reflecting into fields.
type leafNode struct {
	Next *leafNode
	S    string
}

func (leafNode) MarshalJSON() ([]byte, error) { return []byte(`"leaf"`), nil }

type plainNode struct {
	Next *plainNode
	S    string
}

func buildChain[T any](n int, mk func() *T, setNext func(*T, *T)) *T {
	root := mk()
	cur := root
	for i := 1; i < n; i++ {
		nxt := mk()
		setNext(cur, nxt)
		cur = nxt
	}
	return root
}

// TestStdFallbackDepth_MarshalerLeafExemption pins the encode-shortcut exemption in the
// stdlib-fallback depth pre-walk: a type whose encoded form is a leaf (MarshalJSON /
// MarshalText — time.Time is the realistic case) must not be walked by field, so it passes
// at any remaining budget, and a deep chain of such nodes is never falsely rejected. The
// control arm confirms a NON-marshaler chain of the same depth is still bounded.
func TestStdFallbackDepth_MarshalerLeafExemption(t *testing.T) {
	if !stdFallbackDepthOK(time.Time{}, 0) {
		t.Fatal("time.Time must encode as a leaf regardless of the remaining budget")
	}

	// leafNode's MarshalJSON emits a bare string — stdlib never reflects into Next,
	// so a 500-node chain encodes shallow and must pass even with 5 levels of budget.
	leaf500 := buildChain(500, func() *leafNode { return &leafNode{} }, func(c, n *leafNode) { c.Next = n })
	if !stdFallbackDepthOK(leaf500, 5) {
		t.Fatal("marshaler-emitting chain must be exempt from the field walk")
	}

	// Control: a non-marshaler chain of the same shape is bounded (fails closed).
	plain10 := buildChain(10, func() *plainNode { return &plainNode{} }, func(c, n *plainNode) { c.Next = n })
	if stdFallbackDepthOK(plain10, 5) {
		t.Fatal("non-marshaler deep chain must still be bounded")
	}
}

// TestStdFallbackDepthWalk_PointerGuards pins the pointer-chain guards of the depth
// pre-walk: a self-cycle must terminate via the visited set (not hang, not overflow),
// a chain beyond stdFallbackMaxPointerHops must report bounded-false, and an interface
// wrapping the cycle must traverse identically.
func TestStdFallbackDepthWalk_PointerGuards(t *testing.T) {
	type node struct {
		Next *node
		V    int
	}

	t.Run("self cycle terminates via visited set", func(t *testing.T) {
		a := &node{V: 1}
		a.Next = a
		// True = the walk found the shared reference and stopped; the encode layer
		// reports the cycle — the WALK's contract is only "terminate".
		if !stdFallbackDepthWalk(reflect.ValueOf(a), 100, 0, nil) {
			t.Fatal("planted self-cycle walk did not terminate via the visited set")
		}
	})

	t.Run("chain beyond max pointer hops reports bounded", func(t *testing.T) {
		head := &node{V: 0}
		for range stdFallbackMaxPointerHops + 1 {
			head = &node{Next: head, V: 1}
		}
		if stdFallbackDepthWalk(reflect.ValueOf(head), 100, 0, nil) {
			t.Fatal("pointer chain beyond the hop cap walked to completion")
		}
	})

	t.Run("interface wrapped cycle traverses", func(t *testing.T) {
		a := &node{V: 1}
		a.Next = a
		var boxed any = a
		if !stdFallbackDepthWalk(reflect.ValueOf(boxed), 100, 0, nil) {
			t.Fatal("interface-wrapped cycle walk did not terminate")
		}
		var nilBoxed any
		if !stdFallbackDepthWalk(reflect.ValueOf(nilBoxed), 100, 0, nil) {
			t.Fatal("nil interface should be a leaf")
		}
	})
}
