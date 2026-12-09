package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 F (FR-013, FR-030..FR-034, NFR-003, SC-002; contracts/proposals.md): a scoped token
// cannot run a dangerous action directly (403 approval_required + proposeWith); it proposes
// the action, the owner approves it in a session (a token cannot), and the token executes it
// once, only while the state it was approved against has not changed.

const proposalNewSecret = "synthetic-new-bot-token-9876543210"

type proposalEnv struct {
	*scopedEnv
	ops   *ops.Proposals
	ps    *store.ProposalStore
	audit *store.AuditStore
	api   *ProposalsHandler
	now   time.Time
	alpha string
	beta  string
	seen  []string // every response body, to prove a secret value never came back
	logs  *bytes.Buffer
}

func newProposalEnv(t *testing.T) *proposalEnv {
	t.Helper()
	e := newScopedEnv(t)
	pe := &proposalEnv{scopedEnv: e, now: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), logs: &bytes.Buffer{}}

	audit, err := store.NewAuditStore(e.db)
	mutevMust(t, err)
	pe.audit = audit
	t.Cleanup(auth.SetAuditSink(audit))
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(pe.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	e.h.Use(auth.AuditMutations()) // for the routes registered below

	flags, err := store.NewEnvFlagsStore(e.db)
	mutevMust(t, err)
	envH := NewAppEnvHandler(e.apps, e.env)
	envH.SetEnvFlags(flags)
	RegisterAppEnvRoutesHertz(e.h, envH, e.mw)
	// POST /github and /telegram: the proposal tests only need the route to exist behind the
	// auth middleware (the gate is in the middleware).
	stub := func(_ context.Context, rc *app.RequestContext) { rc.JSON(200, map[string]string{"status": "ok"}) }
	grp := e.h.Group("/admin/api/v1", e.mw)
	grp.POST("/github", stub)
	grp.POST("/telegram", stub)

	pe.alpha, pe.beta = e.app(t, "alpha"), e.app(t, "beta")
	mutevMust(t, e.env.Set(pe.alpha, []store.EnvVar{{Name: "PORT", Value: "8080"}, {Name: "BOT_TOKEN", Value: "synthetic-old-bot-token-0000"}}))
	mutevMust(t, flags.Ensure(pe.alpha, []string{"PORT", "BOT_TOKEN"}))

	ps, err := store.NewProposalStore(e.db)
	mutevMust(t, err)
	pe.ps = ps
	users, err := store.NewAdminUserStore(e.db)
	mutevMust(t, err)
	actions := NewProposalActions(ProposalActionDeps{API: e.api, Env: envH, Unit: e.unit})
	pe.ops = ops.NewProposals(ops.ProposalsConfig{Store: ps, Apps: e.apps, Actions: actions, Now: func() time.Time { return pe.now }})
	pe.api = NewProposalsHandler(pe.ops, auth.NewReauth(users, 5, 15*time.Minute, nil))
	RegisterProposalRoutesHertz(e.h, pe.api, e.mw)
	return pe
}

// rawSessionPost posts as the session WITHOUT the headers of a same-origin browser request.
func (pe *proposalEnv) rawSessionPost(t *testing.T, path string, csrf bool) (int, map[string]any, string) {
	t.Helper()
	hs := []ut.Header{{Key: "Cookie", Value: pe.cookie}}
	if csrf {
		hs = append(hs, ut.Header{Key: "X-Admin-Request", Value: "true"}, ut.Header{Key: "Sec-Fetch-Site", Value: "same-origin"})
	}
	r := ut.PerformRequest(pe.h.Engine, "POST", "http://app.test"+path, nil, hs...).Result()
	var out map[string]any
	_ = json.Unmarshal(r.Body(), &out)
	return r.StatusCode(), out, string(r.Body())
}

// call performs a request and remembers the body.
func (pe *proposalEnv) call(t *testing.T, method, path, bearer, body string) (int, map[string]any) {
	t.Helper()
	st, out, raw := pe.do(t, method, path, bearer, body)
	pe.seen = append(pe.seen, raw)
	return st, out
}

// agent makes a scoped token and returns its bearer value and id.
func (pe *proposalEnv) agent(t *testing.T, name string, scopes []string, appIDs ...string) (string, string) {
	t.Helper()
	full, hash, prefix, err := auth.GenerateToken()
	mutevMust(t, err)
	id, err := store.NewAPITokenID()
	mutevMust(t, err)
	exp := time.Now().Add(time.Hour)
	mutevMust(t, pe.tokens.Create(&store.APIToken{ID: id, UserID: pe.userID, Name: name, TokenHash: hash, Prefix: prefix,
		Kind: store.TokenKindScoped, Scopes: scopes, AppIDs: appIDs, ExpiresAt: &exp}))
	return "Bearer " + full, id
}

func (pe *proposalEnv) setScopes(t *testing.T, tokenID string, scopes ...string) {
	t.Helper()
	raw, _ := json.Marshal(scopes)
	_, err := pe.db.Exec(`UPDATE api_tokens SET scopes = ? WHERE id = ?`, string(raw), tokenID)
	mutevMust(t, err)
}

func jsonBody(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	mutevMust(t, err)
	return string(raw)
}

// propose creates a proposal as the token and returns its id.
func (pe *proposalEnv) propose(t *testing.T, bearer, action, appID string, params map[string]any) string {
	t.Helper()
	body := map[string]any{"action": action, "params": params, "reason": "needed for the release"}
	if appID != "" {
		body["appId"] = appID
	}
	st, out := pe.call(t, "POST", "/admin/api/v1/proposals", bearer, jsonBody(t, body))
	if st != 201 {
		t.Fatalf("propose %s: %d %v, want 201", action, st, out)
	}
	id, _ := out["proposalId"].(string)
	if id == "" || out["status"] != "pending" {
		t.Fatalf("propose %s answered %v", action, out)
	}
	return id
}

func (pe *proposalEnv) approve(t *testing.T, id, password string) (int, map[string]any) {
	t.Helper()
	body := ""
	if password != "" {
		body = jsonBody(t, map[string]string{"password": password})
	}
	return pe.call(t, "POST", "/admin/api/v1/proposals/"+id+"/approve", "", body)
}

func (pe *proposalEnv) execute(t *testing.T, bearer, id string) (int, map[string]any) {
	t.Helper()
	return pe.call(t, "POST", "/admin/api/v1/proposals/"+id+"/execute", bearer, "")
}

func (pe *proposalEnv) errCode(out map[string]any) string {
	c, _ := out["code"].(string)
	return c
}

// ---------------------------------------------------------------------------------------

type dangerCase struct {
	method, path, body, action string
	perApp                     bool
}

func dangerCases() []dangerCase {
	return []dangerCase{
		{"POST", "/admin/api/v1/apps", `{}`, "app.create", false},
		{"DELETE", "/admin/api/v1/apps/{app}", "", "app.delete", true},
		{"PUT", "/admin/api/v1/apps/{app}", `{}`, "app.update_sensitive", true},
		{"POST", "/admin/api/v1/apps/{app}/service-unit/apply", "", "service_unit.apply", true},
		{"POST", "/admin/api/v1/apps/{app}/service/stop", "", "service.stop", true},
		{"POST", "/admin/api/v1/apps/{app}/webhook-secret/rotate", "", "webhook_secret.rotate", true},
		{"POST", "/admin/api/v1/github", `{}`, "github.config", false},
		{"POST", "/admin/api/v1/telegram", `{}`, "telegram.config", false},
	}
}

var proposalActionEnum = []string{"app.create", "app.register", "app.delete", "app.update_sensitive", "service_unit.apply", "service.stop",
	"webhook_secret.rotate", "env.secret_set", "env.secret_unset", "github.config", "gitlab.config", "telegram.config", "manifest.apply_sensitive", "outgoing_webhook.config"}

// checkProposeWith verifies the body of proposeWith is a valid ProposalCreateRequest for
// the action (additionalProperties false; action, params, reason required; reason 1..1000).
func checkProposeWith(t *testing.T, label string, out map[string]any, action, appID string) {
	t.Helper()
	pw, _ := out["proposeWith"].(map[string]any)
	if pw == nil {
		t.Errorf("%s: no proposeWith in %v", label, out)
		return
	}
	if pw["method"] != "POST" || pw["path"] != "/admin/api/v1/proposals" {
		t.Errorf("%s: proposeWith = %v, want POST /admin/api/v1/proposals", label, pw)
	}
	body, _ := pw["body"].(map[string]any)
	for k := range body {
		switch k {
		case "action", "appId", "params", "reason":
		default:
			t.Errorf("%s: proposeWith.body has the field %q the request schema does not allow", label, k)
		}
	}
	if body["action"] != action {
		t.Errorf("%s: proposeWith.body.action = %v, want %s", label, body["action"], action)
	}
	known := false
	for _, a := range proposalActionEnum {
		known = known || a == body["action"]
	}
	if !known {
		t.Errorf("%s: proposeWith.body.action %v is not a ProposalAction", label, body["action"])
	}
	if _, ok := body["params"].(map[string]any); !ok {
		t.Errorf("%s: proposeWith.body.params = %v, want an object", label, body["params"])
	}
	if reason, _ := body["reason"].(string); strings.TrimSpace(reason) == "" || len(reason) > 1000 {
		t.Errorf("%s: proposeWith.body.reason = %q, want 1..1000 characters", label, reason)
	}
	if appID != "" && body["appId"] != appID {
		t.Errorf("%s: proposeWith.body.appId = %v, want %s", label, body["appId"], appID)
	}
	if appID == "" && body["appId"] != nil {
		t.Errorf("%s: proposeWith.body.appId = %v, want none", label, body["appId"])
	}
}

func TestProposals_DirectDangerousRouteReturnsApprovalRequired(t *testing.T) {
	pe := newProposalEnv(t)
	withDangerous, _ := pe.agent(t, "agent", []string{auth.ScopeConfigWrite, auth.ScopeDangerous}, pe.alpha)
	withoutDangerous, _ := pe.agent(t, "plain", []string{auth.ScopeConfigWrite}, pe.alpha)
	foreignOnly, _ := pe.agent(t, "foreign", []string{auth.ScopeConfigWrite, auth.ScopeDangerous}, pe.beta)
	legacy := legacyTokenFor(t, pe.scopedEnv)

	for _, c := range dangerCases() {
		path := strings.ReplaceAll(c.path, "{app}", pe.alpha)
		appID := ""
		if c.perApp {
			appID = pe.alpha
		}
		label := c.method + " " + c.path

		st, out := pe.call(t, c.method, path, withDangerous, c.body)
		if st != 403 || pe.errCode(out) != "approval_required" {
			t.Errorf("%s with a dangerous scoped token: %d %v, want 403 approval_required", label, st, out)
		} else {
			checkProposeWith(t, label, out, c.action, appID)
		}

		st, out = pe.call(t, c.method, path, withoutDangerous, c.body)
		if st != 403 || pe.errCode(out) != "insufficient_scope" {
			t.Errorf("%s without the dangerous scope: %d %v, want 403 insufficient_scope", label, st, out)
		}
		if _, has := out["proposeWith"]; has {
			t.Errorf("%s without the dangerous scope still offers proposeWith", label)
		}

		if c.perApp {
			if st, out = pe.call(t, c.method, path, foreignOnly, c.body); st != 404 {
				t.Errorf("%s on an app outside the grant: %d %v, want 404", label, st, out)
			}
		}

		// legacy_full and the session keep the v1.18.0 behaviour (never approval_required);
		// an unknown app id keeps the request free of side effects.
		probe := strings.ReplaceAll(c.path, "{app}", "no-such-app")
		for who, bearer := range map[string]string{"legacy_full": legacy, "session": ""} {
			if st, out = pe.call(t, c.method, probe, bearer, c.body); st == 403 {
				t.Errorf("%s as %s: %d %v, want the v1.18.0 behaviour (not 403)", label, who, st, out)
			}
		}
	}
	if _, err := pe.apps.Get(pe.alpha); err != nil {
		t.Fatalf("a refused dangerous call still changed the app: %v", err)
	}
}

// A scoped PATCH that touches a secret variable is answered with a proposal for it: the
// action, the app and the variable name, never a value.
func TestProposals_EnvSecretPatchOffersProposal(t *testing.T) {
	pe := newProposalEnv(t)
	tok, _ := pe.agent(t, "agent", []string{auth.ScopeConfigWrite, auth.ScopeSecretsWrite}, pe.alpha)
	url := "/admin/api/v1/apps/" + pe.alpha + "/env"

	st, out := pe.call(t, "PATCH", url, tok, jsonBody(t, map[string]any{"set": map[string]string{"BOT_TOKEN": proposalNewSecret}}))
	if st != 403 || pe.errCode(out) != "approval_required" {
		t.Fatalf("scoped PATCH of a secret: %d %v, want 403 approval_required", st, out)
	}
	checkProposeWith(t, "PATCH set", out, "env.secret_set", pe.alpha)
	pw := out["proposeWith"].(map[string]any)["body"].(map[string]any)["params"].(map[string]any)
	if pw["name"] != "BOT_TOKEN" {
		t.Errorf("proposeWith.params = %v, want the name BOT_TOKEN", pw)
	}
	if raw, _ := json.Marshal(out); strings.Contains(string(raw), proposalNewSecret) {
		t.Fatalf("the approval_required answer echoes the secret value: %s", raw)
	}

	st, out = pe.call(t, "PATCH", url, tok, `{"unset":["BOT_TOKEN"]}`)
	if st != 403 || pe.errCode(out) != "approval_required" {
		t.Fatalf("scoped PATCH unsetting a secret: %d %v, want 403 approval_required", st, out)
	}
	checkProposeWith(t, "PATCH unset", out, "env.secret_unset", pe.alpha)
}

func TestProposals_ProposeApproveExecute(t *testing.T) {
	pe := newProposalEnv(t)
	tok, tokID := pe.agent(t, "release-bot", []string{auth.ScopeDangerous, auth.ScopeAppsRead}, pe.alpha)

	id := pe.propose(t, tok, "webhook_secret.rotate", pe.alpha, map[string]any{})
	st, out := pe.call(t, "GET", "/admin/api/v1/proposals/"+id, tok, "")
	if st != 200 || out["proposalId"] != id || out["status"] != "pending" || out["class"] != "high" || out["appName"] != "alpha" {
		t.Fatalf("GET proposal: %d %v", st, out)
	}
	if s, _ := out["summary"].(string); s == "" {
		t.Errorf("summary is empty: the server renders it from the canonical params")
	}
	if _, ok := out["diff"].([]any); !ok {
		t.Errorf("diff = %v, want an array", out["diff"])
	}
	if out["untrustedReason"] != "needed for the release" {
		t.Errorf("untrustedReason = %v", out["untrustedReason"])
	}
	if by, _ := out["createdBy"].(map[string]any); by["tokenId"] != tokID || by["tokenName"] != "release-bot" {
		t.Errorf("createdBy = %v", out["createdBy"])
	}
	if h, _ := out["actionHash"].(string); len(h) != 64 {
		t.Errorf("actionHash = %v, want a sha256 hex", out["actionHash"])
	}

	if st, out = pe.execute(t, tok, id); st != 409 || pe.errCode(out) != "proposal_not_approved" {
		t.Fatalf("execute before approval: %d %v, want 409 proposal_not_approved", st, out)
	}
	before, _ := pe.apps.Get(pe.alpha)

	if st, out = pe.approve(t, id, ""); st != 200 || out["status"] != "approved" {
		t.Fatalf("approve (high class needs no password): %d %v", st, out)
	}
	st, out = pe.execute(t, tok, id)
	if st != 200 {
		t.Fatalf("execute: %d %v", st, out)
	}
	prop, _ := out["proposal"].(map[string]any)
	if prop["status"] != "executed" || prop["executedAt"] == nil {
		t.Errorf("proposal after execute = %v", prop)
	}
	result, _ := out["result"].(map[string]any)
	secret, _ := result["secret"].(string)
	if secret == "" {
		t.Fatalf("result = %v, want the new webhook secret shown once", result)
	}
	if after, _ := pe.apps.Get(pe.alpha); after.WebhookSecretHash == before.WebhookSecretHash {
		t.Errorf("the webhook secret was not rotated")
	}
	// The one-time secret is in this answer only: the stored proposal and a later read lack it.
	stored, _ := pe.ps.Get(id)
	if strings.Contains(stored.ResultJSON, secret) {
		t.Errorf("result_json keeps the one-time secret: %s", stored.ResultJSON)
	}
	if _, out = pe.call(t, "GET", "/admin/api/v1/proposals/"+id, tok, ""); strings.Contains(jsonBody(t, out), secret) {
		t.Errorf("GET proposal returns the one-time secret")
	}
}

// The approved secret change reaches the env store, by the proposal only.
func TestProposals_EnvSecretSetThroughProposal(t *testing.T) {
	pe := newProposalEnv(t)
	tok, _ := pe.agent(t, "agent", []string{auth.ScopeSecretsWrite, auth.ScopeConfigWrite, auth.ScopeAppsRead}, pe.alpha)
	id := pe.propose(t, tok, "env.secret_set", pe.alpha, map[string]any{"name": "BOT_TOKEN", "value": proposalNewSecret})

	got, _ := pe.env.Get(pe.alpha)
	for _, v := range got {
		if v.Name == "BOT_TOKEN" && v.Value == proposalNewSecret {
			t.Fatal("the proposed value was applied before approval")
		}
	}
	if st, out := pe.approve(t, id, ""); st != 200 {
		t.Fatalf("approve: %d %v", st, out)
	}
	if st, out := pe.execute(t, tok, id); st != 200 {
		t.Fatalf("execute: %d %v", st, out)
	}
	got, _ = pe.env.Get(pe.alpha)
	applied := false
	for _, v := range got {
		if v.Name == "BOT_TOKEN" && v.Value == proposalNewSecret {
			applied = true
		}
		if v.Name == "PORT" && v.Value != "8080" {
			t.Errorf("an unrelated variable changed: %s=%s", v.Name, v.Value)
		}
	}
	if !applied {
		t.Errorf("BOT_TOKEN = %v, want the proposed value after the approved execution", got)
	}
	// A scoped read of the env still masks it.
	if _, out := pe.call(t, "GET", "/admin/api/v1/apps/"+pe.alpha+"/env", tok, ""); strings.Contains(jsonBody(t, out), proposalNewSecret) {
		t.Errorf("the scoped env read shows the secret value")
	}
}

func TestProposals_ExecuteTwice409(t *testing.T) {
	pe := newProposalEnv(t)
	tok, _ := pe.agent(t, "agent", []string{auth.ScopeDangerous}, pe.alpha)
	id := pe.propose(t, tok, "webhook_secret.rotate", pe.alpha, map[string]any{})
	if st, out := pe.approve(t, id, ""); st != 200 {
		t.Fatalf("approve: %d %v", st, out)
	}
	if st, out := pe.execute(t, tok, id); st != 200 {
		t.Fatalf("execute: %d %v", st, out)
	}
	hash1, _ := pe.apps.Get(pe.alpha)
	st, out := pe.execute(t, tok, id)
	if st != 409 || pe.errCode(out) != "proposal_already_executed" {
		t.Fatalf("second execute: %d %v, want 409 proposal_already_executed", st, out)
	}
	if hash2, _ := pe.apps.Get(pe.alpha); hash2.WebhookSecretHash != hash1.WebhookSecretHash {
		t.Errorf("the second execute rotated the secret again")
	}
}

func TestProposals_StaleAfterStateChange409(t *testing.T) {
	pe := newProposalEnv(t)
	tok, _ := pe.agent(t, "agent", []string{auth.ScopeDangerous}, pe.alpha)
	id := pe.propose(t, tok, "webhook_secret.rotate", pe.alpha, map[string]any{})
	if st, out := pe.approve(t, id, ""); st != 200 {
		t.Fatalf("approve: %d %v", st, out)
	}
	// The owner changes the app after approving.
	upd := `{"name":"alpha-renamed","binaryPath":"/opt/alpha/alpha","serviceName":"alpha.service","githubRepo":"owner/alpha","artifactName":"alpha"}`
	if st, out := pe.call(t, "PUT", "/admin/api/v1/apps/"+pe.alpha, "", upd); st != 200 {
		t.Fatalf("owner update: %d %v", st, out)
	}
	before, _ := pe.apps.Get(pe.alpha)

	st, out := pe.execute(t, tok, id)
	if st != 409 || pe.errCode(out) != "proposal_stale" {
		t.Fatalf("execute after a state change: %d %v, want 409 proposal_stale", st, out)
	}
	if after, _ := pe.apps.Get(pe.alpha); after.WebhookSecretHash != before.WebhookSecretHash {
		t.Errorf("a stale proposal rotated the secret")
	}
	stored, _ := pe.ps.Get(id)
	if stored.Status != "failed" || stored.FailureCode != "proposal_stale" {
		t.Errorf("stored = %s / %s, want failed / proposal_stale", stored.Status, stored.FailureCode)
	}
}

func TestProposals_Expired410(t *testing.T) {
	pe := newProposalEnv(t)
	tok, _ := pe.agent(t, "agent", []string{auth.ScopeDangerous}, pe.alpha)
	approved := pe.propose(t, tok, "webhook_secret.rotate", pe.alpha, map[string]any{})
	pending := pe.propose(t, tok, "webhook_secret.rotate", pe.alpha, map[string]any{})
	if st, out := pe.approve(t, approved, ""); st != 200 {
		t.Fatalf("approve: %d %v", st, out)
	}
	pe.now = pe.now.Add(31 * time.Minute) // the fake clock: approval did not extend the TTL

	if st, out := pe.execute(t, tok, approved); st != 410 || pe.errCode(out) != "proposal_expired" {
		t.Errorf("execute after the TTL: %d %v, want 410 proposal_expired", st, out)
	}
	if st, out := pe.approve(t, pending, ""); st != 410 || pe.errCode(out) != "proposal_expired" {
		t.Errorf("approve after the TTL: %d %v, want 410 proposal_expired", st, out)
	}
}

func TestProposals_TokenCannotApprove403(t *testing.T) {
	pe := newProposalEnv(t)
	tok, _ := pe.agent(t, "agent", []string{auth.ScopeDangerous, auth.ScopeAppsRead, auth.ScopeConfigWrite}, pe.alpha)
	legacy := legacyTokenFor(t, pe.scopedEnv)
	id := pe.propose(t, tok, "webhook_secret.rotate", pe.alpha, map[string]any{})

	for who, bearer := range map[string]string{"scoped": tok, "legacy_full": legacy} {
		for _, verb := range []string{"approve", "reject"} {
			st, out := pe.call(t, "POST", "/admin/api/v1/proposals/"+id+"/"+verb, bearer, "")
			if st != 403 {
				t.Errorf("%s token %s: %d %v, want 403", who, verb, st, out)
			}
		}
	}
	if stored, _ := pe.ps.Get(id); stored.Status != "pending" {
		t.Fatalf("a token decided the proposal: %s", stored.Status)
	}
	// Even a token that tries to execute a proposal nobody approved gets nothing.
	if st, out := pe.execute(t, tok, id); st != 409 || pe.errCode(out) != "proposal_not_approved" {
		t.Errorf("execute of a pending proposal: %d %v", st, out)
	}
	// The session needs the CSRF header like every cookie-authenticated mutation.
	st, out, _ := pe.rawSessionPost(t, "/admin/api/v1/proposals/"+id+"/approve", false)
	if st != 403 || pe.errCode(out) != "csrf_rejected" {
		t.Errorf("session approve without the CSRF header: %d %v, want 403 csrf_rejected", st, out)
	}
	// The pre-v1 alias namespace has no proposals.
	if st, _ := pe.call(t, "POST", "/admin/api/proposals/"+id+"/approve", "", ""); st != 404 {
		t.Errorf("pre-v1 alias of approve: %d, want 404", st)
	}
	if st, _ := pe.approve(t, id, ""); st != 200 {
		t.Errorf("the session could not approve: %d", st)
	}
}

func TestProposals_HighestNeedsReauth(t *testing.T) {
	pe := newProposalEnv(t)
	tok, _ := pe.agent(t, "agent", []string{auth.ScopeDangerous, auth.ScopeAppsRead}, pe.alpha)
	id := pe.propose(t, tok, "app.delete", pe.alpha, map[string]any{})
	if _, out := pe.call(t, "GET", "/admin/api/v1/proposals/"+id, tok, ""); out["class"] != "highest" {
		t.Fatalf("class of app.delete = %v, want highest", out["class"])
	}

	for name, password := range map[string]string{"no password": "", "wrong password": "not-the-password"} {
		st, out := pe.approve(t, id, password)
		if st != 403 || pe.errCode(out) != "reauth_required" {
			t.Errorf("approve with %s: %d %v, want 403 reauth_required", name, st, out)
		}
	}
	if stored, _ := pe.ps.Get(id); stored.Status != "pending" {
		t.Fatalf("a refused approval changed the status to %s", stored.Status)
	}
	st, out := pe.approve(t, id, sessionTestPassword)
	if st != 200 || out["status"] != "approved" {
		t.Fatalf("approve with the password: %d %v", st, out)
	}
	if stored, _ := pe.ps.Get(id); stored.ReauthAt == nil {
		t.Errorf("reauth_at was not recorded")
	}
	if st, out = pe.execute(t, tok, id); st != 200 {
		t.Fatalf("execute: %d %v", st, out)
	}
	if _, err := pe.apps.Get(pe.alpha); err == nil {
		t.Errorf("the approved app.delete left the app in place")
	}
}

// Wrong passwords on the approval count against the same limit as login (5 per 15 minutes).
func TestProposals_HighestReauthIsRateLimited(t *testing.T) {
	pe := newProposalEnv(t)
	tok, _ := pe.agent(t, "agent", []string{auth.ScopeDangerous}, pe.alpha)
	id := pe.propose(t, tok, "app.delete", pe.alpha, map[string]any{})
	for i := 0; i < 5; i++ {
		if st, out := pe.approve(t, id, fmt.Sprintf("wrong-%d", i)); st != 403 || pe.errCode(out) != "reauth_required" {
			t.Fatalf("attempt %d: %d %v, want 403 reauth_required", i, st, out)
		}
	}
	st, out := pe.approve(t, id, sessionTestPassword)
	if st != 429 || pe.errCode(out) != "rate_limited" {
		t.Errorf("attempt 6 (even with the right password): %d %v, want 429 rate_limited", st, out)
	}
	if stored, _ := pe.ps.Get(id); stored.Status != "pending" {
		t.Errorf("a rate-limited approval changed the status to %s", stored.Status)
	}
}

func TestProposals_NotOwner403(t *testing.T) {
	pe := newProposalEnv(t)
	owner, _ := pe.agent(t, "owner", []string{auth.ScopeDangerous, auth.ScopeAppsRead}, pe.alpha)
	other, _ := pe.agent(t, "other", []string{auth.ScopeDangerous, auth.ScopeAppsRead}, pe.alpha)
	id := pe.propose(t, owner, "webhook_secret.rotate", pe.alpha, map[string]any{})
	if st, out := pe.approve(t, id, ""); st != 200 {
		t.Fatalf("approve: %d %v", st, out)
	}
	before, _ := pe.apps.Get(pe.alpha)
	for _, c := range []struct{ method, path string }{
		{"POST", "/admin/api/v1/proposals/" + id + "/execute"},
		{"GET", "/admin/api/v1/proposals/" + id},
	} {
		st, out := pe.call(t, c.method, c.path, other, "")
		if st != 403 || pe.errCode(out) != "proposal_not_owner" {
			t.Errorf("another token %s %s: %d %v, want 403 proposal_not_owner", c.method, c.path, st, out)
		}
	}
	if after, _ := pe.apps.Get(pe.alpha); after.WebhookSecretHash != before.WebhookSecretHash {
		t.Errorf("another token's execute rotated the secret")
	}
	// The listing of the other token shows nothing of the owner's proposals.
	if _, out := pe.call(t, "GET", "/admin/api/v1/proposals", other, ""); len(appIDsOf(t, out["proposals"], "proposalId")) != 0 {
		t.Errorf("another token lists %v", out["proposals"])
	}
	if st, _ := pe.execute(t, owner, id); st != 200 {
		t.Errorf("the owner token could not execute after the refusals: %d", st)
	}
}

func TestProposals_ScopeRevokedBeforeExecute403(t *testing.T) {
	pe := newProposalEnv(t)
	tok, tokID := pe.agent(t, "agent", []string{auth.ScopeDangerous, auth.ScopeAppsRead}, pe.alpha)
	id := pe.propose(t, tok, "webhook_secret.rotate", pe.alpha, map[string]any{})
	if st, out := pe.approve(t, id, ""); st != 200 {
		t.Fatalf("approve: %d %v", st, out)
	}
	before, _ := pe.apps.Get(pe.alpha)
	pe.setScopes(t, tokID, auth.ScopeAppsRead) // the owner took the dangerous scope away

	st, out := pe.execute(t, tok, id)
	if st != 403 || pe.errCode(out) != "insufficient_scope" {
		t.Fatalf("execute after the scope was revoked: %d %v, want 403 insufficient_scope", st, out)
	}
	if after, _ := pe.apps.Get(pe.alpha); after.WebhookSecretHash != before.WebhookSecretHash {
		t.Errorf("a token without the scope executed the action")
	}
}

func TestProposals_CreateValidationAndGrant(t *testing.T) {
	pe := newProposalEnv(t)
	tok, _ := pe.agent(t, "agent", []string{auth.ScopeDangerous, auth.ScopeAppsRead}, pe.alpha)
	plain, _ := pe.agent(t, "plain", []string{auth.ScopeAppsRead, auth.ScopeDeploy}, pe.alpha)
	post := func(bearer, body string) (int, map[string]any) {
		return pe.call(t, "POST", "/admin/api/v1/proposals", bearer, body)
	}

	if st, out := post(plain, `{"action":"webhook_secret.rotate","appId":"`+pe.alpha+`","params":{},"reason":"r"}`); st != 403 || pe.errCode(out) != "insufficient_scope" {
		t.Errorf("a token without dangerous/secrets:write: %d %v, want 403 insufficient_scope", st, out)
	}
	if st, out := post("", `{"action":"webhook_secret.rotate","appId":"`+pe.alpha+`","params":{},"reason":"r"}`); st != 403 {
		t.Errorf("a session creating a proposal: %d %v, want 403 (there is no token to execute it)", st, out)
	}
	if st, out := post(tok, `{"action":"webhook_secret.rotate","appId":"`+pe.beta+`","params":{},"reason":"r"}`); st != 404 {
		t.Errorf("an app outside the grant: %d %v, want 404", st, out)
	}
	for name, body := range map[string]string{
		"unknown action":  `{"action":"rm.rf","params":{},"reason":"r"}`,
		"unknown field":   `{"action":"webhook_secret.rotate","appId":"` + pe.alpha + `","params":{},"reason":"r","extra":1}`,
		"empty reason":    `{"action":"webhook_secret.rotate","appId":"` + pe.alpha + `","params":{},"reason":""}`,
		"missing params":  `{"action":"webhook_secret.rotate","appId":"` + pe.alpha + `","reason":"r"}`,
		"reason too long": `{"action":"webhook_secret.rotate","appId":"` + pe.alpha + `","params":{},"reason":"` + strings.Repeat("a", 1001) + `"}`,
		"not json":        `nope`,
	} {
		if st, out := post(tok, body); st != 400 {
			t.Errorf("%s: %d %v, want 400", name, st, out)
		}
	}
	if st, out := pe.call(t, "GET", "/admin/api/v1/proposals?status=bogus", tok, ""); st != 400 {
		t.Errorf("list with an unknown status: %d %v, want 400", st, out)
	}
	if st, out := pe.call(t, "GET", "/admin/api/v1/proposals/no-such-id", tok, ""); st != 404 {
		t.Errorf("get of an unknown proposal: %d %v, want 404", st, out)
	}
}

func TestProposals_SecretValueNeverReturned(t *testing.T) {
	pe := newProposalEnv(t)
	tok, _ := pe.agent(t, "agent", []string{auth.ScopeSecretsWrite, auth.ScopeConfigWrite, auth.ScopeAppsRead, auth.ScopeAuditRead}, pe.alpha)
	id := pe.propose(t, tok, "env.secret_set", pe.alpha, map[string]any{"name": "BOT_TOKEN", "value": proposalNewSecret})
	rejected := pe.propose(t, tok, "env.secret_set", pe.alpha, map[string]any{"name": "BOT_TOKEN", "value": proposalNewSecret + "-2"})

	pe.call(t, "GET", "/admin/api/v1/proposals", tok, "")
	pe.call(t, "GET", "/admin/api/v1/proposals", "", "")
	pe.call(t, "GET", "/admin/api/v1/proposals/"+id, tok, "")
	if st, out := pe.call(t, "POST", "/admin/api/v1/proposals/"+rejected+"/reject", "", ""); st != 200 {
		t.Fatalf("reject: %d %v", st, out)
	}
	if held, _ := pe.ps.SecretPayload(rejected); held != "" {
		t.Errorf("a rejected proposal still holds the secret value")
	}
	pe.approve(t, id, "")
	pe.execute(t, tok, id)
	pe.call(t, "GET", "/admin/api/v1/proposals?status=executed", tok, "")
	pe.call(t, "GET", "/admin/api/v1/audit", "", "")
	pe.call(t, "GET", "/admin/api/v1/audit", tok, "")
	if st, out := pe.call(t, "GET", "/admin/api/v1/apps/"+pe.alpha+"/env", tok, ""); st != 200 {
		t.Fatalf("scoped env read: %d %v", st, out)
	}

	for _, secret := range []string{proposalNewSecret, proposalNewSecret + "-2"} {
		for i, body := range pe.seen {
			if strings.Contains(body, secret) {
				t.Fatalf("response #%d carries the secret value %q: %s", i, secret, body)
			}
		}
		rows, _, err := pe.audit.List(store.AuditFilter{}, 0, 500)
		mutevMust(t, err)
		for _, r := range rows {
			if strings.Contains(r.ParamsJSON, secret) || strings.Contains(r.Target, secret) || strings.Contains(r.FailureCode, secret) {
				t.Fatalf("audit row %s of %s carries the secret value: %+v", r.Event, r.AppID, r)
			}
		}
		var stored string
		mutevMust(t, pe.db.QueryRow(`SELECT group_concat(params_json || result_json || secret_payload || reason, '|') FROM proposals`).Scan(&stored))
		if strings.Contains(stored, secret) {
			t.Fatalf("the proposals table still carries the secret value: %s", stored)
		}
		if strings.Contains(pe.logs.String(), secret) {
			t.Fatalf("the log carries the secret value")
		}
	}
	if !strings.Contains(strings.Join(pe.seen, " "), ops.Fingerprint(proposalNewSecret)) {
		t.Errorf("no answer shows the fingerprint %s of the proposed value", ops.Fingerprint(proposalNewSecret))
	}
}

// One audit event per step, each with its proposal id; an execution is one helper row plus
// ONE result row named after the action (contracts/proposals.md §8).
func TestProposals_AuditEventsDistinct(t *testing.T) {
	pe := newProposalEnv(t)
	tok, tokID := pe.agent(t, "agent", []string{auth.ScopeDangerous}, pe.alpha)

	executed := pe.propose(t, tok, "webhook_secret.rotate", pe.alpha, map[string]any{})
	rejected := pe.propose(t, tok, "webhook_secret.rotate", pe.alpha, map[string]any{})
	expiring := pe.propose(t, tok, "webhook_secret.rotate", pe.alpha, map[string]any{})
	pe.now = pe.now.Add(time.Minute)
	if st, out := pe.approve(t, executed, ""); st != 200 {
		t.Fatalf("approve: %d %v", st, out)
	}
	if st, out := pe.call(t, "POST", "/admin/api/v1/proposals/"+rejected+"/reject", "", ""); st != 200 {
		t.Fatalf("reject: %d %v", st, out)
	}
	if st, out := pe.execute(t, tok, executed); st != 200 {
		t.Fatalf("execute: %d %v", st, out)
	}
	pe.now = pe.now.Add(40 * time.Minute)
	if ids, err := pe.api.Sweep(); err != nil || len(ids) != 1 || ids[0] != expiring {
		t.Fatalf("Sweep = %v, %v, want only %s", ids, err, expiring)
	}

	rows, _, err := pe.audit.List(store.AuditFilter{}, 0, 500)
	mutevMust(t, err)
	byProposal := map[string][]string{}
	actor := map[string]string{}
	for _, r := range rows {
		if r.ProposalID != "" {
			byProposal[r.ProposalID] = append(byProposal[r.ProposalID], r.Event)
			actor[r.ProposalID+"/"+r.Event] = r.ActorKind
		}
	}
	for _, evs := range byProposal {
		sort.Strings(evs)
	}
	want := map[string][]string{
		executed: {"app.secret_rotated", "proposal.approved", "proposal.created", "proposal.execute.attempted"},
		rejected: {"proposal.created", "proposal.rejected"},
		expiring: {"proposal.created", "proposal.expired"},
	}
	for id, evs := range want {
		if got := strings.Join(byProposal[id], ","); got != strings.Join(evs, ",") {
			t.Errorf("audit events of %s:\n got  %s\n want %s", id, got, strings.Join(evs, ","))
		}
	}
	if actor[expired(expiring)] != auth.ActorSystem {
		t.Errorf("proposal.expired actor = %q, want system", actor[expired(expiring)])
	}
	if actor[executed+"/proposal.created"] != auth.ActorToken || actor[executed+"/proposal.approved"] != auth.ActorSession {
		t.Errorf("actors: created=%q approved=%q, want token / session", actor[executed+"/proposal.created"], actor[executed+"/proposal.approved"])
	}
	for _, r := range rows {
		if r.Event == "app.secret_rotated" && (r.ProposalID != executed || r.TokenID != tokID || r.Outcome != store.AuditOK) {
			t.Errorf("the result row of the execution = %+v, want the token %s, proposal %s, outcome ok", r, tokID, executed)
		}
	}
}

func expired(id string) string { return id + "/proposal.expired" }

// A failed execution is audited as the action's event with outcome failed.
func TestProposals_FailedExecutionIsAudited(t *testing.T) {
	pe := newProposalEnv(t)
	tok, _ := pe.agent(t, "agent", []string{auth.ScopeDangerous, auth.ScopeConfigWrite}, pe.alpha)
	restore := deploy.SetRunSystemctlForTest(func(name string, args ...string) ([]byte, error) { return []byte("boom"), fmt.Errorf("exit status 1") })
	t.Cleanup(restore)
	id := pe.propose(t, tok, "service.stop", pe.alpha, map[string]any{})
	if st, out := pe.approve(t, id, ""); st != 200 {
		t.Fatalf("approve: %d %v", st, out)
	}
	if st, out := pe.execute(t, tok, id); st < 400 {
		t.Fatalf("execute with a failing systemctl: %d %v, want an error", st, out)
	}
	if stored, _ := pe.ps.Get(id); stored.Status != "failed" || stored.FailureCode == "" {
		t.Errorf("stored = %s / %q, want failed with a code", stored.Status, stored.FailureCode)
	}
	rows, _, _ := pe.audit.List(store.AuditFilter{}, 0, 500)
	var attempted, results int
	for _, r := range rows {
		if r.ProposalID != id {
			continue
		}
		switch {
		case r.Event == "proposal.execute.attempted":
			attempted++
		case strings.HasPrefix(r.Event, "service.control") && r.Outcome == store.AuditFailed:
			results++
		}
	}
	if attempted != 1 || results != 1 {
		t.Errorf("audit rows of the failed execution: attempted=%d failed-results=%d, want 1 and 1", attempted, results)
	}
}
