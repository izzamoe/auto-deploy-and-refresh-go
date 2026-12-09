package main

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/github"
	"github.com/izzamoe/auto-deploy/internal/gitlab"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// main's wiring of the PR #4 GitLab client into the 003 services (merge brief D): the preflight and
// the app context look a GitLab app's releases up on GitLab, never on GitHub.

const mergeGLToken = "glpat-SyntheticWiringToken012345"

// fakeGitLabServer serves one project with release v1.0.0 whose link "app-linux" points at an ELF
// file on the same instance (ranged reads supported), and v0.9.0 without that link.
func fakeGitLabServer(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var seen []string
	elf := make([]byte, 4096)
	copy(elf, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	binary.LittleEndian.PutUint16(elf[16:], 2)
	machine := map[string]uint16{"amd64": 62, "arm64": 183}[runtime.GOARCH]
	binary.LittleEndian.PutUint16(elf[18:], machine)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.EscapedPath()+" token="+r.Header.Get("PRIVATE-TOKEN"))
		switch r.URL.EscapedPath() {
		case "/api/v4/projects/group%2Fsub%2Fapp/releases":
			_, _ = w.Write([]byte(`[{"tag_name":"v1.0.0","assets":{"links":[{"name":"app-linux","url":"` + srv.URL + `/dl/app-linux"}]}},{"tag_name":"v0.9.0","assets":{"links":[]}}]`))
		case "/api/v4/projects/group%2Fsub%2Fapp/releases/v1.0.0":
			_, _ = w.Write([]byte(`{"tag_name":"v1.0.0","assets":{"links":[{"name":"app-linux","url":"` + srv.URL + `/dl/app-linux"}]}}`))
		case "/api/v4/projects/group%2Fsub%2Fapp/releases/v0.9.0":
			_, _ = w.Write([]byte(`{"tag_name":"v0.9.0","assets":{"links":[]}}`))
		case "/api/v4/projects/group%2Fsecret/releases/v1.0.0":
			w.WriteHeader(http.StatusForbidden)
		case "/dl/app-linux":
			http.ServeContent(w, r, "app-linux", time.Time{}, strings.NewReader(string(elf)))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func TestMergeGitLabWiring_ReleaseAssets(t *testing.T) {
	srv, seen := fakeGitLabServer(t)
	assets := glReleaseAssets{gl: gitlab.NewClient(mergeGLToken, srv.URL)}
	ctx := context.Background()
	info, err := assets.AssetInfo(ctx, "group/sub/app", "v1.0.0", "app-linux")
	if err != nil {
		t.Fatalf("AssetInfo: %v", err)
	}
	if !info.SizeUnknown || info.Digest != "" || info.DownloadURL != srv.URL+"/dl/app-linux" || info.Headers["PRIVATE-TOKEN"] != mergeGLToken {
		t.Errorf("AssetInfo = size unknown %v digest %q url %q token sent %v", info.SizeUnknown, info.Digest, info.DownloadURL, info.Headers["PRIVATE-TOKEN"] == mergeGLToken)
	}
	for _, c := range []struct {
		repo, tag string
		want      error
	}{
		{"group/sub/app", "v9.9.9", ops.ErrReleaseNotFound},
		{"group/sub/app", "v0.9.0", ops.ErrAssetNotFound},
		{"group/secret", "v1.0.0", ops.ErrGitLabAuth},
	} {
		if _, err := assets.AssetInfo(ctx, c.repo, c.tag, "app-linux"); !errors.Is(err, c.want) {
			t.Errorf("%s@%s: %v, want %v", c.repo, c.tag, err, c.want)
		}
	}
	for _, s := range *seen {
		if !strings.HasPrefix(s, "GET /api/v4/") {
			t.Errorf("unexpected request %s", s)
		}
	}
}

func TestMergeGitLabWiring_PreflightOfAGitLabApp(t *testing.T) {
	srv, seen := fakeGitLabServer(t)
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "wiring.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	q, err := store.NewDeployQueue(db, 5)
	must(t, err)
	must(t, q.Migrate())
	apps, err := store.NewAppStore(db)
	must(t, err)
	_, err = store.NewAdminUserStore(db)
	must(t, err)
	must(t, store.Migrate(db))
	env, err := store.NewAppEnvStore(db)
	must(t, err)
	args, err := store.NewAppArgsStore(db)
	must(t, err)
	app, err := apps.CreateWithConfig(store.CreateAppInput{Name: "app", Secret: "synthetic-secret-dddddddddddddddddddddddd",
		BinaryPath: "/opt/app/app", ServiceName: "app.service", GithubRepo: "group/sub/app", ArtifactName: "app-linux", Provider: store.ProviderGitLab})
	must(t, err)

	gh := github.NewClient("")
	cfg := preflightConfig(apps, q, env, args, gh, gitlab.NewClient(mergeGLToken, srv.URL), nil)
	cfg.Inspect = func(store.App) deploy.UnitInspection { return deploy.UnitInspection{Present: true, Managed: true} }
	cfg.LookupUser = func(string) (*user.User, error) { return &user.User{Username: "svc"}, nil }
	p := ops.NewPreflight(cfg)
	res, err := p.Run(context.Background(), app.ID, "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK {
		t.Fatalf("preflight of a good GitLab release: %+v\nrequests: %v", res.Checks, *seen)
	}
	ranged := false
	for _, s := range *seen {
		if strings.HasPrefix(s, "GET /dl/app-linux") {
			ranged = strings.HasSuffix(s, "token="+mergeGLToken)
		}
	}
	if !ranged {
		t.Errorf("the ELF header was not read from the GitLab link with the token: %v", *seen)
	}
}

func TestMergeGitLabWiring_ContextReleasesFollowTheProvider(t *testing.T) {
	srv, _ := fakeGitLabServer(t)
	gh := &countingLister{}
	list := contextReleases(gh, gitlab.NewClient("", srv.URL))
	rel, err := list(context.Background(), store.App{Provider: store.ProviderGitLab, GithubRepo: "group/sub/app", ArtifactName: "app-linux"})
	if err != nil {
		t.Fatal(err)
	}
	if gh.calls != 0 {
		t.Fatalf("GitHub was asked for the releases of a GitLab app")
	}
	if len(rel) != 1 || rel[0].Tag != "v1.0.0" || !rel[0].HasArtifact {
		t.Errorf("GitLab releases with the artifact = %+v, want only v1.0.0", rel)
	}
	if _, err := list(context.Background(), store.App{GithubRepo: "owner/repo", ArtifactName: "x"}); err != nil || gh.calls != 1 {
		t.Errorf("a GitHub app: err %v, GitHub calls %d", err, gh.calls)
	}
}

type countingLister struct{ calls int }

func (c *countingLister) ListReleases(ctx context.Context, owner, repo string) ([]github.Release, error) {
	c.calls++
	return nil, nil
}
