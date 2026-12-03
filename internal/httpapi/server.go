// Package httpapi is the gateway's HTTP API: POST /v1/messages (plain JSON
// or a server-sent event stream) in front of any gateway.Provider.
//
// The wire format is the gateway's own, deliberately smaller than any
// provider's: content is a plain string, errors always have the same shape
// (see writeError). Clients don't change when a provider is swapped.
package httpapi

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/elsant/llm-gateway/internal/gateway"
)

// Server holds the dependencies of the handlers. Build one with its fields
// set and serve Handler().
type Server struct {
	Provider gateway.Provider
	// DefaultModel is used when a request has no "model".
	DefaultModel string
	Logger       *slog.Logger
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
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/messages", s.handleMessages)
	mux.HandleFunc("/v1/messages", methodNotAllowed(http.MethodPost))
	mux.HandleFunc("GET /healthz", handleHealth) // GET also matches HEAD
	mux.HandleFunc("/healthz", methodNotAllowed(http.MethodGet, http.MethodHead))
	mux.HandleFunc("/", handleNotFound)

	// Outermost first: the request ID exists before anything logs, and the
	// logger sees the 500 that recoverPanics writes.
	return chain(mux, s.withRequestID, s.logRequests, s.recoverPanics)
}

func handleHealth(w http.ResponseWriter, _ *http.Request) {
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
