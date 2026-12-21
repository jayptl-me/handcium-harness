package models

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// Ported from dia-agent/tests/test_model_catalogs.py.

func TestChatGPTCatalogIsTodaysPage(t *testing.T) {
	want := []string{
		"auto", "think", "gpt-6-2-astra", "gpt-6-2-sol", "gpt-6-2", "gpt-6-1-terra",
		"gpt-6-luna", "gpt-6-1-sol", "gpt-6-astra", "gpt-6-sol", "gpt-6",
		"gpt-5-6-sol", "gpt-5-6", "gpt-5-6-terra", "gpt-5-6-luna",
	}
	got := entryValues(Catalog("chatgpt"))
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("chatgpt values = %v", got)
	}
}

func mustMatch(t *testing.T, label, site, want string) {
	t.Helper()
	got, ok := Match(label, site)
	if !ok || got != want {
		t.Fatalf("match(%q,%q) = %q,%v want %q", label, site, got, ok, want)
	}
}

func TestMatchCases(t *testing.T) {
	mustMatch(t, "6.2 High", "chatgpt", "gpt-6-2")
	mustMatch(t, "GPT-6.2", "chatgpt", "gpt-6-2") // exact beats prefix
	mustMatch(t, "GPT-6.2 Astra", "chatgpt", "gpt-6-2-astra")
	mustMatch(t, "GPT-5.6 Sol Leaving on December 23", "chatgpt", "gpt-5-6-sol")
	mustMatch(t, "GPT-5.6 Leaving on December 23", "chatgpt", "gpt-5-6")
	mustMatch(t, "Sonnet 5.5 Medium", "claude", "sonnet-5-5")
	mustMatch(t, "Haiku 5.5 Fastest for quick answers", "claude", "haiku-5-5")
	mustMatch(t, "Sonnet 5", "claude", "sonnet-5") // not sonnet-5-5
	mustMatch(t, "Fast", "mistral", "fast")
	mustMatch(t, "Think Handle complex tasks", "mistral", "think")
	mustMatch(t, "GLM 5.3 Flash Preview", "mistral", "glm-5-3-flash-preview")
	mustMatch(t, "Everyday help 4 Hydrogen", "gemini", "hydrogen")
	mustMatch(t, "Code and complex work 4 Carbon", "gemini", "carbon")
	mustMatch(t, "Auto Adapts to your needs", "gemini", "auto")
	mustMatch(t, "Instant", "chatgpt", "auto")
	mustMatch(t, "Think", "chatgpt", "think")
}

func TestUnofferedMatchesNothing(t *testing.T) {
	if got, ok := Match("GPT-9.9", "chatgpt"); ok || got != "" {
		t.Fatalf("GPT-9.9 matched %q,%v; want nothing", got, ok)
	}
	if got, ok := Match("", "chatgpt"); ok || got != "" {
		t.Fatalf("empty matched %q,%v", got, ok)
	}
}

func mustNotMatch(t *testing.T, label, site string) {
	t.Helper()
	if got, ok := Match(label, site); ok {
		t.Fatalf("match(%q,%q) = %q,true; want no match (digit boundary)", label, site, got)
	}
}

// A longer version must never read as the shorter model: matching stops at
// a digit boundary, so a version the catalog does not offer matches nothing
// instead of stealing the stale shorter row (insight 7122cf09).
func TestMatchStopsAtADigitBoundary(t *testing.T) {
	mustNotMatch(t, "Opus 5.6", "claude") // not "opus-5"
	mustNotMatch(t, "GPT-6.3", "chatgpt") // not "gpt-6"
	mustNotMatch(t, "Opus 5.6 Locked unless Pro", "claude")
	// The boundary stops digits only: a name followed by a word still matches.
	mustMatch(t, "GPT-6 Luna top menu", "chatgpt", "gpt-6-luna")
	mustMatch(t, "Opus 5 High", "claude", "opus-5")
}

// Free-tier names researched 2026-12-11 (handcium-harness research report):
// ChatGPT Instant/Think are real free picker labels; Claude Sonnet 4.6 left
// the selector on 8 Dec 2026; Gemini Neon is Pro+, Carbon Ultra-only, and
// Argon/Pro/Flash are not current rows; Mistral Large/GLM free status is
// UNKNOWN, anticipated only if offered.
func TestFreeTierNames20261211(t *testing.T) {
	mustMatch(t, "Instant", "chatgpt", "auto")
	mustMatch(t, "Think", "chatgpt", "think")
	// Instant is the page's name for the auto row (the value agents and
	// refresh already pin), not a separate slug: refresh maps both the
	// Instant and Default rows to auto.
	if ChatGPTCatalog[0].Value != "auto" || ChatGPTCatalog[0].Name != "Instant" {
		t.Fatalf("chatgpt first row = %+v, want auto named Instant", ChatGPTCatalog[0])
	}
	if !slices.Contains(entryValues(Catalog("chatgpt")), "think") {
		t.Fatalf("chatgpt think row missing: %v", entryValues(Catalog("chatgpt")))
	}
	// Auto stays the recorded-only row (Switch refuses it as before).
	if DefaultModelFor("chatgpt") != "auto" {
		t.Fatalf("chatgpt default = %q, want auto", DefaultModelFor("chatgpt"))
	}
	if slices.Contains(entryValues(Catalog("claude")), "sonnet-4-6") {
		t.Fatal("claude sonnet-4-6 row must be retired (removed upstream 8 Dec 2026)")
	}
	if got, ok := Match("Sonnet 4.6", "claude"); ok {
		t.Fatalf("Sonnet 4.6 matched %q, want nothing", got)
	}
	if DefaultModelFor("claude") != "sonnet-5-5" {
		t.Fatalf("claude default = %q, want sonnet-5-5", DefaultModelFor("claude"))
	}
	claudeVals := entryValues(Catalog("claude"))
	if !slices.Contains(claudeVals, "opus-5-5") || !slices.Contains(claudeVals, "fable-5-2") {
		t.Fatal("claude locked Opus/Fable rows must stay")
	}
	geminiDesc := map[string]string{}
	for _, e := range GeminiCatalog {
		geminiDesc[e.Value] = e.Description
	}
	if !strings.Contains(geminiDesc["neon"], "Pro") {
		t.Fatalf("gemini neon description = %q, want Pro tier named", geminiDesc["neon"])
	}
	if !strings.Contains(geminiDesc["carbon"], "Ultra") {
		t.Fatalf("gemini carbon description = %q, want Ultra tier named", geminiDesc["carbon"])
	}
	geminiVals := entryValues(Catalog("gemini"))
	for _, v := range []string{"argon", "pro", "flash", "flash-lite"} {
		if slices.Contains(geminiVals, v) {
			t.Fatalf("gemini %q must not be a catalog row", v)
		}
	}
	for _, e := range MistralCatalog {
		if e.Value == "mistral-large-4" || strings.HasPrefix(e.Value, "glm-") {
			if !strings.Contains(e.Description, "UNKNOWN") || !strings.Contains(e.Description, "only if") {
				t.Fatalf("mistral %s description = %q, want UNKNOWN free status, only-if-offered", e.Value, e.Description)
			}
		}
	}
	if DefaultModelFor("mistral") != "fast" {
		t.Fatalf("mistral default = %q, want fast", DefaultModelFor("mistral"))
	}
}

func TestLockedRows(t *testing.T) {
	if !Locked("Fable 5.2 Pro, Max, or Ultra Upgrade") {
		t.Fatal("upgrade row must be locked")
	}
	if Locked("Haiku 5.5 Fastest for quick answers") {
		t.Fatal("haiku row must not be locked")
	}
	// Locked rows stay in the catalog, labelled.
	for _, e := range ClaudeCatalog {
		if strings.Contains(e.Value, "opus") && !strings.Contains(strings.ToLower(e.Description), "locked") {
			t.Fatalf("opus row %s should say locked: %q", e.Value, e.Description)
		}
	}
}

// fakeTab answers only the read script; records clicks instead of making them.
type fakeTab struct {
	label  string
	clicks [][2]any
}

func (f *fakeTab) JS(script string) (any, error) {
	if strings.Contains(script, "More models") {
		return `{"ok":true}`, nil
	}
	if strings.Contains(script, "menuitemradio") {
		return `{"ok":true,"items":[]}`, nil
	}
	return jsonString(map[string]any{"ok": true, "label": f.label, "x": 10, "y": 20}), nil
}

func (f *fakeTab) CDP(method string, params map[string]any) (any, error) {
	f.clicks = append(f.clicks, [2]any{params["x"], params["y"]})
	return nil, nil
}

func jsonString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func stubSwitchSleep(t *testing.T) *[]time.Duration {
	t.Helper()
	orig := SwitchSleep
	var sleeps []time.Duration
	SwitchSleep = func(d time.Duration) {
		sleeps = append(sleeps, d)
	}
	t.Cleanup(func() { SwitchSleep = orig })
	return &sleeps
}

type jsReply struct {
	val any
	err error
}

type switchScriptTab struct {
	pages      []jsReply
	menus      []jsReply
	submenus   []jsReply
	clickErrAt map[int]error

	pageCalls    int
	menuCalls    int
	submenuCalls int
	submenuExprs []string
	clicks       [][2]float64
	escapes      int
}

func (f *switchScriptTab) JS(script string) (any, error) {
	switch script {
	case SubmenuExpand, ClaudeExpand:
		f.submenuCalls++
		f.submenuExprs = append(f.submenuExprs, script)
		if f.submenuCalls <= len(f.submenus) {
			r := f.submenus[f.submenuCalls-1]
			return r.val, r.err
		}
		return `{"ok":false}`, nil
	case Menu:
		f.menuCalls++
		if f.menuCalls <= len(f.menus) {
			r := f.menus[f.menuCalls-1]
			return r.val, r.err
		}
		return `{"ok":true,"items":[]}`, nil
	default:
		f.pageCalls++
		if f.pageCalls <= len(f.pages) {
			r := f.pages[f.pageCalls-1]
			return r.val, r.err
		}
		return `{"ok":false,"label":"","x":0,"y":0}`, nil
	}
}

func (f *switchScriptTab) CDP(method string, params map[string]any) (any, error) {
	switch method {
	case "Input.dispatchMouseEvent":
		if params["type"] == "mousePressed" {
			f.clicks = append(f.clicks, [2]float64{coord(params, "x"), coord(params, "y")})
			if err := f.clickErrAt[len(f.clicks)]; err != nil {
				return nil, err
			}
		}
	case "Input.dispatchKeyEvent":
		if params["type"] == "keyDown" && params["key"] == "Escape" {
			f.escapes++
		}
	}
	return nil, nil
}

func pageJSON(ok bool, label string, x, y int) jsReply {
	return jsReply{val: jsonString(map[string]any{"ok": ok, "label": label, "x": x, "y": y})}
}

func menuJSON(items ...map[string]any) jsReply {
	return jsReply{val: jsonString(map[string]any{"ok": len(items) > 0, "items": items})}
}

func TestSwitchStaysHonest(t *testing.T) {
	stubSwitchSleep(t)

	got := Switch("gpt-6-2", nil, "chatgpt")
	if got.Truth != "recorded_only" || !strings.Contains(got.Why, "no ChatGPT tab") {
		t.Fatalf("no tab: %+v", got)
	}

	tab := &fakeTab{label: "6.2 High"}
	got = Switch("auto", tab, "chatgpt")
	if got.Applied || !strings.Contains(got.Why, "no Auto entry") {
		t.Fatalf("chatgpt auto: %+v", got)
	}

	tab = &fakeTab{label: "6.2 High"}
	got = Switch("gpt-6-2", tab, "chatgpt")
	if !got.Applied || got.Truth != "page" || len(tab.clicks) != 0 {
		t.Fatalf("already showing: %+v clicks=%v", got, tab.clicks)
	}

	// Locked Claude model refused before any click.
	tab = &fakeTab{label: "Sonnet 5.5 Medium"}
	got = Switch("opus-5-5", tab, "claude")
	if got.Applied || !strings.Contains(got.Why, "locked") || len(tab.clicks) != 0 {
		t.Fatalf("locked switch: %+v clicks=%v", got, tab.clicks)
	}

	// Unknown value for the site.
	got = Switch("gpt-6-2", tab, "claude")
	if got.Applied || !strings.Contains(got.Why, "no such model for Claude") {
		t.Fatalf("unknown value: %+v", got)
	}
}

func TestSwitchTopLevelSuccess(t *testing.T) {
	sleeps := stubSwitchSleep(t)
	tab := &switchScriptTab{
		pages: []jsReply{
			pageJSON(true, "6.2 High", 100, 200),
			pageJSON(true, "GPT-6.2 Astra", 100, 200),
		},
		menus: []jsReply{
			menuJSON(
				map[string]any{"text": "GPT-6.2 Astra", "x": 150, "y": 260},
				map[string]any{"text": "GPT-6.2", "x": 150, "y": 300},
			),
		},
	}

	got := Switch("gpt-6-2-astra", tab, "chatgpt")
	if !got.Applied || got.Truth != "page" || got.Page != "GPT-6.2 Astra" || got.Why != "the page took the choice" {
		t.Fatalf("top-level switch = %+v", got)
	}
	if len(tab.clicks) != 2 || tab.clicks[0] != [2]float64{100, 200} || tab.clicks[1] != [2]float64{150, 260} {
		t.Fatalf("clicks = %v, want trigger then item", tab.clicks)
	}
	if tab.submenuCalls != 0 || tab.escapes != 0 {
		t.Fatalf("submenuCalls=%d escapes=%d, want 0, 0", tab.submenuCalls, tab.escapes)
	}
	if len(*sleeps) != 2 || (*sleeps)[0] != 600*time.Millisecond || (*sleeps)[1] != 800*time.Millisecond {
		t.Fatalf("sleeps = %v, want [600ms 800ms]", *sleeps)
	}
}

func TestSwitchSubmenuChatGPTAndClaude(t *testing.T) {
	t.Run("chatgpt older models", func(t *testing.T) {
		sleeps := stubSwitchSleep(t)
		tab := &switchScriptTab{
			pages: []jsReply{
				pageJSON(true, "6.2 High", 40, 50),
				pageJSON(true, "GPT-6.1 Sol", 40, 50),
			},
			menus: []jsReply{
				menuJSON(
					map[string]any{"text": "GPT-6.2", "x": 60, "y": 100},
					map[string]any{"text": "Older models", "x": 60, "y": 140},
				),
				menuJSON(
					map[string]any{"text": "GPT-6.1 Sol", "x": 220, "y": 180},
				),
			},
			submenus: []jsReply{{val: `{"ok":true}`}},
		}

		got := Switch("gpt-6-1-sol", tab, "chatgpt")
		if !got.Applied || got.Truth != "page" || got.Page != "GPT-6.1 Sol" || got.Why != "the page took the choice" {
			t.Fatalf("chatgpt submenu switch = %+v", got)
		}
		if tab.submenuCalls != 1 || tab.submenuExprs[0] != SubmenuExpand {
			t.Fatalf("submenu calls = %d, exprs match SubmenuExpand=%v", tab.submenuCalls, len(tab.submenuExprs) > 0 && tab.submenuExprs[0] == SubmenuExpand)
		}
		if len(tab.clicks) != 2 || tab.clicks[1] != [2]float64{220, 180} {
			t.Fatalf("clicks = %v", tab.clicks)
		}
		if len(*sleeps) != 3 || (*sleeps)[1] != 700*time.Millisecond {
			t.Fatalf("sleeps = %v, want 700ms submenu wait", *sleeps)
		}
	})

	t.Run("claude more models", func(t *testing.T) {
		sleeps := stubSwitchSleep(t)
		tab := &switchScriptTab{
			pages: []jsReply{
				pageJSON(true, "Sonnet 5.5 Medium", 40, 50),
				pageJSON(true, "Sonnet 5", 40, 50),
			},
			menus: []jsReply{
				menuJSON(
					map[string]any{"text": "Sonnet 5.5", "x": 60, "y": 100},
					map[string]any{"text": "More models", "x": 60, "y": 140},
				),
				menuJSON(
					map[string]any{"text": "Sonnet 5", "x": 210, "y": 170},
				),
			},
			submenus: []jsReply{{val: `{"ok":true}`}},
		}

		got := Switch("sonnet-5", tab, "claude")
		if !got.Applied || got.Truth != "page" || got.Page != "Sonnet 5" || got.Why != "the page took the choice" {
			t.Fatalf("claude submenu switch = %+v", got)
		}
		if tab.submenuCalls != 1 || tab.submenuExprs[0] != SubmenuExpand {
			t.Fatalf("claude submenu must use SubmenuExpand: calls=%d", tab.submenuCalls)
		}
		if len(*sleeps) != 3 || (*sleeps)[1] != 700*time.Millisecond {
			t.Fatalf("sleeps = %v", *sleeps)
		}
	})

	t.Run("submenu not present skips sleep and second read", func(t *testing.T) {
		sleeps := stubSwitchSleep(t)
		tab := &switchScriptTab{
			pages: []jsReply{
				pageJSON(true, "6.2 High", 40, 50),
			},
			menus: []jsReply{
				menuJSON(map[string]any{"text": "GPT-6.2", "x": 60, "y": 100}),
			},
			submenus: []jsReply{{val: `{"ok":false}`}},
		}

		got := Switch("gpt-6-1-sol", tab, "chatgpt")
		if got.Applied || got.Truth != "recorded_only" || got.Why != "the page does not offer GPT-6.1 Sol" {
			t.Fatalf("submenu ok=false = %+v", got)
		}
		if tab.submenuCalls != 1 {
			t.Fatalf("submenuCalls = %d, want 1", tab.submenuCalls)
		}
		if tab.menuCalls != 1 {
			t.Fatalf("menuCalls = %d, want 1 (skip second read)", tab.menuCalls)
		}
		if len(*sleeps) != 1 || (*sleeps)[0] != 600*time.Millisecond {
			t.Fatalf("sleeps = %v, want only [600ms]", *sleeps)
		}
		if tab.escapes != 1 {
			t.Fatalf("escapes = %d, want 1", tab.escapes)
		}
	})

	t.Run("non-submenu site skips SubmenuExpand", func(t *testing.T) {
		stubSwitchSleep(t)
		tab := &switchScriptTab{
			pages: []jsReply{pageJSON(true, "Fast", 40, 50)},
			menus: []jsReply{menuJSON(map[string]any{"text": "Fast", "x": 60, "y": 100})},
		}

		got := Switch("think", tab, "mistral")
		if got.Applied || got.Why != "the page does not offer Think" {
			t.Fatalf("mistral not offered = %+v", got)
		}
		if tab.submenuCalls != 0 || tab.escapes != 1 {
			t.Fatalf("submenuCalls=%d escapes=%d, want 0, 1", tab.submenuCalls, tab.escapes)
		}
	})
}

func TestSwitchSubmenuErrors(t *testing.T) {
	t.Run("submenu js error", func(t *testing.T) {
		sleeps := stubSwitchSleep(t)
		tab := &switchScriptTab{
			pages:    []jsReply{pageJSON(true, "6.2 High", 40, 50)},
			menus:    []jsReply{menuJSON(map[string]any{"text": "GPT-6.2", "x": 60, "y": 100})},
			submenus: []jsReply{{err: errors.New("eval failed")}},
		}

		got := Switch("gpt-6-1-sol", tab, "chatgpt")
		if got.Applied || got.Truth != "recorded_only" || !strings.Contains(got.Why, "the page could not be driven") {
			t.Fatalf("submenu js error = %+v", got)
		}
		if tab.menuCalls != 1 || len(*sleeps) != 1 || tab.escapes != 1 {
			t.Fatalf("menuCalls=%d sleeps=%v escapes=%d", tab.menuCalls, *sleeps, tab.escapes)
		}
	})

	t.Run("submenu invalid json", func(t *testing.T) {
		stubSwitchSleep(t)
		tab := &switchScriptTab{
			pages:    []jsReply{pageJSON(true, "Sonnet 5.5 Medium", 40, 50)},
			menus:    []jsReply{menuJSON(map[string]any{"text": "Sonnet 5.5", "x": 60, "y": 100})},
			submenus: []jsReply{{val: "{bad json"}},
		}

		got := Switch("sonnet-5", tab, "claude")
		if got.Applied || !strings.Contains(got.Why, "the page could not be driven") || tab.escapes != 1 {
			t.Fatalf("submenu invalid json = %+v escapes=%d", got, tab.escapes)
		}
	})

	t.Run("submenu followup menu read error", func(t *testing.T) {
		stubSwitchSleep(t)
		tab := &switchScriptTab{
			pages: []jsReply{pageJSON(true, "Sonnet 5.5 Medium", 40, 50)},
			menus: []jsReply{
				menuJSON(map[string]any{"text": "Sonnet 5.5", "x": 60, "y": 100}),
				{err: errors.New("menu read failed")},
			},
			submenus: []jsReply{{val: `{"ok":true}`}},
		}

		got := Switch("sonnet-5", tab, "claude")
		if got.Applied || got.Truth != "recorded_only" || !strings.Contains(got.Why, "the page could not be driven") {
			t.Fatalf("followup menu error = %+v", got)
		}
		if tab.menuCalls != 2 || tab.escapes != 1 {
			t.Fatalf("menuCalls=%d escapes=%d, want 2, 1", tab.menuCalls, tab.escapes)
		}
	})
}

// The why strings must carry the error's own text, not its Go type: a person
// reading "(*errors.errorString)" learns nothing about what broke (insight de2f201a).
func TestPageReadErrorPrintsTheErrorText(t *testing.T) {
	tab := &switchScriptTab{pages: []jsReply{{err: errors.New("socket closed by peer")}}}
	got := Page(tab, "chatgpt")
	why, _ := got["why"].(string)
	if !strings.Contains(why, "socket closed by peer") {
		t.Fatalf("Page why = %q, want the error text", why)
	}
	if strings.Contains(why, "errorString") {
		t.Fatalf("Page why prints the error's type, not its text: %q", why)
	}
}

func TestSwitchDriveErrorPrintsTheErrorText(t *testing.T) {
	stubSwitchSleep(t)
	tab := &switchScriptTab{
		pages:    []jsReply{pageJSON(true, "6.2 High", 40, 50)},
		menus:    []jsReply{menuJSON(map[string]any{"text": "GPT-6.2", "x": 60, "y": 100})},
		submenus: []jsReply{{err: errors.New("eval failed: target closed")}},
	}
	got := Switch("gpt-6-1-sol", tab, "chatgpt")
	if !strings.Contains(got.Why, "eval failed: target closed") {
		t.Fatalf("Switch why = %q, want the error text", got.Why)
	}
	if strings.Contains(got.Why, "errorString") {
		t.Fatalf("Switch why prints the error's type, not its text: %q", got.Why)
	}
}

func TestSwitchPostClickPageFailures(t *testing.T) {
	t.Run("post-click js error clears stale page and reports why", func(t *testing.T) {
		stubSwitchSleep(t)
		tab := &switchScriptTab{
			pages: []jsReply{
				pageJSON(true, "6.2 High", 40, 50),
				{err: errors.New("tab navigated")},
			},
			menus: []jsReply{
				menuJSON(map[string]any{"text": "GPT-6.2 Astra", "x": 120, "y": 160}),
			},
		}

		got := Switch("gpt-6-2-astra", tab, "chatgpt")
		if got.Applied || got.Truth != "recorded_only" {
			t.Fatalf("post-click error = %+v", got)
		}
		if got.Page != "" {
			t.Fatalf("stale page label kept: %q, want empty", got.Page)
		}
		if !strings.Contains(got.Why, "the page could not be read") {
			t.Fatalf("why = %q, want page read error", got.Why)
		}
		if tab.escapes != 0 {
			t.Fatalf("escapes = %d, want 0 after click", tab.escapes)
		}
	})

	t.Run("post-click ok false without why reports no model picker", func(t *testing.T) {
		stubSwitchSleep(t)
		tab := &switchScriptTab{
			pages: []jsReply{
				pageJSON(true, "6.2 High", 40, 50),
				pageJSON(false, "Fallback Label", 0, 0),
			},
			menus: []jsReply{
				menuJSON(map[string]any{"text": "GPT-6.2 Astra", "x": 120, "y": 160}),
			},
		}

		got := Switch("gpt-6-2-astra", tab, "chatgpt")
		if got.Applied || got.Truth != "recorded_only" {
			t.Fatalf("post-click ok=false = %+v", got)
		}
		if got.Page != "Fallback Label" {
			t.Fatalf("page = %q, want Fallback Label", got.Page)
		}
		if got.Why != "the page has no model picker" {
			t.Fatalf("why = %q, want 'the page has no model picker'", got.Why)
		}
		if tab.escapes != 0 {
			t.Fatalf("escapes = %d, want 0", tab.escapes)
		}
	})
}

func TestSwitchZeroCoordinatesLockedClickErrorsAndRefused(t *testing.T) {
	t.Run("zero trigger coordinates", func(t *testing.T) {
		stubSwitchSleep(t)
		tab := &switchScriptTab{
			pages: []jsReply{pageJSON(true, "6.2 High", 0, 50)},
		}
		got := Switch("gpt-6-2-astra", tab, "chatgpt")
		if got.Applied || got.Why != "the page's model picker is not on screen" || len(tab.clicks) != 0 {
			t.Fatalf("zero trigger coords = %+v clicks=%v", got, tab.clicks)
		}
	})

	t.Run("zero menu item coordinates treated as not offered", func(t *testing.T) {
		stubSwitchSleep(t)
		tab := &switchScriptTab{
			pages: []jsReply{pageJSON(true, "6.2 High", 40, 50)},
			menus: []jsReply{
				menuJSON(map[string]any{"text": "GPT-6.2 Astra", "x": 0, "y": 160}),
			},
			submenus: []jsReply{{val: `{"ok":false}`}},
		}
		got := Switch("gpt-6-2-astra", tab, "chatgpt")
		if got.Applied || got.Why != "the page does not offer GPT-6.2 Astra" || len(tab.clicks) != 1 || tab.escapes != 1 {
			t.Fatalf("zero item coords = %+v clicks=%v escapes=%d", got, tab.clicks, tab.escapes)
		}
	})

	t.Run("locked row in menu dismisses without clicking item", func(t *testing.T) {
		stubSwitchSleep(t)
		tab := &switchScriptTab{
			pages: []jsReply{pageJSON(true, "6.2 High", 40, 50)},
			menus: []jsReply{
				menuJSON(map[string]any{"text": "GPT-6.2 Astra Upgrade", "x": 120, "y": 160}),
			},
		}
		got := Switch("gpt-6-2-astra", tab, "chatgpt")
		if got.Applied || got.Why != "the page offers GPT-6.2 Astra only locked on this plan" {
			t.Fatalf("locked menu row = %+v", got)
		}
		if len(tab.clicks) != 1 || tab.escapes != 1 {
			t.Fatalf("clicks=%v escapes=%d, want 1 trigger click and 1 escape", tab.clicks, tab.escapes)
		}
	})

	t.Run("trigger click error", func(t *testing.T) {
		stubSwitchSleep(t)
		tab := &switchScriptTab{
			pages:      []jsReply{pageJSON(true, "6.2 High", 40, 50)},
			clickErrAt: map[int]error{1: errors.New("cdp click failed")},
		}
		got := Switch("gpt-6-2-astra", tab, "chatgpt")
		if got.Applied || !strings.Contains(got.Why, "the page could not be driven") || tab.escapes != 1 {
			t.Fatalf("trigger click error = %+v escapes=%d", got, tab.escapes)
		}
	})

	t.Run("first menu read error", func(t *testing.T) {
		stubSwitchSleep(t)
		tab := &switchScriptTab{
			pages: []jsReply{pageJSON(true, "6.2 High", 40, 50)},
			menus: []jsReply{{err: errors.New("menu eval failed")}},
		}
		got := Switch("gpt-6-2-astra", tab, "chatgpt")
		if got.Applied || !strings.Contains(got.Why, "the page could not be driven") || tab.escapes != 1 {
			t.Fatalf("first menu error = %+v escapes=%d", got, tab.escapes)
		}
	})

	t.Run("item click error", func(t *testing.T) {
		stubSwitchSleep(t)
		tab := &switchScriptTab{
			pages:      []jsReply{pageJSON(true, "6.2 High", 40, 50)},
			menus:      []jsReply{menuJSON(map[string]any{"text": "GPT-6.2 Astra", "x": 120, "y": 160})},
			clickErrAt: map[int]error{2: errors.New("item click failed")},
		}
		got := Switch("gpt-6-2-astra", tab, "chatgpt")
		if got.Applied || !strings.Contains(got.Why, "the page could not be driven") || tab.escapes != 1 {
			t.Fatalf("item click error = %+v escapes=%d", got, tab.escapes)
		}
	})

	t.Run("refused switch keeps post-click label", func(t *testing.T) {
		stubSwitchSleep(t)
		tab := &switchScriptTab{
			pages: []jsReply{
				pageJSON(true, "6.2 High", 40, 50),
				pageJSON(true, "GPT-6.2", 40, 50),
			},
			menus: []jsReply{
				menuJSON(map[string]any{"text": "GPT-6.2 Astra", "x": 120, "y": 160}),
			},
		}
		got := Switch("gpt-6-2-astra", tab, "chatgpt")
		if got.Applied || got.Truth != "recorded_only" || got.Page != "GPT-6.2" || got.Why != "the page did not take the choice; it still shows GPT-6.2" {
			t.Fatalf("refused switch = %+v", got)
		}
		if tab.escapes != 0 {
			t.Fatalf("escapes = %d, want 0", tab.escapes)
		}
	})
}
