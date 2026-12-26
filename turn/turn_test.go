package turn

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jayptl-me/handcium-harness/sites"
)

type cdpCall struct {
	Method string
	Params map[string]any
}

// fakeTab serves queued sample/record replies by script marker. The test
// site's scripts are single markers ("SAMPLE", "RECORD", ...) so the
// dispatch never reads a real page's words.
type fakeTab struct {
	mu          sync.Mutex
	id          int
	samples     []string
	sampleErrs  []error
	records     []string
	recordErrs  []error
	lastS       string
	lastR       string
	types       []string
	typeErrs    []error
	sends       []string
	sendErrs    []error
	stops       []string
	stopErrs    []error
	cdpErrs     []error
	cdpCalls    []cdpCall
	reloadErrs  []error
	reloadCount int
	reloaded    bool
	closed      bool
	clearCount  int
	evalScripts []string
}

func (f *fakeTab) ID() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.id != 0 {
		return f.id
	}
	return 7
}

func (f *fakeTab) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

type claimProbe struct {
	Driver
	window, claimedWindow int
	claims, activations   int
	ensures               int
	ensureErr, claimErr   error
}

func (d *claimProbe) EnsureWindow(context.Context) (int, error) {
	d.ensures++
	return d.window, d.ensureErr
}

func (d *claimProbe) Claim(_ context.Context, _ string, _ bool, window int) (Tab, int, error) {
	d.claims++
	if window != d.window || window <= 0 {
		return nil, 0, errors.New("escaped managed window")
	}
	return &fakeTab{}, d.claimedWindow, d.claimErr
}

func (d *claimProbe) ActivateTab(context.Context, int) error {
	d.activations++
	return errors.New("activation unconfirmed")
}

func TestOpenNeverFallsBackToAnotherWindow(t *testing.T) {
	for _, tc := range []struct {
		name                string
		driver              *claimProbe
		claims, activations int
	}{
		{"old worker", &claimProbe{ensureErr: errors.New("no scoped capability")}, 0, 0},
		{"unconfirmed window", &claimProbe{}, 0, 0},
		{"ambiguous claim", &claimProbe{window: 9, claimedWindow: 9, claimErr: errors.New("answer lost")}, 1, 0},
		{"wrong window", &claimProbe{window: 9, claimedWindow: 8}, 1, 0},
		{"activation failed", &claimProbe{window: 9, claimedWindow: 9}, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conv, err := Open(context.Background(), tc.driver, testSite("", false, 0), "fixture", false)
			if conv != nil || err == nil || tc.driver.claims != tc.claims || tc.driver.activations != tc.activations {
				t.Fatalf("conv=%v err=%v claims=%d activations=%d", conv, err, tc.driver.claims, tc.driver.activations)
			}
		})
	}
}

// Per-agent lease (15 Dec 2026): Open asks its (owner-scoped) driver for
// exactly one leased window and claims into that window only - never a second
// ensure, never the shared/first window. The activation-failure stop proves
// the claim happened in the ensured window before any fallback could run.
func TestOpenLeasesExactlyOneWindowForTheClaim(t *testing.T) {
	d := &claimProbe{window: 9, claimedWindow: 9}
	conv, err := Open(context.Background(), d, testSite("", false, 0), "fixture", false)
	if conv != nil || err == nil {
		t.Fatalf("conv=%v err=%v, want the activation stop", conv, err)
	}
	if d.ensures != 1 || d.claims != 1 || d.activations != 1 {
		t.Fatalf("ensures=%d claims=%d activations=%d, want 1/1/1", d.ensures, d.claims, d.activations)
	}
}

// Insight 023161b6: Open holds one of a helper's two leased window slots from
// Claim onwards, so a tab left behind when ActivateTab or Boot fails costs that
// helper half its capacity, and the nil Conversation leaves callers nothing to
// close. Both stops must release the tab they claimed, and only that tab.
func TestOpenReleasesTheClaimedTabWhenActivationFails(t *testing.T) {
	claimed := &fakeTab{id: 31}
	bystander := &fakeTab{id: 32}
	drv := &fakeDriver{
		ensureWinID: 5,
		claimTabs:   []Tab{claimed, bystander},
		activateErr: errors.New("activation unconfirmed"),
	}
	conv, err := Open(context.Background(), drv, testSite("", false, 0), "s1", false)
	if conv != nil || err == nil {
		t.Fatalf("conv=%v err=%v, want the activation stop", conv, err)
	}
	if len(drv.activated) != 1 || drv.activated[0] != 31 {
		t.Fatalf("activated = %v, want [31]", drv.activated)
	}
	if !claimed.closed {
		t.Fatal("the claimed tab was not released after ActivateTab failed")
	}
	if bystander.closed {
		t.Fatal("Open released a tab it never claimed")
	}
	if left := drv.claimTabs; len(left) != 1 || left[0] != bystander {
		t.Fatalf("claim queue = %v, want the bystander still unclaimed", left)
	}
}

func TestOpenReleasesTheClaimedTabWhenBootFails(t *testing.T) {
	tab := &fakeTab{id: 41, sampleErrs: []error{ErrTabClosed}}
	drv := &fakeDriver{ensureWinID: 5, claimTabs: []Tab{tab}}
	conv, err := Open(context.Background(), drv, testSite("", false, 0), "s2", true)
	if conv != nil || !errors.Is(err, ErrTabClosed) {
		t.Fatalf("conv=%v err=%v, want ErrTabClosed", conv, err)
	}
	if !tab.closed {
		t.Fatal("the claimed tab was not released after Boot failed")
	}
}

func pop(q []string, last string) (string, string) {
	if len(q) == 0 {
		return last, last
	}
	return q[0], q[0]
}

func popErr(q *[]error) error {
	if len(*q) == 0 {
		return nil
	}
	err := (*q)[0]
	*q = (*q)[1:]
	return err
}

func (f *fakeTab) Eval(_ context.Context, script string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.evalScripts = append(f.evalScripts, script)
	switch {
	case strings.Contains(script, "SAMPLE"):
		if err := popErr(&f.sampleErrs); err != nil {
			return "", err
		}
		f.lastS, _ = pop(f.samples, f.lastS)
		if len(f.samples) > 0 {
			f.samples = f.samples[1:]
		}
		if f.lastS == "" {
			f.lastS = `{"composer":true,"url":"https://chatgpt.com/c/abc12345","assistants":1,"text":""}`
		}
		return f.lastS, nil
	case strings.Contains(script, "RECORD"):
		if err := popErr(&f.recordErrs); err != nil {
			return "", err
		}
		f.lastR, _ = pop(f.records, f.lastR)
		if len(f.records) > 0 {
			f.records = f.records[1:]
		}
		if f.lastR == "" {
			f.lastR = `{"ok":false,"why":"none"}`
		}
		return f.lastR, nil
	case strings.Contains(script, "TYPE"):
		if err := popErr(&f.typeErrs); err != nil {
			return "", err
		}
		if len(f.types) > 0 {
			v := f.types[0]
			f.types = f.types[1:]
			return v, nil
		}
		return `{"ok":true,"draft":"hello"}`, nil
	case strings.Contains(script, "SEND"):
		if err := popErr(&f.sendErrs); err != nil {
			return "", err
		}
		if len(f.sends) > 0 {
			v := f.sends[0]
			f.sends = f.sends[1:]
			return v, nil
		}
		return `{"ok":true}`, nil
	case strings.Contains(script, "STOP"):
		if err := popErr(&f.stopErrs); err != nil {
			return "", err
		}
		if len(f.stops) > 0 {
			v := f.stops[0]
			f.stops = f.stops[1:]
			return v, nil
		}
		return `{"ok":true}`, nil
	case strings.Contains(script, "CLEAR"):
		f.clearCount++
		return `{}`, nil
	default:
		return `{}`, nil
	}
}

func (f *fakeTab) CDP(_ context.Context, method string, params map[string]any) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cdpCalls = append(f.cdpCalls, cdpCall{Method: method, Params: params})
	if err := popErr(&f.cdpErrs); err != nil {
		return nil, err
	}
	return nil, nil
}

func (f *fakeTab) Reload(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reloadCount++
	if err := popErr(&f.reloadErrs); err != nil {
		return err
	}
	f.reloaded = true
	return nil
}

func testSite(record string, states bool, settleHard float64) *sites.Site {
	return &sites.Site{
		ID: "testsite", Home: "https://example.com/",
		ConvPattern: `/c/([0-9a-f-]{8,})`,
		Composer:    "COMP", Sample: "SAMPLE", Type: "TYPE", Send: "SEND",
		Stop: "STOP", Clear: "CLEAR", Record: record,
		StatesCompletion: states, SettleHardS: &settleHard,
		SampleS: f64p(0.01),
		DoneFunc: func(rec map[string]any) bool {
			return rec["status"] == "done"
		},
	}
}

func f64p(v float64) *float64 { return &v }

func fastCadence(t *testing.T) {
	t.Helper()
	oldA, oldE, oldSP := RecordAfter, RecordEvery, sendPollEvery
	oldCP, oldCE, oldWS := composerPollEvery, composerWakeExtend, wakeSettleS
	oldRW, oldRP, oldAA, oldBH := reloadWait, reloadPollEvery, asleepAfter, bridgeHealthEvery
	oldBP, oldBAN := BridgePollers, BridgeAsleepNote
	RecordAfter, RecordEvery = 10*time.Millisecond, 10*time.Millisecond
	sendPollEvery = 1 * time.Millisecond
	composerPollEvery = 5 * time.Millisecond
	composerWakeExtend = 50 * time.Millisecond
	wakeSettleS = 0
	reloadWait = 50 * time.Millisecond
	reloadPollEvery = 5 * time.Millisecond
	asleepAfter = 25 * time.Millisecond
	bridgeHealthEvery = 5 * time.Millisecond
	one := 1
	BridgePollers = func() *int { return &one }
	BridgeAsleepNote = func() string { return "" }
	t.Cleanup(func() {
		RecordAfter, RecordEvery, sendPollEvery = oldA, oldE, oldSP
		composerPollEvery, composerWakeExtend, wakeSettleS = oldCP, oldCE, oldWS
		reloadWait, reloadPollEvery, asleepAfter, bridgeHealthEvery = oldRW, oldRP, oldAA, oldBH
		BridgePollers, BridgeAsleepNote = oldBP, oldBAN
	})
}

func TestWaitRecordCompletes(t *testing.T) {
	fastCadence(t)
	tab := &fakeTab{
		samples: []string{`{"composer":true,"stop":true,"assistants":1,"url":"https://chatgpt.com/c/abc12345","text":"Answer"}`},
		records: []string{`{"ok":true,"status":"done","text":"Answer exact","messageId":"m2"}`},
	}
	conv := &Conversation{Tab: tab, Site: testSite("RECORD", true, 45)}
	res, err := conv.Wait(context.Background(), WaitOptions{
		Baseline: "", LimitS: 5,
		Base: Record{OK: true, Text: "old", MessageID: "m1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "completed" || res.Source != "record" || res.Text != "Answer exact" || !res.Done {
		t.Fatalf("got %+v, want completed/record exact done", res)
	}
	if res.MessageID != "m2" {
		t.Fatalf("messageId = %q", res.MessageID)
	}
}

func TestWaitNoRecordHardSettle(t *testing.T) {
	fastCadence(t)
	// No record script: page text after the hard settle, completion
	// unstated by design (the site's documented no-record path).
	tab := &fakeTab{
		samples: []string{`{"composer":true,"stop":true,"assistants":1,"url":"https://example.com/c/abc12345","text":"Page answer"}`},
	}
	conv := &Conversation{Tab: tab, Site: testSite("", false, 0.15)}
	res, err := conv.Wait(context.Background(), WaitOptions{
		Baseline: "", LimitS: 5,
		Base: Record{OK: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "completed" || res.Source != "page" || res.Text != "Page answer" {
		t.Fatalf("got %+v, want completed/page", res)
	}
}

func TestWaitUnstatedRecord(t *testing.T) {
	fastCadence(t)
	// A record that answers but states no completion is its own outcome,
	// never a false finish.
	tab := &fakeTab{
		samples: []string{`{"composer":true,"stop":true,"assistants":1,"url":"https://example.com/c/abc12345","text":"Partial"}`},
		records: []string{`{"ok":true,"status":"active","text":"Partial text","messageId":"m2"}`},
	}
	conv := &Conversation{Tab: tab, Site: testSite("RECORD", false, 45)}
	res, err := conv.Wait(context.Background(), WaitOptions{
		Baseline: "", LimitS: 5,
		Base: Record{OK: true, Text: "old", MessageID: "m1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "unstated" || res.Done || res.Text != "Partial text" {
		t.Fatalf("got %+v, want unstated unfinished", res)
	}
}

func TestWaitSilentWaitHeartbeats(t *testing.T) {
	fastCadence(t)
	old := heartbeatEvery
	heartbeatEvery = 15 * time.Millisecond
	t.Cleanup(func() { heartbeatEvery = old })

	// The model thinks silently: the page never paints and the record
	// never answers. The client must still see a sign of life.
	tab := &fakeTab{
		samples: []string{`{"composer":true,"stop":false,"assistants":1,"url":"https://example.com/c/abc12345","text":""}`},
	}
	conv := &Conversation{Tab: tab, Site: testSite("", false, 45)}
	var mu sync.Mutex
	var seen []string
	_, err := conv.Wait(context.Background(), WaitOptions{
		LimitS: 0.25,
		Progress: func(s string) {
			mu.Lock()
			seen = append(seen, s)
			mu.Unlock()
		},
		Base: Record{OK: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) == 0 {
		t.Fatal("a silent wait produced zero progress calls; the ACP client sees nothing")
	}
	for _, s := range seen {
		if !strings.Contains(s, "elapsed") || !strings.Contains(s, "has not changed") {
			t.Fatalf("progress %q is not a heartbeat line", s)
		}
	}
}

func TestWaitRepaintingPageStaysOnTheTextPath(t *testing.T) {
	fastCadence(t)
	old := heartbeatEvery
	heartbeatEvery = 5 * time.Millisecond
	t.Cleanup(func() { heartbeatEvery = old })

	// The page repaints every sample: the text-change path speaks and
	// the heartbeat stays quiet, so no status line mixes into the answer.
	samples := make([]string, 0, 64)
	for i := 0; i < 64; i++ {
		samples = append(samples, `{"composer":true,"stop":false,"assistants":1,"url":"https://example.com/c/abc12345","text":"w`+strings.Repeat("o", i+1)+`"}`)
	}
	tab := &fakeTab{samples: samples}
	conv := &Conversation{Tab: tab, Site: testSite("", false, 45)}
	var mu sync.Mutex
	var seen []string
	_, err := conv.Wait(context.Background(), WaitOptions{
		LimitS: 0.2,
		Progress: func(s string) {
			mu.Lock()
			seen = append(seen, s)
			mu.Unlock()
		},
		Base: Record{OK: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) == 0 {
		t.Fatal("a repainting page produced no progress calls")
	}
	for _, s := range seen {
		if strings.Contains(s, "elapsed") {
			t.Fatalf("heartbeat line %q leaked into an actively repainting page", s)
		}
	}
}

func TestLandedFlat(t *testing.T) {
	if !Landed("FROM T3 — hi\n\nthere", "FROM T3 — hi\n\n\nthere friend", 24) {
		t.Fatal("newline run should still count as landed")
	}
	if Landed("hello world this is it", "unrelated", 24) {
		t.Fatal("unrelated draft must not count")
	}
}

func TestReceiptRoundTripAndStale(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HANDCIUM_RECEIPTS_DIR", dir)
	id := 42
	mid := "m1"
	ReceiptWrite(Receipt{At: float64(time.Now().UnixMilli()) / 1000.0, Site: "chatgpt", URL: "u", Tab: &id, MessageID: &mid, Sent: "hi"}, "chatgpt", "sess 1/x")
	path := ReceiptPath("chatgpt", "sess 1/x")
	if filepath.Base(path) != "chatgpt-sess1x.json" {
		t.Fatalf("path = %s", path)
	}
	got := ReceiptRead("chatgpt", "sess 1/x")
	if got == nil || got.Sent != "hi" || got.Tab == nil || *got.Tab != 42 {
		t.Fatalf("read back %+v", got)
	}
	// Stale receipt is dropped on read.
	ReceiptWrite(Receipt{At: float64(time.Now().UnixMilli())/1000.0 - ReceiptMaxAgeS - 10, Site: "chatgpt", Sent: "old"}, "chatgpt", "sess 1/x")
	if ReceiptRead("chatgpt", "sess 1/x") != nil {
		t.Fatal("stale receipt must read nil")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("stale receipt file must be cleared, stat err = %v", err)
	}
}

func TestStopNoScript(t *testing.T) {
	site := testSite("", false, 45)
	site.Stop = ""
	conv := &Conversation{Tab: &fakeTab{}, Site: site}
	if conv.Stop(context.Background()) {
		t.Fatal("no stop script must return false at once")
	}
}

func TestSampleParse(t *testing.T) {
	tab := &fakeTab{samples: []string{`{"composer":true,"title":"T","assistants":3,"still":9,"text":"x"}`}}
	conv := &Conversation{Tab: tab, Site: testSite("RECORD", true, 45)}
	s, err := conv.Sample(context.Background())
	if err != nil || !s.Composer || s.Assistants != 3 || s.Still != 9 {
		t.Fatalf("sample %+v err %v", s, err)
	}
	data, _ := json.Marshal(s)
	if !strings.Contains(string(data), `"assistants":3`) {
		t.Fatalf("marshal %s", data)
	}
}

func TestAskWritesRedactedReceiptSnippet(t *testing.T) {
	fastCadence(t)
	dir := t.TempDir()
	t.Setenv("HANDCIUM_RECEIPTS_DIR", dir)

	key := "AIza" + strings.Repeat("Ab1", 14)
	// Place key so it straddles the 400-rune snippet limit: truncating first would leak a prefix,
	// while redacting first keeps the full marker before truncation.
	prompt := strings.Repeat("a", 370) + " " + key + " " + strings.Repeat("z", 20)

	tab := &fakeTab{
		samples: []string{
			`{"composer":true,"url":"https://example.com/c/abc12345","assistants":1,"text":""}`,
		},
		records: []string{
			`{"ok":true,"status":"done","text":"old","messageId":"m1"}`,
		},
		types: []string{
			`{"ok":false,"why":"forced send failure"}`,
		},
	}
	conv := &Conversation{Tab: tab, Site: testSite("RECORD", true, 45), Session: "redact-sess"}
	_, err := conv.Ask(context.Background(), prompt, 5, nil, nil)
	if err == nil {
		t.Fatal("expected Send to fail so first receipt stays on disk")
	}
	got := ReceiptRead("testsite", "redact-sess")
	if got == nil {
		t.Fatal("expected receipt on disk")
	}
	if strings.Contains(got.Sent, "AIza") || strings.Contains(got.Sent, "Ab1Ab1") {
		t.Fatalf("receipt leaked secret: %q", got.Sent)
	}
	if !strings.Contains(got.Sent, "<redacted: google-api-key>") {
		t.Fatalf("receipt missing redaction marker: %q", got.Sent)
	}
	if !strings.HasSuffix(got.Sent, "...") {
		t.Fatalf("long receipt snippet should be truncated with ellipsis: %q", got.Sent)
	}
}

func TestReceiptPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "receipts-private")
	t.Setenv("HANDCIUM_RECEIPTS_DIR", dir)
	ReceiptWrite(Receipt{At: float64(time.Now().UnixMilli()) / 1000.0, Site: "chatgpt", Sent: "hello"}, "chatgpt", "perm-sess")

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat receipts dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("receipts dir perm = %o, want 0700", perm)
	}
	path := ReceiptPath("chatgpt", "perm-sess")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat receipt: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("receipt perm = %o, want 0600", perm)
	}
}

// ---- Commit 1: Send, confirmSent, running, typeByCDP, PressEnter ------------

func TestConfirmSentExistingURLTimesOut(t *testing.T) {
	fastCadence(t)
	site := testSite("RECORD", true, 45)
	site.SendConfirmS = f64p(0.05)
	tab := &fakeTab{
		samples: []string{
			// Existing chat URL with no Stop and no new assistant container.
			`{"composer":true,"stop":false,"assistants":1,"url":"https://chatgpt.com/c/abc12345","text":"prior"}`,
		},
	}
	conv := &Conversation{Tab: tab, Site: site, ChatID: "abc12345", before: 1}
	err := conv.confirmSent(context.Background(), "")
	var te *TurnError
	if !errors.As(err, &te) {
		t.Fatalf("confirmSent on existing chat URL with no turn start: got err=%v, want *TurnError timeout", err)
	}
	if !strings.Contains(te.Error(), "never left the page") {
		t.Fatalf("unexpected TurnError message: %q", te.Error())
	}
}

func TestConfirmSentBootInitializesChatID(t *testing.T) {
	fastCadence(t)
	site := testSite("RECORD", true, 45)
	site.SendConfirmS = f64p(0.05)
	tab := &fakeTab{
		samples: []string{
			// Boot: awaitComposer + Settled on an attached existing chat URL.
			`{"composer":true,"stop":false,"assistants":2,"url":"https://chatgpt.com/c/deadbeef1234","text":"old"}`,
		},
	}
	conv := &Conversation{Tab: tab, Site: site}
	if err := conv.Boot(context.Background(), 1); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	if conv.ChatID != "deadbeef1234" {
		t.Fatalf("Boot did not initialize ChatID from URL: got %q, want %q", conv.ChatID, "deadbeef1234")
	}
	err := conv.confirmSent(context.Background(), "")
	var te *TurnError
	if !errors.As(err, &te) {
		t.Fatalf("confirmSent after Boot on attached chat: got err=%v, want *TurnError", err)
	}
}

func TestRunningSignals(t *testing.T) {
	site := testSite("RECORD", true, 45)
	conv := &Conversation{Site: site, before: 1}

	// Turn 1: brand-new chat gets a conversation ID in the URL -> running true and records ChatID.
	if !conv.running(Sample{URL: "https://chatgpt.com/c/1111aaaa", Assistants: 1}) {
		t.Fatal("new conversation ID on turn 1 must count as running")
	}
	if conv.ChatID != "1111aaaa" {
		t.Fatalf("ChatID = %q, want 1111aaaa", conv.ChatID)
	}
	// Turn 2: same conversation ID with no Stop and no new assistant -> must be false.
	if conv.running(Sample{URL: "https://chatgpt.com/c/1111aaaa", Assistants: 1}) {
		t.Fatal("existing conversation ID must not count as running on turn 2")
	}
	// Stop=true -> running true.
	if !conv.running(Sample{URL: "https://chatgpt.com/c/1111aaaa", Stop: true, Assistants: 1}) {
		t.Fatal("Stop=true must count as running")
	}
	// Assistants > before -> running true.
	if !conv.running(Sample{URL: "https://chatgpt.com/c/1111aaaa", Assistants: 2}) {
		t.Fatal("Assistants > before must count as running")
	}
	// Brand-new conversation ID replacing prior -> running true and updates ChatID.
	if !conv.running(Sample{URL: "https://chatgpt.com/c/2222bbbb", Assistants: 1}) {
		t.Fatal("different conversation ID must count as running")
	}
	if conv.ChatID != "2222bbbb" {
		t.Fatalf("ChatID = %q, want 2222bbbb", conv.ChatID)
	}
}

func TestSendEvalErrorDuringPoll(t *testing.T) {
	fastCadence(t)
	evalErr := errors.New("send button eval failed")
	tab := &fakeTab{
		types:    []string{`{"ok":true,"draft":"hello world"}`},
		sendErrs: []error{evalErr},
	}
	conv := &Conversation{Tab: tab, Site: testSite("RECORD", true, 45)}
	err := conv.Send(context.Background(), "hello world")
	if !errors.Is(err, evalErr) {
		t.Fatalf("Send err = %v, want %v", err, evalErr)
	}
	if len(tab.cdpCalls) != 0 {
		t.Fatalf("expected no CDP calls after SEND eval error, got %+v", tab.cdpCalls)
	}
}

func TestSendSuccessAndCDPFallback(t *testing.T) {
	fastCadence(t)
	// Direct type lands, send button clicks, confirmSent sees Stop.
	tab := &fakeTab{
		types:   []string{`{"ok":true,"draft":"hello world"}`},
		sends:   []string{`{"ok":true}`},
		samples: []string{`{"composer":true,"stop":true,"assistants":0,"url":"https://chatgpt.com/c/abc12345"}`},
	}
	conv := &Conversation{Tab: tab, Site: testSite("RECORD", true, 45)}
	if err := conv.Send(context.Background(), "hello world"); err != nil {
		t.Fatalf("Send direct: %v", err)
	}

	// Type returns empty draft -> falls back to typeByCDP -> lands -> send ok.
	tab2 := &fakeTab{
		types: []string{`{"ok":true,"draft":""}`},
		sends: []string{`{"ok":true}`},
		samples: []string{
			`{"composer":true,"draft":"hello via cdp","url":"https://chatgpt.com/"}`,
			`{"composer":true,"stop":true,"assistants":1,"url":"https://chatgpt.com/c/abc12345"}`,
		},
	}
	conv2 := &Conversation{Tab: tab2, Site: testSite("RECORD", true, 45)}
	if err := conv2.Send(context.Background(), "hello via cdp"); err != nil {
		t.Fatalf("Send CDP fallback: %v", err)
	}
	if len(tab2.cdpCalls) != 1 || tab2.cdpCalls[0].Method != "Input.insertText" {
		t.Fatalf("expected Input.insertText CDP call, got %+v", tab2.cdpCalls)
	}

	// Send button never reports ok:true -> falls back to pressEnterKeys -> confirms sent.
	sends := make([]string, 40)
	for i := range sends {
		sends[i] = `{"ok":false}`
	}
	tab3 := &fakeTab{
		types:   []string{`{"ok":true,"draft":"hello enter"}`},
		sends:   sends,
		samples: []string{`{"composer":true,"stop":true,"assistants":1,"url":"https://chatgpt.com/c/abc12345"}`},
	}
	conv3 := &Conversation{Tab: tab3, Site: testSite("RECORD", true, 45)}
	if err := conv3.Send(context.Background(), "hello enter"); err != nil {
		t.Fatalf("Send Enter fallback: %v", err)
	}
	if len(tab3.cdpCalls) != 2 || tab3.cdpCalls[0].Method != "Input.dispatchKeyEvent" {
		t.Fatalf("expected keyDown/keyUp CDP fallback, got %+v", tab3.cdpCalls)
	}

	// Context cancelled during send polling returns ctx.Err().
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tab4 := &fakeTab{
		types: []string{`{"ok":true,"draft":"hello cancel"}`},
		sends: []string{`{"ok":false}`},
	}
	conv4 := &Conversation{Tab: tab4, Site: testSite("RECORD", true, 45)}
	if err := conv4.Send(ctx, "hello cancel"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Send cancel err = %v, want context.Canceled", err)
	}
}

func TestSendErrorPaths(t *testing.T) {
	fastCadence(t)
	site := testSite("RECORD", true, 45)

	// Type Eval error.
	typeErr := errors.New("type eval boom")
	conv := &Conversation{Tab: &fakeTab{typeErrs: []error{typeErr}}, Site: site}
	if err := conv.Send(context.Background(), "hi"); !errors.Is(err, typeErr) {
		t.Fatalf("got %v, want %v", err, typeErr)
	}

	// Bad JSON from Type.
	conv = &Conversation{Tab: &fakeTab{types: []string{"not-json"}}, Site: site}
	if err := conv.Send(context.Background(), "hi"); err == nil || !strings.Contains(err.Error(), "bad reply") {
		t.Fatalf("got %v, want bad reply TurnError", err)
	}

	// Type ok:false.
	conv = &Conversation{Tab: &fakeTab{types: []string{`{"ok":false,"why":"no composer"}`}}, Site: site}
	if err := conv.Send(context.Background(), "hi"); err == nil || !strings.Contains(err.Error(), "no composer") {
		t.Fatalf("got %v, want no composer TurnError", err)
	}

	// typeByCDP fails with CDP error.
	cdpErr := errors.New("cdp insert failed")
	conv = &Conversation{Tab: &fakeTab{types: []string{`{"ok":true,"draft":""}`}, cdpErrs: []error{cdpErr}}, Site: site}
	if err := conv.Send(context.Background(), "hi"); !errors.Is(err, cdpErr) {
		t.Fatalf("got %v, want %v", err, cdpErr)
	}

	// typeByCDP succeeds but text still didn't land.
	conv = &Conversation{Tab: &fakeTab{
		types:   []string{`{"ok":true,"draft":""}`},
		samples: []string{`{"composer":true,"draft":"unrelated"}`},
	}, Site: site}
	if err := conv.Send(context.Background(), "hi"); err == nil || !strings.Contains(err.Error(), "did not land") {
		t.Fatalf("got %v, want did not land TurnError", err)
	}

	// typeByCDP Sample error.
	sampleErr := errors.New("sample after cdp failed")
	conv = &Conversation{Tab: &fakeTab{
		types:      []string{`{"ok":true,"draft":""}`},
		sampleErrs: []error{sampleErr},
	}, Site: site}
	if err := conv.Send(context.Background(), "hi"); !errors.Is(err, sampleErr) {
		t.Fatalf("got %v, want %v", err, sampleErr)
	}
}

func TestPressEnterAndConfirmSentErrors(t *testing.T) {
	fastCadence(t)
	site := testSite("RECORD", true, 45)

	// PressEnter dispatches keyDown + keyUp and confirms sent.
	tab := &fakeTab{
		samples: []string{`{"composer":true,"stop":true,"assistants":1,"url":"https://chatgpt.com/c/abc12345"}`},
	}
	conv := &Conversation{Tab: tab, Site: site}
	if err := conv.PressEnter(context.Background()); err != nil {
		t.Fatalf("PressEnter: %v", err)
	}
	if len(tab.cdpCalls) != 2 || tab.cdpCalls[0].Params["type"] != "keyDown" || tab.cdpCalls[1].Params["type"] != "keyUp" {
		t.Fatalf("unexpected PressEnter CDP calls: %+v", tab.cdpCalls)
	}

	// PressEnter CDP error returns TurnError.
	tabErr := &fakeTab{cdpErrs: []error{errors.New("cdp down")}}
	convErr := &Conversation{Tab: tabErr, Site: site}
	var te *TurnError
	if err := convErr.PressEnter(context.Background()); !errors.As(err, &te) {
		t.Fatalf("PressEnter CDP err = %v, want *TurnError", err)
	}

	// confirmSent Sample error.
	sampleErr := errors.New("sample failed")
	convSampleErr := &Conversation{Tab: &fakeTab{sampleErrs: []error{sampleErr}}, Site: site}
	if err := convSampleErr.confirmSent(context.Background(), ""); !errors.Is(err, sampleErr) {
		t.Fatalf("confirmSent sample err = %v, want %v", err, sampleErr)
	}

	// confirmSent context cancellation.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	convCancel := &Conversation{
		Tab:    &fakeTab{samples: []string{`{"composer":true,"stop":false,"assistants":0,"url":"https://chatgpt.com/"}`}},
		Site:   site,
		before: 0,
	}
	if err := convCancel.confirmSent(ctx, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("confirmSent cancel err = %v, want context.Canceled", err)
	}
}

// ---- Commit 2: Wait hard-settle freshRecord and completed-record handling ---

func TestWaitHardSettleIgnoresStaleUnfinishedRecord(t *testing.T) {
	fastCadence(t)
	RecordAfter = 5 * time.Second // ensure we hit settle_hard_s directly
	tab := &fakeTab{
		samples: []string{`{"composer":true,"stop":false,"assistants":2,"url":"https://chatgpt.com/c/abc12345","text":"Fresh page answer"}`},
		records: []string{`{"ok":true,"status":"active","text":"stale partial","messageId":"m1"}`},
	}
	conv := &Conversation{Tab: tab, Site: testSite("RECORD", true, 0.04)}
	res, err := conv.Wait(context.Background(), WaitOptions{
		Baseline: "", LimitS: 5,
		Base: Record{OK: true, Text: "prior", MessageID: "m1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "completed" || res.Source != "page" || res.Text != "Fresh page answer" || !res.Done {
		t.Fatalf("got %+v, want completed/page ignoring stale unfinished record", res)
	}
}

func TestWaitHardSettleReturnsFreshCompletedRecord(t *testing.T) {
	fastCadence(t)
	RecordAfter = 5 * time.Second // ensure we hit settle_hard_s directly
	tab := &fakeTab{
		samples: []string{`{"composer":true,"stop":false,"assistants":2,"url":"https://chatgpt.com/c/abc12345","text":"Page text"}`},
		records: []string{`{"ok":true,"status":"done","text":"Exact server record","messageId":"m2"}`},
	}
	var lastProgress string
	conv := &Conversation{Tab: tab, Site: testSite("RECORD", true, 0.04)}
	res, err := conv.Wait(context.Background(), WaitOptions{
		Baseline: "", LimitS: 5,
		Progress: func(text string) { lastProgress = text },
		Base:     Record{OK: true, Text: "prior", MessageID: "m1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "completed" || res.Source != "record" || res.Text != "Exact server record" || res.MessageID != "m2" || !res.Done {
		t.Fatalf("got %+v, want completed/record with MessageID m2", res)
	}
	if lastProgress != "Exact server record" {
		t.Fatalf("lastProgress = %q, want Exact server record", lastProgress)
	}
	if conv.BeforeCount() != 2 {
		t.Fatalf("BeforeCount = %d, want 2", conv.BeforeCount())
	}
}

func TestWaitHardSettleFreshUnfinishedStalledAndUnstated(t *testing.T) {
	fastCadence(t)
	RecordAfter = 5 * time.Second

	// StatesCompletion=true -> stalled
	tab1 := &fakeTab{
		samples: []string{`{"composer":true,"stop":false,"assistants":2,"url":"https://chatgpt.com/c/abc12345","text":"Page text"}`},
		records: []string{`{"ok":true,"status":"active","text":"  still generating  ","messageId":"m2"}`},
	}
	conv1 := &Conversation{Tab: tab1, Site: testSite("RECORD", true, 0.04)}
	res1, err := conv1.Wait(context.Background(), WaitOptions{
		Baseline: "", LimitS: 5,
		Base: Record{OK: true, Text: "prior", MessageID: "m1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res1.Outcome != "stalled" || res1.Source != "record" || res1.Done || res1.Text != "still generating" {
		t.Fatalf("got %+v, want stalled/record", res1)
	}

	// StatesCompletion=false -> unstated
	tab2 := &fakeTab{
		samples: []string{`{"composer":true,"stop":true,"assistants":2,"url":"https://chatgpt.com/c/abc12345","text":"Page text"}`},
		records: []string{`{"ok":true,"status":"active","text":"  partial unstated  ","messageId":"m2"}`},
	}
	conv2 := &Conversation{Tab: tab2, Site: testSite("RECORD", false, 0.04)}
	res2, err := conv2.Wait(context.Background(), WaitOptions{
		Baseline: "", LimitS: 5,
		Base: Record{OK: true, Text: "prior", MessageID: "m1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Outcome != "unstated" || res2.Source != "record" || res2.Done || res2.Text != "partial unstated" {
		t.Fatalf("got %+v, want unstated/record", res2)
	}
}

// ---- Commit 3: Wait pre-reload c.before update, frozen-tab wake cap, reload -

func TestWaitPreReloadRecordUpdatesBeforeCount(t *testing.T) {
	fastCadence(t)
	site := testSite("RECORD", true, 45)
	site.FreezeS = f64p(1)
	tab := &fakeTab{
		samples: []string{`{"composer":true,"stop":false,"assistants":3,"still":5,"url":"https://chatgpt.com/c/abc12345","text":""}`},
		records: []string{
			`{"ok":false,"why":"not yet"}`, // consumed by empty-page check
			`{"ok":true,"status":"done","text":"Pre-reload server answer","messageId":"m2"}`, // consumed by pre-reload check
		},
	}
	var progressed string
	conv := &Conversation{Tab: tab, Site: site, before: 1}
	res, err := conv.Wait(context.Background(), WaitOptions{
		Baseline: "", LimitS: 5,
		Progress: func(text string) { progressed = text },
		Base:     Record{OK: true, Text: "old", MessageID: "m1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "completed" || res.Source != "record" || res.Text != "Pre-reload server answer" || res.MessageID != "m2" || res.Reloaded {
		t.Fatalf("got %+v, want completed/record without reload", res)
	}
	if progressed != "Pre-reload server answer" {
		t.Fatalf("progressed = %q, want Pre-reload server answer", progressed)
	}
	if conv.BeforeCount() != 3 {
		t.Fatalf("BeforeCount = %d, want 3 (s.Assistants)", conv.BeforeCount())
	}
}

func TestWaitFrozenWakeCap(t *testing.T) {
	fastCadence(t)
	frozenErr := errors.New("eval failed: " + FrozenMarker)
	stopErr := errors.New("sentinel to bound pre-fix loop")
	tab := &fakeTab{
		sampleErrs: []error{frozenErr, frozenErr, frozenErr, stopErr},
	}
	conv := &Conversation{Tab: tab, Site: testSite("RECORD", true, 45)}
	_, err := conv.Wait(context.Background(), WaitOptions{LimitS: 30})
	var te *TurnError
	if !errors.As(err, &te) {
		t.Fatalf("Wait on persistently frozen tab: got err=%v, want *TurnError after 2 wakes", err)
	}
	if !strings.Contains(te.Error(), "frozen after two reloads") {
		t.Fatalf("unexpected TurnError message: %q", te.Error())
	}
	if tab.reloadCount != 2 {
		t.Fatalf("reloadCount = %d, want 2", tab.reloadCount)
	}
}

func TestWaitFrozenWakeRecoversAndNonFrozenErrors(t *testing.T) {
	fastCadence(t)
	frozenErr := errors.New("eval: " + FrozenMarker)
	tab := &fakeTab{
		sampleErrs: []error{frozenErr},
		samples:    []string{`{"composer":true,"stop":true,"assistants":2,"url":"https://chatgpt.com/c/abc12345","text":"Recovered"}`},
		records:    []string{`{"ok":true,"status":"done","text":"Recovered exact","messageId":"m2"}`},
	}
	conv := &Conversation{Tab: tab, Site: testSite("RECORD", true, 45)}
	res, err := conv.Wait(context.Background(), WaitOptions{LimitS: 5, Base: Record{OK: true, MessageID: "m1"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "completed" || res.Text != "Recovered exact" || tab.reloadCount != 1 {
		t.Fatalf("got res=%+v reloadCount=%d", res, tab.reloadCount)
	}

	// Non-frozen sample error returns immediately without reload.
	otherErr := errors.New("connection reset")
	tab2 := &fakeTab{sampleErrs: []error{otherErr}}
	conv2 := &Conversation{Tab: tab2, Site: testSite("RECORD", true, 45)}
	if _, err := conv2.Wait(context.Background(), WaitOptions{LimitS: 5}); !errors.Is(err, otherErr) {
		t.Fatalf("got err=%v, want %v", err, otherErr)
	}
	if tab2.reloadCount != 0 {
		t.Fatalf("expected 0 reloads on non-frozen error, got %d", tab2.reloadCount)
	}
}

func TestWaitEmptyPageRecordCompletes(t *testing.T) {
	fastCadence(t)
	tab := &fakeTab{
		samples: []string{`{"composer":true,"stop":false,"assistants":2,"url":"https://chatgpt.com/c/abc12345","text":""}`},
		records: []string{`{"ok":true,"status":"done","text":"Record-only answer","messageId":"m2"}`},
	}
	var progressed string
	conv := &Conversation{Tab: tab, Site: testSite("RECORD", true, 45), before: 1}
	res, err := conv.Wait(context.Background(), WaitOptions{
		LimitS:   5,
		Progress: func(text string) { progressed = text },
		Base:     Record{OK: true, MessageID: "m1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "completed" || res.Source != "record" || res.Text != "Record-only answer" || !res.Done {
		t.Fatalf("got %+v", res)
	}
	if progressed != "Record-only answer" || conv.BeforeCount() != 2 {
		t.Fatalf("progressed=%q before=%d", progressed, conv.BeforeCount())
	}
}

func TestWaitReloadCompletedStalledAndErrors(t *testing.T) {
	fastCadence(t)
	site := testSite("RECORD", true, 45)
	site.FreezeS = f64p(1)

	// Reload reveals new assistant text -> completed with Reloaded=true.
	tab1 := &fakeTab{
		samples: []string{
			`{"composer":true,"stop":false,"assistants":1,"still":5,"url":"https://chatgpt.com/c/abc12345","text":""}`,
			`{"composer":true,"stop":false,"assistants":2,"still":0,"url":"https://chatgpt.com/c/abc12345","text":"After reload"}`,
			`{"composer":true,"stop":false,"assistants":2,"still":0,"url":"https://chatgpt.com/c/abc12345","text":"After reload"}`,
		},
		records: []string{`{"ok":false}`},
	}
	var progressed string
	conv1 := &Conversation{Tab: tab1, Site: site, before: 1}
	res1, err := conv1.Wait(context.Background(), WaitOptions{
		LimitS:   5,
		Progress: func(text string) { progressed = text },
	})
	if err != nil {
		t.Fatal(err)
	}
	if res1.Outcome != "completed" || !res1.Reloaded || res1.Text != "After reload" || conv1.BeforeCount() != 2 {
		t.Fatalf("got %+v before=%d", res1, conv1.BeforeCount())
	}
	if progressed != "After reload" {
		t.Fatalf("progressed = %q", progressed)
	}

	// Reload still empty -> stalled with Reloaded=true.
	tab2 := &fakeTab{
		samples: []string{
			`{"composer":true,"stop":false,"assistants":1,"still":5,"url":"https://chatgpt.com/c/abc12345","text":""}`,
			`{"composer":true,"stop":false,"assistants":1,"still":0,"url":"https://chatgpt.com/c/abc12345","text":""}`,
		},
		records: []string{`{"ok":false}`},
	}
	conv2 := &Conversation{Tab: tab2, Site: site, before: 1}
	res2, err := conv2.Wait(context.Background(), WaitOptions{LimitS: 5})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Outcome != "stalled" || !res2.Reloaded || res2.Text != "" {
		t.Fatalf("got %+v, want stalled/reloaded", res2)
	}

	// Page.reload CDP error returns error.
	cdpErr := errors.New("reload cdp boom")
	tab3 := &fakeTab{
		samples: []string{`{"composer":true,"stop":false,"assistants":1,"still":5,"url":"https://chatgpt.com/c/abc12345","text":""}`},
		records: []string{`{"ok":false}`},
		cdpErrs: []error{cdpErr},
	}
	conv3 := &Conversation{Tab: tab3, Site: site, before: 1}
	if _, err := conv3.Wait(context.Background(), WaitOptions{LimitS: 5}); !errors.Is(err, cdpErr) {
		t.Fatalf("got %v, want %v", err, cdpErr)
	}
}

func TestWaitBridgeAsleepUnreadableCancelAndTimeout(t *testing.T) {
	fastCadence(t)
	site := testSite("RECORD", true, 45)

	// bridge_asleep when pollers == 0.
	zero := 0
	BridgePollers = func() *int { return &zero }
	conv1 := &Conversation{Tab: &fakeTab{}, Site: site}
	res1, err := conv1.Wait(context.Background(), WaitOptions{LimitS: 5})
	if err != nil || res1.Outcome != "bridge_asleep" {
		t.Fatalf("got res=%+v err=%v, want bridge_asleep", res1, err)
	}

	// bridge_unreadable when pollers == nil and BridgeAsleepNote == SquatterNote.
	BridgePollers = func() *int { return nil }
	BridgeAsleepNote = func() string { return SquatterNote }
	res2, err := conv1.Wait(context.Background(), WaitOptions{LimitS: 5})
	if err != nil || res2.Outcome != "bridge_unreadable" || res2.Note != SquatterNote {
		t.Fatalf("got res=%+v err=%v, want bridge_unreadable", res2, err)
	}

	// Cancel while bridge is asleep.
	ctx, cancel := context.WithCancel(context.Background())
	asleepAfter = 5 * time.Second
	bridgeHealthEvery = 50 * time.Millisecond
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	res3, err := conv1.Wait(ctx, WaitOptions{LimitS: 5})
	if err != nil || res3.Outcome != "cancelled" {
		t.Fatalf("got res=%+v err=%v, want cancelled", res3, err)
	}

	// Restore healthy bridge for ShouldStop and timeout tests.
	one := 1
	BridgePollers = func() *int { return &one }
	res4, err := conv1.Wait(context.Background(), WaitOptions{
		LimitS:     5,
		ShouldStop: func() bool { return true },
	})
	if err != nil || res4.Outcome != "cancelled" {
		t.Fatalf("ShouldStop: got res=%+v err=%v, want cancelled", res4, err)
	}

	// Timeout with no running/changed -> unknown.
	tabUnknown := &fakeTab{
		samples: []string{`{"composer":true,"stop":false,"assistants":0,"still":0,"url":"https://chatgpt.com/c/u1","text":""}`},
		records: []string{`{"ok":false}`},
	}
	convUnknown := &Conversation{Tab: tabUnknown, Site: site}
	res5, err := convUnknown.Wait(context.Background(), WaitOptions{LimitS: 0.04})
	if err != nil || res5.Outcome != "unknown" || res5.URL != "https://chatgpt.com/c/u1" {
		t.Fatalf("timeout unknown: got res=%+v err=%v", res5, err)
	}

	// Timeout with sawRunning -> stalled.
	tabStalled := &fakeTab{
		samples: []string{`{"composer":true,"stop":true,"assistants":1,"still":0,"url":"https://chatgpt.com/c/s1","text":"partial"}`},
		records: []string{`{"ok":false}`},
	}
	convStalled := &Conversation{Tab: tabStalled, Site: site}
	res6, err := convStalled.Wait(context.Background(), WaitOptions{LimitS: 0.04})
	if err != nil || res6.Outcome != "stalled" || res6.Text != "partial" {
		t.Fatalf("timeout stalled: got res=%+v err=%v", res6, err)
	}
}

// ---- Commit 4: Offline lifecycle tests & ReceiptDir -------------------------

type fakeDriver struct {
	mu          sync.Mutex
	ensureWinID int
	ensureErr   error
	claimTabs   []Tab
	claimErrs   []error
	claimWinIDs []int
	activateErr error
	activated   []int
	attachTab   Tab
	attachErr   error
	closedTabs  []int
	tidyCalls   int
	tidyErr     error
}

func (d *fakeDriver) EnsureWindow(_ context.Context) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ensureErr != nil {
		return 0, d.ensureErr
	}
	return d.ensureWinID, nil
}

func (d *fakeDriver) Claim(_ context.Context, _ string, _ bool, windowID int) (Tab, int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.claimWinIDs = append(d.claimWinIDs, windowID)
	if err := popErr(&d.claimErrs); err != nil {
		return nil, 0, err
	}
	if len(d.claimTabs) > 0 {
		t := d.claimTabs[0]
		d.claimTabs = d.claimTabs[1:]
		return t, windowID, nil
	}
	return nil, windowID, nil
}

func (d *fakeDriver) ActivateTab(_ context.Context, tabID int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.activated = append(d.activated, tabID)
	return d.activateErr
}

func (d *fakeDriver) Attach(_ context.Context, _ int) (Tab, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.attachErr != nil {
		return nil, d.attachErr
	}
	return d.attachTab, nil
}

func (d *fakeDriver) CloseTab(_ context.Context, tabID int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closedTabs = append(d.closedTabs, tabID)
	return nil
}

func (d *fakeDriver) TidyWindows(_ context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.tidyCalls++
	return d.tidyErr
}

type fakePacer struct {
	mu          sync.Mutex
	blockedMsg  string
	recorded    []string
	limitResult bool
}

func (p *fakePacer) Blocked(string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.blockedMsg
}

func (p *fakePacer) Record(kind, siteID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.recorded = append(p.recorded, kind+":"+siteID)
}

func (p *fakePacer) NoteLimit(string, string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.limitResult
}

type fakeStuck struct {
	mu      sync.Mutex
	notes   []string
	gaveUp  []string
	cleared []string
}

func (s *fakeStuck) Note(session, what string, ok bool, detail string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notes = append(s.notes, session+":"+what+":"+detail)
}

func (s *fakeStuck) GiveUp(session, why string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gaveUp = append(s.gaveUp, session+":"+why)
}

func (s *fakeStuck) Clear(session string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleared = append(s.cleared, session)
}

func withFakeSeams(t *testing.T, p PacerIface, s StuckIface) {
	t.Helper()
	oldP, oldS := Pacer, Stuck
	if p != nil {
		Pacer = p
	}
	if s != nil {
		Stuck = s
	}
	t.Cleanup(func() {
		Pacer, Stuck = oldP, oldS
	})
}

func TestOpenLifecycle(t *testing.T) {
	fastCadence(t)
	site := testSite("RECORD", true, 45)

	// Nil driver returns TurnError.
	if _, err := Open(context.Background(), nil, site, "s1", false); err == nil {
		t.Fatal("expected error for nil driver")
	}

	// EnsureWindow succeeds, Claim succeeds, !active calls ActivateTab, Boot populates URL/ChatID/before.
	tab := &fakeTab{
		id:      11,
		samples: []string{`{"composer":true,"url":"https://chatgpt.com/","assistants":0}`},
	}
	drv := &fakeDriver{ensureWinID: 99, claimTabs: []Tab{tab}}
	conv, err := Open(context.Background(), drv, site, "s1", false)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if conv.TabID() != 11 || conv.URL() != "https://chatgpt.com/" || conv.BeforeCount() != 0 || conv.ChatID != "" || conv.OpenedAt.IsZero() {
		t.Fatalf("conv state: tab=%d url=%q before=%d chat=%q", conv.TabID(), conv.URL(), conv.BeforeCount(), conv.ChatID)
	}
	if len(drv.activated) != 1 || drv.activated[0] != 11 {
		t.Fatalf("expected ActivateTab(11), got %v", drv.activated)
	}
	if tab.closed {
		t.Fatal("a successful open must keep its claimed tab")
	}

	// EnsureWindow fails -> no fallback claim (Open returns the error).
	ensureErr := errors.New("no window")
	drv2 := &fakeDriver{ensureErr: ensureErr}
	if _, err := Open(context.Background(), drv2, site, "s2", true); !errors.Is(err, ensureErr) {
		t.Fatalf("Open ensure-window err = %v, want %v", err, ensureErr)
	}
	if len(drv2.claimWinIDs) != 0 {
		t.Fatalf("claimWinIDs = %v, want no claim after EnsureWindow failure", drv2.claimWinIDs)
	}

	// Claim fails -> returns error.
	claimErr := errors.New("claim failed")
	drv3 := &fakeDriver{ensureWinID: 7, claimErrs: []error{claimErr}}
	if _, err := Open(context.Background(), drv3, site, "s3", false); !errors.Is(err, claimErr) {
		t.Fatalf("Open claim err = %v, want %v", err, claimErr)
	}

	// Boot failure propagates.
	tab4 := &fakeTab{sampleErrs: []error{ErrTabClosed}}
	drv4 := &fakeDriver{ensureWinID: 1, claimTabs: []Tab{tab4}}
	if _, err := Open(context.Background(), drv4, site, "s4", false); !errors.Is(err, ErrTabClosed) {
		t.Fatalf("Open boot err = %v, want ErrTabClosed", err)
	}
}

func TestAttachAndCloseLifecycle(t *testing.T) {
	fastCadence(t)
	site := testSite("RECORD", true, 45)

	// Nil driver returns TurnError.
	if _, err := Attach(context.Background(), nil, 5, 1, site, "s1"); err == nil {
		t.Fatal("expected error for nil driver")
	}

	// Driver.Attach error propagates.
	drvErr := &fakeDriver{attachErr: ErrTabClosed}
	if _, err := Attach(context.Background(), drvErr, 5, 1, site, "s1"); !errors.Is(err, ErrTabClosed) {
		t.Fatalf("Attach err = %v, want ErrTabClosed", err)
	}

	// Attach succeeds, Boot runs, Close closes tab and tidies windows.
	tab := &fakeTab{
		id:      21,
		samples: []string{`{"composer":true,"url":"https://chatgpt.com/c/ccccdddd","assistants":4}`},
	}
	drv := &fakeDriver{attachTab: tab}
	conv, err := Attach(context.Background(), drv, 21, 1, site, "s1")
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if conv.TabID() != 21 || conv.BeforeCount() != 4 || conv.ChatID != "ccccdddd" {
		t.Fatalf("Attach state: tab=%d before=%d chat=%q", conv.TabID(), conv.BeforeCount(), conv.ChatID)
	}
	conv.Close(context.Background())
	if !tab.closed || drv.tidyCalls != 1 {
		t.Fatalf("Close: tab.closed=%v tidyCalls=%d", tab.closed, drv.tidyCalls)
	}

	// Attach boot error propagates.
	tabBad := &fakeTab{sampleErrs: []error{ErrBridgeUnavailable}}
	drvBad := &fakeDriver{attachTab: tabBad}
	if _, err := Attach(context.Background(), drvBad, 22, 1, site, "s1"); !errors.Is(err, ErrBridgeUnavailable) {
		t.Fatalf("Attach boot err = %v, want ErrBridgeUnavailable", err)
	}
}

func TestWakeSettledAndChatTitle(t *testing.T) {
	fastCadence(t)
	site := testSite("RECORD", true, 45)
	stuck := &fakeStuck{}
	withFakeSeams(t, nil, stuck)

	// Wake success with settleS > 0.
	tab := &fakeTab{}
	conv := &Conversation{Tab: tab, Site: site, Session: "sess1"}
	if !conv.Wake(context.Background(), 0.005) || !tab.reloaded {
		t.Fatal("Wake should succeed and reload tab")
	}

	// Wake reload error returns false and records Stuck.Note.
	tabErr := &fakeTab{reloadErrs: []error{errors.New("reload refused")}}
	convErr := &Conversation{Tab: tabErr, Site: site, Session: "sess1"}
	if convErr.Wake(context.Background(), 0) {
		t.Fatal("Wake must return false on reload error")
	}
	if len(stuck.notes) < 2 {
		t.Fatalf("expected Stuck.Note calls, got %v", stuck.notes)
	}

	// Settled wakes once on frozen error then samples.
	frozenErr := errors.New("eval: " + FrozenMarker)
	tabSettled := &fakeTab{
		sampleErrs: []error{frozenErr},
		samples:    []string{`{"composer":true,"title":"My Chat Title","url":"https://chatgpt.com/c/12345678"}`},
	}
	convSettled := &Conversation{Tab: tabSettled, Site: site}
	s, err := convSettled.Settled(context.Background())
	if err != nil || s.Title != "My Chat Title" || tabSettled.reloadCount != 1 {
		t.Fatalf("Settled frozen recovery: s=%+v err=%v reloads=%d", s, err, tabSettled.reloadCount)
	}

	// Settled non-frozen error does not wake.
	plainErr := errors.New("boom")
	tabNoWake := &fakeTab{sampleErrs: []error{plainErr}}
	convNoWake := &Conversation{Tab: tabNoWake, Site: site}
	if _, err := convNoWake.Settled(context.Background()); !errors.Is(err, plainErr) || tabNoWake.reloadCount != 0 {
		t.Fatalf("Settled non-frozen: err=%v reloads=%d", err, tabNoWake.reloadCount)
	}

	// ChatTitle truncates long titles and falls back to Sample / empty on error.
	longTitle := strings.Repeat("a", 1200)
	tabTitle := &fakeTab{samples: []string{`{"title":"` + longTitle + `"}`}}
	convTitle := &Conversation{Tab: tabTitle, Site: site}
	if got := convTitle.ChatTitle(context.Background()); len([]rune(got)) != 1024 {
		t.Fatalf("ChatTitle rune len = %d, want 1024", len([]rune(got)))
	}

	// ChatTitle fallback to Sample when Settled fails with non-frozen error.
	tabTitleFB := &fakeTab{
		sampleErrs: []error{errors.New("transient")},
		samples:    []string{`{"title":"Fallback Title"}`},
	}
	convTitleFB := &Conversation{Tab: tabTitleFB, Site: site}
	if got := convTitleFB.ChatTitle(context.Background()); got != "Fallback Title" {
		t.Fatalf("ChatTitle fallback = %q, want Fallback Title", got)
	}

	// ChatTitle returns "" when both Settled and fallback Sample fail.
	tabTitleFail := &fakeTab{sampleErrs: []error{errors.New("e1"), errors.New("e2")}}
	convTitleFail := &Conversation{Tab: tabTitleFail, Site: site}
	if got := convTitleFail.ChatTitle(context.Background()); got != "" {
		t.Fatalf("ChatTitle double-fail = %q, want empty", got)
	}
}

func TestAwaitComposerPaths(t *testing.T) {
	fastCadence(t)
	site := testSite("RECORD", true, 45)

	// Polls until composer appears, then runs Clear script.
	tab := &fakeTab{
		samples: []string{
			`{"composer":false}`,
			`{"composer":true}`,
		},
	}
	conv := &Conversation{Tab: tab, Site: site}
	if err := conv.awaitComposer(context.Background(), 1); err != nil {
		t.Fatalf("awaitComposer poll: %v", err)
	}
	if tab.clearCount != 1 {
		t.Fatalf("clearCount = %d, want 1", tab.clearCount)
	}

	// Frozen tab wakes twice then returns TurnError on 3rd frozen error.
	frozenErr := errors.New("eval: " + FrozenMarker)
	tabFrozen := &fakeTab{sampleErrs: []error{frozenErr, frozenErr, frozenErr}}
	convFrozen := &Conversation{Tab: tabFrozen, Site: site}
	var te *TurnError
	if err := convFrozen.awaitComposer(context.Background(), 1); !errors.As(err, &te) {
		t.Fatalf("awaitComposer frozen cap: got %v, want *TurnError", err)
	}
	if tabFrozen.reloadCount != 2 {
		t.Fatalf("reloadCount = %d, want 2", tabFrozen.reloadCount)
	}

	// Timeout returns TurnError.
	tabTimeout := &fakeTab{samples: []string{`{"composer":false}`}}
	convTimeout := &Conversation{Tab: tabTimeout, Site: site}
	if err := convTimeout.awaitComposer(context.Background(), 0.02); !errors.As(err, &te) {
		t.Fatalf("awaitComposer timeout: got %v, want *TurnError", err)
	}

	// Context cancellation returns ctx.Err().
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := convTimeout.awaitComposer(ctx, 5); !errors.Is(err, context.Canceled) {
		t.Fatalf("awaitComposer cancel: got %v, want context.Canceled", err)
	}
}

func TestAskLifecycleAndReceipts(t *testing.T) {
	fastCadence(t)
	t.Setenv("HANDCIUM_RECEIPTS_DIR", t.TempDir())
	site := testSite("RECORD", true, 45)

	// Pacer blocked refuses before any tab work.
	pacer := &fakePacer{blockedMsg: "cooling down"}
	withFakeSeams(t, pacer, &fakeStuck{})
	conv := &Conversation{Tab: &fakeTab{}, Site: site, Session: "ask1"}
	var te *TurnError
	if _, err := conv.Ask(context.Background(), "hello", 0, nil, nil); !errors.As(err, &te) || te.Error() != "cooling down" {
		t.Fatalf("Ask blocked: got %v", err)
	}

	// Successful Ask writes receipt, sends, waits, clears receipt, and notes limit.
	pacer.blockedMsg = ""
	pacer.limitResult = true
	tab := &fakeTab{
		id:    33,
		types: []string{`{"ok":true,"draft":"hello ask"}`},
		sends: []string{`{"ok":true}`},
		samples: []string{
			`{"composer":true,"stop":false,"assistants":1,"url":"https://chatgpt.com/c/abc12345","text":"old"}`, // Settled before send
			`{"composer":true,"stop":true,"assistants":1,"url":"https://chatgpt.com/c/abc12345","text":"old"}`,  // confirmSent
			`{"composer":true,"stop":true,"assistants":1,"url":"https://chatgpt.com/c/abc12345","text":"old"}`,  // Settled after send
			`{"composer":true,"stop":true,"assistants":2,"url":"https://chatgpt.com/c/abc12345","text":"new"}`,  // Wait
		},
		records: []string{
			`{"ok":true,"status":"done","text":"old","messageId":"m1"}`,
			`{"ok":true,"status":"done","text":"You have reached your message limit.","messageId":"m2"}`,
		},
	}
	conv = &Conversation{Tab: tab, Site: site, Session: "ask2", before: 1, ChatID: "abc12345"}
	res, err := conv.Ask(context.Background(), "hello ask", 5, nil, nil)
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if res.Outcome != "completed" || res.Text != "You have reached your message limit." || !res.Limit {
		t.Fatalf("Ask result: %+v", res)
	}
	if ReceiptRead(site.ID, "ask2") != nil {
		t.Fatal("completed Ask must clear receipt")
	}
	if len(pacer.recorded) != 1 || pacer.recorded[0] != "turn:testsite" {
		t.Fatalf("pacer.recorded = %v", pacer.recorded)
	}

	// Ask error paths: Settled error and Send error.
	settledErr := errors.New("settled failed")
	convErr := &Conversation{Tab: &fakeTab{sampleErrs: []error{settledErr}}, Site: site, Session: "ask3"}
	if _, err := convErr.Ask(context.Background(), "hi", 5, nil, nil); !errors.Is(err, settledErr) {
		t.Fatalf("Ask settled err = %v, want %v", err, settledErr)
	}

	sendErr := errors.New("type failed")
	convSendErr := &Conversation{
		Tab:  &fakeTab{samples: []string{`{"composer":true,"url":"https://chatgpt.com/"}`}, typeErrs: []error{sendErr}},
		Site: site, Session: "ask4",
	}
	if _, err := convSendErr.Ask(context.Background(), "hi", 5, nil, nil); !errors.Is(err, sendErr) {
		t.Fatalf("Ask send err = %v, want %v", err, sendErr)
	}
}

func TestRecoveredLifecycle(t *testing.T) {
	fastCadence(t)
	t.Setenv("HANDCIUM_RECEIPTS_DIR", t.TempDir())
	site := testSite("RECORD", true, 45)
	tabID := 44
	baseMid := "m1"

	// No receipt -> nil.
	conv := &Conversation{Tab: &fakeTab{id: tabID}, Site: site, Session: "rec1", url: "https://chatgpt.com/c/abc12345"}
	if got, err := conv.Recovered(context.Background()); err != nil || got != nil {
		t.Fatalf("no receipt: got=%+v err=%v", got, err)
	}

	// Mismatched tab and URL -> nil.
	otherTab := 99
	ReceiptWrite(Receipt{At: float64(time.Now().UnixMicro()) / 1e6, Site: site.ID, URL: "https://other", Tab: &otherTab, MessageID: &baseMid, Sent: "q"}, site.ID, "rec1")
	if got, err := conv.Recovered(context.Background()); err != nil || got != nil {
		t.Fatalf("mismatched tab/url: got=%+v err=%v", got, err)
	}

	// Matching tab, record not done -> nil.
	ReceiptWrite(Receipt{At: float64(time.Now().UnixMicro()) / 1e6, Site: site.ID, URL: conv.url, Tab: &tabID, MessageID: &baseMid, Sent: "q"}, site.ID, "rec1")
	conv.Tab = &fakeTab{id: tabID, records: []string{`{"ok":true,"status":"active","text":"working","messageId":"m2"}`}}
	if got, err := conv.Recovered(context.Background()); err != nil || got != nil {
		t.Fatalf("not done: got=%+v err=%v", got, err)
	}

	// Same MessageID as receipt -> nil.
	conv.Tab = &fakeTab{id: tabID, records: []string{`{"ok":true,"status":"done","text":"old","messageId":"m1"}`}}
	if got, err := conv.Recovered(context.Background()); err != nil || got != nil {
		t.Fatalf("same messageId: got=%+v err=%v", got, err)
	}

	// Empty text -> nil.
	conv.Tab = &fakeTab{id: tabID, records: []string{`{"ok":true,"status":"done","text":"   ","messageId":"m2"}`}}
	if got, err := conv.Recovered(context.Background()); err != nil || got != nil {
		t.Fatalf("empty text: got=%+v err=%v", got, err)
	}

	// Fresh completed record -> returns RecoveredTurn and clears receipt.
	conv.Tab = &fakeTab{id: tabID, records: []string{`{"ok":true,"status":"done","text":"  Recovered answer  ","messageId":"m2"}`}}
	got, err := conv.Recovered(context.Background())
	if err != nil || got == nil || got.Text != "Recovered answer" || got.Sent != "q" {
		t.Fatalf("recovered: got=%+v err=%v", got, err)
	}
	if ReceiptRead(site.ID, "rec1") != nil {
		t.Fatal("Recovered must clear receipt")
	}
}

func TestStopAllPaths(t *testing.T) {
	site := testSite("RECORD", true, 45)

	// ok: true
	conv := &Conversation{Tab: &fakeTab{stops: []string{`{"ok":true}`}}, Site: site}
	if !conv.Stop(context.Background()) {
		t.Fatal("Stop ok:true must return true")
	}
	// ok: false
	conv = &Conversation{Tab: &fakeTab{stops: []string{`{"ok":false}`}}, Site: site}
	if conv.Stop(context.Background()) {
		t.Fatal("Stop ok:false must return false")
	}
	// eval error
	conv = &Conversation{Tab: &fakeTab{stopErrs: []error{errors.New("err")}}, Site: site}
	if conv.Stop(context.Background()) {
		t.Fatal("Stop eval error must return false")
	}
	// bad JSON
	conv = &Conversation{Tab: &fakeTab{stops: []string{"bad-json"}}, Site: site}
	if conv.Stop(context.Background()) {
		t.Fatal("Stop bad JSON must return false")
	}
}

func TestReceiptDirVariants(t *testing.T) {
	// Explicit HANDCIUM_RECEIPTS_DIR wins.
	t.Setenv("HANDCIUM_RECEIPTS_DIR", "/tmp/custom-receipts")
	t.Setenv("HANDCIUM_STATE_PATH", "/tmp/ignored/state.json")
	if got := ReceiptDir(); got != "/tmp/custom-receipts" {
		t.Fatalf("ReceiptDir explicit = %q", got)
	}

	// HANDCIUM_STATE_PATH with directory -> <dir>/receipts.
	t.Setenv("HANDCIUM_RECEIPTS_DIR", "")
	t.Setenv("HANDCIUM_STATE_PATH", "/tmp/handcium-state/state.json")
	if got := ReceiptDir(); got != filepath.Join("/tmp/handcium-state", "receipts") {
		t.Fatalf("ReceiptDir from state dir = %q", got)
	}

	// Bare filename or empty -> "receipts".
	t.Setenv("HANDCIUM_STATE_PATH", "state.json")
	if got := ReceiptDir(); got != "receipts" {
		t.Fatalf("ReceiptDir bare = %q, want receipts", got)
	}
	t.Setenv("HANDCIUM_STATE_PATH", "")
	StateFile = "/opt/handcium/bin/state.json"
	if got := ReceiptDir(); got != filepath.Join("/opt/handcium/bin", "receipts") {
		t.Fatalf("ReceiptDir beside the real state file: got %q", got)
	}
	StateFile = ""
	if got := ReceiptDir(); got != "receipts" {
		t.Fatalf("ReceiptDir empty = %q, want receipts", got)
	}
}

func TestHelpersAccessorsAndNoopSeams(t *testing.T) {
	// noopPacer and noopStuck defaults.
	var np noopPacer
	if np.Blocked("chatgpt") != "" || np.NoteLimit("limit", "chatgpt") {
		t.Fatal("noopPacer must be inert")
	}
	np.Record("turn", "chatgpt")
	var ns noopStuck
	ns.Note("s", "w", true, "d")
	ns.GiveUp("s", "why")
	ns.Clear("s")

	// TabID with nil Tab.
	if (&Conversation{}).TabID() != 0 {
		t.Fatal("nil Tab must have TabID 0")
	}

	// siteOrDefault with nil and non-nil site.
	custom := testSite("", false, 10)
	if siteOrDefault(custom) != custom {
		t.Fatal("siteOrDefault should return provided site")
	}
	if siteOrDefault(nil) == nil {
		t.Fatal("siteOrDefault(nil) should return default site")
	}

	// tuned: Patience override, Site overrides, and default fallback.
	s := &sites.Site{
		SettleS: f64p(1), SampleS: f64p(2), SettleHardS: f64p(3),
		SendConfirmS: f64p(4), FreezeS: f64p(5), BootS: f64p(6),
	}
	c := &Conversation{Site: s, Patience: map[string]float64{"settle_s": 99}}
	if c.tuned("settle_s", 0) != 99 || c.tuned("sample_s", 0) != 2 || c.tuned("settle_hard_s", 0) != 3 ||
		c.tuned("send_confirm_s", 0) != 4 || c.tuned("freeze_s", 0) != 5 || c.tuned("boot_s", 0) != 6 ||
		c.tuned("unknown_knob", 42) != 42 {
		t.Fatal("tuned returned unexpected value")
	}

	// waitCtx normal expiry and cancellation.
	if err := waitCtx(context.Background(), time.Millisecond); err != nil {
		t.Fatalf("waitCtx: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitCtx(ctx, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("waitCtx cancel: %v", err)
	}

	// Landed default take (<=0) and Sample bad JSON.
	if !Landed("hello world", "hello world", 0) {
		t.Fatal("Landed with take=0 must default to 24")
	}
	badSampleConv := &Conversation{Tab: &fakeTab{samples: []string{"not-json"}}, Site: custom}
	if _, err := badSampleConv.Sample(context.Background()); err == nil {
		t.Fatal("bad sample JSON must error")
	}
}

// A site can answer its home address with a chat the person already has. Open
// promises a new one, so it must give the tab back instead of typing there.
func TestOpenRefusesAnExistingChat(t *testing.T) {
	fastCadence(t)
	tab := &fakeTab{id: 12, samples: []string{
		`{"composer":true,"url":"https://chatgpt.com/c/aaaabbbb","assistants":2}`}}
	drv := &fakeDriver{ensureWinID: 99, claimTabs: []Tab{tab}}
	conv, err := Open(context.Background(), drv, testSite("RECORD", true, 45), "s1", false)
	if conv != nil || err == nil || !strings.Contains(err.Error(), "existing chat") {
		t.Fatalf("conv=%v err=%v, want the existing-chat stop", conv, err)
	}
	if !tab.closed || len(tab.types) != 0 {
		t.Fatalf("closed=%v typed=%v, want the tab released and nothing typed", tab.closed, tab.types)
	}
}

// Claude writes a sentence, then searches the web for a minute without a word.
// The hard settle must not end a turn whose page still shows it is working.
func TestWaitStaysWhileThePageIsStillWorking(t *testing.T) {
	fastCadence(t)
	RecordAfter = 5 * time.Second
	for _, tc := range []struct{ working, want string }{
		{`"stop":true`, "completed"}, {`"streaming":true`, "completed"}, {`"stop":false`, "stalled"},
	} {
		busy := `{"composer":true,` + tc.working + `,"assistants":1,"url":"https://chatgpt.com/c/abc12345","text":"I will look it up."}`
		samples := []string{}
		for range 30 { // about 0.3 s of silence, far past the hard settle of 0.04 s
			samples = append(samples, busy)
		}
		samples = append(samples, `{"composer":true,"assistants":1,"url":"https://chatgpt.com/c/abc12345","text":"I will look it up. Found."}`)
		tab := &fakeTab{samples: samples, records: []string{`{"ok":true,"status":"active","text":"I will look it up.","messageId":"m2"}`}}
		site := testSite("RECORD", true, 0.04)
		done := site.DoneFunc
		site.DoneFunc = func(rec map[string]any) bool { return done(rec) || tab.lastS == samples[30] }
		conv := &Conversation{Tab: tab, Site: site}
		res, err := conv.Wait(context.Background(), WaitOptions{LimitS: 5, Base: Record{OK: true, Text: "old", MessageID: "m1"}})
		if err != nil || res.Outcome != tc.want {
			t.Fatalf("%s: outcome %q err %v, want %q", tc.working, res.Outcome, err, tc.want)
		}
	}
}

type limitPacer struct {
	PacerIface
	noted []string
}

func (p *limitPacer) NoteLimit(text, _ string) bool { p.noted = append(p.noted, text); return true }

// An answer about rate limits paused the account for an hour.
func TestAskTakesOnlyANoticeForALimit(t *testing.T) {
	fastCadence(t)
	for text, want := range map[string]int{
		"You've reached your message limit.":                                            1,
		"Three failure patterns: rate limits and timeouts. " + strings.Repeat("x", 300): 0,
		`TOOL {"name":"tool_search","arguments":{"query":"free usage limits"}}`:         0,
		"You have hit a rate limit in nginx: raise limit_req_zone.":                     0,
	} {
		old := Pacer
		p := &limitPacer{PacerIface: old}
		Pacer = p
		rec, _ := json.Marshal(map[string]any{"ok": true, "status": "done", "text": text, "messageId": "m2"})
		page, _ := json.Marshal(map[string]any{"composer": true, "assistants": 1, "url": "https://chatgpt.com/c/abc12345", "text": "shown", "draft": "ask"})
		tab := &fakeTab{samples: []string{strings.Replace(string(page), "shown", "", 1), strings.Replace(string(page), "shown", "", 1), string(page)}, records: []string{`{"ok":false,"why":"none"}`, string(rec)}}
		res, err := (&Conversation{Tab: tab, Site: testSite("RECORD", true, 45)}).Ask(context.Background(), "ask", 5, nil, nil)
		Pacer = old
		if err != nil || len(p.noted) != want || res.Limit != (want == 1) {
			t.Errorf("%.30q: noted %d limit %v err %v, want %d", text, len(p.noted), res.Limit, err, want)
		}
	}
}

// Two of four real sends hung on 27 Dec 2026: the page took the text, showed an
// active Send button and swallowed the click.
func TestConfirmSentClicksAgainOnlyWhileTheMessageIsInTheBox(t *testing.T) {
	fastCadence(t)
	old := resendAfter
	resendAfter = 20 * time.Millisecond
	t.Cleanup(func() { resendAfter = old })
	stuck := `{"composer":true,"stop":false,"assistants":0,"url":"https://chatgpt.com/","draft":"please look at this file"}`
	empty := `{"composer":true,"stop":false,"assistants":0,"url":"https://chatgpt.com/","draft":""}`
	running := `{"composer":true,"stop":true,"assistants":0,"url":"https://chatgpt.com/","draft":""}`
	for _, tc := range []struct {
		name, page string
		starts     bool
		clicks     int
	}{{"swallowed", stuck, true, 1}, {"never takes", stuck, false, 3}, {"gone from the box", empty, false, 0}} {
		site := testSite("RECORD", true, 45)
		site.SendConfirmS = f64p(0.3)
		samples := []string{}
		for range 5 {
			samples = append(samples, tc.page)
		}
		if tc.starts {
			samples = append(samples, running)
		}
		tab := &fakeTab{samples: samples, sends: []string{`{"ok":true}`, `{"ok":true}`, `{"ok":true}`, `{"ok":true}`}}
		err := (&Conversation{Tab: tab, Site: site}).confirmSent(context.Background(), "please look at this file")
		if clicks := 4 - len(tab.sends); (err == nil) != tc.starts || clicks > 3 || (clicks == 0) != (tc.clicks == 0) || !tc.starts && clicks != tc.clicks {
			t.Errorf("%s: err %v, %d clicks, want %d", tc.name, err, clicks, tc.clicks)
		}
	}
}
