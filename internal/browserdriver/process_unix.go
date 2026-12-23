//go:build !windows

package browserdriver

import "syscall"

// processExists reports whether pid is known to the system, a zombie included.
func processExists(pid int) bool { return syscall.Kill(pid, 0) == nil }

// stopProcess asks pid to exit, or ends it at once when force is set.
func stopProcess(pid int, force bool) {
	sig := syscall.SIGTERM
	if force {
		sig = syscall.SIGKILL
	}
	_ = syscall.Kill(pid, sig)
}
