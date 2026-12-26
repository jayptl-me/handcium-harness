package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jayptl-me/handcium-harness/hands"
	"github.com/jayptl-me/handcium-harness/internal/envcompat"
	"github.com/jayptl-me/handcium-harness/internal/sysutil"
	"github.com/jayptl-me/handcium-harness/loop"
	"github.com/jayptl-me/handcium-harness/tabdriver"
	"github.com/jayptl-me/handcium-harness/turn"
)

// T3 wraps every user message in <user_request>â¦</user_request> carrying
// thousands of tokens of orchestration ChatGPT can neither use nor see.
// Only the request goes.
var requestTag = regexp.MustCompile(`(?s)<user_request>\s*(.*?)\s*</user_request>`)

// limitNotice is an account's own notice as the whole reply, not an answer
// that talks about limits.
var limitNotice = regexp.MustCompile(`(?is)^\W*you(?:'ve|’ve| have) (?:hit|reached) (?:your|the) .{0,60}limit.{0,200}$`)

func unwrap(raw string) string {
	if m := requestTag.FindStringSubmatch(raw); m != nil {
		return strings.TrimSpace(m[1])
	}
	return strings.TrimSpace(raw)
}

func typeShort(err error) string {
	t := fmt.Sprintf("%T", err)
	if i := strings.LastIndex(t, "."); i >= 0 {
		t = t[i+1:]
	}
	if t == "*TurnError" {
		return "TurnError"
	}
	return strings.TrimPrefix(t, "*")
}

// plain turns a transport error into the one sentence he can act on.
func plain(err error) string {
	text := err.Error()
	if errors.Is(err, turn.ErrBridgeUnavailable) {
		return fmt.Sprintf("The browser extension did not confirm the command. The session was kept. (%s)", text)
	}
	if errors.Is(err, turn.ErrTabClosed) {
		return fmt.Sprintf("The browser confirmed the chat tab closed during the turn. (%s)", text)
	}
	if strings.Contains(text, "Connection refused") || strings.Contains(text, "urlopen error") {
		return "the browser bridge is not answering. Open the browser, check the Handcium extension is loaded, and that nothing else took port 9777."
	}
	var missing *tabdriver.TokenMissing
	if errors.As(err, &missing) {
		return missing.Error()
	}
	var te *turn.TurnError
	if errors.As(err, &te) {
		return text
	}
	if name := typeShort(err); name != "errorString" && name != "wrapError" {
		return name + ": " + text
	}
	return text
}

// statusLine is what the harness is doing, without asking the model. The
// bridge phrase comes from the wired BridgeStatus (core tabdriver health:
// a readable pollers count, the squatter case, or silence: three facts,
// never folded into one another).
func (s *Server) statusLine(sessionID string) string {
	awake := "not answering (the bridge is down)"
	if s.BridgeStatus != nil {
		awake = s.BridgeStatus()
	}
	s.mu.Lock()
	_, hasChat := s.active[sessionID]
	s.mu.Unlock()
	chat := "no chat open yet"
	if hasChat {
		chat = "a chat is open in this session"
	}
	return "_(" + strings.Join([]string{s.sessionMode(sessionID) + " mode", "bridge " + awake, chat}, " · ") + ")_"
}

func (s *Server) announceChat(sessionID string, conv *turn.Conversation) {
	if conv == nil {
		return
	}
	title := conv.ChatTitle(s.baseCtx())
	if title == "" {
		return
	}
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	stamp := sysutil.TruncateRunes(now.UTC().Format("2006-01-02T15:04:05Z"), 128)
	s.update(sessionID, map[string]any{
		"sessionUpdate": "session_info_update",
		"title":         sysutil.TruncateRunes(title, 1024),
		"updatedAt":     stamp,
	})
}

func (s *Server) notice(sessionID, title, description, severity string) {
	payload := map[string]any{
		"sessionUpdate": "notice",
		"title":         sysutil.TruncateRunes(title, 1024),
		"severity":      sysutil.TruncateRunes(severity, 64),
	}
	if description != "" {
		payload["description"] = sysutil.TruncateRunes(description, 4096)
	}
	s.update(sessionID, payload)
}

func (s *Server) recoveryNote(sessionID string) string {
	if s.StuckNote == nil {
		return ""
	}
	note := strings.TrimSpace(s.StuckNote(sessionID))
	if note == "" {
		return ""
	}
	return "\n\n" + note
}

// ---- conversations ----------------------------------------------------------

// conversationFor is the tab for this session, reopening its chat if the
// process is new. The second value is true when the confirmed-closed tab
// had to be replaced.
func (s *Server) conversationFor(ctx context.Context, sessionID, cwd string) (*turn.Conversation, bool, error) {
	if s.OpenConv != nil {
		// Entry-based resolution mirrors the default path's site choice.
		entry := entryOf(s.loadState(), sessionID)
		site := s.SessionSite(sessionID, entry)
		return s.OpenConv(ctx, sessionID, site, PatienceFor(s.effortValue(sessionID, entry)))
	}
	return s.conversationForReal(ctx, sessionID, cwd)
}

func (s *Server) touchSession(sessionID, cwd string) {
	s.mutateState(func(state map[string]any) {
		touchSessionState(state, sessionID, cwd)
	})
}

func touchSessionState(state map[string]any, sessionID, cwd string) {
	sessions := sessionsOf(state)
	entry, _ := sessions[sessionID].(map[string]any)
	if entry == nil {
		entry = map[string]any{}
	}
	// Never adopt a pre-existing tab whose owner we cannot prove. Allocate
	// once under the state lock before opening the first tab for a session.
	if _, hasTab := entry["tabId"]; !hasTab && entry["tabNonce"] == nil {
		entry["tabNonce"] = sysutil.RandHex(16)
	}
	if cwd != "" {
		entry["cwd"] = cwd
	}
	entry["touchedAt"] = nowUnix()
	sessions[sessionID] = entry
	// Closed tabs leave dead entries; keep the file small. The current
	// session was touched just now, so it is never the one dropped.
	if len(sessions) > 20 {
		keys := make([]string, 0, len(sessions))
		for k := range sessions {
			if k != sessionID {
				keys = append(keys, k)
			}
		}
		sort.Slice(keys, func(i, j int) bool {
			ei, _ := sessions[keys[i]].(map[string]any)
			ej, _ := sessions[keys[j]].(map[string]any)
			return floatField(ei, "touchedAt") < floatField(ej, "touchedAt")
		})
		for _, k := range keys[:len(sessions)-20] {
			delete(sessions, k)
		}
	}
	state["sessions"] = sessions
}

func (s *Server) conversationForReal(ctx context.Context, sessionID, cwd string) (*turn.Conversation, bool, error) {
	if sessionID == "" {
		return nil, false, errors.New("a browser conversation needs a session")
	}
	s.touchSession(sessionID, cwd)
	entry := entryOf(s.loadState(), sessionID)
	driver := s.driverFor(sessionID, entry)
	if driver == nil {
		return nil, false, errors.New("cannot verify the saved browser session owner; leaving the tab untouched")
	}
	siteID := s.SessionSite(sessionID, entry)
	site := s.siteFor(sessionID)
	patience := PatienceFor(s.effortValue(sessionID, entry))

	if tabID, ok := intField(entry, "tabId"); ok {
		conv, err := turn.Attach(ctx, driver, tabID, 20.0, site, sessionID)
		if err == nil {
			conv.Patience = patience
			s.stateUpdate(sessionID, map[string]any{"site": siteID}, nil)
			return conv, false, nil
		}
		if errors.Is(err, turn.ErrTabClosed) {
			s.logf("tab %d is gone (%v); opening a new chat", tabID, err)
			s.stateUpdate(sessionID, nil, []string{"tabId", "spoke"})
			conv2, oerr := turn.Open(ctx, driver, site, sessionID, false)
			if oerr != nil {
				return nil, true, oerr
			}
			conv2.Patience = patience
			s.stateUpdate(sessionID, map[string]any{"site": siteID, "tabId": conv2.TabID()}, []string{"spoke"})
			return conv2, true, nil
		}
		return nil, false, err
	}

	conv2, err := turn.Open(ctx, driver, site, sessionID, false)
	if err != nil {
		return nil, false, err
	}
	conv2.Patience = patience
	s.stateUpdate(sessionID, map[string]any{"site": siteID, "tabId": conv2.TabID()}, nil)
	return conv2, false, nil
}

// ---- compaction -------------------------------------------------------------

const compactPrompt = "Write a handover brief for a new chat that will continue this work. It must be enough for someone with no memory of this conversation to carry on correctly. Use these headings, and keep it under 400 words:\nWHAT WE ARE DOING: the goal, in one or two sentences.\nDONE: what is finished, with file paths or numbers where they exist.\nNEXT: the immediate next step.\nOPEN: anything undecided, blocked, or uncertain, said plainly.\nDo not write anything else. Do not call tools."

// compact summarises this chat into a fresh one. Two model turns; the old
// tab closes only once the new chat has answered, so a failed compaction
// leaves the original untouched.
func (s *Server) compact(ctx context.Context, sessionID string, conv *turn.Conversation) (bool, string, string) {
	s.logf("compaction: asking for a handover brief")
	brief, err := conv.Ask(ctx, compactPrompt, 300, nil, nil)
	if err != nil {
		return false, "", fmt.Sprintf("the brief did not arrive (%v)", err)
	}
	text := strings.TrimSpace(brief.Text)
	if brief.Outcome != "completed" || text == "" {
		return false, "", fmt.Sprintf("the brief did not arrive (%s)", brief.Outcome)
	}
	var fresh *turn.Conversation
	if s.OpenConv != nil {
		f, _, oerr := s.OpenConv(ctx, sessionID, conv.Site.ID, conv.Patience)
		if oerr != nil {
			return false, "", fmt.Sprintf("the new chat did not accept the brief (%v)", oerr)
		}
		fresh = f
	} else {
		f, oerr := turn.Open(ctx, conv.Driver, conv.Site, sessionID, false)
		if oerr != nil {
			return false, "", fmt.Sprintf("the new chat did not accept the brief (%v)", oerr)
		}
		fresh = f
	}
	seed := "This chat continues an earlier thread. Read the handover brief, remember it, and do not act on it yet.\n\n" + text + "\n\nReply with exactly: ready"
	ack, err := fresh.Ask(ctx, seed, 300, nil, nil)
	if err != nil || ack.Outcome != "completed" {
		fresh.Close(ctx)
		why := "error"
		if err != nil {
			why = err.Error()
		} else {
			why = ack.Outcome
		}
		return false, "", fmt.Sprintf("the new chat did not accept the brief (%s)", why)
	}
	s.rememberChat(sessionID, fresh)
	// Point this session at the new tab; the next turn restates the contract.
	s.stateUpdate(sessionID, map[string]any{"tabId": fresh.TabID(), "spoke": false}, []string{"protocol"})
	conv.Close(ctx)
	s.logf("compaction: moved to tab %d with %d chars of brief", fresh.TabID(), len(text))
	return true, text, ""
}

// ---- own chats --------------------------------------------------------------

// staleChat is how long an untouched session keeps its web chats. A session
// that was never closed would otherwise leave them in the side list for good.
const staleChat = 24 * time.Hour

func stale(entry map[string]any) bool {
	at := floatField(entry, "touchedAt")
	return at > 0 && nowUnix()-at >= staleChat.Seconds()
}

// forgetChat takes one deleted chat off a session's list, and only that one.
func (s *Server) forgetChat(sessionID, chatID string) {
	s.mutateState(func(state map[string]any) {
		sessions := sessionsOf(state)
		e, _ := sessions[sessionID].(map[string]any)
		made, _ := e["madeChats"].([]any)
		left := []any{}
		for _, m := range made {
			if chat, _ := m.(map[string]any); strField(chat, "id") != chatID {
				left = append(left, m)
			}
		}
		if e != nil {
			e["madeChats"] = left
			sessions[sessionID], state["sessions"] = e, sessions
		}
	})
}

func keepChats() bool { return strings.TrimSpace(os.Getenv("HANDCIUM_KEEP_CHATS")) == "1" }

// sweepStaleChats deletes chats of sessions nobody touched for a day, through
// the page this turn already has open. Only the same site and browser profile:
// in another account the chat would look gone when it is not.
func (s *Server) sweepStaleChats(ctx context.Context, sessionID string, conv *turn.Conversation) {
	if conv == nil || conv.Site.Delete == "" || keepChats() {
		return
	}
	profile := envcompat.Get("TARGET_PROFILE")
	for id, v := range sessionsOf(s.loadState()) {
		e, _ := v.(map[string]any)
		made, _ := e["madeChats"].([]any)
		if id == sessionID || len(made) == 0 || !stale(e) {
			continue
		}
		for _, m := range made {
			chat, _ := m.(map[string]any)
			// Asked again each time: another process may have woken the session.
			if strField(chat, "site") != conv.Site.ID || strField(chat, "profile") != profile ||
				!stale(entryOf(s.loadState(), id)) || conv.DeleteChat(ctx, strField(chat, "id"), strField(chat, "sent"), chatOpened(chat)) != nil {
				continue
			}
			s.logf("deleted a web chat of the finished session %s", id)
			s.forgetChat(id, strField(chat, "id"))
		}
	}
}

// chatOpened allows a minute of slack: the site's clock is not ours.
func chatOpened(chat map[string]any) time.Time {
	if floatField(chat, "openedAt") <= 0 {
		return time.Time{} // DeleteChat refuses it
	}
	return time.Unix(int64(floatField(chat, "openedAt")), 0).Add(-time.Minute)
}

// rememberChat records a chat this session itself opened. Only those may be
// deleted later; a chat that was joined is somebody else's.
func (s *Server) rememberChat(sessionID string, conv *turn.Conversation) {
	if conv == nil || conv.OpenedAt.IsZero() || conv.FirstSent == "" {
		return
	}
	url := conv.URL()
	if now, err := conv.Settled(s.baseCtx()); err == nil && now.URL != "" {
		url = now.URL // a new chat gets its address only after the first message
	}
	id := conv.Site.ConversationIn(url)
	if id == "" {
		return
	}
	s.mutateState(func(state map[string]any) {
		sessions := sessionsOf(state)
		e, _ := sessions[sessionID].(map[string]any)
		if e == nil {
			return // the thread was closed meanwhile
		}
		made, _ := e["madeChats"].([]any)
		for _, m := range made {
			if have, _ := m.(map[string]any); strField(have, "id") == id {
				return
			}
		}
		e["madeChats"] = append(made, map[string]any{
			"id": id, "site": conv.Site.ID, "sent": conv.FirstSent, "openedAt": float64(conv.OpenedAt.Unix()),
			"profile": envcompat.Get("TARGET_PROFILE")})
		sessions[sessionID] = e
		state["sessions"] = sessions
	})
}

// deleteOwnChats deletes every chat rememberChat recorded, one by one, and
// says in one sentence what really happened. A chat it could not delete stays
// recorded so the command can be repeated.
func (s *Server) deleteOwnChats(ctx context.Context, sessionID string) string {
	made, _ := entryOf(s.loadState(), sessionID)["madeChats"].([]any)
	if len(made) == 0 {
		return "this session has no web chat of its own to delete"
	}
	if s.EnsureBridge != nil {
		s.EnsureBridge()
	}
	conv, _, err := s.conversationFor(ctx, sessionID, "")
	if err != nil {
		return "nothing was deleted: " + plain(err)
	}
	left, why := 0, ""
	for _, m := range made {
		chat, _ := m.(map[string]any)
		err := errors.New("it is on another site or in another account")
		if strField(chat, "site") == conv.Site.ID && strField(chat, "profile") == envcompat.Get("TARGET_PROFILE") {
			err = conv.DeleteChat(ctx, strField(chat, "id"), strField(chat, "sent"), chatOpened(chat))
		}
		if err != nil {
			left, why = left+1, err.Error()
			continue
		}
		s.forgetChat(sessionID, strField(chat, "id"))
	}
	gone := len(made) - left
	if gone > 0 {
		conv.Close(ctx)
		s.stateUpdate(sessionID, nil, []string{"tabId", "spoke", "protocol"})
	}
	if left > 0 {
		return fmt.Sprintf("deleted %d of %d web chats; the rest stayed: %s", gone, len(made), why)
	}
	return fmt.Sprintf("deleted from the account: %d web chat(s) this session opened", gone)
}

// ---- prompt -----------------------------------------------------------------

func (s *Server) prompt(rid json.RawMessage, params map[string]any) {
	sessionID := strField(params, "sessionId")
	s.mu.Lock()
	sess := s.sessions[sessionID]
	if sess == nil {
		s.logf("session/prompt for unknown session %s; adopting", sessionID)
		sess = &Session{ID: sessionID}
		s.sessions[sessionID] = sess
	}
	s.mu.Unlock()

	s.mu.Lock()
	v2 := s.protocol >= 2
	s.mu.Unlock()

	pctx, cancel := context.WithCancel(s.baseCtx())
	s.mu.Lock()
	s.cancels[sessionID] = cancel
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		delete(s.cancels, sessionID)
		s.mu.Unlock()
	}()
	// fail ends a turn that produced no answer. Protocol 2 can say so, and then
	// a client shows the job as failed; protocol 1 only knows the text.
	fail := func(why string) {
		if v2 {
			s.update(sessionID, map[string]any{
				"sessionUpdate": "state_update", "state": "idle", "stopReason": "error",
				"error": map[string]any{"code": -32001, "message": why}})
		} else {
			s.result(rid, map[string]any{"stopReason": "end_turn"})
		}
	}
	finish := func(reason string) {
		if v2 {
			s.update(sessionID, map[string]any{
				"sessionUpdate": "state_update", "state": "idle", "stopReason": reason})
		} else {
			s.result(rid, map[string]any{"stopReason": reason})
		}
	}

	var raw strings.Builder
	if blocks, ok := params["prompt"].([]any); ok {
		for _, b := range blocks {
			if m, ok := b.(map[string]any); ok && m["type"] == "text" {
				if t, ok := m["text"].(string); ok {
					raw.WriteString(t)
				}
			}
		}
	}
	userText := unwrap(raw.String())
	s.logf("session/prompt on %s: %q (v%d)", sessionID, sysutil.TruncateRunes(userText, 120), map[bool]int{true: 2, false: 1}[v2])
	if v2 {
		// Protocol 2 counts a prompt as accepted only once its message is echoed
		// under the id the response names. Without the echo a client waits forever.
		userID := sysutil.RandID("msg_user_", 6)
		s.result(rid, map[string]any{"messageId": userID})
		s.update(sessionID, map[string]any{
			"sessionUpdate": "user_message", "messageId": userID, "content": params["prompt"]})
		s.update(sessionID, map[string]any{"sessionUpdate": "state_update", "state": "running"})
	}

	goalText := s.goalText(sessionID)
	taken := s.commands().Handle(userText, s.sessionMode(sessionID),
		func(want string) { s.applyMode(sessionID, want) },
		func() string { return s.statusLine(sessionID) },
		goalText,
		func(t string) { s.setGoal(sessionID, t) })
	compaction := false
	if taken != nil {
		if taken.Reply != "" {
			s.say(sessionID, taken.Reply, sysutil.RandID("msg_", 6))
			finish("end_turn")
			return
		}
		if taken.Delete {
			s.say(sessionID, "_("+s.deleteOwnChats(pctx, sessionID)+")_", sysutil.RandID("msg_", 6))
			finish("end_turn")
			return
		}
		if taken.Compact {
			compaction = true
		} else {
			userText = taken.Prompt
			s.logf("slash %s rewrote the prompt (%d chars)", taken.Handled, len(userText))
		}
	}
	if !compaction {
		userText = goalNote(goalText) + userText
	}

	messageID, thoughtID := sysutil.RandID("msg_", 6), sysutil.RandID("msg_", 6)
	shown := "" // what the page showed so far, sent as thinking: it is a rendered
	// draft, and the record's own text is the answer, sent once at the end.
	settling := false
	stream := func(answerSoFar string) {
		waiting := strings.HasPrefix(answerSoFar, "still waiting:")
		if !settling {
			settling = true
			// The first sign of life from the page: say plainly that the
			// turn is still settling instead of leaving the wait silent.
			if waiting {
				s.notice(sessionID, "Waiting for the reply to settle", answerSoFar, "info")
			} else {
				s.notice(sessionID, "Waiting for the reply to settle", "The page is answering; waiting for the reply to finish.", "info")
			}
		}
		if waiting {
			return // a wait is not part of the answer
		}
		delta := ""
		if strings.HasPrefix(answerSoFar, shown) {
			delta = answerSoFar[len(shown):]
		} else {
			delta = "\n\n" + answerSoFar
		}
		shown = answerSoFar
		if delta != "" {
			s.think(sessionID, delta, thoughtID)
		}
	}
	if pctx.Err() != nil {
		finish("cancelled")
		return
	}

	result, conv, finishedEarly, lerr := s.runTurn(pctx, sess, sessionID, userText, compaction, messageID, stream, finish)
	if finishedEarly {
		return
	}
	if lerr != nil {
		if errors.Is(lerr, turn.ErrBridgeUnavailable) || errors.Is(lerr, turn.ErrTabClosed) {
			s.logf("turn transport interrupted: %v", lerr)
			if v2 {
				s.say(sessionID, AgentTitle+" could not finish the turn: "+plain(lerr)+s.recoveryNote(sessionID), messageID)
				fail(plain(lerr))
			} else {
				s.errorResp(rid, -32001, plain(lerr))
			}
			return
		}
		s.logf("turn failed: %v", lerr)
		s.say(sessionID, AgentTitle+" could not finish the turn: "+plain(lerr)+s.recoveryNote(sessionID), messageID)
		fail(plain(lerr))
		return
	}

	if pctx.Err() != nil || result.Outcome == "cancelled" {
		finish("cancelled")
		return
	}
	s.announceChat(sessionID, conv)
	defer s.sweepStaleChats(s.baseCtx(), sessionID, conv)
	unread := ""

	if result.Outcome == "max_steps" {
		s.say(sessionID, fmt.Sprintf("_(stopped after %d tool rounds; here is where it got to)_\n\n%s", result.Steps, result.Text), messageID)
	} else if result.Outcome == "bridge_asleep" {
		s.notice(sessionID, "The browser stopped answering",
			"Open the browser on a chatgpt.com tab and check the extension is awake, then send the message again. The session and its tools were kept.", "warning")
		if v2 {
			fail("The browser extension stopped answering. The session was kept.")
		} else {
			s.errorResp(rid, -32001, "The browser extension stopped answering. The session was kept.")
		}
		return
	} else if result.Outcome == "bridge_unreadable" {
		// The turn's note carries the remedy (another process may hold the
		// bridge port); the generic branch would drop it.
		remedy := strings.TrimSpace(result.Note)
		remedy = strings.TrimSpace(strings.TrimPrefix(remedy, ":"))
		if remedy == "" {
			remedy = "the bridge port answered, but not in a readable form"
		}
		s.notice(sessionID, "The browser answered unreadably",
			remedy+". The session and its tools were kept.", "warning")
		if v2 {
			fail(remedy)
		} else {
			s.errorResp(rid, -32001, "The bridge port answered in a form the extension could not read. The session was kept.")
		}
		return
	} else if result.Outcome == "asking" {
		s.say(sessionID, result.Text, messageID)
	} else if result.Outcome != "completed" || strings.TrimSpace(result.Text) == "" {
		note := fmt.Sprintf("\n\n_(no answer read: the page reported %s after %vs)_", result.Outcome, result.Seconds)
		s.say(sessionID, note, messageID)
		unread = strings.Trim(strings.TrimSpace(note), "_()")
	} else {
		s.say(sessionID, result.Text, messageID)
	}

	if result.Limit {
		if limitNotice.MatchString(result.Text) {
			unread = "the account reached its limit: " + strings.TrimSpace(result.Text)
		}
		s.say(sessionID, "\n\n_(the account said it is throttled, so no further messages go out until the cooldown ends)_", messageID)
	}
	if s.PacingWarn != nil {
		if note := s.PacingWarn(); note != "" {
			s.say(sessionID, fmt.Sprintf("\n\n_(pacing: %s, worth slowing down)_", note), messageID)
		}
	}

	s.mutateState(func(state map[string]any) {
		sessions := sessionsOf(state)
		e, _ := sessions[sessionID].(map[string]any)
		if e == nil {
			e = map[string]any{}
		}
		e["spoke"] = true
		e["protocol"] = loop.ProtocolHash
		e["lastUrl"] = nil
		sessions[sessionID] = e
		state["sessions"] = sessions
	})
	if unread != "" {
		fail(unread)
		return
	}
	finish("end_turn")
}

// runTurn is the prompt's middle: bridge, conversation, compaction or one
// loop turn. finishedEarly means the turn already ended with finish()
// (compaction, like Python's early return).
func (s *Server) runTurn(ctx context.Context, sess *Session, sessionID, userText string, compaction bool, messageID string, stream func(string), finish func(string)) (loop.Result, *turn.Conversation, bool, error) {
	s.notice(sessionID, "Opening the chat tab", "Checking the browser and claiming the tab for this turn.", "info")
	if s.EnsureBridge != nil {
		s.EnsureBridge()
	}
	conv, lost, err := s.conversationFor(ctx, sessionID, sess.CWD)
	if err != nil {
		return loop.Result{}, nil, false, err
	}
	s.mu.Lock()
	s.active[sessionID] = conv
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.active, sessionID)
		s.mu.Unlock()
	}()
	s.announceChat(sessionID, conv)
	defer s.rememberChat(sessionID, conv)

	if compaction {
		s.notice(sessionID, "Compacting the chat", "Asking the page for a short handover brief before opening a fresh chat.", "info")
		ok, brief, why := s.compact(ctx, sessionID, conv)
		if ok {
			s.say(sessionID, fmt.Sprintf("_(compacted into a new chat: %d characters of handover, and the old tab is closed)_", len([]rune(brief))), messageID)
		} else {
			s.say(sessionID, "_(compaction did not happen: "+why+". Nothing was closed.)_", messageID)
		}
		finish("end_turn")
		return loop.Result{Outcome: "compacted"}, conv, true, nil
	}
	if lost {
		s.say(sessionID, "_(this tab was closed, so this is a new ChatGPT chat; earlier context is gone)_\n\n", messageID)
	}

	entry := entryOf(s.loadState(), sessionID)
	// Every hand in this turn works in this thread's own folder, bound
	// into the context so concurrent prompts cannot cross projects.
	turnCWD := sess.CWD
	if turnCWD == "" {
		turnCWD = strField(entry, "cwd")
	}
	hctx := hands.WithContext(ctx, turnCWD, sessionID)

	// A turn this process sent but never read still has its answer in the
	// chat; read it out before anything new is typed.
	recovered, rerr := conv.Recovered(ctx)
	if rerr != nil {
		if errors.Is(rerr, turn.ErrBridgeUnavailable) || errors.Is(rerr, turn.ErrTabClosed) {
			return loop.Result{}, conv, false, rerr
		}
		s.logf("receipt check failed: %v", rerr)
		recovered = nil
	}
	if recovered != nil {
		s.say(sessionID, fmt.Sprintf("_(the last turn was interrupted %v minutes ago; this is the answer it finished with)_\n\n%s\n\n---\n\n",
			recovered.Minutes, recovered.Text), messageID)
	}

	requestPermission := func(callID, title, kind string, args map[string]any, name string) loop.Permission {
		if why := s.modeRefusal(sessionID); why != "" {
			s.logf("permission %s: refused, %s is in read-only mode", callID, sessionID)
			return loop.Permission{Allowed: false, Note: why}
		}
		if hands.AutoOK(hctx, name, kind, args) {
			s.logf("permission %s: auto", callID)
			return loop.Permission{Allowed: true}
		}
		ans, answered := s.Request("session/request_permission", map[string]any{
			"sessionId": sessionID,
			"toolCall": map[string]any{
				"toolCallId": callID, "title": title, "kind": kind,
				"status": "pending", "rawInput": args,
			},
			"options": []any{
				map[string]any{"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"},
				map[string]any{"optionId": "reject_once", "name": "No", "kind": "reject_once"},
			},
		}, 900)
		outcome := map[string]any{}
		if m, ok := ans.(map[string]any); ok {
			if o, ok := m["outcome"].(map[string]any); ok {
				outcome = o
			}
		}
		if !answered || outcome["outcome"] != "selected" {
			s.logf("permission %s: %v -> no", callID, outcome["outcome"])
			return loop.Permission{Allowed: false}
		}
		optionID, _ := outcome["optionId"].(string)
		allowed := strings.HasPrefix(optionID, "allow")
		s.logf("permission %s: %s -> %v", callID, optionID, map[bool]string{true: "yes", false: "no"}[allowed])
		return loop.Permission{Allowed: allowed}
	}

	turnDir, derr := hands.WorkingDir(hctx)
	if derr != nil {
		turnDir, _ = os.Getwd()
	}
	var router loop.Router
	if s.NewRouter != nil {
		s.mu.Lock()
		capsCopy := map[string]any{}
		for k, v := range s.caps {
			capsCopy[k] = v
		}
		s.mu.Unlock()
		router = s.NewRouter(sessionID, turnDir, capsCopy, s.Request)
	}
	var pool PoolIface
	var extra []loop.ExtraTool
	var extraCall func(string, map[string]any) (string, error)
	if s.NewPool != nil && len(sess.MCPServers) > 0 {
		pool = s.NewPool(sess.MCPServers)
		// NewPool contract: nil interface means "no pool" (wire returns it
		// untyped-nil when nothing is configured); a valid pool otherwise.
		if pool != nil {
			extra = pool.Tools()
			if broken := pool.Broken(); len(broken) > 0 {
				parts := []string{}
				for name, why := range broken {
					parts = append(parts, fmt.Sprintf("%s: %s", name, why))
				}
				sort.Strings(parts)
				s.notice(sessionID, "A connector could not start", strings.Join(parts, "; "), "error")
			}
			extraCall = func(name string, args map[string]any) (string, error) {
				return pool.Call(name, args)
			}
			defer pool.Close()
		}
	}

	s.notice(sessionID, "Sending the prompt", "Typing the message into the chat and waiting for the reply to settle.", "info")
	loopRun := loop.Run
	if s.LoopRun != nil {
		loopRun = s.LoopRun
	}
	protocol := !boolField(entry, "spoke") || strField(entry, "protocol") != loop.ProtocolHash
	result, err := loopRun(hctx, conv, userText, loop.Options{
		Emit:              func(u map[string]any) { s.update(sessionID, u) },
		RequestPermission: requestPermission,
		ShouldStop:        func() bool { return ctx.Err() != nil },
		Protocol:          protocol,
		Progress:          stream,
		LimitS:            TurnLimitS,
		Router:            router,
		Extra:             extra,
		ExtraCall:         extraCall,
	})
	if err != nil {
		return loop.Result{}, conv, false, err
	}

	if conv.ChatID != "" {
		s.stateUpdate(sessionID, map[string]any{"chatId": conv.ChatID}, nil)
	}
	toolsUsed := strings.Join(result.Used, ",")
	if toolsUsed == "" {
		toolsUsed = "none"
	}
	routed := ""
	if r, ok := router.(interface{ Summary() string }); ok && r != nil {
		if sum := r.Summary(); sum != "" {
			routed = ", " + sum
		}
	}
	source := result.Source
	if source == "" {
		source = "the page"
	}
	s.logf("turn %s in %vs, %d rounds, %d chars, tools: %s, read from %s%s",
		result.Outcome, result.Seconds, result.Steps, len(result.Text), toolsUsed, source, routed)
	return result, conv, false, nil
}

func boolField(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	b, _ := m[key].(bool)
	return b
}
