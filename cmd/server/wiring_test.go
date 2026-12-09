package main

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/store"
	_ "modernc.org/sqlite"
)

// 003 NC-25 (FR-029, LV-15): a job already pending when the server starts must be deployed
// with the GitHub token saved in the admin UI, not with the GITHUB_TOKEN fallback: the
// stored token is loaded BEFORE the coordinator starts dequeuing.

// recordingGitHub is the GitHub client of the test. Its SetToken first waits (briefly) for
// the first deploy, so a start-up that applies the stored token after the coordinator
// started is caught every time, not only when the scheduler happens to win the race.
type recordingGitHub struct {
	mu        sync.Mutex
	token     string
	firstUsed chan struct{}
	once      sync.Once
}

func (g *recordingGitHub) SetToken(token string) {
	select {
	case <-g.firstUsed:
	case <-time.After(500 * time.Millisecond):
	}
	g.mu.Lock()
	g.token = token
	g.mu.Unlock()
}

func (g *recordingGitHub) current() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.token
}

func TestWiring_GitHubTokenLoadedBeforeCoordinatorStart(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "wiring.db"))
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
	ghStore, err := store.NewGitHubConfigStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := ghStore.Save(store.GitHubConfig{Token: "synthetic-db-token"}); err != nil {
		t.Fatal(err)
	}
	a, err := apps.Create("w", "secret-wiring-0123456789", "/opt/w/w", "w.service", "o/w", "w")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(a.ID, "v1.0.0"); err != nil { // pending from before the restart
		t.Fatal(err)
	}

	gh := &recordingGitHub{token: "synthetic-env-token", firstUsed: make(chan struct{})}
	used := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	coord, _ := startDeployPipeline(ctx, deployWiring{
		Apps: apps, Queue: q, Tracker: progress.NewProgressTracker(),
		Runner: func(*store.App, string, string) (store.DownloadSummary, error) {
			tok := gh.current()
			gh.once.Do(func() { close(gh.firstUsed); used <- tok })
			return store.DownloadSummary{}, nil
		},
		GitHub: gh, GitHubConfig: ghStore, EnvGitHubToken: "synthetic-env-token",
	})
	defer func() { cancel(); coord.Wait() }()

	select {
	case tok := <-used:
		if tok != "synthetic-db-token" {
			t.Fatalf("the first job ran with %q, want the token stored in the database (NC-25)", tok)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the pending job was never deployed")
	}
}
