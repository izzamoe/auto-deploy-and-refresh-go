package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// ConfigApplyPlan is one atomic apply of an app's config (003 K, FR-049): Target carries the
// env and arguments to put on the host, Previous the ones that are live now and come back if
// the apply fails. Both are the same app; only EnvVars and Args differ.
type ConfigApplyPlan struct {
	Previous store.App
	Target   store.App
	// Restart restarts the service and gates on its health; without it only the files are
	// written and systemd reloaded (the running process keeps its old environment).
	Restart bool
	JobID   string
	Tag     string
}

// ConfigApplyResult describes what a successful apply wrote.
type ConfigApplyResult struct {
	// UnitSHA256 is the digest of the unit and env file as written (data-model 1.7).
	UnitSHA256 string
}

// ApplyConfigContext writes the env file and the unit of plan.Target, reloads systemd,
// restarts the service and waits for it to prove itself (the health gate of a deploy). If any
// step fails the previous config is written back and the service restarted again (NFR-008):
//
//   - the unit or env file could not be written: unit_write_failed (a unit auto-deploy did not
//     generate is left untouched);
//   - the restart failed: restart_failed; the service was not healthy: the health code;
//   - the previous config is back and runs: the error wraps store.ErrRolledBack;
//   - the previous config could not be restored or restarted: rollback_failed; it runs but is
//     dead: rollback_unhealthy.
func ApplyConfigContext(ctx context.Context, plan ConfigApplyPlan, tracker *progress.ProgressTracker) (ConfigApplyResult, error) {
	app := plan.Target
	if err := ctx.Err(); err != nil {
		return ConfigApplyResult{}, err
	}
	tracker.Start(app.ID, plan.JobID, plan.Tag)
	defer tracker.FailIfActive(app.ID, plan.JobID)
	tracker.SetPhase(app.ID, progress.ProgressStageConfigApply)

	// Read before the restart: the health gate compares against it (NC-26).
	baseline, haveBaseline := readNRestarts(app.ServiceName)

	if err := ApplyServiceUnit(app); err != nil {
		cause := WithFailureCode(FailUnitWriteFailed, err)
		if IsRefuseOverwriteError(err) {
			tracker.Fail(app.ID) // nothing was written: there is nothing to put back
			return ConfigApplyResult{}, cause
		}
		return ConfigApplyResult{}, revertConfig(plan, tracker, cause, false)
	}

	if plan.Restart {
		tracker.SetPhase(app.ID, progress.ProgressStageRestarting)
		if out, err := systemctlUnit("restart", app.ServiceName); err != nil {
			cause := WithFailureCode(FailRestartFailed, fmt.Errorf("restart service: %w: %s", err, strings.TrimSpace(string(out))))
			return ConfigApplyResult{}, revertConfig(plan, tracker, cause, true)
		}
		tracker.SetPhase(app.ID, progress.ProgressStageHealthcheck)
		unhealthy, abort := runHealthCheck(app.ServiceName, app.HealthURL, baseline, haveBaseline, func() error { return nil })
		if abort != nil {
			tracker.Fail(app.ID)
			return ConfigApplyResult{}, abort
		}
		if unhealthy != nil {
			return ConfigApplyResult{}, revertConfig(plan, tracker, fmt.Errorf("service failed the health check after the config apply: %w", unhealthy), true)
		}
	}

	sha, err := configDigest(app)
	if err != nil {
		tracker.Fail(app.ID)
		return ConfigApplyResult{}, WithFailureCode(FailInternalError, err)
	}
	tracker.Finish(app.ID)
	return ConfigApplyResult{UnitSHA256: sha}, nil
}

// revertConfig puts plan.Previous back: unit and env file, daemon-reload and, when the new
// config reached the running service (restarted), a restart of the old one, watched like the
// restored binary of a rollback (FR-046). It finishes the tracker as failed and returns cause
// with the outcome of the revert appended.
func revertConfig(plan ConfigApplyPlan, tracker *progress.ProgressTracker, cause error, restarted bool) error {
	app := plan.Previous
	tracker.SetPhase(app.ID, progress.ProgressStageRollback)
	defer tracker.Fail(app.ID)
	if err := ApplyServiceUnit(app); err != nil {
		if FailureCodeOf(cause) == FailUnitWriteFailed {
			// The write itself failed and so did the restore: the host is as the failure left
			// it; the cause stays the code, the outcome is told.
			return fmt.Errorf("%w; restoring the previous config failed too: %v", cause, err)
		}
		return WithFailureCode(FailRollbackFailed, fmt.Errorf("%w; restoring the previous config failed: %v", cause, err))
	}
	if restarted {
		if out, err := systemctlUnit("restart", app.ServiceName); err != nil {
			return WithFailureCode(FailRollbackFailed, fmt.Errorf("%w; restarting with the previous config failed: %v: %s", cause, err, strings.TrimSpace(string(out))))
		}
		if dead := rollbackBinaryDead(app.ServiceName); dead != nil {
			return WithFailureCode(FailRollbackUnhealthy, fmt.Errorf("%w; the service is also unhealthy with the previous config: %v; %w", cause, dead, store.ErrRolledBack))
		}
	}
	return fmt.Errorf("%w; rolled back to the previous config: %w", cause, store.ErrRolledBack)
}

// configDigest is the sha256 of the unit and the env file that Target produces.
func configDigest(app store.App) (string, error) {
	envFile, err := RenderEnvFile(app.EnvVars)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(RenderServiceUnit(app) + "\n--env--\n" + envFile))
	return hex.EncodeToString(sum[:]), nil
}
