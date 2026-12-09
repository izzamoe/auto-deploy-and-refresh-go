package deploy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 FR-061, G (T072): InspectUnit tells whether the unit file of an app exists, whether
// auto-deploy wrote it (marker on the first line), and whether it drifted from what a fresh
// render would write (unit) or from the stored variables (env file). InspectService reads
// the state systemd reports. Both never write anything.

func inspectApp() store.App {
	return store.App{ID: "a1", Name: "svc", BinaryPath: "/opt/svc/svc", ServiceName: "svc.service",
		Args: []string{"--port", "8080"}, EnvVars: []store.EnvVar{{Name: "MODE", Value: "prod"}}}
}

func inspectDirs(t *testing.T) (unitDir, envDir string) {
	t.Helper()
	unitDir, envDir = t.TempDir(), t.TempDir()
	t.Cleanup(SetSystemdUnitDirForTest(unitDir))
	t.Cleanup(SetAppEnvDirForTest(envDir))
	return unitDir, envDir
}

func TestInspectUnit_AbsentUnit(t *testing.T) {
	inspectDirs(t)
	got := InspectUnit(inspectApp())
	if got.Present || got.Managed || got.UnitDrift || got.EnvFileDrift {
		t.Fatalf("no unit file: %+v, want all false", got)
	}
}

func TestInspectUnit_HandWrittenUnitIsNotManaged(t *testing.T) {
	unitDir, _ := inspectDirs(t)
	if err := os.WriteFile(filepath.Join(unitDir, "svc.service"), []byte("[Service]\nExecStart=/opt/svc/svc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := InspectUnit(inspectApp())
	if !got.Present || got.Managed {
		t.Fatalf("hand-written unit: %+v, want present and not managed (LV-04)", got)
	}
	if got.UnitDrift {
		t.Errorf("drift is only reported for a unit auto-deploy manages: %+v", got)
	}
}

func TestInspectUnit_ManagedAndDrift(t *testing.T) {
	unitDir, _ := inspectDirs(t)
	a := inspectApp()
	t.Cleanup(SetRunSystemctlForTest(func(string, ...string) ([]byte, error) { return nil, nil }))
	if err := ApplyServiceUnit(a); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if _, err := os.Stat(filepath.Join(unitDir, "svc.service")); err != nil {
		t.Fatal(err)
	}
	got := InspectUnit(a)
	if !got.Present || !got.Managed || got.UnitDrift || got.EnvFileDrift {
		t.Fatalf("freshly applied: %+v, want present, managed, no drift", got)
	}
	changedArgs := a
	changedArgs.Args = []string{"--port", "9090"}
	if got := InspectUnit(changedArgs); !got.UnitDrift || got.EnvFileDrift {
		t.Fatalf("args changed since apply: %+v, want unit drift only", got)
	}
	changedEnv := a
	changedEnv.EnvVars = []store.EnvVar{{Name: "MODE", Value: "debug"}}
	if got := InspectUnit(changedEnv); got.UnitDrift || !got.EnvFileDrift {
		t.Fatalf("env changed since apply: %+v, want env file drift only", got)
	}
	noEnv := a
	noEnv.EnvVars = nil
	if got := InspectUnit(noEnv); !got.UnitDrift || !got.EnvFileDrift {
		t.Fatalf("all variables removed since apply: %+v, want both (the unit loses EnvironmentFile=, the file is stale)", got)
	}
}

func TestInspectService_ParsesSystemctlShow(t *testing.T) {
	var gotArgs []string
	t.Cleanup(SetRunSystemctlForTest(func(name string, args ...string) ([]byte, error) {
		gotArgs = append([]string{name}, args...)
		return []byte("ActiveState=active\nSubState=running\nNRestarts=3\nActiveEnterTimestamp=Mon 2026-12-07 10:11:12 UTC\n"), nil
	}))
	d := InspectService("svc.service")
	if d.ActiveState != "active" || d.SubState != "running" || d.NRestarts == nil || *d.NRestarts != 3 || d.Since == nil || d.Since.UTC().Format("2006-01-02T15:04:05Z") != "2026-12-07T10:11:12Z" {
		t.Fatalf("InspectService = %+v", d)
	}
	if len(gotArgs) < 2 || gotArgs[0] != "show" || !strings.Contains(strings.Join(gotArgs, " "), "-- svc.service") {
		t.Fatalf("systemctl invoked as %v, want show ... -- svc.service", gotArgs)
	}
}

func TestInspectService_UnknownWhenSystemctlFails(t *testing.T) {
	t.Cleanup(SetRunSystemctlForTest(func(string, ...string) ([]byte, error) { return nil, os.ErrNotExist }))
	d := InspectService("svc.service")
	if d.ActiveState != "unknown" || d.NRestarts != nil || d.Since != nil {
		t.Fatalf("InspectService without systemd = %+v, want unknown with no counters", d)
	}
	if d := InspectService(" "); d.ActiveState != "unknown" {
		t.Fatalf("empty service name = %+v", d)
	}
}
