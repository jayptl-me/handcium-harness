package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type webTestGrant struct {
	CWD     string   `json:"cwd"`
	Expires float64  `json:"expires"`
	Allow   []string `json:"allow"`
}

type webFixture struct {
	t             *testing.T
	dir           string
	project       string
	allowPath     string
	now           time.Time
	bootstraps    []string
	bootouts      []string
	health        map[int]bool
	sleeps        []time.Duration
	timers        []time.Time
	nextPID       int
	killed        []int
	allowCalls    [][]string
	funnelStat    string
	funnelOffed   int
	funnelOffErr  error
	bootstrapFn   func(ctx context.Context, uid, plist string) error
	bootoutFn     func(ctx context.Context, uid, label string) error
	allowFn       func(ctx context.Context, args []string) int
	sleepFn       func(d time.Duration)
	originalAllow func(context.Context, []string) int
}

func newWebFixture(t *testing.T) *webFixture {
	t.Helper()
	f := &webFixture{
		t:         t,
		dir:       t.TempDir(),
		project:   t.TempDir(),
		allowPath: filepath.Join(t.TempDir(), "allow.json"),
		now:       time.Now().Truncate(time.Second),
		health: map[int]bool{
			8080: true,
			8081: true,
			9888: true,
		},
	}
	t.Setenv("HANDCIUM_ALLOW_PATH", f.allowPath)

	origGOOS, origGetuid, origGetpid := webGOOS, webGetuid, webGetpid
	origNow, origSleep, origStateDir := webNow, webSleep, webStateDir
	origAllow, origHealth := webAllow, webHealth
	origBootstrap, origBootout := webBootstrap, webBootout
	origStartTimer, origKill, origIsTimer := webStartTimer, webKill, webIsTimer
	origFunnelStat, origFunnelOff := webFunnelStat, webFunnelOff
	webIsTimer = func(int) bool { return true }
	f.originalAllow = webAllow
	t.Cleanup(func() {
		webGOOS, webGetuid, webGetpid = origGOOS, origGetuid, origGetpid
		webNow, webSleep, webStateDir = origNow, origSleep, origStateDir
		webAllow, webHealth = origAllow, origHealth
		webBootstrap, webBootout = origBootstrap, origBootout
		webStartTimer, webKill, webIsTimer = origStartTimer, origKill, origIsTimer
		webFunnelStat, webFunnelOff = origFunnelStat, origFunnelOff
	})

	webGOOS = "darwin"
	webGetuid = func() int { return 501 }
	webGetpid = func() int { return 4242 }
	webStateDir = func() string { return f.dir }
	webNow = func() time.Time { return f.now }
	webSleep = func(d time.Duration) {
		f.sleeps = append(f.sleeps, d)
		if f.sleepFn != nil {
			f.sleepFn(d)
			return
		}
		f.now = f.now.Add(d)
	}
	webHealth = func(port int) bool { return f.health[port] }
	webAllow = func(ctx context.Context, args []string) int {
		f.allowCalls = append(f.allowCalls, append([]string(nil), args...))
		if f.allowFn != nil {
			return f.allowFn(ctx, args)
		}
		return f.originalAllow(ctx, args)
	}
	webBootstrap = func(ctx context.Context, uid, plist string) error {
		f.bootstraps = append(f.bootstraps, plist)
		if f.bootstrapFn != nil {
			return f.bootstrapFn(ctx, uid, plist)
		}
		return nil
	}
	webBootout = func(ctx context.Context, uid, label string) error {
		f.bootouts = append(f.bootouts, label)
		if f.bootoutFn != nil {
			return f.bootoutFn(ctx, uid, label)
		}
		return nil
	}
	webStartTimer = func(at time.Time) (int, error) {
		f.timers = append(f.timers, at)
		f.nextPID++
		return f.nextPID, nil
	}
	webFunnelStat = func(ctx context.Context) (string, error) { return f.funnelStat, nil }
	webFunnelOff = func(ctx context.Context) error {
		f.funnelOffed++
		return f.funnelOffErr
	}
	webKill = func(pid int) error {
		f.killed = append(f.killed, pid)
		return nil
	}
	return f
}

func (f *webFixture) plistPath(label string) string {
	return filepath.Join(f.dir, label+".plist")
}

func (f *webFixture) writePlist(label, session, cwd, publicURL string) {
	f.t.Helper()
	args := []string{"handcium-harness", "hands", "--session", session, "--cwd", cwd}
	if publicURL != "" {
		args = append(args, "--public-url", publicURL)
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>ProgramArguments</key><array>`)
	for _, a := range args {
		b.WriteString("<string>" + a + "</string>")
	}
	b.WriteString(`</array></dict></plist>`)
	if err := os.WriteFile(f.plistPath(label), []byte(b.String()), 0o644); err != nil {
		f.t.Fatalf("write plist %s: %v", label, err)
	}
}

func (f *webFixture) writeAllPlists() {
	for _, d := range webDoors {
		url := ""
		if d.Name == "hands-http" {
			url = "https://mac.tailnet.ts.net"
		}
		f.writePlist(d.Label, d.Session, f.project, url)
	}
}

func (f *webFixture) grants() map[string]webTestGrant {
	f.t.Helper()
	data, err := os.ReadFile(f.allowPath)
	if err != nil {
		return map[string]webTestGrant{}
	}
	var table map[string]webTestGrant
	if err := json.Unmarshal(data, &table); err != nil {
		f.t.Fatalf("unmarshal grants %s: %v", data, err)
	}
	return table
}

func (f *webFixture) run(args ...string) (int, string, string) {
	var code int
	out, errOut := captureOutput(f.t, func() {
		code = run(append([]string{"handcium-harness"}, args...))
	})
	return code, out, errOut
}

func TestWebOnStartsJobsGrantsTimerAndHealth(t *testing.T) {
	f := newWebFixture(t)
	f.now = time.Now().Truncate(time.Second)
	f.writeAllPlists()

	code, out, errOut := f.run("web", "on", "--hours", "3")
	if code != 0 {
		t.Fatalf("web on = %d, stdout=%q stderr=%q, want 0", code, out, errOut)
	}
	if len(f.bootstraps) != 3 {
		t.Fatalf("bootstraps = %v, want 3", f.bootstraps)
	}
	wantLabels := []string{"me.jayptl.handcium-tunnel", "me.jayptl.handcium-tunnel-pro", "me.jayptl.handcium-hands-http"}
	for i, label := range wantLabels {
		if f.bootstraps[i] != filepath.Join(f.dir, label+".plist") {
			t.Fatalf("bootstrap[%d] = %q, want plist for %s in state dir", i, f.bootstraps[i], label)
		}
	}

	grants := f.grants()
	for _, session := range []string{"handcium-tunnel", "handcium-tunnel-pro", "hands-http"} {
		g, ok := grants[session]
		if !ok {
			t.Fatalf("missing grant %q in %+v", session, grants)
		}
		if !containsString(g.Allow, "write") || !containsString(g.Allow, "run") {
			t.Fatalf("grant %q allow = %v, want write and run", session, g.Allow)
		}
		wantExp := float64(f.now.Add(3 * time.Hour).Unix())
		if diff := g.Expires - wantExp; diff < -60 || diff > 60 {
			t.Fatalf("grant %q expires %.0f, want about %.0f", session, g.Expires, wantExp)
		}
	}

	if len(f.timers) != 1 {
		t.Fatalf("timers = %v, want 1", f.timers)
	}
	wantEnd := f.now.Add(3 * time.Hour)
	if !f.timers[0].Equal(wantEnd) {
		t.Fatalf("timer at %v, want %v", f.timers[0], wantEnd)
	}
	pid, ok := readTimerPIDForTest(t, f.dir)
	if !ok || pid != 1 {
		t.Fatalf("timer pid = %d ok=%v, want 1", pid, ok)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "state.json")); err != nil {
		t.Fatalf("state.json missing: %v", err)
	}
	for _, port := range []string{"8080", "8081", "9888"} {
		if !strings.Contains(out, port) {
			t.Fatalf("stdout %q missing port %s", out, port)
		}
	}
	if !strings.Contains(out, ": on") {
		t.Fatalf("stdout %q missing on lines", out)
	}
}

func TestWebOffStopsJobsGrantsTimerAndIsSafeTwice(t *testing.T) {
	f := newWebFixture(t)
	f.writeAllPlists()
	if code, out, errOut := f.run("web", "on", "--hours", "1"); code != 0 {
		t.Fatalf("initial on = %d stdout=%q stderr=%q", code, out, errOut)
	}
	f.bootouts = nil
	f.killed = nil

	code, out, errOut := f.run("web", "off")
	if code != 0 {
		t.Fatalf("web off = %d stdout=%q stderr=%q", code, out, errOut)
	}
	if len(f.bootouts) != 3 {
		t.Fatalf("bootouts = %v, want 3", f.bootouts)
	}
	for _, label := range []string{"me.jayptl.handcium-tunnel", "me.jayptl.handcium-tunnel-pro", "me.jayptl.handcium-hands-http"} {
		if !containsString(f.bootouts, label) {
			t.Fatalf("bootouts %v missing %s", f.bootouts, label)
		}
		if !strings.Contains(out, label) {
			t.Fatalf("off stdout %q missing %s", out, label)
		}
	}
	if grants := f.grants(); len(grants) != 0 {
		t.Fatalf("grants after off = %+v, want empty", grants)
	}
	if !containsInt(f.killed, 1) {
		t.Fatalf("killed = %v, want timer pid 1", f.killed)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "timer.pid")); !os.IsNotExist(err) {
		t.Fatalf("timer.pid still exists after off (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "state.json")); !os.IsNotExist(err) {
		t.Fatalf("state.json still exists after off (err=%v)", err)
	}

	f.bootouts = nil
	f.killed = nil
	code, out, errOut = f.run("web", "off")
	if code != 0 {
		t.Fatalf("second web off = %d stdout=%q stderr=%q", code, out, errOut)
	}
	if len(f.killed) != 0 {
		t.Fatalf("second off killed %v, want nothing", f.killed)
	}
	if len(f.bootouts) != 3 {
		t.Fatalf("second off bootouts = %v, want 3 idempotent calls", f.bootouts)
	}
	if !strings.Contains(out, "not running") && !strings.Contains(out, "no timer running") {
		t.Fatalf("second off stdout %q should say what was not running", out)
	}
}

func TestWebOnHalfwayFailureTurnsEverythingBackOff(t *testing.T) {
	f := newWebFixture(t)
	f.writeAllPlists()
	if err := os.MkdirAll(filepath.Dir(f.allowPath), 0o700); err != nil {
		t.Fatal(err)
	}
	seed := `{"handcium-tunnel":{"cwd":"` + f.project + `","expires":9999999999,"allow":["write","run"]},"other":{"cwd":"` + f.project + `","expires":9999999999,"allow":["run"]}}`
	if err := os.WriteFile(f.allowPath, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	attempts := 0
	f.bootstrapFn = func(_ context.Context, _, plist string) error {
		if strings.Contains(plist, "handcium-tunnel-pro") {
			attempts++
			return errors.New("Bootstrap failed: 5: Input/output error")
		}
		return nil
	}

	code, out, errOut := f.run("web", "on", "--hours", "2")
	if code == 0 {
		t.Fatalf("web on with failing bootstrap = 0, want nonzero")
	}
	if attempts != 6 {
		t.Fatalf("bootstrap attempts for failing job = %d, want 6", attempts)
	}
	if !strings.Contains(errOut, "Bootstrap failed: 5") {
		t.Fatalf("stderr %q missing bootstrap error", errOut)
	}
	if !containsString(f.bootouts, "me.jayptl.handcium-tunnel") {
		t.Fatalf("cleanup bootouts %v missing already-started tunnel job", f.bootouts)
	}
	grants := f.grants()
	if _, ok := grants["handcium-tunnel"]; ok {
		t.Fatalf("tunnel grant survived failed on: %+v", grants)
	}
	if _, ok := grants["other"]; !ok {
		t.Fatalf("unrelated grant was removed by cleanup: %+v", grants)
	}
	// The timer starts before any door opens, so a failed start must stop it again.
	if len(f.timers) != 1 || len(f.killed) != 1 || f.killed[0] != f.nextPID {
		t.Fatalf("timers=%v killed=%v, want the one timer stopped", f.timers, f.killed)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "state.json")); !os.IsNotExist(err) {
		t.Fatalf("state.json survived failed on (err=%v)", err)
	}
	if !strings.Contains(out, "stopped job") {
		t.Fatalf("stdout %q should report cleanup stops", out)
	}
}

func TestWebSecondOnReplacesOldTimerAndGrants(t *testing.T) {
	f := newWebFixture(t)
	f.now = time.Now().Truncate(time.Second)
	f.writeAllPlists()
	if code, out, errOut := f.run("web", "on", "--hours", "1"); code != 0 {
		t.Fatalf("first on = %d stdout=%q stderr=%q", code, out, errOut)
	}
	firstEnd := f.now.Add(time.Hour)
	if len(f.timers) != 1 || !f.timers[0].Equal(firstEnd) {
		t.Fatalf("first timer = %v, want %v", f.timers, firstEnd)
	}
	firstGrants := f.grants()

	f.killed = nil
	f.bootstraps = nil
	code, out, errOut := f.run("web", "on", "--hours", "4")
	if code != 0 {
		t.Fatalf("second on = %d stdout=%q stderr=%q", code, out, errOut)
	}
	if !containsInt(f.killed, 1) {
		t.Fatalf("second on killed %v, want old timer pid 1", f.killed)
	}
	if len(f.timers) != 2 {
		t.Fatalf("timers = %v, want 2", f.timers)
	}
	wantEnd := f.now.Add(4 * time.Hour)
	if !f.timers[1].Equal(wantEnd) {
		t.Fatalf("second timer at %v, want %v", f.timers[1], wantEnd)
	}
	pid, ok := readTimerPIDForTest(t, f.dir)
	if !ok || pid != 2 {
		t.Fatalf("timer pid = %d ok=%v, want 2", pid, ok)
	}
	if len(f.bootstraps) != 3 {
		t.Fatalf("second on bootstraps = %v, want 3", f.bootstraps)
	}
	secondGrants := f.grants()
	for _, session := range []string{"handcium-tunnel", "handcium-tunnel-pro", "hands-http"} {
		if secondGrants[session].Expires <= firstGrants[session].Expires {
			t.Fatalf("grant %q was not extended: first=%v second=%v", session, firstGrants[session], secondGrants[session])
		}
	}
}

func TestWebOffAtExpiresAfterSleep(t *testing.T) {
	f := newWebFixture(t)
	f.writeAllPlists()
	if err := os.MkdirAll(filepath.Dir(f.allowPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.allowPath, []byte(`{"handcium-tunnel":{"cwd":"`+f.project+`","expires":9999999999,"allow":["write","run"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now().Truncate(time.Second)
	f.now = start
	at := start.Add(2 * time.Hour)
	// Simulate the Mac sleeping through the whole remaining wait: the first
	// 30s poll wakes up five hours later.
	f.sleepFn = func(time.Duration) { f.now = f.now.Add(5 * time.Hour) }

	code, out, errOut := f.run("web", "off", "--at", at.UTC().Format(time.RFC3339Nano))
	if code != 0 {
		t.Fatalf("web off --at = %d stdout=%q stderr=%q", code, out, errOut)
	}
	if len(f.sleeps) != 1 {
		t.Fatalf("sleeps = %v, want 1 poll after oversleep", f.sleeps)
	}
	for _, d := range f.sleeps {
		if d <= 0 || d > 30*time.Second {
			t.Fatalf("timer poll slept %v, want >0 and <=30s", d)
		}
	}
	if len(f.bootouts) != 3 {
		t.Fatalf("bootouts = %v, want 3 after expiry", f.bootouts)
	}
	if grants := f.grants(); len(grants) != 0 {
		t.Fatalf("grants after expiry = %+v, want empty", grants)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "state.json")); !os.IsNotExist(err) {
		t.Fatalf("state.json after expiry err=%v, want absent", err)
	}
}

func TestWebOffAlreadyOff(t *testing.T) {
	f := newWebFixture(t)
	f.writeAllPlists()
	f.bootoutFn = func(context.Context, string, string) error {
		return errors.New("Could not find service")
	}

	code, out, errOut := f.run("web", "off")
	if code != 0 {
		t.Fatalf("web off when already off = %d stdout=%q stderr=%q", code, out, errOut)
	}
	if len(f.bootouts) != 3 {
		t.Fatalf("bootouts = %v, want 3", f.bootouts)
	}
	if len(f.killed) != 0 {
		t.Fatalf("killed = %v, want nothing", f.killed)
	}
	for _, label := range []string{"me.jayptl.handcium-tunnel", "me.jayptl.handcium-tunnel-pro", "me.jayptl.handcium-hands-http"} {
		if !strings.Contains(out, label) {
			t.Fatalf("stdout %q missing %s", out, label)
		}
	}
	if !strings.Contains(out, "no timer running") {
		t.Fatalf("stdout %q should say no timer running", out)
	}
}

func TestWebOffTurnsOffTheFunnelPointingAtADoor(t *testing.T) {
	f := newWebFixture(t)
	f.writeAllPlists()
	f.funnelStat = "https://mac.tailnet.ts.net (Funnel on)\n" +
		"|-- / proxy http://127.0.0.1:9888\n"

	code, out, errOut := f.run("web", "off")
	if code != 0 {
		t.Fatalf("web off = %d stdout=%q stderr=%q", code, out, errOut)
	}
	if f.funnelOffed != 1 {
		t.Fatalf("funnel off calls = %d, want 1", f.funnelOffed)
	}
	if !strings.Contains(out, "turned off the public funnel (was port 9888)") {
		t.Fatalf("stdout %q should say the funnel went off", out)
	}
}

func TestWebOffLeavesAFunnelThatIsNotOurs(t *testing.T) {
	f := newWebFixture(t)
	f.writeAllPlists()
	f.funnelStat = "https://mac.tailnet.ts.net (Funnel on)\n" +
		"|-- / proxy http://127.0.0.1:3773\n"

	code, out, errOut := f.run("web", "off")
	if code != 0 {
		t.Fatalf("web off = %d stdout=%q stderr=%q", code, out, errOut)
	}
	if f.funnelOffed != 0 {
		t.Fatalf("funnel off calls = %d, want 0", f.funnelOffed)
	}
	if !strings.Contains(out, "no public funnel to turn off") {
		t.Fatalf("stdout %q should say nothing was funneled", out)
	}
}

func TestWebOffSaysWhenTheFunnelWouldNotGo(t *testing.T) {
	f := newWebFixture(t)
	f.writeAllPlists()
	f.funnelStat = "|-- / proxy http://127.0.0.1:8080\n"
	f.funnelOffErr = errors.New("tailscale: not logged in")

	code, out, _ := f.run("web", "off")
	if code != 0 {
		t.Fatalf("web off = %d despite funnel error", code)
	}
	if !strings.Contains(out, "public funnel still on: tailscale: not logged in") {
		t.Fatalf("stdout %q should report the failed funnel shutdown", out)
	}
}

func TestWebMissingPlistIsSkipped(t *testing.T) {
	f := newWebFixture(t)
	f.writeAllPlists()
	missing := f.plistPath("me.jayptl.handcium-tunnel-pro")
	if err := os.Remove(missing); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := f.run("web", "on", "--hours", "1")
	if code != 0 {
		t.Fatalf("web on with missing plist = %d stdout=%q stderr=%q", code, out, errOut)
	}
	if !strings.Contains(out, "missing") || !strings.Contains(out, missing) {
		t.Fatalf("stdout %q should name missing plist %s", out, missing)
	}
	if len(f.bootstraps) != 2 {
		t.Fatalf("bootstraps = %v, want only 2", f.bootstraps)
	}
	grants := f.grants()
	if _, ok := grants["handcium-tunnel-pro"]; ok {
		t.Fatalf("grant written for skipped door: %+v", grants)
	}
	if _, ok := grants["handcium-tunnel"]; !ok {
		t.Fatalf("tunnel grant missing: %+v", grants)
	}
}

func TestWebStatusShowsDoorsTimeLeftAndPublicAddress(t *testing.T) {
	f := newWebFixture(t)
	f.now = time.Now().Truncate(time.Second)
	f.writeAllPlists()
	f.health = map[int]bool{8080: true, 8081: false, 9888: true}
	if code, out, errOut := f.run("web", "on", "--hours", "2"); code != 0 {
		t.Fatalf("on = %d stdout=%q stderr=%q", code, out, errOut)
	}

	code, out, errOut := f.run("web", "status")
	if code != 0 {
		t.Fatalf("status = %d stdout=%q stderr=%q", code, out, errOut)
	}
	for _, want := range []string{
		"tunnel (8080): on",
		"tunnel-pro (8081): off",
		"hands-http (9888): on",
		"time left:",
		"public address: https://mac.tailnet.ts.net",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("status stdout %q missing %q", out, want)
		}
	}
}

func TestWebNotSupportedOnLinux(t *testing.T) {
	f := newWebFixture(t)
	webGOOS = "linux"
	code, _, errOut := f.run("web", "status")
	if code != 2 {
		t.Fatalf("web status on linux = %d, want 2", code)
	}
	if !strings.Contains(errOut, "not supported yet") {
		t.Fatalf("stderr %q missing not supported yet", errOut)
	}
}

func TestWebHoursAreCappedAtEight(t *testing.T) {
	f := newWebFixture(t)
	f.writeAllPlists()
	code, out, errOut := f.run("web", "on", "--hours", "24")
	if code != 0 {
		t.Fatalf("web on --hours 24 = %d stdout=%q stderr=%q", code, out, errOut)
	}
	if len(f.timers) != 1 {
		t.Fatalf("timers = %v, want 1", f.timers)
	}
	if got := f.timers[0].Sub(f.now); got != 8*time.Hour {
		t.Fatalf("timer delay = %v, want capped 8h", got)
	}
}

func readTimerPIDForTest(t *testing.T, dir string) (int, bool) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "timer.pid"))
	if err != nil {
		return 0, false
	}
	var pid int
	if _, err := fmt.Sscan(strings.TrimSpace(string(data)), &pid); err != nil {
		t.Fatalf("parse timer.pid %q: %v", data, err)
	}
	return pid, true
}

func containsString(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

func containsInt(xs []int, want int) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

func TestWebOffNeverKillsAStranger(t *testing.T) {
	f := newWebFixture(t)
	webIsTimer = func(int) bool { return false } // the number was reused after a restart
	if err := writeWebTimerPID(f.dir, 777); err != nil {
		t.Fatal(err)
	}
	performWebOff(context.Background(), false)
	if len(f.killed) != 0 {
		t.Fatalf("killed %v", f.killed)
	}
}

func TestWebCancelledOnStillTurnsOff(t *testing.T) {
	f := newWebFixture(t)
	f.writeAllPlists()
	ctx, cancel := context.WithCancel(context.Background())
	f.bootstrapFn = func(context.Context, string, string) error { cancel(); return nil }
	var offErr error
	f.bootoutFn = func(c context.Context, _, _ string) error { offErr = c.Err(); return nil }
	if code := runWebOn(ctx, nil); code == 0 {
		t.Fatal("a cancelled on reported success")
	}
	if offErr != nil {
		t.Fatalf("turning off ran with a cancelled context: %v", offErr)
	}
	if len(f.grants()) != 0 {
		t.Fatalf("grants left behind: %v", f.grants())
	}
}

func TestWebSessionsMatchTheRealTunnels(t *testing.T) {
	want := []string{"handcium-tunnel", "handcium-tunnel-pro", "hands-http"}
	for i, d := range webDoors {
		if d.Session != want[i] {
			t.Fatalf("door %s grants session %q, want %q", d.Name, d.Session, want[i])
		}
	}
}

func TestWebOffCancelsStoredLogins(t *testing.T) {
	f := newWebFixture(t)
	store := filepath.Join(t.TempDir(), "oauth.json")
	t.Setenv("HANDCIUM_OAUTH_STORE", store)
	f.writeAllPlists()
	if code, out, errOut := f.run("web", "on", "--hours", "1"); code != 0 {
		t.Fatalf("on = %d stdout=%q stderr=%q", code, out, errOut)
	}

	now := time.Now().UTC()
	fixture := fmt.Sprintf(`{"version":1,"clients":[],"logins":[{"id":"lg-test","client_id":"cl",`+
		`"access_token_hash":"aa","access_expires_at":%q,`+
		`"refresh_token_hash":"bb","refresh_expires_at":%q,`+
		`"created_at":%q,"last_used_at":%q}]}`,
		now.Add(time.Hour).Format(time.RFC3339Nano),
		now.Add(24*time.Hour).Format(time.RFC3339Nano),
		now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
	if err := os.MkdirAll(filepath.Dir(store), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store, []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := f.run("web", "off")
	if code != 0 {
		t.Fatalf("off = %d stdout=%q stderr=%q", code, out, errOut)
	}
	if !strings.Contains(out, "cancelled 1 stored login") {
		t.Fatalf("off stdout %q should say it cancelled the stored login", out)
	}
	data, err := os.ReadFile(store)
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Logins []json.RawMessage `json:"logins"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatalf("store after off does not parse: %v", err)
	}
	if len(st.Logins) != 0 {
		t.Fatalf("logins after off = %d, want 0", len(st.Logins))
	}
}
