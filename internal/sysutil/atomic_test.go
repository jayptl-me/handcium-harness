package sysutil

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func TestWriteFileAtomicReplace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "data.json")

	if err := WriteFileAtomic(path, []byte(`{"v":1}`), 0o644); err != nil {
		t.Fatalf("first write failed: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after first write: %v", err)
	}
	if string(got) != `{"v":1}` {
		t.Fatalf("got %q, want %q", got, `{"v":1}`)
	}

	if err := WriteFileAtomic(path, []byte(`{"v":2}`), 0o644); err != nil {
		t.Fatalf("second write failed: %v", err)
	}
	got, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after second write: %v", err)
	}
	if string(got) != `{"v":2}` {
		t.Fatalf("got %q, want %q", got, `{"v":2}`)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "data.json" {
		t.Fatalf("expected only data.json in dir, got %v", entries)
	}
}

func TestWriteFileAtomicPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits are not preserved identically on Windows")
	}
	dir := t.TempDir()
	modes := []os.FileMode{0o600, 0o640, 0o644, 0o755}
	for _, want := range modes {
		path := filepath.Join(dir, fmt.Sprintf("mode-%o.txt", want))
		if err := WriteFileAtomic(path, []byte("hello"), want); err != nil {
			t.Fatalf("WriteFileAtomic(%o): %v", want, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat(%o): %v", want, err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Fatalf("perm for %s = %o, want %o", path, got, want)
		}
	}
}

func TestWriteFileAtomicConcurrent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "concurrent.txt")

	const workers = 16
	const iters = 20
	var wg sync.WaitGroup
	errs := make(chan error, workers*iters)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			payload := bytes.Repeat([]byte(fmt.Sprintf("worker-%02d;", id)), 128)
			for i := 0; i < iters; i++ {
				if err := WriteFileAtomic(path, payload, 0o644); err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent write failed: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read final file: %v", err)
	}
	valid := false
	for w := 0; w < workers; w++ {
		want := bytes.Repeat([]byte(fmt.Sprintf("worker-%02d;", w)), 128)
		if bytes.Equal(got, want) {
			valid = true
			break
		}
	}
	if !valid {
		t.Fatalf("final file content was corrupted or mixed (len=%d)", len(got))
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected no leftover temp files, got %d entries", len(entries))
	}
}

func TestWriteFileAtomicCleanupOnFailure(t *testing.T) {
	t.Run("rename over directory cleans up temp file", func(t *testing.T) {
		dir := t.TempDir()
		targetDir := filepath.Join(dir, "existing-dir")
		if err := os.Mkdir(targetDir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}

		err := WriteFileAtomic(targetDir, []byte("payload"), 0o644)
		if err == nil {
			t.Fatal("expected error when renaming over a directory")
		}

		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("readdir: %v", err)
		}
		if len(entries) != 1 || entries[0].Name() != "existing-dir" {
			t.Fatalf("expected temp file to be cleaned up, dir entries: %v", entries)
		}
	})

	t.Run("missing parent directory returns error", func(t *testing.T) {
		dir := t.TempDir()
		missing := filepath.Join(dir, "does-not-exist", "file.txt")
		if err := WriteFileAtomic(missing, []byte("payload"), 0o644); err == nil {
			t.Fatal("expected error for missing parent directory")
		}
	})
}
