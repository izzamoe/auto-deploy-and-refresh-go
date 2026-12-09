package admin

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 A (FR-024, FR-026, FR-027): GET /admin/api/v1/jobs/{jobId} returns one job with its
// terminal fields (errorMsg redacted, untrusted text); /wait long-polls until the job ends
// or the server hold cap, X-Wait-Timeout telling which. A job of another app is 404 for a
// scoped token (exactly like an unknown job); both need apps:read.

const syntheticGitHubToken = "ghp_SYNTHETIC0123456789abcdefghijABCDEFGH"

type jobsAPIEnv struct {
	*scopedEnv
	waiter *ops.JobWaiter
}

func newJobsAPIEnv(t *testing.T, hold time.Duration) *jobsAPIEnv {
	t.Helper()
	e := newScopedEnv(t)
	w := ops.NewJobWaiter(e.queue, ops.WaitOptions{MaxHold: hold, PerCredential: 4, Global: 32})
	t.Cleanup(e.queue.AddJobObserver(w))
	RegisterJobRoutesHertz(e.h, NewJobsHandler(e.apps, e.queue, w), e.mw)
	return &jobsAPIEnv{scopedEnv: e, waiter: w}
}

// running enqueues and dequeues tag for appID.
func (e *jobsAPIEnv) running(t *testing.T, appID, tag string) string {
	t.Helper()
	id := e.job(t, appID, tag, false)
	got, _, err := e.queue.DequeueNext(appID)
	mutevMust(t, err)
	if got != id {
		t.Fatalf("dequeued %s, want %s", got, id)
	}
	return id
}

func (e *jobsAPIEnv) getRaw(path, bearer string) (int, http.Header, []byte) {
	hdr := ut.Header{Key: "Cookie", Value: e.cookie}
	if bearer != "" {
		hdr = ut.Header{Key: "Authorization", Value: bearer}
	}
	r := ut.PerformRequest(e.h.Engine, "GET", path, nil, hdr).Result()
	h := http.Header{}
	r.Header.VisitAll(func(k, v []byte) { h.Add(string(k), string(v)) })
	return r.StatusCode(), h, append([]byte(nil), r.Body()...)
}

func TestJobsAPI_GetDetail(t *testing.T) {
	e := newJobsAPIEnv(t, time.Second)
	a := e.app(t, "alpha")
	id := e.running(t, a, "v1.2.3")
	if _, err := e.queue.MarkTerminal(store.TerminalUpdate{ID: id, Status: "failed", ErrorMsg: "download failed with " + syntheticGitHubToken,
		FailureCode: "download_failed", PhaseAtEnd: "downloading", RolledBack: true, ArtifactSHA256: strings.Repeat("cd", 32)}); err != nil {
		t.Fatal(err)
	}
	status, _, body := e.getRaw("/admin/api/v1/jobs/"+id, "")
	if status != http.StatusOK {
		t.Fatalf("job detail: %d %s", status, body)
	}
	if strings.Contains(string(body), syntheticGitHubToken) {
		t.Errorf("errorMsg is not redacted: %s", body)
	}
	var m map[string]any
	mutevMust(t, json.Unmarshal(body, &m))
	if m["jobId"] != id || m["appId"] != a || m["appName"] != "alpha" || m["tag"] != "v1.2.3" || m["status"] != "failed" ||
		m["terminal"] != true || m["trigger"] != "webhook" || m["rolledBack"] != true || m["failureCode"] != "download_failed" ||
		m["phase"] != "downloading" || m["artifactSha256"] != strings.Repeat("cd", 32) {
		t.Fatalf("job detail body: %s", body)
	}
	if msg, _ := m["errorMsg"].(string); !strings.Contains(msg, "download failed with") {
		t.Errorf("errorMsg = %q", msg)
	}
	for _, k := range []string{"createdAt", "startedAt", "finishedAt"} {
		if s, _ := m[k].(string); s == "" {
			t.Errorf("%s missing: %s", k, body)
		} else if _, err := time.Parse(time.RFC3339, s); err != nil {
			t.Errorf("%s %q is not RFC 3339", k, s)
		}
	}
	if _, ok := m["durationMs"].(float64); !ok {
		t.Errorf("durationMs missing for an ended job: %s", body)
	}

	// The body matches the JobDetail schema of the contract.
	doc, err := openapi3.NewLoader().LoadFromFile(contractSpecPath)
	mutevMust(t, err)
	ref := doc.Components.Schemas["JobDetail"]
	if ref == nil || ref.Value == nil {
		t.Fatal("api/admin-api.v1.openapi.yaml has no JobDetail schema")
	}
	var v any
	mutevMust(t, json.Unmarshal(body, &v))
	if err := ref.Value.VisitJSON(v); err != nil {
		t.Errorf("job detail does not match JobDetail: %v", err)
	}
}

func TestJobsAPI_NotFoundAndForeignApp(t *testing.T) {
	e := newJobsAPIEnv(t, time.Second)
	a, b := e.app(t, "alpha"), e.app(t, "bravo")
	jobB := e.job(t, b, "v1.0.0", false)
	tokA := e.token(t, []string{"apps:read"}, []string{a})
	for _, p := range []string{"/admin/api/v1/jobs/0123456789abcdef0123456789abcdef", "/admin/api/v1/jobs/0123456789abcdef0123456789abcdef/wait?timeout=1"} {
		if st, body := e.get(t, p, ""); st != http.StatusNotFound || body["code"] != httpx.CodeNotFound {
			t.Errorf("session, unknown job %s: %d %v, want 404 not_found", p, st, body)
		}
	}
	for _, p := range []string{"/admin/api/v1/jobs/" + jobB, "/admin/api/v1/jobs/" + jobB + "/wait?timeout=1"} {
		if st, body := e.get(t, p, tokA); st != http.StatusNotFound || body["code"] != httpx.CodeNotFound {
			t.Errorf("token of app A, job of app B %s: %d %v, want 404", p, st, body)
		}
	}
	jobA := e.job(t, a, "v1.0.0", false)
	if st, body := e.get(t, "/admin/api/v1/jobs/"+jobA, tokA); st != http.StatusOK || body["jobId"] != jobA {
		t.Errorf("token of app A, own job: %d %v", st, body)
	}
	// apps:read is required (a logs:read token is refused).
	logsOnly := e.token(t, []string{"logs:read"}, []string{a})
	for _, p := range []string{"/admin/api/v1/jobs/" + jobA, "/admin/api/v1/jobs/" + jobA + "/wait?timeout=1"} {
		if st, body := e.get(t, p, logsOnly); st != http.StatusForbidden || body["code"] != httpx.CodeInsufficientScope {
			t.Errorf("logs:read token on %s: %d %v, want 403 insufficient_scope", p, st, body)
		}
	}
}

func TestJobsAPI_WaitTerminal(t *testing.T) {
	e := newJobsAPIEnv(t, 10*time.Second)
	a := e.app(t, "alpha")
	id := e.running(t, a, "v1.0.0")
	type res struct {
		status int
		hdr    http.Header
		body   []byte
	}
	done := make(chan res, 1)
	go func() {
		st, h, b := e.getRaw("/admin/api/v1/jobs/"+id+"/wait?timeout=600", "")
		done <- res{st, h, b}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for e.waiter.Active() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	ended := time.Now()
	if _, err := e.queue.MarkTerminal(store.TerminalUpdate{ID: id, Status: "succeeded", PhaseAtEnd: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if took := time.Since(ended); took > time.Second {
			t.Errorf("wait returned %v after the terminal row, want < 1 s", took)
		}
		var m map[string]any
		_ = json.Unmarshal(r.body, &m)
		if r.status != http.StatusOK || m["status"] != "succeeded" || m["terminal"] != true || r.hdr.Get("X-Wait-Timeout") != "false" {
			t.Fatalf("wait: %d %s X-Wait-Timeout=%q", r.status, r.body, r.hdr.Get("X-Wait-Timeout"))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wait did not return after the job ended")
	}
}

func TestJobsAPI_WaitTimeoutAndValidation(t *testing.T) {
	e := newJobsAPIEnv(t, 300*time.Millisecond)
	a := e.app(t, "alpha")
	id := e.running(t, a, "v1.0.0")
	start := time.Now()
	st, hdr, body := e.getRaw("/admin/api/v1/jobs/"+id+"/wait", "")
	held := time.Since(start)
	var m map[string]any
	_ = json.Unmarshal(body, &m)
	if st != http.StatusOK || m["status"] != "in_progress" || m["terminal"] != false || hdr.Get("X-Wait-Timeout") != "true" {
		t.Fatalf("wait past the hold cap: %d %s X-Wait-Timeout=%q", st, body, hdr.Get("X-Wait-Timeout"))
	}
	if held < 200*time.Millisecond || held > 3*time.Second {
		t.Errorf("held %v, want about the 300 ms server cap", held)
	}
	for _, q := range []string{"0", "601", "abc"} {
		if st, body := e.get(t, "/admin/api/v1/jobs/"+id+"/wait?timeout="+q, ""); st != http.StatusBadRequest || body["code"] != httpx.CodeValidationFailed {
			t.Errorf("timeout=%s: %d %v, want 400 validation_failed", q, st, body)
		}
	}
	// An ended job answers at once.
	if _, err := e.queue.MarkTerminal(store.TerminalUpdate{ID: id, Status: "failed", FailureCode: "health_timeout"}); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	st, hdr, body = e.getRaw("/admin/api/v1/jobs/"+id+"/wait?timeout=600", "")
	if st != http.StatusOK || hdr.Get("X-Wait-Timeout") != "false" || time.Since(start) > 200*time.Millisecond {
		t.Errorf("wait on an ended job: %d %s after %v", st, body, time.Since(start))
	}
}
