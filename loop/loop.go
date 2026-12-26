// Package loop is the local web-brain turn loop.
//
// Port of dia-agent/loop.py. Each round is one short chat message: we hand
// over an observation, the web chat answers with a tool call or its final
// answer, and the work runs here, every step reported to the client as a
// real tool call, and a write or command asking permission first. The
// tool-call format is a text protocol (one TOOL line), because the web
// chat has no native function calling and fences do not survive the page.
package loop

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/jayptl-me/handcium-harness/core"
	"github.com/jayptl-me/handcium-harness/hands"
	"github.com/jayptl-me/handcium-harness/internal/sysutil"
	"github.com/jayptl-me/handcium-harness/turn"
)

// One round is one chat reply costing one request against the account
// throttle, so the ceiling is deliberate (30; wall-clock TURN_LIMIT_S in
// the agent still bounds the whole turn).
const MaxSteps = 30

// MaxCallsPerRound caps how many tool calls one reply may carry; more are
// dropped with a note, never silently.
const MaxCallsPerRound = 6

// ObservationLimit caps one RESULTS block pasted back into the chat.
const ObservationLimit = 12_000

// CommandCapText is the cap the prompt quotes, built from hands' constant
// so the prompt can never drift from the enforced 100s.
var CommandCapText = fmt.Sprintf("%g", hands.CommandCapS)

// ToolInfo is one tool the brain may call: kind (ACP vocabulary), title
// template, one-line description.
type ToolInfo struct {
	Kind        string
	Title       string
	Description string
}

// Tools is every in-process tool and how the client draws it.
var Tools = map[string]ToolInfo{
	"read_file":           {"read", "Read {path}", "Read a file"},
	"list_dir":            {"read", "List {path}", "List a directory"},
	"git_status":          {"read", "Git status", "Read git status"},
	"git_diff":            {"read", "Git diff", "Read a git diff"},
	"git_log":             {"read", "Git log", "Read recent commits"},
	"write_file":          {"edit", "Write {path}", "Write a file"},
	"edit_file":           {"edit", "Edit {path}", "Change text in a file"},
	"update_plan":         {"other", "Update the plan", "Show progress on the plan"},
	"list_skills":         {"read", "List skills", "List the skill notes on this Mac"},
	"read_skill":          {"read", "Read skill {name}", "Read one skill note"},
	"run_command":         {"execute", "Run {command}", "Run a shell command"},
	"job_output":          {"read", "Collect job {job_id}", "Read a background job's output"},
	"box":                 {"execute", "Box {name}: {command}", "Run one command on a compute box"},
	"ask_t3":              {"other", "Ask T3: {what}", "Hand a job to the T3 session"},
	"why_stuck":           {"read", "Why is it stuck", "Read the recovery row for this thread"},
	"notify_phone":        {"other", "Phone: {text}", "Send one line to the user's phone"},
	"add_related_folder":  {"other", "Add a folder to read: {path}", "Read a folder outside the project"},
	"related":             {"read", "List related folders", "See the folders you may read outside the project"},
	"drop_related_folder": {"other", "Drop a related folder: {path}", "Stop reading a folder"},
	"step_for_you":        {"other", "Step for you: {command}", "Hand a human-only step to the user"},
	"step_done":           {"other", "Step {step_id} is done", "Mark a step for you as done"},
	"waiting_steps":       {"read", "Waiting steps", "List the steps still waiting on the user"},
	"spawn_lane":          {"other", "Start a lane: {task}", "Start a second chat on a side question"},
	"lanes":               {"read", "List the lanes", "See what the lanes were asked and how they ended"},
	"lane_read":           {"read", "Read lane {lane}", "Read one lane's whole answer"},
	"lane_wait":           {"read", "Wait for lane {lane}", "Wait for a lane, then read its answer"},
}

func sortedToolNames() []string {
	names := make([]string, 0, len(Tools))
	for n := range Tools {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// protocolTemplate is sent once per chat; {cwd} and {command_cap} are
// filled per turn. Kept byte-identical to Python's PROTOCOL after format.
const protocolTemplate = `You are working in a coding session on this machine. Working directory: {cwd}

You have tools. To use one, reply with one line and nothing else: no code block, no
fence, nothing before it:

TOOL {"name": "read_file", "arguments": {"path": "agent.py"}}

Only the tools listed below reach this machine, and the TOOL line above is the only way to
them. Ignore any connector or plugin this chat offers, such as Handcium Hands. The chat's own
web search is fine, and better than run_command, for anything that is on the web.

Answers are shown in a client that reads plain Markdown only: no interface components and no
tags such as <card>, <grid>, <Link> or <Cite>. Name a source as [title](https://address).

Tools: read_file(path, start_line, max_lines), list_dir(path), write_file(path, content),
edit_file(path, old, new), run_command(command, timeout_s), job_output(job_id),
git_status(), git_diff(path), git_log(limit), box(name, command) to run one command on a
compute box instead of this machine, ask_t3(what, detail) when a job needs something only the
T3 session can do, spawn_lane(task) to start a second chat on a self-contained question of
your own (it works in its own tab, so three questions can run at once), then lanes(),
lane_read(lane) and lane_wait(lane, timeout_s) to collect what they found, update_plan(steps) where steps is
[{"step": "what you will do", "status": "pending|in_progress|completed"}, ...],
list_skills() and read_skill(name) for the notes about how a kind of work is
done here, add_related_folder(path) when the answer needs something outside this folder (a
shared spec, a sibling repo; read with read_file, never written), related() to see what you
already have, and drop_related_folder(path) to let one go. Arguments may be left out when
the tool takes none.

I run the tool and send you the result. Then either call the next tool, or, when the
work is done, reply with the answer itself and no TOOL line.

Rules that matter here:
- Look before you type. Read a file before you rewrite it.
- Up to six TOOL lines in one reply, when the calls do not depend on each other's
  results. They run in order and come back as one RESULTS block. Never guess what a
  tool would return.
- A command is cut off at {command_cap} seconds; anything longer belongs in the background.
- Commit and push are never yours to do.
- If you cannot do something, say so in the answer instead of pretending it worked.
- When a job needs something you do not have, such as copying this project to a compute box,
  running the import there, a long build, a git step, a file outside this folder, call
  ask_t3 and the turn ends with the request. T3 does that work and writes back in this
  chat. Do not work around it, and do not guess that it happened.`

// Correction is sent once when a reply was meant to be a call but carried
// no call.
const Correction = `RESULT
{"ok": false, "error": "that was not a valid tool call: I saw the word TOOL but no JSON object naming a tool, so nothing ran."}

Reply once more, with exactly one line and nothing else:
TOOL {"name": "read_file", "arguments": {"path": "README.md"}}
Or, if the work is done, reply with the answer itself and no TOOL line.`

// ProtocolText is the filled contract for one working directory.
func ProtocolText(cwd string) string {
	out := strings.ReplaceAll(protocolTemplate, "{cwd}", cwd)
	return strings.ReplaceAll(out, "{command_cap}", CommandCapText)
}

// ProtocolHash fingerprints the contract: a changed protocol is resent in
// the same chat, so a chat predating a tool still learns about it.
var ProtocolHash = func() string {
	sum := sha256.Sum256([]byte(protocolTemplate + Correction))
	return hex.EncodeToString(sum[:])[:12]
}()

// ---- reply reading ----------------------------------------------------------

var escapeRe = regexp.MustCompile(`(?s)<escape>(.*?)</escape>`)

// Unfence restores code fences the record replaced with <escape> tags.
func Unfence(text string) string {
	return escapeRe.ReplaceAllStringFunc(text, func(m string) string {
		inner := escapeRe.FindStringSubmatch(m)[1]
		return "```\n" + strings.Trim(inner, "\n") + "\n```"
	})
}

// Call is one parsed tool call.
type Call struct {
	Name      string
	Arguments map[string]any
}

func callAt(text string, at int, extra []ExtraTool) (*Call, int, bool) {
	if at < 0 || at >= len(text) {
		return nil, 0, false
	}
	if !strings.HasPrefix(text[at:], "TOOL ") {
		return nil, 0, false
	}
	blob := text[at+5:]
	ws := 0
	for ws < len(blob) && (blob[ws] == ' ' || blob[ws] == '\t') {
		ws++
	}
	if ws >= len(blob) || blob[ws] != '{' {
		return nil, 0, false
	}
	dec := json.NewDecoder(strings.NewReader(blob[ws:]))
	var call map[string]any
	if err := dec.Decode(&call); err != nil || call == nil {
		return nil, 0, false
	}
	end := at + 5 + ws + int(dec.InputOffset())
	// Reject trailing non-whitespace text on the same line after the JSON object.
	tail := text[end:]
	if nl := strings.IndexByte(tail, '\n'); nl >= 0 {
		tail = tail[:nl]
	}
	if strings.Trim(tail, " \t\r") != "" {
		return nil, 0, false
	}

	var name string
	if rawName, hasName := call["name"]; hasName {
		s, ok := rawName.(string)
		if !ok {
			return nil, 0, false
		}
		name = s
	} else if rawTool, hasTool := call["tool"]; hasTool {
		s, ok := rawTool.(string)
		if !ok {
			return nil, 0, false
		}
		name = s
	}
	if name == "" || !KnownTool(name, extra) {
		return nil, 0, false
	}

	var args map[string]any
	if rawArgs, hasArgs := call["arguments"]; hasArgs && rawArgs != nil {
		m, ok := rawArgs.(map[string]any)
		if !ok {
			return nil, 0, false
		}
		args = m
	} else if rawArgs, hasArgs := call["args"]; !hasArgs || rawArgs == nil {
		args = map[string]any{}
	} else {
		m, ok := rawArgs.(map[string]any)
		if !ok {
			return nil, 0, false
		}
		args = m
	}
	if args == nil {
		args = map[string]any{}
	}
	return &Call{Name: name, Arguments: args}, end, true
}

func fenceDelimiter(line string) (byte, int, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	return ch, n, true
}

func isFenceClose(line string, fenceChar byte, fenceLen int) bool {
	trimmed := strings.TrimLeft(line, " \t")
	n := 0
	for n < len(trimmed) && trimmed[n] == fenceChar {
		n++
	}
	if n < fenceLen {
		return false
	}
	return strings.Trim(trimmed[n:], " \t\r") == ""
}

func parseAll(reply string, extra []ExtraTool) []Call {
	text := Unfence(reply)
	calls := []Call{}
	pos := 0
	inFence := false
	var fenceChar byte
	fenceLen := 0

	for pos < len(text) {
		lineEnd := strings.IndexByte(text[pos:], '\n')
		nextPos := len(text)
		if lineEnd >= 0 {
			lineEnd += pos
			nextPos = lineEnd + 1
		} else {
			lineEnd = len(text)
		}
		line := strings.TrimRight(text[pos:lineEnd], "\r")

		if inFence {
			if isFenceClose(line, fenceChar, fenceLen) {
				inFence = false
			}
			pos = nextPos
			continue
		}
		if ch, n, ok := fenceDelimiter(line); ok {
			inFence = true
			fenceChar = ch
			fenceLen = n
			pos = nextPos
			continue
		}
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, ">") {
			pos = nextPos
			continue
		}
		if strings.HasPrefix(line, "TOOL ") {
			if call, end, ok := callAt(text, pos, extra); ok {
				calls = append(calls, *call)
				if nl := strings.IndexByte(text[end:], '\n'); nl >= 0 {
					pos = end + nl + 1
				} else {
					pos = len(text)
				}
				continue
			}
		}
		pos = nextPos
	}
	return calls
}

// Parse is the first valid tool call in a reply, or nil when it is an answer.
// Only line-start `TOOL ` calls outside fenced code blocks and blockquotes are
// recognized.
func Parse(reply string) *Call {
	calls := parseAll(reply, nil)
	if len(calls) == 0 {
		return nil
	}
	return &calls[0]
}

// ParseAll is every valid tool call in a reply, in the order written.
func ParseAll(reply string) []Call {
	return parseAll(reply, nil)
}

// LooksLikeCall is true when a reply was meant to be a call but did not
// parse as one.
func LooksLikeCall(reply string) bool {
	t := strings.TrimLeft(Unfence(reply), " \t\r\n")
	if len(t) < 4 {
		return false
	}
	return strings.EqualFold(t[:4], "TOOL")
}

// Bare is the reply with a leading DONE marker taken off, fences restored.
func Bare(reply string) string {
	text := Unfence(reply)
	lines := strings.Split(text, "\n")
	for index, line := range lines {
		if index >= 6 {
			break
		}
		marker := strings.TrimSpace(strings.Trim(strings.TrimSpace(line), "*_`"))
		if strings.EqualFold(marker, "DONE") {
			rest := lines[index+1:]
			for len(rest) > 0 && strings.TrimSpace(rest[0]) == "" {
				rest = rest[1:]
			}
			if len(rest) == 0 {
				return text
			}
			return strings.Join(rest, "\n")
		}
		if strings.TrimSpace(line) != "" {
			break
		}
	}
	return text
}

// Answer is the reply as the turn's answer.
func Answer(reply string) string { return strings.TrimSpace(Bare(reply)) }

// AskingText is what the client shows when the web chat hands over a job.
func AskingText(request map[string]any) string {
	what, _ := request["what"].(string)
	what = strings.TrimSpace(what)
	if what == "" {
		what = "(no detail given)"
	}
	return fmt.Sprintf("ASKING T3: %s\n\nT3 does this and writes back here.", what)
}

// ---- streaming guard --------------------------------------------------------

// AnswerGuard streams a reply to the client, but stays silent while it
// might be a tool call: a tool call in the transcript would be raw JSON.
// Nothing is forwarded until the first word settles the question.
type AnswerGuard struct {
	Sink    func(text string)
	Decided bool
	IsTool  bool
	Settled bool
	Shown   string
}

// NewAnswerGuard wraps one progress sink.
func NewAnswerGuard(sink func(text string)) *AnswerGuard {
	return &AnswerGuard{Sink: sink}
}

// Feed consumes the answer-so-far, exactly as turn progress delivers it.
func (g *AnswerGuard) Feed(answerSoFar string) {
	if g.IsTool || g.Sink == nil {
		return
	}
	text := Unfence(answerSoFar)
	if !g.Decided {
		stripped := strings.TrimLeft(text, " \t\r\n")
		if stripped == "" {
			return
		}
		head := stripped
		if len(head) > 4 {
			head = head[:4]
		}
		head = strings.ToUpper(head)
		if len(head) < 4 && strings.HasPrefix("TOOL", head) {
			return
		}
		g.Decided = true
		g.IsTool = strings.HasPrefix(head, "TOOL")
		if g.IsTool {
			return
		}
	}
	if !g.Settled {
		first := strings.TrimSpace(strings.SplitN(text, "\n", 2)[0])
		first = strings.Trim(strings.TrimSpace(first), "*_`")
		first = strings.TrimSpace(first)
		if !strings.Contains(text, "\n") && first != "" && len(first) <= 4 &&
			strings.HasPrefix("DONE", strings.ToUpper(first)) {
			return
		}
		g.Settled = true
	}
	shown := Bare(answerSoFar)
	if shown == g.Shown {
		return
	}
	g.Shown = shown
	g.Sink(shown)
}

// ---- tools ------------------------------------------------------------------

// ExtraTool is one connector tool a client advertised (name + parameter
// names), so the brain can be told about it by its real name.
type ExtraTool struct {
	Name   string
	Params []string
}

// KnownTool is whether the brain may call this name: one of ours, or one
// a client's connector advertised. This gate sits before execution.
func KnownTool(name string, extra []ExtraTool) bool {
	if _, ok := Tools[name]; ok {
		return true
	}
	for _, t := range extra {
		if t.Name == name {
			return true
		}
	}
	return false
}

var titleRe = regexp.MustCompile(`\{([A-Za-z0-9_]+)\}`)

// TitleFor fills a tool's title template from its string arguments.
func TitleFor(name string, args map[string]any) string {
	info, ok := Tools[name]
	template := name
	if ok {
		template = info.Title
	}
	missing := false
	out := titleRe.ReplaceAllStringFunc(template, func(m string) string {
		key := titleRe.FindStringSubmatch(m)[1]
		if v, ok := args[key].(string); ok {
			return v
		}
		missing = true
		return m
	})
	if missing {
		return name
	}
	return out
}

// PlanEntry is one ACP plan step.
type PlanEntry struct {
	Content  string `json:"content"`
	Priority string `json:"priority"`
	Status   string `json:"status"`
}

// PlanEntries maps a model's steps to ACP plan entries.
func PlanEntries(args map[string]any) []PlanEntry {
	raw, ok := args["steps"]
	if !ok {
		raw = args["plan"]
	}
	entries := []PlanEntry{}
	add := func(content, status string) {
		if len(entries) >= 20 {
			return
		}
		content = strings.TrimSpace(content)
		status = strings.ToLower(strings.TrimSpace(status))
		if content == "" {
			return
		}
		if status != "pending" && status != "in_progress" && status != "completed" {
			status = "pending"
		}
		entries = append(entries, PlanEntry{Content: content, Priority: "medium", Status: status})
	}
	switch steps := raw.(type) {
	case string:
		for _, line := range strings.Split(steps, "\n") {
			line = strings.TrimSpace(line)
			if line != "" {
				add(strings.Trim(line, "-* \t"), "pending")
			}
		}
	case []any:
		for _, item := range steps {
			if item == nil {
				continue
			}
			if m, ok := item.(map[string]any); ok {
				content, _ := m["step"].(string)
				if content == "" {
					content, _ = m["content"].(string)
				}
				status, _ := m["status"].(string)
				if status == "" {
					status = "pending"
				}
				add(content, status)
			} else {
				add(fmt.Sprint(item), "pending")
			}
		}
	}
	return entries
}

// OldTextOf is what a file held before a write, so the client can show a
// diff. Capped at 60,000 characters as Python.
func OldTextOf(ctx context.Context, path string) (string, bool) {
	full, err := hands.Resolve(ctx, path)
	if err != nil {
		return "", false
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return "", false
	}
	text := string(data)
	r := []rune(text)
	if len(r) > 60_000 {
		text = string(r[:60_000])
	}
	return text, true
}

func jsonText(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	_ = enc.Encode(v)
	return strings.TrimRight(buf.String(), "\n")
}

func cutObservation(text string) string {
	r := []rune(text)
	if len(r) > ObservationLimit {
		return string(r[:ObservationLimit]) + fmt.Sprintf("\n[cut at %d characters; ask for less]", ObservationLimit)
	}
	return text
}

// Observation is one tool result as one chat message.
func Observation(result map[string]any) string {
	return "RESULT\n" + cutObservation(core.Redact(jsonText(result))) +
		"\n\nContinue with the next tool, or reply with the answer itself."
}

// ObservationMany is several results as one labelled block.
func ObservationMany(pairs []Pair) string {
	payload := make([]map[string]any, 0, len(pairs))
	for _, p := range pairs {
		payload = append(payload, map[string]any{"call": p.Name, "result": p.Result})
	}
	text := cutObservation(core.Redact(jsonText(payload)))
	return fmt.Sprintf("RESULTS (%d tool calls, in order)\n%s\n\nContinue with the next tool, or reply with the answer itself.", len(pairs), text)
}

// Pair is one (call, result) awaiting its observation block.
type Pair struct {
	Name   string
	Result map[string]any
}

// RefusalNote is what the brain is told when a tool was not allowed: a
// refusal may carry its own words instead of the generic no.
func RefusalNote(note string) string {
	if note != "" {
		return note
	}
	return "the user said no to this one"
}

// ConnectorNote tells the brain about the client's own tools, named
// exactly as the server names them. Empty when there are none.
func ConnectorNote(extra []ExtraTool) string {
	if len(extra) == 0 {
		return ""
	}
	listed := []string{}
	for _, t := range extra {
		if t.Name == "" {
			continue
		}
		params := append([]string{}, t.Params...)
		sort.Strings(params)
		listed = append(listed, fmt.Sprintf("%s(%s)", t.Name, strings.Join(params, ", ")))
	}
	if len(listed) == 0 {
		return ""
	}
	return "\n\nThis session also has T3's own tools, from its connector: " + strings.Join(listed, ", ") +
		". Call them by name with a TOOL line like any other tool. They act outside " +
		"this folder, so use them only when the job needs them."
}

// ---- the run ----------------------------------------------------------------

// Conv is the conversation the loop talks through (turn.Conversation).
type Conv interface {
	Ask(ctx context.Context, text string, limitS float64, progress func(string), shouldStop func() bool) (turn.Result, error)
}

// Router routes a call to the client's own fs/terminal first (core
// native). Returning nil falls through to the in-process hands, exactly
// as Python's None fallback.
type Router interface {
	CallTool(ctx context.Context, name string, args map[string]any) map[string]any
}

// Permission is one ask's answer. Note carries a refusal's own words
// (a read-only session says why) instead of the generic no.
type Permission struct {
	Allowed bool
	Note    string
}

// PermissionFunc decides a write or a command; never called for a read.
type PermissionFunc func(callID, title, kind string, args map[string]any, name string) Permission

// Options carries one turn's wiring. Protocol=false means the contract is
// already in the chat. Steps=0 means MaxSteps; LimitS=0 means 900.
type Options struct {
	Emit              func(update map[string]any)
	RequestPermission PermissionFunc
	ShouldStop        func() bool
	Protocol          bool
	Progress          func(text string)
	LimitS            float64
	Steps             int
	Router            Router
	Extra             []ExtraTool
	ExtraCall         func(name string, args map[string]any) (string, error)
}

// Result is one loop turn: outcome, text, rounds used, tools used.
// Limit surfaces turn's throttled flag (Python's loop drops it; the agent
// note exists for it, so Go wires it through on the passthrough returns).
// Note carries turn's own remedy (bridge_unreadable) through the same
// passthroughs, so the agent can show it instead of a generic line.
type Result struct {
	Outcome string
	Text    string
	Seconds float64
	Steps   int
	Used    []string
	Source  string
	Limit   bool
	Note    string
}

func errTypeName(err error) string {
	t := fmt.Sprintf("%T", err)
	if i := strings.LastIndex(t, "."); i >= 0 {
		t = t[i+1:]
	}
	if t == "errorString" {
		return "Error"
	}
	return t
}

func preRouteCheck(ctx context.Context, name string, args map[string]any) (refusal map[string]any, routedArgs map[string]any) {
	switch name {
	case "read_file":
		path, _ := args["path"].(string)
		full, err := hands.ResolveRead(ctx, path)
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}, nil
		}
		cp := make(map[string]any, len(args)+1)
		for k, v := range args {
			cp[k] = v
		}
		cp["path"] = full
		return nil, cp
	case "write_file":
		path, _ := args["path"].(string)
		full, err := hands.Resolve(ctx, path)
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}, nil
		}
		cp := make(map[string]any, len(args)+1)
		for k, v := range args {
			cp[k] = v
		}
		cp["path"] = full
		return nil, cp
	case "run_command":
		command, _ := args["command"].(string)
		if refused := hands.CheckCommand(ctx, command); refused != nil {
			return refused, nil
		}
		return nil, args
	default:
		return nil, args
	}
}

func doTool(ctx context.Context, router Router, name string, args map[string]any, extra []ExtraTool, extraCall func(string, map[string]any) (string, error)) (result map[string]any) {
	defer func() {
		if r := recover(); r != nil {
			result = map[string]any{"ok": false, "error": fmt.Sprintf("%T: %v", r, r)}
		}
	}()
	if router != nil {
		if refused, routedArgs := preRouteCheck(ctx, name, args); refused != nil {
			return refused
		} else if got := router.CallTool(ctx, name, routedArgs); got != nil {
			return got
		}
	}
	if extraCall != nil {
		for _, t := range extra {
			if t.Name == name {
				text, err := extraCall(name, args)
				if err != nil {
					return map[string]any{"ok": false, "tool": name, "error": fmt.Sprintf("%s: %s", errTypeName(err), err)}
				}
				return map[string]any{"ok": true, "server": "t3", "tool": name, "text": text}
			}
		}
	}
	got, err := hands.CallTool(ctx, name, args, false)
	if err != nil {
		return map[string]any{"ok": false, "tool": name, "error": fmt.Sprintf("%s: %s", errTypeName(err), err)}
	}
	return got
}

func stopped(ctx context.Context, shouldStop func() bool) bool {
	if ctx.Err() != nil {
		return true
	}
	return shouldStop != nil && shouldStop()
}

func isExtraTool(name string, extra []ExtraTool) bool {
	for _, t := range extra {
		if t.Name == name {
			return true
		}
	}
	return false
}

// Run is one user turn, start to finish.
func Run(ctx context.Context, conv Conv, task string, opts Options) (Result, error) {
	emit := opts.Emit
	if emit == nil {
		emit = func(map[string]any) {}
	}
	steps := opts.Steps
	if steps <= 0 {
		steps = MaxSteps
	}
	limitS := opts.LimitS
	if limitS <= 0 {
		limitS = 900
	}
	cwd, err := hands.WorkingDir(ctx)
	if err != nil {
		cwd, _ = os.Getwd()
	}
	contract := ProtocolText(cwd) + ConnectorNote(opts.Extra)
	body := task
	if opts.Protocol {
		body = contract + "\n\n" + task
	}
	used := []string{}
	corrected := false

	for index := 0; index < steps; index++ {
		if stopped(ctx, opts.ShouldStop) {
			return Result{Outcome: "cancelled", Steps: index, Used: used}, nil
		}
		var guard *AnswerGuard
		var progress func(string)
		if opts.Progress != nil {
			guard = NewAnswerGuard(opts.Progress)
			progress = guard.Feed
		}
		result, err := conv.Ask(ctx, body, limitS, progress, opts.ShouldStop)
		if err != nil {
			return Result{}, err
		}
		if result.Outcome != "completed" {
			return Result{Outcome: result.Outcome, Text: result.Text, Seconds: result.Seconds,
				Steps: index, Used: used, Source: result.Source, Limit: result.Limit, Note: result.Note}, nil
		}

		reply := result.Text
		calls := parseAll(reply, opts.Extra)
		if len(calls) == 0 {
			if LooksLikeCall(reply) && !corrected {
				corrected = true
				body = Correction
				continue
			}
			return Result{Outcome: "completed", Text: Answer(reply), Seconds: result.Seconds,
				Steps: index + 1, Used: used, Source: result.Source, Limit: result.Limit}, nil
		}

		batch := calls
		if len(batch) > MaxCallsPerRound {
			batch = batch[:MaxCallsPerRound]
		}
		pairs := []Pair{}
		var asked map[string]any
		for _, call := range batch {
			name := call.Name
			args := call.Arguments
			if args == nil {
				args = map[string]any{}
			}
			info, isBuiltin := Tools[name]
			isExtra := isExtraTool(name, opts.Extra)
			kind := "other"
			if isBuiltin && !isExtra {
				kind = info.Kind
			}
			callID := sysutil.RandID("call_", 5)
			title := TitleFor(name, args)
			emit(map[string]any{
				"sessionUpdate": "tool_call", "toolCallId": callID, "title": title,
				"name": name, "kind": kind, "status": "pending", "rawInput": args,
			})

			if !KnownTool(name, opts.Extra) {
				note := fmt.Sprintf("no such tool: %s", name)
				emit(map[string]any{
					"sessionUpdate": "tool_call_update", "toolCallId": callID,
					"status": "failed", "rawOutput": map[string]any{"error": note},
				})
				pairs = append(pairs, Pair{name, map[string]any{
					"ok": false, "error": note, "tools": sortedToolNames()}})
				used = append(used, name)
				continue
			}

			if name == "update_plan" {
				entries := PlanEntries(args)
				emit(map[string]any{"sessionUpdate": "plan", "entries": entriesToAny(entries)})
				emit(map[string]any{
					"sessionUpdate": "tool_call_update", "toolCallId": callID,
					"status": "completed", "rawOutput": map[string]any{"ok": true, "steps": len(entries)},
				})
				pairs = append(pairs, Pair{name, map[string]any{"ok": true, "note": "the plan is on screen; carry on"}})
				used = append(used, name)
				continue
			}

			allowed := Permission{Allowed: true}
			if !(isBuiltin && !isExtra && info.Kind == "read") {
				if opts.RequestPermission == nil {
					allowed = Permission{Allowed: false}
				} else {
					allowed = opts.RequestPermission(callID, title, kind, args, name)
				}
			}
			if !allowed.Allowed {
				note := RefusalNote(allowed.Note)
				emit(map[string]any{
					"sessionUpdate": "tool_call_update", "toolCallId": callID,
					"status": "failed",
					"content": []any{map[string]any{
						"type":    "content",
						"content": map[string]any{"type": "text", "text": note}}},
				})
				pairs = append(pairs, Pair{name, map[string]any{
					"ok": false, "error": note,
					"hint": "do not retry it; find another way or say what you could not do"}})
				used = append(used, name)
				continue
			}

			pathArg, pathIsStr := args["path"].(string)
			touched := (name == "write_file" || name == "edit_file") && pathIsStr
			var before string
			var hadBefore bool
			if touched {
				before, hadBefore = OldTextOf(ctx, pathArg)
			}
			emit(map[string]any{
				"sessionUpdate": "tool_call_update", "toolCallId": callID, "status": "in_progress"})

			outcome := doTool(ctx, opts.Router, name, args, opts.Extra, opts.ExtraCall)

			var content any
			if touched {
				after, hasAfter := OldTextOf(ctx, pathArg)
				if hasAfter != hadBefore || after != before {
					resolved, _ := hands.Resolve(ctx, pathArg)
					content = []any{map[string]any{
						"type": "diff", "path": resolved,
						"oldText": nilIfAbsent(before, hadBefore),
						"newText": nilIfAbsent(after, hasAfter)}}
				}
			}
			okTool, _ := outcome["ok"].(bool)
			emit(map[string]any{
				"sessionUpdate": "tool_call_update", "toolCallId": callID,
				"status":    map[bool]string{true: "completed", false: "failed"}[okTool],
				"content":   content,
				"rawOutput": outcome,
			})
			used = append(used, name)
			pairs = append(pairs, Pair{name, outcome})

			if name == "ask_t3" && okTool {
				asked = outcome
				break
			}
		}

		if asked != nil {
			req, _ := asked["request"].(map[string]any)
			if req == nil {
				req = map[string]any{}
			}
			return Result{Outcome: "asking", Text: AskingText(req), Seconds: result.Seconds,
				Steps: index + 1, Used: used, Source: result.Source}, nil
		}

		if len(calls) > len(batch) {
			pairs = append(pairs, Pair{"(dropped)", map[string]any{
				"ok": false,
				"error": fmt.Sprintf("%d further calls in that message were not run; up to %d per message",
					len(calls)-len(batch), MaxCallsPerRound)}})
		}
		if len(pairs) > 1 {
			body = ObservationMany(pairs)
		} else {
			body = Observation(pairs[0].Result)
		}
	}

	if stopped(ctx, opts.ShouldStop) {
		return Result{Outcome: "cancelled", Steps: steps, Used: used}, nil
	}
	var progress func(string)
	if opts.Progress != nil {
		progress = NewAnswerGuard(opts.Progress).Feed
	}
	final, err := conv.Ask(ctx,
		body+"\n\nYou have no tool calls left this turn. Answer now with the answer itself and no TOOL line.",
		limitS, progress, opts.ShouldStop)
	if err != nil {
		return Result{}, err
	}
	if final.Outcome != "completed" {
		return Result{Outcome: final.Outcome, Text: final.Text, Seconds: final.Seconds,
			Steps: steps, Used: used, Source: final.Source, Limit: final.Limit, Note: final.Note}, nil
	}
	return Result{Outcome: "max_steps", Text: Answer(final.Text), Seconds: final.Seconds,
		Steps: steps, Used: used, Source: final.Source, Limit: final.Limit}, nil
}

func entriesToAny(entries []PlanEntry) []any {
	out := make([]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, map[string]any{"content": e.Content, "priority": e.Priority, "status": e.Status})
	}
	return out
}

func nilIfAbsent(s string, present bool) any {
	if !present {
		return nil
	}
	return s
}
