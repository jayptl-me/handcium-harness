package setup

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestTokenRefusesUnsafeTargetsAndIgnoresPlantedTempSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix symlink and permission fixture")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(dir, "outside")
	original := []byte("opaque outside sentinel; never replace")
	if err := os.WriteFile(outside, original, 0600); err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(dir, "token")
	if err := os.Symlink(outside, token); err != nil {
		t.Fatal(err)
	}
	for _, rotate := range []bool{false, true} {
		if _, err := EnsureTokenFile(token, rotate); err == nil {
			t.Fatal("token symlink was accepted")
		}
	}
	if got, _ := os.ReadFile(outside); !bytes.Equal(got, original) {
		t.Fatal("token symlink allowed an external file overwrite")
	}
	if err := os.Remove(token); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, token+".tmp"); err != nil {
		t.Fatal(err)
	}
	created, err := EnsureTokenFile(token, false)
	if err != nil || !created {
		t.Fatalf("safe token create: %v, created=%v", err, created)
	}
	if got, _ := os.ReadFile(outside); !bytes.Equal(got, original) {
		t.Fatal("conventional token.tmp symlink was followed")
	}
	if created, err := EnsureTokenFile(token, false); err != nil || created {
		t.Fatalf("private token rerun: %v, created=%v", err, created)
	}
	if err := os.Chmod(token, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureTokenFile(token, false); err == nil {
		t.Fatal("shared-readable token was accepted as private")
	}
	if info, err := os.Lstat(token + ".tmp"); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("unexpected mutation of planted temporary symlink: %v", err)
	}
}

func TestLocalOnlyRequiresVerifiedRouteStatus(t *testing.T) {
	if err := requireLocalOnly(TailscaleState{Running: true}, 9888); err == nil {
		t.Fatal("unreadable Funnel status was treated as local-only")
	}
	if err := requireLocalOnly(TailscaleState{Running: true, FunnelStatusKnown: true}, 9888); err != nil {
		t.Fatalf("verified empty route: %v", err)
	}
	if err := requireLocalOnly(TailscaleState{Running: true, FunnelStatusKnown: true, FunnelActive: true}, 9888); err == nil {
		t.Fatal("active Handcium route was accepted as local-only")
	}
	for _, test := range []struct {
		status        string
		active, known bool
	}{
		{status: "connection failed", active: false, known: false},
		{status: "Available on your tailnet (Funnel off):\nhttps://example.ts.net", active: false, known: true},
		{status: "https://example.ts.net (Funnel on)\nproxy http://127.0.0.1:9888", active: true, known: true},
		{status: "https://example.ts.net (Funnel on)\nproxy http://127.0.0.1:98880", active: false, known: true},
	} {
		active, known := handciumFunnelRoute(test.status, 9888)
		if active != test.active || known != test.known {
			t.Errorf("route status %q = %v, %v; want %v, %v", strings.Split(test.status, "\n")[0], active, known, test.active, test.known)
		}
	}
}
