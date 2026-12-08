package admin

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 M (FR-056, T099): an agent registers an app with the proposal app.register. The rules are
// checked when the proposal is made (400), the owner approves with the password (highest class),
// and the token that proposed it executes it once: the app, its unit, and the webhook secret
// ONCE. Nothing is created before the approval.

func registerEnv(t *testing.T) *proposalEnv {
	t.Helper()
	units := filepath.Join(t.TempDir(), "units")
	mutevMust(t, os.MkdirAll(units, 0o755))
	t.Cleanup(deploy.SetSystemdUnitDirForTest(units))
	t.Cleanup(deploy.SetRunSystemctlForTest(func(string, ...string) ([]byte, error) { return []byte("ok\n"), nil }))
	pe := newProposalEnv(t)
	reg := ops.NewRegister(ops.RegisterConfig{Apps: pe.apps, Service: ops.NewService(pe.apps, pe.env, nil),
		LookupUser: func(n string) (*user.User, error) {
			if n == "svc-queue" {
				return &user.User{Username: n}, nil
			}
			return nil, user.UnknownUserError(n)
		}})
	actions := NewProposalActions(ProposalActionDeps{API: pe.scopedEnv.api, Register: reg})
	pe.ops = ops.NewProposals(ops.ProposalsConfig{Store: pe.ps, Apps: pe.apps, Actions: actions, Now: func() time.Time { return pe.now }})
	pe.api.ops = pe.ops // the routes are bound to this handler: give it the service that knows app.register
	return pe
}

func registerParams() map[string]any {
	return map[string]any{"name": "queue-worker", "serviceName": "queue-worker.service", "binaryPath": "/opt/queue-worker/queue-worker",
		"githubRepo": "acme/queue-worker", "artifactName": "queue-worker-linux", "runAsUser": "svc-queue", "hardening": true,
		"args": []string{"--queue=default"}, "env": []map[string]string{{"name": "LOG_LEVEL", "value": "info"}}}
}

func TestRegisterREST_ProposeRefusesRootAndMissingUsersAndUnhardened(t *testing.T) {
	pe := registerEnv(t)
	tok, _ := pe.agent(t, "agent", []string{auth.ScopeDangerous, auth.ScopeAppsRead}, "*")
	for name, mutate := range map[string]func(map[string]any){
		"root":         func(p map[string]any) { p["runAsUser"] = "root" },
		"absent user":  func(p map[string]any) { delete(p, "runAsUser") },
		"unknown user": func(p map[string]any) { p["runAsUser"] = "nobody-here" },
		"unhardened":   func(p map[string]any) { p["hardening"] = false },
		"under /root":  func(p map[string]any) { p["binaryPath"] = "/root/q/q" },
	} {
		t.Run(name, func(t *testing.T) {
			p := registerParams()
			mutate(p)
			body := jsonBody(t, map[string]any{"action": "app.register", "params": p, "reason": "register the worker"})
			st, out := pe.call(t, "POST", "/admin/api/v1/proposals", tok, body)
			if st != 400 || pe.errCode(out) != "validation_failed" {
				t.Errorf("%s: %d %v, want 400 validation_failed", name, st, out)
			}
		})
	}
	// With the explicit override the same proposal is accepted (and the owner sees it).
	p := registerParams()
	p["hardening"] = false
	p["override"] = map[string]any{"hardening": true}
	id := pe.propose(t, tok, "app.register", "", p)
	_, view := pe.call(t, "GET", "/admin/api/v1/proposals/"+id, tok, "")
	if view["class"] != "highest" {
		t.Errorf("class = %v, want highest", view["class"])
	}
	if raw := jsonBody(t, view); !strings.Contains(raw, "override") {
		t.Errorf("the diff does not show the override: %s", raw)
	}
}

func TestRegisterREST_ApproveThenExecuteCreatesTheAppOnceAndShowsTheSecretOnce(t *testing.T) {
	pe := registerEnv(t)
	tok, _ := pe.agent(t, "agent", []string{auth.ScopeDangerous, auth.ScopeAppsRead}, "*")
	id := pe.propose(t, tok, "app.register", "", registerParams())
	if list, _ := pe.apps.List(); len(list) != 2 { // the two apps of the fixture
		t.Fatalf("an app was created by the proposal alone: %d apps", len(list))
	}
	if st, out := pe.approve(t, id, ""); st != 403 || pe.errCode(out) != "reauth_required" {
		t.Fatalf("approve without the password: %d %v", st, out)
	}
	if st, out := pe.approve(t, id, sessionTestPassword); st != 200 {
		t.Fatalf("approve: %d %v", st, out)
	}
	st, out := pe.execute(t, tok, id)
	if st != 200 {
		t.Fatalf("execute: %d %v", st, out)
	}
	res, _ := out["result"].(map[string]any)
	secret, _ := res["webhookSecret"].(string)
	if secret == "" || res["secretShownOnce"] != true {
		t.Fatalf("result = %v, want a webhookSecret shown once", res)
	}
	if url, _ := res["webhookUrl"].(string); !strings.HasSuffix(url, "/webhook") {
		t.Errorf("webhookUrl = %q", url)
	}
	if snip, _ := res["ciSnippet"].(string); snip == "" || strings.Contains(snip, secret) {
		t.Errorf("ciSnippet = %q (it must be filled and never carry the secret)", snip)
	}
	app, _ := pe.apps.GetBySecretHash(store.HashSecret(secret))
	if app == nil || app.Name != "queue-worker" || !app.Hardening || app.RunAsUser != "svc-queue" {
		t.Fatalf("app = %+v", app)
	}
	// the secret is shown once: not in the proposal, not in a second read
	if _, view := pe.call(t, "GET", "/admin/api/v1/proposals/"+id, tok, ""); strings.Contains(jsonBody(t, view), secret) {
		t.Error("the proposal view repeats the webhook secret")
	}
	if st, out = pe.execute(t, tok, id); st != 409 {
		t.Errorf("second execute: %d %v, want 409", st, out)
	}
	for _, raw := range pe.seen[len(pe.seen)-1:] {
		if strings.Contains(raw, secret) {
			t.Error("a later answer repeats the secret")
		}
	}
}
