package deploy

// FailureInfo is the static guidance of a failure code (contracts/failure-codes.md §1):
// Retryable says whether retrying without any change may succeed (nil = unknown); Hint
// is plain English, never raw command output.
type FailureInfo struct {
	Retryable *bool
	Hint      string
}

var (
	yes = func() *bool { b := true; return &b }()
	no  = func() *bool { b := false; return &b }()
)

// failureTable is the closed FailureCode enum (OpenAPI) with its hint and retryable flag.
var failureTable = map[string]FailureInfo{
	FailArtifactNotFound:       {yes, "The release has no asset named exactly like the app's artifact name. Check the asset name or wait until the release finishes publishing, then retry."},
	FailGitHubAuth:             {no, "GitHub refused access (401/403). Check the server GitHub token and that it can read this repository."},
	FailDownloadFailed:         {yes, "The download failed or was incomplete after retries. Retry; if it repeats, check host network/DNS."},
	FailArtifactTooLarge:       {no, "The artifact is larger than 100 MiB. Publish a smaller binary."},
	FailArtifactEmpty:          {no, "The artifact is empty or too small to be a binary. Publish the raw ELF binary."},
	CodeArtifactInvalidELF:     {no, "The asset is not a Linux ELF executable (zip/tar/script?). Publish the raw binary as the asset."},
	CodeArtifactArchMismatch:   {no, "The binary targets a different CPU architecture than this host. Rebuild for the host architecture (see /llms.txt)."},
	CodeArtifactDigestMismatch: {no, "The downloaded file does not match the digest published by the release. Re-publish the asset."},
	CodeArtifactDigestMissing:  {no, "This app requires a verified digest but the release publishes none (or it could not be looked up)."},
	FailAppInvalid:             {no, "The stored app configuration is invalid. Fix the app settings before deploying."},
	FailInstallFailed:          {no, "Writing the binary on the host failed (permissions, read-only FS or disk full). The owner must check the host."},
	FailUnitMissing:            {no, "The systemd unit does not exist. Apply the service unit (approval required) before deploying."},
	FailUnitWriteFailed:        {no, "Writing the unit or env file failed. The owner must check the host."},
	FailRestartFailed:          {no, "systemd could not restart the service. Read the job log (untrusted) and fix the app."},
	FailHealthTimeout:          {no, "The service did not stay active within the startup window. Increase startupTimeoutSec or fix startup."},
	FailHealthCrashloop:        {no, "The service restarted during the health window (crash loop). Read the app log and fix."},
	FailHealthURLFailed:        {no, "The health URL did not return 2xx in time. Check healthUrl and the app."},
	FailRollbackFailed:         {no, "Rollback could not restore the previous binary. Owner attention required."},
	FailRollbackUnavail:        {no, "No previous binary to roll back to (first deploy?). Fix forward with a new tag."},
	FailRollbackUnhealthy:      {no, "The rolled-back binary is also unhealthy. Owner attention required."},
	FailCanceled:               {yes, "The job was canceled."},
	FailInterrupted:            {yes, "The server stopped while the job was running. Retry."},
	FailProcessCrashed:         {yes, "The server crashed during the job; it was recovered at startup. Retry."},
	FailSuperseded:             {no, "A duplicate job was removed during migration."},
	FailAppDisabled:            {no, "The app is disabled. Enable it before deploying."},
	FailInternalError:          {yes, "Internal error. Retry once; if it repeats, report the requestId to the owner."},
	FailUnknownLegacy:          {nil, "Job finished before failure codes existed; read the error message."},
}

// FailureCodeInfo returns the hint and retryable flag of a failure code.
func FailureCodeInfo(code string) (FailureInfo, bool) {
	info, ok := failureTable[code]
	return info, ok
}

// AllFailureCodes lists every failure code (the OpenAPI enum FailureCode).
func AllFailureCodes() []string {
	out := make([]string, 0, len(failureTable))
	for code := range failureTable {
		out = append(out, code)
	}
	return out
}
