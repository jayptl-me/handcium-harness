package setup

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestTokenRejectsWritableParentBeforeReuse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix directory permission fixture")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "token")
	original := []byte(strings.Repeat("s", 64))
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if created, err := EnsureTokenFile(path, false); err != nil || created {
		t.Fatalf("safe read-only-to-others parent was rejected: %v, created=%v", err, created)
	}
	if err := os.Chmod(dir, 0770); err != nil {
		t.Fatal(err)
	}
	for _, rotate := range []bool{false, true} {
		if _, err := EnsureTokenFile(path, rotate); err == nil {
			t.Fatal("shared-writable token parent was accepted")
		}
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, original) {
		t.Fatal("shared-writable parent caused token replacement")
	}
	newPath := filepath.Join(dir, "new-token")
	if _, err := EnsureTokenFile(newPath, false); err == nil {
		t.Fatal("token creation was allowed in a shared-writable parent")
	}
	if _, err := os.Lstat(newPath); !os.IsNotExist(err) {
		t.Fatal("token was created despite the unsafe parent")
	}
}
