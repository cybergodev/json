package json

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// ============================================================================
// mock types for hook testing
// ============================================================================

// mockLogger records log calls for verification.
type mockLogger struct {
	mu    sync.Mutex
	calls []mockLogEntry
}

type mockLogEntry struct {
	msg  string
	args []any
}

func (m *mockLogger) Info(msg string, args ...any) {
	m.mu.Lock()
	m.calls = append(m.calls, mockLogEntry{msg: msg, args: args})
	m.mu.Unlock()
}

func (m *mockLogger) last() (mockLogEntry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.calls) == 0 {
		return mockLogEntry{}, false
	}
	return m.calls[len(m.calls)-1], true
}

func (m *mockLogger) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

// mockRecorder records timing calls for verification.
type mockRecorder struct {
	mu      sync.Mutex
	records []mockTimingRecord
}

type mockTimingRecord struct {
	op       string
	duration time.Duration
}

func (m *mockRecorder) Record(op string, d time.Duration) {
	m.mu.Lock()
	m.records = append(m.records, mockTimingRecord{op: op, duration: d})
	m.mu.Unlock()
}

// orderRecord tracks hook execution order.
type orderRecord struct {
	name  string
	phase string // "before" or "after"
}

// ============================================================================
// TestAddHook
// ============================================================================

func TestAddHook(t *testing.T) {
	t.Run("HookFiresDuringGet", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New() error: %v", err)
		}
		defer p.Close()

		var beforeCalled bool
		var afterCalled bool

		p.AddHook(&HookFunc{
			BeforeFn: func(ctx HookContext) error {
				beforeCalled = true
				return nil
			},
			AfterFn: func(ctx HookContext, result any, err error) (any, error) {
				afterCalled = true
				return result, err
			},
		})

		// The hook must fire during a REAL Get. Direct chain-level behavior is
		// covered by TestHookChainOrdering (ordering) and
		// TestExecuteAfterStringHookResultCoercion (string coercion).
		if _, err := p.Get(`{"key":"value"}`, "key"); err != nil {
			t.Fatalf("Get error: %v", err)
		}
		if !beforeCalled {
			t.Error("Before hook did not fire during Get")
		}
		if !afterCalled {
			t.Error("After hook did not fire during Get")
		}
	})

	t.Run("NilProcessorDoesNotPanic", func(t *testing.T) {
		var p *Processor
		// Should not panic.
		p.AddHook(&HookFunc{})
	})

	t.Run("ConcurrentAddHook", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New() error: %v", err)
		}
		defer p.Close()

		const goroutines = 50
		var wg sync.WaitGroup
		wg.Add(goroutines)

		for i := 0; i < goroutines; i++ {
			go func() {
				defer wg.Done()
				p.AddHook(&HookFunc{
					BeforeFn: func(ctx HookContext) error { return nil },
					AfterFn:  func(ctx HookContext, result any, err error) (any, error) { return result, err },
				})
			}()
		}

		wg.Wait()

		if len(p.hooks) != goroutines {
			t.Errorf("expected %d hooks, got %d", goroutines, len(p.hooks))
		}
	})
}

// TestHookChainOrdering merges the former TestAddHook/MultipleHooksExecuteInOrder
// and TestHookChainExecution/ExecuteAfterReverseOrder (FIX-001 consolidation):
// with three hooks installed on one processor, a single REAL Get must run the
// Before hooks in installation order and the After hooks in reverse order.
func TestHookChainOrdering(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	defer p.Close()

	var order []orderRecord
	names := []string{"first", "second", "third"}
	for _, name := range names {
		p.AddHook(&HookFunc{
			BeforeFn: func(ctx HookContext) error {
				order = append(order, orderRecord{name, "before"})
				return nil
			},
			AfterFn: func(ctx HookContext, result any, err error) (any, error) {
				order = append(order, orderRecord{name, "after"})
				return result, err
			},
		})
	}

	if _, err := p.Get(`{"key":"value"}`, "key"); err != nil {
		t.Fatalf("Get error: %v", err)
	}

	// Before: first, second, third (in order).
	// After: third, second, first (reverse order).
	expected := []orderRecord{
		{"first", "before"},
		{"second", "before"},
		{"third", "before"},
		{"third", "after"},
		{"second", "after"},
		{"first", "after"},
	}

	if len(order) != len(expected) {
		t.Fatalf("expected %d hook calls, got %d", len(expected), len(order))
	}
	for i, exp := range expected {
		if order[i] != exp {
			t.Errorf("hook call %d: expected %v, got %v", i, exp, order[i])
		}
	}
}

// ============================================================================
// TestLoggingHook
// ============================================================================

func TestLoggingHook(t *testing.T) {
	t.Run("BeforeLogsOperationStart", func(t *testing.T) {
		logger := &mockLogger{}
		hook := LoggingHook(logger)

		ctx := HookContext{
			Operation: "get",
			Path:      "users[0].name",
			StartTime: time.Now(),
		}

		if err := hook.Before(ctx); err != nil {
			t.Errorf("Before returned unexpected error: %v", err)
		}

		if logger.count() != 1 {
			t.Fatalf("expected 1 log call, got %d", logger.count())
		}

		entry, ok := logger.last()
		if !ok {
			t.Fatal("expected a log entry")
		}
		if entry.msg != "operation starting" {
			t.Errorf("expected msg 'operation starting', got %q", entry.msg)
		}
	})

	t.Run("AfterSuccessLogsCompletion", func(t *testing.T) {
		logger := &mockLogger{}
		hook := LoggingHook(logger)

		ctx := HookContext{
			Operation: "set",
			Path:      "users[0].name",
			StartTime: time.Now(),
		}

		result, err := hook.After(ctx, "result", nil)
		if err != nil {
			t.Errorf("After returned unexpected error: %v", err)
		}
		if result != "result" {
			t.Errorf("expected result 'result', got %v", result)
		}

		// Logger should have been called from After (Before not called in this sub-test)
		if logger.count() != 1 {
			t.Fatalf("expected 1 log call, got %d", logger.count())
		}

		entry, ok := logger.last()
		if !ok {
			t.Fatal("expected a log entry")
		}
		if entry.msg != "operation completed" {
			t.Errorf("expected msg 'operation completed', got %q", entry.msg)
		}
	})

	t.Run("AfterErrorLogsError", func(t *testing.T) {
		logger := &mockLogger{}
		hook := LoggingHook(logger)

		ctx := HookContext{
			Operation: "delete",
			Path:      "users[0]",
			StartTime: time.Now(),
		}

		testErr := errors.New("path not found")
		result, err := hook.After(ctx, nil, testErr)

		if result != nil {
			t.Errorf("expected nil result, got %v", result)
		}
		if err != testErr {
			t.Errorf("expected error to be passed through, got %v", err)
		}

		entry, ok := logger.last()
		if !ok {
			t.Fatal("expected a log entry")
		}
		if entry.msg != "operation completed" {
			t.Errorf("expected msg 'operation completed', got %q", entry.msg)
		}
		// GEN-001 P1: the error is logged SANITIZED (as a string, like the
		// library's own logError redaction), not as the raw error value.
		found := false
		for i := 0; i < len(entry.args)-1; i++ {
			if entry.args[i] == "error" && entry.args[i+1] == testErr.Error() {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected 'error' key with sanitized error %q in log args", testErr.Error())
		}
	})

	t.Run("SensitivePathRedacted", func(t *testing.T) {
		// GEN-001 P1: LoggingHook must sanitize the path exactly like the
		// library's own logging — a path through a credential field must not
		// reach logs verbatim.
		logger := &mockLogger{}
		hook := LoggingHook(logger)

		ctx := HookContext{
			Operation: "get",
			Path:      "users[0].auth.token",
			StartTime: time.Now(),
		}
		if err := hook.Before(ctx); err != nil {
			t.Fatalf("Before: %v", err)
		}
		entry, ok := logger.last()
		if !ok {
			t.Fatal("expected a log entry")
		}
		for i := 0; i < len(entry.args)-1; i++ {
			if entry.args[i] == "path" {
				if entry.args[i+1] != "[REDACTED_PATH]" {
					t.Errorf("path arg = %v, want [REDACTED_PATH]", entry.args[i+1])
				}
				return
			}
		}
		t.Error("expected a 'path' key in log args")
	})
}

// ============================================================================
// TestTimingHook
// ============================================================================

func TestTimingHook(t *testing.T) {
	t.Run("BeforeReturnsNilNoBeforeFn", func(t *testing.T) {
		recorder := &mockRecorder{}
		hook := TimingHook(recorder)

		ctx := HookContext{
			Operation: "get",
			Path:      "test",
		}

		if err := hook.Before(ctx); err != nil {
			t.Errorf("Before should return nil when BeforeFn is not set, got: %v", err)
		}
	})

	t.Run("AfterRecordsDuration", func(t *testing.T) {
		recorder := &mockRecorder{}
		hook := TimingHook(recorder)

		ctx := HookContext{
			Operation: "set",
			Path:      "test",
			StartTime: time.Now().Add(-50 * time.Millisecond), // simulate 50ms elapsed
		}

		result, err := hook.After(ctx, "value", nil)
		if err != nil {
			t.Errorf("After returned unexpected error: %v", err)
		}
		if result != "value" {
			t.Errorf("expected result 'value', got %v", result)
		}

		if len(recorder.records) != 1 {
			t.Fatalf("expected 1 record, got %d", len(recorder.records))
		}

		rec := recorder.records[0]
		if rec.op != "set" {
			t.Errorf("expected op 'set', got %q", rec.op)
		}
		if rec.duration <= 0 {
			t.Errorf("expected positive duration, got %v", rec.duration)
		}
	})

	t.Run("AfterPassesErrorThrough", func(t *testing.T) {
		recorder := &mockRecorder{}
		hook := TimingHook(recorder)

		ctx := HookContext{
			Operation: "delete",
			Path:      "missing",
			StartTime: time.Now(),
		}

		testErr := errors.New("not found")
		result, err := hook.After(ctx, nil, testErr)

		if result != nil {
			t.Errorf("expected nil result, got %v", result)
		}
		if err != testErr {
			t.Errorf("expected error to pass through, got %v", err)
		}

		// Timing should still be recorded even on error.
		if len(recorder.records) != 1 {
			t.Fatalf("expected 1 record even on error, got %d", len(recorder.records))
		}
	})
}

// ============================================================================
// TestValidationHook
// ============================================================================

func TestValidationHook(t *testing.T) {
	t.Run("ValidatorAccepts_ReturnsNil", func(t *testing.T) {
		validator := func(jsonStr, path string) error {
			return nil // accepts everything
		}
		hook := ValidationHook(validator)

		ctx := HookContext{
			Operation: "set",
			JSONStr:   `{"a":1}`,
			Path:      "a",
		}

		if err := hook.Before(ctx); err != nil {
			t.Errorf("Before should return nil when validator accepts, got: %v", err)
		}
	})

	t.Run("ValidatorRejects_ReturnsError", func(t *testing.T) {
		validationErr := errors.New("JSON too large")
		validator := func(jsonStr, path string) error {
			return validationErr
		}
		hook := ValidationHook(validator)

		ctx := HookContext{
			Operation: "set",
			JSONStr:   `{"a":1}`,
			Path:      "a",
		}

		err := hook.Before(ctx)
		if err == nil {
			t.Fatal("Before should return error when validator rejects")
		}
		if err != validationErr {
			t.Errorf("expected validationErr, got: %v", err)
		}
	})

	t.Run("ValidatorReceivesCorrectArguments", func(t *testing.T) {
		var receivedJSON, receivedPath string
		validator := func(jsonStr, path string) error {
			receivedJSON = jsonStr
			receivedPath = path
			return nil
		}
		hook := ValidationHook(validator)

		ctx := HookContext{
			Operation: "get",
			JSONStr:   `{"x":42}`,
			Path:      "x",
		}

		_ = hook.Before(ctx)

		if receivedJSON != `{"x":42}` {
			t.Errorf("expected JSON %q, got %q", `{"x":42}`, receivedJSON)
		}
		if receivedPath != "x" {
			t.Errorf("expected path %q, got %q", "x", receivedPath)
		}
	})

	t.Run("AfterReturnsOriginalResultAndError", func(t *testing.T) {
		hook := ValidationHook(func(jsonStr, path string) error { return nil })

		ctx := HookContext{Operation: "set", StartTime: time.Now()}
		result, err := hook.After(ctx, "original", nil)

		if result != "original" {
			t.Errorf("expected 'original' result, got %v", result)
		}
		if err != nil {
			t.Errorf("expected nil error, got %v", err)
		}

		testErr := errors.New("some error")
		result, err = hook.After(ctx, "data", testErr)
		if result != "data" {
			t.Errorf("expected 'data' result, got %v", result)
		}
		if err != testErr {
			t.Errorf("expected error to pass through, got %v", err)
		}
	})
}

// ============================================================================
// TestErrorHook
// ============================================================================

func TestErrorHook(t *testing.T) {
	t.Run("AfterNilError_HandlerNotCalled", func(t *testing.T) {
		var handlerCalled bool
		handler := func(ctx HookContext, err error) error {
			handlerCalled = true
			return err
		}
		hook := ErrorHook(handler)

		ctx := HookContext{Operation: "get", StartTime: time.Now()}
		result, err := hook.After(ctx, "value", nil)

		if handlerCalled {
			t.Error("handler should NOT be called when err is nil")
		}
		if result != "value" {
			t.Errorf("expected 'value', got %v", result)
		}
		if err != nil {
			t.Errorf("expected nil error, got %v", err)
		}
	})

	t.Run("AfterError_HandlerCalled", func(t *testing.T) {
		var handlerCalled bool
		var receivedErr error
		handler := func(ctx HookContext, err error) error {
			handlerCalled = true
			receivedErr = err
			return err
		}
		hook := ErrorHook(handler)

		ctx := HookContext{Operation: "delete", Path: "x", StartTime: time.Now()}
		testErr := errors.New("not found")
		result, err := hook.After(ctx, nil, testErr)

		if !handlerCalled {
			t.Error("handler should be called when err is non-nil")
		}
		if receivedErr != testErr {
			t.Errorf("handler received err %v, expected %v", receivedErr, testErr)
		}
		if result != nil {
			t.Errorf("expected nil result, got %v", result)
		}
		if err != testErr {
			t.Errorf("expected error to pass through, got %v", err)
		}
	})

	t.Run("AfterError_HandlerTransformsError", func(t *testing.T) {
		transformedErr := errors.New("transformed")
		handler := func(ctx HookContext, err error) error {
			return transformedErr
		}
		hook := ErrorHook(handler)

		ctx := HookContext{Operation: "set", StartTime: time.Now()}
		originalErr := errors.New("original")
		_, err := hook.After(ctx, "result", originalErr)

		if err != transformedErr {
			t.Errorf("expected transformed error, got %v", err)
		}
	})

	t.Run("AfterError_HandlerReturnsNil_SuppressesError", func(t *testing.T) {
		handler := func(ctx HookContext, err error) error {
			return nil // suppress error
		}
		hook := ErrorHook(handler)

		ctx := HookContext{Operation: "get", StartTime: time.Now()}
		originalErr := errors.New("should be suppressed")
		result, err := hook.After(ctx, "data", originalErr)

		if result != "data" {
			t.Errorf("expected 'data' result, got %v", result)
		}
		if err != nil {
			t.Errorf("expected nil error (suppressed), got %v", err)
		}
	})
}

// ============================================================================
// TestHookChainExecution
// ============================================================================

// TestHookChainExecution pins the HookFunc nil-field contract. It is the sole
// surviving owner of that coverage: the duplicate TestHookFunc rows in
// coverage_test.go were removed in the FIX-001 consolidation. (The former
// ExecuteBeforeStopsAtFirstError / ExecuteAfterReverseOrder subtests merged
// into TestValidationHookAbortsBeforeOtherHooks and TestHookChainOrdering.)
func TestHookChainExecution(t *testing.T) {
	t.Run("HookFuncNilBeforeFnReturnsNil", func(t *testing.T) {
		h := &HookFunc{} // both BeforeFn and AfterFn are nil
		if err := h.Before(HookContext{}); err != nil {
			t.Errorf("nil BeforeFn should return nil, got %v", err)
		}
	})

	t.Run("HookFuncNilAfterFnReturnsOriginal", func(t *testing.T) {
		h := &HookFunc{}
		result, err := h.After(HookContext{}, "test", nil)
		if result != "test" {
			t.Errorf("nil AfterFn should return original result, got %v", result)
		}
		if err != nil {
			t.Errorf("nil AfterFn should return original error, got %v", err)
		}
	})
}

// ============================================================================
// TestHookIntegrationWithProcessor
// ============================================================================

func TestHookIntegrationWithProcessor(t *testing.T) {
	t.Run("MultipleHookTypesOnProcessor", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New() error: %v", err)
		}
		defer p.Close()

		logger := &mockLogger{}
		recorder := &mockRecorder{}

		p.AddHook(LoggingHook(logger))
		p.AddHook(TimingHook(recorder))
		p.AddHook(ErrorHook(func(ctx HookContext, err error) error { return err }))

		// AddHook accumulation: all three hook types are installed.
		if len(p.hooks) != 3 {
			t.Fatalf("expected 3 hooks, got %d", len(p.hooks))
		}

		// ONE real operation proves the mixed hook types actually fire on the
		// before and after paths (the former manual hookChain drive discarded
		// its results and proved nothing about the processor path).
		if _, err := p.Get(`{"test":1}`, "test"); err != nil {
			t.Fatalf("Get error: %v", err)
		}

		// LoggingHook fires on both phases: Before ("operation starting") +
		// After ("operation completed") = 2 entries.
		if got := logger.count(); got != 2 {
			t.Errorf("expected 2 log entries (before+after), got %d", got)
		}
		// TimingHook is After-only: exactly 1 record.
		if got := len(recorder.records); got != 1 {
			t.Errorf("expected 1 timing record, got %d", got)
		}
	})

	t.Run("ValidationHookAbortsBeforeOtherHooks", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New() error: %v", err)
		}
		defer p.Close()

		var secondBeforeCalled bool
		validationErr := errors.New("rejected")

		p.AddHook(ValidationHook(func(jsonStr, path string) error {
			return validationErr
		}))
		p.AddHook(&HookFunc{
			BeforeFn: func(ctx HookContext) error {
				secondBeforeCalled = true
				return nil
			},
		})

		hc := hookChain(p.hooks)
		err = hc.executeBefore(HookContext{JSONStr: `{}`, Path: "x"})
		if err != validationErr {
			t.Errorf("expected validationErr, got %v", err)
		}
		if secondBeforeCalled {
			t.Error("second hook Before should not be called after validation abort")
		}
	})
}

// mustParseMap lives in test_helpers_test.go; assertContains was removed in
// the FIX-001 consolidation (its only caller strengthened to exact-JSON
// equality in operation_test.go).

// ============================================================================
// Hook result coercion (folded from coverage_gaps_test.go in the FIX-001 consolidation)
// ============================================================================
// -----------------------------------------------------------------------------
// executeAfterString (interfaces.go)
// -----------------------------------------------------------------------------

// afterStringHook records calls and controls its After return.
type afterStringHook struct {
	returnVal any
	returnErr error
}

func (h *afterStringHook) Before(HookContext) error { return nil }

func (h *afterStringHook) After(_ HookContext, result any, err error) (any, error) {
	if h.returnErr != nil {
		return result, h.returnErr
	}
	if h.returnVal != nil {
		return h.returnVal, err
	}
	return result, err
}

// TestExecuteAfterStringHookResultCoercion covers the string-result coercion:
// a string-transforming hook applies, a non-string result keeps the original,
// and errors still propagate.
func TestExecuteAfterStringHookResultCoercion(t *testing.T) {
	ctx := HookContext{Operation: "set"}

	hc := hookChain{&afterStringHook{returnVal: "transformed"}}
	if got, err := hc.executeAfterString(ctx, "original", nil); err != nil || got != "transformed" {
		t.Errorf("string transform: got (%q, %v)", got, err)
	}

	hc = hookChain{&afterStringHook{returnVal: 123}} // non-string: no-op on result
	if got, err := hc.executeAfterString(ctx, "original", nil); err != nil || got != "original" {
		t.Errorf("non-string result: got (%q, %v), want original kept", got, err)
	}

	custom := errors.New("hook-failed")
	hc = hookChain{&afterStringHook{returnErr: custom}}
	if got, err := hc.executeAfterString(ctx, "original", nil); err == nil || !errors.Is(err, custom) || got != "original" {
		t.Errorf("error path: got (%q, %v)", got, err)
	}
}

// ============================================================================
// Boundary additions (FIX-001 round): nil-hook pin, After-panic recovery,
// op-level result transforms, and the AddHook/Get race for the -race suite.
// ============================================================================

// TestAddHookNilPin pins the CURRENT contract of p.AddHook(nil) on a live
// processor: the nil hook is stored unconditionally (processor_lifecycle.go
// has no nil guard), and the next operation surfaces the chain's recovered
// "hook panicked" error instead of crashing the process or silently skipping
// the hook. Pins current contract; a nil-argument guard is a production
// decision — if one is ever added, this test is where it shows up.
func TestAddHookNilPin(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	defer p.Close()

	p.AddHook(nil)
	p.hooksMu.Lock()
	stored := len(p.hooks)
	p.hooksMu.Unlock()
	if stored != 1 {
		t.Fatalf("AddHook(nil) stored %d hooks, want 1", stored)
	}

	// Invoking Before on a nil Hook interface panics; executeBefore recovers
	// it and returns it as the operation error.
	_, getErr := p.Get(`{"key":"value"}`, "key")
	if getErr == nil {
		t.Fatal("Get with a nil hook in the chain returned nil error; want the recovered panic")
	}
	if !strings.Contains(getErr.Error(), "hook panicked") {
		t.Errorf("Get error = %v, want it to carry the recovered hook panic", getErr)
	}
}

// TestAfterHookPanicRecovered drives a panicking After hook through a REAL
// p.Get: the chain's recover (interfaces.go executeAfter) logs the panic and
// passes the raw result through, so the operation must complete normally —
// no process crash and no fabricated error for the caller.
// NOTE: the consolidation brief anticipated the op returning an error; the
// actual executeAfter contract is recover-and-log with result/err unchanged.
// Pinned as implemented.
func TestAfterHookPanicRecovered(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	defer p.Close()

	p.AddHook(&HookFunc{
		AfterFn: func(ctx HookContext, result any, err error) (any, error) {
			panic("after-hook explosion")
		},
	})

	v, getErr := p.Get(`{"key":"value"}`, "key")
	if getErr != nil {
		t.Fatalf("Get must survive an After-hook panic, got error: %v", getErr)
	}
	if v != "value" {
		t.Errorf("Get result = %v, want the raw operation result \"value\"", v)
	}
}

// TestHookResultTransformOnOps pins the op-level hook result-transform paths
// end-to-end through REAL operations (the direct hookChain variant lives in
// TestExecuteAfterStringHookResultCoercion above):
//   - Get (any result): the After hook's transformed value is what the caller sees.
//   - Set (string result): executeAfterString uses a string transform verbatim;
//     a non-string After result is a no-op on the result (original kept).
func TestHookResultTransformOnOps(t *testing.T) {
	t.Run("GetResultTransformed", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New() error: %v", err)
		}
		defer p.Close()

		p.AddHook(&HookFunc{
			AfterFn: func(ctx HookContext, result any, err error) (any, error) {
				return "coerced:" + result.(string), err
			},
		})

		v, getErr := p.Get(`{"key":"value"}`, "key")
		if getErr != nil {
			t.Fatalf("Get error: %v", getErr)
		}
		if v != "coerced:value" {
			t.Errorf("Get result = %v, want the hook-transformed \"coerced:value\"", v)
		}
	})

	t.Run("SetStringTransformUsedVerbatim", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New() error: %v", err)
		}
		defer p.Close()

		p.AddHook(&HookFunc{
			AfterFn: func(ctx HookContext, result any, err error) (any, error) {
				return "hook-was-here", err // string: used verbatim
			},
		})

		out, setErr := p.Set(`{"key":"value"}`, "key", "other")
		if setErr != nil {
			t.Fatalf("Set error: %v", setErr)
		}
		if out != "hook-was-here" {
			t.Errorf("Set result = %q, want the hook-transformed string", out)
		}
	})

	t.Run("SetNonStringTransformKeepsOriginal", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New() error: %v", err)
		}
		defer p.Close()

		p.AddHook(&HookFunc{
			AfterFn: func(ctx HookContext, result any, err error) (any, error) {
				return 12345, err // non-string: no-op on the result
			},
		})

		out, setErr := p.Set(`{"key":"value"}`, "key", "other")
		if setErr != nil {
			t.Fatalf("Set error: %v", setErr)
		}
		// The original Set result — the re-encoded document with the new value —
		// must be kept, not the hook's non-string return.
		if out == "hook-was-here" || !strings.Contains(out, `"other"`) {
			t.Errorf("Set result = %q, want the original re-encoded document (non-string hook result ignored)", out)
		}
	})
}

// TestAddHookRaceWithOps is the -race regression for the hook-snapshot read
// path: AddHook's write side (hooksMu + hasHooks store) must serialize against
// the snapshotHooks read inside concurrent Get calls. Correctness assertions
// (every Get returns the expected value) hold under any interleaving, so the
// plain run is deterministic; the race detector is the memory-ordering oracle.
func TestAddHookRaceWithOps(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	defer p.Close()

	const (
		opWorkers    = 4
		opsPerWorker = 300
		hookAdds     = 300
	)

	var wg sync.WaitGroup
	for w := 0; w < opWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < opsPerWorker; i++ {
				v, err := p.Get(`{"key":"value"}`, "key")
				if err != nil {
					t.Errorf("Get under AddHook churn: %v", err)
					return
				}
				if v != "value" {
					t.Errorf("Get = %v, want value", v)
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < hookAdds; i++ {
			p.AddHook(&HookFunc{
				BeforeFn: func(ctx HookContext) error { return nil },
				AfterFn:  func(ctx HookContext, result any, err error) (any, error) { return result, err },
			})
		}
	}()
	wg.Wait()

	// Deterministic post-condition: the chain holds every added hook.
	p.hooksMu.Lock()
	total := len(p.hooks)
	p.hooksMu.Unlock()
	if total != hookAdds {
		t.Errorf("post-churn len(p.hooks) = %d, want %d", total, hookAdds)
	}
}
