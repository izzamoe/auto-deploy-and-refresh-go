package ops

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os/user"
	"path"
	"strings"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// Register (003 M, FR-056, US14; LV-05, LV-06, R-M1): an agent registers an app through the
// proposal app.register. The rules of a safe registration live here: the app must run as an
// existing non-root user, with the systemd hardening on, and its binary must not live under /root,
// unless the proposal says so explicitly (override) — and the owner then sees that in the diff.
// After the owner approved, Run creates the app, writes the unit (with its EnvironmentFile) and
// enables it, and answers the webhook secret once.

// RegisterEnv is one non-secret variable of a registered app. A secret is never part of a
// registration: it is set afterwards with an env.secret_set proposal.
type RegisterEnv struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// RegisterOverride is the explicit permission to break one default rule; each field names the rule.
type RegisterOverride struct {
	Hardening  bool `json:"hardening,omitempty"`  // allow hardening: false
	BinaryPath bool `json:"binaryPath,omitempty"` // allow a binary path under /root
}

// RegisterParams is the params of an app.register proposal: the app section of a manifest.
type RegisterParams struct {
	Name          string            `json:"name"`
	ServiceName   string            `json:"serviceName"`
	BinaryPath    string            `json:"binaryPath"`
	GithubRepo    string            `json:"githubRepo"`
	Provider      string            `json:"provider,omitempty"` // PR #4: github (default) or gitlab
	ArtifactName  string            `json:"artifactName,omitempty"`
	RunAsUser     *string           `json:"runAsUser,omitempty"`
	Hardening     *bool             `json:"hardening,omitempty"`
	HealthURL     *string           `json:"healthUrl,omitempty"`
	RequireDigest *bool             `json:"requireDigest,omitempty"`
	Args          []string          `json:"args,omitempty"`
	Env           []RegisterEnv     `json:"env,omitempty"`
	Override      *RegisterOverride `json:"override,omitempty"`
}

// ParseRegisterParams reads the params object strictly: an unknown field (a variable marked
// secret, for one) and data after the object are refused.
func ParseRegisterParams(raw json.RawMessage) (RegisterParams, error) {
	var p RegisterParams
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, &ValidationError{Fields: []FieldError{{Field: "params", Message: err.Error()}}}
	}
	if dec.More() {
		return p, &ValidationError{Fields: []FieldError{{Field: "params", Message: "unexpected data after the params object"}}}
	}
	return p, nil
}

// RegisterConfig wires Register. LookupUser defaults to user.Lookup.
type RegisterConfig struct {
	Apps       *store.AppStore
	Service    *Service
	LookupUser func(string) (*user.User, error)
	// PublicURL is the server's public origin (the webhook URL and the CI snippet name it); empty
	// = relative.
	PublicURL string
}

// Register is the service.
type Register struct{ cfg RegisterConfig }

// NewRegister builds the service.
func NewRegister(cfg RegisterConfig) *Register {
	if cfg.LookupUser == nil {
		cfg.LookupUser = user.Lookup
	}
	return &Register{cfg: cfg}
}

// Check applies the safe-registration rules to the params and returns the fields that break one.
func (r *Register) Check(p RegisterParams) []FieldError {
	var errs []FieldError
	switch {
	case p.RunAsUser == nil || strings.TrimSpace(*p.RunAsUser) == "":
		errs = append(errs, FieldError{Field: "runAsUser", Message: "runAsUser is required: an app registered by an agent runs as an existing non-root user"})
	case *p.RunAsUser == "root":
		errs = append(errs, FieldError{Field: "runAsUser", Message: "an app registered by an agent does not run as root"})
	default:
		if _, err := r.cfg.LookupUser(*p.RunAsUser); err != nil {
			errs = append(errs, FieldError{Field: "runAsUser", Message: "the user does not exist on this host (run_as_user_exists); create it first"})
		}
	}
	if p.Hardening != nil && !*p.Hardening && !(p.Override != nil && p.Override.Hardening) {
		errs = append(errs, FieldError{Field: "hardening", Message: "hardening must stay on; turning it off needs override.hardening:true, which the owner sees in the diff"})
	}
	if underRoot(p.BinaryPath) && !(p.Override != nil && p.Override.BinaryPath) {
		errs = append(errs, FieldError{Field: "binaryPath", Message: "the binary must not live under /root; move it, or set override.binaryPath:true, which the owner sees in the diff"})
	}
	return errs
}

func underRoot(binary string) bool {
	if !strings.HasPrefix(binary, "/") {
		return false // another validator refuses a relative path
	}
	c := path.Clean(binary)
	return c == "/root" || strings.HasPrefix(c, "/root/")
}

// RegisterResult is what Run made. WebhookSecret is the one and only time the secret is shown.
type RegisterResult struct {
	App           *store.App
	WebhookSecret string
	WebhookURL    string
	CISnippet     string
}

// Run creates the app, writes its unit and enables it. It returns the store's errors as they are
// (ErrDuplicateApp, ErrInvalidAppInput, ErrInvalidAppConfig) and, when the unit cannot be written
// (ErrUnitUnmanaged for a file this tool did not generate), removes the app again so a failed
// registration leaves nothing behind. A repeat of the same registration is ErrDuplicateApp: it
// never makes a second app and never rotates the secret of the first.
func (r *Register) Run(p RegisterParams) (*RegisterResult, error) {
	secret, err := store.GenerateWebhookSecret()
	if err != nil {
		return nil, err
	}
	hardening := p.Hardening == nil || *p.Hardening
	settings := store.AppSettings{Hardening: hardening}
	if p.RunAsUser != nil {
		settings.RunAsUser = *p.RunAsUser
	}
	if p.HealthURL != nil {
		settings.HealthURL = *p.HealthURL
	}
	if p.RequireDigest != nil {
		settings.RequireDigest = *p.RequireDigest
	}
	in := store.CreateAppInput{Name: p.Name, Secret: secret, BinaryPath: p.BinaryPath, ServiceName: p.ServiceName,
		GithubRepo: p.GithubRepo, ArtifactName: p.ArtifactName, Args: p.Args, Settings: &settings,
		Provider: store.NormalizeProvider(p.Provider)}
	for _, e := range p.Env {
		in.EnvVars = append(in.EnvVars, store.EnvVar{Name: e.Name, Value: e.Value})
	}
	created, err := r.cfg.Apps.CreateWithConfig(in)
	if err != nil {
		return nil, err
	}
	if _, err := r.cfg.Service.ApplyUnit(created.ID, nil); err != nil {
		if derr := r.cfg.Apps.Delete(created.ID); derr != nil {
			return nil, errors.Join(err, fmt.Errorf("register: remove the app after a failed unit: %w", derr))
		}
		return nil, err
	}
	app, err := r.cfg.Apps.Get(created.ID)
	if err != nil || app == nil {
		app = created
	}
	base := strings.TrimRight(r.cfg.PublicURL, "/")
	return &RegisterResult{App: app, WebhookSecret: secret, WebhookURL: base + "/webhook", CISnippet: ciSnippet(base, app.Provider)}, nil
}
