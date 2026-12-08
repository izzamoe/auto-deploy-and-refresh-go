package mcp

import (
	"mime"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/izzamoe/auto-deploy/internal/auth"
)

// bearerChallenge is the WWW-Authenticate value of a missing, invalid or expired token
// (contracts/mcp-tools.md §1: AU10, AU13).
const bearerChallenge = `Bearer error="invalid_token"`

// queryTokenNames are the query parameters a client might put a credential in. A token in a URL
// lands in access logs and browser history (AU8), so the request is refused, whichever name it
// uses; so is any value that looks like an API token.
var queryTokenNames = map[string]bool{
	"access_token": true, "token": true, "api_key": true, "apikey": true, "authorization": true, "bearer": true,
}

// tokenInQuery reports whether the request URL carries a credential.
func tokenInQuery(c *app.RequestContext) bool {
	found := false
	c.QueryArgs().VisitAll(func(k, v []byte) {
		if queryTokenNames[strings.ToLower(string(k))] || strings.Contains(string(v), auth.TokenPrefix) {
			found = true
		}
	})
	return found
}

// bearerToken returns the token of an `Authorization: Bearer` header; ok=false when the header
// is absent, another scheme, or empty. Cookies are never looked at: /mcp has no session.
func bearerToken(c *app.RequestContext) (string, bool) {
	scheme, value, found := strings.Cut(strings.TrimSpace(string(c.GetHeader("Authorization"))), " ")
	value = strings.TrimSpace(value)
	if !found || !strings.EqualFold(scheme, "Bearer") || value == "" {
		return "", false
	}
	return value, true
}

// authenticate resolves the caller or writes the refusal. A scoped token only (Q7: legacy_full
// is refused, 403). Failed token guesses count per client IP in the limiter the admin API
// shares; a VALID token is still served from a blocked IP (FR-066), only failures are counted.
func (s *Server) authenticate(c *app.RequestContext) (auth.Principal, bool) {
	token, ok := bearerToken(c)
	if !ok {
		s.unauthorized(c, "A Bearer API token is required in the Authorization header")
		return auth.Principal{}, false
	}
	p, res := s.cfg.Auth.Authenticate(token)
	if res != auth.TokenOK {
		if s.cfg.FailureLimiter != nil {
			ip := s.cfg.ClientIPs.FromContext(c)
			if blocked, retry := s.cfg.FailureLimiter.Blocked(ip); blocked {
				s.rateLimited(c, retry)
				return auth.Principal{}, false
			}
			s.cfg.FailureLimiter.Add(ip)
		}
		if res == auth.TokenExpired {
			s.unauthorized(c, "API token expired")
		} else {
			s.unauthorized(c, "Invalid API token")
		}
		return auth.Principal{}, false
	}
	if p.MustChangePassword {
		writeError(c, 403, nil, codeForbidden, "Password change required", map[string]any{"code": "password_change_required"})
		return auth.Principal{}, false
	}
	if !p.IsScoped() {
		writeError(c, 403, nil, codeForbidden, "This endpoint needs a scoped API token; use a scoped token", map[string]any{"code": "insufficient_scope"})
		return auth.Principal{}, false
	}
	return p, true
}

func (s *Server) unauthorized(c *app.RequestContext, msg string) {
	c.Header("WWW-Authenticate", bearerChallenge)
	writeError(c, 401, nil, codeUnauthorized, msg, map[string]any{"code": "unauthorized"})
}

func (s *Server) rateLimited(c *app.RequestContext, retry time.Duration) {
	secs := int(retry.Round(time.Second) / time.Second)
	if secs < 1 {
		secs = 1
	}
	c.Header("Retry-After", strconv.Itoa(secs))
	writeError(c, 429, nil, codeRateLimited, "Too many requests; try again later", map[string]any{"code": "rate_limited"})
}

// acceptsJSON reports whether an Accept header lets the server answer with one JSON object.
func acceptsJSON(accept string) bool {
	for _, part := range strings.Split(accept, ",") {
		mt, _, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		if mt == "application/json" || mt == "application/*" || mt == "*/*" {
			return true
		}
	}
	return false
}

// isJSONContentType reports whether a Content-Type header is application/json.
func isJSONContentType(v string) bool {
	mt, _, err := mime.ParseMediaType(v)
	return err == nil && mt == "application/json"
}
