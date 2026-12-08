// Package vcs routes release-artifact lookups to the provider an app is deployed
// from (specs/003): "github" (default, also for "") or "gitlab".
package vcs

import (
	"context"
	"fmt"

	"github.com/izzamoe/auto-deploy/internal/github"
	"github.com/izzamoe/auto-deploy/internal/gitlab"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// Resolver implements deploy.ArtifactResolver and deploy.ArtifactDigester by
// delegating to the client of the app's provider.
type Resolver struct {
	GitHub *github.Client
	GitLab *gitlab.Client
}

// ArtifactDownload returns the download URL and request headers of the release
// asset artifact for tag in repo, resolved through provider's API.
func (r *Resolver) ArtifactDownload(ctx context.Context, provider, repo, tag, artifact string) (string, map[string]string, error) {
	switch p := store.NormalizeProvider(provider); p {
	case store.ProviderGitHub:
		if r.GitHub == nil {
			return "", nil, fmt.Errorf("vcs: no GitHub client configured")
		}
		return r.GitHub.ArtifactDownload(ctx, repo, tag, artifact)
	case store.ProviderGitLab:
		if r.GitLab == nil {
			return "", nil, fmt.Errorf("vcs: no GitLab client configured")
		}
		return r.GitLab.ArtifactDownload(ctx, repo, tag, artifact)
	default:
		return "", nil, fmt.Errorf("vcs: unknown provider %q", p)
	}
}

// ArtifactDigest returns the "sha256:<hex>" digest the provider publishes for the
// asset. GitLab publishes none, so a GitLab app always gets "" and no error — the
// deploy then follows the Q-14 "no digest" path (refused only if the app requires a
// digest).
func (r *Resolver) ArtifactDigest(ctx context.Context, provider, repo, tag, artifact string) (string, error) {
	switch p := store.NormalizeProvider(provider); p {
	case store.ProviderGitHub:
		if r.GitHub == nil {
			return "", fmt.Errorf("vcs: no GitHub client configured")
		}
		return r.GitHub.ArtifactDigest(ctx, repo, tag, artifact)
	case store.ProviderGitLab:
		return "", nil
	default:
		return "", fmt.Errorf("vcs: unknown provider %q", p)
	}
}
