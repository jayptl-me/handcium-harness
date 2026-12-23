// handcium-smoke is a one-shot, synthetic-only check of the Harness driver.
// It is not an MCP tool, server deployment, or real-account check.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jayptl-me/handcium-harness/internal/browserdriver"
	"github.com/jayptl-me/handcium-harness/sites"
	"github.com/jayptl-me/handcium-harness/turn"
)

// Preinstalled system ELF, never PATH lookup, a wrapper or a browser download.
const chromium = "/usr/lib/chromium/chromium"

type receipt struct {
	Status      string `json:"status"`
	Correlation string `json:"correlation,omitempty"`
	Stage       string `json:"stage,omitempty"`
}

// Trace only core Open's fixed fixture phases; errors and browser inputs
// are never returned. The real Driver still does every operation.
type fixtureOpenTrace struct {
	turn.Driver
	stage string
}

func (t *fixtureOpenTrace) EnsureWindow(ctx context.Context) (int, error) {
	t.stage = "ensure_window"
	window, err := t.Driver.EnsureWindow(ctx)
	if err == nil {
		t.stage = "window_validation"
	}
	return window, err
}

func (t *fixtureOpenTrace) Claim(ctx context.Context, home string, active bool, window int) (turn.Tab, int, error) {
	t.stage = "claim"
	tab, confirmed, err := t.Driver.Claim(ctx, home, active, window)
	if err == nil {
		t.stage = "claim_validation"
	}
	return tab, confirmed, err
}

func (t *fixtureOpenTrace) ActivateTab(ctx context.Context, tab int) error {
	t.stage = "activate"
	err := t.Driver.ActivateTab(ctx, tab)
	if err == nil {
		t.stage = "boot_composer"
	}
	return err
}

func fixtureStage(err error, fallback string) string {
	var tagged interface{ HandciumSmokeStage() string }
	if errors.As(err, &tagged) {
		switch s := tagged.HandciumSmokeStage(); s {
		case "ensure_attach", "ensure_window_or_blank", "claim_before_navigation",
			"claim_navigation", "claim_after_navigation":
			return s
		}
	}
	return fallback
}

func main() {
	result := receipt{Status: "refused"}
	if len(os.Args) == 1 && os.Geteuid() != 0 && loopbackOnly() {
		result = run()
	}
	if json.NewEncoder(os.Stdout).Encode(result) != nil || result.Status != "fixture_passed" {
		os.Exit(1)
	}
}

func loopbackOnly() bool {
	ifaces, err := net.Interfaces()
	if err != nil || len(ifaces) != 1 {
		return false
	}
	lo := ifaces[0]
	if lo.Name != "lo" || lo.Flags&(net.FlagUp|net.FlagLoopback) != net.FlagUp|net.FlagLoopback {
		return false
	}
	addrs, err := lo.Addrs()
	if err != nil {
		return false
	}
	ipv4 := false
	for _, addr := range addrs {
		cidr, ok := addr.(*net.IPNet)
		if !ok || !cidr.IP.IsLoopback() {
			return false
		}
		ipv4 = ipv4 || cidr.IP.Equal(net.IPv4(127, 0, 0, 1))
	}
	return ipv4
}

func systemBrowser() bool {
	info, err := os.Lstat(chromium)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 || info.Mode().Perm()&0022 != 0 {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != 0 {
		return false
	}
	f, err := os.Open(chromium)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [4]byte
	_, err = io.ReadFull(f, magic[:])
	return err == nil && magic == [4]byte{0x7f, 'E', 'L', 'F'}
}

func run() (out receipt) {
	if !systemBrowser() {
		return receipt{Status: "browser_unavailable"}
	}
	tmp, err := os.MkdirTemp("/tmp", "handcium-smoke-")
	if err != nil {
		return receipt{Status: "setup_failed"}
	}
	defer func() {
		if os.RemoveAll(tmp) != nil {
			out = receipt{Status: "cleanup_failed"}
		}
	}()
	// This command is one-shot. Clear inherited auth and browser discovery;
	// a fresh XDG cache keeps the existing driver on the explicit binary.
	os.Clearenv()
	for k, v := range map[string]string{
		"HOME": tmp, "TMPDIR": tmp, "PATH": "/usr/bin:/bin",
		"XDG_CONFIG_HOME":       filepath.Join(tmp, "config"),
		"XDG_DATA_HOME":         filepath.Join(tmp, "data"),
		"XDG_CACHE_HOME":        filepath.Join(tmp, "cache"),
		"HANDCIUM_RECEIPTS_DIR": filepath.Join(tmp, "receipts"),
	} {
		if os.Setenv(k, v) != nil {
			return receipt{Status: "setup_failed"}
		}
	}
	var bits [16]byte
	if _, err := rand.Read(bits[:]); err != nil {
		return receipt{Status: "setup_failed"}
	}
	id := hex.EncodeToString(bits[:])
	prompt, answer := "HANDCIUM_SMOKE_V1 "+id, "HANDCIUM_SMOKE_OK "+id
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return receipt{Status: "setup_failed"}
	}
	host := ln.Addr().String()
	origin := "http://" + host
	var attempts, accepted atomic.Int32
	server := &http.Server{
		ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 2 * time.Second,
		WriteTimeout: 2 * time.Second, MaxHeaderBytes: 4096,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			if r.Host != host || r.URL.RawQuery != "" {
				http.Error(w, "refused", http.StatusBadRequest)
				return
			}
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/":
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("Content-Security-Policy", "default-src 'none'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
				_, _ = io.WriteString(w, "<!doctype html><meta charset=utf-8><title>Harness smoke</title><div id=composer contenteditable=true></div>")
			case r.Method == http.MethodPost && r.URL.Path == "/turn":
				body, err := io.ReadAll(io.LimitReader(r.Body, 64))
				if attempts.Add(1) != 1 || r.Header.Get("Origin") != origin || err != nil || string(body) != prompt {
					http.Error(w, "refused", http.StatusBadRequest)
					return
				}
				accepted.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{"text": answer, "messageId": id})
			default:
				http.NotFound(w, r)
			}
		}),
	}
	go func() { _ = server.Serve(ln) }()
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	b := browserdriver.NewChromedp(filepath.Join(tmp, "profile"), browserdriver.WithChromedpExecutable(chromium))
	if b.Start(ctx, false) != nil {
		return receipt{Status: "browser_start_failed"}
	}
	defer func() {
		if b.Stop() != nil {
			out = receipt{Status: "cleanup_failed"}
		}
	}()
	driver, err := b.OwnedWindowDriver(ctx, origin+"/")
	if err != nil {
		return receipt{Status: "ownership_not_verified"}
	}
	// Each negative must be refused against an existing owned reservation,
	// without starting navigation or consuming that reservation.
	window, err := driver.EnsureWindow(ctx)
	if err != nil || window <= 0 {
		return receipt{Status: "ownership_not_verified", Stage: fixtureStage(err, "reserve_fixture_window")}
	}
	if _, _, err := driver.Claim(ctx, origin+"/wrong", false, window); err == nil {
		return receipt{Status: "ownership_not_verified", Stage: "negative_wrong_url"}
	}
	if _, _, err := driver.Claim(ctx, origin+"/", false, 0); err == nil {
		return receipt{Status: "ownership_not_verified", Stage: "negative_zero_window"}
	}
	wrongWindow := 1
	if window == wrongWindow {
		wrongWindow = 2
	}
	if _, _, err := driver.Claim(ctx, origin+"/", false, wrongWindow); err == nil {
		return receipt{Status: "ownership_not_verified", Stage: "negative_wrong_window"}
	}
	trace := &fixtureOpenTrace{Driver: driver, stage: "open_entry"}
	c, err := turn.Open(ctx, trace, fixtureSite(origin), "handcium-smoke-"+id, false)
	if err != nil {
		return receipt{Status: "fixture_open_failed", Stage: fixtureStage(err, trace.stage)}
	}
	defer c.Close(ctx)
	result, err := c.Ask(ctx, prompt, 8, nil, nil) // Ask calls Wait internally.
	if err != nil || ctx.Err() != nil {
		return receipt{Status: "turn_not_verified", Stage: "ask_wait"}
	}
	if result.Outcome != "completed" || !result.Done || result.Source != "record" {
		return receipt{Status: "turn_not_verified", Stage: "wait_record"}
	}
	if result.MessageID != id || result.Text != answer {
		return receipt{Status: "turn_not_verified", Stage: "response_nonce"}
	}
	if attempts.Load() != 1 || accepted.Load() != 1 {
		return receipt{Status: "turn_not_verified", Stage: "single_fixture_post"}
	}
	return receipt{Status: "fixture_passed", Correlation: id}
}

// Only these fixed scripts can act on the one disposable page. The command
// takes no arguments, and nothing is registered with the live browser or MCP.
func fixtureSite(origin string) *sites.Site {
	sampleS, settleS, hardS := 0.15, 0.1, 2.0
	return &sites.Site{
		ID:       "handcium-synthetic",
		Home:     origin + "/",
		Composer: "document.querySelector('#composer')",
		Sample: `JSON.stringify((() => {
  const c = __COMPOSER__, state = window.__handcium || {};
  return {url:location.href,title:document.title,composer:!!c,
    draft:c ? c.innerText : "",stop:!!state.pending,send:!state.sent,
    streaming:!!state.pending,assistants:state.answer ? 1 : 0,
    fresh:(state.answer ? 1 : 0) > __BEFORE__,still:0,
    text:state.answer ? state.answer.text : ""};
})())`,
		Type: `(() => {
  const c = __COMPOSER__;
  if (!c) return JSON.stringify({ok:false});
  c.innerText = __TEXT__;
  return JSON.stringify({ok:true,draft:c.innerText});
})()`,
		Send: `(() => {
  const c = __COMPOSER__;
  if (!c || window.__handcium) return JSON.stringify({ok:false});
  const s = window.__handcium = {sent:true,pending:true};
  const submitted = c.innerText;
  c.innerText = "";
  fetch("/turn", {method:"POST", body:submitted, credentials:"omit", redirect:"error"})
    .then(r => { if (!r.ok) throw new Error(); return r.json(); })
    .then(answer => { s.answer = answer; })
    .catch(() => {})
    .finally(() => { s.pending = false; });
  return JSON.stringify({ok:true});
})()`,
		Record: `JSON.stringify((() => {
  const s = window.__handcium;
  if (!s || !s.answer) return {ok:false};
  return {ok:true,status:"done",text:s.answer.text,messageId:s.answer.messageId};
})())`,
		RecordKind:       "fixture",
		StatesCompletion: true,
		SampleS:          &sampleS,
		SettleS:          &settleS,
		SettleHardS:      &hardS,
		DoneFunc: func(r map[string]any) bool {
			return r["status"] == "done"
		},
	}
}
