package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/elsant/llm-gateway/internal/billing"
	"github.com/elsant/llm-gateway/internal/provider/echo"
	"github.com/elsant/llm-gateway/internal/store"
)

// fakeHistory serves a fixed log, newest first, the way the store pages it.
type fakeHistory struct {
	rows      []store.RequestLog // newest first
	usage     store.Usage
	err       error
	gotSince  time.Time
	gotClient int64
}

func (f *fakeHistory) ClientUsage(_ context.Context, clientID int64, since time.Time) (store.Usage, error) {
	f.gotClient, f.gotSince = clientID, since
	return f.usage, f.err
}

func (f *fakeHistory) Requests(_ context.Context, clientID int64, after store.Cursor, limit int) ([]store.RequestLog, error) {
	f.gotClient = clientID
	if f.err != nil {
		return nil, f.err
	}
	var out []store.RequestLog
	for _, r := range f.rows {
		older := after.IsZero() || r.CreatedAt.Before(after.CreatedAt) || (r.CreatedAt.Equal(after.CreatedAt) && r.ID < after.ID)
		if older && len(out) < limit {
			out = append(out, r)
		}
	}
	return out, nil
}

func newHistoryServer(h *fakeHistory) *Server {
	s, _ := newTestServer(echo.Provider{})
	s.History = h
	return s
}

func TestRequests_Pages(t *testing.T) {
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	h := &fakeHistory{}
	for id := int64(5); id >= 1; id-- {
		h.rows = append(h.rows, store.RequestLog{ID: id, RequestID: "r" + string(rune('0'+id)), Model: "m", Status: 200,
			CostMicroUSD: id, Duration: 1500 * time.Millisecond, CreatedAt: base.Add(time.Duration(id/2) * time.Second)})
	}
	h.rows[0].ErrorType = "upstream_error"
	handler := newHistoryServer(h).Handler()

	var ids []int64
	path := "/v1/requests?limit=2"
	for range 10 {
		rec := do(t, handler, http.MethodGet, path, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
		}
		var page requestsPage
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		for _, item := range page.Data {
			ids = append(ids, item.ID)
		}
		if page.NextCursor == "" {
			break
		}
		path = "/v1/requests?limit=2&cursor=" + url.QueryEscape(page.NextCursor)
	}
	if len(ids) != 5 || ids[0] != 5 || ids[4] != 1 {
		t.Errorf("ids across pages = %v, want 5..1 each once", ids)
	}
	if h.gotClient != testOwner.ClientID {
		t.Errorf("queried client %d, want the caller's own", h.gotClient)
	}
}

func TestRequests_ItemShape(t *testing.T) {
	created := time.Date(2026, 12, 1, 12, 0, 0, 123456000, time.UTC)
	h := &fakeHistory{rows: []store.RequestLog{{ID: 9, RequestID: "abc", Model: "claude-opus-5-5", Stream: true,
		Status: 200, InputTokens: 10, OutputTokens: 20, CostMicroUSD: 440, Duration: 1500 * time.Millisecond, CreatedAt: created}}}
	rec := do(t, newHistoryServer(h).Handler(), http.MethodGet, "/v1/requests", "")
	want := `{"data":[{"id":9,"request_id":"abc","model":"claude-opus-5-5","stream":true,"status":200,"input_tokens":10,` +
		`"output_tokens":20,"cost_micro_usd":440,"duration_ms":1500,"created_at":"2026-12-01T12:00:00.123456Z"}]}` + "\n"
	if rec.Body.String() != want {
		t.Errorf("body = %s\nwant   %s", rec.Body, want)
	}
}

func TestRequests_EmptyIsAnArray(t *testing.T) {
	rec := do(t, newHistoryServer(&fakeHistory{}).Handler(), http.MethodGet, "/v1/requests", "")
	if rec.Body.String() != `{"data":[]}`+"\n" {
		t.Errorf("body = %s, want data: [] (not null)", rec.Body)
	}
}

func TestRequests_BadQuery(t *testing.T) {
	h := newHistoryServer(&fakeHistory{}).Handler()
	for path, field := range map[string]string{
		"/v1/requests?limit=0":        "limit",
		"/v1/requests?limit=101":      "limit",
		"/v1/requests?limit=x":        "limit",
		"/v1/requests?cursor=!!!":     "cursor",
		"/v1/requests?cursor=bm9wZQ":  "cursor", // "nope"
		"/v1/requests?cursor=MS4w":    "cursor", // "1.0": id must be positive
		"/v1/usage?since=yesterday":   "since",
		"/v1/usage?since=2026-12-01Z": "since",
	} {
		rec := do(t, h, http.MethodGet, path, "")
		if rec.Code != http.StatusBadRequest || decodeErrorBody(t, rec).Fields[field] == "" {
			t.Errorf("GET %s: %d %s, want 400 with fields.%s", path, rec.Code, rec.Body, field)
		}
	}
}

func TestCursor_RoundTrip(t *testing.T) {
	c := store.Cursor{CreatedAt: time.Date(2026, 12, 1, 12, 0, 0, 123456000, time.UTC), ID: 42}
	got, err := decodeCursor(encodeCursor(c))
	if err != nil || got != c {
		t.Errorf("round trip = %+v, %v; want %+v", got, err, c)
	}
}

func TestUsage(t *testing.T) {
	h := &fakeHistory{usage: store.Usage{Requests: 3, InputTokens: 30, OutputTokens: 60, CostMicroUSD: 1500}}
	s := newHistoryServer(h)
	rec := do(t, s.Handler(), http.MethodGet, "/v1/usage?since=2026-11-15T10:00:00%2B03:00", "")
	want := `{"since":"2026-11-15T07:00:00Z","requests":3,"input_tokens":30,"output_tokens":60,"cost_micro_usd":1500}` + "\n"
	if rec.Code != http.StatusOK || rec.Body.String() != want {
		t.Errorf("got %d %s\nwant %s", rec.Code, rec.Body, want)
	}
	if !h.gotSince.Equal(time.Date(2026, 11, 15, 7, 0, 0, 0, time.UTC)) {
		t.Errorf("since = %v", h.gotSince)
	}

	// Default: the start of this month, UTC.
	do(t, s.Handler(), http.MethodGet, "/v1/usage", "")
	if !h.gotSince.Equal(billing.MonthStart(time.Now())) {
		t.Errorf("default since = %v, want the start of the month", h.gotSince)
	}
}

func TestUsage_WithBudget(t *testing.T) {
	s := newHistoryServer(&fakeHistory{})
	owner := testOwner
	owner.MonthlyBudget = sql.Null[int64]{V: 1000, Valid: true}
	s.Keys = keyMap{string(testKey.Hash): owner}
	s.Billing = &billing.Service{Store: &logSink{spent: 1200}} // overshot the soft cap
	rec := do(t, s.Handler(), http.MethodGet, "/v1/usage", "")
	var got usageResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if b := got.Budget; b == nil || b.MonthlyMicroUSD != 1000 || b.SpentMicroUSD != 1200 || b.RemainingMicroUSD != 0 || b.ResetsAt.Day() != 1 {
		t.Errorf("budget = %+v, want 1000 / 1200 spent / 0 remaining", b)
	}
}

func TestHistory_Errors(t *testing.T) {
	h := newHistoryServer(&fakeHistory{err: errors.New("db down")}).Handler()
	for _, path := range []string{"/v1/usage", "/v1/requests"} {
		if rec := do(t, h, http.MethodGet, path, ""); rec.Code != http.StatusInternalServerError {
			t.Errorf("GET %s with the store down: %d", path, rec.Code)
		}
		if rec := do(t, h, http.MethodPost, path, ""); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: %d, want 405", path, rec.Code)
		}
	}
}

func TestHistory_NeedsKey(t *testing.T) {
	h := newHistoryServer(&fakeHistory{}).Handler()
	for _, path := range []string{"/v1/usage", "/v1/requests"} {
		req, _ := http.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s without a key: %d", path, rec.Code)
		}
	}
}

func TestHistory_RoutesOnlyWithHistory(t *testing.T) {
	s, _ := newTestServer(echo.Provider{})
	if rec := do(t, s.Handler(), http.MethodGet, "/v1/usage", ""); rec.Code != http.StatusNotFound {
		t.Errorf("without History: %d, want 404", rec.Code)
	}
}
