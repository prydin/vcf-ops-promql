package api

import (
	"strings"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
)

func TestTypedSearch(t *testing.T) {
	for _, c := range []struct{ in, want, start string }{
		{`.*cpu.*`, `.*cpu.*`, "cpu"},
		{`.*cpu|.*`, `.*cpu\|.*`, "cpu|"},
		{`(?i).*CPU|.*`, `(?i).*CPU\|.*`, "cpu|"},
		{`.*cpu|usage.*`, `.*cpu\|usage.*`, "cpu|usage"},
		{`.*cpu|.*usage.*`, `.*cpu\|.*usage.*`, "cpu|"}, // "cpu| usage"
		{`.*|usage.*`, `.*\|usage.*`, "|usage"},
		// Written by hand:
		{`.*cpu.*|.*mem.*`, "", ""},
		{`.*(cpu|mem).*`, "", ""},
		{`.*cpu\|.*`, "", ""},
		{`cpu|mem`, "", ""},
		{`.*`, "", ""},
		{`.*cpu`, "", ""},
	} {
		sel, start := typedSearch([]*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "resource_kind", "HostSystem"),
			labels.MustNewMatcher(labels.MatchRegexp, labels.MetricName, c.in),
		})
		want := c.want
		if want == "" {
			want = c.in
		}
		if sel[1].Value != want || start != c.start || sel[0].Value != "HostSystem" {
			t.Errorf("%s: got %s, %q", c.in, sel[1].Value, start)
		}
	}
}

// TestGrafanaMetricSearch sends what the Metric box of Grafana 13.4 sends.
func TestGrafanaMetricSearch(t *testing.T) {
	srv, _ := newTestAPI(t)
	for typed, want := range map[string]string{
		"cpu":        "cpu|usage_average",
		"cpu|":       "cpu|usage_average",
		"cpu|us":     "cpu|usage_average",
		"cpu| usage": "cpu|usage_average",
		"|usage":     "cpu|usage_average;mem|usage_average;net|usage_average;virtualDisk|usage",
		"disk":       "diskspace|snapshot|used", // not virtualDisk, the Metric box is case-sensitive
		"s":          "System Attributes|health;RingBuffer|eth0|pktsRxOk;cpu|usage_average;diskspace|snapshot|used;mem|usage_average;net|usage_average;virtualDisk|numberReadAveraged_average;virtualDisk|usage",
		"nothing|":   "",
	} {
		pattern := ".*"
		for _, w := range strings.Split(typed, " ") {
			pattern += w + ".*"
		}
		got, _ := list(t, srv.URL, "/api/v1/label/__name__/values", vals("limit", "40000", "start", "1797867000", "end", "1797870600",
			"match[]", `{__name__=~"`+pattern+`",resource_kind="VirtualMachine","summary|parentCluster"="vcf-lab-cl-01"}`))
		if strings.Join(got, ";") != want {
			t.Errorf("%q:\ngot  %s\nwant %s", typed, strings.Join(got, ";"), want)
		}
	}
	// The best matches survive the limit.
	got, _ := list(t, srv.URL, "/api/v1/label/__name__/values", vals("limit", "1", "match[]", `{__name__=~"(?i).*disk.*",resource_kind="VirtualMachine"}`))
	if len(got) != 1 || got[0] != "diskspace|snapshot|used" {
		t.Errorf("limit: %v", got)
	}
	got, _ = list(t, srv.URL, "/api/v1/label/__name__/values", vals("match[]", `{__name__=~"(?i).*V.*",resource_kind="VirtualMachine"}`))
	if !strings.HasPrefix(got[0], "virtualDisk") {
		t.Errorf("starting first: %v", got)
	}
}
