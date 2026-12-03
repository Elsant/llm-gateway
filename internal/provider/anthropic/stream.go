package anthropic

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/elsant/llm-gateway/internal/gateway"
	"github.com/elsant/llm-gateway/internal/provider/anthropic/api"
)

// Client must satisfy gateway.Streamer as well.
var _ gateway.Streamer = (*Client)(nil)

// maxEventSize caps one SSE line. Text deltas are small; the cap only
// protects against a broken or hostile server sending an endless line.
const maxEventSize = 1 << 20

// errUnexpectedEnd is sent when the body ends before message_stop.
var errUnexpectedEnd = errors.New("stream ended before message_stop")

// Stream sends req with stream: true and returns the text deltas as they
// arrive. HTTP errors (401, 429, ...) are returned directly, like Complete;
// errors after the 200 (an "error" event, a dropped connection) arrive as
// the last Chunk. All errors are prefixed with "anthropic: ".
func (c *Client) Stream(ctx context.Context, req gateway.Request) (<-chan gateway.Chunk, error) {
	body, err := c.openStream(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("anthropic: %w", err)
	}

	out := make(chan gateway.Chunk)
	go func() {
		defer close(out)
		// Closing the body also unblocks a pending read if the reader of
		// out went away; the request ctx does the same on cancel.
		defer func() { _ = body.Close() }()

		end, err := readStream(body, func(text string) bool {
			return gateway.Send(ctx, out, gateway.Chunk{Text: text})
		})
		switch {
		case err == nil:
			gateway.Send(ctx, out, gateway.Chunk{End: &end})
		case ctx.Err() == nil:
			gateway.Send(ctx, out, gateway.Chunk{Err: fmt.Errorf("anthropic: %w", err)})
		}
	}()
	return out, nil
}

// openStream sends the request and returns the body of a 2xx response.
func (c *Client) openStream(ctx context.Context, req gateway.Request) (io.ReadCloser, error) {
	msg := toMessageRequest(req)
	msg.Stream = true
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("new request: %w", err)
	}
	c.setHeaders(httpReq)
	httpReq.Header.Set("Accept", "text/event-stream")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer func() { _ = resp.Body.Close() }()
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return nil, fmt.Errorf("api: %w", parseAPIError(resp.StatusCode, errBody))
	}
	return resp.Body, nil
}

// readStream parses the server-sent events in r and calls emit for every
// text delta. After message_stop it returns the response metadata (model,
// stop reason, usage; no text) and nil. It also returns nil when emit
// returns false (the reader went away), the API error of an "error" event,
// and errUnexpectedEnd if the body ends before message_stop.
func readStream(r io.Reader, emit func(text string) bool) (gateway.Response, error) {
	var (
		done   bool  // message_stop seen, or the reader went away
		apiErr error // from an "error" event
		end    gateway.Response
	)
	err := readEvents(r, func(data []byte) bool {
		var ev api.StreamEvent
		if json.Unmarshal(data, &ev) != nil {
			return true // a payload we can't parse is skipped, not fatal
		}
		switch ev.Type {
		case "message_start":
			if m := ev.Message; m != nil {
				end.Model = m.Model
				end.Usage.InputTokens = m.Usage.InputTokens
			}
		case "message_delta":
			if ev.Delta != nil && ev.Delta.StopReason != "" {
				end.StopReason = ev.Delta.StopReason
			}
			if u := ev.Usage; u != nil {
				end.Usage.OutputTokens = u.OutputTokens // running total
				if u.InputTokens > 0 {
					end.Usage.InputTokens = u.InputTokens
				}
			}
		case "content_block_delta":
			if ev.Delta != nil && ev.Delta.Type == "text_delta" && ev.Delta.Text != "" {
				done = !emit(ev.Delta.Text)
				return !done
			}
		case "message_stop":
			done = true
			return false
		case "error":
			apiErr = streamError(ev.Error)
			return false
		}
		return true // ping, content_block_start/stop, unknown events
	})
	switch {
	case apiErr != nil:
		return gateway.Response{}, fmt.Errorf("api: %w", apiErr)
	case done:
		return end, nil
	case err != nil:
		return gateway.Response{}, fmt.Errorf("read stream: %w", err)
	default:
		return gateway.Response{}, errUnexpectedEnd
	}
}

// readEvents splits an SSE body into events and calls handle with each
// event's data (several "data:" lines joined with "\n"). It stops when
// handle returns false or r ends, and returns only read errors.
//
// The "event:" line is ignored: the Messages API repeats the event name in
// the JSON "type" field. Comment lines (starting with ':') are ignored too.
func readEvents(r io.Reader, handle func(data []byte) bool) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxEventSize)

	var data []byte
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 { // a blank line ends the event
			if len(data) > 0 && !handle(data) {
				return nil
			}
			data = data[:0]
			continue
		}
		value, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue // event:, id:, retry:, comments
		}
		value = bytes.TrimPrefix(value, []byte(" "))
		if len(data) > 0 {
			data = append(data, '\n')
		}
		data = append(data, value...)
	}
	return sc.Err() // nil at EOF; an event without its blank line is dropped, per the SSE spec
}

// streamError turns the error object of an "error" event into an APIError.
// The HTTP status was 200 by then, so the status is inferred from the error
// type to keep errors.Is(err, gateway.ErrRateLimited) and friends working.
func streamError(d *api.ErrorDetail) *gateway.APIError {
	if d == nil {
		return &gateway.APIError{Status: http.StatusInternalServerError, Message: "error event without details"}
	}
	status, ok := errorTypeStatus[d.Type]
	if !ok {
		status = http.StatusInternalServerError
	}
	return &gateway.APIError{Status: status, Type: d.Type, Message: d.Message}
}

// errorTypeStatus maps Messages API error types to the HTTP status the API
// uses for them (https://docs.anthropic.com/en/api/errors).
var errorTypeStatus = map[string]int{
	"invalid_request_error": http.StatusBadRequest,
	"authentication_error":  http.StatusUnauthorized,
	"permission_error":      http.StatusForbidden,
	"not_found_error":       http.StatusNotFound,
	"request_too_large":     http.StatusRequestEntityTooLarge,
	"rate_limit_error":      http.StatusTooManyRequests,
	"api_error":             http.StatusInternalServerError,
	"overloaded_error":      529,
}
