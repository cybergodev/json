package json

import (
	"fmt"
	"log/slog"
	"reflect"
	"time"

	"github.com/cybergodev/json/internal"
)

// =============================================================================
// 1. Encoder Interfaces
// =============================================================================

// CustomEncoder provides custom JSON encoding capability.
// Implement this interface to replace the default encoder entirely.
//
// Deprecated: not wired — Config.CustomEncoder is never invoked by the encoding pipeline,
// so implementations of this interface have no effect.
// The interface is retained only for v1 API compatibility.
// Implement json.Marshaler (or encoding.TextMarshaler) on your types instead.
type CustomEncoder interface {
	// Encode converts a Go value to JSON string.
	// Returns an error if value cannot be encoded.
	Encode(value any) (string, error)
}

// TypeEncoder handles encoding for specific reflect.Types.
//
// Deprecated: not wired — Config.CustomTypeEncoders is never consulted by the encoding pipeline,
// so implementations of this interface have no effect.
// The interface is retained only for v1 API compatibility.
// Implement json.Marshaler (or encoding.TextMarshaler) on your types instead.
type TypeEncoder interface {
	// Encode converts a specific type to its JSON representation.
	// Return the JSON string (including quotes for strings) or an error.
	Encode(v reflect.Value) (string, error)
}

// =============================================================================
// 2. Validator Interfaces
// =============================================================================

// Validator validates JSON input before processing.
//
// Deprecated: not wired —
// Config.CustomValidators and AddValidator are never consulted by any public operation.
// The interface is retained only for v1 API compatibility.
// Use Hook (Config.AddHook, Before) for pre-operation checks.
type Validator interface {
	// Validate checks JSON string for issues.
	// Returns nil if valid, or an error describing the problem.
	Validate(jsonStr string) error
}

// =============================================================================
// 3. Security Pattern Registration
// =============================================================================

// PatternLevel represents the severity level of a dangerous pattern.
//
// SECURITY: currently metadata only — the scanner never consults the level,
// and any registered pattern (custom or global) blocks unconditionally on a match,
// including Info and Warning.
// The two lower levels are reserved for future tiered enforcement;
// the built-in patterns carry no level and behave as PatternLevelCritical.
// See docs/SECURITY.md (Dangerous Pattern Detection).
type PatternLevel int

const (
	// PatternLevelCritical marks patterns that pose immediate security risks
	// (e.g., prototype pollution).
	// Intended to always block — currently all levels block on a match (see PatternLevel).
	PatternLevelCritical PatternLevel = iota

	// PatternLevelWarning marks patterns that may indicate malicious intent.
	// These patterns have legitimate uses.
	// Intended: blocks in strict mode, warns otherwise — not yet enforced (see PatternLevel).
	PatternLevelWarning

	// PatternLevelInfo marks audit/tracking patterns.
	// Intended: logs but never blocks — not yet enforced (see PatternLevel).
	PatternLevelInfo
)

// String returns the string representation of PatternLevel.
func (pl PatternLevel) String() string {
	switch pl {
	case PatternLevelCritical:
		return "critical"
	case PatternLevelWarning:
		return "warning"
	case PatternLevelInfo:
		return "info"
	default:
		return "unknown"
	}
}

// DangerousPattern represents a security risk pattern to detect.
type DangerousPattern struct {
	// Pattern is the substring to detect in input.
	Pattern string

	// Name is a human-readable description of the security risk.
	Name string

	// Level is the pattern's severity. Currently metadata only: the scanner never consults it
	// and blocks on any match regardless of level (see PatternLevel).
	Level PatternLevel
}

// =============================================================================
// 4. Path Segment Type
// =============================================================================

// PathSegment represents a parsed path segment.
// This is an alias to internal.PathSegment.
type PathSegment = internal.PathSegment

// =============================================================================
// 5. Hook Interface - Unified Interception Mechanism
// =============================================================================

// HookContext provides context for operation hooks.
type HookContext struct {
	// Operation is the type of operation being performed.
	// Values: "get", "get_multiple", "set", "set_multiple", "delete"
	// (hooks fire only on path operations; Marshal/Unmarshal do not invoke them)
	Operation string

	// JSONStr is the input JSON string (may be empty when the caller supplies an
	// empty input string).
	//
	// SECURITY WARNING: This field may contain sensitive data (passwords,
	// tokens, API keys, PII). Do NOT log this value. Only inspect specific
	// paths if needed. Use Operation and Path for logging purposes.
	JSONStr string

	// Path is the target path (empty for root-level operations).
	Path string

	// Value is the value for set operations.
	Value any

	// Config is the active configuration.
	//
	// This points at a pooled per-call Config and is valid only for the duration
	// of the operation. Hooks MUST NOT retain the pointer past the call (e.g., queue it for async
	// logging) — once the operation returns the object's reference fields are cleared and it
	// is recycled into the pool, then overwritten by an unrelated call. Copy out any fields
	// a hook needs to keep.
	//
	// With no per-call cfg supplied, this points at the shared immutable default-config
	// singleton. Hooks MUST NOT write through the pointer in either case: a write to the
	// singleton would poison every no-cfg operation process-wide.
	Config *Config

	// StartTime is when the operation started (set before After is called).
	StartTime time.Time
}

// Hook intercepts operations before/after execution.
// Implement this interface to add cross-cutting concerns like logging,
// metrics, tracing, or request transformation.
//
// Example:
//
//	type LoggingHook struct{ logger *slog.Logger }
//
//	func (h *LoggingHook) Before(ctx json.HookContext) error {
//	    h.logger.Info("operation starting", "op", ctx.Operation, "path", ctx.Path)
//	    return nil
//	}
//
//	func (h *LoggingHook) After(ctx json.HookContext, result any, err error) (any, error) {
//	    h.logger.Info("operation completed", "op", ctx.Operation, "error", err)
//	    return result, err
//	}
type Hook interface {
	// Before is called before an operation.
	// Return error to abort the operation.
	Before(ctx HookContext) error

	// After is called after an operation completes.
	// Modify result or error as needed.
	After(ctx HookContext, result any, err error) (any, error)
}

// HookFunc is an adapter to use ordinary functions as Hooks.
// Useful for simple hooks that don't need both Before and After.
//
// Example:
//
//	// Only need After
//	p.AddHook(&json.HookFunc{
//	    AfterFn: func(ctx json.HookContext, result any, err error) (any, error) {
//	        log.Printf("%s completed in %v", ctx.Operation, time.Since(ctx.StartTime))
//	        return result, err
//	    },
//	})
type HookFunc struct {
	// BeforeFn, when non-nil, runs before the operation; returning an error
	// rejects it (mirrors Hook.Before).
	BeforeFn func(ctx HookContext) error

	// AfterFn, when non-nil, runs after the operation and may replace the result or amend
	// the error (mirrors Hook.After).
	AfterFn func(ctx HookContext, result any, err error) (any, error)
}

// Before calls the BeforeFn if set, otherwise returns nil.
func (h *HookFunc) Before(ctx HookContext) error {
	if h.BeforeFn != nil {
		return h.BeforeFn(ctx)
	}
	return nil
}

// After calls the AfterFn if set, otherwise returns the original result.
func (h *HookFunc) After(ctx HookContext, result any, err error) (any, error) {
	if h.AfterFn != nil {
		return h.AfterFn(ctx, result, err)
	}
	return result, err
}

// =============================================================================
// Convenience Hook Implementations
// =============================================================================

// LoggingHook creates a hook that logs all operations.
// The logger must implement Info(msg string, args ...any).
//
// Example:
//
//	p.AddHook(json.LoggingHook(slog.Default()))
func LoggingHook(logger interface{ Info(msg string, args ...any) }) Hook {
	return &HookFunc{
		BeforeFn: func(ctx HookContext) error {
			// Sanitize exactly like the library's own logging
			// (logOperation/logError) — the raw path may carry credentials
			// (.users[0].auth.token) and must not reach logs verbatim.
			logger.Info("operation starting", "op", ctx.Operation, "path", sanitizePath(ctx.Path))
			return nil
		},
		AfterFn: func(ctx HookContext, result any, err error) (any, error) {
			errStr := ""
			if err != nil {
				errStr = sanitizeError(err) // same redaction as logError
			}
			logger.Info("operation completed",
				"op", ctx.Operation,
				"path", sanitizePath(ctx.Path),
				"duration", time.Since(ctx.StartTime),
				"error", errStr)
			return result, err
		},
	}
}

// TimingHook creates a hook that records operation duration.
// The recorder must implement Record(op string, duration time.Duration).
//
// Example:
//
//	p.AddHook(json.TimingHook(myMetricsRecorder))
func TimingHook(recorder interface {
	Record(op string, duration time.Duration)
}) Hook {
	return &HookFunc{
		AfterFn: func(ctx HookContext, result any, err error) (any, error) {
			recorder.Record(ctx.Operation, time.Since(ctx.StartTime))
			return result, err
		},
	}
}

// ValidationHook creates a hook that validates input before operations.
// Return error from the validator to abort the operation.
//
// Example:
//
//	p.AddHook(json.ValidationHook(func(jsonStr, path string) error {
//	    if len(jsonStr) > 1_000_000 {
//	        return errors.New("JSON too large")
//	    }
//	    return nil
//	}))
func ValidationHook(validator func(jsonStr, path string) error) Hook {
	return &HookFunc{
		BeforeFn: func(ctx HookContext) error {
			return validator(ctx.JSONStr, ctx.Path)
		},
	}
}

// ErrorHook creates a hook that intercepts errors.
// The handler can transform errors or log them.
//
// Example:
//
//	p.AddHook(json.ErrorHook(func(ctx json.HookContext, err error) error {
//	    sentry.CaptureException(err)
//	    return err // return original or transformed error
//	}))
func ErrorHook(handler func(ctx HookContext, err error) error) Hook {
	return &HookFunc{
		AfterFn: func(ctx HookContext, result any, err error) (any, error) {
			if err != nil {
				return result, handler(ctx, err)
			}
			return result, nil
		},
	}
}

// hookChain manages multiple hooks for sequential execution.
type hookChain []Hook

// executeBefore runs all Before hooks in order, stopping at first error.
// Recovers from panics to prevent a misbehaving hook from crashing the processor.
func (hc hookChain) executeBefore(ctx HookContext) error {
	for _, h := range hc {
		var hookErr error
		func() {
			defer func() {
				if r := recover(); r != nil {
					hookErr = fmt.Errorf("hook panicked: %v", r)
				}
			}()
			hookErr = h.Before(ctx)
		}()
		if hookErr != nil {
			return hookErr
		}
	}
	return nil
}

// executeAfter runs all After hooks in reverse order.
// Recovers from panics to prevent a misbehaving hook from crashing the processor.
// Logs recovered panics so they are not silently lost — with the SAME redaction
// discipline as every other production log site (sanitizePath/sanitizeError): the raw
// path may carry credentials (.users[0].auth.token) and an unrecovered panic value can
// embed document fragments, so neither may reach logs verbatim.
func (hc hookChain) executeAfter(ctx HookContext, result any, err error) (any, error) {
	for i := len(hc) - 1; i >= 0; i-- {
		func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("hook panicked in After",
						slog.String("operation", ctx.Operation),
						slog.String("path", sanitizePath(ctx.Path)),
						slog.Int("hook_index", i),
						slog.String("panic", sanitizeError(fmt.Errorf("%v", r))),
					)
				}
			}()
			result, err = hc[i].After(ctx, result, err)
		}()
	}
	return result, err
}

// executeAfterString is the string-returning variant of executeAfter, used by the operations
// whose result is a JSON string (Set, Delete). It runs the same reverse-order After chain,
// then coerces the (possibly hook-transformed) result back to string. A hook that returns
// a non-string value is treated as a no-op on the result (the original string is kept) —
// the error is still propagated. This keeps a misbehaving hook from crashing the operation
// while still honoring well-formed result transforms.
func (hc hookChain) executeAfterString(ctx HookContext, result string, err error) (string, error) {
	r, e := hc.executeAfter(ctx, result, err)
	if s, ok := r.(string); ok {
		return s, e
	}
	return result, e
}

// =============================================================================
// 6. Path Parser Interface (Breaks Circular Dependency)
// =============================================================================

// PathParser parses path strings into segments.
// Implement to provide custom path syntax support.
type PathParser interface {
	// ParsePath parses a path string into segments.
	// Returns an error if path is syntactically invalid.
	ParsePath(path string) ([]PathSegment, error)
}
