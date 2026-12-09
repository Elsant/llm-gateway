package httpapi

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/elsant/llm-gateway/internal/provider/echo"
)

// The budget rules are tested in internal/billing; here only how a refusal
// becomes a response and a log row.

func newBudgetServer(budget int64) (*Server, *logSink) {
	s, sink := newLoggedServer(echo.Provider{})
	owner := testOwner
	owner.MonthlyBudget = sql.Null[int64]{V: budget, Valid: true}
	s.Keys = keyMap{string(testKey.Hash): owner}
	return s, sink
}

func TestBudget_ExhaustedIs402(t *testing.T) {
	s, sink := newBudgetServer(10_000_000)
	sink.spent = 10_000_000
	rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", validBody)
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("status %d %s, want 402", rec.Code, rec.Body)
	}
	if e := decodeErrorBody(t, rec); e.Type != errBudgetExceeded || !strings.Contains(e.Message, "$10.000000") {
		t.Errorf("error = %+v", e)
	}
	if row := sink.only(t); row.Status != http.StatusPaymentRequired || row.ErrorType != errBudgetExceeded || row.CostMicroUSD != 0 {
		t.Errorf("logged %+v", row)
	}
}

func TestBudget_UnderBudgetIsServed(t *testing.T) {
	s, sink := newBudgetServer(10_000_000)
	sink.spent = 9_999_999
	if rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", validBody); rec.Code != http.StatusOK {
		t.Errorf("status %d %s", rec.Code, rec.Body)
	}
}

func TestBudget_CheckFailureIs500(t *testing.T) {
	s, sink := newBudgetServer(10)
	sink.spendErr = errors.New("db down")
	rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", validBody)
	if rec.Code != http.StatusInternalServerError || decodeErrorBody(t, rec).Type != errInternal {
		t.Errorf("status %d %s, want 500", rec.Code, rec.Body)
	}
	if row := sink.only(t); row.ErrorType != errInternal {
		t.Errorf("logged %+v", row)
	}
}
