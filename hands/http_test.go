package hands

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func startHTTPServer(t *testing.T, hcfg HTTPConfig) *httptest.Server {
	t.Helper()
	if hcfg.Addr == "" {
		hcfg.Addr = "127.0.0.1:0"
	}
	if hcfg.StorePath == "" {
		hcfg.StorePath = filepath.Join(t.TempDir(), "oauth.json")
	}
	h, err := NewHTTPHandler(ServerConfig{
		SessionID: "http-test",
		CWD:       t.TempDir(),
	}, hcfg)
	if err != nil {
		t.Fatalf("NewHTTPHandler: %v", err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts
}

func testHTTPServer(t *testing.T, tok, pub string) *httptest.Server {
	t.Helper()
	return startHTTPServer(t, HTTPConfig{
		Addr:      "127.0.0.1:0",
		Token:     tok,
		PublicURL: pub,
	})
}

func noRedirectClient() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func registerClient(t *testing.T, base, redirect, name string) string {
	t.Helper()
	payload := map[string]any{"redirect_uris": []string{redirect}}
	if name != "" {
		payload["client_name"] = name
	}
	data, _ := json.Marshal(payload)
	resp, err := http.Post(base+"/oauth/register", "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var reg struct {
		ClientID string `json:"client_id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&reg)
	if resp.StatusCode != http.StatusCreated || reg.ClientID == "" {
		t.Fatalf("register = %d client_id=%q", resp.StatusCode, reg.ClientID)
	}
	return reg.ClientID
}

func registerStatus(t *testing.T, base, redirect string) int {
	t.Helper()
	data, _ := json.Marshal(map[string]any{"redirect_uris": []string{redirect}})
	resp, err := http.Post(base+"/oauth/register", "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

var csrfInputRE = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func authorizePage(t *testing.T, base, clientID, redirect, challenge, state string) (string, string) {
	t.Helper()
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirect},
		"state":                 {state},
		"code_challenge_method": {"S256"},
	}
	if challenge != "" {
		q.Set("code_challenge", challenge)
	}
	resp, err := http.Get(base + "/oauth/authorize?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authorize page = %d body=%s", resp.StatusCode, body)
	}
	m := csrfInputRE.FindStringSubmatch(string(body))
	if len(m) != 2 || m[1] == "" {
		t.Fatalf("authorize page has no csrf: %s", body)
	}
	return m[1], string(body)
}

func authorizeValues(clientID, redirect, challenge, state, csrf, token string) url.Values {
	return url.Values{
		"client_id":             {clientID},
		"redirect_uri":          {redirect},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"csrf":                  {csrf},
		"token":                 {token},
	}
}

func postAuthorize(t *testing.T, base string, vals url.Values) (*http.Response, string) {
	t.Helper()
	resp, err := noRedirectClient().PostForm(base+"/oauth/authorize", vals)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(body)
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	Error        string `json:"error"`
}

func exchangeCode(t *testing.T, base, clientID, redirect, code, verifier string) (int, tokenResponse) {
	t.Helper()
	resp, err := http.PostForm(base+"/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {clientID},
		"redirect_uri":  {redirect},
		"code_verifier": {verifier},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var tok tokenResponse
	_ = json.NewDecoder(resp.Body).Decode(&tok)
	return resp.StatusCode, tok
}

func refreshLogin(t *testing.T, base, clientID, refresh string) (int, tokenResponse) {
	t.Helper()
	resp, err := http.PostForm(base+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refresh},
		"client_id":     {clientID},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var tok tokenResponse
	_ = json.NewDecoder(resp.Body).Decode(&tok)
	return resp.StatusCode, tok
}

type loginResult struct {
	ClientID     string
	Redirect     string
	Verifier     string
	AccessToken  string
	RefreshToken string
}

func fullLogin(t *testing.T, base, secret, redirect string) loginResult {
	t.Helper()
	clientID := registerClient(t, base, redirect, "Claude Web")
	verifier := "my-pkce-verifier-string-1234567890"
	challenge := pkceS256(verifier)
	csrf, _ := authorizePage(t, base, clientID, redirect, challenge, "xyz")
	resp, body := postAuthorize(t, base, authorizeValues(clientID, redirect, challenge, "xyz", csrf, secret))
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("authorize = %d body=%s, want 302", resp.StatusCode, body)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	code := loc.Query().Get("code")
	if code == "" || loc.Query().Get("state") != "xyz" {
		t.Fatalf("unexpected redirect %q", loc.String())
	}
	status, tok := exchangeCode(t, base, clientID, redirect, code, verifier)
	if status != http.StatusOK || tok.AccessToken == "" || tok.RefreshToken == "" {
		t.Fatalf("token exchange = %d tok=%+v", status, tok)
	}
	return loginResult{ClientID: clientID, Redirect: redirect, Verifier: verifier, AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken}
}

func mcpStatus(t *testing.T, base, bearer string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, base+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.String()
}

func TestHTTPRejectsWeakToken(t *testing.T) {
	_, err := NewHTTPHandler(ServerConfig{SessionID: "s", CWD: t.TempDir()}, HTTPConfig{Addr: "127.0.0.1:9888", Token: "short"})
	if err == nil || !strings.Contains(err.Error(), "at least") {
		t.Fatalf("expected weak token error, got %v", err)
	}
}

func TestHTTPHealthAndAuthChallenge(t *testing.T) {
	ts := testHTTPServer(t, "test-bearer-token-123456", "https://mac.tailnet.ts.net")

	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz = %d, want 200", resp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth /mcp = %d, want 401", resp2.StatusCode)
	}
	wa := resp2.Header.Get("WWW-Authenticate")
	if !strings.Contains(wa, "https://mac.tailnet.ts.net/.well-known/oauth-protected-resource") {
		t.Fatalf("WWW-Authenticate = %q", wa)
	}

	reqBad, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{}`))
	reqBad.Header.Set("Authorization", "Bearer wrong-token-value-99999")
	resp3, err := http.DefaultClient.Do(reqBad)
	if err != nil {
		t.Fatal(err)
	}
	defer resp3.Body.Close()
	if resp3.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong bearer /mcp = %d, want 401", resp3.StatusCode)
	}
}

func TestHTTPStreamableMCPAndOAuthPKCE(t *testing.T) {
	secret := "super-secret-owner-token-987654"
	ts := testHTTPServer(t, secret, "https://mac.tailnet.ts.net")

	// 1. The owner passphrase is no longer accepted as a Bearer token on /mcp.
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"0.0.1"}}}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(initBody))
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("static bearer /mcp = %d body=%s, want 401", resp.StatusCode, buf.String())
	}

	// 2. OAuth metadata + DCR rejects insecure redirect URIs.
	metaResp, err := http.Get(ts.URL + "/.well-known/oauth-authorization-server")
	if err != nil {
		t.Fatal(err)
	}
	metaBody, _ := io.ReadAll(metaResp.Body)
	_ = metaResp.Body.Close()
	if !strings.Contains(string(metaBody), `"refresh_token"`) || !strings.Contains(string(metaBody), `"offline_access"`) {
		t.Fatalf("metadata missing refresh/offline_access: %s", metaBody)
	}

	badReg, err := http.Post(ts.URL+"/oauth/register", "application/json", strings.NewReader(`{"redirect_uris":["http://evil.example/cb"]}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = badReg.Body.Close()
	if badReg.StatusCode != http.StatusBadRequest {
		t.Fatalf("insecure redirect = %d, want 400", badReg.StatusCode)
	}

	regResp, err := http.Post(ts.URL+"/oauth/register", "application/json", strings.NewReader(`{"redirect_uris":["https://claude.ai/api/mcp/auth_callback"]}`))
	if err != nil {
		t.Fatal(err)
	}
	var reg struct {
		ClientID string `json:"client_id"`
	}
	_ = json.NewDecoder(regResp.Body).Decode(&reg)
	_ = regResp.Body.Close()
	if regResp.StatusCode != http.StatusCreated || reg.ClientID == "" {
		t.Fatalf("register = %d client_id=%q", regResp.StatusCode, reg.ClientID)
	}

	// 3. Authorize with wrong passphrase fails with 401.
	verifier := "my-pkce-verifier-string-1234567890"
	challenge := pkceS256(verifier)
	noRedirect := noRedirectClient()

	csrf, _ := authorizePage(t, ts.URL, reg.ClientID, "https://claude.ai/api/mcp/auth_callback", challenge, "xyz")
	badAuth, err := noRedirect.PostForm(ts.URL+"/oauth/authorize", url.Values{
		"client_id":             {reg.ClientID},
		"redirect_uri":          {"https://claude.ai/api/mcp/auth_callback"},
		"state":                 {"xyz"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"csrf":                  {csrf},
		"token":                 {"wrong-passphrase-value"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = badAuth.Body.Close()
	if badAuth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad authorize = %d, want 401", badAuth.StatusCode)
	}

	// 4. Authorize with right token issues redirect with single-use code.
	csrf, _ = authorizePage(t, ts.URL, reg.ClientID, "https://claude.ai/api/mcp/auth_callback", challenge, "xyz")
	authResp, err := noRedirect.PostForm(ts.URL+"/oauth/authorize", url.Values{
		"client_id":             {reg.ClientID},
		"redirect_uri":          {"https://claude.ai/api/mcp/auth_callback"},
		"state":                 {"xyz"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"csrf":                  {csrf},
		"token":                 {secret},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = authResp.Body.Close()
	if authResp.StatusCode != http.StatusFound {
		t.Fatalf("authorize = %d, want 302", authResp.StatusCode)
	}
	loc, err := url.Parse(authResp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	code := loc.Query().Get("code")
	if code == "" || loc.Query().Get("state") != "xyz" {
		t.Fatalf("unexpected redirect %q", loc.String())
	}

	// 5. Exchange code with bad PKCE verifier fails.
	badTok, err := http.PostForm(ts.URL+"/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {reg.ClientID},
		"redirect_uri":  {"https://claude.ai/api/mcp/auth_callback"},
		"code_verifier": {"wrong-verifier"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = badTok.Body.Close()
	if badTok.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad pkce token = %d, want 400", badTok.StatusCode)
	}

	// 6. Replay with valid verifier fails (code is single-use). Re-issue and exchange cleanly.
	csrf, _ = authorizePage(t, ts.URL, reg.ClientID, "https://claude.ai/api/mcp/auth_callback", challenge, "xyz")
	authResp2, _ := noRedirect.PostForm(ts.URL+"/oauth/authorize", url.Values{
		"client_id":             {reg.ClientID},
		"redirect_uri":          {"https://claude.ai/api/mcp/auth_callback"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"csrf":                  {csrf},
		"token":                 {secret},
	})
	_ = authResp2.Body.Close()
	loc2, _ := url.Parse(authResp2.Header.Get("Location"))
	tokResp, err := http.PostForm(ts.URL+"/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {loc2.Query().Get("code")},
		"client_id":     {reg.ClientID},
		"redirect_uri":  {"https://claude.ai/api/mcp/auth_callback"},
		"code_verifier": {verifier},
	})
	if err != nil {
		t.Fatal(err)
	}
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
	}
	_ = json.NewDecoder(tokResp.Body).Decode(&tok)
	_ = tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusOK || tok.AccessToken == "" || tok.RefreshToken == "" || tok.TokenType != "Bearer" || tok.ExpiresIn != 3600 {
		t.Fatalf("token exchange = %d tok=%+v", tokResp.StatusCode, tok)
	}

	// 7. OAuth-issued Bearer token works against /mcp.
	listReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`))
	listReq.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	listReq.Header.Set("Content-Type", "application/json")
	listReq.Header.Set("Accept", "application/json, text/event-stream")
	listResp, err := http.DefaultClient.Do(listReq)
	if err != nil {
		t.Fatal(err)
	}
	var listBuf bytes.Buffer
	_, _ = listBuf.ReadFrom(listResp.Body)
	_ = listResp.Body.Close()
	if listResp.StatusCode != http.StatusOK || !strings.Contains(listBuf.String(), `"read_file"`) {
		t.Fatalf("oauth /mcp tools/list = %d body=%s", listResp.StatusCode, listBuf.String())
	}
}

func TestOAuthRestartKeepsLogin(t *testing.T) {
	secret := "restart-secret-owner-token-123456"
	storePath := filepath.Join(t.TempDir(), "state", "oauth.json")
	redirect := "https://claude.ai/api/mcp/auth_callback"

	base1 := startHTTPServer(t, HTTPConfig{Token: secret, PublicURL: "https://mac.tailnet.ts.net", StorePath: storePath})
	res := fullLogin(t, base1.URL, secret, redirect)
	if code, body := mcpStatus(t, base1.URL, res.AccessToken); code != http.StatusOK || !strings.Contains(body, `"read_file"`) {
		t.Fatalf("before restart /mcp = %d body=%s", code, body)
	}
	base1.Close()

	base2 := startHTTPServer(t, HTTPConfig{Token: secret, PublicURL: "https://mac.tailnet.ts.net", StorePath: storePath})
	if code, body := mcpStatus(t, base2.URL, res.AccessToken); code != http.StatusOK || !strings.Contains(body, `"read_file"`) {
		t.Fatalf("after restart /mcp = %d body=%s", code, body)
	}
	// Refresh token also survives restart and can be exchanged.
	status, tok2 := refreshLogin(t, base2.URL, res.ClientID, res.RefreshToken)
	if status != http.StatusOK || tok2.AccessToken == "" || tok2.RefreshToken == "" || tok2.RefreshToken == res.RefreshToken {
		t.Fatalf("refresh after restart = %d tok=%+v", status, tok2)
	}
	if code, body := mcpStatus(t, base2.URL, tok2.AccessToken); code != http.StatusOK {
		t.Fatalf("refreshed token /mcp = %d body=%s", code, body)
	}
}

func TestOAuthRefreshRotatesAndReuseCancels(t *testing.T) {
	secret := "refresh-secret-owner-token-123456"
	base := startHTTPServer(t, HTTPConfig{Token: secret, PublicURL: "https://mac.tailnet.ts.net"})
	res := fullLogin(t, base.URL, secret, "https://callback.mistral.ai/v1/integrations_auth/oauth2_callback")

	status, tok2 := refreshLogin(t, base.URL, res.ClientID, res.RefreshToken)
	if status != http.StatusOK || tok2.AccessToken == "" || tok2.RefreshToken == "" {
		t.Fatalf("first refresh = %d tok=%+v", status, tok2)
	}
	if tok2.AccessToken == res.AccessToken || tok2.RefreshToken == res.RefreshToken {
		t.Fatalf("refresh did not rotate tokens")
	}
	if code, body := mcpStatus(t, base.URL, tok2.AccessToken); code != http.StatusOK {
		t.Fatalf("rotated access token /mcp = %d body=%s", code, body)
	}

	// Reusing the old refresh token cancels the whole login.
	statusReuse, _ := refreshLogin(t, base.URL, res.ClientID, res.RefreshToken)
	if statusReuse != http.StatusBadRequest {
		t.Fatalf("old refresh reuse = %d, want 400", statusReuse)
	}
	if status, _ := refreshLogin(t, base.URL, res.ClientID, tok2.RefreshToken); status != http.StatusBadRequest {
		t.Fatalf("current refresh after reuse = %d, want 400", status)
	}
	if code, _ := mcpStatus(t, base.URL, tok2.AccessToken); code != http.StatusUnauthorized {
		t.Fatalf("access after reuse = %d, want 401", code)
	}
}

func TestOAuthRedirectHostAllowList(t *testing.T) {
	base := startHTTPServer(t, HTTPConfig{Token: "redirect-secret-owner-token-123456", PublicURL: "https://mac.tailnet.ts.net"})
	bad := []string{
		"https://evil.example/callback",
		"http://claude.ai/callback",
		"https://claude.ai.evil.example/callback",
		"https://claude.ai:8443/callback",
		"https://claude.ai@evil.example/callback",
	}
	for _, redirect := range bad {
		if code := registerStatus(t, base.URL, redirect); code != http.StatusBadRequest {
			t.Fatalf("redirect %q = %d, want 400", redirect, code)
		}
	}
	good := []string{
		"https://claude.ai/api/mcp/auth_callback",
		"https://claude.com/api/mcp/auth_callback",
		"https://chat.mistral.ai/oauth/callback",
		"https://chatgpt.com/connector/oauth/callback",
	}
	for _, redirect := range good {
		if code := registerStatus(t, base.URL, redirect); code != http.StatusCreated {
			t.Fatalf("redirect %q = %d, want 201", redirect, code)
		}
	}

	custom := startHTTPServer(t, HTTPConfig{
		Token:                "custom-host-secret-token-123456",
		PublicURL:            "https://mac.tailnet.ts.net",
		AllowedRedirectHosts: []string{"example.test"},
	})
	if code := registerStatus(t, custom.URL, "https://example.test/cb"); code != http.StatusCreated {
		t.Fatalf("custom host = %d, want 201", code)
	}
	if code := registerStatus(t, custom.URL, "https://claude.ai/cb"); code != http.StatusBadRequest {
		t.Fatalf("claude host when not allowed = %d, want 400", code)
	}
}

func TestOAuthRequiresPKCES256(t *testing.T) {
	base := startHTTPServer(t, HTTPConfig{Token: "pkce-secret-owner-token-123456", PublicURL: "https://mac.tailnet.ts.net"})
	redirect := "https://claude.ai/api/mcp/auth_callback"
	clientID := registerClient(t, base.URL, redirect, "Claude")

	q := url.Values{
		"response_type": {"code"},
		"client_id":     {clientID},
		"redirect_uri":  {redirect},
		"state":         {"s"},
	}
	resp, err := http.Get(base.URL + "/oauth/authorize?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing PKCE GET = %d, want 400", resp.StatusCode)
	}

	challenge := pkceS256("verifier-string-1234567890")
	for _, method := range []string{"", "plain"} {
		q.Set("code_challenge", challenge)
		if method != "" {
			q.Set("code_challenge_method", method)
		}
		resp, err := http.Get(base.URL + "/oauth/authorize?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("PKCE method %q GET = %d, want 400", method, resp.StatusCode)
		}
	}

	// A CSRF value obtained with a valid PKCE request cannot be used to submit
	// an approval that drops PKCE.
	csrf, _ := authorizePage(t, base.URL, clientID, redirect, challenge, "s")
	vals := authorizeValues(clientID, redirect, challenge, "s", csrf, "pkce-secret-owner-token-123456")
	vals.Del("code_challenge")
	posted, _ := postAuthorize(t, base.URL, vals)
	if posted.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing PKCE POST = %d, want 400", posted.StatusCode)
	}
}

func TestOAuthApprovalPageEscapesAndCSRFIsOneTime(t *testing.T) {
	secret := "approval-secret-owner-token-123456"
	base := startHTTPServer(t, HTTPConfig{Token: secret, PublicURL: "https://mac.tailnet.ts.net"})
	redirect := "https://claude.ai/api/mcp/auth_callback"
	clientID := registerClient(t, base.URL, redirect, `<script>alert(1)</script> Claude`)

	verifier := "approval-verifier-string-1234567890"
	challenge := pkceS256(verifier)
	csrf, _ := authorizePage(t, base.URL, clientID, redirect, challenge, "st")

	// Check headers and escaped page content on a fresh GET.
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirect},
		"state":                 {"st"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	resp, err := http.Get(base.URL + "/oauth/authorize?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	body := string(bodyBytes)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("page = %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Frame-Options") != "DENY" {
		t.Fatalf("X-Frame-Options = %q", resp.Header.Get("X-Frame-Options"))
	}
	if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Security-Policy")), "frame-ancestors 'none'") {
		t.Fatalf("CSP = %q", resp.Header.Get("Content-Security-Policy"))
	}
	if strings.Contains(body, `<script>alert(1)</script>`) || !strings.Contains(body, `&lt;script&gt;alert(1)&lt;/script&gt;`) {
		t.Fatalf("client name not escaped: %s", body)
	}
	if !strings.Contains(body, "claude.ai") {
		t.Fatalf("page does not show return host: %s", body)
	}
	if !strings.Contains(body, clientID) {
		t.Fatalf("page does not show client id: %s", body)
	}
	if csrf == "" {
		t.Fatal("missing csrf")
	}

	// First POST consumes the CSRF value (and fails on the wrong passphrase).
	posted, _ := postAuthorize(t, base.URL, authorizeValues(clientID, redirect, challenge, "st", csrf, "wrong-secret-value"))
	if posted.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong pass = %d, want 401", posted.StatusCode)
	}
	// Reusing the same CSRF value is refused.
	posted2, _ := postAuthorize(t, base.URL, authorizeValues(clientID, redirect, challenge, "st", csrf, secret))
	if posted2.StatusCode != http.StatusForbidden {
		t.Fatalf("reused csrf = %d, want 403", posted2.StatusCode)
	}
}

func TestOAuthApprovalLockout(t *testing.T) {
	secret := "lockout-secret-owner-token-123456"
	base := startHTTPServer(t, HTTPConfig{Token: secret, PublicURL: "https://mac.tailnet.ts.net"})
	redirect := "https://claude.ai/api/mcp/auth_callback"
	clientID := registerClient(t, base.URL, redirect, "Mistral Web")
	verifier := "lockout-verifier-string-1234567890"
	challenge := pkceS256(verifier)

	for i := 0; i < 10; i++ {
		csrf, _ := authorizePage(t, base.URL, clientID, redirect, challenge, "st")
		resp, _ := postAuthorize(t, base.URL, authorizeValues(clientID, redirect, challenge, "st", csrf, "definitely-wrong-secret-"+string(rune('A'+i))))
		if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("wrong attempt %d = %d", i+1, resp.StatusCode)
		}
	}

	// Correct passphrase is refused while approval is locked.
	resp, _ := postAuthorize(t, base.URL, authorizeValues(clientID, redirect, challenge, "st", "unused-csrf", secret))
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("correct passphrase during lockout = %d, want 429", resp.StatusCode)
	}
}

func TestOAuthCallerKeyUsesClientIDOrRemoteHost(t *testing.T) {
	s := newOAuthStore(filepath.Join(t.TempDir(), "oauth.json"))
	c, err := s.registerClient("Claude", []string{"https://claude.ai/cb"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "http://example.test/oauth/authorize", nil)
	r.RemoteAddr = "203.0.113.5:54321"
	if got := oauthCallerKey(s, c.ID, r); got != "client:"+c.ID {
		t.Fatalf("registered client key = %q, want client:%s", got, c.ID)
	}
	if got := oauthCallerKey(s, "", r); got != "host:203.0.113.5" {
		t.Fatalf("empty client key = %q, want host:203.0.113.5", got)
	}
	if got := oauthCallerKey(s, "not-registered", r); got != "host:203.0.113.5" {
		t.Fatalf("unregistered client key = %q, want host:203.0.113.5", got)
	}
}

func TestOAuthApprovalLockoutIsPerClient(t *testing.T) {
	secret := "scoped-lockout-owner-token-123456"
	base := startHTTPServer(t, HTTPConfig{Token: secret, PublicURL: "https://mac.tailnet.ts.net"})
	redirect := "https://claude.ai/api/mcp/auth_callback"
	stranger := registerClient(t, base.URL, redirect, "Stranger")
	victim := registerClient(t, base.URL, redirect, "Claude Web")
	challenge := pkceS256("scoped-lockout-verifier-123456")

	for i := 0; i < maxFailedApprovals; i++ {
		csrf, _ := authorizePage(t, base.URL, stranger, redirect, challenge, "st")
		resp, _ := postAuthorize(t, base.URL, authorizeValues(stranger, redirect, challenge, "st", csrf, "wrong-secret-"+string(rune('A'+i))))
		if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("wrong attempt %d = %d", i+1, resp.StatusCode)
		}
	}
	// Correct passphrase for the stranger is refused while its approval is locked.
	resp, _ := postAuthorize(t, base.URL, authorizeValues(stranger, redirect, challenge, "st", "unused-csrf", secret))
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("stranger during own lockout = %d, want 429", resp.StatusCode)
	}
	// Another client's approval still works with the correct passphrase.
	csrf, _ := authorizePage(t, base.URL, victim, redirect, challenge, "st")
	resp, body := postAuthorize(t, base.URL, authorizeValues(victim, redirect, challenge, "st", csrf, secret))
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("other client during stranger lockout = %d body=%s, want 302", resp.StatusCode, body)
	}
}

func TestOAuthEndpointsRateLimited(t *testing.T) {
	secret := "ratelimit-secret-owner-token-123456"
	redirect := "https://claude.ai/api/mcp/auth_callback"

	// Registration is rate limited per host, and trips only past the limit.
	// Bad redirect URIs avoid the store fsync but still count against the limit.
	regBase := startHTTPServer(t, HTTPConfig{Token: secret, PublicURL: "https://mac.tailnet.ts.net"})
	for i := 0; i < oauthRateBurst; i++ {
		if code := registerStatus(t, regBase.URL, "http://evil.example/cb"); code != http.StatusBadRequest {
			t.Fatalf("register %d = %d, want 400 under limit", i+1, code)
		}
	}
	data, _ := json.Marshal(map[string]any{"redirect_uris": []string{redirect}})
	over, err := http.Post(regBase.URL+"/oauth/register", "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	overBody, _ := io.ReadAll(over.Body)
	_ = over.Body.Close()
	if over.StatusCode != http.StatusTooManyRequests || strings.Contains(string(overBody), "<html") || !strings.Contains(string(overBody), "too many requests") {
		t.Fatalf("register over limit = %d body=%s, want plain 429", over.StatusCode, overBody)
	}

	// Authorization page and submit share a bucket keyed by the caller.
	base := startHTTPServer(t, HTTPConfig{Token: secret, PublicURL: "https://mac.tailnet.ts.net"})
	clientID := registerClient(t, base.URL, redirect, "Claude Web")
	challenge := pkceS256("ratelimit-verifier-string-123456")
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirect},
		"state":                 {"st"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	for i := 0; i < oauthRateBurst; i++ {
		resp, err := http.Get(base.URL + "/oauth/authorize?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("authorize page %d = %d, want 200", i+1, resp.StatusCode)
		}
	}
	authorizeOver, err := http.Get(base.URL + "/oauth/authorize?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	authorizeBody, _ := io.ReadAll(authorizeOver.Body)
	_ = authorizeOver.Body.Close()
	if authorizeOver.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(authorizeBody), "too many requests") {
		t.Fatalf("authorize over limit = %d body=%s, want plain 429", authorizeOver.StatusCode, authorizeBody)
	}
	postOver, postBody := postAuthorize(t, base.URL, authorizeValues(clientID, redirect, challenge, "st", "unused-csrf", secret))
	if postOver.StatusCode != http.StatusTooManyRequests || !strings.Contains(postBody, "too many requests") {
		t.Fatalf("authorize submit over limit = %d body=%s, want plain 429", postOver.StatusCode, postBody)
	}

	// A normal single sign-in never trips either limit.
	normal := startHTTPServer(t, HTTPConfig{Token: secret, PublicURL: "https://mac.tailnet.ts.net"})
	res := fullLogin(t, normal.URL, secret, redirect)
	if res.AccessToken == "" || res.RefreshToken == "" {
		t.Fatal("normal sign-in failed under rate limits")
	}
}

func TestOAuthDamagedStoreMeansNobodyLoggedIn(t *testing.T) {
	secret := "damaged-secret-owner-token-123456"
	storePath := filepath.Join(t.TempDir(), "state", "oauth.json")
	base1 := startHTTPServer(t, HTTPConfig{Token: secret, PublicURL: "https://mac.tailnet.ts.net", StorePath: storePath})
	res := fullLogin(t, base1.URL, secret, "https://claude.ai/api/mcp/auth_callback")
	base1.Close()

	if err := os.WriteFile(storePath, []byte("{this is not valid json"), 0o600); err != nil {
		t.Fatal(err)
	}
	base2 := startHTTPServer(t, HTTPConfig{Token: secret, PublicURL: "https://mac.tailnet.ts.net", StorePath: storePath})
	if code, _ := mcpStatus(t, base2.URL, res.AccessToken); code != http.StatusUnauthorized {
		t.Fatalf("damaged store access = %d, want 401", code)
	}
	if status, _ := refreshLogin(t, base2.URL, res.ClientID, res.RefreshToken); status != http.StatusBadRequest {
		t.Fatalf("damaged store refresh = %d, want 400", status)
	}
}

func TestOAuthRevokedLoginRefused(t *testing.T) {
	secret := "revoke-secret-owner-token-123456"
	base := startHTTPServer(t, HTTPConfig{Token: secret, PublicURL: "https://mac.tailnet.ts.net"})
	res := fullLogin(t, base.URL, secret, "https://claude.ai/api/mcp/auth_callback")

	logins, err := ListLogins()
	if err != nil {
		t.Fatalf("ListLogins: %v", err)
	}
	var found string
	for _, l := range logins {
		if l.ClientID == res.ClientID {
			found = l.ID
		}
	}
	if found == "" {
		t.Fatalf("login for client %s not listed: %+v", res.ClientID, logins)
	}
	if err := RevokeLogin(found); err != nil {
		t.Fatalf("RevokeLogin: %v", err)
	}
	if code, _ := mcpStatus(t, base.URL, res.AccessToken); code != http.StatusUnauthorized {
		t.Fatalf("revoked access = %d, want 401", code)
	}
	if status, _ := refreshLogin(t, base.URL, res.ClientID, res.RefreshToken); status != http.StatusBadRequest {
		t.Fatalf("revoked refresh = %d, want 400", status)
	}
}

func TestOAuthFailedLoginLoggedWithoutSecret(t *testing.T) {
	secret := "logged-failure-owner-token-123456"
	wrong := "wrong-passphrase-marker-abcdef"
	base := startHTTPServer(t, HTTPConfig{Token: secret, PublicURL: "https://mac.tailnet.ts.net"})
	redirect := "https://claude.ai/api/mcp/auth_callback"
	clientID := registerClient(t, base.URL, redirect, "Claude Web")
	challenge := pkceS256("log-verifier-string-1234567890")
	csrf, _ := authorizePage(t, base.URL, clientID, redirect, challenge, "st")

	oldStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	resp, _ := postAuthorize(t, base.URL, authorizeValues(clientID, redirect, challenge, "st", csrf, wrong))
	_ = w.Close()
	os.Stderr = oldStderr
	out, _ := io.ReadAll(r)
	_ = r.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong pass = %d, want 401", resp.StatusCode)
	}
	logged := string(out)
	if !strings.Contains(logged, "oauth") || !strings.Contains(logged, clientID) {
		t.Fatalf("failed login not logged with client id: %q", logged)
	}
	if strings.Contains(logged, wrong) || strings.Contains(logged, secret) {
		t.Fatalf("failed login log leaked secret: %q", logged)
	}
}

func TestOAuthRequestBodiesCapped(t *testing.T) {
	base := startHTTPServer(t, HTTPConfig{Token: "body-cap-secret-owner-token-123456", PublicURL: "https://mac.tailnet.ts.net"})
	huge := strings.Repeat("a", maxOAuthBody+1024)
	resp, err := http.Post(base.URL+"/oauth/register", "application/json", strings.NewReader(`{"redirect_uris":["https://claude.ai/cb"],"client_name":"`+huge+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		t.Fatalf("oversized register = %d, want error", resp.StatusCode)
	}

	resp2, err := http.PostForm(base.URL+"/oauth/token", url.Values{
		"grant_type": {"authorization_code"},
		"code":       {huge},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode == http.StatusOK {
		t.Fatalf("oversized token = %d, want error", resp2.StatusCode)
	}
}

func TestRequestOriginIgnoresForwardedHeadersByDefault(t *testing.T) {
	r := httptest.NewRequest("GET", "http://127.0.0.1:9888/mcp", nil)
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("X-Forwarded-Host", "attacker.example")
	if got := requestOrigin(r, "", false); got != "http://127.0.0.1:9888" {
		t.Fatalf("untrusted origin = %q, want the real host", got)
	}
	if got := requestOrigin(r, "", true); got != "https://attacker.example" {
		t.Fatalf("trusted origin = %q, want the header to be honoured", got)
	}
	if got := requestOrigin(r, "https://fixed.example", true); got != "https://fixed.example" {
		t.Fatalf("configured origin = %q, want the configured value", got)
	}
}

// mcpToolCall sends one tools/call to the stateless Streamable HTTP door and
// decodes the tool's JSON result from either an SSE data line or a plain JSON
// response. It returns the decoded result map and the raw HTTP body.
func mcpToolCall(t *testing.T, base, bearer, name string, args map[string]any) (map[string]any, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	req, _ := http.NewRequest(http.MethodPost, base+"/mcp", bytes.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	rawBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s /mcp status = %d body=%s", name, resp.StatusCode, rawBody)
	}
	raw := rawBody
	if bytes.Contains(rawBody, []byte("data:")) {
		for _, line := range strings.Split(string(rawBody), "\n") {
			if strings.HasPrefix(line, "data:") {
				raw = []byte(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
				break
			}
		}
	}
	var msg struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error any `json:"error"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		t.Fatalf("%s decode %q: %v", name, raw, err)
	}
	if msg.Error != nil {
		t.Fatalf("%s JSON-RPC error: %v", name, msg.Error)
	}
	if len(msg.Result.Content) == 0 {
		t.Fatalf("%s response has no content: %s", name, rawBody)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(msg.Result.Content[0].Text), &out); err != nil {
		t.Fatalf("%s tool text is not JSON: %q", name, msg.Result.Content[0].Text)
	}
	return out, string(rawBody)
}

// resultCount reads an integer count from a decoded JSON tool result.
func resultCount(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	}
	return -1
}

func TestHTTPOwnersIsolateSessions(t *testing.T) {
	withMode(t, "trusted")
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	allowPath := filepath.Join(stateRoot, "allow.json")
	t.Setenv("HANDCIUM_STATE_PATH", filepath.Join(stateRoot, "state.json"))
	t.Setenv("HANDCIUM_ALLOW_PATH", allowPath)
	t.Setenv("HANDCIUM_RELATED_PATH", filepath.Join(stateRoot, "related.json"))
	if err := os.WriteFile(filepath.Join(cwd, "id.txt"), []byte("http-cwd"), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := "owner-http-secret-token-123456"
	h, err := NewHTTPHandler(ServerConfig{SessionID: "hands-http", CWD: cwd}, HTTPConfig{
		Addr:      "127.0.0.1:0",
		Token:     secret,
		PublicURL: "https://mac.tailnet.ts.net",
		StorePath: filepath.Join(stateRoot, "oauth.json"),
	})
	if err != nil {
		t.Fatalf("NewHTTPHandler: %v", err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)

	// The door's base session grant mirrors `web on`: it covers approved
	// owners on the door's folder. Per-owner grant isolation is tested in
	// TestOwnersKeepOwnWorkingFolderAndGrants.
	seed := map[string]allowGrant{
		"hands-http": {
			CWD:     cwd,
			Expires: float64(time.Now().Add(15 * time.Minute).Unix()),
			Allow:   []string{"run", "write"},
		},
	}
	seedBytes, _ := json.Marshal(seed)
	if err := os.WriteFile(allowPath, seedBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	redirect := "https://claude.ai/api/mcp/auth_callback"
	loginA := fullLogin(t, ts.URL, secret, redirect)
	loginB := fullLogin(t, ts.URL, secret, redirect)

	// Both approved owners have a working server through the same door.
	readA, _ := mcpToolCall(t, ts.URL, loginA.AccessToken, "read_file", map[string]any{"path": "id.txt"})
	if readA["ok"] != true || !strings.Contains(jsonString(readA), "http-cwd") {
		t.Fatalf("A read_file = %v", readA)
	}
	readB, _ := mcpToolCall(t, ts.URL, loginB.AccessToken, "read_file", map[string]any{"path": "id.txt"})
	if readB["ok"] != true || !strings.Contains(jsonString(readB), "http-cwd") {
		t.Fatalf("B read_file = %v", readB)
	}

	// A starts a background job that prints a secret.
	runA, _ := mcpToolCall(t, ts.URL, loginA.AccessToken, "run_command", map[string]any{
		"command": "printf 'SECRET-HTTP-JOB-A\\n'; sleep 1.2", "timeout_s": 0.2,
	})
	jobA, _ := runA["job"].(string)
	if runA["ok"] != true || jobA == "" {
		t.Fatalf("A run_command = %v, want a job", runA)
	}
	// B cannot read A's job, and the refusal carries no A content.
	refusedJob, refusedJobBody := mcpToolCall(t, ts.URL, loginB.AccessToken, "job_output", map[string]any{"job_id": jobA, "tail_lines": 100})
	if refusedJob["ok"] != false || !strings.Contains(jsonString(refusedJob), "not yours") {
		t.Fatalf("B job_output(A) = %v, want not yours", refusedJob)
	}
	if strings.Contains(refusedJobBody, "SECRET-HTTP-JOB-A") || strings.Contains(refusedJobBody, cwd) {
		t.Fatalf("B job refusal leaked A content: %s", refusedJobBody)
	}
	// A can read its own job output.
	deadline := time.Now().Add(5 * time.Second)
	for {
		out, _ := mcpToolCall(t, ts.URL, loginA.AccessToken, "job_output", map[string]any{"job_id": jobA, "tail_lines": 100})
		if out["ok"] != true {
			t.Fatalf("A job_output(A) = %v", out)
		}
		if txt, _ := out["output"].(string); strings.Contains(txt, "SECRET-HTTP-JOB-A") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("A never saw own job output: %v", out)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// A hands over a step; B cannot see or mark it.
	stepA, _ := mcpToolCall(t, ts.URL, loginA.AccessToken, "step_for_you", map[string]any{
		"command": "echo SECRET-HTTP-STEP-A", "expect": "expect-HTTP-A", "why": "A only",
	})
	idA, _ := stepA["id"].(string)
	if stepA["ok"] != true || idA == "" {
		t.Fatalf("A step_for_you = %v", stepA)
	}
	waitB, waitBBody := mcpToolCall(t, ts.URL, loginB.AccessToken, "waiting_steps", map[string]any{})
	if waitB["ok"] != true || resultCount(waitB["count"]) != 0 {
		t.Fatalf("B waiting_steps = %v, want 0", waitB)
	}
	for _, leak := range []string{idA, "SECRET-HTTP-STEP-A", "expect-HTTP-A"} {
		if strings.Contains(waitBBody, leak) {
			t.Fatalf("B waiting_steps leaked %q: %s", leak, waitBBody)
		}
	}
	refusedStep, refusedStepBody := mcpToolCall(t, ts.URL, loginB.AccessToken, "step_done", map[string]any{
		"step_id": idA, "result": "B tampered",
	})
	if refusedStep["ok"] != false || !strings.Contains(jsonString(refusedStep), "not yours") {
		t.Fatalf("B step_done(A) = %v, want not yours", refusedStep)
	}
	if strings.Contains(refusedStepBody, "SECRET-HTTP-STEP-A") || strings.Contains(refusedStepBody, "expect-HTTP-A") {
		t.Fatalf("B step_done refusal leaked A content: %s", refusedStepBody)
	}

	// A still sees its own step and can mark it done.
	waitA, _ := mcpToolCall(t, ts.URL, loginA.AccessToken, "waiting_steps", map[string]any{})
	if waitA["ok"] != true || resultCount(waitA["count"]) != 1 || !strings.Contains(jsonString(waitA), idA) {
		t.Fatalf("A waiting_steps = %v, want own step %s", waitA, idA)
	}
	doneA, _ := mcpToolCall(t, ts.URL, loginA.AccessToken, "step_done", map[string]any{
		"step_id": idA, "result": "A did it",
	})
	if doneA["ok"] != true {
		t.Fatalf("A step_done(A) = %v, want ok", doneA)
	}

	// B has its own empty waiting list and can make and mark its own step.
	waitBAfter, _ := mcpToolCall(t, ts.URL, loginB.AccessToken, "waiting_steps", map[string]any{})
	if waitBAfter["ok"] != true || resultCount(waitBAfter["count"]) != 0 {
		t.Fatalf("B waiting_steps after A done = %v, want 0", waitBAfter)
	}
	stepB, _ := mcpToolCall(t, ts.URL, loginB.AccessToken, "step_for_you", map[string]any{
		"command": "echo SECRET-HTTP-STEP-B", "expect": "expect-HTTP-B",
	})
	idB, _ := stepB["id"].(string)
	if stepB["ok"] != true || idB == "" {
		t.Fatalf("B step_for_you = %v", stepB)
	}
	waitA2, waitA2Body := mcpToolCall(t, ts.URL, loginA.AccessToken, "waiting_steps", map[string]any{})
	if waitA2["ok"] != true || resultCount(waitA2["count"]) != 0 || strings.Contains(waitA2Body, idB) || strings.Contains(waitA2Body, "SECRET-HTTP-STEP-B") {
		t.Fatalf("A waiting_steps saw B's step: %v body=%s", waitA2, waitA2Body)
	}
	doneB, _ := mcpToolCall(t, ts.URL, loginB.AccessToken, "step_done", map[string]any{
		"step_id": idB, "result": "B did it",
	})
	if doneB["ok"] != true {
		t.Fatalf("B step_done(B) = %v, want ok", doneB)
	}
}

func TestOAuthRegisterReusesTheSamePublicClient(t *testing.T) {
	store := newOAuthStore(filepath.Join(t.TempDir(), "oauth.json"))
	now := time.Now()
	first, err := store.registerClient("Handcium Setup", []string{"https://claude.ai/api/mcp/auth_callback"}, now)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	second, err := store.registerClient("Handcium Setup", []string{"https://claude.ai/api/mcp/auth_callback"}, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("register again: %v", err)
	}
	if first.ID != second.ID {
		t.Fatalf("repeat registration made a new client: %s then %s", first.ID, second.ID)
	}
	if !second.LastUsedAt.After(first.LastUsedAt) {
		t.Fatalf("reuse did not touch LastUsedAt: %v then %v", first.LastUsedAt, second.LastUsedAt)
	}
	store.mu.Lock()
	n := len(store.clients)
	store.mu.Unlock()
	if n != 1 {
		t.Fatalf("clients = %d, want 1", n)
	}
	other, err := store.registerClient("Handcium Setup", []string{"https://chat.mistral.ai/callback"}, now)
	if err != nil {
		t.Fatalf("register with another redirect: %v", err)
	}
	if other.ID == first.ID {
		t.Fatal("a different return address must register a new client")
	}
	named, err := store.registerClient("Mistral Web", []string{"https://claude.ai/api/mcp/auth_callback"}, now)
	if err != nil {
		t.Fatalf("register with another name: %v", err)
	}
	if named.ID == first.ID {
		t.Fatal("a different client name must register a new client")
	}
	store.mu.Lock()
	n = len(store.clients)
	store.mu.Unlock()
	if n != 3 {
		t.Fatalf("clients = %d, want 3", n)
	}
}
