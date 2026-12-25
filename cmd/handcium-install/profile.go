package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"gopkg.in/yaml.v3"
)

// This is a bounded metadata-only projection of the public tunnel-client
// v0.0.23 profile format. It never resolves credentials or secret references,
// loads certificates, or invokes the client for this check. Profile selection
// and the full key allowlist follow pkg/runtimeconfig/{profile,file_config}.go:
// https://github.com/openai/tunnel-client/blob/v0.0.23/pkg/runtimeconfig/file_config.go
//
// Unrelated values stay as opaque yaml.Nodes so valid credential-bearing
// profiles do not require a duplicate full runtime loader. The client remains
// responsible for their complete validation if the safe precheck passes.
const maxTunnelProfileBytes = 1 << 20

var profileChannelName = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)

type tunnelProfileMetadata struct {
	ConfigVersion    *int      `yaml:"config_version"`
	CABundle         yaml.Node `yaml:"ca_bundle"`
	HTTPProxy        yaml.Node `yaml:"http_proxy"`
	ForwardRequestID yaml.Node `yaml:"forward_request_id"`
	ControlPlane     yaml.Node `yaml:"control_plane"`
	Log              yaml.Node `yaml:"log"`
	Tracing          yaml.Node `yaml:"tracing"`
	Health           yaml.Node `yaml:"health"`
	AdminUI          yaml.Node `yaml:"admin_ui"`
	Process          yaml.Node `yaml:"process"`
	Cloudflared      yaml.Node `yaml:"cloudflared"`
	MCP              struct {
		ServerURLs []struct {
			Channel    *string   `yaml:"channel"`
			URL        string    `yaml:"url"`
			UnixSocket *string   `yaml:"unix_socket"`
			HTTPProxy  yaml.Node `yaml:"http_proxy"`
			ClientCert yaml.Node `yaml:"client_cert"`
			ClientKey  yaml.Node `yaml:"client_key"`
		} `yaml:"server_urls"`
		Commands []struct {
			Channel *string `yaml:"channel"`
			Command string  `yaml:"command"`
		} `yaml:"commands"`
		HTTPProxy                        yaml.Node `yaml:"http_proxy"`
		ClientCert                       yaml.Node `yaml:"client_cert"`
		ClientKey                        yaml.Node `yaml:"client_key"`
		ExtraHeaders                     yaml.Node `yaml:"extra_headers"`
		DiscoveryExtraHeaders            yaml.Node `yaml:"discovery_extra_headers"`
		OAuthDiscovery                   yaml.Node `yaml:"oauth_discovery"`
		OAuthTrustedOrigins              yaml.Node `yaml:"oauth_trusted_origins"`
		StartupWaitTimeout               yaml.Node `yaml:"startup_wait_timeout"`
		StdioFailurePolicy               yaml.Node `yaml:"stdio_failure_policy"`
		StdioSendInitializedNotification yaml.Node `yaml:"stdio_send_initialized_notification"`
		ForwardTraceContext              yaml.Node `yaml:"forward_trace_context"`
		ConnectionMaxTTL                 yaml.Node `yaml:"connection_max_ttl"`
		MaxConcurrentRequests            yaml.Node `yaml:"max_concurrent_requests"`
	} `yaml:"mcp"`
	Harpoon yaml.Node `yaml:"harpoon"`
	Proxy   yaml.Node `yaml:"proxy"`
}

func checkSelectedProfile(profile string, environ []string) ([]string, error) {
	if value, present := profileEnvironment(environ, "MCP_SERVER_URL"); present && value != "" {
		// A nonempty environment value overrides all YAML server_urls entries,
		// and can therefore introduce an HTTP main. Explicitly empty values are
		// removed from the child and cannot do so.
		return nil, errHTTPBoundProfile
	}
	metadata, err := selectedProfileMetadata(profile, environ)
	if err != nil {
		return nil, err
	}
	if hasMainHTTPBinding(metadata) {
		return nil, errHTTPBoundProfile
	}
	// Explicit command flags replace the complete YAML command list, not only
	// its main entry. Carry forward literal non-main commands, then append the
	// scoped main command in startTunnel.
	return preservedStdioBindings(metadata)
}

func selectedProfileMetadata(profile string, environ []string) (*tunnelProfileMetadata, error) {
	dir, err := selectedProfileDirectory(environ)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("cannot open the selected existing tunnel-client profile %q; no session was opened", profile)
	}
	metadata, inspectErr := inspectSelectedProfile(root, profile)
	closeErr := root.Close()
	if inspectErr != nil {
		return nil, inspectErr
	}
	if closeErr != nil {
		return nil, errors.New("cannot finish reading the selected profile; no session was opened")
	}
	return metadata, nil
}

func selectedProfileDirectory(environ []string) (string, error) {
	var dir string
	if value, present := profileEnvironment(environ, "TUNNEL_CLIENT_PROFILE_DIR"); present && strings.TrimSpace(value) != "" {
		dir = value
	} else if value, present := profileEnvironment(environ, "XDG_CONFIG_HOME"); present && strings.TrimSpace(value) != "" {
		dir = filepath.Join(strings.TrimSpace(value), "tunnel-client")
	} else if value, present := profileEnvironment(environ, "HOME"); present && strings.TrimSpace(value) != "" {
		dir = filepath.Join(strings.TrimSpace(value), ".config", "tunnel-client")
	} else {
		configDir, err := os.UserConfigDir()
		if err != nil {
			return "", errors.New("cannot locate the selected profile's standard configuration directory; no session was opened")
		}
		dir = filepath.Join(configDir, "tunnel-client")
	}
	// Match the client's accepted explicit directory values, including ~.
	if dir == "~" || strings.HasPrefix(dir, "~/") {
		home, present := profileEnvironment(environ, "HOME")
		if !present || strings.TrimSpace(home) == "" {
			return "", errors.New("cannot locate the selected profile's configuration directory; no session was opened")
		}
		if dir == "~" {
			dir = home
		} else {
			dir = filepath.Join(home, dir[2:])
		}
	}
	return filepath.Clean(strings.TrimSpace(dir)), nil
}

func inspectSelectedProfile(root *os.Root, profile string) (*tunnelProfileMetadata, error) {
	// Named profiles resolve only to this .yaml file in v0.0.23. os.Root keeps
	// any relative symlink inside the selected directory; there is no .yml
	// fallback that could make this precheck inspect a different file.
	filename := profile + ".yaml"
	info, err := root.Stat(filename)
	if err != nil {
		return nil, fmt.Errorf("cannot read the selected existing tunnel-client profile %q; no session was opened", profile)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("the selected tunnel-client profile %q is not a regular file; no session was opened", profile)
	}
	file, err := root.OpenFile(filename, os.O_RDONLY|profileNonblock, 0)
	if err != nil {
		return nil, errors.New("cannot read the selected profile for its MCP-transport precheck; no session was opened")
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() {
		return nil, errors.New("the selected profile is not a readable regular file; no session was opened")
	}
	if opened.Size() < 1 || opened.Size() > maxTunnelProfileBytes {
		return nil, errors.New("the selected profile is empty or exceeds the 1 MiB precheck limit; no session was opened")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxTunnelProfileBytes+1))
	if err != nil || len(data) > maxTunnelProfileBytes {
		return nil, errors.New("the selected profile could not be read within the 1 MiB precheck limit; no session was opened")
	}
	var metadata tunnelProfileMetadata
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&metadata); err != nil {
		return nil, errors.New("the selected profile's MCP metadata is missing or malformed; no session was opened")
	}
	// Fail closed on multiple documents rather than reproduce the legacy
	// first-document-only behavior and risk inspecting a different projection.
	var trailing yaml.Node
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, errors.New("the selected profile has more than one YAML document; no session was opened")
	}
	if metadata.ConfigVersion != nil && *metadata.ConfigVersion != 1 && *metadata.ConfigVersion != 2 {
		return nil, errors.New("the selected profile has an unsupported configuration version; no session was opened")
	}
	return &metadata, nil
}

func hasMainHTTPBinding(profile *tunnelProfileMetadata) bool {
	for _, binding := range profile.MCP.ServerURLs {
		// The entry denotes HTTP transport even if its required URL is missing:
		// absence of a URL is a validation error, not a stdio declaration.
		if isMainChannel(binding.Channel) {
			return true
		}
	}
	return false
}

func preservedStdioBindings(profile *tunnelProfileMetadata) ([]string, error) {
	var bindings []string
	for _, binding := range profile.MCP.Commands {
		if isMainChannel(binding.Channel) {
			continue
		}
		channel := strings.ToLower(strings.TrimSpace(*binding.Channel))
		command := strings.TrimSpace(binding.Command)
		if !profileChannelName.MatchString(channel) || command == "" || strings.ContainsAny(command, "\r\n") {
			return nil, errors.New("the selected profile has a malformed stdio command binding; no session was opened")
		}
		lower := strings.ToLower(command)
		if strings.HasPrefix(lower, "env:") || strings.HasPrefix(lower, "file:") {
			return nil, errors.New("the selected profile contains an indirectly referenced non-main stdio command; the installer cannot preserve it without resolving it: no configuration was changed and no session was opened")
		}
		// The channel-first form keeps every literal character in the client's
		// command value, including commas or a trailing ,channel= fragment.
		bindings = append(bindings, "channel="+channel+",command="+command)
	}
	return bindings, nil
}

func isMainChannel(channel *string) bool {
	// Match types.Channel.Canonical/NormalizeChannel in the public v0.0.23.
	return channel == nil || strings.TrimSpace(*channel) == "" || strings.EqualFold(strings.TrimSpace(*channel), "main")
}

func profileEnvironment(environ []string, name string) (string, bool) {
	value, present := "", false
	// Match the parent-to-child environment replacement behavior: the last
	// duplicate wins. On Windows environment names are case-insensitive.
	for _, item := range environ {
		key, candidate, ok := strings.Cut(item, "=")
		if ok && (key == name || runtime.GOOS == "windows" && strings.EqualFold(key, name)) {
			value, present = candidate, true
		}
	}
	return value, present
}
