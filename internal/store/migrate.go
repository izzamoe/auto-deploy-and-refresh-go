package store

import (
	"database/sql"
	"fmt"
)

// migration is one forward-only, additive schema step. Versions are consecutive
// integers starting at 1; each step runs in its own transaction and is recorded
// in schema_migrations only when it commits.
//
// Release rule (FR-140, data-model §0): migrations are expand-only. They add
// tables and columns with defaults and never DROP, RENAME or rebuild a table, so
// the previous binary keeps starting on a migrated database.
type migration struct {
	version int
	name    string
	up      func(tx *sql.Tx) error
}

// migrations is the ordered registry applied by Migrate.
var migrations = []migration{
	{version: 1, name: "additive hardening schema: sessions, api tokens, app/job columns", up: migrateV1Additive},
	{version: 2, name: "release provider: apps.provider, gitlab_config", up: migrateV2Provider},
	// 003 agent-native: numbered after the release-provider step of PR #4, which live
	// databases already record as version 2 (HANDOFF §6e). Before the merge these were
	// versions 2, 3 and 4 on the 003 branch; no database outside tests ever recorded them.
	{version: 3, name: "agent-native phase 1: scoped tokens, env flags, audit log, idempotency, job failure codes", up: migrateV3AgentNativePhase1},
	{version: 4, name: "agent-native phase 2: proposals, config versions, release cache, agent feedback", up: migrateV4AgentNativePhase2},
	{version: 5, name: "agent-native phase 3: startup/soak/staging policy, manifest plans, outgoing webhooks", up: migrateV5AgentNativePhase3},
}

// columnAdd is one ALTER TABLE ... ADD COLUMN of data-model §2.
type columnAdd struct {
	table, column, definition string
}

// v1Columns lists data-model §2 verbatim. Every NOT NULL column has a DEFAULT, so
// rows written by the previous binary stay valid and the previous binary can keep
// running on the migrated database (it never names these columns).
var v1Columns = []columnAdd{
	{"admin_users", "token_version", "token_version INTEGER NOT NULL DEFAULT 0"},
	{"apps", "run_as_user", "run_as_user TEXT NOT NULL DEFAULT ''"},
	{"apps", "hardening", "hardening INTEGER NOT NULL DEFAULT 0"},
	{"apps", "health_url", "health_url TEXT NOT NULL DEFAULT ''"},
	{"apps", "require_digest", "require_digest INTEGER NOT NULL DEFAULT 0"},
	{"apps", "is_self", "is_self INTEGER NOT NULL DEFAULT 0"},
	{"deploy_jobs", "rolled_back", "rolled_back INTEGER NOT NULL DEFAULT 0"},
	{"deploy_jobs", "artifact_sha256", "artifact_sha256 TEXT NOT NULL DEFAULT ''"},
	{"deploy_jobs", "artifact_verified", "artifact_verified INTEGER NOT NULL DEFAULT 0"},
	{"deploy_jobs", "finished_at", "finished_at DATETIME"},
	{"deploy_jobs", "phase_at_end", "phase_at_end TEXT NOT NULL DEFAULT ''"},
}

const (
	adminSessionsDDL = `CREATE TABLE IF NOT EXISTS admin_sessions (
		id                  TEXT PRIMARY KEY,
		user_id             TEXT NOT NULL,
		created_at          DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		last_seen_at        DATETIME NOT NULL,
		expires_at          DATETIME NOT NULL,
		absolute_expires_at DATETIME NOT NULL,
		revoked_at          DATETIME,
		ip                  TEXT NOT NULL DEFAULT '',
		user_agent          TEXT NOT NULL DEFAULT ''
	)`
	adminSessionsIndexDDL = `CREATE INDEX IF NOT EXISTS idx_admin_sessions_user_id ON admin_sessions(user_id)`
	apiTokensDDL          = `CREATE TABLE IF NOT EXISTS api_tokens (
		id           TEXT PRIMARY KEY,
		user_id      TEXT NOT NULL,
		name         TEXT NOT NULL,
		token_hash   TEXT NOT NULL UNIQUE,
		prefix       TEXT NOT NULL,
		created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		last_used_at DATETIME,
		revoked_at   DATETIME
	)`
)

// v1Statements are the new tables (data-model §1.2, §1.3) and indexes. All are
// IF NOT EXISTS so the step is safe on a partially migrated database. The session
// and token stores run the same DDL from their constructors, so a store works even
// before Migrate has run.
var v1Statements = []string{
	adminSessionsDDL,
	adminSessionsIndexDDL,
	apiTokensDDL,
	`CREATE INDEX IF NOT EXISTS idx_deploy_jobs_created_at ON deploy_jobs(created_at)`,
}

func migrateV1Additive(tx *sql.Tx) error {
	for _, c := range v1Columns {
		if err := addColumnIfMissing(tx, c.table, c.column, c.definition); err != nil {
			return err
		}
	}
	for _, stmt := range v1Statements {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("%w (statement: %.60s)", err, stmt)
		}
	}
	return nil
}

// v2Columns adds the per-app release provider (specs/003). The DEFAULT keeps every
// existing row a GitHub app, and the previous binary never names the column, so it
// keeps starting and deploying on the migrated database.
var v2Columns = []columnAdd{
	{"apps", "provider", "provider TEXT NOT NULL DEFAULT 'github'"},
}

// gitlabConfigDDL is the single-row GitLab settings table (id = 'config'). The
// GitLabConfigStore runs the same DDL from its constructor, so it works before
// Migrate has run.
const gitlabConfigDDL = `CREATE TABLE IF NOT EXISTS gitlab_config (
	id         TEXT PRIMARY KEY,
	base_url   TEXT NOT NULL DEFAULT 'https://gitlab.com',
	token      TEXT NOT NULL DEFAULT '',
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
)`

func migrateV2Provider(tx *sql.Tx) error {
	for _, c := range v2Columns {
		if err := addColumnIfMissing(tx, c.table, c.column, c.definition); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(gitlabConfigDDL); err != nil {
		return fmt.Errorf("%w (statement: create gitlab_config)", err)
	}
	return nil
}

// Migrations 3, 4 and 5 are the 003 agent-native phases 1, 2 and 3. specs/003
// data-model.md predates the merge with the release-provider step and calls them v2, v3
// and v4; its section numbers below are unchanged.

// v3Columns are the 003 phase-1 columns (data-model §1.1, §1.5). Same rule as v1:
// nullable or NOT NULL with a DEFAULT, so v1.18.0 keeps inserting rows unchanged and
// an old token row reads back as kind 'legacy_full'.
var v3Columns = []columnAdd{
	{"api_tokens", "kind", "kind TEXT NOT NULL DEFAULT 'legacy_full'"},
	{"api_tokens", "scopes", "scopes TEXT NOT NULL DEFAULT '[]'"},
	{"api_tokens", "app_ids", `app_ids TEXT NOT NULL DEFAULT '["*"]'`},
	{"api_tokens", "expires_at", "expires_at DATETIME"},
	{"deploy_jobs", "failure_code", "failure_code TEXT NOT NULL DEFAULT ''"},
	{"deploy_jobs", "started_at", "started_at DATETIME"},
	{"deploy_jobs", "requested_by", "requested_by TEXT NOT NULL DEFAULT ''"},
	{"deploy_jobs", "config_version_id", "config_version_id INTEGER"},
}

// v3Statements are the new phase-1 tables and indexes (data-model §1.2-§1.4).
var v3Statements = []string{
	appEnvFlagsDDL, // env_flags_store.go (one definition for Migrate and the store)
	auditLogDDL,    // audit_store.go (one definition for Migrate and the store)
	auditLogIndexes[0], auditLogIndexes[1], auditLogIndexes[2],
	`CREATE TABLE IF NOT EXISTS idempotency_keys (
		scope_key      TEXT NOT NULL,
		idem_key       TEXT NOT NULL,
		route          TEXT NOT NULL,
		request_sha256 TEXT NOT NULL,
		status_code    INTEGER NOT NULL,
		response_json  TEXT NOT NULL,
		created_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (scope_key, idem_key)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_idempotency_created ON idempotency_keys(created_at)`,
}

// v4Statements are the 003 phase-2 tables and indexes (data-model §1.6-§1.9). All new:
// nothing existing is altered, so the earlier binaries keep working on the database.
var v4Statements = []string{
	proposalsDDL,
	`CREATE INDEX IF NOT EXISTS idx_proposals_status ON proposals(status, expires_at)`,
	`CREATE INDEX IF NOT EXISTS idx_proposals_app ON proposals(app_id, created_at)`,
	appConfigVersionsDDL,
	`CREATE INDEX IF NOT EXISTS idx_app_config_versions_app ON app_config_versions(app_id, id)`,
	releaseCacheDDL,
	agentFeedbackDDL,
}

const (
	proposalsDDL = `CREATE TABLE IF NOT EXISTS proposals (
		id                TEXT PRIMARY KEY,
		action            TEXT NOT NULL,
		app_id            TEXT NOT NULL DEFAULT '',
		params_json       TEXT NOT NULL,
		secret_payload    TEXT NOT NULL DEFAULT '',
		reason            TEXT NOT NULL DEFAULT '',
		action_hash       TEXT NOT NULL,
		state_fingerprint TEXT NOT NULL,
		class             TEXT NOT NULL,
		status            TEXT NOT NULL DEFAULT 'pending',
		created_by_token  TEXT NOT NULL,
		created_at        DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		expires_at        DATETIME NOT NULL,
		decided_by_user   TEXT NOT NULL DEFAULT '',
		decided_at        DATETIME,
		reauth_at         DATETIME,
		executed_at       DATETIME,
		result_json       TEXT NOT NULL DEFAULT '',
		failure_code      TEXT NOT NULL DEFAULT ''
	)`
	appConfigVersionsDDL = `CREATE TABLE IF NOT EXISTS app_config_versions (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		app_id      TEXT NOT NULL,
		created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		env_json    TEXT NOT NULL,
		flags_json  TEXT NOT NULL,
		args_json   TEXT NOT NULL,
		unit_sha256 TEXT NOT NULL DEFAULT '',
		source      TEXT NOT NULL,
		job_id      TEXT NOT NULL DEFAULT ''
	)`
	releaseCacheDDL = `CREATE TABLE IF NOT EXISTS release_cache (
		app_id       TEXT NOT NULL,
		tag          TEXT NOT NULL,
		sha256       TEXT NOT NULL,
		size_bytes   INTEGER NOT NULL,
		path         TEXT NOT NULL,
		created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		last_used_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (app_id, tag)
	)`
	agentFeedbackDDL = `CREATE TABLE IF NOT EXISTS agent_feedback (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		token_id   TEXT NOT NULL,
		request_id TEXT NOT NULL DEFAULT '',
		text       TEXT NOT NULL,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		UNIQUE (token_id, request_id)
	)`
)

// v5Columns are the 003 phase-3 per-app policy columns (data-model §1.10). Every one
// is NOT NULL with a DEFAULT, so v1.18.0 keeps inserting app rows unchanged.
var v5Columns = []columnAdd{
	{"apps", "startup_timeout_sec", "startup_timeout_sec INTEGER NOT NULL DEFAULT 30"},
	{"apps", "soak_sec", "soak_sec INTEGER NOT NULL DEFAULT 0"},
	{"apps", "staging_app_id", "staging_app_id TEXT NOT NULL DEFAULT ''"},
	{"apps", "require_staging_pass", "require_staging_pass INTEGER NOT NULL DEFAULT 0"},
}

// v5Statements are the 003 phase-3 tables (data-model §1.11, §1.12), all new.
var v5Statements = []string{
	manifestPlansDDL,
	outgoingWebhooksDDL,
}

const (
	manifestPlansDDL = `CREATE TABLE IF NOT EXISTS manifest_plans (
		id                TEXT PRIMARY KEY,
		app_id            TEXT NOT NULL DEFAULT '',
		manifest_yaml     TEXT NOT NULL,
		changes_json      TEXT NOT NULL,
		state_fingerprint TEXT NOT NULL,
		created_by_token  TEXT NOT NULL DEFAULT '',
		created_at        DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		expires_at        DATETIME NOT NULL,
		applied_at        DATETIME
	)`
	outgoingWebhooksDDL = `CREATE TABLE IF NOT EXISTS outgoing_webhooks (
		id          TEXT PRIMARY KEY,
		url         TEXT NOT NULL,
		secret      TEXT NOT NULL,
		events      TEXT NOT NULL DEFAULT '["deploy.finished","proposal.created","crashloop.detected"]',
		enabled     INTEGER NOT NULL DEFAULT 1,
		created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		last_status INTEGER NOT NULL DEFAULT 0,
		last_error  TEXT NOT NULL DEFAULT ''
	)`
)

// migrateV5AgentNativePhase3 adds the per-app policy columns and the phase-3 tables.
// Expand-only, like every step (data-model §0).
func migrateV5AgentNativePhase3(tx *sql.Tx) error {
	for _, c := range v5Columns {
		if err := addColumnIfMissing(tx, c.table, c.column, c.definition); err != nil {
			return err
		}
	}
	for _, stmt := range v5Statements {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("%w (statement: %.60s)", err, stmt)
		}
	}
	return nil
}

// migrateV4AgentNativePhase2 creates the phase-2 tables.
func migrateV4AgentNativePhase2(tx *sql.Tx) error {
	for _, stmt := range v4Statements {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("%w (statement: %.60s)", err, stmt)
		}
	}
	return nil
}

// ensureColumns adds the v3 (003 phase-1) columns of one table that are still missing,
// with the exact definitions of migration v3 (single source). Stores call it from their
// constructors so they also work on a database that Migrate has not touched (tests,
// and the start order of main, where some stores are built before Migrate); Migrate
// itself then finds the columns present (addColumnIfMissing is idempotent).
func ensureColumns(db *sql.DB, table string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // no-op after Commit
	for _, c := range v3Columns {
		if c.table != table {
			continue
		}
		if err := addColumnIfMissing(tx, c.table, c.column, c.definition); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// migrateV3AgentNativePhase1 is expand-only: ADD COLUMN and CREATE ... IF NOT EXISTS, no
// DROP/RENAME/CHECK (data-model §0). New timestamps are written by the stores as
// SQLite "YYYY-MM-DD HH:MM:SS" UTC (LV-10).
func migrateV3AgentNativePhase1(tx *sql.Tx) error {
	for _, c := range v3Columns {
		if err := addColumnIfMissing(tx, c.table, c.column, c.definition); err != nil {
			return err
		}
	}
	for _, stmt := range v3Statements {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("%w (statement: %.60s)", err, stmt)
		}
	}
	return nil
}

// Migrate applies every pending migration. It must run after the stores that own
// the base tables (apps, admin_users, deploy_jobs) have created them, because
// migrations ALTER those tables. It is idempotent: already recorded versions are
// skipped, so a restart re-runs nothing.
func Migrate(db *sql.DB) error {
	if err := migrateWith(db, migrations); err != nil {
		return err
	}
	// 003 FR-029: a duplicate active job the first start after the upgrade demoted (before
	// the failure_code column existed) gets its code. Idempotent.
	if _, err := db.Exec(`UPDATE deploy_jobs SET failure_code = 'superseded'
		 WHERE failure_code = '' AND status = 'failed' AND error_msg = 'superseded: duplicate active job removed during migration'`); err != nil {
		return fmt.Errorf("migrate: superseded failure codes: %w", err)
	}
	return nil
}

// validateMigrations requires versions 1..N in strictly consecutive order, a
// non-empty name and a non-nil up function.
func validateMigrations(ms []migration) error {
	for i, m := range ms {
		want := i + 1
		if m.version != want {
			return fmt.Errorf("migrations: entry %d has version %d, want %d (versions must be consecutive from 1)", i, m.version, want)
		}
		if m.name == "" {
			return fmt.Errorf("migrations: version %d has an empty name", m.version)
		}
		if m.up == nil {
			return fmt.Errorf("migrations: version %d has no up function", m.version)
		}
	}
	return nil
}

func migrateWith(db *sql.DB, ms []migration) error {
	if err := validateMigrations(ms); err != nil {
		return err
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		name       TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("migrate: create schema_migrations: %w", err)
	}

	applied, err := appliedVersions(db)
	if err != nil {
		return err
	}
	for _, m := range ms {
		if applied[m.version] {
			continue
		}
		if err := applyMigration(db, m); err != nil {
			return err
		}
	}
	return nil
}

// appliedVersions reads the recorded versions and closes the cursor before any
// migration runs (the pool is a single connection in production).
func appliedVersions(db *sql.DB) (map[int]bool, error) {
	rows, err := db.Query(`SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("migrate: read schema_migrations: %w", err)
	}
	defer rows.Close()
	applied := make(map[int]bool)
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("migrate: scan schema_migrations: %w", err)
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("migrate: iterate schema_migrations: %w", err)
	}
	return applied, nil
}

func applyMigration(db *sql.DB, m migration) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("migrate: begin version %d (%s): %w", m.version, m.name, err)
	}
	defer tx.Rollback() // no-op after Commit

	// Another process may have applied it between our read and this transaction.
	var done int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, m.version).Scan(&done); err != nil {
		return fmt.Errorf("migrate: check version %d (%s): %w", m.version, m.name, err)
	}
	if done > 0 {
		return nil
	}
	if err := m.up(tx); err != nil {
		return fmt.Errorf("migrate: apply version %d (%s): %w", m.version, m.name, err)
	}
	if _, err := tx.Exec(`INSERT INTO schema_migrations (version, name) VALUES (?, ?)`, m.version, m.name); err != nil {
		return fmt.Errorf("migrate: record version %d (%s): %w", m.version, m.name, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("migrate: commit version %d (%s): %w", m.version, m.name, err)
	}
	return nil
}

// addColumnIfMissing runs `ALTER TABLE <table> ADD COLUMN <definition>` unless
// the column already exists. It checks PRAGMA table_info instead of matching the
// "duplicate column" error text. definition is "<name> <type> ..." and is
// compiled-in DDL, never user input.
func addColumnIfMissing(tx *sql.Tx, table, column, definition string) error {
	rows, err := tx.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return fmt.Errorf("inspect %s: %w", table, err)
	}
	found, hasTable := false, false
	for rows.Next() {
		hasTable = true
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return fmt.Errorf("inspect %s: %w", table, err)
		}
		if name == column {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("inspect %s: %w", table, err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("inspect %s: %w", table, err)
	}
	if !hasTable {
		return fmt.Errorf("table %s does not exist (construct its store before Migrate)", table)
	}
	if found {
		return nil
	}
	if _, err := tx.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + definition); err != nil {
		return fmt.Errorf("add column %s.%s: %w", table, column, err)
	}
	return nil
}
