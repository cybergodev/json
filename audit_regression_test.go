package json_test

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	json "github.com/cybergodev/json"

	"github.com/cybergodev/json/internal"
)

// Regression tests for the AD-002 audit fixes (P0/P1 batches). Each test pins the defect
// fixed in the corresponding changes.log entry; keep them green alongside the existing
// suites.

// ---------------------------------------------------------------------------
// C1: null element + interface element type panicked in reflect.Value.Set and the typed
// getter's recover net silently degraded the WHOLE result to the default value.
// ---------------------------------------------------------------------------

type auditNullSlice []any

func TestGetTypedNullElementInterfaceSlice(t *testing.T) {
	p, err := json.New(json.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	got := json.GetTyped[auditNullSlice](`{"a":[1,null]}`, "a")
	if len(got) != 2 || got[0] != float64(1) || got[1] != nil {
		t.Fatalf("named []any with null element = %#v, want [1 <nil>]", got)
	}
}

// ---------------------------------------------------------------------------
// C2: null value + interface element type deleted the key (SetMapIndex with the zero Value).
// ---------------------------------------------------------------------------

type auditNullMap map[string]any

func TestGetTypedNullValueNamedMap(t *testing.T) {
	p, err := json.New(json.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	got := json.GetTyped[auditNullMap](`{"cfg":{"x":null,"y":2}}`, "cfg")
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
	for i := 0; i < depth; i++ {
		n = map[string]any{"x": n, "y": n}
	}
	return n
}

func TestSetFromParsedSharedDAGTerminates(t *testing.T) {
	p, err := json.New(json.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	pj, err := json.PreParse(`{}`)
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
	p, err := json.New(json.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	pj, err := json.PreParse(`{}`)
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
	if !errors.Is(err, json.ErrDepthLimit) {
		t.Fatalf("cycle err = %v, want ErrDepthLimit", err)
	}
}

// ---------------------------------------------------------------------------
// C4: a non-finite schema bound (±Inf/NaN accepted by SchemaConfig) nil-panicked inside
// compareBigIntToFloat and aborted the whole validation as an internal error.
// ---------------------------------------------------------------------------

func TestValidateSchemaNonFiniteBoundNoPanic(t *testing.T) {
	p, err := json.New(json.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	inf := math.Inf(1)
	schema := json.NewSchema(json.SchemaConfig{Type: "number", Minimum: &inf})
	// The ≥2^53 literal routes through the exact big.Int comparison (PreserveNumbers).
	violations, err := p.ValidateSchema(`9007199254740993`, schema, json.Config{PreserveNumbers: true})
	if err != nil {
		t.Fatalf("non-finite bound must not abort validation: %v", err)
	}
	if len(violations) == 0 {
		t.Fatal("Minimum=+Inf must violate every finite value")
	}

	nan := math.NaN()
	schema = json.NewSchema(json.SchemaConfig{Type: "number", Maximum: &nan})
	if _, err := p.ValidateSchema(`9007199254740993`, schema, json.Config{PreserveNumbers: true}); err != nil {
		t.Fatalf("NaN bound must not abort validation: %v", err)
	}
}

// ---------------------------------------------------------------------------
// C5: a per-call allowlist whose entries ALL normalize away silently disabled the
// restriction when the processor had no list (fail-open).
// ---------------------------------------------------------------------------

func TestPerCallAllowlistAllJunkFailsClosed(t *testing.T) {
	p, err := json.New(json.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	path := filepath.Join(t.TempDir(), "data.json")
	if err := os.WriteFile(path, []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := p.LoadFromFile(path, json.Config{AllowedFileDirs: []string{""}}); err == nil {
		t.Fatal("all-junk per-call allowlist silently disabled the restriction")
	}
}

// ---------------------------------------------------------------------------
// M1: Decoder.Token counted the lead byte of every multi-byte rune twice, drifting
// InputOffset and every subsequent SyntaxError.Offset by +1 per rune.
// ---------------------------------------------------------------------------

func TestTokenOffsetMultibyteString(t *testing.T) {
	dec := json.NewDecoder(strings.NewReader(`"中"`))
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
	_, err := json.MergeMany([]string{`{"a":1}`, `[1,2]`})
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
	p, err := json.New(json.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	pj, err := json.PreParse(`{}`)
	if err != nil {
		t.Fatal(err)
	}
	defer pj.Release()

	// An ARRAY DAG: every level is [child, child] sharing one subtree — a wildcard fan-out
	// over it dispatches 2^k slot paths at fully legal depth.
	var arrDAG any = []any{1}
	for i := 0; i < 34; i++ {
		arrDAG = []any{arrDAG, arrDAG}
	}
	planted, err := p.SetFromParsed(pj, "a.b", arrDAG)
	if err != nil {
		t.Fatalf("shared DAG plant rejected: %v", err)
	}
	defer planted.Release()

	start := time.Now()
	// A wildcard chain over the shared-array DAG would walk 2^34 dispatch paths; the
	// dispatch budget must abort it with its own error (deterministic — race-detector
	// timing only stretches the wall clock, never changes the verdict).
	_, err = json.GetFromParsed(planted, "a.b"+strings.Repeat("[*]", 34))
	elapsed := time.Since(start)
	if elapsed > 120*time.Second {
		t.Fatalf("fan-out blast not bounded: %v elapsed", elapsed)
	}
	if err == nil || !strings.Contains(err.Error(), "distributed dispatch exceeds maximum count") {
		t.Fatalf("fan-out blast err = %v, want the dispatch-budget error", err)
	}
}

// Legitimate fan-outs stay well under the dispatch budget and behave as before.
func TestFanOutLegitSlotsUnaffected(t *testing.T) {
	p, err := json.New(json.DefaultConfig())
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

// Write fan-outs charge the dispatch budget too: a wildcard Set chain over a depth-26
// shared-array DAG would dispatch 2^26 slot paths — charged, the budget trips; uncharged,
// the walk would run past the elapsed bound below (or hang). The surfaced error may be an
// aggregated sibling error rather than the budget text, so this pins the BOUND, not the
// message (read-path budget tripping is pinned by TestSetFromParsedSharedDAGFanOutBounded).
func TestSetFromParsedSharedDAGFanOutWriteBounded(t *testing.T) {
	p, err := json.New(json.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	pj, err := json.PreParse(`{}`)
	if err != nil {
		t.Fatal(err)
	}
	defer pj.Release()

	var arrDAG any = []any{1}
	for i := 0; i < 26; i++ {
		arrDAG = []any{arrDAG, arrDAG}
	}
	planted, err := p.SetFromParsed(pj, "a.b", arrDAG)
	if err != nil {
		t.Fatalf("shared DAG plant rejected: %v", err)
	}
	defer planted.Release()

	start := time.Now()
	_, err = p.SetFromParsed(planted, "a.b"+strings.Repeat("[*]", 26), 1)
	elapsed := time.Since(start)
	// Deterministic verdict (budget error), generous hang-guard (race mode runs the same
	// trip ~3x slower in wall-clock — the bound catches a true hang, not the detector).
	if elapsed > 120*time.Second {
		t.Fatalf("write fan-out blast not bounded: %v elapsed", elapsed)
	}
	if err == nil || !strings.Contains(err.Error(), "distributed dispatch exceeds maximum count") {
		t.Fatalf("write fan-out blast err = %v, want the dispatch-budget error", err)
	}
	t.Logf("write fan-out (2^26 paths) budget-tripped in %v", elapsed)
}
