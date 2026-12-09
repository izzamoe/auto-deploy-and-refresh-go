package admin

import (
	"strings"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 P (FR-058, T101): outgoing webhooks over REST. The owner (session or legacy_full) manages
// them directly; a scoped token proposes outgoing_webhook.config instead. The HMAC key is shown
// once and never listed, logged or audited.

type outgoingEnv struct {
	*proposalEnv
	webhooks *store.OutgoingWebhookStore
}

func newOutgoingEnv(t *testing.T) *outgoingEnv {
	t.Helper()
	pe := newProposalEnv(t)
	ws, err := store.NewOutgoingWebhookStore(pe.db)
	mutevMust(t, err)
	h := NewOutgoingWebhooksHandler(ws)
	RegisterOutgoingWebhookRoutesHertz(pe.h, h, pe.mw)
	actions := append(NewProposalActions(ProposalActionDeps{API: pe.scopedEnv.api}), NewOutgoingWebhookAction(h))
	pe.ops = ops.NewProposals(ops.ProposalsConfig{Store: pe.ps, Apps: pe.apps, Actions: actions, Now: func() time.Time { return pe.now }})
	pe.api.ops = pe.ops
	return &outgoingEnv{proposalEnv: pe, webhooks: ws}
}

const hookURL = "https://hooks.example.test/in?token=url-token-0123456789"

func createBody(t *testing.T, url string, events ...string) string {
	body := map[string]any{"url": url}
	if len(events) > 0 {
		body["events"] = events
	}
	return jsonBody(t, body)
}

func TestOutgoingREST_SessionCreatesListsAndDeletes(t *testing.T) {
	e := newOutgoingEnv(t)
	st, out, raw := e.do(t, "POST", "/admin/api/v1/outgoing-webhooks", "", createBody(t, hookURL, "deploy.finished"))
	if st != 201 {
		t.Fatalf("create: %d %s", st, raw)
	}
	secret, _ := out["secret"].(string)
	wh, _ := out["webhook"].(map[string]any)
	if len(secret) < 32 || wh["id"] == "" || wh["enabled"] != true || wh["url"] != hookURL {
		t.Fatalf("created = %v", out)
	}
	if evs, _ := wh["events"].([]any); len(evs) != 1 || evs[0] != "deploy.finished" {
		t.Errorf("events = %v", wh["events"])
	}
	st, list, raw := e.do(t, "GET", "/admin/api/v1/outgoing-webhooks", "", "")
	if st != 200 {
		t.Fatalf("list: %d %s", st, raw)
	}
	if hooks, _ := list["webhooks"].([]any); len(hooks) != 1 {
		t.Errorf("list = %v", list)
	}
	if strings.Contains(raw, secret) || strings.Contains(raw, `"secret"`) {
		t.Errorf("the list carries the secret: %s", raw)
	}
	id, _ := wh["id"].(string)
	if st, out, raw = e.do(t, "DELETE", "/admin/api/v1/outgoing-webhooks/"+id, "", ""); st != 200 || strings.Contains(raw, secret) {
		t.Fatalf("delete: %d %s", st, raw)
	}
	if st, out, _ = e.do(t, "DELETE", "/admin/api/v1/outgoing-webhooks/"+id, "", ""); st != 404 || e.errCode(out) != "not_found" {
		t.Errorf("second delete: %d %v", st, out)
	}
}

func TestOutgoingREST_CreateRefusesBadInput(t *testing.T) {
	e := newOutgoingEnv(t)
	for name, body := range map[string]string{
		"http":        createBody(t, "http://hooks.example.test/in"),
		"loopback":    createBody(t, "http://127.0.0.1:9/in"),
		"user info":   createBody(t, "https://user:pw@hooks.example.test/in"),
		"empty":       createBody(t, ""),
		"bad event":   createBody(t, "https://hooks.example.test/in", "deploy.exploded"),
		"extra field": `{"url":"https://hooks.example.test/in","secret":"mine"}`,
		"not json":    `{`,
	} {
		st, out, raw := e.do(t, "POST", "/admin/api/v1/outgoing-webhooks", "", body)
		if st != 400 {
			t.Errorf("%s: %d %s, want 400", name, st, raw)
		}
		if name != "not json" && name != "extra field" && e.errCode(out) != "validation_failed" {
			t.Errorf("%s: code = %v", name, out["code"])
		}
	}
	if list, _ := e.webhooks.List(); len(list) != 0 {
		t.Errorf("a refused request created %d webhooks", len(list))
	}
}

func TestOutgoingREST_TheNumberOfWebhooksIsBounded(t *testing.T) {
	e := newOutgoingEnv(t)
	for i := 0; i < store.MaxOutgoingWebhooks; i++ {
		if st, out, raw := e.do(t, "POST", "/admin/api/v1/outgoing-webhooks", "", createBody(t, "https://hooks.example.test/in")); st != 201 {
			t.Fatalf("create %d: %d %v %s", i, st, out, raw)
		}
	}
	st, out, _ := e.do(t, "POST", "/admin/api/v1/outgoing-webhooks", "", createBody(t, "https://hooks.example.test/in"))
	if st != 400 || e.errCode(out) != "validation_failed" {
		t.Errorf("one too many: %d %v", st, out)
	}
}

func TestOutgoingREST_AScopedTokenGetsApprovalRequiredNotAWebhook(t *testing.T) {
	e := newOutgoingEnv(t)
	dangerous, _ := e.agent(t, "agent", []string{auth.ScopeDangerous, auth.ScopeAppsRead}, "*")
	plain, _ := e.agent(t, "plain", []string{auth.ScopeConfigWrite, auth.ScopeAppsRead}, "*")
	st, out := e.call(t, "POST", "/admin/api/v1/outgoing-webhooks", dangerous, createBody(t, "https://hooks.example.test/in"))
	if st != 403 || e.errCode(out) != "approval_required" {
		t.Fatalf("dangerous token: %d %v, want 403 approval_required", st, out)
	}
	checkProposeWith(t, "POST outgoing-webhooks", out, "outgoing_webhook.config", "")
	if st, out = e.call(t, "POST", "/admin/api/v1/outgoing-webhooks", plain, createBody(t, "https://hooks.example.test/in")); st != 403 || e.errCode(out) != "insufficient_scope" {
		t.Errorf("token without dangerous: %d %v, want 403 insufficient_scope", st, out)
	}
	if st, out = e.call(t, "DELETE", "/admin/api/v1/outgoing-webhooks/anything", dangerous, ""); st != 403 || e.errCode(out) != "approval_required" {
		t.Errorf("delete with a dangerous token: %d %v", st, out)
	}
	if st, out = e.call(t, "GET", "/admin/api/v1/outgoing-webhooks", dangerous, ""); st != 403 || e.errCode(out) != "forbidden" {
		t.Errorf("a scoped token lists webhooks: %d %v, want 403 forbidden", st, out)
	}
	if list, _ := e.webhooks.List(); len(list) != 0 {
		t.Errorf("a scoped token made %d webhooks", len(list))
	}
}

func TestOutgoingREST_ProposeApproveExecuteCreatesItOnceAndShowsTheSecretOnce(t *testing.T) {
	e := newOutgoingEnv(t)
	tok, _ := e.agent(t, "agent", []string{auth.ScopeDangerous, auth.ScopeAppsRead}, "*")
	id := e.propose(t, tok, "outgoing_webhook.config", "", map[string]any{"op": "create", "url": hookURL, "events": []string{"deploy.finished", "crashloop.detected"}})
	if list, _ := e.webhooks.List(); len(list) != 0 {
		t.Fatalf("a proposal alone created a webhook")
	}
	if st, out := e.approve(t, id, ""); st != 200 {
		t.Fatalf("approve: %d %v", st, out)
	}
	st, out := e.execute(t, tok, id)
	if st != 200 {
		t.Fatalf("execute: %d %v", st, out)
	}
	res, _ := out["result"].(map[string]any)
	secret, _ := res["secret"].(string)
	if len(secret) < 32 || res["secretShownOnce"] != true {
		t.Fatalf("result = %v, want the secret once", res)
	}
	if list, _ := e.webhooks.List(); len(list) != 1 || strings.Join(list[0].Events, ",") != "crashloop.detected,deploy.finished" {
		t.Fatalf("webhooks = %+v", list)
	}
	if _, view := e.call(t, "GET", "/admin/api/v1/proposals/"+id, tok, ""); strings.Contains(jsonBody(t, view), secret) {
		t.Error("the proposal view repeats the secret")
	}
	if st, out = e.execute(t, tok, id); st != 409 {
		t.Errorf("second execute: %d %v, want 409", st, out)
	}
	for i, raw := range e.seen[len(e.seen)-1:] {
		if strings.Contains(raw, secret) {
			t.Errorf("answer #%d repeats the secret", i)
		}
	}

	// deleting goes the same way
	whID := ""
	if list, _ := e.webhooks.List(); len(list) == 1 {
		whID = list[0].ID
	}
	did := e.propose(t, tok, "outgoing_webhook.config", "", map[string]any{"op": "delete", "webhookId": whID})
	e.approve(t, did, "")
	if st, out = e.execute(t, tok, did); st != 200 {
		t.Fatalf("execute delete: %d %v", st, out)
	}
	if list, _ := e.webhooks.List(); len(list) != 0 {
		t.Errorf("the webhook is still there: %+v", list)
	}
}

func TestOutgoingREST_AProposalIsRefusedWhenItsParamsAreBad(t *testing.T) {
	e := newOutgoingEnv(t)
	tok, _ := e.agent(t, "agent", []string{auth.ScopeDangerous, auth.ScopeAppsRead}, "*")
	for name, params := range map[string]map[string]any{
		"http":         {"op": "create", "url": "http://hooks.example.test/in"},
		"unknown op":   {"op": "rotate"},
		"no op":        {"url": "https://hooks.example.test/in"},
		"delete no id": {"op": "delete"},
		"create + id":  {"op": "create", "url": "https://hooks.example.test/in", "webhookId": "x"},
		"extra":        {"op": "create", "url": "https://hooks.example.test/in", "secret": "mine"},
		"bad event":    {"op": "create", "url": "https://hooks.example.test/in", "events": []string{"nope"}},
	} {
		body := jsonBody(t, map[string]any{"action": "outgoing_webhook.config", "params": params, "reason": "tell the team"})
		if st, out := e.call(t, "POST", "/admin/api/v1/proposals", tok, body); st != 400 || e.errCode(out) != "validation_failed" {
			t.Errorf("%s: %d %v, want 400 validation_failed", name, st, out)
		}
	}
	// an unknown webhook is refused when it is proposed
	body := jsonBody(t, map[string]any{"action": "outgoing_webhook.config", "params": map[string]any{"op": "delete", "webhookId": "nope"}, "reason": "clean up"})
	if st, out := e.call(t, "POST", "/admin/api/v1/proposals", tok, body); st != 404 {
		t.Errorf("delete of an unknown webhook: %d %v, want 404", st, out)
	}
}

func TestOutgoingREST_AuditRowsNameTheEventAndNeverCarryTheSecretOrTheURLQuery(t *testing.T) {
	e := newOutgoingEnv(t)
	_, out, _ := e.do(t, "POST", "/admin/api/v1/outgoing-webhooks", "", createBody(t, hookURL))
	secret, _ := out["secret"].(string)
	wh, _ := out["webhook"].(map[string]any)
	e.do(t, "DELETE", "/admin/api/v1/outgoing-webhooks/"+wh["id"].(string), "", "")
	rows, _, err := e.audit.List(store.AuditFilter{}, 0, 100)
	mutevMust(t, err)
	seen := map[string]bool{}
	for _, r := range rows {
		seen[r.Event] = true
		for _, v := range []string{secret, "url-token-0123456789"} {
			if strings.Contains(r.ParamsJSON, v) || strings.Contains(r.Target, v) {
				t.Errorf("audit row %s carries %q: %+v", r.Event, v, r)
			}
		}
	}
	if !seen["outgoing_webhook.created"] || !seen["outgoing_webhook.deleted"] {
		t.Errorf("events = %v, want outgoing_webhook.created and .deleted", seen)
	}
}
