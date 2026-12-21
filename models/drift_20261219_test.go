package models

// Tests pinning today's live pages (read through the Handcium bridge on
// 18-19 Dec 2026). Every fixture under testdata/ is the page's own answer,
// captured by running the very script this code carries, and every case
// proves the reader still turns that answer into the rows a person sees:
// the selectors may drift, the fixtures are what say so.
//
// Two page facts the drive cases pin, both measured on 18 Dec 2026: a tab
// the browser has parked in the background does not always let a CDP mouse
// press open the picker (Claude's menu never opened for a claimed-but-hidden
// tab while the page's own press opened it), and a press that did land must
// not be pressed again, because a click on an open menu shuts it.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("fixture %s: %v", name, err)
	}
	return string(data)
}

// shortWaits keeps a drive test honest without spending the real page's
// waits: the sleeps are skipped and every wait is a few milliseconds.
func shortWaits(t *testing.T) {
	t.Helper()
	oldSleep, oldMenu, oldQuick, oldPicker := SwitchSleep, MenuWait, quickMenuWait, PickerWait
	SwitchSleep = func(time.Duration) {}
	MenuWait, quickMenuWait, PickerWait = 20*time.Millisecond, 20*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() {
		SwitchSleep, MenuWait, quickMenuWait, PickerWait = oldSleep, oldMenu, oldQuick, oldPicker
	})
}

// constantTab answers every script with one fixture.
type constantTab struct{ answer string }

func (c *constantTab) JS(string) (any, error) { return c.answer, nil }
func (c *constantTab) CDP(string, map[string]any) (any, error) {
	return nil, nil
}

// The fixtures are the page's own answers, so they carry the shape the Menu
// script returns: one of its three roles, no blank line (it drops those), the
// point it always reports, and text it has already collapsed. A fixture
// written by hand drifts from that shape, and a test pinned to it then
// proves nothing about the page.
func TestMenuFixturesKeepThePageOwnShape(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "*menu-*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no menu fixture to check")
	}
	roles := map[string]bool{"menuitem": true, "menuitemradio": true, "option": true}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		var doc struct {
			Items []struct {
				Text  string   `json:"text"`
				Role  string   `json:"role"`
				Lines []string `json:"lines"`
				X     *float64 `json:"x"`
				Y     *float64 `json:"y"`
			} `json:"items"`
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatalf("%s is not the page's own JSON: %v\n%s", file, err, data)
		}
		if len(doc.Items) == 0 {
			t.Fatalf("%s: no rows", file)
		}
		for i, it := range doc.Items {
			if !roles[it.Role] {
				t.Errorf("%s row %d: role %q is not one the Menu script returns", file, i, it.Role)
			}
			if len(it.Lines) == 0 {
				t.Errorf("%s row %d: no lines", file, i)
			}
			for _, line := range it.Lines {
				if strings.TrimSpace(line) == "" {
					t.Errorf("%s row %d: an empty line, which the script drops: %q", file, i, it.Lines)
				}
			}
			if it.X == nil || it.Y == nil || *it.X <= 0 || *it.Y <= 0 {
				t.Errorf("%s row %d: no point reported (x=%v y=%v), and the script always sends one", file, i, it.X, it.Y)
			}
			if it.Text == "" || strings.TrimSpace(it.Text) != it.Text || strings.Contains(it.Text, "  ") {
				t.Errorf("%s row %d: text is not collapsed the way the script sends it: %q", file, i, it.Text)
			}
			if len(it.Lines) > 0 && !strings.HasPrefix(it.Text, it.Lines[0]) {
				t.Errorf("%s row %d: text %q does not start with its first line %q", file, i, it.Text, it.Lines[0])
			}
		}
	}
}

func TestChatGPTListFromTodayFixture(t *testing.T) {
	tab := &constantTab{answer: fixture(t, "chatgpt-models-2026-12-19.json")}
	entries, read := readModelList(tab)
	if !read {
		t.Fatal("the page's own model list must read")
	}
	if got, want := strings.Join(entryValues(entries), ","),
		"gpt-5-6,gpt-5-6-mini,gpt-6,gpt-6-mini,auto"; got != want {
		t.Fatalf("values = %s want %s", got, want)
	}
	if entries[0].Name != "GPT-5.6 Luna" || entries[4].Name != "Auto" {
		t.Fatalf("names = %q, %q", entries[0].Name, entries[4].Name)
	}
	if !strings.Contains(entries[4].Description, "right model") {
		t.Fatalf("Auto lost its line: %+v", entries[4])
	}
}

// Negative control: a page whose list call was refused is not a list. The
// refresh must fall back to the picker, never serve invented rows.
func TestReadModelListRefusesARefusedCall(t *testing.T) {
	tab := &constantTab{answer: `{"ok":false,"why":"the model list answered 401"}`}
	if entries, read := readModelList(tab); read || len(entries) != 0 {
		t.Fatalf("a refused list read as models: %+v", entries)
	}
}

// listOnlyTab is today's ChatGPT page: no model control at all (the
// composer shows Add files, Think, Dictate, Start Voice), and its own
// list API is the only live source of model rows.
type listOnlyTab struct {
	models string
	clicks int
}

func (l *listOnlyTab) JS(script string) (any, error) {
	if strings.Contains(script, "backend-api/models") {
		return l.models, nil
	}
	return `{"ok":false}`, nil
}

func (l *listOnlyTab) CDP(string, map[string]any) (any, error) {
	l.clicks++
	return nil, nil
}

// Today's list holds five rows against fifteen built-ins, so the read is
// real and partial: the flag must never say complete for five of fifteen,
// because complete is what lets a page read stand in place of the built-ins.
func TestRefreshSiteReadsTheChatGPTListAsAPartialRead(t *testing.T) {
	shortWaits(t)
	tab := &listOnlyTab{models: fixture(t, "chatgpt-models-2026-12-19.json")}
	entries, complete, err := RefreshSite(tab, "chatgpt")
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if complete {
		t.Fatalf("five rows against the whole catalog must not read as complete: %+v", entries)
	}
	if len(entries) != 5 || entries[0].Value != "gpt-5-6" {
		t.Fatalf("entries = %+v", entries)
	}
	if tab.clicks != 0 {
		t.Fatalf("a page with no picker must not be clicked: %d clicks", tab.clicks)
	}
}

// The other half of that rule: a list that does hold every built-in row is
// complete, so the flag still means what it says.
func TestACompleteChatGPTListReadsAsComplete(t *testing.T) {
	shortWaits(t)
	catalog := Catalog("chatgpt")
	rows := make([]string, 0, len(catalog))
	for _, e := range catalog {
		rows = append(rows, `{"text":"`+e.Name+`\n`+e.Description+`","slug":"`+
			e.Value+`","title":"`+e.Name+`","lines":["`+e.Name+`","`+e.Description+`"]}`)
	}
	tab := &listOnlyTab{models: `{"ok":true,"items":[` + strings.Join(rows, ",") + `]}`}
	entries, complete, err := RefreshSite(tab, "chatgpt")
	if err != nil || !complete {
		t.Fatalf("a list holding every built-in row must be complete: %v complete=%v", err, complete)
	}
	if len(entries) != len(catalog) {
		t.Fatalf("entries = %d want %d", len(entries), len(catalog))
	}
}

func TestClaudeMenuFromTodayFixture(t *testing.T) {
	tab := &constantTab{answer: fixture(t, "claude-menu-2026-12-19.json")}
	rows, dropped, err := menuRows(tab, "claude")
	if err != nil {
		t.Fatal(err)
	}
	entries := ParseMenu("claude", rows)
	if got, want := strings.Join(entryValues(entries), ","),
		"fable-5-2,opus-5-5,sonnet-5-5,haiku-5-5"; got != want {
		t.Fatalf("values = %s want %s (rows %v)", got, want, rows)
	}
	// The Effort control, the submenu trigger and the plan note share the
	// popup; none of them is a model.
	joined := strings.Join(dropped, "\n")
	for _, want := range []string{"Effort", "More models", "Fable is included"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("dropped = %v, want it to hold %q", dropped, want)
		}
	}
}

// The menu behind "More models" is where eight more rows live; the live
// refresh read twelve on 19 Dec 2026, and this is that read pinned.
func TestClaudeExpandedMenuRevealsEveryOlderModel(t *testing.T) {
	tab := &constantTab{answer: fixture(t, "claude-menu-expanded-2026-12-19.json")}
	rows, _, err := menuRows(tab, "claude")
	if err != nil {
		t.Fatal(err)
	}
	entries := ParseMenu("claude", rows)
	if len(entries) != 12 {
		t.Fatalf("entries = %d want 12: %+v", len(entries), entryValues(entries))
	}
	if got, want := strings.Join(entryValues(entries), ","), "fable-5-2,opus-5-5,sonnet-5-5,"+
		"haiku-5-5,fable-5-1,fable-5,opus-5,opus-4-8,opus-4-7,opus-4-6,opus-3,sonnet-5"; got != want {
		t.Fatalf("values = %s want %s", got, want)
	}
}

func TestGeminiMenuFromTodayFixture(t *testing.T) {
	tab := &constantTab{answer: fixture(t, "gemini-menu-2026-12-19.json")}
	rows, dropped, err := menuRows(tab, "gemini")
	if err != nil {
		t.Fatal(err)
	}
	entries := ParseMenu("gemini", rows)
	// The page names its everyday mode Helium today; an earlier read the
	// same day said "4 Hydrogen". A name this build has never seen still
	// reads as itself, and the built-in Hydrogen row stays as the fallback.
	if got, want := strings.Join(entryValues(entries), ","),
		"auto,helium,neon,carbon"; got != want {
		t.Fatalf("values = %s want %s (rows %v)", got, want, rows)
	}
	// The attach rows share this one popup today.
	joined := strings.Join(dropped, "\n")
	for _, want := range []string{"Upload files", "Add from Drive", "Thinking level"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("dropped = %v, want it to hold %q", dropped, want)
		}
	}
}

// Negative control, exactly the 18 Dec failure: the popup the old script
// opened held only the attach rows. It must not read as a model list.
func TestTheStaleAttachOnlyMenuIsNotAModelList(t *testing.T) {
	tab := &constantTab{answer: `{"ok":true,"items":[
		{"text":"Upload files","role":"menuitem","lines":["Upload files"]},
		{"text":"Add from Drive","role":"menuitem","lines":["Add from Drive"]}]}`}
	rows, dropped, err := menuRows(tab, "gemini")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 || len(dropped) != 2 {
		t.Fatalf("an attach-only popup read as models: rows=%q dropped=%q", rows, dropped)
	}
}

func TestMistralMenuFromTodayFixture(t *testing.T) {
	tab := &constantTab{answer: fixture(t, "mistral-menu-2026-12-19.json")}
	rows, dropped, err := menuRows(tab, "mistral")
	if err != nil {
		t.Fatal(err)
	}
	entries := ParseMenu("mistral", rows)
	if got, want := strings.Join(entryValues(entries), ","),
		"fast,think,mistral-5-flash,mistral-5-nano,mistral-large-4"; got != want {
		t.Fatalf("values = %s want %s (rows %v)", got, want, rows)
	}
	joined := strings.Join(dropped, "\n")
	for _, want := range []string{"More models", "Managed by Mistral"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("dropped = %v, want it to hold %q", dropped, want)
		}
	}
}

// Same pin as Claude's: the live refresh read eight Mistral rows on
// 19 Dec 2026, three of them behind "More models".
func TestMistralExpandedMenuRevealsTheRest(t *testing.T) {
	tab := &constantTab{answer: fixture(t, "mistral-menu-expanded-2026-12-19.json")}
	rows, _, err := menuRows(tab, "mistral")
	if err != nil {
		t.Fatal(err)
	}
	entries := ParseMenu("mistral", rows)
	if got, want := strings.Join(entryValues(entries), ","), "fast,think,mistral-5-flash,"+
		"mistral-5-nano,mistral-large-4,glm-5-3,glm-5-3-flash-preview,deepseek-v4-1-flash"; got != want {
		t.Fatalf("values = %s want %s", got, want)
	}
}

// lateRowsTab paints its rows one at a time, so a read taken between two
// paints must not be mistaken for the whole menu.
type lateRowsTab struct {
	menu  []string
	reads int
}

func (l *lateRowsTab) JS(string) (any, error) {
	l.reads++
	n := l.reads
	if n > len(l.menu) {
		n = len(l.menu)
	}
	return `{"ok":true,"items":[` + strings.Join(l.menu[:n], ",") + `]}`, nil
}

func (l *lateRowsTab) CDP(string, map[string]any) (any, error) { return nil, nil }

func TestAwaitMenuWaitsForRowsToSettle(t *testing.T) {
	shortWaits(t)
	tab := &lateRowsTab{menu: []string{
		menuItemJSON("Auto", "menuitemradio"),
		menuItemJSON("Helium", "menuitemradio"),
		menuItemJSON("Neon", "menuitemradio"),
		menuItemJSON("Carbon", "menuitemradio"),
	}}
	rows, _, err := awaitMenu(tab, "gemini")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("rows = %d want 4: %v (reads %d)", len(rows), rows, tab.reads)
	}
}

// shutMenuTab is a hidden tab whose CDP press does nothing and whose own
// press opens the menu at once.
type shutMenuTab struct {
	menu    string
	open    bool
	clicks  int
	presses int
}

func (s *shutMenuTab) JS(script string) (any, error) {
	switch {
	case strings.Contains(script, "ArrowRight"):
		return `{"ok":true}`, nil
	case strings.Contains(script, "menuitemradio"):
		if s.open {
			return s.menu, nil
		}
		return `{"ok":false,"items":[]}`, nil
	case strings.Contains(script, "pointerdown"):
		s.presses++
		s.open = true
		return `{"ok":true}`, nil
	default:
		return `{"ok":true,"label":"Sonnet 5.5 Medium","x":10,"y":20}`, nil
	}
}

// pressedOnly counts one click per press, not one per CDP call: a click is
// a pressed event and a released event, and only the press is the click a
// person makes.
func pressedOnly(method string, params map[string]any) bool {
	return method == "Input.dispatchMouseEvent" && params["type"] == "mousePressed"
}

func (s *shutMenuTab) CDP(method string, params map[string]any) (any, error) {
	if pressedOnly(method, params) {
		s.clicks++
	}
	return nil, nil
}

func TestRefreshSitePressesTheTriggerWhenTheClickIsIgnored(t *testing.T) {
	shortWaits(t)
	tab := &shutMenuTab{menu: menuDoc(menuItemJSON("Sonnet 5.5", "menuitemradio"))}
	entries, _, err := RefreshSite(tab, "claude")
	if err != nil {
		t.Fatalf("a hidden tab's menu must still read: %v", err)
	}
	if len(entries) != 1 || entries[0].Value != "sonnet-5-5" {
		t.Fatalf("entries = %+v", entries)
	}
	if tab.presses != 1 {
		t.Fatalf("the trigger was pressed %d times in page, want 1", tab.presses)
	}
	if tab.clicks != 1 {
		t.Fatalf("the menu was clicked %d times, want the first press only", tab.clicks)
	}
}

// lateClickTab opens its menu only on the second CDP press, for a tab whose
// picker cannot be pressed from inside the page.
type lateClickTab struct {
	menu   string
	clicks int
}

func (l *lateClickTab) JS(script string) (any, error) {
	switch {
	case strings.Contains(script, "ArrowRight"):
		return `{"ok":true}`, nil
	case strings.Contains(script, "menuitemradio"):
		if l.clicks > 1 {
			return l.menu, nil
		}
		return `{"ok":false,"items":[]}`, nil
	case strings.Contains(script, "elementFromPoint"):
		return `{"ok":false,"why":"no button under the picker"}`, nil
	default:
		return `{"ok":true,"label":"6.2 High","x":10,"y":20}`, nil
	}
}

func (l *lateClickTab) CDP(method string, params map[string]any) (any, error) {
	if pressedOnly(method, params) {
		l.clicks++
	}
	return nil, nil
}

func TestRefreshSiteRetriesASilentClick(t *testing.T) {
	shortWaits(t)
	tab := &lateClickTab{menu: menuDoc(menuItemJSON("GPT-6", "menuitemradio"))}
	entries, _, err := RefreshSite(tab, "chatgpt")
	if err != nil {
		t.Fatalf("a menu that opens on the second press must read: %v", err)
	}
	if len(entries) != 1 || entries[0].Value != "gpt-6" {
		t.Fatalf("entries = %+v", entries)
	}
	if tab.clicks != 2 {
		t.Fatalf("the click was retried %d times, want exactly 2", tab.clicks)
	}
}

// latePaintTab is the tab that a second click would have broken: its own
// press opens the menu, but its first row arrives after the quick look.
type latePaintTab struct {
	menu    string
	clicks  int
	presses int
	paintAt time.Time
}

func (l *latePaintTab) JS(script string) (any, error) {
	switch {
	case strings.Contains(script, "ArrowRight"):
		return `{"ok":true}`, nil
	case strings.Contains(script, "pointerdown"):
		l.presses++
		l.paintAt = time.Now().Add(3 * quickMenuWait)
		return `{"ok":true}`, nil
	case strings.Contains(script, "menuitemradio"):
		if !l.paintAt.IsZero() && time.Now().After(l.paintAt) {
			return l.menu, nil
		}
		return `{"ok":false,"items":[]}`, nil
	default:
		return `{"ok":true,"label":"Sonnet 5.5 Medium","x":10,"y":20}`, nil
	}
}

func (l *latePaintTab) CDP(method string, params map[string]any) (any, error) {
	if !pressedOnly(method, params) {
		return nil, nil
	}
	l.clicks++
	if l.presses > 0 {
		// A click on a menu that is already open shuts it.
		l.paintAt = time.Time{}
	}
	return nil, nil
}

func TestRefreshSiteWaitsAfterAPressInsteadOfClickingAgain(t *testing.T) {
	shortWaits(t)
	MenuWait = 400 * time.Millisecond // the press needs longer than the quick look
	tab := &latePaintTab{menu: menuDoc(menuItemJSON("Sonnet 5.5", "menuitemradio"))}
	entries, _, err := RefreshSite(tab, "claude")
	if err != nil {
		t.Fatalf("a menu that opens on the press and paints late must read: %v", err)
	}
	if len(entries) != 1 || entries[0].Value != "sonnet-5-5" {
		t.Fatalf("entries = %+v", entries)
	}
	if tab.presses != 1 {
		t.Fatalf("presses = %d want 1", tab.presses)
	}
	if tab.clicks != 1 {
		t.Fatalf("clicks = %d want 1: the second click shuts a menu the press opened", tab.clicks)
	}
}
