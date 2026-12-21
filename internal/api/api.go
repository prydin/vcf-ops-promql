// Package api serves the parts of the Prometheus HTTP API that Grafana needs.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"runtime"
	"strconv"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prydin/ops-query/internal/ops"
	"github.com/prydin/ops-query/internal/storage"
)

// compatVersion is the Prometheus release whose engine is built in. Grafana
// uses it to decide which features to offer.
const compatVersion = "3.17.0"

// maxPoints is the limit per series that Prometheus also has.
const maxPoints = 11000

// API answers queries with an engine and a storage.
type API struct {
	Engine  *promql.Engine
	Parser  parser.Parser
	Storage *storage.Queryable
	Log     *slog.Logger
	Now     func() time.Time
	// RequireLogin refuses requests without credentials.
	RequireLogin bool
	// OnRequest, if set, is told about every request.
	OnRequest func(endpoint, code string, d time.Duration)
}

// Handler returns the HTTP handler.
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	handle := func(method, path string, h http.HandlerFunc) {
		mux.HandleFunc(method+" "+path, a.observed(path, a.auth(h)))
	}
	for _, m := range []string{"GET", "POST"} {
		handle(m, "/api/v1/query", a.query)
		handle(m, "/api/v1/query_range", a.queryRange)
		handle(m, "/api/v1/labels", a.labelNames)
		handle(m, "/api/v1/series", a.series)
	}
	handle("GET", "/api/v1/label/{name}/values", a.labelValues)
	handle("GET", "/api/v1/metadata", a.metadata)
	handle("GET", "/api/v1/status/buildinfo", func(w http.ResponseWriter, _ *http.Request) {
		a.reply(w, http.StatusOK, response{Status: "success", Data: map[string]string{
			"version": compatVersion, "revision": "opsql", "branch": "", "buildUser": "", "buildDate": "", "goVersion": runtime.Version(),
		}})
	})
	mux.HandleFunc("GET /-/healthy", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "opsql is healthy.") })
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		a.fail(w, http.StatusNotFound, "not_found", fmt.Errorf("%s is not available", r.URL.Path))
	})
	return mux
}

type response struct {
	Status    string   `json:"status"`
	Data      any      `json:"data,omitempty"`
	ErrorType string   `json:"errorType,omitempty"`
	Error     string   `json:"error,omitempty"`
	Warnings  []string `json:"warnings,omitempty"`
	Infos     []string `json:"infos,omitempty"`
}

type queryData struct {
	ResultType parser.ValueType `json:"resultType"`
	Result     any              `json:"result"`
}

func (a *API) query(w http.ResponseWriter, r *http.Request) {
	ts := a.Now()
	if s := r.FormValue("time"); s != "" {
		var err error
		if ts, err = parseTime(s); err != nil {
			a.badParam(w, "time", err)
			return
		}
	}
	a.run(w, r, func(ctx context.Context, opts promql.QueryOpts) (promql.Query, error) {
		return a.Engine.NewInstantQuery(ctx, a.Storage, opts, r.FormValue("query"), ts)
	})
}

func (a *API) queryRange(w http.ResponseWriter, r *http.Request) {
	start, err := parseTime(r.FormValue("start"))
	if err != nil {
		a.badParam(w, "start", err)
		return
	}
	end, err := parseTime(r.FormValue("end"))
	if err != nil {
		a.badParam(w, "end", err)
		return
	}
	if end.Before(start) {
		a.badParam(w, "end", errors.New("end timestamp must not be before start time"))
		return
	}
	step, err := parseDuration(r.FormValue("step"))
	if err != nil {
		a.badParam(w, "step", err)
		return
	}
	if step <= 0 {
		a.badParam(w, "step", errors.New("the step must be positive"))
		return
	}
	if end.Sub(start)/step > maxPoints {
		a.fail(w, http.StatusBadRequest, "bad_data", fmt.Errorf("exceeded maximum resolution of %d points per timeseries, try a larger step", maxPoints))
		return
	}
	a.run(w, r, func(ctx context.Context, opts promql.QueryOpts) (promql.Query, error) {
		return a.Engine.NewRangeQuery(ctx, a.Storage, opts, r.FormValue("query"), start, end, step)
	})
}

func (a *API) run(w http.ResponseWriter, r *http.Request, prepare func(context.Context, promql.QueryOpts) (promql.Query, error)) {
	ctx := r.Context()
	if s := r.FormValue("timeout"); s != "" {
		d, err := parseDuration(s)
		if err != nil {
			a.badParam(w, "timeout", err)
			return
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	var lookback time.Duration // 0 means the engine's default
	if s := r.FormValue("lookback_delta"); s != "" {
		var err error
		if lookback, err = parseDuration(s); err != nil {
			a.badParam(w, "lookback_delta", err)
			return
		}
	}
	expr, err := a.Parser.ParseExpr(r.FormValue("query"))
	if err != nil {
		a.fail(w, http.StatusBadRequest, "bad_data", err)
		return
	}
	ctx, err = storage.WithQuery(ctx, expr)
	if err != nil {
		a.fail(w, http.StatusBadRequest, "bad_data", err)
		return
	}
	ctx, calls := ops.CountCalls(ctx)
	started := time.Now()
	q, err := prepare(ctx, promql.NewPrometheusQueryOpts(false, lookback, nil))
	if err != nil {
		a.fail(w, http.StatusBadRequest, "bad_data", err)
		return
	}
	defer q.Close()
	res := q.Exec(ctx)
	w.Header().Set("X-Opsql-Ops-Calls", strconv.FormatInt(calls.Load(), 10))
	a.Log.Info("query", "user", a.user(ctx), "query", r.FormValue("query"), "duration", time.Since(started), "opsCalls", calls.Load(), "err", res.Err)
	if res.Err != nil {
		code, kind := classify(res.Err)
		if kind == "timeout" {
			res.Err = errors.New("the query took too long: shorten the time range, add matchers, or raise --timeout")
		}
		a.fail(w, code, kind, res.Err)
		return
	}
	warnings, infos := res.Warnings.AsStrings(r.FormValue("query"), 10, 10)
	a.reply(w, http.StatusOK, response{Status: "success", Warnings: warnings, Infos: infos,
		Data: queryData{ResultType: res.Value.Type(), Result: result(res.Value)}})
}

// result makes sure that nothing found is [] and not null.
func result(v parser.Value) any {
	switch x := v.(type) {
	case promql.Vector:
		if len(x) == 0 {
			return []any{}
		}
	case promql.Matrix:
		if len(x) == 0 {
			return []any{}
		}
	}
	return v
}

func classify(err error) (int, string) {
	var (
		canceled promql.ErrQueryCanceled
		timeout  promql.ErrQueryTimeout
	)
	switch {
	case errors.As(err, &canceled), errors.Is(err, context.Canceled):
		return 499, "canceled"
	case errors.As(err, &timeout), errors.Is(err, context.DeadlineExceeded):
		return http.StatusServiceUnavailable, "timeout"
	}
	return http.StatusUnprocessableEntity, "execution"
}

func (a *API) badParam(w http.ResponseWriter, name string, err error) {
	a.fail(w, http.StatusBadRequest, "bad_data", fmt.Errorf("invalid parameter %q: %w", name, err))
}

func (a *API) fail(w http.ResponseWriter, code int, kind string, err error) {
	a.reply(w, code, response{Status: "error", ErrorType: kind, Error: err.Error()})
}

func (a *API) reply(w http.ResponseWriter, code int, r response) {
	b, err := json.Marshal(r)
	if err != nil {
		a.Log.Error("encode response", "err", err)
		http.Error(w, "could not encode the response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	w.Write(b)
}

func parseTime(s string) (time.Time, error) {
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		if math.IsNaN(f) || math.Abs(f) > math.MaxInt64/1e9 {
			return time.Time{}, fmt.Errorf("cannot parse %q to a valid timestamp", s)
		}
		return time.UnixMilli(int64(math.Round(f * 1000))).UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("cannot parse %q to a valid timestamp", s)
}

func parseDuration(s string) (time.Duration, error) {
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		ns := f * float64(time.Second)
		if math.IsNaN(ns) || math.Abs(ns) >= math.MaxInt64 {
			return 0, fmt.Errorf("cannot parse %q to a valid duration", s)
		}
		return time.Duration(ns), nil
	}
	if d, err := model.ParseDuration(s); err == nil {
		return time.Duration(d), nil
	}
	return 0, fmt.Errorf("cannot parse %q to a valid duration", s)
}
