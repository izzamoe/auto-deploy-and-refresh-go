package webhook

import (
	"net/http"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 O (FR-057): /webhook keeps its status enum, so a tag the staging app has not passed is
// answered 400 staging_not_passed (the admin API answers 409) and nothing is queued.

func TestPromote_WebhookRefusesATagStagingHasNotPassed(t *testing.T) {
	adm, apps, q, auth := realAdmitter(t, 10)
	if _, err := store.NewAdminUserStore(q.DB()); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(q.DB()); err != nil { // deploy_jobs.artifact_sha256 is a migration v1 column
		t.Fatal(err)
	}
	staging, err := apps.Create("a-staging", "stg-secret", "/opt/a/stg", "a-stg.service", "o/a", "a")
	if err != nil {
		t.Fatal(err)
	}
	prod, err := apps.GetBySecretHash(store.HashSecret("the-secret"))
	if err != nil || prod == nil {
		t.Fatalf("prod app: %v", err)
	}
	if err := apps.UpdatePolicy(prod.ID, store.AppPolicy{StartupTimeoutSec: 30, StagingAppID: staging.ID, RequireStagingPass: true}); err != nil {
		t.Fatal(err)
	}

	c := serve(t, adm, auth, `{"tag":"v1.0.0"}`)
	b := decode(t, c)
	if c.Response.StatusCode() != http.StatusBadRequest || b.Status != "error" || b.Code != "staging_not_passed" {
		t.Fatalf("not passed: %d %s, want 400 error staging_not_passed", c.Response.StatusCode(), c.Response.Body())
	}
	if pending, _ := q.ListByStatus("pending"); len(pending) != 0 {
		t.Fatalf("a refused webhook left %d job(s) queued", len(pending))
	}

	if _, err := q.EnqueueManualWithID(staging.ID, "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	id, _, err := q.DequeueNext(staging.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.MarkArtifactVerification(id, "aa11", true); err != nil {
		t.Fatal(err)
	}
	if err := q.MarkDone(id, true, "", nil); err != nil {
		t.Fatal(err)
	}
	c = serve(t, adm, auth, `{"tag":"v1.0.0"}`)
	if c.Response.StatusCode() != http.StatusAccepted {
		t.Fatalf("passed on staging: %d %s, want 202 queued", c.Response.StatusCode(), c.Response.Body())
	}
}
