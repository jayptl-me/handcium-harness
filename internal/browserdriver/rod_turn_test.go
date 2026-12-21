package browserdriver_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jayptl-me/handcium-harness/sites"
	"github.com/jayptl-me/handcium-harness/turn"
)

// rodTurnPage is the local page the full turn contract runs against: a real
// contenteditable composer, a send that starts a stream window, and a
// record that only says done once that window has passed. streamMs is
// substituted per test (fast contract, >20s long turn, and the negative
// control's stream that outlives the asleep threshold).
const rodTurnPage = `<!doctype html>
<html><head><title>rod turn fixture</title></head>
<body>
<div id="composer" contenteditable="true"></div>
<script>
window.__fxSentAt = 0;
window.__fxStop = false;
window.__fxAssistants = 0;
window.__fxN = 0;
window.__fxStreamMs = %d;
window.__fxAnswer = "rod fixture answer";
</script>
</body></html>`

func startRodTurnFixture(t *testing.T, streamMs int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, rodTurnPage, streamMs)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// rodTurnSite is the fixture Site: real JS, evaluated by the rod driver
// through the same turn.Tab Eval seam the four sites use. Sample's text
// changes every poll while the stream window is open, so Wait keeps
// sampling instead of asking the record early; once the window closes the
// text settles and the record states done.
func rodTurnSite(home string) *sites.Site {
	sampleS := 0.2
	settleS := 0.05
	hardS := 45.0
	return &sites.Site{
		ID:   "rod-fixture",
		Home: home,
		Composer: `document.querySelector('#composer')`,
		Sample: `JSON.stringify((() => {
  const c = __COMPOSER__;
  const sent = window.__fxSentAt > 0;
  const streaming = sent && (Date.now() - window.__fxSentAt) < window.__fxStreamMs;
  let text = "";
  if (streaming) { window.__fxN++; text = "streaming " + window.__fxN; }
  else if (sent) { text = window.__fxAnswer; }
  return {
    url: location.href,
    title: document.title,
    composer: !!c,
    draft: c ? c.innerText : "",
    stop: streaming,
    send: !sent,
    streaming: streaming,
    assistants: window.__fxAssistants,
    fresh: window.__fxAssistants > __BEFORE__,
    still: 0,
    text: text
  };
})())`,
		Type: `(() => {
  const c = __COMPOSER__;
  if (!c) return JSON.stringify({ok:false, why:"no composer"});
  c.focus();
  c.innerText = __TEXT__;
  c.dispatchEvent(new Event("input", {bubbles:true}));
  return JSON.stringify({ok:true, draft:c.innerText});
})()`,
		Send: `(() => {
  window.__fxSentAt = Date.now();
  window.__fxStop = true;
  window.__fxAssistants = 1;
  return JSON.stringify({ok:true});
})()`,
		Stop:  `(() => { window.__fxStop = false; return JSON.stringify({ok:true}); })()`,
		Clear: `(() => { const c = __COMPOSER__; if (c) c.innerText = ""; return JSON.stringify(""); })()`,
		Record: `JSON.stringify((() => {
  if (!window.__fxSentAt) return {ok:false, why:"no answer yet"};
  const done = (Date.now() - window.__fxSentAt) >= window.__fxStreamMs;
  return done
    ? {ok:true, status:"done", text:window.__fxAnswer, messageId:"rod-1"}
    : {ok:true, status:"streaming", text:"streaming"};
})())`,
		RecordKind:       "fixture",
		StatesCompletion: true,
		SampleS:          &sampleS,
		SettleS:          &settleS,
		SettleHardS:      &hardS,
		DoneFunc: func(rec map[string]any) bool {
			return rec["status"] == "done"
		},
	}
}

// Full turn contract against the real rod driver (PLAN §5 step 2):
// Open → Ask → Wait → done, through turn's own algorithm, with the fixture
// Site's real Sample/Type/Send/Record JS evaluated in a headless Chromium.
func TestRodTurnOpenAskWaitCompletes(t *testing.T) {
	_ = findChromedpExecutableForTest(t)
	fastCadence(t)
	t.Setenv("HANDCIUM_RECEIPTS_DIR", t.TempDir())
	url := startRodTurnFixture(t, 300)
	ctx := context.Background()
	b := startRod(t, t.TempDir())

	conv, err := turn.Open(ctx, b.Driver(), rodTurnSite(url), "sess-rod-turn", false)
	if err != nil {
		t.Fatal(err)
	}
	res, err := conv.Ask(ctx, "hello rod fixture", 30, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "completed" || !res.Done || res.Source != "record" {
		t.Fatalf("Ask = %+v; want completed/record done", res)
	}
	if res.Text != "rod fixture answer" {
		t.Fatalf("Ask text = %q; want %q", res.Text, "rod fixture answer")
	}
}

// The §3.3 long-turn proof against the real driver: a 21s stream is a turn
// past the 20s asleep threshold, and with the driver's mandatory
// BridgePollers/BridgeAsleepNote wiring it ends completed, never
// bridge_asleep.
func TestRodLongTurnStaysAwake(t *testing.T) {
	_ = findChromedpExecutableForTest(t)
	fastCadence(t)
	t.Setenv("HANDCIUM_RECEIPTS_DIR", t.TempDir())
	url := startRodTurnFixture(t, 21000)
	ctx := context.Background()
	b := startRod(t, t.TempDir())

	conv, err := turn.Open(ctx, b.Driver(), rodTurnSite(url), "sess-rod-long", false)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	res, err := conv.Ask(ctx, "slow rod question", 60, nil, nil)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome == "bridge_asleep" || res.Outcome == "bridge_unreadable" {
		t.Fatalf("Wait = %+v after %v; the driver's pollers wiring must keep it awake", res, elapsed)
	}
	if elapsed < 20*time.Second {
		t.Fatalf("Wait returned after %v; it must survive past the 20s asleep threshold", elapsed)
	}
	if res.Outcome != "completed" || !res.Done {
		t.Fatalf("Wait = %+v after %v; want completed once the stream settles", res, elapsed)
	}
}

// Negative control for the §3.3 guard: put back handcium's own unwired
// defaults (nil pollers, empty note) after Start — exactly the state a
// plugin that forgot the wiring would leave — and the same long turn must
// return bridge_asleep at ~20s, before its 30s stream can finish. This is
// what makes TestRodLongTurnStaysAwake able to fail.
func TestRodLongTurnAsleepWithoutWiring(t *testing.T) {
	_ = findChromedpExecutableForTest(t)
	fastCadence(t)
	t.Setenv("HANDCIUM_RECEIPTS_DIR", t.TempDir())
	url := startRodTurnFixture(t, 30000)
	ctx := context.Background()
	b := startRod(t, t.TempDir())

	turn.BridgePollers = func() *int { return nil }
	turn.BridgeAsleepNote = func() string { return "" }

	conv, err := turn.Open(ctx, b.Driver(), rodTurnSite(url), "sess-rod-asleep", false)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	res, err := conv.Ask(ctx, "slow rod question", 60, nil, nil)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "bridge_asleep" {
		t.Fatalf("Wait = %+v after %v; without the pollers wiring it must be bridge_asleep", res, elapsed)
	}
	if elapsed < 20*time.Second {
		t.Fatalf("bridge_asleep after %v; the 20s threshold did not run", elapsed)
	}
	if elapsed > 28*time.Second {
		t.Fatalf("bridge_asleep after %v; it must fire before the 30s stream ends", elapsed)
	}
}
