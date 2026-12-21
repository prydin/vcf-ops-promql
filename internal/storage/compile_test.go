package storage

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
			`{"resourceState":["FAILED","MAINTAINED","MAINTAINED_MANUAL","NOT_EXISTING","REMOVING","STARTED","STARTING","STOPPED","STOPPING","UNKNOWN","UPDATING"]}`},
		{"several states", `{"m", state=~"started|deleted"}`, `{"resourceState":["NOT_EXISTING","STARTED"]}`},
		{"tag", `{"m", "tag:Env"="prod"}`, `{` + started + `,"resourceTag":[{"category":"Env","name":"prod"}]}`},
		{"only one tag is sent", `{"m", "tag:Env"=~"prod|dev", "tag:Team"="x"}`, `{` + started + `,"resourceTag":[{"category":"Env"}]}`},
		{"several tags of a category", `{"m", "tag:Env"="dev,test"}`, `{` + started + `,"resourceTag":[{"category":"Env"}]}`},
		{"missing tag stays local", `{"m", "tag:Env"="", "tag:Team"!="x"}`, `{` + started + `}`},
		{"relation is not in the resource query", `{"m", __ancestor__="cl-01", __parent__!~"a|b"}`, `{` + started + `}`},
		{"property", `{"m", "summary|parentCluster"="cl-01", "summary|version"="v9"}`,
			`{` + started + `,"propertyConditions":{"conjunctionOperator":"AND","conditions":[{"key":"summary|parentCluster","operator":"EQ","stringValue":"cl-01"},{"key":"summary|version","operator":"EQ","stringValue":"v9"}]}}`},
		{"numeric property", `{"m", "config|hardware|numCpu"="2"}`,
			`{` + started + `,"propertyConditions":{"conjunctionOperator":"OR","conditions":[{"key":"config|hardware|numCpu","operator":"EQ","stringValue":"2"},{"key":"config|hardware|numCpu","operator":"EQ","doubleValue":2}]}}`},
		{"text wins over number", `{"m", "n"="2", "p"="x"}`,
			`{` + started + `,"propertyConditions":{"conjunctionOperator":"AND","conditions":[{"key":"p","operator":"EQ","stringValue":"x"},{"key":"n","operator":"EXISTS"}]}}`},
		{"property alternation", `{"m", "p"=~"a|b"}`,
			`{` + started + `,"propertyConditions":{"conjunctionOperator":"OR","conditions":[{"key":"p","operator":"EQ","stringValue":"a"},{"key":"p","operator":"EQ","stringValue":"b"}]}}`},
		{"exact and alternation cannot both be ORed", `{"m", "p"=~"a|b", "q"="c"}`,
			`{` + started + `,"propertyConditions":{"conjunctionOperator":"AND","conditions":[{"key":"q","operator":"EQ","stringValue":"c"},{"key":"p","operator":"EXISTS"}]}}`},
		{"open property regex", `{"m", "p"=~"a.+"}`, `{` + started + `,"propertyConditions":{"conjunctionOperator":"AND","conditions":[{"key":"p","operator":"EXISTS"}]}}`},
		{"property regex that matches missing", `{"m", "p"=~"a|"}`, `{` + started + `}`},
		{"negative property is never sent", `{"m", "p"!="a", "q"!~"b.*"}`, `{` + started + `}`},
		{"non-empty property", `{"m", "p"!=""}`, `{` + started + `,"propertyConditions":{"conjunctionOperator":"AND","conditions":[{"key":"p","operator":"EXISTS"}]}}`},
		{"health", `{"m", health!~"RED|GREY"}`, `{` + started + `,"resourceHealth":["GREEN","YELLOW","ORANGE"]}`},
		{"health of deleted stays local", `{"m", health="GREY", state="deleted"}`, `{"resourceState":["NOT_EXISTING"]}`},
		{"lower case health", `{"m", health="red"}`, "nothing"},
		{"two metric names", `{"m", __name__="n"}`, "nothing"},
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
		`{"m", status="x"}`:         "not available yet",
		`{"m", __parent__!=""}`:     "needs the name of a resource",
		`{"m", __ancestor__=~".*"}`: "needs the name of a resource",
		`{"m", __sibling__="x"}`:    "not available yet",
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

func TestReferencedLabels(t *testing.T) {
	for query, want := range map[string]string{
		`sum by ("a|b") (x{c!="1"})`:                               "__name__ a|b c",
		`x * on(a) group_left(b) y`:                                "__name__ a b",
		`x / ignoring("p|q") y`:                                    "__name__ p|q",
		`label_replace(x, "dst", "$1", "src|p", "(.*)")`:           "__name__ src|p",
		`label_join(x, "dst", "-", "s1", "s2")`:                    "__name__ s1 s2",
		`topk without (w) (3, rate(x[5m] offset 1h))`:              "__name__ w",
		`max_over_time(sum by (deep) (x)[1h:5m]) > bool scalar(y)`: "__name__ deep",
	} {
		e, err := parser.NewParser(parser.Options{}).ParseExpr(query)
		if err != nil {
			t.Fatal(query, err)
		}
		all, _ := referencedLabels(e)
		if got := strings.Join(all, " "); got != want {
			t.Errorf("%s: got %q, want %q", query, got, want)
		}
	}
}

func TestSplitInstance(t *testing.T) {
	for key, want := range map[string][2]string{
		"cpu|usage_average":                     {"cpu|usage_average", ""},
		"virtualDisk:scsi0:0|usage":             {"virtualDisk|usage", "scsi0:0"},
		"guestfilesystem:C:\\|usage":            {"guestfilesystem|usage", "C:\\"},
		"guestfilesystem:/storage/log|usage":    {"guestfilesystem|usage", "/storage/log"},
		"diskspace:98|snapshot:snapshot-1|used": {"diskspace|snapshot|used", "98|snapshot:snapshot-1"},
		"diskspace|snapshot:98|used":            {"diskspace|snapshot|used", "snapshot:98"},
	} {
		if base, inst := splitInstance(key); base != want[0] || inst != want[1] {
			t.Errorf("%s: got %q, %q", key, base, inst)
		}
	}
}

func TestCache(t *testing.T) {
	var c cache[int]
	var loads atomic.Int32
	load := func(context.Context) (int, error) {
		time.Sleep(20 * time.Millisecond)
		return int(loads.Add(1)), nil
	}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() { c.get(context.Background(), "k", time.Hour, nil, load) })
	}
	wg.Wait()
	if n := loads.Load(); n != 1 {
		t.Errorf("%d loads at the same time", n)
	}
	fail := func(context.Context) (int, error) { loads.Add(1); return 0, errors.New("x") }
	c.get(context.Background(), "bad", time.Hour, nil, fail)
	c.get(context.Background(), "bad", time.Hour, nil, fail)
	if n := loads.Load(); n != 3 {
		t.Errorf("an error was cached, %d loads", n)
	}
	c.get(context.Background(), "short", 0, nil, load)
	time.Sleep(time.Millisecond)
	if v, _ := c.get(context.Background(), "short", 0, nil, load); v != 5 {
		t.Errorf("an expired value was used: %d", v)
	}
}
