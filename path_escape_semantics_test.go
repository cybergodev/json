package json

import (
	"strings"
	"testing"
)

// Byte-exact regression tests for the documented path escape model:
// an escaped special char (\[ \] \{ \} \. \\) is DATA; an unescaped dot
// outside brackets/braces still splits segments. These pin the smartSplitPath
// escape-accounting fix (AD-002 C#1): `a\[0].a` must resolve as keys
// "a[0]" + "a", not the single literal key "a[0].a".
//
// Paths are built from explicit byte slices — escape sequences must never be spelled literally
// in source (they are mangled by tooling in transit).
func TestPathEscapeBracketDoesNotSwallowDot(t *testing.T) {
	// a\[0].a
	p := string([]byte{97, 92, 91, 48, 93, 46, 97})

	doc := `{"a[0]":{"a":"SEG"},"a[0].a":"FLAT"}`
	got, err := Get(doc, p)
	if err != nil {
		t.Fatalf("Get(%q) err=%v, want nil", p, err)
	}
	if got != "SEG" {
		t.Fatalf("Get(%q) = %v, want %q (keys a[0] + a)", p, got, "SEG")
	}

	out, err := Set(`{}`, p, "W", DefaultConfig())
	if err != nil {
		t.Fatalf("Set(%q) err=%v, want nil", p, err)
	}
	want := `{"a[0]":{"a":"W"}}`
	if out != want {
		t.Fatalf("Set(%q) = %s, want %s", p, out, want)
	}
}

func TestPathEscapeBraceDoesNotSwallowDot(t *testing.T) {
	// a\{b}.c — the escaped \{ exempts the stray '}' (data), and the dot splits.
	p := string([]byte{97, 92, 123, 98, 125, 46, 99})

	out, err := Set(`{}`, p, "W", DefaultConfig())
	if err != nil {
		t.Fatalf("Set(%q) err=%v, want nil (validator must accept escaped brace)", p, err)
	}
	want := `{"a{b}":{"c":"W"}}`
	if out != want {
		t.Fatalf("Set(%q) = %s, want %s", p, out, want)
	}

	got, err := Get(want, p)
	if err != nil || got != "W" {
		t.Fatalf("Get(%q) = %v err=%v, want %q", p, got, err, "W")
	}
}

func TestPathEscapeFullyEscapedBrace(t *testing.T) {
	// a\{b\} — both braces escaped: single literal key "a{b}" (existing contract).
	p := string([]byte{97, 92, 123, 98, 92, 125})

	got, err := Get(`{"a{b}":"V"}`, p)
	if err != nil || got != "V" {
		t.Fatalf("Get(%q) = %v err=%v, want %q", p, got, err, "V")
	}
}

func TestPathEscapeDotControlUnchanged(t *testing.T) {
	// a\.b — escaped dot stays one literal key (documented baseline, unchanged).
	p := string([]byte{97, 92, 46, 98})

	got, err := Get(`{"a.b":"V"}`, p)
	if err != nil || got != "V" {
		t.Fatalf("Get(%q) = %v err=%v, want %q", p, got, err, "V")
	}
}

func TestPathEscapeMixedDotAndBracket(t *testing.T) {
	// a\.b\[0].c — escaped dot and escaped bracket are data; the plain dot splits.
	p := string([]byte{97, 92, 46, 98, 92, 91, 48, 93, 46, 99})

	out, err := Set(`{}`, p, "W", DefaultConfig())
	if err != nil {
		t.Fatalf("Set(%q) err=%v, want nil", p, err)
	}
	want := `{"a.b[0]":{"c":"W"}}`
	if out != want {
		t.Fatalf("Set(%q) = %s, want %s", p, out, want)
	}
}

func TestPathEscapeBracketsWithinRealArrayUnchanged(t *testing.T) {
	// Plain (unescaped) syntax must be byte-identical to the pre-fix engine.
	got, err := Get(`{"items":[{"n":1},{"n":2}]}`, "items[*].n")
	if err != nil {
		t.Fatalf("Get wildcard err=%v", err)
	}
	if got == nil {
		t.Fatalf("Get wildcard = nil")
	}
	if s, ok := got.([]any); !ok || len(s) != 2 {
		t.Fatalf("Get wildcard = %#v, want 2 elements", got)
	}

	out, err := Set(`{"users":{"alice":1}}`, "users.bob", 2, DefaultConfig())
	if err != nil || out != `{"users":{"alice":1,"bob":2}}` {
		t.Fatalf("Set plain = %s err=%v", out, err)
	}
	_ = strings.TrimSpace
}

// TestPathEscapeAdditionalShapes pins the AD-002 recheck follow-ups.
func TestPathEscapeAdditionalShapes(t *testing.T) {
	// Both brackets escaped + tail: keys "a[0]" + "b".
	p := string([]byte{97, 92, 91, 48, 92, 93, 46, 98}) // a\[0\].b
	got, err := Get(`{"a[0]":{"b":"SEG"},"a[0].b":"FLAT"}`, p)
	if err != nil || got != "SEG" {
		t.Fatalf("Get(%q) = %q err=%v, want SEG", p, got, err)
	}

	// Escaped open bracket + escaped-dot tail — previously validator-rejected
	// ("missing closing ']'"); the documented model accepts it: keys "a[" + "b".
	p2 := string([]byte{97, 92, 91, 46, 98}) // a\[.b
	out, err := Set(`{}`, p2, "W", DefaultConfig())
	if err != nil {
		t.Fatalf("Set(%q) err=%v, want nil (validator must accept)", p2, err)
	}
	if out != `{"a[":{"b":"W"}}` {
		t.Fatalf("Set(%q) = %s, want {\"a[\":{\"b\":\"W\"}}", p2, out)
	}

	// Escaped brace without closer: single literal key "a{b".
	p3 := string([]byte{97, 92, 123, 98}) // a\{b
	got3, err3 := Get(`{"a{b":"V"}`, p3)
	if err3 != nil || got3 != "V" {
		t.Fatalf("Get(%q) = %q err=%v, want V", p3, got3, err3)
	}
}

// TestMutationContractGuards pins the AD-002 explicit-rejection fixes: paths
// whose write/delete semantics were previously silently dropped now error,
// and the legitimate forms keep working.
func TestMutationContractGuards(t *testing.T) {
	// Multi-field extraction + trailing segment: previously deleted a/b and ignored .c
	// while reporting success — now an explicit error.
	if _, err := Delete(`{"items":[{"a":1,"b":2,"c":3}]}`, `items{a,b}.c`); err == nil {
		t.Fatal("Delete items{a,b}.c must error (trailing segment), got nil")
	}
	if _, err := Set(`{"items":[{"a":1,"b":2}]}`, `items{a,b}.c`, map[string]any{"a": 9}); err == nil {
		t.Fatal("Set items{a,b}.c must error (trailing segment), got nil")
	}
	// No-tail form keeps working.
	out, err := Delete(`{"items":[{"a":1,"b":2,"c":3}]}`, `items{a,b}`)
	if err != nil || out != `{"items":[{"c":3}]}` {
		t.Fatalf("Delete items{a,b} = %s err=%v, want {\"items\":[{\"c\":3}]}", out, err)
	}

	// Colon in a key name keeps the precise delete-missing→error contract.
	if _, err := Delete(`{"other":1}`, `ns:key[0]`); err == nil {
		t.Fatal("Delete ns:key[0] (missing) must error, got nil")
	}

	// JSON Pointer "+N" segment is a property key (RFC 6901 indices are unsigned) — mid-path
	// container synthesis must build a map, not fail.
	out2, err2 := Set(`{}`, `/a/+5/x`, "v", DefaultConfig())
	if err2 != nil || out2 != `{"a":{"+5":{"x":"v"}}}` {
		t.Fatalf("Set /a/+5/x = %s err=%v", out2, err2)
	}

	// Wildcard needs an existing container: synthesis used to yield an empty
	// map, drop the value, and report success.
	if _, err := Set(`{}`, `a.b[*]`, 7, DefaultConfig()); err == nil {
		t.Fatal("Set a.b[*] on missing b must error, got nil")
	}
	// Existing non-empty target: unchanged.
	out3, err3 := Set(`{"a":{"b":[1,2]}}`, `a.b[*]`, 9, DefaultConfig())
	if err3 != nil || out3 != `{"a":{"b":[9,9]}}` {
		t.Fatalf("Set a.b[*] existing = %s err=%v", out3, err3)
	}
	// Append + CreatePaths: unchanged.
	out4, err4 := Set(`{}`, `x.y[+]`, 5, DefaultConfig())
	if err4 != nil || out4 != `{"x":{"y":[5]}}` {
		t.Fatalf("Set x.y[+] = %s err=%v", out4, err4)
	}
}

// TestMutationOutputHTMLEscape pins the AD-002 behavior fix: mutation output
// honors the effective EscapeHTML option with encode-funnel parity.
func TestMutationOutputHTMLEscape(t *testing.T) {
	bs := string(byte(92))
	doc := `{"a":"` + bs + `u003cb` + bs + `u003e"}` // {"a":"<b>"}

	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	// Default (EscapeHTML=true): pre-escaped content stays escaped, matching Encode.
	out, err := p.Set(doc, "c", 1)
	if err != nil {
		t.Fatalf("Set err=%v", err)
	}
	want := `{"a":"` + bs + `u003cb` + bs + `u003e","c":1}`
	if out != want {
		t.Fatalf("Set default = %s, want %s", out, want)
	}

	// New value containing HTML is escaped too.
	out2, _ := p.Set(`{}`, "k", "<b>&", DefaultConfig())
	want2 := `{"k":"` + bs + `u003cb` + bs + `u003e` + bs + `u0026"}`
	if out2 != want2 {
		t.Fatalf("Set new HTML value = %s, want %s", out2, want2)
	}

	// Opt-out: raw output.
	cfg := DefaultConfig()
	cfg.EscapeHTML = false
	out3, err3 := p.Set(doc, "c", 1, cfg)
	if err3 != nil {
		t.Fatalf("Set(EscapeHTML=false) err=%v", err3)
	}
	if out3 != `{"a":"<b>","c":1}` {
		t.Fatalf("Set no-escape = %s, want raw <b>", out3)
	}

	// Delete shares the contract (existing path so the mutation actually runs).
	out4, err4 := p.Delete(`{"a":"<b>&","n":1}`, "n")
	if err4 != nil {
		t.Fatalf("Delete err=%v", err4)
	}
	want4 := `{"a":"` + bs + `u003cb` + bs + `u003e` + bs + `u0026"}`
	if out4 != want4 {
		t.Fatalf("Delete default = %s, want %s", out4, want4)
	}
}

// TestDeleteSimplePropertyFastPathHTMLEscape pins the SP-001 contract alignment on Delete's
// simple-property fast path (requires a cache-disabled processor to reach it): mutation output
// honors EscapeHTML=true there too — it previously emitted raw <>&, the one mutation path
// the AD-002 escape contract missed.
func TestDeleteSimplePropertyFastPathHTMLEscape(t *testing.T) {
	bs := string(byte(92))
	cfg := DefaultConfig()
	cfg.EnableCache = false // fast-path gate: !EnableCache && len(cfg)==0
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	out, err := p.Delete(`{"a":"<b>&","n":1}`, "n")
	if err != nil {
		t.Fatalf("Delete err=%v", err)
	}
	want := `{"a":"` + bs + `u003cb` + bs + `u003e` + bs + `u0026"}`
	if out != want {
		t.Fatalf("Delete fast path = %s, want escaped %s", out, want)
	}
}
