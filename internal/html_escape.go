package internal

import (
	"bytes"
	"sync"
)

// needsHTMLEscapeTable is a pre-computed lookup table for bytes that need HTML escaping.
// Index is the byte value. Set for '<' (0x3C), '>' (0x3E), '&' (0x26), and 0xE2 (U+2028/U+2029 prefix).
// PERFORMANCE: Replaces 24 per-byte comparisons with a single table lookup per byte.
var needsHTMLEscapeTable [256]bool

func init() {
	needsHTMLEscapeTable['<'] = true
	needsHTMLEscapeTable['>'] = true
	needsHTMLEscapeTable['&'] = true
	needsHTMLEscapeTable[0xE2] = true // start of U+2028/U+2029 UTF-8 sequence
}

// HTMLEscapeTo writes HTML-escaped JSON to the destination buffer.
// Byte-level, like encoding/json.HTMLEscape: ranging over the string would
// decode invalid UTF-8 bytes to U+FFFD and re-encode them as EF BF BD,
// silently rewriting bytes that are not part of any escape rule.
func HTMLEscapeTo(dst *bytes.Buffer, s string) {
	n := len(s)
	for i := 0; i < n; i++ {
		c := s[i]
		switch c {
		case '<':
			dst.WriteString("\\u003c")
		case '>':
			dst.WriteString("\\u003e")
		case '&':
			dst.WriteString("\\u0026")
		case 0xE2:
			// U+2028 (E2 80 A8) / U+2029 (E2 80 A9)
			if i+2 < n && s[i+1] == 0x80 && (s[i+2] == 0xA8 || s[i+2] == 0xA9) {
				if s[i+2] == 0xA8 {
					dst.WriteString("\\u2028")
				} else {
					dst.WriteString("\\u2029")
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

// HTMLEscapeBytesTo writes HTML-escaped data to the destination buffer.
// It is the []byte-input counterpart of HTMLEscapeTo (same byte-level
// semantics, see that function's comment) for callers that already hold
// encoder output as bytes: the JSONL batch encoder appends per-item encodings
// straight into the shared output buffer, with no intermediate string or
// pooled-slice copy (P-001).
func HTMLEscapeBytesTo(dst *bytes.Buffer, data []byte) {
	n := len(data)
	for i := 0; i < n; i++ {
		c := data[i]
		switch c {
		case '<':
			dst.WriteString("\\u003c")
		case '>':
			dst.WriteString("\\u003e")
		case '&':
			dst.WriteString("\\u0026")
		case 0xE2:
			// U+2028 (E2 80 A8) / U+2029 (E2 80 A9)
			if i+2 < n && data[i+1] == 0x80 && (data[i+2] == 0xA8 || data[i+2] == 0xA9) {
				if data[i+2] == 0xA8 {
					dst.WriteString("\\u2028")
				} else {
					dst.WriteString("\\u2029")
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
// HTMLEscapeBytes returns data with <, >, &, U+2028 and U+2029 escaped as
// \u00XX. PERFORMANCE: works directly on byte slices to avoid string
// conversion.
//
// CONTRACT (SP-001r2): callers MUST pre-check NeedsHTMLEscapeBytes and skip
// this call on clean data — the internal early-return was removed because
// every production caller already pre-checks, and the duplicate scan doubled
// the cost of the HTML-dirty encode path. Without a pre-check, clean data
// still produces correct (content-equal) output, just through a wasted copy.
// The result is always a freshly allocated buffer (or the input itself when
// empty), so it is always safe to pass to PutHTMLEscapeBytes.
func HTMLEscapeBytes(data []byte) []byte {
	n := len(data)
	if n == 0 {
		return data
	}

	// Perform escaping
	// Estimate: worst case each char becomes 6 chars (\u003c)
	result := htmlEscapeBytesPool.Get().(*[]byte)
	*result = (*result)[:0]
	if cap(*result) < n*2 {
		*result = make([]byte, 0, n*2)
	}

	for i := 0; i < n; i++ {
		c := data[i]
		switch c {
		case '<':
			*result = append(*result, '\\', 'u', '0', '0', '3', 'c')
		case '>':
			*result = append(*result, '\\', 'u', '0', '0', '3', 'e')
		case '&':
			*result = append(*result, '\\', 'u', '0', '0', '2', '6')
		case 0xE2:
			// Check for U+2028 or U+2029
			if i+2 < n && data[i+1] == 0x80 {
				if data[i+2] == 0xA8 {
					*result = append(*result, '\\', 'u', '2', '0', '2', '8')
					i += 2
					continue
				} else if data[i+2] == 0xA9 {
					*result = append(*result, '\\', 'u', '2', '0', '2', '9')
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
// CONTRACT: pass only slices HTMLEscapeBytes returned. Since SP-001r2 removed
// the internal no-escape early return, every non-empty result is a freshly
// allocated buffer and safe to pool; (the historical hazard — pooling the
// aliased INPUT from the removed clean-data fast path — no longer exists,
// but do not pass caller-owned slices that never went through HTMLEscapeBytes).
func PutHTMLEscapeBytes(b []byte) {
	// SSP-002: len == 0 rejects the empty-input alias — HTMLEscapeBytes returns
	// the caller's own slice for empty input, and pooling it would let a later
	// escape on another goroutine write into caller-owned memory. Every
	// non-empty result has len > 0, so correct callers are unaffected.
	if len(b) > 0 && cap(b) <= MaxPoolBufferSize/4 {
		// Only pool reasonably sized buffers
		htmlEscapeBytesPool.Put(&b)
	}
}
