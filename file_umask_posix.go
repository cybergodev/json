//go:build unix

package json

import (
	"os"
	"sync"
	"syscall"
)

// umaskSnapshot caches the process umask read exactly once. The Umask(0)/restore dance is not
// atomic: concurrent writers could interleave so a restore reinstates the transient 0, permanently
// zeroing the process umask (every later file creation, library-internal or not, would lose its
// group/other masking). A once-only snapshot serializes the dance via sync.Once; the trade — a
// umask changed later by external code is no longer observed — is accepted and documented here.
var umaskSnapshot struct {
	once  sync.Once
	value os.FileMode
}

// currentUmask returns the once-cached process umask.
func currentUmask() os.FileMode {
	umaskSnapshot.once.Do(func() {
		umask := syscall.Umask(0)
		syscall.Umask(umask)
		umaskSnapshot.value = os.FileMode(umask)
	})
	return umaskSnapshot.value
}

// applyUmaskToMode masks a file mode through the process umask, matching how os.WriteFile's
// open(2) call applies it at kernel level. Reads the once-cached snapshot (see umaskSnapshot);
// never runs the read dance on the write path.
func applyUmaskToMode(mode os.FileMode) os.FileMode {
	return mode &^ currentUmask()
}
