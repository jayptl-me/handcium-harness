package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

//go:embed welcome.html
var welcome []byte

type installFunc func(context.Context, string) (installResult, error)

type installerUI struct {
	ctx            context.Context
	root           string
	origin         string
	expectedHost   string
	code           string
	install        installFunc
	installTimeout time.Duration
	mu             sync.Mutex
}

func (a *installerUI) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, req *http.Request) {
		if values, present := req.URL.Query()["access"]; present {
			if len(values) != 1 || subtle.ConstantTimeCompare([]byte(values[0]), []byte(a.code)) != 1 {
				http.Error(w, "Open the setup link from Handcium.", http.StatusForbidden)
				return
			}
			http.SetCookie(w, &http.Cookie{
				Name: "handcium_install", Value: a.code, Path: "/", HttpOnly: true,
				SameSite: http.SameSiteStrictMode, MaxAge: 20 * 60,
			})
			// The capability must leave the address bar and browsing history before
			// any installation controls become available.
			http.Redirect(w, req, "/", http.StatusSeeOther)
			return
		}
		if !installerCookie(req, a.code) {
			http.Error(w, "Open the setup link from Handcium.", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(welcome)
	})
	mux.HandleFunc("POST /install", func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Origin") != a.origin || !installerCookie(req, a.code) || !sameOriginFetch(req) {
			http.Error(w, "Open setup from Handcium.", http.StatusForbidden)
			return
		}
		// This transition has no input fields. Reject bodies rather than letting a
		// local client stream a large request while holding the install lock.
		if req.ContentLength != 0 {
			http.Error(w, "Install takes no request body.", http.StatusBadRequest)
			return
		}
		req.Body = http.MaxBytesReader(w, req.Body, 1)
		body, err := io.ReadAll(req.Body)
		if err != nil || len(body) != 0 {
			http.Error(w, "Install takes no request body.", http.StatusBadRequest)
			return
		}
		if !a.mu.TryLock() {
			http.Error(w, "Setup is already running.", http.StatusConflict)
			return
		}
		defer a.mu.Unlock()
		timeout := a.installTimeout
		if timeout <= 0 {
			timeout = 2 * time.Minute
		}
		// Once the authenticated user starts installation, closing a browser tab
		// must not interrupt the transactional upgrade or app registration.
		run, stop := context.WithTimeout(a.ctx, timeout)
		defer stop()
		result, err := a.install(run, a.root)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Host != a.expectedHost {
			http.Error(w, "Invalid setup host.", http.StatusForbidden)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; img-src 'none'; font-src 'none'; object-src 'none'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'")
		mux.ServeHTTP(w, req)
	})
}

func sameOriginFetch(req *http.Request) bool {
	switch strings.ToLower(req.Header.Get("Sec-Fetch-Site")) {
	case "", "same-origin", "none":
		// "none" covers a user-entered top-level navigation; older browsers do
		// not send Fetch Metadata. The exact Origin and capability cookie remain
		// mandatory either way.
		return true
	default:
		return false
	}
}

func serveInstaller(ctx context.Context, root string, open bool) error {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	origin := "http://" + listener.Addr().String()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	app := installerUI{
		ctx: ctx, root: root, origin: origin,
		expectedHost: listener.Addr().String(), code: hex.EncodeToString(nonce), install: install,
	}
	server := &http.Server{
		Handler: app.handler(), ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout: 20 * time.Second, MaxHeaderBytes: 16 << 10,
		ErrorLog: log.New(logSink{}, "", 0),
	}
	go func() {
		<-ctx.Done()
		bounded, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		_ = server.Shutdown(bounded)
	}()
	url := origin + "/?access=" + app.code
	if !open || openBrowser(url) != nil {
		fmt.Println(url)
	}
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

type logSink struct{}

func (logSink) Write(p []byte) (int, error) { return len(p), nil }

func installerCookie(req *http.Request, code string) bool {
	cookie, err := req.Cookie("handcium_install")
	return err == nil && subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(code)) == 1
}

func openBrowser(url string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", url).Run()
	case "windows":
		return exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", url).Run()
	default:
		return exec.Command("xdg-open", url).Run()
	}
}
