package ops

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/store"
	_ "modernc.org/sqlite"
)

// 003 M (FR-056, US14, LV-05, LV-06, R-M1; T099): an agent registers an app through the proposal
// app.register. The service refuses an app that would run as root or unhardened, or whose binary
// is under /root, unless the proposal says so explicitly; once the owner approved, it creates the
// app, writes the unit and enables it, and answers the webhook secret ONCE.

const registerSecretMarker = "whsec"

type registerFixture struct {
	t     *testing.T
	r     *Register
	apps  *store.AppStore
	env   *store.AppEnvStore
	args  *store.AppArgsStore
	units string
	ctl   []string // systemctl calls
}

func newRegisterFixture(t *testing.T) *registerFixture {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "register.db"))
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
	f := &registerFixture{t: t, apps: apps, env: envStore, args: argsStore, units: filepath.Join(t.TempDir(), "units")}
	if err := os.MkdirAll(f.units, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(deploy.SetSystemdUnitDirForTest(f.units))
	t.Cleanup(deploy.SetRunSystemctlForTest(func(name string, args ...string) ([]byte, error) {
		f.ctl = append(f.ctl, name+" "+strings.Join(args, " "))
		return []byte("ok\n"), nil
	}))
	lookup := func(name string) (*user.User, error) {
		if name == "svc-queue" || name == "svc-web" {
			return &user.User{Username: name}, nil
		}
		return nil, user.UnknownUserError(name)
	}
	f.r = NewRegister(RegisterConfig{Apps: apps, Service: NewService(apps, envStore, argsStore), LookupUser: lookup, PublicURL: "https://deploy.example.test"})
	return f
}

func goodRegister() RegisterParams {
	hardening := true
	user := "svc-queue"
	return RegisterParams{Name: "queue-worker", ServiceName: "queue-worker.service", BinaryPath: "/opt/queue-worker/queue-worker",
		GithubRepo: "acme/queue-worker", ArtifactName: "queue-worker-linux", RunAsUser: &user, Hardening: &hardening,
		Args: []string{"--queue=default"}, Env: []RegisterEnv{{Name: "LOG_LEVEL", Value: "info"}}}
}

func fieldsOf(errs []FieldError) string {
	var out []string
	for _, e := range errs {
		out = append(out, e.Field)
	}
	return strings.Join(out, ",")
}

func TestRegister_CheckAcceptsAHardenedNonRootExistingUser(t *testing.T) {
	f := newRegisterFixture(t)
	if errs := f.r.Check(goodRegister()); len(errs) != 0 {
		t.Errorf("a good registration was refused: %+v", errs)
	}
}

func TestRegister_CheckRefusesRootMissingAndUnknownUsers(t *testing.T) {
	f := newRegisterFixture(t)
	cases := map[string]*string{"absent": nil, "empty": strp(""), "root": strp("root"), "unknown": strp("nobody-here")}
	for name, u := range cases {
		t.Run(name, func(t *testing.T) {
			p := goodRegister()
			p.RunAsUser = u
			errs := f.r.Check(p)
			if fieldsOf(errs) != "runAsUser" {
				t.Errorf("errors = %+v, want one on runAsUser", errs)
			}
		})
	}
}

func TestRegister_CheckNeedsHardeningUnlessOverridden(t *testing.T) {
	f := newRegisterFixture(t)
	off := false
	p := goodRegister()
	p.Hardening = &off
	if fieldsOf(f.r.Check(p)) != "hardening" {
		t.Errorf("an unhardened registration was accepted: %+v", f.r.Check(p))
	}
	p.Override = &RegisterOverride{Hardening: true}
	if errs := f.r.Check(p); len(errs) != 0 {
		t.Errorf("the explicit override was refused: %+v", errs)
	}
	// An override of something else does not unlock hardening.
	p.Override = &RegisterOverride{BinaryPath: true}
	if fieldsOf(f.r.Check(p)) != "hardening" {
		t.Errorf("another override unlocked hardening: %+v", f.r.Check(p))
	}
}

func TestRegister_CheckRefusesABinaryUnderRootUnlessOverridden(t *testing.T) {
	f := newRegisterFixture(t)
	for _, path := range []string{"/root/app/app", "/root", "/root/../root/x", "/opt/../root/x"} {
		p := goodRegister()
		p.BinaryPath = path
		if fieldsOf(f.r.Check(p)) != "binaryPath" {
			t.Errorf("%s: errors = %+v, want one on binaryPath", path, f.r.Check(p))
		}
		p.Override = &RegisterOverride{BinaryPath: true}
		if errs := f.r.Check(p); len(errs) != 0 {
			t.Errorf("%s with the override: %+v", path, errs)
		}
	}
	p := goodRegister()
	p.BinaryPath = "/rootless/app" // only the directory /root itself is special
	if errs := f.r.Check(p); len(errs) != 0 {
		t.Errorf("/rootless/app was refused: %+v", errs)
	}
}

func TestRegister_RunCreatesTheAppWritesTheUnitAndEnablesIt(t *testing.T) {
	f := newRegisterFixture(t)
	res, err := f.r.Run(goodRegister())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.App == nil || res.App.Name != "queue-worker" || !res.App.Hardening || res.App.RunAsUser != "svc-queue" {
		t.Fatalf("app = %+v", res.App)
	}
	if res.WebhookSecret == "" {
		t.Error("no webhook secret answered")
	}
	if res.WebhookURL != "https://deploy.example.test/webhook" {
		t.Errorf("webhookUrl = %q", res.WebhookURL)
	}
	if !strings.Contains(res.CISnippet, "https://deploy.example.test/webhook") || strings.Contains(res.CISnippet, res.WebhookSecret) {
		t.Errorf("ciSnippet = %q (it names the URL and never the secret)", res.CISnippet)
	}
	// the secret is stored hashed, never as given
	got, _ := f.apps.GetBySecretHash(store.HashSecret(res.WebhookSecret))
	if got == nil || got.ID != res.App.ID {
		t.Error("the answered secret does not authenticate the new app")
	}
	unit, err := os.ReadFile(filepath.Join(f.units, "queue-worker.service"))
	if err != nil {
		t.Fatalf("the unit was not written: %v", err)
	}
	if !strings.Contains(string(unit), "User=svc-queue") || !strings.Contains(string(unit), "--queue=default") {
		t.Errorf("unit = %s", unit)
	}
	enabled := false
	for _, c := range f.ctl {
		if strings.Contains(c, "enable") && strings.Contains(c, "queue-worker") {
			enabled = true
		}
	}
	if !enabled {
		t.Errorf("the unit was not enabled: %v", f.ctl)
	}
	vars, _ := f.env.Get(res.App.ID)
	if len(vars) != 1 || vars[0].Name != "LOG_LEVEL" || vars[0].Value != "info" {
		t.Errorf("env = %+v", vars)
	}
}

func TestRegister_RunAgainDoesNotRotateTheSecretOrMakeASecondApp(t *testing.T) {
	f := newRegisterFixture(t)
	first, err := f.r.Run(goodRegister())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.r.Run(goodRegister()); !errors.Is(err, store.ErrDuplicateApp) {
		t.Fatalf("second Run: err = %v, want ErrDuplicateApp", err)
	}
	if list, _ := f.apps.List(); len(list) != 1 {
		t.Errorf("%d apps, want 1", len(list))
	}
	if got, _ := f.apps.GetBySecretHash(store.HashSecret(first.WebhookSecret)); got == nil {
		t.Error("the first secret stopped working: a repeat rotated it")
	}
}

func TestRegister_AnUnmanagedUnitFileLeavesNoAppBehind(t *testing.T) {
	f := newRegisterFixture(t)
	if err := os.MkdirAll(f.units, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.units, "queue-worker.service"), []byte("[Service]\nExecStart=/bin/true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := f.r.Run(goodRegister())
	if !errors.Is(err, ErrUnitUnmanaged) {
		t.Fatalf("err = %v, want ErrUnitUnmanaged", err)
	}
	if list, _ := f.apps.List(); len(list) != 0 {
		t.Errorf("a failed registration left %d apps behind", len(list))
	}
}

func TestRegister_ParseParamsIsStrict(t *testing.T) {
	good := `{"name":"q","serviceName":"q.service","binaryPath":"/opt/q/q","githubRepo":"a/b","artifactName":"q","runAsUser":"svc-queue"}`
	if _, err := ParseRegisterParams(json.RawMessage(good)); err != nil {
		t.Errorf("good params: %v", err)
	}
	for name, bad := range map[string]string{
		"unknown field":  `{"name":"q","serviceName":"q.service","binaryPath":"/opt/q/q","githubRepo":"a/b","extra":1}`,
		"trailing data":  good + `{}`,
		"not an object":  `[]`,
		"secret env key": `{"name":"q","env":[{"name":"A","value":"b","secret":true}]}`,
	} {
		if _, err := ParseRegisterParams(json.RawMessage(bad)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
