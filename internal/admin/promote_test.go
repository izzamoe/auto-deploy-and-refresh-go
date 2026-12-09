package admin

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 O (FR-057, US15): a manual deploy or a retry of a tag the staging app has not passed is
// 409 staging_not_passed and queues nothing; once staging ran the tag to the end it is 202.

func TestPromote_AdminDeployAndRetryAreGated(t *testing.T) {
	t.Parallel()
	h, apps, queue, jwt := newTestAdminAPIHertz(t)
	if _, err := store.NewAdminUserStore(queue.DB()); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(queue.DB()); err != nil { // deploy_jobs.artifact_sha256 is a migration v1 column
		t.Fatal(err)
	}
	prod, err := apps.Create("prod-app", "secret-prod", "/opt/prod/prod", "prod.service", "owner/p", "artifact")
	if err != nil {
		t.Fatal(err)
	}
	staging, err := apps.Create("stg-app", "secret-stg", "/opt/stg/stg", "stg.service", "owner/p", "artifact")
	if err != nil {
		t.Fatal(err)
	}
	if err := apps.UpdatePolicy(prod.ID, store.AppPolicy{StartupTimeoutSec: 30, StagingAppID: staging.ID, RequireStagingPass: true}); err != nil {
		t.Fatal(err)
	}

	// A prod job of a tag that staging never ran, from before the requirement was set.
	old := failedJobOf(t, queue, prod.ID, "v0.9.0")

	deploy := func(tag string) (int, adminAPIErrorResponse) {
		rr := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "POST", "/admin/api/v1/apps/"+prod.ID+"/deploy", `{"tag":"`+tag+`"}`))
		var body adminAPIErrorResponse
		if rr.Response.StatusCode() != http.StatusAccepted {
			body = decodeAdminAPIResponseHertz[adminAPIErrorResponse](t, rr)
		}
		return rr.Response.StatusCode(), body
	}

	status, body := deploy("v1.0.0")
	if status != http.StatusConflict || body.Code != httpx.CodeStagingNotPassed {
		t.Fatalf("not passed: %d %+v, want 409 staging_not_passed", status, body)
	}
	if pending, _ := queue.ListByStatus("pending"); len(pending) != 0 {
		t.Fatalf("a refused deploy left %d job(s) queued", len(pending))
	}

	if _, err := queue.EnqueueManualWithID(staging.ID, "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	id, _, err := queue.DequeueNext(staging.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.MarkArtifactVerification(id, "aa11", true); err != nil {
		t.Fatal(err)
	}
	if err := queue.MarkDone(id, true, "", nil); err != nil {
		t.Fatal(err)
	}
	if status, body := deploy("v1.0.0"); status != http.StatusAccepted {
		t.Fatalf("passed on staging: %d %+v, want 202", status, body)
	}

	// A retry of a failed prod job of a tag staging never passed is refused the same way.
	rr := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "POST", "/admin/api/v1/history/"+old+"/retry", ""))
	got := decodeAdminAPIResponseHertz[adminAPIErrorResponse](t, rr)
	if rr.Response.StatusCode() != http.StatusConflict || got.Code != httpx.CodeStagingNotPassed {
		t.Fatalf("retry: %d %s, want 409 staging_not_passed", rr.Response.StatusCode(), rr.Response.Body())
	}
}

// The staging pair is set on the app (create and update) and validated: the staging app is
// another existing app without a staging app of its own; requireStagingPass needs one.
func TestPromote_StagingPairIsSetAndValidatedOnTheApp(t *testing.T) {
	t.Parallel()
	h, apps, _, jwt := newTestAdminAPIHertz(t)
	stg, err := apps.Create("stg-app", "secret-stg", "/opt/stg/stg", "stg.service", "owner/p", "artifact")
	if err != nil {
		t.Fatal(err)
	}
	prod, err := apps.Create("prod-app", "secret-prod", "/opt/prod/prod", "prod.service", "owner/p", "artifact")
	if err != nil {
		t.Fatal(err)
	}
	put := func(id string, over map[string]any) (int, string) {
		base := map[string]any{
			"name": "prod-app", "binaryPath": "/opt/prod/prod", "serviceName": "prod.service", "githubRepo": "owner/p", "artifactName": "artifact",
		}
		for k, v := range over {
			base[k] = v
		}
		b, _ := json.Marshal(base)
		rr := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "PUT", "/admin/api/v1/apps/"+id, string(b)))
		return rr.Response.StatusCode(), string(rr.Response.Body())
	}

	for name, over := range map[string]map[string]any{
		"an app that does not exist": {"stagingAppId": "no-such-app"},
		"the app itself":             {"stagingAppId": prod.ID},
		"a pass without a staging":   {"requireStagingPass": true},
	} {
		status, body := put(prod.ID, over)
		if status != http.StatusBadRequest || !strings.Contains(body, "validation_failed") {
			t.Errorf("%s: %d %s, want 400 validation_failed", name, status, body)
		}
	}

	status, body := put(prod.ID, map[string]any{"stagingAppId": stg.ID, "requireStagingPass": true})
	var got appPolicyResp
	_ = json.Unmarshal([]byte(body), &got)
	if status != http.StatusOK || got.App.StagingAppID != stg.ID || !got.App.RequireStagingPass {
		t.Fatalf("valid pair: %d %s", status, body)
	}
	// an update that does not mention the pair keeps it
	_, body = put(prod.ID, map[string]any{"name": "renamed"})
	_ = json.Unmarshal([]byte(body), &got)
	if got.App.StagingAppID != stg.ID || !got.App.RequireStagingPass {
		t.Errorf("an unrelated update changed the pair: %s", body)
	}
	// the staging app of an app cannot have a staging app itself
	if status, body := put(stg.ID, map[string]any{"name": "stg-app", "binaryPath": "/opt/stg/stg", "serviceName": "stg.service", "stagingAppId": prod.ID}); status != http.StatusBadRequest {
		t.Errorf("a loop: %d %s, want 400", status, body)
	}
	// clearing
	status, body = put(prod.ID, map[string]any{"stagingAppId": "", "requireStagingPass": false})
	_ = json.Unmarshal([]byte(body), &got)
	if status != http.StatusOK || got.App.StagingAppID != "" || got.App.RequireStagingPass {
		t.Errorf("clearing: %d %s", status, body)
	}

	// create with a pair
	rr := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "POST", "/admin/api/v1/apps", appJSONWith(map[string]any{"stagingAppId": stg.ID, "requireStagingPass": true})))
	_ = json.Unmarshal(rr.Response.Body(), &got)
	if rr.Response.StatusCode() != http.StatusCreated || got.App.StagingAppID != stg.ID || !got.App.RequireStagingPass {
		t.Fatalf("create with a pair: %d %s", rr.Response.StatusCode(), rr.Response.Body())
	}
	rr = serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "POST", "/admin/api/v1/apps", appJSONWith(map[string]any{
		"name": "n2", "binaryPath": "/opt/n2/n2", "serviceName": "n2.service", "stagingAppId": "no-such-app",
	})))
	if rr.Response.StatusCode() != http.StatusBadRequest {
		t.Errorf("create with an unknown staging app: %d %s, want 400", rr.Response.StatusCode(), rr.Response.Body())
	}
}
