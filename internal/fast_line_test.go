package internal

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
)

// checkFastLineParity asserts the parser's one-directional contract: every
// line it accepts must decode to exactly what json.Unmarshal produces, and
// every line stdlib rejects must be a bail. Bails on lines stdlib accepts are
// permitted (conservative fallback), never on lines stdlib rejects.
func checkFastLineParity(t *testing.T, line []byte) (any, bool) {
	t.Helper()
	got, ok := NewFastLineParser().ParseLineAny(line)
	var want any
	werr := json.Unmarshal(line, &want)
	if !ok {
		return nil, false
	}
	if werr != nil {
		t.Fatalf("parser accepted a line stdlib rejects: %q (stdlib: %v)", line, werr)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parity mismatch for %q:\n got %#v\nwant %#v", line, got, want)
	}
	return got, true
}

func TestFastLineParity_Accepted(t *testing.T) {
	cases := []struct {
		line string
		want any
	}{
		{`{}`, map[string]any{}},
		{`[]`, []any{}},
		{`{"a":1}`, map[string]any{"a": float64(1)}},
		{` [ ] `, []any{}},
		{"\t\n {\"k\" \t:\r true}  ", map[string]any{"k": true}},
		{`[1,2,3]`, []any{float64(1), float64(2), float64(3)}},
		{`{"a":{"b":[1,{"c":null}]}}`, map[string]any{"a": map[string]any{"b": []any{float64(1), map[string]any{"c": nil}}}}},
		{`"plain"`, "plain"},
		{`"esc \" \\ \/ \b \f \n \r \t end"`, "esc \" \\ / \b \f \n \r \t end"},
		{`"A"`, "A"},
		{`""`, ""},
		{`{"a":"x","a":"y"}`, map[string]any{"a": "y"}}, // duplicate keys: last wins
		{`{"":1}`, map[string]any{"": float64(1)}},
		{`{"café":1}`, map[string]any{"café": float64(1)}},
		{`{"caf\u00e9":1}`, map[string]any{"café": float64(1)}},
		{`{"k":"caf\u00e9 raw"}`, map[string]any{"k": "café raw"}},
		{`"𐀀"`, "𐀀"},
		{`"\ud800\udc00"`, "𐀀"},
		{`"\ud83d\ude00"`, "😀"},
		{`"\ud800"`, "\ufffd"},
		{`"\udc00"`, "\ufffd"},
		{`"\ud800\ud8ff"`, "\ufffd\ufffd"},
		{`"\ud800A"`, "\ufffdA"},
	}
	for _, tc := range cases {
		got, ok := checkFastLineParity(t, []byte(tc.line))
		if !ok {
			t.Errorf("bailed on accepted-shape line %q", tc.line)
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("value mismatch for %q:\n got %#v\nwant %#v", tc.line, got, tc.want)
		}
	}
	// NUL via escape (content byte 0x00 is legal through \u0000 only).
	got, ok := checkFastLineParity(t, []byte(`"\u0000"`))
	if !ok || got != "\x00" {
		t.Errorf(`"\u0000": got %#v ok=%v, want "\x00"`, got, ok)
	}
}

func TestFastLineParity_Bailed(t *testing.T) {
	// Every line here must bail (ok=false). Most are stdlib rejects, a few
	// are stdlib-accepts-but-outside-the-fast-grammar — both are fine; the
	// caller falls back to stdlib either way.
	cases := []string{
		``, ` `, "\t\n", // empty / ws-only: stdlib "unexpected end"
		`42 x`,      // trailing junk
		`{"a":1} x`, // trailing junk after object
		`01`, `-01`, // leading zeros (stdlib errors)
		`1.`,                 // bare fraction point
		`1e`, `1e+`, `1e999`, // exponent gaps + range overflow (stdlib errors, we bail)
		`-`, `+1`, // bare sign / JSON-illegal plus
		`{`, `[`, `{,}`, `{"a"}`, `{"a":}`, `{"a":1,}`, `[1,]`, `[,1]`, `[1 2]`,
		`tru`, `truE`, `nul`, `fals`, // partial literals
		`"\uZZZZ"`, `"\u00"`, `"\u00g0"`, // bad hex
		`"bad \q"`, `"unterminated`, `"\`, // invalid escape / unterminated
		"\"a\x01b\"",    // raw control char
		"\"\xff\xfe\"",  // invalid UTF-8 raw bytes (stdlib coerces; we bail)
		"\"ca\xc3(fé\"", // invalid UTF-8 mid-string
	}
	for _, line := range cases {
		if _, ok := NewFastLineParser().ParseLineAny([]byte(line)); ok {
			t.Errorf("did not bail on %q", line)
		}
	}
}

func TestFastLineNumbers(t *testing.T) {
	cases := []struct {
		line    string
		want    float64
		signbit bool
	}{
		{`0`, 0, false},
		{`-0`, 0, true}, // negative zero via ParseFloat parity
		{`12.75`, 12.75, false},
		{`0.5`, 0.5, false},
		{`0e5`, 0, false},
		{`1.0E+2`, 100, false},
		{`1e-999`, 0, false}, // underflow: ParseFloat returns (0, nil), stdlib accepts
		{`-2.5e-3`, -0.0025, true},
		{`9223372036854775807`, 9223372036854775807, false},
		{`-9223372036854775808`, -9223372036854775808, true},
		{`9223372036854775808`, 9223372036854775808, false},   // MaxInt64+1 → ParseFloat path
		{`12345678901234567890`, 12345678901234567890, false}, // 20 digits → ParseFloat path
		{`-99999999999999999999`, -99999999999999999999, true},
	}
	for _, tc := range cases {
		got, ok := checkFastLineParity(t, []byte(tc.line))
		if !ok {
			t.Errorf("bailed on number %q", tc.line)
			continue
		}
		f := got.(float64)
		if f != tc.want || math.Signbit(f) != tc.signbit {
			t.Errorf("number %q: got %v (signbit=%v), want %v (signbit=%v)", tc.line, f, math.Signbit(f), tc.want, tc.signbit)
		}
	}
}

func TestFastLineDepthCap(t *testing.T) {
	deep := strings.Repeat("[", 501) + "1" + strings.Repeat("]", 501)
	if _, ok := NewFastLineParser().ParseLineAny([]byte(deep)); ok {
		t.Error("did not bail at depth 501")
	}
	shallow := strings.Repeat("[", 200) + "1" + strings.Repeat("]", 200)
	if _, ok := NewFastLineParser().ParseLineAny([]byte(shallow)); !ok {
		t.Error("bailed at depth 200 (should be accepted)")
	}
}

func TestFastLineKeyCache(t *testing.T) {
	// Repeated keys across lines hit the cache: same parser, second parse of
	// the same shape must reuse cached key strings.
	p := NewFastLineParser()
	line := []byte(`{"name":"a","score":1,"tags":["x"],"active":true}`)
	if _, ok := p.ParseLineAny(line); !ok {
		t.Fatal("first parse bailed")
	}
	first := len(p.keyCache)
	if first == 0 {
		t.Fatal("key cache empty after first parse")
	}
	if _, ok := p.ParseLineAny(line); !ok {
		t.Fatal("second parse bailed")
	}
	if got := len(p.keyCache); got != first {
		t.Errorf("cache grew on identical second parse: %d -> %d", first, got)
	}

	// Cap: 5000 unique keys → cache stops at 4096, values still correct.
	var sb strings.Builder
	sb.WriteByte('{')
	for i := 0; i < 5000; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(`"k`)
		sb.WriteString(itoaFastLine(i))
		sb.WriteString(`":`)
		sb.WriteString(itoaFastLine(i))
	}
	sb.WriteByte('}')
	p2 := NewFastLineParser()
	v, ok := p2.ParseLineAny([]byte(sb.String()))
	if !ok {
		t.Fatal("bailed on capped-cache object")
	}
	m := v.(map[string]any)
	if len(m) != 5000 {
		t.Fatalf("decoded %d keys, want 5000", len(m))
	}
	if m["k4999"] != float64(4999) {
		t.Errorf("value past cache cap wrong: %v", m["k4999"])
	}
	if len(p2.keyCache) != fastLineKeyCacheMax {
		t.Errorf("cache size %d, want capped at %d", len(p2.keyCache), fastLineKeyCacheMax)
	}

	// Long keys (> 64B) decode but are not cached.
	long := strings.Repeat("L", 65)
	line2 := []byte(`{"` + long + `":1}`)
	p3 := NewFastLineParser()
	if _, ok := p3.ParseLineAny(line2); !ok {
		t.Fatal("bailed on long-key object")
	}
	if len(p3.keyCache) != 0 {
		t.Errorf("long key cached: %d entries", len(p3.keyCache))
	}
}

// itoaFastLine avoids fmt in these tests' hot loops.
func itoaFastLine(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// TestFastLineAliasingCanary pins the never-alias-the-input contract: serial
// JSONL paths pass scanner.Bytes() whose buffer is reused per Scan, so every
// string/slice in a parsed value must be freshly allocated.
func TestFastLineAliasingCanary(t *testing.T) {
	line := []byte(`{"name":"hello","esc":"he\u006clo","tags":["x","y"],"score":1.5}`)
	v, ok := NewFastLineParser().ParseLineAny(line)
	if !ok {
		t.Fatal("bailed")
	}
	// Trash the input buffer the way the next Scan would.
	for i := range line {
		line[i] = 'x'
	}
	m := v.(map[string]any)
	if m["name"] != "hello" || m["esc"] != "hello" {
		t.Errorf("string values aliased the input buffer: %v", m)
	}
	tags := m["tags"].([]any)
	if tags[0] != "x" || tags[1] != "y" {
		t.Errorf("nested strings aliased the input buffer: %v", tags)
	}
	if m["score"] != float64(1.5) {
		t.Errorf("number corrupted: %v", m["score"])
	}
}
