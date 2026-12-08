package ops

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/store"
	_ "modernc.org/sqlite"
)

// 003 R-ARCH1 (T070): the rules the admin handlers, the CLI and the MCP server share live in
// internal/ops and are testable without HTTP.

type opsFixture struct {
	apps  *store.AppStore
	queue *store.DeployQueue
	env   *store.AppEnvStore
	flags *store.EnvFlagsStore
	app   *store.App
}

func newOpsFixture(t *testing.T) *opsFixture {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "ops.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	q, err := store.NewDeployQueue(db, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Migrate(); err != nil {
		t.Fatal(err)
	}
	apps, err := store.NewAppStore(db)
	if err != nil {
		t.Fatal(err)
	}
	env, err := store.NewAppEnvStore(db)
	if err != nil {
		t.Fatal(err)
	}
	flags, err := store.NewEnvFlagsStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewAdminUserStore(db); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	a, err := apps.Create("svc", "synthetic-secret-aaaaaaaaaaaaaaaaaaaaaaaa", "/opt/svc/svc", "svc.service", "owner/svc", "svc-linux")
	if err != nil {
		t.Fatal(err)
	}
	return &opsFixture{apps: apps, queue: q, env: env, flags: flags, app: a}
}

func TestOps_Deploy_Manual(t *testing.T) {
	f := newOpsFixture(t)
	d := NewDeploy(f.apps, f.queue)

	if _, err := d.Manual("no-such-app", "v1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown app: err = %v, want ErrNotFound", err)
	}
	if _, err := d.Manual(f.app.ID, ""); err == nil || !IsClientRefusal(err) {
		t.Fatalf("empty tag: err = %v, want a client refusal", err)
	}
	if _, err := d.Manual(f.app.ID, "a/../b"); !errors.Is(err, store.ErrInvalidTag) {
		t.Fatalf("bad tag: err = %v, want ErrInvalidTag", err)
	}
	id, err := d.Manual(f.app.ID, "v1.0.0")
	if err != nil || id == "" {
		t.Fatalf("manual deploy = %q, %v", id, err)
	}
	_, err = d.Manual(f.app.ID, "v1.0.0")
	var dup *store.DuplicateError
	if !errors.Is(err, store.ErrDuplicate) || !errors.As(err, &dup) || dup.ActiveJobID != id {
		t.Fatalf("second deploy of the same tag: err = %v (active %v), want duplicate naming job %s", err, dup, id)
	}
	if err := f.apps.SetEnabled(f.app.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Manual(f.app.ID, "v2"); !errors.Is(err, ErrAppDisabled) {
		t.Fatalf("disabled app: err = %v, want ErrAppDisabled", err)
	}
}

func TestOps_Deploy_Retry(t *testing.T) {
	f := newOpsFixture(t)
	d := NewDeploy(f.apps, f.queue)
	if _, _, err := d.Retry("no-such-job"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown job: err = %v, want ErrNotFound", err)
	}
}

func TestOps_Env_PatchRules(t *testing.T) {
	f := newOpsFixture(t)
	e := NewEnv(f.apps, f.env)
	e.SetFlags(f.flags)
	session := Caller{}
	token := Caller{Scoped: true}

	// A session sets a secret and a plain variable.
	if _, err := e.Patch(f.app.ID, EnvPatch{Set: map[string]string{"API_TOKEN": "synthetic-token-1", "LOG_LEVEL": "info"}}, session, false); err != nil {
		t.Fatalf("session patch: %v", err)
	}
	// A scoped token never reads the secret value and changes a plain variable freely.
	views, err := e.List(f.app.ID, token)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range views {
		if v.Name == "API_TOKEN" && (v.Value != nil || !v.Secret || v.Fingerprint == "") {
			t.Fatalf("scoped view of a secret = %+v, want null value + fingerprint", v)
		}
		if v.Name == "LOG_LEVEL" && (v.Value == nil || *v.Value != "info") {
			t.Fatalf("scoped view of a plain variable = %+v", v)
		}
	}
	if _, err := e.Patch(f.app.ID, EnvPatch{Set: map[string]string{"LOG_LEVEL": "debug"}}, token, false); err != nil {
		t.Fatalf("scoped plain patch: %v", err)
	}
	// ... but a secret change, a removal and lowering the flag all need approval.
	for name, p := range map[string]EnvPatch{
		"set secret":  {Set: map[string]string{"API_TOKEN": "synthetic-token-2"}},
		"unset":       {Unset: []string{"API_TOKEN"}},
		"unflag":      {Secret: map[string]bool{"API_TOKEN": false}},
		"new secret":  {Set: map[string]string{"NEW_ONE": "x"}, Secret: map[string]bool{"NEW_ONE": true}},
		"name guess":  {Set: map[string]string{"DB_PASSWORD": "x"}},
		"flag guess":  {Set: map[string]string{"APP_SECRET": "x"}},
		"key default": {Set: map[string]string{"SIGNING_KEY": "x"}},
	} {
		if _, err := e.Patch(f.app.ID, p, token, false); !errors.Is(err, ErrApprovalRequired) {
			t.Errorf("%s: err = %v, want ErrApprovalRequired", name, err)
		}
	}
	// dryRun answers the diff and writes nothing.
	res, err := e.Patch(f.app.ID, EnvPatch{Set: map[string]string{"LOG_LEVEL": "trace"}}, token, true)
	if err != nil || len(res.Diff) != 1 || res.Diff[0].Change != "update" {
		t.Fatalf("dry run = %+v, %v", res, err)
	}
	vars, _ := f.env.Get(f.app.ID)
	for _, v := range vars {
		if v.Name == "LOG_LEVEL" && v.Value != "debug" {
			t.Fatalf("dry run wrote LOG_LEVEL=%q", v.Value)
		}
	}
	// Shape errors are a ValidationError.
	var ve *ValidationError
	if _, err := e.Patch(f.app.ID, EnvPatch{}, session, false); !errors.As(err, &ve) {
		t.Fatalf("empty patch: err = %v, want ValidationError", err)
	}
	if _, err := e.Patch("no-such-app", EnvPatch{Set: map[string]string{"A": "1"}}, session, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown app: err = %v", err)
	}
}

func TestOps_Env_ReplaceAndReveal(t *testing.T) {
	f := newOpsFixture(t)
	e := NewEnv(f.apps, f.env)
	e.SetFlags(f.flags)
	in := []EnvVarInput{{Name: "API_TOKEN", Value: "synthetic-token-1"}, {Name: ""}, {Name: "PLAIN", Value: "1"}}
	if _, err := e.Replace(f.app.ID, in, Caller{}); err != nil {
		t.Fatalf("session replace: %v", err)
	}
	// A scoped token cannot drop the secret with a full replacement.
	var ve *ValidationError
	if _, err := e.Replace(f.app.ID, []EnvVarInput{{Name: "PLAIN", Value: "2"}}, Caller{Scoped: true}); !errors.As(err, &ve) || ve.Fields[0].Field != "envVars" {
		t.Fatalf("scoped removal: err = %v, want ValidationError on envVars", err)
	}
	if _, err := e.Replace(f.app.ID, []EnvVarInput{{Name: "API_TOKEN", Value: "other"}, {Name: "PLAIN", Value: "1"}}, Caller{Scoped: true}); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("scoped secret change: err = %v, want ErrApprovalRequired", err)
	}
	if _, err := e.Replace(f.app.ID, []EnvVarInput{{Name: "A B", Value: "x"}, {Name: "PLAIN"}, {Name: "PLAIN"}}, Caller{}); !errors.As(err, &ve) || len(ve.Fields) != 2 {
		t.Fatalf("invalid names: err = %v, want 2 field errors", err)
	}
	if v, err := e.Reveal(f.app.ID, "API_TOKEN"); err != nil || v != "synthetic-token-1" {
		t.Fatalf("reveal secret = %q, %v", v, err)
	}
	if _, err := e.Reveal(f.app.ID, "PLAIN"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reveal a non-secret: err = %v, want ErrNotFound", err)
	}
}

func TestOps_Service_UnknownAppAndAction(t *testing.T) {
	f := newOpsFixture(t)
	s := NewService(f.apps, f.env, nil)
	if _, err := s.PreviewUnit("no-such-app"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("preview unknown app: %v", err)
	}
	called := false
	if _, err := s.Control(f.app.ID, "format-disk", func() { called = true }, nil); !errors.Is(err, ErrUnsupportedAction) || called {
		t.Fatalf("unsupported action: err = %v, beforeHost called = %v (must not run before the host is touched)", err, called)
	}
}
