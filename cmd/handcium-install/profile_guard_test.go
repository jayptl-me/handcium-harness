package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type recordingFakeClient struct {
	calls int
	args  []string
}

func (fake *recordingFakeClient) command(ctx context.Context, name string, args ...string) *exec.Cmd {
	fake.calls++
	fake.args = append([]string{name}, args...)
	return exec.CommandContext(ctx, name, args...)
}

func writeSyntheticProfile(t *testing.T, name, metadata string) (home string, environ []string) {
	t.Helper()
	home = t.TempDir()
	writeSyntheticProfileAt(t, home, name, metadata)
	return home, []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
}

func writeSyntheticProfileAt(t *testing.T, home, name, metadata string) {
	t.Helper()
	root := filepath.Join(home, ".config", "tunnel-client")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, name+".yaml"), []byte(metadata), 0o600); err != nil {
		t.Fatal(err)
	}
}

const syntheticHTTPProfile = `config_version: 1
control_plane:
  base_url: "https://synthetic.invalid"
  api_key: "env:HANDCIUM_SYNTHETIC_ONLY_NOT_A_CREDENTIAL"
mcp:
  server_urls:
    - channel: main
      url: "https://synthetic.invalid/mcp"
      client_key: "env:SYNTHETIC_METADATA_MUST_NOT_BE_RESOLVED"
  commands:
    - channel: tools
      command: "synthetic-tool --only-testing"
`

// Metadata shape of the public v0.0.23 sample_mcp_stdio_local.yaml template.
// The referenced API key and command are exclusively synthetic fixture values.
const syntheticStandardStdioProfile = `config_version: 1
control_plane:
  base_url: "https://synthetic.invalid"
  api_key: "env:HANDCIUM_SYNTHETIC_ONLY_NOT_A_CREDENTIAL"
mcp:
  commands:
    - channel: main
      command: "synthetic-original-command"
`

func refusedProfileDeps(t *testing.T) (tunnelDeps, *recordingFakeClient) {
	t.Helper()
	fake := &recordingFakeClient{}
	deps := tunnelDeps{
		command: fake.command,
		makeTempDir: func(string, string) (string, error) {
			t.Fatal("must not create a session for a rejected profile")
			return "", nil
		},
		now: time.Now,
	}
	return deps, fake
}

func TestHTTPProfileIsRejectedBeforeAnyChild(t *testing.T) {
	home, environ := writeSyntheticProfile(t, "existing-chatgpt", syntheticHTTPProfile)
	deps, fake := refusedProfileDeps(t)
	deps.environ = environ
	before := syntheticHTTPProfile
	err := startTunnel(context.Background(), t.TempDir(), tunnelSettings{
		profile: "existing-chatgpt", project: t.TempDir(), minutes: 1, lifetime: time.Minute,
	}, deps)
	if !errors.Is(err, errHTTPBoundProfile) {
		t.Fatal("selected HTTP profile was not rejected before process creation")
	}
	if fake.calls != 0 {
		t.Fatalf("HTTP profile invoked the recording fake client %d times", fake.calls)
	}
	if strings.Contains(err.Error(), "synthetic.invalid") || strings.Contains(err.Error(), "SYNTHETIC") {
		t.Fatal("profile error disclosed endpoint or credential-field content")
	}
	got, err := os.ReadFile(filepath.Join(home, ".config", "tunnel-client", "existing-chatgpt.yaml"))
	if err != nil || string(got) != before {
		t.Fatal("profile precheck modified the selected profile")
	}
}

func TestStdioProfileReplacesExistingMainInRecordingClient(t *testing.T) {
	_, environ := writeSyntheticProfile(t, "existing-chatgpt", syntheticStandardStdioProfile)
	fake := &recordingFakeClient{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	base := t.TempDir()
	root := filepath.Join(base, "bundle")
	project := filepath.Join(base, "project")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	err := startTunnel(ctx, root, tunnelSettings{
		profile: "existing-chatgpt", project: project, minutes: 1, lifetime: time.Minute,
	}, tunnelDeps{
		command: fake.command, makeTempDir: os.MkdirTemp,
		now: time.Now, environ: append(environ, "MCP_COMMAND=synthetic-original"),
	})
	if err != nil {
		t.Fatalf("normal stdio profile was not preserved: %v", err)
	}
	if fake.calls != 1 {
		t.Fatalf("stdio recording client invocations = %d, want one", fake.calls)
	}
	if len(fake.args) < 7 || fake.args[len(fake.args)-1] == "synthetic-original-command" ||
		!strings.Contains(fake.args[len(fake.args)-1], binary("", "handcium-harness")+"\" hands --session ") ||
		!strings.HasSuffix(fake.args[len(fake.args)-1], ",channel=main") {
		t.Fatalf("existing stdio main was not replaced with the scoped command binding: %q", fake.args)
	}
}

func TestAmbientHTTPBindingIsRejectedBeforeAnyChild(t *testing.T) {
	_, environ := writeSyntheticProfile(t, "existing-chatgpt", syntheticStandardStdioProfile)
	deps, fake := refusedProfileDeps(t)
	deps.environ = append(environ, "MCP_COMMAND=synthetic-declared-stdio", "MCP_SERVER_URL=https://synthetic.invalid/mcp")
	if err := startTunnel(context.Background(), t.TempDir(), tunnelSettings{
		profile: "existing-chatgpt", project: t.TempDir(), minutes: 1, lifetime: time.Minute,
	}, deps); !errors.Is(err, errHTTPBoundProfile) || fake.calls != 0 {
		t.Fatalf("ambient HTTP binding was not rejected before a child: calls=%d", fake.calls)
	}
}

func TestProfileMetadataPreflightBoundsAndOpaqueErrors(t *testing.T) {
	tests := []struct {
		name, contents string
	}{
		{name: "missing"},
		{name: "malformed", contents: "mcp: [\n"},
		{name: "oversized", contents: "mcp:\n  commands: []\n# " + strings.Repeat("synthetic-nonsecret-padding", maxTunnelProfileBytes/20)},
		{name: "unexpected-field", contents: "mcp:\n  server_url: synthetic HTTP binding under an unknown schema\n"},
		{name: "default-main-http", contents: "mcp:\n  server_urls:\n    - url: https://synthetic.invalid\n"},
		{name: "unix-main-http", contents: "mcp:\n  server_urls:\n    - channel: MAIN\n      unix_socket: synthetic.sock\n"},
		{name: "multiple-documents", contents: syntheticStandardStdioProfile + "---\n" + syntheticHTTPProfile},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			if test.name != "missing" {
				writeSyntheticProfileAt(t, home, "existing-chatgpt", test.contents)
			}
			deps, fake := refusedProfileDeps(t)
			deps.environ = []string{"HOME=" + home}
			err := startTunnel(context.Background(), t.TempDir(), tunnelSettings{
				profile: "existing-chatgpt", project: t.TempDir(), minutes: 1, lifetime: time.Minute,
			}, deps)
			if err == nil || fake.calls != 0 {
				t.Fatalf("invalid effective profile reached client or returned nil: calls=%d", fake.calls)
			}
			if strings.Contains(err.Error(), "synthetic.invalid") {
				t.Fatal("preflight leaked an endpoint into its error")
			}
		})
	}
}

func TestSelectedProfileHonorsDirectoryEnvironmentAndClientNameLimit(t *testing.T) {
	config := t.TempDir()
	name := strings.Repeat("n", 128)
	profileDir := filepath.Join(config, "explicit-profiles")
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, name+".yaml"), []byte(syntheticStandardStdioProfile), 0o600); err != nil {
		t.Fatal(err)
	}
	// TUNNEL_CLIENT_PROFILE is deliberately not used: the explicit --profile
	// flag wins, exactly as it will when the client actually starts.
	if _, err := checkSelectedProfile(name, []string{
		"TUNNEL_CLIENT_PROFILE=something-else",
		"HOME=" + t.TempDir(), "TUNNEL_CLIENT_PROFILE_DIR=" + profileDir,
	}); err != nil {
		t.Fatalf("effective stdio profile selection was not preserved: %v", err)
	}
}

func TestProfileBindingsArePreservedAndReferencesAreNotResolved(t *testing.T) {
	home := t.TempDir()
	profile := strings.Replace(syntheticStandardStdioProfile,
		`      command: "synthetic-original-command"`,
		"      command: env:MUST_NOT_BE_RESOLVED_BY_PRECHECK\n    - channel: Tools\n      command: \"synthetic-tool --only-testing\"", 1)
	writeSyntheticProfileAt(t, home, "existing-chatgpt", profile)
	bindings, err := checkSelectedProfile("existing-chatgpt", []string{"HOME=" + home})
	if err != nil || len(bindings) != 1 || bindings[0] != "channel=tools,command=synthetic-tool --only-testing" {
		t.Fatalf("literal non-main stdio binding was not preserved: %q, %v", bindings, err)
	}

	indirect := strings.Replace(profile, "synthetic-tool --only-testing", "env:MUST_NOT_BE_RESOLVED_BY_PRECHECK", 1)
	writeSyntheticProfileAt(t, home, "existing-chatgpt", indirect)
	deps, fake := refusedProfileDeps(t)
	deps.environ = []string{"HOME=" + home, "MUST_NOT_BE_RESOLVED_BY_PRECHECK=synthetic-command-must-not-be-read"}
	err = startTunnel(context.Background(), t.TempDir(), tunnelSettings{
		profile: "existing-chatgpt", project: t.TempDir(), minutes: 1, lifetime: time.Minute,
	}, deps)
	if err == nil || fake.calls != 0 || strings.Contains(err.Error(), "MUST_NOT_BE_RESOLVED") || strings.Contains(err.Error(), "synthetic-command") {
		t.Fatalf("indirect command was resolved or reached a child: %v, calls=%d", err, fake.calls)
	}
}

func TestEmptyScopedHTTPBindingDoesNotRejectStandardStdio(t *testing.T) {
	home := t.TempDir()
	writeSyntheticProfileAt(t, home, "existing-chatgpt", syntheticStandardStdioProfile)
	if _, err := checkSelectedProfile("existing-chatgpt", []string{"HOME=" + home, "MCP_SERVER_URL="}); err != nil {
		t.Fatalf("empty scoped HTTP variable changed a stdio profile: %v", err)
	}
}

func TestChildEnvironmentPinsExplicitCommandAndScrubbedHTTPBinding(t *testing.T) {
	env := scopedSessionEnvironment([]string{
		"MCP_SERVER_URL=https://synthetic.invalid", "MCP_COMMAND=synthetic-original",
	}, []string{"MCP_COMMAND=synthetic-scoped"})
	if value, present := profileEnvironment(env, "MCP_SERVER_URL"); present || value != "" {
		t.Fatal("ambient MCP server URL reached connector environment")
	}
	if value, present := profileEnvironment(env, "MCP_COMMAND"); !present || value != "synthetic-scoped" {
		t.Fatal("scoped stdio command environment was not pinned")
	}
}
