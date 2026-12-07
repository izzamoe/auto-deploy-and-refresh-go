package admin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 E (FR-015, FR-061, FR-064, NC-33, LV-04): the unit preview shows no secret value to
// a scoped token; preview and apply fail closed when the app's env/args cannot be loaded
// (they never render a unit without them); apply over a hand-written unit answers 409
// unit_unmanaged with a hint (not the generic duplicate).

func unitTestDirs(t *testing.T) (unitDir string) {
	t.Helper()
	unitDir = t.TempDir()
	t.Cleanup(deploy.SetSystemdUnitDirForTest(unitDir))
	t.Cleanup(deploy.SetAppEnvDirForTest(filepath.Join(t.TempDir(), "env")))
	t.Cleanup(deploy.SetRunSystemctlForTest(func(string, ...string) ([]byte, error) { return nil, nil }))
	return unitDir
}

func TestPreviewServiceUnit_MasksSecretsForScoped(t *testing.T) {
	unitTestDirs(t)
	e := newScopedEnv(t)
	a := e.app(t, "alpha")
	mutevMust(t, e.env.Set(a, []store.EnvVar{{Name: "BOT_TOKEN", Value: "synthetic-preview-secret"}}))
	tok := e.token(t, []string{auth.ScopeAppsRead}, []string{a})
	st, _, raw := e.do(t, "GET", "/admin/api/v1/apps/"+a+"/service-unit/preview", tok, "")
	if st != 200 || strings.Contains(raw, "synthetic-preview-secret") {
		t.Errorf("scoped preview: %d %s, want 200 without the secret value", st, raw)
	}
}

func TestPreviewServiceUnit_EnvLoadFailureFailsClosed(t *testing.T) {
	unitDir := unitTestDirs(t)
	e := newScopedEnv(t)
	a := e.app(t, "alpha")
	mutevMust(t, e.env.Set(a, []store.EnvVar{{Name: "BOT_TOKEN", Value: "synthetic"}}))
	if _, err := e.db.Exec(`DROP TABLE app_env`); err != nil { // the env can no longer be loaded
		t.Fatal(err)
	}
	if st, _, raw := e.do(t, "GET", "/admin/api/v1/apps/"+a+"/service-unit/preview", "", ""); st < 500 {
		t.Errorf("preview with an unreadable env: %d %s, want 5xx (never a unit without env)", st, raw)
	}
	if st, _, raw := e.do(t, "POST", "/admin/api/v1/apps/"+a+"/service-unit/apply", "", "{}"); st < 500 {
		t.Errorf("apply with an unreadable env: %d %s, want 5xx", st, raw)
	}
	if _, err := os.Stat(filepath.Join(unitDir, "alpha.service")); !os.IsNotExist(err) {
		t.Errorf("a unit was written although the env could not be loaded")
	}
}

func TestApplyServiceUnit_UnmanagedUnitCode(t *testing.T) {
	unitDir := unitTestDirs(t)
	e := newScopedEnv(t)
	a := e.app(t, "alpha")
	mutevMust(t, os.WriteFile(filepath.Join(unitDir, "alpha.service"), []byte("[Unit]\nDescription=hand written\n"), 0o644))
	st, body, raw := e.do(t, "POST", "/admin/api/v1/apps/"+a+"/service-unit/apply", "", "{}")
	if st != 409 || body["code"] != "unit_unmanaged" || body["hint"] == nil || body["hint"] == "" {
		t.Errorf("apply over a hand-written unit: %d %s, want 409 unit_unmanaged with a hint", st, raw)
	}
}
