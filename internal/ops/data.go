package ops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"sync/atomic"
	"time"
)

// PropertyKeys returns every property key that any of the resources has.
func (c *Client) PropertyKeys(ctx context.Context, ids []string) ([]string, error) {
	const perCall = 50 // the ids go in the URL
	seen := map[string]bool{}
	for part := range slices.Chunk(ids, perCall) {
		var r struct {
			List []struct {
				Property []struct {
					Name string `json:"name"`
				} `json:"property"`
			} `json:"resourcePropertiesList"`
		}
		if err := c.get(ctx, "/api/resources/properties?"+url.Values{"resourceId": part}.Encode(), &r); err != nil {
			return nil, err
		}
		for _, x := range r.List {
			for _, p := range x.Property {
				seen[p.Name] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(seen)), nil
}

// StatKeyInfo describes a stat key of a resource kind.
type StatKeyInfo struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Unit        string `json:"unit"`
	DataType    string `json:"dataType2"`
}

// KindStatKeys returns the stat keys that Ops defines for a resource kind,
// without instances. Many may never be collected, and some collected keys are
// missing.
func (c *Client) KindStatKeys(ctx context.Context, adapterKind, resourceKind string) ([]StatKeyInfo, error) {
	var r struct {
		Keys []StatKeyInfo `json:"resourceTypeAttributes"`
	}
	err := c.get(ctx, "/api/adapterkinds/"+url.PathEscape(adapterKind)+"/resourcekinds/"+url.PathEscape(resourceKind)+"/statkeys", &r)
	return r.Keys, err
}

// Stat is one series of samples. Timestamps are in milliseconds.
type Stat struct {
	ResourceID string
	Key        string
	Timestamps []int64
	Data       []float64
}

// floats and ints parse arrays of samples themselves. For millions of samples
// encoding/json would take most of the time of a query.
type (
	floats []float64
	ints   []int64
)

func parseArray[T any](b []byte, parse func(string) (T, error)) ([]T, error) {
	b = bytes.TrimSpace(b)
	if string(b) == "null" {
		return nil, nil
	}
	if len(b) < 2 || b[0] != '[' {
		return nil, errors.New("not an array")
	}
	b = b[1 : len(b)-1]
	if len(bytes.TrimSpace(b)) == 0 {
		return []T{}, nil
	}
	out := make([]T, 0, bytes.Count(b, []byte{','})+1)
	for len(b) > 0 {
		item := b
		if i := bytes.IndexByte(b, ','); i >= 0 {
			item, b = b[:i], b[i+1:]
		} else {
			b = nil
		}
		// Ops writes infinity as the text "Infinity".
		v, err := parse(string(bytes.Trim(item, "\" \t\r\n")))
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func (f *floats) UnmarshalJSON(b []byte) (err error) {
	*f, err = parseArray(b, func(s string) (float64, error) { return strconv.ParseFloat(s, 64) })
	return err
}

func (n *ints) UnmarshalJSON(b []byte) (err error) {
	*n, err = parseArray(b, func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) })
	return err
}

type statResponse struct {
	Values []struct {
		ID   string `json:"resourceId"`
		List struct {
			Stat []struct {
				Timestamps ints `json:"timestamps"`
				Key        struct {
					Key string `json:"key"`
				} `json:"statKey"`
				Data   floats   `json:"data"`
				Values []string `json:"values"` // instead of data when the stat is text
			} `json:"stat"`
		} `json:"stat-list"`
	} `json:"values"`
}

// SampleInterval is how often Ops collects, unless it is set up differently.
const SampleInterval = 5 * time.Minute

const (
	// seriesPerCall and samplesPerCall keep responses at a sensible size, and
	// let large queries run in parallel.
	seriesPerCall  = 5000
	samplesPerCall = 250_000
)

// TooManySamplesError says that a request returned more samples than allowed.
type TooManySamplesError struct{ Limit int }

func (e *TooManySamplesError) Error() string {
	return fmt.Sprintf("the selector reads more than %d samples from Ops: shorten the time range, add matchers, or use avg_over_time or a similar function with a range equal to the step", e.Limit)
}

// stats runs one call per batch of ids and joins the results. perID is the
// expected number of samples of one resource, and limit the most in total.
func (c *Client) stats(ctx context.Context, path string, ids []string, keys, perID, limit int, body func(ids []string) any) ([]Stat, error) {
	batch := max(1, min(c.batch, seriesPerCall/max(1, keys), samplesPerCall/max(1, perID)))
	parts := make([][]Stat, (len(ids)+batch-1)/batch)
	var total atomic.Int64
	g, ctx := c.group(ctx)
	for i := range parts {
		g.Go(func() error {
			var r statResponse
			if err := c.post(ctx, path, body(ids[i*batch:min((i+1)*batch, len(ids))]), &r); err != nil {
				return err
			}
			for _, v := range r.Values {
				for _, s := range v.List.Stat {
					if s.Values != nil && s.Data == nil {
						continue // PromQL has no text samples
					}
					if len(s.Timestamps) != len(s.Data) {
						return fmt.Errorf("Ops returned %d timestamps for %d samples of %s", len(s.Timestamps), len(s.Data), s.Key.Key)
					}
					if n := total.Add(int64(len(s.Data))); limit > 0 && n > int64(limit) {
						return &TooManySamplesError{Limit: limit}
					}
					parts[i] = append(parts[i], Stat{ResourceID: v.ID, Key: s.Key.Key, Timestamps: s.Timestamps, Data: s.Data})
				}
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return slices.Concat(parts...), nil
}

// StatsQuery asks for the samples of some resources from Begin to End.
type StatsQuery struct {
	IDs, Keys  []string
	Begin, End time.Time
	// Rollup is AVG, MIN, MAX, SUM or COUNT to get one value per Bucket, or
	// empty to get the raw samples. Buckets start at Begin, which must be on a
	// whole minute, and are stamped with their last millisecond.
	Rollup string
	Bucket time.Duration
	// MaxSamples fails the query if there are more. 0 means no limit.
	MaxSamples int
}

// Stats returns samples. Asking for a key without its instance returns the
// plain key and every instance, each with its full key.
func (c *Client) Stats(ctx context.Context, q StatsQuery) ([]Stat, error) {
	type request struct {
		IDs      []string `json:"resourceId"`
		Keys     []string `json:"statKey"`
		Begin    int64    `json:"begin"`
		End      int64    `json:"end"`
		Rollup   string   `json:"rollUpType,omitempty"`
		Interval string   `json:"intervalType,omitempty"`
		Quantity int64    `json:"intervalQuantifier,omitempty"`
	}
	r := request{Keys: q.Keys, Begin: q.Begin.UnixMilli(), End: q.End.UnixMilli()}
	every := SampleInterval
	if q.Rollup != "" {
		// 60 MINUTES start at Begin, unlike 1 HOURS, which follow the clock.
		r.Rollup, r.Interval, r.Quantity = q.Rollup, "MINUTES", int64(q.Bucket/time.Minute)
		every = q.Bucket
	}
	perID := len(q.Keys) * (int(q.End.Sub(q.Begin)/every) + 1)
	return c.stats(ctx, "/api/resources/stats/query", q.IDs, len(q.Keys), perID, q.MaxSamples, func(ids []string) any {
		r := r
		r.IDs = ids
		return r
	})
}

// allKeys is a guess at how many series one resource has, to size batches.
const allKeys = 250

// LatestStats returns the newest sample of each series, however old. Without
// keys it returns every series of the resources, which is the cheapest way to
// list what is really collected.
func (c *Client) LatestStats(ctx context.Context, ids, keys []string) ([]Stat, error) {
	n := len(keys)
	if n == 0 {
		n = allKeys
	}
	return c.stats(ctx, "/api/resources/stats/latest/query", ids, n, n, 0, func(ids []string) any {
		return struct {
			IDs  []string `json:"resourceId"`
			Keys []string `json:"statKey,omitempty"`
		}{ids, keys}
	})
}
