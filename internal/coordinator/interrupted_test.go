package coordinator

import (
	"context"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 NC-18 (FR-027, FR-029): a job still running when the server shuts down is not a
// "deploy canceled at safe checkpoint" failure: it ends failed with failure_code
// interrupted (retryable) and the phase it was in. NC-27: the phase a job ended in is the
// one before the tracker overwrote it with "failed".

func TestShutdown_MarksInterrupted(t *testing.T) {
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
	tracker := progress.NewProgressTracker()
	ctx, stop := context.WithCancel(context.Background())
	started := make(chan struct{})
	runner := func(app *store.App, jobID, tag string) (store.DownloadSummary, error) {
		tracker.Start(app.ID, jobID, tag) // downloading
		close(started)
		<-ctx.Done() // the download stops with the server
		tracker.Fail(app.ID)
		return store.DownloadSummary{}, ctx.Err()
	}
	c := NewCoordinator(apps, q, runner, tracker)
	app, err := apps.Create("sd", "secret-sd", "/bin/sd", "sd.service", "org/sd", "sd")
	if err != nil {
		t.Fatal(err)
	}
	id, err := q.EnqueueWithID(app.ID, "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	c.Start(ctx)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the job never started")
	}
	stop() // SIGTERM
	c.Wait()
	d, err := q.GetJobDetail(id)
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != "failed" || d.FailureCode != "interrupted" || d.PhaseAtEnd != "downloading" {
		t.Errorf("job ended by the shutdown = %q %q %q (%q), want failed interrupted downloading", d.Status, d.FailureCode, d.PhaseAtEnd, d.ErrorMsg)
	}
}

// The tracker keeps the phase a deploy failed in after Fail overwrote the visible phase.
func TestPhaseAtEnd_TrackerKeepsFailedPhase(t *testing.T) {
	tr := progress.NewProgressTracker()
	tr.Start("a", "j1", "v1")
	tr.SetPhase("a", progress.ProgressStageValidating)
	tr.SetPhase("a", progress.ProgressStageInstalling)
	tr.SetPhase("a", progress.ProgressStageRestarting)
	tr.SetPhase("a", progress.ProgressStageRollback)
	tr.Fail("a")
	if s, _ := tr.Snapshot("a"); s.Phase != progress.ProgressStageFailed {
		t.Fatalf("visible phase = %q, want failed", s.Phase)
	}
	phase, rolledBack := tr.PhaseAtEnd("a", "j1")
	if phase != progress.ProgressStageRestarting || !rolledBack {
		t.Errorf("PhaseAtEnd = %q, %v; want restarting (the phase before rollback), true", phase, rolledBack)
	}
	if phase, _ := tr.PhaseAtEnd("a", "another-job"); phase != "" {
		t.Errorf("PhaseAtEnd of another job = %q, want empty", phase)
	}
	tr.Start("b", "j2", "v1")
	tr.Finish("b")
	if phase, rb := tr.PhaseAtEnd("b", "j2"); phase != progress.ProgressStageSucceeded || rb {
		t.Errorf("PhaseAtEnd of a success = %q %v, want succeeded false", phase, rb)
	}
}
