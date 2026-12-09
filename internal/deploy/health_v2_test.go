package deploy

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// T095 (FR-053, US12, NC-26): the health gate takes a per-app startup timeout and an
// optional soak window. Time is virtual: deployHealthCheckSleep only advances a clock.

// timeScript answers systemctl from the virtual clock. activeAt and restartsAt receive
// the virtual time (the sum of the sleeps so far) and return the answer at that moment.
type timeScript struct {
	mu         sync.Mutex
	now        time.Duration
	sleeps     []time.Duration
	activeAt   func(now time.Duration) string
	restartsAt func(now time.Duration) int
	onSleep    func(now time.Duration, d time.Duration)
	restarted  int // "systemctl restart" calls so far
}

func (s *timeScript) run(name string, args ...string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch name {
	case "restart":
		s.restarted++
		return []byte("restarted"), nil
	case "is-active":
		st := s.activeAt(s.now)
		if st != "active" {
			return []byte(st + "\n"), fmt.Errorf("exit status 3")
		}
		return []byte(st + "\n"), nil
	case "show":
		return []byte(fmt.Sprintf("%d\n", s.restartsAt(s.now))), nil
	}
	return nil, fmt.Errorf("unexpected systemctl command %q", name)
}

func stubTimeScript(t *testing.T, s *timeScript) {
	t.Helper()
	stubSystemctl(t, s.run)
	original := deployHealthCheckSleep
	deployHealthCheckSleep = func(d time.Duration) {
		s.mu.Lock()
		before := s.now
		s.now += d
		s.sleeps = append(s.sleeps, d)
		hook := s.onSleep
		s.mu.Unlock()
		if hook != nil {
			hook(before, d)
		}
	}
	t.Cleanup(func() { deployHealthCheckSleep = original })
}

func v2App(t *testing.T, startup, soak int) (*store.App, []byte) {
	t.Helper()
	a := testApp(t.TempDir())
	a.StartupTimeoutSec = startup
	a.SoakSec = soak
	original := elfBinary("old-binary")
	if err := os.WriteFile(a.BinaryPath, original, 0755); err != nil {
		t.Fatal(err)
	}
	return a, original
}

func steadyRestarts(int) func(time.Duration) int { return func(time.Duration) int { return 0 } }

// A service that needs 45 s to become active passes with startupTimeoutSec 60, and the
// same service fails with the default 30 s: the setting is what changed the outcome.
func TestHealthV2_Startup45sWithTimeout60Succeeds(t *testing.T) {
	slow := func(now time.Duration) string {
		if now < 45*time.Second {
			return "activating"
		}
		return "active"
	}
	a, _ := v2App(t, 60, 0)
	s := &timeScript{activeAt: slow, restartsAt: steadyRestarts(0)}
	stubTimeScript(t, s)
	if _, err := DeployArtifact(a, "job-v2-slow", "v2", progress.NewProgressTracker(), deployClientWithBody(elfBinary("new-binary")), nil, nil); err != nil {
		t.Fatalf("a 45 s startup with startupTimeoutSec=60 must succeed: %v", err)
	}
	if s.now < 45*time.Second || s.now > 60*time.Second {
		t.Errorf("waited %v, want between 45 s and 60 s", s.now)
	}

	def, original := v2App(t, 0, 0) // 0 = not set = the 30 s default
	d := &timeScript{activeAt: slow, restartsAt: steadyRestarts(0)}
	stubTimeScript(t, d)
	_, err := DeployArtifact(def, "job-v2-slow-default", "v2", progress.NewProgressTracker(), deployClientWithBody(elfBinary("new-binary")), nil, nil)
	if err == nil || FailureCodeOf(err) != FailHealthTimeout {
		t.Fatalf("the same service with the default timeout: err = %v (code %q), want health_timeout", err, FailureCodeOf(err))
	}
	assertFileBytes(t, def.BinaryPath, original)
}

// The configured timeout is the bound for the NEW binary: never active gives up at
// exactly startupTimeoutSec (plus the rollback watch of the restored binary).
func TestHealthV2_NeverActiveGivesUpAtTheConfiguredTimeout(t *testing.T) {
	a, _ := v2App(t, 60, 0)
	s := &timeScript{activeAt: func(time.Duration) string { return "activating" }, restartsAt: steadyRestarts(0)}
	stubTimeScript(t, s)
	_, err := DeployArtifact(a, "job-v2-never", "v2", progress.NewProgressTracker(), deployClientWithBody(elfBinary("new-binary")), nil, nil)
	if err == nil || FailureCodeOf(err) != FailHealthTimeout {
		t.Fatalf("err = %v (code %q), want health_timeout", err, FailureCodeOf(err))
	}
	if want := 60*time.Second + rollbackWatchMaxWait; s.now != want {
		t.Errorf("virtual wait = %v, want exactly %v (60 s new binary + rollback watch)", s.now, want)
	}
}

// A crash 60 s into a 120 s soak is caught and rolls back with health_crashloop; the
// deploy does not wait for the end of the soak.
func TestHealthV2_CrashAt60sDuringSoak120RollsBack(t *testing.T) {
	a, original := v2App(t, 0, 120)
	// healthy at ~6 s (3 samples x 2 s), so the soak runs from 6 s; NRestarts rises at 66 s.
	crashAt := 6*time.Second + 60*time.Second
	s := &timeScript{
		activeAt: func(time.Duration) string { return "active" },
		restartsAt: func(now time.Duration) int {
			if now >= crashAt {
				return 1
			}
			return 0
		},
	}
	stubTimeScript(t, s)
	tracker := progress.NewProgressTracker()
	_, err := DeployArtifact(a, "job-v2-crash", "v2", tracker, deployClientWithBody(elfBinary("new-binary")), nil, nil)
	if err == nil {
		t.Fatal("a crash loop during the soak must fail the deploy")
	}
	if FailureCodeOf(err) != FailHealthCrashloop {
		t.Errorf("failure code = %q, want health_crashloop (err: %v)", FailureCodeOf(err), err)
	}
	if !errors.Is(err, store.ErrRolledBack) {
		t.Errorf("the deploy must be rolled back (ErrRolledBack): %v", err)
	}
	assertFileBytes(t, a.BinaryPath, original)
	if s.now >= 6*time.Second+120*time.Second {
		t.Errorf("waited %v: the soak was not cut short by the crash", s.now)
	}
	if phase, rolled := tracker.PhaseAtEnd(a.ID, "job-v2-crash"); phase != progress.ProgressStageSoak || !rolled {
		t.Errorf("phase at end = %q rolled back = %v, want soak and true", phase, rolled)
	}
}

// The soak samples every 10 s, the last sample at the end of the window.
func TestHealthV2_SoakSamplingInterval10s(t *testing.T) {
	a, _ := v2App(t, 0, 35)
	s := &timeScript{activeAt: func(time.Duration) string { return "active" }, restartsAt: steadyRestarts(0)}
	stubTimeScript(t, s)
	if _, err := DeployArtifact(a, "job-v2-sample", "v2", progress.NewProgressTracker(), deployClientWithBody(elfBinary("new-binary")), nil, nil); err != nil {
		t.Fatalf("a healthy soak must succeed: %v", err)
	}
	// 3 startup samples of 2 s, then the soak: 10, 10, 10 and the 5 s left.
	want := []time.Duration{2 * time.Second, 2 * time.Second, 2 * time.Second, 10 * time.Second, 10 * time.Second, 10 * time.Second, 5 * time.Second}
	if len(s.sleeps) != len(want) {
		t.Fatalf("sleeps = %v, want %v", s.sleeps, want)
	}
	for i := range want {
		if s.sleeps[i] != want[i] {
			t.Errorf("sleep %d = %v, want %v (all: %v)", i, s.sleeps[i], want[i], s.sleeps)
		}
	}
}

// During the soak the job is still running: the phase is soak and the entry is not
// finished; it succeeds only after the window.
func TestHealthV2_JobStaysInProgressDuringSoak(t *testing.T) {
	a, _ := v2App(t, 0, 30)
	tracker := progress.NewProgressTracker()
	var seen []string
	s := &timeScript{activeAt: func(time.Duration) string { return "active" }, restartsAt: steadyRestarts(0)}
	s.onSleep = func(before, d time.Duration) {
		if before < 6*time.Second {
			return // still in the startup check
		}
		snap, ok := tracker.Snapshot(a.ID)
		if !ok {
			seen = append(seen, "no entry")
			return
		}
		seen = append(seen, snap.Phase)
	}
	stubTimeScript(t, s)
	if _, err := DeployArtifact(a, "job-v2-inprog", "v2", tracker, deployClientWithBody(elfBinary("new-binary")), nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 3 {
		t.Fatalf("soak sleeps observed = %v, want 3 (10, 10, 10 s)", seen)
	}
	for i, p := range seen {
		if p != progress.ProgressStageSoak {
			t.Errorf("phase at soak sample %d = %q, want %q (the job must stay in progress)", i, p, progress.ProgressStageSoak)
		}
	}
	if snap, _ := tracker.Snapshot(a.ID); snap == nil || snap.Phase != progress.ProgressStageSucceeded {
		t.Errorf("after the soak the phase = %+v, want succeeded", snap)
	}
}

// soak 0 (the default) adds no sleep and no phase: the v1.18.0 timeline is unchanged.
func TestHealthV2_NoSoakByDefault(t *testing.T) {
	a, _ := v2App(t, 0, 0)
	s := &timeScript{activeAt: func(time.Duration) string { return "active" }, restartsAt: steadyRestarts(0)}
	stubTimeScript(t, s)
	if _, err := DeployArtifact(a, "job-v2-nosoak", "v2", progress.NewProgressTracker(), deployClientWithBody(elfBinary("new-binary")), nil, nil); err != nil {
		t.Fatal(err)
	}
	if s.now != 3*healthInterval {
		t.Errorf("waited %v, want exactly 3 samples (%v)", s.now, 3*healthInterval)
	}
}

// The unit going failed during the soak (not only NRestarts) is caught too.
func TestHealthV2_UnitFailedDuringSoakRollsBack(t *testing.T) {
	a, original := v2App(t, 0, 60)
	s := &timeScript{restartsAt: steadyRestarts(0)}
	// The new binary dies at 26 s; the restored one (after the rollback restart) is fine.
	s.activeAt = func(now time.Duration) string {
		if s.restarted < 2 && now >= 26*time.Second { // 1 = the deploy restart, 2 = the rollback restart
			return "failed"
		}
		return "active"
	}
	stubTimeScript(t, s)
	_, err := DeployArtifact(a, "job-v2-failed", "v2", progress.NewProgressTracker(), deployClientWithBody(elfBinary("new-binary")), nil, nil)
	if err == nil || FailureCodeOf(err) != FailHealthCrashloop {
		t.Fatalf("err = %v (code %q), want health_crashloop", err, FailureCodeOf(err))
	}
	assertFileBytes(t, a.BinaryPath, original)
}
