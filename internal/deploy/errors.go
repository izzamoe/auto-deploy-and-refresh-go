package deploy

import (
	"errors"
	"net/http"
)

// Failure codes of a failed or canceled job (003 FR-029, contracts/failure-codes.md §1,
// OpenAPI enum FailureCode). The artifact_* codes are the existing ArtifactError codes.
const (
	FailArtifactNotFound   = "artifact_not_found"
	FailGitHubAuth         = "github_auth"
	FailDownloadFailed     = "download_failed"
	FailArtifactTooLarge   = "artifact_too_large"
	FailArtifactEmpty      = "artifact_empty"
	FailAppInvalid         = "app_invalid"
	FailInstallFailed      = "install_failed"
	FailUnitMissing        = "unit_missing"
	FailUnitWriteFailed    = "unit_write_failed"
	FailRestartFailed      = "restart_failed"
	FailHealthTimeout      = "health_timeout"
	FailHealthCrashloop    = "health_crashloop"
	FailHealthURLFailed    = "health_url_failed"
	FailRollbackFailed     = "rollback_failed"
	FailRollbackUnavail    = "rollback_unavailable"
	FailRollbackUnhealthy  = "rollback_unhealthy"
	FailCanceled           = "canceled"
	FailInterrupted        = "interrupted"
	FailProcessCrashed     = "process_crashed"
	FailSuperseded         = "superseded"
	FailAppDisabled        = "app_disabled"
	FailInternalError      = "internal_error"
	FailUnknownLegacy      = "unknown_legacy"
	FailArtifactInvalidELF = CodeArtifactInvalidELF
)

// FailureError gives an error its failure code without changing its text (the errorMsg
// a v1 reader sees stays the same, contracts/failure-codes.md rule 6).
type FailureError struct {
	Code string
	Err  error
}

func (e *FailureError) Error() string { return e.Err.Error() }
func (e *FailureError) Unwrap() error { return e.Err }

// WithFailureCode attaches code to err (nil stays nil).
func WithFailureCode(code string, err error) error {
	if err == nil {
		return nil
	}
	return &FailureError{Code: code, Err: err}
}

// FailureCodeOf classifies a deploy error by type, never by its text (rule 4): the
// outermost FailureError wins (a rollback failure wraps the failure that caused the
// rollback), then an ArtifactError's code, then a cancel; anything else is
// internal_error. nil (success) has no code.
func FailureCodeOf(err error) string {
	if err == nil {
		return ""
	}
	var fe *FailureError
	if errors.As(err, &fe) {
		return fe.Code
	}
	var ae *ArtifactError
	if errors.As(err, &ae) {
		return ae.Code
	}
	if errors.Is(err, errDeployCanceled) {
		return FailCanceled
	}
	return FailInternalError
}

// IsCanceled reports whether err is a deploy that stopped at a cancel checkpoint.
func IsCanceled(err error) bool { return errors.Is(err, errDeployCanceled) }

// httpStatusError is an error that carries the HTTP status of a GitHub or download
// answer (github.StatusError, download.StatusError).
type httpStatusError interface {
	HTTPStatus() int
}

// classifyFetch maps an error of resolving or downloading the release asset: 404 is a
// missing asset or release, 401/403 is GitHub refusing access, anything else (network,
// 5xx after retries) is a download failure.
func classifyFetch(err error) string {
	var se httpStatusError
	if errors.As(err, &se) {
		switch se.HTTPStatus() {
		case http.StatusNotFound:
			return FailArtifactNotFound
		case http.StatusUnauthorized, http.StatusForbidden:
			return FailGitHubAuth
		}
	}
	return FailDownloadFailed
}
