package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestMain lets a copied copy of this test executable stand in for the bundled
// handcium binary. No real app registration or configuration is involved.
func TestMain(m *testing.M) {
	config, err := os.MkdirTemp("", "handcium-installer-config-")
	if err != nil {
		panic(err)
	}
	_ = os.MkdirAll(filepath.Join(config, "home"), 0o700)
	_ = os.Setenv("HOME", filepath.Join(config, "home"))
	_ = os.Setenv("XDG_CONFIG_HOME", filepath.Join(config, "xdg"))
	_ = os.Setenv("AppData", filepath.Join(config, "appdata"))
	if len(os.Args) == 2 && os.Args[1] == "setup" && os.Getenv("HANDCIUM_TEST_RECORD") != "" {
		recordPath := os.Getenv("HANDCIUM_TEST_RECORD")
		cwd, _ := os.Getwd()
		record := struct {
			Args []string `json:"args"`
			CWD  string   `json:"cwd"`
		}{Args: os.Args[1:], CWD: cwd}
		raw, _ := json.Marshal(record)
		if err := os.WriteFile(recordPath, raw, 0o600); err != nil {
			os.Exit(98)
		}
		fmt.Fprintln(os.Stdout, "Registered synthetic local apps; existing entries kept.")
		code := 0
		if os.Getenv("HANDCIUM_TEST_REGISTER_FAIL") == "1" {
			fmt.Fprintln(os.Stderr, "Synthetic app conflict; nothing replaced.")
			code = 17
		}
		os.Exit(code)
	}
	code := m.Run()
	_ = os.RemoveAll(config)
	os.Exit(code)
}

type fixtureEntry struct {
	name string
	data string
	mode os.FileMode
}

func makeFixtureZip(t *testing.T, entries []fixtureEntry) []byte {
	t.Helper()
	var raw bytes.Buffer
	writer := zip.NewWriter(&raw)
	for _, entry := range entries {
		header := &zip.FileHeader{Name: filepath.ToSlash(entry.name), Method: zip.Deflate}
		mode := entry.mode
		if mode == 0 {
			mode = 0o600
		}
		header.SetMode(mode)
		part, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, entry.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return raw.Bytes()
}

func fixtureBundle(t *testing.T, version string) []byte {
	t.Helper()
	return makeFixtureZip(t, []fixtureEntry{
		{name: "bin/", mode: os.ModeDir | 0o700},
		{name: "extension/", mode: os.ModeDir | 0o700},
		{name: binary("", "handcium"), data: "synthetic handcium " + version, mode: 0o700},
		{name: binary("", "handcium-harness"), data: "synthetic harness " + version, mode: 0o700},
		{name: binary("", "tunnel-client"), data: "synthetic connector " + version, mode: 0o700},
		{name: "extension/manifest.json", data: `{"manifest_version":3,"name":"Synthetic Handcium","version":"` + version + `"}`},
		{name: "extension/index.html", data: "synthetic extension " + version},
	})
}

func readSentinel(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestInstallUpgradeRepairAndLiveConfigIsolation(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "bundle")
	liveConfig := filepath.Join(base, "app-config.json")
	originalConfig := []byte("opaque live app configuration\nnot-json: do-not-replace\n")
	if err := os.WriteFile(liveConfig, originalConfig, 0o600); err != nil {
		t.Fatal(err)
	}
	registrations := 0
	register := func(_ context.Context, gotRoot string) (string, error) {
		if gotRoot != root {
			t.Fatalf("registration root = %q, want %q", gotRoot, root)
		}
		registrations++
		return fmt.Sprintf("synthetic registration %d\n", registrations), nil
	}
	first, err := installBundle(context.Background(), root, fixtureBundle(t, "1.0.0"), register)
	if err != nil {
		t.Fatalf("first install: %v", err)
	}
	if first.Location != root || first.Extension != filepath.Join(root, "extension") || first.Review {
		t.Fatalf("first result = %+v", first)
	}
	if err := validateBundle(root); err != nil {
		t.Fatal(err)
	}
	if got := readSentinel(t, binary(root, "handcium-harness")); !bytes.Contains(got, []byte("1.0.0")) {
		t.Fatalf("unexpected initial binary fixture")
	}
	mode, err := os.Stat(binary(root, "handcium"))
	if err != nil || mode.Mode().Perm() != 0o700 {
		t.Fatalf("binary mode = %v, %v", mode.Mode(), err)
	}
	tokenPaths := []string{filepath.Join(root, ".bridge-token"), filepath.Join(root, "extension", "bridge-token.txt")}
	for i, path := range tokenPaths {
		if err := os.WriteFile(path, []byte(fmt.Sprintf("synthetic-token-%d\n", i)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	noopMarker := filepath.Join(root, "untouched-on-noop")
	if err := os.WriteFile(noopMarker, []byte("opaque local state"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := installBundle(context.Background(), root, fixtureBundle(t, "1.0.0"), register); err != nil {
		t.Fatalf("idempotent rerun: %v", err)
	}
	if got := string(readSentinel(t, noopMarker)); got != "opaque local state" {
		t.Fatalf("no-op rerun changed local state to %q", got)
	}

	second, err := installBundle(context.Background(), root, fixtureBundle(t, "2.0.0"), register)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if second.Review || !bytes.Contains(readSentinel(t, binary(root, "handcium")), []byte("2.0.0")) {
		t.Fatal("upgrade did not promote the new fixture")
	}
	for i, path := range tokenPaths {
		want := fmt.Sprintf("synthetic-token-%d\n", i)
		if got := string(readSentinel(t, path)); got != want {
			t.Fatalf("token path %d did not survive upgrade", i)
		}
	}
	if registrations != 3 {
		t.Fatalf("registration calls = %d, want one per install/rerun/upgrade", registrations)
	}

	// A valid receipt with a damaged tree must be repaired, not treated as a
	// success or a foreign destination.
	if err := os.Remove(filepath.Join(root, "extension", "manifest.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := installBundle(context.Background(), root, fixtureBundle(t, "2.0.0"), register); err != nil {
		t.Fatalf("repair same version: %v", err)
	}
	if err := validateBundle(root); err != nil {
		t.Fatalf("repair did not restore bundle: %v", err)
	}
	for i, path := range tokenPaths {
		want := fmt.Sprintf("synthetic-token-%d\n", i)
		if got := string(readSentinel(t, path)); got != want {
			t.Fatalf("token path %d did not survive repair", i)
		}
	}
	if got := readSentinel(t, liveConfig); !bytes.Equal(got, originalConfig) {
		t.Fatal("installer replaced the opaque live app configuration")
	}
	matches, err := filepath.Glob(filepath.Join(base, ".handcium-*"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("private staging leftovers = %v, %v", matches, err)
	}
}

func TestRegistrationFailureIsNotSuccessAndCanBeRetried(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "bundle")
	liveConfig := filepath.Join(base, "settings.live")
	original := []byte("unknown app-specific bytes")
	if err := os.WriteFile(liveConfig, original, 0o600); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("synthetic registration conflict")
	result, err := installBundle(context.Background(), root, fixtureBundle(t, "1"), func(context.Context, string) (string, error) {
		return "existing app entry kept", failure
	})
	if !errors.Is(err, failure) || !result.Review {
		t.Fatalf("registration failure result = %+v, err = %v", result, err)
	}
	if !errors.Is(err, failure) && err == nil {
		t.Fatal("registration failure returned success")
	}
	if !bytes.Equal(readSentinel(t, liveConfig), original) {
		t.Fatal("failed registration changed live config fixture")
	}
	if _, err := installBundle(context.Background(), root, fixtureBundle(t, "1"), func(context.Context, string) (string, error) {
		return "registered without replacement", nil
	}); err != nil {
		t.Fatalf("retry after registration conflict: %v", err)
	}
}

func TestDestinationReceiptMustProveOwnership(t *testing.T) {
	for _, receiptBody := range []string{
		`{"sha256":"not-a-digest"}`,
		`{"sha256":"zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"}`,
		`{"sha256":"0000000000000000000000000000000000000000000000000000000000000000","other":true}`,
		`{"sha256":"0000000000000000000000000000000000000000000000000000000000000000"} trailing`,
	} {
		t.Run(receiptBody, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "bundle")
			if err := os.MkdirAll(root, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, bundleMarker), []byte(receiptBody), 0o600); err != nil {
				t.Fatal(err)
			}
			live := filepath.Join(root, "live-config")
			if err := os.WriteFile(live, []byte("do not replace"), 0o600); err != nil {
				t.Fatal(err)
			}
			err := installPayload(root, fixtureBundle(t, "1"))
			if err == nil || !strings.Contains(err.Error(), "destination is already in use") {
				t.Fatalf("foreign receipt error = %v", err)
			}
			if got := string(readSentinel(t, live)); got != "do not replace" {
				t.Fatal("foreign destination was modified")
			}
		})
	}
}

func TestInstallRejectsUnsafeArchiveWithoutEscapingStage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra fixtureEntry
	}{
		{name: "traversal", extra: fixtureEntry{name: "../outside", data: "escape"}},
		{name: "reserved receipt", extra: fixtureEntry{name: bundleMarker, data: `{}`}},
		{name: "symlink", extra: fixtureEntry{name: "extension/link", data: "../../outside", mode: os.ModeSymlink | 0o777}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			entries := []fixtureEntry{
				{name: "bin/", mode: os.ModeDir | 0o700},
				{name: "extension/", mode: os.ModeDir | 0o700},
				{name: binary("", "handcium"), data: "one"},
				{name: binary("", "handcium-harness"), data: "two"},
				{name: binary("", "tunnel-client"), data: "three"},
				{name: "extension/manifest.json", data: `{}`},
				tc.extra,
			}
			root := filepath.Join(base, "bundle")
			if err := installPayload(root, makeFixtureZip(t, entries)); err == nil {
				t.Fatal("unsafe package was accepted")
			}
			if _, err := os.Stat(filepath.Join(base, "outside")); !os.IsNotExist(err) {
				t.Fatalf("archive escaped staging area: %v", err)
			}
		})
	}
}

func TestUpgradeRefusesTokenSymlinkAndKeepsPriorBundle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation is not consistently available to unprivileged Windows tests")
	}
	root := filepath.Join(t.TempDir(), "bundle")
	if err := installPayload(root, fixtureBundle(t, "1")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../outside", filepath.Join(root, ".bridge-token")); err != nil {
		t.Fatal(err)
	}
	before := readSentinel(t, binary(root, "handcium"))
	if err := installPayload(root, fixtureBundle(t, "2")); err == nil || !strings.Contains(err.Error(), "invalid existing browser token") {
		t.Fatalf("token symlink error = %v", err)
	}
	if !bytes.Equal(before, readSentinel(t, binary(root, "handcium"))) {
		t.Fatal("failed upgrade replaced prior bundle")
	}
}

func TestPackageExecutablePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix execute bits are not used by Windows")
	}
	for _, test := range []struct {
		name      string
		fileMode  os.FileMode
		directory bool
	}{
		{name: "bin/handcium", fileMode: 0o705}, // actual installer chmod below controls extraction
		{name: "bin/handcium", fileMode: 0o604},
		{name: "bin/handcium", fileMode: 0o700, directory: true},
	} {
		if runtime.GOOS == "windows" {
			t.Skip("Unix execute bits are not used on Windows")
		}
		archive := makeFixtureZip(t, []fixtureEntry{{name: test.name, data: "opaque", mode: test.fileMode}})
		if test.directory {
			archive = makeFixtureZip(t, []fixtureEntry{{name: "bin/", mode: os.ModeDir | 0o777}, {name: "nested/manifest", data: "opaque", mode: 0o777}})
		}
		dir := filepath.Join(t.TempDir(), "out")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err != nil {
			t.Fatal(err)
		}
		if err := extractArchive(dir, reader); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "bin", "handcium")
		if test.directory {
			path = filepath.Join(dir, "nested", "manifest")
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		want := 0o700
		if test.directory {
			want = 0o600
		}
		if info.Mode().Perm() != os.FileMode(want) {
			t.Errorf("archive file mode = %o; installed mode = %v, want %o", test.fileMode, info.Mode().Perm(), want)
		}
	}
}

func TestInstallLockExcludesActiveOwnerAndReleasesAfterCrash(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "install.lock")
	unlock, err := acquireInstallLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := acquireInstallLock(path); err == nil {
		second()
		t.Fatal("two owners acquired one active lock")
	}
	unlock()
	if err := installPayload(filepath.Join(base, "bundle"), fixtureBundle(t, "1")); err != nil {
		t.Fatalf("install after release: %v", err)
	}

	crashLock := filepath.Join(base, "crash.lock")
	command := exec.Command(os.Args[0], "-test.run=TestLockCrashHelper", "--", crashLock)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("lock helper: %v, %s", err, output)
	}
	unlock, err = acquireInstallLock(crashLock)
	if err != nil {
		t.Fatalf("kernel retained lock after owner exit: %v", err)
	}
	unlock()
}

func TestLockCrashHelper(t *testing.T) {
	if len(os.Args) < 5 || os.Args[3] != "--" {
		return
	}
	unlock, err := acquireInstallLock(os.Args[4])
	if err != nil {
		os.Exit(97)
	}
	_ = unlock // deliberately not called; process exit must release the kernel lock
	os.Exit(0)
}

func TestRegisterAppsUsesOneShotBundledSetup(t *testing.T) {
	root := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(binary(root, "handcium")), 0o700); err != nil {
		t.Fatal(err)
	}
	data := readSentinel(t, exe)
	if err := os.WriteFile(binary(root, "handcium"), data, 0o700); err != nil {
		t.Fatal(err)
	}
	recordPath := filepath.Join(root, "register-record.json")
	t.Setenv("HANDCIUM_TEST_RECORD", recordPath)
	output, err := registerApps(context.Background(), root)
	if err != nil || output != "" {
		t.Fatalf("registration forwarded opaque external output %q, err=%v", output, err)
	}
	var record struct {
		Args []string `json:"args"`
		CWD  string   `json:"cwd"`
	}
	if err := json.Unmarshal(readSentinel(t, recordPath), &record); err != nil {
		t.Fatal(err)
	}
	if len(record.Args) != 1 || record.Args[0] != "setup" || record.CWD != root {
		t.Fatalf("registration contract = %+v", record)
	}

	t.Setenv("HANDCIUM_TEST_REGISTER_FAIL", "1")
	_, err = registerApps(context.Background(), root)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 17 {
		t.Fatalf("registration error = %#v, want synthetic exit 17", err)
	}
}

func TestBoundedSetupOutput(t *testing.T) {
	var out boundedOutput
	input := bytes.Repeat([]byte("x"), 200<<10)
	if n, err := out.Write(input); err != nil || n != len(input) {
		t.Fatalf("bounded write = %d, %v", n, err)
	}
	if !out.truncated || len(out.buf.Bytes()) != 128<<10 || !strings.Contains(out.String(), "omitted") {
		t.Fatal("setup output was not bounded")
	}
}

func TestSessionDeadlineEnvironmentDoesNotDelayBundleInstall(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := installBundle(ctx, filepath.Join(t.TempDir(), "bundle"), fixtureBundle(t, "1"), func(context.Context, string) (string, error) {
		return "ok", nil
	}); err != nil {
		t.Fatalf("ordinary bounded install context: %v", err)
	}
}
