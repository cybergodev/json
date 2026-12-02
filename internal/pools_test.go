package internal

import (
	"sync"
	"testing"
)

func TestPathSegmentSlicePool(t *testing.T) {
	tests := []struct {
		name string
		hint int
	}{
		{"small", 2},
		{"medium", 6},
		{"large", 12},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := GetPathSegmentSlice(tt.hint)
			if s == nil {
				t.Fatal("GetPathSegmentSlice returned nil")
			}
			if len(*s) != 0 {
				t.Error("slice should be empty")
			}
			*s = append(*s, PathSegment{Type: PropertySegment, Key: "test"})
			PutPathSegmentSlice(s)
		})
	}

	t.Run("nil input", func(t *testing.T) {
		PutPathSegmentSlice(nil)
	})
}

func TestPoolsConcurrent(t *testing.T) {
	const goroutines = 50
	var wg sync.WaitGroup

	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			seg := GetPathSegmentSlice(4)
			PutPathSegmentSlice(seg)
		}()
	}
	wg.Wait()
}
