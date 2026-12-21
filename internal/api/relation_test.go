package api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prydin/ops-query/internal/fakeops"
	"github.com/prydin/ops-query/internal/ops"
	"github.com/prydin/ops-query/internal/storage"
)

// newTreeAPI has 12 VMs on 4 hosts in 2 clusters: vm-00001 is on esx-00001,
// which is in cl-00001.
func newTreeAPI(t *testing.T) string {
	o := httptest.NewServer(fakeops.New(fakeops.Config{VMs: 12, Hosts: 4, Clusters: 2}))
	t.Cleanup(o.Close)
	return serveStorage(t, &storage.Queryable{MaxResources: 1000, Client: ops.NewClient(ops.Config{Host: o.URL, Login: ops.StaticToken("t")})})
}

func TestRelationsAndTags(t *testing.T) {
	srv := newTreeAPI(t)
	const all = "00000 00001 00002 00003 00004 00005 00006 00007 00008 00010 00011" // vm-00009 is off
	for match, want := range map[string]string{
		`__ancestor__="cl-00001", resource_kind="VirtualMachine"`:                               "00001 00003 00005 00007 00011",
		`__ancestor__="cl-00001"`:                                                               "00001 00003 00005 00007 00011 cl? esx-00001 esx-00003",
		`__parent__="esx-00002", resource_kind="VirtualMachine"`:                                "00002 00006 00010",
		`__parent__="cl-00001"`:                                                                 "esx-00001 esx-00003",
		`__parent__="cl-00001", resource_kind="VirtualMachine"`:                                 "",
		`__ancestor__=~"esx-0000[12]", resource_kind="VirtualMachine"`:                          "00001 00002 00005 00006 00010",
		`__ancestor__="CL-00001", resource_kind="VirtualMachine"`:                               "",
		`__child__="vm-00006"`:                                                                  "esx-00002",
		`__descendant__="vm-00006"`:                                                             "cl-00000 esx-00002",
		`__descendant__="vm-00006", resource_kind="ClusterComputeResource"`:                     "cl-00000",
		`__ancestor__="cl-00001", __parent__="esx-00003"`:                                       "00003 00007 00011",
		`__ancestor__="cl-00001", __parent__!="esx-00003", resource_kind="VirtualMachine"`:      "00001 00005",
		`__ancestor__!="cl-00001", resource_kind="VirtualMachine"`:                              "00000 00002 00004 00006 00008 00010",
		`__ancestor__!~"cl-0000[01]", resource_kind="VirtualMachine"`:                           "",
		`__ancestor__!="nothing", resource_kind="VirtualMachine"`:                               all,
		`__ancestor__="cl-00001", "summary|parentCluster"="cl-000"`:                             "",
		`__ancestor__="cl-00001", name=~"vm-0000[1-4]"`:                                         "00001 00003",
		`"tag:Env"="prod", resource_kind="VirtualMachine"`:                                      "00000 00003 00006",
		`"tag:Env"="PROD", resource_kind="VirtualMachine"`:                                      "",
		`"tag:env"="prod", resource_kind="VirtualMachine"`:                                      "",
		`"tag:Env"="dev", resource_kind="VirtualMachine"`:                                       "",
		`"tag:Env"="dev,test", resource_kind="VirtualMachine"`:                                  "00001 00004 00007 00010",
		`"tag:Env"=~"(.*,)?dev(,.*)?", "tag:Owner Team"="Blue", resource_kind="VirtualMachine"`: "00001 00004 00007 00010",
		`"tag:Env"!="prod", resource_kind="VirtualMachine"`:                                     "00001 00002 00004 00005 00007 00008 00010 00011",
		`"tag:Env"="", resource_kind="VirtualMachine"`:                                          "00002 00005 00008 00011",
		`"tag:Env"="prod", __ancestor__="cl-00001"`:                                             "00003",
	} {
		got, _ := instant(t, srv, `{"cpu|usage_average", `+match+`}`, "name")
		names := []string{}
		for n := range got {
			names = append(names, strings.TrimPrefix(n, "vm-"))
		}
		slices.Sort(names)
		if g := strings.Join(names, " "); g != strings.ReplaceAll(want, " cl?", "") {
			t.Errorf("%s:\ngot  %s\nwant %s", match, g, want)
		}
	}
	got, _ := instant(t, srv, `count by ("tag:Env") ({"cpu|usage_average", resource_kind="VirtualMachine"})`, "tag:Env")
	if len(got) != 3 || got["prod"] != 3 || got["dev,test"] != 4 || got[""] != 4 {
		t.Errorf("by tag: %v", got)
	}
	_, r := ask(t, srv, "/api/v1/query", url.Values{"query": {`{"cpu|usage_average", __ancestor__="cl-00001"}`}})
	for _, s := range r.Data.Result {
		for n := range s.Metric {
			if strings.HasPrefix(n, "__") && n != "__name__" || strings.HasPrefix(n, "tag:") {
				t.Errorf("unexpected label %s", n)
			}
		}
	}
	if _, r := instant(t, srv, `{"cpu|usage_average", __ancestor__="cl-1"}`, "name"); len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "no resource has a name") {
		t.Errorf("warnings %v", r.Warnings)
	}
	for q, want := range map[string]string{
		`sum by (__parent__) ({"cpu|usage_average", resource_kind="VirtualMachine"})`: "can only select resources",
		`{"cpu|usage_average", __ancestor__!="cl-00001"}`:                             "would search every resource",
	} {
		if code, r := ask(t, srv, "/api/v1/query", url.Values{"query": {q}}); code/100 != 4 || !strings.Contains(r.Error, want) {
			t.Errorf("%s: HTTP %d %s", q, code, r.Error)
		}
	}
}

func TestRelationAndTagSuggestions(t *testing.T) {
	srv := newTreeAPI(t)
	const vm = `{resource_kind="VirtualMachine", name=~"vm-0000[14]"}`
	for label, want := range map[string]string{
		"__parent__": "esx-00000;esx-00001", "__ancestor__": "cl-00000;cl-00001;esx-00000;esx-00001", "__child__": "", "tag:Env": "dev,test",
	} {
		if got, _ := list(t, srv, "/api/v1/label/"+url.PathEscape(label)+"/values", vals("match[]", vm)); strings.Join(got, ";") != want {
			t.Errorf("%s: %v", label, got)
		}
	}
	got, _ := list(t, srv, "/api/v1/label/__descendant__/values", vals("match[]", `{name="cl-00001"}`))
	if len(got) != 8 {
		t.Errorf("__descendant__: %v", got)
	}
}

// TestLiveRelations follows the children in the lab level by level, and
// compares the VMs it finds below each cluster and host with opsql.
func TestLiveRelations(t *testing.T) {
	base := os.Getenv("OPSQL_URL")
	if base == "" {
		t.Skip("OPSQL_URL is not set")
	}
	direct := directOps(t)
	type resource struct {
		ID  string `json:"identifier"`
		Key struct {
			Name string `json:"name"`
			Kind string `json:"resourceKindKey"`
		} `json:"resourceKey"`
		States []struct {
			State string `json:"resourceState"`
		} `json:"resourceStatusStates"`
	}
	var tops struct {
		List []resource `json:"resourceList"`
	}
	direct("query", map[string]any{"resourceKind": []string{"ClusterComputeResource", "HostSystem", "Datacenter"}, "resourceState": []string{"STARTED"}}, &tops)
	end := time.Now().Add(-time.Minute)
	for _, top := range tops.List {
		seen, level := map[string]bool{top.ID: true}, []string{top.ID}
		want := map[string]bool{}
		for depth := 1; len(level) > 0 && depth <= 10; depth++ {
			var r struct {
				List []struct{ Resource resource } `json:"resourcesRelations"`
			}
			direct("bulk/relationships?pageSize=10000", map[string]any{"relationshipType": "CHILD", "resourceIds": level}, &r)
			level = nil
			for _, x := range r.List {
				if seen[x.Resource.ID] {
					continue
				}
				seen[x.Resource.ID] = true
				level = append(level, x.Resource.ID)
				if x.Resource.Key.Kind == "VirtualMachine" && slices.ContainsFunc(x.Resource.States, func(s struct {
					State string `json:"resourceState"`
				}) bool {
					return s.State == "STARTED"
				}) {
					want[x.Resource.ID] = true
				}
			}
		}
		// Every VM has this one, on or off.
		got, code := map[string]bool{}, 0
		ids, _ := list(t, base, "/api/v1/label/resource_id/values", vals("match[]", `{resource_kind="VirtualMachine", __ancestor__="`+top.Key.Name+`"}`))
		for _, id := range ids {
			got[id] = true
		}
		same := len(got) == len(want)
		for id := range want {
			same = same && got[id]
		}
		if !same {
			t.Errorf("%s: %d VMs, want %d", top.Key.Name, len(got), len(want))
		}
		code, r := ask(t, base, "/api/v1/query", url.Values{"time": {seconds(end.UnixMilli())}, "query": {`count({"cpu|usage_average", resource_kind="VirtualMachine", __ancestor__="` + top.Key.Name + `"})`}})
		if code != http.StatusOK {
			t.Errorf("%s: %s", top.Key.Name, r.Error)
			continue
		}
		on := "0"
		if len(r.Data.Result) > 0 {
			on = r.Data.Result[0].Value[1].(string)
		}
		t.Logf("%s %s: %d VMs, %s with CPU samples", top.Key.Kind, top.Key.Name, len(got), on)
	}
}
