package envcompat

import "testing"

// The contract: a user who exported only the old name keeps working, and a
// user who exported only the new name starts working (today it silently does
// not), with the new name winning when both are set.

func TestGetPrefersTheNewPrefix(t *testing.T) {
	t.Setenv("HANDCIUM_SITE", "mistral")
	t.Setenv("DIA_SITE", "claude")
	if got := Get("SITE"); got != "mistral" {
		t.Fatalf("Get(SITE) = %q, want %q (HANDCIUM_ must win over DIA_)", got, "mistral")
	}
}

func TestGetFallsBackToTheLegacyPrefix(t *testing.T) {
	t.Setenv("HANDCIUM_SITE", "")
	t.Setenv("DIA_SITE", "claude")
	if got := Get("SITE"); got != "claude" {
		t.Fatalf("Get(SITE) = %q, want %q (an exported legacy name must keep working)", got, "claude")
	}
}

func TestGetOnNeitherPrefixIsEmpty(t *testing.T) {
	t.Setenv("HANDCIUM_NOWHERE_SET", "")
	t.Setenv("DIA_NOWHERE_SET", "")
	if got := Get("NOWHERE_SET"); got != "" {
		t.Fatalf("Get(NOWHERE_SET) = %q, want empty", got)
	}
}

// An environment variable set to the empty string is set, not present: it must
// fall through to the legacy name instead of shadowing it.
func TestGetTreatsAnEmptySetValueAsUnset(t *testing.T) {
	for _, empty := range []string{"", "   ", "\t\n"} {
		t.Setenv("HANDCIUM_TOKEN_PATH", empty)
		t.Setenv("DIA_TOKEN_PATH", "/legacy/token")
		if got := Get("TOKEN_PATH"); got != "/legacy/token" {
			t.Fatalf("HANDCIUM_TOKEN_PATH=%q: Get(TOKEN_PATH) = %q, want the legacy value %q",
				empty, got, "/legacy/token")
		}
	}
}

func TestGetKeepsAValueItReturns(t *testing.T) {
	// Get is a reader, not a normaliser: call sites that trim keep trimming.
	t.Setenv("HANDCIUM_TOKEN", "  direct-token  ")
	if got := Get("TOKEN"); got != "  direct-token  " {
		t.Fatalf("Get(TOKEN) = %q, want the value untrimmed", got)
	}
}

func TestNamesListsTheNewNameFirst(t *testing.T) {
	got := Names("BRIDGE_URL")
	if len(got) != 2 || got[0] != "HANDCIUM_BRIDGE_URL" || got[1] != "DIA_BRIDGE_URL" {
		t.Fatalf("Names(BRIDGE_URL) = %v, want [HANDCIUM_BRIDGE_URL DIA_BRIDGE_URL]", got)
	}
}
