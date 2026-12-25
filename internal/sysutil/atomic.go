package sysutil

import (
	"os"
	"path/filepath"
)

// ReplaceFile atomically publishes an already-created temporary file.
func ReplaceFile(tmp, path string) error { return replaceFile(tmp, path) }

// WriteFileAtomic writes data to path by creating a temporary file in the same
// directory, closing it, setting perm, and renaming it into place. If any step
// fails, the temporary file is removed.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, perm); err != nil {
		return err
	}
	if err := replaceFile(tmp, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
