package httpapi

import (
	"context"
	"net/http"
	"time"

	"github.com/elsant/llm-gateway/internal/gateway"
	"github.com/elsant/llm-gateway/internal/store"
)

// RequestLogger stores one row per request. *store.Store implements it.
type RequestLogger interface {
	LogRequest(ctx context.Context, r store.RequestLog) error
}

// recordTimeout bounds the log insert. It runs after the client has its
// answer, so it only delays freeing the handler goroutine.
const recordTimeout = 5 * time.Second

// outcome collects what the request log needs while the handler runs.
// Handlers fill it in; record turns it into a row when the handler returns.
type outcome struct {
	start   time.Time
	model   string // requested (after the default); replaced by the provider's answer
	stream  bool
	usage   gateway.Usage
	errType string // set where the handler knows it better than the status does
}

// served notes the model and usage of a successful answer.
func (o *outcome) served(resp gateway.Response) {
	if resp.Model != "" {
		o.model = resp.Model // a hedge may have answered with another provider
	}
	o.usage = resp.Usage
}

// record writes the request log row. A failed insert is logged and
// swallowed: the client already has its answer, and losing a log row is
// better than failing a request that succeeded.
func (s *Server) record(r *http.Request, rec *statusRecorder, o *outcome) {
	caller, ok := CallerFrom(r.Context())
	if !ok || s.Log == nil {
		return
	}
	status := rec.status
	if status == 0 {
		status = http.StatusInternalServerError // panicked before writing anything
	}
	errType := o.errType
	if errType == "" && status >= 400 {
		errType = errorTypeFor(status)
	}
	cost, _ := s.Prices.Cost(o.model, o.usage) // unknown model (or no table): 0

	// The client may be gone and r.Context() canceled; the row must still
	// be written. WithoutCancel keeps the values (request ID) but drops the
	// cancellation, and the timeout puts a bound back.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), recordTimeout)
	defer cancel()
	err := s.Log.LogRequest(ctx, store.RequestLog{
		ClientID:     caller.ClientID,
		APIKeyID:     caller.KeyID,
		RequestID:    RequestID(r.Context()),
		Model:        o.model,
		Stream:       o.stream,
		Status:       status,
		ErrorType:    errType,
		InputTokens:  o.usage.InputTokens,
		OutputTokens: o.usage.OutputTokens,
		CostMicroUSD: cost,
		Duration:     time.Since(o.start),
	})
	if err != nil {
		s.logger().ErrorContext(ctx, "request log insert failed", "request_id", RequestID(ctx), "err", err)
	}
}

// errorTypeFor names the error type of a status written without one known
// to the handler (decode and validation errors).
func errorTypeFor(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return errUnauthorized
	case http.StatusRequestEntityTooLarge:
		return errTooLarge
	case http.StatusTooManyRequests:
		return errRateLimited
	case http.StatusBadGateway:
		return errUpstream
	case http.StatusGatewayTimeout:
		return errUpstreamTimeout
	case http.StatusInternalServerError:
		return errInternal
	default:
		return errInvalidRequest
	}
}
