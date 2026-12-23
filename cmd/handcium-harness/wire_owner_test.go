package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/jayptl-me/handcium-harness/internal/lease"
	"github.com/jayptl-me/handcium-harness/tabdriver"
)

func TestDriverStampsOwnerAndRequiresVerifiedAttach(t *testing.T) {
	old := tabdriver.TokenPath
	t.Cleanup(func() { tabdriver.TokenPath = old })
	tabdriver.TokenPath = filepath.Join(t.TempDir(), "fixture")
	if err := os.WriteFile(tabdriver.TokenPath, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var calls []string
	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Cmd map[string]any }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, "bad fixture", http.StatusBadRequest)
			return
		}
		if r.URL.Path != "/scoped-v1/request" || r.Header.Get("x-bridge-token") != "fixture" ||
			len(req.Cmd) != 2 || req.Cmd["type"] != "handcium.scoped.v1" {
			t.Error("expected authenticated scoped route and exact outer envelope")
			http.Error(w, "bad envelope", http.StatusBadRequest)
			return
		}
		req.Cmd, _ = req.Cmd["command"].(map[string]any)
		kind, _ := req.Cmd["type"].(string)
		if req.Cmd["agent"] != "fixture-owner" {
			t.Errorf("%s has the wrong owner", kind)
		}
		if req.Cmd["tabId"] != nil && req.Cmd["requireOwner"] != true {
			t.Errorf("%s omitted the ownership check", kind)
		}
		mu.Lock()
		calls = append(calls, kind)
		mu.Unlock()
		result := map[string]any{"tabId": 7, "windowId": 9, "closed": 7}
		if kind == "claim" {
			if req.Cmd["windowId"] != float64(9) {
				t.Error("claim escaped managed window")
			}
			result["ours"], result["ownerVerified"] = true, true
		}
		if kind == "attach" {
			if req.Cmd["tabId"] == float64(8) {
				result["tabId"] = 8 // right tab, no ownership proof
			} else {
				result["ownerVerified"] = true
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "scopedProtocol": lease.ScopedProtocol, "result": result})
	}))
	defer bridge.Close()
	t.Setenv("DIA_BRIDGE", bridge.URL)
	ctx := context.Background()
	d := driverWrap{owner: "fixture-owner"}
	if _, err := d.EnsureWindow(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.Claim(ctx, "about:blank", false, 0); err == nil {
		t.Fatal("allowed claim without a managed window")
	}
	claimed, _, err := d.Claim(ctx, "about:blank", false, 9)
	if err != nil {
		t.Fatal(err)
	}
	claimed.Close()
	if _, err := d.Attach(ctx, 8); err == nil {
		t.Fatal("unverified attach succeeded")
	}
	if _, err := d.Attach(ctx, 9); err == nil {
		t.Fatal("verified response for the wrong tab succeeded")
	}
	tab, err := d.Attach(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tab.Eval(ctx, "1"); err != nil {
		t.Fatal(err)
	}
	if err := d.ActivateTab(ctx, tab.ID()); err != nil {
		t.Fatal(err)
	}
	if err := d.ActivateTab(ctx, 9); err == nil {
		t.Fatal("activation accepted a receipt for another tab")
	}
	if err := d.CloseTab(ctx, tab.ID()); err != nil {
		t.Fatal(err)
	}
	if err := (driverWrap{}).CloseTab(ctx, 7); err == nil {
		t.Fatal("unknown owner permitted to close")
	}
	_ = d.TidyWindows(ctx)
	want := []string{"ensure_window", "claim", "close_tab", "attach", "attach", "attach", "eval", "activate_tab", "activate_tab", "close_tab"}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("commands: %v, want %v", calls, want)
	}
}

func TestDriverRejectsUnmarkedResultsWithoutLegacyFallback(t *testing.T) {
	old := tabdriver.TokenPath
	t.Cleanup(func() { tabdriver.TokenPath = old })
	tabdriver.TokenPath = filepath.Join(t.TempDir(), "fixture")
	if err := os.WriteFile(tabdriver.TokenPath, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{`null`, `false`, `"handcium.scoped.v0"`} {
		bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != lease.ScopedPath {
				t.Error("downgraded a browser command to a legacy path")
			}
			_, _ = w.Write([]byte(`{"ok":true,"scopedProtocol":` + marker + `,"result":{"windowId":9,"tabId":7,"closed":7,"ownerVerified":true,"ours":true}}`))
		}))
		t.Setenv("DIA_BRIDGE", bridge.URL)
		ctx := context.Background()
		d := driverWrap{owner: "fixture-owner"}
		_, winErr := d.EnsureWindow(ctx)
		_, _, claimErr := d.Claim(ctx, "about:blank", false, 9)
		_, attachErr := d.Attach(ctx, 7)
		activeErr := d.ActivateTab(ctx, 7)
		closeErr := d.CloseTab(ctx, 7)
		bridge.Close()
		if winErr == nil || claimErr == nil || attachErr == nil || activeErr == nil || closeErr == nil {
			t.Fatal("accepted the wrong scoped protocol on a command receipt")
		}
	}
}
