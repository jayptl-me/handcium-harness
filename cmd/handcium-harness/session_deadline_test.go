package main

import (
	"context"
	"testing"
	"time"

	"github.com/jayptl-me/handcium-harness/hands"
)

func TestConsumerStopsAtDeadlineWithoutInstaller(t *testing.T) {
	previous := serveHands
	deadline := time.Now().Add(40 * time.Millisecond)
	t.Setenv("HANDCIUM_SESSION_DEADLINE", deadline.UTC().Format(time.RFC3339Nano))
	t.Cleanup(func() { serveHands = previous })
	called := false
	serveHands = func(ctx context.Context, _ hands.ServerConfig) error {
		called = true
		got, ok := ctx.Deadline()
		if !ok || !got.Equal(deadline.Round(0)) {
			t.Errorf("consumer deadline = %v, %v; want %v", got, ok, deadline)
		}
		<-ctx.Done()
		return ctx.Err()
	}
	if code := run([]string{"handcium-harness", "hands", "--session", "synthetic", "--cwd", t.TempDir()}); code != 1 {
		t.Fatalf("expired consumer exit = %d, want 1", code)
	}
	if !called {
		t.Fatal("consumer was not started")
	}
}

func TestBoundedHandsContext(t *testing.T) {
	ctx, cancel, err := boundedHandsContext(context.Background(), "")
	if err != nil || ctx == nil {
		t.Fatalf("ordinary hands context rejected: %v", err)
	}
	cancel()
	if ctx.Err() != nil {
		t.Fatal("no deadline when the scope variable is absent")
	}
	for _, raw := range []string{"not-a-time", "2026-01-01", "0"} {
		ctx, cancel, err = boundedHandsContext(context.Background(), raw)
		if err == nil || ctx != nil || cancel != nil {
			t.Fatalf("invalid deadline accepted: %q, %v", raw, err)
		}
	}
	past := time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano)
	ctx, cancel, err = boundedHandsContext(context.Background(), past)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("hands consumer would run after its absolute deadline")
	}
	if ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("error = %v", ctx.Err())
	}
}
