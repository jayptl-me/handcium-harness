package hands

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jayptl-me/handcium-harness/internal/envcompat"
)

const (
	minHTTPTokenLen = 16
	oauthCodeTTL    = 5 * time.Minute
	maxOAuthBody    = 16 << 10
	maxMCPBody      = 1 << 20

	oauthRateBurst   = 30
	oauthRateWindow  = 5 * time.Minute
	oauthRateMaxKeys = 1024
	oauthRateIdle    = 10 * time.Minute
)

type oauthRateBucket struct {
	tokens float64
	last   time.Time
}

type oauthRateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*oauthRateBucket
	burst   float64
	rate    float64 // tokens per second
}

func newOAuthRateLimiter(burst int, per time.Duration) *oauthRateLimiter {
	return &oauthRateLimiter{
		buckets: make(map[string]*oauthRateBucket),
		burst:   float64(burst),
		rate:    float64(burst) / per.Seconds(),
	}
}

func (l *oauthRateLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[key]
	if b == nil {
		if len(l.buckets) >= oauthRateMaxKeys {
			for k, old := range l.buckets {
				if now.Sub(old.last) >= oauthRateIdle {
					delete(l.buckets, k)
				}
			}
			for len(l.buckets) >= oauthRateMaxKeys {
				var oldestKey string
				var oldestTime time.Time
				for k, old := range l.buckets {
					if oldestKey == "" || old.last.Before(oldestTime) {
						oldestKey, oldestTime = k, old.last
					}
				}
				delete(l.buckets, oldestKey)
			}
		}
		b = &oauthRateBucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens += elapsed * l.rate
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// oauthCallerKey names the caller before approval: the registered OAuth client
// id when the request carries one, otherwise the remote host.
func oauthCallerKey(store *oauthStore, clientID string, r *http.Request) string {
	clientID = strings.TrimSpace(clientID)
	if clientID != "" {
		if _, ok := store.getClient(clientID); ok {
			return "client:" + clientID
		}
	}
	addr := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return "host:" + host
	}
	return "host:" + addr
}

var defaultAllowedRedirectHosts = []string{
	"claude.ai",
	"claude.com",
	"chat.mistral.ai",
	"callback.mistral.ai",
	"chatgpt.com",
}

// HTTPConfig configures the optional Streamable HTTP transport for hands.
type HTTPConfig struct {
	Addr      string // loopback listen address, e.g. 127.0.0.1:9888
	Token     string // owner passphrase for the OAuth approval page only
	PublicURL string // optional external HTTPS origin (e.g. Tailscale Funnel URL)
	// StorePath is the JSON file holding registered OAuth clients and hashed
	// logins. Empty uses ~/.local/state/handcium-hands/oauth.json.
	StorePath string
	// AllowedRedirectHosts is the exact HTTPS host allowlist for OAuth return
	// addresses. Empty uses defaultAllowedRedirectHosts.
	AllowedRedirectHosts []string
	// TrustForwarded tells the server to believe X-Forwarded-Proto and
	// X-Forwarded-Host. It is off unless HANDCIUM_TRUST_FORWARDED=1, because
	// anything that can send a header can otherwise choose the origin the
	// server hands to clients.
	TrustForwarded bool
}

func randomToken(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// ReadTokenFile reads and trims a Bearer token from path.
func ReadTokenFile(path string) (string, error) {
	data, err := os.ReadFile(expandUser(strings.TrimSpace(path)))
	if err != nil {
		return "", fmt.Errorf("read token file: %w", err)
	}
	return strings.TrimSpace(string(data)), nil
}

func normalizeAllowedHosts(in []string) []string {
	out := make([]string, 0, len(in))
	for _, h := range in {
		h = strings.ToLower(strings.TrimSpace(h))
		if h != "" {
			out = append(out, h)
		}
	}
	if len(out) == 0 {
		out = append(out, defaultAllowedRedirectHosts...)
	}
	return out
}

func validateHTTPConfig(hcfg HTTPConfig) (HTTPConfig, error) {
	hcfg.Addr = strings.TrimSpace(hcfg.Addr)
	if hcfg.Addr == "" {
		return HTTPConfig{}, fmt.Errorf("missing HTTP listen address")
	}
	hcfg.Token = strings.TrimSpace(hcfg.Token)
	if len(hcfg.Token) < minHTTPTokenLen {
		return HTTPConfig{}, fmt.Errorf("HTTP auth token must be at least %d characters (pass --token-file or set HANDCIUM_HTTP_TOKEN)", minHTTPTokenLen)
	}
	hcfg.PublicURL = strings.TrimRight(strings.TrimSpace(hcfg.PublicURL), "/")
	if hcfg.PublicURL != "" {
		u, err := url.Parse(hcfg.PublicURL)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return HTTPConfig{}, fmt.Errorf("invalid --public-url %q", hcfg.PublicURL)
		}
	}
	hcfg.StorePath = strings.TrimSpace(hcfg.StorePath)
	hcfg.AllowedRedirectHosts = normalizeAllowedHosts(hcfg.AllowedRedirectHosts)
	if envcompat.Get("TRUST_FORWARDED") == "1" {
		hcfg.TrustForwarded = true
	}
	return hcfg, nil
}

func requestOrigin(r *http.Request, configured string, trustForwarded bool) string {
	if configured != "" {
		return configured
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	if trustForwarded {
		if xf := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); xf == "https" || xf == "http" {
			scheme = xf
		}
		if xh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xh != "" {
			host = xh
		}
	}
	return scheme + "://" + host
}

func validRedirectURI(raw string, allowedHosts []string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	if u.Port() != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	for _, h := range allowedHosts {
		if host == strings.ToLower(strings.TrimSpace(h)) {
			return true
		}
	}
	return false
}

func pkceS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func bearerFromHeader(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) < 8 || !strings.EqualFold(auth[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(auth[7:])
}

func isBodyTooLarge(err error) bool {
	var maxErr *http.MaxBytesError
	return errors.As(err, &maxErr)
}

func writeOAuthError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, status, map[string]any{"error": code})
}

func writeTokenResponse(w http.ResponseWriter, accessToken, refreshToken, scope string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	resp := map[string]any{
		"access_token":  accessToken,
		"token_type":    "Bearer",
		"expires_in":    int(oauthAccessTTL.Seconds()),
		"refresh_token": refreshToken,
	}
	if scope != "" {
		resp["scope"] = scope
	}
	writeJSON(w, http.StatusOK, resp)
}

// NewHTTPHandler builds an authenticated Streamable HTTP handler for the bound
// hands MCP server, plus minimal RFC 9728 / 8414 / 7591 OAuth 2.1 (PKCE S256)
// endpoints so web chats like Claude.ai and Mistral Le Chat can connect with
// zero third-party auth service.
func NewHTTPHandler(cfg ServerConfig, hcfg HTTPConfig) (http.Handler, error) {
	base, err := ResolveServerConfig(cfg.SessionID, cfg.CWD)
	if err != nil {
		return nil, err
	}
	hc, err := validateHTTPConfig(hcfg)
	if err != nil {
		return nil, err
	}
	store := newOAuthStore(hc.StorePath)
	registerOAuthStore(store)
	registerLimiter := newOAuthRateLimiter(oauthRateBurst, oauthRateWindow)
	authorizeLimiter := newOAuthRateLimiter(oauthRateBurst, oauthRateWindow)
	var serversMu sync.Mutex
	ownerServers := map[string]*mcp.Server{}
	mcpHandler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		owner := ownerFrom(r.Context())
		if owner == "" {
			return nil
		}
		serversMu.Lock()
		defer serversMu.Unlock()
		if srv := ownerServers[owner]; srv != nil {
			return srv
		}
		srv, err := NewServer(ServerConfig{SessionID: base.SessionID, CWD: base.CWD})
		if err != nil {
			logLine(fmt.Sprintf("could not build a session for an approved login: reason=%s", reasonOfErr(err)))
			return nil
		}
		ownerServers[owner] = srv
		return srv
	}, &mcp.StreamableHTTPOptions{
		Stateless: true,
		// Requests proxied from Tailscale Funnel / Cloudflare Tunnel carry the
		// public Host header while listening on loopback; auth is mandatory on
		// every /mcp request.
		DisableLocalhostProtection: true,
	})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("GET /.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
		origin := requestOrigin(r, hc.PublicURL, hc.TrustForwarded)
		writeJSON(w, http.StatusOK, map[string]any{
			"resource":              origin + "/mcp",
			"authorization_servers": []string{origin},
			"scopes_supported":      []string{"offline_access"},
		})
	})

	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		origin := requestOrigin(r, hc.PublicURL, hc.TrustForwarded)
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                                origin,
			"authorization_endpoint":                origin + "/oauth/authorize",
			"token_endpoint":                        origin + "/oauth/token",
			"registration_endpoint":                 origin + "/oauth/register",
			"response_types_supported":              []string{"code"},
			"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
			"scopes_supported":                      []string{"offline_access"},
			"code_challenge_methods_supported":      []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"none"},
		})
	})

	mux.HandleFunc("POST /oauth/register", func(w http.ResponseWriter, r *http.Request) {
		if !registerLimiter.allow(oauthCallerKey(store, "", r), time.Now()) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxOAuthBody)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			if isBodyTooLarge(err) {
				writeOAuthError(w, http.StatusRequestEntityTooLarge, "invalid_request")
			} else {
				writeOAuthError(w, http.StatusBadRequest, "invalid_request")
			}
			return
		}
		var req struct {
			RedirectURIs []string `json:"redirect_uris"`
			ClientName   string   `json:"client_name"`
		}
		if err := json.Unmarshal(body, &req); err != nil || len(req.RedirectURIs) == 0 {
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri")
			return
		}
		for _, u := range req.RedirectURIs {
			if !validRedirectURI(u, hc.AllowedRedirectHosts) {
				writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri")
				return
			}
		}
		client, err := store.registerClient(req.ClientName, req.RedirectURIs, time.Now())
		if err != nil {
			if errors.Is(err, errClientLimit) {
				writeOAuthError(w, http.StatusTooManyRequests, "too_many_clients")
			} else {
				writeOAuthError(w, http.StatusInternalServerError, "server_error")
			}
			return
		}
		resp := map[string]any{
			"client_id":                  client.ID,
			"redirect_uris":              client.RedirectURIs,
			"grant_types":                []string{"authorization_code", "refresh_token"},
			"response_types":             []string{"code"},
			"token_endpoint_auth_method": "none",
		}
		if client.Name != "" {
			resp["client_name"] = client.Name
		}
		writeJSON(w, http.StatusCreated, resp)
	})

	mux.HandleFunc("GET /oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		clientID := q.Get("client_id")
		key := oauthCallerKey(store, clientID, r)
		now := time.Now()
		if !authorizeLimiter.allow(key, now) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		if store.approvalLocked(key, now) {
			w.Header().Set("Retry-After", strconv.Itoa(int(approvalLockDuration.Seconds())))
			http.Error(w, "approval temporarily locked", http.StatusTooManyRequests)
			return
		}
		redirectURI := q.Get("redirect_uri")
		challenge := q.Get("code_challenge")
		if q.Get("response_type") != "code" ||
			!validRedirectURI(redirectURI, hc.AllowedRedirectHosts) ||
			!store.clientAllowsRedirect(clientID, redirectURI) ||
			challenge == "" ||
			q.Get("code_challenge_method") != "S256" {
			http.Error(w, "invalid authorization request", http.StatusBadRequest)
			return
		}
		client, _ := store.getClient(clientID)
		csrf, err := randomToken(24)
		if err != nil {
			http.Error(w, "server error", http.StatusInternalServerError)
			return
		}
		store.addCSRF(csrf, now.Add(oauthCSRFTTL))

		clientLabel := client.ID
		if client.Name != "" {
			clientLabel = client.Name + " (" + client.ID + ")"
		}
		redirectURL, _ := url.Parse(redirectURI)
		returnHost := redirectURL.Host
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		_, _ = fmt.Fprintf(w, `<!doctype html><html><body style="font-family:system-ui;max-width:420px;margin:48px auto;padding:0 16px">
<h2>Authorize Handcium Hands</h2>
<p>Client: <strong>%s</strong></p>
<p>Return host: <strong>%s</strong></p>
<p>Enter your Handcium HTTP token to grant this client access to the session-bound MCP tools.</p>
<form method="POST" action="/oauth/authorize">
<input type="hidden" name="csrf" value="%s">
<input type="hidden" name="client_id" value="%s">
<input type="hidden" name="redirect_uri" value="%s">
<input type="hidden" name="state" value="%s">
<input type="hidden" name="code_challenge" value="%s">
<input type="hidden" name="code_challenge_method" value="%s">
<input type="hidden" name="scope" value="%s">
<input type="password" name="token" placeholder="Handcium HTTP token" required style="width:100%%;padding:10px;margin:8px 0;box-sizing:border-box">
<button type="submit" style="padding:10px 18px">Authorize</button>
</form></body></html>`,
			html.EscapeString(clientLabel),
			html.EscapeString(returnHost),
			html.EscapeString(csrf),
			html.EscapeString(clientID),
			html.EscapeString(redirectURI),
			html.EscapeString(q.Get("state")),
			html.EscapeString(challenge),
			html.EscapeString(q.Get("code_challenge_method")),
			html.EscapeString(q.Get("scope")),
		)
	})

	mux.HandleFunc("POST /oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxOAuthBody)
		if err := r.ParseForm(); err != nil {
			if isBodyTooLarge(err) {
				http.Error(w, "form too large", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "invalid form", http.StatusBadRequest)
			}
			return
		}
		now := time.Now()
		clientID := r.FormValue("client_id")
		key := oauthCallerKey(store, clientID, r)
		if !authorizeLimiter.allow(key, now) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		if store.approvalLocked(key, now) {
			w.Header().Set("Retry-After", strconv.Itoa(int(approvalLockDuration.Seconds())))
			http.Error(w, "approval temporarily locked", http.StatusTooManyRequests)
			return
		}
		csrf := r.FormValue("csrf")
		if !store.consumeCSRF(csrf, now) {
			http.Error(w, "invalid or expired CSRF token", http.StatusForbidden)
			return
		}
		redirectURI := r.FormValue("redirect_uri")
		challenge := r.FormValue("code_challenge")
		challengeMethod := r.FormValue("code_challenge_method")
		if !validRedirectURI(redirectURI, hc.AllowedRedirectHosts) ||
			!store.clientAllowsRedirect(clientID, redirectURI) ||
			challenge == "" ||
			challengeMethod != "S256" {
			http.Error(w, "invalid redirect_uri or client_id", http.StatusBadRequest)
			return
		}
		client, _ := store.getClient(clientID)
		redirectURL, _ := url.Parse(redirectURI)
		returnHost := redirectURL.Host
		provided := strings.TrimSpace(r.FormValue("token"))
		if subtle.ConstantTimeCompare([]byte(provided), []byte(hc.Token)) != 1 {
			locked := store.recordApprovalFailure(key, now)
			logLine(fmt.Sprintf("oauth approval failed: invalid passphrase client=%q id=%s host=%s", client.Name, clientID, returnHost))
			if locked {
				logLine(fmt.Sprintf("oauth approval locked for %s after %d failed attempts", approvalLockDuration, maxFailedApprovals))
				w.Header().Set("Retry-After", strconv.Itoa(int(approvalLockDuration.Seconds())))
				http.Error(w, "too many failed attempts", http.StatusTooManyRequests)
				return
			}
			http.Error(w, "invalid token", http.StatusUnauthorized)
			return
		}
		store.clearApprovalFailures(key)
		store.markClientUsed(clientID, now)
		code, err := randomToken(24)
		if err != nil {
			http.Error(w, "server error", http.StatusInternalServerError)
			return
		}
		store.addAuthCode(code, oauthAuthCode{
			ClientID:            clientID,
			ClientName:          client.Name,
			RedirectURI:         redirectURI,
			CodeChallenge:       challenge,
			CodeChallengeMethod: challengeMethod,
			Scope:               r.FormValue("scope"),
			ExpiresAt:           now.Add(oauthCodeTTL),
		})
		logLine(fmt.Sprintf("oauth approved client=%q id=%s host=%s", client.Name, clientID, returnHost))
		u, _ := url.Parse(redirectURI)
		qv := u.Query()
		qv.Set("code", code)
		if st := r.FormValue("state"); st != "" {
			qv.Set("state", st)
		}
		u.RawQuery = qv.Encode()
		http.Redirect(w, r, u.String(), http.StatusFound)
	})

	mux.HandleFunc("POST /oauth/token", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxOAuthBody)
		if err := r.ParseForm(); err != nil {
			if isBodyTooLarge(err) {
				writeOAuthError(w, http.StatusRequestEntityTooLarge, "invalid_request")
			} else {
				writeOAuthError(w, http.StatusBadRequest, "invalid_request")
			}
			return
		}
		now := time.Now()
		switch r.FormValue("grant_type") {
		case "authorization_code":
			code := r.FormValue("code")
			clientID := r.FormValue("client_id")
			redirectURI := r.FormValue("redirect_uri")
			verifier := r.FormValue("code_verifier")
			entry, ok := store.takeAuthCode(code, now)
			if !ok || entry.ClientID != clientID || entry.RedirectURI != redirectURI {
				writeOAuthError(w, http.StatusBadRequest, "invalid_grant")
				return
			}
			if entry.CodeChallenge == "" ||
				entry.CodeChallengeMethod != "S256" ||
				verifier == "" ||
				!constantTimeEqual(pkceS256(verifier), entry.CodeChallenge) {
				writeOAuthError(w, http.StatusBadRequest, "invalid_grant")
				return
			}
			accessToken, refreshToken, err := store.issueLogin(entry.ClientID, entry.RedirectURI, now)
			if err != nil {
				writeOAuthError(w, http.StatusInternalServerError, "server_error")
				return
			}
			writeTokenResponse(w, accessToken, refreshToken, entry.Scope)
			return
		case "refresh_token":
			refreshToken := r.FormValue("refresh_token")
			clientID := r.FormValue("client_id")
			accessToken, newRefresh, err := store.rotateRefresh(refreshToken, clientID, now)
			if err != nil {
				if errors.Is(err, errRefreshReuse) || errors.Is(err, errInvalidGrant) {
					writeOAuthError(w, http.StatusBadRequest, "invalid_grant")
				} else {
					writeOAuthError(w, http.StatusInternalServerError, "server_error")
				}
				return
			}
			writeTokenResponse(w, accessToken, newRefresh, r.FormValue("scope"))
			return
		default:
			writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type")
			return
		}
	})

	protected := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		owner, ok := store.authenticate(bearerFromHeader(r), time.Now())
		if !ok {
			origin := requestOrigin(r, hc.PublicURL, hc.TrustForwarded)
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource"`, origin))
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		r = r.WithContext(withOwner(r.Context(), owner))
		r.Body = http.MaxBytesReader(w, r.Body, maxMCPBody)
		mcpHandler.ServeHTTP(w, r)
	})
	mux.Handle("/mcp", protected)
	mux.Handle("/mcp/", protected)
	return mux, nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// ServeHTTP runs the bound hands MCP server over Streamable HTTP until ctx is
// done.
func ServeHTTP(ctx context.Context, cfg ServerConfig, hcfg HTTPConfig) error {
	defer StopRunning()
	handler, err := NewHTTPHandler(cfg, hcfg)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              hcfg.Addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		logLine("hands HTTP listening on http://" + hcfg.Addr + "/mcp (auth required)")
		errCh <- srv.ListenAndServe()
	}()
	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case err := <-errCh:
		if err == http.ErrServerClosed {
			return nil
		}
		return err
	}
}
