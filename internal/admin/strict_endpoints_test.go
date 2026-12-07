package admin

import (
	"net/http"
	"testing"

	"github.com/izzamoe/auto-deploy/internal/httpx"
)

// 003 R-B4, NC-12, FR-029c (Q6): the endpoints new in 003 that take a JSON body refuse a
// field they do not know (a typo must not be silently ignored by an agent): 400
// validation_failed naming the field; a field differing only in case is unknown too. The
// v1 endpoints stay tolerant (old clients send extra fields), one assertion each.
func TestStrictEndpoints_NewRejectUnknownFieldsOldTolerate(t *testing.T) {
	e, a, _ := newEnvScopedEnv(t)
	RegisterTokenRoutesHertz(e.h, NewTokensHandler(e.tokens), e.mw)

	strict := []struct{ name, method, path, body string }{
		{"PATCH env, unknown field", "PATCH", "/admin/api/v1/apps/" + a + "/env", `{"set":{"PORT":"9090"},"dryrun":true}`},
		{"PATCH env, case-folded field", "PATCH", "/admin/api/v1/apps/" + a + "/env", `{"Set":{"PORT":"9090"}}`},
		{"POST tokens v2, unknown field", "POST", "/admin/api/v1/tokens", `{"name":"ci","scopes":["deploy"],"appIds":["*"],"expiresInDayz":7}`},
		{"POST tokens v2, case-folded field", "POST", "/admin/api/v1/tokens", `{"name":"ci","Scopes":["deploy"],"appIds":["*"]}`},
	}
	for _, tc := range strict {
		st, body, raw := e.do(t, tc.method, tc.path, "", tc.body)
		if st != http.StatusBadRequest || body["code"] != httpx.CodeValidationFailed {
			t.Errorf("%s: %d %s, want 400 validation_failed", tc.name, st, raw)
		}
	}

	tolerant := []struct{ name, method, path, body string }{
		{"PUT env (v1)", "PUT", "/admin/api/v1/apps/" + a + "/env", `{"envVars":[{"name":"PORT","value":"8081"},{"name":"BOT_TOKEN","value":"` + envSecretValue + `"}],"legacyExtra":1}`},
		{"POST toggle (v1)", "POST", "/admin/api/v1/apps/" + a + "/toggle", `{"enabled":true,"legacyExtra":1}`},
		{"POST deploy (v1)", "POST", "/admin/api/v1/apps/" + a + "/deploy", `{"tag":"v1.0.0","legacyExtra":1}`},
		{"POST tokens without scopes (v1 shape)", "POST", "/admin/api/v1/tokens", `{"name":"old-client"}`},
	}
	for _, tc := range tolerant {
		st, _, raw := e.do(t, tc.method, tc.path, "", tc.body)
		if st >= 400 {
			t.Errorf("%s: %d %s, want the v1 endpoint to ignore the extra field", tc.name, st, raw)
		}
	}
}
