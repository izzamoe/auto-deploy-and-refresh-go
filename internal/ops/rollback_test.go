package ops

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/store"
	_ "modernc.org/sqlite"
)

// 003 H (FR-044, FR-045, SC-009): a rollback is a job with trigger=rollback to `previous` or to
// a tag that succeeded before. It is decided from the job history and the release cache, never
// from GitHub: a rollback must work when GitHub cannot be reached.

type fakeCache struct {
	hits  map[string]string // tag -> sha256 held
	opens int
}

func (c *fakeCache) Open(appID, tag string) (string, string, bool, error) {
	c.opens++
	if sha, ok := c.hits[tag]; ok {
		return "/cache/" + appID + "/" + sha, sha, true, nil
	}
	return "", "", false, nil
}

type rollbackFixture struct {
	t     *testing.T
	rb    *Rollback
	apps  *store.AppStore
	queue *store.DeployQueue
	app   *store.App
	cache *fakeCache
}

func newRollbackFixture(t *testing.T) *rollbackFixture {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "rollback.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	queue, err := store.NewDeployQueue(db, 3)
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.Migrate(); err != nil {
		t.Fatal(err)
	}
	apps, err := store.NewAppStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewAdminUserStore(db); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	app, err := apps.Create("alpha", "synthetic-secret-aaaaaaaaaaaaaaaaaaaaaaaa", "/opt/alpha/alpha", "alpha.service", "owner/alpha", "alpha-linux")
	if err != nil {
		t.Fatal(err)
	}
	f := &rollbackFixture{t: t, apps: apps, queue: queue, app: app, cache: &fakeCache{hits: map[string]string{}}}
	f.rb = NewRollback(RollbackConfig{Apps: apps, Queue: queue, Cache: f.cache})
	return f
}

// finish runs the next pending job of the app to the given end.
func (f *rollbackFixture) finish(id, status string, rolledBack bool, sha string) {
	f.t.Helper()
	if _, _, err := f.queue.DequeueNext(f.app.ID); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.queue.MarkTerminal(store.TerminalUpdate{ID: id, Status: status, RolledBack: rolledBack, ArtifactSHA256: sha, ArtifactVerified: sha != ""}); err != nil {
		f.t.Fatal(err)
	}
}

// succeeded records a job of the given trigger that succeeded with the given digest.
func (f *rollbackFixture) succeeded(trigger, tag, sha string) string {
	f.t.Helper()
	var id string
	var err error
	switch trigger {
	case "manual_deploy":
		id, err = f.queue.EnqueueManualWithID(f.app.ID, tag)
	default:
		id, err = f.queue.EnqueueWithID(f.app.ID, tag)
	}
	if err != nil {
		f.t.Fatal(err)
	}
	f.finish(id, "succeeded", false, sha)
	return id
}

func (f *rollbackFixture) failed(tag string, rolledBack bool) {
	f.t.Helper()
	id, err := f.queue.EnqueueWithID(f.app.ID, tag)
	if err != nil {
		f.t.Fatal(err)
	}
	f.finish(id, "failed", rolledBack, "")
}

func (f *rollbackFixture) run(target string) (*RollbackResult, error) {
	return f.rb.Run(context.Background(), f.app.ID, target, "the new release crashes")
}

func triggerOf(t *testing.T, q *store.DeployQueue, jobID string) string {
	t.Helper()
	j, err := q.GetJob(jobID)
	if err != nil || j == nil {
		t.Fatalf("job %s: %v", jobID, err)
	}
	return j.Trigger
}

func TestOps_RollbackPrevious_OfflineCache(t *testing.T) {
	f := newRollbackFixture(t)
	f.succeeded("webhook", "v1", "sha-v1")
	f.succeeded("webhook", "v2", "sha-v2")
	f.cache.hits["v1"] = "sha-v1" // GitHub is not consulted at all: there is no client in the config

	res, err := f.run("previous")
	if err != nil {
		t.Fatal(err)
	}
	if res.Tag != "v1" || res.JobID == "" || res.Source != "cache" {
		t.Fatalf("result = %+v, want a job rolling back to v1 from the cache", res)
	}
	if got := triggerOf(t, f.queue, res.JobID); got != "rollback" {
		t.Errorf("job trigger = %q, want rollback", got)
	}
	if n, _ := f.queue.PendingCount(f.app.ID); n != 1 {
		t.Errorf("pending jobs = %d, want 1", n)
	}
}

func TestOps_RollbackExplicitTagAndTheInstalledTagIsNotATarget(t *testing.T) {
	f := newRollbackFixture(t)
	f.succeeded("webhook", "v1", "sha-v1")
	f.succeeded("webhook", "v2", "sha-v2")
	f.succeeded("webhook", "v3", "sha-v3")

	res, err := f.run("v1")
	if err != nil || res.Tag != "v1" {
		t.Fatalf("explicit target v1: %+v, %v", res, err)
	}
	if _, err := f.run("v3"); !errors.Is(err, ErrRollbackTargetInvalid) {
		t.Errorf("the installed tag as target: %v, want ErrRollbackTargetInvalid (nothing to roll back)", err)
	}
}

func TestOps_RollbackTargetNeverSucceeded400(t *testing.T) {
	f := newRollbackFixture(t)
	f.succeeded("webhook", "v1", "sha-v1")
	f.failed("v2", false)
	f.succeeded("webhook", "v3", "sha-v3")

	for _, target := range []string{"v2", "v9"} {
		if _, err := f.run(target); !errors.Is(err, ErrRollbackTargetInvalid) {
			t.Errorf("target %q: %v, want ErrRollbackTargetInvalid", target, err)
		}
	}
	var ve *ValidationError
	for _, target := range []string{"", "a/../b"} {
		if _, err := f.run(target); !errors.As(err, &ve) {
			t.Errorf("target %q: %v, want a validation error", target, err)
		}
	}
	if _, err := f.rb.Run(context.Background(), f.app.ID, "v1", "  "); !errors.As(err, &ve) {
		t.Errorf("an empty reason: %v, want a validation error", err)
	}
	if n, _ := f.queue.PendingCount(f.app.ID); n != 0 {
		t.Errorf("refused rollbacks queued %d jobs", n)
	}
}

func TestOps_RollbackPreviousCountsManualDeployAndRetry(t *testing.T) {
	f := newRollbackFixture(t)
	f.succeeded("webhook", "v1", "sha-v1")
	f.succeeded("manual_deploy", "v2", "sha-v2")
	// A retry of v2's job installs v3's tag through manual_retry.
	orig := f.succeeded("manual_deploy", "v3", "sha-v3")
	retry, err := f.queue.CreateRetryJob(orig, f.app.ID, "v4")
	if err != nil {
		t.Fatal(err)
	}
	f.finish(retry, "succeeded", false, "sha-v4")

	res, err := f.run("previous")
	if err != nil || res.Tag != "v3" {
		t.Fatalf("previous = %+v, %v; want v3 (the newest succeeded job that is not the installed v4, whatever its trigger)", res, err)
	}
}

func TestOps_RollbackPreviousAfterAutoRollback(t *testing.T) {
	f := newRollbackFixture(t)
	f.succeeded("webhook", "v1", "sha-v1")
	f.succeeded("webhook", "v2", "sha-v2")
	f.failed("v3", true) // v3 failed its health check and the host went back to v2

	res, err := f.run("previous")
	if err != nil || res.Tag != "v1" {
		t.Fatalf("previous = %+v, %v; want v1: installed is v2, and v3 never ran successfully", res, err)
	}
}

func TestOps_RollbackPreviousWithNothingToGoBackTo(t *testing.T) {
	f := newRollbackFixture(t)
	if _, err := f.run("previous"); !errors.Is(err, ErrRollbackTargetInvalid) {
		t.Errorf("no history: %v, want ErrRollbackTargetInvalid", err)
	}
	f.succeeded("webhook", "v1", "sha-v1")
	if _, err := f.run("previous"); !errors.Is(err, ErrRollbackTargetInvalid) {
		t.Errorf("only the installed release: %v, want ErrRollbackTargetInvalid", err)
	}
}

func TestOps_RollbackCacheMissOrCorruptedDownloadsAgain(t *testing.T) {
	f := newRollbackFixture(t)
	f.succeeded("webhook", "v1", "sha-v1")
	f.succeeded("webhook", "v2", "sha-v2")
	// Nothing cached (or a corrupted file: the cache reports a miss): the job downloads again.
	res, err := f.run("v1")
	if err != nil || res.Source != "download" {
		t.Fatalf("cache miss: %+v, %v; want source download", res, err)
	}
}

func TestOps_RollbackDigestMismatchIgnoresTheCachedFile(t *testing.T) {
	f := newRollbackFixture(t)
	f.succeeded("webhook", "v1", "sha-v1")
	f.succeeded("webhook", "v2", "sha-v2")
	// The cache holds another file than the one recorded when v1 was deployed: not trusted.
	f.cache.hits["v1"] = "sha-of-something-else"
	res, err := f.run("v1")
	if err != nil || res.Source != "download" {
		t.Fatalf("cached digest differs from the recorded one: %+v, %v; want source download", res, err)
	}
}

func TestOps_RollbackIdempotent(t *testing.T) {
	f := newRollbackFixture(t)
	f.succeeded("webhook", "v1", "sha-v1")
	f.succeeded("webhook", "v2", "sha-v2")

	first, err := f.run("v1")
	if err != nil {
		t.Fatal(err)
	}
	// The same rollback again while the first one waits: a duplicate that names the active job.
	_, err = f.run("previous")
	var dup *store.DuplicateError
	if !errors.As(err, &dup) || dup.ActiveJobID != first.JobID {
		t.Fatalf("second rollback to the same tag: %v, want a duplicate naming %s", err, first.JobID)
	}
	if n, _ := f.queue.PendingCount(f.app.ID); n != 1 {
		t.Errorf("pending jobs = %d, want 1", n)
	}
}

func TestOps_RollbackRefusals(t *testing.T) {
	f := newRollbackFixture(t)
	f.succeeded("webhook", "v1", "sha-v1")
	f.succeeded("webhook", "v2", "sha-v2")

	if _, err := f.rb.Run(context.Background(), "no-such-app", "v1", "r"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown app: %v, want ErrNotFound", err)
	}
	if err := f.apps.SetEnabled(f.app.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run("v1"); !errors.Is(err, ErrAppDisabled) {
		t.Errorf("disabled app: %v, want ErrAppDisabled", err)
	}
}
