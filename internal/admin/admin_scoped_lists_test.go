package admin

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/cancel"
	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 C (FR-004, NC-11, NC-13): a scoped token sees only the apps of its grant in every
// list (apps, history, stats with aggregates computed from those apps), a job of
// another app or an unknown job is 404, and a scoped token cannot ask for an unbounded
// journal (lines=all is capped at 5000).

type scopedEnv struct {
	h      *server.Hertz
	db     *sql.DB
	apps   *store.AppStore
	queue  *store.DeployQueue
	tokens *store.APITokenStore
	env    *store.AppEnvStore
	mw     app.HandlerFunc
	api    *AdminAPIHandler
	unit   *ServiceUnitAdminHandler
	userID string
	cookie string

	mu          sync.Mutex
	journalArgs [][]string
}

func newScopedEnv(t *testing.T) *scopedEnv {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "scoped.db"))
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
	envStore, err := store.NewAppEnvStore(db)
	mutevMust(t, err)
	argsStore, err := store.NewAppArgsStore(db)
	mutevMust(t, err)
	_, err = users.CreateUser("admin", sessionTestPassword, false)
	mutevMust(t, err)
	user, err := users.GetByUsername("admin")
	mutevMust(t, err)
	mgr, err := auth.NewManager(auth.SessionConfig{Key: bytes.Repeat([]byte{0x26}, 32), Secure: true}, users, sessions)
	mutevMust(t, err)
	iss, err := mgr.Issue(user, "127.0.0.1", "scoped-test")
	mutevMust(t, err)

	e := &scopedEnv{db: db, apps: apps, queue: queue, tokens: tokens, userID: user.ID, cookie: mgr.CookieName() + "=" + iss.Token}
	restore := deploy.SetRunJournalctlForTest(func(args ...string) ([]byte, error) {
		e.mu.Lock()
		e.journalArgs = append(e.journalArgs, append([]string(nil), args...))
		e.mu.Unlock()
		return []byte("line\n"), nil
	})
	t.Cleanup(restore)

	mw := auth.Middleware(auth.MiddlewareConfig{
		Sessions: mgr, Tokens: tokens, ClientIP: auth.NewClientIPResolver(nil),
		JobApp: func(id string) (string, bool) {
			j, err := queue.GetJob(id)
			if err != nil {
				return "", false
			}
			return j.AppID, true
		},
	})
	tracker := progress.NewProgressTracker()
	api := NewAdminAPIHandler(apps, queue, tracker, cancel.NewCancelService(queue))
	unit := NewServiceUnitAdminHandler(apps, envStore, argsStore)
	h := server.New(server.WithDisablePrintRoute(true))
	h.Use(httpx.RequestID())
	RegisterAdminAPIRoutesHertz(h, api, mw)
	RegisterServiceUnitRoutesHertz(h, unit, mw)
	e.h, e.env, e.mw, e.api, e.unit = h, envStore, mw, api, unit
	return e
}

func (e *scopedEnv) app(t *testing.T, name string) string {
	t.Helper()
	a, err := e.apps.Create(name, "secret-"+name+"-0123456789abcdef", "/opt/"+name+"/"+name, name+".service", "owner/"+name, name)
	mutevMust(t, err)
	return a.ID
}

// job enqueues tag for appID and, when finish is set, runs it to a terminal status.
func (e *scopedEnv) job(t *testing.T, appID, tag string, finish bool) string {
	t.Helper()
	mutevMust(t, e.queue.Enqueue(appID, tag))
	var id string
	mutevMust(t, e.db.QueryRow(`SELECT id FROM deploy_jobs WHERE app_id = ? AND tag = ? ORDER BY seq DESC LIMIT 1`, appID, tag).Scan(&id))
	if finish {
		got, _, err := e.queue.DequeueNext(appID)
		mutevMust(t, err)
		if got != id {
			t.Fatalf("dequeued %s, want %s", got, id)
		}
		mutevMust(t, e.queue.MarkDone(id, false, "boom", nil))
	}
	return id
}

func (e *scopedEnv) token(t *testing.T, scopes, appIDs []string) string {
	t.Helper()
	full, hash, prefix, err := auth.GenerateToken()
	mutevMust(t, err)
	id, err := store.NewAPITokenID()
	mutevMust(t, err)
	exp := time.Now().Add(time.Hour)
	mutevMust(t, e.tokens.Create(&store.APIToken{ID: id, UserID: e.userID, Name: "agent", TokenHash: hash, Prefix: prefix,
		Kind: store.TokenKindScoped, Scopes: scopes, AppIDs: appIDs, ExpiresAt: &exp}))
	return "Bearer " + full
}

// get performs GET path with a bearer token ("Bearer …") or the session cookie ("").
func (e *scopedEnv) get(t *testing.T, path, bearer string) (int, map[string]any) {
	t.Helper()
	hdr := ut.Header{Key: "Cookie", Value: e.cookie}
	if bearer != "" {
		hdr = ut.Header{Key: "Authorization", Value: bearer}
	}
	r := ut.PerformRequest(e.h.Engine, "GET", path, nil, hdr).Result()
	var body map[string]any
	_ = json.Unmarshal(r.Body(), &body)
	return r.StatusCode(), body
}

func appIDsOf(t *testing.T, list any, key string) []string {
	t.Helper()
	items, _ := list.([]any)
	var ids []string
	for _, it := range items {
		m, _ := it.(map[string]any)
		id, _ := m[key].(string)
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func TestScopedToken_ListsFiltered(t *testing.T) {
	e := newScopedEnv(t)
	a, b := e.app(t, "alpha"), e.app(t, "beta")
	e.job(t, a, "v1.0.0", true)
	e.job(t, b, "v1.0.0", true)
	e.job(t, b, "v1.0.1", true)
	e.job(t, a, "v1.1.0", false) // pending
	e.job(t, b, "v1.1.0", false) // pending
	tok := e.token(t, []string{auth.ScopeAppsRead}, []string{a})

	status, body := e.get(t, "/admin/api/v1/apps", tok)
	if got := appIDsOf(t, body["apps"], "id"); status != 200 || strings.Join(got, ",") != a {
		t.Errorf("apps for a token of %s: %d %v", a, status, got)
	}
	if _, body := e.get(t, "/admin/api/v1/apps", ""); len(appIDsOf(t, body["apps"], "id")) != 2 {
		t.Errorf("the session must still see both apps: %v", body["apps"])
	}

	status, body = e.get(t, "/admin/api/v1/history", tok)
	for _, id := range appIDsOf(t, body["history"], "appId") {
		if id != a {
			t.Errorf("history for a token of %s lists a job of %s", a, id)
		}
	}
	if status != 200 || body["total"] != float64(2) || len(appIDsOf(t, body["history"], "appId")) != 2 {
		t.Errorf("history for a token of %s: %d total=%v rows=%d, want 200, 2, 2", a, status, body["total"], len(appIDsOf(t, body["history"], "appId")))
	}
	if status, _ := e.get(t, "/admin/api/v1/history?appId="+b, tok); status != 404 {
		t.Errorf("history?appId=<foreign app>: %d, want 404", status)
	}

	status, body = e.get(t, "/admin/api/v1/stats", tok)
	appsAgg, _ := body["apps"].(map[string]any)
	active, _ := body["active"].(map[string]any)
	if status != 200 || appsAgg["total"] != float64(1) || active["queued"] != float64(1) {
		t.Errorf("stats for a token of %s: %d apps=%v active=%v, want apps.total 1 and active.queued 1", a, status, appsAgg, active)
	}
	for _, id := range appIDsOf(t, body["recent"], "appId") {
		if id != a {
			t.Errorf("stats.recent for a token of %s lists a job of %s", a, id)
		}
	}
	deploys, _ := body["deploys24h"].(map[string]any)
	if deploys["total"] != float64(2) || deploys["failed"] != float64(1) {
		t.Errorf("stats.deploys24h for a token of %s = %v, want total 2 failed 1 (app %s only)", a, deploys, a)
	}
}

func TestJobLogs_ForeignAppIs404(t *testing.T) {
	e := newScopedEnv(t)
	a, b := e.app(t, "alpha"), e.app(t, "beta")
	jobA, jobB := e.job(t, a, "v1.0.0", true), e.job(t, b, "v1.0.0", true)
	tok := e.token(t, []string{auth.ScopeLogsRead}, []string{a})
	if status, _ := e.get(t, "/admin/api/v1/jobs/"+jobB+"/logs", tok); status != 404 {
		t.Errorf("logs of a job of another app: %d, want 404", status)
	}
	if status, _ := e.get(t, "/admin/api/v1/jobs/"+jobA+"/logs", tok); status != 200 {
		t.Errorf("logs of an own job: %d, want 200", status)
	}
	// NC-11: the handler itself must not answer 200 for a job that does not exist.
	if status, _ := e.get(t, "/admin/api/v1/jobs/no-such-job/logs", ""); status != 404 {
		t.Errorf("logs of an unknown job (session): %d, want 404", status)
	}
}

func TestScopedToken_LogLinesCapped(t *testing.T) {
	e := newScopedEnv(t)
	a := e.app(t, "alpha")
	tok := e.token(t, []string{auth.ScopeLogsRead}, []string{a})
	lastArgs := func() string {
		e.mu.Lock()
		defer e.mu.Unlock()
		if len(e.journalArgs) == 0 {
			return ""
		}
		return strings.Join(e.journalArgs[len(e.journalArgs)-1], " ")
	}
	for _, q := range []string{"all", "0", "999999"} {
		if status, _ := e.get(t, "/admin/api/v1/apps/"+a+"/logs?lines="+q, tok); status != 200 {
			t.Fatalf("scoped logs lines=%s: %d", q, status)
		}
		if args := lastArgs(); !strings.Contains(args, "-n 5000") {
			t.Errorf("scoped token lines=%s ran journalctl %q, want -n 5000", q, args)
		}
	}
	// The session keeps the v1.18.0 behaviour (the full journal).
	if status, _ := e.get(t, "/admin/api/v1/apps/"+a+"/logs?lines=all", ""); status != 200 || !strings.Contains(lastArgs(), "--no-tail") {
		t.Errorf("session lines=all: %d %q, want the full journal (--no-tail)", status, lastArgs())
	}
}
