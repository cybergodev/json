//go:build windows

package json

import (
	"fmt"
	"os"
)

// openLeafFile opens the already-symlink-resolved leaf of a validated read path.
// Windows counterpart of file_leaf_open_unix.go: Windows exposes no O_NOFOLLOW analog
// through os.OpenFile, so the leaf-swap TOCTOU window is closed here by post-open
// identity verification — Lstat the leaf, open, then require the opened handle to name
// the same file the Lstat saw (os.SameFile compares volume-serial + file ID). os.Open
// follows a race-swapped symlink, but the followed target's file ID never equals the
// reparse point's, so the swap fails this open the same way POSIX O_NOFOLLOW fails it
// with ELOOP. The pre-open Lstat gate, the post-open regular-file gate, and the
// per-attempt parent pin in openValidatedFile remain the other backstops.
func openLeafFile(resolved string) (*os.File, error) {
	leaf, lerr := os.Lstat(resolved)
	if lerr != nil {
		return nil, lerr
	}
	f, err := os.Open(resolved)
	if err != nil {
		return nil, err
	}
	// Fail-closed identity check (the O_NOFOLLOW emulation): f.Stat reads the handle's
	// target — a swapped-in symlink names a different file ID than the Lstat'd leaf.
	fstat, serr := f.Stat()
	if serr != nil || !os.SameFile(leaf, fstat) {
		_ = f.Close() // best-effort cleanup; the caller sees the security error
		return nil, fmt.Errorf("read target changed during open (possible symlink race): %w", ErrSecurityViolation)
	}
	return f, nil
}
