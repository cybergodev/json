package json

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// ============================================================================
// FILE OPERATIONS TESTS
// Tests for file.go: LoadFromFile, SaveToFile, MarshalToFile,
// UnmarshalFromFile, NDJSONProcessor
// ============================================================================

// TestLoadFromFile tests the LoadFromFile method
func TestLoadFromFile(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("ValidFile", func(t *testing.T) {
		tempDir := t.TempDir()
		filePath := filepath.Join(tempDir, "test.json")
		testData := `{"name":"test","value":123}`

		err := os.WriteFile(filePath, []byte(testData), 0644)
		if err != nil {
			t.Fatalf("Failed to write test file: %v", err)
		}

		loaded, err := processor.LoadFromFile(filePath)
		if err != nil {
			t.Errorf("LoadFromFile failed: %v", err)
		}
		if loaded != testData {
			t.Errorf("Loaded data = %q, want %q", loaded, testData)
		}
	})

	t.Run("NonExistentFile", func(t *testing.T) {
		_, err := processor.LoadFromFile("/non/existent/file.json")
		if err == nil {
			t.Error("Expected error for non-existent file")
		}
	})

	t.Run("EmptyFilePath", func(t *testing.T) {
		_, err := processor.LoadFromFile("")
		if err == nil {
			t.Error("Expected error for empty file path")
		}
	})
}

// TestSaveToFile tests the SaveToFile method
func TestSaveToFile(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("SaveAndLoad", func(t *testing.T) {
		tempDir := t.TempDir()
		filePath := filepath.Join(tempDir, "save_test.json")
		testData := map[string]interface{}{"name": "test", "value": 123}

		cfg := DefaultConfig()
		cfg.Pretty = false
		err := processor.SaveToFile(filePath, testData, cfg)
		if err != nil {
			t.Errorf("SaveToFile failed: %v", err)
		}

		loaded, err := processor.LoadFromFile(filePath)
		if err != nil {
			t.Errorf("LoadFromFile failed: %v", err)
		}

		var parsed map[string]interface{}
		if err := json.Unmarshal([]byte(loaded), &parsed); err != nil {
			t.Errorf("Failed to parse loaded data: %v", err)
		}

		if parsed["name"] != "test" {
			t.Errorf("name = %v, want test", parsed["name"])
		}
	})

	t.Run("PrettyPrint", func(t *testing.T) {
		tempDir := t.TempDir()
		filePath := filepath.Join(tempDir, "pretty_test.json")
		testData := map[string]interface{}{"name": "test", "nested": map[string]interface{}{"key": "value"}}

		cfg := DefaultConfig()
		cfg.Pretty = true
		err := processor.SaveToFile(filePath, testData, cfg)
		if err != nil {
			t.Errorf("SaveToFile with pretty failed: %v", err)
		}

		content, err := os.ReadFile(filePath)
		if err != nil {
			t.Errorf("Failed to read file: %v", err)
		}

		if !strings.Contains(string(content), "\n") {
			t.Error("Expected pretty-printed JSON with newlines")
		}
	})

	t.Run("CreateDirectory", func(t *testing.T) {
		tempDir := t.TempDir()
		filePath := filepath.Join(tempDir, "subdir", "nested", "test.json")
		testData := map[string]interface{}{"created": true}

		cfg := DefaultConfig()
		cfg.Pretty = false
		err := processor.SaveToFile(filePath, testData, cfg)
		if err != nil {
			t.Errorf("SaveToFile with directory creation failed: %v", err)
		}

		if _, err := os.Stat(filePath); os.IsNotExist(err) {
			t.Error("File was not created")
		}
	})

	t.Run("SaveStringData", func(t *testing.T) {
		tempDir := t.TempDir()
		filePath := filepath.Join(tempDir, "string_test.json")
		testData := `{"already":"json"}`

		cfg := DefaultConfig()
		cfg.Pretty = false
		err := processor.SaveToFile(filePath, testData, cfg)
		if err != nil {
			t.Errorf("SaveToFile with string data failed: %v", err)
		}
	})
}

// TestLoadFromReader tests the LoadFromReader method
func TestLoadFromReader(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("ValidReader", func(t *testing.T) {
		testData := `{"name":"reader_test"}`
		reader := strings.NewReader(testData)

		loaded, err := processor.LoadFromReader(reader)
		if err != nil {
			t.Errorf("LoadFromReader failed: %v", err)
		}
		if loaded != testData {
			t.Errorf("Loaded data = %q, want %q", loaded, testData)
		}
	})
}

// TestSaveToWriter tests the SaveToWriter method
func TestSaveToWriter(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("SaveToWriter", func(t *testing.T) {
		testData := map[string]interface{}{"writer": "test"}
		var buf bytes.Buffer

		cfg := DefaultConfig()
		cfg.Pretty = false
		err := processor.SaveToWriter(&buf, testData, cfg)
		if err != nil {
			t.Errorf("SaveToWriter failed: %v", err)
		}

		if buf.Len() == 0 {
			t.Error("Expected non-empty buffer")
		}
	})

	t.Run("SaveToWriterPretty", func(t *testing.T) {
		testData := map[string]interface{}{"pretty": true}
		var buf bytes.Buffer

		cfg := DefaultConfig()
		cfg.Pretty = true
		err := processor.SaveToWriter(&buf, testData, cfg)
		if err != nil {
			t.Errorf("SaveToWriter with pretty failed: %v", err)
		}

		if !strings.Contains(buf.String(), "\n") {
			t.Error("Expected pretty-printed JSON")
		}
	})
}

// TestSEC003_LoadFromReaderSaveToWriterPanicNet pins the method-form recover nets on
// LoadFromReader / SaveToWriter (file.go): a panic escaping the caller's io.Reader /
// io.Writer surfaces as an errInternalPanic error — never crashes the caller. The
// package-level wrappers and NDJSONProcessor.ProcessReader are netted separately
// (TestSEC003_ReadPathPanicNet family); this covers the method forms.
func TestSEC003_LoadFromReaderSaveToWriterPanicNet(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer processor.Close()

	t.Run("LoadFromReader", func(t *testing.T) {
		loaded, err := processor.LoadFromReader(panicOnReadReader{})
		if loaded != "" {
			t.Fatalf("LoadFromReader: expected empty result on panic, got %q", loaded)
		}
		assertPanicNetError(t, "LoadFromReader", err)
	})

	t.Run("SaveToWriter", func(t *testing.T) {
		err := processor.SaveToWriter(panicOnWriteWriter{}, map[string]any{"a": 1})
		assertPanicNetError(t, "SaveToWriter", err)
	})
}

// TestMarshalToFile tests the MarshalToFile method
func TestMarshalToFile(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("MarshalAndUnmarshal", func(t *testing.T) {
		tempDir := t.TempDir()
		filePath := filepath.Join(tempDir, "marshal_test.json")

		type TestStruct struct {
			Name  string `json:"name"`
			Value int    `json:"value"`
		}

		testData := TestStruct{Name: "marshal_test", Value: 42}

		cfg := DefaultConfig()
		cfg.Pretty = false
		err := processor.MarshalToFile(filePath, testData, cfg)
		if err != nil {
			t.Errorf("MarshalToFile failed: %v", err)
		}

		var loaded TestStruct
		err = processor.UnmarshalFromFile(filePath, &loaded)
		if err != nil {
			t.Errorf("UnmarshalFromFile failed: %v", err)
		}

		if loaded.Name != testData.Name || loaded.Value != testData.Value {
			t.Errorf("Loaded = %+v, want %+v", loaded, testData)
		}
	})

	t.Run("MarshalPretty", func(t *testing.T) {
		tempDir := t.TempDir()
		filePath := filepath.Join(tempDir, "marshal_pretty.json")

		testData := map[string]interface{}{"pretty": true}

		cfg := DefaultConfig()
		cfg.Pretty = true
		err := processor.MarshalToFile(filePath, testData, cfg)
		if err != nil {
			t.Errorf("MarshalToFile with pretty failed: %v", err)
		}

		content, err := os.ReadFile(filePath)
		if err != nil {
			t.Errorf("Failed to read file: %v", err)
		}

		if !strings.Contains(string(content), "\n") {
			t.Error("Expected pretty-printed JSON")
		}
	})
}

// TestPackageFileAPI pins the package-level (global-processor) entry points
// LoadFromReader / SaveToWriter / MarshalToFile — the method-level variants
// above do not exercise the api.go delegation wrappers.
func TestPackageFileAPI(t *testing.T) {
	t.Run("LoadFromReader", func(t *testing.T) {
		loaded, err := LoadFromReader(strings.NewReader(`{"key":"value"}`))
		if err != nil {
			t.Fatalf("LoadFromReader failed: %v", err)
		}
		if !strings.Contains(loaded, `"key":"value"`) {
			t.Errorf("LoadFromReader = %q, want it to contain key/value", loaded)
		}
	})

	t.Run("SaveToWriter", func(t *testing.T) {
		var buf bytes.Buffer
		if err := SaveToWriter(&buf, map[string]interface{}{"key": "value"}, DefaultConfig()); err != nil {
			t.Fatalf("SaveToWriter failed: %v", err)
		}
		if !strings.Contains(buf.String(), `"key":"value"`) {
			t.Errorf("SaveToWriter wrote %q, want it to contain key/value", buf.String())
		}
	})

	t.Run("MarshalToFile", func(t *testing.T) {
		filePath := filepath.Join(t.TempDir(), "marshal_pkg.json")
		if err := MarshalToFile(filePath, map[string]interface{}{"key": "value"}); err != nil {
			t.Fatalf("MarshalToFile failed: %v", err)
		}
		loaded, err := LoadFromFile(filePath)
		if err != nil {
			t.Fatalf("LoadFromFile failed: %v", err)
		}
		if !strings.Contains(loaded, `"key":"value"`) {
			t.Errorf("LoadFromFile = %q, want it to contain key/value", loaded)
		}
	})
}

// TestDefaultConfigLargeFile tests that DefaultConfig has proper large file settings.
// config-default guard; see also TestConfigValidation in core_test.go
func TestDefaultConfigLargeFile(t *testing.T) {
	config := DefaultConfig()

	if config.ChunkSize <= 0 {
		t.Error("ChunkSize should be positive")
	}
	if config.MaxMemory <= 0 {
		t.Error("MaxMemory should be positive")
	}
	if config.BufferSize <= 0 {
		t.Error("BufferSize should be positive")
	}
}

// ============================================================================
// NDJSON PROCESSOR TESTS
// ============================================================================

// TestNDJSONProcessor tests the NDJSONProcessor
func TestNDJSONProcessor(t *testing.T) {
	t.Run("ProcessFile", func(t *testing.T) {
		tempDir := t.TempDir()
		filePath := filepath.Join(tempDir, "test.ndjson")

		// Create NDJSON file
		content := `{"id":1,"name":"first"}
{"id":2,"name":"second"}
{"id":3,"name":"third"}
`
		if err := os.WriteFile(filePath, []byte(content), 0644); err != nil {
			t.Fatalf("Failed to write test file: %v", err)
		}

		np := NewNDJSONProcessor()

		lines := 0
		err := np.ProcessFile(filePath, func(lineNum int, obj map[string]interface{}) error {
			lines++
			return nil
		})

		if err != nil {
			t.Errorf("ProcessFile failed: %v", err)
		}
		if lines != 3 {
			t.Errorf("Processed %d lines, want 3", lines)
		}
	})

	t.Run("ProcessReader", func(t *testing.T) {
		content := `{"id":1}
{"id":2}
`
		reader := strings.NewReader(content)

		np := NewNDJSONProcessor()

		lines := 0
		err := np.ProcessReader(reader, func(lineNum int, obj map[string]interface{}) error {
			lines++
			return nil
		})

		if err != nil {
			t.Errorf("ProcessReader failed: %v", err)
		}
		if lines != 2 {
			t.Errorf("Processed %d lines, want 2", lines)
		}
	})

	t.Run("SkipInvalidLines", func(t *testing.T) {
		content := `{"id":1}
invalid json
{"id":2}
`
		reader := strings.NewReader(content)

		cfg := DefaultConfig()
		cfg.JSONLContinueOnErr = true
		np := NewNDJSONProcessor(cfg)

		lines := 0
		err := np.ProcessReader(reader, func(lineNum int, obj map[string]interface{}) error {
			lines++
			return nil
		})

		if err != nil {
			t.Errorf("ProcessReader failed: %v", err)
		}
		// Should only process valid lines
		if lines != 2 {
			t.Errorf("Processed %d lines, want 2 (skipping invalid)", lines)
		}
	})

	t.Run("SkipEmptyLines", func(t *testing.T) {
		content := `{"id":1}

{"id":2}
`
		reader := strings.NewReader(content)

		np := NewNDJSONProcessor()

		lines := 0
		err := np.ProcessReader(reader, func(lineNum int, obj map[string]interface{}) error {
			lines++
			return nil
		})

		if err != nil {
			t.Errorf("ProcessReader failed: %v", err)
		}
		if lines != 2 {
			t.Errorf("Processed %d lines, want 2 (skipping empty)", lines)
		}
	})
}

// ============================================================================
// FOREACHFILE TESTS
// Tests for file.go: ForeachFile, ForeachFileWithPath, ForeachFileChunked
// ============================================================================

func TestForeachFile(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("BasicIteration", func(t *testing.T) {
		tempDir := t.TempDir()
		filePath := filepath.Join(tempDir, "test.json")
		testData := `[{"id":1,"name":"Alice"},{"id":2,"name":"Bob"},{"id":3,"name":"Charlie"}]`

		err := os.WriteFile(filePath, []byte(testData), 0644)
		if err != nil {
			t.Fatalf("Failed to write test file: %v", err)
		}

		var ids []int
		var names []string
		err = processor.ForeachFile(filePath, func(key any, item *IterableValue) error {
			ids = append(ids, item.GetInt("id"))
			names = append(names, item.GetString("name"))
			return nil
		})

		if err != nil {
			t.Errorf("ForeachFile failed: %v", err)
		}
		if len(ids) != 3 {
			t.Errorf("Expected 3 items, got %d", len(ids))
		}
		if names[0] != "Alice" {
			t.Errorf("Expected first name 'Alice', got '%s'", names[0])
		}
	})

	t.Run("BreakIteration", func(t *testing.T) {
		tempDir := t.TempDir()
		filePath := filepath.Join(tempDir, "test.json")
		testData := `[{"id":1},{"id":2},{"id":3},{"id":4},{"id":5}]`

		err := os.WriteFile(filePath, []byte(testData), 0644)
		if err != nil {
			t.Fatalf("Failed to write test file: %v", err)
		}

		count := 0
		err = processor.ForeachFile(filePath, func(key any, item *IterableValue) error {
			count++
			if item.GetInt("id") == 2 {
				return item.Break()
			}
			return nil
		})

		if err != nil {
			t.Errorf("ForeachFile failed: %v", err)
		}
		if count != 2 {
			t.Errorf("Expected 2 iterations (break at id=2), got %d", count)
		}
	})

	t.Run("ObjectIteration", func(t *testing.T) {
		tempDir := t.TempDir()
		filePath := filepath.Join(tempDir, "test.json")
		testData := `{"users":{"alice":{"age":30},"bob":{"age":25}}}`

		err := os.WriteFile(filePath, []byte(testData), 0644)
		if err != nil {
			t.Fatalf("Failed to write test file: %v", err)
		}

		var keys []string
		var ages []int
		err = processor.ForeachFileWithPath(filePath, "users", func(key any, item *IterableValue) error {
			keys = append(keys, key.(string))
			ages = append(ages, item.GetInt("age"))
			return nil
		})

		if err != nil {
			t.Errorf("ForeachFileWithPath failed: %v", err)
		}
		if len(keys) != 2 {
			t.Errorf("Expected 2 items, got %d", len(keys))
		}
	})
}

func TestForeachFileChunked(t *testing.T) {
	processor, _ := New()
	defer processor.Close()

	t.Run("BasicChunked", func(t *testing.T) {
		tempDir := t.TempDir()
		filePath := filepath.Join(tempDir, "test.json")

		// Create array with 10 items
		testData := `[`
		for i := 1; i <= 10; i++ {
			if i > 1 {
				testData += ","
			}
			testData += fmt.Sprintf(`{"id":%d}`, i)
		}
		testData += `]`

		err := os.WriteFile(filePath, []byte(testData), 0644)
		if err != nil {
			t.Fatalf("Failed to write test file: %v", err)
		}

		batches := 0
		totalItems := 0
		err = processor.ForeachFileChunked(filePath, 3, func(chunk []*IterableValue) error {
			batches++
			totalItems += len(chunk)
			return nil
		})

		if err != nil {
			t.Errorf("ForeachFileChunked failed: %v", err)
		}
		// 10 items with chunk size 3 = 4 batches (3, 3, 3, 1)
		if batches != 4 {
			t.Errorf("Expected 4 batches, got %d", batches)
		}
		if totalItems != 10 {
			t.Errorf("Expected 10 total items, got %d", totalItems)
		}
	})

	// The chunk pre-allocation is capped at the array length: chunkSize is a raw caller
	// argument with no Validate clamp, so an unbounded make would allocate O(chunkSize)
	// memory up front (1<<30 pointers → 8GB) before iterating a 10-element file.
	t.Run("HugeChunkSizeCappedAtArrayLength", func(t *testing.T) {
		tempDir := t.TempDir()
		filePath := filepath.Join(tempDir, "test.json")

		err := os.WriteFile(filePath, []byte(`[1,2,3,4,5,6,7,8,9,10]`), 0644)
		if err != nil {
			t.Fatalf("Failed to write test file: %v", err)
		}

		batches := 0
		totalItems := 0
		err = processor.ForeachFileChunked(filePath, 1<<30, func(chunk []*IterableValue) error {
			batches++
			totalItems += len(chunk)
			return nil
		})
		if err != nil {
			t.Errorf("ForeachFileChunked failed: %v", err)
		}
		if batches != 1 {
			t.Errorf("Expected 1 batch (chunk larger than the array), got %d", batches)
		}
		if totalItems != 10 {
			t.Errorf("Expected 10 total items, got %d", totalItems)
		}
	})

	// Renamed from "BreakInChunk": a plain error from the callback PROPAGATES
	// (it does not break silently) — ForeachFileChunked returns it verbatim.
	t.Run("CallbackErrorPropagates", func(t *testing.T) {
		tempDir := t.TempDir()
		filePath := filepath.Join(tempDir, "test.json")
		testData := `[{"id":1},{"id":2},{"id":3},{"id":4},{"id":5}]`

		err := os.WriteFile(filePath, []byte(testData), 0644)
		if err != nil {
			t.Fatalf("Failed to write test file: %v", err)
		}

		batches := 0
		err = processor.ForeachFileChunked(filePath, 2, func(chunk []*IterableValue) error {
			batches++
			if batches == 2 {
				return errOperationFailed // use any non-break error to stop
			}
			return nil
		})

		if err == nil {
			t.Error("Expected error from callback")
		}
		if batches != 2 {
			t.Errorf("Expected 2 batches before error, got %d", batches)
		}
	})

	// item.Break() in a chunked callback stops iteration WITHOUT an error.
	t.Run("BreakInChunk", func(t *testing.T) {
		tempDir := t.TempDir()
		filePath := filepath.Join(tempDir, "test.json")
		testData := `[{"id":1},{"id":2},{"id":3},{"id":4},{"id":5}]`

		err := os.WriteFile(filePath, []byte(testData), 0644)
		if err != nil {
			t.Fatalf("Failed to write test file: %v", err)
		}

		seen := 0
		err = processor.ForeachFileChunked(filePath, 2, func(chunk []*IterableValue) error {
			seen += len(chunk)
			for _, item := range chunk {
				if item.GetInt("id") == 2 {
					return item.Break()
				}
			}
			return nil
		})

		if err != nil {
			t.Errorf("item.Break() must stop chunked iteration without error, got: %v", err)
		}
		// Chunk 1 carries ids 1,2 — Break fires there; chunks 3-5 never run.
		if seen != 2 {
			t.Errorf("Expected 2 items seen before break, got %d", seen)
		}
	})

	// Non-array root must be rejected (folded from TestForeachFileChunked_NonArray).
	t.Run("NonArrayRoot", func(t *testing.T) {
		dir := t.TempDir()
		path := dir + "/obj.json"
		if err := os.WriteFile(path, []byte(`{"key": "value"}`), 0o644); err != nil {
			t.Fatalf("WriteFile error: %v", err)
		}

		if err := processor.ForeachFileChunked(path, 10, func(chunk []*IterableValue) error {
			return nil
		}); err == nil {
			t.Error("expected error for non-array root in ForeachFileChunked")
		}
	})

	// chunkSize <= 0 falls back to the default
	// (folded from TestForeachFileChunked_DefaultChunkSize).
	t.Run("DefaultChunkSize", func(t *testing.T) {
		dir := t.TempDir()
		path := dir + "/arr.json"
		items := make([]string, 150)
		for i := range items {
			items[i] = fmt.Sprintf(`{"id": %d}`, i)
		}
		content := "[" + strings.Join(items, ",") + "]"
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile error: %v", err)
		}

		var totalItems int
		err := processor.ForeachFileChunked(path, 0, func(chunk []*IterableValue) error {
			totalItems += len(chunk)
			return nil
		})
		if err != nil {
			t.Fatalf("ForeachFileChunked error: %v", err)
		}
		if totalItems != 150 {
			t.Errorf("totalItems = %d, want 150", totalItems)
		}
	})
}

// ============================================================================
// Additional file coverage tests
// ============================================================================

// TestForeachFileNested tests the ForeachFileNested processor method
func TestForeachFileNested(t *testing.T) {
	p, _ := New()
	defer p.Close()

	dir := t.TempDir()
	path := dir + "/nested.json"
	content := `{"users": [{"name": "Alice", "age": 30}, {"name": "Bob", "age": 25}]}`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("WriteFile error: %v", err)
	}

	var count int
	err := p.ForeachFileNested(path, func(key any, item *IterableValue) error {
		count++
		return nil
	})
	if err != nil {
		t.Fatalf("ForeachFileNested error: %v", err)
	}
	if count == 0 {
		t.Error("ForeachFileNested should iterate at least once")
	}
}

// TestPackageLevel_SaveToFile tests the package-level SaveToFile wrapper
func TestPackageLevel_SaveToFile(t *testing.T) {
	tempDir := t.TempDir()

	t.Run("DefaultConfig", func(t *testing.T) {
		filePath := filepath.Join(tempDir, "pkg_default.json")
		if err := SaveToFile(filePath, map[string]any{"name": "test", "value": 123}); err != nil {
			t.Fatalf("SaveToFile failed: %v", err)
		}
		content, err := os.ReadFile(filePath)
		if err != nil {
			t.Fatalf("reading saved file: %v", err)
		}
		var back map[string]any
		if err := json.Unmarshal(content, &back); err != nil {
			t.Fatalf("saved content is not valid JSON: %v (content=%s)", err, content)
		}
		if back["name"] != "test" || back["value"] != float64(123) {
			t.Errorf("round-trip mismatch: got %v, want name=test value=123", back)
		}
	})

	t.Run("PrettyConfig", func(t *testing.T) {
		filePath := filepath.Join(tempDir, "pkg_pretty.json")
		if err := SaveToFile(filePath, map[string]any{"name": "test"}, PrettyConfig()); err != nil {
			t.Fatalf("SaveToFile with PrettyConfig failed: %v", err)
		}
		content, err := os.ReadFile(filePath)
		if err != nil {
			t.Fatalf("reading saved file: %v", err)
		}
		if !strings.Contains(string(content), "\n") {
			t.Errorf("PrettyConfig output should be multi-line, got %q", content)
		}
	})

	t.Run("WriteError", func(t *testing.T) {
		// Saving onto a directory path must surface the write error, not panic.
		if err := SaveToFile(tempDir, map[string]any{"a": 1}); err == nil {
			t.Error("SaveToFile to a directory path should fail")
		}
	})
}

// TestForeachFilePackageFunctions covers the package-level ForeachFile family
// wrappers in file.go (previously 0% coverage): happy path per function plus
// error propagation from a nonexistent file.
func TestForeachFilePackageFunctions(t *testing.T) {
	dir := t.TempDir()
	arrPath := filepath.Join(dir, "arr.json")
	if err := os.WriteFile(arrPath, []byte(`[{"n":1},{"n":2},{"n":3}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing.json")

	t.Run("ForeachFile", func(t *testing.T) {
		count := 0
		if err := ForeachFile(arrPath, func(key any, item *IterableValue) error {
			count++
			return nil
		}); err != nil {
			t.Fatalf("ForeachFile failed: %v", err)
		}
		if count != 3 {
			t.Errorf("ForeachFile iterated %d items, want 3", count)
		}
		if err := ForeachFile(missing, func(key any, item *IterableValue) error { return nil }); err == nil {
			t.Error("ForeachFile on missing file should fail")
		}
	})

	t.Run("ForeachFileWithPath", func(t *testing.T) {
		objPath := filepath.Join(dir, "obj.json")
		if err := os.WriteFile(objPath, []byte(`{"users":[{"n":"a"}]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		count := 0
		if err := ForeachFileWithPath(objPath, "users", func(key any, item *IterableValue) error {
			count++
			return nil
		}); err != nil {
			t.Fatalf("ForeachFileWithPath failed: %v", err)
		}
		if count != 1 {
			t.Errorf("ForeachFileWithPath iterated %d items, want 1", count)
		}
	})

	t.Run("ForeachFileChunked", func(t *testing.T) {
		chunks := 0
		items := 0
		if err := ForeachFileChunked(arrPath, 2, func(chunk []*IterableValue) error {
			chunks++
			items += len(chunk)
			return nil
		}); err != nil {
			t.Fatalf("ForeachFileChunked failed: %v", err)
		}
		if chunks != 2 || items != 3 {
			t.Errorf("ForeachFileChunked got %d chunks / %d items, want 2/3", chunks, items)
		}
	})

	t.Run("ForeachFileNested", func(t *testing.T) {
		count := 0
		if err := ForeachFileNested(arrPath, func(key any, item *IterableValue) error {
			count++
			return nil
		}); err != nil {
			t.Fatalf("ForeachFileNested failed: %v", err)
		}
		if count == 0 {
			t.Error("ForeachFileNested should iterate at least once")
		}
	})
}

// ============================================================================
// PATH-VALIDATION TABLES (FIX-001 gap fill: validateWindowsPath branches,
// validatePathFileSize, validateFilePathForWrite)
// ============================================================================

// TestFilePath_PlatformRejections drives the platform validator through the public Load/Save API.
// Validation runs before any disk access, so reserved device names, alternate data streams, UNC
// paths, and traversal never touch the filesystem. On Windows the validateWindowsPath branches
// are exercised for real; on other platforms the traversal/basic checks still reject the same
// inputs, so the table is portable.
func TestFilePath_PlatformRejections(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	// Universal rows: rejected by the platform-independent checks
	// (traversal pattern, null byte, empty) on every GOOS.
	universal := []struct {
		name string
		path string
	}{
		{"parent traversal", `..\..\evil.json`},
		{"parent traversal slash", "../../evil.json"},
		{"null byte", "good\x00.json"},
		{"empty", ""},
	}
	for _, tc := range universal {
		t.Run("load/"+tc.name, func(t *testing.T) {
			if _, err := p.LoadFromFile(tc.path); err == nil {
				t.Errorf("LoadFromFile(%q) must be rejected", tc.path)
			}
		})
		t.Run("save/"+tc.name, func(t *testing.T) {
			if err := p.SaveToFile(tc.path, map[string]any{"k": 1}); err == nil {
				t.Errorf("SaveToFile(%q) must be rejected", tc.path)
			}
		})
	}

	// Windows-only rows: validateWindowsPath runs only on windows; on other
	// platforms these are legal filenames and the validator accepts them.
	if runtime.GOOS != goosWindows {
		t.Skip("reserved-name/ADS/UNC validation is Windows-specific")
	}
	windowsOnly := []struct {
		name string
		path string
	}{
		{"reserved CON", "CON.json"},
		{"reserved lowercase con", "con"},
		{"reserved NUL", "NUL.txt"},
		{"reserved COM range", "COM10.bin"},
		{"reserved LPT range", "LPT11.log"},
		{"ADS single", "file.txt:stream"},
		{"ADS drive double colon", `C:\dir\file.txt:s`},
		{"colon at position 0", ":stream"},
		{"non-drive letter before colon", `1:\x.json`},
		{"UNC backslash", `\\srv\share\f.json`},
		{"UNC slash", "//srv/share/f.json"},
	}
	for _, tc := range windowsOnly {
		t.Run("load/"+tc.name, func(t *testing.T) {
			if _, err := p.LoadFromFile(tc.path); err == nil {
				t.Errorf("LoadFromFile(%q) must be rejected", tc.path)
			}
		})
		t.Run("save/"+tc.name, func(t *testing.T) {
			if err := p.SaveToFile(tc.path, map[string]any{"k": 1}); err == nil {
				t.Errorf("SaveToFile(%q) must be rejected", tc.path)
			}
		})
	}

	// Allowed-but-nonexistent: a drive-relative path passes the Windows validator (colon
	// at position 1 is a drive letter, not an ADS) and then fails downstream with a plain file
	// error, not a security rejection.
	t.Run("load/driveRelativePassesValidation", func(t *testing.T) {
		if err := p.validateFilePath(`C:definitely-missing-file.json`); err != nil {
			t.Errorf("drive-relative path must pass validateFilePath: %v", err)
		}
	})
}

// TestFilePath_SizeLimit pins validatePathFileSize through LoadFromFile:
// oversize files are rejected with ErrSizeLimit, at-limit files load fine,
// and the symlink leaf falls back to Stat (skipped where symlink creation
// is not permitted).
func TestFilePath_SizeLimit(t *testing.T) {
	dir := t.TempDir()

	t.Run("oversizeRejected", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxJSONSize = 64
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()

		big := filepath.Join(dir, "big.json")
		if err := os.WriteFile(big, []byte(`"`+strings.Repeat("x", 128)+`"`), 0o644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		_, err = p.LoadFromFile(big)
		if !errors.Is(err, ErrSizeLimit) {
			t.Errorf("err = %v, want ErrSizeLimit", err)
		}
	})

	t.Run("atLimitLoads", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxJSONSize = 10 // `"xxxxxxxx"` is exactly 10 bytes
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()

		exact := filepath.Join(dir, "exact.json")
		if err := os.WriteFile(exact, []byte(`"`+strings.Repeat("x", 8)+`"`), 0o644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		got, err := p.LoadFromFile(exact)
		if err != nil {
			t.Fatalf("at-limit load failed: %v", err)
		}
		if got != `"`+strings.Repeat("x", 8)+`"` {
			t.Errorf("loaded %q, want the exact file content", got)
		}
	})

	t.Run("symlinkLeafStatFallback", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxJSONSize = 16
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()

		target := filepath.Join(dir, "target.json")
		if err := os.WriteFile(target, []byte(`"`+strings.Repeat("x", 64)+`"`), 0o644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		link := filepath.Join(dir, "link.json")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlink not permitted on this environment: %v", err)
		}
		_, err = p.LoadFromFile(link)
		if !errors.Is(err, ErrSizeLimit) {
			t.Errorf("oversize symlink target: err = %v, want ErrSizeLimit", err)
		}
	})
}

// TestFilePath_WriteValidation pins the write-side validator (validateFilePathForWrite)
// through SaveToFile: an existing DIRECTORY at the target path and a disallowed directory
// (AllowedFileDirs) are rejected before any write; SaveFileMode validation still accepts
// a normal temp dir.
func TestFilePath_WriteValidation(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	t.Run("existingDirectoryRejected", func(t *testing.T) {
		if err := p.SaveToFile(t.TempDir(), map[string]any{"k": 1}); err == nil {
			t.Error("SaveToFile onto an existing directory must fail")
		}
	})

	t.Run("allowedFileDirsRestricts", func(t *testing.T) {
		allowed := t.TempDir()
		outside := t.TempDir()
		cfg := DefaultConfig()
		cfg.AllowedFileDirs = []string{allowed}
		restricted, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer restricted.Close()

		if err := restricted.SaveToFile(filepath.Join(outside, "x.json"), map[string]any{"k": 1}); err == nil {
			t.Error("write outside AllowedFileDirs must be rejected")
		}
		if err := restricted.SaveToFile(filepath.Join(allowed, "ok.json"), map[string]any{"k": 1}); err != nil {
			t.Errorf("write inside AllowedFileDirs must succeed: %v", err)
		}
	})
}

// errWriter is an io.Writer that always fails, for pinning the write-error
// paths of the file APIs.
type errWriter struct{}

func (errWriter) Write(p []byte) (int, error) { return 0, errors.New("injected write failure") }

// TestFileOps_BoundaryBehaviors pins the boundary behaviors of the file APIs (FIX-001 gap fill).
// Each subtest documents the current contract; these are disclosed behaviors,
// not permanent guarantees.
func TestFileOps_BoundaryBehaviors(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	t.Run("LoadFromFileOnDirectoryErrors", func(t *testing.T) {
		// Validation passes (a directory is a legal path with size 0), but the read step fails
		// on every platform ("is a directory" / access denied).
		if _, err := p.LoadFromFile(t.TempDir()); err == nil {
			t.Error("LoadFromFile on a directory path must error")
		}
	})

	t.Run("LoadFromFileZeroByteFile", func(t *testing.T) {
		// A 0-byte file passes validation and reads as empty content with a nil error — parsing
		// is the caller's next step, not the loader's.
		empty := filepath.Join(t.TempDir(), "empty.json")
		if err := os.WriteFile(empty, nil, 0o644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		got, err := p.LoadFromFile(empty)
		if err != nil {
			t.Fatalf("LoadFromFile on 0-byte file: %v", err)
		}
		if got != "" {
			t.Errorf("LoadFromFile on 0-byte file = %q, want empty string", got)
		}
	})

	t.Run("ProcessFileNonexistent", func(t *testing.T) {
		np := NewNDJSONProcessor()
		missing := filepath.Join(t.TempDir(), "missing.ndjson")
		if err := np.ProcessFile(missing, func(int, map[string]interface{}) error { return nil }); err == nil {
			t.Error("ProcessFile on a nonexistent file must error")
		}
	})

	t.Run("NDJSONCallbackErrorAborts", func(t *testing.T) {
		// JSONLContinueOnErr=false (the default): a callback error aborts the stream
		// and is returned verbatim; no further lines are processed.
		cfg := DefaultConfig()
		cfg.JSONLContinueOnErr = false
		np := NewNDJSONProcessor(cfg)

		abort := errors.New("callback abort")
		lines := 0
		err := np.ProcessReader(strings.NewReader("{\"a\":1}\n{\"b\":2}\n{\"c\":3}\n"),
			func(lineNum int, obj map[string]interface{}) error {
				lines++
				if lineNum == 2 {
					return abort
				}
				return nil
			})
		if !errors.Is(err, abort) {
			t.Errorf("callback error = %v, want the injected error propagated", err)
		}
		if lines != 2 {
			t.Errorf("processed %d lines, want 2 (aborted on line 2)", lines)
		}
	})

	t.Run("SaveToWriterFailingWriter", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Pretty = false
		if err := p.SaveToWriter(errWriter{}, map[string]any{"k": 1}, cfg); err == nil {
			t.Error("SaveToWriter with a failing writer must error")
		}
	})

	t.Run("LoadFromReaderEmpty", func(t *testing.T) {
		// An exhausted reader is empty content with a nil error — the reader
		// twin of the 0-byte file case.
		got, err := p.LoadFromReader(strings.NewReader(""))
		if err != nil {
			t.Fatalf("LoadFromReader on empty reader: %v", err)
		}
		if got != "" {
			t.Errorf("LoadFromReader on empty reader = %q, want empty string", got)
		}
	})

	t.Run("ForeachFileEmptyArray", func(t *testing.T) {
		// An empty top-level array iterates zero times with a nil error.
		path := filepath.Join(t.TempDir(), "empty_arr.json")
		if err := os.WriteFile(path, []byte(`[]`), 0o644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		iterations := 0
		if err := p.ForeachFile(path, func(key any, item *IterableValue) error {
			iterations++
			return nil
		}); err != nil {
			t.Fatalf("ForeachFile on [] file: %v", err)
		}
		if iterations != 0 {
			t.Errorf("ForeachFile on [] iterated %d times, want 0", iterations)
		}
	})
}

// TestPreprocessDataForEncoding pins the Save-pipeline input normalization (file.go):
// string/[]byte JSON inputs are parsed to prevent double-encoding and invalid ones surface
// as preprocess_data errors; other types pass through untouched.
func TestPreprocessDataForEncoding(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	parsed, err := p.preprocessDataForEncoding(`{"k":"v"}`)
	if err != nil {
		t.Fatalf("string input: %v", err)
	}
	if m, ok := parsed.(map[string]any); !ok || m["k"] != "v" {
		t.Fatalf("string input not parsed: %T (%v)", parsed, parsed)
	}

	if _, err := p.preprocessDataForEncoding("{not json"); err == nil {
		t.Fatal("invalid JSON string must error")
	} else if je, ok := err.(*JsonsError); !ok || je.Op != "preprocess_data" {
		t.Fatalf("error = %v, want JsonsError{Op: preprocess_data}", err)
	}

	parsed, err = p.preprocessDataForEncoding([]byte(`[1,2]`))
	if err != nil {
		t.Fatalf("bytes input: %v", err)
	}
	if s, ok := parsed.([]any); !ok || len(s) != 2 {
		t.Fatalf("bytes input not parsed: %T (%v)", parsed, parsed)
	}

	if _, err := p.preprocessDataForEncoding([]byte("{bad")); err == nil {
		t.Fatal("invalid JSON bytes must error")
	}

	passthrough := map[string]any{"k": 1}
	got, err := p.preprocessDataForEncoding(passthrough)
	if err != nil {
		t.Fatalf("non-JSON input must pass through: %v", err)
	}
	if m, ok := got.(map[string]any); !ok || m["k"] != 1 {
		t.Fatalf("passthrough altered input: %T (%v)", got, got)
	}
}

// TestSaveToWriterStringInput is the end-to-end guard for the normalization
// above: a raw JSON string must be encoded as the document, not as a quoted
// JSON-string scalar (the double-encoding regression).
func TestSaveToWriterStringInput(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	var buf bytes.Buffer
	if err := p.SaveToWriter(&buf, `{"k":"v"}`, DefaultConfig()); err != nil {
		t.Fatalf("SaveToWriter(string) failed: %v", err)
	}
	if !strings.Contains(buf.String(), `"k":"v"`) {
		t.Fatalf("SaveToWriter(string) = %q, want the parsed document encoded", buf.String())
	}
}

// TestLoadFromFileSizeLimit pins the read-side size cap wiring: a file larger than MaxJSONSize
// must be rejected; the same file under the default limit loads fine.
func TestLoadFromFileSizeLimit(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	path := filepath.Join(t.TempDir(), "big.json")
	content := `{"k":"` + strings.Repeat("a", 2048) + `"}`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.MaxJSONSize = 1024
	if _, err := p.LoadFromFile(path, cfg); err == nil {
		t.Fatal("read above MaxJSONSize must fail")
	}

	if _, err := p.LoadFromFile(path); err != nil {
		t.Fatalf("same file under the default limit must load: %v", err)
	}
}

// ============================================================================ GAP-005 coverage
// batch: file API branches (file.go) the existing tables skip: read size limits, allowlist
// enforcement, write failure arms, and the path-validation helpers.
// ============================================================================

// TestFileOps pins the file read/write branches that need specific config
// or filesystem conditions.
func TestFileOps(t *testing.T) {

	t.Run("readerSizeLimit", func(t *testing.T) {
		// file.go readValidatedReader: same limit for LoadFromReader.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		cfg := DefaultConfig()
		cfg.MaxJSONSize = 16
		if _, err := p.LoadFromReader(strings.NewReader(`{"pad":"`+strings.Repeat("x", 256)+`"}`), cfg); err == nil {
			t.Fatal("expected size-limit error")
		}
	})

	t.Run("unmarshalFromFileMissing", func(t *testing.T) {
		// file.go UnmarshalFromFile: read failure propagates.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		missing := filepath.Join(t.TempDir(), "missing.json")
		if err := p.UnmarshalFromFile(missing, &map[string]any{}); err == nil {
			t.Fatal("expected missing-file error")
		}
	})

	t.Run("saveToFileUnencodable", func(t *testing.T) {
		// file.go writeFileJSON: encode failure for unsupported values.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		target := filepath.Join(t.TempDir(), "chan.json")
		if err := p.SaveToFile(target, make(chan int)); err == nil {
			t.Fatal("expected encode error")
		}
	})

	// The former validatePathFileSizeArms subtest was folded into
	// TestValidatePathFileSize_SymlinkModes/unreachableSymlinkTargetSkipsCheck (FIX-001):
	// its nil-FileInfo arm moved there; the size-bound case duplicated oversizedRegularFileErrors.

	t.Run("pathWithinDirArms", func(t *testing.T) {
		// file.go pathWithinDir: prefix mismatch and sibling-directory
		// (no separator) rejections.
		if pathWithinDir(filepath.Join("c", "a", "b.txt"), filepath.Join("c", "a")) != true {
			t.Fatal("nested path must be within dir")
		}
		if pathWithinDir(filepath.Join("c", "x", "b.txt"), filepath.Join("c", "a")) {
			t.Fatal("sibling path must not be within dir")
		}
	})

	t.Run("saveRelativePath", func(t *testing.T) {
		// file.go createDirectoryIfNotExists: a relative path in the working
		// directory has no directory component to create.
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		base, err := os.Getwd()
		if err != nil {
			t.Fatalf("Getwd: %v", err)
		}
		target := filepath.Join(base, "_tmp_gap_save.json")
		defer os.Remove(target)
		if err := p.SaveToFile("_tmp_gap_save.json", map[string]int{"a": 1}); err != nil {
			t.Fatalf("SaveToFile relative: %v", err)
		}
	})
}

// TestNDJSONProcessor_LineSecurityScan pins the deprecated processor's arm
// of the opt-in per-line security scan (F2).
func TestNDJSONProcessor_LineSecurityScan(t *testing.T) {
	cfg := DefaultConfig()
	cfg.JSONLLineSecurityScan = true
	np := NewNDJSONProcessor(cfg)
	err := np.ProcessReader(strings.NewReader("{\"a\":1}\n{\"x\":\"__proto__\"}\n"),
		func(_ int, _ map[string]any) error { return nil })
	if !errors.Is(err, ErrSecurityViolation) {
		t.Fatalf("err = %v, want ErrSecurityViolation", err)
	}
}

// TestValidatePathFileSize_SymlinkModes drives validatePathFileSize directly (white box):
// a symlink FileInfo whose target cannot be statted skips the size check (no error),
// one whose target IS statted adopts the target's size, and an over-max real file errors.
func TestValidatePathFileSize_SymlinkModes(t *testing.T) {
	const max = 8

	proc, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proc.Close() }()

	t.Run("unreachableSymlinkTargetSkipsCheck", func(t *testing.T) {
		// ModeSymlink FileInfo for a path that does not exist: os.Stat fails and the
		// size check is skipped rather than failing the validation.
		info := fakeFileInfo{name: "link", size: 999, mode: os.ModeSymlink}
		if err := proc.validatePathFileSize(filepath.Join(t.TempDir(), "missing"), info, max); err != nil {
			t.Fatalf("unreachable symlink target must skip the size check, got %v", err)
		}
		// Folded from TestFileOps/validatePathFileSizeArms (FIX-001): a nil FileInfo also
		// skips both arms — the only unique arm of the former subtest (its size-bound case
		// is dominated by oversizedRegularFileErrors below).
		if err := proc.validatePathFileSize(filepath.Join(t.TempDir(), "missing.json"), nil, max); err != nil {
			t.Fatalf("nil info must skip the size check, got %v", err)
		}
	})

	t.Run("reachableSymlinkTargetAdoptsTargetSize", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target.json")
		if err := os.WriteFile(target, []byte("0123456789"), 0o600); err != nil { // 10 bytes > max
			t.Fatal(err)
		}
		// On Windows the file itself statts back as a regular file, which is exactly
		// the statted-info branch we want without needing symlink privileges.
		info := fakeFileInfo{name: "link", size: 1, mode: os.ModeSymlink}
		err := proc.validatePathFileSize(target, info, max)
		if err == nil {
			t.Fatal("symlink resolving to an over-max target must error")
		}
		if !errors.Is(err, ErrSizeLimit) {
			t.Fatalf("err = %v, want ErrSizeLimit", err)
		}
	})

	t.Run("oversizedRegularFileErrors", func(t *testing.T) {
		info := fakeFileInfo{name: "big.json", size: 999, mode: 0}
		err := proc.validatePathFileSize("irrelevant", info, max)
		if !errors.Is(err, ErrSizeLimit) {
			t.Fatalf("err = %v, want ErrSizeLimit", err)
		}
	})

	t.Run("withinLimitPasses", func(t *testing.T) {
		info := fakeFileInfo{name: "ok.json", size: 4, mode: 0}
		if err := proc.validatePathFileSize("irrelevant", info, max); err != nil {
			t.Fatalf("within-limit file must pass, got %v", err)
		}
	})
}

// fakeFileInfo is a minimal os.FileInfo for white-box size-validation probes.
type fakeFileInfo struct {
	name string
	size int64
	mode os.FileMode
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return f.size }
func (f fakeFileInfo) Mode() os.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return false }
func (f fakeFileInfo) Sys() any           { return nil }

// TestUnmarshalFromFileNilTarget moved from core_test.go TestAPI_UnmarshalFromFile (FIX-001):
// the sole unique row of that test — a nil target into the package-level UnmarshalFromFile
// must error, not panic. The valid-file and missing-file rows remain pinned by TestLoadFromFile
// and the processor-level read-failure pin above.
func TestUnmarshalFromFileNilTarget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(path, []byte(`{}`), 0644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := UnmarshalFromFile(path, nil); err == nil {
		t.Error("UnmarshalFromFile with nil target should return error")
	}
}
