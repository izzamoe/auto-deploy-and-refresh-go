package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// 003 B (FR-029, SC-007, contracts/failure-codes.md §1): the two failure codes the store
// itself writes: process_crashed (RecoverStale) and superseded (the startup dedup of
// duplicate active jobs), with or without a job observer, on an upgrade from a database
// that had no failure_code column yet.

type nopObserver struct{}

func (nopObserver) OnJobTransition(JobTransition) {}

func failureCodeDB(t *testing.T) (*sql.DB, *DeployQueue) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "fc.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	q, err := NewDeployQueue(db, 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Migrate(); err != nil {
		t.Fatal(err)
	}
	if _, err := NewAppStore(db); err != nil {
		t.Fatal(err)
	}
	if _, err := NewAdminUserStore(db); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	return db, q
}

func TestFailureCode_RecoverStaleProcessCrashed(t *testing.T) {
	for _, observed := range []bool{false, true} {
		_, q := failureCodeDB(t)
		if observed {
			t.Cleanup(q.AddJobObserver(nopObserver{}))
		}
		id, err := q.EnqueueWithID("app-1", "v1.0.0")
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := q.DequeueNext("app-1"); err != nil {
			t.Fatal(err)
		}
		if err := q.RecoverStale(); err != nil {
			t.Fatal(err)
		}
		d, err := q.GetJobDetail(id)
		if err != nil {
			t.Fatal(err)
		}
		if d.Status != "failed" || d.FailureCode != "process_crashed" || d.FinishedAt == nil {
			t.Errorf("observer=%v: recovered job = status %q failure_code %q finished %v, want failed process_crashed with finished_at",
				observed, d.Status, d.FailureCode, d.FinishedAt)
		}
	}
}

func TestFailureCode_MigrationSuperseded(t *testing.T) {
	// Upgrade path: a database from before the active-unique index holds the same tag
	// active twice and has no 003 columns; the first start of the new binary demotes the
	// extra job and the migrations give it its failure code.
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE deploy_jobs (
		id TEXT PRIMARY KEY, seq INTEGER NOT NULL, app_id TEXT NOT NULL, tag TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'pending', trigger_type TEXT NOT NULL DEFAULT 'webhook',
		retry_of_job_id TEXT, error_msg TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP, updated_at DATETIME DEFAULT CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO deploy_jobs (id, seq, app_id, tag, status) VALUES ('keep', 1, 'a', 'v1', 'pending'), ('extra', 2, 'a', 'v1', 'pending')`); err != nil {
		t.Fatal(err)
	}
	q, err := NewDeployQueue(db, 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Migrate(); err != nil {
		t.Fatal(err)
	}
	if _, err := NewAppStore(db); err != nil {
		t.Fatal(err)
	}
	if _, err := NewAdminUserStore(db); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	d, err := q.GetJobDetail("extra")
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != "failed" || d.FailureCode != "superseded" {
		t.Errorf("demoted duplicate = status %q failure_code %q, want failed superseded", d.Status, d.FailureCode)
	}
	if keep, _ := q.GetJobDetail("keep"); keep.Status != "pending" || keep.FailureCode != "" {
		t.Errorf("kept job = %q %q, want pending without a code", keep.Status, keep.FailureCode)
	}

	// Later starts (003 columns present): the dedup writes the code itself.
	_, q2 := failureCodeDB(t)
	if _, err := q2.DB().Exec(`DROP INDEX idx_deploy_jobs_active_unique`); err != nil {
		t.Fatal(err)
	}
	if _, err := q2.DB().Exec(`INSERT INTO deploy_jobs (id, seq, app_id, tag, status) VALUES ('k2', 1, 'a', 'v1', 'pending'), ('x2', 2, 'a', 'v1', 'pending')`); err != nil {
		t.Fatal(err)
	}
	if err := q2.Migrate(); err != nil {
		t.Fatal(err)
	}
	if d, err := q2.GetJobDetail("x2"); err != nil || d.Status != "failed" || d.FailureCode != "superseded" {
		t.Errorf("dedup on a migrated database = %+v %v, want failed superseded", d, err)
	}
}
