package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/jayptl-me/handcium-harness/setup"
)

func runSetup(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var cli, noOpen, uninstall, disableFunnel bool
	var port int
	fs.BoolVar(&cli, "cli", false, "run minimal interactive CLI wizard (for SSH / headless)")
	fs.BoolVar(&noOpen, "no-open", false, "do not auto-open the browser")
	fs.BoolVar(&uninstall, "uninstall", false, "remove the background service")
	fs.BoolVar(&disableFunnel, "disable-funnel", false, "with --uninstall, also turn off Tailscale Funnel on port 443")
	fs.IntVar(&port, "port", setup.DefaultPort, "preferred loopback HTTP port")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "handcium-harness setup: %v\nusage: handcium-harness setup [--cli] [--no-open] [--port 9888] [--uninstall]\n", err)
		return 2
	}
	r := setup.DefaultRunner()
	if uninstall {
		notes := setup.Uninstall(ctx, r, disableFunnel)
		if len(notes) == 0 {
			fmt.Println("Nothing to remove.")
			return 0
		}
		for _, n := range notes {
			fmt.Println("•", n)
		}
		return 0
	}
	if cli {
		if err := setup.RunCLI(ctx, r, port); err != nil {
			fmt.Fprintf(os.Stderr, "setup failed: %v\n", err)
			return 1
		}
		return 0
	}
	if err := setup.ServeWizard(ctx, r, port, !noOpen); err != nil {
		fmt.Fprintf(os.Stderr, "setup failed: %v\n", err)
		return 1
	}
	return 0
}
