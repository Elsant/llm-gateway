package httpapi

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/elsant/llm-gateway/internal/billing"
	"github.com/elsant/llm-gateway/internal/store"
)

// History reads a client's own request log. *store.Store implements it.
type History interface {
	ClientUsage(ctx context.Context, clientID int64, since time.Time) (store.Usage, error)
	Requests(ctx context.Context, clientID int64, after store.Cursor, limit int) ([]store.RequestLog, error)
}

// Page sizes of GET /v1/requests.
const (
	defaultPageSize = 20
	maxPageSize     = 100
)

// usageResponse is the body of GET /v1/usage. Money is integer micro-USD,
// like everywhere in the gateway: exact, and a client formats it as it likes.
type usageResponse struct {
	Since        time.Time       `json:"since"`
	Requests     int64           `json:"requests"`
	InputTokens  int64           `json:"input_tokens"`
	OutputTokens int64           `json:"output_tokens"`
	CostMicroUSD int64           `json:"cost_micro_usd"`
	Budget       *budgetResponse `json:"budget,omitempty"` // only for clients with a budget
}

type budgetResponse struct {
	MonthlyMicroUSD   int64     `json:"monthly_micro_usd"`
	SpentMicroUSD     int64     `json:"spent_micro_usd"` // this calendar month (UTC)
	RemainingMicroUSD int64     `json:"remaining_micro_usd"`
	ResetsAt          time.Time `json:"resets_at"`
}

// handleUsage answers GET /v1/usage[?since=RFC3339]: the caller's totals
// since then (default: the start of this month, UTC) and its budget.
func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	caller, _ := CallerFrom(r.Context())
	since := billing.MonthStart(time.Now())
	if v := r.URL.Query().Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			fieldError("since", "must be an RFC 3339 time, e.g. 2026-12-01T00:00:00Z").write(w)
			return
		}
		since = t
	}
	u, err := s.History.ClientUsage(r.Context(), caller.ClientID, since)
	if err != nil {
		s.internalError(w, r, "usage query failed", err)
		return
	}
	resp := usageResponse{Since: since.UTC(), Requests: u.Requests, InputTokens: u.InputTokens,
		OutputTokens: u.OutputTokens, CostMicroUSD: u.CostMicroUSD}
	b, ok, err := s.Billing.Budget(r.Context(), caller)
	if err != nil {
		s.internalError(w, r, "budget query failed", err)
		return
	}
	if ok {
		resp.Budget = &budgetResponse{MonthlyMicroUSD: b.Limit, SpentMicroUSD: b.Spent,
			RemainingMicroUSD: b.Remaining(), ResetsAt: b.Resets}
	}
	writeJSON(w, http.StatusOK, resp)
}

// requestItem is one request in GET /v1/requests.
type requestItem struct {
	ID           int64     `json:"id"`
	RequestID    string    `json:"request_id"`
	Model        string    `json:"model"`
	Stream       bool      `json:"stream"`
	Status       int       `json:"status"`
	ErrorType    string    `json:"error_type,omitempty"`
	InputTokens  int       `json:"input_tokens"`
	OutputTokens int       `json:"output_tokens"`
	CostMicroUSD int64     `json:"cost_micro_usd"`
	DurationMs   int64     `json:"duration_ms"`
	CreatedAt    time.Time `json:"created_at"`
}

type requestsPage struct {
	Data []requestItem `json:"data"`
	// NextCursor fetches the next (older) page; absent on the last page.
	NextCursor string `json:"next_cursor,omitempty"`
}

// handleRequests answers GET /v1/requests[?limit=N][&cursor=C]: the
// caller's requests, newest first, a page at a time.
//
// Keyset pagination: the cursor is the position of the page's last row,
// and the next page is "rows older than that". Unlike ?page=N (OFFSET),
// page 1000 costs the same as page 1, and requests logged while a client
// pages don't shift rows between pages.
func (s *Server) handleRequests(w http.ResponseWriter, r *http.Request) {
	caller, _ := CallerFrom(r.Context())
	q := r.URL.Query()
	limit := defaultPageSize
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxPageSize {
			fieldError("limit", fmt.Sprintf("must be an integer from 1 to %d", maxPageSize)).write(w)
			return
		}
		limit = n
	}
	var after store.Cursor
	if v := q.Get("cursor"); v != "" {
		c, err := decodeCursor(v)
		if err != nil {
			fieldError("cursor", "invalid; pass next_cursor from the previous page as is").write(w)
			return
		}
		after = c
	}

	// One row more than asked tells whether there is a next page, without
	// a COUNT or an empty last page.
	rows, err := s.History.Requests(r.Context(), caller.ClientID, after, limit+1)
	if err != nil {
		s.internalError(w, r, "requests query failed", err)
		return
	}
	page := requestsPage{Data: make([]requestItem, 0, min(len(rows), limit))}
	if len(rows) > limit {
		rows = rows[:limit]
		page.NextCursor = encodeCursor(rows[limit-1].Cursor())
	}
	for _, row := range rows {
		page.Data = append(page.Data, requestItem{
			ID: row.ID, RequestID: row.RequestID, Model: row.Model, Stream: row.Stream,
			Status: row.Status, ErrorType: row.ErrorType, InputTokens: row.InputTokens,
			OutputTokens: row.OutputTokens, CostMicroUSD: row.CostMicroUSD,
			DurationMs: row.Duration.Milliseconds(), CreatedAt: row.CreatedAt.UTC(),
		})
	}
	writeJSON(w, http.StatusOK, page)
}

// A cursor is opaque to clients: base64url of "<created_at unix µs>.<id>".
// Opaque so the format can change without breaking anyone. Not signed: a
// forged cursor only selects other rows of the caller's own log, since the
// query is always scoped to its client ID. Microseconds are Postgres's
// timestamp precision, so the round trip is exact.
func encodeCursor(c store.Cursor) string {
	return base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, "%d.%d", c.CreatedAt.UnixMicro(), c.ID))
}

func decodeCursor(s string) (store.Cursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return store.Cursor{}, err
	}
	ts, id, ok := strings.Cut(string(raw), ".")
	if !ok {
		return store.Cursor{}, fmt.Errorf("cursor %q: no separator", raw)
	}
	micros, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return store.Cursor{}, fmt.Errorf("cursor time: %w", err)
	}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 {
		return store.Cursor{}, fmt.Errorf("cursor id %q", id)
	}
	return store.Cursor{CreatedAt: time.UnixMicro(micros).UTC(), ID: n}, nil
}

func fieldError(field, msg string) *requestError {
	e := badRequest("invalid query, see fields")
	e.fields = map[string]string{field: msg}
	return e
}

func (s *Server) internalError(w http.ResponseWriter, r *http.Request, msg string, err error) {
	s.logger().ErrorContext(r.Context(), msg, "err", err)
	writeError(w, http.StatusInternalServerError, errInternal, "internal error")
}
