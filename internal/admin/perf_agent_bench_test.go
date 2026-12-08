package admin

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
	_ "modernc.org/sqlite"
)

// T111 (NFR-006, Q11): the agent read paths with 10,000 jobs and 100,000 audit rows, through the
// real routes and the real session middleware.
//
//	go test -run '^$' -bench 'JobDetail|AppContext|AuditList' -benchtime=2000x ./internal/admin/
//
// Q11 target: p95 <= 200 ms in production. The CI proxy is 3x tighter: every operation must stay at
// or below 66 ms (the `p95-ms` metric, like perf_bench_test.go; ns/op is a mean). The proxy is
// enforced by the benchmark itself, so a regression fails the run instead of only printing a number.
// The host reads of the app context (unit file, systemd) are replaced by fixed answers: they do not
// depend on the data size and are not what NFR-006 measures.
const (
	agentBenchApps   = 50
	agentBenchJobs   = 10000
	agentBenchAudits = 100000
	agentBenchP95Cap = 66.0 // ms, 3x under the 200 ms target of Q11
)

type agentBenchEnv struct {
	h     *server.Hertz
	jobID string
	appID string
}

func newAgentBenchEnv(b *testing.B) *agentBenchEnv {
	b.Helper()
	db, err := sql.Open("sqlite", b.TempDir()+"/agentbench.db")
	if err != nil {
		b.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	b.Cleanup(func() { _ = db.Close() })
	apps, err := store.NewAppStore(db)
	if err != nil {
		b.Fatal(err)
	}
	queue, err := store.NewDeployQueue(db, 10)
	if err != nil {
		b.Fatal(err)
	}
	if err := queue.Migrate(); err != nil {
		b.Fatal(err)
	}
	if _, err := store.NewAdminUserStore(db); err != nil {
		b.Fatal(err)
	}
	if err := store.Migrate(db); err != nil {
		b.Fatal(err)
	}
	env, err := store.NewAppEnvStore(db)
	if err != nil {
		b.Fatal(err)
	}
	flags, err := store.NewEnvFlagsStore(db)
	if err != nil {
		b.Fatal(err)
	}
	args, err := store.NewAppArgsStore(db)
	if err != nil {
		b.Fatal(err)
	}
	audit, err := store.NewAuditStore(db)
	if err != nil {
		b.Fatal(err)
	}

	ids := make([]string, 0, agentBenchApps)
	for i := 0; i < agentBenchApps; i++ {
		a, err := apps.Create(fmt.Sprintf("app%02d", i), fmt.Sprintf("secret-%02d-%s", i, "0123456789abcdef0123456789abcdef"), fmt.Sprintf("/opt/app%02d/app", i), fmt.Sprintf("app%02d.service", i), "o/r", "a")
		if err != nil {
			b.Fatal(err)
		}
		ids = append(ids, a.ID)
	}

	const layout = "2006-01-02 15:04:05"
	now := time.Now().UTC()
	tx, err := db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO deploy_jobs (id, seq, app_id, tag, status, created_at, updated_at, rolled_back) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		b.Fatal(err)
	}
	statuses := []string{"succeeded", "succeeded", "succeeded", "failed", "canceled"}
	for i := 0; i < agentBenchJobs; i++ {
		ts := now.Add(-time.Duration(i) * 259 * time.Second)
		if _, err := stmt.Exec(fmt.Sprintf("pj-%06d", i), i+1, ids[i%agentBenchApps], fmt.Sprintf("v%d", i), statuses[i%5], ts.Format(layout), ts.Format(layout), i%17/16); err != nil {
			b.Fatal(err)
		}
	}
	if err := stmt.Close(); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < agentBenchAudits; i++ {
		if err := audit.AppendTx(tx, &store.AuditEntry{At: now.Add(-time.Duration(i) * 30 * time.Second), ActorKind: "token", TokenID: fmt.Sprintf("tok-%d", i%20),
			TokenName: "agent", Event: "deploy.manual", AppID: ids[i%agentBenchApps], Target: "v1", ParamsJSON: `{"tag":"v1"}`, Outcome: "ok", RequestID: fmt.Sprintf("r%d", i)}); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}

	// The numbers mean nothing unless the fixture is really that big.
	for table, want := range map[string]int{"deploy_jobs": agentBenchJobs, "audit_log": agentBenchAudits} {
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil || n != want {
			b.Fatalf("fixture %s has %d rows (err %v), want %d", table, n, err, want)
		}
	}

	jwt := sharedAuth(b)
	h := server.New(server.WithHostPorts("127.0.0.1:0"))
	mw := jwt.middleware()
	waiter := ops.NewJobWaiter(queue, ops.WaitOptions{MaxHold: 200 * time.Millisecond, PerCredential: 4, Global: 32})
	RegisterJobRoutesHertz(h, NewJobsHandler(apps, queue, waiter), mw)
	c := ops.NewContext(apps, queue, env, flags, args, ops.ContextConfig{
		Version: "v-bench", PublicURL: "https://deploy.example.test",
		Inspect: func(store.App) deploy.UnitInspection { return deploy.UnitInspection{Present: true, Managed: true} },
		Service: func(string) deploy.ServiceDetails {
			return deploy.ServiceDetails{ActiveState: "active", SubState: "running"}
		},
	})
	RegisterContextRoutesHertz(h, NewContextHandler(c), mw)
	RegisterAuditRoutesHertz(h, NewAuditHandler(audit), mw)
	return &agentBenchEnv{h: h, jobID: "pj-005003", appID: ids[3]}
}

// benchAgentGET times every iteration of GET path, reports the p95 as `p95-ms` and fails the
// benchmark when it is above capMs (the CI proxy of Q11).
func benchAgentGET(b *testing.B, h *server.Hertz, path string, capMs float64) {
	b.Helper()
	jwt := sharedAuth(b)
	durations := make([]time.Duration, 0, b.N)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		c := adminAPIRequestHertz(jwt, http.MethodGet, path, "")
		b.StartTimer()
		start := time.Now()
		h.ServeHTTP(context.Background(), c)
		durations = append(durations, time.Since(start))
		b.StopTimer()
		if c.Response.StatusCode() != http.StatusOK || len(c.Response.Body()) < 50 {
			b.Fatalf("GET %s = %d (%d bytes)", path, c.Response.StatusCode(), len(c.Response.Body()))
		}
		b.StartTimer()
	}
	b.StopTimer()
	p95 := p95Millis(durations)
	b.ReportMetric(p95, "p95-ms")
	if p95 > capMs {
		b.Fatalf("GET %s: p95 %.2f ms is above the %.0f ms CI proxy (Q11: 200 ms / 3)", path, p95, capMs)
	}
}

func BenchmarkJobDetail_10kJobs100kAudit(b *testing.B) {
	e := newAgentBenchEnv(b)
	benchAgentGET(b, e.h, "/admin/api/v1/jobs/"+e.jobID, agentBenchP95Cap)
}

func BenchmarkAppContext_10kJobs100kAudit(b *testing.B) {
	e := newAgentBenchEnv(b)
	benchAgentGET(b, e.h, "/admin/api/v1/apps/"+e.appID+"/context", agentBenchP95Cap)
}

// The first page of the whole log, at the largest page size.
func BenchmarkAuditList_FirstPage_100kAudit(b *testing.B) {
	e := newAgentBenchEnv(b)
	benchAgentGET(b, e.h, "/admin/api/v1/audit?limit=200", agentBenchP95Cap)
}

// The filtered shape: one app of 50, the largest page.
func BenchmarkAuditList_FilteredByApp_100kAudit(b *testing.B) {
	e := newAgentBenchEnv(b)
	benchAgentGET(b, e.h, "/admin/api/v1/audit?limit=200&appId="+e.appID, agentBenchP95Cap)
}
