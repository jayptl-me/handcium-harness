package hands

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProtectedPathsUnderAnotherName(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "conf", "token")
	if err := os.MkdirAll(filepath.Dir(secret), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "other-name")
	if err := os.Link(secret, link); err != nil {
		t.Skip(err)
	}
	t.Setenv("HANDCIUM_PROTECTED_PATHS", secret)
	if !IsProtectedPath(link) {
		t.Fatal("the same file under another name must be protected")
	}
	if IsProtectedPath(filepath.Join(dir, "conf", "else")) {
		t.Fatal("a neighbour must stay open")
	}
	prof := SandboxProfile()
	for _, want := range []string{`(literal "` + canonicalPath(filepath.Dir(secret)) + `")`, "/bin/launchctl", "deny file-write-unlink"} {
		if !strings.Contains(prof, want) {
			t.Fatalf("profile lacks %s:\n%s", want, prof)
		}
	}
}

func TestFileToolsCannotChangeLoginProgramsOrThemselves(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HANDCIUM_ROOTS", "/")
	ctx := WithContext(context.Background(), home, "s")
	exe, _ := os.Executable()
	for _, p := range []string{filepath.Join(home, "Library", "LaunchAgents", "a.plist"), exe} {
		if _, err := WriteFile(ctx, p, "x"); err == nil {
			t.Fatalf("write to %s must be refused", p)
		}
	}
	if _, err := WriteFile(ctx, filepath.Join(home, "ok.txt"), "x"); err != nil {
		t.Fatal(err)
	}
}

func TestClosingADoorEndsItsJobs(t *testing.T) {
	ctx := WithContext(context.Background(), t.TempDir(), "s")
	res := RunOnce(ctx, "sleep 30", 1, true, nil)
	id, _ := res["job"].(string)
	if id == "" {
		t.Fatalf("no job: %v", res)
	}
	jobs.Lock()
	j := jobs.owners[""].m[id]
	jobs.Unlock()
	StopRunning()
	select {
	case <-j.doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("the job outlived its door")
	}
}
