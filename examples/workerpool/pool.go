// Package workerpool is the day 21 exercise for the week 3 checkpoint: a
// fixed pool of workers with graceful shutdown. A reference solution; the
// checkpoint itself is writing one from scratch in 15 minutes.
// Not part of the gateway. Run: go test -v -race ./examples/workerpool
//
// Shutdown has the same contract as http.Server.Shutdown: stop accepting
// work, let queued and running jobs finish, and if ctx runs out first,
// cancel the jobs still running and wait for them to return.
package workerpool

import (
	"context"
	"errors"
	"sync"
)

// ErrClosed is returned by Submit after Shutdown has started.
var ErrClosed = errors.New("workerpool: closed")

// Job is a unit of work. ctx is canceled when a forced shutdown begins;
// a long job should watch it and return early.
type Job func(ctx context.Context)

// Pool runs submitted jobs on a fixed number of worker goroutines.
type Pool struct {
	jobs chan Job
	wg   sync.WaitGroup // one per worker

	// Base context of every job. Storing a ctx in a struct is normally a
	// smell (it belongs to one call); here it is the lifetime of the pool
	// itself, and cancel is how a forced shutdown reaches running jobs.
	ctx    context.Context
	cancel context.CancelFunc

	// mu makes "check closed, then send" atomic with respect to close(jobs).
	// Without it a Submit racing with Shutdown could send on a closed
	// channel, which panics.
	mu     sync.RWMutex
	closed bool
}

// New starts workers goroutines reading from a queue of size queue.
func New(workers, queue int) *Pool {
	ctx, cancel := context.WithCancel(context.Background())
	p := &Pool{jobs: make(chan Job, queue), ctx: ctx, cancel: cancel}
	for range max(workers, 1) {
		p.wg.Go(p.work)
	}
	return p
}

// work runs jobs until the queue is closed and drained.
func (p *Pool) work() {
	for job := range p.jobs { // ends after close(jobs) once the buffer is empty
		job(p.ctx)
	}
}

// Submit queues job. It blocks while the queue is full, and returns
// ctx.Err() if ctx is done first, or ErrClosed after Shutdown has started.
func (p *Pool) Submit(ctx context.Context, job Job) error {
	// A read lock: many Submits may run together, only Shutdown excludes
	// them. Holding it while blocked on a full queue is fine: workers don't
	// need the lock to drain the queue, so Shutdown waits at most until
	// there is room for the pending sends.
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed {
		return ErrClosed
	}
	select {
	case p.jobs <- job:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-p.ctx.Done(): // forced shutdown already in progress
		return ErrClosed
	}
}

// Shutdown stops accepting jobs and waits for queued and running jobs to
// finish. If ctx is done first, it cancels the running jobs' context, waits
// for the workers to return, and returns ctx.Err(); jobs still queued at
// that point are run with a canceled ctx so they can bail out quickly.
// Calling Shutdown more than once is safe.
func (p *Pool) Shutdown(ctx context.Context) error {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.jobs)
	}
	p.mu.Unlock()

	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		p.cancel() // release the context's resources
		return nil
	case <-ctx.Done():
		p.cancel()
		<-done // jobs see ctx canceled; wait so no worker outlives Shutdown
		return ctx.Err()
	}
}
