package ops

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const (
	// A service account signs in again well before its token expires.
	serviceTokenAge = 5 * time.Hour
	// A user signs in again after this time, so that a changed password or a
	// disabled account takes effect. Ops extends a token on every call.
	userTokenAge = time.Hour
	// rejectedFor is how long a refused password is not tried again. Every
	// panel of a dashboard would otherwise count as a failed login, and that
	// can lock the account.
	rejectedFor = 5 * time.Minute
	// maxLogins limits how many user logins are remembered.
	maxLogins      = 1000
	acquireTimeout = 30 * time.Second
	acquireSlots   = 4
)

// ErrNoLogin means that a request came without credentials and that there is no
// service account to use instead.
var ErrNoLogin = errors.New("this Ops instance needs a user name and password")

// Login is an Ops account that requests are made as.
type Login interface {
	// Token returns a token to use. rejected is one that Ops just refused, or
	// empty.
	Token(ctx context.Context, rejected string) (string, error)
	// Account identifies the login, so that cached data never crosses over to
	// another one. It reveals no secret.
	Account() (string, error)
	// String is the name for logs.
	String() string
}

// RejectedError means that Ops refused a user name and password.
type RejectedError struct{ User string }

func (e *RejectedError) Error() string {
	return fmt.Sprintf("Ops rejected the user name or password of %q. It is not tried again for %d minutes, unless the password is a different one", e.User, int(rejectedFor.Minutes()))
}

type loginKey struct{}

// WithLogin makes all Ops calls with the context use the login.
func WithLogin(ctx context.Context, l Login) context.Context {
	return context.WithValue(ctx, loginKey{}, l)
}

func (c *Client) loginFor(ctx context.Context) (Login, error) {
	if l, ok := ctx.Value(loginKey{}).(Login); ok {
		return l, nil
	}
	if c.login == nil {
		return nil, ErrNoLogin
	}
	return c.login, nil
}

// HasLogin reports whether requests without a login of their own work.
func (c *Client) HasLogin() bool { return c.login != nil }

// Account identifies the login of the context.
func (c *Client) Account(ctx context.Context) (string, error) {
	l, err := c.loginFor(ctx)
	if err != nil {
		return "", err
	}
	return l.Account()
}

// User returns the name of the login of the context, for logs.
func (c *Client) User(ctx context.Context) string {
	l, err := c.loginFor(ctx)
	if err != nil {
		return ""
	}
	return l.String()
}

// passwordLogin exchanges a user name and password for tokens.
type passwordLogin struct {
	client                          *Client
	user, password, source, account string
	maxAge                          time.Duration

	mu   sync.Mutex
	last *signIn
}

// signIn's other fields are set before done is closed.
type signIn struct {
	done  chan struct{}
	token string
	err   error
	until time.Time
}

func (l *passwordLogin) String() string           { return l.user }
func (l *passwordLogin) Account() (string, error) { return l.account, nil }

// Token signs in if it has to. Parallel callers share one attempt.
func (l *passwordLogin) Token(ctx context.Context, rejected string) (string, error) {
	l.mu.Lock()
	s := l.last
	if s == nil || s.over(l.client.now(), rejected) {
		s = &signIn{done: make(chan struct{})}
		l.last = s
		go func() {
			// The attempt outlives a caller that gives up.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), acquireTimeout)
			defer cancel()
			defer close(s.done)
			var age time.Duration
			s.token, age, s.err = l.client.acquire(ctx, l.user, l.password, l.source)
			var refused *RejectedError
			switch {
			case s.err == nil:
				s.until = l.client.now().Add(min(age, l.maxAge))
			case errors.As(s.err, &refused):
				s.until = l.client.now().Add(rejectedFor)
			}
		}()
	}
	l.mu.Unlock()
	select {
	case <-s.done:
		return s.token, s.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (s *signIn) over(now time.Time, rejected string) bool {
	select {
	case <-s.done:
		return !now.Before(s.until) || s.err == nil && s.token == rejected
	default:
		return false
	}
}

// acquire signs in. The returned age is how long to use the token.
func (c *Client) acquire(ctx context.Context, user, password, source string) (token string, age time.Duration, err error) {
	result := "error"
	defer func() {
		if c.onLogin != nil {
			c.onLogin(result)
		}
	}()
	select {
	case c.signIns <- struct{}{}:
		defer func() { <-c.signIns }()
	case <-ctx.Done():
		return "", 0, ctx.Err()
	}
	body, err := json.Marshal(struct {
		User     string `json:"username"`
		Password string `json:"password"`
		Source   string `json:"authSource,omitempty"`
	}{user, password, source})
	if err != nil {
		return "", 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/api/auth/token/acquire", bytes.NewReader(body))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("sign in to Ops: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		result = "rejected"
		return "", 0, &RejectedError{User: user}
	default:
		return "", 0, fmt.Errorf("sign in to Ops: HTTP %d", resp.StatusCode)
	}
	var out struct {
		Token    string `json:"token"`
		Validity int64  `json:"validity"` // ms since 1970, by the clock of Ops
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", 0, fmt.Errorf("sign in to Ops: %w", err)
	}
	if out.Token == "" {
		return "", 0, errors.New("sign in to Ops: the answer has no token")
	}
	result = "ok"
	// If the clocks differ a lot, this can be anything. A token that expires
	// early is renewed when Ops refuses it.
	left := time.UnixMilli(out.Validity).Sub(c.now())
	return out.Token, max(time.Minute, left*4/5), nil
}

// userLogins remembers logins by a keyed hash of user name and password, so
// that a wrong password never finds the login of the right one.
type userLogins struct {
	mu     sync.Mutex
	secret [32]byte
	byKey  map[string]*userLogin
}

type userLogin struct {
	*passwordLogin
	used time.Time
}

func newUserLogins() *userLogins {
	u := &userLogins{byKey: map[string]*userLogin{}}
	rand.Read(u.secret[:]) // never fails
	return u
}

// UserLogin returns the login for credentials that came with a request. It does
// not check them: call Token for that.
func (c *Client) UserLogin(user, password string) Login {
	u := c.users
	h := hmac.New(sha256.New, u.secret[:])
	fmt.Fprintf(h, "%d:%s%s", len(user), user, password)
	key := hex.EncodeToString(h.Sum(nil))
	now := c.now()

	u.mu.Lock()
	defer u.mu.Unlock()
	l := u.byKey[key]
	if l == nil {
		oldest := ""
		for k, x := range u.byKey {
			if now.Sub(x.used) > userTokenAge {
				delete(u.byKey, k)
			} else if oldest == "" || x.used.Before(u.byKey[oldest].used) {
				oldest = k
			}
		}
		if len(u.byKey) >= maxLogins {
			delete(u.byKey, oldest)
		}
		l = &userLogin{passwordLogin: &passwordLogin{client: c, user: user, password: password, source: c.userSource, account: "user:" + key, maxAge: userTokenAge}}
		u.byKey[key] = l
	}
	l.used = now
	return l
}
