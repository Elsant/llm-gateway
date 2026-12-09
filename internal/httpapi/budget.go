package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/elsant/llm-gateway/internal/pricing"
)

// SpendReader sums a client's spend. *store.Store implements it.
type SpendReader interface {
	ClientSpend(ctx context.Context, clientID int64, since time.Time) (int64, error)
}

// checkBudget refuses a request once the caller's spend this calendar month
// (UTC) has reached its budget. Clients without a budget cost no query.
//
// It is a soft cap: the check runs before the request, and the cost is only
// known after it. Requests in flight when the budget runs out still finish,
// so the overshoot is bounded by what a client's concurrent requests cost
// (and the rate limit bounds those). A hard cap would need to reserve the
// worst case (max_tokens at the output price) up front and settle later;
// not worth it for a monthly budget.
func (s *Server) checkBudget(ctx context.Context) *requestError {
	caller, ok := CallerFrom(ctx)
	if !ok || !caller.MonthlyBudget.Valid {
		return nil
	}
	if s.Spend == nil {
		s.logger().ErrorContext(ctx, "client has a budget but no spend reader is configured", "client_id", caller.ClientID)
		return &requestError{status: http.StatusInternalServerError, typ: errInternal, msg: "internal error"}
	}
	start := monthStart(s.clock())
	spent, err := s.Spend.ClientSpend(ctx, caller.ClientID, start)
	if err != nil {
		s.logger().ErrorContext(ctx, "budget check failed", "client_id", caller.ClientID, "err", err)
		return &requestError{status: http.StatusInternalServerError, typ: errInternal, msg: "internal error"}
	}
	if budget := caller.MonthlyBudget.V; spent >= budget {
		// 402, not 429: retrying soon won't help, the budget resets on the
		// first of the month (or when an admin raises it).
		return &requestError{status: http.StatusPaymentRequired, typ: errBudgetExceeded,
			msg: fmt.Sprintf("monthly budget of %s used up (%s spent); resets %s",
				pricing.FormatUSD(budget), pricing.FormatUSD(spent), start.AddDate(0, 1, 0).Format(time.RFC3339))}
	}
	return nil
}

func (s *Server) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// monthStart is 00:00 UTC on the first day of t's month (in UTC).
func monthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}
