// Package logctx carries log attributes in a context.Context, so that every
// log line written with a request's context names the request, however deep
// in the call stack it is written.
//
// Middleware adds attributes once (With(ctx, "request_id", id)); any code
// that logs with logger.InfoContext(ctx, ...) through a Handler gets them,
// without passing a request ID down to the provider or the store. This is
// the Go version of Rails' tagged logging, with the context instead of a
// thread-local.
package logctx

import (
	"context"
	"log/slog"
	"slices"
)

type key struct{}

// With returns a copy of ctx whose log lines carry args (key-value pairs or
// slog.Attr, as in slog.Logger.Info) in addition to ctx's own.
func With(ctx context.Context, args ...any) context.Context {
	if len(args) == 0 {
		return ctx
	}
	r := slog.Record{}
	r.Add(args...)
	attrs := slices.Clone(attrsFrom(ctx)) // never append to the parent's slice
	r.Attrs(func(a slog.Attr) bool {
		attrs = append(attrs, a)
		return true
	})
	return context.WithValue(ctx, key{}, attrs)
}

func attrsFrom(ctx context.Context) []slog.Attr {
	if ctx == nil {
		return nil
	}
	attrs, _ := ctx.Value(key{}).([]slog.Attr)
	return attrs
}

// Handler adds the context's attributes to every record before passing it
// to the wrapped handler.
type Handler struct {
	inner slog.Handler
}

// NewHandler wraps h. Wrapping a Handler again returns it unchanged, so it
// is safe to call on a logger that may already be wrapped.
func NewHandler(h slog.Handler) *Handler {
	if lh, ok := h.(*Handler); ok {
		return lh
	}
	return &Handler{inner: h}
}

// Enabled reports whether the wrapped handler handles records at level.
func (h *Handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

// Handle adds ctx's attributes to r and passes it on.
func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	if attrs := attrsFrom(ctx); len(attrs) > 0 {
		r = r.Clone() // r may be shared with other handlers
		r.AddAttrs(attrs...)
	}
	return h.inner.Handle(ctx, r)
}

// WithAttrs returns a Handler whose wrapped handler has attrs.
func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &Handler{inner: h.inner.WithAttrs(attrs)}
}

// WithGroup returns a Handler whose wrapped handler opens group. Context
// attributes then land inside the group too, which is what slog does with
// any attribute added after WithGroup.
func (h *Handler) WithGroup(name string) slog.Handler {
	return &Handler{inner: h.inner.WithGroup(name)}
}
