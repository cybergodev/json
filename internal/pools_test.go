package internal

import (
	"strings"
	"testing"
)

// preserveTestLeaf mirrors the root package's preserveNumberLeaf production:
// the literal bytes alias the input line, so the leaf must copy.
func preserveTestLeaf(lit []byte) any {
	out := make([]byte, len(lit))
	copy(out, lit)
	return string(out)
}

// TestFastLineParserPoolRoundTrip pins the whole-document decode checkout
// contract: Get hands out a functional exclusive parser, and Put returns it
// without leaving the escape workspace grown — the state the next Get inherits.
func TestFastLineParserPoolRoundTrip(t *testing.T) {
	p := GetFastLineParser()
	if p == nil {
		t.Fatal("GetFastLineParser returned nil")
	}

	v, ok := p.ParseLineAnyPreserving([]byte(`{"k1":1,"k2":"s","k3":[true,null]}`), preserveTestLeaf)
	if !ok {
		t.Fatal("ParseLineAnyPreserving bailed on a plain object")
	}
	m, isMap := v.(map[string]any)
	if !isMap {
		t.Fatalf("wrong root type: %T", v)
	}
	if got, _ := m["k1"].(string); got != "1" {
		t.Fatalf("number leaf literal not preserved verbatim: %q", got)
	}
	if len(p.keyCache) == 0 {
		t.Fatal("key cache not warmed by the parse")
	}
	if p.numberLeaf != nil {
		t.Fatal("numberLeaf hook left installed after ParseLineAnyPreserving")
	}

	// Give the escape workspace real capacity so the Put reset is observable
	// (a line without escapes leaves scratch nil, which is indistinguishable).
	if _, ok := p.ParseLineAnyPreserving([]byte(`{"esc":"a\nb\tc"}`), preserveTestLeaf); !ok {
		t.Fatal("ParseLineAnyPreserving bailed on an escape-bearing line")
	}
	if cap(p.scratch) == 0 {
		t.Fatal("escape-decode scratch never allocated")
	}

	PutFastLineParser(p)

	// A single-goroutine Put→Get usually returns the same instance from the per-P slot, making
	// the inherited state observable — but the race build intentionally breaks that identity
	// guarantee (sync.Pool drops the private-slot fast path), so state assertions are guarded
	// by instance identity.
	p2 := GetFastLineParser()
	if p2 == nil {
		t.Fatal("second GetFastLineParser returned nil")
	}
	if p2 == p {
		if p2.scratch == nil {
			t.Fatal("scratch lost after Put (should be reset, not nil)")
		}
		if len(p2.scratch) != 0 {
			t.Fatalf("scratch not reset on Put: len=%d", len(p2.scratch))
		}
	}
	if _, ok := p2.ParseLineAny([]byte(`{"k1":"again"}`)); !ok {
		t.Fatal("reused parser failed to decode a fresh line")
	}
	PutFastLineParser(p2)
}

// TestFastLineParserPoolPutNilGuard — PutFastLineParser(nil) must be a no-op,
// mirroring every other pool's nil discard.
func TestFastLineParserPoolPutNilGuard(t *testing.T) {
	PutFastLineParser(nil) // must not panic
}

// TestFastLineParserPoolOversizeKeyCacheClearedOnPut pins the fastLineParserCacheClearBound:
// a parser whose key cache grew past the bound is cleared on Put so one wide
// document cannot pin stale keys in the pool forever; a cache at or below the
// bound is retained (the warmed-cache steady state is the point of the pool).
func TestFastLineParserPoolOversizeKeyCacheClearedOnPut(t *testing.T) {
	p := GetFastLineParser()

	// Above the bound: cleared.
	for i := range fastLineParserCacheClearBound + 11 {
		p.keyCache[strings.Repeat("k", i+1)] = strings.Repeat("k", i+1)
	}
	if len(p.keyCache) <= fastLineParserCacheClearBound {
		t.Fatalf("precondition: expected cache above the clear bound, got %d", len(p.keyCache))
	}
	PutFastLineParser(p)
	p2 := GetFastLineParser()
	if p2 == p {
		if len(p2.keyCache) != 0 {
			t.Fatalf("oversize key cache survived Put: %d entries", len(p2.keyCache))
		}
	} else {
		t.Skip("pool handed a different instance (GC cleared the pool); clear-bound state unobservable")
	}

	// At/below the bound: retained.
	for i := range fastLineParserCacheClearBound {
		p2.keyCache[strings.Repeat("j", i+1)] = strings.Repeat("j", i+1)
	}
	PutFastLineParser(p2)
	p3 := GetFastLineParser()
	if p3 == p2 && len(p3.keyCache) != fastLineParserCacheClearBound {
		t.Fatalf("cache at the bound was unexpectedly cleared: %d entries", len(p3.keyCache))
	}
	PutFastLineParser(p3)
}
