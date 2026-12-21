package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jayptl-me/handcium-harness/hands"
)

func captureOutput(t *testing.T, fn func()) (stdout, stderr string) {
	t.Helper()
	origOut, origErr := os.Stdout, os.Stderr
	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	rErr, wErr, err := os.Pipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}
	os.Stdout, os.Stderr = wOut, wErr
	defer func() {
		os.Stdout, os.Stderr = origOut, origErr
	}()

	outCh := make(chan string, 1)
	errCh := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(rOut)
		outCh <- string(b)
	}()
	go func() {
		b, _ := io.ReadAll(rErr)
		errCh <- string(b)
	}()

	func() {
		defer func() {
			_ = wOut.Close()
			_ = wErr.Close()
		}()
		fn()
	}()

	return <-outCh, <-errCh
}

func TestRunUsageAndUnknown(t *testing.T) {
	for _, argv := range [][]string{nil, {}, {"handcium-harness", "unknown"}} {
		var code int
		_, stderr := captureOutput(t, func() {
			code = run(argv)
		})
		if code != 2 {
			t.Fatalf("run(%#v) = %d, want 2", argv, code)
		}
		for cmd := range subcommands {
			if !strings.Contains(stderr, cmd) {
				t.Fatalf("usage %q missing subcommand %q", stderr, cmd)
			}
		}
	}
}

func TestRunHandsStartupValidation(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	if err := os.WriteFile(statePath, []byte(`{"hands":{"cwd":"`+dir+`","sessionId":"legacy"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HANDCIUM_STATE_PATH", statePath)
	t.Setenv("HANDCIUM_SESSION_ID", "")
	t.Setenv("HANDCIUM_CWD", "")

	called := false
	origServe := serveHands
	serveHands = func(_ context.Context, _ hands.ServerConfig) error {
		called = true
		return nil
	}
	t.Cleanup(func() { serveHands = origServe })

	var code int
	_, stderr := captureOutput(t, func() {
		code = run([]string{"handcium-harness", "hands"})
	})
	if code != 2 || called {
		t.Fatalf("run(hands) = %d called=%v stderr=%q, want 2 and not called", code, called, stderr)
	}
	_, stderr = captureOutput(t, func() {
		code = run([]string{"handcium-harness", "hands", "--session", "sess-a"})
	})
	if code != 2 || !strings.Contains(stderr, "--cwd") {
		t.Fatalf("run(hands --session only) = %d stderr=%q, want 2 mentioning --cwd", code, stderr)
	}
}

func TestRunHandsFlagsAndEnvFallback(t *testing.T) {
	dir := t.TempDir()
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		realDir = dir
	}

	var gotCfg hands.ServerConfig
	origServe := serveHands
	serveHands = func(_ context.Context, cfg hands.ServerConfig) error {
		gotCfg = cfg
		return nil
	}
	t.Cleanup(func() { serveHands = origServe })

	t.Setenv("HANDCIUM_SESSION_ID", "env-sess")
	t.Setenv("HANDCIUM_CWD", t.TempDir())
	if code := run([]string{"handcium-harness", "hands", "--session", "flag-sess", "--cwd", dir}); code != 0 {
		t.Fatalf("run(hands with flags) = %d, want 0", code)
	}
	if gotCfg.SessionID != "flag-sess" || gotCfg.CWD != realDir {
		t.Fatalf("gotCfg = %+v, want {SessionID:flag-sess CWD:%s}", gotCfg, realDir)
	}

	t.Setenv("HANDCIUM_SESSION_ID", "env-sess")
	t.Setenv("HANDCIUM_CWD", dir)
	if code := run([]string{"handcium-harness", "hands"}); code != 0 {
		t.Fatalf("run(hands with env) = %d, want 0", code)
	}
	if gotCfg.SessionID != "env-sess" || gotCfg.CWD != realDir {
		t.Fatalf("gotCfg = %+v, want {SessionID:env-sess CWD:%s}", gotCfg, realDir)
	}
}
