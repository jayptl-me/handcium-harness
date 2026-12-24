package hands

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestOAuthStoreFileModesAndHashes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state", "oauth.json")
	now := time.Now()
	s := newOAuthStore(path)

	client, err := s.registerClient("Claude Web", []string{"https://claude.ai/cb"}, now)
	if err != nil {
		t.Fatalf("registerClient: %v", err)
	}
	access, refresh, err := s.issueLogin(client.ID, "https://claude.ai/cb", now)
	if err != nil {
		t.Fatalf("issueLogin: %v", err)
	}

	di, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if di.Mode().Perm() != 0o700 {
		t.Fatalf("store dir mode = %o, want 700", di.Mode().Perm())
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("store file mode = %o, want 600", fi.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if strings.Contains(text, access) || strings.Contains(text, refresh) {
		t.Fatalf("store file contains a plaintext token: %s", text)
	}
	if !strings.Contains(text, `"access_token_hash"`) || !strings.Contains(text, `"refresh_token_hash"`) {
		t.Fatalf("store file missing token hashes: %s", text)
	}

	// A fresh process reading the same file accepts the token and rotates refresh.
	s2 := newOAuthStore(path)
	if !s2.validToken(access, now.Add(time.Minute)) {
		t.Fatal("restart did not keep access token")
	}
	newAccess, newRefresh, err := s2.rotateRefresh(refresh, client.ID, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("rotateRefresh: %v", err)
	}
	if newAccess == "" || newRefresh == "" || newRefresh == refresh {
		t.Fatal("rotateRefresh did not produce fresh tokens")
	}
	if !s2.validToken(newAccess, now.Add(2*time.Minute)) {
		t.Fatal("rotated access token not valid")
	}
}

func TestOAuthStoreDamagedIsFailClosed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "oauth.json")
	if err := os.WriteFile(path, []byte(`{"clients": not-json`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newOAuthStore(path)
	if s.validToken("anything-at-all", time.Now()) {
		t.Fatal("damaged store accepted a token")
	}
	if got := len(s.listLogins()); got != 0 {
		t.Fatalf("damaged store listed %d logins, want 0", got)
	}

	// A directory in place of the file is unreadable: still nobody logged in.
	dirPath := filepath.Join(dir, "as-dir")
	if err := os.Mkdir(dirPath, 0o700); err != nil {
		t.Fatal(err)
	}
	s2 := newOAuthStore(dirPath)
	if s2.validToken("anything-at-all", time.Now()) {
		t.Fatal("unreadable store accepted a token")
	}
	if got := len(s2.listLogins()); got != 0 {
		t.Fatalf("unreadable store listed %d logins, want 0", got)
	}
}

func TestOAuthStoreClientCapDropsOldestUnused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "oauth.json")
	s := newOAuthStore(path)
	now := time.Now()
	ids := make([]string, 0, maxStoredClients)
	for i := 0; i < maxStoredClients; i++ {
		// Distinct names: an identical name and redirect list is the same client
		// now (see TestOAuthRegisterReusesTheSamePublicClient), so the cap is
		// exercised with genuinely different clients.
		c, err := s.registerClient(fmt.Sprintf("client-%d", i), []string{"https://claude.ai/cb"}, now.Add(time.Duration(i)*time.Second))
		if err != nil {
			t.Fatalf("registerClient %d: %v", i, err)
		}
		ids = append(ids, c.ID)
	}
	// Give the oldest client a login so it must not be dropped.
	if _, _, err := s.issueLogin(ids[0], "https://claude.ai/cb", now.Add(time.Hour)); err != nil {
		t.Fatalf("issueLogin: %v", err)
	}
	newClient, err := s.registerClient("new", []string{"https://claude.ai/cb"}, now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("registerClient over cap: %v", err)
	}
	s.mu.Lock()
	count := len(s.clients)
	_, hasOldestWithLogin := s.clients[ids[0]]
	_, hasOldestUnused := s.clients[ids[1]]
	_, hasNew := s.clients[newClient.ID]
	s.mu.Unlock()
	if count != maxStoredClients {
		t.Fatalf("client count = %d, want %d", count, maxStoredClients)
	}
	if !hasOldestWithLogin {
		t.Fatal("client with a login was dropped")
	}
	if hasOldestUnused {
		t.Fatal("oldest unused client without a login was not dropped")
	}
	if !hasNew {
		t.Fatal("new client was not stored")
	}
}

func TestOAuthDefaultStoreListAndRevoke(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	s := newOAuthStore("")
	now := time.Now()
	client, err := s.registerClient("Claude Web", []string{"https://claude.ai/cb"}, now)
	if err != nil {
		t.Fatalf("registerClient: %v", err)
	}
	if _, _, err := s.issueLogin(client.ID, "https://claude.ai/cb", now); err != nil {
		t.Fatalf("issueLogin: %v", err)
	}
	expected := filepath.Join(home, ".local", "state", "handcium-hands", "oauth.json")
	if _, err := os.Stat(expected); err != nil {
		t.Fatalf("default store not at %s: %v", expected, err)
	}
	logins, err := ListLogins()
	if err != nil || len(logins) != 1 {
		t.Fatalf("ListLogins = %d logins err=%v, want 1", len(logins), err)
	}
	if err := RevokeLogin(logins[0].ID); err != nil {
		t.Fatalf("RevokeLogin: %v", err)
	}
	logins, _ = ListLogins()
	if len(logins) != 0 {
		t.Fatalf("logins after revoke = %d, want 0", len(logins))
	}
}

func TestOAuthStoreApprovalLockoutWindow(t *testing.T) {
	s := newOAuthStore(filepath.Join(t.TempDir(), "oauth.json"))
	now := time.Now()
	const key = "client:caller-a"
	for i := 0; i < maxFailedApprovals-1; i++ {
		if locked := s.recordApprovalFailure(key, now); locked {
			t.Fatalf("locked early at attempt %d", i+1)
		}
	}
	// Old failures fall out of the 15-minute window.
	now = now.Add(approvalFailureWindow + time.Second)
	if locked := s.recordApprovalFailure(key, now); locked {
		t.Fatal("locked after old failures expired")
	}
	for i := 0; i < maxFailedApprovals-1; i++ {
		s.recordApprovalFailure(key, now.Add(time.Duration(i)*time.Second))
	}
	if !s.approvalLocked(key, now.Add(time.Duration(maxFailedApprovals)*time.Second)) {
		t.Fatal("approval not locked after 10 failures")
	}
	if s.approvalLocked(key, now.Add(approvalFailureWindow+approvalLockDuration+time.Minute)) {
		t.Fatal("approval still locked after lock expired")
	}
}

func TestOAuthStoreApprovalLockoutScopedToCaller(t *testing.T) {
	s := newOAuthStore(filepath.Join(t.TempDir(), "oauth.json"))
	now := time.Now()
	for i := 0; i < maxFailedApprovals; i++ {
		if locked := s.recordApprovalFailure("client:attacker", now.Add(time.Duration(i)*time.Second)); locked != (i == maxFailedApprovals-1) {
			t.Fatalf("attempt %d locked=%v", i+1, locked)
		}
	}
	if !s.approvalLocked("client:attacker", now.Add(10*time.Second)) {
		t.Fatal("caller not locked after 10 failures")
	}
	if s.approvalLocked("client:victim", now.Add(10*time.Second)) {
		t.Fatal("another client was locked by the attacker's failures")
	}
	if s.approvalLocked("host:198.51.100.7", now.Add(10*time.Second)) {
		t.Fatal("another host was locked by the attacker's failures")
	}
	s.clearApprovalFailures("client:attacker")
	if s.approvalLocked("client:attacker", now.Add(10*time.Second)) {
		t.Fatal("cleared approval failures still locked")
	}
}

func TestOAuthRevokeFromAnotherProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s", "oauth.json")
	server := newOAuthStore(path)
	now := time.Now()
	c, err := server.registerClient("Claude", []string{"https://claude.ai/cb"}, now)
	if err != nil {
		t.Fatal(err)
	}
	access, refresh, err := server.issueLogin(c.ID, "https://claude.ai/cb", now)
	if err != nil || !server.validToken(access, now) {
		t.Fatalf("login did not work: %v", err)
	}
	terminal := newOAuthStore(path)
	if ok, err := terminal.revokeLoginByID(terminal.listLogins()[0].ID); !ok || err != nil {
		t.Fatalf("revoke: %v %v", ok, err)
	}
	if server.validToken(access, now) {
		t.Fatal("the running server still accepts a revoked login")
	}
	if _, _, err := server.rotateRefresh(refresh, c.ID, now); err == nil {
		t.Fatal("a revoked login could renew itself")
	}
}

func TestOAuthPendingApprovalsAreCapped(t *testing.T) {
	s := newOAuthStore(filepath.Join(t.TempDir(), "s", "oauth.json"))
	exp := time.Now().Add(time.Minute)
	for i := 0; i < maxPendingApprovals+5; i++ {
		s.addCSRF("x"+strings.Repeat("y", i), exp.Add(time.Duration(i)*time.Millisecond))
	}
	if len(s.csrf) > maxPendingApprovals {
		t.Fatalf("%d pending approvals kept", len(s.csrf))
	}
}

func TestOAuthApprovalFailuresSweptAtCap(t *testing.T) {
	s := newOAuthStore(filepath.Join(t.TempDir(), "oauth.json"))
	now := time.Now()
	// Old failures from many callers, none of them locked.
	stale := now.Add(-2 * approvalFailureWindow)
	for i := 0; i < maxApprovalCallers+50; i++ {
		s.recordApprovalFailure("host:10.0."+strconv.Itoa(i/256)+"."+strconv.Itoa(i%256), stale)
	}
	if len(s.approvals) < maxApprovalCallers {
		t.Fatalf("approvals = %d, expected the map to have filled", len(s.approvals))
	}
	// A new caller past the cap forces a sweep; stale records go, so the map
	// does not keep growing.
	s.recordApprovalFailure("host:203.0.113.9", now)
	if len(s.approvals) > maxApprovalCallers {
		t.Fatalf("approvals after sweep = %d, want at most %d", len(s.approvals), maxApprovalCallers)
	}
}
