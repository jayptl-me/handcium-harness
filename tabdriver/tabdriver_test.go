package tabdriver

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jayptl-me/handcium-harness/internal/lease"
)

// Ported from dia-agent/tests/test_tabdriver_suspend_retry.py and the
// health_state rows of test_probe_sites.py.

const timeoutText = "timeout waiting for extension"

// Env override must win over any on-disk token, and no env name may be
// needed for the walk-up to find a repo-root .bridge-token (the rename
// must never reintroduce a hardcoded dia-mcp path).
func TestDefaultTokenPath(t *testing.T) {
	t.Setenv("DIA_TOKEN_FILE", "")
	t.Setenv("HANDCIUM_TOKEN_FILE", "")
	t.Setenv("DIA_BRIDGE_TOKEN_PATH", "")

	custom := filepath.Join(t.TempDir(), "custom-token")
	t.Setenv("DIA_TOKEN_FILE", custom)
	if got := defaultTokenPath(); got != custom {
		t.Fatalf("DIA_TOKEN_FILE: got %q want %q", got, custom)
	}
	t.Setenv("DIA_TOKEN_FILE", "")
	t.Setenv("HANDCIUM_TOKEN_FILE", custom)
	if got := defaultTokenPath(); got != custom {
		t.Fatalf("HANDCIUM_TOKEN_FILE: got %q want %q", got, custom)
	}
	t.Setenv("HANDCIUM_TOKEN_FILE", "")
	t.Setenv("DIA_BRIDGE_TOKEN_PATH", custom)
	if got := defaultTokenPath(); got != custom {
		t.Fatalf("DIA_BRIDGE_TOKEN_PATH: got %q want %q", got, custom)
	}
	t.Setenv("DIA_BRIDGE_TOKEN_PATH", "")

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".bridge-token"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	assistant := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(assistant, 0o755); err != nil {
		t.Fatal(err)
	}
	if got, ok := walkUpToken(assistant); !ok || got != filepath.Join(root, ".bridge-token") {
		t.Fatalf("walkUpToken: got %q ok=%v", got, ok)
	}
	lone := t.TempDir()
	if _, ok := walkUpToken(lone); ok {
		t.Fatalf("walkUpToken(%q) found a token where none exists", lone)
	}
	if !strings.HasSuffix(defaultTokenPath(), ".bridge-token") {
		t.Fatalf("defaultTokenPath must end in .bridge-token, got %q", defaultTokenPath())
	}
}

func notStarted() map[string]any {
	return map[string]any{"ok": false, "error": timeoutText, "started": false, "withdrawn": true}
}

func mayHaveRun() map[string]any {
	return map[string]any{"ok": false, "error": timeoutText, "started": true, "withdrawn": false}
}

func withSend(t *testing.T, answers []map[string]any) *int {
	t.Helper()
	calls := new(int)
	old := sendFunc
	sendFunc = func(path string, body []byte, timeout time.Duration) (map[string]any, error) {
		i := *calls
		*calls += 1
		if i >= len(answers) {
			i = len(answers) - 1
		}
		return answers[i], nil
	}
	oldHealth := healthFunc
	healthFunc = func() any { return map[string]any{"pollers": 0} }
	t.Cleanup(func() { sendFunc = old; healthFunc = oldHealth })
	return calls
}

func TestDiagnosticNeverStartedIsResentOnce(t *testing.T) {
	calls := withSend(t, []map[string]any{
		notStarted(),
		{"ok": true, "result": map[string]any{"value": 7}},
	})
	result, err := Call("status", nil)
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if *calls != 2 {
		t.Fatalf("send calls = %d want 2 (never-started resent once)", *calls)
	}
	if m, isMap := result.(map[string]any); !isMap || m["value"] != 7 {
		t.Fatalf("result = %v", result)
	}
}

func TestMayHaveRunIsNeverResent(t *testing.T) {
	calls := withSend(t, []map[string]any{mayHaveRun()})
	_, err := Call("status", nil)
	if *calls != 1 {
		t.Fatalf("send calls = %d want exactly 1", *calls)
	}
	bu, isBU := err.(*BridgeUnavailable)
	if !isBU {
		t.Fatalf("error = %T %v want BridgeUnavailable", err, err)
	}
	if !strings.Contains(bu.Msg, timeoutText) {
		t.Fatalf("message lacks raw timeout: %q", bu.Msg)
	}
}

func TestPlainFailureIsNotRetried(t *testing.T) {
	calls := withSend(t, []map[string]any{
		{"ok": false, "error": "boom"},
		{"ok": true, "result": map[string]any{}},
	})
	_, err := Call("status", nil)
	if err == nil || *calls != 1 {
		t.Fatalf("err=%v calls=%d want 1 call and an error", err, *calls)
	}
}

func TestScopedClaimRequiresExactProofAndNeverReplays(t *testing.T) {
	const owner = "fixture-owner"
	for name, reply := range map[string]map[string]any{
		"no worker": {"ok": false, "scopedProtocol": lease.ScopedProtocol, "code": "ERR_SCOPED_CAPABILITY",
			"error": timeoutText, "started": false, "withdrawn": true},
		"lost result": {"ok": false, "scopedProtocol": lease.ScopedProtocol, "code": "ERR_SCOPED_UNCONFIRMED", "error": "unknown"},
		"unmarked":    {"ok": true, "result": map[string]any{"windowId": 9, "tabId": 7, "ours": true, "ownerVerified": true}},
		"wrong window": {"ok": true, "scopedProtocol": lease.ScopedProtocol,
			"result": map[string]any{"windowId": 8, "tabId": 7, "ours": true, "ownerVerified": true}},
		"missing window": {"ok": true, "scopedProtocol": lease.ScopedProtocol,
			"result": map[string]any{"tabId": 7, "ours": true, "ownerVerified": true}},
		"missing proof": {"ok": true, "scopedProtocol": lease.ScopedProtocol,
			"result": map[string]any{"windowId": 9, "tabId": 7, "ours": true}},
		"invalid tab": {"ok": true, "scopedProtocol": lease.ScopedProtocol,
			"result": map[string]any{"windowId": 9, "tabId": 7.5, "ours": true, "ownerVerified": true}},
	} {
		t.Run(name, func(t *testing.T) {
			calls := withSend(t, []map[string]any{reply})
			if tab, err := ClaimFor(owner, "about:blank", false, 9); tab != nil || err == nil || *calls != 1 {
				t.Fatalf("tab=%v err=%v sends=%d", tab, err, *calls)
			}
		})
	}
}

func TestScopedInvalidTargetsNeverReachBridge(t *testing.T) {
	calls := withSend(t, []map[string]any{{"ok": true}})
	for _, cmd := range []map[string]any{
		{"type": "claim", "agent": "owner"},
		{"type": "claim", "agent": "owner", "windowId": 0},
		{"type": "claim", "agent": "owner", "windowId": 9, "requireOwner": false},
		{"type": "claim", "agent": "owner", "windowId": 9, "lease": "client"},
		{"type": "ensure_window", "agent": "owner", "tabId": 7},
		{"type": "release", "agent": "recovered"},
		{"type": "detach", "agent": " a "},
		{"type": "status", "tabId": 7},
		{"type": "eval", "tabId": 7, "requireOwner": true},
		{"type": "eval", "agent": "owner", "tabId": 7},
		{"type": "attach", "agent": "owner", "tabId": 0, "requireOwner": true},
		{"type": "cdp", "agent": "owner", "tabId": 7, "requireOwner": true, "method": "Page.navigate"},
		{"type": "network", "agent": "owner", "tabId": 7, "requireOwner": true},
	} {
		if _, err := Post(cmd, TabWait); err == nil {
			t.Errorf("accepted command %v", cmd)
		}
	}
	if _, err := (&Tab{ID: 7}).JS("1"); err == nil {
		t.Error("ownerless tab permitted evaluation")
	}
	if *calls != 0 {
		t.Fatalf("sent %d invalid commands", *calls)
	}
}

func TestNoRedirectOrDowngrade(t *testing.T) {
	old := TokenPath
	t.Cleanup(func() { TokenPath = old })
	TokenPath = filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(TokenPath, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, code := range []int{http.StatusTemporaryRedirect, http.StatusNotFound} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != lease.ScopedPath {
				t.Error("replayed request on an unscoped path")
				return
			}
			w.Header().Set("Location", "/request")
			w.WriteHeader(code)
			fmt.Fprint(w, `{"ok":true,"scopedProtocol":"handcium.scoped.v1","result":{"windowId":9}}`)
		}))
		t.Setenv("DIA_BRIDGE", server.URL)
		_, err := EnsureWindow("fixture-owner")
		server.Close()
		if err == nil {
			t.Fatalf("accepted HTTP %d", code)
		}
	}
}

func TestNeutralAsleepCopy(t *testing.T) {
	old := healthFunc
	t.Cleanup(func() { healthFunc = old })

	healthFunc = func() any { return map[string]any{"pollers": 0} }
	for _, note := range []string{NotAwakeNote("asleep"), AsleepNote()} {
		if strings.Contains(note, "Dia") {
			t.Fatalf("asleep copy still names a browser brand: %q", note)
		}
		if !strings.Contains(note, "background worker") {
			t.Fatalf("asleep copy lost its explanation: %q", note)
		}
	}
}

func TestAsleepNote(t *testing.T) {
	old := healthFunc
	t.Cleanup(func() { healthFunc = old })

	healthFunc = func() any {
		return map[string]any{"pollers": 0, "last_poll_seconds_ago": 266}
	}
	note := AsleepNote()
	if !strings.Contains(note, "background worker is asleep") || !strings.Contains(note, "last poll 266s ago") {
		t.Fatalf("asleep note = %q", note)
	}

	healthFunc = func() any { return map[string]any{"pollers": 2} }
	if note := AsleepNote(); note != "" {
		t.Fatalf("awake note = %q want empty", note)
	}

	// Unreadable is never dressed up as a nap.
	for _, junk := range []any{
		map[string]any{"pollers": "n/a"},
		map[string]any{"pollers": "0"},
		map[string]any{},
		Unreadable,
	} {
		healthFunc = func() any { return junk }
		note := AsleepNote()
		if !strings.Contains(note, "not in a readable form") || strings.Contains(note, "asleep") {
			t.Fatalf("junk %v note = %q want squatter sentence, never asleep", junk, note)
		}
	}

	healthFunc = func() any { return NoAnswer }
	if note := AsleepNote(); note != "" {
		t.Fatalf("no-answer note = %q want empty", note)
	}
}

func TestHealthStateRows(t *testing.T) {
	cases := []struct {
		label string
		in    any
		want  string
	}{
		{"pollers 0 asleep", map[string]any{"pollers": 0}, "asleep"},
		{"pollers 2 awake", map[string]any{"pollers": 2}, "awake"},
		{"junk string unreadable", map[string]any{"pollers": "n/a"}, "unreadable"},
		{"numeric string unreadable", map[string]any{"pollers": "0"}, "unreadable"},
		{"non-dict unreadable", []any{"ok"}, "unreadable"},
		{"nil no answer", nil, "no answer"},
		{"marker no answer", NoAnswer, "no answer"},
		{"marker unreadable", Unreadable, "unreadable"},
		{"bool pollers unreadable", map[string]any{"pollers": true}, "unreadable"},
	}
	for _, tc := range cases {
		if got := HealthState(tc.in); got != tc.want {
			t.Fatalf("%s: HealthState = %q want %q", tc.label, got, tc.want)
		}
	}
	if got := NotAwakeNote("unreadable"); !strings.Contains(got, "readable form") {
		t.Fatalf("notAwake unreadable = %q", got)
	}
	if got := NotAwakeNote("asleep"); !strings.Contains(got, "nothing is polling") {
		t.Fatalf("notAwake asleep = %q", got)
	}
	if got := NotAwakeNote("no answer"); got != "the bridge is not answering" {
		t.Fatalf("notAwake no answer = %q", got)
	}
}

func TestBridgeURLLoopbackOnly(t *testing.T) {
	for _, suffix := range []string{"/request", "/?x=", "/#x", "/%2frequest"} {
		t.Setenv("DIA_BRIDGE", "http://localhost:9777"+suffix)
		if _, err := BridgeURL(); err == nil {
			t.Errorf("accepted route override %q", suffix)
		}
	}
	t.Setenv("DIA_BRIDGE", "https://example.com")
	if _, err := BridgeURL(); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("https bridge err = %v", err)
	}
	t.Setenv("DIA_BRIDGE", "http://192.168.1.9:9777")
	if _, err := BridgeURL(); err == nil {
		t.Fatal("non-loopback http must be refused: the token would leak")
	}
	t.Setenv("DIA_BRIDGE", "http://localhost:9777/")
	got, err := BridgeURL()
	if err != nil || got != "http://localhost:9777" {
		t.Fatalf("localhost bridge = %q %v", got, err)
	}
	t.Setenv("DIA_BRIDGE", "")
	got, err = BridgeURL()
	if err != nil || got != "http://127.0.0.1:9777" {
		t.Fatalf("default bridge = %q %v", got, err)
	}
}

func TestHealthAgainstRealServer(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ok":true,"pollers":0}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	t.Setenv("DIA_BRIDGE", server.URL)

	old := healthFunc
	healthFunc = fetchHealth
	defer func() { healthFunc = old }()
	h := Health()
	if HealthState(h) != "asleep" {
		t.Fatalf("real health state = %q (%v)", HealthState(h), h)
	}
	if _, isMap := h.(map[string]any); !isMap {
		t.Fatalf("health type = %T", h)
	}
}

func TestHealthJunkBodiesAreUnreadable(t *testing.T) {
	bodies := map[string]string{
		"html 404":     "<html>404</html>",
		"empty":        "",
		"json array":   `[1,2]`,
		"invalid json": `{nope`,
	}
	for name, body := range bodies {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, body)
		}))
		t.Setenv("DIA_BRIDGE", server.URL)
		if got := fetchHealth(); got != Unreadable {
			t.Fatalf("%s: fetchHealth = %v want Unreadable", name, got)
		}
		server.Close()
	}
	// A non-200 answer with a body is still something answered.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"ok":true,"pollers":3}`)
	}))
	defer server.Close()
	t.Setenv("DIA_BRIDGE", server.URL)
	if got := fetchHealth(); got != Unreadable {
		t.Fatalf("404 health = %v want Unreadable", got)
	}
}

func TestCountShapes(t *testing.T) {
	if v, ok := Count(3); !ok || v != 3 {
		t.Fatalf("int count %v %v", v, ok)
	}
	if v, ok := Count(json.Number("4")); !ok || v != 4 {
		t.Fatalf("number count %v %v", v, ok)
	}
	for _, junk := range []any{"0", true, nil, 1.5, map[string]any{}} {
		if v, ok := Count(junk); ok {
			t.Fatalf("junk %v counted as %v", junk, v)
		}
	}
}

type capturedCall struct {
	Path    string
	Env     map[string]any
	Timeout time.Duration
}

func captureSend(t *testing.T, fn func(path string, env map[string]any, timeout time.Duration) (map[string]any, error)) *[]capturedCall {
	t.Helper()
	var sent []capturedCall
	old := sendFunc
	sendFunc = func(path string, body []byte, timeout time.Duration) (map[string]any, error) {
		var env map[string]any
		if err := json.Unmarshal(body, &env); err != nil {
			t.Fatalf("unmarshal sent body: %v", err)
		}
		sent = append(sent, capturedCall{Path: path, Env: env, Timeout: timeout})
		return fn(path, env, timeout)
	}
	oldHealth := healthFunc
	healthFunc = func() any { return map[string]any{"pollers": 1} }
	t.Cleanup(func() { sendFunc = old; healthFunc = oldHealth })
	return &sent
}

func scopedOK(result map[string]any) map[string]any {
	return map[string]any{
		"ok":             true,
		"scopedProtocol": lease.ScopedProtocol,
		"result":         result,
	}
}

func scopedErr(msg string) map[string]any {
	return map[string]any{
		"ok":             false,
		"scopedProtocol": lease.ScopedProtocol,
		"error":          msg,
	}
}

func wireScopedCommand(t *testing.T, call capturedCall) map[string]any {
	t.Helper()
	if call.Path != lease.ScopedPath {
		t.Fatalf("path = %q want %q", call.Path, lease.ScopedPath)
	}
	outer, ok := call.Env["cmd"].(map[string]any)
	if !ok {
		t.Fatalf("wire cmd = %T", call.Env["cmd"])
	}
	if outer["type"] != lease.ScopedProtocol {
		t.Fatalf("wire envelope type = %v want %q", outer["type"], lease.ScopedProtocol)
	}
	inner, ok := outer["command"].(map[string]any)
	if !ok {
		t.Fatalf("wire inner command = %T", outer["command"])
	}
	return inner
}

func TestPostWrapsScopedCommandWithoutMutatingCallerMap(t *testing.T) {
	sent := captureSend(t, func(path string, env map[string]any, timeout time.Duration) (map[string]any, error) {
		return scopedOK(map[string]any{"value": 2}), nil
	})

	callerCmd := map[string]any{
		"type":         "eval",
		"tabId":        7,
		"agent":        "owner-1",
		"requireOwner": true,
		"expression":   "1+1",
	}
	if _, err := Post(callerCmd, 5*time.Second); err != nil {
		t.Fatalf("Post: %v", err)
	}
	if callerCmd["type"] != "eval" || callerCmd["agent"] != "owner-1" {
		t.Fatalf("Post mutated caller map: %v", callerCmd)
	}
	if _, hasCommand := callerCmd["command"]; hasCommand {
		t.Fatalf("Post mutated caller map with envelope key: %v", callerCmd)
	}
	if len(*sent) != 1 {
		t.Fatalf("sent count = %d want 1", len(*sent))
	}
	inner := wireScopedCommand(t, (*sent)[0])
	if inner["type"] != "eval" || inner["agent"] != "owner-1" || inner["expression"] != "1+1" {
		t.Fatalf("wire inner cmd = %v", inner)
	}

	// Bare status remains on legacy /request.
	captureSend(t, func(path string, env map[string]any, timeout time.Duration) (map[string]any, error) {
		if path != "/request" {
			t.Fatalf("status path = %q want /request", path)
		}
		return map[string]any{"ok": true, "result": map[string]any{}}, nil
	})
	if _, err := Post(map[string]any{"type": "status"}, 5*time.Second); err != nil {
		t.Fatalf("Post status: %v", err)
	}
}

func TestErrorTypeStrings(t *testing.T) {
	bu := &BridgeUnavailable{Msg: "bridge down"}
	if bu.Error() != "bridge down" {
		t.Fatalf("BridgeUnavailable.Error() = %q", bu.Error())
	}
	tc := &TabClosed{Msg: "no such tab: 9"}
	if tc.Error() != "no such tab: 9" {
		t.Fatalf("TabClosed.Error() = %q", tc.Error())
	}
}

func TestToken(t *testing.T) {
	old := TokenPath
	t.Cleanup(func() { TokenPath = old })

	tokFile := filepath.Join(t.TempDir(), ".bridge-token")
	if err := os.WriteFile(tokFile, []byte("  secret-token-123 \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	TokenPath = tokFile
	got, err := Token()
	if err != nil {
		t.Fatalf("Token(): %v", err)
	}
	if got != "secret-token-123" {
		t.Fatalf("Token() = %q want %q", got, "secret-token-123")
	}

	TokenPath = filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := Token(); err == nil {
		t.Fatal("Token() on missing file: want error, got nil")
	}
}

func setupSendEnv(t *testing.T, serverURL, token string) {
	t.Helper()
	t.Setenv("DIA_BRIDGE", serverURL)
	oldTokenPath := TokenPath
	tokFile := filepath.Join(t.TempDir(), ".bridge-token")
	if err := os.WriteFile(tokFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	TokenPath = tokFile
	t.Cleanup(func() { TokenPath = oldTokenPath })
}

func TestSendFuncHTTPStatusHandling(t *testing.T) {
	t.Run("200 OK sends headers and decodes JSON", func(t *testing.T) {
		var gotMethod, gotPath, gotCT, gotTok string
		var gotBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotCT = r.Header.Get("content-type")
			gotTok = r.Header.Get("x-bridge-token")
			gotBody, _ = io.ReadAll(r.Body)
			w.Header().Set("content-type", "application/json")
			fmt.Fprint(w, `{"ok":true,"result":{"value":42}}`)
		}))
		defer srv.Close()
		setupSendEnv(t, srv.URL, "tok-abc")

		out, err := sendFunc("/request", []byte(`{"cmd":{"type":"ping"}}`), 2*time.Second)
		if err != nil {
			t.Fatalf("sendFunc 200: %v", err)
		}
		if gotMethod != http.MethodPost || gotPath != "/request" {
			t.Fatalf("request = %s %s", gotMethod, gotPath)
		}
		if gotCT != "application/json" || gotTok != "tok-abc" {
			t.Fatalf("headers ct=%q tok=%q", gotCT, gotTok)
		}
		if string(gotBody) != `{"cmd":{"type":"ping"}}` {
			t.Fatalf("body = %q", string(gotBody))
		}
		if ok, _ := out["ok"].(bool); !ok {
			t.Fatalf("out = %v want ok=true", out)
		}
	})

	t.Run("403 structured bridge JSON preserves error and forces ok false", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"ok":false,"error":"forbidden: missing or bad x-bridge-token"}`)
		}))
		defer srv.Close()
		setupSendEnv(t, srv.URL, "bad-tok")

		out, err := sendFunc("/request", []byte(`{}`), 2*time.Second)
		if err != nil {
			t.Fatalf("sendFunc 403 JSON: unexpected err %v", err)
		}
		if ok, exists := out["ok"].(bool); !exists || ok {
			t.Fatalf("403 out[ok] = %v (exists=%v) want false", ok, exists)
		}
		if msg, _ := out["error"].(string); !strings.Contains(msg, "forbidden") {
			t.Fatalf("403 out[error] = %q want forbidden text", msg)
		}
	})

	t.Run("409 structured bridge JSON forces ok false even if payload says ok true", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"ok":true,"error":"reload refused: 1 command in flight"}`)
		}))
		defer srv.Close()
		setupSendEnv(t, srv.URL, "tok")

		out, err := sendFunc("/request", []byte(`{}`), 2*time.Second)
		if err != nil {
			t.Fatalf("sendFunc 409 JSON: unexpected err %v", err)
		}
		if ok, exists := out["ok"].(bool); !exists || ok {
			t.Fatalf("409 out[ok] = %v (exists=%v) want false", ok, exists)
		}
		if msg, _ := out["error"].(string); !strings.Contains(msg, "reload refused") {
			t.Fatalf("409 out[error] = %q want reload refused text", msg)
		}
	})

	t.Run("empty 401 returns BridgeUnavailable with status code", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()
		setupSendEnv(t, srv.URL, "tok")

		_, err := sendFunc("/request", []byte(`{}`), 2*time.Second)
		var bu *BridgeUnavailable
		if !errors.As(err, &bu) || !strings.Contains(bu.Msg, "401") {
			t.Fatalf("401 empty err = %T (%v) want *BridgeUnavailable mentioning 401", err, err)
		}
	})

	t.Run("empty 500 returns BridgeUnavailable with status code", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()
		setupSendEnv(t, srv.URL, "tok")

		_, err := sendFunc("/request", []byte(`{}`), 2*time.Second)
		var bu *BridgeUnavailable
		if !errors.As(err, &bu) || !strings.Contains(bu.Msg, "500") {
			t.Fatalf("500 empty err = %T (%v) want *BridgeUnavailable mentioning 500", err, err)
		}
	})

	t.Run("HTML 500 returns BridgeUnavailable with status code", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `<html><body>500 Internal Server Error</body></html>`)
		}))
		defer srv.Close()
		setupSendEnv(t, srv.URL, "tok")

		_, err := sendFunc("/request", []byte(`{}`), 2*time.Second)
		var bu *BridgeUnavailable
		if !errors.As(err, &bu) || !strings.Contains(bu.Msg, "500") {
			t.Fatalf("500 HTML err = %T (%v) want *BridgeUnavailable mentioning 500", err, err)
		}
	})

	t.Run("non-2xx JSON without non-empty error string returns BridgeUnavailable", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprint(w, `{"ok":true}`)
		}))
		defer srv.Close()
		setupSendEnv(t, srv.URL, "tok")

		_, err := sendFunc("/request", []byte(`{}`), 2*time.Second)
		var bu *BridgeUnavailable
		if !errors.As(err, &bu) || !strings.Contains(bu.Msg, "502") {
			t.Fatalf("502 JSON without error err = %T (%v) want *BridgeUnavailable mentioning 502", err, err)
		}
	})

	t.Run("connection failure returns BridgeUnavailable", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		url := srv.URL
		srv.Close()
		setupSendEnv(t, url, "tok")

		_, err := sendFunc("/request", []byte(`{}`), 2*time.Second)
		var bu *BridgeUnavailable
		if !errors.As(err, &bu) {
			t.Fatalf("connection failure err = %T (%v) want *BridgeUnavailable", err, err)
		}
	})
}

func TestTabClosePropagatesBridgeErrors(t *testing.T) {
	tab := &Tab{ID: 42, Owner: "test-owner"}

	t.Run("ok response returns nil and sends owner-scoped close_tab", func(t *testing.T) {
		sent := captureSend(t, func(path string, env map[string]any, timeout time.Duration) (map[string]any, error) {
			return scopedOK(map[string]any{"closed": 42}), nil
		})
		if err := tab.Close(); err != nil {
			t.Fatalf("Close ok: %v", err)
		}
		cmd := wireScopedCommand(t, (*sent)[0])
		if cmd["type"] != "close_tab" || cmd["tabId"] != float64(42) || cmd["agent"] != "test-owner" || cmd["requireOwner"] != true {
			t.Fatalf("close_tab cmd = %v", cmd)
		}
	})

	t.Run("unconfirmed close returns error", func(t *testing.T) {
		captureSend(t, func(path string, env map[string]any, timeout time.Duration) (map[string]any, error) {
			return scopedOK(map[string]any{"closed": 99}), nil
		})
		if err := tab.Close(); err == nil {
			t.Fatal("Close with wrong closed tabId: want error")
		}
	})

	t.Run("ownerless tab is refused", func(t *testing.T) {
		if err := (&Tab{ID: 42}).Close(); err == nil {
			t.Fatal("ownerless tab Close: want error")
		}
	})

	t.Run("bridge error payload is returned", func(t *testing.T) {
		captureSend(t, func(path string, env map[string]any, timeout time.Duration) (map[string]any, error) {
			return scopedErr("tab not owned"), nil
		})
		err := tab.Close()
		if err == nil || !strings.Contains(err.Error(), "tab not owned") {
			t.Fatalf("Close bridge error = %v want tab not owned", err)
		}
	})

	t.Run("no such tab maps to TabClosed", func(t *testing.T) {
		captureSend(t, func(path string, env map[string]any, timeout time.Duration) (map[string]any, error) {
			return scopedErr("no such tab: 42"), nil
		})
		err := tab.Close()
		var tc *TabClosed
		if !errors.As(err, &tc) {
			t.Fatalf("Close no such tab err = %T (%v) want *TabClosed", err, err)
		}
	})

	t.Run("timeout maps to BridgeUnavailable", func(t *testing.T) {
		captureSend(t, func(path string, env map[string]any, timeout time.Duration) (map[string]any, error) {
			return scopedErr(timeoutText), nil
		})
		err := tab.Close()
		var bu *BridgeUnavailable
		if !errors.As(err, &bu) {
			t.Fatalf("Close timeout err = %T (%v) want *BridgeUnavailable", err, err)
		}
	})
}

func TestClaimValidationAndAgentStamp(t *testing.T) {
	t.Run("valid integral float64 tabId and windowId", func(t *testing.T) {
		sent := captureSend(t, func(path string, env map[string]any, timeout time.Duration) (map[string]any, error) {
			outer := env["cmd"].(map[string]any)
			inner := outer["command"].(map[string]any)
			if inner["type"] == "ensure_window" {
				return scopedOK(map[string]any{"windowId": float64(5)}), nil
			}
			return scopedOK(map[string]any{
				"tabId":         float64(77),
				"windowId":      float64(5),
				"ours":          true,
				"ownerVerified": true,
			}), nil
		})
		tab, err := Claim("https://example.com", true)
		if err != nil {
			t.Fatalf("Claim: %v", err)
		}
		if tab.ID != 77 || tab.WindowID == nil || *tab.WindowID != 5 || !lease.ValidOwner(tab.Owner) {
			t.Fatalf("Claim tab = %+v", tab)
		}
		if len(*sent) != 2 {
			t.Fatalf("Claim sent %d calls want 2 (ensure_window + claim)", len(*sent))
		}
		cmd := wireScopedCommand(t, (*sent)[1])
		if cmd["type"] != "claim" || cmd["url"] != "https://example.com" || cmd["active"] != true || cmd["agent"] != tab.Owner {
			t.Fatalf("claim cmd = %v", cmd)
		}
	})

	for _, bad := range []struct {
		name  string
		tabID any
	}{
		{"fractional float64", 12.5},
		{"NaN", math.NaN()},
		{"+Inf", math.Inf(1)},
		{"-Inf", math.Inf(-1)},
		{"string", "77"},
		{"nil", nil},
	} {
		t.Run("rejects "+bad.name, func(t *testing.T) {
			captureSend(t, func(path string, env map[string]any, timeout time.Duration) (map[string]any, error) {
				return scopedOK(map[string]any{
					"tabId":         bad.tabID,
					"windowId":      5,
					"ours":          true,
					"ownerVerified": true,
				}), nil
			})
			tab, err := ClaimFor("owner-1", "https://example.com", false, 5)
			if err == nil || tab != nil {
				t.Fatalf("ClaimFor(%s) = (%+v, %v) want error", bad.name, tab, err)
			}
		})
	}

	t.Run("rejects non-map result", func(t *testing.T) {
		captureSend(t, func(path string, env map[string]any, timeout time.Duration) (map[string]any, error) {
			return map[string]any{"ok": true, "scopedProtocol": lease.ScopedProtocol, "result": "not-a-map"}, nil
		})
		if _, err := ClaimFor("owner-1", "https://example.com", false, 5); err == nil {
			t.Fatal("ClaimFor non-map result: want error")
		}
	})
}

func TestTabMethods(t *testing.T) {
	t.Run("JS returns value and handles errors", func(t *testing.T) {
		sent := captureSend(t, func(path string, env map[string]any, timeout time.Duration) (map[string]any, error) {
			return scopedOK(map[string]any{"value": "hello"}), nil
		})
		tab := &Tab{ID: 11, Owner: "test-owner"}
		v, err := tab.JS("document.title")
		if err != nil || v != "hello" {
			t.Fatalf("JS = (%v, %v) want (hello, nil)", v, err)
		}
		cmd := wireScopedCommand(t, (*sent)[0])
		if cmd["type"] != "eval" || cmd["tabId"] != float64(11) || cmd["expression"] != "document.title" || cmd["agent"] != "test-owner" {
			t.Fatalf("JS cmd = %v", cmd)
		}

		captureSend(t, func(path string, env map[string]any, timeout time.Duration) (map[string]any, error) {
			return scopedErr("no such tab: 11"), nil
		})
		_, err = tab.JS("1")
		var tc *TabClosed
		if !errors.As(err, &tc) {
			t.Fatalf("JS closed err = %T (%v) want *TabClosed", err, err)
		}
	})

	t.Run("Reload sends tab_go with extended timeout and verifies tabId", func(t *testing.T) {
		var gotTimeout time.Duration
		sent := captureSend(t, func(path string, env map[string]any, timeout time.Duration) (map[string]any, error) {
			gotTimeout = timeout
			return scopedOK(map[string]any{"tabId": 12, "loaded": true}), nil
		})
		tab := &Tab{ID: 12, Owner: "test-owner"}
		res, err := tab.Reload(15)
		if err != nil {
			t.Fatalf("Reload: %v", err)
		}
		if m, ok := res.(map[string]any); !ok || m["loaded"] != true {
			t.Fatalf("Reload res = %v", res)
		}
		wantTimeout := TabWait + 15*time.Second + 10*time.Second
		if gotTimeout != wantTimeout {
			t.Fatalf("Reload timeout = %v want %v", gotTimeout, wantTimeout)
		}
		cmd := wireScopedCommand(t, (*sent)[0])
		if cmd["type"] != "tab_go" || cmd["action"] != "reload" || cmd["wait"] != float64(15) || cmd["agent"] != "test-owner" {
			t.Fatalf("Reload cmd = %v", cmd)
		}

		captureSend(t, func(path string, env map[string]any, timeout time.Duration) (map[string]any, error) {
			return scopedOK(map[string]any{"tabId": 999}), nil
		})
		if _, err := tab.Reload(5); err == nil {
			t.Fatal("Reload mismatched tabId: want error")
		}
	})

	t.Run("CDP defaults nil params and extracts result", func(t *testing.T) {
		sent := captureSend(t, func(path string, env map[string]any, timeout time.Duration) (map[string]any, error) {
			return scopedOK(map[string]any{"result": map[string]any{"ok": true}}), nil
		})
		tab := &Tab{ID: 13, Owner: "test-owner"}
		res, err := tab.CDP("Page.reload", nil)
		if err != nil {
			t.Fatalf("CDP: %v", err)
		}
		if m, ok := res.(map[string]any); !ok || m["ok"] != true {
			t.Fatalf("CDP res = %v", res)
		}
		cmd := wireScopedCommand(t, (*sent)[0])
		if cmd["type"] != "cdp" || cmd["method"] != "Page.reload" || cmd["agent"] != "test-owner" {
			t.Fatalf("CDP cmd = %v", cmd)
		}
		if params, ok := cmd["params"].(map[string]any); !ok || len(params) != 0 {
			t.Fatalf("CDP nil params = %#v want empty map", cmd["params"])
		}

		captureSend(t, func(path string, env map[string]any, timeout time.Duration) (map[string]any, error) {
			return scopedOK(map[string]any{}), nil
		})
		if res, err := tab.CDP("Input.insertText", map[string]any{"text": "hi"}); err != nil || res != nil {
			t.Fatalf("CDP nil result = (%v, %v) want (nil, nil)", res, err)
		}
	})

	t.Run("Network is refused for scoped tabs", func(t *testing.T) {
		tab := &Tab{ID: 14, Owner: "test-owner"}
		if _, err := tab.Network("api.example.com", 10); err == nil {
			t.Fatal("Network on scoped tab: want refusal error")
		}
	})

	t.Run("Release sends owner-scoped release with and without windowId", func(t *testing.T) {
		sent := captureSend(t, func(path string, env map[string]any, timeout time.Duration) (map[string]any, error) {
			return scopedOK(map[string]any{}), nil
		})
		win := 99
		(&Tab{ID: 15}).Release() // ownerless: ignored
		(&Tab{ID: 15, Owner: "test-owner"}).Release()
		(&Tab{ID: 16, Owner: "test-owner", WindowID: &win}).Release()

		if len(*sent) != 2 {
			t.Fatalf("Release sent = %d want 2", len(*sent))
		}
		cmd0 := wireScopedCommand(t, (*sent)[0])
		if cmd0["type"] != "release" || cmd0["agent"] != "test-owner" {
			t.Fatalf("Release without window cmd = %v", cmd0)
		}
		if _, hasWin := cmd0["windowId"]; hasWin {
			t.Fatalf("Release without window unexpectedly set windowId: %v", cmd0)
		}
		cmd1 := wireScopedCommand(t, (*sent)[1])
		if cmd1["type"] != "release" || cmd1["agent"] != "test-owner" || cmd1["windowId"] != float64(99) {
			t.Fatalf("Release with window cmd = %v", cmd1)
		}
	})
}
func withTabdriverExecAndCwd(t *testing.T, exe, cwd string) {
	t.Helper()
	oldExe, oldCwd := osExecutable, osGetwd
	oldLook := lookPath
	t.Setenv("HANDCIUM_BIN", "")
	lookPath = func(string) (string, error) { return "", os.ErrNotExist }
	osExecutable = func() (string, error) { return exe, nil }
	osGetwd = func() (string, error) { return cwd, nil }
	t.Cleanup(func() {
		osExecutable = oldExe
		osGetwd = oldCwd
		lookPath = oldLook
	})
}

func TestDefaultTokenPathPriorityAndModuleCheck(t *testing.T) {
	t.Setenv("DIA_TOKEN_FILE", "")
	t.Setenv("HANDCIUM_TOKEN_FILE", "")
	t.Setenv("DIA_BRIDGE_TOKEN_PATH", "")

	t.Run("executable path wins over cwd token", func(t *testing.T) {
		exeRoot := realTempDir(t)
		exeTok := filepath.Join(exeRoot, ".bridge-token")
		if err := os.WriteFile(exeTok, []byte("exe-tok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		exePath := filepath.Join(exeRoot, "bin", "handcium")
		if err := os.MkdirAll(filepath.Dir(exePath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(exePath, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		cwdRoot := realTempDir(t)
		if err := os.WriteFile(filepath.Join(cwdRoot, "go.mod"), []byte("module github.com/jayptl-me/handcium\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cwdRoot, ".bridge-token"), []byte("cwd-tok\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		withTabdriverExecAndCwd(t, exePath, cwdRoot)
		if got := defaultTokenPath(); got != exeTok {
			t.Fatalf("defaultTokenPath() = %q, want %q", got, exeTok)
		}
	})

	t.Run("planted token in untrusted repo is ignored and falls back to exe dir", func(t *testing.T) {
		exeDir := realTempDir(t)
		exePath := filepath.Join(exeDir, "handcium")
		if err := os.WriteFile(exePath, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		untrusted := realTempDir(t)
		if err := os.WriteFile(filepath.Join(untrusted, "go.mod"), []byte("module example.com/evil\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(untrusted, ".bridge-token"), []byte("evil-tok\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		withTabdriverExecAndCwd(t, exePath, untrusted)
		want := filepath.Join(exeDir, ".bridge-token")
		if got := defaultTokenPath(); got != want {
			t.Fatalf("defaultTokenPath() = %q, want %q", got, want)
		}
	})

	t.Run("verified handcium checkout cwd fallback works during go run", func(t *testing.T) {
		goRunDir := realTempDir(t)
		exePath := filepath.Join(goRunDir, "handcium")
		if err := os.WriteFile(exePath, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		checkout := realTempDir(t)
		if err := os.WriteFile(filepath.Join(checkout, "go.mod"), []byte("module github.com/jayptl-me/handcium\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		tok := filepath.Join(checkout, ".bridge-token")
		if err := os.WriteFile(tok, []byte("dev-tok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		sub := filepath.Join(checkout, "handcium", "tabdriver")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}

		withTabdriverExecAndCwd(t, exePath, sub)
		if got := defaultTokenPath(); got != tok {
			t.Fatalf("defaultTokenPath() = %q, want %q", got, tok)
		}
	})

	t.Run("token above verified checkout root is not matched via cwd fallback", func(t *testing.T) {
		goRunDir := realTempDir(t)
		exePath := filepath.Join(goRunDir, "handcium")
		if err := os.WriteFile(exePath, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		parent := realTempDir(t)
		if err := os.WriteFile(filepath.Join(parent, ".bridge-token"), []byte("outer-tok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		checkout := filepath.Join(parent, "handcium")
		if err := os.MkdirAll(checkout, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(checkout, "go.mod"), []byte("module github.com/jayptl-me/handcium\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		withTabdriverExecAndCwd(t, exePath, checkout)
		want := filepath.Join(goRunDir, ".bridge-token")
		if got := defaultTokenPath(); got != want {
			t.Fatalf("defaultTokenPath() = %q, want %q", got, want)
		}
	})

	t.Run("symlinked executable locates token in target checkout", func(t *testing.T) {
		checkout := realTempDir(t)
		tok := filepath.Join(checkout, ".bridge-token")
		if err := os.WriteFile(tok, []byte("real-tok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		realExe := filepath.Join(checkout, "handcium")
		if err := os.WriteFile(realExe, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		linkDir := realTempDir(t)
		linkExe := filepath.Join(linkDir, "handcium")
		if err := os.Symlink(realExe, linkExe); err != nil {
			t.Fatal(err)
		}

		untrusted := realTempDir(t)
		if err := os.WriteFile(filepath.Join(untrusted, ".bridge-token"), []byte("planted\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		withTabdriverExecAndCwd(t, linkExe, untrusted)
		if got := defaultTokenPath(); got != tok {
			t.Fatalf("defaultTokenPath() = %q, want %q", got, tok)
		}
	})
}

func TestInitTokenPathIsHardenedDefault(t *testing.T) {
	t.Setenv("DIA_BRIDGE_TOKEN", "not-a-path")
	t.Setenv("DIA_TOKEN_FILE", "")
	t.Setenv("HANDCIUM_TOKEN_FILE", "")
	t.Setenv("DIA_BRIDGE_TOKEN_PATH", "")
	// The package init must wire the hardened resolver, never a cwd-first
	// WalkUp lookup that would accept a planted token in an untrusted repo.
	if got, want := TokenPath, defaultTokenPath(); got != want {
		t.Fatalf("init TokenPath = %q, want defaultTokenPath() %q", got, want)
	}
}

func TestTokenHonorsDIA_BRIDGE_TOKENValue(t *testing.T) {
	t.Setenv("DIA_BRIDGE_TOKEN", "  direct-token  ")
	old := TokenPath
	t.Cleanup(func() { TokenPath = old })
	TokenPath = filepath.Join(t.TempDir(), "missing-token-file")
	got, err := Token()
	if err != nil {
		t.Fatalf("Token() error = %v, want nil", err)
	}
	if got != "direct-token" {
		t.Fatalf("Token() = %q, want direct-token", got)
	}
}

func TestTabdriverRefusesRedirectsAndNeverLeaksToken(t *testing.T) {
	targetHit := false
	var leakedToken string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHit = true
		leakedToken = r.Header.Get("x-bridge-token")
		fmt.Fprint(w, `{"ok":true,"pollers":1}`)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/steal", http.StatusFound)
	}))
	defer redirector.Close()

	tokFile := filepath.Join(t.TempDir(), ".bridge-token")
	if err := os.WriteFile(tokFile, []byte("secret-tabdriver-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTokenPath := TokenPath
	TokenPath = tokFile
	defer func() { TokenPath = oldTokenPath }()

	t.Setenv("DIA_BRIDGE", redirector.URL)

	// POST /request via sendFunc must refuse 302 and never hit target.
	if _, err := sendFunc("/request", []byte(`{"cmd":{"type":"status"}}`), 2*time.Second); err == nil {
		t.Fatal("sendFunc must fail on HTTP 302 redirect")
	}
	if targetHit {
		t.Fatalf("sendFunc followed redirect to target (leaked token: %q)", leakedToken)
	}

	// GET /health via fetchHealth must also refuse 302 and never hit target.
	if got := fetchHealth(); got != NoAnswer {
		t.Fatalf("fetchHealth on 302 = %v, want NoAnswer", got)
	}
	if targetHit {
		t.Fatalf("fetchHealth followed redirect to target (leaked token: %q)", leakedToken)
	}
}

func TestHealthSendsTokenHeader(t *testing.T) {
	var gotToken string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get("x-bridge-token")
		fmt.Fprint(w, `{"ok":true,"pollers":1}`)
	}))
	defer server.Close()

	tokFile := filepath.Join(t.TempDir(), ".bridge-token")
	if err := os.WriteFile(tokFile, []byte("health-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTokenPath := TokenPath
	TokenPath = tokFile
	defer func() { TokenPath = oldTokenPath }()
	t.Setenv("DIA_BRIDGE", server.URL)

	h := fetchHealth()
	if HealthState(h) != "awake" {
		t.Fatalf("HealthState = %q, want awake", HealthState(h))
	}
	if gotToken != "health-secret" {
		t.Fatalf("x-bridge-token = %q, want health-secret", gotToken)
	}
}

// The read-old / write-new contract: a machine that exports only the new name
// must find its token, and the new name must win when both are set.
func TestDefaultTokenPathHonoursTheNewName(t *testing.T) {
	newPath := filepath.Join(t.TempDir(), "new-token")
	t.Setenv("DIA_TOKEN_FILE", "")
	t.Setenv("DIA_BRIDGE_TOKEN_PATH", "")
	t.Setenv("HANDCIUM_TOKEN_FILE", newPath)
	if got := defaultTokenPath(); got != newPath {
		t.Fatalf("HANDCIUM_TOKEN_FILE: got %q want %q", got, newPath)
	}
	t.Setenv("DIA_TOKEN_FILE", filepath.Join(t.TempDir(), "legacy-token"))
	if got := defaultTokenPath(); got != newPath {
		t.Fatalf("HANDCIUM_TOKEN_FILE must win over DIA_TOKEN_FILE: got %q want %q", got, newPath)
	}
}

// realTempDir is t.TempDir without links or short names. macOS and Windows hand
// out a second name for the same folder, and the code under test returns the real one.
func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// The harness and Handcium live in sister folders, and an editor starts the
// harness in the project it has open. The token must be found from there.
func TestTokenFoundBesideTheHandciumBinary(t *testing.T) {
	for _, k := range []string{"HANDCIUM_BRIDGE_TOKEN", "DIA_BRIDGE_TOKEN", "HANDCIUM_TOKEN_FILE",
		"DIA_TOKEN_FILE", "HANDCIUM_BRIDGE_TOKEN_PATH", "DIA_BRIDGE_TOKEN_PATH"} {
		t.Setenv(k, "")
	}
	write := func(path, body string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	// sisters lays out both projects and leaves the process in a third folder.
	sisters := func(t *testing.T) (handcium, bin string) {
		root := realTempDir(t)
		handcium = filepath.Join(root, "handcium")
		bin = filepath.Join(handcium, "bin", "handcium")
		write(bin, "x", 0o755)
		write(filepath.Join(handcium, "go.mod"), "module github.com/jayptl-me/handcium\n", 0o644)
		harness := filepath.Join(root, "handcium-harness", "bin", "handcium-harness")
		write(harness, "x", 0o755)
		withTabdriverExecAndCwd(t, harness, realTempDir(t))
		old := TokenPath
		TokenPath = defaultTokenPath()
		t.Cleanup(func() { TokenPath = old })
		return handcium, bin
	}

	t.Run("named by HANDCIUM_BIN", func(t *testing.T) {
		handcium, bin := sisters(t)
		tok := filepath.Join(handcium, ".bridge-token")
		write(tok, "sister\n", 0o600)
		t.Setenv("HANDCIUM_BIN", bin)
		if got := defaultTokenPath(); got != tok {
			t.Fatalf("defaultTokenPath() = %q, want %q", got, tok)
		}
	})

	t.Run("found on PATH", func(t *testing.T) {
		handcium, bin := sisters(t)
		tok := filepath.Join(handcium, ".bridge-token")
		write(tok, "sister\n", 0o600)
		lookPath = func(string) (string, error) { return bin, nil }
		if got := defaultTokenPath(); got != tok {
			t.Fatalf("defaultTokenPath() = %q, want %q", got, tok)
		}
	})

	t.Run("written after the harness started", func(t *testing.T) {
		handcium, bin := sisters(t)
		t.Setenv("HANDCIUM_BIN", bin)
		if _, err := Token(); err == nil {
			t.Fatal("Token() found a token before one was written")
		}
		write(filepath.Join(handcium, ".bridge-token"), "late\n", 0o600)
		if got, err := Token(); err != nil || got != "late" {
			t.Fatalf("Token() = %q, %v; want the late token", got, err)
		}
	})

	t.Run("a stray token above the program is not taken", func(t *testing.T) {
		for _, checkout := range []bool{true, false} {
			handcium, bin := sisters(t)
			if !checkout {
				if err := os.Remove(filepath.Join(handcium, "go.mod")); err != nil {
					t.Fatal(err)
				}
			}
			stray := filepath.Join(realTempDir(t), ".bridge-token")
			write(stray, "stray\n", 0o600)
			moved := filepath.Join(filepath.Dir(stray), "deep")
			if err := os.Rename(handcium, moved); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HANDCIUM_BIN", filepath.Join(moved, "bin", filepath.Base(bin)))
			if got := defaultTokenPath(); got == stray {
				t.Fatalf("checkout=%v: took the stray token %q", checkout, got)
			}
		}
	})

	t.Run("nothing found says where and what to do", func(t *testing.T) {
		sisters(t)
		_, err := Token()
		var missing *TokenMissing
		if !errors.As(err, &missing) || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Token() error = %v, want TokenMissing", err)
		}
		for _, want := range []string{TokenPath, "handcium bridge serve", "HANDCIUM_BIN"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q does not name %q", err, want)
			}
		}
	})
}
