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
