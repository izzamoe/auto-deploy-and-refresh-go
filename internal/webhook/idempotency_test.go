package webhook

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/izzamoe/auto-deploy/internal/admission"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 B (FR-029a, contracts/deploy-token-jobs.md §2): CI may send Idempotency-Key with the
// webhook (namespace = the app of the secret). The same key and tag within 24 h replays the
// first answer (same status, same jobId, no second job); the same key with another tag is
// 422 idempotency_conflict; while the first request still runs it is 409 (retryable).

type idemEnv struct {
	h    *server.Hertz
	q    *store.DeployQueue
	idem *store.IdempotencyStore
	now  *time.Time
}

func newIdemEnv(t *testing.T) *idemEnv {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "idem.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	q, err := store.NewDeployQueue(db, 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Migrate(); err != nil {
		t.Fatal(err)
	}
	apps, err := store.NewAppStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewAdminUserStore(db); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"synthetic-idem-secret-a", "synthetic-idem-secret-b"} {
		if _, err := apps.Create(s[len(s)-1:], s, "/opt/"+s+"/bin", s[len(s)-1:]+".service", "o/"+s, "bin"); err != nil {
			t.Fatal(err)
		}
	}
	idem := store.NewIdempotencyStore(db)
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	idem.SetClock(func() time.Time { return now })
	h := server.New(server.WithHostPorts("127.0.0.1:0"), server.WithDisablePrintRoute(true))
	h.Use(httpx.RequestID())
	h.POST("/webhook", HandlerWithLimits(admission.NewAdmissionService(apps, q), Limits{Idempotency: idem}))
	return &idemEnv{h: h, q: q, idem: idem, now: &now}
}

func (e *idemEnv) post(secret, key, tag string) (int, map[string]any, *app.RequestContext) {
	c := app.NewContext(0)
	c.Request.SetRequestURI("/webhook")
	c.Request.SetMethod(http.MethodPost)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("Authorization", "Bearer "+secret)
	if key != "" {
		c.Request.Header.Set("Idempotency-Key", key)
	}
	c.Request.SetBodyString(`{"tag":"` + tag + `"}`)
	e.h.ServeHTTP(context.Background(), c)
	var m map[string]any
	_ = json.Unmarshal(c.Response.Body(), &m)
	return c.Response.StatusCode(), m, c
}

func (e *idemEnv) jobs(t *testing.T) int {
	t.Helper()
	var n int
	if err := e.q.DB().QueryRow(`SELECT COUNT(*) FROM deploy_jobs`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestIdempotency_ReplaySameBody(t *testing.T) {
	e := newIdemEnv(t)
	st1, b1, _ := e.post("synthetic-idem-secret-a", "run-42-1", "v1.0.0")
	if _, err := e.q.DB().Exec(`UPDATE deploy_jobs SET status = 'succeeded'`); err != nil { // the job ended meanwhile
		t.Fatal(err)
	}
	e.q.InvalidateActiveJobsCache()
	st2, b2, c2 := e.post("synthetic-idem-secret-a", "run-42-1", "v1.0.0")
	if st1 != http.StatusAccepted || st2 != st1 || b1["jobId"] == nil || b2["jobId"] != b1["jobId"] {
		t.Fatalf("replay: %d %v then %d %v, want the same 202 and jobId", st1, b1, st2, b2)
	}
	if got := string(c2.Response.Header.Peek("Idempotent-Replayed")); got != "true" {
		t.Errorf("Idempotent-Replayed = %q, want true", got)
	}
	if n := e.jobs(t); n != 1 {
		t.Errorf("%d jobs, want 1 (the replay must not enqueue again)", n)
	}
	// Without a key nothing is remembered: a second webhook enqueues again.
	if st, _, _ := e.post("synthetic-idem-secret-a", "", "v1.0.0"); st != http.StatusAccepted {
		t.Errorf("no key: %d, want 202", st)
	}
}

func TestIdempotency_ConflictDifferentBody422(t *testing.T) {
	e := newIdemEnv(t)
	e.post("synthetic-idem-secret-a", "run-7-1", "v1.0.0")
	st, b, _ := e.post("synthetic-idem-secret-a", "run-7-1", "v2.0.0")
	if st != http.StatusUnprocessableEntity || b["code"] != httpx.CodeIdempotencyConflict || b["status"] != "error" {
		t.Fatalf("same key, other tag: %d %v, want 422 idempotency_conflict", st, b)
	}
	if n := e.jobs(t); n != 1 {
		t.Errorf("%d jobs, want 1", n)
	}
	// A malformed key is a validation error.
	if st, b, _ := e.post("synthetic-idem-secret-a", "bad key with spaces", "v3.0.0"); st != http.StatusBadRequest || b["code"] != httpx.CodeValidationFailed {
		t.Errorf("malformed key: %d %v, want 400 validation_failed", st, b)
	}
}

func TestIdempotency_InFlight409(t *testing.T) {
	e := newIdemEnv(t)
	// The first request with this key is still running (reserved, not completed).
	rec, err := e.idem.Begin("app:"+appIDOf(t, e, "synthetic-idem-secret-a"), "run-9-1", "POST /webhook", httpx.RequestFingerprint([]byte(`{"tag":"v1.0.0"}`)))
	if err != nil || rec.State != store.IdemNew {
		t.Fatalf("reserve: %+v %v", rec, err)
	}
	st, b, _ := e.post("synthetic-idem-secret-a", "run-9-1", "v1.0.0")
	if st != http.StatusConflict || b["code"] != httpx.CodeIdempotencyConflict {
		t.Fatalf("in flight: %d %v, want 409 idempotency_conflict", st, b)
	}
	if n := e.jobs(t); n != 0 {
		t.Errorf("%d jobs, want none while the first request runs", n)
	}
}

func TestIdempotency_ScopedPerCredential(t *testing.T) {
	e := newIdemEnv(t)
	_, a, _ := e.post("synthetic-idem-secret-a", "run-1-1", "v1.0.0")
	st, b, _ := e.post("synthetic-idem-secret-b", "run-1-1", "v1.0.0")
	if st != http.StatusAccepted || b["jobId"] == a["jobId"] {
		t.Fatalf("same key, other app: %d %v (app a %v), want its own 202 job", st, b, a)
	}
}

func TestIdempotency_Expires24h(t *testing.T) {
	e := newIdemEnv(t)
	_, first, _ := e.post("synthetic-idem-secret-a", "run-3-1", "v1.0.0")
	if _, err := e.q.DB().Exec(`UPDATE deploy_jobs SET status = 'succeeded'`); err != nil {
		t.Fatal(err)
	}
	e.q.InvalidateActiveJobsCache()
	*e.now = e.now.Add(24*time.Hour + time.Minute)
	st, again, _ := e.post("synthetic-idem-secret-a", "run-3-1", "v1.0.0")
	if st != http.StatusAccepted || again["jobId"] == first["jobId"] {
		t.Fatalf("after 24 h: %d %v, want a new job (first %v)", st, again, first["jobId"])
	}
}

func appIDOf(t *testing.T, e *idemEnv, secret string) string {
	t.Helper()
	var id string
	if err := e.q.DB().QueryRow(`SELECT id FROM apps WHERE webhook_secret_hash = ?`, store.HashSecret(secret)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}
