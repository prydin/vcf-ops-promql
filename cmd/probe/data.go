package main

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
)

type statResponse struct {
	Values []struct {
		ID   string `json:"resourceId"`
		List struct {
			Stat []struct {
				Timestamps []int64 `json:"timestamps"`
				Key        struct {
					Key string `json:"key"`
				} `json:"statKey"`
				Data []float64 `json:"data"`
			} `json:"stat"`
		} `json:"stat-list"`
	} `json:"values"`
}

func hhmmss(ms int64) string { return time.UnixMilli(ms).UTC().Format("01-02 15:04:05.000") }

func (r *runner) stats(body obj) (*Result, statResponse) {
	var s statResponse
	res, err := r.post("/api/resources/stats/query", body)
	if err != nil {
		return &Result{Body: []byte(err.Error())}, s
	}
	json.Unmarshal(res.Body, &s)
	return res, s
}

func (r *runner) data() error {
	now := time.Now().UnixMilli()
	hour := int64(3600_000)
	ids := map[string]string{}
	var on []string
	for id := range r.started() {
		ids[r.vms[id].Key.Name] = id
		if r.props[id][power] == "Powered On" {
			on = append(on, id)
		}
	}
	sort.Strings(on)
	vc := ids["vc-01"]

	fmt.Println("== g: instanced keys")
	for _, k := range []string{"virtualDisk:scsi0:0|actualUsage", "virtualDisk|actualUsage", "virtualDisk:*|actualUsage", "virtualDisk:Aggregate of all instances|usage", "no|such"} {
		res, s := r.stats(obj{"resourceId": []string{vc}, "statKey": []string{k}, "begin": now - hour, "end": now})
		var got []string
		for _, v := range s.Values {
			for _, x := range v.List.Stat {
				got = append(got, fmt.Sprintf("%s(%d)", x.Key.Key, len(x.Data)))
			}
		}
		fmt.Printf("%-48s HTTP %d values=%d %v %s\n", k, res.Status, len(s.Values), got, short(res.Body))
	}

	fmt.Println("== g: raw sample spacing, 24 h, all powered-on VMs")
	res, raw := r.stats(obj{"resourceId": on, "statKey": []string{"cpu|usage_average"}, "begin": now - 24*hour, "end": now})
	fmt.Printf("HTTP %d, %d bytes, %s, asked %d got %d resources\n", res.Status, len(res.Body), res.Elapsed, len(on), len(raw.Values))
	last := map[int64]int{}
	for _, v := range raw.Values {
		for _, s := range v.List.Stat {
			lo, hi, sum := int64(math.MaxInt64), int64(0), int64(0)
			for i := 1; i < len(s.Timestamps); i++ {
				d := s.Timestamps[i] - s.Timestamps[i-1]
				lo, hi, sum = min(lo, d), max(hi, d), sum+d
			}
			n := int64(len(s.Timestamps))
			if n < 2 {
				continue
			}
			last[s.Timestamps[n-1]]++
			fmt.Printf("%-45s n=%d gap ms min=%d avg=%d max=%d last=%s\n", r.vms[v.ID].Key.Name, n, lo, sum/(n-1), hi, hhmmss(s.Timestamps[n-1]))
		}
	}
	fmt.Println("distinct last timestamps:", len(last))

	fmt.Println("== g: hourly AVG against raw samples, unaligned range")
	b, e := now-4*hour-17*60_000, now
	fmt.Println("begin", hhmmss(b), "end", hhmmss(e))
	_, rw := r.stats(obj{"resourceId": []string{vc}, "statKey": []string{"cpu|usage_average"}, "begin": b - 2*hour, "end": e})
	for _, iv := range []struct {
		unit string
		n    int
	}{{"HOURS", 1}, {"MINUTES", 5}, {"MINUTES", 30}} {
		res, s := r.stats(obj{"resourceId": []string{vc}, "statKey": []string{"cpu|usage_average"}, "begin": b, "end": e, "rollUpType": "AVG", "intervalType": iv.unit, "intervalQuantifier": iv.n})
		width := int64(iv.n) * map[string]int64{"HOURS": hour, "MINUTES": 60_000}[iv.unit]
		if len(s.Values) == 0 || len(rw.Values) == 0 {
			fmt.Println(iv, res.Status, short(res.Body))
			continue
		}
		st, rs := s.Values[0].List.Stat[0], rw.Values[0].List.Stat[0]
		avg := func(from, to int64) (float64, int) { // [from, to)
			sum, n := 0.0, 0
			for i, t := range rs.Timestamps {
				if t >= from && t < to {
					sum += rs.Data[i]
					n++
				}
			}
			return sum / float64(max(n, 1)), n
		}
		fmt.Printf("-- %d %s, %d buckets\n", iv.n, iv.unit, len(st.Data))
		for i, t := range st.Timestamps {
			if i > 2 && i < len(st.Timestamps)-3 {
				continue
			}
			f, fn := avg(t, t+width)
			f2, fn2 := avg(max(t, b), t+width)
			p, pn := avg(t-width+1, t+1)
			fmt.Printf("%s value=%.4f | stamp=start: %.4f (n=%d), clipped to begin: %.4f (n=%d) | stamp=end: %.4f (n=%d)\n", hhmmss(t), st.Data[i], f, fn, f2, fn2, p, pn)
		}
	}

	fmt.Println("== g: raw query reach")
	for _, d := range []int64{7, 30, 90, 365} {
		res, s := r.stats(obj{"resourceId": []string{vc}, "statKey": []string{"cpu|usage_average"}, "begin": now - d*24*hour, "end": now})
		n, first := 0, ""
		if len(s.Values) > 0 {
			x := s.Values[0].List.Stat[0]
			n, first = len(x.Data), hhmmss(x.Timestamps[0])
		}
		fmt.Printf("%d days: HTTP %d %s n=%d first=%s %s\n", d, res.Status, res.Elapsed, n, first, short(res.Body))
	}

	fmt.Println("== g/h: batch size, one request at a time")
	pr, err := r.c.do(http.MethodGet, "/api/resources?resourceState=STARTED&pageSize=10000", nil)
	if err != nil {
		return err
	}
	var all resourcePage
	json.Unmarshal(pr.Body, &all)
	var allIDs []string
	for _, x := range all.Resources {
		allIDs = append(allIDs, x.ID)
	}
	fmt.Println("ids available:", len(allIDs))
	key := []string{"System Attributes|health"}
	for _, n := range []int{50, 200, 500, 1000, len(allIDs)} {
		n = min(n, len(allIDs))
		sub := allIDs[:n]
		for name, c := range map[string]struct {
			path string
			body obj
		}{
			"stats 1h raw": {"/api/resources/stats/query", obj{"resourceId": sub, "statKey": key, "begin": now - hour, "end": now}},
			"stats latest": {"/api/resources/stats/latest/query", obj{"resourceId": sub, "statKey": key}},
			"props latest": {"/api/resources/properties/latest/query", obj{"resourceIds": sub, "propertyKeys": []string{"System Properties|resource_kind_type"}}},
		} {
			res, err := r.post(c.path, c.body)
			if err != nil {
				fmt.Println(n, name, err)
				continue
			}
			var v struct {
				Values []json.RawMessage `json:"values"`
			}
			json.Unmarshal(res.Body, &v)
			fmt.Printf("%-5d %s HTTP %d %6dms %8d bytes, %d resources back %s\n", n, name, res.Status, res.Elapsed.Milliseconds(), len(res.Body), len(v.Values), short(res.Body))
		}
	}
	res, s := r.stats(obj{"resourceId": on, "statKey": []string{"cpu|usage_average", "mem|usage_average", "cpu|demandmhz", "cpu|readyPct"}, "begin": now - 7*24*hour, "end": now})
	pts := 0
	for _, v := range s.Values {
		for _, x := range v.List.Stat {
			pts += len(x.Data)
		}
	}
	fmt.Printf("%d VMs x 4 keys x 7 days: HTTP %d %s, %d points, %d bytes\n", len(on), res.Status, res.Elapsed, pts, len(res.Body))

	fmt.Println("== h: latest values of VMs that are off")
	var off []string
	for id := range r.started() {
		if r.props[id][power] != "Powered On" {
			off = append(off, id)
		}
	}
	for _, body := range []obj{{"resourceId": off, "statKey": []string{"cpu|usage_average"}}, {"resourceId": off, "statKey": []string{"cpu|usage_average"}, "currentOnly": true}} {
		res, err := r.post("/api/resources/stats/latest/query", body)
		if err != nil {
			return err
		}
		var s statResponse
		json.Unmarshal(res.Body, &s)
		var ts []string
		for _, v := range s.Values {
			for _, x := range v.List.Stat {
				ts = append(ts, hhmmss(x.Timestamps[len(x.Timestamps)-1]))
			}
		}
		fmt.Printf("currentOnly=%v: HTTP %d asked %d got %d, stamps %v %s\n", body["currentOnly"], res.Status, len(off), len(s.Values), ts, short(res.Body))
	}
	res, err = r.post("/api/resources/properties/latest/query", obj{"resourceIds": []string{vc}, "propertyKeys": []string{"virtualDisk:scsi0:0|configuredGB", "virtualDisk|configuredGB"}})
	if err != nil {
		return err
	}
	fmt.Println("instanced property:", string(res.Body))

	r.relationships()
	return r.pageStability()
}

func (r *runner) relationships() {
	fmt.Println("== i: relationships")
	pr, err := r.c.do(http.MethodGet, "/api/resources?adapterKind=VMWARE&resourceKind=ClusterComputeResource", nil)
	if err != nil {
		fmt.Println(err)
		return
	}
	var cl resourcePage
	json.Unmarshal(pr.Body, &cl)
	for _, c := range cl.Resources {
		member := r.byProp("summary|parentCluster", func(v string) bool { return v == c.Key.Name })
		for _, t := range []struct {
			name, q string
			extra   obj
		}{
			{"all VMs", "pageSize=1000", obj{}},
			{"page 1 of 20", "page=1&pageSize=20", obj{}},
			{"pageSize 20000", "pageSize=20000", obj{}},
			{"state STARTED", "pageSize=1000", obj{"resourceState": []string{"STARTED"}}},
			{"powered on", "pageSize=1000", obj{"propertyConditions": conds("AND", cond(power, "EQ", "Powered On"))}},
			{"OR group", "pageSize=1000", obj{"propertyConditions": conds("OR", cond(power, "EQ", "Powered Off"), cond("config|hardware|numCpu", "GT", 4.0))}},
			{"regex", "pageSize=1000", obj{"regex": []string{"vc-.*"}}},
		} {
			res, err := r.post("/api/resources/bulk/relationships?"+t.q, obj{"relationshipType": "DESCENDANT", "resourceIds": []string{c.ID}, "resourceQuery": vm(t.extra)})
			if err != nil {
				fmt.Println(err)
				return
			}
			var v struct {
				PageInfo json.RawMessage `json:"pageInfo"`
				Rel      []struct {
					Resource resource `json:"resource"`
				} `json:"resourcesRelations"`
			}
			json.Unmarshal(res.Body, &v)
			got := set{}
			for _, x := range v.Rel {
				got[x.Resource.ID] = true
			}
			kinds := map[string]int{}
			for _, x := range v.Rel {
				kinds[x.Resource.Key.Kind]++
			}
			want := member
			on := r.byProp(power, func(v string) bool { return v == "Powered On" })
			big := or(r.byProp(power, func(v string) bool { return v == "Powered Off" }), r.where(func(id string) bool { return num(r.props[id]["config|hardware|numCpu"]) > 4 }))
			switch t.name {
			case "state STARTED":
				want = and(member, r.started())
			case "powered on":
				want = and(and(member, on), r.started())
			case "OR group":
				want = and(and(member, big), r.started())
			case "regex":
				want = and(member, r.byName("^vc-"))
			}
			fmt.Printf("%s %-15s HTTP %d %4dms got=%d kinds=%v pageInfo=%s | by parentCluster property=%d extra=%s missing=%s %s\n", c.Key.Name, t.name, res.Status, res.Elapsed.Milliseconds(), len(got), kinds, v.PageInfo, len(want), r.names(minus(got, want)), r.names(minus(want, got)), short(res.Body))
		}
	}
}

func num(s string) float64 {
	var f float64
	fmt.Sscan(strings.TrimSpace(s), &f)
	return f
}

func (r *runner) pageStability() error {
	fmt.Println("== j: do pages overlap?")
	seen, total := map[string]int{}, 0
	for p := 0; ; p++ {
		res, err := r.post(fmt.Sprintf("/api/resources/query?pageSize=500&page=%d", p), obj{})
		if err != nil {
			return err
		}
		var v resourcePage
		json.Unmarshal(res.Body, &v)
		for _, x := range v.Resources {
			seen[x.ID]++
		}
		total = v.PageInfo.Total
		if len(v.Resources) < 500 {
			break
		}
	}
	dup := 0
	for _, n := range seen {
		if n > 1 {
			dup++
		}
	}
	fmt.Printf("total=%d distinct=%d repeated=%d\n", total, len(seen), dup)
	return nil
}

func resourceIDs(b []byte) []string {
	var p resourcePage
	json.Unmarshal(b, &p)
	var ids []string
	for _, x := range p.Resources {
		ids = append(ids, x.ID)
	}
	return ids
}
