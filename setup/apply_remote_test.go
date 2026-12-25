package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

type recordingRunner struct {
	fakeRunner
	calls []string
}

func (r *recordingRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	return r.fakeRunner.Run(ctx, name, args...)
}

func TestLegacyApplyLocalNeverEnablesFunnel(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses the Linux mock service backend")
	}
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("HANDCIUM_BOXES", "")
	if err := os.MkdirAll(os.Getenv("HOME"), 0700); err != nil {
		t.Fatal(err)
	}
	cwd := filepath.Join(base, "project")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	previous := verifySetup
	verifySetup = func(context.Context, int, string, string) []CheckStep {
		return []CheckStep{{Name: "synthetic local check", OK: true}}
	}
	t.Cleanup(func() { verifySetup = previous })
	runner := &recordingRunner{fakeRunner: fakeRunner{lookErr: map[string]error{"tailscale": errors.New("not installed")}}}
	handler := NewWizardHandler(context.Background(), runner, 9888, "", false)
	request := func(tunnelMode string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"cwd": cwd, "port": 9888, "tunnelMode": tunnelMode})
		req := httptest.NewRequest(http.MethodPost, "/api/apply", bytes.NewReader(body))
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		return resp
	}
	for _, mode := range []string{"", "local"} {
		resp := request(mode)
		if resp.Code != http.StatusOK {
			t.Fatalf("local apply %q = %d: %s", mode, resp.Code, resp.Body.String())
		}
		var result struct {
			OK        bool   `json:"ok"`
			PublicURL string `json:"publicURL"`
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil || !result.OK || result.PublicURL != "" {
			t.Fatalf("local apply result = %+v, %v", result, err)
		}
	}
	resp := request("unsupported-remote-mode")
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("unknown remote mode = %d", resp.Code)
	}
	for _, call := range runner.calls {
		if strings.HasPrefix(call, "tailscale funnel --bg") {
			t.Fatalf("local-only apply enabled a funnel: %q", call)
		}
	}
}

func TestLegacyApplyRefusesActiveRouteAndFailedVerification(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses the Linux mock service backend")
	}
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("HANDCIUM_BOXES", "")
	cwd := filepath.Join(base, "project")
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	runner := &recordingRunner{fakeRunner: fakeRunner{out: map[string]string{
		"tailscale status --json": `{"BackendState":"Running","Self":{"DNSName":"synthetic.ts.net"}}`,
		"tailscale funnel status": "https://synthetic.ts.net (Funnel on)\nproxy http://127.0.0.1:9888\n",
	}}}
	handler := NewWizardHandler(context.Background(), runner, 9888, "", false)
	body := []byte(`{"cwd":` + strconv.Quote(cwd) + `,"port":9888,"tunnelMode":"local"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/apply", bytes.NewReader(body))
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusConflict {
		t.Fatalf("active route status = %d, body = %q", resp.Code, resp.Body.String())
	}
	if _, err := os.Stat(DefaultTokenPath()); !os.IsNotExist(err) {
		t.Fatalf("local refusal created a token: %v", err)
	}
	for _, call := range runner.calls {
		if strings.HasPrefix(call, "tailscale funnel --bg") {
			t.Fatal("local apply invoked a mock funnel enable")
		}
	}
}

func TestLegacyApplyVerificationFailureIsNotSuccess(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses the Linux mock service backend")
	}
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("HANDCIUM_BOXES", "")
	cwd := filepath.Join(base, "project")
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	previous := verifySetup
	verifySetup = func(context.Context, int, string, string) []CheckStep {
		return []CheckStep{{Name: "synthetic required check", OK: false}}
	}
	t.Cleanup(func() { verifySetup = previous })
	runner := &recordingRunner{fakeRunner: fakeRunner{lookErr: map[string]error{"tailscale": errors.New("not installed")}}}
	handler := NewWizardHandler(context.Background(), runner, 9888, "", false)
	body := []byte(`{"cwd":` + strconv.Quote(cwd) + `,"port":9888,"tunnelMode":"local"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/apply", bytes.NewReader(body))
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusBadGateway || strings.Contains(resp.Body.String(), `"ok":true`) {
		t.Fatalf("failed verification reported success: %d, %s", resp.Code, resp.Body.String())
	}
	for _, call := range runner.calls {
		if strings.HasPrefix(call, "tailscale funnel --bg") {
			t.Fatal("failed local verification enabled a funnel")
		}
	}
}
