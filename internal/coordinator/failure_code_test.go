package coordinator

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 B (FR-027, FR-029, SC-007, contracts/failure-codes.md rules 1-3): a job the coordinator
// ends as failed always stores a failure code (classified from the error type) and the
// phase it failed in (captured before the tracker overwrites it with "failed", NC-27);
// rolled_back stays a separate flag.

// runFailing runs one job whose runner moves the tracker through phases and returns err.
func runFailing(t *testing.T, phases []string, run func() error) *store.JobDetail {
	t.Helper()
	tracker := progress.NewProgressTracker()
	var c *Coordinator
	runner := func(app *store.App, jobID, tag string) (store.DownloadSummary, error) {
		tracker.Start(app.ID, jobID, tag)
		for _, p := range phases {
			tracker.SetPhase(app.ID, p)
		}
		err := run()
		if err == nil {
			tracker.Finish(app.ID)
		} else {
			tracker.Fail(app.ID) // what DeployArtifact does on every failure
		}
		return store.DownloadSummary{}, err
	}
	db := newTestDB(t)
	apps, err := store.NewAppStore(db)
	if err != nil {
		t.Fatal(err)
	}
	q, err := store.NewDeployQueue(db, 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Migrate(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewAdminUserStore(db); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	c = NewCoordinator(apps, q, runner, tracker)
	app, err := apps.Create("fc", "secret-fc", "/bin/fc", "fc.service", "org/fc", "fc")
	if err != nil {
		t.Fatal(err)
	}
	id, err := q.EnqueueWithID(app.ID, "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.Start(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for {
		d, err := q.GetJobDetail(id)
		if err == nil && store.IsTerminalStatus(d.Status) {
			cancel()
			c.Wait()
			d, _ = q.GetJobDetail(id)
			return d
		}
		if time.Now().After(deadline) {
			t.Fatal("job never ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFailureCode_CoordinatorStoresCodeAndPhase(t *testing.T) {
	cases := []struct {
		name       string
		phases     []string
		err        error
		panic      bool
		wantCode   string
		wantPhase  string
		rolledBack bool
	}{
		{name: "artifact error", phases: []string{"validating"},
			err: &deploy.ArtifactError{Code: deploy.CodeArtifactArchMismatch, Msg: "built for arm64"}, wantCode: "artifact_arch_mismatch", wantPhase: "validating"},
		{name: "health crash loop rolled back", phases: []string{"validating", "installing", "restarting", "healthcheck", "rollback"},
			err:      deploy.WithFailureCode("health_crashloop", fmt.Errorf("service failed the health check after deploy: restart loop; rolled back: %w", store.ErrRolledBack)),
			wantCode: "health_crashloop", wantPhase: "healthcheck", rolledBack: true},
		{name: "rollback failed", phases: []string{"restarting", "rollback"},
			err:      deploy.WithFailureCode("rollback_failed", errors.New("restart service: exit status 1; rollback restart failed")),
			wantCode: "rollback_failed", wantPhase: "rollback"},
		{name: "download failed", phases: nil,
			err: deploy.WithFailureCode("download_failed", errors.New("download failed: reset")), wantCode: "download_failed", wantPhase: "downloading"},
		{name: "unclassified error", phases: []string{"installing"}, err: errors.New("brand new failure"), wantCode: "internal_error", wantPhase: "installing"},
		{name: "runner panic", phases: []string{"backing_up"}, panic: true, wantCode: "internal_error", wantPhase: "backing_up"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := runFailing(t, tc.phases, func() error {
				if tc.panic {
					panic("synthetic runner panic")
				}
				return tc.err
			})
			if d.Status != "failed" || d.FailureCode != tc.wantCode || d.PhaseAtEnd != tc.wantPhase || d.RolledBack != tc.rolledBack {
				t.Errorf("job = status %q failure_code %q phase_at_end %q rolled_back %v, want failed %q %q %v",
					d.Status, d.FailureCode, d.PhaseAtEnd, d.RolledBack, tc.wantCode, tc.wantPhase, tc.rolledBack)
			}
		})
	}
}

// A success stores no failure code and the phase "succeeded".
func TestFailureCode_CoordinatorSuccessHasNoCode(t *testing.T) {
	d := runFailing(t, []string{"healthcheck"}, func() error { return nil })
	if d.Status != "succeeded" || d.FailureCode != "" || d.PhaseAtEnd != "succeeded" {
		t.Errorf("success: status %q failure_code %q phase_at_end %q, want succeeded, '' and succeeded", d.Status, d.FailureCode, d.PhaseAtEnd)
	}
}
