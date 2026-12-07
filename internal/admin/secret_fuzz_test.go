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
