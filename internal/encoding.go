package internal

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"sync"
	"unsafe"
)

// marshalJSON marshals a value to JSON string with optional pretty printing.
//
// Test-only (benchmark/table callers live in encoding_test.go): MarshalJSONToBytes is the live production path.
func marshalJSON(value any, pretty bool, prefix, indent string) (string, error) {
	resultBytes, err := MarshalJSONToBytes(value, pretty, prefix, indent)
	if err != nil {
		return "", err
	}
	return string(resultBytes), nil
}

// MarshalStdSafe wraps a stdlib Marshal call, whose value graph can contain user-implemented MarshalJSON/MarshalText methods.
// On json/v2-backed toolchains stdlib RE-PANICS a panic raised inside such a method,
// so without this guard a misbehaving implementation crashes the caller through the public API.
// The root package delegates to this single implementation (encoding.go's marshalStdSafe) —
// keep them wired together. err reports the encoding failure, with marshaler panics converted to errors.
func MarshalStdSafe(v any) (data []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			// NewClassifiedPanicError (not bare fmt.Errorf): a marshaler panic value can embed
			// arbitrary caller data — classify with the internal-panic marker so the root's
			// SafeError renders statically (Error() text unchanged).
			data, err = nil, NewClassifiedPanicError(fmt.Sprintf("json: error encoding type %T: panic: %v", v, r))
		}
	}()
	return json.Marshal(v)
}

// MarshalJSONToBytes marshals a value to JSON bytes with optional pretty printing.
// PERFORMANCE: Returns []byte directly to avoid string conversion when caller needs bytes.
// SECURITY: user marshaler panics are converted to errors (see MarshalStdSafe).
func MarshalJSONToBytes(value any, pretty bool, prefix, indent string) ([]byte, error) {
	if pretty {
		return MarshalIndentStdSafe(value, prefix, indent)
	}
	return MarshalStdSafe(value)
}

// MarshalIndentStdSafe is MarshalStdSafe for the indented form.
func MarshalIndentStdSafe(v any, prefix, indent string) (data []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			// NewClassifiedPanicError (not bare fmt.Errorf): same classification as MarshalStdSafe —
			// the pretty path reaches the same root SafeError net, and a bare error would let a
			// marshaler-panic value render verbatim (Error() text unchanged).
			data, err = nil, NewClassifiedPanicError(fmt.Sprintf("json: error encoding type %T: panic: %v", v, r))
		}
	}()
	return json.MarshalIndent(v, prefix, indent)
}

// IsSpace reports whether the character is a JSON whitespace character
func IsSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

// IsDigit reports whether the character is a digit
func IsDigit(c byte) bool {
	return '0' <= c && c <= '9'
}

// Buffer pools for memory optimization
var (
	encoderBufferPool = sync.Pool{
		New: func() any {
			buf := &bytes.Buffer{}
			buf.Grow(2048)
			return buf
		},
	}
)

// GetEncoderBuffer gets a buffer from the pool
func GetEncoderBuffer() *bytes.Buffer {
	buf := encoderBufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

// PutEncoderBuffer returns a buffer to the pool
func PutEncoderBuffer(buf *bytes.Buffer) {
	if buf != nil {
		c := buf.Cap()
		if c >= MinPoolBufferSize && c <= MaxPoolBufferSize/4 {
			buf.Reset()
			encoderBufferPool.Put(buf)
		}
	}
}

// StringToBytes converts a string to a byte slice without allocation. The returned slice shares memory with the input string.
//
// SECURITY WARNING: The returned []byte MUST NOT be modified. Writing to it corrupts the original string,
// violating Go's string immutability guarantee.
// This can cause data integrity violations and security bypasses (e.g., modifying a validated JSON string after validation passes — TOCTOU).
func StringToBytes(s string) []byte {
	return unsafe.Slice(unsafe.StringData(s), len(s))
}

// BytesToString converts a byte slice to a string without allocation — the mirror of StringToBytes.
// The returned string shares memory with the input.
//
// SECURITY WARNING: The caller's []byte MUST NOT be modified afterwards. Mutating the backing array mutates the "immutable" string,
// and reintroduces the same TOCTOU window StringToBytes documents (validate-then-mutate).
// Only pass buffers the caller does not write to again.
func BytesToString(b []byte) string {
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// ParseIntFast parses a string as an integer without using strconv. PERFORMANCE: Avoids strconv.Atoi allocation for common cases.
// SECURITY: Proper overflow detection for both 32-bit and 64-bit systems. Returns (value, true) if successful, (0, false) otherwise.
func ParseIntFast(s string) (int, bool) {
	if len(s) == 0 {
		return 0, false
	}

	negative := false
	start := 0
	if s[0] == '-' {
		negative = true
		start = 1
		if len(s) == 1 {
			return 0, false
		}
	}

	// Fast path for single digit
	if len(s)-start == 1 {
		c := s[start]
		if c < '0' || c > '9' {
			return 0, false
		}
		val := int(c - '0')
		if negative {
			val = -val
		}
		return val, true
	}

	// SECURITY: Use int64 for parsing to ensure consistent behavior across platforms
	// This avoids the const-based approach which behaves differently on 32-bit vs 64-bit
	var result int64
	for i := start; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		digit := int64(c - '0')

		// SECURITY: Check overflow before multiplication and addition
		// MaxInt64 = 9223372036854775807
		// MinInt64 = -9223372036854775808
		const maxInt64 = 9223372036854775807
		const cutoff = maxInt64 / 10

		if result > cutoff || (result == cutoff && digit > maxInt64%10) {
			// Would overflow int64
			if negative {
				// Check if this is exactly MinInt64: only valid on 64-bit
				// platforms, and only when this digit is the FINAL byte —
				// returning mid-loop would also accept garbage suffixes
				// ("-9223372036854775808x") and longer overflows
				// ("-92233720368547758080") as MinInt64.
				// PLATFORM: the gate compares untyped constants, so it compiles on 32-bit too —
				// the former int64(int(minInt64)) expression was a CONSTANT conversion that is a
				// compile ERROR wherever int is 32-bit. On 32-bit the branch is statically dead
				// (MinInt64 does not fit int) and ParseIntFast's post-loop fits-in-int check
				// rejects the token, same as before.
				const intIs64Bit = math.MaxInt == math.MaxInt64
				if i == len(s)-1 && result == cutoff && digit == maxInt64%10+1 && intIs64Bit {
					const minInt64 int64 = -9223372036854775808
					var m int64 = minInt64 // non-constant int64→int conversion: compiles on 32-bit
					return int(m), true
				}
			}
			return 0, false
		}
		result = result*10 + digit
	}

	if negative {
		result = -result
	}

	// SECURITY: Verify the result fits in int (platform-dependent)
	converted := int(result)
	if int64(converted) != result {
		return 0, false // Overflow on 32-bit platform
	}

	return converted, true
}

// smallIntStrings contains pre-computed string representations for integers 0-99 PERFORMANCE: Avoids strconv.Itoa allocations for common values
var smallIntStrings = [100]string{
	"0", "1", "2", "3", "4", "5", "6", "7", "8", "9",
	"10", "11", "12", "13", "14", "15", "16", "17", "18", "19",
	"20", "21", "22", "23", "24", "25", "26", "27", "28", "29",
	"30", "31", "32", "33", "34", "35", "36", "37", "38", "39",
	"40", "41", "42", "43", "44", "45", "46", "47", "48", "49",
	"50", "51", "52", "53", "54", "55", "56", "57", "58", "59",
	"60", "61", "62", "63", "64", "65", "66", "67", "68", "69",
	"70", "71", "72", "73", "74", "75", "76", "77", "78", "79",
	"80", "81", "82", "83", "84", "85", "86", "87", "88", "89",
	"90", "91", "92", "93", "94", "95", "96", "97", "98", "99",
}

// IntToStringFast converts an integer to string using pre-computed values.
// PERFORMANCE: Avoids strconv.Itoa allocations for values 0-99.
func IntToStringFast(n int) string {
	if n >= 0 && n < 100 {
		return smallIntStrings[n]
	}
	return strconv.Itoa(n)
}

// HexDigits contains the lowercase hex alphabet for escape sequences.
// Single source of truth shared with the root package's Unicode escape writer.
var HexDigits = [16]byte{
	'0', '1', '2', '3', '4', '5', '6', '7', '8', '9', 'a', 'b', 'c', 'd', 'e', 'f',
}
