package gitlab

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGitLab records what the client asked for and answers from a fixed handler.
type fakeGitLab struct {
	mu       sync.Mutex
	uris     []string // RequestURI as sent on the wire (escaping preserved)
	tokens   []string
	handler  http.HandlerFunc
	requests int
}

func newFake(t *testing.T, h http.HandlerFunc) (*fakeGitLab, *httptest.Server) {
	t.Helper()
	f := &fakeGitLab{handler: h}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.uris = append(f.uris, r.RequestURI)
		f.tokens = append(f.tokens, r.Header.Get("PRIVATE-TOKEN"))
		f.requests++
		f.mu.Unlock()
		f.handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeGitLab) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

func (f *fakeGitLab) snapshot() ([]string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.uris...), append([]string(nil), f.tokens...)
}

const releaseV1 = `{
  "tag_name": "v1.0.0",
  "assets": {
    "sources": [{"format": "zip", "url": "https://gitlab.example/archive.zip"}],
    "links": [
      {"name": "notes.txt", "url": "https://elsewhere.example/notes.txt", "direct_asset_url": "https://elsewhere.example/notes.txt", "link_type": "other"},
      {"name": "app-linux-arm64", "url": "%BASE%/api/v4/projects/42/packages/generic/app/v1.0.0/app-linux-arm64",
       "direct_asset_url": "%BASE%/group/sub/proj/-/releases/v1.0.0/downloads/app-linux-arm64", "link_type": "package"}
    ]
  }
}`

func TestArtifactDownload_ReleaseFound(t *testing.T) {
	t.Parallel()
	var base string
	f, srv := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.ReplaceAll(releaseV1, "%BASE%", base)))
	})
	base = srv.URL

	c := NewClient("glpat-secret", srv.URL+"/") // trailing slash is tolerated
	url, headers, err := c.ArtifactDownload(context.Background(), "group/sub/proj", "v1.0.0", "app-linux-arm64")
	if err != nil {
		t.Fatalf("ArtifactDownload: %v", err)
	}
	if want := srv.URL + "/group/sub/proj/-/releases/v1.0.0/downloads/app-linux-arm64"; url != want {
		t.Errorf("url = %q, want the direct_asset_url %q", url, want)
	}
	if headers["PRIVATE-TOKEN"] != "glpat-secret" || len(headers) != 1 {
		t.Errorf("headers = %v, want only PRIVATE-TOKEN", headers)
	}
	uris, tokens := f.snapshot()
	if len(uris) != 1 || uris[0] != "/api/v4/projects/group%2Fsub%2Fproj/releases/v1.0.0" {
		t.Errorf("requested %v, want the escaped nested project path", uris)
	}
	if tokens[0] != "glpat-secret" {
		t.Errorf("API request PRIVATE-TOKEN = %q", tokens[0])
	}
}

func TestArtifactDownload_FallbacksAndForeignHost(t *testing.T) {
	t.Parallel()
	_, srv := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"release/2","assets":{"links":[
			{"name":"Linux binary","url":"https://cdn.example/files/app-linux","direct_asset_url":""}]}}`))
	})
	c := NewClient("glpat-secret", srv.URL)
	// Name does not match, but the url's last path element does; there is no
	// direct_asset_url, so url is used; it is on a foreign host, so no token.
	url, headers, err := c.ArtifactDownload(context.Background(), "g/p", "release/2", "app-linux")
	if err != nil {
		t.Fatalf("ArtifactDownload: %v", err)
	}
	if url != "https://cdn.example/files/app-linux" {
		t.Errorf("url = %q", url)
	}
	if headers != nil {
		t.Errorf("a foreign-host asset must not receive the token, headers = %v", headers)
	}
}

func TestArtifactDownload_TagIsEscaped(t *testing.T) {
	t.Parallel()
	f, srv := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"release/2","assets":{"links":[{"name":"a","url":"https://x.example/a"}]}}`))
	})
	if _, _, err := NewClient("", srv.URL).ArtifactDownload(context.Background(), "g/p", "release/2", "a"); err != nil {
		t.Fatal(err)
	}
	uris, tokens := f.snapshot()
	if uris[0] != "/api/v4/projects/g%2Fp/releases/release%2F2" {
		t.Errorf("requested %q", uris[0])
	}
	if tokens[0] != "" {
		t.Errorf("no token configured, but PRIVATE-TOKEN = %q was sent", tokens[0])
	}
}

func TestArtifactDownload_AssetMissing(t *testing.T) {
	t.Parallel()
	_, srv := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"v2","assets":{"links":[{"name":"other","url":"https://x.example/other"}]}}`))
	})
	_, _, err := NewClient("", srv.URL).ArtifactDownload(context.Background(), "g/p", "v2", "app-linux")
	if err == nil || err.Error() != "gitlab: release v2 has no asset named app-linux" {
		t.Fatalf("err = %v, want the no-asset error", err)
	}
}

func TestStatusErrors(t *testing.T) {
	t.Parallel()
	for _, code := range []int{401, 403, 404, 500} {
		_, srv := newFake(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"message":"nope"}`, code)
		})
		c := NewClient("bad-token", srv.URL)
		_, _, err := c.ArtifactDownload(context.Background(), "g/p", "v1", "a")
		var se *StatusError
		if !errors.As(err, &se) || se.StatusCode != code {
			t.Errorf("ArtifactDownload status %d: err = %v, want *StatusError", code, err)
		}
		_, err = c.ListReleases(context.Background(), "g/p")
		if !errors.As(err, &se) || se.StatusCode != code {
			t.Errorf("ListReleases status %d: err = %v, want *StatusError", code, err)
		}
		if err != nil && strings.Contains(err.Error(), "bad-token") {
			t.Errorf("error leaks the token: %v", err)
		}
	}
}

func TestListReleases_NamesNestedPathAndCaches(t *testing.T) {
	t.Parallel()
	f, srv := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[
			{"tag_name":"v2","assets":{"links":[{"name":"app-linux","url":"https://x/a"},{"name":"notes","url":"https://x/n"}]}},
			{"tag_name":"v1","assets":{"links":[]}}]`))
	})
	c := NewClient("tok", srv.URL)
	now := time.Unix(1_700_000_000, 0)
	c.now = func() time.Time { return now }

	got, err := c.ListReleases(context.Background(), "group/sub/proj")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].TagName != "v2" || len(got[0].Assets) != 2 || got[0].Assets[0] != "app-linux" || got[1].TagName != "v1" {
		t.Fatalf("releases = %+v", got)
	}
	uris, tokens := f.snapshot()
	if uris[0] != "/api/v4/projects/group%2Fsub%2Fproj/releases?per_page=100" || tokens[0] != "tok" {
		t.Errorf("request = %q token %q", uris[0], tokens[0])
	}

	// Served from cache within the TTL; a caller cannot mutate the cache.
	got[0].Assets[0] = "mutated"
	again, _ := c.ListReleases(context.Background(), "group/sub/proj")
	if f.count() != 1 || again[0].Assets[0] != "app-linux" {
		t.Errorf("cache: %d requests, assets %v", f.count(), again[0].Assets)
	}
	// ExpireReleases forces a refetch; so does the TTL.
	c.ExpireReleases("group/sub/proj")
	_, _ = c.ListReleases(context.Background(), "group/sub/proj")
	now = now.Add(releasesTTL + time.Second)
	_, _ = c.ListReleases(context.Background(), "group/sub/proj")
	if f.count() != 3 {
		t.Errorf("after expire + TTL: %d requests, want 3", f.count())
	}
	// A token change drops the cache.
	c.SetToken("other")
	_, _ = c.ListReleases(context.Background(), "group/sub/proj")
	if f.count() != 4 {
		t.Errorf("after SetToken: %d requests, want 4", f.count())
	}
}

func TestBaseURLDefaultAndSetters(t *testing.T) {
	t.Parallel()
	c := NewClient("", "")
	if c.BaseURL() != DefaultBaseURL {
		t.Errorf("default base = %q", c.BaseURL())
	}
	c.SetBaseURL("https://gitlab.example.com///")
	if c.BaseURL() != "https://gitlab.example.com" {
		t.Errorf("base = %q", c.BaseURL())
	}
	c.SetBaseURL("")
	if c.BaseURL() != DefaultBaseURL {
		t.Errorf("reset base = %q", c.BaseURL())
	}
}

// API redirects keep PRIVATE-TOKEN only on the GitLab host.
func TestAPIRedirectStripsTokenOffOrigin(t *testing.T) {
	t.Parallel()
	other, otherSrv := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	})
	_, srv := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, otherSrv.URL+"/moved", http.StatusFound)
	})
	if _, err := NewClient("glpat-secret", srv.URL).ListReleases(context.Background(), "g/p"); err != nil {
		t.Fatal(err)
	}
	if _, tokens := other.snapshot(); len(tokens) != 1 || tokens[0] != "" {
		t.Errorf("foreign host received PRIVATE-TOKEN %v", tokens)
	}
}
