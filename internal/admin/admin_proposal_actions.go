package admin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/events"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// The dangerous actions a token can propose (003 F, contracts/proposals.md §1). Each one is an
// ops.Action: it validates its params strictly, names the state it acts on (the fingerprint
// the approval is bound to), renders the diff the owner reviews and runs the same change the
// direct route runs for a session. They live here, next to the handlers, because they reuse
// the validators and stores of those handlers.

// ProposalActionDeps are the handlers whose changes the actions run. An action whose handler
// is nil is not offered (a proposal for it is refused as an unsupported action).
type ProposalActionDeps struct {
	API      *AdminAPIHandler
	Env      *AppEnvHandler
	Unit     *ServiceUnitAdminHandler
	GitHub   *GitHubConfigHandler
	GitLab   *GitLabConfigHandler // gitlab.config (PR #4 settings, same class as github.config)
	Telegram *TelegramConfigHandler
	Register *ops.Register // app.register (003 M)
}

// NewProposalActions builds the actions for the given handlers.
func NewProposalActions(d ProposalActionDeps) []ops.Action {
	var out []ops.Action
	if d.API != nil {
		out = append(out, &appCreateAction{d.API}, &appDeleteAction{d.API}, &appUpdateAction{d.API}, &rotateSecretAction{d.API})
	}
	if d.Register != nil && d.API != nil {
		out = append(out, &appRegisterAction{d.API, d.Register})
	}
	if d.Env != nil && d.API != nil { // the env fingerprint also covers the app row
		out = append(out, &envSecretSetAction{d.Env, d.API.store}, &envSecretUnsetAction{d.Env, d.API.store})
	}
	if d.Unit != nil {
		out = append(out, &unitApplyAction{d.Unit}, &serviceStopAction{d.Unit})
	}
	if d.GitHub != nil {
		out = append(out, &githubConfigAction{d.GitHub})
	}
	if d.GitLab != nil {
		out = append(out, &gitlabConfigAction{d.GitLab})
	}
	if d.Telegram != nil {
		out = append(out, &telegramConfigAction{d.Telegram})
	}
	return out
}

// actionError carries the failure code the proposal records.
type actionError struct {
	code string
	err  error
}

func (e *actionError) Error() string       { return e.err.Error() }
func (e *actionError) Unwrap() error       { return e.err }
func (e *actionError) FailureCode() string { return e.code }

// strictParams decodes the params object of a proposal: unknown fields and trailing data are
// refused; an absent or null object is empty.
func strictParams(raw json.RawMessage, dst any) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return paramsInvalid(err.Error())
	}
	if dec.More() {
		return paramsInvalid("unexpected data after the params object")
	}
	return nil
}

func paramsInvalid(msg string) error {
	return &ops.ValidationError{Fields: []ops.FieldError{{Field: "params", Message: msg}}}
}

func fieldErrors(errs []httpx.FieldError) error {
	fields := make([]ops.FieldError, 0, len(errs))
	for _, e := range errs {
		f := e.Field
		if f != "" {
			f = "params." + f
		}
		fields = append(fields, ops.FieldError{Field: f, Message: e.Message})
	}
	return &ops.ValidationError{Fields: fields}
}

func needApp(appID string) error {
	if appID == "" {
		return &ops.ValidationError{Fields: []ops.FieldError{{Field: "appId", Message: "this action needs an appId"}}}
	}
	return nil
}

func noApp(appID string) error {
	if appID != "" {
		return &ops.ValidationError{Fields: []ops.FieldError{{Field: "appId", Message: "this action is not about one app; leave appId out"}}}
	}
	return nil
}

func hashParts(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// appFingerprint covers the app row, including updated_at: any change of the app after the
// approval makes the proposal stale.
func appFingerprint(a *store.App) string {
	return hashParts(a.ID, a.Name, a.WebhookSecretHash, a.BinaryPath, a.ServiceName, a.GithubRepo, a.ArtifactName,
		strconv.FormatBool(a.Enabled), a.RunAsUser, strconv.FormatBool(a.Hardening), a.HealthURL, strconv.FormatBool(a.RequireDigest),
		strconv.FormatInt(a.UpdatedAt.UnixNano(), 10))
}

func appStateFingerprint(apps *store.AppStore, appID string) string {
	a, err := apps.Get(appID)
	if err != nil || a == nil {
		return "app-missing"
	}
	return appFingerprint(a)
}

func str(s string) *string { return &s }

// paramsMap turns a params struct into the canonical params object (omitempty fields drop out).
func paramsMap(v any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// upsertedEvents announces the app after a change, like publishAppUpserted but returned for the
// proposal handler to publish.
func (h *AdminAPIHandler) upsertedEvents(a store.App, more ...events.Event) []events.Event {
	row := appResponse(a)
	if list, err := h.store.ListWithLastDeploy(); err == nil {
		for i := range list {
			if list[i].ID == a.ID {
				list[i].LiveProgress = nil
				row = appWithLastDeployResponse(list[i])
				row.LiveProgress = nil
				break
			}
		}
	}
	return append([]events.Event{events.AppUpserted(a.ID, row)}, more...)
}

// ---- app.create -------------------------------------------------------------------------

type appCreateAction struct{ h *AdminAPIHandler }

type appCreateParams struct {
	Name          string   `json:"name"`
	BinaryPath    string   `json:"binaryPath"`
	ServiceName   string   `json:"serviceName"`
	GithubRepo    string   `json:"githubRepo"`
	ArtifactName  string   `json:"artifactName,omitempty"`
	RunAsUser     *string  `json:"runAsUser,omitempty"`
	Hardening     *bool    `json:"hardening,omitempty"`
	HealthURL     *string  `json:"healthUrl,omitempty"`
	RequireDigest *bool    `json:"requireDigest,omitempty"`
	Args          []string `json:"args,omitempty"`
	// Provider is the release provider (PR #4): github (default) or gitlab.
	Provider string `json:"provider,omitempty"`
}

func (a *appCreateAction) Name() string        { return "app.create" }
func (a *appCreateAction) ResultEvent() string { return auth.EventAppCreated }

func (p appCreateParams) request() adminAPIAppRequest {
	return adminAPIAppRequest{Name: p.Name, BinaryPath: p.BinaryPath, ServiceName: p.ServiceName, GithubRepo: p.GithubRepo,
		ArtifactName: p.ArtifactName, RunAsUser: p.RunAsUser, Hardening: p.Hardening, HealthURL: p.HealthURL,
		RequireDigest: p.RequireDigest, Args: p.Args, Provider: p.Provider}
}

func (a *appCreateAction) Prepare(in ops.PrepareInput) (*ops.Prepared, error) {
	if err := noApp(in.AppID); err != nil {
		return nil, err
	}
	var p appCreateParams
	if err := strictParams(in.Params, &p); err != nil {
		return nil, err
	}
	body := p.request()
	provider := store.NormalizeProvider(p.Provider)
	errs := validateAdminAPIAppRequest(body, false, provider)
	errs = append(errs, validateAdminAPIAppConfig(body)...)
	errs = append(errs, validateAdminAPIAppSettings(body, provider)...)
	if len(errs) > 0 {
		return nil, fieldErrors(errs)
	}
	params, err := paramsMap(p)
	if err != nil {
		return nil, err
	}
	pr := &ops.Prepared{Params: params, Class: store.ProposalClassHighest}
	pr.Summary, pr.Diff = a.Describe("", params)
	return pr, nil
}

func (a *appCreateAction) Describe(_ string, params map[string]any) (string, []ops.DiffField) {
	return "Create the app " + fmt.Sprint(params["name"]), diffOfParams(params)
}

// Fingerprint covers the names an app must not collide with (name, service name, binary path),
// so a collision that appeared after the approval makes the proposal stale.
func (a *appCreateAction) Fingerprint(_ string, _ map[string]any) (string, error) {
	return appNamesFingerprint(a.h.store)
}

// appNamesFingerprint is the fingerprint of the names a new app must not collide with.
func appNamesFingerprint(apps *store.AppStore) (string, error) {
	list, err := apps.List()
	if err != nil {
		return "", err
	}
	rows := make([]string, 0, len(list))
	for _, x := range list {
		rows = append(rows, x.Name+"|"+x.ServiceName+"|"+x.BinaryPath)
	}
	sort.Strings(rows)
	return hashParts(rows...), nil
}

func (a *appCreateAction) Run(in ops.RunInput) (*ops.ActionResult, error) {
	raw, err := json.Marshal(in.Params)
	if err != nil {
		return nil, err
	}
	var p appCreateParams
	if err := strictParams(raw, &p); err != nil {
		return nil, err
	}
	body := p.request()
	secret, err := store.GenerateWebhookSecret()
	if err != nil {
		return nil, err
	}
	created, err := a.h.store.CreateWithConfig(store.CreateAppInput{
		Name: body.Name, Secret: secret, BinaryPath: body.BinaryPath, ServiceName: body.ServiceName,
		GithubRepo: body.GithubRepo, ArtifactName: body.ArtifactName, Args: body.Args,
		Settings: createSettings(body, store.NormalizeProvider(p.Provider)), Provider: store.NormalizeProvider(p.Provider),
	})
	switch {
	case errors.Is(err, store.ErrInvalidAppInput), errors.Is(err, store.ErrInvalidAppConfig):
		return nil, &actionError{"validation_failed", err}
	case errors.Is(err, store.ErrDuplicateApp):
		return nil, &actionError{"duplicate", err}
	case err != nil:
		return nil, err
	}
	return &ops.ActionResult{
		Event:  auth.EventAppCreated,
		Attrs:  []any{"appId", created.ID, "name", created.Name, "serviceName", created.ServiceName},
		Body:   map[string]any{"status": "created", "app": appResponse(*created), "webhookSecret": secret, "secretShownOnce": true},
		Stored: map[string]any{"appId": created.ID, "name": created.Name},
		Events: a.h.upsertedEvents(*created, events.StatsChanged(events.ReasonApp)),
	}, nil
}

// ---- app.delete -------------------------------------------------------------------------

type appDeleteAction struct{ h *AdminAPIHandler }

type appDeleteParams struct {
	RemoveUnitFile bool `json:"removeUnitFile,omitempty"`
}

func (a *appDeleteAction) Name() string        { return "app.delete" }
func (a *appDeleteAction) ResultEvent() string { return auth.EventAppDeleted }

func (a *appDeleteAction) Prepare(in ops.PrepareInput) (*ops.Prepared, error) {
	if err := needApp(in.AppID); err != nil {
		return nil, err
	}
	var p appDeleteParams
	if err := strictParams(in.Params, &p); err != nil {
		return nil, err
	}
	params, err := paramsMap(p)
	if err != nil {
		return nil, err
	}
	pr := &ops.Prepared{Params: params, Class: store.ProposalClassHighest}
	pr.Summary, pr.Diff = a.Describe(in.AppID, params)
	return pr, nil
}

func (a *appDeleteAction) Describe(appID string, params map[string]any) (string, []ops.DiffField) {
	name := appID
	if x, err := a.h.store.Get(appID); err == nil && x != nil {
		name = x.Name
	}
	diff := []ops.DiffField{{Field: "app", From: str(name), To: nil}}
	if params["removeUnitFile"] == true {
		diff = append(diff, ops.DiffField{Field: "unitFile", From: str("kept"), To: str("removed (if auto-deploy wrote it)")})
	}
	return "Delete the app " + name + " with its env, args and jobs", diff
}

func (a *appDeleteAction) Fingerprint(appID string, _ map[string]any) (string, error) {
	return appStateFingerprint(a.h.store, appID), nil
}

func (a *appDeleteAction) Run(in ops.RunInput) (*ops.ActionResult, error) {
	serviceName := ""
	remove := in.Params["removeUnitFile"] == true
	if remove {
		if existing, err := a.h.store.Get(in.AppID); err == nil && existing != nil {
			serviceName = existing.ServiceName
		}
	}
	if err := a.h.store.Delete(in.AppID); err != nil {
		switch {
		case errors.Is(err, store.ErrActiveDeployExists):
			return nil, &actionError{"active_deploy", err}
		case isAdminAPINotFoundError(err):
			return nil, &actionError{"not_found", ops.ErrNotFound}
		}
		return nil, err
	}
	message := "App deleted successfully"
	if remove && serviceName != "" {
		removed, err := deploy.RemoveServiceUnit(serviceName)
		switch {
		case err != nil:
			message += "; the unit file could not be removed"
		case removed:
			message += "; unit file removed"
		}
	}
	return &ops.ActionResult{
		Event:  auth.EventAppDeleted,
		Attrs:  []any{"appId", in.AppID},
		Body:   map[string]any{"status": "deleted", "message": message},
		Stored: map[string]any{"appId": in.AppID, "message": message},
		Events: []events.Event{events.AppDeleted(in.AppID), events.StatsChanged(events.ReasonApp)},
	}, nil
}

// ---- app.update_sensitive ---------------------------------------------------------------

type appUpdateAction struct{ h *AdminAPIHandler }

type appUpdateParams struct {
	Name          *string `json:"name,omitempty"`
	BinaryPath    *string `json:"binaryPath,omitempty"`
	ServiceName   *string `json:"serviceName,omitempty"`
	GithubRepo    *string `json:"githubRepo,omitempty"`
	ArtifactName  *string `json:"artifactName,omitempty"`
	RunAsUser     *string `json:"runAsUser,omitempty"`
	Hardening     *bool   `json:"hardening,omitempty"`
	HealthURL     *string `json:"healthUrl,omitempty"`
	RequireDigest *bool   `json:"requireDigest,omitempty"`
	// Provider switches the release provider (PR #4); absent = the stored one.
	Provider *string `json:"provider,omitempty"`
}

func (a *appUpdateAction) Name() string        { return "app.update_sensitive" }
func (a *appUpdateAction) ResultEvent() string { return auth.EventAppUpdated }

// merged is the request the update runs: the stored app with the proposed fields over it.
func (p appUpdateParams) merged(cur *store.App) adminAPIAppRequest {
	req := adminAPIAppRequest{Name: cur.Name, BinaryPath: cur.BinaryPath, ServiceName: cur.ServiceName, GithubRepo: cur.GithubRepo,
		ArtifactName: cur.ArtifactName, RunAsUser: p.RunAsUser, Hardening: p.Hardening, HealthURL: p.HealthURL, RequireDigest: p.RequireDigest}
	if p.Name != nil {
		req.Name = *p.Name
	}
	if p.BinaryPath != nil {
		req.BinaryPath = *p.BinaryPath
	}
	if p.ServiceName != nil {
		req.ServiceName = *p.ServiceName
	}
	if p.GithubRepo != nil {
		req.GithubRepo = *p.GithubRepo
	}
	if p.ArtifactName != nil {
		req.ArtifactName = *p.ArtifactName
	}
	req.Provider = p.provider(cur)
	return req
}

// provider is the provider the update leaves the app with: the proposed one, else the stored one.
func (p appUpdateParams) provider(cur *store.App) string {
	if p.Provider != nil {
		return *p.Provider // validated as given (an unknown value is refused, not defaulted)
	}
	return store.NormalizeProvider(cur.Provider)
}

// classOf: the highest class (password) when the change runs the app as root, drops hardening,
// or points the app at another binary or repository (contracts/proposals.md §1).
func (p appUpdateParams) classOf(cur *store.App) string {
	root := p.RunAsUser != nil && (*p.RunAsUser == "" || *p.RunAsUser == "root")
	unhardened := p.Hardening != nil && !*p.Hardening
	moved := (p.BinaryPath != nil && *p.BinaryPath != cur.BinaryPath) || (p.GithubRepo != nil && *p.GithubRepo != cur.GithubRepo) ||
		(p.Provider != nil && store.NormalizeProvider(*p.Provider) != store.NormalizeProvider(cur.Provider)) // PR #4: another source
	if root || unhardened || moved {
		return store.ProposalClassHighest
	}
	return store.ProposalClassHigh
}

func (a *appUpdateAction) Prepare(in ops.PrepareInput) (*ops.Prepared, error) {
	if err := needApp(in.AppID); err != nil {
		return nil, err
	}
	var p appUpdateParams
	if err := strictParams(in.Params, &p); err != nil {
		return nil, err
	}
	params, err := paramsMap(p)
	if err != nil {
		return nil, err
	}
	if len(params) == 0 {
		return nil, paramsInvalid("give at least one field to change")
	}
	cur, err := a.h.store.Get(in.AppID)
	if err != nil || cur == nil {
		return nil, ops.ErrNotFound
	}
	body := p.merged(cur)
	errs := validateAdminAPIAppRequest(body, false, body.Provider)
	errs = append(errs, validateAdminAPIAppSettings(body, body.Provider)...)
	if len(errs) > 0 {
		return nil, fieldErrors(errs)
	}
	pr := &ops.Prepared{Params: params, Class: p.classOf(cur)}
	pr.Summary, pr.Diff = a.Describe(in.AppID, params)
	return pr, nil
}

func (a *appUpdateAction) Describe(appID string, params map[string]any) (string, []ops.DiffField) {
	cur, err := a.h.store.Get(appID)
	if err != nil || cur == nil {
		return "Change app settings", diffOfParams(params)
	}
	before := map[string]string{"name": cur.Name, "binaryPath": cur.BinaryPath, "serviceName": cur.ServiceName, "githubRepo": cur.GithubRepo,
		"provider":     store.NormalizeProvider(cur.Provider),
		"artifactName": cur.ArtifactName, "runAsUser": cur.RunAsUser, "hardening": strconv.FormatBool(cur.Hardening),
		"healthUrl": cur.HealthURL, "requireDigest": strconv.FormatBool(cur.RequireDigest)}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	diff := make([]ops.DiffField, 0, len(keys))
	for _, k := range keys {
		from := before[k]
		diff = append(diff, ops.DiffField{Field: k, From: &from, To: str(fmt.Sprint(params[k]))})
	}
	return "Change settings of the app " + cur.Name, diff
}

func (a *appUpdateAction) Fingerprint(appID string, _ map[string]any) (string, error) {
	return appStateFingerprint(a.h.store, appID), nil
}

func (a *appUpdateAction) Run(in ops.RunInput) (*ops.ActionResult, error) {
	raw, err := json.Marshal(in.Params)
	if err != nil {
		return nil, err
	}
	var p appUpdateParams
	if err := strictParams(raw, &p); err != nil {
		return nil, err
	}
	cur, err := a.h.store.Get(in.AppID)
	if err != nil || cur == nil {
		return nil, &actionError{"not_found", ops.ErrNotFound}
	}
	body := p.merged(cur)
	if err := a.h.updateApp(in.AppID, body, body.Provider, cur.Enabled); err != nil {
		switch {
		case errors.Is(err, store.ErrInvalidAppInput):
			return nil, &actionError{"validation_failed", err}
		case errors.Is(err, store.ErrDuplicateApp):
			return nil, &actionError{"duplicate", err}
		}
		return nil, err
	}
	current := store.AppSettings{RunAsUser: cur.RunAsUser, Hardening: cur.Hardening, HealthURL: cur.HealthURL, RequireDigest: cur.RequireDigest}
	if body.Provider == store.ProviderGitLab {
		current.RequireDigest = false // GitLab publishes no digest (as PUT /apps/{id} on a switch)
	}
	if err := a.h.store.UpdateSettings(in.AppID, settingsFrom(body, current)); err != nil {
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

// ---- webhook_secret.rotate --------------------------------------------------------------

type rotateSecretAction struct{ h *AdminAPIHandler }

func (a *rotateSecretAction) Name() string        { return "webhook_secret.rotate" }
func (a *rotateSecretAction) ResultEvent() string { return auth.EventAppSecretRotated }

func (a *rotateSecretAction) Prepare(in ops.PrepareInput) (*ops.Prepared, error) {
	if err := needApp(in.AppID); err != nil {
		return nil, err
	}
	var p struct{}
	if err := strictParams(in.Params, &p); err != nil {
		return nil, err
	}
	pr := &ops.Prepared{Params: map[string]any{}, Class: store.ProposalClassHigh}
	pr.Summary, pr.Diff = a.Describe(in.AppID, pr.Params)
	return pr, nil
}

func (a *rotateSecretAction) Describe(appID string, _ map[string]any) (string, []ops.DiffField) {
	name := appID
	if x, err := a.h.store.Get(appID); err == nil && x != nil {
		name = x.Name
	}
	return "Rotate the webhook secret of " + name + "; the old secret stops working at once",
		[]ops.DiffField{{Field: "webhookSecret", From: str("•••"), To: str("••• (new, shown once to the token)"), Secret: true}}
}

func (a *rotateSecretAction) Fingerprint(appID string, _ map[string]any) (string, error) {
	return appStateFingerprint(a.h.store, appID), nil
}

func (a *rotateSecretAction) Run(in ops.RunInput) (*ops.ActionResult, error) {
	secret, err := store.GenerateWebhookSecret()
	if err != nil {
		return nil, err
	}
	if err := a.h.store.RotateSecret(in.AppID, secret); err != nil {
		if isAdminAPINotFoundError(err) {
			return nil, &actionError{"not_found", ops.ErrNotFound}
		}
		return nil, err
	}
	res := &ops.ActionResult{
		Event: auth.EventAppSecretRotated, Attrs: []any{"appId", in.AppID},
		Body:   map[string]any{"secret": secret, "secretShownOnce": true},
		Stored: map[string]any{"appId": in.AppID},
	}
	if rotated, err := a.h.store.Get(in.AppID); err == nil && rotated != nil {
		res.Events = a.h.upsertedEvents(*rotated)
	}
	return res, nil
}

// ---- env.secret_set / env.secret_unset --------------------------------------------------

type envSecretSetAction struct {
	h    *AppEnvHandler
	apps *store.AppStore
}

type envSecretParams struct {
	Name        string `json:"name"`
	Value       string `json:"value,omitempty"`       // env.secret_set input only; never stored
	Fingerprint string `json:"fingerprint,omitempty"` // stored in place of the value
	Mode        string `json:"mode,omitempty"`        // env.secret_unset: remove (default) | mark_non_secret
}

func (a *envSecretSetAction) Name() string        { return "env.secret_set" }
func (a *envSecretSetAction) ResultEvent() string { return "app.env_changed" }

// envFingerprintOf is the fingerprint of the app's variables: names, flags and value
// fingerprints, so a change of any variable after the approval makes the proposal stale.
func envStateFingerprint(h *AppEnvHandler, apps *store.AppStore, appID string) string {
	views, err := h.ops.List(appID, ops.Caller{Scoped: true}) // masked: fingerprints only
	if err != nil {
		return "env-unreadable"
	}
	rows := make([]string, 0, len(views))
	for _, v := range views {
		rows = append(rows, fmt.Sprintf("%s|%t|%s", v.Name, v.Secret, v.Fingerprint))
	}
	sort.Strings(rows)
	return hashParts(append(rows, appStateFingerprint(apps, appID))...)
}

func (a *envSecretSetAction) Prepare(in ops.PrepareInput) (*ops.Prepared, error) {
	if err := needApp(in.AppID); err != nil {
		return nil, err
	}
	var p envSecretParams
	if err := strictParams(in.Params, &p); err != nil {
		return nil, err
	}
	if p.Fingerprint != "" || p.Mode != "" {
		return nil, paramsInvalid("give name and value only")
	}
	if err := store.ValidateEnvVarName(p.Name); err != nil {
		return nil, &ops.ValidationError{Fields: []ops.FieldError{{Field: "params.name", Message: err.Error()}}}
	}
	if p.Value == "" {
		return nil, &ops.ValidationError{Fields: []ops.FieldError{{Field: "params.value", Message: "value is required"}}}
	}
	fp := ops.Fingerprint(p.Value)
	pr := &ops.Prepared{Params: map[string]any{"name": p.Name, "fingerprint": fp}, Secret: p.Value, Class: store.ProposalClassHigh}
	pr.Summary, pr.Diff = a.Describe(in.AppID, pr.Params)
	return pr, nil
}

func (a *envSecretSetAction) Describe(appID string, params map[string]any) (string, []ops.DiffField) {
	name, _ := params["name"].(string)
	fp, _ := params["fingerprint"].(string)
	var from *string
	if views, err := a.h.ops.List(appID, ops.Caller{Scoped: true}); err == nil {
		for _, v := range views {
			if v.Name == name && v.Fingerprint != "" {
				from = str("••• (fingerprint " + v.Fingerprint + ")")
			}
		}
	}
	return "Set the secret variable " + name, []ops.DiffField{{Field: name, From: from, To: str("••• (changed, fingerprint " + fp + ")"), Secret: true}}
}

func (a *envSecretSetAction) Fingerprint(appID string, _ map[string]any) (string, error) {
	return envStateFingerprint(a.h, a.apps, appID), nil
}

func (a *envSecretSetAction) Run(in ops.RunInput) (*ops.ActionResult, error) {
	name, _ := in.Params["name"].(string)
	if in.Secret == "" {
		return nil, &actionError{"secret_missing", errors.New("the proposed value is gone")}
	}
	if _, err := a.h.ops.Patch(in.AppID, ops.EnvPatch{Set: map[string]string{name: in.Secret}, Secret: map[string]bool{name: true}}, ops.Caller{}, false); err != nil {
		return nil, err
	}
	return &ops.ActionResult{
		Event: "app.env_changed", Attrs: []any{"appId", in.AppID, "name", name},
		Body: map[string]any{"status": "updated", "name": name}, Stored: map[string]any{"name": name},
		Events: []events.Event{events.AppConfigChanged(in.AppID, events.PartEnv, time.Now())},
	}, nil
}

type envSecretUnsetAction struct {
	h    *AppEnvHandler
	apps *store.AppStore
}

func (a *envSecretUnsetAction) Name() string        { return "env.secret_unset" }
func (a *envSecretUnsetAction) ResultEvent() string { return "app.env_changed" }

func (a *envSecretUnsetAction) Prepare(in ops.PrepareInput) (*ops.Prepared, error) {
	if err := needApp(in.AppID); err != nil {
		return nil, err
	}
	var p envSecretParams
	if err := strictParams(in.Params, &p); err != nil {
		return nil, err
	}
	if p.Value != "" || p.Fingerprint != "" {
		return nil, paramsInvalid("give name (and optionally mode) only")
	}
	if err := store.ValidateEnvVarName(p.Name); err != nil {
		return nil, &ops.ValidationError{Fields: []ops.FieldError{{Field: "params.name", Message: err.Error()}}}
	}
	switch p.Mode {
	case "", "remove", "mark_non_secret":
	default:
		return nil, &ops.ValidationError{Fields: []ops.FieldError{{Field: "params.mode", Message: "mode must be remove or mark_non_secret"}}}
	}
	mode := p.Mode
	if mode == "" {
		mode = "remove"
	}
	pr := &ops.Prepared{Params: map[string]any{"name": p.Name, "mode": mode}, Class: store.ProposalClassHigh}
	pr.Summary, pr.Diff = a.Describe(in.AppID, pr.Params)
	return pr, nil
}

func (a *envSecretUnsetAction) Describe(_ string, params map[string]any) (string, []ops.DiffField) {
	name, _ := params["name"].(string)
	if params["mode"] == "mark_non_secret" {
		return "Show the variable " + name + " as non-secret", []ops.DiffField{{Field: name, From: str("secret"), To: str("non-secret")}}
	}
	return "Remove the secret variable " + name, []ops.DiffField{{Field: name, From: str("•••"), To: nil, Secret: true}}
}

func (a *envSecretUnsetAction) Fingerprint(appID string, _ map[string]any) (string, error) {
	return envStateFingerprint(a.h, a.apps, appID), nil
}

func (a *envSecretUnsetAction) Run(in ops.RunInput) (*ops.ActionResult, error) {
	name, _ := in.Params["name"].(string)
	patch := ops.EnvPatch{Unset: []string{name}}
	if in.Params["mode"] == "mark_non_secret" {
		patch = ops.EnvPatch{Secret: map[string]bool{name: false}}
	}
	if _, err := a.h.ops.Patch(in.AppID, patch, ops.Caller{}, false); err != nil {
		return nil, err
	}
	return &ops.ActionResult{
		Event: "app.env_changed", Attrs: []any{"appId", in.AppID, "name", name},
		Body: map[string]any{"status": "updated", "name": name}, Stored: map[string]any{"name": name},
		Events: []events.Event{events.AppConfigChanged(in.AppID, events.PartEnv, time.Now())},
	}, nil
}

// ---- service_unit.apply / service.stop --------------------------------------------------

type unitApplyAction struct{ h *ServiceUnitAdminHandler }

func (a *unitApplyAction) Name() string        { return "service_unit.apply" }
func (a *unitApplyAction) ResultEvent() string { return "service_unit.applied" }

func (a *unitApplyAction) Prepare(in ops.PrepareInput) (*ops.Prepared, error) {
	if err := needApp(in.AppID); err != nil {
		return nil, err
	}
	var p struct{}
	if err := strictParams(in.Params, &p); err != nil {
		return nil, err
	}
	pr := &ops.Prepared{Params: map[string]any{}, Class: store.ProposalClassHigh}
	pr.Summary, pr.Diff = a.Describe(in.AppID, pr.Params)
	return pr, nil
}

func (a *unitApplyAction) Describe(appID string, _ map[string]any) (string, []ops.DiffField) {
	name := appID
	if x, err := a.h.ops.App(appID); err == nil && x != nil {
		name = x.Name
	}
	return "Write the generated systemd unit of " + name + " and enable it", []ops.DiffField{{Field: "unit", From: str("current"), To: str("regenerated from the app, its env and its args")}}
}

// Fingerprint covers the rendered unit: a change of the app, its env or its args after the
// approval changes what would be written.
func (a *unitApplyAction) Fingerprint(appID string, _ map[string]any) (string, error) {
	unit, err := a.h.ops.PreviewUnit(appID)
	if err != nil {
		return "", err
	}
	return hashParts("unit", unit), nil
}

func (a *unitApplyAction) Run(in ops.RunInput) (*ops.ActionResult, error) {
	app, err := a.h.ops.ApplyUnit(in.AppID, nil)
	switch {
	case errors.Is(err, ops.ErrNotFound):
		return nil, &actionError{"not_found", err}
	case errors.Is(err, ops.ErrUnitUnmanaged):
		return nil, &actionError{"unit_unmanaged", err}
	case errors.Is(err, ops.ErrRuntimeLoad):
		return nil, &actionError{"runtime_load_failed", err}
	case err != nil:
		return nil, &actionError{"unit_apply_failed", err}
	}
	return &ops.ActionResult{
		Event: "service_unit.applied", Attrs: []any{"appId", app.ID},
		Body: map[string]any{"status": "ok", "message": "Service unit created and enabled"}, Stored: map[string]any{"appId": app.ID},
		Events: []events.Event{events.AppConfigChanged(app.ID, events.PartUnit, time.Now())},
		After:  func() { a.h.refreshService(app.ID) },
	}, nil
}

type serviceStopAction struct{ h *ServiceUnitAdminHandler }

func (a *serviceStopAction) Name() string        { return "service.stop" }
func (a *serviceStopAction) ResultEvent() string { return "service.control" }

func (a *serviceStopAction) Prepare(in ops.PrepareInput) (*ops.Prepared, error) {
	if err := needApp(in.AppID); err != nil {
		return nil, err
	}
	var p struct{}
	if err := strictParams(in.Params, &p); err != nil {
		return nil, err
	}
	pr := &ops.Prepared{Params: map[string]any{}, Class: store.ProposalClassHigh}
	pr.Summary, pr.Diff = a.Describe(in.AppID, pr.Params)
	return pr, nil
}

func (a *serviceStopAction) Describe(appID string, _ map[string]any) (string, []ops.DiffField) {
	name := appID
	if x, err := a.h.ops.App(appID); err == nil && x != nil {
		name = x.Name
	}
	return "Stop the service of " + name, []ops.DiffField{{Field: "service", From: str("running"), To: str("stopped")}}
}

func (a *serviceStopAction) Fingerprint(appID string, _ map[string]any) (string, error) {
	app, err := a.h.ops.App(appID)
	if err != nil {
		return "app-missing", nil
	}
	return appFingerprint(app), nil
}

func (a *serviceStopAction) Run(in ops.RunInput) (*ops.ActionResult, error) {
	res, err := a.h.ops.Control(in.AppID, "stop", nil, func() { a.h.refreshService(in.AppID) })
	switch {
	case errors.Is(err, ops.ErrNotFound):
		return nil, &actionError{"not_found", err}
	case err != nil:
		return nil, err // ErrServiceAction: service_action_failed
	}
	return &ops.ActionResult{
		Event: "service.control", Attrs: []any{"appId", in.AppID, "action", "stop"},
		Body: map[string]any{"status": res.Status, "output": res.Output, "message": "Service stop requested"}, Stored: map[string]any{"status": res.Status},
	}, nil
}

// ---- github.config ----------------------------------------------------------------------

type githubConfigAction struct{ h *GitHubConfigHandler }

type githubParams struct {
	Token            string `json:"token,omitempty"`            // input only; never stored
	TokenFingerprint string `json:"tokenFingerprint,omitempty"` // stored in place of the token
	Clear            bool   `json:"clear,omitempty"`
}

func (a *githubConfigAction) Name() string        { return "github.config" }
func (a *githubConfigAction) ResultEvent() string { return "settings.github_changed" }

func (a *githubConfigAction) Prepare(in ops.PrepareInput) (*ops.Prepared, error) {
	if err := noApp(in.AppID); err != nil {
		return nil, err
	}
	var p githubParams
	if err := strictParams(in.Params, &p); err != nil {
		return nil, err
	}
	token := strings.TrimSpace(p.Token)
	if p.TokenFingerprint != "" || (token == "") == !p.Clear || (token != "" && p.Clear) {
		return nil, paramsInvalid("give either token or clear:true")
	}
	pr := &ops.Prepared{Class: store.ProposalClassHighest}
	if p.Clear {
		pr.Params = map[string]any{"clear": true}
	} else {
		pr.Params = map[string]any{"tokenFingerprint": ops.Fingerprint(token)}
		pr.Secret = token
	}
	pr.Summary, pr.Diff = a.Describe("", pr.Params)
	return pr, nil
}

func (a *githubConfigAction) Describe(_ string, params map[string]any) (string, []ops.DiffField) {
	if params["clear"] == true {
		return "Remove the stored GitHub token", []ops.DiffField{{Field: "githubToken", From: str("•••"), To: nil, Secret: true}}
	}
	fp, _ := params["tokenFingerprint"].(string)
	return "Replace the GitHub token", []ops.DiffField{{Field: "githubToken", From: str("•••"), To: str("••• (changed, fingerprint " + fp + ")"), Secret: true}}
}

func (a *githubConfigAction) Fingerprint(string, map[string]any) (string, error) {
	cur, err := a.h.store.Get()
	if err != nil {
		return "", err
	}
	return hashParts("github", ops.Fingerprint(cur.Token)), nil
}

func (a *githubConfigAction) Run(in ops.RunInput) (*ops.ActionResult, error) {
	token := in.Secret
	if in.Params["clear"] == true {
		token = ""
	} else if token == "" {
		return nil, &actionError{"secret_missing", errors.New("the proposed value is gone")}
	}
	if err := a.h.store.Save(store.GitHubConfig{Token: token}); err != nil {
		return nil, err
	}
	a.h.apply(token)
	return &ops.ActionResult{
		Event: "settings.github_changed", Body: map[string]any{"status": "updated", "config": a.h.responseFor(token)},
		Stored: map[string]any{"hasToken": token != ""},
		Events: []events.Event{events.SettingsChanged(events.SectionGitHub)},
	}, nil
}

// ---- telegram.config --------------------------------------------------------------------

type telegramConfigAction struct{ h *TelegramConfigHandler }

type telegramParams struct {
	AppID               int    `json:"appId,omitempty"`
	ChatUsername        string `json:"chatUsername,omitempty"`
	Enabled             *bool  `json:"enabled,omitempty"`
	AppHash             string `json:"appHash,omitempty"`  // input only
	BotToken            string `json:"botToken,omitempty"` // input only
	ClearAppHash        bool   `json:"clearAppHash,omitempty"`
	ClearBotToken       bool   `json:"clearBotToken,omitempty"`
	AppHashFingerprint  string `json:"appHashFingerprint,omitempty"`
	BotTokenFingerprint string `json:"botTokenFingerprint,omitempty"`
}

func (a *telegramConfigAction) Name() string        { return "telegram.config" }
func (a *telegramConfigAction) ResultEvent() string { return "settings.telegram_changed" }

// telegramSecrets are the two secret values of a proposal, held together in secret_payload.
type telegramSecrets struct {
	AppHash  string `json:"appHash,omitempty"`
	BotToken string `json:"botToken,omitempty"`
}

func (a *telegramConfigAction) Prepare(in ops.PrepareInput) (*ops.Prepared, error) {
	if err := noApp(in.AppID); err != nil {
		return nil, err
	}
	var p telegramParams
	if err := strictParams(in.Params, &p); err != nil {
		return nil, err
	}
	if p.AppHashFingerprint != "" || p.BotTokenFingerprint != "" {
		return nil, paramsInvalid("give appHash and botToken, not their fingerprints")
	}
	if (p.AppHash != "" && p.ClearAppHash) || (p.BotToken != "" && p.ClearBotToken) {
		return nil, paramsInvalid("a secret is either set or cleared")
	}
	params := map[string]any{}
	if p.AppID != 0 {
		params["appId"] = p.AppID
	}
	if p.ChatUsername != "" {
		params["chatUsername"] = strings.TrimSpace(p.ChatUsername)
	}
	if p.Enabled != nil {
		params["enabled"] = *p.Enabled
	}
	var secrets telegramSecrets
	if h := strings.TrimSpace(p.AppHash); h != "" {
		params["appHashFingerprint"], secrets.AppHash = ops.Fingerprint(h), h
	}
	if p.BotToken != "" {
		params["botTokenFingerprint"], secrets.BotToken = ops.Fingerprint(p.BotToken), p.BotToken
	}
	if p.ClearAppHash {
		params["clearAppHash"] = true
	}
	if p.ClearBotToken {
		params["clearBotToken"] = true
	}
	if len(params) == 0 {
		return nil, paramsInvalid("give at least one field to change")
	}
	pr := &ops.Prepared{Params: params, Class: store.ProposalClassHigh}
	if secrets != (telegramSecrets{}) {
		raw, err := json.Marshal(secrets)
		if err != nil {
			return nil, err
		}
		pr.Secret = string(raw)
	}
	// The result must be a config the handler would accept: validated against the stored one.
	cur, err := a.h.store.Get()
	if err != nil {
		return nil, err
	}
	if errs := validateTelegramConfig(applyTelegram(*cur, params, secrets)); len(errs) > 0 {
		fields := make([]ops.FieldError, 0, len(errs))
		for _, m := range errs {
			fields = append(fields, ops.FieldError{Field: "params", Message: m})
		}
		return nil, &ops.ValidationError{Fields: fields}
	}
	pr.Summary, pr.Diff = a.Describe("", params)
	return pr, nil
}

// applyTelegram merges the proposal over the stored config like SaveTelegramConfigHertz does.
func applyTelegram(cur store.TelegramConfig, params map[string]any, secrets telegramSecrets) store.TelegramConfig {
	next := cur
	if v, ok := params["appId"]; ok {
		switch n := v.(type) {
		case int:
			next.AppID = n
		case json.Number:
			if i, err := n.Int64(); err == nil {
				next.AppID = int(i)
			}
		case float64:
			next.AppID = int(n)
		}
	}
	if v, ok := params["chatUsername"].(string); ok {
		next.ChatUsername = v
	}
	if v, ok := params["enabled"].(bool); ok {
		next.Enabled = v
	}
	if secrets.AppHash != "" {
		next.AppHash = secrets.AppHash
	}
	if secrets.BotToken != "" {
		next.BotToken = secrets.BotToken
	}
	if params["clearAppHash"] == true {
		next.AppHash = ""
	}
	if params["clearBotToken"] == true {
		next.BotToken = ""
	}
	return next
}

func (a *telegramConfigAction) Describe(_ string, params map[string]any) (string, []ops.DiffField) {
	diff := diffOfParams(params)
	for i := range diff {
		diff[i].Secret = strings.Contains(strings.ToLower(diff[i].Field), "fingerprint") || strings.HasPrefix(diff[i].Field, "clear")
	}
	return "Change the Telegram notification settings", diff
}

func (a *telegramConfigAction) Fingerprint(string, map[string]any) (string, error) {
	cur, err := a.h.store.Get()
	if err != nil {
		return "", err
	}
	return hashParts("telegram", strconv.Itoa(cur.AppID), ops.Fingerprint(cur.AppHash), ops.Fingerprint(cur.BotToken),
		cur.ChatUsername, strconv.FormatBool(cur.Enabled)), nil
}

func (a *telegramConfigAction) Run(in ops.RunInput) (*ops.ActionResult, error) {
	var secrets telegramSecrets
	if in.Secret != "" {
		if err := json.Unmarshal([]byte(in.Secret), &secrets); err != nil {
			return nil, &actionError{"secret_missing", errors.New("the proposed secrets are unreadable")}
		}
	}
	cur, err := a.h.store.Get()
	if err != nil {
		return nil, err
	}
	next := applyTelegram(*cur, in.Params, secrets)
	if errs := validateTelegramConfig(next); len(errs) > 0 {
		return nil, &actionError{"validation_failed", errors.New(strings.Join(errs, "; "))}
	}
	if err := a.h.store.Save(next); err != nil {
		return nil, err
	}
	a.h.apply(next)
	return &ops.ActionResult{
		Event: "settings.telegram_changed", Body: map[string]any{"status": "updated", "config": telegramConfigResponseFrom(next)},
		Stored: map[string]any{"enabled": next.Enabled},
		Events: []events.Event{events.SettingsChanged(events.SectionTelegram)},
	}, nil
}

// diffOfParams lists canonical params as "field → value" lines (new values only).
func diffOfParams(params map[string]any) []ops.DiffField {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]ops.DiffField, 0, len(keys))
	for _, k := range keys {
		out = append(out, ops.DiffField{Field: k, To: str(fmt.Sprint(params[k]))})
	}
	return out
}
