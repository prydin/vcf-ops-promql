package api

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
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
