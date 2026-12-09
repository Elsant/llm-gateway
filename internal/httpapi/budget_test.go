package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/elsant/llm-gateway/internal/provider/echo"
	"github.com/elsant/llm-gateway/internal/store"
)

// spendFunc adapts a function to SpendReader.
type spendFunc func(ctx context.Context, clientID int64, since time.Time) (int64, error)

func (f spendFunc) ClientSpend(ctx context.Context, clientID int64, since time.Time) (int64, error) {
	return f(ctx, clientID, since)
}

// newBudgetServer serves testKey for a client with the given budget and
// month-to-date spend, on a clock frozen at 2026-12-09 15:00 Moscow time.
func newBudgetServer(budget sql.Null[int64], spent int64) (*Server, *logSink, *time.Time) {
	s, sink := newLoggedServer(echo.Provider{})
	s.Prices = nil
	owner := testOwner
	owner.MonthlyBudget = budget
	s.Keys = keyMap{string(testKey.Hash): owner}
	var since time.Time
	s.Spend = spendFunc(func(_ context.Context, clientID int64, from time.Time) (int64, error) {
		if clientID != owner.ClientID {
			return 0, errors.New("wrong client")
		}
		since = from
		return spent, nil
	})
	msk := time.FixedZone("MSK", 3*60*60)
	s.now = func() time.Time { return time.Date(2026, 12, 9, 15, 0, 0, 0, msk) }
	return s, sink, &since
}

func budget(micro int64) sql.Null[int64] { return sql.Null[int64]{V: micro, Valid: true} }

func TestBudget_UnderBudgetIsServed(t *testing.T) {
	s, _, since := newBudgetServer(budget(10_000_000), 9_999_999)
	if rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", validBody); rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	if want := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC); !since.Equal(want) {
		t.Errorf("spend summed since %v, want the start of the month in UTC (%v)", *since, want)
	}
}

func TestBudget_ExhaustedIs402(t *testing.T) {
	s, sink, _ := newBudgetServer(budget(10_000_000), 10_000_000)
	rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", validBody)
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("status %d %s, want 402", rec.Code, rec.Body)
	}
	e := decodeErrorBody(t, rec)
	if e.Type != errBudgetExceeded || !strings.Contains(e.Message, "$10.000000") || !strings.Contains(e.Message, "2027-01-01T00:00:00Z") {
		t.Errorf("error = %+v", e)
	}
	if row := sink.only(t); row.Status != http.StatusPaymentRequired || row.ErrorType != errBudgetExceeded || row.CostMicroUSD != 0 {
		t.Errorf("logged %+v", row)
	}
}

func TestBudget_ZeroBudgetBlocksEverything(t *testing.T) {
	s, _, _ := newBudgetServer(budget(0), 0)
	if rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", validBody); rec.Code != http.StatusPaymentRequired {
		t.Errorf("status %d, want 402 (a $0 budget is a way to suspend a client)", rec.Code)
	}
}

func TestBudget_NoBudgetNoQuery(t *testing.T) {
	s, _, _ := newBudgetServer(sql.Null[int64]{}, 0)
	s.Spend = spendFunc(func(context.Context, int64, time.Time) (int64, error) {
		t.Error("spend queried for a client without a budget")
		return 0, nil
	})
	if rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", validBody); rec.Code != http.StatusOK {
		t.Errorf("status %d", rec.Code)
	}
}

func TestBudget_FailsClosed(t *testing.T) {
	t.Run("store error", func(t *testing.T) {
		s, _, _ := newBudgetServer(budget(10), 0)
		s.Spend = spendFunc(func(context.Context, int64, time.Time) (int64, error) { return 0, errors.New("db down") })
		if rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", validBody); rec.Code != http.StatusInternalServerError {
			t.Errorf("status %d, want 500", rec.Code)
		}
	})
	t.Run("no spend reader", func(t *testing.T) {
		s, _, _ := newBudgetServer(budget(10), 0)
		s.Spend = nil
		if rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", validBody); rec.Code != http.StatusInternalServerError {
			t.Errorf("status %d, want 500: a missing dependency must not lift the cap", rec.Code)
		}
	})
}

func TestMonthStart(t *testing.T) {
	// 23:30 on Nov 30 in New York is already December in UTC.
	ny := time.FixedZone("EST", -5*60*60)
	got := monthStart(time.Date(2026, 11, 30, 23, 30, 0, 0, ny))
	if want := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("monthStart = %v, want %v", got, want)
	}
}

var _ SpendReader = (*store.Store)(nil)
