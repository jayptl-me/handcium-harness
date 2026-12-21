package browserdriver_test

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/jayptl-me/handcium-harness/internal/browserdriver"
)

// Unit 7 (build alignment): every driver must launch the SAME Chromium
// build, so a profile written by one driver stays readable by the next
// (Unit 6 leg 3: playwright 156 wrote, rod 128 read the cookie back
// empty; Unit 7 leg 2 at one version: the full binary's localStorage
// backend was invisible to playwright's headless-shell launch).
// Headless, rod and chromedp resolve the bundled headless-shell
// binary — the same file playwright's own headless launch uses — and
// playwright reports its bundled full executable (same build/version;
// headed, that full binary is what every driver launches). This test
// starts each driver in turn — chromedp with the same explicit
// rod-cache executable the other tests hand it, proving the aligned
// binary wins — and asserts versions by running each reported
// executable's --version: all three equal, none empty.
func TestAlignedChromiumAcrossDrivers(t *testing.T) {
	ctx := context.Background()
	profile := t.TempDir()

	rod := browserdriver.NewRod(profile)
	if err := rod.Start(ctx, false); err != nil {
		t.Fatalf("rod Start: %v", err)
	}
	rodExe := rod.ExecutablePath()
	if err := rod.Stop(); err != nil {
		t.Fatalf("rod Stop: %v", err)
	}

	chrome := browserdriver.NewChromedp(profile,
		browserdriver.WithChromedpExecutable(findChromedpExecutableForTest(t)),
		browserdriver.WithChromedpNoSandbox(true),
	)
	if err := chrome.Start(ctx, false); err != nil {
		t.Fatalf("chromedp Start: %v", err)
	}
	chromeExe := chrome.ExecutablePath()
	if err := chrome.Stop(); err != nil {
		t.Fatalf("chromedp Stop: %v", err)
	}

	pw := browserdriver.NewPlaywright(profile)
	if err := pw.Start(ctx, false); err != nil {
		t.Fatalf("playwright Start: %v", err)
	}
	pwExe := pw.ExecutablePath()
	if err := pw.Stop(); err != nil {
		t.Fatalf("playwright Stop: %v", err)
	}

	versionOf := func(exe string) string {
		t.Helper()
		if exe == "" {
			t.Fatalf("empty executable path (driver fell back to its own unaligned browser)")
		}
		if fi, err := os.Stat(exe); err != nil || fi.IsDir() {
			t.Fatalf("executable %q: stat err=%v", exe, err)
		}
		out, err := exec.Command(exe, "--version").Output()
		if err != nil {
			t.Fatalf("%s --version: %v", exe, err)
		}
		return strings.TrimSpace(string(out))
	}
	rodVer, chromeVer, pwVer := versionOf(rodExe), versionOf(chromeExe), versionOf(pwExe)
	t.Logf("aligned executables: rod=%q chromedp=%q playwright=%q versions: %q %q %q",
		rodExe, chromeExe, pwExe, rodVer, chromeVer, pwVer)
	if rodExe != chromeExe {
		t.Fatalf("rod and chromedp headless launches differ: rod=%q chromedp=%q", rodExe, chromeExe)
	}
	if rodVer != chromeVer || rodVer != pwVer {
		t.Fatalf("drivers not on one Chromium version: rod=%q chromedp=%q playwright=%q (%q / %q / %q)",
			rodExe, chromeExe, pwExe, rodVer, chromeVer, pwVer)
	}
}
