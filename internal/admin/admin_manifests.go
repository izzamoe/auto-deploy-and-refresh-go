package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// Manifests over REST (003 L, FR-055, contracts/mcp-tools.md §4.12): POST /manifests/plan reads an
// auto-deploy.yaml and shows what applying it would change; POST /manifests/apply applies a plan.
// The rules live in internal/ops (Manifests); this handler decodes, maps the errors to the
// contract codes and writes the audit row. A plan that fails reuses the proposal codes of the
// same situations: proposal_stale (the state changed), proposal_expired (30 minutes passed) and
// proposal_already_executed (a plan applies once).

// ManifestsHandler serves the manifest endpoints.
type ManifestsHandler struct {
	ops *ops.Manifests
	api *AdminAPIHandler // announces the app after a change
	eventPublisher
}

// NewManifestsHandler builds the handler; api may be nil (no app event is published).
func NewManifestsHandler(m *ops.Manifests, api *AdminAPIHandler) *ManifestsHandler {
	return &ManifestsHandler{ops: m, api: api}
}

// StartSweeper deletes the plans that expired long ago, every interval until ctx ends.
func (h *ManifestsHandler) StartSweeper(ctx context.Context, interval time.Duration) {
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if _, err := h.ops.Sweep(); err != nil {
					slog.Error("manifest plan sweep failed", "err", err)
				}
			}
		}
	}()
}

func manifestCaller(c *app.RequestContext) ops.Caller {
	p, ok := auth.PrincipalFrom(c)
	if !ok {
		return ops.Caller{}
	}
	caller := ops.Caller{Scoped: p.IsScoped(), BaseURL: requestOrigin(c, nil)}
	if p.Kind == auth.KindToken {
		caller.TokenID, caller.TokenName = p.TokenID, p.TokenName
		caller.Scopes, caller.AppIDs = p.Scopes, p.AppIDs
	}
	return caller
}

func (h *ManifestsHandler) unavailable(c *app.RequestContext) bool {
	if h == nil || h.ops == nil {
		writeError(c, consts.StatusServiceUnavailable, httpx.CodeInternalError, "Manifests are not available on this server")
		return true
	}
	return false
}

func writeManifestError(c *app.RequestContext, err error) {
	var ve *ops.ValidationError
	switch {
	case errors.Is(err, ops.ErrNotFound), errors.Is(err, store.ErrManifestPlanNotFound):
		writeError(c, consts.StatusNotFound, httpx.CodeNotFound, "Not found")
	case errors.Is(err, store.ErrManifestPlanExpired):
		writeError(c, consts.StatusGone, httpx.CodeProposalExpired, "The plan expired; plan the manifest again")
	case errors.Is(err, store.ErrManifestPlanApplied):
		writeError(c, consts.StatusConflict, httpx.CodeProposalAlreadyExecuted, "The plan was already applied")
	case errors.Is(err, ops.ErrManifestPlanStale):
		writeError(c, consts.StatusConflict, httpx.CodeProposalStale, "The app changed after the plan was made; plan the manifest again")
	case errors.Is(err, ops.ErrInsufficientScope):
		httpx.WriteErrorWith(c, consts.StatusForbidden, httpx.CodeInsufficientScope, "The API token does not have the scope this needs",
			httpx.ErrorExtras{RequiredScopes: []string{auth.ScopeConfigWrite}, Hint: "Applying needs config:write; the sensitive part of a plan also needs the dangerous scope to be proposed."})
	case errors.Is(err, ops.ErrUnsupportedAction):
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed",
			httpx.FieldError{Code: httpx.CodeValidationFailed, Message: "this plan needs a proposal action that this server does not offer"})
	case errors.As(err, &ve):
		fields := make([]httpx.FieldError, 0, len(ve.Fields))
		for _, f := range ve.Fields {
			fields = append(fields, httpx.FieldError{Field: f.Field, Code: httpx.CodeValidationFailed, Message: f.Message})
		}
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed", fields...)
	default:
		logHandlerError(c, "manifest operation failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Internal error")
	}
}

type manifestPlanRequest struct {
	Manifest string `json:"manifest"`
}

// PlanManifestHertz handles POST /manifests/plan.
func (h *ManifestsHandler) PlanManifestHertz(ctx context.Context, c *app.RequestContext) {
	if h.unavailable(c) || !requireAdminAPIJSONRequestHertz(c) {
		return
	}
	var body manifestPlanRequest
	if err := httpx.DecodeStrict(c, &body); err != nil {
		httpx.WriteDecodeError(c, err)
		return
	}
	if strings.TrimSpace(body.Manifest) == "" {
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed",
			httpx.FieldError{Field: "manifest", Code: httpx.CodeValidationFailed, Message: "manifest is required"})
		return
	}
	v, err := h.ops.Plan(manifestCaller(c), body.Manifest)
	if err != nil {
		writeManifestError(c, err)
		return
	}
	if v.Invalid() {
		fields := make([]httpx.FieldError, 0, len(v.Errors))
		for _, e := range v.Errors {
			fields = append(fields, httpx.FieldError{Field: e.Field, Code: e.Code, Message: e.Message})
		}
		writeError(c, consts.StatusBadRequest, v.ErrorCode(), "The manifest is invalid", fields...)
		return
	}
	auth.AuditRequest(c, "manifest.planned", "", "appId", v.AppID, "planId", v.PlanID, "changes", len(v.Changes))
	c.JSON(consts.StatusOK, v)
}

type manifestApplyRequest struct {
	PlanID string `json:"planId"`
}

// ApplyManifestHertz handles POST /manifests/apply.
func (h *ManifestsHandler) ApplyManifestHertz(ctx context.Context, c *app.RequestContext) {
	if h.unavailable(c) || !requireAdminAPIJSONRequestHertz(c) {
		return
	}
	var body manifestApplyRequest
	if err := httpx.DecodeStrict(c, &body); err != nil {
		httpx.WriteDecodeError(c, err)
		return
	}
	if body.PlanID == "" {
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed",
			httpx.FieldError{Field: "planId", Code: httpx.CodeValidationFailed, Message: "planId is required"})
		return
	}
	auth.SetAuditParams(c, map[string]any{"planId": body.PlanID})
	res, err := h.ops.Apply(manifestCaller(c), body.PlanID)
	if err != nil {
		writeManifestError(c, err)
		return
	}
	auth.AuditRequest(c, "manifest.applied", "", "appId", res.AppID, "planId", body.PlanID,
		"applied", strings.Join(res.Applied, ","), "proposals", strings.Join(res.Proposals, ","))
	if h.api != nil && res.AppID != "" && len(res.Applied) > 0 {
		if a, err := h.api.store.Get(res.AppID); err == nil && a != nil {
			h.publish(c, h.api.upsertedEvents(*a)...)
		}
	}
	c.JSON(consts.StatusOK, res)
}

// RegisterManifestRoutesHertz mounts the manifest endpoints behind the auth middleware.
func RegisterManifestRoutesHertz(h *server.Hertz, handler *ManifestsHandler, authMW app.HandlerFunc) {
	api := h.Group("/admin/api/v1", authMW)
	api.POST("/manifests/plan", handler.PlanManifestHertz)
	api.POST("/manifests/apply", handler.ApplyManifestHertz)
}

// ---- manifest.apply_sensitive -----------------------------------------------------------------

// NewManifestSensitiveAction builds the proposal action that applies the sensitive part of a manifest
// plan to an app once the owner approved it (contracts/proposals.md §1). It is the same change
// app.update_sensitive makes, from the fields of a manifest.
func NewManifestSensitiveAction(api *AdminAPIHandler, m *ops.Manifests) ops.Action {
	return &manifestSensitiveAction{h: api, m: m}
}

type manifestSensitiveAction struct {
	h *AdminAPIHandler
	m *ops.Manifests
}

type manifestSensitiveParams struct {
	Changes map[string]json.RawMessage `json:"changes"`
}

func (a *manifestSensitiveAction) Name() string        { return ops.ManifestSensitiveAction }
func (a *manifestSensitiveAction) ResultEvent() string { return auth.EventAppUpdated }

// decode turns the changes into typed values: the string fields as strings, hardening as a bool.
func decodeSensitive(raw map[string]json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 {
		return nil, paramsInvalid("give at least one change")
	}
	out := make(map[string]any, len(raw))
	for path, v := range raw {
		if !ops.SensitivePath(path) {
			return nil, paramsInvalid(path + " is not a sensitive manifest field")
		}
		if path == "app.hardening" {
			var b bool
			if err := json.Unmarshal(v, &b); err != nil {
				return nil, paramsInvalid(path + " must be true or false")
			}
			out[path] = b
			continue
		}
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return nil, paramsInvalid(path + " must be a string")
		}
		out[path] = s
	}
	return out, nil
}

// asUpdate maps the manifest fields onto the fields of app.update_sensitive.
func asUpdate(ch map[string]any) appUpdateParams {
	var p appUpdateParams
	for path, v := range ch {
		switch path {
		case "app.serviceName":
			p.ServiceName = str(v.(string))
		case "app.binaryPath":
			p.BinaryPath = str(v.(string))
		case "app.githubRepo":
			p.GithubRepo = str(v.(string))
		case "app.provider":
			p.Provider = str(v.(string))
		case "app.artifactName":
			p.ArtifactName = str(v.(string))
		case "app.runAsUser":
			p.RunAsUser = str(v.(string))
		case "app.hardening":
			b := v.(bool)
			p.Hardening = &b
		}
	}
	return p
}

func (a *manifestSensitiveAction) Prepare(in ops.PrepareInput) (*ops.Prepared, error) {
	if err := needApp(in.AppID); err != nil {
		return nil, err
	}
	var p manifestSensitiveParams
	if err := strictParams(in.Params, &p); err != nil {
		return nil, err
	}
	changes, err := decodeSensitive(p.Changes)
	if err != nil {
		return nil, err
	}
	cur, err := a.h.store.Get(in.AppID)
	if err != nil || cur == nil {
		return nil, ops.ErrNotFound
	}
	upd := asUpdate(changes)
	body := upd.merged(cur)
	errs := validateAdminAPIAppRequest(body, false, body.Provider)
	errs = append(errs, validateAdminAPIAppSettings(body, body.Provider)...)
	if len(errs) > 0 {
		return nil, fieldErrors(errs)
	}
	params := map[string]any{"changes": changes}
	pr := &ops.Prepared{Params: params, Class: upd.classOf(cur)}
	pr.Summary, pr.Diff = a.Describe(in.AppID, params)
	return pr, nil
}

func (a *manifestSensitiveAction) Describe(appID string, params map[string]any) (string, []ops.DiffField) {
	changes, _ := params["changes"].(map[string]any)
	cur, err := a.h.store.Get(appID)
	if err != nil || cur == nil {
		return "Apply a manifest change", diffOfParams(changes)
	}
	before := map[string]string{"app.serviceName": cur.ServiceName, "app.binaryPath": cur.BinaryPath, "app.githubRepo": cur.GithubRepo,
		"app.provider":     store.NormalizeProvider(cur.Provider),
		"app.artifactName": cur.ArtifactName, "app.runAsUser": cur.RunAsUser, "app.hardening": fmt.Sprint(cur.Hardening)}
	keys := make([]string, 0, len(changes))
	for k := range changes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	diff := make([]ops.DiffField, 0, len(keys))
	for _, k := range keys {
		from := before[k]
		diff = append(diff, ops.DiffField{Field: k, From: &from, To: str(fmt.Sprint(changes[k]))})
	}
	return "Apply a manifest to the app " + cur.Name, diff
}

func (a *manifestSensitiveAction) Fingerprint(appID string, _ map[string]any) (string, error) {
	fp, err := a.m.StateFingerprint(appID)
	if err != nil {
		return "app-missing", nil
	}
	return fp, nil
}

func (a *manifestSensitiveAction) Run(in ops.RunInput) (*ops.ActionResult, error) {
	changes, _ := in.Params["changes"].(map[string]any)
	cur, err := a.h.store.Get(in.AppID)
	if err != nil || cur == nil {
		return nil, &actionError{"not_found", ops.ErrNotFound}
	}
	if err := a.m.ApplySensitive(in.AppID, changes); err != nil {
		var ve *ops.ValidationError
		switch {
		case errors.Is(err, ops.ErrNotFound):
			return nil, &actionError{"not_found", err}
		case errors.As(err, &ve), errors.Is(err, store.ErrInvalidAppInput):
			return nil, &actionError{"validation_failed", err}
		case errors.Is(err, store.ErrDuplicateApp):
			return nil, &actionError{"duplicate", err}
		}
		return nil, err
	}
	updated, err := a.h.store.Get(in.AppID)
	if err != nil || updated == nil {
		return nil, fmt.Errorf("load updated app: %w", err)
	}
	return &ops.ActionResult{
		Event:  auth.EventAppUpdated,
		Attrs:  []any{"appId", in.AppID, "fields", changedAppFields(cur, updated)},
		Body:   map[string]any{"status": "updated", "app": appResponse(*updated)},
		Stored: map[string]any{"appId": in.AppID, "fields": changedAppFields(cur, updated)},
		Events: a.h.upsertedEvents(*updated),
	}, nil
}
