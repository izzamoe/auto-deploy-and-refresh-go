package ops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/store"
	_ "modernc.org/sqlite"
)

// 003 K (FR-049, FR-050, NFR-008, R-K1): applying env/args is a job with trigger=config in the
// app's queue. The request stores the previous config as a version, changes the DB and queues the
// job; the job writes the host and, if that fails, puts the previous config back. Synthetic
// values only.

type failingConfigQueue struct{ err error }

func (q failingConfigQueue) EnqueueConfig(string, string) (string, error) { return "", q.err }

type hostCall struct {
	plan deploy.ConfigApplyPlan
}

type configFixture struct {
	t        *testing.T
	ca       *ConfigApply
	apps     *store.AppStore
	envStore *store.AppEnvStore
	flags    *store.EnvFlagsStore
	args     *store.AppArgsStore
	versions *store.ConfigVersionStore
	queue    *store.DeployQueue
	app      *store.App
	hostErr  error
	hostSHA  string
	calls    []hostCall
}

func newConfigFixture(t *testing.T) *configFixture {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "config.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	f := &configFixture{t: t, hostSHA: strings.Repeat("ab", 32)}
	if f.queue, err = store.NewDeployQueue(db, 3); err != nil {
		t.Fatal(err)
	}
	if err := f.queue.Migrate(); err != nil {
		t.Fatal(err)
	}
	if f.apps, err = store.NewAppStore(db); err != nil {
		t.Fatal(err)
	}
	if _, err = store.NewAdminUserStore(db); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	if f.envStore, err = store.NewAppEnvStore(db); err != nil {
		t.Fatal(err)
	}
	if f.flags, err = store.NewEnvFlagsStore(db); err != nil {
		t.Fatal(err)
	}
	if f.args, err = store.NewAppArgsStore(db); err != nil {
		t.Fatal(err)
	}
	if f.versions, err = store.NewConfigVersionStore(db); err != nil {
		t.Fatal(err)
	}
	if f.app, err = f.apps.Create("alpha", "synthetic-secret-aaaaaaaaaaaaaaaaaaaaaaaa", "/opt/alpha/alpha", "alpha.service", "owner/alpha", "alpha-linux"); err != nil {
		t.Fatal(err)
	}
	env := NewEnv(f.apps, f.envStore)
	env.SetFlags(f.flags)
	f.ca = NewConfigApply(ConfigApplyConfig{
		Apps: f.apps, Env: env, EnvStore: f.envStore, Flags: f.flags, Args: f.args, Versions: f.versions, Queue: f.queue,
		Host: func(_ context.Context, plan deploy.ConfigApplyPlan, _ *progress.ProgressTracker) (deploy.ConfigApplyResult, error) {
			f.calls = append(f.calls, hostCall{plan: plan})
			if f.hostErr != nil {
				return deploy.ConfigApplyResult{}, f.hostErr
			}
			return deploy.ConfigApplyResult{UnitSHA256: f.hostSHA}, nil
		},
	})
	if err := f.envStore.Set(f.app.ID, []store.EnvVar{{Name: "MODE", Value: "old"}, {Name: "API_TOKEN", Value: "synthetic-token-1"}}); err != nil {
		t.Fatal(err)
	}
	if err := f.args.Set(f.app.ID, []string{"--serve"}); err != nil {
		t.Fatal(err)
	}
	return f
}

var (
	session = Caller{}
	scoped  = Caller{Scoped: true, TokenID: "tok-1", TokenName: "agent", Scopes: []string{"config:write", "apps:read"}, AppIDs: []string{"*"}}
)

func (f *configFixture) env() map[string]string {
	f.t.Helper()
	vars, err := f.envStore.Get(f.app.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	out := map[string]string{}
	for _, v := range vars {
		out[v.Name] = v.Value
	}
	return out
}

func argsPtr(s ...string) *[]string { return &s }

func TestApplyConfig_QueuesAConfigJobAndKeepsThePreviousVersion(t *testing.T) {
	f := newConfigFixture(t)
	res, err := f.ca.Apply(f.app.ID, ConfigApplyRequest{EnvSet: map[string]string{"MODE": "new", "EXTRA": "1"}, EnvUnset: nil, Args: argsPtr("--serve", "--fast")}, scoped, false)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if res.JobID == "" || !strings.HasPrefix(res.Tag, "config-") {
		t.Fatalf("result = %+v, want a job and a config-<id> tag", res)
	}
	job, err := f.queue.GetJob(res.JobID)
	if err != nil || job == nil || job.Trigger != "config" || job.Tag != res.Tag || job.Status != "pending" {
		t.Fatalf("job = %+v, %v", job, err)
	}
	if got := f.env(); got["MODE"] != "new" || got["EXTRA"] != "1" || got["API_TOKEN"] != "synthetic-token-1" {
		t.Errorf("env after apply = %v", got)
	}
	if got, _ := f.args.Get(f.app.ID); !reflect.DeepEqual(got, []string{"--serve", "--fast"}) {
		t.Errorf("args = %v", got)
	}
	v, err := f.versions.Get(f.app.ID, res.VersionID)
	if err != nil || v == nil {
		t.Fatalf("version = %v, %v", v, err)
	}
	if v.Source != "apply_config" || v.JobID != res.JobID {
		t.Errorf("version = %+v, want source apply_config and the job id", v)
	}
	prev := map[string]string{}
	for _, e := range v.Env {
		prev[e.Name] = e.Value
	}
	if prev["MODE"] != "old" || prev["API_TOKEN"] != "synthetic-token-1" || len(prev) != 2 || !reflect.DeepEqual(v.Args, []string{"--serve"}) {
		t.Errorf("the version must hold the PREVIOUS config, got env %v args %v", prev, v.Args)
	}
	if !res.Change.RequiresUnitApply || !res.Change.RequiresRestart || !res.Change.ArgsChanged || len(res.Change.Diff) != 2 {
		t.Errorf("change = %+v", res.Change)
	}
}

func TestApplyConfig_DryRunChangesNothing(t *testing.T) {
	f := newConfigFixture(t)
	res, err := f.ca.Apply(f.app.ID, ConfigApplyRequest{EnvSet: map[string]string{"MODE": "new"}}, scoped, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.JobID != "" || len(res.Change.Diff) != 1 || res.Change.Diff[0].Change != "update" {
		t.Errorf("dry run result = %+v", res)
	}
	if f.env()["MODE"] != "old" {
		t.Error("a dry run changed the env")
	}
	if list, _ := f.versions.List(f.app.ID, 0); len(list) != 0 {
		t.Errorf("a dry run stored %d versions", len(list))
	}
	var n int
	if err := f.queue.DB().QueryRow(`SELECT COUNT(*) FROM deploy_jobs WHERE app_id = ?`, f.app.ID).Scan(&n); err != nil || n != 0 {
		t.Errorf("a dry run queued %d jobs", n)
	}
}

func TestApplyConfig_SecretChangeRequiresProposal(t *testing.T) {
	f := newConfigFixture(t)
	for name, req := range map[string]ConfigApplyRequest{
		"set a secret":   {EnvSet: map[string]string{"API_TOKEN": "synthetic-token-2"}},
		"unset a secret": {EnvUnset: []string{"API_TOKEN"}},
		"new secret":     {EnvSet: map[string]string{"NEW_SECRET_KEY": "synthetic-value"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := f.ca.Apply(f.app.ID, req, scoped, false)
			var need *ApprovalRequiredError
			if !errors.Is(err, ErrApprovalRequired) || !errors.As(err, &need) || need.Name == "" {
				t.Fatalf("err = %v, want ErrApprovalRequired naming the variable", err)
			}
		})
	}
	if f.env()["API_TOKEN"] != "synthetic-token-1" {
		t.Error("a refused apply changed the secret")
	}
	if list, _ := f.versions.List(f.app.ID, 0); len(list) != 0 {
		t.Error("a refused apply stored a version")
	}
	// The owner's session may change a secret through the same operation.
	if _, err := f.ca.Apply(f.app.ID, ConfigApplyRequest{EnvSet: map[string]string{"API_TOKEN": "synthetic-token-2"}}, session, false); err != nil {
		t.Fatalf("session apply of a secret: %v", err)
	}
	if f.env()["API_TOKEN"] != "synthetic-token-2" {
		t.Error("the session apply did not change the secret")
	}
}

func TestApplyConfig_NoRestartIsPartOfTheTag(t *testing.T) {
	f := newConfigFixture(t)
	no := false
	res, err := f.ca.Apply(f.app.ID, ConfigApplyRequest{EnvSet: map[string]string{"MODE": "new"}, Restart: &no}, scoped, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Change.RequiresRestart {
		t.Error("restart=false must not require a restart")
	}
	if _, restart, ok := ParseConfigTag(res.Tag); !ok || restart {
		t.Errorf("tag %q: restart = %v ok = %v, want restart false", res.Tag, restart, ok)
	}
	if _, err := f.ca.Run(context.Background(), f.app, res.JobID, res.Tag, progress.NewProgressTracker()); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 1 || f.calls[0].plan.Restart {
		t.Errorf("host calls = %+v, want one call without restart", f.calls)
	}
}

func TestApplyConfig_RunWritesTargetAndRecordsTheDigest(t *testing.T) {
	f := newConfigFixture(t)
	res, err := f.ca.Apply(f.app.ID, ConfigApplyRequest{EnvSet: map[string]string{"MODE": "new"}, Args: argsPtr("--serve", "--fast")}, scoped, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.ca.Run(context.Background(), f.app, res.JobID, res.Tag, progress.NewProgressTracker()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.calls) != 1 {
		t.Fatalf("host calls = %d, want 1", len(f.calls))
	}
	p := f.calls[0].plan
	if !p.Restart || p.JobID != res.JobID || p.Tag != res.Tag {
		t.Errorf("plan = %+v", p)
	}
	target, prev := map[string]string{}, map[string]string{}
	for _, e := range p.Target.EnvVars {
		target[e.Name] = e.Value
	}
	for _, e := range p.Previous.EnvVars {
		prev[e.Name] = e.Value
	}
	if target["MODE"] != "new" || prev["MODE"] != "old" {
		t.Errorf("target env %v, previous env %v", target, prev)
	}
	if !reflect.DeepEqual(p.Target.Args, []string{"--serve", "--fast"}) || !reflect.DeepEqual(p.Previous.Args, []string{"--serve"}) {
		t.Errorf("args target %v previous %v", p.Target.Args, p.Previous.Args)
	}
	v, _ := f.versions.Get(f.app.ID, res.VersionID)
	if v.UnitSHA256 != f.hostSHA {
		t.Errorf("unit digest = %q, want %q", v.UnitSHA256, f.hostSHA)
	}
}

// NFR-008, F20: the host could not run the new config and put the previous one back; the DB
// returns to it too, so the next apply starts from what is really on the host.
func TestApplyConfig_CrashRevertsEnv(t *testing.T) {
	f := newConfigFixture(t)
	res, err := f.ca.Apply(f.app.ID, ConfigApplyRequest{EnvSet: map[string]string{"MODE": "crash", "EXTRA": "1"}, Args: argsPtr("--broken")}, scoped, false)
	if err != nil {
		t.Fatal(err)
	}
	f.hostErr = deploy.WithFailureCode(deploy.FailHealthTimeout, fmt.Errorf("not stably active; rolled back to the previous config: %w", store.ErrRolledBack))
	_, runErr := f.ca.Run(context.Background(), f.app, res.JobID, res.Tag, progress.NewProgressTracker())
	if runErr == nil || !errors.Is(runErr, store.ErrRolledBack) || deploy.FailureCodeOf(runErr) != deploy.FailHealthTimeout {
		t.Fatalf("Run err = %v, want the failure with ErrRolledBack and its code", runErr)
	}
	got := f.env()
	if got["MODE"] != "old" || got["API_TOKEN"] != "synthetic-token-1" || len(got) != 2 {
		t.Errorf("env after the revert = %v, want the previous one", got)
	}
	if args, _ := f.args.Get(f.app.ID); !reflect.DeepEqual(args, []string{"--serve"}) {
		t.Errorf("args after the revert = %v", args)
	}
	list, _ := f.versions.List(f.app.ID, 0)
	if len(list) != 2 || list[0].Source != "revert" || list[0].JobID != res.JobID {
		t.Errorf("versions = %+v, want the apply and a revert row of the job", list)
	}
}

func TestApplyConfig_UnitWriteFailure(t *testing.T) {
	f := newConfigFixture(t)
	res, err := f.ca.Apply(f.app.ID, ConfigApplyRequest{EnvSet: map[string]string{"MODE": "new"}}, scoped, false)
	if err != nil {
		t.Fatal(err)
	}
	f.hostErr = deploy.WithFailureCode(deploy.FailUnitWriteFailed, errors.New("write unit: permission denied"))
	_, runErr := f.ca.Run(context.Background(), f.app, res.JobID, res.Tag, progress.NewProgressTracker())
	if got := deploy.FailureCodeOf(runErr); got != "unit_write_failed" {
		t.Fatalf("failure code = %q (err %v), want unit_write_failed", got, runErr)
	}
	if f.env()["MODE"] != "old" {
		t.Error("the DB kept the config that could not be written")
	}
}

func TestApplyConfig_QueueFailureRestoresEverything(t *testing.T) {
	f := newConfigFixture(t)
	boom := store.ErrQueueFull
	ca := NewConfigApply(ConfigApplyConfig{Apps: f.apps, Env: f.ca.cfg.Env, EnvStore: f.envStore, Flags: f.flags, Args: f.args, Versions: f.versions, Queue: failingConfigQueue{err: boom}})
	_, err := ca.Apply(f.app.ID, ConfigApplyRequest{EnvSet: map[string]string{"MODE": "new"}, Args: argsPtr("--other")}, scoped, false)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the queue error", err)
	}
	if f.env()["MODE"] != "old" {
		t.Error("the env was not restored after the queue refused the job")
	}
	if args, _ := f.args.Get(f.app.ID); !reflect.DeepEqual(args, []string{"--serve"}) {
		t.Errorf("args = %v", args)
	}
	if list, _ := f.versions.List(f.app.ID, 0); len(list) != 0 {
		t.Errorf("a version of a job that was never queued stayed: %+v", list)
	}
}

func TestApplyConfig_Validation(t *testing.T) {
	f := newConfigFixture(t)
	tooMany := make([]string, store.MaxServiceArgs+1)
	for i := range tooMany {
		tooMany[i] = "x"
	}
	cases := map[string]ConfigApplyRequest{
		"empty request":         {},
		"bad env name":          {EnvSet: map[string]string{"1BAD": "x"}},
		"set and unset at once": {EnvSet: map[string]string{"MODE": "x"}, EnvUnset: []string{"MODE"}},
		"bad unset name":        {EnvUnset: []string{"not a name"}},
		"too many args":         {Args: &tooMany},
		"arg with newline":      {Args: argsPtr("--ok", "line\nbreak")},
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := f.ca.Apply(f.app.ID, req, scoped, false)
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("err = %v, want a *ValidationError", err)
			}
		})
	}
	if _, err := f.ca.Apply("no-such-app", ConfigApplyRequest{EnvSet: map[string]string{"A": "1"}}, scoped, false); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown app: %v, want ErrNotFound", err)
	}
}

func TestApplyConfig_SameValuesIsANoOp(t *testing.T) {
	f := newConfigFixture(t)
	res, err := f.ca.Apply(f.app.ID, ConfigApplyRequest{EnvSet: map[string]string{"MODE": "old"}, Args: argsPtr("--serve")}, scoped, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.JobID != "" || len(res.Change.Diff) != 0 || res.Change.ArgsChanged {
		t.Errorf("result = %+v, want no job and an empty diff", res)
	}
	if list, _ := f.versions.List(f.app.ID, 0); len(list) != 0 {
		t.Error("a no-op stored a version")
	}
}

func TestApplyConfig_DisabledAppRefused(t *testing.T) {
	f := newConfigFixture(t)
	if err := f.apps.SetEnabled(f.app.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ca.Apply(f.app.ID, ConfigApplyRequest{EnvSet: map[string]string{"MODE": "new"}}, scoped, false); !errors.Is(err, ErrAppDisabled) {
		t.Errorf("err = %v, want ErrAppDisabled", err)
	}
}

func TestApplyConfig_UnmanagedUnitRefused(t *testing.T) {
	f := newConfigFixture(t)
	f.ca.cfg.Inspect = func(store.App) deploy.UnitInspection { return deploy.UnitInspection{Present: true, Managed: false} }
	_, err := f.ca.Apply(f.app.ID, ConfigApplyRequest{EnvSet: map[string]string{"MODE": "new"}}, scoped, false)
	if !errors.Is(err, ErrUnitUnmanaged) {
		t.Fatalf("err = %v, want ErrUnitUnmanaged", err)
	}
	if f.env()["MODE"] != "old" {
		t.Error("a refused apply changed the env")
	}
	// A dry run only reports the diff; it does not need the unit.
	if _, err := f.ca.Apply(f.app.ID, ConfigApplyRequest{EnvSet: map[string]string{"MODE": "new"}}, scoped, true); err != nil {
		t.Errorf("dry run: %v", err)
	}
}

func TestParseConfigTag(t *testing.T) {
	for tag, want := range map[string]struct {
		id      int64
		restart bool
		ok      bool
	}{
		"config-12":           {12, true, true},
		"config-7-norestart":  {7, false, true},
		"v1.2.3":              {0, false, false},
		"config-":             {0, false, false},
		"config-x":            {0, false, false},
		"config-12-whatever":  {0, false, false},
		"config-0":            {0, false, false},
		"config--3":           {0, false, false},
		"config-99999999999a": {0, false, false},
	} {
		id, restart, ok := ParseConfigTag(tag)
		if id != want.id || restart != want.restart || ok != want.ok {
			t.Errorf("ParseConfigTag(%q) = %d, %v, %v, want %+v", tag, id, restart, ok, want)
		}
	}
}

// FR-050, Q9: a token never reads a secret value from a version; it sees the fingerprint.
func TestConfigVersion_NeverReturnsSecretToToken(t *testing.T) {
	f := newConfigFixture(t)
	if _, err := f.ca.Apply(f.app.ID, ConfigApplyRequest{EnvSet: map[string]string{"MODE": "new"}}, scoped, false); err != nil {
		t.Fatal(err)
	}
	views, err := f.ca.Versions(f.app.ID, scoped)
	if err != nil || len(views) != 1 {
		t.Fatalf("Versions = %v, %v", views, err)
	}
	var secret, plain *EnvVarView
	for i := range views[0].Env {
		switch views[0].Env[i].Name {
		case "API_TOKEN":
			secret = &views[0].Env[i]
		case "MODE":
			plain = &views[0].Env[i]
		}
	}
	if secret == nil || plain == nil {
		t.Fatalf("env of the version = %+v", views[0].Env)
	}
	if secret.Value != nil || !secret.Secret || !strings.HasPrefix(secret.Fingerprint, "sha256:") {
		t.Errorf("secret view = %+v, want no value and a fingerprint", secret)
	}
	if plain.Value == nil || *plain.Value != "old" {
		t.Errorf("plain view = %+v, want its value", plain)
	}
	// Not even the fingerprint may be the value, and no field of the view carries it.
	if blob := fmt.Sprintf("%+v", views); strings.Contains(blob, "synthetic-token-1") {
		t.Errorf("the secret value is in the view: %s", blob)
	}
	// The owner's session reads the values, as it does for the live env.
	full, err := f.ca.Versions(f.app.ID, session)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range full[0].Env {
		if e.Name == "API_TOKEN" && (e.Value == nil || *e.Value != "synthetic-token-1") {
			t.Errorf("session view of the secret = %+v", e)
		}
	}
}
