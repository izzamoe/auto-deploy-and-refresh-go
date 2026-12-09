package admin

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 G (FR-060, FR-040): POST /feedback leaves a note for the owner (any valid credential, once per
// requestId, 10 an hour per token); GET /apps/{id}/diagnose explains a failed deploy from the fixed table.

func (e *scopedEnv) call(t *testing.T, method, path, bearer, body string) (int, map[string]any) {
	t.Helper()
	hdr := []ut.Header{{Key: "Content-Type", Value: "application/json"}}
	if bearer != "" {
		hdr = append(hdr, ut.Header{Key: "Authorization", Value: bearer})
	} else {
		hdr = append(hdr, ut.Header{Key: "Cookie", Value: e.cookie}, ut.Header{Key: "X-Admin-Request", Value: "true"}, ut.Header{Key: "Sec-Fetch-Site", Value: "same-origin"})
	}
	var b *ut.Body
	if body != "" {
		b = &ut.Body{Body: strings.NewReader(body), Len: -1}
	}
	r := ut.PerformRequest(e.h.Engine, method, "http://app.test"+path, b, hdr...).Result()
	return r.StatusCode(), rbDecode(r.Body())
}

func feedbackEnv(t *testing.T) (*scopedEnv, *store.AuditStore) {
	t.Helper()
	e := newScopedEnv(t)
	audit, err := store.NewAuditStore(e.db)
	mutevMust(t, err)
	t.Cleanup(auth.SetAuditSink(audit))
	e.api.SetFeedback(store.NewFeedbackStore(e.db))
	return e, audit
}

func TestFeedback_HTTPStoresOncePerRequestID(t *testing.T) {
	e, _ := feedbackEnv(t)
	a := e.app(t, "alpha")
	tok := e.token(t, []string{auth.ScopeAppsRead}, []string{a})
	st, out := e.call(t, "POST", "/admin/api/v1/feedback", tok, `{"text":"the hint of health_timeout is vague","requestId":"r-1"}`)
	if st != http.StatusCreated || out["feedbackId"] == nil {
		t.Fatalf("%d %v, want 201 with feedbackId", st, out)
	}
	first := fmt.Sprint(out["feedbackId"])
	st, out = e.call(t, "POST", "/admin/api/v1/feedback", tok, `{"text":"another text","requestId":"r-1"}`)
	if st != http.StatusOK || fmt.Sprint(out["feedbackId"]) != first {
		t.Errorf("a repeat of the requestId: %d %v, want 200 with the first id %s", st, out, first)
	}
}

func TestFeedback_HTTPRateLimitedPerToken(t *testing.T) {
	e, _ := feedbackEnv(t)
	a := e.app(t, "alpha")
	tok := e.token(t, []string{auth.ScopeAppsRead}, []string{a})
	for i := 0; i < store.FeedbackPerHour; i++ {
		if st, out := e.call(t, "POST", "/admin/api/v1/feedback", tok, `{"text":"note"}`); st != http.StatusCreated {
			t.Fatalf("note %d: %d %v", i, st, out)
		}
	}
	st, out := e.call(t, "POST", "/admin/api/v1/feedback", tok, `{"text":"one too many"}`)
	if st != http.StatusTooManyRequests || out["code"] != "rate_limited" {
		t.Errorf("%d %v, want 429 rate_limited", st, out)
	}
	other := e.token(t, []string{auth.ScopeAppsRead}, []string{a})
	if st, _ := e.call(t, "POST", "/admin/api/v1/feedback", other, `{"text":"another token"}`); st != http.StatusCreated {
		t.Errorf("the limit is per token: %d", st)
	}
}

func TestFeedback_HTTPStrictBody(t *testing.T) {
	e, _ := feedbackEnv(t)
	a := e.app(t, "alpha")
	tok := e.token(t, []string{auth.ScopeAppsRead}, []string{a})
	for name, body := range map[string]string{
		"empty text":     `{"text":""}`,
		"missing text":   `{}`,
		"unknown field":  `{"text":"x","app":"alpha"}`,
		"too long":       `{"text":"` + strings.Repeat("x", 4001) + `"}`,
		"bad request id": `{"text":"x","requestId":"has spaces"}`,
		"not json":       `{text`,
	} {
		if st, out := e.call(t, "POST", "/admin/api/v1/feedback", tok, body); st != http.StatusBadRequest {
			t.Errorf("%s: %d %v, want 400", name, st, out)
		}
	}
}

func TestFeedback_HTTPAuditedWithoutTheText(t *testing.T) {
	e, audit := feedbackEnv(t)
	a := e.app(t, "alpha")
	tok := e.token(t, []string{auth.ScopeAppsRead}, []string{a})
	if st, out := e.call(t, "POST", "/admin/api/v1/feedback", tok, `{"text":"private words the owner reads in the dashboard"}`); st != http.StatusCreated {
		t.Fatalf("%d %v", st, out)
	}
	rows, _, err := audit.List(store.AuditFilter{Event: auth.EventFeedbackSubmitted}, 0, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("%d audit rows (err %v), want 1", len(rows), err)
	}
	if rows[0].TokenID == "" || rows[0].Outcome != store.AuditOK {
		t.Errorf("row = %+v, want the token as the actor and outcome ok", rows[0])
	}
	if strings.Contains(rows[0].ParamsJSON, "private words") {
		t.Errorf("the note text is in the audit row: %s", rows[0].ParamsJSON)
	}
}

func TestFeedback_HTTPSessionAndAuthRules(t *testing.T) {
	e, _ := feedbackEnv(t)
	if st, out := e.call(t, "POST", "/admin/api/v1/feedback", "", `{"text":"from the owner"}`); st != http.StatusCreated {
		t.Errorf("session: %d %v", st, out)
	}
	if st, _ := e.call(t, "POST", "/admin/api/v1/feedback", "Bearer nope", `{"text":"x"}`); st != http.StatusUnauthorized {
		t.Errorf("bad token: %d, want 401", st)
	}
}

func TestFeedback_HTTPNotAvailableWithoutTheStore(t *testing.T) {
	e := newScopedEnv(t)
	if st, _ := e.call(t, "POST", "/admin/api/v1/feedback", "", `{"text":"x"}`); st != http.StatusNotImplemented {
		t.Errorf("%d, want 501", st)
	}
}

func diagnoseEnv(t *testing.T) (*scopedEnv, string, string) {
	t.Helper()
	e := newScopedEnv(t)
	a := e.app(t, "alpha")
	b := e.app(t, "beta")
	e.api.SetDiagnose(ops.NewDiagnose(ops.DiagnoseConfig{
		Apps: e.apps, Jobs: e.queue,
		Log: func(store.App, string, int) (string, error) { return "boom line one\nboom line two\n", nil },
	}))
	failJob := func(appID, tag, code string) string {
		mutevMust(t, e.queue.Enqueue(appID, tag))
		id := dequeueJob(t, e.queue, appID, tag)
		_, err := e.queue.MarkTerminal(store.TerminalUpdate{ID: id, Status: "failed", FailureCode: code, PhaseAtEnd: "healthcheck", RolledBack: true})
		mutevMust(t, err)
		return id
	}
	failJob(a, "v1.0.0", "health_timeout")
	failJob(b, "v1.0.0", "restart_failed")
	return e, a, b
}

func TestDiagnose_HTTPExplainsTheLastFailedDeploy(t *testing.T) {
	e, a, _ := diagnoseEnv(t)
	tok := e.token(t, []string{auth.ScopeAppsRead}, []string{a})
	st, out := e.call(t, "GET", "/admin/api/v1/apps/"+a+"/diagnose", tok, "")
	if st != http.StatusOK || out["failureCode"] != "health_timeout" {
		t.Fatalf("%d %v", st, out)
	}
	if out["cause"] == "" || out["steps"] == nil || out["rolledBack"] != true {
		t.Errorf("answer = %v", out)
	}
	if _, has := out["untrustedLog"]; has {
		t.Error("the log came back to a token without logs:read")
	}
}

func TestDiagnose_HTTPLogOnlyWithLogsRead(t *testing.T) {
	e, a, _ := diagnoseEnv(t)
	tok := e.token(t, []string{auth.ScopeAppsRead, auth.ScopeLogsRead}, []string{a})
	st, out := e.call(t, "GET", "/admin/api/v1/apps/"+a+"/diagnose", tok, "")
	if st != http.StatusOK {
		t.Fatalf("%d %v", st, out)
	}
	lines, _ := out["untrustedLog"].([]any)
	if len(lines) != 2 {
		t.Errorf("untrustedLog = %v", out["untrustedLog"])
	}
	if st, out := e.call(t, "GET", "/admin/api/v1/apps/"+a+"/diagnose", "", ""); st != http.StatusOK || out["untrustedLog"] == nil {
		t.Errorf("a session reads logs: %d %v", st, out)
	}
}

func TestDiagnose_HTTPScopeGrantAndJobRules(t *testing.T) {
	e, a, b := diagnoseEnv(t)
	tok := e.token(t, []string{auth.ScopeAppsRead}, []string{a})
	if st, _ := e.call(t, "GET", "/admin/api/v1/apps/"+b+"/diagnose", tok, ""); st != http.StatusNotFound {
		t.Errorf("an app outside the grant: %d, want 404", st)
	}
	noScope := e.token(t, []string{auth.ScopeDeploy}, []string{a})
	if st, _ := e.call(t, "GET", "/admin/api/v1/apps/"+a+"/diagnose", noScope, ""); st != http.StatusForbidden {
		t.Errorf("a token without apps:read: %d, want 403", st)
	}
	jobs, _ := e.queue.ListHistory(b, 5)
	if len(jobs) == 0 {
		t.Fatal("no job of the other app")
	}
	if st, _ := e.call(t, "GET", "/admin/api/v1/apps/"+a+"/diagnose?jobId="+jobs[0].ID, tok, ""); st != http.StatusNotFound {
		t.Errorf("a job of another app through this app's route: %d, want 404", st)
	}
	jobsA, _ := e.queue.ListHistory(a, 5)
	if st, out := e.call(t, "GET", "/admin/api/v1/apps/"+a+"/diagnose?jobId="+jobsA[0].ID, tok, ""); st != http.StatusOK || out["jobId"] != jobsA[0].ID {
		t.Errorf("the job of this app: %d %v", st, out)
	}
	if st, _ := e.call(t, "GET", "/admin/api/v1/apps/nope/diagnose", "", ""); st != http.StatusNotFound {
		t.Errorf("an unknown app: %d, want 404", st)
	}
}

func TestDiagnose_HTTPNoFailedDeployIs404(t *testing.T) {
	e := newScopedEnv(t)
	a := e.app(t, "alpha")
	e.api.SetDiagnose(ops.NewDiagnose(ops.DiagnoseConfig{Apps: e.apps, Jobs: e.queue}))
	if st, out := e.call(t, "GET", "/admin/api/v1/apps/"+a+"/diagnose", "", ""); st != http.StatusNotFound {
		t.Errorf("%d %v, want 404", st, out)
	}
}

func TestDiagnose_HTTPNotAvailableWithoutTheService(t *testing.T) {
	e := newScopedEnv(t)
	a := e.app(t, "alpha")
	if st, _ := e.call(t, "GET", "/admin/api/v1/apps/"+a+"/diagnose", "", ""); st != http.StatusNotImplemented {
		t.Errorf("%d, want 501", st)
	}
}
