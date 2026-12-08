package ops

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/izzamoe/auto-deploy/internal/store"
	_ "modernc.org/sqlite"
)

// 003 L (FR-055, contracts/mcp-tools.md §4.12): plan a manifest, then apply it. The safe part of a
// plan is applied directly; a scoped token's sensitive part becomes ONE proposal (the owner
// approves it), and a plan is applied at most once, only to the state it was made for.

type manifestFixture struct {
	t        *testing.T
	m        *Manifests
	apps     *store.AppStore
	env      *store.AppEnvStore
	args     *store.AppArgsStore
	plans    *store.ManifestPlanStore
	props    *Proposals
	sens     *stubAction // stands for manifest.apply_sensitive
	register *stubAction // stands for app.register (T099)
	app      *store.App
	other    *store.App
	now      time.Time
}

const manifestSecretLiteral = "synthetic-manifest-secret-0123456789abcdef"

func newManifestFixture(t *testing.T) *manifestFixture {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "manifest.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	queue, err := store.NewDeployQueue(db, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.Migrate(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.NewAdminUserStore(db); err != nil {
		t.Fatal(err)
	}
	apps, err := store.NewAppStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	envStore, err := store.NewAppEnvStore(db)
	if err != nil {
		t.Fatal(err)
	}
	argsStore, err := store.NewAppArgsStore(db)
	if err != nil {
		t.Fatal(err)
	}
	plans, err := store.NewManifestPlanStore(db)
	if err != nil {
		t.Fatal(err)
	}
	ps, err := store.NewProposalStore(db)
	if err != nil {
		t.Fatal(err)
	}
	a, err := apps.Create("web-api", "synthetic-secret-aaaaaaaaaaaaaaaaaaaaaaaa", "/opt/web-api/web-api", "web-api.service", "acme/web-api", "web-api-linux")
	if err != nil {
		t.Fatal(err)
	}
	b, err := apps.Create("billing", "synthetic-secret-bbbbbbbbbbbbbbbbbbbbbbbb", "/opt/billing/billing", "billing.service", "acme/billing", "billing-linux")
	if err != nil {
		t.Fatal(err)
	}
	if err := envStore.Set(a.ID, []store.EnvVar{{Name: "LOG_LEVEL", Value: "info"}, {Name: "OLD_FLAG", Value: "1"}, {Name: "API_TOKEN", Value: manifestSecretLiteral}}); err != nil {
		t.Fatal(err)
	}
	if err := argsStore.Set(a.ID, []string{"--port=8080"}); err != nil {
		t.Fatal(err)
	}
	f := &manifestFixture{t: t, apps: apps, env: envStore, args: argsStore, plans: plans, app: a, other: b,
		sens:     &stubAction{name: "manifest.apply_sensitive", class: store.ProposalClassHigh},
		register: &stubAction{name: "app.register", class: store.ProposalClassHighest},
		now:      time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)}
	f.props = NewProposals(ProposalsConfig{Store: ps, Apps: apps, Actions: []Action{f.sens, f.register}, Now: func() time.Time { return f.now }})
	f.m = NewManifests(ManifestsConfig{Apps: apps, Env: NewEnv(apps, envStore), Args: argsStore, Plans: plans, Proposals: f.props})
	return f
}

func (f *manifestFixture) reload() *store.App {
	f.t.Helper()
	a, err := f.apps.Get(f.app.ID)
	if err != nil || a == nil {
		f.t.Fatalf("reload app: %v", err)
	}
	return a
}

func (f *manifestFixture) plan(c Caller, yaml string) *ManifestPlanView {
	f.t.Helper()
	v, err := f.m.Plan(c, yaml)
	if err != nil {
		f.t.Fatalf("Plan: %v", err)
	}
	return v
}

const safeManifest = `version: 1
app:
  name: web-api
  healthUrl: http://127.0.0.1:8080/healthz
  startupTimeoutSec: 60
  args: ["--port=9090"]
  env:
    - {name: LOG_LEVEL, value: debug}
    - {name: API_TOKEN, secret: true}
`

const mixedManifest = `version: 1
app:
  name: web-api
  healthUrl: http://127.0.0.1:8080/healthz
  binaryPath: /opt/web-api2/web-api
`

var (
	cfgWriter   = agent("tok-cfg", []string{"apps:read", "config:write"}, "*")
	dangerAgent = agent("tok-danger", []string{"apps:read", "config:write", "dangerous"}, "*")
	readerOnly  = agent("tok-ro", []string{"apps:read"}, "*")
	ownerSession = Caller{}
	legacyFull  = Caller{TokenID: "tok-legacy", TokenName: "legacy"}
)

// stubAction stands for an action another task implements: it accepts any params object.
type stubAction struct {
	name, class string
	ran         bool
}

func (a *stubAction) Name() string { return a.name }
func (a *stubAction) Prepare(in PrepareInput) (*Prepared, error) {
	var params map[string]any
	if err := json.Unmarshal(in.Params, &params); err != nil {
		return nil, &ValidationError{Fields: []FieldError{{Field: "params", Message: "not an object"}}}
	}
	return &Prepared{Params: params, Class: a.class, Summary: a.name}, nil
}
func (a *stubAction) Fingerprint(string, map[string]any) (string, error) { return "s", nil }
func (a *stubAction) Run(RunInput) (*ActionResult, error)               { a.ran = true; return &ActionResult{}, nil }

func changePaths(v *ManifestPlanView) []string {
	var out []string
	for _, c := range v.Changes {
		out = append(out, c.Path+":"+c.Class)
	}
	return out
}

func TestManifest_PlanHasNoSideEffectAndExpiresIn30Minutes(t *testing.T) {
	f := newManifestFixture(t)
	v := f.plan(cfgWriter, safeManifest)
	if v.PlanID == "" || v.New || v.AppID != f.app.ID || v.App != "web-api" || len(v.Errors) != 0 {
		t.Fatalf("plan = %+v", v)
	}
	want := []string{"app.args:safe", "app.env.LOG_LEVEL:safe", "app.env.OLD_FLAG:safe", "app.healthUrl:safe", "app.startupTimeoutSec:safe"}
	if got := changePaths(v); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("changes = %v, want %v", got, want)
	}
	if v.ExpiresAt == nil || v.ExpiresAt.Sub(time.Now()) > store.ManifestPlanTTL || v.ExpiresAt.Sub(time.Now()) < 29*time.Minute {
		t.Errorf("expiresAt = %v, want about 30 minutes from now", v.ExpiresAt)
	}
	a := f.reload()
	if a.HealthURL != "" || a.StartupTimeoutSec != 30 {
		t.Errorf("a plan changed the app: %+v", a)
	}
	if got, _ := f.args.Get(f.app.ID); strings.Join(got, " ") != "--port=8080" {
		t.Errorf("a plan changed the args: %v", got)
	}
}

func TestManifest_PlanNeverCarriesASecretValue(t *testing.T) {
	f := newManifestFixture(t)
	bad := "version: 1\napp:\n  name: web-api\n  env:\n    - {name: API_TOKEN, value: " + manifestSecretLiteral + "}\n"
	v := f.plan(cfgWriter, bad)
	if v.PlanID != "" || len(v.Errors) == 0 || v.Errors[0].Code != "secret_in_manifest" {
		t.Fatalf("plan of a manifest with a secret = %+v", v)
	}
	raw, _ := json.Marshal(v)
	if strings.Contains(string(raw), manifestSecretLiteral) {
		t.Errorf("the plan view repeats the secret: %s", raw)
	}
	if !v.Invalid() || v.ErrorCode() != "secret_in_manifest" {
		t.Errorf("Invalid/ErrorCode = %v/%q", v.Invalid(), v.ErrorCode())
	}
	// The planned view of a stored secret shows only its placeholder, never its value.
	view := f.plan(cfgWriter, safeManifest)
	raw, _ = json.Marshal(view)
	if strings.Contains(string(raw), manifestSecretLiteral) {
		t.Errorf("a plan shows a stored secret: %s", raw)
	}
}

func TestManifest_InvalidYAMLIsAnErrorListNotAPlan(t *testing.T) {
	f := newManifestFixture(t)
	v := f.plan(cfgWriter, "version: 1\napp: [")
	if !v.Invalid() || v.PlanID != "" || v.ErrorCode() != "manifest_invalid" {
		t.Errorf("plan = %+v code %q", v, v.ErrorCode())
	}
}

func TestManifest_AnAppOutsideTheGrantIsUnknown(t *testing.T) {
	f := newManifestFixture(t)
	narrow := agent("tok-narrow", []string{"apps:read"}, f.other.ID)
	if _, err := f.m.Plan(narrow, safeManifest); !errors.Is(err, ErrNotFound) {
		t.Errorf("Plan of an app outside the grant: err = %v, want ErrNotFound", err)
	}
	byID := "version: 1\napp:\n  id: " + f.app.ID + "\n  healthUrl: http://127.0.0.1:1/h\n"
	if _, err := f.m.Plan(narrow, byID); !errors.Is(err, ErrNotFound) {
		t.Errorf("Plan by id outside the grant: err = %v, want ErrNotFound", err)
	}
}

func TestManifest_ApplySafeOnlyChangesTheStoresAndOnlyOnce(t *testing.T) {
	f := newManifestFixture(t)
	v := f.plan(cfgWriter, safeManifest)
	res, err := f.m.Apply(cfgWriter, v.PlanID)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(res.Applied) != 5 || len(res.Proposals) != 0 {
		t.Errorf("result = %+v", res)
	}
	a := f.reload()
	if a.HealthURL != "http://127.0.0.1:8080/healthz" || a.StartupTimeoutSec != 60 {
		t.Errorf("app = %+v", a)
	}
	if got, _ := f.args.Get(f.app.ID); strings.Join(got, " ") != "--port=9090" {
		t.Errorf("args = %v", got)
	}
	vars, _ := f.env.Get(f.app.ID)
	got := map[string]string{}
	for _, e := range vars {
		got[e.Name] = e.Value
	}
	if got["LOG_LEVEL"] != "debug" || got["API_TOKEN"] != manifestSecretLiteral {
		t.Errorf("env = %v (the secret must be kept, LOG_LEVEL changed)", got)
	}
	// OLD_FLAG is a non-secret the manifest does not name: env is declared as a whole, so it goes.
	if _, kept := got["OLD_FLAG"]; kept {
		t.Errorf("OLD_FLAG was not removed: %v", got)
	}
	if _, err := f.m.Apply(cfgWriter, v.PlanID); !errors.Is(err, store.ErrManifestPlanApplied) {
		t.Errorf("second Apply: err = %v, want ErrManifestPlanApplied", err)
	}
}

func TestManifest_ApplyMixedAppliesSafeAndProposesTheSensitive(t *testing.T) {
	f := newManifestFixture(t)
	v := f.plan(dangerAgent, mixedManifest)
	res, err := f.m.Apply(dangerAgent, v.PlanID)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(res.Applied) != 1 || res.Applied[0] != "app.healthUrl" || len(res.Proposals) != 1 {
		t.Fatalf("result = %+v", res)
	}
	a := f.reload()
	if a.HealthURL == "" {
		t.Error("the safe change was not applied")
	}
	if a.BinaryPath != "/opt/web-api/web-api" {
		t.Errorf("the sensitive change was applied without approval: %s", a.BinaryPath)
	}
	pv, err := f.props.Get(dangerAgent, res.Proposals[0])
	if err != nil || pv.Action != "manifest.apply_sensitive" || pv.Status != store.ProposalPending || pv.AppID != f.app.ID {
		t.Fatalf("proposal = %+v err %v", pv, err)
	}
	if f.sens.ran {
		t.Error("the proposal ran before approval")
	}
}

func TestManifest_SensitiveNeedsTheDangerousScopeAndAppliesNothingWithout(t *testing.T) {
	f := newManifestFixture(t)
	v := f.plan(cfgWriter, mixedManifest)
	if _, err := f.m.Apply(cfgWriter, v.PlanID); !errors.Is(err, ErrInsufficientScope) {
		t.Fatalf("Apply: err = %v, want ErrInsufficientScope", err)
	}
	if f.reload().HealthURL != "" {
		t.Error("the safe part was applied although the rest was refused (it must be all or nothing)")
	}
	// The refusal does not use up the plan: a token that may propose can still apply it.
	if _, err := f.m.Apply(dangerAgent, v.PlanID); err == nil || !errors.Is(err, ErrNotFound) {
		t.Errorf("another token applied the plan: err = %v, want ErrNotFound", err)
	}
}

func TestManifest_ApplyNeedsConfigWrite(t *testing.T) {
	f := newManifestFixture(t)
	v := f.plan(readerOnly, safeManifest)
	if _, err := f.m.Apply(readerOnly, v.PlanID); !errors.Is(err, ErrInsufficientScope) {
		t.Errorf("Apply with apps:read only: err = %v, want ErrInsufficientScope", err)
	}
}

func TestManifest_AStalePlanIsRefusedAndNotUsedUp(t *testing.T) {
	f := newManifestFixture(t)
	v := f.plan(cfgWriter, safeManifest)
	if err := f.args.Set(f.app.ID, []string{"--port=1111"}); err != nil { // the state moves on
		t.Fatal(err)
	}
	if _, err := f.m.Apply(cfgWriter, v.PlanID); !errors.Is(err, ErrManifestPlanStale) {
		t.Fatalf("Apply to a changed state: err = %v, want ErrManifestPlanStale", err)
	}
	if f.reload().HealthURL != "" {
		t.Error("a stale plan changed the app")
	}
}

func TestManifest_ExpiredPlanAndUnknownPlan(t *testing.T) {
	f := newManifestFixture(t)
	if _, err := f.m.Apply(cfgWriter, "nope"); !errors.Is(err, store.ErrManifestPlanNotFound) {
		t.Errorf("unknown plan: err = %v", err)
	}
	// An expired plan: store a plan whose expiry has passed.
	f.m.cfg.Plans.SetClock(func() time.Time { return time.Now().Add(-2 * time.Hour) })
	v := f.plan(cfgWriter, safeManifest)
	f.m.cfg.Plans.SetClock(time.Now)
	if _, err := f.m.Apply(cfgWriter, v.PlanID); !errors.Is(err, store.ErrManifestPlanExpired) {
		t.Errorf("expired plan: err = %v, want ErrManifestPlanExpired", err)
	}
}

func TestManifest_ApplyOfAnotherTokensPlanIsUnknown(t *testing.T) {
	f := newManifestFixture(t)
	v := f.plan(cfgWriter, safeManifest)
	other := agent("tok-other", []string{"apps:read", "config:write"}, "*")
	if _, err := f.m.Apply(other, v.PlanID); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestManifest_SessionAndLegacyTokenApplyEverythingDirectly(t *testing.T) {
	for name, c := range map[string]Caller{"session": ownerSession, "legacy_full": legacyFull} {
		t.Run(name, func(t *testing.T) {
			f := newManifestFixture(t)
			v := f.plan(c, mixedManifest)
			res, err := f.m.Apply(c, v.PlanID)
			if err != nil {
				t.Fatalf("Apply: %v", err)
			}
			if len(res.Proposals) != 0 || len(res.Applied) != 2 {
				t.Errorf("result = %+v", res)
			}
			if a := f.reload(); a.BinaryPath != "/opt/web-api2/web-api" || a.HealthURL == "" {
				t.Errorf("app = %+v", a)
			}
		})
	}
}

const newAppManifest = `version: 1
app:
  name: queue-worker
  serviceName: queue-worker.service
  binaryPath: /opt/queue-worker/queue-worker
  githubRepo: acme/queue-worker
  artifactName: queue-worker-linux
  runAsUser: svc-queue
  hardening: true
`

func TestManifest_NewAppIsAnApprovalPlanAndBecomesARegisterProposal(t *testing.T) {
	f := newManifestFixture(t)
	v := f.plan(dangerAgent, newAppManifest)
	if !v.New || v.AppID != "" || v.PlanID == "" {
		t.Fatalf("plan = %+v", v)
	}
	for _, c := range v.Changes {
		if c.Class != "requires_approval" {
			t.Errorf("a new app change is %s: %+v", c.Class, c)
		}
	}
	res, err := f.m.Apply(dangerAgent, v.PlanID)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(res.Applied) != 0 || len(res.Proposals) != 1 {
		t.Fatalf("result = %+v", res)
	}
	pv, err := f.props.Get(dangerAgent, res.Proposals[0])
	if err != nil || pv.Action != "app.register" {
		t.Fatalf("proposal = %+v err %v", pv, err)
	}
	if apps, _ := f.apps.List(); len(apps) != 2 {
		t.Errorf("a new-app apply created the app without approval: %d apps", len(apps))
	}
}

func TestManifest_NewAppNeedsAToken(t *testing.T) {
	f := newManifestFixture(t)
	v := f.plan(ownerSession, newAppManifest)
	var ve *ValidationError
	if _, err := f.m.Apply(ownerSession, v.PlanID); !errors.As(err, &ve) {
		t.Errorf("a session applying a new-app plan: err = %v, want a ValidationError", err)
	}
}

func TestManifest_ApplySensitiveChangesTheAppDirectly(t *testing.T) {
	f := newManifestFixture(t)
	err := f.m.ApplySensitive(f.app.ID, map[string]any{"app.binaryPath": "/opt/web-api2/web-api", "app.hardening": false})
	if err != nil {
		t.Fatalf("ApplySensitive: %v", err)
	}
	if a := f.reload(); a.BinaryPath != "/opt/web-api2/web-api" || a.Hardening {
		t.Errorf("app = %+v", a)
	}
	if err := f.m.ApplySensitive(f.app.ID, map[string]any{"app.healthUrl": "http://x"}); err == nil {
		t.Error("a safe path was accepted as a sensitive change")
	}
	if err := f.m.ApplySensitive(f.app.ID, map[string]any{"app.binaryPath": 7}); err == nil {
		t.Error("a binaryPath that is not a string was accepted")
	}
}

func TestManifest_StateFingerprintTracksTheApp(t *testing.T) {
	f := newManifestFixture(t)
	before, err := f.m.StateFingerprint(f.app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.args.Set(f.app.ID, []string{"--x"}); err != nil {
		t.Fatal(err)
	}
	after, _ := f.m.StateFingerprint(f.app.ID)
	if before == after || before == "" {
		t.Errorf("fingerprint did not change: %q %q", before, after)
	}
}
