package json

import (
	"context"
	stdjson "encoding/json"
	"errors"
	"io"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cybergodev/json/internal"
)

// This file locks in the behavior fixes from task hardening so they cannot regress. Each test
// corresponds to a specific finding (C/M/F IDs) and would fail on the pre-fix code. Sections
// are ordered by review round:
//
//	Round 1 — C1, M1–M9: slice steps, uint64 conversion, NaN/Inf, streaming
//	   size limits, cache long-key round-trip.
//	Round 2 — C1–C3, M1–M7, F1–F8: reverse slices, encoding/json compat,
//	   wildcards, per-call CreatePaths, distributed null, struct encoding.
//	Round 4 — C1–C4: Number preservation, non-BMP escapes, CompiledPath
//	   reverse slice, parallel iterator.
//	Round 6 — map-value collection determinism and scan-window security.
//	Round 8 — C1/C2/M1/M3/M4/m2: no-cfg PreserveNumbers honored on the parse
//	   funnel (Get/Set/Delete/ParseAny), Delete fast-path guard, per-call
//	   MaxJSONSize on encode output, rate-limit wiring, MaxConcurrency
//	   0→default, JSONL mem-limit ErrSizeLimit sentinel.
//	Round 9 — m3/m4/m9-m12: governance coverage for Parse/Valid/PreParse/
//	   *FromParsed/Prettify/Compact/ValidateSchema (+CompareJSON via
//	   p.Marshal), JSONL engines honor PreserveNumbers, root-array
//	   extension explicit error, JSONLWriter single-write.
//	Round 10 — 回查轮: no-cfg baked encode limits (MarshalIndent/SaveToWriter/
//	   CompareJSON — M1 regression fix), convertTo* handle library
//	   Number, SetMultiple rate-limit gate, parallel-engine mem cap,
//	   SetFromParsed baked CreatePaths, baked CacheResults.
//	Round 11 — C1/M1–M3/m4: decoder paths reject trailing garbage,
//	   GetMultiple governance, mutation output size limit,
//	   EncodeTime year-range guard, EncodeFloat NaN/Inf rejection.
//
// Formerly split across regression_test.go, d002_round2_regression_test.go,
// d002_round4_verify_test.go, and d002_round6_regression_test.go; consolidated into this single
// file on 2026-08-30 (test content preserved verbatim). regression_round10_test.go
// and regression_round11_test.go were merged in on 2026-10-04, likewise verbatim. asStr/d002fmt
// live in the shared-helpers section because rounds 1 and 2 both use them; round-6 helpers stay
// inside their section.

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

// asStr renders a Get result with %v so assertions are shape-agnostic.
func asStr(v any) string { return d002fmt(v) }

func d002fmt(v any) string {
	if v == nil {
		return "<nil>"
	}
	b, err := stdjson.Marshal(v)
	if err != nil {
		return "<unmarshalable>"
	}
	return string(b)
}

// ===========================================================================
// Round 1 — original review findings (C1, M1–M9)
// ===========================================================================

// M2: non-last-segment array slice must honor step (a[0:5:2].b → indices 0,2,4).
func TestD002_NonLastSegmentSlice_HonorsStep(t *testing.T) {
	const doc = `{"arr":[{"b":0},{"b":1},{"b":2},{"b":3},{"b":4}]}`
	// engine parity: the slice still honors its step, but the trailing property segment no
	// longer broadcasts across the sliced array — it reports the type error (use the
	// extracting form items{b}[0:5:2], pinned by TestD002_ExtractThenSlice_HonorsStepAndReverse).
	if _, err := Get(doc, "arr[0:5:2].b"); err == nil {
		t.Fatal("Get arr[0:5:2].b: want a type error for the property tail, got nil")
	}
}

// Slice-chain write fan-out: Set/Delete bracket tails after a slice descend into the
// sliced elements, whose backing arrays are shared with the original document — an
// in-bounds write lands in place; an out-of-bounds tail index is rejected by the index
// arm (extension has no parent write-back on this route), never silently dropped.
func TestSliceChain_SetDeleteBracketTailFanOut(t *testing.T) {
	const doc = `{"m":[[1,2],[3,4]]}`

	// Read composition stays on the navigation contract: the tail index addresses the
	// sliced array itself, so m[0:2][0] is its first element (the per-row read is
	// m[*][0] / m[0:2][*][0]).
	gotRead, err := Get(doc, "m[0:2][0]")
	if err != nil {
		t.Fatalf("Get m[0:2][0] err: %v", err)
	}
	if want := "[1,2]"; asStr(gotRead) != want {
		t.Fatalf("Get m[0:2][0]: got %s want %s", asStr(gotRead), want)
	}

	out, err := Set(doc, "m[0:2][0]", 99)
	if err != nil {
		t.Fatalf("Set m[0:2][0] err: %v", err)
	}
	got, err := Get(out, "m")
	if err != nil {
		t.Fatalf("Get after Set err: %v", err)
	}
	if want := "[[99,2],[99,4]]"; asStr(got) != want {
		t.Fatalf("Set m[0:2][0]: got %s want %s", asStr(got), want)
	}

	// Every slot of every sliced element.
	wc, err := Set(doc, "m[0:2][*]", 99)
	if err != nil {
		t.Fatalf("Set m[0:2][*] err: %v", err)
	}
	gotWC, err := Get(wc, "m")
	if err != nil {
		t.Fatalf("Get after wildcard Set err: %v", err)
	}
	if want := "[[99,99],[99,99]]"; asStr(gotWC) != want {
		t.Fatalf("Set m[0:2][*]: got %s want %s", asStr(gotWC), want)
	}

	// Each sliced element's slot 0 is deleted; the inner arrays shrink.
	del, err := Delete(doc, "m[0:2][0]")
	if err != nil {
		t.Fatalf("Delete m[0:2][0] err: %v", err)
	}
	gotDel, err := Get(del, "m")
	if err != nil {
		t.Fatalf("Get after Delete err: %v", err)
	}
	if want := "[[2],[4]]"; asStr(gotDel) != want {
		t.Fatalf("Delete m[0:2][0]: got %s want %s", asStr(gotDel), want)
	}

	// Out-of-bounds tail index: explicit rejection, document untouched.
	oob, err := Set(doc, "m[0:2][5]", 1)
	if err == nil {
		t.Fatal("Set m[0:2][5]: want an out-of-bounds error, got nil")
	}
	if gotOOB, gerr := Get(oob, "m"); gerr != nil || asStr(gotOOB) != "[[1,2],[3,4]]" {
		t.Fatalf("Set m[0:2][5]: document mutated on rejection: %v %v", asStr(gotOOB), gerr)
	}
}

// M3: {extract}[slice] must honor step and reverse.
func TestD002_ExtractThenSlice_HonorsStepAndReverse(t *testing.T) {
	const doc = `{"items":[{"id":1},{"id":2},{"id":3},{"id":4},{"id":5}]}`

	got, err := Get(doc, "items{id}[0:5:2]")
	if err != nil {
		t.Fatalf("Get step err: %v", err)
	}
	if want := "[1,3,5]"; asStr(got) != want {
		t.Fatalf("M3 step ignored: got %q want %q", asStr(got), want)
	}

	rev, err := Get(doc, "items{id}[::-1]")
	if err != nil {
		t.Fatalf("Get reverse err: %v", err)
	}
	if want := "[5,4,3,2,1]"; asStr(rev) != want {
		t.Fatalf("M3 reverse ignored: got %q want %q", asStr(rev), want)
	}
}

// M4: {extract}[slice] delete must honor step.
func TestD002_ExtractThenSliceDelete_HonorsStep(t *testing.T) {
	const doc = `{"items":[{"tags":["a","b","c","d","e"]}]}`
	out, err := Delete(doc, "items{tags}[0:5:2]")
	if err != nil {
		t.Fatalf("Delete err: %v", err)
	}
	got, err := Get(out, "items[0].tags")
	if err != nil {
		t.Fatalf("Get after delete err: %v", err)
	}
	// Deleting indices 0,2,4 leaves ["b","d"]. Pre-fix this emptied the array.
	if want := `["b","d"]`; asStr(got) != want {
		t.Fatalf("M4 delete step ignored: got %q want %q", asStr(got), want)
	}
}

// TestD002_ConvertToUint64_LargeJSONNumber pinned the M5 fix (convertToUint64 accepts
// stdjson.Number in (MaxInt64, MaxUint64]). Its MaxUint64 and negative rows were cross-pinned
// by types_test.go TestConvertToUint64; the unique MaxInt64+1 boundary row folded into
// TestD002Round10_NumberConversions .

// M8: Marshal must reject NaN/Inf (invalid JSON) instead of emitting "NaN"/"+Inf".
func TestD002_Marshal_RejectsNaNAndInf(t *testing.T) {
	for name, val := range map[string]float64{
		"NaN":  math.NaN(),
		"+Inf": math.Inf(1),
		"-Inf": math.Inf(-1),
	} {
		_, err := Marshal(struct{ X float64 }{X: val})
		if err == nil {
			t.Fatalf("M8: Marshal accepted %s (would emit invalid JSON)", name)
		}
	}
}

// C1: streaming Decoder must enforce MaxJSONSize on an unterminated string, not
// grow the buffer without bound.
func TestD002_StreamingDecoder_EnforcesMaxBytes(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxJSONSize = 1024
	huge := `"` + strings.Repeat("A", 1_000_000) // 1MB unterminated string

	dec := NewDecoder(strings.NewReader(huge), cfg)
	var v any
	err := dec.Decode(&v)
	if err == nil {
		t.Fatalf("C1: streaming Decode accepted an oversized unterminated string")
	}
	if !strings.Contains(err.Error(), "exceeds maximum") {
		t.Fatalf("C1: expected size-limit error, got: %v", err)
	}
}

// ===========================================================================
// Round 2 — reverse slices, encoding/json compat, wildcards, struct encoding
// ===========================================================================

// This section locks in the behavior fixes from the hardening round-2 review so they cannot regress.
// Each subtest corresponds to a specific finding and would fail on the pre-fix code.
//
// Formerly split across d002_m5_verify_test.go, d002_f6_verify_test.go, d002_f7_verify_test.go,
// and d002_f8_verify_test.go; consolidated by topic (reverse slices, encoding compat, wildcards,
// path-creation override, extract-then-slice, distributed null,
// and the F6/F7/F8 struct-encoding fixes).

// --------------------------------------------------------------------------- Reverse /
// negative-step slices (C1/C2/C3, M1, M3) — previously panics or silent no-ops because
// the opSet/opDelete loops assumed a positive step.
// ---------------------------------------------------------------------------

func TestD002R2_ReverseSlices(t *testing.T) {
	// C1: Set with reverse slice on an inner array must not panic.
	t.Run("C1_set_reverse_no_panic", func(t *testing.T) {
		doc := `{"items":[{"arr":[1,2,3]},{"arr":[4,5,6]}]}`
		r, err := Set(doc, "items[0].arr[::-1]", 99)
		if err != nil {
			t.Fatalf("Set err: %v", err)
		}
		got, _ := Get(r, "items[0].arr")
		if s := asStr(got); s != "[99,99,99]" {
			t.Fatalf("got %s want [99,99,99]", s)
		}
	})

	// C2: Delete with full reverse slice empties the array.
	t.Run("C2_delete_reverse_all", func(t *testing.T) {
		r, err := Delete(`{"a":[1,2,3,4,5]}`, "a[::-1]")
		if err != nil {
			t.Fatalf("Delete err: %v", err)
		}
		got, _ := Get(r, "a")
		if s := asStr(got); s != "[]" {
			t.Fatalf("got %s want []", s)
		}
	})

	// M1: Delete a[3:0:-1] removes indices 3,2,1 (Python [3:0:-1]==[4,3,2]).
	t.Run("M1_delete_3_0_step_neg1", func(t *testing.T) {
		r, err := Delete(`{"a":[1,2,3,4,5]}`, "a[3:0:-1]")
		if err != nil {
			t.Fatalf("Delete err: %v", err)
		}
		got, _ := Get(r, "a")
		if s := asStr(got); s != "[1,5]" {
			t.Fatalf("got %s want [1,5]", s)
		}
	})

	// C3: Delete on {extract}[slice] with reverse step must not panic.
	t.Run("C3_delete_extract_then_slice_reverse", func(t *testing.T) {
		r, err := Delete(`{"data":[{"arr":[1,2,3]}]}`, "data{arr}[::-1]")
		if err != nil {
			t.Fatalf("Delete err: %v", err)
		}
		got, _ := Get(r, "data[0].arr")
		if s := asStr(got); s != "[]" {
			t.Fatalf("got %s want []", s)
		}
	})

	// M3: very-negative start + reverse step yields [] (Python), not [1].
	t.Run("M3_get_very_neg_reverse_empty", func(t *testing.T) {
		got, err := Get(`{"a":[1,2,3,4,5]}`, "a[-10::-1]")
		if err != nil {
			t.Fatalf("Get err: %v", err)
		}
		if s := asStr(got); s != "[]" {
			t.Fatalf("got %s want []", s)
		}
	})

	// Regression guard: positive-step slice Set still honors step.
	t.Run("regress_positive_step_set", func(t *testing.T) {
		r, err := Set(`{"a":[{"b":1},{"b":2},{"b":3},{"b":4},{"b":5}]}`, "a[0:5:2].b", 99)
		if err != nil {
			t.Fatalf("Set err: %v", err)
		}
		got, _ := Get(r, "a")
		if s := asStr(got); s != `[{"b":99},{"b":2},{"b":99},{"b":4},{"b":99}]` {
			t.Fatalf("got %s", s)
		}
	})
}

// ---------------------------------------------------------------------------
// encoding/json compatibility (F1-F5) on the default Marshal / custom-encoder
// paths. Each diverged from encoding/json before the fix.
// ---------------------------------------------------------------------------

func TestD002R2_EncodingCompat(t *testing.T) {
	// F1: map keys are sorted lexicographically (encoding/json always sorts).
	t.Run("F1_map_keys_sorted", func(t *testing.T) {
		m := map[string]any{"z": 1, "a": 2, "m": 3, "b": 4}
		got, err := Marshal(m)
		if err != nil {
			t.Fatalf("Marshal err: %v", err)
		}
		want, _ := stdjson.Marshal(m)
		if string(got) != string(want) {
			t.Fatalf("got %s want %s", got, want)
		}
	})

	// F2: time.Time preserves sub-second precision (RFC3339Nano).
	t.Run("F2_time_nano_precision", func(t *testing.T) {
		ts := time.Date(2024, 1, 1, 12, 30, 45, 123456789, time.UTC)
		got, err := Marshal(ts)
		if err != nil {
			t.Fatalf("Marshal err: %v", err)
		}
		want, _ := stdjson.Marshal(ts)
		if string(got) != string(want) {
			t.Fatalf("got %s want %s", got, want)
		}
	})

	// F3 (small-magnitude floats use 'e' notation, matching encoding/json) is covered
	// by TestFloatEncoding_MatchesStdlib in encoding_test.go (incl. 9e-7).

	// F4: Decoder.Token returns float64 for numbers (not int64).
	t.Run("F4_token_float64", func(t *testing.T) {
		dec := NewDecoder(strings.NewReader("42"))
		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("Token err: %v", err)
		}
		if _, ok := tok.(float64); !ok {
			t.Fatalf("Token returned %T, want float64", tok)
		}
	})

	// F5: nil slice/map encode as null (not [] / {}).
	t.Run("F5_nil_slice_map_null", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.EscapeHTML = false
		var nilSlice []int
		var nilMap map[string]int
		gotS, _ := Encode(nilSlice, cfg)
		gotM, _ := Encode(nilMap, cfg)
		wantS, _ := stdjson.Marshal(nilSlice)
		wantM, _ := stdjson.Marshal(nilMap)
		if gotS != string(wantS) {
			t.Fatalf("nil slice: got %s want %s", gotS, wantS)
		}
		if gotM != string(wantM) {
			t.Fatalf("nil map: got %s want %s", gotM, wantM)
		}
	})
}

// ---------------------------------------------------------------------------
// Wildcards, per-call CreatePaths, extract-then-slice, reverse-step Set,
// distributed null (M5/M7/M4/M2/M6) — formerly d002_m5_verify_test.go.
// ---------------------------------------------------------------------------

// M5: bare '*' must be a wildcard for Set/Delete too (Get already treats it as one). Pre-fix, Set
// created a literal "*" key and Delete failed "path not found: *".
func TestD002R2_M5_BareWildcard(t *testing.T) {
	// Set *.v distributes over all object values.
	t.Run("set_wildcard_prop", func(t *testing.T) {
		doc := `{"x":{"v":1},"y":{"v":2}}`
		r, err := Set(doc, "*.v", 99)
		if err != nil {
			t.Fatalf("Set err: %v", err)
		}
		x, _ := Get(r, "x.v")
		y, _ := Get(r, "y.v")
		if x != float64(99) || y != float64(99) {
			t.Fatalf("M5: x.v=%v y.v=%v, want 99/99 (no literal '*' key should be created)", x, y)
		}
		// A literal "*" key must NOT have been created.
		// "*" is itself a wildcard now, so it distributes; ensure no key
		// literally named "*" exists by checking the object shape. (The former
		// `if lit, _ := Get(r, "*"); lit != nil` guard SKIPPED this check exactly
		// when "*" regressed to a literal-key lookup — the guard is gone in .)
		obj, _ := Get(r, "")
		if m, ok := obj.(map[string]any); ok {
			if _, exists := m["*"]; exists {
				t.Fatalf("M5: literal '*' key was created: %v", m)
			}
		}
	})

	// Set bare "*" on an object sets every value.
	t.Run("set_bare_wildcard", func(t *testing.T) {
		doc := `{"x":1,"y":2}`
		r, err := Set(doc, "*", 99)
		if err != nil {
			t.Fatalf("Set err: %v", err)
		}
		x, _ := Get(r, "x")
		y, _ := Get(r, "y")
		if x != float64(99) || y != float64(99) {
			t.Fatalf("M5: x=%v y=%v, want 99/99", x, y)
		}
	})

	// Delete *.v removes v from every object.
	t.Run("delete_wildcard_prop", func(t *testing.T) {
		doc := `{"x":{"v":1,"a":0},"y":{"v":2,"a":0}}`
		r, err := Delete(doc, "*.v")
		if err != nil {
			t.Fatalf("Delete err: %v", err)
		}
		if v, _ := Get(r, "x.v"); v != nil {
			t.Fatalf("M5: x.v still present after delete: %v", v)
		}
		if v, _ := Get(r, "y.v"); v != nil {
			t.Fatalf("M5: y.v still present after delete: %v", v)
		}
		// Non-targeted key preserved.
		if a, _ := Get(r, "x.a"); a != float64(0) {
			t.Fatalf("M5: x.a should be preserved, got %v", a)
		}
	})
}

// M7: a per-call cfg.CreatePaths=false must be honored even when the processor (default,
// CreatePaths=true) would otherwise enable it. Pre-fix the OR (options.CreatePaths ||
// p.config.CreatePaths) forced it back on.
func TestD002R2_M7_PerCallCreatePaths(t *testing.T) {
	p, _ := New(DefaultConfig()) // CreatePaths=true (default)
	defer p.Close()

	cfg := DefaultConfig()
	cfg.CreatePaths = false

	// Slice end out of bounds: with CreatePaths=false this must error, not
	// silently extend the array to length 10.
	_, err := p.Set(`{"a":[1,2,3]}`, "a[0:10]", 99, cfg)
	if err == nil {
		t.Fatalf("M7: expected error for out-of-bounds slice with CreatePaths=false, got nil")
	}

	// Sanity: with CreatePaths=true (default, no cfg) extension still happens.
	r, err := p.Set(`{"a":[1,2,3]}`, "a[0:5]", 99)
	if err != nil {
		t.Fatalf("M7: default CreatePaths=true Set should succeed: %v", err)
	}
	got, _ := Get(r, "a")
	if asStr(got) != "[99,99,99,99,99]" {
		t.Fatalf("M7: default extension got %s", asStr(got))
	}
}

// M4: Set on {extract}[slice] must actually write (previously a silent no-op
// because handleExtractThenSlice had no opSet branch).
func TestD002R2_M4_ExtractThenSliceSet(t *testing.T) {
	doc := `{"items":[{"v":[1,2,3]},{"v":[4,5,6]}]}`
	r, err := Set(doc, "items{v}[0:2]", 99)
	if err != nil {
		t.Fatalf("Set err: %v", err)
	}
	v0, _ := Get(r, "items[0].v")
	v1, _ := Get(r, "items[1].v")
	if asStr(v0) != "[99,99,3]" {
		t.Fatalf("M4: items[0].v=%s want [99,99,3]", asStr(v0))
	}
	if asStr(v1) != "[99,99,6]" {
		t.Fatalf("M4: items[1].v=%s want [99,99,6]", asStr(v1))
	}
}

// M2: Set with a reverse-step terminal slice must honor the step, not silently
// flip it to +1 (default config, CreatePaths=true, dot-notation path).
func TestD002R2_M2_ReverseStepSet(t *testing.T) {
	// [::-2] on [1,2,3,4,5] visits indices 4,2,0 -> set those to 99.
	r, err := Set(`{"a":[1,2,3,4,5]}`, "a[::-2]", 99)
	if err != nil {
		t.Fatalf("Set err: %v", err)
	}
	got, _ := Get(r, "a")
	if asStr(got) != "[99,2,99,4,99]" {
		t.Fatalf("M2: got %s want [99,2,99,4,99] (step -2 must be honored)", asStr(got))
	}
}

// M6, updated for the Athe JSONL divergence rules convergence: plain property paths no longer broadcast over
// arrays (the null-preserving broadcast this test once pinned moved to the wildcard form),
// and property access on a non-container reports the type error instead of a silent nil.
func TestD002R2_M6_DistributedGetKeepsNull(t *testing.T) {
	if _, err := Get(`[{"a":null},{"a":1}]`, "a"); err == nil {
		t.Fatal("Get a over a top-level array: want the type error, got nil")
	}
	// The null-preserving collect lives on under the wildcard distribution.
	v, werr := Get(`[{"a":null},{"a":1}]`, "[*].a")
	if werr != nil {
		t.Fatalf("Get [*].a err: %v", werr)
	}
	if asStr(v) != "[null,1]" {
		t.Fatalf("M6 wildcard: got %s want [null,1] (null must be preserved)", asStr(v))
	}
	if v2, err2 := Get(`{"a":1}`, "a.b"); err2 == nil || v2 != nil {
		t.Fatalf("M6 contract: Get({\"a\":1},\"a.b\") want (nil, type error), got (%v,%v)", v2, err2)
	}
}

// ---------------------------------------------------------------------------
// Struct encoding fixes (F6/F7/F8) — formerly d002_f6/f7/f8_verify_test.go.
// ---------------------------------------------------------------------------

func TestD002R2_F6_EmbeddedStruct(t *testing.T) {
	cfg := DefaultConfig()
	cfg.EscapeHTML = false

	// Plain embedding: Inner's fields promoted to top level.
	type Inner2 struct {
		X int `json:"x"`
	}
	type Plain struct {
		Inner2
		Y int `json:"y"`
	}
	p := Plain{Inner2: Inner2{X: 1}, Y: 2}
	got, _ := Encode(p, cfg)
	want, _ := stdjson.Marshal(p)
	if got != string(want) {
		t.Fatalf("F6 plain: got %s want %s", got, want)
	}

	// Tagged embedding: TaggedInner has a json name -> nested, NOT promoted.
	type TaggedInner struct {
		M int `json:"m"`
	}
	type WithTag struct {
		TaggedInner `json:"tagged"`
		Y           int `json:"y"`
	}
	w := WithTag{TaggedInner: TaggedInner{M: 5}, Y: 2}
	got2, _ := Encode(w, cfg)
	want2, _ := stdjson.Marshal(w)
	if got2 != string(want2) {
		t.Fatalf("F6 tagged: got %s want %s", got2, want2)
	}

	// omitempty on a promoted field is honored.
	type InnerOE struct {
		Z int `json:"z,omitempty"`
	}
	type WithOE struct {
		InnerOE
		Y int `json:"y"`
	}
	got3, _ := Encode(WithOE{InnerOE: InnerOE{}, Y: 1}, cfg)
	if strings.Contains(got3, "z") {
		t.Fatalf("F6 omitempty on promoted field not honored: %s", got3)
	}

	// Pointer embedding.
	type WithPtr struct {
		*Inner2
		Y int `json:"y"`
	}
	got4, _ := Encode(WithPtr{Inner2: &Inner2{X: 7}, Y: 2}, cfg)
	want4, _ := stdjson.Marshal(WithPtr{Inner2: &Inner2{X: 7}, Y: 2})
	if got4 != string(want4) {
		t.Fatalf("F6 ptr embed: got %s want %s", got4, want4)
	}
}

func TestD002R2_F7_StringTag(t *testing.T) {
	type S struct {
		Count  int     `json:"count,string"`
		Rate   float64 `json:"rate,string"`
		Active bool    `json:"active,string"`
		Name   string  `json:"name"`
		Named  int     `json:"string"` // field NAME is "string", no option -> no wrapping
	}
	s := S{Count: 42, Rate: 1.5, Active: true, Name: "hi", Named: 7}
	cfg := DefaultConfig()
	cfg.EscapeHTML = false
	got, err := Encode(s, cfg)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	want, _ := stdjson.Marshal(s)
	if got != string(want) {
		t.Fatalf("F7:\n got %s\nwant %s", got, want)
	}
}

// F8: a type whose MarshalJSON has a POINTER receiver only.
type d002R2PtrMarshaler struct{ N int }

func (m *d002R2PtrMarshaler) MarshalJSON() ([]byte, error) {
	return stdjson.Marshal(map[string]int{"custom": m.N})
}

type d002R2Wrapper struct {
	Data d002R2PtrMarshaler `json:"data"`
}

func TestD002R2_F8_PtrReceiverMarshaler(t *testing.T) {
	cfg := DefaultConfig()
	cfg.EscapeHTML = false
	got, err := Encode(&d002R2Wrapper{Data: d002R2PtrMarshaler{42}}, cfg)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	want, _ := stdjson.Marshal(&d002R2Wrapper{Data: d002R2PtrMarshaler{42}})
	if got != string(want) {
		t.Fatalf("F8: got %s want %s (pointer-receiver MarshalJSON missed)", got, want)
	}
}

// ===========================================================================
// Round 4 — [hardening 第四轮] 回归测试:锁定本轮 6 项正确性修复。
// 移除任一修复,对应用例应失败(panic 或断言不通过)。
// ===========================================================================

// TestD002R4_NumberPreservedInDeepCopy pins C1 (helpers.go deep-copy) + C2 (encoding.go encoder):
// in PreserveNumbers mode, Number values must survive Get/GetFromParsed and Parse-into-map
// as numeric types, not be corrupted to strings.
func TestD002R4_NumberPreservedInDeepCopy(t *testing.T) {
	cfg := DefaultConfig()
	cfg.PreserveNumbers = true
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	in := `{"big":9007199254740993,"arr":[1,2,3]}`

	// C1: GetFromParsed returns Number (deep-copy path copyResultForCaller).
	pp, err := p.PreParse(in, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pp.Release()
	if v, _ := p.GetFromParsed(pp, "big"); v == nil {
		t.Fatal("GetFromParsed(big) nil")
	} else if _, ok := v.(Number); !ok {
		t.Errorf("C1 GetFromParsed(big) = %T, want Number (was string before fix)", v)
	}

	// C1: Get cache-hit returns Number (deepCopySubtree on the cached Number).
	// Intentional discard: only primes the cache for the hit-path assertion below.
	_, _ = p.Get(in, "big", cfg)
	if v, _ := p.Get(in, "big", cfg); v == nil {
		t.Fatal("Get(big) nil")
	} else if _, ok := v.(Number); !ok {
		t.Errorf("C1 Get(big) cache-hit = %T, want Number (was string before fix)", v)
	}

	// C2: Parse into *map[string]any yields a numeric type, not a string.
	var m map[string]any
	if err := p.Parse(in, &m, cfg); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["big"].(string); ok {
		t.Errorf("C2 Parse(*map).big = string (corrupted), want numeric type (was string before fix)")
	}
}

// TestD002R4_NonBMPEscapeSurrogatePair pins C3 (encoding.go writeUnicodeEscape):
// EscapeUnicode must emit a UTF-16 surrogate pair for non-BMP runes, not truncate to 16 bits.
func TestD002R4_NonBMPEscapeSurrogatePair(t *testing.T) {
	cfg := DefaultConfig()
	cfg.EscapeUnicode = true
	out, err := Marshal("😀", cfg)
	if err != nil {
		t.Fatal(err)
	}
	// U+1F600 must encode as the surrogate pair 😀, not the truncated .
	if !strings.Contains(string(out), "\\ud83d\\ude00") {
		t.Errorf("C3 emoji escape = %s, want surrogate pair \\ud83d\\ude00 (was \\uf600 before fix)", string(out))
	}
}

// TestD002R4_CompiledPathReverseSlice pins C4 (internal/compiled_path.go applySlice):
// CompiledPath [::-1] must reverse the array, not return empty.
func TestD002R4_CompiledPathReverseSlice(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	cp, err := p.CompilePath("[::-1]")
	if err != nil {
		t.Fatalf("CompilePath([::-1]) err=%v", err)
	}
	rv, err := cp.Get([]any{"a", "b", "c", "d"})
	if err != nil {
		t.Fatalf("CompiledPath [::-1] err=%v", err)
	}
	s, ok := rv.([]any)
	if !ok || len(s) != 4 || s[0] != "d" || s[3] != "a" {
		t.Errorf("C4 CompiledPath [::-1] = %v, want [d c b a] (was [] before fix)", rv)
	}
}

// ===========================================================================
// Round 6 — deterministic map-value ordering + scan-window security
// ===========================================================================

// map-value collection must be deterministic. Go randomizes map
// iteration order per iteration, so any loop that collects results or drives callbacks in `range`
// order over a map[string]any produced a different order on every call (empirically 293 distinct
// orderings in 300 runs on a 12-key object before the fix). These tests pin the guarantee
// that Get results, ForEach callback order, and Iterator traversal over objects are stable
// across calls and equal to sorted-key order.

// TestD002Round6_CustomPatternStraddlesWindowBoundary guards the rolling-window security scan:
// the window overlap must cover Config.AdditionalDangerousPatterns lengths, not just the built-in
// patterns. A custom pattern longer than the built-in overlap that starts inside the pre-boundary
// gap ((b-L, b-o) for boundary b, pattern length L, overlap o) was contained in NO window
// and evaded detection entirely.
func TestD002Round6_CustomPatternStraddlesWindowBoundary(t *testing.T) {
	const pattern = "ZZcustom_malicious_marker_string_abcdefghijklmnop" // 48 bytes > overlap (24)

	// Place the pattern to start 27 bytes before the first 32KB window boundary: start = b-27
	// lies in (b-48, b-24), the detection gap for a 48-byte pattern
	// under the pre-fix 24-byte overlap.
	const boundary = 32768
	const offset = boundary - 27

	// The pattern is space-delimited on both sides so the dangerous-context check (word-boundary
	// heuristic) evaluates it — a mid-word pattern is deliberately not flagged by any scan mode.
	prefix := `{"a":"` + strings.Repeat("p", offset-len(`{"a":"`)-1) + " "
	// Padding stays inside the string value so the document stays valid JSON,
	// and the total length exceeds 2×32KB to select the rolling-window path.
	doc := prefix + pattern + " " + strings.Repeat("q", 40000) + `"}`
	if len(doc) <= 2*32768 {
		t.Fatalf("doc too short for rolling-window path: %d", len(doc))
	}

	cfg := DefaultConfig()
	cfg.AdditionalDangerousPatterns = []DangerousPattern{{
		Pattern: pattern,
		Name:    "custom marker",
		Level:   PatternLevelCritical,
	}}
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	if _, err := p.Get(doc, "a"); err == nil {
		t.Fatal("custom dangerous pattern straddling a scan-window boundary was NOT detected")
	}
}

const d002r6MultiKeyObject = `{"k01":1,"k02":2,"k03":3,"k04":4,"k05":5,"k06":6,"k07":7,"k08":8,"k09":9,"k10":10,"k11":11,"k12":12}`
const d002r6ArraysPerKey = `{"a":[1,2],"b":[3,4],"c":[5,6],"d":[7,8],"e":[9,10],"f":[11,12],"g":[13,14],"h":[15,16]}`

// runStable asserts that fn produces the identical JSON-serialized result on every call
// across many iterations.
func runStable(t *testing.T, name string, n int, fn func() (any, error)) {
	t.Helper()
	var first string
	for i := 0; i < n; i++ {
		v, err := fn()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		b, err := stdjson.Marshal(v) // []any order is preserved by stdlib marshal
		if err != nil {
			t.Fatalf("%s marshal: %v", name, err)
		}
		if i == 0 {
			first = string(b)
			continue
		}
		if string(b) != first {
			t.Fatalf("%s: nondeterministic result: run 0 = %s, run %d = %s", name, first, i, b)
		}
	}
}

// TestD002Round6_GetMapValueOrderDeterministic covers the recursive-processor
// Get handlers that collect values from map[string]any: wildcard (last
// segment), and index/slice segments distributed over object values.
func TestD002Round6_GetMapValueOrderDeterministic(t *testing.T) {
	cfg := DefaultConfig()
	cfg.EnableCache = false // cache would mask re-iteration of fresh maps
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	// The wildcard stability row below also pins WHAT the stable order is (the former
	// standalone TestD002Round6_GetWildcardOrderIsSortedKeys folded in here):
	// ascending key order, not merely self-consistent.
	runStable(t, "wildcard on object", 300, func() (any, error) {
		return p.Get(d002r6MultiKeyObject, "*")
	})
	wv, err := p.Get(d002r6MultiKeyObject, "*")
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := wv.([]any); !ok || len(got) != 12 {
		t.Fatalf("wildcard result type/length = %T/%d, want []any/12", wv, len(got))
	} else {
		for i, val := range got {
			want := float64(i + 1) // k01..k12 hold 1..12, so sorted order is 1,2,...,12
			if val != want {
				t.Fatalf("wildcard result[%d] = %v, want %v (ascending key order)", i, val, want)
			}
		}
	}
	runStable(t, "[*] on object", 300, func() (any, error) {
		return p.Get(d002r6MultiKeyObject, "[*]")
	})
	// engine parity: index/slice over the map-of-arrays shape reports the compiled engine's
	// type error (the map-value broadcast was removed). Determinism still holds: the same
	// error verdict, every iteration.
	for i := 0; i < 300; i++ {
		if _, err := p.Get(d002r6ArraysPerKey, "[0]"); !errors.Is(err, ErrTypeMismatch) {
			t.Fatalf("run %d: Get [0] err = %v, want ErrTypeMismatch", i, err)
		}
		if _, err := p.Get(d002r6ArraysPerKey, "[0:2]"); !errors.Is(err, ErrTypeMismatch) {
			t.Fatalf("run %d: Get [0:2] err = %v, want ErrTypeMismatch", i, err)
		}
	}
}

// TestD002Round6_ForEachOrderDeterministic covers the Foreach* family: callback
// invocation order over a multi-key object must be identical across calls.
func TestD002Round6_ForEachOrderDeterministic(t *testing.T) {
	type entry struct {
		key string
		val int
	}
	collect := func() []entry {
		var out []entry
		Foreach(d002r6MultiKeyObject, func(key any, item *IterableValue) {
			v, ok := item.GetData().(float64)
			if !ok {
				t.Errorf("entry %v: data type = %T, want float64", key, item.GetData())
			}
			out = append(out, entry{key.(string), int(v)})
		})
		return out
	}

	first := collect()
	if len(first) != 12 {
		t.Fatalf("ForEach visited %d entries, want 12", len(first))
	}
	for i := 1; i < 200; i++ {
		again := collect()
		if len(again) != len(first) {
			t.Fatalf("run %d: %d entries, want %d", i, len(again), len(first))
		}
		for j := range first {
			if first[j] != again[j] {
				t.Fatalf("run %d entry %d: %+v, want %+v", i, j, again[j], first[j])
			}
		}
	}
	// And the stable order must be ascending by key.
	for i := 1; i < len(first); i++ {
		if first[i-1].key >= first[i].key {
			t.Fatalf("ForEach order not sorted by key: %q before %q", first[i-1].key, first[i].key)
		}
	}
}

// TestD002Round6_IteratorOrderDeterministic covers NewIterator/Next traversal
// of an object: value order must be stable across constructions and follow
// ascending key order (k01..k12 hold 1..12, so values must be 1,2,...,12).
func TestD002Round6_IteratorOrderDeterministic(t *testing.T) {
	var data any
	if err := Unmarshal([]byte(d002r6MultiKeyObject), &data); err != nil {
		t.Fatal(err)
	}

	var first []float64
	for run := 0; run < 200; run++ {
		var values []float64
		it := NewIterator(data)
		for it.HasNext() {
			v, ok := it.Next()
			if !ok {
				t.Fatalf("run %d: Next returned false early at %d values", run, len(values))
			}
			f, ok := v.(float64)
			if !ok {
				t.Fatalf("run %d: value type = %T, want float64", run, v)
			}
			values = append(values, f)
		}
		if len(values) != 12 {
			t.Fatalf("run %d: visited %d values, want 12", run, len(values))
		}
		if run == 0 {
			first = values
			continue
		}
		for i := range first {
			if first[i] != values[i] {
				t.Fatalf("run %d value %d = %v, want %v", run, i, values[i], first[i])
			}
		}
	}
	for i := 1; i < len(first); i++ {
		if first[i-1] >= first[i] {
			t.Fatalf("Iterator values not in ascending key order: %v before %v", first[i-1], first[i])
		}
	}
}

// TestD002Round6_SetMultipleOrderDeterministic covers SetMultiple: updates are applied
// sequentially to one copy, so with overlapping keys the final document previously depended
// on randomized map iteration order. Sorted application must be stable across calls,
// and the first reported invalid path must be the sorted-smallest one, not a random one.
func TestD002Round6_SetMultipleOrderDeterministic(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	const doc = `{"a":{"x":1}}`
	// Sorted order applies "a" first (replacing the object), then "a.b" into the fresh container
	// — the deterministic outcome.
	updates := map[string]any{
		"a":   map[string]any{"y": 2},
		"a.b": 3,
	}
	var first string
	for i := 0; i < 200; i++ {
		out, err := p.SetMultiple(doc, updates)
		if err != nil {
			t.Fatalf("SetMultiple: %v", err)
		}
		if i == 0 {
			first = out
			continue
		}
		if out != first {
			t.Fatalf("SetMultiple result nondeterministic: run 0 = %s, run %d = %s", first, i, out)
		}
	}
	for _, want := range []string{`"b":3`, `"y":2`} {
		if !strings.Contains(first, want) {
			t.Fatalf("sorted-application result %q missing %s", first, want)
		}
	}
	if strings.Contains(first, `"x":1`) {
		t.Fatalf("sorted-application result %q still contains replaced key x", first)
	}

	// Invalid-path error: the sorted-smallest path must be reported every time.
	badUpdates := map[string]any{"x[": 1, "y[": 2}
	var firstErr string
	for i := 0; i < 100; i++ {
		_, err := p.SetMultiple(doc, badUpdates)
		if err == nil {
			t.Fatal("SetMultiple with invalid paths: expected error")
		}
		if i == 0 {
			firstErr = err.Error()
			continue
		}
		if err.Error() != firstErr {
			t.Fatalf("invalid-path error nondeterministic: run 0 = %v, run %d = %v", firstErr, i, err)
		}
	}
	if !strings.Contains(firstErr, "x[") {
		t.Fatalf("expected sorted-smallest path x[ in error, got: %v", firstErr)
	}
}

// TestD002Round6_GetCompiledWildcardOrderDeterministic covers CompiledPath navigation (public
// via CompilePath/GetCompiled): wildcard values from an object must come back in ascending key
// order, stably across runs.
func TestD002Round6_GetCompiledWildcardOrderDeterministic(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	cp, err := p.CompilePath("*")
	if err != nil {
		t.Fatal(err)
	}
	defer cp.Release()

	var first string
	for run := 0; run < 200; run++ {
		var data any
		if err := Unmarshal([]byte(d002r6MultiKeyObject), &data); err != nil {
			t.Fatal(err)
		}
		v, err := cp.Get(data)
		if err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		b, err := stdjson.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if run == 0 {
			first = string(b)
			continue
		}
		if string(b) != first {
			t.Fatalf("run %d: wildcard = %s, want %s", run, b, first)
		}
	}
	// k01..k12 hold 1..12: ascending key order means values 1,2,...,12.
	if first != "[1,2,3,4,5,6,7,8,9,10,11,12]" {
		t.Fatalf("wildcard values = %s, want ascending [1..12]", first)
	}
}

// TestD002Round6_SchemaErrorOrderDeterministic covers validateObject: the validation-error list
// must be deterministic (sorted by property key), not shuffled by randomized map iteration order.
func TestD002Round6_SchemaErrorOrderDeterministic(t *testing.T) {
	schema := &Schema{
		Type:                 "object",
		AdditionalProperties: false,
		Properties: map[string]*Schema{
			"keep": {Type: "number"},
		},
	}
	const doc = `{"z":1,"m":2,"a":3,"keep":4}`

	var first []ValidationError
	for run := 0; run < 100; run++ {
		verrs, err := ValidateSchema(doc, schema)
		if err != nil {
			t.Fatalf("ValidateSchema: %v", err)
		}
		if len(verrs) != 3 {
			t.Fatalf("run %d: %d validation errors, want 3 (%v)", run, len(verrs), verrs)
		}
		if run == 0 {
			first = verrs
			continue
		}
		for i := range first {
			if first[i] != verrs[i] {
				t.Fatalf("run %d error %d = %+v, want %+v", run, i, verrs[i], first[i])
			}
		}
	}
	// The stable order must be ascending by property key: a, m, z.
	wantPaths := []string{"a", "m", "z"}
	for i, wp := range wantPaths {
		if first[i].Path != wp {
			t.Fatalf("error %d path = %q, want %q (ascending key order)", i, first[i].Path, wp)
		}
	}
}

// Round 7 — operation metrics coverage + cache Delete long-key parity
//
// Stats.OperationCount/ErrorCount must reflect
// Set/SetMultiple/Delete (previously only Get incremented them), and CacheManager.Delete must
// truncate long keys the same way Get/Set do.

// TestD002Round7_MutationOpsCounted pins the metrics fix: Set/SetMultiple/ Delete increment
// OperationCount (and failures increment ErrorCount), so GetStats reports all primary operations,
// not just reads.
func TestD002Round7_MutationOpsCounted(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	const doc = `{"a":1,"b":2,"c":3}`
	before := p.GetStats()

	if _, err := p.Set(doc, "a", 10); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if _, err := p.SetMultiple(doc, map[string]any{"b": 20}); err != nil {
		t.Fatalf("SetMultiple: %v", err)
	}
	if _, err := p.Delete(doc, "c"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	after := p.GetStats()
	got := after.OperationCount - before.OperationCount
	if got < 3 {
		t.Fatalf("OperationCount delta after Set+SetMultiple+Delete = %d, want >= 3 (mutations must be counted)", got)
	}

	// Failure paths must increment ErrorCount.
	errBefore := p.GetStats().ErrorCount
	if _, err := p.Set(doc, "x[zz]", 1); err == nil {
		t.Fatal("Set with invalid index: expected error")
	}
	if _, err := p.Delete(doc, "nope"); err == nil {
		t.Fatal("Delete missing path: expected error")
	}
	errAfter := p.GetStats().ErrorCount
	if errAfter-errBefore < 2 {
		t.Fatalf("ErrorCount delta after two failed mutations = %d, want >= 2", errAfter-errBefore)
	}
}

// TestD002Round7_CacheDeleteLongKey pins the long-key Delete contract. With struct keys (P-001)
// there is no truncation, so Set/Get/Delete share one exact key and the pre-fix
// truncation-mismatch leak is structurally gone; this test pins the invariant
// the original fix established.
func TestD002Round7_CacheDeleteLongKey(t *testing.T) {
	cm := internal.NewCacheManager(true, 16, 0)
	defer cm.Close()

	longKey := internal.CacheKey{Op: "get", JSONHash: 42, Path: strings.Repeat("k", 2048)} // oversized key: far beyond the historical 1024 string-key cap
	cm.Set(longKey, "v")
	if v, ok := cm.Get(longKey); !ok || v != "v" {
		t.Fatal("setup: long-key Set/Get round trip failed")
	}

	cm.Delete(longKey)
	if v, ok := cm.Get(longKey); ok {
		t.Fatalf("entry survived Delete: value = %v", v)
	}
	if n := cm.EntryCount(); n != 0 {
		t.Fatalf("EntryCount after Delete = %d, want 0", n)
	}
}

// TestD002Round7_GetCompiledNilPath pins the GetCompiled nil guard: a nil
// *CompiledPath on an ACTIVE processor previously panicked (the only existing
// test used a closed processor, whose early return masked the crash).
func TestD002Round7_GetCompiledNilPath(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	if _, err := p.GetCompiled(`{"a":1}`, nil); err == nil {
		t.Fatal("GetCompiled with nil CompiledPath: expected error, got nil")
	}
}

// TestD002Round7_ReverseSliceEndPastStart pins the PerformArraySliceIndices
// clamp: a negative-step slice whose end wraps past the array start
// (e.g. [4:-10:-1] on a 5-element array) previously produced negative
// indices and panicked at the consumer ("index out of range [-1]"). Python
// semantics: it selects down to index 0 inclusive.
func TestD002Round7_ReverseSliceEndPastStart(t *testing.T) {
	const doc = `{"a":[1,2,3,4,5]}`
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	for _, tc := range []struct {
		path string
		want string
	}{
		{"a[4:-10:-1]", "[5,4,3,2,1]"}, // end wraps to -5 → clamp to -1
		{"a[4:-7:-1]", "[5,4,3,2,1]"},  // end wraps to -2 → clamp to -1
		{"a[4:-6:-1]", "[5,4,3,2,1]"},  // end wraps to exactly -1 (already worked)
		{"a[-2:-100:-1]", "[4,3,2,1]"}, // negative start wraps to 3
	} {
		v, err := p.Get(doc, tc.path)
		if err != nil {
			t.Errorf("Get(%q): %v", tc.path, err)
			continue
		}
		if got := d002fmt(v); got != tc.want {
			t.Errorf("Get(%q) = %s, want %s", tc.path, got, tc.want)
		}
	}

	// The same slice syntax must be safe on the mutation paths too — they
	// consume the identical index list (opSet assigns, opDelete marks).
	if _, err := p.Set(doc, "a[4:-10:-1]", 9); err != nil {
		t.Errorf("Set reverse slice: %v", err)
	}
	if _, err := p.Delete(doc, "a[4:-10:-1]"); err != nil {
		t.Errorf("Delete reverse slice: %v", err)
	}
}

// TestD002Round7_NumberNoCfgRoundTrip pins the Number.MarshalJSON fix
// (self-review follow-up to the round-7 PreserveNumbers routing fix): data
// parsed with PreserveNumbers must survive re-encoding EVEN when the encode
// call carries no Config — Marshal/Encode/package-Marshal previously went
// through plain json.Marshal and quoted the literal ("1.10").
func TestD002Round7_NumberNoCfgRoundTrip(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	cfg := DefaultConfig()
	cfg.PreserveNumbers = true
	var v any
	if err := p.Parse(`{"a":1.10}`, &v, cfg); err != nil {
		t.Fatalf("Parse: %v", err)
	}

	if b, err := p.Marshal(v); err != nil || string(b) != `{"a":1.10}` {
		t.Errorf("Marshal no-cfg = %s, %v; want {\"a\":1.10}", b, err)
	}
	if s, err := p.Encode(v); err != nil || s != `{"a":1.10}` {
		t.Errorf("Encode no-cfg = %s, %v; want {\"a\":1.10}", s, err)
	}
	if s, err := Marshal(v); err != nil || string(s) != `{"a":1.10}` {
		t.Errorf("package Marshal = %s, %v; want {\"a\":1.10}", s, err)
	}

	// Invalid literals are rejected rather than written verbatim (matching
	// the encodeJSONNumber guard and stdlib stdjson.Number semantics).
	if _, err := Marshal(Number("1_0")); err == nil {
		t.Error("Marshal(Number(\"1_0\")): expected error for invalid literal")
	}

	// Fast-vs-custom asymmetry mirrors the existing stdlib stdjson.Number design: without custom
	// opts the (config-less) fast path honors the literal's self-description (1e3 stays 1e3, 1.10
	// stays 1.10); the custom encoder, which has config context, normalizes
	// when PreserveNumbers=false (stdjson.Number 1e3→1000, Number 1.10→1.1 — pinned
	// by TestEncodeJSONNumber_NonPreserve for the stdlib type).
	if s, err := p.Encode(Number("1.10"), DefaultConfig()); err != nil || s != `1.10` {
		t.Errorf("fast-path literal = %s, %v; want 1.10", s, err)
	}
	sk := DefaultConfig()
	sk.SortKeys = true // force the custom encoder
	if s, err := p.Encode(Number("1.10"), sk); err != nil || s != `1.1` {
		t.Errorf("custom-path normalization = %s, %v; want 1.1", s, err)
	}
}

// TestD002Round7_DecoderTokenPathSizeLimits pins the parseString/parseNumber maxBytes guards
// on the Token() path (self-review follow-up: round 7 initially only guarded parseString;
// parseNumber streamed digits from a never-ending reader without bound).
func TestD002Round7_DecoderTokenPathSizeLimits(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxJSONSize = 256

	// Unterminated string via Token().
	d := NewDecoder(strings.NewReader(`"`+strings.Repeat("A", 4000)), cfg)
	_, err := d.Token()
	if err == nil || !strings.Contains(err.Error(), "exceeds maximum") {
		t.Errorf("Token unterminated string: err = %v, want size-limit error", err)
	}

	// Endless digit run via Token() (a number never terminated by a delimiter).
	d2 := NewDecoder(strings.NewReader(strings.Repeat("1", 4000)), cfg)
	_, err = d2.Token()
	if err == nil || !strings.Contains(err.Error(), "exceeds maximum") {
		t.Errorf("Token endless number: err = %v, want size-limit error", err)
	}

	// Legitimate small tokens still parse through the same paths.
	d3 := NewDecoder(strings.NewReader(`123`), cfg)
	tok, err := d3.Token()
	if err != nil || asStr(tok) != "123" {
		t.Errorf("Token small number = %#v, %v; want 123", tok, err)
	}
}

// TestD002Round7_PreserveNumbersRoundTrip pins the needsCustomEncodingOpts fix:
// with PreserveNumbers set, Encode must route through the custom
// encoder so the library's Number type survives as a JSON number literal
// (previously both fast paths used plain json.Marshal and emitted "1.10").
func TestD002Round7_PreserveNumbersRoundTrip(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	cfg := DefaultConfig()
	cfg.PreserveNumbers = true
	var v any
	if err := p.Parse(`{"a":1.10,"big":123456789012345678901234567890}`, &v, cfg); err != nil {
		t.Fatalf("Parse: %v", err)
	}
	out, err := p.Encode(v, cfg)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	want := `{"a":1.10,"big":123456789012345678901234567890}`
	if out != want {
		t.Fatalf("round-trip = %s, want %s (number literals must not become quoted strings)", out, want)
	}
}

// TestD002Round7_CustomEncoderStdlibCompat pins three custom-encoder fixes:
// (a) non-string map keys are formatted by kind, not reflect.Value.String()'s
//
//	"<T Value>" placeholder; (b) []byte encodes as a base64 string, not a
//	byte-number array; (c) CustomEscapes/DisableEscaping apply to struct
//	string fields, not only to map values.
func TestD002Round7_CustomEncoderStdlibCompat(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	opts := DefaultConfig()
	opts.SortKeys = true

	// (a) int-keyed map: encoding/json emits {"1":"one","2":"two"}.
	out, err := p.Encode(map[int]string{2: "two", 1: "one"}, opts)
	if err != nil {
		t.Fatalf("int-keyed map: %v", err)
	}
	if out != `{"1":"one","2":"two"}` {
		t.Fatalf("int-keyed map = %s, want {\"1\":\"one\",\"2\":\"two\"} (keys destroyed by <int Value> placeholder)", out)
	}

	// (b) []byte: encoding/json emits a base64 string.
	out, err = p.Encode(struct{ Data []byte }{[]byte("hi")}, opts)
	if err != nil {
		t.Fatalf("[]byte struct: %v", err)
	}
	if out != `{"Data":"aGk="}` {
		t.Fatalf("[]byte struct = %s, want {\"Data\":\"aGk=\"} (base64), not a number array", out)
	}

	// (c) CustomEscapes on struct fields. Escape 'x' as the 6-char x
	// sequence, built at runtime so no source channel can mangle the literal.
	esc := string([]byte{0x5c, 'u', '0', '0', '7', '8'}) // x
	cc := DefaultConfig()
	cc.CustomEscapes = map[rune]string{'x': esc}
	outMap, err := p.Encode(map[string]any{"s": "axb"}, cc)
	if err != nil {
		t.Fatalf("map CustomEscapes: %v", err)
	}
	want := `{"s":"a` + esc + `b"}`
	outStruct, err := p.Encode(struct{ S string }{"axb"}, cc)
	if err != nil {
		t.Fatalf("struct CustomEscapes: %v", err)
	}
	if outMap != want {
		t.Fatalf("map CustomEscapes = %s, want %s", outMap, want)
	}
	if outStruct != `{"S":"a`+esc+`b"}` {
		t.Fatalf("struct CustomEscapes = %s, want the escape applied to the field value too", outStruct)
	}

	// (c2) DisableEscaping on struct fields (previously stdlib < escaped).
	dd := DefaultConfig()
	dd.DisableEscaping = true
	outStruct, err = p.Encode(struct{ S string }{"a<b"}, dd)
	if err != nil {
		t.Fatalf("struct DisableEscaping: %v", err)
	}
	if outStruct != `{"S":"a<b"}` {
		t.Fatalf("struct DisableEscaping = %s, want {\"S\":\"a<b\"} (no stdlib escaping)", outStruct)
	}
}

// TestD002Round7_PrettyAllNullMap pins the encodeMap closing-indent fix: with IncludeNulls=false
// filtering out every value, a pretty map must render {} (previously a dangling indent-only line
// appeared inside the braces).
func TestD002Round7_PrettyAllNullMap(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	cfg := DefaultConfig()
	cfg.Pretty = true
	cfg.IncludeNulls = false
	out, err := p.Encode(map[string]any{"a": nil}, cfg)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if out != "{}" {
		t.Fatalf("pretty all-null map = %q, want \"{}\"", out)
	}
}

// TestD002Round7_MarshalRespectsSizeLimit (the no-cfg Marshal baked-limit pin) folded into
// TestD002Round10_NoCfgBakedEncodeLimits as its Marshal arm — same defect class, same funnel
// contract . The per-call-cfg replaces-the-baked-limit contract remains pinned by
// TestD002Round8_MarshalPerCallMaxJSONSize.

// TestD002Round7_SchemaPreserveNumbers pins the schema fixes: with PreserveNumbers on, numbers
// must pass "number" type checks, honor minimum/maximum, and enum values must compare equal
// across numeric kinds.
func TestD002Round7_SchemaPreserveNumbers(t *testing.T) {
	pcfg := DefaultConfig()
	pcfg.PreserveNumbers = true

	schema := &Schema{
		Type: "object",
		Properties: map[string]*Schema{
			"n": {Type: "number", Minimum: 0, Maximum: 10},
		},
	}
	// The has* flags are normally set by NewSchema (pointer-based
	// optional fields); set them directly as types_test.go does.
	schema.Properties["n"].hasMinimum = true
	schema.Properties["n"].hasMaximum = true
	verrs, err := ValidateSchema(`{"n":5}`, schema, pcfg)
	if err != nil {
		t.Fatalf("ValidateSchema: %v", err)
	}
	if len(verrs) != 0 {
		t.Fatalf("number misvalidated under PreserveNumbers: %v (want no errors)", verrs)
	}

	// Range enforcement must also work for Number values.
	verrs, err = ValidateSchema(`{"n":50}`, schema, pcfg)
	if err != nil {
		t.Fatalf("ValidateSchema: %v", err)
	}
	if len(verrs) != 1 {
		t.Fatalf("range not enforced under PreserveNumbers: %v (want 1 max-exceeded error)", verrs)
	}

	// Enum comparison across numeric kinds (int64 const vs float64 data).
	enumSchema := &Schema{
		Type: "object",
		Properties: map[string]*Schema{
			"n": {Type: "number", Enum: []any{int64(5)}},
		},
	}
	verrs, err = ValidateSchema(`{"n":5}`, enumSchema, DefaultConfig())
	if err != nil {
		t.Fatalf("ValidateSchema enum: %v", err)
	}
	if len(verrs) != 0 {
		t.Fatalf("int64 enum vs float64 value not compared equal: %v", verrs)
	}
}

// TestD002Round7_SchemaUniqueItemsTypeAware pins the UniqueItems key fix: values that differ
// in JSON type ([1, "1"]) must not be reported as duplicates.
func TestD002Round7_SchemaUniqueItemsTypeAware(t *testing.T) {
	schema := &Schema{Type: "array", UniqueItems: true}
	verrs, err := ValidateSchema(`[1,"1",true,"true"]`, schema)
	if err != nil {
		t.Fatalf("ValidateSchema: %v", err)
	}
	if len(verrs) != 0 {
		t.Fatalf("type-distinct values reported as duplicates: %v", verrs)
	}
	verrs, err = ValidateSchema(`[1,1]`, schema)
	if err != nil {
		t.Fatalf("ValidateSchema: %v", err)
	}
	if len(verrs) != 1 {
		t.Fatalf("real duplicates must still be caught: %v", verrs)
	}
}

// TestD002Round7_DecoderUnpairedLowSurrogate pins the parseSurrogatePair fix:
// an unpaired low surrogate (\uDC00) must substitute U+FFFD without error,
// matching encoding/json (previously a hard SyntaxError).
func TestD002Round7_DecoderUnpairedLowSurrogate(t *testing.T) {
	// Built at runtime: "\uDC00" as raw source would be an invalid Go escape.
	doc := `"` + string([]byte{0x5c, 'u', 'D', 'C', '0', '0'}) + `"`
	var got Token
	d := NewDecoder(strings.NewReader(doc))
	for {
		tok, err := d.Token()
		if tok != nil {
			got = tok
		}
		if err != nil {
			if err != io.EOF {
				t.Fatalf("Token on unpaired low surrogate: %v (want U+FFFD substitution, no error)", err)
			}
			break
		}
	}
	s, ok := got.(string)
	if !ok || s != string(rune(0xFFFD)) {
		t.Fatalf("token = %#v, want U+FFFD string", got)
	}
}

// TestEncodePathsEquivalence (the P-001 single-fast-path pin: default-cfg Encode
// vs Marshal byte parity) was folded into TestA2EncoderEquivalence below — its 13-value corpus
// is a strict subset of A2's, with the three typed-container shapes ported .

// TestA2EncoderEquivalence proves Marshal/MarshalIndent and Encode
// produce identical bytes for the configurations the old MarshalToFile
// pipeline used. MarshalToFile and SaveToFile now share one pipeline
// (writeFileJSON → Encode), so this equivalence is what guarantees
// the unification did not change output for previously-supported inputs —
// and it guards against the two encoders drifting apart again.
func TestA2EncoderEquivalence(t *testing.T) {
	ls := "x" + string(rune(0x2028)) + "y"
	inv := string([]byte{'a', 0xff, 'b'})
	type inner struct {
		B string `json:"b"`
	}
	type outer struct {
		Name string             `json:"name"`
		N    int                `json:"n"`
		F    float64            `json:"f"`
		Arr  []int              `json:"arr"`
		Obj  inner              `json:"obj"`
		Ptr  *int               `json:"ptr"`
		Raw  stdjson.RawMessage `json:"raw"`
		Num  stdjson.Number     `json:"num"`
		T    time.Time          `json:"t"`
		Skip string             `json:"-"`
		Opt  string             `json:"opt,omitempty"`
	}
	seven := 7
	values := []any{
		// int64() wrapper: an untyped MaxInt64 defaults to int in an any slot and
		// overflows the compile on 32-bit GOARCH; int64 encodes identically.
		nil, true, 0, -1, 42, 1e21, math.Copysign(0, -1), 0.1, 1e-7, int64(math.MaxInt64),
		"", "plain", "<script>&</script>", ls, inv, "emoji:" + string(rune(0x1F600)),
		[]any{}, map[string]any{}, []any(nil), map[string]any(nil),
		[]int{1, 2, 3}, map[string]any{"a": 1, "b": []any{"x", "y"}},
		// Typed-container shapes ported from the folded TestEncodePathsEquivalence :
		map[string]int{"b": 2, "a": 1},
		map[string]string{"z": "<z>", "a": "a"},
		[]string{"<1>", "2"},
		map[string]any{"deep": map[string]any{"deeper": []any{map[string]any{"k": "<v>"}}}},
		[]byte("binary<h>"),
		stdjson.RawMessage(`{"raw":[1,2]}`),
		stdjson.Number("1.2300"),
		time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC),
		outer{Name: "n", N: 9, F: 3.5, Arr: []int{1}, Obj: inner{B: "<b>"}, Ptr: &seven,
			Raw: stdjson.RawMessage(`[3]`), Num: stdjson.Number("1e2"), Skip: "x"},
		&outer{Name: "ptr"},
	}

	p, _ := New()
	defer p.Close()

	compactCfg := DefaultConfig() // Pretty=false — 旧管线等价 cfg
	prettyCfg := PrettyConfig()   // Pretty=true, Indent=" " — 旧 MarshalIndent 参数

	for i, v := range values {
		got, err1 := p.Encode(v, compactCfg)
		want, err2 := p.Marshal(v)
		if (err1 == nil) != (err2 == nil) {
			t.Errorf("compact[%d] err mismatch: %v vs %v", i, err1, err2)
			continue
		}
		if err1 == nil && string(got) != string(want) {
			t.Errorf("compact[%d]: Encode=%s Marshal=%s", i, got, want)
		}

		gotP, err3 := p.Encode(v, prettyCfg)
		wantP, err4 := p.MarshalIndent(v, "", "  ")
		if (err3 == nil) != (err4 == nil) {
			t.Errorf("pretty[%d] err mismatch: %v vs %v", i, err3, err4)
			continue
		}
		if err3 == nil && string(gotP) != string(wantP) {
			t.Errorf("pretty[%d]: Encode=%s | MarshalIndent=%s", i, gotP, wantP)
		}
	}
}

// ===========================================================================
// Round 8 — [hardening 第八轮] 回归测试:锁定本轮 C1/C2/M1/M3/M4/m2 修复。
// 移除任一修复,对应用例应失败。
// m1(Number 免拷贝)由 Round 8 C1 用例的缓存命中路径隐式覆盖，
// (类型保真即所守卫的行为)。
// ===========================================================================

// TestD002Round8_NoCfgPreserveNumbers pins C1: with no per-call cfg, the processor's baked
// PreserveNumbers must govern parsing. Before the fix the default singleton's
// PreserveNumbers=false won every no-cfg call: Get/ParseAny returned float64, and Set rewrote
// untouched big integers as floats.
func TestD002Round8_NoCfgPreserveNumbers(t *testing.T) {
	cfg := DefaultConfig()
	cfg.PreserveNumbers = true
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	in := `{"big":12345678901234567890123,"other":1.5}`
	wantBig := "12345678901234567890123"

	// Get (no cfg, cache on — hit AND miss paths must both see Number).
	v, err := p.Get(in, "big")
	if err != nil {
		t.Fatalf("C1 Get: %v", err)
	}
	num, ok := v.(Number)
	if !ok {
		t.Fatalf("C1 Get(big) = %T (%v), want Number", v, v)
	}
	if string(num) != wantBig {
		t.Fatalf("C1 Get(big) = %s, want literal %s", num, wantBig)
	}
	v2, err := p.Get(in, "big") // cache hit
	if err != nil {
		t.Fatalf("C1 Get(hit): %v", err)
	}
	if hn, ok := v2.(Number); !ok || string(hn) != wantBig {
		t.Fatalf("C1 Get(big) cache-hit = %T (%v), want Number %s", v2, v2, wantBig)
	}

	// Set (no cfg): the untouched big integer must survive byte-for-byte.
	out, err := p.Set(in, "other", 2)
	if err != nil {
		t.Fatalf("C1 Set: %v", err)
	}
	if want := `{"big":12345678901234567890123,"other":2}`; out != want {
		t.Fatalf("C1 Set = %s, want %s (untouched integer rewritten as float)", out, want)
	}

	// ParseAny (no cfg).
	anyv, err := p.ParseAny(in)
	if err != nil {
		t.Fatalf("C1 ParseAny: %v", err)
	}
	if _, ok := anyv.(map[string]any)["big"].(Number); !ok {
		t.Fatalf("C1 ParseAny(big) = %T, want Number", anyv.(map[string]any)["big"])
	}

	// Replace semantics preserved: a per-call cfg with PreserveNumbers=false on the SAME
	// processor must parse to float64 (cfg wins, D-006).
	noPreserve := DefaultConfig()
	rv, err := p.Get(in, "big", noPreserve)
	if err != nil {
		t.Fatalf("C1 Get(replace cfg): %v", err)
	}
	if _, ok := rv.(float64); !ok {
		t.Fatalf("C1 replace-cfg Get(big) = %T, want float64", rv)
	}
}

// TestD002Round8_DeleteFastPathPreserveNumbers pins C2: the simple-property
// Delete fast path must opt out under PreserveNumbers (EnableCache=false),
// mirroring Get's guard — the fast path re-marshals a stdlib (float64) parse
// of the whole document, rewriting untouched big integers as floats.
func TestD002Round8_DeleteFastPathPreserveNumbers(t *testing.T) {
	cfg := DefaultConfig()
	cfg.EnableCache = false
	cfg.PreserveNumbers = true
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	in := `{"big":12345678901234567890123,"name":"x"}`
	out, err := p.Delete(in, "name")
	if err != nil {
		t.Fatalf("C2 Delete: %v", err)
	}
	if want := `{"big":12345678901234567890123}`; out != want {
		t.Fatalf("C2 Delete = %s, want %s (fast path rewrote untouched integer as float)", out, want)
	}
}

// TestD002Round8_MarshalPerCallMaxJSONSize pins M1: a per-call cfg's
// MaxJSONSize caps encoded OUTPUT (doc.go contract), at both the package
// level and the Processor method; no-cfg keeps the processor's baked limit.
func TestD002Round8_MarshalPerCallMaxJSONSize(t *testing.T) {
	big := make([]string, 40000) // encoded length ≈ 520KB
	for i := range big {
		big[i] = "abcdefghij"
	}

	cfg := DefaultConfig()
	cfg.MaxJSONSize = 1024

	if _, err := Marshal(big, cfg); !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("M1 json.Marshal(big, cfg MaxJSONSize=1KB) err = %v, want ErrSizeLimit", err)
	}

	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if _, err := p.Marshal(big, cfg); !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("M1 p.Marshal(big, cfg) err = %v, want ErrSizeLimit", err)
	}
	// The MarshalIndent arm of this per-call-limit contract is pinned (with the ErrSizeLimit
	// sentinel) by TestD002Round10_NoCfgBakedEncodeLimits — the former duplicate call here
	// mislabeled itself as the MarshalIndent path while calling p.Marshal .

	// No-cfg: the processor's baked limit (100MB default) applies — accepted.
	if _, err := p.Marshal(big); err != nil {
		t.Fatalf("M1 p.Marshal no-cfg err = %v, want nil", err)
	}
}

// TestD002Round8_JSONLMemLimitSentinel pins m2: the JSONL engines'
// memory-limit errors carry the ErrSizeLimit sentinel (errors.Is) —
// previously bare fmt.Errorf on StreamJSONL /
// StreamJSONLChunked / StreamLinesInto.
func TestD002Round8_JSONLMemLimitSentinel(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	cfg := DefaultConfig()
	cfg.JSONLMaxMemory = 10 // trips on the second 7-byte line
	data := `{"a":1}
{"b":2}
{"c":3}
`

	err = p.StreamJSONL(strings.NewReader(data), func(int, *IterableValue) error { return nil }, cfg)
	if !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("m2 StreamJSONL err = %v, want ErrSizeLimit", err)
	}

	err = p.StreamJSONLChunked(strings.NewReader(data), 2, func([]*IterableValue) error { return nil }, cfg)
	if !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("m2 StreamJSONLChunked err = %v, want ErrSizeLimit", err)
	}

	_, err = StreamLinesInto(strings.NewReader(data), func(int, any) error { return nil }, cfg)
	if !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("m2 StreamLinesInto err = %v, want ErrSizeLimit", err)
	}
}

// TestD002Round8_MaxOperationsPerSecond pins the MaxOperationsPerSecond gate across the
// governed funnels (table-merged with the former TestD002Round10_SetMultipleRateLimit twin,
// ): the M3 wiring — the second back-to-back op is rejected — while 0 (the default)
// keeps it disabled. The R10 row adds SetMultiple, the one governed mutation that previously
// skipped the check.
func TestD002Round8_MaxOperationsPerSecond(t *testing.T) {
	doc := `{"a":1}`
	tests := []struct {
		name string
		op   func(p *Processor) error
	}{
		{"Get_M3", func(p *Processor) error {
			_, err := p.Get(doc, "a")
			return err
		}},
		{"SetMultiple_R10", func(p *Processor) error {
			_, err := p.SetMultiple(doc, map[string]any{"a": 2})
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.MaxOperationsPerSecond = 1 // max 1 op/sec
			p, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()

			if err := tt.op(p); err != nil {
				t.Fatalf("%s first op: %v", tt.name, err)
			}
			if err := tt.op(p); err == nil {
				t.Fatalf("%s second immediate op = nil error, want rate-limit rejection", tt.name)
			}
		})
	}

	// Default (0) disables the limiter entirely.
	p2, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Close()
	for range 3 {
		if _, err := p2.Get(doc, "a"); err != nil {
			t.Fatalf("M3 default-config Get: %v", err)
		}
	}
}

// TestD002Round8_MaxConcurrencyZeroUsesDefault pins M4: a zero/negative MaxConcurrency resolves
// to the default (50), not the minimum (1) — a partially-filled Config must not
// serialize concurrent operations.
func TestD002Round8_MaxConcurrencyZeroUsesDefault(t *testing.T) {
	cfg := Config{} // zero value: only the clamps fill it in
	cfg.ValidateWithWarnings()
	if cfg.MaxConcurrency != DefaultMaxConcurrency {
		t.Fatalf("M4 MaxConcurrency = %d, want default %d", cfg.MaxConcurrency, DefaultMaxConcurrency)
	}

	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	const goroutines = 8
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := p.Get(`{"a":1}`, "a")
			errCh <- err
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("M4 concurrent Get under zero-value MaxConcurrency: %v (want all admitted)", err)
		}
	}
}

// TestD005Phase3_LimitFieldsZeroUsesDefault locks Phase 3.3 (option A): the five live acceptance
// limits treat 0 (unset) as "use the default", extending the M4 MaxConcurrency precedent.
// A partially-filled Config no longer imposes surprising minimums (e.g. the old 1MB input cap).
// Explicit below-minimum values still up-clamp and over-maximum values still down-clamp — only
// the zero-value semantics changed.
func TestD005Phase3_LimitFieldsZeroUsesDefault(t *testing.T) {
	cfg := Config{}
	warnings := cfg.ValidateWithWarnings()

	if cfg.MaxJSONSize != DefaultMaxJSONSize {
		t.Errorf("MaxJSONSize = %d, want default %d", cfg.MaxJSONSize, DefaultMaxJSONSize)
	}
	if cfg.MaxNestingDepthSecurity != DefaultMaxNestingDepth {
		t.Errorf("MaxNestingDepthSecurity = %d, want default %d", cfg.MaxNestingDepthSecurity, DefaultMaxNestingDepth)
	}
	if cfg.MaxObjectKeys != DefaultMaxObjectKeys {
		t.Errorf("MaxObjectKeys = %d, want default %d", cfg.MaxObjectKeys, DefaultMaxObjectKeys)
	}
	if cfg.MaxArrayElements != DefaultMaxArrayElements {
		t.Errorf("MaxArrayElements = %d, want default %d", cfg.MaxArrayElements, DefaultMaxArrayElements)
	}
	if cfg.MaxBatchSize != DefaultMaxBatchSize {
		t.Errorf("MaxBatchSize = %d, want default %d", cfg.MaxBatchSize, DefaultMaxBatchSize)
	}

	fields := map[string]bool{}
	for _, w := range warnings {
		if w.Reason == "value was unset or invalid, set to default" {
			fields[w.Field] = true
		}
	}
	for _, f := range []string{"MaxJSONSize", "MaxNestingDepthSecurity", "MaxObjectKeys", "MaxArrayElements", "MaxBatchSize"} {
		if !fields[f] {
			t.Errorf("ValidateWithWarnings missing set-to-default correction for %s", f)
		}
	}

	// Explicit positive values are kept as-is, even tight limits (the
	// the hardening round output-size tests rely on MaxJSONSize=64 being honored).
	tight := DefaultConfig()
	tight.MaxJSONSize = 64
	tight.ValidateWithWarnings()
	if tight.MaxJSONSize != 64 {
		t.Errorf("MaxJSONSize=64 was rewritten to %d, want kept", tight.MaxJSONSize)
	}

	down := DefaultConfig()
	down.MaxJSONSize = 200 * 1024 * 1024
	down.ValidateWithWarnings()
	if down.MaxJSONSize != DefaultMaxJSONSize {
		t.Errorf("MaxJSONSize=200MB down-clamp = %d, want %d", down.MaxJSONSize, DefaultMaxJSONSize)
	}

	// End-to-end: New(Config{Pretty: true}) accepts a >1MB document — the old
	// clamp-to-minimum behavior rejected it with ErrSizeLimit.
	p, err := New(Config{Pretty: true})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	big := `{"k":"` + strings.Repeat("a", 1024*1024+128) + `"}`
	if _, err := p.Get(big, "k"); err != nil {
		t.Fatalf("Get on >1MB doc under partially-filled config: %v", err)
	}
}

// ===========================================================================
// Round 9 — [hardening 第九轮] 回归测试:锁定 m3/m4/m10/m12 修复。
// m9 为竞态窗口修复(读侧 CAS 的写侧镜像),无法确定性复现,
// 由 internal 包测试与注释锚定;m11 为签名收敛,由既有缓存行为测试覆盖。
// ===========================================================================

// TestD002Round9_GovernedOpsNoSelfReject pins m3: the newly governed ops
// (Parse/Valid/PreParse/GetFromParsed/SetFromParsed/Prettify/Compact/ ValidateSchema, plus
// CompareJSON via the p.Marshal encode funnel) must not nest their beginGovernedOp acquisition —
// under MaxConcurrency=1 a nested acquire would self-reject with ErrConcurrencyLimit.
func TestD002Round9_GovernedOpsNoSelfReject(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxConcurrency = 1 // tightest legal limit: any nested acquire fails
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	doc := `{"a":1}`
	schema := &Schema{Type: "object"}

	if err := p.Parse(doc, &map[string]any{}); err != nil {
		t.Fatalf("m3 Parse: %v", err)
	}
	if _, err := p.ParseAny(doc); err != nil {
		t.Fatalf("m3 ParseAny: %v", err)
	}
	if _, err := p.Valid(doc); err != nil {
		t.Fatalf("m3 Valid: %v", err)
	}
	pp, err := p.PreParse(doc)
	if err != nil {
		t.Fatalf("m3 PreParse: %v", err)
	}
	if _, err := p.GetFromParsed(pp, "a"); err != nil {
		t.Fatalf("m3 GetFromParsed: %v", err)
	}
	if _, err := p.SetFromParsed(pp, "a", 2); err != nil {
		t.Fatalf("m3 SetFromParsed: %v", err)
	}
	pp.Release()
	if _, err := p.Prettify(doc); err != nil {
		t.Fatalf("m3 Prettify: %v", err)
	}
	if _, err := p.Compact(doc); err != nil {
		t.Fatalf("m3 Compact: %v", err)
	}
	if _, err := p.ValidateSchema(doc, schema); err != nil {
		t.Fatalf("m3 ValidateSchema: %v", err)
	}
	cp, err := p.CompilePath("a")
	if err != nil {
		t.Fatalf("m3 CompilePath: %v", err)
	}
	if _, err := p.GetCompiled(doc, cp); err != nil {
		t.Fatalf("m3 GetCompiled: %v", err)
	}
	cp.Release()
	eq, err := p.CompareJSON(`{"a":1}`, `{"a":1.0}`)
	if err != nil {
		t.Fatalf("m3 CompareJSON: %v", err)
	}
	if !eq {
		t.Fatal("m3 CompareJSON: 1 and 1.0 must compare equal")
	}
}

// TestD002Round9_JSONLPreserveNumbers pins m4: the JSONL engines honor the effective
// PreserveNumbers setting (Number literals survive) while the default keeps
// stdlib float64 semantics.
func TestD002Round9_JSONLPreserveNumbers(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	data := `{"big":12345678901234567890123}
{"b":2}
`
	want := "12345678901234567890123"

	pres := DefaultConfig()
	pres.PreserveNumbers = true

	// StreamJSONL, per-call cfg: Number with the exact literal (line 1 carries
	// "big"; line 2 is {"b":2} and only proves the stream continues).
	err = p.StreamJSONL(strings.NewReader(data), func(lineNum int, item *IterableValue) error {
		m, ok := item.GetData().(map[string]any)
		if !ok {
			t.Fatalf("m4 StreamJSONL item = %T, want map", item.GetData())
		}
		if lineNum == 1 {
			if n, ok := m["big"].(Number); !ok || string(n) != want {
				t.Fatalf("m4 StreamJSONL big = %T (%v), want Number %s", m["big"], m["big"], want)
			}
		}
		return nil
	}, pres)
	if err != nil {
		t.Fatalf("m4 StreamJSONL: %v", err)
	}

	// StreamJSONL, default cfg: float64 (unchanged stdlib semantics).
	err = p.StreamJSONL(strings.NewReader(data), func(lineNum int, item *IterableValue) error {
		m := item.GetData().(map[string]any)
		if lineNum == 1 {
			if _, ok := m["big"].(float64); !ok {
				t.Fatalf("m4 default StreamJSONL big = %T, want float64", m["big"])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("m4 default StreamJSONL: %v", err)
	}

	// StreamLinesInto with PreserveNumbers cfg: typed T=any sees Number.
	results, err := StreamLinesInto[any](strings.NewReader(data), nil, pres)
	if err != nil {
		t.Fatalf("m4 StreamLinesInto: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("m4 StreamLinesInto len = %d, want 2", len(results))
	}
	if _, ok := results[0].(map[string]any)["big"].(Number); !ok {
		t.Fatalf("m4 StreamLinesInto big = %T, want Number", results[0].(map[string]any)["big"])
	}
}

// TestD002Round9_RootArraySetExtensionExplicitError pins m12: root-level
// slice/index extension fails explicitly instead of silently extending
// root[0] (the previous zero-value arrayContainerSegment mis-navigation),
// while in-bounds root slice/index writes keep working.
func TestD002Round9_RootArraySetExtensionExplicitError(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	// Out-of-bounds root slice: previously extended root[0] (the WRONG array)
	// and returned success; must now error.
	if out, err := p.Set(`[[9,9],3]`, "[5:8]", "x"); err == nil {
		t.Fatalf("m12 root slice extension = %q, nil error (previously mutated root[0])", out)
	}
	// Out-of-bounds root index: previously a misleading "nested array" error;
	// now the explicit root-extension error.
	if _, err := p.Set(`[1,2,3]`, "[5]", "x"); err == nil {
		t.Fatal("m12 root index extension: nil error, want rejection")
	}
	// In-bounds root slice write still works.
	out, err := p.Set(`[1,2,3]`, "[0:2]", 9)
	if err != nil {
		t.Fatalf("m12 in-bounds root slice: %v", err)
	}
	if out != `[9,9,3]` {
		t.Fatalf("m12 in-bounds root slice = %s, want [9,9,3]", out)
	}
	// In-bounds root index write still works.
	out, err = p.Set(`[1,2,3]`, "[1]", 9)
	if err != nil {
		t.Fatalf("m12 in-bounds root index: %v", err)
	}
	if out != `[1,9,3]` {
		t.Fatalf("m12 in-bounds root index = %s, want [1,9,3]", out)
	}
}

// TestD002Round9_JSONLWriterSingleWrite pins m10: JSONLWriter.Write emits the exact same bytes
// and accounting after combining data+newline into one Write.
func TestD002Round9_JSONLWriterSingleWrite(t *testing.T) {
	var buf strings.Builder
	w := NewJSONLWriter(&buf)
	if err := w.Write(map[string]any{"a": 1}); err != nil {
		t.Fatalf("m10 Write: %v", err)
	}
	if err := w.Write(map[string]any{"b": "x"}); err != nil {
		t.Fatalf("m10 Write: %v", err)
	}
	want := "{\"a\":1}\n{\"b\":\"x\"}\n"
	if buf.String() != want {
		t.Fatalf("m10 output = %q, want %q", buf.String(), want)
	}
	stats := w.Stats()
	if stats.LinesProcessed != 2 || stats.BytesWritten != int64(len(want)) {
		t.Fatalf("m10 stats = %+v, want 2 lines / %d bytes", stats, len(want))
	}
}

// ===========================================================================
// Round 10 — hardening 第十轮·回查 (consolidated from regression_round10_test.go)
// ===========================================================================

// TestD002Round10_NoCfgBakedEncodeLimits pins the R10 fix of the M1 regression: MarshalIndent /
// SaveToWriter / CompareJSON no longer fabricate a DefaultConfig-valued cfg for no-cfg calls
// (which routed M1's effectiveEncodeMaxSize to the 100MB default and bypassed the processor's
// baked MaxJSONSize). No-cfg now resolves the baked configuration.
func TestD002Round10_NoCfgBakedEncodeLimits(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxJSONSize = 1024 // baked cap well below the ~2.6KB encoded output
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	big := map[string]any{"pad": strings.Repeat("x", 2500)}

	if _, err := p.MarshalIndent(big, "", "  "); !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("R10 MarshalIndent no-cfg err = %v, want ErrSizeLimit (baked 1KB cap bypassed)", err)
	}

	var buf strings.Builder
	if err := p.SaveToWriter(&buf, big); !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("R10 SaveToWriter no-cfg err = %v, want ErrSizeLimit", err)
	}

	a := `{"pad":"` + strings.Repeat("x", 2500) + `"}`
	if _, err := p.CompareJSON(a, a); !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("R10 CompareJSON no-cfg err = %v, want ErrSizeLimit (singleton dereference overrode baked cap)", err)
	}

	// The Marshal arm of the same baked-cap contract (the Round-7 M1 pin, folded from
	// TestD002Round7_MarshalRespectsSizeLimit): the fast path must enforce the
	// processor's MaxJSONSize like every other encode funnel.
	if _, err := p.Marshal(big); !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("R10 Marshal no-cfg err = %v, want ErrSizeLimit", err)
	}

	// Control: a default processor (100MB baked) accepts the same payload.
	def, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer def.Close()
	if _, err := def.MarshalIndent(big, "", "  "); err != nil {
		t.Fatalf("R10 control MarshalIndent: %v", err)
	}
	var buf2 strings.Builder
	if err := def.SaveToWriter(&buf2, big); err != nil {
		t.Fatalf("R10 control SaveToWriter: %v", err)
	}
}

// TestD002Round10_NumberConversions pins the R10 conversion fix: the convertTo* family handles
// the library's Number like stdjson.Number. Before the fix, PreserveNumbers JSONL made
// item.GetInt return 0 for every number.
func TestD002Round10_NumberConversions(t *testing.T) {
	if n, ok := convertToInt(Number("42")); !ok || n != 42 {
		t.Fatalf("R10 convertToInt(Number) = %d,%v want 42,true", n, ok)
	}
	if n, ok := convertToInt64(Number("9223372036854775807")); !ok || n != 9223372036854775807 {
		t.Fatalf("R10 convertToInt64(Number) = %d,%v", n, ok)
	}
	if u, ok := convertToUint64(Number("18446744073709551615")); !ok || u != 18446744073709551615 {
		t.Fatalf("R10 convertToUint64(Number) = %d,%v", u, ok)
	}
	if f, ok := convertToFloat64(Number("1.5")); !ok || f != 1.5 {
		t.Fatalf("R10 convertToFloat64(Number) = %v,%v", f, ok)
	}
	if b, ok := convertToBool(Number("1")); !ok || !b {
		t.Fatalf("R10 convertToBool(Number(1)) = %v,%v", b, ok)
	}
	if b, ok := convertToBool(Number("0")); !ok || b {
		t.Fatalf("R10 convertToBool(Number(0)) = %v,%v", b, ok)
	}
	if s := convertToString(Number("42")); s != "42" {
		t.Fatalf("R10 convertToString(Number) = %q", s)
	}
	// Non-integral Number behaves like non-integral stdjson.Number (Int64
	// refuses; GetInt falls back to its default).
	if _, ok := convertToInt(Number("1.5")); ok {
		t.Fatal("R10 convertToInt(Number(1.5)) = true, want false (mirror stdjson.Number)")
	}

	// stdjson.Number boundary rows folded from TestD002_ConvertToUint64_LargeJSONNumber (the
	// D002-M5 pin): MaxInt64+1 must convert and negatives must not (the MaxUint64 and
	// negative rows were already cross-pinned by types_test.go TestConvertToUint64).
	if u, ok := convertToUint64(stdjson.Number("9223372036854775808")); !ok || u != 9223372036854775808 {
		t.Fatalf("R10 convertToUint64(stdjson.Number MaxInt64+1) = %d,%v, want 9223372036854775808,true", u, ok)
	}
	if _, ok := convertToUint64(stdjson.Number("-1")); ok {
		t.Fatal("R10 convertToUint64(stdjson.Number(-1)) = true, want false")
	}

	// Behavior level: IterableValue getters on a PreserveNumbers JSONL stream.
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	pres := DefaultConfig()
	pres.PreserveNumbers = true
	err = p.StreamJSONL(strings.NewReader("{\"age\":42,\"score\":1.5,\"ok\":1}\n"), func(_ int, item *IterableValue) error {
		if got := item.GetInt("age"); got != 42 {
			t.Errorf("R10 item.GetInt(age) = %d, want 42", got)
		}
		if got := item.GetFloat64("score"); got != 1.5 {
			t.Errorf("R10 item.GetFloat64(score) = %v, want 1.5", got)
		}
		if got := item.GetBool("ok"); !got {
			t.Errorf("R10 item.GetBool(ok) = false, want true")
		}
		if got := item.GetString("age"); got != "42" {
			t.Errorf("R10 item.GetString(age) = %q, want \"42\"", got)
		}
		return nil
	}, pres)
	if err != nil {
		t.Fatalf("R10 StreamJSONL: %v", err)
	}
}

// TestD002Round10_JSONLParallelChunkedPreserveAndMemCap pins two R10 items:
// the parallel and chunked engines honor PreserveNumbers (extending R9's
// serial-only coverage), and the parallel engine enforces JSONLMaxMemory
// (previously the only JSONL reader without the total-bytes cap).
func TestD002Round10_JSONLParallelChunkedPreserveAndMemCap(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	pres := DefaultConfig()
	pres.PreserveNumbers = true
	data := "{\"big\":12345678901234567890123}\n{\"b\":2}\n"
	want := "12345678901234567890123"

	// Chunked engine: preserved literal visible to the batch callback. The TYPE is asserted (not
	// just the literal): the previous `ok &&` guard passed silently when "big" arrived as float64
	// with PreserveNumbers on.
	sawNumber := false
	err = p.StreamJSONLChunked(strings.NewReader(data), 10, func(chunk []*IterableValue) error {
		for _, item := range chunk {
			n, ok := item.GetData().(map[string]any)["big"].(Number)
			if !ok {
				continue // {"b":2} carries no "big"
			}
			sawNumber = true
			if string(n) != want {
				t.Errorf("R10 chunked big = %s, want %s", n, want)
			}
		}
		return nil
	}, pres)
	if err != nil {
		t.Fatalf("R10 StreamJSONLChunked: %v", err)
	}
	if !sawNumber {
		t.Fatal("R10 StreamJSONLChunked: big = non-Number type, want Number (PreserveNumbers silently lost)")
	}

	// Parallel engine: preserved literal visible to the worker callback
	// (concurrent — reuse the chunked flag, guarded by a mutex here).
	var mu sync.Mutex
	err = p.StreamJSONLParallelWithContext(context.Background(), strings.NewReader(data), 2,
		func(_ int, item *IterableValue) error {
			if _, ok := item.GetData().(map[string]any)["big"].(Number); ok {
				mu.Lock()
				sawNumber = true
				mu.Unlock()
			}
			return nil
		}, pres)
	if err != nil {
		t.Fatalf("R10 StreamJSONLParallel: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !sawNumber {
		t.Fatal("R10 StreamJSONLParallel: big not a Number under PreserveNumbers")
	}

	// Parallel engine: total-bytes cap with the ErrSizeLimit sentinel.
	capCfg := DefaultConfig()
	capCfg.JSONLMaxMemory = 10 // trips on the second 7-byte line
	err = p.StreamJSONLParallelWithContext(context.Background(), strings.NewReader(data), 2,
		func(int, *IterableValue) error { return nil }, capCfg)
	if !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("R10 parallel mem cap err = %v, want ErrSizeLimit", err)
	}
}

// TestD002Round10_SetMultipleRateLimit (the R10 gate: SetMultiple honors MaxOperationsPerSecond
// like Get/Set/Delete) folded into TestD002Round8_MaxOperationsPerSecond as its SetMultiple row
// .

// SetFromParsed bakes createPaths: missing intermediate keys are created on the planted
// tree (SetFromParsedBakedCreatePaths), and pre-existing siblings are preserved.
func TestSetFromParsed_BakedCreatePaths(t *testing.T) {
	pj, err := PreParse(`{"existing":1}`)
	if err != nil {
		t.Fatalf("PreParse: %v", err)
	}
	defer pj.Release()

	out, err := SetFromParsed(pj, "a.b.c", 42)
	if err != nil {
		t.Fatalf("SetFromParsed a.b.c: %v", err)
	}
	got, err := GetFromParsed(out, "a.b.c")
	if err != nil || got != 42 {
		t.Fatalf("GetFromParsed a.b.c = %v, %v; want 42, <nil>", got, err)
	}
	kept, err := GetFromParsed(out, "existing")
	// Parsed-tree numbers surface as json.Number through the copy path.
	if err != nil || asStr(kept) != "1" {
		t.Fatalf("GetFromParsed existing = %v, %v; want 1, <nil>", kept, err)
	}
}

// TestD002Round10_BakedCacheResults pins the R10 D-006 fix: with no cfg, the processor's baked
// CacheResults governs result caching (previously the singleton's true cached anyway). The parse
// cache (setCachedResultInternal) is intentionally unaffected.
func TestD002Round10_BakedCacheResults(t *testing.T) {
	off := DefaultConfig()
	off.EnableCache = true
	off.CacheResults = false
	pOff, err := New(off)
	if err != nil {
		t.Fatal(err)
	}
	defer pOff.Close()

	doc := `{"a":1,"b":2}`
	_, _ = pOff.Get(doc, "a")
	_, _ = pOff.Get(doc, "a")
	// Exactly one entry: the parse cache; the get: entry must be suppressed.
	if n := pOff.GetStats().CacheSize; n != 1 {
		t.Fatalf("R10 CacheResults=false cache size = %d, want 1 (parse only)", n)
	}

	on := DefaultConfig() // CacheResults=true by default
	pOn, err := New(on)
	if err != nil {
		t.Fatal(err)
	}
	defer pOn.Close()
	_, _ = pOn.Get(doc, "a")
	if n := pOn.GetStats().CacheSize; n != 2 {
		t.Fatalf("R10 CacheResults=true cache size = %d, want 2 (parse + get)", n)
	}
}

// ===========================================================================
// Round 11 — hardening 第十一轮 (consolidated from regression_round11_test.go)
// ===========================================================================

// ============================================================================
// hardening Round 11 regression tests (2026-10-04)
//
// C1 decoder-based (number-preserving) paths reject trailing garbage M1 GetMultiple concurrency
// governance (Close-drain + MaxConcurrency) M2 mutation output honors the effective MaxJSONSize
// (option A) M3 FastEncoder.EncodeTime year-range guard m4
// FastEncoder.EncodeFloat rejects NaN/Inf
// ============================================================================

// ---------------------------------------------------------------------------
// C1: trailing garbage
// ---------------------------------------------------------------------------

// compareJSONCore decodes with the preserving decoder unconditionally; before C1
// the Decoder-based single-value read silently ignored the trailing "zzz" and reported the two
// different documents EQUAL. TestD002Round11_TrailingGarbage consolidates the six former
// per-entry-point trailing-garbage tests (CompareJSON, MergeJSON, the PreserveNumbers decode
// family, whitespace baseline, preserving/disallow struct decoders, and the JSONL line engine)
// into one table: every entry point must reject a trailing document; trailing whitespace
// alone stays legal.
func TestD002Round11_TrailingGarbage(t *testing.T) {
	cfg := DefaultConfig()
	cfg.PreserveNumbers = true
	// Trailing content that ends with '}' bypasses the first/last-character
	// structure heuristic — this exact shape reached the decoder before the fix.
	bad := `{"a":1}{"b":2}`

	rows := []struct {
		name string
		call func(t *testing.T)
	}{
		{
			name: "CompareJSON rejects garbage in either argument",
			call: func(t *testing.T) {
				equal, err := CompareJSON(`{"a":1}`, `{"a":1}zzz`)
				if err == nil || equal {
					t.Fatalf("CompareJSON accepted trailing garbage (second arg): equal=%v err=%v", equal, err)
				}
				equal, err = CompareJSON(`{"a":1}zzz`, `{"a":1}`)
				if err == nil || equal {
					t.Fatalf("CompareJSON accepted trailing garbage (first arg): equal=%v err=%v", equal, err)
				}
			},
		},
		{
			name: "MergeJSON rejects garbage",
			call: func(t *testing.T) {
				if out, err := MergeJSON(`{"a":1}zzz`, `{"c":2}`); err == nil {
					t.Fatalf("MergeJSON accepted trailing garbage: out=%q err=%v", out, err)
				}
			},
		},
		{
			name: "Get with PreserveNumbers rejects garbage",
			call: func(t *testing.T) {
				if _, err := Get(bad, "a", cfg); err == nil {
					t.Error("Get with PreserveNumbers accepted a trailing JSON document")
				}
			},
		},
		{
			name: "Parse with PreserveNumbers rejects garbage",
			call: func(t *testing.T) {
				var v any
				if err := Parse(bad, &v, cfg); err == nil {
					t.Error("Parse with PreserveNumbers accepted a trailing JSON document")
				}
			},
		},
		{
			name: "Prettify with PreserveNumbers rejects garbage",
			call: func(t *testing.T) {
				if out, err := Prettify(bad, cfg); err == nil {
					t.Errorf("Prettify with PreserveNumbers accepted a trailing document: out=%q", out)
				}
			},
		},
		{
			name: "Valid with PreserveNumbers rejects garbage",
			call: func(t *testing.T) {
				if ok, err := ValidWithConfig(bad, cfg); err == nil || ok {
					t.Errorf("Valid with PreserveNumbers accepted a trailing document: ok=%v err=%v", ok, err)
				}
			},
		},
		{
			name: "no-config Get baseline rejects garbage",
			call: func(t *testing.T) {
				if _, err := Get(bad, "a"); err == nil {
					t.Error("no-config Get accepted a trailing JSON document")
				}
			},
		},
		{
			name: "preservingUnmarshal struct target rejects garbage",
			call: func(t *testing.T) {
				type obj struct {
					A int `json:"a"`
				}
				var o obj
				if err := Parse(`{"a":1}{"b":2}`, &o, cfg); err == nil {
					t.Error("preservingUnmarshal (struct target) accepted a trailing document")
				}
			},
		},
		{
			name: "DisallowUnknown decoder branch rejects garbage",
			call: func(t *testing.T) {
				type obj struct {
					A int `json:"a"`
				}
				dcfg := DefaultConfig()
				dcfg.DisallowUnknown = true
				var o obj
				if err := Parse(`{"a":1}{"b":2}`, &o, dcfg); err == nil {
					t.Error("DisallowUnknown decoder branch accepted a trailing document")
				}
			},
		},
		{
			name: "StreamJSONL rejects a garbage line",
			call: func(t *testing.T) {
				p, err := New(cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer p.Close()
				err = p.StreamJSONL(strings.NewReader(`{"a":1} junk`+"\n"), func(_ int, _ *IterableValue) error {
					return nil
				}, cfg)
				if err == nil {
					t.Error("StreamJSONL with PreserveNumbers accepted a garbage line")
				}
			},
		},
	}

	for _, tt := range rows {
		t.Run(tt.name, tt.call)
	}

	// Baseline: trailing whitespace is insignificant and must stay accepted.
	t.Run("trailing whitespace still fine", func(t *testing.T) {
		if _, err := Get("{\"a\":1}\n\t ", "a", cfg); err != nil {
			t.Fatalf("trailing whitespace wrongly rejected: %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// M1: GetMultiple governance
// ---------------------------------------------------------------------------

func TestD002Round11_GetMultipleGovernance_MaxConcurrency(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxConcurrency = 1
	entered := make(chan struct{})
	release := make(chan struct{})
	cfg.AddHook(&HookFunc{
		BeforeFn: func(HookContext) error {
			select {
			case <-entered:
			default:
				close(entered)
			}
			<-release
			return nil
		},
	})
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = p.GetMultiple(`{"a":1,"b":2}`, []string{"a", "b"})
	}()

	<-entered // the first GetMultiple is inside its Before hook => governance slot held

	// A second GetMultiple on the same MaxConcurrency=1 processor must be rejected
	// with ErrConcurrencyLimit — exactly like a second Get (M1).
	_, err = p.GetMultiple(`{"a":1}`, []string{"a"})
	if !errors.Is(err, ErrConcurrencyLimit) {
		t.Fatalf("second GetMultiple was not concurrency-limited: %v", err)
	}

	close(release)
	wg.Wait()
}

func TestD002Round11_GetMultipleGovernance_ClosedProcessor(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := p.GetMultiple(`{"a":1}`, []string{"a"}); !errors.Is(err, ErrProcessorClosed) {
		t.Fatalf("closed processor must reject GetMultiple: %v", err)
	}
}

// ---------------------------------------------------------------------------
// M2: mutation output size limit
// ---------------------------------------------------------------------------

// TestD002Round11_MutationOutputSizeLimit consolidates the three former per-operation tests (Set,
// SetMultiple, ForeachReturn) into one table: an output past the baked MaxJSONSize cap fails
// with ErrSizeLimit and returns the ORIGINAL document; unchanged-size
// mutations stay byte-identical.
func TestD002Round11_MutationOutputSizeLimit(t *testing.T) {
	rows := []struct {
		name string
		call func(t *testing.T, p *Processor, big string)
	}{
		{
			name: "Set",
			call: func(t *testing.T, p *Processor, big string) {
				out, err := p.Set(`{"a":""}`, "a", big)
				if !errors.Is(err, ErrSizeLimit) {
					t.Fatalf("Set output not size-limited: err=%v", err)
				}
				if out != `{"a":""}` {
					t.Fatalf("Set must return the original document on size failure, got %q", out)
				}
				// Baseline: a mutation whose output fits is byte-identical.
				out, err = p.Set(`{"a":""}`, "a", "ok")
				if err != nil || out != `{"a":"ok"}` {
					t.Fatalf("in-limit Set broken: out=%q err=%v", out, err)
				}
				// A per-call cfg REPLACES the cap (same rule as CreatePaths, D-006).
				wide := DefaultConfig()
				wide.MaxJSONSize = DefaultMaxJSONSize
				if _, err := p.Set(`{"a":""}`, "a", big, wide); err != nil {
					t.Fatalf("per-call cfg loosening failed: %v", err)
				}
			},
		},
		{
			name: "SetMultiple",
			call: func(t *testing.T, p *Processor, big string) {
				out, err := p.SetMultiple(`{"a":"","b":""}`, map[string]any{"a": big, "b": big})
				if !errors.Is(err, ErrSizeLimit) {
					t.Fatalf("SetMultiple output not size-limited: err=%v", err)
				}
				if out != `{"a":"","b":""}` {
					t.Fatalf("SetMultiple must return the original document, got %q", out)
				}
			},
		},
		{
			name: "ForeachReturn",
			call: func(t *testing.T, p *Processor, big string) {
				// The callback grows the document past the limit via the shared reference.
				out, err := p.ForeachReturn(`{"a":{"pad":""}}`, func(_ any, item *IterableValue) {
					if m, ok := item.GetData().(map[string]any); ok {
						m["pad"] = big
					}
				})
				if !errors.Is(err, ErrSizeLimit) {
					t.Fatalf("ForeachReturn output not size-limited: err=%v out=%q", err, out)
				}
				// Baseline: unchanged-size iteration still succeeds.
				out, err = p.ForeachReturn(`{"a":1}`, func(_ any, _ *IterableValue) {})
				if err != nil || out != `{"a":1}` {
					t.Fatalf("in-limit ForeachReturn broken: out=%q err=%v", out, err)
				}
			},
		},
	}

	for _, tt := range rows {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.MaxJSONSize = 64
			p, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			big := strings.Repeat("x", 100)
			tt.call(t, p, big)
		})
	}
}

// ---------------------------------------------------------------------------
// M3: EncodeTime year range (root-level surface)
// ---------------------------------------------------------------------------

func TestD002Round11_EncodeTimeYearRange(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	far := map[string]any{"t": time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}
	if _, err := p.Encode(far); err == nil {
		t.Error("Encode accepted year 10000 (invalid RFC3339) with a nil error")
	}
	neg := map[string]any{"t": time.Date(-1, 1, 1, 0, 0, 0, 0, time.UTC)}
	if _, err := p.Encode(neg); err == nil {
		t.Error("Encode accepted a negative year with a nil error")
	}
	okOut, err := p.Encode(map[string]any{"t": time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)})
	if err != nil || !strings.Contains(okOut, "2026-01-01T00:00:00Z") {
		t.Fatalf("normal time broken: out=%q err=%v", okOut, err)
	}
}

// ============================================================================
// earlier audit pins (folded from audit_fixes_test.go)
// ============================================================================
// ============================================================================
// EARLIER AUDIT REGRESSION TESTS
// Regression tests for issues found in the 2026-11 full code-quality audit.
// Each test names the finding it pins.
// ============================================================================

// C4: a near-MaxInt slice step overflows the `i += step` loops into negative indices. Governed
// entry points reject such paths in ValidatePath (pinned by GovernedEntryPoints
// below); the clamps added at parse time and in the index helper are defense in depth for routes
// that bypass validation (e.g. a CustomPathParser producing segments directly). A step >= segment
// width must behave exactly like "visit the first element only".
func TestSliceStepOverflowDoesNotPanic_C4(t *testing.T) {
	maxStep := "9223372036854775807"

	// Layer 1 — governed entry points reject the path cleanly (no panic).
	t.Run("GovernedEntryPoints", func(t *testing.T) {
		data := `{"arr":[10,20,30,40,50]}`
		if _, err := Get(data, "arr[1:2:"+maxStep+"]"); err == nil {
			t.Error("Get should reject an out-of-range step, got nil error")
		}
		if _, err := Set(data, "arr[1:2:"+maxStep+"]", 99); err == nil {
			t.Error("Set should reject an out-of-range step, got nil error")
		}
	})

	// Layer 2 — parse-time clamp bounds the segment for all consumers.
	t.Run("ParseClamp", func(t *testing.T) {
		segs, err := internal.ParsePath("arr[1:2:" + maxStep + "]")
		if err != nil {
			t.Fatalf("ParsePath errored: %v", err)
		}
		if len(segs) == 0 {
			t.Fatal("no segments returned")
		}
		last := segs[len(segs)-1]
		if last.Step != 1000000 {
			t.Errorf("step not clamped to maxArrayIndex: got %d", last.Step)
		}
	})
}

// C6: a typed-nil map injected as a SetMultiple value used to panic the navigation of a later
// update in the same batch ("assignment to entry in nil map") — on all three route shapes
// below, across both navigation engines. Values now behave exactly like JSON null: navigation
// into them produces the same clean error as a single Set over a null mid-path (which errors even
// with CreatePaths — the pre-existing null-navigation contract).
func TestSetMultipleNilMapValues_C6(t *testing.T) {
	// Control: a single Set over a JSON null mid-path errors (pre-existing).
	t.Run("SingleSetNullControl", func(t *testing.T) {
		if _, err := Set(`{"a":null}`, "a.b", 1); err == nil {
			t.Error("single Set over null mid-path should error (control), got nil")
		}
	})

	// Dot path — operation_set engine, containerSetProperty.
	t.Run("DotPath", func(t *testing.T) {
		_, err := SetMultiple(`{}`, map[string]any{
			"a":   map[string]any(nil),
			"a.b": 1,
		})
		if err == nil {
			t.Error("expected clean error matching null-navigation contract, got nil")
		}
	})

	// Wildcard path — recursive engine (handleWildcardSegmentUnified).
	t.Run("WildcardPath", func(t *testing.T) {
		_, err := SetMultiple(`{"a":[{}]}`, map[string]any{
			"a":     map[string]any(nil),
			"a.x.b": 1,
		})
		if err == nil {
			t.Error("expected clean error matching null-navigation contract, got nil")
		}
	})

	// Array-index navigation into a stored nil map (items[0].k).
	t.Run("ArrayIndexNavigation", func(t *testing.T) {
		_, err := SetMultiple(`{"items":[{},{}]}`, map[string]any{
			"items[0]":   map[string]any(nil),
			"items[0].k": 1,
		})
		if err == nil {
			t.Error("expected clean error matching null-navigation contract, got nil")
		}
	})

	// Nil slice values behave as JSON null, not as a writable container.
	t.Run("NilSlice", func(t *testing.T) {
		_, err := SetMultiple(`{}`, map[string]any{
			"a":    []any(nil),
			"a[0]": 1,
		})
		if err == nil {
			t.Error("expected clean error for null-array navigation, got nil")
		}
	})

	// Standalone nil values still serialize as JSON null as before.
	t.Run("NullValueSerialized", func(t *testing.T) {
		result, err := SetMultiple(`{}`, map[string]any{"a": map[string]any(nil)})
		if err != nil {
			t.Fatalf("SetMultiple errored: %v", err)
		}
		if result != `{"a":null}` {
			t.Errorf("got %s, want {\"a\":null}", result)
		}
	})

	// Aliasing contract: a value free of typed-nils must be stored as passed,
	// not copied (copy-on-write only when a rewrite is required).
	t.Run("AliasingPreserved", func(t *testing.T) {
		val := map[string]any{"k": 1}
		if reflect.ValueOf(normalizeJSONNullContainers(val)).Pointer() != reflect.ValueOf(val).Pointer() {
			t.Error("nil-free value must be returned as-is (same reference)")
		}
		if normalizeJSONNullContainers([]any{"s", 1.0}) == nil {
			t.Error("nil-free slice must be returned as-is")
		}
		if normalizeJSONNullContainers(map[string]any(nil)) != nil {
			t.Error("typed-nil map must normalize to untyped nil")
		}
		deep := map[string]any{"ok": 1, "bad": map[string]any{"x": map[string]any(nil)}}
		got := normalizeJSONNullContainers(deep)
		gotMap, ok := got.(map[string]any)
		if !ok {
			t.Fatalf("expected copied map, got %T", got)
		}
		badMap := gotMap["bad"].(map[string]any)
		if x, exists := badMap["x"]; !exists || x != nil {
			t.Errorf("nested typed-nil must be rewritten to untyped nil, got %#v (exists=%v)", x, exists)
		}
		if gotMap["ok"] != 1 {
			t.Error("non-nil siblings must survive normalization")
		}
	})
}

// Mutual-cycle types for TestFlattenStructFieldsCycle_C5 (local types cannot
// reference each other, so these live at package scope).
type AuditC5A struct {
	VA int
	*AuditC5B
}

type AuditC5B struct {
	VB int
	*AuditC5A
}

// C5: a self-referential anonymous embedded struct used to recurse forever in flattenStructFields
// (custom-encoder path) and exhaust the goroutine stack — an unrecoverable process crash.
// With type dedup it must encode like encoding/json, which terminates on the same input.
func TestFlattenStructFieldsCycle_C5(t *testing.T) {
	type Node struct {
		Name string
		*Node
	}
	n := &Node{Name: "root"}
	n.Node = n // self-referential embedded pointer

	cfg := DefaultConfig()
	cfg.FloatPrecision = 1 // activates the custom-encoder path (encodeStructCustom)
	got, err := Marshal(n, cfg)
	if err != nil {
		t.Fatalf("Marshal errored: %v", err)
	}
	want, serr := stdjson.Marshal(n)
	if serr != nil {
		t.Fatalf("encoding/json errored: %v", serr)
	}
	if string(got) != string(want) {
		t.Errorf("cyclic struct output diverges from encoding/json:\n got: %s\nwant: %s", got, want)
	}

	// Mutual embedding cycle must terminate too.
	a := &AuditC5A{VA: 1}
	b := &AuditC5B{VB: 2, AuditC5A: a}
	a.AuditC5B = b
	gotA, err := Marshal(a, cfg)
	if err != nil {
		t.Fatalf("Marshal(A) errored: %v", err)
	}
	wantA, serr := stdjson.Marshal(a)
	if serr != nil {
		t.Fatalf("encoding/json errored: %v", serr)
	}
	if string(gotA) != string(wantA) {
		t.Errorf("mutual-cycle output diverges:\n got: %s\nwant: %s", gotA, wantA)
	}
}

// C2: with a panicking worker callback, the old engine could deadlock forever — the recover defer
// exits the worker goroutine WITHOUT consuming another job (unlike the error path), so once every
// worker died with the jobs buffer full, the feed's send blocked on a channel nobody would drain
// while ctx==Background. The abort signal must release the feed and the panic must surface
// as an error; the governed slot must be freed afterwards.
func TestStreamJSONLParallelWorkerPanicReturns_C2(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New errored: %v", err)
	}
	defer p.Close()

	input := strings.Repeat(`{"v":1}`+"\n", 64)
	done := make(chan error, 1)
	go func() {
		done <- p.StreamJSONLParallel(strings.NewReader(input), 2, func(_ int, item *IterableValue) error {
			panic("boom")
		})
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected the recovered panic to surface as an error, got nil")
		}
		if !strings.Contains(err.Error(), "panicked") {
			t.Errorf("expected panic error, got: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("StreamJSONLParallel deadlocked after a worker panic")
	}

	// The governed op must have been released: a follow-up op succeeds and Close() below does not
	// take the CloseTimedOut path (which would stall ~5s and leak resources).
	if _, err := p.Get(`{"k":1}`, "k"); err != nil {
		t.Errorf("processor unusable after the panic run: %v", err)
	}
}

// C3: the per-allocation maxArrayExtension cap bounded ONE make(), but the wildcard dispatch
// repeated it per element — `items[*].y[999999]` on an N-element document requested N×1e6
// elements. The operation-wide budget must stop the fan-out with a clean ErrSizeLimit while small
// fan-outs keep working.
func TestWildcardCreatePathAggregateBudget_C3(t *testing.T) {
	t.Run("FanOutRejected", func(t *testing.T) {
		items := make([]string, 64)
		for i := range items {
			items[i] = `{"x":{}}`
		}
		doc := `{"items":[` + strings.Join(items, ",") + `]}`
		_, err := Set(doc, "items[*].y[999999]", 1) // CreatePaths on by default
		if err == nil {
			t.Fatal("expected aggregated-budget rejection, got success")
		}
		if !errors.Is(err, ErrSizeLimit) {
			t.Errorf("expected ErrSizeLimit, got: %v", err)
		}
	})

	t.Run("SmallFanOutStillWorks", func(t *testing.T) {
		doc := `{"items":[{"x":{}},{"x":{}},{"x":{}}]}`
		result, err := Set(doc, "items[*].y[2]", 7)
		if err != nil {
			t.Fatalf("small fan-out must keep working, got: %v", err)
		}
		if !strings.Contains(result, `"y":[null,null,7]`) {
			t.Errorf("fan-out create did not land: %s", result)
		}
	})
}

// M3: the global pattern registry promises live scanning, but a document already sitting
// in a processor's validation cache skipped every scan — patterns registered after the fact never
// applied to it. The generation counter must make such cached entries stale. S4 (observable
// proxy, folded from TestAD002_P1_S4_RegistrationInvalidatesValidationCache): a pattern
// registered after a successful validation is enforced on the next validation of the same
// document — the validation cache must never serve an entry whose claimed pattern-generation
// is stale. (The store-time race window itself is closed by the pre-scan generation snapshot
// in validateJSONInputWithKey; the registration happens during the scan there, and a mismatch
// discards the entry.)
func TestRegisterPatternInvalidatesValidationCache_M3(t *testing.T) {
	p, err := New(SecurityConfig())
	if err != nil {
		t.Fatalf("New errored: %v", err)
	}
	defer p.Close()
	doc := `{"payload":"audit_m3_marker"}`

	// First pass validates and caches; second pass proves the cache serves it.
	if ok, _ := p.Valid(doc); !ok {
		t.Fatal("clean document should be valid")
	}
	if ok, _ := p.Valid(doc); !ok {
		t.Fatal("second pass (cache hit) should be valid")
	}

	RegisterDangerousPattern(DangerousPattern{
		Pattern: "audit_m3_marker",
		Name:    "pattern registration order probe",
		Level:   PatternLevelCritical,
	})
	defer UnregisterDangerousPattern("audit_m3_marker")

	if ok, _ := p.Valid(doc); ok {
		t.Error("pattern registered AFTER validation must apply to the cached document")
	}
}

// M8/M9/M13/M10/M17: behavior-contract fixes from the audit, pinned together.
func TestAuditBehaviorContracts_M8_M9_M13_M10_M17(t *testing.T) {
	// M13: unterminated / stray brackets must be rejected at validation, not silently written
	// as literal keys (Set used to write key "[0" for "a[0" while Get on the same path errored).
	t.Run("M13_UnbalancedBrackets", func(t *testing.T) {
		if _, err := Set(`{"a":{"[0":1}}`, "a[0", 9); err == nil {
			t.Error(`Set with path "a[0" must be rejected (unterminated bracket)`)
		}
		if _, err := Set(`{"a":1}`, "a]x", 9); err == nil {
			t.Error(`Set with path "a]x" must be rejected (stray closing bracket)`)
		}
		// Balanced brackets still work.
		if _, err := Set(`{"a":[1,2]}`, "a[1]", 9); err != nil {
			t.Errorf("valid bracketed path rejected: %v", err)
		}
	})

	// M8: an empty slice range must not grow the array — a[5:3] on []
	// previously produced [null,null,null] and reported success.
	t.Run("M8_EmptySliceRange", func(t *testing.T) {
		if _, err := Set(`{"a":[]}`, "a[5:3]", 1); err == nil {
			t.Error("empty range a[5:3] must be rejected, not silently expand the array")
		}
		// Valid extension keeps working.
		result, err := Set(`{"a":[]}`, "a[0:2]", 5)
		if err != nil {
			t.Fatalf("valid extension rejected: %v", err)
		}
		if !strings.Contains(result, "5") {
			t.Errorf("extension did not apply value: %s", result)
		}
	})

	// M10: a JSON null element must not surface as the literal "<nil>".
	t.Run("M10_NullElementConversion", func(t *testing.T) {
		got := GetTyped[[]string](`{"a":["x",null]}`, "a")
		for _, s := range got {
			if strings.Contains(s, "<nil>") {
				t.Errorf("null element leaked as literal %q", s)
			}
		}
	})

	// M17: a per-call Config replaces (not OR-merges) CleanupNulls — a processor baked
	// with CleanupNulls=true must allow disabling per call. The doc has a STANDALONE null ("b")
	// that survives the deletion itself, so the cleanup flag's effect is observable on it.
	t.Run("M17_PerCallCleanupOverride", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.CleanupNulls = true
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New errored: %v", err)
		}
		defer p.Close()
		doc := `{"a":{"x":1,"y":null},"b":null}`
		result, err := p.Delete(doc, "a.y", Config{CleanupNulls: false})
		if err != nil {
			t.Fatalf("Delete errored: %v", err)
		}
		if !strings.Contains(result, `"b":null`) {
			t.Errorf("per-call CleanupNulls=false must keep the standalone null, got: %s", result)
		}
		// And the baked default (no cfg) still cleans it up.
		result2, err := p.Delete(doc, "a.y")
		if err != nil {
			t.Fatalf("Delete errored: %v", err)
		}
		if strings.Contains(result2, `"b":null`) {
			t.Errorf("baked CleanupNulls=true should have cleaned the standalone null: %s", result2)
		}
	})
}

// C4 companion: the helper's doc claims all indices fall within [0, length) —
// verify directly at the helper level for huge positive and negative steps
// (layer 3: the in-loop clamp that makes the doc claim true unconditionally).
func TestPerformArraySliceIndicesBounds_C4(t *testing.T) {
	length := 5
	maxInt := math.MaxInt
	minInt := math.MinInt + 1

	cases := []struct {
		name    string
		start   int
		hasEnd  bool
		end     int
		step    int
		wantLen int
	}{
		{"huge positive step", 1, true, 3, maxInt, 1},
		{"huge negative step", 1, false, 0, -maxInt, 1},
		{"min-ish negative step", 4, false, 0, minInt, 1},
		{"normal positive step", 0, true, 4, 2, 2},
		{"normal negative step", 4, false, 0, -2, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var end, step *int
			if tc.hasEnd {
				end = &tc.end
			}
			step = &tc.step
			start := tc.start
			indices := internal.PerformArraySliceIndices(length, &start, end, step)
			if len(indices) != tc.wantLen {
				t.Fatalf("got %d indices (%v), want %d", len(indices), indices, tc.wantLen)
			}
			for _, idx := range indices {
				if idx < 0 || idx >= length {
					t.Fatalf("index %d outside [0,%d) — contract violation", idx, length)
				}
			}
		})
	}
}

// ============================================================================ M20 convergence
// pins (folded from m20_convergence_test.go)
// ============================================================================ M20: splitPath
// (the Set/Delete mutation engine's parser) now delegates to the single canonical parser
// internal.ParsePath — the former SplitPathIntoSegments chain was a second, diverging parser.
// These tests pin the convergence: identical segments for every ValidatePath-accepted shape,
// and the two DECIDED behavior alignments (step-0 slices and empty extraction keys now error
// on Set exactly like Get always did).

// m20Corpus covers every path shape the mutation routing can legally deliver
// to splitPath (see setValueAdvancedPath's gates: dot notation, [index],
// [+], positive-step slices, and their combinations).
var m20Corpus = []string{
	"a", "a.b", "a.b.c", "a..b", ".a", "a.",
	"0", "12", "-3",
	"a[0]", "a[12]", "a[-5]", "a[0].b", "a.b[3]", "a[0][1]",
	"a[+]", "a.b[+]",
	"a[1:3]", "a[:3]", "a[2:]", "a[1:10:2]", "a.b[0:5:2]",
	`a\.b`, `a\\.b`, `a\.b[0]`, `key\.[0]`,
	"用户.名前",
	"a{b}", "a{b}.c", "{key}", "a{flat:b}",
	// extended shapes (M20 re-review): multi-bracket chains, index+slice
	// mixes, append after chains
	"a[0][1].b", "a[0].b.c[1]", "a[1][0:2]", "x[0].y[+]",
}

func TestSplitPathMatchesCanonicalParser_M20(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New errored: %v", err)
	}
	defer p.Close()

	for _, path := range m20Corpus {
		if verr := internal.ValidatePath(path); verr != nil {
			t.Fatalf("corpus path %q must pass ValidatePath: %v", path, verr)
		}

		scratch := make([]internal.PathSegment, 0, 8)
		got, serr := p.splitPath(path, scratch)
		if serr != nil {
			t.Errorf("splitPath(%q) errored: %v", path, serr)
			continue
		}
		want, perr := internal.ParsePath(path)
		if perr != nil {
			t.Errorf("ParsePath(%q) errored: %v", path, perr)
			continue
		}
		if len(got) != len(want) {
			t.Errorf("splitPath(%q) = %d segments, ParsePath = %d", path, len(got), len(want))
			continue
		}
		for i := range got {
			g, w := got[i], want[i]
			// FlagIsNegative is write-only with no consumer — ignore it.
			g.Flags &^= internal.FlagIsNegative
			w.Flags &^= internal.FlagIsNegative
			if g.Type != w.Type || g.Key != w.Key || g.Index != w.Index ||
				g.End != w.End || g.Step != w.Step || g.Flags != w.Flags ||
				g.HasStart() != w.HasStart() || g.HasEnd() != w.HasEnd() || g.HasStep() != w.HasStep() {
				t.Errorf("splitPath(%q)[%d] = %+v, ParsePath = %+v", path, i, g, w)
			}
		}
	}
}

// The two DECIDED alignments: inputs where the old diverging parser silently
// accepted what the canonical parser rejects. Set must now behave like Get.
func TestSplitPathAlignsRejectedShapes_M20(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New errored: %v", err)
	}
	defer p.Close()

	// step-0 slice: ParsePath rejects; the old chain silently no-op'd.
	if _, gerr := p.Get(`{"a":[1,2,3]}`, "a[1:3:0]"); gerr == nil {
		t.Fatal("Get on step-0 slice should error (control)")
	}
	if _, serr := p.Set(`{"a":[1,2,3]}`, "a[1:3:0]", 9); serr == nil {
		t.Error("Set on step-0 slice must error like Get (M20 alignment)")
	}

	// empty extraction key: ParsePath rejects; the old chain produced an extract("") segment
	// that matched nothing.
	if _, serr := p.Set(`{"a":{"x":1}}`, "{}.x", 9); serr == nil {
		t.Error("Set with empty extraction key must error like Get (M20 alignment)")
	}
}

// Parse-path cache safety: splitPath clones ParsePath's (possibly SHARED
// cached) segments into the caller's scratch buffer — a pooled-scratch caller
// must never alias the parse cache, or a later walker would truncate cached
// entries for every other consumer of the same path.
func TestSplitPathDoesNotAliasParseCache_M20(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New errored: %v", err)
	}
	defer p.Close()

	const path = "shared.cache.key"

	// Warm the parse cache via the canonical parser.
	if _, err := p.Get(`{"shared":{"cache":{"key":1}}}`, path); err != nil {
		t.Fatalf("Get errored: %v", err)
	}

	// splitPath on the same (now cached) path: the returned slice must NOT share the cache's
	// backing array — an append-happy walker would then clobber cached entries for every other
	// consumer of the same path.
	scratch := make([]internal.PathSegment, 0, 8)
	got, serr := p.splitPath(path, scratch)
	if serr != nil {
		t.Fatalf("splitPath errored: %v", serr)
	}

	want, perr := internal.ParsePath(path)
	if perr != nil {
		t.Fatalf("ParsePath errored: %v", perr)
	}
	if len(want) != 3 {
		t.Fatalf("expected 3 cached segments, got %d", len(want))
	}
	if len(got) > 0 && reflect.ValueOf(got).Pointer() == reflect.ValueOf(want).Pointer() {
		t.Fatal("splitPath aliased the parse cache's backing array")
	}
}

// End-to-end guard for the aligned shapes: valid mutation paths keep working
// through the converged parser (dot, index, append, slice).
func TestSetEngineStillWorksAfterConvergence_M20(t *testing.T) {
	cases := []struct {
		doc, path, want string
	}{
		{`{"a":1}`, "b", `{"a":1,"b":9}`},
		{`{"a":[1,2,3]}`, "a[1]", `{"a":[1,9,3]}`},
		{`{"a":[1]}`, "a[+]", `{"a":[1,9]}`},
		{`{"a":[1,2,3]}`, "a[0:2]", `{"a":[9,9,3]}`},
		{`{"a":{"b":{}}}`, "a.b.c", `{"a":{"b":{"c":9}}}`},
		{`{"用户":1}`, "用户", `{"用户":9}`},
		{`{"a.b":1}`, `a\.b`, `{"a.b":9}`},
	}
	for _, tc := range cases {
		got, err := Set(tc.doc, tc.path, 9)
		if err != nil {
			t.Errorf("Set(%q, %q) errored: %v", tc.doc, tc.path, err)
			continue
		}
		var gotDoc, wantDoc any
		if stdjson.Unmarshal([]byte(got), &gotDoc) != nil {
			t.Errorf("Set(%q, %q) produced invalid JSON: %s", tc.doc, tc.path, got)
			continue
		}
		if stdjson.Unmarshal([]byte(tc.want), &wantDoc) != nil {
			t.Fatalf("test want invalid: %s", tc.want)
		}
		if !strings.EqualFold(normalizeForCompare(t, gotDoc), normalizeForCompare(t, wantDoc)) {
			t.Errorf("Set(%q, %q) = %s, want %s", tc.doc, tc.path, got, tc.want)
		}
	}
}

func normalizeForCompare(t *testing.T, v any) string {
	t.Helper()
	b, err := stdjson.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}

// ============================================================================ Float
// stdlib-parity pins (folded from float_compat_test.go)
// ============================================================================
// TestMarshalFloatStdlibParity guards the default encode path against silent numeric corruption:
// the internal float lookup table once encoded 2.2 as 2.4 on this exact path —
// visible only when comparing bytes with encoding/json, invisible to roundtrip-only tests.
func TestMarshalFloatStdlibParity(t *testing.T) {
	values := []any{
		2.1, 2.2, 2.25, 2.4, 3.1, 3.25, 3.3,
		[]float64{1.1, 2.2, 3.3, 2.25, 2.1, 2.5, 4.2},
		map[string]any{"a": 2.2, "b": 3.25},
		struct {
			Rate  float64 `json:"rate"`
			Limit float32 `json:"limit"`
		}{Rate: 2.2, Limit: 2.2},
	}
	for i, v := range values {
		got, err := Marshal(v)
		if err != nil {
			t.Fatalf("case %d: Marshal(%v) errored: %v", i, v, err)
		}
		want, serr := stdjson.Marshal(v)
		if serr != nil {
			t.Fatalf("case %d: encoding/json errored: %v", i, serr)
		}
		if string(got) != string(want) {
			t.Errorf("case %d: Marshal output diverges from encoding/json:\n got: %s\nwant: %s", i, got, want)
		}
	}
}

// TestSetPreservesUnrelatedFloats pins the Set round-trip: re-encoding a document must not
// rewrite float values the operation never touched (the historical silent-corruption symptom: {"x":2.2} came
// back as {"x":2.4}).
func TestSetPreservesUnrelatedFloats(t *testing.T) {
	result, err := Set(`{"x":2.2,"y":1}`, "y", 9)
	if err != nil {
		t.Fatalf("Set errored: %v", err)
	}
	if result != `{"x":2.2,"y":9}` {
		t.Errorf("Set rewrote unrelated value: got %s, want {\"x\":2.2,\"y\":9}", result)
	}
}

// TestMarshalFloatRandomStdlibParity fuzzes the parity contract with seeded
// pseudo-random values across magnitudes, including float32 widenings.
func TestMarshalFloatRandomStdlibParity(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	for i := range 500 {
		magnitude := math.Pow(10, float64(rng.Intn(24)-12))
		v := rng.Float64() * magnitude
		if math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		var val any
		if i%3 == 0 {
			val = float32(v)
		} else {
			val = v
		}
		got, err := Marshal(val)
		if err != nil {
			t.Fatalf("Marshal(%v) errored: %v", val, err)
		}
		want, serr := stdjson.Marshal(val)
		if serr != nil {
			t.Fatalf("encoding/json errored on %v: %v", val, serr)
		}
		if string(got) != string(want) {
			t.Fatalf("Marshal(%v) = %s, encoding/json = %s", val, got, want)
		}
	}
}

// Byte-exact regression tests for the documented path escape model:
// an escaped special char (\[ \] \{ \} \. \\) is DATA; an unescaped dot
// outside brackets/braces still splits segments. These pin the smartSplitPath
// escape-accounting fix: `a\[0].a` must resolve as keys
// "a[0]" + "a", not the single literal key "a[0].a".
//
// Paths are built from explicit byte slices — escape sequences must never be spelled literally
// in source (they are mangled by tooling in transit).
// ============================================================================
// PATH ESCAPE SEMANTICS — merged from path_escape_semantics_test.go.
// Byte-exact regression pins for the documented path escape model: an escaped
// special char (\[ \] \{ \} \. \\) is DATA; an unescaped dot outside
// brackets/braces still splits segments. Paths are built from explicit byte
// slices — escape sequences must never be spelled literally in source.
// ============================================================================
// TestPathEscapeShapes consolidates the five former TestPathEscape* functions into one subtest table; every
// scenario is preserved (escaped bracket/brace/dot as data, plain-syntax parity, and the additional escape
// shapes). Paths are built from explicit byte slices — escape sequences must never be spelled literally in
// source (they are mangled by tooling in transit).
func TestPathEscapeShapes(t *testing.T) {
	t.Run("escapedBracketKeepsDotSplit", func(t *testing.T) {
		// a\[0].a — the escaped bracket is data and the plain dot splits.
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
	})

	t.Run("escapedBraceKeepsDotSplit", func(t *testing.T) {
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
	})

	t.Run("escapedDotAndBracketAsData", func(t *testing.T) {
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
	})

	t.Run("plainSyntaxUnchanged", func(t *testing.T) {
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
	})

	t.Run("additionalEscapeShapes", func(t *testing.T) {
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
	})
}

// TestMutationContractGuards pins explicit-rejection fixes: paths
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
	// The append+CreatePaths control (Set("{}", "x.y[+]")) is pinned with its CreatePaths=false
	// twin by TestAD002_P1_O1_AppendCreatePaths — removed here as the redundant duplicate
	// of that pin .
}

// TestMutationEscapeHTMLMatrix pins the mutation-output EscapeHTML contract across the whole
// mutation family — table-merged from TestAD002_P0R2_C2_MutationHonorsBakedEscapeHTML (audit),
// TestMutationOutputHTMLEscape and TestDeleteSimplePropertyFastPathHTMLEscape .
// Every funnel (Set / SetMultiple / Delete main path / Delete simple-property fast path)
// honors the effective EscapeHTML — the baked option or the per-call override: raw <>& when
// false, \u00XX escapes when true. The delete fast path was hardcoded to escape (the one
// mutation path the escape contract missed — fast-line alignment).
func TestMutationEscapeHTMLMatrix(t *testing.T) {
	newP := func(t *testing.T, mut func(*Config)) *Processor {
		cfg := DefaultConfig()
		if mut != nil {
			mut(&cfg)
		}
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = p.Close() })
		return p
	}

	pRaw := newP(t, func(c *Config) { c.EscapeHTML = false })
	pEsc := newP(t, nil) // EscapeHTML=true (the default)
	// Delete's simple-property fast path requires !EnableCache && no per-call cfg.
	pFastRaw := newP(t, func(c *Config) { c.EnableCache = false; c.EscapeHTML = false })
	pFastEsc := newP(t, func(c *Config) { c.EnableCache = false })

	rows := []struct {
		name      string
		op        func() (string, error)
		wantSub   string // output must contain this (raw or \u-escaped literal as written)
		wantExact string // optional exact-output pin (stronger than wantSub)
	}{
		// AD002 P0R2 C2 — the baked EscapeHTML option on the main paths.
		{"c2_set_bakedRaw", func() (string, error) { return pRaw.Set(`{"k":"old"}`, "k", "x<b>&y") }, "x<b>&y", ""},
		{"c2_set_bakedEsc", func() (string, error) { return pEsc.Set(`{"k":"old"}`, "k", "x<b>&y") }, `x\u003cb\u003e\u0026y`, ""},
		{"c2_setmultiple_bakedRaw", func() (string, error) { return pRaw.SetMultiple(`{"k":"a<b>","m":2}`, map[string]any{"m": 3}) }, "a<b>", ""},
		{"c2_deleteFast_bakedRaw", func() (string, error) { return pFastRaw.Delete(`{"keep":"a<b>","drop":1}`, "drop") }, "a<b>", ""},
		{"c2_deleteMain_bakedRaw", func() (string, error) { return pRaw.Delete(`{"x":{"y":"a<b>","z":"c<d>"}}`, "x.y") }, "c<d>", ""},
		{"c2_percallOverridesBaked", func() (string, error) { return pRaw.Set(`{"k":"old"}`, "k", "x<b>y", DefaultConfig()) }, `x\u003cb\u003ey`, ""},

		// fast-line / hardening behavior rows — default processor, exact pins.
		{"set_defaultPreEscapedStaysEscaped", func() (string, error) { return pEsc.Set(`{"a":"\u003cb\u003e"}`, "c", 1) }, "", `{"a":"\u003cb\u003e","c":1}`},
		{"set_defaultNewValueEscaped", func() (string, error) { return pEsc.Set(`{}`, "k", "<b>&") }, "", `{"k":"\u003cb\u003e\u0026"}`},
		{"set_percallOptOut", func() (string, error) {
			cfg := DefaultConfig()
			cfg.EscapeHTML = false
			return pEsc.Set(`{"a":"\u003cb\u003e"}`, "c", 1, cfg)
		}, `<b>`, ""},
		{"delete_defaultEscaped", func() (string, error) { return pEsc.Delete(`{"a":"<b>&","n":1}`, "n") }, "", `{"a":"\u003cb\u003e\u0026"}`},
		{"delete_fastEscaped", func() (string, error) { return pFastEsc.Delete(`{"a":"<b>&","n":1}`, "n") }, "", `{"a":"\u003cb\u003e\u0026"}`},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			out, err := row.op()
			if err != nil {
				t.Fatalf("op error: %v", err)
			}
			if row.wantExact != "" && out != row.wantExact {
				t.Fatalf("output = %s, want exact %s", out, row.wantExact)
			}
			if row.wantSub != "" && !strings.Contains(out, row.wantSub) {
				t.Fatalf("output = %s, want it to contain %s", out, row.wantSub)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// AD-002 audit-fix regression pins (P0/P1 batches). Each test locks the defect
// fixed in the corresponding audit round; merged here from the former
// audit_regression_test.go so every regression pin lives in one file.
// ---------------------------------------------------------------------------

// Regression tests for the AD-002 audit fixes (P0/P1 batches). Each test pins the defect
// fixed in the corresponding changes.log entry; keep them green alongside the existing
// suites.

// ---------------------------------------------------------------------------
// C1: null element + interface element type panicked in reflect.Value.Set and the typed
// getter's recover net silently degraded the WHOLE result to the default value.
// ---------------------------------------------------------------------------

type auditNullSlice []any

func TestGetTypedNullElementInterfaceSlice(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	got := GetTyped[auditNullSlice](`{"a":[1,null]}`, "a")
	if len(got) != 2 || got[0] != float64(1) || got[1] != nil {
		t.Fatalf("named []any with null element = %#v, want [1 <nil>]", got)
	}
}

// ---------------------------------------------------------------------------
// C2: null value + interface element type deleted the key (SetMapIndex with the zero Value).
// ---------------------------------------------------------------------------

type auditNullMap map[string]any

func TestGetTypedNullValueNamedMap(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	got := GetTyped[auditNullMap](`{"cfg":{"x":null,"y":2}}`, "cfg")
	if v, ok := got["x"]; !ok || v != nil {
		t.Fatalf("null value dropped from named map: %#v, want x present and nil", got)
	}
	if y, ok := got["y"]; !ok || y != float64(2) {
		t.Fatalf("sibling key corrupted: %#v, want y=2", got)
	}
}

// ---------------------------------------------------------------------------
// C3: a planted shared-DAG value enumerated 2^k DFS paths in validateDepth and hung
// SetFromParsed/Marshal on legal, depth-bounded input.
// ---------------------------------------------------------------------------

func buildSharedDAG(depth int) any {
	var n any = map[string]any{"leaf": 1}
	for range depth {
		n = map[string]any{"x": n, "y": n}
	}
	return n
}

func TestSetFromParsedSharedDAGTerminates(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	pj, err := PreParse(`{}`)
	if err != nil {
		t.Fatal(err)
	}
	defer pj.Release()

	start := time.Now()
	_, err = p.SetFromParsed(pj, "a.b", buildSharedDAG(40))
	// Deterministic acceptance: a shared DAG is LEGAL input (no sharing rejection), and the
	// gray/black walk must return — a hang here (the pre-fix exponential enumeration) would
	// blow the test timeout instead of this bound.
	if err != nil {
		t.Fatalf("shared DAG rejected: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 60*time.Second {
		t.Fatalf("shared DAG walk took %v — exponential path enumeration is back", elapsed)
	}
}

// Verdict preservation for C3: a planted reference cycle must STILL be rejected.
func TestSetFromParsedPlantedCycleStillRejected(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	pj, err := PreParse(`{}`)
	if err != nil {
		t.Fatal(err)
	}
	defer pj.Release()

	cycle := map[string]any{}
	cycle["self"] = cycle
	_, err = p.SetFromParsed(pj, "a.b", cycle)
	if err == nil {
		t.Fatal("planted cycle accepted")
	}
	if !errors.Is(err, ErrDepthLimit) {
		t.Fatalf("cycle err = %v, want ErrDepthLimit", err)
	}
}

// ---------------------------------------------------------------------------
// C4: a non-finite schema bound (±Inf/NaN accepted by SchemaConfig) nil-panicked inside
// compareBigIntToFloat and aborted the whole validation as an internal error.
// ---------------------------------------------------------------------------

func TestValidateSchemaNonFiniteBoundNoPanic(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	inf := math.Inf(1)
	schema := NewSchema(SchemaConfig{Type: "number", Minimum: &inf})
	// The ≥2^53 literal routes through the exact big.Int comparison (PreserveNumbers).
	violations, err := p.ValidateSchema(`9007199254740993`, schema, Config{PreserveNumbers: true})
	if err != nil {
		t.Fatalf("non-finite bound must not abort validation: %v", err)
	}
	if len(violations) == 0 {
		t.Fatal("Minimum=+Inf must violate every finite value")
	}

	nan := math.NaN()
	schema = NewSchema(SchemaConfig{Type: "number", Maximum: &nan})
	if _, err := p.ValidateSchema(`9007199254740993`, schema, Config{PreserveNumbers: true}); err != nil {
		t.Fatalf("NaN bound must not abort validation: %v", err)
	}
}

// ---------------------------------------------------------------------------
// C5: a per-call allowlist whose entries ALL normalize away silently disabled the
// restriction when the processor had no list (fail-open).
// ---------------------------------------------------------------------------

func TestPerCallAllowlistAllJunkFailsClosed(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	path := filepath.Join(t.TempDir(), "data.json")
	if err := os.WriteFile(path, []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := p.LoadFromFile(path, Config{AllowedFileDirs: []string{""}}); err == nil {
		t.Fatal("all-junk per-call allowlist silently disabled the restriction")
	}
}

// ---------------------------------------------------------------------------
// M1: Decoder.Token counted the lead byte of every multi-byte rune twice, drifting
// InputOffset and every subsequent SyntaxError.Offset by +1 per rune.
// ---------------------------------------------------------------------------

func TestTokenOffsetMultibyteString(t *testing.T) {
	dec := NewDecoder(strings.NewReader(`"中"`))
	if _, err := dec.Token(); err != nil {
		t.Fatalf("token: %v", err)
	}
	if got := dec.InputOffset(); got != 5 {
		t.Fatalf("InputOffset after 5-byte string = %d, want 5", got)
	}
}

// ---------------------------------------------------------------------------
// M2: FastParseInt's negative path wrapped around MinInt64 mid-literal, defeating the
// overflow checks — out-of-range input returned (0, nil).
// ---------------------------------------------------------------------------

func TestFastParseIntNegativeRange(t *testing.T) {
	for _, in := range []string{
		"-92233720368547758080", "-92233720368547758080000", "-9223372036854775809",
	} {
		if v, err := internal.FastParseInt([]byte(in)); err == nil {
			t.Fatalf("FastParseInt(%q) = (%v, nil), want ErrRange", in, v)
		}
	}
	// The exact boundary still parses.
	if v, err := internal.FastParseInt([]byte("-9223372036854775808")); err != nil || v != -9223372036854775808 {
		t.Fatalf("FastParseInt MinInt64 = (%v, %v), want exact boundary", v, err)
	}
}

// ---------------------------------------------------------------------------
// M4: MergeMany reported the failing document with a 0-based index in the fold while the
// required-fields precheck used 1-based — same document, two different indices.
// ---------------------------------------------------------------------------

func TestMergeManyFailingIndexOneBased(t *testing.T) {
	_, err := MergeMany([]string{`{"a":1}`, `[1,2]`})
	if err == nil {
		t.Fatal("non-object second document accepted")
	}
	if !strings.Contains(err.Error(), "index 2") {
		t.Fatalf("fold error index = %v, want index 2 (1-based)", err)
	}
}

// ---------------------------------------------------------------------------
// M8: a planted shared-DAG value multiplied fan-out dispatches exponentially at legal
// depth; the per-operation dispatch budget bounds the blast with a bounded error.
// ---------------------------------------------------------------------------

func TestSetFromParsedSharedDAGFanOutBounded(t *testing.T) {
	// An ARRAY DAG: every level is [child, child] sharing one subtree — a wildcard fan-out
	// over it dispatches 2^k slot paths at fully legal depth. Read and write fan-outs both
	// charge the dispatch budget; the budget must abort the blast with its own error
	// (deterministic — race-detector timing only stretches the wall clock, never the verdict).
	tests := []struct {
		name  string
		depth int // 2^depth slot paths a naive walk would enumerate
		op    func(t *testing.T, p *Processor, planted *ParsedJSON) error
	}{
		{
			name:  "read fan-out bounded",
			depth: 34,
			op: func(t *testing.T, p *Processor, planted *ParsedJSON) error {
				_, err := GetFromParsed(planted, "a.b"+strings.Repeat("[*]", 34))
				return err
			},
		},
		{
			name:  "write fan-out bounded",
			depth: 26,
			op: func(t *testing.T, p *Processor, planted *ParsedJSON) error {
				_, err := p.SetFromParsed(planted, "a.b"+strings.Repeat("[*]", 26), 1)
				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := New(DefaultConfig())
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			pj, err := PreParse(`{}`)
			if err != nil {
				t.Fatal(err)
			}
			defer pj.Release()

			var arrDAG any = []any{1}
			for range tt.depth {
				arrDAG = []any{arrDAG, arrDAG}
			}
			planted, err := p.SetFromParsed(pj, "a.b", arrDAG)
			if err != nil {
				t.Fatalf("shared DAG plant rejected: %v", err)
			}
			defer planted.Release()

			start := time.Now()
			err = tt.op(t, p, planted)
			elapsed := time.Since(start)
			// Deterministic verdict (budget error), generous hang-guard: race mode runs the
			// same trip ~3x slower in wall-clock — the bound catches a true hang.
			if elapsed > 120*time.Second {
				t.Fatalf("fan-out blast not bounded: %v elapsed", elapsed)
			}
			if err == nil || !strings.Contains(err.Error(), "distributed dispatch exceeds maximum count") {
				t.Fatalf("fan-out blast err = %v, want the dispatch-budget error", err)
			}
			t.Logf("%s fan-out (2^%d paths) budget-tripped in %v", tt.name, tt.depth, elapsed)
		})
	}
}

// Legitimate fan-outs stay well under the dispatch budget and behave as before.
func TestFanOutLegitSlotsUnaffected(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	out, err := p.Set(`{"arr":[{"v":1},{"v":2},{"v":3}]}`, "arr[*].v", 9)
	if err != nil {
		t.Fatalf("legit fan-out failed: %v", err)
	}
	if strings.Count(out, `"v":9`) != 3 {
		t.Fatalf("legit fan-out result wrong: %s", out)
	}
}
