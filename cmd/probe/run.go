package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/prydin/ops-query/internal/ops"
)

type set map[string]bool

// loadWorkers bounds parallel requests against the lab.
const loadWorkers = 8

func and(a, b set) set {
	r := set{}
	for k := range a {
		if b[k] {
			r[k] = true
		}
	}
	return r
}

func or(a, b set) set {
	r := set{}
	for k := range a {
		r[k] = true
	}
	for k := range b {
		r[k] = true
	}
	return r
}

func minus(a, b set) set {
	r := set{}
	for k := range a {
		if !b[k] {
			r[k] = true
		}
	}
	return r
}

func equal(a, b set) bool { return len(a) == len(b) && len(minus(a, b)) == 0 }

type obj = map[string]any

type resource struct {
	ID     string `json:"identifier"`
	Health string `json:"resourceHealth"`
	Key    struct {
		Name    string `json:"name"`
		Kind    string `json:"resourceKindKey"`
		Adapter string `json:"adapterKindKey"`
	} `json:"resourceKey"`
	States []struct {
		State  string `json:"resourceState"`
		Status string `json:"resourceStatus"`
	} `json:"resourceStatusStates"`
}

type resourcePage struct {
	PageInfo struct {
		Total    int `json:"totalCount"`
		Page     int `json:"page"`
		PageSize int `json:"pageSize"`
	} `json:"pageInfo"`
	Resources []resource `json:"resourceList"`
}

// hyp is one possible meaning of a query and the result it predicts.
type hyp struct {
	name string
	want set
}

type evidence struct {
	Section string   `json:"section"`
	Label   string   `json:"label"`
	Body    any      `json:"body,omitempty"`
	Status  int      `json:"status"`
	Millis  int64    `json:"millis"`
	Count   int      `json:"count"`
	Matches []string `json:"matches,omitempty"`
	Note    string   `json:"note,omitempty"`
}

type runner struct {
	c     *Client
	vms   map[string]resource
	props map[string]map[string]string
	log   []evidence
	sec   string
}

func (r *runner) add(e evidence) {
	e.Section = r.sec
	r.log = append(r.log, e)
}

func (r *runner) post(path string, body any) (*Result, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	if err := checkReadOnly(http.MethodPost, path); err != nil {
		return nil, err
	}
	return r.c.do(http.MethodPost, path, b)
}

func short(b []byte) string {
	var e struct {
		Message  string `json:"message"`
		Failures []struct {
			M string `json:"failureMessage"`
		} `json:"validationFailures"`
	}
	json.Unmarshal(b, &e)
	for _, f := range e.Failures {
		e.Message += " / " + f.M
	}
	if len(e.Message) > 250 {
		e.Message = e.Message[:250]
	}
	return e.Message
}

// query runs a resource query and reports which hypotheses predict its result.
func (r *runner) query(label string, body obj, hyps ...hyp) set {
	res, err := r.post("/api/resources/query?pageSize=1000", body)
	if err != nil {
		r.add(evidence{Label: label, Body: body, Note: err.Error()})
		return nil
	}
	e := evidence{Label: label, Body: body, Status: res.Status, Millis: res.Elapsed.Milliseconds()}
	if res.Status != 200 {
		e.Note = short(res.Body)
		r.add(e)
		return nil
	}
	var p resourcePage
	if err := json.Unmarshal(res.Body, &p); err != nil {
		e.Note = err.Error()
	}
	got := set{}
	for _, x := range p.Resources {
		got[x.ID] = true
	}
	e.Count = p.PageInfo.Total
	for _, h := range hyps {
		if equal(got, h.want) {
			e.Matches = append(e.Matches, h.name)
		}
	}
	if len(hyps) > 0 && len(e.Matches) == 0 {
		var w []string
		for _, h := range hyps {
			w = append(w, fmt.Sprintf("%s=%d(+%d,-%d)", h.name, len(h.want), len(minus(got, h.want)), len(minus(h.want, got))))
		}
		e.Note = "NO MATCH, got " + r.names(got) + " predicted " + strings.Join(w, " ")
	}
	r.add(e)
	return got
}

func (r *runner) names(s set) string {
	var n []string
	for id := range s {
		n = append(n, r.vms[id].Key.Name)
	}
	sort.Strings(n)
	if len(n) > 6 {
		n = append(n[:6], "...")
	}
	return "{" + strings.Join(n, ",") + "}"
}

func (r *runner) where(f func(string) bool) set {
	s := set{}
	for id := range r.vms {
		if f(id) {
			s[id] = true
		}
	}
	return s
}

func (r *runner) byName(expr string) set {
	re := regexp.MustCompile(expr)
	return r.where(func(id string) bool { return re.MatchString(r.vms[id].Key.Name) })
}

func (r *runner) byProp(key string, f func(string) bool) set {
	return r.where(func(id string) bool { v, ok := r.props[id][key]; return ok && f(v) })
}

func vm(extra obj) obj {
	b := obj{"adapterKind": []string{"VMWARE"}, "resourceKind": []string{"VirtualMachine"}}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

func cond(key, op string, v any) obj {
	c := obj{"key": key, "operator": op}
	switch x := v.(type) {
	case string:
		c["stringValue"] = x
	case float64:
		c["doubleValue"] = x
	}
	return c
}

func conds(conj string, cs ...obj) obj { return obj{"conjunctionOperator": conj, "conditions": cs} }

func (r *runner) load() error {
	res, err := r.c.do(http.MethodGet, "/api/resources?adapterKind=VMWARE&resourceKind=VirtualMachine&pageSize=1000", nil)
	if err != nil {
		return err
	}
	var p resourcePage
	if err := json.Unmarshal(res.Body, &p); err != nil {
		return err
	}
	r.vms, r.props = map[string]resource{}, map[string]map[string]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var first error
	slots := make(chan struct{}, loadWorkers)
	for _, x := range p.Resources {
		r.vms[x.ID] = x
	}
	for _, x := range p.Resources {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			m, err := r.properties(x.ID)
			mu.Lock()
			defer mu.Unlock()
			if err != nil && first == nil {
				first = err
			}
			r.props[x.ID] = m
		}()
	}
	wg.Wait()
	return first
}

func (r *runner) properties(id string) (map[string]string, error) {
	res, err := r.c.do(http.MethodGet, "/api/resources/"+id+"/properties", nil)
	if err != nil {
		return nil, err
	}
	var pr struct {
		Property []struct{ Name, Value string } `json:"property"`
	}
	if err := json.Unmarshal(res.Body, &pr); err != nil {
		return nil, err
	}
	m := map[string]string{}
	for _, q := range pr.Property {
		m[q.Name] = q.Value
	}
	return m, nil
}

// started holds the VMs with at least one STARTED adapter instance. Property and
// stat conditions only ever return these.
func (r *runner) started() set {
	return r.where(func(id string) bool {
		for _, s := range r.vms[id].States {
			if s.State == "STARTED" {
				return true
			}
		}
		return false
	})
}

// run executes the resource query probes ("query"), the data probes ("data"),
// the detail probes ("edge"), or, with an empty name, query and data.
func run(which string) error {
	s, err := ops.LoadSession()
	if err != nil {
		return err
	}
	r := &runner{c: sessionClient(s)}
	if err := r.load(); err != nil {
		return err
	}
	fmt.Printf("%d VMs, %d started\n", len(r.vms), len(r.started()))
	switch which {
	case "data":
		return r.data()
	case "edge":
		return r.edge()
	}
	// Sections do not depend on each other. Each gets its own log.
	sections := []func(*runner){(*runner).combination, (*runner).missing, (*runner).names_, (*runner).values, (*runner).arrays}
	logs := make([][]evidence, len(sections))
	var wg sync.WaitGroup
	for i, f := range sections {
		wg.Add(1)
		go func() {
			defer wg.Done()
			child := &runner{c: r.c, vms: r.vms, props: r.props}
			f(child)
			logs[i] = child.log
		}()
	}
	wg.Wait()
	for _, l := range logs {
		r.log = append(r.log, l...)
	}
	r.paging() // alone, because it measures time
	for _, e := range r.log {
		fmt.Printf("%s | %-58s | %d %5dms n=%-4d %v %s\n", e.Section, e.Label, e.Status, e.Millis, e.Count, e.Matches, e.Note)
	}
	b, err := json.MarshalIndent(r.log, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll("local", 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join("local", "evidence.json"), b, 0o644); err != nil {
		return err
	}
	if which == "query" {
		return nil
	}
	return r.data()
}

const power = "summary|runtime|powerState"

func (r *runner) combination() {
	r.sec = "b"
	pa, pb := cond(power, "EQ", "Powered Off"), cond("config|hardware|numCpu", "GT", 4.0)
	sa, sb := cond("cpu|usage_average", "GT", 5.0), cond("mem|usage_average", "GT", 30.0)
	A := r.query("prop A: Powered Off", vm(obj{"propertyConditions": conds("AND", pa)}))
	B := r.query("prop B: numCpu > 4", vm(obj{"propertyConditions": conds("AND", pb)}))
	S := r.query("stat S: cpu usage > 5", vm(obj{"statConditions": conds("AND", sa)}))
	T := r.query("stat T: mem usage > 30", vm(obj{"statConditions": conds("AND", sb)}))
	r.query("prop A OR B", vm(obj{"propertyConditions": conds("OR", pa, pb)}), hyp{"union", or(A, B)})
	r.query("prop A AND B", vm(obj{"propertyConditions": conds("AND", pa, pb)}), hyp{"intersection", and(A, B)})
	r.query("stat S OR T", vm(obj{"statConditions": conds("OR", sa, sb)}), hyp{"union", or(S, T)})
	r.query("stat S AND T", vm(obj{"statConditions": conds("AND", sa, sb)}), hyp{"intersection", and(S, T)})
	for _, pc := range []string{"AND", "OR"} {
		for _, sc := range []string{"AND", "OR"} {
			f := map[string]func(a, b set) set{"AND": and, "OR": or}
			P, Q := f[pc](A, B), f[sc](S, T)
			r.query("prop "+pc+" with stat "+sc, vm(obj{"propertyConditions": conds(pc, pa, pb), "statConditions": conds(sc, sa, sb)}),
				hyp{"groups ANDed", and(P, Q)}, hyp{"groups ORed", or(P, Q)}, hyp{"stat ignored", P}, hyp{"prop ignored", Q})
		}
	}
	green := r.where(func(id string) bool { return r.vms[id].Health == "GREEN" })
	P := or(A, B)
	r.query("health GREEN with prop OR", vm(obj{"resourceHealth": []string{"GREEN"}, "propertyConditions": conds("OR", pa, pb)}),
		hyp{"ANDed", and(green, P)}, hyp{"ORed", or(green, P)})
	r.query("name vc with prop OR", vm(obj{"name": []string{"-01"}, "propertyConditions": conds("OR", pa, pb)}),
		hyp{"ANDed (name=substring)", and(r.byName("-01"), P)})
	r.query("regex .*-01 with health GREEN", vm(obj{"regex": []string{".*-01"}, "resourceHealth": []string{"GREEN"}}),
		hyp{"ANDed (full match)", and(r.byName("-01$"), green)}, hyp{"ANDed (find)", and(r.byName("-01"), green)})
	r.query("name vc-01 with regex runtime.*", vm(obj{"name": []string{"vc-01"}, "regex": []string{"runtime.*"}}),
		hyp{"ANDed", set{}}, hyp{"ORed", or(r.byName("vc-01"), r.byName("^runtime"))}, hyp{"name ignored", r.byName("^runtime")}, hyp{"regex ignored", r.byName("vc-01")})
	r.query("two condition groups sent as array", vm(obj{"propertyConditions": []obj{conds("OR", pa), conds("OR", pb)}}))
	r.query("nested condition group", vm(obj{"propertyConditions": conds("AND", pa, conds("OR", pa, pb))}))
}

func (r *runner) missing() {
	r.sec = "c"
	up := r.started()
	any := func(string) bool { return true }
	for _, k := range []string{power, "summary|folder", "config|policy_name", "virtualDisk:scsi0:1|storagePolicy|storagePolicyName", "virtualDisk:scsi0:5|isRDM"} {
		has := and(r.byProp(k, any), up)
		absent := minus(up, has)
		freq := map[string]int{}
		for id := range has {
			freq[r.props[id][k]]++
		}
		val, best := "", 0
		for v, n := range freq {
			if v != "" && (n > best || n == best && v < val) {
				val, best = v, n
			}
		}
		eq := and(r.byProp(k, func(v string) bool { return v == val }), up)
		sub := and(r.byProp(k, func(v string) bool { return strings.Contains(strings.ToLower(v), strings.ToLower(val)) }), up)
		empty := and(r.byProp(k, func(v string) bool { return v == "" }), up)
		tag := fmt.Sprintf("%s [of %d started: has %d, empty %d, absent %d] %q ", k, len(up), len(has), len(empty), len(absent), val)
		q := func(label, conj string, cs []obj, hs ...hyp) {
			r.query(tag+label, vm(obj{"propertyConditions": conds(conj, cs...)}), hs...)
		}
		q("EQ", "AND", []obj{cond(k, "EQ", val)}, hyp{"equal", eq})
		q("NOT_EQ", "AND", []obj{cond(k, "NOT_EQ", val)}, hyp{"absent excluded", minus(has, eq)}, hyp{"absent included", minus(up, eq)})
		q("NOT_CONTAINS", "AND", []obj{cond(k, "NOT_CONTAINS", val)}, hyp{"absent excluded", minus(has, sub)}, hyp{"absent included", minus(up, sub)})
		q("EXISTS", "AND", []obj{cond(k, "EXISTS", nil)}, hyp{"has property", has})
		q("NOT_EXISTS", "AND", []obj{cond(k, "NOT_EXISTS", nil)}, hyp{"absent", absent})
		q("EQ empty", "AND", []obj{cond(k, "EQ", "")}, hyp{"empty value only", empty}, hyp{"empty or absent", or(empty, absent)})
		q("NOT_EQ empty", "AND", []obj{cond(k, "NOT_EQ", "")}, hyp{"non-empty only", minus(has, empty)}, hyp{"non-empty or absent", minus(up, empty)})
		q("PromQL =\"\": EQ empty OR NOT_EXISTS", "OR", []obj{cond(k, "EQ", ""), cond(k, "NOT_EXISTS", nil)}, hyp{"empty or absent", or(empty, absent)})
		q("PromQL !=\"\": EXISTS AND NOT_EQ empty", "AND", []obj{cond(k, "EXISTS", nil), cond(k, "NOT_EQ", "")}, hyp{"non-empty only", minus(has, empty)})
	}
	// Numeric properties, compared as numbers and as strings.
	for _, k := range []string{"config|hardware|numCpu", "virtualDisk:scsi0:1|configuredGB"} {
		has := and(r.byProp(k, any), up)
		vals := map[string]int{}
		for id := range has {
			vals[r.props[id][k]]++
		}
		val, best := "", 0
		for v, n := range vals {
			if n > best || n == best && v < val {
				val, best = v, n
			}
		}
		num, _ := strconv.ParseFloat(val, 64)
		eq := and(r.byProp(k, func(v string) bool { return v == val }), up)
		tag := fmt.Sprintf("%s [numeric, of %d started: has %d] %s ", k, len(up), len(has), val)
		one := func(op string, v interface{}) obj { return vm(obj{"propertyConditions": conds("AND", cond(k, op, v))}) }
		r.query(tag+"EQ doubleValue", one("EQ", num), hyp{"equal", eq})
		r.query(tag+"NOT_EQ doubleValue", one("NOT_EQ", num), hyp{"absent excluded", minus(has, eq)}, hyp{"absent included", minus(up, eq)})
		r.query(tag+"EQ stringValue", one("EQ", val), hyp{"equal", eq}, hyp{"nothing", set{}})
		r.query(tag+"NOT_EQ stringValue", one("NOT_EQ", val), hyp{"only absent", minus(up, has)}, hyp{"absent included", minus(up, eq)}, hyp{"everything started", up})
	}
	// Do conditions really hide resources that are not STARTED?
	r.query("state NOT_EXISTING with powerState EXISTS", vm(obj{"resourceState": []string{"NOT_EXISTING"}, "propertyConditions": conds("AND", cond(power, "EXISTS", nil))}), hyp{"nothing", set{}})
	r.query("stat condition true for all: cpu >= 0", vm(obj{"statConditions": conds("AND", cond("cpu|usage_average", "GT_EQ", 0.0))}), hyp{"started", up})
	r.query("stat condition NOT_EXISTS on unknown key", vm(obj{"statConditions": conds("AND", cond("no|such", "NOT_EXISTS", nil))}), hyp{"started", up}, hyp{"everything", r.vms2set()}, hyp{"nothing", set{}})
}
func (r *runner) vms2set() set { return r.where(func(string) bool { return true }) }

func (r *runner) names_() {
	r.sec = "d"
	for _, n := range []string{"vc-01", "VC-01", "vc-0", "c-01", "vc-*", "vc-.*", "", "t-ubuntu-24"} {
		q := regexp.QuoteMeta(n)
		r.query("name "+strconv.Quote(n), vm(obj{"name": []string{n}}),
			hyp{"exact", r.byName("^" + q + "$")}, hyp{"exact, any case", r.byName("(?i)^" + q + "$")},
			hyp{"substring", r.byName(q)}, hyp{"substring, any case", r.byName("(?i)" + q)}, hyp{"nothing", set{}})
	}
	for _, n := range []string{"vc", "vc-0", "vc-.*", "VC-.*", "c-01", ".*c-01", "^vc-01$", "vc-0[12]", "vc-01|vc-02", "(vc|ops)-0.*", "(?i)VC-.*", "vc-\\d+", ".*", ".+", "^(?:vc-.*)$"} {
		r.query("regex "+strconv.Quote(n), vm(obj{"regex": []string{n}}),
			hyp{"full match", r.byName("^(?:" + n + ")$")}, hyp{"full match, any case", r.byName("(?i)^(?:" + n + ")$")},
			hyp{"find", r.byName(n)}, hyp{"find, any case", r.byName("(?i)" + n)}, hyp{"nothing", set{}})
	}
	r.query("regex negative lookahead (?!runtime).*", vm(obj{"regex": []string{"(?!runtime).*"}}), hyp{"complement of ^runtime", minus(r.vms2set(), r.byName("^runtime"))}, hyp{"everything", r.vms2set()})
	r.query("regex invalid: vc-(", vm(obj{"regex": []string{"vc-("}}))
}

func (parent *runner) values() {
	r := parent
	// Conditions only see started VMs, so predictions leave out the rest.
	r = &runner{c: parent.c, vms: map[string]resource{}, props: r.props, sec: "e"}
	defer func(p *runner) { p.log = r.log }(parent)
	for id := range parent.started() {
		r.vms[id] = parent.vms[id]
	}
	k := "summary|parentHost"
	has := r.byProp(k, func(string) bool { return true })
	val := ""
	for id := range has {
		if v := r.props[id][k]; v != "" && v != "none" && (val == "" || v < val) {
			val = v
		}
	}
	pc := func(key, op string, v any) obj { return vm(obj{"propertyConditions": conds("AND", cond(key, op, v))}) }
	eqf := func(key, v string) hyp { return hyp{"equal", r.byProp(key, func(x string) bool { return x == v })} }
	fold := func(key, v string) hyp {
		return hyp{"equal, any case", r.byProp(key, func(x string) bool { return strings.EqualFold(x, v) })}
	}
	sub := func(key, v string) hyp {
		return hyp{"contains", r.byProp(key, func(x string) bool { return strings.Contains(x, v) })}
	}
	subi := func(key, v string) hyp {
		return hyp{"contains, any case", r.byProp(key, func(x string) bool { return strings.Contains(strings.ToLower(x), strings.ToLower(v)) })}
	}
	none := hyp{"nothing", set{}}
	r.query("EQ as stored", pc(k, "EQ", val), eqf(k, val))
	r.query("EQ upper case", pc(k, "EQ", strings.ToUpper(val)), eqf(k, strings.ToUpper(val)), fold(k, val))
	mid := val[1 : len(val)-1]
	r.query("CONTAINS middle", pc(k, "CONTAINS", mid), sub(k, mid))
	r.query("CONTAINS middle, upper case", pc(k, "CONTAINS", strings.ToUpper(mid)), sub(k, strings.ToUpper(mid)), subi(k, mid))
	for _, w := range []string{"%", "_", "*", "?", ".*", "e%2", "."} {
		r.query("CONTAINS "+strconv.Quote(w), pc(k, "CONTAINS", w), sub(k, w), hyp{"wildcard: all with property", has}, none)
	}
	r.query("CONTAINS empty string", pc(k, "CONTAINS", ""), hyp{"all with property", has}, none)
	cpu := "config|hardware|numCpu"
	for _, v := range []string{"2", "2.0", "2.00"} {
		r.query("numeric property EQ string "+v, pc(cpu, "EQ", v), hyp{"numerically equal", r.byProp(cpu, func(x string) bool { return x == "2.0" })}, none)
	}
	r.query("numeric property CONTAINS \"2\"", pc(cpu, "CONTAINS", "2"), sub(cpu, "2"), none)
	r.query("string property EQ number", pc(k, "EQ", 2.0), none)
	r.query("boolean-like property EQ \"true\"", pc("summary|config|isTemplate", "EQ", "true"), eqf("summary|config|isTemplate", "true"))
	r.query("unknown property key EQ", pc("no|such|key", "EQ", "x"), none)
	r.query("unknown property key NOT_EQ", pc("no|such|key", "NOT_EQ", "x"), none, hyp{"everything", r.vms2set()})
	r.query("unknown property key NOT_EXISTS", pc("no|such|key", "NOT_EXISTS", nil), none, hyp{"everything", r.vms2set()})
	r.query("alternation as OR of EQ on one key", vm(obj{"propertyConditions": conds("OR", cond(power, "EQ", "Powered On"), cond(power, "EQ", "Powered Off"))}),
		hyp{"union", r.byProp(power, func(v string) bool { return v == "Powered On" || v == "Powered Off" })})
	for _, n := range []int{50, 200, 1000} {
		// The one real value goes last, so a silently cut list would show.
		var cs []obj
		for i := 1; i < n; i++ {
			cs = append(cs, cond(power, "EQ", fmt.Sprintf("nope-%d", i)))
		}
		cs = append(cs, cond(power, "EQ", "Powered On"))
		res, err := r.post("/api/resources/query?pageSize=1000", vm(obj{"propertyConditions": conds("OR", cs...)}))
		if err != nil {
			r.add(evidence{Label: fmt.Sprintf("OR of %d conditions", n), Note: err.Error()})
			continue
		}
		var p resourcePage
		json.Unmarshal(res.Body, &p)
		r.add(evidence{Label: fmt.Sprintf("OR of %d conditions", n), Status: res.Status, Millis: res.Elapsed.Milliseconds(), Count: p.PageInfo.Total, Note: short(res.Body)})
	}
}

func (r *runner) arrays() {
	r.sec = "f"
	// Health changes every cycle, so take a fresh snapshot.
	fresh := &runner{c: r.c}
	if err := fresh.load(); err != nil {
		r.add(evidence{Label: "refresh", Note: err.Error()})
		return
	}
	r.vms, r.props = fresh.vms, fresh.props
	h := func(xs ...string) set {
		return r.where(func(id string) bool {
			for _, x := range xs {
				if r.vms[id].Health == x {
					return true
				}
			}
			return false
		})
	}
	r.query("health [RED]", vm(obj{"resourceHealth": []string{"RED"}}), hyp{"red", h("RED")})
	r.query("health [RED,ORANGE]", vm(obj{"resourceHealth": []string{"RED", "ORANGE"}}), hyp{"OR", h("RED", "ORANGE")})
	r.query("health [GREY]", vm(obj{"resourceHealth": []string{"GREY"}}), hyp{"grey", h("GREY")})
	r.query("health [red] lower case", vm(obj{"resourceHealth": []string{"red"}}), hyp{"red", h("RED")})
	r.query("health [BOGUS]", vm(obj{"resourceHealth": []string{"BOGUS"}}))
	n := func(k string) int {
		g := r.query("kind ["+k+"]", obj{"adapterKind": []string{"VMWARE"}, "resourceKind": []string{k}})
		return len(g)
	}
	v, hs, cl := n("VirtualMachine"), n("HostSystem"), n("ClusterComputeResource")
	g := r.query("kind [VirtualMachine,HostSystem,ClusterComputeResource]", obj{"adapterKind": []string{"VMWARE"}, "resourceKind": []string{"VirtualMachine", "HostSystem", "ClusterComputeResource"}})
	r.add(evidence{Label: "kinds ORed?", Count: len(g), Note: fmt.Sprintf("%d+%d+%d=%d, equal=%v", v, hs, cl, v+hs+cl, len(g) == v+hs+cl)})
	r.query("kind [virtualmachine] lower case", obj{"adapterKind": []string{"VMWARE"}, "resourceKind": []string{"virtualmachine"}})
	r.query("kind [VirtualMachine] without adapterKind", obj{"resourceKind": []string{"VirtualMachine"}}, hyp{"same as VMWARE", r.vms2set()})
	r.query("kind [NoSuchKind]", obj{"resourceKind": []string{"NoSuchKind"}})
	r.query("name [vc-01,ops-01]", vm(obj{"name": []string{"vc-01", "ops-01"}}), hyp{"OR", r.byName("vc-01|ops-01")}, hyp{"first only", r.byName("vc-01")}, hyp{"last only", r.byName("ops-01")})
	r.query("name [ops-01,vc-01]", vm(obj{"name": []string{"ops-01", "vc-01"}}), hyp{"OR", r.byName("vc-01|ops-01")}, hyp{"first only", r.byName("ops-01")}, hyp{"last only", r.byName("vc-01")})
	r.query("regex [ops-.*,vc-.*]", vm(obj{"regex": []string{"ops-.*", "vc-.*"}}), hyp{"OR", r.byName("^(vc|ops)-")}, hyp{"first only", r.byName("^ops-")}, hyp{"last only", r.byName("^vc-")})
	ids := r.byName("^(vc|ops)-0")
	var list []string
	for id := range ids {
		list = append(list, id)
	}
	r.query("resourceId array", obj{"resourceId": list}, hyp{"OR", ids})
	r.query("resourceId array with prop condition", obj{"resourceId": list, "propertyConditions": conds("AND", cond(power, "EQ", "Powered On"))}, hyp{"ANDed", and(ids, r.byProp(power, func(v string) bool { return v == "Powered On" }))})
	r.query("health GREY with state NOT_EXISTING", vm(obj{"resourceHealth": []string{"GREY"}, "resourceState": []string{"NOT_EXISTING"}}), hyp{"nothing", set{}}, hyp{"grey", h("GREY")})
	r.query("health all five", vm(obj{"resourceHealth": []string{"GREEN", "YELLOW", "ORANGE", "RED", "GREY"}}), hyp{"started", r.started()}, hyp{"everything", r.vms2set()})
	r.query("resourceTag unknown", vm(obj{"resourceTag": []obj{{"category": "no", "name": "no"}}}), hyp{"nothing", set{}}, hyp{"ignored", r.vms2set()})
	r.query("regex [vc-.*,ops-.*]", vm(obj{"regex": []string{"vc-.*", "ops-.*"}}), hyp{"OR", r.byName("^(vc|ops)-")}, hyp{"first only", r.byName("^vc-")}, hyp{"last only", r.byName("^ops-")})
	st := func(x string) set {
		return r.where(func(id string) bool {
			for _, s := range r.vms[id].States {
				if s.State == x {
					return true
				}
			}
			return false
		})
	}
	r.query("resourceState [STARTED]", vm(obj{"resourceState": []string{"STARTED"}}), hyp{"any adapter instance started", st("STARTED")})
	r.query("resourceState [NOT_EXISTING]", vm(obj{"resourceState": []string{"NOT_EXISTING"}}), hyp{"not existing", st("NOT_EXISTING")})
}

func (r *runner) paging() {
	r.sec = "j"
	for _, q := range []string{"pageSize=1000", "pageSize=1001", "pageSize=5000", "pageSize=10000", "pageSize=10001", "pageSize=100000", "pageSize=0", "pageSize=-1", "", "page=1&pageSize=1000", "page=9999&pageSize=1000"} {
		res, err := r.post("/api/resources/query?"+q, obj{})
		if err != nil {
			r.add(evidence{Label: q, Note: err.Error()})
			continue
		}
		var p resourcePage
		json.Unmarshal(res.Body, &p)
		r.add(evidence{Label: "all resources, " + q, Status: res.Status, Millis: res.Elapsed.Milliseconds(), Count: len(p.Resources),
			Note: fmt.Sprintf("pageInfo total=%d page=%d pageSize=%d %s", p.PageInfo.Total, p.PageInfo.Page, p.PageInfo.PageSize, short(res.Body))})
	}
}
