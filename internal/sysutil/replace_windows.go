//go:build windows

package sysutil

import (
	"errors"
	"os"
	"syscall"
	"time"
)

// errSharingViolation is Windows' "another program is using this file".
const errSharingViolation = syscall.Errno(32)

// replaceFile renames tmp over path. Windows refuses that while anyone else has
// path open, often only for a moment, so a refused rename is tried again.
func replaceFile(tmp, path string) error {
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := os.Rename(tmp, path)
		busy := errors.Is(err, syscall.ERROR_ACCESS_DENIED) || errors.Is(err, errSharingViolation)
		if err == nil || !busy || time.Now().After(deadline) {
			return err
		}
		time.Sleep(5 * time.Millisecond)
	}
}
