// Package metrics exposes the gateway's Prometheus metrics: RED metrics
// for HTTP (rate, errors, duration), LLM-specific latency (time to first
// token) and business counters (tokens, cost).
//
// A Metrics value owns its registry instead of using the global default:
// tests create as many as they like without "duplicate registration"
// panics, and nothing a dependency registers globally leaks into /metrics.
//
// Labels are bounded on purpose: route is the mux pattern
// ("POST /v1/messages"), never the raw path; model only takes values that
// passed the price-table allowlist. A label with unbounded values (a path
// with IDs, a client ID) makes a new time series per value and is how
// Prometheus servers run out of memory.
package metrics

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/elsant/llm-gateway/internal/gateway"
)

// latencyBuckets fit LLM calls: tens of milliseconds for errors and tiny
// prompts up to minutes for long streams. The default buckets top out at
// 10 s, which would put most real requests in +Inf.
var latencyBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 60, 120}

// Metrics holds the collectors. The zero value is not usable; call New. A
// nil *Metrics is: every method is a no-op, so callers don't need checks.
type Metrics struct {
	registry *prometheus.Registry

	httpRequests *prometheus.CounterVec
	httpDuration *prometheus.HistogramVec
	httpInFlight prometheus.Gauge
	streams      prometheus.Gauge
	firstToken   *prometheus.HistogramVec
	tokens       *prometheus.CounterVec
	cost         *prometheus.CounterVec
}

// New creates the collectors in a fresh registry, with the Go runtime and
// process collectors (goroutines, GC, memory, open fds) included.
func New() *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		httpRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_http_requests_total",
			Help: "HTTP requests by route, method and status code.",
		}, []string{"route", "method", "code"}),
		httpDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "gateway_http_request_duration_seconds",
			Help:    "Time to serve an HTTP request, streams included, by route and method.",
			Buckets: latencyBuckets,
		}, []string{"route", "method"}),
		httpInFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gateway_http_in_flight_requests",
			Help: "HTTP requests being served right now.",
		}),
		streams: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gateway_streams_active",
			Help: "SSE streams open right now.",
		}),
		firstToken: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "gateway_stream_first_token_seconds",
			Help:    "Time from request to the first streamed token, by requested model.",
			Buckets: latencyBuckets,
		}, []string{"model"}),
		tokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_tokens_total",
			Help: "Tokens billed, by model and direction (input or output).",
		}, []string{"model", "direction"}),
		cost: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_cost_micro_usd_total",
			Help: "Cost billed to clients in micro-USD, by model.",
		}, []string{"model"}),
	}
	m.registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.httpRequests, m.httpDuration, m.httpInFlight, m.streams, m.firstToken, m.tokens, m.cost,
	)
	return m
}

// Handler serves the metrics in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{Registry: m.registry})
}

// Registry is the registry the collectors live in, for tests and for
// registering more collectors.
func (m *Metrics) Registry() *prometheus.Registry { return m.registry }

// Instrument wraps h, served under the mux pattern route, with the HTTP
// metrics. One wrapper per route, so the route label is the pattern as
// registered, never the raw path.
func (m *Metrics) Instrument(route string, h http.Handler) http.Handler {
	if m == nil {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.httpInFlight.Inc()
		defer m.httpInFlight.Dec()
		start := time.Now()
		cw := &codeWriter{ResponseWriter: w}
		panicked := true
		defer func() {
			// A panic passes through untouched (the recovery middleware
			// above turns it into a 500); it is counted as that 500.
			code := cw.code
			switch {
			case panicked:
				code = http.StatusInternalServerError
			case code == 0:
				code = http.StatusOK // handler wrote nothing
			}
			m.observe(route, r.Method, code, start)
		}()
		h.ServeHTTP(cw, r)
		panicked = false
	})
}

func (m *Metrics) observe(route, method string, code int, start time.Time) {
	method = methodLabel(method)
	m.httpRequests.WithLabelValues(route, method, strconv.Itoa(code)).Inc()
	m.httpDuration.WithLabelValues(route, method).Observe(time.Since(start).Seconds())
}

// methodLabel bounds the method label. net/http accepts any token as a
// method ("FOO", "X1", ...), so the raw value would let a client create
// series at will, even on the 404 route.
func methodLabel(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodOptions, http.MethodConnect, http.MethodTrace:
		return method
	default:
		return "OTHER"
	}
}

// StreamStarted counts an open stream; call the returned func when it ends.
func (m *Metrics) StreamStarted() (done func()) {
	if m == nil {
		return func() {}
	}
	m.streams.Inc()
	return m.streams.Dec
}

// FirstToken records the time from the request's start to the first
// streamed token: what a user waiting for text actually feels.
func (m *Metrics) FirstToken(model string, start time.Time) {
	if m == nil {
		return
	}
	m.firstToken.WithLabelValues(model).Observe(time.Since(start).Seconds())
}

// Billed adds a billed request's tokens and cost.
func (m *Metrics) Billed(model string, u gateway.Usage, costMicroUSD int64) {
	if m == nil || model == "" {
		return
	}
	m.tokens.WithLabelValues(model, "input").Add(float64(u.InputTokens))
	m.tokens.WithLabelValues(model, "output").Add(float64(u.OutputTokens))
	m.cost.WithLabelValues(model).Add(float64(costMicroUSD))
}

// codeWriter remembers the status code. Unwrap keeps Flush reachable
// through http.ResponseController, which streaming needs.
type codeWriter struct {
	http.ResponseWriter
	code int
}

func (w *codeWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *codeWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *codeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
