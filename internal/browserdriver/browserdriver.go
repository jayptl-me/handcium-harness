// Package browserdriver is the seam between the handcium agent core and a
// real browser the harness plugin owns (PLAN.md §3.1–3.3).
//
// A Browser owns one long-lived browser process keyed to a single profile
// directory and vends a turn.Driver. The turn.Driver interface is
// Dia-window-shaped (EnsureWindow/Claim/ActivateTab/TidyWindows) and
// turn.Tab.ID() is an int, so each real driver (rod, the user's Chrome via
// chromedp, playwright-go) needs:
//   - a 6-method turn.Driver with faked window semantics
//     (EnsureWindow→0, ActivateTab/TidyWindows→no-op),
//   - an int-ID registry mapping plugin page ids to CDP targets, and
//   - a turn.Tab adapter whose Eval returns the page value as JSON text.
//
// This unit ships only the seam plus a fake-page stub driver; the real
// browser drivers land in later units.
package browserdriver

import (
	"context"

	"github.com/jayptl-me/handcium-harness/turn"
)

// Browser is one plugin-owned browser driver instance. Start launches (or
// attaches to) the long-lived browser process; Stop ends it — except on a
// detached driver (PLAN §3.2), where Stop/StopForeground end only this
// process's client and Shutdown ends the browser. Driver()
// returns the turn.Driver view of the started browser. ProfileDir is the
// single profile directory every driver shares, so logins survive a driver
// switch (PLAN.md §3.4; per D13 this is a hypothesis under test, not fact).
type Browser interface {
	Start(ctx context.Context, headed bool) error
	Stop() error
	Driver() turn.Driver
	ProfileDir() string
}
