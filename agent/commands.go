package agent

import (
	"strings"
	"unicode"
)

// Slash commands: the things handled before the brain, so a local command
// (/read, /build, /status, /help) never costs a model call, and an unknown
// /foo goes to the chat exactly as typed. Port of dia-agent/commands.py;
// core may replace it wholesale via Server.Commands.

const planPrefix = "Produce a plan and change nothing. Do not write files, do not run commands, do not start work. Read whatever you need first, then answer with the plan: the steps, the files each step touches, and what would make you stop. End by asking for a go-ahead.\n\nThe task to plan:\n"

type commandSpec struct {
	name, description, hint string
}

var commandSpecs = []commandSpec{
	{"plan", "Think it through and return a plan, changing nothing", "what to plan"},
	{"build", "Switch this session to Build: read, write and run", ""},
	{"read", "Switch this session to Read only: nothing written or run", ""},
	{"goal", "Set or show this thread's standing goal", "the goal, or clear"},
	{"compact", "Summarise this chat into a new one, so a long thread stays usable", ""},
	{"delete-chat", "Delete the web chats this session opened, and only those", ""},
	{"status", "What the harness is doing right now, without asking the model", ""},
	{"help", "List the commands", ""},
}

// CmdResult is one handled command: exactly one of Reply (final answer),
// Compact (run compaction), Delete (delete own chats), or Prompt (rewritten task) is set.
type CmdResult struct {
	Reply   string
	Prompt  string
	Compact bool
	Delete  bool
	Handled string
}

// CmdsIface is the slash-command seam (core commands).
type CmdsIface interface {
	Available() []map[string]any
	Handle(text, mode string, switchMode func(string), statusText func() string, goalText string, setGoal func(string)) *CmdResult
}

type defaultCommands struct{}

// Available is the wire form for available_commands_update.
func (defaultCommands) Available() []map[string]any {
	out := []map[string]any{}
	for _, c := range commandSpecs {
		out = append(out, map[string]any{
			"name": c.name, "description": c.description,
			"input": map[string]any{"type": "text", "hint": c.hint},
		})
	}
	return out
}

func parseSlash(text string) (string, string, bool) {
	stripped := strings.TrimLeftFunc(text, unicode.IsSpace)
	if !strings.HasPrefix(stripped, "/") {
		return "", "", false
	}
	rest := stripped[1:]
	name := rest
	arg := ""
	if i := strings.IndexFunc(rest, unicode.IsSpace); i >= 0 {
		name, arg = rest[:i], strings.TrimSpace(rest[i:])
	}
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return "", "", false
	}
	return "/" + name, arg, true
}

// Handle returns nil to pass the text through unchanged.
func (defaultCommands) Handle(text, mode string, switchMode func(string), statusText func() string, goalText string, setGoal func(string)) *CmdResult {
	name, rest, ok := parseSlash(text)
	if !ok {
		return nil
	}
	reply := func(s string) *CmdResult { return &CmdResult{Reply: s, Handled: name} }

	switch name {
	case "/help":
		lines := []string{"", "The commands this session understands:", ""}
		for _, c := range commandSpecs {
			// Python pads the name to 8 via %-8s on "/name".
			padded := "/" + c.name
			for len(padded) < 8 {
				padded += " "
			}
			line := "  " + padded + c.description
			if c.hint != "" {
				line += ": " + c.hint
			}
			lines = append(lines, line)
		}
		lines = append(lines, "", "Anything else beginning with / is sent to the chat as typed.", "")
		return reply(strings.Join(lines, "\n"))
	case "/read", "/build":
		want := name[1:]
		if rest != "" {
			return reply("_(" + name + " takes no arguments, so '" + rest + "' was ignored)_")
		}
		if switchMode != nil {
			switchMode(want)
		}
		if want == "read" {
			return reply("_(this session is now **Read only**: nothing will be written or run until you switch it back, in the picker or with /build)_")
		}
		return reply("_(this session is now **Build**: writes and commands are available again, and each one still asks first)_")
	case "/goal":
		if rest == "" {
			if goalText != "" {
				return reply("_(standing goal: **" + goalText + "**)_")
			}
			return reply("_(no standing goal in this thread. `/goal <what you want>` sets one; it is repeated to the chat on every turn)_")
		}
		if strings.EqualFold(rest, "clear") {
			if goalText == "" {
				return reply("_(there was no goal to clear)_")
			}
			if setGoal != nil {
				setGoal("")
			}
			return reply("_(goal cleared)_")
		}
		if setGoal != nil {
			setGoal(rest)
		}
		return reply("_(standing goal set: **" + rest + "**. It rides along with every turn until you `/goal clear` it.)_")
	case "/status":
		r := ""
		if statusText != nil {
			r = statusText()
		}
		if goalText != "" && strings.HasSuffix(r, ")_") {
			r = r[:len(r)-2] + " · goal: " + goalText + ")_"
		}
		return reply(r)
	case "/compact":
		if rest != "" {
			return reply("_(/compact takes no arguments)_")
		}
		return &CmdResult{Compact: true, Handled: name}
	case "/delete-chat":
		if rest != "" {
			return reply("_(/delete-chat takes no arguments)_")
		}
		return &CmdResult{Delete: true, Handled: name}
	case "/plan":
		if rest == "" {
			return reply("_(tell me what to plan: `/plan <the task>`)_")
		}
		return &CmdResult{Prompt: planPrefix + rest, Handled: name}
	}
	return nil
}
