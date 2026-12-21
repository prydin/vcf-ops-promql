package storage

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/prometheus/prometheus/promql/parser"
)

func TestCompile(t *testing.T) {
	const started = `"resourceState":["STARTED"]`
	for _, c := range []struct{ name, selector, want string }{
		{"kinds", `{"cpu|usage_average", adapter_kind="VMWARE", resource_kind="HostSystem"}`,
			`{"adapterKind":["VMWARE"],"resourceKind":["HostSystem"],` + started + `}`},
		{"kind alternation", `{"m", resource_kind=~"HostSystem|VirtualMachine"}`,
			`{"resourceKind":["HostSystem","VirtualMachine"],` + started + `}`},
		{"kinds that overlap", `{"m", resource_kind=~"A|B", resource_kind=~"B|C"}`, `{"resourceKind":["B"],` + started + `}`},
		{"negative kind stays local", `{"m", resource_kind!="HostSystem"}`, `{` + started + `}`},
		{"open kind regex stays local", `{"m", resource_kind=~"Host.*"}`, `{` + started + `}`},
		{"exact name is quoted", `{"m", name="SupervisorControlPlaneVM (1)"}`, `{` + started + `,"regex":["SupervisorControlPlaneVM \\(1\\)"]}`},
		{"name regex", `{"m", name=~"vc-0[12]|ops-.*"}`, `{` + started + `,"regex":["(?s:vc-0[12]|ops-.*)"]}`},
		{"several name matchers", `{"m", name=~".*-01", name!~"vc.*", name!="a.b"}`,
			`{` + started + `,"regex":["(?=(?:(?s:.*-01))$)(?!(?:(?s:vc.*))$)(?!(?:a\\.b)$).*"]}`},
		{"POSIX class is expanded", `{"m", name=~"[[:alpha:]]+"}`, `{` + started + `,"regex":["[A-Za-z]+"]}`},
		{"named group is renamed", `{"m", name=~"(?P<x>a+)b"}`, `{` + started + `,"regex":["(a+)b"]}`},
		{"non-ASCII case folding stays local", `{"m", name=~"(?i)å.*"}`, `{` + started + `}`},
		{"deleted", `{"m", state="deleted"}`, `{"resourceState":["NOT_EXISTING"]}`},
		{"any state", `{"m", state=~".+"}`,
			`{"resourceState":["FAILED","MAINTAINED","MAINTAINED_MANUAL","NONE","NOT_EXISTING","REMOVING","STARTED","STARTING","STOPPED","STOPPING","UNKNOWN","UPDATING"]}`},
		{"property", `{"m", "summary|parentCluster"="cl-01", "summary|version"="v9"}`,
			`{` + started + `,"propertyConditions":{"conjunctionOperator":"AND","conditions":[{"key":"summary|parentCluster","operator":"EQ","stringValue":"cl-01"},{"key":"summary|version","operator":"EQ","stringValue":"v9"}]}}`},
		{"numeric property", `{"m", "config|hardware|numCpu"="2"}`,
			`{` + started + `,"propertyConditions":{"conjunctionOperator":"OR","conditions":[{"key":"config|hardware|numCpu","operator":"EQ","stringValue":"2"},{"key":"config|hardware|numCpu","operator":"EQ","doubleValue":2}]}}`},
		{"text wins over number", `{"m", "n"="2", "p"="x"}`,
			`{` + started + `,"propertyConditions":{"conjunctionOperator":"AND","conditions":[{"key":"p","operator":"EQ","stringValue":"x"}]}}`},
		{"empty property stays local", `{"m", "p"=""}`, `{` + started + `}`},
		{"resource id", `{"m", resource_id="1aa72451-545f-4f56-b951-633998620019"}`, `{"resourceId":["1aa72451-545f-4f56-b951-633998620019"],` + started + `}`},
		{"contradicting kinds", `{"m", resource_kind="A", resource_kind="B"}`, "nothing"},
		{"malformed id", `{"m", resource_id="x"}`, "nothing"},
		{"unknown state", `{"m", state="bogus"}`, "nothing"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ms, err := parser.NewParser(parser.Options{}).ParseMetricSelector(c.selector)
			if err != nil {
				t.Fatal(err)
			}
			p, err := compile(ms)
			if err != nil {
				t.Fatal(err)
			}
			b, err := json.Marshal(p.Query)
			if err != nil {
				t.Fatal(err)
			}
			got := string(b)
			if p.Nothing {
				got = "nothing"
			}
			if got != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
		})
	}
}

func TestCompileRefuses(t *testing.T) {
	for selector, want := range map[string]string{
		`{__name__=~"cpu.*"}`:           "metric name",
		`{resource_kind="HostSystem"}`:  "needs a metric name",
		`{"m", "summary|version"!="9"}`: "only be matched with =",
		`{"m", health="RED"}`:           "not available yet",
	} {
		ms, err := parser.NewParser(parser.Options{}).ParseMetricSelector(selector)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := compile(ms); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got error %v, want one with %q", selector, err, want)
		}
	}
}
