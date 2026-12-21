package core

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jayptl-me/handcium-harness/hands"
)

// Native hands: the same file and command tools, asked of the ACP client
// instead of our process. Gated on the capability the client advertises at
// initialize; a refusal falls back to the in-process hands, honestly.

const (
	FSRead      = "fs/read_text_file"
	FSWrite     = "fs/write_text_file"
	TermCreate  = "terminal/create"
	TermOutput  = "terminal/output"
	TermWait    = "terminal/wait_for_exit"
	TermRelease = "terminal/release"
)

// AskTimeout bounds one client ask: an unanswering client reads as incapable.
var AskTimeout = 25 * time.Second

// ClientRequest asks the ACP client one method. It returns the full answer
// (which may carry "error" or "result"), as Python's request does.
type ClientRequest func(method string, params map[string]any, limit time.Duration) (any, error)

// Capabilities reads the client's capability block out of initialize params.
func Capabilities(params map[string]any) map[string]any {
	if params == nil {
		return map[string]any{}
	}
	if caps, isMap := params["clientCapabilities"].(map[string]any); isMap {
		return caps
	}
	return map[string]any{}
}

// Native routes file and terminal calls to the client when it can serve them.
type Native struct {
	Request   ClientRequest
	Caps      map[string]any
	SessionID string
	WorkDir   string
	Log       func(message string)

	FellBack int
	Routed   int
}

// NewNative builds a router. Nil caps become empty; nil log becomes silent.
func NewNative(request ClientRequest, caps map[string]any, sessionID, workdir string, log func(string)) *Native {
	if caps == nil {
		caps = map[string]any{}
	}
	if log == nil {
		log = func(string) {}
	}
	return &Native{Request: request, Caps: caps, SessionID: sessionID,
		WorkDir: workdir, Log: log}
}

// Can reports whether the client advertises a family: read, write, terminal.
func (n *Native) Can(family string) bool {
	fs, _ := n.Caps["fs"].(map[string]any)
	switch family {
	case "read":
		v, _ := fs["readTextFile"].(bool)
		return v
	case "write":
		v, _ := fs["writeTextFile"].(bool)
		return v
	case "terminal":
		v, _ := n.Caps["terminal"].(bool)
		return v
	}
	return false
}

func (n *Native) ask(method string, params map[string]any) (any, bool) {
	if n.Request == nil {
		n.Log(fmt.Sprintf("native %s fell back: no client request wired", method))
		return nil, false
	}
	answer, err := n.Request(method, params, AskTimeout)
	if err != nil {
		n.Log(fmt.Sprintf("native %s fell back: %v", method, err))
		return nil, false
	}
	if m, isMap := answer.(map[string]any); isMap {
		if errValue, hasErr := m["error"]; hasErr && errValue != nil {
			n.Log(fmt.Sprintf("native %s fell back: %v", method, errValue))
			return nil, false
		}
		if result, hasResult := m["result"]; hasResult {
			return result, true
		}
	}
	return answer, true
}

func (n *Native) resolveCtx(ctx context.Context) (context.Context, error) {
	if ctx != nil {
		if _, err := hands.WorkingDir(ctx); err == nil {
			return ctx, nil
		}
	}
	if n.WorkDir == "" {
		return nil, fmt.Errorf("working directory is not set")
	}
	st, err := os.Stat(n.WorkDir)
	if err != nil || !st.IsDir() {
		return nil, fmt.Errorf("working directory %q is not a usable directory", n.WorkDir)
	}
	return hands.WithContext(context.Background(), n.WorkDir, n.SessionID), nil
}

func intArg(args map[string]any, key string, fallback int) int {
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return fallback
}

func isZeroExit(v any) bool {
	switch n := v.(type) {
	case int:
		return n == 0
	case int64:
		return n == 0
	case float64:
		return n == 0
	default:
		return false
	}
}

// ReadFile asks the client for a file, or returns nil to fall back.
func (n *Native) ReadFile(path string, startLine, maxLines int) map[string]any {
	return n.readFile(context.TODO(), path, startLine, maxLines)
}

func (n *Native) readFile(ctx context.Context, path string, startLine, maxLines int) map[string]any {
	if !n.Can("read") {
		return nil
	}
	hctx, err := n.resolveCtx(ctx)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	full, err := hands.ResolveRead(hctx, path)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	got, ok := n.ask(FSRead, map[string]any{
		"sessionId": n.SessionID, "path": full, "line": 1, "limit": 100000,
	})
	if !ok {
		n.FellBack++
		return nil
	}
	m, isMap := got.(map[string]any)
	if !isMap {
		n.FellBack++
		return nil
	}
	content, isStr := m["content"].(string)
	if !isStr {
		n.FellBack++
		return nil
	}
	var lines []string
	if content != "" {
		lines = strings.Split(content, "\n")
		// Python splitlines drops a trailing empty piece; match line counts.
		if len(lines) > 0 && lines[len(lines)-1] == "" && strings.HasSuffix(content, "\n") {
			lines = lines[:len(lines)-1]
		}
	}
	first := startLine - 1
	if first < 0 {
		first = 0
	}
	if maxLines <= 0 {
		maxLines = 2000
	}
	var chunk []string
	if first < len(lines) {
		end := len(lines)
		if maxLines < len(lines)-first {
			end = first + maxLines
		}
		chunk = lines[first:end]
	}
	n.Routed++
	return map[string]any{
		"ok": true, "path": full, "start_line": first + 1,
		"lines": len(chunk), "total_lines": len(lines),
		"content": strings.Join(chunk, "\n"), "routed": "client fs",
	}
}

// WriteFile asks the client to write a file, or returns nil to fall back.
func (n *Native) WriteFile(path, content string) map[string]any {
	return n.writeFile(context.TODO(), path, content)
}

func (n *Native) writeFile(ctx context.Context, path, content string) map[string]any {
	if !n.Can("write") {
		return nil
	}
	hctx, err := n.resolveCtx(ctx)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	full, err := hands.Resolve(hctx, path)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	_, ok := n.ask(FSWrite, map[string]any{
		"sessionId": n.SessionID, "path": full, "content": content,
	})
	if !ok {
		n.FellBack++
		return nil
	}
	n.Routed++
	return map[string]any{
		"ok": true, "path": full, "bytes": len(content), "routed": "client fs",
	}
}

// RunCommand asks the client's terminal to run one command, or nil to fall
// back. timeoutS is accepted for parity; each ask is bounded by AskTimeout.
func (n *Native) RunCommand(command string, timeoutS float64) map[string]any {
	return n.runCommand(context.TODO(), command, timeoutS)
}

func (n *Native) runCommand(ctx context.Context, command string, timeoutS float64) map[string]any {
	_ = timeoutS
	if !n.Can("terminal") {
		return nil
	}
	hctx, err := n.resolveCtx(ctx)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	if refused := hands.CheckCommand(hctx, command); refused != nil {
		return refused
	}
	cwd, err := hands.WorkingDir(hctx)
	if err != nil || cwd == "" {
		cwd = n.WorkDir
	}
	made, ok := n.ask(TermCreate, map[string]any{
		"sessionId": n.SessionID, "command": command, "args": []any{},
		"cwd": cwd, "env": []any{}, "outputByteLimit": 200000,
	})
	if !ok {
		n.FellBack++
		return nil
	}
	madeMap, _ := made.(map[string]any)
	tid := ""
	if madeMap != nil {
		if s, isStr := madeMap["terminalId"].(string); isStr {
			tid = s
		}
	}
	if tid == "" {
		n.FellBack++
		return nil
	}
	var exitCode any
	var out any
	var outOK bool
	func() {
		defer func() { _, _ = n.ask(TermRelease, map[string]any{"sessionId": n.SessionID, "terminalId": tid}) }()
		if done, doneOK := n.ask(TermWait, map[string]any{"sessionId": n.SessionID, "terminalId": tid}); doneOK {
			if dm, isMap := done.(map[string]any); isMap {
				exitCode = dm["exitCode"]
			}
		}
		out, outOK = n.ask(TermOutput, map[string]any{"sessionId": n.SessionID, "terminalId": tid})
	}()
	if !outOK {
		n.FellBack++
		return nil
	}
	outMap, isMap := out.(map[string]any)
	if !isMap {
		n.FellBack++
		return nil
	}
	n.Routed++
	output, _ := outMap["output"].(string)
	truncated, _ := outMap["truncated"].(bool)
	return map[string]any{
		"ok": isZeroExit(exitCode), "command": command, "exit_code": exitCode,
		"stdout": output, "truncated": truncated, "routed": "client terminal",
	}
}

// RoutedNames are the tool names this router can serve.
var RoutedNames = map[string]string{
	"read_file": "read_file", "write_file": "write_file", "run_command": "run_command",
}

// Call routes one tool call to the client, or returns nil so the caller uses
// the in-process hands.
func (n *Native) Call(name string, arguments map[string]any) map[string]any {
	return n.CallContext(context.TODO(), name, arguments)
}

// CallContext routes one tool call to the client using ctx for hands
// confinement checks, or returns nil so the caller uses the in-process hands.
func (n *Native) CallContext(ctx context.Context, name string, arguments map[string]any) map[string]any {
	if _, ok := RoutedNames[name]; !ok {
		return nil
	}
	args := arguments
	if args == nil {
		args = map[string]any{}
	}
	switch name {
	case "read_file":
		path, _ := args["path"].(string)
		return n.readFile(ctx, path, intArg(args, "start_line", 1), intArg(args, "max_lines", 2000))
	case "write_file":
		path, _ := args["path"].(string)
		content, _ := args["content"].(string)
		return n.writeFile(ctx, path, content)
	default:
		command, _ := args["command"].(string)
		timeout := 100.0
		if v, isNum := args["timeout_s"].(float64); isNum {
			timeout = v
		}
		return n.runCommand(ctx, command, timeout)
	}
}

// Summary counts routed and fell-back calls for the turn summary.
func (n *Native) Summary() string {
	if n.Routed == 0 && n.FellBack == 0 {
		return ""
	}
	return fmt.Sprintf("%d call(s) through the client, %d fell back to this process",
		n.Routed, n.FellBack)
}
