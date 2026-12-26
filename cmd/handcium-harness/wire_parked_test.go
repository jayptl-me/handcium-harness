package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jayptl-me/handcium-harness/internal/lease"
	"github.com/jayptl-me/handcium-harness/tabdriver"
)

// A second message, minutes after the first, meets a tab the browser parked.
// It must be reloaded once and used; any other refusal must not reload it.
func TestAttachWakesAParkedTabOnce(t *testing.T) {
	old := tabdriver.TokenPath
	t.Cleanup(func() { tabdriver.TokenPath = old })
	tabdriver.TokenPath = filepath.Join(t.TempDir(), "fixture")
	if err := os.WriteFile(tabdriver.TokenPath, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, refusal string
		stays         bool // the reload does not help
		want          string
		ok            bool
	}{
		{"frozen", "tab 7 is frozen by the browser while it sits in the background", false, "attach tab_go attach", true},
		{"discarded", "tab 7 was discarded by the browser to save memory", false, "attach tab_go attach", true},
		{"frozen for good", "tab 7 is frozen by the browser", true, "attach tab_go attach", false},
		{"somebody else's tab", "command requires a tab owned by this session", false, "attach", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Cmd struct{ Command map[string]any }
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				kind, _ := req.Cmd.Command["type"].(string)
				calls = append(calls, kind)
				if req.Cmd.Command["requireOwner"] != true {
					t.Errorf("%s omitted the ownership check", kind)
				}
				answer := map[string]any{"ok": true, "scopedProtocol": lease.ScopedProtocol, "result": map[string]any{"tabId": 7, "ownerVerified": true}}
				if kind == "attach" && (len(calls) == 1 || tc.stays) {
					answer = map[string]any{"ok": false, "scopedProtocol": lease.ScopedProtocol, "error": tc.refusal}
				}
				_ = json.NewEncoder(w).Encode(answer)
			}))
			defer bridge.Close()
			t.Setenv("HANDCIUM_BRIDGE", bridge.URL)
			tab, err := driverWrap{owner: "fixture-owner"}.Attach(context.Background(), 7)
			if got := strings.Join(calls, " "); got != tc.want {
				t.Fatalf("calls = %q, want %q (err %v)", got, tc.want, err)
			}
			if (err == nil && tab != nil) != tc.ok {
				t.Fatalf("tab=%v err=%v, want ok=%v", tab, err, tc.ok)
			}
		})
	}
}

// The first turn after a quiet hour starts the bridge and must wait for it.
func TestAwaitBridgeWaitsForAFreshBridgeAndGivesUp(t *testing.T) {
	asked := 0
	if !awaitBridge(5*time.Second, func() bool { asked++; return asked == 3 }) || asked != 3 {
		t.Fatalf("asked %d times, want to stop at the third, ready one", asked)
	}
	start := time.Now()
	if awaitBridge(300*time.Millisecond, func() bool { return false }) || time.Since(start) > 3*time.Second {
		t.Fatal("a bridge that never answers must end the wait")
	}
}
