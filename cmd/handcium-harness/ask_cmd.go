package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/jayptl-me/handcium-harness/ask"
	"github.com/jayptl-me/handcium-harness/internal/lease"
	"github.com/jayptl-me/handcium-harness/sites"
	"github.com/jayptl-me/handcium-harness/turn"
)

// How `ask` ended, for the program that called it.
const (
	askFailed = 1
	askUsage  = 2
	askLimit  = 4 // another account may be free
	askLeft   = 5 // the answer may be there, but the chat could not be deleted
)

const askLongest = 20000

// runAsk reads one question from in, asks it in a new chat and deletes that chat.
// The answer goes to out, everything else to errOut.
func runAsk(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("ask", flag.ContinueOnError)
	fs.SetOutput(errOut)
	limit := fs.Float64("seconds", 240, "the longest wait for the answer")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		fmt.Fprintln(errOut, "usage: handcium-harness ask [--seconds 240] < question")
		return askUsage
	}
	data, err := io.ReadAll(io.LimitReader(in, askLongest+1))
	question := strings.TrimSpace(string(data))
	if err != nil || question == "" || len(data) > askLongest {
		fmt.Fprintf(errOut, "one question on standard input, 1 to %d bytes\n", askLongest)
		return askUsage
	}
	// A closed terminal or a gone parent ends the question, not the clean-up.
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGHUP)
	defer stop()
	log := func(format string, a ...any) { fmt.Fprintf(errOut, "[ask] "+format+"\n", a...) }
	turn.StateFile = statePathOf()
	ensureBridge()
	site, err := sites.Get("chatgpt")
	if err != nil {
		log("%v", err)
		return askFailed
	}
	got, err := ask.Run(ctx, ask.Options{
		Driver: driverWrap{owner: lease.NewAgentID()}, Site: site, Profile: strings.TrimSpace(os.Getenv("HANDCIUM_TARGET_PROFILE")),
		Question: question, Notes: filepath.Join(filepath.Dir(statePathOf()), "ask"), LimitS: *limit, Log: log, Alive: alive,
	})
	if got.Text != "" {
		fmt.Fprintln(out, got.Text)
		log("answered by %s", orUnknown(got.Model))
	}
	switch {
	case err == nil:
		return 0
	case errors.Is(err, ask.ErrLeft):
		log("%v", err)
		return askLeft
	case errors.Is(err, ask.ErrLimit):
		log("%v", err)
		return askLimit
	}
	log("%v", err)
	return askFailed
}

func orUnknown(s string) string {
	if s == "" {
		return "a model the page did not name"
	}
	return s
}

// alive says whether the run that wrote a note may still be at work.
func alive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil || pid <= 0 {
		return false
	}
	return runtime.GOOS == "windows" || p.Signal(syscall.Signal(0)) == nil
}
