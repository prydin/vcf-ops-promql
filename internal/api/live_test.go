package api

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/prydin/ops-query/internal/ops"
)

// TestLive compares a running opsql with direct Ops calls that share no code
// with it. Set OPSQL_URL to run it. It uses the session from "probe login".
func TestLive(t *testing.T) {
	base := os.Getenv("OPSQL_URL")
	if base == "" {
		t.Skip("OPSQL_URL is not set")
	}
	direct := directOps(t)
	var hosts struct {
		List []struct {
			ID string `json:"identifier"`
		} `json:"resourceList"`
	}
	direct("query", map[string]any{"resourceKind": []string{"HostSystem"}, "resourceState": []string{"STARTED"}}, &hosts)
	var ids []string
	for _, h := range hosts.List {
		ids = append(ids, h.ID)
	}
	end := time.Now().Truncate(time.Minute)
	start := end.Add(-time.Hour)
	var stats struct {
		Values []statValue `json:"values"`
	}
	direct("stats/query", map[string]any{"resourceId": ids, "statKey": []string{"cpu|usage_average"},
		"begin": start.Add(-lookback).UnixMilli(), "end": end.UnixMilli()}, &stats)
	code, r := ask(t, base, "/api/v1/query_range", url.Values{"query": {exitQuery},
		"start": {seconds(start.UnixMilli())}, "end": {seconds(end.UnixMilli())}, "step": {"60"}})
	if code != 200 || len(r.Data.Result) != 1 {
		t.Fatalf("HTTP %d %+v", code, r)
	}
	t.Logf("%d hosts started, %d with samples", len(ids), len(stats.Values))
	checkAverage(t, r.Data.Result[0].Values, stats.Values)
	if n := len(r.Data.Result[0].Values); n != 61 {
		t.Errorf("%d points, want 61 without holes", n)
	}
	p := r.Data.Result[0].Values
	t.Logf("first %v, last %v", p[0], p[len(p)-1])
}

// directOps returns a function that posts to /api/resources/ in Ops.
func directOps(t *testing.T) func(path string, in, out any) {
	s, err := ops.LoadSession()
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: s.Insecure}}}
	direct := func(path string, in, out any) {
		t.Helper()
		b, _ := json.Marshal(in)
		req, err := http.NewRequest("POST", "https://"+s.Host+"/suite-api/api/resources/"+path, bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "OpsToken "+s.Token)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s: HTTP %d", path, resp.StatusCode)
		}
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
	return direct
}

// TestLiveSumByProperty adds up the newest CPU sample of every started VM by
// its cluster, with values that come straight from Ops.
func TestLiveSumByProperty(t *testing.T) {
	base := os.Getenv("OPSQL_URL")
	if base == "" {
		t.Skip("OPSQL_URL is not set")
	}
	direct := directOps(t)
	var vms struct {
		List []struct {
			ID string `json:"identifier"`
		} `json:"resourceList"`
	}
	direct("query", map[string]any{"resourceKind": []string{"VirtualMachine"}, "resourceState": []string{"STARTED"}}, &vms)
	var ids []string
	for _, v := range vms.List {
		ids = append(ids, v.ID)
	}
	const key = "summary|parentCluster"
	var props struct {
		Values []struct {
			ID       string `json:"resourceId"`
			Contents struct {
				Content []struct {
					Values []string `json:"values"`
				} `json:"property-content"`
			} `json:"property-contents"`
		} `json:"values"`
	}
	direct("properties/latest/query", map[string]any{"resourceIds": ids, "propertyKeys": []string{key}}, &props)
	cluster := map[string]string{}
	for _, v := range props.Values {
		cluster[v.ID] = v.Contents.Content[0].Values[0]
	}
	end := time.Now().Truncate(time.Minute)
	start := end.Add(-time.Hour)
	var stats struct {
		Values []statValue `json:"values"`
	}
	direct("stats/query", map[string]any{"resourceId": ids, "statKey": []string{"cpu|usage_average"},
		"begin": start.Add(-lookback).UnixMilli(), "end": end.UnixMilli()}, &stats)
	code, r := ask(t, base, "/api/v1/query_range", url.Values{
		"query": {`sum by ("summary|parentCluster") ({"cpu|usage_average", resource_kind="VirtualMachine"})`},
		"start": {seconds(start.UnixMilli())}, "end": {seconds(end.UnixMilli())}, "step": {"60"}})
	if code != 200 {
		t.Fatalf("HTTP %d %+v", code, r)
	}
	points := 0
	for _, s := range r.Data.Result {
		for _, p := range s.Values {
			at := int64(math.Round(p[0].(float64) * 1000))
			sum := 0.0
			for _, v := range stats.Values {
				if cluster[v.ID] != s.Metric[key] {
					continue
				}
				newest, val := int64(-1), 0.0
				for i, ts := range v.List.Stat[0].Timestamps {
					if ts <= at && ts > at-lookback.Milliseconds() && ts > newest {
						newest, val = ts, v.List.Stat[0].Data[i]
					}
				}
				sum += val
			}
			if got := number(t, p[1]); math.Abs(got-sum) > 1e-9*math.Max(1, sum) {
				t.Errorf("%v at %d: got %v, want %v", s.Metric, at, got, sum)
			}
			points++
		}
		t.Logf("%v: %d points, last %v", s.Metric, len(s.Values), s.Values[len(s.Values)-1])
	}
	if points < 61 {
		t.Errorf("only %d points", points)
	}
}
