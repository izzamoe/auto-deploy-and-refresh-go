package cancel

import (
	"sync"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 A (FR-026, NC-17): a job the cancel service ends (pending -> canceled at once, or
// cancel_requested -> canceled at a checkpoint) is reported to the queue's observers, so a
// waiter wakes up for it like for any other end.

type cancelObserver struct {
	mu   sync.Mutex
	seen []store.JobTransition
}

func (o *cancelObserver) OnJobTransition(t store.JobTransition) {
	o.mu.Lock()
	o.seen = append(o.seen, t)
	o.mu.Unlock()
}

func (o *cancelObserver) endedWith(jobID string) (store.JobTransition, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, t := range o.seen {
		if t.JobID == jobID && t.Kind == store.JobCanceled {
			return t, true
		}
	}
	return store.JobTransition{}, false
}

func TestCancel_TransitionNotifiesObservers(t *testing.T) {
	q := newTestQueue(t, 10)
	// The 003 job columns (finished_at) come from store.Migrate, which needs the app tables.
	if _, err := store.NewAppStore(q.DB()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewAdminUserStore(q.DB()); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(q.DB()); err != nil {
		t.Fatal(err)
	}
	o := &cancelObserver{}
	remove := q.AddJobObserver(o)
	defer remove()
	s := NewCancelService(q)

	pending, err := q.EnqueueWithID("app-1", "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestJobCancel(pending); err != nil {
		t.Fatal(err)
	}
	if tr, ok := o.endedWith(pending); !ok || tr.Status != "canceled" || tr.AppID != "app-1" {
		t.Errorf("cancel of a pending job: observer saw %+v (found %v), want a canceled transition", tr, ok)
	}

	running, err := q.EnqueueWithID("app-1", "v2.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.DequeueNext("app-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestJobCancel(running); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Checkpoint(running, DeployPhaseCleanupComplete); err != nil {
		t.Fatal(err)
	}
	if tr, ok := o.endedWith(running); !ok || tr.Status != "canceled" {
		t.Errorf("cancel at a checkpoint: observer saw %+v (found %v), want a canceled transition", tr, ok)
	}
}
