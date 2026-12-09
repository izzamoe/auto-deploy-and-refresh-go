package main

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 FR-020 (Q15): the sweeper keeps AUDIT_RETENTION_DAYS of audit rows.
func TestAuditSweep_KeepsRetentionDays(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "sweep.db"))
	must(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	audit, err := store.NewAuditStore(db)
	must(t, err)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	for _, age := range []int{91, 89, 1} {
		must(t, audit.Append(&store.AuditEntry{At: now.AddDate(0, 0, -age), ActorKind: "system", Event: "x", Outcome: "ok"}))
	}
	n, err := sweepAuditOnce(audit, now, 90)
	if err != nil || n != 1 {
		t.Fatalf("sweep = %d, %v; want the one row older than 90 days", n, err)
	}
	rows, _, _ := audit.List(store.AuditFilter{}, 0, 10)
	if len(rows) != 2 {
		t.Errorf("rows left = %d, want 2", len(rows))
	}
}
