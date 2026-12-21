package api

import (
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// lastSample is the time of the newest sample in the VM fixtures.
func lastSample(t *testing.T) int64 {
	s := direct(t, "cpu|usage_average")["vc-01"][0].List.Stat[0].Timestamps
	return s[len(s)-1]
}

// instant runs a query at the newest sample and returns value by the given label.
func instant(t *testing.T, base, query, by string) (map[string]float64, reply) {
	t.Helper()
	code, r := ask(t, base, "/api/v1/query", vals("query", query, "time", seconds(lastSample(t))))
	if code != 200 {
		t.Fatalf("%s: HTTP %d %s", query, code, r.Error)
	}
	out := map[string]float64{}
	for _, s := range r.Data.Result {
		out[s.Metric[by]] += number(t, s.Value[1])
	}
	return out, r
}

const vmCPU = `{"cpu|usage_average", resource_kind="VirtualMachine"}`

func TestSumByProperty(t *testing.T) {
	srv, f := newTestAPI(t)
	want := 0.0
	for name, vs := range direct(t, "cpu|usage_average") {
		if name == "grafana-01" {
			continue // deleted
		}
		for _, v := range vs {
			d := v.List.Stat[0].Data
			want += d[len(d)-1]
		}
	}
	got, _ := instant(t, srv.URL, `sum by ("summary|parentCluster") (`+vmCPU+`)`, "summary|parentCluster")
	if len(got) != 1 || math.Abs(got["vcf-lab-cl-01"]-want) > 1e-9 {
		t.Errorf("got %v, want %v", got, want)
	}
	if n := f.calls["resources/properties/latest/query"]; n != 1 {
		t.Errorf("%d property calls, want 1", n)
	}
	// Without a mention, properties are neither fetched nor shown.
	_, r := instant(t, srv.URL, vmCPU, "name")
	if n := f.calls["resources/properties/latest/query"]; n != 1 || len(r.Data.Result[0].Metric) != 6 {
		t.Errorf("%d property calls, labels %v", n, r.Data.Result[0].Metric)
	}
}

func TestPropertyLabelsInExpressions(t *testing.T) {
	srv, _ := newTestAPI(t)
	for _, c := range []struct{ query, by, want string }{
		{`count by ("config|hardware|numCpu") (` + vmCPU + `)`, "config|hardware|numCpu", "2 4"},
		{`count by (os) (label_replace(` + vmCPU + `, "os", "$1", "summary|guest|fullName", "(\\w+).*"))`, "os", "Microsoft Ubuntu VMware"},
		{`count by (health) (` + vmCPU + `)`, "health", "GREEN RED"},
		{`count by (x) (label_join(` + vmCPU + `, "x", "/", "summary|parentCluster", "config|hardware|numCpu"))`, "x", "vcf-lab-cl-01/2 vcf-lab-cl-01/4"},
	} {
		got, _ := instant(t, srv.URL, c.query, c.by)
		var keys []string
		for k := range got {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		if strings.Join(keys, " ") != c.want {
			t.Errorf("%s: got %q, want %q", c.query, keys, c.want)
		}
	}
}

func TestMatchersOnVMs(t *testing.T) {
	srv, _ := newTestAPI(t)
	const m = `count({"System Attributes|health", resource_kind="VirtualMachine", `
	// Started in the fixtures: vc-01, mc-01, desktop-01, runtime-01-xqwbc (on),
	// backup-01 and two t-ubuntu-24 (off).
	for matcher, want := range map[string]float64{
		`"summary|runtime|powerState"="Powered On"`:                  4,
		`"summary|runtime|powerState"="powered on"`:                  0,
		`"summary|runtime|powerState"!="Powered On"`:                 3,
		`"summary|runtime|powerState"!="powered on"`:                 7,
		`"summary|runtime|powerState"=~"Powered (On|Off)"`:           7,
		`"summary|runtime|powerState"!~".*On"`:                       3,
		`"config|policy_name"=""`:                                    2,
		`"config|policy_name"!=""`:                                   5,
		`"config|policy_name"!="x"`:                                  7,
		`"summary|folder"=""`:                                        3,
		`"summary|folder"!=""`:                                       4,
		`"config|hardware|numCpu"="2"`:                               5,
		`"config|hardware|numCpu"=~"2|4"`:                            7,
		`"config|hardware|numCpu"!~"2"`:                              2,
		`health="RED"`:                                               2,
		`health!="RED"`:                                              5,
		`health=~"GREEN|YELLOW"`:                                     5,
		`health="red"`:                                               0,
		`state="unknown"`:                                            0,
		`state!="deleted"`:                                           7,
		`state="deleted"`:                                            0, // no recent samples, see TestSeriesAndMetadata
		`state=~".+"`:                                                7,
		`name="t-ubuntu-24"`:                                         2,
		`name!~"t-.*|vc-01"`:                                         4,
		`resource_kind!="HostSystem"`:                                7,
		`"summary|parentCluster"=~"vcf.*", name=~"vc.*|desk.*"`:      2,
		`"summary|guest|fullName"=~".*(?i:windows).*"`:               1,
		`"summary|runtime|powerState"=~".*Off", "summary|folder"=""`: 2,
	} {
		got, _ := instant(t, srv.URL, m+matcher+`})`, "")
		if got[""] != want {
			t.Errorf("%s: got %v, want %v", matcher, got[""], want)
		}
	}
}

func TestDeletedWithPropertiesWarns(t *testing.T) {
	srv, _ := newTestAPI(t)
	got, r := instant(t, srv.URL, `count by ("summary|parentCluster") ({"cpu|usage_average", resource_kind="VirtualMachine", state="deleted"})`, "summary|parentCluster")
	if len(r.Warnings) != 1 || len(got) > 1 {
		t.Errorf("got %v, warnings %v", got, r.Warnings)
	}
}

func TestInstances(t *testing.T) {
	srv, _ := newTestAPI(t)
	const disk = `"virtualDisk|numberReadAveraged_average", name="vc-01"`
	got, r := instant(t, srv.URL, `{`+disk+`}`, "instance")
	if len(got) != 16 || len(r.Warnings) != 1 {
		t.Errorf("%d instances %v, warnings %v", len(got), got, r.Warnings)
	}
	d := direct(t, "virtualDisk:scsi0:0|numberReadAveraged_average")["vc-01"][0].List.Stat[0].Data
	got, r = instant(t, srv.URL, `{`+disk+`, instance="scsi0:0"}`, "instance")
	if len(got) != 1 || got["scsi0:0"] != d[len(d)-1] || len(r.Warnings) != 0 {
		t.Errorf("got %v, want %v, warnings %v", got, d[len(d)-1], r.Warnings)
	}
	if m := r.Data.Result[0].Metric["__name__"]; m != "virtualDisk|numberReadAveraged_average" {
		t.Errorf("name %q", m)
	}
	// A rate drops the name. The instance must keep the series apart.
	if _, r = instant(t, srv.URL, `count(avg_over_time({`+disk+`, instance!~"Aggregate.*"}[10m]))`, ""); number(t, r.Data.Result[0].Value[1]) != 15 {
		t.Errorf("%+v", r.Data.Result)
	}
	// The full key still works, as in Phase 1.
	if got, _ = instant(t, srv.URL, `{"virtualDisk:scsi0:0|numberReadAveraged_average", name="vc-01"}`, "__name__"); len(got) != 1 {
		t.Errorf("full key: %v", got)
	}
	got, _ = instant(t, srv.URL, `{"diskspace|snapshot|used", name="vc-01"}`, "instance")
	if _, ok := got["98|snapshot:snapshot-1"]; !ok || len(got) != 2 {
		t.Errorf("two levels: %v", got)
	}
	if got, _ = instant(t, srv.URL, `{"diskspace|snapshot|used", name="vc-01", instance=""}`, "instance"); len(got) != 1 {
		t.Errorf("total only: %v", got)
	}
}

func TestMetricNamePatterns(t *testing.T) {
	srv, _ := newTestAPI(t)
	for q, want := range map[string]string{
		`{__name__=~"(cpu|mem)\\|usage.*", name="vc-01"}`:                      "cpu|usage_average mem|usage_average",
		`{__name__=~"RingBuffer.*", name="vc-01"}`:                             "RingBuffer|eth0|pktsRxOk", // collected but not defined
		`{__name__=~".*usage_average", __name__!~"net.*|mem.*", name="vc-01"}`: "cpu|usage_average",
		`{__name__=~"nothing.*", name="vc-01"}`:                                "",
	} {
		got, _ := instant(t, srv.URL, q, "__name__")
		var keys []string
		for k := range got {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		if strings.Join(keys, " ") != want {
			t.Errorf("%s: got %q, want %q", q, keys, want)
		}
	}
}

// list calls a discovery endpoint with GET, as Grafana does.
func list(t *testing.T, base, path string, q url.Values) ([]string, reply) {
	t.Helper()
	resp, err := http.Get(base + path + "?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var r struct {
		Data     json.RawMessage
		Error    string
		Warnings []string
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		t.Fatal(err)
	}
	var data []string
	if resp.StatusCode != 200 {
		t.Fatalf("%s: HTTP %d %s", path, resp.StatusCode, r.Error)
	}
	if err := json.Unmarshal(r.Data, &data); err != nil || data == nil {
		t.Fatalf("%s: %s", path, r.Data)
	}
	return data, reply{Warnings: r.Warnings}
}

func TestLabelValues(t *testing.T) {
	srv, f := newTestAPI(t)
	const vm = `{resource_kind="VirtualMachine"}`
	for _, c := range []struct{ label, match, want string }{
		{"__name__", vm, "RingBuffer|eth0|pktsRxOk;System Attributes|health;cpu|usage_average;diskspace|snapshot|used;mem|usage_average;net|usage_average;virtualDisk|numberReadAveraged_average;virtualDisk|usage"},
		{"__name__", `{name="t-ubuntu-24"}`, "System Attributes|health;diskspace|snapshot|used;net|usage_average"},
		{"__name__", `{__name__=~".*cpu.*", name="vc-01"}`, "cpu|usage_average"},
		{"resource_kind", "", "HostSystem;VirtualMachine"},
		{"resource_kind", `{"cpu|usage_average"}`, "VirtualMachine"}, // the fixtures have no latest stats of hosts
		{"adapter_kind", vm, "VMWARE"},
		{"name", `{"cpu|usage_average", name=~"vc.*|t-.*"}`, "vc-01"},
		{"health", vm, "GREEN;RED"},
		{"state", vm, "deleted;started"},
		{"instance", `{"diskspace|snapshot|used", name="vc-01"}`, "98|snapshot:snapshot-1"},
		{"summary|parentCluster", vm, "vcf-lab-cl-01"},
		{"config|hardware|numCpu", vm, "2;4"},
		{"U__config_7c_hardware_7c_numCpu", vm, "2;4"},
		{"no|such", vm, ""},
	} {
		q := url.Values{}
		if c.match != "" {
			q.Set("match[]", c.match)
		}
		got, _ := list(t, srv.URL, "/api/v1/label/"+url.PathEscape(c.label)+"/values", q)
		if strings.Join(got, ";") != c.want {
			t.Errorf("%s of %s:\ngot  %s\nwant %s", c.label, c.match, strings.Join(got, ";"), c.want)
		}
	}
	before := f.calls["resources/stats/latest/query"]
	list(t, srv.URL, "/api/v1/label/__name__/values", vals("match[]", vm))
	if f.calls["resources/stats/latest/query"] != before {
		t.Error("metric names were not cached")
	}
	if got, r := list(t, srv.URL, "/api/v1/label/__name__/values", vals("match[]", vm, "limit", "2")); len(got) != 2 || len(r.Warnings) != 1 {
		t.Errorf("limit: %v %v", got, r.Warnings)
	}
	if got, _ := list(t, srv.URL, "/api/v1/label/name/values", vals("match[]", `{name="vc-01"}`, "match[]", `{name="mc-01"}`)); len(got) != 2 {
		t.Errorf("two selectors: %v", got)
	}
}

func TestLabelNames(t *testing.T) {
	srv, _ := newTestAPI(t)
	got, _ := list(t, srv.URL, "/api/v1/labels", vals("match[]", `{"cpu|usage_average", resource_kind="VirtualMachine"}`))
	for _, want := range []string{"__name__", "name", "resource_kind", "instance", "health", "state", "summary|parentCluster", "config|hardware|numCpu"} {
		if !slices.Contains(got, want) {
			t.Errorf("no %s in %v", want, got)
		}
	}
	if slices.ContainsFunc(got, func(s string) bool { return strings.Contains(s, ":") }) {
		t.Errorf("instanced property in %v", got)
	}
}

func TestSeriesAndMetadata(t *testing.T) {
	srv, _ := newTestAPI(t)
	get := func(path string, q url.Values, out any) int {
		resp, err := http.Get(srv.URL + path + "?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode
	}
	var series struct{ Data []map[string]string }
	get("/api/v1/series", vals("match[]", `{"virtualDisk|numberReadAveraged_average", name="vc-01"}`), &series)
	if len(series.Data) != 16 || series.Data[0]["name"] != "vc-01" || series.Data[0]["instance"] == "" {
		t.Errorf("%d series: %v", len(series.Data), series.Data)
	}
	get("/api/v1/series", vals("match[]", `{name="vc-01"}`), &series)
	if len(series.Data) != 24 {
		t.Errorf("%d series of vc-01, want 24", len(series.Data))
	}
	series.Data = nil
	get("/api/v1/series", vals("match[]", `{"cpu|usage_average", state="deleted", health="GREY"}`), &series)
	if len(series.Data) != 1 || series.Data[0]["name"] != "grafana-01" || series.Data[0]["state"] != "deleted" {
		t.Errorf("deleted: %v", series.Data)
	}
	series.Data = nil
	get("/api/v1/series", vals("match[]", `{"cpu|usage_average", name="vc-01"}`, "start", "9000000000"), &series)
	if series.Data == nil || len(series.Data) != 0 {
		t.Errorf("series newer than any sample: %v", series.Data)
	}
	var fail reply
	if code := get("/api/v1/series", nil, &fail); code != 400 {
		t.Errorf("no match[]: HTTP %d", code)
	}
	var meta struct {
		Data map[string][]struct{ Type, Help, Unit string }
	}
	get("/api/v1/metadata", nil, &meta)
	if m := meta.Data["cpu|usage_average"]; len(m) != 1 || m[0].Type != "gauge" || m[0].Help == "" || m[0].Unit != "%" {
		t.Errorf("metadata %+v", m)
	}
	if _, ok := meta.Data["summary|desktop_status"]; ok {
		t.Error("a text stat is listed as a metric")
	}
	meta.Data = nil
	get("/api/v1/metadata", vals("metric", "mem|usage_average"), &meta)
	if len(meta.Data) != 1 {
		t.Errorf("one metric: %v", meta.Data)
	}
}
