package admin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 E (FR-011, FR-012, FR-013, SC-004, NC-38; Q14, Q22 approved): a scoped token reads
// env with secret values masked (value null + fingerprint); sessions and legacy_full tokens
// keep the v1.18.0 values. PATCH set/unset changes only the named vars; a scoped PUT that
// would drop or change a secret is refused; a scoped change of a secret needs approval; a
// PUT response never carries secret values to a scoped token; only a session can reveal a
// secret value, and that is audited.

const envSecretValue = "synthetic-bot-token-0123456789"

func newEnvScopedEnv(t *testing.T) (*scopedEnv, string, *store.EnvFlagsStore) {
	t.Helper()
	e := newScopedEnv(t)
	flags, err := store.NewEnvFlagsStore(e.db)
	mutevMust(t, err)
	h := NewAppEnvHandler(e.apps, e.env)
	h.SetEnvFlags(flags)
	RegisterAppEnvRoutesHertz(e.h, h, e.mw)
	a := e.app(t, "alpha")
	mutevMust(t, e.env.Set(a, []store.EnvVar{{Name: "PORT", Value: "8080"}, {Name: "BOT_TOKEN", Value: envSecretValue}}))
	mutevMust(t, flags.Ensure(a, []string{"PORT", "BOT_TOKEN"}))
	return e, a, flags
}

// do performs a request with a bearer token ("Bearer …") or the session ("" = cookie with
// the CSRF headers of the panel).
func (e *scopedEnv) do(t *testing.T, method, path, bearer, body string) (int, map[string]any, string) {
	t.Helper()
	hs := []ut.Header{{Key: "Content-Type", Value: "application/json"}}
	if bearer != "" {
		hs = append(hs, ut.Header{Key: "Authorization", Value: bearer})
	} else {
		hs = append(hs, ut.Header{Key: "Cookie", Value: e.cookie}, ut.Header{Key: "X-Admin-Request", Value: "true"}, ut.Header{Key: "Sec-Fetch-Site", Value: "same-origin"})
	}
	var b *ut.Body
	if body != "" {
		b = &ut.Body{Body: strings.NewReader(body), Len: len(body)}
	}
	r := ut.PerformRequest(e.h.Engine, method, "http://app.test"+path, b, hs...).Result()
	var out map[string]any
	_ = json.Unmarshal(r.Body(), &out)
	return r.StatusCode(), out, string(r.Body())
}

func envItem(t *testing.T, body map[string]any, name string) map[string]any {
	t.Helper()
	items, _ := body["envVars"].([]any)
	for _, it := range items {
		if m, _ := it.(map[string]any); m["name"] == name {
			return m
		}
	}
	t.Fatalf("env var %s missing in %v", name, body)
	return nil
}

func legacyTokenFor(t *testing.T, e *scopedEnv) string {
	t.Helper()
	full, hash, prefix, err := auth.GenerateToken()
	mutevMust(t, err)
	mutevMust(t, e.tokens.Create(&store.APIToken{ID: "legacy-1", UserID: e.userID, Name: "old", TokenHash: hash, Prefix: prefix}))
	return "Bearer " + full
}

func TestEnv_ScopedTokenSeesMaskedSecrets(t *testing.T) {
	e, a, _ := newEnvScopedEnv(t)
	tok := e.token(t, []string{auth.ScopeAppsRead}, []string{a})
	st, body, raw := e.do(t, "GET", "/admin/api/v1/apps/"+a+"/env", tok, "")
	if st != 200 || strings.Contains(raw, envSecretValue) {
		t.Fatalf("scoped GET env: %d %s", st, raw)
	}
	sum := sha256.Sum256([]byte(envSecretValue))
	secret := envItem(t, body, "BOT_TOKEN")
	if secret["value"] != nil || secret["secret"] != true || secret["set"] != true || secret["fingerprint"] != "sha256:"+hex.EncodeToString(sum[:])[:12] {
		t.Errorf("secret var for a scoped token = %v", secret)
	}
	if port := envItem(t, body, "PORT"); port["value"] != "8080" || port["secret"] != false {
		t.Errorf("non-secret var = %v", port)
	}
}

func TestEnv_SessionAndLegacyUnchanged(t *testing.T) {
	e, a, _ := newEnvScopedEnv(t)
	for who, bearer := range map[string]string{"session": "", "legacy_full": legacyTokenFor(t, e)} {
		st, body, _ := e.do(t, "GET", "/admin/api/v1/apps/"+a+"/env", bearer, "")
		if v := envItem(t, body, "BOT_TOKEN")["value"]; st != 200 || v != envSecretValue {
			t.Errorf("%s GET env: %d BOT_TOKEN value %v, want the v1.18.0 value", who, st, v)
		}
	}
}

func TestEnv_PatchPreservesSecrets(t *testing.T) {
	e, a, _ := newEnvScopedEnv(t)
	tok := e.token(t, []string{auth.ScopeConfigWrite}, []string{a})
	st, body, raw := e.do(t, "PATCH", "/admin/api/v1/apps/"+a+"/env", tok, `{"set":{"PORT":"9090","LOG_LEVEL":"debug"}}`)
	if st != 200 || body["requiresUnitApply"] != true {
		t.Fatalf("scoped PATCH of non-secret vars: %d %s", st, raw)
	}
	vars, err := e.env.Get(a)
	mutevMust(t, err)
	got := map[string]string{}
	for _, v := range vars {
		got[v.Name] = v.Value
	}
	if got["PORT"] != "9090" || got["LOG_LEVEL"] != "debug" || got["BOT_TOKEN"] != envSecretValue || len(got) != 3 {
		t.Errorf("env after PATCH = %v, want PORT/LOG_LEVEL changed and BOT_TOKEN kept", got)
	}
	// dryRun reports the diff and changes nothing.
	st, body, raw = e.do(t, "PATCH", "/admin/api/v1/apps/"+a+"/env?dryRun=true", tok, `{"unset":["LOG_LEVEL"]}`)
	if st != 200 || !strings.Contains(raw, `"change":"remove"`) {
		t.Fatalf("dryRun: %d %s", st, raw)
	}
	if vars, _ := e.env.Get(a); len(vars) != 3 {
		t.Errorf("dryRun changed the env: %v", vars)
	}
	// Strict body (R-B4).
	if st, _, raw := e.do(t, "PATCH", "/admin/api/v1/apps/"+a+"/env", tok, `{"set":{"PORT":"1"},"replace":true}`); st != 400 {
		t.Errorf("PATCH with an unknown field: %d %s, want 400", st, raw)
	}
}

func TestEnv_ScopedPutDroppingSecretRejected(t *testing.T) {
	e, a, _ := newEnvScopedEnv(t)
	tok := e.token(t, []string{auth.ScopeConfigWrite}, []string{a})
	st, body, raw := e.do(t, "PUT", "/admin/api/v1/apps/"+a+"/env", tok, `{"envVars":[{"name":"PORT","value":"1"}]}`)
	if st != 400 || body["code"] != "validation_failed" || !strings.Contains(raw, "PATCH") {
		t.Errorf("scoped PUT that drops BOT_TOKEN: %d %s, want 400 pointing to PATCH", st, raw)
	}
	if vars, _ := e.env.Get(a); len(vars) != 2 {
		t.Errorf("the refused PUT changed the env: %v", vars)
	}
	// The session keeps the v1 replace-all behaviour.
	if st, _, raw := e.do(t, "PUT", "/admin/api/v1/apps/"+a+"/env", "", `{"envVars":[{"name":"PORT","value":"1"}]}`); st != 200 {
		t.Errorf("session PUT: %d %s", st, raw)
	}
}

func TestEnv_ScopedPatchSecretRequiresApproval(t *testing.T) {
	e, a, _ := newEnvScopedEnv(t)
	tok := e.token(t, []string{auth.ScopeConfigWrite, auth.ScopeSecretsWrite}, []string{a})
	for _, body := range []string{
		`{"set":{"BOT_TOKEN":"other-value-123"}}`, // an existing secret
		`{"set":{"NEW_API_KEY":"value-123456"}}`,  // a new var whose name makes it secret
		`{"unset":["BOT_TOKEN"]}`,
		`{"secret":{"BOT_TOKEN":false}}`, // lowering the flag
	} {
		st, out, raw := e.do(t, "PATCH", "/admin/api/v1/apps/"+a+"/env", tok, body)
		if st != 403 || out["code"] != "approval_required" {
			t.Errorf("scoped PATCH %s: %d %s, want 403 approval_required", body, st, raw)
		}
	}
	if vars, _ := e.env.Get(a); len(vars) != 2 {
		t.Errorf("a refused change was applied: %v", vars)
	}
	// The session may change a secret directly.
	if st, _, raw := e.do(t, "PATCH", "/admin/api/v1/apps/"+a+"/env", "", `{"set":{"BOT_TOKEN":"session-new-value"}}`); st != 200 {
		t.Errorf("session PATCH of a secret: %d %s", st, raw)
	}
}

func TestEnv_PutResponseHasNoValuesForScoped(t *testing.T) {
	e, a, flags := newEnvScopedEnv(t)
	mutevMust(t, flags.Set(a, "PORT", true)) // PORT is secret now; the scoped PUT keeps its value
	mutevMust(t, flags.Set(a, "BOT_TOKEN", true))
	mutevMust(t, e.env.Set(a, []store.EnvVar{{Name: "PORT", Value: "port-secret-value"}}))
	tok := e.token(t, []string{auth.ScopeConfigWrite}, []string{a})
	st, _, raw := e.do(t, "PUT", "/admin/api/v1/apps/"+a+"/env", tok, `{"envVars":[{"name":"PORT","value":"port-secret-value"},{"name":"LOG_LEVEL","value":"info"}]}`)
	if st != 200 || strings.Contains(raw, "port-secret-value") {
		t.Errorf("scoped PUT response: %d %s, want 200 without secret values", st, raw)
	}
}

func TestEnv_RevealSessionOnlyAudited(t *testing.T) {
	e, a, _ := newEnvScopedEnv(t)
	path := "/admin/api/v1/apps/" + a + "/env/BOT_TOKEN/reveal"
	for who, bearer := range map[string]string{"scoped": e.token(t, auth.AllScopes(), []string{"*"}), "legacy_full": legacyTokenFor(t, e)} {
		if st, _, raw := e.do(t, "POST", path, bearer, "{}"); st != 403 || strings.Contains(raw, envSecretValue) {
			t.Errorf("%s token reveal: %d %s, want 403", who, st, raw)
		}
	}
	logs := captureAudit(t)
	st, body, raw := e.do(t, "POST", path, "", "{}")
	if st != 200 || body["value"] != envSecretValue || body["name"] != "BOT_TOKEN" {
		t.Fatalf("session reveal: %d %s", st, raw)
	}
	if out := logs.text(); !strings.Contains(out, "app.secret_revealed") || strings.Contains(out, envSecretValue) {
		t.Errorf("reveal audit line = %q, want app.secret_revealed without the value", out)
	}
	if st, _, _ := e.do(t, "POST", "/admin/api/v1/apps/"+a+"/env/PORT/reveal", "", "{}"); st != 404 {
		t.Errorf("reveal of a non-secret var: %d, want 404", st)
	}
}
