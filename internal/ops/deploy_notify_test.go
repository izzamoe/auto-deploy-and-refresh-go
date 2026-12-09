package ops

import (
	"strings"
	"testing"
)

// 003 P (FR-058, T100): the notification of a deploy outcome is structured: the job id, the
// failure code and a link to the job in the dashboard. The coordinator redacts the text with the
// redactor of the app before it is sent; this file pins the text itself.

func TestNotify_DeploySucceededNamesTheJobAndLinksIt(t *testing.T) {
	msg := DeployOutcomeMessage("https://deploy.example.test", DeployNotice{AppName: "alpha", Tag: "v1.2.3", JobID: "job-abc123", Succeeded: true})
	for _, want := range []string{"✅", "alpha", "v1.2.3", "succeeded", "job-abc123", "https://deploy.example.test/admin/history/?job=job-abc123"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "\n") {
		t.Errorf("message is not one line: %q", msg)
	}
}

func TestNotify_DeployFailureCarriesTheCodeAndTheJob(t *testing.T) {
	msg := DeployOutcomeMessage("https://deploy.example.test", DeployNotice{AppName: "alpha", Tag: "v1.2.3", JobID: "job-abc123",
		FailureCode: "artifact_arch_mismatch", Error: "asset is for aarch64, host is x86_64"})
	for _, want := range []string{"❌", "alpha", "v1.2.3", "failed", "artifact_arch_mismatch", "job-abc123", "asset is for aarch64", "/admin/history/?job=job-abc123"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
}

func TestNotify_DeployFailureWithoutACodeStillNamesTheJob(t *testing.T) {
	msg := DeployOutcomeMessage("", DeployNotice{AppName: "alpha", Tag: "v1", JobID: "job-1", Error: "boom"})
	if !strings.Contains(msg, "job-1") || strings.Contains(msg, "()") || strings.Contains(msg, "code ") {
		t.Errorf("message = %q", msg)
	}
}

func TestNotify_DeployUnhealthyRollbackIsUrgentAndKeepsItsWords(t *testing.T) {
	msg := DeployOutcomeMessage("", DeployNotice{AppName: "alpha", Tag: "v1", JobID: "job-1", FailureCode: "rollback_unhealthy", RolledBack: true, Error: "health timeout"})
	for _, want := range []string{"🚨", "rollback_unhealthy", "needs your attention", "job-1"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
	if strings.HasPrefix(msg, "❌") {
		t.Errorf("an unhealthy rollback must not look like an ordinary failure: %q", msg)
	}
}

func TestNotify_DeployLinkIsPathOnlyWithoutAGoodOrigin(t *testing.T) {
	for _, base := range []string{"", "javascript:alert(1)", "https://user:pw@evil.test", "https://evil.test/x?y=1", "ftp://host"} {
		msg := DeployOutcomeMessage(base, DeployNotice{AppName: "a", Tag: "v1", JobID: "j1", Succeeded: true})
		if !strings.Contains(msg, " /admin/history/?job=j1") || strings.Contains(msg, "evil") || strings.Contains(msg, "javascript") || strings.Contains(msg, "ftp") {
			t.Errorf("base %q gave %q", base, msg)
		}
	}
}

func TestNotify_DeployMessageCleansNamesAndCapsTheError(t *testing.T) {
	msg := DeployOutcomeMessage("", DeployNotice{AppName: "al\npha\r\n", Tag: "v1\n2", JobID: "j\n1", Error: strings.Repeat("x", 2000)})
	if strings.ContainsAny(msg, "\n\r") {
		t.Errorf("control characters survive: %q", msg)
	}
	if len([]rune(msg)) > 900 {
		t.Errorf("message is %d runes", len([]rune(msg)))
	}
}
