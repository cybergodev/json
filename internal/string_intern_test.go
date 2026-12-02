package internal

// Unit tests for string_intern.go: StringIntern, KeyIntern, and copyString —
// interning semantics, size accounting, hot-cache trimming, shard eviction,
// and the counter-drift / trim-accounting regressions.

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// ============================================================================
// STRING INTERN TESTS
// ============================================================================

func TestStringIntern(t *testing.T) {
	t.Run("NewStringIntern", func(t *testing.T) {
		si := NewStringIntern(1024)
		if si == nil {
			t.Fatal("NewStringIntern returned nil")
		}
	})

	t.Run("Intern basic", func(t *testing.T) {
		si := NewStringIntern(1024)
		s1 := si.Intern("test")
		s2 := si.Intern("test")

		if s1 != s2 {
			t.Error("Same string should return same interned value")
		}
	})

	t.Run("Intern empty string", func(t *testing.T) {
		si := NewStringIntern(1024)
		s := si.Intern("")
		if s != "" {
			t.Error("Empty string should return empty string")
		}
	})

	t.Run("Intern long string", func(t *testing.T) {
		si := NewStringIntern(1024)
		longStr := ""
		for i := 0; i < 300; i++ {
			longStr += "a"
		}
		s := si.Intern(longStr)
		if s != longStr {
			t.Error("Long string should not be interned")
		}
	})

	t.Run("InternBytes", func(t *testing.T) {
		si := NewStringIntern(1024)
		b := []byte("test")
		s1 := si.InternBytes(b)
		s2 := si.InternBytes(b)

		if s1 != s2 {
			t.Error("Same bytes should return same interned value")
		}
	})

	t.Run("InternBytes empty", func(t *testing.T) {
		si := NewStringIntern(1024)
		s := si.InternBytes([]byte{})
		if s != "" {
			t.Error("Empty bytes should return empty string")
		}
	})

	t.Run("GetStats", func(t *testing.T) {
		si := NewStringIntern(1024)
		si.Intern("test1")
		si.Intern("test2")
		si.Intern("test1") // hit

		stats := si.GetStats()
		if stats.Entries != 2 {
			t.Errorf("Entries = %d, want 2", stats.Entries)
		}
		if stats.Hits != 1 {
			t.Errorf("Hits = %d, want 1", stats.Hits)
		}
	})

	t.Run("Clear", func(t *testing.T) {
		si := NewStringIntern(1024)
		si.Intern("test1")
		si.Intern("test2")

		si.Clear()

		stats := si.GetStats()
		if stats.Entries != 0 {
			t.Errorf("After clear, Entries = %d, want 0", stats.Entries)
		}
	})

	t.Run("eviction", func(t *testing.T) {
		si := NewStringIntern(100) // Very small to trigger eviction
		for i := 0; i < 50; i++ {
			si.Intern("test" + string(rune('a'+i%26)) + string(rune('a'+i/26)))
		}

		stats := si.GetStats()
		if stats.Evictions == 0 {
			t.Error("Expected some evictions with small cache")
		}
	})
}

func TestKeyIntern(t *testing.T) {
	t.Run("NewKeyIntern", func(t *testing.T) {
		ki := NewKeyIntern()
		if ki == nil {
			t.Fatal("NewKeyIntern returned nil")
		}
	})

	t.Run("Intern", func(t *testing.T) {
		ki := NewKeyIntern()
		k1 := ki.Intern("key1")
		k2 := ki.Intern("key1")

		if k1 != k2 {
			t.Error("Same key should return same interned value")
		}
	})

	t.Run("Intern empty", func(t *testing.T) {
		ki := NewKeyIntern()
		k := ki.Intern("")
		if k != "" {
			t.Error("Empty string should return empty")
		}
	})

	t.Run("Intern long key", func(t *testing.T) {
		ki := NewKeyIntern()
		longKey := ""
		for i := 0; i < 150; i++ {
			longKey += "a"
		}
		k := ki.Intern(longKey)
		if k != longKey {
			t.Error("Long key should not be interned")
		}
	})

	t.Run("InternBytes", func(t *testing.T) {
		ki := NewKeyIntern()
		b := []byte("key1")
		k1 := ki.InternBytes(b)
		k2 := ki.InternBytes(b)

		if k1 != k2 {
			t.Error("Same bytes should return same interned value")
		}
	})

	t.Run("InternBytes empty", func(t *testing.T) {
		ki := NewKeyIntern()
		k := ki.InternBytes([]byte{})
		if k != "" {
			t.Error("Empty bytes should return empty string")
		}
	})

	t.Run("Clear", func(t *testing.T) {
		ki := NewKeyIntern()
		ki.Intern("key1")
		ki.Intern("key2")

		ki.Clear()

		stats := ki.GetStats()
		if stats.ShardCount == 0 {
			t.Error("ShardCount should be positive")
		}
	})

	t.Run("GetStats", func(t *testing.T) {
		ki := NewKeyIntern()
		ki.Intern("key1")
		ki.Intern("key2")
		ki.Intern("key1") // hit - promotes to hot key

		stats := ki.GetStats()
		if stats.ShardCount == 0 {
			t.Error("ShardCount should be positive")
		}
	})
}

func TestKeyIntern_SizeAndRoundTrip(t *testing.T) {
	ki := NewKeyIntern()
	if got := ki.Size(); got != 0 {
		t.Errorf("empty interner Size = %d, want 0", got)
	}

	a := ki.Intern("hello")
	if a != "hello" {
		t.Errorf("Intern(hello) = %q, want %q", a, "hello")
	}
	// Re-interning the same key must not grow the set.
	ki.Intern("hello")
	if got := ki.Size(); got != 1 {
		t.Errorf("after duplicate Intern Size = %d, want 1", got)
	}

	ki.Intern("world")
	if got := ki.Size(); got != 2 {
		t.Errorf("after two unique keys Size = %d, want 2", got)
	}
}

// TestKeyIntern_HotCacheTrim drives promoteToHotCache past maxHotKeys
// (10000): the trim path must keep the interner consistent and previously
// interned keys resolvable.
func TestKeyIntern_HotCacheTrim(t *testing.T) {
	ki := NewKeyIntern()
	for i := 0; i < 10000+50; i++ {
		ki.Intern(strconv.Itoa(i))
	}
	// Must not panic and must remain internally consistent.
	if got := ki.Size(); got != 10000+50 {
		t.Errorf("Size = %d, want %d", got, 10000+50)
	}
	// A previously interned key is still resolvable (returns an equal string).
	first := ki.Intern(strconv.Itoa(0))
	if first != "0" {
		t.Errorf("re-intern of key 0 = %q, want %q", first, "0")
	}
}

// --- copyString force-copy path (string_intern.go:25, 60% coverage) ---

func TestCopyString_LargeInput(t *testing.T) {
	// Above maxStringCopyThreshold (8192) the function takes the force-copy
	// branch via []byte conversion; content must be preserved.
	s := strings.Repeat("x", 8193)
	got := copyString(s)
	if got != s {
		t.Error("copyString altered content for large input")
	}
}

// TestKeyIntern_HotCountNoDrift pins the hotKeyCount invariant: the counter
// must track the live hot-entry count even while shard eviction removes hot
// entries (it previously only ever grew). Single-threaded, concentrated on
// one shard so the invariant is exact.
func TestKeyIntern_HotCountNoDrift(t *testing.T) {
	ki := NewKeyIntern()

	// Fill ONE shard past its 204.8KB eviction watermark: pick keys that all
	// hash to the same shard, each ~200 bytes, until the shard has cycled
	// through many evictions while entries were hot.
	target := ki.getShard("seed")
	prefix := strings.Repeat("x", 190)
	inserted := 0
	for i := 0; inserted < 4000; i++ {
		key := prefix + strconv.Itoa(i)
		if ki.getShard(key) != target {
			continue
		}
		_ = ki.Intern(key)
		// Re-intern a few earlier keys to promote them hot before eviction.
		if inserted%8 == 0 && inserted > 16 {
			_ = ki.Intern(prefix + strconv.Itoa(inserted-9))
		}
		inserted++
	}

	live := 0
	ki.hotKeys.Range(func(_, _ any) bool {
		live++
		return true
	})
	count := int(ki.hotKeyCount)
	if count < live-10 || count > live+10 {
		t.Fatalf("hotKeyCount=%d vs live hot entries=%d — counter drifted (pre-fix it only ever grew)", count, live)
	}
}

// TestKeyIntern_TrimCountsOnlyRemovedKeys pins the trimHotCache accounting
// under concurrent promotion/eviction pressure: hotKeyCount must be
// decremented only for keys actually removed and must never go negative.
func TestKeyIntern_TrimCountsOnlyRemovedKeys(t *testing.T) {
	ki := NewKeyIntern()

	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 3000; i++ {
				ki.Intern(string(rune('a'+w)) + strconv.Itoa(i))
			}
		}(w)
	}
	wg.Wait()

	if got := atomic.LoadInt64(&ki.hotKeyCount); got < 0 {
		t.Fatalf("hotKeyCount = %d, want >= 0 (double-decrement regression)", got)
	}
}

// TestKeyInternEvictShardLocked exercises the shard evictor directly: half
// the entries are removed, size accounting follows, and empty shards report
// false.
func TestKeyInternEvictShardLocked(t *testing.T) {
	ki := NewKeyIntern()

	// Empty shard: nothing to evict.
	empty := ki.getShard("empty-shard-probe")
	empty.mu.Lock()
	if ki.evictShardLocked(empty) {
		empty.mu.Unlock()
		t.Fatal("evictShardLocked on empty shard returned true")
	}
	empty.mu.Unlock()

	// Populate one shard with 10 tracked entries.
	shard := ki.getShard("seed")
	shard.mu.Lock()
	for i := range 10 {
		k := fmt.Sprintf("key-%02d", i)
		shard.strings[k] = k
		shard.size += int64(len(k))
	}
	sizeBefore := shard.size

	evicted := ki.evictShardLocked(shard)
	shard.mu.Unlock()

	if !evicted {
		t.Fatal("evictShardLocked on populated shard returned false")
	}
	shard.mu.RLock()
	defer shard.mu.RUnlock()
	if got := len(shard.strings); got != 5 {
		t.Errorf("shard retained %d entries, want 5 (half of 10)", got)
	}
	if shard.size >= sizeBefore || shard.size <= 0 {
		t.Errorf("shard.size = %d after eviction, want in (0, %d)", shard.size, sizeBefore)
	}
	// AD-002 (m6): the former shard.evictions counter (written, never read)
	// is gone; eviction is asserted via the retained-entry count above.
}
