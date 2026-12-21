package ops

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
)

const (
	// MaxBatch is the most resource ids Ops accepts in one stats call.
	MaxBatch = 1000
	// pageSize is the largest page Ops returns.
	pageSize = 10000
)

// Config configures a Client.
type Config struct {
	Host        string // host name or base URL, without /suite-api
	Insecure    bool   // skip TLS certificate checks
	Token       TokenSource
	Concurrency int // requests in flight across all queries, default 8
	BatchSize   int // resource ids per stats call, default and maximum MaxBatch
}

// Client is a read-only Ops API client.
type Client struct {
	base  string
	token TokenSource
	batch int
	slots chan struct{}
	http  *http.Client
}

// NewClient returns a client for one Ops instance.
func NewClient(c Config) *Client {
	base := strings.TrimRight(c.Host, "/")
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	if c.Concurrency <= 0 {
		c.Concurrency = 8
	}
	if c.BatchSize <= 0 || c.BatchSize > MaxBatch {
		c.BatchSize = MaxBatch
	}
	return &Client{
		base:  base + "/suite-api",
		token: c.Token,
		batch: c.BatchSize,
		slots: make(chan struct{}, c.Concurrency),
		http: &http.Client{
			Transport: &http.Transport{
				TLSClientConfig:     &tls.Config{InsecureSkipVerify: c.Insecure},
				MaxIdleConnsPerHost: c.Concurrency,
			},
			// A redirect must not carry the token elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Error is an error response from Ops.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string {
	if e.Status == http.StatusUnauthorized {
		return "Ops rejected the token (HTTP 401), it may have expired: run \"probe login\" again"
	}
	return fmt.Sprintf("Ops returned HTTP %d: %s", e.Status, e.Message)
}

func (c *Client) post(ctx context.Context, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	token, err := c.token()
	if err != nil {
		return err
	}
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "OpsToken "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return &Error{Status: resp.StatusCode, Message: errorMessage(b)}
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("read the Ops response from %s: %w", path, err)
	}
	return nil
}

func errorMessage(b []byte) string {
	var e struct {
		Message  string `json:"message"`
		Failures []struct {
			Message string `json:"failureMessage"`
		} `json:"validationFailures"`
	}
	if json.Unmarshal(b, &e) != nil || e.Message == "" {
		return "no details"
	}
	for _, f := range e.Failures {
		e.Message += " " + f.Message
	}
	return e.Message
}

// Condition is one property condition. Set at most one of the values.
type Condition struct {
	Key         string   `json:"key"`
	Operator    string   `json:"operator"`
	StringValue *string  `json:"stringValue,omitempty"`
	DoubleValue *float64 `json:"doubleValue,omitempty"`
}

// Conditions is a flat group. Ops has no nested groups.
type Conditions struct {
	Conjunction string      `json:"conjunctionOperator"` // AND or OR
	Conditions  []Condition `json:"conditions"`
}

// ResourceQuery is the body of POST /api/resources/query. Fields are ANDed and
// array values ORed, except that Ops uses only the first element of Regex.
type ResourceQuery struct {
	AdapterKind        []string    `json:"adapterKind,omitempty"`
	ResourceKind       []string    `json:"resourceKind,omitempty"`
	ResourceID         []string    `json:"resourceId,omitempty"`
	ResourceState      []string    `json:"resourceState,omitempty"`
	Regex              []string    `json:"regex,omitempty"`
	PropertyConditions *Conditions `json:"propertyConditions,omitempty"`
}

// Resource is one Ops object.
type Resource struct {
	ID  string `json:"identifier"`
	Key struct {
		Name         string `json:"name"`
		AdapterKind  string `json:"adapterKindKey"`
		ResourceKind string `json:"resourceKindKey"`
	} `json:"resourceKey"`
	States []struct {
		State string `json:"resourceState"`
	} `json:"resourceStatusStates"`
}

// TooManyError says that a query matched more resources than allowed.
type TooManyError struct{ Total, Limit int }

func (e *TooManyError) Error() string {
	return fmt.Sprintf("the selector matches %d resources in Ops, more than the limit of %d: add matchers, e.g. on resource_kind or name", e.Total, e.Limit)
}

// QueryResources returns all resources that match q, or a TooManyError if
// there are more than limit.
func (c *Client) QueryResources(ctx context.Context, q ResourceQuery, limit int) ([]Resource, error) {
	var all []Resource
	seen := map[string]bool{}
	for page := 0; ; page++ {
		var r struct {
			PageInfo struct {
				Total    int `json:"totalCount"`
				PageSize int `json:"pageSize"`
			} `json:"pageInfo"`
			Resources []Resource `json:"resourceList"`
		}
		if err := c.post(ctx, fmt.Sprintf("/api/resources/query?page=%d&pageSize=%d", page, pageSize), q, &r); err != nil {
			return nil, err
		}
		if r.PageInfo.Total > limit {
			return nil, &TooManyError{Total: r.PageInfo.Total, Limit: limit}
		}
		for _, x := range r.Resources {
			// The inventory can shift between two pages.
			if !seen[x.ID] {
				seen[x.ID] = true
				all = append(all, x)
			}
		}
		if len(r.Resources) == 0 || (page+1)*max(r.PageInfo.PageSize, 1) >= r.PageInfo.Total {
			return all, nil
		}
	}
}

// LatestProperties returns the current property values by resource id and key.
// Numbers are formatted as short as possible: 2, not 2.0. Ops returns nothing
// for deleted resources.
func (c *Client) LatestProperties(ctx context.Context, ids, keys []string) (map[string]map[string]string, error) {
	out := map[string]map[string]string{}
	if len(ids) == 0 || len(keys) == 0 {
		return out, nil
	}
	var r struct {
		Values []struct {
			ID       string `json:"resourceId"`
			Contents struct {
				Content []struct {
					Key    string    `json:"statKey"`
					Values []string  `json:"values"`
					Data   []float64 `json:"data"`
				} `json:"property-content"`
			} `json:"property-contents"`
		} `json:"values"`
	}
	in := struct {
		IDs  []string `json:"resourceIds"`
		Keys []string `json:"propertyKeys"`
	}{ids, keys}
	if err := c.post(ctx, "/api/resources/properties/latest/query", in, &r); err != nil {
		return nil, err
	}
	for _, v := range r.Values {
		m := map[string]string{}
		for _, p := range v.Contents.Content {
			switch {
			case len(p.Values) > 0:
				m[p.Key] = p.Values[len(p.Values)-1]
			case len(p.Data) > 0:
				m[p.Key] = strconv.FormatFloat(p.Data[len(p.Data)-1], 'f', -1, 64)
			}
		}
		out[v.ID] = m
	}
	return out, nil
}

// Stat is one series of raw samples. Timestamps are in milliseconds.
type Stat struct {
	ResourceID string
	Key        string
	Timestamps []int64
	Data       []float64
}

// RawStats returns the raw samples of one stat key. Asking for a key without
// its instance returns every instance, each with its full key.
func (c *Client) RawStats(ctx context.Context, ids []string, key string, begin, end time.Time) ([]Stat, error) {
	n := (len(ids) + c.batch - 1) / c.batch
	parts := make([][]Stat, n)
	g, ctx := errgroup.WithContext(ctx)
	for i := range n {
		g.Go(func() error {
			var r struct {
				Values []struct {
					ID   string `json:"resourceId"`
					List struct {
						Stat []struct {
							Timestamps []int64 `json:"timestamps"`
							Key        struct {
								Key string `json:"key"`
							} `json:"statKey"`
							Data []float64 `json:"data"`
						} `json:"stat"`
					} `json:"stat-list"`
				} `json:"values"`
			}
			// No roll-up fields: rollUpType NONE without an interval is an error.
			in := struct {
				IDs   []string `json:"resourceId"`
				Keys  []string `json:"statKey"`
				Begin int64    `json:"begin"`
				End   int64    `json:"end"`
			}{ids[i*c.batch : min((i+1)*c.batch, len(ids))], []string{key}, begin.UnixMilli(), end.UnixMilli()}
			if err := c.post(ctx, "/api/resources/stats/query", in, &r); err != nil {
				return err
			}
			for _, v := range r.Values {
				for _, s := range v.List.Stat {
					if len(s.Timestamps) != len(s.Data) {
						return fmt.Errorf("Ops returned %d timestamps for %d samples of %s", len(s.Timestamps), len(s.Data), s.Key.Key)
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
	var all []Stat
	for _, p := range parts {
		all = append(all, p...)
	}
	return all, nil
}
