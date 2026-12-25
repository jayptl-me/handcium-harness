package sessiondeadline

import (
	"context"
	"testing"
	"time"
)

type syntheticTicker struct{ ticks chan time.Time }

func (t syntheticTicker) Chan() <-chan time.Time { return t.ticks }
func (t syntheticTicker) Stop()                  {}

func TestWallClockFallbackUsesTickObservation(t *testing.T) {
	deadline := time.Now().Add(time.Hour)
	ticks := make(chan time.Time, 1)
	ctx, cancel := contextWithTicker(context.Background(), deadline, syntheticTicker{ticks})
	defer cancel()
	select {
	case <-ctx.Done():
		t.Fatal("context expired without a wall-clock observation")
	case <-time.After(20 * time.Millisecond):
	}
	// The real one-second timer observes time.Now. This synthetic observation
	// crosses the boundary without waiting for the ordinary one-hour timer.
	ticks <- deadline.Add(time.Nanosecond)
	select {
	case <-ctx.Done():
		if ctx.Err() != context.Canceled {
			t.Fatalf("wall-clock fallback cancellation = %v", ctx.Err())
		}
	case <-time.After(time.Second):
		t.Fatal("wall-clock fallback did not observe crossing the deadline")
	}
}
