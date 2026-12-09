package mcp

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 T092 (SC-001, SC-003, SC-005, FR-038, FR-040; quickstart §3): the loop an agent runs when a
// release is bad, through the 15 tools only: deploy and wait, see it fail with a code, ask for the
// diagnosis, roll back to the previous release and wait for that. Real stores, a fake runner that
// refuses one tag, no network.

// tagRunner plays the deploy runner: a job of the failing tag ends failed with code, every other
// job succeeds.
func (e *toolEnv) tagRunner(appID, failTag, code, log string) {
	stopCh := make(chan struct{})
	e.t.Cleanup(func() { close(stopCh) })
	go func() {
		for {
			select {
			case <-stopCh:
				return
			case <-time.After(5 * time.Millisecond):
			}
			id, tag, err := e.queue.DequeueNext(appID)
			if err != nil || id == "" {
				continue
			}
			u := store.TerminalUpdate{ID: id, Status: "succeeded", ArtifactSHA256: "sha-" + tag}
			if tag == failTag {
				_ = e.queue.SaveJobLog(id, log)
				u = store.TerminalUpdate{ID: id, Status: "failed", FailureCode: code}
			}
			_, _ = e.queue.MarkTerminal(u)
		}
	}()
}

func TestE2E_DeployFailDiagnoseRollback(t *testing.T) {
	e := newToolEnv(t)
	e.succeeded(e.alpha.ID, "v1.0.0", "v2.0.0") // v2.0.0 is what runs now
	e.tagRunner(e.alpha.ID, "v3.0.0", "artifact_arch_mismatch", "install: wrong ELF class: want x86-64, got aarch64\n")
	agent := e.token("agent-1", []string{e.alpha.ID}, auth.ScopeAppsRead, auth.ScopeDeploy, auth.ScopeLogsRead)

	// 1. the agent finds its app
	res, m := e.call(agent, "get_context", `{}`)
	if res.IsError {
		t.Fatalf("get_context: %v", m)
	}

	// 2. deploy v3.0.0 and wait: it fails with a code, as a result the agent can read (not a crash)
	res, dep := e.call(agent, "deploy_and_wait", `{"app":"alpha","tag":"v3.0.0","timeoutSec":10,"preflight":false}`)
	if dep["terminal"] != true || dep["status"] != "failed" || dep["failureCode"] != "artifact_arch_mismatch" {
		t.Fatalf("deploy_and_wait = %v (isError=%v), want terminal, failed, artifact_arch_mismatch", dep, res.IsError)
	}
	jobID, _ := dep["jobId"].(string)
	if jobID == "" {
		t.Fatalf("no jobId in %v", dep)
	}

	// 3. the diagnosis: cause and steps from the table for that code, the log as data
	res, diag := e.call(agent, "diagnose_failed_deploy", `{"jobId":"`+jobID+`"}`)
	if res.IsError {
		t.Fatalf("diagnose_failed_deploy: %v", diag)
	}
	cause, steps, _ := ops.DiagnosisOf("artifact_arch_mismatch")
	if diag["failureCode"] != "artifact_arch_mismatch" || diag["cause"] != cause || len(diag["steps"].([]any)) != len(steps) || len(steps) == 0 {
		t.Errorf("diagnosis = %v, want the table's cause and steps for artifact_arch_mismatch", diag)
	}
	if lines, _ := diag["untrustedLog"].([]any); len(lines) == 0 {
		t.Errorf("the token has logs:read, the diagnosis carries the log lines: %v", diag)
	}

	// 4. roll back to the previous release and wait for it
	res, rb := e.call(agent, "rollback_to", `{"app":"alpha","target":"previous","reason":"v3.0.0 does not run on this host (arch)","timeoutSec":10}`)
	if res.IsError || rb["terminal"] != true || rb["status"] != "succeeded" {
		t.Fatalf("rollback_to = %v (isError=%v)", rb, res.IsError)
	}
	_, back := e.call(agent, "get_deploy", `{"jobId":"`+rb["jobId"].(string)+`"}`)
	if back["tag"] != "v1.0.0" || back["status"] != "succeeded" {
		t.Errorf("rollback job = %v, want tag v1.0.0 (the newest release that succeeded and is not installed)", back)
	}

	// 5. the whole loop is on the record: exactly one row per mutating call, none for the reads
	var tools []string
	for _, r := range e.rows() {
		var p map[string]any
		_ = json.Unmarshal([]byte(r.ParamsJSON), &p)
		if p["channel"] != "mcp" || r.TokenID != "agent-1" {
			t.Errorf("row %s: channel=%v token=%q", r.Event, p["channel"], r.TokenID)
		}
		tools = append(tools, p["tool"].(string))
	}
	if len(tools) != 2 {
		t.Fatalf("%d audit rows %v, want 2 (deploy_and_wait, rollback_to)", len(tools), tools)
	}
	seen := map[string]bool{tools[0]: true, tools[1]: true}
	if !seen["deploy_and_wait"] || !seen["rollback_to"] {
		t.Errorf("audited tools = %v", tools)
	}
}
