// Package ops talks to the VCF Operations REST API.
package ops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Session is what "probe login" leaves on disk. It never holds the password.
type Session struct {
	Host      string         `json:"host"`
	Insecure  bool           `json:"insecure"`
	Token     string         `json:"token"`
	Validity  int64          `json:"validity"`
	ExpiresAt string         `json:"expiresAt"`
	BasicAuth map[string]int `json:"basicAuth"` // path -> HTTP status with a Basic header only
}

// SessionPath is where the session is kept, outside any repository.
func SessionPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".opsql", "session.json"), nil
}

// LoadSession reads the saved session.
func LoadSession() (*Session, error) {
	p, err := SessionPath()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("no session, run \"probe login\" first: %w", err)
	}
	var s Session
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("read session: %w", err)
	}
	return &s, nil
}

// Save writes the session, readable by the current user only.
func (s *Session) Save() error {
	p, err := SessionPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, b, 0o600)
}

// TokenSource is a Login with a ready token. It cannot get a new one itself.
type TokenSource func() (string, error)

// Token implements Login.
func (f TokenSource) Token(_ context.Context, rejected string) (string, error) {
	t, err := f()
	if err == nil && t == rejected {
		return "", errors.New("Ops rejected the token (HTTP 401), it may have expired: run \"probe login\" again")
	}
	return t, err
}

// Account implements Login. A new token counts as another account.
func (f TokenSource) Account() (string, error) {
	t, err := f()
	if err != nil {
		return "", err
	}
	h := sha256.Sum256([]byte(t))
	return "token:" + hex.EncodeToString(h[:8]), nil
}

func (f TokenSource) String() string { return "(token)" }

// StaticToken always returns the same token.
func StaticToken(t string) TokenSource {
	return func() (string, error) { return t, nil }
}

// SessionToken reads the session file on every call, so a new login takes
// effect without a restart.
func SessionToken() (string, error) {
	s, err := LoadSession()
	if err != nil {
		return "", err
	}
	if s.Token == "" {
		return "", errors.New("the saved session has no token")
	}
	return s.Token, nil
}
