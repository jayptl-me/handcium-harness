// Package agent is the ACP agent: the T3-facing HANDCIUM server.
//
// Port of dia-agent/agent.py. ACP v1/v2 over stdio: newline-delimited
// JSON-RPC 2.0, stdout carrying protocol only, every log line on stderr.
// Hand-written like the Python: initialize, authenticate (no-op),
// session/new (model catalogs per site + effort), session/load NOT
// advertised (answered method-not-found), session/prompt (one loop turn,
// streaming session/update, ending with a stopReason), session/cancel.
// Site resolution: the session's stored site, else DIA_SITE, else chatgpt.
package agent

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jayptl-me/handcium-harness/internal/sysutil"
	"github.com/jayptl-me/handcium-harness/loop"
	"github.com/jayptl-me/handcium-harness/sites"
	"github.com/jayptl-me/handcium-harness/turn"
)

// Session is one T3 thread's in-process state.
type Session struct {
	ID         string
	CWD        string
	MCPServers []any
	Mode       string
	Model      string
	ModelTruth string
	Effort     string
	Site       string
}

// PoolIface is a client connector pool (core mcpclient): its tools join
// the brain's set for one turn, then it closes.
type PoolIface interface {
	Tools() []loop.ExtraTool
	Call(name string, args map[string]any) (string, error)
	Broken() map[string]string
	Close()
}

// Server is one ACP connection's state. The func fields are the seams the
// sibling packages fill (models catalog/switch, tabdriver driver, core
// native router/pool/commands/pacing/stuck); nil keeps honest defaults.
type Server struct {
	Out       io.Writer
	StatePath string
	Driver    turn.Driver

	// T3 can multiplex sessions or resume one in a fresh process. Bind the
	// browser driver to that session, not to the process or the current tab.
	DriverForOwner func(owner string) turn.Driver

	Catalog      func(site string) []Model
	DefaultModel func(site string) string
	// SwitchModel moves the page's own picker. It receives the turn.Tab
	// (nil when no tab is attached) because the picker needs real CDP mouse
	// input, which an eval-only closure cannot give. Adapter: handcium/models
	// Switch wrapped over a models.Tab view of the same tab.
	SwitchModel func(ctx context.Context, site, slug string, tab turn.Tab) SwitchResult
	// SiteExists reports a known site id; nil falls back to sites.Sites.
	SiteExists func(name string) bool
	// ResolveSite maps a site id to its descriptor; nil uses sites.Get.
	ResolveSite func(name string) (*sites.Site, bool)
	// OpenConv overrides conversation_for (tests). Returns (conv, lostTab, err).
	OpenConv func(ctx context.Context, sessionID, siteID string, patience map[string]float64) (*turn.Conversation, bool, error)
	// LoopRun overrides loop.Run (tests).
	LoopRun func(ctx context.Context, conv loop.Conv, task string, opts loop.Options) (loop.Result, error)
	// NewRouter builds the native (client fs/terminal) router or nil.
	NewRouter func(sessionID, workdir string, caps map[string]any,
		request func(method string, params map[string]any, limitS float64) (any, bool)) loop.Router
	// NewPool builds a connector pool for one turn's servers, or nil.
	NewPool func(servers []any) PoolIface
	// EnsureBridge starts the bridge if nothing serves it; nil is a no-op.
	EnsureBridge func()
	// AttachTab attaches one known tab for a model switch; never opens.
	AttachTab func(ctx context.Context, tabID int) (turn.Tab, bool)
	// CloseTabByID closes one tab by id (session/close).
	CloseTabByID func(ctx context.Context, tabID int) error
	// BridgeStatus is status_line's bridge phrase; nil means down.
	BridgeStatus func() string
	// PacingWarn is the turn-end pacing warning, or "".
	PacingWarn func() string
	// StuckNote is the recovery-row suffix for a failure card, or "".
	StuckNote func(sessionID string) string
	// Commands handles slash commands; nil uses the built-in port.
	Commands CmdsIface
	// Now stamps session_info_update; nil is time.Now.
	Now func() time.Time

	mu       sync.Mutex
	wmu      sync.Mutex
	sessions map[string]*Session
	cancels  map[string]context.CancelFunc
	active   map[string]*turn.Conversation
	pending  map[string]*pendingBox
	caps     map[string]any
	protocol int
	ctx      context.Context
}

type pendingBox struct {
	ch chan pendingAnswer
}

type pendingAnswer struct {
	result any
	errMsg string
}

// NewServer makes a Server writing protocol to out.
func NewServer(out io.Writer) *Server {
	return &Server{
		Out: out, sessions: map[string]*Session{}, cancels: map[string]context.CancelFunc{},
		active: map[string]*turn.Conversation{}, pending: map[string]*pendingBox{},
		caps: map[string]any{}, protocol: ProtocolVersion,
	}
}

func (s *Server) logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[%s] %s\n", AgentName, fmt.Sprintf(format, args...))
}

func (s *Server) baseCtx() context.Context {
	s.mu.Lock()
	ctx := s.ctx
	s.mu.Unlock()
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

// ---- connection ---------------------------------------------------------------

func (s *Server) send(payload map[string]any) {
	data, err := json.Marshal(payload)
	if err != nil {
		s.logf("could not marshal %v: %v", payload, err)
		return
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_, _ = s.Out.Write(append(data, '\n'))
}

func (s *Server) result(rid json.RawMessage, value any) {
	s.send(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(rid), "result": value})
}

func (s *Server) errorResp(rid json.RawMessage, code int, message string) {
	s.send(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(rid),
		"error": map[string]any{"code": code, "message": message}})
}

func (s *Server) notify(method string, params map[string]any) {
	s.send(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (s *Server) update(sessionID string, update map[string]any) {
	s.notify("session/update", map[string]any{"sessionId": sessionID, "update": update})
}

// think sends text that is not the answer: the page while it still writes.
func (s *Server) think(sessionID, text, messageID string) {
	s.update(sessionID, map[string]any{
		"sessionUpdate": "agent_thought_chunk", "messageId": messageID,
		"content": map[string]any{"type": "text", "text": text},
	})
}

func (s *Server) say(sessionID, text, messageID string) {
	s.update(sessionID, map[string]any{
		"sessionUpdate": "agent_message_chunk", "messageId": messageID,
		"content": map[string]any{"type": "text", "text": text},
	})
}

// Request asks the client something and waits (goroutine-safe via the main
// read loop's pending delivery). No answer in limitS is a no.
func (s *Server) Request(method string, params map[string]any, limitS float64) (any, bool) {
	rid := sysutil.RandID("req_", 5)
	box := &pendingBox{ch: make(chan pendingAnswer, 1)}
	s.mu.Lock()
	s.pending[rid] = box
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pending, rid)
		s.mu.Unlock()
	}()
	s.send(map[string]any{"jsonrpc": "2.0", "id": rid, "method": method, "params": params})
	timer := time.NewTimer(time.Duration(limitS * float64(time.Second)))
	defer timer.Stop()
	select {
	case ans := <-box.ch:
		if ans.errMsg != "" {
			s.logf("client error for %s: %s", rid, ans.errMsg)
		}
		return ans.result, true
	case <-timer.C:
		s.logf("no answer to %s in %.0fs", method, limitS)
		return nil, false
	case <-s.baseCtx().Done():
		return nil, false
	}
}

// driverFor scopes commands within one trusted browser, not an authentication
// boundary. A legacy tab without a nonce must not acquire a guessed owner.
func (s *Server) driverFor(sessionID string, entry map[string]any) turn.Driver {
	if s.DriverForOwner == nil {
		return s.Driver
	}
	nonce := strField(entry, "tabNonce")
	if sessionID == "" || len(nonce) != 32 {
		return nil
	}
	if _, err := hex.DecodeString(nonce); err != nil {
		return nil
	}
	sum := sha256.Sum256([]byte(nonce + ":" + sessionID))
	return s.DriverForOwner("acp-" + hex.EncodeToString(sum[:16]))
}

// ---- serve --------------------------------------------------------------------

// Serve reads newline JSON-RPC until EOF or ctx ends.
func (s *Server) Serve(ctx context.Context, in io.Reader) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	s.ctx = ctx
	s.mu.Unlock()
	s.logf("started, protocol %d", ProtocolVersion)
	reader := bufio.NewReader(in)
	for {
		if ctx.Err() != nil {
			break
		}
		line, err := reader.ReadString('\n')
		if ctx.Err() != nil {
			break
		}
		if line != "" {
			s.HandleLine(line)
		}
		if err != nil {
			if err != io.EOF {
				s.logf("stdin read: %v", err)
			}
			break
		}
	}
	s.logf("stdin closed, exiting")
	return nil
}

// HandleLine processes one inbound JSON-RPC line. session/prompt runs on
// its own goroutine, as in Python.
func (s *Server) HandleLine(line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		s.logf("bad JSON on stdin: %v", err)
		return
	}
	params := map[string]any{}
	if len(msg.Params) > 0 {
		_ = json.Unmarshal(msg.Params, &params)
	}
	rid := msg.ID
	switch msg.Method {
	case "initialize":
		s.handleInitialize(rid, params)
	case "authenticate":
		s.result(rid, map[string]any{})
	case "session/new", "session/start":
		s.newSession(rid, params)
	case "session/resume":
		s.resumeSession(rid, params)
	case "session/set_config_option":
		s.setConfigOption(rid, params)
	case "session/close":
		s.closeSession(rid, params)
	case "session/prompt":
		go s.prompt(rid, params)
	case "session/cancel":
		s.cancelSession(params)
	case "":
		// A response to something we asked.
		if len(rid) > 0 {
			var key string
			if err := json.Unmarshal(rid, &key); err != nil {
				key = string(rid)
			}
			s.mu.Lock()
			box := s.pending[key]
			s.mu.Unlock()
			if box != nil {
				var res any
				if len(msg.Result) > 0 {
					_ = json.Unmarshal(msg.Result, &res)
				}
				ans := pendingAnswer{result: res}
				if len(msg.Error) > 0 {
					ans.errMsg = string(msg.Error)
				}
				select {
				case box.ch <- ans:
				default:
				}
			}
		}
	default:
		if rid != nil {
			s.logf("unhandled method %s", msg.Method)
			s.errorResp(rid, -32601, fmt.Sprintf("method not found: %s", msg.Method))
		}
	}
}

func (s *Server) cancelSession(params map[string]any) {
	sessionID := strField(params, "sessionId")
	s.mu.Lock()
	cancel := s.cancels[sessionID]
	conv := s.active[sessionID]
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if conv != nil {
		s.logf("session/cancel %s: pressing Stop on the page", sessionID)
		conv.Stop(s.baseCtx())
	}
}

func (s *Server) handleInitialize(rid json.RawMessage, params map[string]any) {
	asked := 0
	if v, ok := params["protocolVersion"].(float64); ok {
		asked = int(v)
	}
	client := "unknown client"
	if ci, ok := params["clientInfo"].(map[string]any); ok {
		if n, _ := ci["name"].(string); n != "" {
			client = n
		}
	}
	if client == "unknown client" {
		if info, ok := params["info"].(map[string]any); ok {
			if n, _ := info["name"].(string); n != "" {
				client = n
			}
		}
	}
	caps := map[string]any{}
	if c, ok := params["clientCapabilities"].(map[string]any); ok {
		caps = c
	}
	s.mu.Lock()
	s.caps = caps
	if asked == 2 {
		s.protocol = 2
	} else {
		s.protocol = 1
	}
	proto := s.protocol
	s.mu.Unlock()
	capNames := []string{}
	for k := range caps {
		capNames = append(capNames, k)
	}
	sort.Strings(capNames)
	s.logf("initialize from %s, asked protocol %d, answering %d, client capabilities %v", client, asked, proto, capNames)
	if proto == 2 {
		s.result(rid, map[string]any{
			"protocolVersion": 2,
			"info":            map[string]any{"name": AgentName, "title": AgentTitle, "version": AgentVersion},
			"capabilities": map[string]any{
				"session": map[string]any{"prompt": map[string]any{}, "mcp": map[string]any{"stdio": map[string]any{}}},
				"auth":    map[string]any{},
			},
			"authMethods": []any{},
		})
		return
	}
	s.result(rid, map[string]any{
		"protocolVersion": 1,
		"agentCapabilities": map[string]any{
			"loadSession":         false,
			"sessionCapabilities": map[string]any{"resume": map[string]any{}, "close": map[string]any{}},
			"promptCapabilities":  map[string]any{},
			"mcpCapabilities":     map[string]any{},
		},
		"agentInfo":   map[string]any{"name": AgentName, "title": AgentTitle, "version": AgentVersion},
		"authMethods": []any{},
	})
}

func (s *Server) commands() CmdsIface {
	if s.Commands != nil {
		return s.Commands
	}
	return defaultCommands{}
}

func (s *Server) newSession(rid json.RawMessage, params map[string]any) {
	sessionID := sysutil.RandID("sess_", 8)
	sess := &Session{
		ID: sessionID, CWD: strField(params, "cwd"),
		Mode: defaultMode, Effort: defaultEffort,
	}
	if servers, ok := params["mcpServers"].([]any); ok {
		sess.MCPServers = servers
	}
	s.mu.Lock()
	s.sessions[sessionID] = sess
	s.mu.Unlock()
	site := s.SessionSite(sessionID, nil)
	model := s.defaultModelFor(site)
	s.mu.Lock()
	sess.Model = model
	s.mu.Unlock()
	s.logf("session/new -> %s in %s (mode %s)", sessionID, sess.CWD, defaultMode)
	s.result(rid, map[string]any{
		"sessionId":     sessionID,
		"configOptions": s.ConfigOptions(defaultMode, model, "", defaultEffort, site),
	})
	s.update(sessionID, map[string]any{
		"sessionUpdate":     "available_commands_update",
		"availableCommands": s.commands().Available(),
	})
}

func (s *Server) applyMode(sessionID, value string) bool {
	s.mu.Lock()
	sess := s.sessions[sessionID]
	s.mu.Unlock()
	if sess == nil {
		return false
	}
	if _, ok := modes[value]; !ok {
		return false
	}
	s.mu.Lock()
	sess.Mode = value
	s.mu.Unlock()
	// Persist like effort: a fresh process next turn must keep
	// Read only until the user switches it back.
	s.stateUpdate(sessionID, map[string]any{"mode": value}, nil)
	s.logf("mode -> %s", value)
	s.notifyConfig(sessionID, sess)
	return true
}

func (s *Server) notifyConfig(sessionID string, sess *Session) {
	site := s.SessionSite(sessionID, nil)
	s.mu.Lock()
	mode, truth := sess.Mode, sess.ModelTruth
	s.mu.Unlock()
	s.update(sessionID, map[string]any{
		"sessionUpdate": "config_option_update",
		"configOptions": s.ConfigOptions(mode, s.currentModel(sess, site), truth,
			s.effortValue(sessionID, nil), site),
	})
}

func (s *Server) setConfigOption(rid json.RawMessage, params map[string]any) {
	sessionID := strField(params, "sessionId")
	s.mu.Lock()
	sess := s.sessions[sessionID]
	s.mu.Unlock()
	option := strField(params, "configId")
	if option == "" {
		option = strField(params, "configOptionId")
	}
	value, _ := params["value"].(string)
	if sess == nil {
		s.errorResp(rid, -32001, fmt.Sprintf("no session %s", sessionID))
		return
	}
	if option != "mode" && option != "model" && option != "effort" {
		s.errorResp(rid, -32602, fmt.Sprintf("the options are `mode`, `model` and `effort`, not %q", option))
		return
	}
	switch option {
	case "effort":
		if _, ok := efforts[value]; !ok {
			s.errorResp(rid, -32602, fmt.Sprintf("no such effort: %q; the efforts are %v", value, effortOrder))
			return
		}
		s.mu.Lock()
		sess.Effort = value
		truth := sess.ModelTruth
		s.mu.Unlock()
		s.stateUpdate(sessionID, map[string]any{"effort": value}, nil)
		s.logf("session/set_config_option %s: effort -> %s", sessionID, value)
		site := s.SessionSite(sessionID, nil)
		opts := s.ConfigOptions(s.sessionMode(sessionID), s.currentModel(sess, site), truth, value, site)
		s.result(rid, map[string]any{"configOptions": opts})
		s.update(sessionID, map[string]any{"sessionUpdate": "config_option_update", "configOptions": opts})
	case "model":
		s.setModelOption(rid, sess, value)
	default: // mode
		if _, ok := modes[value]; !ok {
			s.errorResp(rid, -32602, fmt.Sprintf("no such mode: %q; the modes are %v", value, modeOrder))
			return
		}
		s.mu.Lock()
		sess.Mode = value
		truth := sess.ModelTruth
		s.mu.Unlock()
		s.stateUpdate(sessionID, map[string]any{"mode": value}, nil)
		site := s.SessionSite(sessionID, nil)
		s.logf("session/set_config_option %s: mode -> %s", sessionID, value)
		opts := s.ConfigOptions(value, s.currentModel(sess, site), truth, s.effortValue(sessionID, nil), site)
		s.result(rid, map[string]any{"configOptions": opts})
		s.update(sessionID, map[string]any{"sessionUpdate": "config_option_update", "configOptions": opts})
	}
}

func (s *Server) setModelOption(rid json.RawMessage, sess *Session, value string) {
	sessionID := sess.ID
	site := s.SessionSite(sessionID, nil)
	slug := value
	// A site-prefixed picker value binds the session to that site.
	// A bare value keeps the session's site when it offers the slug;
	// otherwise a slug only one site offers (every picker row but the
	// shared auto) binds that site, so picking across the combined
	// list always lands somewhere honest.
	if pSite, pSlug, ok := parseUnionValue(value); ok {
		site, slug = pSite, pSlug
	} else if !s.modelKnown(site, slug) {
		if foundSite, ok := s.findSiteForSlug(slug); ok {
			site = foundSite
		} else if slug == "auto" {
			// Bare auto is the picker's ChatGPT Instant row. On a
			// site without auto (claude, mistral) it binds chatgpt
			// instead of erroring; gemini-bound sessions keep
			// gemini:auto via the known-slug branch above.
			site = "chatgpt"
		}
	}
	if !s.modelKnown(site, slug) {
		s.errorResp(rid, -32602, fmt.Sprintf("no such model: %q; the models are %v", value, s.unionValues()))
		return
	}
	ctx := s.baseCtx()
	var tab turn.Tab
	s.mu.Lock()
	if conv := s.active[sessionID]; conv != nil {
		tab = conv.Tab
	}
	s.mu.Unlock()
	if tab == nil {
		entry := entryOf(s.loadState(), sessionID)
		if tabID, ok := intField(entry, "tabId"); ok {
			tab, _ = s.attachTab(ctx, tabID, s.driverFor(sessionID, entry))
		}
	}
	var got SwitchResult
	if s.SwitchModel != nil {
		got = s.SwitchModel(ctx, site, slug, tab)
	} else {
		got = SwitchResult{Applied: false, Truth: "recorded_only",
			Reason: "model switching is not wired in this process", Label: ""}
	}
	if got.Truth == "" {
		if got.Applied {
			got.Truth = "page"
		} else {
			got.Truth = "recorded_only"
		}
	}
	s.mu.Lock()
	sess.Site = site
	sess.Model = slug
	sess.ModelTruth = got.Truth
	s.mu.Unlock()
	// Persist site+model: T3 spawns a fresh process per turn, and the
	// prompt path reads the site from this entry.
	s.stateUpdate(sessionID, map[string]any{"model": slug, "site": site}, nil)
	s.logf("session/set_config_option %s: model -> %s (%s: %s; page %q)", sessionID, unionForm(site, slug), got.Truth, got.Reason, got.Label)
	opts := s.ConfigOptions(s.sessionMode(sessionID), slug, got.Truth, s.effortValue(sessionID, nil), site)
	s.result(rid, map[string]any{"configOptions": opts})
	s.update(sessionID, map[string]any{"sessionUpdate": "config_option_update", "configOptions": opts})
	if !got.Applied || got.Truth == "recorded_only" {
		// Never let a recorded-only pick look like the page accepted it.
		// The picker and this notice both say the page still decides.
		detail := fmt.Sprintf("%s is recorded for this thread, but the page did not confirm the switch, so the page still decides which model answers.", unionForm(site, slug))
		if got.Label != "" {
			detail += fmt.Sprintf(" The page's picker still says %q.", got.Label)
		}
		if why := strings.TrimSpace(got.Reason); why != "" {
			if !strings.HasSuffix(why, ".") {
				why += "."
			}
			detail += " " + why
		}
		s.notice(sessionID, "The page did not confirm the model switch", detail, "warning")
	}
}

func (s *Server) attachTab(ctx context.Context, tabID int, driver turn.Driver) (turn.Tab, bool) {
	if s.AttachTab != nil {
		return s.AttachTab(ctx, tabID)
	}
	if driver != nil {
		tab, err := driver.Attach(ctx, tabID)
		if err == nil {
			return tab, true
		}
	}
	return nil, false
}

func (s *Server) resumeSession(rid json.RawMessage, params map[string]any) {
	sessionID := strField(params, "sessionId")
	if sessionID == "" {
		s.errorResp(rid, -32602, "session/resume needs a sessionId")
		return
	}
	// SessionSite locks s.mu itself; computing the adopted default
	// under the lock deadlocks the first resume in a fresh process.
	s.mu.Lock()
	adopted := s.sessions[sessionID] == nil
	s.mu.Unlock()
	entry := entryOf(s.loadState(), sessionID)
	site := s.SessionSite(sessionID, entry)
	model := ""
	if adopted {
		// Insight 92a7210a: a fresh process must restore the preselected
		// model and site the session carried in state.json, not silently
		// reset to the site default. Read the persisted entry and resolve
		// both from it; sessionValue falls back to the site default when
		// the entry has no model or the slug is no longer offered.
		model = s.sessionValue(entry, site)
	}
	s.mu.Lock()
	if adopted && s.sessions[sessionID] == nil {
		sess := &Session{ID: sessionID, CWD: strField(params, "cwd")}
		if servers, ok := params["mcpServers"].([]any); ok {
			sess.MCPServers = servers
		}
		sess.Site = site
		sess.Model = model
		s.sessions[sessionID] = sess
	}
	sess := s.sessions[sessionID]
	truth := ""
	if sess != nil {
		truth = sess.ModelTruth
	}
	s.mu.Unlock()
	s.logf("session/resume %s (%s)", sessionID, map[bool]string{true: "adopted", false: "known"}[adopted])
	current := s.currentModel(sess, site)
	opts := s.ConfigOptions(s.sessionMode(sessionID), current, truth, s.effortValue(sessionID, entry), site)
	s.result(rid, map[string]any{"configOptions": opts})
	s.update(sessionID, map[string]any{
		"sessionUpdate":     "available_commands_update",
		"availableCommands": s.commands().Available(),
	})
}

func (s *Server) closeSession(rid json.RawMessage, params map[string]any) {
	sessionID := strField(params, "sessionId")
	s.mu.Lock()
	cancel := s.cancels[sessionID]
	delete(s.cancels, sessionID)
	delete(s.sessions, sessionID)
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	made, _ := entryOf(s.loadState(), sessionID)["madeChats"].([]any)
	if cancel == nil && (len(made) == 0 || keepChats()) {
		s.finishClose(rid, sessionID)
		return
	}
	go s.finishClose(rid, sessionID) // it talks to the page; other threads go on
}

// finishClose lets a cancelled turn end first, since that is when it notes the
// chat it opened. Then the web chats leave the account's side list with the thread.
func (s *Server) finishClose(rid json.RawMessage, sessionID string) {
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		s.mu.Lock()
		busy := s.active[sessionID] != nil
		s.mu.Unlock()
		if !busy {
			break
		}
	}
	if made, _ := entryOf(s.loadState(), sessionID)["madeChats"].([]any); len(made) > 0 && !keepChats() {
		s.logf("session/close %s: %s", sessionID, s.deleteOwnChats(s.baseCtx(), sessionID))
	}
	outcome := s.forgetSession(sessionID)
	s.logf("session/close %s (%v: %v)", sessionID, outcome["closed"], outcome["why"])
	s.result(rid, map[string]any{})
}

// forgetSession gives a deleted thread's tab back, unless its last turn
// never finished, in which case the tab (and entry) stay: closing it
// would throw away an answer still coming.
func (s *Server) forgetSession(sessionID string) map[string]any {
	entry := entryOf(s.loadState(), sessionID)
	if entry == nil {
		return map[string]any{"closed": false, "why": "no tab was recorded for this thread"}
	}
	tabID, hasTab := intField(entry, "tabId")
	siteID := s.SessionSite(sessionID, entry)
	pending := turn.ReceiptRead(siteID, sessionID)
	if pending != nil {
		s.logf("session/close %s: tab %d kept open, its last turn never finished (receipt %s)",
			sessionID, tabID, turn.ReceiptPath(siteID, sessionID))
		return map[string]any{"closed": false,
			"why": "its last turn is unfinished, so the tab stays open", "tab": tabID}
	}
	drop := func() {
		s.mutateState(func(state map[string]any) {
			sessions := sessionsOf(state)
			e, _ := sessions[sessionID].(map[string]any)
			delete(sessions, sessionID)
			if made, _ := e["madeChats"].([]any); len(made) > 0 && !keepChats() {
				// Not deleted yet: a later turn on this account tries again.
				sessions[sessionID] = map[string]any{"madeChats": made, "touchedAt": e["touchedAt"]}
			}
			state["sessions"] = sessions
		})
	}
	if !hasTab {
		drop()
		return map[string]any{"closed": false, "why": "the thread never opened a tab"}
	}
	chat := strField(entry, "chatId")
	kept := map[string]any{"kept": true, "id": chat}
	if chat != "" {
		s.logf("session/close %s: chat %.8s left on the server", sessionID, chat)
	}
	if err := s.closeTabByID(s.baseCtx(), tabID, s.driverFor(sessionID, entry)); err != nil {
		s.logf("session/close %s: tab %d would not close (%v)", sessionID, tabID, err)
		return map[string]any{"closed": false, "why": fmt.Sprintf("the tab would not close (%v)", err),
			"tab": tabID, "chat": kept}
	}
	drop()
	s.logf("session/close %s: tab %d closed", sessionID, tabID)
	return map[string]any{"closed": true, "tab": tabID, "chat": kept}
}

func (s *Server) closeTabByID(ctx context.Context, tabID int, driver turn.Driver) error {
	if s.CloseTabByID != nil {
		return s.CloseTabByID(ctx, tabID)
	}
	if driver != nil {
		return driver.CloseTab(ctx, tabID)
	}
	return fmt.Errorf("no tab driver wired")
}

func (s *Server) siteByID(siteID string) *sites.Site {
	if s.ResolveSite != nil {
		if site, ok := s.ResolveSite(siteID); ok && site != nil {
			return site
		}
	}
	site, err := sites.Get(siteID)
	if err != nil {
		def, _ := sites.Get("")
		return def
	}
	return site
}

func (s *Server) siteFor(sessionID string) *sites.Site {
	entry := entryOf(s.loadState(), sessionID)
	return s.siteByID(s.SessionSite(sessionID, entry))
}
