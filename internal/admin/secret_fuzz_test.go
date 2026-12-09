package admin

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 E (NFR-002, SC-004): 1000 random secret values (8-64 bytes, hex or base64) as env
// secrets of an app; every GET route a scoped all-scopes token may call (taken from the
// scope registry), the unit preview, the audit list, and logs that contain every value: no
// raw value comes back.

func randomSecret(t *testing.T, i int) string {
	t.Helper()
	n, err := rand.Int(rand.Reader, big.NewInt(57))
	mutevMust(t, err)
	b := make([]byte, 8+n.Int64())
	_, err = rand.Read(b)
	mutevMust(t, err)
	if i%2 == 0 {
		return base64.RawURLEncoding.EncodeToString(b)
	}
	return hex.EncodeToString(b)
}

func TestSecretFuzz_NoLeakAcrossTokenReadableEndpoints(t *testing.T) {
	e := newScopedEnv(t)
	flags, err := store.NewEnvFlagsStore(e.db)
	mutevMust(t, err)
	src := NewEnvSecretSource(e.apps, e.env, flags)
	e.api.SetSecretSource(src)
	e.unit.SetSecretSource(src)
	envH := NewAppEnvHandler(e.apps, e.env)
	envH.SetEnvFlags(flags)
	RegisterAppEnvRoutesHertz(e.h, envH, e.mw)
	audit, err := store.NewAuditStore(e.db)
	mutevMust(t, err)
	RegisterAuditRoutesHertz(e.h, NewAuditHandler(audit), e.mw)
	sys := NewSystemLogsHandler("auto-deploy.service")
	sys.SetSecretSource(src)
	RegisterSystemRoutesHertz(e.h, sys, e.mw)

	a := e.app(t, "alpha")
	vars := make([]store.EnvVar, 0, 1000)
	values := make([]string, 0, 1000)
	names := make([]string, 0, 1000)
	for i := 0; i < 1000; i++ {
		v := randomSecret(t, i)
		name := fmt.Sprintf("FUZZ_SECRET_%d", i)
		vars = append(vars, store.EnvVar{Name: name, Value: v})
		values = append(values, v)
		names = append(names, name)
	}
	mutevMust(t, e.env.Set(a, vars))
	mutevMust(t, flags.Ensure(a, names))
	all := strings.Join(values, "\n")
	job := e.job(t, a, "v1.0.0", true)
	if _, err := e.db.Exec(`UPDATE deploy_jobs SET deploy_log = ?, error_msg = ? WHERE id = ?`, all, "failed: "+values[0]+" "+values[1], job); err != nil {
		t.Fatal(err)
	}
	mutevMust(t, audit.Append(&store.AuditEntry{ActorKind: "token", Event: "app.env_changed", AppID: a, ParamsJSON: `{"names":"FUZZ_SECRET_0"}`, Outcome: "ok"}))
	t.Cleanup(deploy.SetRunJournalctlForTest(func(...string) ([]byte, error) { return []byte(all + "\n"), nil }))
	t.Cleanup(deploy.SetSystemdUnitDirForTest(t.TempDir()))

	tok := e.token(t, auth.AllScopes(), []string{"*"})
	called := 0
	for key, rs := range auth.ScopeRegistry {
		method, template, _ := strings.Cut(key, " ")
		if method != "GET" || strings.HasPrefix(template, "/admin/events") {
			continue
		}
		path := strings.NewReplacer(":job_id", job, ":app_id", a, ":id", a, "*path", "x").Replace(template)
		if rs.AppFrom == auth.AppFromJob {
			path = strings.Replace(path, a, job, 1)
		}
		for _, q := range []string{"", "?lines=all"} {
			st, _, raw := e.do(t, "GET", path+q, tok, "")
			called++
			for i, v := range values {
				if strings.Contains(raw, v) {
					t.Fatalf("GET %s%s (status %d) leaks secret #%d", path, q, st, i)
				}
			}
		}
	}
	if called < 20 {
		t.Fatalf("only %d calls", called)
	}
}

// 003 G (NFR-002, SC-004, FR-040): the diagnosis of a failed deploy and the feedback note also come
// through a token. The log and the error message of the failed job carry every secret value; the
// diagnosis (with logs:read), the feedback answer and the audit rows never show one.
func TestSecretFuzz_DiagnoseAndFeedbackNeverShowASecretValue(t *testing.T) {
	e := newScopedEnv(t)
	flags, err := store.NewEnvFlagsStore(e.db)
	mutevMust(t, err)
	src := NewEnvSecretSource(e.apps, e.env, flags)
	audit, err := store.NewAuditStore(e.db)
	mutevMust(t, err)
	t.Cleanup(auth.SetAuditSink(audit))
	e.api.SetFeedback(store.NewFeedbackStore(e.db))
	e.api.SetDiagnose(ops.NewDiagnose(ops.DiagnoseConfig{
		Apps: e.apps, Jobs: e.queue,
		Log: func(app store.App, jobID string, _ int) (string, error) { // as cmd/server wires it
			text, err := e.queue.GetJobLog(jobID)
			return src.Redactor(app.ID).Redact(text), err
		},
	}))

	a := e.app(t, "alpha")
	vars := make([]store.EnvVar, 0, 1000)
	values := make([]string, 0, 1000)
	names := make([]string, 0, 1000)
	for i := 0; i < 1000; i++ {
		v := randomSecret(t, i)
		name := fmt.Sprintf("FUZZ_SECRET_%d", i)
		vars = append(vars, store.EnvVar{Name: name, Value: v})
		values = append(values, v)
		names = append(names, name)
	}
	mutevMust(t, e.env.Set(a, vars))
	mutevMust(t, flags.Ensure(a, names))
	mutevMust(t, e.queue.Enqueue(a, "v1.0.0"))
	job := dequeueJob(t, e.queue, a, "v1.0.0")
	mutevMust(t, e.queue.SaveJobLog(job, strings.Join(values, "\n")))
	_, err = e.queue.MarkTerminal(store.TerminalUpdate{ID: job, Status: "failed", FailureCode: "health_timeout", PhaseAtEnd: "healthcheck"})
	mutevMust(t, err)
	if _, err := e.db.Exec(`UPDATE deploy_jobs SET error_msg = ? WHERE id = ?`, "failed: "+values[0]+" "+values[1], job); err != nil {
		t.Fatal(err)
	}

	tok := e.token(t, []string{auth.ScopeAppsRead, auth.ScopeLogsRead}, []string{a})
	leaks := func(where, raw string) {
		t.Helper()
		for i, v := range values {
			if strings.Contains(raw, v) {
				t.Fatalf("%s leaks secret #%d", where, i)
			}
		}
	}
	for _, q := range []string{"", "?jobId=" + job} {
		st, out, raw := e.do(t, "GET", "/admin/api/v1/apps/"+a+"/diagnose"+q, tok, "")
		if st != 200 || out["failureCode"] != "health_timeout" {
			t.Fatalf("diagnose%s: %d %v", q, st, out)
		}
		if lines, _ := out["untrustedLog"].([]any); len(lines) == 0 {
			t.Fatalf("a token with logs:read gets the log in the diagnosis, otherwise the check proves nothing: %v", out)
		}
		leaks("GET diagnose"+q, raw)
	}
	// feedback: the answer is an id; the text, which a caller may fill with anything, is not echoed
	body := `{"text":"deploy failed, env has ` + values[3] + ` and ` + values[4] + `","requestId":"fz-1"}`
	st, _, raw := e.do(t, "POST", "/admin/api/v1/feedback", tok, body)
	if st != 201 {
		t.Fatalf("feedback: %d %s", st, raw)
	}
	leaks("POST feedback", raw)
	rows, _, err := audit.List(store.AuditFilter{}, 0, 200)
	mutevMust(t, err)
	if len(rows) == 0 {
		t.Fatal("no audit rows, the check on the audit log proves nothing")
	}
	for _, r := range rows {
		leaks("audit row "+r.Event, r.ParamsJSON+" "+r.Target+" "+r.FailureCode)
	}
}
