package storage

import (
	"cmp"
	"slices"
	"sort"

	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prydin/ops-query/internal/ops"
)

// series serves samples straight from the slices of the Ops response.
type series struct {
	labels labels.Labels
	ts     []int64
	data   []float64
}

func (s *series) Labels() labels.Labels { return s.labels }

func (s *series) Iterator(it chunkenc.Iterator) chunkenc.Iterator {
	if i, ok := it.(*iterator); ok {
		*i = iterator{series: s, i: -1}
		return i
	}
	return &iterator{series: s, i: -1}
}

// newSeries keeps the samples from begin to end, in strictly increasing time
// order as the engine requires.
func newSeries(ls labels.Labels, st ops.Stat, begin, end int64) *series {
	ts, data := st.Timestamps, st.Data
	for i := 1; i < len(ts); i++ {
		if ts[i] <= ts[i-1] {
			ts, data = inOrder(ts, data)
			break
		}
	}
	from, _ := slices.BinarySearch(ts, begin)
	to, _ := slices.BinarySearch(ts, end+1)
	to = max(from, to)
	return &series{ls, ts[from:to], data[from:to]}
}

// inOrder sorts samples by time and drops repeated times.
func inOrder(ts []int64, data []float64) ([]int64, []float64) {
	order := make([]int, len(ts))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(ts[a], ts[b]) })
	var ot []int64
	var od []float64
	for _, i := range order {
		if len(ot) == 0 || ts[i] > ot[len(ot)-1] {
			ot, od = append(ot, ts[i]), append(od, data[i])
		}
	}
	return ot, od
}

type iterator struct {
	*series
	i int
}

func (it *iterator) Next() chunkenc.ValueType {
	if it.i < len(it.ts) {
		it.i++
	}
	return it.kind()
}

func (it *iterator) kind() chunkenc.ValueType {
	if it.i >= len(it.ts) {
		return chunkenc.ValNone
	}
	return chunkenc.ValFloat
}

func (it *iterator) Seek(t int64) chunkenc.ValueType {
	it.i = max(it.i, 0)
	if it.i < len(it.ts) && it.ts[it.i] < t {
		rest := it.ts[it.i:]
		it.i += sort.Search(len(rest), func(i int) bool { return rest[i] >= t })
	}
	return it.kind()
}

func (it *iterator) At() (int64, float64) { return it.ts[it.i], it.data[it.i] }
func (it *iterator) AtT() int64           { return it.ts[it.i] }
func (it *iterator) AtST() int64          { return 0 }
func (it *iterator) Err() error           { return nil }

func (it *iterator) AtHistogram(*histogram.Histogram) (int64, *histogram.Histogram) {
	panic("Ops has no histograms")
}

func (it *iterator) AtFloatHistogram(*histogram.FloatHistogram) (int64, *histogram.FloatHistogram) {
	panic("Ops has no histograms")
}
