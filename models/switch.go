package models

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Read scripts: one expression per read of what the page's own picker shows.
const (
	// ChatGPT: legacy header picker first, then the composer pill.
	Read = `(() => {
  const norm = t => (t || '').replace(/\s+/g, ' ').trim();
  const shown = e => !!e && e.getBoundingClientRect().width > 0;
  const first = list => list.find(shown) || null;
  const el = first([
    document.querySelector('button[aria-label="Select ChatGPT model"][aria-haspopup="menu"]'),
    document.querySelector('button[data-testid="model-switcher-dropdown-button"]'),
    ...document.querySelectorAll(
      '[data-composer-transition-slot="trailing"] button[aria-haspopup="menu"]'),
    ...document.querySelectorAll('button.__composer-pill[aria-haspopup="menu"]'),
    ...document.querySelectorAll('form button[aria-haspopup="menu"][data-tone="neutral"]'),
  ]);
  const labels = [...document.querySelectorAll(
    '[class*="TriggerModelLabel"], [class*="TriggerChatSelectionLabel"]')]
    .filter(shown).map(e => norm(e.textContent)).filter(Boolean);
  const r = el ? el.getBoundingClientRect() : null;
  return JSON.stringify({
    ok: !!el,
    label: el ? norm(el.innerText || el.textContent) : (labels[0] || ''),
    labels: labels,
    x: r ? Math.round(r.left + r.width / 2) : 0,
    y: r ? Math.round(r.top + r.height / 2) : 0
  });
})()`

	// The open picker's entries and where they are. Read only. `lines` keeps
	// the row's own line breaks (the first line is the model name, the rest
	// is the page's description), and `role` tells a model's radio row from
	// an action row ("Upload files") that happens to share the popup.
	Menu = `(() => {
  const norm = t => (t || '').replace(/\s+/g, ' ').trim();
  const items = [...document.querySelectorAll(
    '[role="menuitemradio"], [role="menuitem"], [role="option"]')]
    .filter(e => e.getBoundingClientRect().width > 0)
    .map(e => {
      const raw = (e.innerText || e.textContent || '').trim();
      const r = e.getBoundingClientRect();
      return {text: norm(raw), role: e.getAttribute('role') || '',
              lines: raw.split('\n').map(s => s.trim()).filter(Boolean),
              x: Math.round(r.left + r.width / 2), y: Math.round(r.top + r.height / 2)};
    });
  return JSON.stringify({ok: items.length > 0, items: items});
})()`

	// A row that opens a second menu ("More models" on Claude, "Older
	// models" on ChatGPT). Focus + ArrowRight opens it; see ClaudeExpand.
	SubmenuExpand = `(() => {
  const e = [...document.querySelectorAll('[role="menuitemradio"], [role="menuitem"], [role="option"]')]
    .find(x => {
      const t = (x.innerText || '').trim().toLowerCase();
      return t.startsWith('more models') || t.startsWith('older models');
    });
  if (!e) return JSON.stringify({ok: false});
  e.focus();
  e.dispatchEvent(new KeyboardEvent('keydown', {key: 'ArrowRight', code: 'ArrowRight', bubbles: true}));
  return JSON.stringify({ok: true});
})()`

	// Claude: testid'd trigger; aria-label carries "Model: Sonnet 5.5 Medium".
	ClaudeRead = `(() => {
  const norm = t => (t || '').replace(/\s+/g, ' ').trim();
  const b = document.querySelector('button[data-testid="model-selector-dropdown"]');
  if (!b) return JSON.stringify({ok: false, label: '', x: 0, y: 0});
  const r = b.getBoundingClientRect();
  const lab = (b.getAttribute('aria-label') || '').replace(/^Model:\s*/, '');
  return JSON.stringify({ok: r.width > 0, label: norm(lab),
    x: Math.round(r.left + r.width / 2), y: Math.round(r.top + r.height / 2)});
})()`

	// Mistral Work: one "Choose model" button whose text is the current mode.
	MistralRead = `(() => {
  const norm = t => (t || '').replace(/\s+/g, ' ').trim();
  const b = [...document.querySelectorAll('button')]
    .find(e => (e.getAttribute('aria-label') || '') === 'Choose model');
  if (!b) return JSON.stringify({ok: false, label: '', x: 0, y: 0});
  const r = b.getBoundingClientRect();
  return JSON.stringify({ok: r.width > 0, label: norm(b.innerText || b.textContent),
    x: Math.round(r.left + r.width / 2), y: Math.round(r.top + r.height / 2)});
})()`

	// Gemini: mode picker; aria-label "Open mode picker, currently Hydrogen".
	GeminiRead = `(() => {
  const norm = t => (t || '').replace(/\s+/g, ' ').trim();
  const b = document.querySelector('button[aria-label^="Open mode picker"]');
  if (!b) return JSON.stringify({ok: false, label: '', x: 0, y: 0});
  const r = b.getBoundingClientRect();
  return JSON.stringify({ok: r.width > 0, label: norm(b.innerText || b.textContent),
    x: Math.round(r.left + r.width / 2), y: Math.round(r.top + r.height / 2)});
})()`

	// ChatGPT: today's page has no model control at all. Its composer
	// shows Add files, Think, Dictate and Start Voice, the header has no
	// model button, and the only live source of model rows is the list the
	// page's own picker is built from: GET /backend-api/models, read on the
	// page's own session (measured 18 Dec 2026: five rows, default "auto").
	ChatGPTList = `(async () => {
  try {
    const r = await fetch('/backend-api/models', {credentials: 'include',
      headers: {accept: 'application/json'}});
    if (!r.ok) return JSON.stringify({ok: false, why: 'the model list answered ' + r.status});
    const doc = await r.json();
    const models = Array.isArray(doc.models) ? doc.models : [];
    const items = models.filter(m => m && m.slug).map(m => ({
      text: [m.title, m.description].filter(Boolean).join('\n'),
      slug: m.slug,
      title: m.title || '',
      lines: [m.title, m.description].filter(Boolean)
    }));
    return JSON.stringify({ok: items.length > 0,
      default: doc.default_model_slug || '', items: items});
  } catch (e) {
    return JSON.stringify({ok: false, why: 'the model list could not be read'});
  }
})()`

	// Claude hides older models behind "More models": focus + ArrowRight
	// opens it; a plain click dismisses the whole menu.
	ClaudeExpand = `(() => {
  const e = [...document.querySelectorAll('[role="menuitemradio"], [role="menuitem"], [role="option"]')]
    .find(x => (x.innerText || '').trim().startsWith('More models'));
  if (!e) return JSON.stringify({ok: false});
  e.focus();
  e.dispatchEvent(new KeyboardEvent('keydown', {key: 'ArrowRight', code: 'ArrowRight', bubbles: true}));
  return JSON.stringify({ok: true});
})()`
)

// Reads maps site to its picker-read script.
var Reads = map[string]string{
	"chatgpt": Read, "claude": ClaudeRead, "mistral": MistralRead, "gemini": GeminiRead,
}

// Menus maps site to its open-menu script (the same menu everywhere today).
var Menus = map[string]string{
	"chatgpt": Menu, "claude": Menu, "mistral": Menu, "gemini": Menu,
}

// Tab is what Switch needs of a tab: evaluate a script, and drive CDP.
// tabdriver.Tab satisfies it.
type Tab interface {
	JS(expression string) (any, error)
	CDP(method string, params map[string]any) (any, error)
}

func jsString(tab Tab, script string) (string, error) {
	value, err := tab.JS(script)
	if err != nil {
		return "", err
	}
	switch v := value.(type) {
	case nil:
		return "", nil
	case string:
		return v, nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
}

// Page reads what the page's picker shows now, plus the value it maps to.
func Page(tab Tab, site string) map[string]any {
	script := Reads[site]
	if script == "" {
		script = Read
	}
	raw, err := jsString(tab, script)
	if err != nil {
		return map[string]any{"ok": false, "label": "", "matched": nil,
			"why": fmt.Sprintf("the page could not be read: %v", err)}
	}
	var state map[string]any
	if err := json.Unmarshal([]byte(rawOrEmpty(raw)), &state); err != nil || state == nil {
		return map[string]any{"ok": false, "label": "", "matched": nil, "why": "the page said nothing"}
	}
	label, _ := state["label"].(string)
	if label == "" {
		if labels, isList := state["labels"].([]any); isList && len(labels) > 0 {
			if first, isStr := labels[0].(string); isStr {
				state["label"] = first
				label = first
			}
		}
	}
	if matched, ok := Match(label, site); ok {
		state["matched"] = matched
	} else {
		state["matched"] = nil
	}
	return state
}

func rawOrEmpty(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return "{}"
	}
	return raw
}

func coord(state map[string]any, key string) float64 {
	switch v := state[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case json.Number:
		f, _ := v.Float64()
		return f
	}
	return 0
}

// SwitchSleep paces the page clicks. Tests replace it with a no-op.
var SwitchSleep = func(d time.Duration) { time.Sleep(d) }

// SwitchResult says exactly what a switch did. Applied is true only when a
// second read of the page showed the requested model.
type SwitchResult struct {
	Value   string `json:"value"`
	Applied bool   `json:"applied"`
	Truth   string `json:"truth"`
	Page    string `json:"page"`
	Why     string `json:"why"`
}

// click drives a real mouse press/release: a synthetic DOM click is ignored
// by the popover; a real input event is not.
func click(tab Tab, x, y float64) error {
	for _, kind := range []string{"mousePressed", "mouseReleased"} {
		if _, err := tab.CDP("Input.dispatchMouseEvent", map[string]any{
			"type": kind, "x": x, "y": y, "button": "left", "clickCount": 1,
		}); err != nil {
			return err
		}
	}
	return nil
}

// pressAt engages the control the picker read found at x,y from inside the
// page. A tab the browser has parked in the background does not always let
// a CDP mouse press through (measured on Claude, 18 Dec 2026: the menu
// never opened for a claimed-but-hidden tab, while the page's own click()
// opened it), so the same control is pressed in page before a silent menu
// is believed.
//
// The press is the whole pointer sequence, not click() alone: a page wired
// to pointerdown never sees a bare click (measured on Mistral, 18 Dec 2026:
// click() left its menu shut, the sequence below opened it on a hidden tab).
func pressAt(x, y float64) string {
	return fmt.Sprintf(`(() => {
  const el = document.elementFromPoint(%g, %g);
  let btn = null;
  for (let n = el, i = 0; n && i < 6; i++, n = n.parentElement) {
    if (n.tagName === 'BUTTON' || n.getAttribute('role') === 'button') { btn = n; break; }
  }
  if (!btn) return JSON.stringify({ok: false, why: 'no button under the picker'});
  const r = btn.getBoundingClientRect();
  const base = {bubbles: true, cancelable: true, composed: true, view: window,
    clientX: r.left + r.width / 2, clientY: r.top + r.height / 2, button: 0, buttons: 1};
  const pointer = (type, extra) => new PointerEvent(type,
    Object.assign({}, base, {pointerId: 1, pointerType: 'mouse', isPrimary: true}, extra));
  btn.dispatchEvent(pointer('pointerover', {}));
  btn.dispatchEvent(pointer('pointerdown', {}));
  btn.dispatchEvent(new MouseEvent('mousedown', base));
  btn.dispatchEvent(pointer('pointerup', {buttons: 0}));
  btn.dispatchEvent(new MouseEvent('mouseup', Object.assign({}, base, {buttons: 0})));
  btn.dispatchEvent(new MouseEvent('click', Object.assign({}, base, {buttons: 0})));
  return JSON.stringify({ok: true});
})()`, x, y)
}

func dismiss(tab Tab) {
	for _, kind := range []string{"keyDown", "keyUp"} {
		_, _ = tab.CDP("Input.dispatchKeyEvent", map[string]any{
			"type": kind, "key": "Escape", "code": "Escape",
			"windowsVirtualKeyCode": 27, "nativeVirtualKeyCode": 27,
		})
	}
}

// Switch moves the page's own picker to value and re-reads it. tab may be nil.
func Switch(value string, tab Tab, site string) SwitchResult {
	out := SwitchResult{Value: value, Applied: false, Truth: "recorded_only"}
	who := siteName(site)
	cat := Catalog(site)
	var entry *Entry
	for i := range cat {
		if cat[i].Value == value {
			entry = &cat[i]
			break
		}
	}
	if entry == nil {
		out.Why = fmt.Sprintf("no such model for %s: %q", who, value)
		return out
	}
	if tab == nil {
		out.Why = fmt.Sprintf("no %s tab is attached to this session", who)
		return out
	}

	before := Page(tab, site)
	if label, ok := before["label"].(string); ok {
		out.Page = label
	}
	if okFlag, _ := before["ok"].(bool); !okFlag {
		if why, ok := before["why"].(string); ok && why != "" {
			out.Why = why
		} else {
			out.Why = "the page has no model picker"
		}
		return out
	}
	if matched, _ := before["matched"].(string); matched == value {
		out.Applied, out.Truth, out.Why = true, "page", "the page already shows it"
		return out
	}
	if site == "chatgpt" && value == DefaultModel {
		shown := out.Page
		if shown == "" {
			shown = "its own model"
		}
		out.Why = "the page has no Auto entry; it shows " + shown
		return out
	}
	if strings.Contains(strings.ToLower(entry.Description), "locked") {
		out.Why = fmt.Sprintf("the page offers %s only locked on this plan", entry.Name)
		return out
	}
	bx, by := coord(before, "x"), coord(before, "y")
	if bx == 0 || by == 0 {
		out.Why = "the page's model picker is not on screen"
		return out
	}

	items := func() ([]map[string]any, error) {
		script := Menus[site]
		if script == "" {
			script = Menu
		}
		raw, err := jsString(tab, script)
		if err != nil {
			return nil, err
		}
		var doc struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal([]byte(rawOrEmpty(raw)), &doc); err != nil {
			return nil, err
		}
		return doc.Items, nil
	}
	hit := func(list []map[string]any) map[string]any {
		for _, it := range list {
			text, _ := it["text"].(string)
			if matched, ok := Match(text, site); ok && matched == value &&
				coord(it, "x") != 0 && coord(it, "y") != 0 {
				return it
			}
		}
		return nil
	}

	if err := func() error {
		if err := click(tab, bx, by); err != nil {
			return err
		}
		SwitchSleep(600 * time.Millisecond)
		list, err := items()
		if err != nil {
			return err
		}
		found := hit(list)
		if found == nil && (site == "chatgpt" || site == "claude") {
			raw, err := jsString(tab, SubmenuExpand)
			if err != nil {
				return err
			}
			var expanded struct {
				OK bool `json:"ok"`
			}
			if err := json.Unmarshal([]byte(rawOrEmpty(raw)), &expanded); err != nil {
				return err
			}
			if expanded.OK {
				SwitchSleep(700 * time.Millisecond)
				list2, err := items()
				if err != nil {
					return err
				}
				found = hit(list2)
			}
		}
		if found == nil {
			dismiss(tab)
			out.Why = fmt.Sprintf("the page does not offer %s", entry.Name)
			return errNotOffered
		}
		if text, _ := found["text"].(string); Locked(text) {
			dismiss(tab)
			out.Why = fmt.Sprintf("the page offers %s only locked on this plan", entry.Name)
			return errNotOffered
		}
		if err := click(tab, coord(found, "x"), coord(found, "y")); err != nil {
			return err
		}
		SwitchSleep(800 * time.Millisecond)
		after := Page(tab, site)
		if okFlag, _ := after["ok"].(bool); !okFlag {
			label, _ := after["label"].(string)
			out.Page = label
			if why, ok := after["why"].(string); ok && why != "" {
				out.Why = why
			} else {
				out.Why = "the page has no model picker"
			}
			return nil
		}
		if label, ok := after["label"].(string); ok && label != "" {
			out.Page = label
		}
		if matched, _ := after["matched"].(string); matched == value {
			out.Applied, out.Truth, out.Why = true, "page", "the page took the choice"
		} else {
			shown := out.Page
			if shown == "" {
				shown = "another model"
			}
			out.Why = "the page did not take the choice; it still shows " + shown
		}
		return nil
	}(); err != nil && err != errNotOffered {
		out.Why = fmt.Sprintf("the page could not be driven: %v", err)
		dismiss(tab)
	}
	return out
}

var errNotOffered = fmt.Errorf("not offered")
