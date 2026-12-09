package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/elsant/llm-gateway/internal/gateway"
)

func TestInstrument_CountsByRouteAndCode(t *testing.T) {
	m := New()
	h := m.Instrument("GET /items/{id}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/items/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	for _, path := range []string{"/items/1", "/items/2", "/items/missing"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}
	if got := testutil.ToFloat64(m.httpRequests.WithLabelValues("GET /items/{id}", "GET", "200")); got != 2 {
		t.Errorf("200s = %v, want 2 (both paths under one route label)", got)
	}
	if got := testutil.ToFloat64(m.httpRequests.WithLabelValues("GET /items/{id}", "GET", "404")); got != 1 {
		t.Errorf("404s = %v, want 1", got)
	}
	if n := testutil.CollectAndCount(m.httpDuration); n != 1 {
		t.Errorf("duration series = %d, want 1", n)
	}
	if got := testutil.ToFloat64(m.httpInFlight); got != 0 {
		t.Errorf("in flight after the requests = %v", got)
	}
}

func TestInstrument_PanicCountsAs500(t *testing.T) {
	m := New()
	h := m.Instrument("/boom", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	func() {
		defer func() {
			if recover() == nil {
				t.Error("panic swallowed; the recovery middleware must still see it")
			}
		}()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/boom", nil))
	}()
	if got := testutil.ToFloat64(m.httpRequests.WithLabelValues("/boom", "GET", "500")); got != 1 {
		t.Errorf("500s = %v, want 1", got)
	}
}

func TestInstrument_KeepsFlush(t *testing.T) {
	m := New()
	h := m.Instrument("/s", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("Flush through the wrapper: %v", err)
		}
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/s", nil))
}

func TestBusinessMetrics(t *testing.T) {
	m := New()
	m.Billed("claude-opus-5-5", gateway.Usage{InputTokens: 100, OutputTokens: 50}, 1400)
	m.Billed("claude-opus-5-5", gateway.Usage{InputTokens: 10, OutputTokens: 5}, 140)
	if got := testutil.ToFloat64(m.tokens.WithLabelValues("claude-opus-5-5", "input")); got != 110 {
		t.Errorf("input tokens = %v", got)
	}
	if got := testutil.ToFloat64(m.cost.WithLabelValues("claude-opus-5-5")); got != 1540 {
		t.Errorf("cost = %v", got)
	}

	done := m.StreamStarted()
	if got := testutil.ToFloat64(m.streams); got != 1 {
		t.Errorf("active streams = %v", got)
	}
	done()
	m.FirstToken("claude-opus-5-5", time.Now().Add(-300*time.Millisecond))
	if n := testutil.CollectAndCount(m.firstToken); n != 1 {
		t.Errorf("first-token series = %d", n)
	}
}

func TestNilIsNoop(*testing.T) {
	var m *Metrics
	h := m.Instrument("/", http.NotFoundHandler())
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	m.StreamStarted()()
	m.FirstToken("x", time.Now())
	m.Billed("x", gateway.Usage{}, 0)
}

func TestHandler_Exposition(t *testing.T) {
	m := New()
	m.Billed("echo", gateway.Usage{InputTokens: 1}, 0)
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{`gateway_tokens_total{direction="input",model="echo"} 1`, "go_goroutines", "# HELP gateway_tokens_total"} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics lacks %q", want)
		}
	}
}

func TestInstrument_UnknownMethodsShareALabel(t *testing.T) {
	m := New()
	h := m.Instrument("/", http.NotFoundHandler())
	for _, method := range []string{"FOO", "BAR", "X1"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, "/", nil))
	}
	if got := testutil.ToFloat64(m.httpRequests.WithLabelValues("/", "OTHER", "404")); got != 3 {
		t.Errorf("OTHER = %v, want 3", got)
	}
	if n := testutil.CollectAndCount(m.httpRequests); n != 1 {
		t.Errorf("series = %d, want 1: made-up methods must not add series", n)
	}
}
