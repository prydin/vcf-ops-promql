package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
)

type dict = map[string]any

func fixture(t testing.TB, name string, out any) {
	t.Helper()
	b, err := os.ReadFile("../../testdata/fixtures/" + name + ".response.json")
	if err != nil {
		t.Fatal(err)
	}
	b = []byte(strings.TrimPrefix(string(b), "\ufeff"))
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatal(err)
	}
}

// fakeOps replays fixtures of hosts and VMs. It honours kind, state and health,
// and hides resources that are not started from property and health conditions,
// as Ops does. It does not evaluate names and property conditions, so that the
// local check has work to do.
type fakeOps struct {
	t         testing.TB
	resources []any
	values    map[string][]any // "values" lists by kind of data

	mu    sync.Mutex
	calls map[string]int
	last  string // latest resource query
}

func newFakeOps(t testing.TB) *fakeOps {
	f := &fakeOps{t: t, values: map[string][]any{}, calls: map[string]int{}}
	for kind, files := range map[string][]string{
		"query":      {"hosts_query", "vms_query"},
		"raw":        {"hosts_stats_raw", "vms_stats_raw"},
		"latest":     {"vms_stats_latest"},
		"properties": {"hosts_properties", "vms_properties"},
		"keys":       {"vms_property_keys"},
	} {
		for _, name := range files {
			var d dict
			fixture(t, name, &d)
			for field, list := range d {
				if l, ok := list.([]any); ok && field != "links" {
					f.values[kind] = append(f.values[kind], l...)
				}
			}
		}
	}
	f.resources = f.values["query"]
	return f
}

func has(list any, v any) bool {
	l, ok := list.([]any)
	return !ok || slices.ContainsFunc(l, func(x any) bool { return strings.EqualFold(x.(string), v.(string)) })
}

func baseKey(k string) string {
	s := strings.Split(k, "|")
	for i := range s {
		s[i], _, _ = strings.Cut(s[i], ":")
	}
	return strings.Join(s, "|")
}

// pick returns the entries for the ids, with only the given keys if there are
// any. A stat key without instance also selects its instances.
func pick(list []any, ids, keys any, outer, inner string, instances bool) []any {
	out := []any{}
	for _, v := range list {
		v := v.(dict)
		if !has(ids, v["resourceId"]) {
			continue
		}
		var kept []any
		for _, s := range v[outer].(dict)[inner].([]any) {
			key := s.(dict)["statKey"]
			if d, ok := key.(dict); ok {
				key = d["key"]
			}
			if has(keys, key) || instances && has(keys, baseKey(key.(string))) {
				kept = append(kept, s)
			}
		}
		if len(kept) > 0 {
			out = append(out, dict{"resourceId": v["resourceId"], outer: dict{inner: kept}})
		}
	}
	return out
}

func (f *fakeOps) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/suite-api/api/")
	body, _ := io.ReadAll(r.Body)
	var in dict
	if len(body) > 0 {
		if err := json.Unmarshal(body, &in); err != nil {
			f.t.Error(err)
		}
	}
	f.mu.Lock()
	f.calls[path]++
	if path == "resources/query" {
		f.last = string(body)
	}
	f.mu.Unlock()
	reply := func(v any) { json.NewEncoder(w).Encode(v) }
	switch path {
	case "resources/query":
		out, anyState := []any{}, false
		for _, x := range f.resources {
			x := x.(dict)
			state := x["resourceStatusStates"].([]any)[0].(dict)["resourceState"]
			if s, _ := in["resourceState"].([]any); slices.Contains(s, "NONE") {
				f.t.Error("NONE finds nothing in Ops")
			} else if len(s) == 1 && s[0] == "UNKNOWN" {
				anyState = true // as Ops does
			}
			if in["resourceState"] == nil {
				f.t.Error("a resource query without a state")
			}
			hidden := state != "STARTED" && (in["resourceHealth"] != nil || in["propertyConditions"] != nil)
			if !hidden && (anyState || has(in["resourceState"], state)) && has(in["resourceHealth"], x["resourceHealth"]) &&
				has(in["resourceKind"], x["resourceKey"].(dict)["resourceKindKey"]) {
				out = append(out, x)
			}
		}
		reply(dict{"pageInfo": dict{"totalCount": len(out), "pageSize": 1000}, "resourceList": out})
	case "resources/properties/latest/query":
		reply(dict{"values": pick(f.values["properties"], in["resourceIds"], in["propertyKeys"], "property-contents", "property-content", false)})
	case "resources/stats/query":
		reply(dict{"values": pick(f.values["raw"], in["resourceId"], in["statKey"], "stat-list", "stat", true)})
	case "resources/stats/latest/query":
		reply(dict{"values": pick(f.values["latest"], in["resourceId"], in["statKey"], "stat-list", "stat", true)})
	case "resources/properties":
		out := []any{}
		for _, v := range f.values["keys"] {
			if slices.Contains(r.URL.Query()["resourceId"], v.(dict)["resourceId"].(string)) {
				out = append(out, v)
			}
		}
		reply(dict{"resourcePropertiesList": out})
	case "adapterkinds/VMWARE/resourcekinds/VirtualMachine/statkeys", "adapterkinds/VMWARE/resourcekinds/HostSystem/statkeys":
		name := "vm_statkeys"
		if strings.Contains(path, "HostSystem") {
			name = "host_statkeys"
		}
		var d dict
		fixture(f.t, name, &d)
		reply(d)
	default:
		f.t.Errorf("unexpected call %s", path)
		w.WriteHeader(http.StatusNotFound)
	}
}

// direct returns the raw samples of a stat for each VM name, worked out from
// the fixtures without any code under test. Keys must match in full.
func direct(t testing.TB, key string) map[string][]statValue {
	var q struct {
		Resources []struct {
			ID  string `json:"identifier"`
			Key struct {
				Name string `json:"name"`
			} `json:"resourceKey"`
		} `json:"resourceList"`
	}
	fixture(t, "vms_query", &q)
	var d struct {
		Values []struct {
			ID   string `json:"resourceId"`
			List struct {
				Stat []struct {
					Key struct {
						Key string `json:"key"`
					} `json:"statKey"`
					Timestamps []int64   `json:"timestamps"`
					Data       []float64 `json:"data"`
				} `json:"stat"`
			} `json:"stat-list"`
		} `json:"values"`
	}
	fixture(t, "vms_stats_raw", &d)
	out := map[string][]statValue{}
	for _, r := range q.Resources {
		for _, v := range d.Values {
			if v.ID != r.ID {
				continue
			}
			for _, s := range v.List.Stat {
				if s.Key.Key == key {
					sv := statValue{ID: v.ID}
					sv.List.Stat = append(sv.List.Stat, struct {
						Timestamps []int64   `json:"timestamps"`
						Data       []float64 `json:"data"`
					}{s.Timestamps, s.Data})
					out[r.Key.Name] = append(out[r.Key.Name], sv)
				}
			}
		}
	}
	return out
}

func vals(kv ...string) url.Values {
	v := url.Values{}
	for i := 0; i < len(kv); i += 2 {
		v.Add(kv[i], kv[i+1])
	}
	return v
}
