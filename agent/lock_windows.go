//go:build windows

package agent

import "os"

// lockFile is a no-op on Windows: the in-process mutex stillserializes this
// process; the cross-process flock has no stdlib equivalent there.
// shortcut: two handcium processes on Windows can race state.json, upgrade
// with a named mutex if that ever bites.
func lockFile(f *os.File) {}

func unlockFile(f *os.File) {}
