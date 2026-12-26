// Package sites holds every site-shaped fact about a web chat, and nothing else.
//
// Port of dia-agent/sites.py: when a site changes its markup, fix it in this
// package only. A missing control is an empty string and has a real code path
// in the caller: no record means page text after the hard settle, no stop
// means cancel returns at once. Gemini has no record script by design.
package sites

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/jayptl-me/handcium-harness/internal/envcompat"
)

// Site is one web chat product, as data. Normalise is the only behaviour a
// site may own: it turns that product's record words into the two facts the
// turn algorithm needs: done, and completion (stated vs unstated).
type Site struct {
	ID                string
	Home              string
	ConvPattern       string // regex with group 1 = conversation id; "" = none
	TitleStripPattern string
	LimitPatterns     []string
	Composer          string
	Sample            string
	Type              string
	Send              string
	Stop              string
	Clear             string
	Record            string
	RecordKind        string
	// Delete removes chat __CHAT__, but only if its first message begins with
	// __SENT__ and it was made after __AFTER__ (unix seconds). Anything else
	// is a person's chat. "" = this site has no way to.
	Delete           string
	StatesCompletion bool
	// nil means "use the turn algorithm's measured default".
	SettleS      *float64
	SampleS      *float64
	SettleHardS  *float64
	SendConfirmS *float64
	FreezeS      *float64
	BootS        *float64
	DoneFunc     func(record map[string]any) bool
}

func (s *Site) done(record map[string]any) bool {
	if s.DoneFunc == nil {
		return false
	}
	return s.DoneFunc(record)
}

// Normalise returns the record with done and completion added. A nil record
// is not an object and gets the refusal shape, exactly as Python.
func (s *Site) Normalise(record map[string]any) map[string]any {
	completion := "stated"
	if !s.StatesCompletion {
		completion = "unstated"
	}
	if record == nil {
		return map[string]any{
			"ok": false, "why": "the record was not an object",
			"done": false, "completion": completion,
		}
	}
	out := make(map[string]any, len(record)+2)
	for k, v := range record {
		out[k] = v
	}
	ok, _ := record["ok"].(bool)
	out["done"] = ok && s.done(record)
	out["completion"] = completion
	return out
}

var hostRe = regexp.MustCompile(`^https?://([^/]+)`)

// Host is the host a person would recognise, for a sentence naming the page.
func (s *Site) Host() string {
	if m := hostRe.FindStringSubmatch(s.Home); m != nil {
		return m[1]
	}
	return s.Home
}

// ConversationIn is the conversation id in a URL, or "".
func (s *Site) ConversationIn(url string) string {
	if s.ConvPattern == "" {
		return ""
	}
	re, err := regexp.Compile(s.ConvPattern)
	if err != nil {
		return ""
	}
	if m := re.FindStringSubmatch(url); m != nil {
		return m[1]
	}
	return ""
}

// StripTitle removes the site's title suffix pattern, as the page samples do.
func (s *Site) StripTitle(title string) string {
	if s.TitleStripPattern == "" {
		return title
	}
	re, err := regexp.Compile(s.TitleStripPattern)
	if err != nil {
		return title
	}
	return strings.TrimSpace(re.ReplaceAllString(title, ""))
}

// Description is "id (host)".
func (s *Site) Description() string {
	return s.ID + " (" + s.Host() + ")"
}

// RecordCoherent: a record is declared with the kind that says how to read
// it, or not declared at all. A half-declared reader would silently fall
// back to reading the page.
func RecordCoherent(s *Site) bool {
	return (s.Record != "") == (s.RecordKind != "")
}

// Sites is every site this build knows, by id.
var Sites = map[string]*Site{
	"chatgpt": ChatGPT,
	"claude":  Claude,
	"mistral": Mistral,
	"gemini":  Gemini,
}

// Get returns the named site, chatgpt when nothing is named (argument first,
// then HANDCIUM_SITE, legacy DIA_SITE), and a clear error when unknown.
func Get(siteID string) (*Site, error) {
	name := strings.ToLower(strings.TrimSpace(siteID))
	if name == "" {
		name = strings.ToLower(strings.TrimSpace(envcompat.Get("SITE")))
	}
	if name == "" {
		name = "chatgpt"
	}
	s, ok := Sites[name]
	if !ok {
		names := make([]string, 0, len(Sites))
		for n := range Sites {
			names = append(names, n)
		}
		sort.Strings(names)
		return nil, fmt.Errorf("no such site: %q; this build knows %s", name, strings.Join(names, ", "))
	}
	return s, nil
}

// Enabled is the sites this install may drive: chatgpt always, plus any
// known names in HANDCIUM_SITES (legacy DIA_SITES). The picker's own source.
func Enabled() []*Site {
	names := []string{"chatgpt"}
	for _, n := range strings.Split(envcompat.Get("SITES"), ",") {
		n = strings.ToLower(strings.TrimSpace(n))
		if n != "" && n != "chatgpt" {
			if _, ok := Sites[n]; ok {
				names = append(names, n)
			}
		}
	}
	out := make([]*Site, 0, len(names))
	for _, n := range names {
		out = append(out, Sites[n])
	}
	return out
}

// anyLabel is a JS expression true when a visible button carries one of
// these labels (case-insensitive).
func anyLabel(names ...string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = fmt.Sprintf("%q", strings.ToLower(n))
	}
	return "[...document.querySelectorAll('button')].some(b => " +
		"b.getBoundingClientRect().width > 0 && [" + strings.Join(quoted, ", ") + "].includes(" +
		"(b.getAttribute('aria-label') || '').toLowerCase()))"
}

// submitReady is a JS expression for "the composer's own submit button is
// enabled", Mistral's only honest witness; it has no testid.
func submitReady() string {
	return "(() => { const c = __COMPOSER__; if (!c) return false;" +
		" const f = c.closest('form');" +
		" const bs = [...(f || document).querySelectorAll('button[type=\"submit\"]')];" +
		" return bs.some(b => !b.disabled && b.getBoundingClientRect().width > 0); })()"
}
