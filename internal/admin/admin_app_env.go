package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"time"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/events"
	"github.com/izzamoe/auto-deploy/internal/httpx"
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
type AppEnvHandler struct {
	apps  *store.AppStore
	env   *store.AppEnvStore
	flags *store.EnvFlagsStore
	eventPublisher
}

func NewAppEnvHandler(apps *store.AppStore, env *store.AppEnvStore) *AppEnvHandler {
	return &AppEnvHandler{apps: apps, env: env}
}

// SetEnvFlags gives the handler the secret flags of the variables (003 FR-010). Without it
// the flag of every variable is the default from its name.
func (h *AppEnvHandler) SetEnvFlags(flags *store.EnvFlagsStore) { h.flags = flags }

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

// envVarView is the contract schema EnvVarView (003): value is null for a secret variable
// when the caller is a scoped token.
type envVarView struct {
	Name        string  `json:"name"`
	Value       *string `json:"value"`
	Secret      bool    `json:"secret"`
	Set         bool    `json:"set"`
	Fingerprint string  `json:"fingerprint,omitempty"`
}

type appEnvRequest struct {
	EnvVars []envVarJSON `json:"envVars"`
}

// envFingerprint is the short public fingerprint of a secret value: sha256, first 12 hex.
func envFingerprint(v string) string {
	sum := sha256.Sum256([]byte(v))
	return "sha256:" + hex.EncodeToString(sum[:])[:12]
}

// resolveFlags returns the secret flag of each name.
func (h *AppEnvHandler) resolveFlags(appID string, names []string) (map[string]bool, error) {
	if h.flags == nil {
		out := make(map[string]bool, len(names))
		for _, n := range names {
			out[n] = store.DefaultEnvSecret(n)
		}
		return out, nil
	}
	return h.flags.Resolve(appID, names)
}

func envNames(vars []store.EnvVar) []string {
	out := make([]string, 0, len(vars))
	for _, v := range vars {
		out = append(out, v.Name)
	}
	return out
}

func envViews(vars []store.EnvVar, flags map[string]bool, maskSecrets bool) []envVarView {
	out := make([]envVarView, 0, len(vars))
	for _, v := range vars {
		val := v.Value
		view := envVarView{Name: v.Name, Value: &val, Secret: flags[v.Name], Set: v.Value != ""}
		if view.Secret {
			view.Fingerprint = envFingerprint(v.Value)
			if maskSecrets {
				view.Value = nil
			}
		}
		out = append(out, view)
	}
	return out
}

func scopedPrincipal(c *app.RequestContext) bool {
	p, ok := auth.PrincipalFrom(c)
	return ok && p.IsScoped()
}

// GetAppEnvHertz returns the app's environment variables (EnvVarView items).
func (h *AppEnvHandler) GetAppEnvHertz(ctx context.Context, c *app.RequestContext) {
	id := c.Param("id")
	if _, err := h.apps.Get(id); err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusNotFound, "App not found")
		return
	}
	vars, err := h.env.Get(id)
	if err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to load environment variables")
		return
	}
	flags, err := h.resolveFlags(id, envNames(vars))
	if err != nil {
		logHandlerError(c, "load env flags failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to load environment variables")
		return
	}
	c.JSON(consts.StatusOK, map[string]any{"envVars": envViews(vars, flags, scopedPrincipal(c))})
}

// SaveAppEnvHertz replaces the app's environment variables. Names are
// validated; an empty list clears them. A scoped token may not drop or change a
// secret variable this way (R-E4): it uses PATCH, and a secret change needs approval.
func (h *AppEnvHandler) SaveAppEnvHertz(ctx context.Context, c *app.RequestContext) {
	if !requireAdminAPIJSONRequestHertz(c) {
		return
	}
	id := c.Param("id")
	if _, err := h.apps.Get(id); err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusNotFound, "App not found")
		return
	}

	var body appEnvRequest
	if !decodeAdminAPIJSONHertz(c, &body) {
		return
	}

	vars := make([]store.EnvVar, 0, len(body.EnvVars))
	var errs []string
	seen := make(map[string]bool)
	for _, v := range body.EnvVars {
		if v.Name == "" {
			continue // skip blank rows the UI may submit
		}
		if err := store.ValidateEnvVarName(v.Name); err != nil {
			errs = append(errs, err.Error())
			continue
		}
		if seen[v.Name] {
			errs = append(errs, "duplicate env var name: "+v.Name)
			continue
		}
		seen[v.Name] = true
		vars = append(vars, store.EnvVar{Name: v.Name, Value: v.Value})
	}
	if len(errs) > 0 {
		writeAdminAPIValidationErrorHertz(c, errs)
		return
	}

	scoped := scopedPrincipal(c)
	current, err := h.env.Get(id)
	if err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to load environment variables")
		return
	}
	flags, err := h.resolveFlags(id, append(envNames(current), envNames(vars)...))
	if err != nil {
		logHandlerError(c, "load env flags failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to save environment variables")
		return
	}
	if scoped {
		next := make(map[string]string, len(vars))
		for _, v := range vars {
			next[v.Name] = v.Value
		}
		for _, v := range current {
			if _, kept := next[v.Name]; flags[v.Name] && !kept {
				writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed", httpx.FieldError{
					Field: "envVars", Code: httpx.CodeValidationFailed,
					Message: "This would remove the secret variable " + v.Name + "; an API token changes only some variables with PATCH /admin/api/v1/apps/{appId}/env",
				})
				return
			}
		}
		old := make(map[string]string, len(current))
		for _, v := range current {
			old[v.Name] = v.Value
		}
		for _, v := range vars {
			if prev, existed := old[v.Name]; flags[v.Name] && (!existed || prev != v.Value) {
				writeSecretApprovalRequired(c)
				return
			}
		}
	}

	if err := h.env.Set(id, vars); err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to save environment variables")
		return
	}
	h.ensureFlags(c, id, envNames(vars))
	// Other tabs learn only THAT the env changed, never names or values (FR-005).
	h.publish(c, events.AppConfigChanged(id, events.PartEnv, time.Now()))
	if scoped {
		// NC-38: the response of a scoped token never carries a secret value.
		c.JSON(consts.StatusOK, map[string]any{"status": "updated", "envVars": envViews(vars, flags, true)})
		return
	}
	c.JSON(consts.StatusOK, map[string]any{"status": "updated", "envVars": envVarsToJSON(vars)})
}

func (h *AppEnvHandler) ensureFlags(c *app.RequestContext, appID string, names []string) {
	if h.flags == nil {
		return
	}
	if err := h.flags.Ensure(appID, names); err != nil {
		logHandlerError(c, "persist env flags failed", err)
	}
}

func writeSecretApprovalRequired(c *app.RequestContext) {
	// proposeWith is filled when the proposal endpoint exists (phase 2, T075).
	writeError(c, consts.StatusForbidden, httpx.CodeApprovalRequired, "Changing a secret variable needs the owner's approval")
}

// envPatchRequest is EnvPatchRequest (strict, R-B4).
type envPatchRequest struct {
	Set    map[string]string `json:"set"`
	Unset  []string          `json:"unset"`
	Secret map[string]bool   `json:"secret"`
}

type envDiffEntry struct {
	Name   string `json:"name"`
	Change string `json:"change"`
	Secret bool   `json:"secret"`
}

// configChangeResult is ConfigChangeResult (003): the env vars changed; the unit must be
// applied and the service restarted for the app to see them.
type configChangeResult struct {
	Diff              []envDiffEntry `json:"diff"`
	RequiresUnitApply bool           `json:"requiresUnitApply"`
	RequiresRestart   bool           `json:"requiresRestart"`
}

// PatchAppEnvHertz handles PATCH /apps/:id/env {set, unset, secret} (FR-012): only the
// named variables change. ?dryRun=true answers the diff without saving. A scoped token
// that touches a secret variable (or lowers a secret flag) gets 403 approval_required
// (FR-013).
func (h *AppEnvHandler) PatchAppEnvHertz(ctx context.Context, c *app.RequestContext) {
	id := c.Param("id")
	if _, err := h.apps.Get(id); err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusNotFound, "App not found")
		return
	}
	var body envPatchRequest
	if err := httpx.DecodeStrict(c, &body); err != nil {
		httpx.WriteDecodeError(c, err)
		return
	}
	var fieldErrs []httpx.FieldError
	names := map[string]bool{}
	check := func(field, name string) {
		if err := store.ValidateEnvVarName(name); err != nil {
			fieldErrs = append(fieldErrs, httpx.FieldError{Field: field, Code: httpx.CodeValidationFailed, Message: err.Error()})
			return
		}
		names[name] = true
	}
	for n := range body.Set {
		check("set", n)
	}
	for _, n := range body.Unset {
		check("unset", n)
		if _, both := body.Set[n]; both {
			fieldErrs = append(fieldErrs, httpx.FieldError{Field: "unset", Code: httpx.CodeValidationFailed, Message: "A variable cannot be set and unset at once: " + n})
		}
	}
	for n := range body.Secret {
		check("secret", n)
	}
	if len(names) == 0 && len(fieldErrs) == 0 {
		fieldErrs = append(fieldErrs, httpx.FieldError{Code: httpx.CodeValidationFailed, Message: "Nothing to change: give set, unset or secret"})
	}
	if len(fieldErrs) > 0 {
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed", fieldErrs...)
		return
	}

	current, err := h.env.Get(id)
	if err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to load environment variables")
		return
	}
	all := envNames(current)
	for n := range names {
		all = append(all, n)
	}
	flags, err := h.resolveFlags(id, all)
	if err != nil {
		logHandlerError(c, "load env flags failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to load environment variables")
		return
	}
	if scopedPrincipal(c) {
		for n := range body.Set {
			if flags[n] || body.Secret[n] {
				writeSecretApprovalRequired(c)
				return
			}
		}
		for _, n := range body.Unset {
			if flags[n] {
				writeSecretApprovalRequired(c)
				return
			}
		}
		for n, secret := range body.Secret {
			if flags[n] && !secret {
				writeSecretApprovalRequired(c)
				return
			}
		}
	}
	for n, secret := range body.Secret {
		flags[n] = secret
	}

	// The new list keeps the order of the current one; new variables go last, by name.
	remove := map[string]bool{}
	for _, n := range body.Unset {
		remove[n] = true
	}
	var result configChangeResult
	next := make([]store.EnvVar, 0, len(current)+len(body.Set))
	present := map[string]bool{}
	for _, v := range current {
		present[v.Name] = true
		switch {
		case remove[v.Name]:
			result.Diff = append(result.Diff, envDiffEntry{Name: v.Name, Change: "remove", Secret: flags[v.Name]})
			continue
		case body.Set[v.Name] != v.Value && hasKey(body.Set, v.Name):
			result.Diff = append(result.Diff, envDiffEntry{Name: v.Name, Change: "update", Secret: flags[v.Name]})
			v.Value = body.Set[v.Name]
		}
		next = append(next, v)
	}
	added := make([]string, 0)
	for n := range body.Set {
		if !present[n] {
			added = append(added, n)
		}
	}
	sort.Strings(added)
	for _, n := range added {
		result.Diff = append(result.Diff, envDiffEntry{Name: n, Change: "add", Secret: flags[n]})
		next = append(next, store.EnvVar{Name: n, Value: body.Set[n]})
	}
	if result.Diff == nil {
		result.Diff = []envDiffEntry{}
	}
	result.RequiresUnitApply = len(result.Diff) > 0
	result.RequiresRestart = len(result.Diff) > 0
	if dry := string(c.Query("dryRun")); dry == "true" || dry == "1" {
		c.JSON(consts.StatusOK, result)
		return
	}

	if len(result.Diff) > 0 {
		if err := h.env.Set(id, next); err != nil {
			writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to save environment variables")
			return
		}
	}
	h.ensureFlags(c, id, added)
	if h.flags != nil {
		for n, secret := range body.Secret {
			if err := h.flags.Set(id, n, secret); err != nil {
				logHandlerError(c, "save env flag failed", err)
				writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to save environment variables")
				return
			}
		}
	}
	h.publish(c, events.AppConfigChanged(id, events.PartEnv, time.Now()))
	c.JSON(consts.StatusOK, result)
}

func hasKey(m map[string]string, k string) bool {
	_, ok := m[k]
	return ok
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
	if _, err := h.apps.Get(id); err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusNotFound, "App not found")
		return
	}
	vars, err := h.env.Get(id)
	if err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to load environment variables")
		return
	}
	flags, err := h.resolveFlags(id, []string{name})
	if err != nil {
		logHandlerError(c, "load env flags failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to load environment variables")
		return
	}
	for _, v := range vars {
		if v.Name == name && flags[name] {
			auth.AuditRequest(c, auth.EventAppSecretRevealed, p.UserID, "appId", id, "name", name)
			c.JSON(consts.StatusOK, map[string]string{"name": name, "value": v.Value})
			return
		}
	}
	writeAdminAPIErrorHertz(c, consts.StatusNotFound, "Secret variable not found")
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
