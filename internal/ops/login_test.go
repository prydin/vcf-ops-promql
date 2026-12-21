package ops_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prydin/ops-query/internal/fakeops"
	"github.com/prydin/ops-query/internal/ops"
)

// newLab has the service account svc and the user ann. The clock is moved with
// the returned function.
func newLab(t *testing.T, c ops.Config) (*fakeops.Server, *ops.Client, func(time.Duration)) {
	var offset atomic.Int64
	now := func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	f := fakeops.New(fakeops.Config{VMs: 3, Now: now, Users: map[string]fakeops.User{
		"svc": {Password: "s3cret", Source: "corp"}, "ann": {Password: "a"},
	}})
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c.Host, c.Now = srv.URL, now
	return f, ops.NewClient(c), func(d time.Duration) { offset.Add(int64(d)) }
}

func count(ctx context.Context, c *ops.Client) error {
	_, err := c.QueryResources(ctx, ops.ResourceQuery{}, 10)
	return err
}

func TestServiceAccount(t *testing.T) {
	var results sync.Map
	f, c, advance := newLab(t, ops.Config{User: "svc", Password: "s3cret", AuthSource: "corp", OnLogin: func(r string) { results.Store(r, true) }})
	ctx := context.Background()
	step := func(what string, logins int64) {
		t.Helper()
		if err := count(ctx, c); err != nil {
			t.Errorf("%s: %v", what, err)
		}
		if n := f.Logins.Load(); n != logins {
			t.Errorf("%s: %d logins, want %d", what, n, logins)
		}
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { count(ctx, c) })
	}
	wg.Wait()
	step("many at once share one login", 1)
	before, _ := c.Account(ctx)
	advance(4 * time.Hour)
	step("the token is used for hours", 1)
	advance(time.Hour)
	step("and renewed before the 6 hours are over", 2)
	f.Revoke()
	step("a revoked token is replaced at once", 3)
	if after, _ := c.Account(ctx); after != before {
		t.Error("a new token empties the caches")
	}
	if _, ok := results.Load("ok"); !ok {
		t.Error("logins are not counted")
	}
}

func TestRejectedPasswordIsNotRepeated(t *testing.T) {
	f, c, advance := newLab(t, ops.Config{User: "svc", Password: "wrong", AuthSource: "corp"})
	ctx := context.Background()
	for range 5 {
		err := count(ctx, c)
		var rejected *ops.RejectedError
		if !errors.As(err, &rejected) || strings.Contains(err.Error(), "wrong") {
			t.Fatalf("got %v", err)
		}
	}
	if n := f.Logins.Load(); n != 1 {
		t.Errorf("%d attempts, that could lock the account", n)
	}
	f.SetUser("svc", fakeops.User{Password: "wrong", Source: "corp"})
	advance(6 * time.Minute)
	if err := count(ctx, c); err != nil {
		t.Errorf("no new attempt later: %v", err)
	}
}

func TestUserLogins(t *testing.T) {
	f, c, advance := newLab(t, ops.Config{})
	ctx := context.Background()
	if err := count(ctx, c); !errors.Is(err, ops.ErrNoLogin) || c.HasLogin() {
		t.Errorf("without any login: %v", err)
	}
	as := func(password string) error { return count(ops.WithLogin(ctx, c.UserLogin("ann", password)), c) }
	if err := as("a"); err != nil {
		t.Fatal(err)
	}
	if as("b") == nil {
		t.Error("a wrong password works while the right one is remembered")
	}
	if as("a") != nil || f.Logins.Load() != 2 {
		t.Errorf("the right login was not remembered, %d logins", f.Logins.Load())
	}
	one, _ := c.UserLogin("ann", "a").Account()
	same, _ := c.UserLogin("ann", "a").Account()
	other, _ := c.UserLogin("ann", "b").Account()
	shifted, _ := c.UserLogin("an", "na").Account()
	if one != same || one == other || one == shifted || strings.Contains(one, "ann") {
		t.Errorf("accounts %s, %s, %s, %s", one, same, other, shifted)
	}

	f.SetUser("ann", fakeops.User{Password: "new"})
	advance(61 * time.Minute)
	if as("a") == nil {
		t.Error("the old password still works after an hour")
	}
	if err := as("new"); err != nil {
		t.Error(err)
	}
}

func TestUnreachableIsRetried(t *testing.T) {
	var n atomic.Int64
	f := fakeops.New(fakeops.Config{VMs: 1, Users: map[string]fakeops.User{"u": {Password: "p"}}})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch n.Add(1) {
		case 1, 3: // the first login and the first call
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		f.ServeHTTP(w, r)
	}))
	defer srv.Close()
	c := ops.NewClient(ops.Config{Host: srv.URL, User: "u", Password: "p"})
	if err := count(context.Background(), c); err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("got %v", err)
	}
	if err := count(context.Background(), c); err != nil {
		t.Errorf("a failed login must not stick, and a failed call is repeated: %v", err)
	}
}
