package download

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// TestDownloadSendsHeaders verifies caller-supplied headers reach the origin.
func TestDownloadSendsHeaders(t *testing.T) {
	t.Parallel()
	// The handler runs on the server goroutine; guard the captured values so the
	// test goroutine reads them with a proper happens-before edge (race detector).
	var mu sync.Mutex
	var gotAuth, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("binary-data"))
	}))
	defer srv.Close()

	c := &http.Client{}
	headers := map[string]string{"Authorization": "Bearer tok", "Accept": "application/octet-stream"}
	resp, err := DownloadWithRetryContext(context.Background(), c, srv.URL, headers, noSleep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	if gotAuth != "Bearer tok" {
		t.Errorf("Authorization = %q, want Bearer tok", gotAuth)
	}
	if gotAccept != "application/octet-stream" {
		t.Errorf("Accept = %q, want application/octet-stream", gotAccept)
	}
}

// TestDownloadStripsAuthOnCrossHostRedirect verifies the Authorization header
// is NOT forwarded when the download is redirected to a different host (as
// GitHub does when redirecting asset downloads to signed storage URLs), while
// non-sensitive headers still flow.
func TestDownloadStripsAuthOnCrossHostRedirect(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var storageAuth, storageAccept string
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		storageAuth = r.Header.Get("Authorization")
		storageAccept = r.Header.Get("Accept")
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("binary-data"))
	}))
	defer storage.Close()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("api Authorization = %q, want Bearer tok", r.Header.Get("Authorization"))
		}
		http.Redirect(w, r, storage.URL+"/signed", http.StatusFound)
	}))
	defer api.Close()

	c := &http.Client{}
	headers := map[string]string{"Authorization": "Bearer tok", "Accept": "application/octet-stream"}
	resp, err := DownloadWithRetryContext(context.Background(), c, api.URL+"/asset", headers, noSleep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	if storageAuth != "" {
		t.Errorf("storage host received Authorization = %q, want it stripped", storageAuth)
	}
	if storageAccept != "application/octet-stream" {
		t.Errorf("storage Accept = %q, want application/octet-stream (non-sensitive headers should flow)", storageAccept)
	}
}

// TestDownloadStripsGitLabTokenOnCrossHostRedirect (specs/003): GitLab authenticates
// with the custom PRIVATE-TOKEN header, which net/http forwards to any host on a
// redirect. It must reach the GitLab host and be dropped on the hop to storage, while
// a same-host redirect (release downloads link -> package API URL) keeps it.
func TestDownloadStripsGitLabTokenOnCrossHostRedirect(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	storageToken := "unset"
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		storageToken = r.Header.Get("PRIVATE-TOKEN")
		mu.Unlock()
		_, _ = w.Write([]byte("binary-data"))
	}))
	defer storage.Close()

	var gitlabSeen []string
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gitlabSeen = append(gitlabSeen, r.URL.Path+"="+r.Header.Get("PRIVATE-TOKEN"))
		mu.Unlock()
		switch r.URL.Path {
		case "/g/p/-/releases/v1/downloads/app":
			http.Redirect(w, r, "/api/v4/projects/1/packages/generic/app/v1/app", http.StatusFound)
		default:
			http.Redirect(w, r, storage.URL+"/signed", http.StatusFound)
		}
	}))
	defer gl.Close()

	resp, err := DownloadWithRetryContext(context.Background(), &http.Client{}, gl.URL+"/g/p/-/releases/v1/downloads/app",
		map[string]string{"PRIVATE-TOKEN": "glpat-secret"}, noSleep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	want := []string{"/g/p/-/releases/v1/downloads/app=glpat-secret", "/api/v4/projects/1/packages/generic/app/v1/app=glpat-secret"}
	if len(gitlabSeen) != 2 || gitlabSeen[0] != want[0] || gitlabSeen[1] != want[1] {
		t.Errorf("GitLab host saw %v, want the token on both same-host hops %v", gitlabSeen, want)
	}
	if storageToken != "" {
		t.Errorf("storage host received PRIVATE-TOKEN = %q, want it stripped", storageToken)
	}
}
