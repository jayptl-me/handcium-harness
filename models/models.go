// Package models knows which model answers a thread, per site.
//
// Port of dia-agent/models.py. Labels are the pages' own, read live
// 2026-12-09; free-tier names updated 2026-12-11 from the handcium-harness
// research report (official help/pricing pages, no sign-in). A model the
// account does not offer simply does not move the page, and Switch says so
// instead of claiming a move nobody saw.
package models

import (
	"strings"
	"unicode"
)

// DefaultModel is each site's fallback value for chatgpt (see DefaultModelFor
// for per-site defaults).
const DefaultModel = "auto"

// Entry is one catalog row: opaque value, the label the page shows, one
// honest line. Claude locked rows stay in the catalog labelled locked.
type Entry struct {
	Value       string
	Name        string
	Description string
}

// Catalogs per site, in page order. Order is behaviour: matching walks it.
var (
	ChatGPTCatalog = []Entry{
		{"auto", "Instant", "the page default; fast responses for everyday questions; free (GPT-5.6 Luna)"},
		{"think", "Think", "ask ChatGPT to think longer; free (GPT-5.6 Luna)"},
		{"gpt-6-2-astra", "GPT-6.2 Astra", "top menu; only if the page offers it"},
		{"gpt-6-2-sol", "GPT-6.2 Sol", "top menu; only if the page offers it"},
		{"gpt-6-2", "GPT-6.2", "top menu; only if the page offers it"},
		{"gpt-6-1-terra", "GPT-6.1 Terra", "top menu; only if the page offers it"},
		{"gpt-6-luna", "GPT-6 Luna", "top menu; only if the page offers it"},
		{"gpt-6-1-sol", "GPT-6.1 Sol", "in Older models; only if the page offers it"},
		{"gpt-6-astra", "GPT-6 Astra", "in Older models; only if the page offers it"},
		{"gpt-6-sol", "GPT-6 Sol", "in Older models; only if the page offers it"},
		{"gpt-6", "GPT-6", "in Older models; only if the page offers it"},
		{"gpt-5-6-sol", "GPT-5.6 Sol", "in Older models; only if the page offers it"},
		{"gpt-5-6", "GPT-5.6", "in Older models; only if the page offers it"},
		{"gpt-5-6-terra", "GPT-5.6 Terra", "in Older models; only if the page offers it"},
		{"gpt-5-6-luna", "GPT-5.6 Luna", "in Older models; only if the page offers it"},
	}
	ClaudeCatalog = []Entry{
		{"sonnet-5-5", "Sonnet 5.5", "most efficient"},
		{"haiku-5-5", "Haiku 5.5", "fastest for quick answers"},
		{"sonnet-5", "Sonnet 5", "in More models"},
		{"fable-5-2", "Fable 5.2", "locked unless Pro, Max, or Ultra"},
		{"opus-5-5", "Opus 5.5", "locked unless Pro"},
		{"fable-5-1", "Fable 5.1", "locked unless Pro, Max, or Ultra"},
		{"fable-5", "Fable 5", "locked unless Pro, Max, or Ultra"},
		{"opus-5", "Opus 5", "locked unless Pro"},
		{"opus-4-8", "Opus 4.8", "locked unless Pro"},
		{"opus-4-7", "Opus 4.7", "locked unless Pro"},
		{"opus-4-6", "Opus 4.6", "locked unless Pro"},
		{"opus-3", "Opus 3", "locked unless Pro"},
	}
	MistralCatalog = []Entry{
		{"fast", "Fast", "get answers fast (Work mode)"},
		{"think", "Think", "handle complex tasks (Work mode)"},
		{"mistral-large-4", "Mistral Large 4", "Work model; only if the page offers it; free status UNKNOWN"},
		{"glm-5-3", "GLM 5.3", "Work model; only if the page offers it; free status UNKNOWN"},
		{"glm-5-3-flash-preview", "GLM 5.3 Flash Preview", "Work model; only if the page offers it; free status UNKNOWN"},
	}
	GeminiCatalog = []Entry{
		{"auto", "Auto", "adapts to your needs"},
		{"hydrogen", "Hydrogen", "everyday help"},
		{"neon", "Neon", "deeper analysis; paid (Pro+)"},
		{"carbon", "Carbon", "code and complex work; paid (Ultra only)"},
	}
)

// Catalogs maps site id to its ordered catalog.
var Catalogs = map[string][]Entry{
	"chatgpt": ChatGPTCatalog,
	"claude":  ClaudeCatalog,
	"mistral": MistralCatalog,
	"gemini":  GeminiCatalog,
}

// staticCatalog returns a site's built-in catalog, falling back to
// chatgpt's.
func staticCatalog(site string) []Entry {
	if c, ok := Catalogs[site]; ok {
		return c
	}
	return ChatGPTCatalog
}

// Catalog returns a site's catalog with the dated refresh cache served
// over it. A missing,
// unreadable or empty cache leaves the built-in list exactly as it was.
func Catalog(site string) []Entry {
	static := staticCatalog(site)
	c, ok := servedCache().Sites[site]
	if !ok || len(c.Entries) == 0 {
		return static
	}
	return mergeCatalog(site, static, c)
}

var defaults = map[string]string{
	"chatgpt": "auto",
	"claude":  "sonnet-5-5",
	"mistral": "fast",
	"gemini":  "auto",
}

// DefaultModelFor is a site's default model value.
func DefaultModelFor(site string) string {
	if v, ok := defaults[site]; ok {
		return v
	}
	return DefaultModel
}

// SiteNames names each site the way a person would.
var SiteNames = map[string]string{
	"chatgpt": "ChatGPT", "claude": "Claude", "mistral": "Mistral", "gemini": "Gemini",
}

func siteName(site string) string {
	if n, ok := SiteNames[site]; ok {
		return n
	}
	return "ChatGPT"
}

// Normalize lowercases and keeps letters and digits only: "GPT-5.5",
// "gpt-5-5" and "GPT 5.5" are the same model to a person.
func Normalize(text string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(text) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

var effortWords = []string{"extrahigh", "veryhigh", "instant", "medium", "high", "low", "max"}

// stripEffort drops up to two trailing effort words, in fixed order.
func stripEffort(key string) string {
	for i := 0; i < 2; i++ {
		stripped := false
		for _, word := range effortWords {
			if strings.HasSuffix(key, word) && len(key) > len(word) {
				key = key[:len(key)-len(word)]
				stripped = true
				break
			}
		}
		if !stripped {
			break
		}
	}
	return key
}

// digitBounded reports whether a match ending at byte offset end inside the
// normalized key k stops at a digit boundary: the next character must not be
// a digit, so a longer version never reads as a shorter model ("Opus 5.6"
// is not "Opus 5", "GPT-6.3" is not "GPT-6").
func digitBounded(k string, end int) bool {
	return end >= len(k) || k[end] < '0' || k[end] > '9'
}

// boundedIndex returns the offset of the first occurrence of n in k that
// stops at a digit boundary, or -1 when every occurrence runs into a digit.
func boundedIndex(k, n string) int {
	for from := 0; from+len(n) <= len(k); {
		i := strings.Index(k[from:], n)
		if i < 0 {
			return -1
		}
		i += from
		if digitBounded(k, i+len(n)) {
			return i
		}
		from = i + 1
	}
	return -1
}

// Match returns the catalog value a page label names, in fixed order:
// exact name or value, effort-stripped exact (trigger labels carry the
// effort), longest-name prefix (menu rows trail descriptions), then
// longest-name containment (Gemini rows put the description first). Prefix
// and containment stop at a digit boundary, so a longer version never reads
// as a shorter model. An unoffered name matches nothing.
func Match(label, site string) (string, bool) {
	key := Normalize(label)
	if key == "" {
		return "", false
	}
	cat := Catalog(site)
	for _, e := range cat {
		if key == Normalize(e.Name) || key == Normalize(e.Value) {
			return e.Value, true
		}
	}
	bare := stripEffort(key)
	// ChatGPT's trigger shorthand drops the family prefix ("6.2 High").
	keys := []string{key, bare}
	if site == "chatgpt" {
		keys = append(keys, "gpt"+key, "gpt"+bare)
	}
	for _, k := range keys {
		if k == key {
			continue
		}
		for _, e := range cat {
			if k == Normalize(e.Name) || k == Normalize(e.Value) {
				return e.Value, true
			}
		}
	}
	bestValue, bestLen := "", -1
	for _, e := range cat {
		n := Normalize(e.Name)
		for _, k := range keys {
			if strings.HasPrefix(k, n) && digitBounded(k, len(n)) && len(n) > bestLen {
				bestValue, bestLen = e.Value, len(n)
			}
		}
	}
	if bestLen >= 0 {
		return bestValue, true
	}
	for _, e := range cat {
		n := Normalize(e.Name)
		for _, k := range keys {
			if boundedIndex(k, n) >= 0 && len(n) > bestLen {
				bestValue, bestLen = e.Value, len(n)
			}
		}
	}
	if bestLen >= 0 {
		return bestValue, true
	}
	return "", false
}

// Locked reports whether a menu row the account cannot pick: Claude's
// locked rows say Upgrade.
func Locked(text string) bool {
	t := strings.ToLower(text)
	return strings.Contains(t, "upgrade") || strings.Contains(t, "locked")
}
