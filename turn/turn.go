// Package turn drives one web-chat conversation from our side.
//
// Port of dia-agent/turn.py. The algorithm is site-neutral above
// sites.Site: send, witness that it started, wait for the answer text to
// stop changing, read only this turn's text: asking the conversation
// record late and rarely, because the page can settle before the server
// has. Receipt honesty is preserved: a receipt is written before keys
// move and cleared only when a completed or cancelled answer is read.
package turn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jayptl-me/handcium-harness/core"
	"github.com/jayptl-me/handcium-harness/internal/sysutil"
	"github.com/jayptl-me/handcium-harness/sites"
)

// Timing knobs, measured on the live page (27 Nov 2026). A site may carry
// its own measured override; a session's effort level overrides both.
const (
	SampleS       = 0.5
	SettleS       = 6.0
	SettleHardS   = 45.0
	SendConfirmS  = 25.0
	BootS         = 45.0
	FreezeS       = 300.0
	ReloadWaitS   = 20.0
	RecordAfterS  = 1.5
	RecordEveryS  = 2.5
	BridgeHealthS = 1.0
	AsleepAfterS  = 20.0
)

// RecordAfter, RecordEvery and heartbeatEvery are vars (not consts) so
// tests can shrink the cadence; production keeps the values above.
var (
	RecordAfter        = time.Duration(RecordAfterS * float64(time.Second))
	RecordEvery        = time.Duration(RecordEveryS * float64(time.Second))
	sendPollEvery      = 250 * time.Millisecond
	resendAfter        = 2500 * time.Millisecond
	composerPollEvery  = 500 * time.Millisecond
	composerWakeExtend = 20 * time.Second
	wakeSettleS        = 2.0
	reloadWait         = time.Duration(ReloadWaitS * float64(time.Second))
	reloadPollEvery    = time.Second
	asleepAfter        = time.Duration(AsleepAfterS * float64(time.Second))
	bridgeHealthEvery  = time.Duration(BridgeHealthS * float64(time.Second))
	heartbeatEvery     = 15 * time.Second
)

// FrozenMarker is Dia's refusal for page work on a parked tab. Every
// lane's tab is parked by definition, so this is normal, not an error: a
// reload wakes it and nothing is lost.
const FrozenMarker = "frozen by the browser"

// SquatterNote is tabdriver's sentence for a bridge port that answered in
// a form we cannot read: another process may hold the port.
const SquatterNote = ": the bridge port answered, but not in a readable form; another process may be holding the port, so check nothing else is using it"

// ErrBridgeUnavailable and ErrTabClosed are the transport facts the
// algorithm branches on. The tabdriver adapter wraps its own errors with
// these (errors.Is), so callers match one vocabulary.
var (
	ErrBridgeUnavailable = errors.New("browser bridge unavailable")
	ErrTabClosed         = errors.New("tab closed")
)

// TurnError is a turn that honestly did not happen.
type TurnError struct{ Msg string }

func (e *TurnError) Error() string { return e.Msg }

func turnErr(format string, args ...any) *TurnError {
	return &TurnError{Msg: fmt.Sprintf(format, args...)}
}

// ---- seams to handcium/core and handcium/tabdriver --------------------------
// These are package vars so the core builder can wire real pacing, stuck
// and bridge-health without touching turn. Defaults are inert: unwired,
// pacing never blocks and stuck notes go nowhere. Production wiring must
// set them (cmd/handcium); see the port report for the exact adapters.

// PacerIface is core pacing: cooldown refusal, request counting, limit
// sniffing. Blocked returns "" when the account is clear to send.
type PacerIface interface {
	Blocked(siteID string) string
	Record(kind, siteID string)
	NoteLimit(text, siteID string) bool
}

type noopPacer struct{}

func (noopPacer) Blocked(string) string         { return "" }
func (noopPacer) Record(string, string)         {}
func (noopPacer) NoteLimit(string, string) bool { return false }

// Pacer is the wired pacing implementation.
var Pacer PacerIface = noopPacer{}

// StuckIface is core stuck: the per-session recovery ledger.
type StuckIface interface {
	Note(session, what string, ok bool, detail string)
	GiveUp(session, why string)
	Clear(session string)
}

type noopStuck struct{}

func (noopStuck) Note(string, string, bool, string) {}
func (noopStuck) GiveUp(string, string)             {}
func (noopStuck) Clear(string)                      {}

// Stuck is the wired stuck ledger.
var Stuck StuckIface = noopStuck{}

// BridgePollers reports how many extensions poll the bridge: a count, or
// nil when the answer cannot be read (nothing answered, or junk: the
// caller must not call either "asleep" without BridgeAsleepNote).
var BridgePollers = func() *int { return nil }

// BridgeAsleepNote names why a nil poller count is not a nap: it returns
// SquatterNote when something answered unreadably, else "".
var BridgeAsleepNote = func() string { return "" }

// Tab is one owned tab. Adapter needed from handcium/tabdriver:
// Eval(script) (string, error) (the page value as JSON text), CDP(method,
// params) (any, error), Reload via the tab-level reload command (never
// cdp Page.reload: the extension refuses page work on a frozen tab),
// Close, ID.
type Tab interface {
	ID() int
	Eval(ctx context.Context, script string) (string, error)
	CDP(ctx context.Context, method string, params map[string]any) (any, error)
	Reload(ctx context.Context) error
	Close() error
}

// Driver opens tabs. Adapter needed from handcium/tabdriver: Claim opens
// a tab we own in a positive managed window ID and returns it with its window;
// Attach reattaches to a known tab id, erroring ErrTabClosed when gone;
// CloseTab closes one tab; TidyWindows removes empty shells we own.
type Driver interface {
	EnsureWindow(ctx context.Context) (windowID int, err error)
	Claim(ctx context.Context, url string, active bool, windowID int) (Tab, int, error)
	ActivateTab(ctx context.Context, tabID int) error
	Attach(ctx context.Context, tabID int) (Tab, error)
	CloseTab(ctx context.Context, tabID int) error
	TidyWindows(ctx context.Context) error
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[turn] "+format+"\n", args...)
}

func waitCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func isFrozen(err error) bool {
	return err != nil && strings.Contains(err.Error(), FrozenMarker)
}

// Flat collapses whitespace runs, for comparing what we typed with what
// landed (the composer adds newlines; a literal check fails on nothing).
func Flat(text string) string { return strings.Join(strings.Fields(text), " ") }

// Landed is whether the composer really holds the start of this message.
func Landed(text, draft string, take int) bool {
	if take <= 0 {
		take = 24
	}
	head := sysutil.TruncateRunes(Flat(text), take)
	return head != "" && strings.Contains(Flat(draft), head)
}

// Sample is one page picture: a sample is one round trip, so a busy page
// can never hand us half a picture.
type Sample struct {
	URL        string `json:"url"`
	Title      string `json:"title"`
	Composer   bool   `json:"composer"`
	Draft      string `json:"draft"`
	Stop       bool   `json:"stop"`
	Send       bool   `json:"send"`
	Streaming  bool   `json:"streaming"`
	Assistants int    `json:"assistants"`
	Fresh      bool   `json:"fresh"`
	Still      int    `json:"still"`
	Text       string `json:"text"`
}

// Record is the newest assistant sentence from the conversation record,
// normalised by the site: Done and Completion are the two facts the
// algorithm needs.
type Record struct {
	OK         bool
	Done       bool
	Completion string // "stated" or "unstated"
	Text       string
	MessageID  string
	Why        string
	Refs       map[string]string // source mark -> address, for Present
}

// Result is one wait's outcome. Outcome is one of completed, cancelled,
// stalled, unknown, unstated, bridge_asleep, bridge_unreadable. Done is
// false whenever the record did not state completion (unstated/stalled
// record returns), so no caller can read those as finished answers.
type Result struct {
	Outcome          string
	Text             string
	URL              string
	Source           string // "record" or "page"
	MessageID        string
	Note             string
	Seconds          float64
	WitnessedRunning bool
	Reloaded         bool
	Done             bool
	Limit            bool
}

// RecoveredTurn is the answer to a turn this process sent but never read.
type RecoveredTurn struct {
	Text    string
	Sent    string
	Minutes float64
}

// Conversation is a web chat we own, in a tab we opened.
type Conversation struct {
	Tab     Tab
	Site    *sites.Site
	Session string
	Driver  Driver
	// Patience holds this session's effort-level timing overrides by name
	// ("settle_hard_s", ...); empty means measured defaults stand.
	Patience map[string]float64
	ChatID   string
	// OpenedAt is when Open made this chat; zero for a chat joined later.
	OpenedAt time.Time
	// FirstSent is how the first message of a chat we opened begins: the proof,
	// when it is to be deleted, that the chat is ours.
	FirstSent string

	before int
	url    string
	refs   map[string]string
}

// BeforeCount is how many assistant containers existed at boot.
func (c *Conversation) BeforeCount() int { return c.before }

// Present is an answer as plain Markdown, with the sources of the last record.
func (c *Conversation) Present(text string) string { return sites.Present(text, c.refs) }

// URL is the page's current URL as last sampled.
func (c *Conversation) URL() string { return c.url }

// TabID is the owned tab's id.
func (c *Conversation) TabID() int {
	if c.Tab == nil {
		return 0
	}
	return c.Tab.ID()
}

func (c *Conversation) tuned(name string, def float64) float64 {
	if v, ok := c.Patience[name]; ok {
		return v
	}
	if c.Site != nil {
		var p *float64
		switch name {
		case "settle_s":
			p = c.Site.SettleS
		case "sample_s":
			p = c.Site.SampleS
		case "settle_hard_s":
			p = c.Site.SettleHardS
		case "send_confirm_s":
			p = c.Site.SendConfirmS
		case "freeze_s":
			p = c.Site.FreezeS
		case "boot_s":
			p = c.Site.BootS
		}
		if p != nil {
			return *p
		}
	}
	return def
}

func (c *Conversation) js(template string, values map[string]string) string {
	out := strings.ReplaceAll(template, "__COMPOSER__", c.Site.Composer)
	for k, v := range values {
		out = strings.ReplaceAll(out, "__"+strings.ToUpper(k)+"__", v)
	}
	return out
}

func siteOrDefault(site *sites.Site) *sites.Site {
	if site != nil {
		return site
	}
	s, _ := sites.Get("")
	return s
}

// Open is a brand-new chat in a tab we own, in this session's leased
// window (one window per helper, cap 2, allocated by the extension):
// shown once, unfocused, which is the only thing that stops Dia
// parking it forever. No fallback: a claim can run even if its answer is lost,
// and omitting the window would target the user's current browser window.
func Open(ctx context.Context, driver Driver, site *sites.Site, session string, active bool) (*Conversation, error) {
	site = siteOrDefault(site)
	if driver == nil {
		return nil, turnErr("no tab driver wired")
	}
	win, err := driver.EnsureWindow(ctx)
	if err != nil {
		return nil, err
	}
	if win <= 0 {
		return nil, turnErr("no managed window was confirmed")
	}
	tab, claimedWin, err := driver.Claim(ctx, site.Home, active, win)
	if err != nil {
		return nil, err
	}
	if tab == nil || tab.ID() <= 0 || claimedWin != win {
		return nil, turnErr("claim did not confirm a tab in the managed window")
	}
	if !active {
		if err := driver.ActivateTab(ctx, tab.ID()); err != nil {
			releaseClaimed(tab)
			return nil, err
		}
	}
	conv := &Conversation{Tab: tab, Site: site, Session: session, Driver: driver, OpenedAt: time.Now()}
	if err := conv.Boot(ctx, 0); err != nil {
		releaseClaimed(tab)
		return nil, err
	}
	if conv.ChatID != "" {
		releaseClaimed(tab)
		return nil, turnErr("%s opened an existing chat instead of a new one; nothing was typed", site.Host())
	}
	return conv, nil
}

// releaseClaimed gives back the tab Open just claimed when the open stops
// early. The claim holds one of a helper's two leased window slots from
// Claim onwards, and a nil Conversation leaves the caller nothing to close,
// so the tab is released here or its slot is lost for the session's life.
// Only the claimed tab is touched; a failed release is logged and never
// masks the error that stopped the open.
func releaseClaimed(tab Tab) {
	if tab == nil {
		return
	}
	if err := tab.Close(); err != nil {
		logf("open stopped after claim; releasing tab %d: %v", tab.ID(), err)
	}
}

// Attach reattaches to a tab opened earlier, for a later turn. It errors
// when the tab is gone; the caller decides whether to open a new chat.
func Attach(ctx context.Context, driver Driver, tabID int, limitS float64, site *sites.Site, session string) (*Conversation, error) {
	site = siteOrDefault(site)
	if driver == nil {
		return nil, turnErr("no tab driver wired")
	}
	tab, err := driver.Attach(ctx, tabID)
	if err != nil {
		return nil, err
	}
	conv := &Conversation{Tab: tab, Site: site, Session: session, Driver: driver}
	if err := conv.Boot(ctx, limitS); err != nil {
		return nil, err
	}
	return conv, nil
}

// Boot waits for the composer, then remembers the page as it stands.
func (c *Conversation) Boot(ctx context.Context, limitS float64) error {
	if limitS <= 0 {
		limitS = c.tuned("boot_s", BootS)
	}
	if err := c.awaitComposer(ctx, limitS); err != nil {
		return err
	}
	state, err := c.Settled(ctx)
	if err != nil {
		return err
	}
	if state.URL != "" {
		c.url = state.URL
		if id := c.Site.ConversationIn(state.URL); id != "" {
			c.ChatID = id
		}
	}
	c.before = state.Assistants
	return nil
}

// Wake reloads a parked tab. Deliberately dumb: the caller owns the retry.
func (c *Conversation) Wake(ctx context.Context, settleS float64) bool {
	if err := c.Tab.Reload(ctx); err != nil {
		logf("wake: the tab would not reload (%v)", err)
		Stuck.Note(c.Session, "reload", false, sysutil.TruncateRunes(err.Error(), 160))
		return false
	}
	Stuck.Note(c.Session, "reload", true, "")
	if settleS > 0 {
		_ = waitCtx(ctx, time.Duration(settleS*float64(time.Second)))
	}
	return true
}

// Sample is this page's own state, one round trip.
func (c *Conversation) Sample(ctx context.Context) (Sample, error) {
	raw, err := c.Tab.Eval(ctx, c.js(c.Site.Sample, map[string]string{
		"before": fmt.Sprint(c.before),
	}))
	if err != nil {
		return Sample{}, err
	}
	var s Sample
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &s); err != nil {
		return Sample{}, fmt.Errorf("sample was not JSON: %w", err)
	}
	return s, nil
}

// Settled wakes the tab once if the browser parked it, then samples.
func (c *Conversation) Settled(ctx context.Context) (Sample, error) {
	s, err := c.Sample(ctx)
	if err == nil {
		return s, nil
	}
	if !isFrozen(err) || !c.Wake(ctx, wakeSettleS) {
		return Sample{}, err
	}
	return c.Sample(ctx)
}

// ChatTitle is the conversation title from the page itself. Empty is a
// real answer (a brand-new chat), not an error.
func (c *Conversation) ChatTitle(ctx context.Context) string {
	s, err := c.Settled(ctx)
	if err != nil {
		// Python samples directly here; a frozen failure is "".
		s2, err2 := c.Sample(ctx)
		if err2 != nil {
			return ""
		}
		s = s2
	}
	return sysutil.TruncateRunes(s.Title, 1024)
}

func completionOf(site *sites.Site) string {
	if site != nil && !site.StatesCompletion {
		return "unstated"
	}
	return "stated"
}

// RecordState is the newest assistant sentence from the record. No record
// script means ok=false with the reason: page text after the hard settle
// is the answer then, and no turn may be called finished by a record the
// site does not have.
func (c *Conversation) RecordState(ctx context.Context) Record {
	if c.Site.Record == "" {
		return Record{OK: false, Why: "this site has no conversation record", Done: false, Completion: completionOf(c.Site)}
	}
	raw, err := c.Tab.Eval(ctx, c.Site.Record)
	if err != nil {
		return Record{OK: false, Why: err.Error(), Done: false, Completion: completionOf(c.Site)}
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = "{}"
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return Record{OK: false, Why: err.Error(), Done: false, Completion: completionOf(c.Site)}
	}
	norm := c.Site.Normalise(rec)
	out := Record{Completion: completionOf(c.Site)}
	if b, ok := norm["ok"].(bool); ok {
		out.OK = b
	}
	if b, ok := norm["done"].(bool); ok {
		out.Done = b
	}
	if s, ok := norm["completion"].(string); ok {
		out.Completion = s
	}
	if s, ok := norm["text"].(string); ok {
		out.Text = s
	}
	if s, ok := norm["messageId"].(string); ok {
		out.MessageID = s
	}
	if s, ok := norm["why"].(string); ok {
		out.Why = s
	}
	if m, ok := norm["refs"].(map[string]any); ok {
		out.Refs = make(map[string]string, len(m))
		for k, v := range m {
			out.Refs[k], _ = v.(string)
		}
		c.refs = out.Refs
	}
	return out
}

// errUnsent: the whole message is still in the box, so surely nothing was sent.
var errUnsent = turnErr("the message never left the page; no turn started")

var errNotNew = errors.New("the site opened an existing chat instead of a new one; nothing was typed")

func (c *Conversation) awaitComposer(ctx context.Context, limitS float64) error {
	deadline := time.Now().Add(time.Duration(limitS * float64(time.Second)))
	wakes := 2
	tick := time.NewTicker(composerPollEvery)
	defer tick.Stop()
	try := func() (bool, error) {
		s, err := c.Sample(ctx)
		if err != nil {
			return false, err
		}
		if s.Composer {
			// Before anything is cleared: a draft in an existing chat is a person's.
			if !c.OpenedAt.IsZero() && c.Site.ConversationIn(s.URL) != "" {
				return false, errNotNew
			}
			if c.Site.Clear != "" {
				_, _ = c.Tab.Eval(ctx, c.js(c.Site.Clear, nil))
			}
			return true, nil
		}
		return false, nil
	}
	for {
		done, err := try()
		if done {
			return nil
		}
		if err != nil {
			if errors.Is(err, ErrBridgeUnavailable) || errors.Is(err, ErrTabClosed) || errors.Is(err, errNotNew) {
				return err
			}
			if isFrozen(err) {
				if wakes <= 0 {
					return turnErr("the browser kept this tab frozen after two reloads; bring the tab to the front once, then send again")
				}
				wakes--
				c.Wake(ctx, 0)
				if ext := time.Now().Add(composerWakeExtend); ext.After(deadline) {
					deadline = ext
				}
			}
		}
		if time.Now().After(deadline) {
			return turnErr("the composer never appeared; is the tab logged in?")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// ---- writing ----------------------------------------------------------------

type typeResult struct {
	OK    bool   `json:"ok"`
	Why   string `json:"why"`
	Draft string `json:"draft"`
}

// Send types, submits, then proves the page took it.
func (c *Conversation) Send(ctx context.Context, text string) error {
	textJSON, _ := json.Marshal(text)
	raw, err := c.Tab.Eval(ctx, c.js(c.Site.Type, map[string]string{"text": string(textJSON)}))
	if err != nil {
		return err
	}
	var res typeResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &res); err != nil {
		return turnErr("the page would not take the message: bad reply")
	}
	if !res.OK {
		return turnErr("the page would not take the message: %s", res.Why)
	}
	if !Landed(text, res.Draft, 24) {
		// Some editors take text only from the browser's input channel;
		// insertText lands the same string. Never typed twice.
		draft, err := c.typeByCDP(ctx, text)
		if err != nil {
			return err
		}
		if !Landed(text, draft, 24) {
			return turnErr("the text did not land in the composer")
		}
	}
	clicked := false
	sendTick := time.NewTicker(sendPollEvery)
	defer sendTick.Stop()
	for i := 0; i < 40 && !clicked; i++ {
		out, err := c.Tab.Eval(ctx, c.js(c.Site.Send, nil))
		if err != nil {
			return err
		}
		var o struct {
			OK bool `json:"ok"`
		}
		_ = json.Unmarshal([]byte(strings.TrimSpace(out)), &o)
		if o.OK {
			clicked = true
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sendTick.C:
		}
	}
	sendTick.Stop()
	if !clicked {
		if err := c.pressEnterKeys(ctx); err != nil {
			return err
		}
	}
	return c.confirmSent(ctx, text)
}

// confirmSent waits for the turn to start. A page still busy with itself can
// swallow the click; as long as the whole message is still in the box nothing
// was sent, so clicking again cannot send it twice.
func (c *Conversation) confirmSent(ctx context.Context, text string) error {
	clicks, lastClick := 0, time.Now()
	deadline := time.Now().Add(time.Duration(c.tuned("send_confirm_s", SendConfirmS) * float64(time.Second)))
	interval := sampleInterval(c)
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		s, err := c.Sample(ctx)
		if err != nil {
			return err
		}
		if c.running(s) {
			return nil
		}
		if clicks < 3 && time.Since(lastClick) >= resendAfter && Landed(text, s.Draft, 0) {
			clicks, lastClick = clicks+1, time.Now()
			logf("the message is still in the box; clicking send again (%d)", clicks)
			if _, err := c.Tab.Eval(ctx, c.js(c.Site.Send, nil)); err != nil {
				return err
			}
		}
		if time.Now().After(deadline) {
			if text != "" && Landed(text, s.Draft, 0) {
				return errUnsent
			}
			return turnErr("the message never left the page; no turn started")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func (c *Conversation) typeByCDP(ctx context.Context, text string) (string, error) {
	_, _ = c.Tab.Eval(ctx, "(() => { const e = "+c.Site.Composer+"; if (e) { e.focus(); } return !!e; })()")
	if _, err := c.Tab.CDP(ctx, "Input.insertText", map[string]any{"text": text}); err != nil {
		return "", err
	}
	s, err := c.Sample(ctx)
	if err != nil {
		return "", err
	}
	return s.Draft, nil
}

// running is whether a sample shows a turn in flight: Stop up, a new
// answer, or a new conversation id in the URL (the site's own pattern).
func (c *Conversation) running(s Sample) bool {
	prev := c.ChatID
	if prev == "" && c.url != "" {
		prev = c.Site.ConversationIn(c.url)
	}
	found := c.Site.ConversationIn(s.URL)
	newChat := found != "" && found != prev
	if found != "" {
		c.ChatID = found
	}
	return s.Stop || s.Assistants > c.before || newChat
}

func (c *Conversation) pressEnterKeys(ctx context.Context) error {
	for _, kind := range []string{"keyDown", "keyUp"} {
		if _, err := c.Tab.CDP(ctx, "Input.dispatchKeyEvent", map[string]any{
			"type": kind, "key": "Enter", "code": "Enter",
			"windowsVirtualKeyCode": 13, "nativeVirtualKeyCode": 13,
		}); err != nil {
			return turnErr("could not press Enter: %T: %v", err, err)
		}
	}
	return nil
}

// PressEnter submits with a real Enter and confirms the turn started.
func (c *Conversation) PressEnter(ctx context.Context) error {
	if err := c.pressEnterKeys(ctx); err != nil {
		return err
	}
	return c.confirmSent(ctx, "")
}

func (c *Conversation) tidy(ctx context.Context) {
	if c.Site.Clear == "" {
		return
	}
	_, _ = c.Tab.Eval(ctx, c.js(c.Site.Clear, nil))
}

// ---- waiting ----------------------------------------------------------------

// WaitOptions carries one wait's inputs. Base is the record before sending.
type WaitOptions struct {
	Baseline   string
	LimitS     float64
	Progress   func(text string)
	ShouldStop func() bool
	Base       Record
}

func freshRecord(msg, base Record) bool {
	if !msg.OK {
		return false
	}
	if base.MessageID != "" && msg.MessageID != "" {
		return msg.MessageID != base.MessageID
	}
	return strings.TrimSpace(msg.Text) != strings.TrimSpace(base.Text)
}

// sampleInterval is the tuned sample cadence, floored so a zero override
// can never panic a ticker (Python sleep(0) merely raced).
func sampleInterval(c *Conversation) time.Duration {
	d := time.Duration(c.tuned("sample_s", SampleS) * float64(time.Second))
	if d <= 0 {
		d = time.Duration(SampleS * float64(time.Second))
	}
	return d
}

// stopRequested folds context cancellation and the caller's should-stop
// (the loop's cancel event) into Python's single should_stop check.
func stopRequested(ctx context.Context, shouldStop func() bool) bool {
	if ctx.Err() != nil {
		return true
	}
	return shouldStop != nil && shouldStop()
}

// Wait waits for this turn to really end and returns its text. The page is
// the liveness signal; the record is the truth, asked late and rarely,
// once the page has gone quiet, and while the page holds no text at all.
// `unknown` is a real outcome; a timeout is never dressed as success.
func (c *Conversation) Wait(ctx context.Context, opts WaitOptions) (Result, error) {
	started := time.Now()
	elapsed := func() float64 { return sysutil.Round1(time.Since(started).Seconds()) }
	lastText := ""
	var stillSince, asleepSince *time.Time
	sawRunning, changed, reloaded := false, false, false
	base := opts.Base
	lastRecordAt := time.Time{}
	lastSample := Sample{}
	haveSample := false
	wakes := 2

	finish := func(r Result) (Result, error) {
		r.Seconds = elapsed()
		r.WitnessedRunning = sawRunning
		r.Reloaded = reloaded
		return r, nil
	}

	interval := sampleInterval(c)
	tick := time.NewTicker(interval)
	defer tick.Stop()
	heartbeat := time.NewTicker(heartbeatEvery)
	defer heartbeat.Stop()
	limit := opts.LimitS
	if limit <= 0 {
		limit = 900
	}

	for time.Since(started) < time.Duration(limit*float64(time.Second)) {
		if stopRequested(ctx, opts.ShouldStop) {
			c.tidy(ctx)
			return finish(Result{Outcome: "cancelled", Text: lastText})
		}
		if pollers := BridgePollers(); pollers == nil || *pollers == 0 {
			now := time.Now()
			if asleepSince == nil {
				asleepSince = &now
			}
			if now.Sub(*asleepSince) >= asleepAfter {
				// Only a readable pollers:0 is a nap; nil asks the note.
				note := ""
				if pollers == nil {
					note = BridgeAsleepNote()
				}
				if note == SquatterNote {
					return finish(Result{Outcome: "bridge_unreadable", Note: note, Text: lastText})
				}
				return finish(Result{Outcome: "bridge_asleep", Text: lastText})
			}
			select {
			case <-ctx.Done():
				c.tidy(ctx)
				return finish(Result{Outcome: "cancelled", Text: lastText})
			case <-time.After(bridgeHealthEvery):
			}
			continue
		}
		asleepSince = nil

		s, err := c.Sample(ctx)
		if err != nil {
			if isFrozen(err) {
				if wakes <= 0 {
					return Result{}, turnErr("the browser kept this tab frozen after two reloads; bring the tab to the front once, then send again")
				}
				wakes--
				if c.Wake(ctx, wakeSettleS) {
					continue
				}
			}
			return Result{}, err
		}
		lastSample, haveSample = s, true
		text := s.Text
		if s.Stop {
			sawRunning = true
		}
		progress := opts.Progress

		// A page that never paints the answer: ask the record on the
		// ordinary cadence for a finished turn.
		if strings.TrimSpace(text) == "" && time.Since(lastRecordAt) >= RecordEvery {
			lastRecordAt = time.Now()
			msg := c.RecordState(ctx)
			if freshRecord(msg, base) && msg.Done && strings.TrimSpace(msg.Text) != "" {
				if progress != nil {
					progress(msg.Text)
				}
				c.tidy(ctx)
				c.before = s.Assistants
				Stuck.Clear(c.Session)
				return finish(Result{Outcome: "completed", Text: msg.Text, URL: s.URL,
					Source: "record", MessageID: msg.MessageID, Done: true})
			}
		}

		if text != "" && text != opts.Baseline {
			changed = true
		}
		if strings.TrimSpace(text) != "" && text != lastText {
			stillSince = nil
			if progress != nil {
				progress(text)
			}
		} else if strings.TrimSpace(text) != "" && (changed || sawRunning) {
			now := time.Now()
			if stillSince == nil {
				stillSince = &now
			}
			stableFor := now.Sub(*stillSince)
			if stableFor >= RecordAfter && time.Since(lastRecordAt) >= RecordEvery {
				lastRecordAt = time.Now()
				msg := c.RecordState(ctx)
				if freshRecord(msg, base) && msg.Done && strings.TrimSpace(msg.Text) != "" {
					if progress != nil {
						progress(msg.Text)
					}
					c.tidy(ctx)
					c.before = s.Assistants
					Stuck.Clear(c.Session)
					return finish(Result{Outcome: "completed", Text: msg.Text, URL: s.URL,
						Source: "record", MessageID: msg.MessageID, Done: true})
				}
				if freshRecord(msg, base) && msg.Completion == "unstated" && strings.TrimSpace(msg.Text) != "" {
					// The record answers but states no completion (a site
					// with no finish field): its own honest state, not a
					// false finish and not a 45s hard-settle wait.
					if progress != nil {
						progress(msg.Text)
					}
					c.tidy(ctx)
					c.before = s.Assistants
					Stuck.Clear(c.Session)
					return finish(Result{Outcome: "unstated", Text: msg.Text, URL: s.URL,
						Source: "record", MessageID: msg.MessageID, Done: false})
				}
			}
			// A page that shows it is still working (a web search between two
			// paragraphs) is quiet, not finished: it gets the long patience.
			patience := c.tuned("settle_hard_s", SettleHardS)
			if c.Site.StatesCompletion && (s.Stop || s.Streaming) {
				patience = max(patience, c.tuned("freeze_s", FreezeS))
			}
			if stableFor >= time.Duration(patience*float64(time.Second)) {
				msg := c.RecordState(ctx)
				if freshRecord(msg, base) && msg.Done && strings.TrimSpace(msg.Text) != "" {
					if progress != nil {
						progress(msg.Text)
					}
					c.tidy(ctx)
					c.before = s.Assistants
					Stuck.Clear(c.Session)
					return finish(Result{Outcome: "completed", Text: msg.Text, URL: s.URL,
						Source: "record", MessageID: msg.MessageID, Done: true})
				}
				if freshRecord(msg, base) && !msg.Done {
					partial := strings.TrimSpace(msg.Text)
					unstated := msg.Completion == "unstated"
					why := "says this turn has not finished"
					if unstated {
						why = "does not state completion"
					}
					logf("the record answered after %.0fs of a settled page and %s; returning its text as unfinished, not the page's", stableFor.Seconds(), why)
					c.tidy(ctx)
					c.before = s.Assistants
					outcome := "stalled"
					if unstated {
						Stuck.Clear(c.Session)
						outcome = "unstated"
					} else {
						Stuck.GiveUp(c.Session, "the record says the turn has not finished")
					}
					return finish(Result{Outcome: outcome, Text: partial, URL: s.URL,
						Source: "record", Done: false})
				}
				logf("the record never confirmed the turn after %.0fs of a settled page; taking the page's own text", stableFor.Seconds())
				c.tidy(ctx)
				c.before = s.Assistants
				Stuck.Clear(c.Session)
				return finish(Result{Outcome: "completed", Text: text, URL: s.URL,
					Source: "page", Done: true})
			}
		} else if strings.TrimSpace(text) == "" && !reloaded &&
			float64(s.Still) >= c.tuned("freeze_s", FreezeS) {
			// Still, empty, unmoved: ask the record, then reload once.
			msg := c.RecordState(ctx)
			if freshRecord(msg, base) && msg.Done && strings.TrimSpace(msg.Text) != "" {
				if progress != nil {
					progress(msg.Text)
				}
				c.tidy(ctx)
				c.before = s.Assistants
				Stuck.Clear(c.Session)
				r := Result{Outcome: "completed", Text: msg.Text, URL: s.URL,
					Source: "record", MessageID: msg.MessageID, Done: true}
				r.Reloaded = false
				r.Seconds = elapsed()
				r.WitnessedRunning = sawRunning
				return r, nil
			}
			logf("page frozen for %ds with an empty answer; reloading once", s.Still)
			reloaded = true
			if _, err := c.Tab.CDP(ctx, "Page.reload", map[string]any{"ignoreCache": false}); err != nil {
				return Result{}, err
			}
			deadline := time.Now().Add(reloadWait)
			for time.Now().Before(deadline) {
				if err := waitCtx(ctx, reloadPollEvery); err != nil {
					return Result{}, err
				}
				if s2, err := c.Sample(ctx); err == nil && s2.Composer {
					break
				}
			}
			after, err := c.Sample(ctx)
			if err != nil {
				return Result{}, err
			}
			if after.Assistants > c.before && strings.TrimSpace(after.Text) != "" {
				if progress != nil {
					progress(after.Text)
				}
				c.tidy(ctx)
				c.before = after.Assistants
				Stuck.Clear(c.Session)
				return finish(Result{Outcome: "completed", Text: after.Text, URL: after.URL, Done: true})
			}
			c.tidy(ctx)
			Stuck.GiveUp(c.Session, "the page went still with an empty answer")
			return finish(Result{Outcome: "stalled", Text: "", URL: after.URL})
		}
		// A wait whose page has not moved still owes the client a sign of
		// life: on the heartbeat cadence, report the elapsed seconds and
		// the unchanged state. A repainting page speaks for itself on the
		// text-change path, which this never touches.
		if text == lastText {
			select {
			case <-heartbeat.C:
				if progress != nil {
					progress(fmt.Sprintf("still waiting: %.0fs elapsed, the page has not changed", elapsed()))
				}
			default:
			}
		}
		lastText = text
		select {
		case <-ctx.Done():
			c.tidy(ctx)
			return finish(Result{Outcome: "cancelled", Text: lastText})
		case <-tick.C:
		}
	}

	c.tidy(ctx)
	outcome := "unknown"
	if sawRunning || changed {
		outcome = "stalled"
	}
	Stuck.GiveUp(c.Session, fmt.Sprintf("ran out of time (%s)", outcome))
	url := c.url
	if haveSample {
		url = lastSample.URL
	} else if s, err := c.Settled(ctx); err == nil && s.URL != "" {
		url = s.URL
	}
	return finish(Result{Outcome: outcome, Text: lastText, URL: url})
}

// LimitNotice is an account's own notice as the whole reply.
var LimitNotice = regexp.MustCompile(`(?is)^\W*you(?:'ve|’ve| have) (?:hit|reached) (?:your|the) .{0,60}limit.{0,200}$`)

// Ask sends one message, then waits for this turn's answer. A cooldown the
// account itself asked for is respected before anything is typed.
func (c *Conversation) Ask(ctx context.Context, text string, limitS float64, progress func(string), shouldStop func() bool) (Result, error) {
	if limitS <= 0 {
		limitS = 900
	}
	if blocked := Pacer.Blocked(c.Site.ID); blocked != "" {
		return Result{}, turnErr("%s", blocked)
	}
	base := c.RecordState(ctx)
	settled, err := c.Settled(ctx)
	if err != nil {
		return Result{}, err
	}
	baseline := settled.Text
	Pacer.Record("turn", c.Site.ID)
	var baseID *string
	if base.OK && base.MessageID != "" {
		id := base.MessageID
		baseID = &id
	}
	tabID := c.TabID()
	now := float64(time.Now().UnixMicro()) / 1e6
	ReceiptWrite(Receipt{At: now, Site: c.Site.ID, URL: c.url, Tab: &tabID,
		MessageID: baseID, Sent: core.Snippet(text, 400)}, c.Site.ID, c.Session)
	if err := c.Send(ctx, text); err != nil {
		if errors.Is(err, errUnsent) {
			ReceiptClear(c.Site.ID, c.Session) // no answer can come, so the tab may close
		}
		return Result{}, err
	}
	if !c.OpenedAt.IsZero() && c.FirstSent == "" {
		c.FirstSent = sysutil.TruncateRunes(Flat(text), 160)
	}
	if s, err := c.Settled(ctx); err == nil && s.URL != "" {
		c.url = s.URL
	}
	ReceiptWrite(Receipt{At: float64(time.Now().UnixMicro()) / 1e6, Site: c.Site.ID, URL: c.url,
		MessageID: baseID, Sent: core.Snippet(text, 400)}, c.Site.ID, c.Session)
	result, err := c.Wait(ctx, WaitOptions{
		Baseline: baseline, LimitS: limitS, Progress: progress,
		ShouldStop: shouldStop, Base: base,
	})
	if err != nil {
		return Result{}, err
	}
	if result.Outcome == "completed" || result.Outcome == "cancelled" {
		ReceiptClear(c.Site.ID, c.Session)
	}
	// A finished reply may talk about limits, or ask for a search about them. It
	// is the account's own notice only when that is all it says.
	answered := result.Source == "record" && result.Done
	if (!answered || LimitNotice.MatchString(result.Text)) && Pacer.NoteLimit(result.Text, c.Site.ID) {
		result.Limit = true
	}
	return result, nil
}

// Recovered is the answer to a turn this process sent but never got to
// read: the receipt names this tab (or URL) and the record holds a
// finished message newer than the one that was there when we sent.
func (c *Conversation) Recovered(ctx context.Context) (*RecoveredTurn, error) {
	data := ReceiptRead(c.Site.ID, c.Session)
	if data == nil {
		return nil, nil
	}
	sameTab := data.Tab != nil && *data.Tab == c.TabID()
	sameURL := c.url != "" && data.URL == c.url
	if !sameTab && !sameURL {
		return nil, nil
	}
	msg := c.RecordState(ctx)
	if !msg.Done {
		return nil, nil
	}
	if data.MessageID != nil && msg.MessageID == *data.MessageID {
		return nil, nil
	}
	text := strings.TrimSpace(msg.Text)
	if text == "" {
		return nil, nil
	}
	ReceiptClear(c.Site.ID, c.Session)
	minutes := sysutil.Round1((float64(time.Now().UnixMicro())/1e6 - data.At) / 60)
	return &RecoveredTurn{Text: text, Sent: data.Sent, Minutes: minutes}, nil
}

// Stop presses the page's own Stop, for a cancelled turn. False means
// this site has no stop control, or it refused: the page may keep
// generating into a tab nobody reads, and cancel returns at once.
func (c *Conversation) Stop(ctx context.Context) bool {
	if c.Site.Stop == "" {
		return false
	}
	raw, err := c.Tab.Eval(ctx, c.js(c.Site.Stop, nil))
	if err != nil {
		return false
	}
	var o struct {
		OK bool `json:"ok"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(raw)), &o) != nil {
		return false
	}
	return o.OK
}

// jsString is s as a JavaScript string literal.
func jsString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// DeleteChat removes one chat from the account, refusing any made before
// after or not beginning with sent. The page answers for the result; nothing is assumed deleted.
func (c *Conversation) DeleteChat(ctx context.Context, id, sent string, after time.Time) error {
	if after.Unix() <= 0 || strings.TrimSpace(sent) == "" {
		return turnErr("there is no proof that this chat is ours")
	}
	if c.Site.Delete == "" {
		return turnErr("deleting a chat is not supported on %s", c.Site.Host())
	}
	raw, err := c.Tab.Eval(ctx, c.js(c.Site.Delete, map[string]string{
		"chat": strconv.Quote(id), "sent": jsString(sent), "after": strconv.FormatInt(after.Unix(), 10),
	}))
	if err != nil {
		return err
	}
	var got struct {
		OK  bool   `json:"ok"`
		Why string `json:"why"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &got); err != nil {
		return fmt.Errorf("the page's answer was not JSON: %w", err)
	}
	if !got.OK {
		return turnErr("%s", got.Why)
	}
	return nil
}

// Close closes this chat's tab, then any empty shell we are responsible
// for (Dia answers a closed last tab with a start page, not a closed
// window: the tidy pass is what stops the window leak).
func (c *Conversation) Close(ctx context.Context) {
	_ = c.Tab.Close()
	if c.Driver != nil {
		_ = c.Driver.TidyWindows(ctx)
	}
}
