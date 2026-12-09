// Package github provides a minimal client for the GitHub Releases REST API,
// used to let operators pick a real release tag instead of typing one by hand.
package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// requestTimeout bounds a single GitHub API call end to end (connect, TLS,
// response, body read). Without it a host that cannot reach api.github.com —
// blocked egress, DNS blackhole — makes http.Client.Do hang indefinitely, so
// the releases request never returns and the reverse proxy in front (e.g.
// Cloudflare) answers with its own 502 instead of the handler's graceful
// error. Fail fast so the app returns its JSON error and the UI can fall back.
const requestTimeout = 10 * time.Second

// apiBaseURL is the GitHub REST API base URL. It is an unexported
// package-level var so tests can point it at an httptest.Server.
var apiBaseURL = "https://api.github.com"

// StatusError reports a non-2xx HTTP status from the GitHub API. Callers can
// inspect StatusCode with errors.As to tell apart auth/permission problems
// (401 unauthorized, 403 forbidden, 404 not-found — GitHub returns 404 for a
// private repo the token cannot see) from other failures, and surface an
// actionable hint. The message never contains the token, so it is safe to show.
type StatusError struct {
	StatusCode int
	// Op describes the attempted operation, e.g. "list releases for owner/repo".
	Op string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("github: %s returned status %d", e.Op, e.StatusCode)
}

// HTTPStatus is the status code GitHub answered (003 FR-029: the deploy classifies it).
func (e *StatusError) HTTPStatus() int { return e.StatusCode }

// assetNotFoundError is a release without the named asset; for the deploy it is a 404
// (artifact_not_found). The text is the v1 one.
type assetNotFoundError struct{ asset, tag, owner, repo string }

func (e *assetNotFoundError) Error() string {
	return fmt.Sprintf("github: asset %q not found in release %s of %s/%s", e.asset, e.tag, e.owner, e.repo)
}

// HTTPStatus reports a missing asset as 404.
func (e *assetNotFoundError) HTTPStatus() int { return http.StatusNotFound }

// AssetMissing tells the deploy that the release exists and only the asset is missing
// (it may still be uploading, 003 FR-067).
func (e *assetNotFoundError) AssetMissing() bool { return true }

// Release is a reduced view of a GitHub release: only the fields callers need.
type Release struct {
	TagName string
	// Assets holds the asset file names attached to the release (no other
	// asset metadata is needed by callers).
	Assets []string
}

// Client is a minimal GitHub REST API client for listing releases. Its token
// is guarded by a mutex so it can be updated at runtime (e.g. from the admin
// UI) while concurrent requests are in flight.
type Client struct {
	httpClient *http.Client

	mu    sync.RWMutex
	token string

	// releases caches ListReleases per owner/repo (specs/002 FR-010, research.md
	// section 9): served from memory for releasesTTL, then revalidated with
	// If-None-Match; a 304 keeps the cached list.
	cacheMu  sync.Mutex
	releases map[string]*releaseCacheEntry
	now      func() time.Time
}

// releasesTTL is how long a fetched release list is served without asking GitHub.
const releasesTTL = 60 * time.Second

// maxReleaseCacheEntries bounds the cache (one entry per repo; repos <= apps).
const maxReleaseCacheEntries = 256

type releaseCacheEntry struct {
	etag      string
	releases  []Release
	fetchedAt time.Time
	expired   bool
}

// NewClient creates a Client. token may be empty, meaning requests are made
// unauthenticated (subject to GitHub's lower rate limit for anonymous
// callers) — that is fine and expected for public repos.
func NewClient(token string) *Client {
	return &Client{httpClient: &http.Client{Timeout: requestTimeout}, token: token, releases: map[string]*releaseCacheEntry{}, now: time.Now}
}

// SetToken replaces the token used to authenticate subsequent requests. An
// empty token switches back to unauthenticated calls. Safe for concurrent use.
func (c *Client) SetToken(token string) {
	c.mu.Lock()
	changed := c.token != token
	c.token = token
	c.mu.Unlock()
	if changed {
		// Another token may see other repos (or none): nothing cached under the old one
		// is served under the new one.
		c.cacheMu.Lock()
		c.releases = map[string]*releaseCacheEntry{}
		c.cacheMu.Unlock()
	}
}

// ExpireReleases makes the next ListReleases of owner/repo ask GitHub again (with
// If-None-Match, so an unchanged list costs a 304). Called when a new job of an app with
// this repo was created: a new release may be the reason.
func (c *Client) ExpireReleases(owner, repo string) {
	c.cacheMu.Lock()
	if e := c.releases[owner+"/"+repo]; e != nil {
		e.expired = true
	}
	c.cacheMu.Unlock()
}

func (c *Client) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// currentToken returns the token under a read lock.
func (c *Client) currentToken() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.token
}

type releaseAssetJSON struct {
	Name string `json:"name"`
	ID   int64  `json:"id"`
	// URL is the GitHub API asset URL
	// (https://api.github.com/repos/{owner}/{repo}/releases/assets/{id}).
	// Requesting it with Accept: application/octet-stream and an
	// Authorization header downloads the asset (redirecting to a signed URL),
	// which is the only way to fetch assets from private repositories.
	URL string `json:"url"`
	// Digest is the asset's published checksum ("sha256:<hex>"); absent on older assets.
	Digest string `json:"digest"`
	// Size is the asset's length in bytes.
	Size int64 `json:"size"`
}

type releaseJSON struct {
	TagName string             `json:"tag_name"`
	Assets  []releaseAssetJSON `json:"assets"`
}

// ListReleases fetches releases for owner/repo from the GitHub Releases API.
//
// Limitation: pagination is not implemented (v1). GitHub returns the most
// recent releases first by default, which is sufficient for tag selection.
func (c *Client) ListReleases(ctx context.Context, owner, repo string) ([]Release, error) {
	url := fmt.Sprintf("%s/repos/%s/%s/releases", apiBaseURL, owner, repo)
	key := owner + "/" + repo
	var etag string
	c.cacheMu.Lock()
	if e := c.releases[key]; e != nil {
		if !e.expired && c.clock().Sub(e.fetchedAt) < releasesTTL {
			out := cloneReleases(e.releases)
			c.cacheMu.Unlock()
			return out, nil
		}
		etag = e.etag
	}
	c.cacheMu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("github: build releases request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	token := c.currentToken()
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github: releases request for %s/%s failed: %w", owner, repo, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified && etag != "" {
		c.cacheMu.Lock()
		defer c.cacheMu.Unlock()
		if e := c.releases[key]; e != nil && e.etag == etag {
			e.fetchedAt, e.expired = c.clock(), false
			return cloneReleases(e.releases), nil
		}
		return nil, &StatusError{StatusCode: resp.StatusCode, Op: fmt.Sprintf("list releases for %s/%s", owner, repo)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &StatusError{StatusCode: resp.StatusCode, Op: fmt.Sprintf("list releases for %s/%s", owner, repo)}
	}

	var raw []releaseJSON
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("github: decode releases response for %s/%s: %w", owner, repo, err)
	}

	releases := make([]Release, 0, len(raw))
	for _, r := range raw {
		assets := make([]string, 0, len(r.Assets))
		for _, a := range r.Assets {
			assets = append(assets, a.Name)
		}
		releases = append(releases, Release{TagName: r.TagName, Assets: assets})
	}
	if c.currentToken() == token { // not cached across a token change in flight
		c.storeReleases(key, resp.Header.Get("ETag"), releases)
	}
	return cloneReleases(releases), nil
}

func (c *Client) storeReleases(key, etag string, releases []Release) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if c.releases == nil {
		c.releases = map[string]*releaseCacheEntry{}
	}
	if _, ok := c.releases[key]; !ok && len(c.releases) >= maxReleaseCacheEntries {
		var oldest string
		for k, e := range c.releases {
			if oldest == "" || e.fetchedAt.Before(c.releases[oldest].fetchedAt) {
				oldest = k
			}
		}
		delete(c.releases, oldest)
	}
	c.releases[key] = &releaseCacheEntry{etag: etag, releases: cloneReleases(releases), fetchedAt: c.clock()}
}

func cloneReleases(in []Release) []Release {
	out := make([]Release, len(in))
	for i, r := range in {
		out[i] = Release{TagName: r.TagName, Assets: append([]string(nil), r.Assets...)}
	}
	return out
}

// FilterReleasesWithAsset returns only the releases whose Assets contain
// assetName (exact match).
func FilterReleasesWithAsset(releases []Release, assetName string) []Release {
	filtered := make([]Release, 0, len(releases))
	for _, r := range releases {
		if slices.Contains(r.Assets, assetName) {
			filtered = append(filtered, r)
		}
	}
	return filtered
}

// ArtifactDownload resolves where and how to download the named release
// artifact for tag in repo ("owner/name").
//
//   - With no token configured it returns the public browser download URL and
//     no headers — unchanged behaviour, sufficient for public repositories.
//   - With a token it looks the release up via the API, finds the matching
//     asset, and returns that asset's API URL plus Authorization and
//     Accept: application/octet-stream headers. This is the only reliable way
//     to download assets from private repositories, and also works for public
//     ones. The download follows the API's redirect to a signed URL; the
//     Authorization header is dropped on that cross-host hop by the downloader.
func (c *Client) ArtifactDownload(ctx context.Context, repo, tag, artifact string) (string, map[string]string, error) {
	token := c.currentToken()
	if token == "" {
		return publicDownloadURL(repo, tag, artifact), nil, nil
	}

	owner, name, ok := strings.Cut(repo, "/")
	if !ok {
		return "", nil, fmt.Errorf("github: invalid repo %q (want owner/name)", repo)
	}

	assetURL, err := c.assetAPIURL(ctx, owner, name, tag, artifact, token)
	if err != nil {
		return "", nil, err
	}
	headers := map[string]string{
		"Authorization": "Bearer " + token,
		"Accept":        "application/octet-stream",
	}
	return assetURL, headers, nil
}

func publicDownloadURL(repo, tag, artifact string) string {
	return fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", repo, tag, artifact)
}

// assetAPIURL looks up the release for tag and returns the API URL of the
// asset named assetName, used for authenticated (octet-stream) downloads.
func (c *Client) assetAPIURL(ctx context.Context, owner, repo, tag, assetName, token string) (string, error) {
	url := fmt.Sprintf("%s/repos/%s/%s/releases/tags/%s", apiBaseURL, owner, repo, tag)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("github: build release request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("github: release request for %s/%s@%s failed: %w", owner, repo, tag, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &StatusError{StatusCode: resp.StatusCode, Op: fmt.Sprintf("release request for %s/%s@%s", owner, repo, tag)}
	}

	var rel releaseJSON
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return "", fmt.Errorf("github: decode release response for %s/%s@%s: %w", owner, repo, tag, err)
	}

	for _, a := range rel.Assets {
		if a.Name == assetName {
			if a.URL == "" {
				return "", fmt.Errorf("github: asset %q in %s/%s@%s has no API URL", assetName, owner, repo, tag)
			}
			return a.URL, nil
		}
	}
	return "", &assetNotFoundError{asset: assetName, tag: tag, owner: owner, repo: repo}
}

// ArtifactDigest returns the "sha256:<hex>" digest GitHub publishes for the named
// release asset, "" when the asset has none (older releases), or an error when the
// release or asset cannot be found (FR-045). It works without a token for public
// repositories.
func (c *Client) ArtifactDigest(ctx context.Context, repo, tag, artifact string) (string, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok {
		return "", fmt.Errorf("github: invalid repo %q (want owner/name)", repo)
	}
	url := fmt.Sprintf("%s/repos/%s/%s/releases/tags/%s", apiBaseURL, owner, name, tag)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("github: build release request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if token := c.currentToken(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("github: release request for %s/%s@%s failed: %w", owner, name, tag, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &StatusError{StatusCode: resp.StatusCode, Op: fmt.Sprintf("release request for %s/%s@%s", owner, name, tag)}
	}
	var rel releaseJSON
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return "", fmt.Errorf("github: decode release response for %s/%s@%s: %w", owner, name, tag, err)
	}
	for _, a := range rel.Assets {
		if a.Name == artifact {
			return a.Digest, nil
		}
	}
	return "", &assetNotFoundError{asset: artifact, tag: tag, owner: owner, repo: name}
}

// AssetInfo is what one release lookup says about an asset (003 I, NC-29): enough for the
// preflight to check the size and the digest and to read the first bytes of the file.
type AssetInfo struct {
	Size   int64
	Digest string // "sha256:<hex>", "" when the release publishes none
	// DownloadURL and Headers are what a download of the asset needs: with a token the asset's
	// API URL and the octet-stream headers, without one the public download URL.
	DownloadURL string
	Headers     map[string]string
}

// ReleaseAsset looks up the release of tag ONCE and describes its asset named artifact. The
// errors are the ones of ArtifactDigest: a *StatusError for a refused or failed lookup (404 =
// no such release) and an error with AssetMissing() true when only the asset is absent.
func (c *Client) ReleaseAsset(ctx context.Context, repo, tag, artifact string) (*AssetInfo, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok {
		return nil, fmt.Errorf("github: invalid repo %q (want owner/name)", repo)
	}
	token := c.currentToken()
	url := fmt.Sprintf("%s/repos/%s/%s/releases/tags/%s", apiBaseURL, owner, name, tag)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("github: build release request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github: release request for %s/%s@%s failed: %w", owner, name, tag, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &StatusError{StatusCode: resp.StatusCode, Op: fmt.Sprintf("release request for %s/%s@%s", owner, name, tag)}
	}
	var rel releaseJSON
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, fmt.Errorf("github: decode release response for %s/%s@%s: %w", owner, name, tag, err)
	}
	for _, a := range rel.Assets {
		if a.Name != artifact {
			continue
		}
		info := &AssetInfo{Size: a.Size, Digest: a.Digest}
		if token == "" {
			info.DownloadURL = publicDownloadURL(repo, tag, artifact)
			return info, nil
		}
		if a.URL == "" {
			return nil, fmt.Errorf("github: asset %q in %s/%s@%s has no API URL", artifact, owner, name, tag)
		}
		info.DownloadURL = a.URL
		info.Headers = map[string]string{"Authorization": "Bearer " + token, "Accept": "application/octet-stream"}
		return info, nil
	}
	return nil, &assetNotFoundError{asset: artifact, tag: tag, owner: owner, repo: name}
}
