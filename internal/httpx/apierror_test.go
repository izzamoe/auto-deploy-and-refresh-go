package httpx

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/getkin/kin-openapi/openapi3"
)

func TestWriteError_ContractShape(t *testing.T) {
	h := server.New()
	h.Use(RequestID())
	h.GET("/plain", func(ctx context.Context, c *app.RequestContext) {
		WriteError(c, 404, CodeNotFound, "app not found")
	})
	h.GET("/fields", func(ctx context.Context, c *app.RequestContext) {
		WriteError(c, 400, CodeValidationFailed, "validation failed",
			FieldError{Field: "binaryPath", Code: "invalid", Message: "must be absolute"})
	})

	r := ut.PerformRequest(h.Engine, "GET", "/plain", nil).Result()
	if r.StatusCode() != 404 {
		t.Fatalf("status = %d, want 404", r.StatusCode())
	}
	if ct := string(r.Header.Peek("Content-Type")); ct != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type = %q", ct)
	}
	var m map[string]any
	if err := json.Unmarshal(r.Body(), &m); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, r.Body())
	}
	if m["status"] != "error" || m["code"] != "not_found" || m["error"] != "app not found" {
		t.Fatalf("unexpected body: %s", r.Body())
	}
	errs, ok := m["errors"].([]any)
	if !ok || len(errs) != 0 {
		t.Fatalf("errors must be an empty array, got %#v", m["errors"])
	}
	if rid, _ := m["requestId"].(string); rid == "" || rid != string(r.Header.Peek(HeaderRequestID)) {
		t.Fatalf("requestId %q does not match header %q", m["requestId"], r.Header.Peek(HeaderRequestID))
	}

	r = ut.PerformRequest(h.Engine, "GET", "/fields", nil).Result()
	var e APIError
	if err := json.Unmarshal(r.Body(), &e); err != nil {
		t.Fatal(err)
	}
	if r.StatusCode() != 400 || e.Code != CodeValidationFailed || len(e.Errors) != 1 ||
		e.Errors[0].Field != "binaryPath" || e.Errors[0].Code != "invalid" || e.Errors[0].Message != "must be absolute" {
		t.Fatalf("unexpected body (status %d): %s", r.StatusCode(), r.Body())
	}
}

func TestWriteError_WithoutRequestIDMiddleware(t *testing.T) {
	h := server.New()
	h.GET("/x", func(ctx context.Context, c *app.RequestContext) {
		WriteError(c, 500, CodeInternalError, "internal error")
	})
	r := ut.PerformRequest(h.Engine, "GET", "/x", nil).Result()
	var m map[string]any
	if err := json.Unmarshal(r.Body(), &m); err != nil {
		t.Fatal(err)
	}
	if _, has := m["requestId"]; has {
		t.Fatalf("requestId must be omitted when no id is known: %s", r.Body())
	}
	if m["code"] != "internal_error" {
		t.Fatalf("unexpected body: %s", r.Body())
	}
}

// TestErrorCodes_003Additions: the request error codes of 003 (contracts/failure-codes.md
// §2) exist with their wire values; the OpenAPI enum and the FE dictionaries are
// checked by internal/admin and i18n.test.ts.
func TestErrorCodes_003Additions(t *testing.T) {
	want := map[string]string{
		CodeApprovalRequired:        "approval_required",
		CodeInsufficientScope:       "insufficient_scope",
		CodeTokenExpired:            "token_expired",
		CodeIdempotencyConflict:     "idempotency_conflict",
		CodeProposalNotOwner:        "proposal_not_owner",
		CodeProposalNotApproved:     "proposal_not_approved",
		CodeProposalStale:           "proposal_stale",
		CodeProposalAlreadyExecuted: "proposal_already_executed",
		CodeProposalExpired:         "proposal_expired",
		CodeReauthRequired:          "reauth_required",
		CodeRollbackTargetInvalid:   "rollback_target_invalid",
		CodeStagingNotPassed:        "staging_not_passed",
		CodeManifestInvalid:         "manifest_invalid",
		CodeSecretInManifest:        "secret_in_manifest",
		CodeUnitMissing:             "unit_missing",
		CodeUnitUnmanaged:           "unit_unmanaged",
	}
	if len(want) != 16 {
		t.Fatalf("expected 16 distinct codes, got %d", len(want))
	}
	for got, w := range want {
		if got != w {
			t.Errorf("code %q != %q", got, w)
		}
	}
	if len(AllErrorCodes()) != 36 {
		t.Errorf("AllErrorCodes() has %d codes, want 20 + 16", len(AllErrorCodes()))
	}
}

// TestErrorCodes_MatchOpenAPIEnum: the Go codes and the OpenAPI ErrorCode enum are the
// same set (a new code must be added in both; HANDOFF §7).
func TestErrorCodes_MatchOpenAPIEnum(t *testing.T) {
	doc, err := openapi3.NewLoader().LoadFromFile("../../api/admin-api.v1.openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	ref := doc.Components.Schemas["ErrorCode"]
	if ref == nil || ref.Value == nil {
		t.Fatal("ErrorCode schema missing")
	}
	inSpec := map[string]bool{}
	for _, v := range ref.Value.Enum {
		inSpec[v.(string)] = true
	}
	inGo := map[string]bool{}
	for _, c := range AllErrorCodes() {
		inGo[c] = true
		if !inSpec[c] {
			t.Errorf("code %q is not in the OpenAPI ErrorCode enum", c)
		}
	}
	for c := range inSpec {
		if !inGo[c] {
			t.Errorf("OpenAPI ErrorCode %q has no Go constant in AllErrorCodes", c)
		}
	}
}

// TestWriteErrorWith_OptionalFields: the 003 fields are additive — absent unless set,
// so every v1 error body is byte-identical.
func TestWriteErrorWith_OptionalFields(t *testing.T) {
	h := server.New()
	h.GET("/plain", func(ctx context.Context, c *app.RequestContext) {
		WriteErrorWith(c, 409, CodeDuplicate, "duplicate", ErrorExtras{})
	})
	h.GET("/full", func(ctx context.Context, c *app.RequestContext) {
		retry := true
		WriteErrorWith(c, 403, CodeInsufficientScope, "insufficient scope", ErrorExtras{
			Retryable: &retry, Hint: "ask for deploy", ActiveJobID: "j1", RequiredScopes: []string{"deploy"},
			ProposeWith: map[string]any{"method": "POST", "path": "/admin/api/v1/proposals", "body": map[string]any{"action": "x"}},
		})
	})
	var m map[string]any
	r := ut.PerformRequest(h.Engine, "GET", "/plain", nil).Result()
	if err := json.Unmarshal(r.Body(), &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"retryable", "hint", "activeJobId", "proposeWith", "requiredScopes"} {
		if _, has := m[k]; has {
			t.Errorf("%s must be omitted when unset: %s", k, r.Body())
		}
	}
	m = nil
	r = ut.PerformRequest(h.Engine, "GET", "/full", nil).Result()
	if err := json.Unmarshal(r.Body(), &m); err != nil {
		t.Fatal(err)
	}
	if r.StatusCode() != 403 || m["retryable"] != true || m["hint"] != "ask for deploy" || m["activeJobId"] != "j1" || m["proposeWith"] == nil {
		t.Fatalf("unexpected body: %s", r.Body())
	}
	if rs, _ := m["requiredScopes"].([]any); len(rs) != 1 || rs[0] != "deploy" {
		t.Fatalf("requiredScopes = %#v", m["requiredScopes"])
	}
}
