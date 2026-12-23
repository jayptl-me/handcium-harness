// Package mcpclient is an MCP-over-stdio client: start a server, handshake,
// list its tools, call one. Port of dia-agent/mcp.py.
//
// Wired into the agent turn loop through cmd/handcium/wire.go (NewPool) as
// ungated extra tools: the loop permission gate covers edit/execute kinds
// only, and connector tools arrive as kind "other".
// Calls are serialised, one in flight.
package mcpclient

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

// Protocol is the MCP revision this client speaks.
const Protocol = "2024-11-05"

// ClientInfo identifies this client to servers.
var ClientInfo = map[string]any{"name": "handcium", "version": "0.0.3"}

// Error is a server that cannot be reached, or answered with an error.
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

// Server is one MCP server over stdio.
type Server struct {
	Name    string
	Command string
	Args    []string
	Env     map[string]string
	Timeout time.Duration

	cmd        *exec.Cmd
	stdin      io.WriteCloser
	mu         sync.Mutex
	callMu     sync.Mutex
	writeMu    sync.Mutex
	lines      chan string
	stopReader chan struct{}
	readerDone chan struct{}
	nextID     int
	ServerInfo map[string]any
}

// NewServer builds a server handle. Timeout 0 means 20 s.
func NewServer(name, command string, args []string, env map[string]string, timeout time.Duration) *Server {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	if env == nil {
		env = map[string]string{}
	}
	return &Server{Name: name, Command: command, Args: args, Env: env, Timeout: timeout,
		lines: make(chan string, 64), ServerInfo: map[string]any{}}
}

func (s *Server) running() bool { return s.cmd != nil }

// Start launches the server and handshakes. Idempotent.
func (s *Server) Start() error {
	s.mu.Lock()
	if s.running() {
		s.mu.Unlock()
		return nil
	}
	cmd := exec.Command(s.Command, s.Args...)
	cmd.Env = serverEnv(os.Environ(), s.Env)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		s.mu.Unlock()
		return &Error{Msg: fmt.Sprintf("%s: cannot start %q: %v", s.Name, s.Command, err)}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		s.mu.Unlock()
		return &Error{Msg: fmt.Sprintf("%s: cannot start %q: %v", s.Name, s.Command, err)}
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		s.mu.Unlock()
		return &Error{Msg: fmt.Sprintf("%s: cannot start %q: %v", s.Name, s.Command, err)}
	}
	lines := make(chan string, 64)
	stopReader := make(chan struct{})
	readerDone := make(chan struct{})
	s.cmd = cmd
	s.stdin = stdin
	s.lines = lines
	s.stopReader = stopReader
	s.readerDone = readerDone
	// One reader goroutine: a buffered stream defeats select-style reads,
	// and the goroutine gives a definite end-of-stream (closed channel).
	go func() {
		defer close(readerDone)
		defer close(lines)
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
		stopped := false
		for scanner.Scan() {
			if stopped {
				continue
			}
			line := scanner.Text()
			select {
			case lines <- line:
			case <-stopReader:
				stopped = true
			}
		}
	}()
	s.mu.Unlock()
	if _, err := s.Initialize(); err != nil {
		s.Close()
		return err
	}
	return nil
}

// serverEnv never passes this program's own settings or keys on by accident: a
// server gets what a program needs to run, plus what its own entry names.
func serverEnv(parent []string, explicit map[string]string) []string {
	allowed := map[string]bool{
		"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true,
		"USERPROFILE": true, "SYSTEMROOT": true, "SYSTEMDRIVE": true, "WINDIR": true,
		"COMSPEC": true, "PATHEXT": true, "PROGRAMFILES": true, "PROGRAMDATA": true,
		"TMPDIR": true, "TEMP": true, "TMP": true, "LANG": true, "TZ": true,
		"APPDATA": true, "LOCALAPPDATA": true,
		"XDG_CONFIG_HOME": true, "XDG_CACHE_HOME": true, "XDG_DATA_HOME": true,
	}
	base := []string{}
	for _, kv := range parent {
		key, _, _ := strings.Cut(kv, "=")
		if up := strings.ToUpper(key); allowed[up] || strings.HasPrefix(up, "LC_") {
			base = append(base, kv)
		}
	}
	return mergeEnv(base, explicit)
}

func mergeEnv(base []string, overrides map[string]string) []string {
	merged := make(map[string]string, len(base)+len(overrides))
	for _, kv := range base {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		merged[k] = v
	}
	for k, v := range overrides {
		if k == "" {
			continue
		}
		merged[k] = v
	}
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys))
	for _, k := range keys {
		env = append(env, k+"="+merged[k])
	}
	return env
}

// Close stops the server: stdin closed, a short grace, then kill.
func (s *Server) Close() {
	s.mu.Lock()
	if !s.running() {
		s.mu.Unlock()
		return
	}
	cmd := s.cmd
	stdin := s.stdin
	stopReader := s.stopReader
	s.cmd = nil
	s.stdin = nil
	s.lines = nil
	s.stopReader = nil
	s.readerDone = nil
	s.mu.Unlock()

	if stopReader != nil {
		close(stopReader)
	}
	if stdin != nil {
		_ = stdin.Close()
	}

	// One grace deadline, then kill — and never await anything after the
	// kill. cmd.Wait itself cannot return while a grandchild holds stdout
	// open (the pipe stays unread), and readerDone firing only means
	// stdout closed, not that the process died: a process that closed
	// stdout but stays alive must still wait out the deadline and be
	// killed, not leaked. Close is therefore bounded by the deadline in
	// every case; the Wait goroutine may outlive Close in the
	// grandchild case (buffered channel, reaps the child when the pipe
	// eventually closes), and the reader goroutine drains until the pipe
	// closes — one goroutine + one fd per such Close until then.
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// write serialises whole lines under writeMu so a concurrent Notify can
// never interleave bytes into a Request's line (callMu serialises
// Requests, but Notify bypasses it by design — it must not block behind a
// read). The pipe write itself can block on a full pipe; writeMu is
// dedicated to writes and Close never takes it (Close captures and closes
// stdin under mu), so a blocked write can never wedge Close.
func (s *Server) write(message map[string]any) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	stdin := s.stdin
	running := s.running()
	s.mu.Unlock()
	if !running || stdin == nil {
		return &Error{Msg: fmt.Sprintf("%s: not running", s.Name)}
	}
	if _, err := stdin.Write(append(data, '\n')); err != nil {
		return &Error{Msg: fmt.Sprintf("%s: the server stopped accepting input (%v)", s.Name, err)}
	}
	return nil
}

func (s *Server) readResult(wantID int) (map[string]any, error) {
	s.mu.Lock()
	if !s.running() || s.lines == nil {
		s.mu.Unlock()
		return nil, &Error{Msg: fmt.Sprintf("%s: not running", s.Name)}
	}
	lines := s.lines
	s.mu.Unlock()
	deadline := time.NewTimer(s.Timeout)
	defer deadline.Stop()
	for {
		select {
		case <-deadline.C:
			return nil, &Error{Msg: fmt.Sprintf("%s: no answer within %gs", s.Name, s.Timeout.Seconds())}
		case line, open := <-lines:
			if !open {
				return nil, &Error{Msg: fmt.Sprintf("%s: the server exited before answering", s.Name)}
			}
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var message map[string]any
			if err := json.Unmarshal([]byte(line), &message); err != nil {
				continue // a log line is not an answer
			}
			idFloat, isNum := message["id"].(float64)
			if !isNum || int(idFloat) != wantID {
				continue
			}
			if rawErr, hasErr := message["error"]; hasErr && rawErr != nil {
				if m, isMap := rawErr.(map[string]any); isMap {
					if msg, isStr := m["message"].(string); isStr && msg != "" {
						return nil, &Error{Msg: fmt.Sprintf("%s: %s", s.Name, msg)}
					}
				}
				return nil, &Error{Msg: fmt.Sprintf("%s: %v", s.Name, rawErr)}
			}
			if result, isMap := message["result"].(map[string]any); isMap {
				return result, nil
			}
			return map[string]any{}, nil
		}
	}
}

// Request is one serialised JSON-RPC call: one request in flight at a time.
// callMu serialises calls; mu guards only the mutable fields, captured
// under it and released before any blocking IO, so Close can detach and
// kill mid-request instead of queueing behind the read deadline.
func (s *Server) Request(method string, params map[string]any) (map[string]any, error) {
	s.callMu.Lock()
	defer s.callMu.Unlock()
	if params == nil {
		params = map[string]any{}
	}
	s.mu.Lock()
	if !s.running() {
		s.mu.Unlock()
		return nil, &Error{Msg: fmt.Sprintf("%s: not running", s.Name)}
	}
	s.nextID++
	rid := s.nextID
	s.mu.Unlock()
	if err := s.write(map[string]any{"jsonrpc": "2.0", "id": rid, "method": method, "params": params}); err != nil {
		return nil, err
	}
	return s.readResult(rid)
}

// Notify sends a notification (no id, no answer expected).
func (s *Server) Notify(method string, params map[string]any) error {
	if params == nil {
		params = map[string]any{}
	}
	return s.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

// Initialize handshakes and sends notifications/initialized.
func (s *Server) Initialize() (map[string]any, error) {
	result, err := s.Request("initialize", map[string]any{
		"protocolVersion": Protocol,
		"capabilities":    map[string]any{},
		"clientInfo":      ClientInfo,
	})
	if err != nil {
		return nil, err
	}
	if err := s.Notify("notifications/initialized", nil); err != nil {
		return nil, err
	}
	if info, isMap := result["serverInfo"].(map[string]any); isMap {
		s.ServerInfo = info
	}
	return result, nil
}

// Tools returns every tool the server offers, as its tools/list returned.
func (s *Server) Tools() ([]map[string]any, error) {
	result, err := s.Request("tools/list", nil)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	if list, isList := result["tools"].([]any); isList {
		for _, item := range list {
			if m, isMap := item.(map[string]any); isMap {
				out = append(out, m)
			}
		}
	}
	return out, nil
}

// Call invokes one tool and returns its text. An isError result is an error.
func (s *Server) Call(name string, arguments map[string]any) (string, error) {
	if arguments == nil {
		arguments = map[string]any{}
	}
	result, err := s.Request("tools/call", map[string]any{"name": name, "arguments": arguments})
	if err != nil {
		return "", err
	}
	parts := []string{}
	if content, isList := result["content"].([]any); isList {
		for _, item := range content {
			if m, isMap := item.(map[string]any); isMap {
				if m["type"] == "text" {
					if text, isStr := m["text"].(string); isStr && text != "" {
						parts = append(parts, text)
					}
				}
			}
		}
	}
	text := strings.Join(parts, "\n")
	if isErr, _ := result["isError"].(bool); isErr {
		msg := text
		if msg == "" {
			msg = "the server reported an error"
		}
		return "", &Error{Msg: fmt.Sprintf("%s.%s: %s", s.Name, name, msg)}
	}
	return text, nil
}

// Pool is every server T3 configured for this session, started once. A
// server that fails to start is recorded in Broken and left out, never
// raised: one broken connector must not cost the whole turn.
type Pool struct {
	Servers []*Server
	Log     func(message string)
	Tools   []map[string]any
	Broken  map[string]string
}

// NewPool builds a pool over already-created servers.
func NewPool(servers []*Server, log func(string)) *Pool {
	if log == nil {
		log = func(string) {}
	}
	return &Pool{Servers: servers, Log: log, Tools: []map[string]any{}, Broken: map[string]string{}}
}

// Start starts each server and collects its tools, tagged with its name.
func (p *Pool) Start() *Pool {
	for _, server := range p.Servers {
		if err := server.Start(); err != nil {
			p.Broken[server.Name] = err.Error()
			p.Log(fmt.Sprintf("mcp %s unavailable: %v", server.Name, err))
			server.Close()
			continue
		}
		tools, err := server.Tools()
		if err != nil {
			p.Broken[server.Name] = err.Error()
			p.Log(fmt.Sprintf("mcp %s unavailable: %v", server.Name, err))
			server.Close()
			continue
		}
		for _, tool := range tools {
			item := make(map[string]any, len(tool)+1)
			for k, v := range tool {
				item[k] = v
			}
			item["server"] = server.Name
			p.Tools = append(p.Tools, item)
		}
	}
	return p
}

// Names lists every collected tool name in order.
func (p *Pool) Names() []string {
	out := make([]string, 0, len(p.Tools))
	for _, t := range p.Tools {
		if name, ok := t["name"].(string); ok {
			out = append(out, name)
		} else {
			out = append(out, "")
		}
	}
	return out
}

// Call routes a tool call to the server that offered it.
func (p *Pool) Call(name string, arguments map[string]any) (string, error) {
	for _, server := range p.Servers {
		for _, tool := range p.Tools {
			if tool["name"] == name && tool["server"] == server.Name {
				return server.Call(name, arguments)
			}
		}
	}
	return "", &Error{Msg: fmt.Sprintf("no MCP tool named %q", name)}
}

// Close stops every server.
func (p *Pool) Close() {
	for _, server := range p.Servers {
		server.Close()
	}
}

// ServersFrom turns ACP's mcpServers list into Server objects. Unknown
// shapes are skipped, never guessed. Env arrives either as a map or as a
// list of {name, value} pairs — the shape that bites if read naively.
func ServersFrom(params map[string]any, timeout time.Duration) []*Server {
	out := []*Server{}
	if params == nil {
		return out
	}
	rawList, _ := params["mcpServers"].([]any)
	for _, rawEntry := range rawList {
		entry, isMap := rawEntry.(map[string]any)
		if !isMap {
			continue
		}
		command, _ := entry["command"].(string)
		if command == "" {
			continue
		}
		env := map[string]string{}
		switch rawEnv := entry["env"].(type) {
		case []any:
			for _, rawPair := range rawEnv {
				if pair, isMap := rawPair.(map[string]any); isMap {
					if name, isStr := pair["name"].(string); isStr && name != "" {
						value, _ := pair["value"].(string)
						env[name] = value
					}
				}
			}
		case map[string]any:
			for k, v := range rawEnv {
				if s, isStr := v.(string); isStr {
					env[k] = s
				} else {
					env[k] = fmt.Sprint(v)
				}
			}
		}
		args := []string{}
		if rawArgs, isList := entry["args"].([]any); isList {
			for _, a := range rawArgs {
				args = append(args, fmt.Sprint(a))
			}
		}
		name, _ := entry["name"].(string)
		if name == "" {
			name = command
		}
		out = append(out, NewServer(name, command, args, env, timeout))
	}
	return out
}
