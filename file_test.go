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
	"syscall"
	"testing"
	"time"
)

// ============================================================================
// FILE OPERATIONS TESTS
// Tests for file.go: LoadFromFile, SaveToFile, MarshalToFile,
// UnmarshalFromFile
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

	// The missing-file error shape (*JsonsError, Op load_from_file) is pinned by
	// TestAD002_P2_M6_OpenValidatedFileErrorShapes; no duplicate row here .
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
// package-level wrappers are netted separately (TestSEC003_ReadPathPanicNet family);
// this covers the method forms.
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
// config-default guard; see also TestConfiguration/TestConfigValidate_Clamps in core_test.go
func TestDefaultConfigLargeFile(t *testing.T) {
	config := DefaultConfig()

	if config.MaxMemory <= 0 {
		t.Error("MaxMemory should be positive")
	}
	if config.BufferSize <= 0 {
		t.Error("BufferSize should be positive")
	}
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

	// The chunkSize<=0 clamp contract (0/-1 accepted, positive passthrough) is pinned by
	// TestForeachFile_WrapperErrors/nonPositiveChunkSizeClamped in jsonl_test.go; the former
	// DefaultChunkSize subtest duplicated it .
}

// ============================================================================
// Additional file coverage tests
// ============================================================================

// TestForeachFileNested pins the ForeachFileNested processor method against the recursive
// visit contract: every container member in document order, object keys sorted, array
// elements by index — {"users":[Alice,Bob]} visits the users array itself, then each
// element and its scalar leaves, for exactly 7 visits.
func TestForeachFileNested(t *testing.T) {
	p, _ := New()
	defer p.Close()

	dir := t.TempDir()
	path := dir + "/nested.json"
	content := `{"users": [{"name": "Alice", "age": 30}, {"name": "Bob", "age": 25}]}`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("WriteFile error: %v", err)
	}

	var keys []string
	err := p.ForeachFileNested(path, func(key any, item *IterableValue) error {
		keys = append(keys, fmt.Sprintf("%v", key))
		return nil
	})
	if err != nil {
		t.Fatalf("ForeachFileNested error: %v", err)
	}
	want := []string{"users", "0", "age", "name", "1", "age", "name"}
	if len(keys) != len(want) {
		t.Fatalf("visits = %v (%d), want %v (%d)", keys, len(keys), want, len(want))
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("visits = %v, want %v (first divergence at %d: %q vs %q)",
				keys, want, i, keys[i], want[i])
		}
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

	// The write-error arm (save onto an existing directory) is pinned by
	// TestFilePath_WriteValidation/existingDirectoryRejected below — the package wrapper
	// delegates to the same validator, so no duplicate row here .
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
		// The missing-file error row is pinned by TestForeachFile_WrapperErrors/missingFile
		// in jsonl_test.go (dedupe).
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
		// Array root [{"n":1},{"n":2},{"n":3}]: each element visit plus its scalar
		// leaf visit — 6 visits in index order.
		var keys []string
		if err := ForeachFileNested(arrPath, func(key any, item *IterableValue) error {
			keys = append(keys, fmt.Sprintf("%v", key))
			return nil
		}); err != nil {
			t.Fatalf("ForeachFileNested failed: %v", err)
		}
		want := []string{"0", "n", "1", "n", "2", "n"}
		if len(keys) != len(want) {
			t.Fatalf("visits = %v (%d), want %v (%d)", keys, len(keys), want, len(want))
		}
		for i := range want {
			if keys[i] != want[i] {
				t.Fatalf("visits = %v, want %v (first divergence at %d: %q vs %q)",
					keys, want, i, keys[i], want[i])
			}
		}
	})
}

// ============================================================================
// PATH-VALIDATION TABLES (validateWindowsPath branches,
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
		// Win32's DOS-device matcher also accepts the Unicode superscript digits
		// ¹²³ (U+00B9/B2/B3) as device digits after COM/LPT — "COM¹.json" resolves
		// to the COM1 device at CreateFile despite failing the ASCII digit arms.
		{"reserved COM superscript", "COM¹.json"},
		{"reserved LPT superscript lowercase", "lpt².log"},
		{"reserved COM superscript first-dot stem", "COM³.json.bak"},
		{"ADS single", "file.txt:stream"},
		{"ADS drive double colon", `C:\dir\file.txt:s`},
		{"colon at position 0", ":stream"},
		{"non-drive letter before colon", `1:\x.json`},
		{"UNC backslash", `\\srv\share\f.json`},
		{"UNC slash", "//srv/share/f.json"},
		// Mixed leading separators evade the raw-form UNC prefix check ("\/" is not
		// "\\\"), but the CWD anchor folds them into canonical UNC via Abs/Clean
		// (VolumeName recognizes \\server\share) and the re-validation rejects it.
		// Pins the anchor's re-validation, not just the raw check (probe-verified
		// folding behavior on Go 1.26).
		{"UNC mixed separators", `\/server/share/f.json`},
		// Win32 trailing-trim traversal (validateWindowsPath element check): an element whose
		// trailing spaces/dots trim to ".." resolves to the parent directory at the OS layer
		// (Win32 trims the FINAL component; verified on Windows 11) while slipping past
		// containsBasicTraversalPattern, which requires a separator right after the dots.
		{"dot-dot trailing space", `dir\.. \evil.json`},
		{"dot-dot trailing space dot", `dir\.. .\evil.json`},
		{"dot-dot trailing space final leaf", `dir\.. `},
		{"dot-dot trailing space dot final leaf", `dir\.. .`},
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

	// Allowed-but-nonexistent: drive-relative and Win32-trim LEAF spellings pass the Windows
	// validator (the trailing-trim gate only rejects elements that TRIM TO "..", never a leaf
	// that merely carries trailing spaces/dots — Win32 resolves those to the same file) and
	// then fail downstream with a plain file error, not a security rejection.
	t.Run("load/driveRelativePassesValidation", func(t *testing.T) {
		if err := p.validateFilePath(`C:definitely-missing-file.json`); err != nil {
			t.Errorf("drive-relative path must pass validateFilePath: %v", err)
		}
	})
	t.Run("load/leafTrailingSpacePassesValidation", func(t *testing.T) {
		if err := p.validateFilePath(`some-dir\definitely-missing-file.json `); err != nil {
			t.Errorf("leaf with trailing spaces must pass validateFilePath: %v", err)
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

	t.Run("perCallCfgOverride", func(t *testing.T) {
		// Folded from TestLoadFromFileSizeLimit : a per-call cfg tightens the read
		// cap without baking it into the processor; the same file under the default limit loads.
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
			t.Fatal("read above the per-call MaxJSONSize must fail")
		}
		if _, err := p.LoadFromFile(path); err != nil {
			t.Fatalf("same file under the default limit must load: %v", err)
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

// TestFilePath_CreateThroughSymlinkBypass pins the AD-002 R8 fix: a create-path whose
// EXISTING prefix contains a symlink must be resolved through the nearest existing ancestor,
// not skipped as "nothing to resolve". With allowed/link → outside and a not-yet-existing
// tail (allowed/link/newdir/f.json), the former whole-path-ENOENT skip returned the lexical
// path: validation passed, the write traversed the link, and the file landed OUTSIDE the
// allowlisted tree with a nil error — the allowlist's "physical path, links cannot bridge
// out" contract was unconditionally broken for every create-under-link shape.
func TestFilePath_CreateThroughSymlinkBypass(t *testing.T) {
	root := t.TempDir()
	allowed := filepath.Join(root, "allowed")
	outside := filepath.Join(root, "outside")
	for _, d := range []string{allowed, outside} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatalf("mkdir fixture: %v", err)
		}
	}
	link := filepath.Join(allowed, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink not permitted on this environment: %v", err)
	}

	cfg := DefaultConfig()
	cfg.AllowedFileDirs = []string{allowed}
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()

	target := filepath.Join(allowed, "link", "newdir", "f.json")
	err = p.SaveToFile(target, map[string]any{"k": 1})
	if err == nil {
		t.Errorf("SaveToFile through a prefix symlink escaping the allowlist must be rejected")
	}
	// Defense in depth: the file must not have landed outside the allowed tree either way.
	if _, statErr := os.Stat(filepath.Join(outside, "newdir", "f.json")); statErr == nil {
		t.Errorf("file was created outside AllowedFileDirs via the prefix symlink")
	}
	// Control: the same create-shape WITHOUT the symlink still works (the fix must not
	// turn ordinary fresh-directory creation into a false rejection).
	plainTarget := filepath.Join(allowed, "newdir", "f.json")
	if err := p.SaveToFile(plainTarget, map[string]any{"k": 1}); err != nil {
		t.Errorf("ordinary create under the allowed root must succeed: %v", err)
	}
}

// TestFileOps_BoundaryBehaviors pins the boundary behaviors of the file APIs.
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

	t.Run("SaveToWriterFailingWriter", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Pretty = false
		if err := p.SaveToWriter(&failWriter{}, map[string]any{"k": 1}, cfg); err == nil {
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
	// TestValidatePathFileSize_SymlinkModes/unreachableSymlinkTargetSkipsCheck :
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

// TestValidatePathFileSize_SymlinkModes drives validatePathFileSize directly (white box),
// pinning its ACTUAL input contract: the only caller passes validatePathSymlinks's FileInfo,
// which is non-nil ONLY for non-symlink leaves (symlink leaves and missing paths arrive as
// nil) — so the validate-time size check never runs for reads through a leaf symlink, and the
// read-time io.LimitReader in readValidatedFileOp enforces the cap there. The former symlink
// subtests (unreachable-target skip, target-size adoption) drove os.Stat-fallback arms that no
// production caller can reach; they were removed with that dead branch in favor of
// the caller-contract invariant pinned in the first subtest.
func TestValidatePathFileSize_SymlinkModes(t *testing.T) {
	const max = 8

	proc, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proc.Close() }()

	t.Run("symlinkLeavesArriveAsNilInfo", func(t *testing.T) {
		// The invariant that makes the size gate's input shape well-defined: for an existing
		// leaf symlink and for a missing path, validatePathSymlinks returns nil FileInfo, and
		// nil info skips the validate-time size check (no error, no Stat).
		dir := t.TempDir()
		target := filepath.Join(dir, "target.json")
		if err := os.WriteFile(target, []byte("0123456789"), 0o600); err != nil { // 10 bytes > max
			t.Fatal(err)
		}
		link := filepath.Join(dir, "link.json")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		info, err := validatePathSymlinks(link)
		if err != nil {
			t.Fatalf("validatePathSymlinks(link): %v", err)
		}
		if info != nil {
			t.Fatal("validatePathSymlinks must return nil FileInfo for a leaf symlink")
		}
		// Nil info (as production supplies it for a leaf symlink) skips the check entirely.
		if err := proc.validatePathFileSize(nil, max); err != nil {
			t.Fatalf("nil info must skip the size check, got %v", err)
		}
	})

	t.Run("oversizedRegularFileErrors", func(t *testing.T) {
		info := fakeFileInfo{name: "big.json", size: 999, mode: 0}
		err := proc.validatePathFileSize(info, max)
		if !errors.Is(err, ErrSizeLimit) {
			t.Fatalf("err = %v, want ErrSizeLimit", err)
		}
	})

	t.Run("withinLimitPasses", func(t *testing.T) {
		info := fakeFileInfo{name: "ok.json", size: 4, mode: 0}
		if err := proc.validatePathFileSize(info, max); err != nil {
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

// TestUnmarshalFromFileNilTarget moved from core_test.go TestAPI_UnmarshalFromFile :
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

// TestSaveFileModeResolutionRules pins the per-call override rules of the sibling write
// options: SaveFileMode uses ZERO-INHERITS (a per-call cfg with mode 0 keeps the
// processor's baked mode), while SaveFileSync — not externally observable — uses the
// UNCONDITIONAL replace rule documented on the Config fields. POSIX-only: Windows maps
// modes to the readonly attribute, so distinct modes are indistinguishable there.
func TestSaveFileModeResolutionRules(t *testing.T) {
	if runtime.GOOS == goosWindows {
		t.Skip("file mode bits are not enforceable on Windows")
	}
	dir := t.TempDir()

	assertMode := func(t *testing.T, path string, want os.FileMode) {
		t.Helper()
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat %s: %v", path, err)
		}
		if got := fi.Mode().Perm(); got != want {
			t.Fatalf("created file mode: got %o, want %o", got, want)
		}
	}

	t.Run("per-call zero cfg inherits baked mode", func(t *testing.T) {
		p, err := New(Config{SaveFileMode: 0600})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		path := filepath.Join(dir, "inherit.json")
		if err := p.SaveToFile(path, map[string]any{"a": 1}, PrettyConfig()); err != nil {
			t.Fatalf("SaveToFile: %v", err)
		}
		assertMode(t, path, 0600)
	})

	t.Run("per-call non-zero mode replaces baked", func(t *testing.T) {
		p, err := New(Config{SaveFileMode: 0600})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		path := filepath.Join(dir, "replace.json")
		cfg := DefaultConfig()
		cfg.SaveFileMode = 0640
		if err := p.SaveToFile(path, map[string]any{"a": 1}, cfg); err != nil {
			t.Fatalf("SaveToFile: %v", err)
		}
		assertMode(t, path, 0640)
	})

	t.Run("zero baked falls back within 0644", func(t *testing.T) {
		p, err := New(DefaultConfig())
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		path := filepath.Join(dir, "fallback.json")
		if err := p.SaveToFile(path, map[string]any{"a": 1}); err != nil {
			t.Fatalf("SaveToFile: %v", err)
		}
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if got := fi.Mode().Perm(); got&^0644 != 0 {
			t.Fatalf("created file mode: got %o, want bits within 0644", got)
		}
	})
}

// ============================================================================
// Path-security unit and integration arms (file.go / file_path_security.go)
// ============================================================================

// TestPathWithinDir_Table pins the allowlist prefix match's boundary arms as pure units:
// empty dir, length gate, case sensitivity per platform, exact match, filesystem-root
// allowlist entries and the missing-separator rejection.
func TestPathWithinDir_Table(t *testing.T) {
	onWindows := runtime.GOOS == "windows"
	base := `C:\base` // case variants exercise the platform arm on Windows
	if !onWindows {
		base = "/base"
	}

	tests := []struct {
		name string
		path string
		dir  string
		want bool
	}{
		{"emptyDirFailClosed", base + "/f.json", "", false},
		{"pathShorterThanDir", base, base + "/sub", false},
		{"prefixMismatchRejected", base + "x/f.json", base, false},
		{"exactDirMatchAccepted", base, base, true},
		{"nestedInsideAccepted", base + "/sub/f.json", base, true},
		{"siblingPrefixRejected", base + "other/f.json", base, false},
		{"rootWithTrailingSepAcceptsAll", base + string(os.PathSeparator) + "sub/f.json", base + string(os.PathSeparator), true},
		{"forwardSlashContinuationAccepted", base + "/x.json", base, true},
		{"platformSeparatorAccepted", base + string(os.PathSeparator) + "x.json", base, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := pathWithinDir(tt.path, tt.dir); got != tt.want {
				t.Errorf("pathWithinDir(%q, %q) = %v, want %v", tt.path, tt.dir, got, tt.want)
			}
		})
	}
	if onWindows {
		// Windows compares case-insensitively (matching its filesystem).
		if !pathWithinDir(`c:\BASE\f.json`, `C:\base`) {
			t.Error("Windows must match case-insensitively")
		}
	}
}

// TestNormalizeAllowedDirs_Units pins the per-call allowlist normalization: empty entries
// drop, every survivor resolves to an absolute cleaned path.
func TestNormalizeAllowedDirs_Units(t *testing.T) {
	got := normalizeAllowedDirs([]string{"", "  ", "rel/dir"})
	if len(got) != 1 {
		t.Fatalf("normalizeAllowedDirs = %v, want one survivor", got)
	}
	if !filepath.IsAbs(got[0]) {
		t.Errorf("survivor %q is not absolute", got[0])
	}
	if normalizeAllowedDirs(nil) != nil && len(normalizeAllowedDirs(nil)) != 0 {
		t.Error("nil input must yield an empty result")
	}
}

// TestIsWindowsSharingViolation_Units pins the sharing-violation classifier: errnos 5
// (ACCESS_DENIED) and 32 (SHARING_VIOLATION) classify on Windows; other errnos and
// non-errno errors do not; non-Windows platforms always report false.
func TestIsWindowsSharingViolation_Units(t *testing.T) {
	onWindows := runtime.GOOS == "windows"
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"errnoAccessDenied", fmt.Errorf("wrap: %w", syscall.Errno(5)), true},
		{"errnoSharingViolation", fmt.Errorf("wrap: %w", syscall.Errno(32)), true},
		{"errnoOther", fmt.Errorf("wrap: %w", syscall.Errno(1)), false},
		{"plainError", errors.New("access is denied"), false},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if got := isWindowsSharingViolation(tt.err); got != tt.want && onWindows {
				t.Errorf("isWindowsSharingViolation = %v, want %v", got, tt.want)
			}
			if !onWindows && isWindowsSharingViolation(tt.err) {
				t.Errorf("non-Windows must report false for %v", tt.err)
			}
		})
	}
}

// TestFilePath_SecurityArms pins the fail-closed arms of the read/write pipeline that the
// happy-path tests cannot reach: unresolvable physical locations (a path under an existing
// FILE), the reader guards, the directory-as-document gates on both directions, the
// write probe over an unwritable target, and the per-call size-limit clamps.
func TestFilePath_SecurityArms(t *testing.T) {
	dir := t.TempDir()
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	// An existing FILE used as a parent directory: every pipeline stage that must resolve
	// or inspect the physical location fails closed on it. The exact failure wording is
	// platform-specific (POSIX hits the resolve stage, Windows the open stage), so these
	// pin the fail-closed contract itself.
	fileAsParent := filepath.Join(dir, "blocker.json")
	if err := os.WriteFile(fileAsParent, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	underFile := filepath.Join(fileAsParent, "child.json")

	t.Run("readUnderFileFailsClosed", func(t *testing.T) {
		if _, err := p.LoadFromFile(underFile); err == nil {
			t.Error("LoadFromFile under a file-parent must fail")
		}
	})
	t.Run("writeUnderFileFailsClosed", func(t *testing.T) {
		if err := p.SaveToFile(underFile, map[string]any{"a": 1}); err == nil {
			t.Error("SaveToFile under a file-parent must fail")
		}
	})
	t.Run("allowlistUnderFileFailsClosed", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.AllowedFileDirs = []string{dir}
		pa, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer pa.Close()
		if err := pa.SaveToFile(underFile, map[string]any{"a": 1}); err == nil {
			t.Error("allowlisted SaveToFile under a file-parent must fail")
		}
	})
	t.Run("symlinkLoopParentFailsClosed", func(t *testing.T) {
		// A self-referential parent symlink makes the parent's EvalSymlinks fail with a
		// non-NotExist error: validation must reject with the parent-resolution wording
		// instead of letting the open proceed on an unverifiable location.
		loop := filepath.Join(dir, "loop")
		if err := os.Symlink(loop, loop); err != nil {
			t.Skipf("symlink not permitted on this environment: %v", err)
		}
		_, err := p.LoadFromFile(filepath.Join(loop, "child.json"))
		if err == nil || !strings.Contains(err.Error(), "parent resolution failed") {
			t.Errorf("LoadFromFile under a symlink-loop parent err = %v, want the parent-resolution rejection", err)
		}
	})

	t.Run("nilReaderRejected", func(t *testing.T) {
		if _, err := p.LoadFromReader(nil); err == nil || !strings.Contains(err.Error(), "reader cannot be nil") {
			t.Errorf("LoadFromReader(nil) err = %v, want the nil-reader error", err)
		}
	})
	t.Run("failingReaderWrapped", func(t *testing.T) {
		_, err := p.LoadFromReader(&errReaderAt{})
		if err == nil || !strings.Contains(err.Error(), "failed to read") {
			t.Errorf("LoadFromReader(errReader) err = %v, want a read failure", err)
		}
	})
	t.Run("directoryAsDocumentRejectedOnRead", func(t *testing.T) {
		_, err := p.LoadFromFile(dir)
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("LoadFromFile(dir) err = %v, want the regular-file gate", err)
		}
	})

	t.Run("saveOverUnwritableTargetRejected", func(t *testing.T) {
		// os.WriteFile parity: an existing target the process cannot open for writing
		// must fail at the probe, not be silently replaced by the rename.
		target := filepath.Join(dir, "readonly.json")
		if err := os.WriteFile(target, []byte(`{}`), 0o444); err != nil {
			t.Fatal(err)
		}
		if err := p.SaveToFile(target, map[string]any{"a": 1}); err == nil {
			t.Error("SaveToFile over a read-only file must error")
		}
	})
	t.Run("saveOntoExistingDirectoryRejected", func(t *testing.T) {
		sub := filepath.Join(dir, "adir")
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := p.SaveToFile(sub, map[string]any{"a": 1}); err == nil {
			t.Error("SaveToFile onto an existing directory must error")
		}
	})

	t.Run("perCallSizeLimitTightensRead", func(t *testing.T) {
		path := filepath.Join(dir, "small.json")
		if err := os.WriteFile(path, []byte(`"`+strings.Repeat("x", 64)+`"`), 0o644); err != nil {
			t.Fatal(err)
		}
		tight := DefaultConfig()
		tight.MaxJSONSize = 16
		if _, err := p.LoadFromFile(path, tight); !errors.Is(err, ErrSizeLimit) {
			t.Errorf("per-call tight limit err = %v, want ErrSizeLimit", err)
		}
	})
	t.Run("perCallSizeLimitAboveCeilingClamps", func(t *testing.T) {
		// The per-call value caps at DefaultMaxJSONSize (the Validate ceiling); a small file
		// must still load — the clamp runs on the read layer exactly as on validation.
		path := filepath.Join(dir, "clamp.json")
		if err := os.WriteFile(path, []byte(`{"a":1}`), 0o644); err != nil {
			t.Fatal(err)
		}
		loose := DefaultConfig()
		loose.MaxJSONSize = int64(DefaultMaxJSONSize) + 1
		if _, err := p.LoadFromFile(path, loose); err != nil {
			t.Errorf("clamped per-call limit load err = %v, want nil", err)
		}
	})
}

// errReaderAt fails on the first read, exercising readValidatedReader's I/O-error wrap.
type errReaderAt struct{}

func (e *errReaderAt) Read([]byte) (int, error) {
	return 0, errors.New("simulated reader failure")
}

// TestAudit004_OpenLeafFileSymlinkRefused pins the Windows O_NOFOLLOW emulation
// (file_leaf_open_windows.go) directly on the leaf-open seam — no race window needed:
// openLeafFile on a PATH THAT IS a symlink must fail closed on every platform (Windows:
// the Lstat↔handle SameFile identity mismatch this fix added; POSIX: O_NOFOLLOW ELOOP),
// while the real file behind the same link opens fine. This is the exact shape a
// leaf-swap race would leave behind, deterministically.
func TestAudit004_OpenLeafFileSymlinkRefused(t *testing.T) {
	dir := t.TempDir()
	real := dir + "/real.json"
	if err := os.WriteFile(real, []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	link := dir + "/link.json"
	if err := os.Symlink(real, link); err != nil {
		// Symlink creation is privileged on some Windows configurations; the identity
		// semantics are separately verified (SameFile link-Lstat vs target-Stat = false).
		t.Skipf("symlink unavailable: %v", err)
	}

	// The real file opens and passes the identity check.
	f, err := openLeafFile(filepath.FromSlash(real))
	if err != nil {
		t.Fatalf("openLeafFile(real) = %v, want success", err)
	}
	_ = f.Close()

	// The symlink path must refuse: following it lands on a file whose identity
	// differs from what Lstat saw (Windows) / O_NOFOLLOW fails it (POSIX).
	f, err = openLeafFile(filepath.FromSlash(link))
	if err == nil {
		_ = f.Close()
		t.Fatal("openLeafFile(symlink) must fail closed")
	}
	// POSIX O_NOFOLLOW surfaces ELOOP; Windows surfaces the security error —
	// both are refusals; just require the fd not to leak a usable handle result.
	if f != nil {
		t.Error("refused open must return a nil handle")
	}
}

// TestForeachFileChunkedBreakStops pins the chunked foreach file reader's break arm:
// item.Break() from a chunk callback stops iteration cleanly with a nil error.
func TestForeachFileChunkedBreakStops(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rows.json")
	if err := os.WriteFile(path, []byte(`[{"n":1},{"n":2},{"n":3}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	seen := 0
	err = p.ForeachFileChunked(path, 2, func(chunk []*IterableValue) error {
		seen += len(chunk)
		return chunk[0].Break()
	})
	if err != nil {
		t.Fatalf("break must stop cleanly, got: %v", err)
	}
	if seen > 2 {
		t.Errorf("break did not stop after the first chunk: visited %d items", seen)
	}
}

// TestParentPin_ClassificationFailsClosed pins the TOCTOU pin's anchor classification:
// a pin captured on (or re-checked against) a symlink/junction must be rejected — os.SameFile
// alone would compare the link's own file ID against itself and pass while all I/O follows
// the attacker's target. Covers the classification helper directly and the write path's
// pre-temp + per-rename verification with a symlink-shaped parentBefore.
func TestParentPin_ClassificationFailsClosed(t *testing.T) {
	dir := t.TempDir()

	t.Run("helper classifies link-shaped anchors", func(t *testing.T) {
		realDir := filepath.Join(dir, "real")
		if err := os.Mkdir(realDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := verifyParentDirClass(mustLstat(t, realDir)); err != nil {
			t.Fatalf("real directory must pass classification: %v", err)
		}

		plainFile := filepath.Join(dir, "file.json")
		if err := os.WriteFile(plainFile, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "link")
		if err := os.Symlink(realDir, link); err != nil {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		if err := verifyParentDirClass(mustLstat(t, link)); err == nil {
			t.Fatal("symlink anchor must be rejected")
		}
		if err := verifyParentDirClass(mustLstat(t, plainFile)); err == nil {
			t.Fatal("regular-file anchor must be rejected")
		}
	})

	t.Run("atomicWriteFile rejects symlink parentBefore before any write", func(t *testing.T) {
		payloadDir := filepath.Join(dir, "payload")
		if err := os.Mkdir(payloadDir, 0o755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "swapped")
		if err := os.Symlink(payloadDir, link); err != nil {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		linkInfo := mustLstat(t, link)

		// The pin baseline IS the link: every os.SameFile re-check would pass —
		// only the classification gate can reject this shape.
		err := atomicWriteFile(filepath.Join(payloadDir, "out.json"), []byte(`{"k":1}`), 0o600, false, linkInfo)
		if err == nil {
			t.Fatal("symlink-shaped parentBefore must be rejected")
		}
		if !errors.Is(err, ErrSecurityViolation) {
			t.Fatalf("rejection must carry ErrSecurityViolation, got: %v", err)
		}
		entries, rerr := os.ReadDir(payloadDir)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if len(entries) != 0 {
			t.Fatalf("no artifact may exist before pin verification, found: %v", entries)
		}
	})

	t.Run("atomicWriteFile accepts real-dir pin and writes", func(t *testing.T) {
		outDir := filepath.Join(dir, "legit")
		if err := os.Mkdir(outDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outPath := filepath.Join(outDir, "ok.json")
		if err := atomicWriteFile(outPath, []byte(`{"k":1}`), 0o600, false, mustLstat(t, outDir)); err != nil {
			t.Fatalf("real-directory pin must pass: %v", err)
		}
		if _, err := os.Stat(outPath); err != nil {
			t.Fatalf("write did not land: %v", err)
		}
	})
}

// mustLstat returns the os.Lstat result for path or fails the test.
func mustLstat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("Lstat %s: %v", path, err)
	}
	return fi
}
