package admin

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 T028 (FR-001, FR-002, FR-006, FR-007; HANDOFF §6b.3): POST /tokens with scopes
// creates a scoped token (closed scope enum, app ids that exist or "*", expiry 1..90
// days, default 30); without scopes it still creates a legacy_full token while
// LEGACY_TOKEN_CREATE is on (the default of this release), and answers 400
// scopes_required when it is off. The list shows kind/scopes/appIds/expiresAt.

func newTokenV2Env(t *testing.T, legacyCreate bool) (*tokenEnv, string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "t2.db"))
	mutevMust(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	queue, err := store.NewDeployQueue(db, 10)
	mutevMust(t, err)
	mutevMust(t, queue.Migrate())
	apps, err := store.NewAppStore(db)
	mutevMust(t, err)
	users, err := store.NewAdminUserStore(db)
	mutevMust(t, err)
	mutevMust(t, store.Migrate(db))
	sessions, err := store.NewAdminSessionStore(db)
	mutevMust(t, err)
	tokens, err := store.NewAPITokenStore(db)
	mutevMust(t, err)
	user, err := users.CreateUser("admin", "correct-horse-battery", false)
	mutevMust(t, err)
	mgr, err := auth.NewManager(auth.SessionConfig{Key: bytes.Repeat([]byte{0x28}, 32), Secure: true}, users, sessions)
	mutevMust(t, err)
	iss, err := mgr.Issue(user, "127.0.0.1", "test")
	mutevMust(t, err)
	a, err := apps.Create("alpha", "secret-alpha-0123456789abcdef", "/opt/alpha/alpha", "alpha.service", "owner/alpha", "alpha")
	mutevMust(t, err)

	handler := NewTokensHandler(tokens)
	handler.SetLegacyCreate(legacyCreate)
	handler.SetAppLookup(func(id string) bool { _, err := apps.Get(id); return err == nil })
	mw := auth.Middleware(auth.MiddlewareConfig{Sessions: mgr, Tokens: tokens, ClientIP: auth.NewClientIPResolver(nil)})
	h := server.New(server.WithDisablePrintRoute(true))
	h.Use(httpx.RequestID())
	RegisterTokenRoutesHertz(h, handler, mw)
	return &tokenEnv{h: h, cookie: mgr.CookieName() + "=" + iss.Token}, a.ID
}

type tokenV2Body struct {
	ID        string     `json:"id"`
	Token     string     `json:"token"`
	Kind      string     `json:"kind"`
	Scopes    []string   `json:"scopes"`
	AppIDs    []string   `json:"appIds"`
	ExpiresAt *time.Time `json:"expiresAt"`
	APIToken  *struct {
		ID   string `json:"id"`
		Kind string `json:"kind"`
	} `json:"apiToken"`
}

func TestCreateTokenV2_ScopedToken(t *testing.T) {
	e, appA := newTokenV2Env(t, true)
	st, raw := e.call("POST", "/admin/api/v1/tokens", e.cookieMutation(),
		`{"name":"agent","scopes":["apps:read","deploy"],"appIds":["`+appA+`"],"expiresInDays":7}`)
	if st != 201 {
		t.Fatalf("create scoped token: %d %s", st, raw)
	}
	var b tokenV2Body
	mutevMust(t, json.Unmarshal([]byte(raw), &b))
	if b.Kind != store.TokenKindScoped || strings.Join(b.Scopes, ",") != "apps:read,deploy" || strings.Join(b.AppIDs, ",") != appA {
		t.Errorf("grant = %+v", b)
	}
	if !strings.HasPrefix(b.Token, auth.TokenPrefix) || b.APIToken == nil || b.APIToken.ID != b.ID || b.APIToken.Kind != store.TokenKindScoped {
		t.Errorf("created body must carry the token once and apiToken (ApiTokenCreatedV2): %s", raw)
	}
	if b.ExpiresAt == nil || b.ExpiresAt.Sub(time.Now().Add(7*24*time.Hour)).Abs() > time.Minute {
		t.Errorf("expiresAt = %v, want now + 7 days", b.ExpiresAt)
	}
}

func TestCreateTokenV2_DefaultExpiry30Days(t *testing.T) {
	e, _ := newTokenV2Env(t, true)
	st, raw := e.call("POST", "/admin/api/v1/tokens", e.cookieMutation(), `{"name":"agent","scopes":["logs:read"],"appIds":["*"]}`)
	if st != 201 {
		t.Fatalf("create: %d %s", st, raw)
	}
	var b tokenV2Body
	mutevMust(t, json.Unmarshal([]byte(raw), &b))
	if b.ExpiresAt == nil || b.ExpiresAt.Sub(time.Now().Add(30*24*time.Hour)).Abs() > time.Minute || strings.Join(b.AppIDs, ",") != "*" {
		t.Errorf("default expiry / all apps: %s", raw)
	}
}

func TestCreateTokenV2_Validation(t *testing.T) {
	e, appA := newTokenV2Env(t, true)
	cases := map[string]struct{ body, field string }{
		"unknown scope":        {`{"name":"a","scopes":["root"],"appIds":["*"]}`, "scopes"},
		"empty scopes":         {`{"name":"a","scopes":[],"appIds":["*"]}`, "scopes"},
		"duplicate scope":      {`{"name":"a","scopes":["deploy","deploy"],"appIds":["*"]}`, "scopes"},
		"missing appIds":       {`{"name":"a","scopes":["deploy"]}`, "appIds"},
		"unknown app":          {`{"name":"a","scopes":["deploy"],"appIds":["` + appA + `","nope"]}`, "appIds"},
		"expiry 0":             {`{"name":"a","scopes":["deploy"],"appIds":["*"],"expiresInDays":0}`, "expiresInDays"},
		"expiry 91":            {`{"name":"a","scopes":["deploy"],"appIds":["*"],"expiresInDays":91}`, "expiresInDays"},
		"appIds no scopes":     {`{"name":"a","appIds":["*"]}`, "scopes"},
		"unknown body field":   {`{"name":"a","scopes":["deploy"],"appIds":["*"],"admin":true}`, "admin"},
		"case-folded field":    {`{"Name":"a","scopes":["deploy"],"appIds":["*"]}`, "Name"},
		"expiry without scope": {`{"name":"a","expiresInDays":5}`, "scopes"},
	}
	for name, tc := range cases {
		st, raw := e.call("POST", "/admin/api/v1/tokens", e.cookieMutation(), tc.body)
		var eb struct {
			Code   string `json:"code"`
			Errors []struct {
				Field string `json:"field"`
			} `json:"errors"`
		}
		_ = json.Unmarshal([]byte(raw), &eb)
		if st != 400 || eb.Code != httpx.CodeValidationFailed || len(eb.Errors) == 0 || eb.Errors[0].Field != tc.field {
			t.Errorf("%s: %d %s, want 400 validation_failed on field %q", name, st, raw, tc.field)
		}
	}
}

func TestCreateTokenV2_LegacyWithoutScopesWhileAllowed(t *testing.T) {
	e, _ := newTokenV2Env(t, true)
	st, raw := e.call("POST", "/admin/api/v1/tokens", e.cookieMutation(), `{"name":"old-client"}`)
	var b tokenV2Body
	_ = json.Unmarshal([]byte(raw), &b)
	if st != 201 || b.Kind != store.TokenKindLegacyFull || b.ExpiresAt != nil {
		t.Errorf("POST {name} with LEGACY_TOKEN_CREATE on: %d %s, want 201 legacy_full without expiry", st, raw)
	}
}

func TestCreateTokenV2_ScopesRequiredWhenLegacyOff(t *testing.T) {
	e, _ := newTokenV2Env(t, false)
	st, raw := e.call("POST", "/admin/api/v1/tokens", e.cookieMutation(), `{"name":"old-client"}`)
	var eb struct {
		Code   string `json:"code"`
		Errors []struct {
			Field string `json:"field"`
			Code  string `json:"code"`
		} `json:"errors"`
	}
	_ = json.Unmarshal([]byte(raw), &eb)
	if st != 400 || eb.Code != httpx.CodeValidationFailed || len(eb.Errors) != 1 || eb.Errors[0].Field != "scopes" || eb.Errors[0].Code != "scopes_required" {
		t.Errorf("POST {name} with LEGACY_TOKEN_CREATE=false: %d %s, want 400 scopes_required", st, raw)
	}
}

func TestCreateTokenV2_ListShowsGrant(t *testing.T) {
	e, appA := newTokenV2Env(t, true)
	if st, raw := e.call("POST", "/admin/api/v1/tokens", e.cookieMutation(), `{"name":"agent","scopes":["apps:read"],"appIds":["`+appA+`"]}`); st != 201 {
		t.Fatalf("create: %d %s", st, raw)
	}
	if st, raw := e.call("POST", "/admin/api/v1/tokens", e.cookieMutation(), `{"name":"legacy"}`); st != 201 {
		t.Fatalf("create legacy: %d %s", st, raw)
	}
	st, raw := e.call("GET", "/admin/api/v1/tokens", map[string]string{"Cookie": e.cookie}, "")
	var list struct {
		Tokens []tokenV2Body `json:"tokens"`
	}
	mutevMust(t, json.Unmarshal([]byte(raw), &list))
	if st != 200 || len(list.Tokens) != 2 {
		t.Fatalf("list: %d %s", st, raw)
	}
	kinds := map[string]tokenV2Body{}
	for _, tk := range list.Tokens {
		kinds[tk.Kind] = tk
	}
	if s := kinds[store.TokenKindScoped]; strings.Join(s.Scopes, ",") != "apps:read" || strings.Join(s.AppIDs, ",") != appA || s.ExpiresAt == nil {
		t.Errorf("scoped token in the list: %+v", s)
	}
	if l, ok := kinds[store.TokenKindLegacyFull]; !ok || l.ExpiresAt != nil || strings.Join(l.AppIDs, ",") != "*" {
		t.Errorf("legacy token in the list: %+v (%s)", l, raw)
	}
}
