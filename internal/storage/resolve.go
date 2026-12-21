package storage

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/prydin/ops-query/internal/ops"
	"golang.org/x/sync/errgroup"
)

const (
	resourceTTL = time.Minute
	propertyTTL = 5 * time.Minute
	keyTTL      = 10 * time.Minute

	maxNameKinds = 20    // resource kinds to look through for a metric name pattern
	maxNames     = 200   // metric names a pattern may match
	maxSeries    = 50000 // resources times metric names
)

var (
	errPropertyScope = errors.New("properties are only available for started resources: others have no property labels, and property matchers leave them out")
	errTotals        = errors.New(`some metrics have both a total and its instances, so adding them up counts twice: add instance="" or instance!="` + total + `"`)
)

// target is a resource that a selector matches, with the labels that all its
// series share.
type target struct {
	ops.Resource
	labels labels.Labels
}

func (t target) kind() [2]string { return [2]string{t.Key.AdapterKind, t.Key.ResourceKind} }

func ids(ts []target) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.ID
	}
	return out
}

func byKind(ts []target) map[[2]string][]target {
	m := map[[2]string][]target{}
	for _, t := range ts {
		m[t.kind()] = append(m[t.kind()], t)
	}
	return m
}

type found struct {
	list []ops.Resource
	more bool
}

// find runs a resource query. With partial, it returns the first resources
// instead of failing when there are too many.
func (q *Queryable) find(ctx context.Context, rq ops.ResourceQuery, partial bool) (found, error) {
	key, err := json.Marshal(rq)
	if err != nil {
		return found{}, err
	}
	account, err := q.Client.Account(ctx)
	if err != nil {
		return found{}, err
	}
	return q.resources.get(ctx, fmt.Sprint(account, partial, string(key)), cmp.Or(q.ResourceTTL, resourceTTL), q.seen("resources"), func(ctx context.Context) (f found, err error) {
		if partial {
			f.list, f.more, err = q.Client.FirstResources(ctx, rq, q.MaxResources)
		} else {
			f.list, err = q.Client.QueryResources(ctx, rq, q.MaxResources)
		}
		return f, err
	})
}

// latestProperties caches Client.LatestProperties.
func (q *Queryable) latestProperties(ctx context.Context, ids, keys []string) (map[string]map[string]string, error) {
	account, err := q.Client.Account(ctx)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	for _, s := range slices.Concat(ids, []string{""}, keys) {
		io.WriteString(h, s+"\x00")
	}
	return q.properties.get(ctx, account+string(h.Sum(nil)), cmp.Or(q.PropertyTTL, propertyTTL), q.seen("properties"), func(ctx context.Context) (map[string]map[string]string, error) {
		return q.Client.LatestProperties(ctx, ids, keys)
	})
}

// resourceLabel returns the value of a label that comes with the resource.
func resourceLabel(r ops.Resource, name string) string {
	switch name {
	case labelResourceID:
		return r.ID
	case labelResourceName:
		return r.Key.Name
	case labelAdapterKind:
		return r.Key.AdapterKind
	case labelResourceKind:
		return r.Key.ResourceKind
	case labelState:
		return stateLabel(r)
	case labelHealth:
		return r.Health
	}
	return ""
}

// resolve returns the resources that match, checked against all matchers but
// those on the metric name and instance. Properties in attach become labels.
func (q *Queryable) resolve(ctx context.Context, p *plan, attach []string, partial bool, warn *annotations.Annotations) ([]target, error) {
	own := []string{labelResourceID, labelResourceName, labelAdapterKind, labelResourceKind, labelState}
	if slices.Contains(attach, labelHealth) || slices.ContainsFunc(p.Resource, func(m *labels.Matcher) bool { return m.Name == labelHealth }) {
		own = append(own, labelHealth)
	}
	props := map[string]bool{}
	for _, n := range attach {
		if isProperty(n) {
			props[n] = true
		}
	}
	for _, m := range p.Property {
		props[m.Name] = true
	}

	f, err := q.candidates(ctx, p, partial, warn)
	if err != nil {
		return nil, err
	}
	if f.more {
		warn.Add(fmt.Errorf("only the first %d resources were looked at: add matchers, e.g. on resource_kind", len(f.list)))
	}
	var out []target
	unstarted := p.Unstarted && len(p.Property) > 0
	for _, r := range f.list {
		if !matchAll(p.Resource, func(n string) string { return resourceLabel(r, n) }) {
			continue
		}
		b := labels.NewBuilder(labels.EmptyLabels())
		for _, n := range own {
			b.Set(n, resourceLabel(r, n))
		}
		t := target{Resource: r, labels: b.Labels()}
		unstarted = unstarted || t.labels.Get(labelState) != stateStarted
		out = append(out, t)
	}
	if len(props) == 0 {
		return out, nil
	}
	if unstarted {
		warn.Add(errPropertyScope)
	}
	values, err := q.latestLabels(ctx, ids(out), slices.Sorted(maps.Keys(props)))
	if err != nil {
		return nil, err
	}
	kept := out[:0]
	for _, t := range out {
		if len(p.Property) > 0 && (t.labels.Get(labelState) != stateStarted ||
			!matchAll(p.Property, func(k string) string { return values[t.ID][k] })) {
			continue
		}
		b := labels.NewBuilder(t.labels)
		for k, v := range values[t.ID] {
			b.Set(k, v)
		}
		t.labels = b.Labels()
		kept = append(kept, t)
	}
	return kept, nil
}

// statKeys returns the stat keys to ask for, without instances. A name given
// with = may also be a full key with its instance.
func (q *Queryable) statKeys(ctx context.Context, p *plan, targets []target) ([]string, error) {
	if p.StatKey != "" {
		return []string{p.StatKey}, nil
	}
	kinds := byKind(targets)
	if len(kinds) > maxNameKinds {
		return nil, fmt.Errorf("a metric name pattern can search %d resource kinds, but the selector matches %d: add a resource_kind matcher", maxNameKinds, len(kinds))
	}
	names := map[string]bool{}
	add := func(n string) {
		if matchAll(p.Name, func(string) string { return n }) {
			names[n] = true
		}
	}
	defined, err := q.definedKeys(ctx, slices.Collect(maps.Keys(kinds)))
	if err != nil {
		return nil, err
	}
	for _, infos := range defined {
		for _, k := range infos {
			if k.DataType != "STRING" {
				add(k.Key)
			}
		}
	}
	// Some collected keys are not defined, e.g. RingBuffer|eth0|pktsRxOk.
	groups, err := q.collectedKeys(ctx, targets)
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		for _, k := range g.keys {
			base, _ := splitInstance(k)
			add(base)
		}
	}
	if len(names) > maxNames {
		return nil, fmt.Errorf("the selector matches %d metric names, more than the limit of %d: narrow down the metric name", len(names), maxNames)
	}
	if n := len(names) * len(targets); n > maxSeries {
		return nil, fmt.Errorf("the selector matches %d metric names on %d resources, more than the limit of %d series: add matchers", len(names), len(targets), maxSeries)
	}
	return slices.Sorted(maps.Keys(names)), nil
}

// definedKeys returns the stat keys that Ops defines for each kind.
func (q *Queryable) definedKeys(ctx context.Context, kinds [][2]string) ([][]ops.StatKeyInfo, error) {
	out := make([][]ops.StatKeyInfo, len(kinds))
	account, err := q.Client.Account(ctx)
	if err != nil {
		return nil, err
	}
	g, ctx := errgroup.WithContext(ctx)
	for i, k := range kinds {
		g.Go(func() (err error) {
			out[i], err = q.defined.get(ctx, account+"\x00"+k[0]+"\x00"+k[1], cmp.Or(q.NameTTL, keyTTL), q.seen("defined names"), func(ctx context.Context) ([]ops.StatKeyInfo, error) {
				return q.Client.KindStatKeys(ctx, k[0], k[1])
			})
			return err
		})
	}
	return out, g.Wait()
}

type identified struct {
	labels labels.Labels
	stat   ops.Stat
}

// identify gives each stat its final labels and drops those that the instance
// matchers exclude.
func identify(p *plan, targets []target, keys []string, stats []ops.Stat, warn *annotations.Annotations) []identified {
	shared := map[string]labels.Labels{}
	for _, t := range targets {
		shared[t.ID] = t.labels
	}
	asked := map[string]bool{}
	for _, k := range keys {
		asked[k] = true
	}
	type metric struct{ id, name string }
	const hasTotal, hasPart = 1, 2
	seen := map[metric]int{}
	var out []identified
	for _, s := range stats {
		name, instance := s.Key, ""
		if !asked[name] {
			name, instance = splitInstance(s.Key)
		}
		ls, ok := shared[s.ResourceID]
		if !ok || !asked[name] || !matchAll(p.Instance, func(string) string { return instance }) {
			continue
		}
		b := labels.NewBuilder(ls)
		b.Set(labels.MetricName, name)
		b.Set(labelInstance, instance)
		out = append(out, identified{b.Labels(), s})
		if instance == "" || strings.Contains(instance, total) {
			seen[metric{s.ResourceID, name}] |= hasTotal
		} else {
			seen[metric{s.ResourceID, name}] |= hasPart
		}
	}
	if len(p.Instance) == 0 {
		for _, v := range seen {
			if v == hasTotal|hasPart {
				warn.Add(errTotals)
				break
			}
		}
	}
	return out
}
