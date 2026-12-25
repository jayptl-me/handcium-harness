package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jayptl-me/handcium-harness/internal/sessiondeadline"
)

var profileName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
var errHTTPBoundProfile = errors.New("an existing HTTP-bound MCP main is unsupported: no profile or credential was read, no configuration was changed, and no remote session was opened; choose an existing stdio-compatible profile with no HTTP-bound MCP main")
var errProfileDeclarationRequired = errors.New("existing profiles are refused until their binding is explicitly declared: use --stdio-profile only for an existing profile with no HTTP-bound MCP main; no profile was read and no remote session was opened")
var hostName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

type tunnelSettings struct {
	profile      string
	project      string
	minutes      int
	lifetime     time.Duration
	write        bool
	httpBound    bool
	stdioProfile bool
	aliases      []string
}

type tunnelDeps struct {
	command     func(context.Context, string, ...string) *exec.Cmd
	makeTempDir func(string, string) (string, error)
	now         func() time.Time
	environ     []string
	stdout      io.Writer
	stderr      io.Writer
	waitDelay   time.Duration
}

func defaultTunnelDeps() tunnelDeps {
	return tunnelDeps{
		command: exec.CommandContext, makeTempDir: os.MkdirTemp, now: time.Now,
		environ: os.Environ(), stdout: os.Stdout, stderr: os.Stderr, waitDelay: 3 * time.Second,
	}
}

func runTunnel(parent context.Context, root string, args []string) error {
	fs := flag.NewFlagSet("Handcium timed tunnel", flag.ContinueOnError)
	profile := fs.String("profile", "", "existing OpenAI tunnel-client profile")
	project := fs.String("project", "", "project folder to share with this connector")
	minutes := fs.Int("minutes", 15, "session length (1–60 minutes)")
	write := fs.Bool("write", false, "permit writes inside the selected project")
	boxes := fs.String("boxes", "", "optional comma-separated existing SSH aliases")
	httpBound := fs.Bool("http-bound", false, "the selected profile has an HTTP-bound MCP main; this installer will reject it before connecting")
	stdioProfile := fs.Bool("stdio-profile", false, "required: certify that the selected existing profile has no HTTP-bound MCP main")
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
	if *httpBound {
		return errHTTPBoundProfile
	}
	if !*stdioProfile {
		return errProfileDeclarationRequired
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
	return startTunnel(parent, root, tunnelSettings{
		profile: *profile, project: projectRoot, minutes: *minutes,
		lifetime: time.Duration(*minutes) * time.Minute, write: *write, httpBound: *httpBound,
		stdioProfile: *stdioProfile, aliases: aliases,
	}, defaultTunnelDeps())
}

func startTunnel(parent context.Context, root string, settings tunnelSettings, deps tunnelDeps) error {
	if settings.httpBound {
		return errHTTPBoundProfile
	}
	if !settings.stdioProfile {
		return errProfileDeclarationRequired
	}
	if !profileName.MatchString(settings.profile) || settings.project == "" ||
		settings.minutes < 1 || settings.minutes > 60 || settings.lifetime <= 0 {
		return errors.New("a profile, project and positive bounded session duration are required")
	}
	if deps.command == nil || deps.makeTempDir == nil || deps.now == nil {
		return errors.New("connector test dependencies are incomplete")
	}
	if deps.stdout == nil {
		deps.stdout = io.Discard
	}
	if deps.stderr == nil {
		deps.stderr = io.Discard
	}
	if deps.waitDelay <= 0 {
		deps.waitDelay = 3 * time.Second
	}
	state, err := deps.makeTempDir("", "handcium-timed-session-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(state)
	session := filepath.Base(state)
	command, err := tunnelBinding(binary(root, "handcium-harness"), settings.project, session)
	if err != nil {
		return err
	}
	deadline := deps.now().Add(settings.lifetime)
	ctx, cancel := sessiondeadline.Context(parent, deadline)
	defer cancel()
	env := scopedSessionEnvironment(deps.environ, []string{
		"HANDCIUM_ROOTS=" + settings.project,
		"HANDCIUM_HANDS_MODE=safe",
		"HANDCIUM_STATE_PATH=" + filepath.Join(state, "state.json"),
		"HANDCIUM_ALLOW_PATH=" + filepath.Join(state, "allow.json"),
		"HANDCIUM_RELATED_PATH=" + filepath.Join(state, "related.json"),
		"HANDCIUM_REQUESTS_DIR=" + filepath.Join(state, "requests"),
		"HANDCIUM_STEPS_DIR=" + filepath.Join(state, "steps"),
		"HANDCIUM_BOXES=" + strings.Join(settings.aliases, ","),
		"HANDCIUM_SESSION_DEADLINE=" + deadline.UTC().Format(time.RFC3339Nano),
	})
	if settings.write || len(settings.aliases) > 0 {
		grantArgs := []string{"hands", "allow", "--session", session, "--cwd", settings.project, "--minutes", strconv.Itoa(settings.minutes)}
		if settings.write {
			grantArgs = append(grantArgs, "--write")
		}
		if len(settings.aliases) > 0 {
			grantArgs = append(grantArgs, "--run")
		}
		grant := deps.command(ctx, binary(root, "handcium-harness"), grantArgs...)
		grant.Env = append(grant.Env, env...)
		grant.Dir = state
		grant.Stdout, grant.Stderr = deps.stdout, deps.stderr
		if err := grant.Run(); err != nil {
			return fmt.Errorf("cannot grant the requested session access: %w", err)
		}
	}
	cmd := deps.command(ctx, binary(root, "tunnel-client"), "run", "--profile", settings.profile,
		"--health.listen-addr", "127.0.0.1:0", "--mcp.command", command)
	cmd.Dir = state
	cmd.Env = append(cmd.Env, env...)
	configureTunnelProcess(cmd)
	cmd.WaitDelay = deps.waitDelay
	cmd.Stdout, cmd.Stderr = deps.stdout, deps.stderr
	fmt.Fprintf(deps.stdout, "Starting the connector for %s until %s. Press Ctrl+C to stop.\n", settings.project, deadline.Format(time.RFC1123))
	runErr := cmd.Run()
	// Ending a session always tears down its whole process group, including
	// when the connector exited first or a deadline required the kill fallback.
	killTunnelProcessTree(cmd)
	if runErr != nil && ctx.Err() == nil {
		return fmt.Errorf("tunnel stopped unexpectedly: %w", runErr)
	}
	fmt.Fprintln(deps.stdout, "Tunnel is off.")
	return nil
}

func scopedSessionEnvironment(base, overrides []string) []string {
	reserved := make(map[string]bool)
	for _, suffix := range []string{
		"ROOTS", "HANDS_MODE", "STATE_PATH", "ALLOW_PATH", "RELATED_PATH",
		"REQUESTS_DIR", "STEPS_DIR", "BOXES", "SESSION_DEADLINE", "SESSION_ID", "CWD",
	} {
		reserved["HANDCIUM_"+suffix] = true
		reserved["DIA_"+suffix] = true
	}
	env := make([]string, 0, len(base)+len(overrides)*2)
	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		if reserved[key] {
			continue
		}
		env = append(env, entry)
	}
	for _, entry := range overrides {
		key, value, _ := strings.Cut(entry, "=")
		env = append(env, entry)
		// A present legacy variable can shadow its Handcium equivalent,
		// including when empty. Pin legacy consumers to the same narrowed scope.
		if suffix, ok := strings.CutPrefix(key, "HANDCIUM_"); ok && reserved["DIA_"+suffix] {
			env = append(env, "DIA_"+suffix+"="+value)
		}
	}
	return env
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
	if filepath.Dir(dir) == dir || (home != "" && err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))) {
		return "", fmt.Errorf("choose a project folder narrower than your home directory")
	}
	return dir, nil
}

func boxAliases(value string) ([]string, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	seen := make(map[string]bool)
	var names []string
	for _, raw := range strings.Split(value, ",") {
		name := strings.TrimSpace(raw)
		if !hostName.MatchString(name) {
			return nil, fmt.Errorf("invalid SSH alias %q", name)
		}
		if !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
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
