package admin

import (
	"context"
	"errors"
	"time"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/events"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
)

// AppEnvHandler serves the admin API for reading/writing an app's per-service
// environment variables. These are injected into the systemd unit generated
// for the app, so a deployed binary can read secrets like BOT_TOKEN from its
// environment.
//
// 003 E (FR-011..FR-013): every variable has a secret flag (store.EnvFlagsStore). A scoped
// API token never reads a secret value (value null + fingerprint), changes only some
// variables with PATCH, cannot drop or change a secret with PUT, and needs the owner's
// approval to change a secret. Sessions and legacy_full tokens keep the v1.18.0 behaviour
// (Q22); only a session can reveal one secret value, audited (Q14).
//
// The rules live in internal/ops (Env); this handler decodes the request, calls it and
// writes the answer, the audit row and the change event (003 R-ARCH1).
type AppEnvHandler struct {
	ops *ops.Env
	eventPublisher
}

func NewAppEnvHandler(apps *store.AppStore, env *store.AppEnvStore) *AppEnvHandler {
	return &AppEnvHandler{ops: ops.NewEnv(apps, env)}
}

// SetEnvFlags gives the handler the secret flags of the variables (003 FR-010). Without it
// the flag of every variable is the default from its name.
func (h *AppEnvHandler) SetEnvFlags(flags *store.EnvFlagsStore) { h.ops.SetFlags(flags) }

type envVarJSON struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func envVarsToJSON(vars []store.EnvVar) []envVarJSON {
	out := make([]envVarJSON, 0, len(vars))
	for _, v := range vars {
		out = append(out, envVarJSON{Name: v.Name, Value: v.Value})
	}
	return out
}

type appEnvRequest struct {
	EnvVars []envVarJSON `json:"envVars"`
}

// envFingerprint is the short public fingerprint of a secret value: sha256, first 12 hex.
func envFingerprint(v string) string { return ops.Fingerprint(v) }

func callerOf(c *app.RequestContext) ops.Caller {
	p, ok := auth.PrincipalFrom(c)
	return ops.Caller{Scoped: ok && p.IsScoped()}
}

// writeEnvError answers a failed ops.Env operation. loadMsg is the generic 500 text.
func writeEnvError(c *app.RequestContext, err error, loadMsg string) {
	var ve *ops.ValidationError
	switch {
	case errors.Is(err, ops.ErrNotFound):
		writeAdminAPIErrorHertz(c, consts.StatusNotFound, "App not found")
	case errors.Is(err, ops.ErrApprovalRequired):
		var ar *ops.ApprovalRequiredError
		errors.As(err, &ar)
		writeSecretApprovalRequired(c, ar)
	case errors.As(err, &ve):
		fields := make([]httpx.FieldError, 0, len(ve.Fields))
		for _, f := range ve.Fields {
			fields = append(fields, httpx.FieldError{Field: f.Field, Code: httpx.CodeValidationFailed, Message: f.Message})
		}
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed", fields...)
	default:
		logHandlerError(c, "env operation failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, loadMsg)
	}
}

// GetAppEnvHertz returns the app's environment variables (EnvVarView items).
func (h *AppEnvHandler) GetAppEnvHertz(ctx context.Context, c *app.RequestContext) {
	views, err := h.ops.List(c.Param("id"), callerOf(c))
	if err != nil {
		writeEnvError(c, err, "Failed to load environment variables")
		return
	}
	c.JSON(consts.StatusOK, map[string]any{"envVars": views})
}

// SaveAppEnvHertz replaces the app's environment variables. Names are
// validated; an empty list clears them. A scoped token may not drop or change a
// secret variable this way (R-E4): it uses PATCH, and a secret change needs approval.
func (h *AppEnvHandler) SaveAppEnvHertz(ctx context.Context, c *app.RequestContext) {
	if !requireAdminAPIJSONRequestHertz(c) {
		return
	}
	id := c.Param("id")
	// The app is checked before the body is read (v1.18.0 order).
	if err := h.ops.Exists(id); err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusNotFound, "App not found")
		return
	}

	var body appEnvRequest
	if !decodeAdminAPIJSONHertz(c, &body) {
		return
	}
	in := make([]ops.EnvVarInput, 0, len(body.EnvVars))
	for _, v := range body.EnvVars {
		in = append(in, ops.EnvVarInput{Name: v.Name, Value: v.Value})
	}

	caller := callerOf(c)
	res, err := h.ops.Replace(id, in, caller)
	if err != nil {
		var ve *ops.ValidationError
		if errors.As(err, &ve) && len(ve.Fields) > 0 && ve.Fields[0].Field == "" {
			msgs := make([]string, 0, len(ve.Fields))
			for _, f := range ve.Fields {
				msgs = append(msgs, f.Message)
			}
			writeAdminAPIValidationErrorHertz(c, msgs)
			return
		}
		writeEnvError(c, err, "Failed to save environment variables")
		return
	}
	// Other tabs learn only THAT the env changed, never names or values (FR-005).
	h.publish(c, events.AppConfigChanged(id, events.PartEnv, time.Now()))
	if caller.Scoped {
		// NC-38: the response of a scoped token never carries a secret value.
		c.JSON(consts.StatusOK, map[string]any{"status": "updated", "envVars": ops.Views(res.Vars, res.Flags, true)})
		return
	}
	c.JSON(consts.StatusOK, map[string]any{"status": "updated", "envVars": envVarsToJSON(res.Vars)})
}

// writeSecretApprovalRequired answers 403 approval_required with the proposal that would let the
// change through (contracts/proposals.md §5): the action and the variable name; the value is a
// placeholder, never what the caller sent.
func writeSecretApprovalRequired(c *app.RequestContext, ar *ops.ApprovalRequiredError) {
	extras := httpx.ErrorExtras{}
	if ar != nil {
		params := map[string]any{"name": ar.Name}
		if ar.Action == "env.secret_set" {
			params["value"] = "<new value>"
		}
		if ar.Mode != "" {
			params["mode"] = ar.Mode
		}
		extras.ProposeWith = auth.ProposeWith(ar.Action, c.Param("id"), params)
	}
	httpx.WriteErrorWith(c, consts.StatusForbidden, httpx.CodeApprovalRequired, "Changing a secret variable needs owner approval. Create a proposal.", extras)
}

// envPatchRequest is EnvPatchRequest (strict, R-B4).
type envPatchRequest struct {
	Set    map[string]string `json:"set"`
	Unset  []string          `json:"unset"`
	Secret map[string]bool   `json:"secret"`
}

// PatchAppEnvHertz handles PATCH /apps/:id/env {set, unset, secret} (FR-012): only the
// named variables change. ?dryRun=true answers the diff without saving. A scoped token
// that touches a secret variable (or lowers a secret flag) gets 403 approval_required
// (FR-013).
func (h *AppEnvHandler) PatchAppEnvHertz(ctx context.Context, c *app.RequestContext) {
	id := c.Param("id")
	// The app is checked before the body is read (v1.18.0 order).
	if err := h.ops.Exists(id); err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusNotFound, "App not found")
		return
	}
	var body envPatchRequest
	if err := httpx.DecodeStrict(c, &body); err != nil {
		httpx.WriteDecodeError(c, err)
		return
	}
	dry := string(c.Query("dryRun"))
	result, err := h.ops.Patch(id, ops.EnvPatch{Set: body.Set, Unset: body.Unset, Secret: body.Secret}, callerOf(c), dry == "true" || dry == "1")
	if err != nil {
		writeEnvError(c, err, "Failed to save environment variables")
		return
	}
	if dry != "true" && dry != "1" {
		h.publish(c, events.AppConfigChanged(id, events.PartEnv, time.Now()))
	}
	c.JSON(consts.StatusOK, result)
}

// RevealAppEnvSecretHertz handles POST /apps/:id/env/:name/reveal: the value of ONE secret
// variable, for a signed-in session only (the panel asks for an explicit confirmation
// first), audited as app.secret_revealed without the value (FR-011, Q14).
func (h *AppEnvHandler) RevealAppEnvSecretHertz(ctx context.Context, c *app.RequestContext) {
	p, ok := auth.PrincipalFrom(c)
	if !ok || p.Kind != auth.KindSession {
		writeError(c, consts.StatusForbidden, httpx.CodeForbidden, "Only a signed-in session can reveal a secret value")
		return
	}
	id, name := c.Param("id"), c.Param("name")
	value, err := h.ops.Reveal(id, name)
	switch {
	case errors.Is(err, ops.ErrNotFound):
		// An unknown app and an unknown or non-secret variable are told apart as before.
		if h.ops.Exists(id) != nil {
			writeAdminAPIErrorHertz(c, consts.StatusNotFound, "App not found")
			return
		}
		writeAdminAPIErrorHertz(c, consts.StatusNotFound, "Secret variable not found")
	case err != nil:
		writeEnvError(c, err, "Failed to load environment variables")
	default:
		auth.AuditRequest(c, auth.EventAppSecretRevealed, p.UserID, "appId", id, "name", name)
		c.JSON(consts.StatusOK, map[string]string{"name": name, "value": value})
	}
}

// RegisterAppEnvRoutesHertz registers the per-app env var routes. Must be
// registered before RegisterAdminAPIRoutesHertz, whose /admin/api/*path
// catch-all would otherwise shadow these specific routes.
func RegisterAppEnvRoutesHertz(h *server.Hertz, handler *AppEnvHandler, auth app.HandlerFunc) {
	api := h.Group("/admin/api/v1", auth)
	api.GET("/apps/:id/env", handler.GetAppEnvHertz)
	api.PUT("/apps/:id/env", handler.SaveAppEnvHertz)
	api.PATCH("/apps/:id/env", handler.PatchAppEnvHertz)
	api.POST("/apps/:id/env/:name/reveal", handler.RevealAppEnvSecretHertz)
}
