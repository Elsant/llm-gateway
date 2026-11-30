package ratelimit

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/elsant/llm-gateway/internal/gateway"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// fakeClock is a manually advanced clock for Allow tests.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func allowN(b *Bucket, n int) int {
	ok := 0
	for range n {
		if b.Allow() {
			ok++
		}
	}
	return ok
}

func TestBucket_Allow(t *testing.T) {
	clock := &fakeClock{t: time.Unix(0, 0)}
	b := newBucket(2, 3, clock.Now) // 2 tokens/s, burst 3

	if got := allowN(b, 5); got != 3 {
		t.Fatalf("full bucket allowed %d of 5, want burst 3", got)
	}

	clock.Advance(250 * time.Millisecond) // +0.5 token
	if b.Allow() {
		t.Error("allowed with half a token")
	}
	clock.Advance(250 * time.Millisecond) // +0.5 → 1 token
	if !b.Allow() {
		t.Error("denied after a full token was refilled")
	}

	clock.Advance(time.Hour) // refill is capped at burst
	if got := allowN(b, 10); got != 3 {
		t.Errorf("after a long idle allowed %d, want burst 3", got)
	}
}

func TestBucket_AllowConcurrent(t *testing.T) {
	clock := &fakeClock{t: time.Unix(0, 0)} // frozen: no refill during the test
	b := newBucket(1, 50, clock.Now)

	var allowed atomic.Int32
	var wg sync.WaitGroup
	for range 200 {
		wg.Go(func() {
			if b.Allow() {
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	if got := allowed.Load(); got != 50 {
		t.Errorf("allowed %d of 200 concurrent calls, want exactly 50", got)
	}
}

func TestNewBucket_InvalidPanics(t *testing.T) {
	for _, tt := range []struct {
		rate  float64
		burst int
	}{{0, 1}, {-1, 1}, {1, 0}} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("NewBucket(%v, %d) did not panic", tt.rate, tt.burst)
				}
			}()
			NewBucket(tt.rate, tt.burst)
		}()
	}
}

func TestBucket_WaitPacesCallers(t *testing.T) {
	b := NewBucket(100, 1) // one token every 10ms
	start := time.Now()
	for range 6 {
		if err := b.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	// The first is immediate, the next five wait ~10ms each.
	if took := time.Since(start); took < 45*time.Millisecond || took > 300*time.Millisecond {
		t.Errorf("6 waits at 100/s took %s, want about 50ms", took)
	}
}

func TestBucket_WaitWouldExceedDeadline(t *testing.T) {
	b := NewBucket(1, 1) // next token in 1s
	b.Allow()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := b.Wait(ctx); !errors.Is(err, ErrWouldExceedDeadline) {
		t.Fatalf("err = %v, want ErrWouldExceedDeadline", err)
	}
	if took := time.Since(start); took > 20*time.Millisecond {
		t.Errorf("took %s, want an immediate refusal", took)
	}
	if b.tokens < -0.01 {
		t.Errorf("tokens = %v: the refused reservation was not returned", b.tokens)
	}
}

func TestBucket_WaitCancelReturnsReservation(t *testing.T) {
	clock := &fakeClock{t: time.Unix(0, 0)} // frozen: the waiter can only be released by cancel
	b := newBucket(1, 1, clock.Now)
	b.Allow()

	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- b.Wait(ctx) }()

	// Wait until the waiter has reserved its token (tokens went to -1).
	deadline := time.Now().Add(time.Second)
	for {
		b.mu.Lock()
		reserved := b.tokens < -0.5
		b.mu.Unlock()
		if reserved {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiter never reserved a token")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()

	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if b.tokens != 0 {
		t.Errorf("tokens = %v, want 0: the canceled reservation must be given back", b.tokens)
	}
}

func TestLimiter_ClientsAreIndependent(t *testing.T) {
	l := &Limiter{Rate: 0.001, Burst: 2} // effectively no refill during the test
	if got := allowN(l.bucket("a"), 3); got != 2 {
		t.Errorf("client a allowed %d, want 2", got)
	}
	if got := allowN(l.bucket("b"), 3); got != 2 {
		t.Errorf("client b allowed %d, want its own burst of 2", got)
	}
}

type countingProvider struct{ calls atomic.Int32 }

func (c *countingProvider) Complete(context.Context, gateway.Request) (gateway.Response, error) {
	c.calls.Add(1)
	return gateway.Response{Text: "ok"}, nil
}

func TestProvider(t *testing.T) {
	next := &countingProvider{}
	p := &Provider{Next: next, Limiter: &Limiter{Rate: 0.001, Burst: 1}}
	alice := WithClient(context.Background(), "alice")
	bob := WithClient(context.Background(), "bob")

	if _, err := p.Complete(alice, gateway.Request{}); err != nil {
		t.Fatalf("first request: %v", err)
	}
	_, err := p.Complete(alice, gateway.Request{})
	if !errors.Is(err, gateway.ErrRateLimited) {
		t.Errorf("second request err = %v, want ErrRateLimited", err)
	}
	if _, err := p.Complete(bob, gateway.Request{}); err != nil {
		t.Errorf("bob limited by alice: %v", err)
	}
	if n := next.calls.Load(); n != 2 {
		t.Errorf("Next called %d times, want 2 (the rejected request must not reach it)", n)
	}
}

func TestClientFrom(t *testing.T) {
	if got := ClientFrom(context.Background()); got != "" {
		t.Errorf("ClientFrom(empty ctx) = %q, want empty", got)
	}
	ctx := WithClient(context.Background(), "k1")
	ctx = context.WithValue(ctx, struct{}{}, "other value") //nolint:staticcheck // SA1029: proves a foreign key doesn't shadow ours
	if got := ClientFrom(ctx); got != "k1" {
		t.Errorf("ClientFrom = %q, want k1", got)
	}
}
