package broker

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/sanitize"
)

const (
	defaultAuthTTL         = 24 * time.Hour
	maxAuthTTL             = 7 * 24 * time.Hour
	defaultMaxAuthSessions = 4096
)

// AuthSession is one server-side revocable broker credential minted by
// `auth login` and revoked server-side on `auth logout` (spec §2, §8.3).
type AuthSession struct {
	TokenHash string `json:"token_hash"` // SHA-256 hex of opaque token (plaintext never stored on broker)
	Principal string `json:"principal"`
	PubKey    string `json:"pub_key"` // base64 Ed25519 pubkey
	IssuedAt  int64  `json:"issued_at"`
	ExpiresAt int64  `json:"expires_at"`
	Revoked   bool   `json:"revoked,omitempty"`
}

// AuthStore persists and validates revocable broker login sessions.
type AuthStore struct {
	mu          sync.RWMutex
	path        string
	sessions    map[string]AuthSession // keyed by TokenHash
	now         func() time.Time
	maxSessions int
}

// NewAuthStore creates an AuthStore. When stateDir is non-empty, sessions are
// loaded from and atomically persisted to <stateDir>/broker/auth_sessions.json (0600).
func NewAuthStore(stateDir string, now func() time.Time) (*AuthStore, error) {
	return NewAuthStoreWithLimit(stateDir, now, defaultMaxAuthSessions)
}

// NewAuthStoreWithLimit creates an AuthStore bounded to maxSessions live records.
func NewAuthStoreWithLimit(stateDir string, now func() time.Time, maxSessions int) (*AuthStore, error) {
	if now == nil {
		now = time.Now
	}
	if maxSessions <= 0 {
		maxSessions = defaultMaxAuthSessions
	}
	s := &AuthStore{
		sessions:    map[string]AuthSession{},
		now:         now,
		maxSessions: maxSessions,
	}
	if stateDir != "" {
		s.path = filepath.Join(stateDir, "broker", "auth_sessions.json")
		if err := s.load(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func (s *AuthStore) load() error {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return envelope.New(envelope.CodeInternal, "read broker auth store %s: %v", s.path, err)
	}
	var list []AuthSession
	if err := json.Unmarshal(raw, &list); err != nil {
		return envelope.New(envelope.CodeInternal, "parse broker auth store %s: %v", s.path, err)
	}
	nowUnix := s.now().Unix()
	for _, rec := range list {
		if rec.TokenHash != "" && !rec.Revoked && nowUnix < rec.ExpiresAt {
			s.sessions[rec.TokenHash] = rec
		}
	}
	return nil
}

// pruneExpiredLocked drops expired or revoked auth sessions from memory before
// enforcing capacity limits or persisting to disk (S1-07).
func (s *AuthStore) pruneExpiredLocked(nowUnix int64) {
	for k, rec := range s.sessions {
		if rec.Revoked || nowUnix >= rec.ExpiresAt {
			delete(s.sessions, k)
		}
	}
}

func (s *AuthStore) persistLocked(nowUnix int64) error {
	s.pruneExpiredLocked(nowUnix)
	if s.path == "" {
		return nil
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	list := make([]AuthSession, 0, len(s.sessions))
	for _, rec := range s.sessions {
		if !rec.Revoked && nowUnix < rec.ExpiresAt {
			list = append(list, rec)
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].TokenHash < list[j].TokenHash })
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// Issue creates a short-lived revocable broker token bound to (principal, pubKey)
// after verifying the caller's Ed25519 proof of possession.
func (s *AuthStore) Issue(principal, pubB64, sigB64, nonce string, tsUnix int64, ttl time.Duration) (token string, sess AuthSession, err error) {
	if sanitize.Check(sanitize.ID, principal) != "" {
		return "", AuthSession{}, envelope.New(envelope.CodeInvalidInput, "invalid principal %q", principal)
	}
	pubRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(pubB64))
	if err != nil || len(pubRaw) != ed25519.PublicKeySize {
		return "", AuthSession{}, envelope.New(envelope.CodeInvalidInput, "invalid ed25519 public key")
	}
	sigRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sigB64))
	if err != nil || len(sigRaw) != ed25519.SignatureSize {
		return "", AuthSession{}, envelope.New(envelope.CodeTicketInvalid, "invalid login signature")
	}
	now := s.now()
	skew := now.Unix() - tsUnix
	if skew < -300 || skew > 300 {
		return "", AuthSession{}, envelope.New(envelope.CodeTicketInvalid, "login timestamp outside allowed clock skew")
	}
	if !ed25519.Verify(ed25519.PublicKey(pubRaw), relayproto.LoginSigningPayload(principal, tsUnix, nonce), sigRaw) {
		return "", AuthSession{}, envelope.New(envelope.CodeTicketInvalid, "login ed25519 signature verification failed")
	}
	if ttl <= 0 {
		ttl = defaultAuthTTL
	}
	if ttl > maxAuthTTL {
		ttl = maxAuthTTL
	}
	var tokBytes [32]byte
	if _, err := rand.Read(tokBytes[:]); err != nil {
		return "", AuthSession{}, envelope.New(envelope.CodeInternal, "generate auth token: %v", err)
	}
	token = "dst_" + hex.EncodeToString(tokBytes[:])
	rec := AuthSession{
		TokenHash: hashToken(token),
		Principal: principal,
		PubKey:    base64.StdEncoding.EncodeToString(pubRaw),
		IssuedAt:  now.Unix(),
		ExpiresAt: now.Add(ttl).Unix(),
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneExpiredLocked(now.Unix())
	if len(s.sessions) >= s.maxSessions {
		return "", AuthSession{}, envelope.New(envelope.CodeResourceLocked, "broker auth session capacity reached (%d)", s.maxSessions)
	}
	s.sessions[rec.TokenHash] = rec
	if err := s.persistLocked(now.Unix()); err != nil {
		delete(s.sessions, rec.TokenHash)
		return "", AuthSession{}, envelope.New(envelope.CodeInternal, "persist broker auth session: %v", err)
	}
	return token, rec, nil
}

// Validate checks that token exists, is not revoked, is unexpired, and matches
// both principal and Ed25519 pubKey.
func (s *AuthStore) Validate(token, principal string, pub ed25519.PublicKey) (AuthSession, bool) {
	if token == "" {
		return AuthSession{}, false
	}
	return s.ValidateHash(hashToken(token), principal, pub)
}

// ValidateHash checks a pre-hashed active session token against revocation and
// the current clock (used to enforce live session expiry per control request, S1-04).
func (s *AuthStore) ValidateHash(tokenHash, principal string, pub ed25519.PublicKey) (AuthSession, bool) {
	if tokenHash == "" {
		return AuthSession{}, false
	}
	s.mu.RLock()
	rec, ok := s.sessions[tokenHash]
	s.mu.RUnlock()
	if !ok || rec.Revoked || s.now().Unix() >= rec.ExpiresAt {
		return AuthSession{}, false
	}
	if principal != "" && rec.Principal != principal {
		return AuthSession{}, false
	}
	if len(pub) > 0 {
		recPub, err := base64.StdEncoding.DecodeString(rec.PubKey)
		if err != nil || subtle.ConstantTimeCompare(recPub, pub) != 1 {
			return AuthSession{}, false
		}
	}
	return rec, true
}

// Revoke removes token server-side immediately. Returns true if an active
// session was revoked.
func (s *AuthStore) Revoke(token string) (bool, error) {
	if token == "" {
		return false, nil
	}
	th := hashToken(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sessions[th]; !ok {
		return false, nil
	}
	delete(s.sessions, th)
	if err := s.persistLocked(s.now().Unix()); err != nil {
		return false, envelope.New(envelope.CodeInternal, "persist broker auth revocation: %v", err)
	}
	return true, nil
}

// ActiveCount returns the number of unexpired, unrevoked broker sessions.
func (s *AuthStore) ActiveCount() int {
	nowUnix := s.now().Unix()
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, rec := range s.sessions {
		if !rec.Revoked && nowUnix < rec.ExpiresAt {
			n++
		}
	}
	return n
}

// StoredCount returns the number of retained records currently in memory
// (useful in tests verifying expired sessions are pruned on write, S1-07).
func (s *AuthStore) StoredCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.sessions)
}
