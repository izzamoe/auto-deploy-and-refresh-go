package store

import (
	"testing"
)

// Migration v4 (003 phase 2; data-model §1.6-§1.9 calls it v3, numbered before the
// merge with the release-provider v2 of PR #4): proposals, app config versions,
// the release cache and agent feedback. Expand-only: new tables and indexes, nothing
// existing is touched, so the v1.18.0, the release-provider (PR #4) and the phase-1
// binaries keep working.

func TestMigrateV4_TablesAndDefaults(t *testing.T) {
	db := newHeadDB(t)
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if !hasMigration(t, db, 4) {
		t.Fatal("migration v4 is not applied")
	}
	checkColumns(t, db, "proposals", []colWant{
		{name: "id", typ: "TEXT", pk: true},
		{name: "action", typ: "TEXT", notNull: true},
		{name: "app_id", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "params_json", typ: "TEXT", notNull: true},
		{name: "secret_payload", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "reason", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "action_hash", typ: "TEXT", notNull: true},
		{name: "state_fingerprint", typ: "TEXT", notNull: true},
		{name: "class", typ: "TEXT", notNull: true},
		{name: "status", typ: "TEXT", notNull: true, dflt: "'pending'"},
		{name: "created_by_token", typ: "TEXT", notNull: true},
		{name: "created_at", typ: "DATETIME", notNull: true, dflt: "CURRENT_TIMESTAMP"},
		{name: "expires_at", typ: "DATETIME", notNull: true},
		{name: "decided_by_user", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "decided_at", typ: "DATETIME"},
		{name: "reauth_at", typ: "DATETIME"},
		{name: "executed_at", typ: "DATETIME"},
		{name: "result_json", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "failure_code", typ: "TEXT", notNull: true, dflt: "''"},
	})
	checkColumns(t, db, "app_config_versions", []colWant{
		{name: "id", typ: "INTEGER", pk: true},
		{name: "app_id", typ: "TEXT", notNull: true},
		{name: "created_at", typ: "DATETIME", notNull: true, dflt: "CURRENT_TIMESTAMP"},
		{name: "env_json", typ: "TEXT", notNull: true},
		{name: "flags_json", typ: "TEXT", notNull: true},
		{name: "args_json", typ: "TEXT", notNull: true},
		{name: "unit_sha256", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "source", typ: "TEXT", notNull: true},
		{name: "job_id", typ: "TEXT", notNull: true, dflt: "''"},
	})
	checkColumns(t, db, "release_cache", []colWant{
		{name: "app_id", typ: "TEXT", notNull: true, pk: true},
		{name: "tag", typ: "TEXT", notNull: true, pk: true},
		{name: "sha256", typ: "TEXT", notNull: true},
		{name: "size_bytes", typ: "INTEGER", notNull: true},
		{name: "path", typ: "TEXT", notNull: true},
		{name: "created_at", typ: "DATETIME", notNull: true, dflt: "CURRENT_TIMESTAMP"},
		{name: "last_used_at", typ: "DATETIME", notNull: true, dflt: "CURRENT_TIMESTAMP"},
	})
	checkColumns(t, db, "agent_feedback", []colWant{
		{name: "id", typ: "INTEGER", pk: true},
		{name: "token_id", typ: "TEXT", notNull: true},
		{name: "request_id", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "text", typ: "TEXT", notNull: true},
		{name: "created_at", typ: "DATETIME", notNull: true, dflt: "CURRENT_TIMESTAMP"},
	})
	for table, idx := range map[string]string{
		"proposals":           "idx_proposals_status",
		"app_config_versions": "idx_app_config_versions_app",
	} {
		if !indexNames(t, db, table)[idx] {
			t.Errorf("index %s on %s is missing", idx, table)
		}
	}
	if !indexNames(t, db, "proposals")["idx_proposals_app"] {
		t.Error("index idx_proposals_app is missing")
	}
	var name string
	if err := db.QueryRow(`SELECT name FROM schema_migrations WHERE version = 4`).Scan(&name); err != nil || name == "" {
		t.Fatalf("version 4 is not recorded with a name: %q %v", name, err)
	}
}

// TestMigrateV4_FeedbackDedupe: UNIQUE (token_id, request_id) is the dedup key of feedback.
func TestMigrateV4_FeedbackDedupe(t *testing.T) {
	db := newHeadDB(t)
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO agent_feedback (token_id, request_id, text) VALUES ('t1', 'r1', 'a')`)
	if _, err := db.Exec(`INSERT INTO agent_feedback (token_id, request_id, text) VALUES ('t1', 'r1', 'b')`); err == nil {
		t.Fatal("a second feedback row with the same (token_id, request_id) was accepted")
	}
}

// TestMigrateV4_OldQueriesStillWork: the SQL of the previous binaries (v1.18.0 and
// phase 1) runs on a v4 database; a v3-only registry ignores v4 and records nothing.
func TestMigrateV4_OldQueriesStillWork(t *testing.T) {
	db := newHeadDB(t)
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO apps (id, name, webhook_secret_hash, binary_path, service_name, github_repo, artifact_name) VALUES ('a1', 'app', 'wh1', '/opt/a/a', 'a.service', 'o/r', 'a')`)
	mustExec(t, db, `INSERT INTO deploy_jobs (id, seq, app_id, tag, status, trigger_type) VALUES ('j1', (SELECT COALESCE(MAX(seq), 0) + 1 FROM deploy_jobs), 'a1', 'v1', 'pending', 'webhook')`)
	mustExec(t, db, `UPDATE deploy_jobs SET status = 'in_progress', updated_at = CURRENT_TIMESTAMP WHERE id = 'j1'`)
	mustExec(t, db, `UPDATE deploy_jobs SET status = 'succeeded', updated_at = CURRENT_TIMESTAMP WHERE id = 'j1' AND status IN ('in_progress', 'cancel_requested')`)
	if rows := scanAll(t, db, `SELECT id, app_id, tag, status FROM deploy_jobs ORDER BY seq DESC`); len(rows) != 1 {
		t.Fatalf("history after v4: %d rows, want 1", len(rows))
	}
	before := appliedMigrations(t, db)
	if len(before) < 4 {
		t.Fatalf("applied migrations = %v, want at least 4", before)
	}
	if err := migrateWith(db, migrations[:3]); err != nil {
		t.Fatalf("v3-only registry on a v4 DB: %v", err)
	}
	if after := appliedMigrations(t, db); len(after) != len(before) {
		t.Fatalf("v3-only registry changed schema_migrations: %v -> %v", before, after)
	}
}

// TestMigrateV4_PartialResume: an interrupted earlier attempt left some v4 tables; v4
// completes and records itself.
func TestMigrateV4_PartialResume(t *testing.T) {
	db := newHeadDB(t)
	if err := migrateWith(db, migrations[:3]); err != nil {
		t.Fatalf("v1..v3: %v", err)
	}
	mustExec(t, db, `CREATE TABLE IF NOT EXISTS release_cache (app_id TEXT NOT NULL, tag TEXT NOT NULL, sha256 TEXT NOT NULL, size_bytes INTEGER NOT NULL, path TEXT NOT NULL, created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, last_used_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, PRIMARY KEY (app_id, tag))`)
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate on a partially migrated v4 DB: %v", err)
	}
	if !hasMigration(t, db, 4) {
		t.Fatal("migration v4 is not recorded")
	}
	for _, table := range []string{"proposals", "app_config_versions", "agent_feedback"} {
		if len(tableColumns(t, db, table)) == 0 {
			t.Errorf("table %s is missing after resume", table)
		}
	}
}
