package admin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// ProposalsHandler serves the proposal endpoints (003 F, contracts/proposals.md §3): a token
// proposes a dangerous action, the owner's session approves or rejects it, and the token that
// proposed it executes it once. The rules live in internal/ops (Proposals); this handler
// decodes, maps errors to the contract codes, writes the audit rows (one event per step, each
// with its proposal id) and publishes the change events of an executed action.
type ProposalsHandler struct {
	ops    *ops.Proposals
	reauth *auth.Reauth
	// trustsProxy says whether X-Forwarded-Proto of the connection is believed; nil = never.
	trustsProxy func(remote net.Addr) bool
	eventPublisher
}

// SetTrustsProxy gives the handler the trusted-proxy rule used to read the request origin (the
// Telegram message links to the Approvals page on it).
func (h *ProposalsHandler) SetTrustsProxy(fn func(remote net.Addr) bool) { h.trustsProxy = fn }

// NewProposalsHandler builds the handler. reauth verifies the owner's password to approve a
// highest-class proposal; share the one of the account handler so wrong passwords on either
// endpoint count against the same limit.
func NewProposalsHandler(p *ops.Proposals, reauth *auth.Reauth) *ProposalsHandler {
	return &ProposalsHandler{ops: p, reauth: reauth}
}

// Sweep marks the proposals past their TTL expired and writes one proposal.expired audit row
// (actor system) for each.
func (h *ProposalsHandler) Sweep() ([]string, error) {
	ids, err := h.ops.Sweep()
	for _, id := range ids {
		auth.AuditBackground("proposal.expired", "proposalId", id)
	}
	return ids, err
}

// StartSweeper runs Sweep every interval until ctx ends.
func (h *ProposalsHandler) StartSweeper(ctx context.Context, interval time.Duration) {
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if _, err := h.Sweep(); err != nil {
					slog.Error("proposal sweep failed", "err", err)
				}
			}
		}
	}()
}

// proposalCaller is who asks: a session (no token), a legacy_full token or a scoped token with
// its grant.
func (h *ProposalsHandler) proposalCaller(c *app.RequestContext) ops.Caller {
	p, ok := auth.PrincipalFrom(c)
	if !ok {
		return ops.Caller{}
	}
	caller := ops.Caller{Scoped: p.IsScoped(), BaseURL: requestOrigin(c, h.trustsProxy)}
	if p.Kind == auth.KindToken {
		caller.TokenID, caller.TokenName = p.TokenID, p.TokenName
		caller.Scopes, caller.AppIDs = p.Scopes, p.AppIDs
	}
	return caller
}

// writeProposalError maps an ops error to the contract code (§6).
func writeProposalError(c *app.RequestContext, err error) {
	var (
		ve *ops.ValidationError
		st *ops.ProposalStateError
	)
	switch {
	case errors.Is(err, ops.ErrNotFound), errors.Is(err, store.ErrProposalNotFound):
		writeError(c, consts.StatusNotFound, httpx.CodeNotFound, "Not found")
	case errors.Is(err, ops.ErrProposalNotOwner):
		writeError(c, consts.StatusForbidden, httpx.CodeProposalNotOwner, "This proposal was made by another token")
	case errors.Is(err, ops.ErrInsufficientScope):
		httpx.WriteErrorWith(c, consts.StatusForbidden, httpx.CodeInsufficientScope, "The API token does not have the scope this proposal needs",
			httpx.ErrorExtras{RequiredScopes: []string{auth.ScopeDangerous}})
	case errors.Is(err, ops.ErrProposalNotApproved):
		writeError(c, consts.StatusConflict, httpx.CodeProposalNotApproved, "The proposal is not approved")
	case errors.Is(err, ops.ErrProposalStale):
		writeError(c, consts.StatusConflict, httpx.CodeProposalStale, "The state changed after the proposal was made; propose it again")
	case errors.Is(err, ops.ErrProposalAlreadyExecuted):
		writeError(c, consts.StatusConflict, httpx.CodeProposalAlreadyExecuted, "The proposal was already executed")
	case errors.Is(err, ops.ErrProposalExpired):
		writeError(c, consts.StatusGone, httpx.CodeProposalExpired, "The proposal expired; propose it again")
	case errors.Is(err, ops.ErrReauthRequired):
		writeError(c, consts.StatusForbidden, httpx.CodeReauthRequired, "Enter your password to approve this proposal")
	case errors.As(err, &st):
		if st.Status == store.ProposalExecuted || st.Status == store.ProposalFailed {
			writeError(c, consts.StatusConflict, httpx.CodeProposalAlreadyExecuted, "The proposal was already executed")
			return
		}
		writeError(c, consts.StatusConflict, httpx.CodeDuplicate, "The proposal is "+st.Status)
	case errors.Is(err, ops.ErrUnsupportedAction):
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed",
			httpx.FieldError{Field: "action", Code: httpx.CodeValidationFailed, Message: "unknown or unsupported action"})
	case errors.As(err, &ve):
		fields := make([]httpx.FieldError, 0, len(ve.Fields))
		for _, f := range ve.Fields {
			fields = append(fields, httpx.FieldError{Field: f.Field, Code: httpx.CodeValidationFailed, Message: f.Message})
		}
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed", fields...)
	default:
		logHandlerError(c, "proposal operation failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Internal error")
	}
}

// writeActionError answers an action that failed while executing.
func writeActionError(c *app.RequestContext, err error, code string) {
	var ve *ops.ValidationError
	switch {
	case errors.Is(err, ops.ErrNotFound):
		writeError(c, consts.StatusNotFound, httpx.CodeNotFound, "The app no longer exists")
	case errors.Is(err, ops.ErrUnitUnmanaged):
		httpx.WriteErrorWith(c, consts.StatusConflict, httpx.CodeUnitUnmanaged,
			"A unit file that this tool did not generate already exists; refusing to overwrite it", httpx.ErrorExtras{Hint: unitUnmanagedHint})
	case errors.Is(err, ops.ErrServiceAction):
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "The service action failed; check the service logs")
	case errors.As(err, &ve), code == "validation_failed":
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "The proposed change is no longer valid")
	case code == "duplicate", code == "active_deploy":
		writeError(c, consts.StatusConflict, httpx.CodeDuplicate, "The change conflicts with the current state")
	default:
		logHandlerError(c, "proposal action failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "The action failed")
	}
}

type proposalCreateBody struct {
	Action string          `json:"action"`
	AppID  string          `json:"appId"`
	Params json.RawMessage `json:"params"`
	Reason string          `json:"reason"`
}

// CreateProposalHertz handles POST /proposals.
func (h *ProposalsHandler) CreateProposalHertz(ctx context.Context, c *app.RequestContext) {
	if !requireAdminAPIJSONRequestHertz(c) {
		return
	}
	var body proposalCreateBody
	if err := httpx.DecodeStrict(c, &body); err != nil {
		httpx.WriteDecodeError(c, err)
		return
	}
	if len(body.Params) == 0 || body.Params[0] != '{' {
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed",
			httpx.FieldError{Field: "params", Code: httpx.CodeValidationFailed, Message: "params must be an object"})
		return
	}
	v, err := h.ops.Create(h.proposalCaller(c), ops.ProposeRequest{Action: body.Action, AppID: body.AppID, Params: body.Params, Reason: body.Reason})
	if err != nil {
		writeProposalError(c, err)
		return
	}
	auth.AuditRequest(c, "proposal.created", "", "proposalId", v.ID, "appId", v.AppID, "action", v.Action, "class", v.Class)
	c.JSON(consts.StatusCreated, v)
}

var proposalStatuses = map[string]bool{
	store.ProposalPending: true, store.ProposalApproved: true, store.ProposalRejected: true,
	store.ProposalExpired: true, store.ProposalExecuted: true, store.ProposalFailed: true,
}

// ListProposalsHertz handles GET /proposals: a session sees every proposal, a token the ones
// it made.
func (h *ProposalsHandler) ListProposalsHertz(ctx context.Context, c *app.RequestContext) {
	status, appID := string(c.Query("status")), string(c.Query("appId"))
	if status != "" && !proposalStatuses[status] {
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed",
			httpx.FieldError{Field: "status", Code: httpx.CodeValidationFailed, Message: "unknown status"})
		return
	}
	caller := h.proposalCaller(c)
	if appID != "" && !caller.AllowsApp(appID) {
		writeError(c, consts.StatusNotFound, httpx.CodeNotFound, "Not found")
		return
	}
	views, err := h.ops.List(caller, ops.ProposalListFilter{Status: status, AppID: appID})
	if err != nil {
		writeProposalError(c, err)
		return
	}
	c.JSON(consts.StatusOK, map[string]any{"proposals": views})
}

// GetProposalHertz handles GET /proposals/:proposal_id.
func (h *ProposalsHandler) GetProposalHertz(ctx context.Context, c *app.RequestContext) {
	v, err := h.ops.Get(h.proposalCaller(c), c.Param("proposal_id"))
	if err != nil {
		writeProposalError(c, err)
		return
	}
	c.JSON(consts.StatusOK, v)
}

type proposalApproveBody struct {
	Password string `json:"password"`
}

// ApproveProposalHertz handles POST /proposals/:proposal_id/approve (session only, CSRF). A
// highest-class proposal needs the owner's password again.
func (h *ProposalsHandler) ApproveProposalHertz(ctx context.Context, c *app.RequestContext) {
	p, ok := auth.PrincipalFrom(c)
	if !ok || p.Kind != auth.KindSession {
		writeError(c, consts.StatusForbidden, httpx.CodeForbidden, "Only a signed-in session can approve a proposal")
		return
	}
	id := c.Param("proposal_id")
	auth.SetAuditParams(c, map[string]any{"proposalId": id})
	var body proposalApproveBody
	if len(c.Request.Body()) > 0 {
		if !requireAdminAPIJSONRequestHertz(c) {
			return
		}
		if err := httpx.DecodeStrict(c, &body); err != nil {
			httpx.WriteDecodeError(c, err)
			return
		}
	}

	d := ops.Decision{UserID: p.UserID}
	v, err := h.ops.Approve(id, d)
	if errors.Is(err, ops.ErrReauthRequired) {
		if body.Password == "" {
			writeProposalError(c, err)
			return
		}
		_, res, retry, rerr := h.reauth.Check(p, body.Password)
		switch {
		case rerr != nil:
			logHandlerError(c, "verify password failed", rerr)
			writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Internal error")
			return
		case res == auth.ReauthBlocked:
			auth.WriteRateLimited(c, retry)
			return
		case res != auth.ReauthOK:
			writeProposalError(c, ops.ErrReauthRequired)
			return
		}
		now := time.Now().UTC()
		d.ReauthAt = &now
		v, err = h.ops.Approve(id, d)
	}
	if err != nil {
		writeProposalError(c, err)
		return
	}
	auth.AuditRequest(c, "proposal.approved", p.UserID, "proposalId", v.ID, "appId", v.AppID, "action", v.Action, "class", v.Class)
	c.JSON(consts.StatusOK, v)
}

// RejectProposalHertz handles POST /proposals/:proposal_id/reject (session only, CSRF).
func (h *ProposalsHandler) RejectProposalHertz(ctx context.Context, c *app.RequestContext) {
	p, ok := auth.PrincipalFrom(c)
	if !ok || p.Kind != auth.KindSession {
		writeError(c, consts.StatusForbidden, httpx.CodeForbidden, "Only a signed-in session can reject a proposal")
		return
	}
	id := c.Param("proposal_id")
	auth.SetAuditParams(c, map[string]any{"proposalId": id})
	v, err := h.ops.Reject(id, p.UserID)
	if err != nil {
		writeProposalError(c, err)
		return
	}
	auth.AuditRequest(c, "proposal.rejected", p.UserID, "proposalId", v.ID, "appId", v.AppID, "action", v.Action)
	c.JSON(consts.StatusOK, v)
}

// ExecuteProposalHertz handles POST /proposals/:proposal_id/execute (the creator token). The
// request writes the helper row proposal.execute.attempted before the action starts and ONE
// result row named after the action's event, with the proposal id.
func (h *ProposalsHandler) ExecuteProposalHertz(ctx context.Context, c *app.RequestContext) {
	id := c.Param("proposal_id")
	auth.SetAuditParams(c, map[string]any{"proposalId": id})
	res, err := h.ops.Execute(h.proposalCaller(c), id, ops.BeforeRun(func() {
		auth.AuditAttempt(c, "proposal.execute", "proposalId", id) // FR-018: before the action runs
	}))
	if err != nil {
		if res != nil && res.Proposal != nil { // the action ran and failed: the proposal records it
			appID := res.Proposal.AppID
			auth.AuditResult(c, res.Event, store.AuditFailed, res.Proposal.FailureCode, "appId", appID, "proposalId", id)
			writeActionError(c, err, res.Proposal.FailureCode)
			return
		}
		writeProposalError(c, err)
		return
	}
	r := res.Result
	attrs := append(append([]any{}, r.Attrs...), "proposalId", id)
	auth.AuditRequest(c, r.Event, "", attrs...)
	h.publish(c, r.Events...)
	if r.After != nil {
		r.After()
	}
	c.JSON(consts.StatusOK, map[string]any{"proposal": res.Proposal, "result": r.Body})
}

// RegisterProposalRoutesHertz mounts the proposal endpoints behind the auth middleware.
func RegisterProposalRoutesHertz(h *server.Hertz, handler *ProposalsHandler, authMW app.HandlerFunc) {
	api := h.Group("/admin/api/v1", authMW)
	api.GET("/proposals", handler.ListProposalsHertz)
	api.POST("/proposals", handler.CreateProposalHertz)
	api.GET("/proposals/:proposal_id", handler.GetProposalHertz)
	api.POST("/proposals/:proposal_id/approve", handler.ApproveProposalHertz)
	api.POST("/proposals/:proposal_id/reject", handler.RejectProposalHertz)
	api.POST("/proposals/:proposal_id/execute", handler.ExecuteProposalHertz)
}
