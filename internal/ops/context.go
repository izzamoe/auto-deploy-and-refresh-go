package ops

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// Context answers "what may I do and what is here" for an agent (003 G, FR-038, FR-061,
// FR-065, NFR-013). It never widens access (FL1): apps outside the grant do not exist for
// the caller, secret values never leave, and the webhook secret is never shown.

// Grant is the credential of the caller, as the adaptor read it from the authenticated
// principal. A session or a legacy_full token is reported with every app ("*").
type Grant struct {
	TokenID     string // empty for a session
	TokenName   string
	TokenPrefix string
	Kind        string // legacy_full | scoped
	Scopes      []string
	AppIDs      []string // ["*"] = every app
	ExpiresAt   *time.Time
}

// Allows reports whether the grant reaches appID.
func (g Grant) Allows(appID string) bool {
	for _, id := range g.AppIDs {
		if id == "*" || id == appID {
			return true
		}
	}
	return false
}

// JobSummary is a job in short (OpenAPI JobSummary).
type JobSummary struct {
	JobID       string  `json:"jobId"`
	Tag         string  `json:"tag"`
	Status      string  `json:"status"`
	Trigger     string  `json:"trigger"`
	FailureCode *string `json:"failureCode,omitempty"`
	RolledBack  bool    `json:"rolledBack"`
	CreatedAt   string  `json:"createdAt"`
	FinishedAt  *string `json:"finishedAt"`
}

// SummaryOf builds the short view of a job.
func SummaryOf(d store.JobDetail) JobSummary {
	s := JobSummary{JobID: d.ID, Tag: d.Tag, Status: d.Status, Trigger: d.Trigger, RolledBack: d.RolledBack,
		CreatedAt: d.CreatedAt.UTC().Format(time.RFC3339)}
	if code := JobFailureCode(&d); code != "" {
		s.FailureCode = &code
	}
	if d.FinishedAt != nil {
		f := d.FinishedAt.UTC().Format(time.RFC3339)
		s.FinishedAt = &f
	}
	return s
}

// ServerInfo is the server section of the agent context.
type ServerInfo struct {
	Version        string `json:"version"`
	Goos           string `json:"goos"`
	Goarch         string `json:"goarch"`
	RustTarget     string `json:"rustTarget,omitempty"`
	PublicURL      string `json:"publicUrl,omitempty"`
	ListenExposure *bool  `json:"listenExposure,omitempty"`
}

// GrantView is the grant section of the agent context.
type GrantView struct {
	TokenName   string   `json:"tokenName,omitempty"`
	TokenPrefix string   `json:"tokenPrefix,omitempty"`
	Kind        string   `json:"kind"`
	Scopes      []string `json:"scopes"`
	AppIDs      []string `json:"appIds"`
	ExpiresAt   *string  `json:"expiresAt"`
}

// AgentApp is one app in the agent context.
type AgentApp struct {
	AppID        string      `json:"appId"`
	Name         string      `json:"name"`
	Enabled      bool        `json:"enabled"`
	InstalledTag *string     `json:"installedTag"`
	LastJob      *JobSummary `json:"lastJob,omitempty"`
}

// AgentContext is GET /admin/api/v1/context.
type AgentContext struct {
	Server           ServerInfo `json:"server"`
	Grant            GrantView  `json:"grant"`
	Apps             []AgentApp `json:"apps"`
	PendingProposals []any      `json:"pendingProposals"`
}

// AppInfo is the app section of the app context.
type AppInfo struct {
	AppID         string `json:"appId"`
	Name          string `json:"name"`
	Enabled       bool   `json:"enabled"`
	GithubRepo    string `json:"githubRepo"`
	ArtifactName  string `json:"artifactName"`
	ServiceName   string `json:"serviceName"`
	BinaryPath    string `json:"binaryPath"`
	RunAsUser     string `json:"runAsUser,omitempty"`
	Hardening     bool   `json:"hardening"`
	HealthURL     string `json:"healthUrl,omitempty"`
	RequireDigest bool   `json:"requireDigest"`
	UnitManaged   *bool  `json:"unitManaged,omitempty"`
}

// DriftPending says whether the unit on the host is behind the stored configuration.
type DriftPending struct {
	EnvChangedSinceUnitApply  bool `json:"envChangedSinceUnitApply"`
	ArgsChangedSinceUnitApply bool `json:"argsChangedSinceUnitApply"`
}

// ServiceInfo is the systemd state of the service.
type ServiceInfo struct {
	ActiveState string  `json:"activeState,omitempty"`
	SubState    string  `json:"subState,omitempty"`
	NRestarts   *int    `json:"nRestarts"`
	Since       *string `json:"since"`
}

// ReleaseInfo is one published release of the app's repo that carries its artifact.
// PublishedAt and HasDigest are reported only when the release source knows them.
type ReleaseInfo struct {
	Tag         string  `json:"tag"`
	PublishedAt *string `json:"publishedAt,omitempty"`
	HasArtifact bool    `json:"hasArtifact"`
	HasDigest   *bool   `json:"hasDigest,omitempty"`
}

// WebhookInfo tells CI where to send the deploy trigger; it never carries the secret.
type WebhookInfo struct {
	URL    string `json:"url"`
	Header string `json:"header,omitempty"`
}

// BuildInfo tells an agent what the host runs, to build the right artifact.
type BuildInfo struct {
	HostGoarch   string `json:"hostGoarch,omitempty"`
	RustTarget   string `json:"rustTarget,omitempty"`
	BuildCommand string `json:"buildCommand,omitempty"`
}

// AppContext is GET /admin/api/v1/apps/{appId}/context.
type AppContext struct {
	App          AppInfo       `json:"app"`
	InstalledTag *string       `json:"installedTag"`
	Env          []EnvVarView  `json:"env"`
	Args         []string      `json:"args"`
	DriftPending *DriftPending `json:"driftPending,omitempty"`
	Service      ServiceInfo   `json:"service"`
	RecentJobs   []JobSummary  `json:"recentJobs"`
	Releases     []ReleaseInfo `json:"releases,omitempty"`
	Webhook      WebhookInfo   `json:"webhook"`
	Build        BuildInfo     `json:"build"`
	CISnippet    string        `json:"ciSnippet,omitempty"`
	CacheBytes   *int64        `json:"cacheBytes,omitempty"`
}

// ContextConfig carries what the context needs beyond the stores. Every hook is optional.
type ContextConfig struct {
	Version   string
	PublicURL string // the server's public origin; empty = derived from the request (Caller.BaseURL)
	// ListenExposure: the server listens on a non-loopback address although
	// TRUSTED_PROXY_CIDRS is set (FR-065). Reported in the detailed context only.
	ListenExposure bool
	// Inspect and Service read the host; the defaults read the unit file and systemd.
	Inspect func(store.App) deploy.UnitInspection
	Service func(serviceName string) deploy.ServiceDetails
	// Releases lists the releases of the app's repo that carry its artifact (best effort:
	// an error leaves the field out).
	Releases func(ctx context.Context, app store.App) ([]ReleaseInfo, error)
	// CacheBytes is the disk used by the release cache of the app (NFR-013).
	CacheBytes func(appID string) int64
	// Proposals lists the pending proposals visible to the grant (phase 2, T076).
	Proposals func(g Grant) []any
	// Now is the clock (tests).
	Now func() time.Time
}

// Context builds the agent and app contexts.
type Context struct {
	apps  *store.AppStore
	queue *store.DeployQueue
	env   *store.AppEnvStore
	flags *store.EnvFlagsStore
	args  *store.AppArgsStore
	cfg   ContextConfig
}

// NewContext builds the context operations.
func NewContext(apps *store.AppStore, queue *store.DeployQueue, env *store.AppEnvStore, flags *store.EnvFlagsStore, args *store.AppArgsStore, cfg ContextConfig) *Context {
	if cfg.Inspect == nil {
		cfg.Inspect = deploy.InspectUnit
	}
	if cfg.Service == nil {
		cfg.Service = deploy.InspectService
	}
	return &Context{apps: apps, queue: queue, env: env, flags: flags, args: args, cfg: cfg}
}

// rustTarget is the Rust target triple of the host (musl: a static binary runs on any
// distribution; see the T072 report, [NEEDS CLARIFICATION] gnu vs musl).
func rustTarget() string {
	if runtime.GOOS != "linux" {
		return ""
	}
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64-unknown-linux-musl"
	case "arm64":
		return "aarch64-unknown-linux-musl"
	}
	return ""
}

func ptr[T any](v T) *T { return &v }

// Agent is the grant of the caller and the apps it may see. detailed adds listenExposure.
func (c *Context) Agent(g Grant, detailed bool) (*AgentContext, error) {
	apps, err := c.apps.List()
	if err != nil {
		return nil, err
	}
	srv := ServerInfo{Version: c.cfg.Version, Goos: runtime.GOOS, Goarch: runtime.GOARCH, RustTarget: rustTarget(), PublicURL: c.cfg.PublicURL}
	if detailed {
		srv.ListenExposure = ptr(c.cfg.ListenExposure)
	}
	out := &AgentContext{Server: srv, Apps: []AgentApp{}, PendingProposals: []any{}}
	out.Grant = GrantView{TokenName: g.TokenName, TokenPrefix: g.TokenPrefix, Kind: g.Kind,
		Scopes: append([]string{}, g.Scopes...), AppIDs: append([]string{}, g.AppIDs...)}
	if g.ExpiresAt != nil {
		out.Grant.ExpiresAt = ptr(g.ExpiresAt.UTC().Format(time.RFC3339))
	}
	for _, a := range apps {
		if !g.Allows(a.ID) {
			continue
		}
		item := AgentApp{AppID: a.ID, Name: a.Name, Enabled: a.Enabled}
		tag, err := c.queue.InstalledTag(a.ID)
		if err != nil {
			return nil, err
		}
		if tag != "" {
			item.InstalledTag = &tag
		}
		last, err := c.queue.RecentDetails(a.ID, 1)
		if err != nil {
			return nil, err
		}
		if len(last) == 1 {
			s := SummaryOf(last[0])
			item.LastJob = &s
		}
		out.Apps = append(out.Apps, item)
	}
	if c.cfg.Proposals != nil {
		if p := c.cfg.Proposals(g); p != nil {
			out.PendingProposals = p
		}
	}
	return out, nil
}

// AppFor is App for a caller with a grant: an app outside the grant is ErrNotFound.
func (c *Context) AppFor(ctx context.Context, g Grant, appID string, caller Caller, detailed bool) (*AppContext, error) {
	if !g.Allows(appID) {
		return nil, ErrNotFound
	}
	return c.App(ctx, appID, caller, detailed)
}

// App is everything an agent needs to know about one app. detailed adds cacheBytes.
func (c *Context) App(ctx context.Context, appID string, caller Caller, detailed bool) (*AppContext, error) {
	a, err := c.apps.Get(appID)
	if err != nil || a == nil {
		return nil, ErrNotFound
	}
	vars, err := c.env.Get(appID)
	if err != nil {
		return nil, fmt.Errorf("load env: %w", err)
	}
	var argList []string
	if c.args != nil {
		if argList, err = c.args.Get(appID); err != nil {
			return nil, fmt.Errorf("load args: %w", err)
		}
	}
	names := Names(vars)
	flagOf := map[string]bool{}
	if c.flags != nil {
		if flagOf, err = c.flags.Resolve(appID, names); err != nil {
			return nil, fmt.Errorf("load env flags: %w", err)
		}
	} else {
		for _, n := range names {
			flagOf[n] = store.DefaultEnvSecret(n)
		}
	}

	withRuntime := *a
	withRuntime.EnvVars, withRuntime.Args = vars, argList
	insp := c.cfg.Inspect(withRuntime)

	out := &AppContext{
		App: AppInfo{AppID: a.ID, Name: a.Name, Enabled: a.Enabled, GithubRepo: a.GithubRepo, ArtifactName: a.ArtifactName,
			ServiceName: a.ServiceName, BinaryPath: a.BinaryPath, RunAsUser: a.RunAsUser, Hardening: a.Hardening,
			HealthURL: a.HealthURL, RequireDigest: a.RequireDigest, UnitManaged: ptr(insp.Managed)},
		Env:  Views(vars, flagOf, caller.Scoped),
		Args: append([]string{}, argList...),
	}
	if out.Args == nil {
		out.Args = []string{}
	}
	if insp.Present {
		out.DriftPending = &DriftPending{EnvChangedSinceUnitApply: insp.EnvFileDrift, ArgsChangedSinceUnitApply: insp.UnitDrift}
	}
	if tag, err := c.queue.InstalledTag(appID); err != nil {
		return nil, err
	} else if tag != "" {
		out.InstalledTag = &tag
	}
	recent, err := c.queue.RecentDetails(appID, 5)
	if err != nil {
		return nil, err
	}
	out.RecentJobs = make([]JobSummary, 0, len(recent))
	for _, d := range recent {
		out.RecentJobs = append(out.RecentJobs, SummaryOf(d))
	}
	sd := c.cfg.Service(a.ServiceName)
	out.Service = ServiceInfo{ActiveState: sd.ActiveState, SubState: sd.SubState, NRestarts: sd.NRestarts}
	if sd.Since != nil {
		out.Service.Since = ptr(sd.Since.UTC().Format(time.RFC3339))
	}
	if c.cfg.Releases != nil {
		rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		if rel, err := c.cfg.Releases(rctx, *a); err == nil {
			if len(rel) > 10 {
				rel = rel[:10]
			}
			out.Releases = rel
		}
		cancel()
	}
	base := strings.TrimRight(c.cfg.PublicURL, "/")
	if base == "" {
		base = strings.TrimRight(caller.BaseURL, "/")
	}
	out.Webhook = WebhookInfo{URL: base + "/webhook", Header: "Authorization: Bearer <the app's webhook secret>"}
	out.Build = BuildInfo{HostGoarch: runtime.GOARCH, RustTarget: rustTarget()}
	if out.Build.RustTarget != "" {
		out.Build.BuildCommand = "cargo build --release --target " + out.Build.RustTarget
	}
	out.CISnippet = ciSnippet(base, a.Provider)
	if detailed && c.cfg.CacheBytes != nil {
		out.CacheBytes = ptr(c.cfg.CacheBytes(appID))
	}
	return out, nil
}

// ciSnippet is the CI recipe that deploys and then waits for the job (contracts/deploy-token-jobs.md
// §5). It names DEPLOY_URL and DEPLOY_TOKEN as variables of the CI; it never carries the secret.
func ciSnippet(base, provider string) string {
	url := "$DEPLOY_URL"
	if base != "" {
		url = base
	}
	// The Idempotency-Key must be unique per pipeline run of the app's CI: GitHub Actions and
	// GitLab CI name the run differently (an empty key would make every run a replay of the first).
	runKey := "$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT"
	if store.NormalizeProvider(provider) == store.ProviderGitLab {
		runKey = "$CI_PIPELINE_ID-$CI_JOB_ID"
	}
	return strings.NewReplacer("URL", url, "RUNKEY", runKey).Replace(`resp=$(curl -fsS -X POST "URL/webhook" \
  -H "Authorization: Bearer $DEPLOY_TOKEN" -H "Content-Type: application/json" \
  -H "Idempotency-Key: RUNKEY" \
  -d "{\"tag\":\"$TAG\"}")
job=$(jq -r .jobId <<<"$resp")
deadline=$((SECONDS+900))
while :; do
  [ $SECONDS -ge $deadline ] && { echo "timeout waiting for job $job"; exit 1; }
  st=$(curl -sS --fail-with-body --max-time 60 "URL/deploy/v1/jobs/$job/wait?timeout=25" \
        -H "Authorization: Bearer $DEPLOY_TOKEN") || { sleep 5; continue; }
  [ "$(jq -r .terminal <<<"$st")" = true ] && break
done
echo "$st" | jq .
[ "$(jq -r .status <<<"$st")" = succeeded ] || { echo "deploy failed: $(jq -r .failureCode <<<"$st")"; exit 1; }
`)
}
