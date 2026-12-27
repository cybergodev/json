package json

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

// Merged from: iterator_test.go, performance_test.go

// ============================================================================
// Test Helper Functions
// ============================================================================

// equalValues / numericValue moved to test_helpers_test.go.

// ============================================================================
// Benchmark Tests
// ============================================================================

func BenchmarkIterableValueGet(b *testing.B) {
	data := map[string]any{
		"user": map[string]any{
			"name":  "Alice",
			"age":   30,
			"email": "alice@example.com",
		},
	}
	iv := newIterableValue(data)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = iv.Get("user.name")
	}
}

// TestIsSimplePropertyAccess tests simple property access detection
func TestIsSimplePropertyAccess(t *testing.T) {
	tests := []struct {
		path     string
		expected bool
	}{
		{"name", true},
		{"user_name", true},
		{"userName", true},
		{"user123", true},
		{"", false},
		{"user.name", false},
		{"user[0]", false},
		{"user-name", false},
		{"user name", false},
		{strings.Repeat("a", 65), false}, // too long
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			result := isSimplePropertyAccess(tt.path)
			if result != tt.expected {
				t.Errorf("isSimplePropertyAccess(%q) = %v, want %v", tt.path, result, tt.expected)
			}
		})
	}
}

// TestIterableValueExists tests Exists method asAny adapts a typed IterableValue method
// to the uniform func(...) any shape used by TestIterableValueTypedGetters' table.
func asAny[A any](f func(*IterableValue, string) A) func(*IterableValue, string) any {
	return func(iv *IterableValue, key string) any { return f(iv, key) }
}

// TestIterableValueTypedGetters consolidates the per-method tables
// (Exists/Get/GetArray/GetBool/GetFloat64/GetInt/GetObject/GetString/IsEmpty/ IsNull, plus
// the *WithDefault fallback rows from the former TestDefaultValues
// and TestIterableValueWithDefaultComplexPath) into one table-driven test over a single fixture.
// Rows are prefixed with the method they exercise; want is compared with the shared equalValues
// helper so maps/slices assert by full value.
func TestIterableValueTypedGetters(t *testing.T) {
	data := map[string]any{
		"name":     "Alice",
		"age":      30,
		"email":    nil,
		"active":   true,
		"price":    19.99,
		"score":    95.5,
		"count":    "100",
		"rating":   "4.5",
		"enabled":  "true",
		"verified": 1,
		"items":    []any{"a", "b", "c"},
		"numbers":  []any{1, 2, 3},
		"settings": map[string]any{"theme": "dark"},
		"profile":  map[string]any{"tags": []any{}},
		"user": map[string]any{
			"name":    "Alice",
			"age":     30,
			"id":      42,
			"admin":   true,
			"score":   95.5,
			"email":   "alice@example.com",
			"active":  true,
			"deleted": nil,
			"tags":    []any{"developer", "golang"},
		},
		"emptyString": "",
		"emptyArray":  []any{},
		"emptyObject": map[string]any{},
	}

	iv := newIterableValue(data)

	tests := []struct {
		name string
		key  string
		call func(iv *IterableValue, key string) any
		want any
	}{
		// Exists
		{"Exists/existing key", "name", asAny((*IterableValue).Exists), true},
		{"Exists/null value exists", "email", asAny((*IterableValue).Exists), true},
		{"Exists/nested path exists", "user.active", asAny((*IterableValue).Exists), true},
		{"Exists/missing key", "missing", asAny((*IterableValue).Exists), false},
		{"Exists/invalid path", "user.invalid", asAny((*IterableValue).Exists), false},
		// Get
		{"Get/simple property", "user", asAny((*IterableValue).Get), map[string]any{"name": "Alice", "age": 30, "id": 42, "admin": true, "score": 95.5, "email": "alice@example.com", "active": true, "deleted": nil, "tags": []any{"developer", "golang"}}},
		{"Get/nested property", "user.name", asAny((*IterableValue).Get), "Alice"},
		{"Get/array index", "items[0]", asAny((*IterableValue).Get), "a"},
		{"Get/root path", ".", asAny((*IterableValue).Get), data},
		{"Get/empty path", "", asAny((*IterableValue).Get), data},
		{"Get/invalid path", "invalid.path", asAny((*IterableValue).Get), nil},
		// GetArray
		{"GetArray/existing array", "items", asAny((*IterableValue).GetArray), []any{"a", "b", "c"}},
		{"GetArray/nested array", "user.tags", asAny((*IterableValue).GetArray), []any{"developer", "golang"}},
		// GetBool
		{"GetBool/existing bool", "active", asAny((*IterableValue).GetBool), true},
		{"GetBool/convert non-zero int", "age", asAny((*IterableValue).GetBool), true},
		{"GetBool/convert string true", "enabled", asAny((*IterableValue).GetBool), true},
		{"GetBool/nested path", "user.admin", asAny((*IterableValue).GetBool), true},
		{"GetBool/missing key", "missing", asAny((*IterableValue).GetBool), false},
		// GetFloat64
		{"GetFloat64/existing float", "price", asAny((*IterableValue).GetFloat64), 19.99},
		{"GetFloat64/convert int", "age", asAny((*IterableValue).GetFloat64), 30.0},
		{"GetFloat64/convert string", "rating", asAny((*IterableValue).GetFloat64), 4.5},
		{"GetFloat64/nested path", "user.score", asAny((*IterableValue).GetFloat64), 95.5},
		{"GetFloat64/missing key", "missing", asAny((*IterableValue).GetFloat64), 0.0},
		// GetInt
		{"GetInt/existing int", "age", asAny((*IterableValue).GetInt), 30},
		{"GetInt/convert float", "score", asAny((*IterableValue).GetInt), 0}, // non-integral float refuses conversion
		{"GetInt/convert string", "count", asAny((*IterableValue).GetInt), 100},
		{"GetInt/convert bool true", "active", asAny((*IterableValue).GetInt), 1},
		{"GetInt/nested path", "user.id", asAny((*IterableValue).GetInt), 42},
		{"GetInt/missing key", "missing", asAny((*IterableValue).GetInt), 0},
		// GetObject
		{"GetObject/existing object", "user", asAny((*IterableValue).GetObject), data["user"]},
		{"GetObject/nested object", "settings", asAny((*IterableValue).GetObject), map[string]any{"theme": "dark"}},
		// GetString
		{"GetString/existing string", "name", asAny((*IterableValue).GetString), "Alice"},
		{"GetString/convert int", "age", asAny((*IterableValue).GetString), "30"},
		{"GetString/convert bool", "active", asAny((*IterableValue).GetString), "true"},
		{"GetString/nested path", "user.email", asAny((*IterableValue).GetString), "alice@example.com"},
		{"GetString/missing key", "missing", asAny((*IterableValue).GetString), ""},
		{"GetString/path not found", "user.invalid", asAny((*IterableValue).GetString), ""},
		// IsEmpty
		{"IsEmpty/empty string", "emptyString", asAny((*IterableValue).IsEmpty), true},
		{"IsEmpty/empty array", "emptyArray", asAny((*IterableValue).IsEmpty), true},
		{"IsEmpty/empty object", "emptyObject", asAny((*IterableValue).IsEmpty), true},
		{"IsEmpty/non-empty bool", "active", asAny((*IterableValue).IsEmpty), false},
		{"IsEmpty/nested empty array", "profile.tags", asAny((*IterableValue).IsEmpty), true},
		{"IsEmpty/populated array", "items", asAny((*IterableValue).IsEmpty), false},
		{"IsEmpty/missing key", "missing", asAny((*IterableValue).IsEmpty), true},
		// IsNull
		{"IsNull/non-null value", "name", asAny((*IterableValue).IsNull), false},
		{"IsNull/null value", "email", asAny((*IterableValue).IsNull), true},
		{"IsNull/nested null", "user.deleted", asAny((*IterableValue).IsNull), true},
		{"IsNull/missing key", "missing", asAny((*IterableValue).IsNull), true},
		// *WithDefault fallback rows (from the former TestDefaultValues
		// and TestIterableValueWithDefaultComplexPath): an existing, convertible value wins;
		// a missing key or non-convertible value returns the caller's default. The default
		// is captured per-row in the closure.
		{"GetStringWithDefault/existing value", "name", func(iv *IterableValue, key string) any { return iv.GetStringWithDefault(key, "Unknown") }, "Alice"},
		{"GetStringWithDefault/missing key", "missing", func(iv *IterableValue, key string) any { return iv.GetStringWithDefault(key, "N/A") }, "N/A"},
		{"GetStringWithDefault/nested missing path", "user.missing", func(iv *IterableValue, key string) any { return iv.GetStringWithDefault(key, "N/A") }, "N/A"},
		{"GetIntWithDefault/existing value", "age", func(iv *IterableValue, key string) any { return iv.GetIntWithDefault(key, 0) }, 30},
		{"GetIntWithDefault/missing key", "missing", func(iv *IterableValue, key string) any { return iv.GetIntWithDefault(key, -1) }, -1},
		{"GetIntWithDefault/nested missing path", "user.missing", func(iv *IterableValue, key string) any { return iv.GetIntWithDefault(key, 99) }, 99},
		{"GetFloat64WithDefault/existing value", "price", func(iv *IterableValue, key string) any { return iv.GetFloat64WithDefault(key, 0.0) }, 19.99},
		{"GetFloat64WithDefault/missing key", "missing", func(iv *IterableValue, key string) any { return iv.GetFloat64WithDefault(key, -1.0) }, -1.0},
		{"GetFloat64WithDefault/nested missing path", "user.missing", func(iv *IterableValue, key string) any { return iv.GetFloat64WithDefault(key, -1.0) }, -1.0},
		{"GetBoolWithDefault/existing value", "active", func(iv *IterableValue, key string) any { return iv.GetBoolWithDefault(key, false) }, true},
		{"GetBoolWithDefault/missing key returns default true", "missing", func(iv *IterableValue, key string) any { return iv.GetBoolWithDefault(key, true) }, true},
		{"GetBoolWithDefault/nested missing path", "user.missing", func(iv *IterableValue, key string) any { return iv.GetBoolWithDefault(key, true) }, true},
		{"GetWithDefault/existing value", "name", func(iv *IterableValue, key string) any { return iv.GetWithDefault(key, "Unknown") }, "Alice"},
		{"GetWithDefault/missing key", "missing", func(iv *IterableValue, key string) any { return iv.GetWithDefault(key, "default_value") }, "default_value"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.call(iv, tt.key)
			if !equalValues(got, tt.want) {
				t.Errorf("%s: got %v (%T), want %v (%T)", tt.key, got, got, tt.want, tt.want)
			}
		})
	}

	// Nil contracts live OUTSIDE the table: compareValues cannot distinguish a typed nil
	// slice/map from an empty one, but the original per-method tests asserted exactly that (nil,
	// never an empty allocation).
	t.Run("GetArray returns typed nil, not empty slice", func(t *testing.T) {
		if got := iv.GetArray("user"); got != nil {
			t.Errorf("GetArray(non-array key) = %#v, want nil", got)
		}
		if got := iv.GetArray("missing"); got != nil {
			t.Errorf("GetArray(missing key) = %#v, want nil", got)
		}
	})

	t.Run("GetObject returns typed nil, not empty map", func(t *testing.T) {
		if got := iv.GetObject("items"); got != nil {
			t.Errorf("GetObject(non-object key) = %#v, want nil", got)
		}
		if got := iv.GetObject("missing"); got != nil {
			t.Errorf("GetObject(missing key) = %#v, want nil", got)
		}
	})

	// From the former TestIterableValueWithDefaultComplexPath: GetWithDefault
	// on a value that is not an object cannot resolve any path and must return
	// the caller's default.
	t.Run("GetWithDefault on non-object root returns default", func(t *testing.T) {
		iv := newIterableValue("string data")
		if got := iv.GetWithDefault("any.key", "fallback"); got != "fallback" {
			t.Errorf("GetWithDefault on string root = %v, want fallback", got)
		}
	})
}

// TestIterableValue_BackwardCompatibility was removed in the test
// consolidation: its simple-key GetString/GetInt/GetBool/GetArray assertions
// are rows of TestIterableValueTypedGetters above.

// TestIterableValue_EdgeCases tests edge cases and error conditions
func TestIterableValue_EdgeCases(t *testing.T) {
	jsonStr := `{
		"emptyArray": [],
		"emptyObject": {},
		"nullField": null,
		"array": [1, 2, 3]
	}`

	var data map[string]any
	if err := json.Unmarshal([]byte(jsonStr), &data); err != nil {
		t.Fatalf("Failed to parse JSON: %v", err)
	}

	iv := &IterableValue{data: data}

	t.Run("EmptyArray", func(t *testing.T) {
		arr := iv.GetArray("emptyArray")
		if arr == nil || len(arr) != 0 {
			t.Errorf("GetArray(emptyArray) = %v, want empty array", arr)
		}

		if !iv.IsEmpty("emptyArray") {
			t.Error("IsEmpty(emptyArray) should return true")
		}
	})

	t.Run("EmptyObject", func(t *testing.T) {
		obj := iv.GetObject("emptyObject")
		if obj == nil || len(obj) != 0 {
			t.Errorf("GetObject(emptyObject) = %v, want empty object", obj)
		}
	})

	t.Run("NonExistentPath", func(t *testing.T) {
		if iv.Exists("nonexistent.path") {
			t.Error("Exists(nonexistent.path) should return false")
		}

		if val := iv.GetString("nonexistent.path"); val != "" {
			t.Errorf("GetString(nonexistent.path) = %q, want empty string", val)
		}
	})

	t.Run("InvalidArrayIndex", func(t *testing.T) {
		if val := iv.GetString("array[10]"); val != "" {
			t.Errorf("GetString(array[10]) = %q, want empty string (out of bounds)", val)
		}

		if val := iv.GetString("array[-10]"); val != "" {
			t.Errorf("GetString(array[-10]) = %q, want empty string (out of bounds)", val)
		}
	})
}

// TestIterableValue_ForeachNestedWithPath was removed in the test consolidation:
// its "ForeachOverArray" subtest was a plain Go range loop (misnamed — not a Foreach API
// at all) and "ForeachNestedRecursive" duplicated TestIterableValueForeachNested
// below, which also carries the ForeachNested boundary rows.

// TestIterableValue_MixedPathAndKeyAccess tests mixing path and key access
func TestIterableValue_MixedPathAndKeyAccess(t *testing.T) {
	jsonStr := `{
		"data": {
			"user": {
				"name": "Test User",
				"settings": {
					"theme": "dark"
				}
			}
		}
	}`

	var data map[string]any
	if err := json.Unmarshal([]byte(jsonStr), &data); err != nil {
		t.Fatalf("Failed to parse JSON: %v", err)
	}

	iv := &IterableValue{data: data}

	// Access with full path
	if name := iv.GetString("data.user.name"); name != "Test User" {
		t.Errorf("GetString(data.user.name) = %q, want 'Test User'", name)
	}

	// Access nested object then use simple key
	userObj := iv.GetObject("data.user")
	if userObj == nil {
		t.Fatal("GetObject(data.user) returned nil")
	}

	userIV := &IterableValue{data: userObj}
	if name := userIV.GetString("name"); name != "Test User" {
		t.Errorf("Nested GetString(name) = %q, want 'Test User'", name)
	}

	if theme := userIV.GetString("settings.theme"); theme != "dark" {
		t.Errorf("Nested GetString(settings.theme) = %q, want 'dark'", theme)
	}
}

// TestIterableValue_PathNavigation pins dotted navigation over objects and arrays, including
// positive and Python-style negative indices. The duplicated getter/default/Exists coverage
// that used to live in this test's subtests moved to TestIterableValueTypedGetters; the rows here
// are the unique navigation shapes.
func TestIterableValue_PathNavigation(t *testing.T) {
	jsonStr := `{
		"user": {
			"name": "John Doe",
			"address": {
				"city": "New York",
				"zip": "10001"
			},
			"hobbies": ["reading", "gaming", "coding"],
			"posts": [
				{
					"id": 1,
					"title": "First Post",
					"tags": ["intro", "hello"]
				},
				{
					"id": 2,
					"title": "Second Post",
					"tags": ["update", "news"]
				}
			]
		},
		"thumbnails": [
			{"url": "small.jpg", "width": 100},
			{"url": "medium.jpg", "width": 300},
			{"url": "large.jpg", "width": 800}
		]
	}`

	var data map[string]any
	if err := json.Unmarshal([]byte(jsonStr), &data); err != nil {
		t.Fatalf("Failed to parse JSON: %v", err)
	}

	iv := &IterableValue{data: data}

	tests := []struct {
		name string
		path string
		want string
	}{
		{"simple key", "user.name", "John Doe"},
		{"nested object path", "user.address.city", "New York"},
		{"deep nested object path", "user.address.zip", "10001"},
		{"array first element", "user.hobbies[0]", "reading"},
		{"array middle element", "user.hobbies[1]", "gaming"},
		{"array last element", "user.hobbies[2]", "coding"},
		{"object inside array", "user.posts[0].title", "First Post"},
		{"array inside array object", "user.posts[1].tags[0]", "update"},
		{"negative index last element", "user.hobbies[-1]", "coding"},
		{"negative index second to last", "user.hobbies[-2]", "gaming"},
		{"negative index through object", "user.posts[-1].title", "Second Post"},
		{"negative index on root array", "thumbnails[-1].url", "large.jpg"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := iv.GetString(tt.path); got != tt.want {
				t.Errorf("GetString(%q) = %q, want %q", tt.path, got, tt.want)
			}
		})
	}
}

// TestIterableValue_RealWorldScenario tests real-world JSON parsing scenarios
func TestIterableValue_RealWorldScenario(t *testing.T) {
	// Simulate YouTube API response structure
	jsonStr := `{
		"contents": {
			"twoColumnBrowseResultsRenderer": {
				"tabs": [
					{
						"tabRenderer": {
							"title": "Home",
							"selected": false
						}
					},
					{
						"tabRenderer": {
							"title": "Videos",
							"selected": true,
							"content": {
								"richGridRenderer": {
									"contents": [
										{
											"richItemRenderer": {
												"content": {
													"videoRenderer": {
														"videoId": "abc123",
														"title": {
															"runs": [{"text": "Test Video"}]
														},
														"thumbnail": {
															"thumbnails": [
																{"url": "thumb1.jpg"},
																{"url": "thumb2.jpg"}
															]
														}
													}
												}
											}
										}
									]
								}
							}
						}
					}
				]
			}
		}
	}`

	var data map[string]any
	if err := json.Unmarshal([]byte(jsonStr), &data); err != nil {
		t.Fatalf("Failed to parse JSON: %v", err)
	}

	iv := &IterableValue{data: data}

	t.Run("DeepNestedExtraction", func(t *testing.T) {
		videoID := iv.GetString("contents.twoColumnBrowseResultsRenderer.tabs[1].tabRenderer.content.richGridRenderer.contents[0].richItemRenderer.content.videoRenderer.videoId")
		if videoID != "abc123" {
			t.Errorf("Video ID = %q, want 'abc123'", videoID)
		}

		title := iv.GetString("contents.twoColumnBrowseResultsRenderer.tabs[1].tabRenderer.content.richGridRenderer.contents[0].richItemRenderer.content.videoRenderer.title.runs[0].text")
		if title != "Test Video" {
			t.Errorf("Title = %q, want 'Test Video'", title)
		}

		thumbnailURL := iv.GetString("contents.twoColumnBrowseResultsRenderer.tabs[1].tabRenderer.content.richGridRenderer.contents[0].richItemRenderer.content.videoRenderer.thumbnail.thumbnails[-1].url")
		if thumbnailURL != "thumb2.jpg" {
			t.Errorf("Thumbnail URL = %q, want 'thumb2.jpg'", thumbnailURL)
		}
	})

	t.Run("TabSelection", func(t *testing.T) {
		selected := iv.GetBool("contents.twoColumnBrowseResultsRenderer.tabs[1].tabRenderer.selected")
		if !selected {
			t.Error("Second tab should be selected")
		}

		notSelected := iv.GetBool("contents.twoColumnBrowseResultsRenderer.tabs[0].tabRenderer.selected")
		if notSelected {
			t.Error("First tab should not be selected")
		}
	})
}

// TestIteratorBasics consolidates the former HasNext and Next tables: arrays
// deliver elements in order, objects deliver every value (keys are sorted
// internally, so only the count is asserted for multi-key objects), and every
// iterator reports exhaustion with (nil, false) plus HasNext() == false.
func TestIteratorBasics(t *testing.T) {
	tests := []struct {
		name      string
		data      any
		want      []any // exact expected element sequence (nil = assert count only)
		wantCount int
	}{
		{"array strings in order", []any{"a", "b", "c"}, []any{"a", "b", "c"}, 3},
		{"array numbers in order", []any{1, 2, 3}, []any{1, 2, 3}, 3},
		{"empty array yields nothing", []any{}, nil, 0},
		{"object yields all values", map[string]any{"a": 1, "b": 2, "c": 3}, nil, 3},
		{"single-key object yields its value", map[string]any{"k": 42}, []any{42}, 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			it := NewIterator(tt.data)

			var got []any
			for it.HasNext() {
				v, ok := it.Next()
				if !ok {
					t.Fatalf("Next returned ok=false while HasNext was true")
				}
				got = append(got, v)
			}

			if len(got) != tt.wantCount {
				t.Fatalf("iterated %d elements (%v), want %d", len(got), got, tt.wantCount)
			}
			if tt.want != nil {
				for i := range tt.want {
					if got[i] != tt.want[i] {
						t.Errorf("element %d = %v, want %v", i, got[i], tt.want[i])
					}
				}
			}

			// Exhaustion contract: one past the end, both signals agree.
			if it.HasNext() {
				t.Error("HasNext after exhaustion should be false")
			}
			if _, ok := it.Next(); ok {
				t.Error("Next after exhaustion should return ok=false")
			}
		})
	}
}

// TestNewIterableValue tests creating IterableValue from different data types (internal)
func TestNewIterableValue(t *testing.T) {
	tests := []struct {
		name string
		data any
	}{
		{"from map", map[string]any{"name": "Alice"}},
		{"from array", []any{1, 2, 3}},
		{"from string", "hello"},
		{"from nil", nil},
		{"from int", 42},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			iv := newIterableValue(tt.data)
			if iv == nil {
				t.Fatal("Expected non-nil IterableValue")
			}
			// newIterableValue must wrap exactly the caller's data (identity, not a copy): every
			// reader method navigates this reference. Containers compare by header pointer (a
			// plain != panics on map/slice dynamic types); scalars compare by value.
			if !wrapsSameData(iv.data, tt.data) {
				t.Errorf("iv.data = %v, want the identical %v value", iv.data, tt.data)
			}
		})
	}
}

// wrapsSameData reports whether got is the same reference as want for container data (map/slice
// header identity) and the same value for scalars.
func wrapsSameData(got, want any) bool {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		return ok && reflect.ValueOf(g).Pointer() == reflect.ValueOf(w).Pointer()
	case []any:
		g, ok := got.([]any)
		return ok && reflect.ValueOf(g).Pointer() == reflect.ValueOf(w).Pointer()
	default:
		return got == want // strings, numbers, bools, nil are comparable
	}
}

// TestIterableValueIsNullAndEmptyData tests IsNullData and IsEmptyData (companion methods)
func TestIterableValueIsNullAndEmptyData(t *testing.T) {
	t.Run("IsNullData", func(t *testing.T) {
		if !newIterableValue(nil).IsNullData() {
			t.Error("IsNullData should return true for nil data")
		}
		if newIterableValue(map[string]any{"a": 1}).IsNullData() {
			t.Error("IsNullData should return false for non-nil data")
		}
	})

	t.Run("IsEmptyData", func(t *testing.T) {
		tests := []struct {
			data any
			want bool
		}{
			{nil, true},
			{[]any{}, true},
			{map[string]any{}, true},
			{"", true},
			{[]any{1}, false},
			{map[string]any{"a": 1}, false},
			{"x", false},
			{42, false},
		}
		for _, tt := range tests {
			iv := newIterableValue(tt.data)
			if got := iv.IsEmptyData(); got != tt.want {
				t.Errorf("IsEmptyData(%v) = %v, want %v", tt.data, got, tt.want)
			}
		}
	})
}

// TestIterableValueForeachNested tests ForeachNested iteration
func TestIterableValueForeachNested(t *testing.T) {
	t.Run("iterate array", func(t *testing.T) {
		data := map[string]any{
			"items": []any{1, 2, 3},
		}
		iv := newIterableValue(data)

		var count int
		iv.ForeachNested("items", func(key any, item *IterableValue) {
			count++
		})
		if count != 3 {
			t.Fatalf("expected 3 iterations, got %d", count)
		}
	})

	t.Run("iterate root", func(t *testing.T) {
		data := map[string]any{"x": 1}
		iv := newIterableValue(data)

		count := 0
		iv.ForeachNested("", func(key any, item *IterableValue) {
			count++
		})
		if count != 1 {
			t.Fatalf("expected 1 iteration, got %d", count)
		}
	})

	t.Run("invalid path", func(t *testing.T) {
		data := map[string]any{"a": 1}
		iv := newIterableValue(data)

		count := 0
		iv.ForeachNested("missing.path", func(key any, item *IterableValue) {
			count++
		})
		if count != 0 {
			t.Fatalf("expected 0 iterations for invalid path, got %d", count)
		}
	})

	// Boundary rows (absorbing the removed TestIterableValue_ForeachNestedWithPath):
	// a path that resolves to a scalar yields no callbacks (only arrays/maps are walked);
	// bracket syntax resolves via the full Get grammar since the remainder batch.
	t.Run("path resolving to a scalar yields no callbacks", func(t *testing.T) {
		iv := newIterableValue(map[string]any{"users": []any{map[string]any{"name": "Alice"}}})

		count := 0
		iv.ForeachNested("users.0.name", func(key any, item *IterableValue) {
			count++
		})
		if count != 0 {
			t.Errorf("scalar-resolved path: got %d callbacks, want 0 (only arrays/maps are walked)", count)
		}
	})

	t.Run("bracket path resolves like Get", func(t *testing.T) {
		iv := newIterableValue(map[string]any{
			"users": []any{map[string]any{"name": "Alice"}, map[string]any{"name": "Bob"}},
		})

		count := 0
		iv.ForeachNested("users[0]", func(key any, item *IterableValue) {
			count++
		})
		if count != 1 {
			t.Errorf("bracket path: got %d callbacks, want 1 (full Get grammar since the remainder batch)", count)
		}
	})
}

// ============================================================================
// Foreach WRAPPER MATRIX
// ============================================================================

// foreachWrapper identifies which package-level Foreach wrapper a matrix row exercises.
type foreachWrapper int

const (
	foreachWithErrorWrapper foreachWrapper = iota
	foreachNestedWithErrorWrapper
	foreachWithPathIteratorWrapper
	foreachWithPathControlWrapper
)

// TestForeachWrappers consolidates the four former per-wrapper tests
// into one error/break/continue matrix.
func TestForeachWrappers(t *testing.T) {
	tests := []struct {
		name        string
		jsonStr     string
		path        string
		wrapper     foreachWrapper
		expectErr   bool
		callbackErr bool // return a plain error once count exceeds 1
		breakAfter  int  // return IteratorBreak once count reaches this (0 = never)
		useContinue bool // return IteratorContinue instead of IteratorNormal
		wantCount   int  // expected callback invocations (0 = don't check)
		wantPaths   []string
		wantKeys    []string
	}{
		// ForeachWithError: error-returning callback over a resolved path.
		{"WithError/successful array iteration", `{"items":[1,2,3]}`, "items", foreachWithErrorWrapper, false, false, 0, false, 3, nil, nil},
		{"WithError/callback error propagates", `{"items":[10,20,30]}`, "items", foreachWithErrorWrapper, true, true, 0, false, 0, nil, nil},
		{"WithError/break over object stops", `{"data":{"b":2,"a":1,"c":3}}`, "data", foreachWithErrorWrapper, false, false, 1, false, 1, nil, []string{"a"}},
		{"WithError/invalid JSON errors", `{invalid}`, ".", foreachWithErrorWrapper, true, false, 0, false, 0, nil, nil},
		{"WithError/invalid path errors", `{"items":[1,2,3]}`, "nonexistent", foreachWithErrorWrapper, true, false, 0, false, 0, nil, nil},
		// ForeachNestedWithError: recursive walk of the whole document.
		{"NestedWithError/recursive count", `{"a":1,"b":{"c":2}}`, "", foreachNestedWithErrorWrapper, false, false, 0, false, 3, nil, nil},
		{"NestedWithError/error at map level propagates", `{"a":1,"b":2}`, "", foreachNestedWithErrorWrapper, true, true, 0, false, 0, nil, nil},
		{"NestedWithError/error inside array propagates", `{"items":[1,2,3]}`, "", foreachNestedWithErrorWrapper, true, true, 0, false, 0, nil, nil},
		{"NestedWithError/break at map level stops", `{"a":1,"b":2}`, "", foreachNestedWithErrorWrapper, false, false, 1, false, 1, nil, []string{"a"}},
		{"NestedWithError/break inside array stops", `[1,2,3]`, "", foreachNestedWithErrorWrapper, false, false, 2, false, 2, nil, nil},
		{"NestedWithError/flat object", `{"x":10,"y":20}`, "", foreachNestedWithErrorWrapper, false, false, 0, false, 2, nil, nil},
		{"NestedWithError/invalid JSON errors", "bad json", "", foreachNestedWithErrorWrapper, true, false, 0, false, 0, nil, nil},
		// ForeachWithPathAndIterator: currentPath tracking + break control.
		{"PathIterator/path tracking over array", `{"items":[{"id":1},{"id":2},{"id":3}]}`, "items", foreachWithPathIteratorWrapper, false, false, 0, false, 3, []string{"[0]", "[1]", "[2]"}, nil},
		{"PathIterator/break stops iteration", `{"items":[10,20,30,40,50]}`, "items", foreachWithPathIteratorWrapper, false, false, 1, false, 1, []string{"[0]"}, nil},
		{"PathIterator/break over object stops", `{"data":{"b":2,"a":1}}`, "data", foreachWithPathIteratorWrapper, false, false, 1, false, 1, nil, []string{"a"}},
		{"PathIterator/non-iterable scalar errors", `{"value":42}`, "value", foreachWithPathIteratorWrapper, true, false, 0, false, 0, nil, nil},
		// ForeachWithPathAndControl: break/continue over raw values.
		{"PathControl/break after first returns nil error", `{"items":[1,2,3,4,5]}`, "items", foreachWithPathControlWrapper, false, false, 1, false, 1, nil, nil},
		{"PathControl/break over object stops", `{"data":{"b":2,"a":1}}`, "data", foreachWithPathControlWrapper, false, false, 1, false, 1, nil, []string{"a"}},
		{"PathControl/continue visits all", `{"items":[10,20,30]}`, "items", foreachWithPathControlWrapper, false, false, 0, true, 3, nil, nil},
		{"PathControl/non-iterable scalar errors", `{"value":42}`, "value", foreachWithPathControlWrapper, true, false, 0, false, 0, nil, nil},
		{"PathControl/invalid path errors", `{"items":[1,2,3]}`, "nonexistent", foreachWithPathControlWrapper, true, false, 0, false, 0, nil, nil},
		{"PathControl/object keys in sorted order", `{"data":{"b":2,"a":1,"c":3}}`, "data", foreachWithPathControlWrapper, false, false, 0, false, 3, nil, []string{"a", "b", "c"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				paths []string
				keys  []string
				count int
				err   error
			)

			switch tt.wrapper {
			case foreachWithErrorWrapper:
				err = ForeachWithError(tt.jsonStr, tt.path, func(key any, item *IterableValue) error {
					count++
					if k, ok := key.(string); ok {
						keys = append(keys, k)
					}
					if tt.breakAfter > 0 && count >= tt.breakAfter {
						return item.Break()
					}
					if tt.callbackErr && count > 1 {
						return fmt.Errorf("callback error at item %d", count)
					}
					return nil
				})
			case foreachNestedWithErrorWrapper:
				err = ForeachNestedWithError(tt.jsonStr, func(key any, item *IterableValue) error {
					count++
					if k, ok := key.(string); ok {
						keys = append(keys, k)
					}
					if tt.breakAfter > 0 && count >= tt.breakAfter {
						return item.Break()
					}
					if tt.callbackErr && count > 1 {
						return fmt.Errorf("nested callback error")
					}
					return nil
				})
			case foreachWithPathIteratorWrapper:
				err = ForeachWithPathAndIterator(tt.jsonStr, tt.path, func(key any, item *IterableValue, currentPath string) IteratorControl {
					count++
					paths = append(paths, currentPath)
					if k, ok := key.(string); ok {
						keys = append(keys, k)
					}
					if tt.breakAfter > 0 && count >= tt.breakAfter {
						return IteratorBreak
					}
					return IteratorNormal
				})
			case foreachWithPathControlWrapper:
				err = ForeachWithPathAndControl(tt.jsonStr, tt.path, func(key any, value any) IteratorControl {
					count++
					if k, ok := key.(string); ok {
						keys = append(keys, k)
					}
					if tt.breakAfter > 0 && count >= tt.breakAfter {
						return IteratorBreak
					}
					if tt.useContinue {
						return IteratorContinue
					}
					return IteratorNormal
				})
			}

			if tt.expectErr {
				if err == nil {
					t.Error("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantCount > 0 && count != tt.wantCount {
				t.Errorf("callback called %d times, want %d", count, tt.wantCount)
			}
			if tt.wantPaths != nil {
				if strings.Join(paths, ",") != strings.Join(tt.wantPaths, ",") {
					t.Errorf("paths = %v, want %v", paths, tt.wantPaths)
				}
			}
			if tt.wantKeys != nil {
				if strings.Join(keys, ",") != strings.Join(tt.wantKeys, ",") {
					t.Errorf("keys = %v, want %v (sorted order)", keys, tt.wantKeys)
				}
			}
		})
	}
}

// TestForeach_CallbackPanicContracts pins the serial Foreach kernels' callback-panic
// policy split: the void signature (Foreach) recovers, logs, and stops silently —
// indistinguishable from a completed run — while the WithError-family twin
// (ForeachWithPathAndIterator) surfaces the panic as an error. Parallel-iterator
// callback panics are pinned by TestParallelIteratorPanicRecovery.
func TestForeach_CallbackPanicContracts(t *testing.T) {
	t.Run("VoidForeachSilentlyStops", func(t *testing.T) {
		visited := 0
		Foreach(`[1,2,3,4]`, func(key any, item *IterableValue) {
			visited++
			if visited == 2 {
				panic("boom from void callback")
			}
		})
		// No panic escaped (the test would fail otherwise); iteration stopped at the
		// panicking element — visited never reached 4.
		if visited != 2 {
			t.Fatalf("visited = %d; want 2 (stop at the panicking element)", visited)
		}
	})

	t.Run("WithErrorVariantSurfacesPanic", func(t *testing.T) {
		err := ForeachWithPathAndIterator(`{"items":[1,2,3]}`, "items", func(key any, item *IterableValue, currentPath string) IteratorControl {
			panic("boom from iterator callback")
		})
		if err == nil || !strings.Contains(err.Error(), "foreach callback panicked") {
			t.Fatalf("err = %v; want the callback-panic error", err)
		}
	})

	t.Run("WithErrorPlainSurfacesPanic", func(t *testing.T) {
		err := ForeachWithError(`{"items":[1,2,3]}`, "items", func(key any, item *IterableValue) error {
			panic("boom from plain error callback")
		})
		if err == nil || !strings.Contains(err.Error(), "foreach callback panicked") {
			t.Fatalf("err = %v; want the callback-panic error", err)
		}
	})

	t.Run("NestedWithErrorSurfacesPanic", func(t *testing.T) {
		err := ForeachNestedWithError(`{"items":[1,2,3]}`, func(key any, item *IterableValue) error {
			panic("boom from nested error callback")
		})
		if err == nil || !strings.Contains(err.Error(), "foreach nested callback panicked") {
			t.Fatalf("err = %v; want the nested callback-panic error", err)
		}
	})

	t.Run("PathControlSurfacesPanic", func(t *testing.T) {
		err := ForeachWithPathAndControl(`{"items":[1,2,3]}`, "items", func(key any, value any) IteratorControl {
			panic("boom from control callback")
		})
		if err == nil || !strings.Contains(err.Error(), "foreach callback panicked") {
			t.Fatalf("err = %v; want the callback-panic error", err)
		}
	})

	t.Run("VoidForeachNestedSilentlyStops", func(t *testing.T) {
		visited := 0
		// Sorted root keys visit "a" (the array) first, then its element 0 panics —
		// exercising the nested array walk before the stop.
		ForeachNested(`{"a":[1,2],"c":3}`, func(key any, item *IterableValue) {
			visited++
			if visited == 2 {
				panic("boom from nested void callback")
			}
		})
		// No panic escaped; the recursive walk stopped at the panicking element.
		if visited != 2 {
			t.Fatalf("visited = %d; want 2 (stop at the panicking element)", visited)
		}
	})
}

// TestParallelIteratorCloseCoverage was removed in the test consolidation:
// lifecycle_test.go's TestParallelIteratorClose survives and now asserts
// the zero-delivery-after-Close contract as well.

// TestStreamIteratorSingleValue tests StreamIterator.Next with non-array input.
func TestStreamIteratorSingleValue(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		expectVal any
	}{
		{
			name:      "single string value",
			input:     `"hello"`,
			expectVal: "hello",
		},
		{
			name:      "single number value",
			input:     "42",
			expectVal: float64(42),
		},
		{
			name:      "single boolean false",
			input:     "false",
			expectVal: false,
		},
		{
			name:      "single boolean true",
			input:     "true",
			expectVal: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			it := NewStreamIterator(strings.NewReader(tt.input))

			if !it.Next() {
				t.Fatalf("first Next() returned false, want true")
			}

			val := it.Value()
			if !equalValues(val, tt.expectVal) {
				t.Errorf("Value() = %v (%T), want %v (%T)", val, val, tt.expectVal, tt.expectVal)
			}

			if it.Next() {
				t.Error("second Next() returned true, want false")
			}
		})
	}
}

// TestGetBoolWithDefault tests GetBoolWithDefault through Foreach iteration and direct usage.
func TestGetBoolWithDefault(t *testing.T) {
	tests := []struct {
		name       string
		jsonStr    string
		key        string
		defaultVal bool
		expected   []bool
	}{
		{
			name:       "bool values in array items",
			jsonStr:    `{"items":[{"active":true},{"active":false}]}`,
			key:        "active",
			defaultVal: false,
			expected:   []bool{true, false},
		},
		{
			name:       "missing key returns default true",
			jsonStr:    `{"items":[{"name":"a"},{"name":"b"}]}`,
			key:        "active",
			defaultVal: true,
			expected:   []bool{true, true},
		},
		{
			name:       "coerced string yes returns true",
			jsonStr:    `{"items":[{"active":"yes"},{"active":"no"}]}`,
			key:        "active",
			defaultVal: false,
			expected:   []bool{true, false},
		},
		{
			name:       "non-zero number coerced to true",
			jsonStr:    `{"items":[{"active":42}]}`,
			key:        "active",
			defaultVal: false,
			expected:   []bool{true},
		},
		{
			name:       "non-coercible string returns default",
			jsonStr:    `{"items":[{"active":"maybe"}]}`,
			key:        "active",
			defaultVal: false,
			expected:   []bool{false},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var results []bool
			ForeachWithPath(tt.jsonStr, "items", func(key any, item *IterableValue) {
				got := item.GetBoolWithDefault(tt.key, tt.defaultVal)
				results = append(results, got)
			})

			if len(results) != len(tt.expected) {
				t.Fatalf("got %d results, want %d", len(results), len(tt.expected))
			}
			for i, got := range results {
				if got != tt.expected[i] {
					t.Errorf("result[%d] = %v, want %v", i, got, tt.expected[i])
				}
			}
		})
	}

	// Dotted-path missing/existing rows are covered
	// by TestIterableValueTypedGetters's GetBoolWithDefault rows.
}

// ============================================================================
// ParallelIterator TESTS (merged from parallel_iterator_test.go)
// ============================================================================

func TestParallelIteratorForEach(t *testing.T) {
	t.Run("AllItems", func(t *testing.T) {
		data := make([]any, 10)
		for i := range data {
			data[i] = i
		}

		cfg := DefaultConfig()
		cfg.MaxConcurrency = 4
		iter := NewParallelIterator(data, cfg)
		defer iter.Close()

		var processed int64
		err := iter.ForEach(func(idx int, val any) error {
			atomic.AddInt64(&processed, 1)
			return nil
		})

		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if processed != 10 {
			t.Errorf("expected 10 items processed, got %d", processed)
		}
	})

	t.Run("WithError", func(t *testing.T) {
		data := make([]any, 10)
		for i := range data {
			data[i] = i
		}

		cfg := DefaultConfig()
		cfg.MaxConcurrency = 4
		iter := NewParallelIterator(data, cfg)
		defer iter.Close()

		testErr := errors.New("test error")
		err := iter.ForEach(func(idx int, val any) error {
			if idx == 5 {
				return testErr
			}
			return nil
		})

		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !errors.Is(err, testErr) {
			t.Errorf("expected testErr, got %v", err)
		}
	})

	t.Run("EmptyData", func(t *testing.T) {
		data := []any{}

		iter := NewParallelIterator(data)
		defer iter.Close()

		err := iter.ForEach(func(idx int, val any) error {
			return nil
		})

		if err != nil {
			t.Fatalf("unexpected error for empty data: %v", err)
		}
	})

	t.Run("NonPositiveWorkersFallBackToDefault", func(t *testing.T) {
		// Same fallback rule as Config.Validate: cfg.MaxConcurrency <= 0 means "use
		// the default", never a zero-worker iterator.
		iter := NewParallelIterator([]any{1, 2, 3}, Config{MaxConcurrency: -1})
		defer iter.Close()

		var processed atomic.Int64
		if err := iter.ForEach(func(idx int, val any) error {
			processed.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := processed.Load(); got != 3 {
			t.Errorf("processed %d items, want 3", got)
		}
	})
}

func TestParallelIteratorMap(t *testing.T) {
	// IndexedDoubles pins the Map mutex removal (moved from regression_test.go's
	// TestD002R4_ParallelIteratorMapNoMutex):
	// distinct-index writes are safe without a mutex; the result must be complete
	// and ordered — every slot is checked, not just the ends.
	t.Run("IndexedDoubles", func(t *testing.T) {
		it := NewParallelIterator([]any{1, 2, 3, 4, 5})
		defer it.Close()
		res, err := it.Map(func(i int, v any) (any, error) { return i * 2, nil })
		if err != nil {
			t.Fatal(err)
		}
		expected := []any{0, 2, 4, 6, 8}
		if len(res) != len(expected) {
			t.Fatalf("Map result len = %d, want %d", len(res), len(expected))
		}
		for i, v := range expected {
			if res[i] != v {
				t.Errorf("Map result[%d] = %v, want %v", i, res[i], v)
			}
		}
	})

	t.Run("MultiplyByTwo", func(t *testing.T) {
		data := []any{float64(1), float64(2), float64(3), float64(4), float64(5)}
		cfg := DefaultConfig()
		cfg.MaxConcurrency = 4
		iter := NewParallelIterator(data, cfg)
		defer iter.Close()

		result, err := iter.Map(func(idx int, val any) (any, error) {
			return val.(float64) * 2, nil
		})

		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(result) != 5 {
			t.Fatalf("expected 5 results, got %d", len(result))
		}
		expected := []float64{2, 4, 6, 8, 10}
		for i, v := range result {
			if v.(float64) != expected[i] {
				t.Errorf("result[%d] = %v, want %v", i, v, expected[i])
			}
		}
	})

	t.Run("ErrorOnOneElement", func(t *testing.T) {
		data := []any{float64(1), float64(2), float64(3)}
		cfg := DefaultConfig()
		cfg.MaxConcurrency = 2
		iter := NewParallelIterator(data, cfg)
		defer iter.Close()

		testErr := errors.New("transform error")
		result, err := iter.Map(func(idx int, val any) (any, error) {
			if idx == 1 {
				return nil, testErr
			}
			return val, nil
		})

		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !errors.Is(err, testErr) {
			t.Errorf("expected testErr, got %v", err)
		}
		if result != nil {
			t.Errorf("expected nil result on error, got %v", result)
		}
	})

	t.Run("ClosedBeforeStartRefusesPartialResult", func(t *testing.T) {
		// ForEach reports Close as success (Close wins over recorded errors), so Map
		// counts transformations itself: a pre-closed iterator delivers nothing, and
		// Map must refuse to return an empty slice as a successful transformation.
		it := NewParallelIterator([]any{1, 2, 3, 4})
		it.Close()

		res, err := it.Map(func(idx int, v any) (any, error) { return v, nil })
		if err == nil || !strings.Contains(err.Error(), "closed before completion") {
			t.Fatalf("Map after Close = %v, %v; want the incomplete error", res, err)
		}
		if res != nil {
			t.Fatalf("Map after Close must not return a partial slice, got %v", res)
		}
	})
}

func TestParallelIteratorFilter(t *testing.T) {
	t.Run("KeepEvenValues", func(t *testing.T) {
		data := []any{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
		cfg := DefaultConfig()
		cfg.MaxConcurrency = 4
		iter := NewParallelIterator(data, cfg)
		defer iter.Close()

		result := iter.Filter(func(idx int, val any) bool {
			return val.(int)%2 == 0
		})

		if len(result) != 5 {
			t.Fatalf("expected 5 results, got %d", len(result))
		}
		expected := []int{2, 4, 6, 8, 10}
		// Filter preserves order of insertion, but parallel execution means
		// order is not guaranteed. Check by presence instead.
		resultSet := map[int]bool{}
		for _, v := range result {
			resultSet[v.(int)] = true
		}
		for _, e := range expected {
			if !resultSet[e] {
				t.Errorf("expected %d in result", e)
			}
		}
	})

	t.Run("ClosedBeforeStartKeepsNothing", func(t *testing.T) {
		// Filter has no error return: a pre-closed iterator evaluates nothing, the
		// incompleteness is surfaced via the documented warning log, and the result
		// covers only evaluated elements — i.e. none.
		it := NewParallelIterator([]any{1, 2, 3})
		it.Close()

		result := it.Filter(func(idx int, val any) bool { return true })
		if len(result) != 0 {
			t.Fatalf("Filter after Close kept %v; want empty (nothing evaluated)", result)
		}
	})
}

func TestParallelIteratorForEachBatch(t *testing.T) {
	t.Run("BatchSizes", func(t *testing.T) {
		data := make([]any, 10)
		for i := range data {
			data[i] = i
		}

		cfg := DefaultConfig()
		cfg.MaxConcurrency = 4
		iter := NewParallelIterator(data, cfg)
		defer iter.Close()

		var batchCalls int64
		var totalItems int64

		err := iter.ForEachBatch(3, func(batchIdx int, batch []any) error {
			atomic.AddInt64(&batchCalls, 1)
			for range batch {
				atomic.AddInt64(&totalItems, 1)
			}
			return nil
		})

		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if batchCalls != 4 {
			t.Errorf("expected 4 batch calls (3+3+3+1), got %d", batchCalls)
		}
		if totalItems != 10 {
			t.Errorf("expected 10 total items, got %d", totalItems)
		}
	})

	// Non-positive batch size falls back to the internal default (100) instead of
	// deadlocking or panicking (boundary).
	t.Run("NonPositiveBatchSizeFallsBack", func(t *testing.T) {
		iter := NewParallelIterator([]any{1, 2, 3})
		defer iter.Close()

		calls := 0
		err := iter.ForEachBatchWithContext(context.Background(), 0, func(_ int, items []any) error {
			calls++
			if len(items) == 0 {
				t.Error("empty batch delivered")
			}
			return nil
		})
		if err != nil {
			t.Fatalf("ForEachBatchWithContext(batchSize=0): %v", err)
		}
		if calls != 1 {
			t.Errorf("3 items under the 100-item fallback = %d batches, want 1", calls)
		}
	})
}

// TestParallelIteratorPanicRecovery verifies the panic-net audit: a panic inside a user-provided callback
// is recovered and surfaced as an error rather than crashing the process. Mirrors the guarantee
// already provided by the JSONL worker (see processor_streamjsonl.go). If the recover guard
// is removed, the panic propagates and the test binary aborts — so this test pins the guard.
func TestParallelIteratorPanicRecovery(t *testing.T) {
	data := make([]any, 10)
	for i := range data {
		data[i] = i
	}

	t.Run("ForEach", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxConcurrency = 4
		iter := NewParallelIterator(data, cfg)
		defer iter.Close()

		err := iter.ForEach(func(idx int, val any) error {
			if idx == 3 {
				panic("boom from ForEach callback")
			}
			return nil
		})
		if err == nil {
			t.Fatal("expected error from panicking callback, got nil")
		}
		if !strings.Contains(err.Error(), "panicked") {
			t.Errorf("expected error to mention panic, got: %v", err)
		}
	})

	t.Run("ForEachBatch", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxConcurrency = 4
		iter := NewParallelIterator(data, cfg)
		defer iter.Close()

		err := iter.ForEachBatch(3, func(batchIdx int, batch []any) error {
			if batchIdx == 1 {
				panic("boom from ForEachBatch callback")
			}
			return nil
		})
		if err == nil {
			t.Fatal("expected error from panicking callback, got nil")
		}
		if !strings.Contains(err.Error(), "panicked") {
			t.Errorf("expected error to mention panic, got: %v", err)
		}
	})
}

// TestParallelIteratorBatchErrorAndEmpty pins the plain (non-panic) callback error propagation
// of ForEachBatch — the panic path is covered by TestParallelIteratorPanicRecovery above —
// and Map/Filter on empty data (zero workers short-circuit to a nil error and an empty result).
func TestParallelIteratorBatchErrorAndEmpty(t *testing.T) {
	t.Run("ForEachBatch propagates callback error", func(t *testing.T) {
		iter := NewParallelIterator([]any{1, 2, 3})
		defer iter.Close()

		testErr := errors.New("batch callback error")
		err := iter.ForEachBatch(2, func(batchIdx int, batch []any) error {
			if batchIdx == 0 {
				return testErr
			}
			return nil
		})
		if !errors.Is(err, testErr) {
			t.Errorf("ForEachBatch should propagate the callback error, got %v", err)
		}
	})

	t.Run("Map on empty data returns empty result", func(t *testing.T) {
		iter := NewParallelIterator([]any{})
		defer iter.Close()

		result, err := iter.Map(func(idx int, val any) (any, error) { return val, nil })
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(result) != 0 {
			t.Errorf("Map on empty data = %v, want empty result", result)
		}
	})

	t.Run("Filter on empty data returns empty result", func(t *testing.T) {
		iter := NewParallelIterator([]any{})
		defer iter.Close()

		result := iter.Filter(func(idx int, val any) bool { return true })
		if len(result) != 0 {
			t.Errorf("Filter on empty data = %v, want empty result", result)
		}
	})
}

// ============================================================================
// StreamIterator / StreamObjectIterator / BatchIterator TESTS
// (merged from stream_iterator_test.go)
// ============================================================================

func TestStreamIterator(t *testing.T) {
	t.Run("IterateArray", func(t *testing.T) {
		input := `[1,2,3]`
		iter := NewStreamIterator(strings.NewReader(input))

		var values []any
		var indices []int
		for iter.Next() {
			values = append(values, iter.Value())
			indices = append(indices, iter.Index())
		}

		if err := iter.Err(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(values) != 3 {
			t.Fatalf("expected 3 values, got %d", len(values))
		}
		// JSON numbers decode as float64
		expectedValues := []any{float64(1), float64(2), float64(3)}
		for i, v := range values {
			if v.(float64) != expectedValues[i].(float64) {
				t.Errorf("values[%d] = %v, want %v", i, v, expectedValues[i])
			}
		}
		expectedIndices := []int{0, 1, 2}
		for i, idx := range indices {
			if idx != expectedIndices[i] {
				t.Errorf("indices[%d] = %d, want %d", i, idx, expectedIndices[i])
			}
		}
	})

	t.Run("EmptyArray", func(t *testing.T) {
		input := `[]`
		iter := NewStreamIterator(strings.NewReader(input))

		if iter.Next() {
			t.Error("expected Next() to return false for empty array")
		}
		if err := iter.Err(); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("InvalidJSON", func(t *testing.T) {
		input := `not json`
		iter := NewStreamIterator(strings.NewReader(input))

		if iter.Next() {
			t.Error("expected Next() to return false for invalid JSON")
		}
		if err := iter.Err(); err == nil {
			t.Error("expected Err() to return non-nil for invalid JSON")
		}
	})

	t.Run("ValueBeforeNext", func(t *testing.T) {
		input := `[1,2,3]`
		iter := NewStreamIterator(strings.NewReader(input))

		val := iter.Value()
		if val != nil {
			t.Errorf("expected Value() before Next() to return nil, got %v", val)
		}
	})

	t.Run("ErrAfterCleanIteration", func(t *testing.T) {
		input := `[1,2,3]`
		iter := NewStreamIterator(strings.NewReader(input))

		for iter.Next() {
			// drain all elements
		}

		if err := iter.Err(); err != nil {
			t.Errorf("expected Err() to be nil after clean iteration, got %v", err)
		}
	})

	t.Run("LargeArray", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteByte('[')
		const n = 1000
		for i := 0; i < n; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString("1")
		}
		sb.WriteByte(']')

		iter := NewStreamIterator(strings.NewReader(sb.String()))

		count := 0
		for iter.Next() {
			count++
		}

		if err := iter.Err(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if count != n {
			t.Errorf("expected %d elements, got %d", n, count)
		}
	})
}

// TestStreamIteratorMalformedInput pins StreamIterator behavior on truncated and trailing-garbage
// array streams (stdlib decoder semantics): truncation mid-stream surfaces as an error
// on the NEXT call AFTER the already-valid elements were delivered (partial delivery, then Err()
// != nil), while garbage after the closing bracket is never read — iteration ends cleanly
// with Err() == nil, so trailing garbage is NOT detected by this iterator.
func TestStreamIteratorMalformedInput(t *testing.T) {
	t.Run("truncated after valid elements delivers them then errors", func(t *testing.T) {
		iter := NewStreamIterator(strings.NewReader(`[1,2,`))

		var got []any
		for iter.Next() {
			got = append(got, iter.Value())
		}

		if !equalValues(got, []any{float64(1), float64(2)}) {
			t.Errorf("delivered %v, want [1 2] before the error surfaced", got)
		}
		if err := iter.Err(); err == nil {
			t.Error("expected Err() to report the mid-stream truncation, got nil")
		}
	})

	t.Run("trailing garbage after closing bracket is not detected", func(t *testing.T) {
		iter := NewStreamIterator(strings.NewReader(`[1,2] x`))

		var got []any
		for iter.Next() {
			got = append(got, iter.Value())
		}

		if !equalValues(got, []any{float64(1), float64(2)}) {
			t.Errorf("delivered %v, want [1 2]", got)
		}
		if err := iter.Err(); err != nil {
			t.Errorf("trailing garbage after the closing bracket is unread: want Err() nil, got %v", err)
		}
	})
}

func TestStreamObjectIterator(t *testing.T) {
	t.Run("IterateObject", func(t *testing.T) {
		input := `{"a":1,"b":2}`
		iter := NewStreamObjectIterator(strings.NewReader(input))

		keys := map[string]any{}
		for iter.Next() {
			keys[iter.Key()] = iter.Value()
		}

		if err := iter.Err(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(keys) != 2 {
			t.Fatalf("expected 2 keys, got %d", len(keys))
		}
		if v, ok := keys["a"]; !ok || v.(float64) != 1 {
			t.Errorf("key 'a' = %v, want 1", v)
		}
		if v, ok := keys["b"]; !ok || v.(float64) != 2 {
			t.Errorf("key 'b' = %v, want 2", v)
		}
	})

	t.Run("EmptyObject", func(t *testing.T) {
		input := `{}`
		iter := NewStreamObjectIterator(strings.NewReader(input))

		if iter.Next() {
			t.Error("expected Next() to return false for empty object")
		}
		if err := iter.Err(); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("InvalidJSON", func(t *testing.T) {
		input := `not json`
		iter := NewStreamObjectIterator(strings.NewReader(input))

		if iter.Next() {
			t.Error("expected Next() to return false for invalid JSON")
		}
		if err := iter.Err(); err == nil {
			t.Error("expected Err() to return non-nil for invalid JSON")
		}
	})

	t.Run("KeyValueBeforeNext", func(t *testing.T) {
		input := `{"a":1}`
		iter := NewStreamObjectIterator(strings.NewReader(input))

		if key := iter.Key(); key != "" {
			t.Errorf("expected Key() before Next() to return empty string, got %q", key)
		}
		if val := iter.Value(); val != nil {
			t.Errorf("expected Value() before Next() to return nil, got %v", val)
		}
	})

	t.Run("NestedValues", func(t *testing.T) {
		input := `{"str":"hello","num":42,"bool":true,"arr":[1,2],"obj":{"nested":1}}`
		iter := NewStreamObjectIterator(strings.NewReader(input))

		result := map[string]any{}
		for iter.Next() {
			result[iter.Key()] = iter.Value()
		}

		if err := iter.Err(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if v, ok := result["str"]; !ok || v.(string) != "hello" {
			t.Errorf("key 'str' = %v, want 'hello'", v)
		}
		if v, ok := result["num"]; !ok || v.(float64) != 42 {
			t.Errorf("key 'num' = %v, want 42", v)
		}
		if v, ok := result["bool"]; !ok || v.(bool) != true {
			t.Errorf("key 'bool' = %v, want true", v)
		}
		if v, ok := result["arr"]; !ok {
			t.Errorf("key 'arr' missing")
		} else if arr, ok := v.([]any); !ok || len(arr) != 2 {
			t.Errorf("key 'arr' = %v, want array of 2 elements", v)
		}
		if v, ok := result["obj"]; !ok {
			t.Errorf("key 'obj' missing")
		} else if obj, ok := v.(map[string]any); !ok || obj["nested"].(float64) != 1 {
			t.Errorf("key 'obj' = %v, want object with nested=1", v)
		}
	})
}

func TestBatchIterator(t *testing.T) {
	t.Run("ExactMultiple", func(t *testing.T) {
		data := []any{float64(1), float64(2), float64(3), float64(4), float64(5), float64(6)}
		cfg := DefaultConfig()
		cfg.MaxBatchSize = 3
		iter := NewBatchIterator(data, cfg)

		batch1 := iter.NextBatch()
		if len(batch1) != 3 {
			t.Fatalf("batch 1: expected 3 items, got %d", len(batch1))
		}

		batch2 := iter.NextBatch()
		if len(batch2) != 3 {
			t.Fatalf("batch 2: expected 3 items, got %d", len(batch2))
		}

		if iter.HasNext() {
			t.Error("expected HasNext() to be false after all batches consumed")
		}

		batch3 := iter.NextBatch()
		if batch3 != nil {
			t.Errorf("expected nil after all batches, got %v", batch3)
		}
	})

	t.Run("NonMultiple", func(t *testing.T) {
		data := []any{1, 2, 3, 4, 5, 6, 7}
		cfg := DefaultConfig()
		cfg.MaxBatchSize = 3
		iter := NewBatchIterator(data, cfg)

		batchSizes := []int{}
		for iter.HasNext() {
			batch := iter.NextBatch()
			batchSizes = append(batchSizes, len(batch))
		}

		expected := []int{3, 3, 1}
		if len(batchSizes) != len(expected) {
			t.Fatalf("expected %d batches, got %d", len(expected), len(batchSizes))
		}
		for i, size := range batchSizes {
			if size != expected[i] {
				t.Errorf("batch %d: size=%d, want %d", i, size, expected[i])
			}
		}
	})

	t.Run("EmptyData", func(t *testing.T) {
		data := []any{}
		cfg := DefaultConfig()
		cfg.MaxBatchSize = 3
		iter := NewBatchIterator(data, cfg)

		batch := iter.NextBatch()
		if batch != nil {
			t.Errorf("expected nil for empty data, got %v", batch)
		}
		if iter.HasNext() {
			t.Error("expected HasNext() to be false for empty data")
		}
	})

	t.Run("NoCfgUsesDefaultMaxBatchSize", func(t *testing.T) {
		// No-cfg resolves DefaultConfig: MaxBatchSize 2000 swallows all 150 items
		// into one batch. NewBatchIterator clamps only its own path (TotalBatches
		// pins the direct-struct non-positive branch separately).
		data := make([]any, 150)
		for i := range data {
			data[i] = i
		}

		iter := NewBatchIterator(data)
		sizes := []int{}
		for iter.HasNext() {
			sizes = append(sizes, len(iter.NextBatch()))
		}
		if len(sizes) != 1 || sizes[0] != 150 {
			t.Errorf("batch sizes = %v; want [150] (single default-sized batch)", sizes)
		}
	})

	t.Run("NonPositiveSizeClampsTo100", func(t *testing.T) {
		data := make([]any, 150)
		for i := range data {
			data[i] = i
		}

		iter := NewBatchIterator(data, Config{MaxBatchSize: -5})
		sizes := []int{}
		for iter.HasNext() {
			sizes = append(sizes, len(iter.NextBatch()))
		}
		if len(sizes) != 2 || sizes[0] != 100 || sizes[1] != 50 {
			t.Errorf("batch sizes = %v; want [100 50] (non-positive clamps to 100)", sizes)
		}
	})

	t.Run("SingleItem", func(t *testing.T) {
		data := []any{"only"}
		cfg := DefaultConfig()
		cfg.MaxBatchSize = 3
		iter := NewBatchIterator(data, cfg)

		batch := iter.NextBatch()
		if len(batch) != 1 {
			t.Fatalf("expected 1 item, got %d", len(batch))
		}
		if batch[0] != "only" {
			t.Errorf("expected 'only', got %v", batch[0])
		}
		if iter.HasNext() {
			t.Error("expected HasNext() to be false after single item")
		}
	})

	t.Run("Reset", func(t *testing.T) {
		data := []any{1, 2, 3, 4}
		cfg := DefaultConfig()
		cfg.MaxBatchSize = 2
		iter := NewBatchIterator(data, cfg)

		// Consume first batch
		batch1 := iter.NextBatch()
		if len(batch1) != 2 {
			t.Fatalf("first batch: expected 2 items, got %d", len(batch1))
		}

		// Reset
		iter.Reset()

		if !iter.HasNext() {
			t.Error("expected HasNext() to be true after Reset()")
		}
		if iter.CurrentIndex() != 0 {
			t.Errorf("expected CurrentIndex()=0 after Reset(), got %d", iter.CurrentIndex())
		}
		if iter.Remaining() != 4 {
			t.Errorf("expected Remaining()=4 after Reset(), got %d", iter.Remaining())
		}

		// Consume again from start
		batchAfterReset := iter.NextBatch()
		if len(batchAfterReset) != 2 {
			t.Fatalf("batch after reset: expected 2 items, got %d", len(batchAfterReset))
		}
		if batchAfterReset[0] != 1 || batchAfterReset[1] != 2 {
			t.Errorf("batch after reset: expected [1,2], got %v", batchAfterReset)
		}
	})

	// TotalBatches rows moved to TestBatchIterator_TotalBatches (
	// consolidation with TestBatchIterator_TotalBatchesEdges).

	t.Run("CurrentIndexAndRemaining", func(t *testing.T) {
		data := []any{1, 2, 3, 4, 5}
		cfg := DefaultConfig()
		cfg.MaxBatchSize = 2
		iter := NewBatchIterator(data, cfg)

		if idx := iter.CurrentIndex(); idx != 0 {
			t.Errorf("initial CurrentIndex() = %d, want 0", idx)
		}
		if rem := iter.Remaining(); rem != 5 {
			t.Errorf("initial Remaining() = %d, want 5", rem)
		}

		iter.NextBatch() // consumes 2 items

		if idx := iter.CurrentIndex(); idx != 2 {
			t.Errorf("after 1 batch CurrentIndex() = %d, want 2", idx)
		}
		if rem := iter.Remaining(); rem != 3 {
			t.Errorf("after 1 batch Remaining() = %d, want 3", rem)
		}

		iter.NextBatch() // consumes 2 more items

		if idx := iter.CurrentIndex(); idx != 4 {
			t.Errorf("after 2 batches CurrentIndex() = %d, want 4", idx)
		}
		if rem := iter.Remaining(); rem != 1 {
			t.Errorf("after 2 batches Remaining() = %d, want 1", rem)
		}

		iter.NextBatch() // consumes last item

		if idx := iter.CurrentIndex(); idx != 5 {
			t.Errorf("after 3 batches CurrentIndex() = %d, want 5", idx)
		}
		if rem := iter.Remaining(); rem != 0 {
			t.Errorf("after 3 batches Remaining() = %d, want 0", rem)
		}
	})
}

// TestIteratorReset verifies Reset clears iteration state and cached map keys,
// leaving an iterator that yields nothing until ResetWith supplies new data.
func TestIteratorReset(t *testing.T) {
	it := NewIterator(map[string]any{"a": 1, "b": 2})

	// Consume one element so initKeysOnce caches the key slice.
	if _, ok := it.Next(); !ok {
		t.Fatal("first Next() on fresh iterator should succeed")
	}
	if len(it.keys) == 0 {
		t.Fatal("map iteration should have cached keys after first Next()")
	}

	it.Reset()

	if it.data != nil || it.position != 0 || it.keys != nil {
		t.Errorf("Reset should clear data/position/keys, got data=%v position=%d keys=%v",
			it.data, it.position, it.keys)
	}
	if it.HasNext() {
		t.Error("HasNext after Reset should be false")
	}
	if _, ok := it.Next(); ok {
		t.Error("Next after Reset should return ok=false")
	}
}

// TestIteratorResetWith verifies iterator reuse on new data and, critically,
// that the sync.Once reset makes initKeysOnce re-collect keys for the new map
// instead of serving stale keys from the previous structure.
func TestIteratorResetWith(t *testing.T) {
	it := NewIterator(map[string]any{"a": 1, "b": 2, "c": 3})
	for it.HasNext() {
		it.Next()
	}

	// Reuse on an array: keys stay unused, elements come in order.
	it.ResetWith([]any{"x", "y"})
	var got []any
	for it.HasNext() {
		v, ok := it.Next()
		if !ok {
			t.Fatal("Next returned ok=false while HasNext was true")
		}
		got = append(got, v)
	}
	if len(got) != 2 || got[0] != "x" || got[1] != "y" {
		t.Errorf("ResetWith(array) iteration = %v, want [x y]", got)
	}

	// Reuse on a different map: keys must be re-initialized for the new data.
	it.ResetWith(map[string]any{"k": 42})
	if v, ok := it.Next(); !ok || v != 42 {
		t.Errorf("ResetWith(map) first Next = (%v, %v), want (42, true)", v, ok)
	}
	if len(it.keys) != 1 || it.keys[0] != "k" {
		t.Errorf("ResetWith should re-collect keys for the new map, got %v", it.keys)
	}
	if it.HasNext() {
		t.Error("single-key map should be exhausted after one Next()")
	}
}

// TestForeach_ScalarRootSplitContract pins the documented scalar-root split across the Foreach
// family (processor_iterate.go doc): the bare Foreach variants (ForeachWithError /
// ForeachWithPath) silently no-op with zero callbacks and nil error, while the Path-and-*
// variants (ForeachWithPathAndIterator / ForeachWithPathAndControl) return ErrTypeMismatch
// for the same input — callers who need a scalar root to be an error must pick the Path variants.
func TestForeach_ScalarRootSplitContract(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	const scalar = `42`

	t.Run("ForeachWithError no-ops silently", func(t *testing.T) {
		calls := 0
		if err := p.ForeachWithError(scalar, ".", func(key any, item *IterableValue) error {
			calls++
			return nil
		}); err != nil {
			t.Errorf("err = %v, want nil (documented silent no-op)", err)
		}
		if calls != 0 {
			t.Errorf("calls = %d, want 0", calls)
		}
	})

	t.Run("ForeachWithPath no-ops silently", func(t *testing.T) {
		calls := 0
		p.ForeachWithPath(scalar, ".", func(key any, item *IterableValue) {
			calls++
		})
		if calls != 0 {
			t.Errorf("calls = %d, want 0", calls)
		}
	})

	t.Run("ForeachWithPathAndIterator reports ErrTypeMismatch", func(t *testing.T) {
		calls := 0
		err := p.ForeachWithPathAndIterator(scalar, ".", func(key any, item *IterableValue, path string) IteratorControl {
			calls++
			return IteratorNormal
		})
		if !errors.Is(err, ErrTypeMismatch) {
			t.Errorf("err = %v, want ErrTypeMismatch", err)
		}
		if calls != 0 {
			t.Errorf("calls = %d, want 0 (fail before any callback)", calls)
		}
	})

	t.Run("ForeachWithPathAndControl reports ErrTypeMismatch", func(t *testing.T) {
		err := p.ForeachWithPathAndControl(scalar, ".", func(key any, value any) IteratorControl {
			return IteratorNormal
		})
		if !errors.Is(err, ErrTypeMismatch) {
			t.Errorf("err = %v, want ErrTypeMismatch", err)
		}
	})
}

// TestForeachReturn covers the package-level ForeachReturn wrapper: iteration over top-level
// keys, the documented contract that mutations to an item's underlying data are reflected
// in the returned string, and the invalid-JSON error path.
func TestForeachReturn(t *testing.T) {
	jsonStr := `{"items":[1,2,3],"meta":{"name":"list"}}`

	count := 0
	result, err := ForeachReturn(jsonStr, func(key any, item *IterableValue) {
		count++
		if key == "meta" {
			// IterableValue is read-only; mutate the object it wraps.
			if m, ok := item.GetData().(map[string]any); ok {
				m["name"] = "renamed"
			}
		}
	})
	if err != nil {
		t.Fatalf("ForeachReturn error: %v", err)
	}
	if count != 2 {
		t.Errorf("callback ran %d times, want 2 (top-level keys)", count)
	}
	if result == "" {
		t.Fatal("ForeachReturn should return a non-empty JSON string")
	}
	var check map[string]any
	if err := json.Unmarshal([]byte(result), &check); err != nil {
		t.Fatalf("ForeachReturn result is not valid JSON: %v (result=%s)", err, result)
	}
	meta, ok := check["meta"].(map[string]any)
	if !ok || meta["name"] != "renamed" {
		t.Errorf(`result["meta"]["name"] = %v, want "renamed" (mutation not reflected)`, check["meta"])
	}
	if items, ok := check["items"].([]any); !ok || len(items) != 3 {
		t.Errorf(`result["items"] = %v, want the original 3-element array`, check["items"])
	}

	if _, err := ForeachReturn(`{invalid`, func(key any, item *IterableValue) {}); err == nil {
		t.Error("ForeachReturn on invalid JSON should return an error")
	} else if !errors.Is(err, ErrInvalidJSON) {
		t.Errorf("ForeachReturn on invalid JSON should wrap ErrInvalidJSON, got %v", err)
	}

	// Input-shape rows: the wrapper iterates whatever the root is — array
	// elements with their integer indices, and scalars/empty objects with zero
	// callbacks — and re-marshals the untouched root.
	t.Run("processor method mirrors package function", func(t *testing.T) {
		processor, err := New(DefaultConfig())
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer processor.Close()

		count := 0
		result, err := processor.ForeachReturn(`{"items":[1,2,3]}`, func(key any, item *IterableValue) {
			count++
		})
		if err != nil {
			t.Fatalf("processor.ForeachReturn error: %v", err)
		}
		if count != 1 {
			t.Errorf("count = %d, want 1 (just 'items' key)", count)
		}
		if result == "" {
			t.Fatal("processor.ForeachReturn should return a non-empty JSON string")
		}
		var check map[string]any
		if err := json.Unmarshal([]byte(result), &check); err != nil {
			t.Fatalf("result is not valid JSON: %v", err)
		}
		if items, ok := check["items"].([]any); !ok || len(items) != 3 {
			t.Errorf(`result["items"] = %v, want the original 3-element array`, check["items"])
		}
	})

	t.Run("root array yields indexed elements", func(t *testing.T) {
		var keys []int
		result, err := ForeachReturn(`[1,2,3]`, func(key any, item *IterableValue) {
			k, ok := key.(int)
			if !ok {
				t.Errorf("array key = %v (%T), want int index", key, key)
			}
			keys = append(keys, k)
		})
		if err != nil {
			t.Fatalf("ForeachReturn error: %v", err)
		}
		if !equalValues(keys, []int{0, 1, 2}) {
			t.Errorf("keys = %v, want [0 1 2]", keys)
		}
		var parsed any
		if err := json.Unmarshal([]byte(result), &parsed); err != nil {
			t.Fatalf("result is not valid JSON: %v (%s)", err, result)
		}
		if !equalValues(parsed, []any{float64(1), float64(2), float64(3)}) {
			t.Errorf("result = %s, want the original array", result)
		}
	})

	t.Run("root scalar yields zero callbacks", func(t *testing.T) {
		count := 0
		result, err := ForeachReturn(`42`, func(key any, item *IterableValue) {
			count++
		})
		if err != nil {
			t.Fatalf("ForeachReturn error: %v", err)
		}
		if count != 0 {
			t.Errorf("scalar root: got %d callbacks, want 0", count)
		}
		var parsed any
		if err := json.Unmarshal([]byte(result), &parsed); err != nil {
			t.Fatalf("result is not valid JSON: %v (%s)", err, result)
		}
		if !equalValues(parsed, float64(42)) {
			t.Errorf("result = %s, want 42", result)
		}
	})

	t.Run("empty object yields zero callbacks and empty result", func(t *testing.T) {
		count := 0
		result, err := ForeachReturn(`{}`, func(key any, item *IterableValue) {
			count++
		})
		if err != nil {
			t.Fatalf("ForeachReturn error: %v", err)
		}
		if count != 0 {
			t.Errorf("empty object: got %d callbacks, want 0", count)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(result), &parsed); err != nil {
			t.Fatalf("result is not valid JSON: %v (%s)", err, result)
		}
		if len(parsed) != 0 {
			t.Errorf("result = %s, want {}", result)
		}
	})
}

// TestIterableValueReleaseDoubleGuard covers Release's double-put guard: a second Release
// on an already-released value must be a no-op, not a second pool.Put of the same instance,
// and the payload must stay cleared afterwards (the owning loop recycles with data already nil;
// the concurrent double-release variant is pinned by TestGEN001_IterableValuePoolConcurrentRelease).
func TestIterableValueReleaseDoubleGuard(t *testing.T) {
	iv := newIterableValue(map[string]any{"a": 1})
	iv.Release()
	iv.Release() // must not panic or double-put the pooled value
	if got := iv.Get("a"); got != nil {
		t.Errorf("Get after double Release = %v, want nil (payload stays cleared)", got)
	}
}

// TestBatchIterator_TotalBatches merges the NewBatchIterator-level table with the former
// in-package TestBatchIterator_TotalBatchesEdges degenerate rows: TotalBatches is ceiling
// division of data length by batch size, and 0 for a non-positive size. NewBatchIterator clamps
// non-positive sizes to 100, so the <=0 branch is reachable only
// via in-package construction (direct=true).
func TestBatchIterator_TotalBatches(t *testing.T) {
	tests := []struct {
		name      string
		dataLen   int
		batchSize int
		direct    bool // construct BatchIterator directly, bypassing NewBatchIterator's clamp
		want      int
	}{
		{"exact multiple", 6, 3, false, 2},
		{"non multiple ragged tail", 7, 3, false, 3},
		{"single batch", 3, 5, false, 1},
		{"empty data", 0, 3, false, 0},
		{"one item", 1, 5, false, 1},
		{"zero batch size", 5, 0, true, 0},
		{"negative batch size", 5, -3, true, 0},
		{"exact division", 5, 5, true, 1},
		{"ragged tail direct", 5, 2, true, 3},
		{"batch larger than data", 5, 10, true, 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := make([]any, tt.dataLen)
			var it *BatchIterator
			if tt.direct {
				it = &BatchIterator{data: data, batchSize: tt.batchSize}
			} else {
				cfg := DefaultConfig()
				cfg.MaxBatchSize = tt.batchSize
				it = NewBatchIterator(data, cfg)
			}
			if got := it.TotalBatches(); got != tt.want {
				t.Errorf("TotalBatches(len=%d, size=%d) = %d, want %d", tt.dataLen, tt.batchSize, got, tt.want)
			}
		})
	}
}

// TestStreamIterator_TopLevelShapes pins the object-document rejection of StreamIterator
// (any non-array delimiter must surface the expects-a-JSON-array error); the scalar-yields-once
// contract lives in TestStreamIteratorSingleValue's table.
func TestStreamIterator_TopLevelShapes(t *testing.T) {
	t.Run("objectDocumentRejected", func(t *testing.T) {
		it := NewStreamIterator(strings.NewReader(`{"a":1}`))
		if it.Next() {
			t.Fatal("Next on an object document must return false")
		}
		if it.Err() == nil || !strings.Contains(it.Err().Error(), "expects a JSON array") {
			t.Errorf("Err = %v, want the expects-a-JSON-array error", it.Err())
		}
	})
}

// errAfterNReader yields n bytes from the wrapped reader, then fails once
// with err before any clean EOF — used to exercise the sizeLimitedReader
// probe path after the byte budget is exhausted.
type errAfterNReader struct {
	r      io.Reader
	n      int
	err    error
	failed bool
}

func (e *errAfterNReader) Read(p []byte) (int, error) {
	if e.n <= 0 {
		if !e.failed {
			e.failed = true
			return 0, e.err
		}
		return 0, io.EOF
	}
	if len(p) > e.n {
		p = p[:e.n]
	}
	n, err := e.r.Read(p)
	e.n -= n
	return n, err
}

// TestStreamIterators_EmptyAndTruncatedContracts pins the documented end-of-stream contracts:
// StreamIterator ends an EMPTY stream cleanly with Err()==nil while StreamObjectIterator reports
// io.EOF for the same input (check per-type, not cross-engine); a non-positive BufferSize falls
// back to the engine default. Truncation-inside-a-shape (elements delivered then an error) and
// the size-limit probe path have their stronger pins in TestStreamIteratorMalformedInput and
// jsonl_test.go's TestStreamObjectIterator_NextBranches.
func TestStreamIterators_EmptyAndTruncatedContracts(t *testing.T) {
	t.Run("empty array stream ends cleanly with nil error", func(t *testing.T) {
		it := NewStreamIterator(strings.NewReader(``))
		if it.Next() {
			t.Fatal("empty stream must not yield")
		}
		if it.Err() != nil {
			t.Errorf("Err = %v, want nil (documented clean end)", it.Err())
		}
	})

	t.Run("empty object stream reports io.EOF", func(t *testing.T) {
		it := NewStreamObjectIterator(strings.NewReader(``))
		if it.Next() {
			t.Fatal("empty stream must not yield")
		}
		if !errors.Is(it.Err(), io.EOF) {
			t.Errorf("Err = %v, want io.EOF (documented sister contract)", it.Err())
		}
	})

	t.Run("value decode error surfaces on the object iterator", func(t *testing.T) {
		it := NewStreamObjectIterator(strings.NewReader(`{"a":}`))
		if it.Next() {
			t.Fatal("malformed value must not yield")
		}
		if it.Err() == nil || !strings.Contains(it.Err().Error(), "invalid character") {
			t.Errorf("Err = %v, want the decode error", it.Err())
		}
	})

	t.Run("non-positive buffer size falls back to the default", func(t *testing.T) {
		it := NewStreamIterator(strings.NewReader(`[1,2]`), Config{BufferSize: -1})
		var got []any
		for it.Next() {
			got = append(got, it.Value())
		}
		if it.Err() != nil || len(got) != 2 {
			t.Errorf("vals = %v, Err = %v; want [1 2] with nil Err", got, it.Err())
		}

		obj := NewStreamObjectIterator(strings.NewReader(`{"k":1}`), Config{BufferSize: -1})
		if !obj.Next() || obj.Key() != "k" || obj.Value() != float64(1) {
			t.Errorf("k/v = %q/%v, want k/1", obj.Key(), obj.Value())
		}
	})

	t.Run("reader error after the size limit is exhausted surfaces from the probe path", func(t *testing.T) {
		// remain hits 0 exactly at the limit; the decoder's next read goes
		// through the probe loop, which must surface the underlying error
		// (not misread it as a clean end or a size violation).
		sentinel := errors.New("probe reader failure")
		r := &errAfterNReader{r: strings.NewReader("[1,2,3]"), n: 3, err: sentinel}
		si := NewStreamIterator(r, smallStreamCfg(3))
		if err := collectStream(si); !errors.Is(err, sentinel) {
			t.Fatalf("got %v, want the underlying sentinel from the probe path", err)
		}
	})

	t.Run("truncated array tail surfaces the closing-bracket decode error", func(t *testing.T) {
		// "[1" : More() goes false at EOF and the closing-bracket Token() fails —
		// the error must be latched (not swallowed as a clean end).
		it := NewStreamIterator(strings.NewReader(`[1`))
		if !it.Next() || it.Value() != float64(1) {
			t.Fatalf("first element = yielded %v; want 1", it.Value())
		}
		if it.Next() {
			t.Fatal("truncated tail must not yield a second element")
		}
		if it.Err() == nil {
			t.Fatal("Err = nil; want the closing-bracket decode error")
		}
	})

	t.Run("truncated object tail surfaces the closing-brace decode error", func(t *testing.T) {
		it := NewStreamObjectIterator(strings.NewReader(`{"a":1`))
		if !it.Next() || it.Key() != "a" || it.Value() != float64(1) {
			t.Fatalf("first pair = %q/%v; want a/1", it.Key(), it.Value())
		}
		if it.Next() {
			t.Fatal("truncated tail must not yield a second pair")
		}
		if it.Err() == nil {
			t.Fatal("Err = nil; want the closing-brace decode error")
		}
	})

	t.Run("nil inner reader surfaces as the family error", func(t *testing.T) {
		// NewStreamIterator wraps any reader it is given; a nil io.Reader must
		// surface as the family's normal error on first Next, not a panic inside
		// the decoder chain.
		it := NewStreamIterator(nil)
		if it.Next() {
			t.Fatal("nil inner reader must not yield")
		}
		if err := it.Err(); err == nil || !strings.Contains(err.Error(), "reader cannot be nil") {
			t.Fatalf("Err = %v; want the nil-reader error", err)
		}
	})

	t.Run("always-empty source after the size limit hits the probe bound", func(t *testing.T) {
		// A source that keeps returning (0, nil) — legal per io.Reader — must still
		// terminate once the size cap is reached: the at-limit probe loop bounds the
		// spin at maxConsecutiveEmptyProbes and surfaces io.ErrNoProgress (bufio
		// convention). "[1" at limit 2 exhausts remain mid-document, forcing the
		// decoder's next read through the probe path (which fires before the first
		// element validates on this Go build's decoder).
		r := &spinForeverAfterBytes{data: []byte("[1")}
		it := NewStreamIterator(r, smallStreamCfg(2))
		if err := collectStream(it); !errors.Is(err, io.ErrNoProgress) {
			t.Fatalf("Err = %v; want io.ErrNoProgress from the probe bound", err)
		}
		if it.Index() != -1 {
			t.Fatalf("Index = %d; want -1 (no element ever yielded)", it.Index())
		}
	})

	t.Run("clean EOF exactly at the limit ends via the probe", func(t *testing.T) {
		// Exactly-at-limit input is legal: the probe must distinguish a genuinely
		// exhausted source (io.EOF from the probe, resurfaced by the decoder as a
		// terminal decode error — this Go build reports "unexpected end of JSON
		// input") from an oversized one (ErrSizeLimit — pinned by
		// TestStreamIteratorSizeLimitBoundaries). The element before the cap yields.
		r := &errAfterNReader{r: strings.NewReader("[1,"), n: 3, err: io.EOF}
		it := NewStreamIterator(r, smallStreamCfg(3))
		if !it.Next() || it.Value() != float64(1) {
			t.Fatalf("first element = %v; want 1", it.Value())
		}
		err := collectStream(it)
		if err == nil || errors.Is(err, ErrSizeLimit) {
			t.Fatalf("Err = %v; want a terminal non-size-limit error from the at-limit probe", err)
		}
	})

	t.Run("reader dying at the closing token surfaces from the close", func(t *testing.T) {
		// The source fails exactly where the closing bracket/brace read would come
		// from: More() goes false and the close-consume Token() must latch the
		// failure as Err() — never a clean end.
		sentinel := errors.New("closing token reader failure")
		r := &errAfterNReader{r: strings.NewReader("[]"), n: 1, err: sentinel}
		it := NewStreamIterator(r, smallStreamCfg(1))
		if it.Next() {
			t.Fatal("an unclosable array must not yield")
		}
		if err := it.Err(); err == nil || errors.Is(err, ErrSizeLimit) {
			t.Fatalf("Err = %v; want the reader failure latched at the close", err)
		}

		sobj := &errAfterNReader{r: strings.NewReader("{}"), n: 1, err: sentinel}
		oi := NewStreamObjectIterator(sobj, smallStreamCfg(1))
		if oi.Next() {
			t.Fatal("an unclosable object must not yield")
		}
		if err := oi.Err(); err == nil || errors.Is(err, ErrSizeLimit) {
			t.Fatalf("Err = %v; want the reader failure latched at the close", err)
		}
	})
}

// spinForeverAfterBytes yields its data, then reports (0, nil) forever — the io.Reader
// contract's degenerate-but-legal spin, bounded only by sizeLimitedReader's probe loop.
type spinForeverAfterBytes struct {
	data   []byte
	offset int
}

func (r *spinForeverAfterBytes) Read(p []byte) (int, error) {
	if r.offset >= len(r.data) {
		return 0, nil
	}
	n := copy(p, r.data[r.offset:])
	r.offset += n
	return n, nil
}

// ============================================================================
// IterableValue LOOKUP CONTRACTS (merged from iterable_value_lookup_test.go)
// ============================================================================

// TestIterableValueCanonicalIndexAlignment pins IterableValue.Get's simple-dot fast path to
// the canonical index grammar the compiled path uses (indexTokenSegment): negative dot
// indexes count from the end, non-canonical digit tokens ("01") keep property-key semantics
// and never match array elements. Before the alignment the fast path rejected "-1" outright
// and accepted "01" as index 1 — both diverging from Processor.Get on the same document
// (silent data loss / wrong-element reads).
func TestIterableValueCanonicalIndexAlignment(t *testing.T) {
	doc := `[{"items":["a","b","c"],"zero":["x","y"],"nums":{"0":"zero-key"}}]`

	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	// Processor.Get reference verdict — the alignment target (from-the-end read).
	got, err := p.Get(doc, "[0].items.-1")
	if err != nil || got != "c" {
		t.Fatalf("Get([0].items.-1) = %v, %v; want c, nil", got, err)
	}

	// Iterate the wrapper array so item wraps the inner object and Get resolves from it.
	_ = ForeachWithError(doc, "", func(_ any, item *IterableValue) error {
		if v := item.Get("items.-1"); v != "c" {
			t.Fatalf("IterableValue.Get(items.-1) = %v; want c (from-the-end like Get)", v)
		}
		if v := item.Get("items.0"); v != "a" {
			t.Fatalf("IterableValue.Get(items.0) = %v; want a", v)
		}
		if v := item.Get("items.2"); v != "c" {
			t.Fatalf("IterableValue.Get(items.2) = %v; want c", v)
		}
		// Non-canonical digit token: property-key semantics — arrays have no such key,
		// so Get collapses to nil (and must NOT yield the index-1 misread "y").
		if v := item.Get("zero.01"); v != nil {
			t.Fatalf("IterableValue.Get(zero.01) = %v; want nil (01 is a key, not index 1)", v)
		}
		// Out-of-range after from-the-end normalization: nil, not a panic.
		if v := item.Get("items.-99"); v != nil {
			t.Fatalf("IterableValue.Get(items.-99) = %v; want nil", v)
		}
		// Numeric keys on maps keep key semantics ({"0":"zero-key"}).
		if v := item.Get("nums.0"); v != "zero-key" {
			t.Fatalf("IterableValue.Get(nums.0) = %v; want zero-key", v)
		}
		return nil
	})
}

// TestIterableValueNilReceiverSafety pins the the panic-net audit nil-receiver contract: every exported
// IterableValue method tolerates a nil receiver (house convention — see Processor/JSONLWriter)
// and returns the documented zero value instead of panicking. resolveValue/lookup guards cover
// the whole typed-accessor family; GetData/IsNullData/IsEmptyData/ForeachNested/Release carry
// their own.
func TestIterableValueNilReceiverSafety(t *testing.T) {
	var iv *IterableValue

	if got := iv.GetData(); got != nil {
		t.Errorf("nil GetData = %v, want nil", got)
	}
	if got := iv.Get("any"); got != nil {
		t.Errorf("nil Get = %v, want nil", got)
	}
	if got := iv.GetString("k"); got != "" {
		t.Errorf("nil GetString = %q, want empty", got)
	}
	if got := iv.GetInt("k"); got != 0 {
		t.Errorf("nil GetInt = %d, want 0", got)
	}
	if got := iv.GetFloat64("k"); got != 0 {
		t.Errorf("nil GetFloat64 = %v, want 0", got)
	}
	if got := iv.GetBool("k"); got {
		t.Error("nil GetBool = true, want false")
	}
	if got := iv.GetArray("k"); got != nil {
		t.Errorf("nil GetArray = %v, want nil", got)
	}
	if got := iv.GetObject("k"); got != nil {
		t.Errorf("nil GetObject = %v, want nil", got)
	}
	if got := iv.GetWithDefault("k", "def"); got != "def" {
		t.Errorf("nil GetWithDefault = %v, want def", got)
	}
	if got := iv.GetStringWithDefault("k", "def"); got != "def" {
		t.Errorf("nil GetStringWithDefault = %q, want def", got)
	}
	if got := iv.GetIntWithDefault("k", 7); got != 7 {
		t.Errorf("nil GetIntWithDefault = %d, want 7", got)
	}
	if got := iv.GetFloat64WithDefault("k", 1.5); got != 1.5 {
		t.Errorf("nil GetFloat64WithDefault = %v, want 1.5", got)
	}
	if got := iv.GetBoolWithDefault("k", true); !got {
		t.Error("nil GetBoolWithDefault = false, want true")
	}
	if iv.Exists("k") {
		t.Error("nil Exists = true, want false")
	}
	if !iv.IsNull("k") {
		t.Error("nil IsNull = false, want true (missing conflates with null)")
	}
	if !iv.IsNullData() {
		t.Error("nil IsNullData = false, want true")
	}
	if !iv.IsEmptyData() {
		t.Error("nil IsEmptyData = false, want true")
	}
	if !iv.IsEmpty("k") {
		t.Error("nil IsEmpty = false, want true")
	}
	iv.ForeachNested("k", func(any, *IterableValue) {
		t.Error("nil ForeachNested invoked the callback")
	})
	iv.Release() // must not panic
	if iv.Break() == nil {
		t.Error("nil Break = nil, want the break sentinel")
	}
}

// TestStreamIteratorTruncatedContainerCloserError pins the stream epilogue: when the
// container's closing token is missing (truncated input), consumeContainerCloser must
// surface the decode error via Err() — iteration must not report a clean end.
func TestStreamIteratorTruncatedContainerCloserError(t *testing.T) {
	it := NewStreamIterator(strings.NewReader("[1,2"))
	count := 0
	for it.Next() {
		count++
	}
	if count != 2 {
		t.Errorf("iterated %d values, want 2 before the closer error", count)
	}
	if it.Err() == nil {
		t.Fatal("truncated array container must surface an error via Err(), got nil")
	}

	soi := NewStreamObjectIterator(strings.NewReader(`{"a":1`))
	n := 0
	for soi.Next() {
		n++
	}
	if n != 1 {
		t.Errorf("object iterator visited %d entries, want 1", n)
	}
	if soi.Err() == nil {
		t.Fatal("truncated object container must surface an error via Err(), got nil")
	}
}
