package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/elsant/llm-gateway/internal/auth"
	"github.com/elsant/llm-gateway/internal/logctx"
	"github.com/elsant/llm-gateway/internal/ratelimit"
	"github.com/elsant/llm-gateway/internal/store"
)

// KeyStore looks up API keys. *store.Store implements it; tests use a map.
// Declared here, where it is used, with only the one method the handler
// needs.
type KeyStore interface {
	ActiveKeyByHash(ctx context.Context, hash []byte) (store.KeyOwner, error)
}

type callerKey struct{}

// CallerFrom returns the owner of the API key the request was made with.
// ok is false outside authenticated routes.
func CallerFrom(ctx context.Context) (store.KeyOwner, bool) {
	c, ok := ctx.Value(callerKey{}).(store.KeyOwner)
	return c, ok
}

// authenticate lets a request through only with an active API key. The key
// owner goes into the context twice: for the handler (CallerFrom) and as
// the rate-limit client ID (ratelimit.WithClient), so the limiter in front
// of the provider needs no knowledge of HTTP.
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := auth.FromRequest(r)
		if !ok {
			unauthorized(w, "missing or malformed API key: send Authorization: Bearer lgw_...")
			return
		}
		// Timing: the lookup is by SHA-256 through a unique index, so how
		// long it takes depends on the hash, which an attacker can't steer
		// toward a real key. No constant-time compare is needed.
		owner, err := s.Keys.ActiveKeyByHash(r.Context(), auth.Hash(key))
		switch {
		case errors.Is(err, store.ErrNotFound):
			unauthorized(w, "invalid or revoked API key")
			return
		case err != nil:
			s.logger().ErrorContext(r.Context(), "key lookup failed", "err", err)
			writeError(w, http.StatusInternalServerError, errInternal, "internal error")
			return
		}
		ctx := context.WithValue(r.Context(), callerKey{}, owner)
		ctx = ratelimit.WithClient(ctx, strconv.FormatInt(owner.ClientID, 10))
		ctx = logctx.With(ctx, "client_id", owner.ClientID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func unauthorized(w http.ResponseWriter, msg string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="llm-gateway"`)
	writeError(w, http.StatusUnauthorized, errUnauthorized, msg)
}
