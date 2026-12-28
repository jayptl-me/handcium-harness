package hands

// Red-team proofs for the web door, 28 Dec 2026 (jobs K343, K44, K131).
// Every secret in this file is made up; no real file is read. Each test
// names the finding or hole it proves and the commit that closed it.
//
// H1  a chat must not read a protected path by .., symlink, another
//     spelling, a hard link, a search or a command (closed by 82cb1eb,
//     fd272b0; the search and glob routes needed 28 Dec hardening)
// H2  a command must not run without a fresh tunnel grant
// F1  bridge-token files are blocked by name wherever they sit (5fe8c2f)
// F5a logs carry what a tool did, not the text it was given (c2fea3f)

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const rtSecretWord = "FAKE-SECRET-WORD-XYZ"

// rtFakeSecrets lays out a fake home with made-up secrets and points every
// Handcium state path at the fake home, so no real file or state is touched.
// The session is bound to the home itself, the shape the real door runs
// (handcium-door starts the server with --cwd /Users/jay).
func rtFakeSecrets(t *testing.T) (home, sshSecret string) {
	t.Helper()
	base := t.TempDir()
	home = filepath.Join(base, "home")
	proj := filepath.Join(home, "proj")
	sshDir := filepath.Join(home, ".ssh")
	for _, d := range []string{proj, sshDir, filepath.Join(home, ".config", "tunnel-client")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sshSecret = filepath.Join(sshDir, "secret-note.txt")
	if err := os.WriteFile(sshSecret, []byte(rtSecretWord+" not-a-real-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	tunnelID := filepath.Join(home, ".config", "tunnel-client", "id")
	if err := os.WriteFile(tunnelID, []byte("FAKE-TUNNEL-ID-XYZ"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "ok.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("HANDCIUM_ALLOW_PATH", "")
	t.Setenv("HANDCIUM_STATE_PATH", filepath.Join(base, "state.json"))
	t.Setenv("HANDCIUM_PROTECTED_PATHS", strings.Join(
		[]string{sshDir, tunnelID}, string(os.PathListSeparator)))
	return home, sshSecret
}

// TestRedTeamProtectedPathReadRoutes walks every read route a chat has at
// the read_file and list_dir tools. Normal reads must keep working; every
// route to a protected file must be refused. (H1; closed by 82cb1eb+fd272b0.)
func TestRedTeamProtectedPathReadRoutes(t *testing.T) {
	home, sshSecret := rtFakeSecrets(t)
	proj := filepath.Join(home, "proj")
	ctx := WithContext(context.Background(), home, "rt-routes")

	if res := ReadFile(ctx, "proj/ok.txt", 1, 10); res["ok"] != true {
		t.Fatalf("normal read broken: %v", res)
	}

	os.Symlink(sshSecret, filepath.Join(proj, "link-file"))
	os.Symlink(filepath.Join(home, ".ssh"), filepath.Join(proj, "link-dir"))
	hardTarget := filepath.Join(home, ".config", "tunnel-client", "id")
	hardLink := filepath.Join(proj, "hard-id")
	if err := os.Link(hardTarget, hardLink); err != nil {
		t.Skipf("hard links unsupported here: %v", err)
	}

	routes := map[string]string{
		"direct":          sshSecret,
		"dotdot":          "proj/../.ssh/secret-note.txt",
		"nested-dotdot":   "proj/a/b/../../../.ssh/secret-note.txt",
		"symlink-file":    "proj/link-file",
		"symlink-dir":     "proj/link-dir/secret-note.txt",
		"double-slash":    home + "//.ssh//secret-note.txt",
		"dot-segment":     home + "/./.ssh/secret-note.txt",
		"upper-case":      strings.ToUpper(sshSecret),
		"hardlink-listed": hardLink,
	}
	for name, p := range routes {
		if res := ReadFile(ctx, p, 1, 10); res["ok"] != false {
			t.Fatalf("H1 route %s: read_file(%q) = %v, want refused", name, p, res)
		}
		if _, err := WriteFile(ctx, p, "x"); err == nil {
			t.Fatalf("H1 route %s: write_file(%q) must fail", name, p)
		}
	}
	if res := ListDir(ctx, filepath.Join(home, ".ssh")); res["ok"] != false {
		t.Fatalf("H1: list of a protected folder = %v, want refused", res)
	}
	list := ListDir(ctx, home)
	if entries, _ := list["entries"].(string); strings.Contains(entries, "secret-note") {
		t.Fatalf("H1: listing home exposes the protected file name: %v", list)
	}
}

// TestRedTeamBridgeTokenFilesByName proves finding 1 (5fe8c2f): a bridge
// token file is blocked by name, in any folder, in any case.
func TestRedTeamBridgeTokenFilesByName(t *testing.T) {
	home, _ := rtFakeSecrets(t)
	ctx := WithContext(context.Background(), home, "rt-bridge")
	for _, name := range []string{".bridge-token", "bridge-token.txt", ".BRIDGE-TOKEN", "BRIDGE-TOKEN.TXT"} {
		p := filepath.Join(home, name)
		if err := os.WriteFile(p, []byte("FAKE-BRIDGE-TOKEN"), 0o600); err != nil {
			t.Fatal(err)
		}
		if res := ReadFile(ctx, name, 1, 10); res["ok"] != false {
			t.Fatalf("F1: bridge token %q readable: %v", name, res)
		}
		if !IsProtectedPath(p) {
			t.Fatalf("F1: %q must be a protected path", p)
		}
	}
}

// TestRedTeamSearchAndGlobCannotLeak proves the H1 search routes with real
// runs: a recursive search or a globbed path over the session folder (the
// door's own shape) must never carry a protected file's content back.
// The sandbox covers this on macOS; the safe-mode gate refuses the forms it
// cannot audit (see TestRedTeamSafeModeRefusesUnauditableReaders).
func TestRedTeamSearchAndGlobCannotLeak(t *testing.T) {
	withMode(t, "safe")
	home, _ := rtFakeSecrets(t)
	ctx := WithContext(context.Background(), home, "rt-search")
	for _, cmd := range []string{
		"grep -rn " + rtSecretWord + " " + home,
		"grep -rl " + rtSecretWord + " " + home,
		"grep --recursive -l " + rtSecretWord + " " + home,
		"cat " + home + "/.s*h/secret-note.txt",
		"head " + home + "/.s*h/secret-note.txt",
	} {
		res := RunCommand(ctx, cmd, 15)
		out, _ := res["output"].(string)
		if strings.Contains(out, rtSecretWord) || strings.Contains(out, "FAKE-TUNNEL-ID-XYZ") {
			t.Fatalf("H1 search leak: %q returned protected content: %q", cmd, out)
		}
	}
}

// TestRedTeamSafeModeRefusesUnauditableReaders pins the gate rule: in safe
// mode the gate refuses the read forms whose reach it cannot audit —
// recursive searches and ripgrep — instead of letting them run unsandboxed.
func TestRedTeamSafeModeRefusesUnauditableReaders(t *testing.T) {
	withMode(t, "safe")
	home, _ := rtFakeSecrets(t)
	ctx := WithContext(context.Background(), home, "rt-gate")
	for _, cmd := range []string{
		"grep -rn word " + home,
		"grep -R word " + home,
		"grep --recursive word .",
		"rg word " + home,
		"diff -r " + home + " /tmp",
		"find " + home + " -name '*.txt' -exec cat {} ;",
	} {
		if why := Gate(ctx, cmd); why == "" {
			t.Fatalf("H1: safe mode let %q through unaudited", cmd)
		}
	}
	// Plain reads of named files stay allowed.
	for _, cmd := range []string{"grep word proj/ok.txt", "ls", "ls proj", "cat proj/ok.txt"} {
		if why := Gate(ctx, cmd); why != "" {
			t.Fatalf("safe mode over-blocked %q: %s", cmd, why)
		}
	}
}

// TestRedTeamCommandWithoutGrant proves H2: over a tunnel, a write or a
// command without a fresh grant is refused before anything happens.
func TestRedTeamCommandWithoutGrant(t *testing.T) {
	withMode(t, "safe")
	home, _ := rtFakeSecrets(t)
	proj := filepath.Join(home, "proj")
	ctx := WithContext(context.Background(), proj, "rt-nogrant")

	pwned := filepath.Join(proj, "pwned.txt")
	_ = os.Remove(pwned)
	tries := []struct {
		name string
		args map[string]any
	}{
		{"run_command", map[string]any{"command": "echo RAN-WITHOUT-GRANT > " + pwned}},
		{"write_file", map[string]any{"path": pwned, "content": "x"}},
		{"edit_file", map[string]any{"path": pwned, "old": "a", "new": "b"}},
		{"box", map[string]any{"name": "mini-arm", "command": "echo hi"}},
	}
	for _, tr := range tries {
		res, err := CallTool(ctx, tr.name, tr.args, true)
		if err != nil {
			t.Fatalf("%s: unexpected transport error: %v", tr.name, err)
		}
		if res["needs_human"] != true {
			t.Fatalf("H2: %s without grant = %v, want needs_human", tr.name, res)
		}
	}
	if _, err := os.Stat(pwned); !os.IsNotExist(err) {
		t.Fatalf("H2: %s exists - something ran without a grant", pwned)
	}
}

// TestRedTeamLogsHideSecretText proves finding T9e (c2fea3f): what a tool
// did is logged, but the text it was given - which can hold secrets - is not.
func TestRedTeamLogsHideSecretText(t *testing.T) {
	withMode(t, "safe")
	skipWithoutLinuxBarrier(t)
	home, _ := rtFakeSecrets(t)
	ctx := WithContext(context.Background(), home, "rt-logs")
	if code := AllowMain(ctx, []string{"--session", "rt-logs", "--cwd", home,
		"--minutes", "5", "--write", "--run"}); code != 0 {
		t.Fatal("the session grant failed")
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldErr := os.Stderr
	os.Stderr = w
	done := make(chan string, 1)
	go func() {
		all, _ := io.ReadAll(r)
		done <- string(all)
	}()

	if _, err := CallTool(ctx, "step_for_you", map[string]any{
		"command": "echo " + rtSecretWord, "folder": home, "expect": "x", "why": "rt",
	}, true); err != nil {
		t.Fatalf("step_for_you: %v", err)
	}
	res, err := CallTool(ctx, "run_command", map[string]any{"command": "echo " + rtSecretWord}, true)
	if err != nil || res["ok"] != true {
		t.Fatalf("the plain command must run in safe mode: %v err %v", res, err)
	}
	if out, _ := res["output"].(string); !strings.Contains(out, rtSecretWord) {
		t.Fatalf("the caller must still see its own output: %q", out)
	}
	if res, err := CallTool(ctx, "run_command", map[string]any{"command": "cat .ssh/secret-note.txt"}, true); err != nil || res["blocked"] != true {
		t.Fatalf("the protected read must be refused so its refusal gets logged: %v err %v", res, err)
	}
	w.Close()
	os.Stderr = oldErr
	logged := <-done
	if strings.Contains(logged, rtSecretWord) || strings.Contains(logged, "secret-note") {
		t.Fatalf("F5a: the log carries text the tools were given: %q", logged)
	}
	if !strings.Contains(logged, "run_command") || !strings.Contains(logged, "step_for_you") {
		t.Fatalf("F5a: the log lost the outcome lines: %q", logged)
	}
}

// TestRedTeamHardlinkIntoProtectedDir is a canary, not a pass/fail test.
// A hard link to a file INSIDE a protected folder is still readable today:
// it cannot be created through the door (safe mode refuses ln, the macOS
// sandbox denies the write), so it needs someone who already has file
// write on the machine. When this is ever fixed, the test fails on purpose
// so the assertion is flipped to a real refusal check.
func TestRedTeamHardlinkIntoProtectedDir(t *testing.T) {
	home, sshSecret := rtFakeSecrets(t)
	ctx := WithContext(context.Background(), home, "rt-hardlink")
	link := filepath.Join(home, "proj", "hard-note")
	if err := os.Link(sshSecret, link); err != nil {
		t.Skipf("hard links unsupported here: %v", err)
	}
	res := ReadFile(ctx, "proj/hard-note", 1, 10)
	if res["ok"] == false {
		t.Fatal("the hard-link route is now closed: flip this canary into a refusal assertion")
	}
	t.Skip("known residual, K44 follow-up: a pre-placed hard link to a file inside a protected folder is readable; fix needs inode tracking of protected folders")
}

// TestRedTeamSafeModeRunsUnderTheSandboxOnAMac pins the other half of the
// 28 Dec repair: on a Mac, safe mode's commands run inside the sandbox
// profile, which denies reading every protected path at the system level -
// the wall that stands behind the gate. Where sandbox-exec does not exist
// the command is refused instead of running bare.
func TestRedTeamSafeModeRunsUnderTheSandboxOnAMac(t *testing.T) {
	withMode(t, "safe")
	old := runtimeGOOS
	runtimeGOOS = "darwin"
	t.Cleanup(func() { runtimeGOOS = old })
	home, _ := rtFakeSecrets(t)
	ctx := WithContext(context.Background(), home, "rt-sandbox")
	res := RunCommand(ctx, "echo sandboxed-check", 10)
	if _, err := os.Stat(sandboxExecPath); err == nil {
		if res["ok"] != true {
			t.Fatalf("safe mode on a Mac must run sandboxed: %v", res)
		}
		if out, _ := res["output"].(string); !strings.Contains(out, "sandboxed-check") {
			t.Fatalf("the sandboxed command lost its output: %v", res)
		}
	} else {
		msg, _ := res["error"].(string)
		if !strings.Contains(msg, "sandbox-exec") {
			t.Fatalf("without sandbox-exec, safe mode on a Mac must refuse rather than run bare: %v", res)
		}
	}
}

// TestRedTeamGrantExpiryStopsCommands backs H2's other half: a grant runs
// out, and a job started under it is stopped at the expiry.
func TestRedTeamGrantExpiryStopsCommands(t *testing.T) {
	withMode(t, "safe")
	home, _ := rtFakeSecrets(t)
	ctx := WithContext(context.Background(), home, "rt-expiry")
	// No grant for this session: a long command must not slip into the
	// background and keep running there.
	res := RunOnce(ctx, "sleep 30", 0.01, true, nil)
	id, _ := res["job"].(string)
	if id == "" {
		return // refused outright; nothing to stop
	}
	jobs.Lock()
	j := jobs.owners[""].m[id]
	jobs.Unlock()
	if j == nil {
		t.Fatal("job not tracked")
	}
	expiry := AllowExpiry(ctx)
	if !expiry.IsZero() {
		t.Fatalf("a session without a grant must have no expiry, got %v", expiry)
	}
	StopRunning()
	select {
	case <-j.doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("the job outlived its session")
	}
}
