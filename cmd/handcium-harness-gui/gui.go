package main

// Local GUI server for the harness screens (Unit 9, PLAN §3.4/§3.5, D47).
//
// Binds loopback only, serves design/*.html under /screens/, and exposes
// the JSON API the three answerable screens call:
//
//	GET  /api/status         per-site profile/browser/label/driver state (never secrets)
//	POST /api/login          {site, headed} start the configured driver at the site's Home
//	POST /api/refresh-models {site} discover the site picker and merge into catalog.json
//	POST /api/driver         {choice: bring|ownchrome|maximum} persist driver choice
//	POST /api/logout         graceful stop (+ clearProfile only when explicitly asked)
//
// Rules that hold here (PLAN §3.2, D47):
//   - One browser at a time: a login while a session is active, and any
//     driver switch while a session is active, are REFUSED with a plain
//     error. Driver switches happen only when idle.
//   - Model refresh runs on EVERY sign-in: the login handler calls the
//     same discover+merge used by /api/refresh-models (best effort there:
//     a headed login has not been completed by the human yet, so a picker
//     that cannot be read yet defers the refresh instead of failing the
//     launch). The fixture test proves catalog.json exists right after
//     login, which is the proof that call exists.
//   - One profile directory total (D9) holds the browser profile, the
//     driver choice (harness-config.json) and the merged model catalog
//     (catalog.json). No cookie or secret value ever leaves this process:
//     /api/status reports presence booleans and the last model label only.
//
// Driver ops use context.Background() (not the HTTP request context):
// rod's launcher lifetime is tied to its Start context, and the existing
// driver tests launch the same way. A launch that hangs would hang the
// handler — accepted for this local single-user server, noted honestly.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jayptl-me/handcium-harness/internal/browserdriver"

	"github.com/jayptl-me/handcium-harness/models"
	"github.com/jayptl-me/handcium-harness/sites"
	"github.com/jayptl-me/handcium-harness/turn"
)

const (
	configFileName   = "harness-config.json"
	catalogFileName  = "catalog.json"
	detachedFileName = "handcium-detached.json"

	driverBring     = "bring"     // rod + the browser we bring (default)
	driverOwnChrome = "ownchrome" // chromedp + a browser already on this computer
	driverMaximum   = "maximum"   // playwright-go, maximum control
)

// siteOrder is the order the screens and status use.
var siteOrder = []string{"chatgpt", "claude", "gemini", "mistral"}

// Config configures a Server. SiteHomes and NewBrowser are injection
// points for tests (fixture site URL, rod-only factory); a nil NewBrowser
// uses the real per-choice factory.
type Config struct {
	ProfileDir string
	DesignDir  string
	SiteHomes  map[string]string
	NewBrowser func(choice, profileDir string) browserdriver.Browser
}

// Server is the GUI server state: at most one active browser session.
type Server struct {
	cfg Config

	mu         sync.Mutex
	active     bool
	activeSite string
	browser    browserdriver.Browser
	tab        turn.Tab
}

// NewServer builds a Server from cfg (defaults filled in).
func NewServer(cfg Config) *Server {
	if cfg.ProfileDir == "" {
		cfg.ProfileDir = defaultProfileDir()
	}
	if cfg.DesignDir == "" {
		cfg.DesignDir = "design"
	}
	if cfg.NewBrowser == nil {
		cfg.NewBrowser = defaultFactory
	}
	return &Server{cfg: cfg}
}

// Handler returns the full HTTP handler (API + screens + index).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/api/login", s.handleLogin)
	mux.HandleFunc("/api/refresh-models", s.handleRefresh)
	mux.HandleFunc("/api/driver", s.handleDriver)
	mux.HandleFunc("/api/logout", s.handleLogout)
	mux.HandleFunc("/screens/", s.handleScreen)
	mux.HandleFunc("/", s.handleIndex)
	return mux
}

func defaultFactory(choice, profileDir string) browserdriver.Browser {
	switch choice {
	case driverOwnChrome:
		return browserdriver.NewChromedp(profileDir)
	case driverMaximum:
		return browserdriver.NewPlaywright(profileDir)
	default: // bring, and anything unreadable in the config file
		return browserdriver.NewRod(profileDir)
	}
}

func defaultProfileDir() string {
	if v := os.Getenv("HANDCIUM_HARNESS_PROFILE"); v != "" {
		return v
	}
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "handcium-harness", "profile")
	}
	return filepath.Join("handcium-harness-profile")
}

// ---- small HTTP helpers ----------------------------------------------------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, format string, args ...any) {
	writeJSON(w, code, map[string]any{"ok": false, "error": fmt.Sprintf(format, args...)})
}

func decodeBody(r *http.Request, v any) error {
	if r.Body == nil {
		return nil
	}
	defer r.Body.Close()
	err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
	if err == io.EOF {
		return nil
	}
	return err
}

// ---- site / driver-choice helpers ------------------------------------------

func (s *Server) homeFor(siteID string) (string, error) {
	site, err := sites.Get(siteID)
	if err != nil {
		return "", err
	}
	if home, ok := s.cfg.SiteHomes[site.ID]; ok && home != "" {
		return home, nil
	}
	return site.Home, nil
}

func displayName(siteID string) string {
	if n, ok := models.SiteNames[siteID]; ok {
		return n
	}
	return siteID
}

func validDriverChoice(choice string) bool {
	switch choice {
	case driverBring, driverOwnChrome, driverMaximum:
		return true
	}
	return false
}

type driverConfig struct {
	Driver string `json:"driver"`
}

func (s *Server) configPath() string { return filepath.Join(s.cfg.ProfileDir, configFileName) }
func (s *Server) catalogPath() string {
	return filepath.Join(s.cfg.ProfileDir, catalogFileName)
}

func (s *Server) loadDriverChoice() string {
	data, err := os.ReadFile(s.configPath())
	if err != nil {
		return driverBring
	}
	var c driverConfig
	if json.Unmarshal(data, &c) != nil || !validDriverChoice(c.Driver) {
		return driverBring
	}
	return c.Driver
}

func (s *Server) saveDriverChoice(choice string) error {
	if err := os.MkdirAll(s.cfg.ProfileDir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(driverConfig{Driver: choice}, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.configPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.configPath())
}

// ---- catalog (catalog.json) -------------------------------------------------

type catalogEntry struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Source      string `json:"source"` // discovered | anticipated
	Offered     bool   `json:"offered"`
	Locked      bool   `json:"locked"`
}

type siteCatalog struct {
	Site      string         `json:"site"`
	Label     string         `json:"label"`
	UpdatedAt string         `json:"updatedAt"`
	Entries   []catalogEntry `json:"entries"`
}

type catalogFile struct {
	UpdatedAt string                 `json:"updatedAt"`
	Sites     map[string]siteCatalog `json:"sites"`
}

// discoveredRow is one row read from a site's open picker.
type discoveredRow struct {
	Text   string
	Locked bool
}

// buildMergedCatalog merges discovered picker rows over a site's shipped
// (anticipated) catalog. Precedence (PLAN §3.5): discovered-offered rows
// first, in the order the page offered them, then shipped rows the page
// did not offer, kept and marked "(not offered on this account)". Locked
// discovered rows are suffixed "(locked)" and flagged. A discovered name
// that matches nothing shipped becomes a new row (value = slug of its
// text); its exact match is models.Match, the same matching Switch uses.
func buildMergedCatalog(siteID, label string, discovered []discoveredRow) siteCatalog {
	cat := models.Catalog(siteID)
	byValue := make(map[string]models.Entry, len(cat))
	for _, e := range cat {
		byValue[e.Value] = e
	}
	seen := map[string]bool{}
	entries := []catalogEntry{}
	for _, d := range discovered {
		text := strings.TrimSpace(d.Text)
		if text == "" {
			continue
		}
		locked := d.Locked || models.Locked(text)
		var val, name, desc string
		if v, ok := models.Match(text, siteID); ok {
			e := byValue[v]
			val, name, desc = e.Value, e.Name, e.Description
			if locked {
				desc = suffixLocked(desc)
			}
		} else {
			val, name, desc = slugify(text), text, "discovered on your account"
			if locked {
				desc = suffixLocked(desc)
			}
		}
		if val == "" || seen[val] {
			continue
		}
		seen[val] = true
		entries = append(entries, catalogEntry{
			Value: val, Name: name, Description: desc,
			Source: "discovered", Offered: true, Locked: locked,
		})
	}
	for _, e := range cat {
		if seen[e.Value] {
			continue
		}
		entries = append(entries, catalogEntry{
			Value: e.Value, Name: e.Name,
			Description: e.Description + " (not offered on this account)",
			Source:      "anticipated", Offered: false, Locked: models.Locked(e.Description),
		})
	}
	return siteCatalog{
		Site: siteID, Label: label,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		Entries:   entries,
	}
}

func suffixLocked(desc string) string {
	if strings.Contains(desc, "(locked)") {
		return desc
	}
	return desc + " (locked)"
}

func slugify(text string) string {
	var b strings.Builder
	lastDash := true // trims a leading dash
	for _, r := range strings.ToLower(text) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteRune('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return models.Normalize(text)
	}
	return out
}

func (s *Server) loadCatalog() catalogFile {
	cf := catalogFile{Sites: map[string]siteCatalog{}}
	data, err := os.ReadFile(s.catalogPath())
	if err != nil {
		return cf
	}
	if json.Unmarshal(data, &cf) != nil || cf.Sites == nil {
		return catalogFile{Sites: map[string]siteCatalog{}}
	}
	return cf
}

func (s *Server) saveCatalog(cf catalogFile) error {
	if err := os.MkdirAll(s.cfg.ProfileDir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cf, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.catalogPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.catalogPath())
}

// ---- browser session --------------------------------------------------------

type detachedRecord struct {
	ControlURL string `json:"controlURL"`
	HTTPURL    string `json:"httpURL"`
	PID        int    `json:"pid"`
}

// launchLocked starts the configured driver and opens the site's Home.
// Caller holds s.mu and has checked no session is active.
func (s *Server) launchLocked(ctx context.Context, siteID string, headed bool) error {
	home, err := s.homeFor(siteID)
	if err != nil {
		return err
	}
	br := s.cfg.NewBrowser(s.loadDriverChoice(), s.cfg.ProfileDir)
	if err := br.Start(ctx, headed); err != nil {
		return fmt.Errorf("could not start the browser: %w", err)
	}
	tab, _, err := br.Driver().Claim(ctx, home, true, 0)
	if err != nil {
		_ = br.Stop()
		return fmt.Errorf("could not open %s: %w", displayName(siteID), err)
	}
	s.browser, s.tab, s.activeSite, s.active = br, tab, siteID, true
	return nil
}

// stopLocked ends the active session gracefully (profile flushed by the
// driver's Stop). Caller holds s.mu.
func (s *Server) stopLocked() (bool, error) {
	if !s.active {
		return false, nil
	}
	br := s.browser
	s.browser, s.tab, s.activeSite, s.active = nil, nil, "", false
	if br == nil {
		return true, nil
	}
	if err := br.Stop(); err != nil {
		return true, err
	}
	return true, nil
}

// ---- discovery (models.Page confirm -> click trigger -> Menus -> expand) ---

func coordOf(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case json.Number:
		f, _ := n.Float64()
		return f
	}
	return 0
}

// jsStringValue reads a models.Tab script result as JSON text, the same
// normalisation models.jsString does internally for its own reads.
func jsStringValue(tab models.Tab, script string) (string, error) {
	v, err := tab.JS(script)
	if err != nil {
		return "", err
	}
	switch t := v.(type) {
	case nil:
		return "{}", nil
	case string:
		return t, nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
}

func clickMouse(tab models.Tab, x, y float64) error {
	for _, kind := range []string{"mousePressed", "mouseReleased"} {
		if _, err := tab.CDP("Input.dispatchMouseEvent", map[string]any{
			"type": kind, "x": x, "y": y, "button": "left", "clickCount": 1,
		}); err != nil {
			return err
		}
	}
	return nil
}

func dismissMenu(tab models.Tab) {
	for _, kind := range []string{"keyDown", "keyUp"} {
		_, _ = tab.CDP("Input.dispatchKeyEvent", map[string]any{
			"type": kind, "key": "Escape", "code": "Escape",
			"windowsVirtualKeyCode": 27, "nativeVirtualKeyCode": 27,
		})
	}
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// enumerateMenu reads the open picker's rows (text only, in page order).
func enumerateMenu(ctx context.Context, tab models.Tab, siteID string) []string {
	script := models.Menus[siteID]
	if script == "" {
		script = models.Menu
	}
	raw, err := jsStringValue(tab, script)
	if err != nil {
		return nil
	}
	var doc struct {
		Items []struct {
			Text string `json:"text"`
		} `json:"items"`
	}
	if json.Unmarshal([]byte(raw), &doc) != nil {
		return nil
	}
	out := make([]string, 0, len(doc.Items))
	for _, it := range doc.Items {
		if strings.TrimSpace(it.Text) != "" {
			out = append(out, it.Text)
		}
	}
	return out
}

// clickSignInIfPresent clicks the site's own visible Sign in / Log in
// entry, if one is on the page, with a real mouse press at its centre
// (the same idiom models.Switch uses for picker rows). Best effort by
// design: the human finishes the sign-in in the window; on the fixture
// this is the button that stamps the login. No credentials are ever
// typed by this code.
const signInFinder = `(() => {
  const els = [...document.querySelectorAll('button,[role="button"],a')];
  const el = els.find(e => {
    const r = e.getBoundingClientRect();
    const t = (e.innerText || e.getAttribute('aria-label') || '').toLowerCase().trim();
    return r.width > 0 && r.height > 0 &&
      (t === 'sign in' || t === 'log in' || t === 'login' ||
       t.startsWith('sign in') || t.startsWith('log in'));
  });
  if (!el) return JSON.stringify({ok: false});
  const r = el.getBoundingClientRect();
  return JSON.stringify({ok: true,
    x: Math.round(r.left + r.width / 2), y: Math.round(r.top + r.height / 2)});
})()`

func clickSignInIfPresent(ctx context.Context, tab models.Tab) {
	raw, err := jsStringValue(tab, signInFinder)
	if err != nil {
		return
	}
	var hit struct {
		OK bool    `json:"ok"`
		X  float64 `json:"x"`
		Y  float64 `json:"y"`
	}
	if json.Unmarshal([]byte(raw), &hit) != nil || !hit.OK || hit.X == 0 || hit.Y == 0 {
		return
	}
	if err := clickMouse(tab, hit.X, hit.Y); err == nil {
		sleepCtx(ctx, 400*time.Millisecond)
	}
}

// discoverAndMergeLocked reads the site's picker on tab and merges the
// offered rows into catalog.json. This is THE merge function shared by
// /api/refresh-models and the login auto-refresh (D47). Caller holds s.mu.
func (s *Server) discoverAndMergeLocked(ctx context.Context, siteID string, tab turn.Tab) (siteCatalog, error) {
	var mt models.Tab = browserdriver.AsModelsTab(ctx, tab)

	page := models.Page(mt, siteID)
	ok, _ := page["ok"].(bool)
	label, _ := page["label"].(string)
	if !ok {
		why, _ := page["why"].(string)
		suffix := ""
		if why != "" {
			suffix = " (" + why + ")"
		}
		return siteCatalog{}, fmt.Errorf("could not read the %s model picker — the page may not be signed in yet%s", displayName(siteID), suffix)
	}
	x, y := coordOf(page["x"]), coordOf(page["y"])
	if x == 0 || y == 0 {
		return siteCatalog{}, fmt.Errorf("the %s model picker is not on screen", displayName(siteID))
	}
	if err := clickMouse(mt, x, y); err != nil {
		return siteCatalog{}, fmt.Errorf("could not open the %s model picker: %w", displayName(siteID), err)
	}
	sleepCtx(ctx, 350*time.Millisecond)
	texts := enumerateMenu(ctx, mt, siteID)
	if len(texts) == 0 {
		// The click may have CLOSED an already-open picker (toggle
		// popovers, and a second refresh in a row): click once more to
		// reopen it before giving up.
		if err := clickMouse(mt, x, y); err == nil {
			sleepCtx(ctx, 350*time.Millisecond)
			texts = enumerateMenu(ctx, mt, siteID)
		}
	}
	if siteID == "claude" {
		// Second pass: older models hide behind "More models"
		// (models.ClaudeExpand), exactly as Switch expands them.
		if _, err := jsStringValue(mt, models.ClaudeExpand); err == nil {
			sleepCtx(ctx, 350*time.Millisecond)
			texts = append(texts, enumerateMenu(ctx, mt, siteID)...)
		}
	}
	dismissMenu(mt)

	rows := make([]discoveredRow, 0, len(texts))
	seenText := map[string]bool{}
	for _, t := range texts {
		if seenText[t] {
			continue
		}
		seenText[t] = true
		rows = append(rows, discoveredRow{Text: t, Locked: models.Locked(t)})
	}
	if len(rows) == 0 {
		return siteCatalog{}, fmt.Errorf("the %s model picker opened but offered no models", displayName(siteID))
	}
	merged := buildMergedCatalog(siteID, label, rows)
	cf := s.loadCatalog()
	if cf.Sites == nil {
		cf.Sites = map[string]siteCatalog{}
	}
	cf.Sites[siteID] = merged
	cf.UpdatedAt = merged.UpdatedAt
	if err := s.saveCatalog(cf); err != nil {
		return siteCatalog{}, fmt.Errorf("could not save the model list: %w", err)
	}
	return merged, nil
}

// ---- API handlers -----------------------------------------------------------

type statusSite struct {
	ID                   string `json:"id"`
	Name                 string `json:"name"`
	Home                 string `json:"home"`
	ProfilePresent       bool   `json:"profilePresent"`
	SignedInPresent      bool   `json:"signedInPresent"`
	LastModelLabel       string `json:"lastModelLabel"`
	Driver               string `json:"driver"`
	BrowserRunning       bool   `json:"browserRunning"`
	DetachedStatePresent bool   `json:"detachedStatePresent"`
	BrowserPID           int    `json:"browserPID"`
	SessionActive        bool   `json:"sessionActive"`
}

type statusResponse struct {
	OK            bool         `json:"ok"`
	Driver        string       `json:"driver"`
	SessionActive bool         `json:"sessionActive"`
	ActiveSite    string       `json:"activeSite,omitempty"`
	ProfileDir    string       `json:"profileDir"`
	Sites         []statusSite `json:"sites"`
}

func probeDetached(httpURL string) bool {
	if httpURL == "" {
		return false
	}
	client := &http.Client{
		Transport: &http.Transport{Proxy: nil},
		Timeout:   400 * time.Millisecond,
	}
	resp, err := client.Get(strings.TrimRight(httpURL, "/") + "/json/version")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "use GET for /api/status")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	choice := s.loadDriverChoice()
	_, statErr := os.Stat(s.cfg.ProfileDir)
	profilePresent := statErr == nil
	cf := s.loadCatalog()

	// Detached-browser state (a browser another process launched for this
	// profile, PLAN §3.2): state file present + recorded pid, running only
	// if its /json/version actually answers. No session of ours, no launch.
	detachedPresent := false
	detachedPID := 0
	detachedRunning := false
	if data, err := os.ReadFile(filepath.Join(s.cfg.ProfileDir, detachedFileName)); err == nil {
		var rec detachedRecord
		if json.Unmarshal(data, &rec) == nil {
			detachedPresent, detachedPID = true, rec.PID
			httpURL := rec.HTTPURL
			if httpURL == "" && rec.ControlURL != "" {
				rest := strings.TrimPrefix(strings.TrimPrefix(rec.ControlURL, "ws://"), "wss://")
				if i := strings.Index(rest, "/"); i >= 0 {
					rest = rest[:i]
				}
				httpURL = "http://" + rest
			}
			detachedRunning = probeDetached(httpURL)
		}
	}

	resp := statusResponse{
		OK: true, Driver: choice, SessionActive: s.active,
		ActiveSite: s.activeSite, ProfileDir: s.cfg.ProfileDir,
	}
	for _, id := range siteOrder {
		home, _ := s.homeFor(id)
		st := statusSite{
			ID: id, Name: displayName(id), Home: home,
			ProfilePresent: profilePresent, Driver: choice,
			DetachedStatePresent: detachedPresent, BrowserPID: detachedPID,
		}
		if cat, has := cf.Sites[id]; has && len(cat.Entries) > 0 {
			st.SignedInPresent = true
			st.LastModelLabel = cat.Label
		}
		if s.active && s.activeSite == id {
			st.SessionActive = true
			st.BrowserRunning = true
			if dp, ok := s.browser.(interface{ DetachedPID() int }); ok && dp.DetachedPID() > 0 {
				st.BrowserPID = dp.DetachedPID()
			}
			if !st.SignedInPresent && s.tab != nil {
				// Live probe only for the active site: a readable picker
				// means the signed-in chat page is showing. Read-only.
				var mt models.Tab = browserdriver.AsModelsTab(context.Background(), s.tab)
				page := models.Page(mt, id)
				if ok, _ := page["ok"].(bool); ok {
					st.SignedInPresent = true
					if st.LastModelLabel == "" {
						st.LastModelLabel, _ = page["label"].(string)
					}
				}
			}
		} else if detachedRunning {
			st.BrowserRunning = true
		}
		resp.Sites = append(resp.Sites, st)
	}
	writeJSON(w, http.StatusOK, resp)
}

type loginRequest struct {
	Site   string `json:"site"`
	Headed bool   `json:"headed"`
}

type loginResponse struct {
	OK           bool           `json:"ok"`
	Site         string         `json:"site"`
	Headed       bool           `json:"headed"`
	Launched     bool           `json:"launched"`
	Refresh      string         `json:"refresh"` // ok | deferred
	RefreshError string         `json:"refreshError,omitempty"`
	Label        string         `json:"label,omitempty"`
	Entries      []catalogEntry `json:"entries,omitempty"`
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "use POST for /api/login")
		return
	}
	var req loginRequest
	if err := decodeBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "could not read the sign-in request: %v", err)
		return
	}
	siteID := strings.ToLower(strings.TrimSpace(req.Site))
	if _, err := s.homeFor(siteID); err != nil {
		writeError(w, http.StatusBadRequest, "no such site %q: this build knows chatgpt, claude, gemini, mistral", req.Site)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active {
		writeError(w, http.StatusConflict,
			"a browser session is already active for %s; log out before signing in again (one browser at a time)", displayName(s.activeSite))
		return
	}
	ctx := context.Background()
	if err := s.launchLocked(ctx, siteID, req.Headed); err != nil {
		writeError(w, http.StatusBadGateway, "%v", err)
		return
	}
	var mt models.Tab = browserdriver.AsModelsTab(ctx, s.tab)
	clickSignInIfPresent(ctx, mt)

	resp := loginResponse{OK: true, Site: siteID, Headed: req.Headed, Launched: true}
	// D47: refresh on EVERY sign-in — the same discover+merge as
	// /api/refresh-models. Best effort at launch time: a headed login the
	// human has not finished yet has no readable picker, so the refresh
	// defers (the session stays open for the human) instead of failing.
	merged, rerr := s.discoverAndMergeLocked(ctx, siteID, s.tab)
	if rerr != nil {
		resp.Refresh = "deferred"
		resp.RefreshError = rerr.Error()
	} else {
		resp.Refresh = "ok"
		resp.Label = merged.Label
		resp.Entries = merged.Entries
	}
	writeJSON(w, http.StatusOK, resp)
}

type refreshRequest struct {
	Site string `json:"site"`
}

type refreshResponse struct {
	OK       bool           `json:"ok"`
	Site     string         `json:"site"`
	Label    string         `json:"label"`
	Launched bool           `json:"launched"` // this call opened the browser
	Entries  []catalogEntry `json:"entries"`
}

func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "use POST for /api/refresh-models")
		return
	}
	var req refreshRequest
	if err := decodeBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "could not read the refresh request: %v", err)
		return
	}
	siteID := strings.ToLower(strings.TrimSpace(req.Site))
	if _, err := s.homeFor(siteID); err != nil {
		writeError(w, http.StatusBadRequest, "no such site %q: this build knows chatgpt, claude, gemini, mistral", req.Site)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := context.Background()
	launched := false
	if s.active {
		if s.activeSite != siteID {
			writeError(w, http.StatusConflict,
				"a browser session is already active for %s; log out before refreshing %s (one browser at a time)",
				displayName(s.activeSite), displayName(siteID))
			return
		}
	} else {
		if err := s.launchLocked(ctx, siteID, false); err != nil {
			writeError(w, http.StatusBadGateway, "%v", err)
			return
		}
		launched = true
	}
	merged, err := s.discoverAndMergeLocked(ctx, siteID, s.tab)
	if err != nil {
		if launched {
			// We opened this browser only to look; put it away again so a
			// failed look leaves no dangling session behind.
			_, _ = s.stopLocked()
		}
		writeError(w, http.StatusBadGateway, "could not refresh models for %s: %v", displayName(siteID), err)
		return
	}
	writeJSON(w, http.StatusOK, refreshResponse{
		OK: true, Site: siteID, Label: merged.Label, Launched: launched, Entries: merged.Entries,
	})
}

type driverRequest struct {
	Choice string `json:"choice"`
}

func (s *Server) handleDriver(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "use POST for /api/driver")
		return
	}
	var req driverRequest
	if err := decodeBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "could not read the driver choice: %v", err)
		return
	}
	choice := strings.ToLower(strings.TrimSpace(req.Choice))
	if !validDriverChoice(choice) {
		writeError(w, http.StatusBadRequest, "driver choice must be one of bring, ownchrome, maximum (got %q)", req.Choice)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active {
		writeError(w, http.StatusConflict,
			"cannot switch driver while a browser session is active for %s; log out first (one browser at a time)", displayName(s.activeSite))
		return
	}
	if err := s.saveDriverChoice(choice); err != nil {
		writeError(w, http.StatusInternalServerError, "could not save the driver choice: %v", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "driver": choice})
}

type logoutRequest struct {
	ClearProfile bool `json:"clearProfile"`
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "use POST for /api/logout")
		return
	}
	var req logoutRequest
	_ = decodeBody(r, &req) // an empty body is a plain logout

	s.mu.Lock()
	defer s.mu.Unlock()
	choice := s.loadDriverChoice()
	stopped, stopErr := s.stopLocked()
	cleared := false
	if req.ClearProfile {
		if err := s.clearProfileLocked(choice); err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
		cleared = true
	}
	resp := map[string]any{"ok": true, "stopped": stopped, "clearedProfile": cleared, "driver": choice}
	if stopErr != nil {
		resp["stopError"] = stopErr.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

// clearProfileLocked removes the whole profile dir and recreates it empty,
// re-saving the driver choice so the choice survives the clear. Refuses
// absurd targets outright. Caller holds s.mu and has stopped the session.
func (s *Server) clearProfileLocked(choice string) error {
	abs, err := filepath.Abs(s.cfg.ProfileDir)
	if err != nil {
		return fmt.Errorf("could not clear the profile: %v", err)
	}
	abs = filepath.Clean(abs)
	if home, herr := os.UserHomeDir(); herr == nil && abs == filepath.Clean(home) {
		return fmt.Errorf("refusing to clear the profile: %s is your home directory", abs)
	}
	if abs == string(filepath.Separator) || abs == "." || abs == "" {
		return fmt.Errorf("refusing to clear the profile at %q", abs)
	}
	if err := os.RemoveAll(abs); err != nil {
		return fmt.Errorf("could not clear the profile: %v", err)
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return fmt.Errorf("could not recreate the profile: %v", err)
	}
	if err := s.saveDriverChoice(choice); err != nil {
		return fmt.Errorf("could not re-save the driver choice after clearing: %v", err)
	}
	return nil
}

// ---- screens ----------------------------------------------------------------

func (s *Server) handleScreen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "use GET for a screen")
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/screens/")
	if name == "" || filepath.Base(name) != name || !strings.HasSuffix(name, ".html") {
		writeError(w, http.StatusNotFound, "no such screen %q", name)
		return
	}
	data, err := os.ReadFile(filepath.Join(s.cfg.DesignDir, name))
	if err != nil {
		writeError(w, http.StatusNotFound, "no such screen %q", name)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(data)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		writeError(w, http.StatusNotFound, "not found: %s", r.URL.Path)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, `<!doctype html><html lang="en"><head><meta charset="utf-8">
<title>HANDCIUM harness</title></head><body>
<h1>HANDCIUM harness</h1>
<ul>
<li><a href="/screens/screens-login-flow.html">Sign in once, here</a></li>
<li><a href="/screens/screens-background-status.html">Running quietly in the background</a></li>
<li><a href="/screens/screens-model-picker.html">Models, as each site shows them</a></li>
</ul>
</body></html>`)
}
