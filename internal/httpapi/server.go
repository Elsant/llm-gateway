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
	"time"

	"github.com/elsant/llm-gateway/internal/gateway"
	"github.com/elsant/llm-gateway/internal/pricing"
)

// Server holds the dependencies of the handlers. Build one with its fields
// set and serve Handler().
type Server struct {
	Provider gateway.Provider
	// Keys authenticates /v1/messages. Required: there is no anonymous mode,
	// since every request spends the gateway's own provider credit.
	Keys KeyStore
	// Prices is the model allowlist and the cost table: a request for a
	// model without a price is rejected. nil allows any model at cost 0
	// (tests only).
	Prices pricing.Table
	// Log receives one row per authenticated request. nil = not logged.
	Log RequestLogger
	// Spend reads month-to-date spend for clients with a budget. If it is
	// nil, a client with a budget is refused (500) rather than served
	// without a check: a forgotten dependency must not lift a spending cap.
	Spend SpendReader
	// Health, if set, is checked by GET /healthz (the database ping).
	Health func(context.Context) error
	// DefaultModel is used when a request has no "model".
	DefaultModel string
	Logger       *slog.Logger

	now func() time.Time // tests freeze the clock; nil = time.Now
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
	if s.Keys == nil {
		panic("httpapi: Server.Keys is required") // a wiring mistake, caught at startup
	}
	mux := http.NewServeMux()
	mux.Handle("POST /v1/messages", s.authenticate(http.HandlerFunc(s.handleMessages)))
	mux.HandleFunc("/v1/messages", methodNotAllowed(http.MethodPost))
	mux.HandleFunc("GET /healthz", s.handleHealth) // GET also matches HEAD
	mux.HandleFunc("/healthz", methodNotAllowed(http.MethodGet, http.MethodHead))
	mux.HandleFunc("/", handleNotFound)

	// Outermost first: the request ID exists before anything logs, and the
	// logger sees the 500 that recoverPanics writes.
	return chain(mux, s.withRequestID, s.logRequests, s.recoverPanics)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if s.Health != nil {
		if err := s.Health(r.Context()); err != nil {
			s.logger().ErrorContext(r.Context(), "health check failed", "err", err)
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
