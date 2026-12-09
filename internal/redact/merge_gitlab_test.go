package redact

import (
	"strings"
	"testing"
)

// The GitLab token of PR #4 is a secret like the GitHub one (merge brief D): its well-known
// formats and the PRIVATE-TOKEN header the GitLab client sends are redacted from every text
// the redactor sees (logs, job logs, errorMsg, notifications).
func TestRedact_GitLabTokens(t *testing.T) {
	cases := []struct{ in, gone string }{
		{"token glpat-" + strings.Repeat("A", 20), "glpat-" + strings.Repeat("A", 20)},
		{"glpat-xY_z-" + strings.Repeat("9", 20) + " trailing", "xY_z-" + strings.Repeat("9", 20)},
		{"deploy token gldt-" + strings.Repeat("b", 20), "gldt-" + strings.Repeat("b", 20)},
		{"oauth gloas-" + strings.Repeat("c", 30), "gloas-" + strings.Repeat("c", 30)},
		{"job token glcbt-" + strings.Repeat("d", 24), "glcbt-" + strings.Repeat("d", 24)},
		{"PRIVATE-TOKEN: plain-gitlab-secret-value", "plain-gitlab-secret-value"},
		{`header Private-Token="quoted-gitlab-secret"`, "quoted-gitlab-secret"},
		{"private-token=lowercase-gitlab-secret&x=1", "lowercase-gitlab-secret"},
	}
	r := New()
	for _, c := range cases {
		out := r.Redact(c.in)
		if strings.Contains(out, c.gone) || !strings.Contains(out, "[redacted") {
			t.Errorf("Redact(%q) = %q, want %q gone", c.in, out, c.gone)
		}
		if got := Text(c.in); strings.Contains(got, c.gone) {
			t.Errorf("Text(%q) = %q, want %q gone", c.in, got, c.gone)
		}
	}
	for _, keep := range []string{
		"project group/sub/s3gw released v1.2.0",
		"https://gitlab.com/api/v4/projects/group%2Fsub%2Fs3gw/releases/v1.2.0",
		"glpat-short", // too short to be a token: no false hit
	} {
		if out := r.Redact(keep); out != keep {
			t.Errorf("Redact(%q) = %q, want unchanged", keep, out)
		}
	}
}
