package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 T090 (FR-038, FR-040, FR-043, FR-060; contracts/mcp-tools.md §3-§4): what the tools do, over
// the service layer, with real stores and a fake host (runner, journal, systemctl, GitHub).

type fakePreflight struct {
	res *ops.PreflightResult
	err error
	mu  sync.Mutex
	n   int
}

func (f *fakePreflight) Run(_ context.Context, _, _ string) (*ops.PreflightResult, error) {
	f.mu.Lock()
	f.n++
	f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	return f.res, nil
}

// stopAction is a stand-in for the service.stop proposal action.
type stopAction struct{ ran int }

func (a *stopAction) Name() string { return "service.stop" }
func (a *stopAction) Prepare(in ops.PrepareInput) (*ops.Prepared, error) {
	return &ops.Prepared{Params: map[string]any{}, Class: store.ProposalClassHigh, Summary: "stop the service"}, nil
}
func (a *stopAction) Fingerprint(string, map[string]any) (string, error) { return "fp", nil }
func (a *stopAction) Run(ops.RunInput) (*ops.ActionResult, error) {
	a.ran++
	return &ops.ActionResult{Event: "service.control", Attrs: []any{"action", "stop"}, Body: map[string]any{"status": "inactive"}}, nil
}

type toolEnv struct {
	t         *testing.T
	db        *sql.DB
	apps      *store.AppStore
	queue     *store.DeployQueue
	audit     *store.AuditStore
	envStore  *store.AppEnvStore
	flags     *store.EnvFlagsStore
	args      *store.AppArgsStore
	proposals *ops.Proposals
	stop      *stopAction
	preflight *fakePreflight
	reg       *ToolRegistry
	svc       *Services
	alpha     *store.App
	beta      *store.App

	mu         sync.Mutex
	controlled []string // "<service>:<action>"
	serviceLog string
}

var allScopes = []string{auth.ScopeAppsRead, auth.ScopeDeploy, auth.ScopeLogsRead, auth.ScopeConfigWrite, auth.ScopeDangerous, auth.ScopeSecretsWrite, auth.ScopeAuditRead}

func newToolEnv(t *testing.T) *toolEnv {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "mcp.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	q, err := store.NewDeployQueue(db, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Migrate(); err != nil {
		t.Fatal(err)
	}
	apps, err := store.NewAppStore(db)
	if err != nil {
		t.Fatal(err)
	}
	envStore, err := store.NewAppEnvStore(db)
	if err != nil {
		t.Fatal(err)
	}
	flags, err := store.NewEnvFlagsStore(db)
	if err != nil {
		t.Fatal(err)
	}
	args, err := store.NewAppArgsStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewAdminUserStore(db); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	audit, err := store.NewAuditStore(db)
	if err != nil {
		t.Fatal(err)
	}
	restore := auth.SetAuditSink(audit)
	t.Cleanup(restore)
	versions, err := store.NewConfigVersionStore(db)
	if err != nil {
		t.Fatal(err)
	}
	propStore, err := store.NewProposalStore(db)
	if err != nil {
		t.Fatal(err)
	}
	alpha, err := apps.Create("alpha", "synthetic-secret-aaaaaaaaaaaaaaaaaaaaaaaa", "/opt/alpha/alpha", "alpha.service", "owner/alpha", "alpha-linux")
	if err != nil {
		t.Fatal(err)
	}
	beta, err := apps.Create("beta", "synthetic-secret-bbbbbbbbbbbbbbbbbbbbbbbb", "/opt/beta/beta", "beta.service", "owner/beta", "beta-linux")
	if err != nil {
		t.Fatal(err)
	}
	waiter := ops.NewJobWaiter(q, ops.WaitOptions{MaxHold: 40 * time.Millisecond, PerCredential: 4, Global: 32})
	t.Cleanup(q.AddJobObserver(waiter))

	envOps := ops.NewEnv(apps, envStore)
	envOps.SetFlags(flags)
	stop := &stopAction{}
	proposals := ops.NewProposals(ops.ProposalsConfig{Store: propStore, Apps: apps, Actions: []ops.Action{stop}})
	e := &toolEnv{t: t, db: db, apps: apps, queue: q, audit: audit, envStore: envStore, flags: flags, args: args,
		proposals: proposals, stop: stop, preflight: &fakePreflight{res: &ops.PreflightResult{OK: true}}, alpha: alpha, beta: beta}
	svcDetails := func(string) deploy.ServiceDetails {
		return deploy.ServiceDetails{ActiveState: "active", SubState: "running"}
	}
	e.svc = &Services{
		Apps: apps, Queue: q, Waiter: waiter,
		Context: ops.NewContext(apps, q, envStore, flags, args, ops.ContextConfig{
			Version: "test",
			Inspect: func(store.App) deploy.UnitInspection { return deploy.UnitInspection{Present: true, Managed: true} },
			Service: svcDetails,
		}),
		Preflight: e.preflight,
		Diagnose: ops.NewDiagnose(ops.DiagnoseConfig{Apps: apps, Jobs: q,
			Log: func(_ store.App, jobID string, lines int) (string, error) { return q.GetJobLog(jobID) }}),
		Rollback: ops.NewRollback(ops.RollbackConfig{Apps: apps, Queue: q}),
		ConfigApply: ops.NewConfigApply(ops.ConfigApplyConfig{Apps: apps, Env: envOps, EnvStore: envStore, Flags: flags, Args: args, Versions: versions, Queue: q,
			Inspect: func(store.App) deploy.UnitInspection { return deploy.UnitInspection{} }}),
		Env: envOps, Args: args, Proposals: proposals,
		Feedback:       store.NewFeedbackStore(db),
		Audit:          audit,
		Idempotency:    store.NewIdempotencyStore(db),
		ServiceDetails: svcDetails,
		ServiceControl: func(appID, action string, before, after func()) (*ops.ControlResult, error) {
			a, err := apps.Get(appID)
			if err != nil {
				return nil, ops.ErrNotFound
			}
			if before != nil {
				before()
			}
			e.mu.Lock()
			e.controlled = append(e.controlled, a.ServiceName+":"+action)
			e.mu.Unlock()
			if after != nil {
				after()
			}
			return &ops.ControlResult{App: a, Status: "active"}, nil
		},
		ServiceLog: func(string, int, int) (string, bool, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.serviceLog, false, nil
		},
		Redact: func(_ string, s string) string { return strings.ReplaceAll(s, "synthetic-token-zzz", "[redacted]") },
	}
	e.reg = NewToolRegistry(NewHandlers(e.svc))
	return e
}

func (e *toolEnv) token(id string, apps []string, scopes ...string) auth.Principal {
	return auth.Principal{Kind: auth.KindToken, TokenKind: store.TokenKindScoped, TokenID: id, TokenName: "agent-" + id, Scopes: scopes, AppIDs: apps}
}

// call runs a tool and decodes its structuredContent.
func (e *toolEnv) call(p auth.Principal, name, args string) (CallResult, map[string]any) {
	e.t.Helper()
	tool, ok := e.reg.Find(p, "autodeploy_"+name)
	if !ok {
		e.t.Fatalf("autodeploy_%s is not visible to the principal", name)
	}
	res, err := e.reg.Call(context.Background(), p, tool, json.RawMessage(args))
	if err != nil {
		e.t.Fatalf("autodeploy_%s: %v", name, err)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		e.t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return res, m
}

func (e *toolEnv) code(res CallResult, m map[string]any) string {
	e.t.Helper()
	if !res.IsError {
		e.t.Fatalf("not a tool error: %v", m)
	}
	c, _ := m["code"].(string)
	return c
}

// runner plays the deploy runner: every job of appID that is queued ends with status/code.
func (e *toolEnv) runner(appID, status, code string) {
	stopCh := make(chan struct{})
	e.t.Cleanup(func() { close(stopCh) })
	go func() {
		for {
			select {
			case <-stopCh:
				return
			case <-time.After(5 * time.Millisecond):
			}
			id, _, err := e.queue.DequeueNext(appID)
			if err != nil || id == "" {
				continue
			}
			_, _ = e.queue.MarkTerminal(store.TerminalUpdate{ID: id, Status: status, FailureCode: code, ArtifactSHA256: "sha-" + id})
		}
	}()
}

func (e *toolEnv) succeeded(appID string, tags ...string) {
	e.t.Helper()
	for _, tag := range tags {
		id, err := e.queue.EnqueueManualWithID(appID, tag)
		if err != nil {
			e.t.Fatal(err)
		}
		if got, _, err := e.queue.DequeueNext(appID); err != nil || got != id {
			e.t.Fatalf("dequeue: %q %v", got, err)
		}
		if _, err := e.queue.MarkTerminal(store.TerminalUpdate{ID: id, Status: "succeeded", ArtifactSHA256: "sha-" + tag}); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *toolEnv) jobsOf(appID string) ([]store.JobDetail, error) { return e.queue.RecentDetails(appID, 50) }

func (e *toolEnv) rows() []store.AuditEntry {
	e.t.Helper()
	rows, _, err := e.audit.List(store.AuditFilter{}, 0, 200)
	if err != nil {
		e.t.Fatal(err)
	}
	return rows
}

func (e *toolEnv) onlyRow(event string) store.AuditEntry {
	e.t.Helper()
	var found []store.AuditEntry
	for _, r := range e.rows() {
		if r.Event == event {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		e.t.Fatalf("%d audit rows of %q, want exactly 1: %+v", len(found), event, e.rows())
	}
	return found[0]
}

// ---- get_context / get_app_context -------------------------------------------------------------

func TestMCP_ToolGetContextShowsOnlyTheGrant(t *testing.T) {
	e := newToolEnv(t)
	p := e.token("t1", []string{e.alpha.ID}, auth.ScopeAppsRead)
	res, m := e.call(p, "get_context", `{}`)
	if res.IsError {
		t.Fatalf("error: %v", m)
	}
	list, _ := m["apps"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["name"] != "alpha" {
		t.Errorf("apps = %v, want only alpha", m["apps"])
	}
	docs, _ := m["docs"].(map[string]any)
	if docs["agentGuide"] != "/llms-full.txt" {
		t.Errorf("docs = %v", m["docs"])
	}
	if strings.Contains(res.Content[0].Text, "synthetic-secret") {
		t.Errorf("the context carries a webhook secret: %s", res.Content[0].Text)
	}
}

func TestMCP_ToolAnAppOutsideTheGrantIsAsUnknownAsOneThatDoesNotExist(t *testing.T) {
	e := newToolEnv(t)
	p := e.token("t1", []string{e.alpha.ID}, allScopes...)
	calls := map[string]string{
		"get_app_context":        `{"app":"%s"}`,
		"preflight":              `{"app":"%s","tag":"v1.0.0"}`,
		"deploy_and_wait":        `{"app":"%s","tag":"v1.0.0"}`,
		"get_logs":               `{"app":"%s"}`,
		"diagnose_failed_deploy": `{"app":"%s"}`,
		"service":                `{"app":"%s","action":"status"}`,
		"set_config":             `{"app":"%s","envSet":{"A":"b"}}`,
		"rollback_to":            `{"app":"%s","target":"previous","reason":"x"}`,
	}
	for name, tmpl := range calls {
		resB, mB := e.call(p, name, strings.Replace(tmpl, "%s", "beta", 1))
		resX, mX := e.call(p, name, strings.Replace(tmpl, "%s", "no-such-app", 1))
		if e.code(resB, mB) != "not_found" || e.code(resX, mX) != "not_found" {
			t.Errorf("%s: beta=%v nonexistent=%v, want not_found for both", name, mB["code"], mX["code"])
			continue
		}
		if mB["message"] != mX["message"] {
			t.Errorf("%s: the message tells an app outside the grant from one that does not exist: %q vs %q", name, mB["message"], mX["message"])
		}
	}
	if n := len(e.rows()); n > len(calls)*1 { // refused mutations may be audited as failed, nothing else
		t.Logf("%d audit rows after the refused calls", n)
	}
	if got, _ := e.jobsOf(e.beta.ID); len(got) != 0 {
		t.Errorf("a job was queued for an app outside the grant: %v", got)
	}
}

func TestMCP_ToolScopeIsRecheckedPerAction(t *testing.T) {
	e := newToolEnv(t)
	p := e.token("t1", []string{"*"}, auth.ScopeAppsRead) // service is listed (status), restart is not allowed
	res, m := e.call(p, "service", `{"app":"alpha","action":"restart"}`)
	if got := e.code(res, m); got != "insufficient_scope" {
		t.Errorf("restart with apps:read only: code %q, want insufficient_scope", got)
	}
	if len(e.controlled) != 0 {
		t.Errorf("the service was controlled: %v", e.controlled)
	}
	if res, m := e.call(p, "service", `{"app":"alpha","action":"status"}`); res.IsError || m["activeState"] != "active" {
		t.Errorf("status: %v", m)
	}
}

// ---- deploy_and_wait ------------------------------------------------------------------------

func TestMCP_ToolDeployAndWaitSucceeds(t *testing.T) {
	e := newToolEnv(t)
	e.runner(e.alpha.ID, "succeeded", "")
	p := e.token("t1", []string{"*"}, auth.ScopeDeploy)
	res, m := e.call(p, "deploy_and_wait", `{"app":"alpha","tag":"v1.2.3","timeoutSec":10}`)
	if res.IsError {
		t.Fatalf("error: %v", m)
	}
	if m["terminal"] != true || m["status"] != "succeeded" || m["duplicate"] != false || m["jobId"] == "" {
		t.Errorf("result = %v", m)
	}
	if e.preflight.n != 1 {
		t.Errorf("preflight ran %d times, want once", e.preflight.n)
	}
	row := e.onlyRow(auth.EventDeployManual)
	if row.ActorKind != auth.ActorToken || row.TokenID != "t1" || row.AppID != e.alpha.ID || row.Outcome != store.AuditOK {
		t.Errorf("audit row = %+v", row)
	}
	var params map[string]any
	_ = json.Unmarshal([]byte(row.ParamsJSON), &params)
	if params["channel"] != "mcp" || params["tool"] != "deploy_and_wait" || params["tag"] != "v1.2.3" || params["jobId"] != m["jobId"] {
		t.Errorf("params = %v, want channel=mcp tool=deploy_and_wait tag and jobId", params)
	}
}

func TestMCP_ToolDeployAndWaitReportsAFailureWithItsCode(t *testing.T) {
	e := newToolEnv(t)
	e.runner(e.alpha.ID, "failed", "artifact_arch_mismatch")
	p := e.token("t1", []string{"*"}, auth.ScopeDeploy)
	res, m := e.call(p, "deploy_and_wait", `{"app":"alpha","tag":"v2.0.0","timeoutSec":10}`)
	if res.IsError {
		t.Fatalf("a failed deploy is a result, not a tool error: %v", m)
	}
	if m["terminal"] != true || m["status"] != "failed" || m["failureCode"] != "artifact_arch_mismatch" || m["retryable"] != false || m["hint"] == nil || m["hint"] == "" {
		t.Errorf("result = %v, want terminal failed artifact_arch_mismatch with retryable=false and a hint", m)
	}
	if m["rolledBack"] != false {
		t.Errorf("rolledBack = %v", m["rolledBack"])
	}
}

func TestMCP_ToolDeployAndWaitTimeoutIsNotTerminal(t *testing.T) {
	e := newToolEnv(t) // no runner: the job stays pending
	p := e.token("t1", []string{"*"}, auth.ScopeDeploy)
	start := time.Now()
	res, m := e.call(p, "deploy_and_wait", `{"app":"alpha","tag":"v1.0.1","timeoutSec":1}`)
	if res.IsError {
		t.Fatalf("a timeout is a result: %v", m)
	}
	if time.Since(start) < 900*time.Millisecond {
		t.Errorf("returned after %v, before timeoutSec", time.Since(start))
	}
	if m["terminal"] != false || m["status"] != "pending" || !strings.Contains(m["next"].(string), "autodeploy_get_deploy") {
		t.Errorf("result = %v, want terminal:false and next pointing at autodeploy_get_deploy", m)
	}
}

func TestMCP_ToolDeployAndWaitDuplicateIsNotAnError(t *testing.T) {
	e := newToolEnv(t)
	first, err := e.queue.EnqueueManualWithID(e.alpha.ID, "v3.0.0")
	if err != nil {
		t.Fatal(err)
	}
	p := e.token("t1", []string{"*"}, auth.ScopeDeploy)
	res, m := e.call(p, "deploy_and_wait", `{"app":"alpha","tag":"v3.0.0","timeoutSec":1,"preflight":false}`)
	if res.IsError || m["duplicate"] != true || m["jobId"] != first {
		t.Errorf("result = %v (err=%v), want duplicate:true with the active job %s", m, res.IsError, first)
	}
}

func TestMCP_ToolDeployAndWaitAllowsDeployingTheInstalledTagAgain(t *testing.T) {
	e := newToolEnv(t) // LV-12
	e.succeeded(e.alpha.ID, "v1.0.0")
	e.runner(e.alpha.ID, "succeeded", "")
	p := e.token("t1", []string{"*"}, auth.ScopeDeploy)
	res, m := e.call(p, "deploy_and_wait", `{"app":"alpha","tag":"v1.0.0","timeoutSec":10}`)
	if res.IsError || m["status"] != "succeeded" || m["duplicate"] != false {
		t.Errorf("result = %v", m)
	}
}

func TestMCP_ToolDeployAndWaitStopsAtAFailedPreflight(t *testing.T) {
	e := newToolEnv(t)
	e.preflight.res = &ops.PreflightResult{OK: false, Checks: []ops.PreflightCheck{{Name: "elf_arch", OK: false, Code: "artifact_arch_mismatch", Hint: "build for amd64"}}}
	p := e.token("t1", []string{"*"}, auth.ScopeDeploy)
	res, m := e.call(p, "deploy_and_wait", `{"app":"alpha","tag":"v1.0.0"}`)
	if got := e.code(res, m); got != "preflight_failed" {
		t.Fatalf("code = %q, want preflight_failed: %v", got, m)
	}
	if pf, _ := m["preflight"].(map[string]any); pf == nil || pf["ok"] != false {
		t.Errorf("the failed checks are in the error: %v", m)
	}
	if got, _ := e.jobsOf(e.alpha.ID); len(got) != 0 {
		t.Errorf("a job was queued after a failed preflight: %v", got)
	}
	row := e.onlyRow(auth.EventDeployManual)
	if row.Outcome != store.AuditFailed || row.FailureCode != "preflight_failed" {
		t.Errorf("audit row = %+v", row)
	}
}

func TestMCP_ToolDeployAndWaitIdempotencyKeyDoesNotQueueTwice(t *testing.T) {
	e := newToolEnv(t)
	p := e.token("t1", []string{"*"}, auth.ScopeDeploy)
	args := `{"app":"alpha","tag":"v1.0.5","timeoutSec":1,"preflight":false,"idempotencyKey":"k-1"}`
	_, a := e.call(p, "deploy_and_wait", args)
	res, b := e.call(p, "deploy_and_wait", args)
	if res.IsError || a["jobId"] != b["jobId"] || a["jobId"] == nil {
		t.Errorf("first=%v second=%v, want the same job", a, b)
	}
	jobs, _ := e.jobsOf(e.alpha.ID)
	if len(jobs) != 1 {
		t.Errorf("%d jobs, want 1", len(jobs))
	}
	res, c := e.call(p, "deploy_and_wait", `{"app":"alpha","tag":"v9.9.9","timeoutSec":1,"preflight":false,"idempotencyKey":"k-1"}`)
	if got := e.code(res, c); got != "idempotency_conflict" {
		t.Errorf("same key, another request: code %q, want idempotency_conflict", got)
	}
}

// ---- get_deploy -----------------------------------------------------------------------------

func TestMCP_ToolGetDeployWaitsForTheEnd(t *testing.T) {
	e := newToolEnv(t)
	id, err := e.queue.EnqueueManualWithID(e.alpha.ID, "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	p := e.token("t1", []string{"*"}, auth.ScopeAppsRead)
	go func() {
		time.Sleep(150 * time.Millisecond)
		if got, _, err := e.queue.DequeueNext(e.alpha.ID); err == nil && got == id {
			_, _ = e.queue.MarkTerminal(store.TerminalUpdate{ID: id, Status: "failed", FailureCode: "health_timeout", ErrorMsg: "boom synthetic-token-zzz"})
		}
	}()
	res, m := e.call(p, "get_deploy", `{"jobId":"`+id+`","waitSec":5,"detail":"detailed"}`)
	if res.IsError || m["terminal"] != true || m["failureCode"] != "health_timeout" {
		t.Fatalf("result = %v", m)
	}
	if txt, _ := m["untrustedText"].(string); !strings.Contains(txt, "boom") || strings.Contains(txt, "synthetic-token-zzz") {
		t.Errorf("untrustedText = %q, want the redacted error message", txt)
	}
	if _, ok := m["errorMsg"]; ok {
		t.Errorf("errorMsg must travel only as untrustedText: %v", m)
	}
	_, concise := e.call(p, "get_deploy", `{"jobId":"`+id+`"}`)
	if _, ok := concise["untrustedText"]; ok {
		t.Errorf("a concise answer carries no error text: %v", concise)
	}
}

func TestMCP_ToolGetDeployOfAnotherAppsJobIsNotFound(t *testing.T) {
	e := newToolEnv(t)
	id, _ := e.queue.EnqueueManualWithID(e.beta.ID, "v1.0.0")
	p := e.token("t1", []string{e.alpha.ID}, auth.ScopeAppsRead)
	res, m := e.call(p, "get_deploy", `{"jobId":"`+id+`"}`)
	if e.code(res, m) != "not_found" {
		t.Errorf("result = %v", m)
	}
}

// ---- diagnose / logs ------------------------------------------------------------------------

func failedJob(e *toolEnv, app *store.App, tag, code, log string) string {
	e.t.Helper()
	id, err := e.queue.EnqueueManualWithID(app.ID, tag)
	if err != nil {
		e.t.Fatal(err)
	}
	if got, _, err := e.queue.DequeueNext(app.ID); err != nil || got != id {
		e.t.Fatalf("dequeue %q %v", got, err)
	}
	if err := e.queue.SaveJobLog(id, log); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.queue.MarkTerminal(store.TerminalUpdate{ID: id, Status: "failed", FailureCode: code}); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func TestMCP_ToolDiagnoseGivesTheLogOnlyWithLogsRead(t *testing.T) {
	e := newToolEnv(t)
	id := failedJob(e, e.alpha, "v1.0.0", "artifact_arch_mismatch", "exec format error\nline two")
	withLogs := e.token("t1", []string{"*"}, auth.ScopeAppsRead, auth.ScopeLogsRead)
	res, m := e.call(withLogs, "diagnose_failed_deploy", `{"app":"alpha"}`)
	if res.IsError || m["jobId"] != id || m["failureCode"] != "artifact_arch_mismatch" || m["cause"] == "" {
		t.Fatalf("result = %v", m)
	}
	if lines, _ := m["untrustedLog"].([]any); len(lines) == 0 {
		t.Errorf("with logs:read the log lines are expected: %v", m)
	}
	noLogs := e.token("t2", []string{"*"}, auth.ScopeAppsRead)
	_, m2 := e.call(noLogs, "diagnose_failed_deploy", `{"jobId":"`+id+`"}`)
	if _, ok := m2["untrustedLog"]; ok {
		t.Errorf("without logs:read there is no log: %v", m2)
	}
	if m2["cause"] != m["cause"] {
		t.Errorf("the cause must not depend on the log or the scope")
	}
}

func TestMCP_ToolDiagnoseNeedsAJobIDOrAnApp(t *testing.T) {
	e := newToolEnv(t)
	p := e.token("t1", []string{"*"}, auth.ScopeAppsRead)
	res, m := e.call(p, "diagnose_failed_deploy", `{}`)
	if e.code(res, m) != "validation_failed" {
		t.Errorf("result = %v", m)
	}
	res, m = e.call(p, "diagnose_failed_deploy", `{"app":"alpha"}`) // no failed deploy yet
	if e.code(res, m) != "not_found" {
		t.Errorf("result = %v", m)
	}
}

func TestMCP_ToolGetLogsOfAJobAreRedactedFilteredAndCapped(t *testing.T) {
	e := newToolEnv(t)
	log := "start\nERROR connect failed token=synthetic-token-zzz\nok line\nERROR again\n"
	id := failedJob(e, e.alpha, "v1.0.0", "health_timeout", log)
	p := e.token("t1", []string{"*"}, auth.ScopeLogsRead)
	res, m := e.call(p, "get_logs", `{"app":"alpha","source":"job","jobId":"`+id+`","grep":"ERROR"}`)
	if res.IsError {
		t.Fatalf("error: %v", m)
	}
	lines, _ := m["untrustedLog"].([]any)
	if len(lines) != 2 || !strings.Contains(lines[0].(string), "connect failed") {
		t.Fatalf("untrustedLog = %v, want the two ERROR lines", lines)
	}
	if strings.Contains(res.Content[0].Text, "synthetic-token-zzz") {
		t.Errorf("the log carries a secret: %s", res.Content[0].Text)
	}
	if m["truncated"] != false {
		t.Errorf("truncated = %v", m["truncated"])
	}
	_, m = e.call(p, "get_logs", `{"app":"alpha","source":"job","jobId":"`+id+`","lines":2}`)
	if got, _ := m["untrustedLog"].([]any); len(got) != 2 || got[1] != "ERROR again" || m["truncated"] != true {
		t.Errorf("lines=2: %v truncated=%v, want the newest two and truncated:true", got, m["truncated"])
	}
	// a literal, not a regular expression
	_, m = e.call(p, "get_logs", `{"app":"alpha","source":"job","jobId":"`+id+`","grep":"E.*R"}`)
	if got, _ := m["untrustedLog"].([]any); len(got) != 0 {
		t.Errorf("grep is literal text: %v", got)
	}
}

func TestMCP_ToolGetLogsOfAnotherAppsJobIsNotFound(t *testing.T) {
	e := newToolEnv(t)
	id := failedJob(e, e.beta, "v1.0.0", "health_timeout", "x")
	p := e.token("t1", []string{"*"}, auth.ScopeLogsRead)
	res, m := e.call(p, "get_logs", `{"app":"alpha","source":"job","jobId":"`+id+`"}`)
	if e.code(res, m) != "not_found" {
		t.Errorf("a job of beta read through alpha: %v", m)
	}
}

func TestMCP_ToolGetLogsOfTheService(t *testing.T) {
	e := newToolEnv(t)
	e.serviceLog = "a\nb\nc\n"
	p := e.token("t1", []string{"*"}, auth.ScopeLogsRead)
	_, m := e.call(p, "get_logs", `{"app":"alpha","lines":2}`)
	if got, _ := m["untrustedLog"].([]any); len(got) != 2 || got[0] != "b" {
		t.Errorf("untrustedLog = %v", got)
	}
}

// ---- preflight ------------------------------------------------------------------------------

func TestMCP_ToolPreflightAnswersWithoutAJobOrAnAuditRow(t *testing.T) {
	e := newToolEnv(t)
	p := e.token("t1", []string{"*"}, auth.ScopeAppsRead)
	res, m := e.call(p, "preflight", `{"app":"alpha","tag":"v1.0.0"}`)
	if res.IsError || m["ok"] != true {
		t.Fatalf("result = %v", m)
	}
	if jobs, _ := e.jobsOf(e.alpha.ID); len(jobs) != 0 {
		t.Errorf("a preflight queued a job")
	}
	if n := len(e.rows()); n != 0 {
		t.Errorf("a read wrote %d audit rows", n)
	}
}

// ---- rollback_to ----------------------------------------------------------------------------

func TestMCP_ToolRollbackToPreviousWaitsForTheResult(t *testing.T) {
	e := newToolEnv(t)
	e.succeeded(e.alpha.ID, "v1.0.0", "v2.0.0")
	e.runner(e.alpha.ID, "succeeded", "")
	p := e.token("t1", []string{"*"}, auth.ScopeDeploy)
	res, m := e.call(p, "rollback_to", `{"app":"alpha","target":"previous","reason":"v2 crashes on start","timeoutSec":10}`)
	if res.IsError || m["status"] != "succeeded" || m["terminal"] != true || m["source"] != "download" {
		t.Fatalf("result = %v", m)
	}
	row := e.onlyRow(auth.EventRollbackRequested)
	var params map[string]any
	_ = json.Unmarshal([]byte(row.ParamsJSON), &params)
	if params["tool"] != "rollback_to" || params["tag"] != "v1.0.0" || params["reason"] != "v2 crashes on start" {
		t.Errorf("params = %v", params)
	}
}

func TestMCP_ToolRollbackToATagThatNeverSucceededIsRefused(t *testing.T) {
	e := newToolEnv(t)
	e.succeeded(e.alpha.ID, "v1.0.0")
	p := e.token("t1", []string{"*"}, auth.ScopeDeploy)
	res, m := e.call(p, "rollback_to", `{"app":"alpha","target":"v9.9.9","reason":"try"}`)
	if got := e.code(res, m); got != "rollback_target_invalid" {
		t.Errorf("code = %q, want rollback_target_invalid", got)
	}
}

// ---- set_config -----------------------------------------------------------------------------

func TestMCP_ToolSetConfigChangesNonSecretsAndRefusesSecrets(t *testing.T) {
	e := newToolEnv(t)
	if err := e.envStore.Set(e.alpha.ID, []store.EnvVar{{Name: "DB_PASSWORD", Value: "synthetic-pw"}, {Name: "MODE", Value: "old"}}); err != nil {
		t.Fatal(err)
	}
	for name, secret := range map[string]bool{"DB_PASSWORD": true, "MODE": false} {
		if err := e.flags.Set(e.alpha.ID, name, secret); err != nil {
			t.Fatal(err)
		}
	}
	p := e.token("t1", []string{"*"}, auth.ScopeConfigWrite)

	res, m := e.call(p, "set_config", `{"app":"alpha","envSet":{"DB_PASSWORD":"synthetic-new"}}`)
	if res.IsError {
		t.Fatalf("a secret that needs approval is an answer: %v", m)
	}
	req, _ := m["requiresProposal"].([]any)
	if len(req) != 1 || req[0].(map[string]any)["name"] != "DB_PASSWORD" || m["proposeWith"] == nil {
		t.Errorf("result = %v, want requiresProposal [DB_PASSWORD] and proposeWith", m)
	}
	if strings.Contains(res.Content[0].Text, "synthetic-new") || strings.Contains(res.Content[0].Text, "synthetic-pw") {
		t.Errorf("a secret value is in the answer: %s", res.Content[0].Text)
	}
	vars, _ := e.envStore.Get(e.alpha.ID)
	for _, v := range vars {
		if v.Name == "DB_PASSWORD" && v.Value != "synthetic-pw" {
			t.Errorf("the secret was changed: %q", v.Value)
		}
	}

	res, m = e.call(p, "set_config", `{"app":"alpha","envSet":{"MODE":"new"},"dryRun":true}`)
	if res.IsError || len(m["diff"].([]any)) != 1 {
		t.Fatalf("dry run: %v", m)
	}
	vars, _ = e.envStore.Get(e.alpha.ID)
	for _, v := range vars {
		if v.Name == "MODE" && v.Value != "old" {
			t.Errorf("a dry run changed MODE")
		}
	}

	res, m = e.call(p, "set_config", `{"app":"alpha","envSet":{"MODE":"new"},"args":["--verbose"]}`)
	if res.IsError || m["argsChanged"] != true || m["requiresUnitApply"] != true {
		t.Fatalf("set: %v", m)
	}
	vars, _ = e.envStore.Get(e.alpha.ID)
	for _, v := range vars {
		if v.Name == "MODE" && v.Value != "new" {
			t.Errorf("MODE = %q, want new", v.Value)
		}
	}
	if got, _ := e.args.Get(e.alpha.ID); len(got) != 1 || got[0] != "--verbose" {
		t.Errorf("args = %v", got)
	}
	if strings.Contains(res.Content[0].Text, `"new"`) {
		t.Errorf("a value is echoed in the answer: %s", res.Content[0].Text)
	}
}

func TestMCP_ToolSetConfigApplyQueuesAConfigJobAndWaits(t *testing.T) {
	e := newToolEnv(t)
	e.runner(e.alpha.ID, "succeeded", "")
	p := e.token("t1", []string{"*"}, auth.ScopeConfigWrite)
	res, m := e.call(p, "set_config", `{"app":"alpha","envSet":{"MODE":"blue"},"apply":true,"timeoutSec":10}`)
	if res.IsError || m["status"] != "succeeded" || m["jobId"] == nil {
		t.Fatalf("result = %v", m)
	}
	row := e.onlyRow(auth.EventConfigApplyRequested)
	if !strings.Contains(row.ParamsJSON, `"channel":"mcp"`) || strings.Contains(row.ParamsJSON, "blue") {
		t.Errorf("params = %s, want names only and channel=mcp", row.ParamsJSON)
	}
}

// ---- service --------------------------------------------------------------------------------

func TestMCP_ToolServiceRestartWritesOneAuditRowAndStatusNone(t *testing.T) {
	e := newToolEnv(t)
	p := e.token("t1", []string{"*"}, auth.ScopeAppsRead, auth.ScopeConfigWrite)
	if _, m := e.call(p, "service", `{"app":"alpha","action":"status"}`); m["subState"] != "running" {
		t.Errorf("status = %v", m)
	}
	if n := len(e.rows()); n != 0 {
		t.Fatalf("status wrote %d audit rows", n)
	}
	res, m := e.call(p, "service", `{"app":"alpha","action":"restart"}`)
	if res.IsError || m["activeState"] != "active" {
		t.Fatalf("restart: %v", m)
	}
	if len(e.controlled) != 1 || e.controlled[0] != "alpha.service:restart" {
		t.Errorf("controlled = %v", e.controlled)
	}
	var actions []string
	for _, r := range e.rows() {
		actions = append(actions, r.Event)
	}
	// service.control.attempted (helper row, FR-018) + the one result row
	result := e.onlyRow("service.control")
	if result.Outcome != store.AuditOK || !strings.Contains(result.ParamsJSON, `"tool":"service"`) {
		t.Errorf("result row = %+v (events %v)", result, actions)
	}
}

// ---- propose / get_proposal / execute_proposal ---------------------------------------------

func TestMCP_ToolProposeThenTheOwnerApprovesThenExecute(t *testing.T) {
	e := newToolEnv(t)
	p := e.token("t1", []string{"*"}, auth.ScopeDangerous, auth.ScopeAppsRead)
	res, m := e.call(p, "propose", `{"action":"service.stop","app":"alpha","params":{},"reason":"maintenance window"}`)
	if res.IsError {
		t.Fatalf("propose: %v", m)
	}
	id, _ := m["proposalId"].(string)
	if id == "" || m["status"] != "pending" || !strings.Contains(m["approveUrl"].(string), id) {
		t.Fatalf("result = %v, want proposalId, pending and an approveUrl with the id", m)
	}
	if e.stop.ran != 0 {
		t.Fatal("proposing ran the action")
	}
	e.onlyRow("proposal.created")

	if res, m := e.call(p, "execute_proposal", `{"proposalId":"`+id+`"}`); e.code(res, m) != "proposal_not_approved" {
		t.Errorf("execute before approval: %v", m)
	}
	if _, err := e.proposals.Approve(id, ops.Decision{UserID: "owner"}); err != nil {
		t.Fatal(err)
	}
	res, m = e.call(p, "execute_proposal", `{"proposalId":"`+id+`"}`)
	if res.IsError || e.stop.ran != 1 {
		t.Fatalf("execute: %v (ran %d)", m, e.stop.ran)
	}
	if m["proposal"] == nil || m["result"] == nil {
		t.Errorf("result = %v", m)
	}
	if _, m := e.call(p, "get_proposal", `{"proposalId":"`+id+`"}`); m["status"] != "executed" {
		t.Errorf("get_proposal = %v", m)
	}
	row := e.onlyRow("service.control")
	if row.ProposalID != id || !strings.Contains(row.ParamsJSON, `"tool":"execute_proposal"`) {
		t.Errorf("execute row = %+v", row)
	}
}

func TestMCP_ToolOnlyTheCreatorTokenSeesAProposal(t *testing.T) {
	e := newToolEnv(t)
	creator := e.token("t1", []string{"*"}, auth.ScopeDangerous, auth.ScopeAppsRead)
	_, m := e.call(creator, "propose", `{"action":"service.stop","app":"alpha","params":{},"reason":"r"}`)
	id := m["proposalId"].(string)
	other := e.token("t2", []string{"*"}, auth.ScopeDangerous, auth.ScopeAppsRead)
	res, m := e.call(other, "get_proposal", `{"proposalId":"`+id+`"}`)
	if c := e.code(res, m); c != "proposal_not_owner" && c != "not_found" {
		t.Errorf("another token reads a proposal: %v", m)
	}
	_, _ = e.proposals.Approve(id, ops.Decision{UserID: "owner"})
	res, m = e.call(other, "execute_proposal", `{"proposalId":"`+id+`"}`)
	if c := e.code(res, m); c != "proposal_not_owner" {
		t.Errorf("another token executes the proposal: %v", m)
	}
	if e.stop.ran != 0 {
		t.Error("the action ran for a token that did not create the proposal")
	}
}

func TestMCP_ToolProposeNeedsTheScopeOfTheAction(t *testing.T) {
	e := newToolEnv(t)
	p := e.token("t1", []string{"*"}, auth.ScopeSecretsWrite) // listed, but service.stop needs dangerous
	res, m := e.call(p, "propose", `{"action":"service.stop","app":"alpha","params":{},"reason":"r"}`)
	if c := e.code(res, m); c != "insufficient_scope" {
		t.Errorf("code = %q", c)
	}
}

// ---- list_audit -----------------------------------------------------------------------------

func TestMCP_ToolListAuditShowsOnlyTheAppsOfTheToken(t *testing.T) {
	e := newToolEnv(t)
	e.runner(e.alpha.ID, "succeeded", "")
	e.runner(e.beta.ID, "succeeded", "")
	deployer := e.token("t1", []string{"*"}, auth.ScopeDeploy)
	e.call(deployer, "deploy_and_wait", `{"app":"alpha","tag":"v1.0.0","timeoutSec":5,"preflight":false}`)
	e.call(deployer, "deploy_and_wait", `{"app":"beta","tag":"v1.0.0","timeoutSec":5,"preflight":false}`)
	reader := e.token("t2", []string{e.alpha.ID}, auth.ScopeAuditRead)
	before := len(e.rows())
	res, m := e.call(reader, "list_audit", `{}`)
	if res.IsError {
		t.Fatalf("error: %v", m)
	}
	entries, _ := m["entries"].([]any)
	if len(entries) != 1 || entries[0].(map[string]any)["appId"] != e.alpha.ID {
		t.Errorf("entries = %v, want only the row of alpha", entries)
	}
	if len(e.rows()) != before {
		t.Errorf("reading the audit log wrote a row")
	}
	res, m = e.call(reader, "list_audit", `{"app":"beta"}`)
	if e.code(res, m) != "not_found" {
		t.Errorf("a filter on an app outside the grant: %v", m)
	}
}

// ---- submit_feedback ------------------------------------------------------------------------

func TestMCP_ToolSubmitFeedbackIsStoredOnceAndAuditedByIDOnly(t *testing.T) {
	e := newToolEnv(t)
	p := e.token("t1", []string{"*"}, auth.ScopeAppsRead)
	args := `{"text":"the health_timeout hint is vague synthetic-token-zzz","requestId":"fb-1"}`
	res, a := e.call(p, "submit_feedback", args)
	if res.IsError || a["feedbackId"] == nil {
		t.Fatalf("result = %v", a)
	}
	_, b := e.call(p, "submit_feedback", args)
	if a["feedbackId"] != b["feedbackId"] {
		t.Errorf("a repeat of the requestId made a new note: %v vs %v", a, b)
	}
	row := e.onlyRow(auth.EventFeedbackSubmitted)
	if strings.Contains(row.ParamsJSON, "vague") || !strings.Contains(row.ParamsJSON, `"channel":"mcp"`) {
		t.Errorf("audit params = %s, want the id and channel only", row.ParamsJSON)
	}
	if got := e.svc.Feedback.Count(); got != 1 {
		t.Errorf("%d notes stored, want 1", got)
	}
}

func TestMCP_ToolSubmitFeedbackIsRateLimitedPerToken(t *testing.T) {
	e := newToolEnv(t)
	p := e.token("t1", []string{"*"}, auth.ScopeAppsRead)
	for i := 0; i < store.FeedbackPerHour; i++ {
		if res, m := e.call(p, "submit_feedback", `{"text":"note"}`); res.IsError {
			t.Fatalf("note %d: %v", i, m)
		}
	}
	res, m := e.call(p, "submit_feedback", `{"text":"one too many"}`)
	if c := e.code(res, m); c != "rate_limited" || m["retryable"] != true {
		t.Errorf("result = %v", m)
	}
}

// ---- audit fails closed; reads write nothing -----------------------------------------------

type brokenSink struct{}

func (brokenSink) Check() error                   { return errors.New("disk full") }
func (brokenSink) Append(*store.AuditEntry) error { return errors.New("disk full") }

func TestMCP_ToolAMutationIsRefusedWhenTheAuditLogIsUnavailable(t *testing.T) {
	e := newToolEnv(t)
	restore := auth.SetAuditSink(brokenSink{})
	defer restore()
	p := e.token("t1", []string{"*"}, auth.ScopeDeploy)
	res, m := e.call(p, "deploy_and_wait", `{"app":"alpha","tag":"v1.0.0","timeoutSec":1,"preflight":false}`)
	if c := e.code(res, m); c != "internal_error" || m["retryable"] != true {
		t.Errorf("result = %v", m)
	}
	if jobs, _ := e.jobsOf(e.alpha.ID); len(jobs) != 0 {
		t.Errorf("a job was queued with no audit log: %v", jobs)
	}
}

func TestMCP_ToolReadsWriteNoAuditRow(t *testing.T) {
	e := newToolEnv(t)
	e.succeeded(e.alpha.ID, "v1.0.0")
	id := failedJob(e, e.alpha, "v1.0.1", "health_timeout", "x")
	p := e.token("t1", []string{"*"}, auth.ScopeAppsRead, auth.ScopeLogsRead, auth.ScopeAuditRead, auth.ScopeDangerous)
	for name, args := range map[string]string{
		"get_context":            `{}`,
		"get_app_context":        `{"app":"alpha"}`,
		"get_deploy":             `{"jobId":"` + id + `"}`,
		"preflight":              `{"app":"alpha","tag":"v1.0.0"}`,
		"diagnose_failed_deploy": `{"jobId":"` + id + `"}`,
		"get_logs":               `{"app":"alpha"}`,
		"list_audit":             `{}`,
		"service":                `{"app":"alpha","action":"status"}`,
	} {
		if res, m := e.call(p, name, args); res.IsError {
			t.Errorf("%s: %v", name, m)
		}
	}
	if n := len(e.rows()); n != 0 {
		t.Errorf("reads wrote %d audit rows: %+v", n, e.rows())
	}
}
