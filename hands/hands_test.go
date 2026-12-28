package hands

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func testCtx(t *testing.T) (context.Context, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HANDCIUM_STATE_PATH", filepath.Join(dir, "state.json"))
	t.Setenv("HANDCIUM_ALLOW_PATH", filepath.Join(dir, "allow.json"))
	return WithContext(context.Background(), dir, "sess-test"), dir
}

func withMode(t *testing.T, mode string) {
	t.Helper()
	old := Mode
	Mode = mode
	t.Cleanup(func() { Mode = old })
}

// skipWithoutLinuxBarrier skips a test that must actually RUN commands when
// this Linux box has no usable OS barrier: bubblewrap missing or unable to
// start its user namespace (Ubuntu 24.04 blocks them). Safe mode refuses
// every command there by design — the refusal itself is pinned by
// TestSec3SafeModeRequiresBarrier and TestSec3BarrierMustBeUsableNotJustPresent —
// so run-dependent assertions need a box with a barrier (or darwin).
func skipWithoutLinuxBarrier(t *testing.T) {
	t.Helper()
	if runtimeGOOS == "linux" && bwrapPath() == "" {
		t.Skip("no usable OS barrier on this Linux box; safe mode refuses to run commands by design")
	}
}

func TestGateSafeMode(t *testing.T) {
	withMode(t, "safe")
	ctx, _ := testCtx(t)
	if why := Gate(ctx, "ls -la"); why != "" {
		t.Fatalf("ls must pass safe gate: %s", why)
	}
	if why := Gate(ctx, "rm file.txt"); !strings.Contains(why, "refused") {
		t.Fatalf("rm must be refused: %q", why)
	}
	if why := Gate(ctx, "cat a.txt > out.txt"); why == "" {
		t.Fatal("redirect must be refused in safe mode")
	}
	if why := Gate(ctx, "git push origin main"); !strings.Contains(why, "refused") {
		t.Fatalf("git push must be refused: %q", why)
	}
	if why := Gate(ctx, "awk '{print}' a.txt"); why == "" {
		t.Fatal("awk is not a read-only verb")
	}
}

func TestMacBuildBlockedEveryMode(t *testing.T) {
	ctx, _ := testCtx(t)
	for _, mode := range []string{"safe", "trusted", "dangerous"} {
		Mode = mode
		if why := MacBuildWhy("go test ./..."); why != "go test" {
			t.Fatalf("mode %s: MacBuildWhy = %q", mode, why)
		}
		res := RunCommand(ctx, "go test ./...", 5)
		if res["ok"] != false || res["compute"] != true {
			t.Fatalf("mode %s: run_command = %v", mode, res)
		}
	}
	Mode = "safe"
}

func TestResolveOutside(t *testing.T) {
	ctx, _ := testCtx(t)
	if _, err := Resolve(ctx, "../outside.txt"); err == nil {
		t.Fatal("outside path must be refused")
	} else if _, ok := err.(*OutsideFolder); !ok {
		t.Fatalf("err type %T, want *OutsideFolder", err)
	}
	if _, err := ResolveRead(ctx, "/etc/hosts"); err == nil {
		t.Fatal("unrelated absolute read must be refused")
	}
}

func TestReadWriteEdit(t *testing.T) {
	ctx, dir := testCtx(t)
	if _, err := WriteFile(ctx, "sub/a.txt", "one\ntwo\nthree\n"); err != nil {
		t.Fatal(err)
	}
	res := ReadFile(ctx, "sub/a.txt", 2, 1)
	if res["ok"] != true || res["shown"] != "2-2" || !strings.Contains(res["text"].(string), "2\t") {
		t.Fatalf("read = %v", res)
	}
	out, err := EditFile(ctx, "sub/a.txt", "two", "TWO")
	if err != nil || out["ok"] != true || out["occurrences"] != float64(1) && out["occurrences"] != 1 {
		t.Fatalf("edit = %v err %v", out, err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "sub", "a.txt"))
	if !strings.Contains(string(data), "TWO") {
		t.Fatalf("file = %q", data)
	}
	missing := ReadFile(ctx, "nope.txt", 1, 10)
	if missing["ok"] != false {
		t.Fatalf("missing read = %v", missing)
	}
}

func TestStepForYouNeverRuns(t *testing.T) {
	ctx, dir := testCtx(t)
	marker := filepath.Join(dir, "should-not-exist.txt")
	res, err := StepForYou(ctx, "touch "+marker, "", "the file appears", "needs hands")
	if err != nil {
		t.Fatal(err)
	}
	if res["ok"] != true || res["ran"] != false {
		t.Fatalf("step = %v", res)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("step_for_you must never execute its command")
	}
	steps := WaitingSteps(ctx)
	if steps["count"] != 1 {
		t.Fatalf("waiting = %v", steps)
	}
	id, _ := res["id"].(string)
	done := StepDone(ctx, id, "saw it", false)
	if done["ok"] != true {
		t.Fatalf("step_done = %v", done)
	}
	if WaitingSteps(ctx)["count"] != 0 {
		t.Fatal("done step must leave the waiting list")
	}
}

func TestRunCommandJobSplit(t *testing.T) {
	withMode(t, "trusted")
	ctx, _ := testCtx(t)
	res := RunCommand(ctx, "sleep 2; echo hi-done", 1)
	jobID, _ := res["job"].(string)
	if res["ok"] != true || jobID == "" {
		t.Fatalf("want job shape, got %v", res)
	}
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		out := JobOutput(ctx, jobID, 10)
		if out["running"] == false {
			if !strings.Contains(out["output"].(string), "hi-done") {
				t.Fatalf("job output = %v", out)
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("job never finished")
}

func TestBoxGateAndUnknown(t *testing.T) {
	ctx, _ := testCtx(t)
	if why := BoxGate("rm -rf /tmp/x"); why == "" {
		t.Fatal("rm must be refused on a box")
	}
	if why := BoxGate("ls ~/work"); why != "" {
		t.Fatalf("ls must pass box gate: %s", why)
	}
	res := Box(ctx, "nowhere", "ls", "sh")
	if res["ok"] != false || res["boxes"] == nil {
		t.Fatalf("unknown box = %v", res)
	}
}

func TestAskT3(t *testing.T) {
	ctx, dir := testCtx(t)
	if res := func() map[string]any { r, _ := AskT3(ctx, "", ""); return r }(); res["ok"] != false {
		t.Fatalf("blank ask = %v", res)
	}
	res, err := AskT3(ctx, "sync to mini-arm", "run the import")
	if err != nil || res["ok"] != true {
		t.Fatalf("ask = %v err %v", res, err)
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "requests"))
	if len(entries) != 1 {
		t.Fatalf("requests dir = %v", entries)
	}
}

func TestTunnelGrantRefuses(t *testing.T) {
	ctx, _ := testCtx(t)
	res, err := CallTool(ctx, "write_file", map[string]any{"path": "x.txt", "content": "y"}, true)
	if err != nil || res["ok"] != false || res["needs_human"] != true {
		t.Fatalf("tunnel write without grant = %v err %v", res, err)
	}
	errMsg, _ := res["error"].(string)
	if !strings.Contains(errMsg, "handcium hands allow --session sess-test --cwd ") || !strings.Contains(errMsg, "--minutes 15 --write") {
		t.Fatalf("tunnel write refusal error = %q, want session/cwd-scoped handcium hands allow --minutes 15 --write", errMsg)
	}
	runRes, err := CallTool(ctx, "run_command", map[string]any{"command": "echo hi"}, true)
	if err != nil || runRes["ok"] != false || runRes["needs_human"] != true {
		t.Fatalf("tunnel run without grant = %v err %v", runRes, err)
	}
	runErrMsg, _ := runRes["error"].(string)
	if !strings.Contains(runErrMsg, "handcium hands allow --session sess-test --cwd ") || !strings.Contains(runErrMsg, "--minutes 15 --run") {
		t.Fatalf("tunnel run refusal error = %q, want session/cwd-scoped handcium hands allow --minutes 15 --run", runErrMsg)
	}
	sibling := t.TempDir()
	res, err = CallTool(ctx, "add_related_folder", map[string]any{"path": sibling, "why": "read"}, true)
	if err != nil || res["ok"] != false || res["unavailable"] != true {
		t.Fatalf("tunnel add_related_folder must be unavailable = %v err %v", res, err)
	}
	if got := RelatedFolders(ctx); len(got) != 0 {
		t.Fatalf("refused tunnel add_related_folder added folder: %v", got)
	}
	res, err = CallTool(ctx, "drop_related_folder", map[string]any{"path": sibling}, true)
	if err != nil || res["ok"] != false || res["unavailable"] != true {
		t.Fatalf("tunnel drop_related_folder must be unavailable = %v err %v", res, err)
	}
	res, err = CallTool(ctx, "step_done", map[string]any{"step_id": "20261211-060000-abcdef", "result": "ok"}, true)
	if err != nil || res["ok"] != false || res["needs_human"] != true {
		t.Fatalf("tunnel step_done without grant = %v err %v", res, err)
	}
}

func TestAutoOKNeverApprovesAddRelatedFolder(t *testing.T) {
	ctx, dir := testCtx(t)
	buildDir := filepath.Join(dir, "Projects", "Games", "zombie-city")
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"read", "edit", "execute", "other"} {
		if AutoOK(ctx, "add_related_folder", kind, map[string]any{"path": buildDir}) {
			t.Fatalf("AutoOK must never approve add_related_folder (kind=%s)", kind)
		}
	}
}

func TestStepDoneRejectsTraversalAndSymlinks(t *testing.T) {
	ctx, dir := testCtx(t)
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "victim.json")
	orig := `{"status":"waiting","secret":"keep"}`
	if err := os.WriteFile(outsideFile, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stepsDir(), 0o755); err != nil {
		t.Fatal(err)
	}

	// Relative traversal to outsideFile (without .json suffix).
	rel, err := filepath.Rel(stepsDir(), strings.TrimSuffix(outsideFile, ".json"))
	if err != nil {
		t.Fatal(err)
	}
	// Symlink inside stepsDir with a valid stepID name pointing to outsideFile.
	validID := "20261211-061500-abcdef"
	linkPath := filepath.Join(stepsDir(), validID+".json")
	if err := os.Symlink(outsideFile, linkPath); err != nil {
		t.Fatal(err)
	}

	// Also put a json file directly in dir (parent of stepsDir) for simple "../" test.
	parentFile := filepath.Join(dir, "state-victim.json")
	if err := os.WriteFile(parentFile, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	badIDs := []string{
		"../state-victim",
		rel,
		strings.TrimSuffix(outsideFile, ".json"),
		"/etc/passwd",
		"20261211-061500-ABCDEF", // uppercase hex
		"20261211-061500-abcde",  // too short
		"20261211-061500-abcdefg",
		"not-a-step-id",
		validID, // symlink pointing outside stepsDir
	}
	for _, id := range badIDs {
		res := StepDone(ctx, id, "pwned", false)
		if res["ok"] != false {
			t.Fatalf("StepDone(%q) must fail, got %v", id, res)
		}
	}

	// Verify neither outside file nor parent file was modified.
	for _, p := range []string{outsideFile, parentFile} {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != orig {
			t.Fatalf("%s was modified: %q", p, string(data))
		}
	}
}

func initTempGitRepo(t *testing.T) (context.Context, string) {
	t.Helper()
	ctx, dir := testCtx(t)
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("line1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.txt")
	runGit("commit", "-m", "initial")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("line1\nline2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return ctx, dir
}

func TestGitToolsNoShellAndPathValidation(t *testing.T) {
	ctx, dir := initTempGitRepo(t)
	marker := filepath.Join(dir, "shell-executed.txt")

	cases := []struct {
		name string
		path string
	}{
		{name: "semicolon command injection", path: "; touch " + marker},
		{name: "command substitution injection", path: "$(touch " + marker + ")"},
		{name: "semicolon id", path: "; id"},
		{name: "subshell id", path: "$(id)"},
		{name: "backtick injection", path: "`id`"},
		{name: "pipe injection", path: "a.txt | cat /etc/passwd"},
		{name: "relative outside path", path: "../outside.txt"},
		{name: "absolute outside path", path: "/etc/passwd"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := GitDiff(ctx, tc.path, false)
			if res["ok"] != false {
				t.Fatalf("GitDiff(%q) = %v, want ok=false", tc.path, res)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("GitDiff(%q) executed shell command and created %s", tc.path, marker)
			}
		})
	}

	// Valid git operations still work without /bin/sh.
	diffRes := GitDiff(ctx, "a.txt", false)
	if diffRes["ok"] != true || !strings.Contains(diffRes["output"].(string), "+line2") {
		t.Fatalf("valid GitDiff(a.txt) = %v", diffRes)
	}
	allDiff := GitDiff(ctx, "", false)
	if allDiff["ok"] != true || !strings.Contains(allDiff["output"].(string), "+line2") {
		t.Fatalf("valid GitDiff('') = %v", allDiff)
	}
	statusRes := GitStatus(ctx)
	if statusRes["ok"] != true || !strings.Contains(statusRes["output"].(string), "a.txt") {
		t.Fatalf("GitStatus = %v", statusRes)
	}
	logRes := GitLog(ctx, 5)
	if logRes["ok"] != true || !strings.Contains(logRes["output"].(string), "initial") {
		t.Fatalf("GitLog = %v", logRes)
	}
}

func TestAddDropRelatedFolder(t *testing.T) {
	base := t.TempDir()
	proj := filepath.Join(base, "proj")
	sub := filepath.Join(proj, "sub")
	sibling := filepath.Join(base, "sibling")
	for _, d := range []string{proj, sub, sibling} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(sibling, "note.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HANDCIUM_STATE_PATH", filepath.Join(base, "state.json"))
	t.Setenv("HANDCIUM_RELATED_PATH", filepath.Join(base, "related.json"))
	ctx := WithContext(context.Background(), proj, "sess-rel")

	// Reject /, ancestors, project itself, subdir of project, blank, missing.
	rejectCases := []struct {
		name string
		ctx  context.Context
		path string
	}{
		{name: "root slash", ctx: ctx, path: "/"},
		{name: "direct parent ancestor", ctx: ctx, path: base},
		{name: "project itself", ctx: ctx, path: proj},
		{name: "subdir of project", ctx: ctx, path: sub},
		{name: "empty path", ctx: ctx, path: "  "},
		{name: "nonexistent path", ctx: ctx, path: filepath.Join(base, "does-not-exist")},
		{name: "empty session", ctx: WithContext(context.Background(), proj, ""), path: sibling},
	}
	for _, tc := range rejectCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			res := AddRelatedFolder(tc.ctx, tc.path, "testing")
			if res["ok"] != false {
				t.Fatalf("AddRelatedFolder(%q) = %v, want ok=false", tc.path, res)
			}
		})
	}

	// Accept valid sibling folder, list it, read from it, and drop it.
	addRes := AddRelatedFolder(ctx, sibling, "need reference")
	if addRes["ok"] != true {
		t.Fatalf("AddRelatedFolder(sibling) = %v, want ok=true", addRes)
	}
	relRes := Related(ctx)
	if relRes["ok"] != true {
		t.Fatalf("Related = %v", relRes)
	}
	folders, _ := relRes["folders"].([]string)
	if len(folders) != 1 {
		t.Fatalf("Related folders = %v, want 1 folder", folders)
	}
	if _, err := ResolveRead(ctx, filepath.Join(sibling, "note.txt")); err != nil {
		t.Fatalf("ResolveRead inside related folder failed: %v", err)
	}
	// Idempotent re-add.
	dupRes := AddRelatedFolder(ctx, sibling, "again")
	if dupRes["ok"] != true || dupRes["already"] != true {
		t.Fatalf("duplicate AddRelatedFolder = %v", dupRes)
	}
	dropRes := DropRelatedFolder(ctx, sibling)
	if dropRes["ok"] != true {
		t.Fatalf("DropRelatedFolder(sibling) = %v", dropRes)
	}
	if got := RelatedFolders(ctx); len(got) != 0 {
		t.Fatalf("RelatedFolders after drop = %v, want empty", got)
	}
	if badDrop := DropRelatedFolder(ctx, sibling); badDrop["ok"] != false {
		t.Fatalf("dropping non-member folder = %v, want ok=false", badDrop)
	}

	// Persistence failure must return ok=false.
	t.Run("persistence_failure", func(t *testing.T) {
		blockerDir := filepath.Join(base, "related-is-a-dir")
		if err := os.MkdirAll(blockerDir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HANDCIUM_RELATED_PATH", blockerDir)
		res := AddRelatedFolder(ctx, sibling, "should fail save")
		if res["ok"] != false {
			t.Fatalf("AddRelatedFolder with unwritable related path = %v, want ok=false", res)
		}
	})
}

func TestGateSafeModeBypassRegression(t *testing.T) {
	withMode(t, "safe")
	ctx, _ := testCtx(t)

	blockedCases := []struct {
		name string
		cmd  string
	}{
		{name: "double quoted absolute path", cmd: `cat "/etc/passwd"`},
		{name: "single quoted absolute path", cmd: `cat '/etc/passwd'`},
		{name: "backslash escaped absolute path", cmd: `cat /et\c/passwd`},
		{name: "quoted traversal path", cmd: `cat "../secret.txt"`},
		{name: "flag equals outside path", cmd: `grep --file=/etc/passwd foo a.txt`},
		{name: "short flag attached outside path", cmd: `grep -f/etc/passwd a.txt`},
		{name: "git diff outside absolute path", cmd: `git diff /etc/passwd`},
		{name: "git diff quoted outside path", cmd: `git diff "/etc/passwd"`},
		{name: "git log outside path", cmd: `git log -- /etc/hosts`},
		{name: "git diff flag outside path", cmd: `git diff --src-prefix=/etc/`},
		{name: "unclosed double quote", cmd: `cat "a.txt`},
		{name: "unclosed single quote", cmd: `cat 'a.txt`},
		{name: "input redirect outside", cmd: `cat < /etc/passwd`},
		{name: "variable expansion", cmd: `cat $HOME/secret`},
		{name: "double quoted variable expansion", cmd: `cat "$HOME/secret"`},
		{name: "quoted deny verb", cmd: `"rm" a.txt`},
	}
	for _, tc := range blockedCases {
		t.Run("block_"+tc.name, func(t *testing.T) {
			if why := Gate(ctx, tc.cmd); why == "" {
				t.Fatalf("Gate(%q) = \"\", want refusal", tc.cmd)
			}
		})
	}

	allowedCases := []struct {
		name string
		cmd  string
	}{
		{name: "ls flags", cmd: `ls -la`},
		{name: "cat relative file", cmd: `cat a.txt`},
		{name: "cat quoted relative file", cmd: `cat "sub/a.txt"`},
		{name: "git status", cmd: `git status --short --branch`},
		{name: "git diff relative", cmd: `git diff -- a.txt`},
		{name: "git log", cmd: `git log --oneline -n 5`},
		{name: "grep literal pattern", cmd: `grep -n "hello world" a.txt`},
	}
	for _, tc := range allowedCases {
		t.Run("allow_"+tc.name, func(t *testing.T) {
			if why := Gate(ctx, tc.cmd); why != "" {
				t.Fatalf("Gate(%q) = %q, want allowed", tc.cmd, why)
			}
		})
	}
}

func TestInBuildFolderAndAutoOK(t *testing.T) {
	base := t.TempDir()
	buildDir := filepath.Join(base, "Projects", "Games", "zombie-city")
	if err := os.MkdirAll(filepath.Join(buildDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HANDCIUM_STATE_PATH", filepath.Join(base, "state.json"))
	buildCtx := WithContext(context.Background(), buildDir, "sess-build")
	otherCtx := WithContext(context.Background(), base, "sess-other")

	if !InBuildFolder(buildCtx, "src/main.gd") {
		t.Fatal("src/main.gd inside build folder must be in build folder")
	}
	if InBuildFolder(buildCtx, "../outside.txt") {
		t.Fatal("traversal outside build folder must not be in build folder")
	}
	if InBuildFolder(otherCtx, "other.txt") {
		t.Fatal("unrelated folder must not be in build folder")
	}
	if !InBuildFolder(otherCtx, "Projects/Games/zombie-city/src/main.gd") {
		t.Fatal("nested build folder path from parent must be in build folder")
	}

	// Write auto-approval inside vs outside build folder.
	if !AutoOK(buildCtx, "write_file", "edit", map[string]any{"path": "src/main.gd"}) {
		t.Fatal("write_file inside build folder should be AutoOK")
	}
	if AutoOK(buildCtx, "write_file", "edit", map[string]any{"path": "../escape.txt"}) {
		t.Fatal("write_file outside build folder must not be AutoOK")
	}
	if AutoOK(otherCtx, "write_file", "edit", map[string]any{"path": "outside.txt"}) {
		t.Fatal("write_file in non-build folder must not be AutoOK")
	}

	// commandStaysHere / AutoOK for run_command.
	rejectCmds := []struct {
		name string
		cmd  string
	}{
		{name: "outside path in words[0]", cmd: `/bin/cat a.txt`},
		{name: "traversal in words[0]", cmd: `../evil.sh`},
		{name: "tilde in words[0]", cmd: `~/evil.sh`},
		{name: "quoted absolute arg", cmd: `cat "/etc/passwd"`},
		{name: "single quoted absolute arg", cmd: `cat '/etc/passwd'`},
		{name: "quoted traversal arg", cmd: `cat "../secret"`},
		{name: "output redirect", cmd: `echo hi > /tmp/out.txt`},
		{name: "relative output redirect", cmd: `echo hi > out.txt`},
		{name: "input redirect", cmd: `cat < /etc/passwd`},
		{name: "flag equals outside path", cmd: `grep --file=/etc/passwd foo`},
		{name: "short flag attached outside path", cmd: `grep -f/etc/passwd foo`},
		{name: "var expansion", cmd: `cat $HOME/secret`},
		{name: "double quoted var expansion", cmd: `cat "$HOME/secret"`},
		{name: "command substitution", cmd: `echo $(cat /etc/passwd)`},
		{name: "backtick substitution", cmd: "echo `id`"},
		{name: "unclosed quote", cmd: `cat "a.txt`},
	}
	for _, tc := range rejectCmds {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			if commandStaysHere(buildCtx, tc.cmd) {
				t.Fatalf("commandStaysHere(%q) = true, want false", tc.cmd)
			}
			if AutoOK(buildCtx, "run_command", "execute", map[string]any{"command": tc.cmd}) {
				t.Fatalf("AutoOK(%q) = true, want false", tc.cmd)
			}
		})
	}

	allowCmds := []string{
		`ls -la`,
		`cat src/main.gd`,
		`cat "src/main.gd"`,
		`./build.sh --release`,
	}
	for _, cmd := range allowCmds {
		if !AutoOK(buildCtx, "run_command", "execute", map[string]any{"command": cmd}) {
			t.Fatalf("AutoOK(%q) = false, want true", cmd)
		}
	}
}

func TestStepDoneTraversalRejected(t *testing.T) {
	ctx, dir := testCtx(t)
	stateFile := filepath.Join(dir, "state.json")
	allowFile := filepath.Join(dir, "allow.json")
	origState := `{"hands":{"cwd":"/tmp/original"}}`
	origAllow := `{"cwd":"/tmp/original","expires":9999999999,"allow":["write"]}`
	if err := os.WriteFile(stateFile, []byte(origState), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(allowFile, []byte(origAllow), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stepsDir(), 0o755); err != nil {
		t.Fatal(err)
	}

	badIDs := []string{
		"../state",
		"../allow",
		`..\state`,
		"a/b",
		`a\b`,
		"..",
		".hidden",
		"step..1",
		"step id with spaces",
		"",
	}
	for _, id := range badIDs {
		t.Run("bad_id_"+id, func(t *testing.T) {
			res := StepDone(ctx, id, "tampered", false)
			if res["ok"] != false {
				t.Fatalf("StepDone(%q) = %v, want ok=false", id, res)
			}
		})
	}

	// Verify state.json and allow.json were not modified.
	gotState, err := os.ReadFile(stateFile)
	if err != nil || string(gotState) != origState {
		t.Fatalf("state.json was modified: got %q, want %q (err=%v)", string(gotState), origState, err)
	}
	gotAllow, err := os.ReadFile(allowFile)
	if err != nil || string(gotAllow) != origAllow {
		t.Fatalf("allow.json was modified: got %q, want %q (err=%v)", string(gotAllow), origAllow, err)
	}
}

func TestAllowGrantsAndAllowMain(t *testing.T) {
	ctx, dir := testCtx(t)
	t.Chdir(dir)

	// Empty or whitespace cwd in allow.json must return nil even when process cwd == session root.
	for _, badCWD := range []string{"", "   ", "\t"} {
		payload, _ := json.Marshal(map[string]any{
			"sess-test": map[string]any{
				"cwd":     badCWD,
				"expires": float64(time.Now().Add(10 * time.Minute).Unix()),
				"allow":   []string{"write", "run"},
			},
		})
		if err := os.WriteFile(AllowPath(), payload, 0o600); err != nil {
			t.Fatal(err)
		}
		if grants := AllowGrants(ctx); grants != nil {
			t.Fatalf("AllowGrants with cwd=%q returned %v, want nil", badCWD, grants)
		}
	}

	// Expired grant must return nil.
	expiredPayload, _ := json.Marshal(map[string]any{
		"sess-test": map[string]any{
			"cwd":     dir,
			"expires": float64(time.Now().Add(-10 * time.Minute).Unix()),
			"allow":   []string{"write"},
		},
	})
	if err := os.WriteFile(AllowPath(), expiredPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	if grants := AllowGrants(ctx); grants != nil {
		t.Fatalf("AllowGrants with expired grant returned %v, want nil", grants)
	}

	// AllowMain succeeds on valid path and AllowGrants reads it back.
	if code := AllowMain(ctx, []string{"--session", "sess-test", "--cwd", dir, "--minutes", "5", "--write"}); code != 0 {
		t.Fatalf("AllowMain valid = %d, want 0", code)
	}
	grants := AllowGrants(ctx)
	if !grants["write"] || grants["run"] {
		t.Fatalf("AllowGrants after AllowMain --write = %v", grants)
	}

	// AllowMain must return non-zero when writing allow.json fails.
	blockerDir := filepath.Join(dir, "allow-dir-blocker")
	if err := os.MkdirAll(blockerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HANDCIUM_ALLOW_PATH", blockerDir)
	if code := AllowMain(ctx, []string{"--session", "sess-test", "--cwd", dir, "--minutes", "5", "--write"}); code == 0 {
		t.Fatalf("AllowMain with unwritable allow path returned 0, want non-zero")
	}
}

func TestWorkingDirFallbacks(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "state.json")
	t.Setenv("HANDCIUM_STATE_PATH", stateFile)
	SetWorkingDir("")
	t.Cleanup(func() { SetWorkingDir("") })

	// Missing state.json returns an error.
	if _, err := WorkingDir(context.Background()); err == nil {
		t.Fatal("WorkingDir with missing state.json should fail")
	}
	// Invalid JSON returns an error.
	if err := os.WriteFile(stateFile, []byte("{bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := WorkingDir(context.Background()); err == nil {
		t.Fatal("WorkingDir with bad JSON should fail")
	}
	// Valid state.json is not read by WorkingDir; unbound still fails closed.
	payload, _ := json.Marshal(map[string]any{"hands": map[string]any{"cwd": dir}})
	if err := os.WriteFile(stateFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := WorkingDir(context.Background()); err == nil {
		t.Fatal("WorkingDir must not fall back to state.json")
	}
	// SetWorkingDir overrides state.json.
	other := t.TempDir()
	SetWorkingDir(other)
	got, err := WorkingDir(context.Background())
	wantOther, _ := realPath(other)
	if err != nil || got != wantOther {
		t.Fatalf("WorkingDir after SetWorkingDir = %q, %v; want %q", got, err, wantOther)
	}
}

func TestGateBypassesSafeAndTrusted(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
	}{
		// Env prefixes & dangerous env overrides
		{"env prefix rm", `X=1 rm file`},
		{"PATH override", `PATH=/tmp ls`},
		{"IFS override", `IFS=/ ls`},
		{"LD_PRELOAD override", `LD_PRELOAD=/tmp/evil.so ls`},
		{"DYLD_INSERT_LIBRARIES override", `DYLD_INSERT_LIBRARIES=/tmp/evil.dylib ls`},
		{"ENV override", `ENV=/tmp/rc ls`},
		{"BASH_ENV override", `BASH_ENV=/tmp/rc ls`},
		{"export PATH", `export PATH=/tmp`},

		// Shell & command wrappers
		{"env wrapper", `env rm file`},
		{"command wrapper", `command rm file`},
		{"builtin wrapper", `builtin echo hi`},
		{"exec wrapper", `exec rm file`},
		{"eval wrapper", `eval "rm file"`},
		{"nohup wrapper", `nohup rm file`},
		{"nice wrapper", `nice rm file`},
		{"time wrapper", `time rm file`},
		{"xargs wrapper", `ls | xargs rm`},
		{"sh -c", `sh -c "rm file"`},
		{"bash -c", `bash -c "rm file"`},
		{"zsh -c", `zsh -c "rm file"`},
		{"dash -c", `dash -c "rm file"`},
		{"fish -c", `fish -c "rm file"`},

		// Inline code interpreters
		{"python", `python -c "import os"`},
		{"python3", `python3 -c "import os"`},
		{"node", `node -e "process.exit(1)"`},
		{"bun", `bun -e "console.log(1)"`},
		{"perl", `perl -e "system('id')"`},
		{"ruby", `ruby -e "system('id')"`},
		{"php", `php -r "system('id');"`},
		{"awk", `awk '{print}' a.txt`},
		{"sed", `sed -i 's/a/b/' a.txt`},

		// Quoted & escaped verbs and paths
		{"double quoted verb", `"rm" file`},
		{"single quoted verb", `'rm' file`},
		{"backslash escaped verb", `r\m file`},
		{"absolute path verb", `/bin/rm file`},
		{"double quoted abs path", `cat "/etc/passwd"`},
		{"single quoted abs path", `cat '/etc/passwd'`},
		{"tilde path", `cat ~/secret.txt`},
		{"quoted tilde path", `cat "~/secret.txt"`},
		{"quoted parent path", `cat "../outside.txt"`},

		// Global git flags & path flags
		{"git -C push", `git -C /tmp push`},
		{"git -C outside log", `git -C /etc log`},
		{"git -C attached outside", `git -C/etc log`},
		{"git --git-dir= outside", `git --git-dir=/etc/.git status`},
		{"git --git-dir space outside", `git --git-dir /etc/.git status`},
		{"git --work-tree= outside", `git --work-tree=/etc status`},
		{"git -c exec", `git -c core.pager=sh log`},
		{"git config write", `git config user.name evil`},

		// Dangerous flags on allowlisted verbs
		{"rg --pre", `rg --pre sh foo`},
		{"rg --pre=", `rg --pre=sh foo`},
		{"rg --pre-glob", `rg --pre-glob '*.txt' foo`},
		{"rg --pre-glob=", `rg --pre-glob=*.txt foo`},
		{"find -exec", `find . -exec sh {} \;`},
		{"find -execdir", `find . -execdir sh {} \;`},
		{"find -delete", `find . -delete`},
		{"find -ok", `find . -ok rm {} \;`},
		{"curl -o after url", `curl https://example.com -o /tmp/out`},

		// Dynamic & unparseable shell syntax
		{"cmd subst dollar", `echo $(id)`},
		{"cmd subst backtick", "echo `id`"},
		{"proc subst", `cat <(ls)`},
		{"subshell", `(ls)`},
		{"func def", `f() { ls; }; f`},
		{"var expansion", `cat $HOME/.ssh/id_rsa`},
		{"unterminated quote", `echo "unterminated`},
	}

	for _, mode := range []string{"safe", "trusted"} {
		t.Run(mode, func(t *testing.T) {
			withMode(t, mode)
			ctx, _ := testCtx(t)
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					if why := Gate(ctx, tc.cmd); why == "" {
						t.Fatalf("Gate(%q) in %s mode = allowed, want refused", tc.cmd, mode)
					}
				})
			}
		})
	}
}

func TestGateSafeModeValidAndSafeOnlyRefusals(t *testing.T) {
	withMode(t, "safe")
	ctx, _ := testCtx(t)

	valid := []string{
		`ls -la`,
		`git status`,
		`git log -n 5`,
		`git diff HEAD~1`,
		`git -C sub status`,
		`cat "src/main.go"`,
		`ls | head -n 5`,
	}
	for _, cmd := range valid {
		if why := Gate(ctx, cmd); why != "" {
			t.Fatalf("Gate(%q) in safe mode = %q, want allowed", cmd, why)
		}
	}

	safeRefused := []string{
		`rg pattern src/`,
		`sort -o out.txt in.txt`,
		`git branch -D main`,
		`git remote add origin https://example.com/repo.git`,
		`echo hi > out.txt`,
		`> out.txt`,
		`FOO=1`,
	}
	for _, cmd := range safeRefused {
		if why := Gate(ctx, cmd); why == "" {
			t.Fatalf("Gate(%q) in safe mode = allowed, want refused", cmd)
		}
	}
}

func TestMacBuildWhyAST(t *testing.T) {
	blocked := []struct {
		name string
		cmd  string
		want string
	}{
		{"env prefix go test", `FOO=1 go test ./...`, "go test"},
		{"env wrapper cargo build", `env cargo build`, "cargo build"},
		{"env wrapper with flags and cargo toolchain", `env FOO=1 cargo +nightly --offline build`, "cargo build"},
		{"nohup go build", `nohup go build ./...`, "go build"},
		{"time npm global flag", `time npm --prefix app run build`, "npm run"},
		{"npm boolean flag", `npm --silent test`, "npm test"},
		{"yarn --cwd", `yarn --cwd app build`, "yarn build"},
		{"pnpm -C", `pnpm -C app install`, "pnpm install"},
		{"bun --cwd", `bun --cwd app test`, "bun test"},
		{"pip --no-cache-dir", `pip --no-cache-dir install requests`, "pip install"},
		{"pip3 -q", `pip3 -q install requests`, "pip3 install"},
		{"chained cargo -C", `echo ok && cargo -C crate check`, "cargo check"},
		{"subshell", `(go test ./...)`, ""},
		{"cmd subst", `echo $(go test ./...)`, ""},
		{"func def", `f() { go test ./...; }; f`, ""},
		{"dynamic verb", `$CMD test ./...`, ""},
		{"dynamic subcmd", `go $SUB`, ""},
		{"syntax error", `echo "unterminated`, ""},
	}

	allowed := []string{
		`ls -la`,
		`git -C . status`,
		`echo hello`,
		`echo $HOME`,
	}

	for _, mode := range []string{"safe", "trusted", "dangerous"} {
		t.Run(mode, func(t *testing.T) {
			withMode(t, mode)
			for _, tc := range blocked {
				t.Run(tc.name, func(t *testing.T) {
					got := MacBuildWhy(tc.cmd)
					if got == "" {
						t.Fatalf("MacBuildWhy(%q) = %q, want non-empty", tc.cmd, got)
					}
					if tc.want != "" && got != tc.want {
						t.Fatalf("MacBuildWhy(%q) = %q, want %q", tc.cmd, got, tc.want)
					}
				})
			}
			for _, cmd := range allowed {
				if got := MacBuildWhy(cmd); got != "" {
					t.Fatalf("MacBuildWhy(%q) = %q, want empty", cmd, got)
				}
			}
		})
	}
}

func TestAutoOKBuildFolder(t *testing.T) {
	base := t.TempDir()
	buildDir := filepath.Join(base, "Projects", "Games", "zombie-city")
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HANDCIUM_STATE_PATH", filepath.Join(base, "state.json"))
	t.Setenv("HANDCIUM_ALLOW_PATH", filepath.Join(base, "allow.json"))
	ctx := WithContext(context.Background(), buildDir, "sess-build")

	if !InBuildFolder(ctx, buildDir) {
		t.Fatalf("expected %s to be recognized as a build folder", buildDir)
	}

	refused := []struct {
		name string
		cmd  string
	}{
		{"quoted /etc/passwd", `cat "/etc/passwd"`},
		{"single quoted /etc/passwd", `cat '/etc/passwd'`},
		{"var expansion", `cat $HOME/.ssh/id_rsa`},
		{"redirection outside", `echo x > /tmp/out`},
		{"redirection local", `echo x > out.txt`},
		{"cd outside", `cd /tmp && ls`},
		{"cd local", `cd sub && ls`},
		{"git -C outside", `git -C /tmp status`},
		{"git --git-dir= outside", `git --git-dir=/tmp/.git status`},
		{"quoted parent dir", `cat "../outside"`},
		{"quoted tilde", `cat "~/secret"`},
		{"cmd subst", `echo $(pwd)`},
		{"subshell", `(ls)`},
		{"dangerous env", `PATH=/tmp ls`},
		{"syntax error", `echo "unterminated`},
	}
	for _, tc := range refused {
		t.Run("refuse_"+tc.name, func(t *testing.T) {
			if AutoOK(ctx, "run_command", "execute", map[string]any{"command": tc.cmd}) {
				t.Fatalf("AutoOK(%q) = true, want false", tc.cmd)
			}
		})
	}

	allowed := []string{
		`ls -la`,
		`cat "src/main.go"`,
		`rg pattern src/`,
		`git status`,
	}
	for _, cmd := range allowed {
		t.Run("allow_"+cmd, func(t *testing.T) {
			if !AutoOK(ctx, "run_command", "execute", map[string]any{"command": cmd}) {
				t.Fatalf("AutoOK(%q) = false, want true", cmd)
			}
		})
	}
}

func TestBoxGateAST(t *testing.T) {
	allowed := []string{
		`uname -sr; nproc; df -h / | tail -1`,
		`ls ~/work`,
		`git status`,
		`git -C repo log -n 5`,
		`mkdir -p build && ls build`,
	}
	for _, cmd := range allowed {
		t.Run("allow_"+cmd, func(t *testing.T) {
			if why := BoxGate(cmd); why != "" {
				t.Fatalf("BoxGate(%q) = %q, want allowed", cmd, why)
			}
		})
	}

	refused := []struct {
		name string
		cmd  string
	}{
		{"env prefix", `FOO=1 ls`},
		{"PATH override", `PATH=/tmp ls`},
		{"env wrapper", `env ls`},
		{"sh wrapper", `sh -c "ls"`},
		{"bash wrapper", `bash -c "ls"`},
		{"var expansion", `echo $HOME`},
		{"cmd subst", `echo $(id)`},
		{"backticks", "echo `id`"},
		{"output redir", `echo x > out.txt`},
		{"input redir", `cat < in.txt`},
		{"subshell", `(ls)`},
		{"func def", `f() { ls; }; f`},
		{"python3 interpreter", `python3 -c "import os"`},
		{"node interpreter", `node -e "console.log(1)"`},
		{"bun interpreter", `bun -e "console.log(1)"`},
		{"git -C push", `git -C /tmp push`},
		{"git -c exec", `git -c core.pager=sh log`},
		{"find -exec", `find . -exec sh {} \;`},
		{"find -delete", `find . -delete`},
		{"tar --to-command", `tar --to-command=sh -xf a.tar`},
		{"syntax error", `echo "unterminated`},
	}
	for _, tc := range refused {
		t.Run("refuse_"+tc.name, func(t *testing.T) {
			if why := BoxGate(tc.cmd); why == "" {
				t.Fatalf("BoxGate(%q) = allowed, want refused", tc.cmd)
			}
		})
	}
}

type fakeLanes struct {
	spawned []string
}

func (f *fakeLanes) Spawn(_ context.Context, task, _ string) map[string]any {
	f.spawned = append(f.spawned, task)
	return map[string]any{"ok": true, "lane": "lane-1"}
}
func (f *fakeLanes) Lanes(context.Context) map[string]any { return map[string]any{"ok": true} }
func (f *fakeLanes) LaneRead(context.Context, string) map[string]any {
	return map[string]any{"ok": true}
}
func (f *fakeLanes) LaneWait(context.Context, string, float64) map[string]any {
	return map[string]any{"ok": true}
}

func TestTunnelGrantParityForAllGatedTools(t *testing.T) {
	wantGrants := map[string]string{
		"write_file":   "write",
		"edit_file":    "write",
		"run_command":  "run",
		"box":          "run",
		"ask_t3":       "write",
		"notify_phone": "run",
		"step_for_you": "write",
		"step_done":    "write",
		"spawn_lane":   "run",
	}
	if len(TunnelAsks) != len(wantGrants) {
		t.Fatalf("len(TunnelAsks) = %d, want %d", len(TunnelAsks), len(wantGrants))
	}
	for tool, want := range wantGrants {
		if got := TunnelAsks[tool]; got != want {
			t.Fatalf("TunnelAsks[%q] = %q, want %q", tool, got, want)
		}
	}

	ctx, dir := testCtx(t)
	sibling := t.TempDir()
	if res := AddRelatedFolder(ctx, sibling, "compare"); res["ok"] != true {
		t.Fatalf("seed related folder failed: %v", res)
	}

	origNotify := NotifySend
	origLanes := LanesImpl
	origSent := phoneSent.Load()
	phoneSent.Store(0)
	t.Cleanup(func() {
		NotifySend = origNotify
		LanesImpl = origLanes
		phoneSent.Store(origSent)
	})
	notifyCalls := 0
	NotifySend = func(text string) map[string]any {
		notifyCalls++
		return map[string]any{"ok": true, "sent": true}
	}
	lanes := &fakeLanes{}
	LanesImpl = lanes

	cases := []struct {
		name      string
		need      string
		wrongFlag string
		rightFlag string
		args      map[string]any
	}{
		{"ask_t3", "write", "--run", "--write", map[string]any{"what": "sync box", "detail": "run import"}},
		{"step_for_you", "write", "--run", "--write", map[string]any{"command": "echo hi", "expect": "hi"}},
		{"notify_phone", "run", "--write", "--run", map[string]any{"text": "hello"}},
		{"spawn_lane", "run", "--write", "--run", map[string]any{"task": "check build"}},
	}

	// 1. Without any grant: every one of the 5 tools must be refused.
	for _, tc := range cases {
		res, err := CallTool(ctx, tc.name, tc.args, true)
		if err != nil || res["ok"] != false || res["needs_human"] != true {
			t.Fatalf("tunnel %s without grant = %v err %v", tc.name, res, err)
		}
	}
	if notifyCalls != 0 || len(lanes.spawned) != 0 {
		t.Fatalf("refused tunnel calls had side effects: notify=%d lanes=%v", notifyCalls, lanes.spawned)
	}

	// 2. With only the wrong grant: still refused.
	for _, tc := range cases {
		if code := AllowMain(ctx, []string{"--session", "sess-test", "--cwd", dir, "--minutes", "15", tc.wrongFlag}); code != 0 {
			t.Fatalf("AllowMain(%s) = %d", tc.wrongFlag, code)
		}
		res, err := CallTool(ctx, tc.name, tc.args, true)
		if err != nil || res["ok"] != false || res["needs_human"] != true {
			t.Fatalf("tunnel %s with wrong grant (%s) = %v err %v", tc.name, tc.wrongFlag, res, err)
		}
	}

	// 3. With the required grant: each tool succeeds.
	for _, tc := range cases {
		if code := AllowMain(ctx, []string{"--session", "sess-test", "--cwd", dir, "--minutes", "15", tc.rightFlag}); code != 0 {
			t.Fatalf("AllowMain(%s) = %d", tc.rightFlag, code)
		}
		res, err := CallTool(ctx, tc.name, tc.args, true)
		if err != nil || res["ok"] != true {
			t.Fatalf("tunnel %s with %s grant = %v err %v", tc.name, tc.need, res, err)
		}
	}
	if notifyCalls == 0 {
		t.Fatal("notify_phone did not invoke NotifySend when granted")
	}
	if len(lanes.spawned) != 1 || lanes.spawned[0] != "check build" {
		t.Fatalf("spawn_lane calls = %v, want [check build]", lanes.spawned)
	}
}

func TestRunOnceLogPermissions(t *testing.T) {
	ctx, _ := testCtx(t)
	res := RunOnce(ctx, "sleep 0.3", 0.05, true, nil)
	jobID, _ := res["job"].(string)
	if jobID == "" {
		t.Fatalf("expected background job, got %v", res)
	}
	jobs.Lock()
	j := jobs.owners[""].m[jobID]
	jobs.Unlock()
	if j == nil {
		t.Fatalf("job %s not tracked", jobID)
	}
	t.Cleanup(func() {
		<-j.doneCh
		_ = os.Remove(j.path)
	})
	info, err := os.Stat(j.path)
	if err != nil {
		t.Fatalf("stat log %s: %v", j.path, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("command log perm = %o, want 0600", perm)
	}
}

func captureStderr(t *testing.T) func() string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	return func() string {
		os.Stderr = old
		_ = w.Close()
		s := <-done
		_ = r.Close()
		return s
	}
}

func TestLogsNeverContainUserText(t *testing.T) {
	ctx, _ := testCtx(t)
	secret := "sk-live-SUPERSECRET-0123456789"
	base := t.TempDir()
	related := filepath.Join(base, secret)
	if err := os.Mkdir(related, 0o755); err != nil {
		t.Fatal(err)
	}
	logs := captureStderr(t)
	if res, err := AskT3(ctx, "copy "+secret, "detail "+secret); err != nil || res["ok"] != true {
		t.Fatalf("ask = %v err %v", res, err)
	}
	if res, err := StepForYou(ctx, "echo "+secret, "", "see "+secret, "why "+secret); err != nil || res["ok"] != true {
		t.Fatalf("step = %v err %v", res, err)
	}
	if res := AddRelatedFolder(ctx, related, "why "+secret); res["ok"] != true {
		t.Fatalf("add related = %v", res)
	}
	if res := DropRelatedFolder(ctx, related); res["ok"] != true {
		t.Fatalf("drop related = %v", res)
	}
	out := logs()
	if strings.Contains(out, secret) || strings.Contains(out, "SUPERSECRET") {
		t.Fatalf("secret leaked into log:\n%s", out)
	}
	for _, want := range []string{"ask_t3: recorded", "step_for_you: recorded", "related: added", "related: dropped"} {
		if !strings.Contains(out, want) {
			t.Fatalf("log missing %q:\n%s", want, out)
		}
	}
}

// TestFinishJobEvictsOldestFirst pins the eviction order without any
// processes, so the cap's contract is tested rather than a scheduling accident.
func TestFinishJobEvictsOldestFirst(t *testing.T) {
	resetJobs := func() {
		jobs.Lock()
		jobs.owners = map[string]*jobTable{}
		jobs.Unlock()
	}
	resetJobs()
	t.Cleanup(resetJobs)

	dir := t.TempDir()
	ids := make([]string, 0, maxFinishedJobs+1)
	for i := 0; i <= maxFinishedJobs; i++ {
		id := fmt.Sprintf("job_unit_%02d", i)
		path := filepath.Join(dir, id+".out")
		if err := os.WriteFile(path, []byte(id), 0o644); err != nil {
			t.Fatalf("write %s: %v", id, err)
		}
		jobs.Lock()
		tbl := jobTableLocked("")
		tbl.m[id] = &job{path: path}
		j := tbl.m[id]
		jobs.Unlock()
		ids = append(ids, id)
		finishJob("", id, j)
	}

	jobs.Lock()
	defer jobs.Unlock()
	tbl := jobs.owners[""]
	if len(tbl.m) != maxFinishedJobs {
		t.Fatalf("tracked jobs = %d, want %d", len(tbl.m), maxFinishedJobs)
	}
	if len(tbl.finished) != maxFinishedJobs {
		t.Fatalf("finished list = %d, want %d", len(tbl.finished), maxFinishedJobs)
	}
	if _, there := tbl.m[ids[0]]; there {
		t.Fatalf("first finished job %s was not evicted", ids[0])
	}
	if _, err := os.Stat(filepath.Join(dir, ids[0]+".out")); !os.IsNotExist(err) {
		t.Fatalf("evicted job output still on disk: %v", err)
	}
	if tbl.finished[0] != ids[1] {
		t.Fatalf("finished list starts at %s, want %s", tbl.finished[0], ids[1])
	}
	if _, there := tbl.m[ids[maxFinishedJobs]]; !there {
		t.Fatalf("newest job %s was evicted", ids[maxFinishedJobs])
	}
}

// TestOwnerJobTablesAreCapped keeps a long-lived door from holding one job table
// per login for ever, and proves a table with a live job is never dropped.
func TestOwnerJobTablesAreCapped(t *testing.T) {
	resetJobs := func() {
		jobs.Lock()
		jobs.owners = map[string]*jobTable{}
		jobs.Unlock()
	}
	resetJobs()
	t.Cleanup(resetJobs)

	jobs.Lock()
	jobTableLocked("owner-busy").m["job_live"] = &job{}
	jobs.Unlock()

	for i := 0; i < maxOwnerJobTables+4; i++ {
		owner := fmt.Sprintf("owner-%02d", i)
		id := fmt.Sprintf("job_%02d", i)
		code := 0
		jobs.Lock()
		j := &job{done: &code}
		jobTableLocked(owner).m[id] = j
		jobs.Unlock()
		finishJob(owner, id, j)
	}

	jobs.Lock()
	defer jobs.Unlock()
	if len(jobs.owners) > maxOwnerJobTables {
		t.Fatalf("job tables = %d, want at most %d", len(jobs.owners), maxOwnerJobTables)
	}
	if _, ok := jobs.owners["owner-busy"]; !ok {
		t.Fatal("an owner with a live job lost its table")
	}
	newest := fmt.Sprintf("owner-%02d", maxOwnerJobTables+3)
	if _, ok := jobs.owners[newest]; !ok {
		t.Fatalf("the newest owner %s is missing", newest)
	}
}

func TestFinishedJobsCappedAndEvictedOutputRemoved(t *testing.T) {
	ctx, _ := testCtx(t)
	resetJobs := func() {
		jobs.Lock()
		jobs.owners = map[string]*jobTable{}
		jobs.Unlock()
	}
	resetJobs()
	t.Cleanup(resetJobs)

	const n = maxFinishedJobs + 1
	ids := make([]string, 0, n)
	paths := make([]string, 0, n)
	for i := 0; i < n; i++ {
		res := RunOnce(ctx, "sleep 0.05", 0.005, true, nil)
		id, _ := res["job"].(string)
		if id == "" {
			t.Fatalf("job %d = %v", i, res)
		}
		jobs.Lock()
		j := jobs.owners[""].m[id]
		jobs.Unlock()
		if j == nil {
			t.Fatalf("job %s not tracked", id)
		}
		ids = append(ids, id)
		paths = append(paths, j.path)
	}
	// Completion order is not start order: macOS happily finishes job 3 before
	// job 2, so which job went is derived, not assumed. The eviction order
	// itself is pinned by TestFinishJobEvictsOldestFirst, which needs no
	// processes and cannot flake.
	pathByID := make(map[string]string, n)
	for i, id := range ids {
		pathByID[id] = paths[i]
	}
	evicted := func() []string {
		jobs.Lock()
		defer jobs.Unlock()
		tbl := jobs.owners[""]
		out := make([]string, 0, 1)
		for _, id := range ids {
			if _, ok := tbl.m[id]; !ok {
				out = append(out, id)
			}
		}
		return out
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		jobs.Lock()
		tbl := jobs.owners[""]
		tracked := len(tbl.m)
		last := tbl.m[ids[n-1]]
		jobs.Unlock()
		lastDone := false
		if last != nil {
			last.mu.Lock()
			lastDone = last.done != nil
			last.mu.Unlock()
		}
		gone := evicted()
		if tracked == maxFinishedJobs && len(gone) == 1 && lastDone {
			if _, err := os.Stat(pathByID[gone[0]]); os.IsNotExist(err) {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("jobs settled at tracked=%d evicted=%d newest_done=%v; want %d tracked and exactly 1 evicted",
				tracked, len(gone), lastDone, maxFinishedJobs)
		}
		time.Sleep(20 * time.Millisecond)
	}
	jobs.Lock()
	tracked := len(jobs.owners[""].m)
	jobs.Unlock()
	if tracked != maxFinishedJobs {
		t.Fatalf("tracked jobs = %d, want %d", tracked, maxFinishedJobs)
	}
	if gone := evicted(); len(gone) != 1 {
		t.Fatalf("evicted %d jobs, want exactly 1: %v", len(gone), gone)
	}
	out := JobOutput(ctx, ids[n-1], 10)
	if out["running"] != false {
		t.Fatalf("newest job still running: %v", out)
	}

	// Reading a finished job must not destroy its output: an agent often looks
	// twice, or asks for more lines the second time. Use a job that prints.
	printed := RunOnce(ctx, "printf 'one\\ntwo\\nthree\\n'; sleep 0.2", 0.005, true, nil)
	printID, _ := printed["job"].(string)
	if printID == "" {
		t.Fatalf("printed job = %v", printed)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if JobOutput(ctx, printID, 10)["running"] == false {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	first := JobOutput(ctx, printID, 2)
	second := JobOutput(ctx, printID, 2)
	if first["output"] == "" {
		t.Fatalf("first read of a printed job came back empty")
	}
	if first["output"] != second["output"] {
		t.Fatalf("second read differs:\nfirst=%q\nsecond=%q", first["output"], second["output"])
	}
	more := JobOutput(ctx, printID, 50)
	text, _ := more["output"].(string)
	if !strings.Contains(text, "one") || !strings.Contains(text, "three") {
		t.Fatalf("asking for more lines after a short read lost the start: %q", text)
	}
}

func TestWorkingDirFailsClosedWithoutBinding(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	if err := os.WriteFile(statePath, []byte(`{"hands":{"cwd":"`+dir+`","sessionId":"legacy"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HANDCIUM_STATE_PATH", statePath)
	SetWorkingDir("")
	SetSession("")

	if wd, err := WorkingDir(context.Background()); err == nil {
		t.Fatalf("WorkingDir(unbound) = %q, want error (must not read state.json)", wd)
	}
}

func TestRelatedFoldersRejectEmptySession(t *testing.T) {
	dir := t.TempDir()
	sibling := t.TempDir()
	relPath := filepath.Join(dir, "related.json")
	t.Setenv("HANDCIUM_RELATED_PATH", relPath)
	SetWorkingDir("")
	SetSession("")

	// Context has a directory but empty session ID.
	ctxNoSess := WithContext(context.Background(), dir, "")
	res := AddRelatedFolder(ctxNoSess, sibling, "spec")
	if res["ok"] != false {
		t.Fatalf("AddRelatedFolder with empty session = %v, want ok=false", res)
	}
	if _, err := os.Stat(relPath); !os.IsNotExist(err) {
		t.Fatalf("related.json must not be created on empty session")
	}

	res = DropRelatedFolder(ctxNoSess, sibling)
	if res["ok"] != false {
		t.Fatalf("DropRelatedFolder with empty session = %v, want ok=false", res)
	}
	if _, err := os.Stat(relPath); !os.IsNotExist(err) {
		t.Fatalf("related.json must remain absent after DropRelatedFolder with empty session")
	}

	// Bound session A can add sibling; session B cannot read inside sibling.
	ctxA := WithContext(context.Background(), dir, "sess-A")
	ctxB := WithContext(context.Background(), dir, "sess-B")
	if err := os.WriteFile(filepath.Join(sibling, "spec.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if addRes := AddRelatedFolder(ctxA, sibling, "spec"); addRes["ok"] != true {
		t.Fatalf("AddRelatedFolder(sess-A) = %v, want ok=true", addRes)
	}
	if _, err := ResolveRead(ctxA, filepath.Join(sibling, "spec.txt")); err != nil {
		t.Fatalf("ResolveRead(sess-A, sibling) err = %v, want nil", err)
	}
	if _, err := ResolveRead(ctxB, filepath.Join(sibling, "spec.txt")); err == nil {
		t.Fatal("ResolveRead(sess-B, sibling) must be refused")
	}
}

func TestAllowMainAndGrantsSessionAndDirScoped(t *testing.T) {
	repoA := t.TempDir()
	repoB := t.TempDir()
	allowPath := filepath.Join(t.TempDir(), "state", "allow.json")
	t.Setenv("HANDCIUM_ALLOW_PATH", allowPath)
	t.Setenv("HANDCIUM_SESSION_ID", "")
	t.Setenv("HANDCIUM_CWD", "")

	// Missing session/cwd fails with exit code 2.
	if code := AllowMain(context.Background(), []string{"--write"}); code != 2 {
		t.Fatalf("AllowMain(missing session/cwd) = %d, want 2", code)
	}

	// Seed an expired grant and a valid grant for another session.
	if err := os.MkdirAll(filepath.Dir(allowPath), 0o700); err != nil {
		t.Fatal(err)
	}
	seed := map[string]allowGrant{
		"expired-sess": {CWD: repoA, Expires: float64(time.Now().Add(-10 * time.Minute).Unix()), Allow: []string{"write"}},
		"other-sess":   {CWD: repoB, Expires: float64(time.Now().Add(10 * time.Minute).Unix()), Allow: []string{"run"}},
	}
	seedBytes, _ := json.Marshal(seed)
	if err := os.WriteFile(allowPath, seedBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Grant write to sess-A in repoA.
	if code := AllowMain(context.Background(), []string{"--session", "sess-A", "--cwd", repoA, "--minutes", "15", "--write"}); code != 0 {
		t.Fatalf("AllowMain(sess-A) = %d, want 0", code)
	}

	// Check file mode is 0o600 and expired entry was pruned while other-sess was preserved.
	st, err := os.Stat(allowPath)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("allow.json perm = %o, want 0600", st.Mode().Perm())
	}
	table := readAllowTable(allowPath)
	if _, ok := table["expired-sess"]; ok {
		t.Fatal("expired-sess should have been pruned")
	}
	if _, ok := table["other-sess"]; !ok {
		t.Fatal("other-sess valid grant should have been preserved")
	}

	ctxAInA := WithContext(context.Background(), repoA, "sess-A")
	ctxBInA := WithContext(context.Background(), repoA, "sess-B")
	ctxAInB := WithContext(context.Background(), repoB, "sess-A")
	ctxEmptySess := WithContext(context.Background(), repoA, "")

	// Session A in repoA can write_file via tunnel.
	res, err := CallTool(ctxAInA, "write_file", map[string]any{"path": "ok.txt", "content": "from-A"}, true)
	if err != nil || res["ok"] != true {
		t.Fatalf("sess-A write_file in repoA = %v err %v, want ok=true", res, err)
	}

	// Session B in repoA is denied even for the same directory, and refusal message has exact command.
	res, err = CallTool(ctxBInA, "write_file", map[string]any{"path": "nope.txt", "content": "from-B"}, true)
	if err != nil || res["ok"] != false || res["needs_human"] != true {
		t.Fatalf("sess-B write_file in repoA = %v err %v, want refused", res, err)
	}
	errMsg, _ := res["error"].(string)
	wantCmd := "handcium hands allow --session sess-B --cwd "
	if !strings.Contains(errMsg, wantCmd) || !strings.Contains(errMsg, "--minutes 15 --write") {
		t.Fatalf("refusal message = %q, want %q and --minutes 15 --write", errMsg, wantCmd)
	}

	// Session A in repoB is denied (cwd mismatch).
	if grants := AllowGrants(ctxAInB); grants != nil {
		t.Fatalf("AllowGrants(sess-A in repoB) = %v, want nil", grants)
	}

	// Empty session fails closed.
	if grants := AllowGrants(ctxEmptySess); grants != nil {
		t.Fatalf("AllowGrants(empty session) = %v, want nil", grants)
	}
}

func TestConcurrentBoundMCPServersIsolateDirectories(t *testing.T) {
	withMode(t, "safe")
	skipWithoutLinuxBarrier(t)
	dirA := t.TempDir()
	dirB := t.TempDir()
	allowPath := filepath.Join(t.TempDir(), "allow.json")
	t.Setenv("HANDCIUM_ALLOW_PATH", allowPath)
	t.Setenv("HANDCIUM_STATE_PATH", filepath.Join(t.TempDir(), "state.json"))

	if err := os.WriteFile(filepath.Join(dirA, "id.txt"), []byte("project-A"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "id.txt"), []byte("project-B"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Grant run to both sessions for their respective dirs so we can also test run_command/Gate.
	if code := AllowMain(context.Background(), []string{"--session", "sess-A", "--cwd", dirA, "--run"}); code != 0 {
		t.Fatalf("AllowMain(sess-A) = %d", code)
	}
	if code := AllowMain(context.Background(), []string{"--session", "sess-B", "--cwd", dirB, "--run"}); code != 0 {
		t.Fatalf("AllowMain(sess-B) = %d", code)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	startClient := func(sessionID, cwd string) *mcp.ClientSession {
		t.Helper()
		srv, err := NewServer(ServerConfig{SessionID: sessionID, CWD: cwd})
		if err != nil {
			t.Fatalf("NewServer(%s): %v", sessionID, err)
		}
		t1, t2 := mcp.NewInMemoryTransports()
		if _, err := srv.Connect(ctx, t1, nil); err != nil {
			t.Fatalf("srv.Connect(%s): %v", sessionID, err)
		}
		client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil)
		cs, err := client.Connect(ctx, t2, nil)
		if err != nil {
			t.Fatalf("client.Connect(%s): %v", sessionID, err)
		}
		t.Cleanup(func() { _ = cs.Close() })
		return cs
	}

	clientA := startClient("sess-A", dirA)
	clientB := startClient("sess-B", dirB)

	realA, _ := realPath(dirA)
	realB, _ := realPath(dirB)

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			res, err := clientA.CallTool(ctx, &mcp.CallToolParams{
				Name:      "read_file",
				Arguments: map[string]any{"path": "id.txt"},
			})
			if err != nil || res.IsError {
				t.Errorf("clientA read_file err=%v isError=%v", err, res != nil && res.IsError)
				return
			}
			txt := res.Content[0].(*mcp.TextContent).Text
			if !strings.Contains(txt, "project-A") || strings.Contains(txt, "project-B") {
				t.Errorf("clientA read_file got %q, want project-A", txt)
			}
			// Cross-directory read must be refused.
			cross, err := clientA.CallTool(ctx, &mcp.CallToolParams{
				Name:      "read_file",
				Arguments: map[string]any{"path": filepath.Join(dirB, "id.txt")},
			})
			if err != nil || !cross.IsError {
				t.Errorf("clientA cross-dir read must fail: err=%v res=%+v", err, cross)
			}
			// run_command must execute in dirA.
			runRes, err := clientA.CallTool(ctx, &mcp.CallToolParams{
				Name:      "run_command",
				Arguments: map[string]any{"command": "pwd"},
			})
			if err != nil || runRes.IsError {
				t.Errorf("clientA pwd err=%v isError=%v", err, runRes != nil && runRes.IsError)
				return
			}
			if !strings.Contains(runRes.Content[0].(*mcp.TextContent).Text, realA) {
				t.Errorf("clientA pwd = %q, want %s", runRes.Content[0].(*mcp.TextContent).Text, realA)
			}
		}()
		go func() {
			defer wg.Done()
			res, err := clientB.CallTool(ctx, &mcp.CallToolParams{
				Name:      "read_file",
				Arguments: map[string]any{"path": "id.txt"},
			})
			if err != nil || res.IsError {
				t.Errorf("clientB read_file err=%v isError=%v", err, res != nil && res.IsError)
				return
			}
			txt := res.Content[0].(*mcp.TextContent).Text
			if !strings.Contains(txt, "project-B") || strings.Contains(txt, "project-A") {
				t.Errorf("clientB read_file got %q, want project-B", txt)
			}
			// Gate must reject command referencing dirA from session B.
			runRes, err := clientB.CallTool(ctx, &mcp.CallToolParams{
				Name:      "run_command",
				Arguments: map[string]any{"command": "cat " + filepath.Join(realA, "id.txt")},
			})
			if err != nil || !runRes.IsError {
				t.Errorf("clientB cross-dir cat must be refused by Gate: err=%v res=%+v", err, runRes)
			}
			// run_command must execute in dirB.
			pwdRes, err := clientB.CallTool(ctx, &mcp.CallToolParams{
				Name:      "run_command",
				Arguments: map[string]any{"command": "pwd"},
			})
			if err != nil || pwdRes.IsError {
				t.Errorf("clientB pwd err=%v isError=%v", err, pwdRes != nil && pwdRes.IsError)
				return
			}
			if !strings.Contains(pwdRes.Content[0].(*mcp.TextContent).Text, realB) {
				t.Errorf("clientB pwd = %q, want %s", pwdRes.Content[0].(*mcp.TextContent).Text, realB)
			}
		}()
	}
	wg.Wait()
}
