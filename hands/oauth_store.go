package hands

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	oauthAccessTTL        = time.Hour
	oauthRefreshTTL       = 30 * 24 * time.Hour
	oauthCSRFTTL          = 10 * time.Minute
	maxStoredClients      = 50
	maxPendingApprovals   = 1000
	maxOldRefreshHashes   = 200
	maxFailedApprovals    = 10
	maxApprovalCallers    = 1024
	approvalFailureWindow = 15 * time.Minute
	approvalLockDuration  = 15 * time.Minute
)

var (
	errClientLimit  = errors.New("oauth client limit reached")
	errInvalidGrant = errors.New("invalid_grant")
	errRefreshReuse = errors.New("refresh token reuse")
)

type oauthClient struct {
	ID           string    `json:"id"`
	Name         string    `json:"name,omitempty"`
	RedirectURIs []string  `json:"redirect_uris"`
	CreatedAt    time.Time `json:"created_at"`
	LastUsedAt   time.Time `json:"last_used_at"`
}

type oauthAuthCode struct {
	ClientID            string
	ClientName          string
	RedirectURI         string
	CodeChallenge       string
	CodeChallengeMethod string
	Scope               string
	ExpiresAt           time.Time
}

type oauthLogin struct {
	ID                    string    `json:"id"`
	ClientID              string    `json:"client_id"`
	ClientName            string    `json:"client_name,omitempty"`
	RedirectURI           string    `json:"redirect_uri,omitempty"`
	CreatedAt             time.Time `json:"created_at"`
	LastUsedAt            time.Time `json:"last_used_at"`
	AccessTokenHash       string    `json:"access_token_hash"`
	AccessExpiresAt       time.Time `json:"access_expires_at"`
	RefreshTokenHash      string    `json:"refresh_token_hash"`
	RefreshExpiresAt      time.Time `json:"refresh_expires_at"`
	PreviousRefreshHashes []string  `json:"previous_refresh_hashes,omitempty"`
}

// LoginInfo is a non-secret summary of a stored OAuth login, for listing and
// revoking from a command or tests.
type LoginInfo struct {
	ID               string    `json:"id"`
	ClientID         string    `json:"client_id"`
	ClientName       string    `json:"client_name,omitempty"`
	RedirectURI      string    `json:"redirect_uri,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
	LastUsedAt       time.Time `json:"last_used_at"`
	AccessExpiresAt  time.Time `json:"access_expires_at"`
	RefreshExpiresAt time.Time `json:"refresh_expires_at"`
}

type oauthState struct {
	Version int           `json:"version"`
	Clients []oauthClient `json:"clients"`
	Logins  []oauthLogin  `json:"logins"`
}

type approvalAttempts struct {
	failures    []time.Time
	lockedUntil time.Time
}

type oauthStore struct {
	mu        sync.Mutex
	path      string
	clients   map[string]oauthClient
	codes     map[string]oauthAuthCode // keyed by SHA-256 hash of the code
	logins    map[string]oauthLogin
	csrf      map[string]time.Time // keyed by SHA-256 hash of the CSRF value
	approvals map[string]*approvalAttempts
	stamp     string // size and time of the file last read or written
}

func defaultOAuthStorePath() string {
	if p := strings.TrimSpace(os.Getenv("HANDCIUM_OAUTH_STORE")); p != "" {
		return expandUser(p)
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "handcium-hands", "oauth.json")
}

func newOAuthStore(path string) *oauthStore {
	path = strings.TrimSpace(path)
	if path == "" {
		path = defaultOAuthStorePath()
	}
	path = expandUser(path)
	s := &oauthStore{
		path:      path,
		clients:   make(map[string]oauthClient),
		codes:     make(map[string]oauthAuthCode),
		logins:    make(map[string]oauthLogin),
		csrf:      make(map[string]time.Time),
		approvals: make(map[string]*approvalAttempts),
	}
	s.load()
	return s
}

func (s *oauthStore) fileStamp() string {
	fi, err := os.Stat(s.path)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d %d", fi.Size(), fi.ModTime().UnixNano())
}

// syncLocked picks up a change made by another process, so a login revoked from
// a terminal stops working at once. A deleted file means nobody is logged in.
func (s *oauthStore) syncLocked() {
	if s.fileStamp() == s.stamp {
		return
	}
	s.clients = make(map[string]oauthClient)
	s.logins = make(map[string]oauthLogin)
	s.load()
}

func (s *oauthStore) load() {
	s.stamp = s.fileStamp()
	data, err := os.ReadFile(s.path)
	if err != nil {
		if !os.IsNotExist(err) {
			logLine(fmt.Sprintf("oauth store unreadable (%s): nobody is logged in", s.path))
		}
		return
	}
	var st oauthState
	if err := json.Unmarshal(data, &st); err != nil {
		logLine(fmt.Sprintf("oauth store damaged (%s): nobody is logged in", s.path))
		return
	}
	for _, c := range st.Clients {
		if c.ID == "" || len(c.RedirectURIs) == 0 {
			continue
		}
		s.clients[c.ID] = c
	}
	for _, l := range st.Logins {
		if l.ID == "" || l.ClientID == "" || l.AccessTokenHash == "" || l.RefreshTokenHash == "" {
			continue
		}
		s.logins[l.ID] = l
	}
}

func (s *oauthStore) saveLocked() error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if dir != "." {
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	st := oauthState{Version: 1}
	st.Clients = make([]oauthClient, 0, len(s.clients))
	for _, c := range s.clients {
		st.Clients = append(st.Clients, c)
	}
	sort.Slice(st.Clients, func(i, j int) bool { return st.Clients[i].ID < st.Clients[j].ID })
	st.Logins = make([]oauthLogin, 0, len(s.logins))
	for _, l := range s.logins {
		st.Logins = append(st.Logins, l)
	}
	sort.Slice(st.Logins, func(i, j int) bool { return st.Logins[i].ID < st.Logins[j].ID })

	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".oauth-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	_ = os.Chmod(s.path, 0o600)
	s.stamp = s.fileStamp()
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func constantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (s *oauthStore) cleanupLocked(now time.Time) {
	for id, l := range s.logins {
		if !l.RefreshExpiresAt.After(now) {
			delete(s.logins, id)
		}
	}
	for code, c := range s.codes {
		if now.After(c.ExpiresAt) {
			delete(s.codes, code)
		}
	}
	for csrf, exp := range s.csrf {
		if now.After(exp) {
			delete(s.csrf, csrf)
		}
	}
}

func (s *oauthStore) registerClient(name string, redirectURIs []string, now time.Time) (oauthClient, error) {
	name = strings.TrimSpace(name)
	if len(name) > 200 {
		name = name[:200]
	}
	cid, err := randomToken(16)
	if err != nil {
		return oauthClient{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncLocked()
	s.cleanupLocked(now)
	// A repeat registration with the same name and the same return addresses is
	// the same public client, so hand back the one we already have. Setup's own
	// check registers on every run: without this, each run would hold a live
	// login and could never be evicted, so 50 runs would fill the store.
	if name != "" {
		if existing, ok := s.sameClientLocked(name, redirectURIs); ok {
			existing.LastUsedAt = now
			s.clients[existing.ID] = existing
			if err := s.saveLocked(); err != nil {
				return oauthClient{}, err
			}
			return existing, nil
		}
	}
	for len(s.clients) >= maxStoredClients {
		withLogin := make(map[string]bool, len(s.logins))
		for _, l := range s.logins {
			withLogin[l.ClientID] = true
		}
		dropID := ""
		var dropTime time.Time
		for id, c := range s.clients {
			if withLogin[id] {
				continue
			}
			t := c.LastUsedAt
			if t.IsZero() {
				t = c.CreatedAt
			}
			if dropID == "" || t.Before(dropTime) || (t.Equal(dropTime) && id < dropID) {
				dropID = id
				dropTime = t
			}
		}
		if dropID == "" {
			return oauthClient{}, errClientLimit
		}
		delete(s.clients, dropID)
	}
	c := oauthClient{
		ID:           cid,
		Name:         name,
		RedirectURIs: append([]string(nil), redirectURIs...),
		CreatedAt:    now,
	}
	s.clients[cid] = c
	if err := s.saveLocked(); err != nil {
		delete(s.clients, cid)
		return oauthClient{}, err
	}
	return c, nil
}

// sameClientLocked finds a client with this exact name and return addresses.
// Caller holds s.mu.
func (s *oauthStore) sameClientLocked(name string, redirectURIs []string) (oauthClient, bool) {
	for _, c := range s.clients {
		if c.Name != name || len(c.RedirectURIs) != len(redirectURIs) {
			continue
		}
		same := true
		for i := range redirectURIs {
			if c.RedirectURIs[i] != redirectURIs[i] {
				same = false
				break
			}
		}
		if same {
			return c, true
		}
	}
	return oauthClient{}, false
}

func (s *oauthStore) getClient(id string) (oauthClient, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncLocked()
	c, ok := s.clients[id]
	return c, ok
}

func (s *oauthStore) clientAllowsRedirect(clientID, redirectURI string) bool {
	if clientID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncLocked()
	c, ok := s.clients[clientID]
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

func (s *oauthStore) markClientUsed(clientID string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncLocked()
	if c, ok := s.clients[clientID]; ok {
		c.LastUsedAt = now
		s.clients[clientID] = c
		_ = s.saveLocked()
	}
}

func (s *oauthStore) addAuthCode(code string, entry oauthAuthCode) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.codes[hashToken(code)] = entry
}

func (s *oauthStore) takeAuthCode(code string, now time.Time) (oauthAuthCode, bool) {
	if code == "" {
		return oauthAuthCode{}, false
	}
	h := hashToken(code)
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.codes {
		if constantTimeEqual(k, h) {
			delete(s.codes, k)
			if now.After(v.ExpiresAt) {
				return oauthAuthCode{}, false
			}
			return v, true
		}
	}
	return oauthAuthCode{}, false
}

func (s *oauthStore) addCSRF(token string, exp time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, e := range s.csrf {
		if now.After(e) {
			delete(s.csrf, k)
		}
	}
	for len(s.csrf) >= maxPendingApprovals {
		oldest := ""
		for k, e := range s.csrf {
			if oldest == "" || e.Before(s.csrf[oldest]) {
				oldest = k
			}
		}
		delete(s.csrf, oldest)
	}
	s.csrf[hashToken(token)] = exp
}

func (s *oauthStore) consumeCSRF(token string, now time.Time) bool {
	if token == "" {
		return false
	}
	h := hashToken(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, exp := range s.csrf {
		if constantTimeEqual(k, h) {
			delete(s.csrf, k)
			return !now.After(exp)
		}
	}
	return false
}

func (s *oauthStore) issueLogin(clientID, redirectURI string, now time.Time) (string, string, error) {
	accessToken, err := randomToken(32)
	if err != nil {
		return "", "", err
	}
	refreshToken, err := randomToken(32)
	if err != nil {
		return "", "", err
	}
	loginID, err := randomToken(16)
	if err != nil {
		return "", "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncLocked()
	s.cleanupLocked(now)
	c, ok := s.clients[clientID]
	if !ok {
		return "", "", errInvalidGrant
	}
	l := oauthLogin{
		ID:               loginID,
		ClientID:         clientID,
		ClientName:       c.Name,
		RedirectURI:      redirectURI,
		CreatedAt:        now,
		LastUsedAt:       now,
		AccessTokenHash:  hashToken(accessToken),
		AccessExpiresAt:  now.Add(oauthAccessTTL),
		RefreshTokenHash: hashToken(refreshToken),
		RefreshExpiresAt: now.Add(oauthRefreshTTL),
	}
	s.logins[loginID] = l
	c.LastUsedAt = now
	s.clients[clientID] = c
	if err := s.saveLocked(); err != nil {
		delete(s.logins, loginID)
		return "", "", err
	}
	return accessToken, refreshToken, nil
}

func (s *oauthStore) rotateRefresh(refreshToken, clientID string, now time.Time) (string, string, error) {
	if refreshToken == "" {
		return "", "", errInvalidGrant
	}
	h := hashToken(refreshToken)
	accessToken, err := randomToken(32)
	if err != nil {
		return "", "", err
	}
	newRefresh, err := randomToken(32)
	if err != nil {
		return "", "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncLocked()
	s.cleanupLocked(now)
	var currentID, reuseID string
	for id, l := range s.logins {
		if constantTimeEqual(h, l.RefreshTokenHash) && l.RefreshExpiresAt.After(now) {
			currentID = id
		}
		for _, old := range l.PreviousRefreshHashes {
			if constantTimeEqual(h, old) {
				reuseID = id
			}
		}
	}
	if reuseID != "" {
		l := s.logins[reuseID]
		delete(s.logins, reuseID)
		_ = s.saveLocked()
		logLine(fmt.Sprintf("oauth refresh token reuse for login %s client=%q id=%s: login cancelled", reuseID, l.ClientName, l.ClientID))
		return "", "", errRefreshReuse
	}
	if currentID == "" {
		return "", "", errInvalidGrant
	}
	l := s.logins[currentID]
	before := l
	if clientID != "" && !constantTimeEqual(clientID, l.ClientID) {
		return "", "", errInvalidGrant
	}
	l.PreviousRefreshHashes = append(append([]string(nil), l.PreviousRefreshHashes...), l.RefreshTokenHash)
	if n := len(l.PreviousRefreshHashes); n > maxOldRefreshHashes {
		l.PreviousRefreshHashes = l.PreviousRefreshHashes[n-maxOldRefreshHashes:]
	}
	l.AccessTokenHash = hashToken(accessToken)
	l.AccessExpiresAt = now.Add(oauthAccessTTL)
	l.RefreshTokenHash = hashToken(newRefresh)
	l.RefreshExpiresAt = now.Add(oauthRefreshTTL)
	l.LastUsedAt = now
	s.logins[currentID] = l
	if c, ok := s.clients[l.ClientID]; ok {
		c.LastUsedAt = now
		s.clients[l.ClientID] = c
	}
	if err := s.saveLocked(); err != nil {
		s.logins[currentID] = before
		return "", "", err
	}
	return accessToken, newRefresh, nil
}

// authenticate checks a Bearer token and returns the stored login identity
// that owns it, or ("", false). The login ID is the only owner identity; it
// cannot be chosen by a request header.
func (s *oauthStore) authenticate(tok string, now time.Time) (string, bool) {
	if tok == "" {
		return "", false
	}
	h := hashToken(tok)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncLocked()
	for id, l := range s.logins {
		if !l.RefreshExpiresAt.After(now) {
			delete(s.logins, id)
			continue
		}
		if l.AccessExpiresAt.After(now) && constantTimeEqual(h, l.AccessTokenHash) {
			l.LastUsedAt = now
			s.logins[id] = l
			if c, ok := s.clients[l.ClientID]; ok {
				c.LastUsedAt = now
				s.clients[l.ClientID] = c
			}
			return l.ID, true
		}
	}
	return "", false
}

func (s *oauthStore) validToken(tok string, now time.Time) bool {
	_, ok := s.authenticate(tok, now)
	return ok
}

func (s *oauthStore) approvalLocked(key string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.approvals[key]
	if a == nil || a.lockedUntil.IsZero() {
		return false
	}
	if now.Before(a.lockedUntil) {
		return true
	}
	delete(s.approvals, key)
	return false
}

func (s *oauthStore) recordApprovalFailure(key string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.approvals[key]
	if a == nil {
		if len(s.approvals) >= maxApprovalCallers {
			s.sweepApprovalsLocked(now)
		}
		a = &approvalAttempts{}
		s.approvals[key] = a
	}
	if !a.lockedUntil.IsZero() {
		if now.Before(a.lockedUntil) {
			return true
		}
		a.lockedUntil = time.Time{}
		a.failures = nil
	}
	cutoff := now.Add(-approvalFailureWindow)
	kept := a.failures[:0]
	for _, t := range a.failures {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	a.failures = append(kept, now)
	if len(a.failures) >= maxFailedApprovals {
		a.lockedUntil = now.Add(approvalLockDuration)
		a.failures = nil
		return true
	}
	return false
}

// sweepApprovalsLocked drops per-caller records that no longer hold a live
// lock or a failure inside the window, so distinct callers cannot grow the map
// without bound.
func (s *oauthStore) sweepApprovalsLocked(now time.Time) {
	cutoff := now.Add(-approvalFailureWindow)
	for key, a := range s.approvals {
		if a == nil {
			delete(s.approvals, key)
			continue
		}
		if !a.lockedUntil.IsZero() && now.Before(a.lockedUntil) {
			continue
		}
		live := false
		for _, t := range a.failures {
			if t.After(cutoff) {
				live = true
				break
			}
		}
		if !live {
			delete(s.approvals, key)
		}
	}
}

func (s *oauthStore) clearApprovalFailures(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.approvals, key)
}

func (s *oauthStore) listLogins() []LoginInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncLocked()
	now := time.Now()
	out := make([]LoginInfo, 0, len(s.logins))
	for _, l := range s.logins {
		if !l.RefreshExpiresAt.After(now) {
			continue
		}
		out = append(out, LoginInfo{
			ID:               l.ID,
			ClientID:         l.ClientID,
			ClientName:       l.ClientName,
			RedirectURI:      l.RedirectURI,
			CreatedAt:        l.CreatedAt,
			LastUsedAt:       l.LastUsedAt,
			AccessExpiresAt:  l.AccessExpiresAt,
			RefreshExpiresAt: l.RefreshExpiresAt,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

func (s *oauthStore) revokeLoginByID(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncLocked()
	l, ok := s.logins[id]
	if !ok {
		return false, nil
	}
	delete(s.logins, id)
	if err := s.saveLocked(); err != nil {
		s.logins[id] = l
		return false, err
	}
	logLine(fmt.Sprintf("oauth login revoked id=%s client=%q client_id=%s", id, l.ClientName, l.ClientID))
	return true, nil
}

var (
	oauthRegistryMu   sync.Mutex
	oauthActiveStores []*oauthStore
)

func registerOAuthStore(s *oauthStore) {
	oauthRegistryMu.Lock()
	defer oauthRegistryMu.Unlock()
	oauthActiveStores = append(oauthActiveStores, s)
}

func latestOAuthStore() *oauthStore {
	oauthRegistryMu.Lock()
	defer oauthRegistryMu.Unlock()
	if len(oauthActiveStores) == 0 {
		return nil
	}
	s := oauthActiveStores[len(oauthActiveStores)-1]
	if _, err := os.Stat(filepath.Dir(s.path)); err != nil {
		return nil
	}
	return s
}

// ListLogins lists active stored OAuth logins without exposing token hashes.
// It uses the current HTTP server's store when one has been started in this
// process, otherwise the default store file.
func ListLogins() ([]LoginInfo, error) {
	s := latestOAuthStore()
	if s == nil {
		s = newOAuthStore(defaultOAuthStorePath())
	}
	return s.listLogins(), nil
}

// RevokeLogin removes a login by ID, invalidating its access and refresh
// tokens. It is safe to call with an unknown ID.
func RevokeLogin(id string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("missing login id")
	}
	s := latestOAuthStore()
	if s == nil {
		s = newOAuthStore(defaultOAuthStorePath())
	}
	_, err := s.revokeLoginByID(id)
	return err
}
