package deploy

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 H (FR-046): after an automatic rollback the restored binary is watched too. Evidence that
// it is dead (the unit failed or stopped, or it restarts itself in a loop) is rollback_unhealthy;
// a restored binary that is up keeps the original failure code and the "rolled back" outcome.

// rollbackWorld scripts systemctl for a deploy whose new binary never becomes active and whose
// restored binary behaves as afterRollback says. restarts counts the restart calls: the first is
// the install of the new binary, the second the restart of the old one.
type rollbackWorld struct {
	restarts      int
	afterRollback func(verb string, args []string) ([]byte, error)
}

func (w *rollbackWorld) run(verb string, args ...string) ([]byte, error) {
	if verb == "restart" {
		w.restarts++
		return []byte("ok"), nil
	}
	if w.restarts >= 2 {
		return w.afterRollback(verb, args)
	}
	switch verb {
	case "is-active":
		return []byte("activating\n"), errors.New("exit status 3")
	case "show":
		if strings.Contains(strings.Join(args, " "), "LoadState") {
			return []byte("loaded\n"), nil
		}
		return nil, errors.New("show unsupported")
	}
	return nil, nil
}

func deployWithRollbackWorld(t *testing.T, w *rollbackWorld) error {
	t.Helper()
	app := testApp(t.TempDir())
	if err := os.WriteFile(app.BinaryPath, elfBinary("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	stubDeploySleep(t)
	stubSystemctl(t, w.run)
	_, err := DeployArtifactContext(context.Background(), app, "job-rbh", "v2", progress.NewProgressTracker(),
		deployClientWithBody(elfBinary("new-binary")), nil, nil)
	if err == nil {
		t.Fatal("deploy succeeded, want a failure")
	}
	return err
}

func TestRollbackHealth_RestoredBinaryFailed(t *testing.T) {
	w := &rollbackWorld{afterRollback: func(verb string, _ []string) ([]byte, error) {
		if verb == "is-active" {
			return []byte("failed\n"), errors.New("exit status 3")
		}
		return nil, errors.New("show unsupported")
	}}
	err := deployWithRollbackWorld(t, w)
	if got := FailureCodeOf(err); got != FailRollbackUnhealthy {
		t.Fatalf("FailureCodeOf(%v) = %q, want %q", err, got, FailRollbackUnhealthy)
	}
	if !errors.Is(err, store.ErrRolledBack) {
		t.Errorf("the previous binary was put back, so the error still says rolled back: %v", err)
	}
}

func TestRollbackHealth_RestoredBinaryInactive(t *testing.T) {
	w := &rollbackWorld{afterRollback: func(verb string, _ []string) ([]byte, error) {
		if verb == "is-active" {
			return []byte("inactive\n"), errors.New("exit status 3")
		}
		return nil, errors.New("show unsupported")
	}}
	if got := FailureCodeOf(deployWithRollbackWorld(t, w)); got != FailRollbackUnhealthy {
		t.Fatalf("FailureCodeOf = %q, want %q", got, FailRollbackUnhealthy)
	}
}

func TestRollbackHealth_RestoredBinaryRestartLoop(t *testing.T) {
	samples := 0
	w := &rollbackWorld{afterRollback: func(verb string, _ []string) ([]byte, error) {
		switch verb {
		case "is-active":
			return []byte("active\n"), nil
		case "show":
			samples++
			// The first read is the baseline; every later one has restarted once more.
			return []byte(strconv.Itoa(samples) + "\n"), nil
		}
		return nil, nil
	}}
	if got := FailureCodeOf(deployWithRollbackWorld(t, w)); got != FailRollbackUnhealthy {
		t.Fatalf("FailureCodeOf = %q, want %q", got, FailRollbackUnhealthy)
	}
}

func TestRollbackHealth_RestoredBinaryHealthyKeepsOriginalCode(t *testing.T) {
	w := &rollbackWorld{afterRollback: func(verb string, _ []string) ([]byte, error) {
		if verb == "is-active" {
			return []byte("active\n"), nil
		}
		return nil, errors.New("show unsupported")
	}}
	err := deployWithRollbackWorld(t, w)
	if got := FailureCodeOf(err); got != "health_timeout" {
		t.Fatalf("FailureCodeOf(%v) = %q, want health_timeout", err, got)
	}
	if !errors.Is(err, store.ErrRolledBack) {
		t.Errorf("want rolled back: %v", err)
	}
}

// A restored binary that is merely slow to become active (still "activating" when the watch
// ends) is not evidence of death: it ran before, so the rollback stays a rollback.
func TestRollbackHealth_RestoredBinaryStillActivatingIsNotDead(t *testing.T) {
	w := &rollbackWorld{afterRollback: func(verb string, _ []string) ([]byte, error) {
		if verb == "is-active" {
			return []byte("activating\n"), errors.New("exit status 3")
		}
		return nil, errors.New("show unsupported")
	}}
	if got := FailureCodeOf(deployWithRollbackWorld(t, w)); got != "health_timeout" {
		t.Fatalf("FailureCodeOf = %q, want health_timeout", got)
	}
}

// FR-046 must not loosen the old guarantees (HANDOFF §6f.1): a NEW binary that never becomes
// healthy still fails after exactly healthMaxWait, and the rollback still puts the old bytes back.
func TestRollbackHealth_NewDeployStillFailsAt30Seconds(t *testing.T) {
	app := testApp(t.TempDir())
	if err := os.WriteFile(app.BinaryPath, elfBinary("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := &healthScript{activeSeq: []string{"activating"}}
	stubHealth(t, h)
	var atRollbackRestart time.Duration
	stubSystemctl(t, func(name string, args ...string) ([]byte, error) {
		if name == "restart" {
			h.mu.Lock()
			if h.restarts+1 == 2 { // the second restart is the rollback's
				atRollbackRestart = h.slept
			}
			h.mu.Unlock()
		}
		return h.run(name, args...)
	})
	_, err := DeployArtifact(app, "job-rbh-30", "v2", progress.NewProgressTracker(), deployClientWithBody(elfBinary("new-binary")), nil, nil)
	if err == nil {
		t.Fatal("a service stuck in activating must fail the deploy")
	}
	if atRollbackRestart != healthMaxWait {
		t.Errorf("the new binary was waited for %v before the rollback, want exactly %v", atRollbackRestart, healthMaxWait)
	}
	if got := FailureCodeOf(err); got != "health_timeout" {
		t.Errorf("FailureCodeOf = %q, want health_timeout (a restored binary that is only slow is not unhealthy)", got)
	}
}

func TestRollbackHealth_RollbackStillRestoresOldBytes(t *testing.T) {
	healthy := func(verb string, _ []string) ([]byte, error) {
		if verb == "is-active" {
			return []byte("active\n"), nil
		}
		return nil, errors.New("show unsupported")
	}
	dead := func(verb string, _ []string) ([]byte, error) {
		if verb == "is-active" {
			return []byte("failed\n"), errors.New("exit status 3")
		}
		return nil, errors.New("show unsupported")
	}
	for name, after := range map[string]func(string, []string) ([]byte, error){"restored binary healthy": healthy, "restored binary dead": dead} {
		t.Run(name, func(t *testing.T) {
			app := testApp(t.TempDir())
			original := elfBinary("old-binary")
			if err := os.WriteFile(app.BinaryPath, original, 0o755); err != nil {
				t.Fatal(err)
			}
			stubDeploySleep(t)
			stubSystemctl(t, (&rollbackWorld{afterRollback: after}).run)
			_, err := DeployArtifactContext(context.Background(), app, "job-rbh-bytes", "v2", progress.NewProgressTracker(),
				deployClientWithBody(elfBinary("new-binary")), nil, nil)
			if err == nil || !errors.Is(err, store.ErrRolledBack) {
				t.Fatalf("err = %v, want a rolled back failure", err)
			}
			assertFileBytes(t, app.BinaryPath, original)
		})
	}
}
