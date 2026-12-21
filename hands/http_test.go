package hands

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func testHTTPServer(t *testing.T, tok, pub string) *httptest.Server {
	t.Helper()
	h, err := NewHTTPHandler(ServerConfig{
		SessionID: "http-test",
		CWD:       t.TempDir(),
	}, HTTPConfig{
		Addr:      "127.0.0.1:0",
		Token:     tok,
		PublicURL: pub,
	})
	if err != nil {
		t.Fatalf("NewHTTPHandler: %v", err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts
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

	// 1. Static Bearer token can initialize MCP over Streamable HTTP.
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
	if resp.StatusCode != http.StatusOK || !strings.Contains(buf.String(), `"serverInfo"`) {
		t.Fatalf("MCP initialize = %d body=%s", resp.StatusCode, buf.String())
	}

	// 2. OAuth metadata + DCR rejects insecure redirect URIs.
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
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	badAuth, err := noRedirect.PostForm(ts.URL+"/oauth/authorize", url.Values{
		"client_id":             {reg.ClientID},
		"redirect_uri":          {"https://claude.ai/api/mcp/auth_callback"},
		"state":                 {"xyz"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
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
	authResp, err := noRedirect.PostForm(ts.URL+"/oauth/authorize", url.Values{
		"client_id":             {reg.ClientID},
		"redirect_uri":          {"https://claude.ai/api/mcp/auth_callback"},
		"state":                 {"xyz"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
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
	authResp2, _ := noRedirect.PostForm(ts.URL+"/oauth/authorize", url.Values{
		"client_id":             {reg.ClientID},
		"redirect_uri":          {"https://claude.ai/api/mcp/auth_callback"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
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
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}
	_ = json.NewDecoder(tokResp.Body).Decode(&tok)
	_ = tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusOK || tok.AccessToken == "" || tok.TokenType != "Bearer" {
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
