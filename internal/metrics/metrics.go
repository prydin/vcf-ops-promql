// Package metrics has the Prometheus metrics about opsql itself.
package metrics

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics are for all Ops instances. The label instance is taken by the
// scraping server, so ours is ops.
type Metrics struct {
	registry *prometheus.Registry
	requests *prometheus.HistogramVec
	calls    *prometheus.HistogramVec
	logins   *prometheus.CounterVec
	cache    *prometheus.CounterVec
}

// New returns metrics on a registry of their own.
func New() *Metrics {
	buckets := []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120}
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		requests: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "opsql_http_request_duration_seconds", Help: "Time to answer a request, by endpoint and HTTP status.", Buckets: buckets,
		}, []string{"ops", "endpoint", "code"}),
		calls: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "opsql_ops_call_duration_seconds", Help: `Time of a call to Ops, by endpoint and HTTP status. The code is "error" if there was no answer.`, Buckets: buckets,
		}, []string{"ops", "endpoint", "code"}),
		logins: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "opsql_ops_logins_total", Help: "Logins to Ops, by result: ok, rejected or error.",
		}, []string{"ops", "result"}),
		cache: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "opsql_cache_requests_total", Help: "Lookups in the caches, by result: hit or miss.",
		}, []string{"ops", "cache", "result"}),
	}
	m.registry.MustRegister(m.requests, m.calls, m.logins, m.cache,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return m
}

// Handler serves the metrics.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// OnRequest returns a function that counts requests for one Ops instance.
func (m *Metrics) OnRequest(ops string) func(endpoint, code string, d time.Duration) {
	return func(endpoint, code string, d time.Duration) {
		m.requests.WithLabelValues(ops, endpoint, code).Observe(d.Seconds())
	}
}

// OnCall returns a function that counts calls to one Ops instance.
func (m *Metrics) OnCall(ops string) func(endpoint, code string, d time.Duration) {
	return func(endpoint, code string, d time.Duration) {
		m.calls.WithLabelValues(ops, endpoint, code).Observe(d.Seconds())
	}
}

// OnLogin returns a function that counts logins to one Ops instance.
func (m *Metrics) OnLogin(ops string) func(result string) {
	return func(result string) { m.logins.WithLabelValues(ops, result).Inc() }
}

// OnCache returns a function that counts cache lookups for one Ops instance.
func (m *Metrics) OnCache(ops string) func(cache string, hit bool) {
	return func(cache string, hit bool) {
		result := "miss"
		if hit {
			result = "hit"
		}
		m.cache.WithLabelValues(ops, cache, result).Inc()
	}
}
