package ops

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"sort"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// EnvVarView is one variable as a caller may see it: Value is nil for a secret when the
// caller is a scoped token (003 FR-011); Fingerprint tells that a secret changed without
// showing it.
type EnvVarView struct {
	Name        string  `json:"name"`
	Value       *string `json:"value"`
	Secret      bool    `json:"secret"`
	Set         bool    `json:"set"`
	Fingerprint string  `json:"fingerprint,omitempty"`
}

// EnvVarInput is one variable of a full replacement.
type EnvVarInput struct {
	Name  string
	Value string
}

// EnvPatch is the request of Patch (003 FR-012): only the named variables change.
type EnvPatch struct {
	Set    map[string]string
	Unset  []string
	Secret map[string]bool
}

// EnvDiffEntry is one change of a Patch.
type EnvDiffEntry struct {
	Name   string `json:"name"`
	Change string `json:"change"` // add | update | remove
	Secret bool   `json:"secret"`
}

// ConfigChange is the result of Patch: the env vars changed; the unit must be applied and
// the service restarted for the app to see them.
type ConfigChange struct {
	Diff []EnvDiffEntry `json:"diff"`
	// ArgsChanged is set by the config apply when the argument list changes too.
	ArgsChanged       bool `json:"argsChanged,omitempty"`
	RequiresUnitApply bool `json:"requiresUnitApply"`
	RequiresRestart   bool `json:"requiresRestart"`
}

// Env reads and changes the environment variables of an app.
type Env struct {
	apps  AppSource
	env   *store.AppEnvStore
	flags *store.EnvFlagsStore
}

// NewEnv builds the env operations. Without SetFlags every flag is the default of its name.
func NewEnv(apps AppSource, env *store.AppEnvStore) *Env { return &Env{apps: apps, env: env} }

// SetFlags gives the operations the stored secret flags (003 FR-010).
func (e *Env) SetFlags(flags *store.EnvFlagsStore) { e.flags = flags }

// Fingerprint is the short public fingerprint of a secret value: sha256, first 12 hex.
func Fingerprint(v string) string {
	sum := sha256.Sum256([]byte(v))
	return "sha256:" + hex.EncodeToString(sum[:])[:12]
}

func (e *Env) resolveFlags(appID string, names []string) (map[string]bool, error) {
	if e.flags == nil {
		out := make(map[string]bool, len(names))
		for _, n := range names {
			out[n] = store.DefaultEnvSecret(n)
		}
		return out, nil
	}
	return e.flags.Resolve(appID, names)
}

// Names lists the names of vars in order.
func Names(vars []store.EnvVar) []string {
	out := make([]string, 0, len(vars))
	for _, v := range vars {
		out = append(out, v.Name)
	}
	return out
}

// Views turns variables into caller views; maskSecrets hides secret values.
func Views(vars []store.EnvVar, flags map[string]bool, maskSecrets bool) []EnvVarView {
	out := make([]EnvVarView, 0, len(vars))
	for _, v := range vars {
		val := v.Value
		view := EnvVarView{Name: v.Name, Value: &val, Secret: flags[v.Name], Set: v.Value != ""}
		if view.Secret {
			view.Fingerprint = Fingerprint(v.Value)
			if maskSecrets {
				view.Value = nil
			}
		}
		out = append(out, view)
	}
	return out
}

func (e *Env) requireApp(appID string) error {
	if _, err := e.apps.Get(appID); err != nil {
		return ErrNotFound
	}
	return nil
}

// Exists returns ErrNotFound when the app does not exist.
func (e *Env) Exists(appID string) error { return e.requireApp(appID) }

// List returns the variables of the app as the caller may see them.
func (e *Env) List(appID string, c Caller) ([]EnvVarView, error) {
	if err := e.requireApp(appID); err != nil {
		return nil, err
	}
	vars, err := e.env.Get(appID)
	if err != nil {
		return nil, err
	}
	flags, err := e.resolveFlags(appID, Names(vars))
	if err != nil {
		return nil, err
	}
	return Views(vars, flags, c.Scoped), nil
}

// ReplaceResult is what Replace saved.
type ReplaceResult struct {
	Vars  []store.EnvVar
	Flags map[string]bool
}

// Replace replaces the whole list. Blank names are skipped (the UI submits blank rows);
// an empty list clears the variables. A scoped token may not drop or change a secret
// variable this way (R-E4): it gets a ValidationError for a removal and
// ErrApprovalRequired for a changed or new secret.
func (e *Env) Replace(appID string, in []EnvVarInput, c Caller) (*ReplaceResult, error) {
	if err := e.requireApp(appID); err != nil {
		return nil, err
	}
	vars := make([]store.EnvVar, 0, len(in))
	var errs []FieldError
	seen := make(map[string]bool)
	for _, v := range in {
		if v.Name == "" {
			continue
		}
		if err := store.ValidateEnvVarName(v.Name); err != nil {
			errs = append(errs, FieldError{Message: err.Error()})
			continue
		}
		if seen[v.Name] {
			errs = append(errs, FieldError{Message: "duplicate env var name: " + v.Name})
			continue
		}
		seen[v.Name] = true
		vars = append(vars, store.EnvVar{Name: v.Name, Value: v.Value})
	}
	if len(errs) > 0 {
		return nil, &ValidationError{Fields: errs}
	}

	current, err := e.env.Get(appID)
	if err != nil {
		return nil, err
	}
	flags, err := e.resolveFlags(appID, append(Names(current), Names(vars)...))
	if err != nil {
		return nil, err
	}
	if c.Scoped {
		next := make(map[string]string, len(vars))
		for _, v := range vars {
			next[v.Name] = v.Value
		}
		for _, v := range current {
			if _, kept := next[v.Name]; flags[v.Name] && !kept {
				return nil, &ValidationError{Fields: []FieldError{{
					Field:   "envVars",
					Message: "This would remove the secret variable " + v.Name + "; an API token changes only some variables with PATCH /admin/api/v1/apps/{appId}/env",
				}}}
			}
		}
		old := make(map[string]string, len(current))
		for _, v := range current {
			old[v.Name] = v.Value
		}
		for _, v := range vars {
			if prev, existed := old[v.Name]; flags[v.Name] && (!existed || prev != v.Value) {
				return nil, &ApprovalRequiredError{Action: "env.secret_set", Name: v.Name}
			}
		}
	}
	if err := e.env.Set(appID, vars); err != nil {
		return nil, err
	}
	e.ensureFlags(appID, Names(vars))
	return &ReplaceResult{Vars: vars, Flags: flags}, nil
}

func (e *Env) ensureFlags(appID string, names []string) {
	if e.flags == nil {
		return
	}
	if err := e.flags.Ensure(appID, names); err != nil {
		slog.Error("persist env flags failed", "err", err, "app_id", appID)
	}
}

// ValidatePatch checks the shape of a Patch (names valid, no variable both set and unset,
// something to change) and returns the set of names it touches.
func ValidatePatch(p EnvPatch) (map[string]bool, error) {
	var fieldErrs []FieldError
	names := map[string]bool{}
	check := func(field, name string) {
		if err := store.ValidateEnvVarName(name); err != nil {
			fieldErrs = append(fieldErrs, FieldError{Field: field, Message: err.Error()})
			return
		}
		names[name] = true
	}
	for n := range p.Set {
		check("set", n)
	}
	for _, n := range p.Unset {
		check("unset", n)
		if _, both := p.Set[n]; both {
			fieldErrs = append(fieldErrs, FieldError{Field: "unset", Message: "A variable cannot be set and unset at once: " + n})
		}
	}
	for n := range p.Secret {
		check("secret", n)
	}
	if len(names) == 0 && len(fieldErrs) == 0 {
		fieldErrs = append(fieldErrs, FieldError{Message: "Nothing to change: give set, unset or secret"})
	}
	if len(fieldErrs) > 0 {
		return nil, &ValidationError{Fields: fieldErrs}
	}
	return names, nil
}

// Patch changes only the named variables (FR-012). dryRun answers the diff without saving.
// A scoped token that touches a secret variable (or lowers a secret flag) gets
// ErrApprovalRequired (FR-013).
func (e *Env) Patch(appID string, p EnvPatch, c Caller, dryRun bool) (*ConfigChange, error) {
	if err := e.requireApp(appID); err != nil {
		return nil, err
	}
	names, err := ValidatePatch(p)
	if err != nil {
		return nil, err
	}
	current, err := e.env.Get(appID)
	if err != nil {
		return nil, err
	}
	all := Names(current)
	for n := range names {
		all = append(all, n)
	}
	flags, err := e.resolveFlags(appID, all)
	if err != nil {
		return nil, err
	}
	if c.Scoped {
		// The first offending variable, by name, is the one proposeWith names.
		for _, n := range sortedKeys(p.Set) {
			if flags[n] || p.Secret[n] {
				return nil, &ApprovalRequiredError{Action: "env.secret_set", Name: n}
			}
		}
		for _, n := range sortedStrings(p.Unset) {
			if flags[n] {
				return nil, &ApprovalRequiredError{Action: "env.secret_unset", Name: n}
			}
		}
		for _, n := range sortedKeys(p.Secret) {
			if flags[n] && !p.Secret[n] {
				return nil, &ApprovalRequiredError{Action: "env.secret_unset", Name: n, Mode: "mark_non_secret"}
			}
		}
	}
	for n, secret := range p.Secret {
		flags[n] = secret
	}

	// The new list keeps the order of the current one; new variables go last, by name.
	remove := map[string]bool{}
	for _, n := range p.Unset {
		remove[n] = true
	}
	var result ConfigChange
	next := make([]store.EnvVar, 0, len(current)+len(p.Set))
	present := map[string]bool{}
	for _, v := range current {
		present[v.Name] = true
		switch {
		case remove[v.Name]:
			result.Diff = append(result.Diff, EnvDiffEntry{Name: v.Name, Change: "remove", Secret: flags[v.Name]})
			continue
		case p.Set[v.Name] != v.Value && hasKey(p.Set, v.Name):
			result.Diff = append(result.Diff, EnvDiffEntry{Name: v.Name, Change: "update", Secret: flags[v.Name]})
			v.Value = p.Set[v.Name]
		}
		next = append(next, v)
	}
	added := make([]string, 0)
	for n := range p.Set {
		if !present[n] {
			added = append(added, n)
		}
	}
	sort.Strings(added)
	for _, n := range added {
		result.Diff = append(result.Diff, EnvDiffEntry{Name: n, Change: "add", Secret: flags[n]})
		next = append(next, store.EnvVar{Name: n, Value: p.Set[n]})
	}
	if result.Diff == nil {
		result.Diff = []EnvDiffEntry{}
	}
	result.RequiresUnitApply = len(result.Diff) > 0
	result.RequiresRestart = len(result.Diff) > 0
	if dryRun {
		return &result, nil
	}
	if len(result.Diff) > 0 {
		if err := e.env.Set(appID, next); err != nil {
			return nil, err
		}
	}
	e.ensureFlags(appID, added)
	if e.flags != nil {
		for n, secret := range p.Secret {
			if err := e.flags.Set(appID, n, secret); err != nil {
				return nil, err
			}
		}
	}
	return &result, nil
}

// ApprovalRequiredError is ErrApprovalRequired with the proposal that would let the change
// through: the action (env.secret_set | env.secret_unset) and the variable it is about.
type ApprovalRequiredError struct {
	Action, Name string
	// Mode is "mark_non_secret" when the change lowers the secret flag of Name (env.secret_unset
	// then keeps the variable); empty = remove it.
	Mode string
}

func (e *ApprovalRequiredError) Error() string { return ErrApprovalRequired.Error() }

// Is makes errors.Is(err, ErrApprovalRequired) true.
func (e *ApprovalRequiredError) Is(target error) bool { return target == ErrApprovalRequired }

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

func hasKey(m map[string]string, k string) bool {
	_, ok := m[k]
	return ok
}

// Reveal returns the value of ONE secret variable (the caller has already checked that it
// is a session, Q14). ErrNotFound when the variable is absent or not a secret.
func (e *Env) Reveal(appID, name string) (string, error) {
	if err := e.requireApp(appID); err != nil {
		return "", err
	}
	vars, err := e.env.Get(appID)
	if err != nil {
		return "", err
	}
	flags, err := e.resolveFlags(appID, []string{name})
	if err != nil {
		return "", err
	}
	for _, v := range vars {
		if v.Name == name && flags[name] {
			return v.Value, nil
		}
	}
	return "", ErrNotFound
}
