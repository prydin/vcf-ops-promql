package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func serve(t *testing.T, h http.HandlerFunc) *Client {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return NewClient(Config{Host: srv.URL, Token: StaticToken("tok"), Concurrency: 2})
}

func TestQueryResourcesReadsAllPages(t *testing.T) {
	// The server cuts the page size, as Ops does above 10,000.
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "OpsToken tok" {
			t.Error("token missing")
		}
		page := map[string]string{"0": `{"identifier":"a"},{"identifier":"b"}`, "1": `{"identifier":"b"},{"identifier":"c"}`, "2": `{"identifier":"d"}`}[r.FormValue("page")]
		fmt.Fprintf(w, `{"pageInfo":{"totalCount":5,"pageSize":2},"resourceList":[%s]}`, page)
	})
	got, err := c.QueryResources(context.Background(), ResourceQuery{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range got {
		ids = append(ids, r.ID)
	}
	if !slices.Equal(ids, []string{"a", "b", "c", "d"}) {
		t.Errorf("got %v", ids)
	}
	var tooMany *TooManyError
	if _, err := c.QueryResources(context.Background(), ResourceQuery{}, 4); !errors.As(err, &tooMany) {
		t.Errorf("got %v, want a TooManyError", err)
	}
}

func TestStatsBatches(t *testing.T) {
	var mu sync.Mutex
	var sizes []int
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		json.NewDecoder(r.Body).Decode(&in)
		if _, ok := in["rollUpType"]; ok {
			t.Error("raw query has a rollUpType")
		}
		ids := in["resourceId"].([]any)
		mu.Lock()
		sizes = append(sizes, len(ids))
		mu.Unlock()
		var v []string
		for _, id := range ids {
			v = append(v, fmt.Sprintf(`{"resourceId":%q,"stat-list":{"stat":[{"timestamps":[1],"statKey":{"key":"k"},"data":[2]},{"timestamps":[1],"statKey":{"key":"text"},"values":["ok"]},{"timestamps":[1],"statKey":{"key":"inf"},"data":["Infinity"]}]}}`, id))
		}
		fmt.Fprintf(w, `{"values":[%s]}`, strings.Join(v, ","))
	})
	var ids []string
	for i := range 2500 {
		ids = append(ids, fmt.Sprint(i))
	}
	got, err := c.Stats(context.Background(), StatsQuery{IDs: ids, Keys: []string{"k"}, Begin: time.UnixMilli(0), End: time.UnixMilli(9)})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(sizes)
	if !slices.Equal(sizes, []int{500, 1000, 1000}) || len(got) != 5000 {
		t.Errorf("batches %v, %d series", sizes, len(got))
	}
	if got[0].Data[0] != 2 || !math.IsInf(got[1].Data[0], 1) {
		t.Errorf("samples %v %v", got[0], got[1])
	}
}

func TestErrors(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	if _, err := c.QueryResources(context.Background(), ResourceQuery{}, 1); err == nil || !strings.Contains(err.Error(), "probe login") {
		t.Errorf("got %v", err)
	}
}

func TestStatsRollupAndSampleBatches(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		json.NewDecoder(r.Body).Decode(&in)
		mu.Lock()
		bodies = append(bodies, in)
		mu.Unlock()
		fmt.Fprint(w, `{"values":[{"resourceId":"a","stat-list":{"stat":[{"timestamps":[1, 2],"statKey":{"key":"k"},"data":[ 1.5 , -2e3 ]},{"timestamps":[],"statKey":{"key":"none"},"data":[]}]}}]}`)
	})
	q := StatsQuery{IDs: make([]string, 1000), Keys: []string{"k"}, Begin: time.UnixMilli(0), End: time.UnixMilli(0).Add(7 * 24 * time.Hour)}
	got, err := c.Stats(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 9 { // 2,017 samples each, so 123 resources per call
		t.Errorf("%d calls", len(bodies))
	}
	if !slices.Equal(got[0].Data, []float64{1.5, -2000}) || !slices.Equal(got[0].Timestamps, []int64{1, 2}) || len(got[1].Data) != 0 {
		t.Errorf("got %+v", got[:2])
	}
	bodies = nil
	q.Rollup, q.Bucket = "AVG", time.Hour
	if _, err := c.Stats(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	if b := bodies[0]; len(bodies) != 1 || b["rollUpType"] != "AVG" || b["intervalType"] != "MINUTES" || b["intervalQuantifier"] != 60.0 {
		t.Errorf("%d calls, first %v", len(bodies), bodies[0])
	}
	q.MaxSamples = 1
	var tooMany *TooManySamplesError
	if _, err := c.Stats(context.Background(), q); !errors.As(err, &tooMany) {
		t.Errorf("got %v, want a TooManySamplesError", err)
	}
}

// TestBigQueryLeavesRoom checks that one query never takes all slots.
func TestBigQueryLeavesRoom(t *testing.T) {
	var now, most atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := now.Add(1)
		defer now.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		fmt.Fprint(w, `{"values":[]}`)
	}))
	defer srv.Close()
	c := NewClient(Config{Host: srv.URL, Token: StaticToken("t"), Concurrency: 8, BatchSize: 1})
	ctx, calls := CountCalls(context.Background())
	if _, err := c.Stats(ctx, StatsQuery{IDs: make([]string, 30), Keys: []string{"k"}}); err != nil {
		t.Fatal(err)
	}
	if most.Load() != 6 || calls.Load() != 30 {
		t.Errorf("%d calls at once, %d in total", most.Load(), calls.Load())
	}
}

// TestRelatedFixture reads an answer that was recorded in the lab.
func TestRelatedFixture(t *testing.T) {
	want, err := os.ReadFile("../../testdata/fixtures/relationships.request.json")
	if err != nil {
		t.Fatal(err)
	}
	answer, err := os.ReadFile("../../testdata/fixtures/relationships.response.json")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in, wanted any
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
		}
		json.Unmarshal(want, &wanted)
		if !strings.HasSuffix(r.URL.Path, "/api/resources/bulk/relationships") || !reflect.DeepEqual(in, wanted) {
			t.Errorf("%s asked for %v", r.URL.Path, in)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(answer)
	}))
	defer srv.Close()
	c := NewClient(Config{Host: srv.URL, Token: StaticToken("t")})
	q := ResourceQuery{AdapterKind: []string{"VMWARE"}, ResourceKind: []string{"VirtualMachine"}, ResourceState: []string{"STARTED"}}
	got, more, err := c.Related(t.Context(), "DESCENDANT", []string{"3a0b7de0-a1cf-439d-af10-139526b7de49"}, q, 1000, true)
	if err != nil {
		t.Fatal(err)
	}
	// The recording was cut to its first two resources of 33.
	if len(got) != 2 || !more || got[0].Key.Name != "runtime-01-xqwbc" || got[0].Key.ResourceKind != "VirtualMachine" {
		t.Errorf("got %d, more %v: %+v", len(got), more, got)
	}
}
