package ratelimit

import (
	"context"
	"fmt"
	"sync"

	"github.com/elsant/llm-gateway/internal/gateway"
)

// Limiter rate-limits each client separately: every client key gets its
// own Bucket with the same Rate and Burst, created on first use.
//
// The zero value is not usable; set Rate and Burst. A Limiter is safe for
// concurrent use and must not be copied after first use.
//
// Buckets are never evicted, so memory grows with the number of distinct
// keys. Fine while keys are API keys (week 4: a bounded set); a public
// endpoint keyed by IP would need eviction of idle buckets.
type Limiter struct {
	Rate  float64 // tokens per second, per client
	Burst int     // bucket capacity, per client

	mu      sync.Mutex // guards buckets
	buckets map[string]*Bucket
}

// bucket returns client's bucket, creating it on first use. The map lock
// is held only for the lookup: the bucket has its own lock, so clients
// don't wait on each other while one of them is limited.
func (l *Limiter) bucket(client string) *Bucket {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = make(map[string]*Bucket)
	}
	b, ok := l.buckets[client]
	if !ok {
		b = NewBucket(l.Rate, l.Burst)
		l.buckets[client] = b
	}
	return b
}

// Allow takes a token from client's bucket if one is available now.
func (l *Limiter) Allow(client string) bool { return l.bucket(client).Allow() }

// Wait blocks until client's bucket has a token or ctx is done.
func (l *Limiter) Wait(ctx context.Context, client string) error {
	return l.bucket(client).Wait(ctx)
}

// clientKey is the context key for the client ID. An unexported type means
// no other package can collide with it, even with the same underlying value.
type clientKey struct{}

// WithClient returns a copy of ctx that carries the client ID. The HTTP
// server (week 4) will set it from the API key; anything below reads it
// with ClientFrom without every function signature growing a parameter.
func WithClient(ctx context.Context, client string) context.Context {
	return context.WithValue(ctx, clientKey{}, client)
}

// ClientFrom returns the client ID stored by WithClient, or "" if none.
func ClientFrom(ctx context.Context) string {
	client, _ := ctx.Value(clientKey{}).(string)
	return client
}

// Provider must satisfy gateway.Provider.
var _ gateway.Provider = (*Provider)(nil)

// Provider rejects requests from clients over their rate and passes the
// rest to Next. The client is read from ctx (WithClient); requests without
// one share the "" bucket.
//
// It rejects instead of waiting: a gateway should answer "429, retry later"
// quickly rather than hold the connection open. Callers that prefer to wait
// (a batch job) use Limiter.Wait directly.
type Provider struct {
	Next    gateway.Provider
	Limiter *Limiter
}

// Complete forwards req to Next if the client has a token left. Otherwise
// it returns an error matching gateway.ErrRateLimited, without calling Next.
func (p *Provider) Complete(ctx context.Context, req gateway.Request) (gateway.Response, error) {
	client := ClientFrom(ctx)
	if !p.Limiter.Allow(client) {
		return gateway.Response{}, fmt.Errorf("ratelimit: client %q: %w", client, gateway.ErrRateLimited)
	}
	return p.Next.Complete(ctx, req)
}
