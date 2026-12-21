package storage

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/prydin/ops-query/internal/ops"
	"golang.org/x/sync/errgroup"
)

const (
	// Up to this many resources are looked at one by one. For more, a sample
	// of each kind stands for the rest: sampleTotal shared by the kinds, within
	// limits for each.
	exactResources = 20
	sampleTotal    = 100
	minPerKind     = 5
	maxPerKind     = 50
)

var errSeriesName = errors.New("too many resources to list every metric: add a metric name, or select fewer resources")

// group is a set of resources with the keys that they, or a sample, have.
type group struct {
	targets []target
	keys    []string
}

// sampled groups the targets and calls load with a few ids of each group.
func (q *Queryable) sampled(ctx context.Context, c *cache[[]string], targets []target, load func(context.Context, []string) ([]string, error)) ([]group, error) {
	account, err := q.Client.Account(ctx)
	if err != nil {
		return nil, err
	}
	var groups []group
	if len(targets) <= exactResources {
		for _, t := range targets {
			groups = append(groups, group{targets: []target{t}})
		}
	} else {
		for _, ts := range byKind(targets) {
			groups = append(groups, group{targets: ts})
		}
	}
	perKind := min(maxPerKind, max(minPerKind, sampleTotal/max(1, len(groups))))
	g, ctx := errgroup.WithContext(ctx)
	for i := range groups {
		sample := ids(groups[i].targets)
		slices.Sort(sample)
		sample = sample[:min(perKind, len(sample))]
		g.Go(func() (err error) {
			groups[i].keys, err = c.get(ctx, account+strings.Join(sample, ","), cmp.Or(q.NameTTL, keyTTL), q.seen("collected names"), func(ctx context.Context) ([]string, error) {
				return load(ctx, sample)
			})
			return err
		})
	}
	return groups, g.Wait()
}

// collectedKeys returns full stat keys that have data.
func (q *Queryable) collectedKeys(ctx context.Context, targets []target) ([]group, error) {
	return q.sampled(ctx, &q.collected, targets, func(ctx context.Context, ids []string) ([]string, error) {
		stats, err := q.Client.LatestStats(ctx, ids, nil)
		if err != nil {
			return nil, err
		}
		keys := map[string]bool{}
		for _, s := range stats {
			keys[s.Key] = true
		}
		return slices.Sorted(maps.Keys(keys)), nil
	})
}

// matching returns the names and instances of the keys that a plan allows.
func (p *plan) matching(keys []string) (names, instances map[string]bool) {
	names, instances = map[string]bool{}, map[string]bool{}
	for _, k := range keys {
		name, instance := splitInstance(k)
		if k == p.StatKey {
			name, instance = k, ""
		}
		if matchAll(p.Name, func(string) string { return name }) && matchAll(p.Instance, func(string) string { return instance }) {
			names[name] = true
			if instance != "" {
				instances[instance] = true
			}
		}
	}
	return names, instances
}

// search finds the resources of one selector that have a matching metric.
func (q *Queryable) search(ctx context.Context, sel []*labels.Matcher, warn *annotations.Annotations) (*plan, []target, error) {
	p, err := compile(sel)
	if err != nil || p.Nothing {
		return p, nil, err
	}
	targets, err := q.resolve(ctx, p, nil, true, warn)
	if err != nil || len(p.Name)+len(p.Instance) == 0 {
		return p, targets, err
	}
	groups, err := q.collectedKeys(ctx, targets)
	if err != nil {
		return p, nil, err
	}
	var out []target
	for _, g := range groups {
		if names, _ := p.matching(g.keys); len(names) > 0 {
			out = append(out, g.targets...)
		}
	}
	return p, out, nil
}

// each calls f for every selector, or once with nil for no restriction.
func each(sels [][]*labels.Matcher, f func([]*labels.Matcher) error) error {
	if len(sels) == 0 {
		return f(nil)
	}
	for _, s := range sels {
		if err := f(s); err != nil {
			return err
		}
	}
	return nil
}

// LabelNames returns the labels that the selected series can have. Property
// names come from a sample. Properties with instances work too, but are left
// out because there are hundreds of them.
func (q *Queryable) LabelNames(ctx context.Context, sels [][]*labels.Matcher) ([]string, annotations.Annotations, error) {
	var warn annotations.Annotations
	names := map[string]bool{}
	err := each(sels, func(sel []*labels.Matcher) error {
		_, targets, err := q.search(ctx, sel, &warn)
		if err != nil || len(targets) == 0 {
			return err
		}
		for _, n := range ownLabels {
			names[n] = true
		}
		for n := range relations {
			names[n] = true
		}
		tags, err := q.tagNames(ctx, targets)
		if err != nil {
			return err
		}
		for _, n := range tags {
			names[n] = true
		}
		groups, err := q.sampled(ctx, &q.props, targets, q.Client.PropertyKeys)
		if err != nil {
			return err
		}
		for _, g := range groups {
			for _, k := range g.keys {
				if isProperty(k) && !strings.Contains(k, ":") {
					names[k] = true
				}
			}
		}
		return nil
	})
	return slices.Sorted(maps.Keys(names)), warn, err
}

// LabelValues returns the values of one label. Metric names and instances come
// from a sample, everything else from all selected resources.
func (q *Queryable) LabelValues(ctx context.Context, name string, sels [][]*labels.Matcher) ([]string, annotations.Annotations, error) {
	var warn annotations.Annotations
	values := map[string]bool{}
	err := each(sels, func(sel []*labels.Matcher) error {
		if name == labelState && !slices.ContainsFunc(sel, func(m *labels.Matcher) bool { return m.Name == labelState }) {
			// Otherwise only "started" would ever be suggested.
			sel = append(slices.Clone(sel), labels.MustNewMatcher(labels.MatchRegexp, labelState, ".+"))
		}
		p, targets, err := q.search(ctx, sel, &warn)
		if err != nil || len(targets) == 0 {
			return err
		}
		switch {
		case name == labels.MetricName || name == labelInstance:
			groups, err := q.collectedKeys(ctx, targets)
			if err != nil {
				return err
			}
			for _, g := range groups {
				names, instances := p.matching(g.keys)
				if name == labelInstance {
					names = instances
				}
				maps.Copy(values, names)
			}
		case isRelation(name):
			names, err := q.relatedNames(ctx, name, targets, &warn)
			if err != nil {
				return err
			}
			for _, n := range names {
				values[n] = true
			}
		case isProperty(name):
			props, err := q.latestLabels(ctx, ids(targets), []string{name})
			if err != nil {
				return err
			}
			for _, m := range props {
				values[m[name]] = true
			}
		default:
			for _, t := range targets {
				values[resourceLabel(t.Resource, name)] = true
			}
		}
		return nil
	})
	delete(values, "") // an empty label is no label
	return slices.Sorted(maps.Keys(values)), warn, err
}

// Series returns the label sets of the selected series whose newest sample is
// not older than start, in milliseconds.
func (q *Queryable) Series(ctx context.Context, sels [][]*labels.Matcher, start int64) ([]labels.Labels, annotations.Annotations, error) {
	var warn annotations.Annotations
	sets := map[string]labels.Labels{}
	err := each(sels, func(sel []*labels.Matcher) error {
		p, err := compile(sel)
		if err != nil || p.Nothing {
			return err
		}
		targets, err := q.resolve(ctx, p, nil, false, &warn)
		if err != nil || len(targets) == 0 {
			return err
		}
		var keys []string // none means all that the resources have
		if len(p.Name) > 0 {
			if keys, err = q.statKeys(ctx, p, targets); err != nil || len(keys) == 0 {
				return err
			}
		} else if len(targets) > exactResources {
			return errSeriesName
		}
		stats, err := q.Client.LatestStats(ctx, ids(targets), keys)
		if err != nil {
			return err
		}
		if len(p.Name) == 0 {
			for _, s := range stats {
				base, _ := splitInstance(s.Key)
				keys = append(keys, base)
			}
		}
		var ignore annotations.Annotations // totals matter only when adding up
		for _, s := range identify(p, targets, keys, stats, &ignore) {
			if n := len(s.stat.Timestamps); n > 0 && s.stat.Timestamps[n-1] >= start {
				sets[s.labels.String()] = s.labels
			}
		}
		return nil
	})
	out := slices.Collect(maps.Values(sets))
	slices.SortFunc(out, labels.Compare)
	return out, warn, err
}

// Metadata describes the metrics of every kind that has started resources.
func (q *Queryable) Metadata(ctx context.Context) (map[string]ops.StatKeyInfo, error) {
	var warn annotations.Annotations
	_, targets, err := q.search(ctx, nil, &warn)
	if err != nil {
		return nil, err
	}
	kinds := slices.SortedFunc(maps.Keys(byKind(targets)), func(a, b [2]string) int { return slices.Compare(a[:], b[:]) })
	defined, err := q.definedKeys(ctx, kinds)
	if err != nil {
		return nil, err
	}
	out := map[string]ops.StatKeyInfo{}
	for _, infos := range defined {
		for _, k := range infos {
			if _, ok := out[k.Key]; !ok && k.DataType != "STRING" {
				out[k.Key] = k
			}
		}
	}
	return out, nil
}
