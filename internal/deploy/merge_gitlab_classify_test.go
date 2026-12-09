package deploy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/gitlab"
)

// The 003 failure codes for a GitLab app (merge brief D): a release or asset GitLab does not have
// is artifact_not_found (like GitHub), a release without its asset yet makes a webhook deploy
// wait (FR-067), and a GitLab credential refusal is NOT filed as github_auth (whose hint sends the
// owner to the GitHub token); it stays download_failed.
func TestMergeGitLab_FetchErrorsAreClassified(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/api/v4/projects/group%2Fapp/releases/v1.0.0":
			_, _ = w.Write([]byte(`{"tag_name":"v1.0.0","assets":{"links":[{"name":"other","url":"https://x.example.test/other"}]}}`))
		case "/api/v4/projects/group%2Fprivate/releases/v1.0.0":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	gl := gitlab.NewClient("", srv.URL)
	ctx := context.Background()

	_, _, noRelease := gl.ArtifactDownload(ctx, "group/app", "v9.9.9", "app")
	_, _, noAsset := gl.ArtifactDownload(ctx, "group/app", "v1.0.0", "app")
	_, _, refused := gl.ArtifactDownload(ctx, "group/private", "v1.0.0", "app")
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"release missing": {noRelease, FailArtifactNotFound},
		"asset missing":   {noAsset, FailArtifactNotFound},
		"401":             {refused, FailDownloadFailed},
	} {
		if c.err == nil {
			t.Fatalf("%s: no error from the fake GitLab", name)
		}
		if got := classifyFetch(c.err); got != c.want {
			t.Errorf("%s (%v): classified %s, want %s", name, c.err, got, c.want)
		}
	}
	if !isAssetMissing(noAsset) || isAssetMissing(noRelease) {
		t.Errorf("asset-missing: asset %v release %v, want true false", isAssetMissing(noAsset), isAssetMissing(noRelease))
	}
	if noAsset.Error() != "gitlab: release v1.0.0 has no asset named app" {
		t.Errorf("the asset-missing text changed: %q", noAsset.Error())
	}

	// FR-067: a webhook deploy of a GitLab release whose asset is not uploaded yet waits.
	prev := artifactWaitMax
	artifactWaitMax = time.Minute
	defer func() { artifactWaitMax = prev }()
	hook := WithTrigger(ctx, "webhook")
	if !waitsForAsset(hook, nil, "gitlab", "group/app", "v1.0.0", "app", WithFailureCode(classifyFetch(noAsset), noAsset), 0) {
		t.Error("a GitLab release without its asset yet does not make the webhook deploy wait")
	}
	if waitsForAsset(hook, nil, "gitlab", "group/app", "v9.9.9", "app", WithFailureCode(classifyFetch(noRelease), noRelease), 0) {
		t.Error("a GitLab release that does not exist makes the webhook deploy wait")
	}
}
