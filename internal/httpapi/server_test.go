package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.uber.org/goleak"

	"github.com/elsant/llm-gateway/internal/auth"
	"github.com/elsant/llm-gateway/internal/billing"
	"github.com/elsant/llm-gateway/internal/gateway"
	"github.com/elsant/llm-gateway/internal/metrics"
	"github.com/elsant/llm-gateway/internal/provider/echo"
	"github.com/elsant/llm-gateway/internal/store"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// providerFunc adapts a function to gateway.Provider.
type providerFunc func(context.Context, gateway.Request) (gateway.Response, error)

func (f providerFunc) Complete(ctx context.Context, req gateway.Request) (gateway.Response, error) {
	return f(ctx, req)
}

func failing(err error) gateway.Provider {
	return providerFunc(func(context.Context, gateway.Request) (gateway.Response, error) {
		return gateway.Response{}, err
	})
}

// testKey is the one valid API key of newTestServer's key store.
var testKey = auth.NewKey()

var testOwner = store.KeyOwner{KeyID: 7, ClientID: 42, ClientName: "acme"}

// keyMap is an in-memory KeyStore.
type keyMap map[string]store.KeyOwner

func (m keyMap) ActiveKeyByHash(_ context.Context, hash []byte) (store.KeyOwner, error) {
	if o, ok := m[string(hash)]; ok {
		return o, nil
	}
	return store.KeyOwner{}, store.ErrNotFound
}

// logSink is an in-memory billing.Store: it keeps the rows and answers
// spend queries with a fixed amount.
type logSink struct {
	mu       sync.Mutex
	rows     []store.RequestLog
	err      error
	spent    int64
	spendErr error
}

func (l *logSink) ClientSpend(context.Context, int64, time.Time) (int64, error) {
	return l.spent, l.spendErr
}

func (l *logSink) LogRequest(ctx context.Context, r store.RequestLog) error {
	if ctx.Err() != nil {
		return ctx.Err() // a canceled ctx would make a real insert fail too
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rows = append(l.rows, r)
	return l.err
}

func (l *logSink) only(t *testing.T) store.RequestLog {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.rows) != 1 {
		t.Fatalf("logged %d rows, want 1: %+v", len(l.rows), l.rows)
	}
	return l.rows[0]
}

func newTestServer(p gateway.Provider) (*Server, *bytes.Buffer) {
	var logs bytes.Buffer
	return &Server{
		Provider:     p,
		Keys:         keyMap{string(testKey.Hash): testOwner},
		Billing:      &billing.Service{}, // any model, free, not logged
		DefaultModel: "default-model",
		Logger:       slog.New(slog.NewJSONHandler(&logs, nil)),
	}, &logs
}

// do sends an authenticated JSON request.
func do(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testKey.Plain)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeErrorBody(t *testing.T, rec *httptest.ResponseRecorder) errorDetail {
	t.Helper()
	var body errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("error body is not JSON: %v\n%s", err, rec.Body)
	}
	return body.Error
}

const validBody = `{"max_tokens": 16, "messages": [{"role": "user", "content": "hi there"}]}`

func TestMessages_OK(t *testing.T) {
	s, _ := newTestServer(echo.Provider{})
	rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", validBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	var got messageResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := messageResponse{Model: echo.Model, Content: "hi there", StopReason: "end_turn", Usage: usage{InputTokens: 2, OutputTokens: 2}}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestMessages_MapsRequest(t *testing.T) {
	var got gateway.Request
	s, _ := newTestServer(providerFunc(func(_ context.Context, req gateway.Request) (gateway.Response, error) {
		got = req
		return gateway.Response{}, nil
	}))
	body := `{"max_tokens": 5, "system": "be brief", "messages": [
		{"role": "user", "content": "q1"}, {"role": "assistant", "content": "a1"}, {"role": "user", "content": "q2"}]}`
	if rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", body); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}
	if got.Model != "default-model" || got.MaxTokens != 5 || got.System != "be brief" || len(got.Messages) != 3 ||
		got.Messages[1] != (gateway.Message{Role: gateway.RoleAssistant, Text: "a1"}) {
		t.Errorf("provider got %+v", got)
	}

	body = `{"model": "m2", "max_tokens": 5, "messages": [{"role": "user", "content": "q"}]}`
	do(t, s.Handler(), http.MethodPost, "/v1/messages", body)
	if got.Model != "m2" {
		t.Errorf("model = %q, want the request's own m2", got.Model)
	}
}

func TestMessages_BadRequests(t *testing.T) {
	s, _ := newTestServer(echo.Provider{})
	tests := []struct {
		name       string
		body       string
		wantStatus int
		wantMsg    string            // substring of error.message
		wantFields map[string]string // exact, when set
	}{
		{"empty body", ``, 400, "body must not be empty", nil},
		{"malformed", `{"max_tokens": }`, 400, "malformed JSON at byte", nil},
		{"truncated", `{"max_tokens": 1`, 400, "unexpected end of body", nil},
		{"not an object", `[1, 2]`, 400, "body must be a JSON object", nil},
		{"wrong type", `{"max_tokens": "16"}`, 400, `field "max_tokens" must be a number, got string`, nil},
		{"unknown field", `{"max_token": 16}`, 400, `unknown field "max_token"`, nil},
		{"two objects", validBody + validBody, 400, "single JSON object", nil},
		{"too large", `{"system": "` + strings.Repeat("x", maxBodyBytes) + `"}`, 413, "must not exceed", nil},
		{"validation", `{"max_tokens": 0, "messages": [{"role": "bot", "content": " "}, {"role": "assistant", "content": "a"}]}`, 400, "see fields",
			map[string]string{
				"max_tokens":          "must be positive",
				"messages[0].role":    `must be "user" or "assistant"`,
				"messages[0].content": "must not be empty",
				"messages[1].role":    `the last message must be from "user"`,
			}},
		{"no messages", `{"max_tokens": 1}`, 400, "see fields", map[string]string{"messages": "must not be empty"}},
		{"max_tokens over limit", `{"max_tokens": 1000000, "messages": [{"role": "user", "content": "q"}]}`, 400, "see fields",
			map[string]string{"max_tokens": "must not exceed 64000"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", tt.body)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tt.wantStatus, rec.Body)
			}
			got := decodeErrorBody(t, rec)
			if !strings.Contains(got.Message, tt.wantMsg) {
				t.Errorf("message = %q, want it to contain %q", got.Message, tt.wantMsg)
			}
			if tt.wantFields != nil && !mapsEqual(got.Fields, tt.wantFields) {
				t.Errorf("fields = %v\nwant     %v", got.Fields, tt.wantFields)
			}
		})
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestMessages_ContentType(t *testing.T) {
	s, _ := newTestServer(echo.Provider{})
	for _, tt := range []struct {
		ct   string
		want int
	}{
		{"application/json", http.StatusOK},
		{"application/json; charset=utf-8", http.StatusOK},
		{"", http.StatusUnsupportedMediaType}, // what a cross-site Blob POST sends
		{"text/plain", http.StatusUnsupportedMediaType},
		{"application/x-www-form-urlencoded", http.StatusUnsupportedMediaType},
		{"application/jsonx", http.StatusUnsupportedMediaType},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(validBody))
		req.Header.Set("Authorization", "Bearer "+testKey.Plain)
		if tt.ct != "" {
			req.Header.Set("Content-Type", tt.ct)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != tt.want {
			t.Errorf("Content-Type %q: status = %d, want %d", tt.ct, rec.Code, tt.want)
		}
	}
}

func TestMessages_ProviderErrors(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantType   string
	}{
		{"rate limited", &gateway.APIError{Status: 429, Type: "rate_limit_error"}, 429, errRateLimited},
		{"our own rate limit", gateway.ErrRateLimited, 429, errRateLimited},
		{"provider says bad request", &gateway.APIError{Status: 400, Message: "model: not found"}, 400, errInvalidRequest},
		{"gateway key invalid", &gateway.APIError{Status: 401, Message: "invalid x-api-key"}, 502, errUpstream},
		{"provider overloaded", &gateway.APIError{Status: 529}, 502, errUpstream},
		{"network", errors.New("dial tcp: connection refused"), 502, errUpstream},
		{"timeout", context.DeadlineExceeded, 504, errUpstreamTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, logs := newTestServer(failing(tt.err))
			rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", validBody)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tt.wantStatus)
			}
			got := decodeErrorBody(t, rec)
			if got.Type != tt.wantType {
				t.Errorf("type = %q, want %q", got.Type, tt.wantType)
			}
			if strings.Contains(got.Message, "x-api-key") {
				t.Errorf("upstream auth details leaked to the client: %q", got.Message)
			}
			if !strings.Contains(logs.String(), "provider failed") {
				t.Errorf("provider error not logged:\n%s", logs)
			}
		})
	}
}

func TestRoutes(t *testing.T) {
	s, _ := newTestServer(echo.Provider{})
	h := s.Handler()

	if rec := do(t, h, http.MethodGet, "/healthz", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Errorf("healthz: %d %s", rec.Code, rec.Body)
	}
	rec := do(t, h, http.MethodGet, "/nope", "")
	if rec.Code != http.StatusNotFound || decodeErrorBody(t, rec).Type != errNotFound {
		t.Errorf("unknown path: %d %s", rec.Code, rec.Body)
	}
	rec = do(t, h, http.MethodGet, "/v1/messages", "")
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") == "" {
		t.Errorf("GET /v1/messages: %d, Allow %q", rec.Code, rec.Header().Get("Allow"))
	}
}

func TestRequestID(t *testing.T) {
	s, logs := newTestServer(echo.Provider{})
	h := s.Handler()

	rec := do(t, h, http.MethodGet, "/healthz", "")
	generated := rec.Header().Get("X-Request-ID")
	if len(generated) != 16 {
		t.Errorf("generated ID = %q, want 16 hex chars", generated)
	}
	if !strings.Contains(logs.String(), `"request_id":"`+generated+`"`) {
		t.Errorf("log line lacks the request ID:\n%s", logs)
	}

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("X-Request-ID", "client-abc.1")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("X-Request-ID"); got != "client-abc.1" {
		t.Errorf("client ID not kept: %q", got)
	}

	req.Header.Set("X-Request-ID", "bad\nid")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("X-Request-ID"); got == "bad\nid" || len(got) != 16 {
		t.Errorf("unsafe client ID accepted: %q", got)
	}
}

func TestRecoverPanics(t *testing.T) {
	s, logs := newTestServer(providerFunc(func(context.Context, gateway.Request) (gateway.Response, error) {
		panic("boom")
	}))
	rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", validBody)
	if rec.Code != http.StatusInternalServerError || decodeErrorBody(t, rec).Type != errInternal {
		t.Errorf("got %d %s, want a JSON 500", rec.Code, rec.Body)
	}
	if !strings.Contains(logs.String(), `"panic":"boom"`) || !strings.Contains(logs.String(), `"status":500`) {
		t.Errorf("panic or its 500 not logged:\n%s", logs)
	}
}

func TestRecoverPanics_AbortHandlerPropagates(t *testing.T) {
	s, _ := newTestServer(providerFunc(func(context.Context, gateway.Request) (gateway.Response, error) {
		panic(http.ErrAbortHandler)
	}))
	defer func() {
		if v := recover(); v != http.ErrAbortHandler { //nolint:errorlint // comparing the panic value itself
			t.Errorf("recovered %v, want http.ErrAbortHandler re-panicked", v)
		}
	}()
	do(t, s.Handler(), http.MethodPost, "/v1/messages", validBody)
}

func TestLogsCarryRequestAndClient(t *testing.T) {
	// "provider failed" is logged deep in the handler, without passing any
	// IDs: logctx adds them from the context.
	s, logs := newTestServer(failing(errors.New("dial tcp: refused")))
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(validBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testKey.Plain)
	req.Header.Set("X-Request-ID", "trace-1")
	s.Handler().ServeHTTP(httptest.NewRecorder(), req)

	var found bool
	for line := range strings.Lines(logs.String()) {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		if entry["msg"] == "provider failed" {
			found = true
			if entry["request_id"] != "trace-1" || entry["client_id"] != 42.0 {
				t.Errorf("provider failure logged without IDs: %s", line)
			}
		}
	}
	if !found {
		t.Errorf("no provider failure logged:\n%s", logs)
	}
}

func TestMetrics_RouteLabels(t *testing.T) {
	s, _ := newTestServer(echo.Provider{})
	s.Metrics = metrics.New()
	h := s.Handler()
	do(t, h, http.MethodPost, "/v1/messages", validBody)
	do(t, h, http.MethodGet, "/no/such/path/123", "")
	do(t, h, http.MethodGet, "/no/such/path/456", "")
	do(t, h, http.MethodPost, "/v1/messages", streamBody)

	if err := testutil.GatherAndCompare(s.Metrics.Registry(), strings.NewReader(`
# HELP gateway_http_requests_total HTTP requests by route, method and status code.
# TYPE gateway_http_requests_total counter
gateway_http_requests_total{code="200",method="POST",route="POST /v1/messages"} 2
gateway_http_requests_total{code="404",method="GET",route="/"} 2
`), "gateway_http_requests_total"); err != nil {
		t.Error(err) // unknown paths share route "/": no series per path
	}
	if n, _ := testutil.GatherAndCount(s.Metrics.Registry(), "gateway_stream_first_token_seconds"); n != 1 {
		t.Errorf("first-token series = %d, want 1 from the stream", n)
	}
}
