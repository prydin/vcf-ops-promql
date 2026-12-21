// Command opsql answers PromQL queries with data from VCF Operations.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prydin/ops-query/internal/api"
	"github.com/prydin/ops-query/internal/config"
	"github.com/prydin/ops-query/internal/metrics"
	"github.com/prydin/ops-query/internal/ops"
	"github.com/prydin/ops-query/internal/storage"
)

// version is set when an image is built.
var version = "dev"

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println("opsql", version)
		return
	}
	cfg, err := config.Load(os.Args[1:], os.Getenv, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err == nil {
		err = run(cfg)
	}
	if err != nil {
		slog.New(slog.NewTextHandler(os.Stderr, nil)).Error("opsql stopped", "err", err)
		os.Exit(1)
	}
}

func run(cfg *config.Config) error {
	log := newLogger(cfg)
	handler, err := newHandler(cfg, log, ops.LoadSession)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       time.Minute,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
	}
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	if a, ok := ln.Addr().(*net.TCPAddr); ok && !a.IP.IsLoopback() && cfg.TLSCert == "" {
		log.Warn("other machines can reach opsql without encryption, also with passwords: set tls-cert and tls-key", "address", cfg.Listen)
	}
	// docker stop sends SIGTERM.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(c)
	}()
	log.Info("listening", "version", version, "address", ln.Addr().String(), "tls", cfg.TLSCert != "", "lookback", cfg.Lookback)
	if cfg.TLSCert != "" {
		err = srv.ServeTLS(ln, cfg.TLSCert, cfg.TLSKey)
	} else {
		err = srv.Serve(ln)
	}
	if !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-closed
	log.Info("stopped")
	return nil
}

func newLogger(cfg *config.Config) *slog.Logger {
	var level slog.Level
	level.UnmarshalText([]byte(cfg.LogLevel)) // checked by config
	o := &slog.HandlerOptions{Level: level}
	if cfg.LogFormat == "json" {
		// Seconds are easier to work with than nanoseconds.
		o.ReplaceAttr = func(_ []string, a slog.Attr) slog.Attr {
			if a.Value.Kind() == slog.KindDuration {
				a.Value = slog.Float64Value(a.Value.Duration().Seconds())
			}
			return a
		}
		return slog.New(slog.NewJSONHandler(os.Stderr, o))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, o))
}

// newHandler serves each instance on /ops/<name>/, and the only one also on /.
func newHandler(cfg *config.Config, log *slog.Logger, session func() (*ops.Session, error)) (http.Handler, error) {
	p := parser.NewParser(parser.Options{})
	engine := promql.NewEngine(promql.EngineOpts{
		Logger:               log,
		MaxSamples:           cfg.MaxSamples,
		Timeout:              cfg.Timeout,
		LookbackDelta:        cfg.Lookback,
		EnableAtModifier:     true,
		EnableNegativeOffset: true,
		Parser:               p,
	})
	m := metrics.New()
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", m.Handler())
	mux.HandleFunc("GET /-/healthy", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "opsql is healthy.") })
	for _, in := range cfg.Instances {
		name, log := in.Name, log
		if name == "" {
			name = "default"
		} else {
			log = log.With("ops", name)
		}
		client, err := newClient(in, cfg, log, m, name, session)
		if err != nil {
			return nil, err
		}
		q := &storage.Queryable{
			Client: client, MaxResources: cfg.MaxResources, MaxSamples: cfg.MaxSamples,
			AllowBroad: cfg.AllowBroad, Rollups: cfg.Rollups, Latest: cfg.Latest,
			ResourceTTL: cfg.ResourceTTL, PropertyTTL: cfg.PropertyTTL, NameTTL: cfg.NameTTL,
			OnCache: m.OnCache(name),
		}
		a := &api.API{Parser: p, Engine: engine, Storage: q, Log: log, Now: time.Now, RequireLogin: cfg.RequireLogin, OnRequest: m.OnRequest(name)}
		h := a.Handler()
		if in.Name != "" {
			mux.Handle("/ops/"+name+"/", http.StripPrefix("/ops/"+name, h))
		}
		if len(cfg.Instances) == 1 {
			mux.Handle("/", h)
		}
	}
	if len(cfg.Instances) > 1 {
		mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "opsql serves several Ops instances here: use the URL /ops/<name> of one", http.StatusNotFound)
		})
	}
	return mux, nil
}

func newClient(in config.Instance, cfg *config.Config, log *slog.Logger, m *metrics.Metrics, name string, session func() (*ops.Session, error)) (*ops.Client, error) {
	c := ops.Config{
		User: in.User, Password: string(in.Password), AuthSource: in.AuthSource, UserAuthSource: in.UserAuthSource,
		Concurrency: cfg.Concurrency, BatchSize: cfg.BatchSize, OnCall: m.OnCall(name), OnLogin: m.OnLogin(name),
	}
	account := "none, every request needs a user name and password"
	switch {
	case cfg.RequireLogin:
		c.Password = "" // not used, so not kept
	case in.Token != "":
		c.Login, account = ops.StaticToken(string(in.Token)), "OPS_TOKEN"
	case in.User != "":
		account = in.User
	case in.Name == "":
		// For development: what "probe login" left.
		s, err := session()
		if err != nil {
			return nil, fmt.Errorf("no service account is set, and there is no saved session: set OPS_USER and OPS_PASSWORD, or use --require-login (%w)", err)
		}
		if in.Host != "" && in.Host != s.Host {
			return nil, errors.New("no service account is set, and the saved session is for another Ops host: set OPS_USER and OPS_PASSWORD, or use --require-login")
		}
		in.Host, in.Insecure = s.Host, in.Insecure || s.Insecure
		c.Login, account = ops.TokenSource(ops.SessionToken), "saved session of the probe tool"
	}
	if in.Host == "" {
		return nil, errors.New("no Ops host: set --host or OPS_HOST")
	}
	if in.CAFile != "" {
		b, err := os.ReadFile(in.CAFile)
		if err != nil {
			return nil, err
		}
		if c.RootCAs, err = x509.SystemCertPool(); err != nil {
			c.RootCAs = x509.NewCertPool()
		}
		if !c.RootCAs.AppendCertsFromPEM(b) {
			return nil, fmt.Errorf("%s has no PEM certificates", in.CAFile)
		}
	}
	c.Host, c.Insecure = in.Host, in.Insecure
	log.Info("serving Ops", "host", in.Host, "serviceAccount", account)
	if in.Insecure || strings.HasPrefix(in.Host, "http://") {
		log.Warn("the identity of the Ops server is not checked, and passwords are sent to it: set ca-file instead of insecure", "host", in.Host)
	}
	if (c.Login != nil || c.Password != "") && !loopback(cfg.Listen) {
		log.Warn("anyone who can reach opsql can read what the service account can read: set require-login to prevent that", "address", cfg.Listen)
	}
	return ops.NewClient(c), nil
}

func loopback(address string) bool {
	host, _, err := net.SplitHostPort(address)
	ip := net.ParseIP(host)
	return err == nil && (host == "localhost" || ip != nil && ip.IsLoopback())
}
