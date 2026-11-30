// Package ratelimit limits request rates per client with token buckets.
//
// A Bucket holds up to Burst tokens and refills at Rate tokens per second;
// each request takes one. A Limiter keeps one Bucket per client key, and
// Provider puts a Limiter in front of any gateway.Provider.
//
// Written from scratch on purpose (week 3 practice); golang.org/x/time/rate
// is the production-grade version of the same idea. See docs/notes.md, day 21.
package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrWouldExceedDeadline is returned by Wait when the token would only be
// available after ctx's deadline, so waiting is pointless.
var ErrWouldExceedDeadline = errors.New("rate limit: wait would exceed context deadline")

// Bucket is a token bucket. It is safe for concurrent use.
//
// Tokens are not refilled by a background goroutine: the bucket remembers
// when it was last updated and adds rate*elapsed tokens on each call. No
// goroutine means nothing to stop and nothing to leak.
type Bucket struct {
	rate  float64 // tokens per second
	burst float64 // capacity
	now   func() time.Time

	mu     sync.Mutex // guards tokens and last
	tokens float64    // may go negative: tokens reserved by waiting callers
	last   time.Time
}

// NewBucket returns a full bucket that refills at rate tokens per second
// and holds at most burst tokens. It panics if rate <= 0 or burst < 1:
// those are programming errors, not runtime conditions.
func NewBucket(rate float64, burst int) *Bucket {
	return newBucket(rate, burst, time.Now)
}

func newBucket(rate float64, burst int, now func() time.Time) *Bucket {
	if rate <= 0 || burst < 1 {
		panic(fmt.Sprintf("ratelimit: invalid bucket rate=%v burst=%d", rate, burst))
	}
	return &Bucket{rate: rate, burst: float64(burst), now: now, tokens: float64(burst), last: now()}
}

// advance adds the tokens earned since the last call. b.mu must be held.
func (b *Bucket) advance(now time.Time) {
	if elapsed := now.Sub(b.last); elapsed > 0 {
		b.tokens = min(b.burst, b.tokens+elapsed.Seconds()*b.rate)
		b.last = now
	}
}

// Allow takes a token if one is available right now and reports whether it
// did. It never blocks: the caller decides what to do when it is false
// (reply 429, drop the request, ...).
func (b *Bucket) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.advance(b.now())
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// Wait blocks until a token is available or ctx is done. It reserves the
// token up front (tokens may go negative), so concurrent waiters are served
// in the order they arrived instead of racing for each refilled token. If
// ctx is done first, the reservation is returned to the bucket.
//
// If ctx has a deadline that comes before the token would, Wait returns
// ErrWouldExceedDeadline at once instead of sleeping and failing later.
func (b *Bucket) Wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	b.mu.Lock()
	now := b.now()
	b.advance(now)
	b.tokens--
	var wait time.Duration
	if b.tokens < 0 {
		wait = time.Duration(-b.tokens / b.rate * float64(time.Second))
	}
	if deadline, ok := ctx.Deadline(); ok && wait > 0 && now.Add(wait).After(deadline) {
		b.tokens++ // give the reservation back
		b.mu.Unlock()
		return ErrWouldExceedDeadline
	}
	b.mu.Unlock()

	if wait == 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		b.mu.Lock()
		b.advance(b.now())
		b.tokens = min(b.burst, b.tokens+1) // not used after all
		b.mu.Unlock()
		return ctx.Err()
	}
}
