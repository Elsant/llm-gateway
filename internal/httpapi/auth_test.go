package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/elsant/llm-gateway/internal/auth"
	"github.com/elsant/llm-gateway/internal/gateway"
	"github.com/elsant/llm-gateway/internal/provider/echo"
	"github.com/elsant/llm-gateway/internal/ratelimit"
	"github.com/elsant/llm-gateway/internal/store"
)

func TestAuth_Rejects(t *testing.T) {
	s, _ := newTestServer(echo.Provider{})
	h := s.Handler()
	for _, tt := range []struct {
		name   string
		header string
	}{
		{"no key", ""},
		{"malformed", "Bearer nope"},
		{"unknown key", "Bearer " + auth.NewKey().Plain},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(validBody))
			req.Header.Set("Content-Type", "application/json")
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized || decodeErrorBody(t, rec).Type != errUnauthorized {
				t.Errorf("got %d %s, want 401 unauthorized", rec.Code, rec.Body)
			}
			if rec.Header().Get("WWW-Authenticate") == "" {
				t.Error("401 without WWW-Authenticate")
			}
		})
	}
}

func TestAuth_HealthIsPublic(t *testing.T) {
	s, _ := newTestServer(echo.Provider{})
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("healthz without a key: %d", rec.Code)
	}
}

type brokenKeys struct{}

func (brokenKeys) ActiveKeyByHash(context.Context, []byte) (store.KeyOwner, error) {
	return store.KeyOwner{}, errors.New("connection refused")
}

func TestAuth_StoreFailureIs500(t *testing.T) {
	s, logs := newTestServer(echo.Provider{})
	s.Keys = brokenKeys{}
	rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", validBody)
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500 (a database outage is not the client's bad key)", rec.Code)
	}
	if !strings.Contains(logs.String(), "key lookup failed") {
		t.Errorf("not logged:\n%s", logs)
	}
}

func TestAuth_CallerReachesProvider(t *testing.T) {
	var gotCaller store.KeyOwner
	var gotClient string
	s, _ := newTestServer(providerFunc(func(ctx context.Context, _ gateway.Request) (gateway.Response, error) {
		gotCaller, _ = CallerFrom(ctx)
		gotClient = ratelimit.ClientFrom(ctx)
		return gateway.Response{}, nil
	}))
	// x-api-key works as well as Bearer.
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(validBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", testKey.Plain)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body)
	}
	if gotCaller != testOwner || gotClient != "42" {
		t.Errorf("caller = %+v, rate-limit client = %q; want %+v and 42", gotCaller, gotClient, testOwner)
	}
}

func TestAuth_RateLimitPerClient(t *testing.T) {
	limited := &ratelimit.Provider{Next: echo.Provider{}, Limiter: &ratelimit.Limiter{Rate: 0.001, Burst: 1}}
	s, _ := newTestServer(limited)
	h := s.Handler()
	if rec := do(t, h, http.MethodPost, "/v1/messages", validBody); rec.Code != http.StatusOK {
		t.Fatalf("first request: %d", rec.Code)
	}
	rec := do(t, h, http.MethodPost, "/v1/messages", validBody)
	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("second request: %d, want 429 from the client's own bucket", rec.Code)
	}
}

func TestHandler_RequiresKeys(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("Handler without Keys did not panic: an unauthenticated gateway must not start")
		}
	}()
	(&Server{Provider: echo.Provider{}}).Handler()
}
