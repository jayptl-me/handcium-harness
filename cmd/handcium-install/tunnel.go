package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var profileName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
var hostName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

func runTunnel(parent context.Context, root string, args []string) error {
	fs := flag.NewFlagSet("Handcium timed tunnel", flag.ContinueOnError)
	profile := fs.String("profile", "", "existing OpenAI tunnel-client profile")
	project := fs.String("project", "", "project folder to share with this connector")
	minutes := fs.Int("minutes", 15, "session length (1–60 minutes)")
	write := fs.Bool("write", false, "permit writes inside the selected project")
	boxes := fs.String("boxes", "", "optional comma-separated existing SSH aliases")
	fs.StringVar(&root, "destination", root, "Handcium installation directory")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 || !profileName.MatchString(*profile) || *project == "" || *minutes < 1 || *minutes > 60 {
		return fmt.Errorf("set --profile, --project and a duration between 1 and 60 minutes")
	}
	aliases, err := boxAliases(*boxes)
	if err != nil {
		return err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return err
	}
	if err := validateBundle(root); err != nil {
		return err
	}
	projectRoot, err := checkedProject(*project)
	if err != nil {
		return err
	}
	state, err := os.MkdirTemp("", "handcium-timed-session-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(state)
	session := filepath.Base(state)
	command, err := tunnelBinding(binary(root, "handcium-harness"), projectRoot, session)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(time.Duration(*minutes) * time.Minute)
	ctx, cancel := sessionContext(parent, deadline)
	defer cancel()
	env := append(os.Environ(),
		"HANDCIUM_ROOTS="+projectRoot, "HANDCIUM_HANDS_MODE=safe",
		"HANDCIUM_STATE_PATH="+filepath.Join(state, "state.json"),
		"HANDCIUM_ALLOW_PATH="+filepath.Join(state, "allow.json"),
		"HANDCIUM_RELATED_PATH="+filepath.Join(state, "related.json"),
		"HANDCIUM_REQUESTS_DIR="+filepath.Join(state, "requests"),
		"HANDCIUM_BOXES="+strings.Join(aliases, ","),
		"HANDCIUM_SESSION_DEADLINE="+deadline.UTC().Format(time.RFC3339Nano),
	)
	if *write || len(aliases) > 0 {
		grantArgs := []string{"hands", "allow", "--session", session, "--cwd", projectRoot, "--minutes", strconv.Itoa(*minutes)}
		if *write {
			grantArgs = append(grantArgs, "--write")
		}
		if len(aliases) > 0 {
			grantArgs = append(grantArgs, "--run")
		}
		grant := exec.CommandContext(ctx, binary(root, "handcium-harness"), grantArgs...)
		grant.Env = env
		if err := grant.Run(); err != nil {
			return fmt.Errorf("cannot grant the requested session access: %w", err)
		}
	}
	cmd := exec.CommandContext(ctx, binary(root, "tunnel-client"), "run", "--profile", *profile,
		"--health.listen-addr", "127.0.0.1:0", "--mcp.command", command)
	cmd.Dir = state
	cmd.Env = env
	cmd.Cancel = func() error {
		if runtime.GOOS == "windows" {
			return cmd.Process.Kill()
		}
		return cmd.Process.Signal(syscall.Signal(15))
	}
	cmd.WaitDelay = 3 * time.Second
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	fmt.Printf("Starting the connector for %s until %s. Press Ctrl+C to stop.\n", projectRoot, deadline.Format(time.RFC1123))
	if err := cmd.Run(); err != nil && ctx.Err() == nil {
		return fmt.Errorf("tunnel stopped unexpectedly: %w", err)
	}
	fmt.Println("Tunnel is off.")
	return nil
}

func sessionContext(parent context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	// Use a wall-clock deadline. The periodic comparison also closes the
	// session after a machine sleeps through the expiration time.
	ctx, cancel := context.WithDeadline(parent, deadline.Round(0))
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-tick.C:
				if !now.Before(deadline.Round(0)) {
					cancel()
					return
				}
			}
		}
	}()
	return ctx, cancel
}

func checkedProject(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	dir, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return "", fmt.Errorf("choose an existing project directory")
	}
	home, _ := os.UserHomeDir()
	home, _ = filepath.EvalSymlinks(home)
	rel, err := filepath.Rel(dir, home)
	if filepath.Dir(dir) == dir || (err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))) {
		return "", fmt.Errorf("choose a project folder narrower than your home directory")
	}
	return dir, nil
}

func boxAliases(value string) ([]string, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	var names []string
	for _, raw := range strings.Split(value, ",") {
		name := strings.TrimSpace(raw)
		if !hostName.MatchString(name) {
			return nil, fmt.Errorf("invalid SSH alias %q", name)
		}
		names = append(names, name)
	}
	return names, nil
}

func tunnelBinding(harness, project, session string) (string, error) {
	harness, project = filepath.ToSlash(harness), filepath.ToSlash(project)
	for _, item := range []string{harness, project} {
		if strings.ContainsAny(item, ",\r\n\t\x00\"\\$`") {
			return "", fmt.Errorf("the selected location contains a character unsupported by the tunnel command")
		}
	}
	return fmt.Sprintf(`command="%s" hands --session %s --cwd "%s",channel=main`, harness, session, project), nil
}
