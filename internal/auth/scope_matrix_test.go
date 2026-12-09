package auth

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// Scope matrix (003 C, T024): token profile × every route of the scope registry →
// expected status/code. Probe handlers stand in for the real ones: this test is about
// the middleware decision (FR-003, FR-004, FR-008, FR-009, NFR-001, SC-003).

const (
	matrixAppA = "app-a"
	matrixAppB = "app-b"
	matrixJobA = "job-a" // belongs to app A
	matrixJobB = "job-b" // belongs to app B
)

type matrixToken struct {
	name    string
	kind    string
	scopes  []string
	apps    []string
	expired bool
	revoked bool
}

type matrixEnv struct {
	*testEnv
	h      *server.Hertz
	tokens map[string]string // profile name -> full token
}

func newMatrixEnv(t *testing.T, profiles []matrixToken) *matrixEnv {
	t.Helper()
	e := newTestEnv(t, false)
	h := server.New(server.WithDisablePrintRoute(true))
	h.Use(httpx.RequestID())
	mw := Middleware(MiddlewareConfig{
		Sessions:     e.mgr,
		Tokens:       e.be,
		TokenLimiter: NewWindow(TokenFailureMax, TokenFailureWindow, e.clk.Now),
		ClientIP:     NewClientIPResolver(nil),
		Now:          e.clk.Now,
		JobApp: func(jobID string) (string, bool) {
			switch jobID {
			case matrixJobA:
				return matrixAppA, true
			case matrixJobB:
				return matrixAppB, true
			}
			return "", false
		},
	})
	probe := func(ctx context.Context, c *app.RequestContext) { c.JSON(200, map[string]string{"ok": "1"}) }
	for key := range ScopeRegistry {
		method, path, _ := strings.Cut(key, " ")
		h.Handle(method, path, mw, probe)
	}
	for _, set := range []map[string]bool{SessionOnlyRoutes, LegacyOnlyRoutes} {
		for key := range set {
			method, path, _ := strings.Cut(key, " ")
			h.Handle(method, path, mw, probe)
		}
	}
	// A pre-v1 alias (runtime-generated in production) and a route nobody mapped.
	h.GET("/admin/api/apps", mw, probe)
	h.GET("/admin/api/v1/unmapped-new-route", mw, probe)

	me := &matrixEnv{testEnv: e, h: h, tokens: map[string]string{}}
	for i, p := range profiles {
		full, hash, prefix, err := GenerateToken()
		if err != nil {
			t.Fatal(err)
		}
		tok := &store.APIToken{ID: "tok-" + p.name, UserID: "u1", Name: p.name, TokenHash: hash, Prefix: prefix,
			CreatedAt: e.clk.Now(), Kind: p.kind, Scopes: p.scopes, AppIDs: p.apps}
		if p.kind == store.TokenKindScoped {
			exp := e.clk.Now().Add(24 * time.Hour)
			if p.expired {
				exp = e.clk.Now().Add(-time.Minute)
			}
			tok.ExpiresAt = &exp
		}
		if p.revoked {
			at := e.clk.Now()
			tok.RevokedAt = &at
		}
		e.be.mu.Lock()
		e.be.tokens[hash] = tok
		e.be.mu.Unlock()
		me.tokens[p.name] = full
		_ = i
	}
	return me
}

func (m *matrixEnv) call(method, path, token string) (int, string, []string) {
	hs := []ut.Header{{Key: "Authorization", Value: "Bearer " + token}}
	var body *ut.Body
	if method != "GET" && method != "HEAD" {
		hs = append(hs, ut.Header{Key: "Content-Type", Value: "application/json"})
		body = &ut.Body{Body: strings.NewReader("{}"), Len: 2}
	}
	r := ut.PerformRequest(m.h.Engine, method, path, body, hs...).Result()
	var e struct {
		Code           string   `json:"code"`
		RequiredScopes []string `json:"requiredScopes"`
	}
	_ = json.Unmarshal(r.Body(), &e)
	return r.StatusCode(), e.Code, e.RequiredScopes
}

// concretePath fills the template's parameters: the app parameter with appID, a job
// parameter with the job of that app, the service action with action.
func concretePath(template string, rs RouteScope, appID, action string) string {
	job := matrixJobA
	if appID == matrixAppB {
		job = matrixJobB
	}
	parts := strings.Split(template, "/")
	for i, s := range parts {
		if !strings.HasPrefix(s, ":") && !strings.HasPrefix(s, "*") {
			continue
		}
		name := strings.TrimLeft(s, ":*")
		switch {
		case name == "action":
			parts[i] = action
		case rs.AppFrom == AppFromJob && name == rs.Param:
			parts[i] = job
		case strings.HasPrefix(s, "*"):
			parts[i] = "x"
		default:
			parts[i] = appID
		}
	}
	return strings.Join(parts, "/")
}

func hasScope(scopes []string, s string) bool {
	for _, v := range scopes {
		if v == s {
			return true
		}
	}
	return false
}

// expected is the decision table of plan.md "Arsitektur" 2-3 for a scoped token.
func expected(p matrixToken, rs RouteScope, appID, action string) (int, string) {
	if p.kind != store.TokenKindScoped {
		return 200, ""
	}
	if rs.Scope != ScopeAny && !hasScope(p.scopes, rs.Scope) {
		return 403, httpx.CodeInsufficientScope
	}
	if rs.AppFrom == AppFromPath || rs.AppFrom == AppFromJob {
		if !hasScope(p.apps, "*") && !hasScope(p.apps, appID) {
			return 404, httpx.CodeNotFound
		}
	}
	dangerous := rs.Dangerous
	if rs.DangerousParam != "" {
		_, v, _ := strings.Cut(rs.DangerousParam, "=")
		dangerous = action == v
	}
	if dangerous {
		if !hasScope(p.scopes, ScopeDangerous) {
			return 403, httpx.CodeInsufficientScope
		}
		return 403, httpx.CodeApprovalRequired
	}
	return 200, ""
}

var matrixProfiles = []matrixToken{
	{name: "readA", kind: store.TokenKindScoped, scopes: []string{ScopeAppsRead}, apps: []string{matrixAppA}},
	{name: "deployA", kind: store.TokenKindScoped, scopes: []string{ScopeDeploy}, apps: []string{matrixAppA}},
	{name: "allStar", kind: store.TokenKindScoped, scopes: AllScopes(), apps: []string{"*"}},
	{name: "legacy", kind: store.TokenKindLegacyFull},
}

func TestScopeMatrix_RegistryRoutes(t *testing.T) {
	m := newMatrixEnv(t, matrixProfiles)
	keys := make([]string, 0, len(ScopeRegistry))
	for k := range ScopeRegistry {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	n := 0
	for _, p := range matrixProfiles {
		for _, key := range keys {
			rs := ScopeRegistry[key]
			method, template, _ := strings.Cut(key, " ")
			actions := []string{""}
			if strings.Contains(template, ":action") {
				actions = []string{"restart", "stop"}
			}
			for _, appID := range []string{matrixAppA, matrixAppB} {
				for _, action := range actions {
					path := concretePath(template, rs, appID, action)
					wantStatus, wantCode := expected(p, rs, appID, action)
					status, code, req := m.call(method, path, m.tokens[p.name])
					n++
					if status != wantStatus || code != wantCode {
						t.Errorf("%s %s %s: got %d %q, want %d %q", p.name, method, path, status, code, wantStatus, wantCode)
					}
					if wantCode == httpx.CodeInsufficientScope && len(req) == 0 {
						t.Errorf("%s %s %s: insufficient_scope without requiredScopes", p.name, method, path)
					}
				}
			}
		}
	}
	if n < 100 {
		t.Fatalf("only %d cases ran", n)
	}
}

// A job of app B through a route keyed by job id is 404 for a token of app A — the
// retry route takes a JOB id in :id (internal/admin/admin_api.go:1047).
func TestScopeMatrix_JobOfForeignAppIs404(t *testing.T) {
	m := newMatrixEnv(t, matrixProfiles)
	for _, path := range []string{
		"/admin/api/v1/history/" + matrixJobB + "/retry",
		"/admin/api/v1/jobs/" + matrixJobB + "/cancel",
	} {
		if status, code, _ := m.call("POST", path, m.tokens["deployA"]); status != 404 || code != httpx.CodeNotFound {
			t.Errorf("POST %s with app-A token: %d %q, want 404 not_found", path, status, code)
		}
	}
	// An unknown job is 404 as well (no enumeration difference).
	if status, _, _ := m.call("POST", "/admin/api/v1/jobs/nope/cancel", m.tokens["deployA"]); status != 404 {
		t.Errorf("unknown job: %d, want 404", status)
	}
}

// Sessions/account/tokens never accept any API token (FR-009); the system log, the
// pre-v1 aliases and routes outside the registry refuse scoped tokens (FR-071, R-C4,
// default deny) but keep working for legacy_full.
func TestScopeMatrix_ClassifiedRoutes(t *testing.T) {
	m := newMatrixEnv(t, matrixProfiles)
	for key := range SessionOnlyRoutes {
		method, path, _ := strings.Cut(key, " ")
		path = concretePath(path, RouteScope{}, matrixAppA, "")
		for _, p := range []string{"allStar", "legacy"} {
			if status, code, _ := m.call(method, path, m.tokens[p]); status != 403 || code != httpx.CodeForbidden {
				t.Errorf("%s %s %s: %d %q, want 403 forbidden", p, method, path, status, code)
			}
		}
	}
	legacyOnly := []string{"GET /admin/api/apps"} // a pre-v1 alias (classified by prefix)
	for key := range LegacyOnlyRoutes {
		legacyOnly = append(legacyOnly, key)
	}
	sort.Strings(legacyOnly)
	for _, key := range legacyOnly {
		method, path, _ := strings.Cut(key, " ")
		if status, code, _ := m.call(method, path, m.tokens["allStar"]); status != 403 || code != httpx.CodeForbidden {
			t.Errorf("scoped %s %s: %d %q, want 403 forbidden", method, path, status, code)
		}
		if status, _, _ := m.call(method, path, m.tokens["legacy"]); status != 200 {
			t.Errorf("legacy %s %s: %d, want 200", method, path, status)
		}
	}
	if status, code, _ := m.call("GET", "/admin/api/v1/unmapped-new-route", m.tokens["allStar"]); status != 403 || code != httpx.CodeInsufficientScope {
		t.Errorf("unmapped route with a scoped token: %d %q, want 403 insufficient_scope (default deny)", status, code)
	}
	if status, _, _ := m.call("GET", "/admin/api/v1/unmapped-new-route", m.tokens["legacy"]); status != 200 {
		t.Errorf("unmapped route with legacy_full: %d, want 200 (v1.18.0 behaviour)", status)
	}
}

func TestScopeMatrix_ExpiredAndRevoked(t *testing.T) {
	m := newMatrixEnv(t, []matrixToken{
		{name: "expired", kind: store.TokenKindScoped, scopes: AllScopes(), apps: []string{"*"}, expired: true},
		{name: "revoked", kind: store.TokenKindScoped, scopes: AllScopes(), apps: []string{"*"}, revoked: true},
	})
	if status, code, _ := m.call("GET", "/admin/api/v1/apps", m.tokens["expired"]); status != 401 || code != httpx.CodeTokenExpired {
		t.Errorf("expired token: %d %q, want 401 token_expired", status, code)
	}
	if status, code, _ := m.call("GET", "/admin/api/v1/apps", m.tokens["revoked"]); status != 401 || code != httpx.CodeUnauthorized {
		t.Errorf("revoked token: %d %q, want 401 unauthorized", status, code)
	}
}

// The principal carries the grant so handlers can filter lists (FR-004).
func TestScopeMatrix_PrincipalCarriesGrant(t *testing.T) {
	e := newTestEnv(t, false)
	h := server.New(server.WithDisablePrintRoute(true))
	mw := Middleware(MiddlewareConfig{Sessions: e.mgr, Tokens: e.be, ClientIP: NewClientIPResolver(nil), Now: e.clk.Now})
	var got Principal
	h.GET("/admin/api/v1/apps", mw, func(ctx context.Context, c *app.RequestContext) {
		got, _ = PrincipalFrom(c)
		c.Status(200)
	})
	full, hash, prefix, _ := GenerateToken()
	exp := e.clk.Now().Add(time.Hour)
	e.be.mu.Lock()
	e.be.tokens[hash] = &store.APIToken{ID: "t9", UserID: "u1", Name: "agent", TokenHash: hash, Prefix: prefix,
		Kind: store.TokenKindScoped, Scopes: []string{ScopeAppsRead}, AppIDs: []string{matrixAppA}, ExpiresAt: &exp}
	e.be.mu.Unlock()
	r := ut.PerformRequest(h.Engine, "GET", "/admin/api/v1/apps", nil, ut.Header{Key: "Authorization", Value: "Bearer " + full}).Result()
	if r.StatusCode() != 200 {
		t.Fatalf("status %d: %s", r.StatusCode(), r.Body())
	}
	if !got.IsScoped() || got.TokenName != "agent" || !got.AllowsApp(matrixAppA) || got.AllowsApp(matrixAppB) || !got.HasScope(ScopeAppsRead) || got.HasScope(ScopeDeploy) {
		t.Fatalf("principal = %+v", got)
	}
}
