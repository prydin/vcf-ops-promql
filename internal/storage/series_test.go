package storage

import (
	"slices"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prydin/ops-query/internal/ops"
)

func TestSeries(t *testing.T) {
	s := newSeries(labels.EmptyLabels(), ops.Stat{Timestamps: []int64{50, 10, 20, 20, 30, 40}, Data: []float64{5, 1, 2, 9, 3, 4}}, 20, 40)
	if !slices.Equal(s.ts, []int64{20, 30, 40}) || !slices.Equal(s.data, []float64{2, 3, 4}) {
		t.Fatalf("got %v %v", s.ts, s.data)
	}
	it := s.Iterator(nil)
	if it.Seek(5) != chunkenc.ValFloat || it.AtT() != 20 {
		t.Error("seek before the first sample")
	}
	if it.Seek(31) != chunkenc.ValFloat || it.AtT() != 40 {
		t.Error("seek between samples")
	}
	if it.Seek(10) != chunkenc.ValFloat || it.AtT() != 40 {
		t.Error("seek must not go back")
	}
	if it.Next() != chunkenc.ValNone || it.Next() != chunkenc.ValNone || it.Seek(0) != chunkenc.ValNone {
		t.Error("not at the end")
	}
	n := 0
	for it = s.Iterator(it); it.Next() == chunkenc.ValFloat; n++ {
	}
	if n != 3 {
		t.Errorf("reused iterator returned %d samples", n)
	}
}
