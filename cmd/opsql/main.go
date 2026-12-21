// Command opsql answers PromQL queries with data from VCF Operations.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"time"

	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prydin/ops-query/internal/api"
	"github.com/prydin/ops-query/internal/ops"
	"github.com/prydin/ops-query/internal/storage"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("opsql stopped", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	listen := flag.String("listen", "127.0.0.1:9095", "address to serve on; opsql has no login of its own yet")
	host := flag.String("host", os.Getenv("OPS_HOST"), "Ops host, default from the saved session")
	insecure := flag.Bool("insecure", false, "skip TLS certificate checks, also on if the saved session has it")
	lookback := flag.Duration("lookback-delta", 10*time.Minute, "how old a sample may be and still count as current")
	timeout := flag.Duration("timeout", 2*time.Minute, "longest time for one query")
	maxSamples := flag.Int("max-samples", 50_000_000, "most samples one query may hold in memory")
	maxResources := flag.Int("max-resources", 5000, "most resources one selector may match")
	concurrency := flag.Int("concurrency", 8, "requests to Ops in flight, for all queries together")
	batch := flag.Int("batch-size", ops.MaxBatch, "most resources in one stats request")
	broad := flag.Bool("allow-broad", false, "allow queries without a matcher on resource_kind, adapter_kind, name or resource_id")
	rollups := flag.Bool("rollups", true, "let Ops work out avg_over_time, min, max, sum and count_over_time where that gives the same result")
	latest := flag.Bool("latest", false, "answer instant queries for now from the latest values")
	flag.Parse()

	// With OPS_TOKEN the saved session is not used at all.
	token := ops.TokenSource(ops.SessionToken)
	if t := os.Getenv("OPS_TOKEN"); t != "" {
		token = ops.StaticToken(t)
	} else {
		s, err := ops.LoadSession()
		if err != nil {
			return err
		}
		if *host != "" && *host != s.Host {
			return errors.New("the saved session is for another Ops host, run \"probe login\" for this one")
		}
		*host, *insecure = s.Host, *insecure || s.Insecure
	}
	if *host == "" {
		return errors.New("no Ops host: set --host or OPS_HOST")
	}

	client := ops.NewClient(ops.Config{Host: *host, Insecure: *insecure, Token: token, Concurrency: *concurrency, BatchSize: *batch})
	p := parser.NewParser(parser.Options{})
	a := &api.API{
		Parser: p,
		Engine: promql.NewEngine(promql.EngineOpts{
			Logger:               log,
			MaxSamples:           *maxSamples,
			Timeout:              *timeout,
			LookbackDelta:        *lookback,
			EnableAtModifier:     true,
			EnableNegativeOffset: true,
			Parser:               p,
		}),
		Storage: &storage.Queryable{Client: client, MaxResources: *maxResources, MaxSamples: *maxSamples, AllowBroad: *broad, Rollups: *rollups, Latest: *latest},
		Log:     log,
		Now:     time.Now,
	}
	srv := &http.Server{Addr: *listen, Handler: a.Handler(), ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(c)
	}()
	log.Info("listening", "address", *listen, "ops", *host, "lookback", *lookback)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
