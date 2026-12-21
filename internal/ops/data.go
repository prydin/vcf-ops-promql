package ops

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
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

// number is a sample. Ops writes infinity as the text "Infinity".
type number float64

func (n *number) UnmarshalJSON(b []byte) error {
	f, err := strconv.ParseFloat(strings.Trim(string(b), `"`), 64)
	*n = number(f)
	return err
}

type statResponse struct {
	Values []struct {
		ID   string `json:"resourceId"`
		List struct {
			Stat []struct {
				Timestamps []int64 `json:"timestamps"`
				Key        struct {
					Key string `json:"key"`
				} `json:"statKey"`
				Data   []number `json:"data"`
				Values []string `json:"values"` // instead of data when the stat is text
			} `json:"stat"`
		} `json:"stat-list"`
	} `json:"values"`
}

// seriesPerCall keeps responses to calls with many keys at a sensible size.
const seriesPerCall = 5000

// stats runs one call per batch of ids and joins the results.
func (c *Client) stats(ctx context.Context, path string, ids []string, keys int, body func(ids []string) any) ([]Stat, error) {
	batch := min(c.batch, max(1, seriesPerCall/max(1, keys)))
	parts := make([][]Stat, (len(ids)+batch-1)/batch)
	g, ctx := errgroup.WithContext(ctx)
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
					data := make([]float64, len(s.Data))
					for j, d := range s.Data {
						data[j] = float64(d)
					}
					parts[i] = append(parts[i], Stat{ResourceID: v.ID, Key: s.Key.Key, Timestamps: s.Timestamps, Data: data})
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

// RawStats returns the raw samples of the stat keys. Asking for a key without
// its instance returns the plain key and every instance, each with its full key.
func (c *Client) RawStats(ctx context.Context, ids, keys []string, begin, end time.Time) ([]Stat, error) {
	return c.stats(ctx, "/api/resources/stats/query", ids, len(keys), func(ids []string) any {
		// No roll-up fields: rollUpType NONE without an interval is an error.
		return struct {
			IDs   []string `json:"resourceId"`
			Keys  []string `json:"statKey"`
			Begin int64    `json:"begin"`
			End   int64    `json:"end"`
		}{ids, keys, begin.UnixMilli(), end.UnixMilli()}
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
	return c.stats(ctx, "/api/resources/stats/latest/query", ids, n, func(ids []string) any {
		return struct {
			IDs  []string `json:"resourceId"`
			Keys []string `json:"statKey,omitempty"`
		}{ids, keys}
	})
}
