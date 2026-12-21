package browserdriver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jayptl-me/handcium-harness/sites"
	"github.com/jayptl-me/handcium-harness/turn"
	"github.com/jayptl-me/handcium-harness/internal/browserdriver"
)

// chromedpFixturePage is the tiny local page the chromedp driver is proved
// against (PLAN §5 step 2, chromedp leg). It stamps a cookie + localStorage
// value the profile test reads back after a restart on the same profile dir,
// exactly like the rod fixture.
const chromedpFixturePage = `<!doctype html>
<html>
<head><title>chromedp fixture</title></head>
<body>
<div id="composer" contenteditable="true"></div>
<script>
window.__chromedpBooted = true;
document.cookie = "chromedptest=alive; path=/";
localStorage.setItem("chromedptest", "alive");
</script>
</body>
</html>`

func startChromedpFixture(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, chromedpFixturePage)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// findChromedpExecutableForTest locates a Chrome/Chromium for the chromedp
// driver on the VM: the rod-cached Chromium is acceptable for the VM test
// (the assignment allows it), else a system Chrome/Chromium on PATH. The
// driver takes it as an explicit executable path — the test proves that
// option, not chromedp's own discovery.
func findChromedpExecutableForTest(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("HANDCIUM_TEST_CHROME"); p != "" {
		return p
	}
	if cacheDir, err := os.UserCacheDir(); err == nil {
		matches, _ := filepath.Glob(filepath.Join(cacheDir, "rod", "browser", "chromium-*"))
		sort.Sort(sort.Reverse(sort.StringSlice(matches)))
		for _, dir := range matches {
			for _, cand := range []string{
				filepath.Join(dir, "chrome"),
				filepath.Join(dir, "chrome-linux", "chrome"),
			} {
				if fi, err := os.Stat(cand); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
					return cand
				}
			}
		}
	}
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	t.Skip("no Chrome/Chromium found for the chromedp driver test")
	return ""
}

func startChromedp(t *testing.T, profile string) *browserdriver.Chromedp {
	t.Helper()
	b := browserdriver.NewChromedp(profile,
		browserdriver.WithChromedpExecutable(findChromedpExecutableForTest(t)),
		browserdriver.WithChromedpNoSandbox(true),
	)
	if err := b.Start(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Stop() })
	return b
}

// Headless chromedp end-to-end (PLAN §5 step 2, second real driver): Claim a
// page from the fixture server, Eval returns the page value as exact JSON
// text (strings verbatim, other values marshalled, JS exception = error),
// the models.Tab surface parses it, one raw CDP command (Runtime.evaluate)
// returns its result member, and Reload via location.reload lands cleanly.
func TestChromedpHeadlessEvalCDPReload(t *testing.T) {
	url := startChromedpFixture(t)
	ctx := context.Background()
	b := startChromedp(t, t.TempDir())

	if p := turn.BridgePollers(); p == nil || *p == 0 {
		t.Fatal("BridgePollers must report awake (>0) after chromedp Start")
	}
	if note := turn.BridgeAsleepNote(); note != "" {
		t.Fatalf("BridgeAsleepNote = %q after chromedp Start; want empty (awake)", note)
	}

	tab, _, err := b.Driver().Claim(ctx, url, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if tab.ID() == 0 {
		t.Fatal("Claim handed out id 0; registry ids are 1-based")
	}

	// String result verbatim: the Sample scripts' JSON.stringify shape.
	raw, err := tab.Eval(ctx, `JSON.stringify({ok:true, n:42, s:"chromedp"})`)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"ok":true,"n":42,"s":"chromedp"}`; raw != want {
		t.Fatalf("Eval = %q; want exact JSON text %q", raw, want)
	}

	// Non-string value marshalled to JSON text (Go map keys sort).
	raw, err = tab.Eval(ctx, `({s:"chromedp", n:42})`)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"n":42,"s":"chromedp"}`; raw != want {
		t.Fatalf("Eval object = %q; want marshalled %q", raw, want)
	}

	// JS exception is an error, never a fabricated "{}".
	if raw, err := tab.Eval(ctx, `(()=>{throw new Error("boom")})()`); err == nil {
		t.Fatalf("Eval throwing script = %q, nil; want error", raw)
	}

	// models.Tab via the shared adapter parses the JSON text back.
	js, err := browserdriver.AsModelsTab(ctx, tab).JS(`JSON.stringify({s:"chromedp"})`)
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := js.(map[string]any); !ok || m["s"] != "chromedp" {
		t.Fatalf("models JS = %T %v; want parsed map with s=chromedp", js, js)
	}

	// One raw CDP command through the tab: Runtime.evaluate result member.
	r, err := tab.CDP(ctx, "Runtime.evaluate", map[string]any{
		"expression":    `1+2`,
		"returnByValue": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	m, ok := r.(map[string]any)
	if !ok {
		t.Fatalf("CDP result = %T %v; want result map", r, r)
	}
	if got := m["value"]; got != float64(3) {
		t.Fatalf("CDP Runtime.evaluate value = %v (%T); want 3", got, got)
	}

	if err := tab.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	raw, err = tab.Eval(ctx, `JSON.stringify({after:"reload"})`)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"after":"reload"}`; raw != want {
		t.Fatalf("Eval after Reload = %q; want %q", raw, want)
	}
}

// Profile persistence (PLAN §5 step 3, first half): the fixture stamps a
// cookie and a localStorage value; Stop; restart chromedp on the SAME
// profile dir; both must be back. This is the chromedp round-trip only.
func TestChromedpProfilePersistence(t *testing.T) {
	url := startChromedpFixture(t)
	ctx := context.Background()
	profile := t.TempDir()

	b1 := browserdriver.NewChromedp(profile,
		browserdriver.WithChromedpExecutable(findChromedpExecutableForTest(t)),
		browserdriver.WithChromedpNoSandbox(true),
	)
	if err := b1.Start(ctx, false); err != nil {
		t.Fatal(err)
	}
	tab1, _, err := b1.Driver().Claim(ctx, url, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := tab1.Eval(ctx, `JSON.stringify({c: document.cookie, ls: localStorage.getItem("chromedptest")})`)
	if err != nil {
		t.Fatal(err)
	}
	var first map[string]any
	if err := json.Unmarshal([]byte(raw), &first); err != nil {
		t.Fatalf("first read = %q: %v", raw, err)
	}
	if first["ls"] != "alive" || !strings.Contains(fmt.Sprint(first["c"]), "chromedptest=alive") {
		t.Fatalf("fixture stamp missing on first run: %v", first)
	}
	if err := b1.Stop(); err != nil {
		t.Fatal(err)
	}

	b2 := startChromedp(t, profile)
	tab2, _, err := b2.Driver().Claim(ctx, url, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = tab2.Eval(ctx, `JSON.stringify({c: document.cookie, ls: localStorage.getItem("chromedptest")})`)
	if err != nil {
		t.Fatal(err)
	}
	var second map[string]any
	if err := json.Unmarshal([]byte(raw), &second); err != nil {
		t.Fatalf("second read = %q: %v", raw, err)
	}
	if second["ls"] != "alive" {
		t.Fatalf("localStorage after restart = %v; want %q (profile persistence)", second["ls"], "alive")
	}
	if !strings.Contains(fmt.Sprint(second["c"]), "chromedptest=alive") {
		t.Fatalf("cookie after restart = %v; want chromedptest=alive (profile persistence)", second["c"])
	}
}

// chromedpTurnPage mirrors rodTurnPage: a real contenteditable composer, a
// send that starts a stream window, and a record that only says done once
// that window has passed. streamMs is the only substitution.
const chromedpTurnPage = `<!doctype html>
<html><head><title>chromedp turn fixture</title></head>
<body>
<div id="composer" contenteditable="true"></div>
<script>
window.__fxSentAt = 0;
window.__fxStop = false;
window.__fxAssistants = 0;
window.__fxN = 0;
window.__fxStreamMs = %d;
window.__fxAnswer = "chromedp fixture answer";
</script>
</body></html>`

func startChromedpTurnFixture(t *testing.T, streamMs int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, chromedpTurnPage, streamMs)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// chromedpTurnSite is the fixture Site: real JS evaluated by the chromedp
// driver through the same turn.Tab Eval seam the four sites use. Sample's
// text changes every poll while the stream window is open, so Wait keeps
// sampling; once it closes the text settles and the record states done.
func chromedpTurnSite(home string) *sites.Site {
	sampleS := 0.2
	settleS := 0.05
	hardS := 45.0
	return &sites.Site{
		ID:       "chromedp-fixture",
		Home:     home,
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
    ? {ok:true, status:"done", text:window.__fxAnswer, messageId:"chromedp-1"}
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

// The §3.3 long-turn proof against the chromedp driver: a 21s stream is a
// turn past the 20s asleep threshold, and with the driver's mandatory
// BridgePollers/BridgeAsleepNote wiring it ends completed, never
// bridge_asleep. This mirrors TestRodLongTurnStaysAwake's timers (21s
// stream, 60s ask budget) and is the only long chromedp turn, to keep the
// package runtime sane.
func TestChromedpLongTurnStaysAwake(t *testing.T) {
	fastCadence(t)
	t.Setenv("HANDCIUM_RECEIPTS_DIR", t.TempDir())
	url := startChromedpTurnFixture(t, 21000)
	ctx := context.Background()
	b := startChromedp(t, t.TempDir())

	conv, err := turn.Open(ctx, b.Driver(), chromedpTurnSite(url), "sess-chromedp-long", false)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	res, err := conv.Ask(ctx, "slow chromedp question", 60, nil, nil)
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
