package json

import "testing"

// TestIterableValueCanonicalIndexAlignment pins IterableValue.Get's simple-dot fast path to
// the canonical index grammar the compiled path uses (indexTokenSegment): negative dot
// indexes count from the end, non-canonical digit tokens ("01") keep property-key semantics
// and never match array elements. Before the alignment the fast path rejected "-1" outright
// and accepted "01" as index 1 — both diverging from Processor.Get on the same document
// (silent data loss / wrong-element reads).
func TestIterableValueCanonicalIndexAlignment(t *testing.T) {
	doc := `[{"items":["a","b","c"],"zero":["x","y"],"nums":{"0":"zero-key"}}]`

	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	// Processor.Get reference verdict — the alignment target (from-the-end read).
	got, err := p.Get(doc, "[0].items.-1")
	if err != nil || got != "c" {
		t.Fatalf("Get([0].items.-1) = %v, %v; want c, nil", got, err)
	}

	// Iterate the wrapper array so item wraps the inner object and Get resolves from it.
	_ = ForeachWithError(doc, "", func(_ any, item *IterableValue) error {
		if v := item.Get("items.-1"); v != "c" {
			t.Fatalf("IterableValue.Get(items.-1) = %v; want c (from-the-end like Get)", v)
		}
		if v := item.Get("items.0"); v != "a" {
			t.Fatalf("IterableValue.Get(items.0) = %v; want a", v)
		}
		if v := item.Get("items.2"); v != "c" {
			t.Fatalf("IterableValue.Get(items.2) = %v; want c", v)
		}
		// Non-canonical digit token: property-key semantics — arrays have no such key,
		// so Get collapses to nil (and must NOT yield the index-1 misread "y").
		if v := item.Get("zero.01"); v != nil {
			t.Fatalf("IterableValue.Get(zero.01) = %v; want nil (01 is a key, not index 1)", v)
		}
		// Out-of-range after from-the-end normalization: nil, not a panic.
		if v := item.Get("items.-99"); v != nil {
			t.Fatalf("IterableValue.Get(items.-99) = %v; want nil", v)
		}
		// Numeric keys on maps keep key semantics ({"0":"zero-key"}).
		if v := item.Get("nums.0"); v != "zero-key" {
			t.Fatalf("IterableValue.Get(nums.0) = %v; want zero-key", v)
		}
		return nil
	})
}

// TestIterableValueNilReceiverSafety pins the SEC-003 nil-receiver contract: every exported
// IterableValue method tolerates a nil receiver (house convention — see Processor/JSONLWriter)
// and returns the documented zero value instead of panicking. resolveValue/lookup guards cover
// the whole typed-accessor family; GetData/IsNullData/IsEmptyData/ForeachNested/Release carry
// their own.
func TestIterableValueNilReceiverSafety(t *testing.T) {
	var iv *IterableValue

	if got := iv.GetData(); got != nil {
		t.Errorf("nil GetData = %v, want nil", got)
	}
	if got := iv.Get("any"); got != nil {
		t.Errorf("nil Get = %v, want nil", got)
	}
	if got := iv.GetString("k"); got != "" {
		t.Errorf("nil GetString = %q, want empty", got)
	}
	if got := iv.GetInt("k"); got != 0 {
		t.Errorf("nil GetInt = %d, want 0", got)
	}
	if got := iv.GetFloat64("k"); got != 0 {
		t.Errorf("nil GetFloat64 = %v, want 0", got)
	}
	if got := iv.GetBool("k"); got {
		t.Error("nil GetBool = true, want false")
	}
	if got := iv.GetArray("k"); got != nil {
		t.Errorf("nil GetArray = %v, want nil", got)
	}
	if got := iv.GetObject("k"); got != nil {
		t.Errorf("nil GetObject = %v, want nil", got)
	}
	if got := iv.GetWithDefault("k", "def"); got != "def" {
		t.Errorf("nil GetWithDefault = %v, want def", got)
	}
	if got := iv.GetStringWithDefault("k", "def"); got != "def" {
		t.Errorf("nil GetStringWithDefault = %q, want def", got)
	}
	if got := iv.GetIntWithDefault("k", 7); got != 7 {
		t.Errorf("nil GetIntWithDefault = %d, want 7", got)
	}
	if got := iv.GetFloat64WithDefault("k", 1.5); got != 1.5 {
		t.Errorf("nil GetFloat64WithDefault = %v, want 1.5", got)
	}
	if got := iv.GetBoolWithDefault("k", true); !got {
		t.Error("nil GetBoolWithDefault = false, want true")
	}
	if iv.Exists("k") {
		t.Error("nil Exists = true, want false")
	}
	if !iv.IsNull("k") {
		t.Error("nil IsNull = false, want true (missing conflates with null)")
	}
	if !iv.IsNullData() {
		t.Error("nil IsNullData = false, want true")
	}
	if !iv.IsEmptyData() {
		t.Error("nil IsEmptyData = false, want true")
	}
	if !iv.IsEmpty("k") {
		t.Error("nil IsEmpty = false, want true")
	}
	iv.ForeachNested("k", func(any, *IterableValue) {
		t.Error("nil ForeachNested invoked the callback")
	})
	iv.Release() // must not panic
	if iv.Break() == nil {
		t.Error("nil Break = nil, want the break sentinel")
	}
}
