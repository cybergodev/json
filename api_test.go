package json

import (
	"bytes"
	"context"
	stdjson "encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cybergodev/json/internal"
)

// ============================================================================
// [D-005] Phase 1 — API Unification: package-level cfg passthrough
//
// These tests lock in the Phase 1 change: Marshal / Unmarshal / MarshalIndent / Valid /
// CompareJSON now accept an optional trailing Config, making the package-level API a true mirror
// of the Processor API.
//
// Two invariants are guarded:
// 1. Backward compatibility — calling without cfg behaves exactly
// as before (drop-in encoding/json compatible).
// 2. Mirror — package Foo(v, cfg) produces the same result as p.Foo(v, cfg).
//
// Notes on test data:
// - Byte-equality with encoding/json uses structs, not maps. Both libraries
// encode structs in field-declaration order, so the comparison is stable.
// Map key order is NOT guaranteed byte-identical (this library defaults
// SortKeys=false; encoding/json sorts), so maps are only compared by value.
// - stdjson aliases encoding/json to avoid shadowing the package's own name.
//
// the 52 standalone TestUnify_* functions were folded
// into the table-driven families below (rows are named after their source
// tests; assertion bodies are unchanged):
//
//	TestUnify_NoConfig_StdlibParity   <- *_NoConfig_MatchesStdlib / *_BehaviorUnchanged
//	 (Marshal, Unmarshal, MarshalIndent, Valid, CompareJSON)
//	TestUnify_PerCallConfig_Effect    <- *_WithConfig_AppliesCfg / *_Succeeds / *_AcceptsCfg
//	 (Marshal, Unmarshal, MarshalIndent, Valid)
//	TestUnify_PackageMirrorsProcessor   <- *_MethodMirror / *_Mirror / *_Family_ProcessorPerCallCfg
//	 / *_ReplacesWithConfig / _WithConfig_AgreesWithNoConfig / _MirrorsProcessor
//	TestUnify_PerCallCfg_Enforced    <- *_EnforcesPerCallCfg / _PackageForwardsCfg / _PerCallCfg
//	 (Valid, Get, Parse, Set, ForeachWithError, StreamJSONL)
//	TestUnify_NoCfg_IndependentOfProcessorCfg <- _NoCfg_Path_UnaffectedByProcessorConfig
//	 / _CompactString_RemovesWhitespace
//	 / _Compact_BufferVsString_Distinct / _Encode_Canonical
//	TestUnify_Foreach_Family     <- _PackageForwardsCfg / _FamilyAcceptsCfg
//	TestUnify_JSONL_Family      <- _StreamJSONL_NoCfg_BehaviorUnchanged
//	 / _CollectJSONL_AcceptsCfgAndMirrors
//	 / _ToJSONL_EmptyData_NoProcessorInteraction / _StreamJSONLChunked_PerCallCfgEffect
//	TestJSONLFamilyCfgParity     <- _JSONL_Family_ProcessorPerCallCfg
//	 + _JSONL_FamilyAcceptsCfg (every JSONL wrapper × both API layers; round 2)
//	TestUnify_D006_BakedConfigWins    <- _D006_* (MergeJSON, Encode, ProcessBatch, SetMultiple)
//	TestUnify_D007_CfgOverridesBaked   <- _D007_* (MergeMode, MaxBatchSize, EncodePretty)
//	TestUnify_Mirror_Composites    <- _GetTypedWithProcessor_Mirror
//	 / _StreamLinesIntoWithProcessor_Mirror / _StreamLinesIntoWithProcessor_NoCfg_UsesBakedConfig
//	 / _PreParseAndCompiledPath_Mirror
// ============================================================================

// unifyUser is a struct with deterministic field order in both libraries.
type unifyUser struct {
	Name   string `json:"name"`
	Age    int    `json:"age"`
	Active bool   `json:"active"`
}

// TestUnify_NoConfig_StdlibParity locks invariant 1: calling without cfg keeps
// the drop-in encoding/json-compatible behavior (and CompareJSON's 1-vs-1.0
// numeric equality), byte-for-byte where the layout is deterministic.
func TestUnify_NoConfig_StdlibParity(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "Marshal_NoConfig_MatchesStdlib",
			run: func(t *testing.T) {
				v := unifyUser{Name: "Alice", Age: 30, Active: true}
				want, err := stdjson.Marshal(v)
				if err != nil {
					t.Fatalf("stdlib Marshal: %v", err)
				}
				got, err := Marshal(v) // no cfg — must remain drop-in compatible
				if err != nil {
					t.Fatalf("Marshal: %v", err)
				}
				if !bytes.Equal(got, want) {
					t.Errorf("Marshal(v) without cfg drifted from encoding/json:\n got=%s\nwant=%s", got, want)
				}
			},
		},
		{
			name: "Unmarshal_NoConfig_BehaviorUnchanged",
			run: func(t *testing.T) {
				src := `{"name":"Alice","age":30}`
				var std, ours map[string]any
				if err := stdjson.Unmarshal([]byte(src), &std); err != nil {
					t.Fatalf("stdlib Unmarshal: %v", err)
				}
				if err := Unmarshal([]byte(src), &ours); err != nil {
					t.Fatalf("Unmarshal: %v", err)
				}
				if ours["name"] != std["name"] || ours["age"] != std["age"] {
					t.Errorf("Unmarshal without cfg diverged: got=%v want=%v", ours, std)
				}
			},
		},
		{
			name: "MarshalIndent_NoConfig_MatchesStdlib",
			run: func(t *testing.T) {
				v := unifyUser{Name: "Alice", Age: 30, Active: true}
				want, err := stdjson.MarshalIndent(v, "", "  ")
				if err != nil {
					t.Fatalf("stdlib MarshalIndent: %v", err)
				}
				got, err := MarshalIndent(v, "", "  ")
				if err != nil {
					t.Fatalf("MarshalIndent: %v", err)
				}
				if !bytes.Equal(got, want) {
					t.Errorf("MarshalIndent without cfg drifted:\n got=%s\nwant=%s", got, want)
				}
			},
		},
		{
			name: "Valid_NoConfig_BehaviorUnchanged",
			run: func(t *testing.T) {
				if !Valid([]byte(`{"a":1}`)) {
					t.Error("Valid should accept valid JSON")
				}
				if Valid([]byte(`{not json`)) {
					t.Error("Valid should reject invalid JSON")
				}
			},
		},
		{
			name: "CompareJSON_NoConfig_BehaviorUnchanged",
			run: func(t *testing.T) {
				eq, err := CompareJSON(`{"a":1}`, `{"a":1.0}`)
				if err != nil {
					t.Fatalf("CompareJSON: %v", err)
				}
				if !eq {
					t.Error("CompareJSON should treat 1 and 1.0 as equal")
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

// TestUnify_PerCallConfig_Effect locks invariant 2, phase 1 side: an optional
// trailing cfg is accepted and its encoding/validation options take effect.
func TestUnify_PerCallConfig_Effect(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "Marshal_WithConfig_AppliesCfg",
			run: func(t *testing.T) {
				v := unifyUser{Name: "Alice", Age: 30}

				compact, err := Marshal(v)
				if err != nil {
					t.Fatalf("Marshal: %v", err)
				}
				pretty, err := Marshal(v, PrettyConfig())
				if err != nil {
					t.Fatalf("Marshal(v, PrettyConfig()): %v", err)
				}
				if bytes.Equal(compact, pretty) {
					t.Errorf("cfg had no effect: compact==pretty (%s)", pretty)
				}
				if !bytes.Contains(pretty, []byte("\n")) {
					t.Errorf("PrettyConfig not honored: %s", pretty)
				}
			},
		},
		{
			name: "Unmarshal_WithConfig_Succeeds",
			run: func(t *testing.T) {
				src := `{"name":"Alice"}`
				var got map[string]any
				if err := Unmarshal([]byte(src), &got, DefaultConfig()); err != nil {
					t.Fatalf("Unmarshal with cfg: %v", err)
				}
				if got["name"] != "Alice" {
					t.Errorf("unexpected result: %v", got)
				}
			},
		},
		{
			name: "MarshalIndent_WithConfig_Succeeds",
			run: func(t *testing.T) {
				v := unifyUser{Name: "Alice"}
				got, err := MarshalIndent(v, "", "    ", DefaultConfig())
				if err != nil {
					t.Fatalf("MarshalIndent with cfg: %v", err)
				}
				if !bytes.Contains(got, []byte("    ")) {
					t.Errorf("indent not applied: %s", got)
				}
			},
		},
		{
			// TestUnify_Valid_WithConfig_AcceptsCfg confirms Valid accepts an optional Config
			// and collapses validation/parse errors to false (its bool return type cannot surface
			// them). Per-call options are honored: Processor.Valid resolves options from cfg
			// and validates input via validateInputForOptions, so a caller-supplied MaxJSONSize /
			// FullSecurityScan / etc. is enforced.
			name: "Valid_WithConfig_AcceptsCfg",
			run: func(t *testing.T) {
				if !Valid([]byte(`{"a":1}`), DefaultConfig()) {
					t.Error("Valid(valid, cfg) should be true")
				}
				if Valid([]byte(`{not json`), DefaultConfig()) {
					t.Error("Valid(invalid, cfg) should be false")
				}
				if !Valid([]byte(`{"a":1}`), SecurityConfig()) {
					t.Error("Valid(valid, SecurityConfig) should be true")
				}

				// A caller-supplied MaxJSONSize is enforced on the per-call
				// path: an input larger than the configured limit is rejected
				// even though it is valid JSON.
				small := DefaultConfig()
				small.MaxJSONSize = 2
				if Valid([]byte(`{"a":1}`), small) {
					t.Error("Valid should reject input exceeding cfg.MaxJSONSize")
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

// ============================================================================
// [D-006] follow-up — Processor method mirrors for CompareJSON / MergeJSON / MergeMany
//
// These three previously existed only at package level, leaving a symmetry gap in the mirror
// principle. The mirrors are verified for correctness and for parity with the package-level
// functions (json.Foo(args, cfg) == p.Foo(args, cfg)).
//
// Map outputs are compared by parsed value (reflect.DeepEqual), never by bytes:
// the library defaults SortKeys=false, so map key order is not byte-stable.
// ============================================================================

// TestUnify_PackageMirrorsProcessor guards json.Foo(args, cfg) ≡ p.Foo(args,
// cfg) one row per API pair. Map-valued outputs are compared by parsed value,
// never by bytes (see file header); row setups are self-contained.
func TestUnify_PackageMirrorsProcessor(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "Marshal_MirrorsProcessor",
			run: func(t *testing.T) {
				cfg := PrettyConfig()
				v := unifyUser{Name: "Alice", Age: 30, Active: true}

				pkgOut, err := Marshal(v, cfg)
				if err != nil {
					t.Fatalf("package Marshal: %v", err)
				}
				p, err := New()
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()
				procOut, err := p.Marshal(v, cfg)
				if err != nil {
					t.Fatalf("processor Marshal: %v", err)
				}
				if !bytes.Equal(pkgOut, procOut) {
					t.Errorf("package and processor Marshal diverged:\n pkg=%s\nproc=%s", pkgOut, procOut)
				}
			},
		},
		{
			name: "CompareJSON_WithConfig_AgreesWithNoConfig",
			run: func(t *testing.T) {
				a, b := `{"x":[1,2,3]}`, `{"x":[1,2,3]}`
				eqPlain, err := CompareJSON(a, b)
				if err != nil {
					t.Fatalf("CompareJSON plain: %v", err)
				}
				eqCfg, err := CompareJSON(a, b, DefaultConfig())
				if err != nil {
					t.Fatalf("CompareJSON with cfg: %v", err)
				}
				if eqPlain != eqCfg {
					t.Errorf("cfg changed CompareJSON result: plain=%v cfg=%v", eqPlain, eqCfg)
				}
			},
		},
		{
			name: "CompareJSON_MethodMirror",
			run: func(t *testing.T) {
				proc, err := New(DefaultConfig())
				if err != nil {
					t.Fatalf("New: %v", err)
				}

				// Single-key cases keep the symmetric marshal byte-stable (SortKeys=false).
				cases := []struct {
					name      string
					a, b      string
					wantEqual bool
				}{
					{"numeric precision", `{"a":1}`, `{"a":1.0}`, true},
					{"nested equal", `{"x":[1,2,3]}`, `{"x":[1,2,3]}`, true},
					{"differ value", `{"a":1}`, `{"a":2}`, false},
					{"differ key", `{"a":1}`, `{"b":1}`, false},
				}
				for _, tc := range cases {
					got, err := proc.CompareJSON(tc.a, tc.b)
					if err != nil {
						t.Errorf("%s: proc.CompareJSON error: %v", tc.name, err)
						continue
					}
					if got != tc.wantEqual {
						t.Errorf("%s: proc.CompareJSON = %v, want %v", tc.name, got, tc.wantEqual)
					}
					// Mirror parity: method result must equal the package-level result.
					pkgEq, err := CompareJSON(tc.a, tc.b, DefaultConfig())
					if err != nil {
						t.Errorf("%s: package CompareJSON error: %v", tc.name, err)
						continue
					}
					if got != pkgEq {
						t.Errorf("%s: mirror parity broken: method=%v package=%v", tc.name, got, pkgEq)
					}
				}
			},
		},
		{
			name: "MergeJSON_MethodMirror",
			run: func(t *testing.T) {
				proc, err := New(DefaultConfig())
				if err != nil {
					t.Fatalf("New: %v", err)
				}

				a := `{"a":1,"nested":{"x":1}}`
				b := `{"b":2,"nested":{"y":2}}`

				got, err := proc.MergeJSON(a, b)
				if err != nil {
					t.Fatalf("proc.MergeJSON: %v", err)
				}

				// Correctness: union deep-merge contains keys from both sides, nested merged.
				want := map[string]any{
					"a":      1.0,
					"b":      2.0,
					"nested": map[string]any{"x": 1.0, "y": 2.0},
				}
				if !reflect.DeepEqual(mustParseMap(t, got), want) {
					t.Errorf("proc.MergeJSON value mismatch:\n got =%v\n want=%v", mustParseMap(t, got), want)
				}

				// Mirror parity: method output equals the package-level output (by value).
				pkgGot, err := MergeJSON(a, b)
				if err != nil {
					t.Fatalf("package MergeJSON: %v", err)
				}
				if !reflect.DeepEqual(mustParseMap(t, got), mustParseMap(t, pkgGot)) {
					t.Errorf("MergeJSON mirror parity broken:\n method=%s\n pkg   =%s", got, pkgGot)
				}
			},
		},
		{
			name: "MergeMany_MethodMirror",
			run: func(t *testing.T) {
				proc, err := New(DefaultConfig())
				if err != nil {
					t.Fatalf("New: %v", err)
				}

				jsons := []string{`{"a":1}`, `{"b":2}`, `{"c":3}`}
				got, err := proc.MergeMany(jsons)
				if err != nil {
					t.Fatalf("proc.MergeMany: %v", err)
				}

				// Correctness: all keys folded in.
				want := map[string]any{"a": 1.0, "b": 2.0, "c": 3.0}
				if !reflect.DeepEqual(mustParseMap(t, got), want) {
					t.Errorf("proc.MergeMany value mismatch:\n got =%v\n want=%v", mustParseMap(t, got), want)
				}

				// Mirror parity with the package-level function.
				pkgGot, err := MergeMany(jsons)
				if err != nil {
					t.Fatalf("package MergeMany: %v", err)
				}
				if !reflect.DeepEqual(mustParseMap(t, got), mustParseMap(t, pkgGot)) {
					t.Errorf("MergeMany mirror parity broken:\n method=%s\n pkg   =%s", got, pkgGot)
				}

				// Contract parity: fewer than 2 inputs errors on the method too.
				if _, err := proc.MergeMany([]string{`{"a":1}`}); err == nil {
					t.Error("proc.MergeMany(<2) should error, matching the package contract")
				}
			},
		},
		{
			name: "StreamJSONL_Mirror",
			run: func(t *testing.T) {
				data := "// c\n" + `{"n":1}` + "\n" + `{"n":2}` + "\n"
				cfg := DefaultConfig()
				cfg.JSONLSkipComments = true

				pkg := collectUnifyStream(t, func(fn func(lineNum int, item *IterableValue) error) error {
					return StreamJSONL(strings.NewReader(data), fn, cfg)
				})

				p, err := New()
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()
				proc := collectUnifyStream(t, func(fn func(lineNum int, item *IterableValue) error) error {
					return p.StreamJSONL(strings.NewReader(data), fn, cfg)
				})

				if !reflect.DeepEqual(pkg, proc) {
					t.Errorf("package and processor StreamJSONL diverged:\n pkg=%v\nproc=%v", pkg, proc)
				}
				// Line 1 is the skipped comment; numbering keeps counting skipped lines.
				want := []unifyLine{{line: 2, n: 1}, {line: 3, n: 2}}
				if !reflect.DeepEqual(pkg, want) {
					t.Errorf("StreamJSONL result = %v, want %v", pkg, want)
				}
			},
		},
		{
			// Merged from the former CompactString_MirrorsProcessor + CompactString_Mirror rows
			// (round 2). Guards both the cfg'd mirror json.CompactString(s, cfg) ≡
			// p.Compact(s, cfg) and the D-005 Phase 2 alias json.CompactString(s) ≡
			// p.CompactString(s) ≡ p.Compact(s). Byte-compare is safe here: the input
			// is a single-key object, so the compacted output has deterministic token order
			// (compaction strips whitespace, it does not re-order keys — unlike re-encoding
			// a multi-key map).
			name: "CompactString_Mirror",
			run: func(t *testing.T) {
				src := "{\n  \"name\": \"Alice\"\n}\n"
				cfg := DefaultConfig()
				cfg.PreserveNumbers = true

				// cfg'd mirror: package vs processor.
				pkgCfg, err := CompactString(src, cfg)
				if err != nil {
					t.Fatalf("package CompactString(cfg): %v", err)
				}
				p, err := New()
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()
				procCfg, err := p.Compact(src, cfg)
				if err != nil {
					t.Fatalf("processor Compact(cfg): %v", err)
				}
				if pkgCfg != procCfg {
					t.Errorf("cfg'd CompactString mirror diverged:\n pkg=%s\nproc=%s", pkgCfg, procCfg)
				}

				// No-cfg alias chain across all three surfaces.
				pkg, err := CompactString(src)
				if err != nil {
					t.Fatalf("CompactString: %v", err)
				}
				alias, err := p.CompactString(src)
				if err != nil {
					t.Fatalf("p.CompactString: %v", err)
				}
				underlying, err := p.Compact(src)
				if err != nil {
					t.Fatalf("p.Compact: %v", err)
				}

				if pkg != alias || alias != underlying {
					t.Errorf("CompactString mirror diverged:\n pkg=%s\nalias=%s\nunder=%s", pkg, alias, underlying)
				}
				if pkg != `{"name":"Alice"}` {
					t.Errorf("CompactString = %q, want {\"name\":\"Alice\"}", pkg)
				}
			},
		},
		{
			// Guards json.ToJSONL(data, cfg) ≡ p.ToJSONL(data, cfg), the string
			// mirror, and that the no-cfg method call uses the baked config.
			name: "ToJSONL_Mirror",
			run: func(t *testing.T) {
				data := []any{map[string]any{"url": "<script>"}}

				cfg := DefaultConfig()
				cfg.EscapeHTML = false

				pkgBytes, err := ToJSONL(data, cfg)
				if err != nil {
					t.Fatalf("ToJSONL: %v", err)
				}

				p, err := New()
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()
				procBytes, err := p.ToJSONL(data, cfg)
				if err != nil {
					t.Fatalf("p.ToJSONL: %v", err)
				}
				procStr, err := p.ToJSONLString(data, cfg)
				if err != nil {
					t.Fatalf("p.ToJSONLString: %v", err)
				}

				if !bytes.Equal(pkgBytes, procBytes) {
					t.Errorf("ToJSONL mirror diverged:\n pkg=%s\nproc=%s", pkgBytes, procBytes)
				}
				if string(procBytes) != procStr {
					t.Errorf("p.ToJSONLString = %q, want %q", procStr, procBytes)
				}
				if !strings.Contains(procStr, "<script>") {
					t.Errorf("EscapeHTML=false not honored: %q", procStr)
				}

				// No-cfg method call uses the processor's baked config.
				baked, err := New(cfg)
				if err != nil {
					t.Fatalf("New(cfg): %v", err)
				}
				defer baked.Close()
				bakedOut, err := baked.ToJSONLString(data)
				if err != nil {
					t.Fatalf("baked.ToJSONLString: %v", err)
				}
				if bakedOut != procStr {
					t.Errorf("baked config not honored: %q != %q", bakedOut, procStr)
				}
			},
		},
		{
			// Guards json.ParseJSONL(data, cfg) ≡ p.ParseJSONL(data, cfg).
			name: "ParseJSONL_Mirror",
			run: func(t *testing.T) {
				data := []byte("// c\n" + `{"n":1}` + "\n")
				skip := DefaultConfig()
				skip.JSONLSkipComments = true

				pkg, err := ParseJSONL(data, skip)
				if err != nil {
					t.Fatalf("ParseJSONL: %v", err)
				}

				p, err := New()
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()
				proc, err := p.ParseJSONL(data, skip)
				if err != nil {
					t.Fatalf("p.ParseJSONL: %v", err)
				}

				if !reflect.DeepEqual(pkg, proc) {
					t.Errorf("ParseJSONL mirror diverged:\n pkg=%v\nproc=%v", pkg, proc)
				}
				if len(proc) != 1 {
					t.Errorf("p.ParseJSONL len = %d, want 1", len(proc))
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

// ============================================================================
// [D-005] Phase 2 — per-call Config is now actually enforced
//
// Phase 1 made package-level functions ACCEPT cfg; Phase 2 closes the gap that cfg was silently
// ignored for security limits. validateInput previously used the processor's baked-in config;
// validateInputForOptions now honors a caller-supplied cfg
// across Get/Set/Delete/Valid/Parse/GetMultiple/ SetMultiple/Prettify/Compact/ValidateSchema/PreParse/WarmupCache.
//
// These tests assert the enforcement end-to-end via the package-level API,
// using MaxNestingDepthSecurity as the signal (its valid range [10,200] allows
// a small per-call limit that a deeply nested payload exceeds). The no-cfg
// path must keep accepting the same payload (default limit 200).
// ============================================================================

// nestedJSON builds a valid JSON object nested `depth` levels deep:
// {"a":{"a":...{"a":1}...}}. depth=50 is well under the default limit (200)
// but exceeds a per-call limit of 15.
func nestedJSON(depth int) string {
	return strings.Repeat(`{"a":`, depth) + `1` + strings.Repeat(`}`, depth)
}

// perCallNestingCfg returns a Config whose nesting limit (15) a 50-deep
// document exceeds but which survives Validate's clamp (min 10, max 200).
func perCallNestingCfg() Config {
	cfg := DefaultConfig()
	cfg.MaxNestingDepthSecurity = 15
	return cfg
}

// TestUnify_PerCallCfg_Enforced asserts Phase 2 enforcement end-to-end via the package-level API
// (MaxNestingDepthSecurity as the signal): the no-cfg path accepts a 50-deep payload,
// the per-call cfg{nesting:15} rejects it.
func TestUnify_PerCallCfg_Enforced(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "Valid_EnforcesPerCallCfg",
			run: func(t *testing.T) {
				nested := nestedJSON(50) // depth 50, valid under the default limit (200)

				// No cfg: default processor accepts it.
				if !Valid([]byte(nested)) {
					t.Error("Valid without cfg should accept 50-deep JSON (default limit 200)")
				}
				// Per-call cfg with a 15-deep limit must reject the 50-deep payload.
				if Valid([]byte(nested), perCallNestingCfg()) {
					t.Error("Valid(nested, cfg{nesting:15}) should reject 50-deep JSON; per-call cfg was not enforced")
				}
			},
		},
		{
			name: "Get_EnforcesPerCallCfg",
			run: func(t *testing.T) {
				nested := nestedJSON(50)

				// No cfg: Get succeeds (validateOperationInput uses processor default).
				if _, err := Get(nested, "a"); err != nil {
					t.Errorf("Get without cfg should accept 50-deep JSON: %v", err)
				}
				// Per-call cfg: the 50-deep payload is rejected before navigation.
				// This exercises the prepareOperation -> validateOperationInput path
				// shared by Get/Set/Delete.
				if _, err := Get(nested, "a", perCallNestingCfg()); err == nil {
					t.Error("Get(nested, \"a\", cfg{nesting:15}) should reject; per-call cfg was not enforced")
				}
			},
		},
		{
			name: "Parse_EnforcesPerCallCfg",
			run: func(t *testing.T) {
				nested := nestedJSON(50)
				var v any

				// No cfg fast path: parses fine.
				if err := Parse(nested, &v); err != nil {
					t.Errorf("Parse without cfg should accept 50-deep JSON: %v", err)
				}
				// Per-call cfg slow path: rejected before parsing.
				if err := Parse(nested, &v, perCallNestingCfg()); err == nil {
					t.Error("Parse(nested, &v, cfg{nesting:15}) should reject; per-call cfg was not enforced")
				}
			},
		},
		{
			name: "Set_EnforcesPerCallCfg",
			run: func(t *testing.T) {
				nested := nestedJSON(50)

				// No cfg: Set succeeds.
				if _, err := Set(nested, "a", 2); err != nil {
					t.Errorf("Set without cfg should accept 50-deep JSON: %v", err)
				}
				// Per-call cfg: rejected.
				if _, err := Set(nested, "a", 2, perCallNestingCfg()); err == nil {
					t.Error("Set(nested, \"a\", 2, cfg{nesting:15}) should reject; per-call cfg was not enforced")
				}
			},
		},
		{
			name: "ForeachWithError_EnforcesPerCallCfg",
			run: func(t *testing.T) {
				nested := nestedJSON(50) // 50-deep, valid under default limit (200)

				// Method, no cfg: default processor accepts 50-deep.
				p, err := New()
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()
				if err := p.ForeachWithError(nested, ".", func(key any, item *IterableValue) error { return nil }); err != nil {
					t.Errorf("p.ForeachWithError without cfg should accept 50-deep JSON: %v", err)
				}
				// Method, per-call cfg (limit 15): rejected before iteration.
				if err := p.ForeachWithError(nested, ".", func(key any, item *IterableValue) error { return nil }, perCallNestingCfg()); err == nil {
					t.Error("p.ForeachWithError(nested, cfg{nesting:15}) should reject; per-call cfg was not enforced")
				}
			},
		},
		{
			name: "StreamJSONL_EnforcesPerCallCfg",
			run: func(t *testing.T) {
				// One 50-deep line: accepted by the default processor (limit 200).
				nested := nestedJSON(50)
				stream := nested + "\n"

				if err := StreamJSONL(strings.NewReader(stream), func(lineNum int, item *IterableValue) error { return nil }); err != nil {
					t.Errorf("StreamJSONL without cfg should accept 50-deep line: %v", err)
				}
				// Same stream with a per-call cfg (nesting 15): the config-cached processor
				// rejects the line — confirming cfg flows into processor selection.
				if err := StreamJSONL(strings.NewReader(stream), func(lineNum int, item *IterableValue) error { return nil }, perCallNestingCfg()); err == nil {
					t.Error("StreamJSONL(nested, cfg{nesting:15}) should reject; per-call cfg was not enforced")
				}
			},
		},
		{
			// Per-call Config semantics on the Processor side: no cfg → baked
			// config (unchanged behavior); supplied cfg → validated replace,
			// not merge.
			name: "StreamJSONL_PerCallCfg",
			run: func(t *testing.T) {
				data := "// comment\n" + `{"n":1}` + "\n"

				skip := DefaultConfig()
				skip.JSONLSkipComments = true

				p, err := New()
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()

				// No cfg: baked default config rejects the comment line.
				if err := p.StreamJSONL(strings.NewReader(data), func(_ int, _ *IterableValue) error { return nil }); err == nil {
					t.Errorf("default config accepted a comment line; want parse error")
				}

				// Per-call cfg enables comment skipping on the same processor.
				count := 0
				if err := p.StreamJSONL(strings.NewReader(data), func(_ int, item *IterableValue) error {
					count++
					if item.GetInt("n") != 1 {
						t.Errorf("n = %d, want 1", item.GetInt("n"))
					}
					return nil
				}, skip); err != nil {
					t.Errorf("per-call JSONLSkipComments: %v", err)
				}
				if count != 1 {
					t.Errorf("callback ran %d times, want 1", count)
				}

				// A per-call cfg REPLACES the baked config — a processor baked
				// with JSONLSkipComments still rejects the line when the per-call cfg
				// leaves it off.
				baked, err := New(skip)
				if err != nil {
					t.Fatalf("New(skip): %v", err)
				}
				defer baked.Close()
				plain := DefaultConfig()
				if err := baked.StreamJSONL(strings.NewReader(data), func(_ int, _ *IterableValue) error { return nil }, plain); err == nil {
					t.Errorf("per-call cfg failed to replace baked JSONLSkipComments")
				}
				// ...and the no-cfg call on the same processor still uses the baked value.
				if err := baked.StreamJSONL(strings.NewReader(data), func(_ int, _ *IterableValue) error { return nil }); err != nil {
					t.Errorf("baked JSONLSkipComments not honored on no-cfg call: %v", err)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

// ============================================================================
// [D-005] Phase 3 — Compact naming divergence resolved
//
// Phase 3 closes the one place the mirror principle was broken: package-level Compact (buffer
// form, encoding/json-compatible) and Processor.Compact (string form) shared a name but differed
// in signature AND behavior — json.Compact was the mirror of p.CompactBuffer, while p.Compact had
// no package-level mirror.
//
// Fix (additive): CompactString is introduced as the package-level mirror of Processor.Compact
// (json.CompactString(s) ↔ p.Compact(s)), symmetric with Prettify mirroring p.Prettify.
// json.Compact(dst, src) still mirrors p.CompactBuffer. No existing symbol changed.
// ============================================================================

// TestUnify_NoCfg_IndependentOfProcessorCfg locks the no-cfg path's independence: a processor's
// own baked limits still apply on method calls without cfg, the deprecated Encode alias stays
// byte-identical to its replacement on both layers, and the Compact buffer/string split coexists
// under the resolved naming.
func TestUnify_NoCfg_IndependentOfProcessorCfg(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "NoCfg_Path_UnaffectedByProcessorConfig",
			run: func(t *testing.T) {
				// A processor built with a tight nesting limit must STILL
				// enforce it when its methods are called WITHOUT a per-call cfg
				// (the fix must not loosen a SecurityConfig processor's own
				// limits). 50-deep exceeds 15.
				p, err := New(perCallNestingCfg())
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()
				if _, err := p.Get(nestedJSON(50), "a"); err == nil {
					t.Error("SecurityConfig processor should reject 50-deep JSON on no-cfg Get (its own limit is 15)")
				}
			},
		},
		{
			name: "CompactString_RemovesWhitespace",
			run: func(t *testing.T) {
				in := "{\n\t\"name\": \"Alice\",\n\t\"age\": 30\n}"
				got, err := CompactString(in)
				if err != nil {
					t.Fatalf("CompactString: %v", err)
				}
				// Compact form must contain no insignificant whitespace. Map
				// key order is NOT byte-stable (see file header), so verify
				// compactness by whitespace absence and equivalence by parsed
				// value — not by exact bytes.
				if strings.ContainsAny(got, "\n\t") {
					t.Errorf("CompactString left whitespace in output: %q", got)
				}
				var gotVal, wantVal any
				if err := stdjson.Unmarshal([]byte(got), &gotVal); err != nil {
					t.Fatalf("CompactString output is not valid JSON: %v", err)
				}
				if err := stdjson.Unmarshal([]byte(`{"name":"Alice","age":30}`), &wantVal); err != nil {
					t.Fatalf("expected value is not valid JSON: %v", err)
				}
				if !reflect.DeepEqual(gotVal, wantVal) {
					t.Errorf("CompactString value mismatch: got %q", got)
				}
			},
		},
		{
			// TestUnify_Compact_BufferVsString_Distinct locks in that the buffer form
			// (json.Compact, mirror of p.CompactBuffer) and the string form (json.CompactString,
			// mirror of p.Compact) coexist without colliding — the original divergence
			// is resolved by naming, not by repurposing either symbol.
			name: "Compact_BufferVsString_Distinct",
			run: func(t *testing.T) {
				src := []byte(`{ "a": 1 }`)

				// Buffer form (encoding/json-compatible).
				var buf bytes.Buffer
				if err := Compact(&buf, src); err != nil {
					t.Fatalf("Compact(buffer): %v", err)
				}

				// String form.
				s, err := CompactString(string(src))
				if err != nil {
					t.Fatalf("CompactString: %v", err)
				}
				if buf.String() != s {
					t.Errorf("buffer and string compact forms disagree: buf=%q str=%q", buf.String(), s)
				}
			},
		},
		{
			// TestUnify_Encode_Canonical locks decision D1: the package-level Encode and the
			// Processor method stay byte-identical.
			name: "Encode_Canonical",
			run: func(t *testing.T) {
				v := unifyUser{Name: "Alice", Age: 30, Active: true}

				pkgCanon, err := Encode(v, PrettyConfig())
				if err != nil {
					t.Fatalf("Encode: %v", err)
				}

				p, err := New()
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()
				procCanon, err := p.Encode(v, PrettyConfig())
				if err != nil {
					t.Fatalf("p.Encode: %v", err)
				}

				if pkgCanon != procCanon {
					t.Errorf("encode forms diverged:\n pkg=%s\nproc=%s", pkgCanon, procCanon)
				}

				// No-cfg Encode stays the compact default.
				compact, err := Encode(v)
				if err != nil {
					t.Fatalf("Encode (no cfg): %v", err)
				}
				if compact == pkgCanon || !strings.Contains(compact, `"Name":"Alice"`) && !strings.Contains(compact, `"name":"Alice"`) {
					t.Errorf("no-cfg Encode output unexpected: %s", compact)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

// ============================================================================
// [D-005] Phase 4 — iterate family cfg unified
//
// Before Phase 4 the iterate family was split: 5 package-level functions
// (Foreach, ForeachWithPath, ForeachWithPathAndControl, ForeachReturn,
// ForeachNested) accepted cfg, but 3 (ForeachWithError, ForeachNestedWithError,
// ForeachWithPathAndIterator) did not, and none of the *methods* took per-call
// cfg. Phase 4 adds a trailing cfg ...Config to all 8 Processor methods (threaded
// to the internal Get) and to the 3 missing package wrappers, making both layers
// uniform. cfg flows to Get, so per-call security limits apply (Phase 2 semantics).
// ============================================================================

// TestUnify_Foreach_Family guards the iterate family: the package wrapper forwards cfg, every
// formerly-cfg-less wrapper accepts cfg without changing no-cfg behavior, and the *WithError
// replacements surface failures the deprecated void forms cannot (decision D2).
func TestUnify_Foreach_Family(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "ForeachWithError_PackageForwardsCfg",
			run: func(t *testing.T) {
				nested := nestedJSON(50)

				// Package-level, no cfg: accepts.
				if err := ForeachWithError(nested, ".", func(key any, item *IterableValue) error { return nil }); err != nil {
					t.Errorf("package ForeachWithError without cfg should accept 50-deep JSON: %v", err)
				}
				// Package-level, per-call cfg (limit 15): rejected — confirms the wrapper
				// forwards cfg into the method (and thus into Get's per-call validation).
				if err := ForeachWithError(nested, ".", func(key any, item *IterableValue) error { return nil }, perCallNestingCfg()); err == nil {
					t.Error("package ForeachWithError(nested, cfg{nesting:15}) should reject; cfg was not forwarded")
				}
			},
		},
		{
			// TestUnify_Foreach_FamilyAcceptsCfg is a compile-time/behavior guard that every
			// package-level iterate function now accepts a trailing cfg without changing
			// the no-cfg behavior. It exercises one representative of each formerly-cfg-less
			// wrapper plus a formerly-cfg-accepting one.
			name: "Foreach_FamilyAcceptsCfg",
			run: func(t *testing.T) {
				data := `{"a":1,"b":2}`
				called := 0

				// Formerly cfg-less wrappers now accept cfg.
				if err := ForeachWithError(data, ".", func(key any, item *IterableValue) error { called++; return nil }, DefaultConfig()); err != nil {
					t.Errorf("ForeachWithError with cfg: %v", err)
				}
				if err := ForeachNestedWithError(data, func(key any, item *IterableValue) error { return nil }, DefaultConfig()); err != nil {
					t.Errorf("ForeachNestedWithError with cfg: %v", err)
				}
				if err := ForeachWithPathAndIterator(data, ".", func(key any, item *IterableValue, currentPath string) IteratorControl { return IteratorNormal }, DefaultConfig()); err != nil {
					t.Errorf("ForeachWithPathAndIterator with cfg: %v", err)
				}
				// Formerly cfg-accepting wrapper still works (visits observed — the former
				// empty callback made this a compile-only smoke).
				voidCalled := 0
				Foreach(data, func(key any, item *IterableValue) { voidCalled++ }, DefaultConfig())
				if voidCalled != 2 {
					t.Errorf("void Foreach visited %d items, want 2", voidCalled)
				}

				if called != 2 {
					t.Errorf("ForeachWithError callback count = %d, want 2", called)
				}
			},
		},
		{
			// TestUnify_Foreach_VariantsSurfaceErrors locks decision D2: the *WithError
			// counterparts visit the same items and, unlike the void forms, surface failures.
			// The void forms remain supported convenience wrappers.
			name: "Foreach_VariantsSurfaceErrors",
			run: func(t *testing.T) {
				valid := `{"users":[{"n":1},{"n":2}]}`
				invalid := `{"users":[}`

				// Same visit count as the void form: Foreach iterates the root
				// container, so the error-returning counterpart is ForeachWithError(jsonStr, ".", fn).
				voidCount := 0
				Foreach(valid, func(_ any, _ *IterableValue) { voidCount++ })

				errCount := 0
				if err := ForeachWithError(valid, ".", func(_ any, _ *IterableValue) error {
					errCount++
					return nil
				}); err != nil {
					t.Fatalf("ForeachWithError on valid input: %v", err)
				}
				if errCount != voidCount {
					t.Errorf("visit counts diverged: void=%d withError=%d", voidCount, errCount)
				}

				// Path-directed iteration reaches into the array.
				pathCount := 0
				if err := ForeachWithError(valid, "users", func(_ any, _ *IterableValue) error {
					pathCount++
					return nil
				}); err != nil {
					t.Fatalf("ForeachWithError(users): %v", err)
				}
				if pathCount != 2 {
					t.Errorf("ForeachWithError(users) visits = %d, want 2", pathCount)
				}

				// Errors surface; the void form cannot report them.
				if err := ForeachWithError(invalid, "users", func(_ any, _ *IterableValue) error { return nil }); err == nil {
					t.Errorf("ForeachWithError accepted invalid JSON")
				}
				if err := ForeachNestedWithError(invalid, func(_ any, _ *IterableValue) error { return nil }); err == nil {
					t.Errorf("ForeachNestedWithError accepted invalid JSON")
				}

				nestedCount := 0
				if err := ForeachNestedWithError(valid, func(_ any, _ *IterableValue) error {
					nestedCount++
					return nil
				}); err != nil {
					t.Fatalf("ForeachNestedWithError: %v", err)
				}
				if nestedCount == 0 {
					t.Errorf("ForeachNestedWithError visited nothing")
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

// ============================================================================
// [D-005] Phase 5 — JSONL/stream family cfg unified
//
// Before Phase 5 the 11 JSONL package wrappers (StreamJSONL, StreamJSONLParallel,
// StreamJSONLParallelWithContext, StreamJSONLChunked, ForeachJSONL, MapJSONL,
// ReduceJSONL, FilterJSONL, StreamJSONLFile, CollectJSONL, FirstJSONL) selected
// the default processor and had no way to honor a per-call Config. Phase 5 routes
// them through processorForCfg: with cfg omitted the default processor is used
// (behavior unchanged); with cfg supplied a config-cached processor is selected,
// whose baked-in JSONL settings (buffer/line sizes, memory limit, nesting cap)
// reflect cfg.
//
// The behavioral signal is MaxNestingDepthSecurity: Processor.StreamJSONL reads
// p.config.MaxNestingDepthSecurity and rejects lines deeper than it (processor_streamjsonl.go),
// so a cfg-cached processor with nesting=15 rejects a 50-deep line that the default processor
// (limit 200) accepts.
// ============================================================================

// TestUnify_JSONL_Family guards the JSONL wrapper family: no-cfg behavior is unchanged,
// formerly-cfg-less wrappers accept cfg, empty input short-circuits before any processor
// interaction, and the chunked engine actually APPLIES a per-call cfg (not just
// accepts the parameter).
func TestUnify_JSONL_Family(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "StreamJSONL_NoCfg_BehaviorUnchanged",
			run: func(t *testing.T) {
				data := `{"id":1,"name":"a"}` + "\n" + `{"id":2,"name":"b"}` + "\n"
				var seen []int
				err := StreamJSONL(strings.NewReader(data), func(lineNum int, item *IterableValue) error {
					seen = append(seen, item.GetInt("id"))
					return nil
				})
				if err != nil {
					t.Fatalf("StreamJSONL without cfg: %v", err)
				}
				if len(seen) != 2 || seen[0] != 1 || seen[1] != 2 {
					t.Errorf("StreamJSONL processed wrong ids: %v", seen)
				}
			},
		},
		{
			name: "CollectJSONL_AcceptsCfgAndMirrors",
			run: func(t *testing.T) {
				data := `{"x":1}` + "\n" + `{"x":2}` + "\n"

				pkgPlain, err := CollectJSONL(strings.NewReader(data))
				if err != nil {
					t.Fatalf("CollectJSONL no cfg: %v", err)
				}
				pkgCfg, err := CollectJSONL(strings.NewReader(data), DefaultConfig())
				if err != nil {
					t.Fatalf("CollectJSONL with cfg: %v", err)
				}
				if len(pkgPlain) != 2 || len(pkgCfg) != 2 {
					t.Errorf("CollectJSONL counts wrong: plain=%d cfg=%d", len(pkgPlain), len(pkgCfg))
				}
				// Mirror: package CollectJSONL(r, cfg) matches a processor built from cfg.
				p, err := New(DefaultConfig())
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()
				procOut, err := p.CollectJSONL(strings.NewReader(data))
				if err != nil {
					t.Fatalf("processor CollectJSONL: %v", err)
				}
				if len(procOut) != len(pkgCfg) {
					t.Errorf("package and processor CollectJSONL diverged: pkg=%d proc=%d", len(pkgCfg), len(procOut))
				}
			},
		},
		{
			// TestUnify_ToJSONL_EmptyData_NoProcessorInteraction locks the re-review fix: empty
			// input returns before any processor interaction (the pre-Phase-2 package contract),
			// so even a closed processor yields an empty result, not an error.
			name: "ToJSONL_EmptyData_NoProcessorInteraction",
			run: func(t *testing.T) {
				for _, data := range [][]any{nil, {}} {
					got, err := ToJSONL(data)
					if err != nil || len(got) != 0 {
						t.Errorf("ToJSONL(%#v) = (%d bytes, %v), want (0, nil)", data, len(got), err)
					}
				}

				p, err := New()
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				if err := p.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				got, err := p.ToJSONL(nil)
				if err != nil || len(got) != 0 {
					t.Errorf("closed p.ToJSONL(nil) = (%d bytes, %v), want (0, nil)", len(got), err)
				}
			},
		},
		{
			// TestUnify_StreamJSONLChunked_PerCallCfgEffect verifies the chunked engine actually
			// applies a per-call Config.
			name: "StreamJSONLChunked_PerCallCfgEffect",
			run: func(t *testing.T) {
				data := "// c\n" + `{"n":1}` + "\n" + `{"n":2}` + "\n"
				skip := DefaultConfig()
				skip.JSONLSkipComments = true

				p, err := New()
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()

				// Without cfg the comment line fails to parse.
				if err := p.StreamJSONLChunked(strings.NewReader(data), 10, func(_ []*IterableValue) error {
					return nil
				}); err == nil {
					t.Errorf("chunked engine accepted a comment line without cfg")
				}

				items := 0
				if err := p.StreamJSONLChunked(strings.NewReader(data), 1, func(chunk []*IterableValue) error {
					items += len(chunk)
					return nil
				}, skip); err != nil {
					t.Errorf("chunked per-call cfg: %v", err)
				}
				if items != 2 {
					t.Errorf("chunked per-call cfg visited %d items, want 2", items)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

// ============================================================================
// JSONL family cfg parity (round 2)
//
// TestJSONLFamilyCfgParity merges the former JSONL_Family_ProcessorPerCallCfg row (processor
// layer, lived in TestUnify_PackageMirrorsProcessor) and the JSONL_FamilyAcceptsCfg row (package
// layer, lived in TestUnify_JSONL_Family) into one table: every JSONL wrapper × both API layers,
// with a runner column.
//
// Each row drives one wrapper with a per-call cfg that enables
// JSONLSkipComments over a fixture containing a comment line: only a wrapper
// that actually honors the cfg parses the stream, so a dropped or misrouted
// cfg fails its layer's row with a parse error instead of passing vacuously.
// ============================================================================

// jsonlParityData is the shared parity fixture: a comment line plus two
// numbered JSON lines. It only parses when JSONLSkipComments is honored.
const jsonlParityData = "// c\n" + `{"n":1}` + "\n" + `{"n":2}` + "\n"

// jsonlParitySkipCfg returns the per-call cfg forwarded to every wrapper row.
func jsonlParitySkipCfg() Config {
	cfg := DefaultConfig()
	cfg.JSONLSkipComments = true
	return cfg
}

// jsonlParityLayer selects the API layer a row drives.
type jsonlParityLayer int

const (
	jsonlPackageLayer   jsonlParityLayer = iota // package-level functions
	jsonlProcessorLayer                         // Processor methods
)

func (l jsonlParityLayer) String() string {
	if l == jsonlPackageLayer {
		return "package"
	}
	return "processor"
}

// TestJSONLFamilyCfgParity asserts every JSONL wrapper forwards the per-call
// cfg identically on both API layers (13 wrappers × 2 layers).
func TestJSONLFamilyCfgParity(t *testing.T) {
	tests := []struct {
		name string
		want int // items the wrapper must visit (ReduceJSONL: the sum)
		// run drives ONE wrapper on ONE layer, returning how many JSONL items
		// it visited (FirstJSONL: 1 on a match) and the wrapper's error.
		run func(t *testing.T, layer jsonlParityLayer, p *Processor) (int, error)
	}{
		{
			name: "StreamJSONL",
			want: 2,
			run: func(t *testing.T, layer jsonlParityLayer, p *Processor) (int, error) {
				count := 0
				fn := func(_ int, _ *IterableValue) error { count++; return nil }
				var err error
				if layer == jsonlPackageLayer {
					err = StreamJSONL(strings.NewReader(jsonlParityData), fn, jsonlParitySkipCfg())
				} else {
					err = p.StreamJSONL(strings.NewReader(jsonlParityData), fn, jsonlParitySkipCfg())
				}
				return count, err
			},
		},
		{
			// Parallel engine: callbacks run concurrently on worker goroutines,
			// so the counter is atomic.
			name: "StreamJSONLParallelWithContext",
			want: 2,
			run: func(t *testing.T, layer jsonlParityLayer, p *Processor) (int, error) {
				var count atomic.Int64
				fn := func(_ int, _ *IterableValue) error { count.Add(1); return nil }
				var err error
				if layer == jsonlPackageLayer {
					err = StreamJSONLParallelWithContext(context.Background(), strings.NewReader(jsonlParityData), 2, fn, jsonlParitySkipCfg())
				} else {
					err = p.StreamJSONLParallelWithContext(context.Background(), strings.NewReader(jsonlParityData), 2, fn, jsonlParitySkipCfg())
				}
				return int(count.Load()), err
			},
		},
		{
			name: "MapJSONL",
			want: 2,
			run: func(t *testing.T, layer jsonlParityLayer, p *Processor) (int, error) {
				fn := func(_ int, item *IterableValue) (any, error) { return item.GetInt("n"), nil }
				if layer == jsonlPackageLayer {
					vals, err := MapJSONL(strings.NewReader(jsonlParityData), fn, jsonlParitySkipCfg())
					return len(vals), err
				}
				vals, err := p.MapJSONL(strings.NewReader(jsonlParityData), fn, jsonlParitySkipCfg())
				return len(vals), err
			},
		},
		{
			name: "CollectJSONL",
			want: 2,
			run: func(t *testing.T, layer jsonlParityLayer, p *Processor) (int, error) {
				if layer == jsonlPackageLayer {
					items, err := CollectJSONL(strings.NewReader(jsonlParityData), jsonlParitySkipCfg())
					return len(items), err
				}
				items, err := p.CollectJSONL(strings.NewReader(jsonlParityData), jsonlParitySkipCfg())
				return len(items), err
			},
		},
		{
			name: "FirstJSONL",
			want: 1, // predicate matches n==2; the scan stops at the first match
			run: func(t *testing.T, layer jsonlParityLayer, p *Processor) (int, error) {
				pred := func(item *IterableValue) bool { return item.GetInt("n") == 2 }
				if layer == jsonlPackageLayer {
					item, ok, err := FirstJSONL(strings.NewReader(jsonlParityData), pred, jsonlParitySkipCfg())
					if err != nil || !ok || item == nil {
						return 0, err
					}
					return 1, nil
				}
				item, ok, err := p.FirstJSONL(strings.NewReader(jsonlParityData), pred, jsonlParitySkipCfg())
				if err != nil || !ok || item == nil {
					return 0, err
				}
				return 1, nil
			},
		},
		{
			name: "FilterJSONL",
			want: 2,
			run: func(t *testing.T, layer jsonlParityLayer, p *Processor) (int, error) {
				pred := func(item *IterableValue) bool { return true }
				if layer == jsonlPackageLayer {
					filt, err := FilterJSONL(strings.NewReader(jsonlParityData), pred, jsonlParitySkipCfg())
					return len(filt), err
				}
				filt, err := p.FilterJSONL(strings.NewReader(jsonlParityData), pred, jsonlParitySkipCfg())
				return len(filt), err
			},
		},
		{
			name: "ReduceJSONL",
			want: 3, // sum of n = 1 + 2
			run: func(t *testing.T, layer jsonlParityLayer, p *Processor) (int, error) {
				fn := func(acc any, item *IterableValue) any { return acc.(int) + item.GetInt("n") }
				if layer == jsonlPackageLayer {
					acc, err := ReduceJSONL(strings.NewReader(jsonlParityData), 0, fn, jsonlParitySkipCfg())
					if err != nil {
						return 0, err
					}
					return acc.(int), nil
				}
				acc, err := p.ReduceJSONL(strings.NewReader(jsonlParityData), 0, fn, jsonlParitySkipCfg())
				if err != nil {
					return 0, err
				}
				return acc.(int), nil
			},
		},
		{
			name: "ForeachJSONL",
			want: 2,
			run: func(t *testing.T, layer jsonlParityLayer, p *Processor) (int, error) {
				count := 0
				fn := func(_ int, _ *IterableValue) error { count++; return nil }
				// Run first, read count after: a `return count, f(...)` form
				// would evaluate count before the call and always report 0.
				var err error
				if layer == jsonlPackageLayer {
					err = ForeachJSONL(strings.NewReader(jsonlParityData), fn, jsonlParitySkipCfg())
				} else {
					err = p.ForeachJSONL(strings.NewReader(jsonlParityData), fn, jsonlParitySkipCfg())
				}
				return count, err
			},
		},
		{
			name: "StreamJSONLChunked",
			want: 2,
			run: func(t *testing.T, layer jsonlParityLayer, p *Processor) (int, error) {
				items := 0
				fn := func(chunk []*IterableValue) error { items += len(chunk); return nil }
				var err error
				if layer == jsonlPackageLayer {
					err = StreamJSONLChunked(strings.NewReader(jsonlParityData), 1, fn, jsonlParitySkipCfg())
				} else {
					err = p.StreamJSONLChunked(strings.NewReader(jsonlParityData), 1, fn, jsonlParitySkipCfg())
				}
				return items, err
			},
		},
		{
			// Parallel engine: callbacks run concurrently on worker goroutines,
			// so the counter is atomic.
			name: "StreamJSONLParallel",
			want: 2,
			run: func(t *testing.T, layer jsonlParityLayer, p *Processor) (int, error) {
				var count atomic.Int64
				fn := func(_ int, _ *IterableValue) error { count.Add(1); return nil }
				var err error
				if layer == jsonlPackageLayer {
					err = StreamJSONLParallel(strings.NewReader(jsonlParityData), 2, fn, jsonlParitySkipCfg())
				} else {
					err = p.StreamJSONLParallel(strings.NewReader(jsonlParityData), 2, fn, jsonlParitySkipCfg())
				}
				return int(count.Load()), err
			},
		},
		{
			// File-based variant forwards cfg too (fixture written per run).
			name: "StreamJSONLFile",
			want: 2,
			run: func(t *testing.T, layer jsonlParityLayer, p *Processor) (int, error) {
				path := filepath.Join(t.TempDir(), "parity.jsonl")
				if err := os.WriteFile(path, []byte(jsonlParityData), 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
				count := 0
				fn := func(_ int, _ *IterableValue) error { count++; return nil }
				var streamErr error
				if layer == jsonlPackageLayer {
					streamErr = StreamJSONLFile(path, fn, jsonlParitySkipCfg())
				} else {
					streamErr = p.StreamJSONLFile(path, fn, jsonlParitySkipCfg())
				}
				return count, streamErr
			},
		},
		{
			// Segmented file variant forwards cfg too (fixture written per run);
			// small files delegate to a single pass, so the callback still runs.
			name: "StreamJSONLFileSegmented",
			want: 2,
			run: func(t *testing.T, layer jsonlParityLayer, p *Processor) (int, error) {
				path := filepath.Join(t.TempDir(), "parity-segmented.jsonl")
				if err := os.WriteFile(path, []byte(jsonlParityData), 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
				count := 0
				fn := func(_ int, _ *IterableValue) error { count++; return nil }
				var streamErr error
				if layer == jsonlPackageLayer {
					streamErr = StreamJSONLFileSegmented(path, fn, jsonlParitySkipCfg())
				} else {
					streamErr = p.StreamJSONLFileSegmented(path, fn, jsonlParitySkipCfg())
				}
				return count, streamErr
			},
		},
		{
			// Parallel segmented file variant, same fixture policy as above.
			name: "StreamJSONLParallelFileSegmented",
			want: 2,
			run: func(t *testing.T, layer jsonlParityLayer, p *Processor) (int, error) {
				path := filepath.Join(t.TempDir(), "parity-parallel-segmented.jsonl")
				if err := os.WriteFile(path, []byte(jsonlParityData), 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
				var count atomic.Int64
				fn := func(_ int, _ *IterableValue) error { count.Add(1); return nil }
				var streamErr error
				if layer == jsonlPackageLayer {
					streamErr = StreamJSONLParallelFileSegmented(context.Background(), path, 2, fn, jsonlParitySkipCfg())
				} else {
					streamErr = p.StreamJSONLParallelFileSegmented(context.Background(), path, 2, fn, jsonlParitySkipCfg())
				}
				return int(count.Load()), streamErr
			},
		},
	}

	for _, tt := range tests {
		for _, layer := range []jsonlParityLayer{jsonlPackageLayer, jsonlProcessorLayer} {
			t.Run(tt.name+"/"+layer.String(), func(t *testing.T) {
				var p *Processor
				if layer == jsonlProcessorLayer {
					q, err := New()
					if err != nil {
						t.Fatalf("New: %v", err)
					}
					defer q.Close()
					p = q
				}

				got, err := tt.run(t, layer, p)
				if err != nil {
					t.Fatalf("%s (%s layer) with per-call cfg: %v", tt.name, layer, err)
				}
				if got != tt.want {
					t.Errorf("%s (%s layer) visited %d items, want %d", tt.name, layer, got, tt.want)
				}
			})
		}
	}
}

// ============================================================================
// [D-005] Phase 2 — mirror completion
//
// The JSONL/stream Processor methods now accept the same trailing cfg as their package-level
// counterparts; p.CompactString / p.ToJSONL / p.ToJSONLString / p.ParseJSONL join the mirror set;
// Encode is the canonical encoder (decision D1, the EncodeWithConfig alias removed); the
// *WithError iterate forms are the error-returning counterparts of the void
// Foreach/ForeachNested, which remain supported (decision D2).
// ============================================================================

// unifyLine captures one JSONL callback visit for mirror comparisons.
type unifyLine struct {
	line int
	n    int
}

// collectUnifyStream runs a JSONL stream and records (lineNum, item.n) per visit.
func collectUnifyStream(t *testing.T, stream func(fn func(lineNum int, item *IterableValue) error) error) []unifyLine {
	t.Helper()
	var got []unifyLine
	if err := stream(func(lineNum int, item *IterableValue) error {
		got = append(got, unifyLine{line: lineNum, n: item.GetInt("n")})
		return nil
	}); err != nil {
		t.Fatalf("stream: %v", err)
	}
	return got
}

// ============================================================================
// [D-006] Dual-layer consistency — the no-cfg path honors the processor's baked configuration,
// making json.Foo(args, cfg) and New(cfg).Foo(args) interchangeable for option-derived behavior
// (MergeMode, encoding options, MaxBatchSize). Previously these read the default-config
// singleton, so a custom-built processor silently ignored its own settings — the exact divergence
// class the D-006 audit flagged (P1/P2/P5).
// ============================================================================

// TestUnify_D006_BakedConfigWins guards the no-cfg path honoring the processor's baked
// configuration per API: MergeJSON/MergeMany (MergeMode), the Encode family (encoding options),
// ProcessBatch and SetMultiple (MaxBatchSize).
func TestUnify_D006_BakedConfigWins(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "D006_MergeJSON_BakedMergeMode",
			run: func(t *testing.T) {
				cfg := DefaultConfig()
				cfg.MergeMode = MergeIntersection

				p, err := New(cfg)
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()

				a := `{"a":1,"x":1}`
				b := `{"b":2,"x":2}`

				method, err := p.MergeJSON(a, b)
				if err != nil {
					t.Fatalf("p.MergeJSON(no cfg): %v", err)
				}
				pkg, err := MergeJSON(a, b, cfg)
				if err != nil {
					t.Fatalf("package MergeJSON(cfg): %v", err)
				}
				if !reflect.DeepEqual(mustParseMap(t, method), mustParseMap(t, pkg)) {
					t.Errorf("baked MergeMode ignored by the method:\n method=%s\n pkg   =%s", method, pkg)
				}
				// Intersection keeps only the shared key.
				want := map[string]any{"x": 2.0}
				if !reflect.DeepEqual(mustParseMap(t, method), want) {
					t.Errorf("intersection result wrong:\n got =%v\n want=%v", mustParseMap(t, method), want)
				}

				// MergeMany folds through MergeJSON, so the fix propagates.
				mMethod, err := p.MergeMany([]string{a, b})
				if err != nil {
					t.Fatalf("p.MergeMany(no cfg): %v", err)
				}
				mPkg, err := MergeMany([]string{a, b}, cfg)
				if err != nil {
					t.Fatalf("package MergeMany(cfg): %v", err)
				}
				if !reflect.DeepEqual(mustParseMap(t, mMethod), mustParseMap(t, mPkg)) {
					t.Errorf("baked MergeMode ignored by MergeMany:\n method=%s\n pkg   =%s", mMethod, mPkg)
				}
			},
		},
		{
			name: "D006_Encode_BakedEncodingOptions",
			run: func(t *testing.T) {
				value := map[string]any{"k": 1, "n": map[string]any{"z": true}}

				p, err := New(PrettyConfig())
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()

				method, err := p.Encode(value)
				if err != nil {
					t.Fatalf("p.Encode(no cfg): %v", err)
				}
				pkg, err := Encode(value, PrettyConfig())
				if err != nil {
					t.Fatalf("package Encode(cfg): %v", err)
				}
				if method != pkg {
					t.Errorf("baked encoding options ignored by Encode:\n method=%q\n pkg   =%q", method, pkg)
				}
				if !strings.Contains(method, "\n") {
					t.Errorf("Encode on a Pretty-baked processor produced compact output: %q", method)
				}

				// The rest of the Encode family resolves through Encode, so the same
				// parity must hold.
				if m, err := p.EncodeStream([]any{value}); err != nil || !strings.Contains(m, "\n") {
					t.Errorf("EncodeStream ignored baked Pretty: %q (err=%v)", m, err)
				}
				if m, err := p.EncodeBatch(map[string]any{"k": 1}); err != nil || !strings.Contains(m, "\n") {
					t.Errorf("EncodeBatch ignored baked Pretty: %q (err=%v)", m, err)
				}
				if m, err := p.EncodePretty(value); err != nil || m != pkg {
					t.Errorf("EncodePretty diverged from package Encode(cfg):\n method=%q\n pkg   =%q (err=%v)", m, pkg, err)
				}

				// Baked Indent is honored by EncodePretty (was forced to PrettyConfig's).
				tabbed := PrettyConfig()
				tabbed.Indent = "\t"
				p2, err := New(tabbed)
				if err != nil {
					t.Fatalf("New(tabbed): %v", err)
				}
				defer p2.Close()
				if m, err := p2.EncodePretty(value); err != nil || !strings.Contains(m, "\t") {
					t.Errorf("EncodePretty ignored baked Indent: %q (err=%v)", m, err)
				}
			},
		},
		{
			name: "D006_ProcessBatch_BakedMaxBatchSize",
			run: func(t *testing.T) {
				cfg := DefaultConfig()
				cfg.MaxBatchSize = 1

				p, err := New(cfg)
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()

				ops := []BatchOperation{
					{ID: "1", Type: "validate", JSONStr: "1"},
					{ID: "2", Type: "validate", JSONStr: "2"},
				}
				if _, err := p.ProcessBatch(ops); err == nil {
					t.Error("baked MaxBatchSize not enforced on Processor.ProcessBatch")
				}
				// Parity: the package level enforces the same limit via cfg.
				if _, err := ProcessBatch(ops, cfg); err == nil {
					t.Error("per-call MaxBatchSize not enforced on package ProcessBatch")
				}
				// A single op still passes on both layers.
				if _, err := p.ProcessBatch(ops[:1]); err != nil {
					t.Errorf("ProcessBatch(1 op) rejected under MaxBatchSize=1: %v", err)
				}
			},
		},
		{
			name: "D006_SetMultiple_BakedMaxBatchSize",
			run: func(t *testing.T) {
				cfg := DefaultConfig()
				cfg.MaxBatchSize = 1

				p, err := New(cfg)
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()

				updates := map[string]any{"a": 1, "b": 2}
				if _, err := p.SetMultiple(`{}`, updates); err == nil {
					t.Error("baked MaxBatchSize not enforced on Processor.SetMultiple")
				}
				if _, err := p.SetMultiple(`{}`, map[string]any{"a": 1}); err != nil {
					t.Errorf("SetMultiple(1 update) rejected under MaxBatchSize=1: %v", err)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

// ============================================================================ [D-007] Regression
// round — locks the two directions of the no-cfg/cfg rule separately, so neither the baked
// fallback nor the replace semantics can silently drift:
// 1. Per-call cfg REPLACES the baked setting (including loosening it).
// 2. EncodePretty does not force Pretty on an explicit cfg (historical
// contract; Pretty is forced only on the no-cfg path).
// ============================================================================

// TestUnify_D007_CfgOverridesBaked locks the replace direction of the no-cfg/cfg rule per API.
func TestUnify_D007_CfgOverridesBaked(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "D007_CfgReplacesBakedMergeMode",
			run: func(t *testing.T) {
				// Intersection baked; a per-call union cfg must replace it.
				baked := DefaultConfig()
				baked.MergeMode = MergeIntersection
				p, err := New(baked)
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()

				perCall := DefaultConfig() // MergeUnion
				got, err := p.MergeJSON(`{"a":1,"x":1}`, `{"b":2,"x":2}`, perCall)
				if err != nil {
					t.Fatalf("p.MergeJSON(cfg): %v", err)
				}
				want := map[string]any{"a": 1.0, "b": 2.0, "x": 2.0}
				if !reflect.DeepEqual(mustParseMap(t, got), want) {
					t.Errorf("per-call cfg did not replace baked MergeMode:\n got =%v\n want=%v", mustParseMap(t, got), want)
				}
			},
		},
		{
			name: "D007_CfgReplacesBakedMaxBatchSize",
			run: func(t *testing.T) {
				// Loose baked limit (default), tight per-call cfg: the cfg must win.
				p, err := New(DefaultConfig())
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()

				tight := DefaultConfig()
				tight.MaxBatchSize = 1
				ops := []BatchOperation{
					{ID: "1", Type: "validate", JSONStr: "1"},
					{ID: "2", Type: "validate", JSONStr: "2"},
				}
				if _, err := p.ProcessBatch(ops, tight); err == nil {
					t.Error("per-call MaxBatchSize=1 not enforced over loose baked limit")
				}
				if _, err := p.SetMultiple(`{}`, map[string]any{"a": 1, "b": 2}, tight); err == nil {
					t.Error("per-call MaxBatchSize=1 not enforced by SetMultiple over loose baked limit")
				}
			},
		},
		{
			name: "D007_EncodePretty_DoesNotForcePrettyOnCfg",
			run: func(t *testing.T) {
				p, err := New(DefaultConfig())
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()

				compact := DefaultConfig()
				compact.Pretty = false
				got, err := p.EncodePretty(map[string]any{"k": 1}, compact)
				if err != nil {
					t.Fatalf("p.EncodePretty(compact cfg): %v", err)
				}
				if strings.Contains(got, "\n") {
					t.Errorf("EncodePretty forced Pretty on an explicit cfg (historical passthrough contract): %q", got)
				}

				// No-cfg still pretty on both layers.
				if got, err := p.EncodePretty(map[string]any{"k": 1}); err != nil || !strings.Contains(got, "\n") {
					t.Errorf("EncodePretty(no cfg) not pretty: %q (err=%v)", got, err)
				}
				if got, err := EncodePretty(map[string]any{"k": 1}); err != nil || !strings.Contains(got, "\n") {
					t.Errorf("package EncodePretty(no cfg) not pretty: %q (err=%v)", got, err)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

// ============================================================================
// [D-005] Phase 3 — mirror completion (3.1/3.2)
//
// GetTypedWithProcessor and StreamLinesIntoWithProcessor are the Processor-layer forms
// of the generic package functions (Go methods cannot declare type parameters, so the receiver
// is an explicit first parameter). PreParse / GetFromParsed / SetFromParsed / CompilePath /
// GetCompiled close the remaining package-level mirror gaps.
// ============================================================================

// TestUnify_Mirror_Composites locks the Phase 3 mirror completions whose fixtures are multi-part:
// the generic-with-processor pairs (GetTypedWith- Processor, StreamLinesIntoWithProcessor incl.
// per-call cfg, error parity, closed-processor surface and the AD-006 F1 baked-config rule)
// and the PreParse/GetFromParsed/SetFromParsed/CompilePath/GetCompiled mirror set.
func TestUnify_Mirror_Composites(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			// TestUnify_GetTypedWithProcessor_Mirror locks Phase 3.1: GetTypedWithProcessor
			// behaves identically to the package-level GetTyped for hit, miss-with-default,
			// miss-zero, null, and conversion-failure paths, and tolerates a nil processor.
			name: "GetTypedWithProcessor_Mirror",
			run: func(t *testing.T) {
				p, err := New()
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()

				data := `{"name":"Alice","age":30,"on":true,"arr":[1,2],"obj":{"k":"v"},"nul":null}`

				cases := []struct {
					name string
					path string
					def  string
					want string
				}{
					{"hit", "name", "dflt", "Alice"},
					{"miss-with-default", "missing", "dflt", "dflt"},
					{"miss-zero", "missing", "", ""},
					{"null-uses-default", "nul", "dflt", "dflt"},
				}
				for _, tc := range cases {
					pkg := GetTyped(data, tc.path, tc.def)
					proc := GetTypedWithProcessor(p, data, tc.path, tc.def)
					if pkg != tc.want || proc != tc.want {
						t.Errorf("%s: pkg=%q proc=%q want=%q", tc.name, pkg, proc, tc.want)
					}
				}

				// A string value cannot convert to a map — both layers return the zero
				// map (conversion-failure path).
				if v := GetTyped[map[string]any](data, "name"); v != nil {
					t.Errorf("GetTyped[map] from string: got %v, want nil", v)
				}
				if v := GetTypedWithProcessor[map[string]any](p, data, "name"); v != nil {
					t.Errorf("GetTypedWithProcessor[map] from string: got %v, want nil", v)
				}

				if v := GetTypedWithProcessor[int](p, data, "age"); v != 30 {
					t.Errorf("GetTypedWithProcessor[int] = %d, want 30", v)
				}
				if v := GetTypedWithProcessor[bool](p, data, "on"); !v {
					t.Errorf("GetTypedWithProcessor[bool] = %v, want true", v)
				}
				if v := GetTypedWithProcessor[[]any](p, data, "arr"); len(v) != 2 {
					t.Errorf("GetTypedWithProcessor[[]any] len = %d, want 2", len(v))
				}
				type unifyPoint struct {
					K string `json:"k"`
				}
				want := unifyPoint{K: "v"}
				if got := GetTypedWithProcessor[unifyPoint](p, data, "obj"); !reflect.DeepEqual(got, want) {
					t.Errorf("GetTypedWithProcessor[struct] = %+v, want %+v", got, want)
				}

				// Nil processor returns the default rather than panicking.
				if got := GetTypedWithProcessor(nil, data, "name", "dflt"); got != "dflt" {
					t.Errorf("nil processor: got %q, want default %q", got, "dflt")
				}
			},
		},
		{
			// TestUnify_StreamLinesIntoWithProcessor_Mirror locks Phase 3.1:
			// StreamLinesIntoWithProcessor mirrors the package function on identical input,
			// including per-call cfg (skip flags), callback ordering, error parity,
			// and the closed-processor surface.
			name: "StreamLinesIntoWithProcessor_Mirror",
			run: func(t *testing.T) {
				p, err := New()
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()

				input := `{"n":1}` + "\n" + "\n" + "# comment" + "\n" + `{"n":2}` + "\n"

				cfg := DefaultConfig()
				cfg.JSONLSkipComments = true

				pkgResults, err := StreamLinesInto[map[string]any](strings.NewReader(input), nil, cfg)
				if err != nil {
					t.Fatalf("package StreamLinesInto: %v", err)
				}
				procResults, err := StreamLinesIntoWithProcessor[map[string]any](p, strings.NewReader(input), nil, cfg)
				if err != nil {
					t.Fatalf("StreamLinesIntoWithProcessor: %v", err)
				}
				if !reflect.DeepEqual(pkgResults, procResults) || len(pkgResults) != 2 {
					t.Errorf("mirror mismatch: pkg=%v proc=%v (want 2 decoded lines)", pkgResults, procResults)
				}

				// Default cfg keeps the comment as data, so the unmarshal fails on both layers
				// with equal error parity.
				_, pkgErr := StreamLinesInto[map[string]any](strings.NewReader(input), nil)
				_, procErr := StreamLinesIntoWithProcessor[map[string]any](p, strings.NewReader(input), nil)
				if (pkgErr == nil) != (procErr == nil) {
					t.Errorf("error parity: pkgErr=%v procErr=%v", pkgErr, procErr)
				}

				// Callback receives the same items in the same order.
				var seen []int
				if _, err := StreamLinesIntoWithProcessor(p, strings.NewReader(input), func(_ int, m map[string]any) error {
					seen = append(seen, int(m["n"].(float64)))
					return nil
				}, cfg); err != nil || !slices.Equal(seen, []int{1, 2}) {
					t.Errorf("callback order: seen=%v err=%v", seen, err)
				}

				// Closed processor surfaces ErrProcessorClosed like every other Processor form.
				p2, err := New()
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				p2.Close()
				if _, err := StreamLinesIntoWithProcessor[map[string]any](p2, strings.NewReader("{}"), nil); err == nil {
					t.Error("closed processor accepted StreamLinesIntoWithProcessor")
				}
			},
		},
		{
			// TestUnify_StreamLinesIntoWithProcessor_NoCfg_UsesBakedConfig
			// locks AD-006 F1: with no trailing cfg,
			// StreamLinesIntoWithProcessor reads the processor's BAKED JSONL
			// settings (resolveJSONLOptions), not DefaultConfig.
			// JSONLSkipComments and PreserveNumbers are the observable knobs.
			name: "StreamLinesIntoWithProcessor_NoCfg_UsesBakedConfig",
			run: func(t *testing.T) {
				skipCfg := DefaultConfig()
				skipCfg.JSONLSkipComments = true
				p, err := New(skipCfg)
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()

				input := "# comment\n" + `{"n":1}` + "\n" + "# another\n" + `{"n":2}` + "\n"

				// Baked JSONLSkipComments=true must apply with NO trailing cfg: the two
				// comment lines are skipped (previously the no-cfg path used
				// DefaultConfig(), so the first '#' line failed the unmarshal).
				results, err := StreamLinesIntoWithProcessor[map[string]any](p, strings.NewReader(input), nil)
				if err != nil {
					t.Fatalf("no-cfg call: %v", err)
				}
				if len(results) != 2 {
					t.Fatalf("baked JSONLSkipComments not honored: got %d results, want 2", len(results))
				}

				// Same processor, explicit cfg disabling the skip: the comment line is now
				// data and must fail the unmarshal — a supplied cfg REPLACES the baked
				// setting, including an explicitly-default one.
				_, err = StreamLinesIntoWithProcessor[map[string]any](p, strings.NewReader(input), nil, DefaultConfig())
				if err == nil {
					t.Error("explicit DefaultConfig did not replace baked JSONLSkipComments")
				}

				// Baked PreserveNumbers must prevent float conversion of big integers.
				pnCfg := DefaultConfig()
				pnCfg.PreserveNumbers = true
				pn, err := New(pnCfg)
				if err != nil {
					t.Fatalf("New(PreserveNumbers): %v", err)
				}
				defer pn.Close()

				big := `{"id":12345678901234567890}` + "\n"
				bigResults, err := StreamLinesIntoWithProcessor[map[string]any](pn, strings.NewReader(big), nil)
				if err != nil {
					t.Fatalf("PreserveNumbers no-cfg call: %v", err)
				}
				if _, isFloat := bigResults[0]["id"].(float64); isFloat {
					t.Error("baked PreserveNumbers not honored: big integer decoded as float64")
				}
			},
		},
		{
			// TestUnify_PreParseAndCompiledPath_Mirror locks Phase 3.2: the package-level
			// PreParse / GetFromParsed / SetFromParsed / CompilePath / GetCompiled forms mirror
			// their Processor methods, including per-call cfg acceptance
			// and the nil-compiled-path error surface.
			name: "PreParseAndCompiledPath_Mirror",
			run: func(t *testing.T) {
				data := `{"user":{"name":"Alice","age":30},"tags":[1,2]}`

				p, err := New()
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer p.Close()

				pkgParsed, err := PreParse(data)
				if err != nil {
					t.Fatalf("PreParse: %v", err)
				}
				procParsed, err := p.PreParse(data)
				if err != nil {
					t.Fatalf("p.PreParse: %v", err)
				}

				pkgName, err := GetFromParsed(pkgParsed, "user.name")
				if err != nil {
					t.Fatalf("GetFromParsed: %v", err)
				}
				procName, err := p.GetFromParsed(procParsed, "user.name")
				if err != nil {
					t.Fatalf("p.GetFromParsed: %v", err)
				}
				if pkgName != "Alice" || procName != "Alice" {
					t.Errorf("GetFromParsed: pkg=%v proc=%v want Alice", pkgName, procName)
				}

				// Per-call cfg accepted on both layers.
				if _, err = GetFromParsed(pkgParsed, "user.age", SecurityConfig()); err != nil {
					t.Errorf("GetFromParsed with cfg: %v", err)
				}
				if _, err = p.GetFromParsed(procParsed, "user.age", SecurityConfig()); err != nil {
					t.Errorf("p.GetFromParsed with cfg: %v", err)
				}

				// SetFromParsed mirrors and round-trips the write.
				pkgSet, err := SetFromParsed(pkgParsed, "user.name", "Bob")
				if err != nil {
					t.Fatalf("SetFromParsed: %v", err)
				}
				procSet, err := p.SetFromParsed(procParsed, "user.name", "Bob")
				if err != nil {
					t.Fatalf("p.SetFromParsed: %v", err)
				}
				pkgSet2, _ := GetFromParsed(pkgSet, "user.name")
				procSet2, _ := p.GetFromParsed(procSet, "user.name")
				if pkgSet2 != "Bob" || procSet2 != "Bob" {
					t.Errorf("SetFromParsed round-trip: pkg=%v proc=%v want Bob", pkgSet2, procSet2)
				}

				// CompiledPath mirrors; the cache is process-global so both layers work.
				cp, err := CompilePath("user.name")
				if err != nil {
					t.Fatalf("CompilePath: %v", err)
				}
				cpProc, err := p.CompilePath("user.name")
				if err != nil {
					t.Fatalf("p.CompilePath: %v", err)
				}
				v, err := GetCompiled(data, cp)
				if err != nil || v != "Alice" {
					t.Errorf("GetCompiled: v=%v err=%v", v, err)
				}
				if v, err = p.GetCompiled(data, cpProc); err != nil || v != "Alice" {
					t.Errorf("p.GetCompiled: v=%v err=%v", v, err)
				}

				// A nil compiled path errors on both layers.
				if _, err = GetCompiled(data, nil); err == nil {
					t.Error("GetCompiled accepted nil compiled path")
				}
				if _, err = p.GetCompiled(data, nil); err == nil {
					t.Error("p.GetCompiled accepted nil compiled path")
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

// ============================================================================
// Internal API contracts (merged from api_internal_test.go): config-hash
// stability, configFieldList reflection guards, recursive-engine basics.
// ============================================================================

// TestGetCompiled_WildcardDistribution pins the compiled-path engine's non-terminal
// wildcard distribution contract (the recursive engine's "positional correspondence"
// rules, mirrored in internal navigateSegments): (1) container elements distribute the
// tail and CONTAINER elements whose tail navigation fails are SKIPPED; (2) non-container
// elements (nulls, scalars) keep a NIL SLOT when the tail starts with a property, slice,
// or wildcard segment; (3) a successful nil (explicit JSON null) is KEPT, not skipped.
func TestGetCompiled_WildcardDistribution(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		path string
		want string // marshaled result; "" = expect error
	}{
		{
			name: "container elements distribute the tail",
			doc:  `{"items":[{"name":"a"},{"name":"b"}]}`,
			path: "items[*].name",
			want: `["a","b"]`,
		},
		{
			name: "scalar elements keep nil slots (positional correspondence)",
			doc:  `{"items":[1,"two",null]}`,
			path: "items[*].name",
			want: `[null,null,null]`,
		},
		{
			name: "mixed containers and scalars",
			doc:  `{"items":[{"name":"a"},5,null,{"name":"b"}]}`,
			path: "items[*].name",
			want: `["a",null,null,"b"]`,
		},
		{
			name: "container with missing key is skipped",
			doc:  `{"items":[{"name":"a"},{"other":1},null]}`,
			path: "items[*].name",
			want: `["a",null]`,
		},
		{
			name: "terminal wildcard returns all values",
			doc:  `{"items":[1,"two",null]}`,
			path: "items[*]",
			want: `[1,"two",null]`,
		},
		{
			name: "object wildcard iterates sorted keys",
			doc:  `{"obj":{"b":2,"a":1,"c":3}}`,
			path: "obj[*]",
			want: `[1,2,3]`,
		},
		{
			name: "wildcard over scalar errors",
			doc:  `{"x":5}`,
			path: "x[*]",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cp, err := CompilePath(tt.path)
			if err != nil {
				t.Fatalf("CompilePath(%q): %v", tt.path, err)
			}
			got, err := GetCompiled(tt.doc, cp)
			if tt.want == "" {
				if err == nil {
					t.Fatalf("GetCompiled(%q) over %s: expected error, got %v", tt.path, tt.doc, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("GetCompiled(%q) over %s: %v", tt.path, tt.doc, err)
			}
			out, merr := Marshal(got)
			if merr != nil {
				t.Fatalf("marshal result: %v", merr)
			}
			if string(out) != tt.want {
				t.Errorf("result = %s, want %s", out, tt.want)
			}
		})
	}
}

// ============================================================================
// HASH CUSTOM ESCAPES TESTS
// ============================================================================

// TestHashCustomEscapes tests the hashCustomEscapes function TestHashCustomEscapes pins
// the config-hash discipline over CustomEscapes: determinism, seed sensitivity for every
// non-empty map, and pairwise distinctness across the fixture set (nil and {} legitimately share
// the "no escapes" hash). Merged from the former
// TestHashCustomEscapes and TestHashCustomEscapes_DifferentMaps.
func TestHashCustomEscapes(t *testing.T) {
	maps := []struct {
		name string
		m    map[rune]string
	}{
		{"nil map", nil},
		{"empty map", map[rune]string{}},
		{"single entry", map[rune]string{'<': "\\u003c"}},
		{"multiple entries", map[rune]string{'<': "\\u003c", '>': "\\u003e", '&': "\\u0026"}},
		{"unicode key", map[rune]string{'\u2028': "\\u2028"}},
		{"single greater-than", map[rune]string{'>': "\\u003e"}},
		{"single ampersand", map[rune]string{'&': "\\u0026"}},
	}

	for _, tt := range maps {
		t.Run(tt.name, func(t *testing.T) {
			if h1, h2 := hashCustomEscapes(0, tt.m), hashCustomEscapes(0, tt.m); h1 != h2 {
				t.Errorf("hashCustomEscapes is not deterministic: %d != %d", h1, h2)
			}
			if len(tt.m) > 0 {
				if h1, h3 := hashCustomEscapes(0, tt.m), hashCustomEscapes(1000, tt.m); h1 == h3 {
					t.Error("different starting hashes should produce different results")
				}
			}
		})
	}

	distinct := make(map[uint64]string)
	for _, tt := range maps {
		if len(tt.m) == 0 {
			continue
		}
		h := hashCustomEscapes(0, tt.m)
		if prev, exists := distinct[h]; exists {
			t.Errorf("hashCustomEscapes collision: %q and %q both hash to %d", prev, tt.name, h)
		}
		distinct[h] = tt.name
	}
}

// ============================================================================
// IS DEFAULT CONFIG TESTS
// ============================================================================
// (The former TestConfigFieldsEqual was removed:
// TestConfigFieldSync's per-field loop below is its superset — it asserts
// configFieldsEqual on every modified field plus hash-sync and identity.)

// TestIsDefaultConfig and TestHashConfig were folded into TestConfigFieldSync :
// their modified-field rows are strict subsets of the per-field loop; the unique survivors
// (default/zero-config identity and hash determinism) live in its closing subtests.

// ============================================================================
// PROCESS RECURSIVELY WITH OPTIONS TESTS
// ============================================================================

// Test_processRecursivelyWithOptions_Comprehensive tests more edge cases
func Test_processRecursivelyWithOptions_Comprehensive(t *testing.T) {
	processor, _ := New()
	defer processor.Close()
	rp := newRecursiveProcessor(processor)

	t.Run("Get with createPaths false", func(t *testing.T) {
		data := map[string]any{"existing": "value"}
		result, err := rp.processRecursivelyWithOptions(data, "existing", opGet, nil, false)
		if err != nil {
			t.Errorf("Get existing path failed: %v", err)
		}
		if result != "value" {
			t.Errorf("Get = %v, want 'value'", result)
		}
	})

	t.Run("Get non-existing without createPaths", func(t *testing.T) {
		data := map[string]any{}
		_, err := rp.processRecursivelyWithOptions(data, "nonexistent", opGet, nil, false)
		if err == nil {
			t.Error("Expected error for non-existing path")
		}
	})

	t.Run("Set without createPaths on new path", func(t *testing.T) {
		data := map[string]any{}
		_, err := rp.processRecursivelyWithOptions(data, "new.path", opSet, "value", false)
		if err == nil {
			t.Error("Expected error for setting non-existing path without createPaths")
		}
	})

	t.Run("Delete root should fail", func(t *testing.T) {
		data := map[string]any{"key": "value"}
		_, err := rp.processRecursivelyWithOptions(data, "", opDelete, nil, false)
		if err == nil {
			t.Error("Expected error for deleting root")
		}
	})

	t.Run("Set root replaces document", func(t *testing.T) {
		// root Set returns the new value as the result.
		data := map[string]any{"key": "value"}
		result, err := rp.processRecursivelyWithOptions(data, "", opSet, "newroot", false)
		if err != nil {
			t.Fatalf("Expected root replacement, got error: %v", err)
		}
		if result != "newroot" {
			t.Errorf("result = %v, want newroot", result)
		}
	})

	t.Run("Nested array operations", func(t *testing.T) {
		data := map[string]any{
			"items": []any{
				map[string]any{"id": 1},
				map[string]any{"id": 2},
			},
		}

		result, err := rp.processRecursivelyWithOptions(data, "items[0].id", opGet, nil, false)
		if err != nil {
			t.Errorf("Get nested array failed: %v", err)
		}
		// Result can be int or float64 depending on how it was stored
		if result != 1 && result != float64(1) {
			t.Errorf("Get = %v (%T), want 1", result, result)
		}
	})
}

// ============================================================================
// BENCHMARK TESTS
// ============================================================================

func BenchmarkHashCustomEscapes(b *testing.B) {
	m := map[rune]string{'<': "\\u003c", '>': "\\u003e", '&': "\\u0026"}

	for i := 0; i < b.N; i++ {
		_ = hashCustomEscapes(0, m)
	}
}

func BenchmarkHashConfig(b *testing.B) {
	c := DefaultConfig()

	for i := 0; i < b.N; i++ {
		_ = hashConfig(c)
	}
}

// ============================================================================
// CONFIG FIELD SYNC TESTS
// Ensures configFieldsEqual and hashConfigFields handle the same fields
// ============================================================================

// TestConfigFieldSync verifies that configFieldsEqual and hashConfigFields
// are kept in sync. This test uses reflection to check all Config fields
// and ensures modifications are properly detected by both functions.
//
// MAINTENANCE: When adding new fields to Config, ensure both functions
// handle the new field. This test will help catch omissions.
func TestConfigFieldSync(t *testing.T) {
	// Test that modifying each field individually changes the hash
	// and breaks equality with default config
	defaultCfg := DefaultConfig()

	// List of fields to test (all exported fields of Config)
	// When adding new fields to Config, add them here
	fieldsToTest := []struct {
		name   string
		modify func(*Config)
	}{
		// Cache settings
		{"MaxCacheSize", func(c *Config) { c.MaxCacheSize = 999 }},
		{"CacheTTL", func(c *Config) { c.CacheTTL = 99 * time.Second }},
		{"EnableCache", func(c *Config) { c.EnableCache = !c.EnableCache }},
		{"CacheResults", func(c *Config) { c.CacheResults = !c.CacheResults }},

		// Size limits
		{"MaxJSONSize", func(c *Config) { c.MaxJSONSize = 999 }},
		{"MaxBatchSize", func(c *Config) { c.MaxBatchSize = 99 }},

		// Security limits
		{"MaxNestingDepthSecurity", func(c *Config) { c.MaxNestingDepthSecurity = 99 }},
		{"MaxObjectKeys", func(c *Config) { c.MaxObjectKeys = 99 }},
		{"MaxArrayElements", func(c *Config) { c.MaxArrayElements = 99 }},
		{"FullSecurityScan", func(c *Config) { c.FullSecurityScan = !c.FullSecurityScan }},

		// Concurrency
		{"MaxConcurrency", func(c *Config) { c.MaxConcurrency = 99 }},
		{"ParallelThreshold", func(c *Config) { c.ParallelThreshold = 99 }},

		// Processing options
		{"CreatePaths", func(c *Config) { c.CreatePaths = !c.CreatePaths }},
		{"CleanupNulls", func(c *Config) { c.CleanupNulls = !c.CleanupNulls }},
		{"CompactArrays", func(c *Config) { c.CompactArrays = !c.CompactArrays }},
		{"ContinueOnError", func(c *Config) { c.ContinueOnError = !c.ContinueOnError }},

		// Input/Output options
		{"PreserveNumbers", func(c *Config) { c.PreserveNumbers = !c.PreserveNumbers }},
		{"SkipValidation", func(c *Config) { c.SkipValidation = !c.SkipValidation }},

		// Encoding options
		{"Pretty", func(c *Config) { c.Pretty = !c.Pretty }},
		{"Indent", func(c *Config) { c.Indent = "    " }},
		{"Prefix", func(c *Config) { c.Prefix = "  " }},
		{"EscapeHTML", func(c *Config) { c.EscapeHTML = !c.EscapeHTML }},
		{"SortKeys", func(c *Config) { c.SortKeys = !c.SortKeys }},
		{"MaxDepth", func(c *Config) { c.MaxDepth = 99 }},
		{"DisallowUnknown", func(c *Config) { c.DisallowUnknown = !c.DisallowUnknown }},
		{"FloatPrecision", func(c *Config) { c.FloatPrecision = 10 }},
		{"FloatTruncate", func(c *Config) { c.FloatTruncate = !c.FloatTruncate }},
		{"DisableEscaping", func(c *Config) { c.DisableEscaping = !c.DisableEscaping }},
		{"EscapeUnicode", func(c *Config) { c.EscapeUnicode = !c.EscapeUnicode }},
		{"EscapeSlash", func(c *Config) { c.EscapeSlash = !c.EscapeSlash }},
		{"EscapeNewlines", func(c *Config) { c.EscapeNewlines = !c.EscapeNewlines }},
		{"EscapeTabs", func(c *Config) { c.EscapeTabs = !c.EscapeTabs }},
		{"IncludeNulls", func(c *Config) { c.IncludeNulls = !c.IncludeNulls }},

		// Observability
		{"EnableMetrics", func(c *Config) { c.EnableMetrics = !c.EnableMetrics }},

		// CustomEscapes
		{"CustomEscapes", func(c *Config) { c.CustomEscapes = map[rune]string{'<': "\\u003c"} }},
	}

	defaultHash := hashConfig(defaultCfg)

	for _, tt := range fieldsToTest {
		t.Run(tt.name, func(t *testing.T) {
			// Create modified config
			modified := DefaultConfig()
			tt.modify(&modified)

			// Test 1: configFieldsEqual should return false
			if configFieldsEqual(defaultCfg, modified) {
				t.Errorf("configFieldsEqual returned true for modified field %s - field may be missing from comparison", tt.name)
			}

			// Test 2: hashConfig should produce different hash
			modifiedHash := hashConfig(modified)
			if defaultHash == modifiedHash {
				t.Errorf("hashConfig produced same hash for modified field %s - field may be missing from hash", tt.name)
			}

			// Test 3: Modified config should not be equal to itself after reset
			resetModified := DefaultConfig()
			tt.modify(&resetModified)
			if !configFieldsEqual(modified, resetModified) {
				t.Errorf("configFieldsEqual returned false for identical configs with field %s", tt.name)
			}
		})
	}

	// Survivors of the folded TestIsDefaultConfig / TestHashConfig :
	// the identity rows the per-field loop cannot express, plus hash determinism.
	t.Run("isDefaultConfig identity rows", func(t *testing.T) {
		if !isDefaultConfig(DefaultConfig()) {
			t.Error("isDefaultConfig(DefaultConfig()) = false, want true")
		}
		if isDefaultConfig(Config{}) {
			t.Error("isDefaultConfig(zero Config) = true, want false")
		}
	})
	t.Run("hashConfig deterministic", func(t *testing.T) {
		c := DefaultConfig()
		if h1, h2 := hashConfig(c), hashConfig(c); h1 != h2 {
			t.Errorf("hashConfig is not deterministic: %d != %d", h1, h2)
		}
	})
}

// ============================================================================
// MAINTENANCE GUARDRAIL TESTS
// Ensure internal bookkeeping stays in sync with Config struct changes.
// ============================================================================

// TestConfigFieldListCoverage verifies that configFieldList covers all exported
// Config fields. If a new field is added to Config but not to configFieldList,
// config hashing/comparison silently breaks. This test prevents that.
func TestConfigFieldListCoverage(t *testing.T) {
	configType := reflect.TypeOf(Config{})

	// Build set of names in configFieldList
	fieldListNames := make(map[string]bool, len(configFieldList))
	for _, accessor := range configFieldList {
		fieldListNames[accessor.name] = true
	}

	// Check every exported Config field is covered
	for i := 0; i < configType.NumField(); i++ {
		field := configType.Field(i)
		if !field.IsExported() {
			continue
		}
		if !fieldListNames[field.Name] {
			t.Errorf("Config field %q is missing from configFieldList; "+
				"add an entry to configFieldList in api.go to ensure correct "+
				"config comparison and hashing", field.Name)
		}
	}

	// Check for stale entries in configFieldList (names that no longer exist in Config)
	configFields := make(map[string]bool, configType.NumField())
	for i := 0; i < configType.NumField(); i++ {
		configFields[configType.Field(i).Name] = true
	}
	for _, accessor := range configFieldList {
		if !configFields[accessor.name] {
			t.Errorf("configFieldList contains %q but Config has no such field; "+
				"remove the stale entry from configFieldList", accessor.name)
		}
	}
}

// TestReleaseConfigCoversAllReferenceFields verifies that releaseConfig and prepareOptions clear
// all reference-type fields in Config. If a new reference field is added but not cleared, pooled
// Config objects leak data between operations.
func TestReleaseConfigCoversAllReferenceFields(t *testing.T) {
	configType := reflect.TypeOf(Config{})

	// Collect all reference-type fields from Config
	var refFields []string
	for i := 0; i < configType.NumField(); i++ {
		field := configType.Field(i)
		if !field.IsExported() {
			continue
		}
		kind := field.Type.Kind()
		isRef := kind == reflect.Slice || kind == reflect.Map ||
			kind == reflect.Chan || kind == reflect.Func ||
			kind == reflect.Interface || kind == reflect.Pointer
		// context.Context is an interface
		if !isRef && field.Type.String() == "context.Context" {
			isRef = true
		}
		if isRef {
			refFields = append(refFields, field.Name)
		}
	}

	// Known reference-type fields that are cleared in releaseConfig/prepareOptions
	knownRefFields := map[string]bool{
		"CustomPathParser":            true,
		"CustomEscapes":               true,
		"AdditionalDangerousPatterns": true,
		"AllowedFileDirs":             true,
		"Hooks":                       true,
	}

	for _, field := range refFields {
		if !knownRefFields[field] {
			t.Errorf("Config has reference-type field %q that is NOT cleared in "+
				"releaseConfig/prepareOptions. Add clearing logic to prevent pool "+
				"contamination.", field)
		}
	}
}

// --- Typed getter default-value branches --- The former TestTypedGetters_Defaults was removed
//: its GetInt type-mismatch row is a row
// of TestTypedGetters_DefaultContract (coverage_test.go).

// --- getProcessorWithConfig cache paths --- The former TestGetProcessorWithConfig_CacheBehavior
// was removed: both of its subtests (same-config cache hit,
// different-config miss) are subsumed by TestGetProcessorWithConfig in coverage_test.go.

// TestPackageHelpers_ErrorPathsAndConfigHashArms pins the package-level helper arms the main
// suites miss: every withProcessor/withTypedGetter wrapper must fail (or fall back
// to the default) when the global processor is shut down, the config hash/equal arms
// for the AdditionalDangerousPatterns field must be exercised, and HTMLEscape must
// still escape via the internal fallback when no default processor exists.
func TestPackageHelpers_ErrorPathsAndConfigHashArms(t *testing.T) {
	t.Run("globalProcessorAutoRevives", func(t *testing.T) {
		ShutdownGlobalProcessor()
		defer SetGlobalProcessor(nil) // restore a fresh default on exit

		// The default processor auto-recreates on demand: package-level calls
		// after shutdown must keep working (they never surface the defensive
		// errInternalError path in getProcessorOrFail).
		if v, err := Get(`{"a":1}`, "a"); err != nil || v != float64(1) {
			t.Errorf("Get after shutdown = (%v, %v), want (1, nil)", v, err)
		}
		if got := GetString(`{"a":"x"}`, "a", "fallback"); got != "x" {
			t.Errorf("GetString after shutdown = %q, want %q", got, "x")
		}
	})

	t.Run("HTMLEscapeNilProcessorFallback", func(t *testing.T) {
		ShutdownGlobalProcessor()
		defer SetGlobalProcessor(nil)

		var buf bytes.Buffer
		HTMLEscape(&buf, []byte(`{"url":"<script>alert(1)</script>"}`))
		if !strings.Contains(buf.String(), "u003c") {
			t.Errorf("HTMLEscape fallback output lost the escape: %s", buf.String())
		}
	})

	t.Run("configHashArmsForFuncTypedFields", func(t *testing.T) {
		pat := DangerousPattern{Pattern: "zzz-custom", Level: PatternLevelCritical}

		mk := func() Config {
			c := DefaultConfig()
			c.AdditionalDangerousPatterns = []DangerousPattern{pat}
			return c
		}

		// Equal configs: same shape must compare equal and hash identically.
		a, b := mk(), mk()
		if !configFieldsEqual(a, b) {
			t.Error("func-typed configs with identical shape must compare equal")
		}
		if hashConfig(a) != hashConfig(b) {
			t.Error("func-typed configs with identical shape must hash identically")
		}

		// Differing configs: the func-typed arm must be able to distinguish.
		diffPats := mk()
		diffPats.AdditionalDangerousPatterns = nil
		if configFieldsEqual(a, diffPats) {
			t.Error("AdditionalDangerousPatterns presence must affect equality")
		}
		if hashConfig(a) == hashConfig(diffPats) {
			t.Error("AdditionalDangerousPatterns presence must affect the hash")
		}
	})

	t.Run("configHashArmsForSliceAndFuncFields", func(t *testing.T) {
		// AllowedFileDirs: the non-empty hash loop and allowedDirsEqual both run only
		// when a config carries an explicit list.
		dirs := []string{t.TempDir(), t.TempDir()}
		withDirs := DefaultConfig()
		withDirs.AllowedFileDirs = dirs
		sameDirs := DefaultConfig()
		sameDirs.AllowedFileDirs = dirs
		otherDirs := DefaultConfig()
		otherDirs.AllowedFileDirs = []string{t.TempDir()}
		if hashConfig(withDirs) != hashConfig(sameDirs) {
			t.Error("configs sharing the same AllowedFileDirs must hash identically")
		}
		if hashConfig(withDirs) == hashConfig(otherDirs) {
			t.Error("differing AllowedFileDirs must affect the hash")
		}
		if hashConfig(withDirs) == hashConfig(DefaultConfig()) {
			t.Error("AllowedFileDirs presence must affect the hash")
		}

		// Hooks: length-mismatch and type-mismatch equality arms plus the hash loop —
		// the hash intentionally keys on the hook TYPE only (a Hook implemented as a
		// func type is not comparable with ==).
		oneHook := DefaultConfig()
		oneHook.Hooks = []Hook{&HookFunc{}}
		twoHooks := DefaultConfig()
		twoHooks.Hooks = []Hook{&HookFunc{}, &HookFunc{}}
		otherType := DefaultConfig()
		otherType.Hooks = []Hook{testMarkerHook{}}
		sameShape := DefaultConfig()
		sameShape.Hooks = []Hook{&HookFunc{}}
		if hashConfig(oneHook) != hashConfig(sameShape) {
			t.Error("configs with the same hook TYPE (distinct instances) must hash identically — the hash keys on type, not identity")
		}
		if hashConfig(oneHook) == hashConfig(twoHooks) {
			t.Error("hook count must affect the hash")
		}
		if hashConfig(oneHook) == hashConfig(otherType) {
			t.Error("hook type must affect the hash")
		}

		// CustomPathParser: identity by nil-ness only (func values are not comparable).
		withParser := DefaultConfig()
		withParser.CustomPathParser = fix001Parser{}
		if hashConfig(withParser) == hashConfig(DefaultConfig()) {
			t.Error("CustomPathParser presence must affect the hash")
		}
	})
}

// testMarkerHook is a distinct Hook implementation type used to pin the
// type-differentiation arm of the config hash/equality table.
type testMarkerHook struct{}

func (testMarkerHook) Before(HookContext) error { return nil }
func (testMarkerHook) After(_ HookContext, result any, err error) (any, error) {
	return result, err
}

// TestProcessor_PerCallParserDelegateErrorArms pins the two per-call error arms that sit outside
// the happy-path suites: a per-call CustomPathParser whose delegated one-shot processor fails
// construction surfaces the validation error (delegateForPerCallParser's error arm),
// and an iteration whose root Get fails propagates that error to the ForeachReturn caller
// (iterRoot's error arm).
func TestProcessor_PerCallParserDelegateErrorArms(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	t.Run("per-call parser with invalid config fails construction", func(t *testing.T) {
		// MaxConcurrency: -1 makes New's config validation fail inside the delegation; the error
		// must surface to the Delete caller.
		cfg := Config{CustomPathParser: &fixedKeyParser{}, MaxConcurrency: -1}
		if _, err := p.Delete(`{"a":1}`, "a", cfg); err == nil {
			t.Fatal("Delete with a delegating config that cannot construct must error")
		}
	})

	t.Run("iteration propagates a failing root Get", func(t *testing.T) {
		if _, err := p.ForeachReturn(`{invalid`, func(key any, item *IterableValue) {}); err == nil {
			t.Fatal("ForeachReturn on invalid JSON must error")
		}
	})
}

// --- GetCompiled parse-cache reuse (2026-12-25) ---

// TestGetCompiled_ParseCacheReuse pins the GetCompiled parse-cache funnel: the first call
// misses and populates the shared parse entry; the second and later calls on the same
// document must HIT instead of re-validating and re-unmarshaling (Get and GetCompiled share
// one parse entry — a Get after a GetCompiled hits too).
func TestGetCompiled_ParseCacheReuse(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer func() { _ = p.Close() }()

	cp, err := p.CompilePath("user.name")
	if err != nil {
		t.Fatalf("CompilePath: %v", err)
	}
	defer cp.Release()

	doc := `{"user":{"name":"Alice"}}`

	before := p.cache.GetStats()
	v1, err := p.GetCompiled(doc, cp)
	if err != nil || v1 != "Alice" {
		t.Fatalf("first GetCompiled = (%v, %v)", v1, err)
	}
	afterFirst := p.cache.GetStats()
	if afterFirst.MissCount != before.MissCount+1 || afterFirst.HitCount != before.HitCount {
		t.Fatalf("first call counters: miss %d->%d hit %d->%d, want exactly one miss",
			before.MissCount, afterFirst.MissCount, before.HitCount, afterFirst.HitCount)
	}

	v2, err := p.GetCompiled(doc, cp)
	if err != nil || v2 != "Alice" {
		t.Fatalf("second GetCompiled = (%v, %v)", v2, err)
	}
	afterSecond := p.cache.GetStats()
	if afterSecond.HitCount != afterFirst.HitCount+1 {
		t.Fatalf("second call must hit the parse cache: hit %d -> %d", afterFirst.HitCount, afterSecond.HitCount)
	}

	// Cross-entry sharing: Get on the same document rides the parse entry GetCompiled filled.
	before = p.cache.GetStats()
	if v, err := p.Get(doc, "user.name"); err != nil || v != "Alice" {
		t.Fatalf("Get after GetCompiled = (%v, %v)", v, err)
	}
	if after := p.cache.GetStats(); after.HitCount != before.HitCount+1 {
		t.Fatalf("Get must share GetCompiled's parse entry: hit %d -> %d", before.HitCount, after.HitCount)
	}
}

// TestGetCompiled_CallerMutationDoesNotPoisonCache pins the defensive copy: the parsed tree
// is shared with every cache consumer, so a caller mutation of the RETURNED subtree must not
// change what later GetCompiled calls serve. Without copyResultForCaller the first call's
// returned container IS the cached tree and the mutation poisons every later read.
func TestGetCompiled_CallerMutationDoesNotPoisonCache(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer func() { _ = p.Close() }()

	cp, err := p.CompilePath("obj")
	if err != nil {
		t.Fatalf("CompilePath: %v", err)
	}
	defer cp.Release()

	doc := `{"obj":{"k":1,"nested":{"v":2}}}`

	first, err := p.GetCompiled(doc, cp)
	if err != nil {
		t.Fatalf("first GetCompiled: %v", err)
	}
	m1, ok := first.(map[string]any)
	if !ok {
		t.Fatalf("GetCompiled(obj) returned %T, want map", first)
	}
	m1["k"] = 999
	if nested, ok := m1["nested"].(map[string]any); ok {
		nested["v"] = 888
	}

	second, err := p.GetCompiled(doc, cp)
	if err != nil {
		t.Fatalf("second GetCompiled: %v", err)
	}
	m2 := second.(map[string]any)
	if m2["k"] != float64(1) {
		t.Fatalf("caller mutation poisoned the parse cache: k = %v, want 1", m2["k"])
	}
	if m2["nested"].(map[string]any)["v"] != float64(2) {
		t.Fatalf("caller mutation poisoned the parse cache: nested.v = %v, want 2", m2["nested"].(map[string]any)["v"])
	}
}

// TestGetCompiled_InvalidationCoherence pins cache coherence around mutation: Set on a
// document invalidates that document's parse entry (DeleteByJSONHash), so GetCompiled must
// still serve the ORIGINAL document correctly (re-parse), and the Set result — a different
// document hash — gets its own correct entry.
func TestGetCompiled_InvalidationCoherence(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer func() { _ = p.Close() }()

	cp, err := p.CompilePath("a.b")
	if err != nil {
		t.Fatalf("CompilePath: %v", err)
	}
	defer cp.Release()

	doc := `{"a":{"b":1}}`
	if v, err := p.GetCompiled(doc, cp); err != nil || v != float64(1) {
		t.Fatalf("GetCompiled(doc) = (%v, %v)", v, err)
	}

	updated, err := p.Set(doc, "a.b", 9)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	// The original document must still read correctly after its parse entry was invalidated.
	if v, err := p.GetCompiled(doc, cp); err != nil || v != float64(1) {
		t.Fatalf("GetCompiled(doc) after invalidation = (%v, %v), want 1", v, err)
	}
	// The mutated document is a different hash and must serve the new value.
	if v, err := p.GetCompiled(updated, cp); err != nil || v != float64(9) {
		t.Fatalf("GetCompiled(updated) = (%v, %v), want 9", v, err)
	}
}

// TestGetCompiled_SkipValidationNoCache pins the skip-mode contract: under SkipValidation
// validateAndCacheKey returns the zero key, so GetCompiled re-parses per call and stores
// nothing — no entry may appear in the cache.
func TestGetCompiled_SkipValidationNoCache(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SkipValidation = true
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer func() { _ = p.Close() }()

	cp, err := p.CompilePath("user.name")
	if err != nil {
		t.Fatalf("CompilePath: %v", err)
	}
	defer cp.Release()

	doc := `{"user":{"name":"Alice"}}`
	for i := 0; i < 3; i++ {
		if v, err := p.GetCompiled(doc, cp); err != nil || v != "Alice" {
			t.Fatalf("GetCompiled #%d = (%v, %v)", i+1, v, err)
		}
	}
	if got := p.cache.GetStats().Entries; got != 0 {
		t.Fatalf("skip mode must not cache parse entries, got %d", got)
	}
}

// Lease-contract pins for the config processor cache: the handout→release pairing,
// retirement's deferred close, the immediate close when no lease exists, the release
// no-op for non-cache processors, and the evictionLeaseFallbackDelay backstop for a
// leaked lease. The retirement protocol requires the cache entry to be detached BEFORE
// the retire decision, so every retirement subtest deletes its key first.
func TestConfigProcessorLeaseContracts(t *testing.T) {
	waitClosed := func(t *testing.T, p *Processor, timeout time.Duration) bool {
		t.Helper()
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if p.IsClosed() {
				return true
			}
			time.Sleep(2 * time.Millisecond)
		}
		return p.IsClosed()
	}
	// Distinct MaxCacheSize values isolate each subtest's processor in the global cache.
	leaseCfg := func(size int) Config {
		cfg := DefaultConfig()
		cfg.MaxCacheSize = size
		return cfg
	}

	t.Run("LeaseReleasePairing", func(t *testing.T) {
		cfg := leaseCfg(7771)
		p, err := getProcessorWithConfig(cfg)
		if err != nil {
			t.Fatalf("getProcessorWithConfig: %v", err)
		}
		if !p.cacheLeased {
			t.Fatal("cache-resident processor must be marked cacheLeased")
		}
		if got := p.leaseCount.Load(); got != 1 {
			t.Fatalf("handout lease count = %d, want 1", got)
		}
		releaseProcessorLease(p)
		if got := p.leaseCount.Load(); got != 0 {
			t.Fatalf("lease count after release = %d, want 0", got)
		}
		configProcessorCache.Delete(hashConfig(cfg))
	})

	t.Run("RetirementDeferredUntilLastRelease", func(t *testing.T) {
		cfg := leaseCfg(7772)
		p, err := getProcessorWithConfig(cfg)
		if err != nil {
			t.Fatalf("getProcessorWithConfig: %v", err)
		}
		configProcessorCache.Delete(hashConfig(cfg))

		// The handout lease is live: retirement must defer the close.
		retireOrCloseCacheProcessor(p)
		if p.IsClosed() {
			t.Fatal("retired processor with a live lease must stay open")
		}
		if !p.retiredByEviction.Load() {
			t.Fatal("retire decision must mark the processor retiredByEviction")
		}
		// No spurious ErrProcessorClosed: the holder can still run operations.
		if _, err := p.Get(`{"a":1}`, "a"); err != nil {
			t.Fatalf("operation on retired+leased processor: %v", err)
		}

		// The last release performs the close retirement deferred.
		releaseProcessorLease(p)
		if !waitClosed(t, p, 2*time.Second) {
			t.Fatal("last lease release must close the retired processor")
		}
	})

	t.Run("NoLeaseRetireClosesImmediately", func(t *testing.T) {
		cfg := leaseCfg(7773)
		p, err := getProcessorWithConfig(cfg)
		if err != nil {
			t.Fatalf("getProcessorWithConfig: %v", err)
		}
		configProcessorCache.Delete(hashConfig(cfg))
		releaseProcessorLease(p)

		retireOrCloseCacheProcessor(p)
		if !waitClosed(t, p, 2*time.Second) {
			t.Fatal("retiring an unleased processor must close it immediately")
		}
	})

	t.Run("ReleaseNonCacheProcessorIsNoop", func(t *testing.T) {
		p, err := New(DefaultConfig())
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()

		releaseProcessorLease(p)
		if p.IsClosed() {
			t.Fatal("releaseProcessorLease must not close a non-cache processor")
		}
	})

	t.Run("FallbackTimerClosesLeakedLease", func(t *testing.T) {
		orig := evictionLeaseFallbackDelay
		evictionLeaseFallbackDelay = 60 * time.Millisecond
		defer func() { evictionLeaseFallbackDelay = orig }()

		cfg := leaseCfg(7774)
		p, err := getProcessorWithConfig(cfg)
		if err != nil {
			t.Fatalf("getProcessorWithConfig: %v", err)
		}
		configProcessorCache.Delete(hashConfig(cfg))

		// Lease never released: the backstop timer is the leak-proof close.
		retireOrCloseCacheProcessor(p)
		if !waitClosed(t, p, 3*time.Second) {
			t.Fatal("fallback timer must close a retired processor whose lease never drains")
		}
	})
}

// ============================================================================
// Governance, mutation guards, and iterator entry arms
// ============================================================================

// TestSetGlobalProcessor_SamePointerReinstallNoop pins the same-pointer reinstall guard:
// reinstalling the processor that is already global must NOT close it (an earlier form
// closed the processor the call had just reinstalled, leaving global operations dead).
func TestSetGlobalProcessor_SamePointerReinstallNoop(t *testing.T) {
	p := getDefaultProcessor()
	if p == nil {
		t.Fatal("default processor unavailable")
	}
	SetGlobalProcessor(p)
	if p.IsClosed() {
		t.Fatal("SetGlobalProcessor(same pointer) closed the live global processor")
	}
	if getDefaultProcessor() != p {
		t.Error("global processor must still resolve to the same instance")
	}
}

// TestProcessor_GovernanceCloseTimedOutTeardown pins the deferred-teardown trigger that
// fires when the LAST in-flight op drains while the processor is in the CloseTimedOut
// state — the protocol Close's drain relies on when it gives up waiting. endGovernedOp
// and abandonGovernedOp both own the trigger; the white-box state flip mirrors
// TestProcessorCloseDrainTimeout (a real 5s drain is skipped there for speed).
func TestProcessor_GovernanceCloseTimedOutTeardown(t *testing.T) {
	t.Run("endGovernedOpTriggersTeardown", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := p.beginGovernedOp(); err != nil {
			t.Fatalf("beginGovernedOp: %v", err)
		}
		atomic.StoreInt32(&p.state, processorStateCloseTimedOut)
		p.endGovernedOp()
		if got := atomic.LoadInt32(&p.state); got != processorStateClosed {
			t.Errorf("state after last-op drain = %d, want processorStateClosed (deferred teardown must run)", got)
		}
	})
	t.Run("abandonGovernedOpTriggersTeardown", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := p.beginGovernedOp(); err != nil {
			t.Fatalf("beginGovernedOp: %v", err)
		}
		atomic.StoreInt32(&p.state, processorStateCloseTimedOut)
		p.abandonGovernedOp()
		if got := atomic.LoadInt32(&p.state); got != processorStateClosed {
			t.Errorf("state after abandon = %d, want processorStateClosed (abandon must mirror the teardown tail)", got)
		}
	})
}

// TestSet_MutationGuardArms pins guardMutationOutput's two inner arms on the Set route
// (countErrors=true): the encode-funnel size gate over an oversized mutation result, and
// the critical-pattern re-gate over a planted __proto__ key.
// TestSet_PerCallDepthCap_ReencodeParity pins the AD-002 R8 fix: the mutation re-encode
// depth cap honors a per-call MaxNestingDepthSecurity — the same effective cap the
// input-side validation enforces. The former baked-only cap let a per-call-loosened cfg
// pass validation and then fail at the output re-encode (ErrDepthLimit), while Get on the
// same document with the same cfg succeeded.
func TestSet_PerCallDepthCap_ReencodeParity(t *testing.T) {
	p, err := New(SecurityConfig()) // baked MaxNestingDepthSecurity = 30
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()

	// A 40-level document: inside the per-call cap (50), outside the baked cap (30).
	const depth = 40
	doc := strings.Repeat(`{"a":`, depth) + "1" + strings.Repeat("}", depth)
	deepPath := strings.Repeat("a.", depth-1) + "a"

	perCall := DefaultConfig()
	perCall.MaxNestingDepthSecurity = 50

	// Parity precondition: Get with the same cfg reads the full depth.
	got, err := p.Get(doc, deepPath, perCall)
	if err != nil {
		t.Fatalf("Get with per-call cap 50 must read the 40-level document: %v", err)
	}
	if got != float64(1) {
		t.Fatalf("Get innermost a = %v, want 1", got)
	}

	// Set must re-encode under the SAME effective cap — the per-call one.
	out, err := p.Set(doc, deepPath, 2, perCall)
	if err != nil {
		t.Fatalf("Set with per-call cap 50 must re-encode the 40-level document: %v", err)
	}
	if !strings.Contains(out, `:2}`) {
		t.Errorf("Set output missing the written innermost value: %.80s…", out)
	}

	// Control: without the per-call cfg the baked cap (30) still rejects the same write.
	if _, err := p.Set(doc, deepPath, 2); err == nil {
		t.Error("Set without the per-call cfg must stay under the baked cap 30")
	}
}

func TestSet_MutationGuardArms(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	t.Run("oversizedMutationResultRejected", func(t *testing.T) {
		_, err := p.Set(`{"a":{"x":"value"}}`, "a.b", strings.Repeat("v", 200), Config{MaxJSONSize: 32})
		if err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("oversized mutation err = %v, want the size gate", err)
		}
	})
	t.Run("plantedCriticalPatternRejected", func(t *testing.T) {
		_, err := p.Set(`{"a":{}}`, "a.b", map[string]any{"__proto__": 1})
		if err == nil {
			t.Fatal("Set planting a __proto__ key must be rejected by the output guard")
		}
	})
}

// TestProcessor_CompilePath_CustomParserArms pins the custom-parser branch of
// CompilePath: the shared length bound applies to custom syntaxes, a parser error
// propagates, and a successful custom parse builds a working CompiledPath.
func TestProcessor_CompilePath_CustomParserArms(t *testing.T) {
	p, err := New(Config{CustomPathParser: passthroughPathParser{}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	long := strings.Repeat("a.", internal.MaxPathLength/2+10)
	if _, err := p.CompilePath(long); err == nil || !strings.Contains(err.Error(), "exceeds maximum") {
		t.Errorf("CompilePath overlong custom path err = %v, want the length bound", err)
	}

	cp, err := p.CompilePath("a.b")
	if err != nil {
		t.Fatalf("CompilePath happy path: %v", err)
	}
	defer cp.Release()
	out, err := p.GetCompiled(`{"a":{"b":42}}`, cp)
	if err != nil {
		t.Fatalf("GetCompiled: %v", err)
	}
	if out.(float64) != 42 {
		t.Errorf("GetCompiled = %v, want 42", out)
	}
}

// TestProcessor_GetCompiled_ErrorArms pins GetCompiled's error arms: a closed processor
// rejects before validation, and invalid JSON surfaces from the parse funnel.
func TestProcessor_GetCompiled_ErrorArms(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	cp, err := p.CompilePath("a")
	if err != nil {
		t.Fatalf("CompilePath: %v", err)
	}
	defer cp.Release()

	t.Run("closedProcessorRejected", func(t *testing.T) {
		if err := p.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := p.GetCompiled(`{"a":1}`, cp); err == nil {
			t.Error("GetCompiled on a closed processor must error")
		}
	})

	p2, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Close()
	t.Run("invalidJSONRejected", func(t *testing.T) {
		if _, err := p2.GetCompiled(`{invalid`, cp); err == nil {
			t.Error("GetCompiled over invalid JSON must error")
		}
	})
}

// TestProcessor_Foreach_EntryArms pins iterRoot's entry arms (via ForeachWithPath, the
// family's error-returning form): a closed processor rejects at the check, and a Get
// failure propagates to the caller without invoking the callback.
func TestProcessor_Foreach_EntryArms(t *testing.T) {
	t.Run("closedProcessorRejected", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		called := false
		err = p.ForeachWithPath(`{"a":1}`, "a", func(_ any, _ *IterableValue) { called = true })
		if err == nil {
			t.Error("ForeachWithPath on a closed processor must error")
		}
		if called {
			t.Error("callback must not run on a closed processor")
		}
	})
	t.Run("getFailurePropagates", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		called := false
		err = p.ForeachWithPath(`{"a":1}`, "missing", func(_ any, _ *IterableValue) { called = true })
		if err == nil {
			t.Error("ForeachWithPath over a missing path must surface the Get error")
		}
		if called {
			t.Error("callback must not run when the root cannot be resolved")
		}
	})

	t.Run("closedProcessorRejectedRootIterators", func(t *testing.T) {
		// The root-iterator entries share iterRoot: its checkClosed arm must reject
		// each of them before any callback runs.
		p, err := New()
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		var calls int
		// Foreach is void: the closed-processor rejection is observable only via the
		// callback not running (the error is swallowed by the void signature).
		p.Foreach(`{"a":1}`, func(_ any, _ *IterableValue) { calls++ })
		if calls != 0 {
			t.Error("Foreach callback must not run on a closed processor")
		}
		if _, err := p.ForeachReturn(`{"a":1}`, func(_ any, _ *IterableValue) { calls++ }); err == nil {
			t.Error("ForeachReturn on a closed processor must error")
		}
		p.ForeachNested(`{"a":{"b":1}}`, func(_ any, _ *IterableValue) { calls++ })
		if calls != 0 {
			t.Error("void iterators must not run callbacks on a closed processor")
		}
	})

	t.Run("sharedCacheRootIsDeepCopied", func(t *testing.T) {
		// iterRoot's CacheSharedResults branch: the shared cached tree must be deep-copied
		// before callbacks run (mutation callbacks would otherwise poison concurrent readers).
		// iterRoot consults the PROCESSOR's baked config, so the shared-cache mode must be
		// baked at construction, not passed per call.
		baked := DefaultConfig()
		baked.EnableCache = true
		baked.CacheResults = true
		baked.CacheSharedResults = true
		p, err := New(baked)
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		// Warm the cache so the shared-tree branch is actually taken.
		if _, err := p.Get(`{"a":{"n":1}}`, "a"); err != nil {
			t.Fatalf("warm-up Get: %v", err)
		}
		out, err := p.ForeachReturn(`{"a":{"n":1}}`, func(_ any, _ *IterableValue) {})
		if err != nil {
			t.Fatalf("ForeachReturn under shared-cache mode: %v", err)
		}
		if !strings.Contains(out, `"n"`) {
			t.Fatalf("ForeachReturn output lost the document: %q", out)
		}
	})

	t.Run("invalidInputPropagatesRootIterators", func(t *testing.T) {
		// iterRoot's Get-error arm: unparseable input surfaces as the family's normal
		// error, callbacks never run.
		p, err := New()
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		var calls int
		p.Foreach(`{invalid}`, func(_ any, _ *IterableValue) { calls++ })
		if calls != 0 {
			t.Error("Foreach callback ran on invalid input")
		}
		if _, err := p.ForeachReturn(`{invalid}`, func(_ any, _ *IterableValue) { calls++ }); err == nil {
			t.Error("ForeachReturn over invalid JSON must error")
		}
		p.ForeachNested(`{invalid}`, func(_ any, _ *IterableValue) { calls++ })
		if calls != 0 {
			t.Error("ForeachNested callback ran on invalid input")
		}
	})
}

// TestStreamIterator_ConfigClampsAndTruncation pins newStreamDecoder's hand-built-config
// clamps (buffer floor/ceiling, stream size ceiling — this entry bypasses Config.Validate)
// and the truncated-array epilogue: consumeContainerCloser must propagate the closing
// token's decode error instead of ending clean.
func TestStreamIterator_ConfigClampsAndTruncation(t *testing.T) {
	t.Run("oversizeCfgClampedStillIterates", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxJSONSize = 1 << 40 // above the ceiling — clamped to DefaultMaxJSONSize
		cfg.BufferSize = 1 << 30  // above the 1MB buffer ceiling
		iter := NewStreamIterator(strings.NewReader(`[1,2,3]`), cfg)
		n := 0
		for iter.Next() {
			n++
		}
		if err := iter.Err(); err != nil {
			t.Errorf("clamped-cfg iteration err = %v", err)
		}
		if n != 3 {
			t.Errorf("iterated %d elements, want 3", n)
		}
	})
	t.Run("tinyBufferClampedUp", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.BufferSize = 100 // below the 4KB floor — clamped up
		iter := NewStreamIterator(strings.NewReader(`[{"a":1}]`), cfg)
		n := 0
		for iter.Next() {
			n++
		}
		if err := iter.Err(); err != nil {
			t.Errorf("small-buffer iteration err = %v", err)
		}
		if n != 1 {
			t.Errorf("iterated %d elements, want 1", n)
		}
	})
	t.Run("truncatedArraySurfacesError", func(t *testing.T) {
		iter := NewStreamIterator(strings.NewReader(`[1,2`))
		for iter.Next() {
		}
		if iter.Err() == nil {
			t.Error("truncated array must surface the closer's decode error, not a clean end")
		}
	})
	t.Run("emptyStreamCleanEnd", func(t *testing.T) {
		iter := NewStreamIterator(strings.NewReader(``))
		if iter.Next() {
			t.Error("empty stream must report no elements")
		}
		if iter.Err() != nil {
			t.Errorf("empty stream err = %v, want a clean end", iter.Err())
		}
	})
	t.Run("singleScalarYieldsOneElement", func(t *testing.T) {
		// Documented tolerance: a non-array document is yielded as a one-element stream
		// (the array start token check accepts any first token as the single value).
		iter := NewStreamIterator(strings.NewReader(`42`))
		if !iter.Next() {
			t.Error("single scalar stream must yield one element")
		}
		if iter.Next() {
			t.Error("single scalar stream must end after one element")
		}
		if iter.Err() != nil {
			t.Errorf("single scalar stream err = %v, want nil", iter.Err())
		}
	})
	t.Run("objectIteratorRejectsNonObject", func(t *testing.T) {
		iter := NewStreamObjectIterator(strings.NewReader(`42`))
		if iter.Next() {
			t.Error("non-object document must yield no elements")
		}
		if iter.Err() == nil {
			t.Error("non-object document must end with an error")
		}
	})
}

// TestHTMLEscape_NilDestination pins the library-wide nil-tolerance convention at both
// layers (package helper and processor method): a nil dst is a no-op rather than the
// previously documented nil-pointer panic — the void signature has no error channel, so
// the ClearCache/iterator convention applies. A positive escape arm keeps the nil arms
// from hiding a dead function.
func TestHTMLEscape_NilDestination(t *testing.T) {
	src := []byte(`{"url":"<script>"}`)

	t.Run("package-level nil dst", func(t *testing.T) {
		HTMLEscape(nil, src) // must not panic
	})

	t.Run("processor-method nil dst", func(t *testing.T) {
		processor, err := New()
		if err != nil {
			t.Fatal(err)
		}
		defer processor.Close()
		processor.HTMLEscape(nil, src) // must not panic
	})

	t.Run("real dst still escapes", func(t *testing.T) {
		var buf bytes.Buffer
		HTMLEscape(&buf, src)
		if !strings.Contains(buf.String(), `\u003c`) {
			t.Errorf("HTMLEscape output %q does not escape '<'", buf.String())
		}
	})
}

// TestSetFromParsed_GuardArms pins the SetFromParsed pre-flight guard arms the happy-path
// FromParsed tests never reach: per-call custom-parser delegation, the planted-cycle
// depth rejection, path- and value-side critical patterns, and the engine-error wrap.
func TestSetFromParsed_GuardArms(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	pj, err := p.PreParse(`{"a":{"b":0}}`)
	if err != nil {
		t.Fatalf("PreParse: %v", err)
	}
	defer pj.Release()

	t.Run("nilHandleRejected", func(t *testing.T) {
		if _, err := SetFromParsed(nil, "a", 1); err == nil || !strings.Contains(err.Error(), "parsed JSON is nil") {
			t.Errorf("SetFromParsed(nil) err = %v, want the nil-handle error", err)
		}
		if _, err := GetFromParsed(nil, "a"); err == nil {
			t.Error("GetFromParsed(nil) must error")
		}
	})
	t.Run("perCallParserDelegates", func(t *testing.T) {
		out, err := p.SetFromParsed(pj, "a.b", 2, Config{CustomPathParser: passthroughPathParser{}})
		if err != nil {
			t.Fatalf("delegated SetFromParsed: %v", err)
		}
		got, err := GetFromParsed(out, "a.b", Config{CustomPathParser: passthroughPathParser{}})
		if err != nil {
			t.Fatalf("delegated GetFromParsed: %v", err)
		}
		if got != 2 {
			t.Errorf("delegated read = %v, want 2", got)
		}
	})
	t.Run("plantedCycleRejected", func(t *testing.T) {
		cycle := map[string]any{}
		cycle["self"] = cycle
		_, err := p.SetFromParsed(pj, "a.b", cycle)
		if err == nil || !strings.Contains(err.Error(), "planted value rejected") {
			t.Fatalf("planted cycle err = %v, want the depth/cycle rejection", err)
		}
	})
	t.Run("criticalPathRejected", func(t *testing.T) {
		_, err := p.SetFromParsed(pj, "user.__proto__.isAdmin", true)
		if err == nil || !strings.Contains(err.Error(), "dangerous pattern") {
			t.Fatalf("critical path err = %v, want the pattern rejection", err)
		}
	})
	t.Run("criticalPlantedValueRejected", func(t *testing.T) {
		_, err := p.SetFromParsed(pj, "a.b", map[string]any{"__proto__": map[string]any{"x": 1}})
		if err == nil {
			t.Fatal("planted __proto__ key must be rejected at the tree gate")
		}
	})
	t.Run("engineErrorWrapped", func(t *testing.T) {
		noCreate := DefaultConfig()
		noCreate.CreatePaths = false
		_, err := p.SetFromParsed(pj, "missing.deep", 1, noCreate)
		if err == nil || !strings.Contains(err.Error(), "path not found") {
			t.Fatalf("missing-path SetFromParsed err = %v, want the wrapped engine error", err)
		}
	})
}
