//go:build unix

package json

import (
	"os"
	"syscall"
)

// umaskSnapshot caches the process umask read once at package init. The Umask(0)/restore dance
// is not atomic: any OTHER file/directory creation in this process during the two-syscall window
// is created with umask 0, so mode bits the operator's umask strips (e.g. a hardened 077 umask
// turning an intended 0700 MkdirAll into 0755) survive on that creation. Reading at init moves
// the window to import time — before user goroutines (and their creations) exist. The trade —
// a umask changed later by external code is no longer observed — is accepted and documented here.
var umaskSnapshot struct {
	value os.FileMode
}

func init() {
	umask := syscall.Umask(0)
	syscall.Umask(umask)
	umaskSnapshot.value = os.FileMode(umask)
}

// currentUmask returns the init-time process umask snapshot.
func currentUmask() os.FileMode {
	return umaskSnapshot.value
}

// applyUmaskToMode masks a file mode through the process umask, matching how os.WriteFile's
// open(2) call applies it at kernel level. Reads the once-cached snapshot (see umaskSnapshot);
// never runs the read dance on the write path.
func applyUmaskToMode(mode os.FileMode) os.FileMode {
	return mode &^ currentUmask()
}
