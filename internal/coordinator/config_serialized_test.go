package coordinator

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 K (FR-049): a config job is an ordinary job of its app, so it never overlaps a deploy of the
// same app, and neither is lost: both end succeeded, in the order they were queued.
func TestApplyConfig_SerializedWithDeploy(t *testing.T) {
	t.Parallel()
	var running, maxConcurrent atomic.Int32
	var mu sync.Mutex
	var order []string

	runner := func(app *store.App, jobID, tag string) (store.DownloadSummary, error) {
		cur := running.Add(1)
		for {
			old := maxConcurrent.Load()
			if cur <= old || maxConcurrent.CompareAndSwap(old, cur) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		mu.Lock()
		order = append(order, tag)
		mu.Unlock()
		running.Add(-1)
		return store.DownloadSummary{}, nil
	}

	c, apps, q := newTestCoordinator(t, runner)
	app, err := apps.Create("cfg-app", "secret1", "/bin/cfg1", "cfg1.service", "org/cfg1", "artifact1")
	if err != nil {
		t.Fatalf("Create app: %v", err)
	}
	if err := q.Enqueue(app.ID, "v1"); err != nil {
		t.Fatalf("Enqueue deploy: %v", err)
	}
	cfgJob, err := q.EnqueueConfig(app.ID, "config-1")
	if err != nil {
		t.Fatalf("EnqueueConfig: %v", err)
	}
	if j, _ := q.GetJob(cfgJob); j == nil || j.Trigger != "config" {
		t.Fatalf("job = %+v, want trigger config", j)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.Start(ctx)

	deadline := time.After(5 * time.Second)
	for {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for the deploy and the config job")
		default:
		}
		items, err := q.ListByStatus("succeeded")
		if err != nil {
			t.Fatalf("ListByStatus: %v", err)
		}
		if len(items) == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	c.Wait()

	if maxConcurrent.Load() > 1 {
		t.Errorf("a config job overlapped a deploy of the same app: max concurrency %d", maxConcurrent.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(order) != 2 || order[0] != "v1" || order[1] != "config-1" {
		t.Errorf("order = %v, want [v1 config-1]", order)
	}
}
