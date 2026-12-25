//go:build !windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func configureTunnelProcess(cmd *exec.Cmd) {
	// A separate process group lets cancellation include the MCP command and
	// any helpers started by the connector, not just the connector itself.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

func killTunnelProcessTree(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	// CommandContext's WaitDelay bounds the graceful wait. Always sweep the
	// whole group afterward because a connector may exit before its MCP child.
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
