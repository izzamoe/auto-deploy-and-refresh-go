package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/izzamoe/auto-deploy/internal/admin"
	"github.com/izzamoe/auto-deploy/internal/admission"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/cancel"
	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/github"
	"github.com/izzamoe/auto-deploy/internal/gitlab"
	"github.com/izzamoe/auto-deploy/internal/mcp"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 D (FR-018, FR-021, NFR-009, SC-005, NC-14): every request to a mutation route of
// the production route set (RegisterAll, aliases included, plus /webhook) produces exactly
// one audit RESULT row (rows "<event>.attempted" written before a dangerous host action are
// counted apart), with the token, the actor kind, the request id and the informative
// X-Agent-Name; denials by the middleware (401/403/429) are rows too.

type auditEnv struct {
	h        *server.Hertz
	db       *sql.DB
	appID    string
	jobID    string
	secret   string // webhook secret of the app
	cookie   string
	full     *store.APIToken // scoped, every scope, every app
	fullTok  string
	narrow   *store.APIToken // scoped apps:read on the app
	narrowTk string
}

func newAuditEnv(t *testing.T) *auditEnv {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(deploy.SetSystemdUnitDirForTest(filepath.Join(dir, "units")))
	t.Cleanup(deploy.SetRunSystemctlForTest(func(string, ...string) ([]byte, error) { return []byte("active\n"), nil }))
	t.Cleanup(deploy.SetRunJournalctlForTest(func(...string) ([]byte, error) { return []byte("log\n"), nil }))
	db, err := sql.Open("sqlite", filepath.Join(dir, "audit.db"))
	must(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	q, err := store.NewDeployQueue(db, 10)
	must(t, err)
	must(t, q.Migrate())
	apps, err := store.NewAppStore(db)
	must(t, err)
	users, err := store.NewAdminUserStore(db)
	must(t, err)
	must(t, store.Migrate(db))
	sessions, err := store.NewAdminSessionStore(db)
	must(t, err)
	tokens, err := store.NewAPITokenStore(db)
	must(t, err)
	envStore, err := store.NewAppEnvStore(db)
	must(t, err)
	argsStore, err := store.NewAppArgsStore(db)
	must(t, err)
	ghStore, err := store.NewGitHubConfigStore(db)
	must(t, err)
	tgStore, err := store.NewTelegramConfigStore(db)
	must(t, err)
	audit, err := store.NewAuditStore(db)
	must(t, err)
	proposalStore, err := store.NewProposalStore(db)
	must(t, err)
	t.Cleanup(auth.SetAuditSink(audit))

	user, err := users.CreateUser("admin", "correct-horse-battery-staple", false)
	must(t, err)
	mgr, err := auth.NewManager(auth.SessionConfig{Key: bytes.Repeat([]byte{0x41}, 32), Secure: true}, users, sessions)
	must(t, err)
	iss, err := mgr.Issue(user, "127.0.0.1", "audit-test")
	must(t, err)
	ips := auth.NewClientIPResolver(nil)
	authMW := auth.Middleware(auth.MiddlewareConfig{Sessions: mgr, Tokens: tokens, TokenLimiter: auth.NewWindow(auth.TokenFailureMax, auth.TokenFailureWindow, nil), ClientIP: ips,
		JobApp: func(id string) (string, bool) {
			j, err := q.GetJob(id)
			if err != nil {
				return "", false
			}
			return j.AppID, true
		}})
	tracker := progress.NewProgressTracker()
	hub := admin.NewAdminEventHub(tracker)
	cancelSvc := cancel.NewCancelService(q)
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	gh := github.NewClient("")
	gl := gitlab.NewClient("", "")
	glStore, err := store.NewGitLabConfigStore(db)
	must(t, err)
	h := server.New(server.WithDisablePrintRoute(true))
	admin.SetupMiddlewareWithOptions(h, admin.SecurityHeadersConfig{})
	pass := func(ctx context.Context, c *app.RequestContext) { c.Next(ctx) }
	RegisterAll(h, Deps{
		AuthMW: authMW, PublicPage: pass, ClientIPs: ips, Admission: admission.NewAdmissionService(apps, q),
		Session:     admin.NewSessionHandler(admin.SessionHandlerConfig{Sessions: mgr, Users: users, Limiter: auth.NewLoginLimiter(nil), ClientIP: ips}),
		Tokens:      admin.NewTokensHandler(tokens),
		EventHub:    hub,
		Account:     admin.NewAccountHandler(users, mgr, ""),
		Telegram:    admin.NewTelegramConfigHandler(ctx, tgStore, filepath.Join(dir, "tg.json"), nil),
		GitHub:      admin.NewGitHubConfigHandler(ghStore, gh, ""),
		GitLab:      admin.NewGitLabConfigHandler(glStore, gl, "", ""),
		AppEnv:      admin.NewAppEnvHandler(apps, envStore),
		AppArgs:     admin.NewAppArgsHandler(apps, argsStore),
		AdminAPI:    admin.NewAdminAPIHandler(apps, q, tracker, cancelSvc),
		Releases:    admin.NewReleasesHandler(apps, gh, gl),
		ServiceUnit: admin.NewServiceUnitAdminHandler(apps, envStore, argsStore),
		SystemLogs:  admin.NewSystemLogsHandler("auto-deploy.service"),
		Proposals:   admin.NewProposalsHandler(ops.NewProposals(ops.ProposalsConfig{Store: proposalStore, Apps: apps}), auth.NewReauth(users, 5, 15*time.Minute, nil)),
		MCP:         mcp.NewServer(mcp.Config{Auth: auth.NewTokenAuthenticator(tokens, users, nil), ClientIPs: ips}),
	})

	e := &auditEnv{h: h, db: db, secret: "audit-webhook-secret-0123456789abcdef", cookie: mgr.CookieName() + "=" + iss.Token}
	a, err := apps.Create("alpha", e.secret, "/opt/alpha/alpha", "alpha.service", "owner/alpha", "alpha")
	must(t, err)
	e.appID = a.ID
	must(t, q.Enqueue(a.ID, "v1.0.0"))
	must(t, db.QueryRow(`SELECT id FROM deploy_jobs WHERE app_id = ?`, a.ID).Scan(&e.jobID))
	mk := func(name string, scopes, ids []string) (*store.APIToken, string) {
		full, hash, prefix, err := auth.GenerateToken()
		must(t, err)
		exp := time.Now().Add(time.Hour)
		tok := &store.APIToken{ID: "tok-" + name, UserID: user.ID, Name: name, TokenHash: hash, Prefix: prefix, Kind: store.TokenKindScoped, Scopes: scopes, AppIDs: ids, ExpiresAt: &exp}
		must(t, tokens.Create(tok))
		return tok, full
	}
	e.full, e.fullTok = mk("full", auth.AllScopes(), []string{"*"})
	e.narrow, e.narrowTk = mk("narrow", []string{auth.ScopeAppsRead}, []string{a.ID})
	return e
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (e *auditEnv) concrete(template string) string {
	parts := strings.Split(template, "/")
	for i, p := range parts {
		switch {
		case p == ":job_id":
			parts[i] = e.jobID
		case p == ":id" && i > 0 && parts[i-1] == "history":
			parts[i] = e.jobID
		case p == ":id" && i > 0 && parts[i-1] == "tokens":
			parts[i] = "tok-unknown"
		case p == ":id", p == ":app_id":
			parts[i] = e.appID
		case p == ":action":
			parts[i] = "restart"
		case p == ":name":
			parts[i] = "BOT_TOKEN"
		case strings.HasPrefix(p, "*"):
			parts[i] = "x"
		}
	}
	return strings.Join(parts, "/")
}

type auditRow struct {
	Event, ActorKind, TokenID, AgentName, Outcome, ParamsJSON string
}

func (e *auditEnv) rows(t *testing.T, requestID string) []auditRow {
	t.Helper()
	r, err := e.db.Query(`SELECT event, actor_kind, token_id, agent_name, outcome, params_json FROM audit_log WHERE request_id = ? AND event NOT LIKE '%.attempted' ORDER BY id`, requestID)
	must(t, err)
	defer r.Close()
	var out []auditRow
	for r.Next() {
		var a auditRow
		must(t, r.Scan(&a.Event, &a.ActorKind, &a.TokenID, &a.AgentName, &a.Outcome, &a.ParamsJSON))
		out = append(out, a)
	}
	return out
}

func (e *auditEnv) send(method, path, requestID string, hdr map[string]string, body string) int {
	hs := []ut.Header{{Key: "X-Request-ID", Value: requestID}, {Key: "Content-Type", Value: "application/json"}}
	for k, v := range hdr {
		hs = append(hs, ut.Header{Key: k, Value: v})
	}
	return ut.PerformRequest(e.h.Engine, method, "http://app.test"+path, &ut.Body{Body: strings.NewReader(body), Len: len(body)}, hs...).Result().StatusCode()
}

func TestAudit_EveryMutationOneRow(t *testing.T) {
	e := newAuditEnv(t)
	// The webhook (deploy token) first: the loop below toggles the app off.
	if st := e.send("POST", "/webhook", "audit-webhook", map[string]string{"Authorization": "Bearer " + e.secret}, `{"tag":"v9.0.0"}`); st != 202 {
		t.Fatalf("webhook: %d", st)
	}
	if rows := e.rows(t, "audit-webhook"); len(rows) != 1 || rows[0].ActorKind != "deploy_token" || rows[0].Outcome != "ok" {
		t.Errorf("webhook rows = %+v, want one ok row of a deploy_token", rows)
	}
	raw, err := os.ReadFile("testdata/routes.golden")
	must(t, err)
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		method, template, _ := strings.Cut(line, " ")
		if method != "POST" && method != "PUT" && method != "PATCH" && method != "DELETE" {
			continue
		}
		if template == "/mcp" {
			// 003 FR-037 (HANDOFF §6f.2): /mcp is a JSON-RPC endpoint, not a mutating REST route.
			// One POST carries a tool call that may mutate or only read; a read is not audited
			// (contracts/mcp-tools.md §1) and a mutation is audited by the service layer (ops),
			// with the token, not by a per-request row. The replacement for this sweep is
			// TestAudit_MCPToolCalls (every tool: a mutating one writes exactly one row with
			// its token_id, a reading one writes none). GET/DELETE answer 405 and write nothing.
			continue
		}
		path := e.concrete(template)
		public := template == "/admin/api/v1/session" && method == "POST" || template == "/webhook"
		for _, who := range []struct {
			tok *store.APIToken
			val string
		}{{e.full, e.fullTok}, {e.narrow, e.narrowTk}} {
			n++
			rid := fmt.Sprintf("audit-%d", n)
			status := e.send(method, path, rid, map[string]string{"Authorization": "Bearer " + who.val, "X-Agent-Name": "agent-x"}, "{}")
			rows := e.rows(t, rid)
			if len(rows) != 1 {
				t.Errorf("%s %s (%s): status %d, %d audit result rows, want exactly 1: %+v", method, path, who.tok.Name, status, len(rows), rows)
				continue
			}
			if public {
				continue
			}
			if r := rows[0]; r.TokenID != who.tok.ID || r.ActorKind != "token" || r.AgentName != "agent-x" {
				t.Errorf("%s %s (%s): row %+v, want token %s, actor token, agent agent-x", method, path, who.tok.Name, r, who.tok.ID)
			}
			if status >= 400 && rows[0].Outcome == "ok" {
				t.Errorf("%s %s (%s): status %d recorded as ok", method, path, who.tok.Name, status)
			}
		}
	}
	if n < 100 {
		t.Fatalf("only %d mutation requests ran", n)
	}

	// A request without credentials.
	e.send("POST", "/admin/api/v1/apps/"+e.appID+"/toggle", "audit-anon", nil, "{}")
	if rows := e.rows(t, "audit-anon"); len(rows) != 1 || rows[0].Outcome != "denied" || rows[0].ActorKind != "anonymous" {
		t.Errorf("unauthenticated mutation rows = %+v, want one denied row", rows)
	}
}

// A retry is audited as deploy.retry (NC-14), and app.updated lists the changed fields
// without their values.
func TestAudit_RetryAndUpdateEvents(t *testing.T) {
	e := newAuditEnv(t)
	if _, err := e.db.Exec(`UPDATE deploy_jobs SET status = 'failed' WHERE id = ?`, e.jobID); err != nil {
		t.Fatal(err)
	}
	st := e.send("POST", "/admin/api/v1/history/"+e.jobID+"/retry", "audit-retry", map[string]string{"Authorization": "Bearer " + e.fullTok}, "{}")
	if rows := e.rows(t, "audit-retry"); len(rows) != 1 || rows[0].Event != "deploy.retry" {
		t.Errorf("retry (status %d) rows = %+v, want one deploy.retry", st, rows)
	}
	browser := map[string]string{"Cookie": e.cookie, "X-Admin-Request": "true", "Sec-Fetch-Site": "same-origin"}
	body := `{"name":"renamed","binaryPath":"/opt/alpha/alpha","serviceName":"alpha.service","githubRepo":"owner/alpha","artifactName":"alpha"}`
	if st := e.send("PUT", "/admin/api/v1/apps/"+e.appID, "audit-update", browser, body); st != 200 {
		t.Fatalf("session update: %d", st)
	}
	rows := e.rows(t, "audit-update")
	if len(rows) != 1 || rows[0].Event != "app.updated" || !strings.Contains(rows[0].ParamsJSON, `"name"`) || strings.Contains(rows[0].ParamsJSON, "renamed") {
		t.Errorf("update rows = %+v, want one app.updated listing the field name only", rows)
	}
}
