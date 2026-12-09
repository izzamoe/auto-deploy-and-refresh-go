package admin

import (
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 L (FR-055, T098): POST /admin/api/v1/manifests/plan and /apply. A plan never changes
// anything; apply changes the safe part, turns a scoped token's sensitive part into a proposal,
// and never repeats a secret value.

const (
	manifestSecretValue = "synthetic-rest-manifest-secret-0123456789"
	restSafeManifest    = "version: 1\napp:\n  name: alpha\n  healthUrl: http://127.0.0.1:8080/healthz\n  env:\n    - {name: PORT, value: \"9090\"}\n    - {name: BOT_TOKEN, secret: true}\n"
	restMixedManifest   = "version: 1\napp:\n  name: alpha\n  healthUrl: http://127.0.0.1:8080/healthz\n  binaryPath: /opt/alpha2/alpha\n"
)

type manifestEnv struct {
	*proposalEnv
	h2 *ManifestsHandler
}

func newManifestEnv(t *testing.T) *manifestEnv {
	t.Helper()
	pe := newProposalEnv(t)
	args, err := store.NewAppArgsStore(pe.db)
	mutevMust(t, err)
	plans, err := store.NewManifestPlanStore(pe.db)
	mutevMust(t, err)
	svc := ops.NewManifests(ops.ManifestsConfig{Apps: pe.apps, Env: ops.NewEnv(pe.apps, pe.env), Args: args, Plans: plans})
	props := ops.NewProposals(ops.ProposalsConfig{Store: pe.ps, Apps: pe.apps, Actions: []ops.Action{NewManifestSensitiveAction(pe.scopedEnv.api, svc)}})
	svc.SetProposals(props)
	h := NewManifestsHandler(svc, pe.scopedEnv.api)
	RegisterManifestRoutesHertz(pe.h, h, pe.mw)
	return &manifestEnv{proposalEnv: pe, h2: h}
}

func planBody(t *testing.T, yaml string) string { return jsonBody(t, map[string]any{"manifest": yaml}) }

func TestManifestsREST_PlanShowsChangesAndChangesNothing(t *testing.T) {
	e := newManifestEnv(t)
	st, out := e.call(t, "POST", "/admin/api/v1/manifests/plan", "", planBody(t, restSafeManifest))
	if st != 200 {
		t.Fatalf("plan: %d %v", st, out)
	}
	if out["planId"] == "" || out["planId"] == nil || out["app"] != "alpha" || out["new"] != false {
		t.Errorf("plan = %v", out)
	}
	changes, _ := out["changes"].([]any)
	if len(changes) != 2 {
		t.Errorf("changes = %v, want healthUrl and PORT", changes)
	}
	if exp, _ := out["expiresAt"].(string); exp == "" {
		t.Errorf("no expiresAt: %v", out)
	}
	if a, _ := e.apps.Get(e.alpha); a.HealthURL != "" {
		t.Errorf("a plan changed the app: %+v", a)
	}
}

func TestManifestsREST_SecretInManifestIs400AndNeverEchoed(t *testing.T) {
	e := newManifestEnv(t)
	bad := "version: 1\napp:\n  name: alpha\n  env:\n    - {name: BOT_TOKEN, value: " + manifestSecretValue + "}\n"
	st, out, raw := e.do(t, "POST", "/admin/api/v1/manifests/plan", "", planBody(t, bad))
	if st != 400 || out["code"] != "secret_in_manifest" {
		t.Fatalf("plan with a secret: %d %v", st, out)
	}
	if strings.Contains(raw, manifestSecretValue) {
		t.Errorf("the answer repeats the secret: %s", raw)
	}
	errs, _ := out["errors"].([]any)
	if len(errs) == 0 {
		t.Errorf("no field errors: %v", out)
	}
	st, out, _ = e.do(t, "POST", "/admin/api/v1/manifests/plan", "", planBody(t, "version: 1\napp: ["))
	if st != 400 || out["code"] != "manifest_invalid" {
		t.Errorf("a broken manifest: %d %v", st, out)
	}
	st, _, _ = e.do(t, "POST", "/admin/api/v1/manifests/plan", "", `{"manifest": "x", "extra": 1}`)
	if st != 400 {
		t.Errorf("an unknown field: %d", st)
	}
}

func TestManifestsREST_ApplySafeThenAgainIs409(t *testing.T) {
	e := newManifestEnv(t)
	bearer, _ := e.agent(t, "cfg", []string{"apps:read", "config:write"}, e.alpha)
	st, plan := e.call(t, "POST", "/admin/api/v1/manifests/plan", bearer, planBody(t, restSafeManifest))
	if st != 200 {
		t.Fatalf("plan: %d %v", st, plan)
	}
	body := jsonBody(t, map[string]any{"planId": plan["planId"]})
	st, out := e.call(t, "POST", "/admin/api/v1/manifests/apply", bearer, body)
	if st != 200 {
		t.Fatalf("apply: %d %v", st, out)
	}
	if applied, _ := out["applied"].([]any); len(applied) != 2 {
		t.Errorf("applied = %v", out["applied"])
	}
	if a, _ := e.apps.Get(e.alpha); a.HealthURL != "http://127.0.0.1:8080/healthz" {
		t.Errorf("app = %+v", a)
	}
	st, out = e.call(t, "POST", "/admin/api/v1/manifests/apply", bearer, body)
	if st != 409 || out["code"] != "proposal_already_executed" {
		t.Errorf("second apply: %d %v", st, out)
	}
	for _, raw := range e.seen {
		if strings.Contains(raw, "synthetic-old-bot-token-0000") {
			t.Errorf("a stored secret came back: %s", raw)
		}
	}
}

func TestManifestsREST_SensitivePartBecomesOneProposalForAScopedToken(t *testing.T) {
	e := newManifestEnv(t)
	bearer, _ := e.agent(t, "danger", []string{"apps:read", "config:write", "dangerous"}, e.alpha)
	_, plan := e.call(t, "POST", "/admin/api/v1/manifests/plan", bearer, planBody(t, restMixedManifest))
	st, out := e.call(t, "POST", "/admin/api/v1/manifests/apply", bearer, jsonBody(t, map[string]any{"planId": plan["planId"]}))
	if st != 200 {
		t.Fatalf("apply: %d %v", st, out)
	}
	props, _ := out["proposals"].([]any)
	if len(props) != 1 {
		t.Fatalf("proposals = %v", out["proposals"])
	}
	a, _ := e.apps.Get(e.alpha)
	if a.HealthURL == "" || a.BinaryPath != "/opt/alpha/alpha" {
		t.Errorf("app = %+v, want the safe change applied and the binary path unchanged", a)
	}
	st, pv := e.call(t, "GET", "/admin/api/v1/proposals/"+props[0].(string), bearer, "")
	if st != 200 || pv["action"] != "manifest.apply_sensitive" || pv["status"] != "pending" {
		t.Errorf("proposal = %d %v", st, pv)
	}
}

func TestManifestsREST_ScopesAndTheGrant(t *testing.T) {
	e := newManifestEnv(t)
	reader, _ := e.agent(t, "ro", []string{"apps:read"}, e.alpha)
	st, plan := e.call(t, "POST", "/admin/api/v1/manifests/plan", reader, planBody(t, restSafeManifest))
	if st != 200 {
		t.Fatalf("a reader may plan: %d %v", st, plan)
	}
	st, out := e.call(t, "POST", "/admin/api/v1/manifests/apply", reader, jsonBody(t, map[string]any{"planId": plan["planId"]}))
	if st != 403 || out["code"] != "insufficient_scope" {
		t.Errorf("a reader applying: %d %v", st, out)
	}
	onlyBeta, _ := e.agent(t, "beta", []string{"apps:read", "config:write"}, e.beta)
	if st, out := e.call(t, "POST", "/admin/api/v1/manifests/plan", onlyBeta, planBody(t, restSafeManifest)); st != 404 {
		t.Errorf("a plan of an app outside the grant: %d %v", st, out)
	}
	cfg, _ := e.agent(t, "cfg", []string{"apps:read", "config:write"}, e.alpha)
	if st, out := e.call(t, "POST", "/admin/api/v1/manifests/apply", cfg, `{"planId": "nope"}`); st != 404 {
		t.Errorf("an unknown plan: %d %v", st, out)
	}
	if st, out := e.call(t, "POST", "/admin/api/v1/manifests/apply", cfg, `{}`); st != 400 {
		t.Errorf("no planId: %d %v", st, out)
	}
}

func TestManifestsREST_AStalePlanIs409(t *testing.T) {
	e := newManifestEnv(t)
	bearer, _ := e.agent(t, "cfg", []string{"apps:read", "config:write"}, e.alpha)
	_, plan := e.call(t, "POST", "/admin/api/v1/manifests/plan", bearer, planBody(t, restSafeManifest))
	mutevMust(t, e.env.Set(e.alpha, []store.EnvVar{{Name: "PORT", Value: "7000"}}))
	st, out := e.call(t, "POST", "/admin/api/v1/manifests/apply", bearer, jsonBody(t, map[string]any{"planId": plan["planId"]}))
	if st != 409 || out["code"] != "proposal_stale" {
		t.Errorf("stale apply: %d %v", st, out)
	}
}
