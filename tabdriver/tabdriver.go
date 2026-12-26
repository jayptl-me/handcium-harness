// Package tabdriver is our side of the browser bridge: own a tab and talk to it.
//
// Port of dia-agent/tabdriver.py. The extension attaches to the tab each
// command names; attach and dispatch belong in the same browser worker.
// Nothing here knows about any chat site.
package tabdriver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jayptl-me/handcium-harness/internal/bridgecommand"
	"github.com/jayptl-me/handcium-harness/internal/envcompat"
	"github.com/jayptl-me/handcium-harness/internal/lease"
)

// CallWait and TabWait mirror CALL_WAIT_S and TAB_WAIT_S.
const (
	CallWait = 90 * time.Second
	TabWait  = 20 * time.Second
)

// TokenPath is where the bridge token file lives (the HANDCIUM_BRIDGE_TOKEN
// value wins in Token; its legacy DIA_ spelling is still read).
var TokenPath string

const handciumModule = "github.com/jayptl-me/handcium"

var (
	osExecutable = os.Executable
	osGetwd      = os.Getwd
	lookPath     = exec.LookPath
)

func resolvedExecutable() (string, error) {
	exe, err := osExecutable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return exe, nil
}

func isHandciumGoMod(path string) bool {
	if filepath.Base(path) != "go.mod" {
		return false
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return false
	}
	defer root.Close()
	data, err := root.ReadFile("go.mod")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if fields[0] == "module" {
			if len(fields) != 2 {
				return false
			}
			return strings.Trim(fields[1], "\"`") == handciumModule
		}
	}
	return false
}

func walkUpHandciumRoot(start string) (string, bool) {
	dir := start
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	for {
		modPath := filepath.Join(dir, "go.mod")
		if info, err := os.Stat(modPath); err == nil && !info.IsDir() {
			if isHandciumGoMod(modPath) {
				return dir, true
			}
			return "", false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

// handciumBinary is the main Handcium program this harness would start: the
// one named by HANDCIUM_BIN, else `handcium` on PATH. ensureBridge starts the
// bridge from the same place, and the bridge keeps its token beside it.
func handciumBinary() (string, bool) {
	bin := strings.TrimSpace(os.Getenv("HANDCIUM_BIN"))
	if bin == "" {
		found, err := lookPath("handcium")
		if err != nil {
			return "", false
		}
		bin = found
	}
	abs, err := filepath.Abs(bin)
	if err != nil {
		return "", false
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	if info, err := os.Stat(abs); err != nil || info.IsDir() {
		return "", false
	}
	return abs, true
}

// tokenBesideHandcium finds the token of a Handcium installed next to its
// binary, or in the verified checkout the binary was built in. It never walks
// above either, so a stray token higher up is not picked.
func tokenBesideHandcium() (string, bool) {
	bin, ok := handciumBinary()
	if !ok {
		return "", false
	}
	dir := filepath.Dir(bin)
	if root, ok := walkUpHandciumRoot(dir); ok {
		return walkUpTokenWithin(dir, root)
	}
	return walkUpTokenWithin(dir, dir)
}

// defaultTokenPath mirrors bridge.DefaultTokenPath: env override
// (HANDCIUM_TOKEN_FILE, then its legacy DIA_TOKEN_FILE, then
// HANDCIUM_BRIDGE_TOKEN_PATH, then its legacy DIA_BRIDGE_TOKEN_PATH), then walk
// up from the executable's directory, then beside the Handcium binary the
// bridge is started from, then walk up from cwd when inside a verified Handcium
// checkout, else .bridge-token next to the executable.
func defaultTokenPath() string {
	for _, suffix := range []string{"TOKEN_FILE", "BRIDGE_TOKEN_PATH"} {
		if v := envcompat.Get(suffix); v != "" {
			return v
		}
	}
	exe, exeErr := resolvedExecutable()
	if exeErr == nil {
		if found, ok := walkUpToken(filepath.Dir(exe)); ok {
			return found
		}
	}
	if found, ok := tokenBesideHandcium(); ok {
		return found
	}
	if cwd, err := osGetwd(); err == nil {
		if root, ok := walkUpHandciumRoot(cwd); ok {
			if found, ok := walkUpTokenWithin(cwd, root); ok {
				return found
			}
		}
	}
	if exeErr == nil {
		return filepath.Join(filepath.Dir(exe), ".bridge-token")
	}
	return ".bridge-token"
}

func walkUpToken(start string) (string, bool) {
	return walkUpTokenWithin(start, "")
}

func walkUpTokenWithin(start, stopAt string) (string, bool) {
	dir := start
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if stopAt != "" {
		if abs, err := filepath.Abs(stopAt); err == nil {
			stopAt = abs
		}
	}
	for {
		cand := filepath.Join(dir, ".bridge-token")
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand, true
		}
		if stopAt != "" && dir == stopAt {
			return "", false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

func init() {
	TokenPath = defaultTokenPath()
}

// BridgeURL is HANDCIUM_BRIDGE, refused unless loopback
// http: this process sends the bridge token to it, so a non-loopback URL would
// leak the credential.
func BridgeURL() (string, error) {
	raw := bridgecommand.BridgeURL(envcompat.Names("BRIDGE")...)
	scoped, err := lease.ScopedURL(raw)
	if err != nil {
		return "", fmt.Errorf("HANDCIUM_BRIDGE must be a loopback http origin: %w", err)
	}
	return strings.TrimSuffix(scoped, lease.ScopedPath), nil
}

// BridgeUnavailable: the extension or bridge did not confirm delivery.
type BridgeUnavailable struct{ Msg string }

func (e *BridgeUnavailable) Error() string { return e.Msg }

// TabClosed: the extension explicitly confirmed the tab is gone.
type TabClosed struct{ Msg string }

func (e *TabClosed) Error() string { return e.Msg }

// Token reads the bridge token: the HANDCIUM_BRIDGE_TOKEN value wins (legacy
// DIA_BRIDGE_TOKEN, matching mcpserver), then the token file at TokenPath.
func Token() (string, error) {
	if v := strings.TrimSpace(envcompat.Get("BRIDGE_TOKEN")); v != "" {
		return v, nil
	}
	token, err := bridgecommand.ReadTokenFile(TokenPath)
	if !errors.Is(err, os.ErrNotExist) {
		return token, err
	}
	// The bridge may have written its first token after this process started.
	if found := defaultTokenPath(); found != TokenPath {
		if late, lateErr := bridgecommand.ReadTokenFile(found); lateErr == nil {
			return late, nil
		}
	}
	return "", &TokenMissing{Path: TokenPath, Err: err}
}

// TokenMissing: no bridge token file was found, so nothing was sent.
type TokenMissing struct {
	Path string
	Err  error
}

func (e *TokenMissing) Error() string {
	return fmt.Sprintf("the browser bridge's key file was not found (looked last at %s). "+
		"Start `handcium bridge serve` once, or set HANDCIUM_BIN to the handcium program or HANDCIUM_TOKEN_FILE to the key file", e.Path)
}

func (e *TokenMissing) Unwrap() error { return e.Err }

// No proxies and no redirects, ever: a request to 127.0.0.1 carrying the token
// must not go to a proxy or follow an HTTP redirect.
var httpClient = bridgecommand.Client()

// sendFunc is one authenticated POST. Tests swap it.
var sendFunc = func(path string, body []byte, timeout time.Duration) (map[string]any, error) {
	base, err := BridgeURL()
	if err != nil {
		return nil, err
	}
	token, err := Token()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout+3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", "application/json")
	bridgecommand.SetTokenHeader(req, token)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, &BridgeUnavailable{Msg: fmt.Sprintf("browser bridge connection failed: %v", err)}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(data)
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode >= 400 && len(trimmed) > 0 {
			var out map[string]any
			if json.Unmarshal(trimmed, &out) == nil && out != nil {
				if errMsg, ok := out["error"].(string); ok && strings.TrimSpace(errMsg) != "" {
					out["ok"] = false
					return out, nil
				}
			}
		}
		return nil, &BridgeUnavailable{Msg: fmt.Sprintf("browser bridge refused %s (HTTP %d)", path, resp.StatusCode)}
	}
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}
	var out map[string]any
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

// Only a bare diagnostic status can use the legacy route. Browser operations
// must be understood by both the bridge and the worker in the same request.
func validateCommand(cmd map[string]any) error {
	owner, _ := cmd["agent"].(string)
	if !lease.ValidOwner(owner) {
		return fmt.Errorf("scoped browser command requires a live owner")
	}
	for _, key := range []string{"id", "lease", "force", "includeRecovered"} {
		if _, found := cmd[key]; found {
			return fmt.Errorf("unexpected scoped command field %s", key)
		}
	}
	if flag, present := cmd["requireOwner"]; present && flag != true {
		return fmt.Errorf("cannot disable owner verification")
	}
	_, hasTab := cmd["tabId"]
	switch cmd["type"] {
	case "claim", "ensure_window", "release":
		if hasTab {
			return fmt.Errorf("unexpected tab target")
		}
		if cmd["type"] == "claim" {
			if win, ok := Count(cmd["windowId"]); !ok || win <= 0 {
				return fmt.Errorf("claim requires a managed window")
			}
		}
		return nil
	case "detach":
		if !hasTab {
			return nil
		}
	case "cdp":
		switch cmd["method"] {
		case "Input.insertText", "Input.dispatchKeyEvent", "Input.dispatchMouseEvent", "Page.reload":
		default:
			return fmt.Errorf("unsupported scoped CDP command")
		}
	case "attach", "activate_tab", "close_tab", "eval", "tab_go":
	default:
		return fmt.Errorf("unsupported scoped browser command")
	}
	if tab, ok := Count(cmd["tabId"]); !ok || tab <= 0 || cmd["requireOwner"] != true {
		return fmt.Errorf("scoped browser command requires an owned tab")
	}
	return nil
}

// withTargetHints copies cmd and attaches the optional targetWorker and
// targetProfile routing hints from the environment. The hints stay inside the
// scoped command map; when both are unset the command is returned unchanged.
func withTargetHints(cmd map[string]any) map[string]any {
	worker := strings.TrimSpace(os.Getenv("HANDCIUM_TARGET_WORKER"))
	profile := strings.TrimSpace(os.Getenv("HANDCIUM_TARGET_PROFILE"))
	if worker == "" && profile == "" {
		return cmd
	}
	out := make(map[string]any, len(cmd)+2)
	for k, v := range cmd {
		out[k] = v
	}
	if worker != "" {
		out["targetWorker"] = worker
	}
	if profile != "" {
		out["targetProfile"] = profile
	}
	return out
}

// Post never replays a scoped command, including a capability failure. A
// worker can change between calls, so a separate status check proves nothing.
func Post(cmd map[string]any, timeout time.Duration) (map[string]any, error) {
	path := "/request"
	if cmd["type"] != "status" || len(cmd) != 1 {
		if err := validateCommand(cmd); err != nil {
			return nil, err
		}
		path = lease.ScopedPath
		cmd = lease.ScopedCommand(withTargetHints(cmd))
	}
	body, err := json.Marshal(map[string]any{"cmd": cmd, "timeout": timeout.Seconds()})
	if err != nil {
		return nil, err
	}
	response, err := sendFunc(path, body, timeout)
	if err != nil {
		return nil, err
	}
	if path == lease.ScopedPath {
		if response["scopedProtocol"] != lease.ScopedProtocol {
			return nil, &BridgeUnavailable{Msg: "scoped command unconfirmed: missing or incompatible worker receipt"}
		}
		if response["ok"] == true {
			if _, ok := response["result"].(map[string]any); !ok || response["error"] != nil || response["code"] != nil {
				return nil, &BridgeUnavailable{Msg: "scoped command unconfirmed: ambiguous result"}
			}
		}
	} else if bridgecommand.NeverStarted(response) {
		return sendFunc(path, body, timeout)
	}
	return response, nil
}

func resultOf(response map[string]any, kind string, tabID *int) (any, error) {
	if ok, _ := response["ok"].(bool); ok {
		return response["result"], nil
	}
	errText, _ := response["error"].(string)
	if errText == "" {
		errText = kind + " failed"
	}
	if strings.Contains(errText, "timeout waiting for extension") {
		return nil, &BridgeUnavailable{Msg: errText + AsleepNote()}
	}
	if tabID != nil && errText == fmt.Sprintf("no such tab: %d", *tabID) {
		return nil, &TabClosed{Msg: errText}
	}
	return nil, fmt.Errorf("%s", errText)
}

// Call is one bridge command, returning its result and raising on failure.
func Call(kind string, args map[string]any) (any, error) {
	cmd := map[string]any{"type": kind}
	for k, v := range args {
		if k == "type" && v != kind {
			return nil, fmt.Errorf("command type cannot be overridden")
		}
		cmd[k] = v
	}
	response, err := Post(cmd, CallWait)
	if err != nil {
		return nil, err
	}
	return resultOf(response, kind, nil)
}

// RequireScopedCommands is a diagnostic only, not a grant for later calls.
func RequireScopedCommands() error {
	v, err := Call("status", nil)
	if err != nil {
		return err
	}
	status, _ := v.(map[string]any)
	if status["scopedBrowserCommands"] != true || status["scopedProtocol"] != lease.ScopedProtocol {
		return fmt.Errorf("the browser extension does not confirm scoped commands")
	}
	return nil
}

// ---- health --------------------------------------------------------------

type healthMarker int

const (
	markerNoAnswer healthMarker = iota
	markerUnreadable
)

// NoAnswer and Unreadable are the two /health answers that are not a dict:
// nothing answered at all, versus something answered unreadably (a port
// squatter). They are different facts and get different sentences.
var (
	NoAnswer   any = markerNoAnswer
	Unreadable any = markerUnreadable
)

const squatterSuffix = "the bridge port answered, but not in a readable form; another process may be holding the port, so check nothing else is using it"

// healthFunc fetches /health. Tests swap it.
var healthFunc = fetchHealth

func fetchHealth() any {
	base, err := BridgeURL()
	if err != nil {
		return NoAnswer
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	tok, _ := Token()
	res := bridgecommand.ProbeHealth(ctx, httpClient, base+"/health", tok)
	switch res.Status {
	case bridgecommand.HealthOK:
		return res.Data
	case bridgecommand.HealthUnreadable:
		return Unreadable
	default:
		return NoAnswer
	}
}

// Health is the bridge's own view of the worker, as a parsed dict or marker.
func Health() any { return healthFunc() }

// Count is an integer count the bridge reported, or (0,false) when unreadable.
// A numeric string, a float-shaped junk value, a bool or nil is not a count.
func Count(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, false
		}
		return int(n), true
	case float64:
		// encoding/json without UseNumber lands here; an integral value is
		// the bridge's int seen through Go's decoder. Wire reads use
		// UseNumber, so fractional floats stay unreadable via json.Number.
		if !math.IsNaN(v) && !math.IsInf(v, 0) && v == float64(int64(v)) {
			return int(v), true
		}
		return 0, false
	}
	return 0, false
}

// HealthState says which fact an answer from /health proves: awake, asleep,
// unreadable or no answer. Pure: takes what a reader returned.
func HealthState(health any) string {
	if health == nil || health == NoAnswer {
		return "no answer"
	}
	m, isMap := health.(map[string]any)
	if health == Unreadable || !isMap {
		return "unreadable"
	}
	count, ok := Count(m["pollers"])
	if !ok {
		return "unreadable"
	}
	if count > 0 {
		return "awake"
	}
	return "asleep"
}

// NotAwakeNote is why a probe skipped, in this module's own words. Pure.
func NotAwakeNote(state string) string {
	switch state {
	case "unreadable":
		return squatterSuffix
	case "asleep":
		return "nothing is polling the bridge (the browser's background worker may be asleep)"
	default:
		return "the bridge is not answering"
	}
}

// AsleepNote names why a call waited (a sleeping worker), or "" when it does
// not fit. Only a readable pollers: 0 is a nap; unreadable gets the squatter
// sentence; silence gets nothing.
func AsleepNote() string {
	health := healthFunc()
	if health == NoAnswer || health == nil {
		return ""
	}
	m, isMap := health.(map[string]any)
	if health == Unreadable || !isMap {
		return ": " + squatterSuffix
	}
	count, ok := Count(m["pollers"])
	if !ok {
		return ": " + squatterSuffix
	}
	if count > 0 {
		return ""
	}
	waited := ""
	if ago, ok := Count(m["last_poll_seconds_ago"]); ok {
		waited = fmt.Sprintf(", last poll %ds ago", ago)
	} else if f, isFloat := m["last_poll_seconds_ago"].(float64); isFloat {
		waited = fmt.Sprintf(", last poll %.0fs ago", f)
	}
	return fmt.Sprintf(": the browser's background worker is asleep (nothing is polling%s); bring the browser to the front and run it again", waited)
}

// ---- Tab -----------------------------------------------------------------

// Tab is a tab we opened. One per conversation.
type Tab struct {
	ID       int
	WindowID *int
	Owner    string
}

func (t *Tab) act(kind string, timeout time.Duration, args map[string]any) (any, error) {
	cmd := map[string]any{"type": kind, "tabId": t.ID, "agent": t.Owner, "requireOwner": true}
	for k, v := range args {
		if _, reserved := cmd[k]; reserved {
			return nil, fmt.Errorf("command identity cannot be overridden")
		}
		cmd[k] = v
	}
	if timeout == 0 {
		timeout = TabWait
	}
	response, err := Post(cmd, timeout)
	if err != nil {
		return nil, err
	}
	return resultOf(response, kind, &t.ID)
}

// JS evaluates an expression and returns its value.
func (t *Tab) JS(expression string) (any, error) {
	result, err := t.act("eval", 0, map[string]any{"expression": expression})
	if err != nil {
		return nil, err
	}
	if m, isMap := result.(map[string]any); isMap {
		return m["value"], nil
	}
	return nil, nil
}

// Reload reloads this tab without the debugger and waits for the load. The
// client wait covers the extension's own limit for tab_go.
func (t *Tab) Reload(waitS int) (any, error) {
	result, err := t.act("tab_go", TabWait+time.Duration(waitS)*time.Second+10*time.Second,
		map[string]any{"action": "reload", "wait": waitS})
	if err != nil {
		return nil, err
	}
	m, _ := result.(map[string]any)
	if id, ok := Count(m["tabId"]); !ok || id != t.ID {
		return nil, fmt.Errorf("reload did not confirm the requested tab")
	}
	return result, nil
}

// CDP dispatches a debugger command and returns its result.
func (t *Tab) CDP(method string, params map[string]any) (any, error) {
	if params == nil {
		params = map[string]any{}
	}
	result, err := t.act("cdp", 0, map[string]any{"method": method, "params": params})
	if err != nil {
		return nil, err
	}
	if m, isMap := result.(map[string]any); isMap {
		return m["result"], nil
	}
	return nil, nil
}

// Network cannot safely expose the worker's pooled network log to one tab.
func (t *Tab) Network(contains string, limit int) ([]map[string]any, error) {
	return nil, fmt.Errorf("pooled network diagnostics are unavailable for scoped tabs")
}

// Release is scoped to this owner. A legacy tab cannot authorize a sweep.
func (t *Tab) Release() {
	if !lease.ValidOwner(t.Owner) {
		return
	}
	cmd := map[string]any{"type": "release", "agent": t.Owner}
	if t.WindowID != nil {
		cmd["windowId"] = *t.WindowID
	}
	_, _ = Post(cmd, CallWait)
}

// Close closes this tab, and only this one, through the owner-scoped
// path. The error is returned so callers that close a probe tab can
// report a failed close (dj/features signature, owner-scoped body).
func (t *Tab) Close() error {
	return t.CloseOwned()
}

// CloseOwned keeps state intact when the extension cannot verify the close.
func (t *Tab) CloseOwned() error {
	if t.Owner == "" || t.ID <= 0 {
		return fmt.Errorf("cannot close without an owned tab")
	}
	v, err := t.act("close_tab", CallWait, nil)
	if err != nil {
		return err
	}
	m, _ := v.(map[string]any)
	if closed, ok := Count(m["closed"]); !ok || closed != t.ID {
		return fmt.Errorf("tab closure was not confirmed")
	}
	return nil
}

// EnsureWindow asks for a managed window, never the browser's current window.
func EnsureWindow(owner string) (int, error) {
	v, err := Call("ensure_window", map[string]any{"agent": owner, "requireOwner": true})
	if err != nil {
		return 0, err
	}
	m, _ := v.(map[string]any)
	if m["refused"] == true {
		reason, _ := m["reason"].(string)
		fix, _ := m["fix"].(string)
		if reason != "" && fix != "" {
			return 0, fmt.Errorf("%s; %s", reason, fix)
		}
		if reason != "" {
			return 0, fmt.Errorf("%s", reason)
		}
	}
	win, ok := Count(m["windowId"])
	if !ok || win <= 0 {
		return 0, fmt.Errorf("managed window was not confirmed")
	}
	return win, nil
}

// Claim opens a tab we own and attaches to it. Never his tab.
func Claim(url string, active bool) (*Tab, error) {
	owner := lease.NewAgentID()
	win, err := EnsureWindow(owner)
	if err != nil {
		return nil, err
	}
	return ClaimFor(owner, url, active, win)
}

// ClaimFor performs exactly one claim in the requested managed window.
func ClaimFor(owner, url string, active bool, windowID int) (*Tab, error) {
	result, err := Call("claim", map[string]any{
		"url": url, "active": active, "agent": owner, "windowId": windowID, "requireOwner": true,
	})
	if err != nil {
		return nil, err
	}
	m, _ := result.(map[string]any)
	tabID, tabOK := Count(m["tabId"])
	win, winOK := Count(m["windowId"])
	if !tabOK || tabID <= 0 || !winOK || win != windowID || m["ours"] != true || m["ownerVerified"] != true {
		return nil, fmt.Errorf("claim unconfirmed: managed window, tab or ownership proof missing")
	}
	return &Tab{ID: tabID, Owner: owner, WindowID: &win}, nil
}
