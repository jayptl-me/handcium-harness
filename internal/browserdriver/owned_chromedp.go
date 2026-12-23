//go:build linux || darwin

package browserdriver

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/jayptl-me/handcium-harness/turn"
)

var errUnverifiedWindow = errors.New("browserdriver: owned Chromium target/window not verified")

// An opt-in caller may use the fixed stage for synthetic diagnostics.
// The error itself never includes a target ID, URL, path or browser output.
type ownedChromeStage string

func (s ownedChromeStage) Error() string              { return errUnverifiedWindow.Error() }
func (s ownedChromeStage) Unwrap() error              { return errUnverifiedWindow }
func (s ownedChromeStage) HandciumSmokeStage() string { return string(s) }

// OwnedWindowDriver is the opt-in turn driver for one exact, trusted home in
// the locally launched Harness Chromium. It does not attach to a system
// browser, enumerate tabs, accept target IDs from a caller, or fall back to
// the front window. It is not an account-authorization boundary: callers must
// select and authorize the dedicated profile and site before launching.
func (c *Chromedp) OwnedWindowDriver(ctx context.Context, home string) (turn.Driver, error) {
	u, err := url.Parse(home)
	if ctx.Err() != nil || err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" ||
		(u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback())) ||
		!privateOwnedProfile(c.profile) {
		return nil, errUnverifiedWindow
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.started || c.browserCtx == nil {
		return nil, errUnverifiedWindow
	}
	cc := chromedp.FromContext(c.browserCtx)
	if cc == nil || cc.Browser == nil || cc.Browser.Process() == nil || cc.Target == nil || cc.Target.TargetID == "" {
		return nil, errUnverifiedWindow
	}
	return &ownedChromeDriver{
		parent: c, browser: cc.Browser, root: c.browserCtx, bootTarget: cc.Target.TargetID, home: home,
		scheme: u.Scheme, host: u.Host, tabs: make(map[int]*ownedChromeTab),
	}, nil
}

func privateOwnedProfile(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return false
	}
	fi, err := os.Lstat(path)
	if err != nil || !fi.IsDir() || fi.Mode().Perm()&0077 != 0 {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}

type ownedChromeDriver struct {
	parent             *Chromedp
	browser            *chromedp.Browser
	root               context.Context
	bootTarget         target.ID
	home, scheme, host string

	mu      sync.Mutex
	pending *ownedChromeTab
	tabs    map[int]*ownedChromeTab
}

type ownedChromeTab struct {
	*chromedpTab
	owner     *ownedChromeDriver
	window    int
	navigated bool
}

func (d *ownedChromeDriver) current() bool {
	d.parent.mu.Lock()
	defer d.parent.mu.Unlock()
	return d.parent.started && d.parent.browserCtx == d.root && d.root.Err() == nil
}

func (d *ownedChromeDriver) observedWindow(ctx context.Context, tab *chromedpTab) (int, error) {
	if ctx.Err() != nil || !d.current() || tab == nil || tab.isClosed() || tab.targetID == "" || tab.targetID == string(d.bootTarget) {
		return 0, errUnverifiedWindow
	}
	cc := chromedp.FromContext(tab.ctx)
	if cc == nil || cc.Browser != d.browser || cc.Target == nil ||
		string(cc.Target.TargetID) != tab.targetID {
		return 0, errUnverifiedWindow
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var result struct {
		WindowID int `json:"windowId"`
	}
	err := d.browser.Call(probe, "Browser.getWindowForTarget", map[string]string{"targetId": tab.targetID}, &result)
	if err != nil || result.WindowID <= 0 {
		return 0, errUnverifiedWindow
	}
	return result.WindowID, nil
}

// EnsureWindow reserves one fresh blank target in this browser. Claim will
// navigate that exact target rather than relying on tab-placement defaults.
func (d *ownedChromeDriver) EnsureWindow(ctx context.Context) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pending != nil {
		if win, err := d.observedWindow(ctx, d.pending.chromedpTab); err == nil && win == d.pending.window {
			return win, nil
		}
		if ctx.Err() == nil {
			// A changed reservation fails this attempt. Release only our exact
			// target if it is still an unused blank page. A later call may
			// reserve anew; this attempt never falls back to another target.
			d.closeCreated(d.pending.chromedpTab, true)
			d.pending = nil
		}
		return 0, errUnverifiedWindow
	}
	if ctx.Err() != nil || !d.current() {
		return 0, errUnverifiedWindow
	}
	create, cancelCreate := context.WithTimeout(ctx, 3*time.Second)
	defer cancelCreate()
	var created struct {
		TargetID target.ID `json:"targetId"`
	}
	if err := d.browser.Call(create, "Target.createTarget", map[string]string{"url": "about:blank"}, &created); err != nil ||
		created.TargetID == "" || created.TargetID == d.bootTarget {
		// If no ID was received, do not enumerate or guess what to close.
		return 0, errUnverifiedWindow
	}
	tabCtx, stopTab := chromedp.NewContext(d.root, chromedp.WithTargetID(created.TargetID))
	tab := &chromedpTab{ctx: tabCtx, cancel: stopTab, driver: d.parent, targetID: string(created.TargetID)}
	// First Run owns the target's CDP event reader for the tab's lifetime.
	// A derived bootstrap context would kill that reader on return. Apply
	// only a startup watchdog which stops the long-lived tab on failure.
	stopWatching := context.AfterFunc(create, stopTab)
	attachErr := chromedp.Do(tabCtx)
	disarmed := stopWatching()
	if attachErr != nil || !disarmed || create.Err() != nil || tabCtx.Err() != nil {
		d.closeCreated(tab, true)
		stopTab()
		return 0, ownedChromeStage("ensure_attach")
	}
	win, err := d.observedWindow(ctx, tab)
	page, pageErr := d.targetURL(ctx, tab.targetID)
	if err != nil || pageErr != nil || page != "about:blank" {
		d.closeCreated(tab, true)
		return 0, ownedChromeStage("ensure_window_or_blank")
	}
	d.pending = &ownedChromeTab{chromedpTab: tab, owner: d, window: win}
	return win, nil
}

func (d *ownedChromeDriver) closeCreated(tab *chromedpTab, blankOnly bool) {
	// Use only the exact page target returned by this browser's create call;
	// never hunt for an absent or replaced target by window, URL or title.
	cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	u, err := d.targetURL(cleanup, tab.targetID)
	if err != nil || (blankOnly && u != "about:blank") {
		return
	}
	if d.browser.Call(cleanup, "Target.closeTarget", map[string]string{"targetId": tab.targetID}, nil) == nil {
		tab.cancel()
	}
}

func (d *ownedChromeDriver) targetURL(ctx context.Context, id string) (string, error) {
	if ctx.Err() != nil || !d.current() || id == "" || id == string(d.bootTarget) {
		return "", errUnverifiedWindow
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var result struct {
		Info struct {
			ID   string `json:"targetId"`
			Type string `json:"type"`
			URL  string `json:"url"`
		} `json:"targetInfo"`
	}
	err := d.browser.Call(probe, "Target.getTargetInfo", map[string]string{"targetId": id}, &result)
	if err != nil || result.Info.ID != id || result.Info.Type != "page" || result.Info.URL == "" {
		return "", errUnverifiedWindow
	}
	return result.Info.URL, nil
}

func (d *ownedChromeDriver) Claim(ctx context.Context, home string, _ bool, window int) (turn.Tab, int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	t := d.pending
	if t == nil || home != d.home || window <= 0 || window != t.window {
		return nil, 0, errUnverifiedWindow
	}
	d.pending = nil
	page, pageErr := d.targetURL(ctx, t.targetID)
	if err := t.verify(ctx); err != nil || pageErr != nil || page != "about:blank" {
		d.closeCreated(t.chromedpTab, true)
		return nil, 0, ownedChromeStage("claim_before_navigation")
	}
	runCtx, cancel := t.runCtx(ctx)
	defer cancel()
	if err := chromedp.Do(runCtx, chromedp.Navigate(d.home)); err != nil {
		d.closeCreated(t.chromedpTab, false)
		return nil, 0, ownedChromeStage("claim_navigation")
	}
	t.navigated = true
	if t.verify(ctx) != nil {
		d.closeCreated(t.chromedpTab, false)
		return nil, 0, ownedChromeStage("claim_after_navigation")
	}
	// Keep owned tabs separate from the legacy driver's caller-echo registry.
	d.parent.mu.Lock()
	d.parent.nextID++
	t.id = d.parent.nextID
	d.parent.mu.Unlock()
	d.tabs[t.id] = t
	return t, t.window, nil
}

func (d *ownedChromeDriver) ActivateTab(ctx context.Context, id int) error {
	// No focus stealing. Validate that this is still the exact owned target.
	_, err := d.Attach(ctx, id)
	return err
}

func (d *ownedChromeDriver) Attach(ctx context.Context, id int) (turn.Tab, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	t := d.tabs[id]
	if t == nil || t.verify(ctx) != nil {
		return nil, turn.ErrTabClosed
	}
	return t, nil
}

func (d *ownedChromeDriver) CloseTab(ctx context.Context, id int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	t := d.tabs[id]
	if t == nil || t.verify(ctx) != nil {
		return turn.ErrTabClosed
	}
	delete(d.tabs, id)
	return t.shutdown()
}

func (d *ownedChromeDriver) TidyWindows(ctx context.Context) error {
	// Never close other windows. The owned browser must be stopped by its
	// caller on a failed turn.Open or when this one-shot lane finishes.
	return ctx.Err()
}

func (t *ownedChromeTab) verify(ctx context.Context) error {
	got, err := t.owner.observedWindow(ctx, t.chromedpTab)
	if err != nil || got != t.window {
		return errUnverifiedWindow
	}
	if t.navigated {
		d := t.owner
		raw, err := d.targetURL(ctx, t.targetID)
		u, parseErr := url.Parse(raw)
		if err != nil || parseErr != nil || u.User != nil || u.Scheme != d.scheme || u.Host != d.host {
			return errUnverifiedWindow
		}
	}
	return nil
}

func (t *ownedChromeTab) Eval(ctx context.Context, script string) (string, error) {
	if err := t.verify(ctx); err != nil {
		return "", err
	}
	return t.chromedpTab.Eval(ctx, script)
}

func (t *ownedChromeTab) CDP(ctx context.Context, method string, params map[string]any) (any, error) {
	switch method {
	case "Input.insertText", "Input.dispatchKeyEvent", "Page.reload":
	default:
		return nil, errUnverifiedWindow
	}
	if err := t.verify(ctx); err != nil {
		return nil, err
	}
	return t.chromedpTab.CDP(ctx, method, params)
}

func (t *ownedChromeTab) Reload(ctx context.Context) error {
	if err := t.verify(ctx); err != nil {
		return err
	}
	return t.chromedpTab.Reload(ctx)
}

func (t *ownedChromeTab) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return t.owner.CloseTab(ctx, t.id)
}

var (
	_ turn.Driver = (*ownedChromeDriver)(nil)
	_ turn.Tab    = (*ownedChromeTab)(nil)
)
