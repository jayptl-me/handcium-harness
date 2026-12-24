package hands

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestProtectedPathsAcrossTools(t *testing.T) {
	base := realTempDir(t)
	home := filepath.Join(base, "home")
	proj := filepath.Join(home, "proj")
	other := filepath.Join(home, "other")
	for _, d := range []string{proj, other, filepath.Join(home, ".config", "tunnel-client"), filepath.Join(home, ".local", "state", "handcium-hands")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("HANDCIUM_ALLOW_PATH", "")
	t.Setenv("HANDCIUM_STATE_PATH", filepath.Join(base, "state.json"))
	t.Setenv("HANDCIUM_ROOTS", home)
	extra := filepath.Join(home, "extra-secret.txt")
	t.Setenv("HANDCIUM_PROTECTED_PATHS", extra)

	protectedFiles := map[string]string{
		"grant":  AllowPath(),
		"token":  filepath.Join(home, ".config", "handcium-http-token"),
		"tunnel": filepath.Join(home, ".config", "tunnel-client", "id"),
		"extra":  extra,
	}
	for name, p := range protectedFiles {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("%s mkdir: %v", name, err)
		}
		if err := os.WriteFile(p, []byte("secret-"+name), 0o600); err != nil {
			t.Fatalf("%s write: %v", name, err)
		}
	}
	normalRel := filepath.Join("proj", "ok.txt")
	if err := os.WriteFile(filepath.Join(home, normalRel), []byte("allowed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "ok.txt"), []byte("allowed-too"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := WithContext(context.Background(), proj, "sess-protected")

	if res := ReadFile(ctx, "ok.txt", 1, 10); res["ok"] != true {
		t.Fatalf("normal file in default cwd: %v", res)
	}
	if res := ReadFile(ctx, filepath.Join(other, "ok.txt"), 1, 10); res["ok"] != true {
		t.Fatalf("normal file in allowed root: %v", res)
	}
	if out, err := WriteFile(ctx, filepath.Join(other, "written.txt"), "ok"); err != nil || out["ok"] != true {
		t.Fatalf("write in allowed root: out=%v err=%v", out, err)
	}

	// Every protected file, including one inside an allowed root, is refused.
	for name, p := range protectedFiles {
		if !IsProtectedPath(p) {
			t.Fatalf("%s path %q must be protected", name, p)
		}
		if res := ReadFile(ctx, p, 1, 10); res["ok"] != false {
			t.Fatalf("read protected %s (%s) = %v, want refused", name, p, res)
		}
		if _, err := WriteFile(ctx, p, "overwrite"); err == nil {
			t.Fatalf("write protected %s (%s) must fail", name, p)
		}
		if _, err := EditFile(ctx, p, "secret", "changed"); err == nil {
			t.Fatalf("edit protected %s (%s) must fail", name, p)
		}
	}
	if res := ListDir(ctx, filepath.Dir(AllowPath())); res["ok"] != false {
		t.Fatalf("list protected folder = %v, want refused", res)
	}
	list := ListDir(ctx, filepath.Join(home, ".local", "state"))
	if list["ok"] != true || strings.Contains(list["entries"].(string), "handcium-hands") {
		t.Fatalf("list parent must not expose protected folder: %v", list)
	}

	// Symlink to a protected file and a symlinked protected folder.
	link := filepath.Join(proj, "link.txt")
	if err := os.Symlink(extra, link); err != nil {
		t.Fatal(err)
	}
	if res := ReadFile(ctx, "link.txt", 1, 10); res["ok"] != false {
		t.Fatalf("symlink read = %v, want refused", res)
	}
	if _, err := WriteFile(ctx, "link.txt", "x"); err == nil {
		t.Fatal("symlink write must fail")
	}
	dirLink := filepath.Join(proj, "linkdir")
	if err := os.Symlink(filepath.Dir(AllowPath()), dirLink); err != nil {
		t.Fatal(err)
	}
	if res := ReadFile(ctx, filepath.Join("linkdir", "allow.json"), 1, 10); res["ok"] != false {
		t.Fatalf("symlinked folder read = %v, want refused", res)
	}
	// A dangling symlink into the protected folder must not let a write create
	// a file there.
	danglingTarget := filepath.Join(filepath.Dir(AllowPath()), "created-through-link.txt")
	dangling := filepath.Join(proj, "dangling")
	if err := os.Symlink(danglingTarget, dangling); err != nil {
		t.Fatal(err)
	}
	if res := ReadFile(ctx, "dangling", 1, 10); res["ok"] != false {
		t.Fatalf("dangling symlink read = %v, want refused", res)
	}
	if _, err := WriteFile(ctx, "dangling", "x"); err == nil {
		t.Fatal("dangling symlink write into protected folder must fail")
	}
	if _, err := os.Stat(danglingTarget); !os.IsNotExist(err) {
		t.Fatalf("dangling symlink write created %s (err=%v)", danglingTarget, err)
	}

	// Relative ../ escape out of every allowed root.
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(proj, outsideFile)
	if err != nil {
		t.Fatal(err)
	}
	if res := ReadFile(ctx, rel, 1, 10); res["ok"] != false {
		t.Fatalf("../ escape read = %v, want refused", res)
	}
	if _, err := WriteFile(ctx, rel, "x"); err == nil {
		t.Fatal("../ escape write must fail")
	}

	// Upper and lower case forms still resolve to the protected path.
	if !IsProtectedPath(strings.ToUpper(extra)) || !IsProtectedPath(strings.ToLower(extra)) {
		t.Fatalf("case variants of %q must be protected", extra)
	}
	if res := ReadFile(ctx, filepath.Join(home, "EXTRA-SECRET.TXT"), 1, 10); res["ok"] != false {
		t.Fatalf("uppercase protected read = %v, want refused", res)
	}
	if _, err := WriteFile(ctx, filepath.Join(home, "Extra-Secret.txt"), "x"); err == nil {
		t.Fatal("mixed-case protected write must fail")
	}
	// On a Mac both spellings are one file, so look at the names and the contents.
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() == "Extra-Secret.txt" {
			t.Fatal("mixed-case protected write created a file")
		}
	}
	if got, err := os.ReadFile(extra); err != nil || string(got) == "x" {
		t.Fatalf("mixed-case write changed the protected file: %q, %v", got, err)
	}
	if res := AddRelatedFolder(ctx, filepath.Join(home, ".config", "TUNNEL-CLIENT"), "x"); res["ok"] != false {
		t.Fatalf("related folder inside protected path = %v, want refused", res)
	}

	// run_command gates refuse protected paths and redirections into them in
	// every mode.
	for _, mode := range []string{"safe", "trusted", "work"} {
		withMode(t, mode)
		for _, cmd := range []string{
			"cat " + extra,
			"cat " + strings.ToUpper(extra),
			"cat " + filepath.Join("linkdir", "allow.json"),
			"echo pwn > " + AllowPath(),
			"cat < " + extra,
		} {
			if why := Gate(ctx, cmd); why == "" {
				t.Fatalf("Gate(%q) in %s mode = allowed, want refused", cmd, mode)
			}
		}
	}
}

func TestAllowedRootsEnvAndRelativeCWD(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	rootA := filepath.Join(home, "a")
	rootB := filepath.Join(home, "b")
	rootC := filepath.Join(home, "c")
	for _, d := range []string{rootA, rootB, rootC} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("HANDCIUM_STATE_PATH", filepath.Join(base, "state.json"))
	t.Setenv("HANDCIUM_ALLOW_PATH", filepath.Join(base, "allow.json"))
	t.Setenv("HANDCIUM_PROTECTED_PATHS", "")
	t.Setenv("HANDCIUM_ROOTS", rootA+string(os.PathListSeparator)+rootB)
	if err := os.WriteFile(filepath.Join(rootA, "rel.txt"), []byte("A"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootB, "b.txt"), []byte("B"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootC, "c.txt"), []byte("C"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := WithContext(context.Background(), rootA, "sess-roots")
	if res := ReadFile(ctx, "rel.txt", 1, 10); res["ok"] != true {
		t.Fatalf("relative path must stay in --cwd: %v", res)
	}
	if res := ReadFile(ctx, filepath.Join(rootB, "b.txt"), 1, 10); res["ok"] != true {
		t.Fatalf("read in second allowed root: %v", res)
	}
	if out, err := WriteFile(ctx, filepath.Join(rootB, "new.txt"), "ok"); err != nil || out["ok"] != true {
		t.Fatalf("write in second allowed root: out=%v err=%v", out, err)
	}
	if res := ReadFile(ctx, filepath.Join(rootC, "c.txt"), 1, 10); res["ok"] != false {
		t.Fatalf("read in unlisted root = %v, want refused", res)
	}
	// --cwd is the default for relative paths, not a root when HANDCIUM_ROOTS
	// names other folders.
	ctxC := WithContext(context.Background(), rootC, "sess-roots")
	if res := ReadFile(ctxC, "c.txt", 1, 10); res["ok"] != false {
		t.Fatalf("relative read in cwd outside HANDCIUM_ROOTS = %v, want refused", res)
	}
	// Unset keeps single-root behaviour.
	t.Setenv("HANDCIUM_ROOTS", "")
	if res := ReadFile(ctx, filepath.Join(rootB, "b.txt"), 1, 10); res["ok"] != false {
		t.Fatalf("with HANDCIUM_ROOTS unset, sibling root read = %v, want refused", res)
	}
	if res := ReadFile(ctx, "rel.txt", 1, 10); res["ok"] != true {
		t.Fatalf("with HANDCIUM_ROOTS unset, cwd file read = %v", res)
	}
}

func TestWorkModeGateAndSandboxProfile(t *testing.T) {
	ctx, _ := testCtx(t)
	home := realTempDir(t)
	t.Setenv("HOME", home)
	allowPath := filepath.Join(home, "custom-allow.json")
	t.Setenv("HANDCIUM_ALLOW_PATH", allowPath)
	extra1 := filepath.Join(home, "locked-one")
	extra2 := filepath.Join(home, "locked-two")
	t.Setenv("HANDCIUM_PROTECTED_PATHS", extra1+string(os.PathListSeparator)+extra2)

	profile := SandboxProfile()
	for _, want := range []string{
		"(version 1)",
		"(allow default)",
		"file-read* file-write*",
		filepath.Join(home, ".local", "state", "handcium-hands"),
		allowPath,
		filepath.Join(home, ".config", "handcium-http-token"),
		filepath.Join(home, ".config", "tunnel-client"),
		extra1,
		extra2,
		"file-write*",
		filepath.Join(home, "Library", "LaunchAgents"),
	} {
		if !strings.Contains(profile, want) {
			t.Fatalf("sandbox profile missing %q:\n%s", want, profile)
		}
	}

	oldGOOS := runtimeGOOS
	oldSandbox := sandboxExecPath
	t.Cleanup(func() {
		runtimeGOOS = oldGOOS
		sandboxExecPath = oldSandbox
	})

	withMode(t, "work")
	// macOS runs the work gate with sandbox-exec; on other systems work
	// behaves as trusted. Exercise the macOS gate here, then check the fallback.
	runtimeGOOS = "darwin"
	allowed := []string{
		`ls -la | grep foo > out.txt`,
		`python3 - <<'PY'
print("hi")
PY`,
		`bash -c "echo hi"`,
		`cat a.txt && echo done`,
		`touch newfile`,
		`gh pr view 1`,
		`git status`,
	}
	for _, cmd := range allowed {
		if why := Gate(ctx, cmd); why != "" {
			t.Fatalf("work mode Gate(%q) = %q, want allowed", cmd, why)
		}
	}
	refused := []string{
		`echo secret > ` + allowPath,
		`git push origin main`,
		`git -C sub push`,
		`bash -c "git push origin main"`,
		`sh -c "sudo ls"`,
		`gh pr create --fill`,
		`gh pr merge 12`,
		`gh pr -R repo create --fill`,
		`sudo ls`,
		`env sudo id`,
		`launchctl load ~/Library/LaunchAgents/x.plist`,
	}
	for _, cmd := range refused {
		if why := Gate(ctx, cmd); why == "" {
			t.Fatalf("work mode Gate(%q) = allowed, want refused", cmd)
		}
	}

	// On other systems work behaves as trusted mode.
	runtimeGOOS = "linux"
	if why := Gate(ctx, "rm secret.txt"); why == "" {
		t.Fatal("work mode on non-darwin must refuse rm as trusted does")
	}
	if why := Gate(ctx, "python3 -c 'print(1)'"); why == "" {
		t.Fatal("work mode on non-darwin must refuse interpreters as trusted does")
	}
	if why := Gate(ctx, `ls -la | grep foo > out.txt`); why != "" {
		t.Fatalf("work mode on non-darwin should allow trusted-style pipes/redirects: %q", why)
	}

	// On darwin, a missing sandbox-exec refuses instead of running.
	runtimeGOOS = "darwin"
	sandboxExecPath = filepath.Join(t.TempDir(), "missing-sandbox-exec")
	marker := filepath.Join(t.TempDir(), "ran.txt")
	res := RunCommand(ctx, "touch "+marker, 5)
	if res["ok"] != false {
		t.Fatalf("RunCommand with missing sandbox-exec = %v, want refused", res)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("missing sandbox-exec still ran the command")
	}

	// With a present wrapper, the generated profile is passed to it and the
	// command runs through the wrapper (the real macOS sandbox is tested there).
	wrapper := filepath.Join(t.TempDir(), "sandbox-exec")
	capture := filepath.Join(t.TempDir(), "profile.txt")
	script := "#!/bin/sh\nprintf '%s' \"$2\" > \"$CAPTURE\"\nshift 4\nexec /bin/sh -c \"$1\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CAPTURE", capture)
	sandboxExecPath = wrapper
	run := RunCommand(ctx, "echo sandbox-ok", 5)
	if run["ok"] != true || !strings.Contains(run["output"].(string), "sandbox-ok") {
		t.Fatalf("RunCommand through sandbox wrapper = %v", run)
	}
	gotProfile, err := os.ReadFile(capture)
	if err != nil || !strings.Contains(string(gotProfile), "(allow default)") {
		t.Fatalf("sandbox profile passed to wrapper = %q err=%v", gotProfile, err)
	}
}

func TestGrantCapAndExpiryStopsBackgroundJob(t *testing.T) {
	ctx, dir := testCtx(t)
	if code := AllowMain(ctx, []string{"--session", "sess-test", "--cwd", dir, "--minutes", "9999", "--run"}); code != 0 {
		t.Fatalf("AllowMain p9999 = %d", code)
	}
	table := readAllowTable(AllowPath())
	g, ok := table["sess-test"]
	if !ok {
		t.Fatal("grant missing after AllowMain")
	}
	left := time.Until(time.Unix(int64(g.Expires), 0))
	if left > 8*time.Hour+5*time.Second {
		t.Fatalf("grant lasts %v, want capped at 8h", left)
	}
	if left < 7*time.Hour {
		t.Fatalf("grant lasts %v, want about 8h", left)
	}

	withMode(t, "trusted")
	seed := map[string]allowGrant{
		"sess-test": {
			CWD:     dir,
			Expires: float64(time.Now().Add(2500*time.Millisecond).UnixNano()) / 1e9,
			Allow:   []string{"run", "write"},
		},
	}
	data, _ := json.Marshal(seed)
	if err := os.WriteFile(AllowPath(), data, 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "after-sleep.txt")
	res := RunCommand(ctx, "sleep 10; touch "+marker, 1)
	jobID, _ := res["job"].(string)
	if res["ok"] != true || jobID == "" {
		t.Fatalf("want background job, got %v", res)
	}
	deadline := time.Now().Add(7 * time.Second)
	for time.Now().Before(deadline) {
		out := JobOutput(ctx, jobID, 10)
		if out["running"] == false {
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("expired grant's job kept running and wrote %s", marker)
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("background job was not stopped when the grant expired")
}

func TestGitHardeningAndGitFolderWrites(t *testing.T) {
	ctx, dir := testCtx(t)
	if _, err := WriteFile(ctx, ".git/config", "x"); err == nil {
		t.Fatal("write_file inside .git must be refused")
	}
	if _, err := WriteFile(ctx, "sub/.git/hook", "x"); err == nil {
		t.Fatal("write_file inside nested .git must be refused")
	}
	if _, err := WriteFile(ctx, ".GIT/config", "x"); err == nil {
		t.Fatal("write_file inside .GIT (case variant) must be refused")
	}
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "config"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := EditFile(ctx, ".git/config", "old", "new"); err == nil {
		t.Fatal("edit_file inside .git must be refused")
	}

	capture := filepath.Join(t.TempDir(), "git-args.txt")
	binDir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> \"$GIT_CAPTURE\"\nexit 0\n"
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CAPTURE", capture)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if res := GitStatus(ctx); res["ok"] != true {
		t.Fatalf("GitStatus with fake git = %v", res)
	}
	if res := GitDiff(ctx, "", false); res["ok"] != true {
		t.Fatalf("GitDiff with fake git = %v", res)
	}
	if res := GitLog(ctx, 3); res["ok"] != true {
		t.Fatalf("GitLog with fake git = %v", res)
	}
	got, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	for _, want := range []string{"core.fsmonitor=false", "core.hooksPath=/dev/null", "diff.external=", "--no-ext-diff"} {
		if !strings.Contains(text, want) {
			t.Fatalf("git calls missing %q:\n%s", want, text)
		}
	}
}

func TestToolAnnotationsHiddenAndConditionalTools(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	t.Setenv("HANDCIUM_ALLOW_PATH", filepath.Join(t.TempDir(), "allow.json"))
	t.Setenv("HANDCIUM_STATE_PATH", filepath.Join(t.TempDir(), "state.json"))

	oldNotify := NotifySend
	oldLanes := LanesImpl
	NotifySend = nil
	LanesImpl = nil
	t.Cleanup(func() {
		NotifySend = oldNotify
		LanesImpl = oldLanes
	})

	list := func() []*mcp.Tool {
		t.Helper()
		srv, err := NewServer(ServerConfig{SessionID: "sess-tools", CWD: dir})
		if err != nil {
			t.Fatal(err)
		}
		t1, t2 := mcp.NewInMemoryTransports()
		if _, err := srv.Connect(ctx, t1, nil); err != nil {
			t.Fatal(err)
		}
		client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil)
		cs, err := client.Connect(ctx, t2, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()
		res, err := cs.ListTools(ctx, &mcp.ListToolsParams{})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(res)
		t.Logf("tools/list json chars=%d tools=%d", len(raw), len(res.Tools))
		return res.Tools
	}

	tools := list()
	names := map[string]*mcp.Tool{}
	for _, tool := range tools {
		names[tool.Name] = tool
		if tool.Annotations == nil {
			t.Fatalf("tool %s has no annotations", tool.Name)
		}
		if tool.Annotations.DestructiveHint == nil || tool.Annotations.OpenWorldHint == nil {
			t.Fatalf("tool %s must set all three annotation hints: %+v", tool.Name, tool.Annotations)
		}
		if strings.Contains(strings.ToLower(tool.Description), "chatgpt tunnel") {
			t.Fatalf("tool %s description blames ChatGPT tunnel: %q", tool.Name, tool.Description)
		}
	}
	for _, hidden := range []string{"ask_t3", "notify_phone", "spawn_lane", "lanes", "lane_read", "lane_wait", "add_related_folder", "drop_related_folder"} {
		if _, ok := names[hidden]; ok {
			t.Fatalf("unwired/disabled tool %s must not be listed", hidden)
		}
	}
	for _, want := range []string{"read_file", "write_file", "edit_file", "list_dir", "run_command", "box", "git_status", "related"} {
		if _, ok := names[want]; !ok {
			t.Fatalf("tool %s missing from tools/list", want)
		}
	}
	if names["read_file"].Annotations.ReadOnlyHint != true {
		t.Fatalf("read_file readOnlyHint = %v", names["read_file"].Annotations.ReadOnlyHint)
	}
	if names["write_file"].Annotations.ReadOnlyHint != false {
		t.Fatalf("write_file readOnlyHint = %v", names["write_file"].Annotations.ReadOnlyHint)
	}

	// Once wired, notify and lane tools appear.
	NotifySend = func(string) map[string]any { return map[string]any{"ok": true, "sent": true} }
	LanesImpl = &fakeLanes{}
	wired := list()
	wiredNames := map[string]bool{}
	for _, tool := range wired {
		wiredNames[tool.Name] = true
	}
	for _, want := range []string{"notify_phone", "spawn_lane", "lanes", "lane_read", "lane_wait"} {
		if !wiredNames[want] {
			t.Fatalf("wired tool %s missing from tools/list", want)
		}
	}
	if wiredNames["ask_t3"] {
		t.Fatal("ask_t3 is not wired and must stay hidden")
	}
}

// realTempDir is t.TempDir without links or short names. macOS and Windows hand
// out a second name for the same folder, and the code under test returns the real one.
func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestBridgeTokenFilesAreProtected(t *testing.T) {
	base := realTempDir(t)
	home := filepath.Join(base, "home")
	repo := filepath.Join(home, "repo")
	if err := os.MkdirAll(filepath.Join(repo, "extension"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("HANDCIUM_ALLOW_PATH", "")
	t.Setenv("HANDCIUM_STATE_PATH", filepath.Join(base, "state.json"))
	t.Setenv("HANDCIUM_ROOTS", home)
	t.Setenv("HANDCIUM_PROTECTED_PATHS", "")

	ctx := WithContext(context.Background(), repo, "sess-bridge")
	for _, p := range []string{
		filepath.Join(repo, ".bridge-token"),
		filepath.Join(repo, "extension", "bridge-token.txt"),
	} {
		if err := os.WriteFile(p, []byte("48-hex-value"), 0o600); err != nil {
			t.Fatal(err)
		}
		if !IsProtectedPath(p) {
			t.Fatalf("bridge token %q must be protected", p)
		}
		if res := ReadFile(ctx, p, 1, 10); res["ok"] != false {
			t.Fatalf("read of %q = %v, want refused", p, res)
		}
	}

	archived := filepath.Join(home, ".local", "state", "handcium", "retired-tokens", ".bridge-token.20260101T000000Z")
	if !IsProtectedPath(archived) {
		t.Fatalf("retired token %q must be protected", archived)
	}
	if plain := filepath.Join(repo, "bridge-token.md"); IsProtectedPath(plain) {
		t.Fatalf("%q must stay readable", plain)
	}
}
