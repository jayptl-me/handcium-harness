package setup

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func ensurePrivateTokenFile(path string, rotate bool) (created bool, err error) {
	dir, name := filepath.Dir(path), filepath.Base(path)
	if name == "." || name == string(filepath.Separator) {
		return false, fmt.Errorf("choose a token file path")
	}
	info, err := os.Lstat(path)
	if err == nil && !rotate {
		if !info.Mode().IsRegular() || info.Size() > 4096 {
			return false, fmt.Errorf("token must be a private regular file, not a symlink or directory")
		}
		if err := validPrivateTokenOwner(info); err != nil {
			return false, err
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return false, err
		}
		defer root.Close()
		contents, err := root.ReadFile(name)
		if err != nil || len(strings.TrimSpace(string(contents))) < 32 {
			return false, fmt.Errorf("existing token is unreadable or invalid; it was not replaced")
		}
		return false, nil
	}
	if err != nil && !os.IsNotExist(err) {
		return false, err
	} else if err == nil && (!info.Mode().IsRegular() || validPrivateTokenOwner(info) != nil) {
		return false, fmt.Errorf("unsafe existing token path; choose a private regular file")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	dirInfo, err := os.Lstat(dir)
	if err != nil || !dirInfo.IsDir() {
		return false, fmt.Errorf("token parent must be a real directory, not a symlink: %w", err)
	}
	if err := validPrivateTokenOwner(dirInfo); err != nil {
		return false, err
	}
	buf := make([]byte, minTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return false, err
	}
	// CreateTemp is exclusive and random, so even a planted conventional
	// token.tmp symlink cannot redirect this write to another file.
	tmp, err := os.CreateTemp(dir, ".handcium-token-")
	if err != nil {
		return false, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return false, err
	}
	_, writeErr := tmp.Write([]byte(hex.EncodeToString(buf) + "\n"))
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		return false, errors.Join(writeErr, syncErr, closeErr)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return false, err
	}
	return true, nil
}
