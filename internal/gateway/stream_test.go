package gateway

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeProvider returns a fixed response or error.
type fakeProvider struct {
	text string
	err  error
}

func (f fakeProvider) Complete(context.Context, Request) (Response, error) {
	return Response{Text: f.text}, f.err
}

// streamingProvider implements Streamer by sending its chunks as given.
type streamingProvider struct {
	fakeProvider
	chunks []Chunk
}

func (s streamingProvider) Stream(ctx context.Context, _ Request) (<-chan Chunk, error) {
	out := make(chan Chunk)
	go func() {
		defer close(out)
		for _, c := range s.chunks {
			if !Send(ctx, out, c) {
				return
			}
		}
	}()
	return out, nil
}

// collect reads ch to the end and returns the texts and the final error.
func collect(ch <-chan Chunk) ([]string, error) {
	var got []string
	for c := range ch { // ends when the sender closes the channel
		if c.Err != nil {
			return got, c.Err
		}
		if c.End != nil {
			continue
		}
		got = append(got, c.Text)
	}
	return got, nil
}

func TestSplitWords(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"hello", []string{"hello"}},
		{"hello world", []string{"hello ", "world"}},
		{"  lead  and trail  ", []string{"  lead  ", "and ", "trail  "}},
		{"line one\nline two\n", []string{"line ", "one\n", "line ", "two\n"}},
		{"привет, мир", []string{"привет, ", "мир"}},
		{"   ", []string{"   "}},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got := splitWords(tt.in)
			if !slices.Equal(got, tt.want) {
				t.Errorf("splitWords(%q) = %q, want %q", tt.in, got, tt.want)
			}
			if joined := strings.Join(got, ""); joined != tt.in {
				t.Errorf("joined = %q, want the original %q", joined, tt.in)
			}
		})
	}
}

func TestStream_FallbackSplitsWords(t *testing.T) {
	ch, err := Stream(context.Background(), fakeProvider{text: "Go has channels"}, Request{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Go ", "has ", "channels"}
	got, err := collect(ch)
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("got %q, %v; want %q, nil", got, err, want)
	}
}

func TestStream_FallbackEndsWithMetadata(t *testing.T) {
	p := fakeProvider{text: "a b"}
	ch, err := Stream(context.Background(), p, Request{})
	if err != nil {
		t.Fatal(err)
	}
	var last Chunk
	for c := range ch {
		last = c
	}
	want, _ := p.Complete(context.Background(), Request{})
	want.Text = ""
	if last.End == nil || *last.End != want || last.Text != "" {
		t.Errorf("last chunk = %+v (End %+v), want End = %+v without text", last, last.End, want)
	}
}

func TestStream_UsesStreamer(t *testing.T) {
	boom := errors.New("connection reset")
	p := streamingProvider{
		fakeProvider: fakeProvider{text: "Complete must not be called"},
		chunks:       []Chunk{{Text: "to"}, {Text: "ken"}, {Err: boom}},
	}
	ch, err := Stream(context.Background(), p, Request{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := collect(ch)
	if want := []string{"to", "ken"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
}

func TestStream_CompleteError(t *testing.T) {
	boom := errors.New("boom")
	ch, err := Stream(context.Background(), fakeProvider{err: boom}, Request{})
	if !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
	if ch != nil {
		t.Error("channel must be nil on error")
	}
}

func TestStream_CancelStopsSender(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ch, err := Stream(ctx, fakeProvider{text: strings.Repeat("word ", 1000)}, Request{})
	if err != nil {
		t.Fatal(err)
	}

	<-ch // read one word, then lose interest
	cancel()

	// The sender must notice ctx.Done() and close the channel instead of
	// blocking forever on the next send (a goroutine leak). At most one
	// more word may already be in flight.
	deadline := time.After(time.Second)
	for received := 0; ; received++ {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
			if received > 1 {
				t.Fatalf("still receiving words after cancel (%d)", received)
			}
		case <-deadline:
			t.Fatal("channel not closed after cancel: sender goroutine leaked")
		}
	}
}
