// Package config reads the settings of opsql from flags, environment variables
// and a YAML file, in this order of precedence.
package config

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Secret does not show its value when it is printed or logged.
type Secret string

func (s Secret) String() string {
	if s == "" {
		return ""
	}
	return "(hidden)"
}

// GoString is for %#v.
func (s Secret) GoString() string { return s.String() }

// LogValue is for slog.
func (s Secret) LogValue() slog.Value { return slog.StringValue(s.String()) }

// Config has all settings.
type Config struct {
	Listen, TLSCert, TLSKey string
	LogFormat, LogLevel     string
	RequireLogin            bool

	Lookback, Timeout                                time.Duration
	MaxSamples, MaxResources, Concurrency, BatchSize int
	ResourceTTL, PropertyTTL, NameTTL                time.Duration
	AllowBroad, Rollups, Latest                      bool

	Instances []Instance
}

// Instance is one Ops server and how to sign in to it.
type Instance struct {
	// Name is part of the path. It is empty for the only instance when that is
	// not configured in the list.
	Name           string `yaml:"name"`
	Host           string `yaml:"host"`
	Insecure       bool   `yaml:"insecure"`
	CAFile         string `yaml:"ca-file"`
	User           string `yaml:"user"`
	Password       Secret `yaml:"password"`
	PasswordEnv    string `yaml:"password-env"`
	PasswordFile   string `yaml:"password-file"`
	AuthSource     string `yaml:"auth-source"`
	UserAuthSource string `yaml:"user-auth-source"`
	Token          Secret `yaml:"-"` // from OPS_TOKEN
}

type file struct {
	Instances []Instance           `yaml:"instances"`
	Password  Secret               `yaml:"password"`
	Settings  map[string]yaml.Node `yaml:",inline"`
}

// instanceFlags describe the only Ops server when there is no list. Their
// variables start with OPS_ and those of all others with OPSQL_.
var instanceFlags = []string{"host", "insecure", "ca-file", "user", "password-file", "auth-source", "user-auth-source"}

func envName(name string) string {
	prefix := "OPSQL_"
	for _, f := range instanceFlags {
		if f == name {
			prefix = "OPS_"
		}
	}
	return prefix + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

// Load reads the settings. It returns flag.ErrHelp if args ask for help, which
// it writes to out.
func Load(args []string, getenv func(string) string, out io.Writer) (*Config, error) {
	c, one := &Config{}, Instance{}
	fs := flag.NewFlagSet("opsql", flag.ContinueOnError)
	fs.SetOutput(out)
	path := fs.String("config", "", "YAML `file` with settings, named as these flags")
	fs.StringVar(&c.Listen, "listen", "127.0.0.1:9095", "`address` to serve on")
	fs.StringVar(&c.TLSCert, "tls-cert", "", "PEM `file` with the certificate, to serve HTTPS")
	fs.StringVar(&c.TLSKey, "tls-key", "", "PEM `file` with the key of tls-cert")
	fs.StringVar(&c.LogFormat, "log-format", "text", "text or json")
	fs.StringVar(&c.LogLevel, "log-level", "info", "debug, info, warn or error")
	fs.BoolVar(&c.RequireLogin, "require-login", false, "refuse requests without a user name and password, also if there is a service account")

	fs.StringVar(&one.Host, "host", "", "Ops host, default from the saved session")
	fs.BoolVar(&one.Insecure, "insecure", false, "skip TLS certificate checks for Ops")
	fs.StringVar(&one.CAFile, "ca-file", "", "PEM `file` with CA certificates to trust for Ops, besides those of the system")
	fs.StringVar(&one.User, "user", "", "`name` of the service account")
	fs.StringVar(&one.PasswordFile, "password-file", "", "`file` with the password of the service account. Or set OPS_PASSWORD")
	fs.StringVar(&one.AuthSource, "auth-source", "", "auth source `name` of the service account, empty for a local account")
	fs.StringVar(&one.UserAuthSource, "user-auth-source", "", "auth source `name` of the users that sign in through opsql, empty for local accounts")

	fs.DurationVar(&c.Lookback, "lookback-delta", 10*time.Minute, "how old a sample may be and still count as current")
	fs.DurationVar(&c.Timeout, "timeout", 2*time.Minute, "longest time for one query")
	fs.IntVar(&c.MaxSamples, "max-samples", 50_000_000, "most samples one query may hold in memory")
	fs.IntVar(&c.MaxResources, "max-resources", 5000, "most resources one selector may match")
	fs.IntVar(&c.Concurrency, "concurrency", 8, "calls in flight to each Ops, for all queries together")
	fs.IntVar(&c.BatchSize, "batch-size", 1000, "most resources in one stats call")
	fs.DurationVar(&c.ResourceTTL, "resource-ttl", time.Minute, "how long to remember resources")
	fs.DurationVar(&c.PropertyTTL, "property-ttl", 5*time.Minute, "how long to remember property values and tags")
	fs.DurationVar(&c.NameTTL, "name-ttl", 10*time.Minute, "how long to remember names of metrics and properties")
	fs.BoolVar(&c.AllowBroad, "allow-broad", false, "allow queries that do not say which resources they are about")
	fs.BoolVar(&c.Rollups, "rollups", true, "let Ops work out avg_over_time and similar where that gives the same result")
	fs.BoolVar(&c.Latest, "latest", false, "answer instant queries for now from the latest values")
	fs.Usage = func() {
		fmt.Fprintln(out, "Usage of opsql. Every flag can also be set in the file, or as OPS_... or OPSQL_...; see README.md.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}

	given := map[string]string{} // flag -> where its value is from
	fs.Visit(func(f *flag.Flag) { given[f.Name] = "--" + f.Name })
	if *path == "" {
		*path = getenv(envName("config"))
	}
	var f file
	if *path != "" {
		b, err := os.ReadFile(*path)
		if err != nil {
			return nil, err
		}
		d := yaml.NewDecoder(bytes.NewReader(b))
		d.KnownFields(true)
		if err := d.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s: %w", *path, err)
		}
	}
	var fail error
	fs.VisitAll(func(fl *flag.Flag) {
		if given[fl.Name] != "" || fl.Name == "config" {
			return
		}
		if v := getenv(envName(fl.Name)); v != "" {
			if err := fl.Value.Set(v); err != nil {
				fail = errors.Join(fail, fmt.Errorf("%s: %q: %w", envName(fl.Name), v, err))
			}
			given[fl.Name] = envName(fl.Name)
		} else if n, ok := f.Settings[fl.Name]; ok {
			if n.Kind != yaml.ScalarNode {
				fail = errors.Join(fail, fmt.Errorf("%s: line %d: %s must be a single value", *path, n.Line, fl.Name))
			} else if err := fl.Value.Set(n.Value); err != nil {
				fail = errors.Join(fail, fmt.Errorf("%s: line %d: %s: %w", *path, n.Line, fl.Name, err))
			}
			given[fl.Name] = *path
		}
	})
	for name, n := range f.Settings {
		if fs.Lookup(name) == nil || name == "config" {
			fail = errors.Join(fail, fmt.Errorf("%s: line %d: there is no setting %q", *path, n.Line, name))
		}
	}
	if fail != nil {
		return nil, fail
	}

	if len(f.Instances) == 0 {
		one.Password = Secret(getenv("OPS_PASSWORD"))
		one.Token = Secret(getenv("OPS_TOKEN"))
		if one.Password == "" && one.PasswordFile == "" {
			one.Password = f.Password
		}
		c.Instances = []Instance{one}
	} else {
		// Variables may be left from the probe tool, so they do no harm.
		for _, name := range instanceFlags {
			if from := given[name]; from != "" && from != envName(name) {
				return nil, fmt.Errorf("%s (%s) has no effect together with a list of instances: set it there", name, from)
			}
		}
		if f.Password != "" {
			return nil, errors.New("password has no effect together with a list of instances: set it there")
		}
		c.Instances = f.Instances
	}
	return c, c.check(getenv)
}

var instanceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func (c *Config) check(getenv func(string) string) error {
	if (c.TLSCert == "") != (c.TLSKey == "") {
		return errors.New("tls-cert and tls-key need each other")
	}
	if c.LogFormat != "text" && c.LogFormat != "json" {
		return fmt.Errorf("log-format must be text or json, not %q", c.LogFormat)
	}
	if err := new(slog.Level).UnmarshalText([]byte(c.LogLevel)); err != nil {
		return fmt.Errorf("log-level: %w", err)
	}
	for name, ok := range map[string]bool{
		"lookback-delta": c.Lookback > 0, "timeout": c.Timeout > 0, "max-samples": c.MaxSamples > 0, "max-resources": c.MaxResources > 0,
		"concurrency": c.Concurrency > 0, "batch-size": c.BatchSize > 0 && c.BatchSize <= 1000,
		"resource-ttl": c.ResourceTTL > 0, "property-ttl": c.PropertyTTL > 0, "name-ttl": c.NameTTL > 0,
	} {
		if !ok {
			return fmt.Errorf("%s is out of range", name)
		}
	}
	seen := map[string]bool{}
	for i := range c.Instances {
		in := &c.Instances[i]
		what := "Ops"
		if len(c.Instances) > 1 || in.Name != "" {
			what = fmt.Sprintf("instance %q", in.Name)
			if !instanceName.MatchString(in.Name) {
				return fmt.Errorf("%s: the name must be of letters, digits, dots, dashes and underscores", what)
			}
			if in.Host == "" {
				return fmt.Errorf("%s: the host is missing", what)
			}
		}
		if seen[in.Name] {
			return fmt.Errorf("%s is there twice", what)
		}
		seen[in.Name] = true
		if err := in.check(getenv); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
	}
	return nil
}

func (in *Instance) check(getenv func(string) string) error {
	if strings.Contains(in.Host, "@") {
		return errors.New("the host may not have credentials in it")
	}
	n := 0
	for _, set := range []bool{in.Password != "", in.PasswordEnv != "", in.PasswordFile != ""} {
		if set {
			n++
		}
	}
	if n > 1 {
		return errors.New("the password is set in more than one way")
	}
	if in.PasswordEnv != "" {
		if in.Password = Secret(getenv(in.PasswordEnv)); in.Password == "" {
			return fmt.Errorf("the variable %s with the password is not set", in.PasswordEnv)
		}
	}
	if in.PasswordFile != "" {
		b, err := os.ReadFile(in.PasswordFile)
		if err != nil {
			return err
		}
		if in.Password = Secret(strings.TrimRight(string(b), "\r\n")); in.Password == "" {
			return fmt.Errorf("%s is empty", in.PasswordFile)
		}
	}
	switch {
	case in.User != "" && in.Password == "":
		return fmt.Errorf("the user %q has no password: set OPS_PASSWORD or password-file, or leave out the user", in.User)
	case in.User == "" && in.Password != "":
		return errors.New("there is a password but no user: set OPS_USER or user")
	case in.User != "" && in.Token != "":
		return errors.New("OPS_TOKEN and a service account are both set: use one of them")
	}
	return nil
}
