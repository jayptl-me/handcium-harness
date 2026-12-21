package browserdriver_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jayptl-me/handcium-harness/sites"
	"github.com/jayptl-me/handcium-harness/turn"
	"github.com/jayptl-me/handcium-harness/internal/browserdriver"
)

// fixtureSite is the fixture page: its scripts are single markers so the
// stub driver's Eval dispatch never reads real page words. The turn engine
// substitutes __COMPOSER__/__TEXT__/__BEFORE__ before Eval, which the stub
// ignores (it serves from its page store, like a one-shot page render).
func fixtureSite() *sites.Site {
	sampleS := 0.02
	steady := 0.005
	hard := 45.0
	return &sites.Site{
		ID: "fixture", Home: "https://fixture.example/",
		ConvPattern:      `/c/([0-9a-f-]{8,})`,
		Composer:         "FIXTURE_COMPOSER",
		Sample:           "FIXTURE_SAMPLE",
		Type:             "FIXTURE_TYPE __TEXT__",
		Send:             "FIXTURE_SEND",
		Stop:             "FIXTURE_STOP",
		Clear:            "FIXTURE_CLEAR",
		Record:           "FIXTURE_RECORD",
		RecordKind:       "fixture",
		StatesCompletion: true,
		SampleS:          &sampleS,
		SettleS:          &steady,
		SettleHardS:      &hard,
		DoneFunc: func(rec map[string]any) bool {
			return rec["status"] == "done"
		},
	}
}

// fastCadence shrinks the record cadence the way handcium's own turn tests
// do; the production values (1.5s/2.5s) are restored on cleanup. It does
// not touch BridgePollers: the stub's Start wires that (the plugin duty,
// PLAN.md §3.3) and Stop restores it.
func fastCadence(t *testing.T) {
	t.Helper()
	oldAfter, oldEvery := turn.RecordAfter, turn.RecordEvery
	turn.RecordAfter, turn.RecordEvery = 10*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { turn.RecordAfter, turn.RecordEvery = oldAfter, oldEvery })
}

func startStub(t *testing.T, opts ...browserdriver.Option) *browserdriver.Stub {
	t.Helper()
	b := browserdriver.NewStub(t.TempDir(), opts...)
	if err := b.Start(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Stop() })
	return b
}

// The int-ID registry: ids are non-zero, handed out sequentially, and a
// closed tab's id is refused by Attach (ErrTabClosed).
func TestDriverRegistry(t *testing.T) {
	ctx := context.Background()
	b := startStub(t)
	d := b.Driver()

	win, err := d.EnsureWindow(ctx)
	if err != nil || win != 0 {
		t.Fatalf("EnsureWindow = %d, %v; want 0, nil (faked window semantics)", win, err)
	}
	// ActivateTab/TidyWindows are faked no-ops.
	if err := d.ActivateTab(ctx, 0); err != nil {
		t.Fatalf("ActivateTab: %v", err)
	}
	if err := d.TidyWindows(ctx); err != nil {
		t.Fatalf("TidyWindows: %v", err)
	}

	tab, _, err := d.Claim(ctx, "https://fixture.example/", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if tab.ID() == 0 {
		t.Fatal("Claim handed out id 0; registry ids are 1-based")
	}
	again, _, _ := d.Claim(ctx, "https://fixture.example/", false, 0)
	if again.ID() == tab.ID() {
		t.Fatalf("second Claim reused id %d; ids must be unique", tab.ID())
	}

	// Attach returns the same page (same tab), and refuses 0.
	attached, err := d.Attach(ctx, tab.ID())
	if err != nil {
		t.Fatal(err)
	}
	if attached.ID() != tab.ID() {
		t.Fatalf("Attach id %d != Claim id %d", attached.ID(), tab.ID())
	}
	if _, err := d.Attach(ctx, 0); err == nil {
		t.Fatal("Attach(0) must error")
	}

	// CloseTab removes it; Attach then refuses with ErrTabClosed.
	if err := d.CloseTab(ctx, again.ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Attach(ctx, again.ID()); err == nil {
		t.Fatal("Attach of a closed tab must error")
	} else if !strings.Contains(err.Error(), turn.ErrTabClosed.Error()) {
		t.Fatalf("Attach closed tab err = %v; want ErrTabClosed", err)
	}
	if err := d.CloseTab(ctx, again.ID()); err == nil {
		t.Fatal("double CloseTab must error")
	}

	// Claim with a pre-allocated window id round-trips it unchanged.
	tab2, gotWin, err := d.Claim(ctx, "https://fixture.example/", true, 42)
	if err != nil {
		t.Fatal(err)
	}
	if gotWin != 42 || tab2.ID() == 0 {
		t.Fatalf("Claim(windowID=42) = id %d, win %d", tab2.ID(), gotWin)
	}
}

// Eval returns the page value as JSON text (turn.Tab contract), and the
// models.Tab JS surface parses it back to a Go value.
func TestTabEvalJSONText(t *testing.T) {
	ctx := context.Background()
	b := startStub(t)

	tab, _, err := b.Driver().Claim(ctx, "https://fixture.example/", false, 0)
	if err != nil {
		t.Fatal(err)
	}

	raw, err := tab.Eval(ctx, "anything")
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatalf("Eval did not return JSON text: %v (%q)", err, raw)
	}
	if v["composer"] != true {
		t.Fatalf("Eval sample = %v", v)
	}

	js, err := browserdriver.AsModelsTab(ctx, tab).JS("anything")
	if err != nil {
		t.Fatal(err)
	}
	m, ok := js.(map[string]any)
	if !ok || m["composer"] != true {
		t.Fatalf("models JS = %T %v; want parsed map with composer=true", js, js)
	}
}

// End-to-end on the fixture page: Open → Ask → Wait completes via the
// record, with the answer text the fixture's record script names.
func TestOpenAskWaitCompletes(t *testing.T) {
	fastCadence(t)
	t.Setenv("HANDCIUM_RECEIPTS_DIR", t.TempDir())
	ctx := context.Background()
	b := startStub(t)

	conv, err := turn.Open(ctx, b.Driver(), fixtureSite(), "sess-contract", false)
	if err != nil {
		t.Fatal(err)
	}
	res, err := conv.Ask(ctx, "hello fixture", 30, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "completed" || !res.Done || res.Source != "record" {
		t.Fatalf("Ask = %+v; want completed/record done", res)
	}
	if res.Text != "fixture answer" {
		t.Fatalf("Ask text = %q; want %q", res.Text, "fixture answer")
	}
}

// A long Ask/Wait must survive past the 20s asleep threshold when the
// browser is alive but the page has not finished streaming: with
// turn.BridgePollers wired by the plugin (the stub's Start does this), the
// turn ends completed via the record once the stream settles — never
// bridge_asleep.
func TestWaitSurvivesPastAsleepThreshold(t *testing.T) {
	fastCadence(t)
	t.Setenv("HANDCIUM_RECEIPTS_DIR", t.TempDir())
	ctx := context.Background()
	b := startStub(t, browserdriver.WithStreamDelay(21*time.Second))

	// Plugin wiring (PLAN.md §3.3): pollers read "awake" while alive.
	if p := turn.BridgePollers(); p == nil || *p == 0 {
		t.Fatal("BridgePollers must report awake (>0) after Start")
	}
	if note := turn.BridgeAsleepNote(); note != "" {
		t.Fatalf("BridgeAsleepNote = %q after Start; want empty (awake)", note)
	}

	conv, err := turn.Open(ctx, b.Driver(), fixtureSite(), "sess-slow", false)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	res, err := conv.Ask(ctx, "slow fixture question", 60, nil, nil)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome == "bridge_asleep" || res.Outcome == "bridge_unreadable" {
		t.Fatalf("Wait = %+v after %v; the plugin's pollers wiring must keep it awake", res, elapsed)
	}
	if elapsed < 20*time.Second {
		t.Fatalf("Wait returned after %v; it must survive past the 20s asleep threshold", elapsed)
	}
	if res.Outcome != "completed" || !res.Done {
		t.Fatalf("Wait = %+v after %v; want completed once the stream settles", res, elapsed)
	}
}
