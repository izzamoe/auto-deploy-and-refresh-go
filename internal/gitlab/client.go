// Package gitlab provides a minimal client for the GitLab Releases REST API (v4),
// used to deploy an app from a GitLab release (specs/003): list release tags for
// the admin UI and resolve the download URL of a release asset link.
//
// Artifact contract (same as GitHub): the release must carry an asset link whose
// name equals the app's configured artifact name byte for byte, pointing at a raw
// Linux ELF of at most 100 MiB. GitLab publishes no asset digest, so the client has
// no ArtifactDigest: a GitLab deploy is always "no digest" (Q-14).
package gitlab

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
)

// DefaultBaseURL is the GitLab instance used when no base URL is configured.
const DefaultBaseURL = "https://gitlab.com"

// requestTimeout bounds a single GitLab API call end to end, for the same reason
// as the GitHub client: a host that cannot reach the GitLab instance must fail fast
// instead of hanging the releases request behind a reverse proxy.
const requestTimeout = 10 * time.Second

// releasesTTL is how long a fetched release list is served without asking GitLab.
// The cache is a plain TTL (no ETag revalidation): GitLab's releases endpoint
// does not document conditional requests, and a list older than a minute is only
// ever used for tag selection in the admin UI, never for a deploy.
const releasesTTL = 60 * time.Second

// maxReleaseCacheEntries bounds the cache (one entry per project; projects <= apps).
const maxReleaseCacheEntries = 256

// maxErrorBody bounds how much of an error response is read (and discarded) so a
// keep-alive connection can be reused.
const maxErrorBody = 64 << 10

// StatusError reports a non-2xx HTTP status from the GitLab API. Callers can
// inspect StatusCode with errors.As to tell apart auth/permission problems (401
// unauthorized, 403 forbidden, 404 not found — GitLab returns 404 for a private
// project the token cannot see) from other failures. The message never contains
// the token, so it is safe to show.
type StatusError struct {
	StatusCode int
	// Op describes the attempted operation, e.g. "list releases for group/project".
	Op string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("gitlab: %s returned status %d", e.Op, e.StatusCode)
}

// HTTPStatus is the status the deploy classifies (003 failure codes): 404 is a release or project
// GitLab does not have (artifact_not_found). Any other status reports 0: the failure codes have no
// provider-neutral credential code and github_auth would send the owner to the GitHub token, so a
// GitLab 401/403 stays a download failure whose message names GitLab.
func (e *StatusError) HTTPStatus() int {
	if e.StatusCode == http.StatusNotFound {
		return http.StatusNotFound
	}
	return 0
}

// assetNotFoundError is a release that exists without the requested asset link.
type assetNotFoundError struct{ tag, artifact string }

func (e *assetNotFoundError) Error() string {
	return fmt.Sprintf("gitlab: release %s has no asset named %s", e.tag, e.artifact)
}

// HTTPStatus reports a missing asset as 404 (artifact_not_found).
func (e *assetNotFoundError) HTTPStatus() int { return http.StatusNotFound }

// AssetMissing tells the deploy that the release exists and only the asset is missing, so a
// webhook deploy waits for the upload (003 FR-067), as for GitHub.
func (e *assetNotFoundError) AssetMissing() bool { return true }

// Release is a reduced view of a GitLab release: only the fields callers need.
type Release struct {
	TagName string
	// Assets holds the names of the release's asset links (assets.links[].name).
	// Auto-generated source archives (assets.sources) are not listed.
	Assets []string
}

// Client is a minimal GitLab REST API client. Its token and base URL are guarded
// by a mutex so they can be changed at runtime (admin UI) while requests are in
// flight.
type Client struct {
	httpClient *http.Client

	mu      sync.RWMutex
	token   string
	baseURL string

	cacheMu  sync.Mutex
	releases map[string]*releaseCacheEntry
	now      func() time.Time
}

type releaseCacheEntry struct {
	releases  []Release
	fetchedAt time.Time
	expired   bool
}

// NewClient creates a Client for the GitLab instance at baseURL ("" =
// DefaultBaseURL). token may be empty: public projects are readable anonymously.
func NewClient(token, baseURL string) *Client {
	return &Client{
		httpClient: &http.Client{Timeout: requestTimeout, CheckRedirect: stripTokenOffOrigin},
		token:      token,
		baseURL:    baseURL,
		releases:   map[string]*releaseCacheEntry{},
		now:        time.Now,
	}
}

// SetToken replaces the token (PRIVATE-TOKEN) used by subsequent requests. An empty
// token switches to anonymous calls. Safe for concurrent use.
func (c *Client) SetToken(token string) {
	c.mu.Lock()
	changed := c.token != token
	c.token = token
	c.mu.Unlock()
	if changed {
		c.clearCache()
	}
}

// SetBaseURL points the client at another GitLab instance ("" = DefaultBaseURL).
// Safe for concurrent use.
func (c *Client) SetBaseURL(baseURL string) {
	c.mu.Lock()
	changed := c.baseURL != baseURL
	c.baseURL = baseURL
	c.mu.Unlock()
	if changed {
		c.clearCache()
	}
}

// BaseURL returns the effective base URL (never empty, no trailing slash).
func (c *Client) BaseURL() string { return c.baseURLOr() }

// baseURLOr returns the configured base URL without a trailing slash, or
// DefaultBaseURL when none is configured.
func (c *Client) baseURLOr() string {
	c.mu.RLock()
	b := c.baseURL
	c.mu.RUnlock()
	b = strings.TrimRight(strings.TrimSpace(b), "/")
	if b == "" {
		return DefaultBaseURL
	}
	return b
}

func (c *Client) currentToken() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.token
}

func (c *Client) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Client) clearCache() {
	c.cacheMu.Lock()
	c.releases = map[string]*releaseCacheEntry{}
	c.cacheMu.Unlock()
}

// ExpireReleases makes the next ListReleases of repo ask GitLab again. Called when
// a new job of an app with this project was created: a new release may be the reason.
func (c *Client) ExpireReleases(repo string) {
	c.cacheMu.Lock()
	if e := c.releases[repo]; e != nil {
		e.expired = true
	}
	c.cacheMu.Unlock()
}

// projectURL is {base}/api/v4/projects/{url-escaped project path}. The path is
// escaped as ONE segment (group%2Fsub%2Fproject), which is how the GitLab API
// accepts a project path in place of the numeric id.
func projectURL(base, repo string) string {
	return base + "/api/v4/projects/" + url.PathEscape(repo)
}

type assetLinkJSON struct {
	Name           string `json:"name"`
	URL            string `json:"url"`
	DirectAssetURL string `json:"direct_asset_url"`
	LinkType       string `json:"link_type"`
}

type releaseJSON struct {
	TagName string `json:"tag_name"`
	Assets  struct {
		Links []assetLinkJSON `json:"links"`
	} `json:"assets"`
}

// get performs an authenticated GET of an API URL and decodes the JSON body into dst.
func (c *Client) get(ctx context.Context, rawURL, op string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fmt.Errorf("gitlab: build request to %s: %w", op, err)
	}
	req.Header.Set("Accept", "application/json")
	if token := c.currentToken(); token != "" {
		req.Header.Set("PRIVATE-TOKEN", token)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("gitlab: %s failed: %w", op, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
		return &StatusError{StatusCode: resp.StatusCode, Op: op}
	}
	if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
		return fmt.Errorf("gitlab: decode response of %s: %w", op, err)
	}
	return nil
}

// ListReleases fetches the releases of the project at repo (e.g. "group/project" or
// "group/sub/project"): GET {base}/api/v4/projects/{repo}/releases?per_page=100.
// GitLab returns the newest releases first; only the first page (100) is read,
// which is sufficient for tag selection. Results are cached for releasesTTL.
func (c *Client) ListReleases(ctx context.Context, repo string) ([]Release, error) {
	c.cacheMu.Lock()
	if e := c.releases[repo]; e != nil && !e.expired && c.clock().Sub(e.fetchedAt) < releasesTTL {
		out := cloneReleases(e.releases)
		c.cacheMu.Unlock()
		return out, nil
	}
	c.cacheMu.Unlock()

	token, base := c.currentToken(), c.baseURLOr()
	var raw []releaseJSON
	if err := c.get(ctx, projectURL(base, repo)+"/releases?per_page=100", "list releases for "+repo, &raw); err != nil {
		return nil, err
	}
	releases := make([]Release, 0, len(raw))
	for _, r := range raw {
		assets := make([]string, 0, len(r.Assets.Links))
		for _, l := range r.Assets.Links {
			assets = append(assets, l.Name)
		}
		releases = append(releases, Release{TagName: r.TagName, Assets: assets})
	}
	// Not cached across a token or instance change that happened while in flight.
	if c.currentToken() == token && c.baseURLOr() == base {
		c.storeReleases(repo, releases)
	}
	return cloneReleases(releases), nil
}

func (c *Client) storeReleases(key string, releases []Release) {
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
	c.releases[key] = &releaseCacheEntry{releases: cloneReleases(releases), fetchedAt: c.clock()}
}

func cloneReleases(in []Release) []Release {
	out := make([]Release, len(in))
	for i, r := range in {
		out[i] = Release{TagName: r.TagName, Assets: append([]string(nil), r.Assets...)}
	}
	return out
}

// ArtifactDownload resolves where and how to download the release asset named
// artifact for tag in the project at repo:
// GET {base}/api/v4/projects/{repo}/releases/{tag}, then the asset link whose name
// equals artifact (fallback: whose url path ends in /artifact). It returns the
// link's direct_asset_url (fallback: url). The PRIVATE-TOKEN header is returned
// only when a token is configured AND the download URL is on the GitLab instance
// itself (same scheme and host as the base URL) — a link to a foreign host never
// receives the token. The downloader also strips it on any cross-host redirect.
func (c *Client) ArtifactDownload(ctx context.Context, repo, tag, artifact string) (string, map[string]string, error) {
	base := c.baseURLOr()
	var rel releaseJSON
	op := fmt.Sprintf("get release %s of %s", tag, repo)
	if err := c.get(ctx, projectURL(base, repo)+"/releases/"+url.PathEscape(tag), op, &rel); err != nil {
		return "", nil, err
	}
	link, ok := pickAssetLink(rel.Assets.Links, artifact)
	if !ok {
		return "", nil, &assetNotFoundError{tag: tag, artifact: artifact}
	}
	dl := link.DirectAssetURL
	if dl == "" {
		dl = link.URL
	}
	if dl == "" {
		return "", nil, fmt.Errorf("gitlab: asset %s of release %s has no URL", artifact, tag)
	}
	target, err := url.Parse(dl)
	if err != nil || (target.Scheme != "https" && target.Scheme != "http") || target.Host == "" {
		return "", nil, fmt.Errorf("gitlab: asset %s of release %s has an invalid URL", artifact, tag)
	}
	var headers map[string]string
	if token := c.currentToken(); token != "" && sameOrigin(base, target) {
		headers = map[string]string{"PRIVATE-TOKEN": token}
	}
	return dl, headers, nil
}

// pickAssetLink returns the link named artifact, or failing that the link whose
// URL path's last element is artifact.
func pickAssetLink(links []assetLinkJSON, artifact string) (assetLinkJSON, bool) {
	for _, l := range links {
		if l.Name == artifact {
			return l, true
		}
	}
	for _, l := range links {
		if u, err := url.Parse(l.URL); err == nil && u.Path != "" && path.Base(u.Path) == artifact {
			return l, true
		}
	}
	return assetLinkJSON{}, false
}

// stripTokenOffOrigin keeps PRIVATE-TOKEN on an API redirect only while it stays on
// the scheme and host the request started on (net/http forwards custom headers to
// any host).
func stripTokenOffOrigin(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("gitlab: too many redirects")
	}
	if o := via[0].URL; !strings.EqualFold(o.Scheme, req.URL.Scheme) || !strings.EqualFold(o.Host, req.URL.Host) {
		req.Header.Del("PRIVATE-TOKEN")
	}
	return nil
}

// sameOrigin reports whether target has the scheme and host of base.
func sameOrigin(base string, target *url.URL) bool {
	b, err := url.Parse(base)
	if err != nil {
		return false
	}
	return strings.EqualFold(b.Scheme, target.Scheme) && strings.EqualFold(b.Host, target.Host)
}
