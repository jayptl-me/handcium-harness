// Package sessiondeadline provides the wall-clock boundary shared by the
// installer supervisor and its short-lived hands consumer.
package sessiondeadline

import (
	"context"
	"time"
)

type ticker interface {
	Chan() <-chan time.Time
	Stop()
}

type intervalTicker struct{ ticker *time.Ticker }

func (t intervalTicker) Chan() <-chan time.Time { return t.ticker.C }
func (t intervalTicker) Stop()                  { t.ticker.Stop() }

// Context cancels at deadline and checks the wall clock periodically as well.
// The latter closes the boundary after a machine sleeps through its timer.
func Context(parent context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	return contextWithInterval(parent, deadline, time.Second)
}

func contextWithInterval(parent context.Context, deadline time.Time, interval time.Duration) (context.Context, context.CancelFunc) {
	if interval <= 0 {
		interval = time.Second
	}
	return contextWithTicker(parent, deadline, intervalTicker{time.NewTicker(interval)})
}

func contextWithTicker(parent context.Context, deadline time.Time, ticker ticker) (context.Context, context.CancelFunc) {
	deadline = deadline.Round(0) // keep the wall clock; discard only monotonic time
	ctx, cancel := context.WithDeadline(parent, deadline)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now, ok := <-ticker.Chan():
				if !ok {
					return
				}
				if !now.Before(deadline) {
					cancel()
					return
				}
			}
		}
	}()
	return ctx, cancel
}
