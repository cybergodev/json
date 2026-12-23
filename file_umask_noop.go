//go:build !unix

package json

import "os"

// applyUmaskToMode is a no-op on Windows: there is no umask, os.Chmod maps only the
// owner-write bits to the readonly attribute, and file ACLs inherit from the parent directory.
func applyUmaskToMode(mode os.FileMode) os.FileMode {
	return mode
}
