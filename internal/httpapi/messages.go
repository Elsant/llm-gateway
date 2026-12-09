package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/elsant/llm-gateway/internal/billing"
	"github.com/elsant/llm-gateway/internal/gateway"
)

// maxTokensLimit caps max_tokens: a typo like 1000000 should be a 400 here,
// not a long and expensive request upstream.
const maxTokensLimit = 64_000

// messageRequest is the body of POST /v1/messages.
type messageRequest struct {
	Model     string    `json:"model"` // empty = the server's default
	MaxTokens int       `json:"max_tokens"`
	System    string    `json:"system"`
	Messages  []message `json:"messages"`
	Stream    bool      `json:"stream"`
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// messageResponse is the body of a non-streamed reply.
type messageResponse struct {
	Model      string `json:"model"`
	Content    string `json:"content"`
	StopReason string `json:"stop_reason"`
	Usage      usage  `json:"usage"`
}

type usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// validate checks the request and returns every problem at once, keyed by
// JSON path, so a client fixes them in one round trip instead of one by one.
func (m *messageRequest) validate() *requestError {
	fields := map[string]string{}
	switch {
	case m.MaxTokens <= 0:
		fields["max_tokens"] = "must be positive"
	case m.MaxTokens > maxTokensLimit:
		fields["max_tokens"] = fmt.Sprintf("must not exceed %d", maxTokensLimit)
	}
	if len(m.Messages) == 0 {
		fields["messages"] = "must not be empty"
	}
	for i, msg := range m.Messages {
		if msg.Role != string(gateway.RoleUser) && msg.Role != string(gateway.RoleAssistant) {
			fields[fmt.Sprintf("messages[%d].role", i)] = `must be "user" or "assistant"`
		}
		if strings.TrimSpace(msg.Content) == "" {
			fields[fmt.Sprintf("messages[%d].content", i)] = "must not be empty"
		}
	}
	if n := len(m.Messages); n > 0 && m.Messages[n-1].Role != string(gateway.RoleUser) {
		fields[fmt.Sprintf("messages[%d].role", n-1)] = `the last message must be from "user"`
	}
	if len(fields) == 0 {
		return nil
	}
	e := badRequest("invalid request, see fields")
	e.fields = fields
	return e
}

func (m *messageRequest) toGateway(defaultModel string) gateway.Request {
	req := gateway.Request{Model: m.Model, MaxTokens: m.MaxTokens, System: m.System}
	if req.Model == "" {
		req.Model = defaultModel
	}
	for _, msg := range m.Messages {
		req.Messages = append(req.Messages, gateway.Message{Role: gateway.Role(msg.Role), Text: msg.Content})
	}
	return req
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	// Own recorder: the request log needs the final status, whatever path
	// below writes it.
	rec := &statusRecorder{ResponseWriter: w}
	w = rec
	o := &outcome{start: time.Now()}
	defer s.record(r, rec, o)

	var body messageRequest
	if err := decodeJSON(w, r, &body); err != nil {
		err.write(w)
		return
	}
	req := body.toGateway(s.DefaultModel)
	o.requested, o.model, o.stream = req.Model, req.Model, body.Stream
	if err := body.validate(); err != nil {
		err.write(w)
		return
	}
	caller, _ := CallerFrom(r.Context()) // set by authenticate
	if err := s.Billing.Admit(r.Context(), caller, req.Model); err != nil {
		o.errType = s.writeAdmitError(w, r, err)
		return
	}

	if body.Stream {
		s.streamMessages(w, r, req, o)
		return
	}
	resp, err := s.Provider.Complete(r.Context(), req)
	if err != nil {
		o.errType = s.writeProviderError(w, r, err)
		return
	}
	o.served(resp)
	writeJSON(w, http.StatusOK, messageResponse{
		Model:      resp.Model,
		Content:    resp.Text,
		StopReason: resp.StopReason,
		Usage:      usage{InputTokens: resp.Usage.InputTokens, OutputTokens: resp.Usage.OutputTokens},
	})
	// net/http buffers a small body until the handler returns; without this
	// Flush the client would also wait for the deferred request log insert.
	_ = http.NewResponseController(w).Flush()
}

// streamMessages answers with server-sent events:
//
//	event: delta
//	data: {"text":"Hello"}
//
//	event: done
//	data: {"model":"...","stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":3}}
//
// An error before the first byte is a normal JSON error response with its
// status. Once the 200 is sent the status can't change, so a later failure
// is an "error" event with the usual error body as data, and ends the stream.
func (s *Server) streamMessages(w http.ResponseWriter, r *http.Request, req gateway.Request, o *outcome) {
	// The handler may stop reading early (write failed, error chunk). Its
	// own cancel stops the producer right then, instead of relying on
	// net/http to cancel r.Context() at some point after we return.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	chunks, err := gateway.Stream(ctx, s.Provider, req)
	if err != nil {
		o.errType = s.writeProviderError(w, r, err)
		return
	}

	streamDone := s.Metrics.StreamStarted()
	defer streamDone()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no") // tell nginx-style proxies not to buffer the stream
	w.WriteHeader(http.StatusOK)

	// ResponseController finds Flush through wrappers that implement
	// Unwrap (our statusRecorder does); a plain w.(http.Flusher) would not.
	rc := http.NewResponseController(w)
	send := func(event string, v any) bool {
		data, _ := json.Marshal(v) // only our own plain structs: can't fail
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data); err != nil {
			return false // client gone; r.Context() is canceled too
		}
		return rc.Flush() == nil
	}

	var (
		end  *gateway.Response
		sent int // bytes of text delivered, for the estimate below
	)
	// clientGone bills a stream the client abandoned. Usage arrives only
	// with the End chunk, which never comes once we stop reading (and we
	// must stop: draining would keep the provider generating, and billing,
	// for nobody). So the row gets an estimate: the prompt for input, what
	// was sent for output.
	clientGone := func() {
		o.errType = errClientClosed
		var prompt int
		for _, m := range req.Messages {
			prompt += len(m.Text)
		}
		prompt += len(req.System)
		o.usage = gateway.Usage{InputTokens: billing.EstimateTokens(prompt), OutputTokens: billing.EstimateTokens(sent)}
	}
	for chunk := range chunks {
		switch {
		case chunk.Err != nil:
			status, typ, msg := classify(chunk.Err)
			o.errType = typ // the status stays 200: it was sent with the first byte
			s.logger().ErrorContext(r.Context(), "stream failed", "status", status, "err", chunk.Err)
			send("error", errorBody{Error: errorDetail{Type: typ, Message: msg}})
			return
		case chunk.End != nil:
			end = chunk.End
		default:
			if sent == 0 {
				s.Metrics.FirstToken(req.Model, o.start)
			}
			if !send("delta", map[string]string{"text": chunk.Text}) {
				clientGone()
				return
			}
			sent += len(chunk.Text)
		}
	}
	// The channel also closes without an error chunk when ctx is done; then
	// the client is gone and there is no one to tell.
	if r.Context().Err() != nil {
		clientGone()
		return
	}
	done := messageResponse{}
	if end != nil {
		o.served(*end)
		done = messageResponse{Model: end.Model, StopReason: end.StopReason,
			Usage: usage{InputTokens: end.Usage.InputTokens, OutputTokens: end.Usage.OutputTokens}}
	}
	send("done", doneEvent{Model: done.Model, StopReason: done.StopReason, Usage: done.Usage})
}

// doneEvent is the data of the final SSE event: everything of a
// messageResponse except the text, which went out in the deltas.
type doneEvent struct {
	Model      string `json:"model"`
	StopReason string `json:"stop_reason"`
	Usage      usage  `json:"usage"`
}

// writeAdmitError maps a refusal of billing.Admit to a response and
// returns the error type it wrote.
func (s *Server) writeAdmitError(w http.ResponseWriter, r *http.Request, err error) string {
	var (
		unknown *billing.UnknownModelError
		budget  *billing.BudgetExceededError
	)
	switch {
	case errors.As(err, &unknown):
		e := badRequest("unknown model, see fields")
		e.fields = map[string]string{"model": "not served by this gateway; supported: " + strings.Join(unknown.Supported, ", ")}
		e.write(w)
		return errInvalidRequest
	case errors.As(err, &budget):
		// 402, not 429: retrying soon won't help, the budget resets on the
		// first of the month (or when an admin raises it).
		writeError(w, http.StatusPaymentRequired, errBudgetExceeded, budget.Error())
		return errBudgetExceeded
	default:
		// Couldn't check: refuse rather than serve over a budget.
		s.logger().ErrorContext(r.Context(), "admission check failed", "err", err)
		writeError(w, http.StatusInternalServerError, errInternal, "internal error")
		return errInternal
	}
}

// writeProviderError maps a provider failure to a response. Details stay in
// the log: a client of the gateway gets a status and a type it can act on,
// not the upstream's raw message (which can mention the gateway's own key).
//
// It returns the error type it wrote, for the request log.
func (s *Server) writeProviderError(w http.ResponseWriter, r *http.Request, err error) string {
	status, typ, msg := classify(err)
	level := slogLevel(status)
	s.logger().Log(r.Context(), level, "provider failed", "status", status, "err", err)
	writeError(w, status, typ, msg)
	return typ
}

// classify picks the status, error type and client-facing message for a
// provider error.
func classify(err error) (status int, typ, msg string) {
	var apiErr *gateway.APIError
	switch {
	case errors.Is(err, gateway.ErrRateLimited):
		// Ours (ratelimit) or the provider's: either way the client should
		// slow down and retry.
		return http.StatusTooManyRequests, errRateLimited, "rate limit exceeded, retry later"
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout, errUpstreamTimeout, "provider did not answer in time"
	case errors.Is(err, context.Canceled):
		// The client hung up; nobody reads this. 499 is nginx's "client
		// closed request", useful only in our own logs.
		return 499, errInvalidRequest, "client closed request"
	case errors.As(err, &apiErr) && apiErr.Status == http.StatusBadRequest:
		// The provider rejected what the client sent (unknown model, prompt
		// too long): that is the client's to fix, so pass it on.
		return http.StatusBadRequest, errInvalidRequest, "provider rejected the request: " + apiErr.Message
	default:
		// 401 from the provider means the gateway's key is wrong: not the
		// client's problem, so it is a 502 like any other upstream failure.
		return http.StatusBadGateway, errUpstream, "provider request failed"
	}
}
