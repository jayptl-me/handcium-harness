package main

import (
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"
)

func TestHTTPBoundProfileIsRejectedBeforeOpening(t *testing.T) {
	called := false
	deps := tunnelDeps{command: func(context.Context, string, ...string) *exec.Cmd {
		called = true
		t.Fatal("connector must not start for a declared HTTP-bound profile")
		return nil
	}}
	err := startTunnel(context.Background(), t.TempDir(), tunnelSettings{
		profile: "existing-chatgpt", project: t.TempDir(), minutes: 1,
		lifetime: time.Minute, httpBound: true,
	}, deps)
	if !errors.Is(err, errHTTPBoundProfile) {
		t.Fatalf("declared HTTP profile error = %v", err)
	}
	if called {
		t.Fatal("a connector was started")
	}
}

func TestRunTunnelRejectsDeclaredHTTPProfileWithoutBundle(t *testing.T) {
	err := runTunnel(context.Background(), t.TempDir(), []string{
		"--profile", "existing-chatgpt", "--project", t.TempDir(), "--minutes", "1", "--http-bound",
	})
	if !errors.Is(err, errHTTPBoundProfile) {
		t.Fatalf("HTTP-bound command error = %v", err)
	}
}
