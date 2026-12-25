package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

//go:embed payload/*
var embedded embed.FS

const bundleMarker = "handcium-bundle.json"

type receipt struct {
	SHA256 string `json:"sha256"`
}

type installResult struct {
	Location  string `json:"location"`
	Extension string `json:"extension"`
	Setup     string `json:"setup"`
	Review    bool   `json:"review"`
}

func binary(root, name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(root, "bin", name)
}

func defaultInstallRoot() (string, error) {
	config, err := os.UserConfigDir()
	return filepath.Join(config, "Handcium", "bundle"), err
}

func install(ctx context.Context, root string) (installResult, error) {
	data, err := embedded.ReadFile("payload/package.zip")
	if err != nil {
		return installResult{}, errors.New("this development binary has no package; use a Handcium installer download")
	}
	if err := installPayload(root, data); err != nil {
		return installResult{}, err
	}
	cmd := exec.CommandContext(ctx, binary(root, "handcium"), "setup")
	cmd.Dir = root
	output, err := cmd.CombinedOutput()
	return installResult{
		Location: root, Extension: filepath.Join(root, "extension"),
		Setup: string(output), Review: err != nil,
	}, nil
}

func installPayload(root string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(root), 0700); err != nil {
		return err
	}
	lock := root + ".install-lock"
	if err := os.Mkdir(lock, 0700); err != nil {
		return fmt.Errorf("cannot lock install folder: %w", err)
	}
	defer os.Remove(lock)

	hash := sha256.Sum256(data)
	next := receipt{SHA256: hex.EncodeToString(hash[:])}
	prior, err := readReceipt(root)
	if err != nil {
		return err
	}
	if prior != nil && *prior == next {
		return validateBundle(root)
	}

	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}
	stage, err := os.MkdirTemp(filepath.Dir(root), ".handcium-stage-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := extractArchive(stage, archive); err != nil {
		return err
	}
	if err := validateBundle(stage); err != nil {
		return err
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(stage, bundleMarker), raw, 0600); err != nil {
		return err
	}
	if prior == nil {
		return os.Rename(stage, root)
	}

	// Keep the active path stable for browser profiles and MCP registrations.
	// Copy only the two per-install token files, never data from another folder.
	for _, name := range []string{".bridge-token", "extension/bridge-token.txt"} {
		if err := preserveToken(root, stage, name); err != nil {
			return err
		}
	}
	backup, err := os.MkdirTemp(filepath.Dir(root), ".handcium-previous-")
	if err != nil {
		return err
	}
	previous := filepath.Join(backup, "bundle")
	if err := os.Rename(root, previous); err != nil {
		_ = os.Remove(backup)
		return fmt.Errorf("close Handcium apps before updating: %w", err)
	}
	if err := os.Rename(stage, root); err != nil {
		if restore := os.Rename(previous, root); restore != nil {
			return fmt.Errorf("update failed: %v; restore the previous installation from %s: %w", err, previous, restore)
		}
		_ = os.Remove(backup)
		return err
	}
	// The backup holds a previous installation and its token. It is private
	// and owned by this transaction. Retire it after successful promotion.
	if err := os.RemoveAll(backup); err != nil {
		return fmt.Errorf("updated Handcium; could not remove its private backup: %w", err)
	}
	return nil
}

func readReceipt(root string) (*receipt, error) {
	st, err := os.Lstat(root)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, errors.New("install location is not a directory")
	}
	raw, err := os.ReadFile(filepath.Join(root, bundleMarker))
	var prior receipt
	if err != nil || json.Unmarshal(raw, &prior) != nil || len(prior.SHA256) != 64 {
		return nil, errors.New("the destination is already in use; choose a different install folder")
	}
	return &prior, nil
}

func validateBundle(root string) error {
	paths := []string{binary(root, "handcium"), binary(root, "handcium-harness"), binary(root, "tunnel-client"), filepath.Join(root, "extension", "manifest.json")}
	for _, name := range paths {
		st, err := os.Lstat(name)
		if err != nil || !st.Mode().IsRegular() {
			return fmt.Errorf("package component missing: %s", filepath.Base(name))
		}
	}
	return nil
}

func extractArchive(dir string, archive *zip.Reader) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, file := range archive.File {
		if !file.Mode().IsRegular() {
			return fmt.Errorf("unsupported package entry: %s", file.Name)
		}
		name, err := filepath.Localize(file.Name)
		if err != nil {
			return err
		}
		if err := root.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return err
		}
		if err := extractFile(root, name, file); err != nil {
			return err
		}
	}
	return nil
}

func extractFile(root *os.Root, name string, file *zip.File) error {
	src, err := file.Open()
	if err != nil {
		return err
	}
	defer src.Close()
	mode := os.FileMode(0600)
	if filepath.Dir(name) == "bin" {
		mode = 0700
	}
	out, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, src)
	return errors.Join(copyErr, out.Close())
}

func preserveToken(from, to, name string) error {
	root, err := os.OpenRoot(from)
	if err != nil {
		return err
	}
	defer root.Close()
	st, err := root.Lstat(name)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() > 256 {
		return fmt.Errorf("invalid existing browser token file %s", name)
	}
	data, err := root.ReadFile(name)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(to, name), data, 0600)
}
