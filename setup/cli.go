package setup

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"
)

func funnelChoice(answer string) (enable bool, valid bool) {
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true, true
	case "", "n", "no":
		return false, true
	default:
		return false, false
	}
}

func chooseFunnelMode(in *bufio.Reader) (string, error) {
	for {
		fmt.Print("Enable free Tailscale Funnel HTTPS? [y/N]: ")
		answer, readErr := in.ReadString('\n')
		enable, valid := funnelChoice(answer)
		if valid {
			if enable {
				return "tailscale", nil
			}
			return "local", nil
		}
		if readErr != nil {
			return "local", fmt.Errorf("choose y or n (the default is local only)")
		}
		fmt.Println("Please answer y or n. Remote access stays off on Enter.")
	}
}

// RunCLI runs a minimal interactive setup flow for SSH/headless environments.
func RunCLI(ctx context.Context, r Runner, preferredPort int) error {
	in := bufio.NewReader(os.Stdin)
	fmt.Println("Handcium Setup (CLI mode)")
	p := Probe(ctx, r, preferredPort)
	fmt.Printf("• System: %s/%s · Port: %d", p.OS, p.Arch, p.Port)
	if p.PortReused {
		fmt.Print(" (reusing running Handcium)")
	}
	fmt.Println()
	fmt.Printf("• Tailscale: %s\n", p.Tailscale.Message)

	defCWD, _ := os.Getwd()
	fmt.Printf("\nProject folder [%s]: ", defCWD)
	rawCWD, _ := in.ReadString('\n')
	rawCWD = strings.TrimSpace(rawCWD)
	if rawCWD == "" {
		rawCWD = defCWD
	}
	cwd, err := ValidateCWD(rawCWD)
	if err != nil {
		return err
	}

	mode := "local"
	pubURL := ""
	if p.Tailscale.Running {
		mode, err = chooseFunnelMode(in)
		if err != nil {
			return err
		}
	}
	if mode == "local" {
		if err := requireLocalOnly(p.Tailscale, p.Port); err != nil {
			return err
		}
	}

	tokPath := DefaultTokenPath()
	created, err := EnsureTokenFile(tokPath, false)
	if err != nil {
		return err
	}
	if created {
		fmt.Println("• Created auth token at", tokPath, "(0600)")
	} else {
		fmt.Println("• Reusing existing auth token at", tokPath)
	}

	if mode == "tailscale" {
		u, actionURL, ferr := EnableTailscaleFunnel(ctx, r, p.Port)
		if ferr != nil {
			if actionURL != "" {
				return fmt.Errorf("%w\n  Open: %s", ferr, actionURL)
			}
			return ferr
		}
		pubURL = u
		fmt.Println("• Tailscale Funnel active:", pubURL+"/mcp")
	}

	exe, err := os.Executable()
	if err != nil {
		exe = "handcium-harness"
	}
	svcPath, err := InstallService(ctx, r, Config{
		SessionID:  DefaultSession,
		CWD:        cwd,
		Port:       p.Port,
		Boxes:      os.Getenv("HANDCIUM_BOXES"),
		TunnelMode: mode,
		PublicURL:  pubURL,
		TokenPath:  tokPath,
		BinaryPath: exe,
	})
	if err != nil {
		return err
	}
	fmt.Println("• Background service installed:", svcPath)

	fmt.Println("\nVerification:")
	failed := false
	for _, s := range Verify(ctx, p.Port, pubURL, tokPath) {
		mark := "PASS"
		if !s.OK {
			mark = "FAIL"
			failed = true
		}
		fmt.Printf("  [%s] %s: %s\n", mark, s.Name, s.Detail)
	}
	if failed {
		return fmt.Errorf("setup verification failed; resolve the failed checks before using Handcium")
	}
	if pubURL != "" {
		fmt.Printf("\nPaste into Claude.ai or Mistral Le Chat:\n  %s/mcp\n", strings.TrimRight(pubURL, "/"))
	}
	return nil
}
