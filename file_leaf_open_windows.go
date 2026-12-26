//go:build windows

package json

import "os"

// openLeafFile opens the already-symlink-resolved leaf of a validated read path.
// Windows counterpart of file_leaf_open_unix.go: Windows exposes no O_NOFOLLOW analog
// through os.OpenFile, so the leaf-swap TOCTOU window stays covered by the pre-open Lstat
// gate, the post-open Stat gate, and the per-attempt parent pin (see openValidatedFile).
func openLeafFile(resolved string) (*os.File, error) {
	return os.Open(resolved)
}
