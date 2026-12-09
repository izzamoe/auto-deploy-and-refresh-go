package ops

import (
	"context"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// Preflight of a GitLab app (merge brief D): the release lookup goes to the app's provider, never
// silently to GitHub. With a GitLab source wired it runs the same checks (release, asset, size,
// digest, ELF header by a ranged read of the GitLab download URL with its headers); without one the
// release check says clearly that the provider is not supported here.

func (f *preflightFixture) makeGitLab() {
	f.t.Helper()
	if err := f.apps.UpdateApp(f.app.ID, store.AppUpdate{Name: f.app.Name, BinaryPath: f.app.BinaryPath, ServiceName: f.app.ServiceName,
		GithubRepo: "group/sub/alpha", ArtifactName: f.app.ArtifactName, Provider: store.ProviderGitLab, Enabled: true}); err != nil {
		f.t.Fatal(err)
	}
}

func TestMergeGitLabPreflight_UsesTheGitLabSourceNotGitHub(t *testing.T) {
	f := newPreflightFixture(t)
	f.makeGitLab()
	gl := &fakeAssets{info: &AssetInfo{SizeUnknown: true, DownloadURL: "https://gitlab.example.test/group/sub/alpha/-/releases/v1.0.0/downloads/alpha-linux",
		Headers: map[string]string{"PRIVATE-TOKEN": "x"}}}
	f.p.cfg.GitLabReleases = gl
	res := f.run("v1.0.0")
	if f.assets.calls != 0 {
		t.Fatalf("the GitHub source was asked %d time(s) for a GitLab app", f.assets.calls)
	}
	if gl.calls != 1 || gl.repo != "group/sub/alpha" || gl.tag != "v1.0.0" || gl.asset != "alpha-linux" {
		t.Fatalf("GitLab source calls %d with %q %q %q", gl.calls, gl.repo, gl.tag, gl.asset)
	}
	if !res.OK {
		t.Fatalf("preflight of a good GitLab release = %+v", res.Checks)
	}
	if f.prefix.url != gl.info.DownloadURL || f.prefix.headers["PRIVATE-TOKEN"] != "x" {
		t.Errorf("the ELF header was read from %q with %v, want the GitLab URL and its headers", f.prefix.url, f.prefix.headers)
	}
	// GitLab gives no size: the size comes from the ranged read; no digest: a remark, not a failure.
	if c := check(t, res, "artifact_size"); c == nil || !c.OK {
		t.Errorf("artifact_size = %+v", c)
	}
	if c := check(t, res, "digest_present"); c == nil || !c.OK || c.Hint == "" {
		t.Errorf("digest_present = %+v, want ok with a remark", c)
	}
	// Too large, known only from the ranged read.
	f.prefix.res = &PrefixResult{Bytes: elfPrefix(2, hostMachine()), Size: 200 * mib}
	wantFail(t, f.run("v1.0.0"), "artifact_size", "artifact_too_large")
}

func TestMergeGitLabPreflight_LookupFailuresNameGitLab(t *testing.T) {
	f := newPreflightFixture(t)
	f.makeGitLab()
	gl := &fakeAssets{}
	f.p.cfg.GitLabReleases = gl
	for _, c := range []struct {
		err        error
		check      string
		code, hint string
	}{
		{ErrReleaseNotFound, "release_exists", "artifact_not_found", "GitLab has no release"},
		{ErrAssetNotFound, "artifact_present", "artifact_not_found", "no asset named"},
		{ErrGitLabAuth, "release_exists", "download_failed", "GitLab refused the stored credential"},
	} {
		gl.err = c.err
		res := f.run("v1.0.0")
		wantFail(t, res, c.check, c.code)
		if got := check(t, res, c.check); got == nil || !strings.Contains(got.Hint, c.hint) || strings.Contains(got.Hint, "GitHub") {
			t.Errorf("%v: hint %+v, want it to say %q and not GitHub", c.err, got, c.hint)
		}
	}
	if f.assets.calls != 0 {
		t.Errorf("the GitHub source was asked for a GitLab app")
	}
}

func TestMergeGitLabPreflight_WithoutAGitLabSourceIsUnsupported(t *testing.T) {
	f := newPreflightFixture(t)
	f.makeGitLab()
	res := f.run("v1.0.0") // no GitLabReleases wired
	wantFail(t, res, "release_exists", "provider_unsupported")
	if f.assets.calls != 0 || f.prefix.calls != 0 {
		t.Errorf("an unsupported provider still asked GitHub (%d) or read a prefix (%d)", f.assets.calls, f.prefix.calls)
	}
	if c := check(t, res, "release_exists"); c == nil || !strings.Contains(c.Hint, "gitlab") {
		t.Errorf("release_exists = %+v, want a hint naming the provider", c)
	}
}

func TestMergeGitLabPreflight_GitHubAppUnchanged(t *testing.T) {
	f := newPreflightFixture(t)
	gl := &fakeAssets{}
	f.p.cfg.GitLabReleases = gl
	if res := f.run("v1.0.0"); !res.OK || f.assets.calls != 1 || gl.calls != 0 {
		t.Fatalf("GitHub app: ok %v, GitHub calls %d, GitLab calls %d", res.OK, f.assets.calls, gl.calls)
	}
	_ = context.Background
}
