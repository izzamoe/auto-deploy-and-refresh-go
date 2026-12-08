package deploy

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"testing"

	"context"

	"github.com/izzamoe/auto-deploy/internal/progress"
)

// 003 H (FR-044, FR-045, SC-009): a rollback job installs the release from the local cache when
// the file still matches the digest recorded for it, and only otherwise downloads it again and
// then requires that very digest.

func deadNetwork(calls *int) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		*calls++
		return nil, errors.New("dial tcp: network is unreachable")
	})}
}

func stubHealthySystemctl(t *testing.T) {
	t.Helper()
	stubDeploySleep(t)
	stubSystemctl(t, func(name string, args ...string) ([]byte, error) {
		if name == "is-active" {
			return []byte("active\n"), nil
		}
		return []byte("ok"), nil
	})
}

func rollbackCtx(f *cacheFixture, expected string) context.Context {
	return WithRollbackSource(context.Background(), RollbackSource{Cache: f.cache, ExpectedSHA256: expected})
}

func TestRollbackSource_InstallsFromTheCacheWithoutTheNetwork(t *testing.T) {
	app := testApp(t.TempDir())
	if err := os.WriteFile(app.BinaryPath, elfBinary("current"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := newCacheFixture(t, 3)
	want := elfBinary("the previous release")
	sha := f.add(app.ID, "v1", string(want))
	stubHealthySystemctl(t)

	var calls int
	summary, err := DeployArtifactContext(rollbackCtx(f, sha), app, "job-rb", "v1", progress.NewProgressTracker(), deadNetwork(&calls), nil, nil)
	if err != nil {
		t.Fatalf("rollback from the cache: %v", err)
	}
	if calls != 0 {
		t.Errorf("the network was used %d times", calls)
	}
	assertFileBytes(t, app.BinaryPath, want)
	if summary.SHA256 != sha || !summary.Verified || summary.Bytes != int64(len(want)) {
		t.Errorf("summary = %+v, want the cached digest, verified, %d bytes", summary, len(want))
	}
	assertPathMissing(t, app.BinaryPath+".tmp")
}

func TestRollbackSource_CacheMissDownloadsAgainAndRequiresTheRecordedDigest(t *testing.T) {
	app := testApp(t.TempDir())
	if err := os.WriteFile(app.BinaryPath, elfBinary("current"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := newCacheFixture(t, 3)
	want := elfBinary("the previous release")
	_, sha := f.binary(string(want))
	stubHealthySystemctl(t)

	summary, err := DeployArtifactContext(rollbackCtx(f, sha), app, "job-rb", "v1", progress.NewProgressTracker(), deployClientWithBody(want), nil, nil)
	if err != nil {
		t.Fatalf("rollback by download: %v", err)
	}
	assertFileBytes(t, app.BinaryPath, want)
	if summary.SHA256 != sha {
		t.Errorf("digest = %q, want %q", summary.SHA256, sha)
	}
}

func TestRollbackSource_ADownloadThatDiffersFromTheRecordedDigestIsRefused(t *testing.T) {
	app := testApp(t.TempDir())
	original := elfBinary("current")
	if err := os.WriteFile(app.BinaryPath, original, 0o755); err != nil {
		t.Fatal(err)
	}
	f := newCacheFixture(t, 3)
	_, recorded := f.binary("what the release was when it ran")
	stubHealthySystemctl(t)

	_, err := DeployArtifactContext(rollbackCtx(f, recorded), app, "job-rb", "v1", progress.NewProgressTracker(), deployClientWithBody(elfBinary("a re-uploaded asset")), nil, nil)
	if err == nil {
		t.Fatal("a download that is not the recorded release was installed")
	}
	if code := FailureCodeOf(err); code != CodeArtifactDigestMismatch {
		t.Errorf("failure code = %q, want %q (%v)", code, CodeArtifactDigestMismatch, err)
	}
	assertFileBytes(t, app.BinaryPath, original)
	assertPathMissing(t, app.BinaryPath+".tmp")
	assertPathMissing(t, app.BinaryPath+".bak")
}

func TestRollbackSource_ACorruptedCacheFallsBackToTheDownload(t *testing.T) {
	app := testApp(t.TempDir())
	if err := os.WriteFile(app.BinaryPath, elfBinary("current"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := newCacheFixture(t, 3)
	want := elfBinary("the previous release")
	sha := f.add(app.ID, "v1", string(want))
	e, _ := f.store.Get(app.ID, "v1")
	if err := os.WriteFile(e.Path, []byte("bit rot"), 0o600); err != nil {
		t.Fatal(err)
	}
	stubHealthySystemctl(t)

	var downloads int
	client := fakeBodyClient(func(*http.Request) (io.ReadCloser, int64) {
		downloads++
		return io.NopCloser(bytes.NewReader(want)), int64(len(want))
	})
	if _, err := DeployArtifactContext(rollbackCtx(f, sha), app, "job-rb", "v1", progress.NewProgressTracker(), client, nil, nil); err != nil {
		t.Fatalf("rollback with a corrupted cache: %v", err)
	}
	if downloads == 0 {
		t.Error("the corrupted cache was installed instead of downloading again")
	}
	assertFileBytes(t, app.BinaryPath, want)
}

func TestRollbackSource_ACachedFileOfAnotherDigestIsNotUsed(t *testing.T) {
	app := testApp(t.TempDir())
	if err := os.WriteFile(app.BinaryPath, elfBinary("current"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := newCacheFixture(t, 3)
	f.add(app.ID, "v1", string(elfBinary("not what was recorded")))
	want := elfBinary("what was recorded")
	_, recorded := f.binary(string(want))
	stubHealthySystemctl(t)

	if _, err := DeployArtifactContext(rollbackCtx(f, recorded), app, "job-rb", "v1", progress.NewProgressTracker(), deployClientWithBody(want), nil, nil); err != nil {
		t.Fatal(err)
	}
	assertFileBytes(t, app.BinaryPath, want)
}

func TestRollbackSource_WithoutASourceADeployIsUnchanged(t *testing.T) {
	app := testApp(t.TempDir())
	stubHealthySystemctl(t)
	want := elfBinary("fresh")
	if _, err := DeployArtifactContext(context.Background(), app, "job-d", "v9", progress.NewProgressTracker(), deployClientWithBody(want), nil, nil); err != nil {
		t.Fatal(err)
	}
	assertFileBytes(t, app.BinaryPath, want)
}
