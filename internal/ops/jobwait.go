// Package ops is the service layer of 003 (research R-ARCH1): the actions REST, MCP and the
// CLI share, with their limits enforced once.
package ops

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// ErrTooManyWaits is returned when a credential, or the server, already holds the maximum
// number of concurrent waits (Q5: 4 per credential, 32 in total); answered 429.
var ErrTooManyWaits = errors.New("too many concurrent waits")

// WaitOptions bound the waiter (JOB_WAIT_MAX_HOLD, JOB_WAIT_PER_CREDENTIAL, JOB_WAIT_GLOBAL).
type WaitOptions struct {
	MaxHold       time.Duration // per request (Q16: 25 s default, 40 s max)
	PerCredential int
	Global        int
}

// Defaults of WaitOptions (Q5, Q16).
const (
	DefaultWaitMaxHold       = 25 * time.Second
	MaxWaitMaxHold           = 40 * time.Second
	DefaultWaitPerCredential = 4
	DefaultWaitGlobal        = 32
)

// JobSource reads one job with its terminal columns.
type JobSource interface {
	GetJobDetail(id string) (*store.JobDetail, error)
}

// JobWaiter answers "wait until job X ends" without polling the database (R-A3): it is a
// store.JobObserver; a terminal transition closes the channels of that job's waiters, which
// then read the (complete) row once.
type JobWaiter struct {
	src  JobSource
	opts WaitOptions

	mu      sync.Mutex
	waiters map[string]map[chan struct{}]struct{}
	perCred map[string]int
	total   int
}

// NewJobWaiter builds the waiter; zero options take the defaults, MaxHold is capped at 40 s.
func NewJobWaiter(src JobSource, opts WaitOptions) *JobWaiter {
	if opts.MaxHold <= 0 {
		opts.MaxHold = DefaultWaitMaxHold
	}
	if opts.MaxHold > MaxWaitMaxHold {
		opts.MaxHold = MaxWaitMaxHold
	}
	if opts.PerCredential <= 0 {
		opts.PerCredential = DefaultWaitPerCredential
	}
	if opts.Global <= 0 {
		opts.Global = DefaultWaitGlobal
	}
	return &JobWaiter{src: src, opts: opts, waiters: map[string]map[chan struct{}]struct{}{}, perCred: map[string]int{}}
}

// MaxHold is the longest one Wait holds the request.
func (w *JobWaiter) MaxHold() time.Duration { return w.opts.MaxHold }

// OnJobTransition implements store.JobObserver: it only closes channels (never blocks the
// writer's goroutine).
func (w *JobWaiter) OnJobTransition(t store.JobTransition) {
	switch t.Kind {
	case store.JobFinished, store.JobCanceled, store.JobRecovered:
	default:
		return
	}
	w.mu.Lock()
	set := w.waiters[t.JobID]
	delete(w.waiters, t.JobID)
	w.mu.Unlock()
	for ch := range set {
		close(ch)
	}
}

// Wait returns the job when it ends, or its current state (timedOut=true) after
// min(timeout, MaxHold); the caller (CI recipe, CLI, MCP tool) asks again until its own
// deadline. ctx ending (client gone) releases everything at once.
func (w *JobWaiter) Wait(ctx context.Context, credential, jobID string, timeout time.Duration) (*store.JobDetail, bool, error) {
	if !w.acquire(credential) {
		return nil, false, ErrTooManyWaits
	}
	defer w.release(credential)

	// Register before reading, so a terminal transition between the read and the wait
	// cannot be missed.
	ch := make(chan struct{})
	w.register(jobID, ch)
	defer w.unregister(jobID, ch)

	d, err := w.src.GetJobDetail(jobID)
	if err != nil {
		return nil, false, err
	}
	if store.IsTerminalStatus(d.Status) {
		return d, false, nil
	}
	hold := timeout
	if hold <= 0 || hold > w.opts.MaxHold {
		hold = w.opts.MaxHold
	}
	timer := time.NewTimer(hold)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
	d, err = w.src.GetJobDetail(jobID)
	if err != nil {
		return nil, false, err
	}
	return d, !store.IsTerminalStatus(d.Status), nil
}

func (w *JobWaiter) acquire(credential string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.total >= w.opts.Global || w.perCred[credential] >= w.opts.PerCredential {
		return false
	}
	w.total++
	w.perCred[credential]++
	return true
}

func (w *JobWaiter) release(credential string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.total--
	if w.perCred[credential]--; w.perCred[credential] <= 0 {
		delete(w.perCred, credential)
	}
}

func (w *JobWaiter) register(jobID string, ch chan struct{}) {
	w.mu.Lock()
	defer w.mu.Unlock()
	set := w.waiters[jobID]
	if set == nil {
		set = map[chan struct{}]struct{}{}
		w.waiters[jobID] = set
	}
	set[ch] = struct{}{}
}

func (w *JobWaiter) unregister(jobID string, ch chan struct{}) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if set := w.waiters[jobID]; set != nil {
		delete(set, ch)
		if len(set) == 0 {
			delete(w.waiters, jobID)
		}
	}
}

// Active is the number of waits in progress.
func (w *JobWaiter) Active() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.total
}

// Registered is the number of jobs with a registered waiter.
func (w *JobWaiter) Registered() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.waiters)
}
