package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 L (FR-055, T098; contracts/mcp-tools.md §4.12): autodeploy_plan_manifest reads and plans,
// autodeploy_apply_manifest applies the safe part and turns the sensitive part into a proposal.

const (
	toolManifestSecret = "synthetic-mcp-manifest-secret-0123456789"
	toolSafeManifest   = "version: 1\napp:\n  name: alpha\n  healthUrl: http://127.0.0.1:8080/healthz\n  args: [\"--port=9090\"]\n"
	toolMixedManifest  = "version: 1\napp:\n  name: alpha\n  healthUrl: http://127.0.0.1:8080/healthz\n  binaryPath: /opt/alpha2/alpha\n"
)

// manifestStub stands for the manifest.apply_sensitive action (the admin package implements it).
type manifestStub struct{}

func (manifestStub) Name() string { return ops.ManifestSensitiveAction }
func (manifestStub) Prepare(in ops.PrepareInput) (*ops.Prepared, error) {
	var p map[string]any
	if err := json.Unmarshal(in.Params, &p); err != nil {
		return nil, err
	}
	return &ops.Prepared{Params: p, Class: store.ProposalClassHigh, Summary: "apply a manifest"}, nil
}
func (manifestStub) Fingerprint(string, map[string]any) (string, error) { return "fp", nil }
func (manifestStub) Run(ops.RunInput) (*ops.ActionResult, error)        { return &ops.ActionResult{}, nil }

// withManifests adds the manifest service to a tool environment and rebuilds the registry.
func withManifests(t *testing.T, e *toolEnv) {
	t.Helper()
	plans, err := store.NewManifestPlanStore(e.db)
	if err != nil {
		t.Fatal(err)
	}
	propStore, err := store.NewProposalStore(e.db)
	if err != nil {
		t.Fatal(err)
	}
	envOps := ops.NewEnv(e.apps, e.envStore)
	envOps.SetFlags(e.flags)
	m := ops.NewManifests(ops.ManifestsConfig{Apps: e.apps, Env: envOps, Args: e.args, Plans: plans})
	e.proposals = ops.NewProposals(ops.ProposalsConfig{Store: propStore, Apps: e.apps, Actions: []ops.Action{e.stop, manifestStub{}}})
	m.SetProposals(e.proposals)
	e.svc.Manifests, e.svc.Proposals = m, e.proposals
	e.reg = NewToolRegistry(NewHandlers(e.svc))
}

func TestMCP_ToolPlanManifestReadsAndChangesNothing(t *testing.T) {
	e := newToolEnv(t)
	withManifests(t, e)
	p := e.token("t1", []string{e.alpha.ID}, auth.ScopeAppsRead)
	res, out := e.call(p, "plan_manifest", jsonString(t, map[string]any{"manifest": toolSafeManifest}))
	if res.IsError {
		t.Fatalf("plan: %v", out)
	}
	if out["planId"] == "" || out["app"] != "alpha" || out["new"] != false {
		t.Errorf("plan = %v", out)
	}
	if changes, _ := out["changes"].([]any); len(changes) != 2 {
		t.Errorf("changes = %v", out["changes"])
	}
	if a, _ := e.apps.Get(e.alpha.ID); a.HealthURL != "" {
		t.Error("a plan changed the app")
	}
	if rows := e.rows(); len(rows) != 0 {
		t.Errorf("a plan (a read) wrote audit rows: %+v", rows)
	}
}

func TestMCP_ToolPlanManifestRefusesASecretAndNeverEchoesIt(t *testing.T) {
	e := newToolEnv(t)
	withManifests(t, e)
	p := e.token("t1", []string{e.alpha.ID}, auth.ScopeAppsRead)
	bad := "version: 1\napp:\n  name: alpha\n  env:\n    - {name: BOT_TOKEN, value: " + toolManifestSecret + "}\n"
	res, out := e.call(p, "plan_manifest", jsonString(t, map[string]any{"manifest": bad}))
	if code := e.code(res, out); code != "secret_in_manifest" {
		t.Errorf("code = %q", code)
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), toolManifestSecret) {
		t.Errorf("the answer repeats the secret: %s", raw)
	}
	if errs, _ := out["errors"].([]any); len(errs) == 0 {
		t.Errorf("no field errors: %v", out)
	}
	res, out = e.call(p, "plan_manifest", jsonString(t, map[string]any{"manifest": "version: 1\napp: ["}))
	if code := e.code(res, out); code != "manifest_invalid" {
		t.Errorf("code = %q", code)
	}
}

func TestMCP_ToolPlanManifestOfAnAppOutsideTheGrantIsNotFound(t *testing.T) {
	e := newToolEnv(t)
	withManifests(t, e)
	p := e.token("t1", []string{e.beta.ID}, auth.ScopeAppsRead)
	res, out := e.call(p, "plan_manifest", jsonString(t, map[string]any{"manifest": toolSafeManifest}))
	if code := e.code(res, out); code != "not_found" {
		t.Errorf("code = %q", code)
	}
}

func TestMCP_ToolApplyManifestAppliesTheSafePartWithOneAuditRow(t *testing.T) {
	e := newToolEnv(t)
	withManifests(t, e)
	p := e.token("t1", []string{e.alpha.ID}, auth.ScopeAppsRead, auth.ScopeConfigWrite)
	_, plan := e.call(p, "plan_manifest", jsonString(t, map[string]any{"manifest": toolSafeManifest}))
	res, out := e.call(p, "apply_manifest", jsonString(t, map[string]any{"planId": plan["planId"]}))
	if res.IsError {
		t.Fatalf("apply: %v", out)
	}
	if applied, _ := out["applied"].([]any); len(applied) != 2 {
		t.Errorf("applied = %v", out["applied"])
	}
	if a, _ := e.apps.Get(e.alpha.ID); a.HealthURL != "http://127.0.0.1:8080/healthz" {
		t.Errorf("app = %+v", a)
	}
	row := e.onlyRow("manifest.applied")
	if row.TokenID != "t1" || row.Outcome != store.AuditOK || row.AppID != e.alpha.ID {
		t.Errorf("audit row = %+v", row)
	}
	// A repeat of the same call with the same plan is refused, not applied twice.
	res, out = e.call(p, "apply_manifest", jsonString(t, map[string]any{"planId": plan["planId"]}))
	if code := e.code(res, out); code != "proposal_already_executed" {
		t.Errorf("second apply code = %q", code)
	}
}

func TestMCP_ToolApplyManifestIdempotencyKeyReplaysTheAnswer(t *testing.T) {
	e := newToolEnv(t)
	withManifests(t, e)
	p := e.token("t1", []string{e.alpha.ID}, auth.ScopeAppsRead, auth.ScopeConfigWrite)
	_, plan := e.call(p, "plan_manifest", jsonString(t, map[string]any{"manifest": toolSafeManifest}))
	args := jsonString(t, map[string]any{"planId": plan["planId"], "idempotencyKey": "k1"})
	res1, first := e.call(p, "apply_manifest", args)
	res2, second := e.call(p, "apply_manifest", args)
	if res1.IsError || res2.IsError {
		t.Fatalf("answers: %v / %v", first, second)
	}
	a, _ := json.Marshal(first["applied"])
	b, _ := json.Marshal(second["applied"])
	if string(a) != string(b) {
		t.Errorf("replay differs: %s vs %s", a, b)
	}
}

func TestMCP_ToolApplyManifestSensitivePartIsAProposal(t *testing.T) {
	e := newToolEnv(t)
	withManifests(t, e)
	p := e.token("t1", []string{e.alpha.ID}, auth.ScopeAppsRead, auth.ScopeConfigWrite, auth.ScopeDangerous)
	_, plan := e.call(p, "plan_manifest", jsonString(t, map[string]any{"manifest": toolMixedManifest}))
	res, out := e.call(p, "apply_manifest", jsonString(t, map[string]any{"planId": plan["planId"]}))
	if res.IsError {
		t.Fatalf("apply: %v", out)
	}
	props, _ := out["proposals"].([]any)
	if len(props) != 1 {
		t.Fatalf("proposals = %v", out["proposals"])
	}
	a, _ := e.apps.Get(e.alpha.ID)
	if a.HealthURL == "" || a.BinaryPath != "/opt/alpha/alpha" {
		t.Errorf("app = %+v", a)
	}
}

func TestMCP_ToolApplyManifestNeedsConfigWriteAndDangerousForTheSensitivePart(t *testing.T) {
	e := newToolEnv(t)
	withManifests(t, e)
	cfg := e.token("t1", []string{e.alpha.ID}, auth.ScopeAppsRead, auth.ScopeConfigWrite)
	_, plan := e.call(cfg, "plan_manifest", jsonString(t, map[string]any{"manifest": toolMixedManifest}))
	res, out := e.call(cfg, "apply_manifest", jsonString(t, map[string]any{"planId": plan["planId"]}))
	if code := e.code(res, out); code != "insufficient_scope" {
		t.Errorf("code = %q", code)
	}
	if a, _ := e.apps.Get(e.alpha.ID); a.HealthURL != "" {
		t.Error("nothing may be applied when the sensitive part is refused")
	}
	row := e.onlyRow("manifest.applied")
	if row.Outcome != store.AuditDenied {
		t.Errorf("the refusal is audited as %q, want denied", row.Outcome)
	}
}

func TestMCP_ToolsListHasTheManifestToolsPerScope(t *testing.T) {
	e := newToolEnv(t)
	withManifests(t, e)
	names := func(p auth.Principal) string {
		var out []string
		for _, tl := range e.reg.List(p) {
			out = append(out, tl.Name)
		}
		return strings.Join(out, ",")
	}
	if got := names(e.token("t1", []string{"*"}, auth.ScopeAppsRead)); !strings.Contains(got, "autodeploy_plan_manifest") || strings.Contains(got, "autodeploy_apply_manifest") {
		t.Errorf("apps:read lists %s", got)
	}
	if got := names(e.token("t2", []string{"*"}, auth.ScopeConfigWrite)); !strings.Contains(got, "autodeploy_apply_manifest") {
		t.Errorf("config:write lists %s", got)
	}
}

func jsonString(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
