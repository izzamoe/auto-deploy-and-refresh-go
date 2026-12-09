package store

import (
	"strings"
	"testing"
)

// Migration v5 (003 phase 3; data-model §1.10-§1.12 calls it v4, numbered before the
// merge with the release-provider v2 of PR #4): per-app startup/soak/staging
// columns, manifest plans and outgoing webhooks. Expand-only: columns with defaults
// and new tables, so the earlier binaries keep working on the migrated database.

func TestMigrateV5_ColumnsTablesAndDefaults(t *testing.T) {
	db := newHeadDB(t)
	// A row written by the v1.18.0 binary (its exact INSERT) before the upgrade.
	mustExec(t, db, `INSERT INTO apps (id, name, webhook_secret_hash, binary_path, service_name, github_repo, artifact_name) VALUES ('a-old', 'old', 'wh-old', '/opt/old/old', 'old.service', 'o/r', 'old')`)
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if !hasMigration(t, db, 5) {
		t.Fatal("migration v5 is not applied")
	}
	checkColumns(t, db, "apps", []colWant{
		{name: "startup_timeout_sec", typ: "INTEGER", notNull: true, dflt: "30"},
		{name: "soak_sec", typ: "INTEGER", notNull: true, dflt: "0"},
		{name: "staging_app_id", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "require_staging_pass", typ: "INTEGER", notNull: true, dflt: "0"},
	})
	checkColumns(t, db, "manifest_plans", []colWant{
		{name: "id", typ: "TEXT", pk: true},
		{name: "app_id", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "manifest_yaml", typ: "TEXT", notNull: true},
		{name: "changes_json", typ: "TEXT", notNull: true},
		{name: "state_fingerprint", typ: "TEXT", notNull: true},
		{name: "created_by_token", typ: "TEXT", notNull: true, dflt: "''"},
		{name: "created_at", typ: "DATETIME", notNull: true, dflt: "CURRENT_TIMESTAMP"},
		{name: "expires_at", typ: "DATETIME", notNull: true},
		{name: "applied_at", typ: "DATETIME"},
	})
	checkColumns(t, db, "outgoing_webhooks", []colWant{
		{name: "id", typ: "TEXT", pk: true},
		{name: "url", typ: "TEXT", notNull: true},
		{name: "secret", typ: "TEXT", notNull: true},
		{name: "events", typ: "TEXT", notNull: true, dflt: `'["deploy.finished","proposal.created","crashloop.detected"]'`},
		{name: "enabled", typ: "INTEGER", notNull: true, dflt: "1"},
		{name: "created_at", typ: "DATETIME", notNull: true, dflt: "CURRENT_TIMESTAMP"},
		{name: "last_status", typ: "INTEGER", notNull: true, dflt: "0"},
		{name: "last_error", typ: "TEXT", notNull: true, dflt: "''"},
	})
	var startup, soak, req int
	var staging string
	if err := db.QueryRow(`SELECT startup_timeout_sec, soak_sec, staging_app_id, require_staging_pass FROM apps WHERE id = 'a-old'`).Scan(&startup, &soak, &staging, &req); err != nil {
		t.Fatal(err)
	}
	if startup != 30 || soak != 0 || staging != "" || req != 0 {
		t.Fatalf("existing app row after v5 = (%d, %d, %q, %d), want (30, 0, \"\", 0)", startup, soak, staging, req)
	}
	var name string
	if err := db.QueryRow(`SELECT name FROM schema_migrations WHERE version = 5`).Scan(&name); err != nil || name == "" {
		t.Fatalf("version 5 is not recorded with a name: %q %v", name, err)
	}
}

// TestMigrateV5_OldQueriesStillWork: the SQL of the previous binaries runs on a v5
// database and a v4-only registry ignores v5 and records nothing.
func TestMigrateV5_OldQueriesStillWork(t *testing.T) {
	db := newHeadDB(t)
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO apps (id, name, webhook_secret_hash, binary_path, service_name, github_repo, artifact_name) VALUES ('a1', 'app', 'wh1', '/opt/a/a', 'a.service', 'o/r', 'a')`)
	mustExec(t, db, `UPDATE apps SET run_as_user = 'svc', hardening = 1, health_url = '', require_digest = 1, updated_at = CURRENT_TIMESTAMP WHERE id = 'a1'`)
	if rows := scanAll(t, db, `SELECT id, name FROM apps`); len(rows) != 1 {
		t.Fatalf("apps after v5: %d rows, want 1", len(rows))
	}
	before := appliedMigrations(t, db)
	if len(before) < 5 {
		t.Fatalf("applied migrations = %v, want at least 5", before)
	}
	if err := migrateWith(db, migrations[:4]); err != nil {
		t.Fatalf("v4-only registry on a v5 DB: %v", err)
	}
	if after := appliedMigrations(t, db); len(after) != len(before) {
		t.Fatalf("v4-only registry changed schema_migrations: %v -> %v", before, after)
	}
}

// TestMigrateV5_IdempotentAndPartialResume: a second run changes nothing and a
// database that already has some v5 columns (a store ran before Migrate) completes.
func TestMigrateV5_IdempotentAndPartialResume(t *testing.T) {
	db := newHeadDB(t)
	// NewAppStore (in newHeadDB) already adds the columns: Migrate must find them.
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	if n := len(appliedMigrations(t, db)); n != len(migrations) {
		t.Fatalf("applied %d migrations, registry has %d", n, len(migrations))
	}
}

// ---- AppStore: the four per-app policy columns ----

func TestAppPolicy_DefaultsOnCreate(t *testing.T) {
	db := newHeadDB(t)
	s, err := NewAppStore(db)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.Create("web", "secret-1", "/opt/web/web", "web.service", "o/web", "web")
	if err != nil {
		t.Fatal(err)
	}
	if a.StartupTimeoutSec != 30 || a.SoakSec != 0 || a.StagingAppID != "" || a.RequireStagingPass {
		t.Fatalf("defaults = %+v, want 30/0/''/false", a)
	}
}

func TestAppPolicy_UpdateRoundTripsThroughEveryRead(t *testing.T) {
	db := newHeadDB(t)
	s, err := NewAppStore(db)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := s.Create("web", "secret-1", "/opt/web/web", "web.service", "o/web", "web")
	stg, _ := s.Create("stg", "secret-2", "/opt/stg/stg", "stg.service", "o/stg", "stg")
	want := AppPolicy{StartupTimeoutSec: 60, SoakSec: 120, StagingAppID: stg.ID, RequireStagingPass: true}
	if err := s.UpdatePolicy(a.ID, want); err != nil {
		t.Fatalf("UpdatePolicy: %v", err)
	}
	got := func(label string, app App) {
		t.Helper()
		if app.StartupTimeoutSec != 60 || app.SoakSec != 120 || app.StagingAppID != stg.ID || !app.RequireStagingPass {
			t.Errorf("%s: policy = (%d, %d, %q, %v), want (60, 120, %q, true)", label, app.StartupTimeoutSec, app.SoakSec, app.StagingAppID, app.RequireStagingPass, stg.ID)
		}
	}
	g, err := s.Get(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	got("Get", *g)
	list, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range list {
		if x.ID == a.ID {
			got("List", x)
		}
	}
	withLast, err := s.ListWithLastDeploy()
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range withLast {
		if x.ID == a.ID {
			got("ListWithLastDeploy", x.App)
		}
	}
	// The webhook hot path (secret-hash cache) must see it too.
	hot, err := s.GetBySecretHash(HashSecret("secret-1"))
	if err != nil || hot == nil {
		t.Fatalf("GetBySecretHash: %v %v", hot, err)
	}
	got("GetBySecretHash", *hot)
	// UpdateSettings (the older four settings) must not reset the new columns.
	if err := s.UpdateSettings(a.ID, AppSettings{RunAsUser: "svc", Hardening: true}); err != nil {
		t.Fatal(err)
	}
	g, _ = s.Get(a.ID)
	got("after UpdateSettings", *g)
}

func TestAppPolicy_Validation(t *testing.T) {
	db := newHeadDB(t)
	s, err := NewAppStore(db)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := s.Create("web", "secret-1", "/opt/web/web", "web.service", "o/web", "web")
	cases := []struct {
		name string
		p    AppPolicy
	}{
		{"startup below 5", AppPolicy{StartupTimeoutSec: 4}},
		{"startup above 300", AppPolicy{StartupTimeoutSec: 301}},
		{"soak negative", AppPolicy{StartupTimeoutSec: 30, SoakSec: -1}},
		{"soak above 600", AppPolicy{StartupTimeoutSec: 30, SoakSec: 601}},
		{"require pass without staging", AppPolicy{StartupTimeoutSec: 30, RequireStagingPass: true}},
		{"staging is itself", AppPolicy{StartupTimeoutSec: 30, StagingAppID: a.ID}},
	}
	for _, c := range cases {
		err := s.UpdatePolicy(a.ID, c.p)
		if err == nil {
			t.Errorf("%s: accepted %+v", c.name, c.p)
			continue
		}
		if !strings.Contains(err.Error(), "policy") {
			t.Errorf("%s: error %q does not say which setting is wrong", c.name, err)
		}
	}
	g, _ := s.Get(a.ID)
	if g.StartupTimeoutSec != 30 || g.SoakSec != 0 {
		t.Fatalf("a refused update changed the row: %+v", g)
	}
	for _, ok := range []AppPolicy{
		{StartupTimeoutSec: 5}, {StartupTimeoutSec: 300, SoakSec: 600}, {StartupTimeoutSec: 30, SoakSec: 0},
	} {
		if err := s.UpdatePolicy(a.ID, ok); err != nil {
			t.Errorf("rejected valid %+v: %v", ok, err)
		}
	}
}

func TestAppPolicy_CreateWritesPolicyInTheSameTransaction(t *testing.T) {
	db := newHeadDB(t)
	s, err := NewAppStore(db)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.CreateWithConfig(CreateAppInput{
		Name: "web", Secret: "secret-1", BinaryPath: "/opt/web/web", ServiceName: "web.service",
		GithubRepo: "o/web", ArtifactName: "web",
		Policy: &AppPolicy{StartupTimeoutSec: 90, SoakSec: 30},
	})
	if err != nil {
		t.Fatalf("CreateWithConfig: %v", err)
	}
	if a.StartupTimeoutSec != 90 || a.SoakSec != 30 {
		t.Fatalf("policy of the created app = %d/%d, want 90/30", a.StartupTimeoutSec, a.SoakSec)
	}
	if _, err := s.CreateWithConfig(CreateAppInput{
		Name: "bad", Secret: "secret-2", BinaryPath: "/opt/bad/bad", ServiceName: "bad.service",
		GithubRepo: "o/bad", ArtifactName: "bad", Policy: &AppPolicy{StartupTimeoutSec: 1},
	}); err == nil {
		t.Fatal("an invalid policy created an app")
	}
	list, _ := s.List()
	if len(list) != 1 {
		t.Fatalf("a refused create left %d apps, want 1", len(list))
	}
}
