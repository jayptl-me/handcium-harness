package setup

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	DefaultPort     = 9888
	DefaultSession  = "hands-http"
	ServiceLabel    = "me.jayptl.handcium-hands-http"
	SystemdUnitName = "handcium-hands-http.service"
	minTokenBytes   = 32
)

// Runner executes external CLI commands so unit tests can stub every edge case.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) (stdout, stderr string, err error)
	LookPath(name string) (string, error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	return out.String(), errb.String(), err
}

func (execRunner) LookPath(name string) (string, error) {
	return exec.LookPath(name)
}

// DefaultRunner uses the real OS PATH and exec.CommandContext.
func DefaultRunner() Runner { return execRunner{} }

// TailscaleState captures live Tailscale status without leaking secrets.
type TailscaleState struct {
	Installed      bool   `json:"installed"`
	Running        bool   `json:"running"`
	NeedsLogin     bool   `json:"needsLogin"`
	BackendState   string `json:"backendState"`
	DNSName        string `json:"dnsName"`
	FunnelActive   bool   `json:"funnelActive"`
	FunnelURL      string `json:"funnelURL"`
	VersionWarning bool   `json:"versionWarning"`
	Message        string `json:"message"`
	ActionURL      string `json:"actionURL,omitempty"`
}

// ProbeResult summarizes the Step 2 live system checklist.
type ProbeResult struct {
	OS              string         `json:"os"`
	Arch            string         `json:"arch"`
	ConfigWritable  bool           `json:"configWritable"`
	StateWritable   bool           `json:"stateWritable"`
	Port            int            `json:"port"`
	PortReused      bool           `json:"portReused"`
	TokenExists     bool           `json:"tokenExists"`
	Tailscale       TailscaleState `json:"tailscale"`
	CloudflaredPath string         `json:"cloudflaredPath,omitempty"`
	ExtensionHint   string         `json:"extensionHint,omitempty"`
}

// CheckStep is one row in the Step 5 live verification receipt.
type CheckStep struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Status int    `json:"status,omitempty"`
	Detail string `json:"detail"`
}

// Config is the wizard's chosen setup parameters.
type Config struct {
	SessionID  string `json:"sessionId"`
	CWD        string `json:"cwd"`
	Port       int    `json:"port"`
	Boxes      string `json:"boxes"`
	TunnelMode string `json:"tunnelMode"` // "tailscale" | "local"
	PublicURL  string `json:"publicURL"`
	TokenPath  string `json:"tokenPath"`
	BinaryPath string `json:"binaryPath"`
}

// DefaultTokenPath returns ~/.config/handcium-http-token.
func DefaultTokenPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "handcium-http-token")
}

// DefaultStateDir returns ~/.local/state/handcium-hands.
func DefaultStateDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "handcium-hands")
}

// ValidateCWD refuses empty, nonexistent, root, or bare home directory paths.
func ValidateCWD(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", fmt.Errorf("choose a project folder to share")
	}
	if strings.HasPrefix(p, "~/") || p == "~" {
		home, _ := os.UserHomeDir()
		if p == "~" {
			p = home
		} else {
			p = filepath.Join(home, p[2:])
		}
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("invalid folder path: %w", err)
	}
	clean := filepath.Clean(abs)
	if clean == "/" || (len(clean) <= 3 && strings.HasSuffix(clean, `:\`)) {
		return "", fmt.Errorf("refusing to share the entire filesystem root — pick a specific project folder")
	}
	home, _ := os.UserHomeDir()
	if home != "" && clean == filepath.Clean(home) {
		return "", fmt.Errorf("sharing your entire home folder is too broad — pick one project folder")
	}
	info, err := os.Stat(clean)
	if err != nil {
		return "", fmt.Errorf("folder does not exist: %s", clean)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("path is not a directory: %s", clean)
	}
	return clean, nil
}

// EnsureTokenFile creates a 32-byte CSPRNG hex token at path (0600) unless a
// valid token already exists and rotate is false.
func EnsureTokenFile(path string, rotate bool) (created bool, err error) {
	if !rotate {
		if b, rerr := os.ReadFile(path); rerr == nil && len(strings.TrimSpace(string(b))) >= 32 {
			return false, nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	buf := make([]byte, minTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return false, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(hex.EncodeToString(buf)+"\n"), 0o600); err != nil {
		return false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	return true, nil
}

// PickPort checks preferred (default 9888): reuses it if our own /healthz is
// already responding, otherwise finds the first free port in [preferred..preferred+12].
func PickPort(preferred int) (port int, reused bool) {
	if preferred <= 0 {
		preferred = DefaultPort
	}
	if isOwnHealthz(preferred) {
		return preferred, true
	}
	for p := preferred; p <= preferred+12; p++ {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err == nil {
			_ = ln.Close()
			return p, false
		}
	}
	return preferred, false
}

func isOwnHealthz(port int) bool {
	c := http.Client{Timeout: 800 * time.Millisecond}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var m map[string]any
	return json.NewDecoder(resp.Body).Decode(&m) == nil && m["ok"] == true
}

// ProbeTailscale inspects Tailscale installation, login state, DNSName, and
// active Funnel URL. Handles client/daemon version warnings without failing.
func ProbeTailscale(ctx context.Context, r Runner, port int) TailscaleState {
	if _, err := r.LookPath("tailscale"); err != nil {
		return TailscaleState{
			Installed: false,
			Message:   "Tailscale is not installed yet.",
			ActionURL: "https://tailscale.com/download",
		}
	}
	pctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	out, stderr, err := r.Run(pctx, "tailscale", "status", "--json")
	st := TailscaleState{Installed: true}
	if strings.Contains(stderr+out, "version") && strings.Contains(stderr+out, "!=") {
		st.VersionWarning = true
	}
	if err != nil && strings.TrimSpace(out) == "" {
		st.Message = "Tailscale daemon is not running yet. Open the Tailscale app (or run sudo brew services start tailscale)."
		return st
	}
	var parsed struct {
		BackendState string `json:"BackendState"`
		Self         struct {
			DNSName string `json:"DNSName"`
		} `json:"Self"`
	}
	if jerr := json.Unmarshal([]byte(out), &parsed); jerr != nil {
		st.Message = "Tailscale is installed, waiting for status."
		return st
	}
	st.BackendState = parsed.BackendState
	st.DNSName = strings.TrimSuffix(strings.TrimSpace(parsed.Self.DNSName), ".")
	switch parsed.BackendState {
	case "Running":
		st.Running = true
		if st.DNSName != "" {
			st.FunnelURL = "https://" + st.DNSName
		}
		st.Message = "Tailscale is connected and ready."
	case "NeedsLogin", "NoState", "Stopped":
		st.NeedsLogin = true
		st.Message = "Open Tailscale and sign in to your free account."
		st.ActionURL = "https://login.tailscale.com/"
	default:
		st.Message = fmt.Sprintf("Tailscale state: %s", parsed.BackendState)
	}

	if st.Running {
		fctx, fcancel := context.WithTimeout(ctx, 4*time.Second)
		defer fcancel()
		fout, _, ferr := r.Run(fctx, "tailscale", "funnel", "status")
		if ferr == nil && strings.Contains(fout, fmt.Sprintf(":%d", port)) && strings.Contains(strings.ToLower(fout), "funnel on") {
			st.FunnelActive = true
		}
	}
	return st
}

// EnableTailscaleFunnel starts `tailscale funnel --bg <port>` and turns common
// first-time errors (ACL disabled, MagicDNS off, login needed) into calm fixes.
func EnableTailscaleFunnel(ctx context.Context, r Runner, port int) (publicURL string, actionURL string, err error) {
	fctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, stderr, runErr := r.Run(fctx, "tailscale", "funnel", "--bg", fmt.Sprintf("%d", port))
	combined := out + "\n" + stderr
	low := strings.ToLower(combined)

	if runErr != nil {
		switch {
		case strings.Contains(low, "not enabled") && strings.Contains(low, "funnel"):
			return "", "https://login.tailscale.com/admin/acls", fmt.Errorf("Funnel isn't enabled on your tailnet yet — enable it once in Tailscale Admin ACLs, then click Re-check")
		case strings.Contains(low, "magicdns") || strings.Contains(low, "https certs"):
			return "", "https://login.tailscale.com/admin/dns", fmt.Errorf("Enable MagicDNS and HTTPS certificates in Tailscale DNS settings, then click Re-check")
		case strings.Contains(low, "needs login") || strings.Contains(low, "not logged in"):
			return "", "https://login.tailscale.com/", fmt.Errorf("Sign in to Tailscale first, then click Re-check")
		default:
			return "", "", fmt.Errorf("could not enable Tailscale Funnel: %s", strings.TrimSpace(firstNonEmpty(stderr, out, runErr.Error())))
		}
	}
	for _, tok := range strings.Fields(combined) {
		if strings.HasPrefix(tok, "https://") {
			return strings.TrimRight(tok, "/"), "", nil
		}
	}
	st := ProbeTailscale(ctx, r, port)
	if st.FunnelURL != "" {
		return st.FunnelURL, "", nil
	}
	return "", "", fmt.Errorf("Funnel started, but no https://*.ts.net URL was reported yet — run `tailscale funnel status`")
}

// Probe runs the full Step 2 live system check.
func Probe(ctx context.Context, r Runner, preferredPort int) ProbeResult {
	res := ProbeResult{
		OS:   runtime.GOOS,
		Arch: runtime.GOARCH,
	}
	cfgDir := filepath.Dir(DefaultTokenPath())
	if os.MkdirAll(cfgDir, 0o700) == nil {
		res.ConfigWritable = true
	}
	stateDir := DefaultStateDir()
	if os.MkdirAll(stateDir, 0o700) == nil {
		res.StateWritable = true
	}
	res.Port, res.PortReused = PickPort(preferredPort)
	if b, err := os.ReadFile(DefaultTokenPath()); err == nil && len(strings.TrimSpace(string(b))) >= 32 {
		res.TokenExists = true
	}
	res.Tailscale = ProbeTailscale(ctx, r, res.Port)
	if p, err := r.LookPath("cloudflared"); err == nil {
		res.CloudflaredPath = p
	}
	return res
}

// RenderLaunchAgent renders a valid macOS LaunchAgent plist for hands --http.
func RenderLaunchAgent(cfg Config) string {
	args := []string{
		cfg.BinaryPath, "hands",
		"--session", cfg.SessionID,
		"--cwd", cfg.CWD,
		"--http", fmt.Sprintf("127.0.0.1:%d", cfg.Port),
		"--token-file", cfg.TokenPath,
	}
	if cfg.PublicURL != "" {
		args = append(args, "--public-url", strings.TrimRight(cfg.PublicURL, "/"))
	}
	var argXML strings.Builder
	for _, a := range args {
		argXML.WriteString("\t\t<string>")
		argXML.WriteString(xmlEscape(a))
		argXML.WriteString("</string>\n")
	}
	home, _ := os.UserHomeDir()
	logPath := filepath.Join(home, "Library", "Logs", "handcium-hands-http", "run.log")
	envBlock := ""
	if strings.TrimSpace(cfg.Boxes) != "" {
		envBlock = fmt.Sprintf("\t<key>EnvironmentVariables</key>\n\t<dict>\n\t\t<key>HANDCIUM_BOXES</key>\n\t\t<string>%s</string>\n\t</dict>\n", xmlEscape(strings.TrimSpace(cfg.Boxes)))
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
%s	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProcessType</key>
	<string>Background</string>
	<key>ProgramArguments</key>
	<array>
%s	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>StandardErrorPath</key>
	<string>%s</string>
	<key>StandardOutPath</key>
	<string>%s</string>
	<key>ThrottleInterval</key>
	<integer>30</integer>
	<key>WorkingDirectory</key>
	<string>%s</string>
</dict>
</plist>
`, envBlock, ServiceLabel, argXML.String(), xmlEscape(logPath), xmlEscape(logPath), xmlEscape(home))
}

// RenderSystemdUnit renders a Linux systemd --user service unit for hands --http.
func RenderSystemdUnit(cfg Config) string {
	parts := []string{
		shellQuote(cfg.BinaryPath), "hands",
		"--session", shellQuote(cfg.SessionID),
		"--cwd", shellQuote(cfg.CWD),
		"--http", fmt.Sprintf("127.0.0.1:%d", cfg.Port),
		"--token-file", shellQuote(cfg.TokenPath),
	}
	if cfg.PublicURL != "" {
		parts = append(parts, "--public-url", shellQuote(strings.TrimRight(cfg.PublicURL, "/")))
	}
	envLine := ""
	if strings.TrimSpace(cfg.Boxes) != "" {
		envLine = fmt.Sprintf("Environment=HANDCIUM_BOXES=%s\n", strings.TrimSpace(cfg.Boxes))
	}
	return fmt.Sprintf(`[Unit]
Description=Handcium Hands Streamable HTTP MCP Server
After=network-online.target

[Service]
Type=simple
%sExecStart=%s
Restart=on-failure
RestartSec=10

[Install]
WantedBy=default.target
`, envLine, strings.Join(parts, " "))
}

// InstallService writes and (re)starts the OS background service.
func InstallService(ctx context.Context, r Runner, cfg Config) (string, error) {
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "darwin":
		plistPath := filepath.Join(home, "Library", "LaunchAgents", ServiceLabel+".plist")
		if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
			return "", err
		}
		if err := os.MkdirAll(filepath.Join(home, "Library", "Logs", "handcium-hands-http"), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(plistPath, []byte(RenderLaunchAgent(cfg)), 0o644); err != nil {
			return "", err
		}
		uid := fmt.Sprintf("%d", os.Getuid())
		_, _, _ = r.Run(ctx, "launchctl", "bootout", "gui/"+uid+"/"+ServiceLabel)
		if _, serr, err := r.Run(ctx, "launchctl", "bootstrap", "gui/"+uid, plistPath); err != nil {
			return plistPath, fmt.Errorf("launchctl bootstrap failed: %s", firstNonEmpty(serr, err.Error()))
		}
		return plistPath, nil
	case "linux":
		unitPath := filepath.Join(home, ".config", "systemd", "user", SystemdUnitName)
		if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(unitPath, []byte(RenderSystemdUnit(cfg)), 0o644); err != nil {
			return "", err
		}
		_, _, _ = r.Run(ctx, "systemctl", "--user", "daemon-reload")
		if _, serr, err := r.Run(ctx, "systemctl", "--user", "enable", "--now", SystemdUnitName); err != nil {
			return unitPath, fmt.Errorf("systemctl enable failed (is systemd --user running?): %s", firstNonEmpty(serr, err.Error()))
		}
		return unitPath, nil
	default:
		return "", fmt.Errorf("automatic background service install is not yet wired for %s — run `handcium-harness hands --http 127.0.0.1:%d` manually", runtime.GOOS, cfg.Port)
	}
}

// Uninstall removes the OS background service (never touches project files or tokens).
func Uninstall(ctx context.Context, r Runner, disableFunnel bool) []string {
	home, _ := os.UserHomeDir()
	var notes []string
	switch runtime.GOOS {
	case "darwin":
		uid := fmt.Sprintf("%d", os.Getuid())
		_, _, _ = r.Run(ctx, "launchctl", "bootout", "gui/"+uid+"/"+ServiceLabel)
		plistPath := filepath.Join(home, "Library", "LaunchAgents", ServiceLabel+".plist")
		if err := os.Remove(plistPath); err == nil {
			notes = append(notes, "Removed "+plistPath)
		}
	case "linux":
		_, _, _ = r.Run(ctx, "systemctl", "--user", "disable", "--now", SystemdUnitName)
		unitPath := filepath.Join(home, ".config", "systemd", "user", SystemdUnitName)
		if err := os.Remove(unitPath); err == nil {
			notes = append(notes, "Removed "+unitPath)
		}
	}
	if disableFunnel {
		_, _, _ = r.Run(ctx, "tailscale", "funnel", "--https=443", "off")
		notes = append(notes, "Disabled Tailscale Funnel on port 443")
	}
	return notes
}

// Verify runs the 4 real end-to-end checks against local and (optionally) public URLs.
func Verify(ctx context.Context, port int, publicURL, tokenPath string) []CheckStep {
	var steps []CheckStep
	c := &http.Client{Timeout: 8 * time.Second}
	localBase := fmt.Sprintf("http://127.0.0.1:%d", port)

	// 1. Local /healthz
	if resp, err := c.Get(localBase + "/healthz"); err == nil {
		_ = resp.Body.Close()
		steps = append(steps, CheckStep{Name: "Local server", OK: resp.StatusCode == 200, Status: resp.StatusCode, Detail: localBase + "/healthz"})
	} else {
		steps = append(steps, CheckStep{Name: "Local server", OK: false, Detail: err.Error()})
		return steps
	}

	if publicURL == "" {
		return steps
	}
	pub := strings.TrimRight(publicURL, "/")

	// 2. Public HTTPS /healthz
	if resp, err := c.Get(pub + "/healthz"); err == nil {
		_ = resp.Body.Close()
		steps = append(steps, CheckStep{Name: "Public HTTPS", OK: resp.StatusCode == 200, Status: resp.StatusCode, Detail: pub + "/healthz"})
	} else {
		steps = append(steps, CheckStep{Name: "Public HTTPS", OK: false, Detail: "HTTPS Funnel not reachable yet — check Wi-Fi, VPN, or Funnel ACL."})
		return steps
	}

	// 3. Unauth /mcp must refuse with 401
	reqU, _ := http.NewRequestWithContext(ctx, http.MethodPost, pub+"/mcp", strings.NewReader("{}"))
	reqU.Header.Set("Content-Type", "application/json")
	if resp, err := c.Do(reqU); err == nil {
		_ = resp.Body.Close()
		ok := resp.StatusCode == http.StatusUnauthorized && strings.Contains(resp.Header.Get("WWW-Authenticate"), "oauth-protected-resource")
		steps = append(steps, CheckStep{Name: "Auth gate", OK: ok, Status: resp.StatusCode, Detail: "Rejects unauthenticated requests & advertises OAuth 2.1"})
	} else {
		steps = append(steps, CheckStep{Name: "Auth gate", OK: false, Detail: err.Error()})
	}

	// 4. Authenticated /mcp initialize must return 200 + serverInfo
	tokBytes, err := os.ReadFile(tokenPath)
	if err != nil {
		steps = append(steps, CheckStep{Name: "MCP handshake", OK: false, Detail: "Could not read token file"})
		return steps
	}
	tok := strings.TrimSpace(string(tokBytes))
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"handcium-setup","version":"0.1.0"}}}`
	reqA, _ := http.NewRequestWithContext(ctx, http.MethodPost, pub+"/mcp", strings.NewReader(initBody))
	reqA.Header.Set("Authorization", "Bearer "+tok)
	reqA.Header.Set("Content-Type", "application/json")
	reqA.Header.Set("Accept", "application/json, text/event-stream")
	if resp, err := c.Do(reqA); err == nil {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		_ = resp.Body.Close()
		ok := resp.StatusCode == 200 && strings.Contains(buf.String(), `"serverInfo"`)
		steps = append(steps, CheckStep{Name: "MCP handshake", OK: ok, Status: resp.StatusCode, Detail: "Streamable HTTP initialize succeeded"})
	} else {
		steps = append(steps, CheckStep{Name: "MCP handshake", OK: false, Detail: err.Error()})
	}
	return steps
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return r.Replace(s)
}

func shellQuote(s string) string {
	if s == "" {
		return `""`
	}
	if !strings.ContainsAny(s, " \t\n'\"\\$") {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
