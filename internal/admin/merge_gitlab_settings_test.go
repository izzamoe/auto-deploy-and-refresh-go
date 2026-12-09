package admin

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// The GitLab settings of PR #4 (/admin/api/v1/settings/gitlab) inside the 003 security model:
// the change is a dangerous action of the same class as the GitHub settings (a scoped token
// proposes gitlab.config, the owner approves with the password), reading is for sessions and
// legacy_full tokens only (global settings), every change writes ONE audit row, and the GitLab
// token never appears in a response, a proposal, the audit or the log.

const mergeGitLabToken = "glpat-SyntheticMergeToken0123456789"

type recordingGitLabClient struct {
	mu      sync.Mutex
	token   string
	baseURL string
}

func (c *recordingGitLabClient) SetToken(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.token = token
}

func (c *recordingGitLabClient) SetBaseURL(baseURL string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.baseURL = baseURL
}

func (c *recordingGitLabClient) current() (string, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.token, c.baseURL
}

type gitlabMergeEnv struct {
	*proposalEnv
	glStore  *store.GitLabConfigStore
	glClient *recordingGitLabClient
}

// newGitLabMergeEnv is newProposalEnv with the GitLab settings routes and the gitlab.config
// action wired the way main wires them (audit middleware, proposal service, password reauth).
func newGitLabMergeEnv(t *testing.T) *gitlabMergeEnv {
	t.Helper()
	e := newScopedEnv(t)
	pe := &proposalEnv{scopedEnv: e, now: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC), logs: &bytes.Buffer{}}
	audit, err := store.NewAuditStore(e.db)
	mutevMust(t, err)
	pe.audit = audit
	t.Cleanup(auth.SetAuditSink(audit))
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(pe.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	e.h.Use(auth.AuditMutations()) // for the routes registered below

	glStore, err := store.NewGitLabConfigStore(e.db)
	mutevMust(t, err)
	client := &recordingGitLabClient{}
	gl := NewGitLabConfigHandler(glStore, client, "", "")
	mutevMust(t, gl.Reload())
	RegisterGitLabRoutesHertz(e.h, gl, e.mw)

	ps, err := store.NewProposalStore(e.db)
	mutevMust(t, err)
	pe.ps = ps
	users, err := store.NewAdminUserStore(e.db)
	mutevMust(t, err)
	actions := NewProposalActions(ProposalActionDeps{API: e.api, GitLab: gl})
	pe.ops = ops.NewProposals(ops.ProposalsConfig{Store: ps, Apps: e.apps, Actions: actions, Now: func() time.Time { return pe.now }})
	pe.api = NewProposalsHandler(pe.ops, auth.NewReauth(users, 5, 15*time.Minute, nil))
	RegisterProposalRoutesHertz(e.h, pe.api, e.mw)
	return &gitlabMergeEnv{proposalEnv: pe, glStore: glStore, glClient: client}
}

func TestMergeGitLab_RouteClasses(t *testing.T) {
	put, ok := auth.ClassifyRoute("PUT", "/admin/api/v1/settings/gitlab")
	if !ok || put != auth.ClassScoped {
		t.Fatalf("PUT /settings/gitlab class = %v (decided %v), want a scoped-registry route", put, ok)
	}
	rule, ok := auth.ScopeRegistry["PUT /admin/api/v1/settings/gitlab"]
	if !ok || rule.Scope != auth.ScopeDangerous || !rule.Dangerous || rule.ProposalAction != "gitlab.config" {
		t.Fatalf("PUT /settings/gitlab rule = %+v (found %v), want dangerous with proposal gitlab.config", rule, ok)
	}
	github := auth.ScopeRegistry["POST /admin/api/v1/github"]
	if rule.Scope != github.Scope || rule.Dangerous != github.Dangerous {
		t.Errorf("GitLab settings class %+v differs from the GitHub settings class %+v", rule, github)
	}
	get, ok := auth.ClassifyRoute("GET", "/admin/api/v1/settings/gitlab")
	if !ok || get != auth.ClassLegacyOnly {
		t.Errorf("GET /settings/gitlab class = %v (decided %v), want legacy-only like GET /github", get, ok)
	}
}

func TestMergeGitLab_ScopedTokenGetsApprovalRequired(t *testing.T) {
	e := newGitLabMergeEnv(t)
	withDangerous, _ := e.agent(t, "agent", []string{auth.ScopeConfigWrite, auth.ScopeDangerous}, "*")
	without, _ := e.agent(t, "plain", []string{auth.ScopeConfigWrite, auth.ScopeAppsRead}, "*")
	body := jsonBody(t, map[string]any{"token": mergeGitLabToken})

	st, out := e.call(t, "PUT", "/admin/api/v1/settings/gitlab", withDangerous, body)
	if st != 403 || e.errCode(out) != "approval_required" {
		t.Fatalf("scoped PUT /settings/gitlab: %d %v, want 403 approval_required", st, out)
	}
	checkProposeWith(t, "PUT /settings/gitlab", out, "gitlab.config", "")
	if st, out = e.call(t, "PUT", "/admin/api/v1/settings/gitlab", without, body); st != 403 || e.errCode(out) != "insufficient_scope" {
		t.Errorf("scoped PUT without dangerous: %d %v, want 403 insufficient_scope", st, out)
	}
	if st, out = e.call(t, "GET", "/admin/api/v1/settings/gitlab", without, ""); st != 403 {
		t.Errorf("scoped GET /settings/gitlab: %d %v, want 403 (global settings are not for scoped tokens)", st, out)
	}
	if cfg, _ := e.glStore.Get(); cfg.Token != "" {
		t.Fatal("a refused scoped call stored a GitLab token")
	}
	// The session keeps PR #4's behaviour.
	if st, out = e.call(t, "PUT", "/admin/api/v1/settings/gitlab", "", body); st != 200 || out["tokenSet"] != true {
		t.Fatalf("session PUT: %d %v", st, out)
	}
	if st, out = e.call(t, "GET", "/admin/api/v1/settings/gitlab", legacyTokenFor(t, e.scopedEnv), ""); st != 200 {
		t.Errorf("legacy_full GET: %d %v, want 200", st, out)
	}
	e.assertNoTokenLeak(t)
}

func TestMergeGitLab_SessionChangeWritesOneAuditRow(t *testing.T) {
	e := newGitLabMergeEnv(t)
	before := e.auditCount(t, "settings.gitlab_changed")
	st, out := e.call(t, "PUT", "/admin/api/v1/settings/gitlab", "", jsonBody(t, map[string]any{"baseUrl": "https://gitlab.example.test", "token": mergeGitLabToken}))
	if st != 200 {
		t.Fatalf("session PUT: %d %v", st, out)
	}
	if got := e.auditCount(t, "settings.gitlab_changed") - before; got != 1 {
		t.Fatalf("audit rows settings.gitlab_changed = %d, want exactly 1", got)
	}
	if n := e.auditCount(t, "api.request"); n != 0 {
		t.Errorf("the GitLab change was also audited as an unnamed api.request (%d rows)", n)
	}
	if tok, base := e.glClient.current(); tok != mergeGitLabToken || base != "https://gitlab.example.test" {
		t.Errorf("the live client got base %q and the token=%v", base, tok == mergeGitLabToken)
	}
	e.assertNoTokenLeak(t)
}

func TestMergeGitLab_ProposalFlow(t *testing.T) {
	e := newGitLabMergeEnv(t)
	tok, _ := e.agent(t, "agent", []string{auth.ScopeDangerous, auth.ScopeAppsRead}, "*")
	id := e.propose(t, tok, "gitlab.config", "", map[string]any{"token": mergeGitLabToken, "baseUrl": "https://gitlab.example.test"})
	_, view := e.call(t, "GET", "/admin/api/v1/proposals/"+id, tok, "")
	if view["class"] != "highest" {
		t.Fatalf("class of gitlab.config = %v, want highest (same as github.config)", view["class"])
	}
	if st, out := e.approve(t, id, ""); st != 403 || e.errCode(out) != "reauth_required" {
		t.Fatalf("approve without the password: %d %v, want 403 reauth_required", st, out)
	}
	if st, out := e.approve(t, id, sessionTestPassword); st != 200 {
		t.Fatalf("approve: %d %v", st, out)
	}
	st, out := e.execute(t, tok, id)
	if st != 200 {
		t.Fatalf("execute: %d %v", st, out)
	}
	cfg, err := e.glStore.Get()
	if err != nil || cfg.Token != mergeGitLabToken || cfg.BaseURL != "https://gitlab.example.test" {
		t.Fatalf("stored GitLab config after execute: base %q token set %v err %v", cfg.BaseURL, cfg.Token == mergeGitLabToken, err)
	}
	if got, _ := e.glClient.current(); got != mergeGitLabToken {
		t.Error("the executed proposal did not reach the live GitLab client")
	}
	if e.auditCount(t, "settings.gitlab_changed") < 1 {
		t.Error("the executed gitlab.config wrote no settings.gitlab_changed audit row")
	}
	// Clearing is a proposal too.
	clear := e.propose(t, tok, "gitlab.config", "", map[string]any{"clearToken": true})
	if st, out := e.approve(t, clear, sessionTestPassword); st != 200 {
		t.Fatalf("approve clear: %d %v", st, out)
	}
	if st, out := e.execute(t, tok, clear); st != 200 {
		t.Fatalf("execute clear: %d %v", st, out)
	}
	if cfg, _ := e.glStore.Get(); cfg.Token != "" {
		t.Error("clearToken left the token stored")
	}
	// Invalid params are refused when proposing.
	for name, params := range map[string]map[string]any{
		"nothing":              {},
		"token and clear":      {"token": mergeGitLabToken, "clearToken": true},
		"bad base URL":         {"baseUrl": "ftp://gitlab.example.test"},
		"fingerprint as input": {"tokenFingerprint": "sha256:feedface"},
		"unknown field":        {"tokn": "x"},
	} {
		body := map[string]any{"action": "gitlab.config", "params": params, "reason": "needed for the release"}
		if st, out := e.call(t, "POST", "/admin/api/v1/proposals", tok, jsonBody(t, body)); st != 400 {
			t.Errorf("propose gitlab.config with %s: %d %v, want 400", name, st, out)
		}
	}
	e.assertNoTokenLeak(t)
}

func (e *gitlabMergeEnv) auditCount(t *testing.T, event string) int {
	t.Helper()
	var n int
	mutevMust(t, e.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE event = ?`, event).Scan(&n))
	return n
}

// assertNoTokenLeak: no response body, proposal row, audit row or log line carries the token.
func (e *gitlabMergeEnv) assertNoTokenLeak(t *testing.T) {
	t.Helper()
	for i, raw := range e.seen {
		if strings.Contains(raw, mergeGitLabToken) {
			t.Errorf("response %d carries the GitLab token: %s", i, raw)
		}
	}
	if strings.Contains(e.logs.String(), mergeGitLabToken) {
		t.Error("the log carries the GitLab token")
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM audit_log WHERE params_json LIKE '%' || ? || '%' OR target LIKE '%' || ? || '%'`,
		`SELECT COUNT(*) FROM proposals WHERE params_json LIKE '%' || ? || '%' OR result_json LIKE '%' || ? || '%'`,
	} {
		var n int
		mutevMust(t, e.db.QueryRow(q, mergeGitLabToken, mergeGitLabToken).Scan(&n))
		if n != 0 {
			t.Errorf("%d stored row(s) carry the GitLab token: %s", n, q)
		}
	}
}
