//go:build unix

package setup

import (
	"fmt"
	"os"
	"syscall"
)

func validPrivateTokenOwner(info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("the file or directory must be owned by the current user")
	}
	if info.Mode().Perm()&0o077 != 0 && !info.IsDir() {
		return fmt.Errorf("the token must not be readable or writable by group or others")
	}
	return nil
}
