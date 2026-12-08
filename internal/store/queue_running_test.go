package store

import "testing"

// T096 (FR-054): the crash-loop watcher asks whether a deploy is RUNNING for an app. A job
// that only waits in the queue is not a deploy window; one in progress (or being canceled) is.
func TestQueue_HasRunningJob(t *testing.T) {
	q := newMigratedQueue(t)
	if q.HasRunningJob("app1") {
		t.Fatal("an app without jobs has a running job")
	}
	id, err := q.EnqueueWithID("app1", "v1")
	if err != nil {
		t.Fatal(err)
	}
	if q.HasRunningJob("app1") {
		t.Error("a pending job is not a running deploy")
	}
	if _, _, err := q.DequeueNext("app1"); err != nil {
		t.Fatal(err)
	}
	if !q.HasRunningJob("app1") {
		t.Error("an in-progress job is a running deploy")
	}
	if q.HasRunningJob("app2") {
		t.Error("another app's job leaked into app2")
	}
	if err := q.MarkDone(id, true, "", nil); err != nil {
		t.Fatal(err)
	}
	if q.HasRunningJob("app1") {
		t.Error("a finished job is not a running deploy")
	}
}
