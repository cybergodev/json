package json

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// ============================================================================
// JSONL CONFIG TESTS - Using unified Config struct
// ============================================================================

func TestJSONLConfigDefaults(t *testing.T) {
	config := DefaultConfig()

	if config.JSONLBufferSize <= 0 {
		t.Error("JSONLBufferSize should be positive")
	}
	if config.JSONLMaxLineSize <= 0 {
		t.Error("JSONLMaxLineSize should be positive")
	}
	if config.JSONLSkipComments {
		t.Error("JSONLSkipComments should be false by default")
	}
	if config.JSONLContinueOnErr {
		t.Error("JSONLContinueOnErr should be false by default")
	}
}

func TestShouldSkipJSONLLineFromConfig(t *testing.T) {
	// Whitespace-only lines are NOT decided here: skipJSONLLine (the only production caller)
	// unconditionally skips them before this runs — a blank line can never decode as a JSONL
	// record. The blank-line contract is anchored on the production gate in
	// TestSkipJSONLLineAlwaysSkipsBlanks below.
	tests := []struct {
		name     string
		line     []byte
		config   Config
		expected bool
	}{
		{
			name:     "hash_comment_skip",
			line:     []byte("# this is a comment"),
			config:   Config{JSONLSkipComments: true},
			expected: true,
		},
		{
			name:     "double_slash_comment_skip",
			line:     []byte("// this is a comment"),
			config:   Config{JSONLSkipComments: true},
			expected: true,
		},
		{
			name:     "comment_skip_disabled",
			line:     []byte("# this is a comment"),
			config:   Config{JSONLSkipComments: false},
			expected: false,
		},
		{
			name:     "normal_json_not_skipped",
			line:     []byte(`{"key":"value"}`),
			config:   DefaultConfig(),
			expected: false,
		},
		{
			name:     "single_slash_not_comment",
			line:     []byte(`/path/to/file`),
			config:   Config{JSONLSkipComments: true},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := shouldSkipJSONLLineFromConfig(tt.line, &tt.config)
			if result != tt.expected {
				t.Errorf("shouldSkipJSONLLineFromConfig() = %v, want %v", result, tt.expected)
			}
		})
	}
}

// TestSkipJSONLLineAlwaysSkipsBlanks anchors the production gate: blank lines are always
// skipped — a blank line can never decode as a JSONL record, so the engines must never
// deliver one.
func TestSkipJSONLLineAlwaysSkipsBlanks(t *testing.T) {
	cfg := Config{}
	for _, line := range [][]byte{[]byte(""), []byte("   "), []byte("\t"), []byte(" \r\n")} {
		if !skipJSONLLine(line, &cfg) {
			t.Errorf("skipJSONLLine(%q) must always skip blank lines", line)
		}
	}
}

// ============================================================================
// PROCESSOR.StreamJSONL TESTS
// ============================================================================

func TestProcessor_StreamJSONL(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("Failed to create processor: %v", err)
	}
	defer processor.Close()

	input := `{"name":"Alice"}
{"name":"Bob"}
{"name":"Charlie"}`

	var count int
	var names []string

	err = processor.StreamJSONL(strings.NewReader(input), func(lineNum int, item *IterableValue) error {
		count++
		names = append(names, item.GetString("name"))
		return nil
	})

	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if count != 3 {
		t.Errorf("Expected 3 lines, got %d", count)
	}
	if len(names) != 3 || names[0] != "Alice" || names[1] != "Bob" || names[2] != "Charlie" {
		t.Errorf("Names mismatch: %v", names)
	}
}

// TestStreamJSONL_CallbackPanicNet pins the serial engine's callback panic net (
// boundary): a panicking line callback surfaces as the "jsonl callback panicked" error instead
// of crashing the process (the parallel engine's panic net is pinned by the lifecycle suite's
// worker-panic tests).
func TestStreamJSONL_CallbackPanicNet(t *testing.T) {
	err := StreamJSONL(strings.NewReader("{\"a\":1}\n{\"a\":2}\n"), func(_ int, _ *IterableValue) error {
		panic("boom in callback")
	})
	if err == nil || !strings.Contains(err.Error(), "jsonl callback panicked") {
		t.Fatalf("err = %v, want the jsonl-callback-panicked error", err)
	}
}

// TestStreamJSONL_ContainerCaps pins the per-line container-count gate (checkLineStructureLimits
// via prepareJSONLLine): a line whose array exceeds MaxArrayElements — even under the default
// JSONLMaxLineSize byte cap — is rejected by the engines exactly as the document family rejects
// the same payload (the former envelope gap let an 800KB line carry 400k elements through every
// streaming entry point). Per-call tightening applies, and JSONLContinueOnErr downgrades to a skip.
func TestStreamJSONL_ContainerCaps(t *testing.T) {
	bigLine := "[" + strings.Repeat("0,", 400000) + "0]" // ~800KB, under the 1MB default line cap

	t.Run("default cap rejects the oversized line", func(t *testing.T) {
		called := false
		err := StreamJSONL(strings.NewReader(bigLine+"\n"), func(_ int, _ *IterableValue) error {
			called = true
			return nil
		})
		if err == nil {
			t.Fatal("expected the 400k-element line to be rejected")
		}
		if !errors.Is(err, ErrSizeLimit) {
			t.Fatalf("err = %v, want ErrSizeLimit", err)
		}
		if called {
			t.Error("callback must not run for a rejected line")
		}
	})

	t.Run("per-call tightening applies", func(t *testing.T) {
		lines := `[1,2,3]` + "\n" + `[1,2,3,4,5,6]` + "\n"
		count := 0
		err := StreamJSONL(strings.NewReader(lines), func(_ int, _ *IterableValue) error {
			count++
			return nil
		}, Config{MaxArrayElements: 5})
		if err == nil || !errors.Is(err, ErrSizeLimit) {
			t.Fatalf("err = %v, want ErrSizeLimit from the tightened cap", err)
		}
		if count != 1 {
			t.Errorf("count = %d, want 1 (line 1 passes the cap, line 2 aborts the stream)", count)
		}
	})

	t.Run("ContinueOnErr downgrades to a skip", func(t *testing.T) {
		lines := `[1,2,3]` + "\n" + `[1,2,3,4]` + "\n" + `{"ok":true}` + "\n"
		var seen []int
		err := StreamJSONL(strings.NewReader(lines), func(lineNum int, _ *IterableValue) error {
			seen = append(seen, lineNum)
			return nil
		}, Config{MaxArrayElements: 3, JSONLContinueOnErr: true})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(seen) != 2 || seen[0] != 1 || seen[1] != 3 {
			t.Errorf("processed lines = %v, want [1 3] (line 2 skipped)", seen)
		}
	})
}

// TestProcessor_StreamJSONL_RejectsDeepNesting was removed:
// TestProcessor_StreamJSONL_NestingLimit below is the configurable superset of the same
// per-line nesting guard.

func TestProcessor_StreamJSONL_EarlyStop(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("Failed to create processor: %v", err)
	}
	defer processor.Close()

	input := "{\"a\":1}\n{\"b\":2}\n{\"c\":3}\n{\"d\":4}\n{\"e\":5}"

	var count int
	err = processor.StreamJSONL(strings.NewReader(input), func(lineNum int, item *IterableValue) error {
		count++
		if lineNum >= 3 {
			return item.Break() // Stop after 3 lines
		}
		return nil
	})

	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if count != 3 {
		t.Errorf("Expected 3 lines processed, got %d", count)
	}
}

func TestProcessor_StreamJSONLParallel(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("Failed to create processor: %v", err)
	}
	defer processor.Close()

	// Create input with 100 lines: id cycles 0..9, so each payload must appear
	// exactly 10 times (payload-integrity check against cross-line aliasing).
	var lines []string
	for i := 0; i < 100; i++ {
		lines = append(lines, `{"id":`+string(rune('0'+i%10))+`}`)
	}
	input := strings.Join(lines, "\n")

	var count int32
	seen := make([]int32, 10)
	err = processor.StreamJSONLParallel(strings.NewReader(input), 4, func(lineNum int, item *IterableValue) error {
		atomic.AddInt32(&count, 1)
		id := item.GetInt("id")
		if id < 0 || id > 9 {
			t.Errorf("line %d: payload id %d out of range", lineNum, id)
			return nil
		}
		atomic.AddInt32(&seen[id], 1)
		return nil
	})

	if err != nil {
		t.Errorf("StreamJSONLParallel error: %v", err)
	}
	if count != 100 {
		t.Errorf("Expected 100 lines, got %d", count)
	}
	for id, n := range seen {
		if n != 10 {
			t.Errorf("payload id %d delivered %d times, want 10", id, n)
		}
	}
}

func TestProcessor_StreamJSONLParallel_WithError(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("Failed to create processor: %v", err)
	}
	defer processor.Close()

	input := "{\"a\":1}\n{\"b\":2}\n{\"c\":3}"

	err = processor.StreamJSONLParallel(strings.NewReader(input), 2, func(lineNum int, item *IterableValue) error {
		if lineNum == 2 {
			return errOperationFailed
		}
		return nil
	})

	if err == nil {
		t.Error("Expected error from worker")
	}
}

func TestProcessor_StreamJSONLChunked(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("Failed to create processor: %v", err)
	}
	defer processor.Close()

	input := "{\"a\":1}\n{\"b\":2}\n{\"c\":3}\n{\"d\":4}\n{\"e\":5}"

	var chunkCalls int
	var totalItems int

	err = processor.StreamJSONLChunked(strings.NewReader(input), 2, func(chunk []*IterableValue) error {
		chunkCalls++
		totalItems += len(chunk)
		return nil
	})

	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if chunkCalls != 3 { // 2+2+1
		t.Errorf("Expected 3 chunk calls, got %d", chunkCalls)
	}
	if totalItems != 5 {
		t.Errorf("Expected 5 total items, got %d", totalItems)
	}
}

func TestProcessor_ForeachJSONL(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("Failed to create processor: %v", err)
	}
	defer processor.Close()

	input := `{"id":1}
{"id":2}
{"id":3}`

	var ids []int
	err = processor.ForeachJSONL(strings.NewReader(input), func(lineNum int, item *IterableValue) error {
		ids = append(ids, item.GetInt("id"))
		return nil
	})

	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if len(ids) != 3 {
		t.Errorf("Expected 3 items, got %d", len(ids))
	}
}

func TestProcessor_MapJSONL(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("Failed to create processor: %v", err)
	}
	defer processor.Close()

	input := `{"name":"Alice","age":30}
{"name":"Bob","age":25}`

	results, err := processor.MapJSONL(strings.NewReader(input), func(lineNum int, item *IterableValue) (any, error) {
		return map[string]any{
			"name":     item.GetString("name"),
			"ageYears": item.GetInt("age"),
		}, nil
	})

	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if len(results) != 2 {
		t.Errorf("Expected 2 results, got %d", len(results))
	}
}

func TestProcessor_ReduceJSONL(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("Failed to create processor: %v", err)
	}
	defer processor.Close()

	input := `{"value":10}
{"value":20}
{"value":30}`

	result, err := processor.ReduceJSONL(strings.NewReader(input), 0, func(acc any, item *IterableValue) any {
		return acc.(int) + item.GetInt("value")
	})

	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if result.(int) != 60 {
		t.Errorf("Expected 60, got %v", result)
	}
}

func TestProcessor_FilterJSONL(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("Failed to create processor: %v", err)
	}
	defer processor.Close()

	input := `{"age":25}
{"age":15}
{"age":30}
{"age":10}`

	results, err := processor.FilterJSONL(strings.NewReader(input), func(item *IterableValue) bool {
		return item.GetInt("age") >= 18
	})

	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if len(results) != 2 {
		t.Errorf("Expected 2 adults, got %d", len(results))
	}
}

func TestProcessor_CollectJSONL(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("Failed to create processor: %v", err)
	}
	defer processor.Close()

	input := `{"a":1}
{"b":2}
{"c":3}`

	items, err := processor.CollectJSONL(strings.NewReader(input))

	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if len(items) != 3 {
		t.Errorf("Expected 3 items, got %d", len(items))
	}
}

func TestProcessor_FirstJSONL(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("Failed to create processor: %v", err)
	}
	defer processor.Close()

	input := `{"name":"Alice","id":1}
{"name":"Bob","id":2}
{"name":"Charlie","id":3}`

	item, found, err := processor.FirstJSONL(strings.NewReader(input), func(item *IterableValue) bool {
		return item.GetString("name") == "Bob"
	})

	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if !found {
		t.Error("Expected to find Bob")
	}
	if item.GetInt("id") != 2 {
		t.Errorf("Expected id 2, got %d", item.GetInt("id"))
	}
}

// ============================================================================ JSONL WRITER TESTS
// ============================================================================ The former
// TestNewJSONLWriter (nil-check only) and TestJSONLWriter_Err (Err() nil after a successful write
// — the error path was never reached) were removed: constructor
// and error-surface coverage lives in TestJSONLWriter_Write/WriteAll/WriteRaw/Stats
// below and in TestJSONLWriter_NilReceiver_Boundary
// / TestJSONLWriter_WriteErrors_Boundary (boundary_test.go).

func TestJSONLWriter_Write(t *testing.T) {
	// All rows use single-key containers, so each wire form is deterministic
	// and pinned exactly (JSONL lines are compact JSON + "\n").
	tests := []struct {
		name     string
		data     any
		checkOut func(t *testing.T, output string)
	}{
		{
			name: "simple_map",
			data: map[string]any{"key": "value"},
			checkOut: func(t *testing.T, output string) {
				if output != "{\"key\":\"value\"}\n" {
					t.Errorf("Output = %q, want exactly one compact line", output)
				}
			},
		},
		{
			name: "simple_array",
			data: []any{1, 2, 3},
			checkOut: func(t *testing.T, output string) {
				if output != "[1,2,3]\n" {
					t.Errorf("Output = %q, want exactly [1,2,3] + newline", output)
				}
			},
		},
		{
			name: "nested_object",
			data: map[string]any{"inner": map[string]any{"deep": "value"}},
			checkOut: func(t *testing.T, output string) {
				if output != "{\"inner\":{\"deep\":\"value\"}}\n" {
					t.Errorf("Output = %q, want compact nested object line", output)
				}
			},
		},
		{
			name: "primitive_string",
			data: "hello",
			checkOut: func(t *testing.T, output string) {
				if output != "\"hello\"\n" {
					t.Errorf("Output = %q, want quoted string + newline", output)
				}
			},
		},
		{
			name: "primitive_number",
			data: 42,
			checkOut: func(t *testing.T, output string) {
				if output != "42\n" {
					t.Errorf("Output = %q, want 42 + newline", output)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			writer := NewJSONLWriter(&buf)

			if err := writer.Write(tt.data); err != nil {
				t.Errorf("Unexpected error: %v", err)
			}
			tt.checkOut(t, buf.String())
		})
	}
}

func TestJSONLWriter_WriteAll(t *testing.T) {
	var buf bytes.Buffer
	writer := NewJSONLWriter(&buf)

	data := []any{
		map[string]any{"id": 1},
		map[string]any{"id": 2},
		map[string]any{"id": 3},
	}

	err := writer.WriteAll(data)
	if err != nil {
		t.Errorf("WriteAll error: %v", err)
	}

	// Byte-pin the wire form: one compact encoding per element, newline-terminated
	// (same contract TestJSONLWriter_Write pins for single writes).
	if want := "{\"id\":1}\n{\"id\":2}\n{\"id\":3}\n"; buf.String() != want {
		t.Errorf("WriteAll output = %q, want %q", buf.String(), want)
	}
}

func TestJSONLWriter_WriteRaw(t *testing.T) {
	tests := []struct {
		name     string
		line     []byte
		expected string
	}{
		{
			name:     "with_newline",
			line:     []byte("{\"key\":\"value\"}\n"),
			expected: "{\"key\":\"value\"}\n",
		},
		{
			name:     "without_newline",
			line:     []byte("{\"key\":\"value\"}"),
			expected: "{\"key\":\"value\"}\n",
		},
		{
			name:     "empty_line",
			line:     []byte{},
			expected: "\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			writer := NewJSONLWriter(&buf)

			err := writer.WriteRaw(tt.line)
			if err != nil {
				t.Errorf("WriteRaw error: %v", err)
			}

			if buf.String() != tt.expected {
				t.Errorf("Output = %q, want %q", buf.String(), tt.expected)
			}
		})
	}
}

func TestJSONLWriter_StatsAndErr(t *testing.T) {
	var buf bytes.Buffer
	writer := NewJSONLWriter(&buf)

	_ = writer.Write(map[string]any{"a": 1})
	_ = writer.Write(map[string]any{"b": 2})
	_ = writer.WriteRaw([]byte("{\"c\":3}"))

	stats := writer.Stats()

	if stats.LinesProcessed != 3 {
		t.Errorf("LinesProcessed = %d, want 3", stats.LinesProcessed)
	}

	// All writes succeeded, so no sticky error is recorded. (The error path
	// is covered by TestJSONLWriter_WriteErrors_Boundary in boundary_test.go.)
	if writer.Err() != nil {
		t.Errorf("Err() = %v, want nil", writer.Err())
	}
}

// ============================================================================
// UTILITY FUNCTION TESTS
// ============================================================================

func TestParseJSONL(t *testing.T) {
	tests := []struct {
		name          string
		input         string
		expectedCount int
		wantErr       bool
	}{
		{
			name:          "basic",
			input:         "{\"a\":1}\n{\"b\":2}\n{\"c\":3}",
			expectedCount: 3,
			wantErr:       false,
		},
		{
			name:          "with_empty_lines",
			input:         "{\"a\":1}\n\n{\"b\":2}",
			expectedCount: 2,
			wantErr:       false,
		},
		{
			name:          "empty_input",
			input:         "",
			expectedCount: 0,
			wantErr:       false,
		},
		{
			name:          "invalid_json",
			input:         "{\"a\":1}\n{invalid}\n{\"c\":3}",
			expectedCount: 0,
			wantErr:       true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			results, err := ParseJSONL([]byte(tt.input))

			if tt.wantErr {
				if err == nil {
					t.Error("Expected error, got nil")
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
				if len(results) != tt.expectedCount {
					t.Errorf("Expected %d results, got %d", tt.expectedCount, len(results))
				}
			}
		})
	}
}

func TestToJSONL(t *testing.T) {
	tests := []struct {
		name          string
		data          []any
		expectedLines int
	}{
		{
			name:          "basic",
			data:          []any{map[string]any{"a": 1}, map[string]any{"b": 2}},
			expectedLines: 2,
		},
		{
			name:          "empty",
			data:          []any{},
			expectedLines: 0,
		},
		{
			name:          "with_primitives",
			data:          []any{"hello", 42, true},
			expectedLines: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := ToJSONL(tt.data)

			if err != nil {
				t.Errorf("Unexpected error: %v", err)
			}
			if tt.expectedLines == 0 {
				if len(result) != 0 {
					t.Errorf("Expected empty result, got %d bytes", len(result))
				}
			} else {
				lines := strings.Count(string(result), "\n")
				if lines != tt.expectedLines {
					t.Errorf("Expected %d lines, got %d", tt.expectedLines, lines)
				}
			}
		})
	}
}

// TestToJSONLString covers the PACKAGE-LEVEL ToJSONLString function (the processor method
// is byte-checked by TestUnify_ToJSONL_Mirror in api_unify_test.go); this row pins
// the wrapper's delegation output.
func TestToJSONLString(t *testing.T) {
	data := []any{
		map[string]any{"name": "Alice"},
		map[string]any{"name": "Bob"},
	}

	result, err := ToJSONLString(data)
	if err != nil {
		t.Fatalf("ToJSONLString error: %v", err)
	}

	want := "{\"name\":\"Alice\"}\n{\"name\":\"Bob\"}\n"
	if result != want {
		t.Errorf("ToJSONLString = %q, want %q", result, want)
	}
}

// ============================================================================
// STREAM LINES INTO TESTS
// ============================================================================

func TestStreamLinesInto(t *testing.T) {
	type Item struct {
		ID    int    `json:"id"`
		Value string `json:"value"`
	}

	input := "{\"id\":1,\"value\":\"first\"}\n{\"id\":2,\"value\":\"second\"}"

	results, err := StreamLinesInto(strings.NewReader(input), func(lineNum int, data Item) error {
		if data.ID <= 0 {
			return ErrInvalidJSON
		}
		return nil
	})

	if err != nil {
		t.Fatalf("StreamLinesInto error: %v", err)
	}

	if len(results) != 2 {
		t.Errorf("Expected 2 results, got %d", len(results))
	}
	if results[0].Value != "first" {
		t.Errorf("results[0].Value = %q, want %q", results[0].Value, "first")
	}
}

func TestStreamLinesInto_CallbackError(t *testing.T) {
	type Data struct {
		Value int `json:"value"`
	}

	input := "{\"value\":1}\n{\"value\":2}\n{\"value\":3}"

	_, err := StreamLinesInto(strings.NewReader(input), func(lineNum int, data Data) error {
		if data.Value == 2 {
			return errOperationFailed
		}
		return nil
	})

	if err == nil {
		t.Error("Expected error from callback")
	}
}

// ============================================================================
// ITERABLEVALUE INTEGRATION TESTS
// ============================================================================

func TestStreamJSONL_IterableValueMethods(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("Failed to create processor: %v", err)
	}
	defer processor.Close()

	input := `{"name":"Alice","age":30,"active":true,"score":95.5,"tags":["a","b"],"meta":{"city":"NYC"}}
{"name":"Bob","age":25,"active":false,"score":88.0,"tags":["c"],"meta":{"city":"LA"}}`

	var results []map[string]any

	err = processor.StreamJSONL(strings.NewReader(input), func(lineNum int, item *IterableValue) error {
		result := map[string]any{
			"name":   item.GetString("name"),
			"age":    item.GetInt("age"),
			"active": item.GetBool("active"),
			"score":  item.GetFloat64("score"),
			"city":   item.GetString("meta.city"),
			"tag0":   item.GetString("tags[0]"),
		}
		results = append(results, result)
		return nil
	})

	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}

	if len(results) != 2 {
		t.Fatalf("Expected 2 results, got %d", len(results))
	}

	// Check first result
	if results[0]["name"] != "Alice" {
		t.Errorf("Expected name Alice, got %v", results[0]["name"])
	}
	if results[0]["age"] != 30 {
		t.Errorf("Expected age 30, got %v", results[0]["age"])
	}
	if results[0]["city"] != "NYC" {
		t.Errorf("Expected city NYC, got %v", results[0]["city"])
	}
}

// TestProcessor_FirstJSONL_NotFound was removed: the "FirstJSONL not
// found" row of TestPackageLevel_JSONLDelegation below covers the no-match path.

// TestProcessor_JSONLEdgeCases tests edge cases for JSONL methods. The "malformed JSON returns
// error" subtest was removed: TestProcessor_StreamJSONL_InvalidLine
// below pins the same parse-error path plus the line-number annotation.
func TestProcessor_JSONLEdgeCases(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("Failed to create processor: %v", err)
	}
	defer processor.Close()

	t.Run("empty input", func(t *testing.T) {
		err := processor.StreamJSONL(strings.NewReader(""), func(lineNum int, item *IterableValue) error {
			t.Error("should not be called on empty input")
			return nil
		})
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
		}
	})

	t.Run("blank lines skipped", func(t *testing.T) {
		input := "\n\n{\"a\":1}\n\n{\"b\":2}\n\n"
		var count int
		err := processor.StreamJSONL(strings.NewReader(input), func(lineNum int, item *IterableValue) error {
			count++
			return nil
		})
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
		}
		if count != 2 {
			t.Errorf("Expected 2 items, got %d", count)
		}
	})

	t.Run("CollectJSONL empty", func(t *testing.T) {
		items, err := processor.CollectJSONL(strings.NewReader(""))
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
		}
		if len(items) != 0 {
			t.Errorf("Expected 0 items, got %d", len(items))
		}
	})

	// Callback errors must propagate out of the JSONL combinators verbatim.
	t.Run("callback error propagation", func(t *testing.T) {
		tests := []struct {
			name         string
			run          func() error
			wantContains string
		}{
			{
				name: "ForeachJSONL",
				run: func() error {
					input := "{\"a\":1}\n{\"a\":2}"
					return processor.ForeachJSONL(strings.NewReader(input), func(lineNum int, item *IterableValue) error {
						return fmt.Errorf("stop at line %d", lineNum)
					})
				},
				wantContains: "stop at line",
			},
			{
				name: "MapJSONL",
				run: func() error {
					input := "{\"a\":1}"
					_, err := processor.MapJSONL(strings.NewReader(input), func(lineNum int, item *IterableValue) (any, error) {
						return nil, fmt.Errorf("map error")
					})
					return err
				},
				wantContains: "map error",
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				err := tt.run()
				if err == nil || !strings.Contains(err.Error(), tt.wantContains) {
					t.Errorf("Expected propagated %q error, got %v", tt.wantContains, err)
				}
			})
		}
	})
}

// ============================================================================
// Package-level JSONL delegation tests — consolidated from 10+ duplicates.
// Each TestPackageLevel_* previously duplicated the corresponding
// TestProcessor_* test. Now we verify delegation with a single table.
// ============================================================================

func TestPackageLevel_JSONLDelegation(t *testing.T) {
	input := `{"name":"Alice","age":30}
{"name":"Bob","age":25}`

	t.Run("StreamJSONL", func(t *testing.T) {
		var count int
		err := StreamJSONL(strings.NewReader(input), func(lineNum int, item *IterableValue) error {
			count++
			return nil
		})
		if err != nil {
			t.Fatalf("StreamJSONL error: %v", err)
		}
		if count != 2 {
			t.Errorf("count = %d, want 2", count)
		}
	})

	t.Run("ForeachJSONL", func(t *testing.T) {
		var count int
		err := ForeachJSONL(strings.NewReader(input), func(lineNum int, item *IterableValue) error {
			count++
			return nil
		})
		if err != nil {
			t.Fatalf("ForeachJSONL error: %v", err)
		}
		if count != 2 {
			t.Errorf("count = %d, want 2", count)
		}
	})

	t.Run("CollectJSONL", func(t *testing.T) {
		results, err := CollectJSONL(strings.NewReader(input))
		if err != nil {
			t.Fatalf("CollectJSONL error: %v", err)
		}
		if len(results) != 2 {
			t.Errorf("results = %d, want 2", len(results))
		}
	})

	t.Run("MapJSONL", func(t *testing.T) {
		results, err := MapJSONL(strings.NewReader(input), func(lineNum int, item *IterableValue) (any, error) {
			return item.GetData(), nil
		})
		if err != nil {
			t.Fatalf("MapJSONL error: %v", err)
		}
		if len(results) != 2 {
			t.Errorf("results = %d, want 2", len(results))
		}
	})

	t.Run("ReduceJSONL", func(t *testing.T) {
		result, err := ReduceJSONL(strings.NewReader(input), 0, func(acc any, item *IterableValue) any {
			return acc.(int) + item.GetInt("age")
		})
		if err != nil {
			t.Fatalf("ReduceJSONL error: %v", err)
		}
		if result != 55 {
			t.Errorf("result = %v, want 55", result)
		}
	})

	t.Run("FilterJSONL", func(t *testing.T) {
		results, err := FilterJSONL(strings.NewReader(input), func(item *IterableValue) bool {
			return item.GetInt("age") >= 30
		})
		if err != nil {
			t.Fatalf("FilterJSONL error: %v", err)
		}
		if len(results) != 1 {
			t.Errorf("results = %d, want 1", len(results))
		}
	})

	t.Run("FirstJSONL found", func(t *testing.T) {
		item, found, err := FirstJSONL(strings.NewReader(input), func(item *IterableValue) bool {
			return item.GetString("name") == "Bob"
		})
		if err != nil {
			t.Fatalf("FirstJSONL error: %v", err)
		}
		if !found || item == nil {
			t.Fatal("FirstJSONL should find Bob")
		}
	})

	t.Run("FirstJSONL not found", func(t *testing.T) {
		item, found, err := FirstJSONL(strings.NewReader(input), func(item *IterableValue) bool {
			return false
		})
		if err != nil {
			t.Fatalf("FirstJSONL error: %v", err)
		}
		if found || item != nil {
			t.Error("FirstJSONL should not find anything")
		}
	})

	t.Run("StreamJSONLParallel", func(t *testing.T) {
		var mu sync.Mutex
		var count int
		err := StreamJSONLParallel(strings.NewReader(input), 2, func(lineNum int, item *IterableValue) error {
			mu.Lock()
			count++
			mu.Unlock()
			return nil
		})
		if err != nil {
			t.Fatalf("StreamJSONLParallel error: %v", err)
		}
		if count != 2 {
			t.Errorf("count = %d, want 2", count)
		}
	})

	t.Run("StreamJSONLParallelWithContext", func(t *testing.T) {
		ctx := context.Background()
		var count atomic.Int32
		err := StreamJSONLParallelWithContext(ctx, strings.NewReader(input), 2, func(lineNum int, item *IterableValue) error {
			count.Add(1)
			return nil
		})
		if err != nil {
			t.Fatalf("StreamJSONLParallelWithContext error: %v", err)
		}
		if count.Load() != 2 {
			t.Errorf("count = %d, want 2", count.Load())
		}
	})

	t.Run("StreamJSONLChunked", func(t *testing.T) {
		var chunkCalls int
		err := StreamJSONLChunked(strings.NewReader(input), 1, func(chunk []*IterableValue) error {
			chunkCalls++
			return nil
		})
		if err != nil {
			t.Fatalf("StreamJSONLChunked error: %v", err)
		}
		if chunkCalls != 2 {
			t.Errorf("chunkCalls = %d, want 2", chunkCalls)
		}
	})
}

func TestPackageLevel_StreamJSONLFile(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/test.jsonl"
	content := "{\"x\":1}\n{\"x\":2}\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("WriteFile error: %v", err)
	}
	var count int
	err := StreamJSONLFile(path, func(lineNum int, item *IterableValue) error {
		count++
		return nil
	})
	if err != nil {
		t.Fatalf("StreamJSONLFile error: %v", err)
	}
	if count != 2 {
		t.Errorf("count = %d, want 2", count)
	}
}

// ---------------------------------------------------------------------------
// StreamJSONL security-limit coverage (processor_streamjsonl.go).
// ---------------------------------------------------------------------------

// TestProcessor_StreamJSONL_NestingLimit verifies the per-line nesting guard
// rejects a deeply nested JSONL payload before unmarshaling, preventing stack
// overflow from adversarial input.
func TestProcessor_StreamJSONL_NestingLimit(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxNestingDepthSecurity = 10 // clamped minimum
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	// Build a single line nested 20 deep.
	var b strings.Builder
	for i := 0; i < 20; i++ {
		b.WriteString(`{"a":`)
	}
	b.WriteString(`1`)
	for i := 0; i < 20; i++ {
		b.WriteString(`}`)
	}

	err = p.StreamJSONL(strings.NewReader(b.String()), func(int, *IterableValue) error {
		return nil
	})
	if err == nil {
		t.Fatal("StreamJSONL of deeply nested line should fail")
	}
	if !strings.Contains(err.Error(), "nesting") {
		t.Errorf("expected nesting-depth error, got %v", err)
	}
}

// TestProcessor_StreamJSONL_InvalidLine verifies a malformed JSON line surfaces
// a parse error annotated with the line number.
func TestProcessor_StreamJSONL_InvalidLine(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	input := `{"ok":1}` + "\n" + `{bad json` + "\n" + `{"ok":2}`
	err = p.StreamJSONL(strings.NewReader(input), func(int, *IterableValue) error {
		return nil
	})
	if err == nil {
		t.Fatal("StreamJSONL of invalid line should fail")
	}
	if !strings.Contains(err.Error(), "line 2") {
		t.Errorf("expected 'line 2' in error, got %v", err)
	}
}

// ============================================================================
// STREAMJSONL BOUNDARY TESTS (merged from processor_boundary_test.go)
// ============================================================================

// TestStreamJSONLParallelWithContext_Cancel exercises the StreamJSONLParallelWithContext
// context-cancellation path (processor_streamjsonl.go): a pre-cancelled context must surface
// a context error without processing any item.
func TestStreamJSONLParallelWithContext_Cancel(t *testing.T) {
	p, _ := New()
	defer p.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before work starts
	processed := 0
	err := p.StreamJSONLParallelWithContext(ctx, strings.NewReader(`{"a":1}`+"\n"), 2,
		func(int, *IterableValue) error { processed++; return nil })
	if err == nil {
		t.Error("pre-cancelled context should surface a context error")
	}
	if processed != 0 {
		t.Errorf("pre-cancelled context must not process items, processed %d", processed)
	}
}

// ============================================================================
// Decoder streaming (folded from production_readiness_test.go)
// ============================================================================
// TestDecoderStreamingSizeLimit covers the Decoder byte-size limit (new feature).
func TestDecoderStreamingSizeLimit(t *testing.T) {
	t.Run("exceeds MaxJSONSize", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxJSONSize = 5
		dec := NewDecoder(strings.NewReader(`{"key": "value"}`), cfg)
		var result any
		if err := dec.Decode(&result); err == nil {
			t.Fatal("expected size limit error")
		}
	})

	t.Run("within MaxJSONSize", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxJSONSize = 1024
		dec := NewDecoder(strings.NewReader(`{"a":1}`), cfg)
		var result map[string]any
		if err := dec.Decode(&result); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result["a"] != float64(1) {
			t.Fatalf("expected a=1, got %v", result["a"])
		}
	})

	t.Run("no limit accepts large", func(t *testing.T) {
		obj := make(map[string]any)
		for i := range 100 {
			obj[fmt.Sprintf("k_%d", i)] = strings.Repeat("x", 50)
		}
		data, _ := json.Marshal(obj)
		dec := NewDecoder(strings.NewReader(string(data)))
		var result map[string]any
		if err := dec.Decode(&result); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(result) != 100 {
			t.Fatalf("expected 100 keys, got %d", len(result))
		}
	})
}

// ============================================================================
// Stream size-limit boundaries (folded from coverage_gaps_test.go)
// ============================================================================
// flakyReader returns (0, nil) up to flakeCount times before delegating,
// exercising the sizeLimitedReader probe retry loop (io.Reader contract
// permits (0, nil)).
type flakyReader struct {
	r          bytes.Reader
	flakeCount int32
}

func (f *flakyReader) Read(p []byte) (int, error) {
	if atomic.AddInt32(&f.flakeCount, -1) >= 0 {
		return 0, nil
	}
	return f.r.Read(p)
}

// errReader always fails with a fixed error, exercising the non-EOF probe error branch.
type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// smallStreamCfg / collectStream moved to test_helpers_test.go (shared hub; also used by iterator_test.go).

func TestStreamIteratorSizeLimitBoundaries(t *testing.T) {
	const doc = `[1,2,3,4,5]` // 15 bytes

	t.Run("exactly at limit with clean EOF is legal", func(t *testing.T) {
		si := NewStreamIterator(strings.NewReader(doc), smallStreamCfg(int64(len(doc))))
		if err := collectStream(si); err != nil {
			t.Fatalf("exactly-at-limit stream failed: %v", err)
		}
	})

	t.Run("content beyond the limit is rejected", func(t *testing.T) {
		longer := `[1,2,3,4,5,6]` // 18 bytes: the decoder must read past byte 15
		si := NewStreamIterator(strings.NewReader(longer), smallStreamCfg(int64(len(doc))))
		err := collectStream(si)
		if !errors.Is(err, ErrSizeLimit) {
			t.Fatalf("over-limit stream: got %v, want ErrSizeLimit", err)
		}
	})

	t.Run("probe retries on zero-length reads", func(t *testing.T) {
		fr := &flakyReader{r: *bytes.NewReader([]byte(doc)), flakeCount: 3}
		si := NewStreamIterator(fr, smallStreamCfg(int64(len(doc))))
		if err := collectStream(si); err != nil {
			t.Fatalf("flaky exactly-at-limit stream failed: %v", err)
		}
	})

	t.Run("underlying non-EOF error propagates", func(t *testing.T) {
		custom := errors.New("boom")
		si := NewStreamIterator(errReader{custom}, smallStreamCfg(1024))
		if err := collectStream(si); !errors.Is(err, custom) {
			t.Fatalf("got %v, want underlying boom", err)
		}
	})

	t.Run("streamMaxSize defaults and overrides", func(t *testing.T) {
		if got := streamMaxSize(); got != int64(DefaultMaxJSONSize) {
			t.Errorf("streamMaxSize() = %d, want DefaultMaxJSONSize=%d", got, DefaultMaxJSONSize)
		}
		if got := streamMaxSize(smallStreamCfg(42)); got != 42 {
			t.Errorf("streamMaxSize(cfg{42}) = %d, want 42", got)
		}
	})
}

// TestStreamObjectIterator_NextBranches covers StreamObjectIterator.Next's
// error branches through the public constructor: non-object documents,
// non-string keys, truncated and empty-object input, size-limit enforcement,
// clean drains, and the done-state short circuit.
func TestStreamObjectIterator_NextBranches(t *testing.T) {
	t.Run("nonObjectDocument", func(t *testing.T) {
		it := NewStreamObjectIterator(strings.NewReader(`[1,2,3]`))
		if it.Next() {
			t.Fatal("Next on an array must return false")
		}
		if it.Err() == nil || !strings.Contains(it.Err().Error(), "expects a JSON object") {
			t.Errorf("Err = %v, want the expects-a-JSON-object error", it.Err())
		}
	})

	t.Run("nonStringKey", func(t *testing.T) {
		// Disclosed: encoding/json's decoder rejects non-string member names at the Token level
		// ("object member name must be a string"), so the iterator's own non-string-key branch
		// (iterator_stream.go) is unreachable through the public constructor — reported
		// as suspected dead code in the report.
		it := NewStreamObjectIterator(strings.NewReader(`{{}:1}`))
		if it.Next() {
			t.Fatal("Next on a non-string key must return false")
		}
		if it.Err() == nil || !strings.Contains(it.Err().Error(), "member name") {
			t.Errorf("Err = %v, want the decoder's member-name error", it.Err())
		}
	})

	t.Run("unclosedObject", func(t *testing.T) {
		it := NewStreamObjectIterator(strings.NewReader(`{"a":1`))
		count := 0
		for it.Next() {
			count++
		}
		if count != 1 {
			t.Errorf("drained %d pairs, want 1", count)
		}
		if it.Err() == nil {
			t.Error("unclosed object must surface a decode error, got nil")
		}
	})

	t.Run("emptyObject", func(t *testing.T) {
		it := NewStreamObjectIterator(strings.NewReader(`{}`))
		if it.Next() {
			t.Fatal("empty object must not yield pairs")
		}
		if it.Err() != nil {
			t.Errorf("Err = %v, want nil for a clean empty object", it.Err())
		}
	})

	t.Run("sizeLimit", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxJSONSize = 4
		it := NewStreamObjectIterator(strings.NewReader(`{"key":"value"}`), cfg)
		if it.Next() {
			t.Fatal("Next past the size limit must return false")
		}
		if it.Err() == nil {
			t.Error("size-limit breach must surface an error")
		}
	})

	t.Run("cleanDrainThenDone", func(t *testing.T) {
		it := NewStreamObjectIterator(strings.NewReader(`{"a":1,"b":2}`))
		keys := map[string]bool{}
		for it.Next() {
			keys[it.Key()] = true
			if it.Value() == nil {
				t.Errorf("key %q yielded nil value", it.Key())
			}
		}
		if !keys["a"] || !keys["b"] || len(keys) != 2 {
			t.Errorf("drained keys = %v, want exactly a and b", keys)
		}
		if it.Err() != nil {
			t.Errorf("Err = %v, want nil after clean drain", it.Err())
		}
		if it.Next() {
			t.Error("Next after done must stay false")
		}
	})
}

// TestForeachFile_WrapperErrors covers the package-level ForeachFile* wrapper error paths:
// missing files, invalid (security-rejected) paths, and non-positive chunk sizes.
func TestForeachFile_WrapperErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist.json")
	itemFn := func(key any, item *IterableValue) error { return nil }

	t.Run("missingFile", func(t *testing.T) {
		if err := ForeachFile(missing, itemFn); err == nil {
			t.Error("ForeachFile on a missing file must error")
		}
		if err := ForeachFileWithPath(missing, ".", itemFn); err == nil {
			t.Error("ForeachFileWithPath on a missing file must error")
		}
		if err := ForeachFileNested(missing, itemFn); err == nil {
			t.Error("ForeachFileNested on a missing file must error")
		}
	})

	t.Run("securityRejectedPath", func(t *testing.T) {
		if err := ForeachFile("CON.json", itemFn); err == nil {
			t.Error("ForeachFile must reject reserved device names")
		}
	})

	t.Run("nonPositiveChunkSizeClamped", func(t *testing.T) {
		// Disclosed contract: non-positive chunk sizes are silently clamped to 100 (file.go
		// ForeachFileChunked), not rejected.
		f := filepath.Join(t.TempDir(), "ok.json")
		if err := os.WriteFile(f, []byte(`[1,2,3]`), 0o644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		total := 0
		for _, size := range []int{0, -1, 2} {
			total = 0
			if err := ForeachFileChunked(f, size, func(chunk []*IterableValue) error {
				total += len(chunk)
				return nil
			}); err != nil {
				t.Errorf("ForeachFileChunked(chunkSize=%d) must succeed (clamped): %v", size, err)
			}
			if total != 3 {
				t.Errorf("chunkSize=%d visited %d elements, want 3", size, total)
			}
		}
	})
}

// ============================================================================
// GAP-004 coverage batch: JSONL stream arms (json.go / processor_streamjsonl.go
// / file.go stream wrappers) the happy-path tables skip.
// ============================================================================

// The gapWriteFailsAfter budget-failing writer was consolidated into the shared
// failWriter (test_helpers_test.go).

// TestJSONL_StreamLineArms pins StreamLinesInto / StreamLinesIntoWithProcessor
// error and tolerance branches (json.go).
func TestJSONL_StreamLineArms(t *testing.T) {
	reader := strings.NewReader("{\"a\":1}\n{\"b\":2}\n")

	t.Run("nilProcessor", func(t *testing.T) {
		// json.go StreamLinesIntoWithProcessor: nil processor guard.
		if _, err := StreamLinesIntoWithProcessor(nil, reader, func(int, map[string]any) error { return nil }); err == nil {
			t.Fatal("expected nil-processor error")
		}
	})

	t.Run("nilReader", func(t *testing.T) {
		// json.go StreamLinesIntoWithProcessor: nil reader guard.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		if _, err := StreamLinesIntoWithProcessor(p, nil, func(int, map[string]any) error { return nil }); err == nil {
			t.Fatal("expected nil-reader error")
		}
	})

	t.Run("closedProcessor", func(t *testing.T) {
		// json.go StreamLinesIntoWithProcessor: governance rejects after Close.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_ = p.Close()
		if _, err := StreamLinesIntoWithProcessor(p, reader, func(int, map[string]any) error { return nil }); err == nil {
			t.Fatal("expected closed-processor error")
		}
	})

	t.Run("continueOnErrSkipsBadLines", func(t *testing.T) {
		// json.go StreamLinesIntoWithProcessor: JSONLContinueOnErr tolerates
		// per-line unmarshal failures.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		results, err := StreamLinesInto(
			strings.NewReader("notjson\n{\"a\":1}\n"),
			func(lineNum int, data map[string]any) error { return nil },
			Config{JSONLContinueOnErr: true})
		if err != nil {
			t.Fatalf("StreamLinesInto: %v", err)
		}
		if len(results) != 1 {
			t.Fatalf("results = %#v, want the single good line", results)
		}
	})

	t.Run("scannerLineTooLong", func(t *testing.T) {
		// json.go StreamLinesIntoWithProcessor: bufio.ErrTooLong is wrapped
		// with the stream op name.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		long := strings.Repeat("a", 4096)
		_, err = StreamLinesInto(
			strings.NewReader("\""+long+"\"\n"),
			func(lineNum int, data map[string]any) error { return nil },
			Config{JSONLMaxLineSize: 64})
		if err == nil {
			t.Fatal("expected too-long error")
		}
	})
}

// TestJSONL_StreamEngines pins StreamJSONL/StreamJSONLChunked/ StreamJSONLParallelWithContext
// guards and callback-error arms (processor_streamjsonl.go).
func TestJSONL_StreamEngines(t *testing.T) {
	good := "{\"a\":1}\n{\"a\":2}\n"

	t.Run("streamJSONLNilReader", func(t *testing.T) {
		// processor_streamjsonl.go StreamJSONL: nil reader guard.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		if err := p.StreamJSONL(nil, func(int, *IterableValue) error { return nil }); err == nil {
			t.Fatal("expected nil-reader error")
		}
	})

	t.Run("chunkedNilReader", func(t *testing.T) {
		// processor_streamjsonl.go StreamJSONLChunked: nil reader guard.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		if err := p.StreamJSONLChunked(nil, 2, func([]*IterableValue) error { return nil }); err == nil {
			t.Fatal("expected nil-reader error")
		}
	})

	t.Run("chunkedCallbackBreak", func(t *testing.T) {
		// processor_streamjsonl.go StreamJSONLChunked: errBreak from a chunk
		// callback is a clean stop.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		calls := 0
		err = p.StreamJSONLChunked(strings.NewReader(good), 1, func(chunk []*IterableValue) error {
			calls++
			return errBreak
		})
		if err != nil {
			t.Fatalf("StreamJSONLChunked with break: %v", err)
		}
		if calls != 1 {
			t.Fatalf("chunk callback ran %d times, want 1", calls)
		}
	})

	t.Run("chunkedCallbackError", func(t *testing.T) {
		// processor_streamjsonl.go StreamJSONLChunked: plain callback errors propagate.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		boom := errors.New("gap chunk failure")
		if err := p.StreamJSONLChunked(strings.NewReader(good), 1, func([]*IterableValue) error { return boom }); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
	})

	t.Run("parallelNilReader", func(t *testing.T) {
		// processor_streamjsonl.go StreamJSONLParallelWithContext: nil reader.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		if err := p.StreamJSONLParallelWithContext(context.Background(), nil, 2, func(int, *IterableValue) error { return nil }); err == nil {
			t.Fatal("expected nil-reader error")
		}
	})

	t.Run("parallelCallbackError", func(t *testing.T) {
		// processor_streamjsonl.go StreamJSONLParallelWithContext: worker
		// callback errors propagate.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		boom := errors.New("gap parallel failure")
		err = p.StreamJSONLParallelWithContext(context.Background(), strings.NewReader(good), 2,
			func(int, *IterableValue) error { return boom })
		if err == nil {
			t.Fatal("expected callback error")
		}
	})
}

// TestJSONL_ToJSONLArms pins ToJSONL/ParseJSONL/JSONLWriter branches (json.go).
func TestJSONL_ToJSONLArms(t *testing.T) {
	t.Run("parseJSONLClosed", func(t *testing.T) {
		// json.go Processor.ParseJSONL: closed-processor rejection.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_ = p.Close()
		if _, err := p.ParseJSONL([]byte("{\"a\":1}\n")); err == nil {
			t.Fatal("expected closed-processor error")
		}
	})

	t.Run("toJSONLClosed", func(t *testing.T) {
		// json.go Processor.ToJSONL: closed-processor rejection.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_ = p.Close()
		if _, err := p.ToJSONL([]any{1}); err == nil {
			t.Fatal("expected closed-processor error")
		}
	})

	t.Run("toJSONLGovernanceExhausted", func(t *testing.T) {
		// json.go Processor.ToJSONL: beginGovernedOp rejection when the concurrency slot
		// is already held.
		p, err := New(Config{MaxConcurrency: 1})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		if err := p.acquireSemaphore(); err != nil {
			t.Fatalf("acquire: %v", err)
		}
		if _, err := p.ToJSONL([]any{1}); err == nil {
			t.Fatal("expected concurrency rejection")
		}
		p.releaseSemaphore()
	})

	t.Run("toJSONLUnencodableItem", func(t *testing.T) {
		// json.go Processor.ToJSONL: per-item encode failure propagates.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		if _, err := p.ToJSONL([]any{make(chan int)}); err == nil {
			t.Fatal("expected encode error")
		}
		if _, err := ToJSONLString([]any{make(chan int)}); err == nil {
			t.Fatal("expected ToJSONLString error")
		}
		p2, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p2.Close()
		if _, err := p2.ToJSONLString([]any{make(chan int)}); err == nil {
			t.Fatal("expected processor ToJSONLString error")
		}
	})

	t.Run("writeRawArms", func(t *testing.T) {
		// json.go JSONLWriter.WriteRaw: nil underlying writer and write
		// failure arms; successful raw writes gain a newline.
		var count int
		w := NewJSONLWriter(&failWriter{wrote: &count})
		if err := w.WriteRaw([]byte("{\"a\":1}")); err == nil {
			t.Fatal("expected write error")
		}
		if err := w.WriteRaw([]byte("{\"a\":1}")); err == nil {
			t.Fatal("expected cached error on second call")
		}

		nilWriter := NewJSONLWriter(nil)
		if err := nilWriter.WriteRaw([]byte("{\"a\":1}")); err == nil {
			t.Fatal("expected nil-writer error")
		}

		var sb strings.Builder
		okw := NewJSONLWriter(&sb)
		if err := okw.WriteRaw([]byte("{\"a\":1}")); err != nil {
			t.Fatalf("WriteRaw: %v", err)
		}
		if !strings.HasSuffix(sb.String(), "\n") {
			t.Fatalf("output = %q, want trailing newline", sb.String())
		}
	})

	t.Run("foreachFileChunkedArms", func(t *testing.T) {
		// file.go ForeachFileChunked: missing file and callback error arms.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()

		missing := filepath.Join(t.TempDir(), "missing.jsonl")
		if err := p.ForeachFileChunked(missing, 2, func([]*IterableValue) error { return nil }); err == nil {
			t.Fatal("expected missing-file error")
		}

		// ForeachFileChunked treats the file as ONE JSON array document and walks it in chunks,
		// so the fixture is an array, not JSONL.
		good := filepath.Join(t.TempDir(), "good.json")
		if err := os.WriteFile(good, []byte("[{\"a\":1},{\"a\":2}]"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		chunks := 0
		if err := p.ForeachFileChunked(good, 1, func(chunk []*IterableValue) error {
			chunks++
			return nil
		}); err != nil {
			t.Fatalf("ForeachFileChunked: %v", err)
		}
		if chunks != 2 {
			t.Fatalf("chunks = %d, want 2", chunks)
		}
		if err := p.ForeachFileChunked(good, 1, func([]*IterableValue) error {
			return errors.New("gap foreach failure")
		}); err == nil {
			t.Fatal("expected callback error")
		}
	})

	t.Run("streamJSONLFileArms", func(t *testing.T) {
		// processor_streamjsonl.go StreamJSONLFile: missing file and callback error arms.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()

		missing := filepath.Join(t.TempDir(), "missing.jsonl")
		if err := p.StreamJSONLFile(missing, func(int, *IterableValue) error { return nil }); err == nil {
			t.Fatal("expected missing-file error")
		}

		good := filepath.Join(t.TempDir(), "good.jsonl")
		if err := os.WriteFile(good, []byte("{\"a\":1}\n"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if err := p.StreamJSONLFile(good, func(int, *IterableValue) error {
			return errors.New("gap stream file failure")
		}); err == nil {
			t.Fatal("expected callback error")
		}
	})
}

// TestJSONL_ScanLimitDefaults pins the JSONL limit fallbacks: a non-positive JSONLBufferSize /
// JSONLMaxLineSize resolves to the engine defaults, the scanner-buf clamp still enforces
// a smaller line cap, and the per-line nesting cap defaults to DefaultMaxNestingDepth
// when the config does not set one.
func TestJSONL_ScanLimitDefaults(t *testing.T) {
	t.Run("non-positive limits resolve to engine defaults", func(t *testing.T) {
		bufCap, maxToken := jsonlScanLimits(&Config{JSONLBufferSize: -1, JSONLMaxLineSize: -1})
		if bufCap != defaultScannerBufSize {
			t.Errorf("bufCap = %d, want defaultScannerBufSize %d", bufCap, defaultScannerBufSize)
		}
		if maxToken != defaultMaxLineSize+1 {
			t.Errorf("maxToken = %d, want defaultMaxLineSize+1 %d", maxToken, defaultMaxLineSize+1)
		}
	})

	t.Run("scanner buffer clamps to a smaller line cap", func(t *testing.T) {
		bufCap, maxToken := jsonlScanLimits(&Config{JSONLBufferSize: 64 * 1024, JSONLMaxLineSize: 128})
		if bufCap != 129 || maxToken != 129 {
			t.Errorf("bufCap/maxToken = %d/%d, want 129/129 (maxLine+1 clamp)", bufCap, maxToken)
		}
	})

	t.Run("unset depth resolves to DefaultMaxNestingDepth", func(t *testing.T) {
		if got := jsonlMaxDepth(&Config{}); got != DefaultMaxNestingDepth {
			t.Errorf("jsonlMaxDepth = %d, want DefaultMaxNestingDepth %d", got, DefaultMaxNestingDepth)
		}
	})

	t.Run("degenerate limits still stream normal lines", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()

		cfg := DefaultConfig()
		cfg.JSONLBufferSize = -1
		cfg.JSONLMaxLineSize = -1
		var lineNums []int
		err = p.StreamJSONL(strings.NewReader("{\"a\":1}\n{\"b\":[2,3]}"), func(lineNum int, item *IterableValue) error {
			lineNums = append(lineNums, lineNum)
			return nil
		}, cfg)
		if err != nil {
			t.Fatalf("StreamJSONL with degenerate limits: %v", err)
		}
		if len(lineNums) != 2 {
			t.Errorf("processed %v, want both lines", lineNums)
		}
	})
}

// TestDecodeJSONLLineBytes_PreserveParity pins byte/string decode-path parity after the JSONL audit
// F5a: the bytes variants must reproduce the string variants' results exactly, including Number
// literal preservation and trailing-content rejection.
func TestDecodeJSONLLineBytes_PreserveParity(t *testing.T) {
	dec := newNumberPreservingDecoder(true)
	lines := []string{
		`{"price":1.50,"count":3}`,
		`{"big":123456789012345678901234567890,"neg":-0.0001}`,
		`[1.0,2.50,{"k":7.00}]`,
		`"scalar"`,
	}
	for _, line := range lines {
		viaStr, errStr := dec.decodeToAny(line)
		viaBytes, errBytes := dec.decodeToAnyBytes([]byte(line))
		if (errStr == nil) != (errBytes == nil) {
			t.Fatalf("line %q: err mismatch: string=%v bytes=%v", line, errStr, errBytes)
		}
		if errStr != nil {
			continue
		}
		if got := fmt.Sprintf("%#v", viaStr); got != fmt.Sprintf("%#v", viaBytes) {
			t.Errorf("line %q: decode mismatch:\n string=%s\n bytes =%s", line, got, fmt.Sprintf("%#v", viaBytes))
		}
	}

	// Number literals survive identically on both paths.
	obj, err := dec.decodeToAnyBytes([]byte(`{"price":1.50}`))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	m := obj.(map[string]any)
	num, ok := m["price"].(Number)
	if !ok {
		t.Fatalf("price is %T, want Number", m["price"])
	}
	if string(num) != "1.50" {
		t.Errorf("Number literal = %q, want 1.50", string(num))
	}

	// Trailing content is rejected on both paths (decodeSingleValue parity).
	for _, bad := range []string{`{"a":1}{"b":2}`, `{"a":1} trailing`} {
		if _, err := dec.decodeToAny(bad); err == nil {
			t.Errorf("string path accepted trailing content: %q", bad)
		}
		if _, err := dec.decodeToAnyBytes([]byte(bad)); err == nil {
			t.Errorf("bytes path accepted trailing content: %q", bad)
		}
	}

	// decodePreservingTyped parity through the public typed entry point. Pre-existing semantics
	// (verified against the pre-F5a tree): non-*any targets re-encode through the custom encoder,
	// so map values decode as float64 — the bytes variant must reproduce exactly that.
	var target map[string]any
	if err := decodePreservingTypedBytes([]byte(`{"x":1.50}`), &target, false); err != nil {
		t.Fatalf("typed bytes decode: %v", err)
	}
	if f, ok := target["x"].(float64); !ok || f != 1.5 {
		t.Errorf("typed x = %#v, want float64 1.5", target["x"])
	}
	var asAny any
	if err := decodePreservingTypedBytes([]byte(`{"x":1.50}`), &asAny, false); err != nil {
		t.Fatalf("typed *any decode: %v", err)
	}
	if n, ok := asAny.(map[string]any)["x"].(Number); !ok || string(n) != "1.50" {
		t.Errorf("typed *any x = %#v, want Number 1.50", asAny.(map[string]any)["x"])
	}
}

// TestJSONL_LineSecurityScan pins the per-line security pipeline: the DEFAULT path rejects
// invalid UTF-8 unconditionally (family-consistent with the document family; SkipValidation
// opts out) while the dangerous-pattern scan stays opt-in (JSONLLineSecurityScan) —
// pattern/UTF-8 rejection with line numbers when on, ContinueOnErr downgrade,
// SkipValidation precedence, pattern-config honors, per-call cfg plumbing, and engine coverage.
func TestJSONL_LineSecurityScan(t *testing.T) {
	good := `{"id":1,"name":"ok"}`
	evil := `{"x":"__proto__"}`
	invalidUTF8 := "{\"x\":\"" + "\xC3\x28" + "\"}"

	scanCfg := func() Config {
		c := DefaultConfig()
		c.JSONLLineSecurityScan = true
		return c
	}

	t.Run("defaultOff", func(t *testing.T) {
		p, _ := New()
		defer p.Close()
		var n int
		err := p.StreamJSONL(strings.NewReader(good+"\n"+evil+"\n"), func(_ int, _ *IterableValue) error {
			n++
			return nil
		})
		if err != nil {
			t.Fatalf("err = %v, want nil (scan is opt-in)", err)
		}
		if n != 2 {
			t.Errorf("processed %d lines, want 2", n)
		}
	})

	t.Run("defaultPathRejectsInvalidUTF8", func(t *testing.T) {
		// Family consistency: the document family rejects invalid UTF-8 by default; the
		// default (scan-off) JSONL path must too — the stdlib fallback used to decode the
		// line with U+FFFD substitution, silently mutating the delivered value.
		p, _ := New()
		defer p.Close()
		err := p.StreamJSONL(strings.NewReader(invalidUTF8+"\n"), func(_ int, _ *IterableValue) error { return nil })
		if !errors.Is(err, ErrInvalidJSON) {
			t.Fatalf("err = %v, want ErrInvalidJSON (default-path UTF-8 gate)", err)
		}
		if !strings.Contains(err.Error(), "line 1") {
			t.Errorf("err = %v, want line-1 prefix", err)
		}
	})

	t.Run("defaultPathUTF8ContinueOnErr", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.JSONLContinueOnErr = true
		p, _ := New(cfg)
		defer p.Close()
		var lines []int
		err := p.StreamJSONL(strings.NewReader(invalidUTF8+"\n"+good+"\n"), func(lineNum int, _ *IterableValue) error {
			lines = append(lines, lineNum)
			return nil
		})
		if err != nil {
			t.Fatalf("err = %v, want nil (downgraded)", err)
		}
		if len(lines) != 1 || lines[0] != 2 {
			t.Errorf("delivered lines = %v, want [2]", lines)
		}
	})

	t.Run("skipValidationOmitsUTF8Gate", func(t *testing.T) {
		// SkipValidation is the stdlib-exact opt-out: the document family accepts invalid
		// UTF-8 under it (stdlib coerces), and the JSONL default path must match.
		cfg := DefaultConfig()
		cfg.SkipValidation = true
		p, _ := New(cfg)
		defer p.Close()
		var n int
		err := p.StreamJSONL(strings.NewReader(invalidUTF8+"\n"), func(_ int, _ *IterableValue) error {
			n++
			return nil
		})
		if err != nil {
			t.Fatalf("err = %v, want nil (SkipValidation opts out of the UTF-8 gate)", err)
		}
		if n != 1 {
			t.Errorf("processed %d lines, want 1", n)
		}
	})

	t.Run("patternHit", func(t *testing.T) {
		p, _ := New(scanCfg())
		defer p.Close()
		var first int
		err := p.StreamJSONL(strings.NewReader(good+"\n"+evil+"\n"), func(lineNum int, _ *IterableValue) error {
			if first == 0 {
				first = lineNum
			}
			return nil
		})
		if !errors.Is(err, ErrSecurityViolation) {
			t.Fatalf("err = %v, want ErrSecurityViolation", err)
		}
		if !strings.Contains(err.Error(), "line 2") {
			t.Errorf("err = %v, want line-2 prefix", err)
		}
		if first != 1 {
			t.Errorf("first delivered line = %d, want 1 (good line first)", first)
		}
	})

	t.Run("invalidUTF8", func(t *testing.T) {
		p, _ := New(scanCfg())
		defer p.Close()
		err := p.StreamJSONL(strings.NewReader(invalidUTF8+"\n"), func(_ int, _ *IterableValue) error { return nil })
		if !errors.Is(err, ErrInvalidJSON) {
			t.Fatalf("err = %v, want ErrInvalidJSON", err)
		}
		if !strings.Contains(err.Error(), "line 1") {
			t.Errorf("err = %v, want line-1 prefix", err)
		}
	})

	t.Run("continueOnErrDowngrade", func(t *testing.T) {
		cfg := scanCfg()
		cfg.JSONLContinueOnErr = true
		p, _ := New(cfg)
		defer p.Close()
		var lines []int
		err := p.StreamJSONL(strings.NewReader(good+"\n"+evil+"\n"+good+"\n"), func(lineNum int, _ *IterableValue) error {
			lines = append(lines, lineNum)
			return nil
		})
		if err != nil {
			t.Fatalf("err = %v, want nil (downgraded)", err)
		}
		if len(lines) != 2 || lines[0] != 1 || lines[1] != 3 {
			t.Errorf("delivered lines = %v, want [1 3]", lines)
		}
	})

	t.Run("skipValidationWins", func(t *testing.T) {
		cfg := scanCfg()
		cfg.SkipValidation = true
		p, _ := New(cfg)
		defer p.Close()
		var n int
		err := p.StreamJSONL(strings.NewReader(good+"\n"+evil+"\n"), func(_ int, _ *IterableValue) error {
			n++
			return nil
		})
		if err != nil {
			t.Fatalf("err = %v, want nil (SkipValidation wins)", err)
		}
		if n != 2 {
			t.Errorf("processed %d lines, want 2", n)
		}
	})

	t.Run("disableDefaultPatternsHonored", func(t *testing.T) {
		// __proto__ is a CRITICAL pattern (always enforced); use a warning-level built-in
		// to observe the disable flag.
		warning := `{"x":"<script>alert(1)</script>"}`
		cfg := scanCfg()
		cfg.DisableDefaultPatterns = true
		p, _ := New(cfg)
		defer p.Close()
		var n int
		err := p.StreamJSONL(strings.NewReader(good+"\n"+warning+"\n"), func(_ int, _ *IterableValue) error {
			n++
			return nil
		})
		if err != nil {
			t.Fatalf("err = %v, want nil (defaults disabled)", err)
		}
		if n != 2 {
			t.Errorf("processed %d lines, want 2", n)
		}
		// Same line with defaults ENABLED must be rejected.
		p2, _ := New(scanCfg())
		defer p2.Close()
		err = p2.StreamJSONL(strings.NewReader(warning+"\n"), func(_ int, _ *IterableValue) error { return nil })
		if !errors.Is(err, ErrSecurityViolation) {
			t.Fatalf("err = %v, want ErrSecurityViolation with defaults on", err)
		}
	})

	t.Run("additionalPatternsHonored", func(t *testing.T) {
		cfg := scanCfg()
		cfg.DisableDefaultPatterns = true
		cfg.AdditionalDangerousPatterns = []DangerousPattern{{Pattern: "SECRET-token", Name: "custom secret"}}
		p, _ := New(cfg)
		defer p.Close()
		err := p.StreamJSONL(strings.NewReader(`{"x":"SECRET-token"}`+"\n"), func(_ int, _ *IterableValue) error { return nil })
		if !errors.Is(err, ErrSecurityViolation) {
			t.Fatalf("err = %v, want ErrSecurityViolation for custom pattern", err)
		}
	})

	t.Run("perCallCfgApplies", func(t *testing.T) {
		p, _ := New()
		defer p.Close()
		err := p.StreamJSONL(strings.NewReader(evil+"\n"), func(_ int, _ *IterableValue) error { return nil }, scanCfg())
		if !errors.Is(err, ErrSecurityViolation) {
			t.Fatalf("per-call cfg err = %v, want ErrSecurityViolation", err)
		}
	})

	t.Run("parallelEngine", func(t *testing.T) {
		p, _ := New()
		defer p.Close()
		err := p.StreamJSONLParallelWithContext(context.Background(), strings.NewReader(evil+"\n"), 2,
			func(_ int, _ *IterableValue) error { return nil }, scanCfg())
		if !errors.Is(err, ErrSecurityViolation) {
			t.Fatalf("parallel err = %v, want ErrSecurityViolation", err)
		}
	})

	t.Run("chunkedEngine", func(t *testing.T) {
		p, _ := New()
		defer p.Close()
		err := p.StreamJSONLChunked(strings.NewReader(evil+"\n"), 1,
			func(_ []*IterableValue) error { return nil }, scanCfg())
		if !errors.Is(err, ErrSecurityViolation) {
			t.Fatalf("chunked err = %v, want ErrSecurityViolation", err)
		}
	})

	t.Run("streamLinesInto", func(t *testing.T) {
		_, err := StreamLinesInto[map[string]any](strings.NewReader(evil+"\n"), nil, scanCfg())
		if !errors.Is(err, ErrSecurityViolation) {
			t.Fatalf("StreamLinesInto err = %v, want ErrSecurityViolation", err)
		}
	})

	t.Run("packageLevel", func(t *testing.T) {
		err := StreamJSONL(strings.NewReader(evil+"\n"), func(_ int, _ *IterableValue) error { return nil }, scanCfg())
		if !errors.Is(err, ErrSecurityViolation) {
			t.Fatalf("package-level err = %v, want ErrSecurityViolation", err)
		}
	})
}

// TestJSONLConfig_JSONLMaxMemoryClamp pins the [10MB, 1TiB] clamp range:
// only values <= 0 or above 1TiB are adjusted.
func TestJSONLConfig_JSONLMaxMemoryClamp(t *testing.T) {
	over := Config{JSONLMaxMemory: 1 << 50}
	if err := over.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if over.JSONLMaxMemory != 1<<40 {
		t.Errorf("over-max = %d, want clamp to 1<<40", over.JSONLMaxMemory)
	}
	warned := Config{JSONLMaxMemory: 1 << 50}
	found := false
	for _, w := range warned.ValidateWithWarnings() {
		if w.Field == "JSONLMaxMemory" {
			found = true
		}
	}
	if !found {
		t.Error("clamp produced no warning entry")
	}

	neg := Config{JSONLMaxMemory: -5}
	_ = neg.Validate()
	if neg.JSONLMaxMemory != 10*1024*1024 {
		t.Errorf("negative = %d, want 10MB floor", neg.JSONLMaxMemory)
	}

	inRange := Config{JSONLMaxMemory: 123456789}
	_ = inRange.Validate()
	if inRange.JSONLMaxMemory != 123456789 {
		t.Errorf("in-range value = %d, want untouched", inRange.JSONLMaxMemory)
	}
}

// TestProcessor_StreamJSONLParallel_DecodeErrorPropagates pins the F3 move of the decode
// into workers: a malformed line surfaces with its line number and the underlying stdlib error,
// via the same firstErr channel as callback errors.
func TestProcessor_StreamJSONLParallel_DecodeErrorPropagates(t *testing.T) {
	p, _ := New()
	defer p.Close()

	input := `{"a":1}` + "\n" + `notjson` + "\n" + `{"c":3}` + "\n"
	// Atomic: the callback runs on parallel worker goroutines (the engine requires a
	// concurrent-safe fn); a plain increment is a data race the race detector flags.
	var delivered atomic.Int64
	err := p.StreamJSONLParallel(strings.NewReader(input), 2, func(_ int, _ *IterableValue) error {
		delivered.Add(1)
		return nil
	})
	if err == nil {
		t.Fatal("want error for malformed line")
	}
	if !strings.Contains(err.Error(), "line 2") {
		t.Errorf("err = %v, want line-2 attribution", err)
	}
	var syn *json.SyntaxError
	if !errors.As(err, &syn) {
		t.Errorf("err = %v (%T), want wrapped *json.SyntaxError", err, err)
	}
	if delivered.Load() > 3 {
		t.Errorf("delivered = %d, want <= 3", delivered.Load())
	}
}

// TestProcessor_StreamJSONLParallel_ContinueOnErrSkipsBadLines pins the worker-side ContinueOnErr
// downgrade of decode errors.
func TestProcessor_StreamJSONLParallel_ContinueOnErrSkipsBadLines(t *testing.T) {
	cfg := DefaultConfig()
	cfg.JSONLContinueOnErr = true
	p, _ := New(cfg)
	defer p.Close()

	var sb strings.Builder
	var wantLines []int
	for i := 1; i <= 55; i++ {
		if i%11 == 0 {
			sb.WriteString("BROKEN\n")
			continue
		}
		fmt.Fprintf(&sb, "{\"i\":%d}\n", i)
		wantLines = append(wantLines, i)
	}

	var mu sync.Mutex
	got := make(map[int]bool)
	err := p.StreamJSONLParallel(strings.NewReader(sb.String()), 4, func(lineNum int, item *IterableValue) error {
		mu.Lock()
		got[item.GetInt("i")] = lineNum >= 1
		mu.Unlock()
		return nil
	})
	if err != nil {
		t.Fatalf("err = %v, want nil (bad lines skipped)", err)
	}
	if len(got) != len(wantLines) {
		t.Fatalf("collected %d ids, want %d", len(got), len(wantLines))
	}
	for _, i := range wantLines {
		if !got[i] {
			t.Errorf("missing id %d", i)
		}
	}
}

// TestProcessor_StreamJSONLParallel_LineCoverageLarge pins full coverage and payload integrity
// across 10k lines with 8 workers — a missing line clone would surface as corrupted payloads
// or duplicate/missing ids here (and as a race under -race).
func TestProcessor_StreamJSONLParallel_LineCoverageLarge(t *testing.T) {
	p, _ := New()
	defer p.Close()

	const n = 10000
	var sb strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&sb, "{\"id\":%d,\"name\":\"user-%d\"}\n", i, i)
	}

	var mu sync.Mutex
	ids := make(map[int]string)
	err := p.StreamJSONLParallel(strings.NewReader(sb.String()), 8, func(_ int, item *IterableValue) error {
		mu.Lock()
		ids[item.GetInt("id")] = item.GetString("name")
		mu.Unlock()
		return nil
	})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(ids) != n {
		t.Fatalf("collected %d unique ids, want %d", len(ids), n)
	}
	for i := 1; i <= n; i++ {
		if got := ids[i]; got != fmt.Sprintf("user-%d", i) {
			t.Fatalf("id %d payload = %q (clone aliasing?)", i, got)
		}
	}
}

// TestProcessor_StreamJSONLParallel_BreakCleanStop pins item.Break() on the parallel engine: nil
// error, bounded callbacks, stream terminated.
func TestProcessor_StreamJSONLParallel_BreakCleanStop(t *testing.T) {
	p, _ := New()
	defer p.Close()

	const n = 5000
	var sb strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&sb, "{\"i\":%d}\n", i)
	}

	var count int64
	err := p.StreamJSONLParallel(strings.NewReader(sb.String()), 4, func(_ int, item *IterableValue) error {
		atomic.AddInt64(&count, 1)
		if item.GetInt("i") == 3 {
			return item.Break()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("err = %v, want nil (clean Break)", err)
	}
	// In-flight jobs already queued may still deliver after the break, but the stream must stop
	// far short of the full 5000 lines.
	if c := atomic.LoadInt64(&count); c >= n {
		t.Errorf("delivered %d lines, want early stop", c)
	}
}

// ============================================================================
// FAST LINE PARSER INTEGRATION (P0-1)
// The reflection-free fast line parser handles these lines; the tests pin the
// stdlib-parity contracts through the public API so a parser change that
// drifts from encoding/json semantics fails loudly here.
// ============================================================================

// TestStreamJSONL_FastLine_StdlibParity pins type-for-type and value-for-value
// parity with encoding/json on lines the fast parser accepts: duplicate keys
// (last wins), escape/surrogate decoding, and float64 number semantics
// (including big integers beyond float64 integer precision and negative zero).
func TestStreamJSONL_FastLine_StdlibParity(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("Failed to create processor: %v", err)
	}
	defer processor.Close()

	input := `{"dup":"first","dup":"second","esc":"caf\u00e9 \ud83d\ude00","n":12.75}
{"big":12345678901234567890,"neg":"\ud800","arr":["\u0000",true,null]}`
	var std []map[string]any
	for _, line := range strings.Split(input, "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("stdlib rejected fixture line: %v", err)
		}
		std = append(std, m)
	}

	var got []map[string]any
	err = processor.StreamJSONL(strings.NewReader(input), func(lineNum int, item *IterableValue) error {
		data, ok := item.GetData().(map[string]any)
		if !ok {
			t.Errorf("line %d: data is %T, want map[string]any", lineNum, item.GetData())
		}
		got = append(got, data)
		return nil
	})
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if len(got) != len(std) {
		t.Fatalf("got %d lines, want %d", len(got), len(std))
	}
	for i := range std {
		if !reflect.DeepEqual(got[i], std[i]) {
			t.Errorf("line %d parity mismatch:\n got %#v\nwant %#v", i+1, got[i], std[i])
		}
	}
	// Explicit type pins the suite already relies on elsewhere.
	if got[0]["n"] != float64(12.75) {
		t.Errorf("n = %T (%#v), want float64", got[0]["n"], got[0]["n"])
	}
}

// TestStreamJSONL_FastLine_RetainedStrings pins the never-alias-the-scanner
// contract: strings retained from an early line must survive every later Scan
// (the serial engine reuses the scanner buffer per line).
func TestStreamJSONL_FastLine_RetainedStrings(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("Failed to create processor: %v", err)
	}
	defer processor.Close()

	input := `{"v":"first-\u00e9"}
{"v":"second"}
{"v":"third"}`
	var retained []string
	err = processor.StreamJSONL(strings.NewReader(input), func(lineNum int, item *IterableValue) error {
		if lineNum == 1 {
			retained = append(retained, item.GetString("v"))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if len(retained) != 1 || retained[0] != "first-é" {
		t.Fatalf("retained = %#v, want [%q]", retained, "first-é")
	}
}

// ============================================================================
// SEGMENTED JSONL STREAMING — merged from jsonl_segmented_test.go.
// The tiny per-call JSONLMaxMemory values below stay effective through
// resolveJSONLOptions (checkInt64Clamp only adjusts values <= 0 or above the max);
// with the JSONLMaxLineSize floor at 1024 they push the engine into its degenerate
// target=1 mode — one line per segment — the strongest forcing function for
// line-number continuity and Break propagation.
// ============================================================================
// tinySegCfg returns a per-call Config whose memory budget forces
// line-per-segment splitting while still admitting short lines.
func tinySegCfg() Config {
	c := DefaultConfig()
	c.JSONLMaxMemory = 300
	return c
}

func writeSegFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.jsonl")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	return path
}

func TestProcessor_StreamJSONLFileSegmented_SmallFileDelegates(t *testing.T) {
	path := writeSegFile(t, `{"i":1}`+"\n"+`{"i":2}`+"\n")

	p, _ := New()
	defer p.Close()

	var segItems, refItems []any
	var segLines, refLines []int
	if err := p.StreamJSONLFileSegmented(path, func(lineNum int, item *IterableValue) error {
		segItems = append(segItems, item.GetData())
		segLines = append(segLines, lineNum)
		return nil
	}); err != nil {
		t.Fatalf("segmented: %v", err)
	}
	if err := p.StreamJSONLFile(path, func(lineNum int, item *IterableValue) error {
		refItems = append(refItems, item.GetData())
		refLines = append(refLines, lineNum)
		return nil
	}); err != nil {
		t.Fatalf("reference: %v", err)
	}
	if fmt.Sprint(segItems) != fmt.Sprint(refItems) || fmt.Sprint(segLines) != fmt.Sprint(refLines) {
		t.Errorf("delegate mismatch: items %v vs %v, lines %v vs %v", segItems, refItems, segLines, refLines)
	}

	p2, _ := New()
	defer p2.Close()
	before := p2.GetStats().OperationCount
	_ = p2.StreamJSONLFileSegmented(path, func(_ int, _ *IterableValue) error { return nil })
	if after := p2.GetStats().OperationCount; after != before+1 {
		t.Errorf("OperationCount delta = %d, want 1 for the whole call", after-before)
	}
}

// segILines builds n `{"i":k}` JSONL lines (k = 1..n), each newline-terminated.
func segILines(n int) string {
	var sb strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&sb, "{\"i\":%d}\n", i)
	}
	return sb.String()
}

// TestProcessor_StreamJSONLFileSegmented_Contracts folds the five small single-behavior
// segmented-engine pins (skipped-line continuity, mid-stream Break, callback-error abort,
// PreserveNumbers literals, per-line security scan) into one table. The multi-phase or
// heavyweight segmented tests (oversized lines, edge shapes, path validation, end-to-end,
// segment budget, MaxJSONSize divergence) stay as separate functions.
func TestProcessor_StreamJSONLFileSegmented_Contracts(t *testing.T) {
	boom := errors.New("boom")

	tests := []struct {
		name        string
		content     string
		mutateCfg   func(*Config)
		breakAtI    int      // return item.Break() when {"i"} equals this (0 = never)
		errAtLine   int      // return boom when lineNum equals this (0 = never)
		wantLines   []int    // delivered physical line numbers (nil = not checked)
		wantI       []int    // delivered {"i"} values (nil = not checked)
		wantLiteral []string // PreserveNumbers literals for {"price"} (nil = not checked)
		wantErr     error    // errors.Is target (nil = err must be nil)
		errContains string   // substring required in the error text (optional)
		wantFirst   int      // first delivered line number (0 = not checked)
	}{
		{
			// Blank (2, 6) and comment (4) lines must be COUNTED but never delivered —
			// the delivered physical line numbers prove continuity is preserved.
			name: "lineContinuityCountsSkippedLines",
			content: `{"i":1}` + "\n" +
				"\n" +
				`{"i":2}` + "\n" +
				"# comment\n" +
				`{"i":3}` + "\n" +
				"\n" +
				`{"i":4}` + "\n",
			mutateCfg: func(c *Config) { c.JSONLSkipComments = true },
			wantLines: []int{1, 3, 5, 7},
			wantI:     []int{1, 2, 3, 4},
		},
		{
			name:      "breakMidSegmentStopsWholeStream",
			content:   segILines(20),
			breakAtI:  3,
			wantLines: []int{1, 2, 3},
			wantI:     []int{1, 2, 3},
		},
		{
			name:      "callbackErrorAborts",
			content:   segILines(10),
			errAtLine: 2,
			wantErr:   boom,
			wantLines: []int{1, 2},
			wantI:     []int{1, 2},
		},
		{
			name:        "preserveNumbersKeepsLiterals",
			content:     `{"price":1.50}` + "\n" + `{"price":2.25}` + "\n" + `{"price":3.00}` + "\n",
			mutateCfg:   func(c *Config) { c.PreserveNumbers = true },
			wantLiteral: []string{"1.50", "2.25", "3.00"},
		},
		{
			name:        "lineSecurityScanNamesPhysicalLine",
			content:     `{"i":1}` + "\n" + `{"x":"__proto__"}` + "\n" + `{"i":3}` + "\n",
			mutateCfg:   func(c *Config) { c.JSONLLineSecurityScan = true },
			wantErr:     ErrSecurityViolation,
			errContains: "line 2",
			wantFirst:   1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeSegFile(t, tt.content)

			cfg := tinySegCfg()
			if tt.mutateCfg != nil {
				tt.mutateCfg(&cfg)
			}

			p, _ := New()
			defer p.Close()

			var lines []int
			var is []int
			var literals []string
			var first int
			err := p.StreamJSONLFileSegmented(path, func(lineNum int, item *IterableValue) error {
				if first == 0 {
					first = lineNum
				}
				lines = append(lines, lineNum)
				is = append(is, item.GetInt("i"))
				if v := item.Get("price"); v != nil {
					if n, ok := v.(Number); ok {
						literals = append(literals, string(n))
					} else {
						literals = append(literals, fmt.Sprintf("%T", v))
					}
				}
				if tt.breakAtI > 0 && item.GetInt("i") == tt.breakAtI {
					return item.Break()
				}
				if tt.errAtLine > 0 && lineNum == tt.errAtLine {
					return boom
				}
				return nil
			}, cfg)

			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				if tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
					t.Errorf("err = %v, want it to name %q", err, tt.errContains)
				}
			} else if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if tt.wantLines != nil && fmt.Sprint(lines) != fmt.Sprint(tt.wantLines) {
				t.Errorf("line numbers = %v, want %v", lines, tt.wantLines)
			}
			if tt.wantI != nil && fmt.Sprint(is) != fmt.Sprint(tt.wantI) {
				t.Errorf("values = %v, want %v", is, tt.wantI)
			}
			if tt.wantLiteral != nil && fmt.Sprint(literals) != fmt.Sprint(tt.wantLiteral) {
				t.Errorf("literals = %v, want %v", literals, tt.wantLiteral)
			}
			if tt.wantFirst != 0 && first != tt.wantFirst {
				t.Errorf("first delivered = %d, want %d", first, tt.wantFirst)
			}
		})
	}
}

func TestProcessor_StreamJSONLFileSegmented_OversizedLine(t *testing.T) {
	// (a) a line longer than the degenerate per-segment target but within the memory budget must
	// be delivered whole with the right number.
	med := `{"pad":"` + strings.Repeat("x", 200) + `"}`
	content := `{"i":1}` + "\n" + med + "\n" + `{"i":3}` + "\n"
	path := writeSegFile(t, content)

	p, _ := New()
	defer p.Close()

	var lines []int
	if err := p.StreamJSONLFileSegmented(path, func(lineNum int, _ *IterableValue) error {
		lines = append(lines, lineNum)
		return nil
	}, tinySegCfg()); err != nil {
		t.Fatalf("err = %v", err)
	}
	if fmt.Sprint(lines) != "[1 2 3]" {
		t.Errorf("lines = %v, want [1 2 3]", lines)
	}

	// (b) a single line longer than the memory budget fails with the same
	// sentinel the serial engine reports for the same cfg.
	big := `{"pad":"` + strings.Repeat("y", 400) + `"}`
	bigPath := writeSegFile(t, big+"\n")
	if err := p.StreamJSONLFileSegmented(bigPath, func(_ int, _ *IterableValue) error { return nil }, tinySegCfg()); !errors.Is(err, ErrSizeLimit) {
		t.Errorf("segmented err = %v, want ErrSizeLimit", err)
	}
	if err := p.StreamJSONL(strings.NewReader(big+"\n"), func(_ int, _ *IterableValue) error { return nil }, tinySegCfg()); !errors.Is(err, ErrSizeLimit) {
		t.Errorf("serial err = %v, want ErrSizeLimit (differential pin)", err)
	}
}

func TestProcessor_StreamJSONLFileSegmented_EdgeShapes(t *testing.T) {
	p, _ := New()
	defer p.Close()

	t.Run("EmptyFile", func(t *testing.T) {
		path := writeSegFile(t, "")
		var n int
		if err := p.StreamJSONLFileSegmented(path, func(_ int, _ *IterableValue) error { n++; return nil }); err != nil {
			t.Fatalf("err = %v", err)
		}
		if n != 0 {
			t.Errorf("delivered %d, want 0", n)
		}
	})

	t.Run("NoTrailingNewline", func(t *testing.T) {
		path := writeSegFile(t, `{"i":1}`+"\n"+`{"i":2}`)
		var lines []int
		if err := p.StreamJSONLFileSegmented(path, func(lineNum int, _ *IterableValue) error {
			lines = append(lines, lineNum)
			return nil
		}, tinySegCfg()); err != nil {
			t.Fatalf("err = %v", err)
		}
		if fmt.Sprint(lines) != "[1 2]" {
			t.Errorf("lines = %v, want [1 2]", lines)
		}
	})

	t.Run("ExactLimitDelegates", func(t *testing.T) {
		content := `{"i":1}` + "\n"
		path := writeSegFile(t, content)
		cfg := DefaultConfig()
		cfg.JSONLMaxMemory = int64(len(content)) // file size == budget → single pass
		var n int
		if err := p.StreamJSONLFileSegmented(path, func(_ int, _ *IterableValue) error { n++; return nil }, cfg); err != nil {
			t.Fatalf("err = %v", err)
		}
		if n != 1 {
			t.Errorf("delivered %d, want 1", n)
		}
	})
}

func TestProcessor_StreamJSONLFileSegmented_PathValidation(t *testing.T) {
	p, _ := New()
	defer p.Close()

	if err := p.StreamJSONLFileSegmented(filepath.Join(t.TempDir(), "missing.jsonl"), func(_ int, _ *IterableValue) error { return nil }); err == nil {
		t.Error("missing file: want open error")
	} else if !strings.Contains(err.Error(), "failed to open file") {
		t.Errorf("err = %v, want open failure", err)
	}

	// Traversal shape is rejected by the shared path validation before open.
	if err := p.StreamJSONLFileSegmented("..\\..\\windows\\system32\\config.jsonl", func(_ int, _ *IterableValue) error { return nil }); err == nil {
		t.Error("traversal path: want rejection")
	} else if !errors.Is(err, ErrSecurityViolation) {
		t.Errorf("err = %v, want ErrSecurityViolation", err)
	}
}

func TestProcessor_StreamJSONLFileSegmented_EndToEnd(t *testing.T) {
	var sb strings.Builder
	sb.Grow(100000 * 120)
	for i := 1; i <= 100000; i++ {
		fmt.Fprintf(&sb, "{\"id\":%d,\"name\":\"user-%d\",\"tags\":[\"a\",\"b\"],\"score\":12.75,\"active\":true}\n", i, i)
	}
	path := writeSegFile(t, sb.String())

	cfg := DefaultConfig()
	cfg.JSONLMaxMemory = 10 * 1024 * 1024 // ~11.5MB input → ≥2 segments

	p, _ := New()
	defer p.Close()

	var count int
	var lastLine int
	var idSum int64
	if err := p.StreamJSONLFileSegmented(path, func(lineNum int, item *IterableValue) error {
		count++
		lastLine = lineNum
		idSum += int64(item.GetInt("id"))
		return nil
	}, cfg); err != nil {
		t.Fatalf("err = %v", err)
	}
	if count != 100000 || lastLine != 100000 {
		t.Errorf("count=%d lastLine=%d, want 100000/100000", count, lastLine)
	}
	if want := int64(100000) * 100001 / 2; idSum != want {
		t.Errorf("idSum=%d, want %d", idSum, want)
	}
}

func TestPackageLevel_StreamJSONLFileSegmented(t *testing.T) {
	path := writeSegFile(t, `{"i":1}`+"\n"+`{"i":2}`+"\n")

	var n int
	if err := StreamJSONLFileSegmented(path, func(_ int, _ *IterableValue) error { n++; return nil }); err != nil {
		t.Fatalf("err = %v", err)
	}
	if n != 2 {
		t.Errorf("delivered %d, want 2", n)
	}
}

// TestProcessor_StreamJSONLFileSegmented_MaxJSONSizeNotAppliedToWholeFile pins that the segmented
// engine does NOT inherit the document APIs' whole-file MaxJSONSize gate: a file larger
// than MaxJSONSize (but within the streaming budgets) must stream — the input bound
// is the per-segment JSONLMaxMemory budget, not the document cap.
func TestProcessor_StreamJSONLFileSegmented_MaxJSONSizeNotAppliedToWholeFile(t *testing.T) {
	var sb strings.Builder
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&sb, "{\"i\":%d}\n", i)
	}
	path := writeSegFile(t, sb.String()) // ~200 bytes

	p, _ := New()
	defer p.Close()

	// (a) small-file delegate path with MaxJSONSize far below the file size.
	delegCfg := DefaultConfig()
	delegCfg.MaxJSONSize = 100 // document cap: 100B < file ~200B
	delegCfg.JSONLMaxMemory = 1024
	var nA int
	if err := p.StreamJSONLFileSegmented(path, func(_ int, _ *IterableValue) error { nA++; return nil }, delegCfg); err != nil {
		t.Fatalf("delegate path: %v", err)
	}
	if nA != 20 {
		t.Errorf("delegate path delivered %d, want 20", nA)
	}

	// (b) multi-segment path under the same tiny document cap.
	segCfg := DefaultConfig()
	segCfg.MaxJSONSize = 100
	segCfg.JSONLMaxMemory = 80 // forces segmentation
	var nB int
	if err := p.StreamJSONLFileSegmented(path, func(_ int, _ *IterableValue) error { nB++; return nil }, segCfg); err != nil {
		t.Fatalf("segmented path: %v", err)
	}
	if nB != 20 {
		t.Errorf("segmented path delivered %d, want 20", nB)
	}

	// Contrast: the DOCUMENT file entry still applies the whole-file cap
	// (both file-stream entries skip it — pinned so the divergence stays
	// visible and intentional).
	if _, err := p.LoadFromFile(path, delegCfg); !errors.Is(err, ErrSizeLimit) {
		t.Errorf("LoadFromFile err = %v, want ErrSizeLimit under MaxJSONSize=100", err)
	}

	// The serial file-stream entry skips the cap the same way as segmented.
	var nC int
	if err := p.StreamJSONLFile(path, func(_ int, _ *IterableValue) error { nC++; return nil }, delegCfg); err != nil {
		t.Fatalf("StreamJSONLFile: %v", err)
	}
	if nC != 20 {
		t.Errorf("StreamJSONLFile delivered %d, want 20", nC)
	}
}

// TestProcessor_StreamJSONLFileSegmented_SegmentBudgetRespected pins the per-segment memory
// invariant with a walk long enough to expose segment sizing drift: with a tiny budget every
// segment must stay within it, so a many-line file processes to completion (a mis-sized segment —
// e.g. lengths confused with absolute ends — trips the core's ErrSizeLimit or truncates a line
// well before the file ends).
func TestProcessor_StreamJSONLFileSegmented_SegmentBudgetRespected(t *testing.T) {
	var sb strings.Builder
	for i := 1; i <= 300; i++ {
		fmt.Fprintf(&sb, "{\"i\":%d,\"pad\":\"%06d\"}\n", i, i)
	}
	path := writeSegFile(t, sb.String())

	cfg := DefaultConfig()
	cfg.JSONLMaxMemory = 120 // ~22 bytes/line → per-line segments, 300 of them

	p, _ := New()
	defer p.Close()

	var count, lastLine int
	if err := p.StreamJSONLFileSegmented(path, func(lineNum int, item *IterableValue) error {
		count++
		lastLine = lineNum
		if got := item.GetInt("i"); got != lineNum {
			t.Errorf("line %d carries i=%d (misalignment)", lineNum, got)
		}
		return nil
	}, cfg); err != nil {
		t.Fatalf("err = %v", err)
	}
	if count != 300 || lastLine != 300 {
		t.Errorf("count=%d lastLine=%d, want 300/300", count, lastLine)
	}
}

// TestProcessor_StreamJSONLParallelFileSegmented_SmallFileDelegates pins the parallel variant's
// delegate path: identical delivery and line numbers to StreamJSONLParallel on a small file.
// TestProcessor_StreamJSONLParallelFileSegmented_Contracts folds the four small
// single-behavior parallel-segmented pins (small-file delegate, skipped-line continuity,
// pre-cancelled context, package-level mirror) into one table; BreakAndError and
// ConcurrentBreak stay separate functions (multi-phase bodies).
func TestProcessor_StreamJSONLParallelFileSegmented_Contracts(t *testing.T) {
	tests := []struct {
		name      string
		content   string
		workers   int
		useTiny   bool // pass tinySegCfg (segmented path); false = no cfg (default → delegate path)
		mutateCfg func(*Config)
		cancelCtx bool        // pre-cancel the context before the call
		packageFn bool        // exercise the package-level wrapper instead of the processor method
		wantLines []int       // sorted delivered line numbers (nil = not checked)
		wantI     map[int]int // delivered line → {"i"} (nil = not checked)
		wantErr   error
	}{
		{
			name:      "smallFileStreamsAllLines",
			content:   segILines(3),
			workers:   2,
			wantLines: []int{1, 2, 3},
		},
		{
			// Skipped lines 2/4 are counted, never delivered — continuity across segments.
			name:      "lineContinuityCountsSkippedLines",
			content:   `{"i":1}` + "\n" + "\n" + `{"i":2}` + "\n" + "# c\n" + `{"i":3}` + "\n",
			workers:   3,
			useTiny:   true,
			mutateCfg: func(c *Config) { c.JSONLSkipComments = true },
			wantI:     map[int]int{1: 1, 3: 2, 5: 3},
		},
		{
			name:      "preCancelledContextSurfacesCancel",
			content:   segILines(30),
			workers:   2,
			useTiny:   true,
			cancelCtx: true,
			wantErr:   context.Canceled,
		},
		{
			name:      "packageMirrorDeliversAllLines",
			content:   segILines(2),
			workers:   2,
			packageFn: true,
			wantLines: []int{1, 2},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeSegFile(t, tt.content)

			cfg := tinySegCfg()
			if tt.mutateCfg != nil {
				tt.mutateCfg(&cfg)
			}

			p, _ := New()
			defer p.Close()

			var mu sync.Mutex
			var lines []int
			got := make(map[int]int)
			var n int64
			callback := func(lineNum int, item *IterableValue) error {
				atomic.AddInt64(&n, 1)
				mu.Lock()
				lines = append(lines, lineNum)
				got[lineNum] = item.GetInt("i")
				mu.Unlock()
				return nil
			}

			ctx := context.Background()
			if tt.cancelCtx {
				cctx, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cctx
			}

			var err error
			switch {
			case tt.packageFn:
				err = StreamJSONLParallelFileSegmented(ctx, path, tt.workers, callback)
			case tt.useTiny:
				err = p.StreamJSONLParallelFileSegmented(ctx, path, tt.workers, callback, cfg)
			default:
				err = p.StreamJSONLParallelFileSegmented(ctx, path, tt.workers, callback)
			}

			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if tt.wantLines != nil {
				sort.Ints(lines)
				if fmt.Sprint(lines) != fmt.Sprint(tt.wantLines) {
					t.Errorf("lines = %v, want %v", lines, tt.wantLines)
				}
			}
			if tt.wantI != nil {
				if len(got) != len(tt.wantI) {
					t.Fatalf("delivered %d lines (%v), want %d", len(got), got, len(tt.wantI))
				}
				for line, wantVal := range tt.wantI {
					if gotVal, ok := got[line]; !ok || gotVal != wantVal {
						t.Errorf("line %d: got %d/%v, want %d", line, gotVal, ok, wantVal)
					}
				}
			}
			if atomic.LoadInt64(&n) == 0 && tt.wantErr == nil {
				t.Error("callback never invoked")
			}
		})
	}
}

// TestProcessor_StreamJSONLParallelFileSegmented_BreakAndError pin Break's
// whole-stream stop and verbatim callback-error propagation.
func TestProcessor_StreamJSONLParallelFileSegmented_BreakAndError(t *testing.T) {
	var sb strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&sb, "{\"i\":%d}\n", i)
	}
	path := writeSegFile(t, sb.String())
	p, _ := New()
	defer p.Close()

	var count int64
	if err := p.StreamJSONLParallelFileSegmented(context.Background(), path, 2, func(_ int, item *IterableValue) error {
		atomic.AddInt64(&count, 1)
		if item.GetInt("i") == 2 {
			return item.Break()
		}
		return nil
	}, tinySegCfg()); err != nil {
		t.Fatalf("Break: err = %v, want nil", err)
	}
	if c := atomic.LoadInt64(&count); c >= 30 {
		t.Errorf("Break: delivered %d lines, want early stop", c)
	}

	boom := errors.New("boom")
	count = 0
	err := p.StreamJSONLParallelFileSegmented(context.Background(), path, 2, func(lineNum int, _ *IterableValue) error {
		atomic.AddInt64(&count, 1)
		if lineNum == 2 {
			return boom
		}
		return nil
	}, tinySegCfg())
	if !errors.Is(err, boom) {
		t.Errorf("error propagation: err = %v, want boom verbatim", err)
	}
}

// TestProcessor_StreamJSONLParallelFileSegmented_ConcurrentBreak exercises the Break-capture flag
// under concurrent Breaks (every line breaks, 4 workers) and pins the behavior: nil error, early
// stop, repeatable. The flag's atomicity is required by the memory model (workers write it
// with no ordering edge); note the race detector's power here is probabilistic — a negative
// control with a plain bool printed zero warnings in one run, so this test pins behavior
// and best-effort race coverage, not proof.
func TestProcessor_StreamJSONLParallelFileSegmented_ConcurrentBreak(t *testing.T) {
	var sb strings.Builder
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&sb, "{\"i\":%d}\n", i)
	}
	path := writeSegFile(t, sb.String())

	p, _ := New()
	defer p.Close()

	var count int64
	for range 5 {
		atomic.StoreInt64(&count, 0)
		err := p.StreamJSONLParallelFileSegmented(context.Background(), path, 4, func(_ int, item *IterableValue) error {
			atomic.AddInt64(&count, 1)
			return item.Break() // every line breaks
		}, tinySegCfg())
		if err != nil {
			t.Fatalf("round: err = %v, want nil (Break stops with nil)", err)
		}
		if c := atomic.LoadInt64(&count); c >= 40 {
			t.Errorf("delivered %d lines, want early stop", c)
		}
	}
}

// TestAlignSegmentEnd drives the segmented-engine cut aligner directly (white box; it
// is a package-level func over an *os.File): the multi-iteration path when one line
// outgrows the scratch window, the EOF path for a tail without a final newline, and
// the non-EOF ReadAt error propagation.
func TestAlignSegmentEnd(t *testing.T) {
	writeTemp := func(t *testing.T, content string) *os.File {
		t.Helper()
		path := filepath.Join(t.TempDir(), "seg.jsonl")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() }) // best-effort cleanup
		return f
	}

	t.Run("lineLongerThanScratch", func(t *testing.T) {
		// A long first line (way past any sane scratch) followed by a short second:
		// the aligner must walk past the scratch window and cut at the second line end.
		content := strings.Repeat("x", 4096) + "\n" + "short\n"
		f := writeTemp(t, content)
		got, err := alignSegmentEnd(f, 2048, int64(len(content)), make([]byte, 256))
		if err != nil {
			t.Fatalf("alignSegmentEnd: %v", err)
		}
		if want := int64(len(`` + strings.Repeat("x", 4096) + "\n")); got != want {
			t.Errorf("cut = %d, want %d (just past the long line)", got, want)
		}
	})

	t.Run("tailWithoutFinalNewlineExtendsToEOF", func(t *testing.T) {
		content := "line1\npartial tail"
		f := writeTemp(t, content)
		got, err := alignSegmentEnd(f, 7, int64(len(content)), make([]byte, 256))
		if err != nil {
			t.Fatalf("alignSegmentEnd: %v", err)
		}
		if got != int64(len(content)) {
			t.Errorf("cut = %d, want %d (EOF)", got, len(content))
		}
	})

	t.Run("readErrorPropagates", func(t *testing.T) {
		content := "line1\nline2\n"
		f := writeTemp(t, content)
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := alignSegmentEnd(f, 1, int64(len(content)), make([]byte, 256)); err == nil {
			t.Fatal("alignSegmentEnd over a closed file must propagate the ReadAt error")
		}
	})
}

// ============================================================================
// fast-line PARITY TESTS — PreserveNumbers fast paths
// The fast parser (FastLineParser in preserving mode) and the map/slice
// shortcut in decodePreservingTypedBytes must produce exactly what the
// historical stdlib pipelines produce. Each test builds the reference output
// through the RAW stdlib pipeline (not the production helpers, which now take
// the fast path themselves) so the comparison stays honest.
// ============================================================================

// sp001StdlibPreserveDecode is the pre-fast-line decodeToAnyBytes preserve body:
// stdlib UseNumber decode + trailing-content rejection + stdlib→Number walk.
func sp001StdlibPreserveDecode(t *testing.T, line []byte) (any, error) {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.UseNumber()
	var result any
	if err := decodeSingleValue(decoder, &result); err != nil {
		return nil, err
	}
	return decoderPreserve.convertStdJSONNumbers(result), nil
}

// TestPreserveJSONLParity pins decodeLine's preserve fast path against
// the raw stdlib pipeline: identical VALUES on every accepted line, identical
// ERROR (errors.Is-able family) on every bail, for literals the float64 mode
// treats differently (1e999, huge integers) and the documented bail shapes.
func TestPreserveJSONLParity(t *testing.T) {
	lines := []string{
		`{"id":1,"name":"user-1","tags":["a","b"],"score":12.75,"active":true}`,
		`{"a":1,"a":2}`,                 // duplicate keys: last wins, both paths
		`{"big":1e999,"n":-0,"f":1.10}`, // range-overflow literal: UseNumber keeps it verbatim
		`{"i":9223372036854775807,"neg":-9223372036854775808}`,
		`{"huge":123456789012345678901234567890}`,
		`[1,2,3]`, `[]`, `{}`, `"plain"`, `null`, `true`, `-0`, `12.75`,
		`{"deep":{"deep":{"deep":{"deep":[1,{"x":"y"}]}}}}`,
		`{"esc":"a\"b\\c\u0041\ud83d\ude00"}`,
		// Bail shapes: both paths must agree on the verdict (error or value).
		`{"trailing":1} junk`, `not json`, `{`, `[1,]`, `01`, `1.`, `-`,
		"", `  `, `"unterminated`, `"\uZZZZ"`, "+1",
	}
	for _, s := range lines {
		fast, fastErr := newJSONLDecoder(true).decodeLine([]byte(s))
		want, wantErr := sp001StdlibPreserveDecode(t, []byte(s))
		if (fastErr == nil) != (wantErr == nil) {
			t.Fatalf("verdict divergence for %q: fast err=%v, stdlib err=%v", s, fastErr, wantErr)
		}
		if fastErr != nil {
			// Both must reject; the family must agree (invalid-JSON class).
			if !strings.Contains(fastErr.Error(), wantErr.Error()) && !strings.Contains(wantErr.Error(), fastErr.Error()) {
				t.Fatalf("error text divergence for %q: fast %q vs stdlib %q", s, fastErr, wantErr)
			}
			continue
		}
		if !reflect.DeepEqual(fast, want) {
			t.Fatalf("value divergence for %q:\n fast   %#v\n stdlib %#v", s, fast, want)
		}
		// The production pipeline must hand out root Number leaves (not
		// json.Number), preserving the literal byte-for-byte.
		if s == `{"big":1e999,"n":-0,"f":1.10}` {
			m, ok := fast.(map[string]any)
			if !ok {
				t.Fatalf("expected object, got %T", fast)
			}
			for k, wantLit := range map[string]string{"big": "1e999", "n": "-0", "f": "1.10"} {
				num, ok := m[k].(Number)
				if !ok {
					t.Fatalf("leaf %q is %T, want Number", k, m[k])
				}
				if string(num) != wantLit {
					t.Fatalf("literal drift for %q: got %q, want %q", k, string(num), wantLit)
				}
			}
		}
	}
}

// TestPreserveDocDecodeParity pins the whole-document fast path of
// decodeToAnyBytes against the raw stdlib pipeline, including a document
// deeper than the parser's 500-level bail cap (stdlib decides, as before).
func TestPreserveDocDecodeParity(t *testing.T) {
	docs := []string{
		`{"id":1,"tags":["a","b"],"score":12.75,"active":true}`,
		`[1,2,3]`, `12.75`, `"s"`, `true`, `null`, `-0`, `1e999`,
		`{"dup":1,"dup":2}`,
		`{"a":1} trailing`,
		``, `  `,
		`{bad`,
	}
	for _, s := range docs {
		fast, fastErr := decoderPreserve.decodeToAnyBytes([]byte(s))
		want, wantErr := sp001StdlibPreserveDecode(t, []byte(s))
		if (fastErr == nil) != (wantErr == nil) {
			t.Fatalf("verdict divergence for %q: fast err=%v, stdlib err=%v", s, fastErr, wantErr)
		}
		if fastErr != nil {
			continue
		}
		if !reflect.DeepEqual(fast, want) {
			t.Fatalf("value divergence for %q:\n fast   %#v\n stdlib %#v", s, fast, want)
		}
	}

	// Beyond the 500-level parser cap: the fast parser must bail and the
	// stdlib path must still decode the document (documented depth behaviors
	// unchanged). Build depth 600 programmatically.
	var sb strings.Builder
	for i := 0; i < 600; i++ {
		sb.WriteByte('[')
	}
	sb.WriteByte('1')
	for i := 0; i < 600; i++ {
		sb.WriteByte(']')
	}
	deep := sb.String()
	got, err := decoderPreserve.decodeToAnyBytes([]byte(deep))
	if err != nil {
		t.Fatalf("deep document must still decode via stdlib fallback: %v", err)
	}
	if _, ok := got.([]any); !ok {
		t.Fatalf("deep document decoded to %T", got)
	}
}

// TestPreserveTypedShortcutParity pins decodePreservingTypedBytes'
// map/slice shortcut against the historical encode→preservingUnmarshal round
// trip: identical trees for map/slice targets, byte-identical errors for
// shape mismatches, and intact behavior for struct targets (shortcut must not
// fire there).
func TestPreserveTypedShortcutParity(t *testing.T) {
	line := []byte(`{"id":7,"name":"user-7","tags":["a","b"],"score":12.75,"big":123456789012345678901234567890}`)

	var viaShortcut map[string]any
	if err := decodePreservingTypedBytes(line, &viaShortcut, false); err != nil {
		t.Fatalf("map target: %v", err)
	}

	// Reference: decode to any (raw stdlib reference), then encode + the
	// preservingUnmarshal branches the historical path used.
	ref, err := sp001StdlibPreserveDecode(t, line)
	if err != nil {
		t.Fatalf("reference decode: %v", err)
	}
	cfg := DefaultConfig()
	cfg.PreserveNumbers = true
	enc := newCustomEncoder(cfg)
	encoded, err := enc.encode(ref)
	if err != nil {
		t.Fatalf("reference encode: %v", err)
	}
	var viaRoundTrip map[string]any
	if err := preservingUnmarshal(stringToBytes(encoded), &viaRoundTrip, true, false); err != nil {
		t.Fatalf("reference unmarshal: %v", err)
	}
	if !reflect.DeepEqual(viaShortcut, viaRoundTrip) {
		t.Fatalf("map shortcut diverges:\n shortcut   %#v\n round-trip %#v", viaShortcut, viaRoundTrip)
	}

	// Slice target through the shortcut.
	var sliceViaShortcut []any
	if err := decodePreservingTypedBytes([]byte(`[1,2.5,"x",true,null]`), &sliceViaShortcut, false); err != nil {
		t.Fatalf("slice target: %v", err)
	}
	if len(sliceViaShortcut) != 5 {
		t.Fatalf("slice target: got %d elements", len(sliceViaShortcut))
	}

	// Shape mismatch (string for a map target): the historical path's exact
	// error must survive.
	var mismatch map[string]any
	err = decodePreservingTypedBytes([]byte(`"just a string"`), &mismatch, false)
	if err == nil {
		t.Fatal("shape mismatch must error")
	}
	wantSubstr := "cannot unmarshal"
	if !strings.Contains(err.Error(), wantSubstr) {
		t.Fatalf("shape mismatch error text drift: %q", err)
	}

	// Struct targets keep the full path (shortcut must not fire).
	type row struct {
		ID    int     `json:"id"`
		Score float64 `json:"score"`
	}
	var r row
	if err := decodePreservingTypedBytes(line, &r, false); err != nil {
		t.Fatalf("struct target: %v", err)
	}
	if r.ID != 7 || r.Score != 12.75 {
		t.Fatalf("struct target decoded wrong: %+v", r)
	}

	// DisallowUnknown is meaningless for map targets (unknown keys ARE the
	// data): the shortcut must not change that.
	var strict map[string]any
	if err := decodePreservingTypedBytes(line, &strict, true); err != nil {
		t.Fatalf("strict map target: %v", err)
	}
}

// TestJSONLWriter_HTMLFixupSingleWrite pins the Write-path HTML repair: with EscapeHTML the
// fast encoder emits the raw bytes and flags a fixup, which Write must apply before the
// single newline-terminated Write call.
func TestJSONLWriter_HTMLFixupSingleWrite(t *testing.T) {
	var buf bytes.Buffer
	w := NewJSONLWriter(&buf, Config{EscapeHTML: true})
	if err := w.Write(map[string]any{"tag": "<b>&"}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	out := buf.String()
	if !strings.HasSuffix(out, "\n") {
		t.Errorf("line must end with a newline: %q", out)
	}
	if !strings.Contains(out, `\u003c`) || !strings.Contains(out, `\u0026`) {
		t.Errorf("HTML fixup not applied: %q", out)
	}
	if strings.Contains(out, "<b>") {
		t.Errorf("raw HTML leaked into escaped output: %q", out)
	}
}

// TestSegmentedFileEngineLifecycleArms pins the segmented file engines' lifecycle arms:
// a callback panic is netted into an error (never escapes), a closed processor rejects at
// beginGovernedOp, and item.Break() stops the parallel engine cleanly mid-stream.
func TestSegmentedFileEngineLifecycleArms(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "events.jsonl")
	var sb strings.Builder
	for i := 0; i < 6000; i++ {
		fmt.Fprintf(&sb, `{"id":%d,"payload":"value-%d"}`+"\n", i, i)
	}
	if err := os.WriteFile(file, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.JSONLMaxMemory = 64 * 1024 // force the segmented path (~800KB file walks many segments)

	t.Run("CallbackPanicNetted", func(t *testing.T) {
		p, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		err = p.StreamJSONLFileSegmented(file, func(lineNum int, item *IterableValue) error {
			panic("segmented boom")
		})
		if err == nil {
			t.Fatal("callback panic must surface as an error")
		}
		if s := SafeError(err); strings.Contains(s, "boom") {
			t.Errorf("SafeError must render statically for callback panics, got %q", s)
		}
	})

	t.Run("ClosedProcessorRejected", func(t *testing.T) {
		p, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		p.Close()
		err = p.StreamJSONLFileSegmented(file, func(lineNum int, item *IterableValue) error { return nil })
		if !errors.Is(err, ErrProcessorClosed) {
			t.Fatalf("closed processor err = %v, want ErrProcessorClosed", err)
		}
	})

	t.Run("ParallelBreakStopsCleanly", func(t *testing.T) {
		p, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		seen := 0
		err = p.StreamJSONLParallelFileSegmented(ctx, file, 4, func(lineNum int, item *IterableValue) error {
			seen++
			if lineNum == 500 {
				return item.Break()
			}
			return nil
		})
		if err != nil {
			t.Fatalf("break must stop cleanly, got: %v", err)
		}
		if seen >= 6000 {
			t.Errorf("break did not stop the stream early: visited %d lines", seen)
		}
	})
}

// TestStreamJSONL_FailingReaderErrorPassthrough pins wrapJSONLScannerError's pass-through
// arm: a reader I/O failure (anything but bufio.ErrTooLong, which has its own ErrSizeLimit
// classification) must reach the caller UNCHANGED — no re-wrapping that would break
// errors.Is classification of the underlying failure.
func TestStreamJSONL_FailingReaderErrorPassthrough(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	boom := errors.New("disk exploded")
	err = p.StreamJSONL(errReader{boom}, func(_ int, _ *IterableValue) error { return nil })
	if !errors.Is(err, boom) {
		t.Fatalf("StreamJSONL reader failure = %v, want the underlying error unchanged", err)
	}
	if errors.Is(err, ErrSizeLimit) {
		t.Errorf("I/O failure misclassified as ErrSizeLimit: %v", err)
	}
}
