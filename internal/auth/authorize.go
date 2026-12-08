package auth

import (
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// IsScoped reports whether the principal is a scoped API token (003). Sessions and
// legacy_full tokens are not restricted by scopes or apps (v1.18.0 behaviour, FR-007).
func (p Principal) IsScoped() bool {
	return p.Kind == KindToken && p.TokenKind == store.TokenKindScoped
}

// HasScope reports whether the principal may use scope s.
func (p Principal) HasScope(s string) bool {
	if !p.IsScoped() {
		return true
	}
	for _, v := range p.Scopes {
		if v == s {
			return true
		}
	}
	return false
}

// AllowsApp reports whether the principal may see or act on app appID (FR-004).
func (p Principal) AllowsApp(appID string) bool {
	if !p.IsScoped() {
		return true
	}
	for _, v := range p.AppIDs {
		if v == "*" || v == appID {
			return true
		}
	}
	return false
}

// AllApps reports whether the principal sees every app, so a handler needs no list
// filtering.
func (p Principal) AllApps() bool {
	if !p.IsScoped() {
		return true
	}
	for _, v := range p.AppIDs {
		if v == "*" {
			return true
		}
	}
	return false
}

// authorizeScoped enforces the scope registry for a scoped token (research R-C2), in
// this order: default deny for a route nobody classified, the class of the route, the
// scope, the app binding (404: the existence of another app is not revealed, FR-004),
// then the approval gate of dangerous actions (FR-031). It writes the error and aborts
// when the request is refused.
func (m *middleware) authorizeScoped(c *app.RequestContext, p Principal) bool {
	method, template := string(c.Method()), c.FullPath()
	class, ok := ClassifyRoute(method, template)
	if !ok {
		denyScope(c, nil)
		return false
	}
	switch class {
	case ClassPublic, ClassWebhookSecret:
		return true
	case ClassSessionOnly, ClassLegacyOnly:
		httpx.WriteError(c, 403, httpx.CodeForbidden, "Scoped API tokens cannot use this endpoint")
		c.Abort()
		return false
	}
	rs, _ := Lookup(method, template)
	if rs.Scope != ScopeAny && !p.HasScope(rs.Scope) {
		denyScope(c, []string{rs.Scope})
		return false
	}
	if rs.AppFrom != AppFromNone {
		appID, known := m.appOf(c, rs)
		if !known || !p.AllowsApp(appID) {
			httpx.WriteError(c, 404, httpx.CodeNotFound, "Not found")
			c.Abort()
			return false
		}
	}
	if dangerousRequest(c, rs) {
		if !p.HasScope(ScopeDangerous) {
			denyScope(c, []string{ScopeDangerous})
			return false
		}
		appID := ""
		if rs.AppFrom == AppFromPath {
			appID = c.Param(rs.Param)
		}
		httpx.WriteErrorWith(c, 403, httpx.CodeApprovalRequired, "This action needs owner approval. Create a proposal.",
			httpx.ErrorExtras{ProposeWith: ProposeWith(rs.ProposalAction, appID, nil)})
		c.Abort()
		return false
	}
	return true
}

// ProposeWith is the request a token makes instead of a dangerous call (contracts/proposals.md
// §5): POST /admin/api/v1/proposals with the action, the app and the params. params never
// carries a secret value (a variable's value is a placeholder). The reason is for the agent to
// fill in.
func ProposeWith(action, appID string, params map[string]any) map[string]any {
	if params == nil {
		params = map[string]any{}
	}
	body := map[string]any{"action": action, "params": params, "reason": "<why>"}
	if appID != "" {
		body["appId"] = appID
	}
	return map[string]any{"method": "POST", "path": v1 + "/proposals", "body": body}
}

// appOf returns the app a request acts on; known=false when it cannot be resolved
// (unknown job, no resolver), which a scoped token gets as 404.
func (m *middleware) appOf(c *app.RequestContext, rs RouteScope) (string, bool) {
	v := c.Param(rs.Param)
	if v == "" {
		return "", false
	}
	switch rs.AppFrom {
	case AppFromPath:
		return v, true
	case AppFromJob:
		if m.cfg.JobApp == nil {
			return "", false
		}
		return m.cfg.JobApp(v)
	}
	return "", false // AppFromProposal: phase 2
}

// dangerousRequest reports whether this request is a dangerous action of rs.
func dangerousRequest(c *app.RequestContext, rs RouteScope) bool {
	if rs.Dangerous {
		return true
	}
	if rs.DangerousParam == "" {
		return false
	}
	name, value, _ := strings.Cut(rs.DangerousParam, "=")
	return c.Param(name) == value
}

// sessionOnlyRoute reports whether the matched route is in SessionOnlyRoutes: no API token
// of any kind (legacy_full included) may use it (FR-009; the template-based form of
// tokenForbidden, so a new session-only route needs no path prefix rule).
func sessionOnlyRoute(c *app.RequestContext) bool {
	class, ok := ClassifyRoute(string(c.Method()), c.FullPath())
	return ok && class == ClassSessionOnly
}

// denyScope writes 403 insufficient_scope naming the scopes the route needs.
func denyScope(c *app.RequestContext, required []string) {
	httpx.WriteErrorWith(c, 403, httpx.CodeInsufficientScope, "The API token does not have the scope this endpoint needs",
		httpx.ErrorExtras{RequiredScopes: required})
	c.Abort()
}
