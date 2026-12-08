package admin

import (
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 G (FR-038, FR-061): GET /admin/api/v1/context and /apps/{appId}/context. The grant of
// the caller is reported, an app outside the grant is 404, and no secret value leaves.

func newContextEnv(t *testing.T) *scopedEnv {
	t.Helper()
	e := newScopedEnv(t)
	args, err := store.NewAppArgsStore(e.db)
	mutevMust(t, err)
	flags, err := store.NewEnvFlagsStore(e.db)
	mutevMust(t, err)
	c := ops.NewContext(e.apps, e.queue, e.env, flags, args, ops.ContextConfig{
		Version: "v-test", PublicURL: "https://deploy.example.test",
		Inspect: func(store.App) deploy.UnitInspection { return deploy.UnitInspection{Present: true, Managed: true} },
		Service: func(string) deploy.ServiceDetails {
			return deploy.ServiceDetails{ActiveState: "active", SubState: "running"}
		},
	})
	RegisterContextRoutesHertz(e.h, NewContextHandler(c), e.mw)
	return e
}

func TestAgentContext_GrantAndVisibleApps(t *testing.T) {
	e := newContextEnv(t)
	a, b := e.app(t, "alpha"), e.app(t, "beta")
	tok := e.token(t, []string{auth.ScopeAppsRead, auth.ScopeDeploy}, []string{a})

	status, body := e.get(t, "/admin/api/v1/context", tok)
	if status != 200 {
		t.Fatalf("context: %d %v", status, body)
	}
	if got := appIDsOf(t, body["apps"], "appId"); strings.Join(got, ",") != a {
		t.Errorf("apps = %v, want only %s (not %s)", got, a, b)
	}
	grant, _ := body["grant"].(map[string]any)
	if grant["kind"] != "scoped" || grant["tokenName"] != "agent" {
		t.Errorf("grant = %v", grant)
	}
	if scopes, _ := grant["scopes"].([]any); len(scopes) != 2 {
		t.Errorf("grant.scopes = %v", grant["scopes"])
	}
	if _, ok := body["pendingProposals"].([]any); !ok {
		t.Errorf("pendingProposals = %v, want an array", body["pendingProposals"])
	}
	if srv, _ := body["server"].(map[string]any); srv["version"] != "v-test" {
		t.Errorf("server = %v", srv)
	}

	// A token without apps:read still sees its own grant: any valid token may orient itself.
	only := e.token(t, []string{auth.ScopeDeploy}, []string{a})
	if status, _ := e.get(t, "/admin/api/v1/context", only); status != 200 {
		t.Errorf("context with a deploy-only token: %d, want 200 (FR-038: any valid token)", status)
	}

	// A session sees every app.
	if status, body := e.get(t, "/admin/api/v1/context", ""); status != 200 || len(appIDsOf(t, body["apps"], "appId")) != 2 {
		t.Errorf("session context: %d %v", status, body["apps"])
	}
}

func TestAppContext_ScopeAndSecrets(t *testing.T) {
	e := newContextEnv(t)
	a, b := e.app(t, "alpha"), e.app(t, "beta")
	mutevMust(t, e.env.Set(a, []store.EnvVar{{Name: "API_TOKEN", Value: "synthetic-token-value-9"}, {Name: "LOG_LEVEL", Value: "info"}}))
	e.job(t, a, "v1.0.0", true)
	tok := e.token(t, []string{auth.ScopeAppsRead}, []string{a})

	status, body := e.get(t, "/admin/api/v1/apps/"+a+"/context", tok)
	if status != 200 {
		t.Fatalf("app context: %d %v", status, body)
	}
	if app, _ := body["app"].(map[string]any); app["appId"] != a || app["unitManaged"] != true {
		t.Errorf("app = %v", app)
	}
	raw := ""
	for _, v := range body["env"].([]any) {
		m := v.(map[string]any)
		raw += m["name"].(string) + ","
		if m["name"] == "API_TOKEN" && (m["value"] != nil || m["secret"] != true || m["fingerprint"] == nil) {
			t.Errorf("secret variable in the context = %v, want null value + fingerprint", m)
		}
	}
	if !strings.Contains(raw, "LOG_LEVEL") {
		t.Errorf("env = %s, want the plain variable listed", raw)
	}
	if jobs, _ := body["recentJobs"].([]any); len(jobs) != 1 {
		t.Errorf("recentJobs = %v", body["recentJobs"])
	}

	if status, _ := e.get(t, "/admin/api/v1/apps/"+b+"/context", tok); status != 404 {
		t.Errorf("context of an app outside the grant: %d, want 404", status)
	}
	if status, _ := e.get(t, "/admin/api/v1/apps/"+a+"/context", e.token(t, []string{auth.ScopeDeploy}, []string{a})); status != 403 {
		t.Errorf("app context without apps:read: %d, want 403", status)
	}
	if status, _ := e.get(t, "/admin/api/v1/apps/nope/context", ""); status != 404 {
		t.Errorf("unknown app: %d, want 404", status)
	}
}
