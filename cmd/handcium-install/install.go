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
	"strings"
	"time"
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
	if err != nil {
		return "", fmt.Errorf("find the per-user configuration folder: %w", err)
	}
	if config == "" {
		return "", errors.New("find the per-user configuration folder: empty path")
	}
	return filepath.Join(config, "Handcium", "bundle"), nil
}

type registerAppsFunc func(context.Context, string) (string, error)

func install(ctx context.Context, root string) (installResult, error) {
	data, err := embedded.ReadFile("payload/package.zip")
	if err != nil {
		return installResult{}, errors.New("this development binary has no package; use a Handcium installer download")
	}
	// Even the headless command must not leave a nested setup wizard running
	// forever. The bundled handcium setup command is a one-shot registration
	// step, not the legacy long-lived handcium-harness setup server.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return installBundle(ctx, root, data, registerApps)
}

func installBundle(ctx context.Context, root string, data []byte, register registerAppsFunc) (result installResult, resultErr error) {
	// A different --destination must not allow this installer to run two app
	// registration processes concurrently against the same user's settings.
	// This lock cannot substitute for synchronization inside the bundled app.
	registrationUnlock, err := acquireRegistrationLock()
	if err != nil {
		return installResult{}, err
	}
	defer registrationUnlock()
	if err := os.MkdirAll(filepath.Dir(root), 0700); err != nil {
		return installResult{}, err
	}
	unlock, err := acquireInstallLock(root + ".install-lock")
	if err != nil {
		return installResult{}, fmt.Errorf("cannot lock install and registration: %w", err)
	}
	defer unlock()
	if err := installPayload(root, data); err != nil {
		return installResult{}, err
	}
	output, setupErr := register(ctx, root)
	if setupErr != nil && strings.TrimSpace(output) == "" {
		output = "App registration needs review: " + setupErr.Error()
	}
	result = installResult{
		Location: root, Extension: filepath.Join(root, "extension"),
		Setup: output, Review: setupErr != nil,
	}
	if setupErr != nil {
		return result, fmt.Errorf("app registration needs review; the installed files remain in place: %w", setupErr)
	}
	if err := ctx.Err(); err != nil {
		return result, fmt.Errorf("app registration was interrupted: %w", err)
	}
	result.Setup = strings.TrimSpace(result.Setup) + "\n\nStarted the bundled app's one-shot registration. Existing app configurations are not replaced by Handcium-installer; existing MCP entries should be reviewed."
	return result, nil
}

type boundedOutput struct {
	buf       bytes.Buffer
	truncated bool
}

func (w *boundedOutput) Write(p []byte) (int, error) {
	const limit = 128 << 10
	if room := limit - w.buf.Len(); room > 0 {
		if len(p) <= room {
			_, _ = w.buf.Write(p)
		} else {
			_, _ = w.buf.Write(p[:room])
			w.truncated = true
		}
	} else if len(p) > 0 {
		w.truncated = true
	}
	return len(p), nil
}

func (w *boundedOutput) String() string {
	if w.truncated {
		return w.buf.String() + "\n[additional setup output omitted]\n"
	}
	return w.buf.String()
}

func acquireRegistrationLock() (func(), error) {
	config, err := os.UserConfigDir()
	if err != nil {
		return nil, errors.New("find the app-registration lock folder")
	}
	dir := filepath.Join(config, "Handcium")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("prepare app-registration lock: %w", err)
	}
	unlock, err := acquireInstallLock(filepath.Join(dir, ".app-registration.lock"))
	if err != nil {
		return nil, fmt.Errorf("another Handcium app registration is running: %w", err)
	}
	return unlock, nil
}

func registerApps(ctx context.Context, root string) (string, error) {
	cmd := exec.CommandContext(ctx, binary(root, "handcium"), "setup")
	cmd.Dir = root
	var output boundedOutput
	// Setup output belongs to the external app and has no documented safe
	// schema. Capture it to avoid deadlock, but never copy potentially
	// sensitive process output into a browser response or a terminal.
	cmd.Stdout, cmd.Stderr = &output, &output
	err := cmd.Run()
	// Registration is deliberately delegated to the bundled app's one-shot
	// setup command. The installer never rewrites Zed, editor, or other live app
	// configuration files itself; a nonzero registration result is returned as
	// a review item rather than replaced with a guessed configuration format.
	return "", err
}

func installPayload(root string, data []byte) error {
	hash := sha256.Sum256(data)
	next := receipt{SHA256: hex.EncodeToString(hash[:])}
	prior, err := readReceipt(root)
	if err != nil {
		return err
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
	if prior != nil && *prior == next {
		matches, err := bundleMatches(root, stage)
		if err != nil {
			return err
		}
		if matches {
			return nil
		}
		// Check content and permissions, not just the receipt: a truncated
		// executable or lost execute bit must be repaired on every retry.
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
	if err != nil || !st.IsDir() {
		if err == nil {
			return nil, errors.New("install location is not a directory")
		}
		return nil, fmt.Errorf("inspect install location: %w", err)
	}
	raw, err := os.ReadFile(filepath.Join(root, bundleMarker))
	if err != nil {
		return nil, errors.New("the destination is already in use; choose a different install folder")
	}
	var prior receipt
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&prior) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return nil, errors.New("the destination is already in use; choose a different install folder")
	}
	digest, err := hex.DecodeString(prior.SHA256)
	if err != nil || len(digest) != sha256.Size {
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
		// A ZIP directory usually has a trailing slash, which fs.ValidPath
		// rejects. trim exactly that separator before Localize.
		if file.FileInfo().IsDir() || strings.HasSuffix(file.Name, "/") {
			name, err := filepath.Localize(strings.TrimSuffix(file.Name, "/"))
			if err != nil {
				return fmt.Errorf("invalid package directory: %w", err)
			}
			if name == "." || name == bundleMarker || root.MkdirAll(name, 0700) != nil {
				return fmt.Errorf("invalid package directory %q", file.Name)
			}
			continue
		}
		if !file.Mode().IsRegular() {
			return fmt.Errorf("unsupported package entry: %s", file.Name)
		}
		name, err := filepath.Localize(file.Name)
		if err != nil {
			return fmt.Errorf("invalid package path: %w", err)
		}
		if name == "." || name == bundleMarker {
			return fmt.Errorf("reserved package path: %s", file.Name)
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
