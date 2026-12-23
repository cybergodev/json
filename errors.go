package json

import (
	"errors"
	"fmt"
)

// Primary errors for common cases.
var (
	// ErrInvalidJSON indicates that the input is not valid JSON.
	// This error is returned when JSON parsing fails due to syntax errors,
	// malformed structures, or invalid UTF-8 encoding.
	ErrInvalidJSON = errors.New("invalid JSON format")

	// ErrPathNotFound indicates that the specified path does not exist in the JSON structure.
	// This can occur when accessing nested keys that don't exist or using array indices out of bounds.
	ErrPathNotFound = errors.New("path not found")

	// ErrTypeMismatch indicates that the value at the path is not of the expected type.
	// For example, trying to get a string when the value is a number.
	ErrTypeMismatch = errors.New("type mismatch")

	// errOperationFailed indicates that a JSON operation failed.
	// The error message contains details about the specific failure.
	// Internal: wrapped in JsonsError with context before returning to callers.
	errOperationFailed = errors.New("operation failed")

	// ErrInvalidPath indicates that the path syntax is invalid.
	// Paths should use format: "key.subkey" or "array[0]".
	ErrInvalidPath = errors.New("invalid path format")

	// ErrProcessorClosed indicates that the processor has been closed,
	// and cannot accept new operations. Create a new processor with New().
	ErrProcessorClosed = errors.New("processor is closed")

	// errInternalError indicates an unexpected internal error.
	// This typically indicates a bug in the library.
	// Internal: not actionable by callers; normally wrapped in JsonsError —
	// getProcessorOrFail returns it bare on the (near-unreachable) path where
	// the default processor itself cannot be constructed.
	errInternalError = errors.New("internal error")

	// errInternalPanic marks an error produced by the public-entry recover net (SEC-003):
	// an unexpected panic inside library internals was converted to an error instead of crashing
	// the caller's process. Callers can classify it via errors.Is; the panic value itself stays
	// in the message text only.
	errInternalPanic = errors.New("internal panic")

	// errBreak is an internal signal to stop iteration.
	// Use item.Break() to stop iteration from callback functions.
	errBreak = errors.New("iteration break")

	// ErrSizeLimit indicates that the JSON size exceeds the configured limit.
	// MaxJSONSize is a CEILING, not a knob: Config.Validate clamps values back to the default
	// (100MB), so a caller already at the default cannot raise it — larger inputs need the
	// streaming APIs (the JSONL family) instead (AD-002 R2: the old "increase MaxJSONSize"
	// advice was a no-op at the default).
	ErrSizeLimit = errors.New("size limit exceeded")

	// ErrDepthLimit indicates that the JSON nesting depth exceeds the configured limit.
	// For DECODING, MaxNestingDepthSecurity is likewise a ceiling (its default IS the max, 200);
	// for ENCODING, MaxDepth can be raised up to 1000.
	ErrDepthLimit = errors.New("depth limit exceeded")

	// ErrConcurrencyLimit indicates that the concurrent operation count exceeds the limit.
	// Increase MaxConcurrency in Config for high-concurrency scenarios.
	// Returned by governed operations (Get/Set/Delete/...) when MaxConcurrency is reached.
	ErrConcurrencyLimit = errors.New("concurrency limit exceeded")

	// ErrRateLimit indicates that operations arrive faster than MaxOperationsPerSecond
	// allows. Returned by Get/Set/Delete and the Multiple variants when the configured
	// window is exceeded. Leave MaxOperationsPerSecond at 0 (the default) to disable
	// rate limiting.
	ErrRateLimit = errors.New("rate limit exceeded")

	// ErrSecurityViolation indicates that potentially dangerous content was detected.
	// This includes prototype pollution patterns and other security risks.
	ErrSecurityViolation = errors.New("security violation detected")

	// ErrDuplicateKey indicates that an input object contains a repeated key.
	// Only returned when Config.DetectDuplicateKeys is enabled;
	// the default behavior matches encoding/json (last occurrence wins).
	ErrDuplicateKey = errors.New("duplicate object key")

	// ErrUnsupportedPath indicates that the path operation is not supported.
	// This may occur with invalid path segments or operations.
	//
	// Deprecated: not currently returned by any operation;
	// unsupported segments surface as ErrInvalidPath or ErrTypeMismatch.
	// Reserved for future use.
	ErrUnsupportedPath = errors.New("unsupported path operation")

	// errCacheDisabled indicates that caching is not enabled.
	// Internal: cache configuration detail, not actionable by callers.
	errCacheDisabled = errors.New("cache is disabled")

	// ErrOperationTimeout indicates that an operation exceeded its timeout duration.
	// Consider increasing timeout or optimizing the operation.
	//
	// Deprecated: not currently returned by any operation. Reserved for future use.
	ErrOperationTimeout = errors.New("operation timeout")

	// ErrResourceExhausted indicates that system resources are exhausted.
	// This may indicate a memory leak or excessive resource usage.
	//
	// Deprecated: not currently returned by any operation. Reserved for future use.
	ErrResourceExhausted = errors.New("system resources exhausted")
)

// errDisplayMaxLen caps caller-supplied data embedded in Error() text, so a multi-megabyte
// duplicate key or a maximal-length path cannot bloat logs or create a log-injection surface.
// Only the rendered text is capped: the structured fields keep the full values, so errors.Is
// matching and JSON serialization are unaffected.
const errDisplayMaxLen = 256

// JsonsError represents a JSON processing error with essential context
type JsonsError struct {
	// Op is the operation that failed.
	Op string `json:"op"`
	// Path is the JSON path where the error occurred (may be empty).
	Path string `json:"path"`
	// Message is the human-readable error message.
	Message string `json:"message"`
	// Err is the underlying error, if any.
	Err error `json:"err"`
}

// Error returns a human-readable description of the JSON processing failure,
// including the operation, path, message, and underlying cause when present.
// Caller-supplied data in the output (Path, Message) is display-truncated to errDisplayMaxLen;
// the struct fields keep the full values.
func (e *JsonsError) Error() string {
	if e == nil {
		return "json: nil error"
	}
	var baseMsg string
	if e.Path != "" {
		baseMsg = fmt.Sprintf("JSON %s failed at path '%s': %s",
			e.Op, truncateString(e.Path, errDisplayMaxLen), truncateString(e.Message, errDisplayMaxLen))
	} else {
		baseMsg = fmt.Sprintf("JSON %s failed: %s", e.Op, truncateString(e.Message, errDisplayMaxLen))
	}

	// Include underlying error for complete error chain information
	if e.Err != nil {
		return fmt.Sprintf("%s (caused by: %v)", baseMsg, e.Err)
	}
	return baseMsg
}

// Unwrap returns the underlying error for error chain support
func (e *JsonsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Is implements error matching for Go 1.13+ error handling.
// Compares the Op and Path fields,
// and the Err fields via errors.Is (a plain == on interface values panics,
// when both hold the same uncomparable dynamic type;
// chain matching subsumes equality for comparable values).
// Note: Message is intentionally excluded as it's derived from other fields.
func (e *JsonsError) Is(target error) bool {
	if e == nil {
		return target == nil
	}
	if target == nil {
		return false
	}

	// Check if target is the same type using direct type assertion
	if targetErr, ok := target.(*JsonsError); ok {
		return e.Op == targetErr.Op && e.Path == targetErr.Path && errors.Is(e.Err, targetErr.Err)
	}

	// Check underlying error
	return errors.Is(e.Err, target)
}

// SafeError returns a client-safe error message that omits internal details.
// Use this when returning errors to external clients (HTTP responses, APIs).
// The full Error() output may include path names and internal structure,
// which should not be exposed to clients (CWE-209).
//
// Example:
//
//	result, err := processor.Get(json, "users.admin.password")
//	if err != nil {
//	    // Do not expose: "JSON get failed at path 'users.admin.password': ..."
//	    // Instead return: "path not found"
//	    http.Error(w, json.SafeError(err), http.StatusBadRequest)
//	}
func SafeError(err error) string {
	if err == nil {
		return ""
	}
	var jsErr *JsonsError
	if errors.As(err, &jsErr) {
		if jsErr.Err != nil {
			return jsErr.Err.Error()
		}
		if jsErr.Message != "" {
			return jsErr.Message
		}
		return err.Error()
	}
	return err.Error()
}

// newOperationError creates a JsonsError for operation failures.
func newOperationError(operation, message string, err error) error {
	return &JsonsError{Op: operation, Message: message, Err: err}
}

// newPathError creates a JsonsError for path-related errors
func newPathError(path, message string, err error) error {
	return &JsonsError{Op: "path_operation", Path: path, Message: message, Err: err}
}

// newOperationPathError creates a JsonsError with both operation and path context
func newOperationPathError(operation, path, message string, err error) error {
	return &JsonsError{Op: operation, Path: path, Message: message, Err: err}
}

// newSizeLimitError creates a JsonsError for size limit violations
func newSizeLimitError(operation string, actual, limit int64) error {
	return &JsonsError{Op: operation, Message: fmt.Sprintf("size %d exceeds limit %d", actual, limit), Err: ErrSizeLimit}
}

// newSecurityError creates a security-related error
func newSecurityError(operation, message string) error {
	return &JsonsError{Op: operation, Message: message, Err: ErrSecurityViolation}
}

// RedactedPath returns a redacted version of a path for safe inclusion in error messages.
// SECURITY: Prevents path content from leaking into logs or error responses.
//
// Every non-empty path is fully masked to "***" so no segment —
// including the boundary characters of long paths — can leak.
func RedactedPath(path string) string {
	if path == "" {
		return ""
	}
	return "***"
}
