package browserdriver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/jayptl-me/handcium-harness/turn"
)

// Detached mode (PLAN §3.2 blocker, D11): T3 spawns a fresh agent process
// per turn, so the browser cannot live and die with any one process. In
// detached mode Chromium is launched in its own session (setsid: no
// controlling terminal, SIGHUP goes nowhere, parent exit reparents it to
// init and it keeps running), and everything a later process needs to
// reattach is persisted inside the profile dir:
//
//   - handcium-detached.json — the control ws/http URL, the browser pid,
//     headed flag and start time (0600; the profile dir is 0700).
//   - handcium-tabs.json — the durable tabId <-> CDP target registry.
//
// A new process's AttachExisting (or StartDetached, which attaches when
// one is already running) reads those files, verifies the endpoint still
// answers /json/version, connects a fresh rod client and rebuilds the
// int-ID registry from rod Browser.Pages() — it never launches a second
// browser against a profile whose singleton lock the first one holds.
//
// Lifetime words are deliberately distinct in detached mode:
//   - StopForeground (and Stop, which delegates to it when detached)
//     drops only this process's websocket client and bridge wiring. It
//     must NOT send Browser.close and must NOT kill the pid.
//   - Shutdown is the one explicit end: graceful Browser.close, bounded
//     wait, SIGTERM/SIGKILL fallback on the recorded pid, then the two
//     state files are removed. It works from a fresh instance that never
//     Started, from the persisted files alone.
//
// NOT RUN (honest labels): headed detached launch (the VM is headless;
// --headless=new is omitted when headed=true, proved by nothing yet),
// SIGKILL-recovery of the agent process mid-Claim (registry writes are
// per-Claim atomic renames, but a kill between page-create and rename is
// untested), and Windows/macOS packaging of the setsid launch (this path
// is unix-shaped; the rod-launcher fallback below is the portable leg).
const (
	detachedStateFile = "handcium-detached.json"
	tabRegistryFile   = "handcium-tabs.json"
)

type detachedState struct {
	ControlURL string `json:"controlURL"` // ws://127.0.0.1:<port>/devtools/browser/<id>
	HTTPURL    string `json:"httpURL"`    // http://127.0.0.1:<port>
	PID        int    `json:"pid"`
	Headed     bool   `json:"headed"`
	StartedAt  string `json:"startedAt"`
}

type tabRegistry struct {
	NextID int            `json:"nextID"`
	Tabs   map[int]string `json:"tabs"` // tabId -> targetId
}

func (r *Rod) detachedPath() string  { return filepath.Join(r.profile, detachedStateFile) }
func (r *Rod) registryPath() string  { return filepath.Join(r.profile, tabRegistryFile) }
func (r *Rod) IsDetached() bool      { r.mu.Lock(); defer r.mu.Unlock(); return r.detached }
func (r *Rod) ControlURL() string    { r.mu.Lock(); defer r.mu.Unlock(); return r.controlURL }
func (r *Rod) DetachedPID() int      { r.mu.Lock(); defer r.mu.Unlock(); return r.detachedPID }

func pidAlive(pid int) bool {
	if pid <= 0 || syscall.Kill(pid, 0) != nil {
		return false
	}
	// A zombie has terminated (port freed, browser gone) but kill(pid, 0)
	// still succeeds until its parent reaps it — and a setsid browser's
	// parent is this still-running process, which never Waits it. On
	// Linux /proc/<pid>/stat says so directly (state after the comm).
	if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		s := string(data)
		if i := strings.LastIndex(s, ") "); i >= 0 && i+2 < len(s) && s[i+2] == 'Z' {
			return false
		}
	}
	return true
}

// StartDetached launches the long-lived detached browser for this profile
// — or attaches to the one already running for it (profile lock: exactly
// one browser per profile dir, whoever launched it). Headed only matters
// on a fresh launch; an attach keeps the running browser's mode.
func (r *Rod) StartDetached(ctx context.Context, headed bool) error {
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
	if st, ok := r.probeRunningDetached(ctx); ok {
		return r.attachDetachedLocked(ctx, st)
	}
	st, err := r.launchDetachedLocked(ctx, headed)
	if err != nil {
		return err
	}
	if err := r.saveDetachedStateLocked(st); err != nil {
		return err
	}
	return r.attachDetachedLocked(ctx, st)
}

// AttachExisting reattaches this (new) instance to the detached browser a
// previous process launched for the same profile, rebuilding the tab
// registry from the persisted files + the live browser's page list. It
// never launches: no running browser (or a dead endpoint) is an error.
func (r *Rod) AttachExisting(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started {
		return errors.New("browserdriver: rod already started")
	}
	st, ok := r.probeRunningDetached(ctx)
	if !ok {
		return fmt.Errorf("browserdriver: no running detached browser for profile %q (AttachExisting never launches)", r.profile)
	}
	return r.attachDetachedLocked(ctx, st)
}

// probeRunningDetached loads the persisted state (falling back to the
// profile's DevToolsActivePort) and reports it running only if the pid
// is alive and /json/version answers. Caller holds r.mu.
func (r *Rod) probeRunningDetached(ctx context.Context) (detachedState, bool) {
	st, err := r.loadDetachedState()
	if err != nil {
		return detachedState{}, false
	}
	if st.PID > 0 && !pidAlive(st.PID) {
		return detachedState{}, false
	}
	httpURL := st.HTTPURL
	if httpURL == "" && st.ControlURL != "" {
		httpURL = httpURLFromWS(st.ControlURL)
	}
	ws, err := fetchWSURL(ctx, httpURL, 2*time.Second)
	if err != nil {
		return detachedState{}, false
	}
	st.HTTPURL, st.ControlURL = httpURL, ws
	return st, true
}

func httpURLFromWS(ws string) string {
	rest := strings.TrimPrefix(ws, "ws://")
	rest = strings.TrimPrefix(rest, "wss://")
	if i := strings.Index(rest, "/"); i >= 0 {
		rest = rest[:i]
	}
	return "http://" + rest
}

// loadDetachedState reads handcium-detached.json, or synthesises the same
// shape from Chromium's own DevToolsActivePort (line 1 port, line 2 ws
// path) when our file is absent — e.g. a browser launched outside us.
func (r *Rod) loadDetachedState() (detachedState, error) {
	data, err := os.ReadFile(r.detachedPath())
	if err == nil {
		var st detachedState
		if uerr := json.Unmarshal(data, &st); uerr != nil {
			return detachedState{}, fmt.Errorf("browserdriver: detached state: %w", uerr)
		}
		return st, nil
	}
	if !os.IsNotExist(err) {
		return detachedState{}, err
	}
	raw, err := os.ReadFile(filepath.Join(r.profile, "DevToolsActivePort"))
	if err != nil {
		return detachedState{}, err
	}
	lines := strings.Fields(string(raw))
	if len(lines) < 2 {
		return detachedState{}, errors.New("browserdriver: DevToolsActivePort malformed")
	}
	httpURL := "http://" + net.JoinHostPort("127.0.0.1", lines[0])
	return detachedState{
		ControlURL: "ws://127.0.0.1:" + lines[0] + lines[1],
		HTTPURL:    httpURL,
	}, nil
}

func (r *Rod) saveDetachedStateLocked(st detachedState) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := r.detachedPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("browserdriver: detached state write: %w", err)
	}
	if err := os.Rename(tmp, r.detachedPath()); err != nil {
		return fmt.Errorf("browserdriver: detached state rename: %w", err)
	}
	return nil
}

// attachDetachedLocked connects a rod client to the running browser and
// rebuilds r.tabs from the durable registry matched against the live
// page list (entries whose target is gone are pruned and re-saved).
// Caller holds r.mu.
func (r *Rod) attachDetachedLocked(ctx context.Context, st detachedState) error {
	browser := rod.New().NoDefaultDevice().ControlURL(st.ControlURL)
	if err := browser.Connect(); err != nil {
		return fmt.Errorf("browserdriver: detached connect: %w", err)
	}
	r.browser, r.controlURL, r.detachedPID = browser, st.ControlURL, st.PID
	r.detached, r.started, r.headed = true, true, st.Headed

	pages, err := browser.Context(ctx).Pages()
	if err != nil {
		return fmt.Errorf("browserdriver: detached pages: %w", err)
	}
	reg, err := r.loadRegistry()
	if err != nil {
		return err
	}
	byTarget := make(map[string]*rod.Page, len(pages))
	for _, p := range pages {
		byTarget[string(p.TargetID)] = p
	}
	r.tabs = map[int]*rodTab{}
	r.byTarget = map[string]int{}
	for id, target := range reg.Tabs {
		page, ok := byTarget[target]
		if !ok {
			continue // target closed behind our back: pruned below
		}
		r.tabs[id] = &rodTab{id: id, page: page, driver: r}
		r.byTarget[target] = id
		if id > r.nextID {
			r.nextID = id
		}
	}
	if reg.NextID > r.nextID {
		r.nextID = reg.NextID
	}
	if err := r.saveRegistryLocked(); err != nil {
		return err
	}
	r.wireBridgesLocked()
	return nil
}

// launchDetachedLocked starts Chromium detached. Primary path: the
// resolved binary exec'd directly with Setsid=true (its own session, so
// it survives this process exiting — rod's leakless launcher exists
// precisely to prevent that, so it is not used here). Fallback path when
// no cached binary exists yet: rod's launcher with Leakless(false),
// which downloads the browser — that child is NOT setsid-detached and its
// survival across a hard process kill is NOT RUN.
//
// Unit 8 build alignment: resolution is alignedChromiumFor(headed) —
// the same shared binary foreground rod launches — never
// findRodChromium's old rod-cache Chromium when an aligned binary is
// installed. Named NOT RUN: with no aligned binary installed yet on a
// fresh cache, the findRodChromium/download fallback below launches an
// UNALIGNED older Chromium until a Playwright launch installs the
// bundled build (the same fresh-cache gap as Unit 7 foreground).
//
// Unit 8 stale-singleton recovery (shared helper in rod.go): pre-flight
// cleanup when the recorded owner pid is confirmed dead, plus one retry
// after cleanup if the first launch still aborts on stale Singleton*
// files. A live recorded pid refuses the launch, deleting nothing.
func (r *Rod) launchDetachedLocked(ctx context.Context, headed bool) (detachedState, error) {
	if _, err := clearStaleSingletonsIfDead(r.profile); err != nil {
		return detachedState{}, err
	}
	port, err := freeLoopbackPort()
	if err != nil {
		return detachedState{}, err
	}
	httpURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	st := detachedState{HTTPURL: httpURL, Headed: headed, StartedAt: time.Now().UTC().Format(time.RFC3339)}

	bin := alignedChromiumFor(headed)
	r.resolvedBin = ""
	if bin != "" {
		r.resolvedBin = bin
	} else {
		// Fresh cache, no aligned binary yet: NOT RUN aligned (doc
		// comment above) — rod-cache binary if one exists, else the
		// downloading launcher fallback below.
		bin = findRodChromium()
	}

	if bin != "" {
		pid, ws, err := execDetachedChromium(bin, r.profile, port, headed)
		if err != nil {
			cleaned, cerr := clearStaleSingletonsIfDead(r.profile)
			if cerr != nil {
				return detachedState{}, cerr
			}
			if !cleaned {
				return detachedState{}, err
			}
			port, err = freeLoopbackPort()
			if err != nil {
				return detachedState{}, err
			}
			st.HTTPURL = fmt.Sprintf("http://127.0.0.1:%d", port)
			pid, ws, err = execDetachedChromium(bin, r.profile, port, headed)
			if err != nil {
				return detachedState{}, fmt.Errorf("browserdriver: detached exec after stale-singleton cleanup: %w", err)
			}
		}
		st.PID, st.ControlURL = pid, ws
		return st, nil
	}

	launchOnce := func() (string, error) {
		l := launcher.New()
		l.UserDataDir(r.profile)
		l.Headless(!headed)
		l.NoSandbox(true)
		l.Leakless(false)
		l.RemoteDebuggingPort(port)
		l.Context(ctx)
		url, err := l.Launch()
		if err != nil {
			return "", err
		}
		r.launcher = l
		return url, nil
	}
	url, err := launchOnce()
	if err != nil {
		cleaned, cerr := clearStaleSingletonsIfDead(r.profile)
		if cerr != nil {
			return detachedState{}, cerr
		}
		if !cleaned {
			return detachedState{}, fmt.Errorf("browserdriver: detached launcher fallback: %w", err)
		}
		url, err = launchOnce()
		if err != nil {
			return detachedState{}, fmt.Errorf("browserdriver: detached launcher fallback after stale-singleton cleanup: %w", err)
		}
	}
	ws, err := fetchWSURL(ctx, url, 5*time.Second)
	if err != nil {
		r.launcher.Kill()
		r.launcher = nil
		return detachedState{}, fmt.Errorf("browserdriver: detached launcher fallback version: %w", err)
	}
	st.PID, st.HTTPURL, st.ControlURL = r.launcher.PID(), url, ws
	return st, nil
}

func execDetachedChromium(bin, profile string, port int, headed bool) (pid int, wsURL string, err error) {
	args := []string{
		"--remote-debugging-port=" + strconv.Itoa(port),
		"--remote-debugging-address=127.0.0.1",
		"--user-data-dir=" + profile,
		"--no-sandbox",
		"--disable-gpu",
		"--disable-dev-shm-usage",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-extensions",
	}
	if !headed && !strings.Contains(filepath.Base(bin), "headless-shell") {
		// The headless-shell binary (the aligned headless resolution,
		// Unit 8) is headless by construction; --headless=new is the
		// switch full Chromium needs to be headless.
		args = append(args, "--headless=new")
	}
	args = append(args, "about:blank")

	logPath := filepath.Join(profile, "handcium-chromium.log")
	logF, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, "", fmt.Errorf("browserdriver: detached chromium log: %w", err)
	}
	defer logF.Close()

	cmd := exec.Command(bin, args...)
	cmd.Stdout = logF
	cmd.Stderr = logF
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, "", fmt.Errorf("browserdriver: detached exec: %w", err)
	}
	pid = cmd.Process.Pid
	// Detach our handle: the browser must outlive this process, so nobody
	// Waits on, Kill()s or GC-reaps it from here. Tracked by pid + files.
	_ = cmd.Process.Release()

	httpURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if !pidAlive(pid) {
			return 0, "", fmt.Errorf("browserdriver: detached chromium pid %d exited during start (log %s)", pid, logPath)
		}
		if ws, ferr := fetchWSURL(context.Background(), httpURL, time.Second); ferr == nil {
			return pid, ws, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return 0, "", fmt.Errorf("browserdriver: detached chromium pid %d never answered %s within 30s (log %s)", pid, httpURL, logPath)
}

// findRodChromium locates the binary rod's cache already holds
// (~/.cache/rod/browser/chromium-<rev>/chrome); "" when none is cached.
func findRodChromium() string {
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	matches, _ := filepath.Glob(filepath.Join(cacheDir, "rod", "browser", "chromium-*"))
	sort.Sort(sort.Reverse(sort.StringSlice(matches)))
	for _, dir := range matches {
		for _, cand := range []string{
			filepath.Join(dir, "chrome"),
			filepath.Join(dir, "chrome-linux", "chrome"),
		} {
			if fi, err := os.Stat(cand); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
				return cand
			}
		}
	}
	return ""
}

func freeLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("browserdriver: free port: %w", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func fetchWSURL(ctx context.Context, httpURL string, timeout time.Duration) (string, error) {
	if httpURL == "" {
		return "", errors.New("empty http url")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(httpURL, "/")+"/json/version", nil)
	if err != nil {
		return "", err
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("/json/version status %s", resp.Status)
	}
	var v struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return "", err
	}
	if v.WebSocketDebuggerURL == "" {
		return "", errors.New("/json/version has no webSocketDebuggerUrl")
	}
	return v.WebSocketDebuggerURL, nil
}

func (r *Rod) loadRegistry() (tabRegistry, error) {
	reg := tabRegistry{Tabs: map[int]string{}}
	data, err := os.ReadFile(r.registryPath())
	if err != nil {
		if os.IsNotExist(err) {
			return reg, nil
		}
		return reg, err
	}
	if err := json.Unmarshal(data, &reg); err != nil {
		return reg, fmt.Errorf("browserdriver: tab registry: %w", err)
	}
	if reg.Tabs == nil {
		reg.Tabs = map[int]string{}
	}
	return reg, nil
}

// saveRegistryLocked persists the tabId<->target map atomically (tmp +
// rename, 0600). Caller holds r.mu; no-op off the detached path.
func (r *Rod) saveRegistryLocked() error {
	if !r.detached {
		return nil
	}
	reg := tabRegistry{NextID: r.nextID, Tabs: make(map[int]string, len(r.tabs))}
	for id, tab := range r.tabs {
		reg.Tabs[id] = string(tab.page.TargetID)
	}
	data, err := json.MarshalIndent(reg, "", "  ")
	if err != nil {
		return err
	}
	tmp := r.registryPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("browserdriver: tab registry write: %w", err)
	}
	if err := os.Rename(tmp, r.registryPath()); err != nil {
		return fmt.Errorf("browserdriver: tab registry rename: %w", err)
	}
	return nil
}

// StopForeground ends only this process's hold on the detached browser:
// the websocket client is dropped (never Browser.close) and the bridge
// seams are restored. The browser process and both state files keep
// running/sitting exactly as they were, for the next process to attach.
// Stopping a never-started driver is an error.
func (r *Rod) StopForeground() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.started {
		return errors.New("browserdriver: rod not started")
	}
	r.started = false
	r.browser = nil // dropped, NOT Closed: the browser stays up
	r.tabs = map[int]*rodTab{}
	r.byTarget = map[string]int{}
	r.restoreBridgesLocked()
	return nil
}

func (r *Rod) restoreBridgesLocked() {
	if r.prevPollers != nil {
		turn.BridgePollers = r.prevPollers
	}
	if r.prevNote != nil {
		turn.BridgeAsleepNote = r.prevNote
	}
	r.prevPollers, r.prevNote = nil, nil
}

// Shutdown is the explicit end of the detached browser for this profile:
// graceful Browser.close (or an ephemeral client when this instance holds
// none), a bounded wait on the pid, SIGTERM then SIGKILL if it lingers,
// and removal of both state files. It resolves everything from the
// in-memory fields when started, else from the persisted files — a fresh
// instance that never Started can shut a previous process's browser down.
// With nothing to shut down it is an error (never a fake green).
func (r *Rod) Shutdown() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	st, loadErr := r.loadDetachedState()
	if r.controlURL != "" {
		st.ControlURL, st.HTTPURL, st.PID = r.controlURL, firstNonEmpty(st.HTTPURL, httpURLFromWS(r.controlURL)), firstNonZero(st.PID, r.detachedPID)
	}
	if st.ControlURL == "" && st.PID == 0 && r.browser == nil && r.launcher == nil {
		if loadErr != nil {
			return errors.New("browserdriver: no detached browser to shut down for this profile")
		}
		return errors.New("browserdriver: detached state is empty; nothing to shut down")
	}

	browser := r.browser
	r.started, r.browser = false, nil
	r.tabs = map[int]*rodTab{}
	r.byTarget = map[string]int{}
	r.restoreBridgesLocked()

	var firstErr error
	if browser == nil && st.ControlURL != "" {
		eph := rod.New().NoDefaultDevice().ControlURL(st.ControlURL)
		if err := eph.Connect(); err == nil {
			browser = eph
		} else if pidAlive(st.PID) {
			firstErr = fmt.Errorf("browserdriver: shutdown connect (pid will be killed): %w", err)
		}
	}
	if browser != nil {
		if err := browser.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("browserdriver: shutdown browser close: %w", err)
		}
	}
	if st.PID > 0 {
		r.waitExitLocked(st.PID, 5*time.Second)
		if pidAlive(st.PID) {
			_ = syscall.Kill(st.PID, syscall.SIGTERM)
			r.waitExitLocked(st.PID, 2*time.Second)
		}
		if pidAlive(st.PID) {
			_ = syscall.Kill(st.PID, syscall.SIGKILL)
			r.waitExitLocked(st.PID, 2*time.Second)
		}
	}
	if r.launcher != nil {
		r.launcher.Kill()
		r.launcher = nil
	}
	r.detached, r.controlURL, r.detachedPID = false, "", 0
	for _, path := range []string{r.detachedPath(), r.registryPath()} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = fmt.Errorf("browserdriver: shutdown remove %s: %w", path, err)
		}
	}
	return firstErr
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func firstNonZero(a, b int) int {
	if a != 0 {
		return a
	}
	return b
}

