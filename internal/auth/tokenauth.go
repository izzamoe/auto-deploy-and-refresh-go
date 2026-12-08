package auth

import (
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// TokenResult is the outcome of TokenAuthenticator.Authenticate.
type TokenResult int

// Token authentication outcomes.
const (
	TokenOK TokenResult = iota
	TokenInvalid
	TokenExpired
)

// TokenAuthenticator resolves an API token to its owner. The admin middleware uses it, and so
// does the /mcp endpoint (003 G), which accepts a Bearer token only: one check, one meaning of
// "a valid token".
type TokenAuthenticator struct {
	tokens TokenSource
	users  UserSource
	now    func() time.Time

	usedMu   sync.Mutex
	tokenUse map[string]time.Time
}

// NewTokenAuthenticator builds the authenticator; now nil = time.Now.
func NewTokenAuthenticator(tokens TokenSource, users UserSource, now func() time.Time) *TokenAuthenticator {
	if now == nil {
		now = time.Now
	}
	return &TokenAuthenticator{tokens: tokens, users: users, now: now, tokenUse: map[string]time.Time{}}
}

// Authenticate resolves an API token to its owner. Anything that does not look like a token (an
// admin password sent as Basic, for one) fails without touching the database. A lookup or
// user-load error fails closed.
func (a *TokenAuthenticator) Authenticate(token string) (Principal, TokenResult) {
	if !strings.HasPrefix(token, TokenPrefix) || a.tokens == nil || a.users == nil {
		return Principal{}, TokenInvalid
	}
	tok, err := a.tokens.FindActiveByHash(HashToken(token))
	if err != nil {
		if errors.Is(err, store.ErrAPITokenExpired) {
			return Principal{}, TokenExpired
		}
		if !errors.Is(err, store.ErrAPITokenNotFound) {
			slog.Error("auth: api token lookup failed; denying request", "err", err)
		}
		return Principal{}, TokenInvalid
	}
	if tok.Expired(a.now()) {
		return Principal{}, TokenExpired
	}
	user, err := a.users.GetByID(tok.UserID)
	if err != nil {
		if !errors.Is(err, store.ErrAdminUserNotFound) {
			slog.Error("auth: token owner lookup failed; denying request", "err", err)
		}
		return Principal{}, TokenInvalid
	}
	a.markUsed(tok.ID)
	kind := tok.Kind
	if kind != store.TokenKindScoped {
		kind = store.TokenKindLegacyFull
	}
	return Principal{
		Kind: KindToken, UserID: user.ID, Username: user.Username, MustChangePassword: user.MustChangePassword,
		TokenID: tok.ID, TokenKind: kind, TokenName: tok.Name, Scopes: tok.Scopes, AppIDs: tok.AppIDs, TokenExpiresAt: tok.ExpiresAt,
	}, TokenOK
}

// markUsed records last_used_at at most once a minute per token.
func (a *TokenAuthenticator) markUsed(id string) {
	now := a.now()
	a.usedMu.Lock()
	last, seen := a.tokenUse[id]
	if seen && now.Sub(last) < touchInterval {
		a.usedMu.Unlock()
		return
	}
	a.tokenUse[id] = now
	a.usedMu.Unlock()
	if err := a.tokens.MarkUsed(id, now.UTC()); err != nil {
		slog.Warn("auth: token last_used update failed", "err", err)
	}
}

// SameOrigin reports whether the Origin header of the request is the origin of the server
// itself (the host the request was sent to; the scheme only when X-Forwarded-Proto comes from a
// trusted proxy). The caller decides what an absent header means.
func SameOrigin(c *app.RequestContext, ips *ClientIPResolver) bool {
	trusted := ips != nil && hasHeader(c, "X-Forwarded-Proto") && ips.TrustsRemote(c.RemoteAddr())
	return originMatches(c, trusted)
}
