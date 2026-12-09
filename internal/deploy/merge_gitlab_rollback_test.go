package deploy

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// The 003 release cache and rollback for a GitLab app (merge brief D): a cached release installs
// without any network; a cache miss downloads through the resolver as provider gitlab; without a
// resolver a GitLab app is refused instead of being fetched from github.com.

type providerRecordingResolver struct{ provider, repo string }

func (r *providerRecordingResolver) ArtifactDownload(_ context.Context, provider, repo, tag, artifact string) (string, map[string]string, error) {
	r.provider, r.repo = provider, repo
	return "https://gitlab.example.test/group/sub/app/-/releases/" + tag + "/downloads/" + artifact, map[string]string{"PRIVATE-TOKEN": "x"}, nil
}

func gitlabTestApp(t *testing.T) *store.App {
	t.Helper()
	app := testApp(t.TempDir())
	app.Provider = store.ProviderGitLab
	app.GithubRepo = "group/sub/app"
	if err := os.WriteFile(app.BinaryPath, elfBinary("current"), 0o755); err != nil {
		t.Fatal(err)
	}
	return app
}

func TestMergeGitLab_RollbackFromTheCacheNeedsNoProvider(t *testing.T) {
	app := gitlabTestApp(t)
	f := newCacheFixture(t, 3)
	want := elfBinary("the previous GitLab release")
	sha := f.add(app.ID, "v1", string(want))
	stubHealthySystemctl(t)
	var calls int
	r := &providerRecordingResolver{}
	if _, err := DeployArtifactContext(rollbackCtx(f, sha), app, "job-rb", "v1", progress.NewProgressTracker(), deadNetwork(&calls), nil, r); err != nil {
		t.Fatalf("rollback of a GitLab app from the cache: %v", err)
	}
	if calls != 0 || r.provider != "" {
		t.Errorf("a cached rollback used the network (%d) or the resolver (%q)", calls, r.provider)
	}
	assertFileBytes(t, app.BinaryPath, want)
}

func TestMergeGitLab_RollbackCacheMissGoesThroughTheGitLabResolver(t *testing.T) {
	app := gitlabTestApp(t)
	f := newCacheFixture(t, 3)
	want := elfBinary("the previous GitLab release")
	_, sha := f.binary(string(want))
	stubHealthySystemctl(t)
	r := &providerRecordingResolver{}
	if _, err := DeployArtifactContext(rollbackCtx(f, sha), app, "job-rb", "v1", progress.NewProgressTracker(), deployClientWithBody(want), nil, r); err != nil {
		t.Fatalf("rollback by download: %v", err)
	}
	if r.provider != store.ProviderGitLab || r.repo != "group/sub/app" {
		t.Errorf("the download was resolved for provider %q repo %q, want gitlab group/sub/app", r.provider, r.repo)
	}
	assertFileBytes(t, app.BinaryPath, want)
}

func TestMergeGitLab_NoResolverNeverFallsBackToGitHub(t *testing.T) {
	app := gitlabTestApp(t)
	f := newCacheFixture(t, 3)
	_, sha := f.binary(string(elfBinary("x")))
	stubHealthySystemctl(t)
	var urls []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		urls = append(urls, r.URL.String())
		return nil, context.Canceled
	})}
	_, err := DeployArtifactContext(rollbackCtx(f, sha), app, "job-rb", "v1", progress.NewProgressTracker(), client, nil, nil)
	if err == nil || !strings.Contains(err.Error(), `provider "gitlab"`) {
		t.Fatalf("a GitLab rollback without a resolver: %v, want a refusal naming the provider", err)
	}
	for _, u := range urls {
		if strings.Contains(u, "github.com") {
			t.Fatalf("a GitLab app was fetched from GitHub: %s", u)
		}
	}
	assertFileBytes(t, app.BinaryPath, elfBinary("current"))
}
