package logctx

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"testing/slogtest"
)

func TestHandler_AddsContextAttrs(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(NewHandler(slog.NewJSONHandler(&buf, nil)))

	ctx := With(context.Background(), "request_id", "r1")
	ctx = With(ctx, slog.Int64("client_id", 42))
	logger.With("component", "test").InfoContext(ctx, "hello", "n", 1)

	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]any{"request_id": "r1", "client_id": 42.0, "component": "test", "n": 1.0} {
		if got[k] != want {
			t.Errorf("%s = %v, want %v (line %s)", k, got[k], want, buf.String())
		}
	}
}

func TestWith_DoesNotLeakBetweenSiblings(t *testing.T) {
	parent := With(context.Background(), "a", 1)
	left := With(parent, "b", 2)
	right := With(parent, "c", 3)
	if n := len(attrsFrom(left)); n != 2 {
		t.Errorf("left has %d attrs", n)
	}
	if got := attrsFrom(right); len(got) != 2 || got[1].Key != "c" {
		t.Errorf("right = %v: a sibling's append leaked in", got)
	}
	if n := len(attrsFrom(parent)); n != 1 {
		t.Errorf("parent changed: %d attrs", n)
	}
}

func TestNewHandler_NoDoubleWrap(t *testing.T) {
	h := NewHandler(slog.DiscardHandler)
	if NewHandler(h) != h {
		t.Error("wrapping twice would add every attribute twice")
	}
}

func TestNoContextAttrs(t *testing.T) {
	var buf bytes.Buffer
	slog.New(NewHandler(slog.NewTextHandler(&buf, nil))).Info("plain")
	if buf.Len() == 0 {
		t.Error("nothing logged")
	}
}

// slogtest checks the handler against slog's contract (groups, empty
// attributes, WithAttrs...).
func TestHandler_SlogContract(t *testing.T) {
	var buf bytes.Buffer
	slogtest.Run(t, func(*testing.T) slog.Handler {
		buf.Reset()
		return NewHandler(slog.NewJSONHandler(&buf, nil))
	}, func(*testing.T) map[string]any {
		var m map[string]any
		if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		return m
	})
}
