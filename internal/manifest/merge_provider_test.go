package manifest

import "testing"

// The release provider of PR #4 in the manifest (merge brief D): `provider: github|gitlab` is an
// optional app field; the repo path is checked for the app's effective provider (the manifest's,
// else the stored one, else github for a new app), so an existing GitLab app can be described with
// its nested project path; changing the provider is a sensitive change; a GitLab app cannot
// require a digest GitLab never publishes.

func gitlabCurrent() *Current {
	c := fixtureCurrent()
	c.Provider = "gitlab"
	c.GithubRepo = "group/sub/web-api"
	c.RequireDigest = false
	return c
}

func TestMergeProvider_Parse(t *testing.T) {
	m, errs := Parse([]byte("version: 1\napp:\n  name: s3gw\n  provider: gitlab\n  githubRepo: group/sub/s3gw\n"))
	if len(errs) > 0 || m == nil || m.App.Provider == nil || *m.App.Provider != "gitlab" {
		t.Fatalf("provider gitlab with a nested path: %+v %v", m, errs)
	}
	if _, errs = Parse([]byte("version: 1\napp:\n  name: s3gw\n  provider: bitbucket\n")); !hasError(errs, "app.provider", CodeValidationFailed) {
		t.Errorf("provider bitbucket: %v, want app.provider validation_failed", errs)
	}
	if _, errs = Parse([]byte("version: 1\napp:\n  name: s3gw\n  provider: github\n  githubRepo: group/sub/s3gw\n")); !hasError(errs, "app.githubRepo", CodeValidationFailed) {
		t.Errorf("provider github with a nested path: %v, want app.githubRepo validation_failed", errs)
	}
	// Without a provider the parser cannot know the app's: either form passes here and the plan
	// decides against the stored app.
	if _, errs = Parse([]byte("version: 1\napp:\n  name: s3gw\n  githubRepo: group/sub/s3gw\n")); len(errs) > 0 {
		t.Errorf("a nested path without provider: %v, want no parse error", errs)
	}
	if _, errs = Parse([]byte("version: 1\napp:\n  name: s3gw\n  githubRepo: \"bad repo\"\n")); !hasError(errs, "app.githubRepo", CodeValidationFailed) {
		t.Errorf("a path valid for no provider: %v, want app.githubRepo validation_failed", errs)
	}
}

func TestMergeProvider_PlanChecksTheRepoForTheStoredProvider(t *testing.T) {
	nested := mustParse(t, "version: 1\napp:\n  name: web-api\n  githubRepo: group/sub/web-api\n")
	if r := Plan(nested, gitlabCurrent()); len(r.Errors) > 0 || len(r.Changes) != 0 {
		t.Fatalf("the GitLab app described with its own path: errors %v changes %v, want none", r.Errors, r.Changes)
	}
	r := Plan(mustParse(t, "version: 1\napp:\n  name: web-api\n  githubRepo: group/sub/other\n"), fixtureCurrent())
	if !hasError(r.Errors, "app.githubRepo", CodeValidationFailed) {
		t.Errorf("a nested path for a GitHub app: %v, want app.githubRepo validation_failed", r.Errors)
	}
}

func TestMergeProvider_PlanProviderChange(t *testing.T) {
	r := Plan(mustParse(t, "version: 1\napp:\n  name: web-api\n  provider: gitlab\n  githubRepo: group/sub/web-api\n  requireDigest: false\n"), fixtureCurrent())
	if len(r.Errors) > 0 {
		t.Fatalf("switch to gitlab: errors %v", r.Errors)
	}
	c := changeByPath(r, "app.provider")
	if c == nil || c.From != "github" || c.To != "gitlab" || c.Class != ClassRequiresApproval {
		t.Fatalf("app.provider change = %+v, want github -> gitlab requires_approval", c)
	}
	if c := changeByPath(r, "app.githubRepo"); c == nil || c.Class != ClassRequiresApproval {
		t.Errorf("app.githubRepo change = %+v, want requires_approval", c)
	}
	// The stored app requires a digest: a switch that keeps it is refused (GitLab has none).
	r = Plan(mustParse(t, "version: 1\napp:\n  name: web-api\n  provider: gitlab\n  githubRepo: group/sub/web-api\n"), fixtureCurrent())
	if !hasError(r.Errors, "app.requireDigest", CodeValidationFailed) {
		t.Errorf("switch to gitlab keeping requireDigest: %v, want app.requireDigest validation_failed", r.Errors)
	}
	r = Plan(mustParse(t, "version: 1\napp:\n  name: web-api\n  requireDigest: true\n"), gitlabCurrent())
	if !hasError(r.Errors, "app.requireDigest", CodeValidationFailed) {
		t.Errorf("requireDigest on a GitLab app: %v, want app.requireDigest validation_failed", r.Errors)
	}
	// Naming the provider the app already has is no change.
	if r = Plan(mustParse(t, "version: 1\napp:\n  name: web-api\n  provider: github\n"), fixtureCurrent()); len(r.Changes) != 0 || len(r.Errors) != 0 {
		t.Errorf("provider: github on a GitHub app: changes %v errors %v", r.Changes, r.Errors)
	}
}

func TestMergeProvider_NewApp(t *testing.T) {
	y := "version: 1\napp:\n  name: s3gw\n  provider: gitlab\n  serviceName: s3gw.service\n  binaryPath: /opt/s3gw/s3gw\n  githubRepo: group/sub/s3gw\n  artifactName: s3gw\n"
	r := Plan(mustParse(t, y), nil)
	if len(r.Errors) > 0 {
		t.Fatalf("new GitLab app: %v", r.Errors)
	}
	if c := changeByPath(r, "app.provider"); c == nil || c.To != "gitlab" || c.Class != ClassRequiresApproval {
		t.Errorf("new app app.provider change = %+v", c)
	}
	noProvider := "version: 1\napp:\n  name: s3gw\n  serviceName: s3gw.service\n  binaryPath: /opt/s3gw/s3gw\n  githubRepo: group/sub/s3gw\n  artifactName: s3gw\n"
	if r = Plan(mustParse(t, noProvider), nil); !hasError(r.Errors, "app.githubRepo", CodeValidationFailed) {
		t.Errorf("a new app without provider is a GitHub app; a nested path: %v, want app.githubRepo validation_failed", r.Errors)
	}
}

func TestMergeProvider_FingerprintCoversProvider(t *testing.T) {
	a, b := fixtureCurrent(), fixtureCurrent()
	b.Provider = "gitlab"
	if Fingerprint(a) == Fingerprint(b) {
		t.Error("a provider change does not change the state fingerprint")
	}
	c := fixtureCurrent()
	c.Provider = "github"
	if Fingerprint(a) != Fingerprint(c) {
		t.Error("an empty provider and github must fingerprint the same (empty = github)")
	}
}
