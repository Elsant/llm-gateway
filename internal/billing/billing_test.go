package billing

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/elsant/llm-gateway/internal/gateway"
	"github.com/elsant/llm-gateway/internal/metrics"
	"github.com/elsant/llm-gateway/internal/pricing"
	"github.com/elsant/llm-gateway/internal/store"
)

// fakeStore records rows and answers spend queries with fixed values.
type fakeStore struct {
	mu        sync.Mutex
	rows      []store.RequestLog
	insertErr error
	spent     int64
	spendErr  error
	spendCall struct {
		clientID int64
		since    time.Time
		n        int
	}
}

func (f *fakeStore) ClientSpend(_ context.Context, clientID int64, since time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.spendCall.clientID, f.spendCall.since = clientID, since
	f.spendCall.n++
	return f.spent, f.spendErr
}

func (f *fakeStore) LogRequest(ctx context.Context, r store.RequestLog) error {
	if err := ctx.Err(); err != nil {
		return err // a real insert fails on a canceled ctx too
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows = append(f.rows, r)
	return f.insertErr
}

var (
	msk = time.FixedZone("MSK", 3*60*60)
	// 2026-12-09 15:00 in Moscow.
	frozen = func() time.Time { return time.Date(2026, 12, 9, 15, 0, 0, 0, msk) }
)

func owner(budget sql.Null[int64]) store.KeyOwner {
	return store.KeyOwner{KeyID: 7, ClientID: 42, ClientName: "acme", MonthlyBudget: budget}
}

func capped(micro int64) sql.Null[int64] { return sql.Null[int64]{V: micro, Valid: true} }

func TestAdmit_UnknownModel(t *testing.T) {
	s := &Service{Prices: pricing.Table{"b": {}, "a": {}}}
	err := s.Admit(context.Background(), owner(sql.Null[int64]{}), "gpt-5")
	var unknown *UnknownModelError
	if !errors.As(err, &unknown) || unknown.Model != "gpt-5" || strings.Join(unknown.Supported, ",") != "a,b" {
		t.Errorf("err = %v, want UnknownModelError listing a,b sorted", err)
	}
	if err := (&Service{}).Admit(context.Background(), owner(sql.Null[int64]{}), "anything"); err != nil {
		t.Errorf("nil Prices: %v, want every model allowed", err)
	}
}

func TestAdmit_Budget(t *testing.T) {
	tests := []struct {
		name   string
		budget sql.Null[int64]
		spent  int64
		want   bool // admitted
	}{
		{"no budget", sql.Null[int64]{}, 1 << 40, true},
		{"under", capped(10_000_000), 9_999_999, true},
		{"reached", capped(10_000_000), 10_000_000, false},
		{"over (soft cap overshoot)", capped(10_000_000), 10_000_500, false},
		{"zero budget suspends", capped(0), 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &fakeStore{spent: tt.spent}
			s := &Service{Store: st, Now: frozen}
			err := s.Admit(context.Background(), owner(tt.budget), "m")
			if tt.want != (err == nil) {
				t.Fatalf("Admit = %v, want admitted %v", err, tt.want)
			}
			if !tt.budget.Valid && st.spendCall.n != 0 {
				t.Error("spend queried for a client without a budget")
			}
			var be *BudgetExceededError
			if !tt.want && (!errors.As(err, &be) || be.Budget != tt.budget.V || be.Spent != tt.spent) {
				t.Errorf("err = %#v, want BudgetExceededError", err)
			}
		})
	}
}

func TestAdmit_SpendSinceMonthStartUTC(t *testing.T) {
	st := &fakeStore{spent: 20}
	s := &Service{Store: st, Now: frozen}
	err := s.Admit(context.Background(), owner(capped(10)), "m")
	if st.spendCall.clientID != 42 || !st.spendCall.since.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("spend queried for %+v", st.spendCall)
	}
	var be *BudgetExceededError
	if !errors.As(err, &be) || !be.Resets.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("err = %v, want reset on 2027-01-01 UTC", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "$0.000010") || !strings.Contains(msg, "2027-01-01T00:00:00Z") {
		t.Errorf("message = %q", msg)
	}
}

func TestAdmit_FailsClosed(t *testing.T) {
	boom := errors.New("db down")
	s := &Service{Store: &fakeStore{spendErr: boom}}
	if err := s.Admit(context.Background(), owner(capped(10)), "m"); !errors.Is(err, boom) {
		t.Errorf("store failure: %v, want it returned (not admitted)", err)
	}
	if err := (&Service{}).Admit(context.Background(), owner(capped(10)), "m"); !errors.Is(err, errNoStore) {
		t.Errorf("no store: %v, want errNoStore: a missing dependency must not lift the cap", err)
	}
}

func TestMonthStart(t *testing.T) {
	// 23:30 on Nov 30 in New York is already December in UTC.
	ny := time.FixedZone("EST", -5*60*60)
	if got, want := MonthStart(time.Date(2026, 11, 30, 23, 30, 0, 0, ny)), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("MonthStart = %v, want %v", got, want)
	}
}

func TestCost(t *testing.T) {
	var logs strings.Builder
	s := &Service{Prices: pricing.Table{"big": {Input: 4_000_000, Output: 20_000_000}, "small": {Input: 1_000_000}}, Logger: slog.New(slog.NewTextHandler(&logs, nil))}
	u := gateway.Usage{InputTokens: 10, OutputTokens: 10}
	ctx := context.Background()

	if got := s.Cost(ctx, Request{Requested: "big", Model: "small", Usage: u}); got != 10 {
		t.Errorf("answered by a cheaper model: %d, want its price (10)", got)
	}
	if got := s.Cost(ctx, Request{Requested: "big", Model: "big-20261201", Usage: u}); got != 240 {
		t.Errorf("answered with an unpriced snapshot: %d, want the requested model's price (240)", got)
	}
	if logs.Len() != 0 {
		t.Errorf("unexpected log: %s", logs.String())
	}
	if got := s.Cost(ctx, Request{Requested: "x", Model: "y", Usage: u}); got != 0 || !strings.Contains(logs.String(), "request not billed") {
		t.Errorf("no price at all: %d, log %q; want 0 and an error logged", got, logs.String())
	}
}

func TestRecord(t *testing.T) {
	st := &fakeStore{}
	s := &Service{Prices: pricing.Default, Store: st}
	// A canceled ctx (the client hung up) must not lose the row.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.Record(ctx, Request{
		Caller: owner(sql.Null[int64]{}), RequestID: "req-1", Requested: "claude-opus-5-5", Stream: true,
		Status: 200, Usage: gateway.Usage{InputTokens: 1000, OutputTokens: 500}, Duration: time.Second,
	})
	if len(st.rows) != 1 {
		t.Fatalf("rows = %+v", st.rows)
	}
	want := store.RequestLog{
		ClientID: 42, APIKeyID: 7, RequestID: "req-1", Model: "claude-opus-5-5", Stream: true, Status: 200,
		InputTokens: 1000, OutputTokens: 500, CostMicroUSD: 1000*4 + 500*20, Duration: time.Second,
	}
	if st.rows[0] != want {
		t.Errorf("row = %+v\nwant  %+v", st.rows[0], want)
	}
}

func TestRecord_InsertFailureIsLoggedNotReturned(t *testing.T) {
	var logs strings.Builder
	s := &Service{Store: &fakeStore{insertErr: errors.New("disk full")}, Logger: slog.New(slog.NewTextHandler(&logs, nil))}
	s.Record(context.Background(), Request{Requested: "m", Status: 200})
	if !strings.Contains(logs.String(), "request log insert failed") {
		t.Errorf("not logged: %q", logs.String())
	}
	(&Service{}).Record(context.Background(), Request{}) // no store: a no-op, no panic
}

func TestEstimateTokens(t *testing.T) {
	for bytes, want := range map[int]int{0: 0, 1: 1, 4: 1, 5: 2, 13: 4} {
		if got := EstimateTokens(bytes); got != want {
			t.Errorf("EstimateTokens(%d) = %d, want %d", bytes, got, want)
		}
	}
}

var _ Store = (*store.Store)(nil)

func TestRecord_MetricsOnlyForPricedModels(t *testing.T) {
	m := metrics.New()
	s := &Service{Prices: pricing.Default, Metrics: m}
	s.Record(context.Background(), Request{Requested: "claude-opus-5-5", Status: 200, Usage: gateway.Usage{InputTokens: 1000}})
	// Refused by the allowlist: the model name is whatever the client sent.
	s.Record(context.Background(), Request{Requested: "made-up-model-123", Status: 400})
	// Answered with an unpriced snapshot: labeled with the requested model.
	s.Record(context.Background(), Request{Requested: "claude-opus-5-5", Model: "claude-opus-5-5-20261201", Status: 200, Usage: gateway.Usage{InputTokens: 1000}})

	out, err := testutil.GatherAndCount(m.Registry(), "gateway_cost_micro_usd_total")
	if err != nil || out != 1 {
		t.Errorf("cost series = %d (%v), want 1: only claude-opus-5-5", out, err)
	}
	if err := testutil.GatherAndCompare(m.Registry(), strings.NewReader(`
# HELP gateway_cost_micro_usd_total Cost billed to clients in micro-USD, by model.
# TYPE gateway_cost_micro_usd_total counter
gateway_cost_micro_usd_total{model="claude-opus-5-5"} 8000
`), "gateway_cost_micro_usd_total"); err != nil {
		t.Error(err)
	}
}
