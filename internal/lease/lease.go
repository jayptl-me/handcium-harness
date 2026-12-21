// Package lease is the port of agent_lease.py plus exit_release.py: one
// server process, one identity on every command it sends, and a dying
// process hands back only its own tabs, once, without raising.
package lease

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jayptl-me/handcium-harness/internal/bridgecommand"
)

// NewAgentID mints a short opaque name for one process: 12 hex characters.
func NewAgentID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	sum := sha256.Sum256([]byte(strconv.FormatInt(time.Now().UnixNano(), 10) +
		strconv.Itoa(os.Getpid())))
	return hex.EncodeToString(sum[:6])
}

// AgentID is this process's identity for its whole life. It is deliberately
// not persisted: an id dies with its process, and a stored one would let a
// new process release a tab it never opened.
var AgentID = NewAgentID()

// ScopedPath deliberately does not start with /request: older bridges match
// that prefix, which would allow them to dispatch a command they cannot scope.
const (
	ScopedPath     = "/scoped-v1/request"
	ScopedProtocol = "handcium.scoped.v1"
)

// ScopedURL accepts an origin, not an arbitrary URL prefix. Even a loopback
// prefix like "/request?" could send a scoped call to an older dispatch route.
func ScopedURL(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.User != nil || u.RawPath != "" || (u.Path != "" && u.Path != "/") ||
		strings.ContainsAny(rawURL, "?#") || u.Opaque != "" || u.Host == "" {
		return "", fmt.Errorf("scoped commands require a plain loopback origin")
	}
	if bridgecommand.URLRefusal(rawURL) != "" || !bridgecommand.LoopbackHosts[strings.ToLower(u.Hostname())] {
		return "", fmt.Errorf("refused non-loopback or non-HTTP bridge: %s", u.Hostname())
	}
	u.Path = ScopedPath
	return u.String(), nil
}

// ScopedCommand keeps *all* targeting fields inside the versioned envelope.
// Old workers auto-attach a top-level tabId before rejecting unknown types.
func ScopedCommand(cmd map[string]any) map[string]any {
	return map[string]any{"type": ScopedProtocol, "command": cmd}
}

// ValidOwner rejects anonymous and recovery-only identities. This is a
// consistency check within the authenticated loopback bridge, not a login.
func ValidOwner(agent string) bool {
	return agent != "" && agent == strings.TrimSpace(agent) && agent != "recovered"
}

// Stamp returns a copy of cmd with agent unconditionally set to the process
// identity. It never mutates the caller's map and always overwrites any
// pre-set agent value so callers cannot spoof another process.
func Stamp(cmd map[string]any, agent string) map[string]any {
	out := make(map[string]any, len(cmd)+1)
	for k, v := range cmd {
		out[k] = v
	}
	out["agent"] = agent
	return out
}

// ExitTimeoutSeconds is the ceiling for the exit release, in seconds.
// Long enough for loopback, short enough that a stopped Dia costs a blink.
const ExitTimeoutSeconds = 1.5

// ExitTimeout is ExitTimeoutSeconds as a duration.
const ExitTimeout = 1500 * time.Millisecond

// Payload is the one command a dying process sends, in the bridge envelope.
// agent is not optional: a release without an owner closes every session.
func Payload(agent string, timeoutSeconds float64) map[string]any {
	return map[string]any{
		"cmd":     ScopedCommand(map[string]any{"type": "release", "agent": agent}),
		"timeout": timeoutSeconds,
	}
}

// ExitPayload is Payload with the default exit deadline.
func ExitPayload(agent string) map[string]any {
	return Payload(agent, ExitTimeoutSeconds)
}

// SendExitTimeout posts once. A scoped receipt, not a successful HTTP status,
// distinguishes confirmed cleanup from a partial or unconfirmed exit.
func SendExitTimeout(rawURL, token, agent string, timeoutSeconds float64) (bool, string) {
	if !ValidOwner(agent) {
		return false, "release requires a live owner"
	}
	effective := timeoutSeconds
	if !(effective >= 1e-9 && effective <= ExitTimeoutSeconds) {
		effective = ExitTimeoutSeconds
	}
	endpoint, err := ScopedURL(rawURL)
	if err != nil {
		return false, err.Error()
	}
	body, err := json.Marshal(Payload(agent, effective))
	if err != nil {
		return false, fmt.Sprintf("unreachable (%s)", errTypeName(err))
	}
	req, err := bridgecommand.NewRequestWithToken("POST", endpoint, bytes.NewReader(body), token)
	if err != nil {
		return false, fmt.Sprintf("unreachable (%s)", errTypeName(err))
	}
	client := bridgecommand.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.Timeout = time.Duration(effective * float64(time.Second))
	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Sprintf("unreachable (%s)", errTypeName(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Sprintf("refused (HTTP %d)", resp.StatusCode)
	}
	// HTTP 200 also carries worker errors and partial cleanup. Never turn
	// these into a success or repeat a possibly started release.
	var receipt struct {
		OK             bool
		ID             string
		Lease          int64
		Error          any
		Code           any
		ScopedProtocol string
		Result         struct {
			Closed         []int
			Detached       []int
			FailedToClose  []int
			FailedToDetach []int
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil || len(data) > 1<<20 || json.Unmarshal(data, &receipt) != nil ||
		!receipt.OK || receipt.Error != nil || receipt.Code != nil || receipt.ID == "" || receipt.Lease <= 0 ||
		receipt.ScopedProtocol != ScopedProtocol || receipt.Result.Closed == nil ||
		receipt.Result.Detached == nil || receipt.Result.FailedToClose == nil || receipt.Result.FailedToDetach == nil {
		return false, "scoped release unconfirmed"
	}
	if len(receipt.Result.FailedToClose)+len(receipt.Result.FailedToDetach) > 0 {
		return false, "scoped release incomplete"
	}
	return true, "released"
}

// Send is SendExitTimeout with an explicit timeout in seconds.
func Send(rawURL, token, agent string, timeoutSeconds float64) (bool, string) {
	return SendExitTimeout(rawURL, token, agent, timeoutSeconds)
}

// SendExit sends the release with the default exit deadline.
func SendExit(rawURL, token, agent string) (bool, string) {
	return SendExitTimeout(rawURL, token, agent, ExitTimeoutSeconds)
}

func errTypeName(err error) string {
	t := fmt.Sprintf("%T", err)
	return strings.TrimPrefix(t, "*")
}

var (
	armMu  sync.Mutex
	armed  bool
	exitFn func()
)

// Arm registers fn as the exit release, once, however often called. It
// returns true when this call armed it. register may be nil, in which case
// RunExit is the only trigger; tests pass a recording register.
func Arm(fn func(), register func(func())) bool {
	if fn == nil {
		return false
	}
	armMu.Lock()
	if armed {
		armMu.Unlock()
		return false
	}
	armed = true
	exitFn = fn
	armMu.Unlock()
	if register != nil {
		register(RunExit)
	}
	return true
}

// ArmExit arms the exit release with no host registration. Main calls
// RunExit (deferred, or from a signal handler) to fire it.
func ArmExit(fn func()) bool { return Arm(fn, nil) }

// Armed reports whether an exit release has been armed.
func Armed() bool {
	armMu.Lock()
	defer armMu.Unlock()
	return armed
}

// RunExit fires the armed release once. Nothing escapes it, mirroring the
// atexit handler: a traceback here lands on the harness's own shutdown.
func RunExit() {
	armMu.Lock()
	fn := exitFn
	exitFn = nil
	armMu.Unlock()
	if fn == nil {
		return
	}
	defer func() { _ = recover() }()
	fn()
}

// ResetForTest clears armed exit state for offline tests.
func ResetForTest() {
	armMu.Lock()
	armed = false
	exitFn = nil
	armMu.Unlock()
}
