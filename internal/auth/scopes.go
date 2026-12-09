package auth

import "strings"

// Scopes of a scoped API token (FR-002): a closed, flat set. No scope implies another
// (research R-C1), and none of them lets a token read a secret value.
const (
	ScopeAppsRead     = "apps:read"
	ScopeLogsRead     = "logs:read"
	ScopeDeploy       = "deploy"
	ScopeConfigWrite  = "config:write"
	ScopeSecretsWrite = "secrets:write"
	ScopeDangerous    = "dangerous"
	ScopeAuditRead    = "audit:read"
)

// AllScopes lists the closed scope set in contract order (OpenAPI Scope enum).
func AllScopes() []string {
	return []string{ScopeAppsRead, ScopeLogsRead, ScopeDeploy, ScopeConfigWrite, ScopeSecretsWrite, ScopeDangerous, ScopeAuditRead}
}

// ValidScope reports whether s is one of the seven scopes.
func ValidScope(s string) bool {
	for _, v := range AllScopes() {
		if v == s {
			return true
		}
	}
	return false
}

// AppFrom says where the app a request acts on comes from, to check it against the
// token's app ids.
type AppFrom int

const (
	// AppFromNone: the route is not about one app (lists are filtered by the handler).
	AppFromNone AppFrom = iota
	// AppFromPath: the app id is the path parameter RouteScope.Param.
	AppFromPath
	// AppFromJob: the path parameter RouteScope.Param is a job id; the app is the job's.
	AppFromJob
	// AppFromProposal: the path parameter is a proposal id (phase 2).
	AppFromProposal
)

// RouteScope is the authorization decision of one route template for a scoped token.
// Sessions and legacy_full tokens are not restricted by it (v1.18.0 behaviour, FR-007).
type RouteScope struct {
	// Scope is the scope the token needs; ScopeAny means any authenticated principal
	// (only the 404 catch-alls, which reveal nothing).
	Scope   string
	AppFrom AppFrom
	Param   string // path parameter for AppFromPath/AppFromJob/AppFromProposal
	// Dangerous: a scoped token never runs this route directly; it gets 403
	// approval_required and may propose the action instead (FR-030, FR-031).
	// DangerousParam narrows that to one value of a path parameter ("action=stop").
	Dangerous      bool
	DangerousParam string
	ProposalAction string // contracts/proposals.md §1
	// BodyDependent: the handler applies a second, body-dependent rule for scoped
	// tokens (PUT env: secrets need secrets:write and approval, FR-012/FR-013).
	BodyDependent bool
}

// ScopeAny marks a route that any authenticated principal may call.
const ScopeAny = ""

// RouteClass is how a route is authorized.
type RouteClass int

const (
	// ClassScoped: in ScopeRegistry; sessions and legacy_full tokens pass, scoped
	// tokens need the scope (and the app).
	ClassScoped RouteClass = iota + 1
	// ClassPublic: no authentication (login, llms.txt, the static admin shell).
	ClassPublic
	// ClassSessionOnly: a browser session only; every API token is refused (FR-009).
	ClassSessionOnly
	// ClassWebhookSecret: authenticated by the per-app webhook secret in the handler.
	ClassWebhookSecret
	// ClassLegacyOnly: sessions and legacy_full tokens; scoped tokens are refused
	// (pre-v1 aliases, protocol-2 event path, system log, global settings reads).
	ClassLegacyOnly
)

func k(method, path string) string { return method + " " + path }

const v1 = "/admin/api/v1"

// ScopeRegistry maps "METHOD /template" (Hertz FullPath) to its decision for scoped
// tokens (research R-C2; route list evidence-code-auth.md §4; dangerous actions
// contracts/proposals.md §1; MCP tool scopes contracts/mcp-tools.md §3).
var ScopeRegistry = map[string]RouteScope{
	// Reads (apps:read). Env and the unit preview mask secrets for scoped tokens
	// (FR-011, FR-015).
	k("GET", v1+"/apps"):                          {Scope: ScopeAppsRead},
	k("GET", v1+"/stats"):                         {Scope: ScopeAppsRead},
	k("GET", v1+"/history"):                       {Scope: ScopeAppsRead},
	k("GET", v1+"/apps/:id"):                      {Scope: ScopeAppsRead, AppFrom: AppFromPath, Param: "id"},
	k("GET", v1+"/apps/:id/env"):                  {Scope: ScopeAppsRead, AppFrom: AppFromPath, Param: "id"},
	k("GET", v1+"/apps/:id/args"):                 {Scope: ScopeAppsRead, AppFrom: AppFromPath, Param: "id"},
	k("GET", v1+"/apps/:id/releases"):             {Scope: ScopeAppsRead, AppFrom: AppFromPath, Param: "id"},
	k("GET", v1+"/apps/:id/service-unit/preview"): {Scope: ScopeAppsRead, AppFrom: AppFromPath, Param: "id"},
	k("GET", v1+"/apps/:id/service/status"):       {Scope: ScopeAppsRead, AppFrom: AppFromPath, Param: "id"},
	k("GET", v1+"/apps/:id/context"):              {Scope: ScopeAppsRead, AppFrom: AppFromPath, Param: "id"},    // FR-038
	k("GET", v1+"/apps/:id/diagnose"):             {Scope: ScopeAppsRead, AppFrom: AppFromPath, Param: "id"},    // FR-040 (the log needs logs:read, the handler checks)
	k("POST", v1+"/feedback"):                     {Scope: ScopeAny},                                            // FR-060: any valid credential
	k("GET", v1+"/context"):                       {Scope: ScopeAny},                                            // FR-038: any valid credential orients itself
	k("GET", v1+"/jobs/:job_id"):                  {Scope: ScopeAppsRead, AppFrom: AppFromJob, Param: "job_id"}, // FR-024
	k("GET", v1+"/jobs/:job_id/wait"):             {Scope: ScopeAppsRead, AppFrom: AppFromJob, Param: "job_id"}, // FR-026
	k("GET", v1+"/changelog"):                     {Scope: ScopeAppsRead},                                       // addendum 003-C FR-C02: the build's release notes
	// Event socket: protocol 3 only for scoped tokens, filtered per app (R-C4, R-C5).
	k("GET", "/admin/events/v1/ws"): {Scope: ScopeAppsRead},

	// Audit (audit:read): rows of the token's apps only (FR-019, FR-004).
	k("GET", v1+"/audit"): {Scope: ScopeAuditRead},

	// Logs (logs:read): app and job logs carry text the app printed.
	k("GET", v1+"/apps/:id/logs"):     {Scope: ScopeLogsRead, AppFrom: AppFromPath, Param: "id"},
	k("GET", v1+"/jobs/:job_id/logs"): {Scope: ScopeLogsRead, AppFrom: AppFromJob, Param: "job_id"},

	// Deploy (deploy). The retry route takes a JOB id in :id (admin_api.go:1047).
	k("POST", v1+"/apps/:id/deploy"):     {Scope: ScopeDeploy, AppFrom: AppFromPath, Param: "id"},
	k("POST", v1+"/apps/:id/rollback"):   {Scope: ScopeDeploy, AppFrom: AppFromPath, Param: "id"}, // FR-044
	k("POST", v1+"/history/:id/retry"):   {Scope: ScopeDeploy, AppFrom: AppFromJob, Param: "id"},
	k("POST", v1+"/jobs/:job_id/cancel"): {Scope: ScopeDeploy, AppFrom: AppFromJob, Param: "job_id"},
	k("POST", v1+"/apps/:app_id/cancel"): {Scope: ScopeDeploy, AppFrom: AppFromPath, Param: "app_id"},

	// Configuration (config:write). Service start/restart is config:write
	// (mcp-tools.md autodeploy_service); stop is a dangerous action (service.stop).
	k("PUT", v1+"/apps/:id/env"):              {Scope: ScopeConfigWrite, AppFrom: AppFromPath, Param: "id", BodyDependent: true},
	k("PATCH", v1+"/apps/:id/env"):            {Scope: ScopeConfigWrite, AppFrom: AppFromPath, Param: "id", BodyDependent: true},
	k("POST", v1+"/apps/:id/config/apply"):    {Scope: ScopeConfigWrite, AppFrom: AppFromPath, Param: "id", BodyDependent: true}, // FR-049: secret names in the body go through approval
	k("PUT", v1+"/apps/:id/args"):             {Scope: ScopeConfigWrite, AppFrom: AppFromPath, Param: "id"},
	k("POST", v1+"/apps/:id/toggle"):          {Scope: ScopeConfigWrite, AppFrom: AppFromPath, Param: "id"},
	k("POST", v1+"/apps/:id/service/:action"): {Scope: ScopeConfigWrite, AppFrom: AppFromPath, Param: "id", DangerousParam: "action=stop", ProposalAction: "service.stop"},
	// PUT /apps/:id can change binaryPath/serviceName/githubRepo/artifactName
	// (app.update_sensitive). Until the proposal flow splits safe from sensitive
	// fields (phase 2, T075/T076) every scoped update goes through approval.
	k("PUT", v1+"/apps/:id"): {Scope: ScopeConfigWrite, AppFrom: AppFromPath, Param: "id", Dangerous: true, ProposalAction: "app.update_sensitive"},

	// Dangerous actions: a scoped token gets 403 approval_required (FR-030, FR-031).
	k("POST", v1+"/apps"):                           {Scope: ScopeDangerous, Dangerous: true, ProposalAction: "app.create"},
	k("DELETE", v1+"/apps/:id"):                     {Scope: ScopeDangerous, AppFrom: AppFromPath, Param: "id", Dangerous: true, ProposalAction: "app.delete"},
	k("POST", v1+"/apps/:id/webhook-secret/rotate"): {Scope: ScopeDangerous, AppFrom: AppFromPath, Param: "id", Dangerous: true, ProposalAction: "webhook_secret.rotate"},
	k("POST", v1+"/apps/:id/service-unit/apply"):    {Scope: ScopeDangerous, AppFrom: AppFromPath, Param: "id", Dangerous: true, ProposalAction: "service_unit.apply"},
	k("POST", v1+"/github"):                         {Scope: ScopeDangerous, Dangerous: true, ProposalAction: "github.config"},
	// PR #4 GitLab settings: where GitLab apps are downloaded from and with which token, the
	// same class as the GitHub settings.
	k("PUT", v1+"/settings/gitlab"): {Scope: ScopeDangerous, Dangerous: true, ProposalAction: "gitlab.config"},
	k("POST", v1+"/telegram"):       {Scope: ScopeDangerous, Dangerous: true, ProposalAction: "telegram.config"},
	// Outgoing webhooks (003 P, FR-058): creating or deleting one sends the owner's events to a URL,
	// so a scoped token proposes outgoing_webhook.config. The list is the owner's (LegacyOnlyRoutes).
	k("POST", v1+"/outgoing-webhooks"):              {Scope: ScopeDangerous, Dangerous: true, ProposalAction: "outgoing_webhook.config"},
	k("DELETE", v1+"/outgoing-webhooks/:webhookId"): {Scope: ScopeDangerous, Dangerous: true, ProposalAction: "outgoing_webhook.config"},

	// Proposals (003 F, contracts/proposals.md §3). Creating needs dangerous, or secrets:write
	// for the secret variable actions: a rule on the ACTION, so internal/ops decides it. Execute
	// re-checks the same scope and the app grant against the creator token. approve and reject
	// are session-only (SessionOnlyRoutes).
	k("POST", v1+"/proposals"):                      {Scope: ScopeAny},
	k("GET", v1+"/proposals"):                       {Scope: ScopeAppsRead},
	k("GET", v1+"/proposals/:proposal_id"):          {Scope: ScopeAppsRead},
	k("POST", v1+"/proposals/:proposal_id/execute"): {Scope: ScopeAny},

	// Manifests (003 L, FR-055): a plan only reads (apps:read; the apps it names must be in the
	// grant, which internal/ops checks because the app comes from the body); applying changes
	// settings (config:write) and turns the sensitive part into a proposal, which needs the
	// dangerous scope: internal/ops decides that per plan.
	k("POST", v1+"/manifests/plan"):  {Scope: ScopeAppsRead},
	k("POST", v1+"/manifests/apply"): {Scope: ScopeConfigWrite},

	// 404 catch-alls of the v1 namespace: they reveal nothing.
	k("GET", v1):             {Scope: ScopeAny},
	k("POST", v1):            {Scope: ScopeAny},
	k("PUT", v1):             {Scope: ScopeAny},
	k("PATCH", v1):           {Scope: ScopeAny},
	k("DELETE", v1):          {Scope: ScopeAny},
	k("GET", v1+"/*path"):    {Scope: ScopeAny},
	k("POST", v1+"/*path"):   {Scope: ScopeAny},
	k("PUT", v1+"/*path"):    {Scope: ScopeAny},
	k("PATCH", v1+"/*path"):  {Scope: ScopeAny},
	k("DELETE", v1+"/*path"): {Scope: ScopeAny},
}

// PublicRoutes need no authentication.
var PublicRoutes = map[string]bool{
	k("POST", v1+"/session"):                 true, // login
	k("GET", "/llms.txt"):                    true,
	k("GET", "/llms-full.txt"):               true,
	k("GET", "/llms/07-agent-operations.md"): true, // 003 Q: the agent guide as markdown
	k("GET", "/admin"):                       true,
	k("HEAD", "/admin"):                      true,
	k("GET", "/admin/*path"):                 true,
	k("HEAD", "/admin/*path"):                true,
	// 003 G: /mcp authenticates itself (a Bearer scoped token only; no session, no cookie, no
	// legacy_full) because its refusals are JSON-RPC errors with their own challenge. GET and
	// DELETE are answered 405.
	k("POST", "/mcp"):   true,
	k("GET", "/mcp"):    true,
	k("DELETE", "/mcp"): true,
}

// SessionOnlyRoutes refuse every API token, legacy_full included (FR-009).
var SessionOnlyRoutes = map[string]bool{
	k("GET", v1+"/session"):                      true,
	k("DELETE", v1+"/session"):                   true,
	k("GET", v1+"/tokens"):                       true,
	k("POST", v1+"/tokens"):                      true,
	k("DELETE", v1+"/tokens/:id"):                true,
	k("GET", v1+"/account"):                      true,
	k("POST", v1+"/account/password"):            true,
	k("POST", v1+"/account/username"):            true,
	k("POST", v1+"/account/sessions/revoke-all"): true,
	k("POST", v1+"/apps/:id/env/:name/reveal"):   true, // FR-011, Q14
	// The owner decides proposals; a token never approves what it proposed (FR-033).
	k("POST", v1+"/proposals/:proposal_id/approve"): true,
	k("POST", v1+"/proposals/:proposal_id/reject"):  true,
}

// WebhookSecretRoutes authenticate with the per-app webhook secret in the handler.
var WebhookSecretRoutes = map[string]bool{
	k("POST", "/webhook"): true,
	// 003 FR-025: CI reads and waits for its own app's jobs with the same secret.
	k("GET", "/deploy/v1/jobs/:jobId"):      true,
	k("GET", "/deploy/v1/jobs/:jobId/wait"): true,
}

// LegacyOnlyRoutes serve sessions and legacy_full tokens only; a scoped token gets 403
// forbidden. The pre-v1 alias namespace /admin/api/* is classified by prefix (its
// routes are created at runtime from the v1 routes, R-C4).
var LegacyOnlyRoutes = map[string]bool{
	k("GET", v1+"/system/logs"):  true, // the server's own journal (FR-071, Q24)
	k("GET", "/admin/events/ws"): true, // pre-v1 event path (protocol 2 by default)
	// Global settings are not about one app; the WS settings topic is session-only too
	// (internal/events/topics.go). Their changes are dangerous actions (registry).
	k("GET", v1+"/github"):            true,
	k("GET", v1+"/settings/gitlab"):   true, // PR #4
	k("GET", v1+"/telegram"):          true,
	k("GET", v1+"/outgoing-webhooks"): true, // 003 P: the owner's URLs (a token may be in a query)
}

// legacyAlias reports whether template is in the pre-v1 namespace /admin/api/*.
func legacyAlias(template string) bool {
	if template == v1 || strings.HasPrefix(template, v1+"/") {
		return false
	}
	return template == "/admin/api" || strings.HasPrefix(template, "/admin/api/")
}

// ClassifyRoute returns how the route "METHOD template" is authorized; ok=false means
// nobody decided, and a scoped token is then denied (default deny, FR-003).
func ClassifyRoute(method, template string) (RouteClass, bool) {
	key := k(method, template)
	switch {
	case PublicRoutes[key]:
		return ClassPublic, true
	case SessionOnlyRoutes[key]:
		return ClassSessionOnly, true
	case WebhookSecretRoutes[key]:
		return ClassWebhookSecret, true
	case LegacyOnlyRoutes[key], legacyAlias(template):
		return ClassLegacyOnly, true
	}
	if _, ok := ScopeRegistry[key]; ok {
		return ClassScoped, true
	}
	return 0, false
}

// Lookup returns the registry entry of a route.
func Lookup(method, template string) (RouteScope, bool) {
	rs, ok := ScopeRegistry[k(method, template)]
	return rs, ok
}
