package deploy

import (
	"context"
	"errors"
	"time"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 FR-067 (LV-16, R-T1, Q20): a webhook-triggered deploy whose release exists but whose
// asset is not uploaded yet waits a bounded time for it (ARTIFACT_WAIT_SEC, default 120 s,
// 0 = off), checking again every artifactWaitInterval. Manual deploys and retries never
// wait (a human or an agent asked for a specific, existing asset).

var (
	artifactWaitMax      = 120 * time.Second
	artifactWaitInterval = 20 * time.Second
	// artifactWaitSleep waits d or until ctx ends (a cancel or the shutdown); a seam for a
	// virtual clock in tests.
	artifactWaitSleep = func(ctx context.Context, d time.Duration) error {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}
)

// SetArtifactWait sets the longest a webhook deploy waits for a missing asset (0 = never).
func SetArtifactWait(d time.Duration) {
	if d < 0 {
		d = 0
	}
	artifactWaitMax = d
}

type triggerKey struct{}

// WithTrigger records the job's trigger (webhook, manual_deploy, manual_retry, …) for the
// deploy run on ctx.
func WithTrigger(ctx context.Context, trigger string) context.Context {
	return context.WithValue(ctx, triggerKey{}, trigger)
}

func triggerOf(ctx context.Context) string {
	s, _ := ctx.Value(triggerKey{}).(string)
	return s
}

// assetMissingError is a release that exists without the requested asset
// (*github.Client's asset-not-found error).
type assetMissingError interface {
	AssetMissing() bool
}

func isAssetMissing(err error) bool {
	var am assetMissingError
	return errors.As(err, &am) && am.AssetMissing()
}

// waitsForAsset reports whether a failed fetch should be retried after a wait: only for a
// webhook job, only while the limit is not reached, and only when the release is known to
// exist without the asset. A plain 404 of the public download URL cannot tell a missing
// release from a missing asset, so the resolver's digest lookup (GitHub API) is asked.
// The lookup goes to the app's provider: GitLab publishes no digest and answers "" with
// no error, so a GitLab app waits only when its own client reported the asset missing.
func waitsForAsset(ctx context.Context, resolver ArtifactResolver, provider, repo, tag, artifact string, err error, waited time.Duration) bool {
	if triggerOf(ctx) != "webhook" || waited >= artifactWaitMax || FailureCodeOf(err) != FailArtifactNotFound {
		return false
	}
	if isAssetMissing(err) {
		return true
	}
	if d, ok := resolver.(ArtifactDigester); ok {
		_, lookupErr := d.ArtifactDigest(ctx, store.NormalizeProvider(provider), repo, tag, artifact)
		return isAssetMissing(lookupErr)
	}
	return false
}
