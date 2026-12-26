package core

import (
	"path/filepath"
	"testing"
)

// A built program wrote its notes into the project that happened to be open.
func TestStateDirNeverDependsOnTheOpenFolder(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DIA_TARGET_PROFILE", "")
	for profile, want := range map[string]string{"": "default", "Personal": "personal", "../My Work": "---my-work"} {
		t.Setenv("HANDCIUM_TARGET_PROFILE", profile)
		if got := stateDir("github.com/jayptl-me/handcium-harness/core/core.go"); got != filepath.Join(home, ".local", "state", "handcium-harness", want) {
			t.Errorf("profile %q: %q", profile, got)
		}
	}
}
