package browserdriver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jayptl-me/handcium-harness/turn"
)

// (1) SIGKILL recovery: reopening a profile after a hard kill must
// not abort on stale Chromium singleton files when the recorded owner pid
// is confirmed dead, and must refuse (deleting nothing) when it is alive;
// (2) rod detached mode must launch the aligned Chromium (the
// alignedChromiumFor), not rod's own old cached Chromium 128.
//
// This file is an internal test file (package browserdriver, not
// browserdriver_test) so test (c) can assert against alignedChromiumFor
// directly and test (a)/(b) can use the driver's own zombie-aware
// pidAlive. Its fixture helpers are local copies of the shape in
// crossdriver_test.go (that file is read-only and its helpers live in the
// external test package, which an internal test file cannot import).

// unit8Fixture serves /stamp (persistent cookie + localStorage token) and
// /check (sets nothing) on one origin.
func unit8Fixture(t *testing.T, token string) (stampURL, checkURL string) {
	t.Helper()
	stampPage := fmt.Sprintf(`<!doctype html>
<html><head><title>unit8 stamp</title></head>
<body><script>
document.cookie = "unit8sigkill=%s; path=/; max-age=86400";
localStorage.setItem("unit8sigkill", "%s");
</script></body></html>`, token, token)
	checkPage := `<!doctype html>
<html><head><title>unit8 check</title></head>
<body><script>window.__unit8Booted = true;</script></body></html>`
	mux := http.NewServeMux()
	mux.HandleFunc("/stamp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, stampPage)
	})
	mux.HandleFunc("/check", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, checkPage)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL + "/stamp", srv.URL + "/check"
}

func unit8Read(t *testing.T, tab turn.Tab) (cookie, ls string) {
	t.Helper()
	raw, err := tab.Eval(context.Background(), `JSON.stringify({c: document.cookie, ls: localStorage.getItem("unit8sigkill")})`)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("unit8 read = %q: %v", raw, err)
	}
	cookie, _ = m["c"].(string)
	ls, _ = m["ls"].(string)
	return cookie, ls
}

type unit8Pid struct {
	pid int
	typ string // "" for the main browser process, else the --type= value
}

// unit8ProfilePIDs lists live processes whose cmdline carries
// --user-data-dir=<profile> (Linux /proc; same scan as the probe).
func unit8ProfilePIDs(profile string) []unit8Pid {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	want := "--user-data-dir=" + profile
	var out []unit8Pid
	for _, e := range entries {
		var pid int
		if _, err := fmt.Sscanf(e.Name(), "%d", &pid); err != nil || pid == 0 {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil {
			continue
		}
		args := strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
		typ, found := "", false
		for _, a := range args {
			if a == want {
				found = true
			}
			if strings.HasPrefix(a, "--type=") {
				typ = strings.TrimPrefix(a, "--type=")
			}
		}
		if found {
			out = append(out, unit8Pid{pid: pid, typ: typ})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].pid < out[j].pid })
	return out
}

func unit8MainPID(t *testing.T, profile string) int {
	t.Helper()
	// Some systems start the browser through a script with the same arguments, so
	// trust the number the browser wrote into its own lock.
	if target, err := os.Readlink(filepath.Join(profile, "SingletonLock")); err == nil {
		if pid, err := strconv.Atoi(target[strings.LastIndex(target, "-")+1:]); err == nil && pidAlive(pid) {
			return pid
		}
	}
	for _, p := range unit8ProfilePIDs(profile) {
		if p.typ == "" {
			return p.pid
		}
	}
	t.Fatalf("unit8: no main browser process with --user-data-dir=%q found in /proc", profile)
	return 0
}

func unit8WaitProfileGone(t *testing.T, profile string, mainPID int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !pidAlive(mainPID) && len(unit8ProfilePIDs(profile)) == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("unit8: profile processes still present 10s after SIGKILL: mainAlive=%v pids=%v",
		pidAlive(mainPID), unit8ProfilePIDs(profile))
}

// unit8ScanSingletons describes every Singleton*/DevToolsActivePort entry
// under profile (recursive), for honest logs about what a kill leaves.
func unit8ScanSingletons(profile string) string {
	var lines []string
	_ = filepath.WalkDir(profile, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		name := d.Name()
		if !strings.Contains(name, "Singleton") && name != "DevToolsActivePort" {
			return nil
		}
		rel, _ := filepath.Rel(profile, path)
		lineno := rel + " mode=" + d.Type().String()
		if d.Type()&os.ModeSymlink != 0 {
			if target, rerr := os.Readlink(path); rerr == nil {
				lineno += " -> " + strconv.Quote(target)
			}
		} else if d.Type().IsRegular() {
			if data, rerr := os.ReadFile(path); rerr == nil {
				s := strings.TrimSpace(string(data))
				if len(s) > 120 {
					s = s[:120]
				}
				lineno += " content=" + strconv.Quote(s)
			}
		}
		lines = append(lines, lineno)
		return nil
	})
	sort.Strings(lines)
	if len(lines) == 0 {
		return "(no Singleton*/DevToolsActivePort entries)"
	}
	return strings.Join(lines, "; ")
}

// (a) SIGKILL recovery: stamp persistent cookie + localStorage, SIGKILL the
// browser main pid, confirm every profile process is gone, then reopen the
// same profile through the driver. Reopen MUST succeed (no ProcessSingleton
// abort). Data honesty: after SIGKILL Chromium cannot guarantee unflushed
// writes survive (no graceful Browser.close ran), so this test asserts only
// that the browser works (Start/Claim/read-back succeed) and LOGS the data
// verdict (cookie/ls survived or not) for the receipt: it does not assert
// data equality Chromium cannot guarantee after SIGKILL.
func TestUnit8SIGKILLReopen(t *testing.T) {
	if _, err := exec.LookPath("chromium"); err != nil {
		if _, err2 := exec.LookPath("google-chrome"); err2 != nil {
			if os.Getenv("HANDCIUM_TEST_CHROME") == "" {
				if cdir, cerr := os.UserCacheDir(); cerr == nil {
					if matches, _ := filepath.Glob(filepath.Join(cdir, "rod", "browser", "chromium-*")); len(matches) == 0 {
						t.Skip("no Chromium binary installed for SIGKILL reopen test")
					}
				} else {
					t.Skip("no Chromium binary installed for SIGKILL reopen test")
				}
			}
		}
	}
	token := "unit8-sigkill"
	stampURL, checkURL := unit8Fixture(t, token)
	ctx := context.Background()
	profile := t.TempDir()

	b1 := NewRod(profile)
	if err := b1.Start(ctx, false); err != nil {
		t.Fatalf("unit8 sigkill leg rod Start: %v", err)
	}
	defer func() { _ = b1.Stop() }() // browser SIGKILLed below; best-effort only
	tab1, _, err := b1.Driver().Claim(ctx, stampURL, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	firstCookie, firstLS := unit8Read(t, tab1)
	if firstLS != token || !strings.Contains(firstCookie, "unit8sigkill="+token) {
		t.Fatalf("fixture stamp missing before SIGKILL: cookie=%q ls=%q; want unit8sigkill=%q", firstCookie, firstLS, token)
	}
	time.Sleep(1 * time.Second) // commit window, NOT a graceful flush

	mainPID := unit8MainPID(t, profile)
	t.Logf("unit8 SIGKILL: before kill pid=%d singletons=[%s]", mainPID, unit8ScanSingletons(profile))
	if err := syscall.Kill(mainPID, syscall.SIGKILL); err != nil {
		t.Fatalf("unit8: kill(%d, SIGKILL): %v", mainPID, err)
	}
	unit8WaitProfileGone(t, profile, mainPID)
	t.Logf("unit8 SIGKILL: after kill+wait singletons=[%s]", unit8ScanSingletons(profile))

	b2 := NewRod(profile)
	if err := b2.Start(ctx, false); err != nil {
		t.Fatalf("unit8 SIGKILL reopen: Start after SIGKILL failed (stale-singleton recovery must reopen): %v", err)
	}
	defer func() { _ = b2.Stop() }()
	tab2, _, err := b2.Driver().Claim(ctx, checkURL, false, 0)
	if err != nil {
		t.Fatalf("unit8 SIGKILL reopen: Claim on /check: %v", err)
	}
	secondCookie, secondLS := unit8Read(t, tab2)
	// Data verdict is REPORTED, not asserted: SIGKILL cannot guarantee
	// unflushed writes (see test comment above). The assertions are that
	// reopen/Claim/read all worked, which reaching this line proves.
	t.Logf("unit8 SIGKILL data verdict: first(cookie=%q ls=%q) second(cookie=%q ls=%q) cookieSurvived=%v lsSurvived=%v",
		firstCookie, firstLS, secondCookie, secondLS,
		secondCookie == firstCookie, secondLS == firstLS)
	if secondLS == firstLS && secondCookie == firstCookie {
		t.Logf("unit8 SIGKILL data verdict: SURVIVED (cookie+localStorage equal after reopen)")
	} else {
		t.Logf("unit8 SIGKILL data verdict: LOST/PARTIAL (Chromium lost unflushed writes on SIGKILL; reopen itself succeeded)")
	}
}

// (b) Alive-pid safety: fake stale singleton files whose recorded pid is
// this (live) test process. Launch must refuse the profile with a clear
// error and delete NOTHING: both foreground Start and StartDetached (the
// shared rod launch path).
func TestUnit8AliveSingletonRefused(t *testing.T) {
	ctx := context.Background()
	profile := t.TempDir()
	livePID := os.Getpid()
	lockTarget := fmt.Sprintf("unit8host-%d", livePID)
	port, err := freeLoopbackPort()
	if err != nil {
		t.Fatal(err)
	}
	devTools := fmt.Sprintf("%d\n/devtools/browser/unit8-fake\n", port)
	files := map[string]string{
		"SingletonSocket":    "unit8-fake-socket-marker",
		"SingletonCookie":    "unit8-fake-cookie-marker",
		"DevToolsActivePort": devTools,
	}
	if err := os.Symlink(lockTarget, filepath.Join(profile, "SingletonLock")); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(profile, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	assertIntact := func() {
		t.Helper()
		target, err := os.Readlink(filepath.Join(profile, "SingletonLock"))
		if err != nil || target != lockTarget {
			t.Fatalf("SingletonLock changed: target=%q err=%v; want %q (nothing may be deleted)", target, err, lockTarget)
		}
		for name, content := range files {
			data, err := os.ReadFile(filepath.Join(profile, name))
			if err != nil || string(data) != content {
				t.Fatalf("%s changed: data=%q err=%v; want %q (nothing may be deleted)", name, data, err, content)
			}
		}
	}
	assertClearRefusal := func(kind string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("unit8 alive-pid %s: launch SUCCEEDED against a profile whose SingletonLock pid %d is alive; want a clear refusal", kind, livePID)
		}
		msg := err.Error()
		if !strings.Contains(msg, "SingletonLock") || !strings.Contains(msg, strconv.Itoa(livePID)) || !strings.Contains(msg, "refusing") {
			t.Fatalf("unit8 alive-pid %s: error not a clear live-owner refusal: %v", kind, err)
		}
		t.Logf("unit8 alive-pid %s refused: %v", kind, err)
	}

	assertClearRefusal("Start", NewRod(profile).Start(ctx, false))
	assertIntact()
	assertClearRefusal("StartDetached", NewRod(profile).StartDetached(ctx, false))
	assertIntact()
}

// Dead-pid cleanup (the helper behind (a)/(b), proved directly and fast):
// fake singleton files recorded against a child pid that has exited and
// been reaped (confirmed dead by the driver's own zombie-aware pidAlive)
// are removed, ONLY the four singleton names, and a second call is a
// no-op. The aligned headless-shell binary itself leaves no Singleton*
// files after SIGKILL (see rod.go), so the real-kill
// path in (a) cannot exercise this branch on the shell binary; this test
// proves it for the full-Chromium shape (the aborting entries).
func TestUnit8ClearStaleSingletonsDeadPID(t *testing.T) {
	child := exec.Command("true")
	if err := child.Start(); err != nil {
		t.Skipf("UNIT8 NOT RUN: cannot spawn a short-lived child for a dead pid: %v", err)
	}
	deadPID := child.Process.Pid
	if err := child.Wait(); err != nil {
		t.Fatalf("wait dead child: %v", err)
	}
	if pidAlive(deadPID) {
		t.Fatalf("child pid %d still alive after Wait; cannot use it as the dead owner", deadPID)
	}

	profile := t.TempDir()
	if err := os.Symlink(fmt.Sprintf("unit8host-%d", deadPID), filepath.Join(profile, "SingletonLock")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"SingletonSocket", "SingletonCookie", "DevToolsActivePort"} {
		if err := os.WriteFile(filepath.Join(profile, name), []byte("unit8-stale-"+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Keepers: recovery must touch ONLY the four singleton names.
	keepers := map[string]string{
		"keep-me.txt":                       "unit8-keep",
		filepath.Join("Default", "Cookies"): "unit8-keep-cookies",
	}
	for rel, content := range keepers {
		if err := os.MkdirAll(filepath.Join(profile, filepath.Dir(rel)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(profile, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cleaned, err := clearStaleSingletonsIfDead(profile)
	if err != nil {
		t.Fatalf("clearStaleSingletonsIfDead(dead pid %d): %v", deadPID, err)
	}
	if !cleaned {
		t.Fatalf("clearStaleSingletonsIfDead(dead pid %d) cleaned=false; want true", deadPID)
	}
	for _, name := range singletonFileNames {
		if _, err := os.Lstat(filepath.Join(profile, name)); !os.IsNotExist(err) {
			t.Fatalf("stale singleton %s still present after cleanup (err=%v)", name, err)
		}
	}
	for rel, content := range keepers {
		data, err := os.ReadFile(filepath.Join(profile, rel))
		if err != nil || string(data) != content {
			t.Fatalf("keeper %s changed: data=%q err=%v; want %q (cleanup removes ONLY singleton files)", rel, data, err, content)
		}
	}
	cleaned, err = clearStaleSingletonsIfDead(profile)
	if err != nil || cleaned {
		t.Fatalf("second clearStaleSingletonsIfDead = cleaned=%v err=%v; want false, nil (no-op)", cleaned, err)
	}
}

// (c) Detached alignment: StartDetached must resolve the same aligned
// binary as foreground rod, alignedChromiumFor(headed), not findRodChromium's
// old rod-cache Chromium. NOT RUN (named skip) when no aligned binary is
// installed yet on a fresh cache.
func TestUnit8DetachedUsesAlignedChromium(t *testing.T) {
	aligned := alignedChromiumFor(false)
	if aligned == "" {
		t.Skip("UNIT8 NOT RUN: no aligned Chromium installed yet on this fresh cache; detached alignment unproven")
	}
	ctx := context.Background()
	profile := t.TempDir()
	defer func() { _ = NewRod(profile).Shutdown() }()

	r := NewRod(profile)
	if err := r.StartDetached(ctx, false); err != nil {
		t.Fatalf("unit8 detached StartDetached: %v", err)
	}
	if got := r.ExecutablePath(); got != aligned {
		t.Fatalf("detached resolved binary = %q; want alignedChromiumFor(false) = %q", got, aligned)
	}
	if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", r.DetachedPID())); err == nil && exe != aligned {
		t.Fatalf("detached browser /proc exe = %q; want aligned %q", exe, aligned)
	} else {
		t.Logf("detached aligned: pid=%d exe=%q procExeErr=%v", r.DetachedPID(), aligned, err)
	}
	tab, _, err := r.Driver().Claim(ctx, "about:blank", false, 0)
	if err != nil {
		t.Fatalf("unit8 detached Claim: %v", err)
	}
	raw, err := tab.Eval(ctx, `"unit8-ok"`)
	if err != nil || raw != "unit8-ok" {
		t.Fatalf("unit8 detached Eval = %q err=%v; want unit8-ok", raw, err)
	}
	pid := r.DetachedPID()
	if err := r.Shutdown(); err != nil {
		t.Fatalf("unit8 detached Shutdown: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && pidAlive(pid) {
		time.Sleep(100 * time.Millisecond)
	}
	if pidAlive(pid) {
		t.Fatalf("detached pid %d still alive after Shutdown", pid)
	}
}
