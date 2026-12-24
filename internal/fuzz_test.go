package internal

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// ============================================================================
// FUZZ TESTS FOR SECURITY VALIDATION
// These tests verify that parsers handle malformed input without panicking
// ============================================================================

// FuzzIsValidJSONNumber tests IsValidJSONNumber with random input
func FuzzIsValidJSONNumber(f *testing.F) {
	// Seed corpus with valid and invalid numbers
	seeds := []string{
		"0",
		"42",
		"-42",
		"3.14",
		"-3.14",
		"0.0",
		"1e10",
		"1E10",
		"1e+10",
		"1e-10",
		"1.5e+10",
		"-1.5e-10",
		"",         // empty
		"-",        // just minus
		"01",       // leading zero
		".5",       // no integer part
		"1.",       // no decimal part
		"1e",       // no exponent
		"1e+",      // no exponent after sign
		"1e-",      // no exponent after sign
		"abc",      // not a number
		"12.34.56", // multiple decimals
		"++123",    // double plus
		"--123",    // double minus
		"1.2.3e4",  // invalid structure
		"9999999999999999999999999999999999999999", // very long number
	}

	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, input string) {
		// Should not panic for any input
		result := IsValidJSONNumber(input)
		_ = result // Just verify no panic
	})
}

// FuzzIsValidJSONPrimitive tests IsValidJSONPrimitive with random input
func FuzzIsValidJSONPrimitive(f *testing.F) {
	seeds := []string{
		"true",
		"false",
		"null",
		"42",
		"-3.14",
		"1e10",
		"True",
		"FALSE",
		"NULL",
		"",
		"undefined",
		"NaN",
		"Infinity",
	}

	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, input string) {
		// Should not panic for any input
		result := IsValidJSONPrimitive(input)
		_ = result
	})
}

// FuzzIsWordChar tests IsWordChar with all byte values
func FuzzIsWordChar(f *testing.F) {
	seeds := []byte{
		'a', 'Z', '0', '9', '_', '-', ' ', '!', '@', '#',
		0x00, 0x7F, 0x80, 0xFF,
	}

	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, input byte) {
		// Should not panic for any byte
		result := IsWordChar(input)
		_ = result
	})
}

// ============================================================================
// FUZZ TESTS FOR PATH PARSING
// ============================================================================

// FuzzParsePath tests ParsePath with random input
func FuzzParsePath(f *testing.F) {
	seeds := []string{
		"name",
		"user.name",
		"users[0]",
		"data{key}",
		"arr[1:5:2]",
		"users[0].name",
		"data{key}.sub",
		"a.b.c.d.e",
		"arr[0][1][2]",
		"",                   // empty
		".",                  // just dot
		"..",                 // double dot
		"[]",                 // empty brackets
		"{}",                 // empty braces
		"[invalid]",          // invalid index
		"{invalid",           // unclosed brace
		"user[]",             // empty index
		"a[b]c",              // mixed
		"/json/pointer/path", // JSON pointer style
		"中文.路径",              // Unicode
	}

	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, input string) {
		// Should not panic for any input
		segments, err := ParsePath(input)
		if err != nil {
			return // Error is acceptable for invalid paths
		}
		_ = segments
	})
}
func FuzzIsComplexPath(f *testing.F) {
	seeds := []string{
		"name",
		"user.name",
		"user[0]",
		"data{key}",
		"slice[1:5]",
		"a:b",
		"",
		"{}[]:",
	}

	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, input string) {
		result := IsComplexPath(input)
		_ = result
	})
}

// ============================================================================
// FUZZ TESTS FOR ARRAY UTILITIES
// ============================================================================

// FuzzNormalizeIndex tests NormalizeIndex
func FuzzNormalizeIndex(f *testing.F) {
	seeds := []struct {
		index  int
		length int
	}{
		{0, 5},
		{2, 5},
		{4, 5},
		{-1, 5},
		{-5, 5},
		{10, 5},
		{-10, 5},
		{0, 0},
	}

	for _, seed := range seeds {
		f.Add(seed.index, seed.length)
	}

	f.Fuzz(func(t *testing.T, index, length int) {
		// Prevent negative length
		if length < 0 {
			return
		}
		result := NormalizeIndex(index, length)
		_ = result
	})
}

// ============================================================================
// FUZZ TESTS FOR DATA OPERATIONS
// ============================================================================

// ============================================================================
// BENCHMARKS FOR FUZZ TARGETS
// ============================================================================

func BenchmarkIsValidJSONNumber_Valid(b *testing.B) {
	input := "123.456e789"
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		IsValidJSONNumber(input)
	}
}

func BenchmarkIsValidJSONNumber_Invalid(b *testing.B) {
	input := "not-a-number"
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		IsValidJSONNumber(input)
	}
}

func BenchmarkParsePath_Simple(b *testing.B) {
	input := "user.name.email"
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ParsePath(input)
	}
}

func BenchmarkParsePath_Complex(b *testing.B) {
	input := "users[0].posts{title}.comments[1:5:2]"
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ParsePath(input)
	}
}

// FuzzFastLineParity pins FastLineParser's one-directional stdlib contract:
// every line the parser accepts must decode to exactly what
// json.Unmarshal(line, &any) produces; bails carry no constraint (the caller
// falls back to stdlib). Seeds cover the documented parity edges — escapes,
// surrogate pairs, number ranges, whitespace, trailing junk — so any future
// stdlib semantic drift surfaces here first.
func FuzzFastLineParity(f *testing.F) {
	seeds := []string{
		`{}`, `[]`, `null`, `true`, `false`, `0`, `-0`, `1`, `-1`,
		`{"a":1,"b":[1,2,{"c":"d"}]}`,
		`"plain"`, `"esc \" \ \/ \b \f \n \r \t"`,
		`"\u0041"`, `"\u0000"`, `"\ud800\udc00"`, `"\ud83d\ude00"`,
		`"\ud800"`, `"\udc00"`, `"\ud800\ud8ff"`, `"\ud800A"`,
		`"\uZZZZ"`, `"\u00"`, `"bad \q"`, `"unterminated`,
		`12.75`, `1e999`, `1e-999`, `9223372036854775807`, `-9223372036854775808`,
		`12345678901234567890`, `01`, `1.`, `1e`, `-`, `+1`,
		`  42  `, `{"a":1} x`, `{`, `[1,]`, `{"a":"x","a":"y"}`,
		"\"a\x01b\"", "\"\xff\xfe\"",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, line []byte) {
		got, ok := NewFastLineParser().ParseLineAny(line)
		if !ok {
			return // bail: caller re-decodes with stdlib; nothing to assert
		}
		var want any
		if err := json.Unmarshal(line, &want); err != nil {
			t.Fatalf("parser accepted a line stdlib rejects: %q (stdlib: %v)", line, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("parity mismatch for %q:\n got %#v\nwant %#v", line, got, want)
		}
	})
}

// FuzzPathValidateParseAgreement is the fuzz twin of TestPathValidateParseAgreement
// (path_test.go): validator acceptance must never contradict parser acceptance.
func FuzzPathValidateParseAgreement(f *testing.F) {
	seeds := []string{
		"a", "a.b", "a[0]", "a[1:2]", "a[*]", "obj{x}", "obj{x,y}",
		"/a/b", `a\.b`, `a\[0]`, `a\{b\}`, "a]b", "a[0]b", "obj{}", "obj{",
		"a[1:3:0]", "a[1:2:3:4]", "//", "a..b", "", " ", "\\",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, path string) {
		if strings.Contains(path, "\x00") {
			t.Skip() // NUL is rejected before grammar by the security layer
		}
		vErr := ValidatePath(path)
		_, pErr := ParsePath(path)
		if vErr == nil && pErr != nil {
			t.Errorf("validator accepted but parser rejected %q: %v", path, pErr)
		}
	})
}

// FuzzFastLinePreserveParity pins the number-preserving variant's
// one-directional stdlib contract (SP-001): every line the parser accepts must
// decode to exactly what a UseNumber decoder produces — numbers kept as
// verbatim literals, no float conversion, no range check (1e999 stays a valid
// literal where the float64 mode above bails). The production leaf wraps the
// same literal into the root package's Number type; this test uses
// encoding/json.Number so DeepEqual compares against the stdlib reference
// directly. Bails carry no constraint — callers fall back to the stdlib
// preserve decode, whose verdict and error text are unchanged.
func FuzzFastLinePreserveParity(f *testing.F) {
	seeds := []string{
		`{}`, `[]`, `null`, `true`, `false`, `0`, `-0`, `1`, `-1`,
		`{"a":1,"b":[1,2,{"c":"d"}]}`,
		`12.75`, `1e999`, `1e-999`, `9223372036854775807`, `-9223372036854775808`,
		`12345678901234567890`, `1.10`, `1e3`, `2.5E+3`, `123456789012345678901234567890.5`,
		`01`, `1.`, `1e`, `-`, `+1`, `  42  `, `{"a":1} x`, `{`, `[1,]`,
		`{"score":12.75,"id":7,"tags":["a","b"],"active":true}`,
		`{"a":1,"a":2}`,
		`"plain"`, `"\ud800\udc00"`, `"\uZZZZ"`, `"unterminated`,
		"\"\xff\xfe\"", "\"a\x01b\"",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, line []byte) {
		got, ok := NewFastLineParser().ParseLineAnyPreserving(line, func(lit []byte) any {
			return json.Number(string(lit))
		})
		if !ok {
			return // bail: caller re-decodes with the stdlib preserve path
		}
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.UseNumber()
		var want any
		if err := dec.Decode(&want); err != nil {
			t.Fatalf("parser accepted a line stdlib rejects: %q (stdlib: %v)", line, err)
		}
		// Trailing-content parity: the stdlib reference rejects it via the
		// Token probe; the parser must therefore never have accepted.
		if _, err := dec.Token(); err == nil {
			t.Fatalf("parser accepted trailing content stdlib rejects: %q", line)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("preserve parity mismatch for %q:\n got %#v\nwant %#v", line, got, want)
		}
	})
}
