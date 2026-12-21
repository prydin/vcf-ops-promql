package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func load(t *testing.T, yaml string, env map[string]string, args ...string) (*Config, error) {
	t.Helper()
	if yaml != "" {
		p := filepath.Join(t.TempDir(), "opsql.yaml")
		if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "--config", p)
	}
	return Load(args, func(k string) string { return env[k] }, io.Discard)
}

func TestPrecedence(t *testing.T) {
	yaml := "max-resources: 1\ntimeout: 1s\nlookback-delta: 7m\nmax-samples: 50_000\nrollups: false\nhost: file\nuser: fred\npassword: 12345\n"
	c, err := load(t, yaml, map[string]string{"OPSQL_MAX_RESOURCES": "2", "OPSQL_TIMEOUT": "2s", "OPS_HOST": "env"}, "--max-resources", "3")
	if err != nil {
		t.Fatal(err)
	}
	in := c.Instances[0]
	if c.MaxResources != 3 || c.Timeout != 2*time.Second || c.Lookback != 7*time.Minute || c.MaxSamples != 50000 || c.Rollups ||
		c.NameTTL != 10*time.Minute || in.Host != "env" || in.User != "fred" || in.Password != "12345" || in.Name != "" {
		t.Errorf("%+v", c)
	}
}

func TestInstances(t *testing.T) {
	secret := filepath.ToSlash(filepath.Join(t.TempDir(), "pw"))
	os.WriteFile(secret, []byte("from file\r\n"), 0o600)
	c, err := load(t, `
require-login: false
instances:
  - {name: a, host: ops-a, user: u, password-env: PW_A, auth-source: corp}
  - {name: b, host: ops-b, user: u, password-file: "`+secret+`", ca-file: ca.pem}
  - {name: c, host: ops-c, user-auth-source: sso}
`, map[string]string{"PW_A": "from env", "OPS_HOST": "left over", "OPS_USER": "left over", "OPS_PASSWORD": "x"})
	if err != nil {
		t.Fatal(err)
	}
	a, b, d := c.Instances[0], c.Instances[1], c.Instances[2]
	if len(c.Instances) != 3 || a.Password != "from env" || a.AuthSource != "corp" || b.Password != "from file" || b.CAFile != "ca.pem" || d.User != "" || d.UserAuthSource != "sso" {
		t.Errorf("%#v", c.Instances)
	}
	for _, f := range []string{"%v", "%+v", "%#v", "%s"} {
		if s := fmt.Sprintf(f, c.Instances); strings.Contains(s, "from ") {
			t.Errorf("%s shows a password: %s", f, s)
		}
	}
}

func TestMistakes(t *testing.T) {
	one := "instances: [{name: a, host: h}]\n"
	for _, c := range []struct {
		yaml, env, want string
		args            []string
	}{
		{yaml: "max-resource: 1", want: `there is no setting "max-resource"`},
		{yaml: "timeout: soon", want: "line 1: timeout"},
		{yaml: "timeout: [1s]", want: "single value"},
		{yaml: "timeout: 0s", want: "timeout is out of range"},
		{yaml: "batch-size: 1001", want: "batch-size is out of range"},
		{yaml: "tls-cert: x", want: "need each other"},
		{yaml: "log-format: xml", want: "text or json"},
		{yaml: "log-level: loud", want: "log-level"},
		{yaml: "instances: [{name: a, hots: h}]", want: "hots"},
		{yaml: "instances: [{name: a}]", want: "host is missing"},
		{yaml: "instances: [{host: h}, {name: b, host: h}]", want: "the name must be"},
		{yaml: "instances: [{name: a/b, host: h}]", want: "the name must be"},
		{yaml: "instances: [{name: a, host: h}, {name: a, host: h}]", want: "twice"},
		{yaml: "instances: [{name: a, host: h, user: u}]", want: "no password"},
		{yaml: "instances: [{name: a, host: h, user: u, password-env: NONE}]", want: "NONE with the password is not set"},
		{yaml: "instances: [{name: a, host: h, user: u, password: x, password-env: Y}]", want: "more than one way"},
		{yaml: one + "user: u", want: "user"},
		{yaml: one + "password: u", want: "set it there"},
		{yaml: one, args: []string{"--host", "x"}, want: "host (--host) has no effect"},
		{yaml: "host: https://u:p@h", want: "may not have credentials"},
		{env: "OPS_USER", want: "no password"},
		{env: "OPS_PASSWORD", want: "no user"},
		{env: "OPSQL_CONCURRENCY", want: "OPSQL_CONCURRENCY"},
		{args: []string{"extra"}, want: "unexpected argument"},
	} {
		_, err := load(t, c.yaml, map[string]string{c.env: "x"}, c.args...)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s%s%v: got %v, want %q", c.yaml, c.env, c.args, err, c.want)
		}
	}
	if _, err := load(t, "", nil, "--help"); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("help: %v", err)
	}
}

// TestExample keeps the example in the repository valid.
func TestExample(t *testing.T) {
	c, err := Load([]string{"--config", "../../opsql.example.yaml"}, func(k string) string {
		return map[string]string{"PROD_OPS_PASSWORD": "x"}[k]
	}, io.Discard)
	if err != nil || len(c.Instances) != 2 {
		t.Errorf("%v %+v", err, c)
	}
}
