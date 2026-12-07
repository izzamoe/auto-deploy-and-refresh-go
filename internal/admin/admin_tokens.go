package admin

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/events"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/store"
)

const maxTokenNameLen = 64

// Expiry of a scoped token in days (FR-006): default 30, 1..90.
const (
	defaultTokenExpiryDays = 30
	maxTokenExpiryDays     = 90
)

// TokensHandler serves the API-token endpoints (FR-014). They require a session
// cookie: the middleware refuses API tokens on /tokens (Q-6).
type TokensHandler struct {
	tokens *store.APITokenStore
	eventPublisher

	// legacyCreate: POST /tokens without scopes creates a legacy_full token
	// (LEGACY_TOKEN_CREATE, default true in this release; HANDOFF §6b.3). appExists
	// validates appIds of a scoped token; nil accepts only "*".
	legacyCreate bool
	appExists    func(appID string) bool
	now          func() time.Time

	// subs receive a signal when a token is revoked: the event sockets opened with a token
	// re-check it at once and close 4401 (T089 CR-4).
	subMu sync.Mutex
	subs  map[chan struct{}]struct{}
}

// errTokenGone is the outcome of RecheckToken for a token that was revoked or removed.
var errTokenGone = errors.New("api token revoked or removed")

// RecheckToken re-checks the API token of an open event socket (T089 CR-4): the user's
// token must still exist, not be revoked and (003 FR-008, NC-10) not be expired. A store
// error fails closed.
func (h *TokensHandler) RecheckToken(userID, tokenID string) error {
	list, err := h.tokens.List(userID)
	if err != nil {
		slog.Error("events: api token recheck failed; closing", "err", err)
		return err
	}
	for _, t := range list {
		if t.ID == tokenID && t.RevokedAt == nil && !t.Expired(time.Now()) {
			return nil
		}
	}
	return errTokenGone
}

// SubscribeTokens returns a channel that receives a (coalesced) signal whenever a token
// was revoked in this process; the returned func must be called when the holder is done.
func (h *TokensHandler) SubscribeTokens() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.subMu.Lock()
	if h.subs == nil {
		h.subs = make(map[chan struct{}]struct{})
	}
	h.subs[ch] = struct{}{}
	h.subMu.Unlock()
	return ch, func() {
		h.subMu.Lock()
		delete(h.subs, ch)
		h.subMu.Unlock()
	}
}

func (h *TokensHandler) notifyRevoked() {
	h.subMu.Lock()
	defer h.subMu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// NewTokensHandler builds the handler.
func NewTokensHandler(tokens *store.APITokenStore) *TokensHandler {
	return &TokensHandler{tokens: tokens, legacyCreate: true, now: time.Now}
}

// SetLegacyCreate sets whether POST /tokens without scopes still creates a legacy_full
// token (LEGACY_TOKEN_CREATE); false answers 400 scopes_required.
func (h *TokensHandler) SetLegacyCreate(on bool) { h.legacyCreate = on }

// SetAppLookup gives the handler the check that an app id exists (appIds of a scoped token).
func (h *TokensHandler) SetAppLookup(exists func(appID string) bool) { h.appExists = exists }

// apiTokenJSON is the contract schema ApiToken: no secret, ever.
type apiTokenJSON struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
	RevokedAt  *time.Time `json:"revokedAt"`
	// 003 (additive): the grant. legacy_full = every scope on every app, no expiry.
	Kind      string     `json:"kind"`
	Scopes    []string   `json:"scopes"`
	AppIDs    []string   `json:"appIds"`
	ExpiresAt *time.Time `json:"expiresAt"`
}

// apiTokenCreatedJSON is the contract schema ApiTokenCreated: the only response that
// ever carries the full token value.
type apiTokenCreatedJSON struct {
	apiTokenJSON
	Token string `json:"token"`
	// APIToken repeats the token row (ApiTokenCreatedV2 of 003); the flat fields above
	// stay for v1 clients.
	APIToken apiTokenJSON `json:"apiToken"`
}

func toTokenJSON(t store.APIToken) apiTokenJSON {
	out := apiTokenJSON{ID: t.ID, Name: t.Name, Prefix: t.Prefix, CreatedAt: t.CreatedAt.UTC(), LastUsedAt: t.LastUsedAt, RevokedAt: t.RevokedAt,
		Kind: t.Kind, Scopes: t.Scopes, AppIDs: t.AppIDs}
	if out.Kind == "" {
		out.Kind = store.TokenKindLegacyFull
	}
	if out.Scopes == nil {
		out.Scopes = []string{}
	}
	if out.AppIDs == nil {
		out.AppIDs = []string{"*"}
	}
	if t.ExpiresAt != nil {
		e := t.ExpiresAt.UTC()
		out.ExpiresAt = &e
	}
	return out
}

// tokenCreateRequest is ApiTokenCreateRequest (strict, R-B4). Scopes absent = a
// legacy_full token while LEGACY_TOKEN_CREATE allows it.
type tokenCreateRequest struct {
	Name          string    `json:"name"`
	Scopes        *[]string `json:"scopes"`
	AppIDs        *[]string `json:"appIds"`
	ExpiresInDays *int      `json:"expiresInDays"`
}

// validateGrant checks the scoped part of a create request and returns the normalized
// grant or the field errors.
func (h *TokensHandler) validateGrant(body tokenCreateRequest) (scopes, appIDs []string, days int, errs []httpx.FieldError) {
	bad := func(field, msg string) {
		errs = append(errs, httpx.FieldError{Field: field, Code: httpx.CodeValidationFailed, Message: msg})
	}
	seen := map[string]bool{}
	for _, s := range *body.Scopes {
		if !auth.ValidScope(s) || seen[s] {
			bad("scopes", "Scopes must be distinct values of: "+strings.Join(auth.AllScopes(), ", "))
			break
		}
		seen[s] = true
		scopes = append(scopes, s)
	}
	if len(*body.Scopes) == 0 {
		bad("scopes", "At least one scope is required")
	}
	switch {
	case body.AppIDs == nil || len(*body.AppIDs) == 0:
		bad("appIds", "At least one app id (or \"*\" for every app) is required")
	default:
		for _, id := range *body.AppIDs {
			if id == "*" {
				appIDs = []string{"*"}
				break
			}
			if h.appExists == nil || !h.appExists(id) {
				appIDs = nil
				bad("appIds", "Unknown app id")
				break
			}
			appIDs = append(appIDs, id)
		}
	}
	days = defaultTokenExpiryDays
	if body.ExpiresInDays != nil {
		days = *body.ExpiresInDays
		if days < 1 || days > maxTokenExpiryDays {
			bad("expiresInDays", "Expiry must be 1-90 days")
		}
	}
	return scopes, appIDs, days, errs
}

// ListHertz handles GET /tokens.
func (h *TokensHandler) ListHertz(ctx context.Context, c *app.RequestContext) {
	p, ok := tokenSessionPrincipal(c)
	if !ok {
		return
	}
	list, err := h.tokens.List(p.UserID)
	if err != nil {
		slog.Error("list api tokens failed", "err", err, "request_id", httpx.FromContext(c))
		httpx.WriteError(c, 500, httpx.CodeInternalError, "Failed to list tokens")
		return
	}
	out := make([]apiTokenJSON, 0, len(list))
	for _, t := range list {
		out = append(out, toTokenJSON(t))
	}
	c.JSON(200, map[string]any{"tokens": out})
}

// CreateHertz handles POST /tokens: the full value is returned once.
func (h *TokensHandler) CreateHertz(ctx context.Context, c *app.RequestContext) {
	p, ok := tokenSessionPrincipal(c)
	if !ok {
		return
	}
	var body tokenCreateRequest
	if err := httpx.DecodeStrict(c, &body); err != nil {
		httpx.WriteDecodeError(c, err)
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" || utf8.RuneCountInString(name) > maxTokenNameLen {
		httpx.WriteError(c, 400, httpx.CodeValidationFailed, "Validation failed",
			httpx.FieldError{Field: "name", Code: httpx.CodeValidationFailed, Message: "Name must be 1-64 characters"})
		return
	}
	now := h.now().UTC()
	row := store.APIToken{UserID: p.UserID, Name: name, CreatedAt: now, Kind: store.TokenKindLegacyFull}
	if body.Scopes == nil {
		// HANDOFF §6b.3: without scopes a legacy_full token (v1.18.0 behaviour) while
		// LEGACY_TOKEN_CREATE is on; appIds/expiresInDays only make sense with scopes.
		if !h.legacyCreate || body.AppIDs != nil || body.ExpiresInDays != nil {
			httpx.WriteError(c, 400, httpx.CodeValidationFailed, "Validation failed",
				httpx.FieldError{Field: "scopes", Code: "scopes_required", Message: "A new API token needs scopes and app ids"})
			return
		}
	} else {
		scopes, appIDs, days, errs := h.validateGrant(body)
		if len(errs) > 0 {
			httpx.WriteError(c, 400, httpx.CodeValidationFailed, "Validation failed", errs...)
			return
		}
		exp := now.Add(time.Duration(days) * 24 * time.Hour)
		row.Kind, row.Scopes, row.AppIDs, row.ExpiresAt = store.TokenKindScoped, scopes, appIDs, &exp
	}

	full, hash, prefix, err := auth.GenerateToken()
	if err == nil {
		var id string
		if id, err = store.NewAPITokenID(); err == nil {
			row.ID, row.TokenHash, row.Prefix = id, hash, prefix
			if err = h.tokens.Create(&row); err == nil {
				auth.AuditRequest(c, auth.EventTokenCreated, p.UserID, "tokenId", id, "tokenName", name,
					"kind", row.Kind, "scopes", strings.Join(row.Scopes, ","), "appIds", strings.Join(row.AppIDs, ","))
				// Only this user's tabs, and never the token value (FR-005, FR-017).
				h.publish(c, events.AccountChanged(p.UserID, events.SectionTokens))
				created := toTokenJSON(row)
				c.JSON(201, apiTokenCreatedJSON{apiTokenJSON: created, Token: full, APIToken: created})
				return
			}
		}
	}
	slog.Error("create api token failed", "err", err, "request_id", httpx.FromContext(c))
	httpx.WriteError(c, 500, httpx.CodeInternalError, "Failed to create token")
}

// RevokeHertz handles DELETE /tokens/:id.
func (h *TokensHandler) RevokeHertz(ctx context.Context, c *app.RequestContext) {
	p, ok := tokenSessionPrincipal(c)
	if !ok {
		return
	}
	id := c.Param("id")
	if err := h.tokens.Revoke(p.UserID, id, time.Now().UTC()); err != nil {
		if errors.Is(err, store.ErrAPITokenNotFound) {
			httpx.WriteError(c, 404, httpx.CodeNotFound, "Token not found")
			return
		}
		slog.Error("revoke api token failed", "err", err, "request_id", httpx.FromContext(c))
		httpx.WriteError(c, 500, httpx.CodeInternalError, "Failed to revoke token")
		return
	}
	auth.AuditRequest(c, auth.EventTokenRevoked, p.UserID, "tokenId", id)
	h.notifyRevoked() // the token's event sockets close 4401 now (T089 CR-4)
	h.publish(c, events.AccountChanged(p.UserID, events.SectionTokens))
	c.Status(204)
}

// tokenSessionPrincipal returns the session principal of a token-management request.
// The middleware already refuses API tokens on these routes (tokenForbidden, scope
// registry SessionOnlyRoutes); this second check keeps the rule if a route is ever
// mounted without it (NC-07, FR-009).
func tokenSessionPrincipal(c *app.RequestContext) (auth.Principal, bool) {
	p, ok := auth.PrincipalFrom(c)
	if !ok {
		httpx.WriteError(c, 401, httpx.CodeSessionExpired, "Session expired or not signed in")
		return auth.Principal{}, false
	}
	if p.Kind != auth.KindSession {
		httpx.WriteError(c, 403, httpx.CodeForbidden, "API tokens cannot use this endpoint")
		return auth.Principal{}, false
	}
	return p, true
}

// RegisterTokenRoutesHertz mounts the token endpoints behind the auth middleware.
func RegisterTokenRoutesHertz(h *server.Hertz, handler *TokensHandler, auth app.HandlerFunc) {
	api := h.Group("/admin/api/v1", auth)
	api.GET("/tokens", handler.ListHertz)
	api.POST("/tokens", handler.CreateHertz)
	api.DELETE("/tokens/:id", handler.RevokeHertz)
}

// bindJSON decodes the request body into dst; on failure it writes the 400
// invalid_json error and returns false.
func bindJSON(c *app.RequestContext, dst any) bool {
	if err := c.BindJSON(dst); err != nil {
		httpx.WriteError(c, 400, httpx.CodeInvalidJSON, "Invalid JSON body")
		return false
	}
	return true
}
