package setup

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/jayptl-me/handcium-harness/internal/sysutil"
)

func ensurePrivateTokenFile(path string, rotate bool) (created bool, err error) {
	dir, name := filepath.Dir(path), filepath.Base(path)
	if name == "." || name == string(filepath.Separator) {
		return false, fmt.Errorf("choose a token file path")
	}
	// Check the parent before reuse as well as before creation. Files in a
	// group/other-writable directory cannot be trusted to remain the same file.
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
	info, err := os.Lstat(path)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if err == nil && !info.Mode().IsRegular() {
		return false, fmt.Errorf("unsafe token path: choose a private regular file, not a symlink or directory")
	}
	if err == nil {
		if err := validPrivateTokenOwner(info); err != nil {
			return false, err
		}
	}
	if !rotate && err == nil {
		contents, err := readPrivateToken(dir, name)
		if err != nil || len(strings.TrimSpace(string(contents))) < 32 {
			return false, fmt.Errorf("existing token is unreadable or invalid; it was not replaced")
		}
		return false, nil
	}
	if err != nil && !os.IsNotExist(err) {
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
	if err := sysutil.ReplaceFile(tmpPath, path); err != nil {
		return false, err
	}
	return true, nil
}

func readPrivateToken(dir, name string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || info.Size() > 4096 || validPrivateTokenOwner(info) != nil {
		_ = file.Close()
		return nil, fmt.Errorf("unsafe token file")
	}
	contents, err := io.ReadAll(io.LimitReader(file, 4097))
	if closeErr := file.Close(); err != nil {
		return nil, errors.Join(err, closeErr)
	} else if closeErr != nil {
		return nil, closeErr
	}
	return contents, nil
}
