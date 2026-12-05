package internal

// SP-001 身份哈希基准与性质测试：HashStringIdentity（runtime memhash）
// 对比 FNV-1a 逐块乘法链——缓存键全文档扫描的 CPU 主热点（pprof ~30%）。

import (
	"strings"
	"testing"
)

// TestHashStringIdentityProperties 性质校验：同输入同值（进程内稳定）、
// 空串/短串/长串均可用、抽样内容不同的输入不发生可见碰撞。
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

func benchmarkHash(b *testing.B, hash func(string) uint64) {
	b.Helper()
	// ~3KB 文档（本服务典型响应体量级）——Get 缓存键每调用全扫一遍。
	doc := `{"chart":{"result":[{"meta":{"currency":"USD","symbol":"AAPL","regularMarketPrice":` +
		strings.Repeat("302.15,", 150) + `302.15}}]},"error":null}`
	b.SetBytes(int64(len(doc)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sink = hash(doc)
	}
}

var sink uint64

func BenchmarkHashStringIdentity_3KB(b *testing.B) { benchmarkHash(b, HashStringIdentity) }
func BenchmarkHashStringFNV1a_3KB(b *testing.B)    { benchmarkHash(b, HashStringFNV1a) }
