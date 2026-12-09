package webhook

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 contracts/deploy-token-jobs.md §6 (HANDOFF §6c.5, T054 follow-up): every /deploy/v1
// request refused by authentication writes one audit row (actor deploy_token, event
// deploy_token.job_read, outcome denied, request id, ip); a successful read is not audited
// (no flood), and neither is a 404 of an authenticated caller.

type recordingSink struct {
	mu   sync.Mutex
	rows []store.AuditEntry
}

func (s *recordingSink) Check() error { return nil }
func (s *recordingSink) Append(e *store.AuditEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows = append(s.rows, *e)
	return nil
}

func (s *recordingSink) take() []store.AuditEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.rows
	s.rows = nil
	return out
}

func TestDeployTokenJobs_DeniedReadIsAudited(t *testing.T) {
	e := newJobsEnv(t, time.Second)
	id := e.queue(t, secretA, "v1.0.0")
	sink := &recordingSink{}
	t.Cleanup(auth.SetAuditSink(sink))

	// Allowed reads and an authenticated 404: no row.
	for _, p := range []string{"/deploy/v1/jobs/" + id, "/deploy/v1/jobs/" + id + "/wait?timeout=1", "/deploy/v1/jobs/unknown-job"} {
		_ = e.get(p, secretA)
	}
	if rows := sink.take(); len(rows) != 0 {
		t.Fatalf("successful/404 reads wrote %d audit rows (%+v); only refusals are audited", len(rows), rows)
	}

	for _, tc := range []struct{ path, authz string }{
		{"/deploy/v1/jobs/" + id, "Bearer synthetic-wrong-secret"},
		{"/deploy/v1/jobs/" + id + "/wait?timeout=1", ""},
		{"/deploy/v1/jobs/" + id, "Bearer adt_synthetic_api_token"},
	} {
		c := e.get(tc.path, tc.authz)
		if c.Response.StatusCode() != http.StatusUnauthorized {
			t.Fatalf("%s: %d, want 401", tc.path, c.Response.StatusCode())
		}
		rows := sink.take()
		if len(rows) != 1 {
			t.Fatalf("%s refused: %d audit rows, want exactly 1", tc.path, len(rows))
		}
		r := rows[0]
		if r.Event != "deploy_token.job_read" || r.ActorKind != auth.ActorDeployToken || r.Outcome != store.AuditDenied || r.FailureCode != "unauthorized" {
			t.Errorf("%s: row = %+v, want deploy_token.job_read / deploy_token / denied / unauthorized", tc.path, r)
		}
		if r.RequestID == "" || r.IP == "" {
			t.Errorf("%s: row without request id or ip: %+v", tc.path, r)
		}
		if r.Target != "job_id="+id {
			t.Errorf("%s: target = %q, want the job asked for", tc.path, r.Target)
		}
	}

	// The shared failure window: a blocked client is also a refusal (429, rate_limited).
	for i := 0; i < maxFailedAuthPerMinute; i++ {
		_ = e.get("/deploy/v1/jobs/"+id, "Bearer synthetic-wrong-secret")
	}
	_ = sink.take()
	if c := e.get("/deploy/v1/jobs/"+id, secretA); c.Response.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("blocked client: %d, want 429", c.Response.StatusCode())
	}
	rows := sink.take()
	if len(rows) != 1 || rows[0].Event != "deploy_token.job_read" || rows[0].Outcome != store.AuditDenied || rows[0].FailureCode != "rate_limited" {
		t.Errorf("429 refusal rows = %+v, want one deploy_token.job_read denied rate_limited", rows)
	}
}
