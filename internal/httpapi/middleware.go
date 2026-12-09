package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"regexp"
	"runtime/debug"
	"time"

	"github.com/elsant/llm-gateway/internal/logctx"
)

// middleware wraps a handler with behavior that runs around it. It is just
// a function, as in chi and most Go code: no framework interface needed.
type middleware func(http.Handler) http.Handler

// chain applies mws so that the first one is the outermost:
// chain(h, a, b) == a(b(h)).
func chain(h http.Handler, mws ...middleware) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}

func (s *Server) logger() *slog.Logger {
	if s.Logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return slog.New(logctx.NewHandler(s.Logger.Handler())) // no-op if already wrapped
}

type requestIDKey struct{}

// RequestID returns the ID withRequestID gave the request, or "".
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// validRequestID limits what a client may pass in X-Request-ID: it ends up
// in logs, so no newlines or unbounded lengths.
var validRequestID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// withRequestID gives every request an ID: the client's X-Request-ID if it
// sent a sane one (so a trace spans services), otherwise a random one. The
// ID is echoed in the response header and, through logctx, attached to every
// line logged with the request's context, in any package.
func (s *Server) withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if !validRequestID.MatchString(id) {
			var b [8]byte
			_, _ = rand.Read(b[:]) // never fails (crypto/rand docs, Go 1.24+)
			id = hex.EncodeToString(b[:])
		}
		w.Header().Set("X-Request-ID", id)
		ctx := context.WithValue(r.Context(), requestIDKey{}, id)
		ctx = logctx.With(ctx, "request_id", id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// statusRecorder remembers the status and size of a response for the log.
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (rec *statusRecorder) WriteHeader(status int) {
	if rec.status == 0 {
		rec.status = status
	}
	rec.ResponseWriter.WriteHeader(status)
}

func (rec *statusRecorder) Write(b []byte) (int, error) {
	if rec.status == 0 {
		rec.status = http.StatusOK // Write without WriteHeader means 200
	}
	n, err := rec.ResponseWriter.Write(b)
	rec.bytes += n
	return n, err
}

// Unwrap lets http.ResponseController reach the real writer's Flush,
// deadlines and so on. Without it wrapping would silently break streaming.
func (rec *statusRecorder) Unwrap() http.ResponseWriter { return rec.ResponseWriter }

// logRequests writes one line per request after it finishes.
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		if rec.status == 0 {
			rec.status = http.StatusOK // handler wrote nothing at all
		}
		// request_id comes from the context (logctx); client_id is not
		// there: authenticate adds it to a context below this one.
		s.logger().Log(r.Context(), slogLevel(rec.status), "request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"bytes", rec.bytes,
			"duration_ms", float64(time.Since(start).Microseconds())/1000,
		)
	})
}

func slogLevel(status int) slog.Level {
	switch {
	case status >= 500:
		return slog.LevelError
	case status >= 400:
		return slog.LevelWarn
	default:
		return slog.LevelInfo
	}
}

// recoverPanics turns a panic in a handler into a logged 500 instead of a
// dropped connection. net/http would recover too, but it only prints to
// stderr and the client gets an empty reply.
func (s *Server) recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if v == http.ErrAbortHandler { //nolint:errorlint // sentinel compared as a panic value, not a wrapped error
				panic(v) // the documented way to abort a response; let net/http handle it
			}
			s.logger().ErrorContext(r.Context(), "panic", "panic", v, "stack", string(debug.Stack()))
			// If the handler already started the body this header is
			// ignored and the client sees a truncated response; still logged.
			writeError(w, http.StatusInternalServerError, errInternal, "internal error")
		}()
		next.ServeHTTP(w, r)
	})
}
