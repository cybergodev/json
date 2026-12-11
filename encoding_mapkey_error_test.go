package json

import (
	"errors"
	"testing"
)

// TestMapKeyExoticKindsUnsupportedType pins the custom-encoder map-key error surface: key
// kinds encoding/json rejects (floats, complex) surface as UnsupportedTypeError instead of
// marshaling into a "<T Value>" placeholder property name that silently enters downstream
// data. The custom encoder runs whenever a non-default encoding option forces it
// (SortKeys here).
func TestMapKeyExoticKindsUnsupportedType(t *testing.T) {
	cfg := Config{SortKeys: true}

	_, err := Marshal(map[float64]string{1.5: "x"}, cfg)
	var ute *UnsupportedTypeError
	if !errors.As(err, &ute) {
		t.Fatalf("Marshal(map[float64]string) err = %v, want UnsupportedTypeError in chain", err)
	}

	// Plain string-keyed maps keep working under the same config.
	b, err := Marshal(map[string]int{"a": 1}, cfg)
	if err != nil || string(b) != `{"a":1}` {
		t.Fatalf("Marshal(map[string]int) = %s, %v; want {\"a\":1}, nil", b, err)
	}

	// Integer keys stay supported (decimal rendering).
	b, err = Marshal(map[int]string{2: "two"}, cfg)
	if err != nil || string(b) != `{"2":"two"}` {
		t.Fatalf("Marshal(map[int]string) = %s, %v; want {\"2\":\"two\"}, nil", b, err)
	}
}
