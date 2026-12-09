package ops

import (
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/manifest"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// The release provider of PR #4 through the 003 manifest and registration services (merge brief
// D). The fixture's store gets main's input validator, so a repo path is judged for the provider
// the app ends with.

func (f *manifestFixture) withProviderValidator() {
	f.apps.SetInputValidator(func(provider, binaryPath, serviceName, githubRepo, artifactName string) error {
		if errs := deploy.ValidateAppInput(deploy.AppInput{Provider: provider, BinaryPath: binaryPath, ServiceName: serviceName, GithubRepo: githubRepo, ArtifactName: artifactName}); len(errs) > 0 {
			return &ValidationError{Fields: []FieldError{{Field: errs[0].Field, Message: errs[0].Message}}}
		}
		return nil
	})
}

func (f *manifestFixture) gitlabApp() *store.App {
	f.t.Helper()
	a, err := f.apps.CreateWithConfig(store.CreateAppInput{Name: "s3gw", Secret: "synthetic-secret-cccccccccccccccccccccccc",
		BinaryPath: "/opt/s3gw/s3gw", ServiceName: "s3gw.service", GithubRepo: "group/sub/s3gw", ArtifactName: "s3gw", Provider: store.ProviderGitLab})
	if err != nil {
		f.t.Fatal(err)
	}
	return a
}

func TestMergeProvider_ManifestOfAGitLabApp(t *testing.T) {
	f := newManifestFixture(t)
	f.withProviderValidator()
	gl := f.gitlabApp()
	y := "version: 1\napp:\n  name: s3gw\n  githubRepo: group/sub/s3gw\n  healthUrl: http://127.0.0.1:9000/healthz\n"
	v := f.plan(ownerSession, y)
	if v.Invalid() {
		t.Fatalf("plan of the GitLab app with its own project path: %+v", v.Errors)
	}
	if got := changePaths(v); len(got) != 1 || got[0] != "app.healthUrl:safe" {
		t.Fatalf("changes = %v, want only app.healthUrl", got)
	}
	if _, err := f.m.Apply(ownerSession, v.PlanID); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	a, _ := f.apps.Get(gl.ID)
	if a.Provider != store.ProviderGitLab || a.GithubRepo != "group/sub/s3gw" || a.HealthURL == "" {
		t.Errorf("GitLab app after apply: %+v", a)
	}
	// Renaming the GitLab app (a core field) goes through UpdateApp with its provider kept.
	v = f.plan(ownerSession, "version: 1\napp:\n  id: "+gl.ID+"\n  name: s3gw-2\n")
	if _, err := f.m.Apply(ownerSession, v.PlanID); err != nil {
		t.Fatalf("Apply rename: %v", err)
	}
	if a, _ := f.apps.Get(gl.ID); a.Name != "s3gw-2" || a.Provider != store.ProviderGitLab {
		t.Errorf("after the rename: %+v", a)
	}
}

func TestMergeProvider_ManifestProviderSwitch(t *testing.T) {
	f := newManifestFixture(t)
	f.withProviderValidator()
	if err := f.apps.UpdateSettings(f.app.ID, store.AppSettings{RequireDigest: true}); err != nil {
		t.Fatal(err)
	}
	// The switch is sensitive: a scoped token proposes it.
	y := "version: 1\napp:\n  name: web-api\n  provider: gitlab\n  githubRepo: acme/sub/web-api\n  requireDigest: false\n"
	v := f.plan(dangerAgent, y)
	if v.Invalid() {
		t.Fatalf("plan: %+v", v.Errors)
	}
	res, err := f.m.Apply(dangerAgent, v.PlanID)
	if err != nil || len(res.Proposals) != 1 {
		t.Fatalf("Apply = %+v, %v; want one proposal", res, err)
	}
	if a := f.reload(); a.Provider != store.ProviderGitHub {
		t.Fatalf("the provider changed before the approval: %+v", a)
	}
	// What the approved proposal runs:
	if err := f.m.ApplySensitive(f.app.ID, map[string]any{"app.provider": "gitlab", "app.githubRepo": "acme/sub/web-api"}); err != nil {
		t.Fatalf("ApplySensitive: %v", err)
	}
	a := f.reload()
	if a.Provider != store.ProviderGitLab || a.GithubRepo != "acme/sub/web-api" || a.RequireDigest {
		t.Errorf("after the switch: provider %q repo %q requireDigest %v, want gitlab acme/sub/web-api false", a.Provider, a.GithubRepo, a.RequireDigest)
	}
	// A provider whose rules the path breaks is refused by the store backstop.
	if err := f.m.ApplySensitive(f.app.ID, map[string]any{"app.provider": "github"}); err == nil {
		t.Error("switching back to github with a nested path was accepted")
	}
}

func TestMergeProvider_ManifestNewGitLabAppBecomesARegisterProposalWithProvider(t *testing.T) {
	f := newManifestFixture(t)
	y := "version: 1\napp:\n  name: s3gw\n  provider: gitlab\n  serviceName: s3gw.service\n  binaryPath: /opt/s3gw/s3gw\n  githubRepo: group/sub/s3gw\n  artifactName: s3gw\n  runAsUser: svc-s3gw\n"
	v := f.plan(dangerAgent, y)
	if v.Invalid() {
		t.Fatalf("plan: %+v", v.Errors)
	}
	res, err := f.m.Apply(dangerAgent, v.PlanID)
	if err != nil || len(res.Proposals) != 1 {
		t.Fatalf("Apply = %+v, %v", res, err)
	}
	if pv, err := f.props.Get(dangerAgent, res.Proposals[0]); err != nil || pv.Action != RegisterAppAction {
		t.Fatalf("proposal = %+v, %v", pv, err)
	}
	// The params that proposal was made with (Apply builds them with registerParams).
	m, errs := manifest.Parse([]byte(y))
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	raw, err := registerParams(m)
	if err != nil {
		t.Fatal(err)
	}
	p, err := ParseRegisterParams(raw)
	if err != nil {
		t.Fatalf("the register params do not parse: %v (%s)", err, raw)
	}
	if p.Provider != store.ProviderGitLab || p.GithubRepo != "group/sub/s3gw" {
		t.Errorf("register params = %+v, want provider gitlab and the project path", p)
	}
}

func TestMergeProvider_CISnippetFollowsTheProvider(t *testing.T) {
	gh := ciSnippet("https://deploy.example.test", store.ProviderGitHub)
	gl := ciSnippet("https://deploy.example.test", store.ProviderGitLab)
	if !strings.Contains(gh, "Idempotency-Key: $GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT") {
		t.Errorf("GitHub snippet lost its run key:\n%s", gh)
	}
	if !strings.Contains(gl, "Idempotency-Key: $CI_PIPELINE_ID-$CI_JOB_ID") || strings.Contains(gl, "GITHUB_") {
		t.Errorf("GitLab snippet must key on the GitLab pipeline, not GitHub variables (empty there):\n%s", gl)
	}
	if ciSnippet("", "") != ciSnippet("", store.ProviderGitHub) {
		t.Error("an empty provider is github")
	}
	for _, s := range []string{gh, gl} {
		if !strings.Contains(s, "https://deploy.example.test/webhook") || !strings.Contains(s, "/deploy/v1/jobs/$job/wait") {
			t.Errorf("snippet lost its URLs:\n%s", s)
		}
	}
}
