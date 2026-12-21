package api

import (
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prydin/ops-query/internal/ops"
	"github.com/prydin/ops-query/internal/storage"
)

const lookback = 10 * time.Minute

func fixture(t *testing.T, name string, out any) {
	t.Helper()
	b, err := os.ReadFile("../../testdata/fixtures/" + name + ".response.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatal(err)
	}
}

type statValue struct {
	ID   string `json:"resourceId"`
	List struct {
		Stat []struct {
			Timestamps []int64   `json:"timestamps"`
			Data       []float64 `json:"data"`
		} `json:"stat"`
	} `json:"stat-list"`
}

// fakeOps replays the host fixtures. Resource queries return every host, so
// that the local check has work to do. Other calls honour the ids asked for.
type fakeOps struct {
	t         *testing.T
	resources []byte
	bodies    map[string]string // last request body by path
}

func (f *fakeOps) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		f.t.Error(err)
	}
	b, _ := json.Marshal(in)
	path := strings.TrimPrefix(r.URL.Path, "/suite-api/api/resources/")
	f.bodies[path] = string(b)
	reply := func(name, idField string) {
		var all struct {
			Values []map[string]any `json:"values"`
		}
		fixture(f.t, name, &all)
		ids := in[idField].([]any)
		all.Values = slices.DeleteFunc(all.Values, func(v map[string]any) bool { return !slices.Contains(ids, v["resourceId"]) })
		json.NewEncoder(w).Encode(all)
	}
	switch path {
	case "query":
		w.Write(f.resources)
	case "properties/latest/query":
		reply("hosts_properties", "resourceIds")
	case "stats/query":
		reply("hosts_stats_raw", "resourceId")
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newTestAPI(t *testing.T) (*httptest.Server, *fakeOps) {
	var raw json.RawMessage
	fixture(t, "hosts_query", &raw)
	f := &fakeOps{t: t, resources: raw, bodies: map[string]string{}}
	o := httptest.NewServer(f)
	t.Cleanup(o.Close)
	a := &API{
		Engine: promql.NewEngine(promql.EngineOpts{MaxSamples: 1e6, Timeout: time.Minute, LookbackDelta: lookback, Parser: parser.NewParser(parser.Options{})}),
		Storage: &storage.Queryable{
			Client: ops.NewClient(ops.Config{Host: o.URL, Token: ops.StaticToken("t")}), MaxResources: 100},
		Log: slog.New(slog.DiscardHandler),
		Now: time.Now,
	}
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	return srv, f
}

type reply struct {
	Status, ErrorType, Error string
	Warnings                 []string
	Data                     struct {
		ResultType string
		Result     []struct {
			Metric map[string]string
			Value  []any
			Values [][]any
		}
	}
}

func ask(t *testing.T, base, path string, form url.Values) (int, reply) {
	t.Helper()
	resp, err := http.PostForm(base+path, form)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var r reply
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, r
}

func number(t *testing.T, v any) float64 {
	t.Helper()
	f, err := strconv.ParseFloat(v.(string), 64)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// checkAverage compares a range result with an average worked out from the raw
// samples: at each step, the newest sample per resource within the lookback.
func checkAverage(t *testing.T, points [][]any, stats []statValue) {
	t.Helper()
	if len(points) == 0 {
		t.Fatal("no points")
	}
	for _, p := range points {
		at := int64(math.Round(p[0].(float64) * 1000))
		sum, n := 0.0, 0
		for _, v := range stats {
			for _, s := range v.List.Stat {
				newest, val := int64(-1), 0.0
				for i, ts := range s.Timestamps {
					if ts <= at && ts > at-lookback.Milliseconds() && ts > newest {
						newest, val = ts, s.Data[i]
					}
				}
				if newest >= 0 {
					sum, n = sum+val, n+1
				}
			}
		}
		if n == 0 {
			t.Errorf("point at %d but no sample explains it", at)
			continue
		}
		if got := number(t, p[1]); math.Abs(got-sum/float64(n)) > 1e-9 {
			t.Errorf("at %d: got %v, want %v from %d resources", at, got, sum/float64(n), n)
		}
	}
	t.Logf("%d points match", len(points))
}

func hostStats(t *testing.T) (stats []statValue, first, last int64) {
	var s struct {
		Values []statValue `json:"values"`
	}
	fixture(t, "hosts_stats_raw", &s)
	ts := s.Values[0].List.Stat[0].Timestamps
	return s.Values, ts[0], ts[len(ts)-1]
}

func seconds(ms int64) string { return strconv.FormatFloat(float64(ms)/1000, 'f', 3, 64) }

const exitQuery = `avg by (resource_kind) ({"cpu|usage_average", resource_kind="HostSystem"})`

func TestRangeQuery(t *testing.T) {
	srv, f := newTestAPI(t)
	stats, first, last := hostStats(t)
	code, r := ask(t, srv.URL, "/api/v1/query_range", url.Values{"query": {exitQuery}, "start": {seconds(first)}, "end": {seconds(last)}, "step": {"60"}})
	if code != 200 || r.Status != "success" || r.Data.ResultType != "matrix" || len(r.Data.Result) != 1 {
		t.Fatalf("HTTP %d %+v", code, r)
	}
	if m := r.Data.Result[0].Metric; len(m) != 1 || m["resource_kind"] != "HostSystem" {
		t.Errorf("labels %v", m)
	}
	checkAverage(t, r.Data.Result[0].Values, stats)
	if want := `{"resourceKind":["HostSystem"],"resourceState":["STARTED"]}`; f.bodies["query"] != want {
		t.Errorf("resource query %s, want %s", f.bodies["query"], want)
	}
}

func TestInstantQueryLabels(t *testing.T) {
	srv, _ := newTestAPI(t)
	_, _, last := hostStats(t)
	_, r := ask(t, srv.URL, "/api/v1/query", url.Values{"query": {`{"cpu|usage_average", name="esx-01.vcf.lab"}`}, "time": {seconds(last)}})
	if r.Data.ResultType != "vector" || len(r.Data.Result) != 1 {
		t.Fatalf("%+v", r)
	}
	m := r.Data.Result[0].Metric
	if m["resource_id"] == "" {
		t.Error("no resource_id")
	}
	delete(m, "resource_id")
	want := map[string]string{"__name__": "cpu|usage_average", "name": "esx-01.vcf.lab", "adapter_kind": "VMWARE", "resource_kind": "HostSystem", "state": "started"}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s=%q, want %q", k, m[k], v)
		}
	}
	if len(m) != len(want) {
		t.Errorf("labels %v", m)
	}
}

func TestMatchersAreCheckedLocally(t *testing.T) {
	srv, _ := newTestAPI(t)
	_, _, last := hostStats(t)
	for q, want := range map[string]string{
		`count({"cpu|usage_average", "summary|parentCluster"="vcf-lab-cl-01"})`: "4",
		`count({"cpu|usage_average", "summary|parentCluster"="VCF-LAB-CL-01"})`: "", // Ops ignores case, PromQL does not
		`count({"cpu|usage_average", "hardware|cpuInfo|numCpuCores"="8"})`:      "3",
		`count({"cpu|usage_average", "no|such"=""})`:                            "4",
		`count({"cpu|usage_average", resource_kind="hostsystem"})`:              "",
		`count({"cpu|usage_average", state="deleted"})`:                         "",
		`count({"cpu|usage_average", name!~"esx-0[12].*"})`:                     "2",
	} {
		code, r := ask(t, srv.URL, "/api/v1/query", url.Values{"query": {q}, "time": {seconds(last)}})
		if code != 200 {
			t.Errorf("%s: %+v", q, r)
			continue
		}
		got := ""
		if len(r.Data.Result) > 0 {
			got = r.Data.Result[0].Value[1].(string)
		}
		if got != want {
			t.Errorf("%s = %q, want %q", q, got, want)
		}
	}
}

func TestErrorsAndEmpty(t *testing.T) {
	srv, _ := newTestAPI(t)
	for _, c := range []struct {
		path string
		form url.Values
		code int
		kind string
	}{
		{"/api/v1/query", url.Values{"query": {"sum("}}, 400, "bad_data"},
		{"/api/v1/query", url.Values{"query": {`{"m", health="RED"}`}}, 422, "execution"},
		{"/api/v1/query", url.Values{"query": {"1"}, "time": {"x"}}, 400, "bad_data"},
		{"/api/v1/query_range", url.Values{"query": {"1"}, "start": {"0"}, "end": {"100000"}, "step": {"1"}}, 400, "bad_data"},
		{"/api/v1/query_range", url.Values{"query": {"1"}, "start": {"0"}, "end": {"10"}, "step": {"0"}}, 400, "bad_data"},
		{"/api/v1/series", nil, 404, "not_found"},
	} {
		if code, r := ask(t, srv.URL, c.path, c.form); code != c.code || r.ErrorType != c.kind || r.Error == "" {
			t.Errorf("%s %v: HTTP %d %+v", c.path, c.form, code, r)
		}
	}
	resp, err := http.Get(srv.URL + "/api/v1/query?time=1&query=" + url.QueryEscape(`{"cpu|usage_average"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var raw struct{ Data json.RawMessage }
	json.NewDecoder(resp.Body).Decode(&raw)
	if string(raw.Data) != `{"resultType":"vector","result":[]}` {
		t.Errorf("empty result: %s", raw.Data)
	}
	if _, r := ask(t, srv.URL, "/api/v1/query", url.Values{"query": {`{"cpu|usage_average", state=~".+", "summary|version"="x"}`}}); len(r.Warnings) != 1 {
		t.Errorf("warnings %v", r.Warnings)
	}
}
