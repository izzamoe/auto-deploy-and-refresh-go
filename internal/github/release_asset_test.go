package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// 003 I (NC-29): ReleaseAsset does one lookup of the release and says everything the preflight
// needs about one asset: size, digest and what a read of it takes.
func TestReleaseAsset_OneLookupDescribesTheAsset(t *testing.T) {
	var calls atomic.Int32
	withTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v1",
			"assets": []map[string]any{
				{"name": "other", "url": "https://api.github.com/x/1", "size": 1},
				{"name": "app-linux", "url": "https://api.github.com/x/2", "size": 4096, "digest": "sha256:" + strings.Repeat("c", 64)},
			},
		})
	})

	anon := NewClient("")
	info, err := anon.ReleaseAsset(context.Background(), "owner/repo", "v1", "app-linux")
	if err != nil || info.Size != 4096 || info.Digest != "sha256:"+strings.Repeat("c", 64) {
		t.Fatalf("anonymous: %+v, %v", info, err)
	}
	if info.DownloadURL != "https://github.com/owner/repo/releases/download/v1/app-linux" || len(info.Headers) != 0 {
		t.Errorf("anonymous read = %q %v, want the public download URL without credentials", info.DownloadURL, info.Headers)
	}

	authed := NewClient("synthetic-token-not-real")
	info, err = authed.ReleaseAsset(context.Background(), "owner/repo", "v1", "app-linux")
	if err != nil {
		t.Fatal(err)
	}
	if info.DownloadURL != "https://api.github.com/x/2" || info.Headers["Accept"] != "application/octet-stream" || info.Headers["Authorization"] == "" {
		t.Errorf("authenticated read = %q %v, want the asset API URL with the octet-stream headers", info.DownloadURL, info.Headers)
	}
	if calls.Load() != 2 {
		t.Errorf("%d release requests for two lookups", calls.Load())
	}
}

func TestReleaseAsset_Failures(t *testing.T) {
	status := http.StatusNotFound
	withTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v1", "assets": []map[string]any{}})
	})
	c := NewClient("")

	var se *StatusError
	for _, code := range []int{http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden} {
		status = code
		if _, err := c.ReleaseAsset(context.Background(), "owner/repo", "v1", "app"); !errors.As(err, &se) || se.StatusCode != code {
			t.Errorf("status %d: %v, want a *StatusError with that code", code, err)
		}
	}

	status = http.StatusOK
	_, err := c.ReleaseAsset(context.Background(), "owner/repo", "v1", "app")
	var missing interface{ AssetMissing() bool }
	if !errors.As(err, &missing) || !missing.AssetMissing() {
		t.Errorf("a release without the asset: %v, want an AssetMissing error", err)
	}
	if _, err := c.ReleaseAsset(context.Background(), "no-slash", "v1", "app"); err == nil {
		t.Error("a repo without owner/name must be an error")
	}
}
