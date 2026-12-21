package lease

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var hex12 = regexp.MustCompile(`^[0-9a-f]{12}$`)

func TestStamp(t *testing.T) {
	sent := map[string]any{"type": "claim", "url": "https://example.com/"}
	out := Stamp(sent, "abc123def456")
	if out["agent"] != "abc123def456" {
		t.Fatalf("stamp must add the agent: %v", out)
	}
	if out["type"] != "claim" {
		t.Fatalf("stamp must copy the command: %v", out)
	}
	if _, mutated := sent["agent"]; mutated {
		t.Fatalf("stamp must not mutate its input: %v", sent)
	}

	already := map[string]any{"type": "status", "agent": "someone-else"}
	if got := Stamp(already, "abc123def456")["agent"]; got != "abc123def456" {
		t.Fatalf("a pre-set agent must be overwritten with the process identity, got %v", got)
	}
	if already["agent"] != "someone-else" {
		t.Fatalf("that command is also not mutated: %v", already)
	}

	spoof := map[string]any{"agent": "other"}
	if got := Stamp(spoof, "self")["agent"]; got != "self" {
		t.Fatalf("stamp must overwrite spoofed agent, got %v", got)
	}
	if spoof["agent"] != "other" {
		t.Fatalf("spoof input map must not be mutated: %v", spoof)
	}
}

func TestAgentIDs(t *testing.T) {
	one, two := NewAgentID(), NewAgentID()
	if !hex12.MatchString(one) {
		t.Fatalf("an id is 12 hex characters, got %q", one)
	}
	if one == two {
		t.Fatalf("two ids must differ, both were %q", one)
	}
	if !hex12.MatchString(AgentID) {
		t.Fatalf("the process id must be 12 hex characters, got %q", AgentID)
	}
}

func TestExitPayload(t *testing.T) {
	outer, _ := Payload("abc123def456", ExitTimeoutSeconds)["cmd"].(map[string]any)
	if outer["type"] != ScopedProtocol || len(outer) != 2 {
		t.Fatal("exit release must remain inside the scoped envelope")
	}
	cmd, _ := outer["command"].(map[string]any)
	if cmd["type"] != "release" {
		t.Fatalf("the exit command is a release, got %v", cmd)
	}
	if cmd["agent"] != "abc123def456" {
		t.Fatalf("and it names this process, got %v", cmd)
	}
	if want := map[string]any{"type": "release", "agent": "abc123def456"}; !reflect.DeepEqual(cmd, want) {
		t.Fatalf("no other agent can be swept by it: got %v want %v", cmd, want)
	}
	if timeout := Payload("a", ExitTimeoutSeconds)["timeout"].(float64); timeout > 1.5 {
		t.Fatalf("the deadline is short, got %v", timeout)
	}
}

type recorder struct {
	mu   sync.Mutex
	seen []map[string]any
}

func (r *recorder) handler(mode string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		r.mu.Lock()
		r.seen = append(r.seen, map[string]any{
			"path": req.URL.Path, "token": req.Header.Get("x-bridge-token"), "body": body,
		})
		r.mu.Unlock()
		if mode == "hang" {
			time.Sleep(2 * time.Second) // past the 1.5 s client deadline
			return
		}
		if mode == "refuse" {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"ok": false, "error": "no lease"}`))
			return
		}
		if mode == "legacy" {
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		if mode == "redirect" {
			http.Redirect(w, req, "/request", http.StatusTemporaryRedirect)
			return
		}
		failed := []int{}
		if mode == "partial" {
			failed = []int{9}
		}
		leaseID := 1
		if mode == "no-lease" {
			leaseID = 0
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "test", "lease": leaseID, "ok": mode != "worker-error", "scopedProtocol": ScopedProtocol,
			"result": map[string]any{
				"closed": []int{}, "detached": []int{}, "failedToClose": failed, "failedToDetach": []int{},
			},
		})
	}
}

func TestSendExitToLiveBridge(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(rec.handler("ok"))
	defer srv.Close()

	sent, why := SendExit(srv.URL, "test-token", "abc123def456")
	if !sent || why != "released" {
		t.Fatalf("a live bridge is told: sent=%v why=%q", sent, why)
	}
	if len(rec.seen) != 1 {
		t.Fatalf("one release, not a retry storm: %d requests", len(rec.seen))
	}
	hit := rec.seen[0]
	if hit["path"] != ScopedPath || strings.HasPrefix(ScopedPath, "/request") {
		t.Fatalf("the request path is the bridge's own: %v", hit["path"])
	}
	if hit["token"] != "test-token" {
		t.Fatalf("the token travels with it: %v", hit["token"])
	}
	body := hit["body"].(map[string]any)
	outer := body["cmd"].(map[string]any)
	cmd := outer["command"].(map[string]any)
	if cmd["agent"] != "abc123def456" {
		t.Fatalf("the body is the command that was built: %v", cmd)
	}
}

func TestExitNoDowngradeOrFalseReceipt(t *testing.T) {
	for _, mode := range []string{"legacy", "partial", "worker-error", "no-lease", "redirect"} {
		rec := &recorder{}
		srv := httptest.NewServer(rec.handler(mode))
		sent, _ := SendExit(srv.URL, "test-token", "abc123def456")
		srv.Close()
		if sent || len(rec.seen) != 1 || rec.seen[0]["path"] != ScopedPath {
			t.Fatalf("exit accepted %s or retried it", mode)
		}
	}
	rec := &recorder{}
	srv := httptest.NewServer(rec.handler("ok"))
	defer srv.Close()
	for _, owner := range []string{"", " ", "recovered", " recovered "} {
		if sent, _ := SendExit(srv.URL, "test-token", owner); sent || len(rec.seen) != 0 {
			t.Fatal("invalid release owner sent to bridge")
		}
	}
}

func TestScopedURLAcceptsOnlyLoopbackOrigins(t *testing.T) {
	for _, base := range []string{"http://127.0.0.1:9777", "http://localhost", "http://[::1]:9777"} {
		if got, err := ScopedURL(base + "/"); err != nil || got != base+ScopedPath {
			t.Fatalf("valid scoped URL: %q, %v", got, err)
		}
	}
	for _, base := range []string{
		"https://localhost", "http://localhost/request?", "http://localhost/?x", "http://localhost/#x",
		"http://localhost/%2F", "http://localhost.evil", "http://user@localhost", "http://localhost@not-local",
	} {
		if _, err := ScopedURL(base); err == nil {
			t.Fatalf("accepted invalid scoped origin %q", base)
		}
	}
}

func TestSendExitRefusalIsReported(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(rec.handler("refuse"))
	defer srv.Close()

	sent, why := SendExit(srv.URL, "test-token", "abc123def456")
	if sent || why != "refused (HTTP 409)" {
		t.Fatalf("a refusal is reported, never raised: sent=%v why=%q", sent, why)
	}
}

func TestSendExitHungBridgeCannotHangExit(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(rec.handler("hang"))
	defer srv.Close()

	started := time.Now()
	sent, why := SendExit(srv.URL, "test-token", "abc123def456")
	took := time.Since(started)
	if sent {
		t.Fatal("a hung bridge is not reported as released")
	}
	if !strings.HasPrefix(why, "unreachable") {
		t.Fatalf("the reason says the bridge, not us: %q", why)
	}
	if took > 2500*time.Millisecond {
		t.Fatalf("inside the 1.5 s deadline plus margin, took %v", took)
	}
}

func TestSendExitDeadBridge(t *testing.T) {
	sent, why := Send("http://127.0.0.1:9", "test-token", "abc123def456", 0.3)
	if sent || !strings.HasPrefix(why, "unreachable") {
		t.Fatalf("a dead bridge does not raise: sent=%v why=%q", sent, why)
	}
}

func TestSendExitRefusesRemoteBridge(t *testing.T) {
	sent, why := SendExit("http://10.0.0.5:9777", "test-token", "abc123def456")
	if sent || !strings.Contains(why, "10.0.0.5") {
		t.Fatalf("a remote bridge is refused and named: sent=%v why=%q", sent, why)
	}
}

func TestArmRegistersOnce(t *testing.T) {
	armMu.Lock()
	armed = false
	exitFn = nil
	armMu.Unlock()

	var registered []func()
	register := func(fn func()) { registered = append(registered, fn) }
	calls := 0
	first := Arm(func() { calls++ }, register)
	second := Arm(func() {}, register)
	if !first || second {
		t.Fatalf("the first arm registers, the second does not: %v %v", first, second)
	}
	if len(registered) != 1 {
		t.Fatalf("exactly one handler is on the way out: %d", len(registered))
	}
	registered[0]()
	RunExit()
	if calls != 1 {
		t.Fatalf("repeated shutdown dispatched %d releases", calls)
	}
}

func TestExitPayloadDefaultTimeout(t *testing.T) {
	got := ExitPayload("abc123def456")
	want := map[string]any{
		"cmd":     ScopedCommand(map[string]any{"type": "release", "agent": "abc123def456"}),
		"timeout": ExitTimeoutSeconds,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ExitPayload() = %#v, want %#v", got, want)
	}
}

func TestArmRejectsNilWithoutLockout(t *testing.T) {
	ResetForTest()
	t.Cleanup(ResetForTest)

	registered := 0
	if Arm(nil, func(func()) { registered++ }) {
		t.Fatal("Arm(nil, register) returned true, want false")
	}
	if ArmExit(nil) {
		t.Fatal("ArmExit(nil) returned true, want false")
	}
	if registered != 0 {
		t.Fatalf("register was called %d times for nil fn, want 0", registered)
	}
	if Armed() {
		t.Fatal("Armed() = true after nil Arm/ArmExit, want false")
	}

	var calls atomic.Int32
	if !ArmExit(func() { calls.Add(1) }) {
		t.Fatal("ArmExit(valid) returned false after nil rejection, want true")
	}
	if !Armed() {
		t.Fatal("Armed() = false after valid ArmExit, want true")
	}
	RunExit()
	if got := calls.Load(); got != 1 {
		t.Fatalf("exit callback ran %d times, want 1", got)
	}
}

func TestArmReentrantRegisterDoesNotDeadlock(t *testing.T) {
	ResetForTest()
	t.Cleanup(ResetForTest)

	var calls atomic.Int32
	done := make(chan struct{})
	var (
		sawArmed     bool
		nestedArmRes bool
		armRes       bool
	)
	go func() {
		defer close(done)
		armRes = Arm(func() { calls.Add(1) }, func(func()) {
			sawArmed = Armed()
			nestedArmRes = Arm(func() {}, nil)
			RunExit()
		})
	}()

	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Arm deadlocked when register called back into Armed/Arm/RunExit")
	}

	if !armRes {
		t.Fatal("outer Arm returned false, want true")
	}
	if !sawArmed {
		t.Fatal("Armed() inside register returned false, want true")
	}
	if nestedArmRes {
		t.Fatal("nested Arm inside register returned true, want false")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("RunExit inside register ran callback %d times, want 1", got)
	}
}

func TestRunExitRunsOnceSequentiallyAndConcurrently(t *testing.T) {
	t.Run("sequential", func(t *testing.T) {
		ResetForTest()
		t.Cleanup(ResetForTest)

		var calls atomic.Int32
		if !ArmExit(func() { calls.Add(1) }) {
			t.Fatal("ArmExit returned false")
		}
		RunExit()
		RunExit()
		if got := calls.Load(); got != 1 {
			t.Fatalf("sequential RunExit ran callback %d times, want 1", got)
		}
	})

	t.Run("concurrent", func(t *testing.T) {
		ResetForTest()
		t.Cleanup(ResetForTest)

		var calls atomic.Int32
		if !ArmExit(func() { calls.Add(1) }) {
			t.Fatal("ArmExit returned false")
		}
		const workers = 32
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func() {
				defer wg.Done()
				<-start
				RunExit()
			}()
		}
		close(start)
		wg.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("concurrent RunExit ran callback %d times, want 1", got)
		}
	})
}

func TestRunExitUnarmedAndPanicRecovery(t *testing.T) {
	ResetForTest()
	t.Cleanup(ResetForTest)

	// Unarmed RunExit is a safe no-op.
	RunExit()

	var calls atomic.Int32
	if !ArmExit(func() {
		calls.Add(1)
		panic("boom")
	}) {
		t.Fatal("ArmExit returned false")
	}

	// Panic must not escape RunExit, and repeated calls must not re-run it.
	RunExit()
	RunExit()
	if got := calls.Load(); got != 1 {
		t.Fatalf("panicking callback ran %d times, want 1", got)
	}
}
