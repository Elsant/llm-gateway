// Package hedge implements hedged requests: the same request goes to
// several providers, staggered, and the first successful response wins.
//
// The point is tail latency. If the primary hasn't answered within Delay
// (pick roughly its p95 latency), a backup is started; whichever answers
// first is used and the rest are canceled. A failed attempt starts the next
// backup at once instead of waiting for the timer.
package hedge

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/elsant/llm-gateway/internal/gateway"
)

// Provider must satisfy gateway.Provider, so a hedge can be used anywhere a
// single provider can, including inside another hedge.
var _ gateway.Provider = (*Provider)(nil)

// ErrNoProviders is returned by Complete when Providers is empty.
var ErrNoProviders = errors.New("hedge: no providers")

// Provider sends each request to Providers in order: the first one right
// away, each next one Delay after the previous start (or immediately after a
// failure), until one succeeds. Delay 0 starts all of them at once.
//
// Provider is safe for concurrent use if its providers are.
type Provider struct {
	Providers []gateway.Provider
	Delay     time.Duration
}

// result is the outcome of one attempt.
type result struct {
	resp gateway.Response
	err  error
}

// Complete returns the first successful response. When every provider
// fails it returns all their errors joined (errors.Is/As see each one). When
// ctx is done first it returns ctx.Err().
//
// Attempts still running when Complete returns are canceled through their
// ctx; they finish in the background and their results are dropped.
func (h *Provider) Complete(ctx context.Context, req gateway.Request) (gateway.Response, error) {
	n := len(h.Providers)
	if n == 0 {
		return gateway.Response{}, ErrNoProviders
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // stops the losers as soon as we have an answer

	// Buffered for every attempt: a loser finishing after Complete has
	// returned can still send its result and exit instead of blocking
	// forever on a channel nobody reads (a goroutine leak).
	results := make(chan result, n)
	started := 0
	start := func() {
		p := h.Providers[started]
		started++
		go func() {
			resp, err := p.Complete(ctx, req)
			results <- result{resp, err}
		}()
	}

	// The timer only matters while there is a backup left to start; a nil
	// channel in a select never fires, which switches that case off.
	var timer *time.Timer
	var tick <-chan time.Time
	next := func() {
		start()
		switch {
		case started == n:
			tick = nil
		case h.Delay <= 0:
			for started < n {
				start()
			}
			tick = nil
		case timer == nil:
			timer = time.NewTimer(h.Delay)
			tick = timer.C
		default:
			timer.Reset(h.Delay) // Go 1.23+: Reset drops a pending tick, no drain needed
			tick = timer.C
		}
	}
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	next()
	errs := make([]error, 0, n)
	for done := 0; done < started; {
		select {
		case r := <-results:
			done++
			if r.err == nil {
				return r.resp, nil
			}
			errs = append(errs, r.err)
			if started < n {
				next() // don't wait for the timer after a failure
			}
		case <-tick:
			next()
		case <-ctx.Done():
			return gateway.Response{}, ctx.Err()
		}
	}
	return gateway.Response{}, fmt.Errorf("hedge: all %d providers failed: %w", n, errors.Join(errs...))
}
