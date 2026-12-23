package mcpclient

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// The wire is proved against a fake server this test starts itself, by
// re-executing the test binary as the server process.

func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	runFakeServer()
	os.Exit(0)
}

func runFakeServer() {
	mode := os.Getenv("MCP_TEST_MODE")
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	out := bufio.NewWriter(os.Stdout)
	defer out.Flush()
	enc := func(v map[string]any) {
		data, _ := json.Marshal(v)
		out.Write(data)
		out.WriteByte('\n')
		out.Flush()
	}
	for in.Scan() {
		var msg map[string]any
		if err := json.Unmarshal(in.Bytes(), &msg); err != nil {
			continue
		}
		method, _ := msg["method"].(string)
		id := msg["id"]
		params, _ := msg["params"].(map[string]any)
		switch method {
		case "initialize":
			enc(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{
				"protocolVersion": Protocol,
				"serverInfo":      map[string]any{"name": "fake", "version": "1"},
			}})
			if mode == "chatty" || mode == "chatty_hang" {
				for i := 0; i < 100; i++ {
					fmt.Fprintf(out, "chatty log line %d\n", i)
				}
				out.Flush()
				if mode == "chatty_hang" {
					time.Sleep(30 * time.Second)
					return
				}
			}
		case "notifications/initialized":
			// no reply, by design
		case "notifications/ping":
			// no reply, by design
		case "tools/list":
			if mode == "tools_list_error" {
				enc(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{
					"code": -32000, "message": "list failed",
				}})
				continue
			}
			enc(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{
				"tools": []any{
					map[string]any{"name": "echo", "description": "echo text",
						"inputSchema": map[string]any{"type": "object"}},
				},
			}})
		case "tools/call":
			name, _ := params["name"].(string)
			args, _ := params["arguments"].(map[string]any)
			text, _ := args["text"].(string)
			if name == "env" {
				raw, _ := json.Marshal(os.Environ())
				enc(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{
					"content": []any{map[string]any{"type": "text", "text": string(raw)}},
				}})
				continue
			}
			if name == "boom" {
				enc(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "it broke"}},
					"isError": true,
				}})
				continue
			}
			enc(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{
				"content": []any{map[string]any{"type": "text", "text": "echo:" + text}},
			}})
		default:
			switch mode {
			case "null_error":
				enc(map[string]any{
					"jsonrpc": "2.0",
					"id":      id,
					"error":   nil,
					"result":  map[string]any{"ok": true},
				})
			case "timeout":
				time.Sleep(5 * time.Second)
			case "early_exit":
				return
			case "non_map_result":
				enc(map[string]any{"jsonrpc": "2.0", "id": id, "result": "scalar-result"})
			case "rpc_error_non_map":
				enc(map[string]any{"jsonrpc": "2.0", "id": id, "error": "plain error string"})
			default:
				enc(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{
					"code": -32601, "message": "unknown method",
				}})
			}
		}
	}
}

func fakeServerWithMode(t *testing.T, mode string, timeout time.Duration) *Server {
	t.Helper()
	env := map[string]string{"GO_WANT_HELPER_PROCESS": "1"}
	if mode != "" {
		env["MCP_TEST_MODE"] = mode
	}
	s := NewServer("fake", os.Args[0],
		[]string{"-test.run=TestHelperProcess"},
		env,
		timeout)
	if err := s.Start(); err != nil {
		t.Fatalf("start(%s): %v", mode, err)
	}
	t.Cleanup(s.Close)
	return s
}

func fakeServer(t *testing.T) *Server {
	t.Helper()
	return fakeServerWithMode(t, "", 10*time.Second)
}

func TestHandshakeListCall(t *testing.T) {
	s := fakeServer(t)
	if name, _ := s.ServerInfo["name"].(string); name != "fake" {
		t.Fatalf("serverInfo = %v", s.ServerInfo)
	}
	tools, err := s.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if len(tools) != 1 || tools[0]["name"] != "echo" {
		t.Fatalf("tools = %v", tools)
	}
	text, err := s.Call("echo", map[string]any{"text": "hello"})
	if err != nil || text != "echo:hello" {
		t.Fatalf("call = %q %v", text, err)
	}
	// An isError result is an error, not an answer.
	if _, err := s.Call("boom", nil); err == nil || !strings.Contains(err.Error(), "it broke") {
		t.Fatalf("boom err = %v", err)
	}
}

func TestStartFailureIsAnError(t *testing.T) {
	s := NewServer("nope", "/nonexistent/definitely-not-a-binary-xyz", nil, nil, time.Second)
	if err := s.Start(); err == nil || !strings.Contains(err.Error(), "cannot start") {
		t.Fatalf("start err = %v", err)
	}
}

func TestPoolRecordsBrokenServers(t *testing.T) {
	good := NewServer("fake", os.Args[0],
		[]string{"-test.run=TestHelperProcess"},
		map[string]string{"GO_WANT_HELPER_PROCESS": "1"}, 10*time.Second)
	bad := NewServer("bad", "/nonexistent/definitely-not-a-binary-xyz", nil, nil, time.Second)
	pool := NewPool([]*Server{good, bad}, nil)
	pool.Start()
	defer pool.Close()
	if len(pool.Broken) != 1 || pool.Broken["bad"] == "" {
		t.Fatalf("broken = %v", pool.Broken)
	}
	names := pool.Names()
	if len(names) != 1 || names[0] != "echo" {
		t.Fatalf("names = %v", names)
	}
	text, err := pool.Call("echo", map[string]any{"text": "pool"})
	if err != nil || text != "echo:pool" {
		t.Fatalf("pool call = %q %v", text, err)
	}
	if _, err := pool.Call("nosuchtool", nil); err == nil {
		t.Fatal("unknown tool must error")
	}
}

func TestServersFromEnvShapes(t *testing.T) {
	params := map[string]any{
		"mcpServers": []any{
			map[string]any{
				"name": "srv", "command": "srv-bin", "args": []any{"--flag"},
				"env": []any{
					map[string]any{"name": "A", "value": "1"},
					map[string]any{"name": "B", "value": "2"},
				},
			},
			map[string]any{"command": "plain", "env": map[string]any{"C": "3"}},
			map[string]any{"name": "skip-me"}, // no command: skipped
			"not-a-map",
		},
	}
	servers := ServersFrom(params, 5*time.Second)
	if len(servers) != 2 {
		t.Fatalf("servers = %d want 2", len(servers))
	}
	if servers[0].Name != "srv" || servers[0].Env["A"] != "1" || servers[0].Env["B"] != "2" {
		t.Fatalf("srv = %+v env=%v", servers[0], servers[0].Env)
	}
	if servers[1].Name != "plain" || servers[1].Env["C"] != "3" {
		t.Fatalf("plain = %+v env=%v", servers[1], servers[1].Env)
	}
	if len(servers[0].Args) != 1 || servers[0].Args[0] != "--flag" {
		t.Fatalf("args = %v", servers[0].Args)
	}
}

func TestNullErrorIgnored(t *testing.T) {
	s := fakeServerWithMode(t, "null_error", 5*time.Second)
	res, err := s.Request("custom/null_err", nil)
	if err != nil {
		t.Fatalf("Request with error:null failed: %v", err)
	}
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("res = %v, want ok=true", res)
	}
}

func TestChattyCloseDoesNotLeakOrRace(t *testing.T) {
	s := fakeServerWithMode(t, "chatty", 5*time.Second)
	s.mu.Lock()
	readerDone := s.readerDone
	s.mu.Unlock()
	// Allow the fake server to emit >64 lines and fill the lines channel buffer.
	time.Sleep(100 * time.Millisecond)

	closed := make(chan struct{})
	go func() {
		s.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close() deadlocked on chatty server")
	}
	// The reader may still be draining just after Close returns; it must
	// exit promptly, not leak.
	select {
	case <-readerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("reader goroutine did not exit after Close() returned")
	}
}

func TestCloseKillsUnresponsiveChattyServer(t *testing.T) {
	s := fakeServerWithMode(t, "chatty_hang", 5*time.Second)
	s.mu.Lock()
	readerDone := s.readerDone
	s.mu.Unlock()
	time.Sleep(100 * time.Millisecond)

	start := time.Now()
	closed := make(chan struct{})
	go func() {
		s.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close() deadlocked on unresponsive chatty server")
	}
	if elapsed := time.Since(start); elapsed < 1800*time.Millisecond {
		t.Fatalf("Close() returned too early (%v); expected ~2s grace window", elapsed)
	}
	select {
	case <-readerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("reader goroutine did not exit after Close() returned")
	}
}

// A server whose grandchild inherits stdout: Wait cannot return until the
// pipe closes, so Close must give up awaiting Wait after the kill instead
// of hanging forever. (Port hardening beyond PR45 text; see RECEIPT.)
func TestCloseReturnsDespitePipeHoldingGrandchild(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("needs /bin/sh")
	}
	s := NewServer("grandchild", "/bin/sh",
		[]string{"-c", "printf '%s\\n' '{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":\"2024-11-05\",\"serverInfo\":{\"name\":\"gc\",\"version\":\"1\"}}}'; sleep 25 &\ncat\n"},
		map[string]string{}, 5*time.Second)
	if err := s.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	start := time.Now()
	closed := make(chan struct{})
	go func() {
		s.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(8 * time.Second):
		t.Fatal("Close() hung with a pipe-holding grandchild")
	}
	if elapsed := time.Since(start); elapsed > 6*time.Second {
		t.Fatalf("Close() took %v; expected the ~2s grace then kill, no unbounded Wait", elapsed)
	}
}

// A server that answers the handshake, then closes stdout but stays
// alive: readerDone fires at once, but the process must still be killed
// by the deadline, not leaked.
func TestCloseKillsProcessThatClosedStdout(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("needs /bin/sh")
	}
	s := NewServer("eof-alive", "/bin/sh",
		[]string{"-c", "printf '%s\\n' '{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":\"2024-11-05\",\"serverInfo\":{\"name\":\"eof\",\"version\":\"1\"}}}'; exec 1>&-; sleep 25\n"},
		map[string]string{}, 5*time.Second)
	if err := s.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer s.Close()
	pid := s.cmd.Process.Pid
	start := time.Now()
	closed := make(chan struct{})
	go func() {
		s.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(8 * time.Second):
		t.Fatal("Close() hung on stdout-closed-but-alive server")
	}
	if elapsed := time.Since(start); elapsed > 6*time.Second {
		t.Fatalf("Close() took %v; expected ~2s grace then kill", elapsed)
	}
	if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); err == nil {
		t.Fatalf("process %d still alive after Close returned (leaked)", pid)
	}
}

// recordingWriter is a fake stdin that delivers each Write in two halves
// with a yield between them, recording every delivered piece separately.
// A partial-write pipe (or an artificial one like this) exposes
// unsynchronised concurrent writers: pieces of two lines interleave.
// writeMu must serialise whole lines so this never happens.
type recordingWriter struct {
	mu     sync.Mutex
	chunks [][]byte
}

func (w *recordingWriter) Write(p []byte) (int, error) {
	half := len(p) / 2
	first := append([]byte(nil), p[:half]...)
	rest := append([]byte(nil), p[half:]...)
	w.mu.Lock()
	w.chunks = append(w.chunks, first)
	w.mu.Unlock()
	time.Sleep(time.Millisecond) // yield: let another writer interleave
	w.mu.Lock()
	w.chunks = append(w.chunks, rest)
	w.mu.Unlock()
	return len(p), nil
}

func (w *recordingWriter) Close() error { return nil }

func (w *recordingWriter) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.chunks)
}

func (w *recordingWriter) snapshot() [][]byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([][]byte, len(w.chunks))
	copy(out, w.chunks)
	return out
}

// wholeLines: writeMu must serialise every write so concurrent Notify and
// Request never interleave bytes into a partial line. (Round-4 review:
// removing writeMu must fail this test.)
func TestWriteWholeLinesUnderConcurrentNotify(t *testing.T) {
	s := NewServer("rec", "unused", nil, nil, 5*time.Second)
	rec := &recordingWriter{}
	s.stdin = rec
	// write requires a running server; an unstarted exec.Cmd suffices
	// (only its non-nil identity is consulted).
	s.cmd = exec.Command("true")
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				_ = s.Notify("notifications/ping", map[string]any{"n": g*1000 + j})
			}
		}(g)
	}
	wg.Wait()
	chunks := rec.snapshot()
	// Each write delivers 2 half-chunks; pairs must reassemble into whole
	// JSON lines. If writeMu is removed, halves of concurrent lines
	// interleave and reassembly fails immediately.
	if len(chunks) != 200 {
		t.Fatalf("recorded %d half-chunks, want 200 (100 writes x 2)", len(chunks))
	}
	for i := 0; i < len(chunks); i += 2 {
		line := append(append([]byte(nil), chunks[i]...), chunks[i+1]...)
		var m map[string]any
		if err := json.Unmarshal(line, &m); err != nil {
			t.Fatalf("reassembled line %d/%d is not whole JSON: %v (%q)", i/2, len(chunks)/2, err, string(line))
		}
		if !strings.HasSuffix(string(line), "\n") {
			t.Fatalf("reassembled line %d/%d missing trailing newline: %q", i/2, len(chunks)/2, string(line))
		}
	}
}

// Close behind a blocked writer: a server that never reads stdin fills
// the pipe; a large Notify blocks in Write. Close must still return
// promptly (it never takes writeMu) and the writer must unwind with an
// error once stdin closes. (Round-4 review: the mu-across-Write mutant
// hangs Close here.)
func TestCloseReturnsBehindBlockedWriter(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("needs /bin/sh")
	}
	s := NewServer("blocked-writer", "/bin/sh",
		[]string{"-c", "printf '%s\\n' '{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":\"2024-11-05\",\"serverInfo\":{\"name\":\"bw\",\"version\":\"1\"}}}'; sleep 25\n"},
		map[string]string{}, 5*time.Second)
	if err := s.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	//~200KB of notifications: the pipe (64KB) fills, the writer blocks.
	big := strings.Repeat("x", 200*1024)
	writeErr := make(chan error, 1)
	go func() {
		var err error
		for i := 0; i < 20 && err == nil; i++ {
			err = s.Notify("notifications/big", map[string]any{"data": big})
		}
		writeErr <- err
	}()
	time.Sleep(300 * time.Millisecond) // let the writer block on the full pipe
	start := time.Now()
	closed := make(chan struct{})
	go func() {
		s.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(6 * time.Second):
		t.Fatal("Close() wedged behind a blocked writer")
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("Close() took %v behind blocked writer; expected prompt return", elapsed)
	}
	select {
	case err := <-writeErr:
		if err == nil {
			t.Fatal("blocked writer returned nil after Close; expected an error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("writer did not unwind after Close")
	}
}

func TestConcurrentNotifyAndClose(t *testing.T) {
	for i := 0; i < 10; i++ {
		s := fakeServer(t)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for j := 0; j < 20; j++ {
					if err := s.Notify("notifications/ping", nil); err != nil {
						var mcpErr *Error
						if !errors.As(err, &mcpErr) {
							t.Errorf("Notify returned non-*Error: %T %v", err, err)
						}
					}
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			s.Close()
		}()
		close(start)
		wg.Wait()
	}
}

func TestReadResultTimeoutAndEarlyExit(t *testing.T) {
	sTimeout := fakeServerWithMode(t, "timeout", 150*time.Millisecond)
	_, err := sTimeout.Request("custom/hang", nil)
	if err == nil || !strings.Contains(err.Error(), "no answer within") {
		t.Fatalf("timeout err = %v, want 'no answer within'", err)
	}

	sExit := fakeServerWithMode(t, "early_exit", 5*time.Second)
	_, err = sExit.Request("custom/bye", nil)
	if err == nil || !strings.Contains(err.Error(), "exited before answering") {
		t.Fatalf("early exit err = %v, want 'exited before answering'", err)
	}
}

func TestReadResultErrorsAndNonMapResult(t *testing.T) {
	s := fakeServer(t)
	_, err := s.Request("custom/unknown", nil)
	if err == nil || !strings.Contains(err.Error(), "unknown method") {
		t.Fatalf("rpc map error = %v, want 'unknown method'", err)
	}

	sNonMapErr := fakeServerWithMode(t, "rpc_error_non_map", 5*time.Second)
	_, err = sNonMapErr.Request("custom/str_err", nil)
	if err == nil || !strings.Contains(err.Error(), "plain error string") {
		t.Fatalf("rpc non-map error = %v, want 'plain error string'", err)
	}

	sScalar := fakeServerWithMode(t, "non_map_result", 5*time.Second)
	res, err := sScalar.Request("custom/scalar", nil)
	if err != nil {
		t.Fatalf("non-map result err = %v", err)
	}
	if len(res) != 0 {
		t.Fatalf("non-map result = %v, want empty map", res)
	}
}

func TestNotRunningErrorPaths(t *testing.T) {
	checkNotRunning := func(t *testing.T, s *Server) {
		t.Helper()
		if err := s.write(map[string]any{"jsonrpc": "2.0"}); err == nil || !strings.Contains(err.Error(), "not running") {
			t.Fatalf("write err = %v, want 'not running'", err)
		}
		if _, err := s.Request("tools/list", nil); err == nil || !strings.Contains(err.Error(), "not running") {
			t.Fatalf("Request err = %v, want 'not running'", err)
		}
		if err := s.Notify("notifications/ping", nil); err == nil || !strings.Contains(err.Error(), "not running") {
			t.Fatalf("Notify err = %v, want 'not running'", err)
		}
		if _, err := s.readResult(1); err == nil || !strings.Contains(err.Error(), "not running") {
			t.Fatalf("readResult err = %v, want 'not running'", err)
		}
	}

	t.Run("unstarted", func(t *testing.T) {
		s := NewServer("idle", "true", nil, nil, time.Second)
		checkNotRunning(t, s)
	})

	t.Run("after_close", func(t *testing.T) {
		s := fakeServer(t)
		s.Close()
		checkNotRunning(t, s)
	})
}

func TestIdempotentStartAndClose(t *testing.T) {
	idle := NewServer("idle", "true", nil, nil, time.Second)
	idle.Close()
	idle.Close()

	s := fakeServer(t)
	if err := s.Start(); err != nil {
		t.Fatalf("second Start() err = %v", err)
	}
	s.Close()
	s.Close()
}

func TestPoolStartHandlesToolsListError(t *testing.T) {
	srv := NewServer("broken_list", os.Args[0],
		[]string{"-test.run=TestHelperProcess"},
		map[string]string{
			"GO_WANT_HELPER_PROCESS": "1",
			"MCP_TEST_MODE":          "tools_list_error",
		},
		5*time.Second)
	var logs []string
	pool := NewPool([]*Server{srv}, func(msg string) {
		logs = append(logs, msg)
	})
	pool.Start()
	defer pool.Close()

	if msg := pool.Broken["broken_list"]; !strings.Contains(msg, "list failed") {
		t.Fatalf("pool.Broken = %v, want broken_list containing 'list failed'", pool.Broken)
	}
	if len(pool.Tools) != 0 {
		t.Fatalf("pool.Tools = %v, want empty", pool.Tools)
	}
	if len(logs) == 0 || !strings.Contains(logs[0], "list failed") {
		t.Fatalf("logs = %v, want log containing 'list failed'", logs)
	}
}

func TestStartFiltersHostEnvAndAppliesExplicitOverrides(t *testing.T) {
	t.Setenv("DIA_BRIDGE_SECRET", "strip-dia")
	t.Setenv("OPENAI_API_KEY", "strip-key")
	t.Setenv("MY_AUTH_TOKEN", "strip-token")
	t.Setenv("MCP_SAFE_HOST_VAR", "not-named-by-the-server-entry")
	t.Setenv("HANDCIUM_OVERRIDE_VAR", "host-value")

	s := NewServer("fake", os.Args[0],
		[]string{"-test.run=TestHelperProcess"},
		map[string]string{
			"GO_WANT_HELPER_PROCESS": "1",
			"CONNECTOR_API_KEY":      "explicit-connector-secret",
			"DIA_CONNECTOR_FLAG":     "explicit-dia",
			"HANDCIUM_OVERRIDE_VAR":  "override-value",
		},
		10*time.Second)
	if err := s.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(s.Close)

	raw, err := s.Call("env", nil)
	if err != nil {
		t.Fatalf("env call: %v", err)
	}
	var pairs []string
	if err := json.Unmarshal([]byte(raw), &pairs); err != nil {
		t.Fatalf("unmarshal env: %v", err)
	}

	seen := map[string][]string{}
	for _, kv := range pairs {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		seen[k] = append(seen[k], v)
	}

	for _, stripped := range []string{"DIA_BRIDGE_SECRET", "OPENAI_API_KEY", "MY_AUTH_TOKEN", "MCP_SAFE_HOST_VAR"} {
		if vals, ok := seen[stripped]; ok {
			t.Fatalf("host var %s leaked to child env: %v", stripped, vals)
		}
	}
	if len(seen["PATH"]) != 1 {
		t.Fatalf("PATH = %v, want it passed on once", seen["PATH"])
	}
	if vals := seen["CONNECTOR_API_KEY"]; len(vals) != 1 || vals[0] != "explicit-connector-secret" {
		t.Fatalf("CONNECTOR_API_KEY = %v, want [explicit-connector-secret]", vals)
	}
	if vals := seen["DIA_CONNECTOR_FLAG"]; len(vals) != 1 || vals[0] != "explicit-dia" {
		t.Fatalf("DIA_CONNECTOR_FLAG = %v, want [explicit-dia]", vals)
	}
	if vals := seen["HANDCIUM_OVERRIDE_VAR"]; len(vals) != 1 || vals[0] != "override-value" {
		t.Fatalf("HANDCIUM_OVERRIDE_VAR = %v, want single deduplicated [override-value]", vals)
	}
}

func TestServerEnvDoesNotInheritHostSecrets(t *testing.T) {
	got := strings.Join(serverEnv(
		[]string{"PATH=/safe", "HOME=/home", "OPENAI_API_KEY=x", "DIA_BRIDGE_TOKEN=x", "DATABASE_URL=x", "UNRECOGNIZED=x"},
		map[string]string{"PATH": "/explicit", "SERVER_API_KEY": "explicit"}), "\n")
	if got != "HOME=/home\nPATH=/explicit\nSERVER_API_KEY=explicit" {
		t.Fatalf("unexpected environment: %q", got)
	}
}
