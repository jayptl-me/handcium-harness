package tabdriver

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/jayptl-me/handcium-harness/internal/lease"
)

// sentScopedCommand runs one scoped command through Post with a fake bridge
// and returns the raw JSON envelope sent on the wire.
func sentScopedCommand(t *testing.T) map[string]any {
	t.Helper()
	var envelope map[string]any
	oldSend := sendFunc
	sendFunc = func(path string, body []byte, timeout time.Duration) (map[string]any, error) {
		if path != lease.ScopedPath {
			t.Fatalf("path = %q want %q", path, lease.ScopedPath)
		}
		var payload struct {
			Cmd map[string]any `json:"cmd"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		envelope = payload.Cmd
		return map[string]any{
			"ok":             true,
			"scopedProtocol": lease.ScopedProtocol,
			"result":         map[string]any{},
		}, nil
	}
	t.Cleanup(func() { sendFunc = oldSend })

	if _, err := Call("ensure_window", map[string]any{"agent": "owner", "requireOwner": true}); err != nil {
		t.Fatalf("Call: %v", err)
	}
	return envelope
}

func innerCommand(t *testing.T, envelope map[string]any) map[string]any {
	t.Helper()
	if envelope["type"] != lease.ScopedProtocol {
		t.Fatalf("envelope type = %v want %q", envelope["type"], lease.ScopedProtocol)
	}
	if len(envelope) != 2 {
		t.Fatalf("envelope must have exactly type and command, got %v", envelope)
	}
	inner, ok := envelope["command"].(map[string]any)
	if !ok {
		t.Fatalf("envelope command = %T want map", envelope["command"])
	}
	return inner
}

func TestScopedCommandOmitsTargetFieldsWhenEnvUnset(t *testing.T) {
	t.Setenv("HANDCIUM_TARGET_WORKER", "")
	t.Setenv("HANDCIUM_TARGET_PROFILE", "")

	inner := innerCommand(t, sentScopedCommand(t))
	if _, found := inner["targetWorker"]; found {
		t.Fatalf("unset env must omit targetWorker, got %v", inner["targetWorker"])
	}
	if _, found := inner["targetProfile"]; found {
		t.Fatalf("unset env must omit targetProfile, got %v", inner["targetProfile"])
	}
}

func TestScopedCommandAttachesTargetProfile(t *testing.T) {
	t.Setenv("HANDCIUM_TARGET_WORKER", "")
	t.Setenv("HANDCIUM_TARGET_PROFILE", "Personal")

	inner := innerCommand(t, sentScopedCommand(t))
	if got := inner["targetProfile"]; got != "Personal" {
		t.Fatalf("targetProfile = %v want Personal", got)
	}
	if _, found := inner["targetWorker"]; found {
		t.Fatalf("unset targetWorker must stay omitted, got %v", inner["targetWorker"])
	}
}

func TestScopedCommandAttachesTargetWorker(t *testing.T) {
	t.Setenv("HANDCIUM_TARGET_WORKER", "abc123")
	t.Setenv("HANDCIUM_TARGET_PROFILE", "")

	inner := innerCommand(t, sentScopedCommand(t))
	if got := inner["targetWorker"]; got != "abc123" {
		t.Fatalf("targetWorker = %v want abc123", got)
	}
	if _, found := inner["targetProfile"]; found {
		t.Fatalf("unset targetProfile must stay omitted, got %v", inner["targetProfile"])
	}
}

func TestScopedCommandTrimsTargetFields(t *testing.T) {
	t.Setenv("HANDCIUM_TARGET_WORKER", "  abc123  ")
	t.Setenv("HANDCIUM_TARGET_PROFILE", " Personal ")

	inner := innerCommand(t, sentScopedCommand(t))
	if got := inner["targetWorker"]; got != "abc123" {
		t.Fatalf("targetWorker = %v want trimmed abc123", got)
	}
	if got := inner["targetProfile"]; got != "Personal" {
		t.Fatalf("targetProfile = %v want trimmed Personal", got)
	}
}
