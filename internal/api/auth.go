package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/prydin/ops-query/internal/ops"
)

// auth runs a request as the Ops account whose name and password came with it.
// Without any it runs as the service account, if that is allowed. Credentials
// that do not work never fall back to the service account.
func (a *API) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		client := a.Storage.Client
		user, password, basic := r.BasicAuth()
		switch {
		case basic && user != "" && password != "":
			login := client.UserLogin(user, password)
			if _, err := login.Token(r.Context(), ""); err != nil {
				a.Log.Warn("login failed", "user", user, "remote", r.RemoteAddr, "err", err)
				var rejected *ops.RejectedError
				if errors.As(err, &rejected) {
					a.unauthorized(w, err)
				} else {
					a.fail(w, http.StatusBadGateway, "unavailable", err)
				}
				return
			}
			r = r.WithContext(ops.WithLogin(r.Context(), login))
		case basic:
			a.unauthorized(w, errors.New("the user name and the password may not be empty"))
			return
		case r.Header.Get("Authorization") != "":
			a.unauthorized(w, errors.New("only HTTP Basic credentials work here, with an Ops user name and password"))
			return
		case a.RequireLogin || !client.HasLogin():
			a.unauthorized(w, ops.ErrNoLogin)
			return
		}
		next(w, r)
	}
}

func (a *API) unauthorized(w http.ResponseWriter, err error) {
	w.Header().Set("WWW-Authenticate", `Basic realm="VCF Operations", charset="UTF-8"`)
	a.fail(w, http.StatusUnauthorized, "unauthorized", err)
}

func (a *API) user(ctx context.Context) string { return a.Storage.Client.User(ctx) }

// observed tells OnRequest about each request.
func (a *API) observed(endpoint string, next http.HandlerFunc) http.HandlerFunc {
	if a.OnRequest == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		s := &statusWriter{ResponseWriter: w, code: http.StatusOK}
		begun := time.Now()
		defer func() { a.OnRequest(endpoint, strconv.Itoa(s.code), time.Since(begun)) }()
		next(s, r)
	}
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(code int) {
	w.code = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
