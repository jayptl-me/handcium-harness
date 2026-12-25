//go:build unix

package main

import (
	"errors"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func ignoreMockTermination() {
	signal.Ignore(syscall.SIGTERM)
}

func assertMockChildTerminated(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("synthetic connector child did not start: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		t.Fatal("invalid synthetic child pid")
	}
	// This checks only the synthetic process this test just started. It never
	// finds, signals, or inspects any unrelated agent or real tunnel process.
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("synthetic child outlived connector process-group teardown")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
