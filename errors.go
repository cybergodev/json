package json

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/cybergodev/json/internal"
)

// Primary errors for common cases.
var (
	// ErrInvalidJSON indicates that the input is not valid JSON. This error is returned when JSON parsing fails due to syntax errors,
	// malformed structures, or invalid UTF-8 encoding.
	ErrInvalidJSON = errors.New("invalid JSON format")

	// ErrPathNotFound indicates that the specified path does not exist in the JSON structure.
	// This can occur when accessing nested keys that don't exist or using array indices out of bounds.
	ErrPathNotFound = errors.New("path not found")

	// ErrTypeMismatch indicates that the value at the path is not of the expected type. For example,
	// trying to get a string when the value is a number.
	ErrTypeMismatch = errors.New("type mismatch")

	// errOperationFailed indicates that a JSON operation failed. The error message contains details about the specific failure.
	// Internal: wrapped in JsonsError with context before returning to callers.
	errOperationFailed = errors.New("operation failed")

	// ErrInvalidPath indicates that the path syntax is invalid. Paths should use format: "key.subkey" or "array[0]".
	ErrInvalidPath = errors.New("invalid path format")

	// ErrProcessorClosed indicates that the processor has been closed, and cannot accept new operations.
	// Create a new processor with New().
	ErrProcessorClosed = errors.New("processor is closed")

	// errInternalError indicates an unexpected internal error. This typically indicates a bug in the library.
	// Internal: not actionable by callers; normally wrapped in JsonsError —
	// getProcessorOrFail returns it bare on the (near-unreachable) path where the default processor itself cannot be constructed.
	errInternalError = errors.New("internal error")

	// errInternalPanic marks an error produced by the public-entry recover net:
	// an unexpected panic inside library internals was converted to an error instead of crashing the caller's process.
	// Callers can classify it via errors.Is; the panic value itself stays in the message text only.
	errInternalPanic = errors.New("internal panic")

	// errBreak is an internal signal to stop iteration. Use item.Break() to stop iteration from callback functions.
	errBreak = errors.New("iteration break")

	// ErrSizeLimit indicates that the JSON size exceeds the configured limit. MaxJSONSize is a CEILING,
	// not a knob: Config.Validate clamps values back to the default (100MB), so a caller already at the default cannot raise it —
	// larger inputs need the streaming APIs (the JSONL family) instead.
	ErrSizeLimit = errors.New("size limit exceeded")

	// ErrDepthLimit indicates that the JSON nesting depth exceeds the configured limit. For DECODING,
	// MaxNestingDepthSecurity is likewise a ceiling (its default IS the max, 200); for ENCODING,
	// MaxDepth can be raised up to 1000.
	ErrDepthLimit = errors.New("depth limit exceeded")

	// ErrConcurrencyLimit indicates that the concurrent operation count exceeds the limit.
	// Increase MaxConcurrency in Config for high-concurrency scenarios.
	// Returned by governed operations (Get/Set/Delete/...) when MaxConcurrency is reached.
	ErrConcurrencyLimit = errors.New("concurrency limit exceeded")

	// ErrRateLimit indicates that operations arrive faster than MaxOperationsPerSecond allows.
	// Returned by Get/Set/Delete and the Multiple variants when the configured window is exceeded.
	// Leave MaxOperationsPerSecond at 0 (the default) to disable rate limiting.
	ErrRateLimit = errors.New("rate limit exceeded")

	// ErrSecurityViolation indicates that potentially dangerous content was detected.
	// This includes prototype pollution patterns and other security risks.
	ErrSecurityViolation = errors.New("security violation detected")

	// ErrDuplicateKey indicates that an input object contains a repeated key. Only returned when Config.DetectDuplicateKeys is enabled;
	// the default behavior matches encoding/json (last occurrence wins).
	ErrDuplicateKey = errors.New("duplicate object key")

	// errCacheDisabled indicates that caching is not enabled. Internal: cache configuration detail,
	// not actionable by callers.
	errCacheDisabled = errors.New("cache is disabled")
)

// errDisplayMaxLen caps caller-supplied data embedded in Error() text,
// so a multi-megabyte duplicate key or a maximal-length path cannot bloat logs or create a log-injection surface.
// Only the rendered text is capped: the structured fields keep the full values,
// so errors.Is matching and JSON serialization are unaffected.
const errDisplayMaxLen = 256

// errTokenEchoMaxLen caps a malformed TOKEN echoed inside a parse-error message.
// The streaming decoder accumulates primitives until the next delimiter (bounded only by
// the stream size limit), so an uncapped %q would copy attacker-controlled megabytes into
// the error text — and through it into every log sink and the SafeError fallback channel.
const errTokenEchoMaxLen = 64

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

// Error returns a human-readable description of the JSON processing failure, including the operation,
// path, message, and underlying cause when present. Caller-supplied data in the output (Path, Message) is display-truncated to errDisplayMaxLen;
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

// Is implements error matching for Go 1.13+ error handling. Compares the Op and Path fields,
// and the Err fields via errors.Is (a plain == on interface values panics, when both hold the same uncomparable dynamic type; chain matching subsumes equality for comparable values).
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
// which should not be exposed to clients (CWE-209): a JsonsError renders as its allowlisted sentinel's static message,
// its Message, or a static op-based fallback — never the raw Error() text.
//
// Example:
//
//	result, err := processor.Get(json, "users.admin.password")
//	if err != nil {
//	 // Do not expose: "JSON get failed at path 'users.admin.password': ..."
//	 // Instead return: "path not found"
//	 http.Error(w, json.SafeError(err), http.StatusBadRequest)
//	}
//
// safeErrorSentinels is the allowlist of exported, caller-actionable sentinels whose static messages SafeError may pass through.
// Any other cause renders per the chain in SafeError: a JsonsError shows its Message, or — with no Message —
// a static op-based string, never the raw Error() text (paths + internal chains, CWE-209);
// a non-JsonsError goes through safeFallbackError,
// where OS-shaped errors and internal-panic errors (arbitrary recovered panic values —
// a hook/callback panic can embed document fragments) are replaced statically and the rest
// (parse transcripts, plain fmt.Errorf wraps) passes through quoted-span masking and the
// display cap. The full Error() output remains the operator-facing channel.
var safeErrorSentinels = []error{
	ErrInvalidJSON, ErrPathNotFound, ErrTypeMismatch, ErrInvalidPath,
	ErrProcessorClosed, ErrSizeLimit, ErrDepthLimit, ErrConcurrencyLimit,
	ErrRateLimit, ErrSecurityViolation, ErrDuplicateKey,
}

// safeSentinelCause returns the allowlisted sentinel matching err's chain, if any.
// The sentinel's own static message is returned rather than the wrapped chain text,
// so context an intermediate layer added cannot leak through a sentinel match.
func safeSentinelCause(err error) error {
	for _, s := range safeErrorSentinels {
		if errors.Is(err, s) {
			return s
		}
	}
	return nil
}

// safeFallbackError renders err for SafeError's final fallback.
// OS-shaped errors whose TEXT embeds filesystem paths (*fs.PathError, *fs.LinkError, *os.LinkError) —
// including ones the JSONL engines wrap in their static-text jsonlFileError wrapper rather than JsonsError — are replaced with a static string;
// internal-panic errors (recoverInternalPanic's marker and callbackPanicError, both carrying an
// arbitrary recovered panic value via %v — a user hook/callback panic can embed document
// fragments) are replaced with a static string on the same CWE-209 logic the log sites apply.
// AUDIT-003: everything else passes through the SAME display discipline the JsonsError
// channel applies — quoted spans masked, render capped at errDisplayMaxLen — because a
// non-JsonsError can still carry caller-controlled content (a streaming parse error echoes
// the malformed token it accumulated). The full Error() output remains the operator-facing channel.
func safeFallbackError(err error) string {
	if _, ok := errors.AsType[*fs.PathError](err); ok {
		return "file operation failed"
	}
	if _, ok := errors.AsType[*os.LinkError](err); ok {
		return "file operation failed"
	}
	// callbackPanicError Unwraps to errInternalPanic, so one errors.Is covers both classes;
	// internal.ErrInternalPanic covers the internal package's classified nets (compiled-path
	// navigation, fast marshal, stdlib marshaler panics) — same redaction, one class.
	if isInternalPanicClass(err) {
		return "internal error"
	}
	return truncateString(maskQuotedSpans(err.Error()), errDisplayMaxLen)
}

// isInternalPanicClass reports whether err's chain carries an internal-panic marker —
// the root package's errInternalPanic (recoverInternalPanic / callbackPanicError) or
// internal.ErrInternalPanic (the internal package's classified recover nets).
func isInternalPanicClass(err error) bool {
	return errors.Is(err, errInternalPanic) || errors.Is(err, internal.ErrInternalPanic)
}

// SafeError renders err as a caller-safe string, hardened against internal-detail leakage (CWE-209): the wrapped sentinel's text,
// else the truncated Message, else a static "<op> operation failed" — non-JsonsError errors pass through safeFallbackError,
// which replaces path-embedding OS error text. Nil-safe: a nil err returns "". The full operator-facing detail remains on Error.
func SafeError(err error) string {
	if err == nil {
		return ""
	}
	if jsErr, ok := errors.AsType[*JsonsError](err); ok {
		// SAFETY: errors.As also matches a typed-nil *JsonsError; deref only when non-nil
		// (err.Error() on the typed-nil is safe via Error's own nil-receiver guard).
		if jsErr != nil {
			if jsErr.Err != nil {
				if s := safeSentinelCause(jsErr.Err); s != nil {
					return s.Error()
				}
				// The internal-panic class renders statically even when the wrap site interpolated
				// the cause into Message (Message: err.Error() — the path-parse wrappers do):
				// a recovered panic value can embed document fragments, so the interpolated
				// Message must not carry them to the client-safe channel verbatim.
				if isInternalPanicClass(jsErr.Err) {
					return "internal error"
				}
			}
			if jsErr.Message != "" {
				return truncateString(jsErr.Message, errDisplayMaxLen)
			}
			// SAFETY (defense in depth): with no sentinel match and no Message there is no
			// Message fallback to stay behind — err.Error() here would be the raw operator
			// text (path + internal chain, CWE-209). Render a static op-based string instead;
			// safeFallbackError remains only for the non-JsonsError paths below.
			if jsErr.Op != "" {
				return jsErr.Op + " operation failed"
			}
			return "operation failed"
		}
		return safeFallbackError(err)
	}
	return safeFallbackError(err)
}

// newOperationError creates a JsonsError for operation failures.
func newOperationError(operation, message string, err error) error {
	return &JsonsError{Op: operation, Message: message, Err: err}
}

// callbackPanicError is the JSONL/foreach engines' panic-net error: the family's historical "<label> panicked: <value>" text,
// with errInternalPanic in the unwrap chain so errors.Is classification matches every other recover net in the library.
// These nets previously used a bare fmt.Errorf and were the only unclassified panic errors,
// so a caller with uniform panic telemetry saw the same event classify differently per engine.
type callbackPanicError struct {
	label string
	value any
}

// Error renders the family's historical "<label> panicked: <value>" message text.
func (e *callbackPanicError) Error() string { return fmt.Sprintf("%s panicked: %v", e.label, e.value) }

// Unwrap exposes errInternalPanic so errors.Is classifies these panics like every other recover net.
func (e *callbackPanicError) Unwrap() error { return errInternalPanic }

// callbackPanic builds the engines' panic-net error (see callbackPanicError).
func callbackPanic(label string, r any) error {
	return &callbackPanicError{label: label, value: r}
}

// classifiedPanicError carries a recover net's historical message text with errInternalPanic
// in the unwrap chain — for nets whose text is not the "<label> panicked:" family shape
// (callMarshalerSafe, unmarshalStdSafe, the path decoders) but whose cause is still a
// recovered panic value. SafeError renders the class statically; Error() text is unchanged.
type classifiedPanicError struct {
	msg string
}

// Error renders the net's historical message text verbatim.
func (e *classifiedPanicError) Error() string { return e.msg }

// Unwrap exposes errInternalPanic so errors.Is classifies these panics like every other net.
func (e *classifiedPanicError) Unwrap() error { return errInternalPanic }

// newClassifiedPanicError builds the classified error with the net's historical text.
func newClassifiedPanicError(msg string) error {
	return &classifiedPanicError{msg: msg}
}

// newPathError creates a JsonsError for path-related errors
func newPathError(path, message string, err error) error {
	return &JsonsError{Op: "path_operation", Path: path, Message: message, Err: err}
}

// newOperationPathError creates a JsonsError with both operation and path context
func newOperationPathError(operation, path, message string, err error) error {
	return &JsonsError{Op: operation, Path: path, Message: message, Err: err}
}

// sizeLimitMessage is the single ErrSizeLimit message source —
// every oversize rejection (input gates, encode funnels, mutation output gates, Encoder fast path) carries the same subject-neutral text so callers can grep and alert on one string.
// The neutral "JSON size" subject is deliberate: the input gates measure raw input/file size (nothing encoded yet),
// while the output gates measure encoded bytes — one string stays accurate for both.
func sizeLimitMessage(actual, limit int64) string {
	return fmt.Sprintf("JSON size %d exceeds maximum %d", actual, limit)
}

// newSizeLimitError creates a JsonsError for size limit violations
func newSizeLimitError(operation string, actual, limit int64) error {
	return &JsonsError{Op: operation, Message: sizeLimitMessage(actual, limit), Err: ErrSizeLimit}
}

// newBatchSizeLimitError is the shared over-limit rejection for the batch entry points
// (ProcessBatch/GetMultiple/SetMultiple/WarmupCache). Four hand-copied literals had already
// drifted — one site lost the "(Config.MaxBatchSize)" hint — so the text is single-sourced
// here like sizeLimitMessage. Batch size is batch-specific, so it keeps its own subject
// instead of the neutral "JSON size" one.
func newBatchSizeLimitError(operation string, actual, maxBatchSize int) error {
	return &JsonsError{
		Op:      operation,
		Message: fmt.Sprintf("batch size %d exceeds maximum %d (Config.MaxBatchSize)", actual, maxBatchSize),
		Err:     ErrSizeLimit,
	}
}

// newSecurityError creates a security-related error
func newSecurityError(operation, message string) error {
	return &JsonsError{Op: operation, Message: message, Err: ErrSecurityViolation}
}

// RedactedPath returns a redacted version of a path for safe inclusion in error messages.
// SECURITY: Prevents path content from leaking into logs or error responses.
//
// Every non-empty path is fully masked to "***" so no segment — including the boundary characters of long paths — can leak.
func RedactedPath(path string) string {
	if path == "" {
		return ""
	}
	return "***"
}
