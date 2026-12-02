package internal

// JSONScanState tests: every event class, the string/escape discipline, and
// depth accounting. The state machine is the shared walker core for
// security.go's structure validation and file.go's NDJSON depth check — the
// event stream contract between them is pinned here.

import "testing"

// TestJSONScanState_StepTable drives representative byte sequences and pins
// the full event stream plus final depth for each.
func TestJSONScanState_StepTable(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		want      []JSONScanEvent
		wantDepth int
	}{
		{
			name:      "object with string value",
			input:     `{"a":"b"}`,
			want:      []JSONScanEvent{JSONScanContainerOpen, JSONScanQuoteOpen, JSONScanInString, JSONScanStringClose, JSONScanColon, JSONScanQuoteOpen, JSONScanInString, JSONScanStringClose, JSONScanContainerClose},
			wantDepth: 0,
		},
		{
			name:      "nested arrays",
			input:     `[{},[]]`,
			want:      []JSONScanEvent{JSONScanContainerOpen, JSONScanContainerOpen, JSONScanContainerClose, JSONScanComma, JSONScanContainerOpen, JSONScanContainerClose, JSONScanContainerClose},
			wantDepth: 0,
		},
		{
			name:      "escaped quote inside string stays in string",
			input:     `"a\"b"`,
			want:      []JSONScanEvent{JSONScanQuoteOpen, JSONScanInString, JSONScanStringSkip, JSONScanStringSkip, JSONScanInString, JSONScanStringClose},
			wantDepth: 0,
		},
		{
			name:      "escaped backslash pair then close",
			input:     `"\\x"`,
			want:      []JSONScanEvent{JSONScanQuoteOpen, JSONScanStringSkip, JSONScanStringSkip, JSONScanInString, JSONScanStringClose},
			wantDepth: 0,
		},
		{
			name:      "container brackets inside string are inert",
			input:     `{"[":"]"}`,
			want:      []JSONScanEvent{JSONScanContainerOpen, JSONScanQuoteOpen, JSONScanInString, JSONScanStringClose, JSONScanColon, JSONScanQuoteOpen, JSONScanInString, JSONScanStringClose, JSONScanContainerClose},
			wantDepth: 0,
		},
		{
			name:      "backslash outside string",
			input:     `\`,
			want:      []JSONScanEvent{JSONScanEscapeOutside},
			wantDepth: 0,
		},
		{
			name:      "whitespace and literals are Other",
			input:     " null ",
			want:      []JSONScanEvent{JSONScanOther, JSONScanOther, JSONScanOther, JSONScanOther, JSONScanOther, JSONScanOther},
			wantDepth: 0,
		},
		{
			name:      "digits are Other",
			input:     "123",
			want:      []JSONScanEvent{JSONScanOther, JSONScanOther, JSONScanOther},
			wantDepth: 0,
		},
		{
			name:      "unterminated string leaves depth flat",
			input:     `{"a":"unterminated`,
			want:      []JSONScanEvent{JSONScanContainerOpen, JSONScanQuoteOpen, JSONScanInString, JSONScanStringClose, JSONScanColon, JSONScanQuoteOpen, JSONScanInString, JSONScanInString, JSONScanInString, JSONScanInString, JSONScanInString, JSONScanInString, JSONScanInString, JSONScanInString, JSONScanInString, JSONScanInString, JSONScanInString, JSONScanInString},
			wantDepth: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var s JSONScanState
			for i := 0; i < len(tt.input); i++ {
				got := s.Step(tt.input[i])
				if got != tt.want[i] {
					t.Fatalf("Step(%q) at %d = %v, want %v", tt.input[i], i, got, tt.want[i])
				}
			}
			if d := s.Depth(); d != tt.wantDepth {
				t.Errorf("final Depth() = %d, want %d", d, tt.wantDepth)
			}
		})
	}
}

// TestJSONScanState_DepthTracking pins depth accounting across open/close
// boundaries, including the documented invariant that Depth() is already
// final for the byte when the caller acts on the event.
func TestJSONScanState_DepthTracking(t *testing.T) {
	var s JSONScanState

	// Depth rises on open: the open event already carries the new depth.
	if ev := s.Step('['); ev != JSONScanContainerOpen || s.Depth() != 1 {
		t.Fatalf("after '[': event=%v depth=%d, want %v/1", ev, s.Depth(), JSONScanContainerOpen)
	}
	if ev := s.Step('{'); ev != JSONScanContainerOpen || s.Depth() != 2 {
		t.Fatalf("after '{': event=%v depth=%d, want %v/2", ev, s.Depth(), JSONScanContainerOpen)
	}
	// Depth falls on close, also before the event returns.
	if ev := s.Step('}'); ev != JSONScanContainerClose || s.Depth() != 1 {
		t.Fatalf("after '}': event=%v depth=%d, want %v/1", ev, s.Depth(), JSONScanContainerClose)
	}
	if ev := s.Step(']'); ev != JSONScanContainerClose || s.Depth() != 0 {
		t.Fatalf("after ']': event=%v depth=%d, want %v/0", ev, s.Depth(), JSONScanContainerClose)
	}
	// A byte inside a string must not touch depth even if it is a bracket.
	s.Step('"')
	s.Step('[')
	if s.Depth() != 0 {
		t.Errorf("in-string '[' changed depth to %d, want 0", s.Depth())
	}
}
