package internal

import (
	"bytes"
	"sync"
)

// Escape-sequence literals shared by every emitter in the library — html_escape's post-passes,
// the fast encoder's fused escape, and the root package's custom encoder. One source keeps the
// byte-level sequences identical across encoders instead of hand-maintained copies.
const (
	EscLT          = "\\u003c"
	EscGT          = "\\u003e"
	EscAMP         = "\\u0026"
	EscLineSep     = "\\u2028"
	EscParaSep     = "\\u2029"
	EscReplacement = "\\ufffd"
)

// needsHTMLEscapeTable is a pre-computed lookup table for bytes that need HTML escaping. Index
// is the byte value. Set for '<' (0x3C), '>' (0x3E), '&' (0x26), and 0xE2 (U+2028/U+2029 prefix).
// PERFORMANCE: Replaces 24 per-byte comparisons with a single table lookup per byte.
var needsHTMLEscapeTable [256]bool

func init() {
	needsHTMLEscapeTable['<'] = true
	needsHTMLEscapeTable['>'] = true
	needsHTMLEscapeTable['&'] = true
	needsHTMLEscapeTable[0xE2] = true // start of U+2028/U+2029 UTF-8 sequence
}

// HTMLEscapeTo writes HTML-escaped JSON to the destination buffer.
// Byte-level, like encoding/json.HTMLEscape:
// ranging over the string would decode invalid UTF-8 bytes to U+FFFD,
// and re-encode them as EF BF BD, silently rewriting bytes that are not part of any escape rule.
// Delegates to HTMLEscapeBytesTo over a zero-copy view —
// the escape loop only READS the slice, per StringToBytes' contract —
// so the byte-level semantics live in exactly one implementation.
func HTMLEscapeTo(dst *bytes.Buffer, s string) {
	HTMLEscapeBytesTo(dst, StringToBytes(s))
}

// HTMLEscapeBytesTo writes HTML-escaped data to the destination buffer.
// It is the byte-level implementation behind both entry points.
// String callers go through HTMLEscapeTo;
// the JSONL batch encoder appends per-item encodings straight into the shared output buffer,
// with no intermediate string or pooled-slice copy.
func HTMLEscapeBytesTo(dst *bytes.Buffer, data []byte) {
	n := len(data)
	for i := 0; i < n; i++ {
		c := data[i]
		switch c {
		case '<':
			dst.WriteString(EscLT)
		case '>':
			dst.WriteString(EscGT)
		case '&':
			dst.WriteString(EscAMP)
		case 0xE2:
			// U+2028 (E2 80 A8) / U+2029 (E2 80 A9)
			if i+2 < n && data[i+1] == 0x80 && (data[i+2] == 0xA8 || data[i+2] == 0xA9) {
				if data[i+2] == 0xA8 {
					dst.WriteString(EscLineSep)
				} else {
					dst.WriteString(EscParaSep)
				}
				i += 2
				continue
			}
			dst.WriteByte(c)
		default:
			dst.WriteByte(c)
		}
	}
}

// NeedsHTMLEscapeBytes checks if a byte slice needs HTML escaping.
// PERFORMANCE: Uses lookup table for single table-access per byte instead of 24 comparisons.
// The table checks for '<', '>', '&', and 0xE2 (start of U+2028/U+2029).
func NeedsHTMLEscapeBytes(data []byte) bool {
	n := len(data)
	if n == 0 {
		return false
	}

	// Main loop: table lookup is faster than chained OR comparisons
	// The CPU can speculate and branch-predict table lookups efficiently
	for i := 0; i < n; i++ {
		if needsHTMLEscapeTable[data[i]] {
			// For <, >, & — confirmed escape needed
			c := data[i]
			if c == '<' || c == '>' || c == '&' {
				return true
			}
			// For 0xE2 — check for U+2028/U+2029
			if c == 0xE2 && i+2 < n && data[i+1] == 0x80 && (data[i+2] == 0xA8 || data[i+2] == 0xA9) {
				return true
			}
		}
	}
	return false
}

// htmlEscapeBytesPool pools byte slices for HTML escaping operations
var htmlEscapeBytesPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 256)
		return &b
	},
}

// HTMLEscapeBytes performs HTML escaping on a byte slice and returns the escaped result.
// HTMLEscapeBytes returns data with <, >, &, U+2028 and U+2029 escaped as \u00XX. PERFORMANCE:
// works directly on byte slices to avoid string conversion.
//
// CONTRACT: callers MUST pre-check NeedsHTMLEscapeBytes and skip this call on clean data.
// Without a pre-check, clean data still produces correct (content-equal) output,
// just through a wasted copy.
// The result is always a freshly allocated buffer (or the input itself when empty),
// so it is always safe to pass to PutHTMLEscapeBytes.
func HTMLEscapeBytes(data []byte) []byte {
	n := len(data)
	if n == 0 {
		return data
	}

	// Perform escaping
	// Capacity: n*2 is a heuristic reservation sized for common inputs; the true worst case
	// (every byte '<' → 6 bytes) is covered by append growth, not by this reservation.
	result := htmlEscapeBytesPool.Get().(*[]byte)
	*result = (*result)[:0]
	if cap(*result) < n*2 {
		*result = make([]byte, 0, n*2)
	}

	for i := 0; i < n; i++ {
		c := data[i]
		switch c {
		case '<':
			*result = append(*result, EscLT...)
		case '>':
			*result = append(*result, EscGT...)
		case '&':
			*result = append(*result, EscAMP...)
		case 0xE2:
			// Check for U+2028 or U+2029
			if i+2 < n && data[i+1] == 0x80 {
				if data[i+2] == 0xA8 {
					*result = append(*result, EscLineSep...)
					i += 2
					continue
				} else if data[i+2] == 0xA9 {
					*result = append(*result, EscParaSep...)
					i += 2
					continue
				}
			}
			*result = append(*result, c)
		default:
			*result = append(*result, c)
		}
	}

	escaped := *result

	// Don't pool large buffers
	if cap(*result) > MaxPoolBufferSize/4 {
		// Return a copy to avoid pool retention
		copied := make([]byte, len(escaped))
		copy(copied, escaped)
		return copied
	}

	return escaped
}

// PutHTMLEscapeBytes returns a byte slice obtained from HTMLEscapeBytes to the pool.
// Call this after using the result if you don't need it anymore.
//
// CONTRACT: pass only slices HTMLEscapeBytes returned.
// Every non-empty result is a freshly allocated buffer and safe to pool;
// do not pass caller-owned slices that never went through HTMLEscapeBytes.
func PutHTMLEscapeBytes(b []byte) {
	// len == 0 rejects the empty-input alias — HTMLEscapeBytes returns the caller's own slice
	// for empty input, and pooling it would let a later escape on another goroutine write
	// into caller-owned memory. Every non-empty result has len > 0, so correct
	// callers are unaffected.
	if len(b) > 0 && cap(b) <= MaxPoolBufferSize/4 {
		// Only pool reasonably sized buffers
		htmlEscapeBytesPool.Put(&b)
	}
}
