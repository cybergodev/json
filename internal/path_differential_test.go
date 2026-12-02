package internal

import (
	"strings"
	"testing"
)

// AD-002 P2 (tokenizer convergence, invariant form): the escape model and
// grammar acceptance of the path layer previously lived in FOUR independent
// implementations (smartSplitPath, the segment parsers, ValidatePath,
// validateArrayIndexContent) that drifted apart — the CR2/P0 and MJ-P1/P2/P3
// defect classes all came from validator-accepts-parser-rejects windows.
// Rather than rewriting the parser around one tokenizer (available as a
// future option), this suite machine-checks the invariant that matters:
//
//	ValidatePath(path) == nil  MUST imply  ParsePath(path) succeeds.
//
// Any future grammar change that reopens the window fails here first. The
// reverse direction (parser accepts, validator rejects — M13's stricter
// stray-']' policy) is deliberately allowed.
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
