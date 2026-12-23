// Package bridgecommand holds the bridge transport rules ported from
// bridge_command.py: the bridge answers only on this machine, no proxy ever
// sees its token, and one tool call yields exactly one command type, always
// taken from the tool name.
//
// Bridge payloads stay map[string]any because the wire is the extension's JSON.
package bridgecommand

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// LoopbackHosts are the only hosts the bridge URL may name.
var LoopbackHosts = map[string]bool{
	"127.0.0.1": true,
	"::1":       true,
	"localhost": true,
}

// HostOf returns the lowercased host in rawURL, or "" when there is not one.
//
// A bare IPv6 literal (http://::1) is read by hand, exactly as Python's
// urllib does: [::1]:9777 between brackets, ::1 unchanged, host:port up to
// the colon.
func HostOf(rawURL string) string {
	_, netloc := splitSchemeNetloc(rawURL)
	host := netloc
	if i := strings.LastIndex(host, "@"); i >= 0 {
		host = host[i+1:]
	}
	if strings.HasPrefix(host, "[") {
		end := strings.Index(host, "]")
		if end < 0 {
			return ""
		}
		return strings.ToLower(host[1:end])
	}
	if strings.Count(host, ":") > 1 {
		return strings.ToLower(host)
	}
	if i := strings.Index(host, ":"); i >= 0 {
		host = host[:i]
	}
	return strings.ToLower(host)
}

func splitSchemeNetloc(raw string) (scheme, netloc string) {
	rest := raw
	if i := strings.Index(rest, "://"); i >= 0 {
		scheme = strings.ToLower(rest[:i])
		rest = rest[i+3:]
	} else if strings.HasPrefix(rest, "//") {
		rest = rest[2:]
	} else {
		// No authority: urlsplit reports scheme only (http:foo), no netloc.
		if i := strings.Index(rest, ":"); i >= 0 {
			head := rest[:i]
			if head != "" && !strings.ContainsAny(head, "/?#") {
				scheme = strings.ToLower(head)
			}
		}
		return scheme, ""
	}
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	return scheme, rest
}

// IsLoopbackHTTP reports whether rawURL is a plain http URL on a loopback host.
func IsLoopbackHTTP(rawURL string) bool {
	scheme, _ := splitSchemeNetloc(rawURL)
	return scheme == "http" && LoopbackHosts[HostOf(rawURL)]
}

// URLRefusal returns "" when rawURL is this machine's bridge over plain
// http, else the one sentence saying why not. Nothing was sent in that case.
func URLRefusal(rawURL string) string {
	if IsLoopbackHTTP(rawURL) {
		return ""
	}
	return fmt.Sprintf("the bridge url %s is refused: the bridge answers only on this machine, over plain "+
		"http at 127.0.0.1, ::1 or localhost, and every command carries this process's token, "+
		"so nothing was sent.", pyRepr(rawURL))
}

// BridgeURLRefusal mirrors the Python name bridge_url_refusal.
func BridgeURLRefusal(rawURL string) string { return URLRefusal(rawURL) }

// RefuseRedirect refuses all HTTP redirects so the bridge token is never
// forwarded to a redirect target.
func RefuseRedirect(req *http.Request, via []*http.Request) error {
	return errors.New("bridge client refused HTTP redirect")
}

// Client returns an HTTP client with no proxy and no redirects, so http_proxy
// and HTTP 3xx responses can never be handed a request carrying the bridge token.
func Client() *http.Client {
	return &http.Client{
		Transport:     &http.Transport{Proxy: nil},
		CheckRedirect: RefuseRedirect,
	}
}

// ClientWithTimeout returns a no-proxy HTTP client with an explicit timeout.
func ClientWithTimeout(timeout time.Duration) *http.Client {
	c := Client()
	c.Timeout = timeout
	return c
}

// NeverStarted reports whether response is the bridge's proof that a timed-out
// command never started (started: false, withdrawn: true, not ok), so re-sending
// once cannot execute it twice.
func NeverStarted(response map[string]any) bool {
	if ok, _ := response["ok"].(bool); ok {
		return false
	}
	errText, _ := response["error"].(string)
	started, hasStarted := response["started"].(bool)
	withdrawn, _ := response["withdrawn"].(bool)
	return strings.Contains(errText, "timeout waiting for extension") &&
		hasStarted && !started && withdrawn
}

// WalkUp walks upward from start until it finds an entry named name, returning
// the containing directory and full entry path.
func WalkUp(start, name string) (dir, filePath string, ok bool) {
	dir = start
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	for {
		cand := filepath.Join(dir, name)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return dir, cand, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", "", false
		}
		dir = parent
	}
}

// WalkUpFile walks upward from start and returns the full path to the first
// entry named name.
func WalkUpFile(start, name string) (string, bool) {
	_, filePath, ok := WalkUp(start, name)
	return filePath, ok
}

// WalkUpDir walks upward from start and returns the first directory containing
// an entry named name.
func WalkUpDir(start, name string) (string, bool) {
	dir, _, ok := WalkUp(start, name)
	return dir, ok
}

// HealthStatus classifies the outcome of a /health probe.
type HealthStatus int

const (
	HealthOK HealthStatus = iota
	HealthUnreachable
	HealthUnreadable
)

// HealthProbe is the typed result of ProbeHealth.
type HealthProbe struct {
	Status     HealthStatus
	Data       map[string]any
	StatusCode int
	Err        error
}

// ProbeHealth fetches healthURL with client (defaulting to Client() when nil),
// optionally attaching an x-bridge-token header, decodes a JSON object with
// json.UseNumber(), and reports a typed outcome.
func ProbeHealth(ctx context.Context, client *http.Client, healthURL string, token ...string) HealthProbe {
	if ctx == nil {
		ctx = context.Background()
	}
	if client == nil {
		client = Client()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
	if err != nil {
		return HealthProbe{Status: HealthUnreachable, Err: err}
	}
	if len(token) > 0 && token[0] != "" {
		SetTokenHeader(req, token[0])
	}
	resp, err := client.Do(req)
	if err != nil {
		return HealthProbe{Status: HealthUnreachable, Err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return HealthProbe{
			Status:     HealthUnreadable,
			StatusCode: resp.StatusCode,
			Err:        fmt.Errorf("HTTP %d", resp.StatusCode),
		}
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return HealthProbe{Status: HealthUnreadable, StatusCode: resp.StatusCode, Err: err}
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return HealthProbe{Status: HealthUnreadable, StatusCode: resp.StatusCode, Err: io.EOF}
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return HealthProbe{Status: HealthUnreadable, StatusCode: resp.StatusCode, Err: err}
	}
	m, ok := parsed.(map[string]any)
	if !ok {
		return HealthProbe{
			Status:     HealthUnreadable,
			StatusCode: resp.StatusCode,
			Err:        fmt.Errorf("expected JSON object, got %T", parsed),
		}
	}
	return HealthProbe{Status: HealthOK, Data: m, StatusCode: resp.StatusCode}
}

// DefaultBridgeURL is the loopback URL the local bridge listens on by default.
const DefaultBridgeURL = "http://127.0.0.1:9777"

// BridgeURL returns the first non-empty value among envVars, or DefaultBridgeURL.
func BridgeURL(envVars ...string) string {
	for _, env := range envVars {
		if v := os.Getenv(env); v != "" {
			return v
		}
	}
	return DefaultBridgeURL
}

// DefaultTokenFile is the filename used to store the local bridge token.
const DefaultTokenFile = ".bridge-token"

// TokenPathOptions controls how TokenPath locates the bridge token file.
type TokenPathOptions struct {
	// EnvVars are checked in order; the first non-empty value wins.
	EnvVars []string
	// WalkUp enables walking upward from the working directory and then the
	// executable's directory via WalkUpFile to locate DefaultTokenFile.
	WalkUp bool
	// Fallback is returned when no env var is set and WalkUp does not find a
	// file. When empty, TokenPath falls back to filepath.Abs(DefaultTokenFile)
	// (or DefaultTokenFile if Abs fails).
	Fallback string
}

// TokenPath locates the bridge token file according to opts.
func TokenPath(opts TokenPathOptions) string {
	for _, env := range opts.EnvVars {
		if v := os.Getenv(env); v != "" {
			return v
		}
	}
	if opts.WalkUp {
		if cwd, err := os.Getwd(); err == nil {
			if found, ok := WalkUpFile(cwd, DefaultTokenFile); ok {
				return found
			}
		}
		if exe, err := os.Executable(); err == nil {
			if found, ok := WalkUpFile(filepath.Dir(exe), DefaultTokenFile); ok {
				return found
			}
		}
	}
	if opts.Fallback != "" {
		return opts.Fallback
	}
	if abs, err := filepath.Abs(DefaultTokenFile); err == nil {
		return abs
	}
	return DefaultTokenFile
}

// ReadTokenFile reads and trims the bridge token stored at path using
// os.OpenRoot on the parent directory and root.ReadFile on the base filename.
func ReadTokenFile(path string) (string, error) {
	if path == "" {
		return "", os.ErrNotExist
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(filepath.Dir(abs))
	if err != nil {
		return "", err
	}
	defer root.Close()
	data, err := root.ReadFile(filepath.Base(abs))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// TokenHeader is the header every bridge command carries.
const TokenHeader = "x-bridge-token"

// SetTokenHeader puts the bridge token on req.
func SetTokenHeader(req *http.Request, token string) {
	if req != nil {
		req.Header.Set(TokenHeader, token)
	}
}

// NewRequestWithToken builds a JSON bridge request carrying the token.
func NewRequestWithToken(method, rawURL string, body io.Reader, token string) (*http.Request, error) {
	req, err := http.NewRequest(method, rawURL, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	SetTokenHeader(req, token)
	return req, nil
}

// BuildCommand returns the bridge command for one tool call, or (nil, why).
//
// A caller may not choose the command type. A type equal to the tool's own
// name is dropped as a harmless duplicate; any other value is refused
// outright. Callers' timeout is dropped too, except for wait_for, whose
// timeout is its own page wait.
func BuildCommand(name string, args map[string]any, allowed map[string]bool) (map[string]any, string) {
	if !allowed[name] {
		return nil, "unknown tool: " + name
	}
	arguments := make(map[string]any, len(args))
	for k, v := range args {
		arguments[k] = v
	}
	claimed, claimedSet := arguments["type"]
	delete(arguments, "type")
	if name != "wait_for" {
		delete(arguments, "timeout")
	}
	if claimedSet && claimed != nil {
		if s, ok := claimed.(string); !ok || s != name {
			return nil, fmt.Sprintf("a tool call may not set its own command type: %s asked the bridge to run "+
				"%s. The type comes from the tool name, so nothing ran.", name, pyReprAny(claimed))
		}
	}
	cmd := make(map[string]any, len(arguments)+1)
	cmd["type"] = name
	for k, v := range arguments {
		cmd[k] = v
	}
	return cmd, ""
}

// ReloadTypes holds the command type that reloads the extension.
var ReloadTypes = map[string]bool{"reload_extension": true}

// CarriesReload reports whether cmd is a reload, or a batch carrying one at
// any depth (bounded, because a caller can nest batches).
func CarriesReload(cmd map[string]any) bool { return carriesReload(cmd, 0) }

func carriesReload(cmd map[string]any, depth int) bool {
	if cmd == nil || depth > 4 {
		return false
	}
	kind := pythonStr(cmd["type"])
	if ReloadTypes[kind] {
		return true
	}
	if kind == "batch" {
		if cmds, ok := cmd["cmds"].([]any); ok {
			for _, step := range cmds {
				if m, ok := step.(map[string]any); ok && carriesReload(m, depth+1) {
					return true
				}
			}
		}
	}
	return false
}

const reloadRefusalTail = " Wait until /health shows inflight 0 and retry, or pass force:true if you mean to interrupt it. " +
	"If /health also shows inflight_oldest_seconds above 0 for a minute, that command is dead: pass force:true."

// ReloadRefusal explains why a reload must not be queued now, or "".
func ReloadRefusal(cmd map[string]any, inflight int, force bool) string {
	if !CarriesReload(cmd) || inflight <= 0 || force {
		return ""
	}
	return fmt.Sprintf("the browser is still running %d command(s), so a reload now can leave it silent.%s",
		inflight, reloadRefusalTail)
}

// PollDiagnosis returns one sentence when the extension is polling with a
// token the bridge refuses, else "". It fires only while the extension is
// not polling well: a refusal before a Reload is history, not state.
func PollDiagnosis(health map[string]any) string {
	if health == nil {
		return ""
	}
	refused := intValue(health["refused_polls"])
	if refused <= 0 {
		return ""
	}
	ago, isNum := numValue(health["last_refused_seconds_ago"])
	if !isNum || ago > 120 {
		return ""
	}
	if !truthy(health["refused_since_poll"]) {
		return ""
	}
	last, lastIsNum := numValue(health["last_poll_seconds_ago"])
	if intValue(health["pollers"]) > 0 && (!lastIsNum || last <= 30) {
		return ""
	}
	return fmt.Sprintf("the extension is polling with a token the bridge refuses "+
		"(%d poll(s), last %.0fs ago), so either its extension/bridge-token.txt is "+
		"out of date, or your browser is closed. If it is open, run handcium rotate-token --apply "+
		"(it writes both sides), then Reload the extension in chrome://extensions.", refused, ago)
}

// LeaseTTLSeconds is how long a server process may go unheard before its
// tabs are swept (600 s). Strictly older expires; exactly on it survives.
const LeaseTTLSeconds = 600.0

// LeaseTTL is LeaseTTLSeconds as a duration.
const LeaseTTL = 600 * time.Second

// TouchLease records that agent was alive at now (seconds) and hands the
// same map back. An empty agent is not a lease.
func TouchLease(leases map[string]float64, agent string, now float64) map[string]float64 {
	if leases == nil {
		leases = map[string]float64{}
	}
	if agent != "" {
		leases[agent] = now
	}
	return leases
}

// ExpiredLeases lists agents idle longer than the TTL, oldest first.
func ExpiredLeases(leases map[string]float64, now float64) []string {
	return ExpiredLeasesTTL(leases, now, LeaseTTLSeconds)
}

// ExpiredLeasesTTL is ExpiredLeases with an explicit TTL in seconds.
func ExpiredLeasesTTL(leases map[string]float64, now, ttl float64) []string {
	var gone []string
	for agent, t := range leases {
		if now-t > ttl {
			gone = append(gone, agent)
		}
	}
	sortByLeaseAge(gone, leases)
	return gone
}

func sortByLeaseAge(agents []string, leases map[string]float64) {
	for i := 1; i < len(agents); i++ {
		for j := i; j > 0; j-- {
			a, b := agents[j-1], agents[j]
			if leases[b] < leases[a] || (leases[b] == leases[a] && b < a) {
				agents[j-1], agents[j] = b, a
			} else {
				break
			}
		}
	}
}

// TokenRepair is the one repair sentence every surface shows on a token
// refusal, so the MCP server, the CLI and the extension cannot drift apart.
const TokenRepair = "The bridge and the extension hold different tokens: write both copies with " +
	"handcium rotate-token --apply, then Reload the extension in " +
	"chrome://extensions; a bridge started before the token changed needs a restart."

// TokenRefusal returns said with the repair appended once. Idempotent.
func TokenRefusal(said string) string {
	said = strings.TrimSpace(said)
	if strings.Contains(said, "hold different tokens") {
		return said
	}
	if said != "" && !strings.HasSuffix(said, ".") && !strings.HasSuffix(said, "!") &&
		!strings.HasSuffix(said, "?") && !strings.HasSuffix(said, ";") {
		said += "."
	}
	return strings.TrimSpace(said + " " + TokenRepair)
}

// UnconfirmedRefusal is the one line a caller gets when the bridge answered
// with a refusal of its own but no scoped receipt: the bridge's reason first,
// then the do-not-replay guard. A bad token, host or origin (403) and a reload
// the bridge must not queue (409) are written without a scopedProtocol, so a
// receipt check that ran first would replace the real reason with "missing
// receipt" and leave the person guessing. It returns "" when the reply carries
// no reason, so the caller keeps its own missing-receipt text.
func UnconfirmedRefusal(reply map[string]any) string {
	if reply == nil {
		return ""
	}
	if ok, typed := reply["ok"].(bool); !typed || ok {
		return ""
	}
	said := strings.TrimSpace(pythonStr(reply["error"]))
	if code := strings.TrimSpace(pythonStr(reply["code"])); code != "" {
		if said == "" {
			said = code
		} else {
			said = code + ": " + said
		}
	}
	if said == "" {
		return ""
	}
	return strings.TrimRight(said, ".") + "; do not replay"
}

func numValue(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case uint64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case bool:
		if n {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

func intValue(v any) int {
	f, ok := numValue(v)
	if !ok {
		return 0
	}
	return int(f)
}

func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	}
	if f, ok := numValue(v); ok {
		return f != 0
	}
	return true
}

func pythonStr(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	}
	return fmt.Sprint(v)
}

// pyRepr renders s as Python's repr would, so refusal sentences match.
func pyRepr(s string) string {
	quote := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, "\"") {
		quote = '"'
	}
	var b strings.Builder
	b.WriteByte(quote)
	for _, r := range s {
		switch {
		case r == rune(quote):
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\\':
			b.WriteString("\\\\")
		case r == '\n':
			b.WriteString("\\n")
		case r == '\r':
			b.WriteString("\\r")
		case r == '\t':
			b.WriteString("\\t")
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(quote)
	return b.String()
}

func pyReprAny(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return pyRepr(t)
	case bool:
		if t {
			return "True"
		}
		return "False"
	case float64:
		return strconv.FormatFloat(t, 'g', -1, 64)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	}
	return fmt.Sprintf("%v", v)
}
