package coordinator

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/redact"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 E (FR-016, NC-34): the deploy notification (Telegram) of a failed job never carries
// a secret of the app or a credential pattern found in the error text.

type recordingNotifier struct {
	mu    sync.Mutex
	texts []string
}

func (n *recordingNotifier) Notify(text string) {
	n.mu.Lock()
	n.texts = append(n.texts, text)
	n.mu.Unlock()
}

func (n *recordingNotifier) all() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return strings.Join(n.texts, "\n")
}

func TestRedaction_NotifyRedactsSecrets(t *testing.T) {
	const secret = "synthetic-db-password-42"
	const ghToken = "ghp_SYNTHETICSYNTHETICSYNTHETIC00"
	runner := func(app *store.App, jobID, tag string) (store.DownloadSummary, error) {
		return store.DownloadSummary{}, errors.New("connect failed with " + secret + " using " + ghToken)
	}
	c, apps, q := newTestCoordinator(t, runner)
	n := &recordingNotifier{}
	c.SetNotifier(n)
	c.SetRedactor(func(appID string) *redact.Redactor {
		return redact.New(redact.Secret{Name: "DB_PASSWORD", Value: secret})
	})
	app, err := apps.Create("redact-app", "secret-hook-0123456789", "/bin/redact", "redact.service", "org/redact", "artifact")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(app.ID, "v1"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.Start(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for n.all() == "" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	c.Wait()
	got := n.all()
	if got == "" {
		t.Fatal("no notification")
	}
	if strings.Contains(got, secret) || strings.Contains(got, ghToken) || !strings.Contains(got, "[redacted:DB_PASSWORD]") {
		t.Errorf("notification leaks a secret: %q", got)
	}
}
