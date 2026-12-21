package ops

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
)

const (
	// MaxBatch is the most resource ids Ops accepts in one stats call.
	MaxBatch = 1000
	// pageSize is the largest page Ops returns.
	pageSize     = 10000
	parallelPage = 1000
)

// retryAfter has the waits between attempts.
var retryAfter = []time.Duration{200 * time.Millisecond, time.Second}

// Config configures a Client.
type Config struct {
	Host     string         // host name or base URL, without /suite-api
	Insecure bool           // skip TLS certificate checks
	RootCAs  *x509.CertPool // nil for those of the system
	// Login is for requests without one of their own, such as a TokenSource.
	// With User and Password set, the client makes one from those. Without
	// either, every request needs a login.
	Login                      Login
	User, Password, AuthSource string
	// UserAuthSource is the auth source of UserLogin. Empty is local accounts.
	UserAuthSource string
	// OnCall and OnLogin, if set, are told about calls to Ops.
	OnCall      func(endpoint, code string, d time.Duration)
	OnLogin     func(result string)
	Now         func() time.Time // for tests
	Concurrency int              // requests in flight across all queries, default 8
	BatchSize   int              // resource ids per stats call, default and at most MaxBatch
}

// Client is a read-only Ops API client.
type Client struct {
	base       string
	login      Login
	users      *userLogins
	userSource string
	signIns    chan struct{}
	onCall     func(endpoint, code string, d time.Duration)
	onLogin    func(result string)
	now        func() time.Time
	batch      int
	slots      chan struct{}
	http       *http.Client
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
	if c.Now == nil {
		c.Now = time.Now
	}
	client := &Client{
		base:       base + "/suite-api",
		login:      c.Login,
		users:      newUserLogins(),
		userSource: c.UserAuthSource,
		signIns:    make(chan struct{}, acquireSlots),
		onCall:     c.OnCall,
		onLogin:    c.OnLogin,
		now:        c.Now,
		batch:      c.BatchSize,
		slots:      make(chan struct{}, c.Concurrency),
		http: &http.Client{
			Transport: &http.Transport{
				TLSClientConfig:     &tls.Config{InsecureSkipVerify: c.Insecure, RootCAs: c.RootCAs, MinVersion: tls.VersionTLS12},
				MaxIdleConnsPerHost: c.Concurrency,
			},
			// A redirect must not carry the token elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	if c.Password != "" {
		client.login = &passwordLogin{client: client, user: c.User, password: c.Password, source: c.AuthSource, account: "service", maxAge: serviceTokenAge}
	}
	return client
}

// group limits the parallel calls of one request to three quarters of all
// slots, so that a big query does not hold up the others.
func (c *Client) group(ctx context.Context) (*errgroup.Group, context.Context) {
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(max(1, cap(c.slots)*3/4))
	return g, ctx
}

// Error is an error response from Ops.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("Ops returned HTTP %d: %s", e.Status, e.Message)
}

func (c *Client) post(ctx context.Context, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, path, body, out)
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	return c.do(ctx, http.MethodGet, path, nil, out)
}

func (c *Client) do(ctx context.Context, method, path string, body []byte, out any) error {
	login, err := c.loginFor(ctx)
	if err != nil {
		return err
	}
	token, err := login.Token(ctx, "")
	if err != nil {
		return err
	}
	err = c.persist(ctx, token, method, path, body, out)
	var e *Error
	if errors.As(err, &e) && e.Status == http.StatusUnauthorized {
		// The token expired or was revoked. Try once with a new one.
		if token, err = login.Token(ctx, token); err != nil {
			return err
		}
		err = c.persist(ctx, token, method, path, body, out)
	}
	return err
}

// persist tries again when Ops or a proxy in front of it is overloaded or
// restarting. All calls only read, so repeating them does no harm.
func (c *Client) persist(ctx context.Context, token, method, path string, body []byte, out any) error {
	for _, wait := range retryAfter {
		err := c.once(ctx, token, method, path, body, out)
		var e *Error
		if !errors.As(err, &e) || !slices.Contains([]int{429, 502, 503, 504}, e.Status) {
			return err
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return c.once(ctx, token, method, path, body, out)
}

func (c *Client) once(ctx context.Context, token, method, path string, body []byte, out any) error {
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	countCall(ctx)
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "OpsToken "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.onCall != nil {
		code, begun := "error", time.Now()
		defer func() { c.onCall(endpoint(path), code, time.Since(begun)) }()
		return c.send(req, path, out, &code)
	}
	return c.send(req, path, out, new(string))
}

// endpoint is the path without anything that varies.
func endpoint(path string) string {
	path, _, _ = strings.Cut(path, "?")
	if strings.HasPrefix(path, "/api/adapterkinds/") {
		return "/api/adapterkinds/{kind}/resourcekinds/{kind}/statkeys"
	}
	return path
}

func (c *Client) send(req *http.Request, path string, out any, code *string) error {
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	*code = strconv.Itoa(resp.StatusCode)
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
	ResourceHealth     []string    `json:"resourceHealth,omitempty"`
	Regex              []string    `json:"regex,omitempty"`
	PropertyConditions *Conditions `json:"propertyConditions,omitempty"`
	ResourceTag        []Tag       `json:"resourceTag,omitempty"` // ANDed, any case
}

// Tag is a vSphere tag. In a query, no name means any tag of the category.
type Tag struct {
	Category string `json:"category"`
	Name     string `json:"name,omitempty"`
}

// Resource is one Ops object.
type Resource struct {
	ID  string `json:"identifier"`
	Key struct {
		Name         string `json:"name"`
		AdapterKind  string `json:"adapterKindKey"`
		ResourceKind string `json:"resourceKindKey"`
	} `json:"resourceKey"`
	Health string `json:"resourceHealth"`
	States []struct {
		State string `json:"resourceState"`
	} `json:"resourceStatusStates"`
}

// TooManyError says that a query matched more resources than allowed.
type TooManyError struct{ Total, Limit int }

func (e *TooManyError) Error() string {
	return fmt.Sprintf("the selector matches %d resources in Ops, more than the limit of %d: add matchers, e.g. on resource_kind or name", e.Total, e.Limit)
}

type resourcePage struct {
	PageInfo struct {
		Total    int `json:"totalCount"`
		PageSize int `json:"pageSize"`
	} `json:"pageInfo"`
	Resources []Resource `json:"resourceList"`
	Related   []struct {
		Resource Resource `json:"resource"`
	} `json:"resourcesRelations"` // instead of Resources
}

func (p *resourcePage) resources() []Resource {
	out := p.Resources
	for _, r := range p.Related {
		out = append(out, r.Resource)
	}
	return out
}

// FirstResources returns at most n resources that match q, and whether there
// are more.
func (c *Client) FirstResources(ctx context.Context, q ResourceQuery, n int) ([]Resource, bool, error) {
	var r resourcePage
	err := c.post(ctx, fmt.Sprintf("/api/resources/query?page=0&pageSize=%d", min(n, pageSize)), q, &r)
	return r.Resources, r.PageInfo.Total > len(r.Resources), err
}

// QueryResources returns all resources that match q, or a TooManyError if
// there are more than limit. Small pages in parallel are faster than a big one.
func (c *Client) QueryResources(ctx context.Context, q ResourceQuery, limit int) ([]Resource, error) {
	return c.allPages(ctx, "/api/resources/query", q, limit)
}

// relatedQuery is the body of POST /api/resources/bulk/relationships.
type relatedQuery struct {
	Kind  string        `json:"relationshipType"`
	IDs   []string      `json:"resourceIds"`
	Query ResourceQuery `json:"resourceQuery"`
}

// Related returns the resources that match q and are a PARENT, CHILD, ANCESTOR
// or DESCENDANT of any of the ids. Ops follows at most 10 levels. If there are
// more than limit it returns a TooManyError or, with partial, the first ones
// and true.
func (c *Client) Related(ctx context.Context, kind string, ids []string, q ResourceQuery, limit int, partial bool) ([]Resource, bool, error) {
	const path = "/api/resources/bulk/relationships"
	seen := map[string]bool{}
	var all []Resource
	for part := range slices.Chunk(ids, MaxBatch) {
		body := relatedQuery{kind, part, q}
		var found []Resource
		var err error
		more := false
		if partial {
			var r resourcePage
			err = c.post(ctx, fmt.Sprintf("%s?page=0&pageSize=%d", path, min(limit, pageSize)), body, &r)
			found = r.resources()
			more = r.PageInfo.Total > len(found)
		} else {
			found, err = c.allPages(ctx, path, body, limit)
		}
		if err != nil {
			return nil, false, err
		}
		for _, x := range found {
			if !seen[x.ID] {
				seen[x.ID] = true
				all = append(all, x)
			}
		}
		if len(all) > limit && !partial {
			return nil, false, &TooManyError{Total: len(all), Limit: limit}
		}
		if more || len(all) > limit {
			return all[:min(limit, len(all))], true, nil
		}
	}
	return all, false, nil
}

func (c *Client) allPages(ctx context.Context, path string, body any, limit int) ([]Resource, error) {
	all, total, err := c.pages(ctx, path, body, limit, parallelPage)
	if err == nil && len(all) < total {
		// The inventory moved while the pages were read.
		all, _, err = c.pages(ctx, path, body, limit, pageSize)
	}
	return all, err
}

func (c *Client) pages(ctx context.Context, path string, body any, limit, size int) ([]Resource, int, error) {
	read := func(ctx context.Context, page int) (r resourcePage, err error) {
		err = c.post(ctx, fmt.Sprintf("%s?page=%d&pageSize=%d", path, page, size), body, &r)
		return r, err
	}
	first, err := read(ctx, 0)
	if err != nil {
		return nil, 0, err
	}
	total := first.PageInfo.Total
	if total > limit {
		return nil, total, &TooManyError{Total: total, Limit: limit}
	}
	// Ops may have used smaller pages than we asked for.
	got := max(1, min(size, cmp.Or(first.PageInfo.PageSize, size)))
	parts := make([][]Resource, max(1, (total+got-1)/got))
	parts[0] = first.resources()
	g, ctx := c.group(ctx)
	for i := 1; i < len(parts); i++ {
		g.Go(func() error {
			r, err := read(ctx, i)
			parts[i] = r.resources()
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, 0, err
	}
	seen := make(map[string]bool, total)
	all := make([]Resource, 0, total)
	for _, r := range slices.Concat(parts...) {
		if !seen[r.ID] {
			seen[r.ID] = true
			all = append(all, r)
		}
	}
	return all, total, nil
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
