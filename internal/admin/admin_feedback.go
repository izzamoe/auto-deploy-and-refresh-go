package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// SetFeedback enables POST /feedback (003 G, FR-060); nil: 501.
func (h *AdminAPIHandler) SetFeedback(s *store.FeedbackStore) { h.feedback = s }

// SetDiagnose enables GET /apps/{id}/diagnose (003 G, FR-040); nil: 501.
func (h *AdminAPIHandler) SetDiagnose(d *ops.Diagnose) { h.diagnose = d }

type feedbackRequest struct {
	Text      string `json:"text"`
	RequestID string `json:"requestId"`
}

// SubmitFeedbackHertz leaves a note for the owner. Any valid credential may; a note is stored once
// per (token, requestId), redacted, and at most 10 an hour per token. The audit row carries the id of
// the note, never its text.
func (h *AdminAPIHandler) SubmitFeedbackHertz(ctx context.Context, c *app.RequestContext) {
	if !requireAdminAPIJSONRequestHertz(c) {
		return
	}
	auth.SetAuditEvent(c, auth.EventFeedbackSubmitted)
	if h.feedback == nil {
		writeAdminAPIErrorHertz(c, consts.StatusNotImplemented, "Feedback is not available")
		return
	}
	var body feedbackRequest
	dec := json.NewDecoder(bytes.NewReader(c.Request.Body()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeError(c, consts.StatusBadRequest, httpx.CodeInvalidJSON, "Invalid JSON body")
		return
	}
	p, _ := auth.PrincipalFrom(c)
	owner := p.TokenID
	if owner == "" {
		owner = "session:" + p.UserID // the owner in the dashboard
	}
	id, created, err := h.feedback.Submit(owner, body.RequestID, body.Text)
	switch {
	case errors.Is(err, store.ErrFeedbackInvalid):
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed",
			httpx.FieldError{Field: "text", Code: httpx.CodeValidationFailed, Message: "text is 1-4000 characters; requestId is 1-128 characters of A-Z a-z 0-9 . _ : -"})
		return
	case errors.Is(err, store.ErrFeedbackRateLimited):
		httpx.WriteErrorWith(c, consts.StatusTooManyRequests, httpx.CodeRateLimited, "Too much feedback from this credential; try again later", httpx.ErrorExtras{})
		return
	case err != nil:
		logHandlerError(c, "submit feedback failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to store the feedback")
		return
	}
	status := consts.StatusOK // a repeat of the same requestId
	if created {
		status = consts.StatusCreated
		auth.AuditRequest(c, auth.EventFeedbackSubmitted, "", "feedbackId", id)
	}
	c.JSON(status, map[string]any{"feedbackId": id})
}

// DiagnoseAppHertz explains a failed deploy of the app from the fixed failure-code table: the last
// failed one, or the one named by ?jobId. The log lines come back (untrustedLog) only to a caller
// that may read logs.
func (h *AdminAPIHandler) DiagnoseAppHertz(ctx context.Context, c *app.RequestContext) {
	if h.diagnose == nil {
		writeAdminAPIErrorHertz(c, consts.StatusNotImplemented, "Diagnosis is not available")
		return
	}
	id := c.Param("id")
	if _, ok := h.getAppOr404(c, id); !ok {
		return
	}
	p, hasPrincipal := auth.PrincipalFrom(c)
	req := ops.DiagnoseRequest{
		AppID:   id,
		WithLog: !hasPrincipal || !p.IsScoped() || p.HasScope(auth.ScopeLogsRead),
	}
	if jobID := string(c.Query("jobId")); jobID != "" {
		// A job of another app is as unknown as a job that does not exist.
		req.AppID, req.JobID = "", jobID
		req.Allowed = func(appID string) bool { return appID == id }
	}
	res, err := h.diagnose.Run(ctx, req)
	var ve *ops.ValidationError
	switch {
	case err == nil:
		c.JSON(consts.StatusOK, res)
	case errors.Is(err, ops.ErrNotFound):
		writeAdminAPIErrorHertz(c, consts.StatusNotFound, "Job not found")
	case errors.Is(err, ops.ErrNoFailedJob):
		writeAdminAPIErrorHertz(c, consts.StatusNotFound, "This app has no failed deploy")
	case errors.Is(err, ops.ErrJobNotFailed):
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed",
			httpx.FieldError{Field: "jobId", Code: httpx.CodeValidationFailed, Message: "that job did not fail"})
	case errors.As(err, &ve):
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed")
	default:
		logHandlerError(c, "diagnose failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to diagnose the deploy")
	}
}
