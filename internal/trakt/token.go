package trakt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// defaultTokenLifetime applies when Trakt omits expires_in (documented: 7 days).
const defaultTokenLifetime = 7 * 24 * time.Hour

// refreshMargin: refresh proactively when less than this is left.
const refreshMargin = 24 * time.Hour

// ErrNoToken means the user has not logged in yet.
var ErrNoToken = errors.New("not connected to Trakt: run `n2t auth` first")

// Token is an OAuth token pair as returned by POST /oauth/token.
type Token struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type,omitempty"`
	Scope        string `json:"scope,omitempty"`
	ExpiresIn    int64  `json:"expires_in"` // seconds
	CreatedAt    int64  `json:"created_at"` // unix seconds
}

// String never reveals token values, so tokens are safe to log by accident.
func (t Token) String() string {
	return fmt.Sprintf("Token{expires:%s}", t.Expiry().Format(time.RFC3339))
}

// GoString hides token values from %#v as well.
func (t Token) GoString() string { return t.String() }

// Expiry is when the access token stops working.
func (t Token) Expiry() time.Time {
	return time.Unix(t.CreatedAt, 0).Add(time.Duration(t.ExpiresIn) * time.Second)
}

// fillDefaults sets created_at / expires_in when the server leaves them out.
func (t *Token) fillDefaults(now time.Time) {
	if t.CreatedAt == 0 {
		t.CreatedAt = now.Unix()
	}
	if t.ExpiresIn == 0 {
		t.ExpiresIn = int64(defaultTokenLifetime / time.Second)
	}
}

// FileStore keeps the token in a JSON file readable only by the owner.
type FileStore struct {
	Path string
}

// Load returns ErrNoToken if the file does not exist.
func (s FileStore) Load() (*Token, error) {
	b, err := os.ReadFile(s.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoToken
	}
	if err != nil {
		return nil, fmt.Errorf("read token: %w", err)
	}
	var t Token
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("parse token file %s: %w", s.Path, err)
	}
	if t.AccessToken == "" {
		return nil, ErrNoToken
	}
	return &t, nil
}

// Save writes the token atomically with mode 0600.
func (s FileStore) Save(t *Token) error {
	dir := filepath.Dir(s.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(t, "", "  ") //nolint:gosec // persisting the token is the point; file is 0600 and gitignored
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".trakt_token-*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.Path)
}

// Delete removes the stored token (logout).
func (s FileStore) Delete() error {
	err := os.Remove(s.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Refresher exchanges a refresh token for a new token pair.
type Refresher interface {
	Refresh(ctx context.Context, refreshToken string) (*Token, error)
}

// TokenSource hands out a valid access token, refreshing it before it
// expires and on demand after a 401. Trakt refresh tokens are single-use,
// so every refresh result is persisted immediately.
type TokenSource struct {
	store     FileStore
	refresher Refresher
	now       func() time.Time

	mu  sync.Mutex
	tok *Token
}

// NewTokenSource creates a TokenSource backed by store.
func NewTokenSource(store FileStore, r Refresher) *TokenSource {
	return &TokenSource{store: store, refresher: r, now: time.Now}
}

// Token returns a usable token, refreshing it if it is close to expiry.
func (s *TokenSource) Token(ctx context.Context) (*Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	if s.now().Add(refreshMargin).Before(s.tok.Expiry()) {
		return s.tok, nil
	}
	return s.refreshLocked(ctx)
}

// ForceRefresh refreshes after the API rejected staleAccess with 401. If
// another caller already refreshed, the newer token is returned instead.
func (s *TokenSource) ForceRefresh(ctx context.Context, staleAccess string) (*Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	if s.tok.AccessToken != staleAccess {
		return s.tok, nil
	}
	return s.refreshLocked(ctx)
}

// Set stores a freshly obtained token (after login).
func (s *TokenSource) Set(t *Token) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t.fillDefaults(s.now())
	if err := s.store.Save(t); err != nil {
		return err
	}
	s.tok = t
	return nil
}

// Clear removes the token (logout).
func (s *TokenSource) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tok = nil
	return s.store.Delete()
}

// Connected reports whether a token is stored.
func (s *TokenSource) Connected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked() == nil
}

func (s *TokenSource) loadLocked() error {
	if s.tok != nil {
		return nil
	}
	t, err := s.store.Load()
	if err != nil {
		return err
	}
	t.fillDefaults(s.now())
	s.tok = t
	return nil
}

func (s *TokenSource) refreshLocked(ctx context.Context) (*Token, error) {
	if s.tok.RefreshToken == "" {
		return nil, fmt.Errorf("token expired and no refresh token stored: run `n2t auth` again")
	}
	nt, err := s.refresher.Refresh(ctx, s.tok.RefreshToken)
	if err != nil {
		return nil, fmt.Errorf("refresh Trakt token (run `n2t auth` again if this persists): %w", err)
	}
	nt.fillDefaults(s.now())
	if err := s.store.Save(nt); err != nil {
		return nil, fmt.Errorf("save refreshed token: %w", err)
	}
	s.tok = nt
	return nt, nil
}
