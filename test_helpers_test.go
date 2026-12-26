package json

import (
	stdjson "encoding/json"

	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cybergodev/json/internal"
)

// failWriter is an io.Writer for pinning write-error paths: it fails every Write,
// optionally after `after` successful writes first, and optionally reports the number of
// Write calls (successful or not) through wrote for post-hoc assertions. It replaces the
// per-file errWriter / alwaysErrWriter / failAfterNWriter / gapWriteFailsAfter variants
// (consolidation); no test asserts the injected error's text.
type failWriter struct {
	after int
	wrote *int
}

func (w *failWriter) Write(p []byte) (int, error) {
	if w.wrote != nil {
		*w.wrote++
	}
	if w.after > 0 {
		w.after--
		return len(p), nil
	}
	return 0, errors.New("injected write failure")
}

// testHelper provides utilities for testing JSON operations
type testHelper struct {
	t *testing.T
}

// newTestHelper creates a new test helper
func newTestHelper(t *testing.T) *testHelper {
	return &testHelper{t: t}
}

// AssertEqual checks if two values are equal
func (h *testHelper) AssertEqual(expected, actual any, msgAndArgs ...any) {
	h.t.Helper()
	if !reflect.DeepEqual(expected, actual) {
		msg := "Values are not equal"
		if len(msgAndArgs) > 0 {
			msg = fmt.Sprintf(msgAndArgs[0].(string), msgAndArgs[1:]...)
		}
		h.t.Errorf("%s\nExpected: %v (%T)\nActual: %v (%T)", msg, expected, expected, actual, actual)
	}
}

// AssertNoError checks that error is nil
func (h *testHelper) AssertNoError(err error, msgAndArgs ...any) {
	h.t.Helper()
	if err != nil {
		msg := "Expected no error"
		if len(msgAndArgs) > 0 {
			msg = fmt.Sprintf(msgAndArgs[0].(string), msgAndArgs[1:]...)
		}
		h.t.Errorf("%s, but got: %v", msg, err)
	}
}

// AssertError checks that error is not nil
func (h *testHelper) AssertError(err error, msgAndArgs ...any) {
	h.t.Helper()
	if err == nil {
		msg := "Expected an error"
		if len(msgAndArgs) > 0 {
			msg = fmt.Sprintf(msgAndArgs[0].(string), msgAndArgs[1:]...)
		}
		h.t.Error(msg + ", but got nil")
	}
}

// AssertNoPanic checks that function doesn't panic
func (h *testHelper) AssertNoPanic(fn func(), msgAndArgs ...any) {
	h.t.Helper()
	defer func() {
		if r := recover(); r != nil {
			msg := "Expected function not to panic"
			if len(msgAndArgs) > 0 {
				msg = fmt.Sprintf(msgAndArgs[0].(string), msgAndArgs[1:]...)
			}
			h.t.Errorf("%s, but it panicked with: %v", msg, r)
		}
	}()
	fn()
}

// AssertNotNil checks that value is not nil
func (h *testHelper) AssertNotNil(value any, msgAndArgs ...any) {
	h.t.Helper()
	if value == nil {
		msg := "Expected value to be not nil"
		if len(msgAndArgs) > 0 {
			msg = fmt.Sprintf(msgAndArgs[0].(string), msgAndArgs[1:]...)
		}
		h.t.Error(msg)
	}
}

// AssertTrue checks that condition is true
func (h *testHelper) AssertTrue(condition bool, msgAndArgs ...any) {
	h.t.Helper()
	if !condition {
		msg := "Expected condition to be true"
		if len(msgAndArgs) > 0 {
			msg = fmt.Sprintf(msgAndArgs[0].(string), msgAndArgs[1:]...)
		}
		h.t.Error(msg)
	}
}

// AssertFalse checks that condition is false
func (h *testHelper) AssertFalse(condition bool, msgAndArgs ...any) {
	h.t.Helper()
	if condition {
		msg := "Expected condition to be false"
		if len(msgAndArgs) > 0 {
			msg = fmt.Sprintf(msgAndArgs[0].(string), msgAndArgs[1:]...)
		}
		h.t.Error(msg)
	}
}

// AssertNil checks that value is nil
func (h *testHelper) AssertNil(value any, msgAndArgs ...any) {
	h.t.Helper()
	if value != nil {
		msg := "Expected value to be nil"
		if len(msgAndArgs) > 0 {
			msg = fmt.Sprintf(msgAndArgs[0].(string), msgAndArgs[1:]...)
		}
		h.t.Errorf("%s, but got: %v (%T)", msg, value, value)
	}
}

// generateComplexJSON generates a complex nested JSON structure for scenario tests.
func generateComplexJSON() string {
	return `{
		"users": [
			{
				"id": 1,
				"name": "Alice Johnson",
				"email": "alice@example.com",
				"profile": {
					"age": 28,
					"location": "New York",
					"preferences": {
						"theme": "dark",
						"notifications": true,
						"languages": ["en", "es", "fr"]
					}
				},
				"roles": ["admin", "user"],
				"metadata": {
					"created": "2023-01-15T10:30:00Z",
					"lastLogin": "2024-01-20T14:45:00Z",
					"loginCount": 156
				}
			},
			{
				"id": 2,
				"name": "Bob Smith",
				"email": "bob@example.com",
				"profile": {
					"age": 35,
					"location": "San Francisco",
					"preferences": {
						"theme": "light",
						"notifications": false,
						"languages": ["en"]
					}
				},
				"roles": ["user"],
				"metadata": {
					"created": "2023-03-22T09:15:00Z",
					"lastLogin": "2024-01-19T16:20:00Z",
					"loginCount": 89
				}
			}
		],
		"settings": {
			"appName": "TestApp",
			"version": "1.2.3",
			"features": {
				"authentication": true,
				"logging": true,
				"caching": false
			},
			"limits": {
				"maxUsers": 1000,
				"maxRequests": 10000,
				"timeout": 30.5
			}
		},
		"statistics": {
			"totalUsers": 2,
			"activeUsers": 1,
			"metrics": [
				{"name": "cpu", "value": 45.2, "unit": "%"},
				{"name": "memory", "value": 78.9, "unit": "%"},
				{"name": "disk", "value": 23.1, "unit": "%"}
			]
		}
	}`
}

// concurrencyTester helps test concurrent operations
type concurrencyTester struct {
	t           *testing.T
	concurrency int
	iterations  int
}

// newConcurrencyTester creates a new concurrency tester
func newConcurrencyTester(t *testing.T, concurrency, iterations int) *concurrencyTester {
	return &concurrencyTester{
		t:           t,
		concurrency: concurrency,
		iterations:  iterations,
	}
}

// run runs concurrent test operations
func (ct *concurrencyTester) run(operation func(workerID, iteration int) error) {
	ct.t.Helper()

	done := make(chan error, ct.concurrency)

	for i := 0; i < ct.concurrency; i++ {
		go func(workerID int) {
			for j := 0; j < ct.iterations; j++ {
				if err := operation(workerID, j); err != nil {
					done <- fmt.Errorf("worker %d, iteration %d: %w", workerID, j, err)
					return
				}
			}
			done <- nil
		}(i)
	}

	for i := 0; i < ct.concurrency; i++ {
		if err := <-done; err != nil {
			ct.t.Errorf("Concurrent operation failed: %v", err)
		}
	}
}

// ============================================================================
// Shared Test Data Generators
// ============================================================================

// genJSONArraySize generates a large JSON array wrapped in an object with n items.
// Produces: {"items": [{"id": 0}, {"id": 1}, ...]}
func genJSONArraySize(n int) string {
	var sb strings.Builder
	sb.WriteString(`{"items": [`)
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `{"id": %d}`, i)
	}
	sb.WriteString("]}")
	return sb.String()
}

// genJSONArrayRaw generates a raw JSON array with n richly-typed objects.
// Produces: [{"id":0,"name":"user0",...}, ...]
func genJSONArrayRaw(n int) string {
	var sb strings.Builder
	sb.WriteByte('[')
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `{"id":%d,"name":"user%d","email":"user%d@example.com","active":true,"score":%.2f}`,
			i, i, i, float64(i)*1.5)
	}
	sb.WriteByte(']')
	return sb.String()
}

// genJSONObject generates a flat JSON object with n keys.
// Produces: {"key0":{"value":0,...}, ...}
func genJSONObject(n int) string {
	var sb strings.Builder
	sb.WriteByte('{')
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `"key%d":{"value":%d,"label":"Label %d"}`, i, i, i)
	}
	sb.WriteByte('}')
	return sb.String()
}

// genNestedJSON generates depth-level nested JSON with a fixed key.
// Produces: {"a":{"a":...:"leaf"}}
func genNestedJSON(depth int, leaf string) string {
	var sb strings.Builder
	sb.Grow(depth*6 + len(leaf) + depth)
	for i := 0; i < depth; i++ {
		sb.WriteString(`{"a":`)
	}
	sb.WriteByte('"')
	sb.WriteString(leaf)
	sb.WriteByte('"')
	for i := 0; i < depth; i++ {
		sb.WriteByte('}')
	}
	return sb.String()
}

// genNestedJSONDynamicKeys generates depth-level nested JSON with dynamic keys.
// Produces: {"level0":{"level1":...:"value"}}
func genNestedJSONDynamicKeys(depth int) string {
	var sb strings.Builder
	for i := 0; i < depth; i++ {
		fmt.Fprintf(&sb, `{"level%d":`, i)
	}
	sb.WriteString(`"value"`)
	for i := 0; i < depth; i++ {
		sb.WriteByte('}')
	}
	return sb.String()
}

// genLargeJSONBytes generates JSON of approximately targetSize bytes.
// genLargeJSONBytes generates JSON of approximately targetSize bytes.
//
// Size is built from a modest number of ~2.6KB items (a padded string value) rather than millions
// of tiny elements, so the resulting array stays well within MaxArrayElements even
// under conservative SecurityConfig limits. This keeps the generator useful for exercising
// byte-level size handling without tripping the per-container element limit enforced
// by validateContainerCounts. A 10MB document yields ~3800 items (<5000), so it fails
// on MaxJSONSize, not MaxArrayElements — isolating the byte-size-limit behavior
// these tests target.
func genLargeJSONBytes(targetSize int) string {
	var sb strings.Builder
	sb.Grow(targetSize + 64)
	sb.WriteString(`{"data": [`)
	item := `{"value":"` + strings.Repeat("x", 2600) + `"},`
	itemLen := len(item)
	remaining := targetSize - 12
	for remaining >= itemLen {
		sb.WriteString(item)
		remaining -= itemLen
	}
	str := sb.String()
	if len(str) > 0 && str[len(str)-1] == ',' {
		str = str[:len(str)-1]
	}
	return str + `]}`
}

// genUserFragments generates comma-separated user JSON objects.
func genUserFragments(count int) string {
	users := make([]string, count)
	for i := 0; i < count; i++ {
		users[i] = fmt.Sprintf(`{"id": %d, "name": "User%d"}`, i, i)
	}
	return strings.Join(users, ",")
}

// genItemFragments generates comma-separated item JSON objects.
func genItemFragments(count int) string {
	items := make([]string, count)
	for i := 0; i < count; i++ {
		items[i] = fmt.Sprintf(`{"id": %d}`, i)
	}
	return strings.Join(items, ",")
}

// mustParseMap parses a JSON string into a map, failing the test on invalid
// input. (Moved here from hook_test.go in the retrospective.)
func mustParseMap(t *testing.T, jsonStr string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := stdjson.Unmarshal([]byte(jsonStr), &m); err != nil {
		t.Fatalf("invalid JSON %q: %v", jsonStr, err)
	}
	return m
}

// assertJSONEqual compares two JSON strings by normalizing both.
func assertJSONEqual(t *testing.T, expected, actual string) {
	t.Helper()
	var expData, actData any
	if err := stdjson.Unmarshal([]byte(expected), &expData); err != nil {
		t.Fatalf("failed to parse expected JSON %q: %v", expected, err)
	}
	if err := stdjson.Unmarshal([]byte(actual), &actData); err != nil {
		t.Fatalf("failed to parse actual JSON %q: %v", actual, err)
	}
	expBytes, _ := stdjson.Marshal(expData)
	actBytes, _ := stdjson.Marshal(actData)
	if string(expBytes) != string(actBytes) {
		t.Fatalf("JSON mismatch:\nexpected: %s\nactual:   %s", string(expBytes), string(actBytes))
	}
}

// containsConsecutiveDots moved to boundary_test.go next to its single consumer
// TestPathSecurityDetectors .

// ============================================================================
// Shared comparators, goroutine probes, and stream helpers — the single hub
// for symbols used across multiple test files (consolidation).
// ============================================================================

// equalValues is the consolidated comparator for decoded-JSON test values across this package's
// tests (it replaces the former per-file compareValues / compareResults / numericEqual trio):
// numeric leaves compare by value across all Go numeric types (int, float32/64, json.Number,
// Number — so a parsed Number("1") equals 1.0), composites compare with reflect.DeepEqual (which
// never panics on nested composites, unlike the old map branch's == on interface values),
// and every other scalar requires identical type and value.
func equalValues(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if af, ok := numericValue(a); ok {
		bf, ok2 := numericValue(b)
		return ok2 && af == bf
	}
	return reflect.DeepEqual(a, b)
}

// numericValue widens any Go numeric leaf (including the library's Number and json.Number)
// to float64; non-numeric values report false.
func numericValue(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int8:
		return float64(n), true
	case int16:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint8:
		return float64(n), true
	case uint16:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	case float32:
		return float64(n), true
	case float64:
		return n, true
	case stdjson.Number:
		f, err := n.Float64()
		return f, err == nil
	case Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// countGoroutines returns the current number of goroutines after letting in-flight
// goroutines settle (used by the lifecycle leak-hygiene and audit tests).
func countGoroutines() int {
	runtime.GC()
	time.Sleep(10 * time.Millisecond) // Allow goroutines to settle
	return runtime.NumGoroutine()
}

// smallStreamCfg builds a stream-test Config with the given MaxJSONSize.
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

// fixedKeyParser is a deterministic custom PathParser stub for api_test custom-parser
// delegation tests (its original home, audit_regression_test.go, was folded away).
type fixedKeyParser struct{}

func (f *fixedKeyParser) ParsePath(path string) ([]internal.PathSegment, error) {
	return []internal.PathSegment{{Type: internal.PropertySegment, Key: "custom"}}, nil
}
