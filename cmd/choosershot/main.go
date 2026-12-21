// choosershot renders light AND dark PNG screenshots of a single-file
// HTML page with headless rod/Chromium (same launcher pattern as
// internal/browserdriver/rod.go: explicit temp --user-data-dir, NoSandbox).
//
// Theme is set two ways so the shot is right even if one path is ignored:
//   - CDP Emulation.setEmulatedMedia prefers-color-scheme = light|dark
//     (then reload, so @media (prefers-color-scheme:dark) re-evaluates);
//   - for dark, documentElement[data-theme="dark"] (the page's own
//     unconditional dark selector); for light, the attribute is removed.
//
// Screenshot is CDP Page.captureScreenshot (format png,
// captureBeyondViewport) over a 900x1500 emulated viewport, so the whole
// page is in frame. Run it on the VM (RUN-SCREENSHOTS-ON-VM.sh), never
// on the Mac.
//
// Usage:
//
//	go run ./cmd/choosershot [-html design/page.html]
//	    [-out-light design/page-light.png] [-out-dark design/page-dark.png]
//	    [-width 900] [-height 1500]
package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "EXIT=choosershot rc=1 err=%v\n", err)
		os.Exit(1)
	}
}

func run() error {
	htmlPath := flag.String("html", "design/2026-12-11-browser-chooser.html", "page to render")
	outLight := flag.String("out-light", "design/2026-12-11-browser-chooser-light.png", "light PNG output")
	outDark := flag.String("out-dark", "design/2026-12-11-browser-chooser-dark.png", "dark PNG output")
	width := flag.Int("width", 900, "viewport width")
	height := flag.Int("height", 1500, "viewport height")
	flag.Parse()

	absHTML, err := filepath.Abs(*htmlPath)
	if err != nil {
		return fmt.Errorf("html path: %w", err)
	}
	if _, err := os.Stat(absHTML); err != nil {
		return fmt.Errorf("html file: %w", err)
	}
	fileURL := "file://" + filepath.ToSlash(absHTML)

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	profile, err := os.MkdirTemp("", "choosershot-profile-*")
	if err != nil {
		return fmt.Errorf("profile dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(profile) }()

	l := launcher.New()
	l.UserDataDir(profile)
	l.Headless(true)
	l.NoSandbox(true)
	l.Context(ctx)
	url, err := l.Launch()
	if err != nil {
		return fmt.Errorf("rod launch: %w", err)
	}
	defer l.Kill()

	browser := rod.New().NoDefaultDevice().ControlURL(url)
	if err := browser.Connect(); err != nil {
		return fmt.Errorf("rod connect: %w", err)
	}
	defer func() { _ = browser.Close() }()

	for _, shot := range []struct{ theme, out string }{
		{"light", *outLight},
		{"dark", *outDark},
	} {
		png, err := screenshot(ctx, browser, fileURL, shot.theme, *width, *height)
		if err != nil {
			return fmt.Errorf("%s shot: %w", shot.theme, err)
		}
		if len(png) == 0 {
			return fmt.Errorf("%s shot: empty PNG", shot.theme)
		}
		if dir := filepath.Dir(shot.out); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("%s shot mkdir: %w", shot.theme, err)
			}
		}
		if err := os.WriteFile(shot.out, png, 0o644); err != nil {
			return fmt.Errorf("%s shot write: %w", shot.theme, err)
		}
		fmt.Printf("WROTE theme=%s path=%s bytes=%d sha256=%x\n", shot.theme, shot.out, len(png), sha256.Sum256(png))
	}
	return nil
}

func screenshot(ctx context.Context, browser *rod.Browser, fileURL, theme string, width, height int) ([]byte, error) {
	page, err := browser.Context(ctx).Page(proto.TargetCreateTarget{URL: fileURL})
	if err != nil {
		return nil, fmt.Errorf("open page: %w", err)
	}
	defer func() { _ = page.Close() }()
	if err := page.Context(ctx).WaitLoad(); err != nil {
		return nil, fmt.Errorf("waitload: %w", err)
	}

	call := func(method string, params map[string]any) ([]byte, error) {
		return page.Context(ctx).Call(ctx, string(page.SessionID), method, params)
	}
	if _, err := call("Emulation.setDeviceMetricsOverride", map[string]any{
		"width": width, "height": height, "deviceScaleFactor": 1, "mobile": false,
	}); err != nil {
		return nil, fmt.Errorf("setDeviceMetricsOverride: %w", err)
	}
	if _, err := call("Emulation.setEmulatedMedia", map[string]any{
		"media": "prefers-color-scheme",
		"features": []any{
			map[string]any{"name": "prefers-color-scheme", "value": theme},
		},
	}); err != nil {
		return nil, fmt.Errorf("setEmulatedMedia(%s): %w", theme, err)
	}

	// Reload so the media query re-evaluates under the emulated scheme.
	if err := page.Context(ctx).Reload(); err != nil {
		return nil, fmt.Errorf("reload: %w", err)
	}
	if err := page.Context(ctx).WaitLoad(); err != nil {
		return nil, fmt.Errorf("waitload after reload: %w", err)
	}

	// Belt and suspenders via the page's own [data-theme] selectors.
	attrJS := "() => (document.documentElement.removeAttribute('data-theme'))"
	if theme == "dark" {
		attrJS = "() => (document.documentElement.setAttribute('data-theme', 'dark'))"
	}
	if _, err := page.Context(ctx).Eval(attrJS); err != nil {
		return nil, fmt.Errorf("set data-theme: %w", err)
	}
	// Report what the page itself sees, so a wrong emulation cannot pass silently.
	res, err := page.Context(ctx).Eval("() => (String(window.matchMedia('(prefers-color-scheme: dark)').matches))")
	if err != nil {
		return nil, fmt.Errorf("matchMedia eval: %w", err)
	}
	fmt.Printf("theme=%s prefersDark=%s\n", theme, res.Value.Str())

	time.Sleep(500 * time.Millisecond)

	raw, err := call("Page.captureScreenshot", map[string]any{
		"format": "png", "captureBeyondViewport": true, "fromSurface": true,
	})
	if err != nil {
		return nil, fmt.Errorf("Page.captureScreenshot: %w", err)
	}
	// rod's Page.Call returns the CDP result member itself (measured:
	// {"data":"…"}); accept a nested result.data too, in case the
	// envelope shape differs.
	var reply map[string]any
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, fmt.Errorf("screenshot reply parse: %w (raw=%s)", err, truncate(raw, 200))
	}
	dataStr, _ := reply["data"].(string)
	if dataStr == "" {
		result, _ := reply["result"].(map[string]any)
		dataStr, _ = result["data"].(string)
	}
	if dataStr == "" {
		return nil, fmt.Errorf("screenshot reply has no result.data (raw=%s)", truncate(raw, 200))
	}
	png, err := base64.StdEncoding.DecodeString(dataStr)
	if err != nil {
		return nil, fmt.Errorf("screenshot base64 decode: %w", err)
	}
	return png, nil
}

func truncate(b []byte, n int) string {
	s := string(b)
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}
