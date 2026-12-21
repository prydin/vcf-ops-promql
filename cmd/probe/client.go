package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Session is what login leaves on disk. It never holds the password.
type Session struct {
	Host      string         `json:"host"`
	Insecure  bool           `json:"insecure"`
	Token     string         `json:"token"`
	Validity  int64          `json:"validity"`
	ExpiresAt string         `json:"expiresAt"`
	BasicAuth map[string]int `json:"basicAuth"` // path -> HTTP status with a Basic header only
}

func sessionPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".opsql", "session.json"), nil
}

func loadSession() (*Session, error) {
	p, err := sessionPath()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("no session, run login first: %w", err)
	}
	var s Session
	return &s, json.Unmarshal(b, &s)
}

func (s *Session) save() error {
	p, err := sessionPath()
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

// Client talks to one Ops instance.
type Client struct {
	base string
	auth func(*http.Request)
	http *http.Client
}

func newClient(host string, insecure bool, auth func(*http.Request)) *Client {
	base := strings.TrimRight(host, "/")
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	return &Client{
		base: base + "/suite-api",
		auth: auth,
		http: &http.Client{
			Timeout:   3 * time.Minute,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: insecure}},
			// A redirect must not carry credentials elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func sessionClient(s *Session) *Client {
	return newClient(s.Host, s.Insecure, func(r *http.Request) {
		r.Header.Set("Authorization", "OpsToken "+s.Token)
	})
}

// Result is one HTTP exchange.
type Result struct {
	Status      int
	Body        []byte
	Elapsed     time.Duration
	Fingerprint string
}

func (c *Client) do(method, path string, body []byte) (*Result, error) {
	req, err := http.NewRequest(method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.auth != nil {
		c.auth(req)
	}
	start := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	r := &Result{Status: resp.StatusCode, Body: b, Elapsed: time.Since(start)}
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		r.Fingerprint = fmt.Sprintf("%X", sha256.Sum256(resp.TLS.PeerCertificates[0].Raw))
	}
	return r, nil
}

var errNotReadOnly = errors.New("refused: only GET and the read-only query endpoints are allowed")

// checkReadOnly keeps the probe from changing anything in Ops.
func checkReadOnly(method, path string) error {
	p, _, _ := strings.Cut(path, "?")
	if method == http.MethodGet {
		return nil
	}
	if method == http.MethodPost && (strings.HasSuffix(p, "/query") || p == "/api/resources/bulk/relationships") {
		return nil
	}
	return errNotReadOnly
}
