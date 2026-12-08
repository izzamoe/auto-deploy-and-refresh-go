package coordinator

import (
	"fmt"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/redact"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 P (FR-058, T100): the notification of a deploy outcome names the job and the failure code,
// links to the job in the dashboard, and goes through the redactor of the app.

func TestNotify_DeployFailureNamesTheJobTheCodeAndALink(t *testing.T) {
	n := &captureNotifier{}
	_, jobID, _ := runOneJobWith(t, func(app *store.App, jobID, tag string) (store.DownloadSummary, error) {
		return store.DownloadSummary{}, deploy.WithFailureCode(deploy.FailInstallFailed, fmt.Errorf("could not install the binary"))
	}, func(c *Coordinator) { c.SetNotifier(n) })
	got := n.all()
	if len(got) != 1 {
		t.Fatalf("notifications = %q, want exactly one", got)
	}
	for _, want := range []string{"❌", "v1.2.3", "install_failed", jobID, "/admin/history/?job=" + jobID} {
		if !strings.Contains(got[0], want) {
			t.Errorf("notification %q lacks %q", got[0], want)
		}
	}
}

func TestNotify_DeploySuccessNamesTheJobAndALink(t *testing.T) {
	n := &captureNotifier{}
	_, jobID, _ := runOneJobWith(t, func(app *store.App, jobID, tag string) (store.DownloadSummary, error) {
		return store.DownloadSummary{}, nil
	}, func(c *Coordinator) { c.SetNotifier(n) })
	got := n.all()
	if len(got) != 1 || !strings.HasPrefix(got[0], "✅") || !strings.Contains(got[0], jobID) || !strings.Contains(got[0], "/admin/history/?job="+jobID) {
		t.Errorf("notifications = %q", got)
	}
}

func TestNotify_DeployMessageUsesThePublicURLWhenOneIsSet(t *testing.T) {
	n := &captureNotifier{}
	_, jobID, _ := runOneJobWith(t, func(app *store.App, jobID, tag string) (store.DownloadSummary, error) {
		return store.DownloadSummary{}, nil
	}, func(c *Coordinator) { c.SetNotifier(n); c.SetPublicURL("https://deploy.example.test/") })
	got := n.all()
	if len(got) != 1 || !strings.Contains(got[0], "https://deploy.example.test/admin/history/?job="+jobID) {
		t.Errorf("notifications = %q", got)
	}
}

func TestNotify_DeployMessageIsRedactedWholeLinkIncluded(t *testing.T) {
	n := &captureNotifier{}
	const secret = "synthetic-deploy-secret-0123456789"
	runOneJobWith(t, func(app *store.App, jobID, tag string) (store.DownloadSummary, error) {
		return store.DownloadSummary{}, deploy.WithFailureCode(deploy.FailInternalError, fmt.Errorf("the app printed %s", secret))
	}, func(c *Coordinator) {
		c.SetNotifier(n)
		c.SetRedactor(func(string) *redact.Redactor { return redact.New(redact.Secret{Name: "TOKEN", Value: secret}) })
	})
	got := n.all()
	if len(got) != 1 || strings.Contains(got[0], secret) || !strings.Contains(got[0], "[redacted:TOKEN]") {
		t.Errorf("notifications = %q", got)
	}
}
