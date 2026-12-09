package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/ops"
)

// configApplyRequest is ConfigApplyRequest (strict: an unknown field is a mistake of the caller).
type configApplyRequest struct {
	EnvSet   map[string]string `json:"envSet"`
	EnvUnset []string          `json:"envUnset"`
	Args     *[]string         `json:"args"`
	Restart  *bool             `json:"restart"`
}

// SetConfigApply enables POST /apps/{id}/config/apply (003 K, FR-049).
func (h *AdminAPIHandler) SetConfigApply(s *ops.ConfigApply) { h.configApply = s }

// ApplyConfigHertz applies env and arguments atomically as a job with trigger=config; with
// dryRun=true it answers the diff and changes nothing. Idempotency-Key works as on a deploy.
func (h *AdminAPIHandler) ApplyConfigHertz(ctx context.Context, c *app.RequestContext) {
	if !requireAdminAPIJSONRequestHertz(c) {
		return
	}
	auth.SetAuditEvent(c, auth.EventConfigApplyRequested)
	dry, ok := parseDryRun(c)
	if !ok {
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed",
			httpx.FieldError{Field: "dryRun", Code: httpx.CodeValidationFailed, Message: "dryRun must be true or false"})
		return
	}
	if dry {
		h.applyConfig(ctx, c, true)
		return
	}
	key, ok := httpx.IdempotencyKey(c)
	if !ok {
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed",
			httpx.FieldError{Field: httpx.IdempotencyHeader, Code: httpx.CodeValidationFailed, Message: "Idempotency-Key must be 1-128 characters of A-Z a-z 0-9 . _ : -"})
		return
	}
	if key != "" && h.idem != nil {
		httpx.RunIdempotent(c, h.idem, idempotencyScope(c), key, "POST /admin/api/v1/apps/:id/config/apply",
			func(status int, code, msg string, retryable bool) {
				httpx.WriteErrorWith(c, status, code, msg, httpx.ErrorExtras{Retryable: &retryable})
			},
			func() { h.applyConfig(ctx, c, false) })
		return
	}
	h.applyConfig(ctx, c, false)
}

// parseDryRun reads ?dryRun=: absent or false = a real apply, true = the diff only.
func parseDryRun(c *app.RequestContext) (dry, ok bool) {
	switch strings.ToLower(string(c.Query("dryRun"))) {
	case "", "false":
		return false, true
	case "true":
		return true, true
	}
	return false, false
}

func (h *AdminAPIHandler) applyConfig(_ context.Context, c *app.RequestContext, dryRun bool) {
	if h.configApply == nil {
		writeAdminAPIErrorHertz(c, consts.StatusNotImplemented, "Config apply is not available")
		return
	}
	id := c.Param("id")
	if _, ok := h.getAppOr404(c, id); !ok {
		return
	}
	var body configApplyRequest
	dec := json.NewDecoder(bytes.NewReader(c.Request.Body()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeError(c, consts.StatusBadRequest, httpx.CodeInvalidJSON, "Invalid JSON body")
		return
	}
	res, err := h.configApply.Apply(id, ops.ConfigApplyRequest{EnvSet: body.EnvSet, EnvUnset: body.EnvUnset, Args: body.Args, Restart: body.Restart},
		callerOf(c), dryRun)
	if err != nil {
		switch {
		case errors.Is(err, ops.ErrApprovalRequired):
			var ar *ops.ApprovalRequiredError
			errors.As(err, &ar)
			writeSecretApprovalRequired(c, ar)
		case errors.Is(err, ops.ErrUnitUnmanaged):
			httpx.WriteErrorWith(c, consts.StatusConflict, httpx.CodeUnitUnmanaged,
				"A unit file that this tool did not generate already exists; refusing to overwrite it",
				httpx.ErrorExtras{Hint: unitUnmanagedHint})
		case errors.Is(err, ops.ErrRuntimeLoad):
			writeRuntimeLoadError(c, err)
		default:
			h.writeDeployError(c, err, "Cannot apply a config to a disabled app", "A config apply is already queued or running", "queue config apply failed", "Failed to queue the config apply")
		}
		return
	}
	if res.JobID == "" {
		// Dry run, or nothing to change: the diff, no job.
		c.JSON(consts.StatusOK, res.Change)
		return
	}
	// Names only: values never go to the audit trail.
	auth.AuditRequest(c, auth.EventConfigApplyRequested, "", "appId", id, "tag", res.Tag, "jobId", res.JobID,
		"envChanged", diffNames(res.Change), "argsChanged", res.Change.ArgsChanged)
	c.JSON(consts.StatusAccepted, map[string]string{
		"status":    "queued",
		"tag":       res.Tag,
		"jobId":     res.JobID,
		"statusUrl": adminJobURL(res.JobID),
		"waitUrl":   adminJobURL(res.JobID) + "/wait",
	})
}

func diffNames(ch ops.ConfigChange) string {
	names := make([]string, 0, len(ch.Diff))
	for _, d := range ch.Diff {
		names = append(names, d.Name)
	}
	return strings.Join(names, ",")
}
