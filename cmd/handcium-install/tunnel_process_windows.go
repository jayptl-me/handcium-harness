//go:build windows

package main

import "os/exec"

func configureTunnelProcess(cmd *exec.Cmd) {
	// The consumer independently enforces HANDCIUM_SESSION_DEADLINE. Kill the
	// connector immediately on Windows; its stdio MCP consumer is bounded by
	// both the connector shutdown and that independent deadline.
	cmd.Cancel = func() error { return cmd.Process.Kill() }
}

func killTunnelProcessTree(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
