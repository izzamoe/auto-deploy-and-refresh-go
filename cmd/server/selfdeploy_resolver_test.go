package main

import (
	"database/sql"
	"path/filepath"
	"sync"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/store"
	_ "modernc.org/sqlite"
)

// 003 NC-19 / NC-15 (HANDOFF §6c.5, T062 follow-up): a self-deploy the guard rolled back is
// settled at the next start with ONE terminal update: failed, rolled_back = 1,
// failure_code restart_failed (the new binary did not start), phase_at_end restarting —
// observers never see the job finished without its rollback flag.
func TestSelfDeployResolver_GuardRollbackIsOneTerminalRow(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "self.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	q, err := store.NewDeployQueue(db, 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Migrate(); err != nil {
		t.Fatal(err)
	}
	apps, err := store.NewAppStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewAdminUserStore(db); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(db); err != nil { // the v2 job columns, as in main
		t.Fatal(err)
	}
	a, err := apps.Create("self", "secret-self-0123456789", "/opt/ad/auto-deploy", "auto-deploy.service", "o/ad", "ad")
	if err != nil {
		t.Fatal(err)
	}
	id, err := q.EnqueueWithID(a.ID, "v2.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if got, _, err := q.DequeueNext(a.ID); err != nil || got != id {
		t.Fatalf("dequeue = %q, %v", got, err)
	}

	obs := &kindRecorder{}
	t.Cleanup(q.AddJobObserver(obs))

	if err := (queueSelfDeployResolver{q: q}).MarkSelfDeployRolledBack(id, "self-deploy rolled back by the guard: the new binary did not start"); err != nil {
		t.Fatal(err)
	}
	d, err := q.GetJobDetail(id)
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != "failed" || !d.RolledBack || d.FailureCode != "restart_failed" || d.PhaseAtEnd != "restarting" || d.FinishedAt == nil {
		t.Errorf("job = status %q rolled_back %v failure_code %q phase_at_end %q finished_at %v, want failed/true/restart_failed/restarting/set",
			d.Status, d.RolledBack, d.FailureCode, d.PhaseAtEnd, d.FinishedAt)
	}
	// One terminal UPDATE: the observers are told once, never "finished" first and
	// "rolled_back" afterwards.
	if kinds := obs.list(); len(kinds) != 1 || kinds[0] == store.JobRolledBack {
		t.Errorf("observer transitions = %v, want exactly one terminal transition (NC-15)", kinds)
	}
}

type kindRecorder struct {
	mu    sync.Mutex
	kinds []string
}

func (r *kindRecorder) OnJobTransition(tr store.JobTransition) {
	r.mu.Lock()
	r.kinds = append(r.kinds, tr.Kind)
	r.mu.Unlock()
}

func (r *kindRecorder) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.kinds...)
}
