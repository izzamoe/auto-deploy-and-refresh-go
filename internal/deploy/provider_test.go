package deploy

import (
	"context"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/store"
)

func TestValidateProvider(t *testing.T) {
	for _, p := range []string{"", "github", "gitlab"} {
		if err := ValidateProvider(p); err != nil {
			t.Errorf("ValidateProvider(%q) = %v, want nil", p, err)
		}
	}
	for _, p := range []string{"GitHub", "bitbucket", "gitlab ", "gitea"} {
		if err := ValidateProvider(p); err == nil {
			t.Errorf("ValidateProvider(%q) = nil, want an error", p)
		}
	}
}

func TestValidateRepoByProvider(t *testing.T) {
	ok := []struct{ provider, repo string }{
		{"", "owner/repo"},
		{"github", "owner/repo"},
		{"gitlab", "group/project"},
		{"gitlab", "group/sub/proj"},
		{"gitlab", "a.b/c-d/e_f/g"},
	}
	for _, c := range ok {
		if err := ValidateRepo(c.provider, c.repo); err != nil {
			t.Errorf("ValidateRepo(%q, %q) = %v, want nil", c.provider, c.repo, err)
		}
	}
	bad := []struct{ provider, repo string }{
		{"github", "group/sub/proj"}, // GitHub has no nesting
		{"gitlab", "project"},
		{"gitlab", "group/../proj"},
		{"gitlab", "group//proj"},
		{"gitlab", "/group/proj"},
		{"gitlab", "group/proj/"},
		{"gitlab", "group/pro j"},
		{"gitlab", "group/proj?x"},
		{"gitlab", strings.Repeat("a/", 21) + "p"},
	}
	for _, c := range bad {
		if err := ValidateRepo(c.provider, c.repo); err == nil {
			t.Errorf("ValidateRepo(%q, %q) = nil, want an error", c.provider, c.repo)
		}
	}
}

func TestValidateAppInputProvider(t *testing.T) {
	errs := ValidateAppInput(AppInput{Provider: "bitbucket", GithubRepo: "o/r"})
	if len(errs) != 1 || errs[0].Field != "provider" {
		t.Errorf("unknown provider: %+v, want one provider error", errs)
	}
	if errs := ValidateAppInput(AppInput{Provider: "gitlab", GithubRepo: "g/s/p"}); len(errs) != 0 {
		t.Errorf("gitlab nested path: %+v", errs)
	}
	errs = ValidateAppInput(AppInput{Provider: "github", GithubRepo: "g/s/p"})
	if len(errs) != 1 || errs[0].Field != "githubRepo" {
		t.Errorf("github nested path: %+v, want a githubRepo error", errs)
	}
}

type recordingResolver struct{ provider string }

func (r *recordingResolver) ArtifactDownload(_ context.Context, provider, repo, tag, artifact string) (string, map[string]string, error) {
	r.provider = provider
	return "https://example.test/" + repo + "/" + tag + "/" + artifact, nil, nil
}

func TestResolveArtifactDownloadRouting(t *testing.T) {
	ctx := context.Background()
	// nil resolver: GitHub keeps the public URL ...
	for _, p := range []string{"", store.ProviderGitHub} {
		url, headers, err := resolveArtifactDownload(ctx, nil, p, "o/r", "v1", "a")
		if err != nil || url != "https://github.com/o/r/releases/download/v1/a" || headers != nil {
			t.Errorf("nil resolver, provider %q: %q %v %v", p, url, headers, err)
		}
	}
	// ... but GitLab must never fall back to github.com.
	url, _, err := resolveArtifactDownload(ctx, nil, store.ProviderGitLab, "g/p", "v1", "a")
	if err == nil || url != "" || strings.Contains(url, "github.com") {
		t.Errorf("nil resolver, gitlab: url %q err %v, want an error", url, err)
	}
	// A resolver gets the normalized provider.
	r := &recordingResolver{}
	if _, _, err := resolveArtifactDownload(ctx, r, "", "o/r", "v1", "a"); err != nil || r.provider != "github" {
		t.Errorf("resolver saw provider %q (err %v), want github", r.provider, err)
	}
	if _, _, err := resolveArtifactDownload(ctx, r, "gitlab", "g/p", "v1", "a"); err != nil || r.provider != "gitlab" {
		t.Errorf("resolver saw provider %q (err %v), want gitlab", r.provider, err)
	}
}
