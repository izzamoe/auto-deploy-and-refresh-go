package vcs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/github"
	"github.com/izzamoe/auto-deploy/internal/gitlab"
)

var (
	_ deploy.ArtifactResolver = (*Resolver)(nil)
	_ deploy.ArtifactDigester = (*Resolver)(nil)
)

func TestResolverRoutesByProvider(t *testing.T) {
	var gitlabHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gitlabHits++
		_, _ = w.Write([]byte(`{"tag_name":"v1","assets":{"links":[{"name":"app","url":"https://gitlab.test/app","direct_asset_url":"https://gitlab.test/g/p/-/releases/v1/downloads/app"}]}}`))
	}))
	defer srv.Close()
	r := &Resolver{GitHub: github.NewClient(""), GitLab: gitlab.NewClient("", srv.URL)}
	ctx := context.Background()

	// "" and "github" -> GitHub (no token: the public URL, no network).
	for _, p := range []string{"", "github"} {
		url, _, err := r.ArtifactDownload(ctx, p, "o/r", "v1", "app")
		if err != nil || url != "https://github.com/o/r/releases/download/v1/app" {
			t.Errorf("provider %q: %q, %v", p, url, err)
		}
	}
	if gitlabHits != 0 {
		t.Fatalf("a GitHub app reached GitLab")
	}
	url, _, err := r.ArtifactDownload(ctx, "gitlab", "g/p", "v1", "app")
	if err != nil || url != "https://gitlab.test/g/p/-/releases/v1/downloads/app" || gitlabHits != 1 {
		t.Errorf("gitlab: %q, %v (hits %d)", url, err, gitlabHits)
	}
	if _, _, err := r.ArtifactDownload(ctx, "bitbucket", "o/r", "v1", "app"); err == nil {
		t.Error("unknown provider must fail")
	}
}

func TestResolverGitLabHasNoDigest(t *testing.T) {
	r := &Resolver{}
	d, err := r.ArtifactDigest(context.Background(), "gitlab", "g/p", "v1", "app")
	if d != "" || err != nil {
		t.Errorf("gitlab digest = %q, %v; want \"\", nil", d, err)
	}
	if _, err := r.ArtifactDigest(context.Background(), "nope", "g/p", "v1", "app"); err == nil || !strings.Contains(err.Error(), "unknown provider") {
		t.Errorf("unknown provider: %v", err)
	}
	if _, _, err := r.ArtifactDownload(context.Background(), "gitlab", "g/p", "v1", "app"); err == nil {
		t.Error("missing GitLab client must fail, not fall back to GitHub")
	}
}
