package main

import (
	"database/sql"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// T096 (FR-054): the watcher in main is wired to the real stores: every app's service is
// watched, a deploy that is running for an app owns its window, and the notice reaches the
// owner's notifier with the app's NAME.

type captureNotifier struct {
	mu   sync.Mutex
	text []string
}

func (c *captureNotifier) Notify(t string) {
	c.mu.Lock()
	c.text = append(c.text, t)
	c.mu.Unlock()
}

func TestCrashloopWatch_WiredToTheStoresAndTheNotifier(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "crashloop.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	q, err := store.NewDeployQueue(db, 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Migrate(); err != nil {
		t.Fatal(err)
	}
	apps, err := store.NewAppStore(db)
	if err != nil {
		t.Fatal(err)
	}
	web, err := apps.Create("web-api", "secret-crashloop-0123456789", "/opt/web/web", "web.service", "o/web", "web")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := apps.Create("worker", "secret-crashloop-9876543210", "/opt/w/w", "worker.service", "o/w", "w"); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	restarts := map[string]int{"web.service": 0, "worker.service": 0}
	read := func(service string) (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		n, ok := restarts[service]
		return n, ok
	}
	set := func(service string, n int) {
		mu.Lock()
		restarts[service] = n
		mu.Unlock()
	}
	rec := &captureNotifier{}
	w := newCrashloopWatcher(apps, q, ops.NewCrashloopNotifier(func() ops.Notifier { return rec }, nil), read)

	w.Round() // baselines
	set("web.service", 3)
	set("worker.service", 5)

	// A deploy is running for worker: its rise belongs to the deploy, not to the watcher.
	id, err := q.EnqueueWithID(workerID(t, apps), "v1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.DequeueNext(workerID(t, apps)); err != nil {
		t.Fatal(err)
	}
	w.Round()
	rec.mu.Lock()
	got := append([]string(nil), rec.text...)
	rec.mu.Unlock()
	if len(got) != 1 || !strings.Contains(got[0], "web-api") || !strings.Contains(got[0], "web.service") {
		t.Fatalf("notices = %q, want exactly one, naming web-api / web.service (worker has a deploy running)", got)
	}
	_ = web
	_ = id
}

func workerID(t *testing.T, apps *store.AppStore) string {
	t.Helper()
	list, err := apps.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		if a.Name == "worker" {
			return a.ID
		}
	}
	t.Fatal("worker app not found")
	return ""
}
