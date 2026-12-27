package json

import (
	"errors"
	"strings"
	"testing"
)

// extractJSON renders a Get result as canonical JSON for assertJSONEqual (nil renders as
// the JSON null literal so `Get ... == null` rows assert against "null").
func extractJSON(v any) string {
	if v == nil {
		return "null"
	}
	b, err := Marshal(v)
	if err != nil {
		return "<unmarshalable>"
	}
	return string(b)
}

// helperRP creates a Processor and its recursiveProcessor, returning both. The caller
// must defer processor.Close().
func helperRP(t *testing.T) (*Processor, *recursiveProcessor) {
	t.Helper()
	processor, err := New()
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	return processor, newRecursiveProcessor(processor)
}

// ============================================================================
// newRecursiveProcessor
// ============================================================================

func TestNewRecursiveProcessor(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer processor.Close()

	rp := newRecursiveProcessor(processor)
	if rp == nil {
		t.Fatal("newRecursiveProcessor returned nil")
	}
	if rp.provider == nil {
		t.Fatal("newRecursiveProcessor: provider should not be nil")
	}
}

// ============================================================================
// processRecursively — Get operation (table-driven)
// ============================================================================

func TestRecursiveProcessor_GetOperation_Table(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	tests := []struct {
		name    string
		data    any
		path    string
		want    any
		wantErr bool
	}{
		{
			name: "simple property",
			data: map[string]any{"name": "Alice"},
			path: "name",
			want: "Alice",
		},
		{
			name: "nested property two levels",
			data: map[string]any{
				"user": map[string]any{"name": "Bob"},
			},
			path: "user.name",
			want: "Bob",
		},
		{
			name: "nested property three levels",
			data: map[string]any{
				"a": map[string]any{
					"b": map[string]any{
						"c": "deep",
					},
				},
			},
			path: "a.b.c",
			want: "deep",
		},
		{
			name: "array index",
			data: []any{10, 20, 30},
			path: "[1]",
			want: 20,
		},
		{
			name: "negative array index",
			data: []any{10, 20, 30},
			path: "[-1]",
			want: 30,
		},
		{
			name: "array slice full range",
			data: []any{0, 1, 2, 3, 4},
			path: "[1:3]",
			want: []any{1, 2},
		},
		{
			name: "array slice from start",
			data: []any{0, 1, 2, 3, 4},
			path: "[:2]",
			want: []any{0, 1},
		},
		{
			name: "array slice to end",
			data: []any{0, 1, 2, 3, 4},
			path: "[3:]",
			want: []any{3, 4},
		},
		// Rows folded from TestRecursiveProcessor_SliceWithStep and
		// TestRecursiveProcessor_ArraySliceOnMap , tightened from len-only
		// assertions to exact values.
		{
			name: "slice with step visits every step-th index",
			data: []any{0, 1, 2, 3, 4, 5, 6, 7, 8, 9},
			path: "[0:10:3]",
			want: []any{0, 3, 6, 9},
		},
		{
			name: "slice on nested array under a map",
			data: map[string]any{
				"outer": map[string]any{
					"a": []any{1, 2, 3, 4},
					"b": []any{5, 6, 7, 8},
				},
			},
			path: "outer.a[1:3]",
			want: []any{2, 3},
		},
		{
			name: "object in array",
			data: map[string]any{
				"items": []any{
					map[string]any{"id": 1, "name": "first"},
					map[string]any{"id": 2, "name": "second"},
				},
			},
			path: "items[0].name",
			want: "first",
		},
		{
			name: "nested array 2D",
			data: map[string]any{
				"matrix": []any{
					[]any{1, 2, 3},
					[]any{4, 5, 6},
				},
			},
			path: "matrix[1][2]",
			want: 6,
		},
		{
			name: "empty path returns root",
			data: map[string]any{"key": "value"},
			path: "",
			want: map[string]any{"key": "value"},
		},
		{
			name: "extract single field from array",
			data: map[string]any{
				"users": []any{
					map[string]any{"id": 1, "name": "Alice"},
					map[string]any{"id": 2, "name": "Bob"},
				},
			},
			path: "users{name}",
			want: []any{"Alice", "Bob"},
		},
		{
			name: "extract from single object",
			data: map[string]any{
				"config": map[string]any{"host": "localhost", "port": 8080},
			},
			path: "config{host}",
			want: "localhost",
		},
		{
			name:    "nonexistent property",
			data:    map[string]any{"key": "value"},
			path:    "missing",
			wantErr: true,
		},
		{
			name:    "deep nonexistent path",
			data:    map[string]any{"a": map[string]any{}},
			path:    "a.b.c",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := rp.processRecursively(tt.data, tt.path, opGet, nil)
			if (err != nil) != tt.wantErr {
				t.Errorf("processRecursively() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr {
				return
			}
			compareResults(t, tt.want, result)
		})
	}
}

// ============================================================================
// processRecursively — Set operation (table-driven)
// ============================================================================

func TestRecursiveProcessor_SetOperation_Table(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	tests := []struct {
		name           string
		data           any
		path           string
		value          any
		wantErr        bool
		validate       func(t *testing.T, data any)
		validateResult func(t *testing.T, result any)
	}{
		{
			name:  "set simple property",
			data:  map[string]any{"name": "old"},
			path:  "name",
			value: "new",
			validate: func(t *testing.T, data any) {
				t.Helper()
				m := data.(map[string]any)
				if m["name"] != "new" {
					t.Errorf("name = %v, want new", m["name"])
				}
			},
		},
		{
			name: "set nested property",
			data: map[string]any{
				"user": map[string]any{"age": 25},
			},
			path:  "user.age",
			value: 30,
			validate: func(t *testing.T, data any) {
				t.Helper()
				m := data.(map[string]any)
				inner := m["user"].(map[string]any)
				if inner["age"] != 30 {
					t.Errorf("age = %v, want 30", inner["age"])
				}
			},
		},
		{
			name:  "set array element",
			data:  map[string]any{"arr": []any{1, 2, 3}},
			path:  "arr[1]",
			value: 99,
			validate: func(t *testing.T, data any) {
				t.Helper()
				m := data.(map[string]any)
				arr := m["arr"].([]any)
				if arr[1] != 99 {
					t.Errorf("arr[1] = %v, want 99", arr[1])
				}
			},
		},
		{
			// root Set replaces the document; the new root arrives as the operation
			// result (the in-place data cannot express it).
			name:  "set root replaces document",
			data:  map[string]any{"key": "value"},
			path:  "",
			value: "newroot",
			validateResult: func(t *testing.T, result any) {
				t.Helper()
				if result != "newroot" {
					t.Errorf("root set result = %v, want newroot", result)
				}
			},
		},
		{
			name:    "set nonexistent path without createPaths",
			data:    map[string]any{},
			path:    "a.b.c",
			value:   "value",
			wantErr: true,
		},
		{
			name: "set extract field on array elements",
			data: map[string]any{
				"items": []any{
					map[string]any{"name": "a", "val": 1},
					map[string]any{"name": "b", "val": 2},
				},
			},
			path:  "items{name}",
			value: "replaced",
			validate: func(t *testing.T, data any) {
				t.Helper()
				m := data.(map[string]any)
				arr := m["items"].([]any)
				for _, item := range arr {
					im := item.(map[string]any)
					if im["name"] != "replaced" {
						t.Errorf("name = %v, want replaced", im["name"])
					}
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := rp.processRecursively(tt.data, tt.path, opSet, tt.value)
			if (err != nil) != tt.wantErr {
				t.Errorf("processRecursively() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.validate != nil && err == nil {
				tt.validate(t, tt.data)
			}
			if tt.validateResult != nil && err == nil {
				tt.validateResult(t, result)
			}
		})
	}
}

// ============================================================================
// processRecursively — Delete operation (table-driven)
// ============================================================================

func TestRecursiveProcessor_DeleteOperation_Table(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	tests := []struct {
		name     string
		data     any
		path     string
		wantErr  bool
		validate func(t *testing.T, data any)
	}{
		{
			name: "delete simple property",
			data: map[string]any{"name": "Alice", "age": 30},
			path: "name",
			validate: func(t *testing.T, data any) {
				t.Helper()
				m := data.(map[string]any)
				if _, exists := m["name"]; exists {
					t.Error("name should have been deleted")
				}
				if m["age"] != 30 {
					t.Error("age should still exist")
				}
			},
		},
		{
			name: "delete nested property",
			data: map[string]any{
				"user": map[string]any{"name": "Alice", "email": "a@b.com"},
			},
			path: "user.email",
			validate: func(t *testing.T, data any) {
				t.Helper()
				m := data.(map[string]any)
				inner := m["user"].(map[string]any)
				if _, exists := inner["email"]; exists {
					t.Error("email should have been deleted")
				}
				if inner["name"] != "Alice" {
					t.Error("name should still exist")
				}
			},
		},
		{
			name: "delete array element by marking",
			data: map[string]any{"arr": []any{1, 2, 3}},
			path: "arr[1]",
			validate: func(t *testing.T, data any) {
				t.Helper()
				m := data.(map[string]any)
				arr := m["arr"].([]any)
				if !isDeletedMarker(arr[1]) {
					t.Error("arr[1] should be marked as deleted")
				}
			},
		},
		{
			name:    "delete root should fail",
			data:    map[string]any{"key": "value"},
			path:    "",
			wantErr: true,
		},
		{
			name: "delete nonexistent property returns nil",
			data: map[string]any{"key": "value"},
			path: "nonexistent",
			validate: func(t *testing.T, data any) {
				t.Helper()
				m := data.(map[string]any)
				if m["key"] != "value" {
					t.Error("existing key should still exist")
				}
			},
		},
		{
			name: "delete via slice on array",
			data: map[string]any{"arr": []any{10, 20, 30, 40, 50}},
			path: "arr[1:3]",
			validate: func(t *testing.T, data any) {
				t.Helper()
				m := data.(map[string]any)
				arr := m["arr"].([]any)
				if !isDeletedMarker(arr[1]) || !isDeletedMarker(arr[2]) {
					t.Error("arr[1] and arr[2] should be marked as deleted")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := rp.processRecursively(tt.data, tt.path, opDelete, nil)
			if (err != nil) != tt.wantErr {
				t.Errorf("processRecursively() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.validate != nil && err == nil {
				tt.validate(t, tt.data)
			}
		})
	}
}

// ============================================================================
// processRecursivelyWithOptions — CreatePaths (table-driven)
// ============================================================================

func TestRecursiveProcessor_CreatePaths_Table(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	tests := []struct {
		name     string
		data     any
		path     string
		value    any
		wantErr  bool
		validate func(t *testing.T, data any)
	}{
		{
			name:  "create nested map path",
			data:  map[string]any{},
			path:  "a.b.c",
			value: "created",
			validate: func(t *testing.T, data any) {
				t.Helper()
				m := data.(map[string]any)
				a := m["a"].(map[string]any)
				b := a["b"].(map[string]any)
				if b["c"] != "created" {
					t.Errorf("b[c] = %v, want created", b["c"])
				}
			},
		},
		{
			name:  "create path with array index creates array",
			data:  map[string]any{},
			path:  "items[0]",
			value: "first",
			validate: func(t *testing.T, data any) {
				t.Helper()
				m := data.(map[string]any)
				arr, ok := m["items"].([]any)
				if !ok {
					t.Fatal("items should be an array")
				}
				if len(arr) < 1 {
					t.Fatal("items should have at least 1 element")
				}
				if arr[0] != "first" {
					t.Errorf("items[0] = %v, want first", arr[0])
				}
			},
		},
		{
			name:  "set existing path with createPaths true",
			data:  map[string]any{"key": "old"},
			path:  "key",
			value: "new",
			validate: func(t *testing.T, data any) {
				t.Helper()
				m := data.(map[string]any)
				if m["key"] != "new" {
					t.Errorf("key = %v, want new", m["key"])
				}
			},
		},
		{
			name:    "out-of-range slice errors explicitly instead of silent clamp",
			data:    map[string]any{"arr": []any{1}},
			path:    "arr[0:5]",
			value:   99,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := rp.processRecursivelyWithOptions(tt.data, tt.path, opSet, tt.value, true)
			if (err != nil) != tt.wantErr {
				t.Errorf("processRecursivelyWithOptions() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.validate != nil && err == nil {
				tt.validate(t, tt.data)
			}
		})
	}
}

// TestRecursiveProcessor_SliceSet_HonorsStep is a regression test for a bug where the opSet
// branch of handleArraySliceSegmentUnified iterated with i++ and ignored the slice step,
// diverging from opDelete (which honored step) and from the dot-notation path. With the fix,
// arr[0:5:2]=v must mutate only indices 0,2,4.
func TestRecursiveProcessor_SliceSet_HonorsStep(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	data := map[string]any{"arr": []any{1, 2, 3, 4, 5}}
	if _, err := rp.processRecursivelyWithOptions(data, "arr[0:5:2]", opSet, 0, false); err != nil {
		t.Fatalf("processRecursivelyWithOptions() unexpected error: %v", err)
	}

	arr := data["arr"].([]any)
	want := []any{0, 2, 0, 4, 0}
	if len(arr) != len(want) {
		t.Fatalf("arr len = %d, want %d (%v)", len(arr), len(want), arr)
	}
	for i, v := range want {
		if arr[i] != v {
			t.Errorf("arr[%d] = %v, want %v (full: %v)", i, arr[i], v, arr)
		}
	}
}

// ============================================================================
// Wildcard segment operations
// ============================================================================

// TestRecursiveProcessor_Wildcard_Table was removed in the test consolidation:
// the public-API TestRecursive_WildcardArray below pins the same wildcard Get/Set behavior
// at the JSON level (plus Delete and nested paths).

// ============================================================================
// Extract segment — multi-field extraction
// ============================================================================

func TestRecursiveProcessor_MultiFieldExtract(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	t.Run("extract multiple fields from array", func(t *testing.T) {
		data := map[string]any{
			"users": []any{
				map[string]any{"id": 1, "name": "Alice", "email": "a@b.com"},
				map[string]any{"id": 2, "name": "Bob", "email": "b@c.com"},
			},
		}

		result, err := rp.processRecursively(data, "users{id,name}", opGet, nil)
		if err != nil {
			t.Fatalf("error: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", result)
		}
		if len(arr) != 2 {
			t.Fatalf("len = %d, want 2", len(arr))
		}
		first := arr[0].(map[string]any)
		if first["name"] != "Alice" || first["id"] == nil {
			t.Errorf("first element = %v, want id and name", first)
		}
		if _, hasEmail := first["email"]; hasEmail {
			t.Error("email should not be extracted")
		}
	})

	t.Run("extract multiple fields from single object", func(t *testing.T) {
		data := map[string]any{
			"config": map[string]any{"host": "localhost", "port": 8080, "debug": true},
		}

		result, err := rp.processRecursively(data, "config{host,port}", opGet, nil)
		if err != nil {
			t.Fatalf("error: %v", err)
		}
		m, ok := result.(map[string]any)
		if !ok {
			t.Fatalf("expected map[string]any, got %T", result)
		}
		if m["host"] != "localhost" {
			t.Errorf("host = %v, want localhost", m["host"])
		}
		if m["port"] != 8080 {
			t.Errorf("port = %v, want 8080", m["port"])
		}
		if _, hasDebug := m["debug"]; hasDebug {
			t.Error("debug should not be extracted")
		}
	})

	t.Run("extract with nonexistent fields returns nil map", func(t *testing.T) {
		data := map[string]any{
			"items": []any{
				map[string]any{"id": 1},
			},
		}
		result, err := rp.processRecursively(data, "items{nonexistent}", opGet, nil)
		if err != nil {
			t.Fatalf("error: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", result)
		}
		if len(arr) != 0 {
			t.Errorf("len = %d, want 0 for nonexistent field", len(arr))
		}
	})
}

// ============================================================================
// Flat extract
// ============================================================================

func TestRecursiveProcessor_FlatExtract(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	t.Run("flat extract from array of arrays", func(t *testing.T) {
		data := map[string]any{
			"groups": []any{
				map[string]any{"tags": []any{"a", "b"}},
				map[string]any{"tags": []any{"c", "d"}},
			},
		}

		result, err := rp.processRecursively(data, "groups{flat:tags}", opGet, nil)
		if err != nil {
			t.Fatalf("error: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", result)
		}
		if len(arr) != 4 {
			t.Errorf("len = %d, want 4 (flattened)", len(arr))
		}
	})

	t.Run("flat extract on single object with array", func(t *testing.T) {
		data := map[string]any{
			"config": map[string]any{"items": []any{1, 2, 3}},
		}

		result, err := rp.processRecursively(data, "config{flat:items}", opGet, nil)
		if err != nil {
			t.Fatalf("error: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("expected []any, got %T", result)
		}
		if len(arr) != 3 {
			t.Errorf("len = %d, want 3", len(arr))
		}
	})
}

// ============================================================================
// Nil input handling
// ============================================================================

func TestRecursiveProcessor_NilInput(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	t.Run("nil data with get", func(t *testing.T) {
		// engine parity: descent through JSON null reports the compiled engine's
		// ErrPathNotFound ("nil value in path") — the former (nil, nil) tolerance is gone.
		_, err := rp.processRecursively(nil, "path", opGet, nil)
		if err == nil {
			t.Errorf("get on nil data: want an error, got nil")
		}
	})

	t.Run("nil data with set", func(t *testing.T) {
		_, err := rp.processRecursively(nil, "path", opSet, "value")
		if err == nil {
			t.Error("expected error for set on nil data")
		}
	})

	t.Run("nil data with delete", func(t *testing.T) {
		_, err := rp.processRecursively(nil, "path", opDelete, nil)
		if err == nil {
			t.Error("expected error for delete on nil data")
		}
	})
}

// ============================================================================
// Mixed type nesting (maps containing slices containing maps)
// ============================================================================

func TestRecursiveProcessor_MixedTypeNesting(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	t.Run("get from deeply mixed structure", func(t *testing.T) {
		data := map[string]any{
			"users": []any{
				map[string]any{
					"name": "Alice",
					"addresses": []any{
						map[string]any{"city": "NYC", "zip": "10001"},
						map[string]any{"city": "LA", "zip": "90001"},
					},
				},
				map[string]any{
					"name": "Bob",
					"addresses": []any{
						map[string]any{"city": "Chicago", "zip": "60601"},
					},
				},
			},
		}

		// Get nested value through array -> object -> array -> object
		result, err := rp.processRecursively(data, "users[0].addresses[1].city", opGet, nil)
		if err != nil {
			t.Fatalf("error: %v", err)
		}
		if result != "LA" {
			t.Errorf("result = %v, want LA", result)
		}
	})

	t.Run("set in mixed structure", func(t *testing.T) {
		data := map[string]any{
			"teams": []any{
				map[string]any{
					"members": []any{
						map[string]any{"name": "dev1", "role": "engineer"},
						map[string]any{"name": "dev2", "role": "manager"},
					},
				},
			},
		}

		_, err := rp.processRecursively(data, "teams[0].members[1].role", opSet, "director")
		if err != nil {
			t.Fatalf("error: %v", err)
		}

		members := data["teams"].([]any)[0].(map[string]any)["members"].([]any)
		if members[1].(map[string]any)["role"] != "director" {
			t.Error("role should be updated to director")
		}
	})

	t.Run("delete from mixed structure", func(t *testing.T) {
		data := map[string]any{
			"data": []any{
				map[string]any{
					"items": []any{"a", "b", "c"},
				},
			},
		}

		_, err := rp.processRecursively(data, "data[0].items[1]", opDelete, nil)
		if err != nil {
			t.Fatalf("error: %v", err)
		}

		items := data["data"].([]any)[0].(map[string]any)["items"].([]any)
		if !isDeletedMarker(items[1]) {
			t.Error("items[1] should be marked as deleted")
		}
	})

	t.Run("extract from mixed nested structure", func(t *testing.T) {
		data := map[string]any{
			"departments": []any{
				map[string]any{
					"teams": []any{
						map[string]any{"name": "Alpha", "lead": "Alice"},
						map[string]any{"name": "Beta", "lead": "Bob"},
					},
				},
			},
		}

		// engine parity: the root is an array, so the property segment "departments" no
		// longer broadcasts across it — the type error replaces the former collect.
		_, err := rp.processRecursively(data, "departments.teams{name}", opGet, nil)
		if err == nil {
			t.Fatal("want a type error for the property segment over the array root, got nil")
		}
	})
}

// ============================================================================
// Empty objects and arrays
// ============================================================================

func TestRecursiveProcessor_EmptyContainers(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	tests := []struct {
		name    string
		data    any
		path    string
		op      operation
		value   any
		wantErr bool
		check   func(t *testing.T, result any)
	}{
		{
			name:    "get from empty map returns error",
			data:    map[string]any{},
			path:    "key",
			op:      opGet,
			wantErr: true,
		},
		{
			name:    "get from empty array",
			data:    []any{},
			path:    "[0]",
			op:      opGet,
			wantErr: true, // out of bounds now returns ErrPathNotFound
		},
		{
			name: "slice empty array",
			data: []any{},
			path: "[0:3]",
			op:   opGet,
			check: func(t *testing.T, result any) {
				t.Helper()
				arr, ok := result.([]any)
				if !ok {
					t.Fatalf("expected []any, got %T", result)
				}
				if len(arr) != 0 {
					t.Errorf("len = %d, want 0", len(arr))
				}
			},
		},
		{
			name:  "set on empty map",
			data:  map[string]any{},
			path:  "newkey",
			op:    opSet,
			value: "val",
			check: func(t *testing.T, result any) {
				t.Helper()
				if result != "val" {
					t.Errorf("result = %v, want val", result)
				}
			},
		},
		{
			name: "extract from empty array",
			data: map[string]any{"items": []any{}},
			path: "items{name}",
			op:   opGet,
			check: func(t *testing.T, result any) {
				t.Helper()
				arr, ok := result.([]any)
				if !ok {
					t.Fatalf("expected []any, got %T", result)
				}
				if len(arr) != 0 {
					t.Errorf("len = %d, want 0", len(arr))
				}
			},
		},
		{
			name:    "delete from empty map is a no-op",
			data:    map[string]any{},
			path:    "key",
			op:      opDelete,
			wantErr: false, // no error, no result to check
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := rp.processRecursively(tt.data, tt.path, tt.op, tt.value)
			if (err != nil) != tt.wantErr {
				t.Errorf("error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.check != nil {
				tt.check(t, result)
			}
		})
	}
}

// ============================================================================
// Deep nesting traversal
// ============================================================================

func TestRecursiveProcessor_DeepNestingExtended(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	t.Run("6 levels deep", func(t *testing.T) {
		data := map[string]any{
			"l1": map[string]any{
				"l2": map[string]any{
					"l3": map[string]any{
						"l4": map[string]any{
							"l5": map[string]any{
								"l6": "found",
							},
						},
					},
				},
			},
		}

		result, err := rp.processRecursively(data, "l1.l2.l3.l4.l5.l6", opGet, nil)
		if err != nil {
			t.Fatalf("error: %v", err)
		}
		if result != "found" {
			t.Errorf("result = %v, want found", result)
		}
	})

	t.Run("deep with array nesting", func(t *testing.T) {
		data := map[string]any{
			"level1": []any{
				map[string]any{
					"level2": []any{
						map[string]any{
							"level3": "deep_value",
						},
					},
				},
			},
		}

		result, err := rp.processRecursively(data, "level1[0].level2[0].level3", opGet, nil)
		if err != nil {
			t.Fatalf("error: %v", err)
		}
		if result != "deep_value" {
			t.Errorf("result = %v, want deep_value", result)
		}
	})

	t.Run("deep set and verify", func(t *testing.T) {
		data := map[string]any{
			"a": map[string]any{
				"b": map[string]any{
					"c": map[string]any{
						"d": "old",
					},
				},
			},
		}

		_, err := rp.processRecursively(data, "a.b.c.d", opSet, "new")
		if err != nil {
			t.Fatalf("error: %v", err)
		}

		result, err := rp.processRecursively(data, "a.b.c.d", opGet, nil)
		if err != nil {
			t.Fatalf("error: %v", err)
		}
		if result != "new" {
			t.Errorf("result = %v, want new", result)
		}
	})

	t.Run("deep delete and verify", func(t *testing.T) {
		data := map[string]any{
			"x": map[string]any{
				"y": map[string]any{
					"z": "target",
				},
			},
		}

		_, err := rp.processRecursively(data, "x.y.z", opDelete, nil)
		if err != nil {
			t.Fatalf("error: %v", err)
		}

		inner := data["x"].(map[string]any)["y"].(map[string]any)
		if _, exists := inner["z"]; exists {
			t.Error("z should have been deleted")
		}
	})
}

// ============================================================================
// Array slice with step
// ============================================================================

// TestRecursiveProcessor_SliceWithStep and TestRecursiveProcessor_ArraySliceOnMap were
// folded into TestRecursiveProcessor_GetOperation_Table as exact-value rows .

// ============================================================================
// Error paths and type mismatches
// ============================================================================

func TestRecursiveProcessor_ErrorPaths(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	tests := []struct {
		name    string
		data    any
		path    string
		op      operation
		value   any
		wantErr bool
	}{
		{
			name:    "property access on non-container type",
			data:    "string_value",
			path:    "key",
			op:      opGet,
			wantErr: true, // engine parity: the compiled engine's ErrTypeMismatch, not a silent nil
		},
		{
			name:    "array index on string",
			data:    "string_value",
			path:    "[0]",
			op:      opGet,
			wantErr: true,
		},
		{
			name:    "set on non-container type",
			data:    42,
			path:    "key",
			op:      opSet,
			value:   "val",
			wantErr: true,
		},
		{
			name:    "out of bounds positive index",
			data:    []any{1, 2, 3},
			path:    "[100]",
			op:      opGet,
			wantErr: true, // returns ErrPathNotFound, matching errors.go's contract
		},
		{
			name:    "slice on non-array type",
			data:    map[string]any{"key": "value"},
			path:    "[0:1]",
			op:      opGet,
			wantErr: true, // engine parity: "cannot slice non-array", not a silent nil
		},
		{
			name:    "extract from non-container",
			data:    42,
			path:    "{field}",
			op:      opGet,
			wantErr: false, // Returns nil
		},
		{
			name:    "set property on array",
			data:    []any{1, 2, 3},
			path:    "key",
			op:      opSet,
			value:   "val",
			wantErr: true,
		},
		{
			name:    "set operation on existing path",
			data:    map[string]any{"key": "val"},
			path:    "key",
			op:      opSet,
			value:   "newval",
			wantErr: false,
		},
		{
			name:    "set out-of-bounds index without createPaths",
			data:    []any{1.0, 2.0, 3.0},
			path:    "[5]",
			op:      opSet,
			value:   9.0,
			wantErr: true,
		},
		{
			name:    "set index across a map with a non-array value",
			data:    map[string]any{"a": []any{1.0}, "b": 2.0},
			path:    "[0]",
			op:      opSet,
			value:   9.0,
			wantErr: true,
		},
		{
			name:    "delete missing non-last property is a no-op",
			data:    map[string]any{},
			path:    "missing.x",
			op:      opDelete,
			wantErr: false,
		},
		{
			name:    "delete slice on scalar value",
			data:    map[string]any{"x": 5.0},
			path:    "x[0:2]",
			op:      opDelete,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := rp.processRecursively(tt.data, tt.path, tt.op, tt.value)
			if (err != nil) != tt.wantErr {
				t.Errorf("error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// ============================================================================
// Distributed array operations
// ============================================================================

func TestRecursiveProcessor_DistributedArrayOps(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	t.Run("extract then index distributed", func(t *testing.T) {
		data := map[string]any{
			"users": []any{
				map[string]any{"name": "Alice"},
				map[string]any{"name": "Bob"},
			},
		}

		// {name} extracts names from the array, [0] takes the first element.
		result, err := rp.processRecursively(data, "users{name}[0]", opGet, nil)
		if err != nil {
			t.Fatalf("error: %v", err)
		}
		if result != "Alice" {
			t.Errorf("users{name}[0] = %#v, want \"Alice\"", result)
		}
	})

	t.Run("extract then slice", func(t *testing.T) {
		data := map[string]any{
			"items": []any{
				map[string]any{"vals": []any{1, 2, 3, 4, 5}},
				map[string]any{"vals": []any{6, 7, 8, 9, 10}},
			},
		}

		result, err := rp.processRecursively(data, "items{vals}[0:2]", opGet, nil)
		if err != nil {
			t.Fatalf("error: %v", err)
		}
		// Extraction collects the vals arrays; the slice applies to the COLLECTED array
		// (selecting 2 of 2 here), not to each element. The DELETE counterpart (slice applied
		// to each element's array) is pinned by TestRecursive_ExtractThenSlice.
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("result is %T, want []any", result)
		}
		if len(arr) != 2 {
			t.Fatalf("len = %d, want 2", len(arr))
		}
		first, ok := arr[0].([]any)
		if !ok || len(first) != 5 || first[0] != 1 {
			t.Errorf("arr[0] = %#v, want the unmodified [1 2 3 4 5]", arr[0])
		}
	})

	// "delete via extract then slice" moved to TestRecursive_ExtractThenSlice
	// (one home for the extract-then-slice DELETE
	// semantics, now pinned instead of accept-anything).
}

// ============================================================================
// Map traversal — applying operations across map values
// ============================================================================

func TestRecursiveProcessor_MapTraversal(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	t.Run("get array index across map values", func(t *testing.T) {
		data := map[string]any{
			"users": map[string]any{
				"alice": []any{100, 200, 300},
				"bob":   []any{400, 500, 600},
			},
		}

		result, err := rp.processRecursively(data, "users.alice[1]", opGet, nil)
		if err != nil {
			t.Fatalf("error: %v", err)
		}
		if result != 200 {
			t.Errorf("result = %v, want 200", result)
		}
	})

	t.Run("get property across all map values", func(t *testing.T) {
		data := map[string]any{
			"users": map[string]any{
				"u1": map[string]any{"name": "Alice", "age": 30},
				"u2": map[string]any{"name": "Bob", "age": 25},
			},
		}

		// Access "name" through "users" then each value
		result, err := rp.processRecursively(data, "users.u1.name", opGet, nil)
		if err != nil {
			t.Fatalf("error: %v", err)
		}
		if result != "Alice" {
			t.Errorf("result = %v, want Alice", result)
		}
	})
}

// ============================================================================
// combineErrors
// ============================================================================

func TestRecursiveProcessor_CombineErrors(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	t.Run("nil slice returns nil", func(t *testing.T) {
		err := rp.combineErrors(nil)
		if err != nil {
			t.Errorf("expected nil, got %v", err)
		}
	})

	t.Run("empty slice returns nil", func(t *testing.T) {
		err := rp.combineErrors([]error{})
		if err != nil {
			t.Errorf("expected nil, got %v", err)
		}
	})

	t.Run("single error", func(t *testing.T) {
		e := errors.New("test error")
		combined := rp.combineErrors([]error{e})
		if combined == nil {
			t.Error("expected non-nil error")
		}
		if combined.Error() != "test error" {
			t.Errorf("error = %v, want test error", combined)
		}
	})

	t.Run("multiple errors joined", func(t *testing.T) {
		e1 := errors.New("err1")
		e2 := errors.New("err2")
		combined := rp.combineErrors([]error{e1, e2})
		if combined == nil {
			t.Fatal("expected non-nil error")
		}
		// errors.Join produces multi-line error
		if !errors.Is(combined, e1) || !errors.Is(combined, e2) {
			t.Errorf("expected joined error containing both, got %v", combined)
		}
	})

	t.Run("nil errors filtered out", func(t *testing.T) {
		e := errors.New("real error")
		combined := rp.combineErrors([]error{nil, e, nil})
		if combined == nil {
			t.Fatal("expected non-nil error")
		}
		if !errors.Is(combined, e) {
			t.Errorf("expected error containing 'real error', got %v", combined)
		}
	})

	t.Run("all nil errors returns nil", func(t *testing.T) {
		combined := rp.combineErrors([]error{nil, nil, nil})
		if combined != nil {
			t.Errorf("expected nil, got %v", combined)
		}
	})
}

// ============================================================================
// shouldUseDistributedArrayOp
// ============================================================================

func TestRecursiveProcessor_ShouldUseDistributedArrayOp(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	tests := []struct {
		name      string
		container []any
		want      bool
	}{
		{
			name:      "empty array",
			container: []any{},
			want:      false,
		},
		{
			name:      "simple primitives",
			container: []any{1, 2, 3},
			want:      false,
		},
		{
			name:      "simple objects not distributed",
			container: []any{map[string]any{"a": 1}, map[string]any{"b": 2}},
			want:      false,
		},
		{
			name:      "triple nested pattern",
			container: []any{[]any{[]any{1}}},
			want:      true,
		},
		{
			name:      "arrays of objects",
			container: []any{[]any{map[string]any{"a": 1}}, []any{map[string]any{"b": 2}}},
			want:      true,
		},
		{
			name:      "mixed array and non-array",
			container: []any{[]any{1}, "string"},
			want:      false,
		},
		{
			name:      "arrays of primitives only",
			container: []any{[]any{1, 2}, []any{3, 4}},
			want:      false, // no objects inside
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := rp.shouldUseDistributedArrayOp(tt.container)
			if got != tt.want {
				t.Errorf("shouldUseDistributedArrayOp() = %v, want %v", got, tt.want)
			}
		})
	}
}

// ============================================================================
// findTargetArrayForDistributedOp
// ============================================================================

func TestRecursiveProcessor_FindTargetArray(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	tests := []struct {
		name  string
		input any
		want  int // expected length of result, -1 means nil
	}{
		{
			name:  "non-array returns nil",
			input: "string",
			want:  -1,
		},
		{
			name:  "simple array returns itself",
			input: []any{1, 2, 3},
			want:  3,
		},
		{
			name:  "single nested array unwraps",
			input: []any{[]any{map[string]any{"a": 1}, map[string]any{"b": 2}}},
			want:  2,
		},
		{
			name:  "single nested empty array",
			input: []any{[]any{}},
			want:  0,
		},
		{
			name:  "double nested array with objects",
			input: []any{[]any{[]any{map[string]any{"x": 1}}}},
			want:  1,
		},
		{
			name:  "single element not array",
			input: []any{"single"},
			want:  1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := rp.findTargetArrayForDistributedOp(tt.input, 0)
			if tt.want == -1 {
				if result != nil {
					t.Errorf("expected nil, got %v", result)
				}
				return
			}
			if result == nil {
				t.Fatalf("expected non-nil result with length %d", tt.want)
			}
			if len(result) != tt.want {
				t.Errorf("len(result) = %d, want %d", len(result), tt.want)
			}
		})
	}
}

// ============================================================================
// deepFlattenDistributedResults
// ============================================================================

func TestRecursiveProcessor_DeepFlatten(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	t.Run("flat values pass through", func(t *testing.T) {
		input := []any{"a", "b", "c"}
		result := rp.deepFlattenDistributedResults(input)
		if len(result) != 3 {
			t.Errorf("len = %d, want 3", len(result))
		}
	})

	t.Run("nested arrays are flattened one level", func(t *testing.T) {
		input := []any{[]any{"a", "b"}, []any{"c"}}
		result := rp.deepFlattenDistributedResults(input)
		if len(result) != 3 {
			t.Errorf("len = %d, want 3", len(result))
		}
	})

	t.Run("mixed nested and flat", func(t *testing.T) {
		input := []any{[]any{"x", "y"}, "z"}
		result := rp.deepFlattenDistributedResults(input)
		if len(result) != 3 {
			t.Errorf("len = %d, want 3", len(result))
		}
	})

	t.Run("empty input", func(t *testing.T) {
		result := rp.deepFlattenDistributedResults([]any{})
		if len(result) != 0 {
			t.Errorf("len = %d, want 0", len(result))
		}
	})
}

// ============================================================================
// deepFlattenResults (recursive variant)
// ============================================================================

func TestRecursiveProcessor_DeepFlattenResults(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	t.Run("deeply nested arrays", func(t *testing.T) {
		input := []any{
			[]any{
				[]any{1, 2},
				[]any{3},
			},
			4,
		}
		var flattened []any
		rp.deepFlattenResults(input, &flattened, 0)
		if len(flattened) != 4 {
			t.Errorf("len = %d, want 4", len(flattened))
		}
		expected := []any{1, 2, 3, 4}
		for i, v := range flattened {
			if v != expected[i] {
				t.Errorf("flattened[%d] = %v, want %v", i, v, expected[i])
			}
		}
	})

	t.Run("no nesting", func(t *testing.T) {
		input := []any{"a", "b"}
		var flattened []any
		rp.deepFlattenResults(input, &flattened, 0)
		if len(flattened) != 2 {
			t.Errorf("len = %d, want 2", len(flattened))
		}
	})
}

// ============================================================================
// extractMultipleFieldsFromMap
// ============================================================================

func TestRecursiveProcessor_ExtractMultipleFieldsFromMap(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	tests := []struct {
		name   string
		source map[string]any
		fields []string
		want   map[string]any
	}{
		{
			name:   "extract existing fields",
			source: map[string]any{"a": 1, "b": 2, "c": 3},
			fields: []string{"a", "c"},
			want:   map[string]any{"a": 1, "c": 3},
		},
		{
			name:   "extract with missing field",
			source: map[string]any{"a": 1},
			fields: []string{"a", "missing"},
			want:   map[string]any{"a": 1},
		},
		{
			name:   "all fields missing returns nil",
			source: map[string]any{"x": 1},
			fields: []string{"a", "b"},
			want:   nil,
		},
		{
			name:   "empty field name skipped",
			source: map[string]any{"a": 1, "": "empty"},
			fields: []string{"a", ""},
			want:   map[string]any{"a": 1},
		},
		// Rows folded from TestRecursiveProcessor_ExtractMultipleFieldsFromMap_EdgeCases .
		{
			name:   "empty source map returns nil",
			source: map[string]any{},
			fields: []string{"a"},
			want:   nil,
		},
		{
			name:   "all empty field names returns nil",
			source: map[string]any{"a": 1},
			fields: []string{"", ""},
			want:   nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := rp.extractMultipleFieldsFromMap(tt.source, tt.fields)
			if tt.want == nil {
				if result != nil {
					t.Errorf("expected nil, got %v", result)
				}
				return
			}
			if len(result) != len(tt.want) {
				t.Fatalf("len = %d, want %d", len(result), len(tt.want))
			}
			for k, v := range tt.want {
				if result[k] != v {
					t.Errorf("result[%s] = %v, want %v", k, result[k], v)
				}
			}
		})
	}
}

// ============================================================================
// Property segment on non-object types
// ============================================================================

// TestRecursiveProcessor_SegmentOnNonContainer covers applying a property or wildcard segment
// to a non-container value (an int): Get returns nil, Set returns an error. Previously split
// across PropertySegmentNonContainer and WildcardOnNonContainer; consolidated into one table.
func TestRecursiveProcessor_SegmentOnNonContainer(t *testing.T) {
	_, rp := helperRP(t)

	tests := []struct {
		name    string
		path    string
		op      operation
		value   any
		wantErr bool
		wantNil bool
	}{
		{"property get on int", "key", opGet, nil, true, true}, // engine parity: ErrTypeMismatch, not a silent nil
		{"property set on int", "key", opSet, "val", true, false},
		{"wildcard get on int", "*", opGet, nil, true, true}, // engine parity: "wildcard requires array or object"
		{"wildcard set on int", "*", opSet, "val", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := rp.processRecursively(42, tt.path, tt.op, tt.value)
			if tt.wantErr && err == nil {
				t.Error("expected error for segment access on int")
			}
			if !tt.wantErr && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if tt.wantNil && result != nil {
				t.Errorf("expected nil result, got %v", result)
			}
		})
	}
}

// ============================================================================
// Array slice segment on non-array types
// (TestRecursiveProcessor_ArraySliceOnMap folded into GetOperation_Table)
// ============================================================================

// ============================================================================
// extractMultipleFieldsFromMap edge cases
// (TestRecursiveProcessor_ExtractMultipleFieldsFromMap_EdgeCases folded into the main
// table below)
// ============================================================================

// ============================================================================
// compareResults reports want/got mismatches via the shared equalValues
// comparator (iterator_test.go): composites compare with reflect.DeepEqual —
// the former hand-rolled map branch compared values with == on interface
// values, which panicked on nested composites.
// ============================================================================

func compareResults(t *testing.T, want, got any) {
	t.Helper()
	if !equalValues(want, got) {
		t.Errorf("want %#v (%T), got %#v (%T)", want, want, got, got)
	}
}

// ============================================================================
// Additional recursive coverage tests — package-level Get/Set/Delete paths
// ============================================================================

// TestRecursiveProcessor_DistributedArrayIndex tests
// handleArrayIndexSegmentUnified distributed paths
func TestRecursiveProcessor_DistributedArrayIndex(t *testing.T) {
	t.Run("get from array of arrays", func(t *testing.T) {
		json := `{"matrix":[[1,2],[3,4],[5,6]]}`
		result, err := Get(json, "matrix[0]")
		if err != nil {
			t.Fatalf("Get error: %v", err)
		}
		// Plain indexing: the first sub-array itself.
		sub, ok := result.([]any)
		if !ok || len(sub) != 2 || sub[0] != 1.0 || sub[1] != 2.0 {
			t.Errorf("matrix[0] = %#v, want [1 2]", result)
		}
	})

	t.Run("set in distributed array", func(t *testing.T) {
		json := `{"matrix":[[1,2],[3,4]]}`
		result, err := Set(json, "matrix[0]", 99)
		if err != nil {
			t.Fatalf("Set error: %v", err)
		}
		assertJSONEqual(t, `{"matrix":[99,[3,4]]}`, result)
	})

	t.Run("index on map values is a type error (broadcast removed)", func(t *testing.T) {
		json := `{"data":{"a":[1,2],"b":[3,4]}}`
		_, err := Get(json, "data[0]")
		if !errors.Is(err, ErrTypeMismatch) {
			t.Fatalf("Get data[0] err = %v, want ErrTypeMismatch (cannot access index on non-array)", err)
		}
	})

	t.Run("nested-array index reads plainly (navigator parity)", func(t *testing.T) {
		// AUDIT-003 parity: a pure property/index path has no collection producer, so the
		// path-shape gate keeps the index segment OFF the distributed arm even when the
		// container shape (every sub-array containing an object) matches the heuristic.
		// Get("matrix[1]") returns the second sub-array itself — the same value GetCompiled
		// returns — instead of the former distributed row collection ([{"v":3}] with the OOB
		// sub-array silently skipped). Set keeps resolving the simple path through the plain
		// fast path (unchanged pin).
		json := `{"matrix":[[{"v":1}],[{"v":2},{"v":3}]]}`

		result, err := Get(json, "matrix[1]")
		if err != nil {
			t.Fatalf("Get error: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("result is %T, want []any", result)
		}
		if len(arr) != 2 || !equalValues(arr[1].(map[string]any)["v"], float64(3)) {
			t.Errorf("matrix[1] = %#v, want the whole second sub-array [{v:2},{v:3}]", result)
		}

		// Out-of-bounds on a pure path surfaces the navigator's verdict instead of the
		// former silent empty collection.
		if _, err := Get(json, "matrix[9]"); !errors.Is(err, ErrPathNotFound) {
			t.Errorf("Get matrix[9] err = %v, want ErrPathNotFound", err)
		}

		set, err := Set(json, "matrix[1]", 99)
		if err != nil {
			t.Fatalf("Set error: %v", err)
		}
		assertJSONEqual(t, `{"matrix":[[{"v":1}],99]}`, set)
	})
}

// TestRecursiveProcessor_WildcardOps folds the former TestRecursiveProcessor_WildcardArray
// and TestRecursiveProcessor_WildcardMap into one exact-output table  over
// handleWildcardSegmentUnified: every Get row asserts values, not just length, and the
// formerly result-discarded array delete pins the emptied container.
func TestRecursiveProcessor_WildcardOps(t *testing.T) {
	tests := []struct {
		name  string
		op    string // "get" | "set" | "delete"
		json  string
		path  string
		value any // set rows only
		want  string
	}{
		{name: "array get all elements", op: "get", json: `{"items":[1,2,3]}`, path: "items[*]", want: `[1,2,3]`},
		{name: "array set all elements", op: "set", json: `{"items":[1,2,3]}`, path: "items[*]", value: 0, want: `{"items":[0,0,0]}`},
		{name: "array delete all elements", op: "delete", json: `{"items":[1,2,3]}`, path: "items[*]", want: `{"items":[]}`},
		{name: "array wildcard with nested path", op: "get", json: `{"items":[{"x":1},{"x":2}]}`, path: "items[*].x", want: `[1,2]`},
		{name: "map get all values", op: "get", json: `{"data":{"a":1,"b":2}}`, path: "data[*]", want: `[1,2]`},
		{name: "map set all values", op: "set", json: `{"data":{"a":1,"b":2}}`, path: "data[*]", value: 9, want: `{"data":{"a":9,"b":9}}`},
		{name: "map delete all values", op: "delete", json: `{"data":{"a":1,"b":2}}`, path: "data[*]", want: `{"data":{}}`},
		{name: "map wildcard with nested path", op: "get", json: `{"outer":{"a":{"x":1},"b":{"x":2}}}`, path: "outer[*].x", want: `[1,2]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var result string
			var err error
			switch tt.op {
			case "get":
				var v any
				v, err = Get(tt.json, tt.path)
				if err == nil {
					result = mustMarshalForTest(t, v)
				}
			case "set":
				result, err = Set(tt.json, tt.path, tt.value)
			case "delete":
				result, err = Delete(tt.json, tt.path)
			}
			if err != nil {
				t.Fatalf("%s error: %v", tt.op, err)
			}
			assertJSONEqual(t, tt.want, result)
		})
	}
}

// TestRecursiveProcessor_ExtractThenSlice pins the DELETE semantics of the {extract}[slice]
// pattern (handleExtractThenSliceDelete): the slice applies to EACH element's extracted array —
// not to the collected array, which is the Get semantics pinned
// in TestRecursiveProcessor_DistributedArrayOps. (The former "extract and slice from array" Get
// row here was a len==2-only duplicate of that collected-array pin.) A scalar extracted field
// is skipped silently: the per-element delete only applies when the extracted value is an array.
func TestRecursiveProcessor_ExtractThenSlice(t *testing.T) {
	t.Run("delete slice removes the range from each extracted array", func(t *testing.T) {
		json := `{"items":[{"tags":["a","b","c"]},{"tags":["d","e"]}]}`
		result, err := Delete(json, "items{tags}[0:1]")
		if err != nil {
			t.Fatalf("Delete error: %v", err)
		}
		want := `{"items":[{"tags":["b","c"]},{"tags":["e"]}]}`
		assertJSONEqual(t, want, result)
	})

	t.Run("delete slice on scalar extracted field is a no-op", func(t *testing.T) {
		json := `{"items":[{"name":"a","v":1},{"name":"b","v":2}]}`
		result, err := Delete(json, "items.{name}[0:1]")
		if err != nil {
			t.Fatalf("Delete error: %v", err)
		}
		// "name" is a scalar, not an array: handleExtractThenSliceDelete skips
		// it, so the document must come back unchanged.
		assertJSONEqual(t, json, result)
	})
}

// ============================================================================
// RECURSIVE BOUNDARY TESTS (merged from operations_boundary_test.go)
// Defensive-branch coverage for recursive.go via the public Set/Get/Delete API.
// ============================================================================

// TestRecursiveProcessor_ArrayIndex_Boundary exercises handleArrayIndexSegmentUnified /
// handleArraySliceSegmentUnified defensive branches.
func TestRecursiveProcessor_ArrayIndex_Boundary(t *testing.T) {
	t.Run("index_on_map_no_panic", func(t *testing.T) {
		// engine parity: an array index over a map of scalars reports the compiled engine's
		// "cannot access index on non-array" — no panic, no silent empty collection.
		v, err := Get(`{"a":1}`, "[0]")
		if !errors.Is(err, ErrTypeMismatch) {
			t.Fatalf("Get [0] over map err = %v, want ErrTypeMismatch", err)
		}
		if v != nil {
			t.Errorf("expected nil result, got %#v", v)
		}
	})
	// The former oob_index_extends_with_createPaths subtest was deleted in the
	// dedupe — a[5] extension is pinned exactly (three times over) by TestSetArrayExtension.
	t.Run("slice_delete", func(t *testing.T) {
		r, err := Delete(`{"a":[1,2,3]}`, "a[0:1]")
		if err != nil {
			t.Fatalf("Delete err: %v", err)
		}
		v, _ := Get(r, "a")
		arr, ok := v.([]any)
		if !ok || len(arr) != 2 || arr[0] != float64(2) || arr[1] != float64(3) {
			t.Errorf("after slice delete got %v, want [2 3]", v)
		}
	})
	t.Run("distributed_oob_set_extends_with_nulls", func(t *testing.T) {
		// Distributed set on a slice with an OOB index extends with nulls
		// rather than panicking or erroring.
		result, err := Set(`{"items":[[1,2],[3,4]]}`, "items[5]", 99)
		if err != nil {
			t.Fatalf("OOB distributed set: %v", err)
		}
		want := `{"items":[[1,2],[3,4],null,null,null,99]}`
		if result != want {
			t.Errorf("OOB distributed set = %s, want %s", result, want)
		}
	})
}

// TestRecursiveProcessor_SliceEdges pins PerformArraySlice-backed slice semantics
// on the recursive engine: a negative start counts from the end, an inverted (start>end) range
// yields an empty — but non-nil — array ("matched nothing", distinct from a nil "path not
// found"), a step larger than the array visits only the first index in range, and a wildcard
// on an empty array returns that empty array without error.
func TestRecursiveProcessor_SliceEdges(t *testing.T) {
	t.Run("negative start slice counts from the end", func(t *testing.T) {
		result, err := Get(`{"a":[1,2,3,4,5]}`, "a[-2:]")
		if err != nil {
			t.Fatalf("Get err: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("result is %T, want []any", result)
		}
		if len(arr) != 2 || !equalValues(arr, []any{float64(4), float64(5)}) {
			t.Errorf("a[-2:] = %#v, want [4 5]", result)
		}
	})

	t.Run("inverted range yields empty non-nil array", func(t *testing.T) {
		result, err := Get(`{"a":[1,2,3,4,5]}`, "a[3:1]")
		if err != nil {
			t.Fatalf("Get err: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("result is %T, want []any (not nil)", result)
		}
		if len(arr) != 0 {
			t.Errorf("a[3:1] = %#v, want an empty array", result)
		}
	})

	t.Run("step larger than array visits first index in range", func(t *testing.T) {
		result, err := Get(`{"a":[1,2,3,4,5]}`, "a[0:10:100]")
		if err != nil {
			t.Fatalf("Get err: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("result is %T, want []any", result)
		}
		if len(arr) != 1 || !equalValues(arr, []any{float64(1)}) {
			t.Errorf("a[0:10:100] = %#v, want [1]", result)
		}
	})

	t.Run("wildcard on empty array returns empty array", func(t *testing.T) {
		result, err := Get(`{"a":[]}`, "a[*]")
		if err != nil {
			t.Fatalf("Get err: %v", err)
		}
		arr, ok := result.([]any)
		if !ok {
			t.Fatalf("result is %T, want []any (not nil)", result)
		}
		if len(arr) != 0 {
			t.Errorf("a[*] on empty array = %#v, want an empty array", result)
		}
	})
}

// TestRecursiveProcessor_Extract_Boundary exercises handleMultiFieldExtractSegment /
// handleExtractThenSlice defensive branches.
func TestRecursiveProcessor_Extract_Boundary(t *testing.T) {
	t.Run("multifield_delete", func(t *testing.T) {
		r, err := Delete(`{"users":[{"id":1,"name":"a","x":2}]}`, "users.{id,name}")
		if err != nil {
			t.Fatalf("Delete err: %v", err)
		}
		x, _ := Get(r, "users[0].x")
		if x != float64(2) {
			t.Errorf("x should be preserved, got %v", x)
		}
		id, _ := Get(r, "users[0].id")
		if id != nil {
			t.Errorf("id should be deleted, got %v", id)
		}
	})
	t.Run("multifield_set_with_map", func(t *testing.T) {
		r, err := Set(`{"users":[{"id":1}]}`, "users.{id,name}", map[string]any{"id": 2, "name": "b"})
		if err != nil {
			t.Fatalf("Set err: %v", err)
		}
		id, _ := Get(r, "users[0].id")
		name, _ := Get(r, "users[0].name")
		if id != float64(2) || name != "b" {
			t.Errorf("got id=%v name=%v, want 2/b", id, name)
		}
	})
	t.Run("extract_set_non_map_value", func(t *testing.T) {
		// Setting an extract with a non-map scalar completes without panicking;
		// the branch is exercised regardless of how the scalar is applied.
		if _, err := Set(`{"users":[{"id":1}]}`, "users.{id}", "not a map"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("extract_then_slice_on_non_container", func(t *testing.T) {
		// {extract}[slice] on a non-container (JSON number) must not panic: it surfaces
		// the extract type error (the former body discarded both results, so only the
		// no-panic half was pinned).
		v, err := Get("42", "{tags}[0:1]")
		if err == nil {
			t.Errorf("expected the extract type error, got result %v", v)
		} else if !strings.Contains(err.Error(), "cannot extract from type") {
			t.Errorf("err = %v, want the cannot-extract-from-type error", err)
		}
	})
	t.Run("extract_then_slice_set", func(t *testing.T) {
		r, err := Set(`{"items":[{"tags":["a","b"]}]}`, "items{tags}[0:1]", "x")
		if err != nil {
			t.Fatalf("Set err: %v", err)
		}
		v, _ := Get(r, "items[0].tags")
		arr, ok := v.([]any)
		if !ok || len(arr) == 0 || arr[0] != "x" {
			t.Errorf("extract-then-slice set got %v, want first element x", v)
		}
	})
}

// TestRecursiveProcessor_EmptyPath_Boundary exercises processRecursivelyWithOptions empty-path
// handling (recursive.go): Set with an empty path replaces the whole document; Delete
// with an empty path must still error.
func TestRecursiveProcessor_EmptyPath_Boundary(t *testing.T) {
	result, err := Set(`{"a":1}`, "", 99)
	if err != nil {
		t.Fatalf("expected root Set to replace the document, got error: %v", err)
	}
	assertJSONEqual(t, `99`, result)
	if _, err := Delete(`{"a":1}`, ""); err == nil {
		t.Error("expected error for Delete with empty path")
	}
}

// TestRecursiveProcessor_WildcardSliceOps pins the distributed (wildcard-parented) slice
// semantics of the recursive engine via the public API: Get collects a slice per row, Set/Delete
// write per row, a property tail after the slice resolves against the sliced rows, and an index
// tail fails on the sliced element type. Complements
// TestDistributedSlice_SetDeleteTailRejected, which pins the write-back rejection
// for the extraction-result (object-distributed) shape.
func TestRecursiveProcessor_WildcardSliceOps(t *testing.T) {
	const doc = `{"m":[[1,2],[3,4]]}`
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	t.Run("get slices each row", func(t *testing.T) {
		got, err := p.Get(doc, "m[*][0:1]")
		if err != nil {
			t.Fatalf("Get m[*][0:1]: %v", err)
		}
		results, ok := got.([]any)
		if !ok || len(results) != 2 {
			t.Fatalf("result = %v (%T), want 2 collected rows", got, got)
		}
		first, ok := results[0].([]any)
		if !ok || len(first) != 1 || first[0] != float64(1) {
			t.Errorf("row 0 = %v, want [1]", results[0])
		}
	})

	t.Run("set writes each row slice", func(t *testing.T) {
		out, err := p.Set(doc, "m[*][0:1]", 9)
		if err != nil {
			t.Fatalf("Set m[*][0:1]: %v", err)
		}
		assertJSONEqual(t, `{"m":[[9,2],[9,4]]}`, out)
	})

	t.Run("delete trims each row slice", func(t *testing.T) {
		out, err := p.Delete(doc, "m[*][0:1]")
		if err != nil {
			t.Fatalf("Delete m[*][0:1]: %v", err)
		}
		assertJSONEqual(t, `{"m":[[2],[4]]}`, out)
	})

	t.Run("property tail after slice skips non-matching rows", func(t *testing.T) {
		const doc2 = `{"m":[[{"v":1},{"v":2}],[{"v":3},{"v":4}]]}`
		// m[*][0:1] slices each row to its first element; the .v tail then fails on those
		// scalar rows, and under the wildcard the failing element is SKIPPED — the collected
		// result is empty, not an error (verified verdict, engine parity).
		got, err := p.Get(doc2, "m[*][0:1].v")
		if err != nil {
			t.Fatalf("Get m[*][0:1].v: %v", err)
		}
		results, ok := got.([]any)
		if !ok || len(results) != 0 {
			t.Fatalf("result = %v, want an empty collected slice (failing rows skipped)", got)
		}
	})

	t.Run("index tail after slice hits element type", func(t *testing.T) {
		if _, err := p.Set(doc, "m[*][0:1][0]", 5); err == nil {
			t.Fatal("index tail on sliced scalar rows must error")
		}
	})
}

// TestDistributedSlice_SetDeleteTailRejected pins the extraction-result (object-distributed)
// shape's write-back rejection: a container shaped like an extraction wrapper routes the slice
// to the distributed arm, whose per-row PerformArraySlice copies have no parent write-back —
// a Set/Delete bracket tail after that slice is rejected, while Get keeps full tail recursion.
func TestDistributedSlice_SetDeleteTailRejected(t *testing.T) {
	const doc = `[[[1,2]]]`

	if _, err := Set(doc, "[0:1][0]", 99); err == nil {
		t.Fatal("Set bracket tail after a distributed slice must be rejected")
	}
	if _, err := Delete(doc, "[0:1][0]"); err == nil {
		t.Fatal("Delete bracket tail after a distributed slice must be rejected")
	}

	got, err := Get(doc, "[0:1][0]")
	if err != nil {
		t.Fatalf("Get bracket tail after a distributed slice: %v", err)
	}
	if got == nil {
		t.Fatal("Get bracket tail after a distributed slice returned nil")
	}
}

// ============================================================================
// boundary arms: create-path security limits, distributed-array
// contracts, flat-extract two-phase flow, extract-then-index deletes.
// ============================================================================

// TestRecursiveProcessor_CreatePathLimits pins the create-path security
// guards of handlePropertySegmentUnified: the per-allocation
// maxArrayExtension cap for index and slice segments, the negative-index
// allocation clamp, slice-end sizing, and the operation-wide aggregated
// budget that a wildcard fan-out cannot exceed.
func TestRecursiveProcessor_CreatePathLimits(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	t.Run("index create over maxArrayExtension is a size limit error", func(t *testing.T) {
		_, err := rp.processRecursivelyWithOptions(map[string]any{}, "a.[1000001]", opSet, "v", true)
		if !errors.Is(err, ErrSizeLimit) {
			t.Errorf("err = %v, want ErrSizeLimit", err)
		}
	})

	t.Run("slice create over maxArrayExtension is a size limit error", func(t *testing.T) {
		_, err := rp.processRecursivelyWithOptions(map[string]any{}, "a.[0:1000001]", opSet, "v", true)
		if !errors.Is(err, ErrSizeLimit) {
			t.Errorf("err = %v, want ErrSizeLimit", err)
		}
	})

	t.Run("negative index create clamps allocation to one element", func(t *testing.T) {
		data := map[string]any{}
		// a.[-2] allocates a 1-element array (requiredSize clamp), then the index itself is out
		// of bounds for that array.
		if _, err := rp.processRecursivelyWithOptions(data, "a.[-2]", opSet, "v", true); err == nil {
			t.Fatal("expected out-of-bounds error after the clamped allocation")
		}
		arr, ok := data["a"].([]any)
		if !ok || len(arr) != 1 {
			t.Errorf("data[a] = %#v, want a 1-element array", data["a"])
		}
	})

	t.Run("open slice create allocates a single element and sets it", func(t *testing.T) {
		data := map[string]any{}
		if _, err := rp.processRecursivelyWithOptions(data, "a.[:]", opSet, "v", true); err != nil {
			t.Fatalf("Set a.[:]: %v", err)
		}
		arr, ok := data["a"].([]any)
		if !ok || len(arr) != 1 || arr[0] != "v" {
			t.Errorf("data[a] = %#v, want [v]", data["a"])
		}
	})

	t.Run("slice create sizes the array to the slice end", func(t *testing.T) {
		data := map[string]any{}
		if _, err := rp.processRecursivelyWithOptions(data, "a.[2:5]", opSet, "v", true); err != nil {
			t.Fatalf("Set a.[2:5]: %v", err)
		}
		arr, ok := data["a"].([]any)
		if !ok || len(arr) != 5 {
			t.Fatalf("data[a] = %#v, want a 5-element array", data["a"])
		}
		if arr[0] != nil || arr[1] != nil {
			t.Errorf("arr[0:2] = %v/%v, want untouched nils", arr[0], arr[1])
		}
		for i := 2; i < 5; i++ {
			if arr[i] != "v" {
				t.Errorf("arr[%d] = %v, want v", i, arr[i])
			}
		}
	})

	t.Run("wildcard fan-out exhausts the aggregated create budget", func(t *testing.T) {
		// Each row allocates a ceiling-sized array (100000 elements — the largest index the
		// per-extension MaxArrayElements bound allows: x[99999] pre-sizes index+1); the
		// eleventh allocation must trip the operation-wide budget
		// (SECURITY: bounds memory amplification across fan-out).
		items := make([]any, 12)
		for i := range items {
			items[i] = map[string]any{}
		}
		data := map[string]any{"items": items}
		_, err := rp.processRecursivelyWithOptions(data, "items[*].x[99999]", opSet, "v", true)
		if err == nil || !strings.Contains(err.Error(), "aggregated create-path allocation exceeds") {
			t.Errorf("err = %v, want aggregated budget rejection", err)
		}
	})

	t.Run("wildcard fan-out over the per-extension ceiling rejects", func(t *testing.T) {
		// x[999999] pre-sizes 1000000 elements — past the MaxArrayElements ceiling even
		// though it is within the legacy maxArrayExtension hard cap. The FIRST row must
		// reject (the policy bound fires before the aggregated budget).
		data := map[string]any{"items": []any{map[string]any{}, map[string]any{}}}
		_, err := rp.processRecursivelyWithOptions(data, "items[*].x[999999]", opSet, "v", true)
		if err == nil || !errors.Is(err, ErrSizeLimit) {
			t.Errorf("err = %v, want ErrSizeLimit ceiling rejection", err)
		}
	})
}

// TestRecursiveProcessor_DistributedContracts pins the distributed array-op arms
// of handleArrayIndexSegmentUnified / handleArraySliceSegmentUnified. AUDIT-003 added the
// path-shape gate: distribution now requires a collection producer (wildcard/extract/slice/
// recursive/filter) somewhere in the path, so pure property/index paths — leading [0] on the
// engine route included — read and write PLAINLY (navigator parity for Get, walker parity for
// SetFromParsed); the former engine-level fan-out pins on the pure leading-index shape were
// the divergence the gate removes. The collection-route arms below pin what the gate keeps.
// Write rows go through the engine directly: the processor-level fast path intercepts
// simple write paths before the recursive engine sees them.
func TestRecursiveProcessor_DistributedContracts(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	// Arrays-of-objects — the shape shouldUseDistributedArrayOp classifies
	// as an extraction result.
	newDoc := func() []any {
		return []any{
			[]any{map[string]any{"a": 1.0}, map[string]any{"a": 2.0}},
			[]any{map[string]any{"b": 3.0}},
		}
	}

	t.Run("plain index tail is a type error; wildcard tail keeps hits", func(t *testing.T) {
		// engine parity: a PLAIN index selection ([0]) no longer broadcasts the tail across
		// the selected row — ".a" over the row (an array) reports the type error. The
		// skip-misses contract survives under the wildcard form.
		_, err := rp.processRecursivelyWithOptions(newDoc(), "[0].a", opGet, nil, false)
		if err == nil {
			t.Fatal("Get [0].a: want a type error (property tail over non-object), got nil")
		}

		got, err := rp.processRecursivelyWithOptions(
			[]any{map[string]any{"a": 1.0}, map[string]any{"b": 3.0}}, "[*].a", opGet, nil, false)
		if err != nil {
			t.Fatalf("Get [*].a: %v", err)
		}
		results, ok := got.([]any)
		if !ok || len(results) != 1 || results[0] != float64(1) {
			t.Errorf("result = %v, want [1] (the b-only row skipped)", got)
		}
	})

	t.Run("pure leading index write replaces the outer slot", func(t *testing.T) {
		// AUDIT-003 parity: a pure leading-index path has no collection producer, so the
		// engine no longer fans the write across every inner array — SetFromParsed("[0]")
		// now lands like Set("m[0]") does through the walker's plain fast path (the
		// TestRecursiveProcessor_DistributedArrayIndex pin).
		data := newDoc()
		if _, err := rp.processRecursivelyWithOptions(data, "[0]", opSet, 9.0, false); err != nil {
			t.Fatalf("Set [0]: %v", err)
		}
		if data[0] != 9.0 {
			t.Errorf("data[0] = %#v, want 9 (outer slot replaced)", data[0])
		}
		row1, ok := data[1].([]any)
		if !ok || row1[0].(map[string]any)["b"] != float64(3) {
			t.Errorf("data[1] = %#v, want the untouched [{b:3}] row", data[1])
		}
	})

	t.Run("pure leading index delete marks the outer slot", func(t *testing.T) {
		data := newDoc()
		if _, err := rp.processRecursivelyWithOptions(data, "[0]", opDelete, nil, false); err != nil {
			t.Fatalf("Delete [0]: %v", err)
		}
		if data[0] != deletedMarker {
			t.Errorf("data[0] = %#v, want the deleted marker on the outer slot", data[0])
		}
		if _, ok := data[1].([]any); !ok {
			t.Errorf("data[1] = %#v, want the untouched inner array", data[1])
		}
	})

	t.Run("set out-of-bounds surfaces the combined error", func(t *testing.T) {
		if _, err := rp.processRecursivelyWithOptions(newDoc(), "[5]", opSet, 9.0, false); err == nil {
			t.Fatal("Set [5] must error on every inner array")
		}
	})

	t.Run("distributed slice get slices each inner array", func(t *testing.T) {
		got, err := rp.processRecursivelyWithOptions(newDoc(), "[:]", opGet, nil, false)
		if err != nil {
			t.Fatalf("Get [:]: %v", err)
		}
		rows, ok := got.([]any)
		if !ok || len(rows) != 2 {
			t.Fatalf("Get [:] result = %#v, want both rows", got)
		}
		row0, ok := rows[0].([]any)
		if !ok || len(row0) != 2 {
			t.Errorf("row 0 = %#v, want the full inner array", rows[0])
		}

		got, err = rp.processRecursivelyWithOptions(newDoc(), "[0:1]", opGet, nil, false)
		if err != nil {
			t.Fatalf("Get [0:1]: %v", err)
		}
		rows, ok = got.([]any)
		if !ok || len(rows) != 2 {
			t.Fatalf("Get [0:1] result = %#v, want both rows", got)
		}
		head, ok := rows[0].([]any)
		if !ok || len(head) != 1 {
			t.Fatalf("row 0 = %#v, want a single-element slice", rows[0])
		}
		elem, ok := head[0].(map[string]any)
		if !ok || elem["a"] != float64(1) {
			t.Errorf("row 0 head = %#v, want [{a:1}]", head)
		}

		// Step form (non-unit step routes through the stride-aware path).
		if _, err := rp.processRecursivelyWithOptions(newDoc(), "[0:2:1]", opGet, nil, false); err != nil {
			t.Errorf("Get [0:2:1]: %v", err)
		}
	})

	t.Run("distributed slice set and delete are rejected", func(t *testing.T) {
		if _, err := rp.processRecursivelyWithOptions(newDoc(), "[0:1]", opSet, 9.0, false); err == nil {
			t.Fatal("distributed slice Set must be rejected")
		}
		if _, err := rp.processRecursivelyWithOptions(newDoc(), "[0:1]", opDelete, nil, false); err == nil {
			t.Fatal("distributed slice Delete must be rejected")
		}
	})

	t.Run("out-of-bounds tail after distributed slice collects nothing", func(t *testing.T) {
		// Per-row tail errors are collected and dropped for Get: the result
		// is what was collected, not a failure.
		got, err := rp.processRecursivelyWithOptions(newDoc(), "[0:1][5]", opGet, nil, false)
		if err != nil {
			t.Fatalf("Get [0:1][5]: %v", err)
		}
		results, ok := got.([]any)
		if !ok || len(results) != 0 {
			t.Errorf("result = %#v, want an empty collection", got)
		}
	})
}

// TestRecursiveProcessor_FlatTwoPhase pins runFlatExtractTwoPhase, entered when a {flat:...}
// extract is followed by more segments: phase-1 error propagation, the non-array phase-1 result
// arm, the flat scalar append, and cross-row array flattening
// before the post-flat segments apply.
func TestRecursiveProcessor_FlatTwoPhase(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	t.Run("flat scalar field then index", func(t *testing.T) {
		doc := `{"users":[{"name":"A"},{"name":"B"}]}`
		got, err := p.Get(doc, "users{flat:name}.[0]")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got != "A" {
			t.Errorf("result = %#v, want \"A\"", got)
		}
	})

	t.Run("phase-1 error propagates", func(t *testing.T) {
		if _, err := p.Get(`{}`, "users{flat:name}.[0]"); !errors.Is(err, ErrPathNotFound) {
			t.Errorf("err = %v, want ErrPathNotFound", err)
		}
	})

	t.Run("non-array phase-1 result wraps before phase-2", func(t *testing.T) {
		got, err := p.Get(`{"user":{"name":"A"}}`, "user{flat:name}.[0]")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got != "A" {
			t.Errorf("result = %#v, want \"A\"", got)
		}
	})

	t.Run("flat array fields flatten across rows", func(t *testing.T) {
		doc := `{"users":[{"tags":["x","y"]},{"tags":["z"]}]}`
		got, err := p.Get(doc, "users{flat:tags}.[0]")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got != "x" {
			t.Errorf("result = %#v, want \"x\" (flattened then indexed)", got)
		}
	})
}

// TestRecursiveProcessor_ExtractIndexedDelete pins the Delete contract for {field}[index]:
// on an array-valued extracted field the index deletes from the extracted array; on a scalar
// field the field itself is removed.
func TestRecursiveProcessor_ExtractIndexedDelete(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	t.Run("array field: index deletes from the extracted array", func(t *testing.T) {
		out, err := p.Delete(`{"items":[{"tags":["a","b","c"]}]}`, "items{tags}[0]")
		if err != nil {
			t.Fatalf("Delete items{tags}[0]: %v", err)
		}
		assertJSONEqual(t, `{"items":[{"tags":["b","c"]}]}`, out)
	})

	t.Run("scalar field: the field itself is removed", func(t *testing.T) {
		out, err := p.Delete(`{"items":[{"name":"a","v":1}]}`, "items{name}[0]")
		if err != nil {
			t.Fatalf("Delete items{name}[0]: %v", err)
		}
		assertJSONEqual(t, `{"items":[{"v":1}]}`, out)
	})
}

// ============================================================================
// {extract}[slice] boundary arms — Get/Set/Delete through the public API
// (the recursive engine is the default engine, so these pin engine arms that
// the happy-path tables never reach)
// ============================================================================

// TestRecursive_ExtractThenSlice_BoundaryArms pins the {extract}[slice] handler's
// rejection guards, container-shape arms, the Get-vs-Set operand asymmetry (Get slices the
// extraction LIST, Set slices each extracted array), missing-field creation and the
// existing-non-array skip.
func TestRecursive_ExtractThenSlice_BoundaryArms(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	noCreate := DefaultConfig()
	noCreate.CreatePaths = false

	getTests := []struct {
		name    string
		doc     string
		path    string
		want    string
		wantErr string
	}{
		{"multiFieldPlusSliceRejected", `{"items":[{"id":1,"name":"a"}]}`, "items{id,name}[0:2]", "", "multi-field extraction cannot be combined with a slice segment"},
		{"mapContainerExtractsSingleValue", `{"cfg":{"tags":[7,8,9]}}`, "cfg{tags}[0:2]", `[[7,8,9]]`, ""},
		{"scalarContainerYieldsNull", `{"n":42}`, "n{tags}[0]", `null`, ""},
		{"emptyExtractionYieldsEmptyArray", `{"items":[{"a":1},{"a":2}]}`, "items{tags}[0:2]", `[]`, ""},
		{"sliceBeyondExtractionListIsEmpty", `{"items":[{"tags":[1]}]}`, "items{tags}[5:10]", `[]`, ""},
		{"tailSegmentAfterSlice", `{"items":[{"tags":[1,2,3]},{"tags":[4,5,6]}]}`, "items{tags}[0:1][0]", `[1]`, ""},
		{"nullElementSkipsExtraction", `{"items":[null,{"tags":"x"}]}`, "items{tags}[0:1]", `["x"]`, ""},
	}
	for _, tt := range getTests {
		t.Run("Get/"+tt.name, func(t *testing.T) {
			got, err := p.Get(tt.doc, tt.path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Get(%s) err = %v, want containing %q", tt.path, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Get(%s): %v", tt.path, err)
			}
			assertJSONEqual(t, tt.want, extractJSON(got))
		})
	}

	setTests := []struct {
		name    string
		doc     string
		path    string
		value   any
		want    string
		wantErr string
	}{
		{"sliceWritesEachExtractedArray", `{"items":[{"tags":[1,2]},{"tags":[3,4]}]}`, "items{tags}[0:1]", 99, `{"items":[{"tags":[99,2]},{"tags":[99,4]}]}`, ""},
		{"reverseSliceWritesAllIndices", `{"items":[{"tags":[1,2]},{"tags":[3,4]}]}`, "items{tags}[::-1]", 7, `{"items":[{"tags":[7,7]},{"tags":[7,7]}]}`, ""},
		{"tailSegmentRejectedForSet", `{"items":[{"tags":[1,2]}]}`, "items{tags}[0:1].x", 9, "", "not supported for set/delete"},
		{"missingFieldCreatedWhenCreatePaths", `{"items":[{"a":1}]}`, "items{tags}[0:1]", 5, `{"items":[{"a":1,"tags":[5]}]}`, ""},
		{"existingNonArrayFieldSkipped", `{"items":[{"tags":"str"},{"tags":[1]}]}`, "items{tags}[0:1]", 5, `{"items":[{"tags":"str"},{"tags":[5]}]}`, ""},
	}
	for _, tt := range setTests {
		t.Run("Set/"+tt.name, func(t *testing.T) {
			got, err := p.Set(tt.doc, tt.path, tt.value)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Set(%s) err = %v, want containing %q", tt.path, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Set(%s): %v", tt.path, err)
			}
			assertJSONEqual(t, tt.want, got)
		})
	}
	t.Run("Set/missingFieldFailsWithoutCreatePaths", func(t *testing.T) {
		if _, err := p.Set(`{"items":[{"a":1}]}`, "items{tags}[0:1]", 5, noCreate); err == nil || !strings.Contains(err.Error(), "path not found: tags") {
			t.Fatalf("Set without createPaths err = %v, want containing %q", err, "path not found: tags")
		}
	})

	deleteTests := []struct {
		name    string
		doc     string
		path    string
		want    string
		wantErr string
	}{
		{"tailSegmentRejectedForDelete", `{"items":[{"tags":[1,2]}]}`, "items{tags}[0:1].x", "", "not supported for set/delete"},
		{"mapContainerSliceDelete", `{"cfg":{"tags":[1,2,3]}}`, "cfg{tags}[0:1]", `{"cfg":{"tags":[2,3]}}`, ""},
		{"missingFieldIdempotent", `{"items":[{"a":1}]}`, "items{tags}[0:1]", `{"items":[{"a":1}]}`, ""},
	}
	for _, tt := range deleteTests {
		t.Run("Delete/"+tt.name, func(t *testing.T) {
			got, err := p.Delete(tt.doc, tt.path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Delete(%s) err = %v, want containing %q", tt.path, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Delete(%s): %v", tt.path, err)
			}
			assertJSONEqual(t, tt.want, got)
		})
	}
}

// TestRecursive_Extract_TypedNilGuards pins the typed-nil (planted JSON null) guards of the
// extract engine with the data AT THE ROOT of the walk. Mid-path they are unreachable: the
// engine property handler materializes exists-but-null for Set, and the FromParsed route's
// SetFromParsed value preprocessing (encode/decode round-trip) normalizes planted typed nils
// to untyped null before they reach the engine — the guards pin the direct-walk
// (root/iterator) contract.
func TestRecursive_Extract_TypedNilGuards(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	t.Run("Set extract over typed-nil array root", func(t *testing.T) {
		_, err := rp.processRecursively([]any(nil), "{a}", opSet, 1)
		if err == nil || !strings.Contains(err.Error(), "cannot set property 'a' on JSON null") {
			t.Fatalf("Set on nil []any err = %v, want the shared null wording", err)
		}
	})

	t.Run("Set extract over typed-nil array element", func(t *testing.T) {
		healthy := map[string]any{"a": 1}
		tree := []any{map[string]any(nil), healthy}
		_, err := rp.processRecursively(tree, "{a}", opSet, 9)
		if err == nil || !strings.Contains(err.Error(), "JSON null") {
			t.Fatalf("Set over nil element err = %v, want the null wording", err)
		}
		// The healthy sibling element is still written in place before the combined
		// error surfaces — the error reports the failure, it does not roll back writes.
		if healthy["a"] != 9 {
			t.Errorf("healthy element a = %v, want 9", healthy["a"])
		}
	})

	t.Run("Set multi-field over typed-nil array root", func(t *testing.T) {
		_, err := rp.processRecursively([]any(nil), "{a,b}", opSet, map[string]any{"a": 1})
		if err == nil || !strings.Contains(err.Error(), "cannot set fields on JSON null") {
			t.Fatalf("multi-field Set on nil []any err = %v, want the null wording", err)
		}
	})

	t.Run("Set multi-field over typed-nil array element", func(t *testing.T) {
		healthy := map[string]any{"a": 1}
		tree := []any{map[string]any(nil), healthy}
		_, err := rp.processRecursively(tree, "{a,b}", opSet, map[string]any{"a": 5, "b": 6})
		if err == nil || !strings.Contains(err.Error(), "cannot set fields on JSON null element") {
			t.Fatalf("multi-field Set over nil element err = %v, want the null wording", err)
		}
		if got := healthy["a"]; got != 5 {
			t.Errorf("healthy element a = %v, want 5 (written before the combined error)", got)
		}
		if got := healthy["b"]; got != 6 {
			t.Errorf("healthy element b = %v, want 6", got)
		}
	})

	t.Run("Set terminal extract over typed-nil map root", func(t *testing.T) {
		_, err := rp.processRecursively(map[string]any(nil), "{a}", opSet, 9)
		if err == nil || !strings.Contains(err.Error(), "cannot set property 'a' on JSON null") {
			t.Fatalf("Set on nil map err = %v, want the shared null wording", err)
		}
	})

	t.Run("Set extract-then-slice over scalar root", func(t *testing.T) {
		_, err := rp.processRecursively(42, "{tags}[0:1]", opSet, 1)
		if err == nil || !strings.Contains(err.Error(), "cannot extract from type int") {
			t.Fatalf("Set on scalar err = %v, want the type wording", err)
		}
	})

	// AD-002 R8: the shared apply path's onMissing was the extract family's last unguarded
	// write point — a typed-nil map item reached `itemMap[key] = arr` and panicked
	// (assignment to entry in nil map), surfacing as the recover net's generic
	// internal-panic classification instead of the family's type error.
	t.Run("Set extract-then-slice over typed-nil map element", func(t *testing.T) {
		tree := []any{map[string]any(nil)}
		_, err := rp.processRecursively(tree, "{b}[0:2]", opSet, 1)
		if err == nil || !strings.Contains(err.Error(), "cannot set property 'b' on JSON null") {
			t.Fatalf("extract-then-slice Set over nil map element err = %v, want the null wording", err)
		}
	})

	t.Run("Set extract-then-slice over typed-nil map root", func(t *testing.T) {
		_, err := rp.processRecursively(map[string]any(nil), "{b}[0:2]", opSet, 1)
		if err == nil || !strings.Contains(err.Error(), "cannot set property 'b' on JSON null") {
			t.Fatalf("extract-then-slice Set on nil map root err = %v, want the null wording", err)
		}
	})
}

// TestRecursive_IndexFanOut_EmptyMapSetErrors pins the AD-002 R8 silent-loss fix: an index
// fan-out over an EMPTY map container (double-bracket paths route here) previously iterated
// zero times and reported SUCCESS while writing nothing — the shape every sibling guard
// (wildcard on empty object, out-of-range slice, typed-nil arms) rejects explicitly.
func TestRecursive_IndexFanOut_EmptyMapSetErrors(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	if _, err := p.Set(`{"a":{}}`, "a[0][0]", 1); err == nil || !strings.Contains(err.Error(), "matches no entries in empty object") {
		t.Fatalf("Set into empty map fan-out err = %v, want the silent-loss rejection", err)
	}
	// Delete on the same shape errors at the walker's pre-check gate (pre-existing contract,
	// untouched by the Set guard) — also not a silent no-op.
	if _, err := p.Delete(`{"a":{}}`, "a[0][0]"); err == nil {
		t.Fatal("Delete on empty map fan-out: pre-existing walker gate must keep erroring")
	}
	// Healthy control: a NON-empty map on the same double-bracket engine route still
	// distributes the two-level index write into every nested-array-valued entry.
	out, err := p.Set(`{"a":{"k1":[[7]],"k2":[[8]]}}`, "a[0][0]", 9)
	if err != nil {
		t.Fatalf("healthy fan-out Set: %v", err)
	}
	assertJSONEqual(t, `{"a":{"k1":[[9]],"k2":[[9]]}}`, out)
}

// TestRecursive_Extract_MapArmsAndMultiFieldOps pins the extract engine's map-container
// Set arms (missing-field create/fail, exists-but-null materialization) and the multi-field
// Set/Delete arms the Get-only tables never reach.
func TestRecursive_Extract_MapArmsAndMultiFieldOps(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	noCreate := DefaultConfig()
	noCreate.CreatePaths = false

	t.Run("missingExtractFieldFailsWithoutCreatePaths", func(t *testing.T) {
		if _, err := p.Set(`{"a":{}}`, "a{b}.c", 5, noCreate); err == nil || !strings.Contains(err.Error(), "path not found: b") {
			t.Fatalf("err = %v, want containing %q", err, "path not found: b")
		}
	})
	t.Run("missingExtractFieldCreated", func(t *testing.T) {
		out, err := p.Set(`{"a":{}}`, "a{b}.c", 5)
		if err != nil {
			t.Fatalf("Set: %v", err)
		}
		assertJSONEqual(t, `{"a":{"b":{"c":5}}}`, out)
	})
	t.Run("existsButNullMaterializesForSet", func(t *testing.T) {
		out, err := p.Set(`{"a":{"b":null}}`, "a{b}.c", 5)
		if err != nil {
			t.Fatalf("Set: %v", err)
		}
		assertJSONEqual(t, `{"a":{"b":{"c":5}}}`, out)
	})
	t.Run("wildcardTailCreateRejected", func(t *testing.T) {
		if _, err := p.Set(`{"items":[{}]}`, "items{a}[*]", 9); err == nil || !strings.Contains(err.Error(), "wildcard") {
			t.Fatalf("err = %v, want the wildcard-create rejection", err)
		}
	})
	t.Run("setRecursionErrorCombinesAcrossElements", func(t *testing.T) {
		if _, err := p.Set(`{"items":[{"tags":{"c":1}},{"tags":{}}]}`, "items{tags}.c.d", 9, noCreate); err == nil || !strings.Contains(err.Error(), "path not found") {
			t.Fatalf("err = %v, want combined path-not-found errors", err)
		}
	})
	t.Run("getSwallowsPerElementRecursionErrors", func(t *testing.T) {
		// Documented tolerance: Get collects per-element failures into errs but returns the
		// (empty) results list — the silent-skip contract for heterogeneous elements.
		got, err := p.Get(`{"items":[{"tags":1}]}`, "items{tags}.x")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got := extractJSON(got); got != "[]" {
			t.Errorf("Get = %s, want [] (silent skip)", got)
		}
	})
	t.Run("deleteArrayExtractedValueIndexError", func(t *testing.T) {
		if _, err := p.Delete(`{"items":[{"tags":[1,2]}]}`, "items{tags}[5]"); err == nil {
			t.Fatal("Delete items{tags}[5] on a 2-element array must error")
		}
	})
	t.Run("getCollectedResultsRecursionErrorSurfaces", func(t *testing.T) {
		// The collected-results path (extract followed by an array index) returns the
		// recursion error instead of swallowing it — the tail property over the indexed
		// scalar is a hard failure, unlike the per-element collect above.
		if _, err := p.Get(`{"items":[{"tags":"x"}]}`, "items{tags}[0].q"); err == nil {
			t.Fatal("Get items{tags}[0].q over a scalar field must error")
		}
	})

	// Multi-field Set/Delete arms.
	setMulti := map[string]any{"b": 9}
	tests := []struct {
		name    string
		doc     string
		path    string
		value   any
		want    string
		wantErr string
	}{
		{"setValueMustBeMap", `{"items":[{"a":1}]}`, "items{a,b}", 42, "", "requires a map[string]any value"},
		{"setTailRejected", `{"items":[{"a":1,"b":2}]}`, "items{a,b}.c", setMulti, "", "not supported for set/delete"},
		{"setIntoEachArrayElement", `{"items":[{"a":1},{"a":2}]}`, "items{a,b}", setMulti, `{"items":[{"a":1,"b":9},{"a":2,"b":9}]}`, ""},
		{"setIntoMapContainer", `{"o":{"a":1}}`, "o{a,b}", setMulti, `{"o":{"a":1,"b":9}}`, ""},
		{"setOnScalarRejected", `{"n":42}`, "n{a,b}", setMulti, "", "cannot set multi-field extract on type"},
		{"deleteTailRejected", `{"items":[{"a":1,"b":2}]}`, "items{a,b}.c", nil, "", "not supported for set/delete"},
		{"deleteFromEachArrayElement", `{"items":[{"a":1,"b":2,"c":3}]}`, "items{a,c}", nil, `{"items":[{"b":2}]}`, ""},
		{"deleteFromMapContainer", `{"o":{"a":1,"b":2}}`, "o{a}", nil, `{"o":{"b":2}}`, ""},
		{"deleteOnScalarIsNoOp", `{"n":42}`, "n{a,b}", nil, `{"n":42}`, ""},
		{"getOnScalarIsNull", `{"n":42}`, "n{a,b}", nil, `null`, ""},
		{"getAllMissingWithTailSurfacesTailError", `{"o":{"x":1}}`, "o{y,z}.q", nil, "", "path not found"},
		{"getAllMissingYieldsEmptyObject", `{"o":{"x":1}}`, "o{y,z}", nil, `{}`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			switch {
			case strings.HasPrefix(tt.name, "set"):
				got, err := p.Set(tt.doc, tt.path, tt.value)
				if tt.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
						t.Fatalf("Set err = %v, want containing %q", err, tt.wantErr)
					}
					return
				}
				if err != nil {
					t.Fatalf("Set: %v", err)
				}
				assertJSONEqual(t, tt.want, got)
			case strings.HasPrefix(tt.name, "delete"):
				got, err := p.Delete(tt.doc, tt.path)
				if tt.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
						t.Fatalf("Delete err = %v, want containing %q", err, tt.wantErr)
					}
					return
				}
				if err != nil {
					t.Fatalf("Delete: %v", err)
				}
				assertJSONEqual(t, tt.want, got)
			default:
				got, err := p.Get(tt.doc, tt.path)
				if tt.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
						t.Fatalf("Get err = %v, want containing %q", err, tt.wantErr)
					}
					return
				}
				if err != nil {
					t.Fatalf("Get: %v", err)
				}
				if tt.want == "null" {
					if got != nil {
						t.Errorf("Get = %v, want nil", got)
					}
					return
				}
				assertJSONEqual(t, tt.want, extractJSON(got))
			}
		})
	}
}

// TestRecursive_Extract_DistributedFlatten pins the >=3-extract-segment deep-flatten
// heuristic: three chained extractions ending in an array index flatten the nested result
// WITHIN each top-level group (one flattened group per team) instead of returning the
// grouped lists the 1-2-extract paths produce. The group boundary survives — teams are
// not merged into one flat list.
func TestRecursive_Extract_DistributedFlatten(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	doc := `{"teams":[{"members":[{"name":[["Alice","Bob"],["Carol"]]}]}]}`
	got, err := p.Get(doc, "teams{members}{name}[0]")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	assertJSONEqual(t, `[["Alice","Bob","Carol"]]`, extractJSON(got))
}

// TestSet_EmptyContainerFanOutFailsClosed pins the four fan-out Set arms' empty-container
// guards. The shapes are driven through SetFromParsed, the ENGINE-ONLY route: the package
// Set dot-walker intercepts the simple property/slice spellings with its own pre-existing
// type errors (a revert of the engine guards would NOT fail those assertions). Each case
// pins the exact guard error text, so the specific arm under test is identified — not just
// "some error".
func TestSet_EmptyContainerFanOutFailsClosed(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	cases := []struct {
		name      string
		doc       string
		path      string
		errSubstr string
	}{
		{"property over empty array", `{"a":[]}`, "a.b", "property 'b' matches no elements in empty array"},
		{"slice over empty object", `{"a":{"b":{}}}`, "a.b[*][0:2]", "wildcard [*] matches no entries in empty object"},
		{"slice over empty object bracket", `{"a":{"b":{}}}`, "a.b[0:2]", "array slice [0:2] matches no entries in empty object"},
		{"single-field extract over empty array", `{"a":[]}`, "a{x}", "property 'x' matches no elements in empty array"},
		{"multi-field extract over empty array", `{"a":[]}`, "a{x,y}", "multi-field extract matches no elements in empty array"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pj, err := p.PreParse(tc.doc)
			if err != nil {
				t.Fatal(err)
			}
			defer pj.Release()
			_, err = p.SetFromParsed(pj, tc.path, map[string]any{"v": 1})
			if err == nil {
				t.Fatalf("SetFromParsed(%s, %s) over an empty container must fail closed, got success", tc.doc, tc.path)
			}
			if !strings.Contains(err.Error(), tc.errSubstr) {
				t.Fatalf("want guard text %q, got: %v", tc.errSubstr, err)
			}
		})
	}

	// Get and Delete keep their documented shapes over the same containers:
	// extract-Get keeps collection semantics (empty collection, nil error — the
	// "extract from empty array" contract pinned above), property-Get keeps the
	// compiled-engine type-mismatch verdict, Delete keeps the idempotent no-op.
	if v, err := Get(`{"a":[]}`, "a{x}"); err != nil {
		t.Fatalf("extract-Get over empty array must stay a clean collection: %v", err)
	} else {
		if arr, ok := v.([]any); !ok || len(arr) != 0 {
			t.Fatalf("extract-Get over empty array = %v (%T), want empty collection", v, v)
		}
	}
	if _, err := Delete(`{"a":[]}`, "a{b}"); err != nil {
		t.Fatalf("extract-Delete over empty array must stay an idempotent no-op: %v", err)
	}
}

// TestSet_ExtractThenSliceEmptyFailsClosed pins the extract-then-slice Set guards:
// {field}[slice] over an EMPTY container array (zero apply targets) and over elements whose
// extracted array is EMPTY (or a slice range clamping to nothing) must error instead of
// reporting success while writing nothing — the same silent-loss class the terminal
// slice-Set arm's "matches no elements" contract rejects. Delete keeps its idempotent
// no-op; the index form (items{tags}[0]) was already loud via the extract-arm guard and
// the index arm's out-of-bounds error.
func TestSet_ExtractThenSliceEmptyFailsClosed(t *testing.T) {
	if _, err := Set(`{"items":[]}`, "items{tags}[0:2]", "v"); err == nil {
		t.Fatal("Set over empty outer container must fail closed")
	}
	if _, err := Set(`{"items":[{"tags":[]}]}`, "items{tags}[0:2]", "v"); err == nil {
		t.Fatal("Set over an empty extracted array must fail closed")
	}
	// Healthy shape keeps working.
	out, err := Set(`{"items":[{"tags":["a","b"]}]}`, "items{tags}[0:2]", "v")
	if err != nil {
		t.Fatalf("healthy extract-then-slice set must succeed: %v", err)
	}
	want := `{"items":[{"tags":["v","v"]}]}`
	if out != want {
		t.Fatalf("out=%s, want %s", out, want)
	}
	// Delete keeps its idempotent no-op over the same empty shapes.
	if _, err := Delete(`{"items":[]}`, "items{tags}[0:2]"); err != nil {
		t.Fatalf("Delete over empty container must stay a no-op: %v", err)
	}
}

// TestRecursive_DistributedIndexCollectionArms pins handleArrayIndexSegmentUnified's
// DISTRIBUTED arm — the one an index segment takes when an extraction (or wildcard/slice)
// sits upstream and the resulting rows are arrays of objects. In-bounds rows resolve per
// element array; OOB reads are SKIPPED (the documented divergence from the
// non-distributed arm's missing-path error); OOB writes error per slot; delete plants
// markers the package layer cleans up.
func TestRecursive_DistributedIndexCollectionArms(t *testing.T) {
	processor, rp := helperRP(t)
	defer processor.Close()

	newTree := func(t *testing.T) map[string]any {
		t.Helper()
		var v any
		if err := Unmarshal([]byte(`{"items":[{"t":[1,2]},{"t":[3,4]},{"t":[5,6]}]}`), &v); err != nil {
			t.Fatal(err)
		}
		return v.(map[string]any)
	}

	t.Run("read fans across extracted rows", func(t *testing.T) {
		got, err := rp.processRecursively(newTree(t), "items[*]{t}[1]", opGet, nil)
		if err != nil {
			t.Fatalf("distributed read: %v", err)
		}
		rows, ok := got.([]any)
		if !ok || len(rows) != 3 || rows[0] != float64(2) || rows[1] != float64(4) || rows[2] != float64(6) {
			t.Fatalf("distributed read = %#v, want [2 4 6]", got)
		}
	})

	t.Run("OOB read skipped without error", func(t *testing.T) {
		got, err := rp.processRecursively(newTree(t), "items[*]{t}[9]", opGet, nil)
		if err != nil {
			t.Fatalf("OOB distributed read must not error (divergence pinned): %v", err)
		}
		if rows, ok := got.([]any); !ok || len(rows) != 0 {
			t.Fatalf("OOB distributed read = %#v, want an empty collection", got)
		}
	})

	t.Run("write fans one value into every slot", func(t *testing.T) {
		tree := newTree(t)
		if _, err := rp.processRecursively(tree, "items[*]{t}[1]", opSet, float64(9)); err != nil {
			t.Fatalf("distributed write: %v", err)
		}
		out, err := Marshal(tree)
		if err != nil {
			t.Fatal(err)
		}
		if string(out) != `{"items":[{"t":[1,9]},{"t":[3,9]},{"t":[5,9]}]}` {
			t.Fatalf("distributed write result = %s, want every row's slot updated", out)
		}
	})

	t.Run("OOB write errors without mutating", func(t *testing.T) {
		tree := newTree(t)
		_, err := rp.processRecursively(tree, "items[*]{t}[9]", opSet, float64(9))
		// combineErrors aggregates one error per slot, newline-joined.
		if err == nil || strings.Count(err.Error(), "array index 9 out of bounds (length 2)") != 3 {
			t.Fatalf("OOB distributed write err = %q, want one per-slot bounds error for each of the 3 slots", err)
		}
		out, merr := Marshal(tree)
		if merr != nil {
			t.Fatal(merr)
		}
		if string(out) != `{"items":[{"t":[1,2]},{"t":[3,4]},{"t":[5,6]}]}` {
			t.Fatalf("failed OOB write mutated the tree: %s", out)
		}
	})

	t.Run("index-before-collection fans rows (matrix[0][*])", func(t *testing.T) {
		// The index segment runs while a downstream collection segment keeps the path in
		// the distributed regime: index 0 of every element array, wildcard per result.
		var v any
		if err := Unmarshal([]byte(`{"matrix":[[{"v":1},{"v":2}],[{"v":3},{"v":4}],[{"v":5},{"v":6}]]}`), &v); err != nil {
			t.Fatal(err)
		}
		got, err := rp.processRecursively(v.(map[string]any), "matrix[0][*]", opGet, nil)
		if err != nil {
			t.Fatalf("index-before-collection read: %v", err)
		}
		out, merr := Marshal(got)
		if merr != nil {
			t.Fatal(merr)
		}
		if string(out) != "[[1],[3],[5]]" {
			t.Fatalf("index-before-collection read = %s, want [[1],[3],[5]]", out)
		}
	})

	t.Run("delete plants markers for cleanup", func(t *testing.T) {
		tree := newTree(t)
		if _, err := rp.processRecursively(tree, "items[*]{t}[0]", opDelete, nil); err != nil {
			t.Fatalf("distributed delete: %v", err)
		}
		rows := tree["items"].([]any)
		for i, item := range rows {
			if item.(map[string]any)["t"].([]any)[0] != deletedMarker {
				t.Fatalf("row %d = %#v, want the deleted marker at index 0", i, item)
			}
		}
	})
}
