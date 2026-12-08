package admin

import (
	"context"
	"errors"
	"net"
	"strings"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
)

// ContextHandler serves the agent context and the app context (003 G, FR-038):
// GET /admin/api/v1/context (any valid credential) and GET /admin/api/v1/apps/{appId}/context
// (apps:read). The data comes from ops.Context; the handler only reads the grant of the
// principal and writes the answer.
type ContextHandler struct {
	ops *ops.Context
	// trustsProxy says whether X-Forwarded-Proto of the connection is believed (the same
	// rule as the session cookie); nil = never.
	trustsProxy func(remote net.Addr) bool
}

// NewContextHandler builds the handler.
func NewContextHandler(c *ops.Context) *ContextHandler { return &ContextHandler{ops: c} }

// SetTrustsProxy gives the handler the trusted-proxy rule used to read the request scheme.
func (h *ContextHandler) SetTrustsProxy(fn func(remote net.Addr) bool) { h.trustsProxy = fn }

// grantOf is the grant a principal holds. A session and a legacy_full token reach every
// app and are reported as legacy_full (the contract's TokenKind has no "session").
func grantOf(p auth.Principal, ok bool) ops.Grant {
	if !ok {
		return ops.Grant{Kind: store.TokenKindLegacyFull, AppIDs: []string{"*"}}
	}
	if p.IsScoped() {
		return ops.Grant{TokenID: p.TokenID, TokenName: p.TokenName, TokenPrefix: "", Kind: store.TokenKindScoped,
			Scopes: p.Scopes, AppIDs: p.AppIDs, ExpiresAt: p.TokenExpiresAt}
	}
	g := ops.Grant{Kind: store.TokenKindLegacyFull, Scopes: auth.AllScopes(), AppIDs: []string{"*"}}
	if p.Kind == auth.KindToken {
		g.TokenID, g.TokenName, g.ExpiresAt = p.TokenID, p.TokenName, p.TokenExpiresAt
	}
	return g
}

// requestBase is scheme://host of the request, for the webhook URL.
func (h *ContextHandler) requestBase(c *app.RequestContext) string {
	return requestOrigin(c, h.trustsProxy)
}

// requestOrigin is scheme://host of the request; X-Forwarded-Proto is believed only when the
// peer is a trusted proxy (trusts; nil = never). Empty when the request has no host.
func requestOrigin(c *app.RequestContext, trusts func(remote net.Addr) bool) string {
	scheme := string(c.URI().Scheme())
	if proto := string(c.GetHeader("X-Forwarded-Proto")); proto != "" && trusts != nil && trusts(c.RemoteAddr()) {
		scheme = strings.ToLower(proto)
	}
	host := string(c.Host())
	if host == "" {
		return ""
	}
	if scheme == "" {
		scheme = "http"
	}
	return scheme + "://" + host
}

func detailedRequested(c *app.RequestContext) bool { return string(c.Query("detail")) == "detailed" }

// GetAgentContextHertz handles GET /admin/api/v1/context.
func (h *ContextHandler) GetAgentContextHertz(ctx context.Context, c *app.RequestContext) {
	p, ok := auth.PrincipalFrom(c)
	g := grantOf(p, ok)
	// listenExposure is for the owner: a scoped token never learns how the server is bound.
	detailed := detailedRequested(c) && g.Kind != store.TokenKindScoped
	out, err := h.ops.Agent(g, detailed)
	if err != nil {
		logHandlerError(c, "agent context failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to load the context")
		return
	}
	c.JSON(consts.StatusOK, out)
}

// GetAppContextHertz handles GET /admin/api/v1/apps/{appId}/context.
func (h *ContextHandler) GetAppContextHertz(ctx context.Context, c *app.RequestContext) {
	p, ok := auth.PrincipalFrom(c)
	g := grantOf(p, ok)
	caller := ops.Caller{Scoped: g.Kind == store.TokenKindScoped, BaseURL: h.requestBase(c)}
	out, err := h.ops.AppFor(ctx, g, c.Param("id"), caller, detailedRequested(c))
	switch {
	case errors.Is(err, ops.ErrNotFound):
		writeAdminAPIErrorHertz(c, consts.StatusNotFound, "App not found")
	case err != nil:
		logHandlerError(c, "app context failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to load the app context")
	default:
		c.JSON(consts.StatusOK, out)
	}
}

// RegisterContextRoutesHertz mounts the context routes behind the auth middleware.
func RegisterContextRoutesHertz(h *server.Hertz, handler *ContextHandler, auth app.HandlerFunc) {
	api := h.Group("/admin/api/v1", auth)
	api.GET("/context", handler.GetAgentContextHertz)
	api.GET("/apps/:id/context", handler.GetAppContextHertz)
}
