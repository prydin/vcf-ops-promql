package api

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/util/annotations"
)

func (a *API) labelNames(w http.ResponseWriter, r *http.Request) {
	sels, limit, ok := a.discoverParams(w, r)
	if !ok {
		return
	}
	names, warn, err := a.Storage.LabelNames(r.Context(), sels)
	replyList(a, w, names, limit, warn, err)
}

func (a *API) labelValues(w http.ResponseWriter, r *http.Request) {
	sels, limit, ok := a.discoverParams(w, r)
	if !ok {
		return
	}
	name := r.PathValue("name")
	// Clients may escape names that were not legal before Prometheus 3.
	if strings.HasPrefix(name, "U__") {
		name = model.UnescapeName(name, model.ValueEncodingEscaping)
	}
	start := ""
	if name == labels.MetricName {
		for i := range sels {
			sels[i], start = typedSearch(sels[i])
		}
	}
	values, warn, err := a.Storage.LabelValues(r.Context(), name, sels)
	startingFirst(values, start)
	replyList(a, w, values, limit, warn, err)
}

func (a *API) series(w http.ResponseWriter, r *http.Request) {
	sels, limit, ok := a.discoverParams(w, r)
	if !ok {
		return
	}
	if len(sels) == 0 {
		a.badParam(w, "match[]", errors.New("at least one is needed"))
		return
	}
	var start int64
	if s := r.FormValue("start"); s != "" {
		t, err := parseTime(s)
		if err != nil {
			a.badParam(w, "start", err)
			return
		}
		start = t.UnixMilli()
	}
	sets, warn, err := a.Storage.Series(r.Context(), sels, start)
	replyList(a, w, sets, limit, warn, err)
}

func (a *API) metadata(w http.ResponseWriter, r *http.Request) {
	limit, err := parseLimit(r)
	if err != nil {
		a.badParam(w, "limit", err)
		return
	}
	infos, err := a.Storage.Metadata(r.Context())
	if err != nil {
		code, kind := classify(err)
		a.fail(w, code, kind, err)
		return
	}
	type entry struct {
		Type string `json:"type"`
		Help string `json:"help"`
		Unit string `json:"unit"`
	}
	metric := r.FormValue("metric")
	out := map[string][]entry{}
	for name, i := range infos {
		if metric != "" && metric != name {
			continue
		}
		if limit > 0 && len(out) >= limit {
			break
		}
		help := i.Description
		if help == "" {
			help = i.Name
		}
		// Ops does not mark counters, and nearly all stats are averages or states.
		out[name] = []entry{{Type: "gauge", Help: help, Unit: i.Unit}}
	}
	a.reply(w, http.StatusOK, response{Status: "success", Data: out})
}

// discoverParams reads match[] and limit. It has answered the request if ok is
// false.
func (a *API) discoverParams(w http.ResponseWriter, r *http.Request) (sels [][]*labels.Matcher, limit int, ok bool) {
	if err := r.ParseForm(); err != nil {
		a.fail(w, http.StatusBadRequest, "bad_data", err)
		return nil, 0, false
	}
	limit, err := parseLimit(r)
	if err != nil {
		a.badParam(w, "limit", err)
		return nil, 0, false
	}
	sels, err = a.Parser.ParseMetricSelectors(r.Form["match[]"])
	if err != nil {
		a.badParam(w, "match[]", err)
		return nil, 0, false
	}
	a.Log.Info("discovery", "user", a.user(r.Context()), "path", r.URL.Path, "match", r.Form["match[]"], "limit", limit)
	return sels, limit, true
}

func parseLimit(r *http.Request) (int, error) {
	s := r.FormValue("limit")
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err == nil && n < 0 {
		err = errors.New("must not be negative")
	}
	return n, err
}

// replyList answers with at most limit items, or all of them if limit is 0.
func replyList[T any](a *API, w http.ResponseWriter, items []T, limit int, warn annotations.Annotations, err error) {
	if err != nil {
		code, kind := classify(err)
		a.fail(w, code, kind, err)
		return
	}
	warnings, infos := warn.AsStrings("", 10, 10)
	if limit > 0 && len(items) > limit {
		items = items[:limit]
		warnings = append(warnings, fmt.Sprintf("results truncated to %d", limit))
	}
	if items == nil {
		items = []T{}
	}
	a.reply(w, http.StatusOK, response{Status: "success", Data: items, Warnings: warnings, Infos: infos})
}
