package browserdriver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jayptl-me/handcium-harness/internal/browserdriver"
)

// Unit 3 (PLAN §3.2 blocker, D11): a LONG-LIVED DETACHED browser that
// survives the agent process exiting, with a durable tab registry, so the
// per-turn processes T3 spawns keep chat context. The rod driver's
// in-process Start/Stop (Unit 2) ends the browser with the process; these
// tests prove the detached mode instead:
//
//   - helper process A starts detached, opens the fixture page, writes
//     in-memory page state, and EXITS without stopping the browser;
//   - helper process B (a fresh process, like the next ACP turn) attaches
//     via the persisted files and reads the same in-memory state back from
//     the same tab — proof it reattached to the live page, not a restart;
//   - a second AttachExisting while running reuses the same browser
//     (same control URL, same pid — no duplicate launch);
//   - StopForeground / Stop (detached) never kill the browser; only the
//     explicit Shutdown does, and it removes the persisted state files.

const (
	unit3HelperModeEnv  = "HANDCIUM_UNIT3_HELPER_MODE"
	unit3ProfileEnv     = "HANDCIUM_UNIT3_PROFILE"
	unit3URLEnv         = "HANDCIUM_UNIT3_URL"
	unit3TabIDEnv       = "HANDCIUM_UNIT3_TAB_ID"
	unit3OutEnv         = "HANDCIUM_UNIT3_OUT"
	unit3DetachedFile   = "handcium-detached.json"
	unit3RegistryFile   = "handcium-tabs.json"
	unit3FixtureMemVal  = "A-state"
	unit3FixtureSetJS   = `JSON.stringify({mem:(window.__unit3="A-state"), ls:(localStorage.setItem("unit3","A-state"),"A-state")})`
	unit3FixtureReadJS  = `JSON.stringify({mem:(window.__unit3||""), ls:(localStorage.getItem("unit3")||"")})`
)

type unit3HelperResult struct {
	TabID      int    `json:"tabId"`
	PID        int    `json:"pid"`
	ControlURL string `json:"controlURL"`
	Mem        string `json:"mem"`
	LS         string `json:"ls"`
	Err        string `json:"err,omitempty"`
}

// TestDetachedHelperProcess is the re-exec'd helper (the "agent process").
// With no UNIT3 env it returns immediately (normal suite run). Mode A
// starts the detached browser, claims the fixture tab, writes page state
// and os.Exit(0)s WITHOUT any stop — simulating a per-turn process ending.
// Mode B attaches to the persisted browser/registry and reads the state.
func TestDetachedHelperProcess(t *testing.T) {
	_ = findChromedpExecutableForTest(t)
	mode := os.Getenv(unit3HelperModeEnv)
	if mode == "" {
		return
	}
	profile := os.Getenv(unit3ProfileEnv)
	url := os.Getenv(unit3URLEnv)
	outPath := os.Getenv(unit3OutEnv)
	ctx := context.Background()
	res := unit3HelperResult{}
	fail := func(err error) {
		res.Err = err.Error()
		_ = writeUnit3Result(outPath, res)
		fmt.Fprintln(os.Stderr, "unit3 helper:", err)
		os.Exit(1)
	}
	b := browserdriver.NewRod(profile)
	switch mode {
	case "A":
		if err := b.StartDetached(ctx, false); err != nil {
			fail(fmt.Errorf("A StartDetached: %w", err))
		}
		tab, _, err := b.Driver().Claim(ctx, url, false, 0)
		if err != nil {
			fail(fmt.Errorf("A Claim: %w", err))
		}
		if _, err := tab.Eval(ctx, unit3FixtureSetJS); err != nil {
			fail(fmt.Errorf("A Eval set: %w", err))
		}
		res.TabID, res.PID, res.ControlURL = tab.ID(), b.DetachedPID(), b.ControlURL()
		if err := writeUnit3Result(outPath, res); err != nil {
			fail(err)
		}
		// Deliberately NO Stop/StopForeground/Shutdown: process exit is
		// the event under test. The detached browser must survive it.
		os.Exit(0)
	case "B":
		if err := b.AttachExisting(ctx); err != nil {
			fail(fmt.Errorf("B AttachExisting: %w", err))
		}
		tabID, err := strconv.Atoi(os.Getenv(unit3TabIDEnv))
		if err != nil {
			fail(fmt.Errorf("B tab id: %w", err))
		}
		tab, err := b.Driver().Attach(ctx, tabID)
		if err != nil {
			fail(fmt.Errorf("B Attach tab %d: %w", tabID, err))
		}
		raw, err := tab.Eval(ctx, unit3FixtureReadJS)
		if err != nil {
			fail(fmt.Errorf("B Eval read: %w", err))
		}
		var read map[string]any
		if err := json.Unmarshal([]byte(raw), &read); err != nil {
			fail(fmt.Errorf("B read %q: %w", raw, err))
		}
		res.TabID = tabID
		res.PID, res.ControlURL = b.DetachedPID(), b.ControlURL()
		res.Mem, _ = read["mem"].(string)
		res.LS, _ = read["ls"].(string)
		if err := writeUnit3Result(outPath, res); err != nil {
			fail(err)
		}
		os.Exit(0)
	default:
		fail(fmt.Errorf("unknown helper mode %q", mode))
	}
}

func writeUnit3Result(path string, res unit3HelperResult) error {
	if path == "" {
		return fmt.Errorf("no UNIT3 out path")
	}
	b, err := json.Marshal(res)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

func runUnit3Helper(t *testing.T, mode, profile, url string, tabID int) unit3HelperResult {
	t.Helper()
	out := filepath.Join(t.TempDir(), "helper-"+mode+".json")
	env := append(os.Environ(),
		unit3HelperModeEnv+"="+mode,
		unit3ProfileEnv+"="+profile,
		unit3URLEnv+"="+url,
		unit3OutEnv+"="+out,
		unit3TabIDEnv+"="+strconv.Itoa(tabID),
	)
	cmd := exec.Command(os.Args[0], "-test.run", "^TestDetachedHelperProcess$", "-test.count=1")
	cmd.Env = env
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helper %s exited err=%v output:\n%s", mode, err, output)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("helper %s result read: %v (output:\n%s)", mode, err, output)
	}
	var res unit3HelperResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("helper %s result %q: %v", mode, raw, err)
	}
	if res.Err != "" {
		t.Fatalf("helper %s reported: %s (output:\n%s)", mode, res.Err, output)
	}
	return res
}

func unit3PidAlive(pid int) bool {
	if pid <= 0 || syscall.Kill(pid, 0) != nil {
		return false
	}
	// Zombie = terminated (see driver pidAlive): a setsid browser whose
	// parent is this live test process stays a zombie until reaped.
	if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		s := string(data)
		if i := strings.LastIndex(s, ") "); i >= 0 && i+2 < len(s) && s[i+2] == 'Z' {
			return false
		}
	}
	return true
}

func unit3WaitPidDead(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !unit3PidAlive(pid) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("pid %d still alive 10s after Shutdown", pid)
}

func unit3AssertStateFilesGone(t *testing.T, profile string) {
	t.Helper()
	for _, name := range []string{unit3DetachedFile, unit3RegistryFile} {
		if _, err := os.Stat(filepath.Join(profile, name)); !os.IsNotExist(err) {
			t.Fatalf("state file %s still exists after Shutdown (err=%v)", name, err)
		}
	}
}

// Cross-process continuity (PLAN §5 step 4, the §3.2 blocker): process A
// exits without stopping the browser; process B reattaches to the SAME
// live tab (in-memory window state proves it — a relaunched browser/page
// would read mem=""); a fresh instance's Shutdown then cleans everything.
func TestDetachedCrossProcessContinuity(t *testing.T) {
	_ = findChromedpExecutableForTest(t)
	_, url := startRodFixture(t)
	ctx := context.Background()
	profile := t.TempDir()
	// Safety net on failure paths; a no-op error when already shut down.
	t.Cleanup(func() { _ = browserdriver.NewRod(profile).Shutdown() })

	a := runUnit3Helper(t, "A", profile, url, 0)
	if a.TabID == 0 || a.PID == 0 || a.ControlURL == "" {
		t.Fatalf("helper A result incomplete: %+v", a)
	}
	if !unit3PidAlive(a.PID) {
		t.Fatalf("detached browser pid %d died with helper A; must survive process exit", a.PID)
	}
	for _, name := range []string{unit3DetachedFile, unit3RegistryFile} {
		if _, err := os.Stat(filepath.Join(profile, name)); err != nil {
			t.Fatalf("persisted file %s missing after A exit: %v", name, err)
		}
	}

	b := runUnit3Helper(t, "B", profile, url, a.TabID)
	if b.Mem != unit3FixtureMemVal {
		t.Fatalf("helper B mem = %q; want %q (same live tab, in-memory proof)", b.Mem, unit3FixtureMemVal)
	}
	if b.LS != unit3FixtureMemVal {
		t.Fatalf("helper B ls = %q; want %q", b.LS, unit3FixtureMemVal)
	}
	if b.PID != a.PID || b.ControlURL != a.ControlURL {
		t.Fatalf("helper B attached pid=%d url=%q; want A's pid=%d url=%q (no duplicate browser)", b.PID, b.ControlURL, a.PID, a.ControlURL)
	}

	// Explicit shutdown from a fresh instance that never Started: it must
	// work from the persisted files alone.
	if err := browserdriver.NewRod(profile).Shutdown(); err != nil {
		t.Fatal(err)
	}
	unit3WaitPidDead(t, a.PID)
	unit3AssertStateFilesGone(t, profile)
	_ = ctx
}

// Second attach while running (same process): AttachExisting must reuse
// the running browser — same control URL, same pid — and StopForeground /
// detached Stop must leave the browser alive; only Shutdown ends it.
func TestDetachedSecondAttachNoDuplicate(t *testing.T) {
	_ = findChromedpExecutableForTest(t)
	_, url := startRodFixture(t)
	ctx := context.Background()
	profile := t.TempDir()
	t.Cleanup(func() { _ = browserdriver.NewRod(profile).Shutdown() })

	a := browserdriver.NewRod(profile)
	if err := a.StartDetached(ctx, false); err != nil {
		t.Fatal(err)
	}
	tabA, _, err := a.Driver().Claim(ctx, url, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tabA.Eval(ctx, unit3FixtureSetJS); err != nil {
		t.Fatal(err)
	}
	url1, pid1 := a.ControlURL(), a.DetachedPID()
	if url1 == "" || pid1 == 0 || !unit3PidAlive(pid1) {
		t.Fatalf("detached A url=%q pid=%d alive=%v", url1, pid1, unit3PidAlive(pid1))
	}

	b := browserdriver.NewRod(profile)
	if err := b.AttachExisting(ctx); err != nil {
		t.Fatal(err)
	}
	if b.ControlURL() != url1 || b.DetachedPID() != pid1 {
		t.Fatalf("second attach pid=%d url=%q; want same pid=%d url=%q (duplicate launch?)", b.DetachedPID(), b.ControlURL(), pid1, url1)
	}
	att, err := b.Driver().Attach(ctx, tabA.ID())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := att.Eval(ctx, unit3FixtureReadJS)
	if err != nil {
		t.Fatal(err)
	}
	var read map[string]any
	if err := json.Unmarshal([]byte(raw), &read); err != nil {
		t.Fatalf("B read %q: %v", raw, err)
	}
	if read["mem"] != unit3FixtureMemVal {
		t.Fatalf("second attach mem = %v; want %q (same live tab)", read["mem"], unit3FixtureMemVal)
	}

	if err := b.StopForeground(); err != nil {
		t.Fatal(err)
	}
	if !unit3PidAlive(pid1) {
		t.Fatal("StopForeground killed the detached browser; must only drop this process's client")
	}
	// A's own Stop in detached mode is StopForeground by contract.
	if err := a.Stop(); err != nil {
		t.Fatal(err)
	}
	if !unit3PidAlive(pid1) {
		t.Fatal("detached Stop killed the browser; only explicit Shutdown may")
	}
	if err := a.Shutdown(); err != nil {
		t.Fatal(err)
	}
	unit3WaitPidDead(t, pid1)
	unit3AssertStateFilesGone(t, profile)
}
