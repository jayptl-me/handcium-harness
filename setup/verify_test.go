package setup

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jayptl-me/handcium-harness/hands"
)

func startDoorForVerify(t *testing.T, secret string) (*httptest.Server, int) {
	t.Helper()
	h, err := hands.NewHTTPHandler(hands.ServerConfig{
		SessionID: "setup-verify-test",
		CWD:       t.TempDir(),
	}, hands.HTTPConfig{
		Addr:      "127.0.0.1:0",
		Token:     secret,
		PublicURL: "https://mac.tailnet.ts.net",
		StorePath: filepath.Join(t.TempDir(), "oauth.json"),
	})
	if err != nil {
		t.Fatalf("NewHTTPHandler: %v", err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("server port: %v", err)
	}
	return ts, port
}

func writeTokenFile(t *testing.T, value string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "handcium-http-token")
	if err := os.WriteFile(p, []byte(value+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func lastStep(steps []CheckStep) CheckStep {
	if len(steps) == 0 {
		return CheckStep{}
	}
	return steps[len(steps)-1]
}

func TestVerifyMCPHandshakeWithCorrectPassphrase(t *testing.T) {
	secret := "setup-verify-owner-passphrase-0123456789"
	ts, port := startDoorForVerify(t, secret)
	tokPath := writeTokenFile(t, secret)

	steps := Verify(context.Background(), port, ts.URL, tokPath)
	step := lastStep(steps)
	if step.Name != "MCP handshake" {
		t.Fatalf("last step = %+v, want MCP handshake", step)
	}
	if !step.OK || step.Status != http.StatusOK {
		t.Fatalf("MCP handshake failed: %+v (all steps: %+v)", step, steps)
	}
}

func TestVerifyMCPHandshakeWrongPassphraseNamesStage(t *testing.T) {
	secret := "setup-verify-owner-passphrase-0123456789"
	wrong := "definitely-not-the-owner-passphrase-xyz"
	ts, port := startDoorForVerify(t, secret)
	tokPath := writeTokenFile(t, wrong)

	steps := Verify(context.Background(), port, ts.URL, tokPath)
	step := lastStep(steps)
	if step.Name != "MCP handshake" || step.OK {
		t.Fatalf("last step = %+v, want failed MCP handshake", step)
	}
	if step.Status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", step.Status)
	}
	if !strings.Contains(step.Detail, "OAuth approve") || !strings.Contains(step.Detail, "401") {
		t.Fatalf("detail = %q, want stage OAuth approve and status 401", step.Detail)
	}
	if strings.Contains(step.Detail, wrong) || strings.Contains(step.Detail, secret) {
		t.Fatalf("detail leaked a passphrase: %q", step.Detail)
	}
}

func TestVerifyLocalOnlySkipsOAuth(t *testing.T) {
	secret := "setup-verify-owner-passphrase-0123456789"
	_, port := startDoorForVerify(t, secret)
	tokPath := writeTokenFile(t, secret)

	steps := Verify(context.Background(), port, "", tokPath)
	if len(steps) != 1 {
		t.Fatalf("local-only steps = %+v, want only Local server", steps)
	}
	if steps[0].Name != "Local server" || !steps[0].OK || steps[0].Status != http.StatusOK {
		t.Fatalf("local-only step = %+v, want passing Local server", steps[0])
	}
}
