package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// The tools that change something (contracts/mcp-tools.md §4.3, 4.8-4.11, 4.14). Each is wrapped by
// Services.mutating: the audit log must be writable first, and exactly one result row follows. A
// mutation is never retried by the server (FL5, FR-043).

const defaultTimeoutSec = 300

// deployOut is the answer of deploy_and_wait and rollback_to.
type deployOut struct {
	JobID       string               `json:"jobId"`
	Status      string               `json:"status"`
	Terminal    bool                 `json:"terminal"`
	FailureCode *string              `json:"failureCode,omitempty"`
	Retryable   *bool                `json:"retryable,omitempty"`
	Hint        *string              `json:"hint,omitempty"`
	RolledBack  bool                 `json:"rolledBack"`
	DurationMs  *int64               `json:"durationMs,omitempty"`
	Duplicate   bool                 `json:"duplicate"`
	Preflight   *ops.PreflightResult `json:"preflight,omitempty"`
	Source      string               `json:"source,omitempty"`
	Next        string               `json:"next,omitempty"`
}

// deployOutOf describes the job as it is after the wait.
func (s *Services) deployOutOf(jobID string, d *store.JobDetail) deployOut {
	out := deployOut{JobID: jobID, Status: "pending"}
	if d == nil {
		out.Next = "call autodeploy_get_deploy with jobId " + jobID + " and waitSec to see the result"
		return out
	}
	j := s.jobOut(d, "", false)
	out.Status, out.Terminal, out.FailureCode, out.Retryable, out.Hint, out.RolledBack, out.DurationMs = j.Status, j.Terminal, j.FailureCode, j.Retryable, j.Hint, j.RolledBack, j.DurationMs
	if !out.Terminal {
		out.Next = "call autodeploy_get_deploy with jobId " + jobID + " and waitSec to keep waiting; do not deploy again before you have looked"
	}
	return out
}

func timeoutOf(sec int) time.Duration {
	if sec <= 0 {
		sec = defaultTimeoutSec
	}
	return time.Duration(sec) * time.Second
}

// ---- deploy_and_wait ------------------------------------------------------------------------

func (s *Services) deployAndWait(deploy *ops.Deploy) mutation {
	return func(ctx context.Context, p auth.Principal, args json.RawMessage) (CallResult, *row, error) {
		var in struct {
			App            string `json:"app"`
			Tag            string `json:"tag"`
			TimeoutSec     int    `json:"timeoutSec"`
			IdempotencyKey string `json:"idempotencyKey"`
			Preflight      *bool  `json:"preflight"`
		}
		decodeArgs(args, &in)
		if !p.HasScope(auth.ScopeDeploy) {
			return errNeedScope(auth.ScopeDeploy), &row{event: auth.EventDeployManual}, nil
		}
		a, bad := s.app(p, in.App)
		if bad != nil {
			return *bad, &row{event: auth.EventDeployManual}, nil
		}
		r := row{event: auth.EventDeployManual, appID: a.ID, params: map[string]any{"tag": in.Tag}}
		return s.idempotent(p, "deploy_and_wait", in.IdempotencyKey, args, r, func() (CallResult, *row, error) {
			var pf *ops.PreflightResult
			if (in.Preflight == nil || *in.Preflight) && s.Preflight != nil {
				res, err := s.Preflight.Run(ctx, a.ID, in.Tag)
				if err != nil {
					return mapOpsError(err), &r, nil
				}
				pf = res
				if !res.OK {
					hint := "Fix the failed checks, then deploy again."
					for _, c := range res.Checks {
						if !c.OK && c.Hint != "" {
							hint = c.Hint
							break
						}
					}
					return toolErrorWith("preflight_failed", "The preflight found problems; nothing was queued", hint, false, map[string]any{"preflight": res}), &r, nil
				}
			}
			jobID, err := deploy.Manual(a.ID, in.Tag)
			duplicate := false
			if err != nil {
				var dup *store.DuplicateError
				if !errors.As(err, &dup) {
					return mapOpsError(err), &r, nil
				}
				jobID, duplicate = dup.ActiveJobID, true // already queued or running for this tag: not an error (FR-029b)
				r.set("duplicate", true)
			}
			r.set("jobId", jobID)
			var d *store.JobDetail
			if s.Waiter != nil {
				d = s.waitJob(ctx, p, jobID, timeoutOf(in.TimeoutSec))
			}
			out := s.deployOutOf(jobID, d)
			out.Duplicate, out.Preflight = duplicate, pf
			return ok(out), &r, nil
		}, nil)
	}
}

// ---- rollback_to ----------------------------------------------------------------------------

func (s *Services) rollbackTo(ctx context.Context, p auth.Principal, args json.RawMessage) (CallResult, *row, error) {
	var in struct {
		App            string `json:"app"`
		Target         string `json:"target"`
		Reason         string `json:"reason"`
		TimeoutSec     int    `json:"timeoutSec"`
		IdempotencyKey string `json:"idempotencyKey"`
	}
	decodeArgs(args, &in)
	if !p.HasScope(auth.ScopeDeploy) {
		return errNeedScope(auth.ScopeDeploy), &row{event: auth.EventRollbackRequested}, nil
	}
	a, bad := s.app(p, in.App)
	if bad != nil {
		return *bad, &row{event: auth.EventRollbackRequested}, nil
	}
	if s.Rollback == nil {
		return toolError("not_implemented", "Rollback is not available on this server", "", false), nil, nil
	}
	in.Reason = s.redact(a.ID, in.Reason) // free text an agent may have pasted from a log
	r := row{event: auth.EventRollbackRequested, appID: a.ID, params: map[string]any{"reason": in.Reason}}
	return s.idempotent(p, "rollback_to", in.IdempotencyKey, args, r, func() (CallResult, *row, error) {
		res, err := s.Rollback.Run(ctx, a.ID, in.Target, in.Reason)
		if err != nil {
			var dup *store.DuplicateError
			if errors.As(err, &dup) {
				return toolError("duplicate", "A rollback to this tag is already queued or running", "Inspect it with autodeploy_get_deploy.", false), &r, nil
			}
			return mapOpsError(err), &r, nil
		}
		r.set("tag", res.Tag)
		r.set("jobId", res.JobID)
		r.set("source", res.Source)
		var d *store.JobDetail
		if s.Waiter != nil {
			d = s.waitJob(ctx, p, res.JobID, timeoutOf(in.TimeoutSec))
		}
		out := s.deployOutOf(res.JobID, d)
		out.Source = res.Source
		return ok(out), &r, nil
	}, nil)
}

// ---- set_config -----------------------------------------------------------------------------

type configOut struct {
	Diff              []ops.EnvDiffEntry `json:"diff"`
	ArgsChanged       bool               `json:"argsChanged"`
	RequiresUnitApply bool               `json:"requiresUnitApply"`
	RequiresRestart   bool               `json:"requiresRestart"`
	JobID             string             `json:"jobId,omitempty"`
	Status            string             `json:"status,omitempty"`
	Terminal          *bool              `json:"terminal,omitempty"`
	FailureCode       *string            `json:"failureCode,omitempty"`
	RolledBack        *bool              `json:"rolledBack,omitempty"`
	Next              string             `json:"next,omitempty"`
	RequiresProposal  []map[string]any   `json:"requiresProposal,omitempty"`
	ProposeWith       map[string]any     `json:"proposeWith,omitempty"`
	Message           string             `json:"message,omitempty"`
}

func (s *Services) setConfig(ctx context.Context, p auth.Principal, args json.RawMessage) (CallResult, *row, error) {
	var in struct {
		App        string            `json:"app"`
		EnvSet     map[string]string `json:"envSet"`
		EnvUnset   []string          `json:"envUnset"`
		Args       *[]string         `json:"args"`
		Apply      bool              `json:"apply"`
		DryRun     bool              `json:"dryRun"`
		TimeoutSec int               `json:"timeoutSec"`
	}
	decodeArgs(args, &in)
	event := auth.EventConfigApplyRequested
	if !in.Apply {
		event = "app.env_changed"
	}
	if !p.HasScope(auth.ScopeConfigWrite) {
		return errNeedScope(auth.ScopeConfigWrite), &row{event: event}, nil
	}
	a, bad := s.app(p, in.App)
	if bad != nil {
		return *bad, &row{event: event}, nil
	}
	r := &row{event: event, appID: a.ID}
	caller := s.callerOf(p)

	// A secret is never changed here: the whole request waits for the owner, and the answer says how.
	refuse := func(err error) (CallResult, *row, error) {
		var ar *ops.ApprovalRequiredError
		if !errors.As(err, &ar) {
			return mapOpsError(err), r, nil
		}
		r.outcome, r.failureCode = store.AuditDenied, "approval_required"
		return ok(configOut{
			Diff:             []ops.EnvDiffEntry{},
			RequiresProposal: []map[string]any{{"name": ar.Name, "action": ar.Action}},
			ProposeWith:      map[string]any{"action": ar.Action, "app": a.Name, "params": map[string]any{"name": ar.Name}},
			Message:          "Nothing was changed: " + ar.Name + " is a secret. Propose it (add params.value), and send the other changes again.",
		}), r, nil
	}

	if in.Apply {
		if s.ConfigApply == nil {
			return toolError("not_implemented", "Config apply is not available on this server", "", false), nil, nil
		}
		res, err := s.ConfigApply.Apply(a.ID, ops.ConfigApplyRequest{EnvSet: in.EnvSet, EnvUnset: in.EnvUnset, Args: in.Args}, caller, in.DryRun)
		if err != nil {
			return refuseOrMap(refuse, err)
		}
		out := configOut{Diff: nonNilDiff(res.Change.Diff), ArgsChanged: res.Change.ArgsChanged, RequiresUnitApply: res.Change.RequiresUnitApply, RequiresRestart: res.Change.RequiresRestart}
		if res.JobID == "" { // a dry run, or nothing to change: no job, nothing audited
			return ok(out), nil, nil
		}
		r.set("tag", res.Tag)
		r.set("jobId", res.JobID)
		r.set("envChanged", diffNames(res.Change.Diff)) // names only, never values
		r.set("argsChanged", res.Change.ArgsChanged)
		var d *store.JobDetail
		if s.Waiter != nil {
			d = s.waitJob(ctx, p, res.JobID, timeoutOf(in.TimeoutSec))
		}
		job := s.deployOutOf(res.JobID, d)
		out.JobID, out.Status, out.Terminal, out.FailureCode, out.RolledBack, out.Next = job.JobID, job.Status, &job.Terminal, job.FailureCode, &job.RolledBack, job.Next
		return ok(out), r, nil
	}

	// Stored only: the unit is rewritten and the service restarted by a later apply.
	if s.Env == nil {
		return toolError("not_implemented", "Config changes are not available on this server", "", false), nil, nil
	}
	out := configOut{Diff: []ops.EnvDiffEntry{}}
	if len(in.EnvSet) > 0 || len(in.EnvUnset) > 0 {
		ch, err := s.Env.Patch(a.ID, ops.EnvPatch{Set: in.EnvSet, Unset: in.EnvUnset}, caller, in.DryRun)
		if err != nil {
			return refuseOrMap(refuse, err)
		}
		out.Diff, out.RequiresUnitApply, out.RequiresRestart = nonNilDiff(ch.Diff), ch.RequiresUnitApply, ch.RequiresRestart
	}
	if in.Args != nil && s.Args != nil {
		cur, err := s.Args.Get(a.ID)
		if err != nil {
			return errInternal("The arguments could not be read"), r, nil
		}
		if strings.Join(cur, "\x00") != strings.Join(*in.Args, "\x00") {
			out.ArgsChanged, out.RequiresUnitApply, out.RequiresRestart = true, true, true
			if !in.DryRun {
				if err := s.Args.Set(a.ID, *in.Args); err != nil {
					return mapOpsError(err), r, nil
				}
			}
		}
	}
	if in.DryRun || (len(out.Diff) == 0 && !out.ArgsChanged) {
		return ok(out), nil, nil // nothing changed: nothing audited
	}
	r.set("envChanged", diffNames(out.Diff))
	r.set("argsChanged", out.ArgsChanged)
	out.Next = "call autodeploy_set_config with apply:true to write the unit and restart, or autodeploy_service restart"
	return ok(out), r, nil
}

func refuseOrMap(refuse func(error) (CallResult, *row, error), err error) (CallResult, *row, error) {
	return refuse(err)
}

func nonNilDiff(d []ops.EnvDiffEntry) []ops.EnvDiffEntry {
	if d == nil {
		return []ops.EnvDiffEntry{}
	}
	return d
}

func diffNames(d []ops.EnvDiffEntry) string {
	names := make([]string, 0, len(d))
	for _, e := range d {
		names = append(names, e.Name)
	}
	return strings.Join(names, ",")
}

// ---- service --------------------------------------------------------------------------------

func (s *Services) service(ctx context.Context, p auth.Principal, args json.RawMessage) (CallResult, *row, error) {
	var in struct{ App, Action string }
	decodeArgs(args, &in)
	need := auth.ScopeAppsRead
	if in.Action != "status" {
		need = auth.ScopeConfigWrite
	}
	if !p.HasScope(need) {
		return errNeedScope(need), nil, nil
	}
	a, bad := s.app(p, in.App)
	if bad != nil {
		return *bad, nil, nil
	}
	details := func() map[string]any {
		out := map[string]any{"activeState": "unknown", "subState": "", "nRestarts": nil, "since": nil}
		if s.ServiceDetails != nil {
			d := s.ServiceDetails(a.ServiceName)
			out["activeState"], out["subState"] = d.ActiveState, d.SubState
			if d.NRestarts != nil {
				out["nRestarts"] = *d.NRestarts
			}
			if d.Since != nil {
				out["since"] = d.Since.UTC().Format(time.RFC3339)
			}
		}
		return out
	}
	if in.Action == "status" {
		return ok(details()), nil, nil // a read: no audit row
	}
	if s.ServiceControl == nil {
		return toolError("not_implemented", "Service control is not available on this server", "", false), nil, nil
	}
	r := &row{event: "service.control", appID: a.ID, params: map[string]any{"action": in.Action}}
	_, err := s.ServiceControl(a.ID, in.Action,
		func() { attempt(ctx, p, "service", "service.control", a.ID, "") }, nil) // FR-018: before the host is changed
	if err != nil {
		return mapOpsError(err), r, nil
	}
	return ok(details()), r, nil
}

// ---- propose / execute_proposal -------------------------------------------------------------

func (s *Services) propose(_ context.Context, p auth.Principal, args json.RawMessage) (CallResult, *row, error) {
	var in struct {
		Action string          `json:"action"`
		App    string          `json:"app"`
		Params json.RawMessage `json:"params"`
		Reason string          `json:"reason"`
	}
	decodeArgs(args, &in)
	r := &row{event: "proposal.created", params: map[string]any{"action": in.Action}}
	if s.Proposals == nil {
		return toolError("not_implemented", "Proposals are not available on this server", "", false), nil, nil
	}
	appID := ""
	if in.App != "" {
		a, bad := s.app(p, in.App)
		if bad != nil {
			return *bad, r, nil
		}
		appID, r.appID = a.ID, a.ID
	}
	in.Reason = s.redact(appID, in.Reason) // free text an agent may have pasted from a log
	v, err := s.Proposals.Create(s.callerOf(p), ops.ProposeRequest{Action: in.Action, AppID: appID, Params: in.Params, Reason: in.Reason})
	if err != nil {
		return mapOpsError(err), r, nil
	}
	r.proposalID = v.ID
	r.set("class", v.Class)
	return ok(map[string]any{
		"proposalId": v.ID, "status": v.Status, "class": v.Class, "summary": v.Summary, "diff": v.Diff,
		"approveUrl": s.PublicURL + "/admin/#/proposals/" + v.ID, "expiresAt": v.ExpiresAt,
		"untrustedReason": v.UntrustedReason,
	}), r, nil
}

// secretKeys are the keys of an action result that carry a one-time secret: they are not kept in the
// answer an idempotency key replays.
var secretKeys = []string{"secret", "webhookSecret"}

func (s *Services) executeProposal(ctx context.Context, p auth.Principal, args json.RawMessage) (CallResult, *row, error) {
	var in struct {
		ProposalID     string `json:"proposalId"`
		IdempotencyKey string `json:"idempotencyKey"`
	}
	decodeArgs(args, &in)
	if s.Proposals == nil {
		return toolError("not_implemented", "Proposals are not available on this server", "", false), nil, nil
	}
	r := row{event: "proposal.executed", proposalID: in.ProposalID}
	return s.idempotent(p, "execute_proposal", in.IdempotencyKey, args, r, func() (CallResult, *row, error) {
		res, err := s.Proposals.Execute(s.callerOf(p), in.ProposalID, ops.BeforeRun(func() {
			attempt(ctx, p, "execute_proposal", "proposal.execute", "", in.ProposalID) // FR-018
		}))
		if err != nil {
			if res != nil && res.Proposal != nil { // the action ran and failed: the proposal records it
				failed := row{event: res.Event, appID: res.Proposal.AppID, proposalID: in.ProposalID, outcome: store.AuditFailed, failureCode: res.Proposal.FailureCode}
				return toolError("action_failed", "The action failed", "Look at the proposal with autodeploy_get_proposal.", false), &failed, nil
			}
			return mapOpsError(err), &r, nil
		}
		act := res.Result
		done := row{event: act.Event, appID: res.Proposal.AppID, proposalID: in.ProposalID}
		for i := 0; i+1 < len(act.Attrs); i += 2 {
			if k, isStr := act.Attrs[i].(string); isStr && k != "appId" && k != "proposalId" {
				done.set(k, act.Attrs[i+1])
			}
		}
		if s.Publish != nil && len(act.Events) > 0 {
			s.Publish(act.Events...)
		}
		if act.After != nil {
			act.After()
		}
		return ok(map[string]any{"proposal": res.Proposal, "result": act.Body}), &done, nil
	}, func(m map[string]any) {
		if body, isMap := m["result"].(map[string]any); isMap {
			clean := map[string]any{}
			for k, v := range body {
				clean[k] = v
			}
			for _, k := range secretKeys {
				if _, had := clean[k]; had {
					delete(clean, k)
					clean["secretShownOnce"] = true
				}
			}
			m["result"] = clean
		}
	})
}

// ---- submit_feedback ------------------------------------------------------------------------

func (s *Services) submitFeedback(_ context.Context, p auth.Principal, args json.RawMessage) (CallResult, *row, error) {
	var in struct {
		Text      string `json:"text"`
		RequestID string `json:"requestId"`
	}
	decodeArgs(args, &in)
	if s.Feedback == nil {
		return toolError("not_implemented", "Feedback is not available on this server", "", false), nil, nil
	}
	id, created, err := s.Feedback.Submit(p.TokenID, in.RequestID, in.Text)
	switch {
	case errors.Is(err, store.ErrFeedbackInvalid):
		return toolError("validation_failed", "text is 1-4000 characters; requestId is 1-128 characters of A-Z a-z 0-9 . _ : -", "", false),
			&row{event: auth.EventFeedbackSubmitted}, nil
	case errors.Is(err, store.ErrFeedbackRateLimited):
		return toolError("rate_limited", fmt.Sprintf("At most %d notes an hour per token", store.FeedbackPerHour), "Try again later.", true),
			&row{event: auth.EventFeedbackSubmitted}, nil
	case err != nil:
		return errInternal("The note could not be stored"), &row{event: auth.EventFeedbackSubmitted}, nil
	}
	out := ok(map[string]any{"feedbackId": id})
	if !created {
		return out, nil, nil // a repeat of the same requestId: nothing new stored, nothing audited
	}
	r := &row{event: auth.EventFeedbackSubmitted}
	r.set("feedbackId", id) // the id, never the text
	return out, r, nil
}
