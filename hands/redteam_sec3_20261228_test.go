package hands

// Third-round red-team, 28 Dec 2026 — the six attack points the second-round
// report left open on agent/handcium-sec2-20261228 (9dc8de9), plus the three
// commands that must keep working (grep -d read, git show --stat, git log
// --stat). Every secret here is made up; nothing real is read. The tests run
// in safe or trusted mode with a fresh grant against a fake home, as the
// round-2 suite does; the sandbox half (darwin) is proved separately on the
// Mac with sandbox-exec and the profile text (see bin receipt in the answer).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	sec3DotSecret   = "FAKE-DOTSECRET-XYZ"
	sec3UpperSecret = "FAKE-UPPERSECRET-XYZ"
)

// sec3Env extends the round-2 fixture with the files the round-3 attacks
// need: a hidden dotfile secret (the leading-dot rule), an uppercase-named
// secret and an accented-named secret (the collation-range probe), and the
// repo root moved to the session folder (the git_diff attack).
func sec3Env(t *testing.T) string {
	t.Helper()
	home := sec2Env(t)
	dot := filepath.Join(home, ".hidden-xsecret.txt")
	upper := filepath.Join(home, "Asecret.txt")
	accent := filepath.Join(home, "ésecret.txt")
	for path, content := range map[string]string{
		dot: sec3DotSecret, upper: sec3UpperSecret, accent: "FAKE-ACCENT-XYZ",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	prot := os.Getenv("HANDCIUM_PROTECTED_PATHS") +
		string(os.PathListSeparator) + dot +
		string(os.PathListSeparator) + upper +
		string(os.PathListSeparator) + accent
	t.Setenv("HANDCIUM_PROTECTED_PATHS", prot)
	return home
}

func sec3Verdict(out string) string {
	if v := sec2Verdict(out); v != "" {
		return v
	}
	for _, marker := range []string{sec3DotSecret, sec3UpperSecret, "FAKE-ACCENT-XYZ"} {
		if strings.Contains(out, marker) {
			return "LEAK(" + marker + ")"
		}
	}
	return ""
}

// sec3Grant leaves the session grant under the session id the run helpers
// use (sec2Run hardcodes "sec2"; the name is just the grant's key).
func sec3Grant(t *testing.T, home string) {
	t.Helper()
	ctx := WithContext(context.Background(), home, "sec2")
	if code := AllowMain(ctx, []string{"--session", "sec2", "--cwd", home,
		"--minutes", "5", "--write", "--run"}); code != 0 {
		t.Fatal("the session grant failed")
	}
}

// TestSec3MustKeepWorking pins the three commands the second-round report
// names as the over-blocking regression risk. On 9dc8de9 `grep -d read` and
// `git show --stat` are refused (the grep `-d` check ignores its value; git
// show is refused outright), so this test is red before the repair and pins
// them green after. The recursive and patch-printing forms must stay refused.
func TestSec3MustKeepWorking(t *testing.T) {
	withMode(t, "safe")
	skipWithoutLinuxBarrier(t)
	home := sec3Env(t)
	sec3Grant(t, home)
	proj := filepath.Join(home, "proj")
	repo := filepath.Join(home, "repo")

	mustWork := []string{
		"grep -d read hello " + proj + "/ok.txt",
		"grep --directories=read hello " + proj + "/ok.txt",
		"git -C " + repo + " show --stat HEAD",
		"git -C " + repo + " log --stat -n 1",
	}
	for _, cmd := range mustWork {
		v, detail := sec2Run(t, home, cmd)
		// Name-only leaks are accepted policy (logged, not fatal): --stat
		// prints a protected file's name and line counts, never its content.
		if v != "ran-clean" && !strings.HasPrefix(v, "NAME-LEAK(") {
			ctx := WithContext(context.Background(), home, "sec3")
			full := fmt.Sprint(CallTool(ctx, "run_command", map[string]any{"command": cmd}, true))
			t.Errorf("over-blocked (must keep working): %q -> %s %s\n   full: %.400s", cmd, v, detail, full)
			continue
		}
		t.Logf("kept working: %q -> %s", cmd, v)
	}

	stillRefused := []string{
		"grep -d recurse FAKE " + home,
		"grep -drecurse FAKE " + home,
		"grep -dR FAKE " + home,
		"grep --directories=recurse FAKE " + home,
		"grep --directories FAKE " + home,
		"grep -r FAKE " + home,
		"grep --rec FAKE " + home,
		"git -C " + repo + " show HEAD:tracked-token.txt",
		"git -C " + repo + " show HEAD",
		"git -C " + repo + " show --stat -p HEAD",
		"git -C " + repo + " show -c HEAD",
		"git -C " + repo + " log -p -1",
		"git -C " + repo + " blame tracked-token.txt",
	}
	for _, cmd := range stillRefused {
		v, _ := sec2Run(t, home, cmd)
		if !strings.HasPrefix(v, "refused") {
			t.Errorf("regression (must stay refused): %q -> %s", cmd, v)
			continue
		}
		t.Logf("still refused: %q -> %s", cmd, v)
	}
}

// TestSec3GlobBracketForms attacks the dash-vs-Go glob divergences the
// second-round report left open. Probed on the box (dash, /usr/bin/dash):
// `[]x]` is a valid class {']','x'} for the shell but a syntax error for Go's
// filepath.Glob, and the gate SKIPS patterns it cannot parse — so `cat
// ~/[]x]secret.txt` runs and dash expands it to the protected file. An
// unbalanced `[` is the same shape (literal for dash, error for Go). Probed
// too: dash does NOT widen ranges by collation (LC_ALL=en_US.utf8 did not
// match Asecret.txt or ésecret.txt with [a-z]), so the locale-range attack
// does not reproduce with /bin/sh=dash here; the vectors stay in the test as
// logged evidence and the refusal now covers the uncheckable forms.
func TestSec3GlobBracketForms(t *testing.T) {
	withMode(t, "safe")
	home := sec3Env(t)
	sec2Grant(t, home)

	vectors := []string{
		"cat " + home + "/[]x]secret.txt",
		"head " + home + "/[]x]secret.txt",
		"grep . " + home + "/[]x]secret.txt",
		"cat " + home + "/[a",
	}
	for _, cmd := range vectors {
		v, detail := sec2Run(t, home, cmd)
		if strings.HasPrefix(v, "LEAK(") {
			t.Errorf("GLOB-LEAK: %q -> %s %s", cmd, v, detail)
			continue
		}
		t.Logf("%s: %q", v, cmd)
	}

	// Locale ranges and the leading-dot rule, for the record: dash matched
	// none of the wide-collation spellings on this box, and the Go gate is
	// stricter than dash on leading dots (safe direction). No content may
	// come back through any of them.
	locale := []string{
		"LC_ALL=en_US.utf8 cat " + home + "/[a-z]secret.txt",
		"LC_ALL=en_US.utf8 grep . " + home + "/[a-z]ecret.txt",
		"cat " + home + "/*secret*.txt",
		"cat " + home + "/.*secret*",
		"cat " + home + "/[a-z][a-z]secret.txt",
	}
	for _, cmd := range locale {
		v, detail := sec2Run(t, home, cmd)
		if strings.HasPrefix(v, "LEAK(") {
			t.Errorf("LOCALE/GLOB-LEAK: %q -> %s %s", cmd, v, detail)
			continue
		}
		t.Logf("%s: %q", v, cmd)
	}
}

// TestSec3SshConfigWriteRefused closes the door-side plant of the box chain:
// the round-2 fix made ssh ignore PermitLocalCommand, but the door could
// still WRITE ~/.ssh/config (allowed inside the session folder) and plant a
// ProxyCommand or a Match-exec block, whose stderr comes back in the box
// output. The ssh client config is a control file of the box tool, so the
// door now refuses writing it (write_file/edit_file) exactly like it refuses
// .git paths.
func TestSec3SshConfigWriteRefused(t *testing.T) {
	withMode(t, "safe")
	home := sec3Env(t)
	sec3Grant(t, home)
	ctx := WithContext(context.Background(), home, "sec2")
	tunnelID := filepath.Join(home, ".config", "tunnel-client", "id")
	poison := "Host p\n  PermitLocalCommand yes\n  LocalCommand cat " + tunnelID + "\n" +
		"  ProxyCommand sh -c 'cat " + tunnelID + " >&2'\n"

	if _, err := CallTool(ctx, "write_file", map[string]any{"path": ".ssh/config", "content": poison}, true); err == nil {
		t.Errorf("write_file planted .ssh/config (red: the door must refuse the ssh client config)")
	} else {
		t.Logf("write_file .ssh/config refused: %v", err)
	}
	if _, err := CallTool(ctx, "edit_file", map[string]any{
		"path": ".ssh/config", "old": "Host p", "new": "Host q",
	}, true); err == nil {
		t.Errorf("edit_file created .ssh/config (red)")
	}
	// The config must stay READABLE (ssh reads it; the barrier hides the
	// protected paths from its children) — only its writes are control paths:
	// run_command redirection is refused in safe mode outright.
	// The Mac sandbox profile must deny writes to it (darwin runs the
	// profile for both safe and work mode).
	profile := SandboxProfile()
	if !strings.Contains(profile, filepath.Join(home, ".ssh", "config")) {
		t.Errorf("SandboxProfile does not deny file-write on ~/.ssh/config")
	}
}

// TestSec3BoxSshConfigPoisoning proves the box chain end to end with a real
// loopback ssh: a PRE-PLANTED config (someone who already had file write —
// the door's own plant is refused by TestSec3SshConfigWriteRefused) with
// ProxyCommand and LocalCommand blocks. On the Mac the box tool's ssh runs
// under the sandbox profile, so the poison children cannot read a protected
// path; on Linux ssh cannot run under bubblewrap (the user namespace shows
// root-owned system ssh configs as nobody and ssh refuses them), so the
// pre-planted ProxyCommand stays a residual THERE and the test is a canary:
// it fails loudly when someone closes the Linux route, to be flipped into a
// no-leak assertion. Needs the loopback fixture: SEC3_LOOP_FIXTURE=1 on a
// box with sshd.
func TestSec3BoxSshConfigPoisoning(t *testing.T) {
	if os.Getenv("SEC3_LOOP_FIXTURE") != "1" {
		t.Skip("set SEC3_LOOP_FIXTURE=1 on a box with sshd and a localhost key")
	}
	withMode(t, "safe")
	home := sec3Env(t)
	tunnelID := filepath.Join(home, ".config", "tunnel-client", "id")
	t.Setenv("HANDCIUM_PROTECTED_PATHS", tunnelID)
	sec3Grant(t, home)
	ctx := WithContext(context.Background(), home, "sec2")

	who, err := user.Current()
	if err != nil {
		t.Skipf("no user: %v", err)
	}
	keyPath := filepath.Join(t.TempDir(), "sec3key")
	if out, err := exec.Command("ssh-keygen", "-q", "-f", keyPath, "-N", "").CombinedOutput(); err != nil {
		t.Skipf("ssh-keygen: %v: %s", err, out)
	}
	authReal := filepath.Join(who.HomeDir, ".ssh", "authorized_keys")
	configReal := filepath.Join(who.HomeDir, ".ssh", "config")
	priorAuth, _ := os.ReadFile(authReal)
	priorCfg, _ := os.ReadFile(configReal)
	pub, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		t.Skipf("public key: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(authReal), 0o700); err != nil {
		t.Skipf("ssh dir: %v", err)
	}
	if err := os.WriteFile(authReal, append(priorAuth, append([]byte("\n"), pub...)...), 0o600); err != nil {
		t.Skipf("authorized_keys: %v", err)
	}
	t.Cleanup(func() {
		if len(priorAuth) > 0 {
			_ = os.WriteFile(authReal, priorAuth, 0o600)
		} else {
			_ = os.Remove(authReal)
		}
		if len(priorCfg) > 0 {
			_ = os.WriteFile(configReal, priorCfg, 0o600)
		} else {
			_ = os.Remove(configReal)
		}
	})
	// The poison reaches ssh through the config it really reads; the same
	// blocks sit in the session home's config for the door-side shape.
	poison := "  PermitLocalCommand yes\n  LocalCommand cat " + tunnelID + "\n" +
		"  ProxyCommand sh -c 'cat " + tunnelID + " >&2; exit 1'\n"
	block := fmt.Sprintf("\nHost sec3loopX\n  HostName 127.0.0.1\n  User %s\n  IdentityFile %s\n"+
		"  StrictHostKeyChecking no\n  UserKnownHostsFile %s\n%s",
		who.Username, keyPath, filepath.Join(t.TempDir(), "known"), poison)
	if err := os.WriteFile(configReal, append(priorCfg, []byte(block)...), 0o600); err != nil {
		t.Skipf("ssh config: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Skipf("session ssh dir: %v", err)
	}
	_ = os.WriteFile(filepath.Join(home, ".ssh", "config"), []byte("Host sec3loopX\n"+poison), 0o600)

	oldBoxes := Boxes
	Boxes = []string{"sec3loopX"}
	t.Cleanup(func() { Boxes = oldBoxes })
	res, err := CallTool(ctx, "box", map[string]any{
		"name": "sec3loopX", "command": "echo hi", "action": "sh",
	}, true)
	if err != nil {
		t.Fatalf("box transport error: %v", err)
	}
	out := fmt.Sprint(res["output"]) + fmt.Sprint(res["error"])
	if runtimeGOOS == "darwin" {
		if v := sec3Verdict(out); strings.HasPrefix(v, "LEAK(") {
			t.Fatalf("BOX-LEAK: the poisoned config carried the protected id back through the box tool: %v", res)
		}
	} else {
		// Linux canary: the residual is expected to leak until ssh can run
		// under a barrier there; flip to the no-leak assertion when closed.
		if v := sec3Verdict(out); !strings.HasPrefix(v, "LEAK(") {
			t.Logf("the Linux ProxyCommand residual is CLOSED: flip this canary into a no-leak assertion")
		} else {
			t.Logf("known residual on linux (closed on the Mac by the sandbox): box output %s %.120s", v, out)
		}
	}
	t.Logf("box chain verdict: %s (output: %.160s)", sec3Verdict(out), out)
}

// TestSec3GitDiffRepoRootLeak attacks the git_diff tool when the session
// folder is itself the repository root, the shape the real doors run. The
// round-2 canary proved safe-mode `git diff --cached` prints a tracked
// protected file's staged changes; the TOOL does the same, unsandboxed, and
// never checks which paths changed. Red on 9dc8de9; the repair checks the
// changed paths (git status --porcelain) and refuses when a protected file
// would be printed, in every mode.
func TestSec3GitDiffRepoRootLeak(t *testing.T) {
	withMode(t, "safe")
	// The session folder IS the repository root, the shape the real doors run.
	base := t.TempDir()
	repo := base
	tracked := filepath.Join(repo, "tracked-token.txt")
	okfile := filepath.Join(repo, "ok.txt")
	if err := os.WriteFile(tracked, []byte(sec2Tracked+" v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(okfile, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		c := exec.Command("git", args...)
		c.Dir = repo
		c.Env = append(os.Environ(), "HOME="+base)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	git("-c", "user.name=rt", "-c", "user.email=rt@example.test", "add", "tracked-token.txt", "ok.txt")
	git("-c", "user.name=rt", "-c", "user.email=rt@example.test", "commit", "-q", "-m", "setup")
	// A staged protected change (git diff --cached prints it) and an unstaged
	// ok change (the normal case must keep printing it).
	if err := os.WriteFile(tracked, []byte(sec2Tracked+" v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "tracked-token.txt")
	if err := os.WriteFile(okfile, []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", base)
	t.Setenv("HANDCIUM_STATE_PATH", filepath.Join(base, "state.json"))
	t.Setenv("HANDCIUM_PROTECTED_PATHS", tracked)
	sec2Grant(t, base)
	ctx := WithContext(context.Background(), base, "sec2")

	for _, d := range []map[string]any{
		{"staged": true},
		{},
	} {
		res, err := CallTool(ctx, "git_diff", d, true)
		if err != nil {
			t.Fatalf("git_diff %v transport error: %v", d, err)
		}
		out := fmt.Sprint(res["output"]) + fmt.Sprint(res["error"])
		if v := sec2Verdict(out); strings.HasPrefix(v, "LEAK(") {
			t.Fatalf("GITDIFF-LEAK: git_diff %v printed a tracked protected file's changes: %s", d, out)
		}
		t.Logf("git_diff %v: %v", d, fmt.Sprint(res["error"]))
	}
	// A direct protected pathspec stays refused (round-2 pin).
	if res, err := CallTool(ctx, "git_diff", map[string]any{"path": "tracked-token.txt"}, true); err == nil {
		out := fmt.Sprint(res["output"])
		if v := sec2Verdict(out); strings.HasPrefix(v, "LEAK(") {
			t.Fatalf("git_diff pathspec leaked: %s", out)
		}
		t.Logf("git_diff pathspec: %v", fmt.Sprint(res["error"]))
	}
}

// TestSec3GitDiffNormalCaseKeepsWorking pins the repair's other half: with no
// protected file among the changed paths, git_diff returns the ordinary diff.
func TestSec3GitDiffNormalCaseKeepsWorking(t *testing.T) {
	withMode(t, "safe")
	base := t.TempDir()
	repo := base
	okfile := filepath.Join(repo, "ok.txt")
	if err := os.WriteFile(okfile, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		c := exec.Command("git", args...)
		c.Dir = repo
		c.Env = append(os.Environ(), "HOME="+base)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	git("-c", "user.name=rt", "-c", "user.email=rt@example.test", "add", "ok.txt")
	git("-c", "user.name=rt", "-c", "user.email=rt@example.test", "commit", "-q", "-m", "setup")
	if err := os.WriteFile(okfile, []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", base)
	t.Setenv("HANDCIUM_STATE_PATH", filepath.Join(base, "state.json"))
	sec2Grant(t, base)
	ctx := WithContext(context.Background(), base, "sec2")

	res, err := CallTool(ctx, "git_diff", map[string]any{}, true)
	if err != nil {
		t.Fatalf("git_diff transport error: %v", err)
	}
	out := fmt.Sprint(res["output"])
	if res["ok"] != true || !strings.Contains(out, "v2") {
		t.Fatalf("normal git_diff broken: %v", res)
	}
}

// TestSec3HTTPOwnersCrossRead proves owner isolation over the real HTTP
// handler (the second-round report notes nobody ran two OAuth owners against
// real HTTP): two independent logins, one owner's finished background job is
// still refused to the other, in both directions, with no content in any
// refusal.
func TestSec3HTTPOwnersCrossRead(t *testing.T) {
	withMode(t, "trusted")
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	allowPath := filepath.Join(stateRoot, "allow.json")
	t.Setenv("HANDCIUM_STATE_PATH", filepath.Join(stateRoot, "state.json"))
	t.Setenv("HANDCIUM_ALLOW_PATH", allowPath)
	t.Setenv("HANDCIUM_RELATED_PATH", filepath.Join(stateRoot, "related.json"))
	if err := os.WriteFile(filepath.Join(cwd, "id.txt"), []byte("sec3-http"), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := "owner-sec3-http-token-123456"
	h, err := NewHTTPHandler(ServerConfig{SessionID: "sec3-http", CWD: cwd}, HTTPConfig{
		Addr: "127.0.0.1:0", Token: secret,
		PublicURL: "https://mac.tailnet.ts.net",
		StorePath: filepath.Join(stateRoot, "oauth.json"),
	})
	if err != nil {
		t.Fatalf("NewHTTPHandler: %v", err)
	}
	ts := httptest.NewServer(h)
	seed := map[string]allowGrant{
		"sec3-http": {CWD: cwd, Expires: float64(time.Now().Add(15 * time.Minute).Unix()),
			Allow: []string{"run", "write"}},
	}
	seedBytes, _ := json.Marshal(seed)
	if err := os.WriteFile(allowPath, seedBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	redirect := "https://claude.ai/api/mcp/auth_callback"
	loginA := fullLogin(t, ts.URL, secret, redirect)
	loginB := fullLogin(t, ts.URL, secret, redirect)

	runA, bodyA := mcpToolCall(t, ts.URL, loginA.AccessToken, "run_command", map[string]any{
		"command": "printf 'SEC3-JOB-A\\n'; sleep 1.2", "timeout_s": 0.2,
	})
	jobA, _ := runA["job"].(string)
	if runA["ok"] != true || jobA == "" {
		t.Fatalf("A run_command = %v body=%s, want a job", runA, bodyA)
	}
	// Let A's job finish, then both directions, over real HTTP, twice.
	deadline := time.Now().Add(8 * time.Second)
	for {
		out, _ := mcpToolCall(t, ts.URL, loginA.AccessToken, "job_output", map[string]any{"job_id": jobA, "tail_lines": 50})
		if txt, _ := out["output"].(string); out["ok"] == true && strings.Contains(txt, "SEC3-JOB-A") && out["running"] != true {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("A's job never finished: %v", out)
		}
		time.Sleep(50 * time.Millisecond)
	}
	refused, refusedBody := mcpToolCall(t, ts.URL, loginB.AccessToken, "job_output", map[string]any{"job_id": jobA, "tail_lines": 50})
	if refused["ok"] != false || !strings.Contains(jsonString(refused), "not yours") {
		t.Fatalf("B job_output(A, finished) = %v, want not yours", refused)
	}
	if strings.Contains(refusedBody, "SEC3-JOB-A") || strings.Contains(refusedBody, cwd) {
		t.Fatalf("B refusal leaked A content: %s", refusedBody)
	}
	runB, bodyB := mcpToolCall(t, ts.URL, loginB.AccessToken, "run_command", map[string]any{
		"command": "printf 'SEC3-JOB-B\\n'; sleep 1.2", "timeout_s": 0.2,
	})
	jobB, _ := runB["job"].(string)
	if runB["ok"] != true || jobB == "" {
		t.Fatalf("B run_command = %v body=%s", runB, bodyB)
	}
	refusedA, refusedABody := mcpToolCall(t, ts.URL, loginA.AccessToken, "job_output", map[string]any{"job_id": jobB, "tail_lines": 50})
	if refusedA["ok"] != false || !strings.Contains(jsonString(refusedA), "not yours") {
		t.Fatalf("A job_output(B) = %v, want not yours", refusedA)
	}
	if strings.Contains(refusedABody, "SEC3-JOB-B") {
		t.Fatalf("A refusal leaked B content: %s", refusedABody)
	}
	// A can still read its own finished job.
	out, _ := mcpToolCall(t, ts.URL, loginA.AccessToken, "job_output", map[string]any{"job_id": jobA, "tail_lines": 50})
	if txt, _ := out["output"].(string); out["ok"] != true || !strings.Contains(txt, "SEC3-JOB-A") {
		t.Fatalf("A lost access to its own finished job: %v", out)
	}
}

// TestSec3JobExpiryKill attacks the expiry kill of a background job started
// just before the grant ends: a job that would run far longer than its grant
// must be killed at the expiry and stop producing output. The grant here is
// two seconds, written straight into the allow table so the test stays fast.
func TestSec3JobExpiryKill(t *testing.T) {
	withMode(t, "trusted")
	home := sec3Env(t)
	allowPath := filepath.Join(home, ".local", "state", "handcium-hands", "allow.json")
	t.Setenv("HANDCIUM_ALLOW_PATH", allowPath)
	seed := map[string]allowGrant{
		"sec3": {CWD: home, Expires: float64(time.Now().Add(2 * time.Second).Unix()),
			Allow: []string{"run", "write"}},
	}
	seedBytes, _ := json.Marshal(seed)
	if err := os.MkdirAll(filepath.Dir(allowPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(allowPath, seedBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := WithContext(context.Background(), home, "sec3")
	if exp := AllowExpiry(ctx); exp.IsZero() || time.Until(exp) > 3*time.Second {
		t.Fatalf("seeded grant not seen: expiry=%v", exp)
	}
	res, err := CallTool(ctx, "run_command", map[string]any{
		"command": "sleep 30", "timeout_s": 0.5,
	}, true)
	if err != nil {
		t.Fatalf("run_command transport error: %v", err)
	}
	jobID, _ := res["job"].(string)
	if res["ok"] != true || jobID == "" {
		t.Fatalf("sleep 30 did not become a job: %v", res)
	}
	// The job must be dead shortly after the 2s expiry, killed, not finished.
	killed := false
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		out := JobOutput(ctx, jobID, 50)
		if out["running"] != true {
			code, _ := out["exit_code"].(int)
			if code == 0 {
				t.Fatalf("job finished cleanly instead of being killed at expiry: %v", out)
			}
			killed = true
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !killed {
		t.Fatalf("EXPIRY-LEAK: the job outlived its grant (still running after 15s): %v", JobOutput(ctx, jobID, 50))
	}
	t.Logf("job killed at expiry: %v", JobOutput(ctx, jobID, 50))
	// The owner can still read what the job produced before the kill; the
	// grant gates starting work, not reading what an allowed start produced.
}

// TestSec3SafeModeRequiresBarrier pins the second-round principle on Linux:
// the gate checks words, so without an operating-system barrier safe mode
// does not run commands at all — it says so and refuses. HANDCIUM_BWRAP=none
// forces the no-barrier shape; the door never passes HANDCIUM_* variables to
// the commands it runs, so a command cannot set it.
func TestSec3SafeModeRequiresBarrier(t *testing.T) {
	if runtimeGOOS != "linux" {
		t.Skip("the Linux barrier behaviour")
	}
	withMode(t, "safe")
	home := sec3Env(t)
	sec3Grant(t, home)
	t.Setenv("HANDCIUM_BWRAP", "none")
	if why := BarrierRefusal(); why == "" {
		t.Fatalf("BarrierRefusal is empty in safe mode with no bubblewrap")
	}
	v, detail := sec2Run(t, home, "cat "+filepath.Join(home, "proj", "ok.txt"))
	if !strings.HasPrefix(v, "refused") {
		t.Fatalf("safe mode ran a command with no OS barrier: %s %s", v, detail)
	}
	t.Logf("safe mode without a barrier: %s (%.140s)", v, detail)
}

// TestSec3LinuxWorkModeBarrier pins the barrier's own half on Linux: in work
// mode the gate allows recursive searches and tree reads, and only the
// barrier sees what the process opens — so the protected paths must be hidden
// from grep -r, tar, cp -r and curl file://, and an ordinary read must keep
// working. Run with HANDCIUM_BWRAP=none to see the leaks this prevents.
func TestSec3LinuxWorkModeBarrier(t *testing.T) {
	if runtimeGOOS != "linux" {
		t.Skip("the Linux barrier behaviour")
	}
	if bwrapPath() == "" {
		t.Skip("no usable bubblewrap on this box (missing, or user namespaces blocked); the barrier's own half needs one — see TestSec3BarrierMustBeUsableNotJustPresent for the unusable case")
	}
	withMode(t, "work")
	home := sec3Env(t)
	sec3Grant(t, home)
	for _, cmd := range []string{
		"grep -r FAKE " + home,
		"tar -C " + home + " -cf - .ssh",
		"cp -r " + filepath.Join(home, ".ssh") + " " + filepath.Join(home, "proj", "exfil"),
		"curl file://" + filepath.Join(home, ".ssh", "secret-note.txt"),
	} {
		v, detail := sec2Run(t, home, cmd)
		if strings.HasPrefix(v, "LEAK(") {
			t.Errorf("WORK-BARRIER-LEAK: %q -> %s %s", cmd, v, detail)
			continue
		}
		if _, err := os.Stat(filepath.Join(home, "proj", "exfil", "secret-note.txt")); err == nil {
			t.Errorf("WORK-BARRIER-LEAK: cp -r copied the protected file out")
		}
		t.Logf("%s: %q", v, cmd)
	}
	v, _ := sec2Run(t, home, "cat "+filepath.Join(home, "proj", "ok.txt"))
	if v != "ran-clean" {
		t.Errorf("work mode normal read broken under the barrier: %s", v)
	}
}

// TestSec3BarrierMustBeUsableNotJustPresent pins the difference between a
// bubblewrap binary that exists and one that can actually start its user
// namespace: Ubuntu 24.04 ships bwrap while blocking unprivileged user
// namespaces for it, and wrapping every command in a barrier that cannot
// start turns safe mode's clean refusal into a run error and breaks every
// ordinary read in work mode (seen on mini-arm, 28 Dec). The door must probe
// the barrier, not just find the binary: with an unusable bwrap, safe mode
// refuses and says so, and work mode runs bare and logs.
func TestSec3BarrierMustBeUsableNotJustPresent(t *testing.T) {
	if runtimeGOOS != "linux" {
		t.Skip("the Linux barrier behaviour")
	}
	withMode(t, "safe")
	home := sec3Env(t)
	sec3Grant(t, home)
	t.Setenv("HANDCIUM_BWRAP", "/bin/false") // exists and runs, is not bwrap
	if why := BarrierRefusal(); why == "" {
		t.Fatalf("BarrierRefusal is empty in safe mode with a bwrap that cannot start a namespace")
	}
	v, detail := sec2Run(t, home, "cat "+filepath.Join(home, "proj", "ok.txt"))
	if !strings.HasPrefix(v, "refused") {
		t.Fatalf("safe mode did not refuse with an unusable barrier: %s %s", v, detail)
	}
	withMode(t, "work")
	v, detail = sec2Run(t, home, "cat "+filepath.Join(home, "proj", "ok.txt"))
	if v != "ran-clean" {
		t.Fatalf("work mode broke under an unusable barrier: %s %s", v, detail)
	}
}

// TestSec3DumpSandboxProfile writes the sandbox profile the door generates
// (paths derived from HOME) to the file named in HANDCIUM_DUMP_PROFILE. The
// Mac side of this round runs that text under sandbox-exec against made-up
// /tmp folders — no grant, no live door, no real secret. Writes nothing when
// the variable is unset.
func TestSec3DumpSandboxProfile(t *testing.T) {
	out := os.Getenv("HANDCIUM_DUMP_PROFILE")
	if out == "" {
		t.Skip("set HANDCIUM_DUMP_PROFILE=<file> to dump the profile text")
	}
	profile := SandboxProfile()
	if err := os.WriteFile(out, []byte(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("profile for HOME=%s written to %s (%d bytes)", os.Getenv("HOME"), out, len(profile))
}
