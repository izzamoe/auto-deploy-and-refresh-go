package store

import (
	"errors"
	"testing"
)

// specs/003: apps.provider defaults to github, round-trips through every read path,
// and is validated by the injected validator together with the repo path.
func TestAppStore_ProviderDefaultsAndRoundTrip(t *testing.T) {
	t.Parallel()
	s := newTestAppStoreWithJobs(t)

	gh, err := s.Create("gh", "s-gh", "/opt/gh/gh", "gh.service", "owner/repo", "gh-linux")
	if err != nil {
		t.Fatal(err)
	}
	if gh.Provider != ProviderGitHub {
		t.Errorf("Create provider = %q, want github", gh.Provider)
	}

	gl, err := s.CreateWithConfig(CreateAppInput{Name: "gl", Secret: "s-gl", BinaryPath: "/opt/gl/gl", ServiceName: "gl.service",
		GithubRepo: "group/sub/proj", ArtifactName: "gl-linux", Provider: ProviderGitLab})
	if err != nil {
		t.Fatal(err)
	}
	if gl.Provider != ProviderGitLab {
		t.Errorf("CreateWithConfig provider = %q, want gitlab", gl.Provider)
	}
	empty, err := s.CreateWithConfig(CreateAppInput{Name: "e", Secret: "s-e", BinaryPath: "/opt/e/e", ServiceName: "e.service", GithubRepo: "o/e", ArtifactName: "e"})
	if err != nil {
		t.Fatal(err)
	}
	if empty.Provider != ProviderGitHub {
		t.Errorf("empty provider stored as %q, want github", empty.Provider)
	}

	// Update keeps the stored provider; UpdateApp changes it.
	if err := s.Update(gl.ID, "gl2", "/opt/gl/gl", "gl.service", "group/sub/proj", "gl-linux", true); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(gl.ID); got.Provider != ProviderGitLab || got.Name != "gl2" {
		t.Errorf("after Update: %+v", got)
	}
	if err := s.UpdateApp(gl.ID, AppUpdate{Name: "gl3", BinaryPath: "/opt/gl/gl", ServiceName: "gl.service", GithubRepo: "o/gl", ArtifactName: "gl-linux", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(gl.ID); got.Provider != ProviderGitHub {
		t.Errorf("UpdateApp with empty provider = %q, want github", got.Provider)
	}
	if err := s.UpdateApp(gl.ID, AppUpdate{Name: "gl3", BinaryPath: "/opt/gl/gl", ServiceName: "gl.service", GithubRepo: "g/s/p", ArtifactName: "gl-linux", Provider: ProviderGitLab, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	list, _ := s.List()
	withLast, err := s.ListWithLastDeploy()
	if err != nil || len(withLast) != len(list) {
		t.Fatalf("ListWithLastDeploy: %d apps, err %v", len(withLast), err)
	}
	byID := map[string]string{}
	for _, a := range list {
		byID[a.ID] = a.Provider
	}
	for _, a := range withLast {
		if byID[a.ID] != a.Provider {
			t.Errorf("ListWithLastDeploy provider %q != List %q for %s", a.Provider, byID[a.ID], a.ID)
		}
	}
	if byID[gl.ID] != ProviderGitLab || byID[gh.ID] != ProviderGitHub {
		t.Errorf("List providers = %v", byID)
	}
	cached, err := s.GetBySecretHash(HashSecret("s-gl"))
	if err != nil || cached == nil || cached.Provider != ProviderGitLab {
		t.Errorf("GetBySecretHash = %+v, %v; want provider gitlab", cached, err)
	}
}

func TestAppStore_ValidatorSeesProvider(t *testing.T) {
	t.Parallel()
	s := newTestAppStore(t)
	var seen []string
	s.SetInputValidator(func(provider, _, _, _, _ string) error {
		seen = append(seen, provider)
		if provider != ProviderGitHub && provider != ProviderGitLab {
			return errors.New("provider: unknown")
		}
		return nil
	})
	if _, err := s.CreateWithConfig(CreateAppInput{Name: "x", Secret: "s-x", BinaryPath: "/opt/x/x", ServiceName: "x.service", GithubRepo: "o/x", ArtifactName: "x", Provider: "bitbucket"}); !errors.Is(err, ErrInvalidAppInput) {
		t.Fatalf("unknown provider: err = %v, want ErrInvalidAppInput", err)
	}
	gl, err := s.CreateWithConfig(CreateAppInput{Name: "g", Secret: "s-g", BinaryPath: "/opt/g/g", ServiceName: "g.service", GithubRepo: "a/b/c", ArtifactName: "g", Provider: ProviderGitLab})
	if err != nil {
		t.Fatal(err)
	}
	seen = nil
	// Update (no provider argument) validates with the STORED provider.
	if err := s.Update(gl.ID, "g", "/opt/g/g", "g.service", "a/b/c", "g", true); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0] != ProviderGitLab {
		t.Errorf("Update validated with %v, want [gitlab]", seen)
	}
	if err := s.Update("missing", "g", "/opt/g/g", "g.service", "a/b/c", "g", true); err == nil {
		t.Error("Update of a missing app must fail")
	}
}
