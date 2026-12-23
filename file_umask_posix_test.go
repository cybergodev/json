//go:build unix

package json

import (
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
)

// C2: applyUmaskToMode previously ran the Umask(0)/restore dance on every write; two concurrent
// writers could interleave so a restore reinstated the transient 0 — permanently zeroing the
// process umask. The once-only snapshot must keep concurrent calls consistent AND leave the
// process umask intact.
func TestAD002_R2_C2_ConcurrentUmaskSnapshotKeepsProcessUmask(t *testing.T) {
	original := syscall.Umask(0)
	defer syscall.Umask(original)

	const workers = 64
	mode := os.FileMode(0o666)
	want := mode &^ os.FileMode(original)

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := applyUmaskToMode(mode); got != want {
				t.Errorf("applyUmaskToMode(0o666) = %#o, want %#o", got, want)
			}
		}()
	}
	wg.Wait()

	if after := syscall.Umask(0); after != original {
		syscall.Umask(original)
		t.Fatalf("process umask corrupted by concurrent writers: got %#o, want %#o", after, original)
	}
}

// M3: atomicWriteFile masked PRESERVED permissions through the umask too — an existing 0666
// file silently became 0644 after SaveToFile (umask 022), contradicting the documented
// "existing file permissions are preserved" / os.WriteFile-parity contract. umask now applies
// to the NEW-file mode only.
func TestAD002_R2_M3_ExistingFilePermsNotMaskedByUmask(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)

	dir := t.TempDir()

	// Existing file: permissions preserved verbatim (os.WriteFile parity).
	target := filepath.Join(dir, "existing.json")
	if err := os.WriteFile(target, []byte("old"), 0o666); err != nil {
		t.Fatal(err)
	}
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.SaveToFile(target, `{"a":1}`); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o666 {
		t.Fatalf("existing-file permissions were re-masked: got %#o, want 666", fi.Mode().Perm())
	}

	// Control: a NEW file still gets the configured mode through the umask (0666 &^ 022 = 0644).
	fresh := filepath.Join(dir, "fresh.json")
	p2, err := New(Config{SaveFileMode: 0o666})
	if err != nil {
		t.Fatal(err)
	}
	if err := p2.SaveToFile(fresh, `{"a":1}`); err != nil {
		t.Fatal(err)
	}
	fi2, err := os.Stat(fresh)
	if err != nil {
		t.Fatal(err)
	}
	if fi2.Mode().Perm() != 0o644 {
		t.Fatalf("new-file mode not masked through umask: got %#o, want 644", fi2.Mode().Perm())
	}
}
