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
)

// adminAPIRollbackRequest is the body of POST /apps/{id}/rollback (RollbackRequest).
type adminAPIRollbackRequest struct {
	Target string `json:"target"`
	Reason string `json:"reason"`
}

// SetRollback enables POST /apps/{id}/rollback (003 H, FR-044).
func (h *AdminAPIHandler) SetRollback(r *ops.Rollback) { h.rollback = r }

// RollbackAppHertz queues a rollback of the app to `previous` or to a release that ran before.
// Idempotency-Key works as on the manual deploy (003 FR-029a).
func (h *AdminAPIHandler) RollbackAppHertz(ctx context.Context, c *app.RequestContext) {
	if !requireAdminAPIJSONRequestHertz(c) {
		return
	}
	auth.SetAuditEvent(c, auth.EventRollbackRequested)
	key, ok := httpx.IdempotencyKey(c)
	if !ok {
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed",
			httpx.FieldError{Field: httpx.IdempotencyHeader, Code: httpx.CodeValidationFailed, Message: "Idempotency-Key must be 1-128 characters of A-Z a-z 0-9 . _ : -"})
		return
	}
	if key != "" && h.idem != nil {
		httpx.RunIdempotent(c, h.idem, idempotencyScope(c), key, "POST /admin/api/v1/apps/:id/rollback",
			func(status int, code, msg string, retryable bool) {
				httpx.WriteErrorWith(c, status, code, msg, httpx.ErrorExtras{Retryable: &retryable})
			},
			func() { h.rollbackApp(ctx, c) })
		return
	}
	h.rollbackApp(ctx, c)
}

func (h *AdminAPIHandler) rollbackApp(ctx context.Context, c *app.RequestContext) {
	if h.rollback == nil {
		writeAdminAPIErrorHertz(c, consts.StatusNotImplemented, "Rollback is not available")
		return
	}
	id := c.Param("id")
	if _, ok := h.getAppOr404(c, id); !ok {
		return
	}
	// Strict: {target, reason} only; an unknown field is a mistake of the caller.
	var body adminAPIRollbackRequest
	dec := json.NewDecoder(bytes.NewReader(c.Request.Body()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeError(c, consts.StatusBadRequest, httpx.CodeInvalidJSON, "Invalid JSON body")
		return
	}
	res, err := h.rollback.Run(ctx, id, body.Target, body.Reason)
	if err != nil {
		if errors.Is(err, ops.ErrRollbackTargetInvalid) {
			writeError(c, consts.StatusBadRequest, httpx.CodeRollbackTargetInvalid, "The target is not a release that ran successfully on this app")
			return
		}
		h.writeDeployError(c, err, "Cannot roll back a disabled app", "A rollback to this tag is already queued or running", "queue rollback failed", "Failed to queue rollback")
		return
	}
	auth.AuditRequest(c, auth.EventRollbackRequested, "", "appId", id, "tag", res.Tag, "jobId", res.JobID, "source", res.Source, "reason", body.Reason)
	c.JSON(consts.StatusAccepted, map[string]string{
		"status":    "queued",
		"tag":       res.Tag,
		"jobId":     res.JobID,
		"source":    res.Source,
		"statusUrl": adminJobURL(res.JobID),
		"waitUrl":   adminJobURL(res.JobID) + "/wait",
	})
}

