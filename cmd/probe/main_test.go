package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/prydin/ops-query/internal/ops"
)

func TestLoginSavesTokenNotPassword(t *testing.T) {
	const pw = "not-a-real-password"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/suite-api/api/auth/token/acquire" {
			var in map[string]string
			json.NewDecoder(r.Body).Decode(&in)
			if in["username"] != "u" || in["password"] != pw {
				w.WriteHeader(401)
				return
			}
			w.Write([]byte(`{"token":"tok","validity":1,"expiresAt":"later"}`))
			return
		}
		if _, p, ok := r.BasicAuth(); !ok || p != pw {
			w.WriteHeader(401)
		}
	}))
	defer srv.Close()
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("OPS_PASSWORD", pw)
	if err := login([]string{"--insecure", "--host", srv.URL, "--user", "u"}); err != nil {
		t.Fatal(err)
	}
	s, err := ops.LoadSession()
	if err != nil {
		t.Fatal(err)
	}
	if s.Token != "tok" || s.BasicAuth["/api/versions/current"] != 200 {
		t.Fatalf("unexpected session: %+v", s)
	}
	p, _ := ops.SessionPath()
	b, _ := os.ReadFile(p)
	if strings.Contains(string(b), pw) {
		t.Fatal("password was written to disk")
	}
}

func TestCheckReadOnly(t *testing.T) {
	for _, c := range []struct {
		method, path string
		ok           bool
	}{
		{"GET", "/api/resources", true},
		{"POST", "/api/resources/query?pageSize=5", true},
		{"POST", "/api/resources/bulk/relationships", true},
		{"POST", "/api/resources", false},
		{"POST", "/api/resources?x=/query", false},
		{"DELETE", "/api/resources/query", false},
	} {
		if got := checkReadOnly(c.method, c.path) == nil; got != c.ok {
			t.Errorf("%s %s: allowed=%v", c.method, c.path, got)
		}
	}
}
