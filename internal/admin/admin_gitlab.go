package admin

import (
	"context"
	"net/url"
	"strings"
	"sync"

	"github.com/izzamoe/auto-deploy/internal/events"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/store"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
)

// gitlabClientConfigurer is the surface GitLabConfigHandler needs from the live
// GitLab client (*gitlab.Client); a small interface so tests can fake it.
type gitlabClientConfigurer interface {
	SetToken(token string)
	SetBaseURL(baseURL string)
}

// GitLabConfigHandler serves the admin API for the GitLab instance base URL and
// access token used by the GitLab Releases API (specs/003). It mirrors
// GitHubConfigHandler: the settings are persisted in the database, the environment
// (GITLAB_TOKEN, GITLAB_BASE_URL) is the fallback when nothing is stored, and every
// change is applied to the live client at once. The token is never returned.
type GitLabConfigHandler struct {
	store      *store.GitLabConfigStore
	client     gitlabClientConfigurer
	envToken   string
	envBaseURL string

	mu sync.Mutex
	eventPublisher
}

// NewGitLabConfigHandler creates a handler bound to cfgStore and client. envToken
// and envBaseURL come from GITLAB_TOKEN and GITLAB_BASE_URL.
func NewGitLabConfigHandler(cfgStore *store.GitLabConfigStore, client gitlabClientConfigurer, envToken, envBaseURL string) *GitLabConfigHandler {
	return &GitLabConfigHandler{store: cfgStore, client: client, envToken: envToken, envBaseURL: envBaseURL}
}

// Reload loads the stored settings and applies them (or the env fallbacks) to the
// live client. Call once at startup.
func (h *GitLabConfigHandler) Reload() error {
	cfg, err := h.store.Get()
	if err != nil {
		return err
	}
	h.apply(*cfg)
	return nil
}

func (h *GitLabConfigHandler) effective(cfg store.GitLabConfig) (baseURL, token string) {
	baseURL, token = cfg.BaseURL, cfg.Token
	if baseURL == "" {
		baseURL = h.envBaseURL
	}
	if baseURL == "" {
		baseURL = store.DefaultGitLabBaseURL
	}
	if token == "" {
		token = h.envToken
	}
	return strings.TrimRight(baseURL, "/"), token
}

func (h *GitLabConfigHandler) apply(cfg store.GitLabConfig) {
	h.mu.Lock()
	defer h.mu.Unlock()
	baseURL, token := h.effective(cfg)
	h.client.SetBaseURL(baseURL)
	h.client.SetToken(token)
}

// gitlabConfigResponse never carries the token, masked or not.
type gitlabConfigResponse struct {
	BaseURL  string `json:"baseUrl"`
	TokenSet bool   `json:"tokenSet"`
	// TokenSource is "database", "environment" or "none".
	TokenSource string `json:"tokenSource"`
}

func (h *GitLabConfigHandler) responseFor(cfg store.GitLabConfig) gitlabConfigResponse {
	baseURL, token := h.effective(cfg)
	return gitlabConfigResponse{BaseURL: baseURL, TokenSet: token != "", TokenSource: tokenSource(cfg.Token, h.envToken)}
}

type gitlabConfigRequest struct {
	// BaseURL: blank keeps the stored value.
	BaseURL string `json:"baseUrl"`
	// Token: blank keeps the stored token.
	Token string `json:"token"`
	// ClearToken removes the stored token; GITLAB_TOKEN, if set, applies again.
	ClearToken bool `json:"clearToken"`
}

// validateGitLabBaseURL accepts an absolute http(s) URL with a host and no
// credentials, query or fragment (it is the prefix of every API URL).
func validateGitLabBaseURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http"
}

// GetGitLabConfigHertz handles GET /admin/api/v1/settings/gitlab.
func (h *GitLabConfigHandler) GetGitLabConfigHertz(ctx context.Context, c *app.RequestContext) {
	cfg, err := h.store.Get()
	if err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to load GitLab config")
		return
	}
	c.JSON(consts.StatusOK, h.responseFor(*cfg))
}

// SaveGitLabConfigHertz handles PUT /admin/api/v1/settings/gitlab.
func (h *GitLabConfigHandler) SaveGitLabConfigHertz(ctx context.Context, c *app.RequestContext) {
	if !requireAdminAPIJSONRequestHertz(c) {
		return
	}
	var body gitlabConfigRequest
	if !decodeAdminAPIJSONHertz(c, &body) {
		return
	}
	current, err := h.store.Get()
	if err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to load GitLab config")
		return
	}

	next := *current
	if base := strings.TrimRight(strings.TrimSpace(body.BaseURL), "/"); base != "" {
		if !validateGitLabBaseURL(base) {
			writeAdminAPIFieldErrorsHertz(c, []httpx.FieldError{{Field: "baseUrl", Code: httpx.CodeValidationFailed,
				Message: "GitLab base URL must be an absolute http(s) URL such as https://gitlab.com"}})
			return
		}
		next.BaseURL = base
	}
	if token := strings.TrimSpace(body.Token); token != "" {
		next.Token = token
	}
	if body.ClearToken {
		next.Token = ""
	}

	if err := h.store.Save(next); err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to save GitLab config")
		return
	}
	h.apply(next)
	// Other tabs refetch the section; the token is never sent (FR-005).
	h.publish(c, events.SettingsChanged(events.SectionGitLab))

	resp := h.responseFor(next)
	c.JSON(consts.StatusOK, map[string]any{
		"status": "updated", "baseUrl": resp.BaseURL, "tokenSet": resp.TokenSet, "tokenSource": resp.TokenSource,
	})
}

// RegisterGitLabRoutesHertz registers the GitLab settings admin API routes. Like the
// GitHub ones it must be registered before RegisterAdminAPIRoutesHertz, whose
// /admin/api/*path catch-all would otherwise shadow them.
func RegisterGitLabRoutesHertz(h *server.Hertz, handler *GitLabConfigHandler, auth app.HandlerFunc) {
	api := h.Group("/admin/api/v1", auth)
	api.GET("/settings/gitlab", handler.GetGitLabConfigHertz)
	api.PUT("/settings/gitlab", handler.SaveGitLabConfigHertz)
}
