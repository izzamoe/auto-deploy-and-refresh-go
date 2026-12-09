package store

import (
	"database/sql"
	"testing"
)

// Migration v3 (003 phase 1; data-model §1.1-§1.5 calls it v2, numbered before the
// merge with the release-provider v2 of PR #4): scoped API tokens, env secret
// flags, the audit log, idempotency keys and the new deploy_jobs columns. The tests
// mirror the v1 ones in migrate_additive_test.go.

// TestMigrateV3_ColumnsAndDefaults: every v3 column/table/index exists with the
// documented type, nullability and default, and a token row written by v1.18.0 reads
// back as legacy_full.
func TestMigrateV3_ColumnsAndDefaults(t *testing.T) {
	db := newHeadDB(t)
	if _, err := NewAPITokenStore(db); err != nil {
		t.Fatal(err)
	}
	// A token created by the v1.18.0 binary (its exact INSERT) before the upgrade.
	mustExec(t, db, `INSERT INTO api_tokens (id, user_id, name, token_hash, prefix, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		"t-old", "u1", "ci", "0123abcd", "abcd1234", "2026-12-01 10:00:00")

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	checkColumns(t, db, "api_tokens", []colWant{
		{name: "kind", typ: "TEXT", notNull: true, dflt: "'legacy_full'"},
		{name: "scopes", typ: "TEXT", notNull: true, dflt: "'[]'"},
		{name: "app_ids", typ: "TEXT", notNull: true, dflt: `'["*"]'`},
		{name: "expires_at", typ: "DATETIME"},
	})
	checkColumns(t, db, "deploy_jobs", []colWant{
		{name: "failure_code", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "started_at", typ: "DATETIME"},
		{name: "requested_by", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "config_version_id", typ: "INTEGER"},
	})
	checkColumns(t, db, "app_env_flags", []colWant{
		{name: "app_id", typ: "TEXT", notNull: true, pk: true},
		{name: "name", typ: "TEXT", notNull: true, pk: true},
		{name: "secret", typ: "INTEGER", notNull: true, dflt: "1"},
		{name: "updated_at", typ: "DATETIME", notNull: true, dflt: "CURRENT_TIMESTAMP"},
	})
	checkColumns(t, db, "audit_log", []colWant{
		{name: "id", typ: "INTEGER", pk: true},
		{name: "at", typ: "DATETIME", notNull: true, dflt: "CURRENT_TIMESTAMP"},
		{name: "actor_kind", typ: "TEXT", notNull: true},
		{name: "user_id", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "token_id", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "token_name", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "agent_name", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "agent_session", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "event", typ: "TEXT", notNull: true},
		{name: "app_id", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "target", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "params_json", typ: "TEXT", notNull: true, dflt: "'{}'"},
		{name: "outcome", typ: "TEXT", notNull: true},
		{name: "failure_code", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "request_id", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "ip", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "proposal_id", typ: "TEXT", notNull: true, dflt: "''"},
	})
	checkColumns(t, db, "idempotency_keys", []colWant{
		{name: "scope_key", typ: "TEXT", notNull: true, pk: true},
		{name: "idem_key", typ: "TEXT", notNull: true, pk: true},
		{name: "route", typ: "TEXT", notNull: true},
		{name: "request_sha256", typ: "TEXT", notNull: true},
		{name: "status_code", typ: "INTEGER", notNull: true},
		{name: "response_json", typ: "TEXT", notNull: true},
		{name: "created_at", typ: "DATETIME", notNull: true, dflt: "CURRENT_TIMESTAMP"},
	})
	auditIdx := indexNames(t, db, "audit_log")
	for _, name := range []string{"idx_audit_log_at", "idx_audit_log_app_at", "idx_audit_log_token_at"} {
		if !auditIdx[name] {
			t.Errorf("index %s is missing", name)
		}
	}
	if !indexNames(t, db, "idempotency_keys")["idx_idempotency_created"] {
		t.Error("index idx_idempotency_created is missing")
	}

	// The pre-upgrade token is legacy_full with the documented defaults (FR-007).
	var kind, scopes, appIDs string
	var expires any
	if err := db.QueryRow(`SELECT kind, scopes, app_ids, expires_at FROM api_tokens WHERE id = 't-old'`).Scan(&kind, &scopes, &appIDs, &expires); err != nil {
		t.Fatal(err)
	}
	if kind != "legacy_full" || scopes != "[]" || appIDs != `["*"]` || expires != nil {
		t.Errorf("old token after v3 = kind %q scopes %q app_ids %q expires %v, want legacy_full [] [\"*\"] NULL", kind, scopes, appIDs, expires)
	}

	// Version 3 is recorded with its name.
	var name string
	if err := db.QueryRow(`SELECT name FROM schema_migrations WHERE version = 3`).Scan(&name); err != nil {
		t.Fatalf("schema_migrations has no version 3: %v", err)
	}
	if name == "" {
		t.Error("version 3 has an empty name")
	}
}

// TestMigrateV3_OldQueriesStillWork replays the SQL of the v1.18.0 binary (copied from
// internal/store at 2fcd5fc) on a v3 database: the previous binary keeps working after
// the upgrade (NFR-007, NFR-014).
func TestMigrateV3_OldQueriesStillWork(t *testing.T) {
	db := newHeadDB(t)
	if _, err := NewAPITokenStore(db); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if !hasMigration(t, db, 3) {
		t.Fatal("migration v3 is not applied")
	}
	steps := []struct {
		name    string
		sql     string
		args    []any
		wantRow int // rows for a SELECT, -1 for Exec
	}{
		// api_token_store.go at 2fcd5fc
		{"token insert", `INSERT INTO api_tokens (id, user_id, name, token_hash, prefix, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			[]any{"t1", "u1", "ci", "hash-1", "abcd1234", "2026-12-01 10:00:00"}, -1},
		{"token list", `SELECT id, user_id, name, token_hash, prefix, created_at, last_used_at, revoked_at FROM api_tokens WHERE user_id = ? ORDER BY created_at DESC, id`, []any{"u1"}, 1},
		{"token find", `SELECT id, user_id, name, token_hash, prefix, created_at, last_used_at, revoked_at FROM api_tokens WHERE token_hash = ? AND revoked_at IS NULL`, []any{"hash-1"}, 1},
		{"token used", `UPDATE api_tokens SET last_used_at = ? WHERE id = ?`, []any{"2026-12-02 10:00:00", "t1"}, -1},
		{"token revoke", `UPDATE api_tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ? AND user_id = ?`, []any{"2026-12-03 10:00:00", "t1", "u1"}, -1},

		// apps + deploy_jobs (queue.go / app_store.go at 2fcd5fc)
		{"app insert", `INSERT INTO apps (id, name, webhook_secret_hash, binary_path, service_name, github_repo, artifact_name) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			[]any{"a1", "app", "wh1", "/opt/a/a", "a.service", "o/r", "a"}, -1},
		{"job webhook", `INSERT INTO deploy_jobs (id, seq, app_id, tag, status, trigger_type) VALUES (?, (SELECT COALESCE(MAX(seq), 0) + 1 FROM deploy_jobs), ?, ?, 'pending', 'webhook')`, []any{"j1", "a1", "v1"}, -1},
		{"job retry", `INSERT INTO deploy_jobs (id, seq, app_id, tag, status, trigger_type, retry_of_job_id) VALUES (?, (SELECT COALESCE(MAX(seq), 0) + 1 FROM deploy_jobs), ?, ?, 'pending', 'manual_retry', ?)`, []any{"j2", "a1", "v2", "j1"}, -1},
		{"job start", `UPDATE deploy_jobs SET status = 'in_progress', updated_at = CURRENT_TIMESTAMP WHERE id = ?`, []any{"j1"}, -1},
		{"job finish", `UPDATE deploy_jobs SET status = ?, error_msg = ?, download_bytes = ?, download_duration_ms = ?, download_speed_bps = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND status IN ('in_progress', 'cancel_requested')`,
			[]any{"failed", "boom", 10, 20, 0.5, "j1"}, -1},
		{"job rolled back", `UPDATE deploy_jobs SET rolled_back = 1 WHERE id = ?`, []any{"j1"}, -1},
		{"history", `SELECT id, app_id, tag, status, trigger_type, COALESCE(retry_of_job_id, ''), COALESCE(error_msg, ''), download_bytes, download_duration_ms, download_speed_bps, created_at, updated_at FROM deploy_jobs ORDER BY seq DESC`, nil, 2},
		{"recover stale", `UPDATE deploy_jobs SET status = 'failed', error_msg = 'recovered: process crashed', updated_at = CURRENT_TIMESTAMP WHERE status IN ('in_progress', 'cancel_requested')`, nil, -1},

		// app_env (app_env_store.go at 2fcd5fc)
		{"env set", `INSERT INTO app_env (app_id, vars, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP) ON CONFLICT(app_id) DO UPDATE SET vars = excluded.vars, updated_at = CURRENT_TIMESTAMP`, []any{"a1", `[{"Name":"A","Value":"b"}]`}, -1},
		{"env get", `SELECT vars FROM app_env WHERE app_id = ?`, []any{"a1"}, 1},
		{"delete jobs", `DELETE FROM deploy_jobs WHERE app_id = ?`, []any{"a1"}, -1},
		{"delete app", `DELETE FROM apps WHERE id = ?`, []any{"a1"}, -1},
	}
	for _, s := range steps {
		if s.wantRow < 0 {
			if _, err := db.Exec(s.sql, s.args...); err != nil {
				t.Fatalf("%s: %v\n%s", s.name, err, s.sql)
			}
			continue
		}
		if rows := scanAll(t, db, s.sql, s.args...); len(rows) != s.wantRow {
			t.Fatalf("%s: got %d rows, want %d\n%s", s.name, len(rows), s.wantRow, s.sql)
		}
	}
	// A token inserted by the old binary on the v3 schema is legacy_full.
	var kind string
	if err := db.QueryRow(`SELECT kind FROM api_tokens WHERE id = 't1'`).Scan(&kind); err != nil || kind != "legacy_full" {
		t.Fatalf("token written by the old binary: kind=%q err=%v, want legacy_full", kind, err)
	}
}

// TestMigrateV3_OlderBinariesIgnoreV3: a registry that only knows v1 (the v1.18.0
// binary) or v1+v2 (the release-provider build of PR #4) runs without error against a
// v3 database and records nothing.
func TestMigrateV3_OlderBinariesIgnoreV3(t *testing.T) {
	db := newHeadDB(t)
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if !hasMigration(t, db, 3) {
		t.Fatal("migration v3 is not applied")
	}
	before := appliedMigrations(t, db)
	for _, n := range []int{1, 2} {
		if err := migrateWith(db, migrations[:n]); err != nil {
			t.Fatalf("v1..v%d registry on a v3 DB: %v", n, err)
		}
		if after := appliedMigrations(t, db); len(after) != len(before) {
			t.Fatalf("v1..v%d registry changed schema_migrations: %v -> %v", n, before, after)
		}
	}
}

// TestMigrateV3_PartialResume: some v3 objects already exist (an interrupted earlier
// attempt outside a transaction); v3 completes without error.
func TestMigrateV3_PartialResume(t *testing.T) {
	db := newHeadDB(t)
	// v1 and v2 only (v1 creates api_tokens); no NewAPITokenStore here: since T021
	// its constructor adds the v3 token columns itself.
	if err := migrateWith(db, migrations[:2]); err != nil {
		t.Fatalf("v1+v2: %v", err)
	}
	mustExec(t, db, `ALTER TABLE api_tokens ADD COLUMN kind TEXT NOT NULL DEFAULT 'legacy_full'`)
	mustExec(t, db, `ALTER TABLE deploy_jobs ADD COLUMN failure_code TEXT NOT NULL DEFAULT ''`)
	mustExec(t, db, `CREATE TABLE IF NOT EXISTS app_env_flags (app_id TEXT NOT NULL, name TEXT NOT NULL, secret INTEGER NOT NULL DEFAULT 1, updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, PRIMARY KEY (app_id, name))`)
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate on a partially migrated v3 DB: %v", err)
	}
	if !hasMigration(t, db, 3) {
		t.Fatal("migration v3 is not recorded")
	}
	for table, col := range map[string]string{"api_tokens": "expires_at", "deploy_jobs": "requested_by", "audit_log": "outcome", "idempotency_keys": "idem_key"} {
		if _, ok := tableColumns(t, db, table)[col]; !ok {
			t.Errorf("%s.%s is missing after resume", table, col)
		}
	}
}

// hasMigration reports whether schema_migrations records version v.
func hasMigration(t *testing.T, db *sql.DB, v int) bool {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, v).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}
