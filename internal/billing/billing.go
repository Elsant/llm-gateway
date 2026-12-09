// Package billing holds the gateway's rules about money: which models may
// be used, whether a client may still spend, and what a request cost.
//
// It is the service layer between the HTTP handlers and the store:
//
//	httpapi  HTTP: decoding, auth, status codes, SSE
//	billing  rules: model allowlist, monthly budget, cost, request log
//	store    SQL
//
// It knows nothing about HTTP: its errors are types the handler maps to
// statuses, so the rules can be tested (and later reused by a gRPC API)
// without a request in sight.
package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/elsant/llm-gateway/internal/gateway"
	"github.com/elsant/llm-gateway/internal/metrics"
	"github.com/elsant/llm-gateway/internal/pricing"
	"github.com/elsant/llm-gateway/internal/store"
)

// Store is what billing needs from the database. *store.Store implements
// it; tests use a fake.
type Store interface {
	ClientSpend(ctx context.Context, clientID int64, since time.Time) (int64, error)
	LogRequest(ctx context.Context, r store.RequestLog) error
}

// Service applies the billing rules. The zero value allows every model for
// free and logs nothing (tests); in production set Prices and Store.
type Service struct {
	// Prices is the model allowlist and the cost table. nil allows any
	// model at cost 0.
	Prices pricing.Table
	// Store reads spend and writes the request log. nil: nothing is
	// logged, and clients with a budget are refused, since their budget
	// can't be checked.
	Store Store
	// Logger should be wrapped in a logctx.Handler: lines are logged with
	// the request's context, which carries the request ID.
	Logger *slog.Logger
	// Now is the clock; nil = time.Now.
	Now func() time.Time
	// Metrics, if set, counts billed tokens and cost per model.
	Metrics *metrics.Metrics
}

// UnknownModelError means the model has no price, so the gateway won't serve it.
type UnknownModelError struct {
	Model     string
	Supported []string // sorted
}

func (e *UnknownModelError) Error() string {
	return fmt.Sprintf("model %q not served; supported: %s", e.Model, strings.Join(e.Supported, ", "))
}

// BudgetExceededError means the client's spend this month reached its budget.
type BudgetExceededError struct {
	Budget, Spent int64 // micro-USD
	Resets        time.Time
}

func (e *BudgetExceededError) Error() string {
	return fmt.Sprintf("monthly budget of %s used up (%s spent); resets %s",
		pricing.FormatUSD(e.Budget), pricing.FormatUSD(e.Spent), e.Resets.Format(time.RFC3339))
}

// errNoStore: a client has a budget but the service has no store to check
// it against. A wiring mistake; failing closed keeps the cap in force.
var errNoStore = errors.New("billing: client has a budget but no store is configured")

// Admit decides whether caller may send a request for model. The error is
// an *UnknownModelError, a *BudgetExceededError, or anything else for a
// failure to check (the caller should answer 500: an outage is not a
// reason to serve without a budget check).
//
// The budget is a soft cap: the check runs before the request, its cost is
// known only after. Requests in flight when the budget runs out still
// finish, so the overshoot is bounded by what a client's concurrent
// requests cost (the rate limit bounds those). A hard cap would reserve the
// worst case (max_tokens at the output price) up front and settle later;
// not worth it for a monthly budget.
func (s *Service) Admit(ctx context.Context, caller store.KeyOwner, model string) error {
	if s.Prices != nil && !s.Prices.Known(model) {
		return &UnknownModelError{Model: model, Supported: slices.Sorted(maps.Keys(s.Prices))}
	}
	b, ok, err := s.Budget(ctx, caller)
	if err != nil || !ok {
		return err
	}
	if b.Spent >= b.Limit {
		return &BudgetExceededError{Budget: b.Limit, Spent: b.Spent, Resets: b.Resets}
	}
	return nil
}

// Budget is a client's monthly budget and how much of it is used.
type Budget struct {
	Limit, Spent int64     // micro-USD
	Resets       time.Time // start of next month, UTC
}

// Remaining is what is left, never negative (the cap is soft: spend can
// overshoot it).
func (b Budget) Remaining() int64 { return max(b.Limit-b.Spent, 0) }

// Budget reads caller's budget and its spend this month. ok is false for a
// client without a budget, and then nothing is queried.
func (s *Service) Budget(ctx context.Context, caller store.KeyOwner) (b Budget, ok bool, err error) {
	if !caller.MonthlyBudget.Valid {
		return Budget{}, false, nil
	}
	if s.Store == nil {
		return Budget{}, false, errNoStore
	}
	start := MonthStart(s.now())
	spent, err := s.Store.ClientSpend(ctx, caller.ClientID, start)
	if err != nil {
		return Budget{}, false, fmt.Errorf("billing: budget check: %w", err)
	}
	return Budget{Limit: caller.MonthlyBudget.V, Spent: spent, Resets: start.AddDate(0, 1, 0)}, true, nil
}

// Request is a finished request, as the request log records it.
type Request struct {
	Caller    store.KeyOwner
	RequestID string
	Requested string // the model that passed Admit
	Model     string // the model that answered; "" = Requested
	Stream    bool
	Status    int    // what the client got
	ErrorType string // "" = success
	Usage     gateway.Usage
	Duration  time.Duration
}

// recordTimeout bounds the log insert. It runs after the client has its
// answer, so it only delays freeing the handler goroutine.
const recordTimeout = 5 * time.Second

// Record prices r and writes it to the request log. It runs after the
// response, when the client may be gone and ctx canceled; the row must
// still be written, so ctx's cancellation is dropped (its values, like the
// request ID, are kept) and a timeout puts a bound back.
//
// A failed insert is logged and swallowed: the client already has its
// answer, and losing a log row is better than failing a request that was
// served (and billed upstream).
func (s *Service) Record(ctx context.Context, r Request) {
	if r.Model == "" {
		r.Model = r.Requested
	}
	cost := s.Cost(ctx, r)
	if label, ok := s.metricsModel(r); ok {
		s.Metrics.Billed(label, r.Usage, cost)
	}
	if s.Store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	err := s.Store.LogRequest(ctx, store.RequestLog{
		ClientID:     r.Caller.ClientID,
		APIKeyID:     r.Caller.KeyID,
		RequestID:    r.RequestID,
		Model:        r.Model,
		Stream:       r.Stream,
		Status:       r.Status,
		ErrorType:    r.ErrorType,
		InputTokens:  r.Usage.InputTokens,
		OutputTokens: r.Usage.OutputTokens,
		CostMicroUSD: cost,
		Duration:     r.Duration,
	})
	if err != nil {
		s.logger().ErrorContext(ctx, "request log insert failed", "err", err)
	}
}

// Cost prices r's usage in micro-USD. It tries the model that answered (a
// hedge may have answered with a cheaper one), then the model that passed
// Admit (an answer may carry a dated snapshot ID missing from the table). A
// served request is never silently recorded as free: if neither has a
// price, that is logged as an error.
func (s *Service) Cost(ctx context.Context, r Request) int64 {
	if s.Prices == nil {
		return 0
	}
	if c, ok := s.Prices.Cost(r.Model, r.Usage); ok {
		return c
	}
	c, ok := s.Prices.Cost(r.Requested, r.Usage)
	if !ok && r.Usage != (gateway.Usage{}) {
		s.logger().ErrorContext(ctx, "request not billed: no price for the model",
			"answered", r.Model, "requested", r.Requested)
	}
	return c
}

// metricsModel picks the model label for the billing metrics. Only models
// in the price table qualify: a request refused by the allowlist carries
// whatever model name the client sent, and a label taken from that would
// let any client create time series at will.
func (s *Service) metricsModel(r Request) (string, bool) {
	if s.Prices == nil {
		return r.Model, true
	}
	for _, m := range []string{r.Model, r.Requested} {
		if s.Prices.Known(m) {
			return m, true
		}
	}
	return "", false
}

// EstimateTokens guesses a token count from text, about 4 bytes per token
// for English. Only for a stream cut off before the provider reported
// usage: the tokens were generated and paid for upstream, and an estimate
// is closer to the truth than zero.
func EstimateTokens(bytes int) int {
	return (bytes + 3) / 4
}

// MonthStart is 00:00 UTC on the first day of t's month in UTC. Budgets use
// the calendar month in UTC everywhere (server, SQL, gatewayctl), whatever
// the server's time zone.
func MonthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) logger() *slog.Logger {
	if s.Logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return s.Logger
}
