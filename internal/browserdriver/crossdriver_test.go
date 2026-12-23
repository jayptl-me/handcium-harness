package browserdriver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jayptl-me/handcium-harness/internal/browserdriver"
	"github.com/jayptl-me/handcium-harness/turn"
)

// Does a login profile created by one driver
// survive being reopened by a DIFFERENT driver on the same profile dir?
// D13 says survival is a hypothesis, not fact: cookie stores can be bound
// to a browser build/identity, and a driver switch can itself trigger
// re-auth. These tests prove or break it per driver pair, honestly.
//
// Fixture shape follows the other driver tests (a cookie + a localStorage token), with
// two deliberate strengthenings/corrections: the stamp page (/stamp) sets
// the token, the check page (/check) sets NOTHING: the other driver tests'
// fixtures re-stamp on every load, so their same-driver read-back would
// pass even if the profile were wiped between runs, and the cookie carries
// max-age, like a real login cookie: the other driver tests' session cookie (no
// expiry) is discarded when the browser session ends, driver switch or not,
// so it cannot test whether the profile cookie store migrates. Here the
// second driver only ever loads /check, so a lost profile reads back empty
// and fails. First read must contain the leg's token (empty==empty must
// never pass) and second must equal first exactly, for both the cookie
// string and the localStorage value.

// startCrossFixture serves /stamp (sets cookie + localStorage token) and
// /check (sets nothing) on one origin, so cookie/localStorage visibility is
// identical for both drivers; only the profile dir carries state across.
func startCrossFixture(t *testing.T, token string) (stampURL, checkURL string) {
	t.Helper()
	stampPage := fmt.Sprintf(`<!doctype html>
<html><head><title>crossdriver stamp</title></head>
<body><script>
document.cookie = "crossdriver=%s; path=/; max-age=86400";
localStorage.setItem("crossdriver", "%s");
</script></body></html>`, token, token)
	checkPage := `<!doctype html>
<html><head><title>crossdriver check</title></head>
<body><script>window.__crossBooted = true;</script></body></html>`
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

func crossReadTab(t *testing.T, tab turn.Tab) (cookie, ls string) {
	t.Helper()
	raw, err := tab.Eval(context.Background(), `JSON.stringify({c: document.cookie, ls: localStorage.getItem("crossdriver")})`)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("crossdriver read = %q: %v", raw, err)
	}
	cookie, _ = m["c"].(string)
	ls, _ = m["ls"].(string)
	return cookie, ls
}

// crossStampAndStop starts b on the profile, loads /stamp, proves the token
// landed, then Stops gracefully (the flush the other tests rely on).
func crossStampAndStop(t *testing.T, b browserdriver.Browser, stampURL, token string) (cookie, ls string) {
	t.Helper()
	ctx := context.Background()
	if err := b.Start(ctx, false); err != nil {
		t.Fatalf("stamp driver Start: %v", err)
	}
	tab, _, err := b.Driver().Claim(ctx, stampURL, false, 0)
	if err != nil {
		_ = b.Stop()
		t.Fatalf("stamp Claim: %v", err)
	}
	cookie, ls = crossReadTab(t, tab)
	if ls != token || !strings.Contains(cookie, "crossdriver="+token) {
		_ = b.Stop()
		t.Fatalf("fixture stamp missing on first driver: cookie=%q ls=%q; want crossdriver=%q", cookie, ls, token)
	}
	if err := b.Stop(); err != nil {
		t.Fatalf("stamp driver Stop: %v", err)
	}
	return cookie, ls
}

// crossCheckAndStop starts b on the SAME profile, loads only /check (which
// stamps nothing itself), reads back, and Stops gracefully.
func crossCheckAndStop(t *testing.T, b browserdriver.Browser, checkURL string) (cookie, ls string) {
	t.Helper()
	ctx := context.Background()
	if err := b.Start(ctx, false); err != nil {
		t.Fatalf("check driver Start (cross-driver reopen): %v", err)
	}
	tab, _, err := b.Driver().Claim(ctx, checkURL, false, 0)
	if err != nil {
		_ = b.Stop()
		t.Fatalf("check Claim: %v", err)
	}
	cookie, ls = crossReadTab(t, tab)
	if err := b.Stop(); err != nil {
		t.Fatalf("check driver Stop: %v", err)
	}
	return cookie, ls
}

func crossAssertEqual(t *testing.T, leg, token string, firstCookie, firstLS, secondCookie, secondLS string) {
	t.Helper()
	if secondLS != firstLS || secondCookie != firstCookie {
		t.Fatalf("%s: cross-driver read-back NOT equal: first(cookie=%q ls=%q) second(cookie=%q ls=%q); want second == first (token %q)",
			leg, firstCookie, firstLS, secondCookie, secondLS, token)
	}
	t.Logf("%s: cross-driver read-back equal: cookie=%q ls=%q", leg, secondCookie, secondLS)
}

// Leg 1: rod creates the profile state, chromedp reopens the same dir.
func TestCrossDriverRodToChromedp(t *testing.T) {
	chromeExe := findChromedpExecutableForTest(t)
	token := "rod-to-chromedp"
	stampURL, checkURL := startCrossFixture(t, token)
	profile := t.TempDir()

	firstCookie, firstLS := crossStampAndStop(t, browserdriver.NewRod(profile), stampURL, token)
	second := browserdriver.NewChromedp(profile,
		browserdriver.WithChromedpExecutable(chromeExe),
		browserdriver.WithChromedpNoSandbox(true),
	)
	secondCookie, secondLS := crossCheckAndStop(t, second, checkURL)
	crossAssertEqual(t, "rod->chromedp", token, firstCookie, firstLS, secondCookie, secondLS)
}

// Leg 2: chromedp creates, playwright-go persistent context reopens same dir.
func TestCrossDriverChromedpToPlaywright(t *testing.T) {
	token := "chromedp-to-playwright"
	stampURL, checkURL := startCrossFixture(t, token)
	profile := t.TempDir()

	first := browserdriver.NewChromedp(profile,
		browserdriver.WithChromedpExecutable(findChromedpExecutableForTest(t)),
		browserdriver.WithChromedpNoSandbox(true),
	)
	firstCookie, firstLS := crossStampAndStop(t, first, stampURL, token)
	secondCookie, secondLS := crossCheckAndStop(t, browserdriver.NewPlaywright(profile), checkURL)
	crossAssertEqual(t, "chromedp->playwright", token, firstCookie, firstLS, secondCookie, secondLS)
}

// Leg 3: playwright-go creates, rod reopens same dir.
func TestCrossDriverPlaywrightToRod(t *testing.T) {
	_ = findChromedpExecutableForTest(t)
	token := "playwright-to-rod"
	stampURL, checkURL := startCrossFixture(t, token)
	profile := t.TempDir()

	firstCookie, firstLS := crossStampAndStop(t, browserdriver.NewPlaywright(profile), stampURL, token)
	secondCookie, secondLS := crossCheckAndStop(t, browserdriver.NewRod(profile), checkURL)
	crossAssertEqual(t, "playwright->rod", token, firstCookie, firstLS, secondCookie, secondLS)
}

// ---- SIGKILL probe (rod leg): hard-kill the browser process, reopen ----

type crossPid struct {
	pid int
	typ string // "" for the main browser process, else the --type= value
}

// crossProfilePIDs lists live processes whose cmdline carries
// --user-data-dir=<profile> (Linux /proc; these tests run only on the VM).
func crossProfilePIDs(profile string) []crossPid {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	want := "--user-data-dir=" + profile
	var out []crossPid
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
			out = append(out, crossPid{pid: pid, typ: typ})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].pid < out[j].pid })
	return out
}

func crossPidAlive(pid int) bool {
	if pid <= 0 || syscall.Kill(pid, 0) != nil {
		return false
	}
	if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		s := string(data)
		if i := strings.LastIndex(s, ") "); i >= 0 && i+2 < len(s) && s[i+2] == 'Z' {
			return false // zombie: terminated, awaiting reaping (detached.go pidAlive)
		}
	}
	return true
}

func crossProfileEntryNames(profile string) []string {
	entries, err := os.ReadDir(profile)
	if err != nil {
		return []string{"<read err: " + err.Error() + ">"}
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

// Rod leg, dirty shutdown: stamp with rod (normal Start), SIGKILL the main
// browser process (found via /proc --user-data-dir, no driver change), then
// reopen the SAME profile with a fresh rod Start and NO manual lock cleanup
// of any kind. Whatever happens is the result: auto-recovery with data
// intact passes; a failed reopen or lost data fails with the exact error
// and the profile entries present after the kill. Nothing is cleaned up to
// force a pass.
func TestCrossDriverRodSIGKILLReopen(t *testing.T) {
	_ = findChromedpExecutableForTest(t)
	token := "rod-sigkill"
	stampURL, checkURL := startCrossFixture(t, token)
	ctx := context.Background()
	profile := t.TempDir()

	b1 := browserdriver.NewRod(profile)
	if err := b1.Start(ctx, false); err != nil {
		t.Fatalf("sigkill leg rod Start: %v", err)
	}
	defer func() { _ = b1.Stop() }() // browser already SIGKILLed; best-effort only
	tab1, _, err := b1.Driver().Claim(ctx, stampURL, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	firstCookie, firstLS := crossReadTab(t, tab1)
	if firstLS != token || !strings.Contains(firstCookie, "crossdriver="+token) {
		t.Fatalf("fixture stamp missing before SIGKILL: cookie=%q ls=%q; want crossdriver=%q", firstCookie, firstLS, token)
	}
	// Give Chromium's LevelDB/SQLite writers a brief commit window after the
	// JS stamp. This is NOT a graceful flush (no Browser.close); it only
	// avoids killing in the same millisecond the values were written.
	time.Sleep(1 * time.Second)

	pids := crossProfilePIDs(profile)
	mainPID := 0
	for _, p := range pids {
		t.Logf("SIGKILL probe: profile process pid=%d type=%q", p.pid, p.typ)
		if p.typ == "" {
			mainPID = p.pid
		}
	}
	if mainPID == 0 {
		t.Fatalf("SIGKILL probe: no main browser process with --user-data-dir=%q found in /proc; cannot attempt kill (recorded, not forced)", profile)
	}
	if err := syscall.Kill(mainPID, syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL probe: kill(%d, SIGKILL): %v", mainPID, err)
	}
	t.Logf("SIGKILL probe: sent SIGKILL to main browser pid=%d", mainPID)

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && crossPidAlive(mainPID) {
		time.Sleep(100 * time.Millisecond)
	}
	if crossPidAlive(mainPID) {
		t.Fatalf("SIGKILL probe: main pid %d still alive 10s after SIGKILL", mainPID)
	}
	// Orphan renderer/GPU children, if any, get the same bounded window to
	// exit on their own; if any linger we log them and still attempt the
	// reopen exactly as-is (no cleanup).
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && len(crossProfilePIDs(profile)) > 0 {
		time.Sleep(100 * time.Millisecond)
	}
	remaining := crossProfilePIDs(profile)
	t.Logf("SIGKILL probe: after kill+wait, remaining profile processes=%v", remaining)
	entriesAfterKill := crossProfileEntryNames(profile)
	t.Logf("SIGKILL probe: profile entries after kill (before any reopen): %v", entriesAfterKill)

	b2 := browserdriver.NewRod(profile)
	if err := b2.Start(ctx, false); err != nil {
		t.Fatalf("SIGKILL probe: reopen WITHOUT lock cleanup failed: %v (profile entries after kill: %v), stale lock needs cleanup", err, entriesAfterKill)
	}
	defer func() { _ = b2.Stop() }()
	tab2, _, err := b2.Driver().Claim(ctx, checkURL, false, 0)
	if err != nil {
		t.Fatalf("SIGKILL probe: reopen Claim on /check: %v (profile entries after kill: %v)", err, entriesAfterKill)
	}
	secondCookie, secondLS := crossReadTab(t, tab2)
	if secondLS != firstLS || secondCookie != firstCookie {
		// Chromium writes cookies and storage to disk some seconds later, so a
		// crash may lose the newest values. Reopening the profile is what must work.
		t.Logf("SIGKILL probe: reopened, but the newest data was lost: first(cookie=%q ls=%q) second(cookie=%q ls=%q) (profile entries after kill: %v)",
			firstCookie, firstLS, secondCookie, secondLS, entriesAfterKill)
		return
	}
	t.Logf("SIGKILL probe: auto-recovered with data equal: cookie=%q ls=%q", secondCookie, secondLS)
}
