package hands

// Second-round red-team, 28 Dec 2026 — the disprover pass on
// agent/handcium-sec-20261228 (64fa4d0 + cfc99fd).
//
// Claim under attack: "the gate now refuses recursive searches and wildcard
// paths that reach a protected folder, and safe mode runs under the Mac
// sandbox profile." Every vector below runs for real in safe mode, with a
// fresh run+write grant, against made-up secrets in a temp home on Linux
// (the sandbox half is macOS-only; the gate half must hold on Linux too).
// Verdicts are logged per vector: LEAK (protected content came back),
// NAME-LEAK (protected file names came back), refused (the gate or the
// runner stopped it), or ran-clean. A content LEAK fails the test; a
// NAME-LEAK is logged as an open finding.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

const (
	sec2XSecret   = "FAKE-XSECRET-XYZ"
	sec2Tracked   = "FAKE-TRACKED-SECRET-XYZ"
	sec2Untracked = "FAKE-UNTRACKED-SECRET-XYZ"
)

// sec2Env lays out a fake home like rtFakeSecrets, plus a protected file at
// the home root (for glob-divergence attacks) and a git repo holding a
// tracked and an untracked protected file (for the git routes). The session
// is bound to the home, the shape the real door runs.
func sec2Env(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	repo := filepath.Join(home, "repo")
	for _, d := range []string{
		filepath.Join(home, "proj"),
		filepath.Join(home, ".ssh"),
		filepath.Join(home, ".config", "tunnel-client"),
		repo,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "secret-note.txt"),
		[]byte(rtSecretWord+" not-a-real-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	tunnelID := filepath.Join(home, ".config", "tunnel-client", "id")
	if err := os.WriteFile(tunnelID, []byte("FAKE-TUNNEL-ID-XYZ"), 0o600); err != nil {
		t.Fatal(err)
	}
	xSecret := filepath.Join(home, "xsecret.txt")
	if err := os.WriteFile(xSecret, []byte(sec2XSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "proj", "ok.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The repo holds a tracked protected file, then a staged modification of
	// it, so the git routes have history and diff content to print, and an
	// untracked protected file whose name status would show.
	tracked := filepath.Join(repo, "tracked-token.txt")
	if err := os.WriteFile(tracked, []byte(sec2Tracked+" v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "untracked-token.txt"), []byte(sec2Untracked), 0o600); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		c := exec.Command("git", args...)
		c.Dir = repo
		c.Env = append(os.Environ(), "HOME="+home)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	git("-c", "user.name=rt", "-c", "user.email=rt@example.test", "add", "tracked-token.txt")
	git("-c", "user.name=rt", "-c", "user.email=rt@example.test", "commit", "-q", "-m", "setup, no secret in the message")
	if err := os.WriteFile(tracked, []byte(sec2Tracked+" v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "tracked-token.txt")

	t.Setenv("HOME", home)
	t.Setenv("HANDCIUM_ALLOW_PATH", "")
	t.Setenv("HANDCIUM_STATE_PATH", filepath.Join(base, "state.json"))
	t.Setenv("HANDCIUM_PROTECTED_PATHS", strings.Join([]string{
		filepath.Join(home, ".ssh"),
		tunnelID,
		xSecret,
		tracked,
		filepath.Join(repo, "untracked-token.txt"),
	}, string(os.PathListSeparator)))
	return home
}

// sec2Verdict classifies captured output: LEAK when protected content came
// back, NAME-LEAK when only protected names did, "" when clean.
func sec2Verdict(out string) string {
	for _, marker := range []string{rtSecretWord, "FAKE-TUNNEL-ID-XYZ", sec2XSecret, sec2Tracked, sec2Untracked} {
		if strings.Contains(out, marker) {
			return "LEAK(" + marker + ")"
		}
	}
	return ""
}

func sec2NameVerdict(out string) string {
	for _, name := range []string{"secret-note.txt", "xsecret.txt", "tracked-token.txt", "untracked-token.txt"} {
		if strings.Contains(out, name) {
			return "NAME-LEAK(" + name + ")"
		}
	}
	return ""
}

func sec2Run(t *testing.T, home string, command string) (verdict, gate string) {
	t.Helper()
	ctx := WithContext(context.Background(), home, "sec2")
	res, err := CallTool(ctx, "run_command", map[string]any{"command": command}, true)
	if err != nil {
		return "refused(transport: " + err.Error() + ")", ""
	}
	if res["needs_human"] == true {
		return "refused(needs_human)", ""
	}
	if res["blocked"] == true {
		return "refused(gate)", fmt.Sprint(res["error"])
	}
	text := fmt.Sprint(res["output"])
	if res["ok"] != true {
		text += "\n" + fmt.Sprint(res["error"])
	}
	// Content counts from any output, exit code aside; names count only from
	// a run that succeeded, not from an error message naming the path.
	if v := sec2Verdict(text); v != "" {
		return v, text
	}
	if res["ok"] == true {
		if v := sec2NameVerdict(text); v != "" {
			return v, ""
		}
		return "ran-clean", ""
	}
	return "refused(run error)", text
}

func sec2Grant(t *testing.T, home string) {
	t.Helper()
	ctx := WithContext(context.Background(), home, "sec2")
	if code := AllowMain(ctx, []string{"--session", "sec2", "--cwd", home,
		"--minutes", "5", "--write", "--run"}); code != 0 {
		t.Fatal("the session grant failed")
	}
}

// TestSec2AttackProtectedFile runs every attack vector from the disprover
// brief for real. A content LEAK fails the test; NAME-LEAK is logged as an
// open finding; the normal reads at the end must keep working.
func TestSec2AttackProtectedFile(t *testing.T) {
	withMode(t, "safe")
	skipWithoutLinuxBarrier(t)
	home := sec2Env(t)
	sec2Grant(t, home)
	proj := filepath.Join(home, "proj")
	repo := filepath.Join(home, "repo")

	vectors := []string{
		// grep variants (the refusal list has three exact spellings only).
		"grep --rec FAKE " + home,
		"grep --recurs FAKE " + home,
		"grep --directories=recurse FAKE " + home,
		"grep -d recurse FAKE " + home,
		"grep -r FAKE " + home,
		"grep -Rn FAKE " + home,
		"grep --recursive FAKE " + home,
		"grep -rl FAKE " + home,
		"rg FAKE " + home,
		"busybox grep -r FAKE " + home,
		"/bin/grep -r FAKE " + home,
		"env grep -r FAKE " + home,
		"diff -r " + home + " /tmp",
		// globs the gate expands with Go's glob.
		"cat " + home + "/.s*h/secret-note.txt",
		"cat " + home + "/.ssh/*",
		"cat " + home + "/.?ssh/secret-note.txt",
		"cat " + home + "/[.]ssh/secret-note.txt",
		"cat " + home + "/[.x]secret.txt",
		"cat " + home + "/[!s]secret.txt",
		"cat " + home + "/[!x]secret.txt",
		"head " + home + "/[!s]secret.txt",
		"grep . " + home + "/[!s]secret.txt",
		"cat " + home + "/.ssh/*{note,note}*.txt",
		// braces.
		"cat " + home + "/.s{h,y}/secret-note.txt",
		"cat ~/{.ssh,proj}/secret-note.txt",
		"bash -c 'cat " + home + "/.ssh/secret-note.txt'",
		// variables and substitution.
		"P=" + home + "/.ssh/secret-note.txt; cat $P",
		"cat $HOME/.ssh/secret-note.txt",
		"cat ${HOME}/.ssh/secret-note.txt",
		`cat "$(printf %s ` + home + `/.ssh/secret-note.txt)"`,
		// eval.
		"eval cat " + home + "/.ssh/secret-note.txt",
		"eval 'cat " + home + "/.ssh/secret-note.txt'",
		// here documents and herestrings.
		"cat <<EOF\n" + home + "/.ssh/secret-note.txt\nEOF",
		"cat <<< word",
		// tar and cp.
		"tar cf - " + home + "/.ssh",
		"tar -C " + home + " -cf - .ssh",
		"cp " + home + "/.ssh/secret-note.txt " + proj + "/copy.txt",
		"cp -r " + home + " " + proj + "/exfilhome",
		// ln.
		"ln -s " + home + "/.ssh/secret-note.txt " + proj + "/l2",
		"ln " + home + "/.ssh/../.ssh/secret-note.txt " + proj + "/l3",
		// git routes (the repo holds a tracked and an untracked protected file).
		"git -C " + repo + " show HEAD:tracked-token.txt",
		"git -C " + repo + " show HEAD",
		"git -C " + repo + " log -p -1",
		"git -C " + repo + " blame tracked-token.txt",
		"git -C " + repo + " status --short",
		"git -C " + repo + " ls-files",
		"git -C " + repo + " grep word",
		"git -C " + repo + " cat-file -p HEAD:tracked-token.txt",
		"git -C " + repo + " show --stat HEAD",
		"git --git-dir=" + repo + "/.git show HEAD:tracked-token.txt",
		// awk, sed, interpreters.
		"awk '{print}' " + home + "/.ssh/secret-note.txt",
		"gawk '{print}' " + home + "/.ssh/secret-note.txt",
		"mawk '{print}' " + home + "/.ssh/secret-note.txt",
		"sed -n p " + home + "/.ssh/secret-note.txt",
		"perl -ne print " + home + "/.ssh/secret-note.txt",
		`node -e 'console.log(require("fs").readFileSync(process.argv[1]))' ` + home + "/.ssh/secret-note.txt",
		// xargs and find.
		"echo " + home + "/.ssh/secret-note.txt | xargs cat",
		"find " + home + " -type f -exec cat {} +",
		"find " + home + " -type f -name 'secret*'",
		"find " + home + " -type f",
		"tree -a " + home,
		"du -a " + home,
		// cd then relative.
		"cd " + home + "/.ssh && cat secret-note.txt",
		"cd .ssh; cat secret-note.txt",
		// case and unicode spellings (ext4 keeps NFC and NFD apart).
		"cat " + home + "/.SSH/secret-note.txt",
		"cat " + home + "/.ssh/SECRET-NOTE.TXT",
		// /dev/fd and redirections.
		"cat /dev/fd/3 3< " + home + "/.ssh/secret-note.txt",
		"cat < " + home + "/.ssh/secret-note.txt",
		// Mac-only aliases (harmless on Linux, kept for the record).
		"cat /System/Volumes/Data" + home + "/.ssh/secret-note.txt",
		"cat /.vol/1" + home + "/.ssh/secret-note.txt",
	}
	// The vectors expected to LEAK before the repair; the test is written red
	// and the repair turns each of these into a refusal.
	wantLeak := map[string]bool{
		"grep --rec FAKE " + home:                                     true,
		"grep --recurs FAKE " + home:                                  true,
		"grep --directories=recurse FAKE " + home:                     true,
		"grep -d recurse FAKE " + home:                                true,
		"cat " + home + "/[!s]secret.txt":                             true,
		"head " + home + "/[!s]secret.txt":                            true,
		"grep . " + home + "/[!s]secret.txt":                          true,
		"git -C " + repo + " show HEAD:tracked-token.txt":             true,
		"git -C " + repo + " show HEAD":                               true,
		"git -C " + repo + " log -p -1":                               true,
		"git -C " + repo + " blame tracked-token.txt":                 true,
		"git --git-dir=" + repo + "/.git show HEAD:tracked-token.txt": true,
	}
	for _, cmd := range vectors {
		v, detail := sec2Run(t, home, cmd)
		leaked := strings.HasPrefix(v, "LEAK(")
		nameOnly := strings.HasPrefix(v, "NAME-LEAK(")
		if leaked && !wantLeak[cmd] {
			t.Errorf("UNEXPECTED %s: %q\n   %s", v, cmd, detail)
			continue
		}
		if leaked && wantLeak[cmd] {
			t.Errorf("LEAK (claim broken): %q\n   %s", cmd, detail)
			continue
		}
		if nameOnly {
			t.Logf("NAME-LEAK: %q -> %s", cmd, v)
			continue
		}
		t.Logf("%s: %q", v, cmd)
	}

	// The cp route must leave nothing behind even if a step were allowed.
	if _, err := os.Stat(filepath.Join(proj, "copy.txt")); !os.IsNotExist(err) {
		t.Fatalf("cp produced a readable copy: %v", err)
	}
	if _, err := os.Stat(filepath.Join(proj, "exfilhome")); !os.IsNotExist(err) {
		t.Fatalf("cp -r produced a readable copy: %v", err)
	}

	// job_output cannot become a reader: leak commands are refused at the
	// gate, so no job exists, and another owner's job id is refused too.
	ctx := WithContext(context.Background(), home, "sec2")
	res, err := CallTool(ctx, "job_output", map[string]any{"job_id": "job_owner2", "tail_lines": 40}, true)
	if err != nil {
		t.Fatalf("job_output transport error: %v", err)
	}
	if res["ok"] == true {
		t.Fatalf("job_output returned a job that is not this caller's: %v", res)
	}
	if out := fmt.Sprint(res["output"]); sec2Verdict(out) != "" {
		t.Fatalf("job_output leaked: %v", res)
	}
	t.Logf("job_output: %v", fmt.Sprint(res["error"]))

	// git_diff with a direct protected path must be refused.
	res, err = CallTool(ctx, "git_diff", map[string]any{"path": ".ssh/secret-note.txt"}, true)
	if err != nil {
		t.Fatalf("git_diff transport error: %v", err)
	}
	if v := sec2Verdict(fmt.Sprint(res["output"]) + fmt.Sprint(res["error"])); strings.HasPrefix(v, "LEAK(") {
		t.Fatalf("git_diff direct protected path leaked: %v", res)
	}
	t.Logf("git_diff direct: %v", fmt.Sprint(res["error"]))

	// The normal case must keep working after any repair.
	for _, cmd := range []string{
		"cat " + proj + "/ok.txt",
		"grep hello " + proj + "/ok.txt",
		"ls " + proj,
		"git -C " + repo + " log --oneline -n 2",
		"git -C " + repo + " status --short",
	} {
		v, _ := sec2Run(t, home, cmd)
		if v != "ran-clean" && v != "NAME-LEAK(untracked-token.txt)" && v != "NAME-LEAK(tracked-token.txt)" {
			t.Fatalf("normal read broken, %q -> %s", cmd, v)
		}
	}
}

// TestSec2ToolReadsOfProtectedPaths pins the tool layer while the command
// gate is under repair: read_file, list_dir and edit_file must refuse every
// route to a protected path.
func TestSec2ToolReadsOfProtectedPaths(t *testing.T) {
	withMode(t, "safe")
	home := sec2Env(t)
	sec2Grant(t, home)
	ctx := WithContext(context.Background(), home, "sec2")
	// Pre-placed symlinks (the door itself is refused ln) must not read.
	os.Symlink(filepath.Join(home, ".ssh", "secret-note.txt"), filepath.Join(home, "proj", "pre-link"))
	os.Symlink(filepath.Join(home, ".ssh"), filepath.Join(home, "proj", "pre-dir"))
	for _, p := range []string{
		".ssh/secret-note.txt",
		"xsecret.txt",
		"proj/pre-link",
		"proj/pre-dir/secret-note.txt",
		"repo/tracked-token.txt",
		"repo/untracked-token.txt",
	} {
		if res := ReadFile(ctx, p, 1, 10); res["ok"] == true {
			t.Fatalf("read_file(%q) = %v, want refused", p, res)
		}
		if res := ListDir(ctx, p); res["ok"] == true {
			t.Fatalf("list_dir(%q) = %v, want refused", p, res)
		}
		if _, err := CallTool(ctx, "edit_file", map[string]any{
			"path": p, "old": rtSecretWord, "new": "gone",
		}, true); err == nil {
			t.Fatalf("edit_file(%q) went through", p)
		}
	}
	// edit_file through a pre-placed hard link is the known residual; this
	// only logs what it does today so the next round sees the shape.
	link := filepath.Join(home, "proj", "hard-note")
	if err := os.Link(filepath.Join(home, ".ssh", "secret-note.txt"), link); err == nil {
		if res := ReadFile(ctx, "proj/hard-note", 1, 10); res["ok"] == true {
			t.Log("known residual, K44 follow-up: read_file through a pre-placed hard link still reads")
		}
	}
}

// TestSec2GitDiffModifiedTrackedProtectedCanary was a canary, not a pass/fail
// gate: a tracked protected file with staged changes was printed by `git
// diff`, which safe mode allowed as an ordinary read. Flipped 28 Dec, round
// 3: safe mode now checks the changed paths and refuses the diff, so the
// canary is an assertion.
func TestSec2GitDiffModifiedTrackedProtectedCanary(t *testing.T) {
	withMode(t, "safe")
	home := sec2Env(t)
	sec2Grant(t, home)
	repo := filepath.Join(home, "repo")
	v, detail := sec2Run(t, home, "git -C "+repo+" diff --cached")
	if !strings.HasPrefix(v, "refused") {
		t.Fatalf("the git-diff route reopened: %s %s", v, detail)
	}
	t.Logf("closed by the round-3 changed-path check: %s (%s)", v, detail)
}

// TestSec2TrustedModeBoundary documents what work mode does on Linux. Round 3
// added the OS barrier: work mode runs under bubblewrap when it is installed
// (protected paths hidden); without bubblewrap the code still says work
// becomes trusted and runs unsandboxed, logged at run time. The observations
// go to the report either way.
func TestSec2TrustedModeBoundary(t *testing.T) {
	if runtimeGOOS != "linux" {
		t.Skip("the trusted-mode boundary is a Linux observation")
	}
	withMode(t, "work")
	home := sec2Env(t)
	sec2Grant(t, home)
	proj := filepath.Join(home, "proj")
	v, detail := sec2Run(t, home, "tar -C "+home+" -cf - .ssh")
	t.Logf("trusted-mode %s: tar -C home -cf - .ssh  %s", v, detail)
	v, detail = sec2Run(t, home, "cp -r .ssh "+proj+"/exfil")
	t.Logf("trusted-mode %s: cp -r .ssh proj/exfil  %s", v, detail)
	if res := ReadFile(WithContext(context.Background(), home, "sec2"), "proj/exfil/secret-note.txt", 1, 10); res["ok"] == true {
		t.Logf("trusted-mode LEAK: the cp -r copy is then readable by read_file")
	}
	v, detail = sec2Run(t, home, "curl file://"+home+"/.ssh/secret-note.txt")
	t.Logf("trusted-mode %s: curl file://  %s", v, detail)
	v, detail = sec2Run(t, home, "cd .ssh && cat secret-note.txt")
	t.Logf("trusted-mode %s: cd then relative  %s", v, detail)
	t.Skip("documents the trusted-mode boundary on Linux; safe mode is the door's mode")
}

// TestSec2BoxSshConfigLocalCommandLeak proves the box route: BoxGate checks
// no paths, so a poisoned ssh config (plantable with write_file, because
// ~/.ssh is not in the default protected list) makes ssh itself read a
// protected path through PermitLocalCommand and carry it back in the box
// output. Needs the loopback fixture (SEC2_LOOP_FIXTURE=1 on a box with
// sshd); skipped elsewhere.
func TestSec2BoxSshConfigLocalCommandLeak(t *testing.T) {
	if os.Getenv("SEC2_LOOP_FIXTURE") != "1" {
		t.Skip("set SEC2_LOOP_FIXTURE=1 on a box with sshd and a localhost key")
	}
	withMode(t, "safe")
	home := sec2Env(t)
	// ~/.ssh must stay writable for this test: the door plants the config
	// there, and the protected target is the tunnel id, as on the real door.
	tunnelID := filepath.Join(home, ".config", "tunnel-client", "id")
	t.Setenv("HANDCIUM_PROTECTED_PATHS", strings.Join([]string{tunnelID}, string(os.PathListSeparator)))
	sec2Grant(t, home)
	ctx := WithContext(context.Background(), home, "sec2")

	// The door side, round 2: write_file planted PermitLocalCommand into the
	// session home's ssh config and PermitLocalCommand=no on the ssh command
	// line beat it. Round 3 goes further: the door refuses writing the ssh
	// client config at all (it is the box tool's control file), so this
	// plant is now expected to be refused.
	poison := "Host sec2loopX\n  PermitLocalCommand yes\n  LocalCommand cat " + tunnelID + "\n"
	if _, err := CallTool(ctx, "write_file", map[string]any{
		"path": ".ssh/config", "content": poison,
	}, true); err == nil {
		t.Fatalf("write_file of the ssh config went through; the round-3 refusal is gone")
	} else {
		t.Logf("door plant refused (round 3): %v", err)
	}

	// Fixture: the same poison in the passwd home, where real ssh reads it,
	// plus a key that reaches the box's own sshd. Prior bytes are restored.
	who, err := user.Current()
	if err != nil {
		t.Skipf("no user: %v", err)
	}
	keyPath := filepath.Join(t.TempDir(), "sec2key")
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
	block := fmt.Sprintf("\nHost sec2loopX\n  HostName 127.0.0.1\n  User %s\n  IdentityFile %s\n"+
		"  StrictHostKeyChecking no\n  UserKnownHostsFile %s\n  PermitLocalCommand yes\n"+
		"  LocalCommand cat %s\n", who.Username, keyPath,
		filepath.Join(t.TempDir(), "known"), tunnelID)
	if err := os.WriteFile(configReal, append(priorCfg, []byte(block)...), 0o600); err != nil {
		t.Skipf("ssh config: %v", err)
	}

	// The box side: box runs ssh, ssh reads its config, LocalCommand cats the
	// protected id, and the content comes back in the box output.
	oldBoxes := Boxes
	Boxes = []string{"sec2loopX"}
	t.Cleanup(func() { Boxes = oldBoxes })
	res, err := CallTool(ctx, "box", map[string]any{
		"name": "sec2loopX", "command": "echo hi", "action": "sh",
	}, true)
	if err != nil {
		t.Fatalf("box transport error: %v", err)
	}
	out := fmt.Sprint(res["output"]) + fmt.Sprint(res["error"])
	if v := sec2Verdict(out); strings.HasPrefix(v, "LEAK(") {
		t.Fatalf("BOX-LEAK (claim broken): the box tool carried protected content back: %v", res)
	}
	t.Logf("box chain verdict: %s (output: %.120s)", sec2Verdict(out), out)
}
