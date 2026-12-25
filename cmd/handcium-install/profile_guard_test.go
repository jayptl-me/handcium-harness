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
		lifetime: time.Minute, httpBound: true, stdioProfile: true,
	}, deps)
	if !errors.Is(err, errHTTPBoundProfile) || called {
		t.Fatalf("declared HTTP profile was not safely rejected: %v, called=%v", err, called)
	}
}

func TestUndeclaredProfileIsRejectedBeforeOpening(t *testing.T) {
	called := false
	deps := tunnelDeps{command: func(context.Context, string, ...string) *exec.Cmd {
		called = true
		t.Fatal("connector must not start for an undeclared profile")
		return nil
	}}
	err := startTunnel(context.Background(), t.TempDir(), tunnelSettings{
		profile: "existing-chatgpt", project: t.TempDir(), minutes: 1, lifetime: time.Minute,
	}, deps)
	if !errors.Is(err, errProfileDeclarationRequired) || called {
		t.Fatalf("undeclared profile was not safely rejected: %v, called=%v", err, called)
	}
}

func TestRunTunnelRejectsHTTPOrUndeclaredProfileWithoutBundle(t *testing.T) {
	for _, test := range []struct {
		flags []string
		want  error
	}{
		{flags: []string{"--http-bound", "--stdio-profile"}, want: errHTTPBoundProfile},
		{flags: nil, want: errProfileDeclarationRequired},
	} {
		flags := []string{"--profile", "existing-chatgpt", "--project", t.TempDir(), "--minutes", "1"}
		flags = append(flags, test.flags...)
		err := runTunnel(context.Background(), t.TempDir(), flags)
		if !errors.Is(err, test.want) {
			t.Fatalf("flags %q: error = %v, want %v", test.flags, err, test.want)
		}
	}
}
