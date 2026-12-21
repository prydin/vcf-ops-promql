// Package fakeops imitates the parts of the Ops API that opsql uses, with a
// large made-up inventory and samples that are computed on the fly. It behaves
// as docs/phase0-findings.md describes, including the delays if asked to.
package fakeops

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Interval is the time between two samples.
const Interval = 5 * time.Minute

// Config describes the inventory.
type Config struct {
	VMs      int
	Hosts    int
	Clusters int
	Delays   bool // answer as slowly as the lab did
	Workers  int  // calls served at a time with Delays, default 8
	Now      func() time.Time
	// Users that can sign in. Without any, every token works.
	Users map[string]User
}

// User is an account that sees only the given kinds, or all without any.
type User struct {
	Password string
	Source   string
	Kinds    []string
}

type resource struct {
	id, name, kind, cluster, power string
	parent                         *resource // VM, host, cluster
	tags                           []tag
	phase                          int64 // ms between the round time and the sample
	seed                           uint64
}

type tag struct {
	Category string `json:"category"`
	Name     string `json:"name"`
}

// Server is an http.Handler.
type Server struct {
	cfg     Config
	all     []*resource
	byID    map[string]*resource
	workers chan struct{}
	Rollups atomic.Int64 // calls that asked for a roll-up
	Logins  atomic.Int64 // attempts to sign in

	mu     sync.Mutex
	users  map[string]User
	tokens map[string]string // token -> user name
}

// Keys has the stat keys of every kind.
var Keys = map[string][]string{
	"VirtualMachine":         {"cpu|usage_average", "cpu|readyPct", "mem|usage_average", "disk|usage_average", "net|usage_average", "sys|uptime_latest"},
	"HostSystem":             {"cpu|usage_average", "mem|usage_average", "net|usage_average"},
	"ClusterComputeResource": {"cpu|usage_average", "mem|usage_average"},
}

// disks are the instances of virtualDisk|numberReadAveraged_average on every VM.
var disks = []string{"virtualDisk:Aggregate of all instances|numberReadAveraged_average", "virtualDisk:scsi0:0|numberReadAveraged_average", "virtualDisk:scsi0:1|numberReadAveraged_average"}

// Samples come from this pool, so that formatting them costs nothing.
const poolSize = 1 << 14

var (
	pool     [poolSize]float64
	poolText [poolSize]string
)

func init() {
	r := rand.New(rand.NewPCG(1, 2))
	for i := range pool {
		pool[i] = float64(float32(r.Float64() * 100)) // as Ops, which stores 32 bits
		poolText[i] = strconv.FormatFloat(pool[i], 'g', -1, 64)
	}
}

// New builds the inventory. The same config always gives the same data.
func New(c Config) *Server {
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Workers <= 0 {
		c.Workers = 8
	}
	s := &Server{cfg: c, byID: map[string]*resource{}, workers: make(chan struct{}, c.Workers), users: map[string]User{}, tokens: map[string]string{}}
	maps.Copy(s.users, c.Users)
	add := func(kind, prefix string, n int) {
		for i := range n {
			r := &resource{kind: kind, name: fmt.Sprintf("%s-%05d", prefix, i), power: "Powered On"}
			r.seed = hash(r.name)
			r.id = fmt.Sprintf("%08x-0000-4000-8000-%012x", uint32(r.seed), i|len(s.all)<<20)
			r.phase = int64(r.seed>>8%50_000) + 5_001 // never on a round minute
			if kind != "ClusterComputeResource" {
				r.cluster = fmt.Sprintf("cl-%03d", i%max(1, c.Clusters))
			}
			switch {
			case kind == "VirtualMachine" && i%3 == 0:
				r.tags = []tag{{"Env", "prod"}}
			case kind == "VirtualMachine" && i%3 == 1:
				r.tags = []tag{{"Env", "test"}, {"Env", "dev"}, {"Owner Team", "Blue"}}
			}
			if kind == "VirtualMachine" && i%10 == 9 {
				r.power = "Powered Off"
			}
			s.all = append(s.all, r)
			s.byID[r.id] = r
		}
	}
	add("VirtualMachine", "vm", c.VMs)
	add("HostSystem", "esx", c.Hosts)
	add("ClusterComputeResource", "cl", c.Clusters)
	for i, r := range s.all {
		switch hosts := s.all[c.VMs : c.VMs+c.Hosts]; {
		case r.kind == "VirtualMachine" && c.Hosts > 0:
			r.parent = hosts[i%c.Hosts]
			r.cluster = r.parent.cluster
		case r.kind == "HostSystem" && c.Clusters > 0:
			r.parent = s.all[c.VMs+c.Hosts+(i-c.VMs)%c.Clusters]
		}
	}
	return s
}

func hash(s string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(s))
	return h.Sum64()
}

func (r *resource) props() map[string]string {
	p := map[string]string{}
	if r.cluster != "" {
		p["summary|parentCluster"] = r.cluster
	}
	if r.kind == "VirtualMachine" {
		p["summary|runtime|powerState"] = r.power
		p["summary|tagJson"] = "none"
		if len(r.tags) > 0 {
			b, _ := json.Marshal(r.tags)
			p["summary|tagJson"] = string(b)
		}
	}
	return p
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Delays {
		s.workers <- struct{}{}
		defer func() { <-s.workers }()
	}
	begun := time.Now()
	kinds, done := s.authenticate(w, r)
	if done {
		return
	}
	out, delay, err := s.answer(r, kinds)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"message": err.Error()})
		return
	}
	if s.cfg.Delays {
		time.Sleep(delay - time.Since(begun))
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(out)
}

type request struct {
	AdapterKind, ResourceKind, ResourceID, ResourceState, ResourceHealth, Regex []string
	ResourceTag                                                                 []tag
	PropertyConditions                                                          *struct {
		ConjunctionOperator string
		Conditions          []struct{ Key, Operator, StringValue string }
	}
	ResourceIDs, PropertyKeys, StatKey []string
	RelationshipType                   string
	ResourceQuery                      *request
	Begin, End                         int64
	RollUpType, IntervalType           string
	IntervalQuantifier                 int64
	visible                            []string // kinds, all if empty
}

// SetUser changes or adds an account. Its tokens stay valid, as in Ops.
func (s *Server) SetUser(name string, u User) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.users[name] = u
}

// Revoke makes all tokens invalid.
func (s *Server) Revoke() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.tokens)
}

// authenticate returns the kinds that the caller may see, or true if it has
// answered already.
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.users) == 0 {
		return nil, false
	}
	deny := func() ([]string, bool) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"message":"The provided username/password or token is not valid."}`)
		return nil, true
	}
	if r.URL.Path == "/suite-api/api/auth/token/acquire" {
		n := s.Logins.Add(1)
		var in struct{ Username, Password, AuthSource string }
		json.NewDecoder(r.Body).Decode(&in)
		u, ok := s.users[in.Username]
		if !ok || u.Password != in.Password || u.Source != in.AuthSource {
			return deny()
		}
		token := fmt.Sprintf("token-%d", n)
		s.tokens[token] = in.Username
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"token": token, "validity": s.cfg.Now().Add(6 * time.Hour).UnixMilli()})
		return nil, true
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "OpsToken ")
	name, ok := s.tokens[token]
	if !ok {
		return deny()
	}
	return s.users[name].Kinds, false
}

func (s *Server) answer(r *http.Request, kinds []string) ([]byte, time.Duration, error) {
	path := strings.TrimPrefix(r.URL.Path, "/suite-api/api/")
	var in request
	if r.Method == http.MethodPost {
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			return nil, 0, err
		}
	}
	in.visible = kinds
	if in.ResourceQuery != nil {
		in.ResourceQuery.visible = kinds
	}
	switch path {
	case "resources/query":
		return s.query(r, &in)
	case "resources/bulk/relationships":
		return s.related(r, &in)
	case "resources/properties/latest/query":
		return s.properties(&in)
	case "resources/stats/query":
		return s.stats(&in, false)
	case "resources/stats/latest/query":
		return s.stats(&in, true)
	}
	if kind, ok := strings.CutPrefix(path, "adapterkinds/VMWARE/resourcekinds/"); ok {
		kind = strings.TrimSuffix(kind, "/statkeys")
		attrs := []map[string]string{}
		for _, k := range append([]string{"virtualDisk|numberReadAveraged_average"}, Keys[kind]...) {
			attrs = append(attrs, map[string]string{"key": k, "name": k, "dataType2": "FLOAT"})
		}
		b, err := json.Marshal(map[string]any{"resourceTypeAttributes": attrs})
		return b, 20 * time.Millisecond, err
	}
	return nil, 0, fmt.Errorf("fakeops does not have %s", path)
}

// related answers with the relatives that match the nested query. The ids come
// in the field that queries of properties use as well.
func (s *Server) related(r *http.Request, in *request) ([]byte, time.Duration, error) {
	ids := map[string]bool{}
	for _, id := range in.ResourceIDs {
		if s.byID[id] == nil {
			return nil, 0, fmt.Errorf("the resource %s was not found", id)
		}
		ids[id] = true
	}
	if len(ids) == 0 {
		return nil, 0, fmt.Errorf("resourceIds may not be empty")
	}
	found := map[*resource]bool{}
	for _, x := range s.all {
		for up, level := x.parent, 1; up != nil; up, level = up.parent, level+1 {
			switch t := in.RelationshipType; {
			case ids[up.id] && (t == "DESCENDANT" || t == "CHILD" && level == 1):
				found[x] = true
			case ids[x.id] && (t == "ANCESTOR" || t == "PARENT" && level == 1):
				found[up] = true
			}
		}
	}
	return s.list(r, in.ResourceQuery, func(x *resource) bool { return found[x] }, "resourcesRelations")
}

func (s *Server) query(r *http.Request, in *request) ([]byte, time.Duration, error) {
	return s.list(r, in, func(*resource) bool { return true }, "resourceList")
}

func (s *Server) list(r *http.Request, in *request, also func(*resource) bool, field string) ([]byte, time.Duration, error) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	size, _ := strconv.Atoi(r.URL.Query().Get("pageSize"))
	if size <= 0 {
		size = 1000
	}
	size = min(size, 10000)
	var name *regexp.Regexp
	if len(in.Regex) > 0 {
		// Lookaheads do not exist in Go. opsql checks names again anyway.
		name, _ = regexp.Compile("^(?:" + in.Regex[0] + ")$")
	}
	has := func(list []string, v string) bool { return len(list) == 0 || slices.Contains(list, v) }
	var found []*resource
	for _, x := range s.all {
		if has(in.visible, x.kind) && has(in.AdapterKind, "VMWARE") && has(in.ResourceKind, x.kind) && has(in.ResourceID, x.id) &&
			has(in.ResourceState, "STARTED") && has(in.ResourceHealth, "GREEN") && tagged(in, x) && also(x) &&
			(name == nil || name.MatchString(x.name)) && matches(in, x) {
			found = append(found, x)
		}
	}
	part := found[min(page*size, len(found)):min((page+1)*size, len(found))]
	b := []byte(fmt.Sprintf(`{"pageInfo":{"totalCount":%d,"page":%d,"pageSize":%d},%q:[`, len(found), page, size, field))
	for i, x := range part {
		if i > 0 {
			b = append(b, ',')
		}
		if field == "resourcesRelations" {
			b = append(b, `{"resource":`...)
		}
		// The padding is as large as the fields that opsql does not read.
		b = fmt.Appendf(b, `{"identifier":%q,"resourceKey":{"name":%q,"adapterKindKey":"VMWARE","resourceKindKey":%q},"resourceHealth":"GREEN","resourceStatusStates":[{"resourceState":"STARTED"}],"links":%q}`,
			x.id, x.name, x.kind, padding)
		if field == "resourcesRelations" {
			b = append(b, '}')
		}
	}
	return append(b, "]}"...), 30*time.Millisecond + time.Duration(len(part))*400*time.Microsecond, nil
}

var padding = strings.Repeat("x", 1900)

// tagged ANDs the tags and ignores case, as Ops does.
func tagged(in *request, x *resource) bool {
	for _, want := range in.ResourceTag {
		if !slices.ContainsFunc(x.tags, func(t tag) bool {
			return strings.EqualFold(t.Category, want.Category) && (want.Name == "" || strings.EqualFold(t.Name, want.Name))
		}) {
			return false
		}
	}
	return true
}

func matches(in *request, x *resource) bool {
	c := in.PropertyConditions
	if c == nil {
		return true
	}
	p := x.props()
	for _, k := range c.Conditions {
		v, ok := p[k.Key]
		if k.Operator == "EQ" {
			ok = ok && strings.EqualFold(v, k.StringValue)
		}
		if ok == (c.ConjunctionOperator == "OR") {
			return ok
		}
	}
	return c.ConjunctionOperator != "OR"
}

func (s *Server) properties(in *request) ([]byte, time.Duration, error) {
	type content struct {
		Key    string   `json:"statKey"`
		Values []string `json:"values"`
	}
	values := []any{}
	for _, id := range in.ResourceIDs {
		x := s.byID[id]
		if x == nil {
			continue
		}
		var cs []content
		for k, v := range x.props() {
			if slices.Contains(in.PropertyKeys, k) {
				cs = append(cs, content{k, []string{v}})
			}
		}
		if len(cs) > 0 {
			values = append(values, map[string]any{"resourceId": id, "property-contents": map[string]any{"property-content": cs}})
		}
	}
	b, err := json.Marshal(map[string]any{"values": values})
	return b, 10*time.Millisecond + time.Duration(len(in.ResourceIDs))*20*time.Microsecond, err
}

// index of the sample in the pool. Every VM misses some samples.
func (r *resource) at(key uint64, slot int64) (int, bool) {
	h := (r.seed ^ key ^ uint64(slot)*0x9E3779B97F4A7C15) * 0xFF51AFD7ED558CCD
	h ^= h >> 32
	return int(h % poolSize), h>>20%97 != 0
}

func (s *Server) stats(in *request, latest bool) ([]byte, time.Duration, error) {
	if len(in.ResourceID) > 1000 {
		return nil, 0, fmt.Errorf("more than 1000 resources")
	}
	step := Interval.Milliseconds()
	now := s.cfg.Now().UnixMilli()
	rolled := in.RollUpType != "" || in.IntervalType != ""
	width := in.IntervalQuantifier * time.Minute.Milliseconds()
	if rolled {
		s.Rollups.Add(1)
		if in.IntervalType != "MINUTES" || width <= 0 {
			return nil, 0, fmt.Errorf("fakeops only has MINUTES")
		}
		in.Begin -= in.Begin % time.Minute.Milliseconds()
	}
	in.End = min(in.End, now)
	var b, ts, data []byte
	scanned, returned := 0, 0
	b = append(b, `{"values":[`...)
	firstRes := true
	for _, id := range in.ResourceID {
		x := s.byID[id]
		if x == nil {
			continue
		}
		firstStat := true
		for _, key := range x.keys(in.StatKey) {
			kh := hash(key)
			ts, data = ts[:0], data[:0]
			emit := func(t int64, v string) {
				ts = append(strconv.AppendInt(ts, t, 10), ',')
				data = append(append(data, v...), ',')
				returned++
			}
			switch {
			case latest:
				for slot := (now - x.phase) / step; slot > 0; slot-- {
					if i, ok := x.at(kh, slot); ok {
						emit(slot*step+x.phase, poolText[i])
						break
					}
				}
			default:
				var bucket int64
				var n, sum, lo, hi float64
				flush := func() {
					if n > 0 {
						v := map[string]float64{"AVG": sum / n, "SUM": sum, "COUNT": n, "MIN": lo, "MAX": hi}[in.RollUpType]
						emit(in.Begin+(bucket+1)*width-1, strconv.FormatFloat(v, 'g', -1, 64))
					}
					n, sum, lo, hi = 0, 0, math.Inf(1), math.Inf(-1)
				}
				lo, hi = math.Inf(1), math.Inf(-1)
				for slot := (in.Begin - x.phase + step - 1) / step; slot*step+x.phase <= in.End; slot++ {
					scanned++
					i, ok := x.at(kh, slot)
					if !ok {
						continue
					}
					t := slot*step + x.phase
					if !rolled {
						emit(t, poolText[i])
						continue
					}
					if k := (t - in.Begin) / width; k != bucket {
						flush()
						bucket = k
					}
					n, sum, lo, hi = n+1, sum+pool[i], min(lo, pool[i]), max(hi, pool[i])
				}
				if rolled {
					flush()
				}
			}
			if len(ts) == 0 {
				continue
			}
			if firstStat {
				if !firstRes {
					b = append(b, ',')
				}
				b = fmt.Appendf(b, `{"resourceId":%q,"stat-list":{"stat":[`, id)
				firstRes, firstStat = false, false
			} else {
				b = append(b, ',')
			}
			b = append(append(b, `{"timestamps":[`...), ts[:len(ts)-1]...)
			b = fmt.Appendf(b, `],"statKey":{"key":%q},"data":[`, key)
			b = append(append(b, data[:len(data)-1]...), "]}"...)
		}
		if !firstStat {
			b = append(b, "]}}"...)
		}
	}
	b = append(b, "]}"...)
	// Measured in the lab, see docs/phase3-performance.md.
	perID := 550 * time.Microsecond
	if rolled {
		perID = 250 * time.Microsecond
	}
	d := 20*time.Millisecond + time.Duration(len(in.ResourceID))*perID +
		time.Duration(returned)*2100*time.Nanosecond + time.Duration(scanned)*100*time.Nanosecond
	return b, d, nil
}

// keys returns the full keys to answer with. Powered-off VMs have no samples.
func (r *resource) keys(asked []string) []string {
	if r.power != "Powered On" {
		return nil
	}
	all := Keys[r.kind]
	if r.kind == "VirtualMachine" {
		all = append(slices.Clone(all), disks...)
	}
	if len(asked) == 0 {
		return all
	}
	var out []string
	for _, k := range all {
		if slices.Contains(asked, k) || strings.HasPrefix(k, "virtualDisk:") && slices.Contains(asked, "virtualDisk|numberReadAveraged_average") {
			out = append(out, k)
		}
	}
	return out
}
