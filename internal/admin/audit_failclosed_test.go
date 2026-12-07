package admin

import (
	"bytes"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/cancel"
	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 D (FR-022): when the audit log cannot be written, a mutation is refused (503) before
// anything changes; a read is still served.

type brokenAuditSink struct{}

func (brokenAuditSink) Check() error { return errors.New("synthetic: audit store unavailable") }
func (brokenAuditSink) Append(*store.AuditEntry) error {
	return errors.New("synthetic: audit store unavailable")
}

func TestAudit_WriteFailureBlocksMutation(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "failclosed.db"))
	mutevMust(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	q, err := store.NewDeployQueue(db, 10)
	mutevMust(t, err)
	mutevMust(t, q.Migrate())
	apps, err := store.NewAppStore(db)
	mutevMust(t, err)
	users, err := store.NewAdminUserStore(db)
	mutevMust(t, err)
	mutevMust(t, store.Migrate(db))
	sessions, err := store.NewAdminSessionStore(db)
	mutevMust(t, err)
	tokens, err := store.NewAPITokenStore(db)
	mutevMust(t, err)
	user, err := users.CreateUser("admin", sessionTestPassword, false)
	mutevMust(t, err)
	mgr, err := auth.NewManager(auth.SessionConfig{Key: bytes.Repeat([]byte{0x42}, 32), Secure: true}, users, sessions)
	mutevMust(t, err)
	iss, err := mgr.Issue(user, "127.0.0.1", "failclosed")
	mutevMust(t, err)
	t.Cleanup(auth.SetAuditSink(brokenAuditSink{}))

	h := server.New(server.WithDisablePrintRoute(true))
	SetupMiddlewareWithOptions(h, SecurityHeadersConfig{})
	mw := auth.Middleware(auth.MiddlewareConfig{Sessions: mgr, Tokens: tokens, ClientIP: auth.NewClientIPResolver(nil)})
	RegisterAdminAPIRoutesHertz(h, NewAdminAPIHandler(apps, q, progress.NewProgressTracker(), cancel.NewCancelService(q)), mw)
	a, err := apps.Create("alpha", "secret-alpha-0123456789abcdef", "/opt/alpha/alpha", "alpha.service", "owner/alpha", "alpha")
	mutevMust(t, err)

	cookie := mgr.CookieName() + "=" + iss.Token
	body := `{"enabled":false}`
	r := ut.PerformRequest(h.Engine, "POST", "http://app.test/admin/api/v1/apps/"+a.ID+"/toggle", &ut.Body{Body: strings.NewReader(body), Len: len(body)},
		ut.Header{Key: "Cookie", Value: cookie}, ut.Header{Key: "X-Admin-Request", Value: "true"}, ut.Header{Key: "Sec-Fetch-Site", Value: "same-origin"},
		ut.Header{Key: "Content-Type", Value: "application/json"}).Result()
	if r.StatusCode() != 503 || !strings.Contains(string(r.Body()), `"internal_error"`) {
		t.Errorf("mutation with a broken audit store: %d %s, want 503 internal_error", r.StatusCode(), r.Body())
	}
	if got, _ := apps.Get(a.ID); !got.Enabled {
		t.Errorf("the refused mutation changed the app")
	}
	if r := ut.PerformRequest(h.Engine, "GET", "http://app.test/admin/api/v1/apps", nil, ut.Header{Key: "Cookie", Value: cookie}).Result(); r.StatusCode() != 200 {
		t.Errorf("read with a broken audit store: %d, want 200", r.StatusCode())
	}
}
