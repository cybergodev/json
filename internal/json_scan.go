package internal

// JSONScanState tracks the string/escape/depth discipline of a byte-level
// JSON structure walker. The inString/escaped state machine lives here once
// as the single source of truth: security.go's validateStructureLimits and
// file.go's checkNestingDepth both consume its event stream instead of
// carrying private copies whose hand-mirrored fixes could let the JSONL
// depth cap silently diverge from the document cap. Each walker keeps only
// its own accounting (duplicate keys, container counts, bracket defenses).
type JSONScanState struct {
	depth    int
	inString bool
	escaped  bool
}

// JSONScanEvent classifies one consumed byte for the walkers' accounting.
type JSONScanEvent uint8

const (
	// JSONScanStringSkip is a byte with no consecutive-open accounting: inside
	// a string and consumed by a prior escape, or the in-string backslash
	// itself.
	JSONScanStringSkip JSONScanEvent = iota
	// JSONScanInString is an ordinary in-string byte (resets consecutive-open
	// counters under the large-input defenses).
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
	// JSONScanOther is any other byte outside strings (whitespace, digits,
	// literals).
	JSONScanOther
)

// Step consumes one byte, updates the state machine, and classifies the byte.
// Depth changes happen inside Step (before the event returns), so Depth() is
// final for the byte when the caller acts on the event.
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
