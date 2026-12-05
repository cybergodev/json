package json

// Segmented JSONL streaming tests (JSONL-001 F1). The tiny per-call JSONLMaxMemory values
// below stay effective through resolveJSONLOptions (checkInt64Clamp only adjusts values <= 0
// or above the max); with the JSONLMaxLineSize floor at 1024 they push the engine
// into its degenerate target=1 mode — one line per segment — which is the strongest forcing
// function for line-number continuity and Break propagation.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// tinySegCfg returns a per-call Config whose memory budget forces
// line-per-segment splitting while still admitting short lines.
func tinySegCfg() Config {
	c := DefaultConfig()
	c.JSONLMaxMemory = 300
	return c
}

func writeSegFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.jsonl")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	return path
}

func TestProcessor_StreamJSONLFileSegmented_SmallFileDelegates(t *testing.T) {
	path := writeSegFile(t, `{"i":1}`+"\n"+`{"i":2}`+"\n")

	p, _ := New()
	defer p.Close()

	var segItems, refItems []any
	var segLines, refLines []int
	if err := p.StreamJSONLFileSegmented(path, func(lineNum int, item *IterableValue) error {
		segItems = append(segItems, item.GetData())
		segLines = append(segLines, lineNum)
		return nil
	}); err != nil {
		t.Fatalf("segmented: %v", err)
	}
	if err := p.StreamJSONLFile(path, func(lineNum int, item *IterableValue) error {
		refItems = append(refItems, item.GetData())
		refLines = append(refLines, lineNum)
		return nil
	}); err != nil {
		t.Fatalf("reference: %v", err)
	}
	if fmt.Sprint(segItems) != fmt.Sprint(refItems) || fmt.Sprint(segLines) != fmt.Sprint(refLines) {
		t.Errorf("delegate mismatch: items %v vs %v, lines %v vs %v", segItems, refItems, segLines, refLines)
	}

	p2, _ := New()
	defer p2.Close()
	before := p2.GetStats().OperationCount
	_ = p2.StreamJSONLFileSegmented(path, func(_ int, _ *IterableValue) error { return nil })
	if after := p2.GetStats().OperationCount; after != before+1 {
		t.Errorf("OperationCount delta = %d, want 1 for the whole call", after-before)
	}
}

func TestProcessor_StreamJSONLFileSegmented_LineContinuity(t *testing.T) {
	content := `{"i":1}` + "\n" +
		"\n" +
		`{"i":2}` + "\n" +
		"# comment\n" +
		`{"i":3}` + "\n" +
		"\n" +
		`{"i":4}` + "\n"
	path := writeSegFile(t, content)

	cfg := tinySegCfg()
	cfg.JSONLSkipComments = true

	p, _ := New()
	defer p.Close()

	var lines []int
	var values []int
	err := p.StreamJSONLFileSegmented(path, func(lineNum int, item *IterableValue) error {
		lines = append(lines, lineNum)
		values = append(values, item.GetInt("i"))
		return nil
	}, cfg)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	// Physical line numbers of the non-skipped lines — blank (2, 6) and comment (4) lines must
	// be COUNTED but never delivered.
	wantLines := []int{1, 3, 5, 7}
	wantValues := []int{1, 2, 3, 4}
	if fmt.Sprint(lines) != fmt.Sprint(wantLines) {
		t.Errorf("line numbers = %v, want %v (continuity must include skipped lines)", lines, wantLines)
	}
	if fmt.Sprint(values) != fmt.Sprint(wantValues) {
		t.Errorf("values = %v, want %v", values, wantValues)
	}
}

func TestProcessor_StreamJSONLFileSegmented_BreakMidSegment(t *testing.T) {
	var sb strings.Builder
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&sb, "{\"i\":%d}\n", i)
	}
	path := writeSegFile(t, sb.String())

	p, _ := New()
	defer p.Close()

	var count int
	var lastLine int
	err := p.StreamJSONLFileSegmented(path, func(lineNum int, item *IterableValue) error {
		count++
		lastLine = lineNum
		if item.GetInt("i") == 3 {
			return item.Break()
		}
		return nil
	}, tinySegCfg())
	if err != nil {
		t.Fatalf("err = %v, want nil (clean Break)", err)
	}
	if count != 3 || lastLine != 3 {
		t.Errorf("delivered %d lines (last %d), want 3 (last 3) — Break must stop the WHOLE stream", count, lastLine)
	}
}

func TestProcessor_StreamJSONLFileSegmented_CallbackErrorAborts(t *testing.T) {
	var sb strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&sb, "{\"i\":%d}\n", i)
	}
	path := writeSegFile(t, sb.String())

	p, _ := New()
	defer p.Close()

	boom := errors.New("boom")
	var count int
	err := p.StreamJSONLFileSegmented(path, func(lineNum int, _ *IterableValue) error {
		count++
		if lineNum == 2 {
			return boom
		}
		return nil
	}, tinySegCfg())
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the callback error verbatim", err)
	}
	if count != 2 {
		t.Errorf("delivered %d lines, want 2", count)
	}
}

func TestProcessor_StreamJSONLFileSegmented_OversizedLine(t *testing.T) {
	// (a) a line longer than the degenerate per-segment target but within the memory budget must
	// be delivered whole with the right number.
	med := `{"pad":"` + strings.Repeat("x", 200) + `"}`
	content := `{"i":1}` + "\n" + med + "\n" + `{"i":3}` + "\n"
	path := writeSegFile(t, content)

	p, _ := New()
	defer p.Close()

	var lines []int
	if err := p.StreamJSONLFileSegmented(path, func(lineNum int, _ *IterableValue) error {
		lines = append(lines, lineNum)
		return nil
	}, tinySegCfg()); err != nil {
		t.Fatalf("err = %v", err)
	}
	if fmt.Sprint(lines) != "[1 2 3]" {
		t.Errorf("lines = %v, want [1 2 3]", lines)
	}

	// (b) a single line longer than the memory budget fails with the same
	// sentinel the serial engine reports for the same cfg.
	big := `{"pad":"` + strings.Repeat("y", 400) + `"}`
	bigPath := writeSegFile(t, big+"\n")
	if err := p.StreamJSONLFileSegmented(bigPath, func(_ int, _ *IterableValue) error { return nil }, tinySegCfg()); !errors.Is(err, ErrSizeLimit) {
		t.Errorf("segmented err = %v, want ErrSizeLimit", err)
	}
	if err := p.StreamJSONL(strings.NewReader(big+"\n"), func(_ int, _ *IterableValue) error { return nil }, tinySegCfg()); !errors.Is(err, ErrSizeLimit) {
		t.Errorf("serial err = %v, want ErrSizeLimit (differential pin)", err)
	}
}

func TestProcessor_StreamJSONLFileSegmented_EdgeShapes(t *testing.T) {
	p, _ := New()
	defer p.Close()

	t.Run("EmptyFile", func(t *testing.T) {
		path := writeSegFile(t, "")
		var n int
		if err := p.StreamJSONLFileSegmented(path, func(_ int, _ *IterableValue) error { n++; return nil }); err != nil {
			t.Fatalf("err = %v", err)
		}
		if n != 0 {
			t.Errorf("delivered %d, want 0", n)
		}
	})

	t.Run("NoTrailingNewline", func(t *testing.T) {
		path := writeSegFile(t, `{"i":1}`+"\n"+`{"i":2}`)
		var lines []int
		if err := p.StreamJSONLFileSegmented(path, func(lineNum int, _ *IterableValue) error {
			lines = append(lines, lineNum)
			return nil
		}, tinySegCfg()); err != nil {
			t.Fatalf("err = %v", err)
		}
		if fmt.Sprint(lines) != "[1 2]" {
			t.Errorf("lines = %v, want [1 2]", lines)
		}
	})

	t.Run("ExactLimitDelegates", func(t *testing.T) {
		content := `{"i":1}` + "\n"
		path := writeSegFile(t, content)
		cfg := DefaultConfig()
		cfg.JSONLMaxMemory = int64(len(content)) // file size == budget → single pass
		var n int
		if err := p.StreamJSONLFileSegmented(path, func(_ int, _ *IterableValue) error { n++; return nil }, cfg); err != nil {
			t.Fatalf("err = %v", err)
		}
		if n != 1 {
			t.Errorf("delivered %d, want 1", n)
		}
	})
}

func TestProcessor_StreamJSONLFileSegmented_PathValidation(t *testing.T) {
	p, _ := New()
	defer p.Close()

	if err := p.StreamJSONLFileSegmented(filepath.Join(t.TempDir(), "missing.jsonl"), func(_ int, _ *IterableValue) error { return nil }); err == nil {
		t.Error("missing file: want open error")
	} else if !strings.Contains(err.Error(), "failed to open file") {
		t.Errorf("err = %v, want open failure", err)
	}

	// Traversal shape is rejected by the shared path validation before open.
	if err := p.StreamJSONLFileSegmented("..\\..\\windows\\system32\\config.jsonl", func(_ int, _ *IterableValue) error { return nil }); err == nil {
		t.Error("traversal path: want rejection")
	} else if !errors.Is(err, ErrSecurityViolation) {
		t.Errorf("err = %v, want ErrSecurityViolation", err)
	}
}

func TestProcessor_StreamJSONLFileSegmented_EndToEnd(t *testing.T) {
	var sb strings.Builder
	sb.Grow(100000 * 120)
	for i := 1; i <= 100000; i++ {
		fmt.Fprintf(&sb, "{\"id\":%d,\"name\":\"user-%d\",\"tags\":[\"a\",\"b\"],\"score\":12.75,\"active\":true}\n", i, i)
	}
	path := writeSegFile(t, sb.String())

	cfg := DefaultConfig()
	cfg.JSONLMaxMemory = 10 * 1024 * 1024 // ~11.5MB input → ≥2 segments

	p, _ := New()
	defer p.Close()

	var count int
	var lastLine int
	var idSum int64
	if err := p.StreamJSONLFileSegmented(path, func(lineNum int, item *IterableValue) error {
		count++
		lastLine = lineNum
		idSum += int64(item.GetInt("id"))
		return nil
	}, cfg); err != nil {
		t.Fatalf("err = %v", err)
	}
	if count != 100000 || lastLine != 100000 {
		t.Errorf("count=%d lastLine=%d, want 100000/100000", count, lastLine)
	}
	if want := int64(100000) * 100001 / 2; idSum != want {
		t.Errorf("idSum=%d, want %d", idSum, want)
	}
}

func TestProcessor_StreamJSONLFileSegmented_PreserveNumbers(t *testing.T) {
	path := writeSegFile(t, `{"price":1.50}`+"\n"+`{"price":2.25}`+"\n"+`{"price":3.00}`+"\n")
	cfg := tinySegCfg()
	cfg.PreserveNumbers = true

	p, _ := New()
	defer p.Close()

	var literals []string
	if err := p.StreamJSONLFileSegmented(path, func(_ int, item *IterableValue) error {
		if n, ok := item.Get("price").(Number); ok {
			literals = append(literals, string(n))
		} else {
			literals = append(literals, fmt.Sprintf("%T", item.Get("price")))
		}
		return nil
	}, cfg); err != nil {
		t.Fatalf("err = %v", err)
	}
	if fmt.Sprint(literals) != "[1.50 2.25 3.00]" {
		t.Errorf("literals = %v, want [1.50 2.25 3.00]", literals)
	}
}

func TestProcessor_StreamJSONLFileSegmented_SecurityScan(t *testing.T) {
	content := `{"i":1}` + "\n" + `{"x":"__proto__"}` + "\n" + `{"i":3}` + "\n"
	path := writeSegFile(t, content)

	cfg := tinySegCfg()
	cfg.JSONLLineSecurityScan = true

	p, _ := New()
	defer p.Close()

	var first int
	err := p.StreamJSONLFileSegmented(path, func(lineNum int, _ *IterableValue) error {
		if first == 0 {
			first = lineNum
		}
		return nil
	}, cfg)
	if !errors.Is(err, ErrSecurityViolation) {
		t.Fatalf("err = %v, want ErrSecurityViolation", err)
	}
	if !strings.Contains(err.Error(), "line 2") {
		t.Errorf("err = %v, want physical line 2 named", err)
	}
	if first != 1 {
		t.Errorf("first delivered = %d, want 1", first)
	}
}

func TestPackageLevel_StreamJSONLFileSegmented(t *testing.T) {
	path := writeSegFile(t, `{"i":1}`+"\n"+`{"i":2}`+"\n")

	var n int
	if err := StreamJSONLFileSegmented(path, func(_ int, _ *IterableValue) error { n++; return nil }); err != nil {
		t.Fatalf("err = %v", err)
	}
	if n != 2 {
		t.Errorf("delivered %d, want 2", n)
	}
}

// TestProcessor_StreamJSONLFileSegmented_MaxJSONSizeNotAppliedToWholeFile pins that the segmented
// engine does NOT inherit the document APIs' whole-file MaxJSONSize gate: a file larger
// than MaxJSONSize (but within the streaming budgets) must stream — the input bound
// is the per-segment JSONLMaxMemory budget, not the document cap.
func TestProcessor_StreamJSONLFileSegmented_MaxJSONSizeNotAppliedToWholeFile(t *testing.T) {
	var sb strings.Builder
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&sb, "{\"i\":%d}\n", i)
	}
	path := writeSegFile(t, sb.String()) // ~200 bytes

	p, _ := New()
	defer p.Close()

	// (a) small-file delegate path with MaxJSONSize far below the file size.
	delegCfg := DefaultConfig()
	delegCfg.MaxJSONSize = 100 // document cap: 100B < file ~200B
	delegCfg.JSONLMaxMemory = 1024
	var nA int
	if err := p.StreamJSONLFileSegmented(path, func(_ int, _ *IterableValue) error { nA++; return nil }, delegCfg); err != nil {
		t.Fatalf("delegate path: %v", err)
	}
	if nA != 20 {
		t.Errorf("delegate path delivered %d, want 20", nA)
	}

	// (b) multi-segment path under the same tiny document cap.
	segCfg := DefaultConfig()
	segCfg.MaxJSONSize = 100
	segCfg.JSONLMaxMemory = 80 // forces segmentation
	var nB int
	if err := p.StreamJSONLFileSegmented(path, func(_ int, _ *IterableValue) error { nB++; return nil }, segCfg); err != nil {
		t.Fatalf("segmented path: %v", err)
	}
	if nB != 20 {
		t.Errorf("segmented path delivered %d, want 20", nB)
	}

	// Contrast: the DOCUMENT file entry still applies the whole-file cap
	// (both file-stream entries skip it — pinned so the divergence stays
	// visible and intentional).
	if _, err := p.LoadFromFile(path, delegCfg); !errors.Is(err, ErrSizeLimit) {
		t.Errorf("LoadFromFile err = %v, want ErrSizeLimit under MaxJSONSize=100", err)
	}

	// The serial file-stream entry skips the cap the same way as segmented.
	var nC int
	if err := p.StreamJSONLFile(path, func(_ int, _ *IterableValue) error { nC++; return nil }, delegCfg); err != nil {
		t.Fatalf("StreamJSONLFile: %v", err)
	}
	if nC != 20 {
		t.Errorf("StreamJSONLFile delivered %d, want 20", nC)
	}
}

// TestProcessor_StreamJSONLFileSegmented_SegmentBudgetRespected pins the per-segment memory
// invariant with a walk long enough to expose segment sizing drift: with a tiny budget every
// segment must stay within it, so a many-line file processes to completion (a mis-sized segment —
// e.g. lengths confused with absolute ends — trips the core's ErrSizeLimit or truncates a line
// well before the file ends).
func TestProcessor_StreamJSONLFileSegmented_SegmentBudgetRespected(t *testing.T) {
	var sb strings.Builder
	for i := 1; i <= 300; i++ {
		fmt.Fprintf(&sb, "{\"i\":%d,\"pad\":\"%06d\"}\n", i, i)
	}
	path := writeSegFile(t, sb.String())

	cfg := DefaultConfig()
	cfg.JSONLMaxMemory = 120 // ~22 bytes/line → per-line segments, 300 of them

	p, _ := New()
	defer p.Close()

	var count, lastLine int
	if err := p.StreamJSONLFileSegmented(path, func(lineNum int, item *IterableValue) error {
		count++
		lastLine = lineNum
		if got := item.GetInt("i"); got != lineNum {
			t.Errorf("line %d carries i=%d (misalignment)", lineNum, got)
		}
		return nil
	}, cfg); err != nil {
		t.Fatalf("err = %v", err)
	}
	if count != 300 || lastLine != 300 {
		t.Errorf("count=%d lastLine=%d, want 300/300", count, lastLine)
	}
}

// TestProcessor_StreamJSONLParallelFileSegmented_SmallFileDelegates pins the parallel variant's
// delegate path: identical delivery and line numbers to StreamJSONLParallel on a small file.
func TestProcessor_StreamJSONLParallelFileSegmented_SmallFileDelegates(t *testing.T) {
	path := writeSegFile(t, `{"i":1}`+"\n"+`{"i":2}`+"\n"+`{"i":3}`+"\n")
	p, _ := New()
	defer p.Close()

	var mu sync.Mutex
	var lines []int
	if err := p.StreamJSONLParallelFileSegmented(context.Background(), path, 2, func(lineNum int, _ *IterableValue) error {
		mu.Lock()
		lines = append(lines, lineNum)
		mu.Unlock()
		return nil
	}); err != nil {
		t.Fatalf("err = %v", err)
	}
	sort.Ints(lines)
	if fmt.Sprint(lines) != "[1 2 3]" {
		t.Errorf("lines = %v, want [1 2 3]", lines)
	}
}

// TestProcessor_StreamJSONLParallelFileSegmented_LineContinuity pins
// continuous physical line numbers across segments on the parallel variant.
func TestProcessor_StreamJSONLParallelFileSegmented_LineContinuity(t *testing.T) {
	content := `{"i":1}` + "\n" + "\n" + `{"i":2}` + "\n" + "# c\n" + `{"i":3}` + "\n"
	path := writeSegFile(t, content)

	cfg := tinySegCfg()
	cfg.JSONLSkipComments = true

	p, _ := New()
	defer p.Close()

	var mu sync.Mutex
	got := make(map[int]int)
	if err := p.StreamJSONLParallelFileSegmented(context.Background(), path, 3, func(lineNum int, item *IterableValue) error {
		mu.Lock()
		got[lineNum] = item.GetInt("i")
		mu.Unlock()
		return nil
	}, cfg); err != nil {
		t.Fatalf("err = %v", err)
	}
	want := map[int]int{1: 1, 3: 2, 5: 3}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("delivered %v, want %v (skipped lines 2/4 counted, never delivered)", got, want)
	}
}

// TestProcessor_StreamJSONLParallelFileSegmented_BreakAndError pin Break's
// whole-stream stop and verbatim callback-error propagation.
func TestProcessor_StreamJSONLParallelFileSegmented_BreakAndError(t *testing.T) {
	var sb strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&sb, "{\"i\":%d}\n", i)
	}
	path := writeSegFile(t, sb.String())
	p, _ := New()
	defer p.Close()

	var count int64
	if err := p.StreamJSONLParallelFileSegmented(context.Background(), path, 2, func(_ int, item *IterableValue) error {
		atomic.AddInt64(&count, 1)
		if item.GetInt("i") == 2 {
			return item.Break()
		}
		return nil
	}, tinySegCfg()); err != nil {
		t.Fatalf("Break: err = %v, want nil", err)
	}
	if c := atomic.LoadInt64(&count); c >= 30 {
		t.Errorf("Break: delivered %d lines, want early stop", c)
	}

	boom := errors.New("boom")
	count = 0
	err := p.StreamJSONLParallelFileSegmented(context.Background(), path, 2, func(lineNum int, _ *IterableValue) error {
		atomic.AddInt64(&count, 1)
		if lineNum == 2 {
			return boom
		}
		return nil
	}, tinySegCfg())
	if !errors.Is(err, boom) {
		t.Errorf("error propagation: err = %v, want boom verbatim", err)
	}
}

// TestProcessor_StreamJSONLParallelFileSegmented_CtxCancelled pins that a pre-cancelled context
// surfaces ctx.Err() rather than hanging or panicking across the multi-segment walk.
func TestProcessor_StreamJSONLParallelFileSegmented_CtxCancelled(t *testing.T) {
	var sb strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&sb, "{\"i\":%d}\n", i)
	}
	path := writeSegFile(t, sb.String())
	p, _ := New()
	defer p.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := p.StreamJSONLParallelFileSegmented(ctx, path, 2, func(_ int, _ *IterableValue) error { return nil }, tinySegCfg())
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

// TestProcessor_StreamJSONLParallelFileSegmented_PackageMirror pins the package-level wrapper.
func TestProcessor_StreamJSONLParallelFileSegmented_PackageMirror(t *testing.T) {
	path := writeSegFile(t, `{"i":1}`+"\n"+`{"i":2}`+"\n")
	// Parallel callbacks run on workers concurrently — the counter must be atomic (the callback
	// contract requires goroutine safety).
	var n int64
	if err := StreamJSONLParallelFileSegmented(context.Background(), path, 2, func(_ int, _ *IterableValue) error {
		atomic.AddInt64(&n, 1)
		return nil
	}); err != nil {
		t.Fatalf("err = %v", err)
	}
	if atomic.LoadInt64(&n) != 2 {
		t.Errorf("delivered %d, want 2", atomic.LoadInt64(&n))
	}
}

// TestProcessor_StreamJSONLParallelFileSegmented_ConcurrentBreak exercises the Break-capture flag
// under concurrent Breaks (every line breaks, 4 workers) and pins the behavior: nil error, early
// stop, repeatable. The flag's atomicity is required by the memory model (workers write it
// with no ordering edge); note the race detector's power here is probabilistic — a negative
// control with a plain bool printed zero warnings in one run, so this test pins behavior
// and best-effort race coverage, not proof.
func TestProcessor_StreamJSONLParallelFileSegmented_ConcurrentBreak(t *testing.T) {
	var sb strings.Builder
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&sb, "{\"i\":%d}\n", i)
	}
	path := writeSegFile(t, sb.String())

	p, _ := New()
	defer p.Close()

	var count int64
	for range 5 {
		atomic.StoreInt64(&count, 0)
		err := p.StreamJSONLParallelFileSegmented(context.Background(), path, 4, func(_ int, item *IterableValue) error {
			atomic.AddInt64(&count, 1)
			return item.Break() // every line breaks
		}, tinySegCfg())
		if err != nil {
			t.Fatalf("round: err = %v, want nil (Break stops with nil)", err)
		}
		if c := atomic.LoadInt64(&count); c >= 40 {
			t.Errorf("delivered %d lines, want early stop", c)
		}
	}
}
