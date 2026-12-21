//go:build windows

package sysutil

import "os/exec"

// DetachProcess is a no-op on Windows.
func DetachProcess(cmd *exec.Cmd) {}
