package storage

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	promstorage "github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/prydin/ops-query/internal/ops"
)

// The engine does not need these. The API uses LabelNames and LabelValues of
// Queryable instead.
var errNoLabels = errors.New("label discovery is not available here")

var errBroad = errors.New(`the selector would search every resource in Ops: add a matcher such as resource_kind="VirtualMachine", or one on adapter_kind, name or resource_id`)

// Queryable reads series from Ops.
type Queryable struct {
	Client *ops.Client
	// MaxResources limits how many resources one selector may match.
	MaxResources int
	// MaxSamples limits how many samples one selector may read. 0 is no limit.
	MaxSamples int
	// AllowBroad allows queries without any matcher on what the resource is.
	AllowBroad bool
	// Rollups lets Ops work out avg_over_time and similar functions.
	Rollups bool
	// Latest answers instant queries for the current time with the latest value
	// of each stat instead of the samples of the last few minutes.
	Latest bool
	// How long to remember resources, property values, and names of stats and
	// properties. 0 is the default.
	ResourceTTL, PropertyTTL, NameTTL time.Duration
	// OnCache, if set, is told about cache lookups.
	OnCache func(cache string, hit bool)

	resources  cache[found]
	collected  cache[[]string]
	props      cache[[]string]
	properties cache[map[string]map[string]string]
	defined    cache[[]ops.StatKeyInfo]
}

func (q *Queryable) seen(cache string) func(bool) {
	if q.OnCache == nil {
		return nil
	}
	return func(hit bool) { q.OnCache(cache, hit) }
}

// Querier implements storage.Queryable.
func (q *Queryable) Querier(mint, maxt int64) (promstorage.Querier, error) {
	return &querier{q: q, mint: mint, maxt: maxt}, nil
}

type querier struct {
	q          *Queryable
	mint, maxt int64
}

func (q *querier) Close() error { return nil }

func (q *querier) LabelValues(context.Context, string, *promstorage.LabelHints, ...*labels.Matcher) ([]string, annotations.Annotations, error) {
	return nil, nil, errNoLabels
}

func (q *querier) LabelNames(context.Context, *promstorage.LabelHints, ...*labels.Matcher) ([]string, annotations.Annotations, error) {
	return nil, nil, errNoLabels
}

// Select always returns sorted series. It reads them in the background, because
// the engine calls it for one selector after the other.
func (q *querier) Select(ctx context.Context, _ bool, hints *promstorage.SelectHints, ms ...*labels.Matcher) promstorage.SeriesSet {
	if hints == nil {
		hints = &promstorage.SelectHints{Start: q.mint, End: q.maxt}
	}
	set := &seriesSet{done: make(chan struct{})}
	go func() {
		defer close(set.done)
		set.series, set.err = q.q.fetch(ctx, hints, ms, &set.warnings)
	}()
	return set
}

func (q *Queryable) fetch(ctx context.Context, h *promstorage.SelectHints, ms []*labels.Matcher, warn *annotations.Annotations) ([]*series, error) {
	p, err := compile(ms)
	if err != nil || p.Nothing {
		return nil, err
	}
	if !p.Narrow && !q.AllowBroad {
		return nil, errBroad
	}
	info, _ := ctx.Value(queryKey{}).(queryInfo)
	targets, err := q.resolve(ctx, p, info.labels, false, warn)
	if err != nil || len(targets) == 0 {
		return nil, err
	}
	keys, err := q.statKeys(ctx, p, targets)
	if err != nil || len(keys) == 0 {
		return nil, err
	}
	stats, err := q.stats(ctx, h, info, ids(targets), keys)
	if err != nil {
		return nil, err
	}
	var out []*series
	for _, s := range identify(p, targets, keys, stats, warn) {
		if x := newSeries(s.labels, s.stat, h.Start, h.End); len(x.ts) > 0 {
			out = append(out, x)
		}
	}
	slices.SortFunc(out, func(a, b *series) int { return labels.Compare(a.labels, b.labels) })
	return out, nil
}

// latestWithin is how close to now an instant query must be to use the latest
// values.
const latestWithin = time.Minute

// stats reads what the engine needs in the cheapest way that gives the same
// result.
func (q *Queryable) stats(ctx context.Context, h *promstorage.SelectHints, info queryInfo, ids, keys []string) ([]ops.Stat, error) {
	raw := ops.StatsQuery{IDs: ids, Keys: keys, Begin: time.UnixMilli(h.Start), End: time.UnixMilli(h.End), MaxSamples: q.MaxSamples}
	if r := planRollup(h); r != nil && q.Rollups && !info.subquery {
		rolled := raw
		rolled.Begin, rolled.End = time.UnixMilli(r.first), time.UnixMilli(r.last-1)
		rolled.Rollup, rolled.Bucket = r.kind, time.Duration(r.bucket)*time.Millisecond
		stats, err := q.Client.Stats(ctx, rolled)
		if err != nil || r.apply(stats) {
			return stats, err
		}
	}
	// Step is 0 for instant queries.
	if q.Latest && h.Range == 0 && h.Step == 0 && !info.subquery && time.Since(raw.End) < latestWithin {
		stats, err := q.Client.LatestStats(ctx, ids, keys)
		// A sample after the end may hide the one that counts.
		if err != nil || !slices.ContainsFunc(stats, func(s ops.Stat) bool { return slices.Max(append(s.Timestamps, 0)) > h.End }) {
			return stats, err
		}
	}
	return q.Client.Stats(ctx, raw)
}

// stateLabel folds the states a resource has in its adapter instances into one.
// Started in any of them counts as started, as it does in Ops queries.
func stateLabel(r ops.Resource) string {
	first := "unknown"
	for i, s := range r.States {
		for label, state := range states {
			if state != s.State {
				continue
			}
			if label == stateStarted {
				return stateStarted
			}
			if i == 0 {
				first = label
			}
		}
	}
	return first
}

// seriesSet waits for the series when they are first needed.
type seriesSet struct {
	done     chan struct{}
	series   []*series
	i        int
	err      error
	warnings annotations.Annotations
}

func (s *seriesSet) Next() bool {
	<-s.done
	if s.err != nil || s.i >= len(s.series) {
		return false
	}
	s.i++
	return true
}
func (s *seriesSet) At() promstorage.Series { return s.series[s.i-1] }
func (s *seriesSet) Err() error {
	<-s.done
	return s.err
}
func (s *seriesSet) Warnings() annotations.Annotations {
	<-s.done
	return s.warnings
}
