package store

import (
	"sync"
	"testing"
)

// 003 A (FR-026, FR-027, research R-A3, NC-15, NC-16, NC-23, LV-09): a job ends with ONE
// UPDATE that writes every terminal column; observers (several, fan-out) hear about it
// only after that row is complete; RecoverStale sets finished_at like any end.

type terminalObserver struct {
	mu   sync.Mutex
	q    *DeployQueue
	seen []JobTransition
	rows []*JobDetail // the row read back inside the callback
}

func (o *terminalObserver) OnJobTransition(t JobTransition) {
	var d *JobDetail
	if o.q != nil && t.JobID != "" {
		d, _ = o.q.GetJobDetail(t.JobID)
	}
	o.mu.Lock()
	o.seen = append(o.seen, t)
	o.rows = append(o.rows, d)
	o.mu.Unlock()
}

func (o *terminalObserver) kinds() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []string
	for _, t := range o.seen {
		out = append(out, t.Kind)
	}
	return out
}

// newMigratedQueue is a queue on a database with every migration (the 003 job columns).
func newMigratedQueue(t *testing.T) *DeployQueue {
	t.Helper()
	db := newHeadDB(t)
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	q, err := NewDeployQueue(db, 10)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func startedJob(t *testing.T, q *DeployQueue, app, tag string) string {
	t.Helper()
	id, err := q.EnqueueWithID(app, tag)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.DequeueNext(app); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestMarkTerminal_WritesAllTerminalColumns(t *testing.T) {
	q := newMigratedQueue(t)
	id := startedJob(t, q, "app-1", "v1.0.0")
	changed, err := q.MarkTerminal(TerminalUpdate{ID: id, Status: "failed", ErrorMsg: "health check failed", FailureCode: "health_url_failed",
		PhaseAtEnd: "healthcheck", RolledBack: true, ArtifactSHA256: "abc123", ArtifactVerified: true, Summary: &DownloadSummary{Bytes: 10, DurationMs: 2, SpeedBPS: 5}})
	if err != nil || !changed {
		t.Fatalf("MarkTerminal = %v, %v", changed, err)
	}
	d, err := q.GetJobDetail(id)
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != "failed" || d.ErrorMsg != "health check failed" || d.FailureCode != "health_url_failed" || d.PhaseAtEnd != "healthcheck" ||
		!d.RolledBack || d.ArtifactSHA256 != "abc123" || !d.ArtifactVerified || d.FinishedAt == nil || d.DownloadBytes != 10 {
		t.Fatalf("terminal row = %+v", d)
	}
	if again, err := q.MarkTerminal(TerminalUpdate{ID: id, Status: "succeeded"}); err != nil || again {
		t.Errorf("a second MarkTerminal changed an ended job: %v %v", again, err)
	}
}

func TestObserver_NotifiedAfterTerminalRowComplete(t *testing.T) {
	q := newMigratedQueue(t)
	o := &terminalObserver{q: q}
	remove := q.AddJobObserver(o)
	defer remove()
	id := startedJob(t, q, "app-1", "v1.0.0")
	if _, err := q.MarkTerminal(TerminalUpdate{ID: id, Status: "failed", FailureCode: "restart_failed", RolledBack: true}); err != nil {
		t.Fatal(err)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	last := o.seen[len(o.seen)-1]
	row := o.rows[len(o.rows)-1]
	if last.Kind != JobFinished || last.JobID != id || row == nil || !row.RolledBack || row.FailureCode != "restart_failed" || row.FinishedAt == nil {
		t.Fatalf("observer saw %+v with row %+v, want the complete terminal row", last, row)
	}
}

func TestObserver_MultipleSubscribers(t *testing.T) {
	q := newMigratedQueue(t)
	primary := &terminalObserver{}
	q.SetJobObserver(primary)
	a, b := &terminalObserver{}, &terminalObserver{}
	removeA := q.AddJobObserver(a)
	removeB := q.AddJobObserver(b)
	if _, err := q.EnqueueWithID("app-1", "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	removeA()
	if _, err := q.EnqueueWithID("app-1", "v1.1.0"); err != nil {
		t.Fatal(err)
	}
	removeB()
	if n := len(primary.kinds()); n != 2 {
		t.Errorf("primary observer got %d transitions, want 2", n)
	}
	if n := len(a.kinds()); n != 1 {
		t.Errorf("removed observer A got %d transitions, want 1", n)
	}
	if n := len(b.kinds()); n != 2 {
		t.Errorf("observer B got %d transitions, want 2", n)
	}
}

func TestRecoverStale_SetsFinishedAt(t *testing.T) {
	q := newMigratedQueue(t)
	id := startedJob(t, q, "app-1", "v1.0.0")
	if err := q.RecoverStale(); err != nil {
		t.Fatal(err)
	}
	d, err := q.GetJobDetail(id)
	if err != nil || d.Status != "failed" || d.FinishedAt == nil {
		t.Fatalf("recovered job = %+v, %v; want failed with finished_at", d, err)
	}
}
