package internal

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// AD-002 P0: Release previously skipped released-marking and field clearing in
// the large-cap (>32 segments) branch, so a contract violation after Release
// handed back a fully populated object while the pooled branch handed back an
// empty one. Both branches now clear symmetrically; idempotence is unchanged.
func TestCompiledPathReleaseClearsLargeSegments(t *testing.T) {
	var b strings.Builder
	for i := range 40 {
		if i > 0 {
			b.WriteByte('.')
		}
		fmt.Fprintf(&b, "k%d", i)
	}

	cp, err := GetGlobalCompiledPathCache().Get(b.String())
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	if len(cp.segments) == 0 {
		t.Fatal("expected parsed segments")
	}
	if cap(cp.segments) <= 32 {
		t.Fatalf("test setup: expected large-cap segments, cap=%d", cap(cp.segments))
	}

	cp.Release()
	if cp.path != "" {
		t.Errorf("large-cap Release left path %q set", cp.path)
	}
	if len(cp.segments) != 0 {
		t.Errorf("large-cap Release left %d segments", len(cp.segments))
	}
	if !cp.released {
		t.Error("large-cap Release did not set released")
	}
	cp.Release() // idempotent — no panic, no double-put

	// Control: the pooled (cap<=32) branch keeps its existing behavior.
	small, err := GetGlobalCompiledPathCache().Get("a.b")
	if err != nil {
		t.Fatalf("small compile failed: %v", err)
	}
	small.Release()
	if small.path != "" || len(small.segments) != 0 || !small.released {
		t.Errorf("pooled branch behavior changed: path=%q segs=%d released=%v",
			small.path, len(small.segments), small.released)
	}
}

// TestSetErrorSentinels_Wiring covers the exported sentinel setter and its
// sync.Once semantics. The root package normally calls this from init(); in
// the internal test binary this test is the first (and only effective) call,
// so both the assignment and nil-argument-keeps-value branches are exercised.
func TestSetErrorSentinels_Wiring(t *testing.T) {
	if ErrPathNotFound.Error() != "path not found" {
		t.Fatalf("precondition: default ErrPathNotFound = %q", ErrPathNotFound.Error())
	}

	custom := errors.New("custom-pnf")
	SetErrorSentinels(custom, nil, nil) // nil args must keep current values

	if ErrPathNotFound != custom {
		t.Errorf("ErrPathNotFound not replaced: got %v", ErrPathNotFound)
	}
	if ErrTypeMismatch.Error() != "type mismatch" {
		t.Errorf("nil typeMismatch must keep default, got %q", ErrTypeMismatch.Error())
	}
	if ErrInvalidPath.Error() != "invalid path format" {
		t.Errorf("nil invalidPath must keep default, got %q", ErrInvalidPath.Error())
	}

	// Once semantics: a second call must be a complete no-op.
	second := errors.New("second-call")
	SetErrorSentinels(second, second, second)
	if ErrPathNotFound != custom || ErrTypeMismatch.Error() != "type mismatch" {
		t.Errorf("SetErrorSentinels applied twice; sync.Once violated: %v / %v", ErrPathNotFound, ErrTypeMismatch)
	}
}
