package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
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

func TestRawStatsBatches(t *testing.T) {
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
	got, err := c.RawStats(context.Background(), ids, []string{"k"}, time.UnixMilli(0), time.UnixMilli(9))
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
