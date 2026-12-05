package install

import (
	"errors"
	"os"
	"runtime"
	"syscall"
	"time"
)

// renameSettled renames like os.Rename. On Windows a file that was just run (its
// --version) or just written can stay held for a moment by the exiting process,
// the image loader or an antivirus scan: the rename then fails with a sharing
// violation or access denied (release CI, 2026-12-05: kimi and agy). It is tried
// again for up to settleFor; any other error, or another OS, fails at once.
var settleFor = 15 * time.Second

func renameSettled(from, to string) error {
	deadline := time.Now().Add(settleFor)
	wait := 50 * time.Millisecond
	for {
		e := os.Rename(from, to)
		if e == nil || runtime.GOOS != "windows" || !heldByAnother(e) || time.Now().After(deadline) {
			return e
		}
		time.Sleep(wait)
		if wait < time.Second {
			wait *= 2
		}
	}
}

func heldByAnother(e error) bool {
	var errno syscall.Errno
	if !errors.As(e, &errno) {
		return false
	}
	// ERROR_ACCESS_DENIED (5), ERROR_SHARING_VIOLATION (32), ERROR_LOCK_VIOLATION (33)
	return errno == 5 || errno == 32 || errno == 33
}
