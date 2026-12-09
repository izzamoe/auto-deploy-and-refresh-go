package admin

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/izzamoe/auto-deploy/internal/github"
	"github.com/izzamoe/auto-deploy/internal/gitlab"
	"github.com/izzamoe/auto-deploy/internal/store"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
)

// releasesErrorMessage turns a ListReleases failure into a safe, actionable
// message for the admin UI. It surfaces GitHub's HTTP status code (which never
// contains the token) so a 401/403/404 — typically a token that lacks access
// to a private repo — is distinguishable from other failures. It never echoes
// err.Error() for non-status errors, which could carry request details.
func releasesErrorMessage(err error) string {
	var statusErr *github.StatusError
	if !errors.As(err, &statusErr) {
		return "Failed to fetch releases from GitHub"
	}
	switch statusErr.StatusCode {
	case 401:
		return "GitHub returned 401 (unauthorized): the configured token is missing or invalid."
	case 403:
		return "GitHub returned 403 (forbidden): the token is rate-limited or lacks the required scope."
	case 404:
		return "GitHub returned 404: the repo was not found, or it is private and the token cannot access it. " +
			"Give the token repo access — classic PAT needs the 'repo' scope, fine-grained PAT needs Contents: Read on this repo."
	default:
		return fmt.Sprintf("GitHub returned status %d while fetching releases.", statusErr.StatusCode)
	}
}

// gitlabReleasesErrorMessage is releasesErrorMessage for a GitLab app: the same
// safety rules (status code only, never err.Error()), with GitLab's own hints.
func gitlabReleasesErrorMessage(err error) string {
	var statusErr *gitlab.StatusError
	if !errors.As(err, &statusErr) {
		return "Failed to fetch releases from GitLab"
	}
	switch statusErr.StatusCode {
	case 401:
		return "GitLab returned 401 (unauthorized): the configured GitLab token is missing, invalid or expired."
	case 403:
		return "GitLab returned 403 (forbidden): the GitLab token lacks the read_api scope or access to this project."
	case 404:
		return "GitLab returned 404: the project was not found, or it is private and the GitLab token cannot access it. " +
			"Check the project path (group/project) and the GitLab base URL, and give the token the read_api scope with at least Reporter access to the project."
	default:
		return fmt.Sprintf("GitLab returned status %d while fetching releases.", statusErr.StatusCode)
	}
}

// releaseLister is the minimal surface ReleasesHandler needs from a GitHub
// releases client. Defined here (rather than depending on *github.Client
// directly) so tests can inject a fake without hitting the network.
type releaseLister interface {
	ListReleases(ctx context.Context, owner, repo string) ([]github.Release, error)
}

// gitlabReleaseLister is the same surface for a GitLab releases client
// (*gitlab.Client); repo is the full project path.
type gitlabReleaseLister interface {
	ListReleases(ctx context.Context, repo string) ([]gitlab.Release, error)
}

// ReleasesHandler serves the list of release tags available for an app's
// configured repo on its provider (GitHub or GitLab), filtered to releases that
// actually contain the app's expected artifact.
type ReleasesHandler struct {
	store  *store.AppStore
	lister releaseLister
	// gitlab lists releases of apps whose provider is gitlab; nil = not configured.
	gitlab gitlabReleaseLister
	// queue tells whether an app has a job newer than the last one this handler saw: then
	// the cached release list of its repo is expired (specs/002 FR-010).
	queue   *store.DeployQueue
	seenMu  sync.Mutex
	seenJob map[string]string // appID -> newest job id when its releases were last served
}

// releaseExpirer is implemented by a lister with a cache (*github.Client).
type releaseExpirer interface {
	ExpireReleases(owner, repo string)
}

// gitlabReleaseExpirer is implemented by *gitlab.Client.
type gitlabReleaseExpirer interface {
	ExpireReleases(repo string)
}

// SetDeployQueue lets the handler expire the cached releases of an app's repo once a new
// job of the app was created (a new release is the usual reason for one).
func (h *ReleasesHandler) SetDeployQueue(q *store.DeployQueue) {
	h.seenMu.Lock()
	h.queue = q
	h.seenMu.Unlock()
}

// expireIfNewJob calls expire (which expires the cached release list of the app's
// repo) when the app got a job since the previous request for its releases.
func (h *ReleasesHandler) expireIfNewJob(appID string, expire func()) {
	if expire == nil {
		return
	}
	h.seenMu.Lock()
	q := h.queue
	h.seenMu.Unlock()
	if q == nil {
		return
	}
	jobs, err := q.ListHistoryPaged(appID, 1, 0)
	if err != nil || len(jobs) == 0 {
		return
	}
	newest := jobs[0].ID
	h.seenMu.Lock()
	if h.seenJob == nil {
		h.seenJob = map[string]string{}
	}
	prev, seen := h.seenJob[appID]
	h.seenJob[appID] = newest
	h.seenMu.Unlock()
	if !seen || prev != newest {
		expire()
	}
}

// NewReleasesHandler creates the handler with the GitHub lister and the GitLab
// lister (nil when GitLab is not wired; a GitLab app then gets a 502 naming GitLab).
func NewReleasesHandler(store *store.AppStore, lister releaseLister, gitlabLister gitlabReleaseLister) *ReleasesHandler {
	return &ReleasesHandler{store: store, lister: lister, gitlab: gitlabLister}
}

// ListAppReleasesHertz handles GET /admin/api/apps/:id/releases.
func (h *ReleasesHandler) ListAppReleasesHertz(ctx context.Context, c *app.RequestContext) {
	id := c.Param("id")
	appRecord, err := h.store.Get(id)
	if err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusNotFound, "App not found")
		return
	}

	if store.NormalizeProvider(appRecord.Provider) == store.ProviderGitLab {
		h.listGitLabReleases(ctx, c, appRecord)
		return
	}

	owner, repo, ok := strings.Cut(appRecord.GithubRepo, "/")
	if !ok {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "App has an invalid GitHub repo configuration")
		return
	}

	var expire func()
	if exp, ok := h.lister.(releaseExpirer); ok {
		expire = func() { exp.ExpireReleases(owner, repo) }
	}
	h.expireIfNewJob(appRecord.ID, expire)
	releases, err := h.lister.ListReleases(ctx, owner, repo)
	if err != nil {
		// Deliberately do not include err.Error() in the response: it may
		// echo request details, and must never leak the GitHub token. We do
		// surface GitHub's HTTP status code (safe — it never contains the
		// token) plus an actionable hint, so operators can tell a token /
		// scope problem apart from a plain "no matching releases" result.
		writeAdminAPIErrorHertz(c, consts.StatusBadGateway, releasesErrorMessage(err))
		return
	}

	matching := github.FilterReleasesWithAsset(releases, appRecord.ArtifactName)
	tags := make([]string, 0, len(matching))
	for _, r := range matching {
		tags = append(tags, r.TagName)
	}

	c.JSON(consts.StatusOK, map[string]any{"releases": tags})
}

// listGitLabReleases answers the releases request of a GitLab app.
func (h *ReleasesHandler) listGitLabReleases(ctx context.Context, c *app.RequestContext, appRecord *store.App) {
	if h.gitlab == nil {
		writeAdminAPIErrorHertz(c, consts.StatusBadGateway, "GitLab is not configured on this server")
		return
	}
	repo := appRecord.GithubRepo
	var expire func()
	if exp, ok := h.gitlab.(gitlabReleaseExpirer); ok {
		expire = func() { exp.ExpireReleases(repo) }
	}
	h.expireIfNewJob(appRecord.ID, expire)
	releases, err := h.gitlab.ListReleases(ctx, repo)
	if err != nil {
		// Never err.Error(): only the status code and a GitLab-specific hint.
		writeAdminAPIErrorHertz(c, consts.StatusBadGateway, gitlabReleasesErrorMessage(err))
		return
	}
	tags := make([]string, 0, len(releases))
	for _, r := range releases {
		if slices.Contains(r.Assets, appRecord.ArtifactName) {
			tags = append(tags, r.TagName)
		}
	}
	c.JSON(consts.StatusOK, map[string]any{"releases": tags})
}

// RegisterReleasesRoutesHertz registers GET /admin/api/apps/:id/releases
// under the given auth middleware.
func RegisterReleasesRoutesHertz(h *server.Hertz, handler *ReleasesHandler, auth app.HandlerFunc) {
	api := h.Group("/admin/api/v1", auth)
	api.GET("/apps/:id/releases", handler.ListAppReleasesHertz)
}
