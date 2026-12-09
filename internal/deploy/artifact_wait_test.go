package deploy

import (
	"context"
	"errors"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/cancel"
	"github.com/izzamoe/auto-deploy/internal/progress"
)

// 003 FR-067 (LV-16, R-T1, Q20): CI often calls the webhook a moment before the release
// asset finishes uploading. A webhook-triggered deploy whose release exists but has no
// asset yet waits a bounded time (ARTIFACT_WAIT_SEC, default 120 s, 0 = off), asking again
// every 20 s, before failing with artifact_not_found. Manual deploys and retries never
// wait, a missing release (not just the asset) never waits, a cancel is honoured while
// waiting, and the progress stays "downloading".

// assetMissingErr is a release that exists without the asset (the shape *github.Client
// reports with its asset-not-found error).
type assetMissingErr struct{}

func (assetMissingErr) Error() string {
	return `github: asset "artifact" not found in release v2 of owner/repo`
}
func (assetMissingErr) HTTPStatus() int    { return http.StatusNotFound }
func (assetMissingErr) AssetMissing() bool { return true }

// releaseMissingErr is a release that does not exist at all.
type releaseMissingErr struct{}

func (releaseMissingErr) Error() string {
	return "github: release request for owner/repo@v2 returned status 404"
}
func (releaseMissingErr) HTTPStatus() int { return http.StatusNotFound }

// lateAssetResolver reports the asset missing for the first missing calls.
type lateAssetResolver struct {
	mu      sync.Mutex
	missing int
	calls   int
	err     error
}

func (r *lateAssetResolver) ArtifactDownload(context.Context, string, string, string, string) (string, map[string]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.calls <= r.missing {
		return "", nil, r.err
	}
	return "https://example.invalid/artifact", nil, nil
}

// virtualWait replaces the wait between checks with a virtual clock.
func virtualWait(t *testing.T, onSleep func()) *time.Duration {
	t.Helper()
	var slept time.Duration
	orig := artifactWaitSleep
	artifactWaitSleep = func(ctx context.Context, d time.Duration) error {
		slept += d
		if onSleep != nil {
			onSleep()
		}
		return ctx.Err()
	}
	t.Cleanup(func() { artifactWaitSleep = orig })
	return &slept
}

func waitApp(t *testing.T) (*healthScript, func(trigger string, r ArtifactResolver, control *cancel.CancelService, jobID string, tracker *progress.ProgressTracker) error) {
	t.Helper()
	h := &healthScript{activeSeq: []string{"active"}, restartsSeq: []string{"0"}}
	stubHealth(t, h)
	orig := artifactWaitMax
	SetArtifactWait(120 * time.Second)
	t.Cleanup(func() { artifactWaitMax = orig })
	return h, func(trigger string, r ArtifactResolver, control *cancel.CancelService, jobID string, tracker *progress.ProgressTracker) error {
		app := testApp(t.TempDir())
		if err := os.WriteFile(app.BinaryPath, elfBinary("old-binary"), 0o755); err != nil {
			t.Fatal(err)
		}
		if tracker == nil {
			tracker = progress.NewProgressTracker()
		}
		_, err := DeployArtifactContext(WithTrigger(context.Background(), trigger), app, jobID, "v2", tracker, deployClientWithBody(elfBinary("new-binary")), control, r)
		return err
	}
}

func TestArtifactWait_WebhookWaitsForLateAsset(t *testing.T) {
	_, run := waitApp(t)
	slept := virtualWait(t, nil)
	r := &lateAssetResolver{missing: 3, err: assetMissingErr{}}
	if err := run("webhook", r, nil, "job-wait", nil); err != nil {
		t.Fatalf("a webhook deploy whose asset appears within the wait must succeed: %v", err)
	}
	if *slept != 60*time.Second || r.calls != 4 {
		t.Errorf("waited %v over %d checks, want 3 waits of 20 s and 4 checks", *slept, r.calls)
	}
}

func TestArtifactWait_GivesUpAfterTheLimit(t *testing.T) {
	_, run := waitApp(t)
	slept := virtualWait(t, nil)
	r := &lateAssetResolver{missing: 1000, err: assetMissingErr{}}
	err := run("webhook", r, nil, "job-wait", nil)
	if FailureCodeOf(err) != FailArtifactNotFound || *slept != 120*time.Second {
		t.Fatalf("after the limit: %v (%q), waited %v; want artifact_not_found after 120 s", err, FailureCodeOf(err), *slept)
	}
}

func TestArtifactWait_ManualRetryAndMissingReleaseDoNotWait(t *testing.T) {
	_, run := waitApp(t)
	slept := virtualWait(t, nil)
	for _, trigger := range []string{"manual_deploy", "manual_retry"} {
		r := &lateAssetResolver{missing: 1, err: assetMissingErr{}}
		if err := run(trigger, r, nil, "job-"+trigger, nil); FailureCodeOf(err) != FailArtifactNotFound {
			t.Errorf("%s: %v, want artifact_not_found at once", trigger, err)
		}
	}
	r := &lateAssetResolver{missing: 1, err: releaseMissingErr{}}
	if err := run("webhook", r, nil, "job-norelease", nil); FailureCodeOf(err) != FailArtifactNotFound {
		t.Errorf("missing release: %v, want artifact_not_found at once", err)
	}
	if *slept != 0 {
		t.Errorf("waited %v, want no wait for manual, retry or a missing release", *slept)
	}
}

func TestArtifactWait_ZeroDisables(t *testing.T) {
	_, run := waitApp(t)
	SetArtifactWait(0)
	slept := virtualWait(t, nil)
	r := &lateAssetResolver{missing: 1, err: assetMissingErr{}}
	if err := run("webhook", r, nil, "job-off", nil); FailureCodeOf(err) != FailArtifactNotFound || *slept != 0 {
		t.Errorf("ARTIFACT_WAIT_SEC=0: %v after %v, want artifact_not_found without waiting", err, *slept)
	}
}

func TestArtifactWait_CancelWhileWaitingAndPhase(t *testing.T) {
	_, run := waitApp(t)
	q := newTestQueue(t, 10)
	control := cancel.NewCancelService(q)
	id := dequeueJob(t, q, "test-app-id", "v2")
	tracker := progress.NewProgressTracker()
	var phases []string
	virtualWait(t, func() {
		if s, ok := tracker.Snapshot("test-app-id"); ok {
			phases = append(phases, s.Phase)
		}
		if _, err := control.RequestJobCancel(id); err != nil {
			t.Error(err)
		}
	})
	r := &lateAssetResolver{missing: 1000, err: assetMissingErr{}}
	err := run("webhook", r, control, id, tracker)
	if !errors.Is(err, errDeployCanceled) || FailureCodeOf(err) != FailCanceled {
		t.Fatalf("cancel while waiting: %v (%q), want canceled", err, FailureCodeOf(err))
	}
	if len(phases) == 0 {
		t.Error("the progress was never read while waiting")
	}
	for _, p := range phases {
		if p != progress.ProgressStageDownloading {
			t.Errorf("phase while waiting = %q, want downloading", p)
		}
	}
}
