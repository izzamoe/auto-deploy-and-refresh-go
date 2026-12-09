package deploy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 K (FR-049, NFR-008): the host side of an atomic config apply: write the env file and the
// unit, reload systemd, restart, health gate; on any failure put the previous config back and
// restart again. Synthetic values only.

type configHost struct {
	t       *testing.T
	unitDir string
	envDir  string
	mu      sync.Mutex
	calls   []string
	// crashWhen decides, from the CURRENT env file content, whether the service is dead.
	crashWhen func(envFile string) bool
	// restartFails makes the n-th restart (1-based) fail.
	restartFails map[int]bool
	restarts     int
}

func newConfigHost(t *testing.T) *configHost {
	t.Helper()
	h := &configHost{t: t, unitDir: t.TempDir(), envDir: filepath.Join(t.TempDir(), "env"), restartFails: map[int]bool{}}
	t.Cleanup(SetSystemdUnitDirForTest(h.unitDir))
	t.Cleanup(SetAppEnvDirForTest(h.envDir))
	stubDeploySleep(t)
	stubSystemctl(t, h.systemctl)
	return h
}

func (h *configHost) envFile() string {
	b, _ := os.ReadFile(filepath.Join(h.envDir, "cfg.env"))
	return string(b)
}

func (h *configHost) systemctl(verb string, args ...string) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, verb)
	switch verb {
	case "restart":
		h.restarts++
		if h.restartFails[h.restarts] {
			return []byte("Job failed"), errors.New("exit status 1")
		}
		return []byte("ok"), nil
	case "is-active":
		if h.crashWhen != nil && h.crashWhen(h.envFile()) {
			return []byte("failed\n"), errors.New("exit status 3")
		}
		return []byte("active\n"), nil
	case "show":
		return nil, errors.New("show unsupported")
	}
	return nil, nil
}

func (h *configHost) count(verb string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, c := range h.calls {
		if c == verb {
			n++
		}
	}
	return n
}

func cfgApp(env ...store.EnvVar) store.App {
	return store.App{ID: "app-cfg", Name: "cfg", BinaryPath: "/opt/cfg/cfg", ServiceName: "cfg.service", EnvVars: env}
}

func envOf(pairs ...string) []store.EnvVar {
	var out []store.EnvVar
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, store.EnvVar{Name: pairs[i], Value: pairs[i+1]})
	}
	return out
}

func runConfigApply(t *testing.T, prev, target store.App, restart bool) (ConfigApplyResult, error) {
	t.Helper()
	return ApplyConfigContext(context.Background(), ConfigApplyPlan{Previous: prev, Target: target, Restart: restart, JobID: "job-cfg", Tag: "config-1"}, progress.NewProgressTracker())
}

func TestConfigApply_WritesEnvAndRestarts(t *testing.T) {
	h := newConfigHost(t)
	prev := cfgApp(envOf("MODE", "old")...)
	target := cfgApp(envOf("MODE", "new", "EXTRA", "1")...)
	res, err := runConfigApply(t, prev, target, true)
	if err != nil {
		t.Fatalf("ApplyConfigContext: %v", err)
	}
	env := h.envFile()
	if !strings.Contains(env, `MODE="new"`) || !strings.Contains(env, `EXTRA="1"`) || strings.Contains(env, "old") {
		t.Errorf("env file:\n%s", env)
	}
	if h.count("daemon-reload") != 1 || h.count("restart") != 1 || h.count("is-active") < healthRequiredActive {
		t.Errorf("systemctl calls = %v, want one daemon-reload, one restart and the health samples", h.calls)
	}
	if len(res.UnitSHA256) != 64 {
		t.Errorf("UnitSHA256 = %q, want a sha256 hex of the unit and env file", res.UnitSHA256)
	}
	if fi, _ := os.Stat(filepath.Join(h.envDir, "cfg.env")); fi == nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("env file mode must be 600: %v", fi)
	}
}

func TestConfigApply_UnitSHADependsOnTheConfig(t *testing.T) {
	newConfigHost(t)
	a, err := runConfigApply(t, cfgApp(), cfgApp(envOf("MODE", "a")...), true)
	if err != nil {
		t.Fatal(err)
	}
	b, err := runConfigApply(t, cfgApp(envOf("MODE", "a")...), cfgApp(envOf("MODE", "b")...), true)
	if err != nil {
		t.Fatal(err)
	}
	if a.UnitSHA256 == b.UnitSHA256 {
		t.Error("two different configs gave the same digest")
	}
}

// NFR-008, F20: the new env makes the app crash; the previous env comes back and the service is
// restarted again, the job fails as rolled back.
func TestConfigApply_CrashRevertsEnv(t *testing.T) {
	h := newConfigHost(t)
	h.crashWhen = func(env string) bool { return strings.Contains(env, `CRASH="1"`) }
	prev := cfgApp(envOf("MODE", "old")...)
	// The previous config is live on the host before the apply.
	if err := ApplyServiceUnit(prev); err != nil {
		t.Fatal(err)
	}
	h.calls, h.restarts = nil, 0
	target := cfgApp(envOf("MODE", "new", "CRASH", "1")...)
	_, err := runConfigApply(t, prev, target, true)
	if err == nil {
		t.Fatal("the apply of a crashing config must fail")
	}
	if !errors.Is(err, store.ErrRolledBack) {
		t.Errorf("err = %v, want it to wrap store.ErrRolledBack (the previous config is back)", err)
	}
	if got := FailureCodeOf(err); got != "health_timeout" {
		t.Errorf("failure code = %q, want health_timeout", got)
	}
	env := h.envFile()
	if strings.Contains(env, "CRASH") || !strings.Contains(env, `MODE="old"`) {
		t.Errorf("the env file was not put back:\n%s", env)
	}
	if h.restarts != 2 {
		t.Errorf("restarts = %d, want 2 (the new config, then the old one again)", h.restarts)
	}
}

func TestConfigApply_RevertThatIsAlsoDeadIsRollbackUnhealthy(t *testing.T) {
	h := newConfigHost(t)
	h.crashWhen = func(string) bool { return true } // dead whatever the env says
	prev := cfgApp(envOf("MODE", "old")...)
	if err := ApplyServiceUnit(prev); err != nil {
		t.Fatal(err)
	}
	_, err := runConfigApply(t, prev, cfgApp(envOf("MODE", "new")...), true)
	if got := FailureCodeOf(err); got != FailRollbackUnhealthy {
		t.Fatalf("failure code = %q, want %q (err %v)", got, FailRollbackUnhealthy, err)
	}
	if !strings.Contains(h.envFile(), `MODE="old"`) {
		t.Errorf("the previous env must be back even if the app is still dead:\n%s", h.envFile())
	}
}

func TestConfigApply_RestartFailureRevertsToo(t *testing.T) {
	h := newConfigHost(t)
	h.restartFails[1] = true
	prev := cfgApp(envOf("MODE", "old")...)
	if err := ApplyServiceUnit(prev); err != nil {
		t.Fatal(err)
	}
	_, err := runConfigApply(t, prev, cfgApp(envOf("MODE", "new")...), true)
	if got := FailureCodeOf(err); got != FailRestartFailed {
		t.Fatalf("failure code = %q, want %q (err %v)", got, FailRestartFailed, err)
	}
	if !errors.Is(err, store.ErrRolledBack) {
		t.Errorf("err = %v, want rolled back", err)
	}
	if !strings.Contains(h.envFile(), `MODE="old"`) {
		t.Errorf("env file:\n%s", h.envFile())
	}
}

func TestConfigApply_RevertThatCannotRestartIsRollbackFailed(t *testing.T) {
	h := newConfigHost(t)
	h.restartFails[1], h.restartFails[2] = true, true
	prev := cfgApp(envOf("MODE", "old")...)
	if err := ApplyServiceUnit(prev); err != nil {
		t.Fatal(err)
	}
	_, err := runConfigApply(t, prev, cfgApp(envOf("MODE", "new")...), true)
	if got := FailureCodeOf(err); got != FailRollbackFailed {
		t.Fatalf("failure code = %q, want %q (err %v)", got, FailRollbackFailed, err)
	}
	if errors.Is(err, store.ErrRolledBack) {
		t.Error("a revert that could not restart the service is not a completed rollback")
	}
}

func TestConfigApply_UnitWriteFailure(t *testing.T) {
	h := newConfigHost(t)
	// The unit directory is a regular file: the write must fail.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	restore := SetSystemdUnitDirForTest(filepath.Join(blocker, "units"))
	defer restore()
	_, err := runConfigApply(t, cfgApp(), cfgApp(envOf("MODE", "new")...), true)
	if err == nil {
		t.Fatal("expected a failure")
	}
	if got := FailureCodeOf(err); got != FailUnitWriteFailed {
		t.Errorf("failure code = %q, want %q (err %v)", got, FailUnitWriteFailed, err)
	}
	if h.count("restart") != 0 {
		t.Errorf("the service was restarted although the unit could not be written: %v", h.calls)
	}
}

func TestConfigApply_HandWrittenUnitIsNotTouched(t *testing.T) {
	h := newConfigHost(t)
	hand := filepath.Join(h.unitDir, "cfg.service")
	if err := os.WriteFile(hand, []byte("[Unit]\nDescription=by hand\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := runConfigApply(t, cfgApp(), cfgApp(envOf("MODE", "new")...), true)
	if got := FailureCodeOf(err); got != FailUnitWriteFailed {
		t.Fatalf("failure code = %q, want %q (err %v)", got, FailUnitWriteFailed, err)
	}
	if b, _ := os.ReadFile(hand); !strings.Contains(string(b), "by hand") {
		t.Errorf("the hand-written unit was overwritten:\n%s", b)
	}
	if h.count("restart") != 0 {
		t.Error("nothing may be restarted")
	}
}

func TestConfigApply_NoRestartWritesFilesOnly(t *testing.T) {
	h := newConfigHost(t)
	_, err := runConfigApply(t, cfgApp(), cfgApp(envOf("MODE", "new")...), false)
	if err != nil {
		t.Fatal(err)
	}
	if h.count("restart") != 0 || h.count("is-active") != 0 {
		t.Errorf("restart=false must not restart or sample health: %v", h.calls)
	}
	if !strings.Contains(h.envFile(), `MODE="new"`) {
		t.Errorf("env file:\n%s", h.envFile())
	}
}

func TestConfigApply_ProgressEndsSucceededOrFailed(t *testing.T) {
	h := newConfigHost(t)
	tr := progress.NewProgressTracker()
	if _, err := ApplyConfigContext(context.Background(), ConfigApplyPlan{Previous: cfgApp(), Target: cfgApp(envOf("A", "1")...), Restart: true, JobID: "j1", Tag: "config-1"}, tr); err != nil {
		t.Fatal(err)
	}
	snap, ok := tr.Snapshot("app-cfg")
	if !ok || snap.Phase != progress.ProgressStageSucceeded {
		t.Errorf("after success: %+v, %v", snap, ok)
	}
	h.crashWhen = func(string) bool { return true }
	tr2 := progress.NewProgressTracker()
	_, _ = ApplyConfigContext(context.Background(), ConfigApplyPlan{Previous: cfgApp(), Target: cfgApp(envOf("A", "2")...), Restart: true, JobID: "j2", Tag: "config-2"}, tr2)
	snap, ok = tr2.Snapshot("app-cfg")
	if !ok || snap.Phase != progress.ProgressStageFailed {
		t.Errorf("after failure: %+v, %v", snap, ok)
	}
}

func TestConfigApply_CanceledBeforeStartTouchesNothing(t *testing.T) {
	h := newConfigHost(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := ApplyConfigContext(ctx, ConfigApplyPlan{Previous: cfgApp(), Target: cfgApp(envOf("A", "1")...), Restart: true, JobID: "j", Tag: "config-1"}, progress.NewProgressTracker())
	if err == nil {
		t.Fatal("a canceled context must stop the apply")
	}
	if _, statErr := os.Stat(filepath.Join(h.envDir, "cfg.env")); statErr == nil {
		t.Error("the env file was written although the job was canceled")
	}
}
