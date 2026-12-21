package hands

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	minHTTPTokenLen = 16
	oauthCodeTTL    = 5 * time.Minute
	oauthTokenTTL   = 24 * time.Hour
	maxOAuthBody    = 16 << 10
)

// HTTPConfig configures the optional Streamable HTTP transport for hands.
type HTTPConfig struct {
	Addr      string // loopback listen address, e.g. 127.0.0.1:9888
	Token     string // static Bearer token & owner passphrase for OAuth consent
	PublicURL string // optional external HTTPS origin (e.g. Tailscale Funnel URL)
}

type oauthClient struct {
	ID           string
	RedirectURIs []string
}

type oauthAuthCode struct {
	ClientID            string
	RedirectURI         string
	CodeChallenge       string
	CodeChallengeMethod string
	ExpiresAt           time.Time
}

type oauthStore struct {
	mu      sync.Mutex
	clients map[string]oauthClient
	codes   map[string]oauthAuthCode
	tokens  map[string]time.Time
}

func newOAuthStore() *oauthStore {
	return &oauthStore{
		clients: make(map[string]oauthClient),
		codes:   make(map[string]oauthAuthCode),
		tokens:  make(map[string]time.Time),
	}
}

func (s *oauthStore) validToken(tok string) bool {
	if tok == "" {
		return false
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, exp := range s.tokens {
		if now.After(exp) {
			delete(s.tokens, k)
			continue
		}
		if subtle.ConstantTimeCompare([]byte(k), []byte(tok)) == 1 {
			return true
		}
	}
	return false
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
	return hcfg, nil
}

func requestOrigin(r *http.Request, configured string) string {
	if configured != "" {
		return configured
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if xf := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); xf == "https" || xf == "http" {
		scheme = xf
	}
	host := r.Host
	if xh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xh != "" {
		host = xh
	}
	return scheme + "://" + host
}

func validRedirectURI(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme == "http" {
		h := strings.ToLower(u.Hostname())
		return h == "127.0.0.1" || h == "localhost" || h == "::1"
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

// NewHTTPHandler builds an authenticated Streamable HTTP handler for the bound
// hands MCP server, plus minimal RFC 9728 / 8414 / 7591 OAuth 2.1 (PKCE S256)
// endpoints so web chats like Claude.ai and Mistral Le Chat can connect with
// zero third-party auth service.
func NewHTTPHandler(cfg ServerConfig, hcfg HTTPConfig) (http.Handler, error) {
	srv, err := NewServer(cfg)
	if err != nil {
		return nil, err
	}
	hc, err := validateHTTPConfig(hcfg)
	if err != nil {
		return nil, err
	}
	store := newOAuthStore()
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return srv
	}, &mcp.StreamableHTTPOptions{
		Stateless: true,
		// Requests proxied from Tailscale Funnel / Cloudflare Tunnel carry the
		// public Host header while listening on loopback; auth is mandatory on
		// every /mcp request.
		DisableLocalhostProtection: true,
	})

	isAuthorized := func(r *http.Request) bool {
		tok := bearerFromHeader(r)
		if tok == "" {
			return false
		}
		if subtle.ConstantTimeCompare([]byte(tok), []byte(hc.Token)) == 1 {
			return true
		}
		return store.validToken(tok)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("GET /.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
		origin := requestOrigin(r, hc.PublicURL)
		writeJSON(w, http.StatusOK, map[string]any{
			"resource":              origin + "/mcp",
			"authorization_servers": []string{origin},
		})
	})

	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		origin := requestOrigin(r, hc.PublicURL)
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                                origin,
			"authorization_endpoint":                origin + "/oauth/authorize",
			"token_endpoint":                        origin + "/oauth/token",
			"registration_endpoint":                 origin + "/oauth/register",
			"response_types_supported":              []string{"code"},
			"grant_types_supported":                 []string{"authorization_code"},
			"code_challenge_methods_supported":      []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"none"},
		})
	})

	mux.HandleFunc("POST /oauth/register", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxOAuthBody))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
			return
		}
		var req struct {
			RedirectURIs []string `json:"redirect_uris"`
		}
		if err := json.Unmarshal(body, &req); err != nil || len(req.RedirectURIs) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_redirect_uri"})
			return
		}
		for _, u := range req.RedirectURIs {
			if !validRedirectURI(u) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_redirect_uri"})
				return
			}
		}
		cid, err := randomToken(16)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "server_error"})
			return
		}
		store.mu.Lock()
		store.clients[cid] = oauthClient{ID: cid, RedirectURIs: req.RedirectURIs}
		store.mu.Unlock()
		writeJSON(w, http.StatusCreated, map[string]any{
			"client_id":                  cid,
			"redirect_uris":              req.RedirectURIs,
			"grant_types":                []string{"authorization_code"},
			"response_types":             []string{"code"},
			"token_endpoint_auth_method": "none",
		})
	})

	mux.HandleFunc("GET /oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		clientID := q.Get("client_id")
		redirectURI := q.Get("redirect_uri")
		if q.Get("response_type") != "code" || !validRedirectURI(redirectURI) || !clientAllowsRedirect(store, clientID, redirectURI) {
			http.Error(w, "invalid authorization request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = fmt.Fprintf(w, `<!doctype html><html><body style="font-family:system-ui;max-width:420px;margin:48px auto;padding:0 16px">
<h2>Authorize Handcium Hands</h2>
<p>Enter your Handcium HTTP token to grant this client access to the session-bound MCP tools.</p>
<form method="POST" action="/oauth/authorize">
<input type="hidden" name="client_id" value="%s">
<input type="hidden" name="redirect_uri" value="%s">
<input type="hidden" name="state" value="%s">
<input type="hidden" name="code_challenge" value="%s">
<input type="hidden" name="code_challenge_method" value="%s">
<input type="password" name="token" placeholder="Handcium HTTP token" required style="width:100%%;padding:10px;margin:8px 0;box-sizing:border-box">
<button type="submit" style="padding:10px 18px">Authorize</button>
</form></body></html>`,
			html.EscapeString(clientID),
			html.EscapeString(redirectURI),
			html.EscapeString(q.Get("state")),
			html.EscapeString(q.Get("code_challenge")),
			html.EscapeString(q.Get("code_challenge_method")),
		)
	})

	mux.HandleFunc("POST /oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxOAuthBody)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid form", http.StatusBadRequest)
			return
		}
		clientID := r.FormValue("client_id")
		redirectURI := r.FormValue("redirect_uri")
		if !validRedirectURI(redirectURI) || !clientAllowsRedirect(store, clientID, redirectURI) {
			http.Error(w, "invalid redirect_uri or client_id", http.StatusBadRequest)
			return
		}
		provided := strings.TrimSpace(r.FormValue("token"))
		if subtle.ConstantTimeCompare([]byte(provided), []byte(hc.Token)) != 1 {
			http.Error(w, "invalid token", http.StatusUnauthorized)
			return
		}
		challengeMethod := r.FormValue("code_challenge_method")
		challenge := r.FormValue("code_challenge")
		if challenge != "" && challengeMethod != "S256" {
			http.Error(w, "unsupported code_challenge_method", http.StatusBadRequest)
			return
		}
		code, err := randomToken(24)
		if err != nil {
			http.Error(w, "server error", http.StatusInternalServerError)
			return
		}
		store.mu.Lock()
		store.codes[code] = oauthAuthCode{
			ClientID:            clientID,
			RedirectURI:         redirectURI,
			CodeChallenge:       challenge,
			CodeChallengeMethod: challengeMethod,
			ExpiresAt:           time.Now().Add(oauthCodeTTL),
		}
		store.mu.Unlock()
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
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
			return
		}
		if r.FormValue("grant_type") != "authorization_code" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unsupported_grant_type"})
			return
		}
		code := r.FormValue("code")
		clientID := r.FormValue("client_id")
		redirectURI := r.FormValue("redirect_uri")
		verifier := r.FormValue("code_verifier")

		store.mu.Lock()
		entry, ok := store.codes[code]
		if ok {
			delete(store.codes, code)
		}
		store.mu.Unlock()
		if !ok || time.Now().After(entry.ExpiresAt) || entry.ClientID != clientID || entry.RedirectURI != redirectURI {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
			return
		}
		if entry.CodeChallenge != "" && pkceS256(verifier) != entry.CodeChallenge {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
			return
		}
		accessToken, err := randomToken(32)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "server_error"})
			return
		}
		store.mu.Lock()
		store.tokens[accessToken] = time.Now().Add(oauthTokenTTL)
		store.mu.Unlock()
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token": accessToken,
			"token_type":   "Bearer",
			"expires_in":   int(oauthTokenTTL.Seconds()),
		})
	})

	protected := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isAuthorized(r) {
			origin := requestOrigin(r, hc.PublicURL)
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource"`, origin))
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		mcpHandler.ServeHTTP(w, r)
	})
	mux.Handle("/mcp", protected)
	mux.Handle("/mcp/", protected)
	return mux, nil
}

func clientAllowsRedirect(store *oauthStore, clientID, redirectURI string) bool {
	if clientID == "" {
		return false
	}
	store.mu.Lock()
	c, ok := store.clients[clientID]
	store.mu.Unlock()
	if !ok {
		return false
	}
	for _, u := range c.RedirectURIs {
		if u == redirectURI {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// ServeHTTP runs the bound hands MCP server over Streamable HTTP until ctx is
// done.
func ServeHTTP(ctx context.Context, cfg ServerConfig, hcfg HTTPConfig) error {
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
