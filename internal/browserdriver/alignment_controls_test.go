package browserdriver_test

import (
	"testing"

	"github.com/jayptl-me/handcium-harness/internal/browserdriver"
)

// Controls (the same-driver /check round-trips the cross-driver test left NOT
// RUN): during alignment, leg 2 (chromedp -> playwright) read localStorage
// back empty when chromedp launched the full Chromium binary. These
// controls pin the writer/reader matrix at the aligned build:
// same-driver chromedp and playwright round-trips, and chromedp -> rod.
// All use the non-stamping /check page, so a lost profile reads empty
// and fails.

// Control A: chromedp stamps (aligned headless binary), chromedp checks.
func TestCrossDriverChromedpToChromedpControl(t *testing.T) {
	token := "chromedp-to-chromedp"
	stampURL, checkURL := startCrossFixture(t, token)
	profile := t.TempDir()

	first := browserdriver.NewChromedp(profile,
		browserdriver.WithChromedpExecutable(findChromedpExecutableForTest(t)),
		browserdriver.WithChromedpNoSandbox(true),
	)
	firstCookie, firstLS := crossStampAndStop(t, first, stampURL, token)
	second := browserdriver.NewChromedp(profile,
		browserdriver.WithChromedpExecutable(findChromedpExecutableForTest(t)),
		browserdriver.WithChromedpNoSandbox(true),
	)
	secondCookie, secondLS := crossCheckAndStop(t, second, checkURL)
	crossAssertEqual(t, "chromedp->chromedp (control)", token, firstCookie, firstLS, secondCookie, secondLS)
}

// Control B: chromedp stamps, rod (aligned binary) checks. Together
// with control A this isolates whether a chromedp-written profile's
// localStorage is readable by any other driver at the aligned build.
func TestCrossDriverChromedpToRodControl(t *testing.T) {
	_ = findChromedpExecutableForTest(t)
	token := "chromedp-to-rod"
	stampURL, checkURL := startCrossFixture(t, token)
	profile := t.TempDir()

	first := browserdriver.NewChromedp(profile,
		browserdriver.WithChromedpExecutable(findChromedpExecutableForTest(t)),
		browserdriver.WithChromedpNoSandbox(true),
	)
	firstCookie, firstLS := crossStampAndStop(t, first, stampURL, token)
	secondCookie, secondLS := crossCheckAndStop(t, browserdriver.NewRod(profile), checkURL)
	crossAssertEqual(t, "chromedp->rod (control)", token, firstCookie, firstLS, secondCookie, secondLS)
}

// Control C: playwright stamps, playwright checks. Isolates whether
// playwright can read back localStorage at all across a restart at
// the aligned build (it could, while its read of a chromedp-written
// full-binary profile could not: the backend split in playwright.go).
func TestCrossDriverPlaywrightToPlaywrightControl(t *testing.T) {
	token := "playwright-to-playwright"
	stampURL, checkURL := startCrossFixture(t, token)
	profile := t.TempDir()

	firstCookie, firstLS := crossStampAndStop(t, browserdriver.NewPlaywright(profile), stampURL, token)
	secondCookie, secondLS := crossCheckAndStop(t, browserdriver.NewPlaywright(profile), checkURL)
	crossAssertEqual(t, "playwright->playwright (control)", token, firstCookie, firstLS, secondCookie, secondLS)
}
