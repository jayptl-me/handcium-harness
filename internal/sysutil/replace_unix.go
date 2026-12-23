//go:build !windows

package sysutil

import "os"

// replaceFile renames tmp over path in one step.
func replaceFile(tmp, path string) error { return os.Rename(tmp, path) }
