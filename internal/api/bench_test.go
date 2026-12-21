package api

import (
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/prydin/ops-query/internal/fakeops"
	"github.com/prydin/ops-query/internal/ops"
	"github.com/prydin/ops-query/internal/storage"
)

// BenchmarkRawFanOut reads two million raw samples: 1,000 VMs for 7 days.
func BenchmarkRawFanOut(b *testing.B) {
	o := httptest.NewServer(fakeops.New(fakeops.Config{VMs: 1000, Hosts: 10, Clusters: 10}))
	defer o.Close()
	srv := serveStorage(b, &storage.Queryable{Client: ops.NewClient(ops.Config{Host: o.URL, Token: ops.StaticToken("t")}), MaxResources: 5000})
	end := time.Now().Truncate(time.Hour)
	form := url.Values{"query": {`avg(avg_over_time({"cpu|usage_average", resource_kind="VirtualMachine"}[1h]))`},
		"start": {seconds(end.Add(-7 * 24 * time.Hour).UnixMilli())}, "end": {seconds(end.UnixMilli())}, "step": {"3600"}}
	b.ReportAllocs()
	for b.Loop() {
		if code, r := ask(b, srv, "/api/v1/query_range", form); code != 200 {
			b.Fatal(r.Error)
		}
	}
}
