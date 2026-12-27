package internal

import "testing"

// TestJSONScanTablesMatchStep pins the scan tables to Step across EVERY (phase, byte)
// pair: the event and the resulting phase must equal a Step call on the matching
// {inString, escaped} state, so the hot table walker cannot silently diverge from the
// shared state machine the security and file walkers consume.
func TestJSONScanTablesMatchStep(t *testing.T) {
	phaseFor := func(s JSONScanState) uint8 {
		switch {
		case s.escaped:
			return jsonScanPhaseEscaped
		case s.inString:
			return jsonScanPhaseInString
		default:
			return jsonScanPhaseOutside
		}
	}
	stateFor := func(phase uint8) JSONScanState {
		switch phase {
		case jsonScanPhaseOutside:
			return JSONScanState{}
		case jsonScanPhaseInString:
			return JSONScanState{inString: true}
		case jsonScanPhaseEscaped:
			return JSONScanState{inString: true, escaped: true}
		}
		t.Fatalf("unknown phase %d", phase)
		return JSONScanState{}
	}

	if JSONScanPhaseInitial != jsonScanPhaseOutside {
		t.Fatalf("JSONScanPhaseInitial = %d, want the outside phase (%d)", JSONScanPhaseInitial, jsonScanPhaseOutside)
	}

	for phase := uint8(0); phase < 3; phase++ {
		for c := 0; c < 256; c++ {
			tableEvent, tableNext := JSONScanStepTable(phase, byte(c))

			s := stateFor(phase)
			stepEvent := s.Step(byte(c))
			stepNext := phaseFor(s)

			if tableEvent != stepEvent {
				t.Errorf("phase %d byte %#02x: table event %d != Step event %d", phase, c, tableEvent, stepEvent)
			}
			if tableNext != stepNext {
				t.Errorf("phase %d byte %#02x: table next phase %d != Step next phase %d", phase, c, tableNext, stepNext)
			}
		}
	}
}

// TestJSONScanStateDepth pins Depth's tracking: container opens increment, closes decrement, and strings
// never affect the count.
func TestJSONScanStateDepth(t *testing.T) {
	var s JSONScanState
	input := `{"a":[{"b":1}]}` + `["x{y}"]`
	for i := 0; i < len(input); i++ {
		s.Step(input[i])
	}
	if got := s.Depth(); got != 0 {
		t.Errorf("Depth after balanced input = %d, want 0", got)
	}

	var open JSONScanState
	for _, c := range []byte(`{"a":[`) {
		open.Step(c)
	}
	if got := open.Depth(); got != 2 {
		t.Errorf("Depth = %d, want 2 after { and [", got)
	}
	open.Step('"')
	if got := open.Depth(); got != 2 {
		t.Errorf("Depth in string = %d, want unchanged 2", got)
	}
}

// TestJSONScanLocateStringBodyEndParity pins the SWAR single-pass scan to a naive
// byte-loop reference across hand-picked boundaries (empty, short, 8/9/16-byte edges,
// high-bit bytes that false-positive the zero detector) and pseudo-random bodies: the
// first '"' or '\\' must be returned exactly, -1 on a body holding neither.
func TestJSONScanLocateStringBodyEndParity(t *testing.T) {
	reference := func(body []byte) int {
		for i, c := range body {
			if c == '"' || c == '\\' {
				return i
			}
		}
		return -1
	}
	cases := [][]byte{
		{},
		{'"'},
		{'\\'},
		{'a', '"'},
		{'a', '\\', 'n'},
		{'a', 'b', 'c', 'd', 'e', 'f', 'g', '"'},
		{'a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'i', '"'},
		{0xC3, 0xA9, '"', 'x'},                     // high-bit UTF-8 before the quote
		{0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01}, // borrow-trick corner bytes
	}
	// Deterministic pseudo-random bodies over the full byte range (0x80+ bytes exercise
	// the SWAR false-positive path; quotes/backslashes are seeded at random offsets).
	state := uint32(0x9E3779B9)
	next := func() uint32 {
		state ^= state << 13
		state ^= state >> 17
		state ^= state << 5
		return state
	}
	for round := 0; round < 200; round++ {
		n := int(next()%64) + 8
		body := make([]byte, n)
		for i := range body {
			body[i] = byte(next() % 256)
		}
		if next()%2 == 0 && n > 2 {
			body[next()%uint32(n)] = '"'
		}
		if next()%3 == 0 && n > 4 {
			body[next()%uint32(n)] = '\\'
		}
		cases = append(cases, body)
	}
	for ci, body := range cases {
		want := reference(body)
		got := JSONScanLocateStringBodyEnd(body)
		if got != want {
			t.Fatalf("case %d body %q: JSONScanLocateStringBodyEnd = %d, want %d", ci, body, got, want)
		}
	}
}
