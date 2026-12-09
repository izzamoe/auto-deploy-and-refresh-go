package main

import (
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/izzamoe/auto-deploy/internal/admin"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/llmstxt"
	"github.com/izzamoe/auto-deploy/internal/mcp"
	"github.com/izzamoe/auto-deploy/internal/webhook"
)

// Deps is everything RegisterAll mounts. main builds it from the real stores; tests
// build it with fakes (or nil handlers: registration only takes method values).
type Deps struct {
	AuthMW     app.HandlerFunc
	PublicPage app.HandlerFunc
	ClientIPs  *auth.ClientIPResolver
	Admission  webhook.Admitter
	// DeployJobs serves /deploy/v1/jobs/* (003 FR-025); its Limits are ignored: RegisterAll
	// shares one failure window between /webhook and /deploy/v1.
	DeployJobs webhook.JobsConfig
	// Idempotency stores Idempotency-Key answers of /webhook (003 FR-029a); nil = off.
	Idempotency httpx.IdempotencyStore

	Session     *admin.SessionHandler
	Tokens      *admin.TokensHandler
	EventHub    *admin.AdminEventHub
	Account     *admin.AccountHandler
	Telegram    *admin.TelegramConfigHandler
	GitHub      *admin.GitHubConfigHandler
	GitLab      *admin.GitLabConfigHandler // specs/003 PR #4: per-app GitLab release provider
	AppEnv      *admin.AppEnvHandler
	AppArgs     *admin.AppArgsHandler
	AdminAPI    *admin.AdminAPIHandler
	Releases    *admin.ReleasesHandler
	ServiceUnit *admin.ServiceUnitAdminHandler
	SystemLogs  *admin.SystemLogsHandler
	Audit       *admin.AuditHandler     // 003 FR-019
	Jobs        *admin.JobsHandler      // 003 FR-024, FR-026
	Context     *admin.ContextHandler   // 003 FR-038
	Proposals   *admin.ProposalsHandler // 003 FR-030..FR-037
	Manifests   *admin.ManifestsHandler // 003 FR-055
	// Outgoing serves /outgoing-webhooks (003 FR-058).
	Outgoing *admin.OutgoingWebhooksHandler
	// Changelog serves GET /changelog (addendum 003-C).
	Changelog *admin.ChangelogHandler
	MCP       *mcp.Server // 003 FR-037: POST /mcp
}

// RegisterAll mounts every HTTP route of the server (NC-03). It is the single source
// of the production route set: main uses it, and the route enumeration tests
// (route↔OpenAPI contract, route↔scope registry) build an engine with it.
//
// Order matters: the pre-v1 aliases are created from the routes registered before
// them, and the static admin shell is the last catch-all.
func RegisterAll(h *server.Hertz, d Deps) {
	admin.RegisterSessionRoutesHertz(h, d.Session, d.AuthMW)
	admin.RegisterTokenRoutesHertz(h, d.Tokens, d.AuthMW)
	deployLimits := webhook.NewLimits(d.ClientIPs) // failed secrets of /webhook and /deploy/v1 count together
	deployLimits.Idempotency = d.Idempotency       // nil: Idempotency-Key ignored
	h.POST("/webhook", webhook.HandlerWithLimits(d.Admission, deployLimits))
	jobs := d.DeployJobs
	jobs.Limits = deployLimits
	getJob, waitJob := webhook.JobHandlers(jobs)
	h.GET("/deploy/v1/jobs/:jobId", getJob)
	h.GET("/deploy/v1/jobs/:jobId/wait", waitJob)
	llmstxt.RegisterRoutesHertz(h)
	admin.RegisterAdminEventRoutesHertz(h, d.EventHub, d.AuthMW)
	admin.RegisterAccountRoutesHertz(h, d.Account, d.AuthMW)
	admin.RegisterTelegramRoutesHertz(h, d.Telegram, d.AuthMW)
	admin.RegisterGitHubRoutesHertz(h, d.GitHub, d.AuthMW)
	admin.RegisterGitLabRoutesHertz(h, d.GitLab, d.AuthMW)
	admin.RegisterAppEnvRoutesHertz(h, d.AppEnv, d.AuthMW)
	admin.RegisterAppArgsRoutesHertz(h, d.AppArgs, d.AuthMW)
	admin.RegisterAdminAPIRoutesHertz(h, d.AdminAPI, d.AuthMW)
	admin.RegisterReleasesRoutesHertz(h, d.Releases, d.AuthMW)
	admin.RegisterServiceUnitRoutesHertz(h, d.ServiceUnit, d.AuthMW)
	admin.RegisterSystemRoutesHertz(h, d.SystemLogs, d.AuthMW)
	admin.RegisterAuditRoutesHertz(h, d.Audit, d.AuthMW)
	admin.RegisterJobRoutesHertz(h, d.Jobs, d.AuthMW)
	admin.RegisterContextRoutesHertz(h, d.Context, d.AuthMW)
	admin.RegisterProposalRoutesHertz(h, d.Proposals, d.AuthMW)
	admin.RegisterManifestRoutesHertz(h, d.Manifests, d.AuthMW)
	admin.RegisterOutgoingWebhookRoutesHertz(h, d.Outgoing, d.AuthMW)
	admin.RegisterChangelogRoutesHertz(h, d.Changelog, d.AuthMW)
	// /mcp has no AuthMW: the endpoint checks its own Bearer token (internal/mcp).
	h.POST("/mcp", d.MCP.Handle)
	h.GET("/mcp", d.MCP.NotAllowed)
	h.DELETE("/mcp", d.MCP.NotAllowed)
	// Pre-v1 paths stay for ONE release as deprecated aliases of the v1 routes (Q-7);
	// register them after every v1 route.
	admin.RegisterLegacyAPIAliases(h, d.AuthMW)
	admin.RegisterAdminStaticRoutesHertz(h, d.PublicPage)
}
