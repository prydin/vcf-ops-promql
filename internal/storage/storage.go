package storage

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	promstorage "github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/prydin/ops-query/internal/ops"
)

// The engine does not need these. The API uses LabelNames and LabelValues of
// Queryable instead.
var errNoLabels = errors.New("label discovery is not available here")

// Queryable reads series from Ops.
type Queryable struct {
	Client *ops.Client
	// MaxResources limits how many resources one selector may match.
	MaxResources int

	resources cache[found]
	collected cache[[]string]
	props     cache[[]string]
	defined   cache[[]ops.StatKeyInfo]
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

// Select always returns sorted series.
func (q *querier) Select(ctx context.Context, _ bool, hints *promstorage.SelectHints, ms ...*labels.Matcher) promstorage.SeriesSet {
	begin, end := q.mint, q.maxt
	if hints != nil {
		begin, end = hints.Start, hints.End
	}
	set := &seriesSet{}
	set.series, set.err = q.q.fetch(ctx, begin, end, ms, &set.warnings)
	return set
}

func (q *Queryable) fetch(ctx context.Context, begin, end int64, ms []*labels.Matcher, warn *annotations.Annotations) ([]promstorage.Series, error) {
	p, err := compile(ms)
	if err != nil || p.Nothing {
		return nil, err
	}
	referenced, _ := ctx.Value(referencedKey{}).([]string)
	targets, err := q.resolve(ctx, p, referenced, false, warn)
	if err != nil || len(targets) == 0 {
		return nil, err
	}
	keys, err := q.statKeys(ctx, p, targets)
	if err != nil || len(keys) == 0 {
		return nil, err
	}
	stats, err := q.Client.RawStats(ctx, ids(targets), keys, time.UnixMilli(begin), time.UnixMilli(end))
	if err != nil {
		return nil, err
	}
	var out []promstorage.Series
	for _, s := range identify(p, targets, keys, stats, warn) {
		if smp := samples(s.stat, begin, end); len(smp) > 0 {
			out = append(out, promstorage.NewListSeries(s.labels, smp))
		}
	}
	slices.SortFunc(out, func(a, b promstorage.Series) int { return labels.Compare(a.Labels(), b.Labels()) })
	return out, nil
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

// samples returns the samples in range, in strictly increasing time order as
// the engine requires.
func samples(s ops.Stat, begin, end int64) []chunks.Sample {
	out := make([]chunks.Sample, 0, len(s.Data))
	for i, t := range s.Timestamps {
		if t >= begin && t <= end {
			out = append(out, sample{t, s.Data[i]})
		}
	}
	slices.SortStableFunc(out, func(a, b chunks.Sample) int { return int(a.T() - b.T()) })
	return slices.CompactFunc(out, func(a, b chunks.Sample) bool { return a.T() == b.T() })
}

type seriesSet struct {
	series   []promstorage.Series
	i        int
	err      error
	warnings annotations.Annotations
}

func (s *seriesSet) Next() bool {
	if s.err != nil || s.i >= len(s.series) {
		return false
	}
	s.i++
	return true
}
func (s *seriesSet) At() promstorage.Series            { return s.series[s.i-1] }
func (s *seriesSet) Err() error                        { return s.err }
func (s *seriesSet) Warnings() annotations.Annotations { return s.warnings }

// sample is a float sample.
type sample struct {
	t int64
	f float64
}

func (s sample) T() int64                      { return s.t }
func (s sample) ST() int64                     { return 0 }
func (s sample) F() float64                    { return s.f }
func (s sample) H() *histogram.Histogram       { return nil }
func (s sample) FH() *histogram.FloatHistogram { return nil }
func (s sample) Type() chunkenc.ValueType      { return chunkenc.ValFloat }
func (s sample) Copy() chunks.Sample           { return s }
