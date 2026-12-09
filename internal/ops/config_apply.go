package ops

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"

	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// Atomic apply of an app's env and arguments (003 K, FR-049, FR-050, NFR-008, R-K1).
//
// The request (Apply) records the PREVIOUS config as a version, changes the stored env and
// arguments and queues a job with trigger=config in the app's queue, so it never runs together
// with a deploy. The job (Run) writes the env file and the unit, reloads systemd, restarts the
// service and gates on its health (deploy.ApplyConfigContext); if that fails the host is put back
// and the stored config returns to the version, so the DB always says what the host runs.

// ConfigQueue is the part of the deploy queue the apply writes.
type ConfigQueue interface {
	EnqueueConfig(appID, tag string) (string, error)
}

// ConfigHost writes a plan to the host; production passes deploy.ApplyConfigContext.
type ConfigHost func(ctx context.Context, plan deploy.ConfigApplyPlan, tracker *progress.ProgressTracker) (deploy.ConfigApplyResult, error)

// ConfigApplyConfig wires a ConfigApply. Host may be nil (deploy.ApplyConfigContext).
type ConfigApplyConfig struct {
	Apps     AppSource
	Env      *Env
	EnvStore *store.AppEnvStore
	Flags    *store.EnvFlagsStore
	Args     *store.AppArgsStore
	Versions *store.ConfigVersionStore
	Queue    ConfigQueue
	Host     ConfigHost
	// Inspect reads what is on the host for the unit of an app; nil = deploy.InspectUnit.
	Inspect func(store.App) deploy.UnitInspection
}

// ConfigApplyRequest is the body of POST /apps/{id}/config/apply. Args nil = leave the
// arguments alone; Args pointing to an empty list clears them. Restart nil = restart.
type ConfigApplyRequest struct {
	EnvSet   map[string]string
	EnvUnset []string
	Args     *[]string
	Restart  *bool
}

// ConfigApplyResult is what Apply answers. JobID is empty for a dry run and for a request that
// changes nothing.
type ConfigApplyResult struct {
	Change    ConfigChange
	JobID     string
	Tag       string
	VersionID int64
}

// ConfigApply is the service.
type ConfigApply struct{ cfg ConfigApplyConfig }

// NewConfigApply builds the service.
func NewConfigApply(cfg ConfigApplyConfig) *ConfigApply {
	if cfg.Host == nil {
		cfg.Host = deploy.ApplyConfigContext
	}
	if cfg.Inspect == nil {
		cfg.Inspect = deploy.InspectUnit
	}
	return &ConfigApply{cfg: cfg}
}

var configTagPattern = regexp.MustCompile(`^config-([1-9][0-9]{0,15})(-norestart)?$`)

// ConfigTag is the tag of the job that applies version id.
func ConfigTag(id int64, restart bool) string {
	if restart {
		return "config-" + strconv.FormatInt(id, 10)
	}
	return "config-" + strconv.FormatInt(id, 10) + "-norestart"
}

// ParseConfigTag reads a tag made by ConfigTag; ok is false for any other tag.
func ParseConfigTag(tag string) (id int64, restart, ok bool) {
	m := configTagPattern.FindStringSubmatch(tag)
	if m == nil {
		return 0, false, false
	}
	id, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, false, false
	}
	return id, m[2] == "", true
}

// Apply validates the request and, unless dryRun, queues the apply. Errors: ErrNotFound,
// ErrAppDisabled, *ValidationError, an *ApprovalRequiredError for a scoped token that touches a
// secret (FR-013), and the queue's (ErrQueueFull, ErrDuplicate, ...).
func (c *ConfigApply) Apply(appID string, req ConfigApplyRequest, caller Caller, dryRun bool) (*ConfigApplyResult, error) {
	app, err := c.cfg.Apps.Get(appID)
	if err != nil || app == nil {
		return nil, ErrNotFound
	}
	if !app.Enabled {
		return nil, ErrAppDisabled
	}
	restart := req.Restart == nil || *req.Restart
	if err := validateConfigRequest(req); err != nil {
		return nil, err
	}
	if !dryRun {
		// A unit that auto-deploy did not write is never overwritten (409 unit_unmanaged).
		if insp := c.cfg.Inspect(*app); insp.Present && !insp.Managed {
			return nil, ErrUnitUnmanaged
		}
	}

	var change ConfigChange
	patch := EnvPatch{Set: req.EnvSet, Unset: req.EnvUnset}
	if len(req.EnvSet)+len(req.EnvUnset) > 0 {
		// The same rules as PATCH /env: validation, the secret rule for tokens, the diff.
		got, err := c.cfg.Env.Patch(appID, patch, caller, true)
		if err != nil {
			return nil, err
		}
		change = *got
	}
	if change.Diff == nil {
		change.Diff = []EnvDiffEntry{}
	}
	prevArgs, err := c.cfg.Args.Get(appID)
	if err != nil {
		return nil, fmt.Errorf("%w: load args: %w", ErrRuntimeLoad, err)
	}
	if req.Args != nil && !slices.Equal(nonNil(prevArgs), nonNil(*req.Args)) {
		change.ArgsChanged = true
	}
	changed := len(change.Diff) > 0 || change.ArgsChanged
	change.RequiresUnitApply = changed
	change.RequiresRestart = changed && restart
	if dryRun || !changed {
		return &ConfigApplyResult{Change: change}, nil
	}

	snap, err := c.snapshot(appID, "apply_config", "")
	if err != nil {
		return nil, err
	}
	versionID, err := c.cfg.Versions.Add(*snap)
	if err != nil {
		return nil, err
	}
	if len(req.EnvSet)+len(req.EnvUnset) > 0 {
		if _, err := c.cfg.Env.Patch(appID, patch, caller, false); err != nil {
			c.discard(appID, versionID, snap)
			return nil, err
		}
	}
	if req.Args != nil {
		if err := c.cfg.Args.Set(appID, *req.Args); err != nil {
			c.discard(appID, versionID, snap)
			return nil, err
		}
	}
	tag := ConfigTag(versionID, restart)
	jobID, err := c.cfg.Queue.EnqueueConfig(appID, tag)
	if err != nil {
		c.discard(appID, versionID, snap)
		return nil, err
	}
	if err := c.cfg.Versions.SetJob(appID, versionID, jobID); err != nil {
		slog.Warn("config apply: could not record the job on the version", "app", appID, "version", versionID, "err", err)
	}
	return &ConfigApplyResult{Change: change, JobID: jobID, Tag: tag, VersionID: versionID}, nil
}

// validateConfigRequest checks the shape of the request: the names, the arguments, something to do.
func validateConfigRequest(req ConfigApplyRequest) error {
	var fields []FieldError
	if len(req.EnvSet)+len(req.EnvUnset) > 0 {
		if _, err := ValidatePatch(EnvPatch{Set: req.EnvSet, Unset: req.EnvUnset}); err != nil {
			var ve *ValidationError
			if errors.As(err, &ve) {
				for _, f := range ve.Fields {
					switch f.Field {
					case "set":
						f.Field = "envSet"
					case "unset":
						f.Field = "envUnset"
					}
					fields = append(fields, f)
				}
			}
		}
	}
	if req.Args != nil {
		if len(*req.Args) > store.MaxServiceArgs {
			fields = append(fields, FieldError{Field: "args", Message: fmt.Sprintf("too many arguments: %d, max %d", len(*req.Args), store.MaxServiceArgs)})
		}
		for i, a := range *req.Args {
			if err := store.ValidateServiceArg(a); err != nil {
				fields = append(fields, FieldError{Field: fmt.Sprintf("args[%d]", i), Message: err.Error()})
			}
		}
	}
	if len(fields) == 0 && len(req.EnvSet)+len(req.EnvUnset) == 0 && req.Args == nil {
		fields = append(fields, FieldError{Message: "Nothing to change: give envSet, envUnset or args"})
	}
	if len(fields) > 0 {
		return &ValidationError{Fields: fields}
	}
	return nil
}

// snapshot reads the stored config of the app as a version (env with values, the effective
// secret flag of every variable, arguments).
func (c *ConfigApply) snapshot(appID, source, jobID string) (*store.ConfigVersion, error) {
	vars, err := c.cfg.EnvStore.Get(appID)
	if err != nil {
		return nil, fmt.Errorf("%w: load env: %w", ErrRuntimeLoad, err)
	}
	flags, err := c.cfg.Flags.Resolve(appID, Names(vars))
	if err != nil {
		return nil, fmt.Errorf("%w: load env flags: %w", ErrRuntimeLoad, err)
	}
	args, err := c.cfg.Args.Get(appID)
	if err != nil {
		return nil, fmt.Errorf("%w: load args: %w", ErrRuntimeLoad, err)
	}
	return &store.ConfigVersion{AppID: appID, Env: vars, Flags: flags, Args: args, Source: source, JobID: jobID}, nil
}

// restore writes a snapshot back as the stored config of the app.
func (c *ConfigApply) restore(appID string, v *store.ConfigVersion) error {
	if err := c.cfg.EnvStore.Set(appID, v.Env); err != nil {
		return err
	}
	for name, secret := range v.Flags {
		if err := c.cfg.Flags.Set(appID, name, secret); err != nil {
			return err
		}
	}
	return c.cfg.Args.Set(appID, v.Args)
}

// discard undoes a request that did not get as far as a queued job.
func (c *ConfigApply) discard(appID string, versionID int64, prev *store.ConfigVersion) {
	if err := c.restore(appID, prev); err != nil {
		slog.Error("config apply: could not restore the config after a refused request", "app", appID, "err", err)
	}
	if err := c.cfg.Versions.Delete(appID, versionID); err != nil {
		slog.Warn("config apply: could not delete the version of a refused request", "app", appID, "err", err)
	}
}

// Run is the job: it writes the host with the stored config and, on failure, returns the stored
// config to the previous version. The returned error carries the failure code
// (deploy.FailureCodeOf) and wraps store.ErrRolledBack when the host runs the previous config again.
func (c *ConfigApply) Run(ctx context.Context, app *store.App, jobID, tag string, tracker *progress.ProgressTracker) (store.DownloadSummary, error) {
	id, restart, ok := ParseConfigTag(tag)
	if !ok {
		return store.DownloadSummary{}, deploy.WithFailureCode(deploy.FailInternalError, fmt.Errorf("config job %s: %q is not a config tag", jobID, tag))
	}
	prev, err := c.cfg.Versions.Get(app.ID, id)
	if err != nil || prev == nil {
		return store.DownloadSummary{}, deploy.WithFailureCode(deploy.FailInternalError, fmt.Errorf("config job %s: version %d of the app is gone", jobID, id))
	}
	target := *app
	if target.EnvVars, err = c.cfg.EnvStore.Get(app.ID); err != nil {
		return store.DownloadSummary{}, deploy.WithFailureCode(deploy.FailInternalError, fmt.Errorf("%w: load env: %w", ErrRuntimeLoad, err))
	}
	if target.Args, err = c.cfg.Args.Get(app.ID); err != nil {
		return store.DownloadSummary{}, deploy.WithFailureCode(deploy.FailInternalError, fmt.Errorf("%w: load args: %w", ErrRuntimeLoad, err))
	}
	previous := *app
	previous.EnvVars, previous.Args = prev.Env, prev.Args

	res, err := c.cfg.Host(ctx, deploy.ConfigApplyPlan{Previous: previous, Target: target, Restart: restart, JobID: jobID, Tag: tag}, tracker)
	if err == nil {
		if shaErr := c.cfg.Versions.SetUnitSHA256(app.ID, id, res.UnitSHA256); shaErr != nil {
			slog.Warn("config apply: could not record the digest", "app", app.ID, "version", id, "err", shaErr)
		}
		return store.DownloadSummary{}, nil
	}
	if ctx.Err() != nil {
		return store.DownloadSummary{}, err // shutdown: the next process settles the job
	}
	if restoreErr := c.restore(app.ID, prev); restoreErr != nil {
		slog.Error("config apply: could not return the stored config to the previous version", "app", app.ID, "version", id, "err", restoreErr)
	} else if _, addErr := c.cfg.Versions.Add(store.ConfigVersion{AppID: app.ID, Env: prev.Env, Flags: prev.Flags, Args: prev.Args, Source: "revert", JobID: jobID}); addErr != nil {
		slog.Warn("config apply: could not record the revert", "app", app.ID, "err", addErr)
	}
	return store.DownloadSummary{}, err
}

// ConfigVersionView is a stored version as a caller may see it: a scoped token never reads a
// secret value, only its fingerprint (FR-050, Q9).
type ConfigVersionView struct {
	ID         int64        `json:"id"`
	CreatedAt  string       `json:"createdAt"`
	Source     string       `json:"source"`
	JobID      string       `json:"jobId,omitempty"`
	UnitSHA256 string       `json:"unitSha256,omitempty"`
	Env        []EnvVarView `json:"env"`
	Args       []string     `json:"args"`
}

// Versions lists the kept versions of the app, newest first.
func (c *ConfigApply) Versions(appID string, caller Caller) ([]ConfigVersionView, error) {
	if app, err := c.cfg.Apps.Get(appID); err != nil || app == nil {
		return nil, ErrNotFound
	}
	list, err := c.cfg.Versions.List(appID, 0)
	if err != nil {
		return nil, err
	}
	out := make([]ConfigVersionView, 0, len(list))
	for _, v := range list {
		flags := make(map[string]bool, len(v.Env))
		for _, e := range v.Env {
			secret, known := v.Flags[e.Name]
			if !known {
				secret = store.DefaultEnvSecret(e.Name)
			}
			flags[e.Name] = secret
		}
		out = append(out, ConfigVersionView{
			ID: v.ID, CreatedAt: v.CreatedAt, Source: v.Source, JobID: v.JobID, UnitSHA256: v.UnitSHA256,
			Env: Views(v.Env, flags, caller.Scoped), Args: nonNil(v.Args),
		})
	}
	return out, nil
}

func nonNil(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
