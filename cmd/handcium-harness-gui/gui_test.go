package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jayptl-me/handcium-harness/internal/browserdriver"
)

// fixtureSite is one fake site shaped like Gemini's picker, which is the
// shape models.Page/Menus read: a "Open mode picker" trigger button whose
// text is the current label, and menuitemradio rows shown on click. A fake
// sign-in button sets a persistent cookie + localStorage exactly like the
// cross-driver fixtures. Menu rows: two anticipated names (Auto, Hydrogen),
// one NEW name (Aurora, in no shipped catalog), one anticipated-but-locked
// row (Carbon, "locked upgrade").
func fixtureSite(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>Fixture chat</title></head><body>
<button id="signin" onclick="document.cookie='fixture=unit9; path=/; max-age=86400';localStorage.setItem('fixture','unit9');this.textContent='Signed in';">Sign in</button>
<button aria-label="Open mode picker, currently Hydrogen" id="picker" onclick="var m=document.getElementById('menu');m.hidden=!m.hidden;">Hydrogen</button>
<div id="menu" hidden>
<div role="menuitemradio">Auto adapts to your needs</div>
<div role="menuitemradio">Hydrogen everyday help</div>
<div role="menuitemradio">Aurora</div>
<div role="menuitemradio">Carbon locked upgrade</div>
</div>
</body></html>`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

type siteStatus struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	ProfilePresent  bool   `json:"profilePresent"`
	SignedInPresent bool   `json:"signedInPresent"`
	LastModelLabel  string `json:"lastModelLabel"`
	Driver          string `json:"driver"`
	BrowserRunning  bool   `json:"browserRunning"`
	DetachedPresent bool   `json:"detachedStatePresent"`
	BrowserPID      int    `json:"browserPID"`
	SessionActive   bool   `json:"sessionActive"`
}

type statusResp struct {
	OK            bool         `json:"ok"`
	Driver        string       `json:"driver"`
	SessionActive bool         `json:"sessionActive"`
	ActiveSite    string       `json:"activeSite"`
	ProfileDir    string       `json:"profileDir"`
	Sites         []siteStatus `json:"sites"`
}

func (s statusResp) site(id string) siteStatus {
	for _, x := range s.Sites {
		if x.ID == id {
			return x
		}
	}
	return siteStatus{}
}

func newTestGUI(t *testing.T, fixtureURL string) (*httptest.Server, string) {
	t.Helper()
	profile := filepath.Join(t.TempDir(), "profile")
	designDir := filepath.Join(t.TempDir(), "design")
	if err := os.MkdirAll(designDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(designDir, "screens-login-flow.html"), []byte("<html><body>Sign in once</body></html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(Config{
		ProfileDir: profile,
		DesignDir:  designDir,
		SiteHomes:  map[string]string{"gemini": fixtureURL},
		NewBrowser: func(choice, prof string) browserdriver.Browser {
			return browserdriver.NewRod(prof)
		},
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, profile
}

func doJSON(t *testing.T, method, url string, body any) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("%s %s: non-JSON response %q: %v", method, url, data, err)
		}
	}
	return resp.StatusCode, out
}

func getStatus(t *testing.T, base string) statusResp {
	t.Helper()
	resp, err := http.Get(base + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var st statusResp
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatalf("status: %v (%s)", err, data)
	}
	if resp.StatusCode != 200 || !st.OK {
		t.Fatalf("status rc=%d body=%s", resp.StatusCode, data)
	}
	return st
}

// Pure merge precedence (no browser): discovered-offered first in menu
// order, locked rows suffixed and flagged, shipped-not-offered kept marked.
func TestGUIMergeCatalogPrecedence(t *testing.T) {
	got := buildMergedCatalog("gemini", "Hydrogen", []discoveredRow{
		{Text: "Auto adapts to your needs"},
		{Text: "Hydrogen everyday help"},
		{Text: "Aurora"},
		{Text: "Carbon locked upgrade", Locked: true},
	})
	byValue := map[string]catalogEntry{}
	for _, e := range got.Entries {
		byValue[e.Value] = e
	}
	if len(got.Entries) != 5 {
		t.Fatalf("entries=%d want 5 (4 discovered + neon not offered): %+v", len(got.Entries), got.Entries)
	}
	if got.Entries[0].Value != "auto" || got.Entries[2].Value != "aurora" {
		t.Fatalf("discovered order/naming wrong: %+v", got.Entries)
	}
	if !byValue["aurora"].Offered || byValue["aurora"].Source != "discovered" {
		t.Fatalf("new name not discovered-offered: %+v", byValue["aurora"])
	}
	if c := byValue["carbon"]; !c.Locked || !strings.Contains(c.Description, "(locked)") {
		t.Fatalf("locked row not suffixed/flagged: %+v", c)
	}
	if n := byValue["neon"]; n.Offered || n.Source != "anticipated" || !strings.Contains(n.Description, "(not offered on this account)") {
		t.Fatalf("shipped-not-offered row not kept marked: %+v", n)
	}
}

// The full fixture loop: status before login (not signed in) -> idle driver
// persist -> login (headless, auto-refresh on every sign-in) -> status
// signed-in present -> second login refused -> refresh merged catalog ->
// driver switch refused while active -> logout -> driver switch persists.
func TestGUIStatusLoginRefreshDriverLogout(t *testing.T) {
	fix := fixtureSite(t)
	ts, profile := newTestGUI(t, fix.URL)
	// Best-effort cleanup if an assertion fails mid-session.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/logout", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
	})

	// Screens are served.
	resp, err := http.Get(ts.URL + "/screens/screens-login-flow.html")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "Sign in once") {
		t.Fatalf("screen serve rc=%d len=%d", resp.StatusCode, len(body))
	}

	// 1. Status before login: not signed in, no label, default driver.
	st := getStatus(t, ts.URL)
	if len(st.Sites) != 4 {
		t.Fatalf("status sites=%d want 4: %+v", len(st.Sites), st.Sites)
	}
	g := st.site("gemini")
	if g.SignedInPresent || g.LastModelLabel != "" || g.ProfilePresent || g.BrowserRunning {
		t.Fatalf("before login gemini=%+v want not signed in / no label / no profile / not running", g)
	}
	if st.Driver != "bring" {
		t.Fatalf("default driver=%q want bring", st.Driver)
	}

	// Driver choice persists while idle; a bogus choice is refused.
	code, out := doJSON(t, http.MethodPost, ts.URL+"/api/driver", map[string]any{"choice": "bogus"})
	if code != 400 {
		t.Fatalf("bogus driver rc=%d want 400 (%v)", code, out)
	}
	code, out = doJSON(t, http.MethodPost, ts.URL+"/api/driver", map[string]any{"choice": "bring"})
	if code != 200 {
		t.Fatalf("idle driver rc=%d want 200 (%v)", code, out)
	}
	if _, err := os.Stat("/usr/bin/chromium"); err != nil {
		if _, err2 := os.Stat("/usr/bin/google-chrome"); err2 != nil {
			if os.Getenv("HANDCIUM_TEST_CHROME") == "" {
				t.Skip("no Chromium binary installed for live GUI login/refresh leg")
			}
		}
	}
	cfgFile, err := os.ReadFile(filepath.Join(profile, "harness-config.json"))
	if err != nil {
		t.Fatalf("driver config not persisted: %v", err)
	}
	if !strings.Contains(string(cfgFile), `"bring"`) {
		t.Fatalf("driver config=%s want bring", cfgFile)
	}

	// 3. Login (headless fixture). Must auto-run the same merge as
	// refresh-models (D47: refresh on every sign-in) — catalog.json on
	// disk right after login is the proof.
	code, out = doJSON(t, http.MethodPost, ts.URL+"/api/login", map[string]any{"site": "gemini", "headed": false})
	if code != 200 {
		t.Fatalf("login rc=%d want 200 (%v)", code, out)
	}
	if out["launched"] != true || out["refresh"] != "ok" {
		t.Fatalf("login launched/refresh=%v/%v want true/ok (%v)", out["launched"], out["refresh"], out)
	}
	catRaw, err := os.ReadFile(filepath.Join(profile, "catalog.json"))
	if err != nil {
		t.Fatalf("login did not auto-merge catalog.json: %v", err)
	}
	if !strings.Contains(string(catRaw), "Aurora") || !strings.Contains(string(catRaw), "(locked)") {
		t.Fatalf("auto-merged catalog missing new/locked rows: %s", catRaw)
	}
	fmt.Fprintf(os.Stderr, "login auto-merge catalog.json bytes=%d\n", len(catRaw))

	// 4. Status now shows signed-in state present + last label.
	st = getStatus(t, ts.URL)
	g = st.site("gemini")
	if !g.SignedInPresent || g.LastModelLabel != "Hydrogen" || !g.BrowserRunning || !st.SessionActive {
		t.Fatalf("after login gemini=%+v session=%v want signed in, label Hydrogen, running, session active", g, st.SessionActive)
	}

	// 5. Single-browser rule: a concurrent login is refused plainly.
	code, out = doJSON(t, http.MethodPost, ts.URL+"/api/login", map[string]any{"site": "claude", "headed": false})
	if code != 409 || !strings.Contains(fmt.Sprint(out["error"]), "already active") {
		t.Fatalf("second login rc=%d out=%v want 409 already active", code, out)
	}

	// 6. Refresh-models returns the merged list.
	code, out = doJSON(t, http.MethodPost, ts.URL+"/api/refresh-models", map[string]any{"site": "gemini"})
	if code != 200 {
		t.Fatalf("refresh rc=%d want 200 (%v)", code, out)
	}
	entries, _ := out["entries"].([]any)
	if len(entries) != 5 {
		t.Fatalf("refresh entries=%d want 5 (%v)", len(entries), out)
	}
	found := map[string]map[string]any{}
	for _, e := range entries {
		m, _ := e.(map[string]any)
		found[fmt.Sprint(m["value"])] = m
	}
	if _, ok := found["aurora"]; !ok {
		t.Fatalf("refresh missing new name aurora: %v", entries)
	}
	if found["carbon"]["locked"] != true || !strings.Contains(fmt.Sprint(found["carbon"]["description"]), "(locked)") {
		t.Fatalf("refresh carbon not locked-suffixed: %v", found["carbon"])
	}
	if found["neon"]["offered"] != false {
		t.Fatalf("refresh neon should be shipped-not-offered: %v", found["neon"])
	}

	// 7. Driver switch REFUSED while the login session is active.
	code, out = doJSON(t, http.MethodPost, ts.URL+"/api/driver", map[string]any{"choice": "maximum"})
	if code != 409 || !strings.Contains(fmt.Sprint(out["error"]), "active") {
		t.Fatalf("driver while active rc=%d out=%v want 409 active", code, out)
	}
	cfgFile, _ = os.ReadFile(filepath.Join(profile, "harness-config.json"))
	if !strings.Contains(string(cfgFile), `"bring"`) {
		t.Fatalf("refused driver switch changed config: %s", cfgFile)
	}

	// 8. Logout: graceful stop, session ends (profile/catalog kept).
	code, out = doJSON(t, http.MethodPost, ts.URL+"/api/logout", map[string]any{})
	if code != 200 || out["stopped"] != true {
		t.Fatalf("logout rc=%d out=%v want 200 stopped=true", code, out)
	}
	st = getStatus(t, ts.URL)
	g = st.site("gemini")
	if g.BrowserRunning || st.SessionActive {
		t.Fatalf("after logout still running: %+v session=%v", g, st.SessionActive)
	}
	if !g.SignedInPresent {
		t.Fatalf("after logout signed-in state should persist in profile (catalog): %+v", g)
	}

	// 9. Driver switch now persists while idle.
	code, out = doJSON(t, http.MethodPost, ts.URL+"/api/driver", map[string]any{"choice": "ownchrome"})
	if code != 200 {
		t.Fatalf("driver after logout rc=%d want 200 (%v)", code, out)
	}
	st = getStatus(t, ts.URL)
	if st.Driver != "ownchrome" {
		t.Fatalf("driver after switch=%q want ownchrome", st.Driver)
	}
	cfgFile, _ = os.ReadFile(filepath.Join(profile, "harness-config.json"))
	if !strings.Contains(string(cfgFile), `"ownchrome"`) {
		t.Fatalf("switched driver not persisted: %s", cfgFile)
	}
}

// Headed launch is proven only under a display (xvfb-run on the VM wraps
// the whole test run). Without DISPLAY it SKIPs — headed on a headless
// host stays NOT RUN, never a fake green.
func TestGUIHeadedLoginUnderDisplay(t *testing.T) {
	if os.Getenv("DISPLAY") == "" {
		t.Skip("NOT RUN: no DISPLAY (run under xvfb-run to prove headed)")
	}
	fix := fixtureSite(t)
	ts, _ := newTestGUI(t, fix.URL)
	t.Cleanup(func() {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/logout", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	})
	code, out := doJSON(t, http.MethodPost, ts.URL+"/api/login", map[string]any{"site": "gemini", "headed": true})
	if code != 200 || out["launched"] != true {
		t.Fatalf("headed login rc=%d out=%v want 200 launched", code, out)
	}
	st := getStatus(t, ts.URL)
	if !st.site("gemini").SignedInPresent {
		t.Fatalf("headed login: signed-in state not present after auto-refresh: %+v", st.site("gemini"))
	}
	code, out = doJSON(t, http.MethodPost, ts.URL+"/api/logout", map[string]any{})
	if code != 200 {
		t.Fatalf("headed logout rc=%d (%v)", code, out)
	}
}
