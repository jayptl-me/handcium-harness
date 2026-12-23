# Handcium Desktop

A small desktop window around the same setup page as `handcium-harness setup`. It is built
with Wails and uses the web view that comes with your system.

```bash
go install github.com/wailsapp/wails/v2/cmd/wails@v2.17.4
wails build -clean
```

On a recent Linux, install `libgtk-3-dev` and `libwebkit2gtk-4.1-dev` first, and add
`-tags webkit2_41` to the build command.

Version tags build it for macOS, Linux and Windows.
