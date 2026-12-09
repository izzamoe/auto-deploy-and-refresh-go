package deploy

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 NC-19 (self-deploy part; contracts/failure-codes.md rule 2, HANDOFF §6c.5, T062
// follow-up): when the guard of a self-deploy cannot be armed, the new binary is already
// installed and the previous one is put back. That restore is a rollback: the error wraps
// store.ErrRolledBack (the coordinator sets rolled_back = 1) and carries restart_failed (the
// service could not be restarted safely). A failed restore is rollback_failed, not a rollback.

func selfApp(t *testing.T) *store.App {
	t.Helper()
	configureSelf(t, "auto-deploy.service")
	app := testApp(t.TempDir())
	app.ServiceName = "auto-deploy.service"
	if err := os.WriteFile(app.BinaryPath, elfBinary("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	stubDeploySleep(t)
	stubSystemctl(t, func(string, ...string) ([]byte, error) { return []byte("active\n"), nil })
	return app
}

func TestSelfDeployRollback_GuardFailureRestoreIsFlagged(t *testing.T) {
	app := selfApp(t)
	origRun := runSystemdRun
	runSystemdRun = func(...string) ([]byte, error) { return []byte("no systemd"), errors.New("exit status 1") }
	t.Cleanup(func() { runSystemdRun = origRun })

	_, err := DeployArtifactContext(context.Background(), app, "job-self-rb", "v2", progress.NewProgressTracker(), deployClientWithBody(elfBinary("new-binary")), nil, nil)
	if err == nil {
		t.Fatal("want an error: the guard could not be armed")
	}
	if !errors.Is(err, store.ErrRolledBack) {
		t.Errorf("NC-19: restoring the previous binary after the guard failed is not flagged as a rollback: %v", err)
	}
	if code := FailureCodeOf(err); code != FailRestartFailed {
		t.Errorf("failure code = %q, want %q", code, FailRestartFailed)
	}
	assertFileBytes(t, app.BinaryPath, elfBinary("old-binary"))
}

func TestSelfDeployRollback_GuardFailureRestoreFailedIsRollbackFailed(t *testing.T) {
	app := selfApp(t)
	origRun := runSystemdRun
	runSystemdRun = func(...string) ([]byte, error) {
		_ = os.Remove(app.BinaryPath + ".bak") // the backup vanished: the restore cannot work
		return []byte("no systemd"), errors.New("exit status 1")
	}
	t.Cleanup(func() { runSystemdRun = origRun })

	_, err := DeployArtifactContext(context.Background(), app, "job-self-rbf", "v2", progress.NewProgressTracker(), deployClientWithBody(elfBinary("new-binary")), nil, nil)
	if err == nil || errors.Is(err, store.ErrRolledBack) {
		t.Fatalf("err = %v, want a failed restore that is NOT a rollback", err)
	}
	if code := FailureCodeOf(err); code != FailRollbackFailed {
		t.Errorf("failure code = %q, want %q", code, FailRollbackFailed)
	}
}
