package browserdriver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/jayptl-me/handcium-harness/turn"
	playwright "github.com/mxschmitt/playwright-go"
)

// Playwright is the THIRD real driver (Unit 5, PLAN.md §3.1): playwright-go
// (module github.com/mxschmitt/playwright-go, the canonical home since the
// playwright-community rename — the old import path no longer resolves)
// behind the same Browser seam as rod and the stub, labelled best-effort
// (PLAN.md §3.1, D14) until this file proves its raw-CDP parity.
//
// Parity target is exactly what the reused handcium code sends over
// turn.Tab.CDP: Input.insertText (turn.typeByCDP), Input.dispatchKeyEvent
// (turn.pressEnterKeys / models.dismiss), Input.dispatchMouseEvent at
// coordinates (models.click), Page.reload (turn's frozen-page path) and
// Runtime.evaluate returning its result member (tabdriver.CDP's contract,
// mirrored by rod's CDP). Playwright exposes those through a raw CDP
// session (BrowserContext.NewCDPSession), so:
//
//   - CDP() is that session's Send, returning the reply's "result" member
//     (nil for an empty result, like rod and tabdriver);
//   - Eval() is Runtime.evaluate over the same session (returnByValue +
//     awaitPromise), NOT Page.Evaluate: an arbitrary page expression script
//     is evaluated as-is, a string result comes back verbatim as JSON text,
//     any other value is marshalled, and a JS exception is an error — never
//     a fabricated "{}" (rod's Eval has the same contract);
//   - Reload() is playwright's page reload (location.reload semantics,
//     like rod's), while raw CDP "Page.reload" stays available through CDP.
//
// The browser is launched with launchPersistentContext on the plugin
// profile dir (never storageState, never a user's real profile), so
// cookies/localStorage persist across Stop/restart on the same dir
// (PLAN.md §3.4), and turn.BridgePollers/BridgeAsleepNote are wired
// "awake" at Start (PLAN.md §3.3), restored at Stop.
//
// Install: playwright-go needs its Node driver plus a browser binary
// before Run() works. Start therefore calls playwright.Install (driver +
// chromium, into the user's ms-playwright caches) once per Start — the
// cli skips what is already installed — mirroring rod downloading its
// Chromium on first launch. When the bundled-browser launch fails, Start
// retries once with a cached Chromium it can find (a ms-playwright cache
// or rod's cache): whether the driver accepts a non-bundled executable at
// all is measured on the VM, not assumed (see RECEIPT.md Unit 5).
//
// Unit 7 build alignment: this bundled Chromium is the ONE binary all
// three drivers launch (rod via launcher.Bin, chromedp via ExecPath —
// see alignedChromiumPath below), so a profile's cookie store stays
// readable across a driver switch instead of being lost on the
// playwright(156) → rod(128) downgrade measured in Unit 6.
//
// Known playwright-go limits (honest gaps, D14): its operations take no
// Go context, so ctx is honoured by pre-check only, never mid-operation;
// Install inside Start can run long on a cold cache.
type Playwright struct {
	mu      sync.Mutex
	profile string
	started bool
	headed  bool
	exePath string
	// resolvedExec is the executable Start actually launched (Unit 7
	// build alignment: usually the shared aligned Chromium).
	resolvedExec string
	pw      *playwright.Playwright
	ctx     playwright.BrowserContext
	nextID  int
	tabs    map[int]*playwrightTab
	prev    *bridgePrev
}

// bridgePrev is the saved turn bridge seams, restored at Stop. It lives
// here (not shared with rod.go) because rod's copy is unexported to its
// own type; the wiring logic is the same two assignments.
type bridgePrev struct {
	pollers func() *int
	note    func() string
}

// PlaywrightOption configures a Playwright driver.
type PlaywrightOption func(*Playwright)

// WithExecutablePath points the driver at a specific Chromium executable
// instead of playwright's bundled one. Playwright warns non-bundled paths
// are at the user's risk; the VM proves whether it works (Unit 5 receipt).
func WithExecutablePath(path string) PlaywrightOption {
	return func(p *Playwright) { p.exePath = path }
}

// NewPlaywright returns a playwright-go Browser keyed to profileDir
// ("" → "playwright-profile").
func NewPlaywright(profileDir string, opts ...PlaywrightOption) *Playwright {
	p := &Playwright{profile: profileDir, tabs: map[int]*playwrightTab{}}
	if p.profile == "" {
		p.profile = "playwright-profile"
	}
	for _, o := range opts {
		o(p)
	}
	return p
}

// Start installs the driver/browser if needed, launches persistent
// context on the profile dir (headless unless headed), and wires
// turn.BridgePollers/BridgeAsleepNote "awake". A second Start is an
// error; a failed launch leaves nothing half-wired.
func (p *Playwright) Start(ctx context.Context, headed bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.started {
		return errors.New("browserdriver: playwright already started")
	}
	if p.profile == "" {
		return errors.New("browserdriver: playwright needs a profile dir")
	}
	if err := os.MkdirAll(p.profile, 0o700); err != nil {
		return fmt.Errorf("browserdriver: profile dir: %w", err)
	}
	if p.exePath != "" {
		if _, err := os.Stat(p.exePath); err != nil {
			return fmt.Errorf("browserdriver: playwright executable %q: %w", p.exePath, err)
		}
	}

	pw, err := p.runDriverLocked()
	if err != nil {
		return err
	}
	bctx, err := p.launchLocked(pw, headed)
	if err != nil {
		_ = pw.Stop()
		return err
	}

	p.pw, p.ctx = pw, bctx
	p.started, p.headed = true, headed
	p.wireBridgesLocked()
	return nil
}

// runDriverLocked installs (driver, and the chromium browser unless an
// explicit executable was given) then starts the playwright driver.
func (p *Playwright) runDriverLocked() (*playwright.Playwright, error) {
	installOpts := &playwright.RunOptions{Stdout: io.Discard, Stderr: io.Discard}
	if p.exePath != "" {
		installOpts.SkipInstallBrowsers = true
	} else {
		installOpts.Browsers = []string{"chromium"}
	}
	if err := playwright.Install(installOpts); err != nil {
		return nil, fmt.Errorf("browserdriver: playwright install: %w", err)
	}
	pw, err := playwright.Run(&playwright.RunOptions{SkipInstallBrowsers: true})
	if err != nil {
		return nil, fmt.Errorf("browserdriver: playwright run: %w", err)
	}
	return pw, nil
}

// launchLocked launches the persistent context on the profile dir. An
// explicit executable is used directly; otherwise playwright's default
// bundled launch is used (Unit 7 alignment: the bundled build — full
// Chromium headed, its same-version headless-shell sibling headless).
// Forcing the full binary via ExecutablePath was measured on the VM to
// break leg 2's localStorage read-back (chromedp-written profile reads
// ls="" under playwright-full, cookie equal; controls in
// alignment_controls_test.go pass), while the default bundled launch
// reads it back — so alignment here is same build/version everywhere,
// with rod/chromedp pointed at playwright's bundled full executable.
// On failure, a cached Chromium (ms-playwright or rod) is retried
// once; the fallback is recorded in the error if both fail.
func (p *Playwright) launchLocked(pw *playwright.Playwright, headed bool) (playwright.BrowserContext, error) {
	launch := func(exe string) (playwright.BrowserContext, error) {
		opts := playwright.BrowserTypeLaunchPersistentContextOptions{
			Headless:        playwright.Bool(!headed),
			ChromiumSandbox: playwright.Bool(false),
		}
		if exe != "" {
			opts.ExecutablePath = playwright.String(exe)
		}
		return pw.Chromium.LaunchPersistentContext(p.profile, opts)
	}
	if ep := pw.Chromium.ExecutablePath(); ep != "" {
		rememberAlignedChromium(ep)
	}
	if p.exePath != "" {
		bctx, err := launch(p.exePath)
		if err != nil {
			return nil, fmt.Errorf("browserdriver: playwright launchPersistentContext (%s): %w", p.exePath, err)
		}
		p.resolvedExec = p.exePath
		return bctx, nil
	}
	bctx, err := launch("")
	if err == nil {
		p.resolvedExec = pw.Chromium.ExecutablePath()
		return bctx, nil
	}
	cand := findCachedChromium()
	if cand == "" {
		return nil, fmt.Errorf("browserdriver: playwright launchPersistentContext: %w", err)
	}
	bctx2, err2 := launch(cand)
	if err2 != nil {
		return nil, fmt.Errorf("browserdriver: playwright launchPersistentContext: %w; cached executable %s retry: %v", err, cand, err2)
	}
	p.resolvedExec = cand
	return bctx2, nil
}

// findCachedChromium locates a Chromium binary already on disk: a
// ms-playwright cache (full chromium, then the headless shell), else
// rod's cache (findRodChromium, detached.go). "" when none is cached.
func findCachedChromium() string {
	cacheDir, err := os.UserCacheDir()
	if err == nil {
		patterns := []string{
			filepath.Join(cacheDir, "ms-playwright", "chromium-*", "chrome-linux64", "chrome"),
			filepath.Join(cacheDir, "ms-playwright", "chromium-*", "chrome-linux", "chrome"),
			filepath.Join(cacheDir, "ms-playwright", "chromium_headless_shell-*", "chrome-headless-shell-linux64", "chrome-headless-shell"),
		}
		for _, pattern := range patterns {
			matches, _ := filepath.Glob(pattern)
			sort.Sort(sort.Reverse(sort.StringSlice(matches)))
			for _, cand := range matches {
				if fi, err := os.Stat(cand); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
					return cand
				}
			}
		}
	}
	return findRodChromium()
}

// ---- Unit 7: one aligned Chromium for every driver -------------------------
//
// Unit 6 measured the failure this fixes: a profile written by
// playwright's bundled Chromium (Chrome for Testing 156.0.8078.4,
// chromium-1248) reopened by rod's own downloaded Chromium 128 reads
// the persistent cookie back empty (localStorage survives). The fix is
// build alignment, not re-login: every driver launches playwright's
// bundled build, resolved in this one place — rod and chromedp via
// the bundled full executable, playwright itself via its default
// bundled launch (headless: the same build's headless-shell binary;
// forcing the full binary there was measured to lose localStorage on
// a chromedp-written profile, see launchLocked).
//
// alignedChromiumPath returns playwright's bundled Chromium executable
// as installed on disk: the revision is read from the installed
// playwright-go driver's browsers.json (ms-playwright-go/*/package),
// so the choice tracks the pinned playwright-go version instead of
// whatever else happens to share the cache (a glob-highest pick could
// land on a stale chromium-1255 another lane installed). Once a
// Playwright driver has Run, its Chromium.ExecutablePath() — the same
// file — is remembered and wins. "" when no bundled Chromium is
// installed yet; callers then keep their previous behaviour (rod
// downloads its own, chromedp discovers, playwright launches bundled),
// which is NOT aligned — installing playwright's browser once (any
// Playwright Start) makes the aligned path resolvable from then on.
var alignedChromium struct {
	mu   sync.Mutex
	path string
}

func alignedChromiumPath() string {
	alignedChromium.mu.Lock()
	if alignedChromium.path != "" {
		p := alignedChromium.path
		alignedChromium.mu.Unlock()
		return p
	}
	alignedChromium.mu.Unlock()
	p := playwrightBundledChromium()
	if p != "" {
		rememberAlignedChromium(p)
	}
	return p
}

// rememberAlignedChromium records p (when it is an existing file) as
// the shared binary. A playwright ExecutablePath overwrites an earlier
// cache-derived guess: it is authoritative for the pinned library.
func rememberAlignedChromium(p string) {
	if p == "" {
		return
	}
	if fi, err := os.Stat(p); err != nil || fi.IsDir() {
		return
	}
	alignedChromium.mu.Lock()
	alignedChromium.path = p
	alignedChromium.mu.Unlock()
}

// playwrightBundledChromium reads the chromium revision from the
// installed playwright-go driver's browsers.json and returns that
// revision's full-chromium executable in the ms-playwright cache.
func playwrightBundledChromium() string {
	rev := playwrightDriverRevision("chromium")
	if rev == "" {
		return ""
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	for _, cand := range []string{
		filepath.Join(cacheDir, "ms-playwright", "chromium-"+rev, "chrome-linux64", "chrome"),
		filepath.Join(cacheDir, "ms-playwright", "chromium-"+rev, "chrome-linux", "chrome"),
		filepath.Join(cacheDir, "ms-playwright", "chromium-"+rev, "chrome"),
	} {
		if fi, err := os.Stat(cand); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return cand
		}
	}
	return ""
}

// playwrightBundledHeadlessShell is playwrightBundledChromium's
// headless-shell sibling (same build/version, the binary playwright
// itself launches headless), from the same installed driver's
// browsers.json.
func playwrightBundledHeadlessShell() string {
	rev := playwrightDriverRevision("chromium-headless-shell")
	if rev == "" {
		return ""
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	for _, cand := range []string{
		filepath.Join(cacheDir, "ms-playwright", "chromium_headless_shell-"+rev, "chrome-headless-shell-linux64", "chrome-headless-shell"),
		filepath.Join(cacheDir, "ms-playwright", "chromium_headless_shell-"+rev, "chrome-headless-shell-linux", "chrome-headless-shell"),
	} {
		if fi, err := os.Stat(cand); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return cand
		}
	}
	return ""
}

// alignedChromiumFor resolves the shared binary for a launch of the
// given headedness: headed → the bundled full Chromium; headless →
// its headless-shell sibling (falling back to the full binary when no
// shell is installed). Unit 7 measured why the headedness matters at
// the aligned 156 build: a profile written by the FULL binary carries
// localStorage in the new Default/LocalStorage file, which
// playwright's headless (shell) launch cannot read (ls="" with the
// cookie equal, leg 2) — while the shell binary writes the legacy
// LevelDB store every driver reads. Playwright's own default launch
// already picks shell/full exactly this way; rod and chromedp now
// match it through this one resolver.
func alignedChromiumFor(headed bool) string {
	if headed {
		return alignedChromiumPath()
	}
	if p := playwrightBundledHeadlessShell(); p != "" {
		return p
	}
	return alignedChromiumPath()
}

// playwrightDriverRevision returns the revision browsers.json of the
// installed playwright-go driver lists for browserName ("" if none).
func playwrightDriverRevision(browserName string) string {
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	files, _ := filepath.Glob(filepath.Join(cacheDir, "ms-playwright-go", "*", "package", "browsers.json"))
	sort.Sort(sort.Reverse(sort.StringSlice(files)))
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var doc struct {
			Browsers []struct {
				Name     string `json:"name"`
				Revision string `json:"revision"`
			} `json:"browsers"`
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			continue
		}
		for _, b := range doc.Browsers {
			if b.Name == browserName && b.Revision != "" {
				return b.Revision
			}
		}
	}
	return ""
}

// ExecutablePath reports the bundled executable Start launched
// ("" before Start). In a headless launch playwright's process is the
// same build's headless-shell sibling of this path; headed, it is this
// full executable itself.
func (p *Playwright) ExecutablePath() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.resolvedExec
}

// wireBridgesLocked wires turn.BridgePollers/BridgeAsleepNote "awake"
// (PLAN §3.3), remembering previous values for Stop. Caller holds p.mu.
func (p *Playwright) wireBridgesLocked() {
	p.prev = &bridgePrev{pollers: turn.BridgePollers, note: turn.BridgeAsleepNote}
	turn.BridgeAsleepNote = func() string { return "" }
	turn.BridgePollers = func() *int {
		p.mu.Lock()
		alive := p.started
		p.mu.Unlock()
		if !alive {
			zero := 0
			return &zero
		}
		one := 1
		return &one
	}
}

// Stop closes the persistent context gracefully (so cookies/localStorage
// flush to the profile), stops the playwright driver, and restores the
// bridge seams. The profile dir is kept: logins persist across a restart
// on the same dir (§3.4). Stopping a never-started driver is an error.
func (p *Playwright) Stop() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.started {
		return errors.New("browserdriver: playwright not started")
	}
	p.started = false
	var firstErr error
	if p.ctx != nil {
		if err := p.ctx.Close(); err != nil {
			firstErr = fmt.Errorf("browserdriver: playwright context close: %w", err)
		}
		p.ctx = nil
	}
	if p.pw != nil {
		if err := p.pw.Stop(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("browserdriver: playwright stop: %w", err)
		}
		p.pw = nil
	}
	p.tabs = map[int]*playwrightTab{}
	if p.prev != nil {
		turn.BridgePollers = p.prev.pollers
		turn.BridgeAsleepNote = p.prev.note
		p.prev = nil
	}
	return firstErr
}

// Driver returns the playwright driver as a turn.Driver (itself).
func (p *Playwright) Driver() turn.Driver { return p }

// ProfileDir is the profile directory the persistent context is keyed to.
func (p *Playwright) ProfileDir() string { return p.profile }

// Headed reports whether Start was called headed.
func (p *Playwright) Headed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.headed
}

var errPlaywrightNotStarted = errors.New("browserdriver: playwright not started")

// ---- turn.Driver: faked window semantics (PLAN.md §3.1) --------------------

// EnsureWindow fakes the window: there is exactly one implicit window (0).
func (p *Playwright) EnsureWindow(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.started {
		return 0, errPlaywrightNotStarted
	}
	return 0, nil
}

// Claim opens a new playwright page at url and registers it under the next
// int id (1-based; 0 is never a real tab). The persistent context's
// initial page is reused for the first tab instead of leaving an orphan
// blank page behind. windowID passes through unchanged, as the Dia and
// rod drivers do.
func (p *Playwright) Claim(ctx context.Context, url string, active bool, windowID int) (turn.Tab, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.started || p.ctx == nil {
		return nil, 0, errPlaywrightNotStarted
	}
	var page playwright.Page
	if len(p.tabs) == 0 {
		if pages := p.ctx.Pages(); len(pages) > 0 {
			page = pages[0]
		}
	}
	if page == nil {
		var err error
		page, err = p.ctx.NewPage()
		if err != nil {
			return nil, 0, fmt.Errorf("browserdriver: playwright claim: %w", err)
		}
	}
	if url != "" {
		if _, err := page.Goto(url); err != nil {
			_ = page.Close()
			return nil, 0, fmt.Errorf("browserdriver: playwright claim goto: %w", err)
		}
	}
	p.nextID++
	id := p.nextID
	tab := &playwrightTab{id: id, page: page, bctx: p.ctx, driver: p}
	p.tabs[id] = tab
	return tab, windowID, nil
}

// ActivateTab is a faked no-op: the playwright driver has no windows to
// activate (PLAN.md §3.1 faked window semantics, same as rod).
func (p *Playwright) ActivateTab(ctx context.Context, tabID int) error {
	return ctx.Err()
}

// Attach returns the registered tab, or ErrTabClosed when it is gone
// (or id 0, which is never a real tab). Liveness is the page's own
// closed state as playwright tracks it.
func (p *Playwright) Attach(ctx context.Context, tabID int) (turn.Tab, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.started {
		return nil, errPlaywrightNotStarted
	}
	tab, ok := p.tabs[tabID]
	if !ok {
		return nil, fmt.Errorf("%w: tab %d", turn.ErrTabClosed, tabID)
	}
	if tab.page.IsClosed() {
		delete(p.tabs, tabID)
		return nil, fmt.Errorf("%w: tab %d", turn.ErrTabClosed, tabID)
	}
	return tab, nil
}

// CloseTab detaches the tab's CDP session, closes the page and removes
// it from the registry. Closing an unknown tab errors, so a double
// close cannot pass silently.
func (p *Playwright) CloseTab(ctx context.Context, tabID int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.started {
		return errPlaywrightNotStarted
	}
	tab, ok := p.tabs[tabID]
	if !ok {
		return fmt.Errorf("%w: tab %d", turn.ErrTabClosed, tabID)
	}
	delete(p.tabs, tabID)
	tab.detach()
	if err := tab.page.Close(); err != nil {
		return fmt.Errorf("browserdriver: playwright close tab %d: %w", tabID, err)
	}
	return nil
}

// TidyWindows is a faked no-op: there are no empty shells to remove.
func (p *Playwright) TidyWindows(ctx context.Context) error { return ctx.Err() }

// ---- turn.Tab: the playwright page ------------------------------------------

type playwrightTab struct {
	mu      sync.Mutex
	id      int
	page    playwright.Page
	bctx    playwright.BrowserContext
	driver  *Playwright
	session playwright.CDPSession
}

// ID is the registry int id (the plugin's own numbering, 1-based).
func (t *playwrightTab) ID() int { return t.id }

// Close detaches the CDP session, closes the page, and removes the
// registry entry (same shape as rodTab.Close).
func (t *playwrightTab) Close() error {
	t.detach()
	err := t.page.Close()
	if t.driver != nil {
		t.driver.mu.Lock()
		delete(t.driver.tabs, t.id)
		t.driver.mu.Unlock()
	}
	return err
}

func (t *playwrightTab) detach() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.session != nil {
		_ = t.session.Detach()
		t.session = nil
	}
}

// send dispatches one raw CDP method on this tab's lazily created CDP
// session and returns playwright's decoded reply. A failed send drops
// the cached session so the next call re-attaches instead of reusing a
// dead one; the error itself is returned, never swallowed.
func (t *playwrightTab) send(method string, params map[string]any) (any, error) {
	t.mu.Lock()
	sess := t.session
	if sess == nil {
		var err error
		sess, err = t.bctx.NewCDPSession(t.page)
		if err != nil {
			t.mu.Unlock()
			return nil, fmt.Errorf("browserdriver: playwright new CDP session: %w", err)
		}
		t.session = sess
	}
	t.mu.Unlock()

	if params == nil {
		params = map[string]any{}
	}
	res, err := sess.Send(method, params)
	if err != nil {
		t.mu.Lock()
		if t.session == sess {
			t.session = nil
		}
		t.mu.Unlock()
		return nil, err
	}
	return res, nil
}

// Reload reloads the page and waits for it to load (playwright's own
// reload, location.reload semantics like rod's). Raw CDP "Page.reload"
// stays available through CDP for turn's frozen-page path, which sends
// it there itself.
func (t *playwrightTab) Reload(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := t.page.Reload(); err != nil {
		return fmt.Errorf("browserdriver: playwright reload: %w", err)
	}
	return nil
}

// Eval evaluates script in the page via raw CDP Runtime.evaluate and
// returns the page value as JSON text (the turn.Tab contract):
//   - a string result (e.g. JSON.stringify(...) in the Sample scripts)
//     comes back verbatim;
//   - any other value is marshalled to its JSON text;
//   - a JS exception is an error, never a fabricated "{}".
func (t *playwrightTab) Eval(ctx context.Context, script string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	res, err := t.send("Runtime.evaluate", map[string]any{
		"expression":    script,
		"returnByValue": true,
		"awaitPromise":  true,
	})
	if err != nil {
		return "", fmt.Errorf("browserdriver: playwright eval: %w", err)
	}
	m, ok := res.(map[string]any)
	if !ok {
		// A non-map reply carries its value directly; marshal it.
		b, merr := json.Marshal(res)
		if merr != nil {
			return "", fmt.Errorf("browserdriver: playwright eval result: %w", merr)
		}
		return string(b), nil
	}
	if exc, present := m["exceptionDetails"]; present && exc != nil {
		return "", fmt.Errorf("browserdriver: playwright eval: %s", playwrightExceptionText(exc))
	}
	remote, ok := m["result"].(map[string]any)
	if !ok {
		return "", errors.New("browserdriver: playwright eval: empty result")
	}
	if remote["type"] == "string" {
		s, _ := remote["value"].(string)
		return s, nil
	}
	b, err := json.Marshal(remote["value"])
	if err != nil {
		return "", fmt.Errorf("browserdriver: playwright eval result: %w", err)
	}
	return string(b), nil
}

// playwrightExceptionText renders a CDP exceptionDetails object as one
// readable line (its exception description when present, else its text).
func playwrightExceptionText(exc any) string {
	m, ok := exc.(map[string]any)
	if !ok {
		return fmt.Sprintf("%v", exc)
	}
	if e, ok := m["exception"].(map[string]any); ok {
		if d, ok := e["description"].(string); ok && d != "" {
			// First line only: stack traces would flood turn errors.
			return strings.SplitN(d, "\n", 2)[0]
		}
	}
	if s, ok := m["text"].(string); ok && s != "" {
		return s
	}
	return fmt.Sprintf("%v", exc)
}

// CDP dispatches one raw CDP method on this tab's session and returns
// the result member (the tabdriver.CDP contract: m["result"] when the
// reply is a map, else the reply itself; an empty result yields nil,
// exactly as rod's wrapper and tabdriver do). This is the path proven
// for Input.insertText, Input.dispatchKeyEvent, Input.dispatchMouseEvent,
// Page.reload and Runtime.evaluate (Unit 5 tests).
func (t *playwrightTab) CDP(ctx context.Context, method string, params map[string]any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	res, err := t.send(method, params)
	if err != nil {
		return nil, fmt.Errorf("browserdriver: playwright cdp %s: %w", method, err)
	}
	if m, ok := res.(map[string]any); ok {
		return m["result"], nil
	}
	return res, nil
}

// Compile-time seam checks.
var (
	_ Browser     = (*Playwright)(nil)
	_ turn.Driver = (*Playwright)(nil)
	_ turn.Tab    = (*playwrightTab)(nil)
)
