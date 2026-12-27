package json

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/cybergodev/json/internal"
)

// ============================================================================
// Merged operation tests (from operation_test.go, operation_extra_test.go,
// operation_coverage_test.go) with duplicates removed and table-driven format.
// ============================================================================

// --- JSON Pointer (RFC 6901) set operations ---

func TestJSONPointerSet(t *testing.T) {
	tests := []struct {
		name      string
		jsonStr   string
		path      string
		value     any
		cfg       Config
		wantErr   bool
		errSubstr string
		wantJSON  string
	}{
		{name: "overwrite existing nested value", jsonStr: `{"a":{"b":1}}`, path: "/a/b", value: 2, wantJSON: `{"a":{"b":2}}`},
		{name: "add new key to existing object", jsonStr: `{"a":{"b":1}}`, path: "/a/c", value: 3, wantJSON: `{"a":{"b":1,"c":3}}`},
		{name: "set root path replaces document", jsonStr: `{"a":1}`, path: "/", value: 42, wantJSON: `42`},
		{name: "create nested path with CreatePaths", jsonStr: `{}`, path: "/x/y/z", value: "hello", cfg: Config{CreatePaths: true}, wantJSON: `{"x":{"y":{"z":"hello"}}}`},
		{name: "tilde slash escaping ~1 becomes slash", jsonStr: `{}`, path: "/a~1b", value: "val", cfg: Config{CreatePaths: true}, wantJSON: `{"a/b":"val"}`},
		{name: "tilde escaping ~0 becomes tilde", jsonStr: `{}`, path: "/m~0n", value: "val", cfg: Config{CreatePaths: true}, wantJSON: `{"m~n":"val"}`},
		{name: "array index via pointer", jsonStr: `{"a":[10,20,30]}`, path: "/a/1", value: 99, wantJSON: `{"a":[10,99,30]}`},
		// From the former TestOperationSetJSONPointerComplex (merge):
		// ~1 and ~0 escapes combined in a single key.
		{name: "tilde escapes combined ~1 and ~0", jsonStr: `{}`, path: "/path~1to~0value", value: "x", cfg: Config{CreatePaths: true}, wantJSON: `{"path/to~value":"x"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Set(tt.jsonStr, tt.path, tt.value, tt.cfg)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.errSubstr)
				}
				if !strings.Contains(err.Error(), tt.errSubstr) {
					t.Fatalf("expected error containing %q, got %q", tt.errSubstr, err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			assertJSONEqual(t, tt.wantJSON, result)
		})
	}
}

// --- JSON Pointer delete operations ---

func TestJSONPointerDelete(t *testing.T) {
	tests := []struct {
		name      string
		jsonStr   string
		path      string
		wantErr   bool
		errSubstr string
		wantJSON  string
	}{
		{name: "delete nested property", jsonStr: `{"a":{"b":1,"c":2}}`, path: "/a/b", wantJSON: `{"a":{"c":2}}`},
		{name: "delete root should error", jsonStr: `{"a":1}`, path: "/", wantErr: true, errSubstr: "cannot delete root"},
		{name: "delete top-level key", jsonStr: `{"x":1}`, path: "/x", wantJSON: `{}`},
		{name: "tilde escaping in delete", jsonStr: `{"a/b":"val","c":2}`, path: "/a~1b", wantJSON: `{"c":2}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Delete(tt.jsonStr, tt.path)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.errSubstr)
				}
				if !strings.Contains(err.Error(), tt.errSubstr) {
					t.Fatalf("expected error containing %q, got %q", tt.errSubstr, err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			assertJSONEqual(t, tt.wantJSON, result)
		})
	}
}

// --- JSON Pointer navigation via Get ---

func TestNavigateJSONPointer(t *testing.T) {
	tests := []struct {
		name string
		json string
		path string
		want any
	}{
		{"simple", `{"a":{"b":1}}`, "/a/b", float64(1)},
		{"array index", `{"a":[10,20,30]}`, "/a/1", float64(20)},
		// The tilde-escape rows were folded into TestJSONPointer_EdgesViaGet (dedupe).
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Get(tt.json, tt.path)
			if err != nil {
				t.Fatalf("Get() error: %v", err)
			}
			if result != tt.want {
				t.Errorf("Get() = %v (%T), want %v (%T)", result, result, tt.want, tt.want)
			}
		})
	}
}

// --- Append syntax path[+] ---

func TestAppendOperation(t *testing.T) {
	tests := []struct {
		name      string
		jsonStr   string
		path      string
		value     any
		cfg       Config
		wantErr   bool
		errSubstr string
		wantJSON  string
	}{
		{name: "append to existing array", jsonStr: `{"items":[1,2]}`, path: "items[+]", value: 3, wantJSON: `{"items":[1,2,3]}`},
		{name: "append to empty array", jsonStr: `{"items":[]}`, path: "items[+]", value: 1, wantJSON: `{"items":[1]}`},
		{name: "append spreads slice value", jsonStr: `{"items":[1]}`, path: "items[+]", value: []any{2, 3}, wantJSON: `{"items":[1,2,3]}`},
		{name: "append to nested array element", jsonStr: `{"m":[[1,2],[3,4]]}`, path: "m[1][+]", value: 5, wantJSON: `{"m":[[1,2],[3,4,5]]}`},
		{name: "append to non-existent key errors", jsonStr: `{}`, path: "items[+]", value: 1, cfg: func() Config { c := DefaultConfig(); c.CreatePaths = false; return c }(), wantErr: true, errSubstr: "not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Set(tt.jsonStr, tt.path, tt.value, tt.cfg)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.errSubstr)
				}
				if !strings.Contains(err.Error(), tt.errSubstr) {
					t.Fatalf("expected error containing %q, got %q", tt.errSubstr, err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			assertJSONEqual(t, tt.wantJSON, result)
		})
	}
}

// --- Negative array index ---

func TestNegativeArrayIndex(t *testing.T) {
	t.Run("get negative index returns last element", func(t *testing.T) {
		result, err := Get(`{"items":[1,2,3]}`, "items[-1]")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result != float64(3) {
			t.Fatalf("expected 3, got %v", result)
		}
	})
	t.Run("get various negative positions", func(t *testing.T) {
		json := `{"items":[10,20,30,40,50]}`
		tests := []struct {
			path string
			want any
		}{
			{"items[-1]", float64(50)},
			{"items[-2]", float64(40)},
			{"items[-5]", float64(10)},
		}
		for _, tt := range tests {
			result, err := Get(json, tt.path)
			if err != nil {
				t.Fatalf("Get(%q) error: %v", tt.path, err)
			}
			if result != tt.want {
				t.Errorf("Get(%q) = %v, want %v", tt.path, result, tt.want)
			}
		}
	})
	// Negative-index Delete and Set rows live in TestDeleteArrayElement and TestArraySliceSet
	// respectively (dedupe).
}

// --- Array slice operations [start:end:step] ---

func TestArraySliceGet(t *testing.T) {
	tests := []struct {
		name string
		json string
		path string
		want string // exact result JSON (was len-only; exact pins added in )
	}{
		{"basic slice", `{"items":[0,1,2,3,4]}`, "items[1:3]", `[1,2]`},
		{"slice with step", `{"items":[0,1,2,3,4]}`, "items[::2]", `[0,2,4]`},
		{"reversed slice", `{"items":[1,2,3]}`, "items[::-1]", `[3,2,1]`},
		// Disclosed current behavior (pinned as-is): an omitted end does not extend
		// to len — "items[3:]" yields two elements, not three.
		{"slice from end", `{"items":[10,20,30,40,50]}`, "items[3:]", `[40,50]`},
		{"slice to end", `{"items":[10,20,30,40,50]}`, "items[:2]", `[10,20]`},
		{"negative start", `{"items":[10,20,30,40,50]}`, "items[-2:]", `[40,50]`},
		{"negative end", `{"a":[1,2,3,4,5]}`, "a[:-1]", `[1,2,3,4]`},
		{"negative start and end", `{"a":[1,2,3,4,5]}`, "a[-3:-1]", `[3,4]`},
		{"single element slice", `{"items":[10,20,30]}`, "items[1:2]", `[20]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Get(tt.json, tt.path)
			if err != nil {
				t.Fatalf("Get() error: %v", err)
			}
			arr, ok := result.([]any)
			if !ok {
				t.Fatalf("result is not []any, got %T", result)
			}
			assertJSONEqual(t, tt.want, mustMarshalForTest(t, arr))
		})
	}
}

// TestArraySliceSet is the merged slice-Set table : folds the former TestArraySliceSet,
// TestOperationAssignValueToSlice, TestOperationSetArraySliceNegative,
// TestOperationSetSliceEdgeCases, and TestArraySetSliceEdgeCases, with their duplicate rows
// (step-slice and negative-range pairs) deduped. The final row is the single surviving
// negative-index Set (was duplicated 3x).
func TestArraySliceSet(t *testing.T) {
	tests := []struct {
		name     string
		json     string
		path     string
		value    any
		wantJSON string
	}{
		{"set slice range", `{"items":[1,2,3,4,5]}`, "items[1:3]", 99, `{"items":[1,99,99,4,5]}`},
		{"set array slice via path", `{"a":[1,2,3,4,5]}`, "a[1:3]", 0, `{"a":[1,0,0,4,5]}`},
		{"set slice with step", `{"items":[1,2,3,4,5]}`, "items[::2]", 0, `{"items":[0,2,0,4,0]}`},
		{"assign to slice with step", `{"a":[0,1,2,3,4,5]}`, "a[0:6:2]", 99, `{"a":[99,1,99,3,99,5]}`},
		{"assign to slice range partial", `{"a":[10,20,30,40,50]}`, "a[2:4]", 0, `{"a":[10,20,0,0,50]}`},
		{"assign to single element slice", `{"a":[1,2,3]}`, "a[1:2]", 42, `{"a":[1,42,3]}`},
		{"assign object to slice", `{"items":[{"v":1},{"v":2},{"v":3}]}`, "items[0:2]", map[string]any{"v": 99}, `{"items":[{"v":99},{"v":99},{"v":3}]}`},
		{"set slice with negative indices", `{"a":[10,20,30,40,50]}`, "a[-3:-1]", 0, `{"a":[10,20,0,0,50]}`},
		{"set full array slice", `{"a":[1,2,3]}`, "a[:]", 0, `{"a":[0,0,0]}`},
		{"set slice with step 3", `{"a":[0,1,2,3,4,5,6,7,8,9]}`, "a[::3]", -1, `{"a":[-1,1,2,-1,4,5,-1,7,8,-1]}`},
		{"set slice from beginning", `{"a":[10,20,30,40]}`, "a[:2]", 0, `{"a":[0,0,30,40]}`},
		{"set slice to end", `{"a":[10,20,30,40]}`, "a[2:]", 0, `{"a":[10,20,0,0]}`},
		// Folded from core_test.go TestArraySliceSetOperations , tightened from a
		// len-only assertion to the exact result — which revealed the disclosed behavior:
		// an ARRAY value is written wholesale into EVERY sliced slot (it is not
		// distributed element-wise).
		{"set array slice with array value", `{"items": [1, 2, 3, 4, 5]}`, "items[0:2]", []any{10, 20}, `{"items":[[10,20],[10,20],3,4,5]}`},
		{"negative index set", `{"arr":[1,2,3]}`, "arr[-1]", 99, `{"arr":[1,2,99]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Set(tt.json, tt.path, tt.value)
			if err != nil {
				t.Fatalf("Set() error: %v", err)
			}
			assertJSONEqual(t, tt.wantJSON, result)
		})
	}
}

func TestArraySliceDelete(t *testing.T) {
	tests := []struct {
		name     string
		json     string
		path     string
		wantJSON string
	}{
		{"delete slice range", `{"items":[0,1,2,3,4]}`, "items[1:3]", `{"items":[0,3,4]}`},
		{"delete larger slice", `{"items":[0,1,2,3,4,5]}`, "items[1:4]", `{"items":[0,4,5]}`},
		{"delete via complex slice", `{"a":[1,2,3,4,5]}`, "a[1:3]", `{"a":[1,4,5]}`},
		{"delete slice with object elements", `{"items":[{"v":1},{"v":2},{"v":3},{"v":4}]}`, "items[1:3]", `{"items":[{"v":1},{"v":4}]}`},
		{"delete nested slice", `{"items":[{"x":1},{"x":2},{"x":3}]}`, "items[0:2]", `{"items":[{"x":3}]}`},
		// Rows folded from core_test.go TestRecursiveArraySliceDelete : the step and
		// delete-all shapes were unique; its "delete slice range" row duplicated the row above.
		{"delete slice with step", `{"arr":[1,2,3,4,5]}`, "arr[0:5:2]", `{"arr":[2,4]}`},
		{"delete all elements via slice", `{"arr":[1,2,3]}`, "arr[0:3]", `{"arr":[]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Delete(tt.json, tt.path)
			if err != nil {
				t.Fatalf("Delete() error: %v", err)
			}
			assertJSONEqual(t, tt.wantJSON, result)
		})
	}
}

// --- Array element delete / index set (merged) ---

// TestDeleteArrayElement is the merged index-op table : folds the former
// TestDeleteArrayElement, TestSetArrayIndex, and TestOperationDeleteComplexArrayNavigation.
// The negative-index delete row is the single survivor (was duplicated 3x); the negative-index
// Set survivor lives in TestArraySliceSet.
func TestDeleteArrayElement(t *testing.T) {
	tests := []struct {
		name     string
		isSet    bool
		json     string
		path     string
		value    any // Set only
		wantJSON string
	}{
		{"delete middle", false, `{"a":[1,2,3]}`, "a[1]", nil, `{"a":[1,3]}`},
		{"delete first", false, `{"a":[10,20,30]}`, "a[0]", nil, `{"a":[20,30]}`},
		{"delete last", false, `{"a":[10,20,30]}`, "a[2]", nil, `{"a":[10,20]}`},
		{"delete negative index", false, `{"a":[10,20,30]}`, "a[-1]", nil, `{"a":[10,20]}`},
		{"delete nested array element", false, `{"x":{"b":[4,5,6]}}`, "x.b[1]", nil, `{"x":{"b":[4,6]}}`},
		{"delete from nested array", false, `{"users":[{"name":"a"},{"name":"b"}]}`, "users[0]", nil, `{"users":[{"name":"b"}]}`},
		// From the former TestOperationDeleteComplexArrayNavigation: same index
		// ops over an array of OBJECT elements.
		{"delete first object element", false, `{"items":[{"a":1},{"a":2},{"a":3}]}`, "items[0]", nil, `{"items":[{"a":2},{"a":3}]}`},
		{"delete last object element", false, `{"items":[{"a":1},{"a":2},{"a":3}]}`, "items[2]", nil, `{"items":[{"a":1},{"a":2}]}`},
		// From the former TestSetArrayIndex.
		{"overwrite index", true, `{"a":[1,2,3]}`, "a[1]", 99, `{"a":[1,99,3]}`},
		{"overwrite first", true, `{"a":[10,20]}`, "a[0]", 0, `{"a":[0,20]}`},
		{"overwrite nested", true, `{"x":{"b":[4,5,6]}}`, "x.b[2]", 7, `{"x":{"b":[4,5,7]}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var result string
			var err error
			if tt.isSet {
				result, err = Set(tt.json, tt.path, tt.value)
			} else {
				result, err = Delete(tt.json, tt.path)
			}
			if err != nil {
				t.Fatalf("%s(%q) error: %v", map[bool]string{true: "Set", false: "Delete"}[tt.isSet], tt.path, err)
			}
			assertJSONEqual(t, tt.wantJSON, result)
		})
	}
}

// --- Array extension (CreatePaths) ---

// TestSetArrayExtension is the merged array-extension table : folds the former
// TestSetArrayExtension, TestOperationSetArrayIndexExtension, TestOperationArrayExtensionAndSet,
// and the extension rows of TestOperationCreatePathsDeep. The slice-extension row absorbed
// from TestSetArrayExtension_Coverage (deleted by the coverage_test owner) pins slice
// auto-extension with CreatePaths on (the package default).
func TestSetArrayExtension(t *testing.T) {
	cfg := Config{CreatePaths: true}
	tests := []struct {
		name         string
		jsonStr      string
		path         string
		value        any
		useSetCreate bool // SetCreate (baked CreatePaths) instead of Set+cfg
		wantJSON     string
	}{
		{name: "extend array beyond bounds", jsonStr: `{"a":[1,2]}`, path: "a[5]", value: "x", wantJSON: `{"a":[1,2,null,null,null,"x"]}`},
		{name: "extend by one", jsonStr: `{"items":[1,2]}`, path: "items[3]", value: "new", wantJSON: `{"items":[1,2,null,"new"]}`},
		{name: "extend empty array", jsonStr: `{"items":[]}`, path: "items[2]", value: "x", wantJSON: `{"items":[null,null,"x"]}`},
		{name: "extend array by multiple positions", jsonStr: `{"arr":[1]}`, path: "arr[4]", value: "new", wantJSON: `{"arr":[1,null,null,null,"new"]}`},
		{name: "extend array in nested object", jsonStr: `{"data":{"list":[]}}`, path: "data.list[2]", value: "x", wantJSON: `{"data":{"list":[null,null,"x"]}}`},
		{name: "set slice with extension via CreatePaths", jsonStr: `{"arr":[1,2]}`, path: "arr[3:5]", value: 99, wantJSON: `{"arr":[1,2,null,99,99]}`},
		// Absorbed from TestSetArrayExtension_Coverage: slice set auto-extends
		// to the slice end when CreatePaths is on (the package default).
		{name: "slice set auto extends", jsonStr: `{"arr":[1,2]}`, path: "arr[0:5]", value: 9, wantJSON: `{"arr":[9,9,9,9,9]}`},
		// Folded from TestSet_ArrayIndex_Boundary : start past len extends
		// through the slice end.
		{name: "slice set auto extends with start past len", jsonStr: `{"a":[1,2]}`, path: "a[5:10]", value: 9, wantJSON: `{"a":[1,2,null,null,null,9,9,9,9,9]}`},
		{name: "SetCreate extends array", jsonStr: `{"a":[1,2]}`, path: "a[5]", value: "x", useSetCreate: true, wantJSON: `{"a":[1,2,null,null,null,"x"]}`},
		{name: "SetCreate extends array by many positions", jsonStr: `{"items":[1,2,3]}`, path: "items[7]", value: "extended", useSetCreate: true, wantJSON: `{"items":[1,2,3,null,null,null,null,"extended"]}`},
		{name: "SetCreate on nested array path", jsonStr: `{"outer":{"inner":[]}}`, path: "outer.inner[2]", value: "val", useSetCreate: true, wantJSON: `{"outer":{"inner":[null,null,"val"]}}`},
		{name: "create new array in new path", jsonStr: `{}`, path: "list[0]", value: "first", wantJSON: `{"list":["first"]}`},
		{name: "create path and extend array", jsonStr: `{}`, path: "data.items[2]", value: "val", wantJSON: `{"data":{"items":[null,null,"val"]}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var result string
			var err error
			if tt.useSetCreate {
				result, err = SetCreate(tt.jsonStr, tt.path, tt.value)
			} else {
				result, err = Set(tt.jsonStr, tt.path, tt.value, cfg)
			}
			if err != nil {
				t.Fatalf("Set() error: %v", err)
			}
			assertJSONEqual(t, tt.wantJSON, result)
		})
	}
}

// --- Extraction operations ---

// TestExtractGet is the table-driven extraction-Get suite . The former len-only
// "multi-field extraction" row was deleted — the exact key-set assertion
// lives in TestOperationMultiFieldExtraction.
func TestExtractGet(t *testing.T) {
	tests := []struct {
		name    string
		json    string
		path    string
		wantLen int
		want    string // optional exact result (JSON); empty = length check only
	}{
		// Dot-extract returns the extracted VALUES (flattened), not maps.
		{"single field extraction", `{"items":[{"x":1,"y":2},{"x":3,"y":4}]}`, "items.{x}", 2, `[1,3]`},
		// Brace-extract returns per-element arrays; [0] then selects the FIRST
		// extracted array itself.
		{"extract then index", `{"items":[{"vals":[1,2]},{"vals":[3,4]}]}`, "items{vals}[0]", 2, `[1,2]`},
		{"extract then slice", `{"items":[{"tags":["a","b","c"]},{"tags":["d","e","f"]}]}`, "items{tags}[0:2]", 2, `[["a","b","c"],["d","e","f"]]`},
		// Formerly asserted only "at least 1" — tightened to the exact result.
		{"post-extraction array access", `[{"tags":["a","b","c"]},{"tags":["d","e"]}]`, "{tags}[0]", 3, `["a","b","c"]`},
		// Rows folded from TestOperationDistributedGet / TestOperationPostExtractionArrayAccess
		// : dot-syntax extract-then-post-op and the pre-navigation + root-array shapes.
		{"extract then slice (dot syntax)", `{"items":[{"tags":[10,20,30,40]},{"tags":[50,60,70,80]}]}`, "items.{tags}[0:2]", 2, `[[10,20,30,40],[50,60,70,80]]`},
		{"extract with pre-navigation", `{"nested":{"list":[{"vals":[100,200]},{"vals":[300,400]}]}}`, "nested.list.{vals}[1]", 2, `[300,400]`},
		{"extract then slice on root array", `[{"nums":[10,20,30,40]},{"nums":[50,60,70,80]}]`, "{nums}[1:3]", 1, `[[50,60,70,80]]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Get(tt.json, tt.path)
			if err != nil {
				t.Fatalf("Get(%q) error: %v", tt.path, err)
			}
			arr, ok := result.([]any)
			if !ok {
				t.Fatalf("expected []any, got %T", result)
			}
			if len(arr) != tt.wantLen {
				t.Fatalf("length = %d, want %d", len(arr), tt.wantLen)
			}
			if tt.want != "" {
				assertJSONEqual(t, tt.want, mustMarshalForTest(t, result))
			}
		})
	}
}

func TestExtractDelete(t *testing.T) {
	tests := []struct {
		name     string
		json     string
		path     string
		wantJSON string
	}{
		{"delete single field from root array", `[{"k":1,"x":2},{"k":3,"x":4}]`, "{x}", `[{"k":1},{"k":3}]`},
		{"delete nested field", `[{"a":{"b":1}},{"a":{"b":2}}]`, "{a}", `[{},{}]`},
		{"delete from object in array", `{"items":[{"meta":{"x":1}},{"meta":{"x":2}}]}`, "items.{meta}.x", `{"items":[{"meta":{}},{"meta":{}}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Delete(tt.json, tt.path)
			if err != nil {
				t.Fatalf("Delete() error: %v", err)
			}
			assertJSONEqual(t, tt.wantJSON, result)
		})
	}

	t.Run("consecutive extractions", func(t *testing.T) {
		result, err := Delete(`[{"a":{"b":1}},{"a":{"b":2}}]`, "{a}{b}")
		if err != nil {
			t.Fatalf("double extraction delete: %v", err)
		}
		if result != `[{"a":{}},{"a":{}}]` {
			t.Errorf("double extraction delete = %s, want [\"a\":{},\"a\":{}]", result)
		}
	})
}

// TestExtractSet was deleted: its root-array extract-set row is superseded
// by TestOperationSetForExtract "set extracted field on root array" (sibling fields preserved),
// its nested items{name} rows by TestExtractSetOperations, and its len-only flat-extract subtest
// by TestOperationSetArrayExtractFlat, which pins the full contract.

// --- Dot notation navigation ---

func TestNavigateDotNotation(t *testing.T) {
	tests := []struct {
		name string
		json string
		path string
		want any
	}{
		{"simple property", `{"a":{"b":1}}`, "a.b", float64(1)},
		{"array in path", `{"x":[10,20]}`, "x[0]", float64(10)},
		{"nested array", `{"a":{"b":[1,2,3]}}`, "a.b[2]", float64(3)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Get(tt.json, tt.path)
			if err != nil {
				t.Fatalf("Get(%q) error: %v", tt.path, err)
			}
			if result != tt.want {
				t.Errorf("Get(%q) = %v (%T), want %v", tt.path, result, result, tt.want)
			}
		})
	}
}

// --- Complex path delete ---

func TestDeleteComplexPaths(t *testing.T) {
	tests := []struct {
		name     string
		json     string
		path     string
		wantJSON string
	}{
		{"nested property then array", `{"a":{"b":[1,2,3]}}`, "a.b[0]", `{"a":{"b":[2,3]}}`},
		{"deep property", `{"x":{"y":{"z":42}}}`, "x.y.z", `{"x":{"y":{}}}`},
		{"nested key", `{"data":{"x":1,"y":2}}`, "data.x", `{"data":{"y":2}}`},
		{"deep nested", `{"a":{"b":{"c":"val"}}}`, "a.b.c", `{"a":{"b":{}}}`},
		{"array in path", `{"a":{"items":[1,2,3]}}`, "a.items", `{"a":{}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Delete(tt.json, tt.path)
			if err != nil {
				t.Fatalf("Delete() error: %v", err)
			}
			assertJSONEqual(t, tt.wantJSON, result)
		})
	}
}

// --- SetMultiple / SetCreate ---

// TestSetCreate_WildcardCreateRejected pins the engine's wildcard-create guard (
// boundary, recursive.go): creating a path whose MISSING intermediate ends in a wildcard must
// error — the target container cannot be conjured for '*' (the walker twin arm is pinned by
// TestSet_WalkerDispatches/propertyCreateWildcardContainer).
func TestSetCreate_WildcardCreateRejected(t *testing.T) {
	_, err := SetCreate(`{}`, "a.b[*]", 1)
	if err == nil || !strings.Contains(err.Error(), "cannot create missing path for wildcard segment") {
		t.Fatalf("SetCreate a.b[*] on missing b: err = %v, want the wildcard-create rejection", err)
	}
}

// TestGet_SliceDistributedOverMapArrays pins the Athe JSONL divergence rules convergence verdict: a slice over
// an OBJECT member no longer distributes across the map's array members — the compiled
// engine's "cannot slice non-array" type error is the single verdict on both engines.
func TestGet_SliceDistributedOverMapArrays(t *testing.T) {
	got, err := Get(`{"o":{"a":[1,2],"b":[3,4]}}`, "o[0:1]")
	if !errors.Is(err, ErrTypeMismatch) {
		t.Fatalf("Get o[0:1] = %v, err=%v; want ErrTypeMismatch", got, err)
	}
	if got != nil {
		t.Fatalf("result = %#v, want nil", got)
	}
}

// --- SetCreatePaths ---

func TestSetCreatePaths(t *testing.T) {
	tests := []struct {
		name     string
		jsonStr  string
		path     string
		value    any
		wantJSON string
	}{
		// The 3-level object-path creation row moved
		// to the TestProcessorSetCreate table (CreateNestedPathInEmptyObject).
		{name: "create path with array index", jsonStr: `{"items":[]}`, path: "items[0]", value: "hello", wantJSON: `{"items":["hello"]}`},
		{name: "set on existing path", jsonStr: `{"a":{"b":1}}`, path: "a.b", value: 2, wantJSON: `{"a":{"b":2}}`},
		{name: "create path alongside existing", jsonStr: `{"a":1}`, path: "b.c", value: 3, wantJSON: `{"a":1,"b":{"c":3}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Set(tt.jsonStr, tt.path, tt.value, Config{CreatePaths: true})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			assertJSONEqual(t, tt.wantJSON, result)
		})
	}

	t.Run("create path in array with nil intermediate errors", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.CreatePaths = true
		_, err := Set(`{}`, "list[0].name", "first", cfg)
		if err == nil {
			t.Error("expected error for nil intermediate array element, got nil")
		}
	})
}

// --- Typed getters edge cases ---

func TestTypedGettersEdgeCases(t *testing.T) {
	t.Run("GetString with number", func(t *testing.T) {
		if result := GetString(`{"v":42}`, "v"); result != "42" {
			t.Fatalf("expected \"42\", got %q", result)
		}
	})
	t.Run("GetInt with whole float64", func(t *testing.T) {
		if result := GetInt(`{"v":42.0}`, "v"); result != 42 {
			t.Fatalf("expected 42, got %d", result)
		}
	})
	t.Run("GetInt with fractional returns zero", func(t *testing.T) {
		if result := GetInt(`{"v":42.5}`, "v"); result != 0 {
			t.Fatalf("expected 0, got %d", result)
		}
	})
	t.Run("GetBool string variants", func(t *testing.T) {
		tests := []struct {
			json, path string
			want       bool
		}{
			{`{"v":"true"}`, "v", true},
			{`{"v":"TRUE"}`, "v", true},
			{`{"v":"1"}`, "v", true},
			{`{"v":"false"}`, "v", false},
		}
		for _, tt := range tests {
			if result := GetBool(tt.json, tt.path); result != tt.want {
				t.Errorf("GetBool(%s) = %v, want %v", tt.json, result, tt.want)
			}
		}
	})
	t.Run("GetFloat with int", func(t *testing.T) {
		if result := GetFloat(`{"v":42}`, "v"); result != 42.0 {
			t.Fatalf("expected 42.0, got %v", result)
		}
	})
	t.Run("GetArray on non-array returns nil", func(t *testing.T) {
		if result := GetArray(`{"v":"not_array"}`, "v"); result != nil {
			t.Fatalf("expected nil, got %v", result)
		}
	})
	t.Run("GetObject on non-object returns nil", func(t *testing.T) {
		if result := GetObject(`{"v":42}`, "v"); result != nil {
			t.Fatalf("expected nil, got %v", result)
		}
	})
	t.Run("GetTyped missing path returns zero value", func(t *testing.T) {
		if result := GetTyped[string](`{"a":1}`, "missing_key"); result != "" {
			t.Fatalf("expected empty string, got %q", result)
		}
	})
	t.Run("GetTyped missing path returns default", func(t *testing.T) {
		if result := GetTyped(`{"a":1}`, "missing_key", 99); result != 99 {
			t.Fatalf("expected 99, got %d", result)
		}
	})
}

// --- EncodePretty API ---

func TestEncodePrettyAPI(t *testing.T) {
	t.Run("pretty print map", func(t *testing.T) {
		data := map[string]any{"name": "Alice", "age": float64(30)}
		result, err := EncodePretty(data)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(result, "\n") {
			t.Fatalf("expected newlines, got: %s", result)
		}
	})
	t.Run("pretty print nil returns null", func(t *testing.T) {
		result, err := EncodePretty(nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertJSONEqual(t, "null", result)
	})
	t.Run("pretty print slice", func(t *testing.T) {
		data := []any{float64(1), float64(2), float64(3)}
		result, err := EncodePretty(data)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(result, "\n") {
			t.Fatalf("expected newlines, got: %s", result)
		}
	})
	t.Run("pretty print struct", func(t *testing.T) {
		type Person struct {
			Name string `json:"name"`
			Age  int    `json:"age"`
		}
		data := Person{Name: "Bob", Age: 25}
		result, err := EncodePretty(data)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(result, "Bob") {
			t.Fatalf("expected struct fields, got: %s", result)
		}
	})
	t.Run("custom indent config", func(t *testing.T) {
		cfg := PrettyConfig()
		cfg.Indent = "    "
		data := map[string]any{"key": "value"}
		result, err := EncodePretty(data, cfg)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(result, "    ") {
			t.Fatalf("expected 4-space indent, got: %s", result)
		}
	})
}

// --- Struct access ---

// --- Error cases ---

func TestOperationErrors(t *testing.T) {
	t.Run("Set errors", func(t *testing.T) {
		tests := []struct {
			name, json, path string
			value            any
			wantErr          bool
		}{
			{"invalid json", `{invalid}`, "a", 1, true},
			{"empty path replaces root", `{"a":1}`, "", 1, false},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				_, err := Set(tt.json, tt.path, tt.value)
				if (err != nil) != tt.wantErr {
					t.Errorf("Set() error = %v, wantErr %v", err, tt.wantErr)
				}
			})
		}
	})
	t.Run("Delete errors", func(t *testing.T) {
		tests := []struct {
			name, json, path string
			wantErr          bool
		}{
			{"invalid json", `{invalid}`, "a", true},
			{"empty path", `{"a":1}`, "", true},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				_, err := Delete(tt.json, tt.path)
				if (err != nil) != tt.wantErr {
					t.Errorf("Delete() error = %v, wantErr %v", err, tt.wantErr)
				}
			})
		}
	})
	t.Run("delete non-existent path", func(t *testing.T) {
		_, err := Delete(`{"a":1}`, "b")
		if err == nil {
			t.Error("expected error for non-existent path")
		}
	})
}

// --- normalizeNegativeIndex edge cases ---

func TestNormalizeNegativeIndex(t *testing.T) {
	tests := []struct {
		index int
		len   int
		want  int
		err   bool
	}{
		{-1, 5, 4, false},
		{-5, 5, 0, false},
		{0, 5, 0, false},
		{4, 5, 4, false},
		{-6, 5, 0, true},
		{5, 5, 0, true},
		{-1, 0, 0, true},
		{-1, 1, 0, false},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("index_%d_len_%d", tt.index, tt.len), func(t *testing.T) {
			got, err := normalizeNegativeIndex(tt.index, tt.len)
			if tt.err {
				if err == nil {
					t.Errorf("expected error for index=%d len=%d", tt.index, tt.len)
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				if got != tt.want {
					t.Errorf("normalizeNegativeIndex(%d, %d) = %d, want %d", tt.index, tt.len, got, tt.want)
				}
			}
		})
	}
}

// --- Nesting depth checks ---

func TestCheckNestingDepth(t *testing.T) {
	tests := []struct {
		name     string
		data     string
		maxDepth int
		wantErr  bool
	}{
		{"flat object", `{"a":1}`, 10, false},
		{"nested within limit", `{"a":{"b":1}}`, 10, false},
		{"at exact limit", `{"a":{"b":1}}`, 2, false},
		{"exceeds limit", `{"a":{"b":{"c":1}}}`, 2, true},
		{"array nesting", `[[[1]]]`, 10, false},
		{"deep array exceeds", `[[[[[1]]]]]`, 3, true},
		{"string with braces", `"{not counted}"`, 1, false},
		{"empty", ``, 10, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkLineStructureLimits([]byte(tt.data), tt.maxDepth, DefaultMaxObjectKeys, DefaultMaxArrayElements)
			if (err != nil) != tt.wantErr {
				t.Errorf("checkLineStructureLimits() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// TestCheckLineStructureLimits_ContainerCounts pins the per-container entry-count gate
// (the JSONL engines' parity with the document family's MaxObjectKeys/MaxArrayElements):
// a line whose container exceeds the unified bound is rejected with ErrSizeLimit, sibling
// containers are counted independently, and strings containing commas/braces never count.
func TestCheckLineStructureLimits_ContainerCounts(t *testing.T) {
	// Unified bound = the smaller of the two caps.
	tests := []struct {
		name           string
		data           string
		maxKeys        int
		maxElements    int
		wantSizeLimit  bool
		wantDepthLimit bool
	}{
		{"under the bound", `[1,2,3]`, 100, 100, false, false},
		{"array at the bound", `[1,2,3]`, 100, 3, false, false},
		{"array over the bound", `[1,2,3]`, 100, 2, true, false},
		{"object over the bound", `{"a":1,"b":2,"c":3}`, 2, 100, true, false},
		{"object at the bound", `{"a":1,"b":2}`, 2, 100, false, false},
		{"empty containers pass", `{"a":[]}`, 1, 1, false, false},
		{"two entries violate limit 1", `{"a":[],"b":{}}`, 1, 1, true, false},
		{"nested containers counted independently", `{"a":[1,2],"b":[3]}`, 100, 2, false, false},
		{"nested inner over the bound", `{"a":[1,2,3]}`, 100, 2, true, false},
		// Per-TYPE caps (document-funnel parity): each container is measured against ITS
		// OWN type's cap only — a 3-key object PASSES at MaxObjectKeys=100/MaxArrayElements=2
		// and a 3-element array PASSES at MaxObjectKeys=2/MaxArrayElements=100, shapes a
		// unified min-of-caps bound would over-reject; each still fails its own cap.
		{"object measured against its own cap", `{"a":1,"b":2,"c":3}`, 100, 2, false, false},
		{"array measured against its own cap", `[1,2,3]`, 2, 100, false, false},
		{"array still fails its own cap", `[1,2,3]`, 100, 2, true, false},
		{"deep object in array respects both", `[[{"k":1},{"k":2}]]`, 2, 100, false, false},
		{"string commas do not count", `{"a":",,,,,","b":"[[[[["}`, 100, 2, false, false},
		{"huge array line rejected early", "[" + strings.Repeat("0,", 200000) + "0]", 100000, 100000, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkLineStructureLimits([]byte(tt.data), DefaultMaxNestingDepth, tt.maxKeys, tt.maxElements)
			if !tt.wantSizeLimit && !tt.wantDepthLimit {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected an error")
			}
			if tt.wantSizeLimit && !errors.Is(err, ErrSizeLimit) {
				t.Fatalf("err = %v, want ErrSizeLimit", err)
			}
			if tt.wantDepthLimit && !errors.Is(err, ErrDepthLimit) {
				t.Fatalf("err = %v, want ErrDepthLimit", err)
			}
		})
	}
}

func TestDecoderDepthLimit(t *testing.T) {
	t.Run("exceeds depth limit", func(t *testing.T) {
		depth := 250
		nested := strings.Repeat(`{"a":`, depth) + `1` + strings.Repeat(`}`, depth)
		dec := NewDecoder(strings.NewReader(nested), Config{MaxNestingDepthSecurity: 50})
		var result any
		err := dec.Decode(&result)
		if err == nil {
			t.Error("expected depth limit error")
		}
		if err != nil && !strings.Contains(err.Error(), "depth") {
			t.Errorf("expected depth error, got: %v", err)
		}
	})
	t.Run("within depth limit", func(t *testing.T) {
		nested := strings.Repeat(`{"a":`, 10) + `1` + strings.Repeat(`}`, 10)
		dec := NewDecoder(strings.NewReader(nested))
		var result any
		if err := dec.Decode(&result); err != nil {
			t.Errorf("Decode() error = %v", err)
		}
	})
}

// ============================================================================
// Helpers
// ============================================================================
// assertJSONEqual moved to test_helpers_test.go
// (shared with encoding_test.go).

// ============================================================================
// Coverage tests for internal operation functions
// Exercise code paths through the public API (Get, Set, Delete, etc.)
// ============================================================================

// --- array slice: triggered by Get with slice syntax ---

func TestOperationHandleArraySlice(t *testing.T) {
	tests := []struct {
		name    string
		json    string
		path    string
		wantLen int
		check   func(t *testing.T, result any)
	}{
		{
			"slice on nested array",
			`{"data":{"vals":[10,20,30,40,50]}}`,
			"data.vals[1:4]",
			3,
			func(t *testing.T, result any) {
				arr := result.([]any)
				if arr[0] != float64(20) || arr[2] != float64(40) {
					t.Errorf("unexpected slice values: %v", arr)
				}
			},
		},
		{
			"slice with step 2",
			`{"items":[0,1,2,3,4,5,6]}`,
			"items[0:6:2]",
			3,
			func(t *testing.T, result any) {
				arr := result.([]any)
				if arr[0] != float64(0) || arr[1] != float64(2) || arr[2] != float64(4) {
					t.Errorf("unexpected stepped slice values: %v", arr)
				}
			},
		},
		{
			"reverse slice",
			`{"items":[1,2,3,4,5]}`,
			"items[::-1]",
			5,
			func(t *testing.T, result any) {
				arr := result.([]any)
				if arr[0] != float64(5) || arr[4] != float64(1) {
					t.Errorf("unexpected reversed slice: %v", arr)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Get(tt.json, tt.path)
			if err != nil {
				t.Fatalf("Get() error: %v", err)
			}
			arr, ok := result.([]any)
			if !ok {
				t.Fatalf("expected []any, got %T", result)
			}
			if len(arr) != tt.wantLen {
				t.Errorf("result length = %d, want %d", len(arr), tt.wantLen)
			}
			if tt.check != nil {
				tt.check(t, result)
			}
		})
	}
}

// --- Delete on array elements (index, extract, slice) via complex paths ---

func TestOperationDeleteArrayElementComplex(t *testing.T) {
	tests := []struct {
		name     string
		json     string
		path     string
		wantJSON string
	}{
		{
			"delete from nested array in object",
			`{"data":{"items":[{"id":1},{"id":2},{"id":3}]}}`,
			"data.items[1]",
			`{"data":{"items":[{"id":1},{"id":3}]}}`,
		},
		// The 2D-array delete row lives in TestOperationMatrixAccess (dedupe).
		{
			"delete with extraction removes field",
			`{"items":[{"field":"a","extra":1},{"field":"b","extra":2}]}`,
			"items.{field}",
			`{"items":[{"extra":1},{"extra":2}]}`,
		},
		{
			"delete array slice removes range",
			`{"items":[{"tags":["a","b"]},{"tags":["c","d"]},{"tags":["e","f"]}]}`,
			"items[1:3]",
			`{"items":[{"tags":["a","b"]}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Delete(tt.json, tt.path)
			if err != nil {
				t.Fatalf("Delete() error: %v", err)
			}
			assertJSONEqual(t, tt.wantJSON, result)
		})
	}
}

// --- getValueWithDistributedOperation, extractIndividualArrays,
// applySingleArrayOperation, applySingleArraySlice ---
// TestOperationDistributedGet and TestOperationPostExtractionArrayAccess were folded into
// TestExtractGet : their unique rows (dot-syntax extract-then-slice, pre-navigation,
// root-array extract-then-slice) moved there as exact rows; the remaining pins were strict
// subsets of the existing brace/dot rows.

// --- handlePostExtractionArrayAccess: array of arrays after extraction ---
// (covered by TestExtractGet's post-extraction rows)

// --- setValueForExtract, setValueForArrayExtract, setValueForArrayExtractFlat ---
// TestOperationSetForExtract, TestOperationSetArrayExtract, TestOperationNavigateToExtraction
// and TestExtractSetOperations were folded into TestExtractSetMatrix : one writer
// family (setValueForExtract + extract navigation), one exact-output table.

// TestExtractSetMatrix pins extract-set writing across the syntax variants
// (brace `{f}`, dot `.{f}`, with pre-navigation) and the disclosed non-map skip.
// The {flat:field} writer keeps its own contract test (TestOperationSetArrayExtractFlat).
func TestExtractSetMatrix(t *testing.T) {
	tests := []struct {
		name    string
		jsonStr string
		path    string
		value   any
		cfg     *Config // nil = package default (no per-call config)
		want    string
	}{
		{
			name:    "braceExtractSetOnRootArrayPreservesSiblings",
			jsonStr: `[{"name":"a","extra":1},{"name":"b","extra":2}]`,
			path:    "{name}",
			value:   "REPLACED",
			want:    `[{"name":"REPLACED","extra":1},{"name":"REPLACED","extra":2}]`,
		},
		{
			name:    "dotExtractSetOnNestedArray",
			jsonStr: `{"items":[{"x":1,"y":2},{"x":3,"y":4}]}`,
			path:    "items.{x}",
			value:   99,
			want:    `{"items":[{"x":99,"y":2},{"x":99,"y":4}]}`,
		},
		{
			name:    "dotExtractSetOnSingleObject",
			jsonStr: `{"obj":{"field":"old"}}`,
			path:    "obj.{field}",
			value:   "new",
			want:    `{"obj":{"field":"new"}}`,
		},
		{
			name:    "dotExtractSetWithPreNavigation",
			jsonStr: `{"wrapper":{"field":"old"}}`,
			path:    "wrapper.{field}",
			value:   "new",
			want:    `{"wrapper":{"field":"new"}}`,
		},
		{
			// Pinned engine behavior: extract-set touches only map elements;
			// non-map elements are silently SKIPPED, not wrapped (the former
			// "get wrapped" comment never matched the engine and was never
			// asserted — the old body checked only the length).
			name:    "nonMapElementsSkippedSilently",
			jsonStr: `[1,"hello",{"k":"v"}]`,
			path:    "{k}",
			value:   "new_val",
			want:    `[1,"hello",{"k":"new_val"}]`,
		},
		{
			name:    "braceExtractSetWithCreatePaths",
			jsonStr: `{"items":[{"name":"a"},{"name":"b"}]}`,
			path:    "items{name}",
			value:   "new",
			cfg:     &Config{CreatePaths: true},
			want:    `{"items":[{"name":"new"},{"name":"new"}]}`,
		},
		{
			name:    "braceExtractSetCreatesNewField",
			jsonStr: `{"items":[{"name":"a"},{"name":"b"}]}`,
			path:    "items{active}",
			value:   true,
			cfg:     &Config{CreatePaths: true},
			want:    `{"items":[{"name":"a","active":true},{"name":"b","active":true}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var result string
			var err error
			if tt.cfg != nil {
				result, err = Set(tt.jsonStr, tt.path, tt.value, *tt.cfg)
			} else {
				result, err = Set(tt.jsonStr, tt.path, tt.value)
			}
			if err != nil {
				t.Fatalf("Set() error: %v", err)
			}
			assertJSONEqual(t, tt.want, result)
		})
	}
}

// TestOperationSetArrayExtractFlat pins the {flat:field} Set contract on root
// arrays: the whole value is written to the named field of EVERY element —
// an array value replaces the field wholesale (not element-wise), a scalar
// replaces it directly, and a missing field is created (CreatePaths default).
// These behaviors were previously logged but never asserted .
func TestOperationSetArrayExtractFlat(t *testing.T) {
	t.Run("flat extract set with array value", func(t *testing.T) {
		json := `[{"tags":["a","b"]},{"tags":["c","d"]}]`
		result, err := Set(json, "{flat:tags}", []any{"e", "f"})
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		arr := mustParseArray(t, result)
		for i, item := range arr {
			obj, ok := item.(map[string]any)
			if !ok {
				t.Fatalf("item[%d] is not a map", i)
			}
			got, ok := obj["tags"].([]any)
			if !ok || len(got) != 2 || got[0] != "e" || got[1] != "f" {
				t.Errorf("item[%d].tags = %#v, want [e f] (wholesale replacement)", i, obj["tags"])
			}
		}
	})

	t.Run("flat extract set with single value replaces field", func(t *testing.T) {
		json := `[{"tags":["a"]},{"tags":["b"]}]`
		result, err := Set(json, "{flat:tags}", "c")
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		arr := mustParseArray(t, result)
		for i, item := range arr {
			obj := item.(map[string]any)
			if obj["tags"] != "c" {
				t.Errorf("item[%d].tags = %#v, want \"c\"", i, obj["tags"])
			}
		}
	})

	t.Run("flat extract set on absent field creates it", func(t *testing.T) {
		json := `[{"val":"x"},{"val":"y"}]`
		// The path names "tags"; CreatePaths (default on) creates the field.
		result, err := Set(json, "{flat:tags}", "z")
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		arr := mustParseArray(t, result)
		for i, item := range arr {
			obj := item.(map[string]any)
			if obj["tags"] != "z" {
				t.Errorf("item[%d].tags = %#v, want created \"z\"", i, obj["tags"])
			}
			if obj["val"] == nil {
				t.Errorf("item[%d].val unexpectedly removed", i)
			}
		}
	})
}

// --- setValueAtPath / setValueAdvancedPath dispatching ---

func TestOperationSetValueAtPathDispatch(t *testing.T) {
	t.Run("set via dot notation simple path", func(t *testing.T) {
		result, err := Set(`{"a":1}`, "a", 2)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		assertJSONEqual(t, `{"a":2}`, result)
	})

	// The items.{name} extract-set dispatch row lives
	// in TestExtractSetOperations (dedupe).

	t.Run("set root replaces document", func(t *testing.T) {
		// empty and dot paths replace the whole document.
		// The "/" pointer-style twin of this row lives in TestJSONPointerSet.
		result, err := Set(`{"a":1}`, "", 42)
		if err != nil {
			t.Fatalf("expected root replacement, got error: %v", err)
		}
		assertJSONEqual(t, `42`, result)
	})

	t.Run("set dot path replaces document", func(t *testing.T) {
		result, err := Set(`{"a":1}`, ".", []string{"x"})
		if err != nil {
			t.Fatalf("expected root replacement, got error: %v", err)
		}
		assertJSONEqual(t, `["x"]`, result)
	})
}

// --- 2D array operations (matrix access) ---

func TestOperationMatrixAccess(t *testing.T) {
	t.Run("get element from 2D array", func(t *testing.T) {
		result, err := Get(`{"m":[[1,2,3],[4,5,6],[7,8,9]]}`, "m[2][1]")
		if err != nil {
			t.Fatalf("Get() error: %v", err)
		}
		if result != float64(8) {
			t.Errorf("expected 8, got %v", result)
		}
	})

	t.Run("set element in 2D array", func(t *testing.T) {
		result, err := Set(`{"m":[[1,2],[3,4]]}`, "m[0][1]", 99)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		assertJSONEqual(t, `{"m":[[1,99],[3,4]]}`, result)
	})

	t.Run("delete from 2D array", func(t *testing.T) {
		result, err := Delete(`{"m":[[1,2,3],[4,5,6]]}`, "m[1]")
		if err != nil {
			t.Fatalf("Delete() error: %v", err)
		}
		assertJSONEqual(t, `{"m":[[1,2,3]]}`, result)
	})
}

// --- CleanupDeletedMarkers with nested structures ---

func TestOperationCleanupDeletedMarkers(t *testing.T) {
	t.Run("delete multiple elements from array", func(t *testing.T) {
		json := `{"items":[1,2,3,4,5]}`
		result, err := Delete(json, "items[1]")
		if err != nil {
			t.Fatalf("Delete() error: %v", err)
		}
		// Delete one, then delete another from result
		result2, err := Delete(result, "items[2]")
		if err != nil {
			t.Fatalf("Delete() error: %v", err)
		}
		assertJSONEqual(t, `{"items":[1,3,5]}`, result2)
	})
}

// --- Error paths for internal functions ---

func TestOperationInternalErrors(t *testing.T) {
	tests := []struct {
		name         string
		op           string // "get" | "set" | "delete"
		json         string
		path         string
		value        any
		wantSentinel error // non-nil: errors.Is check instead of plain err != nil
	}{
		{"delete from non-array index", "delete", `{"a":"not_array"}`, "a[0]", nil, nil},
		{"set on non-object property", "set", `{"a":42}`, "a.b", "val", nil},
		{"set array index on non-array", "set", `{"a":"string"}`, "a[0]", "val", nil},
		// out-of-bounds is a missing path (errors.go contract),
		// not a silent nil indistinguishable from a legitimate JSON null.
		{"get from out-of-bounds index returns ErrPathNotFound", "get", `{"a":[1,2]}`, "a[10]", nil, ErrPathNotFound},
		{"delete extraction on non-array non-object", "delete", `{"a":42}`, "a.{field}", nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var result any
			var err error
			switch tt.op {
			case "get":
				result, err = Get(tt.json, tt.path)
			case "set":
				result, err = Set(tt.json, tt.path, tt.value)
			case "delete":
				result, err = Delete(tt.json, tt.path)
			}
			if tt.wantSentinel != nil {
				if !errors.Is(err, tt.wantSentinel) {
					t.Fatalf("err = %v, want errors.Is %v", err, tt.wantSentinel)
				}
				if result != nil {
					t.Errorf("expected nil result, got %v", result)
				}
				return
			}
			if err == nil {
				t.Errorf("expected error for %s on %q via %q", tt.op, tt.path, tt.json)
			}
		})
	}
}

// --- Delete with complex extract + array combinations ---
// TestOperationDeleteExtractArrayCombo was deleted: its subtests were
// strict duplicates of TestExtractDelete's rows (sibling survival pinned by the root-array row,
// nested-meta deletion by the items.{meta}.x row).

// --- array slice via Get on root array ---

func TestOperationGetSliceOnRootArray(t *testing.T) {
	t.Run("slice on root array", func(t *testing.T) {
		result, err := Get(`[0,1,2,3,4]`, "[1:3]")
		if err != nil {
			t.Fatalf("Get() error: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", result)
		}
		if len(arr) != 2 || arr[0] != float64(1) || arr[1] != float64(2) {
			t.Errorf("result = %v, want [1 2]", arr)
		}
	})
}

// --- Get with multi-field extraction ---

func TestOperationMultiFieldExtraction(t *testing.T) {
	t.Run("extract multiple fields from array", func(t *testing.T) {
		json := `[{"name":"a","age":1,"extra":9},{"name":"b","age":2,"extra":8}]`
		result, err := Get(json, "{name,age}")
		if err != nil {
			t.Fatalf("Get() error: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", result)
		}
		if len(arr) != 2 {
			t.Fatalf("expected 2 elements, got %d", len(arr))
		}
		// Each element should have exactly 2 keys: name and age (extras excluded)
		for i, item := range arr {
			obj := item.(map[string]any)
			if len(obj) != 2 {
				t.Errorf("element %d: expected 2 fields, got %d", i, len(obj))
			}
			if _, ok := obj["name"]; !ok {
				t.Errorf("element %d: missing 'name'", i)
			}
			if _, ok := obj["age"]; !ok {
				t.Errorf("element %d: missing 'age'", i)
			}
		}
	})

	// The single-object variant (len-only) was deleted —
	// core_test.go TestMultiFieldExtraction pins the same branch with exact values
	// and field-exclusion checks.
}

// --- Flat extraction Get operations ---
// TestOperationFlatExtractionGet and TestFlatExtraction were folded into one exact-value
// table ; the former len-only assertions are superseded.

func TestFlatExtractionGet(t *testing.T) {
	tests := []struct {
		name    string
		jsonStr string
		path    string
		want    string
	}{
		{"flat extract from root array", `[{"tags":["a","b"]},{"tags":["c","d"]}]`, "{flat:tags}", `["a","b","c","d"]`},
		{"flat extract with pre-navigation (uneven arrays)", `{"items":[{"tags":["a","b"]},{"tags":["c"]}]}`, "items{flat:tags}", `["a","b","c"]`},
		// AD002_RE pin folded in : flattening spans ACROSS elements with nested-array
		// values (numbers) through the public API.
		{"AD002_RE: flatten across elements", `{"users":[{"tags":[1,2]},{"tags":[3]}]}`, "users{flat:tags}", `[1,2,3]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Get(tt.jsonStr, tt.path)
			if err != nil {
				t.Fatalf("Get() error: %v", err)
			}
			arr, ok := result.([]any)
			if !ok {
				t.Fatalf("expected []any, got %T", result)
			}
			assertJSONEqual(t, tt.want, mustMarshalForTest(t, arr))
		})
	}
}

// --- DeleteClean API ---
// TestOperationDeleteClean was folded into TestProcessorDeleteClean : its unique
// nested-property row joined the table; its array-compact row duplicated DeleteArrayElementCompactsArray.

// --- mustParseArray helper ---

func mustParseArray(t *testing.T, jsonStr string) []any {
	t.Helper()
	var arr []any
	if err := json.Unmarshal([]byte(jsonStr), &arr); err != nil {
		t.Fatalf("invalid JSON array %q: %v", jsonStr, err)
	}
	return arr
}

// --- Distributed and extraction operations ---

func TestDistributedGetOperations(t *testing.T) {
	tests := []struct {
		name    string
		jsonStr string
		path    string
		want    string
	}{
		{
			jsonStr: `{"items": [{"name": "a", "tags": ["x", "y"]},{"name": "b", "tags": ["z"]}]}`,
			name:    "extract name from all items", path: "items{name}", want: `["a","b"]`,
		},
		{
			jsonStr: `{"items": [{"name": "a", "tags": ["x", "y"]},{"name": "b", "tags": ["z"]}]}`,
			name:    "extract tags from all items", path: "items{tags}", want: `[["x","y"],["z"]]`,
		},
		// Folded from TestDistributedOperationArrayPostProcess , tightened
		// from a len-only assertion to the exact result.
		{
			jsonStr: `{"matrix": [{"row": [1, 2, 3]},{"row": [4, 5, 6]}]}`,
			name:    "extract row arrays", path: "matrix{row}", want: `[[1,2,3],[4,5,6]]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Get(tt.jsonStr, tt.path)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			gotJSON, _ := json.Marshal(result)
			assertJSONEqual(t, tt.want, string(gotJSON))
		})
	}
}

func TestExtractSetOperations(t *testing.T) {
	tests := []struct {
		name    string
		jsonStr string
		path    string
		value   any
		want    string
		cfg     Config
	}{
		{
			name:    "set extracted field on all objects",
			jsonStr: `{"items":[{"name":"a"},{"name":"b"}]}`,
			path:    "items{name}",
			value:   "new",
			cfg:     Config{CreatePaths: true},
			want:    `{"items":[{"name":"new"},{"name":"new"}]}`,
		},
		{
			name:    "set new field on extracted objects",
			jsonStr: `{"items":[{"name":"a"},{"name":"b"}]}`,
			path:    "items{active}",
			value:   true,
			cfg:     Config{CreatePaths: true},
			want:    `{"items":[{"name":"a","active":true},{"name":"b","active":true}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Set(tt.jsonStr, tt.path, tt.value, tt.cfg)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			assertJSONEqual(t, tt.want, result)
		})
	}
}

func TestDeleteIntermediateArrayIndex(t *testing.T) {
	t.Run("delete property via JSON Pointer with array", func(t *testing.T) {
		result, err := Delete(
			`{"users":[{"name":"A"},{"name":"B"}]}`,
			"/users/0/name",
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertJSONEqual(t, `{"users":[{},{"name":"B"}]}`, result)
	})
}

// ---------------------------------------------------------------------------
// operation boundary & error-path coverage
// ---------------------------------------------------------------------------

// TestSet_ArrayIndex_Boundary covers the parse-time "reasonable range" guard that rejects
// pathologically large indices and the pointer-route extension size guard (operation_set.go
// extendArrayAndSetValue + path index validation). The auto-extension pins live in
// TestSetArrayExtension (dedupe).
func TestSet_ArrayIndex_Boundary(t *testing.T) {
	t.Run("index beyond reasonable range is rejected", func(t *testing.T) {
		_, err := Set(`{"a":[]}`, "a[1000001]", 1, Config{CreatePaths: true})
		if err == nil {
			t.Fatal("Set with index 1000001 should be rejected")
		}
		if !strings.Contains(err.Error(), "reasonable range") {
			t.Errorf("error = %q, want substring %q", err.Error(), "reasonable range")
		}
	})

	t.Run("JSON Pointer index trips extension size guard", func(t *testing.T) {
		// Bracket index paths are bounded at parse time (subtest above), so the maxArrayExtension
		// guard in operation_set.go is reachable only via a JSON Pointer path, whose index
		// bypasses the bracket parser. The guard must surface as ErrSizeLimit rather
		// than allocating a multi-GB slice.
		_, err := Set(`{"a":[]}`, "/a/2000000", "x", Config{CreatePaths: true})
		if !errors.Is(err, ErrSizeLimit) {
			t.Errorf("err = %v, want errors.Is ErrSizeLimit", err)
		}
	})
}

// TestDistributedExtractViaGet was deleted —
// TestOperationDistributedGet pins the same extract-then-index/slice semantics
// with exact value assertions.

// TestJSONPointer_EdgesViaGet covers JSON Pointer edge cases through the public Get API: tilde
// escapes (~0 -> ~, ~1 -> /), the "-" past-end token, and out-of-bounds indices. The legacy
// navigateJSONPointer was removed; the recursive engine owns pointer navigation now.
// Note the engine's not-found semantics for pointers: "-" and out-of-bounds indices resolve
// to nil values without error (the legacy navigator returned ErrPathNotFound — a divergence
// absorbed when the chain was removed).
func TestJSONPointer_EdgesViaGet(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	t.Run("tilde1 slash escape", func(t *testing.T) {
		got, err := p.Get(`{"a/b":1}`, "/a~1b")
		if err != nil || got != float64(1) {
			t.Errorf("Get(/a~1b) = %v, err=%v; want 1", got, err)
		}
	})
	t.Run("tilde0 escape", func(t *testing.T) {
		got, err := p.Get(`{"a~b":2}`, "/a~0b")
		if err != nil || got != float64(2) {
			t.Errorf("Get(/a~0b) = %v, err=%v; want 2", got, err)
		}
	})
	t.Run("dash past-end is a literal-key miss (broadcast removed)", func(t *testing.T) {
		// engine parity: the dash lands as a property access over the array and fails with
		// the compiled engine's type mismatch.
		got, err := p.Get(`{"a":[1,2]}`, "/a/-")
		if !errors.Is(err, ErrTypeMismatch) {
			t.Errorf("Get(/a/-) = %v (%T), err=%v; want ErrTypeMismatch", got, got, err)
		}
		if got != nil {
			t.Errorf("Get(/a/-) = %v, want nil", got)
		}
	})
	t.Run("out-of-bounds index is ErrPathNotFound", func(t *testing.T) {
		// aligned with the dot-path and compiled-path behavior.
		got, err := p.Get(`{"a":[1,2]}`, "/a/9")
		if !errors.Is(err, ErrPathNotFound) {
			t.Errorf("Get(/a/9) err = %v, want ErrPathNotFound", err)
		}
		if got != nil {
			t.Errorf("Get(/a/9) = %v, want nil", got)
		}
	})
}

// ============================================================================ ARRAY-ELEMENT
// SET/DELETE SCENARIOS (merged
// from operation_set_array_test.go and operation_delete_array_test.go)
//
// Covers Set/Delete on array elements via index, shorthand index, wildcard, slice range,
// and multi-field extract — the scenarios that previously failed (silent partial update, hard
// error, or silent no-op) before Set routing in operation_set.go was corrected, the multi-field
// extract opSet branch was added to recursive.go, and Delete was unified
// onto the recursive processor. ============================================================================

const setArrayInput = `[
  {"name_cn": "万国数据", "name_en": "GDS Holdings Limited", "name_hk": "万国数据", "symbol": "GDS.US"},
  {"name_cn": "极氪", "name_en": "ZEEKR Intelligent Technology Holding Limited", "name_hk": "極氪", "symbol": "ZK.US"}
]`

// assertSetField verifies the value of a field on the given array element after parsing
// the result JSON. wantOK=false asserts the field is absent.
func assertSetField(t *testing.T, result string, elemIdx int, field string, want any, wantOK bool) {
	t.Helper()
	var arr []map[string]any
	if err := Unmarshal([]byte(result), &arr); err != nil {
		t.Fatalf("result is not a JSON array: %v\nresult: %s", err, result)
	}
	if elemIdx < 0 || elemIdx >= len(arr) {
		t.Fatalf("element index %d out of range (len %d)", elemIdx, len(arr))
	}
	got, exists := arr[elemIdx][field]
	if exists != wantOK {
		t.Errorf("elem[%d].%q exists=%v, want exists=%v", elemIdx, field, exists, wantOK)
		return
	}
	if wantOK && got != want {
		t.Errorf("elem[%d].%q = %v, want %v", elemIdx, field, got, want)
	}
}

// assertField verifies whether a field exists on the given array element after parsing the result
// JSON. Used to assert deletion precisely without depending on key ordering
// in the serialized output.
func assertField(t *testing.T, result string, elemIdx int, field string, wantExists bool) {
	t.Helper()
	var arr []map[string]any
	if err := Unmarshal([]byte(result), &arr); err != nil {
		t.Fatalf("result is not a JSON array: %v\nresult: %s", err, result)
	}
	if elemIdx < 0 || elemIdx >= len(arr) {
		t.Fatalf("element index %d out of range (len %d)", elemIdx, len(arr))
	}
	_, exists := arr[elemIdx][field]
	if exists != wantExists {
		t.Errorf("elem[%d].%q exists=%v, want %v", elemIdx, field, exists, wantExists)
	}
}

func TestSetArrayElementScenarios(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		value   any
		wantErr bool
		check   func(t *testing.T, result string)
	}{
		{
			// Pre-existing behavior (dot-notation path): only elem 0 changes.
			name:  "bracket index [0].name_cn sets only elem 0",
			path:  "[0].name_cn",
			value: "aa",
			check: func(t *testing.T, result string) {
				assertSetField(t, result, 0, "name_cn", "aa", true)
				assertSetField(t, result, 1, "name_cn", "极氪", true) // untouched
			},
		},
		{
			name:  "shorthand index 0.name_cn sets only elem 0",
			path:  "0.name_cn",
			value: "bb",
			check: func(t *testing.T, result string) {
				assertSetField(t, result, 0, "name_cn", "bb", true)
				assertSetField(t, result, 1, "name_cn", "极氪", true)
			},
		},
		{
			// REGRESSION: previously only elem 0 changed (splitPath parsed [*]
			// as index 0 on the dot-notation path). Now distributed across all.
			name:  "wildcard [*].name_cn sets all elements",
			path:  "[*].name_cn",
			value: "X",
			check: func(t *testing.T, result string) {
				assertSetField(t, result, 0, "name_cn", "X", true)
				assertSetField(t, result, 1, "name_cn", "X", true)
			},
		},
		{
			// REGRESSION: previously errored "array slice not supported as intermediate path
			// segment". Now distributed across the range.
			name:  "slice range [0:2].name_cn sets all elements in range",
			path:  "[0:2].name_cn",
			value: "Y",
			check: func(t *testing.T, result string) {
				assertSetField(t, result, 0, "name_cn", "Y", true)
				assertSetField(t, result, 1, "name_cn", "Y", true)
			},
		},
		{
			name:  "partial slice range [0:1].name_cn sets only elem 0",
			path:  "[0:1].name_cn",
			value: "P",
			check: func(t *testing.T, result string) {
				assertSetField(t, result, 0, "name_cn", "P", true)
				assertSetField(t, result, 1, "name_cn", "极氪", true)
			},
		},
		{
			// REGRESSION: previously a silent no-op (handleMultiFieldExtractSegment
			// had no opSet branch). Now sets every listed field per element.
			name:  "multi-field [*].{name_cn,symbol} sets listed fields on all elements",
			path:  "[*].{name_cn,symbol}",
			value: map[string]any{"name_cn": "N", "symbol": "S", "ignored": "Z"},
			check: func(t *testing.T, result string) {
				assertSetField(t, result, 0, "name_cn", "N", true)
				assertSetField(t, result, 1, "name_cn", "N", true)
				assertSetField(t, result, 0, "symbol", "S", true)
				assertSetField(t, result, 1, "symbol", "S", true)
				// Fields outside the extract list must NOT be created.
				assertSetField(t, result, 0, "ignored", nil, false)
				// Unlisted fields are untouched.
				assertSetField(t, result, 0, "name_en", "GDS Holdings Limited", true)
			},
		},
		{
			name:    "multi-field set with non-map value returns type error",
			path:    "[*].{name_cn,symbol}",
			value:   "scalar",
			wantErr: true,
		},
		{
			// Multi-field extract on a single (non-array) object element via index.
			name:  "multi-field [0].{name_cn,symbol} sets listed fields on elem 0",
			path:  "[0].{name_cn,symbol}",
			value: map[string]any{"name_cn": "N0", "symbol": "S0"},
			check: func(t *testing.T, result string) {
				assertSetField(t, result, 0, "name_cn", "N0", true)
				assertSetField(t, result, 0, "symbol", "S0", true)
				assertSetField(t, result, 1, "name_cn", "极氪", true) // untouched
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := New(DefaultConfig())
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			result, err := p.Set(setArrayInput, tt.path, tt.value)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil; result=%s", result)
				}
				return
			}
			if err != nil {
				t.Fatalf("Set(%q): %v", tt.path, err)
			}
			if tt.check != nil {
				tt.check(t, result)
			}
		})
	}
}

// TestSetArrayElementCreatePathsOff ensures the index/wildcard/slice Set fixes also hold
// when CreatePaths is disabled (the package default enables it; this exercises the other routing
// branch where createPaths is false).
func TestSetArrayElementCreatePathsOff(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CreatePaths = false
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	t.Run("wildcard", func(t *testing.T) {
		out, err := p.Set(setArrayInput, "[*].name_cn", "X")
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		assertSetField(t, out, 0, "name_cn", "X", true)
		assertSetField(t, out, 1, "name_cn", "X", true)
	})

	t.Run("slice_range", func(t *testing.T) {
		out, err := p.Set(setArrayInput, "[0:2].name_cn", "Y")
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		assertSetField(t, out, 0, "name_cn", "Y", true)
		assertSetField(t, out, 1, "name_cn", "Y", true)
	})
}

func TestDeleteArrayElementScenarios(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		wantErr bool
		check   func(t *testing.T, result string)
	}{
		{
			name: "bracket index [0].name_cn removes only elem 0 field",
			path: "[0].name_cn",
			check: func(t *testing.T, result string) {
				assertField(t, result, 0, "name_cn", false)
				assertField(t, result, 1, "name_cn", true) // untouched
				assertField(t, result, 0, "symbol", true)  // untouched
			},
		},
		{
			name: "shorthand index 0.name_cn removes only elem 0 field",
			path: "0.name_cn",
			check: func(t *testing.T, result string) {
				assertField(t, result, 0, "name_cn", false)
				assertField(t, result, 1, "name_cn", true)
			},
		},
		{
			name: "wildcard [*].name_cn removes field from all elements",
			path: "[*].name_cn",
			check: func(t *testing.T, result string) {
				assertField(t, result, 0, "name_cn", false)
				assertField(t, result, 1, "name_cn", false)
				assertField(t, result, 0, "symbol", true)
			},
		},
		{
			name: "slice [0:2].name_cn removes field from ranged elements",
			path: "[0:2].name_cn",
			check: func(t *testing.T, result string) {
				assertField(t, result, 0, "name_cn", false)
				assertField(t, result, 1, "name_cn", false)
			},
		},
		{
			name: "multi-field wildcard [*].{name_cn,symbol} removes both from all",
			path: "[*].{name_cn,symbol}",
			check: func(t *testing.T, result string) {
				assertField(t, result, 0, "name_cn", false)
				assertField(t, result, 0, "symbol", false)
				assertField(t, result, 1, "name_cn", false)
				assertField(t, result, 1, "symbol", false)
				assertField(t, result, 0, "name_en", true) // untouched
				assertField(t, result, 0, "name_hk", true)
			},
		},
		{
			name: "multi-field index [1].{name_cn,symbol} removes both from elem 1 only",
			path: "[1].{name_cn,symbol}",
			check: func(t *testing.T, result string) {
				assertField(t, result, 0, "name_cn", true)  // untouched
				assertField(t, result, 0, "symbol", true)   // untouched
				assertField(t, result, 1, "name_cn", false) // removed
				assertField(t, result, 1, "symbol", false)  // removed
			},
		},
		{
			name:    "precise complex missing path reports error (contract preserved)",
			path:    "[0].nonexistent",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Delete(setArrayInput, tt.path)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error for path %q, got nil; result: %s", tt.path, result)
				}
				return
			}
			if err != nil {
				t.Fatalf("Delete(%q) unexpected error: %v", tt.path, err)
			}
			if tt.check != nil {
				tt.check(t, result)
			}
		})
	}
}

// TestDeleteMultiFieldExtractTolerant verifies that batch multi-field extract
// delete tolerates elements missing the target field (idempotent, no error),
// matching Go's delete() semantics on absent keys.
func TestDeleteMultiFieldExtractTolerant(t *testing.T) {
	// Element 1 lacks "symbol" — deleting it must not error.
	input := `[
  {"name_cn": "甲", "symbol": "A.US"},
  {"name_cn": "乙"}
]`
	result, err := Delete(input, "[*].{name_cn,symbol}")
	if err != nil {
		t.Fatalf("expected no error on tolerant batch delete, got: %v", err)
	}
	assertField(t, result, 0, "name_cn", false)
	assertField(t, result, 0, "symbol", false)
	assertField(t, result, 1, "name_cn", false)
}

// TestDeleteWildcardMissingFieldTolerant verifies that a wildcard property
// delete over elements where some lack the property stays silent (no error).
func TestDeleteWildcardMissingFieldTolerant(t *testing.T) {
	input := `[{"a":1},{"b":2}]`
	// [*].a: elem 0 has a (deleted), elem 1 lacks a (tolerated). The result
	// must drop elem 0's key and leave elem 1 untouched.
	result, err := Delete(input, "[*].a")
	if err != nil {
		t.Fatalf("expected no error for wildcard delete with missing field, got: %v", err)
	}
	assertJSONEqual(t, `[{},{"b":2}]`, result)
}

// ============================================================================
// OPERATION-SET BOUNDARY TESTS (merged from operations_boundary_test.go)
// Defensive-branch coverage for operation_set.go array-extension + flat-extract
// paths, including the security-limit rejections.
// ============================================================================

// TestOperationSet_Extension_Boundary exercises handleArrayExtensionAndSet /
// extendArrayAndSet* (operation_set.go), including security-limit rejections.
func TestOperationSet_Extension_Boundary(t *testing.T) {
	t.Run("slice_extension_security_limit", func(t *testing.T) {
		// Slice end far beyond maxArrayExtension must be rejected.
		if _, err := Set(`{"a":[]}`, "a[0:999999999]", []any{99}); err == nil {
			t.Error("expected error for slice extension beyond security limit")
		}
	})
	t.Run("index_extension_security_limit", func(t *testing.T) {
		// Index far beyond maxArrayExtension must be rejected.
		if _, err := Set(`{"a":[]}`, "a[9999999999]", 99); err == nil {
			t.Error("expected error for index extension beyond security limit")
		}
	})
	t.Run("root_array_oob_no_panic", func(t *testing.T) {
		// OOB index on a root-level array must not panic: it errors, leaving
		// the input untouched.
		const in = `[1,2]`
		out, err := Set(in, "[5]", 99)
		if err == nil {
			t.Error("root OOB index: expected error, got nil")
		}
		if out != in {
			t.Errorf("root OOB index: output %s must equal input %s on error", out, in)
		}
	})
}

// TestOperationSet_ArrayExtractFlat_Boundary exercises setValueForArrayExtractFlat
// (operation_set.go): merge into existing array, convert non-array existing
// value, and non-map item handling.
func TestOperationSet_ArrayExtractFlat_Boundary(t *testing.T) {
	t.Run("merge_into_existing_array", func(t *testing.T) {
		r, err := Set(`{"items":[{"tags":["a"]}]}`, "items{flat:tags}", []any{"b", "c"})
		if err != nil {
			t.Fatalf("Set err: %v", err)
		}
		v, _ := Get(r, "items[0].tags")
		arr, ok := v.([]any)
		if !ok || len(arr) < 2 {
			t.Errorf("flat-merge got %v, want merged slice with b,c", v)
		}
	})
	t.Run("convert_non_array_existing", func(t *testing.T) {
		// Existing value is a scalar string -> converted to a slice.
		r, err := Set(`{"items":[{"tags":"x"}]}`, "items{flat:tags}", "y")
		if err != nil {
			t.Fatalf("Set err: %v", err)
		}
		v, _ := Get(r, "items[0].tags")
		if v == nil {
			t.Error("expected converted tags value, got nil")
		}
	})
	t.Run("non_map_item", func(t *testing.T) {
		// items[0] is a number, not a map: the flat-set cannot apply and the element is silently
		// skipped (no error, input unchanged).
		const in = `{"items":[42]}`
		out, err := Set(in, "items{flat:tags}", "y")
		if err != nil {
			t.Errorf("non-map item: unexpected error %v", err)
		}
		if out != in {
			t.Errorf("non-map item: output %s changed from input %s", out, in)
		}
	})
}

// ============================================================================
// SetCreate / SetMultipleCreate / DeleteClean tables (folded from processor_create_test.go
//)
// ============================================================================
// ============================================================================
// TestProcessorSetCreate
// ============================================================================

func TestProcessorSetCreate(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	defer p.Close()

	// Table-driven  from the former subtests of the same names. The former
	// EmptyPathReplacesDocument subtest was deleted — the root-replace contract is pinned
	// in TestOperationSetValueAtPathDispatch. Every row asserts the exact result JSON
	// (assertJSONEqual), which subsumes the former substring + manual map-walk checks.
	tests := []struct {
		name     string
		jsonStr  string
		path     string
		value    any
		withCfg  bool // DefaultConfig + SkipValidation=true, mirroring the former override subtest
		wantErr  bool
		wantJSON string
	}{
		{name: "CreateNestedPathInEmptyObject", jsonStr: `{}`, path: "a.b.c", value: 42, wantJSON: `{"a":{"b":{"c":42}}}`},
		{name: "CreatePathAlongsideExistingData", jsonStr: `{"x":1}`, path: "y.z", value: "hello", wantJSON: `{"x":1,"y":{"z":"hello"}}`},
		{name: "OverwriteExistingPath", jsonStr: `{"a":1}`, path: "a", value: 99, wantJSON: `{"a":99}`},
		{name: "OverwriteNestedExistingPath", jsonStr: `{"a":{"b":"old"}}`, path: "a.b", value: "new", wantJSON: `{"a":{"b":"new"}}`},
		{name: "InvalidJSONReturnsError", jsonStr: `{invalid}`, path: "a.b", value: 1, wantErr: true},
		{name: "DeepNestedPathCreation", jsonStr: `{}`, path: "a.b.c.d.e", value: "deep", wantJSON: `{"a":{"b":{"c":{"d":{"e":"deep"}}}}}`},
		{name: "SetCreateArrayValue", jsonStr: `{}`, path: "items", value: []any{1, 2, 3}, wantJSON: `{"items":[1,2,3]}`},
		{name: "SetCreateNullValue", jsonStr: `{}`, path: "a", value: nil, wantJSON: `{"a":null}`},
		{name: "SetCreateBoolValue", jsonStr: `{}`, path: "active", value: true, wantJSON: `{"active":true}`},
		{name: "SetCreateWithConfigOverride", jsonStr: `{"x":1}`, path: "y", value: 2, withCfg: true, wantJSON: `{"x":1,"y":2}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var opts []Config
			if tt.withCfg {
				cfg := DefaultConfig()
				cfg.SkipValidation = true
				opts = append(opts, cfg)
			}
			result, err := p.SetCreate(tt.jsonStr, tt.path, tt.value, opts...)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got result %s", result)
				}
				return
			}
			if err != nil {
				t.Fatalf("SetCreate error: %v", err)
			}
			assertJSONEqual(t, tt.wantJSON, result)
		})
	}
}

// ============================================================================
// TestProcessorSetMultipleCreate
// ============================================================================

func TestProcessorSetMultipleCreate(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	defer p.Close()

	// Table-driven  from the former subtests of the same names; every
	// row asserts the exact result JSON.
	tests := []struct {
		name     string
		jsonStr  string
		updates  map[string]any
		withCfg  bool // DefaultConfig + SkipValidation=true, mirroring the former override subtest
		wantErr  bool
		wantJSON string
	}{
		{name: "CreateNestedPaths", jsonStr: `{}`, updates: map[string]any{"a.x": 1, "a.y": 2}, wantJSON: `{"a":{"x":1,"y":2}}`},
		{name: "EmptyUpdatesReturnsOriginal", jsonStr: `{"a":1}`, updates: map[string]any{}, wantJSON: `{"a":1}`},
		{name: "MultipleDeepPaths", jsonStr: `{}`, updates: map[string]any{"user.name": "Alice", "user.age": 30, "user.address.city": "Wonderland"}, wantJSON: `{"user":{"name":"Alice","age":30,"address":{"city":"Wonderland"}}}`},
		{name: "PreservesExistingData", jsonStr: `{"a":1}`, updates: map[string]any{"b": 2}, wantJSON: `{"a":1,"b":2}`},
		{name: "InvalidJSONReturnsError", jsonStr: `not json`, updates: map[string]any{"a": 1}, wantErr: true},
		{name: "OverwriteExistingValues", jsonStr: `{"x":"original"}`, updates: map[string]any{"x": "updated"}, wantJSON: `{"x":"updated"}`},
		{name: "MixedTypesInUpdates", jsonStr: `{}`, updates: map[string]any{"str": "hello", "num": 42, "flag": true, "null": nil, "array": []any{1, 2, 3}}, wantJSON: `{"str":"hello","num":42,"flag":true,"null":null,"array":[1,2,3]}`},
		{name: "SetMultipleCreateWithConfig", jsonStr: `{"a":1}`, updates: map[string]any{"z": 99}, withCfg: true, wantJSON: `{"a":1,"z":99}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var opts []Config
			if tt.withCfg {
				cfg := DefaultConfig()
				cfg.SkipValidation = true
				opts = append(opts, cfg)
			}
			result, err := p.SetMultipleCreate(tt.jsonStr, tt.updates, opts...)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got result %s", result)
				}
				return
			}
			if err != nil {
				t.Fatalf("SetMultipleCreate error: %v", err)
			}
			assertJSONEqual(t, tt.wantJSON, result)
		})
	}
}

// ============================================================================
// TestProcessorDeleteClean
// ============================================================================

func TestProcessorDeleteClean(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	defer p.Close()

	// Table-driven  from the former subtests of the same names. Exact
	// result JSON subsumes the former "no 'null' in output" substring checks
	// (a null-free compact result is the only way to match the want JSON).
	tests := []struct {
		name     string
		jsonStr  string
		path     string
		withCfg  bool // DefaultConfig + SkipValidation=true, mirroring the former override subtest
		wantErr  bool
		wantJSON string
	}{
		{name: "DeleteKeyNoNullGaps", jsonStr: `{"a":1,"b":2,"c":3}`, path: "b", wantJSON: `{"a":1,"c":3}`},
		{name: "DeleteArrayElementCompactsArray", jsonStr: `{"arr":[1,2,3]}`, path: "arr[1]", wantJSON: `{"arr":[1,3]}`},
		{name: "NonExistentPathReturnsError", jsonStr: `{"a":1}`, path: "nonexistent", wantErr: true},
		// Folded from TestOperationDeleteClean : nested-property delete leaves siblings.
		{name: "DeleteNestedPropertyLeavesSibling", jsonStr: `{"a":{"b":1,"c":2}}`, path: "a.b", wantJSON: `{"a":{"c":2}}`},
		{name: "DeleteNestedKeyCleansUp", jsonStr: `{"user":{"name":"Alice","email":"alice@example.com","temp":null}}`, path: "user.temp", wantJSON: `{"user":{"name":"Alice","email":"alice@example.com"}}`},
		{name: "DeleteFromEmptyObject", jsonStr: `{}`, path: "a", wantErr: true},
		{name: "InvalidJSONReturnsError", jsonStr: `{invalid}`, path: "a", wantErr: true},
		{name: "DeleteFirstArrayElement", jsonStr: `{"arr":[10,20,30]}`, path: "arr[0]", wantJSON: `{"arr":[20,30]}`},
		{name: "DeleteLastArrayElement", jsonStr: `{"arr":[10,20,30]}`, path: "arr[2]", wantJSON: `{"arr":[10,20]}`},
		{name: "DeleteCleanWithConfigOverride", jsonStr: `{"a":1,"b":2,"c":3}`, path: "b", withCfg: true, wantJSON: `{"a":1,"c":3}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var opts []Config
			if tt.withCfg {
				cfg := DefaultConfig()
				cfg.SkipValidation = true
				opts = append(opts, cfg)
			}
			result, err := p.DeleteClean(tt.jsonStr, tt.path, opts...)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got result %s", result)
				}
				return
			}
			if err != nil {
				t.Fatalf("DeleteClean error: %v", err)
			}
			assertJSONEqual(t, tt.wantJSON, result)
		})
	}

	t.Run("DeleteAllKeysFromObject", func(t *testing.T) {
		// Deleting all keys one by one should eventually leave an empty object.
		input := `{"a":1,"b":2,"c":3}`

		result, err := p.DeleteClean(input, "a")
		if err != nil {
			t.Fatalf("DeleteClean 'a' error: %v", err)
		}
		result, err = p.DeleteClean(result, "b")
		if err != nil {
			t.Fatalf("DeleteClean 'b' error: %v", err)
		}
		result, err = p.DeleteClean(result, "c")
		if err != nil {
			t.Fatalf("DeleteClean 'c' error: %v", err)
		}

		m := mustParseMap(t, result)
		if len(m) != 0 {
			t.Errorf("expected empty object, got %v", m)
		}
	})
}

// ============================================================================
// Array-engine coverage (folded from production_readiness_test.go)
// ============================================================================
func TestAssignValueToSlice(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer p.Close()

	t.Run("basic range", func(t *testing.T) {
		arr := []any{0, 1, 2, 3, 4}
		if err := p.assignValueToSlice(arr, 1, 4, 1, "x", nil); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for i, want := range []any{0, "x", "x", "x", 4} {
			if arr[i] != want {
				t.Fatalf("index %d: expected %v, got %v", i, want, arr[i])
			}
		}
	})

	t.Run("stepped", func(t *testing.T) {
		arr := []any{0, 1, 2, 3, 4, 5}
		if err := p.assignValueToSlice(arr, 0, 6, 2, "z", nil); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for i, want := range []any{"z", 1, "z", 3, "z", 5} {
			if arr[i] != want {
				t.Fatalf("index %d: expected %v, got %v", i, want, arr[i])
			}
		}
	})

	t.Run("invalid start>=end", func(t *testing.T) {
		if err := p.assignValueToSlice([]any{0, 1, 2}, 2, 1, 1, "x", nil); err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("negative start", func(t *testing.T) {
		if err := p.assignValueToSlice([]any{0, 1, 2}, -1, 2, 1, "x", nil); err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("end > len", func(t *testing.T) {
		if err := p.assignValueToSlice([]any{0, 1, 2}, 0, 10, 1, "x", nil); err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("zero step", func(t *testing.T) {
		if err := p.assignValueToSlice([]any{0, 1, 2}, 0, 2, 0, "x", nil); err == nil {
			t.Fatal("expected error")
		}
	})
}

// TestDeleteArrayElement_IndexArms covers deleteArrayElement (0% coverage).
func TestDeleteArrayElement_IndexArms(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer p.Close()

	t.Run("valid index", func(t *testing.T) {
		arr := []any{0, 1, 2, 3, 4}
		container := map[string]any{"arr": arr}
		if err := p.deleteArrayElement(container["arr"], "2"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("invalid index string", func(t *testing.T) {
		arr := []any{0, 1, 2}
		if err := p.deleteArrayElement(arr, "abc"); err == nil {
			t.Fatal("expected error for invalid index")
		}
	})
}

// TestSetValueForArrayIndex covers setValueForArrayIndex (0%).
func TestSetValueForArrayIndex(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer p.Close()

	t.Run("valid", func(t *testing.T) {
		arr := []any{0, 1, 2}
		if err := p.setValueForArrayIndex(arr, 1, "new", false); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if arr[1] != "new" {
			t.Fatalf("expected 'new', got %v", arr[1])
		}
	})

	t.Run("negative", func(t *testing.T) {
		arr := []any{0, 1, 2}
		if err := p.setValueForArrayIndex(arr, -1, "last", false); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if arr[2] != "last" {
			t.Fatalf("expected 'last', got %v", arr[2])
		}
	})

	t.Run("oob no create", func(t *testing.T) {
		if err := p.setValueForArrayIndex([]any{0, 1, 2}, 10, "x", false); err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("oob with create returns error", func(t *testing.T) {
		// arrayExtensionSignal was removed (unreachable from Set);
		// out-of-bounds is now a plain error on every path.
		if err := p.setValueForArrayIndex([]any{0, 1, 2}, 5, "x", true); err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("non-array", func(t *testing.T) {
		if err := p.setValueForArrayIndex("str", 0, "x", false); err == nil {
			t.Fatal("expected error")
		}
	})
}

// TestSetValueForArraySlice covers setValueForArraySlice (0%).
func TestSetValueForArraySlice(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer p.Close()

	t.Run("basic slice set", func(t *testing.T) {
		arr := []any{0, 1, 2, 3, 4}
		seg := gapSliceSeg(1, 4, 1, true, true, false)
		if err := p.setValueForArraySlice(arr, seg, "x", nil); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for i, want := range []any{0, "x", "x", "x", 4} {
			if arr[i] != want {
				t.Fatalf("index %d: expected %v, got %v", i, want, arr[i])
			}
		}
	})

	t.Run("stepped slice set", func(t *testing.T) {
		arr := []any{0, 1, 2, 3, 4, 5}
		seg := gapSliceSeg(0, 6, 2, true, true, true)
		if err := p.setValueForArraySlice(arr, seg, "z", nil); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for i, want := range []any{"z", 1, "z", 3, "z", 5} {
			if arr[i] != want {
				t.Fatalf("index %d: expected %v, got %v", i, want, arr[i])
			}
		}
	})

	t.Run("end oob no create", func(t *testing.T) {
		arr := []any{0, 1, 2}
		seg := gapSliceSeg(0, 10, 1, true, true, false)
		if err := p.setValueForArraySlice(arr, seg, "x", nil); err == nil {
			t.Fatal("expected error for end > len")
		}
	})

	t.Run("end oob with create returns error", func(t *testing.T) {
		arr := []any{0, 1, 2}
		seg := gapSliceSeg(0, 10, 1, true, true, false)
		if err := p.setValueForArraySlice(arr, seg, "x", nil); err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("non-array", func(t *testing.T) {
		seg := gapSliceSeg(0, 2, 1, true, true, false)
		if err := p.setValueForArraySlice("str", seg, "x", nil); err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("invalid range", func(t *testing.T) {
		arr := []any{0, 1, 2}
		seg := gapSliceSeg(2, 1, 1, true, true, false)
		if err := p.setValueForArraySlice(arr, seg, "x", nil); err == nil {
			t.Fatal("expected error for start >= end")
		}
	})
}

// TestHandleArrayExtensionAndSet_Coverage was removed with the arrayExtensionSignal machinery
//: the dispatch was unreachable — Set intercepts createPaths index/slice
// finals via setValueForArrayIndexWithExtension.

// (The former newArraySliceSegment helper was folded into gapSliceSeg.)

// ============================================================================
// ENGINE NAVIGATION BRANCHES
// ============================================================================

// TestEngine_Navigation_Branches pins the set/delete engine branches the happy-path tables skip,
// via the public API. Disclosed behaviors pinned here (current contract, not
// a permanent guarantee):
// - mid-chain array extension is rejected ("append with [+] instead")
// - extract-set on a missing key CREATES the key inside matched elements
// - extract-then-slice on a non-array extracted value silently skips
// - wildcard spread works on objects, not just arrays
func TestEngine_Navigation_Branches(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	t.Run("extractSetOnWildcard", func(t *testing.T) {
		got, err := p.Set(`{"items":[{"t":1},{"t":2}]}`, "items[*]{t}", 9)
		if err != nil {
			t.Fatalf("Set: %v", err)
		}
		assertJSONEqual(t, `{"items":[{"t":9},{"t":9}]}`, got)
	})

	t.Run("flatExtractSetAndRoundTrip", func(t *testing.T) {
		got, err := p.Set(`{"items":[{"t":1},{"t":2}]}`, "items[*]{flat:t}", 9)
		if err != nil {
			t.Fatalf("Set: %v", err)
		}
		if got != `{"items":[{"t":9},{"t":9}]}` {
			t.Errorf("flat extract-set = %s", got)
		}
		vals, err := p.Get(`{"items":[{"t":1},{"t":2}]}`, "items[*]{flat:t}")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		arr, ok := vals.([]any)
		if !ok || len(arr) != 2 || arr[0] != float64(1) || arr[1] != float64(2) {
			t.Errorf("flat extract get = %#v, want [1 2]", vals)
		}
	})

	t.Run("extractThenSliceSetAndDelete", func(t *testing.T) {
		got, err := p.Set(`{"items":[{"t":[1,2,3,4]}]}`, "items[*]{t}[1:3]", 9)
		if err != nil {
			t.Fatalf("Set: %v", err)
		}
		if got != `{"items":[{"t":[1,9,9,4]}]}` {
			t.Errorf("extract-then-slice set = %s", got)
		}
		got, err = p.Delete(`{"items":[{"t":[1,2,3,4]}]}`, "items[*]{t}[1:3]")
		if err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if got != `{"items":[{"t":[1,4]}]}` {
			t.Errorf("extract-then-slice delete = %s", got)
		}
	})

	t.Run("mapLevelExtractSlice", func(t *testing.T) {
		got, err := p.Set(`{"d":{"t":[1,2,3]}}`, "d{t}[0:2]", 9)
		if err != nil {
			t.Fatalf("Set: %v", err)
		}
		if got != `{"d":{"t":[9,9,3]}}` {
			t.Errorf("map-level extract slice set = %s", got)
		}
		got, err = p.Delete(`{"d":{"t":[1,2,3]}}`, "d{t}[0:2]")
		if err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if got != `{"d":{"t":[3]}}` {
			t.Errorf("map-level extract slice delete = %s", got)
		}
	})

	t.Run("extractNonArrayValueSkipsSlice", func(t *testing.T) {
		// Disclosed tolerance: an extracted value that is not an array is skipped
		// by extract-then-slice (same leniency as wildcard deletes).
		got, err := p.Set(`{"d":{"t":"str"}}`, "d{t}[0:2]", 9)
		if err != nil {
			t.Fatalf("Set: %v", err)
		}
		if got != `{"d":{"t":"str"}}` {
			t.Errorf("non-array extract must be skipped unchanged, got %s", got)
		}
	})

	t.Run("scalarExtractSliceErrors", func(t *testing.T) {
		// A scalar at the sliced path is a type error, not a skip.
		if _, err := p.Set(`{"n":5}`, "n[0:2]", 9); err == nil {
			t.Error("slice-set on a scalar must error")
		}
	})

	t.Run("extractSetCreatesMissingKey", func(t *testing.T) {
		got, err := p.Set(`{"items":[{"a":1}]}`, "items[*]{missing}", 9)
		if err != nil {
			t.Fatalf("Set: %v", err)
		}
		if got != `{"items":[{"a":1,"missing":9}]}` {
			t.Errorf("extract-set on missing key must create it, got %s", got)
		}
	})

	t.Run("extractDeleteToleratesMissingAndMultiField", func(t *testing.T) {
		got, err := p.Delete(`{"items":[{"a":1}]}`, "items[*]{missing}")
		if err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if got != `{"items":[{"a":1}]}` {
			t.Errorf("missing-key extract delete must be a no-op, got %s", got)
		}
		got, err = p.Delete(`{"items":[{"a":1,"b":2}]}`, "items[*]{a,b}")
		if err != nil {
			t.Fatalf("Delete multi-field: %v", err)
		}
		if got != `{"items":[{}]}` {
			t.Errorf("multi-field extract delete = %s, want all fields removed", got)
		}
	})

	t.Run("midChainArrayExtensionRejected", func(t *testing.T) {
		for _, tc := range []struct{ doc, path string }{
			{`{}`, "a.b[2].c"},
			{`{"arr":[]}`, "arr[2].x"},
		} {
			_, err := p.SetCreate(tc.doc, tc.path, 1)
			if err == nil {
				t.Errorf("SetCreate(%q, %q) must reject mid-chain array extension", tc.doc, tc.path)
			} else if !strings.Contains(err.Error(), "mid-path extension is not supported") {
				t.Errorf("SetCreate(%q, %q) err = %v, want the mid-path-extension rejection", tc.doc, tc.path, err)
			}
		}
	})

	t.Run("wrongTypeIntermediateRejected", func(t *testing.T) {
		if _, err := p.SetCreate(`{"a":5}`, "a.b", 1); err == nil {
			t.Error("SetCreate over a scalar intermediate must error")
		}
		if _, err := p.Set(`{"a":"str"}`, "a.b", 1); err == nil {
			t.Error("Set over a scalar mid-path must error")
		}
	})

	t.Run("sliceAndStepSemantics", func(t *testing.T) {
		got, err := p.Set(`{"a":[1,2,3,4,5]}`, "a[4:0:-1]", 9)
		if err != nil {
			t.Fatalf("negative-step set: %v", err)
		}
		if got != `{"a":[1,9,9,9,9]}` {
			t.Errorf("negative-step set = %s", got)
		}
		got, err = p.Delete(`{"a":[1,2,3,4,5]}`, "a[4:0:-1]")
		if err != nil {
			t.Fatalf("negative-step delete: %v", err)
		}
		if got != `{"a":[1]}` {
			t.Errorf("negative-step delete = %s", got)
		}
		got, err = p.Set(`{"a":[1,2,3,4,5,6]}`, "a[0:6:2]", 9)
		if err != nil {
			t.Fatalf("stepped set: %v", err)
		}
		if got != `{"a":[9,2,9,4,9,6]}` {
			t.Errorf("stepped set = %s", got)
		}
	})

	t.Run("appendAndOOB", func(t *testing.T) {
		got, err := p.Set(`{"a":[1]}`, "a[+]", 9)
		if err != nil {
			t.Fatalf("append: %v", err)
		}
		if got != `{"a":[1,9]}` {
			t.Errorf("append = %s", got)
		}
		// Default CreatePaths: an out-of-range terminal index extends with nulls.
		got, err = p.Set(`{"arr":[1]}`, "arr[5]", 1)
		if err != nil {
			t.Fatalf("oob extend: %v", err)
		}
		if got != `{"arr":[1,null,null,null,null,1]}` {
			t.Errorf("oob extend = %s", got)
		}
	})

	t.Run("wildcardSpreadOnObject", func(t *testing.T) {
		got, err := p.Set(`{"o":{"x":1,"y":2}}`, "o[*]", 9)
		if err != nil {
			t.Fatalf("Set: %v", err)
		}
		if got != `{"o":{"x":9,"y":9}}` {
			t.Errorf("object wildcard set = %s", got)
		}
	})
}

// TestEngine_SegmentCreation_Branches pins the segment-creation engine
// branches (setValueWithSegments family) reachable via public Set/SetCreate:
// JSON Pointer creation with escapes, pointer array-extension rejection,
// sized slice creation, extract-as-intermediate navigation, slice-then-extract
// distributed set, and append-parent rules.
func TestEngine_SegmentCreation_Branches(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	t.Run("pointerCreateDeepAndEscapes", func(t *testing.T) {
		got, err := p.Set(`{}`, "/a/b/c", 1)
		if err != nil || got != `{"a":{"b":{"c":1}}}` {
			t.Errorf("pointer deep creation = (%s, %v)", got, err)
		}
		got, err = p.Set(`{}`, "/a~1b/c~0d", 1)
		if err != nil {
			t.Fatalf("pointer escape creation: %v", err)
		}
		m := mustParseMap(t, got)
		if _, ok := m["a/b"]; !ok {
			t.Errorf("escaped ~1 key not created: %s", got)
		}
		inner := m["a/b"].(map[string]any)
		if _, ok := inner["c~d"]; !ok {
			t.Errorf("escaped ~0 key not created: %s", got)
		}
	})

	t.Run("pointerArrayExtensionRejected", func(t *testing.T) {
		_, err := p.Set(`{}`, "/arr/0", 1)
		if err == nil || !strings.Contains(err.Error(), "cannot extend array via JSON Pointer") {
			t.Errorf("pointer array extension err = %v, want explicit rejection", err)
		}
	})

	t.Run("sizedSliceCreation", func(t *testing.T) {
		got, err := p.SetCreate(`{}`, "a[0:3]", 9)
		if err != nil || got != `{"a":[9,9,9]}` {
			t.Errorf("sized slice creation = (%s, %v), want [9,9,9]", got, err)
		}
	})

	t.Run("extractAsIntermediateCreates", func(t *testing.T) {
		got, err := p.SetCreate(`{"a":{"k":{}}}`, "a{k}.new", 9)
		if err != nil || got != `{"a":{"k":{"new":9}}}` {
			t.Errorf("extract-intermediate create = (%s, %v)", got, err)
		}
		// Without CreatePaths the same shape still lands (field exists upstream).
		got, err = p.Set(`{"a":{"k":{}}}`, "a{k}.new", 9)
		if err != nil || got != `{"a":{"k":{"new":9}}}` {
			t.Errorf("extract-intermediate set = (%s, %v)", got, err)
		}
	})

	t.Run("sliceThenExtractDistributedSet", func(t *testing.T) {
		got, err := p.Set(`{"a":[{"k":1},{"k":2},{"k":3}]}`, "a[0:2]{k}", 9)
		if err != nil {
			t.Fatalf("slice-then-extract set: %v", err)
		}
		if got != `{"a":[{"k":9},{"k":9},{"k":3}]}` {
			t.Errorf("distributed slice-extract set = %s, want first two updated", got)
		}
	})

	t.Run("sliceAsIntermediatePropertyFails", func(t *testing.T) {
		if _, err := p.Set(`{"a":[1,2,3]}`, "a[0:2].b", 9); err == nil {
			t.Error("property access under a sliced scalar must error")
		}
	})

	t.Run("flatExtractSemantics", func(t *testing.T) {
		// Disclosed: a scalar flat-extract value REPLACES an existing array field.
		got, err := p.Set(`{"items":[{"t":[1]}]}`, "items[*]{flat:t}", 7)
		if err != nil || got != `{"items":[{"t":7}]}` {
			t.Errorf("flat scalar set = (%s, %v), want replacement", got, err)
		}
		// Non-map elements reject the extract (strict, unlike the skip path).
		if _, err := p.Set(`{"items":[{"t":[1,2]},5]}`, "items[*]{flat:t}", []any{8}); err == nil {
			t.Error("flat extract over a non-map element must error")
		}
	})

	t.Run("appendParentRules", func(t *testing.T) {
		if _, err := p.Set(`[1,2]`, "[+]", 9); err == nil {
			t.Error("root append must be rejected (no parent path)")
		}
		got, err := p.Set(`{"a":{"b":[1]}}`, "a.b[+]", 9)
		if err != nil || got != `{"a":{"b":[1,9]}}` {
			t.Errorf("nested append = (%s, %v)", got, err)
		}
	})
}

// TestEngine_DistributedAndSlice_Branches pins the recursive engine's
// distributed wildcard-index ops, flat-extract+post-op phases, and slice
// handler arms, via the public API.
func TestEngine_DistributedAndSlice_Branches(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	t.Run("distributedWildcardIndex", func(t *testing.T) {
		got, err := p.Get(`{"items":[[1,2],[3,4]]}`, "items[*][0]")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		assertJSONEqual(t, `[1,3]`, mustMarshalForTest(t, got))

		got, err = p.Set(`{"items":[[1,2],[3,4]]}`, "items[*][0]", 9)
		if err != nil || got != `{"items":[[9,2],[9,4]]}` {
			t.Errorf("distributed set = (%s, %v)", got, err)
		}
		got, err = p.Delete(`{"items":[[1,2],[3,4]]}`, "items[*][0]")
		if err != nil || got != `{"items":[[2],[4]]}` {
			t.Errorf("distributed delete = (%s, %v)", got, err)
		}
	})

	t.Run("distributedGetOOBSkipsSetOOBErrors", func(t *testing.T) {
		got, err := p.Get(`{"items":[[1,2],[3,4]]}`, "items[*][5]")
		if err != nil {
			t.Fatalf("distributed OOB get: %v", err)
		}
		assertJSONEqual(t, `[]`, mustMarshalForTest(t, got))

		_, err = p.Set(`{"items":[[1],[2]]}`, "items[*][3]", 9)
		if err == nil || !strings.Contains(err.Error(), "array extension beyond its current length is not supported") {
			t.Errorf("distributed OOB set err = %v, want the trailing-extension rejection", err)
		}
	})

	t.Run("flatExtractThenPostOps", func(t *testing.T) {
		got, err := p.Get(`{"items":[{"t":[1,2]},{"t":[3]}]}`, "items[*]{flat:t}[0]")
		if err != nil {
			t.Fatalf("flat+index get: %v", err)
		}
		if got != float64(1) {
			t.Errorf("flattened [1,2,3][0] = %#v, want 1", got)
		}
		got, err = p.Set(`{"items":[{"t":[1,2,3]}]}`, "items[*]{flat:t}[0:2]", 9)
		if err != nil || got != `{"items":[{"t":[9,9,3]}]}` {
			t.Errorf("flat+slice set = (%s, %v)", got, err)
		}
		got, err = p.Delete(`{"items":[{"t":[1,2]}]}`, "items[*]{flat:t}[1]")
		if err != nil || got != `{"items":[{"t":[1]}]}` {
			t.Errorf("flat+index delete = (%s, %v)", got, err)
		}
	})

	t.Run("sliceHandlerArms", func(t *testing.T) {
		got, err := p.Get(`{"a":[1,2,3,4,5]}`, "a[::2]")
		if err != nil {
			t.Fatalf("full-range step get: %v", err)
		}
		assertJSONEqual(t, `[1,3,5]`, mustMarshalForTest(t, got))

		got, err = p.Get(`{"a":[1,2,3]}`, "a[::-1]")
		if err != nil {
			t.Fatalf("reverse get: %v", err)
		}
		assertJSONEqual(t, `[3,2,1]`, mustMarshalForTest(t, got))

		// Disclosed: slice bounds clamp to the array length on Get.
		got, err = p.Get(`{"a":[1,2,3]}`, "a[0:100]")
		if err != nil {
			t.Fatalf("OOB slice get: %v", err)
		}
		assertJSONEqual(t, `[1,2,3]`, mustMarshalForTest(t, got))

		// slicing an object reports the compiled engine's type error
		// (the former "[null]" tolerance is gone — one verdict on both engines).
		got, err = p.Get(`{"o":{"x":1}}`, "o[0:2]")
		if !errors.Is(err, ErrTypeMismatch) {
			t.Fatalf("slice on object: got %v, err=%v; want ErrTypeMismatch", got, err)
		}
		if got != nil {
			t.Fatalf("slice on object: result = %v, want nil", got)
		}
	})
}

// mustMarshalForTest re-marshals a Get result for JSON-level comparison.
func mustMarshalForTest(t *testing.T, v any) string {
	t.Helper()
	b, err := Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}

// ============================================================================
// GAP-001 coverage batch: uncovered branches in operation_set.go,
// operation_delete.go, operation_array.go and processor_set/delete.go.
// Each subtest comment names the branch it pins.
// ============================================================================

// gapSegmentParser maps fixed test paths to hand-built segment lists so the set/delete walkers
// can reach dispatch branches the built-in parser cannot produce from public syntax
// (negative-step slice finals, extract/wildcard finals, empty-key extracts,
// oversized slice creations).
type gapSegmentParser struct {
	segs map[string][]internal.PathSegment
}

func (g gapSegmentParser) ParsePath(path string) ([]internal.PathSegment, error) {
	if segs, ok := g.segs[path]; ok {
		return segs, nil
	}
	return nil, fmt.Errorf("gapSegmentParser: no segments registered for %q", path)
}

// gapSeg builds a property segment.
func gapSeg(key string) internal.PathSegment {
	return internal.PathSegment{Type: internal.PropertySegment, Key: key}
}

// gapSliceSeg builds an array-slice segment with explicit flags.
func gapSliceSeg(start, end, step int, hasStart, hasEnd, hasStep bool) internal.PathSegment {
	var flags internal.PathSegmentFlags
	if hasStart {
		flags |= internal.FlagHasStart
	}
	if hasEnd {
		flags |= internal.FlagHasEnd
	}
	if hasStep {
		flags |= internal.FlagHasStep
	}
	return internal.PathSegment{Type: internal.ArraySliceSegment, Index: start, End: end, Step: step, Flags: flags}
}

// gapExtractSeg builds an extract segment.
func gapExtractSeg(key string) internal.PathSegment {
	return internal.PathSegment{Type: internal.ExtractSegment, Key: key}
}

// TestSet_SliceIndexExtension pins the array-extension branches in extendArrayAndSetSliceValue /
// extendArrayAndSetValue that the happy-path tables skip: root-container rejection
// and the negative-bounds slice-parameter clamps. Size-limit rejections need a custom parser
// (path validation rejects oversized indices in built-in syntax); the nested/parent-type arms
// are covered white-box in the follow-up test.
func TestSet_SliceIndexExtension(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	tests := []struct {
		name     string
		doc      string
		path     string
		value    any
		wantErr  string
		wantJSON string
	}{
		{name: "rootSliceExtendRejected", doc: `[1,2,3]`, path: "[0:5]", value: 9,
			wantErr: "cannot extend the root array"},
		{name: "rootIndexExtendRejected", doc: `[1,2,3]`, path: "[5]", value: 9,
			wantErr: "cannot extend the root array"},
		{name: "sliceNegativeStartClamp", doc: `{"a":[1,2,3]}`, path: "a[-5:2]", value: 9,
			wantJSON: `{"a":[9,9,3]}`},
		{name: "sliceNegativeEnd", doc: `{"a":[1,2,3]}`, path: "a[1:-1]", value: 9,
			wantJSON: `{"a":[1,9,3]}`},
		{name: "autoExtNegativeIndexRejected", doc: `{"a":[1,2]}`, path: "a.-5", value: 9,
			wantErr: "out of range"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := p.Set(tc.doc, tc.path, tc.value)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error %q, got result %s", tc.wantErr, got)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Set: %v", err)
			}
			assertJSONEqual(t, tc.wantJSON, got)
		})
	}

	t.Run("sizeLimitsViaParser", func(t *testing.T) {
		// operation_set.go extendArrayAndSetSliceValue / extendArrayAndSetValue size bounds. Path
		// validation rejects 999999999 in built-in syntax, so the branches need
		// custom parser segments.
		cfg := DefaultConfig()
		cfg.CustomPathParser = gapSegmentParser{segs: map[string][]internal.PathSegment{
			"slcovr": {gapSeg("a"), gapSliceSeg(0, 999999999, 1, true, true, false)},
			"idxovr": {gapSeg("a"), internal.PathSegment{Type: internal.ArrayIndexSegment, Index: 999999999}},
		}}
		pp, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer pp.Close()

		if _, err := pp.Set(`{"a":[1,2]}`, "slcovr", 9); err == nil {
			t.Fatal("expected slice-end size error")
		} else if !strings.Contains(err.Error(), "out of allowed range") {
			t.Fatalf("wrong error: %v", err)
		}
		if _, err := pp.Set(`{"a":[1,2]}`, "idxovr", 9); err == nil {
			t.Fatal("expected index size error")
		} else if !strings.Contains(err.Error(), "out of allowed range") {
			t.Fatalf("wrong error: %v", err)
		}
	})
}

// TestSet_ExtendHelpersContainers pins the parent-container arms of extendArrayAndSetSliceValue /
// extendArrayAndSetValue (nested arrays, non-array property values, scalar parents, mid-loop
// navigation failures). The dot walker's main navigation loop only reaches these helpers
// with an already-valid container, so the arms are exercised directly.
func TestSet_ExtendHelpersContainers(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	idxSeg := func(i int) internal.PathSegment {
		return internal.PathSegment{Type: internal.ArrayIndexSegment, Index: i}
	}
	sliceSeg := func(start, end int) internal.PathSegment {
		return gapSliceSeg(start, end, 1, true, true, false)
	}

	t.Run("sliceMapParentNonArrayValue", func(t *testing.T) {
		// extendArrayAndSetSliceValue: property parent whose value is not an array; the existing
		// value is replaced by the extended array.
		root := map[string]any{"a": "str"}
		if err := p.extendArrayAndSetSliceValue(root,
			[]internal.PathSegment{gapSeg("a"), sliceSeg(3, 5)}, 3, 5, 1, 9, nil); err != nil {
			t.Fatalf("extend: %v", err)
		}
		arr, ok := root["a"].([]any)
		if !ok || len(arr) != 5 || arr[3] != 9 || arr[4] != 9 {
			t.Fatalf("root = %#v, want a=[null null null 9 9]", root)
		}
	})

	t.Run("sliceScalarParentRejected", func(t *testing.T) {
		// extendArrayAndSetSliceValue default arm: scalar parent container.
		err := p.extendArrayAndSetSliceValue("scalar",
			[]internal.PathSegment{gapSeg("a"), sliceSeg(3, 5)}, 3, 5, 1, 9, nil)
		if err == nil {
			t.Fatal("expected parent-of-type error")
		} else if !strings.Contains(err.Error(), "cannot extend array in parent of type string") {
			t.Fatalf("wrong error: %v", err)
		}
	})

	t.Run("sliceNavFailureMidLoop", func(t *testing.T) {
		// extendArrayAndSetSliceValue navigation loop: an array-index segment
		// against a map container fails inside the parent walk.
		err := p.extendArrayAndSetSliceValue(map[string]any{},
			[]internal.PathSegment{idxSeg(0), gapSeg("a"), sliceSeg(0, 2)}, 0, 2, 1, 9, nil)
		if err == nil {
			t.Fatal("expected navigation error")
		} else if !strings.Contains(err.Error(), "failed to navigate to segment") {
			t.Fatalf("wrong error: %v", err)
		}
	})

	t.Run("sliceNestedArrayParent", func(t *testing.T) {
		// extendArrayAndSetSliceValue []any parent: extends the nested array.
		root := []any{[]any{1, 2}}
		if err := p.extendArrayAndSetSliceValue(root,
			[]internal.PathSegment{idxSeg(0), sliceSeg(3, 5)}, 3, 5, 1, 9, nil); err != nil {
			t.Fatalf("extend: %v", err)
		}
		inner := root[0].([]any)
		if len(inner) != 5 || inner[3] != 9 || inner[4] != 9 {
			t.Fatalf("nested = %#v, want [1 2 null 9 9]", inner)
		}
	})

	t.Run("sliceNestedParentNotArray", func(t *testing.T) {
		// extendArrayAndSetSliceValue []any parent: element is not an array.
		err := p.extendArrayAndSetSliceValue([]any{1, 2},
			[]internal.PathSegment{idxSeg(0), sliceSeg(3, 5)}, 3, 5, 1, 9, nil)
		if err == nil {
			t.Fatal("expected nested-not-array error")
		} else if !strings.Contains(err.Error(), "cannot extend nested array at index 0") {
			t.Fatalf("wrong error: %v", err)
		}
	})

	t.Run("sliceNestedParentBadIndex", func(t *testing.T) {
		// extendArrayAndSetSliceValue []any parent: raw index -5 is out of range for the parent
		// (resolveParentArrayIndex error wrap).
		err := p.extendArrayAndSetSliceValue([]any{1, 2},
			[]internal.PathSegment{idxSeg(-5), sliceSeg(3, 5)}, 3, 5, 1, 9, nil)
		if err == nil {
			t.Fatal("expected parent-index error")
		} else if !strings.Contains(err.Error(), "cannot extend nested array") {
			t.Fatalf("wrong error: %v", err)
		}
	})

	t.Run("indexMapParentNonArrayValue", func(t *testing.T) {
		// extendArrayAndSetValue: property parent whose value is not an array.
		root := map[string]any{"a": "str"}
		if err := p.extendArrayAndSetValue(root,
			[]internal.PathSegment{gapSeg("a"), idxSeg(3)}, 3, 9, nil); err != nil {
			t.Fatalf("extend: %v", err)
		}
		arr, ok := root["a"].([]any)
		if !ok || len(arr) != 4 || arr[3] != 9 {
			t.Fatalf("root = %#v, want a=[null null null 9]", root)
		}
	})

	t.Run("indexScalarParentRejected", func(t *testing.T) {
		// extendArrayAndSetValue default arm: scalar parent container.
		err := p.extendArrayAndSetValue("scalar",
			[]internal.PathSegment{gapSeg("a"), idxSeg(3)}, 3, 9, nil)
		if err == nil {
			t.Fatal("expected parent-of-type error")
		} else if !strings.Contains(err.Error(), "cannot extend array in parent of type string") {
			t.Fatalf("wrong error: %v", err)
		}
	})

	t.Run("indexNavFailureMidLoop", func(t *testing.T) {
		// extendArrayAndSetValue navigation loop failure.
		err := p.extendArrayAndSetValue(map[string]any{},
			[]internal.PathSegment{idxSeg(0), gapSeg("a"), idxSeg(3)}, 3, 9, nil)
		if err == nil {
			t.Fatal("expected navigation error")
		} else if !strings.Contains(err.Error(), "failed to navigate to segment") {
			t.Fatalf("wrong error: %v", err)
		}
	})

	t.Run("indexNestedArrayParent", func(t *testing.T) {
		// extendArrayAndSetValue []any parent: extends the nested array.
		root := []any{[]any{1, 2}}
		if err := p.extendArrayAndSetValue(root,
			[]internal.PathSegment{idxSeg(0), idxSeg(3)}, 3, 9, nil); err != nil {
			t.Fatalf("extend: %v", err)
		}
		inner := root[0].([]any)
		if len(inner) != 4 || inner[3] != 9 {
			t.Fatalf("nested = %#v, want [1 2 null 9]", inner)
		}
	})

	t.Run("indexNestedParentNotArray", func(t *testing.T) {
		// extendArrayAndSetValue []any parent: element is not an array.
		err := p.extendArrayAndSetValue([]any{1, 2},
			[]internal.PathSegment{idxSeg(0), idxSeg(3)}, 3, 9, nil)
		if err == nil {
			t.Fatal("expected nested-not-array error")
		} else if !strings.Contains(err.Error(), "cannot extend nested array at index 0") {
			t.Fatalf("wrong error: %v", err)
		}
	})

	t.Run("indexNestedParentBadIndex", func(t *testing.T) {
		// extendArrayAndSetValue []any parent: raw index out of parent range.
		err := p.extendArrayAndSetValue([]any{1, 2},
			[]internal.PathSegment{idxSeg(-5), idxSeg(3)}, 3, 9, nil)
		if err == nil {
			t.Fatal("expected parent-index error")
		} else if !strings.Contains(err.Error(), "cannot extend nested array") {
			t.Fatalf("wrong error: %v", err)
		}
	})
}

// TestSet_JSONPointerEdges pins the JSON Pointer navigation/final branches
// that only fire when a pointer traverses or targets an array (operation_set.go
// createPathSegmentForJSONPointerWithExtension / setJSONPointerFinalValue).
func TestSet_JSONPointerEdges(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	tests := []struct {
		name     string
		doc      string
		path     string
		value    any
		wantErr  string
		wantJSON string
	}{
		{name: "pointerThroughArrayElement", doc: `{"a":[{"b":1}]}`, path: "/a/0/b", value: 9,
			wantJSON: `{"a":[{"b":9}]}`},
		{name: "pointerNavIndexOOB", doc: `{"a":[1]}`, path: "/a/3/b", value: 9,
			wantErr: "cannot extend array via JSON Pointer"},
		{name: "pointerNavIndexOverLimit", doc: `{"a":[1]}`, path: "/a/999999999/b", value: 9,
			wantErr: "exceeds maximum"},
		{name: "pointerNavBadIndex", doc: `{"a":[1]}`, path: "/a/x/b", value: 9,
			wantErr: "invalid array index for JSON Pointer"},
		{name: "pointerNavThroughScalar", doc: `{"a":"s"}`, path: "/a/b/c", value: 9,
			wantErr: "cannot navigate through"},
		// negative pointer indices now resolve from the end on Set,
		// matching Get/Delete ("/a/-1" was previously rejected on Set alone).
		{name: "pointerFinalNegativeIndex", doc: `{"a":[1,2]}`, path: "/a/-1", value: 9,
			wantJSON: `{"a":[1,9]}`},
		{name: "pointerFinalNegativeIndexNav", doc: `{"a":[[1,2]]}`, path: "/a/-1/0", value: 9,
			wantJSON: `{"a":[[9,2]]}`},
		{name: "pointerFinalNegativeIndexOOB", doc: `{"a":[1]}`, path: "/a/-3", value: 9,
			wantErr: "invalid array index"},
		{name: "pointerFinalOOB", doc: `{"a":[1]}`, path: "/a/3", value: 9,
			wantErr: "cannot extend array via JSON Pointer past length"},
		{name: "pointerFinalOverLimit", doc: `{"a":[]}`, path: "/a/999999999", value: 9,
			wantErr: "exceeds maximum"},
		{name: "pointerFinalBadIndex", doc: `{"a":[1]}`, path: "/a/x", value: 9,
			wantErr: "invalid array index"},
		{name: "pointerFinalOnScalar", doc: `{"a":[1]}`, path: "/a/0/x", value: 9,
			wantErr: "cannot set value on type float64"},
		{name: "pointerEscapedSlashKey", doc: `{"a/b":1}`, path: "/a~1b", value: 9,
			wantJSON: `{"a/b":9}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := p.Set(tc.doc, tc.path, tc.value)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error %q, got result %s", tc.wantErr, got)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Set: %v", err)
			}
			assertJSONEqual(t, tc.wantJSON, got)
		})
	}
}

// TestSet_WalkerDispatches pins segment-dispatch branches the built-in
// parser cannot produce from public path syntax, driven through a processor-
// level CustomPathParser (plus a few white-box walker calls for single branches).
func TestSet_WalkerDispatches(t *testing.T) {
	parser := gapSegmentParser{segs: map[string][]internal.PathSegment{
		"extfinal":   {gapSeg("d"), gapExtractSeg("t")},
		"badseg":     {internal.PathSegment{Type: internal.WildcardSegment}},
		"negstep":    {gapSeg("a"), gapSliceSeg(0, 3, -1, true, true, true)},
		"sliceinter": {gapSeg("a"), gapSliceSeg(0, 1, 1, true, true, false), gapSeg("b")},
		"sliceext":   {gapSeg("a"), gapSliceSeg(0, 1, 1, true, true, false), gapExtractSeg("t")},
		"extempty":   {gapExtractSeg(""), gapSeg("x")},
		"extovr":     {gapExtractSeg("x"), gapSliceSeg(0, 999999999, 1, true, true, false)},
		"propovr":    {gapSeg("x"), gapSliceSeg(0, 999999999, 1, true, true, false)},
		"propslice0": {gapSeg("x"), gapSliceSeg(0, 0, 1, false, true, false)},
		"propwild":   {gapSeg("x"), internal.PathSegment{Type: internal.WildcardSegment}},
	}}

	parserCfg := DefaultConfig()
	parserCfg.CustomPathParser = parser
	p, err := New(parserCfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	t.Run("extractFinalSegment", func(t *testing.T) {
		// operation_set.go setValueForSegment ExtractSegment dispatch.
		got, err := p.Set(`{"d":{"t":1}}`, "extfinal", 9)
		if err != nil {
			t.Fatalf("Set: %v", err)
		}
		assertJSONEqual(t, `{"d":{"t":9}}`, got)
	})

	t.Run("unsupportedSegmentType", func(t *testing.T) {
		// operation_set.go setValueForSegment default dispatch.
		if _, err := p.Set(`{"d":{}}`, "badseg", 9); err == nil {
			t.Fatal("expected unsupported-segment-type error")
		}
	})

	t.Run("negativeStepSliceFinal", func(t *testing.T) {
		// operation_set.go getSliceParameters step guard, surfaced
		// through setValueForArraySliceWithAutoExtension's error return.
		if _, err := p.Set(`{"a":[1,2,3]}`, "negstep", 9); err == nil {
			t.Fatal("expected step-must-be-positive error")
		} else if !strings.Contains(err.Error(), "step must be positive") {
			t.Fatalf("wrong error: %v", err)
		}
	})

	t.Run("sliceIntermediateRejected", func(t *testing.T) {
		// operation_set.go navigateToSegment: slice not followed by extract.
		if _, err := p.Set(`{"a":[1,2]}`, "sliceinter", 9); err == nil {
			t.Fatal("expected intermediate-slice error")
		} else if !strings.Contains(err.Error(), "array slice not supported as intermediate") {
			t.Fatalf("wrong error: %v", err)
		}
	})

	t.Run("sliceBeforeExtractPassesThrough", func(t *testing.T) {
		// operation_set.go navigateToSegment: slice followed by extract returns the current
		// container, and the trailing extract then distributes the write across every element
		// (the walker's extract arm).
		got, err := p.Set(`{"a":[1,2]}`, "sliceext", 9)
		if err != nil {
			t.Fatalf("Set: %v", err)
		}
		assertJSONEqual(t, `{"a":[{"t":9},{"t":9}]}`, got)
	})

	t.Run("emptyExtractKeyNav", func(t *testing.T) {
		// operation_set.go navigateToExtraction empty-field guard.
		if _, err := p.Set(`{"d":{}}`, "extempty", 9); err == nil {
			t.Fatal("expected invalid-extraction error")
		}
	})

	t.Run("extractCreateSliceOverLimit", func(t *testing.T) {
		// operation_set.go createContainerForNextSegment slice size bound,
		// propagated through navigateToExtraction's create branch.
		if _, err := p.Set(`{"d":{}}`, "extovr", 9); err == nil {
			t.Fatal("expected slice-size error")
		}
	})

	t.Run("propertyCreateSliceOverLimit", func(t *testing.T) {
		// operation_set.go navigateToProperty create branch with an oversized next-segment slice.
		if _, err := p.Set(`{}`, "propovr", 9); err == nil {
			t.Fatal("expected slice-size error")
		}
	})

	t.Run("propertyCreateSliceEndZero", func(t *testing.T) {
		// operation_set.go createContainerForNextSegment: end<=0 slice creates
		// an empty array (the final slice write then rejects the empty range).
		if _, err := p.Set(`{}`, "propslice0", 9); err == nil {
			t.Fatal("expected invalid slice range error")
		}
	})

	t.Run("propertyCreateWildcardContainer", func(t *testing.T) {
		// operation_set.go createContainerForNextSegment default container.
		if _, err := p.Set(`{}`, "propwild", 9); err == nil {
			t.Fatal("expected unsupported-segment error")
		}
	})

	t.Run("emptySegmentsRejected", func(t *testing.T) {
		// operation_set.go setValueWithSegments no-segments guard.
		if err := p.setValueWithSegments(map[string]any{}, nil, 1, true, nil); err == nil {
			t.Fatal("expected no-segments error")
		}
	})

	t.Run("appendNonArrayTarget", func(t *testing.T) {
		// operation_set.go handleAppendOperation non-array target guard.
		if _, err := p.Set(`{"a":{"b":1}}`, "a[+]", 1); err == nil {
			t.Fatal("expected append-to-non-array error")
		}
	})

	t.Run("assignValueToSliceStepClamp", func(t *testing.T) {
		// operation_array.go assignValueToSlice: a step wider than the range
		// writes only the start position.
		arr := []any{0, 1, 2, 3}
		if err := p.assignValueToSlice(arr, 1, 3, 10, "x", nil); err != nil {
			t.Fatalf("assignValueToSlice: %v", err)
		}
		if arr[1] != "x" || arr[2] != 2 {
			t.Fatalf("clamped step wrote %v, want [0 x 2 3]", arr)
		}
	})

	t.Run("isArrayIndexBracketed", func(t *testing.T) {
		// operation_array.go isArrayIndex bracket-strip branch.
		if !p.isArrayIndex("[3]") {
			t.Fatal("[3] should parse as an index")
		}
	})

	t.Run("containsDeletedMarkerDepthCap", func(t *testing.T) {
		// operation_array.go containsDeletedMarkerDepth depth cap.
		deep := any([]any{0})
		for range 210 {
			deep = []any{deep}
		}
		if containsDeletedMarker(deep) {
			t.Fatal("no marker present, must report false")
		}
	})

	t.Run("isSimpleSliceAndIndexRejects", func(t *testing.T) {
		// operation_set.go isSimpleArraySlicePath /
		// isSimpleArrayIndexPath misordered-bracket guards.
		if p.isSimpleArraySlicePath("]x[0:1]") {
			t.Fatal("]x[0:1] must not count as a simple slice path")
		}
		if p.isSimpleArraySlicePath("a[0]b:c") {
			t.Fatal("colon outside brackets must not count as a simple slice path")
		}
		if p.isSimpleArrayIndexPath("]a[0]") {
			t.Fatal("]a[0] must not count as a simple index path")
		}
	})

	t.Run("appendAndSetParentContainers", func(t *testing.T) {
		// operation_set.go appendAndSetParent: map[any]any parent, array parent
		// with a non-index segment, and unsupported parent type.
		if err := p.appendAndSetParent(map[any]any{"k": []any{1}},
			gapSeg("k"), []any{1}, 2, nil); err != nil {
			t.Fatalf("map[any]any parent: %v", err)
		}
		if err := p.appendAndSetParent([]any{[]any{1}},
			gapSeg("k"), []any{1}, 2, nil); err == nil {
			t.Fatal("array parent with property segment must fail")
		}
		if err := p.appendAndSetParent("str", gapSeg("k"), []any{}, 2, nil); err == nil {
			t.Fatal("scalar parent must fail")
		}
	})

	t.Run("parsePathCustomAndRender", func(t *testing.T) {
		// path.go parsePath: custom-parser branch (success, error) and renderPathSegments'
		// non-dot-notation segment rejection.
		pErr, err := New(Config{CustomPathParser: gapErrParser{}})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer pErr.Close()
		if _, err := pErr.parsePath("x"); err == nil {
			t.Fatal("expected parser error")
		}

		renderParser := gapSegmentParser{segs: map[string][]internal.PathSegment{
			"dotok":     {gapSeg("a"), gapSeg("b")},
			"renderbad": {gapSliceSeg(0, 2, 1, true, true, false)},
		}}
		pOK, err := New(Config{CustomPathParser: renderParser})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer pOK.Close()
		parts, err := pOK.parsePath("dotok")
		if err != nil || len(parts) != 2 || parts[0] != "a" {
			t.Fatalf("parsePath dot-notation render = %v, %v", parts, err)
		}
		if _, err := pOK.parsePath("renderbad"); err == nil {
			t.Fatal("expected render rejection for slice segment in dot-notation path")
		}
	})
}

// gapErrParser is a CustomPathParser that always fails; used for parser-error
// returns in operation_set.go (setValueDotNotationWithCreation) and path.go.
type gapErrParser struct{}

func (gapErrParser) ParsePath(path string) ([]internal.PathSegment, error) {
	return nil, fmt.Errorf("gapErrParser rejects %q", path)
}

// TestSet_FlatExtract pins the setValueForArrayExtractFlat combination branches (existing
// array/scalar, missing key, non-object items). The built-in "{flat:t}" syntax routes
// through the recursive engine's own writer, so these need a flat-flagged extract segment
// via a custom parser.
func TestSet_FlatExtract(t *testing.T) {
	parserCfg := DefaultConfig()
	parserCfg.CustomPathParser = gapSegmentParser{segs: map[string][]internal.PathSegment{
		"flatdoc": {gapSeg("items"), {Type: internal.ExtractSegment, Key: "t", Flags: internal.FlagIsFlat}},
	}}
	p, err := New(parserCfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	tests := []struct {
		name     string
		doc      string
		value    any
		wantJSON string
	}{
		{name: "existingArrayPlusArrayValue", doc: `{"items":[{"t":[1]}]}`, value: []any{2, 3},
			wantJSON: `{"items":[{"t":[1,2,3]}]}`},
		{name: "existingScalarPlusArrayValue", doc: `{"items":[{"t":1}]}`, value: []any{2},
			wantJSON: `{"items":[{"t":[1,2]}]}`},
		{name: "existingScalarPlusScalarValue", doc: `{"items":[{"t":1}]}`, value: 2,
			wantJSON: `{"items":[{"t":[1,2]}]}`},
		{name: "missingKeyPlusScalarValue", doc: `{"items":[{"s":1}]}`, value: 2,
			wantJSON: `{"items":[{"s":1,"t":[2]}]}`},
		{name: "missingKeyPlusArrayValue", doc: `{"items":[{"s":1}]}`, value: []any{2},
			wantJSON: `{"items":[{"s":1,"t":[2]}]}`},
		{name: "nonObjectItemPlusArrayValue", doc: `{"items":[1]}`, value: []any{2},
			wantJSON: `{"items":[{"t":[2]}]}`},
		{name: "nonObjectItemPlusScalarValue", doc: `{"items":[1]}`, value: 2,
			wantJSON: `{"items":[{"t":[2]}]}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := p.Set(tc.doc, "flatdoc", tc.value)
			if err != nil {
				t.Fatalf("Set: %v", err)
			}
			assertJSONEqual(t, tc.wantJSON, got)
		})
	}
}

// TestSetMultiple_EdgeArms pins SetMultiple branches the happy-path tables skip: root-path
// rejection, option/validation/parse failures, the all-failed summary, per-call parser delegation
// (success and failure), and the After hook on batch writes.
func TestSetMultiple_EdgeArms(t *testing.T) {
	doc := `{"a":1}`

	t.Run("complexPathUpdate", func(t *testing.T) {
		// Folded from the former TestSetMultipleAndCreate.
		result, err := SetMultiple(`{"a":{"b":1}}`, map[string]any{"a.b": 42})
		if err != nil {
			t.Fatalf("SetMultiple() error: %v", err)
		}
		assertJSONEqual(t, `{"a":{"b":42}}`, result)
	})

	t.Run("emptyUpdatesNoOp", func(t *testing.T) {
		// Folded from core_test.go TestSetMultiple/empty-updates : an empty updates
		// map is a successful no-op — the document passes through unchanged.
		result, err := SetMultiple(`{"user":{"name":"Alice"}}`, map[string]any{})
		if err != nil {
			t.Fatalf("SetMultiple(empty) error: %v", err)
		}
		assertJSONEqual(t, `{"user":{"name":"Alice"}}`, result)
	})

	t.Run("rootPathRejected", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		// operation_set.go setValueAtPathWithOptions: the empty path reaches the "cannot set root
		// value" guard only via SetMultiple (Set intercepts it).
		if _, err := p.SetMultiple(doc, map[string]any{"": 5}); err == nil {
			t.Fatal("expected cannot-set-root error")
		}
	})

	t.Run("parseFailureSkipsValidation", func(t *testing.T) {
		p, err := New(Config{SkipValidation: true})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		// processor_set.go SetMultiple parseJSON failure branch.
		if _, err := p.SetMultiple("notjson", map[string]any{"a": 1}); err == nil {
			t.Fatal("expected parse error")
		}
	})

	t.Run("allUpdatesFailed", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		// processor_set.go SetMultiple successCount==0 summary error: with ContinueOnError
		// the per-path early return does not fire, so the "all N updates failed" summary reports
		// the failed batch.
		if _, err := p.SetMultiple(doc, map[string]any{"x.y": 2},
			Config{CreatePaths: false, ContinueOnError: true}); err == nil {
			t.Fatal("expected all-failed error")
		} else if !strings.Contains(err.Error(), "all 1 updates failed") {
			t.Fatalf("wrong error: %v", err)
		}
	})

	t.Run("perCallParserDelegation", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		// processor_set.go SetMultiple delegation success branch.
		got, err := p.SetMultiple(doc, map[string]any{"a": 2}, Config{CustomPathParser: passthroughPathParser{}, CreatePaths: true})
		if err != nil {
			t.Fatalf("delegated SetMultiple: %v", err)
		}
		assertJSONEqual(t, `{"a":2}`, got)
	})

	t.Run("afterHookTransformsResult", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		// processor_set.go SetMultiple executeAfterString hook tail.
		p.AddHook(&HookFunc{AfterFn: func(ctx HookContext, result any, err error) (any, error) {
			if s, ok := result.(string); ok {
				return s + " ", err
			}
			return result, err
		}})
		got, err := p.SetMultiple(doc, map[string]any{"a": 2})
		if err != nil {
			t.Fatalf("SetMultiple: %v", err)
		}
		if !strings.HasPrefix(got, `{"a":2}`) {
			t.Fatalf("hook-modified result = %q", got)
		}
	})
}

// TestSet_MarshalAndDelegation pins Set's marshal-failure branch and the per-call parser
// delegation branches (success + construction failure).
func TestSet_MarshalAndDelegation(t *testing.T) {
	t.Run("marshalFailure", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		// processor_set.go FastMarshalToString failure branch: NaN cannot be marshalled, so Set
		// must return the ORIGINAL document with the error.
		got, err := p.Set(`{"a":1}`, "x", math.NaN())
		if err == nil {
			t.Fatal("expected marshal error for NaN")
		}
		if !strings.Contains(err.Error(), "failed to marshal modified data") {
			t.Fatalf("wrong error: %v", err)
		}
		assertJSONEqual(t, `{"a":1}`, got)
	})

	t.Run("perCallParserDelegation", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		// processor_set.go Set delegation success branch.
		got, err := p.Set(`{"a":1}`, "a", 2, Config{CustomPathParser: passthroughPathParser{}, CreatePaths: true})
		if err != nil {
			t.Fatalf("delegated Set: %v", err)
		}
		assertJSONEqual(t, `{"a":2}`, got)
	})

}

// TestDelete pins Delete branches the happy-path tables skip: fast-path invalid JSON
// under SkipValidation, per-call parser delegation, hooks, and the output-size guards
// on both delete paths.
func TestDelete(t *testing.T) {
	doc := `{"a":1}`

	t.Run("fastPathInvalidJSON", func(t *testing.T) {
		p, err := New(Config{EnableCache: false, SkipValidation: true})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		// processor_delete.go fast-path unmarshalRootObject failure.
		if _, err := p.Delete("notjson", "a"); err == nil {
			t.Fatal("expected invalid-JSON error")
		}
	})

	t.Run("getFastPathInvalidJSON", func(t *testing.T) {
		p, err := New(Config{EnableCache: false, SkipValidation: true})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		// processor_get.go Get fast-path parse failure.
		if _, err := p.Get("notjson", "a"); err == nil {
			t.Fatal("expected invalid-JSON error")
		}
	})

	t.Run("getNoCacheParseFailure", func(t *testing.T) {
		p, err := New(Config{EnableCache: false, SkipValidation: true})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		// processor_get.go no-cache parseJSON failure branch.
		if _, err := p.Get("notjson", "a.b"); err == nil {
			t.Fatal("expected parse error")
		}
	})

	t.Run("getNoCachePathNotFound", func(t *testing.T) {
		p, err := New(Config{EnableCache: false})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		// processor_get.go no-cache recursive failure branch.
		if _, err := p.Get(`{"a":{}}`, "a.b"); err == nil {
			t.Fatal("expected path-not-found error")
		}
	})

	t.Run("perCallParserDelegation", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		// processor_delete.go Delete delegation success branch.
		got, err := p.Delete(doc, "a", Config{CustomPathParser: passthroughPathParser{}, CreatePaths: true})
		if err != nil {
			t.Fatalf("delegated Delete: %v", err)
		}
		assertJSONEqual(t, `{}`, got)
	})

	t.Run("afterHookObserves", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		// processor_delete.go Delete executeAfterString hook tail.
		seen := false
		p.AddHook(&HookFunc{AfterFn: func(ctx HookContext, result any, err error) (any, error) {
			seen = ctx.Operation == "delete"
			return result, err
		}})
		if _, err := p.Delete(doc, "a"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if !seen {
			t.Fatal("After hook did not observe the delete operation")
		}
	})

	t.Run("customParserDeleteMissingPath", func(t *testing.T) {
		p, err := New(Config{CustomPathParser: passthroughPathParser{}, CreatePaths: true})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		// operation_delete.go custom-parser branch: the existence pre-check
		// fails for a precise custom path, preserving delete-missing semantics.
		if _, err := p.Delete(`{"a":{}}`, "a.b"); err == nil {
			t.Fatal("expected path-not-found error for missing custom path")
		}
	})
}

// TestDelete_Walkers pins the operation_delete.go navigation and delete-property guards
// the dot-notation tables skip.
func TestDelete_Walkers(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	tests := []struct {
		name     string
		doc      string
		path     string
		wantErr  string
		wantJSON string
	}{
		{name: "missingIntermediate", doc: `{}`, path: "a.b", wantErr: "path not found: a"},
		{name: "arrayNavInvalidIndex", doc: `{"a":[1,2]}`, path: "a.x.y", wantErr: "invalid array index"},
		{name: "navThroughScalar", doc: `{"a":"s"}`, path: "a.b.c", wantErr: "cannot navigate through string"},
		{name: "deleteArrayElement", doc: `{"a":[1,2,3]}`, path: "a.1", wantJSON: `{"a":[1,3]}`},
		{name: "deletePropertyOnScalar", doc: `{"a":"s"}`, path: "a.b", wantErr: "cannot delete property"},
		{name: "pointerNavError", doc: `{}`, path: "/a/b", wantErr: "path not found: a"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := p.Delete(tc.doc, tc.path)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error %q, got %s", tc.wantErr, got)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Delete: %v", err)
			}
			assertJSONEqual(t, tc.wantJSON, got)
		})
	}

	t.Run("navigateToParentMapAny", func(t *testing.T) {
		// operation_delete.go navigateToParent map[any]any hit and miss arms.
		parent, final, err := p.navigateToParent(map[any]any{"k": []any{1}}, []string{"k", "0"})
		if err != nil || final != "0" {
			t.Fatalf("navigateToParent hit = %v, %q, %v", parent, final, err)
		}
		if _, _, err := p.navigateToParent(map[any]any{}, []string{"k", "0"}); err == nil {
			t.Fatal("expected path-not-found on map[any]any miss")
		}
	})

	t.Run("deleteArrayElementByIndexGuards", func(t *testing.T) {
		// operation_delete.go deleteArrayElementByIndex non-array
		// and negative out-of-range guards.
		if err := p.deleteArrayElementByIndex("str", 0); err == nil {
			t.Fatal("expected non-array error")
		}
		if err := p.deleteArrayElementByIndex([]any{1, 2}, -5); err == nil {
			t.Fatal("expected out-of-range error")
		}
	})
}

// TestSet_CustomParserDelegationPaths pins the two custom-parser wiring paths Set must honor: a per-call
// Config.CustomPathParser delegates the whole operation to a one-shot processor (delegateForPerCallParser,
// including processor-hook merge), and a processor-baked parser replaces splitPath's standard branch.
func TestSet_CustomParserDelegationPaths(t *testing.T) {
	t.Run("perCallParserDelegates", func(t *testing.T) {
		out, err := Set(`{}`, "a.b", 2, Config{CustomPathParser: passthroughPathParser{}, CreatePaths: true})
		if err != nil {
			t.Fatalf("Set with per-call parser: %v", err)
		}
		if out != `{"a":{"b":2}}` {
			t.Errorf("Set = %s, want {\"a\":{\"b\":2}}", out)
		}
	})

	t.Run("perCallParserDelegatesWithProcessorHooks", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		var hookRan bool
		p.AddHook(&HookFunc{
			AfterFn: func(ctx HookContext, result any, err error) (any, error) {
				hookRan = true
				return result, err
			},
		})
		out, err := p.Set(`{}`, "a.b", 2, Config{CustomPathParser: passthroughPathParser{}, CreatePaths: true})
		if err != nil {
			t.Fatalf("p.Set with per-call parser: %v", err)
		}
		if out != `{"a":{"b":2}}` {
			t.Errorf("p.Set = %s, want {\"a\":{\"b\":2}}", out)
		}
		if !hookRan {
			t.Error("processor hook did not run on delegated operation; hook merge missing")
		}
	})

	t.Run("bakedParserUsesSplitPathCustomBranch", func(t *testing.T) {
		p, err := New(Config{CustomPathParser: passthroughPathParser{}, CreatePaths: true})
		if err != nil {
			t.Fatalf("New with baked parser: %v", err)
		}
		defer p.Close()
		out, err := p.Set(`{}`, "a.b", 2)
		if err != nil {
			t.Fatalf("p.Set with baked parser: %v", err)
		}
		if out != `{"a":{"b":2}}` {
			t.Errorf("p.Set = %s, want {\"a\":{\"b\":2}}", out)
		}
	})
}

// TestAudit002_TerminalWildcardSetSlotDeterminism pins the fan-out slot contract of a
// TERMINAL wildcard Set over an object: slot 0 is the FIRST SORTED key and keeps the
// caller's LIVE REFERENCE (a post-Set mutation of the caller's value is visible there),
// every later slot holds a budget-charged deep copy (independent of the caller's value and
// of each other). Sorted order is what makes WHICH slot keeps the reference stable across
// runs — an unsorted map walk would make the live-reference slot nondeterministic.
func TestAudit002_TerminalWildcardSetSlotDeterminism(t *testing.T) {
	pj, err := PreParse(`{"c":{"n":0},"a":{"n":0},"b":{"n":0}}`) // insertion order NOT sorted
	if err != nil {
		t.Fatalf("PreParse: %v", err)
	}
	defer pj.Release()

	val := map[string]any{"m": 1}
	out, err := SetFromParsed(pj, "*", val)
	if err != nil {
		t.Fatalf("SetFromParsed(*): %v", err)
	}

	// Mutate the caller's value AFTER the Set: only the live-reference slot sees it.
	val["m"] = 99

	got, err := GetFromParsed(out, "a.m")
	if err != nil {
		t.Fatalf("GetFromParsed a.m: %v", err)
	}
	if fmt.Sprint(got) != "99" {
		t.Errorf("first sorted key 'a' must hold the caller's live reference, got %v, want 99", got)
	}
	for _, k := range []string{"b", "c"} {
		got, err := GetFromParsed(out, k+".m")
		if err != nil {
			t.Fatalf("GetFromParsed %s.m: %v", k, err)
		}
		if fmt.Sprint(got) != "1" {
			t.Errorf("later slot %q must hold an independent deep copy, got %v, want 1", k, got)
		}
	}

	// Slot independence at TREE level: the default-config getter above copies every read,
	// so returned-subtree mutations there cannot reach the tree (a vacuous check). With
	// CacheSharedResults the getter returns LIVE references — mutating the b subtree
	// writes through, and c must still hold its own distinct deep copy.
	pShared, err := New(Config{CacheSharedResults: true})
	if err != nil {
		t.Fatalf("New(shared): %v", err)
	}
	defer pShared.Close()
	pj2, err := pShared.PreParse(`{"c":{"n":0},"a":{"n":0},"b":{"n":0}}`)
	if err != nil {
		t.Fatalf("PreParse: %v", err)
	}
	defer pj2.Release()
	out2, err := pShared.SetFromParsed(pj2, "*", map[string]any{"m": 1})
	if err != nil {
		t.Fatalf("SetFromParsed(*): %v", err)
	}
	bLive, err := pShared.GetFromParsed(out2, "b")
	if err != nil {
		t.Fatalf("GetFromParsed b: %v", err)
	}
	bMap, ok := bLive.(map[string]any)
	if !ok {
		t.Fatalf("slot b = %T, want map[string]any", bLive)
	}
	bMap["m"] = 77 // live write-through to the tree's b slot
	gotC, err := pShared.GetFromParsed(out2, "c.m")
	if err != nil {
		t.Fatalf("GetFromParsed c.m: %v", err)
	}
	if fmt.Sprint(gotC) != "1" {
		t.Errorf("slots must be independent in the tree: mutating b changed c (%v)", gotC)
	}
}

// ============================================================================
// Walker / JSON-Pointer / delete fast-path boundary arms (white-box reachable
// arms that the public happy-path tables never hit)
// ============================================================================

// TestSet_WalkerAppendArms pins the [+] walker's dispatch and error arms: digit-key and
// extract intermediates, the splitPath failure, and the slice/wildcard/non-array rejections.
func TestSet_WalkerAppendArms(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	tests := []struct {
		name    string
		doc     string
		path    string
		value   any
		want    string
		wantErr string
	}{
		{"digitKeyIntermediate", `{"a":{"0":[1]}}`, "a.0[+]", 2, `{"a":{"0":[1,2]}}`, ""},
		{"extractIntermediate", `{"a":[1]}`, "{a}[+]", 2, `{"a":[1,2]}`, ""},
		{"extractIntermediateCreates", `{}`, "{a}[+]", 2, `{"a":[2]}`, ""},
		{"appendOnRootPath", `{"a":[1]}`, "[+]", 2, "", "append operation requires a parent path"},
		{"appendToNonArray", `{"a":42}`, "a[+]", 2, "", "cannot append to non-array type"},
		{"splitPathErrorSurfaces", `{}`, "a[+][0", 2, "", "missing closing ']'"},
		{"sliceIntermediateRejected", `{"a":[[1]]}`, "a[0:2][+]", 2, "", "array slice not supported as intermediate path segment"},
		{"wildcardIntermediateRejected", `{"a":[[1]]}`, "a[*][+]", 2, "", "unsupported segment type: wildcard"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := p.Set(tt.doc, tt.path, tt.value)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Set(%q) err = %v, want containing %q", tt.path, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Set(%q): %v", tt.path, err)
			}
			assertJSONEqual(t, tt.want, out)
		})
	}
}

// TestSet_WalkerNavigationArms pins navigateToArrayIndexWithNegative's arms as reached by
// the dot-notation walker: the digit-string map fallback, the scalar rejection, and the
// negative-index range errors.
func TestSet_WalkerNavigationArms(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	tests := []struct {
		name    string
		doc     string
		path    string
		value   any
		want    string
		wantErr string
	}{
		{"digitKeyMapNavigateAndSet", `{"a":{"0":{"b":1}}}`, "a[0].b", 2, `{"a":{"0":{"b":2}}}`, ""},
		{"scalarContainerRejected", `{"a":42}`, "a[0].b", 9, "", "cannot access array index 0 on type float64"},
		{"negativeIndexOutOfRange", `{"a":[1]}`, "a[-9].b", 9, "", "array index -9 (normalized -8) out of range for length 1"},
		{"mapDigitIndexWrite", `{"a":{"0":1}}`, "a[1]", 9, `{"a":{"0":1,"1":9}}`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := p.Set(tt.doc, tt.path, tt.value)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Set(%q) err = %v, want containing %q", tt.path, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Set(%q): %v", tt.path, err)
			}
			assertJSONEqual(t, tt.want, out)
		})
	}
}

// TestSet_NoCreateWalkerArms pins the CreatePaths=false arms of the walker's final-segment
// dispatch: index, negative-normalized slice bounds, and the scalar/non-array rejections.
func TestSet_NoCreateWalkerArms(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CreatePaths = false
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	tests := []struct {
		name    string
		doc     string
		path    string
		value   any
		want    string
		wantErr string
	}{
		{"indexSegmentWrites", `{"a":[1]}`, "a[0]", 9, `{"a":[9]}`, ""},
		{"negativeSliceStartNormalizes", `{"a":[1,2,3]}`, "a[-3:-1]", 9, `{"a":[9,9,3]}`, ""},
		{"negativeSliceStartClamps", `{"a":[1,2,3]}`, "a[-9:-1]", 9, `{"a":[9,9,3]}`, ""},
		{"propertyOnScalarRejected", `{"a":42}`, "a.b", 9, "", "cannot set property 'b' on type float64"},
		{"sliceOnNonArrayRejected", `{"a":{"k":1}}`, "a[0:2]", 9, "", "cannot perform slice operation on type map"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := p.Set(tt.doc, tt.path, tt.value)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Set(%q) err = %v, want containing %q", tt.path, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Set(%q): %v", tt.path, err)
			}
			assertJSONEqual(t, tt.want, out)
		})
	}
}

// TestSet_JSONPointerCreationArms pins the JSON Pointer Set arms the happy-path tables miss:
// the overflow token parse error, missing-intermediate refusal without CreatePaths, nested
// map creation, and negative-index range errors on both navigation and the final write.
func TestSet_JSONPointerCreationArms(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	noCreate := DefaultConfig()
	noCreate.CreatePaths = false

	tests := []struct {
		name    string
		doc     string
		path    string
		value   any
		cfg     *Config
		want    string
		wantErr string
	}{
		{"overflowTokenRejected", `{"a":1}`, "/a/99999999999999999999", 1, nil, "", "invalid array index"},
		{"missingIntermediateWithoutCreatePaths", `{}`, "/a/b", 5, &noCreate, "", "property 'a' not found"},
		{"createsNestedMap", `{"x":1}`, "/a/b", 5, nil, `{"a":{"b":5},"x":1}`, ""},
		{"negativeNavOutOfRange", `{"m":[[1]]}`, "/m/-5/0", 1, nil, "", "invalid array index for JSON Pointer: -5"},
		{"negativeFinalOutOfRange", `{"m":[1]}`, "/m/-5", 1, nil, "", "invalid array index: -5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out string
			var err error
			if tt.cfg != nil {
				out, err = p.Set(tt.doc, tt.path, tt.value, *tt.cfg)
			} else {
				out, err = p.Set(tt.doc, tt.path, tt.value)
			}
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Set(%q) err = %v, want containing %q", tt.path, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Set(%q): %v", tt.path, err)
			}
			assertJSONEqual(t, tt.want, out)
		})
	}

	// "/" is intercepted as a root replacement before the Pointer branch (Processor.Set's
	// prologue), so the guard inside the Pointer implementation is reachable only directly.
	t.Run("pointerRootGuardDirect", func(t *testing.T) {
		if err := p.setValueJSONPointerWithCreation(map[string]any{}, "/", 1, true); err == nil || !strings.Contains(err.Error(), "cannot set root value") {
			t.Errorf("pointer root err = %v, want %q", err, "cannot set root value")
		}
	})
}

// TestSetMultiple_BudgetExhausted pins the shared create-path budget: enough sub-ceiling
// extensions in one batch trip the aggregated allocation cap, the whole batch fails, and the
// document is returned unchanged (no partial application). Each path must stay under the
// per-extension MaxArrayElements ceiling (100000 by default — see arrayExtensionCeiling), so
// the aggregate budget is exercised with ELEVEN of them: 11 × 100000 > maxArrayCreateBudget.
func TestSetMultiple_BudgetExhausted(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	// Each path's extension reserves index+1 = 100000 elements (the last index allowed by
	// the per-extension ceiling); the eleventh reserve blows the batch budget
	// (maxArrayCreateBudget = MaxArrayIndex+1 = 1000001).
	props := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"}
	doc := `{"a":[1],"b":[1],"c":[1],"d":[1],"e":[1],"f":[1],"g":[1],"h":[1],"i":[1],"j":[1],"k":[1]}`
	vals := make(map[string]any, len(props))
	for _, prop := range props {
		vals[prop+"[99999]"] = 1
	}
	out, err := p.SetMultiple(doc, vals)
	if err == nil {
		t.Fatal("SetMultiple over-budget must error")
	}
	if !errors.Is(err, ErrSizeLimit) {
		t.Errorf("err = %v, want ErrSizeLimit in chain", err)
	}
	if !strings.Contains(err.Error(), "exceeds the operation budget") {
		t.Errorf("err = %v, want the budget wording", err)
	}
	assertJSONEqual(t, doc, out)
}

// TestSetMultiple_ExtensionCeiling pins the per-extension MaxArrayElements policy bound
// (arrayExtensionCeiling): a single path may no longer synthesize an array the input
// gate would refuse to read back — the former 1M-element single-shot allocation is
// rejected with ErrSizeLimit like the other extension bounds.
func TestSetMultiple_ExtensionCeiling(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	doc := `{"a":[1]}`
	out, err := p.SetMultiple(doc, map[string]any{"a[900000]": 1})
	if err == nil {
		t.Fatal("extension past Config.MaxArrayElements must error")
	}
	if !errors.Is(err, ErrSizeLimit) {
		t.Errorf("err = %v, want ErrSizeLimit in chain", err)
	}
	if !strings.Contains(err.Error(), "Config.MaxArrayElements") {
		t.Errorf("err = %v, want the ceiling wording", err)
	}
	assertJSONEqual(t, doc, out)

	// SLICE ROUTE: the slice twin's end flows through the same single checkpoint in
	// extendParentArrayContainer — 200000 is under the legacy hard cap (1e6) but over
	// the policy ceiling, so the rejection must come from the ceiling, not the hard bound.
	out2, err := p.Set(`{"a":[]}`, "a[0:200000]", []any{99}, Config{CreatePaths: true})
	if err == nil || !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("slice extension err = %v, want ErrSizeLimit ceiling rejection", err)
	}
	if !strings.Contains(err.Error(), "Config.MaxArrayElements") {
		t.Errorf("slice err = %v, want the ceiling wording", err)
	}
	assertJSONEqual(t, `{"a":[]}`, out2)

	// ROOT SHAPE CLASSIFICATION: an unsupported root extension keeps its historical
	// ErrOperationFailed class regardless of size (the ceiling checkpoint sits AFTER
	// the root guard by design).
	_, err = p.Set(`[1,2]`, "[5]", 99, Config{CreatePaths: true})
	if err == nil || errors.Is(err, ErrSizeLimit) {
		t.Errorf("root extension err = %v, want the root-guard error (not ErrSizeLimit)", err)
	}
}

// TestSet_ExtendAndAppendGuardArms pins the guard arms of the extend/append write-back
// helpers that standard routing cannot produce (a wildcard/slice segment in the parent
// slot, an out-of-range parent index) — the exact shapes a CustomPathParser could supply.
func TestSet_ExtendAndAppendGuardArms(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	budget := int64(1000)
	wildThenIndex := []internal.PathSegment{{Type: internal.WildcardSegment}, {Type: internal.ArrayIndexSegment, Index: 3}}
	indexThenNeg := []internal.PathSegment{{Type: internal.ArrayIndexSegment, Index: -9}, {Type: internal.ArrayIndexSegment, Index: 3}}
	sliceSeg := internal.PathSegment{Type: internal.ArraySliceSegment}

	t.Run("extend wildcard in map parent slot", func(t *testing.T) {
		err := p.extendArrayAndSetValue(map[string]any{"a": []any{1}}, wildThenIndex, 3, 1, &budget)
		if err == nil || !strings.Contains(err.Error(), "invalid segment type wildcard for map parent") {
			t.Errorf("err = %v, want the map-parent guard", err)
		}
	})
	t.Run("extend wildcard in array parent slot", func(t *testing.T) {
		err := p.extendArrayAndSetValue([]any{[]any{1}}, wildThenIndex, 3, 1, &budget)
		if err == nil || !strings.Contains(err.Error(), "invalid segment type wildcard for array parent") {
			t.Errorf("err = %v, want the array-parent guard", err)
		}
	})
	t.Run("extend nested array with out-of-range parent index", func(t *testing.T) {
		err := p.extendArrayAndSetValue([]any{[]any{1}}, indexThenNeg, 3, 1, &budget)
		if err == nil || !strings.Contains(err.Error(), "cannot extend nested array") {
			t.Errorf("err = %v, want the nested-range guard", err)
		}
	})
	t.Run("extend nested array happy path", func(t *testing.T) {
		root := []any{[]any{1}}
		segs := []internal.PathSegment{{Type: internal.ArrayIndexSegment, Index: 0}, {Type: internal.ArrayIndexSegment, Index: 3}}
		if err := p.extendArrayAndSetValue(root, segs, 3, 9, &budget); err != nil {
			t.Fatalf("extend nested: %v", err)
		}
		got := root[0].([]any)
		if len(got) != 4 || got[3] != 9 || got[1] != nil {
			t.Errorf("extended = %v, want [1 nil nil 9]", got)
		}
	})
	t.Run("extend bound rejects over-range length", func(t *testing.T) {
		segs := []internal.PathSegment{{Type: internal.PropertySegment, Key: "a"}, {Type: internal.ArrayIndexSegment, Index: 2}}
		err := p.extendParentArrayContainer(map[string]any{}, segs, internal.MaxArrayIndex+2, func([]any) {}, &budget)
		if !errors.Is(err, ErrSizeLimit) || !strings.Contains(err.Error(), "out of allowed range") {
			t.Errorf("err = %v, want the range bound", err)
		}
	})
	t.Run("extend without segments", func(t *testing.T) {
		err := p.extendParentArrayContainer(map[string]any{}, []internal.PathSegment{}, 5, func([]any) {}, &budget)
		if err == nil || !strings.Contains(err.Error(), "no segments provided") {
			t.Errorf("err = %v, want the no-segments guard", err)
		}
	})

	t.Run("append wildcard segment in map parent slot", func(t *testing.T) {
		err := p.appendAndSetParent(map[string]any{"a": []any{1}}, internal.PathSegment{Type: internal.WildcardSegment}, []any{1}, 2, nil)
		if err == nil || !strings.Contains(err.Error(), "invalid segment type wildcard for map parent in append operation") {
			t.Errorf("err = %v, want the append map-parent guard", err)
		}
	})
	t.Run("append slice segment in any-key map parent slot", func(t *testing.T) {
		err := p.appendAndSetParent(map[any]any{"a": []any{1}}, sliceSeg, []any{1}, 2, nil)
		if err == nil || !strings.Contains(err.Error(), "invalid segment type slice for map parent in append operation") {
			t.Errorf("err = %v, want the append any-map guard", err)
		}
	})
	t.Run("append out-of-range parent index", func(t *testing.T) {
		err := p.appendAndSetParent([]any{[]any{1}}, internal.PathSegment{Type: internal.ArrayIndexSegment, Index: -9}, []any{1}, 2, nil)
		if err == nil || !strings.Contains(err.Error(), "out of range") {
			t.Errorf("err = %v, want the parent-index range guard", err)
		}
	})
	t.Run("append into scalar parent", func(t *testing.T) {
		err := p.appendAndSetParent(42, internal.PathSegment{Type: internal.PropertySegment, Key: "a"}, []any{1}, 2, nil)
		if err == nil || !strings.Contains(err.Error(), "cannot update array in parent type int") {
			t.Errorf("err = %v, want the scalar-parent guard", err)
		}
	})
}

// TestDelete_FastPathArms pins the Delete router's classification and error arms: the
// precise-complex pre-check failing on a parse error, the property-broadcast rejection,
// and the JSON Pointer tokenizer overflow.
func TestDelete_FastPathArms(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	tests := []struct {
		name    string
		doc     string
		path    string
		want    string
		wantErr string
	}{
		{"parseFailSkipsPrecisePrecheck", `{"a":1}`, "a{b", `{"a":1}`, "missing closing brace"},
		{"unclosedBracketIsComplex", `{"a":1}`, "a[0", `{"a":1}`, "invalid path format"},
		{"propertyBroadcastOverArrayRejected", `{"a":[1,2]}`, "a.name", `{"a":[1,2]}`, "invalid array index: name"},
		{"pointerOverflowTokenRejected", `{"m":[1]}`, "/m/99999999999999999999", `{"m":[1]}`, "invalid array index"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := p.Delete(tt.doc, tt.path)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Delete(%q) err = %v, want containing %q", tt.path, err, tt.wantErr)
			}
			assertJSONEqual(t, tt.want, out)
		})
	}
}

// TestAudit004_LineGateDocumentFunnelDifferential pins the JSONL line gate's consistency
// contract: checkLineStructureLimits (the per-line gate) and the document funnel
// (Processor.Valid) must return the SAME accept/reject verdict for every
// (container shape, MaxObjectKeys, MaxArrayElements) combination — per-TYPE caps, not a
// unified min-of-caps bound. A divergence means streaming and non-streaming entry points
// disagree on what input the library accepts.
func TestAudit004_LineGateDocumentFunnelDifferential(t *testing.T) {
	shapes := []string{
		`{}`,
		`[]`,
		`{"a":1}`,
		`{"a":1,"b":2}`,
		`{"a":1,"b":2,"c":3}`,
		`[1]`,
		`[1,2]`,
		`[1,2,3,4,5]`,
		`[1,2,3,4,5,6]`,
		`{"a":[1,2],"b":{"c":3,"d":4}}`,
		`{"a":{"b":[1,2,3]}}`,
		`[[[1,2],[3]]]`,
		`{"k":[1,2,3,4],"j":[1,2,3,4,5,6]}`,
		`"scalar string, with comma"`,
		`42`,
		`{"a":",,,","b":[[1],[2],[3]]}`,
	}
	caps := [][2]int{{100000, 100000}, {2, 100000}, {100000, 2}, {3, 5}, {2, 2}, {1, 1}}

	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	mismatches := 0
	for _, shape := range shapes {
		for _, c := range caps {
			cfg := Config{MaxObjectKeys: c[0], MaxArrayElements: c[1]}
			docValid, _ := p.Valid(shape, cfg)
			lineErr := checkLineStructureLimits([]byte(shape), DefaultMaxNestingDepth, c[0], c[1])
			if docValid != (lineErr == nil) {
				mismatches++
				t.Errorf("MISMATCH shape=%s caps=%v: document Valid=%v, line gate=%v (%v)",
					shape, c, docValid, lineErr == nil, lineErr)
			}
		}
	}
	if mismatches > 0 {
		t.Fatalf("differential failed: %d shapes × %d cap pairs, %d mismatches", len(shapes), len(caps), mismatches)
	}
}

// TestAudit004_LineGateDepthDifferential pins the depth arm of the line gate against the
// document funnel's depth verdict under a tightened per-call nesting cap.
func TestAudit004_LineGateDepthDifferential(t *testing.T) {
	deep := strings.Repeat(`{"a":`, 30) + "1" + strings.Repeat(`}`, 30)
	shallower := strings.Repeat(`{"a":`, 20) + "1" + strings.Repeat(`}`, 20)
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, shape := range []string{deep, shallower} {
		docValid, _ := p.Valid(shape, Config{MaxNestingDepthSecurity: 25})
		lineErr := checkLineStructureLimits([]byte(shape), 25, DefaultMaxObjectKeys, DefaultMaxArrayElements)
		if docValid != (lineErr == nil) {
			t.Errorf("depth mismatch shape(len=%d): document=%v line=%v (%v)",
				len(shape), docValid, lineErr == nil, lineErr)
		}
	}
}

// TestAudit004_SetMultipleCallerIsolation pins the batch-isolation deep copy: a
// caller-owned container planted by one update is never mutated by a later update in
// the same batch, and identically-planted values stay independent in the result
// (the former store-by-reference design let "a" + "a.cc" write into the caller's map
// and alias one planted object across paths in the returned document).
func TestAudit004_SetMultipleCallerIsolation(t *testing.T) {
	caller := map[string]any{"b": 1}
	out, err := SetMultiple(`{"z":0}`, map[string]any{"a": caller, "a.cc": 999})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if caller["cc"] != nil {
		t.Errorf("caller map mutated by the batch: %v", caller)
	}
	if !strings.Contains(out, `"cc":999`) {
		t.Errorf("output missing the planted update: %s", out)
	}

	shared := map[string]any{"v": 1}
	out2, err := SetMultiple(`{}`, map[string]any{"p1": shared, "p2": shared, "p1.mut": 42})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if strings.Contains(out2, `"p2":{"mut":42`) {
		t.Errorf("p2 aliased with p1's navigation write: %s", out2)
	}
	if shared["mut"] != nil {
		t.Errorf("caller's shared map mutated: %v", shared)
	}
}

// TestSet_AppendChargesBudget pins the [+] append's budget charge semantics: a []any
// append copies caller-owned elements (no amplification), so it charges the create-path
// budget with fanOutSlotCopy's estimate-based copy convention (EstimateValueBytes/64+1),
// NOT raw len(v) — a raw charge failed a single legal Set("a[+]", millionSlice) that the
// property-plant route accepted, and double-charged the SetMultiple route. The charge is
// still loud: a tiny budget with a real copy trips it (exercised via appendAndSetParent
// directly), and normal appends stay legal at package level.
func TestSet_AppendChargesBudget(t *testing.T) {
	proc, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Close()

	// Unit arm: estimate-based charge exceeds a deliberately tiny budget.
	budget := int64(10)
	small := make([]any, 100)
	for i := range small {
		small[i] = i
	}
	err = proc.appendAndSetParent(map[string]any{"a": []any{}}, gapSeg("a"), []any{}, small, &budget)
	if err == nil {
		t.Fatal("append must charge the budget (estimate of 100 elements exceeds budget 10)")
	}
	if !strings.Contains(err.Error(), "aggregated create-path allocation exceeds the operation budget") {
		t.Fatalf("want the budget error text, got: %v", err)
	}

	// Package arm: a million-element legal append succeeds (the raw-len(v) charge of the
	// first draft failed exactly this shape with ErrSizeLimit while the property-plant
	// route accepted the same value).
	million := make([]any, maxArrayCreateBudget)
	for i := range million {
		million[i] = i
	}
	if _, err := Set(`{"a":[]}`, "a[+]", million); err != nil {
		t.Fatalf("within-budget append must succeed: %v", err)
	}
}
