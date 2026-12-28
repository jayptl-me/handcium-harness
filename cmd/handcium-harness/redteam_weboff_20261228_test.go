package main

// Red-team proof for the web door's "off" switch, 28 Dec 2026 (finding T9a,
// commit 31769fd; jobs K343/K44): turning the web door off must cancel the
// OAuth logins it handed out, so an approved client cannot walk back in
// without the passphrase. The OAuth store here is a made-up file with a
// made-up token; no real login is touched.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jayptl-me/handcium-harness/hands"
)

func TestRedTeamWebOffCancelsStoredLogins(t *testing.T) {
	f := newWebFixture(t)
	f.writeAllPlists()

	store := filepath.Join(t.TempDir(), "oauth.json")
	t.Setenv("HANDCIUM_OAUTH_STORE", store)

	access, refresh := "FAKE-ACCESS-TOKEN-XYZ", "FAKE-REFRESH-TOKEN-XYZ"
	asum := sha256.Sum256([]byte(access))
	rsum := sha256.Sum256([]byte(refresh))
	now := time.Now()
	state := map[string]any{
		"version": 1,
		"clients": []map[string]any{{
			"id":            "client-rt1",
			"name":          "Probe",
			"redirect_uris": []string{"https://chatgpt.com/connector_platform_oauth_redirect"},
			"created_at":    now.Add(-time.Hour),
		}},
		"logins": []map[string]any{{
			"id":                 "login-rt1",
			"client_id":          "client-rt1",
			"client_name":        "Probe",
			"created_at":         now.Add(-time.Hour),
			"last_used_at":       now,
			"access_token_hash":  hex.EncodeToString(asum[:]),
			"access_expires_at":  now.Add(time.Hour),
			"refresh_token_hash": hex.EncodeToString(rsum[:]),
			"refresh_expires_at": now.Add(24 * time.Hour),
		}},
	}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	before, err := hands.ListLogins()
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 1 {
		t.Fatalf("seed failed: %d logins, want 1", len(before))
	}

	code, out, errOut := f.run("web", "off")
	if code != 0 {
		t.Fatalf("web off = %d stdout=%q stderr=%q", code, out, errOut)
	}
	if !strings.Contains(out, "cancelled 1 stored login") {
		t.Fatalf("web off must say it cancelled the login, got stdout=%q", out)
	}
	after, err := hands.ListLogins()
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 0 {
		t.Fatalf("T9a: the login survived web off: %v", after)
	}
	// The store file itself ends with no logins, so a restarted door cannot
	// honour the old token either.
	raw2, err := os.ReadFile(store)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw2), "login-rt1") {
		t.Fatalf("T9a: the store file still holds the login: %s", raw2)
	}
}
