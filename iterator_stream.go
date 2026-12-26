package json

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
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

// newStreamDecoder builds the shared streaming-decoder chain: per-call Config defaults (32KB buffer floor),
// a sizeLimitedReader enforcing cfg.MaxJSONSize on the total stream, and a buffered stdlib decoder on top.
// Both stream iterators construct their source through this one function so sizing and limiting cannot drift apart.
func newStreamDecoder(reader io.Reader, cfg ...Config) *json.Decoder {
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
	buffered := bufio.NewReaderSize(limited, bufSize)
	return json.NewDecoder(buffered)
}

// consumeContainerCloser reads the container's closing token after More() went false,
// propagating any decode error onto errOut — the shared epilogue of both stream iterators.
func consumeContainerCloser(dec *json.Decoder, errOut *error) {
	if _, err := dec.Token(); err != nil {
		*errOut = err
	}
}

// ============================================================================
// STREAM ITERATOR - Memory-efficient iteration over large JSON data
// ============================================================================

// StreamIterator provides memory-efficient iteration over large JSON arrays.
// It processes elements one at a time without loading the entire array into memory.
//
// CONCURRENCY: safe for single-goroutine use only — decoder/index/current state are unguarded,
// and the type has no Close or background goroutine to coordinate.
type StreamIterator struct {
	decoder *json.Decoder
	index   int
	err     error
	done    bool
	current any
}

// NewStreamIterator creates a stream iterator from a reader with default settings;
// the optional cfg customizes the unified Config pattern (e.g. BufferSize, MaxJSONSize).
//
// SECURITY DIVERGENCE: streaming iterators bypass the dangerous content-pattern scan,
// and the strict UTF-8 rejection applied by the non-streaming entry points —
// the wrapped stdlib decoder silently replaces invalid UTF-8 with U+FFFD —
// and the essential depth-200 and per-container caps are not applied; stdlib's decoder caps nesting at 10k,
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
	return &StreamIterator{
		decoder: newStreamDecoder(reader, cfg...),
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
	// SAFETY: the caller's io.Reader runs inside the decoder chain below; a panic escaping it
	// must surface via Err(), never crash the caller (see Processor.LoadFromReader's net).
	defer func() {
		if r := recover(); r != nil {
			si.err = recoverInternalPanic("StreamIterator.Next", r)
			si.done = true
			hasNext = false
		}
	}()

	// First call - check for array start
	if si.index < 0 {
		token, err := si.decoder.Token()
		if err != nil {
			if err == io.EOF {
				// Clean end before any value: an empty stream is NOT an error. Truncation
				// WITHIN the array still surfaces via the element-decode paths below.
				err = nil
			}
			si.err = err
			si.done = true
			return false
		}

		// Handle single value (not an array).
		if token != json.Delim('[') {
			// A non-'[' delimiter here means a top-level object (or stray
			// close) — StreamIterator iterates array elements, so a delimiter
			// has no element to yield. Reject delimiters; only
			// a scalar top-level value is yielded once as a single element.
			if _, isDelim := token.(json.Delim); isDelim {
				si.err = fmt.Errorf("StreamIterator expects a JSON array, got delimiter %v", token)
				si.done = true
				return false
			}
			si.current = token
			si.index = 0
			si.done = true
			return true
		}
	}

	// Check if there are more elements
	if !si.decoder.More() {
		// Consume closing bracket, propagate any decode error
		consumeContainerCloser(si.decoder, &si.err)
		si.done = true
		return false
	}

	// Decode next element
	var item any
	if err := si.decoder.Decode(&item); err != nil {
		si.err = err
		si.done = true
		return false
	}

	si.current = item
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
// it surfaces as a bare encoding/json decode error.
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
// CONCURRENCY: safe for single-goroutine use only — decoder/key/value state are unguarded,
// and the type has no Close or background goroutine to coordinate.
type StreamObjectIterator struct {
	decoder *json.Decoder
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
	return &StreamObjectIterator{
		decoder: newStreamDecoder(reader, cfg...),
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
	// SAFETY: the caller's io.Reader runs inside the decoder chain below; a panic escaping it
	// must surface via Err(), never crash the caller (see Processor.LoadFromReader's net).
	defer func() {
		if r := recover(); r != nil {
			soi.err = recoverInternalPanic("StreamObjectIterator.Next", r)
			soi.done = true
			hasNext = false
		}
	}()

	// First call - check for object start
	if !soi.started {
		token, err := soi.decoder.Token()
		if err != nil {
			soi.err = err
			soi.done = true
			return false
		}

		if token != json.Delim('{') {
			// A non-object document must end with an error, not a clean end —
			// ending with Err() == nil would make corrupted input
			// indistinguishable from a clean end.
			soi.err = fmt.Errorf("StreamObjectIterator expects a JSON object, got %v", token)
			soi.done = true
			return false
		}
		soi.started = true
	}

	// Check if there are more elements
	if !soi.decoder.More() {
		// Consume closing brace, propagate any decode error
		consumeContainerCloser(soi.decoder, &soi.err)
		soi.done = true
		return false
	}

	// Read key
	key, err := soi.decoder.Token()
	if err != nil {
		soi.err = err
		soi.done = true
		return false
	}

	keyStr, ok := key.(string)
	if !ok {
		// A non-string key is malformed JSON-object input — reject it rather
		// than ending iteration silently with Err() == nil.
		soi.err = fmt.Errorf("StreamObjectIterator: non-string object key %v", key)
		soi.done = true
		return false
	}
	soi.key = keyStr

	// Read value
	var value any
	if err := soi.decoder.Decode(&value); err != nil {
		soi.err = err
		soi.done = true
		return false
	}
	soi.value = value

	return true
}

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
