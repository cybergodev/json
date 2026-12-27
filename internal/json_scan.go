package internal

import "bytes"

// JSONScanState tracks the string/escape/depth discipline of a byte-level JSON structure walker.
// The inString/escaped state machine lives here once as the single source of truth: security.go's scanStructureLimits and file.go's checkLineStructureLimits consume its event stream,
// instead of carrying private copies, whose hand-mirrored fixes could let the JSONL depth cap silently diverge from the document cap.
// Each walker keeps only its own accounting (duplicate keys, container counts, bracket defenses).
type JSONScanState struct {
	depth    int
	inString bool
	escaped  bool
}

// JSONScanLocateStringBodyEnd returns the offset RELATIVE TO body of the first structural
// byte in a string BODY (the bytes after the opening quote): the closing quote, or an
// escape backslash before it. -1 when the remainder holds neither — an unterminated body
// keeps the caller's per-byte walk. Shared by the two structure gates' bulk-skip arms
// (file.go's checkLineStructureLimits and security.go's scanStructureLimits long-body
// path), which hand-copied the IndexByte pairing; each caller keeps its own short-body
// probe, container counting, and error bookkeeping.
func JSONScanLocateStringBodyEnd(body []byte) int {
	if q := bytes.IndexByte(body, '"'); q >= 0 {
		if bs := bytes.IndexByte(body[:q], '\\'); bs >= 0 {
			return bs
		}
		return q
	}
	return -1
}

// JSONScanEvent classifies one consumed byte for the walkers' accounting.
type JSONScanEvent uint8

const (
	// JSONScanStringSkip is a byte with no consecutive-open accounting: inside a string and consumed by a prior escape,
	// or the in-string backslash itself.
	JSONScanStringSkip JSONScanEvent = iota
	// JSONScanInString is an ordinary in-string byte. It resets consecutive-open counters under the large-input defenses.
	JSONScanInString
	// JSONScanStringClose is the closing quote of a string.
	JSONScanStringClose
	// JSONScanQuoteOpen is an opening quote outside any string.
	JSONScanQuoteOpen
	// JSONScanEscapeOutside is a backslash outside any string.
	JSONScanEscapeOutside
	// JSONScanContainerOpen is '{' or '['; Depth is already incremented.
	JSONScanContainerOpen
	// JSONScanContainerClose is '}' or ']'; Depth is already decremented.
	JSONScanContainerClose
	// JSONScanComma is ',' outside any string.
	JSONScanComma
	// JSONScanColon is ':' outside any string.
	JSONScanColon
	// JSONScanOther is any other byte outside strings (whitespace, digits, literals).
	JSONScanOther
)

// Step consumes one byte, updates the state machine, and classifies the byte.
// Depth changes happen inside Step (before the event returns), so Depth() is final for the byte when the caller acts on the event.
func (s *JSONScanState) Step(c byte) JSONScanEvent {
	if s.escaped {
		s.escaped = false
		return JSONScanStringSkip
	}
	if s.inString {
		switch c {
		case '\\':
			s.escaped = true
			return JSONScanStringSkip
		case '"':
			s.inString = false
			return JSONScanStringClose
		}
		return JSONScanInString
	}
	switch c {
	case '"':
		s.inString = true
		return JSONScanQuoteOpen
	case '{', '[':
		s.depth++
		return JSONScanContainerOpen
	case '}', ']':
		s.depth--
		return JSONScanContainerClose
	case '\\':
		return JSONScanEscapeOutside
	case ',':
		return JSONScanComma
	case ':':
		return JSONScanColon
	}
	return JSONScanOther
}

// Depth returns the current container nesting depth.
func (s *JSONScanState) Depth() int {
	return s.depth
}

// Scan phase encoding for the table-driven walker: 0 = outside any string, 1 = inside a string,
// 2 = inside a string just after a backslash. Values are fixed constants — jsonScanTables pin their equivalence to Step.
const (
	jsonScanPhaseOutside  = uint8(0)
	jsonScanPhaseInString = uint8(1)
	jsonScanPhaseEscaped  = uint8(2)
)

// jsonScanEventTable / jsonScanNextTable reproduce Step's transitions as [phase][256] lookups.
// Build-time pinned to Step by TestJSONScanTablesMatchStep: every (phase, byte) pair's event and next-phase must equal a Step call on the matching {inString,
// escaped} state, so the hot walker cannot silently diverge from the shared state machine. Treat both as read-only after init.
var (
	jsonScanEventTable [3][256]JSONScanEvent
	jsonScanNextTable  [3][256]uint8
)

func init() {
	for c := 0; c < 256; c++ {
		b := byte(c)
		// Defaults: outside bytes are JSONScanOther and stay outside; in-string bytes
		// are JSONScanInString and stay in-string. (The zero event value is
		// JSONScanStringSkip, so the outside default must be set explicitly.)
		jsonScanEventTable[jsonScanPhaseOutside][b] = JSONScanOther
		jsonScanEventTable[jsonScanPhaseInString][b] = JSONScanInString
		jsonScanNextTable[jsonScanPhaseInString][b] = jsonScanPhaseInString
		// Every escaped-phase byte returns to the in-string phase with a Skip event.
		jsonScanEventTable[jsonScanPhaseEscaped][b] = JSONScanStringSkip
		jsonScanNextTable[jsonScanPhaseEscaped][b] = jsonScanPhaseInString

		switch b {
		case '"':
			jsonScanEventTable[jsonScanPhaseOutside][b] = JSONScanQuoteOpen
			jsonScanNextTable[jsonScanPhaseOutside][b] = jsonScanPhaseInString
			jsonScanEventTable[jsonScanPhaseInString][b] = JSONScanStringClose
			jsonScanNextTable[jsonScanPhaseInString][b] = jsonScanPhaseOutside
		case '{', '[':
			jsonScanEventTable[jsonScanPhaseOutside][b] = JSONScanContainerOpen
		case '}', ']':
			jsonScanEventTable[jsonScanPhaseOutside][b] = JSONScanContainerClose
		case '\\':
			jsonScanEventTable[jsonScanPhaseOutside][b] = JSONScanEscapeOutside
			jsonScanEventTable[jsonScanPhaseInString][b] = JSONScanStringSkip
			jsonScanNextTable[jsonScanPhaseInString][b] = jsonScanPhaseEscaped
		case ',':
			jsonScanEventTable[jsonScanPhaseOutside][b] = JSONScanComma
		case ':':
			jsonScanEventTable[jsonScanPhaseOutside][b] = JSONScanColon
		}
	}
}

// JSONScanStepTable is Step's table-driven form for hot walkers: it returns the same event and the same phase transition for the same (phase, byte) input.
// phase must be one of jsonScanPhaseOutside/InString/Escaped (0/1/2); equivalence to Step is pinned by TestJSONScanTablesMatchStep.
func JSONScanStepTable(phase, c uint8) (JSONScanEvent, uint8) {
	return jsonScanEventTable[phase][c], jsonScanNextTable[phase][c]
}

// JSONScanPhaseInitial is the walker's starting phase (outside any string).
const JSONScanPhaseInitial = jsonScanPhaseOutside
