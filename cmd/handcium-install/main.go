package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
)

const usage = `Handcium Setup
  Open this app                    Start guided setup
  --install                        Install for this user (headless)
  --destination DIRECTORY          Choose an isolated install folder
  tunnel --profile NAME --project DIR --minutes N --stdio-profile
                                  Connect a verified stdio-only existing ChatGPT profile
                                  for 1–60 minutes; remote access is always off initially
`

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "Handcium:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	root, err := defaultInstallRoot()
	if err != nil {
		return err
	}
	if len(args) > 0 && args[0] == "tunnel" {
		return runTunnel(ctx, root, args[1:])
	}
	fs := flag.NewFlagSet("Handcium Setup", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(fs.Output(), usage) }
	headless := fs.Bool("install", false, "install without opening a browser")
	noOpen := fs.Bool("no-open", false, "print the local setup URL")
	fs.StringVar(&root, "destination", root, "installation directory")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return err
	}
	if *headless {
		result, err := install(ctx, root)
		if result.Location != "" {
			fmt.Printf("Handcium files: %s\n%s", result.Location, result.Setup)
			fmt.Printf("\nBrowser extension folder: %s\n", result.Extension)
		}
		if err != nil {
			return err
		}
		fmt.Printf("Installed to %s\nTunnel is off.\n", result.Location)
		return nil
	}
	if runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" && !*noOpen {
		return fmt.Errorf("no desktop session found; run with --install for headless setup")
	}
	return serveInstaller(ctx, root, !*noOpen)
}
