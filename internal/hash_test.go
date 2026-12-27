package internal

import (
	"strings"
	"testing"
)

// TestHashStringIdentityProperties 性质校验：HashStringIdentity（runtime memhash，缓存键全
// 文档扫描的 CPU 主热点，pprof ~30%）同输入同值（进程内稳定）、空串/短串/长串均可用、
// 抽样内容不同的输入不发生可见碰撞。
func TestHashStringIdentityProperties(t *testing.T) {
	h1 := HashStringIdentity("")
	h2 := HashStringIdentity("")
	if h1 != h2 {
		t.Fatalf("same input must hash identically: %d != %d", h1, h2)
	}
	if HashStringIdentity("a") == HashStringIdentity("b") {
		t.Fatal("distinct single bytes must differ")
	}
	seen := make(map[uint64]string)
	for i := 0; i < 1000; i++ {
		s := strings.Repeat("x", i%97) + string(rune('a'+i%26)) + strings.Repeat("y", i%31)
		h := HashStringIdentity(s)
		if prev, dup := seen[h]; dup && prev != s {
			t.Fatalf("unexpected collision between %q and %q", prev, s)
		}
		seen[h] = s
	}
}

func benchmarkHashIdentity(b *testing.B, hash func(string) uint64) {
	b.Helper()
	// ~3KB 文档（本服务典型响应体量级）——Get 缓存键每调用全扫一遍。
	doc := `{"chart":{"result":[{"meta":{"currency":"USD","symbol":"AAPL","regularMarketPrice":` +
		strings.Repeat("302.15,", 150) + `302.15}}]},"error":null}`
	b.SetBytes(int64(len(doc)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		identityHashSink = hash(doc)
	}
}

// identityHashSink 防止基准编译器消除被测调用。
var identityHashSink uint64

// TestHashUint64 tests the HashUint64 function
func TestHashUint64(t *testing.T) {
	tests := []struct {
		name string
		h    uint64
		v    uint64
	}{
		{"zero values", 0, 0},
		{"zero hash value", FNVOffsetBasis, 0},
		{"non-zero values", FNVOffsetBasis, 12345},
		{"max uint64", FNVOffsetBasis, ^uint64(0)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := HashUint64(tt.h, tt.v)
			// Verify deterministic behavior
			result2 := HashUint64(tt.h, tt.v)
			if result != result2 {
				t.Errorf("HashUint64 is not deterministic: %d != %d", result, result2)
			}
			// Different values should produce different results
			if tt.v != 0 {
				result3 := HashUint64(tt.h, tt.v+1)
				if result == result3 {
					t.Errorf("HashUint64 collision for %d and %d", tt.v, tt.v+1)
				}
			}
		})
	}
}

// TestHashBool tests the HashBool function
func TestHashBool(t *testing.T) {
	h := FNVOffsetBasis

	resultTrue := HashBool(h, true)
	resultFalse := HashBool(h, false)

	// True and false should produce different hashes
	if resultTrue == resultFalse {
		t.Errorf("HashBool(true) == HashBool(false): both = %d", resultTrue)
	}

	// Verify the actual values
	// true: h ^= 1, then *= FNVPrime
	expectedTrue := (h ^ 1) * FNVPrime
	if resultTrue != expectedTrue {
		t.Errorf("HashBool(true) = %d, want %d", resultTrue, expectedTrue)
	}

	// false: h ^= 0xFF, then *= FNVPrime
	expectedFalse := (h ^ 0xFF) * FNVPrime
	if resultFalse != expectedFalse {
		t.Errorf("HashBool(false) = %d, want %d", resultFalse, expectedFalse)
	}
}

// TestHashInt tests the HashInt function
func TestHashInt(t *testing.T) {
	tests := []struct {
		name string
		h    uint64
		v    int
	}{
		{"zero", FNVOffsetBasis, 0},
		{"positive", FNVOffsetBasis, 42},
		{"negative", FNVOffsetBasis, -42},
		{"large positive", FNVOffsetBasis, 1000000},
		{"large negative", FNVOffsetBasis, -1000000},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := HashInt(tt.h, tt.v)
			// HashInt should delegate to HashUint64
			expected := HashUint64(tt.h, uint64(tt.v))
			if result != expected {
				t.Errorf("HashInt(%d) = %d, want %d", tt.v, result, expected)
			}
		})
	}
}

// TestHashInt64 tests the HashInt64 function
func TestHashInt64(t *testing.T) {
	tests := []struct {
		name string
		h    uint64
		v    int64
	}{
		{"zero", FNVOffsetBasis, 0},
		{"positive", FNVOffsetBasis, 42},
		{"negative", FNVOffsetBasis, -42},
		{"max int64", FNVOffsetBasis, int64(1<<63 - 1)},
		{"min int64", FNVOffsetBasis, int64(-1 << 63)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := HashInt64(tt.h, tt.v)
			// HashInt64 should delegate to HashUint64
			expected := HashUint64(tt.h, uint64(tt.v))
			if result != expected {
				t.Errorf("HashInt64(%d) = %d, want %d", tt.v, result, expected)
			}
		})
	}
}

// TestHashString tests the HashString function
func TestHashString(t *testing.T) {
	tests := []struct {
		name string
		h    uint64
		s    string
	}{
		{"empty string", FNVOffsetBasis, ""},
		{"single char", FNVOffsetBasis, "a"},
		{"short string", FNVOffsetBasis, "hello"},
		{"long string", FNVOffsetBasis, "this is a longer string for testing"},
		{"unicode", FNVOffsetBasis, "hello world"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := HashString(tt.h, tt.s)
			// Verify deterministic behavior
			result2 := HashString(tt.h, tt.s)
			if result != result2 {
				t.Errorf("HashString is not deterministic: %d != %d", result, result2)
			}
		})
	}

	// Different strings should produce different results
	h := FNVOffsetBasis
	if HashString(h, "abc") == HashString(h, "def") {
		t.Error("HashString collision for different strings")
	}
}

// TestHashStringFNV1a tests the HashStringFNV1a function
func TestHashStringFNV1a(t *testing.T) {
	tests := []struct {
		name string
		s    string
	}{
		{"empty string", ""},
		{"single char", "a"},
		{"hello world", "hello world"},
		{"numbers", "12345"},
		{"special chars", "!@#$%^&*()"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := HashStringFNV1a(tt.s)
			// Verify deterministic behavior
			result2 := HashStringFNV1a(tt.s)
			if result != result2 {
				t.Errorf("HashStringFNV1a is not deterministic")
			}
		})
	}

	// Distinct inputs must hash differently (determinism alone would pass a constant function).
	if HashStringFNV1a("a") == HashStringFNV1a("b") {
		t.Error("HashStringFNV1a produced identical hashes for distinct inputs")
	}
}

// TesthashBytesFNV1aTestRef tests the hashBytesFNV1aTestRef function
func TestHashBytesFNV1aTestRef(t *testing.T) {
	tests := []struct {
		name string
		b    []byte
	}{
		{"empty", []byte{}},
		{"single byte", []byte{0x41}},
		{"multiple bytes", []byte("hello")},
		{"binary data", []byte{0x00, 0x01, 0x02, 0xFF, 0xFE}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := hashBytesFNV1aTestRef(tt.b)
			// Verify deterministic behavior
			result2 := hashBytesFNV1aTestRef(tt.b)
			if result != result2 {
				t.Errorf("hashBytesFNV1aTestRef is not deterministic")
			}
		})
	}

	// Distinct inputs must hash differently.
	if hashBytesFNV1aTestRef([]byte{0x41}) == hashBytesFNV1aTestRef([]byte{0x42}) {
		t.Error("hashBytesFNV1aTestRef produced identical hashes for distinct inputs")
	}
}

// TesthashBytesFNV1aTestRef_StringBytesParity pins a hash-parity invariant:
// hashBytesFNV1aTestRef and HashStringFNV1a must agree byte-for-byte at every
// length — the fast path (<16) and the 8-byte batch loop (>=16) included —
// because both feed the same shard selection for one intern table.
func TestHashBytesFNV1aTestRef_StringBytesParity(t *testing.T) {
	base := []byte("parity-check-across-the-16-byte-boundary!!")
	for n := 0; n <= len(base); n++ {
		b := base[:n]
		want := HashStringFNV1a(string(b))
		if got := hashBytesFNV1aTestRef(b); got != want {
			t.Errorf("length %d: hashBytesFNV1aTestRef = %#x, HashStringFNV1a = %#x (must match)", n, got, want)
		}
	}
}

// TesthashBytesFNV1aTestRef_LengthClasses groups the inputs by the branch they
// exercise (small fast path, one full 8-byte word, batch loop plus remainder)
// and asserts distinct inputs stay distinct across the branch boundary.
func TestHashBytesFNV1aTestRef_LengthClasses(t *testing.T) {
	cases := []struct {
		name string
		b    []byte
	}{
		{"empty", []byte{}},
		{"single byte", []byte{0x41}},
		{"binary data", []byte{0x00, 0x01, 0x02, 0xFF, 0xFE}},
		{"fifteen bytes", []byte("0123456789abcde")},
		{"sixteen bytes", []byte("0123456789abcdef")},
		{"seventeen bytes", []byte("0123456789abcdefg")},
		{"one full word", []byte("12345678")},
		{"word plus remainder", []byte("123456789")},
	}
	seen := make(map[uint64]string, len(cases))
	for _, tt := range cases {
		h := hashBytesFNV1aTestRef(tt.b)
		if other, dup := seen[h]; dup {
			t.Errorf("hash collision between %q and %q (%#x)", tt.name, other, h)
		}
		seen[h] = tt.name
	}
}

// Benchmark tests
func BenchmarkHashUint64(b *testing.B) {
	h := FNVOffsetBasis
	for i := 0; i < b.N; i++ {
		h = HashUint64(h, uint64(i))
	}
}

func BenchmarkHashBool(b *testing.B) {
	h := FNVOffsetBasis
	for i := 0; i < b.N; i++ {
		h = HashBool(h, i%2 == 0)
	}
}

func BenchmarkHashString(b *testing.B) {
	s := "test string for benchmarking"
	h := FNVOffsetBasis
	for i := 0; i < b.N; i++ {
		h = HashString(h, s)
	}
}

func BenchmarkHashStringFNV1a(b *testing.B) {
	s := "test string for benchmarking"
	for i := 0; i < b.N; i++ {
		_ = HashStringFNV1a(s)
	}
}

// fast-line 身份哈希基准：HashStringIdentity（runtime memhash）对比 FNV-1a 逐块乘法链。
func BenchmarkHashStringIdentity_3KB(b *testing.B) { benchmarkHashIdentity(b, HashStringIdentity) }
func BenchmarkHashStringFNV1a_3KB(b *testing.B)    { benchmarkHashIdentity(b, HashStringFNV1a) }

// hashBytesFNV1aTestRef is the former internal.HashBytesFNV1a, kept here as the test-only
// reference implementation: the production copy had no caller outside tests, and every
// HashStringFNV1a change had to be mirrored into it under a MUST-match constraint. The
// parity tests pin HashStringFNV1a against THIS reference instead.
func hashBytesFNV1aTestRef(b []byte) uint64 {
	h := FNVOffsetBasis
	n := len(b)

	// Fast path for small inputs — identical arithmetic to HashStringFNV1a's
	if n < 16 {
		for i := 0; i < n; i++ {
			h ^= uint64(b[i])
			h *= FNVPrime
		}
		return h
	}

	// Process 8 bytes at a time with batch loading
	for i := 0; i < n-7; i += 8 {
		h ^= uint64(b[i]) | uint64(b[i+1])<<8 | uint64(b[i+2])<<16 | uint64(b[i+3])<<24 |
			uint64(b[i+4])<<32 | uint64(b[i+5])<<40 | uint64(b[i+6])<<48 | uint64(b[i+7])<<56
		h *= FNVPrime
	}

	// Handle remaining bytes
	for i := (n / 8) * 8; i < n; i++ {
		h ^= uint64(b[i])
		h *= FNVPrime
	}

	return h
}
