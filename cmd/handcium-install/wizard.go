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
	"log"
	"net"
	"net/http"
	"os/exec"
	"runtime"
	"sync"
	"time"
)

//go:embed welcome.html
var welcome []byte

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
	code := hex.EncodeToString(nonce)
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	mux := http.NewServeMux()
	var mu sync.Mutex
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, req *http.Request) {
		if subtle.ConstantTimeCompare([]byte(req.URL.Query().Get("access")), []byte(code)) == 1 {
			http.SetCookie(w, &http.Cookie{Name: "handcium_install", Value: code, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
			http.Redirect(w, req, "/", http.StatusSeeOther)
			return
		}
		if !installerCookie(req, code) {
			http.Error(w, "Open the setup link from Handcium.", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(welcome)
	})
	mux.HandleFunc("POST /install", func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Origin") != origin || !installerCookie(req, code) {
			http.Error(w, "Open setup from Handcium.", http.StatusForbidden)
			return
		}
		if !mu.TryLock() {
			http.Error(w, "Setup is already running.", http.StatusConflict)
			return
		}
		defer mu.Unlock()
		run, stop := context.WithTimeout(req.Context(), 2*time.Minute)
		defer stop()
		result, err := install(run, root)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})
	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Host != listener.Addr().String() {
			http.Error(w, "Invalid setup host.", http.StatusForbidden)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'")
		mux.ServeHTTP(w, req)
	})
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5*time.Second, IdleTimeout: 20*time.Second, ErrorLog: log.New(logSink{}, "", 0)}
	go func() {
		<-ctx.Done()
		bounded, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		_ = server.Shutdown(bounded)
	}()
	url := origin + "/?access=" + code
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
