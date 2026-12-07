package admin

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 D (FR-019): GET /admin/api/v1/audit for a session or a token with audit:read; filters
// by app, token and time; descending cursor pages; a scoped token reads only the rows of its
// apps (FR-004).

func newAuditAPIEnv(t *testing.T) (*scopedEnv, *store.AuditStore, string, string) {
	t.Helper()
	e := newScopedEnv(t)
	audit, err := store.NewAuditStore(e.db)
	mutevMust(t, err)
	RegisterAuditRoutesHertz(e.h, NewAuditHandler(audit), e.mw)
	a, b := e.app(t, "alpha"), e.app(t, "beta")
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 6; i++ {
		app := a
		if i%2 == 1 {
			app = b
		}
		mutevMust(t, audit.Append(&store.AuditEntry{At: base.Add(time.Duration(i) * time.Hour), ActorKind: "token", TokenID: fmt.Sprintf("tok-%d", i%3),
			Event: "deploy.manual", AppID: app, ParamsJSON: `{"tag":"v1"}`, Outcome: "ok", RequestID: fmt.Sprintf("r%d", i)}))
	}
	return e, audit, a, b
}

type auditPage struct {
	Entries []struct {
		ID     int64          `json:"id"`
		AppID  string         `json:"appId"`
		Event  string         `json:"event"`
		Params map[string]any `json:"params"`
		At     time.Time      `json:"at"`
	} `json:"entries"`
	NextCursor *string `json:"nextCursor"`
}

func (e *scopedEnv) auditPage(t *testing.T, query, bearer string) (int, auditPage) {
	t.Helper()
	st, _, raw := e.do(t, "GET", "/admin/api/v1/audit"+query, bearer, "")
	var p auditPage
	_ = json.Unmarshal([]byte(raw), &p)
	return st, p
}

func TestAuditAPI_SessionPagesNewestFirst(t *testing.T) {
	e, _, _, _ := newAuditAPIEnv(t)
	st, p1 := e.auditPage(t, "?limit=4", "")
	if st != 200 || len(p1.Entries) != 4 || p1.NextCursor == nil || p1.Entries[0].ID <= p1.Entries[1].ID {
		t.Fatalf("page 1: %d %+v", st, p1)
	}
	if p1.Entries[0].Params["tag"] != "v1" {
		t.Errorf("params = %v, want the stored JSON object", p1.Entries[0].Params)
	}
	_, p2 := e.auditPage(t, "?limit=4&cursor="+*p1.NextCursor, "")
	if len(p2.Entries) != 2 || p2.NextCursor != nil {
		t.Fatalf("page 2: %+v", p2)
	}
}

func TestAuditAPI_Filters(t *testing.T) {
	e, _, a, _ := newAuditAPIEnv(t)
	if _, p := e.auditPage(t, "?appId="+a, ""); len(p.Entries) != 3 {
		t.Errorf("appId filter: %d rows", len(p.Entries))
	}
	if _, p := e.auditPage(t, "?tokenId=tok-0", ""); len(p.Entries) != 2 {
		t.Errorf("tokenId filter: %d rows", len(p.Entries))
	}
	if _, p := e.auditPage(t, "?since=2026-12-01T01:00:00Z&until=2026-12-01T03:00:00Z", ""); len(p.Entries) != 3 {
		t.Errorf("time filter: %d rows", len(p.Entries))
	}
	for _, bad := range []string{"?limit=0", "?limit=201", "?since=yesterday", "?cursor=abc"} {
		if st, _ := e.auditPage(t, bad, ""); st != 400 {
			t.Errorf("GET /audit%s: %d, want 400", bad, st)
		}
	}
}

func TestAuditAPI_ScopedTokenSeesOnlyItsApps(t *testing.T) {
	e, _, a, b := newAuditAPIEnv(t)
	tok := e.token(t, []string{auth.ScopeAuditRead}, []string{a})
	st, p := e.auditPage(t, "", tok)
	if st != 200 || len(p.Entries) != 3 {
		t.Fatalf("scoped audit: %d %d rows", st, len(p.Entries))
	}
	for _, en := range p.Entries {
		if en.AppID != a {
			t.Errorf("scoped token of %s reads a row of %s", a, en.AppID)
		}
	}
	if st, _ := e.auditPage(t, "?appId="+b, tok); st != 404 {
		t.Errorf("scoped token asking for another app: %d, want 404", st)
	}
	noScope := e.token(t, []string{auth.ScopeAppsRead}, []string{"*"})
	if st, _ := e.auditPage(t, "", noScope); st != 403 {
		t.Errorf("token without audit:read: %d, want 403", st)
	}
}
