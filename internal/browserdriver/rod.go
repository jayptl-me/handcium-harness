package browserdriver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
	"github.com/jayptl-me/handcium-harness/turn"
)

// Rod is the FIRST REAL driver behind the Browser seam (PLAN.md §3.1):
// rod + Chromium (since Unit 7: the one aligned binary every driver
// shares, playwright's bundled Chromium via launcher.Bin when installed;
// rod's own download only as the no-aligned-binary fallback), launched
// with an explicit --user-data-dir = the plugin's profile dir (never a
// user's real profile).
// It speaks the same int-ID registry and faked window semantics as the
// stub (PLAN.md §3.1), and its Tab adapter honours the turn.Tab contract:
// Eval returns the page value as JSON text, CDP returns the result member,
// Reload goes through rod's location.reload evaluation (pointer-side, like
// the Dia path's tab-level reload). turn's own frozen-page path still
// calls CDP "Page.reload" through CDP() below, which rod answers
// normally — correct for a real CDP tab.
type Rod struct {
	mu        sync.Mutex
	profile   string
	started   bool
	headed    bool
	// resolvedBin is the aligned executable a launch resolved (foreground
	// Start or detached launch, Unit 8; "" when rod's own downloaded
	// Chromium was used — the pre-Unit-7 behaviour).
	resolvedBin string
	launcher    *launcher.Launcher
	browser   *rod.Browser
	nextID    int
	tabs      map[int]*rodTab
	byTarget  map[string]int

	// Detached mode (detached.go, PLAN §3.2): the browser outlives this
	// process; controlURL/detachedPID mirror handcium-detached.json.
	detached    bool
	controlURL  string
	detachedPID int

	// turn.BridgePollers / BridgeAsleepNote values wired at Start,
	// restored at Stop so tests stay hermetic (same as the stub).
	prevPollers func() *int
	prevNote    func() string
}

// NewRod returns a rod Browser keyed to profileDir ("" → "rod-profile").
func NewRod(profileDir string) *Rod {
	r := &Rod{profile: profileDir, tabs: map[int]*rodTab{}, byTarget: map[string]int{}}
	if r.profile == "" {
		r.profile = "rod-profile"
	}
	return r
}

// Start launches rod (headless unless headed) with an explicit
// --user-data-dir = the plugin profile, connects, and wires
// turn.BridgePollers / BridgeAsleepNote "awake" (PLAN.md §3.3: unwired,
// every long turn returns bridge_asleep after ~20s). A second Start is an
// error; a failed launch leaves nothing half-wired and no profile behind
// other than the (empty) dir itself.
func (r *Rod) Start(ctx context.Context, headed bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started {
		return errors.New("browserdriver: rod already started")
	}
	if r.profile == "" {
		return errors.New("browserdriver: rod needs a profile dir")
	}
	if err := os.MkdirAll(r.profile, 0o700); err != nil {
		return fmt.Errorf("browserdriver: profile dir: %w", err)
	}

	// Unit 8 stale-singleton recovery, pre-flight: a previous browser
	// killed hard (SIGKILL) leaves Singleton* files behind and the next
	// launch aborts in Chromium's ProcessSingleton (Unit 6 probe). When
	// the recorded owner pid is confirmed dead (zombie-aware pidAlive),
	// clear ONLY those files before launching; when it is alive (or no
	// pid can be determined), refuse with a clear error and delete
	// nothing. Shared with detached launches (detached.go).
	if _, err := clearStaleSingletonsIfDead(r.profile); err != nil {
		return err
	}

	l := r.newRodLauncher(ctx, headed)
	url, err := l.Launch()
	if err != nil {
		// Retry once if a stale singleton set appeared (or was missed)
		// between pre-flight and launch.
		cleaned, cerr := clearStaleSingletonsIfDead(r.profile)
		if cerr != nil {
			return cerr
		}
		if !cleaned {
			return fmt.Errorf("browserdriver: rod launch: %w", err)
		}
		l = r.newRodLauncher(ctx, headed)
		url, err = l.Launch()
		if err != nil {
			return fmt.Errorf("browserdriver: rod launch after stale-singleton cleanup: %w", err)
		}
	}
	browser := rod.New().NoDefaultDevice().ControlURL(url)
	if err := browser.Connect(); err != nil {
		l.Kill()
		return fmt.Errorf("browserdriver: rod connect: %w", err)
	}

	r.launcher, r.browser = l, browser
	r.started, r.headed = true, headed
	r.wireBridgesLocked()
	return nil
}

// newRodLauncher builds a foreground launcher for one Start attempt and
// records the aligned binary it resolved ("" = rod's own download, the
// pre-Unit-7 behaviour). Caller holds r.mu. A fresh launcher per attempt
// matters: a failed Launch leaves the launcher spent, so the Unit 8
// stale-singleton retry builds a new one.
func (r *Rod) newRodLauncher(ctx context.Context, headed bool) *launcher.Launcher {
	l := launcher.New()
	// Unit 7 build alignment: launch the one shared Chromium (playwright's
	// bundled binary, resolved in playwright.go) instead of rod's own
	// download, when it is installed — rod's Chromium 128 cannot read a
	// cookie store written by playwright's 156 (Unit 6, leg 3). Bin with
	// a non-empty path also disables rod's auto-download. When no aligned
	// binary is installed yet, rod keeps its previous download behaviour
	// (documented, unaligned — see alignedChromiumPath).
	r.resolvedBin = ""
	if bin := alignedChromiumFor(headed); bin != "" {
		l.Bin(bin)
		r.resolvedBin = bin
	}
	// Explicit --user-data-dir = the plugin profile (never a user profile).
	// We never call launcher Cleanup — that path removes the user-data-dir;
	// the dir must survive Stop so logins persist (§3.4, §5 step 3).
	l.UserDataDir(r.profile)
	l.Headless(!headed)
	// The sandbox cannot run in every headless VM/CI; be explicit so a
	// root run does not die on "Running as root without --no-sandbox".
	l.NoSandbox(true)
	l.Context(ctx)
	return l
}

// singletonFileNames are the ONLY files stale-singleton recovery may
// remove from a profile. Nothing else in the profile is ever touched by
// it — in particular no cookie/localStorage store is deleted or altered.
var singletonFileNames = []string{"SingletonLock", "SingletonSocket", "SingletonCookie", "DevToolsActivePort"}

// clearStaleSingletonsIfDead implements Unit 8 SIGKILL recovery for every
// rod launch path (foreground Start, detached exec and detached launcher
// fallback). If stale Singleton* files remain in profile whose recorded
// owner pid is confirmed dead (pidAlive: kill(pid,0) plus the /proc state
// check that treats a zombie as dead, Unit 3), it removes ONLY
// singletonFileNames and reports cleaned=true so the caller retries the
// launch once. If any recorded pid is alive, it refuses — deleting
// nothing — with a clear error naming the pid; the same refusal applies
// when singleton files are present but no owner pid can be determined
// (never guess-delete a lock). With no SingletonLock/Socket/Cookie it is
// a no-op: DevToolsActivePort alone never triggers it, because every
// launch rewrites that file (it remains after every graceful stop too).
//
// Measured on the VM (Unit 8 diagnostic): the aligned headless-shell
// binary creates none of the Singleton* files (only DevToolsActivePort
// remains after SIGKILL, and reopen already worked unaided there), while
// full Chromium (rod's old 128) leaves SingletonLock as a symlink to
// "<hostname>-<pid>", SingletonCookie/SingletonSocket as symlinks, all
// surviving SIGKILL — that is the case this helper recovers. Owner pids
// are read from the SingletonLock symlink/file and, for detached
// profiles, handcium-detached.json. Windows/macOS singleton semantics:
// NOT RUN.
func clearStaleSingletonsIfDead(profile string) (bool, error) {
	present := false
	for _, name := range []string{"SingletonLock", "SingletonSocket", "SingletonCookie"} {
		if _, err := os.Lstat(filepath.Join(profile, name)); err == nil {
			present = true
			break
		} else if !os.IsNotExist(err) {
			return false, fmt.Errorf("browserdriver: profile %q singleton check: %w", profile, err)
		}
	}
	if !present {
		return false, nil
	}
	pids := singletonOwnerPIDs(profile)
	if len(pids) == 0 {
		return false, fmt.Errorf("browserdriver: profile %q has stale singleton files but no owner pid could be determined from SingletonLock; refusing to remove lock files", profile)
	}
	for _, pid := range pids {
		if pidAlive(pid) {
			return false, fmt.Errorf("browserdriver: profile %q singleton in use by live browser pid %d (recorded in SingletonLock); refusing to launch and not removing lock files", profile, pid)
		}
	}
	for _, name := range singletonFileNames {
		if err := os.Remove(filepath.Join(profile, name)); err != nil && !os.IsNotExist(err) {
			return false, fmt.Errorf("browserdriver: remove stale singleton %s in profile %q: %w", name, profile, err)
		}
	}
	return true, nil
}

// singletonOwnerPIDs collects the recorded owner pids for a profile:
// the SingletonLock symlink target / file content, plus the detached
// mode record (handcium-detached.json) when present. Deduplicated.
func singletonOwnerPIDs(profile string) []int {
	seen := map[int]bool{}
	var pids []int
	add := func(pid int) {
		if pid > 0 && !seen[pid] {
			seen[pid] = true
			pids = append(pids, pid)
		}
	}
	lockPath := filepath.Join(profile, "SingletonLock")
	if fi, err := os.Lstat(lockPath); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			if target, rerr := os.Readlink(lockPath); rerr == nil {
				add(pidFromSingletonText(target))
			}
		} else if fi.Mode().IsRegular() {
			if data, rerr := os.ReadFile(lockPath); rerr == nil {
				add(pidFromSingletonText(string(data)))
			}
		}
	}
	if data, err := os.ReadFile(filepath.Join(profile, detachedStateFile)); err == nil {
		var st detachedState
		if json.Unmarshal(data, &st) == nil {
			add(st.PID)
		}
	}
	return pids
}

// pidFromSingletonText extracts the pid component from a SingletonLock
// target/content: the trailing run of digits, preceded by '-', '/', '.',
// '_' or start-of-string (measured format "<hostname>-<pid>", and a bare
// "<pid>"). A hostname merely ending in digits ("host123") yields 0 —
// never guess a pid from an unseparated suffix.
func pidFromSingletonText(s string) int {
	s = strings.TrimSpace(s)
	i := len(s)
	for i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
		i--
	}
	if i == len(s) {
		return 0
	}
	if i > 0 {
		switch s[i-1] {
		case '-', '/', '.', '_':
		default:
			return 0
		}
	}
	pid, err := strconv.Atoi(s[i:])
	if err != nil {
		return 0
	}
	return pid
}

// wireBridgesLocked wires turn.BridgePollers / BridgeAsleepNote "awake"
// (PLAN §3.3), remembering the previous values for Stop/StopForeground.
// Established bridge strings are handcium's own ("Open Dia… port 9777");
// accepted for v1, recorded as known in PLAN §3.3. Caller holds r.mu.
func (r *Rod) wireBridgesLocked() {
	r.prevPollers, r.prevNote = turn.BridgePollers, turn.BridgeAsleepNote
	turn.BridgeAsleepNote = func() string { return "" }
	turn.BridgePollers = func() *int {
		r.mu.Lock()
		alive := r.started
		r.mu.Unlock()
		if !alive {
			zero := 0
			return &zero
		}
		one := 1
		return &one
	}
}

// Stop closes the browser gracefully (BrowserClose, so cookies and
// localStorage flush to the profile), waits briefly for the process to
// exit, then kills the launcher process if it lingers. The profile dir
// is kept: logins persist across a restart on the same dir (§3.4).
// In detached mode (§3.2) Stop instead delegates to StopForeground: only
// this process's client ends; Shutdown ends the browser.
// Stopping a never-started driver is an error.
func (r *Rod) Stop() error {
	r.mu.Lock()
	detached := r.detached
	r.mu.Unlock()
	if detached {
		// Detached mode (PLAN §3.2): Stop ends only this process's
		// foreground client. Shutdown is the explicit browser end.
		return r.StopForeground()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.started {
		return errors.New("browserdriver: rod not started")
	}
	r.started = false
	var firstErr error
	if r.browser != nil {
		if err := r.browser.Close(); err != nil {
			firstErr = fmt.Errorf("browserdriver: rod browser close: %w", err)
		}
		r.browser = nil
	}
	if r.launcher != nil {
		r.waitExitLocked(r.launcher.PID(), 5*time.Second)
		r.launcher.Kill()
		r.launcher = nil
	}
	r.tabs = map[int]*rodTab{}
	r.byTarget = map[string]int{}
	if r.prevPollers != nil {
		turn.BridgePollers = r.prevPollers
	}
	if r.prevNote != nil {
		turn.BridgeAsleepNote = r.prevNote
	}
	r.prevPollers, r.prevNote = nil, nil
	return firstErr
}

// waitExitLocked polls (bounded) until pid is gone or the budget runs out.
func (r *Rod) waitExitLocked(pid int, budget time.Duration) {
	if pid <= 0 {
		return
	}
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Driver returns the rod driver as a turn.Driver (itself: it carries the
// registry).
func (r *Rod) Driver() turn.Driver { return r }

// ProfileDir is the profile directory the rod browser is keyed to.
func (r *Rod) ProfileDir() string { return r.profile }

// ExecutablePath reports the executable Start actually launched: the
// aligned shared Chromium when one was resolved, else "" (rod's own
// downloaded Chromium — its path is rod's cache, see findRodChromium).
func (r *Rod) ExecutablePath() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.resolvedBin
}

// Headed reports whether Start was called headed.
func (r *Rod) Headed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.headed
}

var errRodNotStarted = errors.New("browserdriver: rod not started")

// ---- turn.Driver: faked window semantics (PLAN.md §3.1) --------------------

// EnsureWindow fakes the window: there is exactly one implicit window (0).
func (r *Rod) EnsureWindow(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.started {
		return 0, errRodNotStarted
	}
	return 0, nil
}

// Claim opens a new rod page at url and registers it under the next int id
// (1-based; 0 is never a real tab). windowID is passed through unchanged,
// as the Dia driver does.
func (r *Rod) Claim(ctx context.Context, url string, active bool, windowID int) (turn.Tab, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.started || r.browser == nil {
		return nil, 0, errRodNotStarted
	}
	page, err := r.browser.Context(ctx).Page(proto.TargetCreateTarget{URL: url})
	if err != nil {
		return nil, 0, fmt.Errorf("browserdriver: rod claim: %w", err)
	}
	if err := page.Context(ctx).WaitLoad(); err != nil {
		_ = page.Close()
		return nil, 0, fmt.Errorf("browserdriver: rod claim waitload: %w", err)
	}
	r.nextID++
	id := r.nextID
	tab := &rodTab{id: id, page: page, driver: r}
	r.tabs[id] = tab
	r.byTarget[string(page.TargetID)] = id
	if r.detached {
		// Durable registry (PLAN §3.2): a later process must find this
		// tab by id alone. Roll the page back if the write fails.
		if err := r.saveRegistryLocked(); err != nil {
			delete(r.tabs, id)
			delete(r.byTarget, string(page.TargetID))
			_ = page.Close()
			return nil, 0, err
		}
	}
	return tab, windowID, nil
}

// ActivateTab is a faked no-op: the rod driver has no windows to activate
// (PLAN.md §3.1 faked window semantics, same as the stub).
func (r *Rod) ActivateTab(ctx context.Context, tabID int) error {
	return ctx.Err()
}

// Attach returns the registered tab, or ErrTabClosed when it is gone
// (or id 0, which is never a real tab). Liveness is proven against the
// browser's page list, so a page closed behind our back is refused.
func (r *Rod) Attach(ctx context.Context, tabID int) (turn.Tab, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.started {
		return nil, errRodNotStarted
	}
	tab, ok := r.tabs[tabID]
	if !ok {
		return nil, fmt.Errorf("%w: tab %d", turn.ErrTabClosed, tabID)
	}
	pages, err := r.browser.Context(ctx).Pages()
	if err != nil {
		return nil, fmt.Errorf("browserdriver: rod attach pages: %w", err)
	}
	alive := false
	for _, p := range pages {
		if p.TargetID == tab.page.TargetID {
			alive = true
			break
		}
	}
	if !alive {
		delete(r.tabs, tabID)
		delete(r.byTarget, string(tab.page.TargetID))
		return nil, fmt.Errorf("%w: tab %d", turn.ErrTabClosed, tabID)
	}
	return tab, nil
}

// CloseTab closes the rod page and removes it from the registry. Closing
// an unknown tab errors, so a double close cannot pass silently.
func (r *Rod) CloseTab(ctx context.Context, tabID int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.started {
		return errRodNotStarted
	}
	tab, ok := r.tabs[tabID]
	if !ok {
		return fmt.Errorf("%w: tab %d", turn.ErrTabClosed, tabID)
	}
	delete(r.tabs, tabID)
	delete(r.byTarget, string(tab.page.TargetID))
	if r.detached {
		if err := r.saveRegistryLocked(); err != nil {
			return err
		}
	}
	if err := tab.page.Context(ctx).Close(); err != nil {
		return fmt.Errorf("browserdriver: rod close tab %d: %w", tabID, err)
	}
	return nil
}

// TidyWindows is a faked no-op: there are no empty shells to remove.
func (r *Rod) TidyWindows(ctx context.Context) error { return ctx.Err() }

// ---- turn.Tab: the rod page -----------------------------------------------

type rodTab struct {
	id     int
	page   *rod.Page
	driver *Rod
}

// ID is the registry int id (the plugin's own numbering, 1-based).
func (t *rodTab) ID() int { return t.id }

// Close closes the rod page (the registry entry is CloseTab's job;
// Tab.Close only drops this handle's page).
func (t *rodTab) Close() {
	_ = t.page.Close()
	if t.driver != nil {
		t.driver.mu.Lock()
		delete(t.driver.tabs, t.id)
		delete(t.driver.byTarget, string(t.page.TargetID))
		// Close has no error return; a failed registry write here is
		// healed by the next attach's prune-against-live-pages pass.
		_ = t.driver.saveRegistryLocked()
		t.driver.mu.Unlock()
	}
}

// Reload reloads the page and waits for it to load. rod's Reload goes
// through a location.reload evaluation (pointer-side, like the Dia path's
// tab-level reload) — never a raw cdp Page.reload from turn's own tab
// CDP lane. (turn's frozen-page path calls CDP "Page.reload" itself; rod
// answers that through CDP() below, which is the correct behaviour for a
// real CDP tab.)
func (t *rodTab) Reload(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return t.page.Context(ctx).Reload()
}

// Eval evaluates script in the page and returns the page value as JSON
// text (the turn.Tab contract):
//   - a string result (e.g. JSON.stringify(...) in the Sample scripts)
//     comes back verbatim;
//   - any other value is marshalled to its JSON text;
//   - a JS exception is an error, never a fabricated "{}".
//
// rod's Eval calls the given source as a function, so ANY page expression
// (a JSON.stringify(...), an IIFE, a plain value) is wrapped as
// "() => (script)" and invoked that way.
func (t *rodTab) Eval(ctx context.Context, script string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	wrapped := "() => (" + strings.TrimSpace(script) + ")"
	res, err := t.page.Context(ctx).Eval(wrapped)
	if err != nil {
		return "", fmt.Errorf("browserdriver: rod eval: %w", err)
	}
	if res == nil {
		return "", errors.New("browserdriver: rod eval: empty result")
	}
	if res.Type == proto.RuntimeRemoteObjectTypeString {
		return res.Value.Str(), nil
	}
	b, err := json.Marshal(res.Value.Raw())
	if err != nil {
		return "", fmt.Errorf("browserdriver: rod eval result: %w", err)
	}
	return string(b), nil
}

// CDP dispatches one raw CDP method on this tab's session and returns the
// result member (the tabdriver.CDP contract: m["result"] when the reply
// is a map, else nil). The method travels as the CDP method name; params
// are the method's params object.
func (t *rodTab) CDP(ctx context.Context, method string, params map[string]any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if params == nil {
		params = map[string]any{}
	}
	raw, err := t.page.Context(ctx).Call(ctx, string(t.page.SessionID), method, params)
	if err != nil {
		return nil, fmt.Errorf("browserdriver: rod cdp %s: %w", method, err)
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("browserdriver: rod cdp %s reply: %w", method, err)
	}
	if m, ok := v.(map[string]any); ok {
		return m["result"], nil
	}
	return v, nil
}

// Compile-time seam checks.
var (
	_ Browser     = (*Rod)(nil)
	_ turn.Driver = (*Rod)(nil)
	_ turn.Tab    = (*rodTab)(nil)
)
