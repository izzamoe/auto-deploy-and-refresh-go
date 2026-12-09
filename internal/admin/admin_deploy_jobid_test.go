package admin

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 A (FR-023, FR-029b): a manual deploy answers 202 with the job it created (and where
// to read/wait for it), a duplicate answers 409 duplicate naming the job already active for
// the tag, and a retry does the same; a retry past the per-app pending quota is 503
// queue_full, never a 500.

type deployAccepted struct {
	Status    string `json:"status"`
	Tag       string `json:"tag"`
	JobID     string `json:"jobId"`
	StatusURL string `json:"statusUrl"`
	WaitURL   string `json:"waitUrl"`
}

func TestDeploy_Accepted202CarriesJobID(t *testing.T) {
	t.Parallel()
	h, apps, queue, jwt := newTestAdminAPIHertz(t)
	a, err := apps.Create("jobid-app", "secret-jobid", "/bin/jobid", "jobid.service", "owner/jobid", "artifact")
	if err != nil {
		t.Fatal(err)
	}
	rr := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "POST", "/admin/api/v1/apps/"+a.ID+"/deploy", `{"tag":"v1.2.3"}`))
	if rr.Response.StatusCode() != http.StatusAccepted {
		t.Fatalf("deploy: %d %s", rr.Response.StatusCode(), rr.Response.Body())
	}
	got := decodeAdminAPIResponseHertz[deployAccepted](t, rr)
	if got.Status != "queued" || got.Tag != "v1.2.3" || got.JobID == "" {
		t.Fatalf("deploy body %s, want status queued, tag and jobId", rr.Response.Body())
	}
	job, err := queue.GetJob(got.JobID)
	if err != nil || job.AppID != a.ID || job.Tag != "v1.2.3" || job.Trigger != "manual_deploy" {
		t.Fatalf("jobId %q does not name the queued job: %v %+v", got.JobID, err, job)
	}
	if got.StatusURL != "/admin/api/v1/jobs/"+got.JobID || got.WaitURL != "/admin/api/v1/jobs/"+got.JobID+"/wait" {
		t.Errorf("statusUrl/waitUrl = %q %q", got.StatusURL, got.WaitURL)
	}
}

func TestDeploy_Duplicate409CarriesActiveJobID(t *testing.T) {
	t.Parallel()
	h, apps, _, jwt := newTestAdminAPIHertz(t)
	a, err := apps.Create("dup-app", "secret-dup", "/bin/dup", "dup.service", "owner/dup", "artifact")
	if err != nil {
		t.Fatal(err)
	}
	first := decodeAdminAPIResponseHertz[deployAccepted](t, serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "POST", "/admin/api/v1/apps/"+a.ID+"/deploy", `{"tag":"v1.2.3"}`)))
	rr := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "POST", "/admin/api/v1/apps/"+a.ID+"/deploy", `{"tag":"v1.2.3"}`))
	body := decodeAdminAPIResponseHertz[adminAPIErrorResponse](t, rr)
	if rr.Response.StatusCode() != http.StatusConflict || body.Code != httpx.CodeDuplicate || first.JobID == "" || body.ActiveJobID != first.JobID {
		t.Fatalf("duplicate: %d %s, want 409 duplicate with activeJobId %q", rr.Response.StatusCode(), rr.Response.Body(), first.JobID)
	}
	if body.Error != "Deploy already queued for this tag" {
		t.Errorf("the v1 message changed: %q", body.Error)
	}
}

// failedJob leaves one failed job of tag on app and returns its id.
func failedJobOf(t *testing.T, queue *store.DeployQueue, appID, tag string) string {
	t.Helper()
	if err := queue.Enqueue(appID, tag); err != nil {
		t.Fatal(err)
	}
	id, _, err := queue.DequeueNext(appID)
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.MarkDone(id, false, "boom", nil); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestDeploy_RetryDuplicate409CarriesActiveJobID(t *testing.T) {
	t.Parallel()
	h, apps, queue, jwt := newTestAdminAPIHertz(t)
	a, err := apps.Create("retry-dup-app", "secret-retry-dup", "/bin/rd", "rd.service", "owner/rd", "artifact")
	if err != nil {
		t.Fatal(err)
	}
	old := failedJobOf(t, queue, a.ID, "v1.0.0")
	active, err := queue.EnqueueManualWithID(a.ID, "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	rr := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "POST", "/admin/api/v1/history/"+old+"/retry", ""))
	body := decodeAdminAPIResponseHertz[adminAPIErrorResponse](t, rr)
	if rr.Response.StatusCode() != http.StatusConflict || body.Code != httpx.CodeDuplicate || body.ActiveJobID != active {
		t.Fatalf("retry duplicate: %d %s, want 409 duplicate with activeJobId %q", rr.Response.StatusCode(), rr.Response.Body(), active)
	}
}

func TestDeploy_RetryQueueFull503(t *testing.T) {
	t.Parallel()
	h, apps, queue, jwt := newTestAdminAPIHertz(t) // 10 pending jobs per app
	a, err := apps.Create("retry-full-app", "secret-retry-full", "/bin/rf", "rf.service", "owner/rf", "artifact")
	if err != nil {
		t.Fatal(err)
	}
	old := failedJobOf(t, queue, a.ID, "v0.9.0")
	for i := 1; i <= 10; i++ {
		if err := queue.Enqueue(a.ID, fmt.Sprintf("v1.0.%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	rr := serveAdminAPIHertz(t, h, adminAPIRequestHertz(jwt, "POST", "/admin/api/v1/history/"+old+"/retry", ""))
	body := decodeAdminAPIResponseHertz[adminAPIErrorResponse](t, rr)
	if rr.Response.StatusCode() != http.StatusServiceUnavailable || body.Code != httpx.CodeQueueFull {
		t.Fatalf("retry over the quota: %d %s, want 503 queue_full", rr.Response.StatusCode(), rr.Response.Body())
	}
}
