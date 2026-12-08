package ops

import (
	"errors"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 O (FR-057, US15): the deploy operations refuse a tag the staging app has not passed.

// promoteFixture is a prod app that requires the pass of a staging app.
func promoteFixture(t *testing.T) (f *opsFixture, prod, staging *store.App) {
	t.Helper()
	f = newOpsFixture(t)
	staging, err := f.apps.Create("svc-staging", "synthetic-secret-bbbbbbbbbbbbbbbbbbbbbbbb", "/opt/stg/svc", "svc-stg.service", "owner/svc", "svc-linux")
	if err != nil {
		t.Fatal(err)
	}
	prod = f.app
	if err := f.apps.UpdatePolicy(prod.ID, store.AppPolicy{StartupTimeoutSec: 30, StagingAppID: staging.ID, RequireStagingPass: true}); err != nil {
		t.Fatal(err)
	}
	return f, prod, staging
}

// passOnStaging runs tag to a successful end on the staging app, with the digest it verified.
func passOnStaging(t *testing.T, f *opsFixture, staging *store.App, tag, sha string) {
	t.Helper()
	if _, err := f.queue.EnqueueManualWithID(staging.ID, tag); err != nil {
		t.Fatal(err)
	}
	id, _, err := f.queue.DequeueNext(staging.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.queue.MarkArtifactVerification(id, sha, true); err != nil {
		t.Fatal(err)
	}
	if err := f.queue.MarkDone(id, true, "", nil); err != nil {
		t.Fatal(err)
	}
}

func TestPromote_ManualDeployNeedsThePassOnStaging(t *testing.T) {
	f, prod, staging := promoteFixture(t)
	d := NewDeploy(f.apps, f.queue)

	if _, err := d.Manual(prod.ID, "v1.0.0"); !errors.Is(err, ErrStagingNotPassed) {
		t.Fatalf("not run on staging: err = %v, want ErrStagingNotPassed", err)
	}
	if pending, _ := f.queue.ListByStatus("pending"); len(pending) != 0 {
		t.Fatalf("a refused deploy left %d job(s) queued", len(pending))
	}

	passOnStaging(t, f, staging, "v1.0.0", "aa11")
	if id, err := d.Manual(prod.ID, "v1.0.0"); err != nil || id == "" {
		t.Fatalf("passed on staging: id = %q, err = %v, want a job", id, err)
	}
	if _, err := d.Manual(prod.ID, "v1.0.1"); !errors.Is(err, ErrStagingNotPassed) {
		t.Fatalf("another tag: err = %v, want ErrStagingNotPassed", err)
	}
}

func TestPromote_TheRequirementIsOptIn(t *testing.T) {
	f := newOpsFixture(t)
	d := NewDeploy(f.apps, f.queue)
	if _, err := d.Manual(f.app.ID, "v1.0.0"); err != nil {
		t.Fatalf("app without requireStagingPass: err = %v, want a job", err)
	}
}

func TestPromote_RetryIsGatedToo(t *testing.T) {
	f, prod, staging := promoteFixture(t)
	d := NewDeploy(f.apps, f.queue)
	passOnStaging(t, f, staging, "v1.0.0", "aa11")
	id, err := d.Manual(prod.ID, "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := f.queue.DequeueNext(prod.ID)
	if err != nil || got != id {
		t.Fatalf("DequeueNext = %q, %v", got, err)
	}
	if err := f.queue.MarkDone(id, false, "boom", nil); err != nil {
		t.Fatal(err)
	}

	// The owner later requires the pass of a staging app that never ran the tag.
	other, err := f.apps.Create("svc-staging2", "synthetic-secret-cccccccccccccccccccccccc", "/opt/stg2/svc", "svc-stg2.service", "owner/svc", "svc-linux")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.apps.UpdatePolicy(prod.ID, store.AppPolicy{StartupTimeoutSec: 30, StagingAppID: other.ID, RequireStagingPass: true}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.Retry(id); !errors.Is(err, ErrStagingNotPassed) {
		t.Fatalf("retry: err = %v, want ErrStagingNotPassed", err)
	}
}

func TestPromote_AStagingRefusalIsAClientRefusal(t *testing.T) {
	if !IsClientRefusal(ErrStagingNotPassed) {
		t.Fatal("ErrStagingNotPassed must be a client refusal (never a 500)")
	}
}
