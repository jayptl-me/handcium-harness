package models

// Refresh reads each site's own model menu through Dia and keeps a dated
// cache, so the picker follows the pages without a code edit (the user's pick,
// 9 Dec 2026: "Refresh + cache"). The built-in catalogs stay as the
// fallback: a missing, unreadable or partial cache never empties the list.
//
// One read is one honest page fact: rows in page order, name on the first
// line, the page's own description after it. Rows behind a submenu count
// only when the submenu opened; otherwise the read is partial and the
// built-in catalog fills the gaps.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jayptl-me/handcium-harness/internal/sysutil"
)

// CachedEntry is one picker row as a page showed it.
type CachedEntry struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// SiteCache is one site's last good menu read.
type SiteCache struct {
	MenuAt   string        `json:"menuAt,omitempty"`
	Complete bool          `json:"complete"`
	Entries  []CachedEntry `json:"entries"`
}

// Cache is the dated file the picker serves over the built-in lists.
type Cache struct {
	Version     int                  `json:"version"`
	RefreshedAt string               `json:"refreshedAt,omitempty"`
	Sites       map[string]SiteCache `json:"sites"`
}

// CachePath is where the dated cache lives: HANDCIUM_MODELS_CACHE wins,
// else beside the running binary (next to state.json).
func CachePath() string {
	if v := os.Getenv("HANDCIUM_MODELS_CACHE"); v != "" {
		return v
	}
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), "models-cache.json")
	}
	return "models-cache.json"
}

// LoadCache reads the cache at CachePath; a missing or unreadable file is
// an empty cache, never an error, because the built-in lists still serve.
func LoadCache() Cache {
	return loadCacheFile(CachePath())
}

func loadCacheFile(path string) Cache {
	out := Cache{Version: 1, Sites: map[string]SiteCache{}}
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	var got Cache
	if json.Unmarshal(data, &got) != nil || got.Sites == nil {
		return out
	}
	if got.Version == 0 {
		got.Version = 1
	}
	return got
}

// SaveCache writes the cache atomically, keeping the previous file as .bak
// (the same one-copy habit as state.json).
func SaveCache(c Cache) error {
	if c.Version == 0 {
		c.Version = 1
	}
	if c.Sites == nil {
		c.Sites = map[string]SiteCache{}
	}
	path := CachePath()
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	if existing, err := os.ReadFile(path); err == nil {
		_ = os.WriteFile(path+".bak", existing, 0o644)
	}
	data, err := json.MarshalIndent(c, "", " ")
	if err != nil {
		return err
	}
	return sysutil.WriteFileAtomic(path, data, 0o644)
}

// CacheEntries converts model rows to their cached form.
func CacheEntries(entries []Entry) []CachedEntry {
	out := make([]CachedEntry, len(entries))
	for i, e := range entries {
		out[i] = CachedEntry(e)
	}
	return out
}

var (
	cacheMu       sync.Mutex
	cachePathRead string
	cacheLoaded   Cache
)

// servedCache reads the cache once per process. T3 spawns a fresh process
// per turn, so a refresh lands on the next turn without touching state.
func servedCache() Cache {
	path := CachePath()
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if path == cachePathRead {
		return cacheLoaded
	}
	cacheLoaded = loadCacheFile(path)
	cachePathRead = path
	return cacheLoaded
}

// ReloadCache forgets the in-process copy, so the next read sees the file
// a refresh just wrote (used by the CLI and tests).
func ReloadCache() {
	cacheMu.Lock()
	cachePathRead = "\x00"
	cacheLoaded = Cache{}
	cacheMu.Unlock()
}

// StaticValues lists a site's built-in catalog values, for telling new
// page rows from names this build already knew.
func StaticValues(site string) []string {
	cat := staticCatalog(site)
	out := make([]string, 0, len(cat))
	for _, e := range cat {
		out = append(out, e.Value)
	}
	return out
}

// RefreshSite opens the site's own picker on tab and reads every row it
// shows. complete is true only when a submenu was actually opened and the
// read covered every model this build already knows; the caller stores it
// as metadata, and the picker always unions the built-in list. The picker
// is dismissed before returning. ChatGPT is the one exception: its page has
// no picker today, and its own model list is read instead.
func RefreshSite(tab Tab, site string) (entries []Entry, complete bool, err error) {
	// Today's ChatGPT page has no model control at all: the composer shows
	// Add files, Think, Dictate and Start Voice, and the page's own model
	// list is the only live source of rows (18 Dec 2026). A list is one
	// read like any other, so it is complete only when it covers every
	// model this build already knows (5 rows against 15 built-ins is a
	// partial read, and the picker fills the rest).
	if site == "chatgpt" {
		if list, read := readModelList(tab); read {
			return list, coversCatalog("chatgpt", list), nil
		}
	}
	page, err := awaitPicker(tab, site)
	if err != nil {
		return nil, false, err
	}
	x, y := coord(page, "x"), coord(page, "y")
	if x == 0 || y == 0 {
		return nil, false, fmt.Errorf("the model picker is not on screen")
	}
	if err := click(tab, x, y); err != nil {
		return nil, false, err
	}
	rows, dropped, err := awaitMenuWithin(tab, site, quickMenuWait)
	if err != nil {
		dismiss(tab)
		return nil, false, err
	}
	pressed := false
	if len(rows) == 0 {
		// A background tab's mouse press is ignored; press the same control
		// from the page and give it the full menu time, because a press
		// that worked may still paint its first row late. Never click a
		// second time after a press that landed: on a menu that is already
		// open the click toggles it shut. Only a press the page itself
		// accepted counts as landed; a refused press still gets the retry.
		if out, err := jsString(tab, pressAt(x, y)); err == nil && strings.Contains(out, `"ok":true`) {
			pressed = true
			SwitchSleep(300 * time.Millisecond)
		}
	}
	if len(rows) == 0 && !pressed {
		if err := click(tab, x, y); err != nil {
			dismiss(tab)
			return nil, false, err
		}
	}
	if len(rows) == 0 {
		rows, dropped, err = awaitMenu(tab, site)
		if err != nil {
			dismiss(tab)
			return nil, false, err
		}
	}
	complete = true
	if hasSubmenuRow(rows) || hasSubmenuRow(dropped) {
		opened := false
		if _, err := jsString(tab, SubmenuExpand); err == nil {
			SwitchSleep(700 * time.Millisecond)
			if more, _, err2 := awaitMenu(tab, site); err2 == nil && len(more) > 0 {
				// The submenu counts as open only when it showed a row the
				// first read did not hold: a script that clicks the trigger
				// but leaves the same menu on screen must not mark the read
				// complete, or the built-in rows it failed to reveal would
				// vanish from the picker.
				seen := map[string]bool{}
				for _, row := range rows {
					seen[row] = true
				}
				for _, row := range dropped {
					seen[row] = true
				}
				for _, row := range more {
					if !seen[row] {
						opened = true
						break
					}
				}
				rows = append(rows, more...)
			}
		}
		complete = opened
	}
	dismiss(tab)
	entries = ParseMenu(site, rows)
	if len(entries) == 0 {
		seen := append(append([]string{}, rows...), dropped...)
		why := "the page's menu showed no models"
		if len(seen) > 0 {
			why += "; it showed only: " + previewRows(seen, 4)
		}
		return nil, complete, fmt.Errorf("%s", why)
	}
	// A read is complete only when the page showed every model this
	// build already knows for the site. A submenu that was still
	// painting, or a page that hid a row, leaves the read partial, and
	// the picker unions the built-ins so no model the user can pick vanishes.
	if complete && !coversCatalog(site, entries) {
		complete = false
	}
	return entries, complete, nil
}

// coversCatalog reports whether a page read showed every built-in value
// for the site. Completeness is only trusted when it covers what the
// picker already offers.
func coversCatalog(site string, entries []Entry) bool {
	seen := make(map[string]bool, len(entries))
	for _, e := range entries {
		seen[e.Value] = true
	}
	for _, v := range StaticValues(site) {
		if !seen[v] {
			return false
		}
	}
	return true
}

// MenuWait is how long a clicked picker may take to render its rows.
var MenuWait = 12 * time.Second

// quickMenuWait is the first look after a press, before the retries: a
// menu that opened shows rows inside this window, and a tab whose press
// was ignored must not cost the full menu wait.
var quickMenuWait = 1500 * time.Millisecond

// awaitMenu polls the open popup until it shows rows, and keeps polling
// until two reads agree: the page paints its rows in one at a time, and a
// read taken mid-animation loses the last row (Gemini read three of its
// four model rows live on 18 Dec 2026). The comparison is the joined row
// text, not the count: four rows of one menu and four rows of the next
// read must not pass for agreement.
func awaitMenu(tab Tab, site string) (rows, dropped []string, err error) {
	return awaitMenuWithin(tab, site, MenuWait)
}

func awaitMenuWithin(tab Tab, site string, wait time.Duration) (rows, dropped []string, err error) {
	deadline := time.Now().Add(wait)
	prev, have := "", false
	for {
		rows, dropped, err = menuRows(tab, site)
		if err != nil {
			return nil, nil, err
		}
		joined := strings.Join(rows, "\x00")
		if len(rows) > 0 && have && joined == prev {
			return rows, dropped, nil
		}
		if time.Now().After(deadline) {
			return rows, dropped, nil
		}
		prev, have = joined, true
		SwitchSleep(400 * time.Millisecond)
	}
}

// readModelList reads the page's own model list (ChatGPT's
// /backend-api/models, the list its picker is built from) and turns it into
// catalog entries. read is false when the page has no list to give, so the
// caller falls back to the picker.
func readModelList(tab Tab) (entries []Entry, read bool) {
	raw, err := jsString(tab, ChatGPTList)
	if err != nil {
		return nil, false
	}
	var doc struct {
		OK    bool `json:"ok"`
		Items []struct {
			Slug  string   `json:"slug"`
			Title string   `json:"title"`
			Lines []string `json:"lines"`
		} `json:"items"`
	}
	if json.Unmarshal([]byte(rawOrEmpty(raw)), &doc) != nil || !doc.OK {
		return nil, false
	}
	out := make([]Entry, 0, len(doc.Items))
	seen := map[string]bool{}
	for _, it := range doc.Items {
		value := strings.TrimSpace(it.Slug)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		lines := it.Lines
		name := strings.TrimSpace(it.Title)
		if name == "" && len(lines) > 0 {
			name = strings.TrimSpace(lines[0])
		}
		if name == "" {
			name = value
		}
		desc := ""
		if len(lines) > 1 {
			desc = strings.TrimSpace(strings.Join(lines[1:], " "))
		}
		out = append(out, Entry{Value: value, Name: name, Description: desc})
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// previewRows joins a few row texts for an error line.
func previewRows(rows []string, n int) string {
	if len(rows) > n {
		rows = rows[:n]
	}
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = strings.SplitN(strings.TrimSpace(r), "\n", 2)[0]
	}
	return strings.Join(out, ", ")
}

// PickerWait is how long a freshly claimed tab may take to show its model
// picker. Test stubs shorten it; a real cold page loads in seconds.
var PickerWait = 20 * time.Second

// awaitPicker polls the page until its model picker is on screen. A tab
// claimed a moment ago is still loading; reading it at once is the bug
// this wait exists to prevent.
func awaitPicker(tab Tab, site string) (map[string]any, error) {
	deadline := time.Now().Add(PickerWait)
	for {
		page := Page(tab, site)
		if ok, _ := page["ok"].(bool); ok {
			return page, nil
		}
		if time.Now().After(deadline) {
			why, _ := page["why"].(string)
			if why == "" {
				why = "the page has no model picker"
			}
			return nil, fmt.Errorf("%s after %s", why, PickerWait)
		}
		SwitchSleep(500 * time.Millisecond)
	}
}

// AwaitComposer polls a freshly claimed tab until the site's composer is
// on screen, or the limit passes. The model pill lives beside the
// composer, so a page still loading its chat UI has no picker to read.
func AwaitComposer(tab Tab, selector string, limit time.Duration) bool {
	if strings.TrimSpace(selector) == "" {
		return true
	}
	script := "(() => { const c = " + selector + "; return JSON.stringify({ok: !!c}); })()"
	deadline := time.Now().Add(limit)
	for {
		if raw, err := jsString(tab, script); err == nil && strings.Contains(raw, `"ok":true`) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		SwitchSleep(400 * time.Millisecond)
	}
}

// menuRows reads the open menu and returns one string per row, its lines
// joined by newlines. Radio rows are always models; a plain menuitem is
// kept only when its lines read like a model (looksLikeModelRow), so the
// controls and notes that share the popup ("Upload files", "Effort",
// "Managed by Mistral") land in `dropped`, and a site whose model rows are
// plain menuitems still reads.
func menuRows(tab Tab, site string) (rows, dropped []string, err error) {
	script := Menus[site]
	if script == "" {
		script = Menu
	}
	raw, err := jsString(tab, script)
	if err != nil {
		return nil, nil, err
	}
	var doc struct {
		Items []struct {
			Text  string   `json:"text"`
			Role  string   `json:"role"`
			Lines []string `json:"lines"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(rawOrEmpty(raw)), &doc); err != nil {
		return nil, nil, err
	}
	for _, it := range doc.Items {
		text := it.Text
		if len(it.Lines) > 0 {
			text = strings.Join(it.Lines, "\n")
		}
		if text == "" {
			continue
		}
		lines := it.Lines
		if len(lines) == 0 {
			lines = []string{it.Text}
		}
		radio := it.Role == "menuitemradio" || it.Role == "option"
		if radio || looksLikeModelRow(site, lines) {
			rows = append(rows, text)
		} else {
			dropped = append(dropped, text)
		}
	}
	return rows, dropped, nil
}

// hasLetter reports whether a line can name anything at all: a section
// header ("6.2") and a bare icon digit ("4") have no letters.
func hasLetter(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// controlMenuRow is a popup control that is never a model, even when its
// label ends in a number ("Thinking level 4").
func controlMenuRow(text string) bool {
	key := Normalize(text)
	for _, p := range []string{"effort", "thinking", "upload", "drive", "attach", "searchtheweb", "websearch"} {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// versionedModelName is the name-and-version shape a model row has:
// "Fable 5.2", "GPT-6.2 Astra", "Mistral Large 4", "4 Hydrogen". The word
// cap keeps a plan note that happens to name a version ("Fable 5.2 is
// included in Max and Ultra plans") out of the picker.
func versionedModelName(line string) bool {
	words := strings.Fields(line)
	if len(words) == 0 || len(words) > 5 || controlMenuRow(line) {
		return false
	}
	for _, r := range line {
		if unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// modelNameLine picks the line that names the model. Most sites name the
// row first. Gemini writes the model last ("Everyday help" over "4
// Hydrogen"), but Auto's last line is only a description, so a line the
// build already knows wins wherever it sits. A header merged with its
// model row ("6.2" over "Instant") is named by the later line; a bare
// header has no name at all.
func modelNameLine(site string, lines []string) (int, bool) {
	if len(lines) == 0 {
		return 0, false
	}
	if site == "gemini" {
		last := len(lines) - 1
		if hasLetter(lines[last]) {
			if _, ok := Match(lines[last], site); ok {
				return last, true
			}
			if versionedModelName(lines[last]) {
				return last, true
			}
		}
		for i := 0; i < len(lines); i++ {
			if hasLetter(lines[i]) {
				if _, ok := Match(lines[i], site); ok {
					return i, true
				}
			}
		}
		if hasLetter(lines[last]) {
			return last, true
		}
	} else {
		for i := 0; i < len(lines); i++ {
			if hasLetter(lines[i]) {
				return i, true
			}
		}
	}
	return 0, false
}

// exactMatch reports whether label names a built-in model exactly. A plan
// note that opens with a model name ("Fable 5.2 is included in Max and
// Ultra plans") must not read as that model, so this check never guesses
// by prefix or containment.
func exactMatch(label, site string) bool {
	key := Normalize(label)
	if key == "" {
		return false
	}
	for _, e := range staticCatalog(site) {
		if key == Normalize(e.Name) || key == Normalize(e.Value) {
			return true
		}
	}
	return false
}

// looksLikeModelRow tells the popup's model rows from the controls and
// notes that share it. Radio rows are always models. A plain menuitem is a
// model only when its name line reads like one: a name this build knows, a
// short name carrying a version ("Fable 5.2", "GPT-6.2 Astra"), ChatGPT's
// Default or Instant, or a locked row carrying its Upgrade line. Section
// headers ("6.2"), controls ("Effort", "Thinking level"), submenu triggers
// and plan notes carry none of those, so they never become picker rows.
func looksLikeModelRow(site string, lines []string) bool {
	if len(lines) == 0 {
		return false
	}
	full := strings.Join(lines, " ")
	if pseudoMenuRow(full) || junkMenuRow(full) || controlMenuRow(full) {
		return false
	}
	i, ok := modelNameLine(site, lines)
	if !ok {
		return false
	}
	name := lines[i]
	if exactMatch(name, site) {
		return true
	}
	if site == "chatgpt" && (Normalize(name) == "default" || Normalize(name) == "instant") {
		return true
	}
	if versionedModelName(name) {
		return true
	}
	for _, line := range lines {
		if Normalize(line) == "upgrade" {
			return true
		}
	}
	return false
}

// ParseMenu turns page rows into catalog entries: known rows keep the
// catalog's own value, a row this build has never seen gets a slug made
// from its name, and a locked row says so. Submenu rows are skipped.
func ParseMenu(site string, rows []string) []Entry {
	out := make([]Entry, 0, len(rows))
	seen := map[string]bool{}
	for _, row := range rows {
		lines := rowLines(row)
		if len(lines) == 0 {
			continue
		}
		full := strings.Join(lines, " ")
		if pseudoMenuRow(full) || junkMenuRow(full) {
			continue
		}
		// Gemini's rows read mode first, model last ("Everyday help" over
		// "4 Neon"), Auto's second line is only a description, and a
		// header may share the row ("6.2" over "Instant"); modelNameLine
		// resolves all three shapes.
		nameLine, ok := modelNameLine(site, lines)
		if !ok {
			continue
		}
		name := cleanModelName(lines[nameLine])
		// The model line can carry its icon's digit ("4 Neon"); the digit
		// is not part of the name.
		if site == "gemini" && len(name) > 1 && name[1] == ' ' && name[0] >= '0' && name[0] <= '9' {
			name = strings.TrimSpace(name[2:])
		}
		if name == "" {
			continue
		}
		value := ""
		if site == "chatgpt" && (Normalize(name) == "instant" || Normalize(name) == "default") {
			value = "auto"
		}
		if value == "" {
			if v, ok := Match(full, site); ok {
				value = v
			}
		}
		if value == "" {
			if v, ok := Match(name, site); ok {
				value = v
			}
		}
		if value == "" {
			value = slugify(name)
		}
		if seen[value] {
			continue
		}
		seen[value] = true
		desc := ""
		rest := append(append([]string{}, lines[:nameLine]...), lines[nameLine+1:]...)
		clean := make([]string, 0, len(rest))
		for _, line := range rest {
			if noiseMenuLine(line) {
				continue
			}
			clean = append(clean, line)
		}
		if len(clean) > 0 {
			desc = strings.Join(clean, " ")
		}
		desc = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(desc), " Upgrade"))
		if Locked(full) && !strings.Contains(strings.ToLower(desc), "locked") {
			if desc != "" {
				desc += "; "
			}
			desc += "locked unless the plan allows it"
		}
		out = append(out, Entry{Value: value, Name: name, Description: desc})
	}
	return out
}

func rowLines(row string) []string {
	out := []string{}
	for _, line := range strings.Split(row, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

// pseudoMenuRow is a row that opens another menu, never a model.
func pseudoMenuRow(text string) bool {
	key := Normalize(text)
	return strings.HasPrefix(key, "moremodels") || strings.HasPrefix(key, "oldermodels")
}

// junkMenuRow is a popup footer or link shaped like a row but never a
// model ("Managed by Mistral").
func junkMenuRow(text string) bool {
	key := Normalize(text)
	return strings.HasPrefix(key, "managedby") ||
		strings.HasPrefix(key, "poweredby") ||
		strings.HasPrefix(key, "termsof")
}

// noiseMenuLine is a row line that is only an icon or a decoration: the
// Gemini rows render their icon as a bare digit ("4"), which must not
// reach a description.
func noiseMenuLine(line string) bool {
	for _, r := range strings.TrimSpace(line) {
		if unicode.IsLetter(r) {
			return false
		}
	}
	return true
}

func hasSubmenuRow(rows []string) bool {
	for _, row := range rows {
		lines := rowLines(row)
		if len(lines) > 0 && pseudoMenuRow(strings.Join(lines, " ")) {
			return true
		}
	}
	return false
}

// cleanModelName strips the page's action word from a row's name line.
func cleanModelName(line string) string {
	name := strings.TrimSpace(line)
	for {
		trimmed := strings.TrimSpace(strings.TrimSuffix(name, " Upgrade"))
		if trimmed == name {
			break
		}
		name = trimmed
	}
	return strings.TrimSpace(strings.TrimRight(name, "·—–- "))
}

// slugify makes a stable value from a name this build has never seen:
// "GPT-7 Nova" becomes "gpt-7-nova". Two rows that slug the same keep the
// first, so a duplicate page row cannot hide a real one.
func slugify(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "model"
	}
	return out
}

// mergeCatalog serves a site's cache over its built-in list: the page's
// order first, the catalog's curated name and line for any row it already
// knows, and then every built-in row the menu did not show. A complete
// read is metadata only: it never removes the built-in list, because a
// menu can hide rows (a submenu, a plan, a collapsed section) and the
// picker must not lose a model the page did not happen to show.
func mergeCatalog(site string, static []Entry, c SiteCache) []Entry {
	known := make(map[string]Entry, len(static))
	for _, e := range static {
		known[e.Value] = e
	}
	out := make([]Entry, 0, len(static)+len(c.Entries))
	seen := map[string]bool{}
	for _, ce := range c.Entries {
		if ce.Value == "" || seen[ce.Value] {
			continue
		}
		seen[ce.Value] = true
		if st, ok := known[ce.Value]; ok {
			out = append(out, st)
			continue
		}
		out = append(out, Entry(ce))
	}
	for _, st := range static {
		if !seen[st.Value] {
			seen[st.Value] = true
			out = append(out, st)
		}
	}
	return out
}
