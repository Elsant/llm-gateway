package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/elsant/llm-gateway/internal/billing"
	"github.com/elsant/llm-gateway/internal/gateway"
	"github.com/elsant/llm-gateway/internal/pricing"
	"github.com/elsant/llm-gateway/internal/provider/echo"
	"github.com/elsant/llm-gateway/internal/store"
)

// fixed answers like a real model, so the price table applies.
func fixed(model string, u gateway.Usage) gateway.Provider {
	return providerFunc(func(context.Context, gateway.Request) (gateway.Response, error) {
		return gateway.Response{Text: "ok", Model: model, StopReason: "end_turn", Usage: u}, nil
	})
}

func newLoggedServer(p gateway.Provider) (*Server, *logSink) {
	s, _ := newTestServer(p)
	sink := &logSink{}
	s.Billing = &billing.Service{Prices: pricing.Default, Store: sink, Logger: s.Logger}
	s.DefaultModel = "claude-opus-5-5"
	return s, sink
}

func TestRecord_Success(t *testing.T) {
	s, sink := newLoggedServer(fixed("claude-opus-5-5", gateway.Usage{InputTokens: 1000, OutputTokens: 500}))
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(validBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testKey.Plain)
	req.Header.Set("X-Request-ID", "req-1")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}

	got := sink.only(t)
	if got.Duration <= 0 {
		t.Errorf("duration = %v", got.Duration)
	}
	got.Duration = 0
	want := store.RequestLog{
		ClientID: 42, APIKeyID: 7, RequestID: "req-1", Model: "claude-opus-5-5", Status: 200,
		InputTokens: 1000, OutputTokens: 500,
		CostMicroUSD: 1000*4 + 500*20, // $4 and $20 per MTok = 4 and 20 µ$ per token
	}
	if got != want {
		t.Errorf("row = %+v\nwant  %+v", got, want)
	}
}

func TestRecord_Failures(t *testing.T) {
	tests := []struct {
		name       string
		provider   gateway.Provider
		body       string
		wantStatus int
		wantType   string
	}{
		{"provider down", failing(errors.New("dial tcp")), validBody, 502, errUpstream},
		{"rate limited", failing(gateway.ErrRateLimited), validBody, 429, errRateLimited},
		{"validation", echo.Provider{}, `{"max_tokens": 0, "messages": [{"role": "user", "content": "q"}]}`, 400, errInvalidRequest},
		{"unknown model", echo.Provider{}, `{"model": "gpt-5", "max_tokens": 5, "messages": [{"role": "user", "content": "q"}]}`, 400, errInvalidRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, sink := newLoggedServer(tt.provider)
			rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", tt.body)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tt.wantStatus, rec.Body)
			}
			got := sink.only(t)
			if got.Status != tt.wantStatus || got.ErrorType != tt.wantType || got.CostMicroUSD != 0 || got.ClientID != 42 {
				t.Errorf("row = %+v, want status %d type %q, no cost", got, tt.wantStatus, tt.wantType)
			}
		})
	}
}

func TestRecord_UnknownModelListsSupported(t *testing.T) {
	s, _ := newLoggedServer(echo.Provider{})
	rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", `{"model": "gpt-5", "max_tokens": 5, "messages": [{"role": "user", "content": "q"}]}`)
	if f := decodeErrorBody(t, rec).Fields["model"]; !strings.Contains(f, "claude-opus-5-5") {
		t.Errorf("fields.model = %q, want the supported models listed", f)
	}
}

func TestRecord_NotAuthenticatedIsNotLogged(t *testing.T) {
	s, sink := newLoggedServer(echo.Provider{})
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(validBody))
	req.Header.Set("Content-Type", "application/json")
	s.Handler().ServeHTTP(httptest.NewRecorder(), req)
	if len(sink.rows) != 0 {
		t.Errorf("logged %+v: rows need a client, and a 401 has none", sink.rows)
	}
}

func TestRecord_InsertFailureDoesNotFailRequest(t *testing.T) {
	s, sink := newLoggedServer(echo.Provider{})
	sink.err = errors.New("disk full")
	var logs strings.Builder
	s.Billing.Logger = newTextLogger(&logs)
	rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", `{"model": "echo", "max_tokens": 5, "messages": [{"role": "user", "content": "q"}]}`)
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d: a lost log row must not fail a served request", rec.Code)
	}
	if !strings.Contains(logs.String(), "request log insert failed") {
		t.Errorf("insert failure not logged:\n%s", logs.String())
	}
}

func TestRecord_StreamUsageAndClientGone(t *testing.T) {
	s, sink := newLoggedServer(streamer{chunks: []gateway.Chunk{
		{Text: "Hel"}, {Text: "lo"},
		{End: &gateway.Response{Model: "claude-sonnet-5-5", StopReason: "end_turn", Usage: gateway.Usage{InputTokens: 10, OutputTokens: 2}}},
	}})
	rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", strings.Replace(streamBody, `"stream": true, `, `"stream": true, "model": "claude-sonnet-5-5", `, 1))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	got := sink.only(t)
	if !got.Stream || got.Model != "claude-sonnet-5-5" || got.InputTokens != 10 || got.OutputTokens != 2 || got.CostMicroUSD != 10*2+2*10 || got.ErrorType != "" {
		t.Errorf("row = %+v", got)
	}

	// Client hangs up mid-stream: the row is still written (with a ctx that
	// is not canceled, see logSink) and marked.
	endless := make([]gateway.Chunk, 1000)
	for i := range endless {
		endless[i] = gateway.Chunk{Text: "x"}
	}
	s, sink = newLoggedServer(streamer{chunks: endless})
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/messages", strings.NewReader(strings.Replace(streamBody, `"stream": true, `, `"stream": true, "model": "echo", `, 1)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testKey.Plain)
	s.Handler().ServeHTTP(&cancelAfterWrites{ResponseRecorder: httptest.NewRecorder(), n: 3, cancel: cancel}, req)
	got = sink.only(t)
	if got.ErrorType != errClientClosed || got.Status != 200 {
		t.Errorf("row after hang-up = %+v, want status 200 and %q", got, errClientClosed)
	}
	// No End chunk ever arrived, yet the row must not say "free": prompt
	// "one two three" is 13 bytes -> 4 tokens; some "x" deltas were sent.
	if got.InputTokens != 4 || got.OutputTokens < 1 {
		t.Errorf("abandoned stream usage = %d/%d, want an estimate, not zero", got.InputTokens, got.OutputTokens)
	}
}

func TestRecord_BillsRequestedModelWhenAnswerIsUnknown(t *testing.T) {
	// The provider answers with a model ID missing from the table (say, a
	// dated snapshot). The request passed the allowlist as claude-opus-5-5,
	// so it is billed at that rate rather than recorded as free.
	s, sink := newLoggedServer(fixed("claude-opus-5-5-20261201", gateway.Usage{InputTokens: 10, OutputTokens: 10}))
	do(t, s.Handler(), http.MethodPost, "/v1/messages", validBody)
	if got := sink.only(t); got.Model != "claude-opus-5-5-20261201" || got.CostMicroUSD != 10*4+10*20 {
		t.Errorf("row = %+v, want the answered model logged and the requested model's price", got)
	}
}

func TestProbes(t *testing.T) {
	s, _ := newTestServer(echo.Provider{})
	var dbErr error
	s.Ready = func(context.Context) error { return dbErr }
	h := s.Handler()
	probe := func(path string) int { return do(t, h, http.MethodGet, path, "").Code }

	if probe("/healthz") != 200 || probe("/readyz") != 200 {
		t.Fatal("healthy server not live and ready")
	}
	dbErr = errors.New("db down")
	if got := probe("/readyz"); got != http.StatusServiceUnavailable {
		t.Errorf("readyz with the database down: %d, want 503", got)
	}
	if got := probe("/healthz"); got != 200 {
		t.Errorf("healthz with the database down: %d, want 200 (a restart won't fix the database)", got)
	}
	dbErr = nil
	s.Drain()
	if got := probe("/readyz"); got != http.StatusServiceUnavailable {
		t.Errorf("readyz while draining: %d, want 503", got)
	}
	if got := do(t, h, http.MethodPost, "/v1/messages", validBody).Code; got != 200 {
		t.Errorf("request while draining: %d, want it still served", got)
	}
}

func newTextLogger(w *strings.Builder) *slog.Logger { return slog.New(slog.NewTextHandler(w, nil)) }
