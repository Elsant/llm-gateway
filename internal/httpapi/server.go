// Package httpapi is the gateway's HTTP API: POST /v1/messages (plain JSON
// or a server-sent event stream) in front of any gateway.Provider.
//
// The wire format is the gateway's own, deliberately smaller than any
// provider's: content is a plain string, errors always have the same shape
// (see writeError). Clients don't change when a provider is swapped.
package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/elsant/llm-gateway/internal/billing"
	"github.com/elsant/llm-gateway/internal/gateway"
	"github.com/elsant/llm-gateway/internal/metrics"
)

// Server holds the dependencies of the handlers. Build one with its fields
// set and serve Handler().
type Server struct {
	Provider gateway.Provider
	// Keys authenticates /v1/messages. Required: there is no anonymous mode,
	// since every request spends the gateway's own provider credit.
	Keys KeyStore
	// Billing admits requests (model allowlist, budget) and records them
	// with their cost. Required, like Keys.
	Billing *billing.Service
	// History serves GET /v1/usage and GET /v1/requests, a client's view of
	// its own request log. nil = those routes don't exist.
	History History
	// Ready, if set, is checked by GET /readyz (the database ping).
	Ready func(context.Context) error
	// DefaultModel is used when a request has no "model".
	DefaultModel string
	// Metrics, if set, records HTTP and streaming metrics.
	Metrics *metrics.Metrics
	// Logger is wrapped in a logctx.Handler, so lines logged with a
	// request's context carry its request_id and client_id.
	Logger *slog.Logger

	draining atomic.Bool
}

// Handler returns the routes wrapped in the middleware chain.
//
// Since Go 1.22 the standard mux matches methods and path wildcards
// ("POST /v1/messages", "GET /items/{id}"), so no third-party router is
// needed. It would also answer 404 and 405 itself, but in plain text; the
// catch-all routes below keep every error in the JSON shape. A pattern with
// a method is more specific than the same path without one, so "POST
// /v1/messages" still wins for POST.
func (s *Server) Handler() http.Handler {
	if s.Keys == nil || s.Billing == nil {
		panic("httpapi: Server.Keys and Server.Billing are required") // a wiring mistake, caught at startup
	}
	mux := http.NewServeMux()
	// Every route is instrumented under its own pattern: a bounded route
	// label, unlike the raw path (which a client can make anything).
	handle := func(pattern string, h http.Handler) { mux.Handle(pattern, s.Metrics.Instrument(pattern, h)) }
	handle("POST /v1/messages", s.authenticate(http.HandlerFunc(s.handleMessages)))
	handle("/v1/messages", methodNotAllowed(http.MethodPost))
	if s.History != nil {
		handle("GET /v1/usage", s.authenticate(http.HandlerFunc(s.handleUsage)))
		handle("/v1/usage", methodNotAllowed(http.MethodGet, http.MethodHead))
		handle("GET /v1/requests", s.authenticate(http.HandlerFunc(s.handleRequests)))
		handle("/v1/requests", methodNotAllowed(http.MethodGet, http.MethodHead))
	}
	handle("GET /healthz", http.HandlerFunc(handleLive)) // GET also matches HEAD
	handle("/healthz", methodNotAllowed(http.MethodGet, http.MethodHead))
	handle("GET /readyz", http.HandlerFunc(s.handleReady))
	handle("/readyz", methodNotAllowed(http.MethodGet, http.MethodHead))
	handle("/", http.HandlerFunc(handleNotFound))

	// Outermost first: the request ID exists before anything logs, and the
	// logger sees the 500 that recoverPanics writes.
	return chain(mux, s.withRequestID, s.logRequests, s.recoverPanics)
}

// Drain makes /readyz fail from now on, so a load balancer stops sending
// new requests before the server shuts down. Requests keep being served.
func (s *Server) Drain() { s.draining.Store(true) }

// handleLive answers liveness probes: the process is up and serving HTTP.
// It deliberately checks nothing else. If it pinged the database, a
// database outage would fail every replica's liveness probe and the
// orchestrator would restart them all, which fixes nothing and drops
// in-flight streams.
func handleLive(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleReady answers readiness probes: should this replica get traffic?
// Not while draining for shutdown, and not without its database.
func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if s.draining.Load() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "draining"})
		return
	}
	if s.Ready != nil {
		if err := s.Ready(r.Context()); err != nil {
			s.logger().ErrorContext(r.Context(), "readiness check failed", "err", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func methodNotAllowed(allowed ...string) http.HandlerFunc {
	allow := strings.Join(allowed, ", ")
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", allow)
		writeError(w, http.StatusMethodNotAllowed, errMethodNotAllowed, r.Method+" not allowed, use "+allow)
	}
}

func handleNotFound(w http.ResponseWriter, r *http.Request) {
	writeError(w, http.StatusNotFound, errNotFound, "no route for "+r.Method+" "+r.URL.Path)
}
