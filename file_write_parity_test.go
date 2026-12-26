//go:build unix

package json

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestSaveToFile_UnwritableTargetRejected pins the os.WriteFile parity probe in
// atomicWriteFile (AUDIT-002): the bare rename needed only DIRECTORY write permission and
// would silently replace an unwritable/foreign-owned target — swapping the inode and
// changing its owner/ACL where os.WriteFile refuses with EACCES. The O_WRONLY probe must
// reject such a target with a permission-class error and leave the file byte-identical.
func TestSaveToFile_UnwritableTargetRejected(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "immutable.json")
	original := `{"original":true}`
	if err := os.WriteFile(target, []byte(original), 0o444); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	// Restore writability at cleanup: t.TempDir removal must not race the read-only bit.
	t.Cleanup(func() { _ = os.Chmod(target, 0o644) })

	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	err = p.SaveToFile(target, map[string]any{"replacement": true})
	if err == nil {
		t.Fatal("SaveToFile on a read-only target must fail (os.WriteFile parity probe)")
	}
	if !errors.Is(err, syscall.EACCES) {
		t.Errorf("err = %v, want the EACCES permission class (errors.Is)", err)
	}
	data, rerr := os.ReadFile(target)
	if rerr != nil {
		t.Fatalf("read back: %v", rerr)
	}
	if string(data) != original {
		t.Errorf("target was modified: %q, want %q", data, original)
	}
}

// TestSaveToFile_WritableTargetStillWrites pins the probe's ALLOW side: a writable target
// in a writable directory must still be atomically replaced — the probe narrows the
// os.WriteFile parity gap without breaking the normal write path.
func TestSaveToFile_WritableTargetStillWrites(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "data.json")
	if err := os.WriteFile(target, []byte(`{"old":1}`), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	if err := p.SaveToFile(target, map[string]any{"new": 2}); err != nil {
		t.Fatalf("SaveToFile = %v, want success", err)
	}
	data, rerr := os.ReadFile(target)
	if rerr != nil {
		t.Fatalf("read back: %v", rerr)
	}
	if !strings.Contains(string(data), `"new"`) {
		t.Errorf("target = %s, want the replaced document", data)
	}
}

// TestSaveToFile_FifoTargetRejected pins the write path's REGULAR-FILE gate: an existing
// non-regular target (a writer-less FIFO is the canonical case) previously reached the
// O_WRONLY parity probe, which BLOCKS inside open(2) until a reader appears — a hang-DoS
// the read path already rejects twice. The gate must fail closed before any open; a
// regression fails under the deadline instead of hanging the suite.
func TestSaveToFile_FifoTargetRejected(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe.json")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}

	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	done := make(chan error, 1)
	go func() { done <- p.SaveToFile(fifo, map[string]any{"x": 1}) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("SaveToFile on a FIFO target must fail (regular-file gate)")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SaveToFile on a writer-less FIFO blocked — the regular-file gate is missing")
	}
	// The FIFO itself must be untouched (rejected before any rename).
	fi, serr := os.Stat(fifo)
	if serr != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("target after rejected write = %v, %v, want the FIFO intact", fi, serr)
	}
}
