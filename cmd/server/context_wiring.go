package main

import (
	"context"
	"net"
	"strings"

	"github.com/izzamoe/auto-deploy/internal/github"
	"github.com/izzamoe/auto-deploy/internal/gitlab"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// listenExposed reports whether the server is reachable directly although a proxy is
// declared in front of it (003 FR-065): addr is not a loopback address and
// TRUSTED_PROXY_CIDRS is set. A wildcard host (":9000", "0.0.0.0", "[::]") is exposed.
func listenExposed(addr string, trusted []*net.IPNet) bool {
	if len(trusted) == 0 {
		return false
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false // not an address the server can listen on
	}
	if host == "" {
		return true
	}
	if strings.EqualFold(host, "localhost") {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false // a name other than localhost: unknown, no claim is made
	}
	return !ip.IsLoopback()
}

// releaseLister is the part of the GitHub client the context needs.
type releaseLister interface {
	ListReleases(ctx context.Context, owner, repo string) ([]github.Release, error)
}

// gitlabReleaseLister is the part of the GitLab client (PR #4) the context needs.
type gitlabReleaseLister interface {
	ListReleases(ctx context.Context, repo string) ([]gitlab.Release, error)
}

// contextReleases lists the releases of the app's repo that carry its artifact, for the
// app context, from the app's provider (a GitLab app is never looked up on GitHub). The
// clients do not report publish dates or digests, so only the tag and the presence of the
// artifact are given (no value is invented).
func contextReleases(lister releaseLister, gl gitlabReleaseLister) func(ctx context.Context, app store.App) ([]ops.ReleaseInfo, error) {
	return func(ctx context.Context, app store.App) ([]ops.ReleaseInfo, error) {
		if store.NormalizeProvider(app.Provider) == store.ProviderGitLab {
			if gl == nil {
				return nil, nil
			}
			releases, err := gl.ListReleases(ctx, app.GithubRepo)
			if err != nil {
				return nil, err
			}
			out := make([]ops.ReleaseInfo, 0, len(releases))
			for _, r := range releases {
				for _, name := range r.Assets {
					if name == app.ArtifactName {
						out = append(out, ops.ReleaseInfo{Tag: r.TagName, HasArtifact: true})
						break
					}
				}
			}
			return out, nil
		}
		owner, repo, ok := strings.Cut(app.GithubRepo, "/")
		if !ok {
			return nil, nil
		}
		releases, err := lister.ListReleases(ctx, owner, repo)
		if err != nil {
			return nil, err
		}
		matching := github.FilterReleasesWithAsset(releases, app.ArtifactName)
		out := make([]ops.ReleaseInfo, 0, len(matching))
		for _, r := range matching {
			out = append(out, ops.ReleaseInfo{Tag: r.TagName, HasArtifact: true})
		}
		return out, nil
	}
}

// pendingProposals lists the pending proposals the grant may see for the agent context: a
// token sees the ones it made, a session all of them. nil service (not wired): none.
func pendingProposals(p *ops.Proposals, g ops.Grant) []any {
	if p == nil {
		return nil
	}
	views, err := p.List(ops.Caller{Scoped: g.Kind == store.TokenKindScoped, TokenID: g.TokenID, Scopes: g.Scopes, AppIDs: g.AppIDs},
		ops.ProposalListFilter{Status: store.ProposalPending})
	if err != nil {
		return nil
	}
	out := make([]any, 0, len(views))
	for i := range views {
		out = append(out, views[i])
	}
	return out
}
