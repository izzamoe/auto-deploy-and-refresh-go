package ops

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/izzamoe/auto-deploy/internal/manifest"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// Manifests (003 L, FR-055): plan an auto-deploy.yaml against the stored state, then apply the
// plan. The safe part of a plan is applied directly. For a scoped token the sensitive part is not
// applied: it becomes ONE proposal (manifest.apply_sensitive; a new app is app.register) that the
// owner approves. A session or a legacy_full token applies everything directly, as it can change
// any setting directly (v1.18.0 behaviour, NFR-011).
//
// A plan is bound to the state it was made against (a fingerprint): applying it to a changed
// state is refused, and a plan is applied at most once and only by the credential that made it.
// A manifest never carries a secret value, so neither a plan nor an apply ever touches one; a
// variable named as a secret is left as it is (it is set with an env.secret_set proposal).

// Names of the proposal actions an apply creates (contracts/proposals.md §1).
const (
	ManifestSensitiveAction = "manifest.apply_sensitive"
	RegisterAppAction       = "app.register"
	scopeConfigWrite        = "config:write"
)

// ErrManifestPlanStale: the app changed after the plan was made, so applying it would not do what
// the plan showed. Make a new plan.
var ErrManifestPlanStale = errors.New("the state changed since the manifest was planned")

// ManifestsConfig wires Manifests. Proposals may be nil (a scoped token's sensitive change is then
// refused).
type ManifestsConfig struct {
	Apps      *store.AppStore
	Env       *Env
	Args      *store.AppArgsStore
	Plans     *store.ManifestPlanStore
	Proposals *Proposals
}

// Manifests is the service.
type Manifests struct{ cfg ManifestsConfig }

// NewManifests builds the service.
func NewManifests(cfg ManifestsConfig) *Manifests { return &Manifests{cfg: cfg} }

// SetProposals gives the service the proposal service it creates proposals with (the action
// manifest.apply_sensitive needs the service itself, so the two are wired in two steps).
func (s *Manifests) SetProposals(p *Proposals) { s.cfg.Proposals = p }

// Sweep deletes the plans that expired more than an hour ago and returns how many.
func (s *Manifests) Sweep() (int, error) { return s.cfg.Plans.DeleteExpired(time.Hour) }

// ManifestPlanView is a plan as an API answers it (OpenAPI ManifestPlan). A manifest that is
// invalid has Errors and no PlanID: nothing of it can be applied.
type ManifestPlanView struct {
	PlanID    string            `json:"planId,omitempty"`
	App       string            `json:"app"`
	AppID     string            `json:"appId,omitempty"`
	New       bool              `json:"new"`
	Changes   []manifest.Change `json:"changes"`
	Errors    []manifest.Error  `json:"errors"`
	ExpiresAt *time.Time        `json:"expiresAt,omitempty"`
}

// Invalid reports whether the manifest was refused.
func (v *ManifestPlanView) Invalid() bool { return len(v.Errors) > 0 }

// ErrorCode is the failure code of an invalid manifest: secret_in_manifest when a secret value
// was found, manifest_invalid otherwise; "" for a valid plan.
func (v *ManifestPlanView) ErrorCode() string {
	if len(v.Errors) == 0 {
		return ""
	}
	for _, e := range v.Errors {
		if e.Code == manifest.CodeSecretInManifest {
			return manifest.CodeSecretInManifest
		}
	}
	return "manifest_invalid"
}

// ManifestSkipped is a change an apply did not make, and why.
type ManifestSkipped struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// ManifestApplyResult is what Apply did: the paths applied now, the proposals created for the
// rest, and the changes left alone.
type ManifestApplyResult struct {
	AppID     string            `json:"appId,omitempty"`
	Applied   []string          `json:"applied"`
	Proposals []string          `json:"proposals"`
	Skipped   []ManifestSkipped `json:"skipped,omitempty"`
}

// find returns the stored app a manifest is about: by its id, else by its name; nil for an app
// that does not exist yet. An app outside the caller's grant is as unknown as one that does not
// exist (an id), and a name that belongs to such an app is refused the same way.
func (s *Manifests) find(c Caller, m *manifest.Manifest) (*store.App, error) {
	if m.App.ID != "" {
		a, err := s.cfg.Apps.Get(m.App.ID)
		if err != nil || a == nil || !c.AllowsApp(a.ID) {
			return nil, ErrNotFound
		}
		return a, nil
	}
	list, err := s.cfg.Apps.List()
	if err != nil {
		return nil, fmt.Errorf("manifest: list apps: %w", err)
	}
	for i := range list {
		if list[i].Name == m.App.Name {
			if !c.AllowsApp(list[i].ID) {
				return nil, ErrNotFound
			}
			return &list[i], nil
		}
	}
	return nil, nil
}

// currentOf is the stored state of an app as the planner sees it; a secret's value is not read
// into it.
func (s *Manifests) currentOf(a *store.App) (*manifest.Current, error) {
	args, err := s.cfg.Args.Get(a.ID)
	if err != nil {
		return nil, fmt.Errorf("manifest: read args: %w", err)
	}
	vars, err := s.cfg.Env.env.Get(a.ID)
	if err != nil {
		return nil, fmt.Errorf("manifest: read env: %w", err)
	}
	flags, err := s.cfg.Env.resolveFlags(a.ID, Names(vars))
	if err != nil {
		return nil, fmt.Errorf("manifest: read env flags: %w", err)
	}
	cur := &manifest.Current{AppID: a.ID, Name: a.Name, ServiceName: a.ServiceName, BinaryPath: a.BinaryPath, GithubRepo: a.GithubRepo,
		Provider:     store.NormalizeProvider(a.Provider),
		ArtifactName: a.ArtifactName, RunAsUser: a.RunAsUser, Hardening: a.Hardening, HealthURL: a.HealthURL, RequireDigest: a.RequireDigest,
		Enabled: a.Enabled, StartupTimeoutSec: a.StartupTimeoutSec, SoakSec: a.SoakSec, Args: args}
	for _, v := range vars {
		e := manifest.EnvState{Name: v.Name, Secret: flags[v.Name]}
		if !e.Secret {
			e.Value = v.Value
		}
		cur.Env = append(cur.Env, e)
	}
	return cur, nil
}

// StateFingerprint is the fingerprint of the stored state of an app (what a manifest can
// describe of it); an approval of a sensitive manifest change is bound to it.
func (s *Manifests) StateFingerprint(appID string) (string, error) {
	a, err := s.cfg.Apps.Get(appID)
	if err != nil || a == nil {
		return "", ErrNotFound
	}
	cur, err := s.currentOf(a)
	if err != nil {
		return "", err
	}
	return manifest.Fingerprint(cur), nil
}

// Plan reads a manifest and compares it with the stored state. It changes nothing. A manifest
// that is invalid is answered as a view with Errors (and no plan id); err is for the caller that
// may not know the app (ErrNotFound) and for failures of the stores.
func (s *Manifests) Plan(c Caller, text string) (*ManifestPlanView, error) {
	m, errs := manifest.Parse([]byte(text))
	if len(errs) > 0 {
		return &ManifestPlanView{Changes: []manifest.Change{}, Errors: errs}, nil
	}
	app, err := s.find(c, m)
	if err != nil {
		return nil, err
	}
	var cur *manifest.Current
	if app != nil {
		if cur, err = s.currentOf(app); err != nil {
			return nil, err
		}
	}
	res := manifest.Plan(m, cur)
	view := &ManifestPlanView{App: m.App.Name, AppID: res.AppID, New: res.New, Changes: res.Changes, Errors: res.Errors}
	if app != nil {
		view.App = app.Name
	}
	if len(res.Errors) > 0 {
		return view, nil
	}
	changes, err := json.Marshal(res.Changes)
	if err != nil {
		return nil, err
	}
	rec, err := s.cfg.Plans.Create(store.ManifestPlan{AppID: res.AppID, ManifestYAML: text, ChangesJSON: string(changes),
		StateFingerprint: res.StateFingerprint, CreatedByToken: c.TokenID})
	if err != nil {
		return nil, err
	}
	view.PlanID, view.ExpiresAt = rec.ID, &rec.ExpiresAt
	return view, nil
}

// Apply applies a plan (see the package comment above). Errors: ErrInsufficientScope (config:write
// is missing, or a scoped token without the dangerous scope has a sensitive change: nothing is
// applied), ErrNotFound (another credential's plan, or an app outside the grant), the store's
// ErrManifestPlanNotFound / ErrManifestPlanExpired / ErrManifestPlanApplied, ErrManifestPlanStale,
// and *ValidationError.
func (s *Manifests) Apply(c Caller, planID string) (*ManifestApplyResult, error) {
	if !c.HasScope(scopeConfigWrite) {
		return nil, ErrInsufficientScope
	}
	plan, err := s.cfg.Plans.Get(planID)
	if err != nil {
		return nil, err
	}
	if plan.CreatedByToken != c.TokenID {
		return nil, ErrNotFound // a plan belongs to the credential that made it
	}
	if plan.AppliedAt != nil {
		return nil, store.ErrManifestPlanApplied // before the state check: an applied plan always differs from the state
	}
	m, errs := manifest.Parse([]byte(plan.ManifestYAML))
	if len(errs) > 0 {
		return nil, fmt.Errorf("manifest: the stored plan %s no longer parses", plan.ID)
	}
	app, err := s.find(c, m)
	if err != nil {
		return nil, err
	}
	if (plan.AppID == "") != (app == nil) || (app != nil && app.ID != plan.AppID) {
		return nil, ErrManifestPlanStale
	}
	var cur *manifest.Current
	if app != nil {
		if cur, err = s.currentOf(app); err != nil {
			return nil, err
		}
	}
	res := manifest.Plan(m, cur)
	if len(res.Errors) > 0 || res.StateFingerprint != plan.StateFingerprint {
		return nil, ErrManifestPlanStale
	}

	var safe, sensitive []manifest.Change
	out := &ManifestApplyResult{Applied: []string{}, Proposals: []string{}}
	for _, ch := range res.Changes {
		switch {
		case ch.To == manifest.SecretPlaceholder:
			out.Skipped = append(out.Skipped, ManifestSkipped{Path: ch.Path, Reason: "a manifest never carries a secret value; set it with an env.secret_set proposal"})
		case ch.Class == manifest.ClassSafe:
			safe = append(safe, ch)
		default:
			sensitive = append(sensitive, ch)
		}
	}
	direct := !c.Scoped // a session or a legacy_full token changes any setting directly

	var proposalAction string
	switch {
	case app == nil:
		if c.TokenID == "" {
			return nil, &ValidationError{Fields: []FieldError{{Message: "a new app is created by an API token through a proposal; create it with the app form instead"}}}
		}
		proposalAction = RegisterAppAction
	case len(sensitive) > 0 && !direct:
		proposalAction = ManifestSensitiveAction
	}
	if proposalAction != "" {
		if s.cfg.Proposals == nil || !s.cfg.Proposals.Has(proposalAction) {
			return nil, ErrUnsupportedAction
		}
		if !canPropose(c, proposalAction) {
			return nil, ErrInsufficientScope
		}
	}
	if direct && app != nil {
		safe, sensitive = append(safe, sensitive...), nil
	}

	if err := s.cfg.Plans.MarkApplied(plan.ID); err != nil {
		return nil, err
	}
	if app != nil {
		out.AppID = app.ID
		if err := s.applyChanges(app, safe); err != nil {
			return nil, err
		}
		for _, ch := range safe {
			out.Applied = append(out.Applied, ch.Path)
		}
	}
	switch proposalAction {
	case RegisterAppAction:
		params, err := registerParams(m)
		if err != nil {
			return nil, err
		}
		id, err := s.propose(c, RegisterAppAction, "", params, "Register the app "+m.App.Name+" from a manifest plan")
		if err != nil {
			return nil, err
		}
		out.Proposals = append(out.Proposals, id)
	case ManifestSensitiveAction:
		to := map[string]any{}
		for _, ch := range sensitive {
			to[ch.Path] = ch.To
		}
		params, err := json.Marshal(map[string]any{"changes": to})
		if err != nil {
			return nil, err
		}
		id, err := s.propose(c, ManifestSensitiveAction, app.ID, params, "Apply the sensitive part of a manifest plan to "+app.Name)
		if err != nil {
			return nil, err
		}
		out.Proposals = append(out.Proposals, id)
	}
	return out, nil
}

func (s *Manifests) propose(c Caller, action, appID string, params json.RawMessage, reason string) (string, error) {
	v, err := s.cfg.Proposals.Create(c, ProposeRequest{Action: action, AppID: appID, Params: params, Reason: reason})
	if err != nil {
		return "", err
	}
	return v.ID, nil
}

// registerParams is the params of an app.register proposal made from a manifest: the app section
// with the non-secret variables (a secret is only named, and is set later with its own proposal).
func registerParams(m *manifest.Manifest) (json.RawMessage, error) {
	a := m.App
	p := map[string]any{"name": a.Name}
	put := func(k string, v any, ok bool) {
		if ok {
			p[k] = v
		}
	}
	if a.ServiceName != nil {
		put("serviceName", *a.ServiceName, true)
	}
	if a.BinaryPath != nil {
		put("binaryPath", *a.BinaryPath, true)
	}
	if a.GithubRepo != nil {
		put("githubRepo", *a.GithubRepo, true)
	}
	if a.Provider != nil {
		put("provider", store.NormalizeProvider(*a.Provider), true)
	}
	if a.ArtifactName != nil {
		put("artifactName", *a.ArtifactName, true)
	}
	if a.RunAsUser != nil {
		put("runAsUser", *a.RunAsUser, true)
	}
	if a.Hardening != nil {
		put("hardening", *a.Hardening, true)
	}
	if a.HealthURL != nil {
		put("healthUrl", *a.HealthURL, true)
	}
	if a.RequireDigest != nil {
		put("requireDigest", *a.RequireDigest, true)
	}
	if a.Args != nil {
		put("args", *a.Args, true)
	}
	if a.Env != nil {
		vars := []map[string]string{}
		for _, e := range *a.Env {
			if !e.Secret && e.Value != nil {
				vars = append(vars, map[string]string{"name": e.Name, "value": *e.Value})
			}
		}
		if len(vars) > 0 {
			p["env"] = vars
		}
	}
	return json.Marshal(p)
}

// sensitivePaths are the changes manifest.apply_sensitive may carry.
var sensitivePaths = map[string]bool{"app.serviceName": true, "app.binaryPath": true, "app.githubRepo": true, "app.provider": true,
	"app.artifactName": true, "app.runAsUser": true, "app.hardening": true}

// SensitivePath reports whether path may be part of a manifest.apply_sensitive proposal.
func SensitivePath(path string) bool { return sensitivePaths[path] }

// ApplySensitive applies the sensitive changes of an approved proposal (path -> new value) to the
// app. Only the paths of SensitivePath are accepted and each value must have its type.
func (s *Manifests) ApplySensitive(appID string, changes map[string]any) error {
	app, err := s.cfg.Apps.Get(appID)
	if err != nil || app == nil {
		return ErrNotFound
	}
	paths := make([]string, 0, len(changes))
	for p := range changes {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	list := make([]manifest.Change, 0, len(paths))
	for _, p := range paths {
		if !SensitivePath(p) {
			return &ValidationError{Fields: []FieldError{{Field: "changes", Message: p + " is not a sensitive manifest field"}}}
		}
		list = append(list, manifest.Change{Path: p, To: changes[p], Class: manifest.ClassRequiresApproval})
	}
	if len(list) == 0 {
		return &ValidationError{Fields: []FieldError{{Field: "changes", Message: "give at least one change"}}}
	}
	return s.applyChanges(app, list)
}

func valueErr(path, want string) error {
	return &ValidationError{Fields: []FieldError{{Field: path, Message: "must be " + want}}}
}

// applyChanges writes the changes to the stores: the app row, the settings, the policy, the args
// and the non-secret variables, each in one write.
func (s *Manifests) applyChanges(app *store.App, changes []manifest.Change) error {
	name, service, binary, repo, artifact, enabled := app.Name, app.ServiceName, app.BinaryPath, app.GithubRepo, app.ArtifactName, app.Enabled
	provider := store.NormalizeProvider(app.Provider)
	set := store.AppSettings{RunAsUser: app.RunAsUser, Hardening: app.Hardening, HealthURL: app.HealthURL, RequireDigest: app.RequireDigest}
	pol := store.AppPolicy{StartupTimeoutSec: app.StartupTimeoutSec, SoakSec: app.SoakSec, StagingAppID: app.StagingAppID, RequireStagingPass: app.RequireStagingPass}
	var coreChanged, setChanged, polChanged bool
	var args *[]string
	envSet := map[string]string{}
	var envUnset []string

	str := func(c manifest.Change, dst *string) error {
		v, ok := c.To.(string)
		if !ok {
			return valueErr(c.Path, "a string")
		}
		*dst = v
		return nil
	}
	boolean := func(c manifest.Change, dst *bool) error {
		v, ok := c.To.(bool)
		if !ok {
			return valueErr(c.Path, "true or false")
		}
		*dst = v
		return nil
	}
	integer := func(c manifest.Change, dst *int) error {
		switch v := c.To.(type) {
		case int:
			*dst = v
		case float64:
			*dst = int(v)
		default:
			return valueErr(c.Path, "a whole number")
		}
		return nil
	}
	for _, c := range changes {
		var err error
		switch c.Path {
		case "app.name":
			err, coreChanged = str(c, &name), true
		case "app.serviceName":
			err, coreChanged = str(c, &service), true
		case "app.binaryPath":
			err, coreChanged = str(c, &binary), true
		case "app.githubRepo":
			err, coreChanged = str(c, &repo), true
		case "app.provider":
			err, coreChanged = str(c, &provider), true
		case "app.artifactName":
			err, coreChanged = str(c, &artifact), true
		case "app.enabled":
			err, coreChanged = boolean(c, &enabled), true
		case "app.runAsUser":
			err, setChanged = str(c, &set.RunAsUser), true
		case "app.healthUrl":
			err, setChanged = str(c, &set.HealthURL), true
		case "app.hardening":
			err, setChanged = boolean(c, &set.Hardening), true
		case "app.requireDigest":
			err, setChanged = boolean(c, &set.RequireDigest), true
		case "app.startupTimeoutSec":
			err, polChanged = integer(c, &pol.StartupTimeoutSec), true
		case "app.soakSec":
			err, polChanged = integer(c, &pol.SoakSec), true
		case "app.args":
			switch v := c.To.(type) {
			case []string:
				args = &v
			default:
				err = valueErr(c.Path, "a list of strings")
			}
		default:
			if n, ok := strings.CutPrefix(c.Path, "app.env."); ok {
				if c.To == nil {
					envUnset = append(envUnset, n)
				} else if v, isStr := c.To.(string); isStr {
					envSet[n] = v
				} else {
					err = valueErr(c.Path, "a string")
				}
			} else {
				err = &ValidationError{Fields: []FieldError{{Message: "unknown manifest field " + c.Path}}}
			}
		}
		if err != nil {
			return err
		}
	}

	wrap := func(err error) error {
		if errors.Is(err, store.ErrInvalidAppInput) || errors.Is(err, store.ErrInvalidAppPolicy) || errors.Is(err, store.ErrInvalidAppConfig) {
			return &ValidationError{Fields: []FieldError{{Message: err.Error()}}}
		}
		return err
	}
	if coreChanged {
		// UpdateApp validates the repo path for the provider the app ends with (PR #4).
		if err := s.cfg.Apps.UpdateApp(app.ID, store.AppUpdate{Name: name, BinaryPath: binary, ServiceName: service,
			GithubRepo: repo, ArtifactName: artifact, Provider: provider, Enabled: enabled}); err != nil {
			return wrap(err)
		}
		if provider == store.ProviderGitLab && store.NormalizeProvider(app.Provider) != store.ProviderGitLab && set.RequireDigest {
			set.RequireDigest, setChanged = false, true // GitLab publishes no digest (as PUT /apps/{id})
		}
	}
	if setChanged {
		if err := s.cfg.Apps.UpdateSettings(app.ID, set); err != nil {
			return wrap(err)
		}
	}
	if polChanged {
		if err := s.cfg.Apps.UpdatePolicy(app.ID, pol); err != nil {
			return wrap(err)
		}
	}
	if args != nil {
		if err := s.cfg.Args.Set(app.ID, *args); err != nil {
			return wrap(err)
		}
	}
	if len(envSet)+len(envUnset) > 0 {
		sort.Strings(envUnset)
		if _, err := s.cfg.Env.Patch(app.ID, EnvPatch{Set: envSet, Unset: envUnset}, Caller{}, false); err != nil {
			return err
		}
	}
	return nil
}
