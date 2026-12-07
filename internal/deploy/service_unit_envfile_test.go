package deploy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 E (FR-014, LV-07, LV-19, research R-E1): a generated unit carries no env value; it
// points to <APP_ENV_DIR>/<unit>.env (file 0600, directory 0700) written before the unit.
// Synthetic values only.

func TestServiceUnit_EnvironmentFileMode(t *testing.T) {
	unitDir := t.TempDir()
	envDir := filepath.Join(t.TempDir(), "env")
	defer SetSystemdUnitDirForTest(unitDir)()
	defer SetAppEnvDirForTest(envDir)()
	defer SetRunSystemctlForTest(func(string, ...string) ([]byte, error) { return nil, nil })()

	app := store.App{Name: "bot", BinaryPath: "/opt/bot/bot", ServiceName: "bot.service",
		EnvVars: []store.EnvVar{{Name: "BOT_TOKEN", Value: "123456:synthetic-secret"}, {Name: "LOG_LEVEL", Value: "info"}}}
	if err := ApplyServiceUnit(app); err != nil {
		t.Fatalf("ApplyServiceUnit: %v", err)
	}
	unitPath := filepath.Join(unitDir, "bot.service")
	unit, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(envDir, "bot.env")
	if strings.Contains(string(unit), "synthetic-secret") || strings.Contains(string(unit), "Environment=") {
		t.Errorf("the unit file holds env values:\n%s", unit)
	}
	if !strings.Contains(string(unit), "EnvironmentFile="+envPath+"\n") {
		t.Errorf("the unit does not point to %s:\n%s", envPath, unit)
	}
	if fi, _ := os.Stat(unitPath); fi.Mode().Perm() != 0o644 {
		t.Errorf("unit mode = %o, want 644 (no values in it)", fi.Mode().Perm())
	}
	fi, err := os.Stat(envPath)
	if err != nil {
		t.Fatalf("env file: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("env file mode = %o, want 600", fi.Mode().Perm())
	}
	if di, _ := os.Stat(envDir); di.Mode().Perm() != 0o700 {
		t.Errorf("env dir mode = %o, want 700", di.Mode().Perm())
	}
	content, _ := os.ReadFile(envPath)
	if !strings.Contains(string(content), `BOT_TOKEN="123456:synthetic-secret"`) || !strings.Contains(string(content), `LOG_LEVEL="info"`) {
		t.Errorf("env file content:\n%s", content)
	}

	// An app without env vars gets no EnvironmentFile= and a stale env file is removed.
	app.EnvVars = nil
	if err := ApplyServiceUnit(app); err != nil {
		t.Fatal(err)
	}
	unit, _ = os.ReadFile(unitPath)
	if strings.Contains(string(unit), "EnvironmentFile=") {
		t.Errorf("unit without env still points to a file:\n%s", unit)
	}
	if _, err := os.Stat(envPath); !os.IsNotExist(err) {
		t.Errorf("stale env file still present: %v", err)
	}
}

func TestServiceUnit_EnvFileEscaping(t *testing.T) {
	got, err := RenderEnvFile([]store.EnvVar{
		{Name: "SPACE", Value: "a b  c"},
		{Name: "QUOTE", Value: `say "hi"`},
		{Name: "DOLLAR", Value: "p$ss`x`"},
		{Name: "PCT", Value: "100%h"},
		{Name: "BACKSLASH", Value: `C:\dir`},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`SPACE="a b  c"`,
		`QUOTE="say \"hi\""`,
		"DOLLAR=\"p\\$ss\\`x\\`\"",
		`PCT="100%h"`, // no specifier expansion inside an EnvironmentFile
		`BACKSLASH="C:\\dir"`,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("env file lacks %s:\n%s", want, got)
		}
	}
	for _, bad := range []string{"line\nbreak", "cr\rhere", "nul\x00"} {
		if _, err := RenderEnvFile([]store.EnvVar{{Name: "X", Value: bad}}); err == nil {
			t.Errorf("value %q with a control character must be refused", bad)
		}
	}
	if _, err := RenderEnvFile([]store.EnvVar{{Name: "1BAD", Value: "x"}}); err == nil {
		t.Errorf("an invalid name must be refused")
	}
}
