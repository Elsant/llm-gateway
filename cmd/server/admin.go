package main

import (
	"crypto/subtle"
	"net"
	"net/http"
	"net/http/pprof"
	"strings"

	"github.com/elsant/llm-gateway/internal/metrics"
)

// envAdminToken guards the admin listener. Environment only, like the
// provider key.
const envAdminToken = "GATEWAY_ADMIN_TOKEN"

// adminHandler serves operators, not clients: Prometheus metrics and pprof.
// It runs on its own listener (-admin-addr), so the public port never
// exposes profiles, and a firewall or a Kubernetes NetworkPolicy can keep
// the admin port internal.
//
// pprof matters for security: a CPU profile or execution trace burns CPU on
// demand, and heap profiles can contain request data. So the listener
// defaults to loopback, and binding it elsewhere requires a token.
func adminHandler(m *metrics.Metrics, token string) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", m.Handler())
	// Registered by hand: the net/http/pprof import also registers these
	// on http.DefaultServeMux (an init side effect), which this program
	// never serves.
	mux.HandleFunc("GET /debug/pprof/", pprof.Index) // heap, goroutine, allocs, block, mutex...
	mux.HandleFunc("GET /debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("GET /debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("POST /debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)
	if token == "" {
		return mux
	}
	return requireToken(token, mux)
}

// requireToken lets through only "Authorization: Bearer <token>". Here the
// secret is compared directly (API keys are looked up by hash instead), so
// the comparison must take the same time whatever the input:
// subtle.ConstantTimeCompare, not ==.
func requireToken(token string, next http.Handler) http.Handler {
	want := []byte(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(got), want) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="llm-gateway-admin"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isLoopback reports whether a listen address only accepts local
// connections. ":9090", "0.0.0.0:9090" and "[::]:9090" listen everywhere.
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
