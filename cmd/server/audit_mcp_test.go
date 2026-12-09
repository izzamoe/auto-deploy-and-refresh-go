package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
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

// 003 T090 (FR-018, contracts/mcp-tools.md §1; replaces the /mcp exclusion of
// TestAudit_EveryMutationOneRow, HANDOFF §6f.2): through the real HTTP path and the global audit
// middleware, a tool call that changes something writes exactly one result row (the event of the
// action, the token, params.channel=mcp and params.tool); a tool that only reads writes none; a
// transport refusal (401) is a denied row; GET and DELETE /mcp write nothing.

type mcpAudit struct {
	h     *server.Hertz
	db    *sql.DB
	token string
	tokID string
	appID string
	app   string
}

func newMCPAuditEnv(t *testing.T) *mcpAudit {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(deploy.SetSystemdUnitDirForTest(filepath.Join(dir, "units")))
	db, err := sql.Open("sqlite", filepath.Join(dir, "mcp-audit.db"))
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
	flags, err := store.NewEnvFlagsStore(db)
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
	versions, err := store.NewConfigVersionStore(db)
	must(t, err)
	t.Cleanup(auth.SetAuditSink(audit))

	user, err := users.CreateUser("admin", "correct-horse-battery-staple", false)
	must(t, err)
	mgr, err := auth.NewManager(auth.SessionConfig{Key: bytes.Repeat([]byte{0x42}, 32), Secure: true}, users, sessions)
	must(t, err)
	ips := auth.NewClientIPResolver(nil)
	authMW := auth.Middleware(auth.MiddlewareConfig{Sessions: mgr, Tokens: tokens, TokenLimiter: auth.NewWindow(auth.TokenFailureMax, auth.TokenFailureWindow, nil), ClientIP: ips})

	waiter := ops.NewJobWaiter(q, ops.WaitOptions{MaxHold: 30 * time.Millisecond, PerCredential: 4, Global: 32})
	t.Cleanup(q.AddJobObserver(waiter))
	envOps := ops.NewEnv(apps, envStore)
	envOps.SetFlags(flags)
	svcDetails := func(string) deploy.ServiceDetails {
		return deploy.ServiceDetails{ActiveState: "active", SubState: "running"}
	}
	services := &mcp.Services{
		Apps: apps, Queue: q, Waiter: waiter,
		Context: ops.NewContext(apps, q, envStore, flags, argsStore, ops.ContextConfig{
			Version: "test", Service: svcDetails,
			Inspect: func(store.App) deploy.UnitInspection { return deploy.UnitInspection{} },
		}),
		Diagnose: ops.NewDiagnose(ops.DiagnoseConfig{Apps: apps, Jobs: q}),
		Rollback: ops.NewRollback(ops.RollbackConfig{Apps: apps, Queue: q}),
		ConfigApply: ops.NewConfigApply(ops.ConfigApplyConfig{Apps: apps, Env: envOps, EnvStore: envStore, Flags: flags, Args: argsStore, Versions: versions, Queue: q,
			Inspect: func(store.App) deploy.UnitInspection { return deploy.UnitInspection{} }}),
		Env: envOps, Args: argsStore,
		Proposals:      ops.NewProposals(ops.ProposalsConfig{Store: proposalStore, Apps: apps}),
		Feedback:       store.NewFeedbackStore(db),
		Audit:          audit,
		Idempotency:    store.NewIdempotencyStore(db),
		ServiceDetails: svcDetails,
		ServiceControl: func(appID, action string, before, after func()) (*ops.ControlResult, error) {
			a, _ := apps.Get(appID)
			if before != nil {
				before()
			}
			return &ops.ControlResult{App: a, Status: "active"}, nil
		},
		ServiceLog: func(string, int, int) (string, bool, error) { return "line\n", false, nil },
	}

	tracker := progress.NewProgressTracker()
	gh := github.NewClient("")
	gl := gitlab.NewClient("", "")
	glStore, err := store.NewGitLabConfigStore(db)
	must(t, err)
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	h := server.New(server.WithDisablePrintRoute(true))
	admin.SetupMiddlewareWithOptions(h, admin.SecurityHeadersConfig{})
	pass := func(ctx context.Context, c *app.RequestContext) { c.Next(ctx) }
	RegisterAll(h, Deps{
		AuthMW: authMW, PublicPage: pass, ClientIPs: ips, Admission: admission.NewAdmissionService(apps, q),
		Session:     admin.NewSessionHandler(admin.SessionHandlerConfig{Sessions: mgr, Users: users, Limiter: auth.NewLoginLimiter(nil), ClientIP: ips}),
		Tokens:      admin.NewTokensHandler(tokens),
		EventHub:    admin.NewAdminEventHub(tracker),
		Account:     admin.NewAccountHandler(users, mgr, ""),
		Telegram:    admin.NewTelegramConfigHandler(ctx, tgStore, filepath.Join(dir, "tg.json"), nil),
		GitHub:      admin.NewGitHubConfigHandler(ghStore, gh, ""),
		GitLab:      admin.NewGitLabConfigHandler(glStore, gl, "", ""),
		AppEnv:      admin.NewAppEnvHandler(apps, envStore),
		AppArgs:     admin.NewAppArgsHandler(apps, argsStore),
		AdminAPI:    admin.NewAdminAPIHandler(apps, q, tracker, cancel.NewCancelService(q)),
		Releases:    admin.NewReleasesHandler(apps, gh, gl),
		ServiceUnit: admin.NewServiceUnitAdminHandler(apps, envStore, argsStore),
		SystemLogs:  admin.NewSystemLogsHandler("auto-deploy.service"),
		Proposals:   admin.NewProposalsHandler(services.Proposals, auth.NewReauth(users, 5, 15*time.Minute, nil)),
		MCP:         mcp.NewServer(mcp.Config{Auth: auth.NewTokenAuthenticator(tokens, users, nil), ClientIPs: ips, Tools: mcp.NewToolRegistry(mcp.NewHandlers(services))}),
	})

	a, err := apps.Create("alpha", "audit-mcp-secret-0123456789abcdef", "/opt/alpha/alpha", "alpha.service", "owner/alpha", "alpha")
	must(t, err)
	for _, tag := range []string{"v1.0.0", "v2.0.0"} { // two releases that ran, for rollback_to previous
		id, err := q.EnqueueManualWithID(a.ID, tag)
		must(t, err)
		_, _, err = q.DequeueNext(a.ID)
		must(t, err)
		_, err = q.MarkTerminal(store.TerminalUpdate{ID: id, Status: "succeeded", ArtifactSHA256: "sha-" + tag})
		must(t, err)
	}
	full, hash, prefix, err := auth.GenerateToken()
	must(t, err)
	exp := time.Now().Add(time.Hour)
	tok := &store.APIToken{ID: "tok-mcp", UserID: user.ID, Name: "agent", TokenHash: hash, Prefix: prefix, Kind: store.TokenKindScoped, Scopes: auth.AllScopes(), AppIDs: []string{"*"}, ExpiresAt: &exp}
	must(t, tokens.Create(tok))
	return &mcpAudit{h: h, db: db, token: full, tokID: tok.ID, appID: a.ID, app: "alpha"}
}

func (e *mcpAudit) call(t *testing.T, requestID, tool, args string) int {
	t.Helper()
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"autodeploy_%s","arguments":%s}}`, tool, args)
	hs := []ut.Header{
		{Key: "X-Request-ID", Value: requestID}, {Key: "Content-Type", Value: "application/json"}, {Key: "Accept", Value: "application/json"},
		{Key: "MCP-Protocol-Version", Value: mcp.Version20250618}, {Key: "Authorization", Value: "Bearer " + e.token}, {Key: "X-Agent-Name", Value: "agent-x"},
	}
	resp := ut.PerformRequest(e.h.Engine, "POST", "http://app.test/mcp", &ut.Body{Body: strings.NewReader(body), Len: len(body)}, hs...).Result()
	var out struct {
		Error *struct{} `json:"error"`
	}
	_ = json.Unmarshal(resp.Body(), &out)
	if resp.StatusCode() != 200 || out.Error != nil {
		t.Fatalf("%s: status %d body %s", tool, resp.StatusCode(), resp.Body())
	}
	return resp.StatusCode()
}

func (e *mcpAudit) rows(t *testing.T, requestID string) []auditRow {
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

func TestAudit_MCPToolCalls(t *testing.T) {
	e := newMCPAuditEnv(t)
	app := e.app
	calls := []struct {
		tool, args string
		event      string // "" = a read: no row
	}{
		{"get_context", `{}`, ""},
		{"get_app_context", `{"app":"` + app + `"}`, ""},
		{"get_deploy", `{"jobId":"nope"}`, ""},
		{"preflight", `{"app":"` + app + `","tag":"v1.0.0"}`, ""},
		{"diagnose_failed_deploy", `{"app":"` + app + `"}`, ""},
		{"get_logs", `{"app":"` + app + `"}`, ""},
		{"get_proposal", `{"proposalId":"nope"}`, ""},
		{"list_audit", `{}`, ""},
		{"service", `{"app":"` + app + `","action":"status"}`, ""},

		{"deploy_and_wait", `{"app":"` + app + `","tag":"v3.0.0","timeoutSec":1,"preflight":false}`, "deploy.manual"},
		{"rollback_to", `{"app":"` + app + `","target":"v1.0.0","reason":"audit test","timeoutSec":1}`, "deploy.rollback_requested"},
		{"set_config", `{"app":"` + app + `","envSet":{"MODE":"blue"}}`, "app.env_changed"},
		{"service", `{"app":"` + app + `","action":"restart"}`, "service.control"},
		{"propose", `{"action":"service.stop","app":"` + app + `","params":{},"reason":"audit test"}`, "proposal.created"}, // refused: no such action wired here; still one row
		{"execute_proposal", `{"proposalId":"nope"}`, "proposal.executed"},
		{"submit_feedback", `{"text":"a note for the owner","requestId":"audit-fb"}`, "agent.feedback_submitted"},
	}
	for i, c := range calls {
		rid := fmt.Sprintf("mcp-audit-%d", i)
		e.call(t, rid, c.tool, c.args)
		rows := e.rows(t, rid)
		if c.event == "" {
			if len(rows) != 0 {
				t.Errorf("%s (read): %d audit rows, want none: %+v", c.tool, len(rows), rows)
			}
			continue
		}
		if len(rows) != 1 {
			t.Errorf("%s: %d audit result rows, want exactly 1: %+v", c.tool, len(rows), rows)
			continue
		}
		r := rows[0]
		if r.Event != c.event || r.ActorKind != "token" || r.TokenID != e.tokID || r.AgentName != "agent-x" {
			t.Errorf("%s: row = %+v, want event %s from token %s", c.tool, r, c.event, e.tokID)
		}
		var params map[string]any
		_ = json.Unmarshal([]byte(r.ParamsJSON), &params)
		if params["channel"] != "mcp" || params["tool"] != c.tool {
			t.Errorf("%s: params = %s, want channel=mcp and tool=%s", c.tool, r.ParamsJSON, c.tool)
		}
	}
}

func TestAudit_MCPTransportRefusalsAndUnusedMethods(t *testing.T) {
	e := newMCPAuditEnv(t)
	send := func(method, rid, bearer string) int {
		hs := []ut.Header{{Key: "X-Request-ID", Value: rid}, {Key: "Content-Type", Value: "application/json"}, {Key: "Accept", Value: "application/json"}, {Key: "MCP-Protocol-Version", Value: mcp.Version20250618}}
		if bearer != "" {
			hs = append(hs, ut.Header{Key: "Authorization", Value: "Bearer " + bearer})
		}
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
		return ut.PerformRequest(e.h.Engine, method, "http://app.test/mcp", &ut.Body{Body: strings.NewReader(body), Len: len(body)}, hs...).Result().StatusCode()
	}
	if st := send("POST", "mcp-denied", ""); st != 401 {
		t.Fatalf("no token: %d", st)
	}
	if rows := e.rows(t, "mcp-denied"); len(rows) != 1 || rows[0].Outcome != "denied" {
		t.Errorf("a refused transport request is one denied row: %+v", rows)
	}
	if st := send("POST", "mcp-list", e.token); st != 200 {
		t.Fatalf("tools/list: %d", st)
	}
	if rows := e.rows(t, "mcp-list"); len(rows) != 0 {
		t.Errorf("tools/list is a read: %+v", rows)
	}
	for _, m := range []string{"GET", "DELETE"} {
		rid := "mcp-" + strings.ToLower(m)
		if st := send(m, rid, e.token); st != 405 {
			t.Fatalf("%s /mcp: %d, want 405", m, st)
		}
		if rows := e.rows(t, rid); len(rows) != 0 {
			t.Errorf("%s /mcp wrote rows: %+v", m, rows)
		}
	}
}
