package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jayptl-me/handcium-harness/sites"
	"github.com/jayptl-me/handcium-harness/tabdriver"
	"github.com/jayptl-me/handcium-harness/turn"
)

func TestSiteForAndSiteByID(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	t.Setenv("HANDCIUM_STATE_PATH", statePath)

	var buf bytes.Buffer
	srv := NewServer(&buf)
	srv.StatePath = statePath
	srv.stateUpdate("sess_m", map[string]any{"site": "mistral"}, nil)

	// Falls back to sites.Get when ResolveSite is nil.
	if got := srv.siteFor("sess_m"); got == nil || got.ID != "mistral" {
		t.Fatalf("siteFor(sess_m) = %+v, want mistral", got)
	}

	// Honors ResolveSite when provided.
	custom := &sites.Site{ID: "custom-mistral", Home: "https://custom.example/"}
	srv.ResolveSite = func(name string) (*sites.Site, bool) {
		if name == "mistral" {
			return custom, true
		}
		return nil, false
	}
	if got := srv.siteFor("sess_m"); got != custom {
		t.Fatalf("siteFor with ResolveSite = %+v, want custom", got)
	}

	// Falls back to sites.Get when ResolveSite returns false, and chatgpt for unknown site.
	if got := srv.siteByID("gemini"); got == nil || got.ID != "gemini" {
		t.Fatalf("siteByID(gemini) = %+v, want gemini", got)
	}
	if got := srv.siteByID("nonexistent"); got == nil || got.ID != "chatgpt" {
		t.Fatalf("siteByID(nonexistent) = %+v, want chatgpt fallback", got)
	}
}

func TestConversationForRealAttachErrTabClosedAndPruning(t *testing.T) {
	t.Run("attaches to existing tabId", func(t *testing.T) {
		dir := t.TempDir()
		statePath := filepath.Join(dir, "state.json")
		t.Setenv("HANDCIUM_STATE_PATH", statePath)
		t.Setenv("HANDCIUM_RECEIPTS_DIR", filepath.Join(dir, "receipts"))

		var buf bytes.Buffer
		srv := NewServer(&buf)
		srv.StatePath = statePath
		srv.stateUpdate("sess_attach", map[string]any{"site": "claude", "tabId": 77, "effort": "quick"}, nil)

		attachedID := 0
		srv.Driver = &fakeDriver{
			attachFn: func(_ context.Context, tabID int) (turn.Tab, error) {
				attachedID = tabID
				return &fakeDriverTab{id: tabID, url: "https://claude.ai/chat/11111111"}, nil
			},
		}

		conv, lost, err := srv.conversationForReal(context.Background(), "sess_attach", "/tmp/work")
		if err != nil {
			t.Fatalf("conversationForReal error: %v", err)
		}
		if lost {
			t.Fatalf("lost = true, want false")
		}
		if attachedID != 77 || conv.TabID() != 77 || conv.Site.ID != "claude" {
			t.Fatalf("attachedID=%d tabID=%d site=%v", attachedID, conv.TabID(), conv.Site)
		}
		if conv.Patience["settle_hard_s"] != 20.0 {
			t.Fatalf("Patience = %v, want quick settle_hard_s=20", conv.Patience)
		}
	})

	t.Run("ErrTabClosed replaces tab and clears spoke", func(t *testing.T) {
		dir := t.TempDir()
		statePath := filepath.Join(dir, "state.json")
		t.Setenv("HANDCIUM_STATE_PATH", statePath)
		t.Setenv("HANDCIUM_RECEIPTS_DIR", filepath.Join(dir, "receipts"))

		var buf bytes.Buffer
		srv := NewServer(&buf)
		srv.StatePath = statePath
		srv.stateUpdate("sess_closed", map[string]any{"site": "claude", "tabId": 55, "spoke": true}, nil)

		srv.Driver = &fakeDriver{
			nextID: 88,
			attachFn: func(_ context.Context, _ int) (turn.Tab, error) {
				return nil, fmt.Errorf("gone: %w", turn.ErrTabClosed)
			},
		}

		conv, lost, err := srv.conversationForReal(context.Background(), "sess_closed", "/tmp/work")
		if err != nil {
			t.Fatalf("conversationForReal error: %v", err)
		}
		if !lost {
			t.Fatalf("lost = false, want true")
		}
		if conv.TabID() != 89 {
			t.Fatalf("new tabId = %d, want 89", conv.TabID())
		}
		entry := entryOf(srv.loadState(), "sess_closed")
		if tabID, ok := intField(entry, "tabId"); !ok || tabID != 89 {
			t.Fatalf("persisted tabId = %v, want 89", entry)
		}
		if _, hasSpoke := entry["spoke"]; hasSpoke {
			t.Fatalf("spoke should be cleared after ErrTabClosed: %v", entry)
		}
	})

	t.Run("ErrTabClosed with replacement Open failure clears stale tabId and spoke", func(t *testing.T) {
		dir := t.TempDir()
		statePath := filepath.Join(dir, "state.json")
		t.Setenv("HANDCIUM_STATE_PATH", statePath)
		t.Setenv("HANDCIUM_RECEIPTS_DIR", filepath.Join(dir, "receipts"))

		var buf bytes.Buffer
		srv := NewServer(&buf)
		srv.StatePath = statePath
		srv.stateUpdate("sess_double_fail", map[string]any{"site": "claude", "tabId": 66, "spoke": true}, nil)

		openErr := errors.New("browser crashed")
		srv.Driver = &fakeDriver{
			attachFn: func(_ context.Context, _ int) (turn.Tab, error) {
				return nil, turn.ErrTabClosed
			},
			claimFn: func(_ context.Context, _ string, _ bool, _ int) (turn.Tab, int, error) {
				return nil, 0, openErr
			},
		}

		conv, lost, err := srv.conversationForReal(context.Background(), "sess_double_fail", "/tmp/work")
		if !errors.Is(err, openErr) {
			t.Fatalf("err = %v, want %v", err, openErr)
		}
		if !lost || conv != nil {
			t.Fatalf("conv=%v lost=%v, want nil, true", conv, lost)
		}
		entry := entryOf(srv.loadState(), "sess_double_fail")
		if _, hasTab := entry["tabId"]; hasTab {
			t.Fatalf("stale tabId leaked into state: %v", entry)
		}
		if _, hasSpoke := entry["spoke"]; hasSpoke {
			t.Fatalf("stale spoke leaked into state: %v", entry)
		}
	})

	t.Run("non-ErrTabClosed attach error returns immediately", func(t *testing.T) {
		dir := t.TempDir()
		statePath := filepath.Join(dir, "state.json")
		t.Setenv("HANDCIUM_STATE_PATH", statePath)
		t.Setenv("HANDCIUM_RECEIPTS_DIR", filepath.Join(dir, "receipts"))

		var buf bytes.Buffer
		srv := NewServer(&buf)
		srv.StatePath = statePath
		srv.stateUpdate("sess_err", map[string]any{"tabId": 12}, nil)

		srv.Driver = &fakeDriver{
			attachFn: func(_ context.Context, _ int) (turn.Tab, error) {
				return nil, turn.ErrBridgeUnavailable
			},
		}

		conv, lost, err := srv.conversationForReal(context.Background(), "sess_err", "/tmp/work")
		if !errors.Is(err, turn.ErrBridgeUnavailable) || lost || conv != nil {
			t.Fatalf("got (%v, %v, %v), want (nil, false, ErrBridgeUnavailable)", conv, lost, err)
		}
	})

	t.Run("prunes oldest sessions above 20", func(t *testing.T) {
		dir := t.TempDir()
		statePath := filepath.Join(dir, "state.json")
		t.Setenv("HANDCIUM_STATE_PATH", statePath)
		t.Setenv("HANDCIUM_RECEIPTS_DIR", filepath.Join(dir, "receipts"))

		var buf bytes.Buffer
		srv := NewServer(&buf)
		srv.StatePath = statePath
		srv.Driver = &fakeDriver{nextID: 200}

		srv.mutateState(func(state map[string]any) {
			sessions := map[string]any{}
			for i := 0; i < 22; i++ {
				sessions[fmt.Sprintf("old_%02d", i)] = map[string]any{"touchedAt": float64(1000 + i)}
			}
			state["sessions"] = sessions
		})

		if _, _, err := srv.conversationForReal(context.Background(), "sess_newest", "/tmp/new"); err != nil {
			t.Fatalf("conversationForReal error: %v", err)
		}
		sessions := sessionsOf(srv.loadState())
		if len(sessions) != 20 {
			t.Fatalf("len(sessions) = %d, want 20", len(sessions))
		}
		if _, ok := sessions["sess_newest"]; !ok {
			t.Fatalf("sess_newest was pruned")
		}
		if _, ok := sessions["old_00"]; ok {
			t.Fatalf("oldest session old_00 should have been pruned")
		}
	})
}

type scriptTab struct {
	mu      sync.Mutex
	id      int
	closed  bool
	draft   string
	records []string
	lastRec string
	sendErr error
	sent    bool
}

func (t *scriptTab) ID() int                      { return t.id }
func (t *scriptTab) Close() error                 { t.mu.Lock(); t.closed = true; t.mu.Unlock(); return nil }
func (t *scriptTab) Reload(context.Context) error { return nil }
func (t *scriptTab) CDP(context.Context, string, map[string]any) (any, error) {
	return nil, nil
}
func (t *scriptTab) Eval(_ context.Context, script string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case strings.Contains(script, "RECORD"):
		if len(t.records) > 0 {
			t.lastRec = t.records[0]
			t.records = t.records[1:]
		}
		return t.lastRec, nil
	case strings.Contains(script, "SAMPLE"):
		url := "https://chatgpt.com/"
		if t.sent {
			url += "c/12345678" // the address appears with the first message
		}
		return `{"composer":true,"stop":true,"url":"` + url + `","title":"Chat","assistants":1,"fresh":true,"text":"answer"}`, nil
	case strings.Contains(script, "TYPE"):
		if t.sendErr != nil {
			return "", t.sendErr
		}
		draft := t.draft
		if draft == "" {
			draft = "Write a handover brief for a new chat"
		}
		return `{"ok":true,"draft":"` + draft + `"}`, nil
	case strings.Contains(script, "SEND"):
		if t.sendErr != nil {
			return "", t.sendErr
		}
		t.sent = true
		return `{"ok":true}`, nil
	default:
		return `{}`, nil
	}
}

func compactTestSite() *sites.Site {
	sampleS := 0.005
	settleS := 0.005
	settleHardS := 0.05
	return &sites.Site{
		ID: "chatgpt", Home: "https://chatgpt.com/",
		ConvPattern: `/c/([0-9a-f-]{8,})`, Composer: "COMP",
		Sample: "SAMPLE", Type: "TYPE", Send: "SEND", Clear: "CLEAR",
		Record: "RECORD", RecordKind: "rest", StatesCompletion: true,
		SampleS: &sampleS, SettleS: &settleS, SettleHardS: &settleHardS, FreezeS: &settleHardS,
		DoneFunc: func(rec map[string]any) bool { return rec["status"] == "done" },
	}
}

func TestCompactHelper(t *testing.T) {
	origAfter, origEvery := turn.RecordAfter, turn.RecordEvery
	origPollers := turn.BridgePollers
	one := 1
	turn.RecordAfter = 5 * time.Millisecond
	turn.RecordEvery = 5 * time.Millisecond
	turn.BridgePollers = func() *int { return &one }
	t.Cleanup(func() {
		turn.RecordAfter = origAfter
		turn.RecordEvery = origEvery
		turn.BridgePollers = origPollers
	})

	t.Run("success swaps tab updates state and closes old tab", func(t *testing.T) {
		srv, _ := stubServer(t)
		srv.stateUpdate("sess_c", map[string]any{"tabId": 10, "spoke": true, "protocol": "oldhash"}, nil)
		site := compactTestSite()

		oldTab := &scriptTab{
			id: 10,
			records: []string{
				`{"ok":true,"status":"done","text":"old","messageId":"m1"}`,
				`{"ok":true,"status":"done","text":"WHAT WE ARE DOING: testing","messageId":"m2"}`,
			},
		}
		freshTab := &scriptTab{
			id:    20,
			draft: "This chat continues an earlier thread.",
			records: []string{
				`{"ok":false,"why":"empty"}`,
				`{"ok":true,"status":"done","text":"ready","messageId":"m3"}`,
			},
		}
		srv.OpenConv = func(_ context.Context, _ string, _ string, _ map[string]float64) (*turn.Conversation, bool, error) {
			return &turn.Conversation{Tab: freshTab, Site: site, Session: "sess_c"}, false, nil
		}
		oldConv := &turn.Conversation{Tab: oldTab, Site: site, Session: "sess_c"}

		ok, brief, why := srv.compact(context.Background(), "sess_c", oldConv)
		if !ok || why != "" || brief != "WHAT WE ARE DOING: testing" {
			t.Fatalf("compact = (%v, %q, %q), want (true, brief, \"\")", ok, brief, why)
		}
		if !oldTab.closed {
			t.Fatalf("oldTab should be closed after successful compact")
		}
		entry := entryOf(srv.loadState(), "sess_c")
		if tabID, ok := intField(entry, "tabId"); !ok || tabID != 20 {
			t.Fatalf("tabId = %v, want 20", entry)
		}
		if spoke, _ := entry["spoke"].(bool); spoke {
			t.Fatalf("spoke = true, want false")
		}
		if _, hasProto := entry["protocol"]; hasProto {
			t.Fatalf("protocol should be cleared: %v", entry)
		}
	})

	t.Run("brief ask error leaves old tab open", func(t *testing.T) {
		srv, _ := stubServer(t)
		site := compactTestSite()
		oldTab := &scriptTab{
			id:      10,
			records: []string{`{"ok":true,"status":"done","text":"old","messageId":"m1"}`},
			sendErr: turn.ErrBridgeUnavailable,
		}
		oldConv := &turn.Conversation{Tab: oldTab, Site: site, Session: "sess_c2"}
		ok, _, why := srv.compact(context.Background(), "sess_c2", oldConv)
		if ok || !strings.Contains(why, "the brief did not arrive") {
			t.Fatalf("compact = (%v, %q), want brief error", ok, why)
		}
		if oldTab.closed {
			t.Fatalf("oldTab should remain open on failure")
		}
	})

	t.Run("open new chat error leaves old tab open", func(t *testing.T) {
		srv, _ := stubServer(t)
		site := compactTestSite()
		oldTab := &scriptTab{
			id: 10,
			records: []string{
				`{"ok":true,"status":"done","text":"old","messageId":"m1"}`,
				`{"ok":true,"status":"done","text":"brief text","messageId":"m2"}`,
			},
		}
		srv.OpenConv = func(_ context.Context, _ string, _ string, _ map[string]float64) (*turn.Conversation, bool, error) {
			return nil, false, errors.New("no window")
		}
		oldConv := &turn.Conversation{Tab: oldTab, Site: site, Session: "sess_c3"}
		ok, _, why := srv.compact(context.Background(), "sess_c3", oldConv)
		if ok || !strings.Contains(why, "the new chat did not accept the brief") {
			t.Fatalf("compact = (%v, %q), want open error", ok, why)
		}
		if oldTab.closed {
			t.Fatalf("oldTab should remain open on open failure")
		}
	})

	t.Run("ack error closes fresh tab and keeps old tab", func(t *testing.T) {
		srv, _ := stubServer(t)
		site := compactTestSite()
		oldTab := &scriptTab{
			id: 10,
			records: []string{
				`{"ok":true,"status":"done","text":"old","messageId":"m1"}`,
				`{"ok":true,"status":"done","text":"brief text","messageId":"m2"}`,
			},
		}
		freshTab := &scriptTab{
			id:      20,
			draft:   "This chat continues an earlier thread.",
			records: []string{`{"ok":false,"why":"empty"}`},
			sendErr: errors.New("ack failed"),
		}
		srv.OpenConv = func(_ context.Context, _ string, _ string, _ map[string]float64) (*turn.Conversation, bool, error) {
			return &turn.Conversation{Tab: freshTab, Site: site, Session: "sess_c4"}, false, nil
		}
		oldConv := &turn.Conversation{Tab: oldTab, Site: site, Session: "sess_c4"}
		ok, _, why := srv.compact(context.Background(), "sess_c4", oldConv)
		if ok || !strings.Contains(why, "ack failed") {
			t.Fatalf("compact = (%v, %q), want ack error", ok, why)
		}
		if !freshTab.closed {
			t.Fatalf("freshTab should be closed on ack failure")
		}
		if oldTab.closed {
			t.Fatalf("oldTab should remain open on ack failure")
		}
	})
	t.Run("open without the hook uses the conversation's own driver", func(t *testing.T) {
		srv, _ := stubServer(t)
		srv.OpenConv = nil
		site := compactTestSite()
		oldTab := &scriptTab{
			id: 10,
			records: []string{
				`{"ok":true,"status":"done","text":"old","messageId":"m1"}`,
				`{"ok":true,"status":"done","text":"WHAT WE ARE DOING: testing","messageId":"m2"}`,
			},
		}
		freshTab := &scriptTab{
			id:    31,
			draft: "This chat continues an earlier thread.",
			records: []string{
				`{"ok":false,"why":"empty"}`,
				`{"ok":true,"status":"done","text":"ready","messageId":"m3"}`,
			},
		}
		drv := &fakeDriver{
			claimFn: func(_ context.Context, _ string, _ bool, windowID int) (turn.Tab, int, error) {
				return freshTab, windowID, nil
			},
		}
		oldConv := &turn.Conversation{Tab: oldTab, Site: site, Session: "sess_c5", Driver: drv}

		ok, brief, why := srv.compact(context.Background(), "sess_c5", oldConv)
		if !ok || why != "" || brief != "WHAT WE ARE DOING: testing" {
			t.Fatalf("compact = (%v, %q, %q), want (true, brief, \"\")", ok, brief, why)
		}
		if !oldTab.closed {
			t.Fatalf("oldTab should be closed after a successful compact")
		}
		entry := entryOf(srv.loadState(), "sess_c5")
		if tabID, ok := intField(entry, "tabId"); !ok || tabID != 31 {
			t.Fatalf("tabId = %v, want 31", entry)
		}
	})

	t.Run("open without the hook still reports a failed open", func(t *testing.T) {
		srv, _ := stubServer(t)
		srv.OpenConv = nil
		site := compactTestSite()
		oldTab := &scriptTab{
			id: 10,
			records: []string{
				`{"ok":true,"status":"done","text":"old","messageId":"m1"}`,
				`{"ok":true,"status":"done","text":"brief text","messageId":"m2"}`,
			},
		}
		drv := &fakeDriver{
			claimFn: func(context.Context, string, bool, int) (turn.Tab, int, error) {
				return nil, 0, turn.ErrBridgeUnavailable
			},
		}
		oldConv := &turn.Conversation{Tab: oldTab, Site: site, Session: "sess_c7", Driver: drv}

		ok, _, why := srv.compact(context.Background(), "sess_c7", oldConv)
		if ok || !strings.Contains(why, "the new chat did not accept the brief") {
			t.Fatalf("compact = (%v, %q), want open error", ok, why)
		}
		if oldTab.closed {
			t.Fatalf("oldTab should remain open on open failure")
		}
	})

	t.Run("ack not completed closes fresh tab and keeps old tab", func(t *testing.T) {
		srv, _ := stubServer(t)
		site := compactTestSite()
		oldTab := &scriptTab{
			id: 10,
			records: []string{
				`{"ok":true,"status":"done","text":"old","messageId":"m1"}`,
				`{"ok":true,"status":"done","text":"brief text","messageId":"m2"}`,
			},
		}
		freshTab := &scriptTab{
			id:    20,
			draft: "This chat continues an earlier thread.",
			records: []string{
				`{"ok":false,"why":"empty"}`,
				`{"ok":true,"status":"running","text":"partial","messageId":"m3"}`,
			},
		}
		srv.OpenConv = func(_ context.Context, _ string, _ string, _ map[string]float64) (*turn.Conversation, bool, error) {
			return &turn.Conversation{Tab: freshTab, Site: site, Session: "sess_c6"}, false, nil
		}
		oldConv := &turn.Conversation{Tab: oldTab, Site: site, Session: "sess_c6"}

		ok, _, why := srv.compact(context.Background(), "sess_c6", oldConv)
		if ok || !strings.Contains(why, "the new chat did not accept the brief (stalled)") {
			t.Fatalf("compact = (%v, %q), want the unstated-outcome refusal", ok, why)
		}
		if !freshTab.closed {
			t.Fatalf("freshTab should be closed when the ack never completes")
		}
		if oldTab.closed {
			t.Fatalf("oldTab should remain open when the ack never completes")
		}
	})

	t.Run("brief that never completes is refused before any open", func(t *testing.T) {
		srv, _ := stubServer(t)
		site := compactTestSite()
		oldTab := &scriptTab{
			id: 10,
			records: []string{
				`{"ok":false,"why":"empty"}`,
				`{"ok":true,"status":"running","text":"partial","messageId":"m2"}`,
			},
		}
		opened := false
		srv.OpenConv = func(_ context.Context, _ string, _ string, _ map[string]float64) (*turn.Conversation, bool, error) {
			opened = true
			return nil, false, errors.New("no window")
		}
		oldConv := &turn.Conversation{Tab: oldTab, Site: site, Session: "sess_c8"}

		ok, brief, why := srv.compact(context.Background(), "sess_c8", oldConv)
		if ok || brief != "" || !strings.Contains(why, "the brief did not arrive (stalled)") {
			t.Fatalf("compact = (%v, %q, %q), want the unfinished-brief refusal", ok, brief, why)
		}
		if opened {
			t.Fatalf("compaction opened a new chat after a brief that never completed")
		}
		if oldTab.closed {
			t.Fatalf("oldTab should remain open when the brief never completes")
		}
	})
}

type customErr struct{ msg string }

func (e customErr) Error() string { return e.msg }

func TestZeroCoverageHelpers(t *testing.T) {
	t.Run("typeShort", func(t *testing.T) {
		if got := typeShort(&turn.TurnError{Msg: "boom"}); got != "TurnError" {
			t.Fatalf("typeShort(*TurnError) = %q, want TurnError", got)
		}
		if got := typeShort(customErr{msg: "x"}); got != "customErr" {
			t.Fatalf("typeShort(customErr) = %q, want customErr", got)
		}
		if got := typeShort(&customErr{msg: "x"}); got != "customErr" {
			t.Fatalf("typeShort(*customErr) = %q, want customErr", got)
		}
	})

	t.Run("plain", func(t *testing.T) {
		if got := plain(fmt.Errorf("wrap: %w", turn.ErrBridgeUnavailable)); !strings.Contains(got, "browser extension did not confirm") {
			t.Fatalf("plain(ErrBridgeUnavailable) = %q", got)
		}
		if got := plain(fmt.Errorf("wrap: %w", turn.ErrTabClosed)); !strings.Contains(got, "chat tab closed") {
			t.Fatalf("plain(ErrTabClosed) = %q", got)
		}
		if got := plain(errors.New("dial tcp: Connection refused")); !strings.Contains(got, "port 9777") {
			t.Fatalf("plain(Connection refused) = %q", got)
		}
		if got := plain(errors.New("urlopen error timed out")); !strings.Contains(got, "port 9777") {
			t.Fatalf("plain(urlopen error) = %q", got)
		}
		if got := plain(&turn.TurnError{Msg: "cooldown active"}); got != "cooldown active" {
			t.Fatalf("plain(*TurnError) = %q, want cooldown active", got)
		}
		if got := plain(customErr{msg: "weird"}); got != "customErr: weird" {
			t.Fatalf("plain(customErr) = %q, want customErr: weird", got)
		}
	})

	t.Run("statusLine", func(t *testing.T) {
		srv, _ := stubServer(t)
		got := srv.statusLine("sess_s")
		if got != "_(build mode · bridge not answering (the bridge is down) · no chat open yet)_" {
			t.Fatalf("statusLine default = %q", got)
		}
		srv.BridgeStatus = func() string { return "awake (1 poller)" }
		srv.mu.Lock()
		srv.active["sess_s"] = &turn.Conversation{}
		srv.mu.Unlock()
		srv.stateUpdate("sess_s", map[string]any{"mode": "read"}, nil)
		got = srv.statusLine("sess_s")
		if got != "_(read mode · bridge awake (1 poller) · a chat is open in this session)_" {
			t.Fatalf("statusLine active = %q", got)
		}
	})

	t.Run("notice", func(t *testing.T) {
		srv, buf := stubServer(t)
		srv.notice("sess_n", "Title 1", "", "info")
		srv.notice("sess_n", "Title 2", "Details here", "warning")
		msgs := decodeLines(t, buf)
		if len(msgs) != 2 {
			t.Fatalf("notice count = %d, want 2", len(msgs))
		}
		u1 := msgs[0].Params["update"].(map[string]any)
		if u1["sessionUpdate"] != "notice" || u1["title"] != "Title 1" || u1["severity"] != "info" {
			t.Fatalf("u1 = %v", u1)
		}
		if _, hasDesc := u1["description"]; hasDesc {
			t.Fatalf("u1 should not have description: %v", u1)
		}
		u2 := msgs[1].Params["update"].(map[string]any)
		if u2["description"] != "Details here" || u2["severity"] != "warning" {
			t.Fatalf("u2 = %v", u2)
		}
	})

	t.Run("recoveryNote", func(t *testing.T) {
		srv, _ := stubServer(t)
		if got := srv.recoveryNote("sess_r"); got != "" {
			t.Fatalf("recoveryNote nil = %q, want empty", got)
		}
		srv.StuckNote = func(id string) string { return " [recovered " + id + "]" }
		if got := srv.recoveryNote("sess_r"); got != "\n\n[recovered sess_r]" {
			t.Fatalf("recoveryNote = %q", got)
		}
	})

	t.Run("a missing key file is told in plain words", func(t *testing.T) {
		got := plain(fmt.Errorf("claim tab: %w", &tabdriver.TokenMissing{Path: "/x/.bridge-token", Err: os.ErrNotExist}))
		for _, want := range []string{"/x/.bridge-token", "handcium bridge serve", "HANDCIUM_BIN"} {
			if !strings.Contains(got, want) {
				t.Fatalf("plain = %q, want it to name %q", got, want)
			}
		}
		if strings.Contains(got, "PathError") || strings.Contains(got, "TokenMissing") {
			t.Fatalf("plain = %q leaks a type name", got)
		}
	})

	t.Run("modeRefusal", func(t *testing.T) {
		srv, _ := stubServer(t)
		if got := srv.modeRefusal("sess_m"); got != "" {
			t.Fatalf("modeRefusal build = %q, want empty", got)
		}
		srv.stateUpdate("sess_m", map[string]any{"mode": "read"}, nil)
		if got := srv.modeRefusal("sess_m"); !strings.Contains(got, "Read only mode") {
			t.Fatalf("modeRefusal read = %q", got)
		}
	})

	t.Run("setGoal and goalText", func(t *testing.T) {
		srv, _ := stubServer(t)
		srv.setGoal("sess_g", "  keep it simple  ")
		if got := srv.goalText("sess_g"); got != "keep it simple" {
			t.Fatalf("goalText = %q, want keep it simple", got)
		}
		entry := entryOf(srv.loadState(), "sess_g")
		if _, ok := entry["goalSetAt"]; !ok {
			t.Fatalf("goalSetAt missing: %v", entry)
		}
		srv.setGoal("sess_g", "   ")
		if got := srv.goalText("sess_g"); got != "" {
			t.Fatalf("goalText after clear = %q, want empty", got)
		}
		entry = entryOf(srv.loadState(), "sess_g")
		if _, ok := entry["goalSetAt"]; ok {
			t.Fatalf("goalSetAt should be deleted on clear: %v", entry)
		}
	})
}
