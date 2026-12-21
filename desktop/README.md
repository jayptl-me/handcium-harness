# Handcium Desktop

Lightweight cross-OS native desktop wrapper (**Wails v2**) using each OS's built-in webview (WKWebView on macOS, WebView2 on Windows, WebKitGTK on Linux) — zero Electron, zero bundled Chromium.

It mounts the exact same `setup.NewWizardHandler` UI and API used by `handcium-harness setup`. The main `handcium-harness` CLI stays 100% pure Go with zero CGO.

## Build

```bash
go install github.com/wailsapp/wails/v2/cmd/wails@v2.10.1
go mod tidy
wails build -clean
```

Tagged releases (`v*`) build macOS, Linux, and Windows binaries automatically via `.github/workflows/release.yml`.
