package admin

import (
	"log/slog"

	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/redact"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// SecretSource gives the read paths a redactor that knows the secret env values of an app
// (003 E: FR-016, FR-069). Logs, job logs and job error messages go through it for every
// caller, the server's own journal with the secrets of every app.
type SecretSource interface {
	Redactor(appID string) *redact.Redactor
	RedactorAll() *redact.Redactor
}

// EnvSecretSource reads the secret values from the env store and the secret flags.
type EnvSecretSource struct {
	apps  *store.AppStore
	env   *store.AppEnvStore
	flags *store.EnvFlagsStore
}

// NewEnvSecretSource builds the source; flags nil = the default flag from each name.
func NewEnvSecretSource(apps *store.AppStore, env *store.AppEnvStore, flags *store.EnvFlagsStore) *EnvSecretSource {
	return &EnvSecretSource{apps: apps, env: env, flags: flags}
}

func (s *EnvSecretSource) secretsOf(appID string) []redact.Secret {
	vars, err := s.env.Get(appID)
	if err != nil {
		// The patterns still apply; a read must not fail because the env is unreadable.
		slog.Warn("redact: load env failed; redacting patterns only", "app", appID, "err", err)
		return nil
	}
	names := ops.Names(vars)
	var flags map[string]bool
	if s.flags != nil {
		if flags, err = s.flags.Resolve(appID, names); err != nil {
			slog.Warn("redact: load env flags failed; treating every variable as secret", "app", appID, "err", err)
			flags = nil
		}
	}
	out := make([]redact.Secret, 0, len(vars))
	for _, v := range vars {
		secret := store.DefaultEnvSecret(v.Name)
		if flags != nil {
			secret = flags[v.Name]
		} else if s.flags != nil {
			secret = true // fail safe: the flags could not be read
		}
		if secret {
			out = append(out, redact.Secret{Name: v.Name, Value: v.Value})
		}
	}
	return out
}

// Redactor is the redactor of one app.
func (s *EnvSecretSource) Redactor(appID string) *redact.Redactor {
	return redact.New(s.secretsOf(appID)...)
}

// RedactorAll knows the secrets of every app (the server's own journal).
func (s *EnvSecretSource) RedactorAll() *redact.Redactor {
	list, err := s.apps.List()
	if err != nil {
		slog.Warn("redact: list apps failed; redacting patterns only", "err", err)
		return redact.New()
	}
	var all []redact.Secret
	for _, a := range list {
		all = append(all, s.secretsOf(a.ID)...)
	}
	return redact.New(all...)
}

// redactorFor returns the app's redactor, or the patterns-only one without a source.
func redactorFor(src SecretSource, appID string) *redact.Redactor {
	if src == nil {
		return redact.New()
	}
	return src.Redactor(appID)
}

func redactorAll(src SecretSource) *redact.Redactor {
	if src == nil {
		return redact.New()
	}
	return src.RedactorAll()
}

// redactJobs removes secrets from the errorMsg of job responses (each with its app's
// redactor, built once per app).
func redactJobs(src SecretSource, jobs []adminAPIJobResponse) {
	cache := map[string]*redact.Redactor{}
	for i := range jobs {
		if jobs[i].ErrorMsg == "" {
			continue
		}
		r, ok := cache[jobs[i].AppID]
		if !ok {
			r = redactorFor(src, jobs[i].AppID)
			cache[jobs[i].AppID] = r
		}
		jobs[i].ErrorMsg = r.Redact(jobs[i].ErrorMsg)
	}
}
