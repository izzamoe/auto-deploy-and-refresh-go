package mcp

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/admin"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 G (NFR-002, SC-004, FR-016, Q9): 1000 random secret values (8-64 bytes, hex or base64) are the
// secret env of an app, and its job log, job error message, service journal and a feedback note all
// carry them. Whatever an agent asks through any of the 15 tools, no raw value comes back in either
// copy of the answer, and none reaches the audit log. A value the agent itself supplies for a
// secret name is not repeated either.

func randomSecretValue(t *testing.T, i int) string {
	t.Helper()
	n, err := rand.Int(rand.Reader, big.NewInt(57))
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 8+n.Int64())
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	if i%2 == 0 {
		return base64.RawURLEncoding.EncodeToString(b)
	}
	return hex.EncodeToString(b)
}

func TestSecretFuzz_NoSecretValueInAnyMCPToolOutput(t *testing.T) {
	e := newToolEnv(t)
	flags := e.flags
	src := admin.NewEnvSecretSource(e.apps, e.envStore, flags)
	// as cmd/server wires them: every log read goes through the redactor of the app
	e.svc.Redact = func(appID, text string) string { return src.Redactor(appID).Redact(text) }
	e.svc.Diagnose = ops.NewDiagnose(ops.DiagnoseConfig{Apps: e.apps, Jobs: e.queue,
		Log: func(app store.App, jobID string, _ int) (string, error) {
			text, err := e.queue.GetJobLog(jobID)
			return src.Redactor(app.ID).Redact(text), err
		}})
	e.reg = NewToolRegistry(NewHandlers(e.svc))

	vars := make([]store.EnvVar, 0, 1000)
	values := make([]string, 0, 1000)
	names := make([]string, 0, 1000)
	for i := 0; i < 1000; i++ {
		v := randomSecretValue(t, i)
		name := fmt.Sprintf("FUZZ_SECRET_%d", i)
		vars = append(vars, store.EnvVar{Name: name, Value: v})
		values = append(values, v)
		names = append(names, name)
	}
	if err := e.envStore.Set(e.alpha.ID, vars); err != nil {
		t.Fatal(err)
	}
	if err := flags.Ensure(e.alpha.ID, names); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(values, "\n")
	e.serviceLog = all + "\n"
	job := failedJob(e, e.alpha, "v1.0.0", "health_timeout", all)
	if _, err := e.db.Exec(`UPDATE deploy_jobs SET error_msg = ? WHERE id = ?`, "failed: "+values[0]+" "+values[1], job); err != nil {
		t.Fatal(err)
	}
	supplied := "supplied-" + randomSecretValue(t, 1) // what the agent itself tries to set
	values = append(values, supplied)

	p := e.token("fz", []string{"*"}, allScopes...)
	checked := 0
	scan := func(where string, res CallResult) {
		t.Helper()
		checked++
		structured := fmt.Sprint(res.StructuredContent)
		for i, v := range values {
			if len(res.Content) > 0 && strings.Contains(res.Content[0].Text, v) || strings.Contains(structured, v) {
				t.Fatalf("%s returns the value of secret #%d", where, i)
			}
		}
	}
	call := func(name, args string) map[string]any {
		t.Helper()
		res, m := e.call(p, name, args)
		scan(name+" "+args[:min(len(args), 60)], res)
		return m
	}
	// every page of both logs, as the agent would read them
	pages := func(args string) {
		cursor := ""
		for i := 0; i < 20; i++ {
			a := args
			if cursor != "" {
				a = strings.TrimSuffix(args, "}") + fmt.Sprintf(`,"cursor":%q}`, cursor)
			}
			m := call("get_logs", a)
			if lines, _ := m["untrustedLog"].([]any); len(lines) == 0 {
				t.Fatalf("get_logs %s: an empty page, the leak check would prove nothing", args)
			}
			cursor, _ = m["nextCursor"].(string)
			if cursor == "" {
				return
			}
		}
	}
	pages(`{"app":"alpha","lines":500}`)
	pages(`{"app":"alpha","source":"job","jobId":"` + job + `","lines":500}`)

	call("get_context", `{}`)
	call("get_app_context", `{"app":"alpha"}`)
	call("get_deploy", `{"jobId":"`+job+`","detail":"detailed"}`)
	call("diagnose_failed_deploy", `{"jobId":"`+job+`"}`)
	call("diagnose_failed_deploy", `{"app":"alpha"}`)
	call("preflight", `{"app":"alpha","tag":"v1.0.0"}`)
	call("service", `{"app":"alpha","action":"status"}`)
	// a secret is never changed here: the answer names it, the supplied value is not repeated
	m := call("set_config", `{"app":"alpha","envSet":{"FUZZ_SECRET_7":"`+supplied+`","MODE":"fast"},"dryRun":true}`)
	if m["requiresProposal"] == nil {
		t.Errorf("a secret in set_config is refused with requiresProposal: %v", m)
	}
	call("set_config", `{"app":"alpha","envSet":{"FUZZ_SECRET_7":"`+supplied+`"}}`)
	pm := call("propose", `{"action":"service.stop","app":"alpha","params":{},"reason":"fuzz `+values[5]+`"}`)
	if id, _ := pm["proposalId"].(string); id != "" {
		call("get_proposal", `{"proposalId":"`+id+`"}`)
	}
	call("submit_feedback", `{"text":"the log of the failed deploy had `+values[3]+` in it","requestId":"fz-1"}`)
	call("rollback_to", `{"app":"alpha","target":"v9.9.9","reason":"fuzz `+values[6]+`"}`)
	// the audit log, through the tool and as stored
	for i, cursor := 0, ""; i < 10; i++ {
		args := `{"limit":200}`
		if cursor != "" {
			args = fmt.Sprintf(`{"limit":200,"cursor":%q}`, cursor)
		}
		m := call("list_audit", args)
		if cursor, _ = m["nextCursor"].(string); cursor == "" {
			break
		}
	}
	rows := e.rows()
	if len(rows) == 0 {
		t.Fatal("no audit rows: the check on the audit log would prove nothing")
	}
	for _, r := range rows {
		blob := strings.Join([]string{r.ParamsJSON, r.Target, r.FailureCode, r.Event, r.ProposalID}, " ")
		for i, v := range values {
			if strings.Contains(blob, v) {
				t.Fatalf("audit row %s (%s) carries the value of secret #%d", r.Event, r.ParamsJSON, i)
			}
		}
	}
	if checked < 15 {
		t.Fatalf("only %d answers were checked", checked)
	}
}
