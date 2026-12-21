package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jayptl-me/handcium-harness/internal/envcompat"
	"github.com/jayptl-me/handcium-harness/internal/sysutil"
)

// State is state.json: which tab belongs to which T3 session (T3 spawns a
// fresh agent process per turn, so the tab id must outlive the process),
// plus the hands working directory the tunnel server reads. Port of
// agent.py's state block, including the .bak copy on every save: on 2 Dec
// a probe overwrote the live file with its own fixture and the sessions
// were gone; one copy costs 122 bytes and makes that recoverable.

func (s *Server) statePath() string {
	if s.StatePath != "" {
		return s.StatePath
	}
	if p := os.Getenv("HANDCIUM_STATE_PATH"); p != "" {
		return p
	}
	return "state.json"
}

func (s *Server) loadState() map[string]any {
	data, err := os.ReadFile(s.statePath())
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	if json.Unmarshal(data, &m) != nil || m == nil {
		return map[string]any{}
	}
	return m
}

func (s *Server) saveState(state map[string]any) {
	path := s.statePath()
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o700)
	}
	if existing, err := os.ReadFile(path); err == nil {
		_ = sysutil.WriteFileAtomic(path+".bak", existing, 0o600)
	}
	data, err := json.MarshalIndent(state, "", " ")
	if err != nil {
		s.logf("could not write state.json: %v", err)
		return
	}
	if err := sysutil.WriteFileAtomic(path, data, 0o600); err != nil {
		s.logf("could not write state.json: %v", err)
	}
}

var stateMu sync.Mutex

// mutateState loads, applies change, and saves inside one lock — thread
// (mutex) and process (flock). Two writers that both load before either
// saves silently drop one another's entry; every read-modify-write of
// state.json goes through here or stateUpdate.
func (s *Server) mutateState(change func(state map[string]any)) map[string]any {
	stateMu.Lock()
	defer stateMu.Unlock()
	return s.mutateStateLocked(change)
}

func (s *Server) mutateStateLocked(change func(state map[string]any)) map[string]any {
	if dir := filepath.Dir(s.statePath()); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o700)
	}
	if f, err := os.OpenFile(s.statePath()+".lock", os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		lockFile(f)
		defer func() {
			unlockFile(f)
			f.Close()
		}()
	}
	state := s.loadState()
	change(state)
	s.saveState(state)
	return state
}

// stateUpdate changes one session's entry under the lock and returns it.
func (s *Server) stateUpdate(sessionID string, fields map[string]any, clear []string) map[string]any {
	var entry map[string]any
	s.mutateState(func(state map[string]any) {
		sessions := sessionsOf(state)
		e, _ := sessions[sessionID].(map[string]any)
		if e == nil {
			e = map[string]any{}
		}
		for k, v := range fields {
			e[k] = v
		}
		for _, k := range clear {
			delete(e, k)
		}
		sessions[sessionID] = e
		state["sessions"] = sessions
		entry = e
	})
	out := map[string]any{}
	for k, v := range entry {
		out[k] = v
	}
	return out
}

func sessionsOf(state map[string]any) map[string]any {
	if m, ok := state["sessions"].(map[string]any); ok && m != nil {
		return m
	}
	return map[string]any{}
}

func entryOf(state map[string]any, sessionID string) map[string]any {
	if e, ok := sessionsOf(state)[sessionID].(map[string]any); ok {
		return e
	}
	return nil
}

func strField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func intField(m map[string]any, key string) (int, bool) {
	if m == nil {
		return 0, false
	}
	switch v := m[key].(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	}
	return 0, false
}

func floatField(m map[string]any, key string) float64 {
	if m == nil {
		return 0
	}
	if v, ok := m[key].(float64); ok {
		return v
	}
	return 0
}

func nowUnix() float64 { return float64(time.Now().UnixMicro()) / 1e6 }

// ---- modes, efforts, models -------------------------------------------------

const (
	ProtocolVersion = 2
	AgentName       = "handcium"
	AgentTitle      = "HANDCIUM"
	AgentVersion    = "0.0.3"
	TurnLimitS      = 900.0
)

var modeOrder = []string{"build", "read"}
var modes = map[string][2]string{
	"build": {"Build", "read, write and run — each write or command still asks"},
	"read":  {"Read only", "read and search only; a write or a command is refused without asking"},
}

const defaultMode = "build"

var effortOrder = []string{"quick", "standard", "thorough"}
var efforts = map[string][2]string{
	"quick":    {"Quick", "waits 20 s for an answer to stop changing before handing back what the page has; it does not change the model"},
	"standard": {"Standard", "waits 45 s, the timing measured on the live page; it does not change the model"},
	"thorough": {"Thorough", "waits 120 s for a slow model, then hands back what the page has; it does not change the model"},
}

const defaultEffort = "standard"

// EffortPatience is the one timing each level overrides. Effort only
// changes wait patience; it never changes the model.
var EffortPatience = map[string]map[string]float64{
	"quick":    {"settle_hard_s": 20.0},
	"standard": {},
	"thorough": {"settle_hard_s": 120.0},
}

// PatienceFor is the timings a level overrides; empty means the site's own
// measured value stands.
func PatienceFor(effort string) map[string]float64 {
	out := map[string]float64{}
	for k, v := range EffortPatience[effort] {
		out[k] = v
	}
	return out
}

// Model is one catalog entry (frozen models.Model shape).
type Model struct {
	Slug        string
	Label       string
	Description string
}

// SwitchResult is the honest page-switch outcome (frozen models shape):
// Applied is true only when the page's own label changed to the request.
type SwitchResult struct {
	Applied bool
	Truth   string
	Reason  string
	Label   string
}

var siteDisplayNames = map[string]string{
	"chatgpt": "ChatGPT", "claude": "Claude", "mistral": "Mistral", "gemini": "Gemini",
}

func siteDisplayName(site string) string {
	if n, ok := siteDisplayNames[site]; ok {
		return n
	}
	if site == "" {
		return "ChatGPT"
	}
	return strings.ToUpper(site[:1]) + site[1:]
}

func (s *Server) catalogFor(site string) []Model {
	if s.Catalog != nil {
		return s.Catalog(site)
	}
	return []Model{}
}

func (s *Server) defaultModelFor(site string) string {
	if s.DefaultModel != nil {
		return s.DefaultModel(site)
	}
	cat := s.catalogFor(site)
	for _, m := range cat {
		if m.Slug == "auto" {
			return "auto"
		}
	}
	if len(cat) > 0 {
		return cat[0].Slug
	}
	return "auto"
}

func (s *Server) modelKnown(site, slug string) bool {
	for _, m := range s.catalogFor(site) {
		if m.Slug == slug {
			return true
		}
	}
	return false
}

func (s *Server) sessionValue(entry map[string]any, site string) string {
	v := strField(entry, "model")
	if v == "" {
		v = s.defaultModelFor(site)
	}
	if !s.modelKnown(site, v) {
		return s.defaultModelFor(site)
	}
	return v
}

// currentModel is the session's chosen slug if set, else the stored
// entry's, else the site default.
func (s *Server) currentModel(sess *Session, site string) string {
	if sess != nil {
		s.mu.Lock()
		model := sess.Model
		s.mu.Unlock()
		if model != "" {
			return model
		}
	}
	var entry map[string]any
	if sess != nil {
		entry = entryOf(s.loadState(), sess.ID)
	}
	return s.sessionValue(entry, site)
}

// siteOrder is the picker order across sites: ChatGPT first (the
// default probe site), then the rest.
var siteOrder = []string{"chatgpt", "claude", "gemini", "mistral"}

// unionForm is one picker's model value: chatgpt keeps its bare slug
// (stored selections predate prefixes), other sites are prefixed so
// slugs never collide in the one T3 picker list.
func unionForm(site, slug string) string {
	if site == "chatgpt" || site == "" {
		return slug
	}
	return site + ":" + slug
}

// parseUnionValue splits a picker value into site and slug. Bare
// legacy values report ok=false and keep the session's own site.
func parseUnionValue(value string) (string, string, bool) {
	i := strings.Index(value, ":")
	if i <= 0 || i == len(value)-1 {
		return "", value, false
	}
	site, slug := value[:i], value[i+1:]
	if _, known := siteDisplayNames[site]; !known {
		return "", value, false
	}
	return site, slug, true
}

// pickerName is how a catalog row reads in the combined picker:
// site-prefixed off ChatGPT; ChatGPT's page default reads Instant,
// the name the page itself shows on every plan.
func pickerName(site string, m Model) string {
	if site == "chatgpt" {
		if m.Slug == "auto" {
			return "Instant"
		}
		return m.Label
	}
	if strings.HasPrefix(m.Label, siteDisplayName(site)+" ") {
		return m.Label
	}
	return siteDisplayName(site) + " " + m.Label
}

// findSiteForSlug finds the one site whose catalog holds a bare slug.
// Ambiguous slugs (auto lives on chatgpt and gemini) match nothing:
// a bare auto keeps the session's own site.
func (s *Server) findSiteForSlug(slug string) (string, bool) {
	found := ""
	for _, site := range siteOrder {
		if s.modelKnown(site, slug) {
			if found != "" {
				return "", false
			}
			found = site
		}
	}
	return found, found != ""
}

// unionValues lists every picker value across sites, in picker order.
func (s *Server) unionValues() []string {
	out := []string{}
	for _, site := range siteOrder {
		for _, m := range s.catalogFor(site) {
			out = append(out, unionForm(site, m.Slug))
		}
	}
	return out
}

// ConfigOptions is the full option set — mode, model, effort — served on
// session/new and in every config_option_update. The model description
// says plainly when a choice is recorded-only (the page was not changed).
func (s *Server) ConfigOptions(mode, model, truth, effort, site string) []map[string]any {
	if _, ok := modes[mode]; !ok {
		mode = defaultMode
	}
	if _, ok := efforts[effort]; !ok {
		effort = defaultEffort
	}
	modeOpts := []any{}
	for _, v := range modeOrder {
		modeOpts = append(modeOpts, map[string]any{"value": v, "name": modes[v][0], "description": modes[v][1]})
	}
	// The picker lists every site's models in one list: T3 probes with
	// a site-less session, so serving only the probe site's catalog
	// would hide Claude, Gemini and Mistral models entirely. A
	// site-prefixed current value wins over the session site.
	if pSite, pSlug, ok := parseUnionValue(model); ok {
		site, model = pSite, pSlug
	}
	value := model
	if !s.modelKnown(site, value) {
		value = s.defaultModelFor(site)
	}
	description := "Which model answers this thread, on ChatGPT, Claude, Gemini or Mistral. The site's page confirms it."
	if truth == "recorded_only" {
		description = "Which model answers this thread. This one is recorded here; the page was not changed, so the page still decides."
	}
	modelOpts := []any{}
	for _, pickerSite := range siteOrder {
		for _, m := range s.catalogFor(pickerSite) {
			modelOpts = append(modelOpts, map[string]any{"value": unionForm(pickerSite, m.Slug), "name": pickerName(pickerSite, m), "description": m.Description})
		}
	}
	effortOpts := []any{}
	for _, v := range effortOrder {
		effortOpts = append(effortOpts, map[string]any{"value": v, "name": efforts[v][0], "description": efforts[v][1]})
	}
	return []map[string]any{
		{"configId": "mode", "name": "Mode", "category": "mode", "type": "select",
			"currentValue": mode, "options": modeOpts},
		{"configId": "model", "name": "Model", "description": description, "category": "model",
			"type": "select", "currentValue": unionForm(site, value), "options": modelOpts},
		{"configId": "effort", "name": "Effort",
			"description": "How long this lane waits for a slow page before it hands back what the page has. It does not change the model.",
			"category":    "thought_level", "type": "select",
			"currentValue": effort, "options": effortOpts},
	}
}

func (s *Server) sessionMode(sessionID string) string {
	s.mu.Lock()
	v := ""
	if sess := s.sessions[sessionID]; sess != nil {
		v = sess.Mode
	}
	s.mu.Unlock()
	if v == "" {
		v = strField(entryOf(s.loadState(), sessionID), "mode")
	}
	if _, ok := modes[v]; !ok {
		return defaultMode
	}
	return v
}

func (s *Server) effortValue(sessionID string, entry map[string]any) string {
	s.mu.Lock()
	v := ""
	if sess := s.sessions[sessionID]; sess != nil {
		v = sess.Effort
	}
	s.mu.Unlock()
	if v == "" {
		v = strField(entry, "effort")
	}
	if _, ok := efforts[v]; !ok {
		return defaultEffort
	}
	return v
}

// SessionSite is the site this session drives: its stored site, else the
// HANDCIUM_SITE env default (legacy DIA_SITE), else chatgpt.
func (s *Server) SessionSite(sessionID string, entry map[string]any) string {
	candidate := strField(entry, "site")
	if candidate == "" {
		s.mu.Lock()
		if sess := s.sessions[sessionID]; sess != nil {
			candidate = sess.Site
		}
		s.mu.Unlock()
	}
	if candidate == "" {
		candidate = strings.TrimSpace(envcompat.Get("SITE"))
	}
	candidate = strings.ToLower(strings.TrimSpace(candidate))
	if candidate == "" {
		return "chatgpt"
	}
	if s.SiteExists != nil {
		if s.SiteExists(candidate) {
			return candidate
		}
		return "chatgpt"
	}
	if _, ok := siteDisplayNames[candidate]; ok {
		return candidate
	}
	return "chatgpt"
}

func (s *Server) modeRefusal(sessionID string) string {
	if s.sessionMode(sessionID) != "read" {
		return ""
	}
	return "this session is in Read only mode, so nothing was written and nothing was run. the user can switch the session's Mode to Build in T3 if this is what he wants."
}

// goalNote is the standing-goal line repeated on every (non-slash) turn.
func goalNote(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	return "Standing goal for this thread (keep it in view for this reply; do not restate it unless it helps): " + text + "\n\n"
}

func (s *Server) setGoal(sessionID, text string) {
	s.mutateState(func(state map[string]any) {
		sessions := sessionsOf(state)
		e, _ := sessions[sessionID].(map[string]any)
		if e == nil {
			e = map[string]any{}
		}
		if strings.TrimSpace(text) != "" {
			e["goal"] = strings.TrimSpace(text)
			e["goalSetAt"] = nowUnix()
		} else {
			delete(e, "goal")
			delete(e, "goalSetAt")
		}
		sessions[sessionID] = e
		state["sessions"] = sessions
	})
}

func (s *Server) goalText(sessionID string) string {
	return strField(entryOf(s.loadState(), sessionID), "goal")
}
