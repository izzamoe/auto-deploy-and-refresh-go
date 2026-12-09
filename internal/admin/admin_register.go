package admin

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/events"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// app.register (003 M, FR-056, US14; contracts/proposals.md §1): an agent registers an app. The
// safe-registration rules (a real non-root user, hardening on, no binary under /root, each
// unlockable only by an explicit override the owner sees) are ops.Register's; this action
// validates the app like app.create does, then runs the registration once the owner approved with
// the password (highest class). The webhook secret is answered once, to the token that executes.

type appRegisterAction struct {
	h   *AdminAPIHandler
	reg *ops.Register
}

func (a *appRegisterAction) Name() string        { return ops.RegisterAppAction }
func (a *appRegisterAction) ResultEvent() string { return auth.EventAppCreated }

// request is the app-create request the params stand for (its validators check the shape).
func registerRequest(p ops.RegisterParams) adminAPIAppRequest {
	req := adminAPIAppRequest{Name: p.Name, BinaryPath: p.BinaryPath, ServiceName: p.ServiceName, GithubRepo: p.GithubRepo,
		ArtifactName: p.ArtifactName, RunAsUser: p.RunAsUser, Hardening: p.Hardening, HealthURL: p.HealthURL,
		RequireDigest: p.RequireDigest, Args: p.Args, Provider: p.Provider}
	for _, e := range p.Env {
		req.EnvVars = append(req.EnvVars, adminAPIEnvVarRequest{Name: e.Name, Value: e.Value})
	}
	return req
}

func (a *appRegisterAction) Prepare(in ops.PrepareInput) (*ops.Prepared, error) {
	if err := noApp(in.AppID); err != nil {
		return nil, err
	}
	p, err := ops.ParseRegisterParams(in.Params)
	if err != nil {
		return nil, err
	}
	body := registerRequest(p)
	provider := store.NormalizeProvider(p.Provider)
	errs := validateAdminAPIAppRequest(body, false, provider)
	errs = append(errs, validateAdminAPIAppConfig(body)...)
	errs = append(errs, validateAdminAPIAppSettings(body, provider)...)
	if len(errs) > 0 {
		return nil, fieldErrors(errs)
	}
	if rules := a.reg.Check(p); len(rules) > 0 {
		fields := make([]ops.FieldError, 0, len(rules))
		for _, r := range rules {
			fields = append(fields, ops.FieldError{Field: "params." + r.Field, Message: r.Message})
		}
		return nil, &ops.ValidationError{Fields: fields}
	}
	params, err := paramsMap(p)
	if err != nil {
		return nil, err
	}
	pr := &ops.Prepared{Params: params, Class: store.ProposalClassHighest}
	pr.Summary, pr.Diff = a.Describe("", params)
	return pr, nil
}

func (a *appRegisterAction) Describe(_ string, params map[string]any) (string, []ops.DiffField) {
	return "Register the app " + fmt.Sprint(params["name"]), diffOfParams(params)
}

// Fingerprint covers the names an app must not collide with, like app.create.
func (a *appRegisterAction) Fingerprint(_ string, _ map[string]any) (string, error) {
	return appNamesFingerprint(a.h.store)
}

func (a *appRegisterAction) Run(in ops.RunInput) (*ops.ActionResult, error) {
	raw, err := json.Marshal(in.Params)
	if err != nil {
		return nil, err
	}
	p, err := ops.ParseRegisterParams(raw)
	if err != nil {
		return nil, err
	}
	res, err := a.reg.Run(p)
	switch {
	case errors.Is(err, store.ErrInvalidAppInput), errors.Is(err, store.ErrInvalidAppConfig):
		return nil, &actionError{"validation_failed", err}
	case errors.Is(err, store.ErrDuplicateApp):
		return nil, &actionError{"duplicate", err}
	case errors.Is(err, ops.ErrUnitUnmanaged):
		return nil, &actionError{"unit_unmanaged", err}
	case err != nil:
		return nil, &actionError{"register_failed", err}
	}
	app := res.App
	return &ops.ActionResult{
		Event: auth.EventAppCreated,
		Attrs: []any{"appId", app.ID, "name", app.Name, "serviceName", app.ServiceName},
		Body: map[string]any{"status": "registered", "app": appResponse(*app), "webhookSecret": res.WebhookSecret, "secretShownOnce": true,
			"webhookUrl": res.WebhookURL, "ciSnippet": res.CISnippet},
		Stored: map[string]any{"appId": app.ID, "name": app.Name},
		Events: a.h.upsertedEvents(*app, events.StatsChanged(events.ReasonApp)),
		After:  func() { a.h.refreshService(app.ID) },
	}, nil
}
