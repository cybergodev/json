package json

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"
)

// Processor logging helpers: structured error/operation logs with sensitive-data redaction
// (sanitizePath/sanitizeError) and shared truncation. Split out of processor_stats.go (AD-002
// M#2) — logging, not stats.

// logError logs an error with structured logging
func (p *Processor) logError(ctx context.Context, operation, path string, err error) {
	p.logErrorInternal(ctx, operation, path, err, true)
}

// logErrorExcluded logs a lifecycle rejection WITHOUT feeding the metrics error_rate. Use
// for cancellations and other pre-op rejections that the error counters deliberately exclude:
// recording them here as well made GetHealthStatus report a rising error_rate while ErrorCount
// stayed clean — two contradicting signals for the same events.
func (p *Processor) logErrorExcluded(ctx context.Context, operation, path string, err error) {
	p.logErrorInternal(ctx, operation, path, err, false)
}
func (p *Processor) logErrorInternal(ctx context.Context, operation, path string, err error, record bool) {
	// getLogger never returns nil (SetLogger and New both store non-nil; a nil receiver falls
	// back to slog.Default), so no nil guard is needed.
	logger := p.getLogger()

	errorType := "unknown"
	var jsonErr *JsonsError
	if errors.As(err, &jsonErr) && jsonErr.Err != nil {
		errorType = jsonErr.Err.Error()
	}

	// New always creates metrics (the derefs below rely on it), so only the
	// collector handle needs a guard here.
	if record && p.metrics.collector != nil {
		p.metrics.collector.RecordError(errorType)
	}

	sanitizedPath := sanitizePath(path)
	sanitizedError := sanitizeError(err)

	logger.ErrorContext(ctx, "JSON operation failed",
		slog.String("operation", operation),
		slog.String("path", sanitizedPath),
		slog.String("error", sanitizedError),
		slog.String("error_type", errorType),
		slog.Int64("error_count", atomic.LoadInt64(&p.metrics.errorCount)),
		slog.String("processor_id", p.getProcessorID()),
		slog.Bool("cache_enabled", p.config.EnableCache),
		slog.Int64("concurrent_ops", atomic.LoadInt64(&p.metrics.concurrentOps)),
	)
}

// logOperation logs a successful operation with structured logging and performance warnings
func (p *Processor) logOperation(ctx context.Context, operation, path string, duration time.Duration) {
	logger := p.getLogger()
	if logger == nil {
		return
	}

	// Use modern structured logging with typed attributes. The path is sanitized exactly
	// as logError does — a successful slow operation on "users.admin.password" must not leak
	// the sensitive key into logs.
	commonAttrs := []slog.Attr{
		slog.String("operation", operation),
		slog.String("path", sanitizePath(path)),
		slog.Int64("duration_ms", duration.Milliseconds()),
		slog.Int64("operation_count", atomic.LoadInt64(&p.metrics.operationCount)),
		slog.String("processor_id", p.getProcessorID()),
	}

	if duration > slowOperationThreshold {
		// Log as warning for slow operations
		attrs := append(commonAttrs, slog.Int64("threshold_ms", slowOperationThreshold.Milliseconds()))
		logger.LogAttrs(ctx, slog.LevelWarn, "Slow JSON operation detected", attrs...)
	} else {
		// Log as debug for normal operations
		logger.LogAttrs(ctx, slog.LevelDebug, "JSON operation completed", commonAttrs...)
	}
}

// getProcessorID returns a unique identifier for this processor instance
// PERFORMANCE: Returns pre-cached ID to avoid fmt.Sprintf per log call
func (p *Processor) getProcessorID() string {
	return p.processorID
}

// sanitizePath removes potentially sensitive information from paths
func sanitizePath(path string) string {
	// Redact BEFORE truncating: otherwise a >100-character path containing
	// "password" etc. would be logged with the sensitive segment still
	// inside the truncated prefix.
	lowerPath := strings.ToLower(path)
	// Use package-level sensitivePatterns from security.go for consistency
	for _, pattern := range sensitivePatterns {
		if strings.Contains(lowerPath, pattern) {
			return "[REDACTED_PATH]"
		}
	}
	if len(path) > 100 {
		return truncateString(path, 100)
	}
	return path
}

// sanitizeError removes potentially sensitive information from error messages before they
// are written to logs. Two layers, mirroring sanitizePath:
//
//  1. Any sensitive keyword (the shared sensitivePatterns list) anywhere in the message redacts
//     the WHOLE message — a fragment of the surrounding sentence could still reveal
//     the value's context.
//  2. Otherwise, quoted spans longer than sanitizeQuoteKeepLen bytes are replaced
//     with [REDACTED]: this library's error convention embeds caller-supplied data (values,
//     pattern mismatches, paths) inside '...' or "..." (e.g. "string 'x' does not match pattern
//     'y'"). Short spans (typical identifiers like 'a' or 'user.name') are kept
//     for debuggability; longer spans are assumed to be payloads (tokens, cards, free text)
//     and masked whole.
//
// The returned error's errors.Is/As chain is unaffected — only the logged text is sanitized.
func sanitizeError(err error) string {
	if err == nil {
		return ""
	}
	errMsg := err.Error()

	lowerMsg := strings.ToLower(errMsg)
	for _, pattern := range sensitivePatterns {
		if strings.Contains(lowerMsg, pattern) {
			return "[REDACTED_ERROR]"
		}
	}

	errMsg = maskQuotedSpans(errMsg)
	if len(errMsg) > 200 {
		return truncateString(errMsg, 200)
	}
	return errMsg
}

// maskQuotedSpans replaces the content of '...' and "..." spans longer than sanitizeQuoteKeepLen
// bytes with [REDACTED]. Escapes are not interpreted: an unterminated quote masks the remainder
// of the string (fail-closed — a truncated message must not leak its tail verbatim).
func maskQuotedSpans(s string) string {
	// Fast path: nothing to mask unless a quote byte is present.
	hasQuote := false
	for i := 0; i < len(s); i++ {
		if s[i] == '\'' || s[i] == '"' {
			hasQuote = true
			break
		}
	}
	if !hasQuote {
		return s
	}

	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c != '\'' && c != '"' {
			b.WriteByte(c)
			i++
			continue
		}
		// Find the closing quote of the same kind (no escape handling —
		// masking farther than strictly needed is the safe direction).
		end := -1
		for j := i + 1; j < len(s); j++ {
			if s[j] == c {
				end = j
				break
			}
		}
		if end == -1 {
			// Unterminated: mask the remainder and stop.
			b.WriteByte(c)
			b.WriteString("[REDACTED]")
			return b.String()
		}
		if end-i-1 > sanitizeQuoteKeepLen {
			b.WriteByte(c)
			b.WriteString("[REDACTED]")
			b.WriteByte(c)
		} else {
			b.WriteString(s[i : end+1])
		}
		i = end + 1
	}
	return b.String()
}

// truncateString efficiently truncates a string with ellipsis
func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return s[:maxLen]
	}
	return s[:maxLen-3] + "..."
}
