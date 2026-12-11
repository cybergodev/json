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

// ============================================================================
// FIX-001 boundary tests: previously uncovered error branches and edge cases.
// Each test targets functions that coverage showed at <80%.
// ============================================================================

// Test_validateJSONInputEssential_Boundaries covers every failure branch
// of validateJSONInputEssential via a validator with tiny limits: size limit, empty input,
// nesting depth, and per-container counts.
func Test_validateJSONInputEssential_Boundaries(t *testing.T) {
	sv := newSecurityValidator(32, 100, 5, false, false, false, nil, 3, 3)
	defer sv.Close()

	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{"valid compact object", `{"a":1,"b":2}`, false},
		{"size limit exceeded", `{"padding":"0123456789012345678901234567890"}`, true},
		{"empty input", ``, true},
		{"nesting within limit", `[[[[[1]]]]]`, false},
		{"nesting exceeds limit", `[[[[[[1]]]]]]`, true},
		{"object keys within limit", `{"a":1,"b":2,"c":3}`, false},
		{"object keys exceed limit", `{"a":1,"b":2,"c":3,"d":4}`, true},
		{"array elements within limit", `[1,2,3]`, false},
		{"array elements exceed limit", `[1,2,3,4]`, true},
		{"brackets inside strings are not containers", `{"k":"[[[[[[[[[[[[[["}`, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := sv.validateJSONInputEssential(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateJSONInputEssential(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}
		})
	}
}

// TestValidateNumber_Boundaries drives validateNumber through ValidateSchema
// across each range constraint, then directly across every numeric Go kind
// (ValidateSchema only ever sees float64 after JSON parsing).
func TestValidateNumber_Boundaries(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}

	min, max, multipleOf := 5.0, 10.0, 2.5
	exclusive := true
	build := func(mutate func(s *Schema)) *Schema {
		s := NewSchemaWithConfig(SchemaConfig{
			Type:             "number",
			Minimum:          &min,
			Maximum:          &max,
			MultipleOf:       &multipleOf,
			ExclusiveMinimum: &exclusive,
			ExclusiveMaximum: &exclusive,
		})
		if mutate != nil {
			mutate(s)
		}
		return s
	}

	tests := []struct {
		name     string
		schema   *Schema
		value    string
		wantErrs int
	}{
		{"in range and multiple", build(func(s *Schema) { s.ExclusiveMinimum = false; s.ExclusiveMaximum = false }), `7.5`, 0},
		{"below minimum", build(nil), `2.5`, 1},
		{"above maximum", build(nil), `12.5`, 1},
		{"not a multiple", build(func(s *Schema) { s.ExclusiveMinimum = false; s.ExclusiveMaximum = false }), `6`, 1},
		{"at inclusive minimum", build(func(s *Schema) { s.ExclusiveMinimum = false; s.ExclusiveMaximum = false }), `5`, 0},
		{"exclusive minimum rejects boundary", build(nil), `5`, 1},
		{"exclusive minimum accepts above", build(nil), `7.5`, 0},
		{"exclusive maximum rejects boundary", build(nil), `10`, 1},
		{"exclusive maximum accepts below", build(nil), `7.5`, 0},
		{"non-number value fails the type check", build(nil), `"text"`, 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs, err := p.ValidateSchema(tt.value, tt.schema)
			if err != nil {
				t.Fatalf("ValidateSchema failed: %v", err)
			}
			if len(errs) != tt.wantErrs {
				t.Errorf("ValidateSchema(%s) returned %d errors (%v), want %d", tt.value, len(errs), errs, tt.wantErrs)
			}
		})
	}

	// Every numeric kind must reach the range check (a skipped kind would
	// silently skip its constraints for that type). A minimum-only schema
	// keeps the expected error count at exactly one.
	direct := NewSchemaWithConfig(SchemaConfig{Type: "number", Minimum: &min})
	for _, value := range []any{
		int(2), int8(2), int16(2), int32(2), int64(2),
		uint(2), uint8(2), uint16(2), uint32(2), uint64(2),
		float32(2.5), float64(2.5),
	} {
		var errs []ValidationError
		p.validateNumber(value, direct, "num", &errs)
		if len(errs) != 1 {
			t.Errorf("validateNumber(%T): got %d errors (%v), want 1 minimum violation", value, len(errs), errs)
		}
	}
	var errs []ValidationError
	p.validateNumber("not a number", direct, "num", &errs)
	if len(errs) != 0 {
		t.Errorf("validateNumber(string) should be a no-op, got %v", errs)
	}
}

// TestValidateEmailFormat_Boundaries covers each rejection branch of validateEmailFormat
// through ValidateSchema with Format "email".
func TestValidateEmailFormat_Boundaries(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	emailSchema := NewSchemaWithConfig(SchemaConfig{Type: "string", Format: "email"})
	schema := NewSchemaWithConfig(SchemaConfig{
		Type:       "object",
		Properties: map[string]*Schema{"email": emailSchema},
	})

	tests := []struct {
		name    string
		email   string
		wantErr bool
	}{
		{"valid email", "user@example.com", false},
		{"exceeds 254 char limit", strings.Repeat("u", 250) + "@e.com", true},
		{"missing at", "user.example.com", true},
		{"empty local part", "@example.com", true},
		{"empty domain", "user@", true},
		{"local part exceeds 64 chars", strings.Repeat("u", 65) + "@example.com", true},
		{"consecutive dots in local part", "us..er@example.com", true},
		{"local part ends with dot", "user.@example.com", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc, err := json.Marshal(map[string]string{"email": tt.email})
			if err != nil {
				t.Fatal(err)
			}
			errs, err := p.ValidateSchema(string(doc), schema)
			if err != nil {
				t.Fatalf("ValidateSchema failed: %v", err)
			}
			if (len(errs) > 0) != tt.wantErr {
				t.Errorf("email %q: got %d errors (%v), wantErr %v", tt.email, len(errs), errs, tt.wantErr)
			}
		})
	}
}

// TestValidateStringFormat_Dispatch covers every Format case the validateStringFormat switch
// routes to, plus the unknown-format default (warn-and-pass),
// through the public ValidateSchema API.
func TestValidateStringFormat_Dispatch(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer p.Close()

	tests := []struct {
		name    string
		format  string
		value   string
		wantErr bool
	}{
		{"date valid", "date", "2024-01-15", false},
		{"date invalid", "date", "01/15/2024", true},
		{"date-time valid", "date-time", "2024-01-15T10:30:00Z", false},
		{"date-time invalid", "date-time", "not-a-datetime", true},
		{"time valid", "time", "10:30:00", false},
		{"time invalid", "time", "10.30.00", true},
		{"uri valid", "uri", "https://example.com", false},
		{"uri invalid", "uri", "not-a-uri", true},
		{"uuid valid", "uuid", "550e8400-e29b-41d4-a716-446655440000", false},
		{"uuid invalid", "uuid", "not-a-uuid", true},
		{"ipv4 valid", "ipv4", "192.168.1.1", false},
		{"ipv4 invalid", "ipv4", "999.1.1.1", true},
		{"ipv6 valid", "ipv6", "::1", false},
		{"ipv6 invalid", "ipv6", "not-an-ip", true},
		{"unknown format passes", "mystery-format", "anything", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			schema := NewSchemaWithConfig(SchemaConfig{
				Type: "object",
				Properties: map[string]*Schema{
					"v": NewSchemaWithConfig(SchemaConfig{Type: "string", Format: tt.format}),
				},
			})
			doc, err := json.Marshal(map[string]string{"v": tt.value})
			if err != nil {
				t.Fatal(err)
			}
			errs, err := p.ValidateSchema(string(doc), schema)
			if err != nil {
				t.Fatalf("ValidateSchema failed: %v", err)
			}
			if (len(errs) > 0) != tt.wantErr {
				t.Errorf("format %s value %q: got %d errors (%v), wantErr %v", tt.format, tt.value, len(errs), errs, tt.wantErr)
			}
		})
	}
}

// TestPathSecurityDetectors is the single host table for the six path-security detector helpers.
// FIX-001 consolidation: it unions (dedup) the rows of the former TestContainsPathTraversal,
// TestContainsConsecutiveDots, TestContainsPercentEncodingBypassTable and the zero-width half
// of TestContainsZeroWidthAndOverlong (security_test.go), plus TestContainsUnicodeLookalike_Table
// and TestContainsOverlongEncoding_Boundary (this file). containsConsecutiveDots is a test-only
// helper (test_helpers_test.go); its rows pin minCount=3. Zero-width inputs are built from runes
// because those characters cannot appear literally in Go source.
func TestPathSecurityDetectors(t *testing.T) {
	dots3 := func(s string) bool { return containsConsecutiveDots(s, 3) }

	tests := []struct {
		name string
		fn   func(string) bool
		in   string
		want bool
	}{
		// --- containsPathTraversal (file.go) ---
		{"traversal/double dot", containsPathTraversal, "../file.txt", true},
		{"traversal/URL encoded", containsPathTraversal, "%2e%2e/file.txt", true},
		{"traversal/normal path", containsPathTraversal, "data/file.txt", false},
		{"traversal/single dot", containsPathTraversal, "./file.txt", false},
		{"traversal/partial encoding", containsPathTraversal, "%2e%2%2e", true},

		// --- containsConsecutiveDots (test_helpers_test.go, minCount=3) ---
		{"dots/three dots", dots3, "...", true},
		{"dots/four dots", dots3, "....", true},
		{"dots/two dots", dots3, "..", false},
		{"dots/separated dots", dots3, ".a.b", false},

		// --- containsPercentEncodingBypass (security.go) ---
		{"percent/empty", containsPercentEncodingBypass, "", false},
		{"percent/plain path", containsPercentEncodingBypass, "plain/path", false},
		{"percent/trailing percent no hex", containsPercentEncodingBypass, "50%", false},
		{"percent/space encoding legal", containsPercentEncodingBypass, "%20", false},
		{"percent/invalid hex", containsPercentEncodingBypass, "%2g", false},
		{"percent/double-encoded invalid hex", containsPercentEncodingBypass, "%252g", false},
		{"percent/truncated", containsPercentEncodingBypass, "a%2", false},
		{"percent/encoded dot", containsPercentEncodingBypass, "%2e", true},
		{"percent/uppercase encoded dot-slash", containsPercentEncodingBypass, "x%2E/File", true},
		{"percent/encoded slashes", containsPercentEncodingBypass, "%2fetc%2fpasswd", true},
		{"percent/encoded backslash upper", containsPercentEncodingBypass, "%5Cwindows", true},
		{"percent/encoded backslash lower", containsPercentEncodingBypass, "%5cwin", true},
		{"percent/null byte", containsPercentEncodingBypass, "%00", true},
		{"percent/double-encoded dot", containsPercentEncodingBypass, "%252e%252e", true},
		{"percent/double-encoded slash upper", containsPercentEncodingBypass, "%252F", true},
		{"percent/double-encoded slash lower", containsPercentEncodingBypass, "prefix%252finject", true},

		// --- containsZeroWidthChars (security.go) ---
		{"zerowidth/ZWSP embedded", containsZeroWidthChars, "a" + string(rune(0x200B)) + "b", true},
		{"zerowidth/ZWJ embedded", containsZeroWidthChars, "a" + string(rune(0x200D)) + "b", true},
		{"zerowidth/BOM embedded", containsZeroWidthChars, "a" + string(rune(0xFEFF)) + "b", true},
		{"zerowidth/soft hyphen embedded", containsZeroWidthChars, "a" + string(rune(0x00AD)) + "b", true},
		{"zerowidth/word joiner prefix", containsZeroWidthChars, string(rune(0x2060)) + "join", true},
		{"zerowidth/empty", containsZeroWidthChars, "", false},
		{"zerowidth/plain", containsZeroWidthChars, "plain", false},
		{"zerowidth/ascii", containsZeroWidthChars, "abc", false},

		// --- containsUnicodeLookalike (file.go) ---
		{"lookalike/ascii clean", containsUnicodeLookalike, "normal.txt", false},
		{"lookalike/empty", containsUnicodeLookalike, "", false},
		{"lookalike/fullwidth dot", containsUnicodeLookalike, "file．txt", true},
		{"lookalike/one dot leader", containsUnicodeLookalike, "file․txt", true},
		{"lookalike/ellipsis", containsUnicodeLookalike, "file…txt", true},
		{"lookalike/fullwidth slash", containsUnicodeLookalike, "dir／file", true},
		{"lookalike/fullwidth backslash", containsUnicodeLookalike, "dir＼file", true},
		{"lookalike/fraction slash", containsUnicodeLookalike, "dir⁄file", true},
		{"lookalike/BOM", containsUnicodeLookalike, "file" + string(rune(0xFEFF)) + ".txt", true},
		{"lookalike/zero width space", containsUnicodeLookalike, "file\u200b.txt", true},
		{"lookalike/soft hyphen", containsUnicodeLookalike, "file\u00ad.txt", true},
		{"lookalike/ideographic space", containsUnicodeLookalike, "file　.txt", true},

		// --- containsOverlongEncoding (security.go) ---
		{"overlong/empty", containsOverlongEncoding, "", false},
		{"overlong/no percent sign", containsOverlongEncoding, "normal text", false},
		{"overlong/valid encoded ascii", containsOverlongEncoding, "%41", false},
		{"overlong/valid 2-byte utf8", containsOverlongEncoding, "%c3%A9", false},
		{"overlong/truncated sequence", containsOverlongEncoding, "%c0", false},
		{"overlong/truncated after percent", containsOverlongEncoding, "%c0%", false},
		{"overlong/percent at end", containsOverlongEncoding, "path%", false},
		{"overlong/untargeted C1BF", containsOverlongEncoding, "%C1%BF", false},
		{"overlong/invalid second pair", containsOverlongEncoding, "%c0%ag", false},
		{"overlong/three-byte form passes", containsOverlongEncoding, "%e0%80%80", false},
		{"overlong/two-byte form passes", containsOverlongEncoding, "%c2%80", false},
		{"overlong/overlong slash lower", containsOverlongEncoding, "%c0%af", true},
		{"overlong/overlong slash upper", containsOverlongEncoding, "%C0%AF", true},
		{"overlong/overlong backslash lower", containsOverlongEncoding, "%c1%9c", true},
		{"overlong/overlong backslash upper", containsOverlongEncoding, "%C1%9C", true},
		{"overlong/embedded between letters", containsOverlongEncoding, "x%c0%afy", true},
		{"overlong/embedded in path", containsOverlongEncoding, "safe%c0%afpath", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.fn(tt.in); got != tt.want {
				t.Errorf("detector(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

// TestValidatePathSymlinks_Boundaries covers the nonexistent-path, regular-file,
// and symlink branches. Symlink creation requires privileges on some Windows
// configurations; the symlink cases are skipped when the OS refuses.
func TestValidatePathSymlinks_Boundaries(t *testing.T) {
	dir := t.TempDir()

	if _, err := validatePathSymlinks(filepath.Join(dir, "does-not-exist")); err != nil {
		t.Errorf("nonexistent path should pass (nothing to resolve), got %v", err)
	}

	regular := filepath.Join(dir, "regular.txt")
	if err := os.WriteFile(regular, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := validatePathSymlinks(regular); err != nil {
		t.Errorf("regular file should pass, got %v", err)
	}

	link := filepath.Join(dir, "link.txt")
	err := os.Symlink(regular, link)
	if err != nil {
		t.Skipf("os.Symlink unavailable: %v", err)
	}
	if _, err := validatePathSymlinks(link); err != nil {
		t.Errorf("symlink to a regular file inside the temp dir should pass, got %v", err)
	}

	// A broken symlink cannot be resolved by EvalSymlinks.
	broken := filepath.Join(dir, "broken.txt")
	if err := os.Symlink(filepath.Join(dir, "gone.txt"), broken); err != nil {
		t.Skipf("os.Symlink unavailable: %v", err)
	}
	if _, err := validatePathSymlinks(broken); err == nil {
		t.Error("broken symlink should fail to resolve")
	}
}

// fix001Parser is a minimal PathParser used to pin the never-cache branch
// of getProcessorWithConfig for configs carrying a custom parser.
type fix001Parser struct{}

func (fix001Parser) ParsePath(path string) ([]PathSegment, error) {
	return []PathSegment{{Type: internal.PropertySegment, Key: path}}, nil
}

// TestGetProcessorWithConfig_Branches covers the CustomPathParser bypass (two
// calls must never share a processor) and the stale-entry replacement (a
// closed cached processor is dropped and rebuilt).
func TestGetProcessorWithConfig_Branches(t *testing.T) {
	// Configs with a custom path parser bypass the registry entirely.
	cfg := DefaultConfig()
	cfg.CustomPathParser = fix001Parser{}
	pa, err := getProcessorWithConfig(cfg)
	if err != nil {
		t.Fatalf("getProcessorWithConfig: %v", err)
	}
	pb, err := getProcessorWithConfig(cfg)
	if err != nil {
		t.Fatalf("getProcessorWithConfig: %v", err)
	}
	if pa == pb {
		t.Error("configs with CustomPathParser must not be served from the shared cache")
	}
	_ = pa.Close()
	_ = pb.Close()

	// A closed cached entry must be replaced by a live processor.
	shared := DefaultConfig()
	shared.MaxCacheSize = 4096 // distinct cache key from other suites
	p1, err := getProcessorWithConfig(shared)
	if err != nil {
		t.Fatalf("getProcessorWithConfig: %v", err)
	}
	if err := p1.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	p2, err := getProcessorWithConfig(shared)
	if err != nil {
		t.Fatalf("getProcessorWithConfig after close: %v", err)
	}
	if p1 == p2 {
		t.Error("closed processor must not be handed out again")
	}
	if p2.IsClosed() {
		t.Error("replacement processor must be live")
	}
}

// Fix001EmbedBase and friends exercise flattenStructFields promotion rules.
type Fix001EmbedBase struct {
	Base int `json:"base"`
}

type Fix001EmbedPtr struct {
	Ptr int `json:"ptr"`
}

type fix001AnonInt int

type fix001Tags struct {
	Fix001EmbedBase                // promoted: emits "base"
	*Fix001EmbedPtr                // nil: promotes nothing
	Skip            string         `json:"-"`
	hidden          string         // unexported: skipped
	Renamed         string         `json:"renamed"`
	Omit            string         `json:"omit,omitempty"`
	AsString        int            `json:"asInt,string"`
	Anon            fix001AnonInt  `json:"anon"` // anonymous non-struct: ordinary field
	NilMap          map[string]any `json:"nilMap"`
	NilPtr          *int           `json:"nilPtr"`
}

// TestEncodeWithConfig_StructTagSemantics pins flattenStructFields and encodeStructCustom: field
// promotion, tag handling, and omitempty/null filtering. The no-divergence case must stay
// byte-identical to encoding/json.
func TestEncodeWithConfig_StructTagSemantics(t *testing.T) {
	v := fix001Tags{
		Fix001EmbedBase: Fix001EmbedBase{Base: 1},
		Skip:            "skipped",
		hidden:          "hidden",
		Renamed:         "r",
		Anon:            7,
	}

	// Default config delegates to encoding/json for structs.
	want := `{"base":1,"renamed":"r","asInt":"0","anon":7,"nilMap":null,"nilPtr":null}`
	got, err := EncodeWithConfig(v)
	if err != nil {
		t.Fatalf("EncodeWithConfig: %v", err)
	}
	if got != want {
		t.Errorf("default-path encoding:\n got %s\nwant %s", got, want)
	}

	// Any advanced option switches to encodeStructCustom; results must match
	// except where the option itself changes output (IncludeNulls here).
	custom := DefaultConfig()
	custom.FloatPrecision = 6
	gotCustom, err := EncodeWithConfig(v, custom)
	if err != nil {
		t.Fatalf("EncodeWithConfig(custom): %v", err)
	}
	if gotCustom != want {
		t.Errorf("custom-path encoding diverged:\n got %s\nwant %s", gotCustom, want)
	}

	// IncludeNulls=false drops every JSON-null carrier uniformly — nil pointers, nil maps, nil
	// slices, nil interfaces (AD-002 M13: a typed nil map used to survive as "null" while the nil
	// pointer in the same struct was dropped, so "no nulls" output depended on which Go type held
	// the nil); omitempty drops empty strings.
	noNulls := DefaultConfig()
	noNulls.FloatPrecision = 6
	noNulls.IncludeNulls = false
	gotNoNulls, err := EncodeWithConfig(v, noNulls)
	if err != nil {
		t.Fatalf("EncodeWithConfig(noNulls): %v", err)
	}
	wantNoNulls := `{"base":1,"renamed":"r","asInt":"0","anon":7}`
	if gotNoNulls != wantNoNulls {
		t.Errorf("IncludeNulls=false:\n got %s\nwant %s", gotNoNulls, wantNoNulls)
	}

	// A non-nil embedded pointer promotes its fields.
	withPtr := struct {
		Fix001EmbedBase
		*Fix001EmbedPtr
	}{Fix001EmbedBase{Base: 2}, &Fix001EmbedPtr{Ptr: 3}}
	wantPtr := `{"base":2,"ptr":3}`
	gotPtr, err := EncodeWithConfig(withPtr)
	if err != nil {
		t.Fatalf("EncodeWithConfig(ptr): %v", err)
	}
	if gotPtr != wantPtr {
		t.Errorf("pointer embedding:\n got %s\nwant %s", gotPtr, wantPtr)
	}
}

// TestEscapeRune_ConfigBranches covers escapeRune's config-dependent branches:
// tab/newline/slash escaping toggles, U+2028 handling, and CustomEscapes.
func TestEscapeRune_ConfigBranches(t *testing.T) {
	tests := []struct {
		name string
		cfg  func(*Config)
		in   string
		want string // expected encoded form of the whole input
	}{
		{"tab escaped by default", func(c *Config) {}, "a\tb", `"a\tb"`},
		{"tab raw when EscapeTabs=false", func(c *Config) { c.EscapeTabs = false }, "a\tb", "\"a\tb\""},
		{"newline escaped by default", func(c *Config) {}, "a\nb", `"a\nb"`},
		{"newline raw when EscapeNewlines=false", func(c *Config) { c.EscapeNewlines = false }, "a\nb", "\"a\nb\""},
		{"slash escaped when EscapeSlash=true", func(c *Config) { c.EscapeSlash = true }, "a/b", `"a\/b"`},
		{"slash raw by default", func(c *Config) {}, "a/b", `"a/b"`},
		{"U+2028 escaped with EscapeHTML", func(c *Config) {}, "a\u2028b", `"a\u2028b"`},
		// encoding/json escapes U+2028/U+2029 unconditionally — even under SetEscapeHTML(false) —
		// because raw JS line terminators reintroduce the JSONP risk (D-002 fix; the old rows
		// here tested "ab" without any U+2028 rune and were no-ops).
		{"U+2028 escaped even without EscapeHTML", func(c *Config) { c.EscapeHTML = false }, "a\u2028b", `"a\u2028b"`},
		{"U+2029 escaped even without EscapeHTML", func(c *Config) { c.EscapeHTML = false }, "a\u2029b", `"a\u2029b"`},
		// AD-002 M19: the custom-escape map may not override the well-formedness floor —
		// a control rune must always emit its \uXXXX escape (a raw <01> inside a quoted string
		// is invalid JSON), exactly like '"' and '\' can never be remapped. The old row here
		// pinned the override.
		{"control char ignores custom escape (well-formedness floor)", func(c *Config) {
			c.CustomEscapes = map[rune]string{'\x01': `<01>`}
		}, "a\x01b", `"a\u0001b"`},
		// EscapeHTML rows (received from coverage_test.go TestCustomEncoderEscapeRune
		// in the FIX-001 consolidation): <, >, & become \uXXXX sequences when EscapeHTML
		// is on and pass through raw when it is off.
		{"& escaped when EscapeHTML=true", func(c *Config) { c.EscapeHTML = true }, "a&b", `"a\u0026b"`},
		{"< escaped when EscapeHTML=true", func(c *Config) { c.EscapeHTML = true }, "<tag>", `"\u003ctag\u003e"`},
		{"> escaped when EscapeHTML=true", func(c *Config) { c.EscapeHTML = true }, "a>b", `"a\u003eb"`},
		{"< raw when EscapeHTML=false", func(c *Config) { c.EscapeHTML = false }, "<tag>", `"<tag>"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			// Advanced options route strings through the custom encoder.
			cfg.FloatPrecision = 6
			tt.cfg(&cfg)
			got, err := EncodeWithConfig(tt.in, cfg)
			if err != nil {
				t.Fatalf("EncodeWithConfig: %v", err)
			}
			if got != tt.want {
				t.Errorf("EncodeWithConfig(%q) = %s, want %s", tt.in, got, tt.want)
			}
		})
	}
}

// TestErrors_UnwrapErrors covers the Unwrap branch of wrapped operation
// errors against a nil and non-nil cause.
func TestErrors_UnwrapErrors(t *testing.T) {
	cause := errors.New("root cause")
	wrapped := newOperationError("fix001", "failed", cause)
	if !errors.Is(wrapped, cause) {
		t.Error("wrapped operation error should unwrap to its cause")
	}
	bare := newOperationError("fix001", "failed", nil)
	if errors.Unwrap(bare) != nil {
		t.Error("error without a cause should unwrap to nil")
	}
}

// TestHandlePropertyAccess_Types covers every branch of the legacy property
// accessor: both map key kinds, array-index access, and the struct fallback.
func TestHandlePropertyAccess_Types(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer p.Close()

	tests := []struct {
		name       string
		data       any
		property   string
		want       any
		wantExists bool
	}{
		{"map hit", map[string]any{"k": 1}, "k", 1, true},
		{"map miss", map[string]any{"k": 1}, "x", nil, false},
		{"any-key map hit", map[any]any{"k": 2}, "k", 2, true},
		{"any-key map miss", map[any]any{"k": 2}, "x", nil, false},
		{"array index in range", []any{7, 8}, "1", 8, true},
		{"array index out of range", []any{7}, "5", nil, false},
		// RFC 6901 canonical-token rule: "01" is the object key "01", never element 1
		// (same rule as parseJSONPointer and the Set/Delete walkers). Negative tokens
		// stay rejected here — this accessor serves extract fields, which are keys.
		{"array leading-zero token is a key", []any{7, 8}, "01", nil, false},
		{"array negative token", []any{7, 8}, "-1", nil, false},
		{"array non-numeric property", []any{7}, "k", nil, false},
		{"struct field", struct{ X int }{9}, "X", 9, true},
		{"struct missing field", struct{ X int }{9}, "Y", nil, false},
		{"scalar default", 42, "k", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := p.handlePropertyAccess(tt.data, tt.property)
			if got.exists != tt.wantExists {
				t.Errorf("handlePropertyAccess(%T, %q) exists = %v, want %v", tt.data, tt.property, got.exists, tt.wantExists)
			}
			if got.value != tt.want {
				t.Errorf("handlePropertyAccess(%T, %q) value = %v, want %v", tt.data, tt.property, got.value, tt.want)
			}
		})
	}
}

// TestConvertNumbers_Types covers the number-preserving decoder's recursion:
// numbers convert, containers recurse, everything else passes through.
func TestConvertNumbers_Types(t *testing.T) {
	d := newNumberPreservingDecoder(true)

	tests := []struct {
		name  string
		input any
		want  any
	}{
		{"integer number", json.Number("42"), 42},
		{"float number", json.Number("3.5"), float64(3.5)},
		{"string passthrough", "text", "text"},
		{"bool passthrough", true, true},
		{"nil passthrough", nil, nil},
		{"nested map", map[string]any{"n": json.Number("7")}, map[string]any{"n": 7}},
		{"nested slice", []any{json.Number("1.5")}, []any{float64(1.5)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := d.convertNumbers(tt.input); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("convertNumbers(%v) = %#v, want %#v", tt.input, got, tt.want)
			}
		})
	}
}

// TestForeach_Containers iterates objects, arrays, and empty inputs
// through the package-level Foreach.
func TestForeach_Containers(t *testing.T) {
	tests := []struct {
		name      string
		jsonStr   string
		wantCount int
	}{
		{"object", `{"a":1,"b":2}`, 2},
		{"array", `[1,2,3]`, 3},
		{"empty object", `{}`, 0},
		{"empty array", `[]`, 0},
		{"invalid JSON visits nothing", `{invalid`, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			count := 0
			Foreach(tt.jsonStr, func(key any, item *IterableValue) {
				count++
			})
			if count != tt.wantCount {
				t.Errorf("Foreach(%s) visited %d items, want %d", tt.jsonStr, count, tt.wantCount)
			}
		})
	}
}

// ============================================================================
// CORE BOUNDARY TESTS — low-coverage defensive branches.
//
// These exercise paths the happy-path tests skip so core coverage (json.go,
// config.go, types.go) moves toward the >= 90% target:
//   - JSONLWriter nil-receiver guards and writer/marshal error branches
//   - Config.Clone nil receiver + full deep-copy of every composite field
//   - NewSchemaWithConfig optional (pointer) field handling
// ============================================================================

// errMarshaler always fails JSON marshaling — drives the FastMarshalToString
// error branch in JSONLWriter.Write.
type errMarshaler struct{}

func (errMarshaler) MarshalJSON() ([]byte, error) { return nil, errors.New("marshal boom") }

// alwaysErrWriter is an io.Writer that always fails.
type alwaysErrWriter struct{}

func (alwaysErrWriter) Write(p []byte) (int, error) { return 0, errors.New("write boom") }

// failAfterNWriter succeeds until the limit-th Write call (inclusive), then fails. Used to reach
// the JSONLWriter.Write trailing-newline error branch: the data write succeeds but the following
// newline write fails.
type failAfterNWriter struct {
	calls int
	limit int
	buf   bytes.Buffer
}

func (f *failAfterNWriter) Write(p []byte) (int, error) {
	f.calls++
	if f.calls >= f.limit {
		return 0, errors.New("write boom")
	}
	return f.buf.Write(p)
}

// TestJSONLWriter_NilReceiver_Boundary exercises every nil-receiver guard in the JSONLWriter API.
// Write/WriteAll/WriteRaw must error; Err/Stats must return their zero values.
func TestJSONLWriter_NilReceiver_Boundary(t *testing.T) {
	var w *JSONLWriter

	if err := w.Write(map[string]any{"a": 1}); err == nil {
		t.Error("nil Write must return an error")
	}
	if err := w.WriteAll([]any{map[string]any{"a": 1}}); err == nil {
		t.Error("nil WriteAll must return an error")
	}
	if err := w.WriteRaw([]byte(`{"a":1}`)); err == nil {
		t.Error("nil WriteRaw must return an error")
	}
	if err := w.Err(); err != nil {
		t.Errorf("nil Err must be nil, got %v", err)
	}
	if s := w.Stats(); s.LinesProcessed != 0 || s.BytesWritten != 0 {
		t.Errorf("nil Stats must be zero-value, got %+v", s)
	}
}

// TestJSONLWriter_WriteErrors_Boundary covers the error branches of Write and WriteRaw: marshal
// failure, underlying-writer failure, the cached-error early return,
// and the trailing-newline write failure.
func TestJSONLWriter_WriteErrors_Boundary(t *testing.T) {
	t.Run("marshal error is stored and surfaces on retry", func(t *testing.T) {
		w := NewJSONLWriter(&bytes.Buffer{})
		if err := w.Write(errMarshaler{}); err == nil {
			t.Error("expected marshal error")
		}
		if w.Err() == nil {
			t.Error("Err() must persist the marshal failure")
		}
		// A second Write short-circuits on the cached error.
		if err := w.Write(map[string]any{"b": 2}); err == nil {
			t.Error("expected cached error on second Write")
		}
	})

	t.Run("writer error on data write", func(t *testing.T) {
		w := NewJSONLWriter(alwaysErrWriter{})
		if err := w.Write(map[string]any{"a": 1}); err == nil {
			t.Error("expected write error")
		}
		if w.Err() == nil {
			t.Error("Err() must persist the write failure")
		}
	})

	t.Run("writer error on trailing newline write", func(t *testing.T) {
		// D-002/R9 (m10): data+newline are emitted as ONE Write call, so a writer failing
		// on its first Write fails the whole line — the old "data succeeded, newline failed"
		// half-line state no longer exists. (The pre-m10 form used limit:2 to fail the second
		// of two writes.)
		w := NewJSONLWriter(&failAfterNWriter{limit: 1})
		if err := w.Write(map[string]any{"a": 1}); err == nil {
			t.Error("expected newline-write error")
		}
	})

	t.Run("WriteRaw writer error then cached error", func(t *testing.T) {
		w := NewJSONLWriter(alwaysErrWriter{})
		if err := w.WriteRaw([]byte(`{"a":1}`)); err == nil {
			t.Error("expected write error")
		}
		// Cached error short-circuits the next WriteRaw.
		if err := w.WriteRaw([]byte(`{"b":2}`)); err == nil {
			t.Error("expected cached error on second WriteRaw")
		}
	})

	t.Run("WriteAll surfaces first Write failure", func(t *testing.T) {
		w := NewJSONLWriter(alwaysErrWriter{})
		if err := w.WriteAll([]any{
			map[string]any{"a": 1},
			map[string]any{"b": 2},
		}); err == nil {
			t.Error("expected WriteAll to surface the write error")
		}
	})
}

// ----------------------------------------------------------------------------
// Config.Clone — nil receiver and full deep-copy independence.
// ----------------------------------------------------------------------------

// cloneTestEncoder/Validator/Hook are no-op implementations used only to populate Config
// composite fields so Clone's deep-copy branches run.
type cloneTestEncoder struct{}

func (cloneTestEncoder) Encode(reflect.Value) (string, error) { return "null", nil }

type cloneTestValidator struct{}

func (cloneTestValidator) Validate(string) error { return nil }

type cloneTestHook struct{}

func (cloneTestHook) Before(HookContext) error { return nil }
func (cloneTestHook) After(_ HookContext, result any, err error) (any, error) {
	return result, err
}

// TestConfigClone_DeepCopy_Boundary covers the nil-receiver branch and the deep-copy branches
// for every composite Config field, asserting that mutating the clone never leaks back
// into the original.
func TestConfigClone_DeepCopy_Boundary(t *testing.T) {
	t.Run("nil receiver returns nil", func(t *testing.T) {
		var cfg *Config
		if got := cfg.Clone(); got != nil {
			t.Errorf("nil Config.Clone must return nil, got %+v", got)
		}
	})

	t.Run("composite fields are independently copied", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.CustomTypeEncoders = map[reflect.Type]TypeEncoder{
			reflect.TypeOf(0): cloneTestEncoder{},
		}
		cfg.CustomValidators = []Validator{cloneTestValidator{}}
		cfg.AdditionalDangerousPatterns = []DangerousPattern{
			{Pattern: "evil", Name: "n", Level: PatternLevelCritical},
		}
		cfg.Hooks = []Hook{cloneTestHook{}}
		cfg.CustomEscapes = map[rune]string{'\n': "\\n"}

		clone := cfg.Clone()

		// Mutate the clone in every composite field; the original must be unaffected.
		clone.CustomTypeEncoders[reflect.TypeOf("")] = cloneTestEncoder{}
		if _, ok := cfg.CustomTypeEncoders[reflect.TypeOf("")]; ok {
			t.Error("CustomTypeEncoders must be deep-copied, not shared")
		}

		clone.CustomValidators = append(clone.CustomValidators, cloneTestValidator{})
		if len(cfg.CustomValidators) != 1 {
			t.Error("CustomValidators must be deep-copied, not shared")
		}

		clone.AdditionalDangerousPatterns[0].Pattern = "changed"
		if cfg.AdditionalDangerousPatterns[0].Pattern != "evil" {
			t.Error("AdditionalDangerousPatterns elements must be independent copies")
		}

		clone.Hooks = append(clone.Hooks, cloneTestHook{})
		if len(cfg.Hooks) != 1 {
			t.Error("Hooks must be deep-copied, not shared")
		}

		clone.CustomEscapes['\r'] = "\\r"
		if _, ok := cfg.CustomEscapes['\r']; ok {
			t.Error("CustomEscapes must be deep-copied, not shared")
		}
	})
}

// ----------------------------------------------------------------------------
// NewSchemaWithConfig — optional (pointer) fields populate value + has-flag.
// ----------------------------------------------------------------------------

// TestNewSchemaWithConfig_OptionalFields_Boundary drives every `if cfg.X != nil`
// branch in NewSchemaWithConfig so the optional-field setters run.
func TestNewSchemaWithConfig_OptionalFields_Boundary(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	floatPtr := func(v float64) *float64 { return &v }
	boolPtr := func(v bool) *bool { return &v }

	s := NewSchemaWithConfig(SchemaConfig{
		MinLength:        intPtr(1),
		MaxLength:        intPtr(10),
		Minimum:          floatPtr(0),
		Maximum:          floatPtr(100),
		MinItems:         intPtr(1),
		MaxItems:         intPtr(5),
		MultipleOf:       floatPtr(2),
		ExclusiveMinimum: boolPtr(true),
		ExclusiveMaximum: boolPtr(true),
	})

	checks := []struct {
		name      string
		got       int
		want      int
		has       bool
		hasWanted bool
	}{
		{"MinLength", s.MinLength, 1, s.hasMinLength, true},
		{"MaxLength", s.MaxLength, 10, s.hasMaxLength, true},
		{"MinItems", s.MinItems, 1, s.hasMinItems, true},
		{"MaxItems", s.MaxItems, 5, s.hasMaxItems, true},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
		if c.has != c.hasWanted {
			t.Errorf("%s has-flag = %v, want %v", c.name, c.has, c.hasWanted)
		}
	}

	if s.Minimum != 0 || s.Maximum != 100 {
		t.Errorf("Minimum/Maximum = %v/%v, want 0/100", s.Minimum, s.Maximum)
	}
	if !s.hasMinimum || !s.hasMaximum {
		t.Error("Minimum/Maximum has-flags must be set")
	}
	// MultipleOf has no has-flag; it is set directly when provided.
	if s.MultipleOf != 2 {
		t.Errorf("MultipleOf = %v, want 2", s.MultipleOf)
	}
	if !s.ExclusiveMinimum || !s.ExclusiveMaximum {
		t.Error("ExclusiveMinimum/ExclusiveMaximum must be true")
	}

	t.Run("AdditionalProperties true/false/nil", func(t *testing.T) {
		tr, fa := true, false
		cases := []struct {
			name string
			cfg  SchemaConfig
			want bool
		}{
			{"explicit true", SchemaConfig{AdditionalProperties: &tr}, true},
			{"explicit false", SchemaConfig{AdditionalProperties: &fa}, false},
			{"nil defaults to true", SchemaConfig{AdditionalProperties: nil}, true},
		}
		for _, c := range cases {
			if got := NewSchemaWithConfig(c.cfg).AdditionalProperties; got != c.want {
				t.Errorf("%s: AdditionalProperties = %v, want %v", c.name, got, c.want)
			}
		}
	})

	t.Run("Type and Properties populate", func(t *testing.T) {
		s := NewSchemaWithConfig(SchemaConfig{
			Type:       "object",
			Properties: map[string]*Schema{"name": {Type: "string"}},
		})
		if s == nil || s.Type != "object" {
			t.Error("Type not populated")
		}
		if s.Properties["name"] == nil {
			t.Error("Properties not populated")
		}
	})
}

// ----------------------------------------------------------------------------
// Error type .Error() methods — nil-receiver guards and value branches.
// ----------------------------------------------------------------------------

// TestErrorTypes_NilReceiver_Boundary drives the `if e == nil` guard of every
// error type's Error() method. Each must return a non-empty string, not panic.
func TestErrorTypes_NilReceiver_Boundary(t *testing.T) {
	tCases := []struct {
		name string
		call func() string
	}{
		{"InvalidUnmarshalError", func() string { var e *InvalidUnmarshalError; return e.Error() }},
		{"SyntaxError", func() string { var e *SyntaxError; return e.Error() }},
		{"UnmarshalTypeError", func() string { var e *UnmarshalTypeError; return e.Error() }},
		{"UnsupportedTypeError", func() string { var e *UnsupportedTypeError; return e.Error() }},
		{"UnsupportedValueError", func() string { var e *UnsupportedValueError; return e.Error() }},
		{"MarshalerError", func() string { var e *MarshalerError; return e.Error() }},
	}
	for _, tc := range tCases {
		if got := tc.call(); got == "" {
			t.Errorf("%s: nil-receiver Error() returned empty string", tc.name)
		}
	}
}

// TestErrorTypes_Branches_Boundary covers the non-nil value branches of the error types
// (non-pointer vs pointer target, struct/field path, sourceFunc).
func TestErrorTypes_Branches_Boundary(t *testing.T) {
	t.Run("InvalidUnmarshalError nil/non-pointer/pointer Type", func(t *testing.T) {
		var ptr int
		for _, tc := range []struct {
			name string
			typ  reflect.Type
		}{
			{"nil", nil},
			{"non-pointer", reflect.TypeOf(0)},
			{"pointer", reflect.TypeOf(&ptr)},
		} {
			if got := (&InvalidUnmarshalError{Type: tc.typ}).Error(); got == "" {
				t.Errorf("%s Type: empty Error()", tc.name)
			}
		}
	})

	t.Run("UnmarshalTypeError with and without struct/field", func(t *testing.T) {
		base := &UnmarshalTypeError{Value: "number", Type: reflect.TypeOf(0)}
		if got := base.Error(); got == "" {
			t.Error("base: empty Error()")
		}
		withField := &UnmarshalTypeError{Value: "number", Type: reflect.TypeOf(0), Struct: "Foo", Field: "Bar"}
		if got := withField.Error(); !strings.Contains(got, "Foo.Bar") {
			t.Errorf("withField: Error() = %q, want struct.field path", got)
		}
	})

	t.Run("SyntaxError with message", func(t *testing.T) {
		if got := (&SyntaxError{msg: "bad token"}).Error(); got != "bad token" {
			t.Errorf("SyntaxError = %q, want %q", got, "bad token")
		}
	})

	t.Run("UnsupportedType/Value with payload", func(t *testing.T) {
		if got := (&UnsupportedTypeError{Type: reflect.TypeOf(0)}).Error(); !strings.Contains(got, "int") {
			t.Errorf("UnsupportedTypeError = %q", got)
		}
		if got := (&UnsupportedValueError{Str: "NaN"}).Error(); !strings.Contains(got, "NaN") {
			t.Errorf("UnsupportedValueError = %q", got)
		}
	})

	t.Run("MarshalerError default and explicit sourceFunc", func(t *testing.T) {
		blank := &MarshalerError{Type: reflect.TypeOf(0), Err: errors.New("boom")}
		if got := blank.Error(); !strings.Contains(got, "MarshalJSON") {
			t.Errorf("blank sourceFunc: Error() = %q, want default MarshalJSON", got)
		}
		named := &MarshalerError{Type: reflect.TypeOf(0), Err: errors.New("boom"), sourceFunc: "MarshalText"}
		if got := named.Error(); !strings.Contains(got, "MarshalText") {
			t.Errorf("explicit sourceFunc: Error() = %q, want MarshalText", got)
		}
		if u := named.Unwrap(); u == nil || u.Error() != "boom" {
			t.Errorf("MarshalerError.Unwrap = %v, want boom", u)
		}
	})
}

// ----------------------------------------------------------------------------
// Nil-receiver guards on Config/ParsedJSON helpers.
// ----------------------------------------------------------------------------

// TestNilReceiverHelpers_Boundary covers the `if x == nil` early returns on small helpers
// that the happy-path tests never invoke with a nil receiver.
func TestNilReceiverHelpers_Boundary(t *testing.T) {
	t.Run("Config nil receivers are safe", func(t *testing.T) {
		var c *Config
		c.AddHook(cloneTestHook{})           // must not panic
		c.AddValidator(cloneTestValidator{}) // must not panic
		c.AddDangerousPattern(DangerousPattern{Pattern: "x", Name: "n", Level: PatternLevelCritical})
	})

	t.Run("ParsedJSON nil receivers are safe", func(t *testing.T) {
		var p *ParsedJSON
		if got := p.Data(); got != nil {
			t.Errorf("nil Data = %v, want nil", got)
		}
		p.Release() // must not panic
	})
}

// ----------------------------------------------------------------------------
// Processor concurrency governance — nil receiver and limit branches.
// ----------------------------------------------------------------------------

// TestProcessor_Semaphore_Boundary covers the nil-receiver and concurrency- limit branches
// of acquireSemaphore/releaseSemaphore. (p.metrics is always non-nil for a constructed Processor,
// so only these two branches are reachable; the metrics-nil guard is defensive.)
func TestProcessor_Semaphore_Boundary(t *testing.T) {
	t.Run("nil receiver is a no-op", func(t *testing.T) {
		var p *Processor
		if err := p.acquireSemaphore(); err != nil {
			t.Errorf("nil acquireSemaphore = %v, want nil", err)
		}
		p.releaseSemaphore() // must not panic
	})

	t.Run("MaxConcurrency saturated returns ErrConcurrencyLimit", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxConcurrency = 1
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New() failed: %v", err)
		}
		defer p.Close()

		if err := p.acquireSemaphore(); err != nil {
			t.Fatalf("first acquire failed: %v", err)
		}
		defer p.releaseSemaphore()

		err = p.acquireSemaphore()
		if !errors.Is(err, ErrConcurrencyLimit) {
			t.Errorf("second acquire = %v, want ErrConcurrencyLimit", err)
		}
	})
}

// Boundary condition tests targeting low-coverage functions.
// Coverage targets: core >= 90%, utils >= 80%, overall >= 70%.

// --- Integer overflow edge cases ---

func TestIntegerOverflow_Boundary(t *testing.T) {
	t.Run("large integer in JSON", func(t *testing.T) {
		jsonStr := `{"big": 9223372036854775807}`
		val, err := Get(jsonStr, "big")
		if err != nil {
			t.Fatalf("Get failed: %v", err)
		}
		// JSON numbers decode to float64; the magnitude must survive.
		f, ok := val.(float64)
		if !ok {
			t.Fatalf("expected float64 for large int, got %T (%v)", val, val)
		}
		if f <= 9e18 {
			t.Errorf("large int magnitude lost: got %v, want > 9e18", f)
		}
	})

	t.Run("large float that can't fit in int", func(t *testing.T) {
		_, ok := convertToInt(float64(math.MaxFloat64))
		if ok {
			t.Error("should not convert MaxFloat64 to int")
		}
	})
}

// --- Deep nesting edge cases ---

func TestDeepNesting_Boundary(t *testing.T) {
	t.Run("very deep nesting 50 levels", func(t *testing.T) {
		// Build 50 levels of nesting; default MaxDepth is 100, so this must succeed.
		inner := `"value"`
		for i := 0; i < 50; i++ {
			inner = `{"a":` + inner + `}`
		}
		got, err := Get(inner, strings.Repeat("a.", 49)+"a")
		if err != nil {
			t.Fatalf("Get at 50-level nesting failed: %v", err)
		}
		if got != "value" {
			t.Errorf("deep nesting result = %v, want \"value\"", got)
		}
	})

	t.Run("deep path with value assertion", func(t *testing.T) {
		deep := `{"a":{"b":{"c":{"d":{"e":"deep"}}}}}`
		got, err := Get(deep, "a.b.c.d.e")
		if err != nil {
			t.Fatalf("Get deep path failed: %v", err)
		}
		if got != "deep" {
			t.Errorf("deep path = %v, want deep", got)
		}
	})

	t.Run("chained array indices", func(t *testing.T) {
		deep := `{"a":[[[1,2],[3,4]],[[5,6],[7,8]]]}`
		got, err := Get(deep, "a[0][1][0]")
		if err != nil {
			t.Fatalf("Get chained array index failed: %v", err)
		}
		if got != 3.0 {
			t.Errorf("chained array index = %v, want 3", got)
		}
	})
}

// --- Empty/nil input edge cases ---

func TestEmptyInput_Boundary(t *testing.T) {
	t.Run("empty string Get", func(t *testing.T) {
		_, err := Get("", "key")
		if err == nil {
			t.Error("expected error for empty string")
		}
	})

	t.Run("whitespace only Set", func(t *testing.T) {
		_, err := Set("   \n\t  ", "key", "val")
		if err == nil {
			t.Error("expected error for whitespace-only input")
		}
	})

	t.Run("null value in JSON", func(t *testing.T) {
		val, err := Get(`{"a":null}`, "a")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if val != nil {
			t.Errorf("val = %v, want nil", val)
		}
	})

	t.Run("empty path returns root", func(t *testing.T) {
		result, err := Get(`{"key":"value"}`, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		m, ok := result.(map[string]any)
		if !ok {
			t.Fatalf("expected root map, got %T", result)
		}
		if m["key"] != "value" {
			t.Errorf("root map key = %v, want value", m["key"])
		}
	})

	t.Run("Set nil value", func(t *testing.T) {
		result, err := Set(`{"key":"value"}`, "key", nil)
		if err != nil {
			t.Fatalf("Set nil value failed: %v", err)
		}
		assertJSONEqual(t, `{"key":null}`, result)
	})
}

// --- Path edge cases ---

func TestPathEdgeCases_Boundary(t *testing.T) {
	t.Run("path with dots only", func(t *testing.T) {
		_, err := Get(`{"a":1}`, "..")
		if err == nil {
			t.Error("expected error for path with only dots")
		}
	})

	t.Run("path with unicode key", func(t *testing.T) {
		val, err := Get(`{"日本語":"hello"}`, "日本語")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if val != "hello" {
			t.Errorf("val = %v, want hello", val)
		}
	})

	t.Run("large array index", func(t *testing.T) {
		// GEN-001 P0-4: an out-of-bounds index is a missing path — it returns
		// ErrPathNotFound (the errors.go contract; the compiled fast path
		// already behaved this way) instead of a silent nil.
		val, err := Get(`{"arr":[1,2,3]}`, "arr[999999]")
		if !errors.Is(err, ErrPathNotFound) {
			t.Fatalf("out-of-bounds index: err = %v, want ErrPathNotFound", err)
		}
		if val != nil {
			t.Errorf("out-of-bounds array index should return nil, got %v", val)
		}
	})

	t.Run("path with escaped bracket in key", func(t *testing.T) {
		// A literal key containing a dot must NOT be reachable via the dot-path
		// "a.b" (which denotes nested a -> b). The value 1 must not be returned.
		val, err := Get(`{"a.b":1}`, "a.b")
		if err == nil && val != nil {
			t.Errorf("dot-path should not resolve the literal dotted key, got %v", val)
		}
	})
}

// --- Encoding edge cases ---

func TestEncodingEdgeCases_Boundary(t *testing.T) {
	t.Run("non-finite floats", func(t *testing.T) {
		// NaN and +/-Inf are not representable in JSON: each must surface as an error or "null".
		tests := []struct {
			name string
			val  float64
		}{
			{"NaN", math.NaN()},
			{"+Inf", math.Inf(1)},
			{"-Inf", math.Inf(-1)},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				result, err := Encode(map[string]any{"val": tt.val}, DefaultConfig())
				if err == nil && !strings.Contains(result, "null") {
					t.Errorf("%v must surface as an error or null, got %q", tt.val, result)
				}
			})
		}
	})

	t.Run("encode with EscapeUnicode + CJK", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.EscapeUnicode = true
		result, err := Encode(map[string]any{"msg": "中文テスト한글"}, cfg)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(result, "\\u") {
			t.Error("expected unicode escaping for CJK characters")
		}
	})

	t.Run("encode with FloatTruncate", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.FloatTruncate = true
		result, err := Encode(map[string]any{"val": 3.14159265358979}, cfg)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		// Truncation (not rounding) at the default precision of 6: the digits
		// beyond the cut point must be gone without a carry into digit 6
		// (rounding would produce ...415927, truncation ...415926).
		if !strings.Contains(result, "3.141592") {
			t.Errorf("FloatTruncate output must carry 6 truncated digits, got: %s", result)
		}
		if strings.Contains(result, "3.141593") {
			t.Errorf("FloatTruncate rounded instead of truncating, got: %s", result)
		}
	})
}

// --- Concurrent access edge cases ---

func TestConcurrencyEdgeCases_Boundary(t *testing.T) {
	t.Run("PreParse then concurrent GetFromParsed", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New() failed: %v", err)
		}
		defer p.Close()

		parsed, err := p.PreParse(`{"x":1,"y":2,"z":3}`)
		if err != nil {
			t.Fatalf("PreParse failed: %v", err)
		}
		defer parsed.Release()

		// Read from parsed data concurrently (the former version of this subtest ran a serial
		// loop despite its name).
		var wg sync.WaitGroup
		errs := make(chan error, 10)
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				val, err := p.GetFromParsed(parsed, "x")
				if err != nil {
					errs <- err
					return
				}
				if val != float64(1) {
					errs <- fmt.Errorf("val = %v, want 1", val)
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
	})

	t.Run("rapid create and close", func(t *testing.T) {
		for i := 0; i < 50; i++ {
			p, err := New()
			if err != nil {
				t.Fatalf("New() failed: %v", err)
			}
			if _, err := p.Get(`{"test": "value"}`, "test"); err != nil {
				t.Fatalf("cycle %d: Get failed: %v", i, err)
			}
			if err := p.Close(); err != nil {
				t.Fatalf("cycle %d: Close failed: %v", i, err)
			}
		}
	})
}

// --- validateFilePathStandalone (file.go:822) ---

// TestValidateFilePath_Boundary keeps only the rows that exercise the standalone (Processor-free)
// entry point distinctly: the former traversal and null-byte rows duplicated
// TestValidateFilePath_Matrix inputs and moved into its coverage. The triple-encoded form
// is absent from the Matrix and only decodes
// through the standalone pipeline's recursiveURLDecode.
func TestValidateFilePath_Boundary(t *testing.T) {
	t.Run("triple-encoded traversal without a Processor", func(t *testing.T) {
		// %2525 = double-encoded '%', so %25252e decodes twice to "%2e" —
		// three decode layers, deeper than any Matrix row.
		err := validateFilePathStandalone("%25252e%25252e%252fetc/passwd")
		if err == nil {
			t.Error("expected error for triple-encoded traversal")
		}
	})

	t.Run("benign relative path accepted", func(t *testing.T) {
		// Positive control through the same Processor-free entry point: the pipeline must not
		// degenerate into reject-all.
		if err := validateFilePathStandalone("data/config.json"); err != nil {
			t.Errorf("benign path should pass the standalone pipeline, got %v", err)
		}
	})
}

// TestValidateUnixPath_Boundary exercises the Unix path security check directly.
// validateUnixPath is gated behind runtime.GOOS != "windows" inside the public
// path-validation pipeline, so on Windows it is unreachable via the public API;
// the platform-specific logic is therefore unit-tested here.
func TestValidateUnixPath_Boundary(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{"safe tmp path", "/tmp/safe.json", false},
		{"safe home path", "/home/user/data.json", false},
		{"dev blocked", "/dev/null", true},
		{"proc blocked", "/proc/self/status", true},
		{"etc passwd blocked", "/etc/passwd", true},
		{"etc shadow blocked", "/etc/shadow", true},
		{"root blocked", "/root/.bashrc", true},
		{"var log blocked", "/var/log/syslog", true},
		{"case-insensitive etc passwd", "/ETC/PASSWD", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateUnixPath(tt.path)
			if tt.wantErr && err == nil {
				t.Error("expected error blocking system path, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Errorf("unexpected error for safe path: %v", err)
			}
		})
	}
}

// --- Config edge cases ---

func TestConfigEdgeCases_Boundary(t *testing.T) {
	t.Run("CacheTTL zero instant expiry", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.CacheTTL = 0
		cfg.EnableCache = true
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New() failed: %v", err)
		}
		defer p.Close()

		_, err = p.Get(`{"a":1}`, "a")
		if err != nil {
			t.Fatalf("Get failed: %v", err)
		}
	})

	t.Run("MaxCacheSize zero with EnableCache", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxCacheSize = 0
		cfg.EnableCache = true
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate failed: %v", err)
		}
	})
}

// ============================================================================
// FIX-001 Phase-2 boundary pins: internal helpers with <60% branch coverage.
// ============================================================================

// panickyUnmarshaler gives decodeStdSafe (path.go) a real recovery subject: a user UnmarshalJSON
// that panics must surface as an error, never crash the process (SEC-003), including
// on the number-preserving strict-decode path (PreserveNumbers + DisallowUnknown →
// the decoder.Decode branch).
type panickyUnmarshaler struct{ V int }

func (p *panickyUnmarshaler) UnmarshalJSON([]byte) error { panic("boom") }

func TestDecodePanicConvertedToError(t *testing.T) {
	cfg := DefaultConfig()
	cfg.PreserveNumbers = true
	cfg.DisallowUnknown = true

	var bad panickyUnmarshaler
	err := Unmarshal([]byte(`{"v":1}`), &bad, cfg)
	if err == nil {
		t.Fatal("panicking UnmarshalJSON must surface as an error")
	}
	if !strings.Contains(err.Error(), "panic") {
		t.Fatalf("error should mention the recovered panic: %v", err)
	}

	// Control: a well-behaved target decodes fine on the same strict,
	// number-preserving path.
	type good struct {
		V int `json:"v"`
	}
	var okTarget good
	if err := Unmarshal([]byte(`{"v":1}`), &okTarget, cfg); err != nil {
		t.Fatalf("control decode failed: %v", err)
	}
	if okTarget.V != 1 {
		t.Fatalf("control decode = %d, want 1", okTarget.V)
	}
}

// TestNormalizeMergedNumbers pins the merge-time number normalization:
// Number literals round-trip through float64 shortest-repr, non-numeric
// literals are kept verbatim, non-numbers pass through, containers recurse.
func TestNormalizeMergedNumbers(t *testing.T) {
	tests := []struct {
		name string
		in   any
		want any
	}{
		{"number_roundtrip", Number("1.50"), Number("1.5")},
		{"stdlib_number", json.Number("42"), Number("42")},
		{"float64", float64(3.14), Number("3.14")},
		{"negative_float", float64(-0.5), Number("-0.5")},
		{"invalid_number_kept", Number("abc"), Number("abc")},
		{"string_passthrough", "x", "x"},
		{"nested_map", map[string]any{"a": float64(1.5)}, map[string]any{"a": Number("1.5")}},
		{"nested_slice", []any{json.Number("2.50"), "s"}, []any{Number("2.5"), "s"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := normalizeMergedNumbers(tt.in)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("normalizeMergedNumbers(%v) = %v (%T), want %v (%T)", tt.in, got, got, tt.want, tt.want)
			}
		})
	}
}

// TestContainerSetProperty pins the typed-nil container guards: a nil map is JSON null — writing
// into it must be refused, not panic (AD-002 C6 family).
func TestContainerSetProperty(t *testing.T) {
	m := map[string]any{}
	if !containerSetProperty(m, "k", 1) || m["k"] != 1 {
		t.Fatal("map[string]any set failed")
	}
	var nilMap map[string]any
	if containerSetProperty(nilMap, "k", 1) {
		t.Fatal("nil map[string]any must be refused")
	}
	am := map[any]any{}
	if !containerSetProperty(am, "k", 1) || am["k"] != 1 {
		t.Fatal("map[any]any set failed")
	}
	var nilAny map[any]any
	if containerSetProperty(nilAny, "k", 1) {
		t.Fatal("nil map[any]any must be refused")
	}
	if containerSetProperty("scalar", "k", 1) {
		t.Fatal("non-container must be refused")
	}
}

// TestNormalizeNilContainers pins the COW nil-container walk: typed-nil containers normalize
// to untyped nil in a copied tree, the original stays untouched, unchanged trees return as-is,
// and past deepCopyMaxDepth the walker fails open (returns the input unchanged).
func TestNormalizeNilContainers(t *testing.T) {
	src := map[string]any{"a": map[string]any(nil), "b": 1}
	out, changed := normalizeNilContainers(src)
	if !changed {
		t.Fatal("nil container not detected")
	}
	outMap, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("normalized tree type = %T, want map[string]any", out)
	}
	if outMap["a"] != nil {
		t.Fatalf("typed-nil map not normalized to nil: %T", outMap["a"])
	}
	if _, stillTyped := src["a"].(map[string]any); !stillTyped {
		t.Fatal("original map was mutated (COW violated)")
	}
	if outMap["b"] != 1 {
		t.Fatalf("sibling values lost: %v", outMap)
	}

	out2, changed2 := normalizeNilContainers([]any{nil, []any(nil)})
	if !changed2 {
		t.Fatal("nil slice in array not detected")
	}
	if out2.([]any)[1] != nil {
		t.Fatalf("typed-nil slice not normalized: %T", out2.([]any)[1])
	}

	keep := map[string]any{"a": 1}
	got, changed3 := normalizeNilContainers(keep)
	if changed3 || !reflect.DeepEqual(got, keep) {
		t.Fatalf("unchanged tree must return as-is: (%v, %v)", got, changed3)
	}

	// Depth bound: 250-deep exceeds deepCopyMaxDepth (200) → fail-open.
	deep := any(1)
	for range 250 {
		deep = map[string]any{"n": deep}
	}
	got4, changed4 := normalizeNilContainers(deep)
	if changed4 || !reflect.DeepEqual(got4, deep) {
		t.Fatal("over-depth tree must fail open (input returned, changed=false)")
	}
}

// TestHexVal and TestJSONLMemLimit pin every branch of two scalar helpers.
func TestHexVal(t *testing.T) {
	cases := map[byte]int{
		'0': 0, '9': 9,
		'a': 10, 'f': 15,
		'A': 10, 'F': 15,
		'g': -1, 'z': -1, '/': -1,
	}
	for c, want := range cases {
		if got := hexVal(c); got != want {
			t.Fatalf("hexVal(%q) = %d, want %d", c, got, want)
		}
	}
}

func TestJSONLMemLimit(t *testing.T) {
	if got := jsonlMemLimit(&Config{JSONLMaxMemory: 5, MaxMemory: 7}); got != 5 {
		t.Fatalf("JSONLMaxMemory override = %d, want 5", got)
	}
	if got := jsonlMemLimit(&Config{MaxMemory: 7}); got != 7 {
		t.Fatalf("MaxMemory fallback = %d, want 7", got)
	}
	if got := jsonlMemLimit(&Config{}); got != 0 {
		t.Fatalf("zero config = %d, want 0 (defensive branch)", got)
	}
}

// ============================================================================ GAP-003 coverage
// batch: helpers.go conversion/copy arms, config warning clamps, processor governance/logging
// internals, path.go number conversion, and the schema/email/number validation arms. White-box
// calls are used for unexported pure helpers; everything else goes through the public API.
// ============================================================================

// TestHelpers_Conversions pins the type-arm branches of the conversion
// helpers (helpers.go convertToUint64/convertToFloat64/convertToBool).
func TestHelpers_Conversions(t *testing.T) {
	t.Run("convertToUint64Arms", func(t *testing.T) {
		tests := []struct {
			name  string
			in    any
			want  uint64
			valid bool
		}{
			{name: "float32Exact", in: float32(7), want: 7, valid: true},
			{name: "float32Fraction", in: float32(7.5), valid: false},
			{name: "float64Exact", in: float64(9), want: 9, valid: true},
			{name: "float64Fraction", in: 9.5, valid: false},
			{name: "float64Overflow", in: 1e30, valid: false},
			{name: "stringDecimal", in: "12", want: 12, valid: true},
			{name: "stringJunk", in: "abc", valid: false},
			{name: "boolTrue", in: true, want: 1, valid: true},
			{name: "boolFalse", in: false, valid: true},
			{name: "jsonNumber", in: json.Number("42"), want: 42, valid: true},
			{name: "jsonNumberMaxUint64", in: json.Number("18446744073709551615"), want: ^uint64(0), valid: true},
			{name: "jsonNumberNegative", in: json.Number("-1"), valid: false},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				got, ok := convertToUint64(tc.in)
				if ok != tc.valid {
					t.Fatalf("ok = %v, want %v (got %d)", ok, tc.valid, got)
				}
				if ok && got != tc.want {
					t.Fatalf("value = %d, want %d", got, tc.want)
				}
			})
		}
	})

	t.Run("convertToFloat64Arms", func(t *testing.T) {
		tests := []struct {
			name  string
			in    any
			want  float64
			valid bool
		}{
			{name: "uint64", in: uint64(7), want: 7, valid: true},
			{name: "uint", in: uint(8), want: 8, valid: true},
			{name: "stringFloat", in: "2.5", want: 2.5, valid: true},
			{name: "stringNaN", in: "NaN", valid: false},
			{name: "stringInf", in: "Inf", valid: false},
			{name: "stringJunk", in: "abc", valid: false},
			{name: "boolTrue", in: true, want: 1, valid: true},
			{name: "boolFalse", in: false, valid: true},
			{name: "jsonNumber", in: json.Number("3.5"), want: 3.5, valid: true},
			{name: "libraryNumber", in: Number("4.5"), want: 4.5, valid: true},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				got, ok := convertToFloat64(tc.in)
				if ok != tc.valid {
					t.Fatalf("ok = %v, want %v (got %v)", ok, tc.valid, got)
				}
				if ok && got != tc.want {
					t.Fatalf("value = %v, want %v", got, tc.want)
				}
			})
		}
	})

	t.Run("convertToBoolArms", func(t *testing.T) {
		tests := []struct {
			name  string
			in    any
			want  bool
			valid bool
		}{
			{name: "boolPassthrough", in: true, want: true, valid: true},
			{name: "float32NonZero", in: float32(0.5), want: true, valid: true},
			{name: "float32Zero", in: float32(0), valid: true},
			{name: "float64NonZero", in: 2.5, want: true, valid: true},
			{name: "stringTrue", in: "true", want: true, valid: true},
			{name: "stringOne", in: "1", want: true, valid: true},
			{name: "stringJunk", in: "abc", valid: false},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				got, ok := convertToBool(tc.in)
				if ok != tc.valid {
					t.Fatalf("ok = %v, want %v (got %v)", ok, tc.valid, got)
				}
				if ok && got != tc.want {
					t.Fatalf("value = %v, want %v", got, tc.want)
				}
			})
		}
	})
}

// TestHelpers_CopyAndNormalize pins the deep-copy and nil-container
// normalization arms (helpers.go deepCopyValueWithDepth, deepCopySubtreeWithDepth,
// convertLibraryNumbersWithDepth, normalizeNilContainersAtDepth).
func TestHelpers_CopyAndNormalize(t *testing.T) {
	t.Run("deepCopyValueArms", func(t *testing.T) {
		// helpers.go deepCopyValueWithDepth: depth cap, scalars returned as-is.
		if _, err := deepCopyValueWithDepth([]any{}, deepCopyMaxDepth+1); err == nil {
			t.Fatal("expected depth-limit error")
		}
		for _, scalar := range []any{
			nil, true, int(1), int8(2), int16(3), int32(4), int64(5),
			uint(6), uint8(7), uint16(8), uint32(9), uint64(10),
			float32(1.5), 2.5, "s", json.Number("7"), Number("8"),
		} {
			out, err := deepCopyValueWithDepth(scalar, 0)
			if err != nil || out != scalar {
				t.Fatalf("deepCopyValueWithDepth(%#v) = %#v, %v", scalar, out, err)
			}
		}
	})

	t.Run("deepCopySubtreeArms", func(t *testing.T) {
		// helpers.go deepCopySubtreeWithDepth: depth cap and nested containers.
		if _, err := deepCopySubtreeWithDepth(map[string]any{}, deepCopyMaxDepth+1); err == nil {
			t.Fatal("expected depth-limit error")
		}
		nested := map[string]any{"a": []any{1, "x", map[string]any{"b": 2.5}}}
		out, err := deepCopySubtreeWithDepth(nested, 0)
		if err != nil {
			t.Fatalf("deepCopySubtreeWithDepth: %v", err)
		}
		if !reflect.DeepEqual(out, nested) {
			t.Fatalf("copy = %#v, want %#v", out, nested)
		}
	})

	t.Run("convertLibraryNumbersArms", func(t *testing.T) {
		// helpers.go convertLibraryNumbersWithDepth: Number -> float64,
		// non-numeric Number kept as-is, containers walked, depth cap errors.
		out, err := convertLibraryNumbersWithDepth(
			map[string]any{"a": Number("1.5"), "b": []any{Number("bad"), 2}}, 0)
		if err != nil {
			t.Fatalf("convertLibraryNumbersWithDepth: %v", err)
		}
		m := out.(map[string]any)
		if m["a"] != 1.5 {
			t.Fatalf("a = %#v, want 1.5", m["a"])
		}
		if _, ok := m["b"].([]any)[0].(Number); !ok {
			t.Fatalf("bad Number must stay Number, got %#v", m["b"].([]any)[0])
		}
		if _, err := convertLibraryNumbersWithDepth(1, deepCopyMaxDepth+1); err == nil {
			t.Fatal("expected depth-limit error")
		}
	})

	t.Run("normalizeNilContainersArms", func(t *testing.T) {
		// helpers.go normalizeNilContainersAtDepth: typed-nil maps/slices are rewritten to JSON
		// null; clean containers are returned unchanged.
		out, changed := normalizeNilContainersAtDepth(
			map[string]any{"a": map[string]any(nil), "b": []any(nil), "c": 1}, 0)
		if !changed {
			t.Fatal("expected changed=true for typed-nil containers")
		}
		m := out.(map[string]any)
		if m["a"] != nil || m["b"] != nil || m["c"] != 1 {
			t.Fatalf("normalized = %#v", m)
		}

		out, changed = normalizeNilContainersAtDepth(
			map[any]any{"k": map[any]any(nil)}, 0)
		if !changed {
			t.Fatal("expected changed=true for map[any]any nil value")
		}
		if v := out.(map[any]any)["k"]; v != nil {
			t.Fatalf("map[any]any value = %#v, want nil", v)
		}

		if _, changed := normalizeNilContainersAtDepth(map[string]any{"a": 1}, 0); changed {
			t.Fatal("clean container must report changed=false")
		}
	})

	t.Run("containerDeletePropertyArms", func(t *testing.T) {
		// helpers.go containerDeleteProperty: map[any]any hit arm and non-map.
		m := map[any]any{"k": 1}
		if !containerDeleteProperty(m, "k") {
			t.Fatal("expected hit on map[any]any")
		}
		if containerDeleteProperty(m, "k") {
			t.Fatal("expected miss after delete")
		}
		if containerDeleteProperty("scalar", "k") {
			t.Fatal("non-container must report false")
		}
	})

	t.Run("isEmptyOrZeroArms", func(t *testing.T) {
		// helpers.go isEmptyOrZero: zero-valued scalars, empty containers,
		// numeric-zero Number literals, and the default arm.
		zeroCases := []any{
			nil, "", 0, int8(0), int16(0), int32(0), int64(0),
			uint(0), uint8(0), uint16(0), uint32(0), uint64(0),
			float32(0), 0.0, false,
			json.Number("0"), Number("0"), Number("0.0"),
			[]any{}, map[string]any{}, map[any]any{},
		}
		for _, v := range zeroCases {
			if !isEmptyOrZero(v) {
				t.Fatalf("isEmptyOrZero(%#v) = false, want true", v)
			}
		}
		for _, v := range []any{"x", 1, true, []any{1}, json.Number("junk"), struct{}{}} {
			if isEmptyOrZero(v) {
				t.Fatalf("isEmptyOrZero(%#v) = true, want false", v)
			}
		}
	})
}

// TestConfig_Warnings pins ValidateWithWarnings arms (config.go): nil
// receiver, range clamps, and CustomEscapes sanitization.
func TestConfig_Warnings(t *testing.T) {
	t.Run("nilReceiver", func(t *testing.T) {
		// config.go ValidateWithWarnings: nil receiver returns a synthetic warning.
		var c *Config
		warnings := c.ValidateWithWarnings()
		if len(warnings) != 1 || warnings[0].Field != "Config" {
			t.Fatalf("warnings = %#v", warnings)
		}
	})

	t.Run("rangeClamps", func(t *testing.T) {
		// config.go ValidateWithWarnings: out-of-range values are clamped and reported
		// (MaxOperationsPerSecond, MaxDepth, FloatPrecision).
		cfg := DefaultConfig()
		cfg.MaxOperationsPerSecond = -5
		cfg.MaxDepth = -3
		cfg.FloatPrecision = 30
		warnings := cfg.ValidateWithWarnings()
		fields := map[string]bool{}
		for _, w := range warnings {
			fields[w.Field] = true
		}
		for _, want := range []string{"MaxOperationsPerSecond", "MaxDepth", "FloatPrecision"} {
			if !fields[want] {
				t.Fatalf("missing warning for %s in %#v", want, warnings)
			}
		}
		if cfg.MaxOperationsPerSecond != 0 || cfg.MaxDepth != DefaultMaxDepth || cfg.FloatPrecision != -1 {
			t.Fatalf("clamps not applied: %d %d %d", cfg.MaxOperationsPerSecond, cfg.MaxDepth, cfg.FloatPrecision)
		}

		cfg2 := DefaultConfig()
		cfg2.MaxOperationsPerSecond = 2000000
		cfg2.FloatPrecision = -5
		_ = cfg2.ValidateWithWarnings()
		if cfg2.MaxOperationsPerSecond != 1000000 {
			t.Fatalf("MaxOperationsPerSecond = %d, want 1000000", cfg2.MaxOperationsPerSecond)
		}
	})

	t.Run("customEscapesSanitized", func(t *testing.T) {
		// config.go ValidateWithWarnings: control/quote/backslash runes and quote-bearing
		// replacements are dropped with warnings.
		cfg := DefaultConfig()
		cfg.CustomEscapes = map[rune]string{
			'\n': "x",   // control rune: dropped
			'a':  `q"q`, // replacement contains a quote: dropped
			'b':  "<b>", // kept
		}
		warnings := cfg.ValidateWithWarnings()
		if len(warnings) < 2 {
			t.Fatalf("expected at least 2 CustomEscapes warnings, got %#v", warnings)
		}
		if _, ok := cfg.CustomEscapes['\n']; ok {
			t.Fatal("control rune entry must be dropped")
		}
		if _, ok := cfg.CustomEscapes['a']; ok {
			t.Fatal("quote-bearing entry must be dropped")
		}
		if cfg.CustomEscapes['b'] != "<b>" {
			t.Fatalf("kept entry = %q", cfg.CustomEscapes['b'])
		}
	})

	// customEscapesEscapeText rows drive validEscapeText (config.go) through every
	// backslash-shape branch: a replacement's backslashes must each start a COMPLETE
	// JSON escape sequence or the entry is dropped (it would be written verbatim into
	// a quoted JSON string).
	t.Run("customEscapesEscapeTextShapes", func(t *testing.T) {
		tests := []struct {
			name string
			esc  string // replacement text for rune 'e'
			kept bool
		}{
			{"no backslash kept", "<e>", true},
			{"complete simple escape kept", `\n`, true},
			{"escaped backslash kept", `\\`, true},
			{"complete unicode escape kept", `A`, true},
			{"unicode escape at end kept", `xA`, true},
			{"trailing lone backslash dropped", `x\`, false},
			{"unicode escape too short dropped", `\u41`, false},
			{"unicode escape bad hex dropped", `\u00ZZ`, false},
			{"unknown escape letter dropped", `\q`, false},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				cfg := DefaultConfig()
				cfg.CustomEscapes = map[rune]string{'e': tt.esc}
				_ = cfg.ValidateWithWarnings()
				if _, ok := cfg.CustomEscapes['e']; ok != tt.kept {
					t.Errorf("replacement %q kept=%v, want kept=%v", tt.esc, ok, tt.kept)
				}
			})
		}
	})
}

// TestPath_ConvertJSONNumber pins the number-conversion branches
// of numberPreservingDecoder.convertJSONNumber (path.go) — a pure function, so the overflow
// and odd-literal arms are exercised directly.
func TestPath_ConvertJSONNumber(t *testing.T) {
	tests := []struct {
		name  string
		in    string
		check func(t *testing.T, got any)
	}{
		{name: "scientific", in: "1e3", check: func(t *testing.T, got any) {
			if f, _ := got.(float64); f != 1000 {
				t.Fatalf("got %#v", got)
			}
		}},
		{name: "negativeSmallInt", in: "-42", check: func(t *testing.T, got any) {
			if n, _ := got.(int); n != -42 {
				t.Fatalf("got %#v", got)
			}
		}},
		{name: "manualParseAboveInt32", in: "3000000000", check: func(t *testing.T, got any) {
			if n, _ := got.(int64); n != 3000000000 {
				t.Fatalf("got %#v", got)
			}
		}},
		{name: "longParseInt32", in: "0000000005", check: func(t *testing.T, got any) {
			if n, _ := got.(int); n != 5 {
				t.Fatalf("got %#v", got)
			}
		}},
		{name: "longParseInt64", in: "10000000000", check: func(t *testing.T, got any) {
			if n, _ := got.(int64); n != 10000000000 {
				t.Fatalf("got %#v", got)
			}
		}},
		{name: "beyondInt64StaysNumber", in: "99999999999999999999999", check: func(t *testing.T, got any) {
			if _, ok := got.(Number); !ok {
				t.Fatalf("got %#v, want Number", got)
			}
		}},
		{name: "cleanFloatInt32", in: "42.0", check: func(t *testing.T, got any) {
			if n, _ := got.(int); n != 42 {
				t.Fatalf("got %#v", got)
			}
		}},
		{name: "cleanFloatInt64", in: "3000000000.0", check: func(t *testing.T, got any) {
			if n, _ := got.(int64); n != 3000000000 {
				t.Fatalf("got %#v", got)
			}
		}},
		{name: "cleanFloatHugeFallsToFloat", in: "99999999999999999999999.0", check: func(t *testing.T, got any) {
			if f, _ := got.(float64); f <= 0 {
				t.Fatalf("got %#v", got)
			}
		}},
		{name: "cleanFloatUnparseable", in: "1.0.0", check: func(t *testing.T, got any) {
			if _, ok := got.(Number); !ok {
				t.Fatalf("got %#v, want Number", got)
			}
		}},
		{name: "decimalUnparseable", in: "1.2.3", check: func(t *testing.T, got any) {
			if _, ok := got.(Number); !ok {
				t.Fatalf("got %#v, want Number", got)
			}
		}},
		{name: "scientificOverflow", in: "1e999999999999", check: func(t *testing.T, got any) {
			if _, ok := got.(Number); !ok {
				t.Fatalf("got %#v, want Number", got)
			}
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := decoderPreserve.convertJSONNumber(json.Number(tc.in))
			tc.check(t, got)
		})
	}

	t.Run("singleDigitArms", func(t *testing.T) {
		// path.go convertJSONNumber: single-digit fast path and non-digit
		// single-character literals keep Number identity.
		if got := decoderPreserve.convertJSONNumber(json.Number("7")); got != 7 {
			t.Fatalf("single digit = %#v", got)
		}
		if _, ok := decoderPreserve.convertJSONNumber(json.Number("-")).(Number); !ok {
			t.Fatal("lone minus must stay Number")
		}
	})
}

// TestProcessor_GovernanceAndLogging pins the processor governance,
// logging, and stats internals (processor.go, processor_lifecycle.go,
// processor_stats.go) that only fire under specific option combinations.
func TestProcessor_GovernanceAndLogging(t *testing.T) {
	ctx := context.Background()

	t.Run("newInvalidConfig", func(t *testing.T) {
		// NOTE: Config.Validate never returns an error today, so New's invalid-configuration arm
		// is defensive; this subtest pins that New(Config{}) constructions still succeed
		// for edge inputs.
		p, err := New(Config{})
		if err != nil {
			t.Fatalf("New(Config{}): %v", err)
		}
		p.Close()
	})

	t.Run("acquireSemaphoreUnlimited", func(t *testing.T) {
		// processor.go acquireSemaphore: a non-positive limit is unlimited.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		p.metrics.concurrencyLimit = 0
		if err := p.acquireSemaphore(); err != nil {
			t.Fatalf("acquireSemaphore: %v", err)
		}
	})

	t.Run("governedOpExhaustionAndMisuse", func(t *testing.T) {
		// processor.go beginGovernedOp: a saturated semaphore rejects and backs out
		// via abandonGovernedOp; endGovernedOp without begin is a tolerated no-op shape.
		p, err := New(Config{MaxConcurrency: 1})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		if err := p.acquireSemaphore(); err != nil {
			t.Fatalf("acquire: %v", err)
		}
		if err := p.beginGovernedOp(); err == nil {
			t.Fatal("expected concurrency rejection")
		}
		p.releaseSemaphore()
	})

	t.Run("logArms", func(t *testing.T) {
		// processor_logging.go logErrorExcluded/logOperation: sensitive-path
		// sanitization, truncation, and the slow-operation warning arm.
		p, err := New(Config{EnableMetrics: true})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()

		p.logErrorExcluded(ctx, "get", "users.password.x", &JsonsError{Err: ErrPathNotFound})
		p.logOperation(ctx, "get", strings.Repeat("a", 150), slowOperationThreshold+time.Hour)
		p.logOperation(ctx, "get", "a", time.Millisecond)
		p.putPathSegments(nil)

		if got := sanitizePath(strings.Repeat("a", 150)); len(got) > 100 {
			t.Fatalf("sanitizePath len = %d", len(got))
		}
		if got := sanitizeError(errors.New(strings.Repeat("x", 250))); len(got) > 210 {
			t.Fatalf("sanitizeError len = %d", len(got))
		}
		masked := maskQuotedSpans(`'` + strings.Repeat("s", 80) + `'`)
		if strings.Contains(masked, strings.Repeat("s", 80)) {
			t.Fatalf("maskQuotedSpans did not mask the long span: %q", masked)
		}
		if !strings.Contains(masked, "[REDACTED") && masked == `'`+strings.Repeat("s", 80)+`'` {
			t.Fatalf("maskQuotedSpans output unchanged: %q", masked)
		}
	})

	t.Run("processBatchArms", func(t *testing.T) {
		// processor_stats.go ProcessBatch: closed-processor rejection
		// and the delete dispatch arm.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_ = p.Close()
		if _, err := p.ProcessBatch(nil); err == nil {
			t.Fatal("expected closed-processor error")
		}

		p2, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p2.Close()
		results, err := p2.ProcessBatch([]BatchOperation{
			{Type: opNameDelete, JSONStr: `{"a":1}`, Path: "a"},
		})
		if err != nil {
			t.Fatalf("ProcessBatch: %v", err)
		}
		if len(results) != 1 || results[0].Error != nil {
			t.Fatalf("results = %#v", results)
		}
	})

	t.Run("warmupCacheArms", func(t *testing.T) {
		// processor_stats.go WarmupCache: closed processor, invalid JSON input,
		// invalid path accounting, and the cfg-forwarding Get call.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_ = p.Close()
		if _, err := p.WarmupCache(`{}`, []string{"a"}); err == nil {
			t.Fatal("expected closed-processor error")
		}

		p2, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p2.Close()
		if _, err := p2.WarmupCache("notjson", []string{"a"}); err == nil {
			t.Fatal("expected invalid-JSON error")
		}
		res, err := p2.WarmupCache(`{"a":1}`, []string{"a", strings.Repeat("b", 5000)}, Config{})
		if err != nil {
			t.Fatalf("WarmupCache: %v", err)
		}
		if res.Failed != 1 || res.Successful != 1 {
			t.Fatalf("warmup result = %#v", res)
		}
	})

	t.Run("checkRateLimitDisabled", func(t *testing.T) {
		// processor_stats.go checkRateLimit: disabled window returns nil.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		if err := p.checkRateLimit(); err != nil {
			t.Fatalf("checkRateLimit: %v", err)
		}
	})

	t.Run("getLoggerFallback", func(t *testing.T) {
		// processor_lifecycle.go getLogger: nil logger falls back to the package default
		// with the component attribute.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		p.SetLogger(nil)
		if p.getLogger() == nil {
			t.Fatal("getLogger must never return nil")
		}
	})

	t.Run("validCacheTypeMismatch", func(t *testing.T) {
		// path.go Valid: a corrupted cache entry is evicted and recomputed.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		opts, err := p.prepareOptions()
		if err != nil {
			t.Fatalf("prepareOptions: %v", err)
		}
		defer releaseConfig(opts)
		key, err := p.validateAndCacheKey("validate", `{"a":1}`, opts)
		if err != nil {
			t.Fatalf("validateAndCacheKey: %v", err)
		}
		p.setCachedResultInternal(key, "not-a-bool")
		valid, err := p.Valid(`{"a":1}`)
		if err != nil || !valid {
			t.Fatalf("Valid after eviction = %v, %v", valid, err)
		}
	})

	t.Run("parseAnyOnClosed", func(t *testing.T) {
		// path.go ParseAny: closed-processor rejection.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_ = p.Close()
		if _, err := p.ParseAny(`{}`); err == nil {
			t.Fatal("expected closed-processor error")
		}
	})

	t.Run("validPrepareOptionsAndInvalidJSON", func(t *testing.T) {
		// path.go Valid: invalid JSON surfaces an ErrInvalidJSON wrapper.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		if _, err := p.Valid("notjson"); err == nil {
			t.Fatal("expected invalid-JSON error")
		}
	})

	t.Run("parseArms", func(t *testing.T) {
		// path.go Parse: essential-validation error under SkipValidation (both
		// no-cfg and cfg paths) and the nil-target guard.
		p, err := New(Config{SkipValidation: true, MaxJSONSize: 10})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		var target any
		if err := p.Parse(strings.Repeat("a", 64), &target); err == nil {
			t.Fatal("expected size error on no-cfg Parse")
		}
		if err := p.Parse(strings.Repeat("a", 64), &target, Config{SkipValidation: true, MaxJSONSize: 10}); err == nil {
			t.Fatal("expected size error on cfg Parse")
		}

		p2, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p2.Close()
		if err := p2.Parse(`{"a":1}`, nil, Config{}); err == nil {
			t.Fatal("expected nil-target error")
		}
	})

	t.Run("getWithContextArms", func(t *testing.T) {
		// processor_get.go GetWithContext: the underlying Get failing and the post-operation
		// cancellation check (cancellation injected by a hook).
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		if _, err := p.GetWithContext(ctx, `{}`, "x.y"); err == nil {
			t.Fatal("expected Get error")
		}

		hookCtx, cancel := context.WithCancel(context.Background())
		p.AddHook(&HookFunc{BeforeFn: func(HookContext) error {
			cancel()
			return nil
		}})
		if _, err := p.GetWithContext(hookCtx, `{"a":1}`, "a"); err == nil {
			t.Fatal("expected context-cancelled error after operation")
		}
	})

	t.Run("preParseArms", func(t *testing.T) {
		// processor_get.go PreParse: invalid JSON and the parse-failure arm under SkipValidation.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		if _, err := p.PreParse("notjson"); err == nil {
			t.Fatal("expected invalid-JSON error")
		}

		p2, err := New(Config{SkipValidation: true})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p2.Close()
		if _, err := p2.PreParse("notjson"); err == nil {
			t.Fatal("expected parse error")
		}
	})

	t.Run("parsedArms", func(t *testing.T) {
		// processor_get.go GetFromParsed/SetFromParsed: path validation,
		// navigation failure, nil-parsed guard, and root replacement.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		parsed, err := p.PreParse(`{"a":1}`)
		if err != nil {
			t.Fatalf("PreParse: %v", err)
		}
		defer parsed.Release()

		longPath := strings.Repeat("a.", 4000) + "a"
		if _, err := p.GetFromParsed(parsed, longPath); err == nil {
			t.Fatal("expected path-length error")
		}
		if _, err := p.GetFromParsed(parsed, "x.y"); err == nil {
			t.Fatal("expected navigation error")
		}
		if _, err := p.SetFromParsed(nil, "a", 1); err == nil {
			t.Fatal("expected nil-parsed error")
		}
		if _, err := p.SetFromParsed(parsed, longPath, 1); err == nil {
			t.Fatal("expected path-length error")
		}
		np, err := p.SetFromParsed(parsed, "", 7)
		if err != nil {
			t.Fatalf("SetFromParsed root: %v", err)
		}
		if v, err := p.GetFromParsed(np, ""); err != nil || v != 7 {
			t.Fatalf("root replacement read-back = %v, %v", v, err)
		}
	})

	t.Run("getMultipleArms", func(t *testing.T) {
		// processor_get.go GetMultiple: rate limiting, invalid JSON, per-path
		// validation failure, and per-call parser delegation.
		p, err := New(Config{MaxOperationsPerSecond: 1})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		if _, err := p.GetMultiple(`{"a":1}`, []string{"a"}); err != nil {
			t.Fatalf("first GetMultiple: %v", err)
		}
		if _, err := p.GetMultiple(`{"a":1}`, []string{"a"}); err == nil {
			t.Fatal("expected rate-limit rejection on the immediate second call")
		}

		p2, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p2.Close()
		if _, err := p2.GetMultiple("notjson", []string{"a"}); err == nil {
			t.Fatal("expected invalid-JSON error")
		}
		if _, err := p2.GetMultiple(`{"a":1}`, []string{strings.Repeat("b", 5000)}); err == nil {
			t.Fatal("expected path validation error")
		}
		if _, err := p2.GetMultiple(`{"a":1}`, []string{"a"}, Config{CustomPathParser: passthroughPathParser{}}); err != nil {
			t.Fatalf("delegated GetMultiple: %v", err)
		}

		p3, err := New(Config{SkipValidation: true})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p3.Close()
		if _, err := p3.GetMultiple("notjson", []string{"a"}); err == nil {
			t.Fatal("expected parse error under SkipValidation")
		}
	})
}

// TestSchema pins the schema validation arms (encoding_schema.go): integer/boolean/null type
// checks, numeric bounds via Number forms, and the email-format validation branches.
func TestSchema(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	t.Run("typeArms", func(t *testing.T) {
		// encoding_schema.go validateType: integer forms across Go numeric
		// types, boolean and null checks.
		if !p.validateType(float64(3), "integer") || p.validateType(float64(3.5), "integer") {
			t.Fatal("float64 integer check failed")
		}
		if !p.validateType(float32(3), "integer") || p.validateType(float32(3.5), "integer") {
			t.Fatal("float32 integer check failed")
		}
		if !p.validateType(Number("3"), "integer") {
			t.Fatal("Number integer check failed")
		}
		if !p.validateType(json.Number("3"), "integer") {
			t.Fatal("json.Number integer check failed")
		}
		if !p.validateType(true, "boolean") || p.validateType(1, "boolean") {
			t.Fatal("boolean check failed")
		}
		if !p.validateType(nil, "null") || p.validateType(0, "null") {
			t.Fatal("null check failed")
		}
	})

	t.Run("numberValidationArms", func(t *testing.T) {
		// encoding_schema.go validateNumber: Number and json.Number values
		// with minimum/maximum bounds.
		lo, hi := 1.0, 10.0
		schema := NewSchema(SchemaConfig{Type: "number", Minimum: &lo, Maximum: &hi})
		errs := []ValidationError{}
		p.validateNumber(Number("50"), schema, "n", &errs)
		p.validateNumber(json.Number("50"), schema, "n", &errs)
		p.validateNumber(json.Number("junk"), schema, "n", &errs)
		p.validateNumber("not-a-number", schema, "n", &errs)
		if len(errs) < 2 {
			t.Fatalf("errs = %#v, want at least 2 violations", errs)
		}
	})

	t.Run("validateValueNilSchema", func(t *testing.T) {
		// encoding_schema.go validateValue: nil schema is a no-op.
		errs := []ValidationError{}
		p.validateValue(1, nil, "n", &errs, 0, DefaultMaxNestingDepth)
		if len(errs) != 0 {
			t.Fatalf("errs = %#v", errs)
		}
	})

	t.Run("emailArms", func(t *testing.T) {
		// encoding_schema.go validateEmailFormat: long local/domain, consecutive
		// dots, dotless domain, short TLD, and invalid characters.
		bad := []string{
			strings.Repeat("a", 70) + "@example.com", // local part too long
			"a@" + strings.Repeat("b", 300) + ".com", // domain too long
			"a@b..com",                               // consecutive dots
			"a@b",                                    // dotless domain
			"a@b.c",                                  // TLD too short
			"a b@example.com",                        // space in local part
		}
		for _, email := range bad {
			errs := []ValidationError{}
			p.validateEmailFormat(email, "email", &errs)
			if len(errs) == 0 {
				t.Fatalf("email %q: expected a validation error", email)
			}
		}
		errs := []ValidationError{}
		p.validateEmailFormat("user.name+tag@sub.example-co.org", "email", &errs)
		if len(errs) != 0 {
			t.Fatalf("valid email rejected: %#v", errs)
		}
	})

	t.Run("validateSchemaSkipValidation", func(t *testing.T) {
		// encoding_schema.go ValidateSchema: the SkipValidation essential arm.
		schema := &Schema{Type: "object"}
		p2, err := New(Config{SkipValidation: true, MaxJSONSize: 10})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p2.Close()
		if _, err := p2.ValidateSchema(strings.Repeat("a", 64), schema); err == nil {
			t.Fatal("expected size error")
		}
	})
}

// TestFormat pins Prettify/Compact/Indent branches (encoding_format.go):
// empty-container inlining, cache-type-mismatch eviction, invalid-input
// rejection, and the Indent validation arms.
func TestFormat(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	t.Run("emptyContainersInline", func(t *testing.T) {
		// encoding_format.go appendIndentJSON: empty containers render inline.
		got, err := p.Prettify(`{"a":{},"b":[]}`)
		if err != nil {
			t.Fatalf("Prettify: %v", err)
		}
		if !strings.Contains(got, `"a": {}`) || !strings.Contains(got, `"b": []`) {
			t.Fatalf("Prettify = %q", got)
		}
	})

	t.Run("cacheTypeMismatchEviction", func(t *testing.T) {
		// encoding_format.go Prettify/Compact: corrupted cache entries are evicted
		// and the value recomputed.
		doc := `{"k":1}`
		opts, err := p.prepareOptions()
		if err != nil {
			t.Fatalf("prepareOptions: %v", err)
		}
		defer releaseConfig(opts)
		for _, op := range []string{"pretty", "compact"} {
			key, err := p.validateAndCacheKey(op, doc, opts)
			if err != nil {
				t.Fatalf("validateAndCacheKey(%s): %v", op, err)
			}
			p.setCachedResultInternal(key, 12345)
		}
		if _, err := p.Prettify(doc); err != nil {
			t.Fatalf("Prettify: %v", err)
		}
		if _, err := p.Compact(doc); err != nil {
			t.Fatalf("Compact: %v", err)
		}
	})

	t.Run("invalidJSONRejected", func(t *testing.T) {
		// encoding_format.go Prettify/Compact: malformed input is rejected.
		if _, err := p.Prettify("notjson"); err == nil {
			t.Fatal("expected Prettify error")
		}
		if _, err := p.Compact("notjson"); err == nil {
			t.Fatal("expected Compact error")
		}
		if _, err := p.CompactString("notjson"); err == nil {
			t.Fatal("expected CompactString error")
		}
	})

	t.Run("indentArms", func(t *testing.T) {
		// encoding_format.go Indent: SkipValidation essential size check
		// and malformed input rejection.
		var buf bytes.Buffer
		if err := p.Indent(&buf, []byte("notjson"), "", "  "); err == nil {
			t.Fatal("expected Indent error for invalid JSON")
		}

		p2, err := New(Config{SkipValidation: true, MaxJSONSize: 10})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p2.Close()
		if err := p2.Indent(&buf, []byte(strings.Repeat("a", 64)), "", "  "); err == nil {
			t.Fatal("expected size error under SkipValidation")
		}
	})
}

// TestSecurity pins the security scanner arms (security.go): sampling
// density checks across string regions, the rolling-window scan on large
// documents, sensitive-data recursion, and the structure-limit gates.
func TestSecurity(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	t.Run("densityRegions", func(t *testing.T) {
		// security.go hasSuspiciousCharacterDensity: the beginning, middle,
		// end, and distributed-density true arms, plus the clean false arm.
		fill := strings.Repeat("x", 400)
		begin := `{"a":"<<<<>>>>()();===="}` + strings.Repeat(fill, 8)
		if !p.securityValidator.hasSuspiciousCharacterDensity(begin) {
			t.Fatal("dense beginning must be flagged")
		}
		mid := `{"` + fill + `":"` + fill + `","` + strings.Repeat("y", 1500) + `<<<<>>>>()()` + `":"` + fill + `"}` + fill
		if !p.securityValidator.hasSuspiciousCharacterDensity(mid) {
			t.Fatal("dense middle must be flagged")
		}
		end := fill + `{"a":"` + fill + `<<<<>>>>()();===="`
		if !p.securityValidator.hasSuspiciousCharacterDensity(end) {
			t.Fatal("dense end must be flagged")
		}
		if p.securityValidator.hasSuspiciousCharacterDensity(`{"a":1,"b":[1,2,3]}`) {
			t.Fatal("clean JSON must not be flagged")
		}
		if p.securityValidator.hasSuspiciousCharacterDensity("") {
			t.Fatal("empty input must not be flagged")
		}
	})

	t.Run("rollingWindowLargeDoc", func(t *testing.T) {
		// security.go scanWithRollingWindow: a document well beyond twice the scan window forces
		// multiple overlapping windows; the dangerous pattern straddles a boundary region
		// but sits inside one window.
		big := `{"k":"` + strings.Repeat("x", securityScanWindowSize*3) + `};};--;;("`
		if err := p.securityValidator.scanWithRollingWindow(big); err != nil {
			t.Fatalf("benign large doc must scan clean: %v", err)
		}
		// The dangerous payload sits OUTSIDE any JSON string: matches inside quoted strings
		// are context-exempt, so it must trail the document.
		hostile := `{"k":"` + strings.Repeat("x", securityScanWindowSize*3) + `"} eval(function(){})`
		if err := p.securityValidator.scanWithRollingWindow(hostile); err == nil {
			t.Fatal("dangerous pattern in a late window must be caught")
		}
	})

	t.Run("sensitiveDataRecursive", func(t *testing.T) {
		// security.go containsSensitiveDataRecursive: map[any]any walk and the depth cap arm.
		if p.securityValidator.containsSensitiveDataRecursive(map[string]any{"a": 1}, 0, 8) {
			t.Fatal("clean data must not be flagged")
		}
		if p.securityValidator.containsSensitiveDataRecursive(map[string]any{"password": "x"}, 99, 8) {
			t.Fatal("beyond the depth cap the walk must report false")
		}
		// Large arrays (>500 elements) use head/tail/sampling: a sensitive
		// element in the TAIL window is still detected.
		bigArr := make([]any, 600)
		for i := range bigArr {
			bigArr[i] = i
		}
		if p.securityValidator.containsSensitiveDataRecursive(bigArr, 0, 16) {
			t.Fatal("numeric array must be clean")
		}
		bigArr[590] = "password"
		if !p.securityValidator.containsSensitiveDataRecursive(bigArr, 0, 16) {
			t.Fatal("sensitive element in the tail window must be detected")
		}
	})

	t.Run("structureLimits", func(t *testing.T) {
		// security.go structure limits: object-key and array-element caps
		// are enforced during validation.
		pSmall, err := New(Config{MaxObjectKeys: 2, MaxArrayElements: 2})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer pSmall.Close()
		if _, err := pSmall.Get(`{"a":1,"b":2,"c":3}`, "a"); err == nil {
			t.Fatal("expected object-key limit error")
		}
		if _, err := pSmall.Get(`{"a":[1,2,3]}`, "a"); err == nil {
			t.Fatal("expected array-element limit error")
		}
	})
}

// TestAPI_PackageLevel pins the package-level delegation arms (api.go)
// that the processor-level tables skip.
func TestAPI_PackageLevel(t *testing.T) {
	doc := `{"a":1}`

	t.Run("statsAndHealth", func(t *testing.T) {
		// api.go GetStats/GetHealthStatus: package-level accessors run
		// against the default processor.
		_ = GetStats()
		hs := GetHealthStatus()
		if hs.Checks == nil {
			t.Fatal("health status must carry the checks map")
		}
	})

	t.Run("errorDelegations", func(t *testing.T) {
		// api.go withProcessor/withProcessorStringResult/withTypedGetter error
		// arms via malformed input.
		if _, err := Get("notjson", "a"); err == nil {
			t.Fatal("expected Get error")
		}
		if _, err := CompactString("notjson"); err == nil {
			t.Fatal("expected CompactString error")
		}
		if GetInt("notjson", "a") != 0 {
			t.Fatal("GetInt on invalid JSON must return the zero value")
		}
		if GetString("notjson", "a") != "" {
			t.Fatal("GetString on invalid JSON must return the zero value")
		}
	})

	t.Run("specialForms", func(t *testing.T) {
		// api.go SafeGet / SetMultipleCreate / HTMLEscape / Valid.
		res := SafeGet(doc, "a")
		if !res.Ok() || res.Value != float64(1) {
			t.Fatalf("SafeGet = %#v", res)
		}
		if _, err := SetMultipleCreate(`{}`, map[string]any{"x.y": 5}); err != nil {
			t.Fatalf("SetMultipleCreate: %v", err)
		}
		var buf bytes.Buffer
		HTMLEscape(&buf, []byte(`<a>&`))
		if !strings.Contains(buf.String(), "\\u003c") {
			t.Fatalf("HTMLEscape output = %q", buf.String())
		}
		if !Valid([]byte(doc)) {
			t.Fatal("Valid must accept well-formed JSON")
		}
	})

	t.Run("customEscapesEqualArms", func(t *testing.T) {
		// api.go customEscapesEqual: nil, equal, and mismatched maps.
		if !customEscapesEqual(nil, nil) {
			t.Fatal("nil maps must compare equal")
		}
		m1 := map[rune]string{'a': "<"}
		m2 := map[rune]string{'a': "<"}
		if !customEscapesEqual(m1, m2) {
			t.Fatal("equal maps must compare equal")
		}
		if customEscapesEqual(m1, nil) || customEscapesEqual(nil, m1) {
			t.Fatal("nil vs non-nil must not compare equal")
		}
		if customEscapesEqual(m1, map[rune]string{'b': "<"}) {
			t.Fatal("different keys must not compare equal")
		}
		if customEscapesEqual(m1, map[rune]string{'a': ">"}) {
			t.Fatal("different values must not compare equal")
		}
	})
}

// TestJsonsErrorDisplayCap pins the GEN-001 must-fix: Error() display-
// truncates caller-supplied data (Path, Message); the structured fields keep
// the full values so errors.Is matching and JSON serialization are unaffected.
func TestJsonsErrorDisplayCap(t *testing.T) {
	t.Run("LongValuesCapped", func(t *testing.T) {
		longPath := strings.Repeat("p", 5000)
		longMsg := strings.Repeat("m", 5000)
		err := &JsonsError{Op: "get", Path: longPath, Message: longMsg, Err: ErrPathNotFound}

		text := err.Error()
		// Op + framing + both capped spans (truncateString appends "...").
		if len(text) > 2*errDisplayMaxLen+120 {
			t.Errorf("Error() = %d bytes, want bounded display output", len(text))
		}
		if err.Path != longPath || err.Message != longMsg {
			t.Errorf("structured fields mutated: Path=%d bytes, Message=%d bytes, want untouched",
				len(err.Path), len(err.Message))
		}
		if !errors.Is(err, ErrPathNotFound) {
			t.Errorf("errors.Is broken by the display cap")
		}
	})

	t.Run("ShortValuesUnchanged", func(t *testing.T) {
		err := &JsonsError{Op: "op", Path: "a.b", Message: "boom"}
		want := "JSON op failed at path 'a.b': boom"
		if got := err.Error(); got != want {
			t.Errorf("Error() = %q, want %q", got, want)
		}
	})
}

// TestNewJSONLLineValidator_Arms pins the validator builder's decision table
// and the mandatory cache-disable (a caching validator would pin every line's
// string until GC).
func TestNewJSONLLineValidator_Arms(t *testing.T) {
	off := DefaultConfig()
	if v := newJSONLLineValidator(&off); v != nil {
		t.Errorf("scan off: got %v, want nil", v)
	}
	skip := DefaultConfig()
	skip.JSONLLineSecurityScan = true
	skip.SkipValidation = true
	if v := newJSONLLineValidator(&skip); v != nil {
		t.Errorf("SkipValidation: got %v, want nil", v)
	}
	on := DefaultConfig()
	on.JSONLLineSecurityScan = true
	v := newJSONLLineValidator(&on)
	if v == nil {
		t.Fatal("scan on: got nil validator")
	}
	if v.cache.Load() != disabledValidationCache {
		t.Error("validation cache not disabled")
	}
}
