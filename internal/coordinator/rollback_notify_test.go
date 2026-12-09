package coordinator

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 H (FR-046): a rollback whose restored binary is dead too is the one outcome that needs the
// owner now, so its notification stands out from an ordinary failed deploy.

type captureNotifier struct {
	mu    sync.Mutex
	texts []string
}

func (n *captureNotifier) Notify(text string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.texts = append(n.texts, text)
}

func (n *captureNotifier) all() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.texts...)
}

func TestRollbackNotify_UnhealthyRollbackIsPrioritised(t *testing.T) {
	n := &captureNotifier{}
	runOneJobWith(t, func(app *store.App, jobID, tag string) (store.DownloadSummary, error) {
		return store.DownloadSummary{}, deploy.WithFailureCode(deploy.FailRollbackUnhealthy,
			fmt.Errorf("health timeout; the rolled-back binary is also unhealthy: %w", store.ErrRolledBack))
	}, func(c *Coordinator) { c.SetNotifier(n) })
	got := n.all()
	if len(got) != 1 {
		t.Fatalf("notifications = %q, want exactly one", got)
	}
	if !strings.HasPrefix(got[0], "🚨") || !strings.Contains(got[0], "rollback_unhealthy") || !strings.Contains(got[0], "needs your attention") {
		t.Errorf("notification %q must be marked urgent, name rollback_unhealthy and ask for the owner", got[0])
	}
}

func TestRollbackNotify_OrdinaryRollbackKeepsTheUsualMessage(t *testing.T) {
	n := &captureNotifier{}
	runOneJobWith(t, func(app *store.App, jobID, tag string) (store.DownloadSummary, error) {
		return store.DownloadSummary{}, deploy.WithFailureCode(deploy.FailHealthTimeout,
			fmt.Errorf("not active; rolled back: %w", store.ErrRolledBack))
	}, func(c *Coordinator) { c.SetNotifier(n) })
	got := n.all()
	if len(got) != 1 || !strings.HasPrefix(got[0], "❌") || strings.Contains(got[0], "🚨") {
		t.Fatalf("notifications = %q, want the usual single failure message", got)
	}
}
