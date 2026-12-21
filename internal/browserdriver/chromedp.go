package browserdriver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/jayptl-me/handcium-harness/turn"
)

// Chromedp is the SECOND REAL driver behind the Browser seam (PLAN.md
// §3.1): chromedp driving a system Chrome/Chromium the plugin finds (or is
// handed explicitly), always launched with an explicit --user-data-dir =
// the plugin's profile dir — never attached to a user's running Chrome and
// never the default profile (the §3.1 implementation invariant). It speaks
// the same int-ID registry and faked window semantics as the stub and rod,
// and its Tab adapter honours the turn.Tab contract exactly like rod.go:
// Eval returns the page value as JSON text (strings verbatim, other values
// marshalled, a JS exception is an error), CDP returns the result member
// (shaped like rod's: the protocol result's "result" member when it is a
// map, so Runtime.evaluate yields the RemoteObject), Reload goes through a
// location.reload evaluation (pointer-side, like the Dia path's tab-level
// reload).
//
// API facts measured on the VM in chromedp v0.24.8 / cdproto v0.161.4
// sources (not assumed): chromedp.UserDataDir sets --user-data-dir; the
// default allocator options already run headless, and VisibleWindow removes
// the headless flags for a headed start; the first Run on a context binds
// the browser's life to that context, so Start eagerly runs once on a
// browser context and every Claim is a child context (its own tab) of it;
// chromedp.Cancel on the browser-owning context closes the browser
// gracefully (Browser.close) and waits for it, which is what Stop uses so
// cookies/localStorage flush to the profile; (*Target).Call is the raw
// CDP session call behind CDP().
//
// Detached/cross-process mode (PLAN §3.2, rod's detached.go) is OUT of
// scope for this unit and NOT implemented: chromedp v0.24.8 binds browser
// lifetime to the first-Run context and its exec allocator owns the
// process, and no exported remote/attach allocator constructor was found
// in its sources (measured on the VM), so there is no
// control-URL + durable-registry reattach path here. Stop ends the
// browser. A detached chromedp unit would need its own design and proof.
type Chromedp struct {
	mu            sync.Mutex
	profile       string
	executable    string // explicit path from WithChromedpExecutable; "" → discovery
	noSandbox     bool
	resolvedExec  string // executable Start actually launched (discovery result)
	started       bool
	headed        bool
	allocCtx      context.Context
	allocCancel   context.CancelFunc
	browserCtx    context.Context
	browserCancel context.CancelFunc
	nextID        int
	tabs          map[int]*chromedpTab
	byTarget      map[string]int

	// turn.BridgePollers / BridgeAsleepNote values wired at Start,
	// restored at Stop so tests stay hermetic (same as stub and rod).
	prevPollers func() *int
	prevNote    func() string
}

// ChromedpOption configures a Chromedp.
type ChromedpOption func(*Chromedp)

// WithChromedpExecutable hands the driver an explicit Chrome/Chromium
// executable path (PLAN §3.1: the browser already on this computer). It is
// the fallback when no aligned Chromium is installed (Unit 7 — see
// resolveExecutableLocked); when unset and unaligned, Start discovers
// one: PATH names (google-chrome, google-chrome-stable, chromium,
// chromium-browser, chrome), then rod's cached Chromium (the same cache
// detached.go uses).
func WithChromedpExecutable(path string) ChromedpOption {
	return func(c *Chromedp) { c.executable = path }
}

// WithChromedpNoSandbox adds --no-sandbox (needed on VMs/containers where
// Chrome's sandbox cannot run; off by default on a user's desktop).
func WithChromedpNoSandbox(on bool) ChromedpOption {
	return func(c *Chromedp) { c.noSandbox = on }
}

// NewChromedp returns a chromedp Browser keyed to profileDir ("" →
// "chromedp-profile").
func NewChromedp(profileDir string, opts ...ChromedpOption) *Chromedp {
	c := &Chromedp{profile: profileDir, tabs: map[int]*chromedpTab{}, byTarget: map[string]int{}}
	if c.profile == "" {
		c.profile = "chromedp-profile"
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Start launches Chrome/Chromium (headless unless headed) with an explicit
// --user-data-dir = the plugin profile, eagerly starts the browser on its
// own context (chromedp binds the browser's life to the first-Run
// context), and wires turn.BridgePollers / BridgeAsleepNote "awake"
// (PLAN.md §3.3). A second Start is an error; a failed launch leaves
// nothing half-wired.
func (c *Chromedp) Start(ctx context.Context, headed bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.started {
		return errors.New("browserdriver: chromedp already started")
	}
	if c.profile == "" {
		return errors.New("browserdriver: chromedp needs a profile dir")
	}
	execPath, err := c.resolveExecutableLocked(headed)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.profile, 0o700); err != nil {
		return fmt.Errorf("browserdriver: profile dir: %w", err)
	}

	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(execPath),
		// Explicit --user-data-dir = the plugin profile (never a user
		// profile, never chromedp's temp-dir default).
		chromedp.UserDataDir(c.profile),
	)
	if headed {
		// Removes the headless flags the defaults set.
		opts = append(opts, chromedp.VisibleWindow)
	}
	if c.noSandbox {
		opts = append(opts, chromedp.NoSandbox)
	}
	// The allocator parent is a background context: the browser's life is
	// bound to browserCtx below, not to the caller's per-turn ctx (already
	// checked above). Stop cancels both.
	allocCtx, allocCancel := chromedp.NewExecAllocator(context.Background(), opts...)
	browserCtx, browserCancel := chromedp.NewContext(allocCtx)
	if err := chromedp.Do(browserCtx, chromedp.Navigate("about:blank")); err != nil {
		browserCancel()
		allocCancel()
		return fmt.Errorf("browserdriver: chromedp launch (%s): %w", execPath, err)
	}

	c.allocCtx, c.allocCancel = allocCtx, allocCancel
	c.browserCtx, c.browserCancel = browserCtx, browserCancel
	c.resolvedExec = execPath
	c.started, c.headed = true, headed
	c.wireBridgesLocked()
	return nil
}

// resolveExecutableLocked returns the executable to launch. Caller holds c.mu.
//
// Unit 7 build alignment: the shared Chromium for this launch's
// headedness (playwright's bundled build — headless-shell binary when
// headless, full binary when headed; resolved in playwright.go) wins
// whenever it is installed — an explicit path pointing at a different
// build (the tests hand this driver rod's cached Chromium 128) would
// reopen a profile written by the aligned build and lose its cookies
// on the downgrade (Unit 6, leg 3, mirrored), and at the aligned 156
// build the full binary's localStorage backend is invisible to
// playwright's headless-shell launch (leg 2, measured: ls="" with the
// cookie equal). The explicit executable, PATH discovery and rod's
// cache remain the fallback order when no aligned binary is installed;
// an explicit path is still validated there, never silently ignored
// when it is the only option.
func (c *Chromedp) resolveExecutableLocked(headed bool) (string, error) {
	if p := alignedChromiumFor(headed); p != "" {
		return p, nil
	}
	if c.executable != "" {
		if strings.Contains(c.executable, "/") {
			if fi, err := os.Stat(c.executable); err != nil {
				return "", fmt.Errorf("browserdriver: chromedp executable %q: %w", c.executable, err)
			} else if fi.IsDir() {
				return "", fmt.Errorf("browserdriver: chromedp executable %q is a directory", c.executable)
			}
			return c.executable, nil
		}
		if p, err := exec.LookPath(c.executable); err == nil {
			return p, nil
		}
		return "", fmt.Errorf("browserdriver: chromedp executable %q not found on PATH", c.executable)
	}
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	if p := findRodChromium(); p != "" {
		return p, nil
	}
	return "", errors.New("browserdriver: no Chrome/Chromium executable found (pass WithChromedpExecutable)")
}

// wireBridgesLocked wires turn.BridgePollers / BridgeAsleepNote "awake"
// (PLAN §3.3), remembering the previous values for Stop. Caller holds c.mu.
func (c *Chromedp) wireBridgesLocked() {
	c.prevPollers, c.prevNote = turn.BridgePollers, turn.BridgeAsleepNote
	turn.BridgeAsleepNote = func() string { return "" }
	turn.BridgePollers = func() *int {
		c.mu.Lock()
		alive := c.started
		c.mu.Unlock()
		if !alive {
			zero := 0
			return &zero
		}
		one := 1
		return &one
	}
}

func (c *Chromedp) restoreBridgesLocked() {
	if c.prevPollers != nil {
		turn.BridgePollers = c.prevPollers
	}
	if c.prevNote != nil {
		turn.BridgeAsleepNote = c.prevNote
	}
	c.prevPollers, c.prevNote = nil, nil
}

// Stop closes the browser gracefully (chromedp.Cancel sends Browser.close
// and waits for the process, so cookies and localStorage flush to the
// profile), then cancels the allocator. The profile dir is kept: logins
// persist across a restart on the same dir (§3.4). Stopping a
// never-started driver is an error.
func (c *Chromedp) Stop() error {
	c.mu.Lock()
	if !c.started {
		c.mu.Unlock()
		return errors.New("browserdriver: chromedp not started")
	}
	c.started = false
	browserCtx, allocCancel := c.browserCtx, c.allocCancel
	c.browserCtx, c.browserCancel = nil, nil
	c.allocCtx, c.allocCancel = nil, nil
	c.tabs = map[int]*chromedpTab{}
	c.byTarget = map[string]int{}
	c.restoreBridgesLocked()
	c.mu.Unlock()

	var firstErr error
	if browserCtx != nil {
		tctx, cancel := context.WithTimeout(browserCtx, 10*time.Second)
		if err := chromedp.Cancel(tctx); err != nil {
			firstErr = fmt.Errorf("browserdriver: chromedp browser close: %w", err)
		}
		cancel()
	}
	if allocCancel != nil {
		allocCancel()
	}
	return firstErr
}

// Driver returns the chromedp driver as a turn.Driver (itself: it carries
// the registry).
func (c *Chromedp) Driver() turn.Driver { return c }

// ProfileDir is the profile directory the chromedp browser is keyed to.
func (c *Chromedp) ProfileDir() string { return c.profile }

// Headed reports whether Start was called headed.
func (c *Chromedp) Headed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.headed
}

// ExecutablePath reports the executable Start resolved ("" before Start).
func (c *Chromedp) ExecutablePath() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.resolvedExec
}

var errChromedpNotStarted = errors.New("browserdriver: chromedp not started")

// ---- turn.Driver: faked window semantics (PLAN.md §3.1) --------------------

// EnsureWindow fakes the window: there is exactly one implicit window (0).
func (c *Chromedp) EnsureWindow(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.started {
		return 0, errChromedpNotStarted
	}
	return 1, nil
}

// Claim opens a new chromedp tab at url and registers it under the next int
// id (1-based; 0 is never a real tab). windowID is passed through unchanged,
// as the Dia driver does. The tab is a child context of the browser
// context, so it shares the one browser process.
func (c *Chromedp) Claim(ctx context.Context, url string, active bool, windowID int) (turn.Tab, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.started || c.browserCtx == nil {
		return nil, 0, errChromedpNotStarted
	}
	tabCtx, tabCancel := chromedp.NewContext(c.browserCtx)
	navURL := url
	if navURL == "" {
		navURL = "about:blank"
	}
	// Navigate waits for the page load (like rod's WaitLoad). Runs on the
	// tab context itself: it is the tab's first Run.
	if err := chromedp.Do(tabCtx, chromedp.Navigate(navURL)); err != nil {
		_ = chromedp.Cancel(tabCtx)
		return nil, 0, fmt.Errorf("browserdriver: chromedp claim: %w", err)
	}
	targetID := ""
	if cc := chromedp.FromContext(tabCtx); cc != nil && cc.Target != nil {
		targetID = string(cc.Target.TargetID)
	}
	c.nextID++
	id := c.nextID
	tab := &chromedpTab{id: id, ctx: tabCtx, cancel: tabCancel, driver: c, targetID: targetID}
	c.tabs[id] = tab
	if targetID != "" {
		c.byTarget[targetID] = id
	}
	return tab, windowID, nil
}

// ActivateTab is a faked no-op: the chromedp driver has no windows to
// activate (PLAN.md §3.1 faked window semantics, same as the stub).
func (c *Chromedp) ActivateTab(ctx context.Context, tabID int) error {
	return ctx.Err()
}

// Attach returns the registered tab, or ErrTabClosed when it is gone
// (or id 0, which is never a real tab). Unlike rod it proves liveness from
// the registry + the tab's closed flag, not the browser's live page list:
// a tab closed behind our back is refused at the next Eval, not here.
func (c *Chromedp) Attach(ctx context.Context, tabID int) (turn.Tab, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.started {
		return nil, errChromedpNotStarted
	}
	tab, ok := c.tabs[tabID]
	if !ok || tab.isClosed() {
		return nil, fmt.Errorf("%w: tab %d", turn.ErrTabClosed, tabID)
	}
	return tab, nil
}

// CloseTab closes the chromedp tab and removes it from the registry.
// Closing an unknown tab errors, so a double close cannot pass silently.
func (c *Chromedp) CloseTab(ctx context.Context, tabID int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	if !c.started {
		c.mu.Unlock()
		return errChromedpNotStarted
	}
	tab, ok := c.tabs[tabID]
	if !ok {
		c.mu.Unlock()
		return fmt.Errorf("%w: tab %d", turn.ErrTabClosed, tabID)
	}
	delete(c.tabs, tabID)
	if tab.targetID != "" {
		delete(c.byTarget, tab.targetID)
	}
	c.mu.Unlock()
	if err := tab.shutdown(); err != nil {
		return fmt.Errorf("browserdriver: chromedp close tab %d: %w", tabID, err)
	}
	return nil
}

// TidyWindows is a faked no-op: there are no empty shells to remove.
func (c *Chromedp) TidyWindows(ctx context.Context) error { return ctx.Err() }

// ---- turn.Tab: the chromedp tab --------------------------------------------

type chromedpTab struct {
	id       int
	ctx      context.Context // the tab's chromedp context (its own target)
	cancel   context.CancelFunc
	driver   *Chromedp
	targetID string

	mu     sync.Mutex // serializes Eval/CDP/Reload/Close on this one tab
	closed bool
}

// ID is the registry int id (the plugin's own numbering, 1-based).
func (t *chromedpTab) ID() int { return t.id }

func (t *chromedpTab) isClosed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

// runCtx derives a per-call context from the tab context that also ends
// when the caller's ctx ends (chromedp docs: derive from a context that
// has run once; cancelling the derived context leaves tab and browser
// open). The stop func is the caller's to defer.
func (t *chromedpTab) runCtx(caller context.Context) (context.Context, func()) {
	derived, cancel := context.WithCancel(t.ctx)
	if caller == nil {
		return derived, cancel
	}
	go func() {
		select {
		case <-caller.Done():
			cancel()
		case <-derived.Done():
		}
	}()
	return derived, cancel
}

// shutdown closes the tab's chromedp context (waits for the target to
// close) exactly once.
func (t *chromedpTab) shutdown() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	t.mu.Unlock()
	if err := chromedp.Cancel(t.ctx); err != nil {
		return err
	}
	if t.cancel != nil {
		t.cancel()
	}
	return nil
}

// Close closes the chromedp tab (the registry entry is CloseTab's job;
// Tab.Close only drops this handle's page).
func (t *chromedpTab) Close() error {
	err := t.shutdown()
	if t.driver != nil {
		t.driver.mu.Lock()
		delete(t.driver.tabs, t.id)
		if t.targetID != "" {
			delete(t.driver.byTarget, t.targetID)
		}
		t.driver.mu.Unlock()
	}
	return err
}

// Reload reloads the page via a location.reload evaluation (pointer-side,
// like rod's and the Dia path's tab-level reload — never a raw CDP
// Page.reload from turn's own tab lane), then waits for the new document
// to finish loading. The evaluate itself may report the execution context
// being destroyed by the navigation; that is the reload landing, not a
// failure.
func (t *chromedpTab) Reload(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return fmt.Errorf("%w: tab %d", turn.ErrTabClosed, t.id)
	}
	runCtx, stop := t.runCtx(ctx)
	defer stop()
	if _, err := chromedp.Run(runCtx, chromedp.Evaluate[any](`location.reload()`)); err != nil {
		if !isNavDestroyed(err) {
			return fmt.Errorf("browserdriver: chromedp reload: %w", err)
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		state, err := chromedp.Run(runCtx, chromedp.Evaluate[string](`document.readyState`))
		if err == nil && state == "complete" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("browserdriver: chromedp reload: page not complete after 15s (last err=%v)", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func isNavDestroyed(err error) bool {
	s := err.Error()
	return strings.Contains(s, "Execution context was destroyed") ||
		strings.Contains(s, "Inspected target navigated or closed")
}

// Eval evaluates script in the page and returns the page value as JSON
// text (the turn.Tab contract):
//   - a string result (e.g. JSON.stringify(...) in the Sample scripts)
//     comes back verbatim;
//   - any other value is marshalled to its JSON text;
//   - a JS exception is an error, never a fabricated "{}".
//
// Unlike rod's Eval the script is NOT wrapped as a function: chromedp's
// Evaluate takes the expression as-is (and awaits a promise result, like
// rod's ByPromise).
func (t *chromedpTab) Eval(ctx context.Context, script string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return "", fmt.Errorf("%w: tab %d", turn.ErrTabClosed, t.id)
	}
	runCtx, stop := t.runCtx(ctx)
	defer stop()
	v, err := chromedp.Run(runCtx, chromedp.Evaluate[any](script, chromedp.EvalAwaitPromise))
	if err != nil {
		return "", fmt.Errorf("browserdriver: chromedp eval: %w", err)
	}
	if s, ok := v.(string); ok {
		return s, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("browserdriver: chromedp eval result: %w", err)
	}
	return string(b), nil
}

// CDP dispatches one raw CDP method on this tab's session and returns the
// result member (the tabdriver.CDP contract), shaped exactly like rod.go:
// the session call already decodes the protocol result member, and when
// that is a map its "result" member is returned (so Runtime.evaluate
// yields the RemoteObject {type, value}); a nil/empty result returns nil.
// The method travels as the CDP method name; params are the method's
// params object.
func (t *chromedpTab) CDP(ctx context.Context, method string, params map[string]any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, fmt.Errorf("%w: tab %d", turn.ErrTabClosed, t.id)
	}
	if params == nil {
		params = map[string]any{}
	}
	runCtx, stop := t.runCtx(ctx)
	defer stop()
	var result any
	err := chromedp.Do(runCtx, chromedp.Func(func(ctx context.Context, tgt *chromedp.Target) error {
		return tgt.Call(ctx, method, params, &result)
	}))
	if err != nil {
		return nil, fmt.Errorf("browserdriver: chromedp cdp %s: %w", method, err)
	}
	if m, ok := result.(map[string]any); ok {
		return m["result"], nil
	}
	return result, nil
}

// Compile-time seam checks.
var (
	_ Browser     = (*Chromedp)(nil)
	_ turn.Driver = (*Chromedp)(nil)
	_ turn.Tab    = (*chromedpTab)(nil)
)
