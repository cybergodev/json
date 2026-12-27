//go:build unix

package json

import (
	"os"
	"syscall"
)

// openLeafFile opens the already-symlink-resolved leaf of a validated read path.
// SECURITY (leaf TOCTOU, POSIX): O_NOFOLLOW fails the open with ELOOP when the leaf was
// swapped to a symlink AFTER resolvePhysicalPath/Lstat but BEFORE this open — the swap
// window the pre-open Lstat gate cannot close. In the normal (no-race) case the resolved
// leaf is a real file and this behaves exactly like os.Open. Windows has no equivalent
// flag; its file_leaf_open_windows.go keeps plain os.Open (the post-open Stat gate and
// the per-attempt parent pin remain the backstops there).
func openLeafFile(resolved string) (*os.File, error) {
	return os.OpenFile(resolved, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
}
