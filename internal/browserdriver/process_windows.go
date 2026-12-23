//go:build windows

package browserdriver

import (
	"os"
	"syscall"
)

// stillActive is the exit code Windows reports for a process that is running.
const stillActive = 259

// processExists reports whether pid is running. A finished process can keep its
// number while someone holds a handle to it, so the exit code decides.
func processExists(pid int) bool {
	h, err := syscall.OpenProcess(syscall.PROCESS_QUERY_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	var code uint32
	return syscall.GetExitCodeProcess(h, &code) == nil && code == stillActive
}

// stopProcess ends pid. Windows has no polite signal for another process, so
// only the forced stop acts; the browser was already asked to close.
func stopProcess(pid int, force bool) {
	if !force {
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}
