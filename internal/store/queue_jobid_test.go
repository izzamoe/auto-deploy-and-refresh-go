package store

import (
	"errors"
	"testing"
)

// 003 A (FR-023, FR-063, research R-A1, NC-21): every enqueue hands back the job id; a
// duplicate names the job already pending or running; a retry obeys the per-app quota like
// any enqueue.

func TestEnqueue_ReturnsJobID(t *testing.T) {
	q := newTestQueue(t, 10)
	id, err := q.EnqueueWithID("app-1", "v1.0.0")
	if err != nil || id == "" {
		t.Fatalf("EnqueueWithID = %q, %v", id, err)
	}
	job, err := q.GetJob(id)
	if err != nil || job.AppID != "app-1" || job.Tag != "v1.0.0" || job.Trigger != "webhook" || job.Status != "pending" {
		t.Fatalf("job %s = %+v, %v", id, job, err)
	}
	mid, err := q.EnqueueManualWithID("app-1", "v1.1.0")
	if err != nil || mid == "" {
		t.Fatalf("EnqueueManualWithID = %q, %v", mid, err)
	}
	if job, _ := q.GetJob(mid); job.Trigger != "manual_deploy" {
		t.Errorf("manual job trigger = %q", job.Trigger)
	}
}

func TestEnqueue_DuplicateReturnsActiveJobID(t *testing.T) {
	q := newTestQueue(t, 10)
	first, err := q.EnqueueWithID("app-1", "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	_, err = q.EnqueueManualWithID("app-1", "v1.0.0")
	var dup *DuplicateError
	if !errors.Is(err, ErrDuplicate) || !errors.As(err, &dup) || dup.ActiveJobID != first {
		t.Fatalf("duplicate = %v, want ErrDuplicate carrying the active job %s", err, first)
	}
	// The v1 API keeps returning the sentinel itself.
	if err := q.EnqueueManual("app-1", "v1.0.0"); err != ErrDuplicate {
		t.Errorf("EnqueueManual duplicate = %v, want the ErrDuplicate sentinel", err)
	}
	// Still a duplicate while the job runs.
	if _, _, err := q.DequeueNext("app-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := q.EnqueueWithID("app-1", "v1.0.0"); !errors.As(err, &dup) || dup.ActiveJobID != first {
		t.Errorf("duplicate of a running job = %v, want the running job %s", err, first)
	}
}

func TestCreateRetryJob_RespectsQuota(t *testing.T) {
	q := newTestQueue(t, 1)
	old, err := q.EnqueueWithID("app-1", "v0.9.0")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.DequeueNext("app-1"); err != nil {
		t.Fatal(err)
	}
	if err := q.MarkDone(old, false, "boom", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := q.EnqueueWithID("app-1", "v1.0.0"); err != nil { // the one pending slot
		t.Fatal(err)
	}
	if _, err := q.CreateRetryJob(old, "app-1", "v0.9.0"); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("retry over the pending quota = %v, want ErrQueueFull (DEPLOY_QUEUE_MAX applies to retries too)", err)
	}
}
