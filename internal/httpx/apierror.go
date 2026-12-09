package httpx

import (
	"github.com/cloudwego/hertz/pkg/app"
)

// Error codes (admin-api.v1 ErrorCode enum).
const (
	CodeSessionExpired         = "session_expired"
	CodeSessionRevoked         = "session_revoked"
	CodeUnauthorized           = "unauthorized"
	CodePasswordChangeNeeded   = "password_change_required"
	CodeCSRFRejected           = "csrf_rejected"
	CodeRateLimited            = "rate_limited"
	CodeValidationFailed       = "validation_failed"
	CodeInvalidTag             = "invalid_tag"
	CodeInvalidJSON            = "invalid_json"
	CodeNotFound               = "not_found"
	CodeDuplicate              = "duplicate"
	CodeQueueFull              = "queue_full"
	CodeUpstreamError          = "upstream_error"
	CodeArtifactDigestMismatch = "artifact_digest_mismatch"
	CodeArtifactArchMismatch   = "artifact_arch_mismatch"
	CodeInternalError          = "internal_error"
	CodeForbidden              = "forbidden"
	CodeUnsupportedMediaType   = "unsupported_media_type"
	CodePayloadTooLarge        = "payload_too_large"
	CodeMethodNotAllowed       = "method_not_allowed"
)

// Request error codes added by 003 (contracts/failure-codes.md §2). Each one is also
// in the OpenAPI ErrorCode enum and in the FE dictionaries (id/en).
const (
	CodeApprovalRequired        = "approval_required"
	CodeInsufficientScope       = "insufficient_scope"
	CodeTokenExpired            = "token_expired"
	CodeIdempotencyConflict     = "idempotency_conflict"
	CodeProposalNotOwner        = "proposal_not_owner"
	CodeProposalNotApproved     = "proposal_not_approved"
	CodeProposalStale           = "proposal_stale"
	CodeProposalAlreadyExecuted = "proposal_already_executed"
	CodeProposalExpired         = "proposal_expired"
	CodeReauthRequired          = "reauth_required"
	CodeRollbackTargetInvalid   = "rollback_target_invalid"
	CodeStagingNotPassed        = "staging_not_passed"
	CodeManifestInvalid         = "manifest_invalid"
	CodeSecretInManifest        = "secret_in_manifest"
	CodeUnitMissing             = "unit_missing"
	CodeUnitUnmanaged           = "unit_unmanaged"
)

// AllErrorCodes lists every ErrorCode value, in enum order (tests compare it with the
// OpenAPI enum).
func AllErrorCodes() []string {
	return []string{
		CodeSessionExpired, CodeSessionRevoked, CodeUnauthorized, CodePasswordChangeNeeded,
		CodeCSRFRejected, CodeRateLimited, CodeValidationFailed, CodeInvalidTag, CodeInvalidJSON,
		CodeNotFound, CodeDuplicate, CodeQueueFull, CodeUpstreamError, CodeArtifactDigestMismatch,
		CodeArtifactArchMismatch, CodeInternalError, CodeForbidden, CodeUnsupportedMediaType,
		CodePayloadTooLarge, CodeMethodNotAllowed,
		CodeApprovalRequired, CodeInsufficientScope, CodeTokenExpired, CodeIdempotencyConflict,
		CodeProposalNotOwner, CodeProposalNotApproved, CodeProposalStale, CodeProposalAlreadyExecuted,
		CodeProposalExpired, CodeReauthRequired, CodeRollbackTargetInvalid, CodeStagingNotPassed,
		CodeManifestInvalid, CodeSecretInManifest, CodeUnitMissing, CodeUnitUnmanaged,
	}
}

// FieldError describes one invalid field in a validation_failed response.
type FieldError struct {
	Field   string `json:"field,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// APIError is the error envelope of the admin API (contract schema "Error").
// Error is a safe, human readable English message; never put err.Error() of an
// internal failure in it. The fields after RequestID are the optional 003 additions;
// they are omitted when unset, so every v1 error body keeps its exact shape.
type APIError struct {
	Status         string       `json:"status"`
	Code           string       `json:"code"`
	Error          string       `json:"error"`
	Errors         []FieldError `json:"errors"`
	RequestID      string       `json:"requestId,omitempty"`
	Retryable      *bool        `json:"retryable,omitempty"`
	Hint           string       `json:"hint,omitempty"`
	ActiveJobID    string       `json:"activeJobId,omitempty"`
	ProposeWith    any          `json:"proposeWith,omitempty"`
	RequiredScopes []string     `json:"requiredScopes,omitempty"`
}

// ErrorExtras are the optional 003 fields of the error envelope.
type ErrorExtras struct {
	Retryable      *bool
	Hint           string   // static text, never an internal error
	ActiveJobID    string   // 409 duplicate: the job already queued/running for the tag
	ProposeWith    any      // 403 approval_required: the proposal request to make instead
	RequiredScopes []string // 403 insufficient_scope
}

// WriteError writes the error envelope with the given HTTP status. `errors` is
// always a JSON array (empty when there are no field errors).
func WriteError(c *app.RequestContext, httpStatus int, code, msg string, fields ...FieldError) {
	WriteErrorWith(c, httpStatus, code, msg, ErrorExtras{}, fields...)
}

// WriteErrorWith is WriteError plus the optional 003 fields.
func WriteErrorWith(c *app.RequestContext, httpStatus int, code, msg string, x ErrorExtras, fields ...FieldError) {
	if fields == nil {
		fields = []FieldError{}
	}
	c.JSON(httpStatus, APIError{
		Status:         "error",
		Code:           code,
		Error:          msg,
		Errors:         fields,
		RequestID:      FromContext(c),
		Retryable:      x.Retryable,
		Hint:           x.Hint,
		ActiveJobID:    x.ActiveJobID,
		ProposeWith:    x.ProposeWith,
		RequiredScopes: x.RequiredScopes,
	})
}
