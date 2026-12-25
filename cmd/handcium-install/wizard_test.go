package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestInstallerUIRequiresLocalCapabilityAndOrigin(t *testing.T) {
	const nonce = "synthetic-capability"
	called := false
	app := installerUI{ctx: context.Background(), root: t.TempDir(), code: nonce,
		install: func(context.Context, string) (installResult, error) {
			called = true
			return installResult{Location: "/synthetic/bundle"}, nil
		}}
	server := httptest.NewUnstartedServer(nil)
	host := server.Listener.Addr().String()
	origin := "http://" + host
	app.expectedHost = host
	app.origin = origin
	server.Config.Handler = app.handler()
	server.Start()
	defer server.Close()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	server.Client().Jar = jar

	assertStatus := func(method, target string, header http.Header, body io.Reader, want int) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, target, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		for key, values := range header {
			for _, value := range values {
				req.Header.Add(key, value)
			}
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != want {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
			t.Fatalf("%s %s status = %d, want %d; response=%q headers=%v", method, target, resp.StatusCode, want, body, resp.Header)
		}
		return resp
	}
	assertStatus(http.MethodGet, server.URL+"/", nil, nil, http.StatusForbidden)
	assertStatus(http.MethodPost, server.URL+"/install", nil, nil, http.StatusForbidden)
	assertStatus(http.MethodGet, server.URL+"/?access=wrong", nil, nil, http.StatusForbidden)
	forged := http.Header{"Origin": {"https://attacker.invalid"}, "Cookie": {"handcium_install=" + nonce}}
	assertStatus(http.MethodPost, server.URL+"/install", forged, strings.NewReader("published=true"), http.StatusForbidden)
	missingFetch := http.Header{"Origin": {origin}, "Cookie": {"handcium_install=" + nonce}, "Sec-Fetch-Site": {"cross-site"}}
	assertStatus(http.MethodPost, server.URL+"/install", missingFetch, nil, http.StatusForbidden)
	badHost := http.Header{"Origin": {origin}, "Cookie": {"handcium_install=" + nonce}}
	req, _ := http.NewRequest(http.MethodPost, server.URL+"/install", nil)
	req.Host = "attacker.invalid"
	for key := range badHost {
		req.Header.Set(key, badHost.Get(key))
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || called {
		t.Fatalf("forged host got %d, install called = %v", resp.StatusCode, called)
	}

	resp = assertStatus(http.MethodGet, server.URL+"/?access="+url.QueryEscape(nonce), nil, nil, http.StatusOK)
	// The capability is exchanged for a cookie and removed from the address bar.
	if resp.Request.URL.RawQuery != "" {
		t.Fatalf("capability remained in redirected URL: %q", resp.Request.URL.RawQuery)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("CSP missing safe defaults: %q", csp)
	}
	if strings.Contains(string(welcome), "Enable remote access") {
		t.Fatal("remote access is not an installation default")
	}
	good := http.Header{"Origin": {origin}, "Cookie": {"handcium_install=" + nonce}, "Sec-Fetch-Site": {"same-origin"}}
	resp = assertStatus(http.MethodPost, server.URL+"/install", good, nil, http.StatusOK)
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if err != nil || !strings.Contains(string(data), "/synthetic/bundle") || !called {
		t.Fatalf("authorized install response = %q, %v", data, err)
	}
}

func TestInstallerSingleFlightAndClientDisconnect(t *testing.T) {
	const nonce = "synthetic-cookie"
	app := installerUI{ctx: context.Background(), root: t.TempDir(), origin: "http://127.0.0.1:43210", expectedHost: "127.0.0.1:43210", code: nonce}
	started := make(chan struct{})
	release := make(chan struct{})
	var count atomic.Int32
	app.install = func(ctx context.Context, root string) (installResult, error) {
		if count.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			return installResult{Location: "/synthetic"}, nil
		case <-ctx.Done():
			return installResult{}, ctx.Err()
		}
	}
	handler := app.handler()
	makeRequest := func() (*http.Request, context.CancelFunc) {
		ctx, cancel := context.WithCancel(context.Background())
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:43210/install", nil).WithContext(ctx)
		req.Host = app.expectedHost
		req.Header.Set("Origin", app.origin)
		req.AddCookie(&http.Cookie{Name: "handcium_install", Value: nonce})
		return req, cancel
	}
	req, cancel := makeRequest()
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}()
	<-started
	second, _ := makeRequest()
	secondResult := httptest.NewRecorder()
	handler.ServeHTTP(secondResult, second)
	if secondResult.Code != http.StatusConflict {
		t.Fatalf("concurrent install status = %d", secondResult.Code)
	}
	cancel()
	select {
	case <-firstDone:
		t.Fatal("request cancellation incorrectly canceled the install")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	select {
	case <-firstDone:
	case <-time.After(time.Second):
		t.Fatal("completed install blocked the handler")
	}
	if count.Load() != 1 || app.ctx.Err() != nil {
		t.Fatal("client cancellation stopped service or duplicated install")
	}
}

func TestInstallerReportsRegistrationFailure(t *testing.T) {
	app := installerUI{ctx: context.Background(), root: t.TempDir(), origin: "http://127.0.0.1:1", expectedHost: "127.0.0.1:1", code: "cookie",
		install: func(context.Context, string) (installResult, error) {
			return installResult{Location: "/synthetic", Review: true}, errors.New("registration needs attention")
		}}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:1/install", nil)
	req.Host = app.expectedHost
	req.Header.Set("Origin", app.origin)
	req.AddCookie(&http.Cookie{Name: "handcium_install", Value: "cookie"})
	resp := httptest.NewRecorder()
	app.handler().ServeHTTP(resp, req)
	if resp.Code != http.StatusInternalServerError || !strings.Contains(resp.Body.String(), "registration needs attention") {
		t.Fatalf("failed setup reported success: %d, %q", resp.Code, resp.Body.String())
	}
}
