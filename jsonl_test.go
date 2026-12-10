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
	if !config.JSONLSkipEmpty {
		t.Error("JSONLSkipEmpty should be true by default")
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
	// record, so Config.JSONLSkipEmpty has no effect (see types.go). The blank-line contract
	// is anchored on the production gate in TestSkipJSONLLineAlwaysSkipsBlanks below.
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

// TestSkipJSONLLineAlwaysSkipsBlanks anchors the production gate: blank lines are skipped
// regardless of Config.JSONLSkipEmpty (the field is deprecated — a blank line can never decode
// as a JSONL record, so the engines must never deliver one).
func TestSkipJSONLLineAlwaysSkipsBlanks(t *testing.T) {
	cfgTrue := Config{JSONLSkipEmpty: true}
	cfgFalse := Config{JSONLSkipEmpty: false}
	for _, line := range [][]byte{[]byte(""), []byte("   "), []byte("\t"), []byte(" \r\n")} {
		if !skipJSONLLine(line, &cfgTrue) || !skipJSONLLine(line, &cfgFalse) {
			t.Errorf("skipJSONLLine(%q) must always skip blank lines, both flag settings", line)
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

// TestProcessor_StreamJSONL_RejectsDeepNesting was removed in the FIX-001 consolidation:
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

	// Create input with 100 lines
	var lines []string
	for i := 0; i < 100; i++ {
		lines = append(lines, `{"id":`+string(rune('0'+i%10))+`}`)
	}
	input := strings.Join(lines, "\n")

	var count int32
	err = processor.StreamJSONLParallel(strings.NewReader(input), 4, func(lineNum int, item *IterableValue) error {
		atomic.AddInt32(&count, 1)
		return nil
	})

	if err != nil {
		t.Errorf("StreamJSONLParallel error: %v", err)
	}
	if count != 100 {
		t.Errorf("Expected 100 lines, got %d", count)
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
// — the error path was never reached) were removed in the FIX-001 consolidation: constructor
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

	output := buf.String()
	lines := strings.Count(output, "\n")
	if lines != 3 {
		t.Errorf("Expected 3 lines, got %d", lines)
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

	results, err := StreamLinesInto[Item](strings.NewReader(input), func(lineNum int, data Item) error {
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

	_, err := StreamLinesInto[Data](strings.NewReader(input), func(lineNum int, data Data) error {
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

// TestProcessor_FirstJSONL_NotFound was removed in the FIX-001 consolidation: the "FirstJSONL not
// found" row of TestPackageLevel_JSONLDelegation below covers the no-match path.

// TestProcessor_JSONLEdgeCases tests edge cases for JSONL methods. The "malformed JSON returns
// error" subtest was removed in the FIX-001 consolidation: TestProcessor_StreamJSONL_InvalidLine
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
// FIX-001: StreamJSONL security-limit coverage (processor_streamjsonl.go).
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
// Decoder streaming (folded from production_readiness_test.go in the FIX-001 consolidation)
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
// Stream size-limit boundaries (folded from coverage_gaps_test.go in the FIX-001 consolidation)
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

func smallStreamCfg(max int64) Config {
	cfg := DefaultConfig()
	cfg.MaxJSONSize = max
	return cfg
}

// collectStream drains a StreamIterator, returning the error it terminated with.
func collectStream(si *StreamIterator) error {
	for si.Next() {
	}
	return si.Err()
}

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

// TestStreamObjectIteratorEmptyInput covers the first-Token error path: an empty document
// surfaces io.EOF through Err() instead of a silent clean end.
func TestStreamObjectIteratorEmptyInput(t *testing.T) {
	soi := NewStreamObjectIterator(strings.NewReader(""))
	if soi.Next() {
		t.Fatal("Next on empty input returned true")
	}
	if soi.Err() == nil {
		t.Error("empty input must surface an error (D-002), got nil")
	}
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
		// as suspected dead code in the FIX-001 report.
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

// gapWriteFailsAfter counts writes and fails once the budget is exhausted.
type gapWriteFailsAfter struct {
	remaining int
	wrote     *int
}

func (w *gapWriteFailsAfter) Write(p []byte) (int, error) {
	*w.wrote++
	if w.remaining <= 0 {
		return 0, errors.New("gap injected write failure")
	}
	w.remaining--
	return len(p), nil
}

// TestJSONL_StreamLineArms pins StreamLinesInto / StreamLinesIntoWithProcessor
// error and tolerance branches (json.go).
func TestJSONL_StreamLineArms(t *testing.T) {
	reader := strings.NewReader("{\"a\":1}\n{\"b\":2}\n")

	t.Run("nilProcessor", func(t *testing.T) {
		// json.go StreamLinesIntoWithProcessor: nil processor guard.
		if _, err := StreamLinesIntoWithProcessor[map[string]any](nil, reader, func(int, map[string]any) error { return nil }); err == nil {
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
		if _, err := StreamLinesIntoWithProcessor[map[string]any](p, nil, func(int, map[string]any) error { return nil }); err == nil {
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
		if _, err := StreamLinesIntoWithProcessor[map[string]any](p, reader, func(int, map[string]any) error { return nil }); err == nil {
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
		results, err := StreamLinesInto[map[string]any](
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
		_, err = StreamLinesInto[map[string]any](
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
		w := NewJSONLWriter(&gapWriteFailsAfter{remaining: 0, wrote: &count})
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

	t.Run("ndjsonProcessFileArms", func(t *testing.T) {
		// file.go NDJSONProcessor.ProcessFile: nil receiver, parse errors, and callback errors
		// on a real temp file.
		var nilNP *NDJSONProcessor
		if err := nilNP.ProcessFile("", func(int, map[string]any) error { return nil }); err == nil {
			t.Fatal("expected nil-processor error")
		}

		np := NewNDJSONProcessor()
		bad := filepath.Join(t.TempDir(), "bad.jsonl")
		if err := os.WriteFile(bad, []byte("notjson\n"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if err := np.ProcessFile(bad, func(int, map[string]any) error { return nil }); err == nil {
			t.Fatal("expected parse error")
		}

		good := filepath.Join(t.TempDir(), "good.jsonl")
		if err := os.WriteFile(good, []byte("{\"a\":1}\n{\"a\":2}\n"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		boom := errors.New("gap ndjson callback")
		if err := np.ProcessFile(good, func(int, map[string]any) error { return boom }); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
		seen := 0
		if err := np.ProcessFile(good, func(int, map[string]any) error { seen++; return nil }); err != nil {
			t.Fatalf("ProcessFile good: %v", err)
		}
		if seen != 2 {
			t.Fatalf("saw %d lines, want 2", seen)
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

// TestDecodeJSONLLineBytes_PreserveParity pins byte/string decode-path parity after JSONL-001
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

// TestJSONL_LineSecurityScan pins the opt-in per-line security scan: default off, pattern/UTF-8
// rejection with line numbers when on, ContinueOnErr downgrade, SkipValidation precedence,
// pattern-config honors, per-call cfg plumbing, and engine coverage.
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
// only values <= 0 or above 1TiB are adjusted (JSONL-001 F1).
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
	var delivered int
	err := p.StreamJSONLParallel(strings.NewReader(input), 2, func(_ int, _ *IterableValue) error {
		delivered++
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
	if delivered > 3 {
		t.Errorf("delivered = %d, want <= 3", delivered)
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

// TestNDJSON_NonObjectErrorText pins the historical stdlib-derived error text: NDJSON non-object line keeps the historical stdlib-derived error text.
func TestNDJSON_NonObjectErrorText(t *testing.T) {
	p, _ := New()
	defer p.Close()
	nd := NewNDJSONProcessor(DefaultConfig())
	err := nd.ProcessReader(strings.NewReader("[1,2]\n"), func(lineNum int, obj map[string]any) error { return nil })
	if err == nil {
		t.Fatal("expected error for non-object line")
	}
	if !strings.Contains(err.Error(), "cannot unmarshal array into Go value of type map[string]interface {}") {
		t.Fatalf("error text drifted: %v", err)
	}
}
