package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/jayptl-me/handcium-harness/internal/sysutil"
	"github.com/jayptl-me/handcium-harness/sites"
)

// PacingLogPath (pacing.jsonl, one line per request) and PacingStatePath
// (pacing.json: cooldowns). Set before use in tests.
var (
	PacingLogPath   string
	PacingStatePath string
)

// Past these, a turn still runs but the answer carries a plain warning.
const (
	WarnHour = 40
	WarnDay  = 200
)

// DefaultSite keeps the original top-level keys in pacing.json, so a file
// written by the one-site build still reads.
const DefaultSite = "chatgpt"

// DefaultLimitPatterns is ChatGPT's wording, kept as the default.
var DefaultLimitPatterns = []string{
	`you've reached .{0,40}limit`,
	`you have reached .{0,40}limit`,
	`usage limit`,
	`rate limit`,
	`too many requests`,
	`try again (in|at) `,
	`limit (will )?reset`,
}

var (
	inHoursRe   = regexp.MustCompile(`(?i)try again in (\d+)\s*hour`)
	inMinutesRe = regexp.MustCompile(`(?i)try again in (\d+)\s*min`)
)

// DefaultCooldownS is the flat wait when the page names no duration.
const DefaultCooldownS = 3600.0

// PatternsFor is a site's limit wording, or the ChatGPT default.
func PatternsFor(site string) []string {
	if site == "" || site == DefaultSite {
		return DefaultLimitPatterns
	}
	s, err := sites.Get(site)
	if err != nil || len(s.LimitPatterns) == 0 {
		return DefaultLimitPatterns
	}
	return s.LimitPatterns
}

// slot is one site's corner of the state. One pot per site: a cooldown is
// the account's answer about its quota, never a shared one.
func slot(state map[string]any, site string) map[string]any {
	if site == "" || site == DefaultSite {
		return state
	}
	sitesMap, _ := state["sites"].(map[string]any)
	if sitesMap == nil {
		sitesMap = map[string]any{}
		state["sites"] = sitesMap
	}
	siteSlot, _ := sitesMap[site].(map[string]any)
	if siteSlot == nil {
		siteSlot = map[string]any{}
		sitesMap[site] = siteSlot
	}
	return siteSlot
}

func loadPacingState() map[string]any {
	data, err := os.ReadFile(PacingStatePath)
	if err != nil {
		return map[string]any{}
	}
	var state map[string]any
	if err := json.Unmarshal(data, &state); err != nil || state == nil {
		return map[string]any{}
	}
	return state
}

func savePacingState(state map[string]any) {
	data, err := json.MarshalIndent(state, "", " ")
	if err != nil {
		return
	}
	writeJSONAtomic(PacingStatePath, data)
}

// recent counts requests in the last seconds, from the append-only log. A
// line with no site is the default site's, as every legacy line looks.
func recent(seconds float64, site string) int {
	cutoff := float64(nowFunc().UnixNano())/1e9 - seconds
	count := 0
	data, err := os.ReadFile(PacingLogPath)
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		at, _ := entry["at"].(float64)
		if at < cutoff {
			continue
		}
		if site != "" {
			entrySite, _ := entry["site"].(string)
			if entrySite == "" {
				entrySite = DefaultSite
			}
			if entrySite != site {
				continue
			}
		}
		count++
	}
	return count
}

// Record notes one request and says where that leaves us.
func Record(kind, site string) map[string]any {
	entry := map[string]any{"at": float64(nowFunc().UnixNano()) / 1e9, "kind": kind}
	if site != "" {
		entry["site"] = site
	}
	if data, err := json.Marshal(entry); err == nil {
		_ = os.MkdirAll(filepath.Dir(PacingLogPath), 0o700)
		if fh, err := os.OpenFile(PacingLogPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			_, _ = fh.Write(append(data, '\n'))
			_ = fh.Close()
		}
	}
	return Counts(site)
}

// Counts reports this hour's and today's requests and any warning.
func Counts(site string) map[string]any {
	hour := recent(3600, site)
	day := recent(86400, site)
	var warn any
	if hour >= WarnHour {
		warn = strconv.Itoa(hour) + " requests this hour"
	} else if day >= WarnDay {
		warn = strconv.Itoa(day) + " requests today"
	}
	var siteValue any
	if site != "" {
		siteValue = site
	}
	return map[string]any{"hour": hour, "day": day, "site": siteValue, "warn": warn}
}

// CooldownUntil is when the site's cooldown ends (0 when none).
func CooldownUntil(site string) float64 {
	v, _ := slot(loadPacingState(), site)["cooldownUntil"].(float64)
	return v
}

// NoteLimit starts a cooldown if the page just said it is throttling, and
// returns when it ends. The second result is false when no limit matched.
func NoteLimit(text, site string) (float64, bool) {
	low := strings.ToLower(text)
	matched := false
	for _, pattern := range PatternsFor(site) {
		re, err := regexp.Compile(pattern)
		if err == nil && re.MatchString(low) {
			matched = true
			break
		}
	}
	if !matched {
		return 0, false
	}
	wait := DefaultCooldownS
	if m := inHoursRe.FindStringSubmatch(low); m != nil {
		wait = float64(atoiSafe(m[1])) * 3600.0
	} else if m := inMinutesRe.FindStringSubmatch(low); m != nil {
		wait = float64(atoiSafe(m[1])) * 60.0
	}
	now := float64(nowFunc().UnixNano()) / 1e9
	until := now + wait
	state := loadPacingState()
	s := slot(state, site)
	s["cooldownUntil"] = until
	s["lastLimit"] = sysutil.TruncateRunes(text, 400)
	s["lastLimitAt"] = now
	savePacingState(state)
	return until, true
}

// Blocked is the sentence refusing a turn, or "" when clear to send.
func Blocked(site string) string {
	until := CooldownUntil(site)
	now := float64(nowFunc().UnixNano()) / 1e9
	if until <= now {
		return ""
	}
	left := int((until-now)/60) + 1
	who := "the account"
	if site != "" && site != DefaultSite {
		who = "the " + site + " account"
	}
	return who + " said it is being throttled, so nothing was sent. " +
		"Cooling down for another " + strconv.Itoa(left) + " minute(s)."
}

func atoiSafe(s string) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			break
		}
		n = n*10 + int(r-'0')
	}
	return n
}
