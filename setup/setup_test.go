package setup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeRunner struct {
	lookErr map[string]error
	out     map[string]string
	errOut  map[string]string
	err     map[string]error
}

func (f *fakeRunner) LookPath(name string) (string, error) {
	if e, ok := f.lookErr[name]; ok {
		return "", e
	}
	return "/usr/bin/" + name, nil
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) (string, string, error) {
	key := name + " " + strings.Join(args, " ")
	return f.out[key], f.errOut[key], f.err[key]
}

func TestValidateCWDEdgeCases(t *testing.T) {
	if _, err := ValidateCWD(""); err == nil {
		t.Fatal("expected error for empty cwd")
	}
	if _, err := ValidateCWD("/"); err == nil {
		t.Fatal("expected error for root /")
	}
	home, err := os.UserHomeDir()
	if err == nil && home != "" {
		if _, err := ValidateCWD(home); err == nil {
			t.Fatal("expected error for bare home folder")
		}
	}
	tmp := t.TempDir()
	got, err := ValidateCWD(tmp)
	if err != nil || got != filepath.Clean(tmp) {
		t.Fatalf("ValidateCWD(%q) = %q, %v", tmp, got, err)
	}
}

func TestEnsureTokenFileCreateReuseRotate(t *testing.T) {
	p := filepath.Join(t.TempDir(), "nested", "handcium-http-token")
	created, err := EnsureTokenFile(p, false)
	if err != nil || !created {
		t.Fatalf("first create = %v, %v", created, err)
	}
	b1, err := os.ReadFile(p)
	if err != nil || len(strings.TrimSpace(string(b1))) < 64 {
		t.Fatalf("unexpected token length %d err=%v", len(b1), err)
	}
	info, _ := os.Stat(p)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("perm = %o, want 0600", info.Mode().Perm())
	}

	created2, err := EnsureTokenFile(p, false)
	if err != nil || created2 {
		t.Fatalf("reuse should not recreate: %v, %v", created2, err)
	}

	created3, err := EnsureTokenFile(p, true)
	if err != nil || !created3 {
		t.Fatalf("rotate should recreate: %v, %v", created3, err)
	}
	b2, _ := os.ReadFile(p)
	if string(b1) == string(b2) {
		t.Fatal("rotate did not change token")
	}
}

func TestProbeTailscaleEdgeCases(t *testing.T) {
	// Not installed
	r1 := &fakeRunner{lookErr: map[string]error{"tailscale": errors.New("missing")}}
	st1 := ProbeTailscale(context.Background(), r1, 9888)
	if st1.Installed || st1.ActionURL == "" {
		t.Fatalf("expected missing tailscale state: %+v", st1)
	}

	// Needs login
	r2 := &fakeRunner{out: map[string]string{
		"tailscale status --json": `{"BackendState":"NeedsLogin","Self":{"DNSName":""}}`,
	}}
	st2 := ProbeTailscale(context.Background(), r2, 9888)
	if !st2.Installed || !st2.NeedsLogin || st2.Running {
		t.Fatalf("expected NeedsLogin state: %+v", st2)
	}

	// Running with version mismatch warning + Funnel on
	r3 := &fakeRunner{
		out: map[string]string{
			"tailscale status --json": `{"BackendState":"Running","Self":{"DNSName":"mac.tailnet.ts.net."}}`,
			"tailscale funnel status": "https://mac.tailnet.ts.net (Funnel on)\n|-- / proxy http://127.0.0.1:9888\n",
		},
		errOut: map[string]string{
			"tailscale status --json": `Warning: client version "1.0" != tailscaled server version "1.1"`,
		},
	}
	st3 := ProbeTailscale(context.Background(), r3, 9888)
	if !st3.Running || !st3.VersionWarning || !st3.FunnelActive || st3.FunnelURL != "https://mac.tailnet.ts.net" {
		t.Fatalf("unexpected running state: %+v", st3)
	}
}

func TestEnableTailscaleFunnelACLError(t *testing.T) {
	r := &fakeRunner{
		errOut: map[string]string{
			"tailscale funnel --bg 9888": "Funnel not enabled on your tailnet",
		},
		err: map[string]error{
			"tailscale funnel --bg 9888": errors.New("exit 1"),
		},
	}
	_, actionURL, err := EnableTailscaleFunnel(context.Background(), r, 9888)
	if err == nil || !strings.Contains(actionURL, "admin/acls") {
		t.Fatalf("expected ACL action URL, got url=%q err=%v", actionURL, err)
	}
}

func TestRenderServiceTemplates(t *testing.T) {
	cfg := Config{
		SessionID:  "hands-http",
		CWD:        "/tmp/my project",
		Port:       9888,
		Boxes:      "mini-arm,compute-mini",
		PublicURL:  "https://mac.tailnet.ts.net",
		TokenPath:  "/tmp/tok",
		BinaryPath: "/tmp/bin/handcium-harness",
	}
	plist := RenderLaunchAgent(cfg)
	if !strings.Contains(plist, ServiceLabel) || !strings.Contains(plist, "--public-url") || !strings.Contains(plist, "mini-arm,compute-mini") {
		t.Fatalf("unexpected plist:\n%s", plist)
	}
	unit := RenderSystemdUnit(cfg)
	if !strings.Contains(unit, `"/tmp/my project"`) || !strings.Contains(unit, "Environment=HANDCIUM_BOXES=mini-arm,compute-mini") {
		t.Fatalf("unexpected unit:\n%s", unit)
	}
}

func TestNormalizeBoxesAndParseLaunchAgent(t *testing.T) {
	if got := NormalizeBoxes("mini-arm, compute-mini , , flap-desk"); got != "mini-arm,compute-mini,flap-desk" {
		t.Fatalf("NormalizeBoxes = %q", got)
	}
	cfg := Config{
		SessionID:  "hands-http",
		CWD:        "/tmp/handcium",
		Port:       9890,
		Boxes:      "mini-arm, compute-mini, flap-desk",
		PublicURL:  "https://mac.tailnet.ts.net",
		TokenPath:  "/tmp/tok",
		BinaryPath: "/tmp/bin/handcium-harness",
	}
	plist := RenderLaunchAgent(cfg)
	if strings.Contains(plist, "mini-arm, compute-mini") {
		t.Fatalf("plist should normalize spaces in HANDCIUM_BOXES:\n%s", plist)
	}
	parsed := ParseLaunchAgentConfig(plist)
	if parsed.CWD != "/tmp/handcium" || parsed.Port != 9890 || parsed.Boxes != "mini-arm,compute-mini,flap-desk" || parsed.PublicURL != "https://mac.tailnet.ts.net" {
		t.Fatalf("ParseLaunchAgentConfig mismatch: %+v", parsed)
	}
}

type flakyBootstrapRunner struct {
	attempts int
}

func (f *flakyBootstrapRunner) LookPath(name string) (string, error) { return "/usr/bin/" + name, nil }
func (f *flakyBootstrapRunner) Run(_ context.Context, _ string, args ...string) (string, string, error) {
	if len(args) > 0 && args[0] == "bootstrap" {
		f.attempts++
		if f.attempts < 3 {
			return "", "Bootstrap failed: 5: Input/output error", errors.New("exit 5")
		}
	}
	return "", "", nil
}

func TestBootstrapDarwinRetriesOnIOError5(t *testing.T) {
	r := &flakyBootstrapRunner{}
	if err := bootstrapDarwinWithRetry(context.Background(), r, "501", "/tmp/test.plist"); err != nil {
		t.Fatalf("expected retry success, got %v", err)
	}
	if r.attempts != 3 {
		t.Fatalf("attempts = %d, want 3", r.attempts)
	}
}
