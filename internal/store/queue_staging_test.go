package store

import (
	"errors"
	"testing"
)

// 003 O (FR-057, US15): an app with requireStagingPass deploys a tag only when its staging
// app already ran that tag to the end (status succeeded, not rolled back, with the digest it
// verified), soak included: a soak failure is a failed + rolled back job.

// stagingQueue is a queue on a fully migrated database (deploy_jobs.artifact_sha256 is a migration v1 column).
func stagingQueue(t *testing.T) *DeployQueue {
	t.Helper()
	q := newTestQueue(t, 10)
	if _, err := NewAdminUserStore(q.DB()); err != nil {
		t.Fatal(err)
	}
	if _, err := NewAppStore(q.DB()); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(q.DB()); err != nil {
		t.Fatal(err)
	}
	return q
}

func stagedApp(staging string, require bool) *App {
	return &App{ID: "prod", StagingAppID: staging, RequireStagingPass: require}
}

// runJobToEnd runs one job of appID/tag to its end: success, the digest and rolled back as given.
func runJobToEnd(t *testing.T, q *DeployQueue, appID, tag, trigger string, success bool, sha string, rolledBack bool) string {
	t.Helper()
	id, err := q.enqueue(appID, tag, trigger)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := q.DequeueNext(appID)
	if err != nil || got != id {
		t.Fatalf("DequeueNext = %q, %v, want %q", got, err, id)
	}
	if sha != "" {
		if err := q.MarkArtifactVerification(id, sha, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.MarkDone(id, success, "", nil); err != nil {
		t.Fatal(err)
	}
	if rolledBack {
		if err := q.MarkRolledBack(id); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func TestPromote_GateAllowsAnAppWithoutTheRequirement(t *testing.T) {
	q := stagingQueue(t)
	for _, app := range []*App{stagedApp("", false), stagedApp("stg", false)} {
		if err := q.StagingGate(app, "v1.0.0"); err != nil {
			t.Fatalf("app %+v: gate = %v, want nil", app, err)
		}
	}
}

func TestPromote_GateNeedsASucceededJobOfTheTagOnStaging(t *testing.T) {
	q := stagingQueue(t)
	prod := stagedApp("stg", true)
	if err := q.StagingGate(prod, "v1.0.0"); !errors.Is(err, ErrStagingNotPassed) {
		t.Fatalf("no job on staging: gate = %v, want ErrStagingNotPassed", err)
	}
	runJobToEnd(t, q, "stg", "v1.0.0", "webhook", true, "aa11", false)
	if err := q.StagingGate(prod, "v1.0.0"); err != nil {
		t.Fatalf("tag passed on staging: gate = %v, want nil", err)
	}
	if err := q.StagingGate(prod, "v1.0.1"); !errors.Is(err, ErrStagingNotPassed) {
		t.Fatalf("another tag: gate = %v, want ErrStagingNotPassed", err)
	}
	// The same tag on some other app proves nothing.
	runJobToEnd(t, q, "other", "v2.0.0", "webhook", true, "bb22", false)
	if err := q.StagingGate(prod, "v2.0.0"); !errors.Is(err, ErrStagingNotPassed) {
		t.Fatalf("tag passed on another app: gate = %v, want ErrStagingNotPassed", err)
	}
}

func TestPromote_GateRefusesWhatDidNotPassForReal(t *testing.T) {
	q := stagingQueue(t)
	prod := stagedApp("stg", true)

	runJobToEnd(t, q, "stg", "v1.0.0", "webhook", false, "aa11", false) // failed
	runJobToEnd(t, q, "stg", "v1.1.0", "webhook", true, "aa22", true)   // soak/health failure: rolled back
	runJobToEnd(t, q, "stg", "v1.2.0", "webhook", true, "", false)      // no digest recorded: nothing to promote
	pending, err := q.EnqueueManualWithID("stg", "v1.3.0")              // still pending
	if err != nil || pending == "" {
		t.Fatal(err)
	}
	for _, tag := range []string{"v1.0.0", "v1.1.0", "v1.2.0", "v1.3.0"} {
		if err := q.StagingGate(prod, tag); !errors.Is(err, ErrStagingNotPassed) {
			t.Errorf("tag %s: gate = %v, want ErrStagingNotPassed", tag, err)
		}
	}
}

func TestPromote_GateIgnoresRollbackAndConfigJobs(t *testing.T) {
	q := stagingQueue(t)
	prod := stagedApp("stg", true)
	runJobToEnd(t, q, "stg", "v1.0.0", "rollback", true, "aa11", false)
	runJobToEnd(t, q, "stg", "v1.1.0", "config", true, "aa22", false)
	for _, tag := range []string{"v1.0.0", "v1.1.0"} {
		if err := q.StagingGate(prod, tag); !errors.Is(err, ErrStagingNotPassed) {
			t.Errorf("tag %s: gate = %v, want ErrStagingNotPassed (not a deploy of the release)", tag, err)
		}
	}
	runJobToEnd(t, q, "stg", "v1.2.0", "manual_deploy", true, "aa33", false)
	runJobToEnd(t, q, "stg", "v1.3.0", "manual_retry", true, "aa44", false)
	for _, tag := range []string{"v1.2.0", "v1.3.0"} {
		if err := q.StagingGate(prod, tag); err != nil {
			t.Errorf("tag %s: gate = %v, want nil", tag, err)
		}
	}
}

func TestPromote_StagingDigestIsTheOneOfTheLatestPassingJob(t *testing.T) {
	q := stagingQueue(t)
	runJobToEnd(t, q, "stg", "v1.0.0", "webhook", true, "aa11", false)
	sha, ok, err := q.StagingPassedSHA("stg", "v1.0.0")
	if err != nil || !ok || sha != "aa11" {
		t.Fatalf("StagingPassedSHA = %q %v %v, want aa11 true nil", sha, ok, err)
	}
	if _, ok, err := q.StagingPassedSHA("stg", "v9.9.9"); err != nil || ok {
		t.Fatalf("unknown tag: ok = %v err = %v, want false nil", ok, err)
	}
}
