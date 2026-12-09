package deploy

import "strings"

// ClassifyLegacyErrorMsg maps the stored error message of a job that ended before failure
// codes existed to its failure code (003 SC-008, contracts/failure-codes.md §4). It is for
// reports and fixtures only and never writes the database: new jobs are classified by
// error type (rule 4). "" for an empty message; unknown_legacy when nothing matches.
//
// The order matters: a missing unit wins over the rollback that followed it, a rollback
// outcome over the failure that caused it, a credential or 404 status over the generic
// download failure, and a network error that surfaced as "write tmp file" (LV-15) over
// the disk reading of that text.
func ClassifyLegacyErrorMsg(msg string) string {
	m := strings.ToLower(strings.TrimSpace(msg))
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(m, s) {
				return true
			}
		}
		return false
	}
	if m == "" {
		return ""
	}
	for _, code := range []string{CodeArtifactArchMismatch, CodeArtifactInvalidELF, CodeArtifactDigestMismatch, CodeArtifactDigestMissing} {
		if strings.HasPrefix(m, code+":") {
			return code
		}
	}
	switch {
	case has("superseded:"):
		return FailSuperseded
	case has("recovered: process crashed"):
		return FailProcessCrashed
	case has("unit ") && has(" not found", "not-found", "could not be found"):
		return FailUnitMissing
	case has("rollback unavailable"):
		return FailRollbackUnavail
	case has("rollback rename failed", "rollback restart failed", "rollback failed", "restoring the previous binary failed"):
		return FailRollbackFailed
	case has("service failed to restart", "restart service:"):
		return FailRestartFailed
	case has("restart loop", "restarted itself"):
		return FailHealthCrashloop
	case has("health url did not return"):
		return FailHealthURLFailed
	case has("not stably active", "health check"):
		return FailHealthTimeout
	case has("status 401", "status 403", "http 401", "http 403"):
		return FailGitHubAuth
	case has("status 404", "http 404", "not found in release"):
		return FailArtifactNotFound
	case has("download too large"):
		return FailArtifactTooLarge
	case has("empty artifact", "artifact validation: too small"):
		return FailArtifactEmpty
	case has("not an elf"):
		return CodeArtifactInvalidELF
	case has("edit app:"):
		return FailAppInvalid
	case has("write tmp file") && has("connection reset", "deadline exceeded", "timeout", "eof", "broken pipe", "tls:"):
		return FailDownloadFailed
	case has("create tmp file", "write tmp file", "create binary directory", "chmod:", "write deploy marker", "backup:", "replace binary", "hash artifact", "artifact validation:"):
		return FailInstallFailed
	case has("download failed", "download incomplete", "resolve artifact download", "dial tcp", "server misbehaving"):
		return FailDownloadFailed
	case has("job canceled", "canceled before dequeue", "deploy canceled"):
		return FailCanceled
	case has("cleanup failed during cancel"):
		return FailInstallFailed
	case has("internal error"):
		return FailInternalError
	}
	return FailUnknownLegacy
}
