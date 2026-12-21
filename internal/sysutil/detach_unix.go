//go:build !windows

package sysutil

import (
	"os/exec"
	"syscall"
)

// DetachProcess configures cmd to start in its own session so it is detached
// from the parent process's controlling terminal and session.
func DetachProcess(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
}
