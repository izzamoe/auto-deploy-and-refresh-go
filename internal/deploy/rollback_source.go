package deploy

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// RollbackSource tells a deploy that it is a rollback to a release that ran before (003 H,
// FR-044, FR-045): the binary is taken from the release cache when its file still hashes to the
// digest recorded when the release was deployed, so no network is needed (SC-009). Otherwise it is
// downloaded again and must then hash to that recorded digest.
type RollbackSource struct {
	Cache interface {
		Open(appID, tag string) (path, sha256 string, ok bool, err error)
	}
	// ExpectedSHA256 is the digest recorded by the job that deployed the release; "" when it
	// recorded none (the release digest published by GitHub is then the only check).
	ExpectedSHA256 string
}

type rollbackSourceKey struct{}

// WithRollbackSource marks the deploy run on ctx as a rollback that may use the cache.
func WithRollbackSource(ctx context.Context, s RollbackSource) context.Context {
	return context.WithValue(ctx, rollbackSourceKey{}, s)
}

func rollbackSourceOf(ctx context.Context) (RollbackSource, bool) {
	s, ok := ctx.Value(rollbackSourceKey{}).(RollbackSource)
	return s, ok
}

// cachedRelease returns the cached file of the release for a rollback run, "" when the run is not
// a rollback or the cache cannot serve it (a miss, a corrupted file, another digest than recorded).
func cachedRelease(ctx context.Context, appID, tag string) (path, sha string) {
	rs, ok := rollbackSourceOf(ctx)
	if !ok || rs.Cache == nil {
		return "", ""
	}
	p, got, hit, err := rs.Cache.Open(appID, tag)
	if err != nil || !hit {
		return "", ""
	}
	if rs.ExpectedSHA256 != "" && !strings.EqualFold(got, rs.ExpectedSHA256) {
		return "", ""
	}
	return p, got
}

// copyCachedRelease copies the cached file to tmpPath, where the download would have put it.
func copyCachedRelease(cachePath, tmpPath string) (store.DownloadSummary, error) {
	if err := copyFileSync(tmpPath, cachePath); err != nil {
		_ = os.Remove(tmpPath)
		return store.DownloadSummary{}, fmt.Errorf("copy cached release: %w", err)
	}
	fi, err := os.Stat(tmpPath)
	if err != nil {
		_ = os.Remove(tmpPath)
		return store.DownloadSummary{}, fmt.Errorf("copy cached release: %w", err)
	}
	return store.DownloadSummary{Bytes: fi.Size()}, nil
}

// verifyRolledBack is verifyArtifact for a rollback: the digest recorded when the release was
// deployed is the one it has to match. A release without a recorded digest falls back to the
// digest GitHub publishes.
func verifyRolledBack(ctx context.Context, app *store.App, resolver ArtifactResolver, tag, path, expected string) (string, bool, error) {
	if expected == "" {
		return verifyArtifact(ctx, app, resolver, tag, path)
	}
	if err := VerifyELF(path); err != nil {
		return "", false, err
	}
	sum, err := FileSHA256(path)
	if err != nil {
		return "", false, WithFailureCode(FailInstallFailed, fmt.Errorf("hash artifact: %w", err))
	}
	if !strings.EqualFold(sum, expected) {
		return sum, false, &ArtifactError{CodeArtifactDigestMismatch, "the file does not match the digest recorded when this release was deployed"}
	}
	return sum, true, nil
}
