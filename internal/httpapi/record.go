package httpapi

import (
	"net/http"
	"time"

	"github.com/elsant/llm-gateway/internal/billing"
	"github.com/elsant/llm-gateway/internal/gateway"
)

// outcome collects what the request log needs while the handler runs.
// Handlers fill it in; record hands it to billing when the handler returns.
type outcome struct {
	start     time.Time
	requested string // the model that passed the allowlist
	model     string // requested, replaced by the provider's answer
	stream    bool
	usage     gateway.Usage
	errType   string // set where the handler knows it better than the status does
}

// served notes the model and usage of a successful answer.
func (o *outcome) served(resp gateway.Response) {
	if resp.Model != "" {
		o.model = resp.Model // a hedge may have answered with another provider
	}
	o.usage = resp.Usage
}

// record turns the outcome into a request log row. The HTTP part is here
// (final status, error type for statuses the handler didn't name); pricing
// and the insert are billing's.
func (s *Server) record(r *http.Request, rec *statusRecorder, o *outcome) {
	caller, ok := CallerFrom(r.Context())
	if !ok {
		return // not authenticated: no client to bill
	}
	status := rec.status
	if status == 0 {
		status = http.StatusInternalServerError // panicked before writing anything
	}
	errType := o.errType
	if errType == "" && status >= 400 {
		errType = errorTypeFor(status)
	}
	s.Billing.Record(r.Context(), billing.Request{
		Caller:    caller,
		RequestID: RequestID(r.Context()),
		Requested: o.requested,
		Model:     o.model,
		Stream:    o.stream,
		Status:    status,
		ErrorType: errType,
		Usage:     o.usage,
		Duration:  time.Since(o.start),
	})
}

// errorTypeFor names the error type of a status written without one known
// to the handler (decode and validation errors).
func errorTypeFor(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return errUnauthorized
	case http.StatusPaymentRequired:
		return errBudgetExceeded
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
