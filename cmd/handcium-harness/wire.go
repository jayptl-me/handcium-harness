// Wiring adapters between the ported packages. The Python modules talked to
// each other through loose duck typing; Go needs these explicit seams.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jayptl-me/handcium-harness/agent"
	"github.com/jayptl-me/handcium-harness/core"
	"github.com/jayptl-me/handcium-harness/internal/browserdriver"
	"github.com/jayptl-me/handcium-harness/internal/sysutil"
	"github.com/jayptl-me/handcium-harness/loop"
	"github.com/jayptl-me/handcium-harness/mcpclient"
	"github.com/jayptl-me/handcium-harness/models"
	"github.com/jayptl-me/handcium-harness/tabdriver"
	"github.com/jayptl-me/handcium-harness/turn"
)

func init() {
	turn.Pacer = pacerAdapter{}
	turn.Stuck = stuckAdapter{}
	turn.BridgePollers = func() *int {
		h := tabdriver.Health()
		m, ok := h.(map[string]any)
		if !ok {
			return nil
		}
		n, ok := tabdriver.Count(m["pollers"])
		if !ok {
			return nil
		}
		return &n
	}
	turn.BridgeAsleepNote = func() string {
		switch tabdriver.HealthState(tabdriver.Health()) {
		case "unreadable":
			return turn.SquatterNote
		default:
			return ""
		}
	}
}

type pacerAdapter struct{}

func (pacerAdapter) Blocked(siteID string) string { return core.Blocked(siteID) }
func (pacerAdapter) Record(kind, siteID string)   { _ = core.Record(kind, siteID) }
func (pacerAdapter) NoteLimit(text, siteID string) bool {
	_, hit := core.NoteLimit(text, siteID)
	return hit
}

type stuckAdapter struct{}

func (stuckAdapter) Note(session, what string, ok bool, detail string) {
	_ = core.Note(session, what, ok, detail)
}
func (stuckAdapter) GiveUp(session, why string) { _ = core.GiveUp(session, why) }
func (stuckAdapter) Clear(session string)       { core.Clear(session) }

func mapErr(err error) error {
	if err == nil {
		return nil
	}
	var unavail *tabdriver.BridgeUnavailable
	if errors.As(err, &unavail) {
		return fmt.Errorf("%w: %s", turn.ErrBridgeUnavailable, unavail.Msg)
	}
	var closed *tabdriver.TabClosed
	if errors.As(err, &closed) {
		return fmt.Errorf("%w: %s", turn.ErrTabClosed, closed.Msg)
	}
	return err
}

func toInt(v any) int {
	switch t := v.(type) {
	case int:
		return t
	case int64:
		return int(t)
	case float64:
		return int(t)
	case json.Number:
		n, _ := t.Int64()
		return int(n)
	default:
		return 0
	}
}

// detachProcess keeps the pre-sysutil name working for callers and tests.
func detachProcess(cmd *exec.Cmd) { sysutil.DetachProcess(cmd) }

// tabWrap adapts tabdriver.Tab to turn.Tab.
type tabWrap struct{ t *tabdriver.Tab }

func (w *tabWrap) ID() int { return w.t.ID }

func (w *tabWrap) Eval(ctx context.Context, script string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	v, err := w.t.JS(script)
	if err != nil {
		return "", mapErr(err)
	}
	if s, ok := v.(string); ok {
		return s, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (w *tabWrap) CDP(ctx context.Context, method string, params map[string]any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	v, err := w.t.CDP(method, params)
	return v, mapErr(err)
}

func (w *tabWrap) Reload(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := w.t.Reload(20)
	return mapErr(err)
}

func (w *tabWrap) Close() error { return mapErr(w.t.Close()) }

// Each logical ACP session gets its own immutable driver, including when
// several sessions share a server process.
type driverWrap struct{ owner string }

func (d driverWrap) EnsureWindow(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	win, err := tabdriver.EnsureWindow(d.owner)
	return win, mapErr(err)
}

func (d driverWrap) Claim(ctx context.Context, url string, active bool, windowID int) (turn.Tab, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	tb, err := tabdriver.ClaimFor(d.owner, url, active, windowID)
	if err != nil {
		return nil, 0, mapErr(err)
	}
	win := 0
	if tb.WindowID != nil {
		win = *tb.WindowID
	}
	return &tabWrap{tb}, win, nil
}

func (d driverWrap) ActivateTab(ctx context.Context, tabID int) error {
	if d.owner == "" || tabID <= 0 {
		return errors.New("cannot activate without an owned tab")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	v, err := tabdriver.Call("activate_tab", map[string]any{"agent": d.owner, "tabId": tabID, "requireOwner": true})
	if err != nil {
		return mapErr(err)
	}
	m, _ := v.(map[string]any)
	if id, ok := tabdriver.Count(m["tabId"]); !ok || id != tabID {
		return errors.New("extension did not confirm activation of this tab")
	}
	return nil
}

// parked: the browser froze or discarded the tab and wants a reload first.
func parked(err error) bool {
	return strings.Contains(err.Error(), turn.FrozenMarker) || strings.Contains(err.Error(), "discarded by the browser")
}

func (d driverWrap) Attach(ctx context.Context, tabID int) (turn.Tab, error) {
	if d.owner == "" || tabID <= 0 {
		return nil, errors.New("cannot attach without an owned tab")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	attach := map[string]any{"agent": d.owner, "tabId": tabID, "requireOwner": true}
	v, err := tabdriver.Call("attach", attach)
	if err != nil && parked(err) {
		// Browsers park a tab that waits in the background, so a second message
		// minutes later meets one. The reload carries the same ownership check.
		if _, rerr := (&tabdriver.Tab{ID: tabID, Owner: d.owner}).Reload(20); rerr == nil {
			v, err = tabdriver.Call("attach", attach)
		}
	}
	if err != nil {
		return nil, mapErr(err)
	}
	m, _ := v.(map[string]any)
	if id, ok := tabdriver.Count(m["tabId"]); !ok || id != tabID || m["ownerVerified"] != true {
		return nil, errors.New("extension did not verify this session's tab")
	}
	return &tabWrap{&tabdriver.Tab{ID: tabID, Owner: d.owner}}, nil
}

func (d driverWrap) CloseTab(ctx context.Context, tabID int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return mapErr((&tabdriver.Tab{ID: tabID, Owner: d.owner}).CloseOwned())
}

func (driverWrap) TidyWindows(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// close_tab handles the last owned tab. A global sweep is not scoped
	// to this conversation, even when it carries our owner ID.
	return nil
}

// modelsTab adapts turn.Tab to models.Tab (parsed JS values, real CDP).
type modelsTab struct {
	tab turn.Tab
	ctx context.Context
}

func (a modelsTab) JS(script string) (any, error) {
	if tw, ok := a.tab.(*tabWrap); ok {
		if a.ctx != nil {
			if err := a.ctx.Err(); err != nil {
				return nil, err
			}
		}
		v, err := tw.t.JS(script)
		return v, mapErr(err)
	}
	return a.tab.Eval(a.ctx, script)
}

func (a modelsTab) CDP(method string, params map[string]any) (any, error) {
	return a.tab.CDP(a.ctx, method, params)
}

// routerWrap adapts core.Native (nil = fallthrough) to loop.Router.
type routerWrap struct{ n *core.Native }

func (r routerWrap) CallTool(ctx context.Context, name string, args map[string]any) map[string]any {
	return r.n.CallContext(ctx, name, args)
}

// poolWrap adapts mcpclient.Pool to agent.PoolIface.
type poolWrap struct{ p *mcpclient.Pool }

func (w *poolWrap) Tools() []loop.ExtraTool {
	out := []loop.ExtraTool{}
	for _, tool := range w.p.Tools {
		name, _ := tool["name"].(string)
		et := loop.ExtraTool{Name: name}
		if schema, ok := tool["inputSchema"].(map[string]any); ok {
			if props, ok := schema["properties"].(map[string]any); ok {
				for k := range props {
					et.Params = append(et.Params, k)
				}
			}
		}
		out = append(out, et)
	}
	return out
}

func (w *poolWrap) Call(name string, args map[string]any) (string, error) {
	return w.p.Call(name, args)
}

func (w *poolWrap) Broken() map[string]string { return w.p.Broken }
func (w *poolWrap) Close()                    { w.p.Close() }

// ensureBridge starts `handcium bridge serve` detached when nothing answers
// /health, mirroring agent.py spawning tools/bridge.py. The harness binary
// has no bridge subcommand, so it runs HANDCIUM_BIN when set, else looks for
// `handcium` on PATH, and otherwise explains the two ways to provide one.
func ensureBridge() {
	switch tabdriver.HealthState(tabdriver.Health()) {
	case "awake", "asleep":
		return
	}
	bin := strings.TrimSpace(os.Getenv("HANDCIUM_BIN"))
	if bin == "" {
		found, err := exec.LookPath("handcium")
		if err != nil {
			fmt.Fprintln(os.Stderr, "browser bridge is not answering; start `handcium bridge serve` or set HANDCIUM_BIN to the handcium binary")
			return
		}
		bin = found
	}
	cmd := exec.Command(bin, "bridge", "serve")
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.Stdin = nil
	sysutil.DetachProcess(cmd)
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "could not start browser bridge with %q: %v; start `handcium bridge serve` or set HANDCIUM_BIN\n", bin, err)
		return
	}
	go func() { _ = cmd.Wait() }()
	awaitBridge(bridgeStartWait, func() bool { return tabdriver.HealthState(tabdriver.Health()) == "awake" })
}

// bridgeStartWait covers the bridge's own start and the extension finding it
// again; it sleeps when nobody uses it, so most first turns pass through here.
const bridgeStartWait = 25 * time.Second

// awaitBridge gives a freshly started bridge time to be used. Without it the
// turn that woke the bridge was refused by it.
func awaitBridge(limit time.Duration, ready func() bool) bool {
	for end := time.Now().Add(limit); ; time.Sleep(200 * time.Millisecond) {
		if ready() {
			return true
		}
		if time.Now().After(end) {
			return false
		}
	}
}

// driverMode selects the browser driver: "bridge" (default, the extension
// talking to a live tab) or "rod" (a standalone browserdriver.Rod browser).
func driverMode() string {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("HANDCIUM_DRIVER")), "rod") {
		return "rod"
	}
	return "bridge"
}

// rodProfileDir is the standalone rod browser's profile directory:
// HANDCIUM_PROFILE_DIR when set, else ~/.local/state/handcium-harness/profile.
func rodProfileDir() string {
	if v := strings.TrimSpace(os.Getenv("HANDCIUM_PROFILE_DIR")); v != "" {
		if v == "~" || strings.HasPrefix(v, "~/") {
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				if v == "~" {
					return home
				}
				return filepath.Join(home, v[2:])
			}
		}
		return filepath.Clean(v)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "state", "handcium-harness", "profile")
	}
	return filepath.Join(".handcium-harness", "profile")
}

// rodHeaded reports whether the standalone rod browser shows a window
// (default true so logins are visible; HANDCIUM_HEADLESS=1 hides it).
func rodHeaded() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("HANDCIUM_HEADLESS"))) {
	case "1", "true", "yes":
		return false
	default:
		return true
	}
}

// statePathOf mirrors agent.py: state.json beside the code, overridable.
func statePathOf() string {
	if v := os.Getenv("HANDCIUM_STATE_PATH"); v != "" {
		return v
	}
	exe, err := os.Executable()
	if err == nil {
		return filepath.Join(filepath.Dir(exe), "state.json")
	}
	return "state.json"
}

// runAgent builds the ACP server with every seam wired to the real packages.
func runAgent(ctx context.Context) error {
	srv := agent.NewServer(os.Stdout)
	srv.StatePath = statePathOf()
	turn.StateFile = srv.StatePath
	var rodBrowser *browserdriver.Rod
	if driverMode() == "rod" {
		rodBrowser = browserdriver.NewRod(rodProfileDir())
		if err := rodBrowser.Start(ctx, rodHeaded()); err != nil {
			return fmt.Errorf("HANDCIUM_DRIVER=rod: %w", err)
		}
		defer func() { _ = rodBrowser.Stop() }()
	}
	srv.DriverForOwner = func(owner string) turn.Driver {
		if rodBrowser != nil {
			return rodBrowser.Driver()
		}
		return driverWrap{owner: owner}
	}
	srv.Catalog = func(site string) []agent.Model {
		entries := models.Catalog(site)
		out := make([]agent.Model, len(entries))
		for i, e := range entries {
			out[i] = agent.Model{Slug: e.Value, Label: e.Name, Description: e.Description}
		}
		return out
	}
	srv.DefaultModel = models.DefaultModelFor
	srv.SwitchModel = func(ctx context.Context, site, slug string, tab turn.Tab) agent.SwitchResult {
		if tab == nil {
			return agent.SwitchResult{Truth: "recorded_only", Reason: "no tab attached"}
		}
		r := models.Switch(slug, modelsTab{tab: tab, ctx: ctx}, site)
		return agent.SwitchResult{Applied: r.Applied, Truth: r.Truth, Reason: r.Why, Label: r.Page}
	}
	srv.BridgeStatus = func() string {
		return tabdriver.HealthState(tabdriver.Health())
	}
	srv.PacingWarn = func() string {
		for _, site := range []string{"chatgpt", "claude", "mistral", "gemini"} {
			if note := core.Blocked(site); note != "" {
				return note
			}
		}
		return ""
	}
	srv.StuckNote = func(sessionID string) string {
		return core.Text(core.Row(sessionID))
	}
	srv.NewRouter = func(sessionID, workdir string, caps map[string]any,
		request func(method string, params map[string]any, limitS float64) (any, bool)) loop.Router {
		cr := func(method string, params map[string]any, limit time.Duration) (any, error) {
			v, ok := request(method, params, limit.Seconds())
			if !ok {
				return nil, errors.New("client did not answer")
			}
			return v, nil
		}
		return routerWrap{core.NewNative(cr, caps, sessionID, workdir, nil)}
	}
	srv.NewPool = func(servers []any) agent.PoolIface {
		list := mcpclient.ServersFrom(map[string]any{"mcpServers": servers}, 20*time.Second)
		if len(list) == 0 {
			return nil
		}
		pool := mcpclient.NewPool(list, nil).Start()
		return &poolWrap{pool}
	}
	if rodBrowser == nil {
		srv.EnsureBridge = ensureBridge
	}
	return srv.Serve(ctx, os.Stdin)
}
