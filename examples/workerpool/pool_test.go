package workerpool

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m) // Shutdown must not return while a worker still runs
}

func TestPool_RunsEveryJob(t *testing.T) {
	p := New(4, 8)
	var done atomic.Int32
	for range 100 {
		if err := p.Submit(context.Background(), func(context.Context) { done.Add(1) }); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := done.Load(); n != 100 {
		t.Errorf("ran %d jobs, want 100: graceful shutdown must drain the queue", n)
	}
}

func TestPool_WorkersRunInParallel(t *testing.T) {
	const workers = 4
	p := New(workers, 0)
	start := time.Now()
	for range workers * 3 {
		_ = p.Submit(context.Background(), func(context.Context) { time.Sleep(20 * time.Millisecond) })
	}
	_ = p.Shutdown(context.Background())
	// 12 jobs × 20ms on 4 workers ≈ 60ms; one worker would need 240ms.
	if took := time.Since(start); took > 180*time.Millisecond {
		t.Errorf("took %s, want about 60ms with %d workers", took, workers)
	}
}

func TestPool_SubmitAfterShutdown(t *testing.T) {
	p := New(1, 1)
	_ = p.Shutdown(context.Background())
	if err := p.Submit(context.Background(), func(context.Context) {}); !errors.Is(err, ErrClosed) {
		t.Errorf("err = %v, want ErrClosed", err)
	}
	if err := p.Shutdown(context.Background()); err != nil {
		t.Errorf("second Shutdown = %v, want nil", err)
	}
}

func TestPool_SubmitRespectsContext(t *testing.T) {
	p := New(1, 0)
	defer func() { _ = p.Shutdown(context.Background()) }()

	release := make(chan struct{})
	_ = p.Submit(context.Background(), func(context.Context) { <-release }) // occupies the only worker
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := p.Submit(ctx, func(context.Context) {}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want context.DeadlineExceeded (worker busy, queue size 0)", err)
	}
}

func TestPool_ForcedShutdownCancelsJobs(t *testing.T) {
	p := New(2, 0)
	var canceled atomic.Int32
	var started sync.WaitGroup
	for range 2 {
		started.Add(1)
		_ = p.Submit(context.Background(), func(ctx context.Context) {
			started.Done()
			select {
			case <-ctx.Done():
				canceled.Add(1)
			case <-time.After(time.Hour): // a job that would never finish on its own
			}
		})
	}
	started.Wait()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := p.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown = %v, want context.DeadlineExceeded", err)
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Errorf("Shutdown took %s, want it to return soon after its deadline", took)
	}
	if n := canceled.Load(); n != 2 {
		t.Errorf("%d jobs saw ctx canceled, want 2", n)
	}
}

func TestPool_ConcurrentSubmitAndShutdown(t *testing.T) {
	// Many submitters racing with Shutdown: no panic (send on closed
	// channel), no data race, and every accepted job runs.
	for range 20 {
		p := New(4, 4)
		var accepted, ran atomic.Int32
		var wg sync.WaitGroup
		for range 16 {
			wg.Go(func() {
				for range 50 {
					err := p.Submit(context.Background(), func(context.Context) { ran.Add(1) })
					if err == nil {
						accepted.Add(1)
					} else if !errors.Is(err, ErrClosed) {
						t.Errorf("Submit = %v", err)
						return
					}
				}
			})
		}
		time.Sleep(time.Millisecond)
		if err := p.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		if accepted.Load() != ran.Load() {
			t.Fatalf("accepted %d jobs but ran %d", accepted.Load(), ran.Load())
		}
	}
}
