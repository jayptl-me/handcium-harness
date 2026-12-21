package models

// Tests for the model refresh + dated cache.
// Every case pins one honesty rule: the page's own rows win, the built-in
// list fills what the page did not show, and a bad cache never empties the
// picker.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "handcium-models-test")
	if err == nil {
		os.Setenv("HANDCIUM_MODELS_CACHE", filepath.Join(dir, "models-cache.json"))
	}
	code := m.Run()
	if err == nil {
		os.RemoveAll(dir)
	}
	os.Exit(code)
}

func TestParseMenuRows(t *testing.T) {
	cases := []struct {
		site string
		row  string
		want Entry
	}{
		{"chatgpt", "Instant\nFastest for everyday answers",
			Entry{"auto", "Instant", "Fastest for everyday answers"}},
		{"chatgpt", "GPT-6.2\nTop menu", Entry{"gpt-6-2", "GPT-6.2", "Top menu"}},
		{"chatgpt", "GPT-7 Nova\nA new model", Entry{"gpt-7-nova", "GPT-7 Nova", "A new model"}},
		{"claude", "Sonnet 5.5\nMost efficient", Entry{"sonnet-5-5", "Sonnet 5.5", "Most efficient"}},
		{"mistral", "Think\nHandle complex tasks", Entry{"think", "Think", "Handle complex tasks"}},
	}
	for _, c := range cases {
		got := ParseMenu(c.site, []string{c.row})
		if len(got) != 1 {
			t.Fatalf("%s %q: %d rows", c.site, c.row, len(got))
		}
		if got[0].Value != c.want.Value || got[0].Name != c.want.Name {
			t.Fatalf("%s %q = %+v want %+v", c.site, c.row, got[0], c.want)
		}
		if !strings.Contains(got[0].Description, c.want.Description) {
			t.Fatalf("%s %q desc = %q", c.site, c.row, got[0].Description)
		}
	}
}

func TestParseMenuChatGPTDefaultIsInstant(t *testing.T) {
	got := ParseMenu("chatgpt", []string{"Default"})
	if len(got) != 1 || got[0].Value != "auto" {
		t.Fatalf("the page's Default row must map to auto: %+v", got)
	}
}

func TestParseMenuKeepsLockedAndSkipsSubmenu(t *testing.T) {
	rows := []string{
		"Fable 5.2\nPro, Max, or Ultra\nUpgrade",
		"More models",
		"Older models",
	}
	got := ParseMenu("claude", rows)
	if len(got) != 1 || got[0].Value != "fable-5-2" {
		t.Fatalf("locked parse = %+v", got)
	}
	if !Locked(got[0].Description) {
		t.Fatalf("locked row lost its state: %+v", got[0])
	}
}

func TestParseMenuGeminiValueFromDescription(t *testing.T) {
	got := ParseMenu("gemini", []string{"Everyday help\nHydrogen"})
	if len(got) != 1 || got[0].Value != "hydrogen" {
		t.Fatalf("gemini parse = %+v", got)
	}
}

func TestParseMenuDuplicateRowsKeepFirst(t *testing.T) {
	got := ParseMenu("chatgpt", []string{"GPT-6.2\nTop menu", "GPT-6.2\nAgain"})
	if len(got) != 1 || got[0].Description != "Top menu" {
		t.Fatalf("duplicate parse = %+v", got)
	}
}

func TestMergeCatalogComplete(t *testing.T) {
	static := []Entry{
		{"auto", "Auto", "built-in auto"},
		{"gpt-6-2", "GPT-6.2", "built-in 6.2"},
	}
	c := SiteCache{Complete: true, Entries: []CachedEntry{
		{"auto", "Instant", "page default"},
		{"gpt-7-nova", "GPT-7 Nova", "new row"},
	}}
	got := mergeCatalog("chatgpt", static, c)
	values := []string{}
	for _, e := range got {
		values = append(values, e.Value)
	}
	// A complete read is never a licence to drop a model: the page leads,
	// the new row is kept, and the built-in the page did not show stays.
	if strings.Join(values, ",") != "auto,gpt-7-nova,gpt-6-2" {
		t.Fatalf("complete merge = %v", values)
	}
	// A row the catalog already knows keeps its curated name.
	if got[0].Name != "Auto" {
		t.Fatalf("curated name lost: %+v", got[0])
	}
}

func TestMergeCatalogCompleteCannotHideABuiltIn(t *testing.T) {
	static := []Entry{
		{"auto", "Auto", "d"},
		{"gpt-6-2", "GPT-6.2", "d"},
		{"gpt-5-6", "GPT-5.6", "d"},
	}
	// A page that painted only one row still claims complete; the picker
	// must keep every model a person can pick all the same.
	c := SiteCache{Complete: true, Entries: []CachedEntry{{"gpt-6-2", "GPT-6.2", "d"}}}
	got := mergeCatalog("chatgpt", static, c)
	seen := map[string]bool{}
	for _, e := range got {
		seen[e.Value] = true
	}
	for _, v := range []string{"auto", "gpt-6-2", "gpt-5-6"} {
		if !seen[v] {
			t.Fatalf("built-in %s vanished from a complete merge: %+v", v, got)
		}
	}
}

func TestMergeCatalogPartialFillsGaps(t *testing.T) {
	static := []Entry{
		{"auto", "Auto", "d"},
		{"gpt-6-2", "GPT-6.2", "d"},
	}
	c := SiteCache{Complete: false, Entries: []CachedEntry{
		{"gpt-7-nova", "GPT-7 Nova", "new row"},
	}}
	got := mergeCatalog("chatgpt", static, c)
	values := []string{}
	for _, e := range got {
		values = append(values, e.Value)
	}
	if strings.Join(values, ",") != "gpt-7-nova,auto,gpt-6-2" {
		t.Fatalf("partial merge = %v", values)
	}
}

func TestMergeCatalogKeepsDefault(t *testing.T) {
	static := []Entry{{"auto", "Auto", "d"}, {"gpt-6-2", "GPT-6.2", "d"}}
	c := SiteCache{Complete: true, Entries: []CachedEntry{{"gpt-6-2", "GPT-6.2", "d"}}}
	got := mergeCatalog("chatgpt", static, c)
	last := got[len(got)-1]
	if last.Value != "auto" {
		t.Fatalf("default dropped from complete merge: %+v", got)
	}
}

// A new live row must survive the merge under its own name and slug value.
// Boundary-less matching used to steal the stale static row's value, and the
// dedupe then swapped the live row for that stale static entry
// (refresh.go:782-784, insight 7122cf09).
func TestMergeCatalogNewLiveRowSurvivesDedupe(t *testing.T) {
	t.Setenv("HANDCIUM_MODELS_CACHE", filepath.Join(t.TempDir(), "models-cache.json"))
	ReloadCache()

	entries := ParseMenu("claude", []string{"Opus 5.6\nLocked unless Pro"})
	if len(entries) != 1 {
		t.Fatalf("parsed %d rows, want 1: %+v", len(entries), entries)
	}
	if entries[0].Value != "opus-5-6" || entries[0].Name != "Opus 5.6" {
		t.Fatalf("new live row = %+v, want its own slug value opus-5-6", entries[0])
	}

	got := mergeCatalog("claude", ClaudeCatalog, SiteCache{Complete: true, Entries: CacheEntries(entries)})
	survived := false
	for _, e := range got {
		if e.Value == "opus-5-6" && e.Name == "Opus 5.6" {
			survived = true
		}
		if e.Value == "opus-5" && e.Name != "Opus 5" {
			t.Fatalf("live row swapped for the stale static entry: %+v", e)
		}
	}
	if !survived {
		t.Fatalf("new live row did not survive the merge: %+v", got)
	}
}

func TestCatalogServesCacheAndFallsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "models-cache.json")
	t.Setenv("HANDCIUM_MODELS_CACHE", path)
	ReloadCache()

	if got := entryValues(Catalog("chatgpt")); strings.Join(got, ",") != strings.Join(StaticValues("chatgpt"), ",") {
		t.Fatalf("no cache must serve built-ins, got %v", got)
	}

	if err := SaveCache(Cache{Sites: map[string]SiteCache{
		"chatgpt": {Complete: true, Entries: []CachedEntry{{"gpt-7-nova", "GPT-7 Nova", "new"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	ReloadCache()
	got := entryValues(Catalog("chatgpt"))
	// The page's new row leads; every built-in it did not show still
	// follows, so a complete read never shortens the list.
	if got[0] != "gpt-7-nova" {
		t.Fatalf("cache row not first: %v", got)
	}
	if len(got) != len(StaticValues("chatgpt"))+1 {
		t.Fatalf("cache must union the built-ins: %v", got)
	}
	present := map[string]bool{}
	for _, v := range got {
		present[v] = true
	}
	if !present["auto"] {
		t.Fatalf("cache hid the default: %v", got)
	}

	// An unreadable cache is the built-in list, never an empty picker.
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	ReloadCache()
	if got := entryValues(Catalog("gemini")); strings.Join(got, ",") != strings.Join(StaticValues("gemini"), ",") {
		t.Fatalf("bad cache must fall back, got %v", got)
	}
}

func TestSaveCacheKeepsBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "models-cache.json")
	t.Setenv("HANDCIUM_MODELS_CACHE", path)
	if err := SaveCache(Cache{Sites: map[string]SiteCache{"chatgpt": {Entries: []CachedEntry{{"a", "A", ""}}}}}); err != nil {
		t.Fatal(err)
	}
	if err := SaveCache(Cache{Sites: map[string]SiteCache{"chatgpt": {Entries: []CachedEntry{{"b", "B", ""}}}}}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path + ".bak")
	if err != nil {
		t.Fatal("backup missing:", err)
	}
	if !strings.Contains(string(data), `"a"`) {
		t.Fatalf("backup holds the wrong copy: %s", data)
	}
}

// menuTab scripts the page: the picker read, the open menu before and
// after a submenu opens, and the expand trigger.
type menuTab struct {
	label    string
	first    string
	after    string
	expanded bool
	clicks   int
}

func (m *menuTab) JS(script string) (any, error) {
	switch {
	case strings.Contains(script, "ArrowRight"):
		m.expanded = true
		return `{"ok":true}`, nil
	case strings.Contains(script, "menuitemradio"):
		if m.expanded && m.after != "" {
			return m.after, nil
		}
		return m.first, nil
	default:
		b, _ := json.Marshal(map[string]any{"ok": true, "label": m.label, "x": 10, "y": 20})
		return string(b), nil
	}
}

func (m *menuTab) CDP(method string, params map[string]any) (any, error) {
	m.clicks++
	return nil, nil
}

// menuItemJSON is one row of a scripted menu read.
func menuItemJSON(name, role string) string {
	b, _ := json.Marshal(map[string]any{"text": name, "role": role, "lines": []string{name}})
	return string(b)
}

// catalogItems names every built-in row for site, except any value in
// skip. A menu that shows all of them is the only menu a complete read
// may describe.
func catalogItems(site string, skip ...string) []string {
	omit := map[string]bool{}
	for _, v := range skip {
		omit[v] = true
	}
	items := []string{}
	for _, e := range staticCatalog(site) {
		if omit[e.Value] {
			continue
		}
		items = append(items, menuItemJSON(e.Name, "menuitemradio"))
	}
	return items
}

func menuDoc(items ...string) string {
	return `{"ok":true,"items":[` + strings.Join(items, ",") + `]}`
}

func entryValues(entries []Entry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Value)
	}
	return out
}

func TestRefreshSiteReadsPageMenu(t *testing.T) {
	SwitchSleep = func(time.Duration) {}
	tab := &menuTab{
		label: "6.2 High",
		first: menuDoc(catalogItems("chatgpt")...),
	}
	entries, complete, err := RefreshSite(tab, "chatgpt")
	if err != nil || !complete {
		t.Fatalf("refresh: %v complete=%v", err, complete)
	}
	// A page offering every built-in model is read as exactly that list.
	if got, want := strings.Join(entryValues(entries), ","), strings.Join(StaticValues("chatgpt"), ","); got != want {
		t.Fatalf("entries = %s want %s", got, want)
	}
	if tab.clicks == 0 {
		t.Fatal("refresh never opened the picker")
	}
}

func TestRefreshSitePartialWhenSubmenuEmpty(t *testing.T) {
	SwitchSleep = func(time.Duration) {}
	tab := &menuTab{
		label: "Sonnet 5.5 Medium",
		first: `{"ok":true,"items":[
			{"text":"Sonnet 5.5","lines":["Sonnet 5.5","Most efficient"]},
			{"text":"More models","lines":["More models"]}]}`,
		after: `{"ok":false,"items":[]}`,
	}
	entries, complete, err := RefreshSite(tab, "claude")
	if err != nil {
		t.Fatal(err)
	}
	if complete {
		t.Fatal("an empty submenu must mark the read partial")
	}
	if len(entries) != 1 || entries[0].Value != "sonnet-5-5" {
		t.Fatalf("entries = %+v", entries)
	}
}

func TestRefreshSiteCompleteAfterSubmenu(t *testing.T) {
	SwitchSleep = func(time.Duration) {}
	tab := &menuTab{
		label: "Sonnet 5.5 Medium",
		first: menuDoc(
			menuItemJSON("Sonnet 5.5", "menuitemradio"),
			menuItemJSON("More models", "menuitem")),
		// The submenu carries every built-in the top level did not show;
		// only then is the read complete.
		after: menuDoc(catalogItems("claude", "sonnet-5-5")...),
	}
	entries, complete, err := RefreshSite(tab, "claude")
	if err != nil || !complete {
		t.Fatalf("refresh: %v complete=%v", err, complete)
	}
	if len(entries) != len(ClaudeCatalog) {
		t.Fatalf("entries = %+v", entries)
	}
	if !strings.Contains(strings.Join(entryValues(entries), ","), "opus-5-5") {
		t.Fatalf("the submenu's rows were lost: %+v", entries)
	}
}

// loadingTab answers the page read with "not yet" until the scripted
// number of attempts has passed, then behaves like menuTab.
type loadingTab struct {
	menuTab
	notYet int
}

func (l *loadingTab) JS(script string) (any, error) {
	if strings.Contains(script, "menuitemradio") {
		return l.menuTab.JS(script)
	}
	if l.notYet > 0 {
		l.notYet--
		return `{"ok":false,"why":"still loading"}`, nil
	}
	return l.menuTab.JS(script)
}

func TestRefreshSiteWaitsForThePicker(t *testing.T) {
	SwitchSleep = func(time.Duration) {}
	old := PickerWait
	PickerWait = time.Second
	defer func() { PickerWait = old }()
	tab := &loadingTab{
		notYet: 3,
		menuTab: menuTab{
			label: "6.2 High",
			first: menuDoc(catalogItems("chatgpt")...),
		},
	}
	entries, complete, err := RefreshSite(tab, "chatgpt")
	if err != nil || !complete || len(entries) != len(ChatGPTCatalog) {
		t.Fatalf("refresh after load: entries=%+v complete=%v err=%v", entries, complete, err)
	}
	if tab.notYet != 0 {
		t.Fatalf("refresh did not wait the page out: %d reads left", tab.notYet)
	}
}

func TestRefreshSiteGivesUpOnASilentPage(t *testing.T) {
	SwitchSleep = func(d time.Duration) { time.Sleep(10 * time.Millisecond) }
	old := PickerWait
	PickerWait = 40 * time.Millisecond
	defer func() { PickerWait = old }()
	tab := &loadingTab{notYet: 1000}
	if _, _, err := RefreshSite(tab, "chatgpt"); err == nil {
		t.Fatal("a page that never shows its picker must be an error")
	}
}

func TestMenuRowsDropActionRowsWhenRadioRowsExist(t *testing.T) {
	tab := &menuTab{
		first: `{"ok":true,"items":[
			{"text":"Hydrogen","role":"menuitemradio","lines":["Hydrogen","Everyday help"]},
			{"text":"Upload files","role":"menuitem","lines":["Upload files"]},
			{"text":"Add from Drive","role":"menuitem","lines":["Add from Drive"]}]}`,
	}
	rows, dropped, err := menuRows(tab, "gemini")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0] != "Hydrogen\nEveryday help" {
		t.Fatalf("rows = %q", rows)
	}
	if len(dropped) != 2 {
		t.Fatalf("dropped = %q", dropped)
	}
}

func TestMenuRowsKeepPlainRowsWhenNoRadio(t *testing.T) {
	tab := &menuTab{first: `{"ok":true,"items":[
		{"text":"Think","lines":["Think","Complex tasks"]}]}`}
	rows, dropped, err := menuRows(tab, "mistral")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || len(dropped) != 0 {
		t.Fatalf("rows=%q dropped=%q", rows, dropped)
	}
}

// composerTab answers the composer probe: not yet, then ready.
type composerTab struct {
	*menuTab
	notYet int
}

func (c *composerTab) JS(script string) (any, error) {
	if strings.Contains(script, "const c =") {
		if c.notYet > 0 {
			c.notYet--
			return `{"ok":false}`, nil
		}
		return `{"ok":true}`, nil
	}
	return c.menuTab.JS(script)
}

func TestAwaitComposerWaitsForThePage(t *testing.T) {
	SwitchSleep = func(time.Duration) {}
	tab := &composerTab{menuTab: &menuTab{}, notYet: 3}
	if !AwaitComposer(tab, "document.querySelector('#prompt-textarea')", time.Second) {
		t.Fatal("a loading page must come good inside the limit")
	}
	if tab.notYet != 0 {
		t.Fatalf("composer wait stopped early: %d probes left", tab.notYet)
	}
}

func TestAwaitComposerGivesUp(t *testing.T) {
	SwitchSleep = func(time.Duration) {}
	tab := &composerTab{menuTab: &menuTab{}, notYet: 1000000}
	if AwaitComposer(tab, "document.querySelector('#prompt-textarea')", 30*time.Millisecond) {
		t.Fatal("a page that never loads must not read as ready")
	}
}

func TestAwaitComposerWithoutASelectorIsInstant(t *testing.T) {
	if !AwaitComposer(&composerTab{menuTab: &menuTab{}, notYet: 1}, "", time.Second) {
		t.Fatal("a site without a composer selector must not wait")
	}
}

func TestRefreshSiteOpensASubmenuWhoseTriggerWasDropped(t *testing.T) {
	SwitchSleep = func(time.Duration) {}
	after := append([]string{menuItemJSON("GPT-5.5 Legacy", "menuitemradio")},
		catalogItems("chatgpt", "auto")...)
	tab := &menuTab{
		label: "Instant",
		first: menuDoc(
			menuItemJSON("Default", "menuitemradio"),
			menuItemJSON("Older models", "menuitem")),
		after: menuDoc(after...),
	}
	entries, complete, err := RefreshSite(tab, "chatgpt")
	if err != nil || !complete {
		t.Fatalf("refresh: %v complete=%v", err, complete)
	}
	values := strings.Join(entryValues(entries), ",")
	if !strings.Contains(values, "gpt-5-5-legacy") {
		t.Fatalf("older models behind the dropped trigger were lost: %+v", entries)
	}
	if len(entries) != len(ChatGPTCatalog)+1 {
		t.Fatalf("entries = %d rows: %+v", len(entries), entries)
	}
}

func TestMenuRowsKeepLockedClaudeModels(t *testing.T) {
	tab := &menuTab{
		first: `{"ok":true,"items":[
			{"text":"Fable 5.2 Pro, Max, or Ultra For your toughest challenges Upgrade","role":"menuitem",
			 "lines":["Fable 5.2","Pro, Max, or Ultra","For your toughest challenges","Upgrade"]},
			{"text":"Opus 5.5 Pro For complex work and everyday tasks Upgrade","role":"menuitem",
			 "lines":["Opus 5.5","Pro","For complex work and everyday tasks","Upgrade"]},
			{"text":"Sonnet 5.5 Most efficient for simpler tasks","role":"menuitemradio",
			 "lines":["Sonnet 5.5","Most efficient for simpler tasks"]}]}`,
	}
	rows, dropped, err := menuRows(tab, "claude")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || len(dropped) != 0 {
		t.Fatalf("rows=%q dropped=%q", rows, dropped)
	}
}

func TestMenuRowsDropHeadersControlsAndNotes(t *testing.T) {
	tab := &menuTab{
		first: `{"ok":true,"items":[
			{"text":"6.2","role":"menuitem","lines":["6.2"]},
			{"text":"6.2 Instant","role":"menuitem","lines":["6.2","Instant"]},
			{"text":"Default","role":"menuitemradio","lines":["Default"]},
			{"text":"Effort Medium","role":"menuitem","lines":["Effort","Medium"]},
			{"text":"Fable is included in Max and Ultra plans. Learn more","role":"menuitem",
			 "lines":["Fable is included in Max and Ultra plans. Learn more"]}]}`,
	}
	rows, dropped, err := menuRows(tab, "chatgpt")
	if err != nil {
		t.Fatal(err)
	}
	// The header alone is not a row; the header merged with a model is.
	if len(rows) != 2 || rows[0] != "6.2\nInstant" || rows[1] != "Default" {
		t.Fatalf("rows = %q", rows)
	}
	if len(dropped) != 3 {
		t.Fatalf("dropped = %q", dropped)
	}
}

// A plan note that opens with a versioned model name is not a row; the
// model it names still is. "Fable 5.2 is included in Max and Ultra plans"
// matched the catalog by prefix before, which is exactly the trap.
func TestMenuRowsKeepAModelAndDropItsVersionedPlanNote(t *testing.T) {
	tab := &menuTab{
		first: menuDoc(
			menuItemJSON("Fable 5.2", "menuitem"),
			menuItemJSON("Fable 5.2 is included in Max and Ultra plans. Learn more", "menuitem")),
	}
	rows, dropped, err := menuRows(tab, "claude")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0] != "Fable 5.2" {
		t.Fatalf("rows = %q", rows)
	}
	if len(dropped) != 1 || !strings.Contains(dropped[0], "included in") {
		t.Fatalf("dropped = %q", dropped)
	}
}

// Gemini's Auto row is a plain menuitem named by its mode, with the
// description on the second line: it must still read as a model row.
func TestMenuRowsKeepGeminiAutoAsAPlainRow(t *testing.T) {
	tab := &menuTab{first: `{"ok":true,"items":[
		{"text":"Auto","role":"menuitem","lines":["Auto","Adapts to your needs"]},
		{"text":"Everyday help","role":"menuitem","lines":["Everyday help","4 Hydrogen"]}]}`}
	rows, dropped, err := menuRows(tab, "gemini")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0] != "Auto\nAdapts to your needs" {
		t.Fatalf("rows = %q", rows)
	}
	if len(dropped) != 0 {
		t.Fatalf("dropped = %q", dropped)
	}
}

func TestParseMenuGeminiDropsTheIconDigit(t *testing.T) {
	got := ParseMenu("gemini", []string{"Everyday help\n4\nHydrogen"})
	if len(got) != 1 || got[0].Value != "hydrogen" {
		t.Fatalf("gemini parse = %+v", got)
	}
	if strings.Contains(got[0].Description, "4") {
		t.Fatalf("icon digit reached the description: %+v", got[0])
	}
}

func TestParseMenuGeminiRealRowsKeepTheCodes(t *testing.T) {
	// The live menu's rows name the mode first and the model code second
	// ("Everyday help" over "4 Hydrogen"); Auto is the one row named by
	// its mode alone. The picker's values must still be the four codes.
	rows := []string{
		"Auto\nAdapts to your needs",
		"Everyday help\n4 Hydrogen",
		"Deeper analysis\n4 Neon",
		"Code and complex work\n4 Carbon",
	}
	got := ParseMenu("gemini", rows)
	if len(got) != 4 {
		t.Fatalf("gemini live rows = %d entries: %+v", len(got), got)
	}
	want := []Entry{
		{Value: "auto", Name: "Auto", Description: "Adapts to your needs"},
		{Value: "hydrogen", Name: "Hydrogen", Description: "Everyday help"},
		{Value: "neon", Name: "Neon", Description: "Deeper analysis"},
		{Value: "carbon", Name: "Carbon", Description: "Code and complex work"},
	}
	for i, e := range got {
		if e.Value != want[i].Value || e.Name != want[i].Name || e.Description != want[i].Description {
			t.Fatalf("gemini row %d = %+v, want %+v", i, e, want[i])
		}
	}
}

func TestRefreshSiteMarksPartialWhenSubmenuRevealsNothingNew(t *testing.T) {
	SwitchSleep = func(time.Duration) {}
	same := `{"ok":true,"items":[
		{"text":"Default","role":"menuitemradio","lines":["Default"]},
		{"text":"Older models","role":"menuitem","lines":["Older models"]}]}`
	tab := &menuTab{label: "Instant", first: same, after: same}
	_, complete, err := RefreshSite(tab, "chatgpt")
	if err != nil {
		t.Fatal(err)
	}
	if complete {
		t.Fatalf("a submenu that revealed nothing new must leave the read partial")
	}
}

func TestRefreshSiteRefusesNoPicker(t *testing.T) {
	shortWaits(t)
	tab := &menuTab{first: `{"ok":true,"items":[]}`}
	if _, _, err := RefreshSite(tab, "chatgpt"); err == nil {
		t.Fatal("a menu with no rows must be an error")
	}
}
