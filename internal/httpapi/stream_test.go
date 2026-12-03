package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/elsant/llm-gateway/internal/gateway"
	"github.com/elsant/llm-gateway/internal/provider/echo"
)

// sseEvent is one parsed server-sent event.
type sseEvent struct {
	name string
	data string
}

func parseSSE(t *testing.T, body string) []sseEvent {
	t.Helper()
	var events []sseEvent
	var cur sseEvent
	sc := bufio.NewScanner(strings.NewReader(body))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			events = append(events, cur)
			cur = sseEvent{}
		case strings.HasPrefix(line, "event: "):
			cur.name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			cur.data = strings.TrimPrefix(line, "data: ")
		default:
			t.Fatalf("unexpected SSE line %q", line)
		}
	}
	return events
}

const streamBody = `{"stream": true, "max_tokens": 16, "messages": [{"role": "user", "content": "one two three"}]}`

func TestStream_Fallback(t *testing.T) {
	s, _ := newTestServer(echo.Provider{}) // no native streaming: word by word
	rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", streamBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q", ct)
	}
	if !rec.Flushed {
		t.Error("stream was never flushed: a proxy or the client would see nothing until the end")
	}

	events := parseSSE(t, rec.Body.String())
	var text strings.Builder
	for _, ev := range events[:len(events)-1] {
		if ev.name != "delta" {
			t.Fatalf("event %q before done", ev.name)
		}
		var d struct{ Text string }
		if err := json.Unmarshal([]byte(ev.data), &d); err != nil {
			t.Fatal(err)
		}
		text.WriteString(d.Text)
	}
	if text.String() != "one two three" {
		t.Errorf("deltas joined = %q", text.String())
	}
	last := events[len(events)-1]
	if last.name != "done" {
		t.Fatalf("last event = %+v, want done", last)
	}
	var done doneEvent
	if err := json.Unmarshal([]byte(last.data), &done); err != nil {
		t.Fatal(err)
	}
	if want := (doneEvent{Model: echo.Model, StopReason: "end_turn", Usage: usage{InputTokens: 3, OutputTokens: 3}}); done != want {
		t.Errorf("done = %+v, want %+v", done, want)
	}
}

// streamer is a provider with native streaming that sends the given chunks.
type streamer struct {
	echo.Provider
	chunks  []gateway.Chunk
	openErr error
}

func (s streamer) Stream(ctx context.Context, _ gateway.Request) (<-chan gateway.Chunk, error) {
	if s.openErr != nil {
		return nil, s.openErr
	}
	out := make(chan gateway.Chunk)
	go func() {
		defer close(out)
		for _, c := range s.chunks {
			if !gateway.Send(ctx, out, c) {
				return
			}
		}
	}()
	return out, nil
}

func TestStream_ErrorBeforeFirstByteIsJSON(t *testing.T) {
	s, _ := newTestServer(streamer{openErr: &gateway.APIError{Status: 429}})
	rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", streamBody)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 (nothing was sent yet, so the status can still say it)", rec.Code)
	}
	if decodeErrorBody(t, rec).Type != errRateLimited {
		t.Errorf("body %s", rec.Body)
	}
}

func TestStream_MidStreamErrorIsAnEvent(t *testing.T) {
	s, logs := newTestServer(streamer{chunks: []gateway.Chunk{
		{Text: "partial "},
		{Err: &gateway.APIError{Status: 529, Type: "overloaded_error"}},
		{Text: "never sent"},
	}})
	rec := do(t, s.Handler(), http.MethodPost, "/v1/messages", streamBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: the 200 was already sent before the error", rec.Code)
	}
	events := parseSSE(t, rec.Body.String())
	if len(events) != 2 || events[0].name != "delta" || events[1].name != "error" {
		t.Fatalf("events = %+v, want delta then error", events)
	}
	var body errorBody
	if err := json.Unmarshal([]byte(events[1].data), &body); err != nil || body.Error.Type != errUpstream {
		t.Errorf("error event data = %s (%v)", events[1].data, err)
	}
	if !strings.Contains(logs.String(), "stream failed") {
		t.Errorf("mid-stream error not logged:\n%s", logs)
	}
}

func TestStream_ClientGoneStopsProducer(t *testing.T) {
	// The producer would send forever; canceling the request must stop it
	// (goleak in TestMain checks that its goroutine is gone).
	endless := make([]gateway.Chunk, 1000)
	for i := range endless {
		endless[i] = gateway.Chunk{Text: "x"}
	}
	s, _ := newTestServer(streamer{chunks: endless})

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/messages", strings.NewReader(streamBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testKey.Plain)
	rec := &cancelAfterWrites{ResponseRecorder: httptest.NewRecorder(), n: 3, cancel: cancel}
	s.Handler().ServeHTTP(rec, req)

	if strings.Contains(rec.Body.String(), "event: done") {
		t.Error("done sent to a client that went away")
	}
	if strings.Count(rec.Body.String(), "event: delta") >= len(endless) {
		t.Error("the whole stream was sent despite the cancel")
	}
}

// cancelAfterWrites cancels the request context after n writes, as if the
// client disconnected mid-stream.
type cancelAfterWrites struct {
	*httptest.ResponseRecorder
	n      int
	cancel context.CancelFunc
}

func (c *cancelAfterWrites) Write(b []byte) (int, error) {
	c.n--
	if c.n == 0 {
		c.cancel()
	}
	return c.ResponseRecorder.Write(b)
}
