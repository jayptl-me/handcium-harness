package browserdriver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jayptl-me/handcium-harness/turn"
	"github.com/jayptl-me/handcium-harness/internal/browserdriver"
)

// rodFixturePage is the tiny local page the rod driver is proved against.
// It carries a composer and a textarea so a real Input.insertText (or a
// real execCommand insertText) through the turn.Tab CDP/Eval seam lands in
// the DOM, and it stamps a cookie + localStorage value the profile test
// reads back after a restart on the same profile dir.
const rodFixturePage = `<!doctype html>
<html>
<head><title>rod fixture</title></head>
<body>
<div id="composer" contenteditable="true"></div>
<script>
window.__rodBooted = true;
document.cookie = "rodtest=alive; path=/";
localStorage.setItem("rodtest", "alive");
</script>
</body>
</html>`

func startRodFixture(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, rodFixturePage)
	}))
	t.Cleanup(srv.Close)
	return srv, srv.URL
}

func startRod(t *testing.T, profile string) *browserdriver.Rod {
	t.Helper()
	b := browserdriver.NewRod(profile)
	if err := b.Start(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Stop() })
	return b
}

// Headless rod end-to-end (PLAN §5 step 2, first real driver): Claim a page
// from the fixture server, Eval returns the page value as exact JSON text,
// one raw CDP command (Runtime.evaluate) returns its result member, and
// Reload lands cleanly. Stop is exercised by the cleanup.
func TestRodHeadlessEvalCDPReload(t *testing.T) {
	_ = findChromedpExecutableForTest(t)
	_, url := startRodFixture(t)
	ctx := context.Background()
	b := startRod(t, t.TempDir())

	if p := turn.BridgePollers(); p == nil || *p == 0 {
		t.Fatal("BridgePollers must report awake (>0) after rod Start")
	}
	if note := turn.BridgeAsleepNote(); note != "" {
		t.Fatalf("BridgeAsleepNote = %q after rod Start; want empty (awake)", note)
	}

	tab, _, err := b.Driver().Claim(ctx, url, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if tab.ID() == 0 {
		t.Fatal("Claim handed out id 0; registry ids are 1-based")
	}

	raw, err := tab.Eval(ctx, `JSON.stringify({ok:true, n:42, s:"rod"})`)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"ok":true,"n":42,"s":"rod"}`; raw != want {
		t.Fatalf("Eval = %q; want exact JSON text %q", raw, want)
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
// cookie and a localStorage value; Stop; restart rod on the SAME profile
// dir; both must be back. This is the rod round-trip only — SIGKILL
// dirty-shutdown / lock recovery stays in later units.
func TestRodProfilePersistence(t *testing.T) {
	_ = findChromedpExecutableForTest(t)
	_, url := startRodFixture(t)
	ctx := context.Background()
	profile := t.TempDir()

	b1 := browserdriver.NewRod(profile)
	if err := b1.Start(ctx, false); err != nil {
		t.Fatal(err)
	}
	tab1, _, err := b1.Driver().Claim(ctx, url, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := tab1.Eval(ctx, `JSON.stringify({c: document.cookie, ls: localStorage.getItem("rodtest")})`)
	if err != nil {
		t.Fatal(err)
	}
	var first map[string]any
	if err := json.Unmarshal([]byte(raw), &first); err != nil {
		t.Fatalf("first read = %q: %v", raw, err)
	}
	if first["ls"] != "alive" || !strings.Contains(fmt.Sprint(first["c"]), "rodtest=alive") {
		t.Fatalf("fixture stamp missing on first run: %v", first)
	}
	if err := b1.Stop(); err != nil {
		t.Fatal(err)
	}

	b2 := startRod(t, profile)
	tab2, _, err := b2.Driver().Claim(ctx, url, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = tab2.Eval(ctx, `JSON.stringify({c: document.cookie, ls: localStorage.getItem("rodtest")})`)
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
	if !strings.Contains(fmt.Sprint(second["c"]), "rodtest=alive") {
		t.Fatalf("cookie after restart = %v; want rodtest=alive (profile persistence)", second["c"])
	}
}

// The >20s asleep regression moved to rod_turn_test.go: the poll-only
// check here was superseded by TestRodLongTurnStaysAwake, which runs a full
// turn through the real driver past the same 20s threshold (and has the
// TestRodLongTurnAsleepWithoutWiring negative control beside it).
