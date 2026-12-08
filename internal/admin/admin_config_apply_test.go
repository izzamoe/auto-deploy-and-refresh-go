package admin

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 K (FR-049): POST /apps/{id}/config/apply queues a job with trigger=config. It needs the
// config:write scope and the app grant, takes only {envSet, envUnset, args, restart}, answers 202
// with the job, 200 with the diff for dryRun (and when nothing changes), 403 approval_required
// when a token touches a secret, and honours Idempotency-Key.

func configEnv(t *testing.T) (*scopedEnv, string, *store.AuditStore) {
	t.Helper()
	e := newScopedEnv(t)
	audit, err := store.NewAuditStore(e.db)
	mutevMust(t, err)
	t.Cleanup(auth.SetAuditSink(audit))
	flags, err := store.NewEnvFlagsStore(e.db)
	mutevMust(t, err)
	args, err := store.NewAppArgsStore(e.db)
	mutevMust(t, err)
	versions, err := store.NewConfigVersionStore(e.db)
	mutevMust(t, err)
	env := ops.NewEnv(e.apps, e.env)
	env.SetFlags(flags)
	e.api.SetConfigApply(ops.NewConfigApply(ops.ConfigApplyConfig{
		Apps: e.apps, Env: env, EnvStore: e.env, Flags: flags, Args: args, Versions: versions, Queue: e.queue,
		Inspect: func(store.App) deploy.UnitInspection { return deploy.UnitInspection{} },
	}))
	a := e.app(t, "alpha")
	mutevMust(t, e.env.Set(a, []store.EnvVar{{Name: "MODE", Value: "old"}, {Name: "API_TOKEN", Value: "synthetic-token-1"}}))
	return e, a, audit
}

func (e *scopedEnv) postConfigApply(t *testing.T, appID, bearer, query, body string, extra ...ut.Header) (int, map[string]any) {
	t.Helper()
	hdr := []ut.Header{{Key: "Content-Type", Value: "application/json"}}
	if bearer != "" {
		hdr = append(hdr, ut.Header{Key: "Authorization", Value: bearer})
	} else {
		hdr = append(hdr, ut.Header{Key: "Cookie", Value: e.cookie}, ut.Header{Key: "X-Admin-Request", Value: "true"}, ut.Header{Key: "Sec-Fetch-Site", Value: "same-origin"})
	}
	hdr = append(hdr, extra...)
	r := ut.PerformRequest(e.h.Engine, "POST", "http://app.test/admin/api/v1/apps/"+appID+"/config/apply"+query,
		&ut.Body{Body: strings.NewReader(body), Len: -1}, hdr...).Result()
	return r.StatusCode(), rbDecode(r.Body())
}

func TestApplyConfig_HTTPQueuesAConfigJob(t *testing.T) {
	e, a, audit := configEnv(t)
	tok := e.token(t, []string{auth.ScopeConfigWrite}, []string{a})

	st, out := e.postConfigApply(t, a, tok, "", `{"envSet":{"MODE":"new"},"args":["--serve"]}`)
	if st != http.StatusAccepted || out["status"] != "queued" {
		t.Fatalf("%d %v, want 202 queued", st, out)
	}
	id, _ := out["jobId"].(string)
	tag, _ := out["tag"].(string)
	if id == "" || !strings.HasPrefix(tag, "config-") || out["statusUrl"] != "/admin/api/v1/jobs/"+id || out["waitUrl"] != "/admin/api/v1/jobs/"+id+"/wait" {
		t.Errorf("job handle = %v", out)
	}
	if j, _ := e.queue.GetJob(id); j == nil || j.Trigger != "config" || j.Status != "pending" {
		t.Errorf("job = %+v, want a pending config job", j)
	}
	vars, _ := e.env.Get(a)
	if len(vars) != 2 || vars[0].Value != "new" {
		t.Errorf("env after the request = %+v", vars)
	}

	rows, _, _ := audit.List(store.AuditFilter{}, 0, 100)
	var found bool
	for _, r := range rows {
		if r.Event == "config.apply_requested" {
			found = true
			if r.Outcome != store.AuditOK {
				t.Errorf("audit outcome = %q", r.Outcome)
			}
			if strings.Contains(r.ParamsJSON, "new") || strings.Contains(r.ParamsJSON, "synthetic") {
				t.Errorf("the audit row carries values: %s", r.ParamsJSON)
			}
		}
	}
	if !found {
		t.Errorf("no config.apply_requested audit row: %+v", rows)
	}
}

func TestApplyConfig_HTTPScopeAndGrant(t *testing.T) {
	e, a, _ := configEnv(t)
	other := e.app(t, "beta")
	deployOnly := e.token(t, []string{auth.ScopeDeploy}, []string{a})
	if st, out := e.postConfigApply(t, a, deployOnly, "", `{"envSet":{"MODE":"new"}}`); st != http.StatusForbidden {
		t.Errorf("a deploy-only token: %d %v, want 403", st, out)
	}
	narrow := e.token(t, []string{auth.ScopeConfigWrite}, []string{other})
	if st, _ := e.postConfigApply(t, a, narrow, "", `{"envSet":{"MODE":"new"}}`); st != http.StatusNotFound && st != http.StatusForbidden {
		t.Errorf("an app outside the grant: %d, want 404 or 403", st)
	}
	if st, _ := e.postConfigApply(t, "no-such-app", e.token(t, []string{auth.ScopeConfigWrite}, []string{"*"}), "", `{"envSet":{"MODE":"new"}}`); st != http.StatusNotFound {
		t.Errorf("unknown app: %d, want 404", st)
	}
	vars, _ := e.env.Get(a)
	if vars[0].Value != "old" {
		t.Error("a refused request changed the env")
	}
}

func TestApplyConfig_HTTPSession(t *testing.T) {
	e, a, _ := configEnv(t)
	st, out := e.postConfigApply(t, a, "", "", `{"envSet":{"MODE":"new"},"restart":false}`)
	if st != http.StatusAccepted || !strings.HasSuffix(out["tag"].(string), "-norestart") {
		t.Fatalf("session: %d %v", st, out)
	}
}

func TestApplyConfig_HTTPDryRunAnswersTheDiff(t *testing.T) {
	e, a, _ := configEnv(t)
	tok := e.token(t, []string{auth.ScopeConfigWrite}, []string{a})
	st, out := e.postConfigApply(t, a, tok, "?dryRun=true", `{"envSet":{"MODE":"new","EXTRA":"1"},"args":["--x"]}`)
	if st != http.StatusOK {
		t.Fatalf("%d %v, want 200", st, out)
	}
	diff, _ := out["diff"].([]any)
	if len(diff) != 2 || out["argsChanged"] != true || out["requiresUnitApply"] != true || out["requiresRestart"] != true {
		t.Errorf("diff = %v", out)
	}
	if _, has := out["jobId"]; has {
		t.Error("a dry run answered a job")
	}
	var n int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM deploy_jobs WHERE app_id = ?`, a).Scan(&n)
	if n != 0 {
		t.Errorf("a dry run queued %d jobs", n)
	}
	if vars, _ := e.env.Get(a); vars[0].Value != "old" {
		t.Error("a dry run changed the env")
	}
	if st, _ := e.postConfigApply(t, a, tok, "?dryRun=maybe", `{"envSet":{"MODE":"new"}}`); st != http.StatusBadRequest {
		t.Errorf("dryRun=maybe: %d, want 400", st)
	}
}

func TestApplyConfig_HTTPSecretByTokenNeedsApproval(t *testing.T) {
	e, a, _ := configEnv(t)
	tok := e.token(t, []string{auth.ScopeConfigWrite}, []string{a})
	st, out := e.postConfigApply(t, a, tok, "", `{"envSet":{"API_TOKEN":"synthetic-token-2"}}`)
	if st != http.StatusForbidden || out["code"] != "approval_required" {
		t.Fatalf("%d %v, want 403 approval_required", st, out)
	}
	pw, _ := out["proposeWith"].(map[string]any)
	pb, _ := pw["body"].(map[string]any)
	if pb == nil || pb["action"] != "env.secret_set" {
		t.Errorf("proposeWith = %v", out["proposeWith"])
	}
	if blob := fmt.Sprint(out); strings.Contains(blob, "synthetic-token-2") {
		t.Errorf("the answer echoes the secret value: %s", blob)
	}
	if vars, _ := e.env.Get(a); vars[1].Value != "synthetic-token-1" {
		t.Error("the secret changed")
	}
}

func TestApplyConfig_HTTPStrictBody(t *testing.T) {
	e, a, _ := configEnv(t)
	tok := e.token(t, []string{auth.ScopeConfigWrite}, []string{a})
	for name, body := range map[string]string{
		"unknown field": `{"envSet":{"MODE":"new"},"shell":"rm -rf /"}`,
		"not json":      `{"envSet":`,
		"empty":         `{}`,
		"bad env name":  `{"envSet":{"1BAD":"x"}}`,
	} {
		if st, out := e.postConfigApply(t, a, tok, "", body); st != http.StatusBadRequest {
			t.Errorf("%s: %d %v, want 400", name, st, out)
		}
	}
}

func TestApplyConfig_HTTPNothingToChangeIs200(t *testing.T) {
	e, a, _ := configEnv(t)
	tok := e.token(t, []string{auth.ScopeConfigWrite}, []string{a})
	st, out := e.postConfigApply(t, a, tok, "", `{"envSet":{"MODE":"old"}}`)
	if st != http.StatusOK || len(out["diff"].([]any)) != 0 {
		t.Errorf("%d %v, want 200 with an empty diff", st, out)
	}
}

func TestApplyConfig_HTTPUnmanagedUnitIs409(t *testing.T) {
	e, a, _ := configEnv(t)
	e.api.configApply = ops.NewConfigApply(ops.ConfigApplyConfig{
		Apps: e.apps, Env: ops.NewEnv(e.apps, e.env), EnvStore: e.env, Flags: mustFlags(t, e), Args: mustArgs(t, e), Versions: mustVersions(t, e), Queue: e.queue,
		Inspect: func(store.App) deploy.UnitInspection { return deploy.UnitInspection{Present: true} },
	})
	tok := e.token(t, []string{auth.ScopeConfigWrite}, []string{a})
	st, out := e.postConfigApply(t, a, tok, "", `{"envSet":{"MODE":"new"}}`)
	if st != http.StatusConflict || out["code"] != "unit_unmanaged" {
		t.Errorf("%d %v, want 409 unit_unmanaged", st, out)
	}
}

func TestApplyConfig_HTTPIdempotencyKeyReplaysTheFirstAnswer(t *testing.T) {
	e, a, _ := configEnv(t)
	e.api.SetIdempotencyStore(store.NewIdempotencyStore(e.db))
	tok := e.token(t, []string{auth.ScopeConfigWrite}, []string{a})
	key := ut.Header{Key: "Idempotency-Key", Value: "cfg-key-1"}
	st1, first := e.postConfigApply(t, a, tok, "", `{"envSet":{"MODE":"new"}}`, key)
	st2, second := e.postConfigApply(t, a, tok, "", `{"envSet":{"MODE":"new"}}`, key)
	if st1 != http.StatusAccepted || st2 != http.StatusAccepted || first["jobId"] != second["jobId"] {
		t.Fatalf("first %d %v, replay %d %v, want the same job", st1, first, st2, second)
	}
	var n int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM deploy_jobs WHERE app_id = ? AND trigger_type = 'config'`, a).Scan(&n)
	if n != 1 {
		t.Errorf("%d config jobs, want 1", n)
	}
	if st, out := e.postConfigApply(t, a, tok, "", `{"envSet":{"MODE":"other"}}`, key); st != http.StatusUnprocessableEntity || out["code"] != "idempotency_conflict" {
		t.Errorf("same key, other body: %d %v, want 422 idempotency_conflict", st, out)
	}
}

func TestApplyConfig_HTTPNotAvailableWithoutTheService(t *testing.T) {
	e := newScopedEnv(t)
	a := e.app(t, "alpha")
	tok := e.token(t, []string{auth.ScopeConfigWrite}, []string{a})
	if st, _ := e.postConfigApply(t, a, tok, "", `{"envSet":{"MODE":"new"}}`); st != http.StatusNotImplemented {
		t.Errorf("without the service: %d, want 501", st)
	}
}

func mustFlags(t *testing.T, e *scopedEnv) *store.EnvFlagsStore {
	t.Helper()
	f, err := store.NewEnvFlagsStore(e.db)
	mutevMust(t, err)
	return f
}

func mustArgs(t *testing.T, e *scopedEnv) *store.AppArgsStore {
	t.Helper()
	f, err := store.NewAppArgsStore(e.db)
	mutevMust(t, err)
	return f
}

func mustVersions(t *testing.T, e *scopedEnv) *store.ConfigVersionStore {
	t.Helper()
	f, err := store.NewConfigVersionStore(e.db)
	mutevMust(t, err)
	return f
}
