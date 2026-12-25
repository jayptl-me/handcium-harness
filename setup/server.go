package setup

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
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

//go:embed ui.html
var wizardHTML []byte

//go:embed logo.png
var logoPNG []byte

const cookieName = "handcium_setup_nonce"

var verifySetup = Verify

// NewWizardHandler builds the animated setup wizard HTTP handler. When
// requireNonce is true (loopback browser mode), requests must carry a matching
// ?nonce= query param or HttpOnly cookie; embedded native webview apps can pass
// false since no TCP listener is exposed.
func NewWizardHandler(ctx context.Context, r Runner, preferredPort int, nonce string, requireNonce bool) http.Handler {
	_ = ctx
	hasCookie := func(req *http.Request) bool {
		if !requireNonce {
			return true
		}
		c, err := req.Cookie(cookieName)
		if err != nil {
			return false
		}
		return subtle.ConstantTimeCompare([]byte(c.Value), []byte(nonce)) == 1
	}

	isLoopbackHost := func(host string) bool {
		if !requireNonce {
			return true
		}
		h, _, err := net.SplitHostPort(host)
		if err != nil {
			h = host
		}
		h = strings.ToLower(strings.Trim(h, "[]"))
		return h == "127.0.0.1" || h == "localhost" || h == "::1"
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, req *http.Request) {
		if !isLoopbackHost(req.Host) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if requireNonce {
			if qn := req.URL.Query().Get("nonce"); qn != "" {
				if subtle.ConstantTimeCompare([]byte(qn), []byte(nonce)) != 1 {
					http.Error(w, "invalid nonce", http.StatusForbidden)
					return
				}
				http.SetCookie(w, &http.Cookie{
					Name:     cookieName,
					Value:    nonce,
					Path:     "/",
					HttpOnly: true,
					SameSite: http.SameSiteStrictMode,
				})
				http.Redirect(w, req, "/", http.StatusFound)
				return
			}
		}
		if !hasCookie(req) {
			http.Error(w, "open the full setup URL printed in your terminal", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(wizardHTML)
	})

	mux.HandleFunc("GET /logo.png", func(w http.ResponseWriter, _ *http.Request) {
		if len(logoPNG) == 0 {
			http.NotFound(w, nil)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "max-age=3600")
		_, _ = w.Write(logoPNG)
	})

	authJSON := func(fn func(w http.ResponseWriter, req *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, req *http.Request) {
			if !isLoopbackHost(req.Host) || !hasCookie(req) {
				writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "unauthorized"})
				return
			}
			fn(w, req)
		}
	}

	mux.HandleFunc("GET /api/probe", authJSON(func(w http.ResponseWriter, req *http.Request) {
		existing := ReadExistingConfig()
		port := preferredPort
		if existing.Port > 0 {
			port = existing.Port
		}
		res := Probe(req.Context(), r, port)
		cwdDefault := existing.CWD
		if cwdDefault == "" {
			cwdDefault, _ = os.Getwd()
		}
		boxesDefault := existing.Boxes
		if boxesDefault == "" {
			boxesDefault = os.Getenv("HANDCIUM_BOXES")
		}
		exe, _ := os.Executable()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"probe":      res,
			"defaultCWD": cwdDefault,
			"binaryPath": exe,
			"boxes":      boxesDefault,
		})
	}))

	mux.HandleFunc("POST /api/apply", authJSON(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			CWD        string `json:"cwd"`
			Port       int    `json:"port"`
			Boxes      string `json:"boxes"`
			TunnelMode string `json:"tunnelMode"`
			Rotate     bool   `json:"rotate"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid request"})
			return
		}
		cwd, err := ValidateCWD(body.CWD)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if body.Port <= 0 {
			body.Port = DefaultPort
		}
		switch body.TunnelMode {
		case "", "local":
			body.TunnelMode = "local"
			if err := requireLocalOnly(ProbeTailscale(req.Context(), r, body.Port), body.Port); err != nil {
				writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": err.Error()})
				return
			}
		case "tailscale":
			// Funnel is enabled only after this explicit, user-selected value.
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "choose local or an explicit Tailscale Funnel opt-in"})
			return
		}
		tokPath := DefaultTokenPath()
		created, err := EnsureTokenFile(tokPath, body.Rotate)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		pubURL := ""
		if body.TunnelMode == "tailscale" {
			u, actionURL, ferr := EnableTailscaleFunnel(req.Context(), r, body.Port)
			if ferr != nil {
				writeJSON(w, http.StatusConflict, map[string]any{
					"ok":        false,
					"error":     ferr.Error(),
					"actionURL": actionURL,
				})
				return
			}
			pubURL = u
		}
		exe, err := os.Executable()
		if err != nil {
			exe = "handcium-harness"
		}
		exe, _ = filepath.Abs(exe)
		cfg := Config{
			SessionID:  DefaultSession,
			CWD:        cwd,
			Port:       body.Port,
			Boxes:      strings.TrimSpace(body.Boxes),
			TunnelMode: body.TunnelMode,
			PublicURL:  pubURL,
			TokenPath:  tokPath,
			BinaryPath: exe,
		}
		svcPath, serr := InstallService(req.Context(), r, cfg)
		if serr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": serr.Error(), "servicePath": svcPath})
			return
		}
		time.Sleep(1200 * time.Millisecond)
		checks := verifySetup(req.Context(), body.Port, pubURL, tokPath)
		verified := true
		for _, check := range checks {
			verified = verified && check.OK
		}
		result := map[string]any{
			"ok":           verified,
			"tokenCreated": created,
			"publicURL":    pubURL,
			"mcpURL":       strings.TrimRight(pubURL, "/") + "/mcp",
			"servicePath":  svcPath,
			"checks":       checks,
		}
		if !verified {
			result["error"] = "setup verification failed; resolve the failed checks"
			writeJSON(w, http.StatusBadGateway, result)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}))

	mux.HandleFunc("POST /api/reveal-token", authJSON(func(w http.ResponseWriter, _ *http.Request) {
		b, err := os.ReadFile(DefaultTokenPath())
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "token file not created yet"})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "token": strings.TrimSpace(string(b))})
	}))
	return mux
}

// ServeWizard opens an animated, CSRF-protected loopback setup wizard in a
// lightweight chromeless app window. Zero external dependencies, zero npm/Electron.
func ServeWizard(ctx context.Context, r Runner, preferredPort int, openBrowser bool) error {
	nonceBuf := make([]byte, 24)
	if _, err := rand.Read(nonceBuf); err != nil {
		return err
	}
	nonce := hex.EncodeToString(nonceBuf)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer ln.Close()
	wizURL := "http://" + ln.Addr().String() + "/?nonce=" + nonce

	srv := &http.Server{
		Handler:           NewWizardHandler(ctx, r, preferredPort, nonce, true),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	fmt.Printf("Handcium setup wizard running at:\n  %s\n\nPress Ctrl+C when finished.\n", wizURL)
	if openBrowser {
		go openURL(wizURL)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	idle := time.NewTimer(15 * time.Minute)
	defer idle.Stop()
	select {
	case <-ctx.Done():
	case <-idle.C:
	case e := <-errCh:
		if e != nil && e != http.ErrServerClosed {
			return e
		}
		return nil
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
	return nil
}

func openURL(u string) {
	switch runtime.GOOS {
	case "darwin":
		// Prefer a chromeless lightweight app window (no tabs, no address bar).
		for _, bin := range []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Brave Browser.app/Contents/MacOS/Brave Browser",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		} {
			if _, err := os.Stat(bin); err == nil {
				_ = exec.Command(bin, "--app="+u, "--window-size=560,720").Start()
				return
			}
		}
		_ = exec.Command("open", u).Start()
	case "linux":
		for _, bin := range []string{"google-chrome", "chromium", "chromium-browser", "brave-browser"} {
			if p, err := exec.LookPath(bin); err == nil {
				_ = exec.Command(p, "--app="+u, "--window-size=560,720").Start()
				return
			}
		}
		_ = exec.Command("xdg-open", u).Start()
	case "windows":
		_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
