package sessiondeadline

import (
	"context"
	"testing"
	"time"
)

func TestDeadlineAlreadyPassed(t *testing.T) {
	ctx, cancel := contextWithInterval(context.Background(), time.Now().Add(-time.Second), time.Hour)
	defer cancel()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("already expired session was allowed to continue")
	}
	if ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("error = %v", ctx.Err())
	}
}

func TestDeadlineBoundsFutureSession(t *testing.T) {
	deadline := time.Now().Add(30 * time.Millisecond)
	ctx, cancel := contextWithInterval(context.Background(), deadline, time.Hour)
	defer cancel()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("session did not honor its deadline")
	}
	got, ok := ctx.Deadline()
	if !ok || !got.Equal(deadline.Round(0)) {
		t.Fatalf("wall clock deadline = %v, %v; want %v", got, ok, deadline)
	}
}

func TestParentCancellationEndsSession(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	ctx, cancel := contextWithInterval(parent, time.Now().Add(time.Hour), time.Millisecond)
	defer cancel()
	cancelParent()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("parent cancellation did not terminate session")
	}
	if ctx.Err() != context.Canceled {
		t.Fatalf("error = %v", ctx.Err())
	}
}

func TestWallClockCheckClosesBoundary(t *testing.T) {
	// A timer can be delayed by load or suspend. Use an already elapsed wall
	// deadline to ensure a newly started watcher cannot keep the context alive.
	ctx, cancel := contextWithInterval(context.Background(), time.Now().Add(-time.Nanosecond), time.Millisecond)
	defer cancel()
	<-ctx.Done()
	if ctx.Err() != context.DeadlineExceeded {
		t.Fatal(ctx.Err())
	}
}
