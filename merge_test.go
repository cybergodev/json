package json

import (
	"errors"
	"strconv"
	"strings"
	"testing"
)

// mergeModeConfig creates a Config with the specified MergeMode for testing
func mergeModeConfig(mode MergeMode) Config {
	cfg := DefaultConfig()
	cfg.MergeMode = mode
	return cfg
}

// numericEqual adapts the shared equalValues comparator (iterator_test.go) to the merge tests'
// expected-float64 call shape: parsed numbers arrive as the library's Number type, so comparison
// goes through the numeric widening.
func numericEqual(got any, expected float64) bool {
	return equalValues(got, expected)
}

// parseResult parses JSON string to map using the library's decoder
func parseResult(t *testing.T, result string) map[string]any {
	t.Helper()
	decoder := newNumberPreservingDecoder(true)
	data, err := decoder.decodeToAny(result)
	if err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	resultMap, ok := data.(map[string]any)
	if !ok {
		t.Fatalf("result is not an object, got %T", data)
	}
	return resultMap
}

// ============================================================================
// MergeJSON TESTS
// ============================================================================

// TestMergeJSON_Modes consolidates the former single-case tests (Union,
// NestedObjects, NestedIntersectionMode, MergeMany_Intersection,
// MergeMany_Difference) into one table over the mode × arity matrix; each row
// verifies the exact surviving keys and values.
func TestMergeJSON_Modes(t *testing.T) {
	tests := []struct {
		name   string
		run    func(t *testing.T) (string, error)
		verify func(t *testing.T, m map[string]any)
	}{
		{"union contributes all keys, override wins", func(t *testing.T) (string, error) {
			return MergeJSON(`{"a": 1, "b": 2}`, `{"b": 3, "c": 4}`)
		}, func(t *testing.T, m map[string]any) {
			if !numericEqual(m["a"], 1) || !numericEqual(m["b"], 3) || !numericEqual(m["c"], 4) {
				t.Errorf("a/b/c = %v/%v/%v, want 1/3/4 (b overridden)", m["a"], m["b"], m["c"])
			}
		}},
		{"union deep-merges nested objects", func(t *testing.T) (string, error) {
			return MergeJSON(`{"db": {"host": "localhost", "port": 3306}}`, `{"db": {"port": 5432, "ssl": true}}`)
		}, func(t *testing.T, m map[string]any) {
			db, ok := m["db"].(map[string]any)
			if !ok {
				t.Fatalf("db = %v (%T), want an object", m["db"], m["db"])
			}
			if db["host"].(string) != "localhost" {
				t.Errorf("db.host = %v, want localhost (survives)", db["host"])
			}
			if !numericEqual(db["port"], 5432) {
				t.Errorf("db.port = %v, want 5432 (overridden)", db["port"])
			}
			if db["ssl"].(bool) != true {
				t.Errorf("db.ssl = %v, want true (added)", db["ssl"])
			}
		}},
		{"intersection keeps only recursively common keys", func(t *testing.T) (string, error) {
			base := `{"common": {"a": 1, "b": 2}, "onlyA": 1}`
			override := `{"common": {"a": 10, "c": 3}, "onlyB": 2}`
			return MergeJSON(base, override, mergeModeConfig(MergeIntersection))
		}, func(t *testing.T, m map[string]any) {
			if len(m) != 1 {
				t.Errorf("top level = %v, want only \"common\"", m)
			}
			common, ok := m["common"].(map[string]any)
			if !ok {
				t.Fatalf("common = %v (%T), want an object", m["common"], m["common"])
			}
			if len(common) != 1 || !numericEqual(common["a"], 10) {
				t.Errorf("common = %v, want only a=10 (override wins)", common)
			}
		}},
		{"MergeMany intersection keeps keys in every operand", func(t *testing.T) (string, error) {
			return MergeMany([]string{
				`{"a": 1, "b": 2, "c": 3}`,
				`{"b": 20, "c": 30, "d": 40}`,
				`{"b": 200, "c": 300, "e": 500}`,
			}, mergeModeConfig(MergeIntersection))
		}, func(t *testing.T, m map[string]any) {
			if len(m) != 2 || !numericEqual(m["b"], 200) || !numericEqual(m["c"], 300) {
				t.Errorf("result = %v, want b=200, c=300 (last operand wins)", m)
			}
		}},
		{"MergeMany difference keeps keys unique to the first operand", func(t *testing.T) (string, error) {
			return MergeMany([]string{
				`{"a": 1, "b": 2, "c": 3}`,
				`{"b": 2, "d": 4}`,
			}, mergeModeConfig(MergeDifference))
		}, func(t *testing.T, m map[string]any) {
			if len(m) != 2 || !numericEqual(m["a"], 1) || !numericEqual(m["c"], 3) {
				t.Errorf("result = %v, want a=1, c=3", m)
			}
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := tt.run(t)
			if err != nil {
				t.Fatalf("merge error: %v", err)
			}
			tt.verify(t, parseResult(t, result))
		})
	}
}

// TestMergeJSON_InputValidation consolidates the former TestMergeJSON_InvalidJSON
// and TestMergeJSON_NonObject tables (plus TestMergeMany_InvalidJSON): both merge entry points
// decode each argument and require a JSON object, rejecting unparseable input
// and non-object documents alike.
func TestMergeJSON_InputValidation(t *testing.T) {
	tests := []struct {
		name     string
		base     string
		override string
		wantErr  bool
	}{
		{"invalid base", `{invalid}`, `{"a":1}`, true},
		{"invalid override", `{"a":1}`, `{invalid}`, true},
		{"both invalid", `{invalid}`, `{invalid}`, true},
		{"both valid", `{"a":1}`, `{"b":2}`, false},
		{"base is array", `[1,2]`, `{"a":1}`, true},
		{"override is array", `{"a":1}`, `[1,2]`, true},
		{"both arrays", `[1,2]`, `[3,4]`, true},
		{"base is primitive", `"hello"`, `{"a":1}`, true},
		{"override is primitive", `{"a":1}`, `"hello"`, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := MergeJSON(tt.base, tt.override)
			if (err != nil) != tt.wantErr {
				t.Errorf("MergeJSON() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}

	// MergeMany applies the same decode/object gates at every fold step, not
	// just the first argument.
	if _, err := MergeMany([]string{`{"a":1}`, `{invalid}`, `{"c":3}`}); err == nil {
		t.Error("MergeMany must reject an invalid document mid-fold")
	}
}

// TestMergeJSON_PublicSemantics pins MergeJSON/MergeMany value semantics on the default union
// mode's edge shapes (against internal.DeepMergeWithMode): an override null replaces the base
// value, a same-key type conflict replaces wholesale (no cross-type deep merge), empty objects
// are identity operands, and MergeMany deep-merges nested objects across the whole fold.
func TestMergeJSON_PublicSemantics(t *testing.T) {
	t.Run("override null replaces base value", func(t *testing.T) {
		result, err := MergeJSON(`{"a":1}`, `{"a":null}`)
		if err != nil {
			t.Fatalf("MergeJSON() error: %v", err)
		}
		resultMap := parseResult(t, result)
		v, ok := resultMap["a"]
		if !ok {
			t.Fatalf(`key "a" missing from result %s`, result)
		}
		if v != nil {
			t.Errorf("a = %v (%T), want null (override wins)", v, v)
		}
	})

	t.Run("array replaces object on same key", func(t *testing.T) {
		result, err := MergeJSON(`{"a":{"x":1}}`, `{"a":[1,2]}`)
		if err != nil {
			t.Fatalf("MergeJSON() error: %v", err)
		}
		resultMap := parseResult(t, result)
		arr, ok := resultMap["a"].([]any)
		if !ok || len(arr) != 2 {
			t.Errorf("a = %v (%T), want the override array [1,2] (type conflict replaces wholesale)", resultMap["a"], resultMap["a"])
		}
	})

	t.Run("object replaces array on same key", func(t *testing.T) {
		result, err := MergeJSON(`{"a":[1,2]}`, `{"a":{"x":1}}`)
		if err != nil {
			t.Fatalf("MergeJSON() error: %v", err)
		}
		resultMap := parseResult(t, result)
		obj, ok := resultMap["a"].(map[string]any)
		if !ok || !numericEqual(obj["x"], 1) {
			t.Errorf("a = %v (%T), want the override object {\"x\":1}", resultMap["a"], resultMap["a"])
		}
	})

	t.Run("empty operands are identity elements", func(t *testing.T) {
		result, err := MergeJSON(`{}`, `{"a":1}`)
		if err != nil {
			t.Fatalf("MergeJSON() error: %v", err)
		}
		if m := parseResult(t, result); !numericEqual(m["a"], 1) {
			t.Errorf("{} + {\"a\":1} = %v, want {\"a\":1}", result)
		}

		result, err = MergeJSON(`{"a":1}`, `{}`)
		if err != nil {
			t.Fatalf("MergeJSON() error: %v", err)
		}
		if m := parseResult(t, result); !numericEqual(m["a"], 1) {
			t.Errorf("{\"a\":1} + {} = %v, want {\"a\":1}", result)
		}

		result, err = MergeJSON(`{}`, `{}`)
		if err != nil {
			t.Fatalf("MergeJSON() error: %v", err)
		}
		if m := parseResult(t, result); len(m) != 0 {
			t.Errorf("{} + {} = %s, want an empty object", result)
		}
	})

	t.Run("MergeMany deep-merges nested objects", func(t *testing.T) {
		result, err := MergeMany([]string{
			`{"db":{"host":"localhost","port":3306}}`,
			`{"db":{"port":5432,"ssl":true}}`,
			`{"db":{"ssl":false,"user":"admin"}}`,
		})
		if err != nil {
			t.Fatalf("MergeMany() error: %v", err)
		}
		resultMap := parseResult(t, result)
		db, ok := resultMap["db"].(map[string]any)
		if !ok {
			t.Fatalf("db = %v (%T), want an object", resultMap["db"], resultMap["db"])
		}
		// host survives from the first operand; port and ssl are last-wins;
		// user is added by the final operand — all inside the nested object.
		if db["host"].(string) != "localhost" {
			t.Errorf("db.host = %v, want localhost", db["host"])
		}
		if !numericEqual(db["port"], 5432) {
			t.Errorf("db.port = %v, want 5432 (second operand wins)", db["port"])
		}
		if db["ssl"].(bool) != false {
			t.Errorf("db.ssl = %v, want false (third operand wins)", db["ssl"])
		}
		if db["user"].(string) != "admin" {
			t.Errorf("db.user = %v, want admin", db["user"])
		}
	})
}

// ============================================================================
// MergeJSON with Mode TESTS
// ============================================================================

func TestMergeJSON_IntersectionMode(t *testing.T) {
	tests := []struct {
		name         string
		base         string
		override     string
		expectedKeys []string
		checkValues  map[string]float64
	}{
		{
			name:         "no common keys",
			base:         `{"a": 1}`,
			override:     `{"b": 2}`,
			expectedKeys: []string{},
			checkValues:  map[string]float64{},
		},
		{
			name:         "some common keys",
			base:         `{"a": 1, "b": 2, "c": 3}`,
			override:     `{"b": 20, "c": 30, "d": 40}`,
			expectedKeys: []string{"b", "c"},
			checkValues:  map[string]float64{"b": 20, "c": 30},
		},
		{
			name:         "all common keys",
			base:         `{"a": 1, "b": 2}`,
			override:     `{"a": 10, "b": 20}`,
			expectedKeys: []string{"a", "b"},
			checkValues:  map[string]float64{"a": 10, "b": 20},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := MergeJSON(tt.base, tt.override, mergeModeConfig(MergeIntersection))
			if err != nil {
				t.Fatalf("MergeJSON() error: %v", err)
			}

			resultMap := parseResult(t, result)

			// Compare lengths first
			if len(resultMap) != len(tt.expectedKeys) {
				t.Errorf("expected %d keys, got %d", len(tt.expectedKeys), len(resultMap))
				return
			}

			// Compare values
			for k, v := range tt.checkValues {
				if !numericEqual(resultMap[k], v) {
					t.Errorf("key %s: expected %v, got %v", k, v, resultMap[k])
				}
			}
		})
	}
}

func TestMergeJSON_DifferenceMode(t *testing.T) {
	tests := []struct {
		name         string
		base         string
		override     string
		expectedKeys []string
		checkValues  map[string]float64
	}{
		{
			name:         "no overlap",
			base:         `{"a": 1, "b": 2}`,
			override:     `{"c": 3, "d": 4}`,
			expectedKeys: []string{"a", "b"},
			checkValues:  map[string]float64{"a": 1, "b": 2},
		},
		{
			name:         "some overlap",
			base:         `{"a": 1, "b": 2, "c": 3}`,
			override:     `{"b": 2, "d": 4}`,
			expectedKeys: []string{"a", "c"},
			checkValues:  map[string]float64{"a": 1, "c": 3},
		},
		{
			name:         "full overlap",
			base:         `{"a": 1, "b": 2}`,
			override:     `{"a": 1, "b": 2}`,
			expectedKeys: []string{},
			checkValues:  map[string]float64{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := MergeJSON(tt.base, tt.override, mergeModeConfig(MergeDifference))
			if err != nil {
				t.Fatalf("MergeJSON() error: %v", err)
			}

			resultMap := parseResult(t, result)

			// Compare lengths
			if len(resultMap) != len(tt.expectedKeys) {
				t.Errorf("expected %d keys, got %d: %v", len(tt.expectedKeys), len(resultMap), resultMap)
				return
			}

			// Compare values
			for k, v := range tt.checkValues {
				if !numericEqual(resultMap[k], v) {
					t.Errorf("key %s: expected %v, got %v", k, v, resultMap[k])
				}
			}
		})
	}
}

func TestMergeJSON_NestedIntersectionMode(t *testing.T) {
	base := `{
		"common": {"a": 1, "b": 2},
		"onlyA": 1
	}`
	override := `{
		"common": {"a": 10, "c": 3},
		"onlyB": 2
	}`

	result, err := MergeJSON(base, override, mergeModeConfig(MergeIntersection))
	if err != nil {
		t.Fatalf("MergeJSON() error: %v", err)
	}

	resultMap := parseResult(t, result)

	// Only "common" should exist (it's the only common key at top level)
	if len(resultMap) != 1 {
		t.Errorf("expected 1 key, got %d: %v", len(resultMap), resultMap)
	}

	common := resultMap["common"].(map[string]any)
	// In nested object, only "a" is common
	if len(common) != 1 {
		t.Errorf("expected 1 key in common, got %d: %v", len(common), common)
	}
	if !numericEqual(common["a"], 10) {
		t.Errorf("expected common.a=10, got %v", common["a"])
	}
}

// ============================================================================
// MergeMany TESTS
// ============================================================================

// TestMergeMany_UnionAndOverride merges the former TestMergeMany_Union
// and TestMergeMany_WithOverride tables: union mode contributes every key from every operand,
// and conflicting keys resolve last-wins across the fold.
func TestMergeMany_UnionAndOverride(t *testing.T) {
	tests := []struct {
		name       string
		jsons      []string
		wantKeys   int
		wantValues map[string]float64
	}{
		{
			name:       "disjoint keys union",
			jsons:      []string{`{"a": 1}`, `{"b": 2}`, `{"c": 3}`},
			wantKeys:   3,
			wantValues: nil,
		},
		{
			name:       "overlapping keys last-wins",
			jsons:      []string{`{"a": 1, "b": 1}`, `{"b": 2}`, `{"b": 3, "c": 3}`},
			wantKeys:   3,
			wantValues: map[string]float64{"a": 1, "b": 3, "c": 3},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := MergeMany(tt.jsons)
			if err != nil {
				t.Fatalf("MergeMany() error: %v", err)
			}

			resultMap := parseResult(t, result)

			if len(resultMap) != tt.wantKeys {
				t.Errorf("expected %d keys, got %d: %v", tt.wantKeys, len(resultMap), resultMap)
			}
			for k, v := range tt.wantValues {
				if !numericEqual(resultMap[k], v) {
					t.Errorf("expected %s=%v, got %v", k, v, resultMap[k])
				}
			}
		})
	}
}

// TestMergeMany_Intersection / TestMergeMany_Difference folded into
// TestMergeJSON_Modes (FIX-001 consolidation: single mode × arity matrix).

func TestMergeMany_InsufficientArgs(t *testing.T) {
	_, err := MergeMany(nil)
	if err == nil {
		t.Error("expected error for 0 arguments")
	}

	_, err = MergeMany([]string{`{"a":1}`})
	if err == nil {
		t.Error("expected error for 1 argument")
	}
}

// ============================================================================
// MergeJSONWithArrays TESTS
// ============================================================================

func TestMergeJSONWithArrays(t *testing.T) {
	tests := []struct {
		name     string
		base     string
		override string
		mode     MergeMode
		checkLen int
	}{
		{"union arrays", `{"arr": [1, 2]}`, `{"arr": [2, 3]}`, MergeUnion, 3},
		{"intersection arrays", `{"arr": [1, 2, 3]}`, `{"arr": [2, 3, 4]}`, MergeIntersection, 2},
		{"difference arrays", `{"arr": [1, 2, 3]}`, `{"arr": [2, 3, 4]}`, MergeDifference, 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := MergeJSON(tt.base, tt.override, mergeModeConfig(tt.mode))
			if err != nil {
				t.Fatalf("MergeJSON() error: %v", err)
			}

			resultMap := parseResult(t, result)

			arr := resultMap["arr"].([]any)
			if len(arr) != tt.checkLen {
				t.Errorf("expected array length %d, got %d: %v", tt.checkLen, len(arr), arr)
			}
		})
	}
}

// TestCompareJSON_Matrix covers CompareJSON's discrimination branches:
// deep object diffs, array shape/order, type mismatches, numeric equivalence
// across int/float, null handling, and invalid-input errors.
func TestCompareJSON_Matrix(t *testing.T) {
	cases := []struct {
		name    string
		a, b    string
		wantEq  bool
		wantErr bool
	}{
		{"identical nested", `{"a":{"b":[1,{"c":2}]}}`, `{"a":{"b":[1,{"c":2}]}}`, true, false},
		{"deep value diff", `{"a":{"b":1}}`, `{"a":{"b":2}}`, false, false},
		{"key present only in a", `{"a":1,"b":2}`, `{"a":1}`, false, false},
		{"key present only in b", `{"a":1}`, `{"a":1,"b":2}`, false, false},
		{"array length diff", `[1,2]`, `[1,2,3]`, false, false},
		{"array order matters", `[1,2]`, `[2,1]`, false, false},
		{"type mismatch", `{"v":1}`, `{"v":"1"}`, false, false},
		{"int vs float equal", `{"v":1}`, `{"v":1.0}`, true, false},
		{"null vs missing key", `{"v":null}`, `{}`, false, false},
		{"null vs object", `{"v":null}`, `{"v":{}}`, false, false},
		{"empty containers differ by type", `[]`, `{}`, false, false},
		{"scalars equal", `42`, `42`, true, false},
		{"scalars differ", `"x"`, `"y"`, false, false},
		{"invalid left", `{invalid}`, `{}`, false, true},
		{"invalid right", `{}`, `{invalid}`, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eq, err := CompareJSON(tc.a, tc.b)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("CompareJSON(%s, %s) must error, got eq=%v", tc.a, tc.b, eq)
				}
				return
			}
			if err != nil {
				t.Fatalf("CompareJSON(%s, %s): %v", tc.a, tc.b, err)
			}
			if eq != tc.wantEq {
				t.Errorf("CompareJSON(%s, %s) = %v, want %v", tc.a, tc.b, eq, tc.wantEq)
			}
		})
	}
}

// ============================================================================
// Merge essential DoS-floor limits (GEN-001 must-fix)
// ============================================================================

// mergeNestedObject builds a {"k":{"k":...1...}} document nested `depth` deep.
func mergeNestedObject(depth int) string {
	var b strings.Builder
	for i := 0; i < depth; i++ {
		b.WriteString(`{"k":`)
	}
	b.WriteString(`1`)
	for i := 0; i < depth; i++ {
		b.WriteString(`}`)
	}
	return b.String()
}

// mergeWideObject builds an object with `keys` distinct keys.
func mergeWideObject(keys int) string {
	var b strings.Builder
	b.WriteString(`{`)
	for i := 0; i < keys; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`"k`)
		b.WriteString(strconv.Itoa(i))
		b.WriteString(`":1`)
	}
	b.WriteString(`}`)
	return b.String()
}

// TestMergeJSON_EssentialLimits pins the GEN-001 must-fix: the merge family previously decoded
// inputs with no size, depth, or container caps, so a document Get rejects for those limits
// merged freely. Essential violations keep their sentinels through the argument-position
// / index wraps.
func TestMergeJSON_EssentialLimits(t *testing.T) {
	t.Run("SizeLimitSecondArgument", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxJSONSize = 32
		big := `{"` + strings.Repeat("a", 40) + `":1}`
		_, err := MergeJSON(`{"a":1}`, big, cfg)
		if !errors.Is(err, ErrSizeLimit) {
			t.Fatalf("err = %v, want ErrSizeLimit", err)
		}
		if !strings.Contains(err.Error(), "second argument") {
			t.Errorf("error text %q should name the argument position", err.Error())
		}
	})

	t.Run("DepthLimit", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxNestingDepthSecurity = 5
		deep := mergeNestedObject(7)
		_, err := MergeJSON(deep, deep, cfg)
		if !errors.Is(err, ErrDepthLimit) {
			t.Fatalf("err = %v, want ErrDepthLimit", err)
		}
	})

	t.Run("ContainerCaps", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxObjectKeys = 4
		_, err := MergeJSON(mergeWideObject(6), `{"x":1}`, cfg)
		if !errors.Is(err, ErrSizeLimit) { // container violations surface as ErrSizeLimit
			t.Fatalf("err = %v, want ErrSizeLimit (container cap)", err)
		}
	})

	t.Run("WithinLimitsStillMerges", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxJSONSize = 32
		got, err := MergeJSON(`{"a":1}`, `{"b":2}`, cfg)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(got, `"b":2`) {
			t.Errorf("merge result %q missing b", got)
		}
	})

	t.Run("BakedLimitsGovernNoCfg", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxJSONSize = 16
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()
		big := `{"` + strings.Repeat("b", 32) + `":1}`
		_, err = p.MergeJSON(`{"a":1}`, big)
		if !errors.Is(err, ErrSizeLimit) {
			t.Fatalf("err = %v, want ErrSizeLimit from the baked MaxJSONSize (no-cfg call)", err)
		}
	})

	t.Run("MergeManyIndexWrap", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxJSONSize = 32
		docs := []string{`{"a":1}`, `{"b":2}`, `{"` + strings.Repeat("c", 40) + `":1}`}
		_, err := MergeMany(docs, cfg)
		if !errors.Is(err, ErrSizeLimit) {
			t.Fatalf("err = %v, want ErrSizeLimit", err)
		}
		if !strings.Contains(err.Error(), "index 3") {
			t.Errorf("error text %q should identify failing index 3", err.Error())
		}
	})

	t.Run("EmptyInputIsInvalidJSON", func(t *testing.T) {
		// The essential floor rejects an empty input with the package
		// sentinel; previously it surfaced as a decoder syntax error.
		_, err := MergeJSON("", `{"a":1}`)
		if !errors.Is(err, ErrInvalidJSON) {
			t.Fatalf("err = %v, want ErrInvalidJSON", err)
		}
	})
}
