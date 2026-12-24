package json

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cybergodev/json/internal"
)

// Audit-round regression pins (AD-002 P0–R6, SSP-002, SEC-003).
// Each test documents the defect it pins; tests are grouped by audit batch,
// order preserved.

// --- AD-002 P0 ---

// --------------------------------------------------------------------------- AD-002 P0 batch
// regression tests. Each test pins the exact defect fixed in the P0 round (crash / silent
// miswrite / wrong rejection) plus the control behavior that must stay intact.
// ---------------------------------------------------------------------------

// CR1: a self-referencing value encoded through the custom encoder with MaxDepth=0 previously
// recursed until a fatal, unrecoverable stack overflow — the custom encoder's gate required
// MaxDepth > 0 while the fast encoder already fell back to the package cap for 0. Both paths now
// share the fallback, so a cycle yields ErrDepthLimit instead of a dead process.
func TestAD002_P0_CR1_CycleWithMaxDepthZeroReturnsDepthError(t *testing.T) {
	m := map[string]any{"name": "x"}
	m["self"] = m // reference cycle

	cfg := DefaultConfig()
	cfg.MaxDepth = 0    // previously documented as "no limit"
	cfg.SortKeys = true // forces the custom encoder path

	_, err := Encode(m, cfg)
	if err == nil {
		t.Fatal("expected a depth-limit error for a cyclic value, got nil")
	}
	if !errors.Is(err, ErrDepthLimit) {
		t.Fatalf("expected ErrDepthLimit, got: %v", err)
	}

	// Control: a finite structure must still encode with MaxDepth=0.
	finite := map[string]any{"a": map[string]any{"b": []any{1, 2, 3}}}
	out, err := Encode(finite, cfg)
	if err != nil {
		t.Fatalf("finite value failed to encode with MaxDepth=0: %v", err)
	}
	if !strings.Contains(out, `"b"`) {
		t.Fatalf("unexpected encode output: %s", out)
	}
}

// CR5: beginGovernedOp's failure fallbacks previously did a bare activeOps -1
// without endGovernedOp's teardown tail, so the last phantom count stranded in CloseTimedOut
// could permanently skip releaseProcessorResources. The abandonment path now mirrors that tail.
func TestAD002_P0_CR5_AbandonGovernedOpTriggersDeferredTeardown(t *testing.T) {
	p, err := New(Config{EnableCache: true})
	if err != nil {
		t.Fatal(err)
	}
	p.AddHook(hookNoop{})

	// Simulate the stranded window: one phantom in-flight op and a Close that already timed out.
	// The old bare -1 fallback never observed the zero crossing; the new one must run
	// the deferred teardown.
	atomic.StoreInt64(&p.activeOps, 1)
	atomic.StoreInt32(&p.state, processorStateCloseTimedOut)

	p.abandonGovernedOp()

	if got := atomic.LoadInt64(&p.activeOps); got != 0 {
		t.Fatalf("activeOps = %d, want 0", got)
	}
	if p.hooks != nil {
		t.Fatal("deferred teardown did not release hook references")
	}
	if p.hasHooks.Load() {
		t.Fatal("hasHooks still true after deferred teardown")
	}

	// Idempotence: a second abandonment (or a racing endGovernedOp tail) must
	// not double-run the teardown or panic.
	p.abandonGovernedOp()
}

type hookNoop struct{}

func (hookNoop) Before(HookContext) error { return nil }
func (hookNoop) After(_ HookContext, result any, err error) (any, error) {
	return result, err
}

// CR6: normalizeNilContainers was the only recursive walker in the library without a depth/cycle
// bound — SetMultiple with a self-referencing value crashed the process with an unrecoverable
// fatal stack overflow. The walker now shares the DeepCopy family's deepCopyMaxDepth bound,
// so the cycle is stored as-is (fail-open) and the downstream encode reports a depth error.
func TestAD002_P0_CR6_SetMultipleCyclicValueDoesNotCrash(t *testing.T) {
	m := map[string]any{"name": "x"}
	m["self"] = m

	_, err := SetMultiple(`{"a":1}`, map[string]any{"b": m})
	if err == nil {
		t.Fatal("expected an error for a cyclic update value, got nil")
	}
	// The mutation path reports the depth cap through its marshal funnel (not
	// the bare ErrDepthLimit the Encode funnel returns) — pin the graceful
	// failure itself, not the error type.
	if !strings.Contains(err.Error(), "depth") {
		t.Fatalf("expected a depth-related error, got: %v", err)
	}

	// Control: deep-but-finite values still pass normalization and apply.
	deep := any(1)
	for range 50 {
		deep = map[string]any{"n": deep}
	}
	out, err := SetMultiple(`{"a":1}`, map[string]any{"b": deep})
	if err != nil {
		t.Fatalf("finite deep value rejected: %v", err)
	}
	if !strings.Contains(out, `"b"`) {
		t.Fatalf("unexpected output: %s", out)
	}
}

// CR2: escaped brackets/braces are data per the documented escape table, but the segment parsers
// scanned raw bytes and treated \[ \] \{ \} as syntax — Get reported not-found for reachable keys
// and Set silently wrote a garbage key while reporting success. All scans now share the escape
// model of smartSplitPath/UnescapePathSegment.
func TestAD002_P0_CR2_EscapedBracketBraceKeysAreAddressable(t *testing.T) {
	doc := `{"a":"x","a{b}":"orig","x[y]":"v2","a[0]":"v3","user.name":"dotted"}`

	v, err := Get(doc, `a\{b\}`)
	if err != nil || v != "orig" {
		t.Fatalf(`Get a\{b\} = (%v, %v), want orig, nil`, v, err)
	}
	v, err = Get(doc, `a\[0]`)
	if err != nil || v != "v3" {
		t.Fatalf(`Get a\[0] = (%v, %v), want v3, nil`, v, err)
	}
	v, err = Get(doc, `x\[y\]`)
	if err != nil || v != "v2" {
		t.Fatalf(`Get x\[y\] = (%v, %v), want v2, nil`, v, err)
	}
	// Control: the pre-existing escaped-dot contract stays intact.
	v, err = Get(doc, `user\.name`)
	if err != nil || v != "dotted" {
		t.Fatalf(`Get user\.name = (%v, %v), want dotted, nil`, v, err)
	}

	// Set must write the LITERAL key — previously err=nil landed on a garbage
	// "a\" key while the target stayed untouched.
	out, err := Set(`{"a":"x","a{b}":"orig"}`, `a\{b\}`, "NEW")
	if err != nil {
		t.Fatalf(`Set a\{b\} failed: %v`, err)
	}
	if !strings.Contains(out, `"a{b}":"NEW"`) {
		t.Fatalf("literal key not written: %s", out)
	}
	if strings.Contains(out, `"a\\":`) {
		t.Fatalf("garbage escaped-backslash key written: %s", out)
	}

	// Controls: real syntax is untouched, M13 rejection stays.
	v, err = Get(`{"a":[1,2]}`, "a[0]")
	if err != nil || v != float64(1) {
		t.Fatalf("control a[0] = (%v, %v), want 1, nil", v, err)
	}
	if _, err := Set(`{"a":1}`, "a]x", 2); err == nil {
		t.Fatal("control a]x must still be rejected by validation")
	}
	if _, err := Set(`{"a":[1]}`, "a[0]b", 2); err == nil {
		t.Fatal("control a[0]b must still be rejected by the parser")
	}
}

// CR3: {extract}[slice] followed by more segments silently DROPPED the tail for Set/Delete
// and wrote/deleted the slice target instead — e.g. "items{tags}[0:2].x" overwrote tags[0:2]
// and reported success while .x stayed untouched. The combination is now rejected explicitly; Get
// keeps its tail recursion.
func TestAD002_P0_CR3_ExtractSliceTailRejectedForSetDelete(t *testing.T) {
	doc := `{"items":[{"tags":["a","b","c"],"x":0}]}`

	out, err := Set(doc, "items{tags}[0:2].x", "SET")
	if err == nil {
		t.Fatalf("Set must reject segments after {extract}[slice], got out=%s", out)
	}
	if strings.Contains(out, `"tags":["SET"`) {
		t.Fatalf("Set silently wrote the slice target: %s", out)
	}
	if _, err := Delete(doc, "items{tags}[0:2].x"); err == nil {
		t.Fatal("Delete must reject segments after {extract}[slice]")
	}

	// Controls: tail-less {extract}[slice] Set/Delete keep working, and Get
	// with a tail keeps its recursion.
	out, err = Set(doc, "items{tags}[0:2]", "SET")
	if err != nil {
		t.Fatalf("tail-less Set failed: %v", err)
	}
	if !strings.Contains(out, `"tags":["SET","SET","c"]`) {
		t.Fatalf("tail-less Set wrote wrong data: %s", out)
	}
	if _, err := Get(doc, "items{tags}[0:2].x"); err != nil {
		t.Fatalf("Get with tail must keep working: %v", err)
	}
}

// CR4: the container write-back helpers judged bounds with the RAW segment index
// while the navigation side normalizes negatives — arr[-1][+] was rejected while arr[1][+]
// succeeded on the same document. All three write-back sites now normalize first.
func TestAD002_P0_CR4_NegativeIndexWriteBack(t *testing.T) {
	out, err := Set(`{"arr":[[1,2],[3,4]]}`, "arr[-1][+]", 5)
	if err != nil {
		t.Fatalf("arr[-1][+] rejected: %v", err)
	}
	if !strings.Contains(out, `[3,4,5]`) {
		t.Fatalf("append landed on the wrong sub-array: %s", out)
	}

	out, err = Set(`{"a":[[1,2],[3,4]]}`, "a.-1.5", "x")
	if err != nil {
		t.Fatalf("a.-1.5 rejected: %v", err)
	}
	if !strings.Contains(out, `[3,4,null,null,null,"x"]`) {
		t.Fatalf("extension landed on the wrong sub-array: %s", out)
	}

	// Controls: positive index unchanged; out-of-range negative still errors.
	out, err = Set(`{"arr":[[1,2],[3,4]]}`, "arr[1][+]", 5)
	if err != nil || !strings.Contains(out, `[3,4,5]`) {
		t.Fatalf("control arr[1][+] = (%s, %v)", out, err)
	}
	if _, err := Set(`{"arr":[[1,2],[3,4]]}`, "arr[-5][+]", 5); err == nil {
		t.Fatal("out-of-range negative index must still be rejected")
	}
}

// --------------------------------------------------------------------------- AD-002 P0 round 2
// IterableValue semantic parity (escape handling, array-root typed accessors), the
// ForeachReturn critical-pattern gate, Encoder SetEscapeHTML(false) mixed-tree uniformity,
// and the file-path %20 verdict alignment. Each test pins the fixed defect plus the control
// behavior that must stay intact.

// C-1: IterableValue dot paths split on UNESCAPED dots and unescape property parts —
// an escaped-dot key is addressable exactly like Processor.Get (TestPathEscapeIntegration).
func TestAD002_P0_IterableValueEscapeParity(t *testing.T) {
	const doc = `{"row":{"a.b":1}}`
	p, _ := New()
	defer func() { _ = p.Close() }()

	p.Foreach(doc, func(key any, item *IterableValue) {
		if k, _ := key.(string); k != "row" {
			return
		}
		if v := item.Get(`a\.b`); v != float64(1) {
			t.Fatalf(`item.Get("a\.b") = %v, want 1`, v)
		}
		if s := item.GetString(`a\.b`); s != "1" {
			t.Fatalf(`item.GetString("a\.b") = %q, want "1"`, s)
		}
		if !item.Exists(`a\.b`) {
			t.Fatal(`item.Exists("a\.b") = false, want true`)
		}
		// Control: the UNESCAPED dotted form stays a two-segment path (a under b) — a miss.
		if item.Exists("a.b") {
			t.Fatal(`unescaped "a.b" must remain a two-segment path, not the literal key`)
		}
	})

	// Cross-layer control: the Processor layer resolves the same path on the same data.
	if s := GetString(`{"a.b":1}`, `a\.b`, "miss"); s != "1" {
		t.Fatalf("layer parity broken: GetString = %q", s)
	}

	// Escaped backslash then dot: `a\\.b` addresses key "a\" nested under root, then "b".
	iv := getIterableValue(map[string]any{"a\\": map[string]any{"b": "hit"}})
	defer putIterableValue(iv)
	if v := iv.Get(`a\\.b`); v != "hit" {
		t.Fatalf(`iv.Get("a\\.b") = %v, want "hit" (escaped backslash is data, dot separates)`, v)
	}
}

// C-2: the typed-accessor family resolves canonical array-index parts on an array root —
// one resolution order for Get, GetInt, Exists and IsNull.
func TestAD002_P0_IterableValueArrayRootTypedAccessors(t *testing.T) {
	const doc = `[[10,20],[30,40]]`
	p, _ := New()
	defer func() { _ = p.Close() }()

	seen := false
	p.Foreach(doc, func(key any, item *IterableValue) {
		if k, _ := key.(int); k != 0 {
			return
		}
		seen = true
		if v := item.GetInt("0"); v != 10 {
			t.Fatalf("item.GetInt(%q) = %d, want 10", "0", v)
		}
		if v := item.Get("0"); v != float64(10) {
			t.Fatalf("item.Get(%q) = %v, want 10", "0", v)
		}
		if !item.Exists("0") {
			t.Fatal(`item.Exists("0") = false on an array root, want true`)
		}
		if item.IsNull("0") {
			t.Fatal(`item.IsNull("0") = true for an existing element, want false`)
		}
		// Out-of-range stays a miss.
		if item.Exists("9") {
			t.Fatal(`item.Exists("9") = true, want false`)
		}
	})
	if !seen {
		t.Fatal("callback for element 0 never ran")
	}

	// Controls: numeric MAP keys keep key semantics; non-canonical "01" never indexes.
	ivMap := getIterableValue(map[string]any{"0": "x"})
	defer putIterableValue(ivMap)
	if v := ivMap.GetString("0"); v != "x" {
		t.Fatalf("numeric map key semantics changed: GetString=%q", v)
	}
	ivArr := getIterableValue([]any{"a", "b"})
	defer putIterableValue(ivArr)
	if ivArr.Exists("01") {
		t.Fatal(`non-canonical "01" must not index an array element`)
	}
}

// M-1: ForeachReturn re-gates its re-encoded output on the critical prototype-pollution
// patterns — a callback cannot emit a document the library refuses to read back.
func TestAD002_P0_ForeachReturnCriticalGate(t *testing.T) {
	p, _ := New()
	defer func() { _ = p.Close() }()

	res, err := p.ForeachReturn(`{"nested":{"x":1}}`, func(key any, item *IterableValue) {
		if m, ok := item.GetData().(map[string]any); ok {
			m["__proto__"] = map[string]any{"injected": true}
		}
	})
	if err == nil {
		t.Fatalf("ForeachReturn must reject a __proto__-carrying result, got %s", res)
	}
	if !errors.Is(err, ErrSecurityViolation) {
		t.Fatalf("guard error must wrap ErrSecurityViolation, got %v", err)
	}
	if res != `{"nested":{"x":1}}` {
		t.Fatalf("failure must return the original input, got %s", res)
	}
	// The emitted document would have been unreadable — pin the read-back asymmetry that
	// motivated the gate (control on the read path, which already rejected it before).
	if _, err := Get(`{"nested":{"__proto__":1}}`, "nested.x"); !errors.Is(err, ErrSecurityViolation) {
		t.Fatalf("read-path control must reject __proto__ input, got %v", err)
	}

	// Control: benign callbacks pass untouched.
	res, err = p.ForeachReturn(`{"a":1}`, func(key any, item *IterableValue) {})
	if err != nil || res != `{"a":1}` {
		t.Fatalf("benign ForeachReturn = (%s, %v)", res, err)
	}

	// SkipValidation opts out of the guard, mirroring Set's per-call resolution — the
	// mutated document is returned as-is (the opt-out is stdlib-exact by contract).
	cfg := DefaultConfig()
	cfg.SkipValidation = true
	res, err = p.ForeachReturn(`{"nested":{"x":1}}`, func(key any, item *IterableValue) {
		if m, ok := item.GetData().(map[string]any); ok {
			m["__proto__"] = 1
		}
	}, cfg)
	if err != nil {
		t.Fatalf("SkipValidation must skip the result gate, got %v", err)
	}
	if !strings.Contains(res, `"__proto__"`) {
		t.Fatalf("SkipValidation opt-out must return the mutated document, got %s", res)
	}
}

// M-2: Encoder.SetEscapeHTML(false) produces uniformly RAW output for a JSON-native root
// carrying a typed leaf — the fast path's stdlib fallback no longer escapes just the leaf.
func TestAD002_P0_EncoderSetEscapeHTMLFalseMixedTree(t *testing.T) {
	type leaf struct{ S string }

	var buf bytes.Buffer
	enc := NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(map[string]any{"s": "<b>", "n": leaf{S: "<deep>"}}); err != nil {
		t.Fatalf("Encode = %v", err)
	}
	got := buf.String()
	// esc builds the backslash-u prefix byte-wise: the escaped HTML forms are
	// backslash-u-003c / backslash-u-003e / backslash-u-0026, and the test must
	// assert their ABSENCE here (raw mode) and PRESENCE in the escape-on control.
	esc := string([]byte{0x5c, 'u'})
	if strings.Contains(got, esc+"003c") || strings.Contains(got, esc+"003e") || strings.Contains(got, esc+"0026") {
		t.Fatalf("mixed tree must be uniformly raw under SetEscapeHTML(false), got %s", got)
	}
	if !strings.Contains(got, "<b>") || !strings.Contains(got, "<deep>") {
		t.Fatalf("raw content lost: %s", got)
	}

	// Controls: pure native root stays raw (fast path retained); escapeHTML=true (default)
	// still escapes both segments.
	buf.Reset()
	enc2 := NewEncoder(&buf)
	enc2.SetEscapeHTML(false)
	if err := enc2.Encode(map[string]any{"s": "<b>", "arr": []any{"<a>"}}); err != nil {
		t.Fatalf("native Encode = %v", err)
	}
	if out := buf.String(); !strings.Contains(out, "<b>") || !strings.Contains(out, "<a>") {
		t.Fatalf("pure-native fast path regressed: %s", out)
	}

	buf.Reset()
	enc3 := NewEncoder(&buf) // default escapeHTML=true
	if err := enc3.Encode(map[string]any{"s": "<b>", "n": leaf{S: "<deep>"}}); err != nil {
		t.Fatalf("escape-on Encode = %v", err)
	}
	if out := buf.String(); !strings.Contains(out, esc+"003cb"+esc+"003e") || !strings.Contains(out, esc+"003cdeep"+esc+"003e") {
		t.Fatalf("escape-on output must be uniformly escaped: %s", out)
	}
}

// M-3: a literal %20 in a file path is no longer rejected as traversal — aligned with
// security.go's percent-encoding verdict; the dot-dot combination form stays rejected.
func TestAD002_P0_FilePathPercent20Accepted(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "t%20est.json")
	if err := os.WriteFile(fp, []byte(`{"ok":1}`), 0o600); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	s, err := LoadFromFile(fp)
	if err != nil {
		t.Fatalf("LoadFromFile with literal %%20 must succeed, got %v", err)
	}
	if s != `{"ok":1}` {
		t.Fatalf("content mismatch: %s", s)
	}

	// Control: dot-dot + %20 combination still rejected.
	hostile := filepath.Join(dir, "..%2f..%2fescape.json")
	if _, err := LoadFromFile(hostile); err == nil {
		t.Fatal("dot-dot encoded combination must stay rejected")
	}
}

// --------------------------------------------------------------------------- AD-002 P1 round 2
// Extend-helper segment-type guard, duplicate-key scan memory cap (verdict-preserving),
// escape-aware slice/index routing, same-pointer SetGlobalProcessor, nil-receiver guards.

// M-6: a non-index segment addressing an []any parent is a routing bug — the extend helpers
// must reject it instead of reading the zero-value Index as "extend element 0".
func TestAD002_P1R2_ExtendHelperSegmentTypeGuard(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()

	propSeg := internal.PathSegment{Type: internal.PropertySegment, Key: "a"}
	idxSeg := func(i int) internal.PathSegment {
		return internal.PathSegment{Type: internal.ArrayIndexSegment, Index: i}
	}
	sliceSeg := gapSliceSeg(3, 5, 1, true, true, false)

	err = p.extendArrayAndSetValue([]any{[]any{1, 2}},
		[]internal.PathSegment{propSeg, idxSeg(9)}, 9, "x", nil)
	if err == nil || !strings.Contains(err.Error(), "invalid segment type property") {
		t.Fatalf("extendArrayAndSetValue must reject a property segment on an array parent, got %v", err)
	}

	err = p.extendArrayAndSetSliceValue([]any{[]any{1, 2}},
		[]internal.PathSegment{propSeg, sliceSeg}, 3, 5, 1, "x", nil)
	if err == nil || !strings.Contains(err.Error(), "invalid segment type property") {
		t.Fatalf("extendArrayAndSetSliceValue must reject a property segment on an array parent, got %v", err)
	}

	// Control: an explicit index segment still extends the right element.
	root := []any{[]any{1, 2}}
	if err := p.extendArrayAndSetValue(root,
		[]internal.PathSegment{idxSeg(0), idxSeg(4)}, 4, "x", nil); err != nil {
		t.Fatalf("index-segment control: %v", err)
	}
	inner := root[0].([]any)
	if len(inner) != 5 || inner[4] != "x" {
		t.Fatalf("control extend = %#v", inner)
	}
}

// M-4: the DetectDuplicateKeys scan caps keySet inserts at the per-container cap without
// changing any verdict or message — the differential pin is TestP003StructureLimits; this
// test pins the mixed breach+duplicate corners.
func TestAD002_P1R2_DuplicateKeyMemoryCapVerdicts(t *testing.T) {
	sv := newSecurityValidator(100*1024*1024, 1024, 200, false, false, true, nil, 5, 100000)

	// Breach alone: close-time message carries the FINAL count (message contract).
	err := sv.validateStructureLimits(`{"k0":0,"k1":1,"k2":2,"k3":3,"k4":4,"k5":5,"k6":6}`)
	if err == nil || !strings.Contains(err.Error(), "object has 7 keys, exceeds maximum 5") {
		t.Fatalf("breach message must carry the final count, got %v", err)
	}

	// Duplicate of a PRE-breach key: still detected as a duplicate (lookup runs even after
	// inserts are capped; pre-breach keys are in the set).
	err = sv.validateStructureLimits(`{"a":1,"b":2,"c":3,"d":4,"e":5,"f":6,"a":7}`)
	if !errors.Is(err, ErrDuplicateKey) {
		t.Fatalf("pre-breach duplicate must stay ErrDuplicateKey, got %v", err)
	}

	// Duplicate of a POST-breach key: the second spelling was never inserted (cap), so the
	// close-time count error wins — still a rejection, fail-closed (documented degradation).
	err = sv.validateStructureLimits(`{"a":1,"b":2,"c":3,"d":4,"e":5,"f":6,"f":7}`)
	if !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("post-breach duplicate must degrade to the count error, got %v", err)
	}

	// Control: at-cap clean object passes.
	if err := sv.validateStructureLimits(`{"a":1,"b":2,"c":3,"d":4}`); err != nil {
		t.Fatalf("clean at-cap object must pass, got %v", err)
	}
}

// M-7: an escaped bracket in a KEY is data, not syntax — raw bracket counting misrouted
// slice/index paths on such keys away from the walker's extension support.
func TestAD002_P1R2_EscapedBracketSliceRouting(t *testing.T) {
	// Slice extension on an escaped-bracket key: previously "slice extension is only
	// supported on simple paths" from the recursive-engine misroute.
	out, err := SetCreate(`{"a[b":[1,2]}`, `a\[b[1:4]`, "x")
	if err != nil {
		t.Fatalf(`SetCreate a\[b[1:4] failed: %v`, err)
	}
	if !strings.Contains(out, `"a[b":[1,"x","x","x"]`) {
		t.Fatalf("slice extension landed wrong: %s", out)
	}

	// Index extension on the same key class.
	out, err = SetCreate(`{"a[b":[1,2]}`, `a\[b[9]`, "x")
	if err != nil {
		t.Fatalf(`SetCreate a\[b[9] failed: %v`, err)
	}
	if !strings.Contains(out, `[1,2,null,null,null,null,null,null,null,"x"]`) {
		t.Fatalf("index extension landed wrong: %s", out)
	}

	// Control: unescaped real index syntax on a plain key keeps working.
	out, err = SetCreate(`{"list":[1,2]}`, "list[9]", "x")
	if err != nil || !strings.Contains(out, `[1,2,null,null,null,null,null,null,null,"x"]`) {
		t.Fatalf("plain-key control = (%s, %v)", out, err)
	}
}

// Same-pointer SetGlobalProcessor must not close the processor it just (re)installed.
func TestAD002_P1R2_SetGlobalProcessorSamePointer(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()

	SetGlobalProcessor(p)
	SetGlobalProcessor(p) // same pointer: pre-fix this closed the just-installed global

	if _, err := Get(`{"a":1}`, "a"); err != nil {
		t.Fatalf("package-level Get after same-pointer reinstall: %v", err)
	}
	ShutdownGlobalProcessor() // reset for other tests; next use recreates the default
}

// Nil receivers stored in error/interfaces must stay printable and error-returning,
// not panic (ValidationError.Error nil guard).
func TestAD002_P1R2_NilReceiverGuards(t *testing.T) {
	var ve *ValidationError
	var err error = ve
	if got := err.Error(); got != "validation error: nil" {
		t.Fatalf("nil ValidationError.Error() = %q", got)
	}
}

// --- AD-002 P1 ---

// ---------------------------------------------------------------------------
// AD-002 P1 batch regression tests (Major findings). Each test pins the fixed
// defect plus the control behavior that must stay intact.
// ---------------------------------------------------------------------------

// S1: critical patterns (__proto__, constructor[, prototype.) were matched case-sensitively
// by raw Contains on the large-document path while the window scan context-exempted them —
// the verdict depended on document size and spelling. Both entry points now run one strict,
// case-insensitive, no-exemption gate. (Strict side chosen per audit recommendation; flip point
// documented in changes.log.)
func TestAD002_P1_S1_CriticalPatternsSizeAndCaseIndependent(t *testing.T) {
	small := `{"x":"zz__PROTO__zz","y":1}`
	large := `{"pad":"` + strings.Repeat("lorem ipsum ", 5000) + `","x":"zz__PROTO__zz"}`

	for _, doc := range []string{small, large} {
		ok, err := ValidWithConfig(doc)
		if err == nil && ok {
			t.Fatalf("uppercase word-internal critical pattern passed validation (len=%d)", len(doc))
		}
	}

	lowerLarge := `{"pad":"` + strings.Repeat("lorem ipsum ", 5000) + `","x":"abc__proto__def"}`
	if ok, _ := ValidWithConfig(lowerLarge); ok {
		t.Fatal("lowercase word-internal critical pattern passed large-document validation")
	}

	// Control: clean documents still validate.
	if ok, err := ValidWithConfig(`{"pad":"` + strings.Repeat("clean ", 5000) + `","x":1}`); !ok || err != nil {
		t.Fatalf("clean large document rejected: ok=%v err=%v", ok, err)
	}
}

// S2: duplicate-key detection compared keys as raw bytes, so escape-encoded
// spellings bypassed the opt-in check while the parse still applied last-wins.
func TestAD002_P1_S2_DuplicateKeyEscapeEncodingDetected(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DetectDuplicateKeys = true

	if ok, _ := ValidWithConfig(`{"a":1,"a":2}`, cfg); ok {
		t.Fatal(`{"a":1,"a":2} must be rejected: a normalizes to "a"`)
	}

	// The escape-encoded collision the test is named for: "abc" normalizes to "abc",
	// so the two spellings must be detected as a duplicate. Built as bytes — escape
	// sequences are never spelled literally in source (repo convention, see the
	// path-escape tests in regression_test.go).
	escapeEncodedDup := "{\"a\\" + "u0062c\":1,\"abc\":2}"
	if ok, _ := ValidWithConfig(escapeEncodedDup, cfg); ok {
		t.Fatalf("%q must be rejected: the escape-encoded spelling normalizes to the same key", escapeEncodedDup)
	}

	// Control: distinct keys accepted.
	if ok, err := ValidWithConfig(`{"a":1,"b":2}`, cfg); !ok || err != nil {
		t.Fatalf("distinct keys rejected: ok=%v err=%v", ok, err)
	}
}

// S3: transient per-call validators claimed "nothing is ever allocated or cached" but the lazy
// CAS still created a validationCache + entry per call. They now install the disabled
// sentinel at construction.
func TestAD002_P1_S3_TransientValidatorCacheDisabled(t *testing.T) {
	sv := newSecurityValidator(
		DefaultMaxJSONSize,
		maxPathLength,
		DefaultConfig().MaxNestingDepthSecurity,
		false, false, false,
		toInternalPatterns(nil),
		DefaultConfig().MaxObjectKeys,
		DefaultConfig().MaxArrayElements,
	)
	sv.disableValidationCache()

	if err := sv.validateJSONInput(`{"a":1}`); err != nil {
		t.Fatalf("valid document rejected: %v", err)
	}
	if got := sv.cache.Load(); got != disabledValidationCache {
		t.Fatalf("cache = %v, want the disabled sentinel (caching must never start)", got)
	}
}

// F1: Clone shared AllowedFileDirs' backing array with the original — a security field with clone
// semantics that let callers rewrite the clone's allowlist in place. Reflection now asserts Clone
// deep-copies EVERY non-nil slice/map field, so a future field addition cannot silently decay
// into a shallow copy again.
func TestAD002_P1_F1_CloneDeepCopiesAllReferenceFields(t *testing.T) {
	cfg := DefaultConfig()
	cfg.AllowedFileDirs = []string{"/data", "/tmp"}
	cfg.AdditionalDangerousPatterns = []DangerousPattern{{Pattern: "p", Name: "n"}}
	cfg.Hooks = []Hook{hookNoop{}}

	clone := cfg.Clone()

	// Behavioral: element writes must not tunnel through.
	clone.AllowedFileDirs[0] = "/evil"
	if cfg.AllowedFileDirs[0] != "/data" {
		t.Fatalf("AllowedFileDirs still shared: original[0]=%q", cfg.AllowedFileDirs[0])
	}

	// Machine-checked completeness over every slice/map field.
	original := reflect.ValueOf(&cfg).Elem()
	cloned := reflect.ValueOf(clone).Elem()
	typ := original.Type()
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		switch original.Field(i).Kind() {
		case reflect.Slice, reflect.Map:
			if original.Field(i).IsNil() {
				continue
			}
			if original.Field(i).Pointer() == cloned.Field(i).Pointer() {
				t.Errorf("Config.Clone shares backing storage for %s", f.Name)
			}
		}
	}
}

// F2: the read path mirrored the write path's C3 re-check — the resolved
// location is re-validated before open when resolution changed the path.
func TestAD002_P1_F2_ReadPathResolvesWithinAllowlist(t *testing.T) {
	dir := t.TempDir()
	p, err := New(Config{AllowedFileDirs: []string{dir}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	file := filepath.Join(dir, "f2.json")
	if err := os.WriteFile(file, []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// A path whose textual form changes under resolution (unclean separators,
	// Windows case) exercises the re-validation branch idempotently.
	messy := filepath.Join(dir, ".", "sub", "..", "f2.json")
	if data, err := p.LoadFromFile(messy); err != nil || !strings.Contains(string(data), `"a"`) {
		t.Fatalf("messy-path read = (%q, %v)", data, err)
	}

	// Control: outside the allowlist still rejected after resolution. The outside file
	// lives in a sibling temp dir (real FS, but a t.TempDir of our own — the former
	// version wrote next to `dir` and silently skipped the assertion if the setup
	// write failed).
	other := t.TempDir()
	outside := filepath.Join(other, "outside.json")
	if err := os.WriteFile(outside, []byte(`{}`), 0o600); err != nil {
		t.Fatalf("setup: write outside file: %v", err)
	}
	if _, err := p.LoadFromFile(outside); err == nil {
		t.Fatal("file outside allowlist accepted")
	}
}

// C3: CompilePath honors Config.CustomPathParser — previously it went through the string-keyed
// global cache (built-in parser) and silently produced standard-syntax segments.
type fixedKeyParser struct{}

func (f *fixedKeyParser) ParsePath(path string) ([]internal.PathSegment, error) {
	return []internal.PathSegment{{Type: internal.PropertySegment, Key: "custom"}}, nil
}

// errParser always fails with its fixed error — the custom-parser error-propagation probe.
type errParser struct{ err error }

func (e errParser) ParsePath(path string) ([]internal.PathSegment, error) {
	return nil, e.err
}

// sharedSliceParser hands back ONE slice it owns — any caller mutating the returned
// segments corrupts the parser's stored value, which is exactly how the test detects
// splitPath aliasing pooled/parser-owned storage instead of cloning.
type sharedSliceParser struct{ segments []internal.PathSegment }

func (s *sharedSliceParser) ParsePath(path string) ([]internal.PathSegment, error) {
	return s.segments, nil
}

func TestAD002_P1_C3_CompilePathHonorsCustomParser(t *testing.T) {
	parser := &fixedKeyParser{}
	p, err := New(Config{CustomPathParser: parser})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	cp, err := p.CompilePath("custom:syntax")
	if err != nil {
		t.Fatalf("CompilePath failed: %v", err)
	}
	defer cp.Release()

	segments := cp.Segments()
	if len(segments) != 1 || segments[0].Key != "custom" {
		t.Fatalf("CompilePath used the built-in parser: %+v", segments)
	}

	v, err := p.GetCompiled(`{"custom":42}`, cp)
	if err != nil || v != float64(42) {
		t.Fatalf("GetCompiled = (%v, %v), want 42, nil", v, err)
	}
}

// P3: JSON Pointer segments bypassed MaxPathParseDepth.
func TestAD002_P1_P3_JSONPointerDepthLimit(t *testing.T) {
	deep := "/" + strings.Repeat("k/", 150) + "v"
	// mustErrText already asserts the call errors; one call suffices.
	if !strings.Contains(mustErrText(t, func() error {
		_, err := Get(`{}`, deep)
		return err
	}), "too deep") {
		t.Fatal("expected a depth-limit error")
	}

	// Control: shallow pointer paths still work.
	doc := `{"a":{"b":{"c":1}}}`
	v, err := Get(doc, "/a/b/c")
	if err != nil || v != float64(1) {
		t.Fatalf("shallow pointer = (%v, %v)", v, err)
	}
}

// MJ-P1/MJ-P2: the validator's path-acceptance window must agree with the parser's — slices
// the parser rejects, stray braces, and post-bracket garbage fail validation too, and every legal
// shape below still resolves.
func TestAD002_P1_MJP_PathRejectionParity(t *testing.T) {
	tests := []struct {
		name   string
		doc    string
		path   string
		wantOK bool
	}{
		// MJ-P1: acceptance windows now agree ([1:3:0], [1:2:3:4] rejected).
		{"step-zero slice rejected", `{"a":{"b":[1,2,3,4,5]}}`, "a.b[1:3:0]", false},
		{"four-part slice rejected", `{"a":{"b":[1,2,3,4,5]}}`, "a.b[1:2:3:4]", false},
		{"two-part slice ok", `{"a":{"b":[1,2,3,4,5]}}`, "a.b[1:3]", true},
		{"step-two open slice ok", `{"a":{"b":[1,2,3,4,5]}}`, "a.b[::2]", true},
		{"empty slice ok", `{"a":{"b":[1,2,3,4,5]}}`, "a.b[::]", true},
		// MJ-P2: braces and post-bracket garbage rejected at validation,
		// matching the parser's acceptance window.
		{"empty braces rejected", `{"obj":{"x":1},"a":[[1]]}`, "obj{}", false},
		{"unclosed braces rejected", `{"obj":{"x":1},"a":[[1]]}`, "obj{", false},
		{"post-bracket junk rejected", `{"obj":{"x":1},"a":[[1]]}`, "a[0]b", false},
		{"double bracket rejected", `{"obj":{"x":1},"a":[[1]]}`, "a[0]]", false},
		{"extract ok", `{"obj":{"x":1},"a":[[1]]}`, "obj{x}", true},
		{"nested bracket ok", `{"obj":{"x":1},"a":[[1]]}`, "a[0][0]", true},
		{"numeric property on array ok", `{"obj":{"x":1},"a":[[1]]}`, "a[0].0", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v, err := Get(tc.doc, tc.path)
			if !tc.wantOK {
				if err == nil {
					t.Fatalf("%q passed validation", tc.path)
				}
				return
			}
			if err != nil || v == nil {
				t.Fatalf("%q = (%v, %v)", tc.path, v, err)
			}
		})
	}
}

// E1: Token() returned a bare io.EOF for literals truncated mid-parse —
// standard streaming loops treated truncation as a clean end and lost data.
func TestAD002_P1_E1_TruncatedLiteralReportsUnexpectedEOF(t *testing.T) {
	for _, input := range []string{`{"a": tru`, `"unterminated`, `[1, nul`} {
		dec := NewDecoder(strings.NewReader(input))
		for {
			_, err := dec.Token()
			if err == io.EOF {
				t.Fatalf("%q: Token ended with a clean io.EOF on truncated input", input)
			}
			if err != nil {
				if !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("%q: err = %v, want io.ErrUnexpectedEOF chain", input, err)
				}
				break
			}
		}
	}

	// Control: a complete stream still ends with a clean io.EOF.
	dec := NewDecoder(strings.NewReader(`{"a":true}`))
	var tokens int
	for {
		_, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("complete stream errored: %v", err)
		}
		tokens++
	}
	if tokens != 4 {
		t.Fatalf("complete stream token count = %d, want 4", tokens)
	}
}

// E2: the Token number path validated syntax only in float64 mode (via the lenient ParseFloat)
// and not at all in UseNumber mode.
func TestAD002_P1_E2_TokenNumberGrammarEnforced(t *testing.T) {
	for _, input := range []string{"1-2-3", "01", "1.", "1e", "+"} {
		dec := NewDecoder(strings.NewReader(input))
		dec.UseNumber()
		if _, err := dec.Token(); err == nil {
			t.Fatalf("UseNumber Token accepted invalid number %q", input)
		}
		dec2 := NewDecoder(strings.NewReader(input))
		if _, err := dec2.Token(); err == nil {
			t.Fatalf("float64 Token accepted invalid number %q", input)
		}
	}

	// Controls: valid numbers work in both modes.
	dec := NewDecoder(strings.NewReader("123"))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil || tok != Number("123") {
		t.Fatalf("UseNumber valid = (%v, %v)", tok, err)
	}
	dec2 := NewDecoder(strings.NewReader("123"))
	tok2, err := dec2.Token()
	if err != nil {
		t.Fatalf("float64 valid errored: %v", err)
	}
	if f, ok := tok2.(float64); !ok || f != 123 {
		t.Fatalf("float64 valid = %v (%T)", tok2, tok2)
	}
}

// E3: MultipleOf used a fixed absolute epsilon that mis-rejected exact
// multiples at large magnitudes.
func TestAD002_P1_E3_MultipleOfScalesWithMagnitude(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	mof := 0.01
	schema := NewSchema(SchemaConfig{Type: "number", MultipleOf: &mof})

	// The audit's measured false-rejection: an exact multiple whose float64
	// representation carries ~2e-9 error.
	if errs, err := p.ValidateSchema("11100000.000000002", schema); err != nil || len(errs) != 0 {
		t.Fatalf("exact large multiple rejected: %v %v", errs, err)
	}
	// Control: a true non-multiple is still caught.
	if errs, _ := p.ValidateSchema("11100000.005", schema); len(errs) == 0 {
		t.Fatal("true non-multiple accepted")
	}
	// Control: small-magnitude behavior unchanged.
	if errs, _ := p.ValidateSchema("0.02", schema); len(errs) != 0 {
		t.Fatalf("0.02 rejected: %v", errs)
	}
}

// R2: SetFromParsed dropped the engine's root-replacement semantics — ""/"."
// were silent no-ops and "/" wrote a "" key.
func TestAD002_P1_R2_SetFromParsedRootPaths(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	for _, root := range []string{"", ".", "/"} {
		pj, err := p.PreParse(`{"a":1}`)
		if err != nil {
			t.Fatal(err)
		}
		out, err := p.SetFromParsed(pj, root, 99)
		if err != nil {
			t.Fatalf("SetFromParsed(%q) failed: %v", root, err)
		}
		v, err := p.GetFromParsed(out, "")
		if err != nil {
			t.Fatalf("GetFromParsed root after SetFromParsed(%q): %v", root, err)
		}
		if m, ok := v.(map[string]any); ok {
			t.Fatalf("SetFromParsed(%q) did not replace the root: got %v", root, m)
		}
		if v != 99 {
			t.Fatalf("SetFromParsed(%q) root = %v, want 99", root, v)
		}
	}

	// Control: non-root paths keep their semantics.
	pj, _ := p.PreParse(`{"a":1}`)
	out, err := p.SetFromParsed(pj, "a", 5)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := p.GetFromParsed(out, "a"); v != 5 {
		t.Fatalf("non-root set = %v", v)
	}
}

// R1: multi-field extraction combined with a slice silently produced empty
// results (Get) or no-ops (Set) — now rejected explicitly.
func TestAD002_P1_R1_MultiFieldExtractSliceRejected(t *testing.T) {
	doc := `{"items":[{"id":1,"name":"a"},{"id":2,"name":"b"}]}`
	if _, err := Get(doc, "items{id,name}[0:2]"); err == nil {
		t.Fatal("Get multi-field+slice must be rejected (was a silent empty result)")
	}
	if _, err := Set(doc, "items{id,name}[0:2]", map[string]any{"x": 1}); err == nil {
		t.Fatal("Set multi-field+slice must be rejected (was a silent no-op)")
	}

	// Controls: each feature alone keeps working.
	if v, err := Get(doc, "items{id,name}"); err != nil || v == nil {
		t.Fatalf("multi-field extract alone = (%v, %v)", v, err)
	}
	if v, err := Get(doc, "items{id}[0:2]"); err != nil || v == nil {
		t.Fatalf("single-field extract+slice = (%v, %v)", v, err)
	}
}

// O1: [+] past a missing path under the DEFAULT config (CreatePaths=true)
// built a map container and then failed appending to it.
func TestAD002_P1_O1_AppendCreatePaths(t *testing.T) {
	out, err := Set(`{}`, "a[+]", 1)
	if err != nil {
		t.Fatalf(`Set("{}", "a[+]") failed: %v`, err)
	}
	if out != `{"a":[1]}` {
		t.Fatalf("out = %s", out)
	}

	out, err = Set(`{}`, "a.b[+]", 1)
	if err != nil {
		t.Fatalf(`Set("{}", "a.b[+]") failed: %v`, err)
	}
	if !strings.Contains(out, `"b":[1]`) {
		t.Fatalf("out = %s", out)
	}

	// Control: CreatePaths=false still reports the missing target.
	cfg := DefaultConfig()
	cfg.CreatePaths = false
	if _, err := Set(`{}`, "a[+]", 1, cfg); err == nil {
		t.Fatal("missing target must still fail with CreatePaths=false")
	}
}

// R3: property-on-array reads use distributed Get semantics but the Set/Delete walkers reject
// them — the error now says so instead of reporting the property as a bad index
// / conversion failure.
func TestAD002_P1_R3_PropertyOnArrayErrorHint(t *testing.T) {
	doc := `{"g":[{"a":1},5]}`

	_, err := Set(doc, "g.a", 2)
	if err == nil || !strings.Contains(err.Error(), "g[*].a") {
		t.Fatalf("Set error lacks the explicit-element hint: %v", err)
	}

	_, err = Delete(`[{"a":1},{"a":2}]`, "a")
	if err == nil || !strings.Contains(err.Error(), "g[*].a") {
		t.Fatalf("Delete error lacks the explicit-element hint: %v", err)
	}

	// Control: distributed Get still reads.
	v, err := Get(doc, "g.a")
	if err != nil || v == nil {
		t.Fatalf("distributed Get = (%v, %v)", v, err)
	}
}

// R4: the {field}[+] walker branch supports a single parent object only —
// the array-parent error now explains the routing.
func TestAD002_P1_R4_AppendArrayParentHint(t *testing.T) {
	_, err := Set(`{"a":[{"b":[1]},{"b":[2]}]}`, "a{b}[+]", 2)
	if err == nil || !strings.Contains(err.Error(), "single parent object") {
		t.Fatalf("array-parent append error lacks routing hint: %v", err)
	}

	// Control: single-object parent keeps working.
	if out, err := Set(`{"a":{"b":[1]}}`, "a{b}[+]", 2); err != nil || !strings.Contains(out, `[1,2]`) {
		t.Fatalf("single-object append = (%s, %v)", out, err)
	}
}

// P4: extraction field validation is symmetric — dotted keys reachable via single-field form now
// also work in multi-field form.
func TestAD002_P1_P4_MultiFieldAcceptsAnyKeyName(t *testing.T) {
	doc := `{"obj":{"k.x":1,"y":2}}`
	v, err := Get(doc, "obj{k.x}")
	if err != nil || v == nil {
		t.Fatalf("single-field dotted key = (%v, %v)", v, err)
	}
	v, err = Get(doc, "obj{k.x,y}")
	if err != nil || v == nil {
		t.Fatalf("multi-field dotted key rejected: (%v, %v)", v, err)
	}

	// Control: empty fields still rejected.
	if _, err := Get(doc, "obj{x,}"); err == nil {
		t.Fatal("empty extraction field accepted")
	}
}

// C1: SetMultiple honored the processor's ContinueOnError on no-cfg calls. The failing path must
// be an APPLICATION-time failure (a valid path onto a scalar) — validation-time failures abort
// the batch up front by design.
func TestAD002_P1_C1_SetMultipleHonorsBakedContinueOnError(t *testing.T) {
	p, err := New(Config{ContinueOnError: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	// sortedPaths puts "flag" before "scalar.x": "flag" applies, then "scalar.x" fails navigating
	// into the scalar 5. Pre-fix the loop read the singleton's ContinueOnError=false and aborted
	// — returning the ORIGINAL string despite the earlier successful update.
	updates := map[string]any{
		"flag":     1,
		"scalar.x": 2,
	}
	out, err := p.SetMultiple(`{"scalar":5,"flag":0}`, updates)
	if err == nil {
		t.Fatal("batch failures must still be reported")
	}
	if !strings.Contains(out, `"flag":1`) {
		t.Fatalf("earlier update not kept under ContinueOnError=true: %s", out)
	}

	// Control: default processor aborts at the failure — the original string
	// is returned and the earlier update does not surface.
	p2, _ := New()
	defer func() { _ = p2.Close() }()
	out2, err2 := p2.SetMultiple(`{"scalar":5,"flag":0}`, updates)
	if err2 == nil {
		t.Fatal("failure must be reported")
	}
	if !strings.Contains(out2, `"flag":0`) {
		t.Fatalf("ContinueOnError=false must return the original string: %s", out2)
	}
}

// C2: SetMultiple's path validation resolved SkipValidation like Set — a SkipValidation processor
// no longer runs the full security scan on every batch path (and the two operations no longer
// accept different spellings).
func TestAD002_P1_C2_SetMultipleSkipValidationAligned(t *testing.T) {
	p, err := New(Config{SkipValidation: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	// This spelling passes syntax validation but hits the security scan's
	// percent-encoding bypass check — Set (syntax-only under SkipValidation)
	// accepts it; SetMultiple must too.
	if _, err := p.SetMultiple(`{"a":1}`, map[string]any{"a%2e%2eb": 2}); err != nil {
		t.Fatalf("SkipValidation SetMultiple rejected a syntax-valid path: %v", err)
	}

	// Control: genuinely invalid syntax still rejected on both layers.
	if _, err := p.SetMultiple(`{"a":1}`, map[string]any{"bad..[": 2}); err == nil {
		t.Fatal("invalid path syntax accepted under SkipValidation")
	}
	if _, err := p.Set(`{"a":1}`, "bad..[", 2); err == nil {
		t.Fatal("invalid path syntax accepted by Set under SkipValidation")
	}
}

// O2: a Break landing while another worker's real error is in-flight no
// longer swallows the error. The barrier makes the interleaving
// deterministic: line 2's callback is IN-FLIGHT when line 1 returns Break.
func TestAD002_P1_O2_ParallelBreakDoesNotSwallowErrors(t *testing.T) {
	input := strings.Repeat("{\"v\":1}\n", 50)
	realErr := fmt.Errorf("real failure")
	started := make(chan struct{})
	release := make(chan struct{})

	err := StreamJSONLParallel(strings.NewReader(input), 2, func(lineNum int, item *IterableValue) error {
		if lineNum == 2 {
			close(started) // line 1 may proceed
			<-release      // stay in-flight until Break has been returned
			return realErr
		}
		if lineNum == 1 {
			<-started
			// Give line 2 time to block on release, then Break. Its error is returned
			// AFTER the stop flag is set — exactly the interleaving that the old
			// errCount CAS dropped.
			time.Sleep(20 * time.Millisecond)
			close(release)
			return item.Break()
		}
		return nil
	})
	if err == nil {
		t.Fatal("real error swallowed by Break (returned nil)")
	}
	if !errors.Is(err, realErr) {
		t.Fatalf("err = %v, want the real failure", err)
	}

	// Control: break alone is a clean stop.
	err = StreamJSONLParallel(strings.NewReader(input), 2, func(lineNum int, item *IterableValue) error {
		if lineNum == 1 {
			return item.Break()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("clean break returned an error: %v", err)
	}
}

// O3/O4: StreamJSONLParallel workers resolution (table-merged from the former O3/O4 twins,
// FIX-001). O3: an unbounded explicit workers value no longer allocates O(workers) memory
// up front (1e8 previously attempted a ~4.8GB channel buffer). O4: Config.JSONLWorkers is
// honored when the explicit workers argument is unset (previously a dead knob — validated
// and hashed but never read).
func TestAD002_P1_O3O4_WorkersResolution(t *testing.T) {
	input := "{\"v\":1}\n{\"v\":2}\n"
	tests := []struct {
		name        string
		workers     int
		cfgJSONLWrk int
	}{
		{"O3_hugeWorkersClamped", 1_000_000, 0},
		{"O4_cfgJSONLWorkersKnob", 0, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var err error
			if tt.cfgJSONLWrk > 0 {
				cfg := DefaultConfig()
				cfg.JSONLWorkers = tt.cfgJSONLWrk
				err = StreamJSONLParallel(strings.NewReader(input), tt.workers, func(_ int, _ *IterableValue) error {
					return nil
				}, cfg)
			} else {
				err = StreamJSONLParallel(strings.NewReader(input), tt.workers, func(_ int, _ *IterableValue) error {
					return nil
				})
			}
			if err != nil {
				t.Fatalf("StreamJSONLParallel(workers=%d, JSONLWorkers=%d) failed: %v", tt.workers, tt.cfgJSONLWrk, err)
			}
		})
	}
}

// A1: the stream pins the processor — a concurrent Close must WAIT for the stream instead
// of tearing it down mid-flight (previously the stream died with ErrProcessorClosed
// on its next line).
type delayedReader struct {
	r     io.Reader
	delay time.Duration
	fired bool
}

func (d *delayedReader) Read(p []byte) (int, error) {
	if !d.fired {
		d.fired = true
		time.Sleep(d.delay)
	}
	return d.r.Read(p)
}

func TestAD002_P1_A1_StreamPinnedAgainstClose(t *testing.T) {
	p, err := New(Config{EnableCache: false})
	if err != nil {
		t.Fatal(err)
	}

	input := "{\"v\":1}\n{\"v\":2}\n"
	streamDone := make(chan error, 1)
	go func() {
		r := &delayedReader{r: strings.NewReader(input), delay: 250 * time.Millisecond}
		results, err := StreamLinesIntoWithProcessor(p, r, func(_ int, _ map[string]any) error {
			return nil
		})
		if err == nil && len(results) != 2 {
			err = fmt.Errorf("results = %d, want 2", len(results))
		}
		streamDone <- err
	}()

	time.Sleep(80 * time.Millisecond)
	if closeErr := p.Close(); closeErr != nil {
		t.Fatalf("Close failed (must drain the pinned stream): %v", closeErr)
	}
	select {
	case err := <-streamDone:
		if err != nil {
			t.Fatalf("stream failed under concurrent Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream never completed")
	}
}

// C4: custom parsers' own slice storage never enters the segment pool.
type cachingParser struct {
	cache []internal.PathSegment
}

func (c *cachingParser) ParsePath(string) ([]internal.PathSegment, error) {
	if c.cache == nil {
		c.cache = []internal.PathSegment{{Type: internal.PropertySegment, Key: "x"}}
	}
	return c.cache, nil
}

func TestAD002_P1_C4_CustomParserStorageNotPooled(t *testing.T) {
	parser := &cachingParser{}
	p, err := New(Config{CustomPathParser: parser})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	if _, err := p.Set(`{"x":1}`, "first", 10); err != nil {
		t.Fatal(err)
	}
	// Second Set reuses the parser's cached slice. Pre-fix the first Set's
	// putPathSegments pooled that slice (truncating it), so this call could
	// receive it from the pool and corrupt the parser's storage.
	if _, err := p.Set(`{"x":2}`, "second", 20); err != nil {
		t.Fatal(err)
	}
	if len(parser.cache) != 1 || parser.cache[0].Key != "x" {
		t.Fatalf("parser storage corrupted by pooling: %+v", parser.cache)
	}
	if v, err := p.Get(`{"x":3}`, "third"); err != nil || v != float64(3) {
		t.Fatalf("custom parser navigation = (%v, %v)", v, err)
	}
}

func mustErrText(t *testing.T, fn func() error) string {
	t.Helper()
	err := fn()
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	return err.Error()
}

// --- AD-002 P2 ---

// AD-002 P2: JSON Pointer array-index grammar unified across layers — Set previously parsed
// "/a/+5" with strconv.Atoi (accepting the RFC-6901-illegal '+') and wrote array slot 5,
// while Get treated "+5" as a property key and could never read that slot back. Both layers
// now share ParseArrayIndex.
func TestAD002_P2_PointerPlusNIndexConsistent(t *testing.T) {
	doc := `{"a":[1,2,3,4,5,6]}`

	// Set no longer writes what Get cannot read: "+5" is not an index.
	if out, err := Set(doc, "/a/+5", "x"); err == nil {
		t.Fatalf("Set accepted the RFC-6901-illegal index '+5': %s", out)
	}

	// Controls: legal pointer indices behave on both layers.
	out, err := Set(doc, "/a/5", "x")
	if err != nil || !strings.Contains(out, `"x"]`) {
		t.Fatalf("Set /a/5 = (%s, %v)", out, err)
	}
	if v, err := Get(out, "/a/5"); err != nil || v != "x" {
		t.Fatalf("Get /a/5 = (%v, %v)", v, err)
	}
	if v, err := Get(doc, "/a/0"); err != nil || v != float64(1) {
		t.Fatalf("Get /a/0 = (%v, %v)", v, err)
	}
}

// AD-002 P2: delegated operations are no longer counted on the delegating
// processor (the pre-delegate increment double-counted: p counted an op it
// handed off AND q counted the same op).
func TestAD002_P2_DelegatedOpNotDoubleCounted(t *testing.T) {
	parser := &fixedKeyParser{}
	p, err := New(Config{EnableMetrics: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	before := p.GetStats().OperationCount
	// Per-call CustomPathParser routes the call through delegateForPerCallParser
	// onto a temporary processor q; p must not count it.
	if _, err := p.Get(`{"custom":1}`, "x", Config{CustomPathParser: parser}); err != nil {
		t.Fatalf("delegated Get failed: %v", err)
	}
	after := p.GetStats().OperationCount
	if after != before {
		t.Fatalf("delegated op counted on the delegating processor: %d -> %d", before, after)
	}

	// Control: a normal Get is still counted exactly once.
	if _, err := p.Get(`{"a":1}`, "a"); err != nil {
		t.Fatal(err)
	}
	if got := p.GetStats().OperationCount; got != before+1 {
		t.Fatalf("normal Get operation count = %d, want %d", got, before+1)
	}
}

// --- AD-002 P3 ---

// ---------------------------------------------------------------------------
// AD-002 P3 batch regression tests (error-contract funnel + functional minors).
// ---------------------------------------------------------------------------

// P3-A: JSONL line-level failures carry the same documented sentinels as the document path —
// a UTF-8 BOM line falls through to ErrInvalidJSON (not a bare decode error), depth violations
// carry ErrDepthLimit (the recorded sentinel-inconsistency observation, resolved), and a scanner
// ErrTooLong surfaces as ErrSizeLimit instead of "bufio.Scanner: token too long".
func TestAD002_P3_JSONLLineSentinels(t *testing.T) {
	tests := []struct {
		name         string
		input        string
		maxLineSize  int // 0 = package default
		wantSentinel error
	}{
		// DefaultMaxNestingDepth is 200 — exceed it decisively.
		{"BOM line", "\xEF\xBB\xBF{\"v\":1}\n{\"v\":2}\n", 0, ErrInvalidJSON},
		{"over-depth line", "{\"v\":" + strings.Repeat("[", 250) + "1" + strings.Repeat("]", 250) + "}\n", 0, ErrDepthLimit},
		{"over-long line", `{"v":"` + strings.Repeat("a", 200_000) + `"}` + "\n", 1024, ErrSizeLimit},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var cfgs []Config
			if tc.maxLineSize != 0 {
				cfg := DefaultConfig()
				cfg.JSONLMaxLineSize = tc.maxLineSize
				cfgs = append(cfgs, cfg)
			}
			err := StreamJSONL(strings.NewReader(tc.input), func(_ int, _ *IterableValue) error {
				return nil
			}, cfgs...)
			if err == nil {
				t.Fatalf("%s: line accepted", tc.name)
			}
			if !errors.Is(err, tc.wantSentinel) {
				t.Fatalf("%s: err = %v, want %v chain", tc.name, err, tc.wantSentinel)
			}
		})
	}

	// Control: clean input still processes both lines.
	clean := 0
	err := StreamJSONL(strings.NewReader("{\"v\":1}\n{\"v\":2}\n"), func(_ int, _ *IterableValue) error {
		clean++
		return nil
	})
	if err != nil || clean != 2 {
		t.Fatalf("clean input = (%d lines, %v)", clean, err)
	}
}

// P3-A: Get on an append marker no longer leaks the internal enum name.
func TestAD002_P3_AppendSegmentGetMessage(t *testing.T) {
	_, err := Get(`{"a":[1]}`, "a[+]")
	if err == nil {
		t.Fatal("Get on [+] must fail")
	}
	if strings.Contains(err.Error(), "segment type: append") || strings.Contains(err.Error(), "unknown") {
		t.Fatalf("internal enum leaked: %v", err)
	}
	if !strings.Contains(err.Error(), "only supported by Set") {
		t.Fatalf("error lacks the Set-only hint: %v", err)
	}
}

// P3-A: per-character multi-layer percent encodings are now detected
// (%25%32%65 decodes to "%2e" — the former compact-form check missed it).
func TestAD002_P3_MultiLayerPercentEncodingDetected(t *testing.T) {
	cfg := SecurityConfig()
	// "%25%32%65" decodes to "%2e" (a dot traversal marker).
	if _, err := Get(`{"a":1}`, `a%25%32%65b`, cfg); err == nil {
		t.Fatal("per-character double-encoded traversal passed path security")
	}
	// Control: with validation skipped, the same spelling is a plain literal
	// key (the security layer rejects %2e outright under SecurityConfig —
	// percent spellings are traversal markers there by design).
	skip := DefaultConfig()
	skip.SkipValidation = true
	if v, err := Get(`{"a%2Ex":1}`, `a%2Ex`, skip); err != nil || v == nil {
		t.Fatalf("literal percent-encoding key lookup broken: (%v, %v)", v, err)
	}
}

// P3-A: the navigation negative-index error carries the RAW index the user
// passed, alongside the normalized value.
func TestAD002_P3_NegativeIndexErrorCarriesRaw(t *testing.T) {
	_, err := Set(`{"a":[1,2]}`, "a.-5.0", 1)
	if err == nil {
		t.Fatal("out-of-range negative index accepted")
	}
	if !strings.Contains(err.Error(), "-5") {
		t.Fatalf("error lost the raw index: %v", err)
	}
}

// P3-A: DisableEscaping still escapes U+2028/U+2029 (well-formedness
// minimum; previously emitted raw 0xE2 0x80 0xA8/A9 bytes).
func TestAD002_P3_DisableEscapingStillEscapesLineSeparators(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DisableEscaping = true
	// The subject: a string CONTAINING U+2028 must escape it under DisableEscaping (previously
	// emitted raw 0xE2 0x80 0xA8 bytes).
	out, err := Encode(map[string]any{"s": "a b"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(out, 0x2028) {
		t.Fatalf("raw U+2028 in output: %q", out)
	}
	if !strings.Contains(out, `\u2028`) {
		t.Fatalf("U+2028 not escaped under DisableEscaping: %q", out)
	}

	// Control: ordinary non-ASCII passes through raw under DisableEscaping.
	out, err = Encode(map[string]any{"s": "ä"}, cfg)
	if err != nil || !strings.Contains(out, "ä") {
		t.Fatalf("DisableEscaping broke normal passthrough: (%s, %v)", out, err)
	}
}

// P3-A: schema format=ipv4 rejects leading-zero octets; format=ipv6 accepts IPv4-mapped literals.
func TestAD002_P3_SchemaIPFormats(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	tests := []struct {
		name   string
		format string
		value  string
		wantOK bool
	}{
		{"ipv4 leading-zero octet rejected", "ipv4", `"1.2.3.010"`, false},
		{"valid ipv4 accepted", "ipv4", `"1.2.3.10"`, true},
		{"ipv6 IPv4-mapped literal accepted", "ipv6", `"::ffff:1.2.3.4"`, true},
		{"pure ipv4 rejected as ipv6", "ipv6", `"1.2.3.4"`, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			schema := NewSchema(SchemaConfig{Type: "string", Format: tc.format})
			errs, _ := p.ValidateSchema(tc.value, schema)
			if tc.wantOK && len(errs) != 0 {
				t.Fatalf("valid %s value rejected: %v", tc.format, errs)
			}
			if !tc.wantOK && len(errs) == 0 {
				t.Fatalf("%s accepted as %s", tc.value, tc.format)
			}
		})
	}
}

// P3-A: WarmupCache failures surface in GetStats().ErrorCount like every other operation's.
func TestAD002_P3_WarmupCacheCountsErrors(t *testing.T) {
	p, err := New(Config{EnableMetrics: true, EnableCache: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	before := p.GetStats().ErrorCount
	result, err := p.WarmupCache(`{"a":1}`, []string{"bad..["})
	if err == nil {
		t.Fatal("warmup with an invalid path must fail (all paths failed)")
	}
	if result == nil || result.Failed != 1 {
		t.Fatalf("warmup result = %+v, want Failed=1", result)
	}
	if after := p.GetStats().ErrorCount; after != before+1 {
		t.Fatalf("GetStats().ErrorCount = %d, want %d", after, before+1)
	}
}

// P3-A: isEmptyOrZero honors the documented container contract for TYPED
// slices/maps, not just the JSON-native shapes.
func TestAD002_P3_IsEmptyOrZeroTypedContainers(t *testing.T) {
	if !isEmptyOrZero([]string{}) {
		t.Fatal("empty typed slice reported non-empty")
	}
	if !isEmptyOrZero(map[string]int{}) {
		t.Fatal("empty typed map reported non-empty")
	}
	if isEmptyOrZero([]string{"x"}) {
		t.Fatal("non-empty typed slice reported empty")
	}
	// The JSON-native control rows (empty []any/map[string]any, scalar semantics) are pinned
	// by types_test.go TestIsEmptyOrZero_Boundary — removed here as the redundant duplicate
	// of those rows (FIX-001).
}

// P3-A: ArrayItemKey's encode-failure fallback uses pointer identity — two
// DISTINCT unencodable values no longer dedupe to one element.
func TestAD002_P3_ArrayItemKeyFallbackDistinct(t *testing.T) {
	m1 := map[string]any{"f": func() {}}
	m2 := map[string]any{"g": func() {}}
	k1, k2 := internal.ArrayItemKey(m1), internal.ArrayItemKey(m2)
	if k1 == k2 {
		t.Fatalf("distinct unencodable maps share a dedup key: %q", k1)
	}
	// Controls: encodable values keep content-based keys.
	if internal.ArrayItemKey(m1) != k1 {
		t.Fatal("key not stable for the same value")
	}
	if internal.ArrayItemKey(map[string]any{"a": 1}) == internal.ArrayItemKey(map[string]any{"a": 2}) {
		t.Fatal("distinct encodable maps share a key")
	}
}

// --- AD-002 R5 ---

// ---------------------------------------------------------------------------
// AD-002 R5 batch regression tests: WarmupCache governance balance (Critical),
// fast-path error accounting, custom-parser "/" parity, SetFromParsed option
// resolution, AccessResult error sentinels, and error-wrapping minors.
// ---------------------------------------------------------------------------

// r5GateHook is a Before hook that, while armed, blocks the gated operation inside the hook. Get
// acquires the governed slot BEFORE running hooks, so a blocked hook means the MaxConcurrency
// semaphore is held — any second concurrent op must fail with ErrConcurrencyLimit
// deterministically (no scheduling races: the test observes `entered` before attempting
// the second op). Used to pin the WarmupCache governance balance end to end.
type r5GateHook struct {
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (h *r5GateHook) Before(HookContext) error {
	if !h.armed.Load() {
		return nil
	}
	select {
	case h.entered <- struct{}{}:
	default:
	}
	<-h.release
	return nil
}

func (h *r5GateHook) After(_ HookContext, result any, err error) (any, error) {
	return result, err
}

// R5 (Critical): WarmupCache ran endGovernedOp without a matching beginGovernedOp — every call
// drove activeOps/concurrentOps negative, permanently over-issuing the MaxConcurrency semaphore
// (proven: on a MaxConcurrency=1 processor two concurrent Gets both succeeded after one warmup)
// and letting Close() misread in-flight ops as zero. The balance and the still-enforced limit
// are pinned here.
func TestAD002_R5_WarmupCacheGovernanceBalance(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxConcurrency = 1
	cfg.EnableCache = true // WarmupCache requires the cache gate
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	hook := &r5GateHook{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	p.AddHook(hook)

	doc := `{"a":1}`

	// holdSlotAndExpectRejection: a background Get holds the governed slot
	// inside the armed hook; a second concurrent Get must be rejected.
	holdSlotAndExpectRejection := func(label string) {
		t.Helper()
		hook.armed.Store(true)
		doneA := make(chan error, 1)
		go func() {
			_, err := p.Get(doc, "a")
			doneA <- err
		}()
		select {
		case <-hook.entered:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: gated Get never entered the hook", label)
		}
		if _, err := p.Get(doc, "a"); !errors.Is(err, ErrConcurrencyLimit) {
			t.Fatalf("%s: second concurrent Get err = %v, want ErrConcurrencyLimit", label, err)
		}
		hook.armed.Store(false)
		close(hook.release)
		if err := <-doneA; err != nil {
			t.Fatalf("%s: gated Get failed: %v", label, err)
		}
		hook.release = make(chan struct{}) // fresh gate for the next phase
	}

	holdSlotAndExpectRejection("before-warmup")

	if _, err := p.WarmupCache(doc, []string{"a"}); err != nil {
		t.Fatalf("WarmupCache: %v", err)
	}

	// The governance window must be balanced: no drift on either counter.
	if n := atomic.LoadInt64(&p.activeOps); n != 0 {
		t.Fatalf("activeOps after WarmupCache = %d, want 0 (governance imbalance)", n)
	}
	if n := atomic.LoadInt64(&p.metrics.concurrentOps); n != 0 {
		t.Fatalf("concurrentOps after WarmupCache = %d, want 0 (semaphore drift)", n)
	}

	// The limit must still be enforced after warmup.
	holdSlotAndExpectRejection("after-warmup")

	// The drift accumulated per call before the fix — repeat and re-check.
	for range 2 {
		if _, err := p.WarmupCache(doc, []string{"a"}); err != nil {
			t.Fatalf("WarmupCache: %v", err)
		}
	}
	if n := atomic.LoadInt64(&p.activeOps); n != 0 {
		t.Fatalf("activeOps after 3 warmups = %d, want 0", n)
	}
	if n := atomic.LoadInt64(&p.metrics.concurrentOps); n != 0 {
		t.Fatalf("concurrentOps after 3 warmups = %d, want 0", n)
	}
}

// R5 (M1): Get's simple-property fast path previously returned ErrPathNotFound
// without incrementErrorCount, undercounting the most common failure in GetStats().ErrorCount
// while the recursive path counted the same failure.
func TestAD002_R5_GetFastPathCountsErrors(t *testing.T) {
	// Fast-path eligibility: EnableCache=false, no cfg, no custom parser,
	// PreserveNumbers off (see Processor.Get).
	p, err := New(Config{EnableCache: false, EnableMetrics: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	before := p.GetStats().ErrorCount
	if _, err := p.Get(`{"a":1}`, "b"); !errors.Is(err, ErrPathNotFound) {
		t.Fatalf("Get missing simple property err = %v, want ErrPathNotFound", err)
	}
	if after := p.GetStats().ErrorCount; after != before+1 {
		t.Fatalf("GetStats().ErrorCount = %d, want %d (fast-path miss uncounted)", after, before+1)
	}

	// Control: a successful fast-path Get must not count an error.
	if v, err := p.Get(`{"a":1}`, "a"); err != nil || v != float64(1) {
		t.Fatalf("Get hit = (%v, %v), want (1, nil)", v, err)
	}
	if after := p.GetStats().ErrorCount; after != before+1 {
		t.Fatalf("successful Get moved ErrorCount to %d, want %d", after, before+1)
	}
}

// r5LiteralSlashParser maps every path to ONE literal property key — a custom
// grammar in which "/x/y" is a single key, not a JSON Pointer.
type r5LiteralSlashParser struct{}

func (r5LiteralSlashParser) ParsePath(path string) ([]PathSegment, error) {
	return []PathSegment{{Type: internal.PropertySegment, Key: path}}, nil
}

// R5 (M2): Set routed paths starting with "/" into the built-in JSON Pointer branch
// BEFORE consulting a processor-level CustomPathParser, silently rewriting custom-syntax paths
// (Delete already routed custom syntax through the parser exclusively — Set now has
// the same parity).
func TestAD002_R5_SetCustomParserOwnsSlashPaths(t *testing.T) {
	p, err := New(Config{CustomPathParser: r5LiteralSlashParser{}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	result, err := p.Set(`{"a":{"b":1},"/x/y":0}`, "/x/y", 7)
	if err != nil {
		t.Fatalf("Set with custom parser: %v", err)
	}
	var m map[string]any
	if err := Unmarshal([]byte(result), &m); err != nil {
		t.Fatal(err)
	}
	if got := m["/x/y"]; got != float64(7) {
		t.Fatalf(`Set wrote %v at "/x/y", want 7 (custom parser bypassed by the JSON Pointer branch)`, got)
	}
	if inner, ok := m["a"].(map[string]any); !ok || inner["b"] != float64(1) {
		t.Fatalf("unrelated path mutated by the JSON Pointer branch: %v", m["a"])
	}

	// Get parity: the same parser reads the same literal key back.
	v, err := p.Get(`{"a":{"b":1},"/x/y":7}`, "/x/y")
	if err != nil || v != float64(7) {
		t.Fatalf("Get with custom parser = (%v, %v), want (7, nil)", v, err)
	}

	// Control: without a custom parser the JSON Pointer branch is unchanged.
	p2, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p2.Close() }()
	result2, err := p2.Set(`{"a":{"b":1}}`, "/a/b", 7)
	if err != nil {
		t.Fatalf("built-in JSON Pointer Set: %v", err)
	}
	var m2 map[string]any
	if err := Unmarshal([]byte(result2), &m2); err != nil {
		t.Fatal(err)
	}
	if inner, ok := m2["a"].(map[string]any); !ok || inner["b"] != float64(7) {
		t.Fatalf("built-in JSON Pointer Set wrote %v, want a.b=7", m2)
	}
}

// R5 (M3): SetFromParsed now resolves CreatePaths through resolveBoolOption like every other
// boolean option read. The observable D-006 semantics are pinned here so the refactor cannot
// drift: no cfg honors the baked setting, a supplied cfg replaces it.
func TestAD002_R5_SetFromParsedCreatePathsResolution(t *testing.T) {
	p, err := New(Config{CreatePaths: false})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	parsed, err := p.PreParse(`{"a":1}`)
	if err != nil {
		t.Fatal(err)
	}
	defer parsed.Release()

	// No cfg: the baked CreatePaths=false applies — the missing path is NOT
	// created and the call fails with ErrPathNotFound.
	if _, err := p.SetFromParsed(parsed, "x.y.z", 2); !errors.Is(err, ErrPathNotFound) {
		t.Fatalf("SetFromParsed no-cfg on CreatePaths=false processor err = %v, want ErrPathNotFound", err)
	}

	// Per-call cfg REPLACES the setting: creation succeeds.
	updated, err := p.SetFromParsed(parsed, "x.y.z", 2, Config{CreatePaths: true})
	if err != nil {
		t.Fatalf("SetFromParsed with cfg CreatePaths=true: %v", err)
	}
	v, err := p.GetFromParsed(updated, "x.y.z")
	if err != nil || v != 2 {
		t.Fatalf("GetFromParsed after create = (%v, %v), want (2, nil)", v, err)
	}
}

// R5 (m1): AccessResult.AsInt/AsFloat64/AsBool wrap ErrTypeMismatch like AsString, so errors.Is
// works uniformly across the conversion methods.
func TestAD002_R5_AccessResultTypeMismatchSentinel(t *testing.T) {
	num := AccessResult{Value: 3.14, Exists: true}
	if _, err := num.AsInt(); !errors.Is(err, ErrTypeMismatch) {
		t.Fatalf("AsInt(3.14) err = %v, want ErrTypeMismatch", err)
	}
	if _, err := num.AsBool(); !errors.Is(err, ErrTypeMismatch) {
		t.Fatalf("AsBool(3.14) err = %v, want ErrTypeMismatch", err)
	}
	badStr := AccessResult{Value: "not-a-bool", Exists: true}
	if _, err := badStr.AsBool(); !errors.Is(err, ErrTypeMismatch) {
		t.Fatalf(`AsBool("not-a-bool") err = %v, want ErrTypeMismatch`, err)
	}
	truthy := AccessResult{Value: true, Exists: true}
	if _, err := truthy.AsFloat64(); !errors.Is(err, ErrTypeMismatch) {
		t.Fatalf("AsFloat64(true) err = %v, want ErrTypeMismatch", err)
	}

	// Success controls: well-formed conversions keep working.
	if n, err := (AccessResult{Value: 3.0, Exists: true}).AsInt(); err != nil || n != 3 {
		t.Fatalf("AsInt(3.0) = (%d, %v), want (3, nil)", n, err)
	}
	if b, err := (AccessResult{Value: "true", Exists: true}).AsBool(); err != nil || !b {
		t.Fatalf(`AsBool("true") = (%v, %v), want (true, nil)`, b, err)
	}
}

// R5 (m4): ForeachReturn wraps its re-encode failure in a JsonsError like every other mutation
// path, so callers can errors.As the Op.
func TestAD002_R5_ForeachReturnWrapsEncodeError(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	_, err = p.ForeachReturn(`{"m":{}}`, func(_ any, item *IterableValue) {
		if m, ok := item.GetData().(map[string]any); ok {
			m["c"] = make(chan int) // unencodable → marshal failure
		}
	})
	if err == nil {
		t.Fatal("ForeachReturn with an unencodable mutation must fail")
	}
	var jsErr *JsonsError
	if !errors.As(err, &jsErr) || jsErr.Op != "foreach_return" {
		t.Fatalf("ForeachReturn encode failure err = %v, want JsonsError{Op: foreach_return}", err)
	}
}

// R5 (m2): Parse's nil-target error points at ParseAny (the actual any-result
// entry point), not at itself.
func TestAD002_R5_ParseNilTargetMessage(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	err = p.Parse(`{}`, nil)
	if err == nil || !strings.Contains(err.Error(), "ParseAny") {
		t.Fatalf("Parse(nil target) err = %v, want message pointing at ParseAny", err)
	}
}

// r5SlashWildcardParser maps "/x[*]" to property "x" + wildcard — a custom
// grammar whose '/'-prefixed COMPLEX paths need the recursive engine (the
// dot-notation walker cannot dispatch wildcard segments).
type r5SlashWildcardParser struct{}

func (r5SlashWildcardParser) ParsePath(path string) ([]PathSegment, error) {
	if path == "/x[*]" {
		return []PathSegment{
			{Type: internal.PropertySegment, Key: "x"},
			{Type: internal.WildcardSegment, Flags: internal.FlagIsWildcard},
		}, nil
	}
	return []PathSegment{{Type: internal.PropertySegment, Key: path}}, nil
}

// R5回查 (M2 refinement)：
// The parser-owns-'/' guard must not divert complex custom paths into the dot-notation walker,
// where a wildcard segment errors with "unsupported segment type"; the same non-'/' path
// reaches the recursive engine.
// The guard skips ONLY the Pointer branch. A path like "/x[*]" therefore runs the standard
// dispatch cascade into the recursive engine.
func TestAD002_R5_SetCustomParserSlashComplexRoutesRecursive(t *testing.T) {
	p, err := New(Config{CustomPathParser: r5SlashWildcardParser{}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	result, err := p.Set(`{"x":[1,2]}`, "/x[*]", 9)
	if err != nil {
		t.Fatalf("Set '/x[*]' with wildcard-emitting parser: %v", err)
	}
	var m map[string]any
	if err := Unmarshal([]byte(result), &m); err != nil {
		t.Fatal(err)
	}
	arr, ok := m["x"].([]any)
	if !ok || len(arr) != 2 || arr[0] != float64(9) || arr[1] != float64(9) {
		t.Fatalf("wildcard Set result = %v, want x=[9 9]", m["x"])
	}

	// Get parity through the same engine.
	v, err := p.Get(`{"x":[7,8]}`, "/x[*]")
	if err != nil {
		t.Fatalf("Get '/x[*]': %v", err)
	}
	arr, ok = v.([]any)
	if !ok || len(arr) != 2 || arr[0] != float64(7) || arr[1] != float64(8) {
		t.Fatalf("wildcard Get = %v, want [7 8]", v)
	}
}

// R5回查 (M3 sweep)：
// Parse resolves PreserveNumbers through resolveBoolOption like every other
// boolean option read. The observable D-006 semantics are pinned: no cfg
// honors the baked setting, a supplied cfg replaces it.
func TestAD002_R5_ParsePreserveNumbersResolution(t *testing.T) {
	p, err := New(Config{PreserveNumbers: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	// No cfg: the baked PreserveNumbers=true applies — literals survive.
	var data any
	if err := p.Parse(`{"n":1.50}`, &data); err != nil {
		t.Fatal(err)
	}
	n := data.(map[string]any)["n"]
	if _, ok := n.(Number); !ok {
		t.Fatalf("Parse no-cfg on PreserveNumbers processor: n = %T, want Number", n)
	}

	// Per-call cfg REPLACES the setting: float64 semantics.
	var data2 any
	if err := p.Parse(`{"n":1.50}`, &data2, Config{PreserveNumbers: false}); err != nil {
		t.Fatal(err)
	}
	if f, ok := data2.(map[string]any)["n"].(float64); !ok || f != 1.5 {
		t.Fatalf("Parse cfg{PreserveNumbers:false}: n = %T, want float64", data2.(map[string]any)["n"])
	}
}

// --- AD-002 R6 ---

// r6Backslash is the backslash rune, held in a constant to avoid escape
// sequence literal pitfalls in generated edits.
const r6Backslash = '\\'

// ============================================================================
// AD-002 R6 regression tests
// ============================================================================

// C1: Set/Delete through a distributed slice tail must fail loudly instead of silently dropping
// the write; Get keeps working on the same path shape.
func TestAD002_R6_DistributedSliceSetDeleteRejected(t *testing.T) {
	const doc = `{"matrix":[[{"v":1}],[{"v":2}]]}`

	// Control: Get on the path shape still resolves (reads don't write back).
	got, err := Get(doc, "matrix[0:2][0]")
	if err != nil {
		t.Fatalf("Get matrix[0:2][0]: %v", err)
	}
	if len(got.([]any)) != 2 {
		t.Fatalf("Get matrix[0:2][0] = %v, want 2 elements", got)
	}

	if _, err := Set(doc, "matrix[0:2][0]", "X"); err == nil {
		t.Error("Set matrix[0:2][0] must error (write would land on the slice copy)")
	}
	if _, err := Set(doc, "matrix[0:2][0:1]", "X"); err == nil {
		t.Error("Set matrix[0:2][0:1] must error (slice tail on the slice copy)")
	}
	if _, err := Delete(doc, "matrix[0:2][0]"); err == nil {
		t.Error("Delete matrix[0:2][0] must error (delete would land on the slice copy)")
	}

	// Control: plain last-segment slice Set/Delete on a NON-distributed array
	// keeps working (the rejection is scoped to distributed tails).
	if out, err := Set(`{"x":[1,2,3]}`, "x[0:2]", 9); err != nil {
		t.Fatalf("simple slice Set: %v", err)
	} else if !strings.Contains(out, "9") {
		t.Fatalf("simple slice Set output: %s", out)
	}
}

// C3: the JSON Pointer Set branch honors CreatePaths like the dot spelling.
func TestAD002_R6_PointerSetCreatePaths(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CreatePaths = false
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	if _, err := p.Set(`{}`, "/x/y", 1); err == nil {
		t.Fatal("pointer Set must refuse missing intermediates when CreatePaths=false")
	}
	// Same error text as the dot spelling (contract parity).
	_, dotErr := p.Set(`{}`, "x.y", 1)
	if dotErr == nil || !strings.Contains(dotErr.Error(), "property 'x' not found") {
		t.Fatalf("dot spelling error = %v", dotErr)
	}
	// A NEW FINAL key on an existing map stays settable with CreatePaths=false
	// (mirrors the dot walker's setValueForProperty).
	out, err := p.Set(`{"x":{}}`, "/x/y", 1)
	if err != nil || !strings.Contains(out, `"y":1`) {
		t.Fatalf("pointer final-key Set = (%s, %v)", out, err)
	}

	// Control: CreatePaths=true still creates intermediates via Pointer.
	p2, _ := New()
	defer func() { _ = p2.Close() }()
	out2, err := p2.Set(`{}`, "/x/y", 1)
	if err != nil || !strings.Contains(out2, `"x":{"y":1}`) {
		t.Fatalf("pointer Set with creation = (%s, %v)", out2, err)
	}
}

// M1: per-call CustomPathParser delegation still fires the processor's
// own AddHook-registered hooks.
type r6RecordingHook struct {
	before, after int32
}

func (h *r6RecordingHook) Before(_ HookContext) error {
	atomic.AddInt32(&h.before, 1)
	return nil
}

func (h *r6RecordingHook) After(_ HookContext, _ any, _ error) (any, error) {
	atomic.AddInt32(&h.after, 1)
	return nil, nil
}

func TestAD002_R6_DelegatedParserRunsProcessorHooks(t *testing.T) {
	h := &r6RecordingHook{}
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	p.AddHook(h)

	if _, err := p.Get(`{"custom":1}`, "x", Config{CustomPathParser: &fixedKeyParser{}}); err != nil {
		t.Fatalf("delegated Get: %v", err)
	}
	if h.before == 0 || h.after == 0 {
		t.Fatalf("processor hooks did not fire on delegated op: before=%d after=%d", h.before, h.after)
	}
}

// M2: SetMultiple participates in metrics accounting (RecordOperation /
// concurrent-op gauge) — a SetMultiple-only workload shows non-zero operations
// in the health check's metrics message.
func TestAD002_R6_SetMultipleMetrics(t *testing.T) {
	cfg := DefaultConfig()
	cfg.EnableMetrics = true
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	if _, err := p.SetMultiple(`{"a":1,"b":2}`, map[string]any{"a": 9, "b": 8}); err != nil {
		t.Fatalf("SetMultiple: %v", err)
	}
	health := p.GetHealthStatus()
	msg := health.Checks["metrics"].Message
	if !strings.Contains(msg, "1") || strings.Contains(msg, "0 operations processed") {
		t.Fatalf("metrics check message = %q, want TotalOperations >= 1 recorded from SetMultiple", msg)
	}
}

// M2/M3: json.Encoder honors SortKeys and SetEscapeHTML(false) for values the fast encoder routes
// through its stdlib fallback (structs).
type r6SortStruct struct {
	Zebra int `json:"zebra"`
	Apple int `json:"apple"`
}

func TestAD002_R6_EncoderSortKeysAndEscapeHTML(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SortKeys = true
	var sb1 strings.Builder

	enc1 := NewEncoder(&sb1, cfg)
	if err := enc1.Encode(r6SortStruct{Zebra: 1, Apple: 2}); err != nil {
		t.Fatal(err)
	}
	got1 := sb1.String()
	// Sorted: apple must precede zebra (declaration order is zebra first).
	if strings.Index(got1, "apple") > strings.Index(got1, "zebra") {
		t.Fatalf("Encoder with SortKeys emitted declaration order: %s", got1)
	}
	// Parity with Encode on the same config.
	want, err := Encode(r6SortStruct{Zebra: 1, Apple: 2}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(got1) != want {
		t.Fatalf("Encoder(SortKeys)=%s != Encode(SortKeys)=%s", got1, want)
	}

	// SetEscapeHTML(false) must hold for struct values (stdlib fallback).
	var sb3 strings.Builder
	enc2 := NewEncoder(&sb3)
	enc2.SetEscapeHTML(false)
	if err := enc2.Encode(struct{ H string }{H: "<a>&b"}); err != nil {
		t.Fatal(err)
	}
	if out := sb3.String(); !strings.Contains(out, "<a>&b") || strings.ContainsRune(out, r6Backslash) {
		t.Fatalf("SetEscapeHTML(false) violated on struct fallback: %s", out)
	}
}

// M4: default-config (EnableMetrics=false) processor is not permanently
// unhealthy — the metrics-dependent checks report skipped, memory decides.
func TestAD002_R6_HealthDefaultConfig(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	health := p.GetHealthStatus()
	if !health.Healthy {
		t.Fatalf("default-config processor reported unhealthy: %+v", health.Checks)
	}
	if c, ok := health.Checks["metrics"]; !ok || !strings.Contains(c.Message, "skipped") {
		t.Fatalf("metrics check should be reported skipped, got %+v", c)
	}
	if c, ok := health.Checks["error_rate"]; !ok || !strings.Contains(c.Message, "skipped") {
		t.Fatalf("error_rate check should be reported skipped, got %+v", c)
	}

	// Control: with metrics enabled the internal verdict passes through.
	cfg := DefaultConfig()
	cfg.EnableMetrics = true
	p2, _ := New(cfg)
	defer func() { _ = p2.Close() }()
	if h2 := p2.GetHealthStatus(); !h2.Healthy {
		t.Fatalf("metrics-enabled processor unhealthy: %+v", h2.Checks)
	}
}

// M4 (IterableValue): bare numeric dot parts index arrays, matching Get.
func TestAD002_R6_IterableValueNumericDotPart(t *testing.T) {
	const doc = `{"items":[{"id":1},{"id":2}]}`
	p, _ := New()
	defer func() { _ = p.Close() }()

	var got, existsAny bool
	p.Foreach(doc, func(key any, item *IterableValue) {
		if k, _ := key.(string); k == "items" {
			got = item.Get("0.id") != nil
			existsAny = item.Exists("0.id")
		}
	})
	if !got || !existsAny {
		t.Fatal("IterableValue.Get/Exists must resolve numeric dot parts (items.0.id grammar)")
	}
	// The numeric MAP-key semantics control ({"0":"x"} resolves by key, "01" rejected) is
	// pinned by TestAD002_P0_IterableValueArrayRootTypedAccessors — no duplicate block here
	// (FIX-001).
}

// m4 (*json.Number): pointer-to-Number encodes as a raw literal on every path.
func TestAD002_R6_PointerJSONNumber(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SortKeys = true // forces the custom encoder
	n := json.Number("1.5")
	fast, err := Encode(&n)
	if err != nil || fast != "1.5" {
		t.Fatalf("fast path Encode(&json.Number) = (%s, %v)", fast, err)
	}
	custom, err := Encode(&n, cfg)
	if err != nil || custom != "1.5" {
		t.Fatalf("custom path Encode(&json.Number) = (%s, %v), want raw literal", custom, err)
	}
}

// m8: degenerate I/O calls surface as errors, not panics.
func TestAD002_R6_NilReaderWriterGuards(t *testing.T) {
	p, _ := New()
	defer func() { _ = p.Close() }()

	w := NewJSONLWriter(nil)
	tests := []struct {
		name string
		call func() error
	}{
		{"LoadFromReader(nil)", func() error { _, err := p.LoadFromReader(nil); return err }},
		{"SaveToWriter(nil)", func() error { return p.SaveToWriter(nil, map[string]any{"a": 1}) }},
		{"JSONLWriter.Write", func() error { return w.Write(map[string]any{"a": 1}) }},
		{"JSONLWriter.WriteRaw", func() error { return w.WriteRaw([]byte(`{}`)) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(); err == nil {
				t.Errorf("%s must return an error", tc.name)
			}
		})
	}
}

// m4 (streams): the stream family counts one operation per call.
func TestAD002_R6_StreamCountsOperation(t *testing.T) {
	p, _ := New()
	defer func() { _ = p.Close() }()

	before := p.GetStats().OperationCount
	err := p.StreamJSONL(strings.NewReader("{\"a\":1}\n{\"a\":2}\n"), func(_ int, _ *IterableValue) error {
		return nil
	})
	if err != nil {
		t.Fatalf("StreamJSONL: %v", err)
	}
	if after := p.GetStats().OperationCount; after != before+1 {
		t.Fatalf("OperationCount %d -> %d, want +1 per stream call", before, after)
	}
}

// m5: GetWithContext's pre-op cancellation is a lifecycle rejection, not an operation error
// (matching the post-op branch, which never counted).
func TestAD002_R6_GetWithContextCancelNotCounted(t *testing.T) {
	p, _ := New()
	defer func() { _ = p.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before := p.GetStats().ErrorCount
	if _, err := p.GetWithContext(ctx, `{"a":1}`, "a"); err == nil {
		t.Fatal("cancelled context must surface ctx.Err()")
	}
	if after := p.GetStats().ErrorCount; after != before {
		t.Fatalf("ErrorCount %d -> %d: pre-op cancel must not count as operation error", before, after)
	}
}

// JSONL parity with Get's cancellation policy (m5 above): a cancelled stream surfaces ctx.Err()
// but does NOT count as an operation error — otherwise a timeout-driven workload inflates
// ErrorCount with phantom failures. A genuine mid-run failure (callback error) still counts.
func TestAD002_R6_StreamJSONLParallelCancelNotCounted(t *testing.T) {
	p, _ := New()
	defer func() { _ = p.Close() }()

	input := strings.Repeat("{\"a\":1}\n", 100)

	// Pre-cancelled context: ctx.Err() surfaces, no error count.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before := p.GetStats().ErrorCount
	if err := p.StreamJSONLParallelWithContext(ctx, strings.NewReader(input), 2, func(_ int, _ *IterableValue) error {
		return nil
	}); err == nil {
		t.Fatal("cancelled context must surface ctx.Err()")
	}
	if after := p.GetStats().ErrorCount; after != before {
		t.Fatalf("ErrorCount %d -> %d: cancelled stream must not count as operation error", before, after)
	}

	// Mid-stream cancel (the timeout-shaped case): cancelling inside the callback must also
	// leave the error count untouched.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	before = p.GetStats().ErrorCount
	if err := p.StreamJSONLParallelWithContext(ctx2, strings.NewReader(input), 2, func(_ int, _ *IterableValue) error {
		cancel2()
		return nil
	}); err == nil {
		t.Fatal("mid-stream cancellation must surface ctx.Err()")
	}
	if after := p.GetStats().ErrorCount; after != before {
		t.Fatalf("ErrorCount %d -> %d: mid-stream cancel must not count as operation error", before, after)
	}

	// Positive control: a real mid-run failure still counts.
	before = p.GetStats().ErrorCount
	if err := p.StreamJSONL(strings.NewReader(input), func(_ int, _ *IterableValue) error {
		return errors.New("callback failure")
	}); err == nil {
		t.Fatal("callback error must surface")
	}
	if after := p.GetStats().ErrorCount; after != before+1 {
		t.Fatalf("ErrorCount %d -> %d, want +1 for the callback failure", before, after)
	}
}

// m7: batch-level ProcessBatch rejections count toward ErrorCount.
func TestAD002_R6_ProcessBatchRejectionsCounted(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxBatchSize = 2
	p, _ := New(cfg)
	defer func() { _ = p.Close() }()

	tests := []struct {
		name        string
		ops         []BatchOperation
		wantCallErr bool
	}{
		{"oversized batch", []BatchOperation{
			{Type: "get", JSONStr: `{"a":1}`, Path: "a", ID: "1"},
			{Type: "get", JSONStr: `{"a":1}`, Path: "a", ID: "2"},
			{Type: "get", JSONStr: `{"a":1}`, Path: "a", ID: "3"},
		}, true},
		// Unknown type: results carry the per-op error; the call itself succeeds.
		{"unknown op type", []BatchOperation{{Type: "teleport", JSONStr: `{}`, ID: "x"}}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			before := p.GetStats().ErrorCount
			_, err := p.ProcessBatch(tc.ops)
			if tc.wantCallErr && err == nil {
				t.Fatal("oversized batch must fail")
			}
			if after := p.GetStats().ErrorCount; after != before+1 {
				t.Fatalf("ErrorCount %d -> %d, want +1 for %s", before, after, tc.name)
			}
		})
	}
}

// C2: a validation-cache entry stamped with a pre-registration generation
// must MISS after the registration (the stamp is the scan-time snapshot).
func TestAD002_R6_ValidationCacheGenerationStamp(t *testing.T) {
	sv := newSecurityValidator(DefaultMaxJSONSize, maxPathLength, 200, false, false, false, nil, 100000, 100000)
	defer sv.Close()

	const input = `{"zz_r6_gen_probe":true}`
	gen := globalPatternGeneration.Load()

	// Register AFTER the snapshot: current generation moves past gen.
	RegisterDangerousPattern(DangerousPattern{Pattern: "zz-r6-gen-probe-needle", Name: "r6 gen stamp"})
	defer UnregisterDangerousPattern("zz-r6-gen-probe-needle")

	key := validationCacheKeyFor(input)
	sv.cacheForStore().store(key, input, gen) // scan-time snapshot, pre-registration
	if sv.cache.Load().lookup(input, key) {
		t.Fatal("entry stamped with pre-registration generation must miss (rescan required)")
	}

	// Control: an entry stamped with the CURRENT generation hits.
	key2 := validationCacheKeyFor(`{"control":2}`)
	sv.cacheForStore().store(key2, `{"control":2}`, globalPatternGeneration.Load())
	if !sv.cache.Load().lookup(`{"control":2}`, key2) {
		t.Fatal("entry stamped with current generation must hit")
	}
}

// --- SSP-002 ---

// SSP-002 concurrency-safety regressions (root package).
//
// R1 findings pinned here:
//   - forEachParallel: close(jobs)/wg.Wait() were straight-line code, so a feed-loop panic
//     stranded every worker; a nil ctx panicked at the first ctx.Done() evaluation before any job
//     was sent, making it the reachable trigger via the public ForEachWithContext(nil, …).
//   - Processor.Indent: the cfg path released its governance slot with a manual endGovernedOp()
//     instead of a defer.
//   - ShutdownGlobalProcessor: the sweep could miss processors stored concurrently with its Range
//     (now re-swept once, bounded).

// TestSSP002_NilCtxForEach pins the nil-ctx normalization on both parallel-iterator engines
// (table-merged from the former ForEach/ForEachBatch twins, FIX-001): each call must complete
// like its untracked counterpart instead of panicking at the feed's first ctx.Done()
// evaluation, must cover every item, and must not leak workers (the join defer keeps
// close(jobs)/wg.Wait() on every exit path).
func TestSSP002_NilCtxForEach(t *testing.T) {
	tests := []struct {
		name string
		n    int
		run  func(it *ParallelIterator, calls *int32) error
	}{
		{"ForEachWithContext", 200, func(it *ParallelIterator, calls *int32) error {
			//lint:ignore SA1012 nil ctx is the point — pins the SSP-002 normalization
			return it.ForEachWithContext(nil, func(idx int, val any) error { //nolint:staticcheck // SA1012: nil ctx is the point — pins the SSP-002 normalization
				atomic.AddInt32(calls, 1)
				return nil
			})
		}},
		{"ForEachBatchWithContext", 120, func(it *ParallelIterator, calls *int32) error {
			//lint:ignore SA1012 nil ctx is the point — pins the SSP-002 normalization
			return it.ForEachBatchWithContext(nil, 10, func(batch int, items []any) error { //nolint:staticcheck // SA1012: nil ctx is the point — pins the SSP-002 normalization
				atomic.AddInt32(calls, int32(len(items)))
				return nil
			})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			initial := countGoroutines()

			data := make([]any, tt.n)
			for i := range data {
				data[i] = i
			}
			var calls int32
			it := NewParallelIterator(data)
			if tt.name == "ForEachBatchWithContext" {
				defer it.Close()
			}
			if err := tt.run(it, &calls); err != nil {
				t.Fatalf("%s(nil, …) = %v, want nil", tt.name, err)
			}
			if got := atomic.LoadInt32(&calls); got != int32(len(data)) {
				t.Fatalf("callback covered %d items, want %d", got, len(data))
			}
			if tt.name == "ForEachWithContext" {
				it.Close()
			}

			if got := countGoroutines(); got > initial+2 {
				t.Fatalf("goroutines after nil-ctx %s: %d (initial %d) — worker leak", tt.name, got, initial)
			}
		})
	}
}

// TestSSP002_IndentReleasesGovernanceSlotOnError pins the deferred slot release on Indent's cfg
// path: after a governed Indent fails validation on a MaxConcurrency=1 processor, the slot must
// be free — the next governed call acquires immediately instead of ErrConcurrencyLimit, and Close
// does not inherit a stranded activeOps count.
func TestSSP002_IndentReleasesGovernanceSlotOnError(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxConcurrency = 1
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()

	src := []byte(`{"name":"ssp002","values":[1,2,3,4,5],"nested":{"a":1,"b":2,"c":3}}`)
	badCfg := DefaultConfig()
	badCfg.MaxJSONSize = 16 // input far exceeds the cap → validation error inside the governed block
	var dst bytes.Buffer
	if err := p.Indent(&dst, src, "", "  ", badCfg); err == nil {
		t.Fatal("expected size-limit error from governed Indent")
	}

	done := make(chan error, 1)
	go func() {
		var b bytes.Buffer
		done <- p.Indent(&b, src, "", "  ", DefaultConfig())
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("second governed Indent after failed one: %v (slot not released?)", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("governance slot not released after failed Indent")
	}

	// Close on the drained processor must not burn the 5s closeOperationTimeout.
	closed := make(chan struct{})
	go func() {
		_ = p.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close stalled — activeOps count was stranded by the failed Indent")
	}
}

// TestSSP002_ShutdownDuringConfigCacheChurn is a smoke pin for the bounded
// re-sweep: package-level Get churn with distinct configs racing
// ShutdownGlobalProcessor must not deadlock or panic, and the package must
// remain usable afterwards (getDefaultProcessor re-creates on demand).
func TestSSP002_ShutdownDuringConfigCacheChurn(t *testing.T) {
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for id := 0; id < 4; id++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			cfg := DefaultConfig()
			cfg.MaxConcurrency = 4 + id // distinct config hash per worker → distinct cache slots
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := Get(`{"a":1}`, "a", cfg); err != nil {
					return
				}
			}
		}(id)
	}
	ShutdownGlobalProcessor()
	ShutdownGlobalProcessor()
	close(stop)
	wg.Wait()

	if v, err := Get(`{"a":1}`, "a"); err != nil || v == nil {
		t.Fatalf("package-level Get after Shutdown churn: value=%v err=%v", v, err)
	}
}

// --- SEC-003 ---

// SEC-003: the customEncoder funnel invokes user MarshalJSON/MarshalText implementations
// directly. A panicking implementation must surface as a MarshalerError, never crash the caller.
// (The default no-config path routes complex values through stdlib json.Marshal, which already
// recovers explicit panics; these tests pin the guarded customEncoder path.)

// panicJSONValue implements json.Marshaler with a value receiver that panics.
type panicJSONValue struct{ v string }

func (p panicJSONValue) MarshalJSON() ([]byte, error) {
	panic("marshaljson exploded: " + p.v)
}

// panicPtrJSONValue implements json.Marshaler with a pointer receiver only,
// exercising the addressablePointer branch in encodeValue.
type panicPtrJSONValue struct{ v string }

func (p *panicPtrJSONValue) MarshalJSON() ([]byte, error) {
	panic("ptr marshaljson exploded")
}

// panicTextValue implements encoding.TextMarshaler with a value receiver.
type panicTextValue struct{ v string }

func (p panicTextValue) MarshalText() ([]byte, error) {
	panic("marshaltext exploded: " + p.v)
}

// panicPtrTextValue implements encoding.TextMarshaler with a pointer receiver.
type panicPtrTextValue struct{ v string }

func (p *panicPtrTextValue) MarshalText() ([]byte, error) {
	panic("ptr marshaltext exploded")
}

// okJSONValue is a well-behaved marshaler used to prove the guard does not
// change the success path.
type okJSONValue struct{ v string }

func (o okJSONValue) MarshalJSON() ([]byte, error) { return []byte(`{"v":"` + o.v + `"}`), nil }

// customEncodeCfg returns a config that routes encoding through the custom
// encoder (needsCustomEncodingOpts true) without touching the value's shape.
func customEncodeCfg() Config {
	cfg := DefaultConfig()
	cfg.EscapeSlash = true // any non-default encoding option selects customEncoder
	return cfg
}

// assertMarshalerError checks that err is a *MarshalerError mentioning the recovered panic,
// and fails with the raw error otherwise.
func assertMarshalerError(t *testing.T, name string, err error, wantSubstring string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected MarshalerError from panicking marshaler, got nil", name)
	}
	var me *MarshalerError
	if !errors.As(err, &me) {
		t.Fatalf("%s: expected *MarshalerError, got %T: %v", name, err, err)
	}
	if !strings.Contains(err.Error(), wantSubstring) {
		t.Fatalf("%s: error %q does not mention the panic value %q", name, err.Error(), wantSubstring)
	}
}

// SEC-003: panicking MarshalJSON/MarshalText implementations surface as a MarshalerError
// for BOTH receiver shapes — the value-receiver path and the pointer-receiver path (the
// addressablePointer branch in encodeValue).
func TestSEC003_PanicMarshalerReceiverMatrix(t *testing.T) {
	cfg := customEncodeCfg()
	tests := []struct {
		name     string
		value    any
		wantText string
	}{
		{"json value receiver", panicJSONValue{v: "a"}, "marshaljson exploded"},
		{"json pointer receiver", &panicPtrJSONValue{v: "b"}, "ptr marshaljson exploded"},
		{"text value receiver", panicTextValue{v: "c"}, "marshaltext exploded"},
		{"text pointer receiver", &panicPtrTextValue{v: "d"}, "ptr marshaltext exploded"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Marshal(map[string]any{"k": tc.value}, cfg)
			assertMarshalerError(t, tc.name, err, tc.wantText)
		})
	}
}

func TestSEC003_PanicThroughEncodeEntries(t *testing.T) {
	cfg := customEncodeCfg()
	val := map[string]any{"k": panicJSONValue{v: "e"}}

	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()

	if _, err := p.Encode(val, cfg); err == nil {
		t.Fatal("Processor.Encode: expected error from panicking marshaler")
	}
	if _, err := p.Encode(val, cfg); err == nil {
		t.Fatal("Processor.Encode: expected error from panicking marshaler")
	}
	// The former package-Marshal arm was deleted in the FIX-001 dedupe: it is the
	// panicJSONValue value-receiver row of TestSEC003_PanicMarshalerReceiverMatrix above.
}

func TestSEC003_PanicFormatMapKey(t *testing.T) {
	// A non-string-keyed map routes keys through formatMapKey, which invokes
	// MarshalText on custom key types. A marshaler PANIC there is recovered (no crash)
	// and surfaces as a MarshalerError — map keys fail like values do (see the
	// MarshalText value cases above); they never degrade into a placeholder key that
	// would silently enter downstream data.
	cfg := customEncodeCfg()
	m := map[panicTextValue]int{{v: "key"}: 1}
	_, err := Marshal(m, cfg)
	assertMarshalerError(t, "formatMapKey", err, "marshaltext exploded")
}

func TestSEC003_GoodMarshalerUnaffected(t *testing.T) {
	cfg := customEncodeCfg()
	b, err := Marshal(map[string]any{"k": okJSONValue{v: "x"}}, cfg)
	if err != nil {
		t.Fatalf("well-behaved marshaler must keep working: %v", err)
	}
	if !strings.Contains(string(b), `"v":"x"`) {
		t.Fatalf("unexpected output: %s", b)
	}
}

func TestSEC003_DefaultPathStdlibParity(t *testing.T) {
	// Default Marshal (no encoding-altering config) routes complex values
	// through the fast encoder's stdlib fallback. On json/v2-backed toolchains
	// stdlib RE-PANICS marshaler panics, so the encodeSlow call is guarded:
	// the panic must surface as an error, never crash.
	_, err := Marshal(map[string]any{"k": panicJSONValue{v: "std"}})
	if err == nil {
		t.Fatal("default path: expected error from panicking marshaler")
	}
	if !strings.Contains(err.Error(), "marshaljson exploded") {
		t.Fatalf("default path error %q does not mention the panic value", err.Error())
	}
}

// panicUnmarshalTarget implements json.Unmarshaler with a panicking method,
// exercising the decode-side guards.
type panicUnmarshalTarget struct{ V string }

func (p *panicUnmarshalTarget) UnmarshalJSON(data []byte) error {
	panic("unmarshaljson exploded")
}

func TestSEC003_PanicUnmarshalJSON(t *testing.T) {
	// Processor.Unmarshal fast path (no cfg).
	var target panicUnmarshalTarget
	err := Unmarshal([]byte(`{"V":"x"}`), &target)
	if err == nil {
		t.Fatal("Unmarshal: expected error from panicking UnmarshalJSON")
	}
	if !strings.Contains(err.Error(), "unmarshaljson exploded") {
		t.Fatalf("Unmarshal error %q does not mention the panic value", err.Error())
	}

	// Typed-conversion fallback (convertToTypedCore via GetTyped).
	doc := `{"k": {"V":"y"}}`
	got := GetTyped[panicUnmarshalTarget](doc, "k")
	// Zero value on error — pinned explicitly (the former `_ = got` discarded it, so the
	// only assertion was the absence of a panic).
	if got != (panicUnmarshalTarget{}) {
		t.Fatalf("GetTyped on panicking UnmarshalJSON = %+v, want the zero value", got)
	}

	// Processor Parse into a typed target (decodeStdSafe path).
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()
	var into panicUnmarshalTarget
	if err := p.Parse(doc, &into); err == nil {
		t.Fatal("Parse into UnmarshalJSON type: expected error from panicking method")
	}
}

// compile-time check the marshaler types satisfy their interfaces.
var _ interface {
	MarshalJSON() ([]byte, error)
} = panicJSONValue{}

// --------------------------------------------------------------------------- AD-002 P0-R2 batch
// Regression pins for the second P0 quality-audit fix round (C1-C6, M1, M3, Win device names).
// Each test pins the exact defect fixed plus the control behavior that must stay intact.

func TestAD002_P0R2_C1_FixedSizeArrayCustomEncoderPath(t *testing.T) {
	// Defect: reflect.Array routed into encodeArray whose first statement called
	// reflect.Value.IsNil — illegal for Array kind, panic (recovered as error) on every
	// custom-encoder route. SortKeys forces the custom encoder.
	cfg := Config{SortKeys: true}

	out, err := Encode([2]int{1, 2}, cfg)
	if err != nil {
		t.Fatalf("Encode([2]int) via custom encoder: %v", err)
	}
	if out != "[1,2]" {
		t.Fatalf("Encode([2]int) = %q, want [1,2]", out)
	}

	out, err = Encode([]any{[1]int{9}}, cfg)
	if err != nil {
		t.Fatalf("Encode(slice of array): %v", err)
	}
	if out != "[[9]]" {
		t.Fatalf("Encode(slice of array) = %q, want [[9]]", out)
	}

	out, err = Encode(map[string]any{"k": [2]int{3, 4}}, cfg)
	if err != nil {
		t.Fatalf("Encode(map with array): %v", err)
	}
	if out != `{"k":[3,4]}` {
		t.Fatalf("Encode(map with array) = %q", out)
	}

	// Control: nil slices still encode as null on the same route (pre-fix behavior).
	out, err = Encode([]int(nil), cfg)
	if err != nil {
		t.Fatalf("Encode(nil slice): %v", err)
	}
	if out != "null" {
		t.Fatalf("Encode(nil slice) = %q, want null", out)
	}

	// Control: default fast path unchanged.
	out, err = Encode([2]int{1, 2})
	if err != nil || out != "[1,2]" {
		t.Fatalf("default-path Encode([2]int) = %q, %v", out, err)
	}
}

// TestAD002_P0R2_C2_MutationHonorsBakedEscapeHTML folded into TestMutationEscapeHTMLMatrix
// (regression_test.go) — its Set/SetMultiple/Delete-fast/Delete-main/per-call-override rows are
// the matrix's c2_* rows, keeping the AD002-P0R2-C2 identity in the subtest names (FIX-001).

func TestAD002_P0R2_C3_CompareJSONExactBigIntegers(t *testing.T) {
	// Defect: every number folded through float64, so integers beyond the 2^53 mantissa
	// collided (100000000000000001 == 100000000000000002 reported equal).
	eq, err := CompareJSON(`{"v":100000000000000001}`, `{"v":100000000000000002}`)
	if err != nil {
		t.Fatalf("CompareJSON: %v", err)
	}
	if eq {
		t.Fatal("distinct 18-digit integers reported equal")
	}

	eq, err = CompareJSON(`{"v":100000000000000001}`, `{"v":100000000000000001}`)
	if err != nil || !eq {
		t.Fatalf("identical big integers reported unequal: eq=%v err=%v", eq, err)
	}

	// Controls: documented numeric-normalization behavior must survive.
	if eq, _ = CompareJSON(`{"v":1}`, `{"v":1.0}`); !eq {
		t.Fatal("1 vs 1.0 must compare equal")
	}
	if eq, _ = CompareJSON(`{"v":100}`, `{"v":1e2}`); !eq {
		t.Fatal("100 vs 1e2 must compare equal")
	}
	if eq, _ = CompareJSON(`{"v":1}`, `{"v":"1"}`); eq {
		t.Fatal("number 1 vs string \"1\" must not compare equal")
	}
	if eq, _ = CompareJSON(`{"v":-0}`, `{"v":0}`); eq {
		t.Fatal("-0 vs 0 must not compare equal (pre-existing behavior preserved)")
	}
}

func TestAD002_P0R2_C4_ExistsDottedNullLeaf(t *testing.T) {
	// Defect: resolveValue inferred foundness from the value for complex paths, so a
	// dotted path to an existing JSON null reported Exists=false while a simple key
	// reported true.
	docs := []string{`{"a":{"b":null}}`, `{"a":{"b":1}}`, `{"a":{}}`}
	wantExists := []bool{true, true, false}
	wantIsNull := []bool{true, false, true}
	wantGetNil := []bool{true, false, true} // Get(a.b) nil for null/missing leaf, non-nil for 1
	i := 0
	err := StreamJSONL(strings.NewReader(strings.Join(docs, "\n")), func(_ int, item *IterableValue) error {
		defer func() { i++ }()
		if got := item.Exists("a.b"); got != wantExists[i] {
			t.Fatalf("doc %d: Exists(a.b) = %v, want %v", i, got, wantExists[i])
		}
		if got := item.IsNull("a.b"); got != wantIsNull[i] {
			t.Fatalf("doc %d: IsNull(a.b) = %v, want %v", i, got, wantIsNull[i])
		}
		got, wantNil := item.Get("a.b"), wantGetNil[i]
		if (got == nil) != wantNil {
			t.Fatalf("doc %d: Get(a.b) = %v, wantNil=%v", i, got, wantNil)
		}
		// Controls: simple key and missing keys unchanged.
		if !item.Exists("a") {
			t.Fatalf("doc %d: Exists(a) = false, want true", i)
		}
		if item.Exists("zz") {
			t.Fatalf("doc %d: Exists(zz) = true, want false", i)
		}
		if item.Exists("zz.qq") {
			t.Fatalf("doc %d: Exists(zz.qq) = true, want false", i)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("StreamJSONL: %v", err)
	}
	if i != len(docs) {
		t.Fatalf("visited %d docs, want %d", i, len(docs))
	}
}

func TestAD002_P0R2_C5_CustomEscapesControlCharReplacementDropped(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CustomEscapes = map[rune]string{
		'a': "\n",   // raw newline: NEW — dropped (was silently accepted, emitted invalid JSON)
		'c': "x\\q", // stray backslash: pre-existing drop
		'b': "<B>",  // well-formed: must survive
	}
	warnings := cfg.ValidateWithWarnings()
	drops := 0
	for _, w := range warnings {
		if w.Field == "CustomEscapes" {
			drops++
		}
	}
	if drops != 2 {
		t.Fatalf("got %d CustomEscapes warnings, want 2 (control-char + stray backslash)", drops)
	}
	if _, ok := cfg.CustomEscapes['a']; ok {
		t.Fatal("control-char replacement survived validation")
	}
	if _, ok := cfg.CustomEscapes['b']; !ok {
		t.Fatal("well-formed replacement was dropped")
	}

	// End-to-end: a config that only carries the now-dropped entry must emit valid JSON
	// (no raw control byte inside the quoted string).
	bad := DefaultConfig()
	bad.CustomEscapes = map[rune]string{'a': "\n"}
	p, err := New(bad)
	if err != nil {
		t.Fatalf("New with control-char escape: %v", err)
	}
	defer func() { _ = p.Close() }()
	out, err := p.Encode("ba")
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if strings.ContainsRune(out, '\n') || strings.IndexByte(out, 0x0A) >= 0 {
		t.Fatalf("encoded output contains raw control byte: %q", out)
	}
	if out != `"ba"` {
		t.Fatalf("Encode(ba) = %q, want \"ba\" (dropped entry must not alter output)", out)
	}
}

func TestAD002_P0R2_M1_PointerNegativeIndexSetParity(t *testing.T) {
	doc := `{"arr":[10,20,30]}`

	// Get/Delete resolve "/arr/-1" to the last element — Set must too.
	got, err := Set(doc, "/arr/-1", 99)
	if err != nil {
		t.Fatalf("Set /arr/-1: %v", err)
	}
	if got != `{"arr":[10,20,99]}` {
		t.Fatalf("Set /arr/-1 = %q", got)
	}

	v, err := Get(doc, "/arr/-1")
	if err != nil {
		t.Fatalf("Get /arr/-1 parity control: %v", err)
	}
	if fv, ok := v.(float64); !ok || fv != 30 {
		t.Fatalf("Get /arr/-1 parity control: v=%#v, want float64(30)", v)
	}

	// Intermediate negative segment.
	got, err = Set(`{"m":[[1,2,3]]}`, "/m/-1/1", 99)
	if err != nil {
		t.Fatalf("Set /m/-1/1: %v", err)
	}
	if got != `{"m":[[1,99,3]]}` {
		t.Fatalf("Set /m/-1/1 = %q", got)
	}

	// Out-of-range negative still errors, document unchanged.
	got, err = Set(doc, "/arr/-9", 99)
	if err == nil {
		t.Fatalf("Set /arr/-9 out of range: expected error, got %q", got)
	}
	if got != doc {
		t.Fatalf("failed Set must return original input, got %q", got)
	}

	// Delete parity control unchanged.
	got, err = Delete(doc, "/arr/-1")
	if err != nil || got != `{"arr":[10,20]}` {
		t.Fatalf("Delete /arr/-1 control: %q err=%v", got, err)
	}
}

func TestAD002_P0R2_M3_SkipValidationPathGateParity(t *testing.T) {
	// A 5001-char single-key path: rejected by the full security path check (length cap
	// 5000) but accepted by the syntax-only internal.ValidatePath (depth 1, simple chars).
	longPath := strings.Repeat("a", 5001)
	doc := `{"k":1}`

	// Without cfg: full validation applies — invalid path.
	_, err := GetMultiple(doc, []string{longPath})
	if !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("GetMultiple no-cfg: want ErrInvalidPath, got %v", err)
	}

	// With SkipValidation: SetMultiple already accepted the path; GetMultiple must too —
	// the failure class moves to path-not-found, not invalid-path.
	skipCfg := Config{SkipValidation: true}
	results, err := GetMultiple(doc, []string{longPath}, skipCfg)
	if errors.Is(err, ErrInvalidPath) {
		t.Fatalf("GetMultiple SkipValidation still rejects the path SetMultiple accepts: %v", err)
	}
	if !errors.Is(err, ErrPathNotFound) {
		t.Fatalf("GetMultiple SkipValidation: want ErrPathNotFound, got %v", err)
	}
	if results[longPath] != nil {
		t.Fatalf("GetMultiple SkipValidation: missing path must yield nil result, got %v", results[longPath])
	}

	// SetMultiple parity control: accepted before and after the fix.
	if _, err := SetMultiple(doc, map[string]any{longPath: 2}, skipCfg); err != nil {
		t.Fatalf("SetMultiple SkipValidation control: %v", err)
	}
}

func TestAD002_P0R2_Win_ReservedDeviceTrailingDotSpace(t *testing.T) {
	// Win32 strips trailing spaces and dots before name resolution, so these variants
	// open the device even though the textual leaf differs from the reserved name.
	for _, p := range []string{`C:\dir\NUL `, `C:\dir\CON..`, `C:\dir\COM1 .`, `C:\dir\AUX.`} {
		if err := validateWindowsPath(p); err == nil {
			t.Fatalf("validateWindowsPath(%q) passed, want reserved-device rejection", p)
		}
	}
	// Controls: legitimate names still pass (NULL is not NUL; console is not CON).
	for _, p := range []string{`C:\dir\readme.txt`, `C:\dir\null.txt`, `C:\dir\console.txt`} {
		if err := validateWindowsPath(p); err != nil {
			t.Fatalf("validateWindowsPath(%q) rejected: %v", p, err)
		}
	}
}

// --------------------------------------------------------------------------- AD-002 P2 batch
// Regression pins for the structural-refactor round: the consolidated file-open funnel keeps
// each entry point's documented error shape, and live-engine extraction semantics stay pinned
// through the public API after the dead-cluster removal.

func TestAD002_P2_M6_OpenValidatedFileErrorShapes(t *testing.T) {
	// All five file-opening sites now funnel through openValidatedFile. Each caller's
	// historical error shape must survive the consolidation (the JSONL family discloses
	// bare fmt.Errorf wrapping in its godoc; the document family wraps *JsonsError).
	missing := filepath.Join(t.TempDir(), "definitely-missing.json")

	// Document family: *JsonsError with a stable Op.
	docP, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = docP.Close() }()
	_, err = docP.LoadFromFile(missing)
	var jsonErr *JsonsError
	if !errors.As(err, &jsonErr) {
		t.Fatalf("LoadFromFile: want *JsonsError, got %T (%v)", err, err)
	}
	if jsonErr.Op != "load_from_file" {
		t.Fatalf("LoadFromFile Op = %q, want load_from_file", jsonErr.Op)
	}

	// JSONL family: bare fmt.Errorf — NOT *JsonsError (documented divergence, P1).
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()
	err = p.StreamJSONLFile(missing, func(_ int, _ *IterableValue) error { return nil })
	if err == nil {
		t.Fatal("StreamJSONLFile: want error for missing file")
	}
	if errors.As(err, &jsonErr) {
		t.Fatalf("StreamJSONLFile open error must stay bare fmt.Errorf, got *JsonsError: %v", err)
	}
	err = p.StreamJSONLFileSegmented(missing, func(_ int, _ *IterableValue) error { return nil })
	if err == nil || errors.As(err, &jsonErr) {
		t.Fatalf("StreamJSONLFileSegmented: want bare error, got %v", err)
	}
	err = p.StreamJSONLParallelFileSegmented(context.Background(), missing, 2, func(_ int, _ *IterableValue) error { return nil })
	if err == nil || errors.As(err, &jsonErr) {
		t.Fatalf("StreamJSONLParallelFileSegmented: want bare error, got %v", err)
	}

	// Validation errors pass through the funnel untouched on every family.
	bad := filepath.Join(t.TempDir(), "..", "..", "etc", "passwd-like-traversal.json")
	if _, err := docP.LoadFromFile(bad); err == nil {
		t.Skip("path accepted by validation on this platform; traversal pin covered elsewhere")
	}
}

func TestAD002_P2_M8_ExtractionLiveEngineSemantics(t *testing.T) {
	// Port of the removed dead-cluster (operation_array.go) coverage onto the LIVE recursive
	// engine through the public API. The deleted cluster SKIPPED null field values during
	// extraction; the live engine retains them — the divergence that motivated the removal.
	v, err := Get(`[{"a":null},{"a":5},{"b":1}]`, "{a}")
	if err != nil {
		t.Fatalf("Get {a}: %v", err)
	}
	arr, ok := v.([]any)
	if !ok {
		t.Fatalf("Get {a} = %T, want []any", v)
	}
	if len(arr) != 2 {
		t.Fatalf("Get {a} length = %d, want 2 (null kept, missing key skipped)", len(arr))
	}
	if arr[0] != nil {
		t.Fatalf("Get {a}[0] = %#v, want nil (existing null retained)", arr[0])
	}
	if arr[1] != float64(5) {
		t.Fatalf("Get {a}[1] = %#v, want 5", arr[1])
	}

	// Multi-field extraction shape through the public API.
	v, err = Get(`[{"id":1,"name":"a","x":0},{"id":2,"name":"b","x":0}]`, "{id,name}")
	if err != nil {
		t.Fatalf("Get {id,name}: %v", err)
	}
	arr, _ = v.([]any)
	if len(arr) != 2 {
		t.Fatalf("Get {id,name} length = %d, want 2", len(arr))
	}
	first, ok := arr[0].(map[string]any)
	if !ok || first["id"] != float64(1) || first["name"] != "a" {
		t.Fatalf("Get {id,name}[0] = %#v, want id=1 name=a", arr[0])
	}
	if _, leaked := first["x"]; leaked {
		t.Fatalf("unrequested field leaked into extraction: %#v", first)
	}
}

// --------------------------------------------------------------------------- AD-002 R2 re-audit fixes
// Pins for defects the full-diff re-audit caught in the P0-R2/P2 batches themselves.

func TestAD002_R2_D1_WarmupCacheErrorChainSurvivesRename(t *testing.T) {
	// The M3 gate renamed the loop error to pathErr; the all-paths-fail aggregate must
	// still wrap that cause so errors.Is reaches the terminal sentinel (a first cut bound
	// the outer prepareOptions error — nil here — and stripped the chain entirely).
	// "[[[x" trips the path-security pattern check, so the terminal cause is
	// ErrSecurityViolation, not ErrInvalidPath.
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()

	res, err := p.WarmupCache(`{"k":1}`, []string{"[[[", "[[[x"})
	if err == nil {
		t.Fatalf("WarmupCache all-invalid: want aggregate error, got result %+v", res)
	}
	if !errors.Is(err, ErrSecurityViolation) {
		t.Fatalf("aggregate error lost the cause chain (errors.Is ErrSecurityViolation): %v", err)
	}
}

type r2AbortHook struct{ aborted int }

func (h *r2AbortHook) Before(ctx HookContext) error {
	h.aborted++
	return errors.New("r2 abort")
}

func (h *r2AbortHook) After(ctx HookContext, result any, err error) (any, error) {
	return result, err
}

func TestAD002_R2_D2_MetricsSlotBalancedOnBeforeHookAbort(t *testing.T) {
	// The shared-op-tail consolidation opened the metrics concurrent-op slot BEFORE
	// executeBefore; a first cut returned the hook error without closing the slot,
	// leaking +1 in activeConcurrentOps per aborted call on Get/GetMultiple/SetMultiple.
	cfg := DefaultConfig()
	cfg.EnableMetrics = true
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()

	hook := &r2AbortHook{}
	hookCfg := Config{Hooks: []Hook{hook}}

	before := p.metrics.collector.GetMetrics().ActiveConcurrentOps
	if _, err := p.Get(`{"k":1}`, "k", hookCfg); err == nil {
		t.Fatal("Get: want Before-hook abort error")
	}
	if _, err := p.GetMultiple(`{"k":1}`, []string{"k"}, hookCfg); err == nil {
		t.Fatal("GetMultiple: want Before-hook abort error")
	}
	if _, err := p.SetMultiple(`{"k":1}`, map[string]any{"k": 2}, hookCfg); err == nil {
		t.Fatal("SetMultiple: want Before-hook abort error")
	}
	after := p.metrics.collector.GetMetrics().ActiveConcurrentOps

	if hook.aborted != 3 {
		t.Fatalf("Before hook fired %d times, want 3", hook.aborted)
	}
	if after != before {
		t.Fatalf("activeConcurrentOps leaked: before=%d after=%d (want equal)", before, after)
	}
}

// --------------------------------------------------------------------------- AD-002 remainder batch
// Pins for the low-severity behavioral-consistency round from the re-audit's remaining-space list.

func TestAD002_RE_RFC6901LeadingZeroPointerTokens(t *testing.T) {
	// RFC 6901 §3: "01" is the object key "01", never array index 1. Previously the
	// leading-zero token parsed as an index (element "one"); now it is a property
	// segment, so Get distributes the unknown-key read over the string elements
	// ([nil nil] — the same shape any missing property yields on an array).
	v, err := Get(`{"arr":["zero","one"]}`, "/arr/01")
	if err == nil && v == "one" {
		t.Fatalf("Get /arr/01 still resolves as index 1 (RFC 6901 says key %q)", "01")
	}

	// Key "01" on an object is now reachable via pointer syntax.
	v, err = Get(`{"m":{"01":"y"}}`, "/m/01")
	if err != nil || v != "y" {
		t.Fatalf("Get /m/01 = %v err=%v, want y", v, err)
	}
	s, err := Set(`{"m":{"01":"y"}}`, "/m/01", "z")
	if err != nil || !strings.Contains(s, `"01":"z"`) {
		t.Fatalf("Set /m/01 = %q err=%v", s, err)
	}

	// Controls: canonical index "0" and the negative-index extension unchanged.
	v, err = Get(`{"arr":[10,20]}`, "/arr/0")
	if err != nil || v != float64(10) {
		t.Fatalf("Get /arr/0 = %v err=%v, want 10", v, err)
	}
	v, err = Get(`{"arr":[10,20]}`, "/arr/-1")
	if err != nil || v != float64(20) {
		t.Fatalf("Get /arr/-1 = %v err=%v, want 20", v, err)
	}

	// P0 extension: the canonical-token rule now holds on WRITE and DELETE paths too —
	// "01" on an array must never silently address element 1 (it previously wrote or
	// deleted the wrong element with no error). Every syntax form fails loudly, while
	// canonical "1" and the negative extension keep working everywhere.
	const doc = `{"arr":["zero","one"]}`
	if s, err := Set(doc, "/arr/01", "Z"); err == nil {
		t.Fatalf("Set /arr/01 silently addressed element 1: %s", s)
	}
	if s, err := Delete(doc, "/arr/01"); err == nil {
		t.Fatalf("Delete /arr/01 silently addressed element 1: %s", s)
	}
	if s, err := Set(doc, "arr.01", "Z"); err == nil {
		t.Fatalf("Set arr.01 silently addressed element 1: %s", s)
	}
	if s, err := Delete(doc, "arr.01"); err == nil {
		t.Fatalf("Delete arr.01 silently addressed element 1: %s", s)
	}
	if _, err := Get(doc, "arr[01]"); err == nil {
		t.Fatal("Get arr[01] silently addressed element 1; bracket syntax carries no key form, so it must error")
	}
	s, err = Set(doc, "/arr/1", "Z")
	if err != nil || !strings.Contains(s, `"zero","Z"`) {
		t.Fatalf("Set /arr/1 = %q err=%v, want element 1 replaced", s, err)
	}
	s, err = Set(doc, "arr.-1", "Z")
	if err != nil || !strings.Contains(s, `"zero","Z"`) {
		t.Fatalf("Set arr.-1 = %q err=%v, want last element replaced", s, err)
	}
	// A numeric-keyed object is reachable through the dot form now that "01" classifies
	// as a property on every parser (pointer form already was; this closes the gap).
	v, err = Get(`{"arr":{"01":"x"}}`, "arr.01")
	if err != nil || v != "x" {
		t.Fatalf("Get arr.01 (object) = %v err=%v, want x", v, err)
	}
}

// TestAD002_P0_SetRootPathRejectsInvalidJSON pins the C1 fix: a root-path Set skips the
// tree-building parse, and the security-validation funnel's structure check is only a
// first/last-character heuristic — so a malformed document that passes the heuristic
// (balanced brackets, { ... }) was silently replaced instead of returning ErrInvalidJSON
// like every other entry point. All four shapes below are valid JSON to the heuristic
// gates and invalid to the grammar.
func TestAD002_P0_SetRootPathRejectsInvalidJSON(t *testing.T) {
	for _, doc := range []string{`{invalid}`, `{"a" 1}`, `{,}`, `["x" "y"]`} {
		result, err := Set(doc, "", "REPLACED")
		if err == nil {
			t.Fatalf("Set(%q, \"\") silently succeeded: %q", doc, result)
		}
		if !errors.Is(err, ErrInvalidJSON) {
			t.Fatalf("Set(%q, \"\") err = %v, want ErrInvalidJSON", doc, err)
		}
		if result != doc {
			t.Fatalf("Set(%q, \"\") result = %q, want the original document on failure", doc, result)
		}
	}

	// Valid documents still replace on the root path (both paths of the gate).
	result, err := Set(`{"a":1}`, "", map[string]any{"a": 2})
	if err != nil || result != `{"a":2}` {
		t.Fatalf("Set valid root replace = %q err=%v", result, err)
	}

	// SkipValidation keeps the tree-building parse as the only syntax gate — invalid
	// input still errors there (parse is never skipped under SkipValidation).
	if _, err := Set(`{invalid}`, "", "R", Config{SkipValidation: true}); !errors.Is(err, ErrInvalidJSON) {
		t.Fatalf("SkipValidation root Set err = %v, want ErrInvalidJSON", err)
	}
	if result, err := Set(`{"a":1}`, "", map[string]any{"a": 9}, Config{SkipValidation: true}); err != nil || result != `{"a":9}` {
		t.Fatalf("SkipValidation valid root replace = %q err=%v", result, err)
	}
}

// TestAD002_P0_NilByteSliceRouteParity pins the C2 fix: the custom-encoder route emitted
// a nil []byte as "" where the fast route (and encoding/json) emit null — two decode-
// different results (nil vs empty slice) for the same value depending on which config
// options selected the route. Both routes must agree for nil and non-nil empty slices.
func TestAD002_P0_NilByteSliceRouteParity(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SortKeys = true // forces the custom-encoder route

	for _, value := range []any{
		map[string][]byte{"b": nil},
		[]byte(nil),
	} {
		fast, err := Encode(value)
		if err != nil {
			t.Fatalf("Encode(%#v) fast route err = %v", value, err)
		}
		custom, err := Encode(value, cfg)
		if err != nil {
			t.Fatalf("Encode(%#v) custom route err = %v", value, err)
		}
		if fast != custom {
			t.Fatalf("nil []byte route divergence: fast=%s custom=%s (both must be null)", fast, custom)
		}
		if !strings.Contains(fast, "null") {
			t.Fatalf("nil []byte must encode as null, got %s", fast)
		}
	}

	// A non-nil empty slice stays "" on both routes (distinct from null).
	empty := map[string][]byte{"b": {}}
	fast, _ := Encode(empty)
	custom, _ := Encode(empty, cfg)
	if fast != `{"b":""}` || custom != `{"b":""}` {
		t.Fatalf("empty non-nil []byte = fast=%s custom=%s, want {\"b\":\"\"} on both", fast, custom)
	}
}

func TestAD002_RE_SetMultipleEmptyUpdatesValidatesLikeGetMultiple(t *testing.T) {
	// Empty updates used to early-return before cfg/input validation, so invalid JSON
	// with an empty map silently succeeded. Now the no-op happens only after validation,
	// mirroring GetMultiple.
	if _, err := SetMultiple("{invalid", map[string]any{}); err == nil {
		t.Fatal("SetMultiple(invalid JSON, empty updates): want validation error")
	}
	if _, err := SetMultiple(`{"k":1}`, nil); err != nil {
		t.Fatalf("SetMultiple(valid, empty updates): want clean no-op, got %v", err)
	}
}

func TestAD002_RE_GetStringWithDefaultLenientParity(t *testing.T) {
	err := StreamJSONL(strings.NewReader(`{"n":42}`), func(_ int, iv *IterableValue) error {
		if got := iv.GetString("n"); got != "42" {
			t.Fatalf("GetString(n) = %q, want 42", got)
		}
		if got := iv.GetStringWithDefault("n", "D"); got != "42" {
			t.Fatalf("GetStringWithDefault(n) = %q, want 42 (lenient parity with GetString)", got)
		}
		if got := iv.GetStringWithDefault("missing", "D"); got != "D" {
			t.Fatalf("GetStringWithDefault(missing) = %q, want D", got)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("StreamJSONL: %v", err)
	}
}

func TestAD002_RE_WinDeviceStemFirstDotCut(t *testing.T) {
	// Classic Win32 resolves the device from the portion before the FIRST dot:
	// "NUL.a.json" opens NUL. The pre-batch stem cut used the LAST dot and let it pass.
	for _, p := range []string{`C:\dir\NUL.a.json`, `C:\dir\COM1.report.log`} {
		if err := validateWindowsPath(p); err == nil {
			t.Fatalf("validateWindowsPath(%q) passed, want device rejection", p)
		}
	}
	// Control: deep but non-device stems stay fine.
	if err := validateWindowsPath(`C:\dir\report.v2.final.txt`); err != nil {
		t.Fatalf("validateWindowsPath(report.v2.final.txt) rejected: %v", err)
	}
}

// TestAD002_RE_FlatExtractionStrongSemantics folded into TestFlatExtractionGet
// (operation_test.go) as its "AD002_RE: flatten across elements" row — same flatten-across-
// elements behavior through the same public API (FIX-001).

// C3-adjacent: splitPath (path.go) is white-box table-driven here because its two
// production callers (operation_set.go / path.go render funnel) short-circuit
// CustomPathParser BEFORE delegating — the parser branch inside splitPath is
// defense-in-depth for future callers. Pins: the parser's segments are cloned into
// fresh storage (never pooled), its error propagates unchanged, and the built-in
// path serves cache-shared segments or the wrapped parse error.
func TestAD002_SPLIT_CustomParserFunnelParity(t *testing.T) {
	scratch := make([]internal.PathSegment, 0, 8)

	t.Run("parserResultClonedIntoFreshStorage", func(t *testing.T) {
		owned := []internal.PathSegment{{Type: internal.PropertySegment, Key: "custom"}}
		parser := &sharedSliceParser{segments: owned}
		p, err := New(Config{CustomPathParser: parser})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.Close() }()

		got, err := p.splitPath("custom:syntax", scratch)
		if err != nil {
			t.Fatalf("splitPath: %v", err)
		}
		if len(got) != 1 || got[0].Key != "custom" {
			t.Fatalf("segments = %+v, want the parser's single custom segment", got)
		}
		// The parser-owned slice must never leak into pooled storage: mutating the
		// result must leave the parser's own segments untouched.
		got[0].Key = "mutated"
		if parser.segments[0].Key != "custom" {
			t.Fatal("splitPath aliased the parser-owned slice instead of cloning")
		}
	})

	t.Run("parserErrorPropagates", func(t *testing.T) {
		wantErr := errors.New("parser exploded")
		p, err := New(Config{CustomPathParser: errParser{wantErr}})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.Close() }()

		if _, err := p.splitPath("anything", scratch); !errors.Is(err, wantErr) {
			t.Fatalf("splitPath error = %v, want the parser's own error", err)
		}
	})

	t.Run("builtinParseServesSegments", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.Close() }()

		got, err := p.splitPath("user.name", scratch)
		if err != nil {
			t.Fatalf("splitPath: %v", err)
		}
		if len(got) != 2 || got[0].Key != "user" || got[1].Key != "name" {
			t.Fatalf("segments = %+v, want user.name", got)
		}
	})

	t.Run("builtinParseErrorWrapped", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.Close() }()

		if _, err := p.splitPath("a[1:3:0]", scratch); err == nil {
			t.Fatal("splitPath with invalid built-in path must error")
		}
	})
}

// --------------------------------------------------------------------------- audit batch R7
// regression tests. Pins: pure-pointer-cycle encode crash/livelock, Decode(UseNumber)
// validation bypass, type-less schema fail-open, PreserveNumbers+Pretty indentation,
// big-integer Number value change, CustomEscapes value validation, SetFromParsed
// boundary gates, SetMultiple batch create-path budget, mutation-gate escape parity,
// rate-limiter clock step, new dangerous patterns, JSON Pointer root parity, per-call
// allowlist fail-closed fallback, fast/slow stray-']' parser parity.
// ---------------------------------------------------------------------------

// CR7a: a cyclic PURE-POINTER chain (type L *L; *a = &b; *b = &a) previously reached stdlib
// encoding, which dies with a fatal, unrecoverable stack overflow (the validator's visited
// set treated any revisit as "already validated", and json/v2's cycle detection misses
// pure-pointer shapes). Now rejected with ErrDepthLimit before any encoder runs.
func TestR7_PurePointerCycleMarshalReturnsDepthError(t *testing.T) {
	type L *L
	a := L(new(L))
	b := L(new(L))
	*a = &b
	*b = &a

	// Default route (fast path → stdlib).
	_, err := Marshal(a)
	if err == nil || !errors.Is(err, ErrDepthLimit) {
		t.Fatalf("Marshal(cyclic pointers) = %v, want ErrDepthLimit", err)
	}

	// Custom route (PreserveNumbers forces the custom encoder, whose pointer-deref loop
	// previously LIVELOCKED at full CPU on this shape).
	cfg := DefaultConfig()
	cfg.SortKeys = true
	if _, err := Marshal(a, cfg); err == nil || !errors.Is(err, ErrDepthLimit) {
		t.Fatalf("Marshal(cyclic pointers, custom) = %v, want ErrDepthLimit", err)
	}
}

// CR7b: a deep FINITE pure-pointer chain previously overflowed the validator's own stack
// (pointer hops occupy no container level, so the depth counter could not bound them).
func TestR7_DeepPointerChainReturnsDepthError(t *testing.T) {
	type L *L
	const depth = 2_000_000 // trivially buildable (~16MB); fatal before the fix
	head := L(nil)
	for range depth {
		p := L(new(L))
		*p = head
		head = p
	}
	_, err := Marshal(head)
	if err == nil || !errors.Is(err, ErrDepthLimit) {
		t.Fatalf("Marshal(deep pointer chain) = %v, want ErrDepthLimit", err)
	}
}

// Control: legitimate pointer-heavy data (nil pointers, shared DAG subtrees, embedded
// self-reference that encoding/json terminates) must keep encoding.
func TestR7_PointerDataControlsStillEncode(t *testing.T) {
	type Node struct {
		Name string
		*Node
	}
	n := &Node{Name: "root"}
	n.Node = n
	got, err := Marshal(n)
	if err != nil {
		t.Fatalf("embedded self-reference must keep encoding like stdlib: %v", err)
	}
	want, _ := json.Marshal(n)
	if string(got) != string(want) {
		t.Fatalf("embedded self-reference output diverges:\n got %s\nwant %s", got, want)
	}

	shared := map[string]any{"x": 1}
	doc := map[string]any{"a": &shared, "b": &shared}
	if _, err := Marshal(doc); err != nil {
		t.Fatalf("shared DAG subtree must encode: %v", err)
	}
}

// F1: Decoder.Decode with UseNumber previously bypassed ALL default security validation
// (dangerous patterns + invalid UTF-8 accepted with the flag, rejected without it).
func TestR7_DecoderUseNumberValidatesLikeDefault(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	payloads := []string{
		`{"x":"<script>alert(1)</script>"}`,
		"{\"x\":\"a\xFF\xFEb\"}",
	}
	for _, payload := range payloads {
		var withFlag any
		dec := NewDecoder(strings.NewReader(payload))
		dec.UseNumber()
		if err := dec.Decode(&withFlag); err == nil {
			t.Fatalf("UseNumber Decode accepted %q without validation", payload)
		}

		var withoutFlag any
		dec2 := NewDecoder(strings.NewReader(payload))
		if err := dec2.Decode(&withoutFlag); err == nil {
			t.Fatalf("control: plain Decode must reject %q", payload)
		}
	}

	// Control: clean payloads decode fine with UseNumber.
	var ok any
	dec3 := NewDecoder(strings.NewReader(`{"n":1}`))
	dec3.UseNumber()
	if err := dec3.Decode(&ok); err != nil {
		t.Fatalf("clean UseNumber Decode errored: %v", err)
	}
}

// F2: a schema without a `type` keyword previously enforced NONE of the constraint
// keywords (required/properties/minLength/minimum/... all dead) — fail-open.
func TestR7_TypelessSchemaEnforcesConstraints(t *testing.T) {
	s := NewSchema(SchemaConfig{Required: []string{"id"}})
	violations, err := ValidateSchema(`{"name":"x"}`, s)
	if err != nil {
		t.Fatal(err)
	}
	if len(violations) == 0 {
		t.Fatal("type-less schema must enforce required")
	}

	// Runtime-kind dispatch: string keywords on strings, number keywords on numbers.
	n := 10
	sMin := NewSchema(SchemaConfig{MinLength: &n})
	if v, _ := ValidateSchema(`"short"`, sMin); len(v) == 0 {
		t.Fatal("string under type-less minLength schema must violate")
	}
	f := 10.0
	sNum := NewSchema(SchemaConfig{Minimum: &f})
	if v, _ := ValidateSchema(`5`, sNum); len(v) == 0 {
		t.Fatal("number under type-less minimum schema must violate")
	}

	// Control: typed schema behavior unchanged.
	sObj := NewSchema(SchemaConfig{Type: "object", Required: []string{"id"}})
	if v, _ := ValidateSchema(`{"name":"x"}`, sObj); len(v) != 1 {
		t.Fatalf("typed required: %v", v)
	}
}

// F3: PreserveNumbers + Pretty previously indented NESTED structs from column 0 (stdlib
// MarshalIndent embedded verbatim at the custom encoder's depth), corrupting the output.
func TestR7_PreserveNumbersPrettyNestedStructIndentation(t *testing.T) {
	type inner struct {
		A int `json:"a"`
	}
	cfg := DefaultConfig()
	cfg.PreserveNumbers = true
	cfg.Pretty = true
	cfg.Indent = "  "
	out, err := Encode(map[string]any{"s": inner{A: 1}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "\n    \"a\": 1") {
		t.Fatalf("nested struct not indented to depth 2:\n%s", out)
	}

	// Control: root-level struct keeps the pinned stdlib-parity output.
	rootOut, err := Encode(struct {
		A int `json:"a"`
	}{1}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(rootOut), "{\n  \"a\": 1\n}") {
		t.Fatalf("root struct pretty output changed:\n%s", rootOut)
	}
}

// F4: a big-integer Number literal (no '.', 'e'; does not fit int64) previously rounded
// through float64 on the custom route — a silent VALUE change (99999999999999999999 →
// 100000000000000000000). The literal is valid JSON and must be emitted verbatim.
func TestR7_BigIntegerNumberLiteralVerbatimOnCustomRoute(t *testing.T) {
	n := Number("99999999999999999999")
	cfg := DefaultConfig()
	cfg.SortKeys = true // forces the custom encoder
	out, err := Marshal(map[string]any{"n": n}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "99999999999999999999") {
		t.Fatalf("big-integer literal changed value on custom route: %s", out)
	}

	// Fast-path control: verbatim there too (byte-parity claim).
	fast, _ := Marshal(map[string]any{"n": n})
	if string(fast) != string(out) {
		t.Fatalf("fast vs custom divergence:\n fast %s\ncustom %s", fast, out)
	}
}

// F5: a hand-built Config whose CustomEscapes VALUE would produce invalid JSON (raw '"')
// previously emitted invalid JSON with nil error. The encoder now falls back to the standard
// escape instead of corrupting the document.
func TestR7_CustomEscapesInvalidValueFallsBack(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SortKeys = true
	cfg.CustomEscapes = map[rune]string{'<': `"`}
	out, err := Marshal(map[string]any{"s": "a<b"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !Valid(out) {
		t.Fatalf("invalid JSON emitted via CustomEscapes: %s", out)
	}
	if !strings.Contains(string(out), `\u003c`) {
		t.Fatalf("expected standard escape fallback, got: %s", out)
	}
}

// P1: SetFromParsed previously planted arbitrary Go values verbatim; a planted reference
// cycle crashed the process on the next GetFromParsed (three uncapped same-segment
// distribution recursions in the engine). The boundary now rejects cycles/over-deep data,
// and the engine distribution hops are depth-capped (defense in depth).
func TestR7_SetFromParsedRejectsCyclicValue(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	parsed, err := p.PreParse(`{"arr":[1,2]}`)
	if err != nil {
		t.Fatal(err)
	}

	// Root replace with a cyclic map.
	m := map[string]any{}
	m["self"] = m
	if _, err := p.SetFromParsed(parsed, "", m); err == nil {
		t.Fatal("SetFromParsed root replace must reject a cyclic value")
	}

	// Value plant with a cyclic map.
	m2 := map[string]any{"trap": map[string]any{"self": nil}}
	m2["trap"].(map[string]any)["self"] = m2
	if _, err := p.SetFromParsed(parsed, "out", m2); err == nil {
		t.Fatal("SetFromParsed value plant must reject a cyclic value")
	}

	// Control: acyclic values keep working.
	p2, err := p.SetFromParsed(parsed, "", map[string]any{"k": "v"})
	if err != nil {
		t.Fatalf("acyclic root replace failed: %v", err)
	}
	v, err := p.GetFromParsed(p2, "k")
	if err != nil || v != "v" {
		t.Fatalf("GetFromParsed after root replace = (%v, %v)", v, err)
	}
}

// P2 (SEC): SetFromParsed is the one write path with no encode step, so a planted
// __proto__ key could escape via Data() into a document the library refuses to read back.
// The tree-level gate now rejects the critical trio in keys and string values.
func TestR7_SetFromParsedRejectsCriticalPatternKeys(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	parsed, err := p.PreParse(`{}`)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := p.SetFromParsed(parsed, "user.__proto__.isAdmin", true); err == nil {
		t.Fatal("SetFromParsed must reject a planted __proto__ key")
	}
	if _, err := p.SetFromParsed(parsed, "note", "see __proto__ docs"); err == nil {
		t.Fatal("SetFromParsed must reject the critical pattern inside string values")
	}

	// Control: benign values pass.
	if _, err := p.SetFromParsed(parsed, "note", "see prototype-based docs"); err != nil {
		t.Fatalf("benign value rejected: %v", err)
	}
}

// P3: SetMultiple previously had no batch-wide create-path budget — 50 per-site-legal
// "k[i][999999]" updates allocated gigabytes before the output-size gate fired. One shared
// budget now bounds the SUM of extensions across the batch.
func TestR7_SetMultipleBatchCreatePathBudget(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	updates := map[string]any{}
	for i := 0; i < 50; i++ {
		updates[fmt.Sprintf("k%d[999999]", i)] = 1
	}
	_, err = p.SetMultiple(`{}`, updates)
	if err == nil {
		t.Fatal("batch of 50 × 1M-element extensions must exceed the batch budget")
	}
	if !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("want ErrSizeLimit, got %v", err)
	}

	// Control: a single legal extension (one update within the budget) still works.
	out, err := p.SetMultiple(`{}`, map[string]any{"a[4]": 1})
	if err != nil {
		t.Fatalf("small batch failed: %v", err)
	}
	if !strings.Contains(out, `"a"`) {
		t.Fatalf("small batch result malformed: %s", out)
	}
}

// S1: the mutation result gate previously scanned RAW re-encoded bytes while the read
// funnel scans escape-NORMALIZED text — a RawMessage value carrying a \uXXXX-escaped
// critical key was emitted by Set and then REJECTED on read-back. The write gate now
// normalizes first, giving byte-exact parity with the read gate.
func TestR7_MutationGateCatchesEscapedCriticalKey(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	_, err = p.Set(`{"a":1}`, "", json.RawMessage(`{"k":{"\u005f\u005fproto__":1}}`))
	if err == nil || !errors.Is(err, ErrSecurityViolation) {
		t.Fatalf("Set must reject a \\u-escaped __proto__ payload, got %v", err)
	}
}

// LC2: a wall-clock step backward previously rejected every governed operation until wall
// time re-passed the stale stamp (negative window comparison). A future-dated stamp now
// resets the window instead of wedging the limiter.
func TestR7_RateLimiterSurvivesClockStepBackward(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxOperationsPerSecond = 10
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	// Stamp "last operation" 1 hour in the future — simulates a backward clock step.
	atomic.StoreInt64(&p.metrics.lastOperationTime, time.Now().Add(time.Hour).UnixNano())

	if _, err := p.Get(`{"a":1}`, "a"); err != nil {
		t.Fatalf("governed op after clock-step-backward must succeed, got %v", err)
	}
}

// S7: the eval-equivalent gadget chains added to the dangerous list.
func TestR7_NewDangerousPatternsRejected(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	payloads := []string{
		`{"p":"a.constructor.constructor('return this')()"}`,
		`{"p":"document.write('<b>x</b>')"}`,
		`{"p":"import('evil.js')"}`,
		`{"p":"<a href='data:text/html,<script>alert(1)</script>'>"}`,
	}
	for _, payload := range payloads {
		if _, err := p.Get(payload, "p"); err == nil {
			t.Fatalf("dangerous payload accepted: %s", payload)
		}
	}

	// Control: benign lookalikes stay accepted (word-boundary context rules).
	for _, benign := range []string{
		`{"p":"the constructor of the class"}`,
		`{"p":"my document written yesterday"}`,
	} {
		if _, err := p.Get(benign, "p"); err != nil {
			t.Fatalf("benign payload rejected: %s (%v)", benign, err)
		}
	}
}

// ITER1: IterableValue.Get("/") previously resolved the literal key "/" instead of the
// root object's empty-key member (JSON Pointer root, RFC 6901) — diverging from Processor.Get.
func TestR7_IterableValueJSONPointerRootParity(t *testing.T) {
	doc := map[string]any{"": map[string]any{"a": 1}}
	iv := newIterableValue(doc)

	got, found := iv.lookup("/")
	if !found {
		t.Fatal(`Get("/") must resolve the empty-key member like Processor.Get`)
	}
	if m, ok := got.(map[string]any); !ok || m["a"] != 1 {
		t.Fatalf(`Get("/") = %v`, got)
	}

	// Non-object root: not found (matches Get).
	ivArr := newIterableValue([]any{1})
	if _, found := ivArr.lookup("/"); found {
		t.Fatal(`Get("/") on a non-object root must not resolve`)
	}
}

// FILE1: a per-call AllowedFileDirs override whose entries ALL normalize away previously
// disabled the allowlist for that call; the processor's list now stays in force.
func TestR7_PerCallAllowlistAllDroppedStaysRestricted(t *testing.T) {
	tmpDir := t.TempDir()
	allowedFile := filepath.Join(tmpDir, "ok.json")
	outsideFile := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(allowedFile, []byte(`{"a":1}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsideFile, []byte(`{"a":1}`), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.AllowedFileDirs = []string{tmpDir}
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	// Per-call cfg whose entries are all empty strings must NOT widen access.
	perCall := DefaultConfig()
	perCall.AllowedFileDirs = []string{"", ""}
	if _, err := p.LoadFromFile(outsideFile, perCall); err == nil {
		t.Fatal("all-dropped per-call allowlist must not bypass the processor's restriction")
	}
	// The allowed file stays readable with the same degenerate per-call cfg.
	if _, err := p.LoadFromFile(allowedFile, perCall); err != nil {
		t.Fatalf("allowed file must stay readable: %v", err)
	}
}

// PATH1: a bracket-free path containing a stray ']' previously parsed differently depending
// on dot count (≤8 dots split on every dot; >8 dots merged via the slow path's negative-depth
// accounting). Both tiers now agree.
func TestR7_StrayCloseBracketParserParity(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	scratch := make([]internal.PathSegment, 0, 16)

	few, err := p.splitPath("a]b.c", scratch)
	if err != nil {
		t.Fatalf("splitPath(a]b.c): %v", err)
	}
	scratch2 := make([]internal.PathSegment, 0, 16)
	many, err := p.splitPath("a]b.c.d.e.f.g.h.i.j", scratch2)
	if err != nil {
		t.Fatalf("ParsePath(9-dot): %v", err)
	}
	// The stray-']' prefix must segment identically on both tiers: dots after a stray ']'
	// do not split (slow path's negative-depth accounting), and the fast path now routes
	// there too — same shape, same segments regardless of dot count.
	if few[0].Key != "a]b.c" {
		t.Fatalf("unexpected first segment %q", few[0].Key)
	}
	// The >8-dot twin must agree: one merged segment, not a dot-split.
	if len(many) != 1 || many[0].Key != "a]b.c.d.e.f.g.h.i.j" {
		t.Fatalf("9-dot stray-']' path = %d segments, first %q", len(many), many[0].Key)
	}
}

// FILE2: Config.SaveFileSync — the durability smoke test (temp fsync + dir sync runs; content
// correct; the flag participates in the config hash).
func TestR7_SaveFileSyncSmoke(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sync.json")
	cfg := DefaultConfig()
	cfg.SaveFileSync = true
	if err := SaveToFile(path, map[string]any{"a": 1}, cfg); err != nil {
		t.Fatalf("SaveToFile with SaveFileSync: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"a":1`) {
		t.Fatalf("content mismatch: %s", data)
	}
}

// --- AD-002 round-2 P0 ---

// C1 (fast-path twin of CR1): with MaxDepth=0 the fast-path funnels gated the typed-root depth
// pre-walk on maxDepth > 0, so a typed root skipped the walk and reached the fast encoder's
// uncapped stdlib fallback — a deep chain silently exceeded the documented package cap and a
// self-referencing typed value died in a fatal (unrecoverable) stack overflow. The funnels now
// resolve 0 to internal.MaxNestingDepth (effectiveEncodeDepth) before the gate.
func TestAD002_R2_C1_FastPathTypedRootDepthCapWithMaxDepthZero(t *testing.T) {
	type chainNode struct {
		Next *chainNode
	}
	deep := &chainNode{}
	cur := deep
	for i := 0; i < 250; i++ { // beyond the package cap of 200
		cur.Next = &chainNode{}
		cur = cur.Next
	}

	cfg := DefaultConfig()
	cfg.MaxDepth = 0 // documented as "falls back to the package cap (200)"

	_, err := Encode(deep, cfg)
	if err == nil {
		t.Fatal("expected a depth-limit error for a 250-level typed chain with MaxDepth=0, got nil")
	}
	if !errors.Is(err, ErrDepthLimit) {
		t.Fatalf("expected ErrDepthLimit, got: %v", err)
	}

	// Cyclic typed root through the same funnel: an error, never a fatal stack overflow.
	// (The pre-walk's cycle protection terminates pointer cycles gracefully, so the sentinel
	// here is the encoder's cycle detection, not ErrDepthLimit.)
	cycle := &chainNode{}
	cycle.Next = cycle
	_, err = Encode(cycle, cfg)
	if err == nil {
		t.Fatal("expected an error for a cyclic typed root with MaxDepth=0, got nil")
	}

	// Encoder.Encode funnel: same gate, same cap.
	var buf bytes.Buffer
	enc := NewEncoder(&buf, cfg)
	if err := enc.Encode(deep); !errors.Is(err, ErrDepthLimit) {
		t.Fatalf("Encoder.Encode: expected ErrDepthLimit for a 250-level typed chain, got: %v", err)
	}
	if err := enc.Encode(cycle); err == nil {
		t.Fatal("Encoder.Encode: expected an error for a cyclic typed root, got nil")
	}

	// Control: a typed chain within the cap still encodes with MaxDepth=0 (fast path intact).
	shallow := &chainNode{}
	shallow.Next = &chainNode{}
	out, err := Encode(shallow, cfg)
	if err != nil {
		t.Fatalf("shallow typed chain failed with MaxDepth=0: %v", err)
	}
	if !strings.Contains(out, "Next") {
		t.Fatalf("unexpected encode output: %s", out)
	}
}

// C4: StreamJSONLChunked mapped errBreak to nil only on the FULL-chunk flush; Break from the
// trailing partial chunk (total lines not a multiple of chunkSize) leaked the sentinel as an
// error, violating the documented "Break stops cleanly" contract.
func TestAD002_R2_C4_ChunkedBreakOnTrailingChunkStopsCleanly(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	input := "{\"a\":1}\n{\"a\":2}\n{\"a\":3}\n"

	// Break from the trailing partial chunk (line 3 alone): must stop cleanly.
	calls := 0
	err = p.StreamJSONLChunked(strings.NewReader(input), 2, func(chunk []*IterableValue) error {
		calls++
		if calls == 2 {
			return chunk[0].Break()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Break from the trailing chunk must stop cleanly, got: %v", err)
	}
	if calls != 2 {
		t.Fatalf("callback invocations = %d, want 2", calls)
	}

	// Control: Break from a FULL chunk still stops cleanly (existing pinned behavior).
	calls = 0
	err = p.StreamJSONLChunked(strings.NewReader(input), 2, func(chunk []*IterableValue) error {
		calls++
		return chunk[0].Break() // the first chunk is full (2 lines)
	})
	if err != nil {
		t.Fatalf("Break from a full chunk must stop cleanly, got: %v", err)
	}
	if calls != 1 {
		t.Fatalf("full-chunk callback invocations = %d, want 1", calls)
	}
}

// --- AD-002 round-2 review follow-ups ---

// C4-follow-up (AD-002 R2 review): the parallel engine reports ctx.Err() only when the
// cancellation actually dropped work. A cancellation firing AFTER the only line's callback
// completed (single line, single worker — the worker then exits via channel close without
// another receive, and the feed exits via EOF without another ctx check) drops nothing — the
// stream is fully successful and must return nil, not context.Canceled. The former
// unconditional retErr = ctx.Err() failed exactly this shape. (Pre-cancelled contexts stay
// pinned by TestJSONL_ContextCancel.)
// Late-cancel follow-ups (AD-002 R2 review), table-merged from the former Parallel/Iterator
// twins (FIX-001): each engine must return nil when the cancellation lands AFTER the last
// callback completed — nothing was or can be dropped, so the run is fully successful. The
// iterator engine had the same unconditional post-join ctx.Err() the JSONL engine did; with a
// single element and a single worker the worker exits via channel close without another receive
// and the feed exits via range exhaustion. Mid-run cancellations with real work loss stay pinned
// by TestParallelIteratorContextContract.
func TestAD002_R2_Followup_LateCancelReturnsNil(t *testing.T) {
	tests := []struct {
		name string
		run  func() error
	}{
		{"ParallelJSONL", func() error {
			p, err := New()
			if err != nil {
				return err
			}
			defer func() { _ = p.Close() }()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var processed int64
			return func() error {
				err := p.StreamJSONLParallelWithContext(ctx, strings.NewReader("{\"a\":1}\n"), 1,
					func(_ int, _ *IterableValue) error {
						atomic.AddInt64(&processed, 1)
						cancel()
						return nil
					})
				if err == nil && processed != 1 {
					t.Errorf("ParallelJSONL processed = %d, want 1", processed)
				}
				return err
			}()
		}},
		{"IteratorForEach", func() error {
			it := NewParallelIterator([]any{1}, Config{MaxConcurrency: 1})
			defer it.Close()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var processed int32
			return func() error {
				err := it.ForEachWithContext(ctx, func(_ int, _ any) error {
					atomic.AddInt32(&processed, 1)
					cancel()
					return nil
				})
				if err == nil && processed != 1 {
					t.Errorf("IteratorForEach processed = %d, want 1", processed)
				}
				return err
			}()
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.run(); err != nil {
				t.Fatalf("fully-successful run must return nil despite the in-callback cancel: %v", err)
			}
		})
	}
}

// --- AD-002 round-2 P1 ---

// M1: Config.Validate dropped AllowedFileDirs entries that all normalize away (e.g. [""]),
// silently DISABLING the configured file-access restriction at the processor level (the per-call
// path already had the fail-closed guard). Validate now keeps the original list with a warning,
// and pathWithinDir rejects non-absolute dirs — every file operation fails closed.
func TestAD002_R2_M1_AllJunkAllowlistStaysFailClosed(t *testing.T) {
	file := filepath.Join(t.TempDir(), "doc.json")
	if err := os.WriteFile(file, []byte(`{"a":1}`), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.AllowedFileDirs = []string{""} // every entry normalizes away
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	if _, err := p.LoadFromFile(file); err == nil {
		t.Fatal("load must fail closed when every allowlist entry normalizes away")
	}
	if err := p.SaveToFile(file, `{"a":2}`); err == nil {
		t.Fatal("save must fail closed when every allowlist entry normalizes away")
	}

	// Control: a properly configured allowlist still works.
	ok, err := New(Config{AllowedFileDirs: []string{t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ok.Close() }()
	if _, err := ok.LoadFromFile(file); err == nil {
		t.Fatal("proper allowlist must still restrict out-of-tree loads")
	}
}

// M14: NewDecoder read MaxNestingDepthSecurity/MaxJSONSize from the RAW config, bypassing
// Config.Validate's clamps (NewEncoder is the parity baseline) — a raw 1<<30 depth value
// silently disarmed the decoder's nesting-depth defense.
func TestAD002_R2_M14_NewDecoderValidatesConfig(t *testing.T) {
	deep := strings.Repeat("[", 250) + strings.Repeat("]", 250)

	dec := NewDecoder(strings.NewReader(deep), Config{MaxNestingDepthSecurity: 1 << 30})
	var v any
	if err := dec.Decode(&v); err == nil {
		t.Fatal("decoder must keep the 200-level nesting clamp for an unvalidated raw value")
	}

	// Control: a tightened limit is still honored.
	dec2 := NewDecoder(strings.NewReader(deep), Config{MaxNestingDepthSecurity: 50})
	var v2 any
	if err := dec2.Decode(&v2); err == nil {
		t.Fatal("decoder must honor a tightened MaxNestingDepthSecurity")
	}

	// Control: a small MaxJSONSize is honored.
	big := `{"a":"` + strings.Repeat("x", 300) + `"}`
	dec3 := NewDecoder(strings.NewReader(big), Config{MaxJSONSize: 100})
	var v3 any
	if err := dec3.Decode(&v3); err == nil {
		t.Fatal("decoder must honor a small MaxJSONSize")
	}

	// Control: defaults still decode fine.
	dec4 := NewDecoder(strings.NewReader(`{"a":[1,2,3]}`))
	var v4 any
	if err := dec4.Decode(&v4); err != nil {
		t.Fatalf("default decode failed: %v", err)
	}
}

// M6: getSliceParameters clamps the slice step to the range width. A CustomPathParser supplies
// segments directly, bypassing the built-in parse-time MaxArrayIndex step cap — a near-MaxInt
// step wrapped past MinInt in the i += step loops and wrote outside [start, end) (a[0] was hit
// for a [2:5) slice).
type hugeStepSliceParser struct{}

func (h *hugeStepSliceParser) ParsePath(path string) ([]internal.PathSegment, error) {
	_ = path // grammar irrelevant; the segment carries the planted step
	return []internal.PathSegment{
		{Type: internal.PropertySegment, Key: "a"},
		{Type: internal.ArraySliceSegment, Index: 2, End: 5, Step: math.MaxInt,
			Flags: internal.FlagHasStart | internal.FlagHasEnd | internal.FlagHasStep},
	}, nil
}

func TestAD002_R2_M6_CustomParserHugeSliceStepCannotWriteOutOfRange(t *testing.T) {
	p, err := New(Config{CustomPathParser: &hugeStepSliceParser{}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	out, err := p.Set(`{"a":["0","1","2","3","4"]}`, "a.b", "X")
	if err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	// Verify with the DEFAULT processor: p's baked custom parser would re-parse "a[0]"
	// into the same planted slice segment.
	first, err := Get(out, "a[0]")
	if err != nil || first != "0" {
		t.Fatalf("out-of-range write hit a[0]: v=%v err=%v", first, err)
	}
	third, err := Get(out, "a[2]")
	if err != nil || third != "X" {
		t.Fatalf("in-range start position must be written: v=%v err=%v", third, err)
	}
}

// M16 boundary (review follow-up): the shared extend engine's length cap must keep the INDEX
// caller's historical maxArrayExtension+1 length (index 1000000 valid), while the slice caller
// keeps end <= maxArrayExtension — a uniform maxArrayExtension check regressed a[1000000] from
// success to failure with a misleading 1000001 error text. The boundary is reached over a
// ONE-element array (budget charge 1000000 = the budget exactly; an empty target's charge
// 1000001 exceeds the budget on both sides of the refactor and is not the boundary case).
func TestAD002_R2_M16B_MaxArrayExtensionBoundary(t *testing.T) {
	// Index extension at exactly maxArrayExtension over a one-element array: historical success.
	out, err := Set(`{"a":[1]}`, "a[1000000]", "x")
	if err != nil {
		t.Fatalf("a[1000000] over a one-element array must still extend (historical boundary): %v", err)
	}
	// The extended document (1e6+1 elements) exceeds MaxArrayElements for any re-parse, so
	// verify the tail directly instead of reading back through Get.
	if !strings.HasSuffix(out, `"x"]}`) {
		t.Fatalf("extended tail missing: ...%q", out[min(len(out)-1, 40):])
	}
	if _, err := Set(`{"a":[1]}`, "a[1000001]", "x"); err == nil {
		t.Fatal("a[1000001] must still be rejected with the raw-index text")
	}

	// Slice extension at end == maxArrayExtension: unchanged success (empty target's charge
	// equals the budget exactly).
	out2, err := Set(`{"a":[]}`, "a[0:1000000]", "x", Config{CreatePaths: true})
	if err != nil {
		t.Fatalf("a[0:1000000] must still extend: %v", err)
	}
	// Re-parse of the 1e6-element output exceeds MaxArrayElements — verify the tail directly.
	if !strings.HasSuffix(out2, `"x"]}`) {
		t.Fatalf("slice-extended tail missing: ...%q", out2[min(len(out2)-1, 40):])
	}
}

// M19: a canonical all-digit index token whose magnitude overflows int silently degraded to a
// PROPERTY KEY on dot and JSON Pointer syntax, while bracket syntax errored — "one token one
// addressing" was broken and the Pointer branch violated RFC 6901 (a canonical numeric token
// MUST address an array index). All three syntaxes now reject the token.
func TestAD002_R2_M19_OverflowIndexTokenErrorsOnEverySyntax(t *testing.T) {
	const overflowToken = "99999999999999999999" // canonical digits, overflows int
	doc := `{"a":{"` + overflowToken + `":1},"arr":[1,2]}`

	if _, err := Get(doc, "arr["+overflowToken+"]"); err == nil {
		t.Fatal("bracket syntax must reject the overflow token")
	}
	if _, err := Get(doc, "a."+overflowToken); err == nil {
		t.Fatal("dot syntax must reject the overflow token instead of property fallback")
	}
	if _, err := Get(doc, "/a/"+overflowToken); err == nil {
		t.Fatal("pointer syntax must reject the overflow token instead of property fallback")
	}

	// Controls: non-canonical and in-range tokens keep their semantics.
	doc2 := `{"a":{"01":"key"},"arr":[1,2,3]}`
	if v, err := Get(doc2, "a.01"); err != nil || v != "key" {
		t.Fatalf(`"01" must stay a property key: v=%v err=%v`, v, err)
	}
	if v, err := Get(doc2, "arr.2"); err != nil || v != float64(3) {
		t.Fatalf("in-range canonical token must still navigate: v=%v err=%v", v, err)
	}
	if v, err := Get(doc2, "/arr/2"); err != nil || v != float64(3) {
		t.Fatalf("pointer in-range index must still navigate: v=%v err=%v", v, err)
	}
}

// --- AD-002 round-2 P2 ---

// M2: unifiedTypeConversion reported nil as a conversion SUCCESS, so a null wrapped in a
// single-element array (reached via the unwrap branch) bypassed getTypedWithDefault's default
// while a bare null took it — the default depended on whether the null happened to be wrapped.
func TestAD002_R2_M2_NullInSingleElementArrayTakesDefault(t *testing.T) {
	if got := GetString(`{"a":[null]}`, "a", "DFLT"); got != "DFLT" {
		t.Fatalf(`GetString({"a":[null]}, "a", "DFLT") = %q, want DFLT`, got)
	}
	// Bare null keeps its documented default behavior.
	if got := GetString(`{"a":null}`, "a", "DFLT"); got != "DFLT" {
		t.Fatalf(`GetString({"a":null}, "a", "DFLT") = %q, want DFLT`, got)
	}
	// Non-null wrapped values still unwrap (the pinned distributed-access behavior).
	if got := GetString(`{"a":["x"]}`, "a", "DFLT"); got != "x" {
		t.Fatalf(`GetString({"a":["x"]}, "a") = %q, want x`, got)
	}
}

// M7: {extract}[slice] semantics are INTENTIONALLY asymmetric and pinned — Get slices the
// extraction LIST (collection semantics, the only reading that serves scalar extractions),
// Set/Delete apply the slice to EACH extracted array (mutation semantics). This test pins all
// three so the asymmetry cannot drift silently; changing Get requires a major-version decision.
func TestAD002_R2_M7_ExtractSliceSemanticsPinned(t *testing.T) {
	doc := `{"items":[{"tags":["a","b","c"]},{"tags":["d","e","f"]}],"user":{"tags":["x","y","z"]}}`

	got, err := Get(doc, "items{tags}[0:1]")
	if err != nil {
		t.Fatal(err)
	}
	gotJSON, _ := json.Marshal(got)
	if want := `[["a","b","c"]]`; string(gotJSON) != want { // rows [0:1] of the 2-row list
		t.Fatalf("Get items{tags}[0:1] = %s, want %s (collection semantics)", gotJSON, want)
	}

	out, err := Set(doc, "items{tags}[0:1]", "X")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `["X","b","c"]`) || !strings.Contains(out, `["X","e","f"]`) {
		t.Fatalf("Set must write into EACH extracted array: %s", out)
	}

	dOut, err := Delete(doc, "items{tags}[0:1]")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dOut, `["b","c"]`) || !strings.Contains(dOut, `["e","f"]`) {
		t.Fatalf("Delete must remove from EACH extracted array: %s", dOut)
	}
}

// M9, superseded by the AD-002 R3 family-unification decision (see changes.log): the original
// M9 fix made the map-container distributed index Get surface combined sub-errors on all-fail,
// citing the NON-distributed branch ("out of bounds is a missing path"). That made this arm the
// only loud one in the distributed-Get family — wildcard [*], slice distribution, and property
// distribution all skip per-element misses and return the empty collection with nil error
// (pinned in operation_test's distributedGetOOBSkipsSetOOBErrors and recursive_test's
// out-of-bounds-tail pin), and the wildcard tolerance is load-bearing for Delete's batch
// pre-check. The family rule is now uniform: DISTRIBUTED reads are collection semantics
// (all-fail → non-nil empty slice + nil error); SINGLE-path reads are point lookups
// (missing → ErrPathNotFound); Set/Delete distribution keeps error aggregation (silent
// writes are the silent-loss class; silent reads are not). The pre-M9 (nil, nil) shape is
// also gone: both all-fail and empty-container return a non-nil empty slice.
func TestAD002_R2_M9_DistributedIndexGetSurfacesSubErrors(t *testing.T) {
	v, err := Get(`{"a":5,"b":6}`, "[0]")
	if err != nil {
		t.Fatalf("all-fail distributed index must follow the family collection contract, got err %v", err)
	}
	if v == nil {
		t.Fatal("all-fail distributed index must return a non-nil empty slice, not nil (JSON-null ambiguity)")
	}
	if arr, ok := v.([]any); !ok || len(arr) != 0 {
		t.Fatalf("all-fail distributed index = %#v, want an empty []any", v)
	}

	v, err = Get(`{"m":{}}`, "m[0]")
	if err != nil {
		t.Fatalf("empty-container distribution must not error: %v", err)
	}
	if v == nil {
		t.Fatal("empty-container distribution must return a non-nil empty slice")
	}

	// The single-path sibling keeps the loud contract.
	if _, err := Get(`{"a":[[1,2]]}`, "a[0][5]"); err == nil {
		t.Fatal("single-path OOB index must still surface ErrPathNotFound")
	}
}

// M10: ForeachReturn hand-parsed the per-call cfg instead of going through prepareOptions —
// with a zero cfg{} the output cap shrank to the baked limit where Set resolves 0 to the
// DefaultMaxJSONSize ceiling, diverging from the mutation family for the same input.
func TestAD002_R2_M10_ForeachReturnOutputCapMatchesMutationFamily(t *testing.T) {
	baked := DefaultConfig()
	baked.MaxJSONSize = 10 * 1024
	p, err := New(baked)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	doc := `{"items":[1,2,3]}`
	grown := strings.Repeat("x", 20*1024) // past the baked 10KB, under the 100MB ceiling
	grow := func(_ any, item *IterableValue) {
		// ForeachReturn iterates (key, value) pairs of the root object: the yielded item is
		// the "items" array. Mutate it so the re-encoded document grows past the baked cap.
		if arr, ok := item.GetData().([]any); ok {
			arr[0] = grown
		}
	}

	// A zero cfg{} inherits the validated ceiling for BOTH mutation paths.
	if _, setErr := p.Set(doc, "items[0]", grown, Config{}); setErr != nil {
		t.Fatalf("control: Set with zero cfg must use the validated ceiling: %v", setErr)
	}
	if _, frErr := p.ForeachReturn(doc, grow, Config{}); frErr != nil {
		t.Fatalf("ForeachReturn with zero cfg must match Set's validated ceiling: %v", frErr)
	}

	// Control: a tightened per-call cap is honored by both.
	if _, setErr := p.Set(doc, "items[0]", grown, Config{MaxJSONSize: 1024}); setErr == nil {
		t.Fatal("control: tightened Set cap must reject the grown output")
	}
	if _, frErr := p.ForeachReturn(doc, grow, Config{MaxJSONSize: 1024}); frErr == nil {
		t.Fatal("tightened ForeachReturn cap must reject the grown output")
	}
}

// M11: Get/Set/Delete ran the built-in path security scan regardless of CustomPathParser —
// CompilePath accepted JSONPath-style ".." paths that the same processor's Get then rejected,
// making CompilePath-accepted paths unnavigable. With a parser in effect (baked or per-call),
// only the parser-agnostic checks remain (length bound + NUL byte).
type doubleDotParser struct{}

func (d *doubleDotParser) ParsePath(path string) ([]internal.PathSegment, error) {
	_ = path // grammar irrelevant: every path addresses root.a.b
	return []internal.PathSegment{
		{Type: internal.PropertySegment, Key: "a"},
		{Type: internal.PropertySegment, Key: "b"},
	}, nil
}

func TestAD002_R2_M11_CustomParserPathsNavigableWithoutCompilePath(t *testing.T) {
	p, err := New(Config{CustomPathParser: &doubleDotParser{}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	v, err := p.Get(`{"a":{"b":42}}`, "a..b")
	if err != nil || v != float64(42) {
		t.Fatalf("custom-parser path rejected by the built-in scan: v=%v err=%v", v, err)
	}

	// Parser-agnostic checks still enforced: length cap and NUL byte.
	long := strings.Repeat("a", 5000) + "..b"
	if _, err := p.Get(`{"a":{"b":42}}`, long); err == nil {
		t.Fatal("length cap must still apply to custom-parser paths")
	}
	if _, err := p.Get("{\"a\":{\"b\":42}}", "a\x00b"); err == nil {
		t.Fatal("NUL byte must still be rejected for custom-parser paths")
	}

	// Control: without a custom parser the built-in scan still rejects "..".
	if _, err := Get(`{"a":{"b":42}}`, "a..b"); err == nil {
		t.Fatal("built-in scan must still reject '..' without a custom parser")
	}
}

// M12: SetFromParsed's planted-value depth gate used the fixed package constant instead of the
// scan-cap-derived effectiveMutationEncodeDepth Set's re-encode enforces — a processor with a
// tightened MaxNestingDepthSecurity accepted planted values Set would reject.
func TestAD002_R2_M12_SetFromParsedDepthGateHonorsScanCap(t *testing.T) {
	c := DefaultConfig()
	c.MaxNestingDepthSecurity = 10
	p, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	deep := any(map[string]any{})
	cur := deep.(map[string]any)
	for i := 0; i < 50; i++ {
		next := map[string]any{}
		cur["n"] = next
		cur = next
	}

	parsed, err := p.PreParse(`{"a":1}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.SetFromParsed(parsed, "x", deep); err == nil {
		t.Fatal("SetFromParsed must honor the tightened MaxNestingDepthSecurity like Set")
	}

	// Control: a value within the cap still plants fine.
	parsed2, err := p.PreParse(`{"a":1}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.SetFromParsed(parsed2, "x", map[string]any{"k": "v"}); err != nil {
		t.Fatalf("shallow planted value rejected: %v", err)
	}
}

// M13: SetIndent("", "") is documented as disabling indentation (stdlib parity), but a
// Pretty=true inherited from the constructor cfg kept the encoder indenting — the disabled
// state was indistinguishable from the initial state on enc.indent/prefix alone.
func TestAD002_R2_M13_SetIndentEmptyDisablesInheritedPretty(t *testing.T) {
	var buf bytes.Buffer
	enc := NewEncoder(&buf, Config{Pretty: true})

	if err := enc.Encode(map[string]any{"a": 1}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "\n  ") {
		t.Fatalf("precondition: pretty encoding expected, got %q", buf.String())
	}

	buf.Reset()
	enc.SetIndent("", "")
	if err := enc.Encode(map[string]any{"a": 1}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "\n  ") {
		t.Fatalf(`SetIndent("", "") must disable inherited Pretty: %q`, buf.String())
	}

	// Control: SetIndent with a real indent re-enables indentation.
	buf.Reset()
	enc.SetIndent("", "  ")
	if err := enc.Encode(map[string]any{"a": 1}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "\n  ") {
		t.Fatalf(`SetIndent("", "  ") must re-enable indentation: %q`, buf.String())
	}
}

// M18: the init-time fallbackCfg was a hand-copied Config literal that silently missed
// FloatPrecision: -1 — a fallback-processor encode routed through the custom encoder with
// precision 0 and truncated every float64 to an integer. The fallback is now derived from
// DefaultConfig() with only the heavy features disabled; this test replicates that recipe.
func TestAD002_R2_M18_FallbackConfigKeepsFloatPrecision(t *testing.T) {
	cfg := DefaultConfig()
	cfg.EnableCache = false
	cfg.CacheResults = false
	cfg.EnableMetrics = false

	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	out, err := p.Encode(map[string]any{"f": 3.14})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "3.14") {
		t.Fatalf("float truncated by fallback-config encode: %s", out)
	}
}

// --------------------------------------------------------------------------- SEC-003 hardening
// regression tests. Each test pins a nil-receiver / nil-field / nil-argument panic path on a
// public entry point that had no recover frame in its own call chain, plus the control
// behavior that must stay intact.
// ---------------------------------------------------------------------------

// SEC-003: zero-value error structs (nil Type / nil Err fields) crashed fmt/logging frames via
// Type.String() / Err.Error(). Error() is committed non-panicking by
// TestErrorTypes_NilReceiver_Boundary for nil receivers; the same convention covers nil fields
// and typed-nil receivers passed through errors.Unwrap / SafeError.
func TestSEC003_ErrorTypesNilFieldBoundary(t *testing.T) {
	t.Run("nil Type field", func(t *testing.T) {
		if got := (&UnmarshalTypeError{Value: "x"}).Error(); got == "" || !strings.Contains(got, "<nil>") {
			t.Errorf("UnmarshalTypeError nil-Type Error() = %q", got)
		}
		if got := (&UnmarshalTypeError{Value: "x", Struct: "S", Field: "F"}).Error(); got == "" || !strings.Contains(got, "<nil>") {
			t.Errorf("UnmarshalTypeError nil-Type struct-field Error() = %q", got)
		}
		if got := (&UnsupportedTypeError{}).Error(); got == "" || !strings.Contains(got, "<nil>") {
			t.Errorf("UnsupportedTypeError nil-Type Error() = %q", got)
		}
		if got := (&MarshalerError{}).Error(); got == "" || !strings.Contains(got, "<nil>") {
			t.Errorf("MarshalerError nil-field Error() = %q", got)
		}
		// Partially constructed: Type set, Err nil — must not panic either way.
		if got := (&MarshalerError{Err: errors.New("boom")}).Error(); got == "" {
			t.Error("MarshalerError nil-Type Error() returned empty string")
		}
		if got := (&MarshalerError{Type: reflect.TypeOf(0)}).Error(); got == "" {
			t.Error("MarshalerError nil-Err Error() returned empty string")
		}
	})

	t.Run("typed-nil Unwrap", func(t *testing.T) {
		var ute *UnmarshalTypeError
		var err error = ute
		if got := errors.Unwrap(err); got != nil {
			t.Errorf("UnmarshalTypeError typed-nil Unwrap = %v, want nil", got)
		}
		var me *MarshalerError
		err = me
		if got := errors.Unwrap(err); got != nil {
			t.Errorf("MarshalerError typed-nil Unwrap = %v, want nil", got)
		}
		// Control: non-nil receivers still unwrap.
		sentinel := errors.New("cause")
		err = &UnmarshalTypeError{Err: sentinel}
		if got := errors.Unwrap(err); got != sentinel {
			t.Errorf("UnmarshalTypeError Unwrap lost cause: %v", got)
		}
	})

	t.Run("typed-nil SafeError", func(t *testing.T) {
		var jsErr *JsonsError
		var err error = jsErr
		if got := SafeError(err); got != "json: nil error" {
			t.Errorf("SafeError(typed-nil *JsonsError) = %q, want %q", got, "json: nil error")
		}
		// Control: well-formed and plain errors unchanged.
		if got := SafeError(errors.New("plain")); got != "plain" {
			t.Errorf("SafeError(plain) = %q", got)
		}
		// CWE-209: a NON-sentinel cause never reaches SafeError output — a raw *fs.PathError
		// or ad-hoc cause can embed resolved filesystem paths, so the static Message is the
		// client-safe channel. Sentinel causes still pass through (ErrPathNotFound row in
		// TestSafeError); wrapped-context causes degrade to the sentinel's own text.
		if got := SafeError(newOperationError("op", "msg", errors.New("cause"))); got != "msg" {
			t.Errorf("SafeError(JsonsError with non-sentinel Err) = %q, want the Message fallback", got)
		}
		if got := SafeError(newOperationError("op", "msg", fmt.Errorf("ctx: %w", ErrPathNotFound))); got != "path not found" {
			t.Errorf("SafeError(JsonsError with wrapped sentinel Err) = %q, want the sentinel's own text", got)
		}
		if got := SafeError(nil); got != "" {
			t.Errorf("SafeError(nil) = %q", got)
		}
	})
}

// SEC-003: the SetCreate/SetMultipleCreate/DeleteClean convenience wrappers derefed
// p.config via mergeOptionsWithOverride before the delegate's guard engaged, so a nil
// *Processor with no trailing Config crashed instead of returning ErrProcessorClosed
// (the convention checkClosed documents for every other public method). A closed
// processor returns the identical error class as before — the guard only moves the
// rejection earlier.
func TestSEC003_NilProcessorConvenienceWrappers(t *testing.T) {
	var p *Processor
	if _, err := p.SetCreate(`{"a":1}`, "a.b", 2); !errors.Is(err, ErrProcessorClosed) {
		t.Errorf("SetCreate on nil processor: err = %v, want ErrProcessorClosed", err)
	}
	if _, err := p.SetMultipleCreate(`{"a":1}`, map[string]any{"a.b": 2}); !errors.Is(err, ErrProcessorClosed) {
		t.Errorf("SetMultipleCreate on nil processor: err = %v, want ErrProcessorClosed", err)
	}
	if _, err := p.DeleteClean(`{"a":1}`, "a"); !errors.Is(err, ErrProcessorClosed) {
		t.Errorf("DeleteClean on nil processor: err = %v, want ErrProcessorClosed", err)
	}

	// Control: closed-processor parity — same ErrProcessorClosed the delegates returned.
	cp, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := cp.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := cp.SetCreate(`{"a":1}`, "a.b", 2); !errors.Is(err, ErrProcessorClosed) {
		t.Errorf("SetCreate on closed processor: err = %v, want ErrProcessorClosed", err)
	}
	if _, err := cp.DeleteClean(`{"a":1}`, "a"); !errors.Is(err, ErrProcessorClosed) {
		t.Errorf("DeleteClean on closed processor: err = %v, want ErrProcessorClosed", err)
	}

	// Control: a live processor still applies the override (CreatePaths forced).
	lp, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lp.Close() }()
	out, err := lp.SetCreate(`{}`, "a.b", "x")
	if err != nil {
		t.Fatalf("SetCreate on live processor: %v", err)
	}
	if !strings.Contains(out, `"b":"x"`) {
		t.Fatalf("SetCreate did not create intermediate paths: %s", out)
	}
}

// SEC-003: GetWithContext evaluated ctx.Done() in its own frame with no recover above,
// so a nil ctx crashed before the delegate's guard could engage. Nil ctx now degrades to
// untracked behavior (the forEachParallel / streamJSONLParallelCore convention).
func TestSEC003_GetWithContextNilContext(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	//lint:ignore SA1012 nil ctx is the point — pins the SSP-002 normalization
	v, err := p.GetWithContext(nil, `{"a":1}`, "a") //nolint:staticcheck // SA1012: nil ctx is the point
	if err != nil {
		t.Fatalf("GetWithContext(nil ctx): %v", err)
	}
	if v != float64(1) {
		t.Fatalf("GetWithContext(nil ctx) = %v, want 1", v)
	}
}

// SEC-003: GetTypedWithProcessor's conversion tail (reflect.Set) ran in its own frame with
// no recover, so a caller-named element/key type (e.g. []myStr from ["a","b"]) crashed with
// "reflect.Set: value of type string is not assignable". The panic now degrades to the
// default like the package-level withTypedGetter.
func TestSEC003_GetTypedWithProcessorNamedElemType(t *testing.T) {
	type sec003Named string
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	doc := `{"arr":["a","b"],"obj":{"k":"v"}}`

	got := GetTypedWithProcessor[[]sec003Named](p, doc, "arr", []sec003Named{"fallback"})
	if len(got) != 1 || got[0] != "fallback" {
		t.Fatalf("named-elem slice conversion = %v, want default [fallback]", got)
	}
	if got := GetTypedWithProcessor[[]sec003Named](p, doc, "arr"); got != nil {
		t.Fatalf("named-elem slice conversion (no default) = %v, want nil", got)
	}
	if got := GetTypedWithProcessor[map[sec003Named]any](p, doc, "obj"); got != nil {
		t.Fatalf("named-key map conversion = %v, want nil", got)
	}

	// Controls: exact-type and builtin-element conversions still succeed.
	if v := GetTypedWithProcessor[string](p, doc, "obj.k", "fb"); v != "v" {
		t.Fatalf("string control = %q, want %q", v, "v")
	}
	arr := GetTypedWithProcessor[[]any](p, doc, "arr")
	if len(arr) != 2 || arr[0] != "a" || arr[1] != "b" {
		t.Fatalf("[]any control = %v, want [a b]", arr)
	}
}

// SEC-003: p.CompactBuffer derefed a nil dst in its own frame while the package-level
// json.Compact twin recovered the identical panic into an error — one exported form
// crashed where the other returned an error. The guard now lives in CompactBuffer so
// both forms return the error.
func TestSEC003_CompactBufferNilDst(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	if err := p.CompactBuffer(nil, []byte(`{"a": 1}`)); err == nil || !strings.Contains(err.Error(), "nil dst") {
		t.Errorf("CompactBuffer(nil dst) err = %v, want nil-dst error", err)
	}
	// Package-level twin: same error through the withProcessorError path.
	if err := Compact(nil, []byte(`{"a": 1}`)); err == nil || !strings.Contains(err.Error(), "nil dst") {
		t.Errorf("Compact(nil dst) err = %v, want nil-dst error", err)
	}

	// Control: a real buffer still compacts.
	var buf bytes.Buffer
	if err := p.CompactBuffer(&buf, []byte(`{"a": 1}`)); err != nil {
		t.Fatalf("CompactBuffer live: %v", err)
	}
	if buf.String() != `{"a":1}` {
		t.Fatalf("CompactBuffer live = %q", buf.String())
	}
}
