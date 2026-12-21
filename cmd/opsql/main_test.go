package main

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/prydin/ops-query/internal/config"
	"github.com/prydin/ops-query/internal/fakeops"
	"github.com/prydin/ops-query/internal/ops"
)

type server struct {
	t    *testing.T
	url  string
	logs *bytes.Buffer
}

func start(t *testing.T, yaml string, args ...string) *server {
	t.Helper()
	p := filepath.Join(t.TempDir(), "opsql.yaml")
	if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(append(args, "--config", p), func(string) string { return "" }, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	s := &server{t: t, logs: &bytes.Buffer{}}
	h, err := newHandler(cfg, slog.New(slog.NewTextHandler(s.logs, nil)), func() (*ops.Session, error) { return nil, os.ErrNotExist })
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

// names returns the resources that a query finds, or the error text.
func (s *server) names(path, user, password, query string) (int, string) {
	s.t.Helper()
	req, _ := http.NewRequest("GET", s.url+path+"/api/v1/query?"+url.Values{"query": {query}}.Encode(), nil)
	if user != "" {
		req.SetBasicAuth(user, password)
	}
	return s.do(req)
}

func (s *server) do(req *http.Request) (int, string) {
	s.t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == 401 && !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Basic ") {
		s.t.Error("401 without WWW-Authenticate")
	}
	var r struct {
		Error string
		Data  struct {
			Result []struct{ Metric map[string]string }
		}
	}
	if json.Unmarshal(b, &r) != nil || r.Error != "" {
		return resp.StatusCode, r.Error + string(b)
	}
	var out []string
	for _, x := range r.Data.Result {
		out = append(out, x.Metric["name"])
	}
	slices.Sort(out)
	return resp.StatusCode, strings.Join(out, " ")
}

const everything = `{"cpu|usage_average", adapter_kind="VMWARE"}`

// lab has two VMs, a host and a cluster. The service account sees all of them,
// ann the VMs and bob the host.
func lab(t *testing.T) (*fakeops.Server, string) {
	f := fakeops.New(fakeops.Config{VMs: 2, Hosts: 1, Clusters: 1, Users: map[string]fakeops.User{
		"svc": {Password: "svc-pass"},
		"ann": {Password: "ann-pass", Kinds: []string{"VirtualMachine"}},
		"bob": {Password: "bob-pass", Kinds: []string{"HostSystem"}},
	}})
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv.URL
}

func TestLogins(t *testing.T) {
	f, host := lab(t)
	const all, anns, bobs = "cl-00000 esx-00000 vm-00000 vm-00001", "vm-00000 vm-00001", "esx-00000"
	s := start(t, "host: "+host+"\nuser: svc\npassword: svc-pass\n")
	// Twice, so that the second round comes from the caches.
	for range 2 {
		for _, c := range []struct {
			user, password string
			code           int
			want           string
		}{
			{"", "", 200, all}, {"ann", "ann-pass", 200, anns}, {"bob", "bob-pass", 200, bobs},
			{"ann", "bob-pass", 401, "rejected"}, {"eve", "x", 401, "rejected"}, {"ann", "", 401, "may not be empty"},
		} {
			code, got := s.names("", c.user, c.password, everything)
			if code != c.code || got != c.want && (code == 200 || !strings.Contains(got, c.want)) {
				t.Errorf("%s:%s: HTTP %d %s", c.user, c.password, code, got)
			}
		}
	}
	if n := f.Logins.Load(); n != 5 {
		t.Errorf("%d logins, want one for each of 5 credentials", n)
	}
	req, _ := http.NewRequest("GET", s.url+"/api/v1/label/name/values", nil)
	req.Header.Set("Authorization", "Bearer something")
	if code, got := s.do(req); code != 401 {
		t.Errorf("a bearer token fell back to the service account: HTTP %d %s", code, got)
	}
	for _, secret := range []string{"svc-pass", "ann-pass", "bob-pass", "token-"} {
		if strings.Contains(s.logs.String(), secret) {
			t.Errorf("the log has %s", secret)
		}
	}
	if !strings.Contains(s.logs.String(), "user=ann") || !strings.Contains(s.logs.String(), "user=svc") {
		t.Error("the log does not say who asked")
	}
}

func TestRequireLogin(t *testing.T) {
	_, host := lab(t)
	for _, s := range []*server{
		start(t, "host: "+host+"\nrequire-login: true\n"),
		start(t, "host: "+host+"\nuser: svc\npassword: svc-pass\nrequire-login: true\n"),
		start(t, "instances: [{name: lab, host: '"+host+"'}]"),
	} {
		for _, path := range []string{"/api/v1/labels", "/api/v1/metadata", "/api/v1/status/buildinfo", "/api/v1/label/name/values", "/api/v1/series?match[]=x", "/api/v1/query_range"} {
			req, _ := http.NewRequest("GET", s.url+path, nil)
			if code, got := s.do(req); code != 401 {
				t.Errorf("%s: HTTP %d %s", path, code, got)
			}
		}
		if code, got := s.names("", "ann", "ann-pass", everything); code != 200 || got != "vm-00000 vm-00001" {
			t.Errorf("HTTP %d %s", code, got)
		}
	}
}

func TestInstancesAndMetrics(t *testing.T) {
	_, one := lab(t)
	two := httptest.NewServer(fakeops.New(fakeops.Config{VMs: 1, Users: map[string]fakeops.User{"other": {Password: "o"}}}))
	defer two.Close()
	s := start(t, `
instances:
  - {name: one, host: "`+one+`", user: svc, password: svc-pass}
  - {name: two, host: "`+two.URL+`", user: other, password: o}
`)
	for path, want := range map[string]string{"/ops/one": "cl-00000 esx-00000 vm-00000 vm-00001", "/ops/two": "vm-00000"} {
		for range 2 {
			if code, got := s.names(path, "", "", everything); code != 200 || got != want {
				t.Errorf("%s: HTTP %d %s", path, code, got)
			}
		}
	}
	if code, got := s.names("/ops/two", "ann", "ann-pass", everything); code != 401 {
		t.Errorf("a login for one works on two: HTTP %d %s", code, got)
	}
	for _, path := range []string{"", "/ops/three"} {
		if code, _ := s.names(path, "", "", everything); code != 404 {
			t.Errorf("%q: HTTP %d", path, code)
		}
	}
	resp, err := http.Get(s.url + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	for _, want := range []string{
		`opsql_http_request_duration_seconds_count{code="200",endpoint="/api/v1/query",ops="one"} 2`,
		`opsql_http_request_duration_seconds_count{code="401",endpoint="/api/v1/query",ops="two"} 1`,
		`opsql_ops_call_duration_seconds_count{code="200",endpoint="/api/resources/query",ops="one"} 1`,
		`opsql_ops_logins_total{ops="one",result="ok"} 1`,
		`opsql_ops_logins_total{ops="two",result="rejected"} 1`,
		`opsql_cache_requests_total{cache="resources",ops="one",result="hit"} 1`,
		`opsql_cache_requests_total{cache="resources",ops="one",result="miss"} 1`,
		"go_goroutines ",
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("no %s in\n%s", want, grep(string(b), "opsql_"))
		}
	}
}

func grep(s, part string) string {
	var out []string
	for l := range strings.Lines(s) {
		if strings.HasPrefix(l, part) && !strings.Contains(l, "_bucket") {
			out = append(out, l)
		}
	}
	return strings.Join(out, "")
}

func TestCAFile(t *testing.T) {
	srv := httptest.NewTLSServer(fakeops.New(fakeops.Config{VMs: 1, Users: map[string]fakeops.User{"u": {Password: "p"}}}))
	defer srv.Close()
	srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelInfo)
	ca := filepath.ToSlash(filepath.Join(t.TempDir(), "ca.pem"))
	os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600)
	base := "host: " + srv.URL + "\nuser: u\npassword: p\n"
	for extra, want := range map[string]int{"": 422, "ca-file: '" + ca + "'\n": 200, "insecure: true\n": 200} {
		if code, got := start(t, base+extra).names("", "", "", everything); code != want {
			t.Errorf("%q: HTTP %d %s", extra, code, got)
		}
	}
}

func TestNoLoginAtAll(t *testing.T) {
	cfg, err := config.Load([]string{"--host", "h"}, func(string) string { return "" }, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	_, err = newHandler(cfg, slog.New(slog.DiscardHandler), func() (*ops.Session, error) { return nil, os.ErrNotExist })
	if err == nil || !strings.Contains(err.Error(), "OPS_USER") {
		t.Errorf("got %v", err)
	}
}
