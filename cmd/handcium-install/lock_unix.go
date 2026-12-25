//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// acquireInstallLock uses the kernel to release ownership on every exit path,
// including SIGKILL and a crash. The small file is deliberately left in place;
// unlinking lock files can split concurrent installers across different inodes.
func acquireInstallLock(path string) (func(), error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open install lock: %w", err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errors.New("another Handcium setup is already running")
		}
		return nil, fmt.Errorf("lock install folder: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		_ = file.Close()
	}, nil
}
