// HANDCIUM HARNESS: standalone CLI for AI web-chat agents, computer-access
// MCP tools (hands), and adaptive model discovery.
//
//	handcium-harness agent    ACP agent over stdio
//	handcium-harness hands    MCP tools server (files, shell, git)
//	handcium-harness models   inspect/refresh discovered site models
//	handcium-harness setup    guided setup wizard (browser UI or --cli)
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jayptl-me/handcium-harness/hands"
	"github.com/jayptl-me/handcium-harness/internal/lease"
	"github.com/jayptl-me/handcium-harness/internal/sessiondeadline"
)

var subcommands = map[string]bool{
	"agent":  true,
	"hands":  true,
	"models": true,
	"setup":  true,
	"web":    true,
}

func main() {
	os.Exit(run(os.Args))
}

const usageFmt = "usage: %s [agent|hands|models|setup|web]\n"

func run(argv []string) int {
	if len(argv) == 0 {
		fmt.Fprintf(os.Stderr, usageFmt, "handcium-harness")
		return 2
	}
	prog := strings.TrimSuffix(filepath.Base(argv[0]), ".exe")
	args := argv[1:]
	cmd := ""
	if len(args) > 0 && subcommands[args[0]] {
		cmd = args[0]
		args = args[1:]
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	defer lease.RunExit()
	switch cmd {
	case "agent":
		if err := runAgent(ctx); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	case "hands":
		sessionCtx, cancel, err := boundedHandsContext(ctx, os.Getenv("HANDCIUM_SESSION_DEADLINE"))
		if err != nil {
			fmt.Fprintf(os.Stderr, "handcium-harness hands: %v\n", err)
			return 2
		}
		defer cancel()
		return runHands(sessionCtx, args)
	case "models":
		return runModels(args)
	case "setup":
		return runSetup(ctx, args)
	case "web":
		return runWeb(ctx, args)
	default:
		fmt.Fprintf(os.Stderr, usageFmt, prog)
		return 2
	}
}

func boundedHandsContext(parent context.Context, raw string) (context.Context, context.CancelFunc, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return parent, func() {}, nil
	}
	deadline, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid session deadline")
	}
	ctx, cancel := sessiondeadline.Context(parent, deadline)
	return ctx, cancel, nil
}

var (
	serveHands     = hands.Serve
	serveHandsHTTP = hands.ServeHTTP
)

func runHands(ctx context.Context, args []string) int {
	if len(args) > 0 && args[0] == "allow" {
		return hands.AllowMain(ctx, args[1:])
	}
	fs := flag.NewFlagSet("hands", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var sessionID, cwd, httpAddr, tokenFile, publicURL string
	fs.StringVar(&sessionID, "session", "", "session ID to bind this hands server to")
	fs.StringVar(&cwd, "cwd", "", "project directory to bind this hands server to")
	fs.StringVar(&httpAddr, "http", "", "optional loopback listen address for Streamable HTTP MCP (e.g. 127.0.0.1:9888)")
	fs.StringVar(&tokenFile, "token-file", "", "file containing the Bearer token / OAuth passphrase for --http")
	fs.StringVar(&publicURL, "public-url", "", "optional public HTTPS origin (e.g. Tailscale Funnel URL) for OAuth metadata")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "handcium-harness hands: %v\nusage: handcium-harness hands --session <id> --cwd <dir> [--http 127.0.0.1:9888 --token-file <path> --public-url <url>]\n", err)
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "handcium-harness hands: unexpected arguments: %s\nusage: handcium-harness hands --session <id> --cwd <dir> [--http 127.0.0.1:9888 --token-file <path> --public-url <url>]\n", strings.Join(fs.Args(), " "))
		return 2
	}
	if strings.TrimSpace(sessionID) == "" {
		sessionID = os.Getenv("HANDCIUM_SESSION_ID")
	}
	if strings.TrimSpace(cwd) == "" {
		cwd = os.Getenv("HANDCIUM_CWD")
	}
	cfg, err := hands.ResolveServerConfig(sessionID, cwd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "handcium-harness hands: %v\n", err)
		return 2
	}
	if strings.TrimSpace(httpAddr) != "" {
		token := os.Getenv("HANDCIUM_HTTP_TOKEN")
		if strings.TrimSpace(tokenFile) != "" {
			var terr error
			token, terr = hands.ReadTokenFile(tokenFile)
			if terr != nil {
				fmt.Fprintf(os.Stderr, "handcium-harness hands: %v\n", terr)
				return 2
			}
		}
		if err := serveHandsHTTP(ctx, cfg, hands.HTTPConfig{
			Addr:      httpAddr,
			Token:     token,
			PublicURL: publicURL,
		}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if err := serveHands(ctx, cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
