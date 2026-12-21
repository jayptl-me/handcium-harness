// Package envcompat reads one environment name under both of Handcium's
// prefixes: HANDCIUM_<NAME> wins, DIA_<NAME> is the legacy fallback kept for
// one release. Writers emit only the HANDCIUM_ form; this package is the only
// place either prefix is spelled.
package envcompat

import (
	"os"
	"strings"
)

// Prefix is the current name every writer emits.
const Prefix = "HANDCIUM_"

// LegacyPrefix is the pre-rename name, still read for one release.
const LegacyPrefix = "DIA_"

// Get returns the value of the first of these suffixes that is set:
// HANDCIUM_<suffix>, then DIA_<suffix>. A variable set to the empty string, or
// to whitespace only, counts as unset, so a blank new name falls through to the
// legacy one instead of shadowing it. A value that is returned is returned
// verbatim; call sites that trim keep trimming.
func Get(suffix string) string {
	for _, prefix := range []string{Prefix, LegacyPrefix} {
		if v := os.Getenv(prefix + suffix); strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// Names returns the two variable names a suffix can be set under, the current
// name first, for callers that hold a list of names rather than a value.
func Names(suffix string) []string {
	return []string{Prefix + suffix, LegacyPrefix + suffix}
}
