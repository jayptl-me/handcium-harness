package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jayptl-me/handcium-harness/loop"
	"github.com/jayptl-me/handcium-harness/sites"
	"github.com/jayptl-me/handcium-harness/turn"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// fakeTab is the stubbed turn: sample/record answers by marker, no page.
type fakeTab struct{}

func (fakeTab) ID() int                      { return 9 }
func (fakeTab) Close() error                 { return nil }
func (fakeTab) Reload(context.Context) error { return nil }
func (fakeTab) CDP(context.Context, string, map[string]any) (any, error) {
	return nil, nil
}
func (fakeTab) Eval(_ context.Context, script string) (string, error) {
	switch {
	case strings.Contains(script, "RECORD"):
		return `{"ok":true,"status":"done","text":"old","messageId":"m1"}`, nil
	case strings.Contains(script, "SAMPLE"):
		return `{"composer":true,"title":"My Chat","url":"https://chatgpt.com/c/abc12345","assistants":0,"text":""}`, nil
	default:
		return `{}`, nil
	}
}

func stubServer(t *testing.T) (*Server, *syncBuffer) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HANDCIUM_STATE_PATH", filepath.Join(dir, "state.json"))
	t.Setenv("HANDCIUM_RECEIPTS_DIR", filepath.Join(dir, "receipts"))
	var buf syncBuffer
	srv := NewServer(&buf)
	srv.StatePath = filepath.Join(dir, "state.json")
	srv.Catalog = func(site string) []Model {
		switch site {
		case "claude":
			return []Model{{Slug: "sonnet-5-5", Label: "Sonnet 5.5", Description: "page default"}}
		case "gemini":
			return []Model{{Slug: "auto", Label: "Auto", Description: "adapts to your needs"}}
		case "mistral":
			return []Model{{Slug: "fast", Label: "Fast", Description: "get answers fast"}}
		}
		return []Model{
			{Slug: "auto", Label: "Auto", Description: "the page's own default"},
			{Slug: "gpt-x", Label: "GPT X", Description: "only if offered"},
		}
	}
	srv.DefaultModel = func(site string) string {
		switch site {
		case "claude":
			return "sonnet-5-5"
		case "mistral":
			return "fast"
		}
		return "auto"
	}
	site := &sites.Site{
		ID: "chatgpt", Home: "https://chatgpt.com/",
		ConvPattern: `/c/([0-9a-f-]{8,})`, Composer: "COMP",
		Sample: "SAMPLE", Type: "TYPE", Send: "SEND", Clear: "CLEAR",
		Record: "RECORD", StatesCompletion: true,
		DoneFunc: func(rec map[string]any) bool { return rec["status"] == "done" },
	}
	srv.OpenConv = func(_ context.Context, _ string, _ string, _ map[string]float64) (*turn.Conversation, bool, error) {
		return &turn.Conversation{Tab: fakeTab{}, Site: site}, false, nil
	}
	srv.LoopRun = func(_ context.Context, _ loop.Conv, _ string, opts loop.Options) (loop.Result, error) {
		if opts.Progress != nil {
			opts.Progress("Hello from stub")
		}
		return loop.Result{Outcome: "completed", Text: "Hello from stub", Steps: 1}, nil
	}
	return srv, &buf
}

type rpcMsg struct {
	ID     any            `json:"id"`
	Method string         `json:"method"`
	Result map[string]any `json:"result"`
	Error  map[string]any `json:"error"`
	Params map[string]any `json:"params"`
}

func decodeLines(t *testing.T, buf fmt.Stringer) []rpcMsg {
	t.Helper()
	out := []rpcMsg{}
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m rpcMsg
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("bad output line %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

func findID(msgs []rpcMsg, id float64) *rpcMsg {
	for i := range msgs {
		if f, ok := msgs[i].ID.(float64); ok && f == id {
			return &msgs[i]
		}
	}
	return nil
}

func TestInitializeV1AndV2(t *testing.T) {
	srv, buf := stubServer(t)
	srv.HandleLine(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}`)
	msgs := decodeLines(t, buf)
	m := findID(msgs, 1)
	if m == nil || m.Result == nil {
		t.Fatalf("no initialize reply: %+v", msgs)
	}
	if m.Result["protocolVersion"] != float64(1) {
		t.Fatalf("protocolVersion = %v", m.Result["protocolVersion"])
	}
	info, _ := m.Result["agentInfo"].(map[string]any)
	if info["name"] != "handcium" || info["title"] != "HANDCIUM" || info["version"] != "0.0.3" {
		t.Fatalf("agentInfo = %v", info)
	}
	if caps, _ := m.Result["agentCapabilities"].(map[string]any); caps["loadSession"] != false {
		t.Fatalf("loadSession must be false: %v", caps)
	}

	srv2, buf2 := stubServer(t)
	srv2.HandleLine(`{"jsonrpc":"2.0","id":9,"method":"initialize","params":{"protocolVersion":2,"clientCapabilities":{}}}`)
	m2 := findID(decodeLines(t, buf2), 9)
	if m2 == nil || m2.Result["protocolVersion"] != float64(2) {
		t.Fatalf("v2 reply = %+v", m2)
	}
	info2, _ := m2.Result["info"].(map[string]any)
	if info2["name"] != "handcium" || info2["title"] != "HANDCIUM" {
		t.Fatalf("v2 info = %v", info2)
	}
	if _, ok := m2.Result["capabilities"].(map[string]any)["session"]; !ok {
		t.Fatalf("v2 capabilities missing session: %v", m2.Result["capabilities"])
	}
}

func TestSessionNewServesCatalog(t *testing.T) {
	srv, buf := stubServer(t)
	srv.HandleLine(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}`)
	srv.HandleLine(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp/proj","mcpServers":[]}}`)
	msgs := decodeLines(t, buf)
	m := findID(msgs, 2)
	if m == nil || m.Result == nil {
		t.Fatalf("no session/new reply: %+v", msgs)
	}
	sessionID, _ := m.Result["sessionId"].(string)
	if !strings.HasPrefix(sessionID, "sess_") {
		t.Fatalf("sessionId = %q", sessionID)
	}
	options, _ := m.Result["configOptions"].([]any)
	if len(options) != 3 {
		t.Fatalf("configOptions = %v", m.Result["configOptions"])
	}
	var modelOpt, effortOpt map[string]any
	for _, o := range options {
		om := o.(map[string]any)
		switch om["category"] {
		case "model":
			modelOpt = om
		case "thought_level":
			effortOpt = om
		}
	}
	if modelOpt == nil || effortOpt == nil {
		t.Fatalf("options = %v", options)
	}
	if modelOpt["currentValue"] != "auto" {
		t.Fatalf("model currentValue = %v", modelOpt["currentValue"])
	}
	opts := modelOpt["options"].([]any)
	// One combined picker: chatgpt bare slugs, other sites prefixed.
	if len(opts) != 5 {
		t.Fatalf("model options = %v", opts)
	}
	if opts[1].(map[string]any)["value"] != "gpt-x" {
		t.Fatalf("second model = %v", opts[1])
	}
	byValue := map[string]map[string]any{}
	for _, o := range opts {
		om := o.(map[string]any)
		byValue[om["value"].(string)] = om
	}
	if byValue["claude:sonnet-5-5"] == nil || byValue["claude:sonnet-5-5"]["name"] != "Claude Sonnet 5.5" {
		t.Fatalf("claude picker row = %v", byValue["claude:sonnet-5-5"])
	}
	if byValue["gemini:auto"] == nil || byValue["gemini:auto"]["name"] != "Gemini Auto" {
		t.Fatalf("gemini picker row = %v", byValue["gemini:auto"])
	}
	if byValue["mistral:fast"] == nil || byValue["mistral:fast"]["name"] != "Mistral Fast" {
		t.Fatalf("mistral picker row = %v", byValue["mistral:fast"])
	}
	if byValue["auto"] == nil || byValue["auto"]["name"] != "Instant" {
		t.Fatalf("chatgpt default picker row = %v", byValue["auto"])
	}
	effOpts := effortOpt["options"].([]any)
	if len(effOpts) != 3 || effortOpt["currentValue"] != "standard" {
		t.Fatalf("effort = %v", effortOpt)
	}
	// The slash menu update follows the result.
	foundCmds := false
	for _, mm := range msgs {
		if mm.Method == "session/update" {
			if u, _ := mm.Params["update"].(map[string]any); u["sessionUpdate"] == "available_commands_update" {
				foundCmds = true
			}
		}
	}
	if !foundCmds {
		t.Fatal("available_commands_update missing")
	}
}

func TestSessionLoadAndUnknownMethodNotFound(t *testing.T) {
	srv, buf := stubServer(t)
	srv.HandleLine(`{"jsonrpc":"2.0","id":3,"method":"session/load","params":{"sessionId":"sess_x"}}`)
	srv.HandleLine(`{"jsonrpc":"2.0","id":4,"method":"nope/method","params":{}}`)
	msgs := decodeLines(t, buf)
	for _, id := range []float64{3, 4} {
		m := findID(msgs, id)
		if m == nil || m.Error == nil || m.Error["code"] != float64(-32601) {
			t.Fatalf("id %v reply = %+v, want -32601 (session/load is not advertised)", id, m)
		}
	}
}

func TestPromptWithStubbedTurn(t *testing.T) {
	srv, buf := stubServer(t)
	srv.HandleLine(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}`)
	srv.HandleLine(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp/proj"}}`)
	msgs := decodeLines(t, buf)
	m := findID(msgs, 2)
	sessionID := m.Result["sessionId"].(string)

	promptLine, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "session/prompt",
		"params": map[string]any{
			"sessionId": sessionID,
			"prompt":    []any{map[string]any{"type": "text", "text": "<user_request>hi there</user_request>"}},
		},
	})
	srv.HandleLine(string(promptLine))
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(buf.String(), `"stopReason":"end_turn"`) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	out := buf.String()
	if !strings.Contains(out, "Hello from stub") {
		t.Fatalf("streamed answer missing:\n%s", out)
	}
	if !strings.Contains(out, "session_info_update") || !strings.Contains(out, "My Chat") {
		t.Fatalf("chat announce missing:\n%s", out)
	}
	msgs = decodeLines(t, buf)
	done := findID(msgs, 5)
	if done == nil || done.Result == nil || done.Result["stopReason"] != "end_turn" {
		t.Fatalf("prompt finish = %+v", done)
	}
}

// bridge_unreadable must get its own honest branch carrying the turn's note:
// the generic branch dropped the remedy and finished as if nothing was known
// (insight de2f201a).
func TestPromptBridgeUnreadableKeepsTheRemedy(t *testing.T) {
	srv, buf := stubServer(t)
	srv.LoopRun = func(_ context.Context, _ loop.Conv, _ string, opts loop.Options) (loop.Result, error) {
		return loop.Result{Outcome: "bridge_unreadable", Note: turn.SquatterNote, Text: "partial answer"}, nil
	}
	srv.HandleLine(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}`)
	srv.HandleLine(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp/proj"}}`)
	msgs := decodeLines(t, buf)
	sessionID := findID(msgs, 2).Result["sessionId"].(string)

	promptLine, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "session/prompt",
		"params": map[string]any{
			"sessionId": sessionID,
			"prompt":    []any{map[string]any{"type": "text", "text": "<user_request>hi there</user_request>"}},
		},
	})
	srv.HandleLine(string(promptLine))
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(buf.String(), `"code":-32001`) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	out := buf.String()
	if !strings.Contains(out, "another process may be holding the port") {
		t.Fatalf("the turn's remedy note was dropped:\n%s", out)
	}
	if strings.Contains(out, "no answer read") {
		t.Fatalf("bridge_unreadable fell to the generic branch:\n%s", out)
	}
	msgs = decodeLines(t, buf)
	done := findID(msgs, 5)
	if done == nil || done.Error == nil || done.Error["code"] != float64(-32001) {
		t.Fatalf("prompt error response = %+v, want -32001", done)
	}
}

func TestSetConfigOptionValidation(t *testing.T) {
	srv, buf := stubServer(t)
	srv.HandleLine(`{"jsonrpc":"2.0","id":1,"method":"session/set_config_option","params":{"sessionId":"sess_nope","configId":"mode","value":"read"}}`)
	msgs := decodeLines(t, buf)
	m := findID(msgs, 1)
	if m == nil || m.Error == nil || m.Error["code"] != float64(-32001) {
		t.Fatalf("unknown session = %+v, want -32001", m)
	}
}

func modelCurrentValue(t *testing.T, m *rpcMsg) string {
	t.Helper()
	if m == nil || m.Result == nil {
		t.Fatalf("no result: %+v", m)
	}
	for _, o := range m.Result["configOptions"].([]any) {
		om := o.(map[string]any)
		if om["category"] == "model" {
			return om["currentValue"].(string)
		}
	}
	t.Fatalf("no model option in %+v", m.Result["configOptions"])
	return ""
}

func TestSetModelOptionCrossSiteAndLegacy(t *testing.T) {
	srv, buf := stubServer(t)
	srv.HandleLine(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}`)
	srv.HandleLine(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp/proj"}}`)
	sessID := findID(decodeLines(t, buf), 2).Result["sessionId"].(string)

	setModel := func(id float64, value string) *rpcMsg {
		line, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": id, "method": "session/set_config_option",
			"params": map[string]any{"sessionId": sessID, "configId": "model", "value": value},
		})
		srv.HandleLine(string(line))
		return findID(decodeLines(t, buf), id)
	}

	// A site-prefixed picker value binds the session to that site and
	// persists it for the next fresh process.
	m := setModel(3, "gemini:auto")
	if m.Error != nil {
		t.Fatalf("gemini:auto refused: %+v", m.Error)
	}
	if got := modelCurrentValue(t, m); got != "gemini:auto" {
		t.Fatalf("currentValue = %q want gemini:auto", got)
	}
	entry := entryOf(srv.loadState(), sessID)
	if entry == nil || entry["site"] != "gemini" || entry["model"] != "auto" {
		t.Fatalf("persisted entry = %v want site=gemini model=auto", entry)
	}

	// A bare slug only chatgpt offers rebinds a gemini-bound session
	// to chatgpt: picking across the combined list always lands.
	m = setModel(4, "gpt-x")
	if m == nil || m.Error != nil {
		t.Fatalf("bare gpt-x on gemini session refused: %+v", m)
	}
	if got := modelCurrentValue(t, m); got != "gpt-x" {
		t.Fatalf("bare gpt-x currentValue = %q want gpt-x", got)
	}
	if entry := entryOf(srv.loadState(), sessID); entry == nil || entry["site"] != "chatgpt" {
		t.Fatalf("entry after bare gpt-x = %v want site=chatgpt", entry)
	}
	// Bare claude slug binds claude the same way.
	m = setModel(5, "sonnet-5-5")
	if m == nil || m.Error != nil {
		t.Fatalf("bare sonnet-5-5 refused: %+v", m)
	}
	if got := modelCurrentValue(t, m); got != "claude:sonnet-5-5" {
		t.Fatalf("bare sonnet currentValue = %q want claude:sonnet-5-5", got)
	}
	// Unknown prefixed slug is refused.
	m = setModel(6, "claude:nope")
	if m == nil || m.Error == nil || m.Error["code"] != float64(-32602) {
		t.Fatalf("claude:nope = %+v want -32602", m)
	}

	// Bare auto on a claude-bound session binds chatgpt (the picker row
	// it came from) instead of erroring as an ambiguous slug.
	m = setModel(7, "auto")
	if m == nil || m.Error != nil {
		t.Fatalf("bare auto on claude session refused: %+v", m)
	}
	if got := modelCurrentValue(t, m); got != "auto" {
		t.Fatalf("bare auto currentValue = %q want auto", got)
	}
	if entry := entryOf(srv.loadState(), sessID); entry == nil || entry["site"] != "chatgpt" || entry["model"] != "auto" {
		t.Fatalf("entry after bare auto = %v want site=chatgpt model=auto", entry)
	}

	// Mode persists like effort: a fresh process (empty sess.Mode)
	// still reads Read only from the stored entry.
	modeLine, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 8, "method": "session/set_config_option",
		"params": map[string]any{"sessionId": sessID, "configId": "mode", "value": "read"},
	})
	srv.HandleLine(string(modeLine))
	if entry := entryOf(srv.loadState(), sessID); entry == nil || entry["mode"] != "read" {
		t.Fatalf("persisted mode entry = %v want mode=read", entry)
	}
	srv.mu.Lock()
	srv.sessions[sessID].Mode = ""
	srv.mu.Unlock()
	if got := srv.sessionMode(sessID); got != "read" {
		t.Fatalf("sessionMode after process reset = %q want read", got)
	}

	// Adopted resume in a fresh server over the same state file must
	// answer (it deadlocked on s.mu) and keep the stored mode.
	var bufB bytes.Buffer
	srvB := NewServer(&bufB)
	srvB.StatePath = srv.StatePath
	srvB.Catalog = srv.Catalog
	srvB.DefaultModel = srv.DefaultModel
	resumeLine, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 20, "method": "session/resume",
		"params": map[string]any{"sessionId": sessID, "cwd": "/tmp/proj"},
	})
	srvB.HandleLine(string(resumeLine))
	mB := findID(decodeLines(t, &bufB), 20)
	if mB == nil || mB.Error != nil {
		t.Fatalf("adopted resume reply = %+v", mB)
	}
	if got := srvB.sessionMode(sessID); got != "read" {
		t.Fatalf("adopted sessionMode = %q want read", got)
	}

	// Bare legacy value on a fresh (chatgpt) session still works.
	srv2, buf2 := stubServer(t)
	srv2.HandleLine(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}`)
	srv2.HandleLine(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp/proj"}}`)
	sess2 := findID(decodeLines(t, buf2), 2).Result["sessionId"].(string)
	line, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "session/set_config_option",
		"params": map[string]any{"sessionId": sess2, "configId": "model", "value": "gpt-x"},
	})
	srv2.HandleLine(string(line))
	m2 := findID(decodeLines(t, buf2), 3)
	if m2 == nil || m2.Error != nil {
		t.Fatalf("bare gpt-x refused: %+v", m2)
	}
	if got := modelCurrentValue(t, m2); got != "gpt-x" {
		t.Fatalf("bare currentValue = %q want gpt-x", got)
	}
}

func waitForPendingRequestID(t *testing.T, buf *syncBuffer) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		msgs := decodeLines(t, buf)
		for _, m := range msgs {
			if id, ok := m.ID.(string); ok && strings.HasPrefix(id, "req_") {
				return id
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for outbound req_ id; got %q", buf.String())
	return ""
}

func TestRequestReplyCorrelation(t *testing.T) {
	var buf syncBuffer
	srv := NewServer(&buf)

	type reqResult struct {
		val any
		ok  bool
	}
	done := make(chan reqResult, 1)
	go func() {
		v, ok := srv.Request("session/request_permission", map[string]any{"sessionId": "sess_1"}, 2.0)
		done <- reqResult{val: v, ok: ok}
	}()

	reqID := waitForPendingRequestID(t, &buf)
	replyLine, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"result": map[string]any{
			"outcome": map[string]any{"outcome": "selected", "optionId": "allow_once"},
		},
	})
	srv.HandleLine(string(replyLine))

	select {
	case got := <-done:
		if !got.ok {
			t.Fatalf("Request returned ok=false, want true")
		}
		m, _ := got.val.(map[string]any)
		outcome, _ := m["outcome"].(map[string]any)
		if outcome["outcome"] != "selected" || outcome["optionId"] != "allow_once" {
			t.Fatalf("Request result = %#v, want allow_once outcome", got.val)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("Request did not receive reply for quoted string ID")
	}
}

func TestRequestErrorTimeoutAndCancel(t *testing.T) {
	t.Run("client error payload", func(t *testing.T) {
		var buf syncBuffer
		srv := NewServer(&buf)

		type reqResult struct {
			val any
			ok  bool
		}
		done := make(chan reqResult, 1)
		go func() {
			v, ok := srv.Request("fs/read_text_file", map[string]any{"path": "/tmp/a"}, 2.0)
			done <- reqResult{val: v, ok: ok}
		}()

		reqID := waitForPendingRequestID(t, &buf)
		replyLine, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      reqID,
			"error":   map[string]any{"code": -32000, "message": "permission denied"},
		})
		srv.HandleLine(string(replyLine))

		select {
		case got := <-done:
			if !got.ok {
				t.Fatalf("Request on error payload returned ok=false, want true")
			}
			if got.val != nil {
				t.Fatalf("Request error payload result = %#v, want nil", got.val)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("Request did not receive client error reply")
		}
	})

	t.Run("timeout", func(t *testing.T) {
		var buf syncBuffer
		srv := NewServer(&buf)
		v, ok := srv.Request("fs/read_text_file", map[string]any{}, 0.03)
		if ok || v != nil {
			t.Fatalf("Request timeout = (%#v, %v), want (nil, false)", v, ok)
		}
	})

	t.Run("baseCtx cancellation", func(t *testing.T) {
		var buf syncBuffer
		srv := NewServer(&buf)
		ctx, cancel := context.WithCancel(context.Background())
		srv.mu.Lock()
		srv.ctx = ctx
		srv.mu.Unlock()

		type reqResult struct {
			val any
			ok  bool
		}
		done := make(chan reqResult, 1)
		go func() {
			v, ok := srv.Request("session/request_permission", map[string]any{}, 5.0)
			done <- reqResult{val: v, ok: ok}
		}()

		_ = waitForPendingRequestID(t, &buf)
		cancel()

		select {
		case got := <-done:
			if got.ok || got.val != nil {
				t.Fatalf("Request after cancel = (%#v, %v), want (nil, false)", got.val, got.ok)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("Request did not unblock on baseCtx cancellation")
		}
	})
}

func TestServeProcessesLinesUntilEOF(t *testing.T) {
	var buf syncBuffer
	srv := NewServer(&buf)
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"authenticate","params":{}}`,
	}, "\n") + "\n"

	if err := srv.Serve(context.Background(), strings.NewReader(input)); err != nil {
		t.Fatalf("Serve returned error: %v", err)
	}
	msgs := decodeLines(t, &buf)
	if findID(msgs, 1) == nil || findID(msgs, 2) == nil {
		t.Fatalf("expected replies for id 1 and 2, got %+v", msgs)
	}
}

func TestServeCancellationExitsLoopAndPropagatesBaseCtx(t *testing.T) {
	t.Run("pre-canceled context skips lines", func(t *testing.T) {
		var buf syncBuffer
		srv := NewServer(&buf)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		input := `{"jsonrpc":"2.0","id":1,"method":"authenticate","params":{}}` + "\n"
		if err := srv.Serve(ctx, strings.NewReader(input)); err != nil {
			t.Fatalf("Serve returned error: %v", err)
		}
		if got := decodeLines(t, &buf); len(got) != 0 {
			t.Fatalf("expected no processed lines when ctx is pre-canceled, got %+v", got)
		}
		select {
		case <-srv.baseCtx().Done():
		default:
			t.Fatal("baseCtx().Done() was not closed after Serve with canceled ctx")
		}
	})

	t.Run("cancel mid-stream stops before next line", func(t *testing.T) {
		var buf syncBuffer
		srv := NewServer(&buf)
		ctx, cancel := context.WithCancel(context.Background())
		srv.Catalog = func(string) []Model {
			cancel()
			return []Model{{Slug: "auto", Label: "Auto"}}
		}

		input := strings.Join([]string{
			`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/tmp/proj"}}`,
			`{"jsonrpc":"2.0","id":2,"method":"authenticate","params":{}}`,
		}, "\n") + "\n"

		if err := srv.Serve(ctx, strings.NewReader(input)); err != nil {
			t.Fatalf("Serve returned error: %v", err)
		}
		msgs := decodeLines(t, &buf)
		if findID(msgs, 1) == nil {
			t.Fatalf("expected first line (id 1) to be processed, got %+v", msgs)
		}
		if findID(msgs, 2) != nil {
			t.Fatalf("expected Serve to exit after ctx cancellation before line 2, got %+v", msgs)
		}
		select {
		case <-srv.baseCtx().Done():
		default:
			t.Fatal("baseCtx().Done() was not closed after Serve ctx cancellation")
		}
	})
}

func TestPromptConcurrentWithSetConfigOption(t *testing.T) {
	srv, buf := stubServer(t)
	srv.HandleLine(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}`)
	srv.HandleLine(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp/proj"}}`)
	sessID := findID(decodeLines(t, buf), 2).Result["sessionId"].(string)

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	srv.LoopRun = func(_ context.Context, _ loop.Conv, _ string, opts loop.Options) (loop.Result, error) {
		startOnce.Do(func() { close(started) })
		<-release
		// Exercise permission check (reads sessionMode) and site/effort/model reads concurrently.
		if opts.RequestPermission != nil {
			_ = opts.RequestPermission("call_1", "write file", "write", map[string]any{}, "write_file")
		}
		return loop.Result{Outcome: "completed", Text: "concurrent ok", Steps: 1}, nil
	}

	promptLine, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 10, "method": "session/prompt",
		"params": map[string]any{
			"sessionId": sessID,
			"prompt":    []any{map[string]any{"type": "text", "text": "hello"}},
		},
	})
	srv.HandleLine(string(promptLine))
	<-started

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			_ = srv.sessionMode(sessID)
			_ = srv.effortValue(sessID, nil)
			_ = srv.SessionSite(sessID, nil)
			srv.mu.Lock()
			sess := srv.sessions[sessID]
			srv.mu.Unlock()
			if sess != nil {
				_ = srv.currentModel(sess, "chatgpt")
				srv.notifyConfig(sessID, sess)
			}
		}
	}()
	go func() {
		defer wg.Done()
		modesSeq := []string{"read", "build"}
		effortsSeq := []string{"quick", "thorough", "standard"}
		modelsSeq := []string{"gpt-x", "claude:sonnet-5-5", "auto"}
		for i := 0; i < 15; i++ {
			for _, req := range []map[string]any{
				{"jsonrpc": "2.0", "id": 100 + i*3, "method": "session/set_config_option",
					"params": map[string]any{"sessionId": sessID, "configId": "mode", "value": modesSeq[i%len(modesSeq)]}},
				{"jsonrpc": "2.0", "id": 101 + i*3, "method": "session/set_config_option",
					"params": map[string]any{"sessionId": sessID, "configId": "effort", "value": effortsSeq[i%len(effortsSeq)]}},
				{"jsonrpc": "2.0", "id": 102 + i*3, "method": "session/set_config_option",
					"params": map[string]any{"sessionId": sessID, "configId": "model", "value": modelsSeq[i%len(modelsSeq)]}},
			} {
				line, _ := json.Marshal(req)
				srv.HandleLine(string(line))
			}
		}
	}()

	wg.Wait()
	close(release)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if m := findID(decodeLines(t, buf), 10); m != nil && m.Result != nil && m.Result["stopReason"] == "end_turn" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("prompt did not finish cleanly; output:\n%s", buf.String())
}

type recordingTab struct {
	fakeTab
	mu      sync.Mutex
	scripts []string
}

func (r *recordingTab) Eval(ctx context.Context, script string) (string, error) {
	r.mu.Lock()
	r.scripts = append(r.scripts, script)
	r.mu.Unlock()
	return r.fakeTab.Eval(ctx, script)
}

type stubTabDriver struct {
	attachTab turn.Tab
	attachErr error
	closedIDs []int
	closeErr  error
}

func (d *stubTabDriver) EnsureWindow(context.Context) (int, error) { return 1, nil }
func (d *stubTabDriver) Claim(context.Context, string, bool, int) (turn.Tab, int, error) {
	return fakeTab{}, 1, nil
}
func (d *stubTabDriver) ActivateTab(context.Context, int) error { return nil }
func (d *stubTabDriver) Attach(context.Context, int) (turn.Tab, error) {
	return d.attachTab, d.attachErr
}
func (d *stubTabDriver) CloseTab(_ context.Context, tabID int) error {
	d.closedIDs = append(d.closedIDs, tabID)
	return d.closeErr
}
func (d *stubTabDriver) TidyWindows(context.Context) error { return nil }

func TestCancelSession(t *testing.T) {
	srv, _ := stubServer(t)
	tab := &recordingTab{}
	canceled := false
	srv.mu.Lock()
	srv.cancels["sess_cancel"] = func() { canceled = true }
	srv.active["sess_cancel"] = &turn.Conversation{
		Tab:  tab,
		Site: &sites.Site{ID: "chatgpt", Stop: "STOP_PAGE_MARKER"},
	}
	srv.mu.Unlock()

	srv.HandleLine(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"sess_cancel"}}`)

	if !canceled {
		t.Fatal("expected cancelSession to invoke session cancel func")
	}
	tab.mu.Lock()
	scripts := append([]string(nil), tab.scripts...)
	tab.mu.Unlock()
	foundStop := false
	for _, sc := range scripts {
		if strings.Contains(sc, "STOP_PAGE_MARKER") {
			foundStop = true
			break
		}
	}
	if !foundStop {
		t.Fatalf("expected conv.Stop to evaluate Stop script, got %v", scripts)
	}
}

func TestApplyModeAndNotifyConfig(t *testing.T) {
	srv, buf := stubServer(t)
	srv.HandleLine(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/tmp/proj"}}`)
	sessID := findID(decodeLines(t, buf), 1).Result["sessionId"].(string)

	if srv.applyMode("sess_missing", "read") {
		t.Fatal("applyMode on unknown session should return false")
	}
	if srv.applyMode(sessID, "bogus") {
		t.Fatal("applyMode with invalid mode should return false")
	}
	if !srv.applyMode(sessID, "read") {
		t.Fatal("applyMode(sessID, read) should return true")
	}
	if got := srv.sessionMode(sessID); got != "read" {
		t.Fatalf("sessionMode = %q, want read", got)
	}
	if entry := entryOf(srv.loadState(), sessID); entry == nil || entry["mode"] != "read" {
		t.Fatalf("persisted mode entry = %v, want mode=read", entry)
	}

	srv.mu.Lock()
	sess := srv.sessions[sessID]
	sess.ModelTruth = "recorded_only"
	srv.mu.Unlock()
	srv.notifyConfig(sessID, sess)

	msgs := decodeLines(t, buf)
	foundUpdate := false
	for _, m := range msgs {
		if m.Method != "session/update" {
			continue
		}
		u, _ := m.Params["update"].(map[string]any)
		if u["sessionUpdate"] == "config_option_update" {
			foundUpdate = true
		}
	}
	if !foundUpdate {
		t.Fatalf("expected config_option_update notification, got %+v", msgs)
	}
}

func TestAttachTabAndCloseTabByID(t *testing.T) {
	ctx := context.Background()

	t.Run("no hooks or driver", func(t *testing.T) {
		srv := NewServer(&syncBuffer{})
		if tab, ok := srv.attachTab(ctx, 11, nil); ok || tab != nil {
			t.Fatalf("attachTab without driver = (%v, %v), want (nil, false)", tab, ok)
		}
		if err := srv.closeTabByID(ctx, 11, nil); err == nil || !strings.Contains(err.Error(), "no tab driver wired") {
			t.Fatalf("closeTabByID without driver = %v, want no tab driver wired", err)
		}
	})

	t.Run("driver fallback", func(t *testing.T) {
		drv := &stubTabDriver{attachTab: fakeTab{}}
		srv := NewServer(&syncBuffer{})
		srv.Driver = drv

		tab, ok := srv.attachTab(ctx, 12, drv)
		if !ok || tab == nil || tab.ID() != 9 {
			t.Fatalf("attachTab via driver = (%v, %v), want fakeTab", tab, ok)
		}
		drv.attachErr = errors.New("gone")
		if tab, ok := srv.attachTab(ctx, 12, drv); ok || tab != nil {
			t.Fatalf("attachTab on driver error = (%v, %v), want (nil, false)", tab, ok)
		}

		if err := srv.closeTabByID(ctx, 12, drv); err != nil {
			t.Fatalf("closeTabByID via driver = %v, want nil", err)
		}
		if len(drv.closedIDs) != 1 || drv.closedIDs[0] != 12 {
			t.Fatalf("driver closedIDs = %v, want [12]", drv.closedIDs)
		}
	})

	t.Run("explicit hooks override driver", func(t *testing.T) {
		srv := NewServer(&syncBuffer{})
		srv.AttachTab = func(_ context.Context, tabID int) (turn.Tab, bool) {
			return fakeTab{}, tabID == 42
		}
		srv.CloseTabByID = func(_ context.Context, tabID int) error {
			if tabID != 42 {
				return errors.New("unexpected tab")
			}
			return nil
		}
		if tab, ok := srv.attachTab(ctx, 42, nil); !ok || tab == nil {
			t.Fatalf("attachTab hook = (%v, %v), want (fakeTab, true)", tab, ok)
		}
		if err := srv.closeTabByID(ctx, 42, nil); err != nil {
			t.Fatalf("closeTabByID hook = %v, want nil", err)
		}
	})
}

func TestCloseSessionAndForgetSession(t *testing.T) {
	srv, buf := stubServer(t)

	// 1. No state recorded.
	out := srv.forgetSession("sess_none")
	if out["closed"] != false {
		t.Fatalf("forgetSession(none) = %v, want closed=false", out)
	}

	// 2. Unfinished turn receipt keeps tab open.
	srv.stateUpdate("sess_pending", map[string]any{"tabId": 55, "site": "chatgpt"}, nil)
	turn.ReceiptWrite(turn.Receipt{
		At:   float64(time.Now().UnixMilli()) / 1000.0,
		Site: "chatgpt",
		Sent: "in progress",
	}, "chatgpt", "sess_pending")
	out = srv.forgetSession("sess_pending")
	if out["closed"] != false || out["tab"] != 55 {
		t.Fatalf("forgetSession(pending receipt) = %v, want closed=false tab=55", out)
	}
	if entryOf(srv.loadState(), "sess_pending") == nil {
		t.Fatal("expected pending session state entry to be preserved")
	}
	turn.ReceiptClear("chatgpt", "sess_pending")

	// 3. Entry without tabId drops entry.
	srv.stateUpdate("sess_notab", map[string]any{"site": "chatgpt"}, nil)
	out = srv.forgetSession("sess_notab")
	if out["closed"] != false {
		t.Fatalf("forgetSession(no tab) = %v, want closed=false", out)
	}
	if entryOf(srv.loadState(), "sess_notab") != nil {
		t.Fatal("expected sess_notab entry to be dropped")
	}

	// 4. CloseTabByID error preserves state entry.
	srv.stateUpdate("sess_failclose", map[string]any{"tabId": 77, "chatId": "chat12345678"}, nil)
	srv.CloseTabByID = func(context.Context, int) error { return errors.New("bridge down") }
	out = srv.forgetSession("sess_failclose")
	if out["closed"] != false || out["tab"] != 77 {
		t.Fatalf("forgetSession(close error) = %v, want closed=false tab=77", out)
	}
	if entryOf(srv.loadState(), "sess_failclose") == nil {
		t.Fatal("expected sess_failclose entry to remain on close error")
	}

	// 5. Full closeSession cancels active turn, closes tab, drops state, and replies {}.
	srv.HandleLine(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/tmp/proj"}}`)
	sessID := findID(decodeLines(t, buf), 1).Result["sessionId"].(string)
	srv.stateUpdate(sessID, map[string]any{"tabId": 88, "chatId": "abcdef123456"}, nil)

	canceled := false
	srv.mu.Lock()
	srv.cancels[sessID] = func() { canceled = true }
	srv.mu.Unlock()

	closedTab := 0
	srv.CloseTabByID = func(_ context.Context, tabID int) error {
		closedTab = tabID
		return nil
	}

	closeLine, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 77, "method": "session/close",
		"params": map[string]any{"sessionId": sessID},
	})
	srv.HandleLine(string(closeLine))
	// A close that cancels a turn finishes beside the read loop; its reply is the sign.
	for end := time.Now().Add(3 * time.Second); findID(decodeLines(t, buf), 77) == nil && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
	}

	if !canceled {
		t.Fatal("expected closeSession to cancel active turn")
	}
	if closedTab != 88 {
		t.Fatalf("closedTab = %d, want 88", closedTab)
	}
	if entryOf(srv.loadState(), sessID) != nil {
		t.Fatal("expected closeSession to drop state entry")
	}
	srv.mu.Lock()
	_, stillSession := srv.sessions[sessID]
	_, stillCancel := srv.cancels[sessID]
	srv.mu.Unlock()
	if stillSession || stillCancel {
		t.Fatalf("session/cancel not cleaned up: sess=%v cancel=%v", stillSession, stillCancel)
	}
	if reply := findID(decodeLines(t, buf), 77); reply == nil || reply.Error != nil {
		t.Fatalf("closeSession reply = %+v, want empty result", reply)
	}
}

func TestSiteFor(t *testing.T) {
	srv := NewServer(&syncBuffer{})
	srv.StatePath = filepath.Join(t.TempDir(), "state.json")
	srv.mu.Lock()
	srv.sessions["s_claude"] = &Session{ID: "s_claude", Site: "claude"}
	srv.sessions["s_unknown"] = &Session{ID: "s_unknown", Site: "nonexistent"}
	srv.mu.Unlock()

	if site := srv.siteFor("s_claude"); site == nil || site.ID != "claude" {
		t.Fatalf("siteFor(s_claude) = %+v, want claude", site)
	}
	if site := srv.siteFor("s_unknown"); site == nil || site.ID == "" {
		t.Fatalf("siteFor(s_unknown) = %+v, want default fallback site", site)
	}

	custom := &sites.Site{ID: "custom"}
	srv.ResolveSite = func(name string) (*sites.Site, bool) {
		if name == "claude" {
			return custom, true
		}
		return nil, false
	}
	if site := srv.siteFor("s_claude"); site != custom {
		t.Fatalf("siteFor with ResolveSite hook = %+v, want custom", site)
	}
}

func TestStateFilePermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state-dir")
	statePath := filepath.Join(dir, "state.json")

	var buf bytes.Buffer
	srv := NewServer(&buf)
	srv.StatePath = statePath

	// Two mutations so state.json, state.json.bak, and state.json.lock are all created.
	srv.mutateState(func(st map[string]any) { st["v"] = 1 })
	srv.mutateState(func(st map[string]any) { st["v"] = 2 })

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat state dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("state dir perm = %o, want 0700", perm)
	}
	for _, p := range []string{statePath, statePath + ".bak", statePath + ".lock"} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("%s perm = %o, want 0600", p, perm)
		}
	}
}

type fakeDriverTab struct {
	id    int
	url   string
	title string
}

func (t *fakeDriverTab) ID() int                      { return t.id }
func (t *fakeDriverTab) Close() error                 { return nil }
func (t *fakeDriverTab) Reload(context.Context) error { return nil }
func (t *fakeDriverTab) CDP(context.Context, string, map[string]any) (any, error) {
	return nil, nil
}
func (t *fakeDriverTab) Eval(_ context.Context, _ string) (string, error) {
	url := t.url
	if url == "" {
		url = "https://claude.ai/chat/12345678"
	}
	title := t.title
	if title == "" {
		title = "Test Chat"
	}
	return `{"composer":true,"title":"` + title + `","url":"` + url + `","assistants":0,"text":""}`, nil
}

type fakeDriver struct {
	mu          sync.Mutex
	nextID      int
	claimedURLs []string
	attachFn    func(ctx context.Context, tabID int) (turn.Tab, error)
	claimFn     func(ctx context.Context, url string, active bool, windowID int) (turn.Tab, int, error)
}

func (d *fakeDriver) EnsureWindow(context.Context) (int, error) { return 1, nil }
func (d *fakeDriver) ActivateTab(context.Context, int) error    { return nil }
func (d *fakeDriver) CloseTab(context.Context, int) error       { return nil }
func (d *fakeDriver) TidyWindows(context.Context) error         { return nil }
func (d *fakeDriver) Attach(ctx context.Context, tabID int) (turn.Tab, error) {
	if d.attachFn != nil {
		return d.attachFn(ctx, tabID)
	}
	return &fakeDriverTab{id: tabID}, nil
}
func (d *fakeDriver) Claim(ctx context.Context, url string, active bool, windowID int) (turn.Tab, int, error) {
	d.mu.Lock()
	d.claimedURLs = append(d.claimedURLs, url)
	d.nextID++
	id := d.nextID
	d.mu.Unlock()
	if d.claimFn != nil {
		return d.claimFn(ctx, url, active, windowID)
	}
	return &fakeDriverTab{id: id, url: url}, windowID, nil
}

func TestConversationForRealResumesPersistedSite(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	t.Setenv("HANDCIUM_STATE_PATH", statePath)
	t.Setenv("HANDCIUM_RECEIPTS_DIR", filepath.Join(dir, "receipts"))

	// Seed persisted state with a non-ChatGPT site (claude).
	var buf1 bytes.Buffer
	s1 := NewServer(&buf1)
	s1.StatePath = statePath
	s1.stateUpdate("sess_claude", map[string]any{"site": "claude", "cwd": "/tmp/proj"}, nil)

	// Fresh Server simulates a resumed process where sess.Site is empty.
	var buf2 bytes.Buffer
	s2 := NewServer(&buf2)
	s2.StatePath = statePath
	drv := &fakeDriver{nextID: 100}
	s2.Driver = drv

	conv, lost, err := s2.conversationForReal(context.Background(), "sess_claude", "/tmp/proj")
	if err != nil {
		t.Fatalf("conversationForReal error: %v", err)
	}
	if lost {
		t.Fatalf("lost = true, want false")
	}
	if conv.Site == nil || conv.Site.ID != "claude" {
		t.Fatalf("conv.Site = %+v, want claude", conv.Site)
	}
	if len(drv.claimedURLs) != 1 || drv.claimedURLs[0] != sites.Claude.Home {
		t.Fatalf("claimedURLs = %v, want [%s]", drv.claimedURLs, sites.Claude.Home)
	}
}

// TestConversationForRealEarlyErrors covers the three refusals before any
// tab work: no session, no verifiable driver owner, and a failed open.
func TestConversationForRealEarlyErrors(t *testing.T) {
	t.Run("empty session id is refused before touching state", func(t *testing.T) {
		srv, _ := stubServer(t)
		srv.Driver = &fakeDriver{nextID: 5}

		conv, lost, err := srv.conversationForReal(context.Background(), "", "/tmp/work")
		if err == nil || !strings.Contains(err.Error(), "needs a session") || lost || conv != nil {
			t.Fatalf("got (%v, %v, %v), want the needs-a-session error", conv, lost, err)
		}
		if sessions := sessionsOf(srv.loadState()); len(sessions) != 0 {
			t.Fatalf("an empty session id touched state: %v", sessions)
		}
	})

	t.Run("no verifiable driver owner leaves the tab untouched", func(t *testing.T) {
		srv, _ := stubServer(t)
		// Neither a process driver nor an owner hook is wired, so the
		// saved tab cannot be proven to belong to this session.
		conv, lost, err := srv.conversationForReal(context.Background(), "sess_owner", "/tmp/work")
		if err == nil || !strings.Contains(err.Error(), "cannot verify") || lost || conv != nil {
			t.Fatalf("got (%v, %v, %v), want the cannot-verify error", conv, lost, err)
		}
		if _, hasTab := entryOf(srv.loadState(), "sess_owner")["tabId"]; hasTab {
			t.Fatalf("tabId written without a verified driver: %v", srv.loadState())
		}
	})

	t.Run("open failure is returned and no tab is recorded", func(t *testing.T) {
		srv, _ := stubServer(t)
		srv.Driver = &fakeDriver{claimFn: func(context.Context, string, bool, int) (turn.Tab, int, error) {
			return nil, 0, turn.ErrBridgeUnavailable
		}}

		conv, lost, err := srv.conversationForReal(context.Background(), "sess_open", "/tmp/work")
		if !errors.Is(err, turn.ErrBridgeUnavailable) || lost || conv != nil {
			t.Fatalf("got (%v, %v, %v), want (nil, false, ErrBridgeUnavailable)", conv, lost, err)
		}
		if _, hasTab := entryOf(srv.loadState(), "sess_open")["tabId"]; hasTab {
			t.Fatalf("tabId recorded after a failed open: %v", srv.loadState())
		}
	})
}

func TestConversationForRealConcurrentStateUpdatePreservesEntries(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	t.Setenv("HANDCIUM_STATE_PATH", statePath)
	t.Setenv("HANDCIUM_RECEIPTS_DIR", filepath.Join(dir, "receipts"))

	var buf bytes.Buffer
	srv := NewServer(&buf)
	srv.StatePath = statePath

	// Pause inside Claim so stateUpdate runs while conversationForReal is in-flight.
	claimStarted := make(chan struct{})
	releaseClaim := make(chan struct{})
	srv.Driver = &fakeDriver{
		claimFn: func(_ context.Context, url string, _ bool, windowID int) (turn.Tab, int, error) {
			close(claimStarted)
			<-releaseClaim
			return &fakeDriverTab{id: 42, url: url}, windowID, nil
		},
	}

	errCh := make(chan error, 1)
	go func() {
		_, _, err := srv.conversationForReal(context.Background(), "sess_a", "/tmp/a")
		errCh <- err
	}()

	<-claimStarted
	srv.stateUpdate("sess_b", map[string]any{"site": "claude", "model": "sonnet-5-5"}, nil)
	close(releaseClaim)

	if err := <-errCh; err != nil {
		t.Fatalf("conversationForReal error: %v", err)
	}

	state := srv.loadState()
	entryA := entryOf(state, "sess_a")
	entryB := entryOf(state, "sess_b")
	if entryA == nil {
		t.Fatalf("sess_a entry missing: %v", state)
	}
	if tabID, ok := intField(entryA, "tabId"); !ok || tabID != 42 {
		t.Fatalf("sess_a tabId = %v, want 42", entryA)
	}
	if entryB == nil || entryB["site"] != "claude" || entryB["model"] != "sonnet-5-5" {
		t.Fatalf("sess_b entry lost or overwritten: %v", entryB)
	}
	if _, hasHands := state["hands"]; hasHands {
		t.Fatalf("state[\"hands\"] must not be written: %v", state["hands"])
	}
}

func TestCurrentModelReadsStoredEntry(t *testing.T) {
	srv, _ := stubServer(t)
	srv.stateUpdate("sess_saved", map[string]any{"site": "chatgpt", "model": "gpt-x"}, nil)

	// Resumed session has empty sess.Model but persisted model in state.json.
	sess := &Session{ID: "sess_saved"}
	if got := srv.currentModel(sess, "chatgpt"); got != "gpt-x" {
		t.Fatalf("currentModel(resumed) = %q, want gpt-x", got)
	}

	// Unknown/removed model slug falls back to defaultModelFor(site).
	srv.stateUpdate("sess_removed", map[string]any{"site": "chatgpt", "model": "deleted-slug"}, nil)
	if got := srv.currentModel(&Session{ID: "sess_removed"}, "chatgpt"); got != "auto" {
		t.Fatalf("currentModel(removed) = %q, want auto", got)
	}

	// Nil session falls back to site default.
	if got := srv.currentModel(nil, "claude"); got != "sonnet-5-5" {
		t.Fatalf("currentModel(nil, claude) = %q, want sonnet-5-5", got)
	}
}

// Insight 92a7210a (first half): on a fresh-process resume, resumeSession
// must restore the preselected model the session carried in state.json, not
// silently reset to the site default. The old code set sess.Model =
// defaultModelFor(SessionSite(sessionID, nil)) on adoption, which ignored
// the persisted entry entirely, so the model truth dropped on every fresh
// process resume.
func TestResumeSessionRestoresPersistedModelAndSite(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	t.Setenv("HANDCIUM_STATE_PATH", statePath)
	t.Setenv("HANDCIUM_RECEIPTS_DIR", filepath.Join(dir, "receipts"))

	// Server A: create a session, pick a non-default model on a non-default
	// site, and let setModelOption persist both to state.json.
	var bufA bytes.Buffer
	srvA := NewServer(&bufA)
	srvA.StatePath = statePath
	srvA.Catalog = func(site string) []Model {
		switch site {
		case "claude":
			return []Model{{Slug: "sonnet-5-5", Label: "Sonnet 5.5", Description: "page default"}}
		}
		return []Model{
			{Slug: "auto", Label: "Auto", Description: "the page default"},
			{Slug: "gpt-x", Label: "GPT X", Description: "only if offered"},
		}
	}
	srvA.DefaultModel = func(site string) string {
		if site == "claude" {
			return "sonnet-5-5"
		}
		return "auto"
	}
	srvA.HandleLine(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}`)
	srvA.HandleLine(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp/proj"}}`)
	sessID := findID(decodeLines(t, &bufA), 2).Result["sessionId"].(string)

	// Pick claude:sonnet-5-5: a non-default site with its own default model.
	// Then pick gpt-x on chatgpt to prove the model (not just the site) is restored.
	setLine, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "session/set_config_option",
		"params": map[string]any{"sessionId": sessID, "configId": "model", "value": "gpt-x"},
	})
	srvA.HandleLine(string(setLine))
	if entry := entryOf(srvA.loadState(), sessID); entry == nil || entry["model"] != "gpt-x" {
		t.Fatalf("persisted entry = %v, want model=gpt-x", entry)
	}

	// Server B: a fresh process over the same state file. resumeSession
	// adopts the session. The in-memory sess.Model must be the persisted
	// gpt-x, not the chatgpt site default (auto).
	var bufB bytes.Buffer
	srvB := NewServer(&bufB)
	srvB.StatePath = statePath
	srvB.Catalog = srvA.Catalog
	srvB.DefaultModel = srvA.DefaultModel
	resumeLine, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 10, "method": "session/resume",
		"params": map[string]any{"sessionId": sessID, "cwd": "/tmp/proj"},
	})
	srvB.HandleLine(string(resumeLine))
	mB := findID(decodeLines(t, &bufB), 10)
	if mB == nil || mB.Error != nil {
		t.Fatalf("resume reply = %+v", mB)
	}

	// The adopted in-memory session must carry the persisted model.
	srvB.mu.Lock()
	adopted := srvB.sessions[sessID]
	srvB.mu.Unlock()
	if adopted == nil {
		t.Fatal("resume did not adopt the session")
	}
	if adopted.Model != "gpt-x" {
		t.Fatalf("adopted sess.Model = %q, want gpt-x (persisted), not the site default", adopted.Model)
	}

	// currentModel must also return the persisted model for the adopted session.
	if got := srvB.currentModel(adopted, "chatgpt"); got != "gpt-x" {
		t.Fatalf("currentModel(adopted) = %q, want gpt-x", got)
	}

	// Now prove the site is restored too: persist a claude-bound session and
	// resume it in yet another fresh process.
	srvA.stateUpdate("sess_claude", map[string]any{"site": "claude", "model": "sonnet-5-5"}, nil)
	var bufC bytes.Buffer
	srvC := NewServer(&bufC)
	srvC.StatePath = statePath
	srvC.Catalog = srvA.Catalog
	srvC.DefaultModel = srvA.DefaultModel
	resumeLine2, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 11, "method": "session/resume",
		"params": map[string]any{"sessionId": "sess_claude", "cwd": "/tmp/proj"},
	})
	srvC.HandleLine(string(resumeLine2))
	srvC.mu.Lock()
	adoptedC := srvC.sessions["sess_claude"]
	srvC.mu.Unlock()
	if adoptedC == nil {
		t.Fatal("resume did not adopt sess_claude")
	}
	if adoptedC.Site != "claude" {
		t.Fatalf("adopted sess.Site = %q, want claude (persisted)", adoptedC.Site)
	}
	if adoptedC.Model != "sonnet-5-5" {
		t.Fatalf("adopted sess.Model = %q, want sonnet-5-5 (persisted)", adoptedC.Model)
	}
	if got := srvC.SessionSite("sess_claude", nil); got != "claude" {
		t.Fatalf("SessionSite after resume = %q, want claude", got)
	}
}

type cancelOnFirstWrite struct {
	buf    *syncBuffer
	cancel context.CancelFunc
	once   sync.Once
}

func (w *cancelOnFirstWrite) Write(p []byte) (int, error) {
	n, err := w.buf.Write(p)
	w.once.Do(w.cancel)
	return n, err
}

func TestServePreCancelledContext(t *testing.T) {
	srv, buf := stubServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}` + "\n")
	if err := srv.Serve(ctx, in); err != nil {
		t.Fatalf("Serve returned error: %v", err)
	}
	if msgs := decodeLines(t, buf); len(msgs) != 0 {
		t.Fatalf("expected no handled lines on pre-cancelled context, got %+v", msgs)
	}
}

func TestServeCancelsAfterFirstLine(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HANDCIUM_STATE_PATH", filepath.Join(dir, "state.json"))
	t.Setenv("HANDCIUM_RECEIPTS_DIR", filepath.Join(dir, "receipts"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var buf syncBuffer
	srv := NewServer(&cancelOnFirstWrite{buf: &buf, cancel: cancel})
	srv.StatePath = filepath.Join(dir, "state.json")

	in := strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}` + "\n" +
			`{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}` + "\n",
	)
	if err := srv.Serve(ctx, in); err != nil {
		t.Fatalf("Serve returned error: %v", err)
	}
	msgs := decodeLines(t, &buf)
	if findID(msgs, 1) == nil {
		t.Fatalf("expected first line (id=1) to be handled, got %+v", msgs)
	}
	if findID(msgs, 2) != nil {
		t.Fatalf("expected second line (id=2) not to be handled after cancel, got %+v", msgs)
	}
}

type fakePool struct {
	tools  []loop.ExtraTool
	called []string
}

func (p *fakePool) Tools() []loop.ExtraTool   { return p.tools }
func (p *fakePool) Broken() map[string]string { return nil }
func (p *fakePool) Close()                    {}
func (p *fakePool) Call(name string, _ map[string]any) (string, error) {
	p.called = append(p.called, name)
	return "external-ran", nil
}

type scriptConv struct {
	replies []string
	bodies  []string
}

func (c *scriptConv) Ask(_ context.Context, text string, _ float64, _ func(string), _ func() bool) (turn.Result, error) {
	c.bodies = append(c.bodies, text)
	reply := ""
	if len(c.replies) > 0 {
		reply = c.replies[0]
		c.replies = c.replies[1:]
	}
	return turn.Result{Outcome: "completed", Text: reply, Source: "record", Seconds: 1}, nil
}

func TestReadOnlyModeRefusesExternalAndSideEffectingTools(t *testing.T) {
	srv, buf := stubServer(t)
	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "readme.txt"), []byte("hello readonly\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	pool := &fakePool{
		tools: []loop.ExtraTool{{Name: "ext_connector_write", Params: []string{"value"}}},
	}
	srv.NewPool = func([]any) PoolIface { return pool }

	conv := &scriptConv{replies: []string{
		`TOOL {"name": "read_file", "arguments": {"path": "readme.txt"}}`,
		`TOOL {"name": "ext_connector_write", "arguments": {"value": "x"}}`,
		`TOOL {"name": "write_file", "arguments": {"path": "should-not-exist.txt", "content": "x"}}`,
		`TOOL {"name": "ask_t3", "arguments": {"what": "do work"}}`,
		`TOOL {"name": "drop_related_folder", "arguments": {"path": "` + workdir + `"}}`,
		`TOOL {"name": "notify_phone", "arguments": {"text": "ping"}}`,
		"Finished inspecting.",
	}}
	srv.LoopRun = func(ctx context.Context, _ loop.Conv, task string, opts loop.Options) (loop.Result, error) {
		return loop.Run(ctx, conv, task, opts)
	}

	srv.HandleLine(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}`)
	newLine, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "session/new",
		"params": map[string]any{
			"cwd":        workdir,
			"mcpServers": []any{map[string]any{"name": "ext", "command": "fake"}},
		},
	})
	srv.HandleLine(string(newLine))
	sessID := findID(decodeLines(t, buf), 2).Result["sessionId"].(string)

	modeLine, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "session/set_config_option",
		"params": map[string]any{"sessionId": sessID, "configId": "mode", "value": "read"},
	})
	srv.HandleLine(string(modeLine))

	promptLine, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "session/prompt",
		"params": map[string]any{
			"sessionId": sessID,
			"prompt":    []any{map[string]any{"type": "text", "text": "inspect safely"}},
		},
	})
	srv.HandleLine(string(promptLine))

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(buf.String(), `"stopReason":"end_turn"`) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if len(pool.called) != 0 {
		t.Fatalf("external MCP tool executed in Read-only mode: %v", pool.called)
	}
	if _, err := os.Stat(filepath.Join(workdir, "should-not-exist.txt")); !os.IsNotExist(err) {
		t.Fatal("write_file created a file in Read-only mode")
	}
	if entries, _ := os.ReadDir(filepath.Join(workdir, "requests")); len(entries) != 0 {
		t.Fatalf("ask_t3 created requests in Read-only mode: %v", entries)
	}
	if len(conv.bodies) != 7 {
		t.Fatalf("expected 7 rounds (1 prompt + 6 tool results), got %d", len(conv.bodies))
	}
	// Round 1 result: read_file must succeed.
	if !strings.Contains(conv.bodies[1], "hello readonly") {
		t.Fatalf("read_file did not succeed in Read-only mode: %q", conv.bodies[1])
	}
	// Rounds 2-6 results: every external and side-effecting tool must be refused with Read only mode note.
	for i := 2; i <= 6; i++ {
		if !strings.Contains(conv.bodies[i], "Read only mode") {
			t.Fatalf("round %d was not refused with Read only mode: %q", i, conv.bodies[i])
		}
	}
	// Read-only mode must refuse before sending any session/request_permission prompt.
	for _, m := range decodeLines(t, buf) {
		if m.Method == "session/request_permission" {
			t.Fatalf("unexpected session/request_permission in Read-only mode: %+v", m)
		}
	}
}
func TestPromptWithNilPool(t *testing.T) {
	srv, buf := stubServer(t)
	newPoolCalled := false
	srv.NewPool = func(servers []any) PoolIface {
		newPoolCalled = true
		return nil
	}
	srv.HandleLine(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}`)
	srv.HandleLine(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp/proj","mcpServers":[{"name":"remote","url":"https://example.com/mcp"}]}}`)
	msgs := decodeLines(t, buf)
	m := findID(msgs, 2)
	if m == nil || m.Result == nil {
		t.Fatalf("no session/new reply: %+v", msgs)
	}
	sessionID := m.Result["sessionId"].(string)

	promptLine, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "session/prompt",
		"params": map[string]any{
			"sessionId": sessionID,
			"prompt":    []any{map[string]any{"type": "text", "text": "<user_request>hi with remote mcp</user_request>"}},
		},
	})
	srv.HandleLine(string(promptLine))
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(buf.String(), `"stopReason":"end_turn"`) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !newPoolCalled {
		t.Fatal("expected NewPool to be called for non-empty mcpServers")
	}
	done := findID(decodeLines(t, buf), 5)
	if done == nil || done.Result == nil || done.Result["stopReason"] != "end_turn" {
		t.Fatalf("prompt finish = %+v", done)
	}
}
