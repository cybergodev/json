package json

import (
	"bufio"
	"errors"
	"fmt"
	"io"

	"github.com/cybergodev/json/internal"
)

// sizeLimitedReader caps the total bytes read from an underlying reader, returning a clear error when MaxJSONSize is exceeded.
// Streaming iterators wrap their source with this so cfg.MaxJSONSize is honored (consistent with LoadFromReader),
// closing the gap where a stream over a huge array bypassed the library's size limit entirely.
type sizeLimitedReader struct {
	r       io.Reader
	remain  int64
	maxSize int64
}

// maxConsecutiveEmptyProbes bounds the at-limit probe loop,
// mirroring bufio.Reader's maxConsecutiveEmptyReads convention: a source that keeps returning (0, nil) surfaces io.ErrNoProgress instead of spinning the probe forever.
const maxConsecutiveEmptyProbes = 100

// Read reads from the underlying reader, enforcing the configured size cap with ErrSizeLimit once it is exceeded.
func (l *sizeLimitedReader) Read(p []byte) (int, error) {
	// Reject a nil source up front — NewStreamIterator/NewStreamObjectIterator wrap any reader
	// they are given, and a nil io.Reader interface would otherwise panic here on the first
	// Next() instead of surfacing as the family's normal error (compare StreamJSONL's
	// nil-reader rejection, which documents the same rationale).
	if l.r == nil {
		return 0, &JsonsError{Op: "stream_read", Message: "reader cannot be nil", Err: errOperationFailed}
	}
	if l.remain <= 0 {
		// Exactly-at-limit input is legal: probe the underlying reader to distinguish a genuinely
		// exhausted source (clean io.EOF) from an oversized one. An oversized stream surfaces
		// as an ErrSizeLimit JsonsError, consistent with the non-streaming paths.
		var probe [1]byte
		for empty := 0; ; {
			n, err := l.r.Read(probe[:])
			if n > 0 {
				return 0, &JsonsError{
					Op:      "stream_read",
					Message: fmt.Sprintf("json: input size exceeds maximum %d bytes", l.maxSize),
					Err:     ErrSizeLimit,
				}
			}
			if err != nil {
				if err == io.EOF {
					return 0, io.EOF
				}
				return 0, err
			}
			// (0, nil) is legal per io.Reader contract; retry the probe,
			// but only a bounded number of times (bufio returns
			// io.ErrNoProgress for the same condition — this reader sits
			// under bufio, so its guard never sees these empty reads).
			if empty++; empty >= maxConsecutiveEmptyProbes {
				return 0, io.ErrNoProgress
			}
		}
	}
	if int64(len(p)) > l.remain {
		p = p[:l.remain]
	}
	n, err := l.r.Read(p)
	l.remain -= int64(n)
	return n, err
}

// streamMaxSize resolves the byte cap for a streaming iterator from an optional per-call Config,
// falling back to the default when unset/non-positive. Values above DefaultMaxJSONSize are
// down-clamped: MaxJSONSize is a ceiling, not a knob (the library-wide contract Config.Validate
// enforces on every other path), and this entry bypasses Validate — without the clamp a
// hand-built Config{MaxJSONSize: 1<<40} would raise the stream cap past the documented ceiling.
func streamMaxSize(cfg ...Config) int64 {
	maxSize := int64(DefaultMaxJSONSize)
	if len(cfg) > 0 && cfg[0].MaxJSONSize > 0 {
		maxSize = cfg[0].MaxJSONSize
	}
	if maxSize > int64(DefaultMaxJSONSize) {
		maxSize = int64(DefaultMaxJSONSize)
	}
	return maxSize
}

// newStreamBufReader builds the shared streaming-read chain: per-call Config defaults (32KB buffer floor),
// a sizeLimitedReader enforcing cfg.MaxJSONSize on the total stream, and a buffered reader on top.
// Both stream iterators construct their source through this one function so sizing and limiting cannot drift apart.
func newStreamBufReader(reader io.Reader, cfg ...Config) *bufio.Reader {
	var config Config
	if len(cfg) > 0 {
		config = cfg[0]
	} else {
		config = DefaultConfig()
	}

	// Get buffer size from config, default to 32KB. Clamp to Config.Validate's [4KB, 1MB]
	// window — this entry bypasses Validate, so a hand-built Config{BufferSize: 1<<30}
	// would otherwise allocate the full size up front in bufio.NewReaderSize.
	bufSize := config.BufferSize
	switch {
	case bufSize <= 0:
		bufSize = 32 * 1024
	case bufSize > 1024*1024:
		bufSize = 1024 * 1024
	case bufSize < 4*1024:
		bufSize = 4 * 1024
	}

	maxSize := streamMaxSize(cfg...)
	limited := &sizeLimitedReader{r: reader, remain: maxSize, maxSize: maxSize}
	return bufio.NewReaderSize(limited, bufSize)
}

// ============================================================================
// STREAM ITERATOR - Memory-efficient iteration over large JSON data
// ============================================================================

// StreamIterator provides memory-efficient iteration over large JSON arrays.
// It processes elements one at a time without loading the entire array into memory.
//
// Elements are extracted by the raw byte-level scanner (iterator_stream_scan.go) and
// decoded through the pooled FastLineParser — value shapes and error verdicts match the
// stdlib decoder element-for-element; truncation-class texts follow the json.Unmarshal
// wording ("unexpected end of JSON input"), not the Decoder's ("unexpected EOF") —
// fuzz_test.go's FuzzStreamIteratorParity pins verdicts, not texts.
//
// CONCURRENCY: safe for single-goroutine use only — scanner/parser/index/current state are unguarded,
// and the type has no Close or background goroutine to coordinate.
type StreamIterator struct {
	scanner *rawStreamScanner
	parser  *internal.FastLineParser
	index   int
	err     error
	done    bool
	current any
	started bool
}

// NewStreamIterator creates a stream iterator from a reader with default settings;
// the optional cfg customizes the unified Config pattern (e.g. BufferSize, MaxJSONSize).
//
// SECURITY DIVERGENCE: streaming iterators bypass the dangerous content-pattern scan,
// and the strict UTF-8 rejection applied by the non-streaming entry points —
// string values silently replace invalid UTF-8 with U+FFFD (the same coercion the
// stdlib decoder applies, preserved through the fast parse/fallback pair) —
// and the essential depth-200 and per-container caps are not applied; the scanner
// caps nesting at 10000 like the stdlib decoder did,
// and cfg.MaxJSONSize, enforced on the total stream via sizeLimitedReader, bounds the memory any nesting/width shape can reach.
// Treat streams from untrusted sources accordingly,
// or decode through the non-streaming APIs when full policy enforcement is required.
//
// TRAILING BYTES: content after the closing bracket is NOT detected —
// a stream like `[1,2] GARBAGE` yields its elements with Err() == nil. Detection would require reading to EOF after the array,
// which would block network readers that stay open. For strict whole-input checks on buffered data,
// run json.Valid (or Parse) on the complete payload.
//
// Example:
//
//	// Default settings
//	iter := json.NewStreamIterator(reader)
//
//	// With custom configuration
//	cfg := json.DefaultConfig()
//	cfg.BufferSize = 64 * 1024
//	iter = json.NewStreamIterator(reader, cfg)
func NewStreamIterator(reader io.Reader, cfg ...Config) *StreamIterator {
	br := newStreamBufReader(reader, cfg...)
	return &StreamIterator{
		scanner: newRawStreamScanner(br),
		parser:  internal.NewFastLineParser(),
		index:   -1,
	}
}

// Next advances to the next element. Returns true if there is a next element, false otherwise.
//
// PANIC BEHAVIOR: a panic escaping the wrapped reader surfaces via Err() as an errInternalPanic-wrapped error;
// the iterator reports done from then on.
func (si *StreamIterator) Next() (hasNext bool) {
	// NIL SAFETY (house convention, see Processor): a nil iterator has no elements.
	if si == nil {
		return false
	}
	if si.done || si.err != nil {
		return false
	}
	// SAFETY: the caller's io.Reader runs inside the scanner chain below; a panic escaping it
	// must surface via Err(), never crash the caller (see Processor.LoadFromReader's net).
	defer func() {
		if r := recover(); r != nil {
			si.err = recoverInternalPanic("StreamIterator.Next", r)
			si.done = true
			hasNext = false
		}
	}()

	// First call - check for array start (or a yielded-once scalar document).
	if !si.started {
		b, err := si.scanner.nextNonWS()
		switch {
		case err == io.EOF:
			// Clean end before any value: an empty stream is NOT an error.
			// Truncation WITHIN the array still surfaces via nextElement below.
			si.done = true
			return false
		case err != nil:
			si.err = err
			si.done = true
			return false
		case b == '[':
			si.started = true
			return si.nextElement()
		case b == '{':
			// A top-level delimiter has no element to yield (mirrors the
			// stdlib Token path, which surfaced the delimiter verbatim).
			si.err = fmt.Errorf("StreamIterator expects a JSON array, got delimiter %c", b)
			si.done = true
			return false
		}
		// Scalar document: yield it once and finish — the historical
		// single-value tolerance. Scan/decode errors keep the stdlib texts.
		raw, scanErr := si.scanner.readRawValue(b)
		if scanErr != nil {
			si.err = scanErr
			si.done = true
			return false
		}
		v, decodeErr := decodeRawValue(si.parser, raw)
		if decodeErr != nil {
			si.err = decodeErr
			si.done = true
			return false
		}
		si.started = true
		si.current = v
		si.index = 0
		si.done = true
		return true
	}

	// After an element: ']' ends the array cleanly, EOF truncates, any other
	// byte is the stdlib "after array element" framing error.
	b, err := si.scanner.nextNonWS()
	switch {
	case err == io.EOF:
		si.err = errStreamTruncated
		si.done = true
		return false
	case err != nil:
		si.err = err
		si.done = true
		return false
	case b == ']':
		si.done = true
		return false
	case b != ',':
		si.err = fmt.Errorf("invalid character %s after array element", si.scanner.quoteChar(b))
		si.done = true
		return false
	}
	// ',' opens the next element. The stdlib decoder only commits the separator
	// when a value actually follows: a ']' at the value position reports the
	// SEPARATOR ([1,2,] names the ','), not the closer.
	c, err := si.scanner.nextNonWS()
	switch {
	case err == io.EOF:
		si.err = errStreamTruncated
		si.done = true
		return false
	case err != nil:
		si.err = err
		si.done = true
		return false
	case c == ']':
		si.err = fmt.Errorf("invalid character %s looking for beginning of value", si.scanner.quoteChar(','))
		si.done = true
		return false
	}
	return si.nextElementFrom(c)
}

// nextElement scans the first array element: ']' ends the empty array cleanly,
// anything else scans as an element. (Only ever called right after the array-open byte,
// so the former afterArrayOpen parameter — always true at its single call site — is gone.)
func (si *StreamIterator) nextElement() bool {
	b, err := si.scanner.nextNonWS()
	switch {
	case err == io.EOF:
		si.err = errStreamTruncated
		si.done = true
		return false
	case err != nil:
		si.err = err
		si.done = true
		return false
	case b == ']':
		si.done = true
		return false
	}
	return si.nextElementFrom(b)
}

// nextElementFrom scans and decodes one array element whose first byte b is
// already consumed, then yields it.
func (si *StreamIterator) nextElementFrom(b byte) bool {
	raw, scanErr := si.scanner.readRawValue(b)
	if scanErr != nil {
		si.err = scanErr
		si.done = true
		return false
	}
	v, decodeErr := decodeRawValue(si.parser, raw)
	if decodeErr != nil {
		si.err = decodeErr
		si.done = true
		return false
	}
	si.current = v
	si.index++
	return true
}

// Value returns the current element
func (si *StreamIterator) Value() any {
	if si == nil {
		return nil
	}
	return si.current
}

// Index returns the current index. The index starts at -1 and only advances when an element is yielded,
// so a drained EMPTY array reports -1 ("no element ever yielded"), while any non-empty array ends at its last element's index.
// Callers computing offsets should treat -1 as "no current element", not as an offset.
func (si *StreamIterator) Index() int {
	if si == nil {
		return -1
	}
	return si.index
}

// Err returns any error encountered during iteration. An EMPTY stream ends cleanly —
// Err() is nil after exhausting an empty array. The sister StreamObjectIterator reports io.EOF for the same condition —
// both behaviors are pinned by tests; check per-type, not cross-engine.
// A UTF-8 BOM at the stream start is NOT specially detected here (unlike the JSONL engines) —
// it surfaces as the byte-level value-start error.
func (si *StreamIterator) Err() error {
	if si == nil {
		return nil
	}
	return si.err
}

// ============================================================================
// STREAM OBJECT ITERATOR - For iterating over JSON objects
// ============================================================================

// StreamObjectIterator provides memory-efficient iteration over JSON objects.
//
// Pairs are extracted by the raw byte-level scanner (iterator_stream_scan.go) and decoded
// through the pooled FastLineParser with the same stdlib-parity contract as StreamIterator.
//
// CONCURRENCY: safe for single-goroutine use only — scanner/parser/key/value state are unguarded,
// and the type has no Close or background goroutine to coordinate.
type StreamObjectIterator struct {
	scanner *rawStreamScanner
	parser  *internal.FastLineParser
	key     string
	value   any
	err     error
	done    bool
	started bool
}

// NewStreamObjectIterator creates a stream object iterator from a reader.
// The optional cfg parameter allows customization using the unified Config pattern. When config is provided,
// cfg.BufferSize is used for buffered reading.
//
// Example:
//
//	// Default settings
//	iter := json.NewStreamObjectIterator(reader)
//
//	// With custom buffer size
//	cfg := json.DefaultConfig()
//	cfg.BufferSize = 128 * 1024
//	iter = json.NewStreamObjectIterator(reader, cfg)
//
// SECURITY DIVERGENCE: see NewStreamIterator — streaming iterators bypass content-pattern scanning and strict UTF-8 rejection;
// cfg.MaxJSONSize is enforced on the total stream.
//
// TRAILING BYTES: as with NewStreamIterator, content after the closing object brace is NOT detected —
// a stream like `{"a":1} GARBAGE` yields its pairs with Err() == nil. For strict whole-input checks on buffered data,
// run json.Valid (or Parse) on the complete payload.
func NewStreamObjectIterator(reader io.Reader, cfg ...Config) *StreamObjectIterator {
	br := newStreamBufReader(reader, cfg...)
	return &StreamObjectIterator{
		scanner: newRawStreamScanner(br),
		parser:  internal.NewFastLineParser(),
	}
}

// Next advances to the next key-value pair
//
// PANIC BEHAVIOR: a panic escaping the wrapped reader surfaces via Err() as an errInternalPanic-wrapped error;
// the iterator reports done from then on.
func (soi *StreamObjectIterator) Next() (hasNext bool) {
	// NIL SAFETY (house convention, see Processor): a nil iterator has no pairs.
	if soi == nil {
		return false
	}
	if soi.done || soi.err != nil {
		return false
	}
	// SAFETY: the caller's io.Reader runs inside the scanner chain below; a panic escaping it
	// must surface via Err(), never crash the caller (see Processor.LoadFromReader's net).
	defer func() {
		if r := recover(); r != nil {
			soi.err = recoverInternalPanic("StreamObjectIterator.Next", r)
			soi.done = true
			hasNext = false
		}
	}()

	// First call - check for object start. The empty stream reports io.EOF
	// (pinned sister contract of StreamIterator's clean end).
	if !soi.started {
		b, err := soi.scanner.nextNonWS()
		switch {
		case err == io.EOF:
			soi.err = io.EOF
			soi.done = true
			return false
		case err != nil:
			soi.err = err
			soi.done = true
			return false
		case b == '{':
			soi.started = true
			// Fall through to the FIRST member-name position.
		case b == '[':
			// Delimiter documents report the token, as the stdlib Token path did.
			soi.err = fmt.Errorf("StreamObjectIterator expects a JSON object, got %c", b)
			soi.done = true
			return false
		default:
			// Scalar document: decode the token so the error text matches what
			// the stdlib Token path reported (%v of the decoded token value).
			raw, scanErr := soi.scanner.readRawValue(b)
			if scanErr != nil {
				soi.err = scanErr
				soi.done = true
				return false
			}
			v, decodeErr := decodeRawValue(soi.parser, raw)
			if decodeErr != nil {
				soi.err = decodeErr
				soi.done = true
				return false
			}
			soi.err = fmt.Errorf("StreamObjectIterator expects a JSON object, got %v", v)
			soi.done = true
			return false
		}
		return soi.nextName()
	}

	// After a pair: '}' ends the object cleanly, EOF truncates, anything else
	// is the stdlib after-pair framing error.
	b, err := soi.scanner.nextNonWS()
	switch {
	case err == io.EOF:
		soi.err = errStreamTruncated
		soi.done = true
		return false
	case err != nil:
		soi.err = err
		soi.done = true
		return false
	case b == '}':
		soi.done = true
		return false
	case b != ',':
		soi.err = fmt.Errorf("invalid character %s after object key:value pair", soi.scanner.quoteChar(b))
		soi.done = true
		return false
	}
	// ',' opens the next pair; like the array separator, it is only committed
	// when a name follows ('}' at the name position reports the separator).
	c, err := soi.scanner.nextNonWS()
	switch {
	case err == io.EOF:
		soi.err = errStreamTruncated
		soi.done = true
		return false
	case err != nil:
		soi.err = err
		soi.done = true
		return false
	case c == '}':
		soi.err = fmt.Errorf("invalid character %s looking for beginning of value", soi.scanner.quoteChar(','))
		soi.done = true
		return false
	}
	return soi.nextNameFrom(c)
}

// nextName handles the member-name position right after '{': '}' ends the
// empty object cleanly.
func (soi *StreamObjectIterator) nextName() bool {
	b, err := soi.scanner.nextNonWS()
	switch {
	case err == io.EOF:
		soi.err = errStreamTruncated
		soi.done = true
		return false
	case err != nil:
		soi.err = err
		soi.done = true
		return false
	case b == '}':
		soi.done = true
		return false
	}
	return soi.nextNameFrom(b)
}

// nextNameFrom reads one member whose first name byte b is already consumed.
func (soi *StreamObjectIterator) nextNameFrom(b byte) bool {
	switch {
	case b == '"':
		// fall through to key scan
	case b == 't' || b == 'f' || b == 'n':
		// Literal-shaped name: the stdlib Token path ran the literal scan
		// first — its continuation error wins ({nul:1}); a completed literal
		// rejects with the member-name error ({true:1}).
		var lit string
		switch b {
		case 't':
			lit = "true"
		case 'f':
			lit = "false"
		default:
			lit = "null"
		}
		if scanErr := soi.scanner.scanLiteral(b, lit); scanErr != nil {
			soi.err = scanErr
		} else {
			soi.err = errMemberNameMustBeString
		}
		soi.done = true
		return false
	case jsonValueStartByte(b):
		soi.err = errMemberNameMustBeString
		soi.done = true
		return false
	default:
		soi.err = fmt.Errorf("invalid character %s looking for beginning of value", soi.scanner.quoteChar(b))
		soi.done = true
		return false
	}

	if scanErr := soi.scanner.scanString(b); scanErr != nil {
		soi.err = scanErr
		soi.done = true
		return false
	}
	key, decodeErr := decodeRawValue(soi.parser, soi.scanner.scratch)
	if decodeErr != nil {
		soi.err = decodeErr
		soi.done = true
		return false
	}
	keyStr, ok := key.(string)
	if !ok {
		// Unreachable: raw bytes beginning with '"' decode to a string or error.
		soi.err = errMemberNameMustBeString
		soi.done = true
		return false
	}

	// Colon position: EOF here truncates INSIDE the pair decode ("unexpected EOF",
	// not the framing text — the stdlib key Token had already been read).
	c, err := soi.scanner.nextNonWS()
	switch {
	case err == io.EOF:
		soi.err = io.ErrUnexpectedEOF
		soi.done = true
		return false
	case err != nil:
		soi.err = err
		soi.done = true
		return false
	case c != ':':
		soi.err = fmt.Errorf("invalid character %s after object key", soi.scanner.quoteChar(c))
		soi.done = true
		return false
	}

	// Value position: same contract as array elements, except EOF after the
	// colon truncates inside the value decode ("unexpected EOF").
	vb, err := soi.scanner.nextNonWS()
	switch {
	case err == io.EOF:
		soi.err = io.ErrUnexpectedEOF
		soi.done = true
		return false
	case err != nil:
		soi.err = err
		soi.done = true
		return false
	}
	raw, scanErr := soi.scanner.readRawValue(vb)
	if scanErr != nil {
		soi.err = scanErr
		soi.done = true
		return false
	}
	v, decodeErr := decodeRawValue(soi.parser, raw)
	if decodeErr != nil {
		soi.err = decodeErr
		soi.done = true
		return false
	}

	soi.key = keyStr
	soi.value = v
	return true
}

// errMemberNameMustBeString mirrors the stdlib decoder's non-string member-name error.
var errMemberNameMustBeString = errors.New("object member name must be a string")

// Key returns the current key
func (soi *StreamObjectIterator) Key() string {
	if soi == nil {
		return ""
	}
	return soi.key
}

// Value returns the current value
func (soi *StreamObjectIterator) Value() any {
	if soi == nil {
		return nil
	}
	return soi.value
}

// Err returns any error encountered. An EMPTY stream reports io.EOF —
// the sister StreamIterator ends cleanly with nil (both behaviors are pinned by tests); check per-type, not cross-engine.
func (soi *StreamObjectIterator) Err() error {
	if soi == nil {
		return nil
	}
	return soi.err
}
