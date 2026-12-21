// Command bench times a set of dashboard queries against a running opsql.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type query struct {
	Name, Expr  string
	Range, Step time.Duration // no range means an instant query
}

const vm = `resource_kind="VirtualMachine"`

var queries = []query{
	{"Hosts, CPU now", `{"cpu|usage_average", resource_kind="HostSystem"}`, 0, 0},
	{"All VMs, top 10 CPU now", `topk(10, {"cpu|usage_average", ` + vm + `})`, 0, 0},
	{"All VMs, count per cluster now", `count by ("summary|parentCluster") ({"cpu|usage_average", ` + vm + `})`, 0, 0},
	{"One cluster, VM CPU, 1h", `{"cpu|usage_average", ` + vm + `, "summary|parentCluster"="$cluster"}`, time.Hour, time.Minute},
	{"Hosts, CPU, 1h", `{"cpu|usage_average", resource_kind="HostSystem"}`, time.Hour, time.Minute},
	{"All VMs, CPU by cluster, 1h", `avg by ("summary|parentCluster") ({"cpu|usage_average", ` + vm + `})`, time.Hour, time.Minute},
	{"All VMs, top 10 memory, 1h", `topk(10, {"mem|usage_average", ` + vm + `})`, time.Hour, time.Minute},
	{"All VMs, disks by instance, 1h", `sum by (instance) ({"virtualDisk|numberReadAveraged_average", ` + vm + `, instance!~"Aggregate.*"})`, time.Hour, time.Minute},
	{"Hosts, hourly average, 24h", `avg_over_time({"cpu|usage_average", resource_kind="HostSystem"}[1h])`, 24 * time.Hour, time.Hour},
	{"All VMs, 30m average by cluster, 24h", `avg by ("summary|parentCluster") (avg_over_time({"cpu|usage_average", ` + vm + `}[30m]))`, 24 * time.Hour, 30 * time.Minute},
	{"All VMs, hourly average, 7d", `avg by ("summary|parentCluster") (avg_over_time({"cpu|usage_average", ` + vm + `}[1h]))`, 7 * 24 * time.Hour, time.Hour},
	{"All VMs, hourly maximum, 7d", `max(max_over_time({"cpu|usage_average", ` + vm + `}[1h]))`, 7 * 24 * time.Hour, time.Hour},
	{"One cluster, plain 7d", `{"cpu|usage_average", ` + vm + `, "summary|parentCluster"="$cluster"}`, 7 * 24 * time.Hour, time.Hour},
}

type outcome struct {
	Name   string
	Millis []float64
	Calls  []int
	Series int
	Err    string `json:",omitempty"`
}

func main() {
	target := flag.String("url", "http://127.0.0.1:9095", "opsql to test")
	cluster := flag.String("cluster", "cl-001", "cluster for the queries on one cluster")
	n := flag.Int("n", 10, "runs of each query")
	budget := flag.Duration("budget", 60*time.Second, "stop repeating a query after its share of this time")
	only := flag.String("only", "", "only queries whose name contains this")
	together := flag.Bool("together", false, "run all queries at once, as a dashboard does")
	out := flag.String("o", "", "also write the results to this file as JSON")
	flag.Parse()

	if *together {
		dashboard(*target, *cluster, *only, *n)
		return
	}
	var all []outcome
	fmt.Printf("%-38s %4s %9s %9s %9s %7s %7s %7s\n", "query", "runs", "first", "p50", "p95", "calls 1", "calls n", "series")
	for _, q := range queries {
		if !strings.Contains(q.Name, *only) {
			continue
		}
		o := outcome{Name: q.Name}
		begun := time.Now()
		for i := 0; i < *n && (i < 2 || time.Since(begun) < *budget/time.Duration(len(queries))); i++ {
			ms, calls, series, err := run(*target, q, *cluster)
			if err != nil {
				o.Err = err.Error()
				break
			}
			o.Millis, o.Calls, o.Series = append(o.Millis, ms), append(o.Calls, calls), series
		}
		all = append(all, o)
		if o.Err != "" {
			fmt.Printf("%-38s %s\n", q.Name, o.Err)
			continue
		}
		s := slices.Sorted(slices.Values(o.Millis))
		fmt.Printf("%-38s %4d %7.0fms %7.0fms %7.0fms %7d %7d %7d\n", q.Name, len(s), o.Millis[0], quantile(s, .5), quantile(s, .95),
			o.Calls[0], o.Calls[len(o.Calls)-1], o.Series)
	}
	if *out != "" {
		b, _ := json.MarshalIndent(all, "", " ")
		if err := os.WriteFile(*out, b, 0o644); err != nil {
			log.Fatal(err)
		}
	}
}

// dashboard times n loads of a dashboard with one panel per query.
func dashboard(target, cluster, only string, n int) {
	for i := range n {
		begun := time.Now()
		var wg sync.WaitGroup
		var mu sync.Mutex
		var took []float64
		calls := 0
		for _, q := range queries {
			if !strings.Contains(q.Name, only) || q.Range > time.Hour {
				continue
			}
			wg.Go(func() {
				ms, c, _, err := run(target, q, cluster)
				if err != nil {
					log.Fatal(q.Name, ": ", err)
				}
				mu.Lock()
				took, calls = append(took, ms), calls+c
				mu.Unlock()
			})
		}
		wg.Wait()
		slices.Sort(took)
		fmt.Printf("load %2d: %d panels up to 1h, all done in %.0fms, median panel %.0fms, %d Ops calls\n",
			i+1, len(took), float64(time.Since(begun).Milliseconds()), quantile(took, .5), calls)
	}
}

// quantile uses the nearest rank, so with few runs p95 is the slowest one.
func quantile(sorted []float64, q float64) float64 {
	return sorted[min(len(sorted)-1, int(q*float64(len(sorted))))]
}

func run(target string, q query, cluster string) (ms float64, calls, series int, err error) {
	now := time.Now()
	v := url.Values{"query": {strings.ReplaceAll(q.Expr, "$cluster", cluster)}}
	path := "/api/v1/query"
	if q.Range > 0 {
		path = "/api/v1/query_range"
		// Grafana aligns to the step as well.
		end := now.Truncate(q.Step)
		v.Set("start", strconv.FormatInt(end.Add(-q.Range).Unix(), 10))
		v.Set("end", strconv.FormatInt(end.Unix(), 10))
		v.Set("step", strconv.Itoa(int(q.Step.Seconds())))
	}
	resp, err := http.PostForm(target+path, v)
	if err != nil {
		return 0, 0, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, 0, 0, err
	}
	ms = float64(time.Since(now).Microseconds()) / 1000
	var r struct {
		Error string
		Data  struct{ Result []json.RawMessage }
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return 0, 0, 0, err
	}
	if r.Error != "" {
		return 0, 0, 0, fmt.Errorf("HTTP %d: %s", resp.StatusCode, r.Error)
	}
	calls, _ = strconv.Atoi(resp.Header.Get("X-Opsql-Ops-Calls"))
	return ms, calls, len(r.Data.Result), nil
}
