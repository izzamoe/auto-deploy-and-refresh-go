package admin

import (
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// The release provider of PR #4 through the 003 app paths (merge brief D): an agent's app.create
// and app.update_sensitive proposals carry `provider` (default github, the stored one for an
// update), are validated with PR #4's rules (GitLab project path vs GitHub owner/repo, no digest
// for GitLab) and a provider switch is a highest-class change, like pointing the app at another
// repository.

func (pe *proposalEnv) runApproved(t *testing.T, tok, action, appID string, params map[string]any) map[string]any {
	t.Helper()
	id := pe.propose(t, tok, action, appID, params)
	if _, view := pe.call(t, "GET", "/admin/api/v1/proposals/"+id, tok, ""); view["class"] != "highest" {
		t.Fatalf("%s %v: class %v, want highest", action, params, view["class"])
	}
	if st, out := pe.approve(t, id, sessionTestPassword); st != 200 {
		t.Fatalf("approve %s: %d %v", action, st, out)
	}
	st, out := pe.execute(t, tok, id)
	if st != 200 {
		t.Fatalf("execute %s: %d %v", action, st, out)
	}
	return out
}

func (pe *proposalEnv) proposeStatus(t *testing.T, tok, action, appID string, params map[string]any) (int, map[string]any) {
	t.Helper()
	body := map[string]any{"action": action, "params": params, "reason": "needed for the release"}
	if appID != "" {
		body["appId"] = appID
	}
	return pe.call(t, "POST", "/admin/api/v1/proposals", tok, jsonBody(t, body))
}

func appNamed(t *testing.T, apps *store.AppStore, name string) *store.App {
	t.Helper()
	list, err := apps.List()
	mutevMust(t, err)
	for i := range list {
		if list[i].Name == name {
			return &list[i]
		}
	}
	t.Fatalf("no app named %s", name)
	return nil
}

func TestMergeProvider_AppCreateProposal(t *testing.T) {
	pe := newProposalEnv(t)
	tok, _ := pe.agent(t, "agent", []string{auth.ScopeDangerous, auth.ScopeAppsRead}, "*")
	gitlabApp := map[string]any{"name": "s3gw", "binaryPath": "/opt/s3gw/s3gw", "serviceName": "s3gw.service",
		"githubRepo": "group/sub/s3gw", "artifactName": "s3gw", "provider": "gitlab"}
	out := pe.runApproved(t, tok, "app.create", "", gitlabApp)
	result, _ := out["result"].(map[string]any)
	if app, _ := result["app"].(map[string]any); app == nil || app["provider"] != "gitlab" {
		t.Errorf("execute answered result %v, want an app with provider gitlab", result)
	}
	a := appNamed(t, pe.apps, "s3gw")
	if a.Provider != store.ProviderGitLab || a.GithubRepo != "group/sub/s3gw" || a.RequireDigest {
		t.Fatalf("created app: provider %q repo %q requireDigest %v, want gitlab group/sub/s3gw false", a.Provider, a.GithubRepo, a.RequireDigest)
	}

	// Without a provider the app is a GitHub app (owner/repo), as before the merge.
	ghApp := map[string]any{"name": "web", "binaryPath": "/opt/web/web", "serviceName": "web.service", "githubRepo": "owner/web", "artifactName": "web"}
	pe.runApproved(t, tok, "app.create", "", ghApp)
	if a := appNamed(t, pe.apps, "web"); a.Provider != store.ProviderGitHub || !a.RequireDigest {
		t.Errorf("app without provider: provider %q requireDigest %v, want github true (Q-14 default)", a.Provider, a.RequireDigest)
	}

	for name, params := range map[string]map[string]any{
		"nested path without provider (github)": {"name": "x1", "binaryPath": "/opt/x1/x1", "serviceName": "x1.service", "githubRepo": "group/sub/x1", "artifactName": "x1"},
		"unknown provider":                      {"name": "x2", "binaryPath": "/opt/x2/x2", "serviceName": "x2.service", "githubRepo": "owner/x2", "artifactName": "x2", "provider": "bitbucket"},
		"gitlab with requireDigest":             {"name": "x3", "binaryPath": "/opt/x3/x3", "serviceName": "x3.service", "githubRepo": "group/x3", "artifactName": "x3", "provider": "gitlab", "requireDigest": true},
	} {
		if st, out := pe.proposeStatus(t, tok, "app.create", "", params); st != 400 {
			t.Errorf("app.create with %s: %d %v, want 400", name, st, out)
		}
	}
}

func TestMergeProvider_AppUpdateProposal(t *testing.T) {
	pe := newProposalEnv(t)
	tok, _ := pe.agent(t, "agent", []string{auth.ScopeDangerous, auth.ScopeConfigWrite, auth.ScopeAppsRead}, "*")
	mutevMust(t, pe.apps.UpdateSettings(pe.alpha, store.AppSettings{RequireDigest: true}))

	// The switch to GitLab with the project path: highest class (another source for the binary).
	pe.runApproved(t, tok, "app.update_sensitive", pe.alpha, map[string]any{"provider": "gitlab", "githubRepo": "group/sub/alpha"})
	a, err := pe.apps.Get(pe.alpha)
	mutevMust(t, err)
	if a.Provider != store.ProviderGitLab || a.GithubRepo != "group/sub/alpha" || a.RequireDigest {
		t.Fatalf("after the switch: provider %q repo %q requireDigest %v, want gitlab group/sub/alpha false", a.Provider, a.GithubRepo, a.RequireDigest)
	}
	var fields string
	mutevMust(t, pe.db.QueryRow(`SELECT params_json FROM audit_log WHERE event = ? AND app_id = ? ORDER BY id DESC LIMIT 1`, auth.EventAppUpdated, pe.alpha).Scan(&fields))
	if !strings.Contains(fields, "provider") {
		t.Errorf("the app.updated audit row does not name the provider change: %s", fields)
	}

	// A later change that names no provider keeps GitLab and validates the nested path for it.
	id := pe.propose(t, tok, "app.update_sensitive", pe.alpha, map[string]any{"serviceName": "alpha2.service"})
	if st, out := pe.approve(t, id, ""); st != 200 {
		t.Fatalf("approve a high-class rename: %d %v", st, out)
	}
	if st, out := pe.execute(t, tok, id); st != 200 {
		t.Fatalf("execute: %d %v", st, out)
	}
	if a, _ := pe.apps.Get(pe.alpha); a.Provider != store.ProviderGitLab || a.ServiceName != "alpha2.service" {
		t.Errorf("after a change without provider: %+v, want provider gitlab kept", a)
	}

	for name, params := range map[string]map[string]any{
		"github with the nested path": {"provider": "github"},
		"unknown provider":            {"provider": "bitbucket"},
		"gitlab with requireDigest":   {"requireDigest": true},
	} {
		if st, out := pe.proposeStatus(t, tok, "app.update_sensitive", pe.alpha, params); st != 400 {
			t.Errorf("app.update_sensitive %s: %d %v, want 400", name, st, out)
		}
	}
}
