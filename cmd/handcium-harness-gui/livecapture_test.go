package main

// Unit 10 live captures (demo proof, not a behavior test).
//
// Skipped unless HANDCIUM_LIVE_CAPTURE is set, so a plain `go test ./...`
// never runs it. When set, it starts the REAL GUI Handler over HTTP
// (httptest, loopback) with the gui_test.go fixture site injected via
// Config.SiteHomes — the production binary (main.go) exposes no site-home
// flag/env, and Config is the injection point gui_test.go already uses —
// then screenshots the three served pages through a headless rod browser
// (the cmd/choosershot pattern: CDP emulated prefers-color-scheme plus the
// page's own [data-theme] attribute, Page.captureScreenshot with
// captureBeyondViewport at 900px wide) at these live states:
//
//   - background status BEFORE login (live /api/status: not signed in)
//   - POST /api/login (gemini fixture, headless) — the fixture's Sign in
//     button stamps cookie+localStorage; login auto-runs the D47 merge
//   - background status AFTER login (live /api/status: signed in, label)
//   - login-flow page after login (live tags: browser running now)
//   - POST /api/refresh-models via the model-picker page's own Refresh
//     button (gemini), then the merged rows (Aurora new + Carbon locked)
//
// Output PNGs land in HANDCIUM_LIVE_CAPTURE_OUT (default ../../design):
// live-background-status-before-{light,dark}.png,
// live-background-status-signedin-{light,dark}.png,
// live-login-flow-{light,dark}.png, live-model-picker-{light,dark}.png.
// Run it on the VM only, never on the Mac.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
)

func TestLiveCaptureScreenshots(t *testing.T) {
	if os.Getenv("HANDCIUM_LIVE_CAPTURE") == "" {
		t.Skip("NOT RUN: set HANDCIUM_LIVE_CAPTURE=1 on the VM to capture live screenshots (Unit 10)")
	}
	outDir := os.Getenv("HANDCIUM_LIVE_CAPTURE_OUT")
	if outDir == "" {
		outDir = filepath.Join("..", "..", "design")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("capture out dir: %v", err)
	}

	fix := fixtureSite(t)
	ts, profile := newTestGUI(t, fix.URL)
	base := ts.URL
	// Best-effort cleanup if an assertion fails mid-session.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/logout", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	})
	fmt.Fprintf(os.Stderr, "LIVE GUI base=%s fixture=%s profile=%s out=%s\n", base, fix.URL, profile, outDir)

	// Status BEFORE login, from the live API (and printed for the receipt).
	st := getStatus(t, base)
	stJSON, _ := json.Marshal(st)
	fmt.Fprintf(os.Stderr, "LIVE-STATUS-BEFORE %s\n", stJSON)
	if g := st.site("gemini"); g.SignedInPresent || g.LastModelLabel != "" {
		t.Fatalf("before login gemini=%+v want not signed in / no label", g)
	}

	shotBrowser, closeShots := newShotBrowser(t)
	defer closeShots()

	hashes := map[string][sha256.Size]byte{}
	shot := func(rel, pagePath, theme, waitJS string, clickJS string) {
		png := captureLiveShot(t, shotBrowser, base+pagePath, theme, waitJS, clickJS)
		if len(png) <= 20000 {
			t.Fatalf("%s: PNG is %d bytes, want >20000", rel, len(png))
		}
		full := filepath.Join(outDir, rel)
		if err := os.WriteFile(full, png, 0o644); err != nil {
			t.Fatalf("%s write: %v", rel, err)
		}
		h := sha256.Sum256(png)
		hashes[rel] = h
		fmt.Printf("WROTE theme=%s path=%s bytes=%d sha256=%x\n", theme, full, len(png), h)
	}

	// 1. Background status BEFORE login (light+dark): not signed in yet.
	for _, theme := range []string{"light", "dark"} {
		shot("live-background-status-before-"+theme+".png",
			"/screens/screens-background-status.html", theme,
			`() => String(document.body.innerText.includes('Not signed in yet.'))`, "")
	}

	// 2. Fixture login, headless, through the API. Login auto-runs the
	// same discover+merge as refresh-models (D47).
	code, out := doJSON(t, http.MethodPost, base+"/api/login", map[string]any{"site": "gemini", "headed": false})
	loginJSON, _ := json.Marshal(out)
	fmt.Fprintf(os.Stderr, "LIVE-LOGIN rc=%d %s\n", code, loginJSON)
	if code != 200 || out["launched"] != true || out["refresh"] != "ok" {
		t.Fatalf("login rc=%d want 200 launched refresh=ok (%v)", code, out)
	}
	if out["label"] != "Hydrogen" {
		t.Fatalf("login label=%v want Hydrogen", out["label"])
	}

	// Status AFTER login, from the live API.
	st = getStatus(t, base)
	stJSON, _ = json.Marshal(st)
	fmt.Fprintf(os.Stderr, "LIVE-STATUS-AFTER %s\n", stJSON)
	if g := st.site("gemini"); !g.SignedInPresent || g.LastModelLabel != "Hydrogen" || !g.BrowserRunning || !st.SessionActive {
		t.Fatalf("after login gemini=%+v session=%v want signed in, label Hydrogen, running, session active", g, st.SessionActive)
	}

	// 3. Background status AFTER login (light+dark): signed-in state must
	// show from the live /api/status the page fetched.
	for _, theme := range []string{"light", "dark"} {
		shot("live-background-status-signedin-"+theme+".png",
			"/screens/screens-background-status.html", theme,
			`() => String(document.body.innerText.includes('Model now showing: Hydrogen'))`, "")
	}

	// 4. Login-flow page as served, after login (light+dark): its live
	// tags now read "browser running now".
	for _, theme := range []string{"light", "dark"} {
		shot("live-login-flow-"+theme+".png",
			"/screens/screens-login-flow.html", theme,
			`() => String(document.body.innerText.includes('browser running now'))`, "")
	}

	// 5. Explicit /api/refresh-models on the fixture site (merged catalog).
	code, out = doJSON(t, http.MethodPost, base+"/api/refresh-models", map[string]any{"site": "gemini"})
	refreshJSON, _ := json.Marshal(out)
	fmt.Fprintf(os.Stderr, "LIVE-REFRESH rc=%d %s\n", code, refreshJSON)
	if code != 200 {
		t.Fatalf("refresh rc=%d want 200 (%v)", code, out)
	}
	entries, _ := out["entries"].([]any)
	for _, e := range entries {
		m, _ := e.(map[string]any)
		fmt.Fprintf(os.Stderr, "LIVE-REFRESH-ENTRY value=%v name=%v locked=%v offered=%v desc=%q\n",
			m["value"], m["name"], m["locked"], m["offered"], fmt.Sprint(m["description"]))
	}

	// 6. Model-picker page (light+dark) after clicking its own Refresh
	// button for Gemini: merged rows render (Aurora new, Carbon locked).
	for _, theme := range []string{"light", "dark"} {
		shot("live-model-picker-"+theme+".png",
			"/screens/screens-model-picker.html", theme,
			`() => String(document.body.innerText.includes('Aurora') && document.body.innerText.includes('(locked)'))`,
			`() => { const b = document.querySelector('[data-refresh="gemini"]'); if (!b) return 'missing'; b.click(); return 'clicked'; }`)
	}

	// Light must differ from dark for each pair.
	for _, pair := range [][2]string{
		{"live-background-status-before-light.png", "live-background-status-before-dark.png"},
		{"live-background-status-signedin-light.png", "live-background-status-signedin-dark.png"},
		{"live-login-flow-light.png", "live-login-flow-dark.png"},
		{"live-model-picker-light.png", "live-model-picker-dark.png"},
	} {
		if hashes[pair[0]] == hashes[pair[1]] {
			t.Fatalf("light/dark identical for %s and %s", pair[0], pair[1])
		}
		fmt.Fprintf(os.Stderr, "LIVE-PAIR-DIFFERS light=%s dark=%s\n", pair[0], pair[1])
	}

	// Catalog on disk (the merge the screenshots render from).
	catRaw, err := os.ReadFile(filepath.Join(profile, "catalog.json"))
	if err != nil {
		t.Fatalf("catalog.json after refresh: %v", err)
	}
	fmt.Fprintf(os.Stderr, "LIVE-CATALOG bytes=%d sha256=%x containsAurora=%v containsLocked=%v\n",
		len(catRaw), sha256.Sum256(catRaw), strings.Contains(string(catRaw), "Aurora"), strings.Contains(string(catRaw), "(locked)"))
	if !strings.Contains(string(catRaw), "Aurora") || !strings.Contains(string(catRaw), "(locked)") {
		t.Fatalf("catalog.json missing Aurora/(locked): %s", catRaw)
	}

	// Logout ends the session browser gracefully.
	code, out = doJSON(t, http.MethodPost, base+"/api/logout", map[string]any{})
	logoutJSON, _ := json.Marshal(out)
	fmt.Fprintf(os.Stderr, "LIVE-LOGOUT rc=%d %s\n", code, logoutJSON)
	if code != 200 || out["stopped"] != true {
		t.Fatalf("logout rc=%d want 200 stopped=true (%v)", code, out)
	}
	st = getStatus(t, base)
	if st.SessionActive || st.site("gemini").BrowserRunning {
		t.Fatalf("after logout still active/running: %+v", st)
	}
	fmt.Fprintf(os.Stderr, "LIVE-CAPTURE-DONE out=%s\n", outDir)
}

// newShotBrowser launches the screenshot browser the choosershot way:
// explicit temp --user-data-dir, headless, NoSandbox.
func newShotBrowser(t *testing.T) (*rod.Browser, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	profile, err := os.MkdirTemp("", "liveshot-profile-*")
	if err != nil {
		cancel()
		t.Fatalf("shot profile dir: %v", err)
	}
	l := launcher.New()
	l.UserDataDir(profile)
	l.Headless(true)
	l.NoSandbox(true)
	l.Context(ctx)
	url, err := l.Launch()
	if err != nil {
		cancel()
		_ = os.RemoveAll(profile)
		t.Fatalf("rod launch: %v", err)
	}
	browser := rod.New().NoDefaultDevice().ControlURL(url)
	if err := browser.Connect(); err != nil {
		l.Kill()
		cancel()
		_ = os.RemoveAll(profile)
		t.Fatalf("rod connect: %v", err)
	}
	return browser, func() {
		_ = browser.Close()
		l.Kill()
		cancel()
		_ = os.RemoveAll(profile)
	}
}

// captureLiveShot renders one theme of one served page, following
// cmd/choosershot: 900x1500 device metrics, CDP emulated
// prefers-color-scheme, the page's own [data-theme] attribute, then
// Page.captureScreenshot beyond the viewport. No reload after theming:
// the model-picker page's refreshed rows live only in the page, and the
// pages' dark CSS also hangs off [data-theme="dark"], so the shot is
// right without one.
func captureLiveShot(t *testing.T, browser *rod.Browser, url, theme, waitJS, clickJS string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	page, err := browser.Context(ctx).Page(proto.TargetCreateTarget{URL: url})
	if err != nil {
		t.Fatalf("%s %s: open page: %v", url, theme, err)
	}
	defer func() { _ = page.Close() }()
	if err := page.Context(ctx).WaitLoad(); err != nil {
		t.Fatalf("%s %s: waitload: %v", url, theme, err)
	}

	call := func(method string, params map[string]any) ([]byte, error) {
		return page.Context(ctx).Call(ctx, string(page.SessionID), method, params)
	}
	if _, err := call("Emulation.setDeviceMetricsOverride", map[string]any{
		"width": 900, "height": 1500, "deviceScaleFactor": 1, "mobile": false,
	}); err != nil {
		t.Fatalf("%s %s: setDeviceMetricsOverride: %v", url, theme, err)
	}
	if _, err := call("Emulation.setEmulatedMedia", map[string]any{
		"media": "prefers-color-scheme",
		"features": []any{
			map[string]any{"name": "prefers-color-scheme", "value": theme},
		},
	}); err != nil {
		t.Fatalf("%s %s: setEmulatedMedia(%s): %v", url, theme, theme, err)
	}
	attrJS := "() => (document.documentElement.removeAttribute('data-theme'))"
	if theme == "dark" {
		attrJS = "() => (document.documentElement.setAttribute('data-theme', 'dark'))"
	}
	if _, err := page.Context(ctx).Eval(attrJS); err != nil {
		t.Fatalf("%s %s: set data-theme: %v", url, theme, err)
	}
	res, err := page.Context(ctx).Eval("() => (String(window.matchMedia('(prefers-color-scheme: dark)').matches))")
	if err != nil {
		t.Fatalf("%s %s: matchMedia eval: %v", url, theme, err)
	}
	fmt.Printf("theme=%s url=%s prefersDark=%s\n", theme, url, res.Value.Str())

	if clickJS != "" {
		r, err := page.Context(ctx).Eval(clickJS)
		if err != nil {
			t.Fatalf("%s %s: click eval: %v", url, theme, err)
		}
		fmt.Printf("click theme=%s result=%s\n", theme, r.Value.Str())
		if r.Value.Str() != "clicked" {
			t.Fatalf("%s %s: refresh button click result=%q want clicked", url, theme, r.Value.Str())
		}
	}

	// Poll until the page shows the live state this shot claims, so a
	// slow /api/status or refresh cannot pass silently.
	deadline := time.Now().Add(30 * time.Second)
	last := ""
	for time.Now().Before(deadline) {
		r, err := page.Context(ctx).Eval(waitJS)
		if err == nil {
			last = r.Value.Str()
			if last == "true" {
				break
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	if last != "true" {
		bodyRes, _ := page.Context(ctx).Eval("() => document.body.innerText.slice(0, 600)")
		body := ""
		if bodyRes != nil {
			body = bodyRes.Value.Str()
		}
		t.Fatalf("%s %s: live state never appeared (last=%q, body start=%q)", url, theme, last, body)
	}

	time.Sleep(500 * time.Millisecond)

	raw, err := call("Page.captureScreenshot", map[string]any{
		"format": "png", "captureBeyondViewport": true, "fromSurface": true,
	})
	if err != nil {
		t.Fatalf("%s %s: Page.captureScreenshot: %v", url, theme, err)
	}
	var reply map[string]any
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatalf("%s %s: screenshot reply parse: %v (raw=%s)", url, theme, err, truncateLive(raw, 200))
	}
	dataStr, _ := reply["data"].(string)
	if dataStr == "" {
		result, _ := reply["result"].(map[string]any)
		dataStr, _ = result["data"].(string)
	}
	if dataStr == "" {
		t.Fatalf("%s %s: screenshot reply has no result.data (raw=%s)", url, theme, truncateLive(raw, 200))
	}
	png, err := base64.StdEncoding.DecodeString(dataStr)
	if err != nil {
		t.Fatalf("%s %s: screenshot base64 decode: %v", url, theme, err)
	}
	return png
}

func truncateLive(b []byte, n int) string {
	s := string(b)
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}
