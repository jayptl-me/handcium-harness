package browserdriver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jayptl-me/handcium-harness/turn"
)

// Stub is the ONE concrete browser driver for UNIT 1: a fake page store, no
// real browser. It exists to prove the seam — the int-ID registry, the
// faked window semantics, the turn.Tab/models.Tab adapters, and the
// BridgePollers wiring (PLAN.md §3.1–3.3) — against turn's real algorithm.
// The real drivers (rod, the user's Chrome via chromedp, playwright-go)
// land behind this same Browser interface in later units.
type Stub struct {
	mu        sync.Mutex
	profile   string
	started   bool
	headed    bool
	streamFor time.Duration

	nextID int
	tabs   map[int]*stubTab

	// turn.BridgePollers / BridgeAsleepNote values this stub wired at
	// Start, restored at Stop so tests stay hermetic.
	prevPollers func() *int
	prevNote    func() string
}

// Option configures a Stub.
type Option func(*Stub)

// WithStreamDelay makes the stub's pages stream (Stop up, assistant text
// changing every sample) for d after Send, then settle into the finished
// answer. It is the fixture for the >20s Wait contract test.
func WithStreamDelay(d time.Duration) Option {
	return func(s *Stub) { s.streamFor = d }
}

// NewStub returns a stub Browser keyed to profileDir ("" → "stub-profile").
func NewStub(profileDir string, opts ...Option) *Stub {
	s := &Stub{profile: profileDir, tabs: map[int]*stubTab{}}
	if s.profile == "" {
		s.profile = "stub-profile"
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Start marks the browser alive and wires turn.BridgePollers /
// turn.BridgeAsleepNote to this stub (PLAN.md §3.3: unwired, every long
// turn returns bridge_asleep after ~20s). The previous values are saved
// and restored by Stop. A second Start is an error.
func (s *Stub) Start(ctx context.Context, headed bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return errors.New("browserdriver: stub already started")
	}
	s.started, s.headed = true, headed
	s.prevPollers, s.prevNote = turn.BridgePollers, turn.BridgeAsleepNote
	turn.BridgeAsleepNote = func() string { return "" }
	turn.BridgePollers = func() *int {
		s.mu.Lock()
		alive := s.started
		s.mu.Unlock()
		if !alive {
			zero := 0
			return &zero
		}
		one := 1
		return &one
	}
	return nil
}

// Stop drops the fake browser's pages and restores the bridge seams.
// Stopping a never-started stub is an error.
func (s *Stub) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started {
		return errors.New("browserdriver: stub not started")
	}
	s.started = false
	s.tabs = map[int]*stubTab{}
	if s.prevPollers != nil {
		turn.BridgePollers = s.prevPollers
	}
	if s.prevNote != nil {
		turn.BridgeAsleepNote = s.prevNote
	}
	s.prevPollers, s.prevNote = nil, nil
	return nil
}

// Driver returns the stub as a turn.Driver (itself: it carries the registry).
func (s *Stub) Driver() turn.Driver { return s }

// ProfileDir is the profile directory the stub was keyed to.
func (s *Stub) ProfileDir() string { return s.profile }

// Headed reports whether Start was called headed. The cross-restart
// continuity test (§3.2) uses it later; the stub keeps it honest now.
func (s *Stub) Headed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.headed
}

var (
	errNotStarted = errors.New("browserdriver: stub not started")
)

// ---- turn.Driver: faked window semantics (PLAN.md §3.1) --------------------

// EnsureWindow fakes the window: there is exactly one implicit window (0).
func (s *Stub) EnsureWindow(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started {
		return 0, errNotStarted
	}
	return 0, nil
}

// Claim opens a new fake page at url and registers it under the next int
// id (1-based; 0 is never a real tab). windowID is passed through
// unchanged, as the Dia driver does.
func (s *Stub) Claim(ctx context.Context, url string, active bool, windowID int) (turn.Tab, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started {
		return nil, 0, errNotStarted
	}
	s.nextID++
	id := s.nextID
	tab := &stubTab{
		id:        id,
		url:       "https://fixture.example/",
		before:    0,
		answer:    "fixture answer",
		streamFor: s.streamFor,
	}
	if url != "" {
		tab.url = url
	}
	s.tabs[id] = tab
	return tab, windowID, nil
}

// ActivateTab is a faked no-op: the stub has no windows to activate.
func (s *Stub) ActivateTab(ctx context.Context, tabID int) error {
	return ctx.Err()
}

// Attach returns the registered tab, or ErrTabClosed when it is gone
// (or id 0, which is never a real tab).
func (s *Stub) Attach(ctx context.Context, tabID int) (turn.Tab, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started {
		return nil, errNotStarted
	}
	tab, ok := s.tabs[tabID]
	if !ok {
		return nil, fmt.Errorf("%w: tab %d", turn.ErrTabClosed, tabID)
	}
	return tab, nil
}

// CloseTab removes the tab from the registry. Closing an unknown tab
// errors, so a double close cannot pass silently.
func (s *Stub) CloseTab(ctx context.Context, tabID int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started {
		return errNotStarted
	}
	if _, ok := s.tabs[tabID]; !ok {
		return fmt.Errorf("%w: tab %d", turn.ErrTabClosed, tabID)
	}
	delete(s.tabs, tabID)
	return nil
}

// TidyWindows is a faked no-op: there are no empty shells to remove.
func (s *Stub) TidyWindows(ctx context.Context) error { return ctx.Err() }

// ---- turn.Tab: the fake page store ------------------------------------------

type stubTab struct {
	mu        sync.Mutex
	id        int
	url       string
	draft     string
	before    int
	assistants int
	text      string
	answer    string
	sentAt    time.Time
	streamFor time.Duration
	streamN   int
}

// ID is the registry int id.
func (t *stubTab) ID() int { return t.id }

// Close marks the page closed (the registry entry is CloseTab's job;
// Tab.Close only drops this handle's page state).
func (t *stubTab) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.text = ""
	return nil
}

// Reload resets the page to its booted state (no answer yet).
func (t *stubTab) Reload(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.draft, t.text, t.assistants = "", "", 0
	t.sentAt = time.Time{}
	return nil
}

// Eval dispatches on the fixture script markers and returns the page value
// as JSON text (the turn.Tab contract). The turn engine substitutes the
// __TEXT__/__BEFORE__/__COMPOSER__ placeholders before calling; the stub
// reads its answers from the page store instead of parsing them out.
func (t *stubTab) Eval(ctx context.Context, script string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case strings.Contains(script, "FIXTURE_SAMPLE"):
		return t.sampleJSONLocked(), nil
	case strings.Contains(script, "FIXTURE_TYPE"):
		t.draft = typedText(script)
		return marshalJSON(map[string]any{"ok": true, "draft": t.draft}), nil
	case strings.Contains(script, "FIXTURE_SEND"):
		t.sentAt = time.Now()
		t.streamN = 0
		return `{"ok":true}`, nil
	case strings.Contains(script, "FIXTURE_RECORD"):
		return t.recordJSONLocked(), nil
	case strings.Contains(script, "FIXTURE_STOP"):
		return `{"ok":true}`, nil
	case strings.Contains(script, "FIXTURE_CLEAR"):
		t.draft = ""
		return marshalJSON(t.draft), nil
	default:
		// The generic sample shape (composer/assistants/text) for any
		// other script: keeps Eval a JSON-text function by construction.
		return t.sampleJSONLocked(), nil
	}
}

// CDP is a no-op in the fake store: insertText already landed via
// FIXTURE_TYPE, and the frozen-reload path is never exercised here.
func (t *stubTab) CDP(ctx context.Context, method string, params map[string]any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, nil
}

// sampleJSONLocked renders the turn.Sample shape as JSON text. While the
// stream window is open the text changes every sample (so Wait's stable
// timer keeps resetting); once it closes the finished answer stands.
func (t *stubTab) sampleJSONLocked() string {
	streaming := !t.sentAt.IsZero() && time.Since(t.sentAt) < t.streamFor
	var text string
	switch {
	case streaming:
		t.streamN++
		text = fmt.Sprintf("streaming…%d", t.streamN)
	case !t.sentAt.IsZero():
		text = t.answer
		t.assistants = 1
	default:
		text = ""
	}
	return marshalJSON(map[string]any{
		"url":        t.url,
		"title":      "Fixture",
		"composer":   true,
		"draft":      t.draft,
		"stop":       streaming,
		"send":       !streaming && t.sentAt.IsZero(),
		"streaming":  streaming,
		"assistants": t.assistants,
		"fresh":      t.assistants > t.before,
		"still":      0,
		"text":       text,
	})
}

// recordJSONLocked renders the fixture record: ok=false before Send (no
// answer yet), then the finished answer with status "done" — which the
// fixture site's DoneFunc accepts only paired with ok=true.
func (t *stubTab) recordJSONLocked() string {
	if t.sentAt.IsZero() {
		return `{"ok":false,"why":"no answer yet"}`
	}
	return marshalJSON(map[string]any{
		"ok":        true,
		"status":    "done",
		"text":      t.answer,
		"messageId": "fixture-1",
	})
}

func marshalJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// typedText reads the typed draft out of the FIXTURE_TYPE script: the turn
// engine inlines __TEXT__ as a JSON string literal, which the stub decodes
// back — the same bytes a real page would receive.
func typedText(script string) string {
	i := strings.Index(script, "FIXTURE_TYPE")
	if i < 0 {
		return ""
	}
	rest := strings.TrimSpace(script[i+len("FIXTURE_TYPE"):])
	var s string
	if err := json.Unmarshal([]byte(rest), &s); err == nil {
		return s
	}
	return rest
}

// ---- models.Tab adapter ------------------------------------------------------

// modelsTab adapts a turn.Tab to handcium/models.Tab: JS returns the parsed
// page value (models.jsString re-marshals it), CDP passes through. This is
// the exact seam cmd/handcium's modelsTab provides for the Dia driver.
type modelsTab struct {
	ctx context.Context
	tab turn.Tab
}

// JS evaluates script and parses the JSON text into a Go value; a non-JSON
// page value comes back as the raw string.
func (a modelsTab) JS(script string) (any, error) {
	s, err := a.tab.Eval(a.ctx, script)
	if err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal([]byte(s), &v); err == nil {
		return v, nil
	}
	return s, nil
}

// CDP passes through to the turn.Tab.
func (a modelsTab) CDP(method string, params map[string]any) (any, error) {
	return a.tab.CDP(a.ctx, method, params)
}

// AsModelsTab adapts any turn.Tab to models.Tab for the given context.
func AsModelsTab(ctx context.Context, tab turn.Tab) interface {
	JS(string) (any, error)
	CDP(string, map[string]any) (any, error)
} {
	return modelsTab{ctx: ctx, tab: tab}
}

// Compile-time seam checks.
var (
	_ Browser    = (*Stub)(nil)
	_ turn.Driver = (*Stub)(nil)
	_ turn.Tab   = (*stubTab)(nil)
)
