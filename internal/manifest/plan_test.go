package manifest

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden plan files")

// fixtureCurrent is the stored state every plan test starts from.
func fixtureCurrent() *Current {
	return &Current{
		AppID: "app-1", Name: "web-api", ServiceName: "web-api.service", BinaryPath: "/opt/web-api/web-api",
		GithubRepo: "acme/web-api", ArtifactName: "web-api-linux", RunAsUser: "svc-web", Hardening: true,
		HealthURL: "http://127.0.0.1:8080/healthz", RequireDigest: true, Enabled: true,
		StartupTimeoutSec: 30, SoakSec: 0,
		Args: []string{"--port=8080"},
		Env: []EnvState{
			{Name: "LOG_LEVEL", Value: "info"},
			{Name: "DB_PASSWORD", Secret: true}, // the value is never given to the planner
		},
	}
}

func mustParse(t *testing.T, y string) *Manifest {
	t.Helper()
	m, errs := Parse([]byte(y))
	if m == nil {
		t.Fatalf("Parse: %v", errs)
	}
	return m
}

func changeByPath(r Result, path string) *Change {
	for i := range r.Changes {
		if r.Changes[i].Path == path {
			return &r.Changes[i]
		}
	}
	return nil
}

// US13.1: healthUrl and args are safe changes.
func TestPlan_HealthURLAndArgsAreSafe(t *testing.T) {
	r := Plan(mustParse(t, "version: 1\napp:\n  name: web-api\n  healthUrl: http://127.0.0.1:8080/ready\n  args: [\"--port=8080\", \"--log=json\"]\n"), fixtureCurrent())
	if len(r.Errors) != 0 || len(r.Changes) != 2 {
		t.Fatalf("plan = %+v", r)
	}
	for _, p := range []string{"app.healthUrl", "app.args"} {
		c := changeByPath(r, p)
		if c == nil || c.Class != ClassSafe {
			t.Errorf("%s = %+v, want a safe change", p, c)
		}
	}
	if c := changeByPath(r, "app.healthUrl"); c != nil && (c.From != "http://127.0.0.1:8080/healthz" || c.To != "http://127.0.0.1:8080/ready") {
		t.Errorf("healthUrl change = %+v", c)
	}
}

// US13.2: the sensitive fields always need approval.
func TestPlan_SensitiveFieldsRequireApproval(t *testing.T) {
	r := Plan(mustParse(t, `version: 1
app:
  name: web-api
  runAsUser: root
  binaryPath: /opt/other/bin
  serviceName: other.service
  githubRepo: acme/other
  artifactName: other-linux
  hardening: false
`), fixtureCurrent())
	if len(r.Errors) != 0 {
		t.Fatalf("errors = %v", r.Errors)
	}
	for _, p := range []string{"app.runAsUser", "app.binaryPath", "app.serviceName", "app.githubRepo", "app.artifactName", "app.hardening"} {
		c := changeByPath(r, p)
		if c == nil || c.Class != ClassRequiresApproval {
			t.Errorf("%s = %+v, want requires_approval", p, c)
		}
	}
}

// A value equal to the stored one is no change, whatever its class (RN5: write fields
// explicitly; an explicit field that already holds is a no-op).
func TestPlan_UnchangedManifestHasNoChanges(t *testing.T) {
	r := Plan(mustParse(t, `version: 1
app:
  name: web-api
  serviceName: web-api.service
  binaryPath: /opt/web-api/web-api
  githubRepo: acme/web-api
  artifactName: web-api-linux
  runAsUser: svc-web
  hardening: true
  healthUrl: http://127.0.0.1:8080/healthz
  requireDigest: true
  enabled: true
  startupTimeoutSec: 30
  soakSec: 0
  args: ["--port=8080"]
  env:
    - name: LOG_LEVEL
      value: info
    - name: DB_PASSWORD
      secret: true
`), fixtureCurrent())
	if len(r.Errors) != 0 || len(r.Changes) != 0 {
		t.Fatalf("plan = %+v, want no change", r)
	}
}

// Turning hardening ON is safe; only turning it off needs approval.
func TestPlan_HardeningOnIsSafeOffIsNot(t *testing.T) {
	cur := fixtureCurrent()
	cur.Hardening = false
	on := Plan(mustParse(t, "version: 1\napp:\n  name: web-api\n  hardening: true\n"), cur)
	if c := changeByPath(on, "app.hardening"); c == nil || c.Class != ClassSafe {
		t.Errorf("hardening on = %+v, want safe", c)
	}
	off := Plan(mustParse(t, "version: 1\napp:\n  name: web-api\n  hardening: false\n"), fixtureCurrent())
	if c := changeByPath(off, "app.hardening"); c == nil || c.Class != ClassRequiresApproval {
		t.Errorf("hardening off = %+v, want requires_approval", c)
	}
}

func TestPlan_HealthPolicyIsSafe(t *testing.T) {
	r := Plan(mustParse(t, "version: 1\napp:\n  name: web-api\n  startupTimeoutSec: 90\n  soakSec: 120\n  requireDigest: false\n  enabled: false\n"), fixtureCurrent())
	for _, p := range []string{"app.startupTimeoutSec", "app.soakSec", "app.requireDigest", "app.enabled"} {
		if c := changeByPath(r, p); c == nil || c.Class != ClassSafe {
			t.Errorf("%s = %+v, want safe", p, c)
		}
	}
}

// Env: non-secret variables are declarative and safe; a secret is only ever declared, never
// valued, never shown, never removed by omission.
func TestPlan_Env(t *testing.T) {
	cur := fixtureCurrent()
	r := Plan(mustParse(t, `version: 1
app:
  name: web-api
  env:
    - name: LOG_LEVEL
      value: debug
    - name: REGION
      value: eu
    - name: DB_PASSWORD
      secret: true
    - name: NEW_SECRET
      secret: true
`), cur)
	if len(r.Errors) != 0 {
		t.Fatalf("errors = %v", r.Errors)
	}
	if c := changeByPath(r, "app.env.LOG_LEVEL"); c == nil || c.Class != ClassSafe || c.From != "info" || c.To != "debug" {
		t.Errorf("LOG_LEVEL = %+v", c)
	}
	if c := changeByPath(r, "app.env.REGION"); c == nil || c.Class != ClassSafe || c.From != nil || c.To != "eu" {
		t.Errorf("REGION = %+v", c)
	}
	if c := changeByPath(r, "app.env.DB_PASSWORD"); c != nil {
		t.Errorf("an existing secret declared again must be no change: %+v", c)
	}
	c := changeByPath(r, "app.env.NEW_SECRET")
	if c == nil || c.Class != ClassRequiresApproval {
		t.Fatalf("NEW_SECRET = %+v, want requires_approval (the owner sets the value)", c)
	}
	if c.To != SecretPlaceholder {
		t.Errorf("a secret is shown as %q, got %v", SecretPlaceholder, c.To)
	}

	// Removal of a non-secret variable (env present, name missing) is safe; a secret that is
	// left out of the list is kept (secrets are changed only through proposals).
	r = Plan(mustParse(t, "version: 1\napp:\n  name: web-api\n  env:\n    - name: REGION\n      value: eu\n"), cur)
	if c := changeByPath(r, "app.env.LOG_LEVEL"); c == nil || c.Class != ClassSafe || c.To != nil || c.From != "info" {
		t.Errorf("removed LOG_LEVEL = %+v, want safe, from info to nil", c)
	}
	if c := changeByPath(r, "app.env.DB_PASSWORD"); c != nil {
		t.Errorf("a secret omitted from the list was planned for removal: %+v", c)
	}
	// An empty list means "no variables": still no removal of a secret.
	r = Plan(mustParse(t, "version: 1\napp:\n  name: web-api\n  env: []\n"), cur)
	if c := changeByPath(r, "app.env.DB_PASSWORD"); c != nil {
		t.Errorf("env: [] removes a secret: %+v", c)
	}
}

// A literal value for a variable that is stored as a secret is refused, and the stored value
// (which the planner is never given) cannot appear in the plan.
func TestPlan_LiteralValueForAStoredSecretIsRefused(t *testing.T) {
	r := Plan(mustParse(t, "version: 1\napp:\n  name: web-api\n  env:\n    - name: DB_PASSWORD\n      secret: false\n      value: notasecretlooking\n"), fixtureCurrent())
	if !hasError(r.Errors, "app.env[0]", "secret_in_manifest") {
		t.Fatalf("errors = %v, want app.env[0]:secret_in_manifest", codes(r.Errors))
	}
	if len(r.Changes) != 0 {
		t.Errorf("a refused plan still lists changes: %+v", r.Changes)
	}
	raw, _ := json.Marshal(r)
	if strings.Contains(string(raw), "notasecretlooking") {
		t.Errorf("the plan repeats the literal: %s", raw)
	}
}

// A new app (no stored state): every field is a creation and needs approval; the identity and
// the fields a service cannot run without are required.
func TestPlan_NewApp(t *testing.T) {
	full := `version: 1
app:
  name: queue-worker
  serviceName: queue-worker.service
  binaryPath: /opt/queue-worker/queue-worker
  githubRepo: acme/queue-worker
  artifactName: queue-worker-linux
  runAsUser: svc-queue
  hardening: true
  healthUrl: http://127.0.0.1:9100/healthz
`
	r := Plan(mustParse(t, full), nil)
	if len(r.Errors) != 0 || !r.New || r.AppID != "" {
		t.Fatalf("plan = %+v", r)
	}
	if len(r.Changes) == 0 {
		t.Fatal("no changes for a new app")
	}
	for _, c := range r.Changes {
		if c.Class != ClassRequiresApproval || c.From != nil {
			t.Errorf("change %+v, want requires_approval from nil", c)
		}
	}
	r = Plan(mustParse(t, "version: 1\napp:\n  name: queue-worker\n"), nil)
	for _, f := range []string{"app.serviceName", "app.binaryPath", "app.githubRepo", "app.artifactName"} {
		if !hasError(r.Errors, f, "missing_field") {
			t.Errorf("errors = %v, want %s:missing_field", codes(r.Errors), f)
		}
	}
	// the identity of an existing app is by id or name; a new app needs a name
	r = Plan(mustParse(t, "version: 1\napp:\n  id: abc\n"), nil)
	if !hasError(r.Errors, "app.name", "missing_field") {
		t.Errorf("errors = %v, want app.name:missing_field", codes(r.Errors))
	}
}

// The id (when given) must belong to the app the plan is made for.
func TestPlan_IdentityMustMatchTheStoredApp(t *testing.T) {
	r := Plan(mustParse(t, "version: 1\napp:\n  id: other-id\n  name: web-api\n"), fixtureCurrent())
	if !hasError(r.Errors, "app.id", "validation_failed") {
		t.Errorf("errors = %v, want app.id:validation_failed", codes(r.Errors))
	}
	r = Plan(mustParse(t, "version: 1\napp:\n  id: app-1\n  name: renamed\n"), fixtureCurrent())
	if c := changeByPath(r, "app.name"); c == nil || c.Class != ClassSafe || c.To != "renamed" {
		t.Errorf("a rename = %+v, want a safe change", c)
	}
}

func TestPlan_OrderIsDeterministic(t *testing.T) {
	y := "version: 1\napp:\n  name: web-api\n  soakSec: 10\n  healthUrl: http://127.0.0.1:8080/x\n  args: [a]\n  startupTimeoutSec: 40\n"
	first := Plan(mustParse(t, y), fixtureCurrent())
	for i := 0; i < 20; i++ {
		again := Plan(mustParse(t, y), fixtureCurrent())
		a, _ := json.Marshal(first)
		b, _ := json.Marshal(again)
		if string(a) != string(b) {
			t.Fatalf("run %d differs:\n%s\n%s", i, a, b)
		}
	}
	for i := 1; i < len(first.Changes); i++ {
		if first.Changes[i-1].Path > first.Changes[i].Path {
			t.Errorf("changes are not sorted by path: %v", first.Changes)
		}
	}
}

// The state fingerprint changes when the stored state changes, and not for the same state.
func TestFingerprint(t *testing.T) {
	a, b := fixtureCurrent(), fixtureCurrent()
	if Fingerprint(a) != Fingerprint(b) || Fingerprint(a) == "" {
		t.Fatal("the same state must give the same non-empty fingerprint")
	}
	b.SoakSec = 5
	if Fingerprint(a) == Fingerprint(b) {
		t.Error("a changed field did not change the fingerprint")
	}
	c := fixtureCurrent()
	c.Env[1].Secret = false
	if Fingerprint(a) == Fingerprint(c) {
		t.Error("a changed secret flag did not change the fingerprint")
	}
	if Fingerprint(nil) == "" {
		t.Error("a new app (nil state) needs a fingerprint too")
	}
}

// Golden plans: a manifest file + the plan it must produce against fixtureCurrent.
func TestPlan_Golden(t *testing.T) {
	files, err := filepath.Glob("testdata/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no testdata manifests: %v", err)
	}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".yaml")
		t.Run(name, func(t *testing.T) {
			src, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			m, perrs := Parse(src)
			var r Result
			if m == nil {
				r = Result{Changes: []Change{}, Errors: perrs}
			} else {
				cur := fixtureCurrent()
				if strings.HasPrefix(name, "new_") {
					cur = nil
				}
				r = Plan(m, cur)
			}
			got, err := json.MarshalIndent(r, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, '\n')
			if strings.Contains(string(got), "this-literal-must-never-appear") {
				t.Fatalf("the plan repeats a literal from the manifest:\n%s", got)
			}
			golden := strings.TrimSuffix(f, ".yaml") + ".golden.json"
			if *update {
				if err := os.WriteFile(golden, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatalf("missing golden (run with -update): %v", err)
			}
			if string(got) != string(want) {
				t.Errorf("plan differs from %s:\n--- got\n%s--- want\n%s", golden, got, want)
			}
		})
	}
}
