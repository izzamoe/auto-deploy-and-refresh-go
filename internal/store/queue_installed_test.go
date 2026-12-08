package store

import (
	"testing"
)

// 003 G (T072): the "installed tag" of an app is the tag of its newest SUCCEEDED job whose
// trigger installs a release: webhook, manual_deploy, manual_retry or rollback. A job that
// failed, was canceled, is still running, or only changed configuration does not change
// what is installed.

func finishJob(t *testing.T, q *DeployQueue, appID, tag, trigger, status string) string {
	t.Helper()
	id, err := q.enqueue(appID, tag, trigger)
	if err != nil {
		t.Fatalf("enqueue %s/%s: %v", tag, trigger, err)
	}
	got, _, err := q.DequeueNext(appID)
	if err != nil || got != id {
		t.Fatalf("dequeue %s: got %q, %v", id, got, err)
	}
	if _, err := q.MarkTerminal(TerminalUpdate{ID: id, Status: status, FailureCode: map[string]string{"failed": "download_failed"}[status]}); err != nil {
		t.Fatalf("terminal %s: %v", id, err)
	}
	return id
}

func TestQueue_InstalledTag(t *testing.T) {
	q := newMigratedQueue(t)
	if tag, err := q.InstalledTag("a1"); err != nil || tag != "" {
		t.Fatalf("no job: InstalledTag = %q, %v, want empty", tag, err)
	}
	finishJob(t, q, "a1", "v1", "webhook", "succeeded")
	if tag, _ := q.InstalledTag("a1"); tag != "v1" {
		t.Fatalf("after webhook v1: %q, want v1", tag)
	}
	finishJob(t, q, "a1", "v2", "manual_deploy", "succeeded")
	finishJob(t, q, "a1", "v3", "webhook", "failed")
	if tag, _ := q.InstalledTag("a1"); tag != "v2" {
		t.Fatalf("a failed v3 must not change the installed tag: %q, want v2", tag)
	}
	finishJob(t, q, "a1", "v1", "manual_retry", "succeeded")
	if tag, _ := q.InstalledTag("a1"); tag != "v1" {
		t.Fatalf("a succeeded manual_retry of v1 is the installed tag: %q, want v1", tag)
	}
	finishJob(t, q, "a1", "v2", "rollback", "succeeded")
	if tag, _ := q.InstalledTag("a1"); tag != "v2" {
		t.Fatalf("a succeeded rollback to v2: %q, want v2", tag)
	}
	finishJob(t, q, "a1", "v9", "config", "succeeded")
	if tag, _ := q.InstalledTag("a1"); tag != "v2" {
		t.Fatalf("a config job installs nothing: %q, want v2", tag)
	}
	if tag, _ := q.InstalledTag("other"); tag != "" {
		t.Fatalf("another app: %q, want empty", tag)
	}
}

func TestQueue_RecentDetails(t *testing.T) {
	q := newMigratedQueue(t)
	for _, tag := range []string{"v1", "v2", "v3"} {
		finishJob(t, q, "a1", tag, "webhook", "succeeded")
	}
	finishJob(t, q, "a1", "v4", "webhook", "failed")
	got, err := q.RecentDetails("a1", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Tag != "v4" || got[1].Tag != "v3" || got[2].Tag != "v2" {
		t.Fatalf("RecentDetails(3) tags = %v, want newest first v4 v3 v2", tagsOf(got))
	}
	if got[0].FailureCode != "download_failed" || got[0].Status != "failed" {
		t.Errorf("newest job = %+v, want failed with failure code", got[0])
	}
	if other, _ := q.RecentDetails("other", 3); len(other) != 0 {
		t.Errorf("another app has %d jobs", len(other))
	}
}

func tagsOf(ds []JobDetail) []string {
	out := make([]string, 0, len(ds))
	for _, d := range ds {
		out = append(out, d.Tag)
	}
	return out
}
