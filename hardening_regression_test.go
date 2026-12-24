package json

// Regression tests for the 2026-12-24 production-hardening audit round (security + correctness
// fixes across the cache, errors, helpers, path-engine, file, and encoding layers). Each test
// pins the FIXED behavior; see changes.log for the fix list.

import (
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/cybergodev/json/internal"
)

// ----------------------------------------------------------------------------
// ForeachReturn panic contract (was: half-mutated document returned with nil error)
// ----------------------------------------------------------------------------

func TestForeachReturn_PanicSurfacesError(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	doc := `[{"id":1},{"id":2},{"id":3}]`
	calls := 0
	result, err := p.ForeachReturn(doc, func(key any, item *IterableValue) {
		calls++
		if calls == 2 {
			panic("boom in callback")
		}
	})
	if err == nil {
		t.Fatal("ForeachReturn must surface a panicking callback as an error, not re-encode the half-mutated tree")
	}
	if result != doc {
		t.Errorf("ForeachReturn on callback panic must return the ORIGINAL input, got %q", result)
	}
	if calls != 2 {
		t.Errorf("iteration should stop at the panicking element, calls = %d", calls)
	}

	// Package-level form inherits the contract via delegation.
	calls = 0
	result, err = ForeachReturn(doc, func(key any, item *IterableValue) {
		calls++
		if calls == 1 {
			panic("pkg boom")
		}
	})
	if err == nil || result != doc {
		t.Errorf("package-level ForeachReturn: err=%v result=%q, want error + original input", err, result)
	}

	// Control: a completed run still returns the mutated document.
	final, err := p.ForeachReturn(`[1,2]`, func(key any, item *IterableValue) {})
	if err != nil || final != `[1,2]` {
		t.Errorf("clean ForeachReturn regressed: err=%v result=%q", err, final)
	}
}

// ----------------------------------------------------------------------------
// FromParsed family honors a per-call CustomPathParser (delegation)
// ----------------------------------------------------------------------------

// auditR2Parser maps "custom:<key>" paths to a single property segment — a grammar the
// built-in parser cannot resolve, proving delegation actually engaged the per-call parser.
type auditR2Parser struct{}

func (auditR2Parser) ParsePath(path string) ([]internal.PathSegment, error) {
	const prefix = "custom:"
	if !strings.HasPrefix(path, prefix) {
		return nil, fmt.Errorf("not a custom path: %q", path)
	}
	return []internal.PathSegment{{Type: internal.PropertySegment, Key: strings.TrimPrefix(path, prefix)}}, nil
}

func TestFromParsed_PerCallCustomParserDelegated(t *testing.T) {
	p, err := New(DefaultConfig()) // no baked parser
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	parsed, err := p.PreParse(`{"orders":[1,2]}`)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{CustomPathParser: auditR2Parser{}}

	// GetFromParsed: the per-call parser grammar must resolve, not surface ErrPathNotFound
	// from the built-in grammar treating "custom" as a literal key.
	val, err := p.GetFromParsed(parsed, "custom:orders", cfg)
	if err != nil {
		t.Fatalf("GetFromParsed must honor a per-call CustomPathParser: %v", err)
	}
	if arr, ok := val.([]any); !ok || len(arr) != 2 {
		t.Errorf("GetFromParsed returned %T %v, want the orders array", val, val)
	}

	// SetFromParsed: without delegation the built-in grammar planted literal "$"-style keys;
	// with delegation the write must land on the custom grammar's target.
	out, err := p.SetFromParsed(parsed, "custom:orders", 9, cfg)
	if err != nil {
		t.Fatalf("SetFromParsed must honor a per-call CustomPathParser: %v", err)
	}
	got, err := p.GetFromParsed(out, "custom:orders", cfg)
	if err != nil {
		t.Fatalf("follow-up read failed: %v", err)
	}
	if num, ok := got.(int); !ok || num != 9 {
		// FromParsed plants values verbatim (no JSON round-trip), so a Go int stays int.
		t.Errorf("SetFromParsed wrote %T %v, want 9 at custom:orders", got, got)
	}
}

// ----------------------------------------------------------------------------
// Digit-string object keys: Set parity with Get/Delete
// ----------------------------------------------------------------------------

func TestSet_DigitStringObjectKeyParity(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	cases := []struct {
		name string
		path string
	}{
		{"dot", "a.0"},
		{"bracket", "a[0]"},
		{"pointer", "/a/0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Get reads the digit-string key (pre-existing fallback)...
			doc := `{"a":{"0":"x"}}`
			val, err := p.Get(doc, tc.path)
			if err != nil || val != "x" {
				t.Fatalf("Get parity baseline broken: err=%v val=%v", err, val)
			}
			// ...so Set must be able to write it (previously: "cannot set array index").
			out, err := p.Set(doc, tc.path, "y")
			if err != nil {
				t.Fatalf("Set on digit-string object key must succeed like Get/Delete: %v", err)
			}
			val, err = p.Get(out, tc.path)
			if err != nil || val != "y" {
				t.Errorf("Set did not land: err=%v val=%v, out=%s", err, val, out)
			}

			// Full round-trip: Delete via the SAME syntax must remove the key the Set wrote
			// (the engine's map-case fallback is exists-gated for every op).
			deleted, err := p.Delete(out, tc.path)
			if err != nil {
				t.Fatalf("Delete parity broken for %q: %v", tc.path, err)
			}
			if deleted != `{"a":{}}` {
				t.Errorf("Delete did not remove the key: %s", deleted)
			}
		})
	}

	// Intermediate numeric index on a map: Get and Set must both navigate into the
	// digit-string key ("a[0].b" reaches {"a":{"0":{"b":1}}}).
	nested := `{"a":{"0":{"b":1}}}`
	if val, err := p.Get(nested, "a[0].b"); err != nil || val != float64(1) {
		t.Fatalf("intermediate digit-key Get broken: err=%v val=%v", err, val)
	}
	out, err := p.Set(nested, "a[0].b", 2)
	if err != nil {
		t.Fatalf("intermediate digit-key Set must navigate like Get: %v", err)
	}
	if val, err := p.Get(out, "a[0].b"); err != nil || val != float64(2) {
		t.Errorf("intermediate digit-key Set did not land: err=%v val=%v out=%s", err, val, out)
	}

	// Distributed semantics preserved on the ENGINE route for maps WITHOUT the digit key:
	// SetFromParsed always uses the engine, whose exists-gated fallback leaves the
	// distributed index write untouched. (The plain Set route funnels trailing index segments
	// through the walker, which previously ERRORED on maps — it now writes the digit key, the
	// round-trip-consistent behavior; the two routes keep their own documented contracts.)
	dist := `{"root":{"a":{"k1":[1,2],"k2":[3,4]}}}`
	parsedDist, err := p.PreParse(dist)
	if err != nil {
		t.Fatal(err)
	}
	outDistParsed, err := p.SetFromParsed(parsedDist, "root.a[0]", 9)
	if err != nil {
		t.Fatalf("engine-route distributed index Set regressed: %v", err)
	}
	outDist, err := p.Encode(outDistParsed.Data())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(outDist), `"k1":[9,2]`) || !strings.Contains(string(outDist), `"k2":[9,4]`) {
		t.Errorf("distributed write must hit every array value's index 0, got %s", outDist)
	}

	// Engine route with the digit key present: exists-gated write/delete on the key, sibling
	// values untouched.
	withKey := `{"root":{"a":{"0":"x","k":[1,2]}}}`
	parsedKey, err := p.PreParse(withKey)
	if err != nil {
		t.Fatal(err)
	}
	outKeyParsed, err := p.SetFromParsed(parsedKey, "root.a[0]", "y")
	if err != nil {
		t.Fatalf("engine-route digit-key Set regressed: %v", err)
	}
	outKey, err := p.Encode(outKeyParsed.Data())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(outKey), `"0":"y"`) || !strings.Contains(string(outKey), `"k":[1,2]`) {
		t.Errorf("engine-route digit-key write must address the key without distributing, got %s", outKey)
	}
	deletedJSON, err := p.Delete(`{"root":{"a":{"0":"x","k":[1,2]}}}`, "root.a[0]")
	if err != nil {
		t.Fatalf("engine-route digit-key Delete regressed: %v", err)
	}
	if strings.Contains(deletedJSON, `"0":`) {
		t.Errorf("engine-route digit-key Delete must remove the key, got %s", deletedJSON)
	}
	if !strings.Contains(deletedJSON, `"k":[1,2]`) {
		t.Errorf("engine-route digit-key Delete must keep siblings, got %s", deletedJSON)
	}

	// Arrays keep array semantics: index syntax on a real array writes the element.
	out, err = p.Set(`{"a":[10,20]}`, "a.0", 99)
	if err != nil {
		t.Fatalf("Set on a real array regressed: %v", err)
	}
	if val, _ := p.Get(out, "a.0"); val != float64(99) {
		t.Errorf("array element write regressed: %s", out)
	}

	// Timestamp-style large digit keys still resolve through the map fallback.
	big := `{"payments":{"1735027200":{"amt":1}}}`
	if val, err := p.Get(big, "payments.1735027200.amt"); err != nil || val != float64(1) {
		t.Fatalf("large digit-string key lookup regressed: err=%v val=%v", err, val)
	}
}

// ----------------------------------------------------------------------------
// Wildcard Set on an empty container fails loudly (was: silent success, zero writes)
// ----------------------------------------------------------------------------

func TestSet_WildcardEmptyContainerRejected(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	cases := []struct {
		name string
		doc  string
		path string
	}{
		{"empty array terminal", `{"payments":[]}`, "payments[*].status"},
		{"empty array direct", `{"a":[]}`, "a[*]"},
		{"empty map terminal", `{"a":{}}`, "a[*].b"},
		{"empty map direct", `{"a":{}}`, "a[*]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := p.Set(tc.doc, tc.path, "x")
			if err == nil {
				t.Fatalf("Set through [*] on an empty container must error (silent no-op = silent data loss); out=%s", out)
			}
			if out != tc.doc {
				t.Errorf("failed Set must return the original document, got %s", out)
			}
		})
	}

	// SetMultiple shares the engine — batch callers get the same loud failure.
	if _, err := p.SetMultiple(`{"payments":[]}`, map[string]any{"payments[*].status": "x"}); err == nil {
		t.Error("SetMultiple must surface the empty-wildcard error too")
	}

	// Controls: non-empty containers still succeed, and DELETE of an empty container stays a
	// success (delete-nothing is a no-op, matching the slice-delete contract).
	if _, err := p.Set(`{"a":[1,2]}`, "a[*]", 9); err != nil {
		t.Errorf("non-empty wildcard Set regressed: %v", err)
	}
	if _, err := p.Delete(`{"a":[]}`, "a[*]"); err != nil {
		t.Errorf("wildcard Delete on an empty container must stay a no-op success: %v", err)
	}
}

// ----------------------------------------------------------------------------
// GetString/GetTyped[string]: containers fail to the default (no fmt rendering)
// ----------------------------------------------------------------------------

func TestGetString_ContainerFailsToDefault(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	doc := `{"obj":{"total":100},"arr":["a","b"],"scalar":"ok","one":["solo"]}`
	if got := p.GetString(doc, "obj", "DEFAULT"); got != "DEFAULT" {
		t.Errorf(`GetString(map) = %q, want the default (was fmt rendering "map[total:100]")`, got)
	}
	if got := p.GetString(doc, "arr", "DEFAULT"); got != "DEFAULT" {
		t.Errorf("GetString(array) = %q, want the default", got)
	}
	if got := p.GetString(doc, "scalar", "DEFAULT"); got != "ok" {
		t.Errorf("GetString(scalar) regressed: %q", got)
	}
	// Single-element arrays keep the documented unwrap.
	if got := p.GetString(doc, "one"); got != "solo" {
		t.Errorf("GetString(single-element array) regressed: %q", got)
	}
	// GetTyped shares the funnel.
	if v := GetTyped[string](doc, "obj", "DEFAULT"); v != "DEFAULT" {
		t.Errorf("GetTyped[string] on a map must fall to the default, got %q", v)
	}
	if v := GetTyped[string](doc, "scalar"); v != "ok" {
		t.Errorf("GetTyped[string] on a scalar regressed: %q", v)
	}
}

// ----------------------------------------------------------------------------
// ValidatePath depth seeding: bracket/pointer-leading paths accept the full 100 segments
// ----------------------------------------------------------------------------

func TestValidatePath_DepthSeedingParity(t *testing.T) {
	hundred := func(sep func(int) string) string {
		var b strings.Builder
		for i := 0; i < 100; i++ {
			b.WriteString(sep(i))
		}
		return b.String()
	}

	// Pointer with exactly 100 segments: parser accepts, validator must too (was 101-counted).
	pointer := hundred(func(i int) string { return "/s" })
	if err := internal.ValidatePath(pointer); err != nil {
		t.Errorf("ValidatePath(100-segment pointer) must pass: %v", err)
	}
	pointer101 := pointer + "/s"
	if err := internal.ValidatePath(pointer101); err == nil {
		t.Error("ValidatePath(101-segment pointer) must fail")
	}

	// Bracket-leading with exactly 100 segments.
	bracket := hundred(func(i int) string { return "[0]" })
	if err := internal.ValidatePath(bracket); err != nil {
		t.Errorf("ValidatePath(100-segment bracket-leading) must pass: %v", err)
	}
	if err := internal.ValidatePath(bracket + "[0]"); err == nil {
		t.Error("ValidatePath(101-segment bracket-leading) must fail")
	}

	// Dot path depth contract unchanged (leading property counts as segment 1).
	dot := hundred(func(i int) string { return "a." })
	if err := internal.ValidatePath(strings.TrimSuffix(dot, ".")); err != nil {
		t.Errorf("ValidatePath(100-segment dot) must pass: %v", err)
	}
}

// ----------------------------------------------------------------------------
// Caller-registered dangerous patterns block on ANY occurrence (no word-boundary exemption)
// ----------------------------------------------------------------------------

func TestCustomDangerousPattern_AnyMatch(t *testing.T) {
	pan := "4111111111111111"
	cfg := DefaultConfig()
	cfg.AdditionalDangerousPatterns = []DangerousPattern{{Pattern: pan, Name: "PAN"}}

	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	// One padding character before the PAN previously shielded the only occurrence.
	if _, err := p.Get(fmt.Sprintf(`{"memo":"x%s","amount":1}`, pan), "amount"); err == nil {
		t.Error("a caller-registered pattern must block on ANY occurrence (padded PAN was declined)")
	}
	if _, err := p.Get(fmt.Sprintf(`{"memo":"%sx","amount":1}`, pan), "amount"); err == nil {
		t.Error("trailing padding must not shield a caller-registered pattern either")
	}
	if _, err := p.Get(`{"memo":"clean","amount":1}`, "amount"); err != nil {
		t.Errorf("clean document must stay clean: %v", err)
	}

	// Built-in keyword exemption unchanged: "setTimeout(" inside "mySetTimeout(" stays clean.
	if _, err := p.Get(`{"code":"mySetTimeout(fn)"}`, "code"); err != nil {
		t.Errorf("built-in word-boundary exemption must survive: %v", err)
	}
	// ...but a standalone built-in keyword still fires.
	if _, err := p.Get(`{"code":"setTimeout(fn)"}`, "code"); err == nil {
		t.Error("standalone built-in keyword must still be rejected")
	}
}

// ----------------------------------------------------------------------------
// SafeError: non-sentinel causes never reach client output
// ----------------------------------------------------------------------------

func TestSafeError_FileErrorsRedacted(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "real-name-does-not-matter.json")

	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	_, err = p.LoadFromFile(secret)
	if err == nil {
		t.Fatal("LoadFromFile of a missing file must fail")
	}
	got := SafeError(err)
	if got != "failed to open file" {
		t.Errorf("SafeError(file open failure) = %q, want the static Message fallback", got)
	}
	if strings.Contains(got, dir) || strings.Contains(got, ".json") {
		t.Errorf("SafeError leaked the filesystem path: %q", got)
	}
	// The operator channel keeps the full cause (resolved path + reason).
	if !strings.Contains(err.Error(), dir) {
		t.Errorf("Error() must keep the operator-facing detail: %q", err.Error())
	}

	// Sentinel causes still pass through verbatim.
	if got := SafeError(newOperationError("get", "msg", ErrPathNotFound)); got != "path not found" {
		t.Errorf("SafeError(sentinel cause) = %q, want the sentinel text", got)
	}
}

// ----------------------------------------------------------------------------
// Unix deny list: classic persistence vectors blocked, /etc contract preserved
// ----------------------------------------------------------------------------

func TestCriticalUnixDirs_PersistenceVectors(t *testing.T) {
	blocked := []string{
		"/etc/ld.so.preload", "/etc/rc.local", "/etc/environment", "/etc/profile",
		"/etc/exports", "/etc/anacrontab", "/etc/inetd.conf",
		"/etc/apt/sources.list", "/etc/yum.repos.d/extra.repo",
		"/etc/rc.d/rc.local", "/etc/xinetd.d/telnet",
	}
	for _, path := range blocked {
		if err := validateUnixPath(path); err == nil {
			t.Errorf("validateUnixPath(%q) must be blocked", path)
		}
	}
	// Documented contract: /etc itself is not blocked — ordinary JSON configs stay readable.
	allowed := []string{"/etc/myconfig.json", "/etc/app/settings.json"}
	for _, path := range allowed {
		if err := validateUnixPath(path); err != nil {
			t.Errorf("validateUnixPath(%q) must stay allowed: %v", path, err)
		}
	}
}

// ----------------------------------------------------------------------------
// Parse cache honors the sensitive-data policy (was: whole document cached unconditionally)
// ----------------------------------------------------------------------------

func TestParseCache_SensitiveDataExcluded(t *testing.T) {
	p, err := New(DefaultConfig()) // EnableCache on by default
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	sensitiveDoc := `{"card_number":"4111111111111111","name":"x"}`
	if _, err := p.Get(sensitiveDoc, "name"); err != nil {
		t.Fatal(err)
	}
	key := p.createCacheKeyWithHash("parse", hashStringToUint64(sensitiveDoc), "", nil)
	if _, ok := p.cache.Get(key); ok {
		t.Error("parse entry for a document with sensitive keys must NOT be cached")
	}

	cleanDoc := `{"card_holder":"safe","name":"x"}`
	if _, err := p.Get(cleanDoc, "name"); err != nil {
		t.Fatal(err)
	}
	key2 := p.createCacheKeyWithHash("parse", hashStringToUint64(cleanDoc), "", nil)
	if _, ok := p.cache.Get(key2); !ok {
		t.Error("parse entry for a clean document must still be cached")
	}

	// PreParse shares the gate.
	if _, err := p.PreParse(sensitiveDoc); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.cache.Get(key); ok {
		t.Error("PreParse must not cache the parsed sensitive document either")
	}
}

// ----------------------------------------------------------------------------
// IncludeNulls=false drops boxed typed nils (map values, interface struct fields)
// ----------------------------------------------------------------------------

func TestEncode_IncludeNullsDropsTypedNilCarriers(t *testing.T) {
	cfg := DefaultConfig()
	cfg.IncludeNulls = false

	m := map[string]any{
		"untyped": nil,
		"intPtr":  (*int)(nil),
		"nilSl":   []string(nil),
		"nilMap":  map[string]int(nil),
		"kept":    1,
	}
	out, err := Marshal(m, cfg)
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	if got != `{"kept":1}` {
		t.Errorf("IncludeNulls=false must drop typed nil carriers uniformly, got %s", got)
	}

	// Struct with an interface-typed nil field.
	type row struct {
		Note any     `json:"note"`
		ID   int     `json:"id"`
		Opt  *string `json:"opt"`
	}
	out, err = Marshal(row{ID: 7}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `{"id":7}` {
		t.Errorf("struct null carriers must drop too, got %s", out)
	}

	// Control: IncludeNulls=true (default) keeps them.
	cfg.IncludeNulls = true
	out, err = Marshal(m, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"intPtr":null`) {
		t.Errorf("IncludeNulls=true must keep nulls, got %s", out)
	}
}

// ----------------------------------------------------------------------------
// Decoder.Decode with UseNumber merges into map accumulators (stdlib parity)
// ----------------------------------------------------------------------------

func TestDecoderUseNumber_MapMergeSemantics(t *testing.T) {
	dec := NewDecoder(strings.NewReader(`{"amt":5}`))
	dec.UseNumber()

	m := map[string]any{"seq": "prev"}
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	if len(m) != 2 || m["seq"] != "prev" {
		t.Errorf("UseNumber Decode must MERGE into an existing map (stdlib parity), got %v", m)
	}
	if n, ok := m["amt"].(Number); !ok || n.String() != "5" {
		t.Errorf("merged value must be a Number, got %T %v", m["amt"], m["amt"])
	}

	// {} must not wipe the accumulator.
	dec2 := NewDecoder(strings.NewReader(`{}`))
	dec2.UseNumber()
	m2 := map[string]any{"seq": "prev"}
	if err := dec2.Decode(&m2); err != nil {
		t.Fatal(err)
	}
	if len(m2) != 1 || m2["seq"] != "prev" {
		t.Errorf("UseNumber Decode of {} must keep existing entries, got %v", m2)
	}

	// Slice replace semantics unchanged (stdlib truncates/extends to the decoded array).
	dec3 := NewDecoder(strings.NewReader(`[1,2]`))
	dec3.UseNumber()
	s := []any{"keep"}
	if err := dec3.Decode(&s); err != nil {
		t.Fatal(err)
	}
	if len(s) != 2 {
		t.Errorf("slice replace semantics changed, got %v", s)
	}
	if _, ok := s[0].(Number); !ok {
		t.Errorf("decoded slice elements must be Numbers, got %T", s[0])
	}
}

// ----------------------------------------------------------------------------
// Cache admission gate: memory ceiling enforced by byte-based refusal
// (unit tests for the CacheManager live in internal/cache_gate_test.go)
// ----------------------------------------------------------------------------

func TestCacheAdmissionGate_EndToEndBounded(t *testing.T) {
	p, err := New(DefaultConfig()) // MaxCacheSize 128 → 64MB estimate ceiling
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	// Each document parses to an ~8MB value; 40 of them ≈ 320MB would blow the ceiling
	// without the byte-based admission gate.
	big := strings.Repeat("x", 8<<20)
	for i := 0; i < 40; i++ {
		doc := fmt.Sprintf(`{"id":%d,"blob":"%s"}`, i, big)
		if _, err := p.Get(doc, "id"); err != nil {
			t.Fatalf("Get %d failed: %v", i, err)
		}
	}
	// Sanity: the processor is still usable (no OOM/cache corruption from the gate).
	if _, err := p.Get(`{"id":999}`, "id"); err != nil {
		t.Fatalf("post-flood Get failed: %v", err)
	}
}

// OS-shaped errors that are NOT wrapped in JsonsError (the JSONL engines wrap open failures in
// plain fmt.Errorf) must still be redacted by SafeError's fallback.
func TestSafeError_PlainOSErrorRedacted(t *testing.T) {
	pathErr := &fs.PathError{Op: "open", Path: "/srv/secret/real/path.json", Err: fs.ErrPermission}
	got := SafeError(pathErr)
	if got != "file operation failed" {
		t.Errorf("SafeError(plain *fs.PathError) = %q, want the static fallback", got)
	}
	if strings.Contains(got, "secret") {
		t.Errorf("SafeError leaked the path: %q", got)
	}

	wrapped := fmt.Errorf("failed to open file: %w", pathErr)
	if got := SafeError(wrapped); got != "file operation failed" {
		t.Errorf("SafeError(fmt-wrapped PathError) = %q, want the static fallback", got)
	}

	// Non-OS errors pass through unchanged in the fallback.
	if got := SafeError(errors.New("plain failure")); got != "plain failure" {
		t.Errorf("SafeError(plain error) regressed: %q", got)
	}
}

// ----------------------------------------------------------------------------
// AD-002 round 3 (2026-12-24): regression pins for the code-quality audit fixes
// ----------------------------------------------------------------------------

// TestStringTag_PointerFieldParity pins the ,string route parity: encoding/json applies
// the tag through ONE pointer indirection (*int quotes as "42"), while **T and pointers to
// non-basic kinds stay unquoted. The custom-encoder route dropped the tag for ALL pointers
// (encoding.go stringTagApplies on the Pointer kind), so the same struct encoded to two
// different JSON shapes depending on which route a config forced.
func TestStringTag_PointerFieldParity(t *testing.T) {
	type S struct {
		N *int `json:"n,string"`
		//lint:ignore SA5008 boundary kind: stdlib leaves **T unquoted, pinned below
		D **int `json:"d,string"` //nolint:staticcheck // boundary kind: stdlib leaves **T unquoted, pinned below
		I int   `json:"i,string"`
		// The fields below are the boundary kinds: stdlib IGNORES ,string on them
		// (verified empirically), and the test pins that both encoder routes match stdlib.
		//lint:ignore SA5008 boundary kind: stdlib ignores the tag, pinned below
		A any `json:"a,string"` //nolint:staticcheck // boundary kind: stdlib ignores the tag, pinned below
		//lint:ignore SA5008 boundary kind: stdlib ignores the tag, pinned below
		SL []int `json:"sl,string"` //nolint:staticcheck // boundary kind: stdlib ignores the tag, pinned below
		//lint:ignore SA5008 boundary kind: stdlib ignores the tag, pinned below
		ST struct{ X int } `json:"st,string"` //nolint:staticcheck // boundary kind: stdlib ignores the tag, pinned below
	}
	n := 42
	np := &n
	v := S{N: &n, D: &np, I: 5, A: 7}

	want, err := stdjson.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	wantStr := string(want)
	// One term forcing the custom route, seeded from DefaultConfig so IncludeNulls stays on
	// (a bare Config{} zeroes it to false, dropping nil fields by its own documented contract
	// — a shape difference vs stdlib that is NOT the ,string defect under test).
	cfg := DefaultConfig()
	cfg.FloatPrecision = 2
	got, err := Encode(v, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got != wantStr {
		t.Fatalf("custom route = %s, want stdlib parity %s", got, wantStr)
	}
	plain, err := Encode(v)
	if err != nil {
		t.Fatal(err)
	}
	if plain != wantStr {
		t.Fatalf("fast path = %s, want stdlib parity %s", plain, wantStr)
	}
}

// TestSet_MissingExtractFieldNeverSilent pins the extract-tail Set contract: Set through
// {field} whose field is missing creates the next container with CreatePaths and ERRORS
// without it — the previous silent (nil, nil) reported success while writing nothing
// (recursive.go handleExtractSegmentUnified + handleExtractThenSliceSet).
func TestSet_MissingExtractFieldNeverSilent(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	t.Run("createPathsCreates", func(t *testing.T) {
		got, err := p.Set(`{"a":{}}`, "a{b}[0]", "V")
		if err != nil || got != `{"a":{"b":["V"]}}` {
			t.Fatalf("Set a{b}[0] = (%s, %v), want created container", got, err)
		}
		got, err = p.Set(`{"a":{}}`, "a{b}.c", "V")
		if err != nil || got != `{"a":{"b":{"c":"V"}}}` {
			t.Fatalf("Set a{b}.c = (%s, %v)", got, err)
		}
		got, err = p.Set(`{"a":[{}]}`, "a[0]{b}[0]", "V")
		if err != nil || got != `{"a":[{"b":["V"]}]}` {
			t.Fatalf("Set a[0]{b}[0] = (%s, %v)", got, err)
		}
		got, err = p.Set(`{"a":{}}`, "a{b}[0:2]", "V")
		if err != nil || got != `{"a":{"b":["V","V"]}}` {
			t.Fatalf("Set a{b}[0:2] = (%s, %v)", got, err)
		}
	})

	t.Run("noCreatePathsErrors", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.CreatePaths = false
		if _, err := p.Set(`{"a":{}}`, "a{b}[0]", "V", cfg); err == nil {
			t.Fatal("Set a{b}[0] without CreatePaths must error, not silently no-op")
		}
		if _, err := p.Set(`{"a":{}}`, "a{b}[0:2]", "V", cfg); err == nil {
			t.Fatal("Set a{b}[0:2] without CreatePaths must error")
		}
	})

	t.Run("pinnedToleranceKept", func(t *testing.T) {
		// Pinned behaviors that must NOT change alongside the fix:
		// exists-but-non-array skip (extractNonArrayValueSkipsSlice), terminal extract
		// creation, delete idempotence, get tolerance.
		got, err := p.Set(`{"a":{"b":1}}`, "a{b}[0:2]", "V")
		if err != nil || got != `{"a":{"b":1}}` {
			t.Fatalf("non-array extract skip = (%s, %v)", got, err)
		}
		got, err = p.Set(`{"a":{}}`, "a{b}", "V")
		if err != nil || got != `{"a":{"b":"V"}}` {
			t.Fatalf("terminal extract create = (%s, %v)", got, err)
		}
		got, err = p.Delete(`{"a":{}}`, "a{b}[0:2]")
		if err != nil || got != `{"a":{}}` {
			t.Fatalf("delete missing extract = (%s, %v)", got, err)
		}
		if val, err := p.Get(`{"a":{}}`, "a{b}.c"); err != nil || val != nil {
			t.Fatalf("get missing extract = (%v, %v), want tolerant nil", val, err)
		}
	})
}

// TestSet_TrailingOOBEngineMessage pins the engine's trailing-index OOB wording: the
// multi-bracket/distributed route cannot extend arrays in place (no parent write-back),
// and "mid-path extension is not supported; append with [+] instead" was false advice for
// the trailing case ([+] does not combine with distributed wildcards).
func TestSet_TrailingOOBEngineMessage(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	_, err = p.Set(`{"a":[[1]]}`, "a[0][5]", "V")
	if err == nil || !strings.Contains(err.Error(), "array extension beyond its current length is not supported") {
		t.Fatalf("trailing OOB err = %v, want the trailing-extension rejection", err)
	}
	// Mid-path keeps its wording.
	_, err = p.Set(`{"arr":[]}`, "arr[2].x", 1)
	if err == nil || !strings.Contains(err.Error(), "mid-path extension is not supported") {
		t.Fatalf("mid-path OOB err = %v, want the mid-path rejection", err)
	}
}

// TestGetMultiFieldExtract_AllMissTailSurfaces pins the multi-field extract all-miss tail:
// Get obj{y,z}.x where every listed field is missing must surface the tail's
// ErrPathNotFound, not silently return an empty map with nil error.
func TestGetMultiFieldExtract_AllMissTailSurfaces(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	_, err = p.Get(`{"obj":{"a":1}}`, "obj{y,z}.x")
	if err == nil {
		t.Fatal("all-miss multi-field extract with tail must error, not silently drop the tail")
	}
	// The non-empty multi-field case keeps its behavior (two fields → the multi-field handler).
	if _, err := p.Get(`{"obj":{"a":1}}`, "obj{a,z}.x"); err == nil {
		t.Fatal("non-empty multi-field extract with missing tail must still error")
	}
	// Terminal all-miss stays tolerant (empty map, nil error).
	got, err := p.Get(`{"obj":{"a":1}}`, "obj{y,z}")
	if err != nil || got == nil {
		t.Fatalf("terminal all-miss extract = (%v, %v), want empty result", got, err)
	}
}

// TestValidatePath_FastPathAgreementGate pins the fast path's delegation: a simple-shaped
// path whose dot-segment overflows the parser's index magnitude must be rejected BY
// ValidatePath (ValidatePath-accepts ⇒ ParsePath-accepts held only on the slow path before).
func TestValidatePath_FastPathAgreementGate(t *testing.T) {
	if err := internal.ValidatePath("a.99999999999999999999"); err == nil {
		t.Fatal("ValidatePath must reject an index-magnitude overflow the parser rejects")
	}
	if err := internal.ValidatePath("a.b.c"); err != nil {
		t.Fatalf("plain simple path must pass, got %v", err)
	}
}

// TestConfigHash_PatternNameSymmetry pins the hash/equal symmetry: two configs whose
// AdditionalDangerousPatterns differ only in Name must NOT share a config-processor cache
// key (the equal twin compares Name; the hash omitted it, so the second caller was silently
// served the first caller's processor).
func TestConfigHash_PatternNameSymmetry(t *testing.T) {
	cfgA := DefaultConfig()
	cfgA.AdditionalDangerousPatterns = []DangerousPattern{{Pattern: "x", Name: "a", Level: PatternLevelWarning}}
	cfgB := DefaultConfig()
	cfgB.AdditionalDangerousPatterns = []DangerousPattern{{Pattern: "x", Name: "b", Level: PatternLevelWarning}}

	if hashConfig(cfgA) == hashConfig(cfgB) {
		t.Fatal("configs differing only in pattern Name must hash differently")
	}
	if !additionalPatternsEqual(cfgA.AdditionalDangerousPatterns, cfgA.AdditionalDangerousPatterns) {
		t.Fatal("identical patterns must compare equal")
	}
	if additionalPatternsEqual(cfgA.AdditionalDangerousPatterns, cfgB.AdditionalDangerousPatterns) {
		t.Fatal("patterns differing in Name must not compare equal")
	}
}

// TestBatchCapsAndCounting pins the batch-entry consistency fixes: GetMultiple and
// WarmupCache enforce MaxBatchSize like SetMultiple/ProcessBatch, and a batch-level
// rejection counts its matching ErrorCount entry. (The prepareOptions-failure counting
// added to ProcessBatch/WarmupCache is defensive parity with Set/SetMultiple — Config.Validate
// clamps values, so that path is not reachable through the public API and is not pinned here.)
func TestBatchCapsAndCounting(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxBatchSize = 2
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	paths := []string{"a", "b", "c"}
	before := p.GetStats().ErrorCount
	if _, err := p.GetMultiple(`{"a":1,"b":2,"c":3}`, paths); err == nil || !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("GetMultiple over cap err = %v, want ErrSizeLimit", err)
	}
	if got := p.GetStats().ErrorCount; got != before+1 {
		t.Fatalf("GetMultiple cap rejection must count, ErrorCount %d -> %d", before, got)
	}
	if _, err := p.WarmupCache(`{"a":1,"b":2,"c":3}`, paths); err == nil || !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("WarmupCache over cap err = %v, want ErrSizeLimit", err)
	}
}

// TestWrapperClosedContract pins the wrapper failure contract: SetCreate/SetMultipleCreate/
// DeleteClean on a closed processor return the ORIGINAL input, matching Set/SetMultiple/
// Delete (and the package-level godoc's "original jsonStr returned unmodified").
func TestWrapperClosedContract(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	p.Close()

	for name, fn := range map[string]func() (string, error){
		"SetCreate":         func() (string, error) { return p.SetCreate(`{"a":1}`, "a.b", 2) },
		"SetMultipleCreate": func() (string, error) { return p.SetMultipleCreate(`{"a":1}`, map[string]any{"a.b": 2}) },
		"DeleteClean":       func() (string, error) { return p.DeleteClean(`{"a":1}`, "a") },
	} {
		got, err := fn()
		if err == nil {
			t.Fatalf("%s on closed processor must error", name)
		}
		if got != `{"a":1}` {
			t.Fatalf("%s on closed processor returned %q, want the original input", name, got)
		}
	}
}

// TestGetFastPathNotFoundShape pins the fast path's error shape: the identical
// path-not-found failure surfaces as the SAME *JsonsError shape on the fast and recursive
// routes (errors.Is matches both; the bare sentinel was the only unwrapped return in the
// governed family).
func TestGetFastPathNotFoundShape(t *testing.T) {
	cfg := DefaultConfig()
	cfg.EnableCache = false // force the fast path
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	_, err = p.Get(`{"a":1}`, "b")
	var je *JsonsError
	if err == nil || !errors.Is(err, ErrPathNotFound) || !errors.As(err, &je) {
		t.Fatalf("fast path err = %v, want a wrapped ErrPathNotFound", err)
	}
	if je.Op != "get" || je.Path != "b" {
		t.Fatalf("fast path JsonsError = (op %q, path %q), want (get, b)", je.Op, je.Path)
	}
}

// TestGetMultiple_DeepCopyDepthSentinel pins the deep-copy failure classification: a result
// too deep to copy defensively wraps ErrDepthLimit so errors.Is matches on BOTH the Get and
// GetFromParsed layers.
func TestGetMultiple_DeepCopyDepthSentinel(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	deep := ""
	for i := 0; i < deepCopyMaxDepth+10; i++ {
		deep = `{"a":` + deep + "}"
	}
	deep = strings.TrimSuffix(deep, "}") + strings.Repeat("}", deepCopyMaxDepth+10)
	doc := `{"x":` + deep + `}`
	_, err = p.Get(doc, "x")
	if err == nil || !errors.Is(err, ErrDepthLimit) {
		t.Fatalf("deep-copy failure err = %v, want ErrDepthLimit visible via errors.Is", err)
	}
}

// TestDeleteFastPathParseMessage pins the message shape: the fast path's parse failure
// carries the same "failed to parse JSON:" prefix parseJSON uses, so log/message consumers
// see one format for one condition within a single method.
func TestDeleteFastPathParseMessage(t *testing.T) {
	cfg := DefaultConfig()
	cfg.EnableCache = false
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	_, err = p.Delete("{invalid}", "a")
	if err == nil || !errors.Is(err, ErrInvalidJSON) || !strings.Contains(err.Error(), "failed to parse JSON") {
		t.Fatalf("fast-path parse err = %v, want the shared failed-to-parse-JSON shape", err)
	}
}

// TestStreamJSONL_RunFailureCounts pins the accounting parity: a stream that fails mid-run
// (here: a callback error) counts its matching ErrorCount entry — the operation was counted
// at entry, so a failure with no matching error left GetStats inconsistent.
func TestStreamJSONL_RunFailureCounts(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	before := p.GetStats().ErrorCount
	err = p.StreamJSONL(strings.NewReader("{\"a\":1}\n{\"a\":2}\n"), func(_ int, _ *IterableValue) error {
		return errors.New("consumer failed")
	})
	if err == nil {
		t.Fatal("callback error must propagate")
	}
	if got := p.GetStats().ErrorCount; got != before+1 {
		t.Fatalf("ErrorCount %d -> %d, want +1 for the failed stream", before, got)
	}
}

// TestDetectDuplicateKeys_EscapedSlashParity pins the \/ escape parity: the parser decodes
// "a\/b" and "a/b" to the SAME key (last-wins), so the opt-in duplicate-key check must
// reject the escaped spelling too — the \uXXXX-only normalizer let the cheapest obfuscation
// bypass the documented contract.
func TestDetectDuplicateKeys_EscapedSlashParity(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DetectDuplicateKeys = true
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	for _, doc := range []string{
		`{"a/b":1,"a\/b":2}`,
		`{"a/b":1,"a\/b":2,"c":3}`,
		`{"nested":{"x\/y":1,"x/y":2}}`,
	} {
		if _, err := p.Get(doc, "c"); err == nil {
			t.Errorf("DetectDuplicateKeys must reject %s", doc)
		}
	}
	// Non-duplicate escaped keys stay valid.
	if _, err := p.Get(`{"a\/b":1}`, "a/b"); err != nil {
		t.Fatalf("legitimate escaped key must resolve, got %v", err)
	}
}

// TestWindowsReservedDeviceStemSpaces pins the "device<spaces>.ext" spelling: Win32
// resolves the stem-with-trailing-spaces form to the device, so validation must reject it
// ("NUL  .json" previously passed every textual check while the rename would land on the
// device and silently discard the write). Windows-only surface.
func TestWindowsReservedDeviceStemSpaces(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows reserved-device names only")
	}
	dir := t.TempDir()
	for _, name := range []string{`NUL  .json`, `CON .txt`, `AUX  .json`, `COM1  .json`} {
		if err := validateWindowsPath(filepath.Join(dir, name)); err == nil {
			t.Errorf("reserved-device stem-with-spaces form %q must be rejected", name)
		}
	}
	// Positive control: a legit leaf with interior spaces passes the same funnel.
	if err := validateWindowsPath(filepath.Join(dir, "data report.json")); err != nil {
		t.Fatalf("legit leaf rejected: %v", err)
	}
}

// ----------------------------------------------------------------------------
// SEC-003: nil-receiver Encode/EncodePretty return ErrProcessorClosed (was: unrecovered
// nil deref — p.config was read in the method's own frame before any net or guard)
// ----------------------------------------------------------------------------

func TestSEC003_NilReceiverEncodeReturnsClosedError(t *testing.T) {
	var nilProc *Processor

	// Both methods read p.config during argument/config evaluation before the netted
	// encode funnel is entered; the nil receiver must surface as ErrProcessorClosed,
	// matching the checkClosed contract every other exported method honors.
	_, err := nilProc.Encode(map[string]any{"a": 1})
	if !errors.Is(err, ErrProcessorClosed) {
		t.Fatalf("nil-receiver Encode = %v, want ErrProcessorClosed", err)
	}
	_, err = nilProc.EncodePretty(map[string]any{"a": 1})
	if !errors.Is(err, ErrProcessorClosed) {
		t.Fatalf("nil-receiver EncodePretty = %v, want ErrProcessorClosed", err)
	}

	// Closed-processor parity: same error either way (guard moved ahead of governance).
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = p.Encode(map[string]any{"a": 1})
	if !errors.Is(err, ErrProcessorClosed) {
		t.Fatalf("closed-receiver Encode = %v, want ErrProcessorClosed", err)
	}

	// Control: a live processor still encodes normally.
	live, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	s, err := live.Encode(map[string]any{"a": 1})
	if err != nil || s != `{"a":1}` {
		t.Errorf("live Encode regressed: err=%v s=%q", err, s)
	}
}

// ----------------------------------------------------------------------------
// 2026-12-24 late round: iterator arithmetic/concurrency clamps, schema
// fail-open holes, deep-copy null preservation, copy-error attribution,
// SafeError defense-in-depth, nil-hook guard, fast-path message shapes.
// ----------------------------------------------------------------------------

func TestBatchIterator_TotalBatchesOverflow(t *testing.T) {
	// NewBatchIterator takes cfg raw (no Validate MaxBatchSize clamp): a batch size
	// near MaxInt overflowed the textbook ceiling division into a negative count
	// ((2 + MaxInt - 1) / MaxInt = -1), silently driving zero-iteration loops.
	it := NewBatchIterator([]any{1, 2}, Config{MaxBatchSize: math.MaxInt})
	if got := it.TotalBatches(); got != 1 {
		t.Fatalf("TotalBatches over 2 items with MaxInt batch size = %d, want 1", got)
	}
	// Ordinary arithmetic unchanged.
	if got := NewBatchIterator([]any{1, 2, 3, 4, 5}, Config{MaxBatchSize: 2}).TotalBatches(); got != 3 {
		t.Fatalf("TotalBatches(5 items, size 2) = %d, want 3", got)
	}
	if got := NewBatchIterator([]any{1, 2, 3}, Config{MaxBatchSize: 3}).TotalBatches(); got != 1 {
		t.Fatalf("TotalBatches(3 items, size 3) = %d, want 1", got)
	}
	if got := NewBatchIterator(nil, Config{MaxBatchSize: 2}).TotalBatches(); got != 0 {
		t.Fatalf("TotalBatches(nil data) = %d, want 0", got)
	}
}

func TestNewParallelIterator_MaxConcurrencyCeiling(t *testing.T) {
	// The constructor takes cfg raw; the Validate >200 ceiling must still apply —
	// an unclamped MaxConcurrency of 1e6 on a large array spawned a million goroutines.
	it := NewParallelIterator(make([]any, 10000), Config{MaxConcurrency: 1_000_000})
	if it.workers != maxConcurrencyCeiling {
		t.Fatalf("workers = %d, want clamped to %d", it.workers, maxConcurrencyCeiling)
	}
	// Non-positive still falls back to the default (data large enough that the
	// len(data) clamp does not kick in below it).
	it2 := NewParallelIterator(make([]any, 100), Config{MaxConcurrency: 0})
	if it2.workers != DefaultMaxConcurrency {
		t.Fatalf("workers = %d, want default %d", it2.workers, DefaultMaxConcurrency)
	}
	// Small arrays still clamp to len(data) below the ceiling.
	it3 := NewParallelIterator([]any{1, 2}, Config{MaxConcurrency: 8})
	if it3.workers != 2 {
		t.Fatalf("workers = %d, want 2 (len(data))", it3.workers)
	}
}

func TestSchema_PreserveNumbersOutOfRangeLiteralFailsClosed(t *testing.T) {
	// Under PreserveNumbers, a Number literal outside float64 range (1e400) made
	// Number.Float64 fail and validateNumber silently skip every numeric constraint
	// (fail-open). The non-PreserveNumbers funnel rejects such documents outright,
	// and the "integer" sibling already reported them — fail closed now.
	p, err := New(Config{PreserveNumbers: true})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	max := 100.0
	schema := NewSchema(SchemaConfig{
		Type:       "object",
		Properties: map[string]*Schema{"v": NewSchema(SchemaConfig{Type: "number", Maximum: &max})},
	})

	violations, err := p.ValidateSchema(`{"v":1e400}`, schema)
	if err != nil {
		t.Fatalf("ValidateSchema error: %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("1e400 vs maximum=100: got %d violations (%v), want 1", len(violations), violations)
	}
	if !strings.Contains(violations[0].Message, "representable range") {
		t.Errorf("violation message = %q, want the out-of-range cause", violations[0].Message)
	}

	// Controls: in-range literal unaffected, ordinary violation unchanged.
	if vs, _ := p.ValidateSchema(`{"v":5}`, schema); len(vs) != 0 {
		t.Errorf("in-range control produced violations: %v", vs)
	}
	if vs, _ := p.ValidateSchema(`{"v":1e300}`, schema); len(vs) != 1 {
		t.Errorf("1e300 control: got %d violations, want 1 (above maximum)", len(vs))
	}
}

func TestSchemaIPv4_SignedOctetRejected(t *testing.T) {
	// parseInt strips '-' and accepts "-0" as octet 0; net.ParseIP (the IPv6-path
	// reference parser) rejects the sign outright, so "1.2.3.-0" must not validate.
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	schema := NewSchema(SchemaConfig{Type: "string", Format: "ipv4"})
	cases := []struct {
		ip   string
		want int
	}{
		{"1.2.3.4", 0},
		{"1.2.3.0", 0}, // single zero octet is legal
		{"1.2.3.-0", 1},
		{"1.2.3.+0", 1},
		{"1.2.3.010", 1}, // control: leading zero
		{"1.2.3.255", 0},
	}
	for _, tc := range cases {
		vs, err := p.ValidateSchema(`"`+tc.ip+`"`, schema)
		if err != nil {
			t.Fatalf("%s: ValidateSchema error: %v", tc.ip, err)
		}
		if len(vs) != tc.want {
			t.Errorf("ipv4 %q: got %d violations (%v), want %d", tc.ip, len(vs), vs, tc.want)
		}
	}
}

func TestSchemaInvalidPattern_StillValidatesFormat(t *testing.T) {
	// A non-compiling Pattern used to return early and silently disable the
	// Format gate for every string under that schema node.
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	schema := NewSchema(SchemaConfig{Type: "string", Pattern: "[invalid", Format: "email"})
	vs, err := p.ValidateSchema(`"not-an-email"`, schema)
	if err != nil {
		t.Fatalf("ValidateSchema error: %v", err)
	}
	if len(vs) != 2 {
		t.Fatalf("got %d violations (%v), want 2 (invalid pattern + email format)", len(vs), vs)
	}
	kinds := 0
	for _, v := range vs {
		if strings.Contains(v.Message, "invalid pattern") {
			kinds |= 1
		}
		if strings.Contains(v.Message, "email") {
			kinds |= 2
		}
	}
	if kinds != 3 {
		t.Errorf("violations missing expected kinds (pattern/email): %v", vs)
	}
}

func TestGetFromParsed_TypedNilContainersStayNull(t *testing.T) {
	// A planted typed-nil container is JSON null (containerIsMap pin); the read-back
	// copy used to rewrite it into an EMPTY container, giving three different views
	// of one value (typed-nil under CacheSharedResults, {} under the default copy,
	// null after re-encode).
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	parsed, err := p.PreParse(`{"x":1}`)
	if err != nil {
		t.Fatal(err)
	}
	withNilSlice, err := p.SetFromParsed(parsed, "list", []any(nil))
	if err != nil {
		t.Fatal(err)
	}
	got, err := p.GetFromParsed(withNilSlice, "list")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || !reflect.ValueOf(got).IsNil() {
		t.Errorf("typed-nil slice read back as %T %#v, want a nil (null-equivalent) slice", got, got)
	}
	enc, err := Encode(got)
	if err != nil || enc != "null" {
		t.Errorf("Encode(read-back) = %q err=%v, want \"null\"", enc, err)
	}

	withNilMap, err := p.SetFromParsed(withNilSlice, "m", map[string]any(nil))
	if err != nil {
		t.Fatal(err)
	}
	gotM, err := p.GetFromParsed(withNilMap, "m")
	if err != nil {
		t.Fatal(err)
	}
	if gotM == nil || !reflect.ValueOf(gotM).IsNil() {
		t.Errorf("typed-nil map read back as %T %#v, want a nil (null-equivalent) map", gotM, gotM)
	}
}

func TestGetFromParsed_CopyFailureCarriesCause(t *testing.T) {
	// safeCopyResult used to discard the copy error and the caller attributed every
	// failure to the depth limit; the Message now carries the actual cause while
	// ErrDepthLimit stays the family-wide errors.Is classification.
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	parsed, err := p.PreParse(`{"payment":{}}`)
	if err != nil {
		t.Fatal(err)
	}
	// The first SetFromParsed plants an unmarshalable leaf (validateDepth treats a
	// chan as an opaque leaf, so planting succeeds).
	planted, err := p.SetFromParsed(parsed, "payment.card", make(chan int))
	if err != nil {
		t.Fatalf("planting the chan leaf: %v", err)
	}
	_, err = p.GetFromParsed(planted, "payment")
	if err == nil {
		t.Fatal("GetFromParsed over an unmarshalable leaf must fail")
	}
	if !errors.Is(err, ErrDepthLimit) {
		t.Errorf("errors.Is(err, ErrDepthLimit) = false (family contract), err=%v", err)
	}
	if !strings.Contains(err.Error(), "unsupported type: chan") {
		t.Errorf("Message lost the actual cause: %v", err)
	}
}

func TestSetFromParsed_DeepCopyErrorContract(t *testing.T) {
	// The deep-copy failure used to build a Message-less JsonsError: SafeError fell
	// through to the raw operator text (path + internal chain), and the error did not
	// wrap ErrDepthLimit like its Get/GetFromParsed twins.
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	parsed, err := p.PreParse(`{"payment":{}}`)
	if err != nil {
		t.Fatal(err)
	}
	planted, err := p.SetFromParsed(parsed, "payment.card", make(chan int))
	if err != nil {
		t.Fatalf("planting the chan leaf: %v", err)
	}
	_, err = p.SetFromParsed(planted, "payment.owner", "x")
	if err == nil {
		t.Fatal("SetFromParsed over an unmarshalable tree must fail at the deep copy")
	}
	if !errors.Is(err, ErrDepthLimit) {
		t.Errorf("errors.Is(err, ErrDepthLimit) = false (family contract), err=%v", err)
	}
	// CWE-209: the safe surface shows the static sentinel text only — never the raw
	// path or the internal chain (Error() remains the operator channel).
	safe := SafeError(err)
	if safe != "depth limit exceeded" {
		t.Errorf("SafeError = %q, want the static sentinel text", safe)
	}
	if strings.Contains(safe, "payment") || strings.Contains(safe, "chan") {
		t.Errorf("SafeError leaked internals: %q", safe)
	}
}

func TestSafeError_MessageLessJsonsErrorNoLeak(t *testing.T) {
	// Defense in depth: a Message-less JsonsError has no Message fallback — SafeError
	// must render a static op-based string, never the raw Error() operator text.
	err := &JsonsError{Op: "get", Path: "users.admin.password", Err: fmt.Errorf("internal chain detail")}
	got := SafeError(err)
	if got != "get operation failed" {
		t.Errorf("SafeError = %q, want \"get operation failed\"", got)
	}
	if strings.Contains(got, "users") || strings.Contains(got, "internal") {
		t.Errorf("SafeError leaked operator context: %q", got)
	}
}

func TestGetFastPath_ParseMessageShape(t *testing.T) {
	// One Message shape per failure class per method: the simple-property fast path
	// used to emit the raw stdlib syntax error while the recursive route prefixed
	// "failed to parse JSON: " on the identical failure.
	p, err := New(Config{EnableCache: false})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	_, err = p.Get(`{"a":1} {"b":2}`, "a")
	if err == nil {
		t.Fatal("Get over trailing-garbage input must fail")
	}
	if !errors.Is(err, ErrInvalidJSON) {
		t.Errorf("errors.Is(err, ErrInvalidJSON) = false, err=%v", err)
	}
	if !strings.Contains(err.Error(), "failed to parse JSON: ") {
		t.Errorf("fast-path parse error = %q, want the recursive route's \"failed to parse JSON: \" prefix", err)
	}
}

func TestTypedIntConversions_FunnelIndependent(t *testing.T) {
	// The Number/json.Number conversion branches only tried Int64(), which rejects
	// exponent/decimal spellings ("1e2", "1.0") of integral values the default
	// (float64) funnel converts — the same document + getter returned different
	// results depending on the parse config. The branches now retry through the
	// float64 rule (which owns the exact-integer + bounds logic).
	p, err := New(Config{PreserveNumbers: true})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	def, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer def.Close()

	const wantDefault = -7
	cases := []struct {
		name string
		doc  string
		want int
		// exactlyRepresentableInFloat64 gates the cross-funnel equality control:
		// values beyond float64's exact-integer range (e.g. MaxInt64) legitimately
		// take the default on the float64 funnel while PreserveNumbers keeps them
		// exact — that precision split is why PreserveNumbers exists, not a funnel
		// inconsistency.
		exactlyRepresentableInFloat64 bool
	}{
		{"exponent integral", `{"a":1e2}`, 100, true},
		{"decimal integral", `{"a":1.0}`, 1, true},
		{"negative zero", `{"a":-0}`, 0, true},
		{"fractional", `{"a":1.5}`, wantDefault, true},
		{"overflow int64", `{"a":1e19}`, wantDefault, true},
		{"out of float64 range", `{"a":1e400}`, wantDefault, true},
		{"string stays string-converted", `{"a":"42"}`, 42, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			preserving := p.GetInt(tc.doc, "a", wantDefault)
			if preserving != tc.want {
				t.Errorf("PreserveNumbers GetInt(%s) = %d, want %d", tc.doc, preserving, tc.want)
			}
			def := def.GetInt(tc.doc, "a", wantDefault)
			if tc.exactlyRepresentableInFloat64 && def != tc.want {
				t.Errorf("default GetInt(%s) = %d, want %d (cross-funnel control)", tc.doc, def, tc.want)
			}
		})
	}

	// int64 max: exact only on the PreserveNumbers funnel (the float64 funnel rounds
	// 2^63-1 away — the reason PreserveNumbers exists). GetInt returns int, which
	// cannot hold the value on 32-bit GOARCH, so the row is 64-bit-only (same gate
	// as internal ParseInt64Fast).
	if math.MaxInt == math.MaxInt64 {
		// math.MaxInt (int-typed) rather than math.MaxInt64 — the untyped constant
		// does not fit an int comparison on 32-bit even inside this gate.
		if got := p.GetInt(`{"a":9223372036854775807}`, "a", wantDefault); got != math.MaxInt {
			t.Errorf("PreserveNumbers GetInt(int64 max) = %d, want MaxInt64", got)
		}
		if got := def.GetInt(`{"a":9223372036854775807}`, "a", wantDefault); got != wantDefault {
			t.Errorf("default GetInt(int64 max) = %d, want the default (float64 precision loss)", got)
		}
	}

	// Direct converter probes (in-package): exact spellings keep their exact paths.
	if u, ok := convertToUint64(Number("18446744073709551615")); !ok || u != ^uint64(0) {
		t.Errorf("uint64 max literal: (%d, %v), want exact MaxUint64", u, ok)
	}
	if u, ok := convertToUint64(Number("1e2")); !ok || u != 100 {
		t.Errorf("uint64 exponent spelling: (%d, %v), want (100, true)", u, ok)
	}
	if u, ok := convertToUint64(Number("-1e2")); ok || u != 0 {
		t.Errorf("uint64 negative exponent: (%d, %v), want (0, false)", u, ok)
	}
	if u, ok := convertToUint64(Number("1.5")); ok || u != 0 {
		t.Errorf("uint64 fractional: (%d, %v), want (0, false)", u, ok)
	}
	if i, ok := convertToInt64(Number("1e19")); ok || i != 0 {
		t.Errorf("int64 overflow exponent: (%d, %v), want (0, false)", i, ok)
	}
	if i, ok := convertToInt64(Number("9223372036854775807")); !ok || i != math.MaxInt64 {
		t.Errorf("int64 max literal: (%d, %v), want exact MaxInt64", i, ok)
	}
}

func TestSetFromParsed_WriteThroughPlantedNull(t *testing.T) {
	// The deep copy now PRESERVES planted typed-nil containers (null fidelity) instead of
	// materializing empty ones; the engine materializes them at the parent for writes so
	// the pre-fidelity write contract is kept — and the latent nil-map panic
	// ("assignment to entry in nil map") the preservation had exposed is gone.
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	parsed, err := p.PreParse(`{"m":{"inner":1},"other":2}`)
	if err != nil {
		t.Fatal(err)
	}

	// Plant typed-nil over an existing subtree, then write through it.
	out, err := p.SetFromParsed(parsed, "m", map[string]any(nil))
	if err != nil {
		t.Fatal(err)
	}
	// Reads still see null (fidelity).
	if v, err := p.GetFromParsed(out, "m"); err != nil || v != nil && !reflect.ValueOf(v).IsNil() {
		t.Errorf("GetFromParsed over planted null = (%#v, %v), want null", v, err)
	}
	out2, err := p.SetFromParsed(out, "m.x", 5)
	if err != nil {
		t.Fatalf("write through planted null (no CreatePaths): %v", err)
	}
	if v, err := p.GetFromParsed(out2, "m.x"); err != nil || v != 5 {
		t.Errorf("read-back m.x = (%v, %v), want (5, nil)", v, err)
	}
	// The write replaced the null, not the whole tree: sibling untouched.
	// (Parse-funnel values are float64; the planted 5 above stays Go int.)
	if v, err := p.GetFromParsed(out2, "other"); err != nil || v != float64(2) {
		t.Errorf("sibling other = (%v, %v), want (2, nil)", v, err)
	}

	// With CreatePaths through a deeper null.
	out3, err := p.SetFromParsed(out, "deep.a.b", 7, Config{CreatePaths: true})
	if err != nil {
		t.Fatalf("CreatePaths over missing parent: %v", err)
	}
	// Plant null mid-path, then CreatePaths through it.
	out4, err := p.SetFromParsed(out3, "deep.a", map[string]any(nil))
	if err != nil {
		t.Fatal(err)
	}
	out5, err := p.SetFromParsed(out4, "deep.a.b.c", 9, Config{CreatePaths: true})
	if err != nil {
		t.Fatalf("CreatePaths through planted null: %v", err)
	}
	if v, err := p.GetFromParsed(out5, "deep.a.b.c"); err != nil || v != 9 {
		t.Errorf("deep read-back = (%v, %v), want (9, nil)", v, err)
	}

	// Planted null SLICE: an indexed write materializes a pre-sized slice.
	outS, err := p.SetFromParsed(parsed, "s", []any(nil))
	if err != nil {
		t.Fatal(err)
	}
	outS2, err := p.SetFromParsed(outS, "s[0]", 7)
	if err != nil {
		t.Fatalf("indexed write through planted null slice: %v", err)
	}
	if v, err := p.GetFromParsed(outS2, "s[0]"); err != nil || v != 7 {
		t.Errorf("s[0] read-back = (%v, %v), want (7, nil)", v, err)
	}

	// A null-ROOT tree (root replacement with a typed-nil map) fails cleanly instead of
	// panicking on the engine's map assignment.
	rootNil, err := p.SetFromParsed(parsed, "", map[string]any(nil))
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.SetFromParsed(rootNil, "x", 1)
	if err == nil {
		t.Fatal("property set on a null root must fail")
	}
	if strings.Contains(err.Error(), "internal panic") {
		t.Errorf("null-root set surfaced an internal panic: %v", err)
	}
}
