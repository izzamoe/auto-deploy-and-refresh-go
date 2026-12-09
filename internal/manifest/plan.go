package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sort"
	"strconv"

	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// Classes of a change (contracts ManifestChange.class).
const (
	ClassSafe             = "safe"
	ClassRequiresApproval = "requires_approval"
)

// SecretPlaceholder stands for a secret in a plan: the planner never sees a secret value and a
// plan never shows one.
const SecretPlaceholder = "(secret)"

// Current is the stored state of an app, as much of it as a manifest can describe. The caller
// (internal/ops) builds it from the stores; the value of a secret variable is never put in it.
type Current struct {
	AppID       string
	Name        string
	ServiceName string
	BinaryPath  string
	GithubRepo  string
	// Provider is the stored release provider; "" and "github" are the same (omitted from the
	// fingerprint, so a GitHub app keeps the fingerprint it had before the provider existed).
	Provider          string `json:",omitempty"`
	ArtifactName      string
	RunAsUser         string
	Hardening         bool
	HealthURL         string
	RequireDigest     bool
	Enabled           bool
	StartupTimeoutSec int
	SoakSec           int
	Args              []string
	Env               []EnvState
}

// EnvState is one stored variable: Value is empty for a secret.
type EnvState struct {
	Name   string
	Secret bool
	Value  string
}

// Change is one difference between the manifest and the stored state.
type Change struct {
	Path  string `json:"path"`
	From  any    `json:"from"`
	To    any    `json:"to"`
	Class string `json:"class"`
}

// Result is a plan: the app (empty and New for a new app), the ordered changes, and the errors.
// A plan with errors lists no changes: nothing of it may be applied.
type Result struct {
	AppID            string   `json:"appId,omitempty"`
	New              bool     `json:"new"`
	Changes          []Change `json:"changes"`
	Errors           []Error  `json:"errors"`
	StateFingerprint string   `json:"-"`
}

// Plan compares a parsed manifest with the stored state (nil = the app does not exist yet) and
// classifies every difference. It has no side effect and a fixed order (by path).
func Plan(m *Manifest, cur *Current) Result {
	r := Result{Changes: []Change{}, Errors: []Error{}, New: cur == nil, StateFingerprint: Fingerprint(cur)}
	if cur != nil {
		r.AppID = cur.AppID
		if m.App.ID != "" && m.App.ID != cur.AppID {
			r.Errors = append(r.Errors, Error{Field: "app.id", Code: CodeValidationFailed, Message: "the id does not belong to the app this plan is made for"})
		}
		r.Errors = append(r.Errors, secretLiteralsForStoredSecrets(m, cur)...)
	} else {
		r.Errors = append(r.Errors, missingForNewApp(m)...)
	}
	r.Errors = append(r.Errors, providerErrors(m, cur)...)
	if len(r.Errors) > 0 {
		return r
	}
	if cur == nil {
		r.Changes = planNew(m)
	} else {
		r.Changes = planExisting(m, cur)
	}
	sort.SliceStable(r.Changes, func(i, j int) bool { return r.Changes[i].Path < r.Changes[j].Path })
	return r
}

// secretLiteralsForStoredSecrets refuses a literal value for a variable that is stored as a secret.
func secretLiteralsForStoredSecrets(m *Manifest, cur *Current) []Error {
	if m.App.Env == nil {
		return nil
	}
	secret := map[string]bool{}
	for _, e := range cur.Env {
		if e.Secret {
			secret[e.Name] = true
		}
	}
	var errs []Error
	for i, e := range *m.App.Env {
		if e.Value != nil && secret[e.Name] {
			errs = append(errs, Error{Field: "app.env[" + strconv.Itoa(i) + "]", Code: CodeSecretInManifest,
				Message: "the variable is stored as a secret; a manifest never carries its value (set it with a proposal)"})
		}
	}
	return errs
}

func missingForNewApp(m *Manifest) []Error {
	var errs []Error
	need := func(field string, ok bool) {
		if !ok {
			errs = append(errs, Error{Field: "app." + field, Code: CodeMissingField, Message: "a new app needs " + field})
		}
	}
	need("name", m.App.Name != "")
	need("serviceName", m.App.ServiceName != nil && *m.App.ServiceName != "")
	need("binaryPath", m.App.BinaryPath != nil && *m.App.BinaryPath != "")
	need("githubRepo", m.App.GithubRepo != nil && *m.App.GithubRepo != "")
	need("artifactName", m.App.ArtifactName != nil && *m.App.ArtifactName != "")
	return errs
}

// planNew lists every given field as a creation; creating an app always needs approval.
func planNew(m *Manifest) []Change {
	a := m.App
	var out []Change
	add := func(path string, to any) {
		out = append(out, Change{Path: path, From: nil, To: to, Class: ClassRequiresApproval})
	}
	add("app.name", a.Name)
	if a.Provider != nil {
		add("app.provider", store.NormalizeProvider(*a.Provider))
	}
	if a.ServiceName != nil {
		add("app.serviceName", *a.ServiceName)
	}
	if a.BinaryPath != nil {
		add("app.binaryPath", *a.BinaryPath)
	}
	if a.GithubRepo != nil {
		add("app.githubRepo", *a.GithubRepo)
	}
	if a.ArtifactName != nil {
		add("app.artifactName", *a.ArtifactName)
	}
	if a.RunAsUser != nil {
		add("app.runAsUser", *a.RunAsUser)
	}
	if a.Hardening != nil {
		add("app.hardening", *a.Hardening)
	}
	if a.HealthURL != nil {
		add("app.healthUrl", *a.HealthURL)
	}
	if a.RequireDigest != nil {
		add("app.requireDigest", *a.RequireDigest)
	}
	if a.Enabled != nil {
		add("app.enabled", *a.Enabled)
	}
	if a.StartupTimeoutSec != nil {
		add("app.startupTimeoutSec", *a.StartupTimeoutSec)
	}
	if a.SoakSec != nil {
		add("app.soakSec", *a.SoakSec)
	}
	if a.Args != nil {
		add("app.args", append([]string{}, *a.Args...))
	}
	if a.Env != nil {
		for _, e := range *a.Env {
			if e.Secret {
				add("app.env."+e.Name, SecretPlaceholder)
			} else if e.Value != nil {
				add("app.env."+e.Name, *e.Value)
			}
		}
	}
	return out
}

func planExisting(m *Manifest, cur *Current) []Change {
	a := m.App
	var out []Change
	add := func(path string, from, to any, class string) {
		out = append(out, Change{Path: path, From: from, To: to, Class: class})
	}
	str := func(path string, want *string, have string, class string) {
		if want != nil && *want != have {
			add(path, have, *want, class)
		}
	}
	if a.Name != "" && a.Name != cur.Name {
		add("app.name", cur.Name, a.Name, ClassSafe)
	}
	str("app.serviceName", a.ServiceName, cur.ServiceName, ClassRequiresApproval)
	str("app.binaryPath", a.BinaryPath, cur.BinaryPath, ClassRequiresApproval)
	str("app.githubRepo", a.GithubRepo, cur.GithubRepo, ClassRequiresApproval)
	if a.Provider != nil {
		// PR #4: where the binary comes from, as sensitive as the repo path.
		if want, have := store.NormalizeProvider(*a.Provider), store.NormalizeProvider(cur.Provider); want != have {
			add("app.provider", have, want, ClassRequiresApproval)
		}
	}
	str("app.artifactName", a.ArtifactName, cur.ArtifactName, ClassRequiresApproval)
	str("app.runAsUser", a.RunAsUser, cur.RunAsUser, ClassRequiresApproval)
	str("app.healthUrl", a.HealthURL, cur.HealthURL, ClassSafe)
	if a.Hardening != nil && *a.Hardening != cur.Hardening {
		class := ClassSafe
		if !*a.Hardening { // dropping the hardening is the sensitive direction
			class = ClassRequiresApproval
		}
		add("app.hardening", cur.Hardening, *a.Hardening, class)
	}
	if a.RequireDigest != nil && *a.RequireDigest != cur.RequireDigest {
		add("app.requireDigest", cur.RequireDigest, *a.RequireDigest, ClassSafe)
	}
	if a.Enabled != nil && *a.Enabled != cur.Enabled {
		add("app.enabled", cur.Enabled, *a.Enabled, ClassSafe)
	}
	if a.StartupTimeoutSec != nil && *a.StartupTimeoutSec != cur.StartupTimeoutSec {
		add("app.startupTimeoutSec", cur.StartupTimeoutSec, *a.StartupTimeoutSec, ClassSafe)
	}
	if a.SoakSec != nil && *a.SoakSec != cur.SoakSec {
		add("app.soakSec", cur.SoakSec, *a.SoakSec, ClassSafe)
	}
	if a.Args != nil && !slices.Equal(*a.Args, cur.Args) && !(len(*a.Args) == 0 && len(cur.Args) == 0) {
		add("app.args", append([]string{}, cur.Args...), append([]string{}, *a.Args...), ClassSafe)
	}
	if a.Env != nil {
		out = append(out, planEnv(*a.Env, cur.Env)...)
	}
	return out
}

// planEnv: the non-secret variables are declared as a whole (a missing one is removed); a
// secret is only named, and one that is not named is kept (secrets change by proposal only).
func planEnv(declared []EnvItem, have []EnvState) []Change {
	byName := map[string]EnvState{}
	for _, e := range have {
		byName[e.Name] = e
	}
	var out []Change
	named := map[string]bool{}
	for _, d := range declared {
		named[d.Name] = true
		path := "app.env." + d.Name
		cur, exists := byName[d.Name]
		switch {
		case d.Secret && exists && cur.Secret:
			// declared again: nothing to do
		case d.Secret && exists:
			out = append(out, Change{Path: path, From: cur.Value, To: SecretPlaceholder, Class: ClassRequiresApproval})
		case d.Secret:
			out = append(out, Change{Path: path, From: nil, To: SecretPlaceholder, Class: ClassRequiresApproval})
		case d.Value == nil:
			// refused by Parse; nothing to plan
		case exists && !cur.Secret && cur.Value == *d.Value:
			// unchanged
		case exists:
			out = append(out, Change{Path: path, From: cur.Value, To: *d.Value, Class: ClassSafe})
		default:
			out = append(out, Change{Path: path, From: nil, To: *d.Value, Class: ClassSafe})
		}
	}
	for _, e := range have {
		if !named[e.Name] && !e.Secret {
			out = append(out, Change{Path: "app.env." + e.Name, From: e.Value, To: nil, Class: ClassSafe})
		}
	}
	return out
}

// Fingerprint is a stable digest of the stored state a plan was made against (data-model
// state_fingerprint): applying a plan to a different state is refused by the caller. A secret's
// value never enters it. nil = an app that does not exist yet.
func Fingerprint(cur *Current) string {
	if cur == nil {
		sum := sha256.Sum256([]byte("manifest:new-app"))
		return hex.EncodeToString(sum[:])
	}
	c := *cur
	if store.NormalizeProvider(c.Provider) == store.ProviderGitHub {
		c.Provider = "" // omitted: the fingerprint of a GitHub app is the one it had before PR #4
	}
	c.Env = make([]EnvState, len(cur.Env))
	copy(c.Env, cur.Env)
	for i := range c.Env {
		if c.Env[i].Secret {
			c.Env[i].Value = ""
		}
	}
	sort.Slice(c.Env, func(i, j int) bool { return c.Env[i].Name < c.Env[j].Name })
	raw, _ := json.Marshal(c)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// providerErrors checks what depends on the app's effective release provider (PR #4): the manifest's
// provider, else the stored one, else github for a new app. The repo path must fit it (Parse could
// not check a path given without a provider), a switch keeps the stored path only if it fits the
// new provider, and a GitLab app cannot require a digest: GitLab releases publish none.
func providerErrors(m *Manifest, cur *Current) []Error {
	a := m.App
	provider := store.ProviderGitHub
	if cur != nil {
		provider = store.NormalizeProvider(cur.Provider)
	}
	if a.Provider != nil {
		provider = store.NormalizeProvider(*a.Provider)
	}
	var errs []Error
	repo := ""
	switch {
	case a.GithubRepo != nil && a.Provider == nil:
		repo = *a.GithubRepo
	case a.GithubRepo == nil && a.Provider != nil && cur != nil:
		repo = cur.GithubRepo
	}
	if repo != "" {
		if err := deploy.ValidateRepo(provider, repo); err != nil {
			errs = append(errs, Error{Field: "app.githubRepo", Code: CodeValidationFailed, Message: safeMessage(err.Error(), repo)})
		}
	}
	requireDigest := cur != nil && cur.RequireDigest
	if a.RequireDigest != nil {
		requireDigest = *a.RequireDigest
	}
	if provider == store.ProviderGitLab && requireDigest {
		errs = append(errs, Error{Field: "app.requireDigest", Code: CodeValidationFailed,
			Message: "GitLab releases publish no artifact digest; requireDigest must be false for provider gitlab"})
	}
	return errs
}
