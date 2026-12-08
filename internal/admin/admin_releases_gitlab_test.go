package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/github"
	"github.com/izzamoe/auto-deploy/internal/gitlab"
	"github.com/izzamoe/auto-deploy/internal/store"

	"github.com/cloudwego/hertz/pkg/common/ut"
)

type fakeGitLabLister struct {
	mu       sync.Mutex
	releases []gitlab.Release
	err      error
	repos    []string
	expired  []string
}

func (f *fakeGitLabLister) ListReleases(_ context.Context, repo string) ([]gitlab.Release, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.repos = append(f.repos, repo)
	return f.releases, f.err
}

func (f *fakeGitLabLister) ExpireReleases(repo string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expired = append(f.expired, repo)
}

func createGitLabApp(t *testing.T, apps *store.AppStore, repo string) *store.App {
	t.Helper()
	a, err := apps.CreateWithConfig(store.CreateAppInput{Name: "gl", Secret: "gl-secret", BinaryPath: "/opt/gl/gl", ServiceName: "gl.service",
		GithubRepo: repo, ArtifactName: "gl-linux-arm64", Provider: store.ProviderGitLab})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// specs/003: a GitLab app's releases come from the GitLab lister (full nested
// project path), never from GitHub, filtered to releases carrying the artifact.
func TestListAppReleases_GitLabAppUsesGitLabLister(t *testing.T) {
	t.Parallel()
	apps := newTestAppStore(t)
	a := createGitLabApp(t, apps, "group/sub/proj")
	gh := &fakeReleaseLister{err: &github.StatusError{StatusCode: 500}}
	gl := &fakeGitLabLister{releases: []gitlab.Release{
		{TagName: "v2", Assets: []string{"gl-linux-arm64", "notes"}},
		{TagName: "v1", Assets: []string{"other"}},
	}}
	engine := newTestReleasesEngine(t, NewReleasesHandler(apps, gh, gl))
	w := ut.PerformRequest(engine, http.MethodGet, "/admin/api/v1/apps/"+a.ID+"/releases", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
	if got := decodeReleasesResponse(t, w.Body.Bytes()); len(got) != 1 || got[0] != "v2" {
		t.Errorf("releases = %v, want [v2]", got)
	}
	if len(gl.repos) != 1 || gl.repos[0] != "group/sub/proj" {
		t.Errorf("GitLab lister asked for %v", gl.repos)
	}
}

func TestListAppReleases_GitLabErrorsNameGitLab(t *testing.T) {
	t.Parallel()
	for code, want := range map[int]string{
		401: "GitLab returned 401",
		403: "read_api",
		404: "GitLab returned 404",
		502: "GitLab returned status 502",
	} {
		apps := newTestAppStore(t)
		a := createGitLabApp(t, apps, "g/p")
		gl := &fakeGitLabLister{err: &gitlab.StatusError{StatusCode: code, Op: "list releases for g/p"}}
		engine := newTestReleasesEngine(t, NewReleasesHandler(apps, &fakeReleaseLister{}, gl))
		w := ut.PerformRequest(engine, http.MethodGet, "/admin/api/v1/apps/"+a.ID+"/releases", nil)
		if w.Code != http.StatusBadGateway {
			t.Errorf("%d: status %d", code, w.Code)
		}
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		msg, _ := body["error"].(string)
		if msg == "" {
			msg = w.Body.String()
		}
		if !strings.Contains(msg, want) || strings.Contains(msg, "GitHub") {
			t.Errorf("%d: message %q, want it to contain %q and not name GitHub", code, msg, want)
		}
	}
	// No GitLab lister wired: a clear 502, not a GitHub call.
	apps := newTestAppStore(t)
	a := createGitLabApp(t, apps, "g/p")
	gh := &fakeReleaseLister{}
	engine := newTestReleasesEngine(t, NewReleasesHandler(apps, gh, nil))
	w := ut.PerformRequest(engine, http.MethodGet, "/admin/api/v1/apps/"+a.ID+"/releases", nil)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "GitLab is not configured") {
		t.Errorf("no GitLab lister: %d %s", w.Code, w.Body.String())
	}
}

func TestGitLabReleasesErrorMessageNeverEchoesError(t *testing.T) {
	t.Parallel()
	msg := gitlabReleasesErrorMessage(errFake("token glpat-secret in url"))
	if strings.Contains(msg, "glpat") || msg != "Failed to fetch releases from GitLab" {
		t.Errorf("message = %q", msg)
	}
}

type errFake string

func (e errFake) Error() string { return string(e) }
