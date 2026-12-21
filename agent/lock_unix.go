//go:build !windows

package agent

import (
	"os"
	"syscall"
)

// lockFile takes the cross-process lock state.go documents: two HANDCIUM
// processes must not load-modify-save state.json at the same moment.
func lockFile(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
}

func unlockFile(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
