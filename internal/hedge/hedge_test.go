package hedge

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/elsant/llm-gateway/internal/gateway"
)

// TestMain fails the package if an attempt goroutine outlives its test:
// losers must be canceled and must not block on the results channel.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// fake answers as name after delay, or fails with err. It records how
// often it was called and whether its ctx was canceled while it waited.
type fake struct {
	name  string
	delay time.Duration
	err   error

	calls    atomic.Int32
	canceled atomic.Bool
}

func (f *fake) Complete(ctx context.Context, _ gateway.Request) (gateway.Response, error) {
	f.calls.Add(1)
	select {
	case <-time.After(f.delay):
	case <-ctx.Done():
		f.canceled.Store(true)
		return gateway.Response{}, ctx.Err()
	}
	if f.err != nil {
		return gateway.Response{}, f.err
	}
	return gateway.Response{Text: f.name, Model: f.name}, nil
}

func complete(t *testing.T, h *Provider) (gateway.Response, time.Duration, error) {
	t.Helper()
	start := time.Now()
	resp, err := h.Complete(context.Background(), gateway.Request{})
	return resp, time.Since(start), err
}

func TestComplete_PrimaryFastBackupNeverStarts(t *testing.T) {
	primary := &fake{name: "primary", delay: 5 * time.Millisecond}
	backup := &fake{name: "backup"}

	resp, _, err := complete(t, &Provider{Providers: []gateway.Provider{primary, backup}, Delay: 200 * time.Millisecond})
	if err != nil || resp.Model != "primary" {
		t.Fatalf("got %+v, %v; want primary", resp, err)
	}
	if n := backup.calls.Load(); n != 0 {
		t.Errorf("backup called %d times, want 0: primary answered before Delay", n)
	}
}

func TestComplete_SlowPrimaryLosesToBackup(t *testing.T) {
	primary := &fake{name: "primary", delay: time.Second}
	backup := &fake{name: "backup", delay: 5 * time.Millisecond}

	resp, took, err := complete(t, &Provider{Providers: []gateway.Provider{primary, backup}, Delay: 20 * time.Millisecond})
	if err != nil || resp.Model != "backup" {
		t.Fatalf("got %+v, %v; want backup", resp, err)
	}
	if took < 20*time.Millisecond || took > 500*time.Millisecond {
		t.Errorf("took %s, want about Delay + backup latency (25ms)", took)
	}
	waitFor(t, primary.canceled.Load, "the slow primary to be canceled")
}

func TestComplete_FailureStartsNextWithoutWaiting(t *testing.T) {
	primary := &fake{name: "primary", err: errors.New("503")}
	backup := &fake{name: "backup"}

	resp, took, err := complete(t, &Provider{Providers: []gateway.Provider{primary, backup}, Delay: time.Hour})
	if err != nil || resp.Model != "backup" {
		t.Fatalf("got %+v, %v; want backup", resp, err)
	}
	if took > 500*time.Millisecond {
		t.Errorf("took %s: the backup waited for Delay after the primary failed", took)
	}
}

func TestComplete_ZeroDelayRacesAll(t *testing.T) {
	ps := []*fake{
		{name: "a", delay: 300 * time.Millisecond},
		{name: "b", delay: 300 * time.Millisecond},
		{name: "c", delay: 5 * time.Millisecond},
	}
	resp, _, err := complete(t, &Provider{Providers: []gateway.Provider{ps[0], ps[1], ps[2]}})
	if err != nil || resp.Model != "c" {
		t.Fatalf("got %+v, %v; want c", resp, err)
	}
	for _, p := range ps {
		if p.calls.Load() != 1 {
			t.Errorf("%s called %d times, want 1", p.name, p.calls.Load())
		}
	}
	waitFor(t, func() bool { return ps[0].canceled.Load() && ps[1].canceled.Load() }, "losers to be canceled")
}

func TestComplete_AllFail(t *testing.T) {
	errA, errB := errors.New("a down"), &gateway.APIError{Status: 429}
	h := &Provider{
		Providers: []gateway.Provider{&fake{err: errA}, &fake{err: errB, delay: time.Millisecond}},
		Delay:     time.Hour,
	}
	_, _, err := complete(t, h)
	if !errors.Is(err, errA) || !errors.Is(err, gateway.ErrRateLimited) {
		t.Errorf("err = %v, want both causes reachable through errors.Is", err)
	}
	var apiErr *gateway.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 429 {
		t.Errorf("errors.As = %v, want the 429 APIError", apiErr)
	}
}

func TestComplete_ParentCancel(t *testing.T) {
	slow := &fake{name: "slow", delay: time.Hour}
	h := &Provider{Providers: []gateway.Provider{slow, slow}, Delay: 10 * time.Millisecond}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := h.Complete(ctx, gateway.Request{})

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want context.DeadlineExceeded", err)
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Errorf("took %s, want to return right after the deadline", took)
	}
	if n := slow.calls.Load(); n != 2 {
		t.Errorf("calls = %d, want 2 (backup started after Delay)", n)
	}
}

func TestComplete_NoProviders(t *testing.T) {
	if _, err := (&Provider{}).Complete(context.Background(), gateway.Request{}); !errors.Is(err, ErrNoProviders) {
		t.Errorf("err = %v, want ErrNoProviders", err)
	}
}

// waitFor polls cond for up to a second: cancellation reaches the losers
// asynchronously, after Complete has already returned.
func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}
