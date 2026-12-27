package json

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"unicode/utf8"

	"github.com/cybergodev/json/internal"
)

// ============================================================================
// RAW STREAM VALUE SCANNER
//
// Byte-level tokenizer that extracts the NEXT COMPLETE RAW JSON VALUE from a
// buffered stream, replacing the stdlib reflect-based per-element decode in the
// stream iterators. The extracted bytes are decoded through the pooled
// FastLineParser (exact json.Unmarshal-into-any parity, pinned by
// FuzzFastLineParity); every bail falls back to json.Unmarshal on the same raw
// bytes, so the verdict AND error text match what json.Decoder.Decode produced.
//
// The iterator framing above this scanner (iterator_stream.go) mirrors the
// stdlib stream state machine's OBSERVABLE behavior, pinned case-by-case
// against the decoder and differential-fuzzed (FuzzStreamIteratorParity in fuzz_test.go):
// partial-token delivery ([12abc] yields 12 then errors, leading-zero [01]
// yields 0), the two distinct truncation texts ("unexpected end of JSON
// input" at the framing level vs "unexpected EOF" mid-value), literal/numeric
// continuation errors, and the "after array element" / "looking for beginning
// of value" position texts. Reader errors always propagate raw so errors.Is
// matches the underlying source.
// ============================================================================

// maxStreamNestingDepth matches the stdlib decoder's nesting cap (deep10001
// input errors with the same "exceeded max depth" text); the documented stream
// SECURITY DIVERGENCE (no depth-200 policy cap) is preserved.
const maxStreamNestingDepth = 10000

// errStreamTruncated mirrors the stdlib decoder's framing-level truncation text.
// Value-scan truncation uses io.ErrUnexpectedEOF instead ("unexpected EOF").
var errStreamTruncated = errors.New("unexpected end of JSON input")

// rawStreamScanner extracts complete raw JSON values from br. NOT safe for
// concurrent use; one scanner per stream iterator.
type rawStreamScanner struct {
	br      *bufio.Reader
	scratch []byte // raw bytes of the value being scanned; reused across values
	stack   []byte // expected-closer stack for container scans; reused
}

func newRawStreamScanner(br *bufio.Reader) *rawStreamScanner {
	return &rawStreamScanner{br: br}
}

// nextNonWS returns the next non-whitespace byte, consuming it.
// io.EOF and reader errors propagate to the caller (framing maps EOF to the
// context-appropriate truncation error; reader errors stay raw).
func (rs *rawStreamScanner) nextNonWS() (byte, error) {
	for {
		if n := rs.br.Buffered(); n > 0 {
			win, _ := rs.br.Peek(n)
			j := 0
			for j < n && isSpace(win[j]) {
				j++
			}
			if j == n {
				if _, err := rs.br.Discard(n); err != nil { // n == Buffered(): infallible
					return 0, err
				}
				continue
			}
			c := win[j]
			// Consume the returned byte itself: the ReadByte-based version
			// consumed it implicitly, and value scans start from the byte
			// AFTER the one handed out here.
			if _, err := rs.br.Discard(j + 1); err != nil { // j+1 <= Buffered(): infallible
				return 0, err
			}
			return c, nil
		}
		b, err := rs.br.ReadByte()
		if err != nil {
			return 0, err
		}
		if !isSpace(b) {
			return b, nil
		}
	}
}

// readRawValue scans the next complete JSON value into scratch and returns it.
// The returned slice is valid until the next scan call. first is the
// already-consumed first non-whitespace byte of the value.
func (rs *rawStreamScanner) readRawValue(first byte) ([]byte, error) {
	rs.scratch = rs.scratch[:0]
	var err error
	switch {
	case first == '"':
		err = rs.scanString(first)
	case first == '{' || first == '[':
		err = rs.scanContainer(first)
	case first == 't':
		err = rs.scanLiteral(first, "true")
	case first == 'f':
		err = rs.scanLiteral(first, "false")
	case first == 'n':
		err = rs.scanLiteral(first, "null")
	case first >= '0' && first <= '9' || first == '-':
		err = rs.scanNumber(first)
	default:
		return nil, fmt.Errorf("invalid character %s looking for beginning of value", rs.quoteChar(first))
	}
	if err != nil {
		return nil, err
	}
	return rs.scratch, nil
}

// window returns the bufio buffer's currently buffered bytes (a slice into the
// internal buffer, valid until the next read operation) without any I/O:
// Peek(n) with n <= Buffered() neither fills nor allocates.
func (rs *rawStreamScanner) window() []byte {
	if n := rs.br.Buffered(); n > 0 {
		w, _ := rs.br.Peek(n)
		return w
	}
	return nil
}

// containerSpecialByte marks bytes that interrupt the container scan's bulk
// run: string delimiters and escapes (state-handled) plus the four brackets.
var containerSpecialByte [256]bool

// stringSpecialByte marks bytes that interrupt the string body's bulk run.
var stringSpecialByte [256]bool

func init() {
	for _, c := range []byte{'"', '\\', '{', '[', '}', ']'} {
		containerSpecialByte[c] = true
	}
	stringSpecialByte['"'] = true
	stringSpecialByte['\\'] = true
}

// scanString consumes a JSON string body. Escape sequences are consumed
// structurally (\q takes one byte blindly — an invalid escape survives into
// the extracted bytes and the decode step reproduces the stdlib escape error);
// \u reads its four bytes (EOF → the framing truncation text) and then
// validates hex, because the stdlib escape error lists the full sequence and
// short inputs must error as truncation, not as an escape fault.
// PERFORMANCE: string bodies dominate real element bytes — bulk-append whole
// special-free runs from the buffered window (one memmove per run) instead of
// one ReadByte+append per byte.
func (rs *rawStreamScanner) scanString(first byte) error {
	// Self-contained reset: scanString is also called directly (object keys),
	// outside readRawValue's reset.
	rs.scratch = rs.scratch[:0]
	rs.scratch = append(rs.scratch, first)
	for {
		var c byte
		win := rs.window()
		if len(win) > 0 {
			j := 0
			for j < len(win) && !stringSpecialByte[win[j]] {
				j++
			}
			if j > 0 {
				rs.scratch = append(rs.scratch, win[:j]...)
				if _, err := rs.br.Discard(j); err != nil { // j <= Buffered(): infallible
					return err
				}
			}
			if j == len(win) {
				continue // window fully consumed; refill on the next iteration
			}
			c = win[j]
			if _, err := rs.br.Discard(1); err != nil { // 1 <= Buffered(): infallible
				return err
			}
		} else {
			b, err := rs.br.ReadByte()
			if err != nil {
				return io.ErrUnexpectedEOF
			}
			c = b
		}
		rs.scratch = append(rs.scratch, c)
		if c == '"' {
			return nil
		}
		// c == '\\': escape pair (then the \u four-byte read + hex validation).
		esc, err := rs.br.ReadByte()
		if err != nil {
			return io.ErrUnexpectedEOF
		}
		rs.scratch = append(rs.scratch, esc)
		if esc == 'u' {
			var seq [4]byte
			for i := range 4 {
				h, err := rs.br.ReadByte()
				if err != nil {
					if err == io.EOF {
						return errStreamTruncated
					}
					return err
				}
				seq[i] = h
			}
			rs.scratch = append(rs.scratch, seq[:]...)
			if !isHexDigit(seq[0]) || !isHexDigit(seq[1]) || !isHexDigit(seq[2]) || !isHexDigit(seq[3]) {
				return fmt.Errorf("invalid escape sequence `%s%s` in string", `\u`, seq[:])
			}
		}
	}
}

// scanLiteral consumes a true/false/null literal, mirroring the stdlib
// continuation error (invalid character ']' in literal null (expecting 'l')).
func (rs *rawStreamScanner) scanLiteral(first byte, want string) error {
	rs.scratch = append(rs.scratch, first)
	for i := 1; i < len(want); i++ {
		b, err := rs.br.ReadByte()
		if err != nil {
			return io.ErrUnexpectedEOF
		}
		if b != want[i] {
			return fmt.Errorf("invalid character %s in literal %s (expecting %s)",
				rs.quoteChar(b), want, rs.quoteChar(want[i]))
		}
		rs.scratch = append(rs.scratch, b)
	}
	return nil
}

// scanNumber consumes a JSON number with the stdlib tokenizer's termination
// rules: a digit after a leading zero terminates the token ([01] yields 0 and
// the framing layer errors on '1'); '.', 'e'/'E' and exponent signs require a
// following digit (else "in numeric literal"); any other byte terminates the
// token and is left for the framing layer ("after array element" errors).
// A COMPLETE number may end at EOF — only a grammar continuation that still
// REQUIRES a byte ('-', '.', e-sign) turns EOF into truncation. Fraction and
// exponent chain: 1.5e3 is one token.
func (rs *rawStreamScanner) scanNumber(first byte) error {
	rs.scratch = append(rs.scratch, first)
	digit := first
	if first == '-' {
		b, err := rs.br.ReadByte()
		if err != nil {
			return io.ErrUnexpectedEOF
		}
		if b < '0' || b > '9' {
			return fmt.Errorf("invalid character %s in numeric literal", rs.quoteChar(b))
		}
		rs.scratch = append(rs.scratch, b)
		digit = b
	}
	if digit == '0' {
		// Leading zero: a following digit TERMINATES the number here (stdlib
		// delivers 0 for [01] and errors on the '1' at the framing level).
		n, err := rs.br.ReadByte()
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if n >= '0' && n <= '9' {
			if uerr := rs.br.UnreadByte(); uerr != nil {
				return uerr
			}
			return nil
		}
		if uerr := rs.br.UnreadByte(); uerr != nil {
			return uerr
		}
	} else if err := rs.scanDigits(); err != nil {
		return err
	}
	// Optional fraction, then optional exponent (1.5e3 is one token). Both
	// stages leave their non-grammar terminator unread for the next stage.
	if err := rs.scanFractionOpt(); err != nil {
		return err
	}
	return rs.scanExponentOpt()
}

// scanFractionOpt consumes ".d..." when '.' follows. EOF after '.' truncates.
func (rs *rawStreamScanner) scanFractionOpt() error {
	n, err := rs.br.ReadByte()
	if err != nil {
		if err == io.EOF {
			return nil
		}
		return err
	}
	if n != '.' {
		if uerr := rs.br.UnreadByte(); uerr != nil {
			return uerr
		}
		return nil
	}
	rs.scratch = append(rs.scratch, n) // '.'
	d, err := rs.br.ReadByte()
	if err != nil {
		return io.ErrUnexpectedEOF
	}
	if d < '0' || d > '9' {
		return fmt.Errorf("invalid character %s in numeric literal", rs.quoteChar(d))
	}
	rs.scratch = append(rs.scratch, d)
	return rs.scanDigits()
}

// scanExponentOpt consumes e/E with an optional sign and mandatory digits when
// the exponent marker follows.
func (rs *rawStreamScanner) scanExponentOpt() error {
	n, err := rs.br.ReadByte()
	if err != nil {
		if err == io.EOF {
			return nil
		}
		return err
	}
	if n != 'e' && n != 'E' {
		if uerr := rs.br.UnreadByte(); uerr != nil {
			return uerr
		}
		return nil
	}
	rs.scratch = append(rs.scratch, n) // 'e' | 'E'
	s, err := rs.br.ReadByte()
	if err != nil {
		return io.ErrUnexpectedEOF
	}
	switch {
	case s == '+' || s == '-':
		rs.scratch = append(rs.scratch, s)
		d, derr := rs.br.ReadByte()
		if derr != nil {
			return io.ErrUnexpectedEOF
		}
		if d < '0' || d > '9' {
			return fmt.Errorf("invalid character %s in numeric literal", rs.quoteChar(d))
		}
		rs.scratch = append(rs.scratch, d)
	case s >= '0' && s <= '9':
		rs.scratch = append(rs.scratch, s)
	default:
		return fmt.Errorf("invalid character %s in numeric literal", rs.quoteChar(s))
	}
	return rs.scanDigits()
}

// scanDigits consumes following integer digits, stopping at the first non-digit
// (left unread — in the window path it is never consumed at all). A number may
// end cleanly at EOF — only the framing layer decides whether that truncates
// the stream.
func (rs *rawStreamScanner) scanDigits() error {
	for {
		if n := rs.br.Buffered(); n > 0 {
			win, _ := rs.br.Peek(n)
			j := 0
			for j < n && win[j] >= '0' && win[j] <= '9' {
				j++
			}
			if j > 0 {
				rs.scratch = append(rs.scratch, win[:j]...)
				if _, err := rs.br.Discard(j); err != nil { // j <= Buffered(): infallible
					return err
				}
			}
			if j < n {
				return nil // the terminator byte stays buffered for the framing layer
			}
			continue // all digits; refill on the next iteration
		}
		b, err := rs.br.ReadByte()
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if b < '0' || b > '9' {
			if uerr := rs.br.UnreadByte(); uerr != nil {
				return uerr
			}
			return nil
		}
		rs.scratch = append(rs.scratch, b)
	}
}

// scanContainer consumes a complete object/array, matching closers per level
// (string- and escape-aware) so a mixed-depth document like {"a":[1]} extracts
// exactly. Mismatched closers error with this scanner's own text — the stdlib
// error for the same input comes from a different framing position, but both
// reject the element before anything is delivered (verdict parity).
// PERFORMANCE: like scanString, plain bytes bulk-append from the buffered
// window; only the six structural bytes take the per-byte state machine.
func (rs *rawStreamScanner) scanContainer(first byte) error {
	rs.scratch = append(rs.scratch, first)
	rs.stack = append(rs.stack[:0], closeDelimiter(first))
	inString, escaped := false, false
	for {
		var b byte
		if escaped {
			// ESCAPE-CONTINUATION GUARD: the byte after '\' must be consumed
			// verbatim through the state machine — bulk runs bypass the
			// per-byte flag handling and would swallow it together with the
			// byte after it (the closing quote of "a\nb" went misread before
			// this guard; the fuzz seeds only covered the special-byte
			// continuation \\, which the per-byte path already handled).
			win := rs.window()
			if len(win) > 0 {
				b = win[0]
				if _, err := rs.br.Discard(1); err != nil { // 1 <= Buffered(): infallible
					return err
				}
			} else {
				x, err := rs.br.ReadByte()
				if err != nil {
					return io.ErrUnexpectedEOF
				}
				b = x
			}
			rs.scratch = append(rs.scratch, b)
			escaped = false
			continue
		}
		win := rs.window()
		if len(win) > 0 {
			j := 0
			for j < len(win) && !containerSpecialByte[win[j]] {
				j++
			}
			if j > 0 {
				rs.scratch = append(rs.scratch, win[:j]...)
				if _, err := rs.br.Discard(j); err != nil { // j <= Buffered(): infallible
					return err
				}
			}
			if j == len(win) {
				continue // window fully consumed; refill on the next iteration
			}
			b = win[j]
			if _, err := rs.br.Discard(1); err != nil { // 1 <= Buffered(): infallible
				return err
			}
		} else {
			x, err := rs.br.ReadByte()
			if err != nil {
				return io.ErrUnexpectedEOF
			}
			b = x
		}
		rs.scratch = append(rs.scratch, b)
		if inString {
			switch b {
			case '\\':
				escaped = true
			case '"':
				inString = false
			}
			continue
		}
		switch b {
		case '"':
			inString = true
		case '{', '[':
			rs.stack = append(rs.stack, closeDelimiter(b))
			if len(rs.stack) > maxStreamNestingDepth {
				return errors.New("exceeded max depth")
			}
		case '}', ']':
			expected := rs.stack[len(rs.stack)-1]
			if b != expected {
				return fmt.Errorf("mismatched JSON delimiters: expected '%c' but got '%c'", expected, b)
			}
			rs.stack = rs.stack[:len(rs.stack)-1]
			if len(rs.stack) == 0 {
				return nil
			}
		}
	}
}

// quoteChar renders b the way stdlib syntax errors do: multi-byte UTF-8
// sequences are decoded to their rune before quoting (the BOM surfaces as
// '\ufeff', not its raw first byte 0xEF).
func (rs *rawStreamScanner) quoteChar(b byte) string {
	if b < utf8.RuneSelf {
		return strconv.QuoteRune(rune(b))
	}
	tail, _ := rs.br.Peek(3)
	var seq [4]byte
	seq[0] = b
	n := 1 + copy(seq[1:], tail)
	r, _ := utf8.DecodeRune(seq[:n])
	return strconv.QuoteRune(r)
}

// jsonValueStartByte reports whether b can begin a JSON value (string, number,
// literal, or container) — the stdlib "looking for beginning of value" set.
func jsonValueStartByte(b byte) bool {
	switch b {
	case '"', '{', '[', '-', 't', 'f', 'n':
		return true
	default:
		return b >= '0' && b <= '9'
	}
}

// isHexDigit reports whether b is a JSON \u-escape hex digit.
func isHexDigit(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F'
}

// decodeRawValue decodes extracted element bytes with the stream parser:
// FastLineParser first (exact stdlib parity, warm key cache), json.Unmarshal
// fallback for every bail — same value shapes, same error verdicts and texts.
func decodeRawValue(parser *internal.FastLineParser, raw []byte) (any, error) {
	if v, ok := parser.ParseLineAny(raw); ok {
		return v, nil
	}
	var item any
	if err := json.Unmarshal(raw, &item); err != nil {
		return nil, err
	}
	return item, nil
}
