package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jayptl-me/handcium-harness/core"
	"github.com/jayptl-me/handcium-harness/internal/lease"
	"github.com/jayptl-me/handcium-harness/internal/sysutil"
	"github.com/jayptl-me/handcium-harness/mcpclient"
	"github.com/jayptl-me/handcium-harness/models"
	"github.com/jayptl-me/handcium-harness/tabdriver"
	"github.com/jayptl-me/handcium-harness/turn"
)

type bridgeRequest struct {
	Cmd     map[string]any `json:"cmd"`
	Timeout float64        `json:"timeout"`
}

func setupMockBridge(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), ".bridge-token")
	if err := os.WriteFile(tokenFile, []byte("test-token\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	origTokenPath := tabdriver.TokenPath
	tabdriver.TokenPath = tokenFile
	t.Cleanup(func() {
		tabdriver.TokenPath = origTokenPath
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.URL.Path == "/request" || r.URL.Path == lease.ScopedPath) && r.Header.Get("x-bridge-token") != "test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("DIA_BRIDGE", srv.URL)
	return srv
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("content-type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func scopedOK(w http.ResponseWriter, result any) {
	writeJSON(w, map[string]any{"id": "012345abcdef", "lease": 1, "scopedProtocol": lease.ScopedProtocol, "ok": true, "result": result})
}

func scopedErr(w http.ResponseWriter, msg string) {
	writeJSON(w, map[string]any{"id": "012345abcdef", "lease": 1, "scopedProtocol": lease.ScopedProtocol, "ok": false, "error": msg})
}

func unwrapCmd(req *bridgeRequest) {
	if req.Cmd["type"] == lease.ScopedProtocol {
		if inner, ok := req.Cmd["command"].(map[string]any); ok {
			req.Cmd = inner
		}
	}
}

func TestMapErr(t *testing.T) {
	if got := mapErr(nil); got != nil {
		t.Fatalf("mapErr(nil) = %v, want nil", got)
	}

	unavail := &tabdriver.BridgeUnavailable{Msg: "bridge down"}
	got := mapErr(unavail)
	if !errors.Is(got, turn.ErrBridgeUnavailable) {
		t.Fatalf("mapErr(BridgeUnavailable) = %v, want ErrBridgeUnavailable", got)
	}
	if !strings.Contains(got.Error(), "bridge down") {
		t.Fatalf("mapErr(BridgeUnavailable) error %q missing message", got.Error())
	}

	closed := &tabdriver.TabClosed{Msg: "no such tab: 7"}
	got = mapErr(closed)
	if !errors.Is(got, turn.ErrTabClosed) {
		t.Fatalf("mapErr(TabClosed) = %v, want ErrTabClosed", got)
	}
	if !strings.Contains(got.Error(), "no such tab: 7") {
		t.Fatalf("mapErr(TabClosed) error %q missing message", got.Error())
	}

	plain := errors.New("other error")
	if got := mapErr(plain); got != plain {
		t.Fatalf("mapErr(plain) = %v, want %v", got, plain)
	}
}

func TestToInt(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want int
	}{
		{"int", int(42), 42},
		{"int64", int64(99), 99},
		{"float64", float64(17), 17},
		{"json.Number", json.Number("123"), 123},
		{"bad json.Number", json.Number("nope"), 0},
		{"string", "42", 0},
		{"nil", nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := toInt(tc.in); got != tc.want {
				t.Fatalf("toInt(%T(%v)) = %d, want %d", tc.in, tc.in, got, tc.want)
			}
		})
	}
}

func TestTabWrap(t *testing.T) {
	var calls atomic.Int32
	srv := setupMockBridge(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			writeJSON(w, map[string]any{"ok": true, "pollers": 1})
			return
		}
		calls.Add(1)
		var req bridgeRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		unwrapCmd(&req)
		switch req.Cmd["type"] {
		case "eval":
			expr, _ := req.Cmd["expression"].(string)
			switch expr {
			case "str":
				scopedOK(w, map[string]any{"value": "hello"})
			case "obj":
				scopedOK(w, map[string]any{"value": map[string]any{"n": 3}})
			case "closed":
				scopedErr(w, "no such tab: 11")
			default:
				scopedErr(w, "timeout waiting for extension")
			}
		case "cdp":
			params, _ := req.Cmd["params"].(map[string]any)
			if params["fail"] == true {
				scopedErr(w, "no such tab: 11")
				return
			}
			scopedOK(w, map[string]any{"result": map[string]any{"ok": true}})
		case "tab_go":
			scopedOK(w, map[string]any{"tabId": 11, "loaded": true})
		case "close_tab":
			scopedOK(w, map[string]any{"closed": 11})
		default:
			t.Errorf("unexpected cmd type: %v", req.Cmd["type"])
		}
	})

	tw := &tabWrap{t: &tabdriver.Tab{ID: 11, Owner: lease.AgentID}}
	if tw.ID() != 11 {
		t.Fatalf("ID() = %d, want 11", tw.ID())
	}

	ctx := context.Background()
	if got, err := tw.Eval(ctx, "str"); err != nil || got != "hello" {
		t.Fatalf("Eval(str) = (%q, %v), want (\"hello\", nil)", got, err)
	}
	if got, err := tw.Eval(ctx, "obj"); err != nil || got != `{"n":3}` {
		t.Fatalf("Eval(obj) = (%q, %v), want (`{\"n\":3}`, nil)", got, err)
	}
	if _, err := tw.Eval(ctx, "closed"); !errors.Is(err, turn.ErrTabClosed) {
		t.Fatalf("Eval(closed) err = %v, want ErrTabClosed", err)
	}
	if _, err := tw.Eval(ctx, "timeout"); !errors.Is(err, turn.ErrBridgeUnavailable) {
		t.Fatalf("Eval(timeout) err = %v, want ErrBridgeUnavailable", err)
	}

	if v, err := tw.CDP(ctx, "Page.reload", nil); err != nil || v == nil {
		t.Fatalf("CDP(ok) = (%v, %v), want non-nil map", v, err)
	}
	if _, err := tw.CDP(ctx, "Page.reload", map[string]any{"fail": true}); !errors.Is(err, turn.ErrTabClosed) {
		t.Fatalf("CDP(fail) err = %v, want ErrTabClosed", err)
	}

	if err := tw.Reload(ctx); err != nil {
		t.Fatalf("Reload(ok) err = %v, want nil", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close(ok) err = %v, want nil", err)
	}

	// Cancelled context must fail before sending any HTTP request.
	before := calls.Load()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tw.Eval(canceled, "str"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Eval(canceled) err = %v, want context.Canceled", err)
	}
	if _, err := tw.CDP(canceled, "Page.reload", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("CDP(canceled) err = %v, want context.Canceled", err)
	}
	if err := tw.Reload(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Reload(canceled) err = %v, want context.Canceled", err)
	}
	if calls.Load() != before {
		t.Fatalf("canceled tabWrap calls hit bridge %d times, want 0", calls.Load()-before)
	}

	// Closing the bridge server must surface ErrBridgeUnavailable from tabWrap.Close.
	srv.Close()
	if err := tw.Close(); !errors.Is(err, turn.ErrBridgeUnavailable) {
		t.Fatalf("Close(bridge down) err = %v, want ErrBridgeUnavailable", err)
	}
}

func TestDriverWrap(t *testing.T) {
	var calls atomic.Int32
	setupMockBridge(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			writeJSON(w, map[string]any{"ok": true, "pollers": 1})
			return
		}
		calls.Add(1)
		var req bridgeRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		unwrapCmd(&req)
		switch req.Cmd["type"] {
		case "ensure_window":
			scopedOK(w, map[string]any{"windowId": 55})
		case "claim":
			url, _ := req.Cmd["url"].(string)
			switch url {
			case "https://bridge-assigned.example":
				// Bridge assigns a different windowId than caller requested.
				scopedOK(w, map[string]any{"tabId": 101, "windowId": 99, "ours": true, "ownerVerified": true})
			case "https://no-window-id.example":
				// Bridge omits windowId; the claim cannot be confirmed.
				scopedOK(w, map[string]any{"tabId": 102, "ours": true, "ownerVerified": true})
			case "https://zero-window.example":
				scopedOK(w, map[string]any{"tabId": 103, "windowId": 77, "ours": true, "ownerVerified": true})
			case "https://claimed.example":
				scopedOK(w, map[string]any{"tabId": 104, "windowId": 42, "ours": true, "ownerVerified": true})
			default:
				scopedErr(w, "timeout waiting for extension")
			}
		case "activate_tab":
			scopedOK(w, map[string]any{"tabId": 101})
		case "attach":
			scopedOK(w, map[string]any{"tabId": 101, "ownerVerified": true})
		case "close_tab":
			scopedOK(w, map[string]any{"closed": 101})
		case "tidy_windows":
			scopedOK(w, map[string]any{})
		default:
			t.Errorf("unexpected cmd type: %v", req.Cmd["type"])
		}
	})

	d := driverWrap{owner: lease.AgentID}
	ctx := context.Background()

	win, err := d.EnsureWindow(ctx)
	if err != nil || win != 55 {
		t.Fatalf("EnsureWindow() = (%d, %v), want (55, nil)", win, err)
	}

	// Bridge assigns a different windowId than requested: claim unconfirmed.
	if _, _, err := d.Claim(ctx, "https://bridge-assigned.example", true, 42); err == nil || !strings.Contains(err.Error(), "claim unconfirmed") {
		t.Fatalf("Claim(bridge-assigned) err = %v, want claim unconfirmed", err)
	}

	// Bridge omits windowId: claim unconfirmed.
	if _, _, err := d.Claim(ctx, "https://no-window-id.example", false, 42); err == nil || !strings.Contains(err.Error(), "claim unconfirmed") {
		t.Fatalf("Claim(no-window-id) err = %v, want claim unconfirmed", err)
	}

	// windowID == 0: claim requires a managed window.
	if _, _, err := d.Claim(ctx, "https://zero-window.example", false, 0); err == nil {
		t.Fatalf("Claim(zero-window) err = nil, want managed-window error")
	}

	// Confirmed claim in the requested window.
	tab, gotWin, err := d.Claim(ctx, "https://claimed.example", false, 42)
	if err != nil {
		t.Fatalf("Claim(claimed) err = %v", err)
	}
	if tab.ID() != 104 || gotWin != 42 {
		t.Fatalf("Claim(claimed) = (tab %d, win %d), want (tab 104, win 42)", tab.ID(), gotWin)
	}

	if _, _, err := d.Claim(ctx, "https://fail.example", false, 42); !errors.Is(err, turn.ErrBridgeUnavailable) {
		t.Fatalf("Claim(fail) err = %v, want ErrBridgeUnavailable", err)
	}

	if err := d.ActivateTab(ctx, 101); err != nil {
		t.Fatalf("ActivateTab err = %v", err)
	}
	attached, err := d.Attach(ctx, 101)
	if err != nil || attached.ID() != 101 {
		t.Fatalf("Attach = (%v, %v), want tab 101", attached, err)
	}
	if err := d.CloseTab(ctx, 101); err != nil {
		t.Fatalf("CloseTab err = %v", err)
	}
	if err := d.TidyWindows(ctx); err != nil {
		t.Fatalf("TidyWindows err = %v", err)
	}

	// Cancelled context must be checked before every bridge call.
	before := calls.Load()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := d.EnsureWindow(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("EnsureWindow(canceled) = %v, want context.Canceled", err)
	}
	if _, _, err := d.Claim(canceled, "https://bridge-assigned.example", true, 42); !errors.Is(err, context.Canceled) {
		t.Fatalf("Claim(canceled) = %v, want context.Canceled", err)
	}
	if err := d.ActivateTab(canceled, 101); !errors.Is(err, context.Canceled) {
		t.Fatalf("ActivateTab(canceled) = %v, want context.Canceled", err)
	}
	if _, err := d.Attach(canceled, 101); !errors.Is(err, context.Canceled) {
		t.Fatalf("Attach(canceled) = %v, want context.Canceled", err)
	}
	if err := d.CloseTab(canceled, 101); !errors.Is(err, context.Canceled) {
		t.Fatalf("CloseTab(canceled) = %v, want context.Canceled", err)
	}
	if err := d.TidyWindows(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("TidyWindows(canceled) = %v, want context.Canceled", err)
	}
	if calls.Load() != before {
		t.Fatalf("canceled driverWrap calls hit bridge %d times, want 0", calls.Load()-before)
	}
}

type stubTurnTab struct {
	evalFn func(ctx context.Context, script string) (string, error)
	cdpFn  func(ctx context.Context, method string, params map[string]any) (any, error)
}

func (s *stubTurnTab) ID() int { return 9 }
func (s *stubTurnTab) Eval(ctx context.Context, script string) (string, error) {
	return s.evalFn(ctx, script)
}
func (s *stubTurnTab) CDP(ctx context.Context, method string, params map[string]any) (any, error) {
	return s.cdpFn(ctx, method, params)
}
func (s *stubTurnTab) Reload(ctx context.Context) error { return nil }
func (s *stubTurnTab) Close() error                     { return nil }

func TestModelsTab(t *testing.T) {
	setupMockBridge(t, func(w http.ResponseWriter, r *http.Request) {
		var req bridgeRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		unwrapCmd(&req)
		switch req.Cmd["type"] {
		case "eval":
			expr, _ := req.Cmd["expression"].(string)
			switch expr {
			case "str42":
				scopedOK(w, map[string]any{"value": "42"})
			case "strTrue":
				scopedOK(w, map[string]any{"value": "true"})
			case "strNull":
				scopedOK(w, map[string]any{"value": "null"})
			case "num42":
				scopedOK(w, map[string]any{"value": 42})
			case "closed":
				scopedErr(w, "no such tab: 22")
			default:
				// models.Page script
				scopedOK(w, map[string]any{"value": `{"ok":true,"label":"GPT-5","x":10,"y":20}`})
			}
		case "cdp":
			scopedOK(w, map[string]any{"result": map[string]any{"cdp": true}})
		}
	})

	ctx := context.Background()
	mt := modelsTab{tab: &tabWrap{t: &tabdriver.Tab{ID: 22, Owner: lease.AgentID}}, ctx: ctx}

	// Bug reproduction: JSON-looking strings must remain strings, not be coerced by json.Unmarshal.
	for _, tc := range []struct {
		expr string
		want string
	}{
		{"str42", "42"},
		{"strTrue", "true"},
		{"strNull", "null"},
	} {
		got, err := mt.JS(tc.expr)
		if err != nil {
			t.Fatalf("modelsTab.JS(%s) err = %v", tc.expr, err)
		}
		s, ok := got.(string)
		if !ok || s != tc.want {
			t.Fatalf("modelsTab.JS(%s) = %T(%#v), want string(%q)", tc.expr, got, got, tc.want)
		}
	}

	// Native JSON numbers from bridge remain numeric.
	gotNum, err := mt.JS("num42")
	if err != nil {
		t.Fatalf("modelsTab.JS(num42) err = %v", err)
	}
	if f, ok := gotNum.(float64); !ok || f != 42 {
		t.Fatalf("modelsTab.JS(num42) = %T(%#v), want float64(42)", gotNum, gotNum)
	}

	// Errors are mapped via mapErr.
	if _, err := mt.JS("closed"); !errors.Is(err, turn.ErrTabClosed) {
		t.Fatalf("modelsTab.JS(closed) err = %v, want ErrTabClosed", err)
	}

	// Cancelled context is respected on *tabWrap path.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (modelsTab{tab: &tabWrap{t: &tabdriver.Tab{ID: 22, Owner: lease.AgentID}}, ctx: canceled}).JS("str42"); !errors.Is(err, context.Canceled) {
		t.Fatalf("modelsTab.JS(canceled) err = %v, want context.Canceled", err)
	}

	// Compatibility with models.Page (which reads JSON string via jsString).
	page := models.Page(mt, "chatgpt")
	if ok, _ := page["ok"].(bool); !ok || page["label"] != "GPT-5" {
		t.Fatalf("models.Page(modelsTab) = %#v, want ok=true label=GPT-5", page)
	}

	// CDP delegation.
	cdpRes, err := mt.CDP("Page.reload", nil)
	if err != nil || cdpRes == nil {
		t.Fatalf("modelsTab.CDP = (%v, %v), want non-nil", cdpRes, err)
	}

	// Non-*tabWrap turn.Tab must also preserve strings without json.Unmarshal.
	stub := &stubTurnTab{
		evalFn: func(_ context.Context, script string) (string, error) { return script, nil },
		cdpFn:  func(_ context.Context, method string, _ map[string]any) (any, error) { return method, nil },
	}
	mtStub := modelsTab{tab: stub, ctx: ctx}
	for _, raw := range []string{"42", "true", "null", `{"ok":true}`} {
		got, err := mtStub.JS(raw)
		if err != nil {
			t.Fatalf("stub modelsTab.JS(%q) err = %v", raw, err)
		}
		if s, ok := got.(string); !ok || s != raw {
			t.Fatalf("stub modelsTab.JS(%q) = %T(%#v), want string(%q)", raw, got, got, raw)
		}
	}
}

func TestPoolWrap(t *testing.T) {
	p := mcpclient.NewPool(nil, nil)
	p.Tools = []map[string]any{
		{
			"name": "search",
			"inputSchema": map[string]any{
				"properties": map[string]any{
					"query": map[string]any{"type": "string"},
					"limit": map[string]any{"type": "integer"},
				},
			},
		},
		{"name": "ping"},
	}
	p.Broken["bad"] = "failed to start"

	pw := &poolWrap{p: p}
	tools := pw.Tools()
	if len(tools) != 2 {
		t.Fatalf("Tools() len = %d, want 2", len(tools))
	}
	if tools[0].Name != "search" {
		t.Fatalf("tools[0].Name = %q, want search", tools[0].Name)
	}
	sort.Strings(tools[0].Params)
	if strings.Join(tools[0].Params, ",") != "limit,query" {
		t.Fatalf("tools[0].Params = %v, want [limit query]", tools[0].Params)
	}
	if tools[1].Name != "ping" || len(tools[1].Params) != 0 {
		t.Fatalf("tools[1] = %+v, want ping with 0 params", tools[1])
	}

	if _, err := pw.Call("missing", nil); err == nil {
		t.Fatalf("Call(missing) expected error, got nil")
	}
	if got := pw.Broken()["bad"]; got != "failed to start" {
		t.Fatalf("Broken()[bad] = %q, want failed to start", got)
	}
	pw.Close()
}

func TestPacerAndStuckAdapters(t *testing.T) {
	tmp := t.TempDir()
	origLog, origState, origRec := core.PacingLogPath, core.PacingStatePath, core.RecoveriesDir
	core.PacingLogPath = filepath.Join(tmp, "pacing.jsonl")
	core.PacingStatePath = filepath.Join(tmp, "pacing.json")
	core.RecoveriesDir = filepath.Join(tmp, "recoveries")
	t.Cleanup(func() {
		core.PacingLogPath = origLog
		core.PacingStatePath = origState
		core.RecoveriesDir = origRec
	})

	p := pacerAdapter{}
	if got := p.Blocked("chatgpt"); got != "" {
		t.Fatalf("initial Blocked = %q, want empty", got)
	}
	p.Record("send", "chatgpt")
	if p.NoteLimit("normal assistant reply", "chatgpt") {
		t.Fatalf("NoteLimit(normal) = true, want false")
	}
	if !p.NoteLimit("You've reached your usage limit, try again in 2 hours", "chatgpt") {
		t.Fatalf("NoteLimit(limit) = false, want true")
	}
	if got := p.Blocked("chatgpt"); got == "" {
		t.Fatalf("Blocked after NoteLimit = empty, want non-empty cooldown note")
	}

	s := stuckAdapter{}
	s.Note("sess-1", "reload", false, "timed out")
	if row := core.Row("sess-1"); len(row) == 0 {
		t.Fatalf("Row after Note is empty")
	}
	s.GiveUp("sess-1", "tab frozen")
	if row := core.Row("sess-1"); row["status"] != "stuck" {
		t.Fatalf("Row status after GiveUp = %v, want stuck", row["status"])
	}
	s.Clear("sess-1")
	if row := core.Row("sess-1"); row["status"] != "done" {
		t.Fatalf("Row status after Clear = %v, want done", row["status"])
	}
}

func TestStatePathOf(t *testing.T) {
	t.Setenv("HANDCIUM_STATE_PATH", "/tmp/custom-state.json")
	if got := statePathOf(); got != "/tmp/custom-state.json" {
		t.Fatalf("statePathOf() with env = %q, want /tmp/custom-state.json", got)
	}

	t.Setenv("HANDCIUM_STATE_PATH", "")
	if got := statePathOf(); !strings.HasSuffix(got, string(filepath.Separator)+"state.json") && got != "state.json" {
		t.Fatalf("statePathOf() default = %q, want .../state.json", got)
	}

	cmd := exec.Command("true")
	sysutil.DetachProcess(cmd)
	if runtime.GOOS != "windows" {
		if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setsid {
			t.Fatalf("detachProcess did not set SysProcAttr.Setsid = true")
		}
	}
}

func TestInitHealthClosures(t *testing.T) {
	var mode atomic.Int32 // 0=awake(2), 1=asleep(0), 2=unreadable(500)
	srv := setupMockBridge(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		switch mode.Load() {
		case 0:
			writeJSON(w, map[string]any{"ok": true, "pollers": 2})
		case 1:
			writeJSON(w, map[string]any{"ok": true, "pollers": 0})
		case 2:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("not json"))
		}
	})

	// Awake
	mode.Store(0)
	if n := turn.BridgePollers(); n == nil || *n != 2 {
		t.Fatalf("BridgePollers(awake) = %v, want 2", n)
	}
	if note := turn.BridgeAsleepNote(); note != "" {
		t.Fatalf("BridgeAsleepNote(awake) = %q, want empty", note)
	}

	// Asleep
	mode.Store(1)
	if n := turn.BridgePollers(); n == nil || *n != 0 {
		t.Fatalf("BridgePollers(asleep) = %v, want 0", n)
	}
	if note := turn.BridgeAsleepNote(); note != "" {
		t.Fatalf("BridgeAsleepNote(asleep) = %q, want empty", note)
	}

	// Unreadable
	mode.Store(2)
	if n := turn.BridgePollers(); n != nil {
		t.Fatalf("BridgePollers(unreadable) = %v, want nil", *n)
	}
	if note := turn.BridgeAsleepNote(); note != turn.SquatterNote {
		t.Fatalf("BridgeAsleepNote(unreadable) = %q, want SquatterNote", note)
	}

	// No answer (server closed)
	srv.Close()
	if n := turn.BridgePollers(); n != nil {
		t.Fatalf("BridgePollers(no answer) = %v, want nil", *n)
	}
	if note := turn.BridgeAsleepNote(); note != "" {
		t.Fatalf("BridgeAsleepNote(no answer) = %q, want empty", note)
	}
}
