package main

import (
	"context"
	"errors"
	"net/http"

	"github.com/izzamoe/auto-deploy/internal/download"
	"github.com/izzamoe/auto-deploy/internal/github"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// ghReleaseAssets adapts the GitHub client to ops.ReleaseAssets: it names the failures of the
// release lookup with the sentinel errors the preflight understands (003 I, NC-29).
type ghReleaseAssets struct{ gh *github.Client }

func (r ghReleaseAssets) AssetInfo(ctx context.Context, repo, tag, artifact string) (*ops.AssetInfo, error) {
	info, err := r.gh.ReleaseAsset(ctx, repo, tag, artifact)
	if err != nil {
		var missing interface{ AssetMissing() bool }
		var status *github.StatusError
		switch {
		case errors.As(err, &missing) && missing.AssetMissing():
			return nil, ops.ErrAssetNotFound
		case errors.As(err, &status) && status.StatusCode == http.StatusNotFound:
			return nil, ops.ErrReleaseNotFound
		case errors.As(err, &status) && (status.StatusCode == http.StatusUnauthorized || status.StatusCode == http.StatusForbidden):
			return nil, ops.ErrGitHubAuth
		}
		return nil, err
	}
	return &ops.AssetInfo{Size: info.Size, Digest: info.Digest, DownloadURL: info.DownloadURL, Headers: info.Headers}, nil
}

// newPreflight builds the preflight of POST /apps/{id}/deploy?dryRun=true.
func newPreflight(apps *store.AppStore, q *store.DeployQueue, env *store.AppEnvStore, args *store.AppArgsStore, gh *github.Client, dl *http.Client) *ops.Preflight {
	return ops.NewPreflight(ops.PreflightConfig{
		Apps: apps, Queue: q, Env: env, Args: args,
		Releases: ghReleaseAssets{gh: gh},
		Prefix: func(ctx context.Context, url string, headers map[string]string, n int) (*ops.PrefixResult, error) {
			p, err := download.ReadPrefix(ctx, dl, url, headers, n)
			if err != nil {
				return nil, err
			}
			return &ops.PrefixResult{Bytes: p.Bytes, Size: p.Size}, nil
		},
	})
}
