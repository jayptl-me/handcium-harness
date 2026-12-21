package bridgecommand

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestBuildCommand(t *testing.T) {
	allowed := map[string]bool{
		"status": true, "click": true, "eval": true,
		"dom_send": true, "dom_type": true, "wait_for": true, "dom_read": true,
	}
	cases := []struct {
		name    string
		tool    string
		args    map[string]any
		want    map[string]any
		wantErr bool
	}{
		{"a plain call", "status", map[string]any{}, map[string]any{"type": "status"}, false},
		{"arguments survive", "click", map[string]any{"selector": "#x"},
			map[string]any{"type": "click", "selector": "#x"}, false},
		{"a smuggled type builds nothing", "status",
			map[string]any{"type": "dom_send", "tabId": 3}, nil, true},
		{"eval cannot be smuggled through status", "status",
			map[string]any{"type": "eval", "expression": "1"}, nil, true},
		{"a duplicate of the real type is harmless", "status",
			map[string]any{"type": "status"}, map[string]any{"type": "status"}, false},
		{"an unlisted tool builds nothing", "nope", map[string]any{}, nil, true},
		{"timeout stays an argument the bridge never sees as type", "status",
			map[string]any{"timeout": 5}, map[string]any{"type": "status"}, false},
		{"wait_for keeps its timeout", "wait_for",
			map[string]any{"text": "Saved", "timeout": 30},
			map[string]any{"type": "wait_for", "text": "Saved", "timeout": 30}, false},
		{"other tools drop the caller's timeout", "dom_read",
			map[string]any{"tabId": 1, "timeout": 30},
			map[string]any{"type": "dom_read", "tabId": 1}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := BuildCommand(tc.tool, tc.args, allowed)
			if tc.wantErr {
				if got != nil {
					t.Fatalf("got %v, want nil", got)
				}
				if err == "" {
					t.Fatal("an unlisted/smuggled call must say why")
				}
				return
			}
			if err != "" {
				t.Fatalf("unexpected refusal: %s", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBuildCommandDoesNotMutateArgs(t *testing.T) {
	args := map[string]any{"type": "status", "timeout": 5}
	if _, err := BuildCommand("status", args, map[string]bool{"status": true}); err != "" {
		t.Fatal(err)
	}
	if args["type"] != "status" || args["timeout"] != 5 {
		t.Fatalf("args mutated: %v", args)
	}
}

func TestURLRefusal(t *testing.T) {
	for _, url := range []string{
		"http://10.0.0.5:9777",
		"https://127.0.0.1:9777",
		"http://bridge.example.com:9777",
		"http://127.0.0.1.evil.example:9777",
	} {
		said := URLRefusal(url)
		if said == "" {
			t.Errorf("%s must be refused", url)
			continue
		}
		if !strings.Contains(said, url) {
			t.Errorf("sentence must name %s: %s", url, said)
		}
		if !strings.Contains(strings.ToLower(said), "nothing was sent") {
			t.Errorf("sentence must say nothing was sent: %s", said)
		}
	}
	for _, url := range []string{
		"http://127.0.0.1:9777",
		"http://[::1]:9777",
		"http://::1",
		"http://localhost:9777",
	} {
		if said := URLRefusal(url); said != "" {
			t.Errorf("%s is this machine, got refusal %q", url, said)
		}
	}
}

func TestHostOf(t *testing.T) {
	cases := map[string]string{
		"http://127.0.0.1:9777":           "127.0.0.1",
		"http://[::1]:9777":               "::1",
		"http://::1":                      "::1",
		"http://LOCALHOST:9777/path":      "localhost",
		"http://user@[::1]:9777":          "::1",
		"http://127.0.0.1.evil.example:9": "127.0.0.1.evil.example",
		"/no-authority":                   "",
	}
	for url, want := range cases {
		if got := HostOf(url); got != want {
			t.Errorf("HostOf(%q) = %q, want %q", url, got, want)
		}
	}
}

func TestTokenRefusalAddedOnce(t *testing.T) {
	once := TokenRefusal("forbidden: missing or bad x-bridge-token")
	if again := TokenRefusal(once); again != once {
		t.Fatalf("token_refusal must be idempotent:\n%q\n%q", once, again)
	}
	if got := TokenRefusal(""); got != TokenRepair {
		t.Fatalf("empty refusal = %q, want the repair alone", got)
	}
	if !strings.HasPrefix(once, "forbidden: missing or bad x-bridge-token. ") {
		t.Fatalf("missing terminator before repair: %q", once)
	}
}

func TestUnconfirmedRefusalKeepsTheReason(t *testing.T) {
	if got := UnconfirmedRefusal(map[string]any{"ok": false, "error": "forbidden: untrusted Origin header"}); got != "forbidden: untrusted Origin header; do not replay" {
		t.Fatalf("origin refusal = %q", got)
	}
	if got := UnconfirmedRefusal(map[string]any{"ok": false, "code": "ERR_X", "error": "bridge exploded."}); got != "ERR_X: bridge exploded; do not replay" {
		t.Fatalf("coded refusal = %q", got)
	}
	if got := UnconfirmedRefusal(map[string]any{"ok": false, "code": "ERR_X"}); got != "ERR_X; do not replay" {
		t.Fatalf("code-only refusal = %q", got)
	}
	// Negative controls: a success, a reply with no verdict, and an empty
	// reply must all stay silent so the caller keeps its missing-receipt text.
	for _, reply := range []map[string]any{
		{"ok": true, "error": "ignored"},
		{"error": "no verdict"},
		{},
		nil,
	} {
		if got := UnconfirmedRefusal(reply); got != "" {
			t.Fatalf("reply %v = %q, want no sentence", reply, got)
		}
	}
}

func TestCarriesReloadAndRefusal(t *testing.T) {
	bare := map[string]any{"type": "reload_extension"}
	if !CarriesReload(bare) {
		t.Fatal("a bare reload must be detected")
	}
	batched := map[string]any{"type": "batch", "cmds": []any{
		map[string]any{"type": "click"},
		map[string]any{"type": "batch", "cmds": []any{bare}},
	}}
	if !CarriesReload(batched) {
		t.Fatal("a nested batch reload must be detected")
	}
	if CarriesReload(map[string]any{"type": "click"}) {
		t.Fatal("a click is not a reload")
	}
	if got := ReloadRefusal(bare, 2, false); got == "" ||
		!strings.Contains(got, "still running 2 command(s)") {
		t.Fatalf("inflight reload must be refused, got %q", got)
	}
	if got := ReloadRefusal(bare, 0, false); got != "" {
		t.Fatalf("idle reload must pass, got %q", got)
	}
	if got := ReloadRefusal(bare, 2, true); got != "" {
		t.Fatalf("forced reload must pass, got %q", got)
	}
}

func TestPollDiagnosis(t *testing.T) {
	health := map[string]any{
		"refused_polls":            float64(3),
		"last_refused_seconds_ago": float64(5),
		"refused_since_poll":       true,
		"pollers":                  float64(0),
	}
	said := PollDiagnosis(health)
	if !strings.Contains(said, "token the bridge refuses (3 poll(s), last 5s ago)") {
		t.Fatalf("got %q", said)
	}
	if got := PollDiagnosis(map[string]any{}); got != "" {
		t.Fatalf("empty health must stay silent, got %q", got)
	}
	// A good poll after the refusal means the token is right now.
	health["pollers"] = float64(1)
	health["last_poll_seconds_ago"] = float64(2)
	if got := PollDiagnosis(health); got != "" {
		t.Fatalf("recent good poll must stay silent, got %q", got)
	}
}

func TestLeases(t *testing.T) {
	leases := TouchLease(nil, "agent-a", 100)
	TouchLease(leases, "agent-b", 200)
	TouchLease(leases, "", 9999) // no agent, no lease
	if _, ok := leases[""]; ok {
		t.Fatal("an empty agent must not become a lease")
	}
	// 9m59s survives the 600 s TTL; 10m01s is swept, oldest first.
	gone := ExpiredLeases(leases, 100+601)
	if len(gone) != 1 || gone[0] != "agent-a" {
		t.Fatalf("got %v, want [agent-a]", gone)
	}
	gone = ExpiredLeases(leases, 200+601)
	if len(gone) != 2 || gone[0] != "agent-a" || gone[1] != "agent-b" {
		t.Fatalf("got %v, want oldest first", gone)
	}
	if gone := ExpiredLeases(leases, 100+600); len(gone) != 0 {
		t.Fatalf("exactly on the boundary must survive, got %v", gone)
	}
}

func TestClientIgnoresProxyAndCarriesToken(t *testing.T) {
	var seenToken, seenType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenToken = r.Header.Get(TokenHeader)
		seenType = r.Header.Get("Content-Type")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	// A dead proxy in the environment must not divert the call.
	t.Setenv("http_proxy", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")

	req, err := NewRequestWithToken("POST", srv.URL+"/request",
		strings.NewReader(`{"cmd":{"type":"status"}}`), "test-token")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := Client().Do(req)
	if err != nil {
		t.Fatalf("call through dead proxy env must still land: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if seenToken != "test-token" {
		t.Fatalf("token header = %q", seenToken)
	}
	if seenType != "application/json" {
		t.Fatalf("content-type = %q", seenType)
	}
	if tr, ok := Client().Transport.(*http.Transport); !ok || tr.Proxy != nil {
		t.Fatal("client transport must have Proxy nil")
	}
}

func TestClientRefusesRedirects(t *testing.T) {
	targetHit := false
	var leakedToken string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHit = true
		leakedToken = r.Header.Get(TokenHeader)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/steal", http.StatusFound)
	}))
	defer redirector.Close()

	req, err := NewRequestWithToken(http.MethodPost, redirector.URL+"/request",
		strings.NewReader(`{"cmd":{"type":"status"}}`), "secret-token")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := Client().Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("expected error when server returns HTTP 302 redirect")
	}
	if targetHit {
		t.Fatalf("redirect target was contacted (leaked token: %q)", leakedToken)
	}
}

func TestClientWithTimeout(t *testing.T) {
	c := ClientWithTimeout(4 * time.Second)
	if c.Timeout != 4*time.Second {
		t.Fatalf("Timeout = %v, want 4s", c.Timeout)
	}
	if tr, ok := c.Transport.(*http.Transport); !ok || tr.Proxy != nil {
		t.Fatal("ClientWithTimeout transport must have Proxy nil")
	}
}

func TestIsLoopbackHTTP(t *testing.T) {
	for _, good := range []string{
		"http://127.0.0.1:9777",
		"http://[::1]:9777",
		"http://::1",
		"http://localhost:9777/",
		"HTTP://LOCALHOST:9777",
	} {
		if !IsLoopbackHTTP(good) {
			t.Errorf("IsLoopbackHTTP(%q) = false, want true", good)
		}
	}
	for _, bad := range []string{
		"",
		"https://127.0.0.1:9777",
		"https://example.com",
		"http://192.168.1.9:9777",
		"http://127.0.0.1.evil.example:9777",
		"/health",
	} {
		if IsLoopbackHTTP(bad) {
			t.Errorf("IsLoopbackHTTP(%q) = true, want false", bad)
		}
	}
}

func TestNeverStarted(t *testing.T) {
	cases := []struct {
		name string
		resp map[string]any
		want bool
	}{
		{
			name: "timed out before starting and withdrawn",
			resp: map[string]any{
				"ok": false, "error": "timeout waiting for extension",
				"started": false, "withdrawn": true,
			},
			want: true,
		},
		{
			name: "nil response",
			resp: nil,
			want: false,
		},
		{
			name: "ok response never retried",
			resp: map[string]any{
				"ok": true, "error": "timeout waiting for extension",
				"started": false, "withdrawn": true,
			},
			want: false,
		},
		{
			name: "already started must not retry",
			resp: map[string]any{
				"ok": false, "error": "timeout waiting for extension",
				"started": true, "withdrawn": true,
			},
			want: false,
		},
		{
			name: "missing started field must not retry",
			resp: map[string]any{
				"ok": false, "error": "timeout waiting for extension",
				"withdrawn": true,
			},
			want: false,
		},
		{
			name: "not withdrawn must not retry",
			resp: map[string]any{
				"ok": false, "error": "timeout waiting for extension",
				"started": false, "withdrawn": false,
			},
			want: false,
		},
		{
			name: "different error must not retry",
			resp: map[string]any{
				"ok": false, "error": "boom",
				"started": false, "withdrawn": true,
			},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NeverStarted(tc.resp); got != tc.want {
				t.Fatalf("NeverStarted(%v) = %v, want %v", tc.resp, got, tc.want)
			}
		})
	}
}

func TestWalkUp(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, ".bridge-token")
	if err := os.WriteFile(marker, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(root, "a", "b", "c")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}

	dir, filePath, ok := WalkUp(nested, ".bridge-token")
	if !ok || dir != root || filePath != marker {
		t.Fatalf("WalkUp = (%q, %q, %v), want (%q, %q, true)", dir, filePath, ok, root, marker)
	}
	if gotFile, ok := WalkUpFile(nested, ".bridge-token"); !ok || gotFile != marker {
		t.Fatalf("WalkUpFile = (%q, %v), want (%q, true)", gotFile, ok, marker)
	}
	if gotDir, ok := WalkUpDir(nested, ".bridge-token"); !ok || gotDir != root {
		t.Fatalf("WalkUpDir = (%q, %v), want (%q, true)", gotDir, ok, root)
	}

	lone := t.TempDir()
	if dir, filePath, ok := WalkUp(lone, "definitely-not-a-real-marker-file"); ok || dir != "" || filePath != "" {
		t.Fatalf("WalkUp missing = (%q, %q, %v), want (\"\", \"\", false)", dir, filePath, ok)
	}
}

func TestProbeHealth(t *testing.T) {
	t.Run("ok decodes with json.Number", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"ok":true,"pollers":2,"last_poll_seconds_ago":1.5}`)
		}))
		defer srv.Close()

		res := ProbeHealth(context.Background(), nil, srv.URL+"/health")
		if res.Status != HealthOK || res.Err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("got %+v, want HealthOK", res)
		}
		n, isNum := res.Data["pollers"].(json.Number)
		if !isNum || n.String() != "2" {
			t.Fatalf("pollers = %T(%v), want json.Number(2)", res.Data["pollers"], res.Data["pollers"])
		}
	})

	t.Run("non-200 is unreadable", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		defer srv.Close()

		res := ProbeHealth(context.Background(), Client(), srv.URL+"/health")
		if res.Status != HealthUnreadable || res.StatusCode != http.StatusNotFound || res.Err == nil {
			t.Fatalf("got %+v, want HealthUnreadable with 404", res)
		}
	})

	for name, body := range map[string]string{
		"empty body":   "",
		"whitespace":   "   \n\t ",
		"invalid json": "{nope",
		"json array":   "[1,2]",
		"json null":    "null",
		"json string":  `"ok"`,
	} {
		t.Run(name+" is unreadable", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, body)
			}))
			defer srv.Close()

			res := ProbeHealth(context.Background(), Client(), srv.URL+"/health")
			if res.Status != HealthUnreadable || res.Err == nil {
				t.Fatalf("%s: got %+v, want HealthUnreadable", name, res)
			}
		})
	}

	t.Run("transport error is unreachable", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		url := srv.URL + "/health"
		srv.Close()

		res := ProbeHealth(context.Background(), ClientWithTimeout(time.Second), url)
		if res.Status != HealthUnreachable || res.Err == nil {
			t.Fatalf("got %+v, want HealthUnreachable with err", res)
		}
	})

	t.Run("PollDiagnosis works with ProbeHealth json.Number values", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"refused_polls":3,"last_refused_seconds_ago":5,"refused_since_poll":true,"pollers":0}`)
		}))
		defer srv.Close()

		res := ProbeHealth(context.Background(), Client(), srv.URL+"/health")
		if res.Status != HealthOK {
			t.Fatalf("got %+v", res)
		}
		if said := PollDiagnosis(res.Data); !strings.Contains(said, "token the bridge refuses (3 poll(s), last 5s ago)") {
			t.Fatalf("PollDiagnosis = %q", said)
		}
	})
	t.Run("attaches optional x-bridge-token header", func(t *testing.T) {
		var seenToken string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenToken = r.Header.Get(TokenHeader)
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		defer srv.Close()

		res := ProbeHealth(context.Background(), Client(), srv.URL+"/health", "probe-secret")
		if res.Status != HealthOK || seenToken != "probe-secret" {
			t.Fatalf("got status=%v token=%q, want HealthOK and probe-secret", res.Status, seenToken)
		}
	})

}

func TestBridgeURL(t *testing.T) {
	t.Setenv("TEST_BRIDGE_A", "")
	t.Setenv("TEST_BRIDGE_B", "")

	if got := BridgeURL(); got != DefaultBridgeURL {
		t.Fatalf("BridgeURL() = %q, want %q", got, DefaultBridgeURL)
	}
	if got := BridgeURL("TEST_BRIDGE_A", "TEST_BRIDGE_B"); got != DefaultBridgeURL {
		t.Fatalf("BridgeURL(unset) = %q, want %q", got, DefaultBridgeURL)
	}

	t.Setenv("TEST_BRIDGE_B", "http://127.0.0.1:9888")
	if got := BridgeURL("TEST_BRIDGE_A", "TEST_BRIDGE_B"); got != "http://127.0.0.1:9888" {
		t.Fatalf("BridgeURL(second set) = %q, want http://127.0.0.1:9888", got)
	}

	t.Setenv("TEST_BRIDGE_A", "http://localhost:9999")
	if got := BridgeURL("TEST_BRIDGE_A", "TEST_BRIDGE_B"); got != "http://localhost:9999" {
		t.Fatalf("BridgeURL(first wins) = %q, want http://localhost:9999", got)
	}
}

func TestTokenPath(t *testing.T) {
	t.Run("env var precedence wins over walk-up and fallback", func(t *testing.T) {
		t.Setenv("TEST_TOK_1", "")
		t.Setenv("TEST_TOK_2", "/tmp/second-token")

		got := TokenPath(TokenPathOptions{
			EnvVars:  []string{"TEST_TOK_1", "TEST_TOK_2"},
			WalkUp:   true,
			Fallback: "/tmp/fallback-token",
		})
		if got != "/tmp/second-token" {
			t.Fatalf("TokenPath = %q, want /tmp/second-token", got)
		}

		t.Setenv("TEST_TOK_1", "/tmp/first-token")
		got = TokenPath(TokenPathOptions{
			EnvVars:  []string{"TEST_TOK_1", "TEST_TOK_2"},
			WalkUp:   true,
			Fallback: "/tmp/fallback-token",
		})
		if got != "/tmp/first-token" {
			t.Fatalf("TokenPath = %q, want /tmp/first-token", got)
		}
	})

	t.Run("walk-up finds ancestor .bridge-token from deeply nested cwd", func(t *testing.T) {
		root := t.TempDir()
		tokenFile := filepath.Join(root, DefaultTokenFile)
		if err := os.WriteFile(tokenFile, []byte("nested-tok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		nested := filepath.Join(root, "a", "b", "c", "d")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })
		if err := os.Chdir(nested); err != nil {
			t.Fatal(err)
		}

		got := TokenPath(TokenPathOptions{
			EnvVars: []string{"TEST_UNSET_TOKEN_ENV"},
			WalkUp:  true,
		})
		wantReal, err := filepath.EvalSymlinks(tokenFile)
		if err != nil {
			wantReal = tokenFile
		}
		gotReal, err := filepath.EvalSymlinks(got)
		if err != nil {
			gotReal = got
		}
		if gotReal != wantReal {
			t.Fatalf("TokenPath walk-up = %q, want %q", got, tokenFile)
		}
	})

	t.Run("explicit fallback used when walk-up disabled and env unset", func(t *testing.T) {
		t.Setenv("TEST_UNSET_TOKEN_ENV", "")
		got := TokenPath(TokenPathOptions{
			EnvVars:  []string{"TEST_UNSET_TOKEN_ENV"},
			WalkUp:   false,
			Fallback: "/custom/root/.bridge-token",
		})
		if got != "/custom/root/.bridge-token" {
			t.Fatalf("TokenPath fallback = %q, want /custom/root/.bridge-token", got)
		}
	})

	t.Run("default fallback ends in .bridge-token when nothing matches", func(t *testing.T) {
		empty := t.TempDir()
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })
		if err := os.Chdir(empty); err != nil {
			t.Fatal(err)
		}

		got := TokenPath(TokenPathOptions{WalkUp: false})
		if !strings.HasSuffix(got, DefaultTokenFile) {
			t.Fatalf("TokenPath default fallback = %q, want suffix %q", got, DefaultTokenFile)
		}
	})
}

func TestReadTokenFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, DefaultTokenFile)
	if err := os.WriteFile(path, []byte("  secret-value-123 \r\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := ReadTokenFile(path)
	if err != nil {
		t.Fatalf("ReadTokenFile(%q) error = %v", path, err)
	}
	if got != "secret-value-123" {
		t.Fatalf("ReadTokenFile(%q) = %q, want %q", path, got, "secret-value-123")
	}

	// Relative path works too.
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	got, err = ReadTokenFile(DefaultTokenFile)
	if err != nil || got != "secret-value-123" {
		t.Fatalf("ReadTokenFile(relative) = (%q, %v), want (%q, nil)", got, err, "secret-value-123")
	}

	// Missing file returns error.
	if _, err := ReadTokenFile(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("ReadTokenFile(missing) = nil error, want non-nil")
	}

	// Empty path returns error.
	if _, err := ReadTokenFile(""); err == nil {
		t.Fatal("ReadTokenFile(\"\") = nil error, want non-nil")
	}
}
