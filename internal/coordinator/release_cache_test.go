package coordinator

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// runOneJobWith runs one deploy (app binary /bin/app, tag v1.2.3) through a coordinator that
// configure has set up, and waits for the job and the coordinator to end.
func runOneJobWith(t *testing.T, runner CoordinatorRunner, configure func(*Coordinator)) (store.App, string, *store.DeployQueue) {
	t.Helper()
	c, apps, q := newTestCoordinator(t, runner)
	if _, err := store.NewAdminUserStore(q.DB()); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(q.DB()); err != nil {
		t.Fatal(err)
	}
	configure(c)
	app, err := apps.Create("app", "secret1", "/bin/app", "app.service", "org/repo", "artifact")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(app.ID, "v1.2.3"); err != nil {
		t.Fatal(err)
	}
	ctx, cancelCtx := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelCtx()
	c.Start(ctx)
	deadline := time.After(5 * time.Second)
	var jobID string
	for {
		var status string
		err := q.DB().QueryRow(`SELECT id, status FROM deploy_jobs WHERE app_id = ?`, app.ID).Scan(&jobID, &status)
		if err == nil && (status == "succeeded" || status == "failed" || status == "canceled") {
			break
		}
		select {
		case <-deadline:
			t.Fatal("job never finished")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancelCtx()
	c.Wait()
	return *app, jobID, q
}

// 003 H (FR-045): a deploy that succeeded fills the release cache with the binary that was
// installed; a failed deploy does not, and a cache that fails never fails the deploy.

type fakeReleaseCache struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (f *fakeReleaseCache) Add(appID, tag, binaryPath, sha256 string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, appID+"|"+tag+"|"+binaryPath+"|"+sha256)
	return f.err
}

func (f *fakeReleaseCache) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func TestReleaseCache_FilledAfterASuccessfulDeploy(t *testing.T) {
	rc := &fakeReleaseCache{}
	app, jobID, q := runOneJobWith(t, func(app *store.App, jobID, tag string) (store.DownloadSummary, error) {
		return store.DownloadSummary{Bytes: 10, SHA256: "abc123", Verified: true}, nil
	}, func(c *Coordinator) { c.SetReleaseCache(rc) })

	want := app.ID + "|v1.2.3|/bin/app|abc123"
	if got := rc.snapshot(); len(got) != 1 || got[0] != want {
		t.Errorf("cache calls = %v, want [%s]", got, want)
	}
	if j, _ := q.GetJob(jobID); j == nil || j.Status != "succeeded" {
		t.Errorf("job = %+v", j)
	}
}

func TestReleaseCache_NotFilledByAFailedOrRolledBackDeploy(t *testing.T) {
	for name, runErr := range map[string]error{"failed": errors.New("boom"), "rolled back": store.ErrRolledBack} {
		t.Run(name, func(t *testing.T) {
			rc := &fakeReleaseCache{}
			runOneJobWith(t, func(app *store.App, jobID, tag string) (store.DownloadSummary, error) {
				return store.DownloadSummary{Bytes: 10, SHA256: "abc123"}, runErr
			}, func(c *Coordinator) { c.SetReleaseCache(rc) })
			if got := rc.snapshot(); len(got) != 0 {
				t.Errorf("cache calls = %v after a deploy that did not succeed", got)
			}
		})
	}
}

func TestReleaseCache_NoDigestMeansNothingToCache(t *testing.T) {
	rc := &fakeReleaseCache{}
	runOneJobWith(t, func(app *store.App, jobID, tag string) (store.DownloadSummary, error) {
		return store.DownloadSummary{Bytes: 10}, nil
	}, func(c *Coordinator) { c.SetReleaseCache(rc) })
	if got := rc.snapshot(); len(got) != 0 {
		t.Errorf("cache calls = %v for a deploy whose digest is unknown", got)
	}
}

func TestReleaseCache_AFailingCacheDoesNotFailTheDeploy(t *testing.T) {
	rc := &fakeReleaseCache{err: errors.New("no space left on device")}
	_, jobID, q := runOneJobWith(t, func(app *store.App, jobID, tag string) (store.DownloadSummary, error) {
		return store.DownloadSummary{Bytes: 10, SHA256: "abc123"}, nil
	}, func(c *Coordinator) { c.SetReleaseCache(rc) })
	if j, _ := q.GetJob(jobID); j == nil || j.Status != "succeeded" {
		t.Errorf("job = %+v, want succeeded although the cache could not be filled", j)
	}
	if len(rc.snapshot()) != 1 {
		t.Errorf("the cache was not asked: %v", rc.snapshot())
	}
}
