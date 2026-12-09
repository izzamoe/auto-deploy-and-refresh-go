package deploy

import (
	"os"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/cancel"
	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 NC-19 (FR-027, FR-029, contracts/failure-codes.md rule 2): a cancel that arrives after
// the new binary was installed puts the previous binary back. That IS a rollback: the job
// ends canceled with rolled_back = 1 and failure_code canceled — before the cancel ends the
// job, so whoever waits on the job reads the complete row. A cancel before the install
// (nothing replaced) is not a rollback.

func migratedQueue(t *testing.T) *store.DeployQueue {
	t.Helper()
	q := newTestQueue(t, 10)
	if _, err := store.NewAppStore(q.DB()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewAdminUserStore(q.DB()); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(q.DB()); err != nil {
		t.Fatal(err)
	}
	return q
}

func TestCancelRollback_SetsRolledBack(t *testing.T) {
	q := migratedQueue(t)
	control := cancel.NewCancelService(q)
	app := testApp(t.TempDir())
	original := elfBinary("old-binary")
	if err := os.WriteFile(app.BinaryPath, original, 0o755); err != nil {
		t.Fatal(err)
	}
	id := dequeueJob(t, q, app.ID, "v2")
	stubDeploySleep(t)
	// The cancel arrives while the freshly installed service is being health-checked.
	stubSystemctl(t, func(name string, args ...string) ([]byte, error) {
		if name == "is-active" {
			if _, err := control.RequestJobCancel(id); err != nil {
				t.Error(err)
			}
			return []byte("active\n"), nil
		}
		return nil, nil
	})
	var rolledBackWhenEnded bool
	t.Cleanup(q.AddJobObserver(observerFunc(func(tr store.JobTransition) {
		if tr.JobID == id && tr.Kind == store.JobCanceled {
			if d, err := q.GetJobDetail(id); err == nil {
				rolledBackWhenEnded = d.RolledBack
			}
		}
	})))
	_, err := DeployArtifactContext(t.Context(), app, id, "v2", progress.NewProgressTracker(), deployClientWithBody(elfBinary("new-binary")), control, nil)
	if !IsCanceled(err) {
		t.Fatalf("deploy = %v, want canceled", err)
	}
	assertFileBytes(t, app.BinaryPath, original)
	d, err := q.GetJobDetail(id)
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != "canceled" || !d.RolledBack || d.FailureCode != "canceled" {
		t.Errorf("job = %q rolled_back=%v failure_code=%q, want canceled, true, canceled", d.Status, d.RolledBack, d.FailureCode)
	}
	if !rolledBackWhenEnded {
		t.Error("the job was announced canceled before rolled_back was written")
	}
}

func TestCancelRollback_BeforeInstallIsNotARollback(t *testing.T) {
	q := migratedQueue(t)
	control := cancel.NewCancelService(q)
	app := testApp(t.TempDir())
	if err := os.WriteFile(app.BinaryPath, elfBinary("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	id := dequeueJob(t, q, app.ID, "v2")
	if _, err := control.RequestJobCancel(id); err != nil {
		t.Fatal(err)
	}
	healthyServiceStub(t)
	_, err := DeployArtifactContext(t.Context(), app, id, "v2", progress.NewProgressTracker(), deployClientWithBody(elfBinary("new-binary")), control, nil)
	if !IsCanceled(err) {
		t.Fatalf("deploy = %v, want canceled", err)
	}
	d, _ := q.GetJobDetail(id)
	if d.Status != "canceled" || d.RolledBack || d.FailureCode != "canceled" || !strings.Contains(d.ErrorMsg, "cancel") {
		t.Errorf("job = %q rolled_back=%v failure_code=%q msg=%q, want canceled without rollback", d.Status, d.RolledBack, d.FailureCode, d.ErrorMsg)
	}
}

type observerFunc func(store.JobTransition)

func (f observerFunc) OnJobTransition(t store.JobTransition) { f(t) }
