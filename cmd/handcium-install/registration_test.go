package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSamePackageRepairsCorruptionAndExecuteBits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix execute bits are not used on Windows")
	}
	root := filepath.Join(t.TempDir(), "bundle")
	payload := fixtureBundle(t, "1.0.0")
	if _, err := installBundle(context.Background(), root, payload, func(context.Context, string) (string, error) { return "", nil }); err != nil {
		t.Fatal(err)
	}
	path := binary(root, "handcium")
	want := readSentinel(t, path)
	token := filepath.Join(root, ".bridge-token")
	if err := os.WriteFile(token, []byte("synthetic-local-token"), 0600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte("truncated"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := installPayload(root, payload); err != nil {
		t.Fatalf("repair truncated file: %v", err)
	}
	if !bytes.Equal(readSentinel(t, path), want) {
		t.Fatal("same-package rerun retained truncated executable")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installPayload(root, payload); err != nil {
		t.Fatalf("repair executable mode: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("repaired executable mode = %v, %v", info.Mode().Perm(), err)
	}
	if got := readSentinel(t, token); string(got) != "synthetic-local-token" {
		t.Fatalf("repair changed local token state: %q", got)
	}
}

func TestRegistrationIsSerializedAcrossDestinations(t *testing.T) {
	base := t.TempDir()
	started := make(chan struct{})
	release := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		_, err := installBundle(context.Background(), filepath.Join(base, "first"), fixtureBundle(t, "1"), func(context.Context, string) (string, error) {
			close(started)
			<-release
			return "", nil
		})
		firstDone <- err
	}()
	<-started
	secondCalled := false
	_, err := installBundle(context.Background(), filepath.Join(base, "second"), fixtureBundle(t, "2"), func(context.Context, string) (string, error) {
		secondCalled = true
		return "", nil
	})
	if err == nil || !strings.Contains(err.Error(), "registration") {
		t.Fatalf("concurrent registration error = %v", err)
	}
	if secondCalled {
		t.Fatal("second destination ran registration during active registration")
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first install: %v", err)
	}
	called := false
	if _, err := installBundle(context.Background(), filepath.Join(base, "second"), fixtureBundle(t, "2"), func(context.Context, string) (string, error) {
		called = true
		return "", nil
	}); err != nil || !called {
		t.Fatalf("registration did not recover after lock release: %v, called=%v", err, called)
	}
}
