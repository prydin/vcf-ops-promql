package main

import (
	"fmt"
	"time"
)

// edge settles details that the wider probes left open.
func (r *runner) edge() error {
	r.sec = "k"
	r.query(`regex \Q...\E for an exact name`, vm(obj{"regex": []string{`\QSupervisorControlPlaneVM (1)\E`}}), hyp{"exact", r.byName(`^SupervisorControlPlaneVM \(1\)$`)})
	r.query("regex escaped like Go QuoteMeta", vm(obj{"regex": []string{`SupervisorControlPlaneVM \(1\)`}}), hyp{"exact", r.byName(`^SupervisorControlPlaneVM \(1\)$`)})
	r.query("name=~.*-01 and name!~vc.* in one regex", vm(obj{"regex": []string{`(?=(?:.*-01)$)(?!(?:vc.*)$).*`}}), hyp{"both", minus(r.byName("-01$"), r.byName("^vc"))})
	r.query("name!=vc-01 as lookahead", vm(obj{"regex": []string{`(?!(?:vc-01)$).*`}}), hyp{"complement", minus(r.vms2set(), r.byName("^vc-01$"))})
	up := r.started()
	cpu := "config|hardware|numCpu"
	r.query("numCpu=\"2\" as string OR number", vm(obj{"propertyConditions": conds("OR", cond(cpu, "EQ", "2"), cond(cpu, "EQ", 2.0))}), hyp{"numerically equal", and(up, r.byProp(cpu, func(v string) bool { return v == "2.0" }))})
	pv := r.where(func(id string) bool { return r.props[id][power] == "Powered On" })
	r.query("NOT_EQ upper case value", vm(obj{"propertyConditions": conds("AND", cond(power, "NOT_EQ", "POWERED ON"))}), hyp{"case ignored", minus(up, pv)}, hyp{"case respected", up})
	for _, e := range r.log {
		fmt.Printf("%s | %-45s | %d n=%-3d %v %s\n", e.Section, e.Label, e.Status, e.Count, e.Matches, e.Note)
	}

	vc := ""
	for id := range r.byName("^vc-01$") {
		vc = id
	}
	key := []string{"cpu|usage_average"}
	now := time.Now().UTC()
	from := now.Add(-26 * time.Hour)
	_, raw := r.stats(obj{"resourceId": []string{vc}, "statKey": key, "begin": from.UnixMilli(), "end": now.UnixMilli()})
	if len(raw.Values) == 0 {
		return fmt.Errorf("no raw samples")
	}
	rs := raw.Values[0].List.Stat[0]
	avg := func(a, b int64) (float64, int) { // (a, b]
		s, n := 0.0, 0
		for i, t := range rs.Timestamps {
			if t > a && t <= b {
				s, n = s+rs.Data[i], n+1
			}
		}
		return s / float64(max(n, 1)), n
	}
	// Two neighbouring hours without a collection gap.
	var h time.Time
	for t := now.Truncate(time.Hour).Add(-2 * time.Hour); t.After(from.Add(time.Hour)); t = t.Add(-time.Hour) {
		_, a := avg(t.UnixMilli()-1, t.Add(time.Hour).UnixMilli()-1)
		_, b := avg(t.Add(time.Hour).UnixMilli()-1, t.Add(2*time.Hour).UnixMilli()-1)
		if a >= 11 && b >= 11 {
			h = t
			break
		}
	}
	if h.IsZero() {
		return fmt.Errorf("no two complete hours found")
	}
	b, e := h.Add(37*time.Minute+20*time.Second), h.Add(97*time.Minute+20*time.Second)
	fmt.Println("begin", b.Format("15:04:05"), "end", e.Format("15:04:05"), "in hours starting", h.Format("01-02 15:04"))
	for _, c := range []struct {
		agg, unit string
		n         int
	}{{"AVG", "HOURS", 1}, {"AVG", "HOURS", 2}, {"AVG", "MINUTES", 5}, {"AVG", "MINUTES", 7}, {"AVG", "MINUTES", 60}, {"AVG", "DAYS", 1}, {"MAX", "HOURS", 1}, {"LATEST", "HOURS", 1}, {"COUNT", "HOURS", 1}, {"SUM", "HOURS", 1}} {
		res, s := r.stats(obj{"resourceId": []string{vc}, "statKey": key, "begin": b.UnixMilli(), "end": e.UnixMilli(), "rollUpType": c.agg, "intervalType": c.unit, "intervalQuantifier": c.n})
		fmt.Printf("-- %s %d %s HTTP %d %s\n", c.agg, c.n, c.unit, res.Status, short(res.Body))
		if len(s.Values) == 0 {
			continue
		}
		x := s.Values[0].List.Stat[0]
		w := (time.Duration(c.n) * map[string]time.Duration{"HOURS": time.Hour, "MINUTES": time.Minute, "DAYS": 24 * time.Hour}[c.unit]).Milliseconds()
		for i, t := range x.Timestamps {
			if i > 2 && i < len(x.Timestamps)-1 {
				continue
			}
			full, fn := avg(t-w, t)
			clip, cn := avg(max(t-w, b.UnixMilli()-1), min(t, e.UnixMilli()))
			fmt.Printf("   stamp %s value=%.4f | whole bucket avg %.4f (n=%d) | clipped to range avg %.4f (n=%d)\n", hhmmss(t), x.Data[i], full, fn, clip, cn)
		}
	}

	// Exact batch limit.
	pr, err := r.c.do("GET", "/api/resources?resourceState=STARTED&pageSize=1001", nil)
	if err != nil {
		return err
	}
	ids := resourceIDs(pr.Body)
	for _, n := range []int{1000, 1001} {
		if n > len(ids) {
			break
		}
		res, s := r.stats(obj{"resourceId": ids[:n], "statKey": []string{"System Attributes|health"}, "begin": now.Add(-10 * time.Minute).UnixMilli(), "end": now.UnixMilli()})
		fmt.Printf("stats/query with %d ids: HTTP %d, %d back %s\n", n, res.Status, len(s.Values), res.Body[:min(len(res.Body), 260)])
	}
	return nil
}
