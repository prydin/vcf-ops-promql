package storage

import (
	"slices"
	"time"

	promstorage "github.com/prometheus/prometheus/storage"
	"github.com/prydin/ops-query/internal/ops"
)

// minBucket is the smallest bucket worth asking for. With one or two samples
// in each there is nothing to gain.
const minBucket = 15 * time.Minute

// rollups maps PromQL functions to the Ops roll-up that can replace them.
var rollups = map[string]string{
	"avg_over_time":   "AVG",
	"min_over_time":   "MIN",
	"max_over_time":   "MAX",
	"sum_over_time":   "SUM",
	"count_over_time": "COUNT",
}

// rollup asks Ops for buckets instead of raw samples. All times are in
// milliseconds.
type rollup struct {
	kind   string
	first  int64 // start of the first bucket
	last   int64 // end of the last bucket
	bucket int64
}

// planRollup returns nil unless buckets give the same result as raw samples.
//
// The engine evaluates the selector at first+window, one step later, and so on.
// Each evaluation covers one window, open on the left. Ops buckets start at a
// whole minute of our choice, so windows can be made up of whole buckets. The
// one difference is a sample exactly on a whole minute between two buckets: it
// belongs to the earlier window in PromQL, but to the later bucket in Ops.
//
// Within a subquery the hints do not tell when the selector is evaluated, so
// the caller must not use this there.
func planRollup(h *promstorage.SelectHints) *rollup {
	if h == nil || h.Range <= 0 {
		return nil
	}
	kind, ok := rollups[h.Func]
	if !ok {
		return nil
	}
	r := &rollup{kind: kind, first: h.Start - 1, bucket: h.Range}
	eval := r.first + h.Range
	r.last = eval
	if h.Step > 0 && h.End > eval {
		r.last += (h.End - eval) / h.Step * h.Step
	}
	if r.last > eval {
		r.bucket = gcd(h.Range, h.Step)
	}
	minute := time.Minute.Milliseconds()
	switch {
	case r.bucket < minBucket.Milliseconds(), r.bucket%minute != 0, r.first < 0, r.first%minute != 0:
		return nil
	case kind == "AVG" && r.bucket != h.Range:
		// The average of averages is wrong if the buckets have different numbers
		// of samples.
		return nil
	}
	return r
}

func gcd(a, b int64) int64 {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// apply turns the buckets into samples that make the PromQL function return
// the right value. It reports false if Ops used other buckets than asked for.
func (r *rollup) apply(stats []ops.Stat) bool {
	for i, s := range stats {
		var ts []int64
		var data []float64
		if r.kind != "COUNT" {
			ts = make([]int64, len(s.Timestamps))
			data = s.Data
		}
		for j, t := range s.Timestamps {
			end := t + 1 // buckets are stamped with their last millisecond
			if end <= r.first || end > r.last || (end-r.first)%r.bucket != 0 {
				return false
			}
			if r.kind != "COUNT" {
				ts[j] = end
				continue
			}
			// count_over_time counts samples, so it needs as many as there were.
			n := int64(s.Data[j])
			if n < 0 || n >= r.bucket {
				return false
			}
			for k := n - 1; k >= 0; k-- {
				ts = append(ts, end-k)
				data = append(data, 1)
			}
		}
		stats[i].Timestamps, stats[i].Data = ts, slices.Clip(data)
	}
	return true
}
