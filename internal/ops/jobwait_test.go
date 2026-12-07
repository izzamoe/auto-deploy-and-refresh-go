package ops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/store"
	_ "modernc.org/sqlite"
)

// 003 A (FR-026, NFR-005, NFR-013, research R-A3, R-A4, NC-37): a waiter is woken by the
// queue's job observer (no DB polling), returns < 1 s after the job's terminal row is
// written, holds at most MaxHold per request (non-terminal answer, the client asks again),
// limits concurrent waits per credential and globally, and frees everything when the
// client goes away.

func newWaitQueue(t *testing.T) *store.DeployQueue {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "wait.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	q, err := store.NewDeployQueue(db, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Migrate(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewAppStore(db); err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewAdminUserStore(db); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	return q
}

func runningJob(t *testing.T, q *store.DeployQueue, tag string) string {
	t.Helper()
	id, err := q.EnqueueWithID("app-1", tag)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.DequeueNext("app-1"); err != nil {
		t.Fatal(err)
	}
	return id
}

func newTestWaiter(t *testing.T, q *store.DeployQueue, opts WaitOptions) *JobWaiter {
	t.Helper()
	w := NewJobWaiter(q, opts)
	t.Cleanup(q.AddJobObserver(w))
	return w
}

func TestJobWait_ReturnsWithin1sAfterTerminal(t *testing.T) {
	q := newWaitQueue(t)
	w := newTestWaiter(t, q, WaitOptions{MaxHold: 10 * time.Second, PerCredential: 4, Global: 32})
	var worst time.Duration
	for i := 0; i < 100; i++ {
		id := runningJob(t, q, fmt.Sprintf("v1.0.%d", i))
		type result struct {
			d       *store.JobDetail
			timeout bool
			err     error
			at      time.Time
		}
		done := make(chan result, 1)
		go func() {
			d, to, err := w.Wait(context.Background(), "cred", id, 30*time.Second)
			done <- result{d, to, err, time.Now()}
		}()
		time.Sleep(2 * time.Millisecond)
		ended := time.Now()
		if _, err := q.MarkTerminal(store.TerminalUpdate{ID: id, Status: "failed", FailureCode: "download_failed", RolledBack: true}); err != nil {
			t.Fatal(err)
		}
		r := <-done
		if r.err != nil || r.timeout || r.d.Status != "failed" || !r.d.RolledBack || r.d.FailureCode != "download_failed" {
			t.Fatalf("iteration %d: %+v timeout=%v err=%v", i, r.d, r.timeout, r.err)
		}
		if lat := r.at.Sub(ended); lat > worst {
			worst = lat
		}
	}
	if worst >= time.Second {
		t.Fatalf("p100 latency after the terminal row = %v, want < 1 s", worst)
	}
	t.Logf("p100 wake latency over 100 jobs: %v", worst)
}

func TestJobWait_HoldCapReturnsNonTerminal(t *testing.T) {
	q := newWaitQueue(t)
	w := newTestWaiter(t, q, WaitOptions{MaxHold: 200 * time.Millisecond, PerCredential: 4, Global: 32})
	id := runningJob(t, q, "v1.0.0")
	start := time.Now()
	d, timedOut, err := w.Wait(context.Background(), "cred", id, 600*time.Second)
	held := time.Since(start)
	if err != nil || !timedOut || d.Status != "in_progress" {
		t.Fatalf("Wait = %+v %v %v, want the non-terminal state after the hold cap", d, timedOut, err)
	}
	if held < 150*time.Millisecond || held > 2*time.Second {
		t.Errorf("held %v, want about the 200 ms cap", held)
	}
}

func TestJobWait_AlreadyTerminalImmediate(t *testing.T) {
	q := newWaitQueue(t)
	w := newTestWaiter(t, q, WaitOptions{MaxHold: 10 * time.Second, PerCredential: 4, Global: 32})
	id := runningJob(t, q, "v1.0.0")
	if _, err := q.MarkTerminal(store.TerminalUpdate{ID: id, Status: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	d, timedOut, err := w.Wait(context.Background(), "cred", id, 30*time.Second)
	if err != nil || timedOut || d.Status != "succeeded" || time.Since(start) > 200*time.Millisecond {
		t.Fatalf("Wait on an ended job = %+v %v %v after %v", d, timedOut, err, time.Since(start))
	}
	if _, _, err := w.Wait(context.Background(), "cred", "no-such-job", time.Second); !errors.Is(err, store.ErrJobNotFound) {
		t.Errorf("unknown job: %v, want ErrJobNotFound", err)
	}
}

func TestJobWait_ConcurrencyLimits(t *testing.T) {
	q := newWaitQueue(t)
	w := newTestWaiter(t, q, WaitOptions{MaxHold: 10 * time.Second, PerCredential: 4, Global: 32})
	id := runningJob(t, q, "v1.0.0")
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	hold := func(cred string) {
		wg.Add(1)
		go func() { defer wg.Done(); _, _, _ = w.Wait(ctx, cred, id, 30*time.Second) }()
	}
	for i := 0; i < 4; i++ {
		hold("cred-a")
	}
	waitFor(t, func() bool { return w.Active() == 4 })
	if _, _, err := w.Wait(context.Background(), "cred-a", id, time.Second); !errors.Is(err, ErrTooManyWaits) {
		t.Errorf("5th wait of one credential: %v, want ErrTooManyWaits", err)
	}
	for i := 0; i < 28; i++ {
		hold(fmt.Sprintf("cred-%d", i))
	}
	waitFor(t, func() bool { return w.Active() == 32 })
	if _, _, err := w.Wait(context.Background(), "cred-new", id, time.Second); !errors.Is(err, ErrTooManyWaits) {
		t.Errorf("33rd wait: %v, want ErrTooManyWaits", err)
	}
	cancel()
	wg.Wait()
	if n := w.Active(); n != 0 {
		t.Errorf("active waits after the clients left = %d, want 0", n)
	}
}

func TestJobWait_ClientGoneReleases(t *testing.T) {
	q := newWaitQueue(t)
	w := newTestWaiter(t, q, WaitOptions{MaxHold: 10 * time.Second, PerCredential: 4, Global: 32})
	id := runningJob(t, q, "v1.0.0")
	before := runtime.NumGoroutine()
	for i := 0; i < 20; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { _, _, _ = w.Wait(ctx, "cred", id, 30*time.Second); close(done) }()
		time.Sleep(time.Millisecond)
		cancel()
		<-done
	}
	waitFor(t, func() bool { return runtime.NumGoroutine() <= before+2 })
	if n := w.Active(); n != 0 || w.Registered() != 0 {
		t.Errorf("after gone clients: %d active, %d registered, want 0 and 0", n, w.Registered())
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached within 3 s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
