package ops

import (
	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// knownPhases is the contract enum Phase; a stored phase outside it is not reported.
var knownPhases = map[string]bool{
	"queued": true, "downloading": true, "validating": true, "backing_up": true, "installing": true,
	"restarting": true, "healthcheck": true, "soak": true, "rollback": true, "config_apply": true,
	"succeeded": true, "failed": true,
}

// JobPhase is the phase a job view reports: the phase the job ended in, when it is one of
// the contract's phases, else "" (omitted).
func JobPhase(d *store.JobDetail) string {
	if knownPhases[d.PhaseAtEnd] {
		return d.PhaseAtEnd
	}
	return ""
}

// JobFailureCode is the failure code a job view reports: the stored code; a failed or
// canceled job without one ended before codes were recorded (unknown_legacy); "" = null.
func JobFailureCode(d *store.JobDetail) string {
	if d.FailureCode == "" && (d.Status == "failed" || d.Status == "canceled") {
		return "unknown_legacy"
	}
	return d.FailureCode
}

// JobGuidance is the static hint and retryable flag of a failure code (T063 table); nil
// for no code or an unknown one.
func JobGuidance(code string) (hint *string, retryable *bool) {
	if code == "" {
		return nil, nil
	}
	info, ok := deploy.FailureCodeInfo(code)
	if !ok {
		return nil, nil
	}
	h := info.Hint
	return &h, info.Retryable
}
