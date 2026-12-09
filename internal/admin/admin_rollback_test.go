package admin

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 H (FR-044, SC-009): POST /apps/{id}/rollback queues a job with trigger=rollback. It needs
// the deploy scope and the app grant, takes only {target, reason}, answers 202 with the job and
// where the data came from, 400 rollback_target_invalid for a tag that never succeeded, and
// honours Idempotency-Key.

func rbDecode(b []byte) map[string]any {
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

type httpCache struct{ hits map[string]string }

func (c httpCache) Open(appID, tag string) (string, string, bool, error) {
	if sha, ok := c.hits[tag]; ok {
		return "/cache/" + sha, sha, true, nil
	}
	return "", "", false, nil
}

func rollbackEnv(t *testing.T) (*scopedEnv, string, *store.AuditStore) {
	t.Helper()
	e := newScopedEnv(t)
	audit, err := store.NewAuditStore(e.db)
	mutevMust(t, err)
	t.Cleanup(auth.SetAuditSink(audit))
	e.api.SetRollback(ops.NewRollback(ops.RollbackConfig{Apps: e.apps, Queue: e.queue, Cache: httpCache{hits: map[string]string{"v1": "sha-v1"}}}))
	a := e.app(t, "alpha")
	for _, step := range []struct{ tag, sha string }{{"v1", "sha-v1"}, {"v2", "sha-v2"}} {
		mutevMust(t, e.queue.Enqueue(a, step.tag))
		var id string
		mutevMust(t, e.db.QueryRow(`SELECT id FROM deploy_jobs WHERE app_id = ? AND tag = ?`, a, step.tag).Scan(&id))
		_, _, err := e.queue.DequeueNext(a)
		mutevMust(t, err)
		_, err = e.queue.MarkTerminal(store.TerminalUpdate{ID: id, Status: "succeeded", ArtifactSHA256: step.sha, ArtifactVerified: true})
		mutevMust(t, err)
	}
	return e, a, audit
}

func (e *scopedEnv) postRollback(t *testing.T, appID, bearer, body string, extra ...ut.Header) (int, map[string]any) {
	t.Helper()
	hdr := []ut.Header{{Key: "Content-Type", Value: "application/json"}}
	if bearer != "" {
		hdr = append(hdr, ut.Header{Key: "Authorization", Value: bearer})
	} else {
		hdr = append(hdr, ut.Header{Key: "Cookie", Value: e.cookie}, ut.Header{Key: "X-Admin-Request", Value: "true"}, ut.Header{Key: "Sec-Fetch-Site", Value: "same-origin"})
	}
	hdr = append(hdr, extra...)
	r := ut.PerformRequest(e.h.Engine, "POST", "http://app.test/admin/api/v1/apps/"+appID+"/rollback",
		&ut.Body{Body: strings.NewReader(body), Len: -1}, hdr...).Result()
	return r.StatusCode(), rbDecode(r.Body())
}

func TestOps_Rollback_HTTPQueuesARollbackJob(t *testing.T) {
	e, a, audit := rollbackEnv(t)
	tok := e.token(t, []string{auth.ScopeDeploy}, []string{a})

	st, out := e.postRollback(t, a, tok, `{"target":"previous","reason":"v2 crashes on start"}`)
	if st != http.StatusAccepted || out["tag"] != "v1" || out["source"] != "cache" || out["status"] != "queued" {
		t.Fatalf("%d %v, want 202 for v1 from the cache", st, out)
	}
	id, _ := out["jobId"].(string)
	if id == "" || out["statusUrl"] != "/admin/api/v1/jobs/"+id || out["waitUrl"] != "/admin/api/v1/jobs/"+id+"/wait" {
		t.Errorf("job handle = %v", out)
	}
	if j, _ := e.queue.GetJob(id); j == nil || j.Trigger != "rollback" || j.Status != "pending" {
		t.Errorf("job = %+v, want a pending rollback job", j)
	}

	rows, _, _ := audit.List(store.AuditFilter{}, 0, 100)
	var found bool
	for _, r := range rows {
		if r.Event == "deploy.rollback_requested" {
			found = true
			if r.Outcome != store.AuditOK {
				t.Errorf("audit outcome = %q", r.Outcome)
			}
		}
		if r.Event == "deploy.manual" {
			t.Errorf("a rollback was audited as deploy.manual")
		}
	}
	if !found {
		t.Errorf("no deploy.rollback_requested audit row: %+v", rows)
	}
}

func TestOps_Rollback_HTTPSessionAndExplicitTag(t *testing.T) {
	e, a, _ := rollbackEnv(t)
	st, out := e.postRollback(t, a, "", `{"target":"v1","reason":"back to the known good release"}`)
	if st != http.StatusAccepted || out["tag"] != "v1" {
		t.Fatalf("session: %d %v", st, out)
	}
}

func TestOps_Rollback_HTTPTargetNeverSucceeded400(t *testing.T) {
	e, a, _ := rollbackEnv(t)
	tok := e.token(t, []string{auth.ScopeDeploy}, []string{a})
	for name, body := range map[string]string{
		"unknown tag":       `{"target":"v9","reason":"r"}`,
		"the installed tag": `{"target":"v2","reason":"r"}`,
	} {
		st, out := e.postRollback(t, a, tok, body)
		if st != http.StatusBadRequest || out["code"] != "rollback_target_invalid" {
			t.Errorf("%s: %d %v, want 400 rollback_target_invalid", name, st, out)
		}
	}
	if n, _ := e.queue.PendingCount(a); n != 0 {
		t.Errorf("refused rollbacks queued %d jobs", n)
	}
}

func TestOps_Rollback_HTTPValidation(t *testing.T) {
	e, a, _ := rollbackEnv(t)
	tok := e.token(t, []string{auth.ScopeDeploy}, []string{a})
	for name, body := range map[string]string{
		"no reason":     `{"target":"previous"}`,
		"blank reason":  `{"target":"previous","reason":"   "}`,
		"long reason":   `{"target":"previous","reason":"` + strings.Repeat("x", 501) + `"}`,
		"no target":     `{"reason":"r"}`,
		"bad tag":       `{"target":"a/../b","reason":"r"}`,
		"unknown field": `{"target":"previous","reason":"r","force":true}`,
		"not json":      `target=previous`,
	} {
		if st, out := e.postRollback(t, a, tok, body); st != http.StatusBadRequest {
			t.Errorf("%s: %d %v, want 400", name, st, out)
		}
	}
}

func TestOps_Rollback_HTTPScopeAndGrant(t *testing.T) {
	e, a, _ := rollbackEnv(t)
	b := e.app(t, "beta")
	readOnly := e.token(t, []string{auth.ScopeAppsRead}, []string{a})
	other := e.token(t, []string{auth.ScopeDeploy}, []string{b})

	if st, out := e.postRollback(t, a, readOnly, `{"target":"previous","reason":"r"}`); st != http.StatusForbidden || out["code"] != "insufficient_scope" {
		t.Errorf("token without deploy: %d %v", st, out)
	}
	if st, _ := e.postRollback(t, a, other, `{"target":"previous","reason":"r"}`); st != http.StatusNotFound {
		t.Errorf("app outside the grant: %d, want 404", st)
	}
	if st, _ := e.postRollback(t, "no-such-app", "", `{"target":"previous","reason":"r"}`); st != http.StatusNotFound {
		t.Errorf("unknown app: %d, want 404", st)
	}
	if n, _ := e.queue.PendingCount(a); n != 0 {
		t.Errorf("refused calls queued %d jobs", n)
	}
}

func TestOps_Rollback_HTTPDuplicateNamesTheActiveJob(t *testing.T) {
	e, a, _ := rollbackEnv(t)
	tok := e.token(t, []string{auth.ScopeDeploy}, []string{a})
	_, first := e.postRollback(t, a, tok, `{"target":"v1","reason":"r"}`)
	st, out := e.postRollback(t, a, tok, `{"target":"v1","reason":"r"}`)
	if st != http.StatusConflict || out["code"] != "duplicate" || out["activeJobId"] != first["jobId"] {
		t.Errorf("%d %v, want 409 duplicate naming %v", st, out, first["jobId"])
	}
}

func TestOps_Rollback_HTTPIdempotencyKeyReplaysTheFirstAnswer(t *testing.T) {
	e, a, _ := rollbackEnv(t)
	e.api.SetIdempotencyStore(store.NewIdempotencyStore(e.db))
	tok := e.token(t, []string{auth.ScopeDeploy}, []string{a})
	key := ut.Header{Key: "Idempotency-Key", Value: "rb-key-1"}

	st1, first := e.postRollback(t, a, tok, `{"target":"v1","reason":"r"}`, key)
	st2, second := e.postRollback(t, a, tok, `{"target":"v1","reason":"r"}`, key)
	if st1 != http.StatusAccepted || st2 != http.StatusAccepted || first["jobId"] == nil || first["jobId"] != second["jobId"] {
		t.Fatalf("first %d %v, replay %d %v; want the same job", st1, first, st2, second)
	}
	if n, _ := e.queue.PendingCount(a); n != 1 {
		t.Errorf("pending jobs = %d, want 1", n)
	}
	// The same key for another request is refused, not run.
	if st, out := e.postRollback(t, a, tok, `{"target":"previous","reason":"other"}`, key); st != 422 || out["code"] != "idempotency_conflict" {
		t.Errorf("same key, other body: %d %v, want 422 idempotency_conflict", st, out)
	}
}

func TestOps_Rollback_HTTPDisabledAppIsRefused(t *testing.T) {
	e, a, _ := rollbackEnv(t)
	mutevMust(t, e.apps.SetEnabled(a, false))
	st, out := e.postRollback(t, a, "", `{"target":"v1","reason":"r"}`)
	if st != http.StatusBadRequest {
		t.Errorf("disabled app: %d %v, want 400", st, out)
	}
}
