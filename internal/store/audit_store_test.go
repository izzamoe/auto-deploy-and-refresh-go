package store

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// 003 D (FR-017, FR-019, FR-020, LV-11): the audit log is an append-only table: Append,
// List with filters and a descending-id cursor, and Sweep for retention (batches of 5000).
// No update or delete of single rows exists.

func newAuditStore(t *testing.T) *AuditStore {
	t.Helper()
	db := newHeadDB(t)
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	s, err := NewAuditStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAuditStore_AppendAndListNewestFirstWithCursor(t *testing.T) {
	s := newAuditStore(t)
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		e := &AuditEntry{At: base.Add(time.Duration(i) * time.Minute), ActorKind: "token", TokenID: "tok-1", TokenName: "ci", Event: "deploy.manual",
			AppID: "app-a", ParamsJSON: `{"tag":"v1"}`, Outcome: "ok", RequestID: "req", IP: "203.0.113.1"}
		if err := s.Append(e); err != nil {
			t.Fatal(err)
		}
		if e.ID == 0 {
			t.Fatalf("Append did not set the id")
		}
	}
	page1, next, err := s.List(AuditFilter{}, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(page1) != 2 || page1[0].ID <= page1[1].ID || next != page1[1].ID {
		t.Fatalf("page 1 = %+v next %d", page1, next)
	}
	if !page1[0].At.Equal(base.Add(4*time.Minute)) || page1[0].TokenName != "ci" || page1[0].ParamsJSON != `{"tag":"v1"}` {
		t.Errorf("entry read back = %+v", page1[0])
	}
	page2, next2, _ := s.List(AuditFilter{}, next, 2)
	page3, next3, _ := s.List(AuditFilter{}, next2, 2)
	if len(page2) != 2 || len(page3) != 1 || next3 != 0 {
		t.Fatalf("pages = %d %d, last cursor %d", len(page2), len(page3), next3)
	}
	// The stored time is the SQLite text format, UTC (LV-10).
	var raw string
	if err := s.db.QueryRow(`SELECT CAST(at AS TEXT) FROM audit_log ORDER BY id LIMIT 1`).Scan(&raw); err != nil || raw != "2026-12-01 00:00:00" {
		t.Errorf("stored at = %q (%v)", raw, err)
	}
}

func TestAuditStore_Filters(t *testing.T) {
	s := newAuditStore(t)
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	add := func(min int, token, app, outcome string) {
		if err := s.Append(&AuditEntry{At: base.Add(time.Duration(min) * time.Minute), ActorKind: "token", TokenID: token, Event: "x", AppID: app, Outcome: outcome}); err != nil {
			t.Fatal(err)
		}
	}
	add(0, "t1", "a", "ok")
	add(1, "t2", "a", "denied")
	add(2, "t1", "b", "ok")
	add(3, "t1", "", "failed")
	count := func(f AuditFilter) int {
		got, _, err := s.List(f, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		return len(got)
	}
	if n := count(AuditFilter{TokenID: "t1"}); n != 3 {
		t.Errorf("token filter: %d", n)
	}
	if n := count(AuditFilter{AppID: "a"}); n != 2 {
		t.Errorf("app filter: %d", n)
	}
	if n := count(AuditFilter{From: base.Add(time.Minute), To: base.Add(2 * time.Minute)}); n != 2 {
		t.Errorf("time range [1m, 2m]: %d", n)
	}
	if n := count(AuditFilter{Outcome: "denied"}); n != 1 {
		t.Errorf("outcome filter: %d", n)
	}
	// A scoped reader sees only the rows of its apps (FR-004).
	if n := count(AuditFilter{AppIDs: []string{"b"}}); n != 1 {
		t.Errorf("app set filter: %d", n)
	}
}

func TestAuditStore_SweepDeletesOnlyOlderInBatches(t *testing.T) {
	s := newAuditStore(t)
	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 12001; i++ {
		if _, err := tx.Exec(`INSERT INTO audit_log (at, actor_kind, event, outcome) VALUES (?, 'system', 'x', 'ok')`, old.Format("2006-01-02 15:04:05")); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := s.Append(&AuditEntry{At: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), ActorKind: "system", Event: "keep", Outcome: "ok"}); err != nil {
		t.Fatal(err)
	}
	n, err := s.Sweep(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	if err != nil || n != 12001 {
		t.Fatalf("Sweep = %d, %v; want 12001", n, err)
	}
	left, _, _ := s.List(AuditFilter{}, 0, 10)
	if len(left) != 1 || left[0].Event != "keep" {
		t.Errorf("rows left = %+v", left)
	}
}

func TestAuditStore_NoUpdateOrDeleteOfRows(t *testing.T) {
	tp := reflect.TypeOf(&AuditStore{})
	for i := 0; i < tp.NumMethod(); i++ {
		name := tp.Method(i).Name
		if strings.HasPrefix(name, "Update") || strings.HasPrefix(name, "Delete") || strings.HasPrefix(name, "Set") {
			t.Errorf("AuditStore has %s: the audit log is append-only (only Sweep removes, by age)", name)
		}
	}
}
