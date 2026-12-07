package coordinator

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 NC-20 (FR-062): a job left pending for an app that is (or becomes) disabled used to
// stay pending forever: the scheduler skips disabled apps. It now ends canceled with
// failure_code app_disabled, and whoever waits on it is told.

type transitionLog struct {
	mu sync.Mutex
	ts []store.JobTransition
}

func (l *transitionLog) OnJobTransition(t store.JobTransition) {
	l.mu.Lock()
	l.ts = append(l.ts, t)
	l.mu.Unlock()
}

func (l *transitionLog) ended(jobID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, t := range l.ts {
		if t.JobID == jobID && (t.Kind == store.JobFinished || t.Kind == store.JobCanceled) && t.Status == "canceled" {
			return true
		}
	}
	return false
}

func TestDisabledApp_PendingJobsEndAppDisabled(t *testing.T) {
	db := newTestDB(t)
	apps, err := store.NewAppStore(db)
	if err != nil {
		t.Fatal(err)
	}
	q, err := store.NewDeployQueue(db, 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Migrate(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewAdminUserStore(db); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	off, err := apps.Create("off", "secret-off", "/bin/off", "off.service", "org/off", "off")
	if err != nil {
		t.Fatal(err)
	}
	on, err := apps.Create("on", "secret-on", "/bin/on", "on.service", "org/on", "on")
	if err != nil {
		t.Fatal(err)
	}
	stuck, err := q.EnqueueWithID(off.ID, "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if err := apps.SetEnabled(off.ID, false); err != nil { // disabled after the job was queued
		t.Fatal(err)
	}
	live, err := q.EnqueueWithID(on.ID, "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	log := &transitionLog{}
	t.Cleanup(q.AddJobObserver(log))

	var mu sync.Mutex
	ran := map[string]bool{}
	c := NewCoordinator(apps, q, func(app *store.App, jobID, tag string) (store.DownloadSummary, error) {
		mu.Lock()
		ran[jobID] = true
		mu.Unlock()
		return store.DownloadSummary{}, nil
	}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c.Start(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for {
		d, _ := q.GetJobDetail(stuck)
		l, _ := q.GetJobDetail(live)
		if d != nil && store.IsTerminalStatus(d.Status) && l != nil && store.IsTerminalStatus(l.Status) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the pending job of the disabled app is still %q (NC-20)", d.Status)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	c.Wait()

	d, _ := q.GetJobDetail(stuck)
	if d.Status != "canceled" || d.FailureCode != "app_disabled" || d.PhaseAtEnd != "queued" || d.FinishedAt == nil {
		t.Errorf("job of the disabled app = %q %q %q finished=%v, want canceled app_disabled queued with finished_at", d.Status, d.FailureCode, d.PhaseAtEnd, d.FinishedAt)
	}
	mu.Lock()
	defer mu.Unlock()
	if ran[stuck] {
		t.Error("the job of the disabled app was deployed")
	}
	if !ran[live] {
		t.Error("the job of the enabled app did not run")
	}
	if !log.ended(stuck) {
		t.Error("the observers (job waiters, event hub) were not told that the job ended")
	}
}
