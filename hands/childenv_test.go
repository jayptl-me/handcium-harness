package hands

import (
	"strings"
	"testing"

	"github.com/jayptl-me/handcium-harness/internal/envcompat"
)

// TestChildEnv pins the child-environment scrubber: the harmless allowlist and
// the keyword regex both survive, this product's own variables never reach a
// child under either prefix, and a plain uncategorised name is not scrubbed.
// Case names are assembled from envcompat, so this file spells no prefix.
func TestChildEnv(t *testing.T) {
	cases := []struct {
		name string
		keep bool
		why  string
	}{
		{"PATH", true, "allowlist"},
		{"LC_ALL", true, "allowlist"},
		{"XDG_CONFIG_HOME", true, "allowlist"},
		{"SOME_UNRELATED", true, "control: a plain name is never scrubbed"},
		{envcompat.Prefix + "BRIDGE_TOKEN", false, "keyword regex"},
		{envcompat.Prefix + "SESSION_ID", false, "keyword regex"},
		{envcompat.Prefix + "WAKE", false, "product prefix, and the keyword regex does not catch it"},
		{envcompat.Prefix + "TICKET", false, "product prefix, and TICKET is not in the keyword list"},
		{envcompat.LegacyPrefix + "BRIDGE_TOKEN", false, "legacy prefix, also keyword regex"},
		{envcompat.LegacyPrefix + "WAKE", false, "legacy prefix, and the keyword regex does not catch it"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.name, "value")

			kept := false
			for _, kv := range ChildEnv() {
				if name, _, _ := strings.Cut(kv, "="); name == tc.name {
					kept = true
					break
				}
			}

			switch {
			case kept && !tc.keep:
				t.Fatalf("%s reached the child environment, want it dropped (%s)", tc.name, tc.why)
			case !kept && tc.keep:
				t.Fatalf("%s was scrubbed, want it kept (%s)", tc.name, tc.why)
			}
		})
	}
}
