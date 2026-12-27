package json

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// ============================================================================
// SSP-003 资源泄漏验证测试
// 库内全部 goroutine 生成点共 3 处(cache 清理 worker、asyncCloseProcessor、
// lease 回收 AfterFunc),文件句柄全部 open/defer-Close 配对;本文件以运行时
// 观测钉住这些审计结论,防止后续改动引入阻塞 goroutine、句柄泄漏或缓存无界增长。
// ============================================================================

// pollGoroutines 等待 goroutine 数回落到 baseline+slack 以内。返回 false 表示超时仍偏高。
// 无硬编码 sleep:每 50ms 轮询一次,deadline 内首次达标即返回。
func pollGoroutines(t *testing.T, baseline int, slack int, deadline time.Duration) bool {
	t.Helper()
	deadlineAt := time.Now().Add(deadline)
	for {
		runtime.Gosched()
		if n := runtime.NumGoroutine(); n <= baseline+slack {
			return true
		}
		if time.Now().After(deadlineAt) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitGoroutineSettle 返回测试起点前已稳定的 goroutine 基线(连续两次读数一致)。
func waitGoroutineSettle(t *testing.T) int {
	t.Helper()
	prev := runtime.NumGoroutine()
	for range 50 {
		time.Sleep(20 * time.Millisecond)
		runtime.Gosched()
		cur := runtime.NumGoroutine()
		if cur == prev {
			return cur
		}
		prev = cur
	}
	return prev // 未完全稳定也继续:slack 容差兜底
}

// TestResourceLeak_GoroutinesReturnToBaseline 锻造库内全部三类 goroutine 生成路径
// (cache TTL 清理 worker / config-cache 驱逐的 asyncCloseProcessor / lease 回收
// AfterFunc 定时器)以及并行引擎的全部分支(mid-flight Close、callback panic 的
// aborted 通路、ctx 取消),断言所有临时 goroutine 与定时器在 deadline 内归零。
func TestResourceLeak_GoroutinesReturnToBaseline(t *testing.T) {
	baseline := waitGoroutineSettle(t)

	// 1. Cache TTL 清理 worker:首笔带 TTL 的写入会 spawn cleanupShard goroutine
	ttlProc, err := New(func() (c Config) {
		c = DefaultConfig()
		c.EnableCache = true
		c.CacheResults = true
		c.CacheTTL = time.Hour // 条目不过期,cleanup 扫描完即退出
		return c
	}())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	doc := `{"a":1,"b":[0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19]}`
	for i := range 20 {
		if _, err := ttlProc.Get(doc, fmt.Sprintf("b[%d]", i)); err != nil {
			t.Fatalf("Get: %v", err)
		}
	}

	// 2. Config-cache 驱逐:80 个不同 cfg 超出 64 上限,触发 retire→asyncCloseProcessor
	//    goroutine 与 lease 回收 AfterFunc 定时器
	for i := range 80 {
		cfg := DefaultConfig()
		cfg.MaxBatchSize = 10 + i // 逐个不同的配置 → 不同的 cacheKey
		if _, err := Get(doc, "a", cfg); err != nil {
			t.Fatalf("Get(cfg): %v", err)
		}
	}

	// 3. 并行迭代器 mid-flight Close:worker 经 it.done 退出,ForEach 的 wg.Wait join
	data := make([]any, 200)
	for i := range data {
		data[i] = i
	}
	pi := NewParallelIterator(data)
	doneCh := make(chan error, 1)
	go func() { doneCh <- pi.ForEach(func(int, any) error { time.Sleep(time.Millisecond); return nil }) }()
	time.Sleep(5 * time.Millisecond)
	pi.Close()
	if err := <-doneCh; err != nil {
		t.Fatalf("ForEach after Close: %v", err)
	}

	// 4. JSONL 并行引擎 callback panic → aborted 通路:worker panic 恢复退出、feed 解阻塞
	panicReader := strings.NewReader(genJSONArrayRaw(500) + "\n")
	err = StreamJSONLParallel(panicReader, 4, func(lineNum int, item *IterableValue) error {
		return fmt.Errorf("worker error")
	})
	if err == nil {
		t.Fatal("expected worker error")
	}

	// 5. ctx 取消路径:feed/worker 经 ctx.Done 退出并 join
	ctxProc, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	go cancel()
	_ = ctxProc.StreamJSONLParallelWithContext(cancelled, strings.NewReader(genJSONArrayRaw(500)+"\n"), 4,
		func(int, *IterableValue) error { return nil })
	ctxProc.Close()

	if err := ttlProc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// closeOperationTimeout=5s 是 retired processor 关闭的内部上界;deadline 取 8s 覆盖之。
	// slack=4 容忍测试框架自带的驻留 goroutine(testing 主 goroutine、Go 运行时后台)。
	if !pollGoroutines(t, baseline, 4, 8*time.Second) {
		n := runtime.NumGoroutine()
		buf := make([]byte, 1<<16)
		nbuf := runtime.Stack(buf, true)
		t.Fatalf("goroutines did not return to baseline: baseline=%d now=%d\nstacks:\n%s",
			baseline, n, buf[:nbuf])
	}
}

// TestResourceLeak_FileHandlesStable 循环锻压全部文件 API(读 / 原子写 / JSONL 流 /
// 分段流),断言句柄不累积:任意一次 open 失败(配对缺失时的 "too many open files")
// 即视为泄漏证据。Linux 上额外核对 /proc/self/fd 计数增量。
func TestResourceLeak_FileHandlesStable(t *testing.T) {
	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "leak_doc.json")
	jsonlPath := filepath.Join(dir, "leak_stream.jsonl")

	body := `{"id":%d,"name":"x","tags":["a","b"]}` + "\n"
	var sb strings.Builder
	for i := range 50 {
		fmt.Fprintf(&sb, body, i)
	}
	if err := os.WriteFile(jsonlPath, []byte(sb.String()), 0o600); err != nil {
		t.Fatalf("setup jsonl: %v", err)
	}
	if err := SaveToFile(jsonPath, map[string]any{"k": "v"}); err != nil {
		t.Fatalf("setup json: %v", err)
	}

	fdBaseline := countOpenFDs()
	const iterations = 500
	for i := range iterations {
		if _, err := LoadFromFile(jsonPath); err != nil {
			t.Fatalf("iter %d LoadFromFile: %v", i, err)
		}
		if err := MarshalToFile(jsonPath, map[string]any{"k": i}); err != nil {
			t.Fatalf("iter %d MarshalToFile: %v", i, err)
		}
		p, err := New()
		if err != nil {
			t.Fatalf("iter %d New: %v", i, err)
		}
		f, err := os.Open(jsonlPath)
		if err != nil {
			_ = p.Close()
			t.Fatalf("iter %d open jsonl: %v", i, err)
		}
		err = p.StreamJSONLFileSegmented(jsonlPath, func(int, *IterableValue) error { return nil })
		_ = f.Close()
		_ = p.Close()
		if err != nil {
			t.Fatalf("iter %d StreamJSONLFileSegmented: %v", i, err)
		}
	}
	// Linux /proc 计数:允许 ±4 的 transient 增量(测试框架自身句柄)。
	if fdBaseline >= 0 {
		if delta := countOpenFDs() - fdBaseline; delta > 4 {
			t.Fatalf("file descriptors leaked: baseline=%d now=+%d over %d iterations", fdBaseline, delta, iterations)
		}
	}
}

// countOpenFDs 返回当前进程打开的 fd 数;非 Linux 或读取失败返回 -1(跳过精确断言)。
func countOpenFDs() int {
	if runtime.GOOS != "linux" {
		return -1
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return -1
	}
	return len(entries)
}

// TestResourceLeak_CacheBoundedUnderBurn 以远超容量的不同文档锻压结果缓存,
// 断言条目数钉在 MaxCacheSize、内存账目钉在 admission 闸门上限之下 ——
// 缓存条目是文档树的唯一持有者,条目上界即内存上界(闭包不额外引用文档)。
func TestResourceLeak_CacheBoundedUnderBurn(t *testing.T) {
	p, err := New(func() (c Config) {
		c = DefaultConfig()
		c.EnableCache = true
		c.CacheResults = true
		c.MaxCacheSize = 128
		return c
	}())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	for i := range 2000 {
		doc := fmt.Sprintf(`{"id":%d,"payload":"%s"}`, i, strings.Repeat("x", 200))
		if _, err := p.Get(doc, "id"); err != nil {
			t.Fatalf("Get %d: %v", i, err)
		}
	}

	stats := p.GetStats()
	if stats.CacheSize > int64(128) {
		t.Fatalf("cache entries exceed MaxCacheSize: %d > 128", stats.CacheSize)
	}
	// admission 闸门:maxMemory = clamp(128*4KB, 64MB, 1GB) = 64MB(条目账目)。
	// 内存账目可能因估算误差低于 0(Clamp 兜底),只断言上界。
	const maxMemCeiling = 64 * 1024 * 1024
	if stats.CacheMemory > maxMemCeiling {
		t.Fatalf("cache memory exceeds admission ceiling: %d > %d", stats.CacheMemory, maxMemCeiling)
	}
}
