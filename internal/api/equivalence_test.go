package api

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prydin/ops-query/internal/fakeops"
	"github.com/prydin/ops-query/internal/ops"
	"github.com/prydin/ops-query/internal/storage"
)

func serveStorage(t testing.TB, s *storage.Queryable) string {
	p := parser.NewParser(parser.Options{})
	a := &API{
		Parser: p,
		Engine: promql.NewEngine(promql.EngineOpts{MaxSamples: 5e7, Timeout: time.Minute, LookbackDelta: lookback, Parser: p,
			EnableAtModifier: true, EnableNegativeOffset: true}),
		Storage: s,
		Log:     slog.New(slog.DiscardHandler),
		Now:     time.Now,
	}
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	return srv.URL
}

// rollupQueries says for each query whether Ops can work it out. Each is run
// from start to end in the given step, or at the end only without a step.
var rollupQueries = []struct {
	query  string // $s is a selector
	step   time.Duration
	shift  time.Duration // moves the evaluation times off the full hour
	rollup bool
}{
	{`avg_over_time($s[1h])`, time.Hour, 0, true},
	{`min_over_time($s[1h])`, time.Hour, 0, true},
	{`max_over_time($s[1h])`, time.Hour, 0, true},
	{`sum_over_time($s[1h])`, time.Hour, 0, true},
	{`count_over_time($s[1h])`, time.Hour, 0, true},
	{`avg by (resource_kind) (avg_over_time($s[30m]))`, 30 * time.Minute, 7 * time.Minute, true},
	{`avg_over_time($s[1h] offset 90m)`, time.Hour, 0, true},
	{`avg_over_time($s[1h] @ end())`, 10 * time.Minute, 0, true},
	{`avg_over_time($s[3h])`, 0, 0, true},
	{`count_over_time($s[3h])`, 0, 13 * time.Minute, true},
	{`max_over_time($s[1h]) - min_over_time($s[1h])`, time.Hour, 0, true},
	// Windows made up of several buckets, or with gaps between them:
	{`max_over_time($s[2h])`, 30 * time.Minute, 0, true},
	{`sum_over_time($s[45m])`, 30 * time.Minute, 0, true},
	{`count_over_time($s[2h])`, time.Hour, 0, true},
	{`avg_over_time($s[30m])`, 2 * time.Hour, 0, true},
	// Not the same result, so from raw samples:
	{`avg_over_time($s[2h])`, time.Hour, 0, false},
	{`avg_over_time($s[1h])`, time.Hour, 30 * time.Second, false},
	{`avg_over_time($s[1h])`, 7 * time.Minute, 0, false},
	{`avg_over_time($s[5m])`, 5 * time.Minute, 0, false},
	{`max_over_time(avg_over_time($s[1h])[4h:1h])`, time.Hour, 0, false},
	{`avg_over_time($s[4h:30m])`, time.Hour, 0, false},
	{`stddev_over_time($s[1h])`, time.Hour, 0, false},
	{`rate($s[1h])`, time.Hour, 0, false},
	{`quantile_over_time(0.9, $s[1h])`, time.Hour, 0, false},
	{`$s`, time.Hour, 0, false},
}

// checkRollups compares each query with and without rollups. rolled returns how
// many roll-ups Ops was asked for so far.
func checkRollups(t *testing.T, client *ops.Client, selector string, end time.Time, rolled func() int64) {
	t.Helper()
	raw := serveStorage(t, &storage.Queryable{Client: client, MaxResources: 5000})
	fast := serveStorage(t, &storage.Queryable{Client: client, MaxResources: 5000, Rollups: true})
	for _, c := range rollupQueries {
		q := strings.ReplaceAll(c.query, "$s", selector)
		at := end.Add(c.shift - time.Hour)
		path, form := "/api/v1/query", url.Values{"query": {q}, "time": {seconds(at.UnixMilli())}}
		if c.step > 0 {
			path = "/api/v1/query_range"
			form = url.Values{"query": {q}, "start": {seconds(at.Add(-24 * time.Hour).UnixMilli())}, "end": {seconds(at.UnixMilli())}, "step": {fmt.Sprint(c.step.Seconds())}}
		}
		before := rolled()
		code, want := ask(t, raw, path, form)
		if code != 200 || rolled() != before {
			t.Fatalf("%s: HTTP %d %s, roll-ups used without the flag: %v", q, code, want.Error, rolled() != before)
		}
		_, got := ask(t, fast, path, form)
		if used := rolled() > before; used != c.rollup {
			t.Errorf("%s step %s: roll-up used: %v, want %v", c.query, c.step, used, c.rollup)
		}
		points, worst := 0, 0.0
		if len(got.Data.Result) != len(want.Data.Result) || len(want.Data.Result) == 0 {
			t.Errorf("%s: %d series, want %d", c.query, len(got.Data.Result), len(want.Data.Result))
			continue
		}
		for i, w := range want.Data.Result {
			g := got.Data.Result[i]
			if fmt.Sprint(g.Metric) != fmt.Sprint(w.Metric) {
				t.Fatalf("%s: got %v, want %v", c.query, g.Metric, w.Metric)
			}
			if w.Value != nil {
				w.Values, g.Values = [][]any{w.Value}, [][]any{g.Value}
			}
			if len(g.Values) != len(w.Values) {
				t.Errorf("%s: %d points, want %d", c.query, len(g.Values), len(w.Values))
				continue
			}
			for j := range w.Values {
				a, b := number(t, g.Values[j][1]), number(t, w.Values[j][1])
				if g.Values[j][0] != w.Values[j][0] {
					t.Errorf("%s: point at %v, want %v", c.query, g.Values[j][0], w.Values[j][0])
				}
				worst = max(worst, math.Abs(a-b)/max(1, math.Abs(b)))
				points++
			}
		}
		if worst > 1e-9 || math.IsNaN(worst) {
			t.Errorf("%s step %s: off by up to %g", c.query, c.step, worst)
		}
		t.Logf("%-55s %5d points, off by at most %.1g", c.query, points, worst)
	}
}

func TestRollupsGiveTheSameResult(t *testing.T) {
	f := fakeops.New(fakeops.Config{VMs: 40, Hosts: 4, Clusters: 3})
	o := httptest.NewServer(f)
	t.Cleanup(o.Close)
	client := ops.NewClient(ops.Config{Host: o.URL, Login: ops.StaticToken("t"), BatchSize: 7})
	checkRollups(t, client, `{"cpu|usage_average", resource_kind="VirtualMachine"}`, time.Now().Truncate(time.Hour), f.Rollups.Load)
}

// TestLiveRollups does the same in the lab.
func TestLiveRollups(t *testing.T) {
	if os.Getenv("OPSQL_LAB") == "" {
		t.Skip("OPSQL_LAB is not set")
	}
	client, rolled := labClient(t)
	end := time.Now().Truncate(time.Hour)
	for _, s := range []string{`{"cpu|usage_average", resource_kind="VirtualMachine"}`,
		`{"virtualDisk|numberReadAveraged_average", resource_kind="VirtualMachine", name=~"vc.*"}`, `{"mem|usage_average", resource_kind="HostSystem"}`} {
		checkRollups(t, client, s, end, rolled.Load)
	}
}

// labClient reads from the lab with the saved session, through a proxy that
// counts the roll-ups.
func labClient(t *testing.T) (*ops.Client, *atomic.Int64) {
	s, err := ops.LoadSession()
	if err != nil {
		t.Fatal(err)
	}
	rolled := new(atomic.Int64)
	lab := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: s.Insecure}, MaxIdleConnsPerHost: 8}}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte("rollUpType")) {
			rolled.Add(1)
		}
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, "https://"+s.Host+r.URL.RequestURI(), bytes.NewReader(body))
		req.Header = r.Header.Clone()
		req.Header.Del("Accept-Encoding")
		resp, err := lab.Do(req)
		if err != nil {
			http.Error(w, "the lab does not answer", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	}))
	t.Cleanup(proxy.Close)
	return ops.NewClient(ops.Config{Host: proxy.URL, Login: ops.TokenSource(ops.SessionToken)}), rolled
}

// TestLatestGivesTheSameResult compares instant queries for now.
func TestLatestGivesTheSameResult(t *testing.T) {
	f := fakeops.New(fakeops.Config{VMs: 60, Hosts: 4, Clusters: 3})
	o := httptest.NewServer(f)
	t.Cleanup(o.Close)
	checkLatest(t, ops.NewClient(ops.Config{Host: o.URL, Login: ops.StaticToken("t")}))
}

func TestLiveLatest(t *testing.T) {
	if os.Getenv("OPSQL_LAB") == "" {
		t.Skip("OPSQL_LAB is not set")
	}
	c, _ := labClient(t)
	checkLatest(t, c)
}

func checkLatest(t *testing.T, client *ops.Client) {
	raw := serveStorage(t, &storage.Queryable{Client: client, MaxResources: 5000})
	fast := serveStorage(t, &storage.Queryable{Client: client, MaxResources: 5000, Latest: true})
	for _, q := range []string{
		`{"cpu|usage_average", resource_kind="VirtualMachine"}`,
		`{"virtualDisk|numberReadAveraged_average", resource_kind="VirtualMachine"}`,
		`count({"cpu|usage_average", resource_kind="VirtualMachine"})`,
		`{"mem|usage_average", resource_kind="HostSystem"} offset 1h`,
		`{"mem|usage_average", resource_kind="HostSystem"} @ ` + seconds(time.Now().Add(-time.Hour).UnixMilli()),
		`timestamp({"mem|usage_average", resource_kind="HostSystem"})`,
	} {
		for _, ago := range []time.Duration{0, 20 * time.Second, 50 * time.Second, 10 * time.Minute} {
			form := url.Values{"query": {q}, "time": {seconds(time.Now().Add(-ago).UnixMilli())}}
			_, want := ask(t, raw, "/api/v1/query", form)
			_, got := ask(t, fast, "/api/v1/query", form)
			if fmt.Sprint(got) != fmt.Sprint(want) || len(want.Data.Result) == 0 {
				t.Errorf("%s, %s ago: %d series, want %d", q, ago, len(got.Data.Result), len(want.Data.Result))
			}
		}
	}
}

func TestGuardrails(t *testing.T) {
	f := fakeops.New(fakeops.Config{VMs: 50, Hosts: 2, Clusters: 2})
	o := httptest.NewServer(f)
	t.Cleanup(o.Close)
	client := ops.NewClient(ops.Config{Host: o.URL, Login: ops.StaticToken("t")})
	strict := serveStorage(t, &storage.Queryable{Client: client, MaxResources: 40, MaxSamples: 100})
	broad := serveStorage(t, &storage.Queryable{Client: client, MaxResources: 5000, AllowBroad: true})
	hour := url.Values{"start": {seconds(time.Now().Add(-6 * time.Hour).UnixMilli())}, "end": {seconds(time.Now().UnixMilli())}, "step": {"300"}}
	for _, c := range []struct{ srv, query, err string }{
		{strict, `{"cpu|usage_average"}`, "would search every resource"},
		{strict, `{"cpu|usage_average", state="deleted", health="GREEN"}`, "would search every resource"},
		{strict, `{"cpu|usage_average", resource_kind!="HostSystem"}`, "would search every resource"},
		{strict, `{"cpu|usage_average", name=~".*"}`, "would search every resource"},
		{strict, `{"cpu|usage_average", resource_kind="VirtualMachine"}`, "matches 50 resources in Ops, more than the limit of 40"},
		{strict, `{"cpu|usage_average", name=~"vm-0000[1-5]"}`, "more than 100 samples"},
		{strict, `{"cpu|usage_average", name="vm-00001"}`, ""},
		{strict, `{"cpu|usage_average", adapter_kind="VMWARE", resource_kind="HostSystem"}`, "more than 100 samples"},
		{broad, `{"cpu|usage_average"}`, ""},
	} {
		hour.Set("query", c.query)
		code, r := ask(t, c.srv, "/api/v1/query_range", hour)
		if c.err == "" && code == http.StatusOK && len(r.Data.Result) > 0 {
			continue
		}
		if c.err == "" || code != 422 || r.ErrorType != "execution" || !strings.Contains(r.Error, c.err) {
			t.Errorf("%s: HTTP %d %q", c.query, code, r.Error)
		}
	}
	code, r := ask(t, broad, "/api/v1/query", url.Values{"query": {`{"cpu|usage_average"}`}, "timeout": {"0.000001"}})
	if code != 503 || r.ErrorType != "timeout" || !strings.Contains(r.Error, "took too long") {
		t.Errorf("timeout: HTTP %d %+v", code, r)
	}
}

// TestCachesAreKeptApart logs in as another account and expects new calls.
func TestCachesAreKeptApart(t *testing.T) {
	f := fakeops.New(fakeops.Config{VMs: 5, Hosts: 1, Clusters: 1})
	var paths atomic.Int64
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/stats/") {
			paths.Add(1)
		}
		f.ServeHTTP(w, r)
	}))
	t.Cleanup(o.Close)
	var token atomic.Value
	token.Store("one")
	client := ops.NewClient(ops.Config{Host: o.URL, Login: ops.TokenSource(func() (string, error) { return token.Load().(string), nil })})
	srv := serveStorage(t, &storage.Queryable{Client: client, MaxResources: 100})
	run := func() int64 {
		before := paths.Load()
		instant(t, srv, `sum by ("summary|parentCluster") ({__name__=~"cpu.*", resource_kind="VirtualMachine"})`, "summary|parentCluster")
		return paths.Load() - before
	}
	first, again := run(), run()
	token.Store("two")
	other := run()
	if first != 3 || again != 0 || other != 3 {
		t.Errorf("calls %d, then %d, then %d with another login", first, again, other)
	}
}
