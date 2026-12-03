package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/elsant/llm-gateway/internal/gateway"
)

// sse builds an SSE body from (event, data) pairs, the way the API sends it.
func sse(events ...string) string {
	var sb strings.Builder
	for i := 0; i+1 < len(events); i += 2 {
		sb.WriteString("event: " + events[i] + "\n")
		sb.WriteString("data: " + events[i+1] + "\n\n")
	}
	return sb.String()
}

func delta(text string) string {
	b, _ := json.Marshal(map[string]any{
		"type": "content_block_delta", "index": 0,
		"delta": map[string]string{"type": "text_delta", "text": text},
	})
	return string(b)
}

const (
	evStart     = `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-opus-5-5","stop_reason":null,"usage":{"input_tokens":5,"output_tokens":1}}}`
	evBlock     = `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`
	evPing      = `{"type":"ping"}`
	evBlockStop = `{"type":"content_block_stop","index":0}`
	evMsgDelta  = `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3}}`
	evStop      = `{"type":"message_stop"}`
)

// collectStream reads ch to the end: the texts and the error of the last chunk.
func collectStream(t *testing.T, ch <-chan gateway.Chunk) ([]string, error) {
	t.Helper()
	var texts []string
	timeout := time.After(5 * time.Second)
	for {
		select {
		case c, ok := <-ch:
			if !ok {
				return texts, nil
			}
			if c.Err != nil {
				if _, more := <-ch; more {
					t.Error("chunk after the error chunk")
				}
				return texts, c.Err
			}
			if c.End != nil {
				continue // metadata; TestStream_EndCarriesUsage checks it
			}
			texts = append(texts, c.Text)
		case <-timeout:
			t.Fatal("stream not closed")
		}
	}
}

func TestReadStream(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		want    []string
		wantErr error  // errors.Is target
		wantAPI string // APIError.Type, if an API error is expected
	}{
		{
			name: "full stream",
			body: sse("message_start", evStart, "content_block_start", evBlock, "ping", evPing,
				"content_block_delta", delta("Hello"), "content_block_delta", delta(", wor"),
				"content_block_delta", delta("ld"), "content_block_stop", evBlockStop,
				"message_delta", evMsgDelta, "message_stop", evStop),
			want: []string{"Hello", ", wor", "ld"},
		},
		{
			name: "multi-line data and comments",
			body: ": keep-alive\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\ndata: \"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
				sse("message_stop", evStop),
			want: []string{"hi"},
		},
		{
			name: "CRLF line endings",
			body: strings.ReplaceAll(sse("content_block_delta", delta("x"), "message_stop", evStop), "\n", "\r\n"),
			want: []string{"x"},
		},
		{
			name: "unknown events and non-text deltas are skipped",
			body: sse("future_event", `{"type":"future_event"}`,
				"content_block_delta", `{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"hm"}}`,
				"content_block_delta", `not json`,
				"content_block_delta", delta("ok"), "message_stop", evStop),
			want: []string{"ok"},
		},
		{
			name:    "error event mid-stream",
			body:    sse("content_block_delta", delta("par"), "error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`),
			want:    []string{"par"},
			wantAPI: "overloaded_error",
		},
		{
			name:    "rate limit event matches the sentinel",
			body:    sse("error", `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`),
			wantErr: gateway.ErrRateLimited,
			wantAPI: "rate_limit_error",
		},
		{
			name:    "connection dropped before message_stop",
			body:    sse("content_block_delta", delta("cut")),
			want:    []string{"cut"},
			wantErr: errUnexpectedEnd,
		},
		{
			name:    "empty body",
			body:    "",
			wantErr: errUnexpectedEnd,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			_, err := readStream(strings.NewReader(tt.body), func(s string) bool {
				got = append(got, s)
				return true
			})
			if !slices.Equal(got, tt.want) {
				t.Errorf("texts = %q, want %q", got, tt.want)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
			var apiErr *gateway.APIError
			switch {
			case tt.wantAPI != "" && (!errors.As(err, &apiErr) || apiErr.Type != tt.wantAPI):
				t.Errorf("err = %v, want APIError of type %s", err, tt.wantAPI)
			case tt.wantAPI == "" && tt.wantErr == nil && err != nil:
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestReadStream_StopsWhenEmitReturnsFalse(t *testing.T) {
	body := sse("content_block_delta", delta("a"), "content_block_delta", delta("b"), "message_stop", evStop)
	var got []string
	_, err := readStream(strings.NewReader(body), func(s string) bool {
		got = append(got, s)
		return false
	})
	if err != nil || !slices.Equal(got, []string{"a"}) {
		t.Errorf("got %q, %v; want [a], nil", got, err)
	}
}

func TestStream(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream bool `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !req.Stream {
			t.Errorf("request stream = %v (%v), want true", req.Stream, err)
		}
		if got := r.Header.Get("Accept"); got != "text/event-stream" {
			t.Errorf("Accept = %q", got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse("message_start", evStart, "content_block_delta", delta("Hi"),
			"content_block_delta", delta(" there"), "message_stop", evStop))
	})

	ch, err := c.Stream(context.Background(), userRequest("hi"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := collectStream(t, ch)
	if err != nil || !slices.Equal(got, []string{"Hi", " there"}) {
		t.Errorf("got %q, %v; want [Hi  there], nil", got, err)
	}
}

func TestReadStream_End(t *testing.T) {
	body := sse("message_start", evStart, "content_block_delta", delta("Hi"),
		"message_delta", evMsgDelta, "message_stop", evStop)
	end, err := readStream(strings.NewReader(body), func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	want := gateway.Response{Model: "claude-opus-5-5", StopReason: "end_turn", Usage: gateway.Usage{InputTokens: 5, OutputTokens: 3}}
	if end != want {
		t.Errorf("end = %+v, want %+v (input from message_start, output total from message_delta)", end, want)
	}
}

func TestStream_EndCarriesUsage(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, sse("message_start", evStart, "content_block_delta", delta("Hi"),
			"message_delta", evMsgDelta, "message_stop", evStop))
	})
	ch, err := c.Stream(context.Background(), userRequest("hi"))
	if err != nil {
		t.Fatal(err)
	}
	var last gateway.Chunk
	for chunk := range ch {
		last = chunk
	}
	if last.End == nil || last.End.Usage != (gateway.Usage{InputTokens: 5, OutputTokens: 3}) {
		t.Errorf("last chunk = %+v, want End with usage 5/3", last)
	}
}

func TestStream_HTTPErrorIsReturnedDirectly(t *testing.T) {
	c := newTestClient(t, respond(http.StatusUnauthorized,
		`{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`))

	ch, err := c.Stream(context.Background(), userRequest("hi"))
	if ch != nil {
		t.Error("channel must be nil on error")
	}
	if !errors.Is(err, gateway.ErrUnauthorized) || !strings.HasPrefix(err.Error(), "anthropic: ") {
		t.Errorf("err = %v, want anthropic-prefixed ErrUnauthorized", err)
	}
}

func TestStream_ErrorChunkIsPrefixed(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, sse("content_block_delta", delta("x"),
			"error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))
	})
	ch, err := c.Stream(context.Background(), userRequest("hi"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = collectStream(t, ch)
	if err == nil || !strings.HasPrefix(err.Error(), "anthropic: api: 529") {
		t.Errorf("err = %v, want it to start with %q", err, "anthropic: api: 529")
	}
}

func TestStream_CancelStopsProducer(t *testing.T) {
	// Registered first, so it runs last: after the server and the client's
	// idle connections are closed by the cleanups below.
	t.Cleanup(func() { goleak.VerifyNone(t) })

	release := make(chan struct{})
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		_, _ = io.WriteString(w, sse("content_block_delta", delta("first")))
		flusher.Flush()
		// Hang like a slow model until the client goes away.
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	t.Cleanup(func() { close(release) })
	t.Cleanup(c.httpClient.CloseIdleConnections)

	ctx, cancel := context.WithCancel(context.Background())
	ch, err := c.Stream(ctx, userRequest("hi"))
	if err != nil {
		t.Fatal(err)
	}
	if first := <-ch; first.Text != "first" {
		t.Fatalf("first chunk = %+v", first)
	}
	cancel()

	select {
	case c, ok := <-ch:
		if ok {
			t.Errorf("got chunk %+v after cancel, want the channel closed", c)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("channel not closed after cancel: producer goroutine leaked")
	}
}
