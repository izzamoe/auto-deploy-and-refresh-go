package admin

import (
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 E (FR-016, FR-069, NC-34, LV-23): every read path that shows text an app or a deploy
// produced passes through the redactor — job logs, errorMsg in history and stats, live app
// logs, the server's own journal — for every caller. Synthetic values only.

const redactionSecret = "synthetic-redaction-secret-99"

func newRedactionEnv(t *testing.T) (*scopedEnv, string, string) {
	t.Helper()
	e := newScopedEnv(t)
	flags, err := store.NewEnvFlagsStore(e.db)
	mutevMust(t, err)
	src := NewEnvSecretSource(e.apps, e.env, flags)
	e.api.SetSecretSource(src)
	e.unit.SetSecretSource(src)
	sys := NewSystemLogsHandler("auto-deploy.service")
	sys.SetSecretSource(src)
	RegisterSystemRoutesHertz(e.h, sys, e.mw)

	a := e.app(t, "alpha")
	mutevMust(t, e.env.Set(a, []store.EnvVar{{Name: "BOT_TOKEN", Value: redactionSecret}}))
	mutevMust(t, flags.Ensure(a, []string{"BOT_TOKEN"}))
	job := e.job(t, a, "v1.0.0", true)
	if _, err := e.db.Exec(`UPDATE deploy_jobs SET deploy_log = ?, error_msg = ? WHERE id = ?`,
		"boot with "+redactionSecret+"\nEnvironment=BOT_TOKEN=\""+redactionSecret+"\"\n",
		"health check failed: "+redactionSecret+" ghp_SYNTHETICSYNTHETICSYNTHETIC00", job); err != nil {
		t.Fatal(err)
	}
	return e, a, job
}

func assertRedacted(t *testing.T, what, raw string) {
	t.Helper()
	if strings.Contains(raw, redactionSecret) || strings.Contains(raw, "ghp_SYNTHETIC") {
		t.Errorf("%s leaks a secret: %s", what, raw)
	}
}

func TestRedaction_JobLogsAndErrorMsg(t *testing.T) {
	e, a, job := newRedactionEnv(t)
	st, _, raw := e.do(t, "GET", "/admin/api/v1/jobs/"+job+"/logs", "", "")
	if st != 200 || !strings.Contains(raw, "[redacted:BOT_TOKEN]") {
		t.Errorf("job log: %d %s", st, raw)
	}
	assertRedacted(t, "job log", raw)
	_, _, raw = e.do(t, "GET", "/admin/api/v1/history", "", "")
	assertRedacted(t, "history", raw)
	_, _, raw = e.do(t, "GET", "/admin/api/v1/history?appId="+a, "", "")
	assertRedacted(t, "history of the app", raw)
	_, _, raw = e.do(t, "GET", "/admin/api/v1/stats", "", "")
	assertRedacted(t, "stats.recent", raw)
}

func TestRedaction_LiveAndSystemLogs(t *testing.T) {
	e, a, _ := newRedactionEnv(t)
	t.Cleanup(deploy.SetRunJournalctlForTest(func(args ...string) ([]byte, error) {
		return []byte("app says " + redactionSecret + "\nAuthorization: Bearer synthetic.bearer.value\n"), nil
	}))
	st, _, raw := e.do(t, "GET", "/admin/api/v1/apps/"+a+"/logs", "", "")
	if st != 200 {
		t.Fatalf("live logs: %d %s", st, raw)
	}
	assertRedacted(t, "live app log", raw)
	if strings.Contains(raw, "synthetic.bearer.value") {
		t.Errorf("live app log keeps a Bearer value: %s", raw)
	}
	st, _, raw = e.do(t, "GET", "/admin/api/v1/system/logs", "", "")
	if st != 200 {
		t.Fatalf("system logs: %d %s", st, raw)
	}
	assertRedacted(t, "system log", raw)
}
