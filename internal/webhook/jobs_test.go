package webhook

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/izzamoe/auto-deploy/internal/admission"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 A (FR-025, FR-026, SC-006, contracts/deploy-token-jobs.md §3-§4, §7, research R-A2):
// CI reads and waits for its own job with the webhook secret it already has. The answer
// never carries logs, errorMsg, env or host paths (DeployJobStatus additionalProperties
// false); another app's job and an unknown job are the same 404; an API token (adt_) is a
// 401; failed authentications share the /webhook failure window; a disabled app's secret
// is a 401; a wait holds at most the server cap and answers the non-terminal state with
// X-Wait-Timeout: true.

const jobsSpecPath = "../../api/admin-api.v1.openapi.yaml"

type jobsEnv struct {
	h      *server.Hertz
	apps   *store.AppStore
	q      *store.DeployQueue
	waiter *ops.JobWaiter
	appA   *store.App
	appB   *store.App
}

const (
	secretA = "Bearer synthetic-secret-app-a"
	secretB = "Bearer synthetic-secret-app-b"
)

func newJobsEnv(t *testing.T, hold time.Duration) *jobsEnv {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	q, err := store.NewDeployQueue(db, 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Migrate(); err != nil {
		t.Fatal(err)
	}
	apps, err := store.NewAppStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewAdminUserStore(db); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	a, err := apps.Create("alpha", strings.TrimPrefix(secretA, "Bearer "), "/opt/alpha/alpha", "alpha.service", "o/alpha", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	b, err := apps.Create("bravo", strings.TrimPrefix(secretB, "Bearer "), "/opt/bravo/bravo", "bravo.service", "o/bravo", "bravo")
	if err != nil {
		t.Fatal(err)
	}
	w := ops.NewJobWaiter(q, ops.WaitOptions{MaxHold: hold, PerCredential: 4, Global: 32})
	t.Cleanup(q.AddJobObserver(w))

	lim := Limits{Failures: auth.NewWindow(maxFailedAuthPerMinute, failedAuthWindow, time.Now)}
	h := server.New(server.WithHostPorts("127.0.0.1:0"))
	h.Use(httpx.RequestID())
	h.POST("/webhook", HandlerWithLimits(admission.NewAdmissionService(apps, q), lim))
	get, wait := JobHandlers(JobsConfig{Apps: apps, Jobs: q, Waiter: w, Limits: lim})
	h.GET("/deploy/v1/jobs/:jobId", get)
	h.GET("/deploy/v1/jobs/:jobId/wait", wait)
	return &jobsEnv{h: h, apps: apps, q: q, waiter: w, appA: a, appB: b}
}

func (e *jobsEnv) do(ctx context.Context, method, path, authHeader, body string) *app.RequestContext {
	c := app.NewContext(0)
	c.Request.SetRequestURI(path)
	c.Request.SetMethod(method)
	if authHeader != "" {
		c.Request.Header.Set("Authorization", authHeader)
	}
	if body != "" {
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.SetBodyString(body)
	}
	e.h.ServeHTTP(ctx, c)
	return c
}

func (e *jobsEnv) get(path, authHeader string) *app.RequestContext {
	return e.do(context.Background(), http.MethodGet, path, authHeader, "")
}

// queue posts the webhook for tag with the app's secret and returns the job id.
func (e *jobsEnv) queue(t *testing.T, authHeader, tag string) string {
	t.Helper()
	c := e.do(context.Background(), http.MethodPost, "/webhook", authHeader, `{"tag":"`+tag+`"}`)
	var b struct {
		JobID string `json:"jobId"`
	}
	if err := json.Unmarshal(c.Response.Body(), &b); err != nil || c.Response.StatusCode() != http.StatusAccepted || b.JobID == "" {
		t.Fatalf("webhook: %d %s", c.Response.StatusCode(), c.Response.Body())
	}
	return b.JobID
}

func jsonMap(t *testing.T, c *app.RequestContext) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(c.Response.Body(), &m); err != nil {
		t.Fatalf("not JSON: %d %s", c.Response.StatusCode(), c.Response.Body())
	}
	return m
}

func TestDeployTokenJobs_GetOwnJob(t *testing.T) {
	e := newJobsEnv(t, time.Second)
	id := e.queue(t, secretA, "v1.2.3")
	c := e.get("/deploy/v1/jobs/"+id, secretA)
	if c.Response.StatusCode() != http.StatusOK {
		t.Fatalf("own job: %d %s", c.Response.StatusCode(), c.Response.Body())
	}
	m := jsonMap(t, c)
	if m["jobId"] != id || m["appName"] != "alpha" || m["tag"] != "v1.2.3" || m["trigger"] != "webhook" ||
		m["status"] != "pending" || m["terminal"] != false || m["rolledBack"] != false {
		t.Fatalf("own job body: %s", c.Response.Body())
	}
	if s, _ := m["createdAt"].(string); s == "" {
		t.Errorf("createdAt missing: %s", c.Response.Body())
	} else if _, err := time.Parse(time.RFC3339, s); err != nil {
		t.Errorf("createdAt %q is not RFC 3339: %v", s, err)
	}
}

func TestDeployTokenJobs_ForeignJob404(t *testing.T) {
	e := newJobsEnv(t, time.Second)
	idB := e.queue(t, secretB, "v1.0.0")
	foreign := e.get("/deploy/v1/jobs/"+idB, secretA)
	unknown := e.get("/deploy/v1/jobs/0123456789abcdef0123456789abcdef", secretA)
	for name, c := range map[string]*app.RequestContext{"job of another app": foreign, "unknown job": unknown} {
		m := jsonMap(t, c)
		if c.Response.StatusCode() != http.StatusNotFound || m["code"] != httpx.CodeNotFound {
			t.Errorf("%s: %d %s, want 404 not_found", name, c.Response.StatusCode(), c.Response.Body())
		}
	}
	// Anti-enumeration: both answers are identical apart from the request id.
	strip := func(c *app.RequestContext) string {
		m := jsonMap(t, c)
		delete(m, "requestId")
		b, _ := json.Marshal(m)
		return string(b)
	}
	if strip(foreign) != strip(unknown) {
		t.Errorf("foreign and unknown job answers differ: %s vs %s", foreign.Response.Body(), unknown.Response.Body())
	}
	for _, p := range []string{"/deploy/v1/jobs/" + idB + "/wait?timeout=1"} {
		if c := e.get(p, secretA); c.Response.StatusCode() != http.StatusNotFound {
			t.Errorf("wait on another app's job: %d %s, want 404", c.Response.StatusCode(), c.Response.Body())
		}
	}
}

func TestDeployTokenJobs_AdtToken401(t *testing.T) {
	e := newJobsEnv(t, time.Second)
	id := e.queue(t, secretA, "v1.0.0")
	for name, h := range map[string]string{
		"API token":       "Bearer adt_syntheticsyntheticsyntheticsynthetic",
		"no bearer":       "",
		"basic auth":      "Basic YWRtaW46eA==",
		"wrong secret":    "Bearer not-the-secret",
		"secret no space": "Bearersynthetic-secret-app-a",
	} {
		for _, p := range []string{"/deploy/v1/jobs/" + id, "/deploy/v1/jobs/" + id + "/wait?timeout=1"} {
			c := e.get(p, h)
			if m := jsonMap(t, c); c.Response.StatusCode() != http.StatusUnauthorized || m["code"] != httpx.CodeUnauthorized {
				t.Errorf("%s on %s: %d %s, want 401 unauthorized", name, p, c.Response.StatusCode(), c.Response.Body())
			}
		}
	}
	// A credential in the query string is never read.
	if c := e.get("/deploy/v1/jobs/"+id+"?token=synthetic-secret-app-a", ""); c.Response.StatusCode() != http.StatusUnauthorized {
		t.Errorf("secret in the query string: %d, want 401", c.Response.StatusCode())
	}
}

func TestDeployTokenJobs_NoLogFields(t *testing.T) {
	e := newJobsEnv(t, time.Second)
	id := e.queue(t, secretA, "v1.0.0")
	if _, _, err := e.q.DequeueNext(e.appA.ID); err != nil {
		t.Fatal(err)
	}
	const leak = "LOGLINE-/opt/alpha/alpha-ENV=synthetic"
	if _, err := e.q.MarkTerminal(store.TerminalUpdate{ID: id, Status: "failed", ErrorMsg: leak, FailureCode: "health_crashloop",
		PhaseAtEnd: "healthcheck", RolledBack: true, ArtifactSHA256: strings.Repeat("ab", 32), ArtifactVerified: true}); err != nil {
		t.Fatal(err)
	}

	doc, err := openapi3.NewLoader().LoadFromFile(jobsSpecPath)
	if err != nil {
		t.Fatal(err)
	}
	ref := doc.Components.Schemas["DeployJobStatus"]
	if ref == nil || ref.Value == nil {
		t.Fatal("api/admin-api.v1.openapi.yaml has no DeployJobStatus schema")
	}
	if ap := ref.Value.AdditionalProperties.Has; ap == nil || *ap {
		t.Fatal("DeployJobStatus must declare additionalProperties: false")
	}
	for _, p := range []string{"/deploy/v1/jobs/" + id, "/deploy/v1/jobs/" + id + "/wait?timeout=5"} {
		c := e.get(p, secretA)
		if c.Response.StatusCode() != http.StatusOK {
			t.Fatalf("%s: %d %s", p, c.Response.StatusCode(), c.Response.Body())
		}
		if strings.Contains(string(c.Response.Body()), "LOGLINE") || strings.Contains(string(c.Response.Body()), "/opt/alpha") {
			t.Errorf("%s leaks the error message or a host path: %s", p, c.Response.Body())
		}
		var v any
		_ = json.Unmarshal(c.Response.Body(), &v)
		if err := ref.Value.VisitJSON(v); err != nil {
			t.Errorf("%s does not match DeployJobStatus: %v\n%s", p, err, c.Response.Body())
		}
		m := jsonMap(t, c)
		if m["status"] != "failed" || m["terminal"] != true || m["failureCode"] != "health_crashloop" || m["phase"] != "healthcheck" ||
			m["rolledBack"] != true || m["artifactSha256"] != strings.Repeat("ab", 32) {
			t.Errorf("%s terminal fields: %s", p, c.Response.Body())
		}
		if s, _ := m["finishedAt"].(string); s == "" {
			t.Errorf("%s finishedAt missing: %s", p, c.Response.Body())
		}
	}
}

func TestDeployTokenJobs_WaitTerminal(t *testing.T) {
	e := newJobsEnv(t, 10*time.Second)
	id := e.queue(t, secretA, "v1.0.0")
	if _, _, err := e.q.DequeueNext(e.appA.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan *app.RequestContext, 1)
	go func() { done <- e.get("/deploy/v1/jobs/"+id+"/wait?timeout=600", secretA) }()
	deadline := time.Now().Add(5 * time.Second)
	for e.waiter.Active() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	ended := time.Now()
	if _, err := e.q.MarkTerminal(store.TerminalUpdate{ID: id, Status: "succeeded", PhaseAtEnd: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	select {
	case c := <-done:
		if took := time.Since(ended); took > time.Second {
			t.Errorf("wait returned %v after the terminal row, want < 1 s", took)
		}
		m := jsonMap(t, c)
		if c.Response.StatusCode() != http.StatusOK || m["status"] != "succeeded" || m["terminal"] != true {
			t.Fatalf("wait: %d %s", c.Response.StatusCode(), c.Response.Body())
		}
		if got := string(c.Response.Header.Peek("X-Wait-Timeout")); got != "false" {
			t.Errorf("X-Wait-Timeout = %q, want false", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wait did not return after the job ended")
	}
}

func TestDeployTokenJobs_WaitTimeoutHeader(t *testing.T) {
	e := newJobsEnv(t, 300*time.Millisecond)
	id := e.queue(t, secretA, "v1.0.0")
	start := time.Now()
	c := e.get("/deploy/v1/jobs/"+id+"/wait?timeout=600", secretA)
	held := time.Since(start)
	m := jsonMap(t, c)
	if c.Response.StatusCode() != http.StatusOK || m["terminal"] != false || m["status"] != "pending" {
		t.Fatalf("wait past the hold cap: %d %s, want 200 with the non-terminal state", c.Response.StatusCode(), c.Response.Body())
	}
	if got := string(c.Response.Header.Peek("X-Wait-Timeout")); got != "true" {
		t.Errorf("X-Wait-Timeout = %q, want true", got)
	}
	if held < 200*time.Millisecond || held > 3*time.Second {
		t.Errorf("held %v, want about the 300 ms server cap", held)
	}
	// timeout is 1..600 seconds; anything else is 400 validation_failed.
	for _, q := range []string{"0", "601", "-1", "abc", "1.5"} {
		c := e.get("/deploy/v1/jobs/"+id+"/wait?timeout="+q, secretA)
		if m := jsonMap(t, c); c.Response.StatusCode() != http.StatusBadRequest || m["code"] != httpx.CodeValidationFailed {
			t.Errorf("timeout=%s: %d %s, want 400 validation_failed", q, c.Response.StatusCode(), c.Response.Body())
		}
	}
	// The fifth concurrent wait of one credential is 429 with Retry-After: 5.
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.do(ctx, http.MethodGet, "/deploy/v1/jobs/"+id+"/wait?timeout=600", secretA, "")
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for e.waiter.Active() < 4 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	fifth := e.get("/deploy/v1/jobs/"+id+"/wait?timeout=600", secretA)
	cancel()
	wg.Wait()
	if m := jsonMap(t, fifth); fifth.Response.StatusCode() != http.StatusTooManyRequests || m["code"] != httpx.CodeRateLimited ||
		string(fifth.Response.Header.Peek("Retry-After")) != "5" {
		t.Errorf("fifth concurrent wait: %d %s Retry-After=%q, want 429 rate_limited, Retry-After 5",
			fifth.Response.StatusCode(), fifth.Response.Body(), fifth.Response.Header.Peek("Retry-After"))
	}
}

func TestDeployTokenJobs_SharedFailedAuthLimit(t *testing.T) {
	e := newJobsEnv(t, time.Second)
	// Failures on /webhook and /deploy/v1 count in one window per client IP.
	for i := 0; i < maxFailedAuthPerMinute/2; i++ {
		if c := e.do(context.Background(), http.MethodPost, "/webhook", "Bearer wrong", `{"tag":"v1"}`); c.Response.StatusCode() != http.StatusUnauthorized {
			t.Fatalf("webhook failure %d: %d", i, c.Response.StatusCode())
		}
	}
	for i := maxFailedAuthPerMinute / 2; i < maxFailedAuthPerMinute; i++ {
		if c := e.get("/deploy/v1/jobs/x", "Bearer wrong"); c.Response.StatusCode() != http.StatusUnauthorized {
			t.Fatalf("jobs failure %d: %d %s", i, c.Response.StatusCode(), c.Response.Body())
		}
	}
	for name, c := range map[string]*app.RequestContext{
		"jobs":    e.get("/deploy/v1/jobs/x", "Bearer wrong"),
		"wait":    e.get("/deploy/v1/jobs/x/wait", "Bearer wrong"),
		"webhook": e.do(context.Background(), http.MethodPost, "/webhook", "Bearer wrong", `{"tag":"v1"}`),
	} {
		if m := jsonMap(t, c); c.Response.StatusCode() != http.StatusTooManyRequests || m["code"] != httpx.CodeRateLimited || len(c.Response.Header.Peek("Retry-After")) == 0 {
			t.Errorf("%s after %d shared failures: %d %s, want 429 rate_limited with Retry-After", name, maxFailedAuthPerMinute, c.Response.StatusCode(), c.Response.Body())
		}
	}
}

func TestDeployTokenJobs_DisabledApp401(t *testing.T) {
	e := newJobsEnv(t, time.Second)
	id := e.queue(t, secretA, "v1.0.0")
	if err := e.apps.SetEnabled(e.appA.ID, false); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/deploy/v1/jobs/" + id, "/deploy/v1/jobs/" + id + "/wait?timeout=1"} {
		if c := e.get(p, secretA); c.Response.StatusCode() != http.StatusUnauthorized {
			t.Errorf("disabled app on %s: %d %s, want 401", p, c.Response.StatusCode(), c.Response.Body())
		}
	}
}
