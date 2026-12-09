package store

import (
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// Migration v2 is the release-provider step of PR #4 (apps.provider, gitlab_config). Live
// databases (office) already record it as version 2, so the 003 agent-native migrations are
// numbered after it: v3, v4 and v5 (HANDOFF §6e). These tests prove the merged registry
// upgrades both real starting points without losing a row:
//
//	(i)   a database written by the PR #4 build (versions 1 and 2) -> v5;
//	(ii)  a database written by v1.18.0 (version 1 only) -> v2 -> v5;
//	(iii) Migrate is idempotent on the result;
//	(iv)  the PR #4 build keeps working on a v5 database (it only finds added columns/tables).

// pr4MigrationNames are the v1 and v2 entries exactly as the PR #4 build (35bdbf6) records
// them in schema_migrations; the merged registry must not change them.
var pr4MigrationNames = map[int]string{
	1: "additive hardening schema: sessions, api tokens, app/job columns",
	2: "release provider: apps.provider, gitlab_config",
}

// appsBaseDDL is the apps table as v1.18.0 and the PR #4 build create it (NewAppStore
// before any ALTER). The 003 NewAppStore adds the phase-3 policy columns on top, so it
// cannot be used to build an older database.
const appsBaseDDL = `CREATE TABLE IF NOT EXISTS apps (
		id                  TEXT PRIMARY KEY,
		name                TEXT NOT NULL,
		webhook_secret_hash TEXT NOT NULL UNIQUE,
		binary_path         TEXT NOT NULL UNIQUE,
		service_name        TEXT NOT NULL UNIQUE,
		github_repo         TEXT NOT NULL,
		artifact_name       TEXT NOT NULL,
		enabled             INTEGER NOT NULL DEFAULT 1,
		created_at          DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at          DATETIME DEFAULT CURRENT_TIMESTAMP
	)`

// newOlderBinaryDB builds the database an older binary leaves behind: the base tables of
// the stores those binaries construct (unchanged by 003 except apps and api_tokens, which
// are created here without the 003 columns) and the first n versioned migrations. n = 1
// is v1.18.0, n = 2 the PR #4 build.
func newOlderBinaryDB(t *testing.T, n int) *sql.DB {
	t.Helper()
	db := newTestDB(t)
	q, err := NewDeployQueue(db, 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Migrate(); err != nil {
		t.Fatalf("queue migrate: %v", err)
	}
	mustExec(t, db, appsBaseDDL)
	if _, err := NewAdminUserStore(db); err != nil {
		t.Fatal(err)
	}
	if _, err := NewAppEnvStore(db); err != nil {
		t.Fatal(err)
	}
	if _, err := NewAppArgsStore(db); err != nil {
		t.Fatal(err)
	}
	if _, err := NewGitHubConfigStore(db); err != nil {
		t.Fatal(err)
	}
	if _, err := NewTelegramConfigStore(db); err != nil {
		t.Fatal(err)
	}
	if _, err := NewAdminSessionStore(db); err != nil {
		t.Fatal(err)
	}
	// The registry of the older binary itself (35bdbf6 internal/store/migrate.go), not the
	// merged one: the fixture must not depend on the code under test.
	older := []migration{
		{version: 1, name: pr4MigrationNames[1], up: migrateV1Additive},
		{version: 2, name: pr4MigrationNames[2], up: migrateV2Provider},
	}
	if err := migrateWith(db, older[:n]); err != nil {
		t.Fatalf("migrations 1..%d: %v", n, err)
	}
	return db
}

// seedOlderBinaryData writes rows with the exact SQL of the older binaries (v1.18.0 store
// code at 2fcd5fc; with provider the PR #4 store code at 35bdbf6): apps, settings, env,
// args, jobs with the v1 job columns, a legacy API token, a session, the GitHub settings
// and, for the PR #4 build, a GitLab app and the GitLab settings.
func seedOlderBinaryData(t *testing.T, db *sql.DB, withProvider bool) {
	t.Helper()
	if withProvider {
		mustExec(t, db, `INSERT INTO apps (id, name, webhook_secret_hash, binary_path, service_name, github_repo, artifact_name, provider)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, "a-gh", "gh-app", "hash-gh", "/opt/gh/gh", "gh.service", "owner/gh", "gh", "github")
		mustExec(t, db, `INSERT INTO apps (id, name, webhook_secret_hash, binary_path, service_name, github_repo, artifact_name, provider)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, "a-gl", "s3gw", "hash-gl", "/opt/s3gw/s3gw", "s3gw.service", "group/sub/s3gw", "s3gw", "gitlab")
		mustExec(t, db, `INSERT INTO gitlab_config (id, base_url, token, updated_at)
		 VALUES (?, ?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(id) DO UPDATE SET
		   base_url = excluded.base_url,
		   token = excluded.token,
		   updated_at = CURRENT_TIMESTAMP`, "config", "https://gitlab.example.test", "synthetic-gitlab-token")
	} else {
		mustExec(t, db, `INSERT INTO apps (id, name, webhook_secret_hash, binary_path, service_name, github_repo, artifact_name) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			"a-gh", "gh-app", "hash-gh", "/opt/gh/gh", "gh.service", "owner/gh", "gh")
	}
	mustExec(t, db, `UPDATE apps SET run_as_user = ?, hardening = ?, health_url = ?, require_digest = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		"svc", 1, "http://127.0.0.1:8080/health", 1, "a-gh")
	mustExec(t, db, `INSERT INTO app_env (app_id, vars, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)`, "a-gh", `[{"Name":"MODE","Value":"synthetic"}]`)
	mustExec(t, db, `INSERT INTO app_args (app_id, args, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)`, "a-gh", `["--port","8080"]`)
	for i, j := range []struct{ id, app, tag, status string }{
		{"j1", "a-gh", "v1.0.0", "succeeded"},
		{"j2", "a-gh", "v1.1.0", "failed"},
		{"j3", "a-gh", "v1.2.0", "pending"},
	} {
		mustExec(t, db, `INSERT INTO deploy_jobs (id, seq, app_id, tag, status, trigger_type) VALUES (?, (SELECT COALESCE(MAX(seq), 0) + 1 FROM deploy_jobs), ?, ?, 'pending', 'webhook')`, j.id, j.app, j.tag)
		if j.status != "pending" {
			mustExec(t, db, `UPDATE deploy_jobs SET status = ?, error_msg = ?, download_bytes = ?, finished_at = CURRENT_TIMESTAMP, artifact_sha256 = ?, phase_at_end = 'done', updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
				j.status, "", 1000+i, fmt.Sprintf("%064d", i), j.id)
		}
	}
	if withProvider {
		mustExec(t, db, `INSERT INTO deploy_jobs (id, seq, app_id, tag, status, trigger_type) VALUES (?, (SELECT COALESCE(MAX(seq), 0) + 1 FROM deploy_jobs), ?, ?, 'pending', 'webhook')`, "j-gl", "a-gl", "v0.9.0")
		mustExec(t, db, `UPDATE deploy_jobs SET status = 'succeeded', finished_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP WHERE id = 'j-gl'`)
	}
	mustExec(t, db, `INSERT INTO admin_users (id, username, password_hash) VALUES (?, ?, ?)`, "u1", "admin", "synthetic-bcrypt-hash")
	mustExec(t, db, `INSERT INTO api_tokens (id, user_id, name, token_hash, prefix, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		"t-old", "u1", "ci", "0123abcd", "abcd1234", "2026-12-01 10:00:00")
	mustExec(t, db, `INSERT INTO admin_sessions (id, user_id, last_seen_at, expires_at, absolute_expires_at) VALUES (?, ?, ?, ?, ?)`,
		"s1", "u1", "2026-12-01 10:00:00", "2026-12-02 10:00:00", "2026-12-08 10:00:00")
	mustExec(t, db, `INSERT INTO github_config (id, token) VALUES ('config', 'synthetic-github-token')`)
}

// tableSnapshot is every row of every table (schema_migrations aside) over the columns the
// table had when the snapshot was taken, in rowid order.
type tableSnapshot map[string]struct {
	cols []string
	rows [][]any
}

func snapshotTables(t *testing.T, db *sql.DB) tableSnapshot {
	t.Helper()
	snap := tableSnapshot{}
	for _, row := range scanAll(t, db, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name != 'schema_migrations' ORDER BY name`) {
		table := fmt.Sprint(row[0])
		var cols []string
		for _, c := range scanAll(t, db, `SELECT name FROM pragma_table_info(?) ORDER BY cid`, table) {
			cols = append(cols, fmt.Sprint(c[0]))
		}
		entry := snap[table]
		entry.cols = cols
		entry.rows = readRows(t, db, table, cols)
		snap[table] = entry
	}
	return snap
}

func readRows(t *testing.T, db *sql.DB, table string, cols []string) [][]any {
	t.Helper()
	// Table and column names come from sqlite_master, never from input.
	return scanAll(t, db, `SELECT "`+strings.Join(cols, `", "`)+`" FROM "`+table+`" ORDER BY rowid`)
}

// assertNoRowLost: every table of before still exists, has the same number of rows and the
// same values in every column it had before.
func assertNoRowLost(t *testing.T, db *sql.DB, before tableSnapshot) {
	t.Helper()
	total := 0
	for table, b := range before {
		if len(tableColumns(t, db, table)) == 0 {
			t.Errorf("table %s disappeared", table)
			continue
		}
		after := readRows(t, db, table, b.cols)
		if !reflect.DeepEqual(after, b.rows) {
			t.Errorf("table %s changed: %d rows before, %d after\nbefore %v\nafter  %v", table, len(b.rows), len(after), b.rows, after)
		}
		total += len(b.rows)
	}
	if total == 0 {
		t.Fatal("the fixture holds no rows; the test would prove nothing")
	}
}

// assertAgentNativeSchema: every 003 table and column exists after the upgrade.
func assertAgentNativeSchema(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, c := range v3Columns {
		if _, ok := tableColumns(t, db, c.table)[c.column]; !ok {
			t.Errorf("v3 column %s.%s is missing", c.table, c.column)
		}
	}
	for _, c := range v5Columns {
		if _, ok := tableColumns(t, db, c.table)[c.column]; !ok {
			t.Errorf("v5 column %s.%s is missing", c.table, c.column)
		}
	}
	for _, table := range []string{"app_env_flags", "audit_log", "idempotency_keys", "proposals", "app_config_versions", "release_cache", "agent_feedback", "manifest_plans", "outgoing_webhooks"} {
		if len(tableColumns(t, db, table)) == 0 {
			t.Errorf("003 table %s is missing", table)
		}
	}
	if _, ok := tableColumns(t, db, "apps")["provider"]; !ok {
		t.Error("apps.provider is missing")
	}
	if len(tableColumns(t, db, "gitlab_config")) == 0 {
		t.Error("gitlab_config is missing")
	}
}

// assertVersions: schema_migrations holds exactly 1..n, v1 and v2 under their PR #4 names.
func assertVersions(t *testing.T, db *sql.DB, n int) {
	t.Helper()
	got := appliedMigrations(t, db)
	if len(got) != n {
		t.Fatalf("schema_migrations has %d rows, want %d: %+v", len(got), n, got)
	}
	for i, r := range got {
		if r.version != i+1 {
			t.Fatalf("schema_migrations[%d] = version %d, want %d", i, r.version, i+1)
		}
		if want, ok := pr4MigrationNames[r.version]; ok && r.name != want {
			t.Errorf("version %d recorded as %q, want %q", r.version, r.name, want)
		}
	}
}

// TestMigrateRegistry_KeepsReleaseProviderAtV2: the merged registry keeps v1 and v2 of PR #4
// exactly (number and name) and numbers the 003 steps 3, 4, 5.
func TestMigrateRegistry_KeepsReleaseProviderAtV2(t *testing.T) {
	if len(migrations) != 5 {
		t.Fatalf("registry has %d migrations, want 5", len(migrations))
	}
	for v, name := range pr4MigrationNames {
		if got := migrations[v-1]; got.version != v || got.name != name {
			t.Errorf("migrations[%d] = (%d, %q), want (%d, %q)", v-1, got.version, got.name, v, name)
		}
	}
	for i, prefix := range []string{"agent-native phase 1:", "agent-native phase 2:", "agent-native phase 3:"} {
		m := migrations[2+i]
		if m.version != 3+i || !strings.HasPrefix(m.name, prefix) {
			t.Errorf("migrations[%d] = (%d, %q), want version %d named %q...", 2+i, m.version, m.name, 3+i, prefix)
		}
	}
}

// (i) A database at the release-provider v2 (the live office state: a GitLab app, the GitLab
// settings, old jobs) upgrades to v5 without losing a row, and every 003 table/column appears.
func TestMigrateUpgrade_FromReleaseProviderV2(t *testing.T) {
	db := newOlderBinaryDB(t, 2)
	seedOlderBinaryData(t, db, true)
	before := snapshotTables(t, db)

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	assertVersions(t, db, 5)
	assertNoRowLost(t, db, before)
	assertAgentNativeSchema(t, db)

	// The GitLab app keeps its provider and the stores of the merged build read it.
	s, err := NewAppStore(db)
	if err != nil {
		t.Fatal(err)
	}
	gl, err := s.Get("a-gl")
	if err != nil || gl.Provider != ProviderGitLab || gl.GithubRepo != "group/sub/s3gw" {
		t.Fatalf("GitLab app after the upgrade = %+v, %v", gl, err)
	}
	if gl.StartupTimeoutSec != 30 || gl.SoakSec != 0 || gl.StagingAppID != "" || gl.RequireStagingPass {
		t.Errorf("GitLab app policy defaults = %d/%d/%q/%v, want 30/0/\"\"/false", gl.StartupTimeoutSec, gl.SoakSec, gl.StagingAppID, gl.RequireStagingPass)
	}
	cfg, err := mustGitLabConfig(t, db)
	if err != nil || cfg.BaseURL != "https://gitlab.example.test" || cfg.Token != "synthetic-gitlab-token" {
		t.Fatalf("gitlab_config after the upgrade: base %q, token kept %v, err %v", cfg.BaseURL, cfg.Token == "synthetic-gitlab-token", err)
	}
	// Old jobs read back with the 003 defaults; the pre-003 token is legacy_full.
	var code, requestedBy string
	if err := db.QueryRow(`SELECT failure_code, requested_by FROM deploy_jobs WHERE id = 'j-gl'`).Scan(&code, &requestedBy); err != nil || code != "" || requestedBy != "" {
		t.Fatalf("old GitLab job after the upgrade: failure_code %q requested_by %q err %v", code, requestedBy, err)
	}
	var kind string
	if err := db.QueryRow(`SELECT kind FROM api_tokens WHERE id = 't-old'`).Scan(&kind); err != nil || kind != "legacy_full" {
		t.Fatalf("pre-003 token kind = %q (%v), want legacy_full", kind, err)
	}
}

func mustGitLabConfig(t *testing.T, db *sql.DB) (*GitLabConfig, error) {
	t.Helper()
	s, err := NewGitLabConfigStore(db)
	if err != nil {
		return nil, err
	}
	return s.Get()
}

// (ii) A v1.18.0 database (version 1 only) passes through v2 (provider github for every old
// app) to v5 without losing a row.
func TestMigrateUpgrade_FromV1180ThroughV2(t *testing.T) {
	db := newOlderBinaryDB(t, 1)
	if _, ok := tableColumns(t, db, "apps")["provider"]; ok {
		t.Fatal("fixture: a v1.18.0 apps table has no provider column")
	}
	seedOlderBinaryData(t, db, false)
	before := snapshotTables(t, db)

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	assertVersions(t, db, 5)
	assertNoRowLost(t, db, before)
	assertAgentNativeSchema(t, db)
	var provider string
	if err := db.QueryRow(`SELECT provider FROM apps WHERE id = 'a-gh'`).Scan(&provider); err != nil || provider != ProviderGitHub {
		t.Fatalf("v1.18.0 app provider after the upgrade = %q (%v), want github", provider, err)
	}
	cfg, err := mustGitLabConfig(t, db)
	if err != nil || cfg.BaseURL != "" || cfg.Token != "" {
		t.Fatalf("gitlab_config of an upgraded v1.18.0 database: %+v %v, want empty", cfg != nil, err)
	}
}

// (iii) A second Migrate (both starting points) changes neither the recorded versions, nor
// the schema, nor a row.
func TestMigrateUpgrade_Idempotent(t *testing.T) {
	for _, n := range []int{1, 2} {
		t.Run(fmt.Sprintf("from-v%d", n), func(t *testing.T) {
			db := newOlderBinaryDB(t, n)
			seedOlderBinaryData(t, db, n == 2)
			if err := Migrate(db); err != nil {
				t.Fatalf("first Migrate: %v", err)
			}
			versions := appliedMigrations(t, db)
			schema := scanAll(t, db, `SELECT type, name, sql FROM sqlite_master ORDER BY type, name`)
			rows := snapshotTables(t, db)
			if err := Migrate(db); err != nil {
				t.Fatalf("second Migrate: %v", err)
			}
			if after := appliedMigrations(t, db); !reflect.DeepEqual(after, versions) {
				t.Fatalf("schema_migrations changed: %+v -> %+v", versions, after)
			}
			if after := scanAll(t, db, `SELECT type, name, sql FROM sqlite_master ORDER BY type, name`); !reflect.DeepEqual(after, schema) {
				t.Fatal("the schema changed on the second Migrate")
			}
			assertNoRowLost(t, db, rows)
		})
	}
}

// (iv) The PR #4 build on a v5 database: its registry (v1, v2) records nothing and fails on
// nothing, and its store SQL (35bdbf6: apps with provider, gitlab_config, jobs) still runs.
func TestMigrateUpgrade_ReleaseProviderBinaryOpensV5(t *testing.T) {
	db := newOlderBinaryDB(t, 2)
	seedOlderBinaryData(t, db, true)
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	before := appliedMigrations(t, db)
	if err := migrateWith(db, migrations[:2]); err != nil {
		t.Fatalf("the PR #4 registry on a v5 DB: %v", err)
	}
	if after := appliedMigrations(t, db); !reflect.DeepEqual(after, before) {
		t.Fatalf("the PR #4 registry changed schema_migrations: %+v -> %+v", before, after)
	}
	const pr4AppCols = `id, name, webhook_secret_hash, binary_path, service_name, github_repo, artifact_name, enabled, created_at, updated_at, run_as_user, hardening, health_url, require_digest, provider`
	steps := []struct {
		name    string
		sql     string
		args    []any
		wantRow int // rows for a SELECT, -1 for Exec
	}{
		{"app insert", `INSERT INTO apps (id, name, webhook_secret_hash, binary_path, service_name, github_repo, artifact_name, provider)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, []any{"a-new", "new", "hash-new", "/opt/new/new", "new.service", "grp/new", "new", "gitlab"}, -1},
		{"app settings", `UPDATE apps SET run_as_user = ?, hardening = ?, health_url = ?, require_digest = ? WHERE id = ?`, []any{"svc", 1, "", 0, "a-new"}, -1},
		{"cache", `SELECT ` + pr4AppCols + ` FROM apps WHERE enabled = 1`, nil, 3},
		{"list", `SELECT ` + pr4AppCols + ` FROM apps ORDER BY created_at ASC`, nil, 3},
		{"get", `SELECT ` + pr4AppCols + ` FROM apps WHERE id = ?`, []any{"a-gl"}, 1},
		{"read provider", `SELECT provider FROM apps WHERE id = ?`, []any{"a-gl"}, 1},
		{"update with provider", `UPDATE apps SET name = ?, binary_path = ?, service_name = ?, github_repo = ?, artifact_name = ?, enabled = ?, provider = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			[]any{"new", "/opt/new/new", "new.service", "grp/sub/new", "new", 1, "gitlab", "a-new"}, -1},
		{"list with last deploy", `SELECT a.id, a.name, a.webhook_secret_hash, a.binary_path, a.service_name,
		       a.github_repo, a.artifact_name, a.enabled, a.created_at, a.updated_at,
		       a.run_as_user, a.hardening, a.health_url, a.require_digest, a.provider,
		       j.id, j.tag, j.status, j.download_bytes, j.download_speed_bps, j.created_at
		FROM apps a
		LEFT JOIN (
		  SELECT id, app_id, tag, status, download_bytes, download_speed_bps, created_at,
		         ROW_NUMBER() OVER (PARTITION BY app_id ORDER BY seq DESC) as rn
		  FROM deploy_jobs
		) j ON j.app_id = a.id AND j.rn = 1
		ORDER BY a.created_at ASC`, nil, 3},
		{"gitlab get", `SELECT base_url, token FROM gitlab_config WHERE id = ?`, []any{"config"}, 1},
		{"gitlab save", `INSERT INTO gitlab_config (id, base_url, token, updated_at)
		 VALUES (?, ?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(id) DO UPDATE SET
		   base_url = excluded.base_url,
		   token = excluded.token,
		   updated_at = CURRENT_TIMESTAMP`, []any{"config", "https://gitlab.com", "synthetic-gitlab-token-2"}, -1},
		{"job enqueue", `INSERT INTO deploy_jobs (id, seq, app_id, tag, status, trigger_type) VALUES (?, (SELECT COALESCE(MAX(seq), 0) + 1 FROM deploy_jobs), ?, ?, 'pending', 'webhook')`, []any{"j-new", "a-new", "v2.0.0"}, -1},
		{"job start", `UPDATE deploy_jobs SET status = 'in_progress', updated_at = CURRENT_TIMESTAMP WHERE id = ?`, []any{"j-new"}, -1},
		{"job finish", `UPDATE deploy_jobs SET status = ?, error_msg = ?, download_bytes = ?, download_duration_ms = ?, download_speed_bps = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND status IN ('in_progress', 'cancel_requested')`,
			[]any{"succeeded", "", 10, 20, 0.5, "j-new"}, -1},
		{"token insert", `INSERT INTO api_tokens (id, user_id, name, token_hash, prefix, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			[]any{"t-pr4", "u1", "ci2", "hash-pr4", "pr4pr4pr", "2026-12-09 10:00:00"}, -1},
		{"delete jobs", `DELETE FROM deploy_jobs WHERE app_id = ?`, []any{"a-new"}, -1},
		{"delete app", `DELETE FROM apps WHERE id = ?`, []any{"a-new"}, -1},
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
	// A row the PR #4 build writes reads back with the 003 defaults in the merged build.
	var kind string
	if err := db.QueryRow(`SELECT kind FROM api_tokens WHERE id = 't-pr4'`).Scan(&kind); err != nil || kind != "legacy_full" {
		t.Fatalf("token written by the PR #4 build: kind %q (%v), want legacy_full", kind, err)
	}
}
