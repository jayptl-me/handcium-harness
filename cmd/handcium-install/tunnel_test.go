package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

type connectorRecord struct {
	Args     []string          `json:"args"`
	Dir      string            `json:"dir"`
	Env      map[string]string `json:"env"`
	Deadline time.Time         `json:"deadline"`
}

// TestConnectorMock is the entry point of a synthetic tunnel-client or
// handcium-harness. It never resolves or starts a real tunnel.
func TestConnectorMock(t *testing.T) {
	if os.Getenv("HANDCIUM_TEST_CONNECTOR") == "" {
		return
	}
	if os.Getenv("HANDCIUM_TEST_CHILD") == "1" {
		ignoreMockTermination()
		_ = os.WriteFile(os.Getenv("HANDCIUM_TEST_CHILD_PID"), []byte(fmt.Sprintf("%d", os.Getpid())), 0600)
		for {
			time.Sleep(time.Second)
		}
	}
	if len(os.Args) < 4 || os.Args[2] != "--" {
		os.Exit(81)
	}
	name, args := os.Args[3], os.Args[4:]
	if os.Getenv("HANDCIUM_TEST_CONNECTOR") == "grant" {
		if filepath.Base(name) != filepath.Base(binary("", "handcium-harness")) || len(args) < 2 || args[0] != "hands" || args[1] != "allow" {
			fmt.Fprintln(os.Stderr, "unexpected synthetic grant command")
			os.Exit(82)
		}
		if err := os.WriteFile(os.Getenv("HANDCIUM_TEST_GRANT"), []byte(strings.Join(args, "\n")), 0600); err != nil {
			os.Exit(83)
		}
		return
	}
	if !strings.HasPrefix(filepath.Base(name), "tunnel-client") || len(args) < 5 || args[0] != "run" || args[1] != "--profile" {
		os.Exit(84)
	}
	env := make(map[string]string)
	for _, item := range os.Environ() {
		key, value, _ := strings.Cut(item, "=")
		env[key] = value
	}
	deadline, _ := time.Parse(time.RFC3339Nano, env["HANDCIUM_SESSION_DEADLINE"])
	record, _ := json.Marshal(connectorRecord{Args: args, Dir: mustGetwd(), Env: env, Deadline: deadline})
	if err := os.WriteFile(os.Getenv("HANDCIUM_TEST_RECORD"), record, 0600); err != nil {
		os.Exit(85)
	}
	if err := os.WriteFile(os.Getenv("HANDCIUM_TEST_READY"), []byte("ready"), 0600); err != nil {
		os.Exit(86)
	}
	ignoreMockTermination()
	child := exec.Command(os.Args[0], "-test.run=^TestConnectorMock$", "--", "synthetic-child")
	child.Env = append(os.Environ(), "HANDCIUM_TEST_CHILD=1")
	if err := child.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "synthetic child did not start")
		os.Exit(87)
	}
	go func() { _ = child.Wait() }()
	for {
		time.Sleep(time.Second)
	}
}

func mustGetwd() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	return dir
}

func mockCommand(command func(string, ...string) string) func(context.Context, string, ...string) *exec.Cmd {
	return func(ctx context.Context, name string, args ...string) *exec.Cmd {
		kind := "tunnel"
		if strings.HasPrefix(filepath.Base(name), "handcium-harness") {
			kind = "grant"
		}
		cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestConnectorMock$", "--", command(name, args...)}, args...)...)
		cmd.Env = append(os.Environ(), "HANDCIUM_TEST_CONNECTOR="+kind)
		return cmd
	}
}

func TestTimedTunnelExpiresAndScopesMock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Unix mock also verifies independent process-tree termination")
	}
	base := t.TempDir()
	root := filepath.Join(base, "bundle")
	copyMockExecutable(t, binary(root, "handcium-harness"))
	copyMockExecutable(t, binary(root, "tunnel-client"))
	project := filepath.Join(base, "project")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	writeSyntheticProfileAt(t, base, "existing-chatgpt", syntheticStandardStdioProfile)
	recordPath := filepath.Join(base, "record.json")
	readyPath := filepath.Join(base, "ready")
	childPIDPath := filepath.Join(base, "child.pid")
	grantPath := filepath.Join(base, "grant.txt")
	var output bytes.Buffer
	start := time.Now()
	settings := tunnelSettings{profile: "existing-chatgpt", project: project, minutes: 1,
		lifetime: time.Minute, write: true, aliases: []string{"synthetic-host"}}
	parent, expire := context.WithCancelCause(context.Background())
	defer expire(context.Canceled)
	go func() {
		limit := time.NewTimer(30 * time.Second)
		defer limit.Stop()
		for {
			if _, err := os.Stat(childPIDPath); err == nil {
				// The connector and its child are ready; only now simulate the
				// session-boundary cancellation. Clock boundaries have separate
				// deterministic tests and an independent hands deadline test.
				expire(context.DeadlineExceeded)
				return
			}
			select {
			case <-limit.C:
				expire(errors.New("synthetic connector did not become ready"))
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	err := startTunnel(parent, root, settings, tunnelDeps{
		command: mockCommand(func(name string, args ...string) string { return name }),
		makeTempDir: func(_, pattern string) (string, error) {
			return os.MkdirTemp(base, pattern)
		},
		now: time.Now, environ: []string{
			"HOME=" + base, "HANDCIUM_TEST_RECORD=" + recordPath,
			"HANDCIUM_TEST_READY=" + readyPath, "HANDCIUM_TEST_GRANT=" + grantPath,
			"HANDCIUM_TEST_CHILD_PID=" + childPIDPath,
			"DIA_ROOTS=/must/not/escape", "DIA_HANDS_MODE=host",
			"HANDCIUM_GRANTS=untrusted", "PATH=" + os.Getenv("PATH"),
			"MCP_COMMAND=synthetic-original",
		},
		stdout: &output, stderr: &output, waitDelay: 30 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("expired mock session: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 30*time.Second {
		t.Fatalf("mock session took too long: %v", elapsed)
	}
	data, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	var record connectorRecord
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	if len(record.Args) != 7 || !reflect.DeepEqual(record.Args[:6], []string{"run", "--profile", "existing-chatgpt", "--health.listen-addr", "127.0.0.1:0", "--mcp.command"}) {
		t.Fatalf("connector arguments = %q", record.Args)
	}
	session := filepath.Base(filepath.Dir(record.Env["HANDCIUM_STATE_PATH"]))
	binding, err := tunnelBinding(binary(root, "handcium-harness"), project, session)
	if err != nil || record.Args[6] != binding {
		t.Fatalf("MCP command scope: %q, want %q (%v)", record.Args[6], binding, err)
	}
	if record.Deadline.IsZero() || !record.Deadline.After(start) || time.Until(record.Deadline) > time.Minute {
		t.Fatalf("invalid bounded deadline = %v", record.Deadline)
	}
	if record.Env["HANDCIUM_SESSION_DEADLINE"] != record.Deadline.Format(time.RFC3339Nano) ||
		record.Env["DIA_SESSION_DEADLINE"] != record.Env["HANDCIUM_SESSION_DEADLINE"] {
		t.Fatalf("consumer did not receive independent deadline")
	}
	if record.Env["MCP_COMMAND"] != binding || record.Env["MCP_SERVER_URL"] != "" {
		t.Fatal("connector environment did not match its scoped stdio-only main binding")
	}
	if record.Env["HANDCIUM_ROOTS"] != project || record.Env["DIA_ROOTS"] != project ||
		record.Env["HANDCIUM_HANDS_MODE"] != "safe" || record.Env["DIA_HANDS_MODE"] != "safe" {
		t.Fatalf("project scope was not pinned")
	}
	state := record.Env["HANDCIUM_STATE_PATH"]
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("private session state survived cleanup: %v", err)
	}
	assertMockChildTerminated(t, childPIDPath)
	if _, err := os.Stat(filepath.Dir(state)); !os.IsNotExist(err) {
		t.Fatalf("session directory survived cleanup: %v", err)
	}
	grant, err := os.ReadFile(grantPath)
	if err != nil {
		t.Fatalf("optional grant not exercised: %v", err)
	}
	for _, want := range []string{"--write", "--run", "--minutes\n1", project} {
		if !strings.Contains(string(grant), want) {
			t.Fatalf("grant arguments missing %q", want)
		}
	}
	if !strings.Contains(output.String(), "Tunnel is off.") {
		t.Fatalf("missing teardown confirmation: %q", output.String())
	}
}

func copyMockExecutable(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0700); err != nil {
		t.Fatal(err)
	}
}

func TestTimedTunnelCancellationAndValidation(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "bundle")
	copyMockExecutable(t, binary(root, "handcium-harness"))
	copyMockExecutable(t, binary(root, "tunnel-client"))
	project := filepath.Join(base, "project")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	writeSyntheticProfileAt(t, base, "existing-chatgpt", syntheticStandardStdioProfile)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	settings := tunnelSettings{profile: "existing-chatgpt", project: project, minutes: 1, lifetime: time.Minute}
	err := startTunnel(ctx, root, settings, tunnelDeps{
		command:     mockCommand(func(name string, args ...string) string { return name }),
		makeTempDir: func(_, pattern string) (string, error) { return os.MkdirTemp(base, pattern) },
		now:         time.Now, environ: []string{"HOME=" + base},
	})
	if err != nil {
		t.Fatalf("expected cancellation to stop a session, not an unexpected failure: %v", err)
	}
	for _, settings := range []tunnelSettings{
		{project: project, minutes: 1, lifetime: time.Minute},
		{profile: "bad profile", project: project, minutes: 1, lifetime: time.Minute},
		{profile: "chatgpt", project: project, minutes: 61, lifetime: time.Minute},
		{profile: "chatgpt", project: project, minutes: 1, lifetime: -time.Second},
	} {
		if err := startTunnel(context.Background(), root, settings, defaultTunnelDeps()); err == nil {
			t.Fatalf("invalid settings accepted: %+v", settings)
		}
	}
}

func TestScopedSessionEnvironmentAndCommandBinding(t *testing.T) {
	env := scopedSessionEnvironment([]string{
		"HOME=/synthetic", "DIA_ROOTS=/foreign", "HANDCIUM_ROOTS=/foreign", "PATH=/bin",
		"OTHER=synthetic", "DIA_REQUESTS_DIR=/foreign", "HANDCIUM_HANDS_MODE=host",
	}, []string{"HANDCIUM_ROOTS=/chosen", "HANDCIUM_HANDS_MODE=safe"})
	values := make(map[string]string)
	counts := make(map[string]int)
	for _, item := range env {
		key, val, _ := strings.Cut(item, "=")
		values[key] = val
		counts[key]++
	}
	if values["HANDCIUM_ROOTS"] != "/chosen" || values["DIA_ROOTS"] != "/chosen" || values["HANDCIUM_HANDS_MODE"] != "safe" || values["DIA_HANDS_MODE"] != "safe" || values["DIA_REQUESTS_DIR"] != "" {
		t.Fatalf("scope variables not replaced: %#v", values)
	}
	for key, n := range counts {
		if n > 1 {
			t.Fatalf("duplicate environment variable %q", key)
		}
	}
	got, err := tunnelBinding(filepath.Join("tmp", "handcium-harness"), filepath.Join("tmp", "project"), "session")
	if err != nil || !strings.Contains(got, `hands --session session --cwd`) || !strings.Contains(got, `,channel=main`) {
		t.Fatalf("tunnel binding = %q, %v", got, err)
	}
	if _, err := tunnelBinding("bad\nname", "project", "session"); err == nil {
		t.Fatal("control character accepted in connector command")
	}
	if names, err := boxAliases("one, two,one"); err != nil || !reflect.DeepEqual(names, []string{"one", "two"}) {
		t.Fatalf("box aliases = %v, %v", names, err)
	}
	if _, err := boxAliases("bad;alias"); err == nil {
		t.Fatal("invalid SSH alias accepted")
	}
	original, _ := os.Getwd()
	if got, err := checkedProject(original); err != nil || got == "" {
		t.Fatalf("selected project rejected: %q, %v", got, err)
	}
	if _, err := checkedProject("/"); err == nil {
		t.Fatal("filesystem root accepted as a project")
	}
}
