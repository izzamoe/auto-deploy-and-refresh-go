package webhook

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/izzamoe/auto-deploy/internal/httpx"
)

// serveWith runs one request through handler h (kept across calls: its limiter counts).
func serveWith(t *testing.T, h app.HandlerFunc, authHeader, body string) *app.RequestContext {
	t.Helper()
	srv := server.New(server.WithHostPorts("127.0.0.1:0"))
	srv.Use(httpx.RequestID())
	srv.POST("/webhook", h)
	c := app.NewContext(0)
	c.Request.SetRequestURI("/webhook")
	c.Request.SetMethod(http.MethodPost)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("Authorization", authHeader)
	c.Request.SetBodyString(body)
	srv.ServeHTTP(context.Background(), c)
	return c
}

// 003 A (FR-023, FR-029b, NC-32, research R-B5): the webhook answer carries the job handle
// (additive: the v1 fields are unchanged), a duplicate carries the active job, and the
// secret is checked BEFORE the body is parsed, so a wrong secret with a broken body is an
// authentication failure that counts toward the rate limit.

type webhookJobBody struct {
	Status    string `json:"status"`
	Tag       string `json:"tag"`
	JobID     string `json:"jobId"`
	StatusURL string `json:"statusUrl"`
	WaitURL   string `json:"waitUrl"`
}

func TestWebhook_QueuedIncludesJobID(t *testing.T) {
	adm, _, q, auth := realAdmitter(t, 10)
	c := serve(t, adm, auth, `{"tag":"v1.2.3"}`)
	var b webhookJobBody
	if err := json.Unmarshal(c.Response.Body(), &b); err != nil || c.Response.StatusCode() != http.StatusAccepted {
		t.Fatalf("queued: %d %s", c.Response.StatusCode(), c.Response.Body())
	}
	job, err := q.GetJob(b.JobID)
	if err != nil || job.Tag != "v1.2.3" {
		t.Fatalf("jobId %q does not name the queued job: %v %+v", b.JobID, err, job)
	}
	if b.StatusURL != "/deploy/v1/jobs/"+b.JobID || b.WaitURL != "/deploy/v1/jobs/"+b.JobID+"/wait" {
		t.Errorf("urls = %q %q", b.StatusURL, b.WaitURL)
	}
}

func TestWebhook_DuplicateIncludesActiveJobID(t *testing.T) {
	adm, _, _, auth := realAdmitter(t, 10)
	var first, dup webhookJobBody
	_ = json.Unmarshal(serve(t, adm, auth, `{"tag":"v1.2.3"}`).Response.Body(), &first)
	c := serve(t, adm, auth, `{"tag":"v1.2.3"}`)
	_ = json.Unmarshal(c.Response.Body(), &dup)
	if c.Response.StatusCode() != http.StatusOK || dup.Status != "duplicate" || dup.JobID == "" || dup.JobID != first.JobID || dup.WaitURL == "" {
		t.Fatalf("duplicate: %d %s, want 200 with the active job %s", c.Response.StatusCode(), c.Response.Body(), first.JobID)
	}
}

func TestWebhook_BadSecretMalformedBodyCountsAsAuthFailure(t *testing.T) {
	adm, _, _, _ := realAdmitter(t, 10)
	h := HandlerWithLimits(adm, Limits{})
	var last int
	for i := 0; i <= maxFailedAuthPerMinute; i++ {
		c := serveWith(t, h, "Bearer wrong-secret", `{`)
		last = c.Response.StatusCode()
		if i < maxFailedAuthPerMinute && last != http.StatusUnauthorized {
			t.Fatalf("attempt %d with a wrong secret and a broken body: %d %s, want 401", i+1, last, c.Response.Body())
		}
	}
	if last != http.StatusTooManyRequests {
		t.Errorf("failed attempt past the limit: %d, want 429 (they count toward the limit)", last)
	}
}
