package manifest

import (
	"strings"
	"testing"
)

// T097 (FR-055, R-L1, RN3-RN5): auto-deploy.yaml version 1. The parser is strict (unknown
// field = error, no aliases, one document), validates every value with the same rules as
// the REST API and refuses any literal secret. Errors never echo a value.

const okManifest = `version: 1
app:
  name: web-api
  healthUrl: http://127.0.0.1:8080/healthz
  startupTimeoutSec: 60
  soakSec: 120
  args: ["--port=8080", "--log=json"]
  env:
    - name: LOG_LEVEL
      value: info
    - name: DB_PASSWORD
      secret: true
`

func codes(errs []Error) []string {
	var out []string
	for _, e := range errs {
		out = append(out, e.Field+":"+e.Code)
	}
	return out
}

func hasError(errs []Error, field, code string) bool {
	for _, e := range errs {
		if e.Field == field && e.Code == code {
			return true
		}
	}
	return false
}

func TestParse_ValidManifest(t *testing.T) {
	m, errs := Parse([]byte(okManifest))
	if len(errs) != 0 || m == nil {
		t.Fatalf("a valid manifest: errs = %v", errs)
	}
	if m.Version != 1 || m.App.Name != "web-api" {
		t.Errorf("manifest = %+v", m)
	}
	if m.App.HealthURL == nil || *m.App.HealthURL != "http://127.0.0.1:8080/healthz" {
		t.Errorf("healthUrl = %v", m.App.HealthURL)
	}
	if m.App.StartupTimeoutSec == nil || *m.App.StartupTimeoutSec != 60 || m.App.SoakSec == nil || *m.App.SoakSec != 120 {
		t.Errorf("timeouts = %v %v", m.App.StartupTimeoutSec, m.App.SoakSec)
	}
	if m.App.Args == nil || len(*m.App.Args) != 2 {
		t.Errorf("args = %v", m.App.Args)
	}
	if m.App.Env == nil || len(*m.App.Env) != 2 || !(*m.App.Env)[1].Secret {
		t.Errorf("env = %+v", m.App.Env)
	}
	// An absent field is "unchanged", not zero: the pointers stay nil.
	m2, errs := Parse([]byte("version: 1\napp:\n  name: x\n"))
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	if m2.App.HealthURL != nil || m2.App.Hardening != nil || m2.App.Args != nil || m2.App.Env != nil || m2.App.SoakSec != nil {
		t.Errorf("absent fields must stay nil: %+v", m2.App)
	}
}

func TestParse_Rejections(t *testing.T) {
	cases := []struct {
		name  string
		yaml  string
		field string
		code  string
	}{
		{"unknown top-level field", "version: 1\napp:\n  name: x\nextra: 1\n", "extra", "unknown_field"},
		{"unknown app field", "version: 1\napp:\n  name: x\n  runasuser2: y\n", "app.runasuser2", "unknown_field"},
		{"unknown env field", "version: 1\napp:\n  name: x\n  env:\n    - name: A\n      value: b\n      sekret: true\n", "app.env[0].sekret", "unknown_field"},
		{"version missing", "app:\n  name: x\n", "version", "unsupported_version"},
		{"version 2", "version: 2\napp:\n  name: x\n", "version", "unsupported_version"},
		{"app missing", "version: 1\n", "app", "app_required"},
		{"neither id nor name", "version: 1\napp:\n  healthUrl: http://127.0.0.1/\n", "app", "app_required"},
		{"anchor", "version: 1\napp:\n  name: &n x\n", "", "yaml_alias"},
		{"alias", "version: 1\nx: &a [1]\napp:\n  name: x\n  args: *a\n", "", "yaml_alias"},
		{"two documents", "version: 1\napp:\n  name: x\n---\nversion: 1\napp:\n  name: y\n", "", "multiple_documents"},
		{"not a mapping", "- a\n- b\n", "", "invalid_yaml"},
		{"syntax error", "version: 1\napp: [unclosed\n", "", "invalid_yaml"},
		{"wrong type", "version: 1\napp:\n  name: x\n  soakSec: many\n", "", "invalid_yaml"},
		{"healthUrl with credentials", "version: 1\napp:\n  name: x\n  healthUrl: http://u:p@host/\n", "app.healthUrl", "validation_failed"},
		{"startup out of range", "version: 1\napp:\n  name: x\n  startupTimeoutSec: 4\n", "app.startupTimeoutSec", "validation_failed"},
		{"soak out of range", "version: 1\napp:\n  name: x\n  soakSec: 601\n", "app.soakSec", "validation_failed"},
		{"runAsUser invalid", "version: 1\napp:\n  name: x\n  runAsUser: \"Root User\"\n", "app.runAsUser", "validation_failed"},
		{"binaryPath relative", "version: 1\napp:\n  name: x\n  binaryPath: relative/bin\n", "app.binaryPath", "validation_failed"},
		{"serviceName invalid", "version: 1\napp:\n  name: x\n  serviceName: \"-bad.service\"\n", "app.serviceName", "validation_failed"},
		{"githubRepo invalid", "version: 1\napp:\n  name: x\n  githubRepo: notarepo\n", "app.githubRepo", "validation_failed"},
		{"env name invalid", "version: 1\napp:\n  name: x\n  env:\n    - name: \"A=B\"\n      value: v\n", "app.env[0].name", "validation_failed"},
		{"env duplicate", "version: 1\napp:\n  name: x\n  env:\n    - name: A\n      value: 1\n    - name: A\n      value: 2\n", "app.env[1].name", "duplicate_env"},
		{"env without value or secret", "version: 1\napp:\n  name: x\n  env:\n    - name: A\n", "app.env[0]", "validation_failed"},
		{"arg with newline", "version: 1\napp:\n  name: x\n  args: [\"a\\nb\"]\n", "app.args[0]", "validation_failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m, errs := Parse([]byte(c.yaml))
			if m != nil || len(errs) == 0 {
				t.Fatalf("accepted: %+v", m)
			}
			if !hasError(errs, c.field, c.code) {
				t.Errorf("errors = %v, want %s:%s", codes(errs), c.field, c.code)
			}
		})
	}
}

func TestParse_SizeLimit(t *testing.T) {
	big := "version: 1\napp:\n  name: x\n  args:\n" + strings.Repeat("    - aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n", 1200)
	if len(big) <= MaxBytes {
		t.Fatalf("fixture is %d bytes, must exceed %d", len(big), MaxBytes)
	}
	if m, errs := Parse([]byte(big)); m != nil || !hasError(errs, "", "too_large") {
		t.Fatalf("a %d-byte manifest: m=%v errs=%v, want too_large", len(big), m != nil, codes(errs))
	}
	if m, errs := Parse(nil); m != nil || len(errs) == 0 {
		t.Fatal("an empty manifest was accepted")
	}
}

// FR-055: a literal secret is refused: a variable marked secret that carries a value, a value
// under a secret-looking name, and a value (in env or args) that looks like a credential.
func TestParse_LiteralSecretsAreRefused(t *testing.T) {
	const tokenValue = "ghp_0123456789abcdefghijklmnopqrstuvwxyzAB"
	cases := []struct {
		name, yaml, field string
	}{
		{"secret:true with a value", "version: 1\napp:\n  name: x\n  env:\n    - name: ANYTHING\n      secret: true\n      value: hunter2hunter2\n", "app.env[0]"},
		{"secret-looking name with a value", "version: 1\napp:\n  name: x\n  env:\n    - name: API_TOKEN\n      value: plainvalue123\n", "app.env[0]"},
		{"password name", "version: 1\napp:\n  name: x\n  env:\n    - name: DB_PASSWORD\n      value: p4ss\n", "app.env[0]"},
		{"credential-looking value under a neutral name", "version: 1\napp:\n  name: x\n  env:\n    - name: NOTE\n      value: " + tokenValue + "\n", "app.env[0]"},
		{"credential-looking argument", "version: 1\napp:\n  name: x\n  args: [\"--token=" + tokenValue + "\"]\n", "app.args[0]"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m, errs := Parse([]byte(c.yaml))
			if m != nil || !hasError(errs, c.field, "secret_in_manifest") {
				t.Fatalf("errors = %v, want %s:secret_in_manifest", codes(errs), c.field)
			}
			for _, e := range errs {
				for _, leak := range []string{"hunter2hunter2", "plainvalue123", "p4ss", tokenValue} {
					if strings.Contains(e.Message, leak) || strings.Contains(e.Field, leak) {
						t.Errorf("the error %+v repeats the secret value", e)
					}
				}
			}
		})
	}
	// A non-secret value under a neutral name is fine, and so is an explicit secret:false.
	if m, errs := Parse([]byte("version: 1\napp:\n  name: x\n  env:\n    - name: LOG_LEVEL\n      value: debug\n    - name: API_KEY_HEADER\n      secret: false\n      value: X-Api-Key\n")); m == nil {
		t.Errorf("a plain manifest was refused: %v", errs)
	}
}

// An error message never contains a value from the manifest, whatever the failure.
func TestParse_ErrorsNeverEchoValues(t *testing.T) {
	_, errs := Parse([]byte("version: 1\napp:\n  name: x\n  soakSec: sup3rS3cretValue\n"))
	for _, e := range errs {
		if strings.Contains(e.Message, "sup3rS3cretValue") {
			t.Errorf("error %+v echoes a manifest value", e)
		}
	}
	_, errs = Parse([]byte("version: 1\napp:\n  name: x\n  healthUrl: \"http://user:sup3rS3cretValue@host/\"\n"))
	for _, e := range errs {
		if strings.Contains(e.Message, "sup3rS3cretValue") {
			t.Errorf("error %+v echoes a manifest value", e)
		}
	}
}
