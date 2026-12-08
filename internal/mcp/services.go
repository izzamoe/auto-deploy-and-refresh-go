package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/events"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// The behaviour of the tools (003 G, T090): each tool is a thin adaptor over the service layer
// (internal/ops) the REST handlers and the CLI use, so a limit or a rule is enforced once. What the
// adaptor owns is the grant check of every call (PD7), the audit row of a mutation (the request is
// not an HTTP request here) and the shape of the answer.

// Preflighter is the dry run of a deploy (ops.Preflight).
type Preflighter interface {
	Run(ctx context.Context, appID, tag string) (*ops.PreflightResult, error)
}

// Services is everything the tools reach. A nil service makes its tools answer not_implemented; the
// stores and operations are the ones the admin API uses.
type Services struct {
	Apps    *store.AppStore
	Queue   *store.DeployQueue
	Waiter  *ops.JobWaiter
	Context *ops.Context

	Preflight   Preflighter
	Diagnose    *ops.Diagnose
	Rollback    *ops.Rollback
	ConfigApply *ops.ConfigApply
	Env         *ops.Env
	Args        *store.AppArgsStore
	Proposals   *ops.Proposals
	Manifests   *ops.Manifests
	Feedback    *store.FeedbackStore
	Audit       *store.AuditStore
	Idempotency httpx.IdempotencyStore

	// ServiceDetails reads the state of a unit (deploy.InspectService); ServiceControl runs a
	// whitelisted systemctl action (ops.Service.Control); ServiceLog captures the journal.
	ServiceDetails func(serviceName string) deploy.ServiceDetails
	ServiceControl func(appID, action string, beforeHost, afterHost func()) (*ops.ControlResult, error)
	ServiceLog     func(appID string, lines, maxBytes int) (text string, truncated bool, err error)

	// Redact masks the secrets of an app in text that came from it (FR-016).
	Redact func(appID, text string) string
	// Publish tells the dashboard about the events of an executed proposal; nil = nobody.
	Publish func(evs ...events.Event)
	// PublicURL is the origin of the server (approve links); empty = relative links.
	PublicURL string
}

// CallInfo is what the transport knows of the request of a tool call.
type CallInfo struct{ RequestID, IP, AgentName, AgentSession string }

type callInfoKey struct{}

func withCallInfo(ctx context.Context, ci CallInfo) context.Context {
	return context.WithValue(ctx, callInfoKey{}, ci)
}

func callInfoFrom(ctx context.Context) CallInfo {
	ci, _ := ctx.Value(callInfoKey{}).(CallInfo)
	return ci
}

func (s *Services) redact(appID, text string) string {
	if s.Redact == nil {
		return text
	}
	return s.Redact(appID, text)
}

// grantOf is the grant of a scoped token (the transport refuses every other credential).
func grantOf(p auth.Principal) ops.Grant {
	return ops.Grant{TokenID: p.TokenID, TokenName: p.TokenName, Kind: store.TokenKindScoped, Scopes: p.Scopes, AppIDs: p.AppIDs, ExpiresAt: p.TokenExpiresAt}
}

func (s *Services) callerOf(p auth.Principal) ops.Caller {
	return ops.Caller{Scoped: true, BaseURL: s.PublicURL, TokenID: p.TokenID, TokenName: p.TokenName, Scopes: p.Scopes, AppIDs: p.AppIDs}
}

// ---- errors ---------------------------------------------------------------------------------

func toolErrorWith(code, message, hint string, retryable bool, extra map[string]any) CallResult {
	res := toolError(code, message, hint, retryable)
	body := res.StructuredContent.(map[string]any)
	for k, v := range extra {
		body[k] = v
	}
	text, _ := json.Marshal(body)
	res.Content = []Content{{Type: "text", Text: string(text)}}
	return res
}

func errAppNotFound() CallResult {
	return toolError("not_found", "App not found", "Use autodeploy_get_context to list the apps this token can reach.", false)
}

func errNotFound(what string) CallResult {
	return toolError("not_found", what+" not found", "", false)
}

func errNeedScope(scope string) CallResult {
	return toolError("insufficient_scope", "This needs the "+scope+" scope", "Ask the owner for a token that has it.", false)
}

func errInternal(msg string) CallResult { return toolError("internal_error", msg, "", true) }

// mapOpsError turns an error of the service layer into the tool error the caller can act on. An
// error it does not know is logged by type and answered without its text (it may carry app output).
func mapOpsError(err error) CallResult {
	var (
		ve  *ops.ValidationError
		ar  *ops.ApprovalRequiredError
		st  *store.ProposalStateError
		sec = func(code, msg string) CallResult { return toolError(code, msg, "", false) }
	)
	switch {
	case errors.Is(err, ops.ErrNotFound), errors.Is(err, store.ErrProposalNotFound), errors.Is(err, store.ErrJobNotFound):
		return errNotFound("Resource")
	case errors.Is(err, ops.ErrAppDisabled):
		return toolError("app_disabled", "The app is disabled", "Ask the owner to enable the app.", false)
	case errors.Is(err, ops.ErrRollbackTargetInvalid):
		return toolError("rollback_target_invalid", "The target is not a release that ran successfully on this app", "Use previous, or a tag from autodeploy_get_app_context recentJobs that succeeded.", false)
	case errors.Is(err, ops.ErrStagingNotPassed):
		return toolError("staging_not_passed", "This tag has not passed on the staging app", "Deploy the tag to the staging app first and wait until it succeeded.", false)
	case errors.Is(err, store.ErrInvalidTag):
		return toolError("invalid_tag", "Invalid tag", "", false)
	case errors.Is(err, store.ErrQueueFull):
		return toolError("queue_full", "The deploy queue of this app is full", "Wait for a running job to finish.", true)
	case errors.Is(err, ops.ErrTooManyWaits):
		return toolError("rate_limited", "Too many concurrent waits for this token", "Inspect with autodeploy_get_deploy.", true)
	case errors.Is(err, ops.ErrUnitUnmanaged):
		return toolError("unit_unmanaged", "A unit file that this tool did not generate already exists; refusing to overwrite it", "", false)
	case errors.Is(err, ops.ErrServiceAction):
		return toolError("service_action_failed", "The service action failed", "Read the service log with autodeploy_get_logs.", false)
	case errors.Is(err, ops.ErrInsufficientScope):
		return sec("insufficient_scope", "The token does not have the scope this needs")
	case errors.Is(err, ops.ErrProposalNotOwner):
		return sec("proposal_not_owner", "This proposal was made by another token")
	case errors.Is(err, ops.ErrProposalNotApproved):
		return toolError("proposal_not_approved", "The proposal is not approved", "Ask the owner to approve it in the dashboard.", false)
	case errors.Is(err, ops.ErrProposalStale):
		return toolError("proposal_stale", "The state changed after the proposal was made", "Propose it again.", false)
	case errors.Is(err, ops.ErrProposalAlreadyExecuted):
		return sec("proposal_already_executed", "The proposal was already executed")
	case errors.Is(err, ops.ErrProposalExpired):
		return toolError("proposal_expired", "The proposal expired", "Propose it again.", false)
	case errors.Is(err, store.ErrManifestPlanNotFound):
		return errNotFound("Plan")
	case errors.Is(err, store.ErrManifestPlanExpired):
		return toolError("proposal_expired", "The plan expired", "Plan the manifest again.", false)
	case errors.Is(err, store.ErrManifestPlanApplied):
		return sec("proposal_already_executed", "The plan was already applied")
	case errors.Is(err, ops.ErrManifestPlanStale):
		return toolError("proposal_stale", "The app changed after the plan was made", "Plan the manifest again.", false)
	case errors.Is(err, ops.ErrReauthRequired):
		return sec("reauth_required", "The owner's password is required")
	case errors.Is(err, ops.ErrUnsupportedAction):
		return toolError("validation_failed", "Unknown or unsupported action", "", false)
	case errors.As(err, &st):
		return toolError("duplicate", "The proposal is "+st.Status, "", false)
	case errors.As(err, &ve):
		parts := make([]string, 0, len(ve.Fields))
		for _, f := range ve.Fields {
			if f.Field != "" {
				parts = append(parts, f.Field+": "+f.Message)
			} else {
				parts = append(parts, f.Message)
			}
		}
		return toolError("validation_failed", strings.Join(parts, "; "), "", false)
	case errors.As(err, &ar):
		return toolError("approval_required", "The change needs the owner's approval", "Use autodeploy_propose with "+ar.Action+".", false)
	}
	slog.Error("mcp: tool operation failed", "errType", typeName(err))
	return errInternal("The operation failed")
}

// typeName names the types of an error chain (the text of an error may carry app output).
func typeName(err error) string {
	var parts []string
	for e := err; e != nil; e = errors.Unwrap(e) {
		parts = append(parts, fmt.Sprintf("%T", e))
	}
	return strings.Join(parts, " > ")
}

// ---- grant ----------------------------------------------------------------------------------

// app resolves an app by name (preferred) or id for a principal. An app outside the grant is as
// unknown as one that does not exist (FL1): same error, same text.
func (s *Services) app(p auth.Principal, ref string) (*store.App, *CallResult) {
	notFound := errAppNotFound()
	if s.Apps == nil {
		return nil, &notFound
	}
	list, err := s.Apps.List()
	if err != nil {
		res := errInternal("The apps could not be read")
		return nil, &res
	}
	for i := range list {
		if (list[i].ID == ref || list[i].Name == ref) && p.AllowsApp(list[i].ID) {
			return &list[i], nil
		}
	}
	return nil, &notFound
}

// job loads a job the principal may see; another app's job is as unknown as a missing one.
func (s *Services) job(p auth.Principal, jobID string) (*store.JobDetail, string, *CallResult) {
	notFound := errNotFound("Job")
	d, err := s.Queue.GetJobDetail(jobID)
	if err != nil || !p.AllowsApp(d.AppID) {
		if err != nil && !errors.Is(err, store.ErrJobNotFound) {
			res := errInternal("The job could not be read")
			return nil, "", &res
		}
		return nil, "", &notFound
	}
	name := ""
	if a, err := s.Apps.Get(d.AppID); err == nil && a != nil {
		name = a.Name
	}
	return d, name, nil
}

// ---- waiting --------------------------------------------------------------------------------

// waitJob waits for the job to end for at most timeout, in rounds of the waiter's hold. It returns
// the job as it is when the time is up (not terminal) and ignores a failed wait: the job exists and
// the caller is told how to look at it.
func (s *Services) waitJob(ctx context.Context, p auth.Principal, jobID string, timeout time.Duration) *store.JobDetail {
	deadline := time.Now().Add(timeout)
	cred := "token:" + p.TokenID
	var last *store.JobDetail
	for {
		remaining := time.Until(deadline)
		if remaining < time.Millisecond {
			remaining = time.Millisecond
		}
		d, timedOut, err := s.Waiter.Wait(ctx, cred, jobID, remaining)
		if err != nil {
			if last == nil {
				last, _ = s.Queue.GetJobDetail(jobID)
			}
			return last
		}
		last = d
		if !timedOut || !time.Now().Before(deadline) {
			return d
		}
	}
}

// ---- audit ----------------------------------------------------------------------------------

// row is the audit row of a mutating tool call: the event of the action it performed, with names and
// ids only. outcome/failureCode override what the result says (a refusal that is an answer).
type row struct {
	event, appID, proposalID, target string
	params                           map[string]any
	outcome, failureCode             string
}

func (r *row) set(k string, v any) {
	if r.params == nil {
		r.params = map[string]any{}
	}
	r.params[k] = v
}

type mutation func(ctx context.Context, p auth.Principal, args json.RawMessage) (CallResult, *row, error)

// mutating wraps the tool that changes something: the audit log must be writable before it runs
// (FR-022, fail closed), and it writes exactly one result row afterwards when the tool returns one.
func (s *Services) mutating(tool string, h mutation) Handler {
	return func(ctx context.Context, p auth.Principal, args json.RawMessage) (CallResult, error) {
		if err := auth.AuditToolCheck(); err != nil {
			slog.Error("mcp: audit log unavailable; refusing the change (fail closed)", "tool", tool, "err", err)
			return toolError("internal_error", "The audit log is unavailable; the change was not made", "Try again shortly.", true), nil
		}
		res, r, err := h(ctx, p, args)
		if err != nil {
			return CallResult{}, err
		}
		if r != nil {
			writeToolRow(ctx, p, tool, r, res)
		}
		return res, nil
	}
}

func writeToolRow(ctx context.Context, p auth.Principal, tool string, r *row, res CallResult) {
	outcome, code := r.outcome, r.failureCode
	if outcome == "" {
		outcome, code = outcomeOf(res)
	}
	ci := callInfoFrom(ctx)
	auth.AuditToolCall(p, auth.ToolAudit{
		Event: r.event, Tool: tool, AppID: r.appID, Outcome: outcome, FailureCode: code, ProposalID: r.proposalID, Target: r.target,
		Params: r.params, RequestID: ci.RequestID, IP: ci.IP, AgentName: ci.AgentName, AgentSession: ci.AgentSession,
	})
}

// outcomeOf is the audit outcome of a result: a refusal for lack of rights is denied, any other tool
// error failed.
func outcomeOf(res CallResult) (outcome, code string) {
	if !res.IsError {
		return store.AuditOK, ""
	}
	if m, ok := res.StructuredContent.(map[string]any); ok {
		code, _ = m["code"].(string)
	}
	switch code {
	case "insufficient_scope", "approval_required", "proposal_not_owner", "forbidden", "reauth_required":
		return store.AuditDenied, code
	}
	return store.AuditFailed, code
}

// attempt writes the helper row "<event>.attempted" before a dangerous host action (FR-018).
func attempt(ctx context.Context, p auth.Principal, tool, event, appID, proposalID string) {
	ci := callInfoFrom(ctx)
	auth.AuditToolCall(p, auth.ToolAudit{
		Event: event + ".attempted", Tool: tool, AppID: appID, ProposalID: proposalID, Outcome: store.AuditOK,
		RequestID: ci.RequestID, IP: ci.IP, AgentName: ci.AgentName, AgentSession: ci.AgentSession,
	})
}

// ---- idempotency ----------------------------------------------------------------------------

// idempotent runs a tool call once per (token, key): a repeat gets the first answer, the same key for
// another request is idempotency_conflict, and a call that is still running is retryable. An error
// answer frees the key so the caller may try again. The replay writes its own audit row (like a
// replayed REST request does) with replayed:true.
func (s *Services) idempotent(p auth.Principal, tool, key string, args json.RawMessage, replayRow row, run func() (CallResult, *row, error), strip func(map[string]any)) (CallResult, *row, error) {
	if key == "" || s.Idempotency == nil {
		return run()
	}
	scope, route := "token:"+p.TokenID, "mcp:"+tool
	rec, err := s.Idempotency.Begin(scope, key, route, httpx.RequestFingerprint(args))
	if err != nil {
		slog.Error("mcp: idempotency reserve failed", "tool", tool, "err", err)
		return errInternal("The idempotency key could not be reserved"), nil, nil
	}
	switch rec.State {
	case store.IdemReplay:
		var m map[string]any
		_ = json.Unmarshal(rec.Response, &m)
		replayRow.set("replayed", true)
		return ok(m), &replayRow, nil
	case store.IdemInFlight:
		return toolError("idempotency_conflict", "A call with this idempotencyKey is still being processed", "Retry shortly, or inspect with autodeploy_get_deploy.", true), nil, nil
	case store.IdemConflict:
		return toolError("idempotency_conflict", "This idempotencyKey was already used for a different request", "Use a new key for a different request.", false), nil, nil
	}
	res, r, err := run()
	if err != nil || res.IsError {
		if aerr := s.Idempotency.Abandon(scope, key); aerr != nil {
			slog.Error("mcp: idempotency free key failed", "tool", tool, "err", aerr)
		}
		return res, r, err
	}
	if m, isMap := res.StructuredContent.(map[string]any); isMap {
		stored := m
		if strip != nil {
			stored = map[string]any{}
			for k, v := range m {
				stored[k] = v
			}
			strip(stored)
		}
		body, _ := json.Marshal(stored)
		if cerr := s.Idempotency.Complete(scope, key, 200, body); cerr != nil {
			slog.Error("mcp: idempotency store answer failed", "tool", tool, "err", cerr)
		}
	} else if aerr := s.Idempotency.Abandon(scope, key); aerr != nil {
		slog.Error("mcp: idempotency free key failed", "tool", tool, "err", aerr)
	}
	return res, r, nil
}
