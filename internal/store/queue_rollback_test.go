package store

import "testing"

// 003 H (FR-044): the queue answers what a rollback needs from the job history.

func queueForRollback(t *testing.T) *DeployQueue {
	t.Helper()
	db := newTestDB(t)
	q, err := NewDeployQueue(db, 5)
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
	return q
}

func endNext(t *testing.T, q *DeployQueue, app, id, status string, sha string) {
	t.Helper()
	if _, _, err := q.DequeueNext(app); err != nil {
		t.Fatal(err)
	}
	if _, err := q.MarkTerminal(TerminalUpdate{ID: id, Status: status, ArtifactSHA256: sha}); err != nil {
		t.Fatal(err)
	}
}

func TestQueue_RollbackHistory(t *testing.T) {
	q := queueForRollback(t)
	const app = "a1"
	for _, step := range []struct{ tag, status, sha string }{{"v1", "succeeded", "s1"}, {"v2", "failed", ""}, {"v3", "succeeded", "s3"}} {
		id, err := q.EnqueueWithID(app, step.tag)
		if err != nil {
			t.Fatal(err)
		}
		endNext(t, q, app, id, step.status, step.sha)
	}

	if tag, err := q.PreviousTag(app); err != nil || tag != "v1" {
		t.Errorf("PreviousTag = %q, %v; want v1 (installed is v3, v2 never succeeded)", tag, err)
	}
	if sha, ok, err := q.SucceededRelease(app, "v1"); err != nil || !ok || sha != "s1" {
		t.Errorf("SucceededRelease(v1) = %q %v %v", sha, ok, err)
	}
	if _, ok, _ := q.SucceededRelease(app, "v2"); ok {
		t.Error("a tag that only failed counts as a release that succeeded")
	}
	if _, ok, _ := q.SucceededRelease("other-app", "v1"); ok {
		t.Error("a release of another app")
	}

	id, err := q.EnqueueRollback(app, "v1")
	if err != nil {
		t.Fatal(err)
	}
	if j, _ := q.GetJob(id); j == nil || j.Trigger != "rollback" || j.Status != "pending" {
		t.Errorf("rollback job = %+v", j)
	}
	// Once a rollback succeeded it is the installed release and v3 becomes the previous one.
	endNext(t, q, app, id, "succeeded", "s1")
	if inst, _ := q.InstalledTag(app); inst != "v1" {
		t.Errorf("installed after the rollback = %q", inst)
	}
	if tag, _ := q.PreviousTag(app); tag != "v3" {
		t.Errorf("previous after the rollback = %q, want v3", tag)
	}
}
