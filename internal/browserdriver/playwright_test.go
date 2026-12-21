package browserdriver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jayptl-me/handcium-harness/turn"
	"github.com/jayptl-me/handcium-harness/internal/browserdriver"
)

// playwrightFixturePage is the local page the playwright driver is proved
// against (Unit 5, PLAN §3.1 D14 raw-CDP parity): a text input (proves
// Input.insertText lands as a real value and Enter reaches a keydown
// listener), a button at a known position (proves Input.dispatchMouseEvent
// at coordinates clicks it), and a cookie + localStorage stamp the profile
// test reads back after a restart on the same profile dir.
const playwrightFixturePage = `<!doctype html>
<html>
<head><title>playwright fixture</title></head>
<body>
<input id="box" type="text" size="40">
<button id="btn" style="position:absolute;left:10px;top:60px;width:120px;height:40px">count</button>
<span id="count">0</span>
<script>
window.__pwEntered = 0;
window.__pwCount = 0;
window.__pwMem = "";
window.__pwBooted = true;
var box = document.getElementById("box");
box.addEventListener("keydown", function (e) {
  if (e.key === "Enter") { window.__pwEntered++; }
});
document.getElementById("btn").addEventListener("click", function () {
  window.__pwCount++;
  document.getElementById("count").textContent = String(window.__pwCount);
});
document.cookie = "pwtest=alive; path=/";
localStorage.setItem("pwtest", "alive");
</script>
</body>
</html>`

func startPlaywrightFixture(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, playwrightFixturePage)
	}))
	t.Cleanup(srv.Close)
	return srv, srv.URL
}

func startPlaywright(t *testing.T, profile string) *browserdriver.Playwright {
	t.Helper()
	b := browserdriver.NewPlaywright(profile)
	if err := b.Start(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Stop() })
	return b
}

func playwrightEvalMap(t *testing.T, tab turn.Tab, script string) map[string]any {
	t.Helper()
	raw, err := tab.Eval(context.Background(), script)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("Eval %q did not return JSON text %q: %v", script, raw, err)
	}
	return m
}

// pollPlaywrightEval retries an Eval through a navigation (CDP Page.reload
// returns before the new document is ready; an Eval in that window can
// race the dying context, and the first document answering may not have
// run the fixture's boot script yet). It returns only once the booted
// fixture answers, and fails the test if that takes over 10s.
func pollPlaywrightEval(t *testing.T, tab turn.Tab, script string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var lastErr error
	var last map[string]any
	for time.Now().Before(deadline) {
		raw, err := tab.Eval(context.Background(), script)
		if err == nil {
			var m map[string]any
			if jsonErr := json.Unmarshal([]byte(raw), &m); jsonErr == nil {
				last = m
				if m["booted"] == true {
					return m
				}
			} else {
				lastErr = jsonErr
			}
		} else {
			lastErr = err
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("Eval %q never saw the booted fixture within 10s (last=%v err=%v)", script, last, lastErr)
	return nil
}

// Headless playwright end-to-end (PLAN §5 step 2, Unit 5 raw-CDP parity):
// Claim, Eval exact JSON text, Runtime.evaluate result member, and the
// three input CDP commands handcium's reused code sends —
// Input.insertText (turn.typeByCDP), Input.dispatchKeyEvent Enter
// (turn.pressEnterKeys), Input.dispatchMouseEvent at coordinates
// (models.click) — plus Reload and a raw CDP Page.reload (turn's
// frozen-page path). Every command goes through turn.Tab.CDP/Eval.
func TestPlaywrightHeadlessEvalCDPInputMouseReload(t *testing.T) {
	_, url := startPlaywrightFixture(t)
	ctx := context.Background()
	b := startPlaywright(t, t.TempDir())

	if p := turn.BridgePollers(); p == nil || *p == 0 {
		t.Fatal("BridgePollers must report awake (>0) after playwright Start")
	}
	if note := turn.BridgeAsleepNote(); note != "" {
		t.Fatalf("BridgeAsleepNote = %q after playwright Start; want empty (awake)", note)
	}

	tab, _, err := b.Driver().Claim(ctx, url, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if tab.ID() == 0 {
		t.Fatal("Claim handed out id 0; registry ids are 1-based")
	}

	raw, err := tab.Eval(ctx, `JSON.stringify({ok:true, n:42, s:"playwright"})`)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"ok":true,"n":42,"s":"playwright"}`; raw != want {
		t.Fatalf("Eval = %q; want exact JSON text %q", raw, want)
	}

	// Runtime.evaluate returns its result member (RemoteObject with value).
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

	// Input.insertText into the focused input, read the value back.
	if _, err := tab.Eval(ctx, `JSON.stringify({f:document.querySelector("#box").focus()===undefined})`); err != nil {
		t.Fatal(err)
	}
	if _, err := tab.CDP(ctx, "Input.insertText", map[string]any{"text": "hello playwright"}); err != nil {
		t.Fatal(err)
	}
	got := playwrightEvalMap(t, tab, `JSON.stringify({v:document.querySelector("#box").value})`)
	if got["v"] != "hello playwright" {
		t.Fatalf("input value after insertText = %v; want %q", got["v"], "hello playwright")
	}

	// Input.dispatchKeyEvent Enter (keyDown+keyUp, exactly as
	// turn.pressEnterKeys sends it) reaches the page keydown listener.
	for _, kind := range []string{"keyDown", "keyUp"} {
		if _, err := tab.CDP(ctx, "Input.dispatchKeyEvent", map[string]any{
			"type": kind, "key": "Enter", "code": "Enter",
			"windowsVirtualKeyCode": 13, "nativeVirtualKeyCode": 13,
		}); err != nil {
			t.Fatalf("dispatchKeyEvent %s: %v", kind, err)
		}
	}
	got = playwrightEvalMap(t, tab, `JSON.stringify({entered:window.__pwEntered})`)
	if got["entered"] != float64(1) {
		t.Fatalf("Enter count = %v; want 1", got["entered"])
	}

	// Input.dispatchMouseEvent at the button's centre (pressed+released,
	// exactly as models.click sends it) increments the page counter.
	rect := playwrightEvalMap(t, tab, `JSON.stringify((() => { const r = document.getElementById("btn").getBoundingClientRect(); return {x:r.x, y:r.y, w:r.width, h:r.height}; })())`)
	cx, cy := rect["x"].(float64)+rect["w"].(float64)/2, rect["y"].(float64)+rect["h"].(float64)/2
	for _, kind := range []string{"mousePressed", "mouseReleased"} {
		if _, err := tab.CDP(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type": kind, "x": cx, "y": cy, "button": "left", "clickCount": 1,
		}); err != nil {
			t.Fatalf("dispatchMouseEvent %s: %v", kind, err)
		}
	}
	got = playwrightEvalMap(t, tab, `JSON.stringify({count:window.__pwCount})`)
	if got["count"] != float64(1) {
		t.Fatalf("button count after mouse click at (%v,%v) = %v; want 1", cx, cy, got["count"])
	}

	// tab.Reload: in-memory state resets, the fixture boots again.
	if _, err := tab.Eval(ctx, `JSON.stringify({mem:(window.__pwMem="set")})`); err != nil {
		t.Fatal(err)
	}
	if err := tab.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	got = playwrightEvalMap(t, tab, `JSON.stringify({mem:window.__pwMem||"", booted:!!window.__pwBooted, count:window.__pwCount||0})`)
	if got["mem"] != "" || got["booted"] != true || got["count"] != float64(0) {
		t.Fatalf("after Reload = %v; want fresh boot (mem empty, booted, count 0)", got)
	}

	// Raw CDP Page.reload (turn's frozen-page path): same fresh boot.
	if _, err := tab.Eval(ctx, `JSON.stringify({mem:(window.__pwMem="set2")})`); err != nil {
		t.Fatal(err)
	}
	if _, err := tab.CDP(ctx, "Page.reload", map[string]any{"ignoreCache": false}); err != nil {
		t.Fatalf("CDP Page.reload: %v", err)
	}
	got = pollPlaywrightEval(t, tab, `JSON.stringify({mem:window.__pwMem||"", booted:!!window.__pwBooted})`)
	if got["mem"] != "" || got["booted"] != true {
		t.Fatalf("after CDP Page.reload = %v; want fresh boot", got)
	}
}

// Profile persistence (PLAN §5 step 3, playwright leg): the fixture stamps
// a cookie and a localStorage value through launchPersistentContext's
// profile dir (NOT storageState); Stop; restart playwright on the SAME
// profile dir; both must be back.
func TestPlaywrightProfilePersistence(t *testing.T) {
	_, url := startPlaywrightFixture(t)
	ctx := context.Background()
	profile := t.TempDir()

	b1 := browserdriver.NewPlaywright(profile)
	if err := b1.Start(ctx, false); err != nil {
		t.Fatal(err)
	}
	tab1, _, err := b1.Driver().Claim(ctx, url, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := tab1.Eval(ctx, `JSON.stringify({c: document.cookie, ls: localStorage.getItem("pwtest")})`)
	if err != nil {
		t.Fatal(err)
	}
	var first map[string]any
	if err := json.Unmarshal([]byte(raw), &first); err != nil {
		t.Fatalf("first read = %q: %v", raw, err)
	}
	if first["ls"] != "alive" || !strings.Contains(fmt.Sprint(first["c"]), "pwtest=alive") {
		t.Fatalf("fixture stamp missing on first run: %v", first)
	}
	if err := b1.Stop(); err != nil {
		t.Fatal(err)
	}

	b2 := startPlaywright(t, profile)
	tab2, _, err := b2.Driver().Claim(ctx, url, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = tab2.Eval(ctx, `JSON.stringify({c: document.cookie, ls: localStorage.getItem("pwtest")})`)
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
	if !strings.Contains(fmt.Sprint(second["c"]), "pwtest=alive") {
		t.Fatalf("cookie after restart = %v; want pwtest=alive (profile persistence)", second["c"])
	}
}

// The §3.3 long-turn proof against the playwright driver: a 21s stream is
// a turn past the 20s asleep threshold, and with the driver's mandatory
// BridgePollers/BridgeAsleepNote wiring it ends completed, never
// bridge_asleep. Reuses rod's turn fixture site (same test package).
func TestPlaywrightWaitSurvivesPastAsleepThreshold(t *testing.T) {
	fastCadence(t)
	t.Setenv("HANDCIUM_RECEIPTS_DIR", t.TempDir())
	url := startRodTurnFixture(t, 21000)
	ctx := context.Background()
	b := startPlaywright(t, t.TempDir())

	conv, err := turn.Open(ctx, b.Driver(), rodTurnSite(url), "sess-playwright-long", false)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	res, err := conv.Ask(ctx, "slow playwright question", 60, nil, nil)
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
