package json

import (
	"encoding/json"
	"errors"
	"fmt"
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
		{"escaped tilde", `{"m~n":42}`, "/m~0n", float64(42)},
		{"escaped slash", `{"a/b":"val"}`, "/a~1b", "val"},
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

// --- JSON Pointer with array extension ---

func TestSetJSONPointerArrayExtension(t *testing.T) {
	cfg := Config{CreatePaths: true}
	_, err := Set(`{"arr":[1,2]}`, "/arr/5", "x", cfg)
	if err == nil {
		t.Fatal("expected error: arrays cannot be extended via JSON Pointer")
	}
	if !strings.Contains(err.Error(), "cannot extend array via JSON Pointer") {
		t.Errorf("unexpected error: %v", err)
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
	t.Run("delete negative index removes last element", func(t *testing.T) {
		result, err := Delete(`{"items":[1,2,3]}`, "items[-1]")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertJSONEqual(t, `{"items":[1,2]}`, result)
	})
	t.Run("set negative index sets last element", func(t *testing.T) {
		result, err := Set(`{"items":[1,2,3]}`, "items[-1]", 99)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertJSONEqual(t, `{"items":[1,2,99]}`, result)
	})
}

// --- Array slice operations [start:end:step] ---

func TestArraySliceGet(t *testing.T) {
	tests := []struct {
		name    string
		json    string
		path    string
		wantLen int
	}{
		{"basic slice", `{"items":[0,1,2,3,4]}`, "items[1:3]", 2},
		{"slice with step", `{"items":[0,1,2,3,4]}`, "items[::2]", 3},
		{"reversed slice", `{"items":[1,2,3]}`, "items[::-1]", 3},
		{"slice from end", `{"items":[10,20,30,40,50]}`, "items[3:]", 2},
		{"slice to end", `{"items":[10,20,30,40,50]}`, "items[:2]", 2},
		{"negative start", `{"items":[10,20,30,40,50]}`, "items[-2:]", 2},
		{"negative end", `{"a":[1,2,3,4,5]}`, "a[:-1]", 4},
		{"negative start and end", `{"a":[1,2,3,4,5]}`, "a[-3:-1]", 2},
		{"single element slice", `{"items":[10,20,30]}`, "items[1:2]", 1},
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
			if len(arr) != tt.wantLen {
				t.Errorf("result length = %d, want %d", len(arr), tt.wantLen)
			}
		})
	}
}

func TestArraySliceSet(t *testing.T) {
	tests := []struct {
		name     string
		json     string
		path     string
		value    any
		wantJSON string
	}{
		{"set slice range", `{"items":[1,2,3,4,5]}`, "items[1:3]", 99, `{"items":[1,99,99,4,5]}`},
		{"set slice with step", `{"items":[1,2,3,4,5]}`, "items[::2]", 0, `{"items":[0,2,0,4,0]}`},
		{"set array slice via path", `{"a":[1,2,3,4,5]}`, "a[1:3]", 0, `{"a":[1,0,0,4,5]}`},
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

// --- Array element delete ---

func TestDeleteArrayElement(t *testing.T) {
	tests := []struct {
		name     string
		json     string
		path     string
		wantJSON string
	}{
		{"delete middle", `{"a":[1,2,3]}`, "a[1]", `{"a":[1,3]}`},
		{"delete first", `{"a":[10,20,30]}`, "a[0]", `{"a":[20,30]}`},
		{"delete last", `{"a":[10,20,30]}`, "a[2]", `{"a":[10,20]}`},
		{"delete negative index", `{"a":[10,20,30]}`, "a[-1]", `{"a":[10,20]}`},
		{"delete nested array element", `{"x":{"b":[4,5,6]}}`, "x.b[1]", `{"x":{"b":[4,6]}}`},
		{"delete from nested array", `{"users":[{"name":"a"},{"name":"b"}]}`, "users[0]", `{"users":[{"name":"b"}]}`},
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

// --- Array index set ---

func TestSetArrayIndex(t *testing.T) {
	tests := []struct {
		name     string
		json     string
		path     string
		value    any
		wantJSON string
	}{
		{"overwrite index", `{"a":[1,2,3]}`, "a[1]", 99, `{"a":[1,99,3]}`},
		{"overwrite first", `{"a":[10,20]}`, "a[0]", 0, `{"a":[0,20]}`},
		{"overwrite nested", `{"x":{"b":[4,5,6]}}`, "x.b[2]", 7, `{"x":{"b":[4,5,7]}}`},
		{"negative index", `{"a":[10,20,30]}`, "a[-1]", 99, `{"a":[10,20,99]}`},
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

// --- Array extension (CreatePaths) ---

func TestSetArrayExtension(t *testing.T) {
	cfg := Config{CreatePaths: true}

	t.Run("extend array beyond bounds", func(t *testing.T) {
		result, err := Set(`{"a":[1,2]}`, "a[5]", "x", cfg)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		m := mustParseMap(t, result)
		arr, ok := m["a"].([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", m["a"])
		}
		if len(arr) != 6 {
			t.Errorf("array length = %d, want 6", len(arr))
		}
		if arr[5] != "x" {
			t.Errorf("arr[5] = %v, want 'x'", arr[5])
		}
	})

	t.Run("extend various ways", func(t *testing.T) {
		tests := []struct {
			name  string
			json  string
			path  string
			value any
		}{
			{"extend by one", `{"items":[1,2]}`, "items[3]", "new"},
			{"extend empty array", `{"items":[]}`, "items[2]", "x"},
			{"create nested path", `{}`, "a.b.c", "deep"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				_, err := Set(tt.json, tt.path, tt.value, cfg)
				if err != nil {
					t.Errorf("Set() with CreatePaths error: %v", err)
				}
			})
		}
	})

	t.Run("SetCreate extends array", func(t *testing.T) {
		result, err := SetCreate(`{"a":[1,2]}`, "a[5]", "x")
		if err != nil {
			t.Fatalf("SetCreate() error: %v", err)
		}
		m := mustParseMap(t, result)
		arr, ok := m["a"].([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", m["a"])
		}
		if len(arr) != 6 {
			t.Errorf("array length = %d, want 6", len(arr))
		}
	})
}

// --- Extraction operations ---

func TestExtractGet(t *testing.T) {
	t.Run("single field extraction", func(t *testing.T) {
		json := `{"items":[{"x":1,"y":2},{"x":3,"y":4}]}`
		result, err := Get(json, "items.{x}")
		if err != nil {
			t.Fatalf("Get extraction error: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("result is not []any, got %T", result)
		}
		if len(arr) != 2 {
			t.Errorf("extraction result length = %d, want 2", len(arr))
		}
	})

	t.Run("multi-field extraction", func(t *testing.T) {
		result, err := Get(
			`[{"name":"A","age":1,"x":9},{"name":"B","age":2,"x":8}]`,
			"{name,age}",
		)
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
	})

	t.Run("extract then index", func(t *testing.T) {
		result, err := Get(
			`{"items":[{"vals":[1,2]},{"vals":[3,4]}]}`,
			"items{vals}[0]",
		)
		if err != nil {
			t.Fatalf("Get() error: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", result)
		}
		if len(arr) != 2 {
			t.Fatalf("length = %d, want 2", len(arr))
		}
	})

	t.Run("extract then slice", func(t *testing.T) {
		result, err := Get(
			`{"items":[{"tags":["a","b","c"]},{"tags":["d","e","f"]}]}`,
			"items{tags}[0:2]",
		)
		if err != nil {
			t.Fatalf("Get() error: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", result)
		}
		if len(arr) != 2 {
			t.Fatalf("length = %d, want 2", len(arr))
		}
	})

	t.Run("post-extraction array access", func(t *testing.T) {
		result, err := Get(
			`[{"tags":["a","b","c"]},{"tags":["d","e"]}]`,
			"{tags}[0]",
		)
		if err != nil {
			t.Fatalf("Get() error: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", result)
		}
		if len(arr) < 1 {
			t.Fatalf("expected at least 1 result")
		}
	})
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

func TestExtractSet(t *testing.T) {
	tests := []struct {
		name     string
		json     string
		path     string
		value    any
		wantJSON string
	}{
		{"set extracted field in root array", `[{"k":"a"},{"k":"b"}]`, "{k}", "REPLACED", `[{"k":"REPLACED"},{"k":"REPLACED"}]`},
		{"set nested extracted field", `{"items":[{"name":"a"},{"name":"b"}]}`, "items{name}", "x", `{"items":[{"name":"x"},{"name":"x"}]}`},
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

	t.Run("set with extraction navigation and CreatePaths", func(t *testing.T) {
		cfg := Config{CreatePaths: true}
		result, err := Set(`{"items":[{"name":"a"},{"name":"b"}]}`, "items{name}", "x", cfg)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		m := mustParseMap(t, result)
		arr, ok := m["items"].([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", m["items"])
		}
		for i, item := range arr {
			obj, ok := item.(map[string]any)
			if !ok {
				t.Fatalf("items[%d] is not map", i)
			}
			if obj["name"] != "x" {
				t.Errorf("items[%d][name] = %v, want 'x'", i, obj["name"])
			}
		}
	})

	t.Run("set flat extraction", func(t *testing.T) {
		result, err := Set(`[{"tags":["a"]},{"tags":["b"]}]`, "{flat:tags}", "c")
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		var parsed any
		if err := Unmarshal([]byte(result), &parsed); err != nil {
			t.Fatalf("Unmarshal() error: %v", err)
		}
		arr, ok := parsed.([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", parsed)
		}
		if len(arr) != 2 {
			t.Fatalf("expected 2 elements, got %d", len(arr))
		}
	})
}

// --- Dot notation navigation ---

func TestNavigateDotNotation(t *testing.T) {
	tests := []struct {
		name    string
		json    string
		path    string
		wantKey string
		wantOk  bool
	}{
		{"simple property", `{"a":{"b":1}}`, "a.b", "1", true},
		{"array in path", `{"x":[10,20]}`, "x[0]", "10", true},
		{"nested array", `{"a":{"b":[1,2,3]}}`, "a.b[2]", "3", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Get(tt.json, tt.path)
			if (err != nil) == tt.wantOk {
				if !tt.wantOk {
					return
				}
				t.Fatalf("Get() error = %v", err)
			}
			if tt.wantOk && result == nil {
				t.Errorf("Get() = nil, want non-nil")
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

func TestSetMultipleAndCreate(t *testing.T) {
	t.Run("SetMultiple complex path", func(t *testing.T) {
		result, err := SetMultiple(`{"a":{"b":1}}`, map[string]any{"a.b": 42})
		if err != nil {
			t.Fatalf("SetMultiple() error: %v", err)
		}
		assertJSONEqual(t, `{"a":{"b":42}}`, result)
	})

	t.Run("SetMultipleCreate", func(t *testing.T) {
		result, err := SetMultipleCreate(`{}`, map[string]any{
			"a.b": 1,
			"a.c": 2,
		})
		if err != nil {
			t.Fatalf("SetMultipleCreate() error: %v", err)
		}
		m := mustParseMap(t, result)
		a, ok := m["a"].(map[string]any)
		if !ok {
			t.Fatalf("expected a to be map, got %T", m["a"])
		}
		if a["b"] != float64(1) || a["c"] != float64(2) {
			t.Errorf("unexpected result: %v", m)
		}
	})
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
		{name: "create 3-level path", jsonStr: `{}`, path: "a.b.c", value: 42, wantJSON: `{"a":{"b":{"c":42}}}`},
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
		if result := GetTyped[int](`{"a":1}`, "missing_key", 99); result != 99 {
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

func TestStructAccess(t *testing.T) {
	type Person struct {
		Name string `json:"name"`
		Age  int    `json:"age"`
	}
	p, _ := New()
	defer p.Close()

	encoded, err := p.Marshal(Person{Name: "Alice", Age: 30})
	if err != nil {
		t.Fatalf("Marshal error: %v", err)
	}
	result, err := p.Get(string(encoded), "name")
	if err != nil {
		t.Fatalf("Get error: %v", err)
	}
	if result != "Alice" {
		t.Errorf("Get name = %v, want Alice", result)
	}
}

// --- Distributed array operations ---

// --- Error cases ---

func TestOperationErrors(t *testing.T) {
	t.Run("Set errors", func(t *testing.T) {
		tests := []struct {
			name, json, path string
			value            any
			wantErr          bool
		}{
			{"invalid json", `{invalid}`, "a", 1, true},
			{"empty path replaces root (GEN-001)", `{"a":1}`, "", 1, false},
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
			err := checkNestingDepth([]byte(tt.data), tt.maxDepth)
			if (err != nil) != tt.wantErr {
				t.Errorf("checkNestingDepth() error = %v, wantErr %v", err, tt.wantErr)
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
// assertJSONEqual moved to test_helpers_test.go in the FIX-001 consolidation
// (shared with encoding_test.go).

// ============================================================================
// Coverage tests for internal operation functions
// Exercise code paths through the public API (Get, Set, Delete, etc.)
// ============================================================================

// --- handleArraySlice: triggered by Get with slice syntax ---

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

// --- assignValueToSlice: triggered by Set with slice syntax ---

func TestOperationAssignValueToSlice(t *testing.T) {
	tests := []struct {
		name     string
		json     string
		path     string
		value    any
		wantJSON string
	}{
		{
			"assign to slice with step",
			`{"a":[0,1,2,3,4,5]}`,
			"a[0:6:2]",
			99,
			`{"a":[99,1,99,3,99,5]}`,
		},
		{
			"assign to slice range partial",
			`{"a":[10,20,30,40,50]}`,
			"a[2:4]",
			0,
			`{"a":[10,20,0,0,50]}`,
		},
		{
			"assign to single element slice",
			`{"a":[1,2,3]}`,
			"a[1:2]",
			42,
			`{"a":[1,42,3]}`,
		},
		{
			"assign object to slice",
			`{"items":[{"v":1},{"v":2},{"v":3}]}`,
			"items[0:2]",
			map[string]any{"v": 99},
			`{"items":[{"v":99},{"v":99},{"v":3}]}`,
		},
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
		{
			"delete from 2D array",
			`{"matrix":[[1,2],[3,4],[5,6]]}`,
			"matrix[1]",
			`{"matrix":[[1,2],[5,6]]}`,
		},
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

// --- Delete from a nested position inside an array element ---

func TestOperationDeleteComplexArrayNavigation(t *testing.T) {
	t.Run("delete from array element with negative index", func(t *testing.T) {
		json := `{"items":[{"a":1},{"a":2},{"a":3}]}`
		result, err := Delete(json, "items[-1]")
		if err != nil {
			t.Fatalf("Delete() error: %v", err)
		}
		assertJSONEqual(t, `{"items":[{"a":1},{"a":2}]}`, result)
	})

	t.Run("delete first element from array", func(t *testing.T) {
		json := `{"items":[{"a":1},{"a":2},{"a":3}]}`
		result, err := Delete(json, "items[0]")
		if err != nil {
			t.Fatalf("Delete() error: %v", err)
		}
		assertJSONEqual(t, `{"items":[{"a":2},{"a":3}]}`, result)
	})

	t.Run("delete last element from array", func(t *testing.T) {
		json := `{"items":[{"a":1},{"a":2},{"a":3}]}`
		result, err := Delete(json, "items[2]")
		if err != nil {
			t.Fatalf("Delete() error: %v", err)
		}
		assertJSONEqual(t, `{"items":[{"a":1},{"a":2}]}`, result)
	})
}

// --- getValueWithDistributedOperation, extractIndividualArrays,
//     applySingleArrayOperation, applySingleArraySlice ---

func TestOperationDistributedGet(t *testing.T) {
	t.Run("extract field then get index from results array", func(t *testing.T) {
		// items.{tags}[0] extracts tags from each item -> [[a,b,c],[d,e,f]]
		// then [0] takes the first element of that results array -> [a,b,c]
		json := `{"items":[{"tags":["a","b","c"]},{"tags":["d","e","f"]}]}`
		result, err := Get(json, "items.{tags}[0]")
		if err != nil {
			t.Fatalf("Get() error: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", result)
		}
		if len(arr) != 3 {
			t.Fatalf("expected 3 elements (first extracted array), got %d", len(arr))
		}
		if arr[0] != "a" || arr[1] != "b" || arr[2] != "c" {
			t.Errorf("expected [a b c], got %v", arr)
		}
	})

	t.Run("extract field then slice results array", func(t *testing.T) {
		// items.{tags}[0:2] extracts tags from each -> returns first 2 result arrays
		json := `{"items":[{"tags":[10,20,30,40]},{"tags":[50,60,70,80]}]}`
		result, err := Get(json, "items.{tags}[0:2]")
		if err != nil {
			t.Fatalf("Get() error: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", result)
		}
		if len(arr) != 2 {
			t.Fatalf("expected 2 result arrays, got %d", len(arr))
		}
	})

	t.Run("extract with pre-navigation", func(t *testing.T) {
		// nested.list.{vals}[1] -> extracts vals -> [[100,200],[300,400]] -> [1] -> [300,400]
		json := `{"nested":{"list":[{"vals":[100,200]},{"vals":[300,400]}]}}`
		result, err := Get(json, "nested.list.{vals}[1]")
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
		if arr[0] != float64(300) || arr[1] != float64(400) {
			t.Errorf("expected [300 400], got %v", arr)
		}
	})
}

// --- handlePostExtractionArrayAccess: array of arrays after extraction ---

func TestOperationPostExtractionArrayAccess(t *testing.T) {
	t.Run("extract array fields then index result", func(t *testing.T) {
		// {data}[0] extracts data -> [[1,2,3],[4,5,6]], then [0] takes first -> [1,2,3]
		json := `[{"data":[1,2,3]},{"data":[4,5,6]}]`
		result, err := Get(json, "{data}[0]")
		if err != nil {
			t.Fatalf("Get() error: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", result)
		}
		if len(arr) != 3 {
			t.Fatalf("expected 3 elements (first extracted array), got %d", len(arr))
		}
		if arr[0] != float64(1) {
			t.Errorf("expected first element to be 1, got %v", arr[0])
		}
	})

	t.Run("extract then slice on root array", func(t *testing.T) {
		// {nums}[1:3] extracts nums -> [[10,20,30,40],[50,60,70,80]], [1:3] takes slice
		json := `[{"nums":[10,20,30,40]},{"nums":[50,60,70,80]}]`
		result, err := Get(json, "{nums}[1:3]")
		if err != nil {
			t.Fatalf("Get() error: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", result)
		}
		// Slice [1:3] of the 2-element extracted results -> 1 element (the second)
		if len(arr) < 1 {
			t.Fatalf("expected at least 1 result, got %d", len(arr))
		}
	})
}

// --- setValueForArrayIndex, setValueForArraySlice with extension ---

func TestOperationSetArrayIndexExtension(t *testing.T) {
	cfg := Config{CreatePaths: true}

	t.Run("extend array by multiple positions", func(t *testing.T) {
		result, err := Set(`{"arr":[1]}`, "arr[4]", "new", cfg)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		m := mustParseMap(t, result)
		arr := m["arr"].([]any)
		if len(arr) != 5 {
			t.Fatalf("expected length 5, got %d", len(arr))
		}
		if arr[0] != float64(1) {
			t.Errorf("arr[0] = %v, want 1", arr[0])
		}
		if arr[4] != "new" {
			t.Errorf("arr[4] = %v, want 'new'", arr[4])
		}
		// Intermediate positions should be nil
		if arr[1] != nil || arr[2] != nil || arr[3] != nil {
			t.Errorf("intermediate positions should be nil: %v", arr)
		}
	})

	t.Run("extend array in nested object", func(t *testing.T) {
		result, err := Set(`{"data":{"list":[]}}`, "data.list[2]", "x", cfg)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		m := mustParseMap(t, result)
		data := m["data"].(map[string]any)
		arr := data["list"].([]any)
		if len(arr) != 3 {
			t.Fatalf("expected length 3, got %d", len(arr))
		}
		if arr[2] != "x" {
			t.Errorf("arr[2] = %v, want 'x'", arr[2])
		}
	})

	t.Run("set slice with extension via CreatePaths", func(t *testing.T) {
		result, err := Set(`{"arr":[1,2]}`, "arr[3:5]", 99, cfg)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		// The slice extends with a nil filler at index 2, then writes 99 at 3 and 4.
		assertJSONEqual(t, `{"arr":[1,2,null,99,99]}`, result)
	})
}

// --- handleArrayExtensionAndSet, handleArrayIndexExtension ---

func TestOperationArrayExtensionAndSet(t *testing.T) {
	t.Run("SetCreate extends array and sets value", func(t *testing.T) {
		result, err := SetCreate(`{"items":[1,2,3]}`, "items[7]", "extended")
		if err != nil {
			t.Fatalf("SetCreate() error: %v", err)
		}
		m := mustParseMap(t, result)
		arr := m["items"].([]any)
		if len(arr) != 8 {
			t.Fatalf("expected length 8, got %d", len(arr))
		}
		if arr[7] != "extended" {
			t.Errorf("arr[7] = %v, want 'extended'", arr[7])
		}
	})

	t.Run("SetCreate on nested array path", func(t *testing.T) {
		result, err := SetCreate(`{"outer":{"inner":[]}}`, "outer.inner[2]", "val")
		if err != nil {
			t.Fatalf("SetCreate() error: %v", err)
		}
		m := mustParseMap(t, result)
		outer := m["outer"].(map[string]any)
		arr := outer["inner"].([]any)
		if len(arr) != 3 {
			t.Fatalf("expected length 3, got %d", len(arr))
		}
		if arr[2] != "val" {
			t.Errorf("arr[2] = %v, want 'val'", arr[2])
		}
	})
}

// --- setValueJSONPointer, replaceArrayInJSONPointerParent ---

func TestOperationSetJSONPointerComplex(t *testing.T) {
	t.Run("set via JSON pointer creates intermediate path", func(t *testing.T) {
		cfg := Config{CreatePaths: true}
		result, err := Set(`{}`, "/a/b/c/d", "deep_value", cfg)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		assertJSONEqual(t, `{"a":{"b":{"c":{"d":"deep_value"}}}}`, result)
	})

	t.Run("set via JSON pointer with array index", func(t *testing.T) {
		cfg := Config{CreatePaths: true}
		result, err := Set(`{"arr":[1,2,3]}`, "/arr/1", 99, cfg)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		assertJSONEqual(t, `{"arr":[1,99,3]}`, result)
	})

	t.Run("set via JSON pointer creates nested arrays", func(t *testing.T) {
		cfg := Config{CreatePaths: true}
		_, err := Set(`{}`, "/data/0/name", "first", cfg)
		if err == nil {
			t.Fatal("expected error: JSON Pointer cannot create array intermediates")
		}
		if !strings.Contains(err.Error(), "cannot extend array via JSON Pointer") {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("set via JSON pointer extends existing array", func(t *testing.T) {
		cfg := Config{CreatePaths: true}
		_, err := Set(`{"items":["a","b"]}`, "/items/4", "e", cfg)
		if err == nil {
			t.Fatal("expected error: arrays cannot be extended via JSON Pointer")
		}
		if !strings.Contains(err.Error(), "cannot extend array via JSON Pointer") {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("set via JSON pointer with special characters", func(t *testing.T) {
		cfg := Config{CreatePaths: true}
		result, err := Set(`{}`, "/path~1to~0value", "x", cfg)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		m := mustParseMap(t, result)
		if m["path/to~value"] != "x" {
			t.Errorf("expected path/to~value=x, got %v", m["path/to~value"])
		}
	})
}

// --- setValueForExtract, setValueForArrayExtract, setValueForArrayExtractFlat ---

func TestOperationSetForExtract(t *testing.T) {
	t.Run("set extracted field on root array", func(t *testing.T) {
		json := `[{"name":"a","extra":1},{"name":"b","extra":2}]`
		result, err := Set(json, "{name}", "REPLACED")
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		assertJSONEqual(t, `[{"name":"REPLACED","extra":1},{"name":"REPLACED","extra":2}]`, result)
	})

	t.Run("set extracted field on nested array", func(t *testing.T) {
		json := `{"items":[{"x":1,"y":2},{"x":3,"y":4}]}`
		result, err := Set(json, "items.{x}", 99)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		assertJSONEqual(t, `{"items":[{"x":99,"y":2},{"x":99,"y":4}]}`, result)
	})

	t.Run("set on single object extraction", func(t *testing.T) {
		json := `{"obj":{"field":"old"}}`
		result, err := Set(json, "obj.{field}", "new")
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		assertJSONEqual(t, `{"obj":{"field":"new"}}`, result)
	})
}

func TestOperationSetArrayExtract(t *testing.T) {
	t.Run("set field on array elements including non-maps", func(t *testing.T) {
		json := `[1,"hello",{"k":"v"}]`
		result, err := Set(json, "{k}", "new_val")
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		arr := mustParseArray(t, result)
		// Non-map elements get wrapped
		if len(arr) != 3 {
			t.Fatalf("expected 3 elements, got %d", len(arr))
		}
	})

	t.Run("set extracted field with create paths", func(t *testing.T) {
		cfg := Config{CreatePaths: true}
		json := `{"items":[{"name":"a"},{"name":"b"}]}`
		result, err := Set(json, "items.{name}", "x", cfg)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		assertJSONEqual(t, `{"items":[{"name":"x"},{"name":"x"}]}`, result)
	})
}

// TestOperationSetArrayExtractFlat pins the {flat:field} Set contract on root
// arrays: the whole value is written to the named field of EVERY element —
// an array value replaces the field wholesale (not element-wise), a scalar
// replaces it directly, and a missing field is created (CreatePaths default).
// These behaviors were previously logged but never asserted (FIX-001).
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

// --- setValueForArraySlice: set with slice parameters including negatives ---

func TestOperationSetArraySliceNegative(t *testing.T) {
	t.Run("set slice with negative indices", func(t *testing.T) {
		result, err := Set(`{"a":[10,20,30,40,50]}`, "a[-3:-1]", 0)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		assertJSONEqual(t, `{"a":[10,20,0,0,50]}`, result)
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

	t.Run("set with complex path triggers recursive processor", func(t *testing.T) {
		result, err := Set(`{"items":[{"name":"a"},{"name":"b"}]}`, "items.{name}", "x")
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		assertJSONEqual(t, `{"items":[{"name":"x"},{"name":"x"}]}`, result)
	})

	t.Run("set root replaces document", func(t *testing.T) {
		// GEN-001: empty and dot paths replace the whole document.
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

// --- navigateToExtraction for set operations ---

func TestOperationNavigateToExtraction(t *testing.T) {
	t.Run("set with extraction navigation on single object", func(t *testing.T) {
		json := `{"wrapper":{"field":"old"}}`
		result, err := Set(json, "wrapper.{field}", "new")
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		assertJSONEqual(t, `{"wrapper":{"field":"new"}}`, result)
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
	t.Run("delete from non-array index", func(t *testing.T) {
		_, err := Delete(`{"a":"not_array"}`, "a[0]")
		if err == nil {
			t.Error("expected error for array index on non-array")
		}
	})

	t.Run("set on non-object property", func(t *testing.T) {
		_, err := Set(`{"a":42}`, "a.b", "val")
		if err == nil {
			t.Error("expected error for property on non-object")
		}
	})

	t.Run("set array index on non-array", func(t *testing.T) {
		_, err := Set(`{"a":"string"}`, "a[0]", "val")
		if err == nil {
			t.Error("expected error for array index on non-array")
		}
	})

	t.Run("get from out-of-bounds index returns ErrPathNotFound", func(t *testing.T) {
		// GEN-001 P0-4: out-of-bounds is a missing path (errors.go contract),
		// not a silent nil indistinguishable from a legitimate JSON null.
		result, err := Get(`{"a":[1,2]}`, "a[10]")
		if !errors.Is(err, ErrPathNotFound) {
			t.Errorf("err = %v, want ErrPathNotFound", err)
		}
		if result != nil {
			t.Errorf("expected nil result for out-of-bounds, got %v", result)
		}
	})

	t.Run("delete extraction on non-array non-object", func(t *testing.T) {
		_, err := Delete(`{"a":42}`, "a.{field}")
		if err == nil {
			t.Error("expected error for extraction on primitive")
		}
	})
}

// --- setValueForArraySlice edge cases ---

func TestOperationSetSliceEdgeCases(t *testing.T) {
	t.Run("set full array slice", func(t *testing.T) {
		result, err := Set(`{"a":[1,2,3]}`, "a[:]", 0)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		assertJSONEqual(t, `{"a":[0,0,0]}`, result)
	})

	t.Run("set slice with step 3", func(t *testing.T) {
		result, err := Set(`{"a":[0,1,2,3,4,5,6,7,8,9]}`, "a[::3]", -1)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		assertJSONEqual(t, `{"a":[-1,1,2,-1,4,5,-1,7,8,-1]}`, result)
	})

	t.Run("set slice from beginning", func(t *testing.T) {
		result, err := Set(`{"a":[10,20,30,40]}`, "a[:2]", 0)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		assertJSONEqual(t, `{"a":[0,0,30,40]}`, result)
	})

	t.Run("set slice to end", func(t *testing.T) {
		result, err := Set(`{"a":[10,20,30,40]}`, "a[2:]", 0)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		assertJSONEqual(t, `{"a":[10,20,0,0]}`, result)
	})
}

// --- Delete with complex extract + array combinations ---

func TestOperationDeleteExtractArrayCombo(t *testing.T) {
	t.Run("delete after extraction from array elements", func(t *testing.T) {
		json := `{"items":[{"meta":{"a":1,"b":2}},{"meta":{"a":3,"b":4}}]}`
		result, err := Delete(json, "items.{meta}.a")
		if err != nil {
			t.Fatalf("Delete() error: %v", err)
		}
		assertJSONEqual(t, `{"items":[{"meta":{"b":2}},{"meta":{"b":4}}]}`, result)
	})

	t.Run("delete extracted field from array", func(t *testing.T) {
		json := `[{"x":1,"y":2},{"x":3,"y":4}]`
		result, err := Delete(json, "{x}")
		if err != nil {
			t.Fatalf("Delete() error: %v", err)
		}
		assertJSONEqual(t, `[{"y":2},{"y":4}]`, result)
	})
}

// --- handleArraySlice via Get on root array ---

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
		if len(arr) != 2 {
			t.Fatalf("expected 2, got %d", len(arr))
		}
	})
}

// --- CreatePaths for deeply nested structures ---

func TestOperationCreatePathsDeep(t *testing.T) {
	cfg := Config{CreatePaths: true}

	t.Run("create 4-level deep path", func(t *testing.T) {
		result, err := Set(`{}`, "a.b.c.d", 42, cfg)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		assertJSONEqual(t, `{"a":{"b":{"c":{"d":42}}}}`, result)
	})

	t.Run("create path with existing intermediate", func(t *testing.T) {
		result, err := Set(`{"a":{"b":1}}`, "a.c", 2, cfg)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		assertJSONEqual(t, `{"a":{"b":1,"c":2}}`, result)
	})

	t.Run("create array in new path", func(t *testing.T) {
		result, err := Set(`{}`, "list[0]", "first", cfg)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		assertJSONEqual(t, `{"list":["first"]}`, result)
	})

	t.Run("create path and extend array", func(t *testing.T) {
		result, err := Set(`{}`, "data.items[2]", "val", cfg)
		if err != nil {
			t.Fatalf("Set() error: %v", err)
		}
		m := mustParseMap(t, result)
		data := m["data"].(map[string]any)
		arr := data["items"].([]any)
		if len(arr) != 3 {
			t.Fatalf("expected length 3, got %d", len(arr))
		}
		if arr[2] != "val" {
			t.Errorf("arr[2] = %v, want 'val'", arr[2])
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
		// Each element should have exactly 2 keys: name and age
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

	t.Run("extract multiple fields from single object", func(t *testing.T) {
		json := `{"x":1,"y":2,"z":3}`
		result, err := Get(json, "{x,y}")
		if err != nil {
			t.Fatalf("Get() error: %v", err)
		}
		obj, ok := result.(map[string]any)
		if !ok {
			t.Fatalf("expected map, got %T", result)
		}
		if len(obj) != 2 {
			t.Errorf("expected 2 fields, got %d", len(obj))
		}
	})
}

// --- Flat extraction Get operations ---

func TestOperationFlatExtractionGet(t *testing.T) {
	t.Run("flat extract from array", func(t *testing.T) {
		json := `[{"tags":["a","b"]},{"tags":["c","d"]}]`
		result, err := Get(json, "{flat:tags}")
		if err != nil {
			t.Fatalf("Get() error: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", result)
		}
		if len(arr) != 4 {
			t.Fatalf("expected 4 flattened elements, got %d", len(arr))
		}
	})
}

// --- DeleteClean API ---

func TestOperationDeleteClean(t *testing.T) {
	t.Run("delete and clean nulls", func(t *testing.T) {
		json := `{"a":{"b":1,"c":2}}`
		result, err := DeleteClean(json, "a.b")
		if err != nil {
			t.Fatalf("DeleteClean() error: %v", err)
		}
		assertJSONEqual(t, `{"a":{"c":2}}`, result)
	})

	t.Run("delete array element and compact", func(t *testing.T) {
		json := `{"items":[1,2,3,4]}`
		result, err := DeleteClean(json, "items[1]")
		if err != nil {
			t.Fatalf("DeleteClean() error: %v", err)
		}
		assertJSONEqual(t, `{"items":[1,3,4]}`, result)
	})
}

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
	jsonStr := `{
		"items": [
			{"name": "a", "tags": ["x", "y"]},
			{"name": "b", "tags": ["z"]}
		]
	}`

	tests := []struct {
		name string
		path string
		want string
	}{
		{name: "extract name from all items", path: "items{name}", want: `["a","b"]`},
		{name: "extract tags from all items", path: "items{tags}", want: `[["x","y"],["z"]]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Get(jsonStr, tt.path)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			gotJSON, _ := json.Marshal(result)
			assertJSONEqual(t, tt.want, string(gotJSON))
		})
	}
}

func TestDistributedOperationArrayPostProcess(t *testing.T) {
	jsonStr := `{
		"matrix": [
			{"row": [1, 2, 3]},
			{"row": [4, 5, 6]}
		]
	}`

	t.Run("extract row arrays", func(t *testing.T) {
		result, err := Get(jsonStr, "matrix{row}")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("expected array, got %T", result)
		}
		if len(arr) != 2 {
			t.Errorf("expected 2 arrays, got %d", len(arr))
		}
	})

	t.Run("extract and index into arrays", func(t *testing.T) {
		result, err := Get(jsonStr, "matrix{row}[0]")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result == nil {
			t.Error("expected non-nil result")
		}
	})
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

func TestFlatExtraction(t *testing.T) {
	jsonStr := `{
		"items": [
			{"tags": ["a", "b"]},
			{"tags": ["c"]}
		]
	}`

	result, err := Get(jsonStr, "items{flat:tags}")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	arr, ok := result.([]any)
	if !ok {
		t.Fatalf("expected array, got %T", result)
	}
	if len(arr) != 3 {
		t.Errorf("expected 3 flattened items, got %d: %v", len(arr), arr)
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

func TestArraySetSliceEdgeCases(t *testing.T) {
	tests := []struct {
		name    string
		jsonStr string
		path    string
		value   any
		want    string
	}{
		{name: "set slice with step", jsonStr: `{"arr":[1,2,3,4,5]}`, path: "arr[0:5:2]", value: 0, want: `{"arr":[0,2,0,4,0]}`},
		{name: "set slice negative indices", jsonStr: `{"arr":[1,2,3,4,5]}`, path: "arr[-3:-1]", value: 0, want: `{"arr":[1,2,0,0,5]}`},
		{name: "negative index set", jsonStr: `{"arr":[1,2,3]}`, path: "arr[-1]", value: 99, want: `{"arr":[1,2,99]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Set(tt.jsonStr, tt.path, tt.value)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			assertJSONEqual(t, tt.want, result)
		})
	}
}

// ---------------------------------------------------------------------------
// FIX-001: operation boundary & error-path coverage
// ---------------------------------------------------------------------------

// TestSet_ArrayIndex_Boundary covers array index auto-extension and the
// parse-time "reasonable range" guard that rejects pathologically large
// indices (operation_set.go extendArrayAndSetValue + path index validation).
func TestSet_ArrayIndex_Boundary(t *testing.T) {
	t.Run("auto-extends array even without CreatePaths", func(t *testing.T) {
		got, err := Set(`{"a":[1,2]}`, "a[5]", 9)
		if err != nil {
			t.Fatalf("Set: %v", err)
		}
		assertJSONEqual(t, `{"a":[1,2,null,null,null,9]}`, got)
	})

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
		// Bracket index paths are bounded at parse time (subtest above), so the
		// maxArrayExtension guard in operation_set.go is reachable only via a
		// JSON Pointer path, whose index bypasses the bracket parser. The guard
		// must surface as ErrSizeLimit rather than allocating a multi-GB slice.
		_, err := Set(`{"a":[]}`, "/a/2000000", "x", Config{CreatePaths: true})
		if !errors.Is(err, ErrSizeLimit) {
			t.Errorf("err = %v, want errors.Is ErrSizeLimit", err)
		}
	})

	t.Run("slice extends beyond current length", func(t *testing.T) {
		got, err := Set(`{"a":[1,2]}`, "a[5:10]", 9, Config{CreatePaths: true})
		if err != nil {
			t.Fatalf("Set: %v", err)
		}
		assertJSONEqual(t, `{"a":[1,2,null,null,null,9,9,9,9,9]}`, got)
	})
}

// TestDistributedExtractViaGet covers the extract-then-array-op behavior
// (an extract segment ({field}) followed by an array index/slice applies the
// array op to the field extracted from each element) through the public Get
// API. The legacy navigateToPath/getValueWithDistributedOperation chain was
// removed in D-002; the recursive engine owns this behavior now.
func TestDistributedExtractViaGet(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	t.Run("index after extract", func(t *testing.T) {
		got, err := p.Get(`{"items":[{"tags":["a","b"]},{"tags":["c"]}]}`, "items.{tags}[0]")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		arr, ok := got.([]any)
		if !ok {
			t.Fatalf("got %T, want []any", got)
		}
		// {tags} extracts [["a","b"],["c"]], then [0] takes the FIRST
		// extracted array — the recursive engine's semantics (see
		// TestOperationDistributedGet), NOT the removed legacy chain's
		// per-element indexing.
		if len(arr) != 2 || arr[0] != "a" || arr[1] != "b" {
			t.Errorf("got %v, want [a b]", arr)
		}
	})

	t.Run("slice after extract", func(t *testing.T) {
		got, err := p.Get(`{"items":[{"tags":["a","b"]},{"tags":["c"]}]}`, "items.{tags}[0:1]")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if _, ok := got.([]any); !ok {
			t.Errorf("got %T, want []any", got)
		}
	})
}

// TestJSONPointer_EdgesViaGet covers JSON Pointer edge cases through the
// public Get API: tilde escapes (~0 -> ~, ~1 -> /), the "-" past-end token,
// and out-of-bounds indices. The legacy navigateJSONPointer was removed in
// D-002; the recursive engine owns pointer navigation now. Note the engine's
// not-found semantics for pointers: "-" and out-of-bounds indices resolve to
// nil values without error (the legacy navigator returned ErrPathNotFound —
// a divergence absorbed when the chain was removed).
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
	t.Run("dash past-end distributes as nils", func(t *testing.T) {
		got, err := p.Get(`{"a":[1,2]}`, "/a/-")
		arr, ok := got.([]any)
		if err != nil || !ok || len(arr) != 2 || arr[0] != nil || arr[1] != nil {
			t.Errorf("Get(/a/-) = %v (%T), err=%v; want [nil nil]", got, got, err)
		}
	})
	t.Run("out-of-bounds index is ErrPathNotFound", func(t *testing.T) {
		// GEN-001 P0-4: aligned with the dot-path and compiled-path behavior.
		got, err := p.Get(`{"a":[1,2]}`, "/a/9")
		if !errors.Is(err, ErrPathNotFound) {
			t.Errorf("Get(/a/9) err = %v, want ErrPathNotFound", err)
		}
		if got != nil {
			t.Errorf("Get(/a/9) = %v, want nil", got)
		}
	})
}

// ============================================================================
// ARRAY-ELEMENT SET/DELETE SCENARIOS (merged from operation_set_array_test.go
// and operation_delete_array_test.go)
//
// Covers Set/Delete on array elements via index, shorthand index, wildcard,
// slice range, and multi-field extract — the scenarios that previously failed
// (silent partial update, hard error, or silent no-op) before Set routing in
// operation_set.go was corrected, the multi-field extract opSet branch was
// added to recursive.go, and Delete was unified onto the recursive processor.
// ============================================================================

const setArrayInput = `[
  {"name_cn": "万国数据", "name_en": "GDS Holdings Limited", "name_hk": "万国数据", "symbol": "GDS.US"},
  {"name_cn": "极氪", "name_en": "ZEEKR Intelligent Technology Holding Limited", "name_hk": "極氪", "symbol": "ZK.US"}
]`

// assertSetField verifies the value of a field on the given array element after
// parsing the result JSON. wantOK=false asserts the field is absent.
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

// assertField verifies whether a field exists on the given array element after
// parsing the result JSON. Used to assert deletion precisely without depending
// on key ordering in the serialized output.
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
			// REGRESSION: previously errored "array slice not supported as
			// intermediate path segment". Now distributed across the range.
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

// TestSetArrayElementCreatePathsOff ensures the index/wildcard/slice Set fixes
// also hold when CreatePaths is disabled (the package default enables it; this
// exercises the other routing branch where createPaths is false).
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
	// [*].a: elem 0 has a (deleted), elem 1 lacks a (tolerated).
	if _, err := Delete(input, "[*].a"); err != nil {
		t.Fatalf("expected no error for wildcard delete with missing field, got: %v", err)
	}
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
		// items[0] is a number, not a map: the flat-set cannot apply and the
		// element is silently skipped (no error, input unchanged).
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
// SetCreate / SetMultipleCreate / DeleteClean tables (folded from processor_create_test.go in the FIX-001 consolidation)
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

	t.Run("CreateNestedPathInEmptyObject", func(t *testing.T) {
		result, err := p.SetCreate(`{}`, "a.b.c", 42)
		if err != nil {
			t.Fatalf("SetCreate error: %v", err)
		}

		m := mustParseMap(t, result)
		a, ok := m["a"].(map[string]any)
		if !ok {
			t.Fatalf("expected a to be a map, got %T", m["a"])
		}
		b, ok := a["b"].(map[string]any)
		if !ok {
			t.Fatalf("expected a.b to be a map, got %T", a["b"])
		}
		if b["c"] != float64(42) {
			t.Errorf("expected a.b.c = 42, got %v", b["c"])
		}
	})

	t.Run("CreatePathAlongsideExistingData", func(t *testing.T) {
		result, err := p.SetCreate(`{"x":1}`, "y.z", "hello")
		if err != nil {
			t.Fatalf("SetCreate error: %v", err)
		}

		m := mustParseMap(t, result)
		if m["x"] != float64(1) {
			t.Errorf("expected x=1, got %v", m["x"])
		}
		y, ok := m["y"].(map[string]any)
		if !ok {
			t.Fatalf("expected y to be a map, got %T", m["y"])
		}
		if y["z"] != "hello" {
			t.Errorf("expected y.z = 'hello', got %v", y["z"])
		}
	})

	t.Run("OverwriteExistingPath", func(t *testing.T) {
		result, err := p.SetCreate(`{"a":1}`, "a", 99)
		if err != nil {
			t.Fatalf("SetCreate error: %v", err)
		}

		m := mustParseMap(t, result)
		if m["a"] != float64(99) {
			t.Errorf("expected a=99, got %v", m["a"])
		}
	})

	t.Run("OverwriteNestedExistingPath", func(t *testing.T) {
		result, err := p.SetCreate(`{"a":{"b":"old"}}`, "a.b", "new")
		if err != nil {
			t.Fatalf("SetCreate error: %v", err)
		}

		m := mustParseMap(t, result)
		a := m["a"].(map[string]any)
		if a["b"] != "new" {
			t.Errorf("expected a.b='new', got %v", a["b"])
		}
	})

	t.Run("InvalidJSONReturnsError", func(t *testing.T) {
		_, err := p.SetCreate(`{invalid}`, "a.b", 1)
		if err == nil {
			t.Error("expected error for invalid JSON")
		}
	})

	t.Run("EmptyPathReplacesDocument", func(t *testing.T) {
		// GEN-001: a root path replaces the whole document with the value.
		result, err := p.SetCreate(`{"a":1}`, "", 42)
		if err != nil {
			t.Fatalf("expected root replacement, got error: %v", err)
		}
		if result != "42" {
			t.Errorf("expected document replaced with 42, got %s", result)
		}
	})

	t.Run("DeepNestedPathCreation", func(t *testing.T) {
		result, err := p.SetCreate(`{}`, "a.b.c.d.e", "deep")
		if err != nil {
			t.Fatalf("SetCreate error: %v", err)
		}

		assertContains(t, result, `"deep"`)
		m := mustParseMap(t, result)
		// Walk down the chain: a -> b -> c -> d -> e
		current := m
		for _, key := range []string{"a", "b", "c", "d"} {
			next, ok := current[key].(map[string]any)
			if !ok {
				t.Fatalf("expected %s to be a map, got %T", key, current[key])
			}
			current = next
		}
		if current["e"] != "deep" {
			t.Errorf("expected a.b.c.d.e = 'deep', got %v", current["e"])
		}
	})

	t.Run("SetCreateArrayValue", func(t *testing.T) {
		result, err := p.SetCreate(`{}`, "items", []any{1, 2, 3})
		if err != nil {
			t.Fatalf("SetCreate error: %v", err)
		}

		m := mustParseMap(t, result)
		arr, ok := m["items"].([]any)
		if !ok {
			t.Fatalf("expected items to be an array, got %T", m["items"])
		}
		if len(arr) != 3 {
			t.Errorf("expected 3 items, got %d", len(arr))
		}
	})

	t.Run("SetCreateNullValue", func(t *testing.T) {
		result, err := p.SetCreate(`{}`, "a", nil)
		if err != nil {
			t.Fatalf("SetCreate error: %v", err)
		}

		m := mustParseMap(t, result)
		if m["a"] != nil {
			t.Errorf("expected a=null, got %v", m["a"])
		}
	})

	t.Run("SetCreateBoolValue", func(t *testing.T) {
		result, err := p.SetCreate(`{}`, "active", true)
		if err != nil {
			t.Fatalf("SetCreate error: %v", err)
		}

		m := mustParseMap(t, result)
		if m["active"] != true {
			t.Errorf("expected active=true, got %v", m["active"])
		}
	})

	t.Run("SetCreateWithConfigOverride", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.SkipValidation = true

		result, err := p.SetCreate(`{"x":1}`, "y", 2, cfg)
		if err != nil {
			t.Fatalf("SetCreate with config error: %v", err)
		}

		m := mustParseMap(t, result)
		if m["x"] != float64(1) {
			t.Errorf("expected x=1, got %v", m["x"])
		}
		if m["y"] != float64(2) {
			t.Errorf("expected y=2, got %v", m["y"])
		}
	})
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

	t.Run("CreateNestedPaths", func(t *testing.T) {
		updates := map[string]any{
			"a.x": 1,
			"a.y": 2,
		}

		result, err := p.SetMultipleCreate(`{}`, updates)
		if err != nil {
			t.Fatalf("SetMultipleCreate error: %v", err)
		}

		m := mustParseMap(t, result)
		a, ok := m["a"].(map[string]any)
		if !ok {
			t.Fatalf("expected a to be a map, got %T", m["a"])
		}
		if a["x"] != float64(1) {
			t.Errorf("expected a.x=1, got %v", a["x"])
		}
		if a["y"] != float64(2) {
			t.Errorf("expected a.y=2, got %v", a["y"])
		}
	})

	t.Run("EmptyUpdatesReturnsOriginal", func(t *testing.T) {
		original := `{"a":1}`
		result, err := p.SetMultipleCreate(original, map[string]any{})
		if err != nil {
			t.Fatalf("SetMultipleCreate error: %v", err)
		}

		m := mustParseMap(t, result)
		if m["a"] != float64(1) {
			t.Errorf("expected a=1, got %v", m["a"])
		}
	})

	t.Run("MultipleDeepPaths", func(t *testing.T) {
		updates := map[string]any{
			"user.name":         "Alice",
			"user.age":          30,
			"user.address.city": "Wonderland",
		}

		result, err := p.SetMultipleCreate(`{}`, updates)
		if err != nil {
			t.Fatalf("SetMultipleCreate error: %v", err)
		}

		m := mustParseMap(t, result)
		user, ok := m["user"].(map[string]any)
		if !ok {
			t.Fatalf("expected user to be a map, got %T", m["user"])
		}
		if user["name"] != "Alice" {
			t.Errorf("expected user.name='Alice', got %v", user["name"])
		}
		if user["age"] != float64(30) {
			t.Errorf("expected user.age=30, got %v", user["age"])
		}
		addr, ok := user["address"].(map[string]any)
		if !ok {
			t.Fatalf("expected user.address to be a map, got %T", user["address"])
		}
		if addr["city"] != "Wonderland" {
			t.Errorf("expected user.address.city='Wonderland', got %v", addr["city"])
		}
	})

	t.Run("PreservesExistingData", func(t *testing.T) {
		updates := map[string]any{
			"b": 2,
		}

		result, err := p.SetMultipleCreate(`{"a":1}`, updates)
		if err != nil {
			t.Fatalf("SetMultipleCreate error: %v", err)
		}

		m := mustParseMap(t, result)
		if m["a"] != float64(1) {
			t.Errorf("expected existing a=1 preserved, got %v", m["a"])
		}
		if m["b"] != float64(2) {
			t.Errorf("expected b=2, got %v", m["b"])
		}
	})

	t.Run("InvalidJSONReturnsError", func(t *testing.T) {
		updates := map[string]any{"a": 1}
		_, err := p.SetMultipleCreate(`not json`, updates)
		if err == nil {
			t.Error("expected error for invalid JSON")
		}
	})

	t.Run("OverwriteExistingValues", func(t *testing.T) {
		updates := map[string]any{
			"x": "updated",
		}

		result, err := p.SetMultipleCreate(`{"x":"original"}`, updates)
		if err != nil {
			t.Fatalf("SetMultipleCreate error: %v", err)
		}

		m := mustParseMap(t, result)
		if m["x"] != "updated" {
			t.Errorf("expected x='updated', got %v", m["x"])
		}
	})

	t.Run("MixedTypesInUpdates", func(t *testing.T) {
		updates := map[string]any{
			"str":   "hello",
			"num":   42,
			"flag":  true,
			"null":  nil,
			"array": []any{1, 2, 3},
		}

		result, err := p.SetMultipleCreate(`{}`, updates)
		if err != nil {
			t.Fatalf("SetMultipleCreate error: %v", err)
		}

		m := mustParseMap(t, result)
		if m["str"] != "hello" {
			t.Errorf("expected str='hello', got %v", m["str"])
		}
		if m["num"] != float64(42) {
			t.Errorf("expected num=42, got %v", m["num"])
		}
		if m["flag"] != true {
			t.Errorf("expected flag=true, got %v", m["flag"])
		}
		if m["null"] != nil {
			t.Errorf("expected null=nil, got %v", m["null"])
		}
		arr, ok := m["array"].([]any)
		if !ok || len(arr) != 3 {
			t.Errorf("expected array of length 3, got %v", m["array"])
		}
	})

	t.Run("SetMultipleCreateWithConfig", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.SkipValidation = true

		updates := map[string]any{"z": 99}
		result, err := p.SetMultipleCreate(`{"a":1}`, updates, cfg)
		if err != nil {
			t.Fatalf("SetMultipleCreate with config error: %v", err)
		}

		m := mustParseMap(t, result)
		if m["a"] != float64(1) {
			t.Errorf("expected a=1, got %v", m["a"])
		}
		if m["z"] != float64(99) {
			t.Errorf("expected z=99, got %v", m["z"])
		}
	})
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

	t.Run("DeleteKeyNoNullGaps", func(t *testing.T) {
		result, err := p.DeleteClean(`{"a":1,"b":2,"c":3}`, "b")
		if err != nil {
			t.Fatalf("DeleteClean error: %v", err)
		}

		m := mustParseMap(t, result)

		// b should be gone entirely, not null.
		if _, exists := m["b"]; exists {
			t.Error("key 'b' should not exist in result")
		}
		if m["a"] != float64(1) {
			t.Errorf("expected a=1, got %v", m["a"])
		}
		if m["c"] != float64(3) {
			t.Errorf("expected c=3, got %v", m["c"])
		}

		// Ensure no "null" appears in the raw JSON string.
		if strings.Contains(result, "null") {
			t.Errorf("result should not contain 'null': %s", result)
		}
	})

	t.Run("DeleteArrayElementCompactsArray", func(t *testing.T) {
		result, err := p.DeleteClean(`{"arr":[1,2,3]}`, "arr[1]")
		if err != nil {
			t.Fatalf("DeleteClean error: %v", err)
		}

		m := mustParseMap(t, result)
		arr, ok := m["arr"].([]any)
		if !ok {
			t.Fatalf("expected arr to be an array, got %T", m["arr"])
		}

		// Array should be compacted: [1,3] not [1,null,3]
		if len(arr) != 2 {
			t.Fatalf("expected array length 2, got %d: %v", len(arr), arr)
		}
		if arr[0] != float64(1) {
			t.Errorf("expected arr[0]=1, got %v", arr[0])
		}
		if arr[1] != float64(3) {
			t.Errorf("expected arr[1]=3, got %v", arr[1])
		}

		// Ensure no null in the raw JSON string.
		if strings.Contains(result, "null") {
			t.Errorf("result should not contain 'null' (compact array expected): %s", result)
		}
	})

	t.Run("NonExistentPathReturnsError", func(t *testing.T) {
		_, err := p.DeleteClean(`{"a":1}`, "nonexistent")
		if err == nil {
			t.Error("expected error for non-existent path")
		}
	})

	t.Run("DeleteNestedKeyCleansUp", func(t *testing.T) {
		result, err := p.DeleteClean(
			`{"user":{"name":"Alice","email":"alice@example.com","temp":null}}`,
			"user.temp",
		)
		if err != nil {
			t.Fatalf("DeleteClean error: %v", err)
		}

		// The temp field was already null, so delete should remove it cleanly.
		m := mustParseMap(t, result)
		user := m["user"].(map[string]any)
		if _, exists := user["temp"]; exists {
			t.Error("user.temp should not exist after delete")
		}
		if user["name"] != "Alice" {
			t.Errorf("expected user.name='Alice', got %v", user["name"])
		}
	})

	t.Run("DeleteFromEmptyObject", func(t *testing.T) {
		_, err := p.DeleteClean(`{}`, "a")
		if err == nil {
			t.Error("expected error when deleting from empty object")
		}
	})

	t.Run("InvalidJSONReturnsError", func(t *testing.T) {
		_, err := p.DeleteClean(`{invalid}`, "a")
		if err == nil {
			t.Error("expected error for invalid JSON")
		}
	})

	t.Run("DeleteFirstArrayElement", func(t *testing.T) {
		result, err := p.DeleteClean(`{"arr":[10,20,30]}`, "arr[0]")
		if err != nil {
			t.Fatalf("DeleteClean error: %v", err)
		}

		m := mustParseMap(t, result)
		arr := m["arr"].([]any)
		if len(arr) != 2 {
			t.Fatalf("expected array length 2, got %d", len(arr))
		}
		if arr[0] != float64(20) {
			t.Errorf("expected arr[0]=20, got %v", arr[0])
		}
		if arr[1] != float64(30) {
			t.Errorf("expected arr[1]=30, got %v", arr[1])
		}
	})

	t.Run("DeleteLastArrayElement", func(t *testing.T) {
		result, err := p.DeleteClean(`{"arr":[10,20,30]}`, "arr[2]")
		if err != nil {
			t.Fatalf("DeleteClean error: %v", err)
		}

		m := mustParseMap(t, result)
		arr := m["arr"].([]any)
		if len(arr) != 2 {
			t.Fatalf("expected array length 2, got %d", len(arr))
		}
		if arr[0] != float64(10) {
			t.Errorf("expected arr[0]=10, got %v", arr[0])
		}
		if arr[1] != float64(20) {
			t.Errorf("expected arr[1]=20, got %v", arr[1])
		}
	})

	t.Run("DeleteCleanWithConfigOverride", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.SkipValidation = true

		result, err := p.DeleteClean(`{"a":1,"b":2,"c":3}`, "b", cfg)
		if err != nil {
			t.Fatalf("DeleteClean with config error: %v", err)
		}

		m := mustParseMap(t, result)
		if _, exists := m["b"]; exists {
			t.Error("key 'b' should not exist after delete")
		}
		if m["a"] != float64(1) {
			t.Errorf("expected a=1, got %v", m["a"])
		}
		if m["c"] != float64(3) {
			t.Errorf("expected c=3, got %v", m["c"])
		}
	})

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
// Array-engine coverage (folded from production_readiness_test.go in the FIX-001 consolidation)
// ============================================================================
// TestHandleArraySlice_Coverage covers handleArraySlice (0% coverage).
func TestHandleArraySlice_Coverage(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer p.Close()

	arr := []any{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}

	tests := []struct {
		name      string
		hasStart  bool
		start     int
		hasEnd    bool
		end       int
		hasStep   bool
		step      int
		wantLen   int
		wantFirst any
	}{
		{name: "basic [2:5]", hasStart: true, start: 2, hasEnd: true, end: 5, wantLen: 3, wantFirst: 2},
		{name: "step [0:10:3]", hasStart: true, start: 0, hasEnd: true, end: 10, hasStep: true, step: 3, wantLen: 4, wantFirst: 0},
		{name: "no bounds", wantLen: 10, wantFirst: 0},
		{name: "start only", hasStart: true, start: 7, wantLen: 3, wantFirst: 7},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			seg := newArraySliceSegment(tt.start, tt.end, tt.step, tt.hasStart, tt.hasEnd, tt.hasStep)
			result := p.handleArraySlice(arr, seg)
			if !result.exists {
				t.Fatal("expected exists=true")
			}
			got, ok := result.value.([]any)
			if !ok {
				t.Fatalf("expected []any, got %T", result.value)
			}
			if len(got) != tt.wantLen {
				t.Fatalf("expected %d elements, got %d", tt.wantLen, len(got))
			}
			if tt.wantLen > 0 && got[0] != tt.wantFirst {
				t.Fatalf("first element: expected %v, got %v", tt.wantFirst, got[0])
			}
		})
	}

	t.Run("non-array", func(t *testing.T) {
		seg := newArraySliceSegment(0, 2, 1, true, true, false)
		result := p.handleArraySlice("not array", seg)
		if result.exists {
			t.Fatal("expected exists=false for non-array")
		}
	})
}

// TestAssignValueToSlice_Coverage covers assignValueToSlice (0% coverage).
func TestAssignValueToSlice_Coverage(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer p.Close()

	t.Run("basic range", func(t *testing.T) {
		arr := []any{0, 1, 2, 3, 4}
		if err := p.assignValueToSlice(arr, 1, 4, 1, "x"); err != nil {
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
		if err := p.assignValueToSlice(arr, 0, 6, 2, "z"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for i, want := range []any{"z", 1, "z", 3, "z", 5} {
			if arr[i] != want {
				t.Fatalf("index %d: expected %v, got %v", i, want, arr[i])
			}
		}
	})

	t.Run("invalid start>=end", func(t *testing.T) {
		if err := p.assignValueToSlice([]any{0, 1, 2}, 2, 1, 1, "x"); err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("negative start", func(t *testing.T) {
		if err := p.assignValueToSlice([]any{0, 1, 2}, -1, 2, 1, "x"); err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("end > len", func(t *testing.T) {
		if err := p.assignValueToSlice([]any{0, 1, 2}, 0, 10, 1, "x"); err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("zero step", func(t *testing.T) {
		if err := p.assignValueToSlice([]any{0, 1, 2}, 0, 2, 0, "x"); err == nil {
			t.Fatal("expected error")
		}
	})
}

// TestDeleteArrayElement_Coverage covers deleteArrayElement (0% coverage).
func TestDeleteArrayElement_Coverage(t *testing.T) {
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

// TestSetValueForArrayIndex_Coverage covers setValueForArrayIndex (0%).
func TestSetValueForArrayIndex_Coverage(t *testing.T) {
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
		// D-002: arrayExtensionSignal was removed (unreachable from Set);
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

// TestSetValueForArraySlice_Coverage covers setValueForArraySlice (0%).
func TestSetValueForArraySlice_Coverage(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer p.Close()

	t.Run("basic slice set", func(t *testing.T) {
		arr := []any{0, 1, 2, 3, 4}
		seg := newArraySliceSegment(1, 4, 1, true, true, false)
		if err := p.setValueForArraySlice(arr, seg, "x", false); err != nil {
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
		seg := newArraySliceSegment(0, 6, 2, true, true, true)
		if err := p.setValueForArraySlice(arr, seg, "z", false); err != nil {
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
		seg := newArraySliceSegment(0, 10, 1, true, true, false)
		if err := p.setValueForArraySlice(arr, seg, "x", false); err == nil {
			t.Fatal("expected error for end > len")
		}
	})

	t.Run("end oob with create returns error", func(t *testing.T) {
		arr := []any{0, 1, 2}
		seg := newArraySliceSegment(0, 10, 1, true, true, false)
		if err := p.setValueForArraySlice(arr, seg, "x", true); err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("non-array", func(t *testing.T) {
		seg := newArraySliceSegment(0, 2, 1, true, true, false)
		if err := p.setValueForArraySlice("str", seg, "x", false); err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("invalid range", func(t *testing.T) {
		arr := []any{0, 1, 2}
		seg := newArraySliceSegment(2, 1, 1, true, true, false)
		if err := p.setValueForArraySlice(arr, seg, "x", false); err == nil {
			t.Fatal("expected error for start >= end")
		}
	})
}

// TestHandleArrayExtensionAndSet_Coverage was removed with the
// arrayExtensionSignal machinery (D-002): the dispatch was unreachable — Set
// intercepts createPaths index/slice finals via setValueForArrayIndexWithExtension.

// newArraySliceSegment builds an array-slice segment directly for these tests.
// The former production helper was removed as dead code (AD-002 GEN-005); the
// tests that exercise slice handling still need a segment constructor.
func newArraySliceSegment(start, end, step int, hasStart, hasEnd, hasStep bool) internal.PathSegment {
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

// ============================================================================
// ENGINE NAVIGATION BRANCHES (FIX-001 gap fill)
// ============================================================================

// TestEngine_Navigation_Branches pins the set/delete engine branches the
// happy-path tables skip, via the public API. Disclosed behaviors pinned
// here (current contract, not a permanent guarantee):
//   - mid-chain array extension is rejected ("append with [+] instead")
//   - extract-set on a missing key CREATES the key inside matched elements
//   - extract-then-slice on a non-array extracted value silently skips
//   - wildcard spread works on objects, not just arrays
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
		if strings.Count(got, `"t":9`) != 2 {
			t.Errorf("extract-set applied %d times, want 2: %s", strings.Count(got, `"t":9`), got)
		}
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
		// Disclosed tolerance: an extracted value that is not an array is
		// skipped by extract-then-slice (same leniency as wildcard deletes).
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
		if err == nil || !strings.Contains(err.Error(), "array extension required") {
			t.Errorf("distributed OOB set err = %v, want the extension-required error", err)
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

		// Disclosed current behavior (not a permanent guarantee): slicing an
		// object yields [null] instead of a type error.
		got, err = p.Get(`{"o":{"x":1}}`, "o[0:2]")
		if err != nil {
			t.Fatalf("slice on object: %v", err)
		}
		assertJSONEqual(t, `[null]`, mustMarshalForTest(t, got))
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
